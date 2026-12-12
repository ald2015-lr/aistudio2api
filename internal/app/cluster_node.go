package app

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器的节点（有 runtime/cluster/node.json，或 CLUSTER_MODE=node，见 docs/cluster.md §5.3）。节点的账户由主控分配：启动时先以
// 空账户目录（runtime/cluster/empty-auth）装配一个惰性实例，等主控经节点内部接口认领（见 cluster_claim.go）之后才换上真实账户目录的实例、
// 按 AUTO_START 启动。认领之前：
//   - 生成服务不启动：启动按钮与 AUTO_START 的自动启动都回 409（cluster_unclaimed；永久惰性为 cluster_node_inert），进程启动时不自动启动；
//   - 公开 API 回 503（官方措辞）并带 X-Cluster-Retryable（unclaimed 或 inert），/health 照常；
//   - IP 池开着集群约束、本机一个端口都没有（setClusterPorts([]int{})）：惰性实例的 prepareFixed 不会把段外的固定条目挪进段内，暂停
//     的全量扫描推迟到分到端口之后（proxy_pool_fixed.go 的 fixedRefreshHoldsLocked）；
//   - 认证文件状态记录（auth-files.json）先改名暂存为 auth-files.json.cluster-hold（惰性实例不读也不写它，认领时改回，D7）。
//
// 节点上添加、导入、删除账户回 409（cluster_node_managed）；管理页保存设置不能改监听地址、公开 API 密钥与账户目录（cluster_node_key_managed），
// 其余设置照常热更新；.env 里的 CLUSTER_MODE 改了也不切换（L11）。节点身份无效、缺失、模式不是 node 或 epoch 表读不出来时永久保持惰性：
// 不打开内核、不认领、不清理，进程照常运行（不退出：守护每分钟拉起一次也没有用）

const (
	// clusterEmptyAuthDir 为节点惰性实例的账户目录（runtime/cluster 下）
	clusterEmptyAuthDir = "empty-auth"
	// clusterInertEpochsInvalid 为节点保持惰性的原因：epoch 表读不出来（newClusterKernel 失败）
	clusterInertEpochsInvalid = "epochs_invalid"
	// clusterPruneInterval 为节点清理过期的迁出与认领目录的周期（启动时先清理一次）
	clusterPruneInterval = 24 * time.Hour
	// clusterTokenWarnInterval 为 L14（内部接口令牌不符）的最短间隔
	clusterTokenWarnInterval = time.Minute
	// authFileStampsHoldSuffix 为节点暂存的认证文件状态记录的后缀（auth-files.json.cluster-hold，与 auth-files.json 同目录）
	authFileStampsHoldSuffix = ".cluster-hold"
	// clusterRetryableUnclaimed、clusterRetryableInert 为节点公开 API 503 的 X-Cluster-Retryable 取值（D13）
	clusterRetryableUnclaimed = "unclaimed"
	clusterRetryableInert     = "inert"
)

// clusterInertLabels 为节点保持惰性的原因的中文名（启动按钮的 409 与 start.sh 的提示）
var clusterInertLabels = map[string]string{
	clusterInertUnclaimed:       "等待主控分配",
	clusterInertModeMismatch:    "节点身份存在但模式不是 node",
	clusterInertIdentityMissing: "缺少节点身份",
	clusterInertIdentityInvalid: "节点身份文件无效",
	clusterInertEpochsInvalid:   "epoch 表读不出来",
}

// 节点的管理接口错误（管理接口的约定：409，中文文案）
var (
	errClusterUnclaimed = &adminOperationError{
		status: http.StatusConflict, code: "cluster_unclaimed", message: "集群节点：等待主控分配，认领之后按 AUTO_START 启动",
	}
	errClusterNodeManaged = &adminOperationError{
		status: http.StatusConflict, code: "cluster_node_managed", message: "集群节点：账户由主控管理，不能在节点上添加、导入或删除",
	}
	errClusterNodeKeyManaged = &adminOperationError{
		status: http.StatusConflict, code: "cluster_node_key_managed",
		message: "集群节点：监听地址、公开 API 密钥与账户目录由主控管理，不能在节点上修改",
	}
)

// clusterNodeInertError 为永久惰性的节点拒绝启动生成服务的错误（409 cluster_node_inert，原因写中文名）
func clusterNodeInertError(reason string) error {
	return &adminOperationError{
		status: http.StatusConflict, code: "cluster_node_inert",
		message: "集群节点：节点保持惰性，不会启动生成服务 | 原因=" + clusterInertLabels[reason],
	}
}

// clusterNodeRuntime 为节点的运行状态（clusterRuntime.node，节点模式下非 nil；节点的模式在进程里不变；不叫 clusterNode：那是模式常量）
type clusterNodeRuntime struct {
	// identity 为节点身份（inert 为 unclaimed 或 mode_mismatch 时有效；identity_missing、identity_invalid 时为零值）
	identity cluster.NodeIdentity
	// inert 为保持惰性的原因：unclaimed（等主控认领）或永久惰性的原因（mode_mismatch、identity_missing、identity_invalid、epochs_invalid）
	inert string
	// kernel 为节点侧的归属内核：只有可认领的节点（unclaimed，或认领之后）非 nil；永久惰性的节点不打开它（不认领、不迁移、不清理）
	kernel *clusterKernel
	// dir 为 runtime/cluster，emptyAuth 为惰性实例的账户目录（dir/empty-auth），realAuth 为真实的账户目录（clusterAuthRoot）；都是绝对路径
	dir, emptyAuth, realAuth string
	// claimed 为已认领：认领换上真实实例之后置位（见 switchGeneration），之后不再清除
	claimed atomic.Bool
	// mu 让认领逐次进行：认领进行中再来的认领回 409 node_busy（TryLock，不排队，D24）。锁序 node.mu → manager.startMu → manager.mu，
	// 持有 startMu 时不取 node.mu；状态查询不取它（认领装配期间照常回答）
	mu sync.Mutex
	// assign 为最近一次认领（换上真实实例之前存好：读到 claimed 为真时它一定非 nil）
	assign atomic.Pointer[cluster.Claim]
	// lastUnowned 为上一次写 L8 的去重键（分配版本加排序后的账户 ID）；由 mu 保护
	lastUnowned string
	// started 为节点启动准备的时刻（进程启动时）：状态查询的 boot_ms 从它算
	started time.Time
	// claimHook 只给测试：第一次认领读了停止计数之后、对账之前调用（持有 mu；生产为 nil）
	claimHook func()
	// now 为时钟（L14 的限频与清理的时刻）；测试注入
	now func() time.Time
	// prune 为一次清理（pruneClusterDirs，保留期按默认的 7 天）；测试替换以计数
	prune func(now time.Time) error
	// log 写一行运行日志（service 来源，不进控制台丢弃队列）；attach 之前为 nil（不写）
	log func(level, message string)
	// tokenWarn 为 L14 的限频：上一次写 L14 的时刻
	tokenWarn struct {
		mu sync.Mutex
		at time.Time
	}

	// 以下为 C3（见 cluster_node_settings.go 与 cluster_renice_linux.go）
	// appDir 为程序目录（.env 所在目录，绝对路径）：状态里的磁盘可用空间按它所在的文件系统
	appDir string
	// camoufoxDirs 为认 Camoufox 进程的目录（clusterCamoufoxDirs）：状态里的进程数与调整优先级的对象
	camoufoxDirs []string
	// nice 为已应用的浏览器 nice 加 1：0 为还没收到 node-settings（状态里不写，不调整；零值即没收到）
	nice atomic.Int32
	// niceKick 容量 1：收到 node-settings 时让调整优先级的协程立即扫一遍（nil 时不唤醒，只等周期）
	niceKick chan struct{}
	// cpu 为状态里的机器指标与两次采样之间的 CPU 占用
	cpu clusterCPUSampler
	// procRoot 与 setpriority 只给测试替换：/proc 的位置（空为 /proc）与设置一个线程的 nice（nil 为 syscall.Setpriority）
	procRoot    string
	setpriority func(tid, nice int) error
	// reniceWarned 为已经写过 L51 的错误文案（每种错误每个进程只写一次），由 reniceMu 保护
	reniceMu     sync.Mutex
	reniceWarned map[string]struct{}
}

// prepareClusterNode 为判定为节点时的启动准备（prepareClusterStartup 在装配初始生成服务之前调用，所有节点状态都走这里，进程不因节点的
// 问题退出）：
//  1. 建好 runtime/cluster 与 empty-auth（0700；建不出来时写一行“节点目录建不出来”（不带绝对路径），不退出、不清扫，惰性实例照常装配、
//     生成服务照样不启动；可认领的节点接着照常打开内核，runtime/cluster 建不出来时多半也打不开，写 L5）；
//  2. empty-auth 里有账户目录（手动放进去或之前的版本留下的）时移进 runtime/cluster/stale/<名字>.0（L12）：惰性实例只装配空账户目录；
//  3. 暂存认证文件状态记录（holdAuthFileStamps，D7）；
//  4. 只有可认领的节点（unclaimed）打开内核（newClusterKernel：epoch 表），读不出来时改为永久惰性 epochs_invalid（L5）。
//
// warnings 为判定留下的提示加上这里的权限修正提示、节点目录建不出来、L12、L29、L5，startCluster 写出。错误与提示都不带绝对路径
func prepareClusterNode(dir string, decision clusterDecision, now func() time.Time) (*clusterNodeRuntime, []string) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		absolute = filepath.Clean(dir)
	}
	appDir := filepath.Dir(filepath.Dir(absolute))
	node := &clusterNodeRuntime{
		identity: decision.identity, inert: decision.inert,
		dir: absolute, emptyAuth: filepath.Join(absolute, clusterEmptyAuthDir), realAuth: decision.authRoot, now: now, started: now(),
		appDir: appDir, camoufoxDirs: clusterCamoufoxDirs(appDir), niceKick: make(chan struct{}, 1),
	}
	warnings := slices.Clone(decision.warnings)
	ready := true
	for _, path := range []string{node.dir, node.emptyAuth} {
		repaired, err := cluster.EnsureDir(path)
		if err != nil {
			ready = false
			warnings = append(warnings, clusterLogNodeDirFailed(filepath.Base(path), clusterErrorText(err, node.dir)))
			break
		}
		if repaired {
			warnings = append(warnings, clusterLogDirModeRepaired(filepath.Base(path)))
		}
	}
	if ready {
		warnings = append(warnings, sweepEmptyAuth(node.dir, node.emptyAuth, now())...)
	}
	if warning := holdAuthFileStamps(); warning != "" {
		warnings = append(warnings, warning)
	}
	if node.inert == clusterInertUnclaimed {
		kernel, notes, err := newClusterKernel(node.dir, node.realAuth, node.identity.NodeID)
		warnings = append(warnings, notes...)
		if err != nil {
			node.inert = clusterInertEpochsInvalid
			warnings = append(warnings, clusterLogNodeEpochsInvalid(clusterErrorText(err, node.dir, node.realAuth)))
		} else {
			node.kernel = kernel
			node.prune = func(now time.Time) error { return pruneClusterDirs(kernel, now, 0) }
		}
	}
	return node, warnings
}

// sweepEmptyAuth 把惰性账户目录（emptyAuth）里的账户目录移进 dir/stale/<名字>.0（同名时加 -2、-3……），各写一行 L12；移不走的写一行
// 移不走的 L12（惰性实例会载入它，生成服务照样不启动）。点开头的条目（惰性实例写的停用记录与登记表）不动
func sweepEmptyAuth(dir, emptyAuth string, now time.Time) []string {
	directories, err := aistudio.NewAccountStore(emptyAuth).DiscoverDirectories()
	if err != nil {
		return []string{clusterLogNodeSweepFailed(clusterEmptyAuthDir, clusterErrorText(err, dir))}
	}
	var warnings []string
	for _, directory := range directories {
		if filepath.Dir(directory) != emptyAuth {
			continue
		}
		name := filepath.Base(directory)
		_, err := moveIntoStale(filepath.Join(dir, clusterStaleDir), directory, clusterSlotName(name, 0), now)
		if !cluster.Moved(err) {
			warnings = append(warnings, clusterLogNodeSweepFailed(name, clusterErrorText(err, dir)))
			continue
		}
		warnings = append(warnings, clusterLogNodeSwept(name))
	}
	return warnings
}

// authFileStampsHoldPath 返回节点暂存的认证文件状态记录（auth-files.json.cluster-hold）
func authFileStampsHoldPath() string {
	return authFileStampsPath() + authFileStampsHoldSuffix
}

// holdAuthFileStamps 在节点装配惰性实例之前暂存认证文件状态记录（D7）：auth-files.json 在时改名为 auth-files.json.cluster-hold（已有的
// 暂存被替换：惰性实例从不写 auth-files.json，启动时它在，就是暂存之后正常关闭的实例写的，比暂存的新）；不在时保留已有的暂存。出错时
// 返回 L29（不带绝对路径），进程照常启动（惰性实例会读掉这份记录，这次不对照）。没有要写的提示时返回空
func holdAuthFileStamps() string {
	live := authFileStampsPath()
	if _, err := os.Lstat(live); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		return clusterLogAuthFileHoldFailed(clusterErrorText(err))
	}
	if err := os.Rename(live, authFileStampsHoldPath()); err != nil {
		return clusterLogAuthFileHoldFailed(clusterErrorText(err))
	}
	return ""
}

// restoreAuthFileStamps 在认领装配真实实例之前把暂存的认证文件状态记录改回 auth-files.json（真实实例的 newRuntime 读它对照停服期间
// 重新上传的认证文件，D7）：暂存在时改名（有 auth-files.json 时替换它），不在时什么也不做。出错时返回 L29（不带绝对路径），认领照常进行
// （这次不对照）。没有要写的提示时返回空。认领失败退回惰性时按启动时的规则再暂存一次（holdAuthFileStamps）
func restoreAuthFileStamps() string {
	hold := authFileStampsHoldPath()
	if _, err := os.Lstat(hold); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		return clusterLogAuthFileHoldFailed(clusterErrorText(err))
	}
	if err := os.Rename(hold, authFileStampsPath()); err != nil {
		return clusterLogAuthFileHoldFailed(clusterErrorText(err))
	}
	return ""
}

// attach 接上管理器的运行日志（newRuntimeManagerWith 在装配惰性实例之前调用）
func (node *clusterNodeRuntime) attach(manager *runtimeManager) {
	if node.log == nil {
		node.log = func(level, message string) { manager.requests.logDurable("service", level, message) }
	}
}

// logLine 写一行运行日志；没有接上日志时不写
func (node *clusterNodeRuntime) logLine(level, message string) {
	if node.log != nil {
		node.log(level, message)
	}
}

// reason 返回保持惰性的原因：认领之后为空，否则为 unclaimed 或永久惰性的原因
func (node *clusterNodeRuntime) reason() string {
	if node.claimed.Load() {
		return ""
	}
	return node.inert
}

// startGate 为启动生成服务的闸门（startServiceWith 的第一步，在设置“期望运行”之前）：认领之后放行；等认领时 409 cluster_unclaimed；
// 永久惰性时 409 cluster_node_inert
func (node *clusterNodeRuntime) startGate() error {
	switch reason := node.reason(); reason {
	case "":
		return nil
	case clusterInertUnclaimed:
		return errClusterUnclaimed
	default:
		return clusterNodeInertError(reason)
	}
}

// publicUnavailable 为公开 API 的惰性判定（api.Config.ClusterUnavailable，每个请求读一次）：认领之后为空（照常服务），可认领的为
// unclaimed，永久惰性的为 inert（D13）
func (node *clusterNodeRuntime) publicUnavailable() string {
	switch reason := node.reason(); reason {
	case "":
		return ""
	case clusterInertUnclaimed:
		return clusterRetryableUnclaimed
	default:
		return clusterRetryableInert
	}
}

// gateFor 返回节点按 cfg 装配的生成服务实例的入口守卫：惰性实例（账户目录为 empty-auth）为字面的 nil（不扫描、不暂存）；永久惰性的节点
// 不能装配真实账户目录（返回错误）；可认领的节点为内核（prepareAuthRoot 核对账户目录与内核的一致，手动改了 AISTUDIO_AUTH_STATES 时
// 装配失败，不会载入别的目录）
func (node *clusterNodeRuntime) gateFor(cfg config.Config) (clusterEntryGate, error) {
	if cfg.AuthStates == node.emptyAuth {
		return nil, nil
	}
	if node.kernel == nil {
		return nil, errors.New("集群节点：节点保持惰性，不能装配账户目录")
	}
	return node.kernel, nil
}

// summary 返回节点的服务器页摘要（GET /api/cluster/summary）：身份缺失或无效时节点 ID 与主控 ID 为空
func (node *clusterNodeRuntime) summary() api.ClusterNodeSummary {
	return api.ClusterNodeSummary{
		Mode: config.ClusterModeNode, NodeID: node.identity.NodeID, ControllerID: node.identity.ControllerID,
		Claimed: node.claimed.Load(), InertReason: node.reason(),
	}
}

// startPruning 清理一次过期的迁出与认领目录（失败时 L13），再启动每天一次的清理协程（随 ctx 结束）；没有内核（永久惰性）时什么也不做
func (node *clusterNodeRuntime) startPruning(ctx context.Context) {
	if node.prune == nil {
		return
	}
	node.pruneOnce()
	go node.pruneLoop(ctx)
}

// pruneOnce 清理一次，失败时写 L13
func (node *clusterNodeRuntime) pruneOnce() {
	if err := node.prune(node.now()); err != nil {
		node.logLine("WARN", clusterLogNodePruneFailed(clusterErrorText(err)))
	}
}

// pruneLoop 每 clusterPruneInterval 清理一次，ctx 结束时退出
func (node *clusterNodeRuntime) pruneLoop(ctx context.Context) {
	ticker := time.NewTicker(clusterPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			node.pruneOnce()
		}
	}
}

// warnTokenRejected 为节点内部接口拒绝了令牌不符的请求（remote 为来源 IP）：写 L14，每分钟至多一行（扫描或配错的主控不刷屏）；只写来源，
// 不写请求带的令牌
func (node *clusterNodeRuntime) warnTokenRejected(remote string) {
	now := node.now()
	node.tokenWarn.mu.Lock()
	if !node.tokenWarn.at.IsZero() && now.Sub(node.tokenWarn.at) < clusterTokenWarnInterval {
		node.tokenWarn.mu.Unlock()
		return
	}
	node.tokenWarn.at = now
	node.tokenWarn.mu.Unlock()
	node.logLine("WARN", clusterLogNodeTokenRejected(remote))
}

// startNode 为节点启动（startCluster 写完判定的提示之后调用）：可认领的写 L1；管理监听不在回环地址时写 L10；有内核时清理一次并启动每天
// 一次的清理（随 lifecycle 结束）；不论哪种状态都启动调整浏览器优先级的协程（随 lifecycle 结束；收到 node-settings 之前什么也不做，
// 见 reniceLoop）
func (node *clusterNodeRuntime) startNode(lifecycle context.Context, listenAddr string) {
	if node.inert == clusterInertUnclaimed && node.kernel != nil {
		node.logLine("INFO", clusterLogNodeWaiting(node.identity.NodeID))
	}
	if !loopbackListenAddr(listenAddr) {
		node.logLine("WARN", clusterLogNodeListenNotLoopback(listenAddr))
	}
	node.startPruning(lifecycle)
	go node.reniceLoop(lifecycle)
}

// nodeKeysChanged 判断节点上的管理页保存是否改了由主控管理的配置（监听地址、公开 API 密钥、账户目录）：按 .env 读出的值比较（GET
// /api/config 显示的就是它；不按惰性实例的账户目录覆盖，也不按 --auth 等命令行覆盖）
func nodeKeysChanged(value api.RuntimeConfig, saved config.Config) bool {
	return strings.TrimSpace(value.ListenAddr) != saved.ListenAddr ||
		config.EffectiveProxyAPIKey(value.APIKey) != saved.ProxyAPIKey ||
		strings.TrimSpace(value.AuthStates) != saved.AuthStates
}

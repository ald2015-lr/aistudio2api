package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控的节点管理（C3，D28）：登记的节点（state.json 的节点记录、secrets/nodes/<id>.json 的秘密）、到节点的 SSH 连接与每 5 秒一次的
// 状态查询（cluster_poll.go）、服务器页“本机”一行的机器指标。由主控的运行状态持有：startup 在登记协程之后启动它（start），stop 在
// 登记协程之前停止它（stop）；热关闭主控模式与进程退出（runtimeManager.Close → stopController）都经 stop 停下，不另加锁与钩子。
// 节点记录留在 state.json，重新开启主控模式时按记录重新连接。
//
// 集群模式关闭时没有主控的运行状态，也就没有节点管理：一个协程也不起，不读也不建 runtime/cluster 下的任何东西（§0.10）。主控没有添加
// 过节点时同样没有 secrets/（主控密钥在第一次添加节点时才生成，D45），启动时只检查已经存在的目录与文件的权限

// runtime/cluster 下节点管理的目录与文件（目录 0700、文件 0600）
const (
	clusterSecretsDir     = "secrets"
	clusterNodeSecretsDir = "nodes"
	clusterKnownHostsFile = "known_hosts"
	clusterNodesDir       = "nodes"
	clusterBundlesDir     = "bundles"
	clusterProvisionFile  = "provision.json"
)

const (
	// clusterPollInterval 为状态查询与“本机”机器指标的采样周期
	clusterPollInterval = 5 * time.Second
	// clusterInterruptedReason 为主控启动时把停在装机中的节点标为装机失败的原因（L34）
	clusterInterruptedReason = "中断：主控重启或关闭了主控模式"
	// clusterRestartLimit 为重启节点进程的操作最长算多久“重启中”（D61）：之后照常计失败
	clusterRestartLimit = 10 * time.Minute
)

// 节点上的长操作（fleetNode.opState，D27）
const (
	clusterOpProvision = "provision"
	clusterOpRestart   = "restart"
	clusterOpDelete    = "delete"
	// clusterOpSync、clusterOpAdminToken 只用于 409 cluster_node_busy 的说明：设置同步、查看节点（节点说管理令牌不符时）重新读管理令牌时
	// 拿着节点的操作锁，不记进 opState（busyOp）
	clusterOpSync       = "sync"
	clusterOpAdminToken = "admin-token"

	clusterOpRunning = "running"
	clusterOpDone    = "done"
	clusterOpFailed  = "failed"
)

// clusterFleetStarts 为进程里启动过的节点管理数（只给测试读：集群模式关闭时为 0，每次以主控启动或热开启加 1）
var clusterFleetStarts atomic.Int64

// clusterFleetSettings 为节点管理用的主控设置：容量公式的参数与主控的 Worker 上限（算节点容量、“容量太小”与缩放的基数），下发给节点的
// 浏览器 nice，与读到这些时的 config.Load(.env)（saved：不含命令行覆盖；读不出 .env 时为 nil；没有接上管理器时为设置同步的来源，见
// syncConfig）。启动时按 .env 读，之后每次保存设置换成新的（settingsChanged，见 cluster_sync.go）
type clusterFleetSettings struct {
	capacity clusterCapacityParams
	nice     int
	saved    *config.Config
}

// clusterFleet 为主控的节点管理（见本文件开头）
type clusterFleet struct {
	controller *clusterControllerRuntime
	// dir 为 runtime/cluster
	dir        string
	now        func() time.Time
	audit      *fleet.Audit
	knownHosts *fleet.KnownHosts

	// keyMu 保护 key（主控密钥：启动时读已有的；第一次添加节点时生成，L32）
	keyMu sync.Mutex
	key   *fleet.ControllerKey

	// probes 为探测结果（600 秒、用一次、至多 32 条，§0.9 第 4 项）
	probes clusterProbeStore
	// addMu 让添加服务器的“查重 → 登记”逐次进行（同一 host:port 只登记一次）
	addMu sync.Mutex
	// auditMu 保护 auditErrors（写过 L48 的审计错误：同一个错误只写一次）
	auditMu     sync.Mutex
	auditErrors []string

	// settings 为主控设置（启动时按 .env 读，之后由保存设置更新）
	settings atomic.Pointer[clusterFleetSettings]
	// syncKick 让同步协程在防抖之后同步全部节点（保存设置，容量 1）；syncNow 让它立即处理 syncPending 里要求同步的节点（节点 ID → 起因，
	// syncMu 保护）。见 cluster_sync.go
	syncKick    chan struct{}
	syncNow     chan struct{}
	syncMu      sync.Mutex
	syncPending map[string]string

	// mu 为叶子锁：只保护 nodes 与各节点的轮询句柄，不跨 I/O、不在持有时拿别的锁
	mu    sync.Mutex
	nodes map[string]*fleetNode

	// local 为“本机”一行的机器指标（每个采样周期一次）
	local clusterLocalSampler

	// runMu 保护 ctx、cancel、stopped、serving 与 reserved：启动之后、停止之前才能起协程（wg.Add 不会晚于 wg.Wait）。serving 在启动时
	// 处理完已有的节点记录之后为真（添加与重试接口这之后才能预约，见 begin）；reserved 为此刻持有的预约数
	runMu    sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	stopped  bool
	serving  bool
	reserved int
	wg       sync.WaitGroup
	// running 为此刻在跑的节点管理协程数（只给测试：停止之后为 0）
	running atomic.Int64

	// 以下只给测试（生产都为零值）：
	// dialer 建到节点 sshd 的 TCP 连接（nil 为 net.Dialer；气泡里的测试用 sshtest.Pipe）
	dialer fleet.Dialer
	// connect 代替 fleet.Dial 建到节点的连接（状态查询的测试换成假连接）
	connect func(ctx context.Context, opts fleet.ConnOptions) (clusterNodeConn, error)
	// bundleSource、bundleOptions 为装机下发的程序包的来源与压缩（nil 为 fleet.DefaultBundleSource 与默认压缩级别；测试用
	// /bin/sleep 的副本、不压缩）
	bundleSource  *fleet.BundleSource
	bundleOptions *fleet.BundleOptions
	// testHooks 为 root 装机脚本的测试钩子（假的根目录与 PATH 前缀，fleet.TestHooks）
	testHooks fleet.TestHooks
	// allowLocalTargets 为真时探测与添加放行回环地址与本机地址（D62；测试的 sshtest 在 127.0.0.1）
	allowLocalTargets bool
	// interfaceAddrs 代替 net.InterfaceAddrs 读主控网卡的地址（D62；测试换成读不出来）
	interfaceAddrs func() ([]net.Addr, error)
	// hostKeyDir 为主控本机 sshd 主机公钥所在的目录（空为 /etc/ssh；测试换成临时目录）
	hostKeyDir string
	// parityLocal 代替在主控本机跑 parity.sh（环境一致性检查的主控一侧）
	parityLocal func(ctx context.Context) ([]byte, error)
	// pollInterval 为状态查询、本机采样与装机等节点启动的查询周期（0 为 clusterPollInterval）
	pollInterval time.Duration
	// nodePort 为预检时节点要用的端口（0 为 fleet.DefaultNodePort；测试的假节点接口在随机端口上）
	nodePort int
	// provisionHook 在装机的每一步开始之前调用（可以在里面等：ctx 结束时这一步按被中断记）
	provisionHook func(ctx context.Context, run *provisionRun, step string)
	// retryHook 在重试接口返回之前调用（这时这一次不要的密码已经清零）
	retryHook func(input *api.ClusterRetryInput)
	// opLockHook 在重启与删除拿到节点的操作锁之后、重新读记录之前调用（模拟读记录与拿锁之间装机改了记录并放锁）
	opLockHook func(id string)
	// syncDebounce 为保存设置之后等多久同步（0 为 clusterSyncDebounce；不在气泡里的测试改短）
	syncDebounce time.Duration
	// syncReloadHook 在手动同步按 .env 重新读了主控设置、换上之前调用（这时持有 clusterSwitchMu：测试在读与换之间插一次保存）
	syncReloadHook func()
}

// fleetNode 为一台登记的节点在主控内存里的运行状态（记录本身在 state.json，见 clusterControllerRuntime.nodeRecord）
type fleetNode struct {
	id string
	// op 让装机、重试、重启与删除互斥（TryLock，D27）；opState 为最近一次操作（页面显示）
	op      sync.Mutex
	opState atomic.Pointer[clusterNodeOp]
	// conn 为到节点的 SSH 连接（控制连接加 API 连接池）：状态查询与之后的装机、重启、删除共用
	conn atomic.Pointer[fleet.NodeConn]
	// secrets 为节点的秘密（secrets/nodes/<id>.json；状态查询用其中的节点令牌）
	secrets atomic.Pointer[cluster.NodeSecrets]
	// live 为状态查询的结果与派生状态（自己的锁）
	live clusterNodeLive

	// kick 叫醒轮询协程处理连接事件或重新算状态（容量 1）；reauth 为重新确认指纹或重新授权之后叫它重新连接（容量 1）
	kick   chan struct{}
	reauth chan struct{}
	// eventMu 保护 events：连接事件（连接自己的 goroutine 记下，轮询协程按顺序取走处理）
	eventMu sync.Mutex
	events  []clusterConnEvent
	// connGen 分配连接的代号（每次连接加 1）：同一台节点的连接永不同号，换掉的连接留下的事件不会被当成新连接的
	connGen atomic.Uint64

	// poller 为这台节点在跑的轮询协程（没有时为 nil；由 clusterFleet.mu 保护）
	poller *clusterPollHandle

	// transport 为轮询协程此刻连着的 API 连接（设置同步与 nice 用；没有连着时为 nil）；lastSync 为最近一次设置同步的结果；syncMu 让同一台
	// 节点同时只有一次同步；tokenRefresh 不为 nil 时为正拿着 op 重新读管理令牌的那一次（设置同步或查看节点；opState 不变，op 被占着时的 409
	// 说“正在同步设置”或“正在重新读取管理令牌”，见 refreshAdminToken），refreshMu 让它与拿、放 op 一起变（在锁里看到 op 被占着而
	// tokenRefresh 为 nil 时，占着的一定是别的操作）
	transport    atomic.Pointer[clusterTransport]
	lastSync     atomic.Pointer[api.ClusterSyncNode]
	syncMu       sync.Mutex
	refreshMu    sync.Mutex
	tokenRefresh atomic.Pointer[clusterTokenRefresh]
	// viewRefreshing 为查看节点要求的重新读管理令牌还没有结束（同时只有一次），viewRefreshAt 为最近一次真的开始读的时刻（每分钟至多读
	// 一次），都由 viewRefreshMu 保护，见 scheduleTokenRefresh
	viewRefreshMu  sync.Mutex
	viewRefreshing bool
	viewRefreshAt  time.Time
}

// clusterTokenRefresh 为一次正在进行的重新读管理令牌：op 为 409 说明用的操作，done 在读完（操作锁已经放开）时关闭
type clusterTokenRefresh struct {
	op   *clusterNodeOp
	done chan struct{}
}

// busyOp 返回节点的操作锁被占着时占着它的操作（409 cluster_node_busy 的说明用）：设置同步或查看节点在重新读管理令牌时为那一个，否则为
// 在跑的装机、重启或删除；都不是（操作刚结束、还没放锁）时为 nil
func (node *fleetNode) busyOp() *clusterNodeOp {
	if refresh := node.tokenRefresh.Load(); refresh != nil {
		return refresh.op
	}
	if op := node.opState.Load(); op != nil && op.state == clusterOpRunning {
		return op
	}
	return nil
}

// clusterPollHandle 为一个轮询协程的句柄：cancel 停止它，done 在协程退出（清掉自己的句柄）之后关闭
type clusterPollHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// clusterNodeOp 为节点上的一次长操作（装机、重启、删除；D27）。不可变：状态变化时整个换掉
type clusterNodeOp struct {
	name    string
	state   string
	err     string
	started time.Time
	// bootBefore 为重启操作开始时节点进程的启动时刻（最近一次状态的 time − boot_ms；还没有状态时为零值）；restarted 在状态查询看到
	// 启动时刻前移超过 2 秒（节点进程重启了，D61）时关闭
	bootBefore time.Time
	restarted  chan struct{}
}

// restartingAt 判断 at 时这是一个在跑、还没超过 10 分钟的重启操作（这期间派生状态为重启中、不计失败，D61）
func (op *clusterNodeOp) restartingAt(at time.Time) bool {
	return op != nil && op.name == clusterOpRestart && op.state == clusterOpRunning && at.Sub(op.started) < clusterRestartLimit
}

// newClusterFleet 返回主控的节点管理（还没有启动，见 start）
func newClusterFleet(controller *clusterControllerRuntime) *clusterFleet {
	now := controller.now
	if now == nil {
		now = time.Now
	}
	return &clusterFleet{
		controller: controller, dir: controller.dir, now: now,
		audit:      &fleet.Audit{Path: filepath.Join(controller.dir, fleet.AuditFile), Now: now},
		knownHosts: fleet.OpenKnownHosts(filepath.Join(controller.dir, clusterKnownHostsFile)),
		nodes:      make(map[string]*fleetNode),
		syncKick:   make(chan struct{}, 1), syncNow: make(chan struct{}, 1),
	}
}

// interval 返回状态查询与本机采样的周期
func (f *clusterFleet) interval() time.Duration {
	if f.pollInterval > 0 {
		return f.pollInterval
	}
	return clusterPollInterval
}

// start 启动节点管理（clusterControllerRuntime.startup 在登记协程之后调用；只启动一次，停止之后不再启动）：
//  1. 检查 runtime/cluster 下已有的节点管理目录与文件的权限（D45：secrets/、secrets/nodes/、主控密钥、节点秘密、known_hosts、nodes/ 与
//     各节点的 provision.json、bundles/、audit.jsonl 与旧的 audit.jsonl.1），宽了改回，C1 的提示写进日志与摘要的提示；没有的不建；
//  2. 容量与 nice 的参数、设置同步的来源按 .env（config.Load，与保存设置时的来源相同）读，不用 cfg（以主控启动时为装配时的配置、热开启
//     时为当前实例的配置，可能早于之后对这四个键的修改）；.env 读不出来时参数才用 cfg（这时没有同步的来源）；
//  3. 读已有的主控密钥（没有时不生成）；
//  4. 每条节点记录：读 provision.json 并把停下的步骤标为中断（Progress.MarkInterrupted，改了就写回），记录为装机中的改成装机失败并写
//     L34；root 装机脚本跑完了（root_setup_done）、秘密读得出来的启动连接与状态查询协程；
//  5. 启动“本机”一行的采样协程与设置同步的协程（cluster_sync.go）；之后添加与重试接口才能预约（begin：第 4 步处理记录时不会有装机在跑）。
//
// 协程都随 ctx 与 stop 结束
func (f *clusterFleet) start(parent context.Context, cfg config.Config) {
	f.runMu.Lock()
	if f.ctx != nil || f.stopped {
		f.runMu.Unlock()
		return
	}
	clusterFleetStarts.Add(1)
	f.ctx, f.cancel = context.WithCancel(parent)
	f.runMu.Unlock()

	for _, note := range f.checkModes() {
		f.warn(note)
	}
	f.settings.Store(f.loadSettings(cfg))
	f.loadKey()

	records := f.controller.nodeRecords()
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		record := f.markInterrupted(id, records[id])
		node := f.node(id)
		if !record.RootSetupDone || record.State == cluster.NodeRecordDeleting {
			continue
		}
		if !f.loadSecrets(node) {
			f.controller.addWarning("集群：节点 " + record.Name + " 的秘密文件读不出来，不查询它的状态")
			continue
		}
		f.startPolling(node)
	}
	f.startLocalSampler()
	f.startSyncLoop()
	f.runMu.Lock()
	f.serving = !f.stopped
	f.runMu.Unlock()
}

// stop 停止节点管理：取消全部协程、关闭到节点的连接，等协程都退出（可以重复调用；没有启动时什么也不做）
func (f *clusterFleet) stop() {
	f.runMu.Lock()
	cancel := f.cancel
	f.stopped = true
	f.runMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	for _, node := range f.nodeList() {
		if conn := node.conn.Swap(nil); conn != nil {
			_ = conn.Close()
		}
	}
	f.wg.Wait()
}

// goFleet 在节点管理的生命周期里起一个协程（ctx 随 stop 取消）；还没有启动或已经停止时不起，返回假
func (f *clusterFleet) goFleet(parent context.Context, run func(ctx context.Context)) bool {
	f.runMu.Lock()
	defer f.runMu.Unlock()
	if f.ctx == nil || f.stopped {
		return false
	}
	if parent == nil {
		parent = f.ctx
	}
	f.wg.Add(1)
	f.running.Add(1)
	go func() {
		defer f.wg.Done()
		defer f.running.Add(-1)
		run(parent)
	}()
	return true
}

// begin 预约节点管理的生命周期（添加与重试接口在整个处理期间持有，D28）：节点管理已经启动、处理完启动时的节点记录、还没有停止时返回
// ctx（parent 的子 ctx，节点管理停止时一并取消：解析主机名等不拖住停止）与 done（处理函数返回时调用一次），否则返回假。持有期间 stop
// 的 wg.Wait 等处理函数返回，所以关闭主控模式时 markDisabled 之后不会再有处理函数写节点记录；处理函数起的装机协程一定起得来
// （goReserved）
func (f *clusterFleet) begin(parent context.Context) (context.Context, func(), bool) {
	f.runMu.Lock()
	defer f.runMu.Unlock()
	if !f.serving || f.stopped {
		return nil, nil, false
	}
	f.wg.Add(1)
	f.reserved++
	ctx, cancel := context.WithCancel(parent)
	stopAfter := context.AfterFunc(f.ctx, cancel)
	return ctx, func() {
		stopAfter()
		cancel()
		f.runMu.Lock()
		f.reserved--
		f.runMu.Unlock()
		f.wg.Done()
	}, true
}

// goReserved 在调用方持有的预约（begin）里起一个协程：stop 已经开始时照样起（ctx 已经取消，协程在第一个检查点收尾），stop 的 wg.Wait
// 等它。没有任何预约时不起，返回假（调用方的用法不对）
func (f *clusterFleet) goReserved(run func(ctx context.Context)) bool {
	f.runMu.Lock()
	if f.reserved == 0 {
		f.runMu.Unlock()
		return false
	}
	// 预约在 wg 里占着一个计数，这时的 wg.Add 可以与 stop 的 wg.Wait 并发
	ctx := f.ctx
	f.wg.Add(1)
	f.running.Add(1)
	f.runMu.Unlock()
	go func() {
		defer f.wg.Done()
		defer f.running.Add(-1)
		run(ctx)
	}()
	return true
}

// warn 写一行多服务器的 WARN 并加进摘要的提示
func (f *clusterFleet) warn(line string) {
	f.controller.logLine("WARN", line)
	f.controller.addWarning(line)
}

// node 返回节点的运行状态（没有时建一个）
func (f *clusterFleet) node(id string) *fleetNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	node := f.nodes[id]
	if node == nil {
		node = &fleetNode{id: id, kick: make(chan struct{}, 1), reauth: make(chan struct{}, 1)}
		f.nodes[id] = node
	}
	return node
}

// lookup 返回已有的节点运行状态
func (f *clusterFleet) lookup(id string) (*fleetNode, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	node, ok := f.nodes[id]
	return node, ok
}

// nodeList 返回全部节点的运行状态（按 ID 排序）
func (f *clusterFleet) nodeList() []*fleetNode {
	f.mu.Lock()
	nodes := make([]*fleetNode, 0, len(f.nodes))
	for _, node := range f.nodes {
		nodes = append(nodes, node)
	}
	f.mu.Unlock()
	slices.SortFunc(nodes, func(a, b *fleetNode) int { return strings.Compare(a.id, b.id) })
	return nodes
}

// startPolling 启动一台节点的连接与状态查询协程（已经在跑时什么也不做）；节点管理还没有启动或已经停止时返回假。每台节点同时只有
// 一个轮询协程（node.live、事件队列与 kick、reauth 都归它）：协程随节点管理停止而退出，删除节点时由 stopPolling 单独停下并等它退出
// （之后再起的是新的一个）
func (f *clusterFleet) startPolling(node *fleetNode) bool {
	f.runMu.Lock()
	base := f.ctx
	f.runMu.Unlock()
	if base == nil {
		return false
	}
	f.mu.Lock()
	if node.poller != nil {
		f.mu.Unlock()
		return true
	}
	ctx, cancel := context.WithCancel(base)
	handle := &clusterPollHandle{cancel: cancel, done: make(chan struct{})}
	node.poller = handle
	f.mu.Unlock()
	release := func() {
		f.mu.Lock()
		if node.poller == handle {
			node.poller = nil
		}
		f.mu.Unlock()
		cancel()
		close(handle.done)
	}
	started := f.goFleet(ctx, func(ctx context.Context) {
		defer release()
		f.poll(ctx, node)
	})
	if !started {
		release()
	}
	return started
}

// stopPolling 停下一台节点的轮询协程并等它退出（删除节点时；它的连接随之关闭）。返回原来有没有在跑的轮询协程
func (f *clusterFleet) stopPolling(node *fleetNode) bool {
	f.mu.Lock()
	handle := node.poller
	f.mu.Unlock()
	if handle == nil {
		return false
	}
	handle.cancel()
	<-handle.done
	return true
}

// signalReauthorized 叫轮询协程重新连接（重新确认指纹或重新授权之后；主机密钥变了、主控密钥被拒绝时它在等这个）
func (node *fleetNode) signalReauthorized() {
	select {
	case node.reauth <- struct{}{}:
	default:
	}
}

// wake 叫醒轮询协程（处理连接事件、重新算派生状态）
func (node *fleetNode) wake() {
	select {
	case node.kick <- struct{}{}:
	default:
	}
}

// beginRestart 记下一个在跑的重启操作（重启接口在执行 restart 之前调用）：开始时刻为 at，启动时刻取最近一次状态的。返回这个操作，
// 状态查询看到节点进程重启了时关闭它的 restarted
func (node *fleetNode) beginRestart(at time.Time) *clusterNodeOp {
	op := &clusterNodeOp{name: clusterOpRestart, state: clusterOpRunning, started: at, restarted: make(chan struct{})}
	node.live.mu.Lock()
	op.bootBefore = node.live.boot
	node.live.mu.Unlock()
	node.opState.Store(op)
	node.wake()
	return op
}

// finishOp 把在跑的 op 换成结束的（state 为 done 或 failed，errText 为失败的原因）；op 已经被换掉时什么也不做
func (node *fleetNode) finishOp(op *clusterNodeOp, state, errText string) {
	if op == nil {
		return
	}
	done := *op
	done.state, done.err = state, errText
	if node.opState.CompareAndSwap(op, &done) {
		node.wake()
	}
}

// secretsPath 返回节点秘密的文件（secrets/nodes/<id>.json）
func (f *clusterFleet) secretsPath(id string) string {
	return filepath.Join(f.dir, clusterSecretsDir, clusterNodeSecretsDir, id+".json")
}

// provisionPath 返回节点的装机进度（nodes/<id>/provision.json）
func (f *clusterFleet) provisionPath(id string) string {
	return filepath.Join(f.dir, clusterNodesDir, id, clusterProvisionFile)
}

// loadSecrets 读节点的秘密（secrets/nodes/<id>.json）；读不出来或没有节点令牌时返回假
func (f *clusterFleet) loadSecrets(node *fleetNode) bool {
	var secrets cluster.NodeSecrets
	exists, err := cluster.ReadJSON(f.secretsPath(node.id), &secrets)
	if err != nil || !exists || secrets.NodeToken() == "" {
		return false
	}
	node.secrets.Store(&secrets)
	return true
}

// loadSettings 返回启动时的主控设置：按 .env（config.Load，与保存设置时同一个来源；容量参数与 nice 不受命令行覆盖影响）；.env 读不出来时
// 按 fallback（saved 为 nil）。没有接上管理器时（测试直接构造的主控）全按 fallback
func (f *clusterFleet) loadSettings(fallback config.Config) *clusterFleetSettings {
	manager := f.controller.manager
	if manager == nil {
		return clusterSettingsOf(fallback, &fallback)
	}
	if saved, err := config.Load(manager.configPath); err == nil {
		return clusterSettingsOf(saved, &saved)
	}
	return clusterSettingsOf(fallback, nil)
}

// currentSettings 返回主控设置（还没有启动时按默认配置，没有同步的来源）
func (f *clusterFleet) currentSettings() clusterFleetSettings {
	if settings := f.settings.Load(); settings != nil {
		return *settings
	}
	return *clusterSettingsOf(config.Default(), nil)
}

// loadKey 读已有的主控密钥（没有时不生成、不建目录）。读不出来时加一条摘要的提示：节点连不上，状态查询照常记失败
func (f *clusterFleet) loadKey() {
	key, _, notes, err := fleet.LoadControllerKey(filepath.Join(f.dir, clusterSecretsDir), f.controller.controllerID(), false)
	for _, note := range notes {
		f.warn(note)
	}
	if err != nil {
		f.controller.addWarning("集群：主控密钥读不出来，连不上节点 | 错误=" + clusterErrorText(err, f.dir))
		return
	}
	f.keyMu.Lock()
	f.key = key
	f.keyMu.Unlock()
}

// controllerKey 返回主控密钥（还没有时为 nil）
func (f *clusterFleet) controllerKey() *fleet.ControllerKey {
	f.keyMu.Lock()
	defer f.keyMu.Unlock()
	return f.key
}

// checkModes 检查 runtime/cluster 下已有的节点管理目录与文件的权限（D45）：目录宽于 0700 的改为 0700、文件宽于 0600 的改为 0600，返回
// C1 的提示（名字为 runtime/cluster 下的相对路径）。不存在的不建，符号链接与类型不对的不碰（之后读的时候报错）
func (f *clusterFleet) checkModes() []string {
	var notes []string
	dir := func(rel string) bool {
		path := filepath.Join(f.dir, rel)
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return false
		}
		repaired, err := cluster.EnsureDir(path)
		if err != nil {
			return false
		}
		if repaired {
			notes = append(notes, clusterLogDirModeRepaired(filepath.ToSlash(rel)))
		}
		return true
	}
	file := func(rel string) {
		repaired, err := cluster.CheckFileMode(filepath.Join(f.dir, rel))
		if err == nil && repaired {
			notes = append(notes, clusterLogFileModeRepaired(filepath.ToSlash(rel)))
		}
	}
	entries := func(rel string, wantDir bool, suffix string) []string {
		list, err := os.ReadDir(filepath.Join(f.dir, rel))
		if err != nil {
			return nil
		}
		var names []string
		for _, entry := range list {
			if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() != wantDir || !strings.HasSuffix(entry.Name(), suffix) {
				continue
			}
			if strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			names = append(names, entry.Name())
		}
		return names
	}
	if dir(clusterSecretsDir) {
		file(filepath.Join(clusterSecretsDir, fleet.ControllerKeyFile))
		file(filepath.Join(clusterSecretsDir, fleet.ControllerKeyFile+".pub"))
		nodeSecrets := filepath.Join(clusterSecretsDir, clusterNodeSecretsDir)
		if dir(nodeSecrets) {
			for _, name := range entries(nodeSecrets, false, ".json") {
				file(filepath.Join(nodeSecrets, name))
			}
		}
	}
	file(clusterKnownHostsFile)
	if dir(clusterNodesDir) {
		for _, name := range entries(clusterNodesDir, true, "") {
			if dir(filepath.Join(clusterNodesDir, name)) {
				file(filepath.Join(clusterNodesDir, name, clusterProvisionFile))
			}
		}
	}
	if dir(clusterBundlesDir) {
		for _, name := range entries(clusterBundlesDir, false, "") {
			file(filepath.Join(clusterBundlesDir, name))
		}
	}
	file(fleet.AuditFile)
	file(fleet.AuditFile + ".1")
	return notes
}

// markInterrupted 处理主控启动时停下的装机（这时没有装机在跑）：provision.json 里停在 running 的步骤（与没有失败却没做完的第一步）标为
// 失败、类别 interrupted 并写回；记录为装机中的改成装机失败，写 L34（原因：被中断的为“中断：主控重启或关闭了主控模式”，之前已经失败的
// 为那一步的原因）。记录为装机中而 provision.json 没有或读不出来时按全新的进度标中断（第一步）；步骤都做完了（装机收尾、记录改成就绪
// 之前停下）时把最后一步标为中断，L34 写这一步，重试从它起跑、跑完照常收尾。返回处理之后的记录
func (f *clusterFleet) markInterrupted(id string, record cluster.NodeRecord) cluster.NodeRecord {
	now := f.now()
	path := f.provisionPath(id)
	progress, exists, err := fleet.ReadProgress(path)
	provisioning := record.State == cluster.NodeRecordProvisioning
	if err != nil || !exists {
		if !provisioning {
			return record
		}
		progress = fleet.NewProgress()
	}
	changed := progress.MarkInterrupted(now)
	if _, _, failed := progress.FirstFailed(); provisioning && !failed {
		// MarkInterrupted 之后仍没有失败的步骤：16 步都做完了（done 或 skipped）
		last := &progress.Steps[len(progress.Steps)-1]
		if last.Started.IsZero() {
			last.Started = now
		}
		last.State, last.Category, last.Error, last.Finished = fleet.StepFailed, fleet.CategoryInterrupted, fleet.InterruptedText, now
		progress.Updated = now
		changed = true
	}
	if changed || !exists || err != nil {
		if _, dirErr := cluster.EnsureDir(filepath.Dir(path)); dirErr == nil {
			if writeErr := fleet.WriteProgress(path, progress); writeErr != nil {
				f.controller.addWarning("集群：节点 " + record.Name + " 的装机进度写不进去 | 错误=" + clusterErrorText(writeErr, f.dir))
			}
		}
	}
	if !provisioning {
		return record
	}
	step, reason := fleet.StepProbe, clusterInterruptedReason
	if _, failed, ok := progress.FirstFailed(); ok {
		step = failed.Name
		if failed.Category != fleet.CategoryInterrupted && failed.Error != "" {
			reason = failed.Error
		}
	}
	err = f.controller.updateNodeRecord(id, func(current *cluster.NodeRecord) bool {
		if current.State != cluster.NodeRecordProvisioning {
			return false
		}
		current.State = cluster.NodeRecordProvisionFailed
		return true
	})
	if err == nil || !errors.Is(err, errClusterNodeUnknown) {
		record.State = cluster.NodeRecordProvisionFailed
	}
	f.controller.logLine("WARN", clusterLogProvisionFailed(record.Name, step, reason))
	return record
}

// clusterLocalSampler 为服务器页“本机”一行的指标（D42，只作参考：C3 不改主控自己的上限、不调主控浏览器的优先级）：主控所在机器的
// 机器指标（与节点状态的 host 同样读 /proc）与本机号池的账户、Worker 计数，每个采样周期一次
type clusterLocalSampler struct {
	cpu clusterCPUSampler

	mu       sync.Mutex
	host     *cluster.HostStats
	accounts *cluster.AccountCounts
	workers  *cluster.WorkerCounts
	at       time.Time
}

// clusterLocalSnapshot 为“本机”一行最近一次的采样
type clusterLocalSnapshot struct {
	Host     *cluster.HostStats
	Accounts *cluster.AccountCounts
	Workers  *cluster.WorkerCounts
	At       time.Time
}

// startLocalSampler 启动“本机”一行的采样协程：立即采一次，之后每个周期一次
func (f *clusterFleet) startLocalSampler() {
	appDir := filepath.Dir(filepath.Dir(f.dir))
	if absolute, err := filepath.Abs(appDir); err == nil {
		appDir = absolute
	}
	camoufoxDirs := clusterCamoufoxDirs(appDir)
	f.goFleet(nil, func(ctx context.Context) {
		ticker := time.NewTicker(f.interval())
		defer ticker.Stop()
		for {
			f.sampleLocal(ctx, appDir, camoufoxDirs)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

// sampleLocal 采一次“本机”的指标
func (f *clusterFleet) sampleLocal(ctx context.Context, appDir string, camoufoxDirs []string) {
	now := f.now()
	host := f.local.cpu.sample(now, appDir, camoufoxDirs)
	var accounts *cluster.AccountCounts
	var workers *cluster.WorkerCounts
	if manager := f.controller.manager; manager != nil {
		accounts, workers, _ = manager.nodeServiceCounts(ctx)
	}
	f.local.mu.Lock()
	f.local.host, f.local.accounts, f.local.workers, f.local.at = host, accounts, workers, now
	f.local.mu.Unlock()
}

// localSnapshot 返回“本机”一行最近一次的采样
func (f *clusterFleet) localSnapshot() clusterLocalSnapshot {
	f.local.mu.Lock()
	defer f.local.mu.Unlock()
	return clusterLocalSnapshot{Host: f.local.host, Accounts: f.local.accounts, Workers: f.local.workers, At: f.local.at}
}

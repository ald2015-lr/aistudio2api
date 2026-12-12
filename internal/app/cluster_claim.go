package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 节点的认领与状态（节点内部接口 /internal/cluster/v1/ 的 claim 与 status，见 api.ClusterInternalHandler；主控的调用方在 C3）：
//   - 第一次认领（节点还是惰性实例）：校验 → 对账（reconcileAssignment：不归本机或 epoch 更小的账户目录移进 stale，固定条目一并释放）→
//     设好本机端口（setClusterPorts，装配之前，H §4.6）→ switchGeneration 换上真实账户目录的实例、按 AUTO_START 启动 → applyLiveConfig（D19）。
//     对账或装配失败时保持惰性（L9），主控可以再发；
//   - 已认领（运行中）再收到认领：只重设本机端口、按 epoch 表与账户目录对照差异（不移动文件、不重新装配，D5）：不再分配给本机的账户照常
//     运行，在 unowned 里报告、留待主控迁出（L8，去重）；分配版本变了写 L7；
//   - 节点“持有”的账户为 epoch 表里 active、账户目录里也在的（clusterHeldAccounts）：对账为分配给本机却不在的账户保留 active 记录，账户目录
//     被手动删掉（运行中目录扫描随之把账户卸下）也不改 epoch 表；这些账户按 missing 报告，不算进分配摘要（与主控的摘要因此不同，主控据此
//     重发认领）；
//   - 认领逐次进行：进行中再来的认领回 409 node_busy（node.mu.TryLock，D24）；状态查询不取 node.mu，认领装配期间照常回答。
//
// 锁序：node.mu → manager.startMu → manager.mu（switchGeneration）；持有 startMu 时不取 node.mu。认领的装配只由进程退出取消
// （beginShutdown → switchCancel），停止按钮不取消它，只让认领之后不按 AUTO_START 启动（D22：停止计数在认领一开始、对账之前读）

// 节点内部接口的错误（管理接口的约定：中文文案，snake_case 代码）
var (
	errClusterNodeBusy = &adminOperationError{
		status: http.StatusConflict, code: "node_busy", message: "集群节点：正在认领或迁移，稍后重试",
	}
	errClusterControllerMismatch = &adminOperationError{
		status: http.StatusConflict, code: "controller_mismatch", message: "集群：认领来自另一个主控",
	}
	errClusterAssignVersionOlder = &adminOperationError{
		status: http.StatusConflict, code: "assign_version_older", message: "集群：分配版本比本机已认领的旧",
	}
	// errClusterShuttingDown 为认领的装配被进程退出打断（或进程已经在退出）：认领失败、保持惰性
	errClusterShuttingDown = errors.New("进程正在退出")
)

// clusterProtoMismatchError 为对端的协议主版本与本机不同（或写法不对）：409 proto_mismatch
func clusterProtoMismatchError() error {
	return &adminOperationError{
		status: http.StatusConflict, code: "proto_mismatch", message: "集群：协议主版本不同（本机 " + cluster.ProtoVersion() + "）",
	}
}

// clusterNodeInertClaimError 为永久惰性的节点收到认领：409 node_inert（原因写中文名）
func clusterNodeInertClaimError(reason string) error {
	return &adminOperationError{
		status: http.StatusConflict, code: "node_inert", message: "集群节点：节点保持惰性（" + clusterInertLabels[reason] + "），不接受认领",
	}
}

// clusterClaimInvalidError 为认领校验不过：400 invalid_request（文案为 Claim.Validate 的错误，只回显账户 ID 与端口）
func clusterClaimInvalidError(err error) error {
	return &adminOperationError{status: http.StatusBadRequest, code: "invalid_request", message: err.Error()}
}

// clusterClaimFailedError 为认领失败（对账或装配真实实例失败）：500 claim_failed，reason 不带绝对路径
func clusterClaimFailedError(reason string) error {
	return &adminOperationError{
		status: http.StatusInternalServerError, code: "claim_failed", message: "集群节点：认领失败：" + reason,
	}
}

// clusterNodeService 为节点内部接口的实现（api.ClusterNodeService；迁出、取包与迁入在 C4）
type clusterNodeService struct {
	manager *runtimeManager
}

// ClusterStatus 返回节点状态（见 nodeStatus）
func (service clusterNodeService) ClusterStatus(ctx context.Context, probe cluster.StatusRequest) (cluster.NodeStatus, error) {
	return service.manager.nodeStatus(ctx, probe)
}

// ClusterClaim 处理认领（见 handleClaim）
func (service clusterNodeService) ClusterClaim(ctx context.Context, claim cluster.Claim) (cluster.ClaimResult, error) {
	return service.manager.handleClaim(ctx, claim)
}

// clusterCheckPeer 校验主控 ID 与协议版本（认领一定带，状态查询写了才校验）：主控 ID 与节点身份里的不同回 409 controller_mismatch，
// 协议主版本不同或写法不对回 409 proto_mismatch
func (node *clusterNodeRuntime) clusterCheckPeer(controllerID, proto string, required bool) error {
	if (required || controllerID != "") && controllerID != node.identity.ControllerID {
		return errClusterControllerMismatch
	}
	if (required || proto != "") && !cluster.ProtoCompatible(proto) {
		return clusterProtoMismatchError()
	}
	return nil
}

// handleClaim 处理认领（见本文件开头）：校验（400 invalid_request；永久惰性 409 node_inert；主控 ID、协议版本 409）→ node.mu.TryLock
// （认领进行中 409 node_busy）→ 还没认领时对账、设端口、换上真实实例；已认领时只重设端口、对照差异。错误文案不带绝对路径与令牌。
// 认领不随请求取消（主控的客户端断开、超时时节点照样做完，主控之后查询状态或重发认领）：装配只由进程退出取消
func (manager *runtimeManager) handleClaim(_ context.Context, claim cluster.Claim) (cluster.ClaimResult, error) {
	node := manager.cluster.nodeRuntime()
	if node == nil {
		return cluster.ClaimResult{}, errClusterOff
	}
	if err := claim.Validate(); err != nil {
		return cluster.ClaimResult{}, clusterClaimInvalidError(err)
	}
	if node.inert != clusterInertUnclaimed || node.kernel == nil {
		return cluster.ClaimResult{}, clusterNodeInertClaimError(node.inert)
	}
	if err := node.clusterCheckPeer(claim.ControllerID, claim.ClusterProto, true); err != nil {
		return cluster.ClaimResult{}, err
	}
	if !node.mu.TryLock() {
		return cluster.ClaimResult{}, errClusterNodeBusy
	}
	defer node.mu.Unlock()
	if node.claimed.Load() {
		return manager.reclaim(node, claim)
	}
	return manager.firstClaim(node, claim)
}

// firstClaim 为第一次认领（调用方持有 node.mu，节点还是惰性实例）：读停止计数 → 对账 → 设好本机端口 → 换上真实实例（switchGeneration，
// 换上时写 L6）→ 应用期间保存的热更新（D19）。认领期间（对账、设端口、装配）按了停止的，认领照常完成、不按 AUTO_START 启动（D22）。对账
// 或装配失败时写 L9、回 500 claim_failed，节点保持惰性（已经移进 stale 的目录与设好的端口留着：惰性实例没有账户，下一次认领照常对账、重设）
func (manager *runtimeManager) firstClaim(node *clusterNodeRuntime, claim cluster.Claim) (cluster.ClaimResult, error) {
	// 从这里起按了停止的，认领之后不按 AUTO_START 启动（对账可能要移动、复制账户目录，不能等到装配时才读）
	stops := manager.intent.stops.Load()
	if hook := node.claimHook; hook != nil {
		hook()
	}
	kernel := node.kernel
	before := kernel.epochs.Snapshot()
	reconciled, err := reconcileAssignment(kernel, manager.proxyPool, claim.Assigned(), node.now(),
		func(level, message string) { manager.requests.log("auth", level, message) })
	if err != nil {
		reason := kernel.errorText(err)
		node.logLine("WARN", clusterLogNodeClaimFailed(reason))
		return cluster.ClaimResult{}, clusterClaimFailedError(reason)
	}
	// 本机端口在装配之前设好（H §4.6）：真实实例装配时固定分配按认领的端口挑与暂停
	manager.proxyPool.setClusterPorts(claim.Ports())
	// 换上真实实例之前存好认领：状态查询读到 claimed 为真时 assign 一定在
	stored := claim
	node.assign.Store(&stored)
	// L6 在换上真实实例的那一刻写（按 AUTO_START 启动的几行之前）
	claimed := func() {
		node.logLine("INFO", clusterLogNodeClaimed(len(reconciled.Kept)+len(reconciled.Ahead), len(claim.Ports()), claim.AssignVersion))
	}
	if err := manager.switchGeneration(stops, claimed); err != nil {
		node.assign.Store(nil)
		reason := clusterErrorText(err, node.dir, node.realAuth, node.emptyAuth)
		node.logLine("WARN", clusterLogNodeClaimFailed(reason))
		return cluster.ClaimResult{}, clusterClaimFailedError(reason)
	}
	// 装配期间管理页保存的热更新（真实实例按保存之前读的配置装配）此时补上（D19）；startMu 已放开，仍在 node.mu 内
	manager.applyLiveConfig()
	return cluster.ClaimResult{
		NodeID: node.identity.NodeID, State: cluster.NodeStateClaimed, AssignVersion: claim.AssignVersion,
		AssignDigest: manager.nodeAssignDigest(node),
		Kept:         reconciled.Kept, Staled: clusterEpochRefs(reconciled.Staled, before), Ahead: clusterEpochRefs(reconciled.Ahead, before),
		Missing: reconciled.Missing, Recovered: reconciled.Recovered, Discarded: reconciled.Discarded,
		Staged: listStaged(node.realAuth),
	}, nil
}

// reclaim 为已认领（运行中）的节点再收到认领（调用方持有 node.mu，D5）：分配版本比已认领的旧时 409；扫描账户目录（失败时 500 claim_failed，
// 什么都不改）；重设本机端口（C1 的规则：移出的端口上的固定账户暂停使用，见 setClusterPorts），按 epoch 表与账户目录对照认领：本机持有
// （epoch 表里 active、账户目录里也在）且对上的 kept、本机更新的 ahead、分配了本机却没有持有的 missing（含 active 记录还在、目录却不在的）、
// 本机持有却不再分配（或主控的 epoch 更新）的 unowned。不移动文件、不对账、不重新装配：unowned 的账户照常运行，留待主控迁出
func (manager *runtimeManager) reclaim(node *clusterNodeRuntime, claim cluster.Claim) (cluster.ClaimResult, error) {
	current := node.assign.Load()
	if current != nil && claim.AssignVersion < current.AssignVersion {
		return cluster.ClaimResult{}, errClusterAssignVersionOlder
	}
	present, err := clusterPresentAccounts(node.realAuth)
	if err != nil {
		return cluster.ClaimResult{}, clusterClaimFailedError(clusterErrorText(err, node.dir, node.realAuth, node.emptyAuth))
	}
	manager.proxyPool.setClusterPorts(claim.Ports())
	held := clusterHeldAccounts(node.kernel.epochs.Snapshot(), present)
	assigned := claim.Assigned()
	result := cluster.ClaimResult{NodeID: node.identity.NodeID, State: cluster.NodeStateClaimed, AssignVersion: claim.AssignVersion}
	for accountID, want := range assigned {
		local, isHeld := held[accountID]
		switch {
		case isHeld && local == want:
			result.Kept = append(result.Kept, accountID)
		case isHeld && local > want:
			result.Ahead = append(result.Ahead, cluster.EpochRef{ID: accountID, LocalEpoch: local})
		case isHeld:
			result.Unowned = append(result.Unowned, cluster.EpochRef{ID: accountID, LocalEpoch: local})
		default:
			result.Missing = append(result.Missing, accountID)
		}
	}
	for accountID, local := range held {
		if _, isAssigned := assigned[accountID]; !isAssigned {
			result.Unowned = append(result.Unowned, cluster.EpochRef{ID: accountID, LocalEpoch: local})
		}
	}
	slices.Sort(result.Kept)
	slices.Sort(result.Missing)
	sortEpochRefs(result.Ahead)
	sortEpochRefs(result.Unowned)
	stored := claim
	node.assign.Store(&stored)
	if current == nil || claim.AssignVersion != current.AssignVersion {
		node.logLine("INFO", clusterLogNodeReclaimed(len(result.Kept)+len(result.Ahead), len(claim.Ports()), claim.AssignVersion))
	}
	if len(result.Unowned) > 0 {
		ids := make([]string, len(result.Unowned))
		for index, ref := range result.Unowned {
			ids[index] = ref.ID
		}
		// 主控在两边摘要不同期间每次查询状态都重发同一个认领：同一分配版本、同一组账户只写一次 L8
		key := strconv.FormatUint(claim.AssignVersion, 10) + "\n" + strings.Join(ids, "\n")
		if key != node.lastUnowned {
			node.lastUnowned = key
			node.logLine("WARN", clusterLogNodeUnowned(len(result.Unowned), claim.AssignVersion))
		}
	}
	result.AssignDigest = cluster.AssignmentDigest(held, manager.proxyPool.clusterPortCounts().Owned)
	result.Staged = listStaged(node.realAuth)
	return result, nil
}

// switchGeneration 把节点的惰性实例换成真实账户目录的实例（第一次认领时 firstClaim 在 node.mu 内调用，D22）：startMu 内（与启动生成服务、
// 监督器互斥）去掉惰性实例的账户目录覆盖、改回暂存的认证文件状态记录，按 .env 与命令行覆盖读配置、装配（入口守卫为节点内核）、换上，
// 置位已认领并调用 claimed（写 L6），再按 AUTO_START 启动，最后关闭惰性实例（在真实实例装配之后：惰性实例的编号不是最新的，关闭时只删除
// 已有的记录，此时真实实例已经读走）。装配只由进程退出取消（switchCancel）。stops 为认领一开始读的停止计数：认领期间按了停止（计数变了）
// 时认领照常完成、不按 AUTO_START 启动；开始启动之后按停止的经 startCancel 取消这次启动，与 startServiceWith 相同。装配失败时退回惰性
// （账户目录覆盖与暂存都恢复），返回错误。不经 StartService：那会重新装配一次，startMu 也不可重入
func (manager *runtimeManager) switchGeneration(stops uint64, claimed func()) error {
	node := manager.cluster.nodeRuntime()
	if node == nil {
		return errClusterOff
	}
	manager.startMu.Lock()
	defer manager.startMu.Unlock()
	manager.mu.Lock()
	if manager.shuttingDown {
		manager.mu.Unlock()
		return errClusterShuttingDown
	}
	assembleCtx, assembleCancel := context.WithCancel(manager.lifecycle)
	manager.switchCancel = assembleCancel
	inert := manager.current
	manager.mu.Unlock()
	defer func() {
		manager.mu.Lock()
		manager.switchCancel = nil
		manager.mu.Unlock()
		assembleCancel()
	}()

	manager.clusterAuth.Store(nil)
	if warning := restoreAuthFileStamps(); warning != "" {
		node.logLine("WARN", warning)
	}
	cfg, err := manager.loadServiceConfig()
	var next *runtimeGeneration
	if err == nil {
		next, err = manager.factory(assembleCtx, manager.lifecycle, cfg, manager.requests)
	}
	if assembleCtx.Err() != nil {
		if err == nil {
			_ = next.Close()
		}
		err = errClusterShuttingDown
	}
	if err != nil {
		// 退回惰性：账户目录覆盖改回 empty-auth，认证文件状态记录按启动时的规则再暂存
		empty := node.emptyAuth
		manager.clusterAuth.Store(&empty)
		if warning := holdAuthFileStamps(); warning != "" {
			node.logLine("WARN", warning)
		}
		return err
	}

	// 换上真实实例（清掉 boot；节点的入口守卫已在装配时按内核接好，refreshGateLocked 什么也不做）
	manager.installGeneration(next)
	node.claimed.Store(true)
	if claimed != nil {
		claimed()
	}
	manager.applyUltraExclusive(cfg.UltraExclusive)
	manager.applyStreamDataHeartbeat(cfg.StreamDataHeartbeat)
	manager.applyOmniIgnoreSystemPrompt(cfg.OmniIgnoreSystemPrompt)
	manager.applyMediaSettings(cfg.Media)
	inert.cancelLifecycle()

	if cfg.AutoStart {
		// 与 startServiceWith 在同一把锁内检查：认领期间（对账、设端口、装配）按了停止或进程开始退出时不启动；否则设置“期望运行”并登记
		// 取消句柄（之后按停止的经 startCancel 取消这次启动）
		manager.mu.Lock()
		start := !manager.shuttingDown && manager.intent.stops.Load() == stops
		var launchCtx context.Context
		var launchCancel context.CancelFunc
		if start {
			manager.intent.running.Store(true)
			launchCtx, launchCancel = context.WithCancel(manager.lifecycle)
			manager.startCancel = launchCancel
		}
		manager.mu.Unlock()
		if start {
			manager.requests.log("service", "INFO", "自动启动生成服务 | AUTO_START=true")
			if _, startErr := next.admin.StartService(launchCtx); startErr != nil && launchCtx.Err() == nil {
				logAutoStartFailure(manager, startErr)
			}
			manager.finishStart(launchCancel)
		}
	}
	if err := inert.Close(); err != nil {
		manager.requests.log("service", "WARN", "旧生成服务关闭失败 | 错误="+err.Error())
	}
	return nil
}

// nodeStatus 返回节点状态（不取 node.mu：认领装配期间照常回答；只读原子量、epoch 表的快照与 IP 池的端口计数，不取走待上报的端口变化；
// 已认领时为分配摘要扫一遍账户目录，只列目录，与目录扫描的一轮相同）。写了主控 ID 或协议版本时校验（409，与认领相同）。C3 另报：
// 写了 ack_seq 时先删掉主控已经记下的端口变化，再照读还没有确认收到的（nodeStatusPorts，D14）；机器指标（读不出来时没有）；号池的账户、
// Worker 与进行中的请求数（读不出来时没有，D13）；已应用的浏览器 nice（还没收到 node-settings 时没有）；管理监听是否在回环地址
func (manager *runtimeManager) nodeStatus(ctx context.Context, probe cluster.StatusRequest) (cluster.NodeStatus, error) {
	node := manager.cluster.nodeRuntime()
	if node == nil {
		return cluster.NodeStatus{}, errClusterOff
	}
	if err := node.clusterCheckPeer(probe.ControllerID, probe.ClusterProto, false); err != nil {
		return cluster.NodeStatus{}, err
	}
	now := node.now()
	status := cluster.NodeStatus{
		NodeID: node.identity.NodeID, ClusterProto: cluster.ProtoVersion(), Version: nodeVersion(),
		State: cluster.NodeStateInert, InertReason: node.reason(), Service: manager.serviceState(),
		Time: now.UTC(), BootMS: now.Sub(node.started).Milliseconds(),
	}
	status.Ports = manager.nodeStatusPorts(probe.AckSeq)
	if node.claimed.Load() {
		status.State = cluster.NodeStateClaimed
		if assign := node.assign.Load(); assign != nil {
			status.AssignVersion = assign.AssignVersion
		}
		status.AssignDigest = manager.nodeAssignDigest(node)
	}
	status.Staged = listStaged(node.realAuth)
	status.Host = node.nodeHostStats()
	status.Accounts, status.Workers, status.Inflight = manager.nodeServiceCounts(ctx)
	if nice, ok := node.browserNice(); ok {
		status.BrowserNice = &nice
	}
	status.ListenLoopback = manager.nodeListenLoopback()
	return status, nil
}

// nodeAssignDigest 为节点的分配摘要（cluster.AssignmentDigest：节点持有的账户——epoch 表里 active、账户目录里也在——与 IP 池里本机拥有的
// 端口）。主控按归属表算的 Tables.Digest(节点 ID) 与它相同，当且仅当节点按认领持有账户与端口；有 Missing（含 active 记录还在、账户目录却
// 不在的）、Ahead 的账户时两者不同（主控据此重发认领）。扫描账户目录失败时为空（与主控的一定不同；重发的认领回 500，带上原因）
func (manager *runtimeManager) nodeAssignDigest(node *clusterNodeRuntime) string {
	present, err := clusterPresentAccounts(node.realAuth)
	if err != nil {
		return ""
	}
	return cluster.AssignmentDigest(clusterHeldAccounts(node.kernel.epochs.Snapshot(), present), manager.proxyPool.clusterPortCounts().Owned)
}

// clusterPresentAccounts 返回账户目录下现有的账户目录名（识别规则与认领对账相同：DiscoverDirectories，只看账户目录下一层，点开头的不算；
// 账户目录不存在时为空）
func clusterPresentAccounts(authRoot string) (map[string]bool, error) {
	directories, err := aistudio.NewAccountStore(authRoot).DiscoverDirectories()
	if err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(directories))
	for _, directory := range directories {
		if filepath.Dir(directory) == authRoot {
			present[filepath.Base(directory)] = true
		}
	}
	return present, nil
}

// clusterHeldAccounts 返回节点持有的账户 → 本机 epoch：epoch 表快照里 active、账户目录里也在（present）的
func clusterHeldAccounts(snapshot map[string]cluster.EpochEntry, present map[string]bool) map[string]uint64 {
	held := make(map[string]uint64, len(snapshot))
	for accountID, entry := range snapshot {
		if entry.State == cluster.EpochActive && present[accountID] {
			held[accountID] = entry.Epoch
		}
	}
	return held
}

// nodeRuntime 返回节点的运行状态；不是节点（含 nil 接收者）时为 nil
func (state *clusterRuntime) nodeRuntime() *clusterNodeRuntime {
	if state == nil {
		return nil
	}
	return state.node
}

// clusterEpochRefs 返回 ids 各自在 before（对账之前的 epoch 表快照）里的 epoch：那时是 active 的带它的 epoch，否则为 0（没有记录或已迁出）
func clusterEpochRefs(ids []string, before map[string]cluster.EpochEntry) []cluster.EpochRef {
	refs := make([]cluster.EpochRef, 0, len(ids))
	for _, accountID := range ids {
		ref := cluster.EpochRef{ID: accountID}
		if entry, ok := before[accountID]; ok && entry.State == cluster.EpochActive {
			ref.LocalEpoch = entry.Epoch
		}
		refs = append(refs, ref)
	}
	sortEpochRefs(refs)
	return refs
}

// sortEpochRefs 按账户 ID 排序
func sortEpochRefs(refs []cluster.EpochRef) {
	slices.SortFunc(refs, func(a, b cluster.EpochRef) int { return strings.Compare(a.ID, b.ID) })
}

// clusterStagedTimeLayout 为暂存目录名里的时刻（见 stageDirectory）
const clusterStagedTimeLayout = "20060102T150405Z"

// listStaged 列出账户目录下暂存里等分配的账户（auth/.staging/<账户 ID>.<UTC 时刻>[-N]，见 stageDirectory）：按账户 ID、时刻排序；
// 名字解析不了、不是目录的跳过；没有暂存目录或读不出来时为空
func listStaged(authRoot string) []cluster.StagedRef {
	entries, err := os.ReadDir(filepath.Join(authRoot, clusterStagingDir))
	if err != nil {
		return nil
	}
	var staged []cluster.StagedRef
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if accountID, at, ok := parseStagedName(entry.Name()); ok {
			staged = append(staged, cluster.StagedRef{ID: accountID, At: at})
		}
	}
	slices.SortFunc(staged, func(a, b cluster.StagedRef) int {
		if order := strings.Compare(a.ID, b.ID); order != 0 {
			return order
		}
		return a.At.Compare(b.At)
	})
	return staged
}

// parseStagedName 解析暂存目录名 <账户 ID>.<20060102T150405Z>[-N]（N 为 2 起的重名序号）：账户 ID 合规、时刻写法对
func parseStagedName(name string) (string, time.Time, bool) {
	index := strings.LastIndexByte(name, '.')
	if index <= 0 {
		return "", time.Time{}, false
	}
	accountID, stamp := name[:index], name[index+1:]
	if base, suffix, found := strings.Cut(stamp, "-"); found {
		if number, err := strconv.Atoi(suffix); err != nil || number < 2 || strconv.Itoa(number) != suffix {
			return "", time.Time{}, false
		}
		stamp = base
	}
	at, err := time.Parse(clusterStagedTimeLayout, stamp)
	if err != nil || cluster.ValidAccountID(accountID) != nil {
		return "", time.Time{}, false
	}
	return accountID, at.UTC(), true
}

// nodeVersionOnce 与 nodeVersionValue 为 nodeVersion 只算一次的结果
var (
	nodeVersionOnce  sync.Once
	nodeVersionValue cluster.NodeVersion
)

// nodeVersion 返回节点程序的版本（进程里只算一次）：可执行文件的 sha256（读不出来时为空）、构建时的提交与是否有未提交的改动（构建信息里
// 没有时为空与假）
func nodeVersion() cluster.NodeVersion {
	nodeVersionOnce.Do(func() {
		var version cluster.NodeVersion
		if path, err := os.Executable(); err == nil {
			if file, err := os.Open(path); err == nil {
				hash := sha256.New()
				if _, err := io.Copy(hash, file); err == nil {
					version.SHA256 = hex.EncodeToString(hash.Sum(nil))
				}
				_ = file.Close()
			}
		}
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, setting := range info.Settings {
				switch setting.Key {
				case "vcs.revision":
					version.Revision = setting.Value
				case "vcs.modified":
					version.Modified = setting.Value == "true"
				}
			}
		}
		nodeVersionValue = version
	})
	return nodeVersionValue
}

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控把设置同步到节点、下发浏览器 nice（C3 提交 7，N20、D9、D10、D33、D34、D48）：
//   - 主控的设置（clusterFleetSettings：容量公式的三个参数、主控的各号池上限与浏览器 nice）在节点管理启动时按 .env 读，之后管理页每次
//     保存设置、设置接口每次写了 .env 都换成新的（settingsChanged，热生效：节点容量、“容量太小”告警与下发的 nice 都按新的算），2 秒内
//     没有再保存时同步一次到全部节点（D48）。同步本身每次按 .env 读主控的配置（syncConfig，与装机写节点 .env 的来源相同）；
//   - 同步在 JSON 层合并（overlaySettings，N20）：经节点的 API 连接池 GET 节点的 /api/config，主控的同一个对象去掉节点专属、只读与容量
//     字段覆盖上去（节点没有的键不带），容量字段按这台节点的容量缩放（D34），有改了的键才 PUT（没有要改的不重写节点的 .env）。节点的
//     管理令牌被拒（401、403）时经分发器重新读一次（read-admin-token，校验之后存进节点秘密；装机的 connect 一步里先登记进这次装机的
//     打码器）再试一次；
//   - 触发：主控保存（防抖 2 秒）、容量覆盖值（这一台，立即）、装机的 connect 一步（第一次，只警告）、节点进程重启与重新连上（每台每 30 秒
//     至多一次）、POST /api/cluster/settings/sync（全部，同步进行）。装机中、删除中的节点不同步；自动同步另跳过没有连着的（重新连上时
//     同步）、还没有读到管理令牌的（装机重试到 connect 一步时同步）与节点 ID 还没有核对过的节点（还没有收到状态，或最近一次状态报的节点
//     ID 与登记的不同：节点端口上回答的不一定是这台节点，管理令牌与代理凭据不能发过去；节点 ID 相符的状态回来时按重新连上同步）；
//   - nice 只经 node-settings 下发（D10）：connect 时、每次状态的回显与期望不同时（每次状态至多发一次）、改了 CLUSTER_BROWSER_NICE 时；
//   - 日志与结果只写键名（SYNC4）：L43 每次同步一行（改了至少一台、失败了至少一台或手动同步时），L44 每台失败一行；取值、节点回答的原文、
//     地址与令牌都不写。代理凭据只在到节点的隧道里传。
//
// 集群模式关闭时没有节点管理，这里的一切都不会发生（§0.10）

const (
	// clusterSyncDebounce 为主控保存设置之后等多久同步（这期间再保存时从最后一次重新算，D48）
	clusterSyncDebounce = 2 * time.Second
	// clusterSyncNodeTimeout 为一台节点一次同步的期限（读设置、可能的重新读管理令牌与改设置合起来）
	clusterSyncNodeTimeout = 30 * time.Second
	// clusterSyncAutoInterval 为节点进程重启、重新连上触发的同步的最小间隔（每台，D48）
	clusterSyncAutoInterval = 30 * time.Second
	// clusterConfigPath 为节点的管理接口里的设置
	clusterConfigPath = "/api/config"
	// clusterNodeSettingsPath 为节点内部接口的 node-settings（D10）
	clusterNodeSettingsPath = "/internal/cluster/v1/node-settings"
	// clusterNiceTimeout 为一次 node-settings 的期限；clusterNiceBodyLimit 为它的回答的上限
	clusterNiceTimeout   = 5 * time.Second
	clusterNiceBodyLimit = 64 << 10
	// clusterSyncFailedCode 为手动同步有节点失败时审计 settings.sync 的错误码
	clusterSyncFailedCode = "cluster_sync_failed"
	// clusterNodeUnreachableCode 为手动同步与查看节点时连不上的节点的错误码（§0.8 的表）
	clusterNodeUnreachableCode = "cluster_node_unreachable"
)

// 同步的起因（api.ClusterSyncNode.Reason）
const (
	clusterSyncReasonSave      = "save"
	clusterSyncReasonManual    = "manual"
	clusterSyncReasonCapacity  = "capacity"
	clusterSyncReasonConnect   = "connect"
	clusterSyncReasonBoot      = "boot"
	clusterSyncReasonReconnect = "reconnect"
)

// syncNodeOnlyKeys 为节点自己的设置（监听地址、公开 API 密钥、账户目录）：主控的不覆盖上去，节点上的原样留着（节点也拒绝改它们，
// cluster_node_key_managed）
var syncNodeOnlyKeys = []string{"auth_states", "listen_addr", "proxy_api_key"}

// syncReadOnlyKeys 为 /api/config 里只读的字段（保存时忽略）：两边都去掉，不算改了
var syncReadOnlyKeys = []string{"active_listen_addr", "active_proxy_api_key", "management_restart_required",
	"service_restart_required", "tier_rule_hints", "invalid_config"}

// syncCapacityKeys 为各号池的 Worker 上限与预热并发：不照抄主控的，按节点的容量缩放（D34）
var syncCapacityKeys = []string{"warm_worker_limit", "max_active_workers", "warm_startup_concurrency", "ultra_warm_worker_limit",
	"ultra_max_active_workers", "pro_warm_worker_limit", "pro_max_active_workers", "extra_warm_worker_limit", "extra_max_active_workers"}

// clusterNodeErrorCodePattern 为节点错误回答里可以写进说明的错误码（C2 的 snake_case 码；别的写法不写）
var clusterNodeErrorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// clusterTransport 为轮询协程此刻连着的 API 连接（同步与 nice 用；没有连着时 fleetNode.transport 为 nil）
type clusterTransport struct {
	conn clusterNodeConn
}

// clusterSyncTarget 为一次同步要处理的一台节点
type clusterSyncTarget struct {
	node   *fleetNode
	record cluster.NodeRecord
	conn   clusterNodeConn
	reason string
}

// settingsChanged 为主控保存了设置（管理页保存、设置接口写了 .env 之后的热切换，saved 为 config.Load(.env)，见 applyClusterConfigLocked）：
// 换上新的主控设置、2 秒后同步一次（clusterFleet.settingsChanged）。不做 I/O、不阻塞（调用方持有 clusterSwitchMu）
func (controller *clusterControllerRuntime) settingsChanged(saved config.Config) {
	controller.fleet.settingsChanged(saved)
}

// settingsChanged 换上主控的新设置（容量参数、nice 与同步的来源：四个键的热生效），叫醒每台节点的轮询协程（重新算“容量太小”告警；
// nice 的回显与新的期望不同时下发），并让同步协程 2 秒后同步一次（再保存时从最后一次重新算，D48）。不做 I/O、不阻塞
func (f *clusterFleet) settingsChanged(saved config.Config) {
	f.storeSettings(saved)
	select {
	case f.syncKick <- struct{}{}:
	default:
	}
}

// storeSettings 换上主控的设置（saved 为 config.Load(.env)：不含命令行覆盖，与节点 .env 的来源相同，D9）并叫醒每台节点的轮询协程
func (f *clusterFleet) storeSettings(saved config.Config) {
	f.settings.Store(clusterSettingsOf(saved, &saved))
	for _, node := range f.nodeList() {
		node.wake()
	}
}

// clusterSettingsOf 返回主控设置：容量参数与 nice 按 cfg，同步的来源为 saved 的副本（nil 为读不出 .env）
func clusterSettingsOf(cfg config.Config, saved *config.Config) *clusterFleetSettings {
	settings := &clusterFleetSettings{capacity: capacityParamsOf(cfg), nice: cfg.Cluster.BrowserNiceValue()}
	if saved != nil {
		copied := *saved
		settings.saved = &copied
	}
	return settings
}

// syncDebounceInterval 返回保存之后等多久同步（只给测试的 syncDebounce 为 0 时为 2 秒）
func (f *clusterFleet) syncDebounceInterval() time.Duration {
	if f.syncDebounce > 0 {
		return f.syncDebounce
	}
	return clusterSyncDebounce
}

// startSyncLoop 启动同步协程（节点管理启动时，随它停止）：主控保存设置之后 2 秒（防抖）同步全部节点；容量覆盖值、节点进程重启与
// 重新连上要求的单台同步（requestSync）立即处理。同步本身在这个协程里逐次进行（一次之内各台并行），所以节点管理的协程数固定
func (f *clusterFleet) startSyncLoop() {
	f.goFleet(nil, func(ctx context.Context) {
		var timer *time.Timer
		var fire <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-f.syncKick:
				if timer != nil {
					timer.Stop()
				}
				timer = time.NewTimer(f.syncDebounceInterval())
				fire = timer.C
			case <-fire:
				timer, fire = nil, nil
				f.syncRun(ctx, nil, clusterSyncReasonSave, false)
			case <-f.syncNow:
				f.syncMu.Lock()
				pending := f.syncPending
				f.syncPending = nil
				f.syncMu.Unlock()
				if len(pending) > 0 {
					f.syncRun(ctx, pending, "", false)
				}
			}
		}
	})
}

// requestSync 要求同步一台节点（reason 为起因：容量覆盖值、节点进程重启、重新连上），由同步协程立即处理（不阻塞）
func (f *clusterFleet) requestSync(id, reason string) {
	f.syncMu.Lock()
	if f.syncPending == nil {
		f.syncPending = make(map[string]string)
	}
	f.syncPending[id] = reason
	f.syncMu.Unlock()
	select {
	case f.syncNow <- struct{}{}:
	default:
	}
}

// syncManual 为 POST /api/cluster/settings/sync：先按 .env 重新读主控的设置（读不出来时用现有的），再同步全部节点（同步进行，每台至多
// 30 秒、各台并行），连不上、还没有管理令牌与节点 ID 还没有核对过的节点在结果里写明原因；审计 settings.sync（有节点失败时 error
// cluster_sync_failed）
func (f *clusterFleet) syncManual(parent context.Context, meta api.ClusterRequestMeta) (api.ClusterSyncResult, error) {
	f.reloadSettings()
	ctx, done, ok := f.begin(parent)
	if !ok {
		return api.ClusterSyncResult{}, errClusterFleetUnavailable
	}
	defer done()
	results := f.syncRun(ctx, nil, clusterSyncReasonManual, true)
	code := ""
	if slices.ContainsFunc(results, func(result api.ClusterSyncNode) bool { return !result.OK }) {
		code = clusterSyncFailedCode
	}
	f.auditRequest(meta, "settings.sync", "", code, fleet.Entry{})
	return api.ClusterSyncResult{Nodes: results}, nil
}

// reloadSettings 按 .env 重新读主控的设置并换上（手动同步之前；读不出来时用现有的）。读与换在 clusterSwitchMu 内：保存设置写好 .env
// 之后在这把锁里换上新的设置（applyClusterConfigLocked → settingsChanged），不在锁里的话一次保存落在这里的读与换之间时，换上的是更旧的
// .env，四个键的热生效丢掉（nice 回到旧值、节点行的容量与告警按旧的参数），直到下一次保存。在 begin 之前拿锁：关闭主控模式在这把锁里
// 等节点管理的协程（begin 的 wg）退出
func (f *clusterFleet) reloadSettings() {
	manager := f.controller.manager
	if manager == nil {
		return
	}
	manager.clusterSwitchMu.Lock()
	defer manager.clusterSwitchMu.Unlock()
	saved, err := config.Load(manager.configPath)
	if err != nil {
		return
	}
	if hook := f.syncReloadHook; hook != nil {
		hook()
	}
	f.storeSettings(saved)
}

// syncRun 同步一批节点并写日志：only 为 nil 时为全部节点（起因 reason），否则只同步其中的节点（各自的起因）。装机中、删除中的节点不同步；
// 自动同步（manual 为假）另跳过没有连着、还没有管理令牌、节点 ID 还没有核对过的节点，手动同步把它们记为失败（连不上为
// cluster_node_unreachable）。各台并行、每台至多 30 秒；每台失败写 L44，改了至少一台、失败了至少一台或手动同步时写 L43（ctx 已经结束时
// 不写）。返回按添加的时刻排好的结果
func (f *clusterFleet) syncRun(ctx context.Context, only map[string]string, reason string, manual bool) []api.ClusterSyncNode {
	records := f.controller.nodeRecords()
	ids := sortedRecordIDs(records)
	slices.SortStableFunc(ids, func(a, b string) int { return records[a].AddedAt.Compare(records[b].AddedAt) })
	results := make([]api.ClusterSyncNode, 0, len(ids))
	var wg sync.WaitGroup
	slots := make([]*api.ClusterSyncNode, 0, len(ids))
	for _, id := range ids {
		record := records[id]
		why := reason
		if only != nil {
			requested, ok := only[id]
			if !ok {
				continue
			}
			why = requested
		}
		if record.State == cluster.NodeRecordProvisioning || record.State == cluster.NodeRecordDeleting {
			continue
		}
		node, known := f.lookup(id)
		var conn clusterNodeConn
		if known {
			if transport := node.transport.Load(); transport != nil {
				conn = transport.conn
			}
		}
		var failure *api.ClusterSyncNode
		switch {
		case conn == nil:
			failure = &api.ClusterSyncNode{ID: id, Name: record.Name, Reason: why, Code: clusterNodeUnreachableCode,
				Error: clusterNodeUnreachableText(record.Name)}
		case !nodeHasAdminToken(node):
			failure = &api.ClusterSyncNode{ID: id, Name: record.Name, Reason: why, Error: clusterSyncNoAdminTokenText}
		default:
			if problem := nodeIdentityProblem(node); problem != "" {
				failure = &api.ClusterSyncNode{ID: id, Name: record.Name, Reason: why, Error: problem}
			}
		}
		if failure != nil {
			if !manual {
				continue
			}
			failure.Time = f.now()
			if known {
				node.lastSync.Store(failure)
			}
			slots = append(slots, failure)
			continue
		}
		slot := &api.ClusterSyncNode{}
		slots = append(slots, slot)
		target := clusterSyncTarget{node: node, record: record, conn: conn, reason: why}
		wg.Add(1)
		go func() {
			defer wg.Done()
			*slot = f.syncTarget(ctx, target)
		}()
	}
	wg.Wait()
	for _, slot := range slots {
		results = append(results, *slot)
	}
	if ctx.Err() != nil {
		// 节点管理停止（关闭主控模式、进程退出）或手动同步的请求断开：这一次不写日志
		return results
	}
	ok, failed, restart, changed := 0, 0, 0, 0
	for _, result := range results {
		switch {
		case !result.OK:
			failed++
			f.controller.logLine("WARN", clusterLogNodeSyncFailed(result.Name, clusterSyncLogReason(result)))
		default:
			ok++
			if result.RestartRequired {
				restart++
			}
			if len(result.Changed) > 0 {
				changed++
			}
		}
	}
	if (manual && len(results) > 0) || changed > 0 || failed > 0 {
		f.controller.logLine("INFO", clusterLogSettingsSynced(ok, failed, restart))
	}
	return results
}

// clusterSyncNoAdminTokenText 为还没有读到节点管理令牌（装机停在 read-admin-token 之前）时同步失败的原因
const clusterSyncNoAdminTokenText = "还没有读到节点的管理令牌（装机没有完成）"

// clusterSyncLogReason 返回 L44 的原因：连不上的节点为“现在连不上”（结果里的说明已带节点名称），其余为结果里的说明
func clusterSyncLogReason(result api.ClusterSyncNode) string {
	if result.Code == clusterNodeUnreachableCode {
		return "现在连不上"
	}
	return result.Error
}

// nodeHasAdminToken 判断节点秘密里已经有管理令牌
func nodeHasAdminToken(node *fleetNode) bool {
	secrets := node.secrets.Load()
	return secrets != nil && secrets.AdminToken() != ""
}

// clusterSyncIDUnchecked 为没有节点状态、核对不了节点 ID 时同步失败的原因的后缀
const clusterSyncIDUnchecked = "（节点 ID 没有核对）"

// clusterSyncNoStatusText 为轮询协程连上了、还没有收到节点的状态（节点 ID 没有核对）时同步失败的原因
const clusterSyncNoStatusText = "还没有收到节点的状态" + clusterSyncIDUnchecked

// nodeIdentityProblem 返回不能把设置同步给这台节点的原因（空为可以）：要在节点端口上回答的确实是这台节点——最近一次状态报的节点 ID 与
// 登记的相同，之后也没有收到节点 ID 不同的回答（pollOnce）。没有状态时不同步：节点拒绝了状态查询的（409 proto_mismatch、
// controller_mismatch：轮询协程记下的 refusal）原因写那一种拒绝，否则写还没有收到状态，两种都带“节点 ID 没有核对”。节点 ID 不是秘密，
// 这只是弱的核对（见 docs/development.md）
func nodeIdentityProblem(node *fleetNode) string {
	live := &node.live
	live.mu.Lock()
	defer live.mu.Unlock()
	switch {
	case live.idMismatch || live.status != nil && live.status.NodeID != node.id:
		return clusterNodeIDMismatchText
	case live.status == nil && live.refusal != "":
		return live.refusal + clusterSyncIDUnchecked
	case live.status == nil:
		return clusterSyncNoStatusText
	}
	return ""
}

// syncTarget 同步一台节点（syncOne；轮询协程连着的 API 连接）
func (f *clusterFleet) syncTarget(ctx context.Context, target clusterSyncTarget) api.ClusterSyncNode {
	return f.syncOne(ctx, target.node, target.record, target.conn, target.reason, nil)
}

// syncOne 同步一台节点（同一台同时只有一次，至多 30 秒），记下结果（节点详情的 last_sync；成功时按结果更新“要重启”）。run 不为 nil 时
// 为装机的 connect 一步：调用方持有节点的操作锁、刚核对过节点 ID，重新读到的管理令牌登记进它的打码器（§0.9 第 6 条）
func (f *clusterFleet) syncOne(ctx context.Context, node *fleetNode, record cluster.NodeRecord, conn clusterNodeConn, reason string,
	run *provisionRun) api.ClusterSyncNode {
	node.syncMu.Lock()
	defer node.syncMu.Unlock()
	syncCtx, cancel := context.WithTimeout(ctx, clusterSyncNodeTimeout)
	defer cancel()
	result := f.syncVia(syncCtx, node, record, conn, reason, run)
	result.Time = f.now()
	if ctx.Err() == nil && syncCtx.Err() != nil && !result.OK {
		result.Error = "同步超过 30 秒没有完成"
	}
	node.lastSync.Store(&result)
	if result.OK {
		node.live.mu.Lock()
		node.live.restartRequired = result.RestartRequired
		node.live.mu.Unlock()
	}
	f.publishNodeEvent(node.id, "state")
	return result
}

// syncVia 经 conn 同步一台节点的设置（见本文件开头）：主控的设置（syncConfig）与 GET 节点的 /api/config → overlaySettings（容量字段按
// 同一份配置的容量参数缩放）→ 有改了的键才 PUT；restart_required 为节点
// 回答（PUT 的，没有 PUT 时为 GET 的）的 service_restart_required 或 management_restart_required。不在装机里（run 为 nil）时先核对
// 节点 ID（nodeIdentityProblem：不对时一个请求也不发，管理令牌不发给别的进程）。失败时 OK 为假、Error 为主控写的原因（不带节点回答的
// 原文与取值）
func (f *clusterFleet) syncVia(ctx context.Context, node *fleetNode, record cluster.NodeRecord, conn clusterNodeConn, reason string,
	run *provisionRun) api.ClusterSyncNode {
	result := api.ClusterSyncNode{ID: node.id, Name: record.Name, Reason: reason}
	fail := func(text string) api.ClusterSyncNode {
		result.Error = text
		return result
	}
	cfg, err := f.syncConfig()
	if err != nil {
		return fail(err.Error())
	}
	if !nodeHasAdminToken(node) {
		return fail(clusterSyncNoAdminTokenText)
	}
	if run == nil {
		if problem := nodeIdentityProblem(node); problem != "" {
			return fail(problem)
		}
	}
	source, err := syncObjectOf(runtimeConfigDTO(cfg))
	if err != nil {
		return fail("编码主控的设置失败")
	}
	request := &clusterConfigRequest{fleet: f, node: node, record: record, conn: conn, run: run}
	current, err := request.do(ctx, http.MethodGet, nil, "读节点的设置失败")
	if err != nil {
		return fail(err.Error())
	}
	body, changed := overlaySettings(source, current, f.syncCapacity(node, record, capacityParamsOf(cfg)))
	if len(changed) == 0 {
		result.OK, result.RestartRequired = true, syncRestartRequired(current)
		return result
	}
	data, err := json.Marshal(body)
	if err != nil {
		return fail("编码节点的设置失败")
	}
	defer cluster.ZeroBytes(data)
	answer, err := request.do(ctx, http.MethodPut, data, "改节点的设置失败")
	if err != nil {
		return fail(err.Error())
	}
	result.OK, result.Changed, result.RestartRequired = true, changed, syncRestartRequired(answer)
	return result
}

// syncConfig 返回同步的来源：主控的 config.Load(.env)（文件加进程环境变量，不含命令行覆盖：与管理页 GET /api/config 显示的、装机时写
// 节点 .env 的同一个来源，D9，所以装完之后的第一次同步没有要改的）；没有接上管理器时（测试直接构造的主控）为节点管理记下的设置
func (f *clusterFleet) syncConfig() (config.Config, error) {
	if manager := f.controller.manager; manager != nil {
		cfg, err := config.Load(manager.configPath)
		if err != nil {
			return config.Config{}, errors.New("读不出主控的 .env")
		}
		return cfg, nil
	}
	if saved := f.currentSettings().saved; saved != nil {
		return *saved, nil
	}
	return config.Config{}, errors.New("读不出主控的 .env")
}

// syncRestartRequired 判断节点的设置回答要求重启（生成服务或管理进程）
func syncRestartRequired(object map[string]any) bool {
	service, _ := object["service_restart_required"].(bool)
	management, _ := object["management_restart_required"].(bool)
	return service || management
}

// syncCapacity 返回写进节点设置的各号池 Worker 上限与预热并发（syncCapacityKeys）：节点的容量（覆盖值优先，否则按最近一次状态的机器
// 指标，没有时按预检读到的核数与内存，nodeCapacity）缩放主控的上限（D34）
func (f *clusterFleet) syncCapacity(node *fleetNode, record cluster.NodeRecord, params clusterCapacityParams) map[string]int {
	var host *cluster.HostStats
	node.live.mu.Lock()
	if status := node.live.status; status != nil {
		host = status.Host
	}
	node.live.mu.Unlock()
	capacity, _ := nodeCapacity(record, host, params)
	scaled, _ := cluster.ScaleLimits(params.limits, capacity)
	return syncCapacityFields(scaled)
}

// syncCapacityFields 返回各号池上限在 /api/config 里的键与取值（与 applyWorkerLimits 写的配置项相同）
func syncCapacityFields(limits cluster.WorkerLimits) map[string]int {
	return map[string]int{
		"warm_worker_limit": limits.Normal.Warm, "max_active_workers": limits.Normal.Max,
		"warm_startup_concurrency": limits.StartupConcurrency,
		"ultra_warm_worker_limit":  limits.Ultra.Warm, "ultra_max_active_workers": limits.Ultra.Max,
		"pro_warm_worker_limit": limits.Pro.Warm, "pro_max_active_workers": limits.Pro.Max,
		"extra_warm_worker_limit": limits.Extra.Warm, "extra_max_active_workers": limits.Extra.Max,
	}
}

// overlaySettings 在 JSON 层合并主控与节点的设置（N20）：节点对象去掉只读字段，主控对象去掉节点专属、只读与容量字段之后覆盖上去，再写入
// 算好的容量字段（capacity）；节点没有的键不带、不算改了（节点的程序比主控旧，还没有这一项：带上它也只会忽略，却每次同步都算改了、
// 重写节点的 .env），节点有而主控没有的键留着。比较之前两边的试用档两项没有时按默认值补上（/api/config 在 learn、7 时不返回它们：不补的话
// 主控改了时当成节点没有这一项、不同步，主控改回默认值时节点也改不回来）。返回要 PUT 的对象与改了的键名（按名字排序；取值按
// reflect.DeepEqual 比较，数字为 json.Number，按原文比较）
func overlaySettings(controller, node map[string]any, capacity map[string]int) (body map[string]any, changed []string) {
	current := maps.Clone(node)
	if current == nil {
		current = make(map[string]any)
	}
	normalizeTrialPlan(current)
	source := maps.Clone(controller)
	if source == nil {
		source = make(map[string]any)
	}
	normalizeTrialPlan(source)
	known := func(key string) bool {
		_, ok := current[key]
		return ok
	}
	body = make(map[string]any, len(current))
	for key, value := range current {
		if !slices.Contains(syncReadOnlyKeys, key) {
			body[key] = value
		}
	}
	for key, value := range source {
		if slices.Contains(syncNodeOnlyKeys, key) || slices.Contains(syncReadOnlyKeys, key) || slices.Contains(syncCapacityKeys, key) {
			continue
		}
		if known(key) {
			body[key] = value
		}
	}
	for _, key := range syncCapacityKeys {
		if value, ok := capacity[key]; ok && known(key) {
			body[key] = json.Number(strconv.Itoa(value))
		}
	}
	for key, value := range body {
		if !reflect.DeepEqual(current[key], value) {
			changed = append(changed, key)
		}
	}
	slices.Sort(changed)
	return body, changed
}

// normalizeTrialPlan 给没有试用档两项的设置对象补上默认值（learn、7；见 overlaySettings）
func normalizeTrialPlan(object map[string]any) {
	if _, ok := object["trial_plan_mode"]; !ok {
		object["trial_plan_mode"] = config.TrialPlanModeLearn
	}
	if _, ok := object["trial_plan_recheck_days"]; !ok {
		object["trial_plan_recheck_days"] = json.Number(strconv.Itoa(config.DefaultTrialPlanRecheckDays))
	}
}

// syncObjectOf 返回 value 编成 JSON 再按 decodeSyncObject 解出的对象（主控的设置与节点的回答同一种表示）
func syncObjectOf(value any) (map[string]any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	defer cluster.ZeroBytes(data)
	return decodeSyncObject(data)
}

// decodeSyncObject 把一个 JSON 对象解成 map（数字为 json.Number：按原文比较，不经 float64 变样）；不是恰好一个对象时报错
func decodeSyncObject(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, errors.New("不是一个 JSON 对象")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("不是一个 JSON 对象")
	}
	return object, nil
}

// clusterConfigRequest 为一次同步里对节点 /api/config 的请求（带管理令牌）：管理令牌被拒（401、403）时经分发器重新读一次再试，整次同步
// 至多重新读一次。run 为装机的 connect 一步（见 syncOne；同步协程与手动同步为 nil）
type clusterConfigRequest struct {
	fleet     *clusterFleet
	node      *fleetNode
	record    cluster.NodeRecord
	conn      clusterNodeConn
	run       *provisionRun
	refreshed bool
	// token 为最近一次请求带的管理令牌（被拒时按它判断要不要重新读）
	token string
}

// do 发一次请求（GET 或带 body 的 PUT），回答至多 4 MiB（D53），解成对象。错误为中文一句（action 开头；只带 HTTP 状态码与节点的错误码，
// 不带回答的原文、地址与令牌）
func (request *clusterConfigRequest) do(ctx context.Context, method string, body []byte, action string) (map[string]any, error) {
	for {
		status, data, code, err := request.send(ctx, method, body)
		if err != nil {
			return nil, fmt.Errorf("%s：%s", action, err.Error())
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			if request.refreshed {
				return nil, errors.New("节点的管理令牌不符（已重新读取，仍被拒绝）")
			}
			request.refreshed = true
			if err := request.fleet.refreshAdminToken(ctx, request.node, request.record, request.run, clusterOpSync, request.token); err != nil {
				return nil, errors.New("节点的管理令牌不符，重新读取失败：" + err.Error())
			}
			continue
		}
		if status != http.StatusOK {
			text := fmt.Sprintf("%s：节点回答 HTTP %d", action, status)
			if code != "" {
				text += "（" + code + "）"
			}
			return nil, errors.New(text)
		}
		object, err := decodeSyncObject(data)
		if err != nil {
			return nil, errors.New("节点设置的格式不对")
		}
		return object, nil
	}
}

// send 发一次请求，返回状态码、回答（200 时）与节点错误回答里的错误码（合规时）
func (request *clusterConfigRequest) send(ctx context.Context, method string, body []byte) (int, []byte, string, error) {
	secrets := request.node.secrets.Load()
	if secrets == nil || secrets.AdminToken() == "" {
		return 0, nil, "", errors.New(clusterSyncNoAdminTokenText)
	}
	target := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(request.record.NodePort)) + clusterConfigPath
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, "", errors.New("请求不对")
	}
	if body != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	request.token = secrets.AdminToken()
	httpRequest.Header.Set("X-Admin-Token", request.token)
	response, err := request.conn.RoundTrip(httpRequest)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, "", errors.New("超时或被中断")
		}
		return 0, nil, "", errors.New("连接节点出错")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, clusterNodeBodyLimit+1))
	switch {
	case err != nil:
		return 0, nil, "", errors.New("读回答出错")
	case len(data) > clusterNodeBodyLimit:
		return 0, nil, "", errors.New("节点的回答过长")
	case response.StatusCode != http.StatusOK:
		return response.StatusCode, nil, nodeErrorCode(data), nil
	}
	return response.StatusCode, data, "", nil
}

// nodeErrorCode 返回节点 {"error":{"code"}} 里的错误码（snake_case 才要，别的写法与原文都不要）
func nodeErrorCode(data []byte) string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil || !clusterNodeErrorCodePattern.MatchString(body.Error.Code) {
		return ""
	}
	return body.Error.Code
}

// refreshAdminToken 经分发器重新读节点的管理令牌（read-admin-token，D53 的校验：32 到 128 位、偶数长度的十六进制）并存进节点秘密
// （secrets/nodes/<id>.json）。used 为被节点拒绝的令牌：设置同步与查看节点可能同时要读，另一方正在读时等它读完，存着的已经不是 used 时
// 不再读。节点上有别的长操作（删除等）时不读：删除会删掉节点秘密，这里不能再写回去。拿着操作锁的这段时间里重启、
// 删除与装机重试回 409，说明按 op 写（clusterOpSync 为“正在同步设置”，clusterOpAdminToken 为“正在重新读取管理令牌”，见
// fleetNode.busyOp）。run 不为 nil 时为装机的 connect 一步：调用方已持有操作锁，
// 读到的令牌先登记进这次装机的打码器再存（之后几步的输出与失败原因照样打掉它）。错误不带令牌与绝对路径
func (f *clusterFleet) refreshAdminToken(ctx context.Context, node *fleetNode, record cluster.NodeRecord, run *provisionRun,
	op, used string) error {
	if run == nil {
		release, err := node.beginTokenRefresh(ctx, op, used)
		if err != nil || release == nil {
			return err
		}
		defer release()
		current, ok := f.controller.nodeRecord(node.id)
		if !ok || current.State == cluster.NodeRecordDeleting {
			return errors.New("节点记录不在了")
		}
		if op == clusterOpAdminToken {
			// 查看节点的每分钟一次从这里起算：操作锁被占着、没有去读的不算
			node.viewRefreshMu.Lock()
			node.viewRefreshAt = f.now()
			node.viewRefreshMu.Unlock()
		}
	}
	conn, release, err := f.opConn(ctx, node, record)
	if err != nil {
		return errors.New("连不上节点：" + clusterErrorText(err, f.roots()...))
	}
	defer release()
	captured, err := conn.ExecCapture(ctx, fleet.VerbReadAdminToken, nil, nil, 0)
	if err != nil {
		return errors.New("分发器命令 read-admin-token 失败：" + clusterErrorText(err, f.roots()...))
	}
	token := strings.TrimSpace(string(captured.Stdout))
	cluster.ZeroBytes(captured.Stdout)
	if captured.Exit != 0 {
		return fmt.Errorf("分发器命令 read-admin-token 失败（退出码 %d）", captured.Exit)
	}
	if !clusterAdminTokenPattern.MatchString(token) || len(token)%2 != 0 {
		return errors.New("节点的管理令牌格式不对")
	}
	secrets := node.secrets.Load()
	if secrets == nil {
		return errors.New("节点的秘密文件读不出来")
	}
	if run != nil {
		run.redactor.AddText(token)
	}
	updated := cluster.NewNodeSecrets(secrets.NodeToken(), secrets.APIKey(), token)
	if err := f.writeSecrets(node.id, updated); err != nil {
		return errors.New("节点秘密写不进去：" + clusterErrorText(err, f.dir))
	}
	node.secrets.Store(&updated)
	return nil
}

// beginTokenRefresh 拿节点的操作锁准备重新读管理令牌，返回放开它的 release。另一方（设置同步或查看节点）正在读时等它读完；存着的令牌已经
// 不是被拒的 used 时不用读，release 为 nil。操作锁被别的操作占着、等到 ctx 结束时返回错误
func (node *fleetNode) beginTokenRefresh(ctx context.Context, op, used string) (release func(), err error) {
	for {
		if secrets := node.secrets.Load(); secrets != nil && secrets.AdminToken() != used {
			return nil, nil
		}
		refresh := &clusterTokenRefresh{op: &clusterNodeOp{name: op, state: clusterOpRunning}, done: make(chan struct{})}
		node.refreshMu.Lock()
		locked := node.op.TryLock()
		if locked {
			node.tokenRefresh.Store(refresh)
		}
		pending := node.tokenRefresh.Load()
		node.refreshMu.Unlock()
		if locked {
			return func() {
				node.refreshMu.Lock()
				node.tokenRefresh.Store(nil)
				node.op.Unlock()
				node.refreshMu.Unlock()
				close(refresh.done)
			}, nil
		}
		if pending == nil {
			return nil, errors.New("节点上正在进行别的操作")
		}
		select {
		case <-pending.done:
		case <-ctx.Done():
			return nil, errors.New("超时或被中断")
		}
	}
}

// deliverNice 经 conn 给节点发 node-settings {"browser_nice":nice}（D10；节点令牌，5 秒超时）。节点只记在内存里并在状态里回显，主控按
// 回显补发。错误为中文一句（不带回答的原文与令牌）
func (f *clusterFleet) deliverNice(ctx context.Context, node *fleetNode, record cluster.NodeRecord, conn clusterNodeConn, nice int) error {
	secrets := node.secrets.Load()
	if secrets == nil || secrets.NodeToken() == "" {
		return errors.New("节点令牌缺失")
	}
	body, err := json.Marshal(cluster.NodeSettings{BrowserNice: &nice})
	if err != nil {
		return errors.New("编码 node-settings 失败")
	}
	requestCtx, cancel := context.WithTimeout(ctx, clusterNiceTimeout)
	defer cancel()
	target := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(record.NodePort)) + clusterNodeSettingsPath
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("node-settings 的请求不对")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(api.ClusterTokenHeader, secrets.NodeToken())
	response, err := conn.RoundTrip(request)
	if err != nil {
		return errors.New("下发浏览器优先级失败：连接节点出错")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, clusterNiceBodyLimit))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("下发浏览器优先级失败：节点回答 HTTP %d", response.StatusCode)
	}
	return nil
}

// maybeDeliverNice 在轮询协程里按最近一次状态下发 nice（D10）：节点连着、记录不是装机中与删除中、最近一次状态的回显（browser_nice）没有
// 或与期望（CLUSTER_BROWSER_NICE）不同，且这次状态之后还没有发过时发一次（每次状态至多一次；改了期望时叫醒轮询协程，立即发）。之后的
// 回答报的节点 ID 与登记的不同时不发（idMismatch：节点端口上回答的不是这台节点）。失败不写日志：下一次状态仍不同时再发
func (p *clusterPoller) maybeDeliverNice(ctx context.Context) {
	if p.conn == nil {
		return
	}
	record, ok := p.fleet.controller.nodeRecord(p.node.id)
	if !ok || record.State == cluster.NodeRecordProvisioning || record.State == cluster.NodeRecordDeleting {
		return
	}
	desired := p.fleet.currentSettings().nice
	live := &p.node.live
	live.mu.Lock()
	status := live.status
	due := status != nil && !live.idMismatch && !live.niceSent && (status.BrowserNice == nil || *status.BrowserNice != desired)
	if due {
		live.niceSent = true
	}
	live.mu.Unlock()
	if due {
		_ = p.fleet.deliverNice(ctx, p.node, record, p.conn, desired)
	}
}

// maybeRequestSync 在轮询协程里处理节点进程重启、重新连上要求的同步（D48）：记录不是装机中与删除中、有管理令牌，且距上一次这样的同步
// 至少 30 秒时交给同步协程；不到 30 秒或还不能同步时留着，之后的状态再看
func (p *clusterPoller) maybeRequestSync() {
	record, ok := p.fleet.controller.nodeRecord(p.node.id)
	if !ok || record.State == cluster.NodeRecordProvisioning || record.State == cluster.NodeRecordDeleting || !nodeHasAdminToken(p.node) {
		return
	}
	now := p.fleet.now()
	live := &p.node.live
	live.mu.Lock()
	reason := live.syncDue
	if reason == "" || !live.lastAutoSync.IsZero() && now.Sub(live.lastAutoSync) < clusterSyncAutoInterval {
		live.mu.Unlock()
		return
	}
	live.syncDue, live.lastAutoSync = "", now
	live.mu.Unlock()
	p.fleet.requestSync(p.node.id, reason)
}

// markSyncDueLocked 记下节点进程重启或重新连上之后要同步一次（调用方持有 live.mu；已经记下的不改起因）
func (live *clusterNodeLive) markSyncDueLocked(reason string) {
	if live.syncDue == "" {
		live.syncDue = reason
	}
}

// syncNodeDTO 返回节点最近一次同步的结果（节点详情的 last_sync；没有时为 nil）
func (node *fleetNode) syncNodeDTO() *api.ClusterSyncNode {
	last := node.lastSync.Load()
	if last == nil {
		return nil
	}
	copied := *last
	copied.Changed = slices.Clone(last.Changed)
	return &copied
}

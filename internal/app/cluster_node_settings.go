package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 节点的 C3 部分（docs/cluster-plan.md 附录 A，C3 规格第 3 节）：
//   - 状态查询另报机器指标（host）、号池的账户与 Worker 计数、进行中的请求数、已应用的浏览器 nice、管理监听是否在回环地址（见 nodeStatus 与
//     下面的 nodeHostStats、nodeServiceCounts）；
//   - 节点内部接口 node-settings：主控下发浏览器的 nice（0 到 19），节点只记在内存里、在状态里回显，主控按回显补发（D10）；
//   - 每 30 秒（收到新值时立即）把本进程的 Camoufox 子孙进程的每个线程的 nice 调到这个值，只调高（cluster_renice_linux.go，D11）。
//
// 这些只在节点上：集群模式关闭与主控没有节点内部接口（clusterInternalHandler 为 nil），也不启动调整优先级的协程

const (
	// clusterReniceInterval 为调整浏览器优先级的周期（收到新值时另外立即扫一遍）
	clusterReniceInterval = 30 * time.Second
	// clusterCPUSampleMinGap 为算 CPU 忙的比例的两次采样之间至少要隔的时长：隔得太近的两次比出来不准，状态里不报
	clusterCPUSampleMinGap = time.Second
)

// clusterCPUSampler 为节点状态的机器指标：留着上一次的 CPU 采样，与之后的一次比出 CPU 忙的比例（CPUBusy）。零值可用
type clusterCPUSampler struct {
	mu sync.Mutex
	// previous 为上一次留下的采样，at 为它的时刻（节点的时钟）；还没有采样时 previous 为 nil
	previous *cluster.CPUSample
	at       time.Time
	// read 读一次指标；nil 时为 cluster.ReadHostStats（只给测试替换）
	read func(dir string, camoufoxDirs []string, previous *cluster.CPUSample) (cluster.HostStats, cluster.CPUSample, error)
}

// sample 读一次机器指标（dir 为程序目录，camoufoxDirs 为认 Camoufox 进程的目录）：留着的采样至少在 1 秒之前（按 now）时与它比出
// CPUBusy、并换成这一次的；还没有采样时留下这一次的，不报 CPUBusy；不到 1 秒时不报 CPUBusy、留着的不换（下一次隔够了再比）。读不出来
// 时返回 nil（状态里没有 host），留着的不变
func (sampler *clusterCPUSampler) sample(now time.Time, dir string, camoufoxDirs []string) *cluster.HostStats {
	sampler.mu.Lock()
	defer sampler.mu.Unlock()
	read := sampler.read
	if read == nil {
		read = cluster.ReadHostStats
	}
	compare := sampler.previous != nil && now.Sub(sampler.at) >= clusterCPUSampleMinGap
	var previous *cluster.CPUSample
	if compare {
		previous = sampler.previous
	}
	stats, current, err := read(dir, camoufoxDirs, previous)
	if err != nil {
		return nil
	}
	if compare || sampler.previous == nil {
		sampler.previous, sampler.at = &current, now
	}
	return &stats
}

// clusterCamoufoxDirs 返回节点认 Camoufox 进程用的目录（D11，与 start.sh 的 kill_orphan_camoufox 相同的认法）：<程序目录>/runtime/camoufox，
// 程序目录经过符号链接时另加解析之后的写法（start.sh 的 APP_DIR_P；Camoufox 还没下载、目录还不在时也认得出来），设了 CAMOUFOX_PATH 时另加
// 它所在的目录（camoufoxnative 按它启动浏览器）
func clusterCamoufoxDirs(appDir string) []string {
	dirs := []string{filepath.Join(appDir, "runtime", "camoufox")}
	if resolved, err := filepath.EvalSymlinks(appDir); err == nil {
		dirs = append(dirs, filepath.Join(resolved, "runtime", "camoufox"))
	}
	if configured := strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")); configured != "" {
		dirs = append(dirs, filepath.Dir(configured))
	}
	return cluster.CamoufoxMatchDirs(dirs)
}

// browserNice 返回已应用的浏览器 nice；还没收到 node-settings 时第二个值为假
func (node *clusterNodeRuntime) browserNice() (int, bool) {
	stored := node.nice.Load()
	return int(stored) - 1, stored > 0
}

// setBrowserNice 记下浏览器 nice（调用方已校验为 0 到 19），返回与原来是否不同（还没收到过时算不同）
func (node *clusterNodeRuntime) setBrowserNice(nice int) bool {
	stored := int32(nice) + 1
	return node.nice.Swap(stored) != stored
}

// kickRenice 让调整优先级的协程立即扫一遍（不阻塞：已经有一次待扫时不再排）
func (node *clusterNodeRuntime) kickRenice() {
	select {
	case node.niceKick <- struct{}{}:
	default:
	}
}

// ClusterNodeSettings 为节点内部接口 node-settings（D10）：校验（至少写一项，browser_nice 为 0 到 19；不过时 400 invalid_request，文案不
// 回显取值），记下并让调整优先级的协程立即扫一遍；值变了（含第一次收到）写 L50。回答此刻生效的值。不校验主控 ID（请求里没有：令牌已经
// 认过主控），永久惰性的节点同样记下（浏览器随时可能由之后的认领启动）
func (service clusterNodeService) ClusterNodeSettings(_ context.Context, settings cluster.NodeSettings) (cluster.NodeSettingsResult, error) {
	node := service.manager.cluster.nodeRuntime()
	if node == nil {
		return cluster.NodeSettingsResult{}, errClusterOff
	}
	if err := settings.Validate(); err != nil {
		return cluster.NodeSettingsResult{}, &adminOperationError{status: http.StatusBadRequest, code: "invalid_request", message: err.Error()}
	}
	nice := *settings.BrowserNice
	if node.setBrowserNice(nice) {
		node.logLine("INFO", clusterLogNodeNiceUpdated(nice))
	}
	node.kickRenice()
	return cluster.NodeSettingsResult{Applied: true, BrowserNice: &nice}, nil
}

// nodeHostStats 为状态里的机器指标（host）：程序目录所在文件系统、本机 Camoufox 进程数与两次采样之间的 CPU 占用（见
// clusterCPUSampler.sample）；读不出来时为 nil
func (node *clusterNodeRuntime) nodeHostStats() *cluster.HostStats {
	return node.cpu.sample(node.now(), node.appDir, node.camoufoxDirs)
}

// nodeServiceCounts 为状态里号池的账户数、Worker 数与进行中的请求数（D13）：账户为全部账户的总数与可用数、Pro 池与 Ultra 池的成员数
// （号池成员，不是权益档位）；Worker 的 warm、busy 为普通、Ultra、Pro 分区（与补充池，有时）的常驻与占用之和，limit 为当前实例配置的
// 峰值之和（clusterWorkerPeak）。当前实例的管理端读不出状态时三项都为 nil
func (manager *runtimeManager) nodeServiceCounts(ctx context.Context) (*cluster.AccountCounts, *cluster.WorkerCounts, *int) {
	// generation.config 由热更新（applyLiveConfig）在 manager.mu 内整体替换：峰值之和在读锁内算，管理端的状态在锁外取（不与 pool.mu、
	// node.mu 嵌套）
	manager.mu.RLock()
	generation := manager.current
	peak := 0
	if generation != nil {
		peak = clusterWorkerPeak(generation.config)
	}
	manager.mu.RUnlock()
	if generation == nil || generation.admin == nil {
		return nil, nil, nil
	}
	status, err := generation.admin.Status(ctx)
	if err != nil {
		return nil, nil, nil
	}
	accounts := &cluster.AccountCounts{
		Total: status.Accounts.Total, Ready: status.Accounts.Ready, Pro: status.ProAccounts.Total, Ultra: status.UltraAccounts.Total,
	}
	workers := &cluster.WorkerCounts{
		Warm:  status.Workers.Warm + status.UltraWorkers.Warm + status.ProWorkers.Warm,
		Busy:  status.Workers.Occupied + status.UltraWorkers.Occupied + status.ProWorkers.Occupied,
		Limit: peak,
	}
	if extra := status.ExtraPool; extra != nil {
		workers.Warm += extra.Workers.Warm
		workers.Busy += extra.Workers.Occupied
	}
	inflight := status.ActiveRequests
	return accounts, workers, &inflight
}

// clusterWorkerPeak 返回配置的 Worker 峰值之和：MAX_ACTIVE_WORKERS + ULTRA_MAX_ACTIVE_WORKERS，PRO_POOL 开着时加 PRO_MAX_ACTIVE_WORKERS，
// EXTRA_POOL 开着时加 EXTRA_MAX_ACTIVE_WORKERS（D13；与 cluster.WorkerLimits.PeakSum 的在用分区相同）
func clusterWorkerPeak(cfg config.Config) int {
	peak := cfg.MaxActiveWorkers + cfg.UltraMaxActiveWorkers
	if cfg.ProPool {
		peak += cfg.ProMaxActiveWorkers
	}
	if cfg.ExtraPool {
		peak += cfg.ExtraMaxActiveWorkers
	}
	return peak
}

// nodeStatusPorts 为状态里的端口（D14）：ackSeq 大于 0 时先删掉主控已经记下的端口变化，再照读本机拥有与迁出中的端口、各端口的固定
// 账户数与还没有确认收到的端口变化（不清空）；没有启用集群时为空
func (manager *runtimeManager) nodeStatusPorts(ackSeq uint64) cluster.NodePorts {
	manager.proxyPool.ackClusterPortReport(ackSeq)
	report, seq := manager.proxyPool.clusterPortReportView()
	ports := cluster.NodePorts{Owned: report.Owned, Releasing: report.Releasing, Counts: make(map[string]int, len(report.Counts)), ReportSeq: seq}
	for port, count := range report.Counts {
		ports.Counts[strconv.Itoa(port)] = count
	}
	for _, entry := range report.ExcludedNew {
		ports.ExcludedNew = append(ports.ExcludedNew, cluster.PortExcluded{Seq: entry.Seq, Port: entry.Port, At: entry.At, Auto: entry.Auto})
	}
	for _, entry := range report.AutoMoves {
		ports.AutoMoves = append(ports.AutoMoves, cluster.PortAutoMove{
			Seq: entry.Seq, Account: entry.Account, From: entry.From, To: entry.To, At: entry.At,
		})
	}
	return ports
}

// nodeListenLoopback 返回管理监听是否在回环地址（状态里的 listen_loopback；不在时节点启动时已写 L10）
func (manager *runtimeManager) nodeListenLoopback() *bool {
	manager.mu.RLock()
	address := manager.activeManagement.ListenAddr
	manager.mu.RUnlock()
	loopback := loopbackListenAddr(address)
	return &loopback
}

// clusterAdminCookieName 返回管理页登录 Cookie 的名字（api.Config.AdminCookieName，D60）：节点身份有效的节点为
// aistudio2api_admin_<节点 ID>，浏览器不会把主控的登录 Cookie 与节点的混在一起；集群模式关闭、主控、身份缺失或无效的节点与测试直接
// 构造的管理器为空（沿用 aistudio2api_admin，与加入多服务器之前相同）
func (manager *runtimeManager) clusterAdminCookieName() string {
	node := manager.cluster.nodeRuntime()
	if node == nil || node.identity.NodeID == "" {
		return ""
	}
	return api.AdminTokenCookie + "_" + node.identity.NodeID
}

// clusterHidesLoginToken 判断管理监听就绪时的登录地址那一行不写令牌（D60）：节点模式（不论身份是否有效）写 L54，令牌只在主控的服务器页
// 显示；集群模式关闭与主控照旧写带令牌的地址
func (manager *runtimeManager) clusterHidesLoginToken() bool {
	return manager.cluster.nodeRuntime() != nil
}

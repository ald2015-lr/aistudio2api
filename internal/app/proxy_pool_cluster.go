package app

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器（集群）下 IP 池的“本机拥有端口”（见 docs/cluster.md §5、docs/cluster-plan.md §5）：
//   - proxyPool.cluster 为 nil（没有启用集群；C1 里恒为 nil，C2 起认领后设置）时下面全部分支不生效，挑端口、固定表、绑定、日志与文件
//     与原来逐字节一致；
//   - owned 为主控分给本机、可以新分配的端口（按端口组下发，含备用端口），releasing 为正在迁出的端口：上面已有的固定账户照常使用、
//     不再新分配；两者不相交（releaseClusterPorts 把端口从 owned 挪到 releasing，acquireClusterPorts 挪回）；
//   - 静态固定分配下只有本机可以新分配的端口参与分配（fixedPortsLocked、新账户登录、导入与登录 adopt、对齐、重新平均分配、换 IP、
//     坏 IP 自动换的目标与半数门槛）；固定端口不归本机（不在 owned ∪ releasing）的账户按 not_owned 暂停使用（不换端口、不走默认
//     代理），本机一个可分配的端口都没有时不写端口 0、不 panic；
//   - 坏 IP 自动换与手动换 IP 新停用的端口、自动换的搬动记下来（各带一个递增的序号，C3），节点状态查询经 clusterPortReportView 照读、
//     主控确认收到之后由 ackClusterPortReport 删掉（D14；takeClusterPortReport 为取走并清空，C1 的测试用）。序号只在内存里：节点重启
//     （或关闭集群约束之后重新认领）后从 1 重新数，比本进程记过的最大序号还大的确认是主控确认的重启之前的序号，不删；节点分不出不比它
//     大的旧确认，所以主控检测到节点重启（D61，启动时刻前移）后要丢掉记下的 report_seq 与按序号去重的记录（提交 6 的主控照办）；
//   - 非固定的静态 IP 池按端口独占挑端口（pickFreeLocked、pickSharedLocked、defaultPortLocked），不经固定表，集群模式不支持
//     （见 clusterEgressFormOf，N13）；动态 IP 的会话按账户、与端口无关，随账户包迁移（见 exportAccountEgress）。
//
// 全部状态受 pool.mu 保护；日志与回调照常在锁外写出

const (
	// fixedPauseNotOwned 为固定端口暂停的原因代码（状态接口 paused[].reason）：集群模式下端口不归本机（端口 0 为本机一个可分配的端口都没有）
	fixedPauseNotOwned = "not_owned"
	// fixedSourceCluster 为固定表条目的来源代码：随账户包迁入（集群）
	fixedSourceCluster = "cluster"
	// clusterReportLimit 为两次上报之间记下的新停用端口与搬动的上限（超过时丢最早的；主控按分配表核对，丢掉的只是明细）
	clusterReportLimit = 1024
	// 出口状态的形态（bundleEgress.Mode）
	bundleEgressFixed   = "fixed"
	bundleEgressSession = "session"
)

var (
	// errClusterDisabled 为没有启用集群时调用了改端口归属的方法
	errClusterDisabled = errors.New("没有启用集群")
	// errClusterPortNotOwned 为迁入的固定条目的端口不归本机（迁入时按 egress 拒绝）
	errClusterPortNotOwned = errors.New("端口不归本机（集群）")
	// errClusterEgressMismatch 为账户包的出口形态与本机 IP 池设置不符（固定条目迁入没有开启静态固定分配的节点）
	errClusterEgressMismatch = errors.New("账户包的出口形态与本机 IP 池设置不符")
	// errClusterEgressInvalid 为账户包里的出口状态无效（形态不认识、端口或会话号不合法）
	errClusterEgressInvalid = errors.New("账户包里的出口状态无效")
	// errClusterStaticUnfixed 为集群模式不支持的 IP 池形态（N13；提示文案留给 C2/C3）
	errClusterStaticUnfixed = errors.New("集群模式不支持没有开启固定分配的静态 IP 池")
)

// proxyPoolCluster 为集群模式下本机拥有的端口；proxyPool.cluster 为 nil 时没有启用集群，所有分支与原来逐字节一致。受 pool.mu 保护
type proxyPoolCluster struct {
	owned       map[int]struct{}      // 本机拥有、可以新分配的端口（含备用端口）
	releasing   map[int]struct{}      // 正在迁出：已有条目照常使用，不再新分配
	excludedNew []clusterExcludedPort // 主控还没有确认收到的新停用的端口（序号递增）
	autoMoves   []clusterAutoMove     // 主控还没有确认收到的坏 IP 自动换的搬动（序号递增）
	// reportSeq 为最近记下的一条端口变化的序号（新停用的端口与自动换的搬动共用，从 1 起递增；换端口归属时沿用，C3 的确认收到，D14）
	reportSeq uint64
}

// clusterExcludedPort 为一个新停用的端口：Auto 为坏 IP 自动换停用的（否则为管理员手动换 IP），Seq 为它的序号（C3）
type clusterExcludedPort struct {
	Seq  uint64    `json:"seq"`
	Port int       `json:"port"`
	At   time.Time `json:"at"`
	Auto bool      `json:"auto,omitempty"`
}

// clusterAutoMove 为坏 IP 自动换的一次搬动：账户从端口 From 挪到 To，Seq 为它的序号（C3）
type clusterAutoMove struct {
	Seq     uint64    `json:"seq"`
	Account string    `json:"account"`
	From    int       `json:"from"`
	To      int       `json:"to"`
	At      time.Time `json:"at"`
}

// clusterPortReport 为上报主控的端口情况（takeClusterPortReport）：Owned、Releasing 升序，Counts 为其中各端口的固定账户数
type clusterPortReport struct {
	Owned, Releasing []int
	Counts           map[int]int
	ExcludedNew      []clusterExcludedPort
	AutoMoves        []clusterAutoMove
}

// errProxyPoolPortNotOwned 为集群模式下给不归本机的端口换 IP（管理接口的中文说明）
func errProxyPoolPortNotOwned() error {
	return &adminOperationError{status: http.StatusConflict, code: "proxy_pool_port_not_owned",
		message: "这个端口不归本机（集群），由主控处理"}
}

// clusterCandidateLocked 判断端口可以新分配：没有启用集群时恒为真，否则在 owned 里且不在迁出中
func (pool *proxyPool) clusterCandidateLocked(port int) bool {
	cluster := pool.cluster
	if cluster == nil {
		return true
	}
	_, owned := cluster.owned[port]
	_, releasing := cluster.releasing[port]
	return owned && !releasing
}

// clusterUsableLocked 判断端口上已有的固定账户可以照常使用：没有启用集群时恒为真，否则在 owned 或 releasing 里
func (pool *proxyPool) clusterUsableLocked(port int) bool {
	return clusterUsableIn(pool.cluster, port)
}

// clusterUsableIn 为 clusterUsableLocked 的实现（cluster 可以是替换之前的旧值）
func clusterUsableIn(cluster *proxyPoolCluster, port int) bool {
	if cluster == nil {
		return true
	}
	if _, owned := cluster.owned[port]; owned {
		return true
	}
	_, releasing := cluster.releasing[port]
	return releasing
}

// validClusterPorts 返回去重、升序、只留 1-65535 的端口
func validClusterPorts(ports []int) []int {
	result := make([]int, 0, len(ports))
	for _, port := range ports {
		if port >= 1 && port <= 65535 {
			result = append(result, port)
		}
	}
	return sortedUniqueInts(result)
}

// setClusterPorts 整体替换本机拥有的端口（认领与分配更新时调用，C2 起）：owned 为 nil 时关闭集群约束（cluster 置 nil）。正在迁出的端口
// 不在新的 owned 里、上面还有固定账户或预留时保留为迁出中（进行中的迁出照常使用），已经空了的去掉；在新的 owned 里的转回 owned。
// 可用（owned ∪ releasing）有变化、上面有固定账户的端口按暂停规则重算（不归本机的暂停、回到本机的恢复：各写暂停或恢复的那一行并重推
// 绑定，刷新 Hold），再重推还没有段内固定端口的账户（按新的端口惰性分配）；只在被移出的端口上还有固定账户时写一行 WARN。日志在锁外写。
// 方法对 nil 安全
func (pool *proxyPool) setClusterPorts(owned []int) {
	if pool == nil {
		return
	}
	pool.mu.Lock()
	previous := pool.cluster
	if owned == nil {
		pool.cluster = nil
	} else {
		next := &proxyPoolCluster{owned: make(map[int]struct{}, len(owned)), releasing: make(map[int]struct{})}
		for _, port := range validClusterPorts(owned) {
			next.owned[port] = struct{}{}
		}
		if previous != nil {
			next.excludedNew, next.autoMoves, next.reportSeq = previous.excludedNew, previous.autoMoves, previous.reportSeq
			for port := range previous.releasing {
				if _, regained := next.owned[port]; !regained && pool.fixedLoadLocked(port) > 0 {
					next.releasing[port] = struct{}{}
				}
			}
		}
		pool.cluster = next
	}
	logs := pool.clusterPortsChangedLocked(previous, pool.now())
	pool.mu.Unlock()
	pool.emit(logs)
}

// releaseClusterPorts 迁出第 1 步：端口由 owned 转为 releasing（不再新分配，已有条目照常使用），返回实际转过去的端口（不在 owned 里的
// 跳过）。可用性不变，不重推。没有启用集群时 ports 非空即报错
func (pool *proxyPool) releaseClusterPorts(ports []int) ([]int, error) {
	if pool == nil {
		return nil, errClusterDisabled
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	cluster := pool.cluster
	if cluster == nil {
		if len(ports) > 0 {
			return nil, errClusterDisabled
		}
		return nil, nil
	}
	var moved []int
	for _, port := range validClusterPorts(ports) {
		if _, owned := cluster.owned[port]; !owned {
			continue
		}
		delete(cluster.owned, port)
		cluster.releasing[port] = struct{}{}
		moved = append(moved, port)
	}
	return moved, nil
}

// acquireClusterPorts 迁入第 1 步：端口加进 owned（在迁出中的转回 owned），返回本次新加的（之前既不在 owned 也不在 releasing 里的：
// 迁入失败时由 dropClusterPorts 撤回，见 K14）。回到本机的端口上已有固定账户时恢复使用。没有启用集群时 ports 非空即报错
func (pool *proxyPool) acquireClusterPorts(ports []int) ([]int, error) {
	if pool == nil {
		return nil, errClusterDisabled
	}
	pool.mu.Lock()
	cluster := pool.cluster
	if cluster == nil {
		pool.mu.Unlock()
		if len(ports) > 0 {
			return nil, errClusterDisabled
		}
		return nil, nil
	}
	previous := cluster.clone()
	var added []int
	for _, port := range validClusterPorts(ports) {
		if _, owned := cluster.owned[port]; owned {
			continue
		}
		_, releasing := cluster.releasing[port]
		delete(cluster.releasing, port)
		cluster.owned[port] = struct{}{}
		if !releasing {
			added = append(added, port)
		}
	}
	logs := pool.clusterPortsChangedLocked(previous, pool.now())
	pool.mu.Unlock()
	pool.emit(logs)
	return added, nil
}

// dropClusterPorts 撤回本次迁入新加的端口（迁入一个账户都没成功时，见 K14）：从 owned 去掉。迁入期间已有本机账户固定在上面（或有预留）的
// 端口不撤回（迁入的账户被拒时已删掉自己的条目，剩下的是本机别的账户，例如迁入期间新建、被分配到这个刚归本机的端口的），否则它们会按
// 不归本机暂停；之后由主控按上报的 owned 对账
func (pool *proxyPool) dropClusterPorts(ports []int) {
	if pool == nil || len(ports) == 0 {
		return
	}
	pool.mu.Lock()
	cluster := pool.cluster
	if cluster == nil {
		pool.mu.Unlock()
		return
	}
	previous := cluster.clone()
	for _, port := range validClusterPorts(ports) {
		if pool.fixedLoadLocked(port) > 0 {
			continue
		}
		delete(cluster.owned, port)
	}
	logs := pool.clusterPortsChangedLocked(previous, pool.now())
	pool.mu.Unlock()
	pool.emit(logs)
}

// clone 复制端口集合（上报列表共用底层数组，只读）
func (cluster *proxyPoolCluster) clone() *proxyPoolCluster {
	if cluster == nil {
		return nil
	}
	copied := &proxyPoolCluster{
		owned: make(map[int]struct{}, len(cluster.owned)), releasing: make(map[int]struct{}, len(cluster.releasing)),
		excludedNew: cluster.excludedNew, autoMoves: cluster.autoMoves, reportSeq: cluster.reportSeq,
	}
	for port := range cluster.owned {
		copied.owned[port] = struct{}{}
	}
	for port := range cluster.releasing {
		copied.releasing[port] = struct{}{}
	}
	return copied
}

// clusterPortsChangedLocked 端口归属从 previous 变为 pool.cluster 之后：静态固定分配下，可用性变了、上面有固定账户的端口按暂停规则重算
// （fixedPortChangedLocked：暂停或恢复、重推这些账户的绑定），再重推还没有段内固定端口的账户（按新的端口惰性分配或暂停）；被移出的端口
// 上还有固定账户时记一行 WARN。返回要在锁外写的日志
func (pool *proxyPool) clusterPortsChangedLocked(previous *proxyPoolCluster, now time.Time) []proxyPoolLog {
	if !pool.fixedStaticLocked() {
		return pool.takeFixedLogsLocked()
	}
	fixed := &pool.fixed
	ports := make([]int, 0, len(fixed.byPort))
	for port := range fixed.byPort {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	removedPorts, removedAccounts := 0, 0
	for _, port := range ports {
		before, after := clusterUsableIn(previous, port), pool.clusterUsableLocked(port)
		if before == after || !pool.inRangeLocked(port) {
			continue
		}
		if before && !after {
			removedPorts++
			removedAccounts += pool.fixedCountLocked(port)
		}
		pool.fixedPortChangedLocked(port, now)
	}
	var unassigned []string
	for accountID, state := range pool.accounts {
		if !state.known || state.proxy != "" {
			continue
		}
		if entry, ok := fixed.entries[accountID]; !ok || !pool.inRangeLocked(entry.port) {
			unassigned = append(unassigned, accountID)
		}
	}
	sort.Strings(unassigned)
	pool.pushLocked(unassigned...)
	var logs []proxyPoolLog
	if removedAccounts > 0 {
		logs = append(logs, proxyPoolLog{source: "service", level: "WARN", durable: true, message: fmt.Sprintf(
			"集群端口归属变化：本机不再拥有的端口上还有固定分配的账户，这些账户暂停使用、等主控迁移 | 端口=%d | 账户=%d",
			removedPorts, removedAccounts)})
	}
	return append(logs, pool.takeFixedLogsLocked()...)
}

// noteClusterExcludedLocked 记下一个新停用的端口（坏 IP 自动换或手动换 IP，带下一个序号），等主控确认收到之后删掉；没有启用集群时
// 什么也不做
func (pool *proxyPool) noteClusterExcludedLocked(port int, now time.Time, auto bool) {
	cluster := pool.cluster
	if cluster == nil {
		return
	}
	cluster.reportSeq++
	cluster.excludedNew = append(cluster.excludedNew, clusterExcludedPort{Seq: cluster.reportSeq, Port: port, At: now.UTC(), Auto: auto})
	if extra := len(cluster.excludedNew) - clusterReportLimit; extra > 0 {
		cluster.excludedNew = slices.Delete(cluster.excludedNew, 0, extra)
	}
}

// noteClusterAutoMoveLocked 记下坏 IP 自动换的一次搬动（带下一个序号），等主控确认收到之后删掉；没有启用集群时什么也不做
func (pool *proxyPool) noteClusterAutoMoveLocked(accountID string, from, to int, now time.Time) {
	cluster := pool.cluster
	if cluster == nil {
		return
	}
	cluster.reportSeq++
	cluster.autoMoves = append(cluster.autoMoves, clusterAutoMove{Seq: cluster.reportSeq, Account: accountID, From: from, To: to, At: now.UTC()})
	if extra := len(cluster.autoMoves) - clusterReportLimit; extra > 0 {
		cluster.autoMoves = slices.Delete(cluster.autoMoves, 0, extra)
	}
}

// takeClusterPortReport 取走上报内容：本机拥有与迁出中的端口（升序）、其中各端口的固定账户数、上次上报之后新停用的端口与自动换的搬动
// （取走后清空）。没有启用集群时为零值。方法对 nil 安全
func (pool *proxyPool) takeClusterPortReport() clusterPortReport {
	if pool == nil {
		return clusterPortReport{}
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	cluster := pool.cluster
	if cluster == nil {
		return clusterPortReport{}
	}
	report := pool.clusterPortCountsLocked()
	report.ExcludedNew, report.AutoMoves = cluster.excludedNew, cluster.autoMoves
	cluster.excludedNew, cluster.autoMoves = nil, nil
	return report
}

// clusterPortCounts 返回本机拥有与迁出中的端口（升序）与其中各端口的固定账户数（C2 的节点状态查询；C3 起状态查询用
// clusterPortReportView）：与 takeClusterPortReport 相同，但不取走、不带新停用的端口与自动换的搬动。没有启用集群时为零值。只读。
// 方法对 nil 安全
func (pool *proxyPool) clusterPortCounts() clusterPortReport {
	if pool == nil {
		return clusterPortReport{}
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.cluster == nil {
		return clusterPortReport{}
	}
	return pool.clusterPortCountsLocked()
}

// clusterPortReportView 与 clusterPortCounts 相同，另带主控还没有确认收到的新停用的端口与自动换的搬动（各自带序号，副本）与其中最大的
// 序号（没有时为 0）；不清空（C3 的节点状态查询，D14）。没有启用集群时为零值。只读。方法对 nil 安全
func (pool *proxyPool) clusterPortReportView() (report clusterPortReport, seq uint64) {
	if pool == nil {
		return clusterPortReport{}, 0
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	cluster := pool.cluster
	if cluster == nil {
		return clusterPortReport{}, 0
	}
	report = pool.clusterPortCountsLocked()
	report.ExcludedNew, report.AutoMoves = slices.Clone(cluster.excludedNew), slices.Clone(cluster.autoMoves)
	if count := len(report.ExcludedNew); count > 0 {
		seq = report.ExcludedNew[count-1].Seq
	}
	if count := len(report.AutoMoves); count > 0 {
		seq = max(seq, report.AutoMoves[count-1].Seq)
	}
	return report, seq
}

// ackClusterPortReport 删掉序号不大于 seq 的新停用的端口与自动换的搬动（主控已经记下，见 cluster.StatusRequest.AckSeq）；seq 为 0、比本进程
// 记过的最大序号还大（主控确认的是节点重启之前的序号，见文件开头）或没有启用集群时什么也不做。方法对 nil 安全
func (pool *proxyPool) ackClusterPortReport(seq uint64) {
	if pool == nil || seq == 0 {
		return
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	cluster := pool.cluster
	if cluster == nil || seq > cluster.reportSeq {
		return
	}
	cluster.excludedNew = clusterReportAfter(cluster.excludedNew, seq, func(entry clusterExcludedPort) uint64 { return entry.Seq })
	cluster.autoMoves = clusterReportAfter(cluster.autoMoves, seq, func(entry clusterAutoMove) uint64 { return entry.Seq })
}

// clusterReportAfter 返回 entries（按序号升序）里序号大于 seq 的那些：新切片（与原来的不共用底层数组：端口归属变化时复制的集合仍共用
// 旧的列表），一条都不剩时为 nil
func clusterReportAfter[T any](entries []T, seq uint64, seqOf func(T) uint64) []T {
	index := slices.IndexFunc(entries, func(entry T) bool { return seqOf(entry) > seq })
	if index < 0 {
		return nil
	}
	return slices.Clone(entries[index:])
}

// clusterPortCountsLocked 为 takeClusterPortReport、clusterPortCounts 与 clusterPortReportView 共用的部分：Owned、Releasing（升序）与
// Counts；调用方持有 pool.mu，pool.cluster 不为 nil
func (pool *proxyPool) clusterPortCountsLocked() clusterPortReport {
	cluster := pool.cluster
	report := clusterPortReport{Counts: make(map[int]int, len(cluster.owned)+len(cluster.releasing))}
	for port := range cluster.owned {
		report.Owned = append(report.Owned, port)
	}
	for port := range cluster.releasing {
		report.Releasing = append(report.Releasing, port)
	}
	sort.Ints(report.Owned)
	sort.Ints(report.Releasing)
	for _, port := range append(slices.Clone(report.Owned), report.Releasing...) {
		report.Counts[port] = pool.fixedCountLocked(port)
	}
	return report
}

// fixedSegmentSnapshot 返回主控归属表照抄的端口段（见 cluster_controller.go）：静态端口段、是否为静态固定分配（fixedStaticLocked）与固定表里
// 停用的端口 → 停用时刻（副本）。只读，不改任何状态、不写日志。方法对 nil 安全（返回零值）
func (pool *proxyPool) fixedSegmentSnapshot() (start, end int, fixedStatic bool, excluded map[int]time.Time) {
	if pool == nil {
		return 0, 0, false, nil
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.settings.portStart, pool.settings.portEnd, pool.fixedStaticLocked(), maps.Clone(pool.fixed.excluded)
}

// ---- 出口状态随账户包迁移 ----

// bundleEgress 为账户包里一个账户的出口状态（registries.json 的 egress）：静态固定分配下为固定条目（Mode=fixed：端口、分配时间与来源代码），
// 动态 IP 的会话为 Mode=session（基础会话号、代号与时间；静态固定下账户另有会话记录时一并带上）。只有端口号、会话号与时间，不含地址与
// 代理账号密码。账户自带代理随 account.json 走、只有 PROXY 的单出口没有状态，都没有这一项
type bundleEgress struct {
	Mode    string                  `json:"mode"`
	Port    int                     `json:"port,omitempty"`
	At      time.Time               `json:"at,omitzero"`
	Source  string                  `json:"source,omitempty"`
	Session *proxyPoolSessionRecord `json:"session,omitempty"`
}

// exportAccountEgress 导出账户的出口状态（迁出回调里调用，账户已独占）：静态固定分配下带它的固定条目，有持久的会话记录（登录采用的
// 基础会话号或换过会话）时带上会话；都没有时 ok 为假。只读。方法对 nil 安全
func (pool *proxyPool) exportAccountEgress(accountID string) (bundleEgress, bool) {
	if pool == nil || accountID == "" {
		return bundleEgress{}, false
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	var egress bundleEgress
	if pool.fixedStaticLocked() {
		// 休眠的固定表（静态固定没有开启）不带：迁入方按自己的设置分配
		if entry, ok := pool.fixed.entries[accountID]; ok {
			egress = bundleEgress{Mode: bundleEgressFixed, Port: entry.port, At: proxyPoolUTC(entry.at), Source: entry.source}
		}
	}
	if session := pool.sessions[accountID]; session != nil && (session.base != "" || session.generation != 0) {
		// 与写盘同一口径：只有连通失败计数的会话不带
		egress.Session = &proxyPoolSessionRecord{
			Base: session.base, Generation: session.generation,
			RotatedAt: proxyPoolUTC(session.rotatedAt), UsedAt: proxyPoolUTC(session.usedAt),
		}
		if egress.Mode == "" {
			egress.Mode = bundleEgressSession
		}
	}
	return egress, egress.Mode != ""
}

// validate 校验出口状态：形态认识、固定条目的端口合法、会话号与代号合法
func (egress *bundleEgress) validate() error {
	switch egress.Mode {
	case bundleEgressFixed:
		if egress.Port < 1 || egress.Port > 65535 {
			return errClusterEgressInvalid
		}
	case bundleEgressSession:
		if egress.Session == nil {
			return errClusterEgressInvalid
		}
	default:
		return errClusterEgressInvalid
	}
	if session := egress.Session; session != nil {
		if session.Base != "" && !validProxyPoolBase(session.Base) || session.Generation < 0 || session.Generation > proxyPoolMaxGeneration {
			return errClusterEgressInvalid
		}
	}
	return nil
}

// importAccountEgress 迁入账户的出口状态（见 stageAccountEgress），有变化时立即写固定表或 proxy-pool.json。出错时什么也不改。方法对 nil 安全
func (pool *proxyPool) importAccountEgress(accountID string, egress *bundleEgress, now time.Time) error {
	fixedChanged, sessionChanged, err := pool.stageAccountEgress(accountID, egress, now)
	if err != nil {
		return err
	}
	if sessionChanged {
		pool.flush()
	} else if fixedChanged {
		pool.fixedFlush()
	}
	return nil
}

// stageAccountEgress 为 importAccountEgress 的内存部分（rename 之前调用；包为准、整体替换）：egress 为 nil 时删除本地同 ID 的固定条目与
// 会话记录（旧驻留留下的不复活）；固定条目要求本机开启了静态固定分配（否则 errClusterEgressMismatch）且端口在本机可以新分配的端口里（否则
// errClusterPortNotOwned），写成来源为 cluster 的条目并打上“正在新增”记号（重新平均分配不把还没进账户池的它当成多余的记录清理）；会话记录
// 整体替换。改动合并到下一次写盘（固定表 1 秒、记录按 proxyPoolSaveDelay；多服务器整批迁入与迁出时由调用方整批写一次，见
// persistImportedRegistries、flushAccountRegistries）。账户进账户池时（registerExistingAccount → refresh）按条目推送绑定。返回固定表与
// 会话记录有没有变化；出错时什么也不改。方法对 nil 安全
func (pool *proxyPool) stageAccountEgress(accountID string, egress *bundleEgress, now time.Time) (fixedChanged, sessionChanged bool, err error) {
	if pool == nil {
		return false, false, nil
	}
	if accountID == "" {
		return false, false, errClusterEgressInvalid
	}
	if egress != nil {
		if err := egress.validate(); err != nil {
			return false, false, err
		}
	}
	pool.mu.Lock()
	if egress != nil && egress.Mode == bundleEgressFixed {
		switch {
		case !pool.fixedStaticLocked():
			pool.mu.Unlock()
			return false, false, errClusterEgressMismatch
		case pool.cluster == nil || !pool.inRangeLocked(egress.Port) || !pool.clusterCandidateLocked(egress.Port):
			pool.mu.Unlock()
			return false, false, errClusterPortNotOwned
		}
	}
	if previous, dropped := pool.fixedDropLocked(accountID); dropped {
		fixedChanged = true
		if pool.fixedStaticLocked() && (egress == nil || egress.Mode != bundleEgressFixed || egress.Port != previous) {
			// 旧驻留留下的条目在别的端口上：那个端口的暂停记录随账户变化重算（空了的去掉记录）
			pool.fixedPortChangedLocked(previous, now)
		}
	}
	delete(pool.fixed.adding, accountID)
	if egress != nil && egress.Mode == bundleEgressFixed {
		// 先去掉旧条目再写：同一端口时来源与分配时间也换成这一次的（fixedSetLocked 同端口时不变）
		pool.fixed.adding[accountID] = now
		pool.fixedSetLocked(accountID, egress.Port, now, fixedSourceCluster)
		fixedChanged = true
	}
	if egress != nil && egress.Session != nil {
		pool.sessions[accountID] = &proxyPoolSession{
			base: egress.Session.Base, generation: egress.Session.Generation,
			rotatedAt: egress.Session.RotatedAt, usedAt: egress.Session.UsedAt,
		}
		sessionChanged = true
	} else if _, had := pool.sessions[accountID]; had {
		delete(pool.sessions, accountID)
		sessionChanged = true
	}
	if sessionChanged {
		pool.markDirtyLocked()
	}
	logs := pool.takeFixedLogsLocked()
	pool.mu.Unlock()
	pool.emit(logs)
	return fixedChanged, sessionChanged, nil
}

// storageDirs 返回 IP 池记录（proxy-pool.json）与固定表（proxy-pool-fixed.json）所在的目录（去重；只在内存时为空）：多服务器迁入提交之前
// 同步这些目录，原子写的改名才落盘（见 syncAttachDurable）。方法对 nil 安全
func (pool *proxyPool) storageDirs() []string {
	if pool == nil {
		return nil
	}
	pool.mu.Lock()
	paths := []string{pool.path, pool.fixed.path}
	pool.mu.Unlock()
	var dirs []string
	for _, path := range paths {
		if path == "" {
			continue
		}
		if dir := filepath.Dir(path); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// releaseStaledEgress 认领时被移进 stale 的账户（不归本机）释放固定条目（K17，reconcileAssignment 拿到 IP 池时调用，在 setClusterPorts
// 之前）：只删这一条，不重排其他账户；与删除账户同一做法（releaseFixed）
func releaseStaledEgress(pool *proxyPool, accountIDs []string) {
	for _, accountID := range accountIDs {
		pool.releaseFixed(accountID, "认领时移走")
	}
}

// ---- 集群支持的 IP 池形态（N13） ----

// clusterEgressForm 为集群模式下账户出口的形态（决定迁移的单位与随包走的状态）
type clusterEgressForm int

const (
	clusterEgressShared      clusterEgressForm = iota // IP 池关闭：账户自带代理、只有 PROXY 的单出口或直连
	clusterEgressFixedStatic                          // 静态 + 固定分配：按端口组迁移
	clusterEgressDynamic                              // 动态（固定会话与否都可以）：会话号随包走
)

// clusterEgressFormOf 返回 IP 池设置在集群模式下的形态：先按 config.NormalizeProxyPool 规范化（设置无效时原样返回它的错误，文案不含地址），
// 静态 IP 池没有开启固定分配时返回 errClusterStaticUnfixed（非固定的静态池按端口独占挑端口，不经固定表，批 1a 不支持；页面提示留给 C2/C3）
func clusterEgressFormOf(cfg config.ProxyPool) (clusterEgressForm, error) {
	normalized, err := config.NormalizeProxyPool(cfg)
	if err != nil {
		return clusterEgressShared, err
	}
	switch normalized.Mode {
	case config.ProxyPoolStatic:
		if !normalized.Fixed {
			return clusterEgressShared, errClusterStaticUnfixed
		}
		return clusterEgressFixedStatic, nil
	case config.ProxyPoolDynamic:
		return clusterEgressDynamic, nil
	}
	return clusterEgressShared, nil
}

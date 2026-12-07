package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 排空与替补（死槽位先启后停）。
//
// 饱和时死槽位（账号在主用或热门模型上长时间冷却，还能服务其他模型）一直有其他模型的请求在用，永远等不到空闲；
// 原先的淘汰路径都只关闭空闲 Worker，它们就一直占着名额。retirePass 遇到忙碌的登记（全局冷却，或在主用、热门模型上冷却；
// 只在其他模型上冷却的 Worker 还能服务主用模型，不排空，空闲后照常淘汰）时把账号标记排空（aistudio.AccountPool.SetDraining）：
// 不固定账户的请求不再取得它的新租约，进行中的请求照常结束，最后一个租约释放后由原有的唤醒 → retirePass → finishRetirement 关闭；
// 指定账户与文件绑定的请求照常使用。每个分区同时排空的数量不超过 drainLimit，最老的登记先排空，并且要求分区内有按登记模型
// 统计的可接替账户（见 SpareAccounts），不会为换上另一个同样的死槽位而排空。
//
// 先启后停：分区的容量判断把排空中的 Worker 视为已让出槽位（最多 drainLimit 个，见 drainCredit），排空开始时立即在后台启动替补
// （startReplacement），不等旧 Worker 关闭；分区的浏览器总数因此最多为 峰值 + drainLimit。
// 排空超过 drainSlotTimeout（REQUEST_TIMEOUT + 30 秒，多半是开始输出后的长流还在用这个 Worker）后保留排空标记，但不再占 startDrain 的名额：
// 长流最长到总时长上限，一直占着名额时同分区其他忙碌的死槽位排空不了、替补也不启动。让出额度仍按全部排空计、最多 drainLimit 个，
// 这时开始的排空多半因槽位已满记为替补没有启动（replacementFailed），旧 Worker 空闲关闭后由 finishRetirement 补上。
// 排空总数另有上限 2 × drainLimit（见 drainTotalLimit）：替补起不来的排空只减少可接单的 Worker，长流各自占着的死槽位逐个超时、
// 逐个再排空时不设上限的话，分区可接单的 Worker 会降到远低于峰值；有这个上限，可接单的 Worker 不少于 峰值 - drainLimit。
// 排空在每条退出路径上清除：Worker 关闭（含 ResetAll 与 Close，见 closeCleanupLeftovers）、登记被放弃（冷却被清除或缩短）、
// 淘汰出错、排空超时（总时长上限 + 30 秒后仍有请求，多半是固定账户或文件绑定的请求一直在用：清除标记，1 分钟后再试；
// 总时长上限见 generateMaxDurationFor，账号上有 long- 自动续写的租约时按续写的绝对总时长上限，见 drainTimeoutFor）。
//
// 替补：淘汰（排空开始、空闲淘汰、清扫、轮换）之后在同一分区挑一个能服务登记模型、对热门与主用模型都没有长时间冷却的
// 备用账号，经后台冷启动名额启动。WARM_WORKER_LIMIT 低于驻留数时预热不会补齐空出的槽位，驻留数靠替补保持；分区低于预热目标时
// 由预热补齐，替补只补其余部分（在调用预热之前统计，见 replacementsFor；排空开始时除外：旧 Worker 仍驻留，预热不会为它补）。
// 替补只在分区有空槽（含排空让出的）时启动，不替换其他账号的空闲 Worker。
//
// 软排空（平均调用轮换的先启后停，见 balanced.go）：startDrain(soft=true) 写入排空状态但不标记账户池的排空，账号照常接所有请求；
// 让出额度、排空名额与排空总数照样计入（drainCredit、drainSlotCountLocked、drainCountLocked），峰值已满时接替的号也能启动，
// 浏览器总数仍不超过 峰值 + drainLimit；状态页的排空数与主用供给（drainCounts、drainingAccounts）不计软排空，因为它还在接单。
// 接替就绪（或让出的槽位被请求路径的扩容占去，replacementNoRoom）后 hardenDrain 改为普通排空，之后与死槽位的排空完全相同

const (
	// drainTimeoutGrace 为排空超时在进行中请求最长持续时间之外的余量
	drainTimeoutGrace = 30 * time.Second
	// drainRetryBackoff 为排空超时后同一登记再次尝试的间隔
	drainRetryBackoff = time.Minute
	// replacementScanBatch 与 replacementScanLimit 为挑替补时每批核对的备用账号数与最多核对的总数：每批只对账户池加锁一次，
	// 上万备用账号时不在锁内扫完全部
	replacementScanBatch = 64
	replacementScanLimit = 1024
	// standbyPreferLimit 为请求路径挑备用账号时按能服务的主用与热门模型重新排序的候选数上限（控制锁时间，见 standbyCapacity.preferred）
	standbyPreferLimit = 64
)

const (
	// replacementPending、replacementStarted、replacementFailed 为排空开始时替补的结果；replacementNoRoom 为替补因分区没有空槽
	// 没有启动（errAccountWorkerCapacity：排空让出的槽位已被请求路径的扩容占去），replacementFailed() 对它同样为真（旧语义不变），
	// 只有平均调用轮换的软排空把它与真正的失败区分开：前者照样改为普通排空，后者取消轮换
	replacementPending int32 = iota
	replacementStarted
	replacementFailed
	replacementNoRoom
)

// drainState 为一个排空中的账号
type drainState struct {
	partition aistudio.PoolScope
	// startedAt 为排空开始的时间（UnixNano）
	startedAt atomic.Int64
	// replacement 为排空开始时启动的替补的结果：失败时排空的 Worker 关闭后再补一个，成功或仍在启动时不重复补
	replacement atomic.Int32
	// spareFault 为替补没有启动是挑中的那个号自己的原因（浏览器起不来、WAA runtime 由其他进程占用，见 runReplacement），在 replacement
	// 写入失败之前写入。只有平均调用轮换读它：这种失败只换下一个备用号、分区不暂停（见 advanceRotation）
	spareFault atomic.Bool
	// soft 为软排空（平均调用轮换先启后停的第一阶段，见本文件开头）：账户池没有排空标记，账号照常接单；hardenDrain 后为假
	soft atomic.Bool
}

// age 返回排空已持续的时间
func (drain *drainState) age(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, drain.startedAt.Load()))
}

// finishReplacement 记录替补结果（replacementStarted、replacementFailed 或 replacementNoRoom）；drain 为 nil 时不做任何事
func (drain *drainState) finishReplacement(result int32) {
	if drain == nil {
		return
	}
	drain.replacement.Store(result)
}

// replacementFailed 判断排空开始时的替补是否没有启动起来（含因分区没有空槽没有启动的）
func (drain *drainState) replacementFailed() bool {
	if drain == nil {
		return false
	}
	result := drain.replacement.Load()
	return result == replacementFailed || result == replacementNoRoom
}

// drainLimit 返回分区同时排空的上限：max(WARM_STARTUP_CONCURRENCY, 1) × 2，且不超过分区峰值的 1/4（至少 1）；峰值为 0 的分区不排空
func (manager *accountWorkerManager) drainLimit(partition aistudio.PoolScope) int {
	return drainLimitFor(manager.maxActiveFor(partition), manager.warmConcurrencyValue())
}

// drainLimitFor 为 drainLimit 的纯函数形式（IP 池按它估算可能同时运行的浏览器数，见 proxyPoolCapacity）
func drainLimitFor(maxActive int, warmConcurrency int) int {
	if maxActive <= 0 {
		return 0
	}
	return min(max(warmConcurrency, 1)*2, max(1, maxActive/4))
}

// drainTotalLimit 返回分区同时排空（含已超过 drainSlotTimeout、不再占名额的）的总数上限：2 × drainLimit。
// 让出额度最多 drainLimit 个，超出的排空替补起不来，只让账号不再接不固定账户的请求：总数不超过 2 × drainLimit 时，
// 分区可接单的 Worker 不少于 峰值 - drainLimit
func (manager *accountWorkerManager) drainTotalLimit(partition aistudio.PoolScope) int {
	return 2 * manager.drainLimit(partition)
}

// startDrain 在分区排空数低于上限时把账号标记排空并返回排空状态；已在排空、达到上限（占名额的排空数达到 drainLimit，
// 或全部排空数达到 drainTotalLimit）、账号已没有驻留 Worker、
// 已被其他路径选中淘汰、已不在账户池，或账号已不在 partition 时返回 nil。partition 为调用方（retirePass）在一轮开始时按成员快照
// 算出的分区，调用方按它核对了能否排空与可接替账户，排空开始后还要在它里面启动替补。ULTRA_INCLUDE_PRO 恰好在取快照与这里之间
// 切换时，这些判断都是对旧分区做的：照常写入的话，排空记在新分区（poolRuleChanged 会改标），替补却在旧分区启动，新分区少一个
// Worker 却多记一份让出额度。所以在 drainMu 内按当前成员重算，与 partition 不一致就不排空，登记留到下一轮按新的成员快照重新判断
// （poolRuleChanged 同样在 drainMu 内改标，写入的排空总记在当前分区）。
// soft 为真时为软排空（平均调用轮换，见本文件开头）：不标记账户池的排空，并且要给死槽位留一个排空名额与一个排空总数（占名额的排空数、
// 全部排空数加上它都仍低于各自的上限）。只留名额不留总数的话，轮换的旧号转为普通排空后一直有指定账户或文件绑定的请求时，
// 超过 drainSlotTimeout 就不再占名额，下一次轮换又能先启后停，这样的排空最长留到排空超时（1 小时以上），能把总数占满，
// 忙碌的死槽位随后排空不了、替补也启动不了。软排空另外要求分区的全部排空数低于 drainLimit：让出额度（drainCredit）最多 drainLimit 个，
// 已有 drainLimit 个排空（含超过 drainSlotTimeout、不再占名额的）时再软排空不会多让出一个槽位，峰值已满时接替的号必然因槽位已满启动不了
func (manager *accountWorkerManager) startDrain(accountID string, partition aistudio.PoolScope, soft bool) *drainState {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	// 锁顺序 drainMu 再到账户池锁，与下面的 SetDraining 相同；成员快照写时复制，这里只是一次加锁
	if partitionOf(accountID, manager.slotMembers()) != partition {
		return nil
	}
	slotLimit, totalLimit := manager.drainLimit(partition), manager.drainTotalLimit(partition)
	if soft {
		slotLimit--
		totalLimit = min(totalLimit-1, manager.drainLimit(partition))
	}
	if manager.drains[accountID] != nil || manager.drainSlotCountLocked(partition, time.Now()) >= slotLimit ||
		manager.drainCountLocked(partition) >= totalLimit {
		return nil
	}
	// 在 drainMu 内核对账号仍有驻留 Worker、没有被其他路径选中淘汰：retirePass 核对驻留之后，现场回收或清扫可能已关闭 Worker 并删除登记，
	// 此时写入的排空没有任何路径再清除。closeCleanupLeftovers 先把 warm 置为假再经 drainMu 清除排空，这里看到 warm 为真时随后的关闭一定会清除这次写入
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil || !account.warm.Load() || manager.victimReserved(accountID) {
		return nil
	}
	if !soft && !manager.pool.SetDraining(accountID, true) && !manager.pool.Draining(accountID) {
		return nil
	}
	drain := &drainState{partition: partition}
	drain.startedAt.Store(time.Now().UnixNano())
	drain.soft.Store(soft)
	manager.drains[accountID] = drain
	return drain
}

// hardenDrain 把软排空改为普通排空（标记账户池的排空，不固定账户的请求从此不再分给它），排空开始时间改为现在（排空超时从这里算）；
// 返回账号是否仍是这次的排空（已是普通排空时同样为真）。排空已被清除或换成另一次（Worker 已被其他路径关闭等）、账号已不在账户池时返回假
func (manager *accountWorkerManager) hardenDrain(accountID string, drain *drainState) bool {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	if drain == nil || manager.drains[accountID] != drain {
		return false
	}
	if !drain.soft.Load() {
		return true
	}
	if !manager.pool.SetDraining(accountID, true) && !manager.pool.Draining(accountID) {
		return false
	}
	drain.startedAt.Store(time.Now().UnixNano())
	drain.soft.Store(false)
	return true
}

// clearDrain 清除账号的排空标记，返回清除前的排空状态（不在排空时为 nil）
func (manager *accountWorkerManager) clearDrain(accountID string) *drainState {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	drain := manager.drains[accountID]
	if drain == nil {
		return nil
	}
	delete(manager.drains, accountID)
	manager.pool.SetDraining(accountID, false)
	return drain
}

// clearAllDrains 清除全部排空标记（ResetAll 与 Close 时）
func (manager *accountWorkerManager) clearAllDrains() {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	for accountID := range manager.drains {
		delete(manager.drains, accountID)
		manager.pool.SetDraining(accountID, false)
	}
}

// drainOf 返回账号的排空状态，不在排空时为 nil
func (manager *accountWorkerManager) drainOf(accountID string) *drainState {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	return manager.drains[accountID]
}

// drainPartition 返回排空当前记在的分区；poolRuleChanged 在 drainMu 内改标，这里同样在 drainMu 内读取
func (manager *accountWorkerManager) drainPartition(drain *drainState) aistudio.PoolScope {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	return drain.partition
}

// drainCount 返回分区内排空中的账号数
func (manager *accountWorkerManager) drainCount(partition aistudio.PoolScope) int {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	return manager.drainCountLocked(partition)
}

// drainCounts 按分区返回排空中的账号数（供状态接口显示），一次加锁；软排空（还在接单）不计
func (manager *accountWorkerManager) drainCounts() partitionCounts {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	var counts partitionCounts
	for _, drain := range manager.drains {
		if drain.soft.Load() {
			continue
		}
		counts[namesPartition(drain.partition)]++
	}
	return counts
}

// drainingAccounts 返回排空中的账号（主用供给按它把排空中的驻留 Worker 不计为热账户）；软排空（还在接单）不算
func (manager *accountWorkerManager) drainingAccounts() map[string]struct{} {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	accounts := make(map[string]struct{}, len(manager.drains))
	for accountID, drain := range manager.drains {
		if !drain.soft.Load() {
			accounts[accountID] = struct{}{}
		}
	}
	return accounts
}

// drainSnapshot 返回全部排空状态（含软排空）的副本，供平均调用轮换判断进行中的轮换与候选（drainState 的字段是原子量，副本外读取）
func (manager *accountWorkerManager) drainSnapshot() map[string]*drainState {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	drains := make(map[string]*drainState, len(manager.drains))
	for accountID, drain := range manager.drains {
		drains[accountID] = drain
	}
	return drains
}

// drainSlotCount 返回分区内占着排空名额（排空未超过 drainSlotTimeout）的账号数
func (manager *accountWorkerManager) drainSlotCount(partition aistudio.PoolScope) int {
	manager.drainMu.Lock()
	defer manager.drainMu.Unlock()
	return manager.drainSlotCountLocked(partition, time.Now())
}

// drainSlotCountLocked 返回分区内占着排空名额的账号数（调用方持有 drainMu）：排空超过 drainSlotTimeout 的仍在排空、仍计入 drainCredit，
// 但不计入这里，startDrain 按它与 drainLimit 比较
func (manager *accountWorkerManager) drainSlotCountLocked(partition aistudio.PoolScope, now time.Time) int {
	limit := manager.drainSlotTimeout()
	count := 0
	for _, drain := range manager.drains {
		if drain.partition == partition && drain.age(now) < limit {
			count++
		}
	}
	return count
}

func (manager *accountWorkerManager) drainCountLocked(partition aistudio.PoolScope) int {
	count := 0
	for _, drain := range manager.drains {
		if drain.partition == partition {
			count++
		}
	}
	return count
}

// drainCredit 返回分区容量判断中视为已让出的槽位数：分区内排空中、仍占着槽位（在 occupied 中；occupied 为 nil 时不核对）的 Worker 数，
// 最多 drainLimit 个。所有按峰值判断容量的地方（ensureWorker、standbyCapacity、状态接口）都按 占用 - drainCredit 与峰值比较
func (manager *accountWorkerManager) drainCredit(partition aistudio.PoolScope, occupied map[string]struct{}) int {
	manager.drainMu.Lock()
	count := 0
	for accountID, drain := range manager.drains {
		if drain.partition != partition {
			continue
		}
		if occupied != nil {
			if _, held := occupied[accountID]; !held {
				continue
			}
		}
		count++
	}
	manager.drainMu.Unlock()
	return min(count, manager.drainLimit(partition))
}

// drainSlotTimeout 返回排空占用排空名额的时限：REQUEST_TIMEOUT + 30 秒（拆分期限之前的排空超时，不超过 REQUEST_TIMEOUT 的请求都在
// 这之内结束）；生成服务没有设置时按默认请求超时。超过后排空标记保留，到 drainTimeout 才清除
func (manager *accountWorkerManager) drainSlotTimeout() time.Duration {
	timeout := time.Duration(manager.requestTimeout.Load())
	if timeout <= 0 {
		timeout = config.Default().RequestTimeout
	}
	return timeout + drainTimeoutGrace
}

// drainTimeout 返回排空超时：进行中的请求最长可能持续的时间加 30 秒。生成请求开始输出后不再受 REQUEST_TIMEOUT 限制，
// 最长到总时长上限（generateMaxDurationFor：1 小时，REQUEST_TIMEOUT 更长时按它）；生成服务没有设置时按默认请求超时
func (manager *accountWorkerManager) drainTimeout() time.Duration {
	return generateMaxDurationFor(manager.effectiveRequestTimeout()) + drainTimeoutGrace
}

// drainTimeoutFor 返回账号的排空超时：账号上有服务 long- 自动续写请求的租约时（aistudio.AccountPool.LongOutputActive），
// 进行中的请求最长持续到续写的绝对总时长上限再加体面结束的等待（longOutputMaxDurationFor），按它加 30 秒；否则同 drainTimeout
func (manager *accountWorkerManager) drainTimeoutFor(accountID string) time.Duration {
	if manager.pool != nil && manager.pool.LongOutputActive(accountID) {
		return longOutputMaxDurationFor(manager.effectiveRequestTimeout()) + drainTimeoutGrace
	}
	return manager.drainTimeout()
}

// effectiveRequestTimeout 返回生成服务设置的 REQUEST_TIMEOUT；没有设置时按默认请求超时
func (manager *accountWorkerManager) effectiveRequestTimeout() time.Duration {
	timeout := time.Duration(manager.requestTimeout.Load())
	if timeout <= 0 {
		timeout = config.Default().RequestTimeout
	}
	return timeout
}

// workerPrimaryModels 为 Worker 管理器使用的两份主用模型（已按降级判定的规则整理并排序）：normal 为普通号池的列表（PRIMARY_MODELS），
// ultra 为 Ultra 号池的列表（ULTRA_PRIMARY_MODELS），整份替换
type workerPrimaryModels struct {
	normal []string
	ultra  []string
}

// setPrimaryModels 记录两份主用模型（已按降级判定的规则整理并排序）
func (manager *accountWorkerManager) setPrimaryModels(normal []string, ultra []string) {
	manager.primaryModels.Store(&workerPrimaryModels{normal: normal, ultra: ultra})
}

// primaryModelLists 返回普通号池与 Ultra 号池的主用模型
func (manager *accountWorkerManager) primaryModelLists() (normal []string, ultra []string) {
	if models := manager.primaryModels.Load(); models != nil {
		return models.normal, models.ultra
	}
	return nil, nil
}

// primaryModelListFor 返回 Worker 分区判断死槽位、挑替补与统计供给用的主用模型：Ultra 分区与 Pro 分区（/pro 沿用 ULTRA_PRIMARY_MODELS）
// 用 Ultra 列表，其余用普通列表。ULTRA_EXCLUSIVE=false 时普通路径也能用 Ultra 账号，但 Ultra 分区仍不并入普通列表：否则普通号池的
// 主用模型冷却会把稀缺的 Ultra Worker 当成死槽位淘汰，而它们还能服务 Ultra 列表的模型
func (manager *accountWorkerManager) primaryModelListFor(partition aistudio.PoolScope) []string {
	normal, ultra := manager.primaryModelLists()
	switch partition {
	case aistudio.PoolScopeUltra, aistudio.PoolScopePro:
		return ultra
	case aistudio.PoolScopeExtra:
		// 补充池 Worker 服务所有路由：回收时的死槽位与冷成员排序用两份列表的并集
		return mergeModelLists(normal, ultra)
	}
	return normal
}

// deadSlotModelsFor 返回判断分区内死槽位用的模型：预热池的热门冷却模型与该分区的主用模型，去重并排序。
// 主用模型不等热门模型的 5% 阈值：重启后热门模型还没学到时同样有效
func (manager *accountWorkerManager) deadSlotModelsFor(partition aistudio.PoolScope) []string {
	return mergeModelLists(manager.hotModelList(), manager.primaryModelListFor(partition))
}

// deadSlotModelsForScope 返回按选号号池判断死槽位用的模型：Ultra、Pro 与普通号池各用自己分区的列表，不限号池与普通号池与 Ultra 号池
// （候选跨多个分区）用普通与 Ultra 列表的并集
func (manager *accountWorkerManager) deadSlotModelsForScope(scope aistudio.PoolScope) []string {
	switch scope {
	case aistudio.PoolScopeUltra, aistudio.PoolScopeNormal, aistudio.PoolScopePro:
		return manager.deadSlotModelsFor(scope)
	default:
		normal, ultra := manager.primaryModelLists()
		return mergeModelLists(manager.hotModelList(), mergeModelLists(normal, ultra))
	}
}

// mergeModelLists 合并两个已排序的模型列表，去重并排序；一边为空时直接返回另一边（不复制）
func mergeModelLists(left []string, right []string) []string {
	if len(right) == 0 {
		return left
	}
	if len(left) == 0 {
		return right
	}
	models := append(slices.Clone(left), right...)
	slices.Sort(models)
	return slices.Compact(models)
}

// serviceRunning 判断生成服务是否在运行；没有设置时（测试直接使用管理器）视为运行
func (manager *accountWorkerManager) serviceRunning() bool {
	if active := manager.serviceActive.Load(); active != nil {
		return (*active)()
	}
	return true
}

type replacementStartupKey struct{}

// withReplacementStartup 标记替补启动：分区没有空槽（含排空让出的）时 ensureWorker 按容量已满返回，不替换其他账号的空闲 Worker
func withReplacementStartup(ctx context.Context) context.Context {
	return context.WithValue(ctx, replacementStartupKey{}, true)
}

func replacementStartup(ctx context.Context) bool {
	replacement, _ := ctx.Value(replacementStartupKey{}).(bool)
	return replacement
}

// evictedWorker 为一个被淘汰的 Worker：所在分区、登记的冷却模型（全局冷却或不针对模型时为空）与淘汰前读取的排空状态
// （关闭 Worker 时排空已被清除）
type evictedWorker struct {
	partition aistudio.PoolScope
	models    []string
	drain     *drainState
}

// replacementsFor 在淘汰之后、调用预热之前返回要启动替补的被淘汰 Worker：排空开始时的替补已启动或仍在启动的不再补；
// 分区驻留与启动中的 Worker 低于预热目标时缺口由随后的预热补齐，替补只补其余部分（WARM_WORKER_LIMIT 低于驻留数时预热一个都不补）。
// 必须在预热开始之前统计，否则预热刚启动的 Worker 会被算进驻留数，替补与预热重复补同一个槽位
func (manager *accountWorkerManager) replacementsFor(evicted []evictedWorker) []evictedWorker {
	pending := make(map[aistudio.PoolScope][]evictedWorker, len(workerPartitions))
	for _, worker := range evicted {
		if worker.drain != nil && !worker.drain.replacementFailed() {
			continue
		}
		pending[worker.partition] = append(pending[worker.partition], worker)
	}
	if len(pending) == 0 {
		return nil
	}
	members := manager.slotMembers()
	resident := make(map[aistudio.PoolScope]map[string]struct{}, len(workerPartitions))
	for _, ids := range [][]string{manager.WarmAccountIDs(), manager.OpeningAccountIDs()} {
		for _, accountID := range ids {
			partition := partitionOf(accountID, members)
			if resident[partition] == nil {
				resident[partition] = make(map[string]struct{})
			}
			resident[partition][accountID] = struct{}{}
		}
	}
	var plan []evictedWorker
	for _, partition := range workerPartitions {
		workers := pending[partition]
		fill := max(0, manager.prewarmTargetFor(partition)-len(resident[partition]))
		if fill < len(workers) {
			plan = append(plan, workers[fill:]...)
		}
	}
	return plan
}

// startReplacements 为 replacementsFor 选出的被淘汰 Worker 各启动一个替补
func (manager *accountWorkerManager) startReplacements(plan []evictedWorker, reason string) {
	for _, worker := range plan {
		manager.startReplacement(worker.partition, worker.models, reason, nil)
	}
}

// startReplacement 在后台为分区启动一个替补 Worker（见本文件开头的说明）。models 为被淘汰的 Worker 登记的冷却模型（全局冷却为空），
// reason 写进日志；drain 不为 nil 时为排空开始时的替补，结果记在排空状态里。是否需要替补由调用方判断（排空开始时总是需要，
// 旧 Worker 仍驻留、预热不会为它补；淘汰之后见 replacementsFor）
func (manager *accountWorkerManager) startReplacement(partition aistudio.PoolScope, models []string, reason string, drain *drainState) {
	// 先取 context 再判断运行状态：停止服务时先改状态再取消后台启动，判断通过时取到的 context 一定会被随后的 ResetAll 取消
	ctx := manager.backgroundContext()
	if ctx.Err() != nil || !manager.serviceRunning() {
		drain.finishReplacement(replacementFailed)
		return
	}
	models = slices.Clone(models)
	go func() {
		if drain != nil {
			// 排空开始之后、挑替补之前 ULTRA_INCLUDE_PRO 可能又切换了：poolRuleChanged 已把排空改记到新分区，
			// 替补跟着排空走，让出额度与替补总在同一个分区
			partition = manager.drainPartition(drain)
		}
		result, spareFault := manager.runReplacement(ctx, partition, models, reason)
		if drain != nil {
			drain.spareFault.Store(spareFault)
		}
		drain.finishReplacement(result)
	}()
}

// runReplacement 挑选并启动替补，返回结果：replacementStarted 为启动成功（替补账号已由其他路径在启动时也算成功），
// replacementNoRoom 为分区没有空槽（errAccountWorkerCapacity，排空让出的槽位已被请求路径的扩容占去），其余为 replacementFailed
// （含 WAA runtime 由其他进程占用：只说明这个号用不了，槽位并没有被别人占去）。spareFault 为没有启动是挑中的那个号自己的原因
// （浏览器启动失败、WAA runtime 由其他进程占用）：换一个备用号多半就能启动；没有可挑的号、出口限流、服务停止、槽位已满时为假
func (manager *accountWorkerManager) runReplacement(
	ctx context.Context, partition aistudio.PoolScope, models []string, reason string,
) (result int32, spareFault bool) {
	warm := manager.WarmAccountIDs()
	scope := retirement{models: models}.scopeLabel()
	accountID := manager.pickReplacement(ctx, partition, models, warm)
	if accountID == "" {
		manager.requests.log("service", "INFO", fmt.Sprintf(
			"%s 替补跳过 | 原因=%s | 范围=%s | 分区内没有能服务这些模型、对热门与主用模型都没有长时间冷却的备用账号",
			workerLogName(partition), reason, scope,
		))
		return replacementFailed, false
	}
	manager.requests.log(accountID, "INFO", fmt.Sprintf(
		"%s 替补启动 | 原因=%s | 范围=%s | %s=%d/%d",
		workerLogName(partition), reason, scope, workerSlotName(partition), len(manager.warmAccountIDsIn(partition)), manager.maxActiveFor(partition),
	))
	bootstrapModel := ""
	if len(models) > 0 {
		bootstrapModel = models[0]
	}
	taskCtx, cancel := context.WithTimeout(
		withWorkerStartSource(withReplacementStartup(withBackgroundStartup(ctx)), workerStartReplacement),
		time.Duration(manager.initTimeout.Load())+warmTaskGrace,
	)
	defer cancel()
	_, err := manager.ensureWorker(taskCtx, accountID, bootstrapModel, false)
	switch {
	case err == nil:
		manager.clearWarmFailure(accountID)
		return replacementStarted, false
	case errors.Is(err, errAccountWorkerOpening):
		return replacementStarted, false
	case ctx.Err() != nil:
		return replacementFailed, false
	case errors.Is(err, errEgressColdStartPaused):
		// 出口限流中、补位名额已满：不算启动失败，空出的槽位由随后的预热按补位名额补上
		manager.requests.log(accountID, "INFO", fmt.Sprintf(
			"%s 替补未启动 | 原因=%s | %s", workerLogName(partition), reason, egressColdStartPausedReason,
		))
		return replacementFailed, false
	case errors.Is(err, errAccountWorkerCapacity), errors.Is(err, errAccountRuntimeBusy), errors.Is(err, errProxyPoolPortPaused):
		manager.requests.log(accountID, "INFO", fmt.Sprintf(
			"%s 替补未启动 | 原因=%s | %s", workerLogName(partition), reason, strings.TrimSpace(err.Error()),
		))
		if errors.Is(err, errAccountWorkerCapacity) {
			return replacementNoRoom, false
		}
		return replacementFailed, true
	default:
		manager.noteWarmFailure(accountID)
		manager.requests.log(accountID, "WARN", fmt.Sprintf("%s 替补启动失败 | 原因=%s | 错误=%v", workerLogName(partition), reason, err))
		return replacementFailed, true
	}
}

// pickReplacement 在分区内挑一个替补账号：能服务 models 的空闲备用账号（按调度索引分类，见 replacementCandidates），
// 去掉预热失败冷却中、正在启动、被其他进程占用与已有 Worker 的账号，并且对热门与主用模型（以及 models）都没有长时间冷却；
// 先按能服务的主用模型个数、其次热门模型个数、同分按近期成功排序，再按批核对，最多 replacementScanLimit 个，没有合适的返回空
func (manager *accountWorkerManager) pickReplacement(ctx context.Context, partition aistudio.PoolScope, models []string, warm []string) string {
	standby := manager.replacementCandidates(ctx, partition, models, warm)
	if len(standby) == 0 {
		return ""
	}
	// 与预热同一排序（见 rankColdCandidates）：近期成功过、对主用模型长时间冷却的账号（仍能服务登记的其他模型）整组排在前面时，
	// 上千个这样的账号会用完下面的核对名额，能服务主用模型的账号轮不到；只看冷却键的核对也会选中目录里没有主用模型的近期成功账号
	standby = manager.rankColdCandidates(partition, standby)
	// 停放的疑似账户（重启前判定需要登录，见 auth_required.go）排在最后：前面的候选用完核对名额（replacementScanLimit）时轮不到它们
	standby = manager.deferParked(standby)
	avoid := manager.deadSlotModelsFor(partition)
	if len(models) > 0 {
		avoid = append(slices.Clone(avoid), models...)
		slices.Sort(avoid)
		avoid = slices.Compact(avoid)
	}
	failures := manager.recentWarmFailures(time.Now())
	for start := 0; start < len(standby) && start < replacementScanLimit; start += replacementScanBatch {
		batch := excludeAccountIDs(standby[start:min(start+replacementScanBatch, len(standby))], failures)
		batch, _ = manager.withoutOpening(batch)
		batch, _ = manager.runtimeAvailable(batch)
		batch = manager.coldAccounts(batch)
		if len(batch) == 0 {
			continue
		}
		cooling := manager.pool.LongCoolingSet(batch, avoid, rotationMinRemaining, false)
		for _, accountID := range batch {
			if _, cooled := cooling[accountID]; !cooled {
				return accountID
			}
		}
	}
	return ""
}

// replacementCandidates 返回分区内能服务 models 的空闲备用账号（多个模型时取交集）。全局冷却的登记没有模型，改按主用模型分类，
// 替补要能服务主用模型；没有主用模型（或主用模型在分区内没有候选）时按预热的候选（全部初始化模型）。
// 登记的模型分类失败（目录变化后没有账号支持）时不挑替补
func (manager *accountWorkerManager) replacementCandidates(
	ctx context.Context, partition aistudio.PoolScope, models []string, warm []string,
) []string {
	targets := models
	if len(targets) == 0 {
		targets = manager.primaryModelListFor(partition)
	}
	var standby []string
	matched := false
	for _, modelID := range targets {
		groups, err := manager.pool.ClassifyCandidatesCached(aistudio.AccountSelection{
			ModelID: modelID, Method: "generateContent", Pool: partition,
		}, warm)
		if err != nil {
			if len(models) > 0 {
				return nil
			}
			continue
		}
		if !matched {
			standby, matched = groups.StandbyReady, true
			continue
		}
		standby = intersectAccountIDs(standby, groups.StandbyReady)
	}
	if matched {
		return standby
	}
	groups, err := manager.classifyBootstrapCandidates(ctx, warm, partition)
	if err != nil {
		return nil
	}
	return groups.StandbyReady
}

// intersectAccountIDs 返回同时出现在两个列表中的账户，保持 left 的顺序
func intersectAccountIDs(left []string, right []string) []string {
	keep := make(map[string]struct{}, len(right))
	for _, accountID := range right {
		keep[accountID] = struct{}{}
	}
	result := make([]string, 0, min(len(left), len(right)))
	for _, accountID := range left {
		if _, ok := keep[accountID]; ok {
			result = append(result, accountID)
		}
	}
	return result
}

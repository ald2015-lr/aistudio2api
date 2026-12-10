package app

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

const (
	// keepWarmInterval 为检查常驻 Worker 是否达标的周期
	keepWarmInterval = 5 * time.Second
	// warmFailureBackoff 为预热失败的账户在此期间内不再被自动预热
	warmFailureBackoff = 5 * time.Minute
	// warmFailureMemory 为启动失败记录保留的时长（成功一次即清除）：平均调用把这段时间内失败过的号排在冷启动候选最后（见 rankColdCandidates）
	warmFailureMemory = balancedColdFailHold
	// cleanupRetryFirst、cleanupRetryMax 为清理失败（浏览器关不掉、运行时租约释放失败）的账户后台重试间隔
	cleanupRetryFirst = 30 * time.Second
	cleanupRetryMax   = 10 * time.Minute
)

// keepWarm 服务运行期间持续把常驻 Worker 补齐到目标数：
// 预热一轮暂时找不到可启动账户（模型目录仍在同步、账户刚启用或刚导入）时，
// 过几秒自动再补，不依赖其他事件触发；已在预热时 StartPrewarm 会直接返回
func (service *trackedService) keepWarm(dataContext context.Context) {
	ticker := time.NewTicker(keepWarmInterval)
	defer ticker.Stop()
	lastRotation := time.Now()
	for {
		select {
		case <-dataContext.Done():
			return
		case <-ticker.C:
		}
		service.lifecycleMu.Lock()
		running := service.state.Load() == serviceRunning && service.dataContext == dataContext
		service.lifecycleMu.Unlock()
		if !running {
			return
		}
		lastRotation = service.keepWarmPass(dataContext, lastRotation)
	}
}

// keepWarmPass 为 keepWarm 的一个周期，返回最近一次冷却轮换的时间
func (service *trackedService) keepWarmPass(dataContext context.Context, lastRotation time.Time) time.Time {
	// 驻留 Worker 中的死槽位每个周期补登记淘汰（忙碌的由淘汰循环排空），全局长时间冷却的空闲 Worker 每个周期清扫，
	// 不等 30 秒一轮的按模型轮换
	service.registerDeadWorkers()
	// 已不可调度（需要登录、已停用、没有模型目录、需要验证账号的整户暂停生效中）的驻留 Worker 同样每个周期补登记释放（见 worker_unschedulable.go）
	service.registerUnschedulableWorkers()
	service.sweepDeadWorkers(dataContext)
	if time.Since(lastRotation) >= rotationInterval {
		lastRotation = time.Now()
		service.rotateCooledWorkers(dataContext)
	}
	// 平均调用（见 balanced.go）：自带 30 秒节奏，未开启时什么也不做
	service.balancedPass(dataContext, time.Now())
	// 补充池对账（见 extra_pool.go）：成员、归还与释放。放在主分区补齐预热之前，归还先于主分区的预热判断；补充池预热在最后
	// （主预热先拿冷启动名额）。补充池关闭且没有补充池 Worker 时什么也不做
	extraPassView := service.extraReconcile(dataContext)
	workers := service.workers
	workers.sweepFailedWorkers(dataContext)
	workers.retryPendingCleanup()
	// 主用模型供给约每 30 秒统计一次（主用模型列表变化时立即重新统计），状态接口只读缓存；号池额度一览在它之后同一周期统计
	// （供给重新统计时一并重新统计，见 quota_overview.go），接口只读缓存
	now := time.Now()
	refreshed := workers.refreshPrimarySupply(now)
	workers.refreshQuotaOverview(now, refreshed)
	// 额度试探的顺带清理与限频状态行的补写（见 quota_probe_watch.go）：没有冷启动判断时学习期照样到时退出、积压的行照样写出
	service.quotaProbeTick()
	// 权益规则与账户目录的对照：目录、权益或规则变化后才重算（账户池按版本缓存）。有新的内容时写日志：目录明确标注可用的写一行 WARN，
	// 只是没有标注的按配置项与模型合并写一行 INFO，不在任何目录里的名称写一行 WARN（见 checkTierRules）
	service.checkTierRules()
	// PRO_POOL 默认开启的升级提示（见 pro_pool.go）：变成需要提示时写一行 WARN
	service.checkProPoolNotice()
	// IP 池的浏览器上限随 Pro 分区有没有账户变化（见 worker_proxy.go）
	service.syncProxyPoolCapacity()
	// 各分区各自按自己的预热目标判断
	mainStarted := workers.prewarmNeeded()
	if mainStarted {
		workers.StartPrewarm(dataContext)
	}
	// 补充池预热排在主分区补齐预热之后（I8）；补充池关闭且没有补充池 Worker 时 extraPassView 为 nil，什么也不做
	workers.extraLaunchAfterPrewarm(extraPassView, mainStarted)
	return lastRotation
}

// noteWarmFailure 记录一次预热失败
func (manager *accountWorkerManager) noteWarmFailure(accountID string) {
	manager.warmFailMu.Lock()
	if manager.warmFailures == nil {
		manager.warmFailures = make(map[string]time.Time)
	}
	manager.warmFailures[accountID] = time.Now()
	manager.warmFailMu.Unlock()
}

// clearWarmFailure 账户预热成功后清除失败记录
func (manager *accountWorkerManager) clearWarmFailure(accountID string) {
	manager.warmFailMu.Lock()
	delete(manager.warmFailures, accountID)
	manager.warmFailMu.Unlock()
}

// recentWarmFailures 返回冷却期内预热失败过的账户，并顺带清理过期记录
func (manager *accountWorkerManager) recentWarmFailures(now time.Time) map[string]struct{} {
	return manager.warmFailuresWithin(now, warmFailureBackoff)
}

// warmFailuresWithin 返回 within 之内预热（或替补）启动失败过、之后没有成功过的账户，并顺带清理超过 warmFailureMemory 的记录。
// 记录保留 warmFailureMemory（平均调用把这段时间内失败过的号排在冷启动候选最后，见 rankColdCandidates）；
// 只按 warmFailureBackoff 读的地方（recentWarmFailures）与原来一致
func (manager *accountWorkerManager) warmFailuresWithin(now time.Time, within time.Duration) map[string]struct{} {
	manager.warmFailMu.Lock()
	defer manager.warmFailMu.Unlock()
	recent := make(map[string]struct{}, len(manager.warmFailures))
	for accountID, failedAt := range manager.warmFailures {
		age := now.Sub(failedAt)
		if age < within {
			recent[accountID] = struct{}{}
		}
		if age >= max(warmFailureBackoff, warmFailureMemory) {
			delete(manager.warmFailures, accountID)
		}
	}
	return recent
}

// warmIdleLogInterval 为同一预热等待原因重复记录的最短间隔
const warmIdleLogInterval = 5 * time.Minute

// noteWarmIdle 记录预热无法继续的原因；原因不变时每 5 分钟最多记录一次
func (manager *accountWorkerManager) noteWarmIdle(level string, reason string, message string) {
	manager.warmFailMu.Lock()
	now := time.Now()
	if reason == manager.warmIdleReason && now.Sub(manager.warmIdleAt) < warmIdleLogInterval {
		manager.warmFailMu.Unlock()
		return
	}
	manager.warmIdleReason = reason
	manager.warmIdleAt = now
	manager.warmFailMu.Unlock()
	manager.requests.log("service", level, message)
}

// prewarmState 返回预热循环的实时状态：是否在跑、进行中的任务数、本轮已启动数、
// 本轮时长、循环距上次推进的秒数（持续变大说明循环被卡住），以及最近一次暂停原因
func (manager *accountWorkerManager) prewarmState() api.AdminPrewarmState {
	state := api.AdminPrewarmState{Active: manager.fillActive.Load()}
	manager.warmFailMu.Lock()
	state.Reason = manager.warmIdleReason
	manager.warmFailMu.Unlock()
	if !state.Active {
		return state
	}
	now := time.Now()
	state.Inflight = int(manager.fillInflight.Load())
	state.Launched = int(manager.fillLaunched.Load())
	if startedAt := manager.fillStartedAt.Load(); startedAt > 0 {
		state.RoundSeconds = int64(now.Sub(time.Unix(0, startedAt)) / time.Second)
	}
	if loopAt := manager.fillLoopAt.Load(); loopAt > 0 {
		state.LoopAgeSeconds = int64(now.Sub(time.Unix(0, loopAt)) / time.Second)
	}
	return state
}

const (
	// rotationInterval 为检查预热池冷却轮换的周期
	rotationInterval = 30 * time.Second
	// rotationMinRemaining 冷却剩余不少于该时长才视为长时间不可用（排除一分钟内恢复的分钟限额）
	rotationMinRemaining = 15 * time.Minute
	// coldRankMinRemaining 为冷启动候选排序（预热与替补的 preferUncooled、请求路径挑备用账号的 preferred，见 coldRankModels）
	// 判断能否服务的冷却阈值：剩余不少于它的冷却排在没有冷却的账户之后。
	// 排序只是偏好、不排除候选，所以比 rotationMinRemaining 严：单模型 403 冷却（30 分钟、6 小时）进入最后 15 分钟时仍按
	// rotationMinRemaining 算能服务，与能服务主用模型、从没用过的账户同分，近期成功过的反而排前；启动后冷却一到期，第一个主用模型
	// 请求多半又是 403，重新冷却成死槽位再淘汰替补。分钟限额等短冷却（不到 aistudio.ShortCooldownMax）仍算能服务
	coldRankMinRemaining = aistudio.ShortCooldownMax
	// rotationMinShare 与 rotationMinAccounts：一个模型在预热池中长时间冷却的账户达到
	// max(下限, 预热数×比例) 时才进行轮换，避免为少用的模型反复重启浏览器。
	// 只约束按模型的冷却：全局冷却的账号对任何模型都是死槽位，由 sweepDeadWorkers 与冷却登记不设阈值地淘汰
	rotationMinShare    = 0.05
	rotationMinAccounts = 3
	// rotationWarmupGrace 刚就绪不久的 Worker 不参与轮换
	rotationWarmupGrace = 2 * time.Minute
)

// setHotModels 记录预热池中被大量长时间冷却的模型
func (manager *accountWorkerManager) setHotModels(models []string) {
	manager.hotModels.Store(&models)
}

func (manager *accountWorkerManager) hotModelList() []string {
	if models := manager.hotModels.Load(); models != nil {
		return *models
	}
	return nil
}

// preferUncooled 把分区内的候选账户按能服务的该分区主用模型个数从多到少排列，同数再按能服务的热门模型（不含主用模型）个数，
// 仍相同时保持原顺序（稳定排序），预热时优先启动还能服务主用模型的账户；Ultra 分区按 Ultra 列表，普通分区按普通列表（见 primaryModelListFor）。
// 主用模型先比、热门模型后比：两类合在一起按个数计分时，能服务主用模型、但在热门模型（如大量每日限额的 flash）上冷却的账户，
// 与对主用模型 403 冷却、仍能服务热门模型的近期成功账户同分，后者排前，又启动了对主用模型冷却的账户。
// 能否服务按候选集成员判断（目录、权益、启用通道都支持且冷却剩余不到 coldRankMinRemaining，见 aistudio.ServeableCounts）：只看冷却键会把
// 目录里根本没有主用模型的账户当成“没冷却”排在前面。都服务不了时仍然保留原顺序，它们还能服务其他模型
func (manager *accountWorkerManager) preferUncooled(partition aistudio.PoolScope, accountIDs []string) []string {
	if len(accountIDs) <= 1 {
		return accountIDs
	}
	models := manager.coldRankModelsFor(partition)
	if models.empty() {
		return accountIDs
	}
	ranks := models.rankInto(manager.pool, accountIDs, make(map[string]coldRank, len(accountIDs)))
	result := slices.Clone(accountIDs)
	slices.SortStableFunc(result, func(left string, right string) int {
		return compareColdRank(ranks[left], ranks[right])
	})
	return result
}

// coldRankModels 为冷启动候选排序用的两份模型列表：分区主用模型，与去掉主用模型的热门模型。预热、替补（preferUncooled）与
// 请求路径挑备用账号（standbyCapacity.preferred）共用，免得两边口径再分开：原先 preferred 按主用与热门合计个数、15 分钟阈值计分，
// 同分时按账号 ID 先启动对主用模型冷却的账号
type coldRankModels struct {
	primary []string
	hot     []string
}

// coldRank 为冷启动候选的排序分：能服务的分区主用模型个数与热门模型（不含主用模型）个数
type coldRank struct {
	primary int
	hot     int
}

// coldRankModelsFor 返回分区的冷启动候选排序列表：Ultra 分区按 Ultra 主用模型，普通分区按普通列表（见 primaryModelListFor）
func (manager *accountWorkerManager) coldRankModelsFor(partition aistudio.PoolScope) coldRankModels {
	primary := manager.primaryModelListFor(partition)
	hot := slices.DeleteFunc(slices.Clone(manager.hotModelList()), func(modelID string) bool {
		return slices.Contains(primary, modelID)
	})
	return coldRankModels{primary: primary, hot: hot}
}

// empty 判断两份列表是否都为空（不用排序）
func (models coldRankModels) empty() bool {
	return len(models.primary) == 0 && len(models.hot) == 0
}

// rankInto 按候选集成员核对 accountIDs 能服务两份列表里各几个模型（冷却剩余不到 coldRankMinRemaining 的算能服务，
// 见 aistudio.ServeableCounts），写进 ranks 并返回它；每份非空列表加锁一次，空列表不核对、计 0
func (models coldRankModels) rankInto(pool *aistudio.AccountPool, accountIDs []string, ranks map[string]coldRank) map[string]coldRank {
	var primary, hot map[string]int
	if len(models.primary) > 0 {
		primary = pool.ServeableCounts(accountIDs, models.primary, coldRankMinRemaining)
	}
	if len(models.hot) > 0 {
		hot = pool.ServeableCounts(accountIDs, models.hot, coldRankMinRemaining)
	}
	for _, accountID := range accountIDs {
		ranks[accountID] = coldRank{primary: primary[accountID], hot: hot[accountID]}
	}
	return ranks
}

// compareColdRank 为冷启动候选稳定排序的比较函数：能服务的主用模型多的在前，同数再比热门模型，仍相同时为 0（保持原顺序）
func compareColdRank(left coldRank, right coldRank) int {
	if diff := right.primary - left.primary; diff != 0 {
		return diff
	}
	return right.hot - left.hot
}

// rankColdCandidates 整理预热与替补的冷启动候选：先去掉坏号、把近期成功过的账号整组排前（见 orderColdCandidates），
// 再按能服务的分区主用模型个数、其次热门模型个数稳定排序（见 preferUncooled），近期成功只在同分时优先。两步不能反过来：近期成功过的账号
// 多半正是用到冷却的（如对主用模型单模型 403 无权限、仍能服务其他模型），先按能否服务排序、再把近期成功的整组前移，
// 它们会排在能服务主用模型、从没用过的账号前面，预热一直启动对主用模型冷却的账号。
// 平均调用开启时（见 balanced.go）两步之间再按今日发送数从少到多稳定排序：最终顺序为能服务的主用模型数↓、热门模型数↓、今日发送↑、
// 近期成功优先、原顺序。今日发送只在同一档里起作用：刚被轮换换下的号比接替它的号多发了至少 50 次，同档时排在接替的号后面；
// 能服务的模型更多的号仍排在前面，所以轮换只换下能服务的主用、热门模型不比接替的号多的驻留号（见 pickRotation），
// 否则它关掉后补位的预热或替补又会先挑回它。
// 平均调用开启时，balancedColdFailHold 内启动失败过（之后没有成功）的号整组排在最后（组内顺序同上）：今日发送最少的往往正是一个
// 从没启动成功过的号（固定代理失效、启动超时等），预热失败记录只挡 5 分钟，到期后它又排第一，接替、预热、死槽位替补一直先挑它，
// 平均调用轮换每次都以“替补没有启动”取消，整个分区不再轮换。原先近期成功的号整组排前，坏号自然在健康号后面，不需要这一步
func (manager *accountWorkerManager) rankColdCandidates(partition aistudio.PoolScope, accountIDs []string) []string {
	ordered := manager.orderColdCandidates(accountIDs)
	counts := manager.balancedUsageCounts()
	if counts == nil {
		return manager.preferUncooled(partition, ordered)
	}
	ordered = manager.preferUncooled(partition, sortByUsage(ordered, counts))
	failed := manager.warmFailuresWithin(time.Now(), balancedColdFailHold)
	if len(failed) == 0 {
		return ordered
	}
	result := make([]string, 0, len(ordered))
	for _, accountID := range ordered {
		if _, ok := failed[accountID]; !ok {
			result = append(result, accountID)
		}
	}
	for _, accountID := range ordered {
		if _, ok := failed[accountID]; ok {
			result = append(result, accountID)
		}
	}
	return result
}

// sweepDeadWorkers 淘汰预热池中全局长时间冷却（每日限额冻结整个账号）的空闲 Worker。这样的 Worker 对任何模型都是死槽位，
// 不受 hotModelsIn 按模型的 5% 阈值限制：本进程写入的冷却在 applyQuotaCooldown 时就已登记淘汰（见 worker_retire.go），
// 这里兜底处理其他进程写入的冷却与登记后仍在重试的 Worker。每个 keepWarm 周期两个分区合计最多关闭 WARM_STARTUP_CONCURRENCY 个，
// 关闭并发进行；接替的 Worker 由预热经冷启动名额补齐，不会超过启动并发。只在分区内有可接替的账户时淘汰。
// 不可调度的账号（需要验证账号的整户暂停也是全局冷却）不在这里清扫，只走释放（见 worker_unschedulable.go）：不要求可接替账户、
// 不启替补，日志口径一致
func (service *trackedService) sweepDeadWorkers(ctx context.Context) int {
	workers := service.workers
	allWarm := workers.WarmAccountIDs()
	dead := service.pool.LongCoolingSet(allWarm, nil, rotationMinRemaining, true)
	dropUnschedulable(service.pool, dead)
	if len(dead) == 0 || ctx.Err() != nil {
		return 0
	}
	budget := max(workers.warmConcurrencyValue(), 1)
	members := workers.slotMembers()
	opening := workers.OpeningAccountIDs()
	type victim struct {
		accountID string
		partition aistudio.PoolScope
	}
	var victims []victim
	for _, partition := range workerPartitions {
		if len(victims) >= budget {
			break
		}
		warm := inPartition(allWarm, members, partition)
		candidates := make([]string, 0, len(warm))
		for _, accountID := range warm {
			if _, cooled := dead[accountID]; !cooled {
				continue
			}
			if _, starting := workers.openingSet.Load(accountID); starting {
				continue
			}
			workers.mu.RLock()
			account := workers.accounts[accountID]
			workers.mu.RUnlock()
			if account == nil || !account.startupMu.TryLock() {
				continue
			}
			account.startupMu.Unlock()
			candidates = append(candidates, accountID)
		}
		if len(candidates) == 0 {
			continue
		}
		occupied := make(map[string]struct{}, len(warm)+len(opening))
		for _, accountID := range warm {
			occupied[accountID] = struct{}{}
		}
		for _, accountID := range inPartition(opening, members, partition) {
			occupied[accountID] = struct{}{}
		}
		// 补充池 Worker 的账户已占着槽位，不算可接替的备用号（见 excludeExtraOwned）
		workers.excludeExtraOwned(occupied)
		limit := min(budget-len(victims), len(candidates))
		limit = min(limit, service.pool.SpareAccounts(partition, occupied, nil, rotationMinRemaining, limit))
		for _, accountID := range candidates {
			if limit <= 0 {
				break
			}
			if !workers.tryReserveVictim(accountID) {
				continue
			}
			victims = append(victims, victim{accountID: accountID, partition: partition})
			limit--
		}
	}
	if len(victims) == 0 {
		return 0
	}
	var closes sync.WaitGroup
	var retired atomic.Int32
	closed := make([]bool, len(victims))
	drains := make([]*drainState, len(victims))
	for index, target := range victims {
		closes.Add(1)
		drains[index] = workers.drainOf(target.accountID)
		go func(index int, target victim) {
			defer closes.Done()
			evicted, err := workers.evictIdleWorkerFor(ctx, target.accountID, workerStopCoolingSweep)
			workers.releaseVictim(target.accountID)
			if err != nil {
				if ctx.Err() == nil {
					service.requests.log(target.accountID, "WARN", fmt.Sprintf("WAA Worker 冷却清扫失败 | 错误=%v", err))
				}
				return
			}
			if evicted {
				workers.dropRetirement(target.accountID)
				closed[index] = true
				retired.Add(1)
			}
		}(index, target)
	}
	closes.Wait()
	count := int(retired.Load())
	if count == 0 {
		return 0
	}
	service.requests.log("service", "INFO", fmt.Sprintf(
		"WAA Worker 冷却清扫 | 关闭全局冷却的空闲 Worker=%d | 预热池中全局冷却=%d/%d", count, len(dead), len(allWarm),
	))
	// 低于预热目标的部分由预热补齐，其余（WARM_WORKER_LIMIT 低于驻留数时预热不补）由替补保持驻留数；在预热开始前统计
	evicted := make([]evictedWorker, 0, count)
	for index, target := range victims {
		if closed[index] {
			evicted = append(evicted, evictedWorker{partition: target.partition, drain: drains[index]})
		}
	}
	plan := workers.replacementsFor(evicted)
	workers.StartPrewarm(ctx)
	workers.startReplacements(plan, "冷却清扫")
	return count
}

// rotateCooledWorkers 把预热池中被长时间冷却占住的空闲 Worker（如当天某模型额度已用完）
// 换成没有冷却的账户。原先只有请求到来、找不到可用的预热 Worker 时才现场启动或替换浏览器，
// 这几秒到十几秒都算在请求的等待时间里；这里在后台提前完成。
// 普通与 Ultra 分区分别统计与轮换：只淘汰本分区的 Worker，接替的账户也按本分区统计，随后由预热按本分区补齐；
// 一轮最多替换的数量两个分区共用启动预热并发。按模型的轮换有阈值；全局冷却的账号见 sweepDeadWorkers
func (service *trackedService) rotateCooledWorkers(ctx context.Context) {
	workers := service.workers
	members := workers.slotMembers()
	allWarm := workers.WarmAccountIDs()
	opening := workers.OpeningAccountIDs()
	var allHot []string
	var details []string
	// evicted 为本轮被淘汰的 Worker，随后按 replacementsFor 启动替补
	var evicted []evictedWorker
	rotated := 0
	budget := workers.warmConcurrencyValue()
	for _, partition := range workerPartitions {
		warm := inPartition(allWarm, members, partition)
		if len(warm) == 0 {
			continue
		}
		hot, counts := service.hotModelsIn(warm)
		allHot = append(allHot, hot...)
		if len(hot) == 0 || budget-rotated <= 0 || ctx.Err() != nil {
			continue
		}
		count, drains := service.rotatePartition(ctx, partition, warm, opening, hot, budget-rotated)
		if count == 0 {
			continue
		}
		for _, drain := range drains {
			evicted = append(evicted, evictedWorker{partition: partition, models: hot, drain: drain})
		}
		rotated += count
		// 普通分区不加前缀（原有写法），Ultra 与 Pro 分区的模型前加分区名
		prefix := ""
		if partition != aistudio.PoolScopeNormal {
			prefix = balancedPartitionName(partition) + " "
		}
		for _, modelID := range hot {
			details = append(details, fmt.Sprintf("%s%s %d/%d", prefix, modelID, counts[modelID], len(warm)))
		}
	}
	sort.Strings(allHot)
	workers.setHotModels(slices.Compact(allHot))
	if rotated == 0 {
		return
	}
	service.requests.log("service", "INFO", fmt.Sprintf(
		"WAA Worker 冷却轮换 | 替换=%d | 预热池中长时间冷却=%s", rotated, strings.Join(details, "，"),
	))
	// 低于预热目标的部分由预热补齐，其余（WARM_WORKER_LIMIT 低于驻留数时预热不补）由替补保持驻留数；在预热开始前统计
	plan := workers.replacementsFor(evicted)
	workers.StartPrewarm(ctx)
	workers.startReplacements(plan, "冷却轮换")
}

// hotModelsIn 返回分区预热池中被大量 Worker 长时间冷却的模型与各模型的冷却数
func (service *trackedService) hotModelsIn(warm []string) ([]string, map[string]int) {
	threshold := max(rotationMinAccounts, int(float64(len(warm))*rotationMinShare))
	counts := service.pool.LongCooldownModels(warm, rotationMinRemaining)
	hot := make([]string, 0)
	for modelID, count := range counts {
		if count >= threshold {
			hot = append(hot, modelID)
		}
	}
	sort.Strings(hot)
	return hot, counts
}

// rotatePartition 在分区内淘汰最多 limit 个在热门模型上长时间冷却的空闲 Worker，返回淘汰数与被淘汰账号淘汰前的排空状态
// （每个被淘汰的 Worker 一项，不在排空时为 nil，供随后启动替补）。
// 不可调度的账号（需要验证账号的整户暂停等）不在这里轮换，只走释放（见 worker_unschedulable.go），与 sweepDeadWorkers 一致：
// 同一个 keepWarm 周期里 registerUnschedulableWorkers 只登记、异步唤醒淘汰循环，轮换先抢到时会按“冷却轮换”关闭并按热门模型
// 多冷启动一个替补
func (service *trackedService) rotatePartition(
	ctx context.Context, partition aistudio.PoolScope, warm []string, openingIDs []string, hot []string, limit int,
) (int, []*drainState) {
	workers := service.workers
	occupied := make(map[string]struct{}, len(warm)+len(openingIDs))
	for _, accountID := range warm {
		occupied[accountID] = struct{}{}
	}
	for _, accountID := range openingIDs {
		occupied[accountID] = struct{}{}
	}
	// 补充池 Worker 的账户已占着槽位，不算可接替的备用号（见 excludeExtraOwned）
	workers.excludeExtraOwned(occupied)
	limit = min(limit, service.pool.SpareAccounts(partition, occupied, hot, rotationMinRemaining, limit))
	if limit <= 0 {
		return 0, nil
	}
	victims := service.pool.LongCoolingSet(warm, hot, rotationMinRemaining, true)
	dropUnschedulable(service.pool, victims)
	rotated := 0
	var drains []*drainState
	now := time.Now()
	for _, accountID := range warm {
		if rotated >= limit || ctx.Err() != nil {
			break
		}
		if _, victim := victims[accountID]; !victim {
			continue
		}
		if _, opening := workers.openingSet.Load(accountID); opening {
			continue
		}
		workers.mu.RLock()
		account := workers.accounts[accountID]
		workers.mu.RUnlock()
		if account == nil || now.Sub(time.Unix(0, account.readyAt.Load())) < rotationWarmupGrace {
			continue
		}
		// 与 ensureWorker 的替换共用淘汰标记：已被选中的不再重复淘汰，淘汰期间替换也不会选中它
		if !workers.tryReserveVictim(accountID) {
			continue
		}
		drain := workers.drainOf(accountID)
		evicted, err := workers.evictIdleWorkerFor(ctx, accountID, workerStopCoolingRotation)
		workers.releaseVictim(accountID)
		if err != nil {
			service.requests.log(accountID, "WARN", fmt.Sprintf("WAA Worker 冷却轮换失败 | 错误=%v", err))
			continue
		}
		if evicted {
			rotated++
			drains = append(drains, drain)
		}
	}
	return rotated, drains
}

// retryPendingCleanup 重试清理失败的账户：关闭失败的浏览器或释放失败的运行时租约会让账户停在“待清理”状态，
// 之后每次 ensureWorker 都失败，替换与回收也跳过它，原先要等停止再启动服务才会恢复。
// 按账户退避重试（30 秒起翻倍，最长 10 分钟）；账户正在启动或持有锁时跳过，下一轮再试
func (manager *accountWorkerManager) retryPendingCleanup() {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	now := time.Now()
	for _, account := range accounts {
		if !account.startupMu.TryLock() {
			continue
		}
		if !account.mu.TryLock() {
			account.startupMu.Unlock()
			continue
		}
		// 主 Worker 只在持有 account.mu 时关闭，这里看到 WorkerClosing 只能是之前的 Close 失败（浏览器关不掉），需要重关；
		// 否则只清理残留的替换 Worker 与租约，健康的主 Worker 可能正被请求使用，不能一并关闭
		stuckMain := account.worker != nil && account.worker.State().Phase == aistudio.WorkerClosing
		leftovers := account.cleanupWorker != nil || account.cleanupLease != nil || account.worker == nil && account.runtimeLease != nil
		if (stuckMain || leftovers) && !now.Before(account.cleanupRetryAt) {
			retry := manager.closeCleanupLeftovers
			if stuckMain {
				retry = manager.closeAccountWorker
			}
			if err := retry(account); err != nil {
				account.cleanupBackoff = min(max(account.cleanupBackoff*2, cleanupRetryFirst), cleanupRetryMax)
				account.cleanupRetryAt = now.Add(account.cleanupBackoff)
				manager.requests.log(account.label, "WARN", fmt.Sprintf(
					"WAA Worker 清理重试失败 | %s 后再试 | 错误=%s", account.cleanupBackoff, strings.TrimSpace(err.Error()),
				))
			} else {
				account.cleanupBackoff, account.cleanupRetryAt = 0, time.Time{}
				manager.requests.log(account.label, "INFO", "WAA Worker 清理重试成功，账户恢复可用")
			}
		}
		account.mu.Unlock()
		account.startupMu.Unlock()
	}
}

// sweepFailedWorkers 关闭已失败的常驻 Worker（浏览器退出、控制连接断开等），释放常驻名额，随后由 keepWarm 补齐。
// 原先失败的 Worker 只看 warm 标志仍计入常驻数，也没有巡检，可用容量会悄悄缩水，只能等请求到来时现场重建。
// 这里只登记后台关闭、不等待（见 scheduleWorkerReset，结束时由后台写日志）：原先逐个账号最多等 3 秒，每个仍有请求在用的失败账号
// 都把 keepWarm 这一轮（随后的清理重试与预热补齐）推迟 3 秒，等不到时又放开账号约 2 秒、让新请求落到坏掉的 Worker 上；
// 现在后台关闭期间账号一直不接新请求，同一版本已在关闭（请求失败时登记的）时沿用那一次
func (manager *accountWorkerManager) sweepFailedWorkers(ctx context.Context) {
	for _, accountID := range manager.WarmAccountIDs() {
		if ctx.Err() != nil {
			return
		}
		if !manager.WorkerFailed(accountID) {
			continue
		}
		_, _ = manager.scheduleWorkerReset(accountID, manager.WorkerGeneration(accountID), nil, workerResetSweep)
	}
}

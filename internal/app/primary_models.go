package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 主用模型快速失败（PRIMARY_MODELS / PRIMARY_QUEUE_WAIT 与 ULTRA_PRIMARY_MODELS / ULTRA_PRIMARY_QUEUE_WAIT）。
//
// 号池的同时生成数约为 峰值 Worker 数 × 单账户并发（MAX_ACTIVE_WORKERS × PER_ACCOUNT_CONCURRENCY，Ultra 分区另算），每个账号每分钟的
// 生成次数另受 ACCOUNT_RPM_LIMIT 约束（满了按忙碌换号，见 aistudio/rate_limit.go）。并发超过它时
// 请求在 acquireLease 里排队等空闲的账号或 Worker，原先一直等到首事件前期限（REQUEST_TIMEOUT，默认 5 分钟）：客户端看到的是几分钟的
// 首字延迟与随后的 504，排队的请求越积越多。列表中的模型的生成请求改为最多排队到排队上限，超过后按 CapacityBusyError
// 结束（对外 429 + Retry-After），由客户端稍后重试，不换号、不冷却、不记降级记忆、不退避。
//
// 主用模型按号池分两份列表，各有自己的排队上限（见 primaryPolicyFor）：普通列表（PRIMARY_MODELS）只作用于普通号池，Ultra 列表
// （ULTRA_PRIMARY_MODELS，默认 gemini-4-argon）只作用于 Ultra 号池（/ultra 请求）；ULTRA_EXCLUSIVE=false 时普通路径不限号池，
// 先按普通列表查，没有再按 Ultra 列表查（只有 Ultra 账号能服务的模型多半只在 Ultra 列表里）。分开的原因：同一个模型在两个号池里的
// 处境不同，普通号池的模型不该在 /ultra 上按普通规则排队，Ultra 号池稀缺的 Worker 也不该被普通号池的列表拿去判断死槽位。
//
// 普通列表的模型候选全部冷却时仍按原规则排队（一分钟内恢复的冷却原地等，等待不计入预算）或返回 429，额度 429 按普通号池的换号上限换号
// （与非主用模型相同，见 quota_switch.go）。
// Ultra 列表的模型另外在没有额度时立即返回 429（quotaFailFast），不在号池里挨个换号：原先额度 429 不计入连续失败上限，
// 换号上限是号池的可调度账号数（Ultra 约 20），一个请求会把 Ultra 号池挨个试一遍，换到备用账号还要现场冷启动（10–30s 以上），
// 最后对外还是不带 Retry-After 的上游 429。现在：
//   - 选号时候选全部冷却立即返回 AllCoolingError（Retry-After 为最早恢复），不原地等一分钟；
//   - 额度失败分两类计数，各有换号上限（见 primaryQuotaClassOf）：每日类（每日限额，以及剩余不少于 rotationMinRemaining 的长冷却）
//     最多再换 primaryQuotaSwitchLimit 次账号；限流类（分钟限额、没有额度信息的限流）按账号计、一个账号用满不代表其他账号也满，
//     最多再换 primaryRateLimitSwitchLimit 次。租约账号在发出前被同账号别的 429 连带拦下（ErrAccountCoolingDown，请求没有发到上游）
//     只在拦下它的冷却剩余不少于 rotationMinRemaining 时记一次每日类，短冷却不计数；
//   - 每次额度失败后紧接着的那次选号只用已启动的 Worker（withoutColdStartAfterQuota）：不现场冷启动备用账号，只有备用账号时为其中一个发起
//     后台扩容后立即返回；额度失败单独计数，不计入连续失败上限，也不退避；
//   - 结束时按 PrimaryQuotaError 返回（对外 429 + Retry-After，规则见 primaryQuotaRetryAt）；
//   - 流式请求从开始就扣住响应头，直到首个事件或 50 秒（与其他带排队上限的请求相同，见 pool_wait.go），现场冷启动后才遇到的额度不足通常
//     同样以 HTTP 429 返回；响应头已写出、还没有内容的请求与工具续调以额度不足结束的，等一会儿用同一个模型再来一轮。
// 第一次尝试照常可以现场冷启动一个备用账号（还不知道它有没有额度）；额度以外的失败与普通主用模型相同，换到的 Worker 因额度以外的
// 原因失败后，下一次选号同样按普通规则（可能现场冷启动）。
//
// 预算按请求计：generateWithRetry 在第一次选号前创建一份，换号重试共用，不再每次选号各一份（原先 403 或额度 429 换号后
// 又是一份完整预算，加上失败尝试与退避，10s 的上限实际 24s 以上才返回 429）。截止时间按墙钟计 = 创建时间 + 排队上限：
// 选号的分类与复查、等待冷启动名额、失败的上游尝试（403、额度 429）、换号退避都计入；请求自己现场冷启动的浏览器启动本身
// 按实测时长延后截止时间（请求在等自己的 Worker，不是在排队；合计不超过 INIT_TIMEOUT），候选全部冷却的等待同样不计入。
// 截止时间已过后容量原因的等待立即返回 CapacityBusyError：失败后的下一次尝试只接受立即可用的账号，否则按 429 结束。
// 预算不用 context 超时，不会取消进行中的启动；不等待的选号（acquireWarmLeaseNow）本来就不排队。
// 这只是对症状的处理：根本上要让容量跟上并发（更多 Worker；单账号并发受每分钟次数上限约束（ACCOUNT_RPM_LIMIT），不宜调高），
// 或让冷却的账号及时让出 Worker。
//
// 不在请求号池对应列表里的模型（其他模型）另有一份同样规则的排队预算（OTHER_QUEUE_WAIT，见 other_queue.go）：原先没有预算，
// 有没冷却的号、只是 Worker 都在忙时一直排到 REQUEST_TIMEOUT，额度用完的模型被持续请求时等待的请求越积越多。其他模型的预算
// 只限选号里因容量原因的排队，不按墙钟计：取得租约之后的尝试（失败的上游往返、上传、准备 proof）、失败处理与换号退避不计入
// （见 leaseWaitBudget.outside），出口限速与驻留账号额度用完这两种出口排队仍按自己的上限（egressQueueWaitMax），同样不计入；
// 出口令牌优先、排队进度与额度换号规则都按非主用模型处理（见 leaseWaitBudget.primaryModel）。

const (
	// primaryRetryFallback 为排队上限为 0（不排队）时 Retry-After 的建议间隔，也是 Ultra 主用模型额度不足而号池里可能还有额度时的建议间隔
	primaryRetryFallback = 5 * time.Second
	// primaryRetryMin 与 primaryRetryMax 为 Retry-After 建议间隔的范围
	primaryRetryMin = time.Second
	primaryRetryMax = 30 * time.Second
	// primaryStreamStartGrace 为流式请求写出响应头前，在排队上限之外再多等首个事件的余量：截止时间到后还要复查一次候选、
	// 经过账户池锁才返回错误，留出余量让 429 以 HTTP 状态返回而不是 200 之后的流内错误
	primaryStreamStartGrace = 5 * time.Second
	// primaryQuotaSwitchLimit 为 Ultra 主用模型遇到每日类额度失败（每日限额，以及剩余不少于 rotationMinRemaining 的长冷却）后
	// 最多再换的账号数：遇到每日类额度失败的账号超过 2 个就结束（同账号另一通道的探测不另计，见 primaryQuotaTracker）。
	// 每日限额多半是号池里一批账号一起用完，挨个换下去只是把请求拖到超时；换两次还不行就让客户端稍后重试
	primaryQuotaSwitchLimit = 2
	// primaryRateLimitSwitchLimit 为限流类额度失败（分钟限额、没有额度信息的 30 秒限流）后最多再换的账号数，与每日类分开计：
	// 分钟窗口按账号计（每账号每分钟 12 次，所有模型、两个通道共用），一个账号用满不代表其他账号也满。
	// 取 5，与 Ultra 分区默认峰值 ULTRA_MAX_ACTIVE_WORKERS=5 对齐
	primaryRateLimitSwitchLimit = 5
	// waitReasonCooling 为候选全部冷却时的等待原因：这类等待不受排队上限限制，等待的时间延后截止时间，沿用原有的冷却排队规则
	waitReasonCooling = "账号冷却中"
	// waitReasonNoSlot 为有没冷却的候选、只是所在分区没有空闲 Worker 槽位时的等待原因：按容量原因计入排队上限
	waitReasonNoSlot = "没有空闲的 Worker 槽位"
	// waitReasonEgress 为候选所在出口的令牌桶已满（出口限流判定成立期间，见 egress_guard.go）时的等待原因：主用模型按容量原因计入排队上限，
	// 非主用模型整个请求累计不超过 egressQueueWaitMax；超限的 CapacityBusyError 以“出口限速：”开头（见 aistudio.CapacityBusyError）
	waitReasonEgress = "出口限速"
	// waitReasonResidentExhausted 为出口限流剔除了备用账户、驻留里又没有能服务该模型的热 Worker，补覆盖配额已满或正在启动时的等待原因：
	// 按容量原因计入主用模型排队上限，非主用模型与出口限速合计受 egressQueueWaitMax 约束
	waitReasonResidentExhausted = "驻留账号该模型额度已用完"
	// waitReasonExpanding 为这次选号发起的后台扩容还没结束时的等待原因（N4）：等它的时间与请求自己的现场冷启动一样延后截止时间
	// （与现场冷启动共用 INIT_TIMEOUT 的抵扣上限），不再排队 10 秒就 429、而后台扩容 15–25 秒后才就绪
	waitReasonExpanding = "Worker 正在扩容"
	// waitReasonFirstWarm 为请求号池里还没有已就绪的 Worker、首轮预热还没出结果时的等待原因（见 first_warm.go）：
	// 等的是后台预热的第一个 Worker，不另起冷启动；主用模型与等后台扩容一样按现场冷启动抵扣（合计不超过 INIT_TIMEOUT）
	waitReasonFirstWarm = "等待首个 Worker 预热"
	// waitReasonExtraBusy 为主号池没有能立即用的账号、补充池（EXTRA_POOL）里能借的 Worker 都在忙时的等待原因；waitReasonExtraExpanding 为
	// 这次选号发起的补充池扩容还没结束时的等待原因（见 extra_select.go）。两者都按容量原因计入主用模型的排队预算，与主号池的等待共用一份
	waitReasonExtraBusy      = "补充池 Worker 全部忙碌"
	waitReasonExtraExpanding = "补充池 Worker 正在扩容"
	// waitReasonQuotaProbe 为该号池该模型在额度学习期、冷启动试探的名额被占着（或暂停到期后的试探进行中）时，需要冷启动的请求等试探结果的
	// 原因（见 quota_probe.go）：按容量原因计入排队上限（主用模型与其他模型相同）；超限的 CapacityBusyError 是唯一交给 MODEL_FALLBACKS 的
	// 号池繁忙（见 model_fallback.go 的 modelQuotaEnd）
	waitReasonQuotaProbe = "等待额度试探结果"
	// waitReasonYield 为新问题让路时的等待原因：同条件里有占着位等待的工具续调（或响应头已写出的请求）、又有空闲的热 Worker 时，新问题先让它取走，
	// 份额轮到自己或同一个账号一直空着满 poolWaitYieldMax 还没人取时才取（见 runtime.go 的 acquireLease 与 poolWait.yields）；按容量原因计入排队上限
	waitReasonYield = "工具续调优先"
)

// 额度不足时 PrimaryQuotaError 的原因（Ultra 主用模型与普通号池共用，见 quota_switch.go）
const (
	// primaryQuotaReasonLimit 为遇到每日类额度失败的账号数超过换号上限（primaryQuotaSwitchLimit）
	primaryQuotaReasonLimit = "额度失败已达换号上限"
	// primaryQuotaReasonRateLimit 为限流类额度失败（分钟限额、限流）的次数超过换号上限（primaryRateLimitSwitchLimit）
	primaryQuotaReasonRateLimit = "限流失败已达换号上限"
	// primaryQuotaReasonCooling 为额度 429 后换号时其余候选全部冷却
	primaryQuotaReasonCooling = "其余候选全部冷却"
	// primaryQuotaReasonNoWarm 为额度 429 后号池里没有已启动的 Worker（只剩要现场冷启动的备用账号），也是那次选号的 noImmediateLeaseError 原因
	primaryQuotaReasonNoWarm = "额度 429 后没有已启动的 Worker"
	// primaryQuotaReasonNoOther 为额度 429 后号池里没有其他可换的账号（都已尝试过、剩下的暂时不可调度，或换号次数已用完）
	primaryQuotaReasonNoOther = "没有其他可换的账号"
	// primaryQuotaReasonEgress 为账户所在出口判定为限流时限流类额度失败已达换号上限（见 egress_guard.go）
	primaryQuotaReasonEgress = aistudio.QuotaReasonEgress
	// primaryQuotaReasonCeiling 为已尝试的不同账号数达到每请求硬上限（generateSwitchCeiling），最后一次是额度失败
	primaryQuotaReasonCeiling = "换号次数已达上限"
)

// primaryModelList 为一份生效的主用模型列表（按降级判定的规则整理：去空白、去 models/ 前缀、小写）与它的排队上限
type primaryModelList struct {
	models    map[string]struct{}
	queueWait time.Duration
}

// newPrimaryModelList 整理一份主用模型列表；排队上限为负时按 0
func newPrimaryModelList(models []string, queueWait time.Duration) primaryModelList {
	list := primaryModelList{models: make(map[string]struct{}, len(models)), queueWait: max(queueWait, 0)}
	for _, model := range models {
		if name := normalizeGuardModel(model); name != "" {
			list.models[name] = struct{}{}
		}
	}
	return list
}

// contains 判断已整理的模型名是否在列表里
func (list primaryModelList) contains(name string) bool {
	_, listed := list.models[name]
	return listed
}

// sorted 返回排序后的模型名，交给 Worker 管理器判断死槽位
func (list primaryModelList) sorted() []string {
	return slices.Sorted(maps.Keys(list.models))
}

// primaryModelSettings 为生效的两份主用模型列表：normal 只作用于普通号池（PRIMARY_MODELS），ultra 只作用于 Ultra 号池
// （ULTRA_PRIMARY_MODELS）；整份替换（原子指针），读取方看到的两份列表总是同一次设置的
type primaryModelSettings struct {
	normal primaryModelList
	ultra  primaryModelList
}

// primaryPolicy 为一个请求（号池、模型）适用的主用模型规则：queueWait 为排队上限，quotaFailFast 为没有额度时立即返回 429
// （Ultra 列表的模型，见本文件开头）
type primaryPolicy struct {
	queueWait     time.Duration
	quotaFailFast bool
}

// setPrimaryModelSettings 应用两份主用模型列表与排队上限（启动时与服务配置页保存后，立即生效）；主用模型同步给 Worker 管理器，
// 按分区判断死槽位、挑替补与放置其他模型的请求（见 worker_drain.go）
func (service *trackedService) setPrimaryModelSettings(normal []string, normalWait time.Duration, ultra []string, ultraWait time.Duration) {
	service.storePrimaryModels(&primaryModelSettings{
		normal: newPrimaryModelList(normal, normalWait), ultra: newPrimaryModelList(ultra, ultraWait),
	})
}

// setPrimaryModels 只替换普通号池的主用模型列表与排队上限，Ultra 列表保持不变（测试与只改普通列表的调用方使用）
func (service *trackedService) setPrimaryModels(models []string, queueWait time.Duration) {
	normal := newPrimaryModelList(models, queueWait)
	for {
		current := service.primaryModels.Load()
		next := &primaryModelSettings{normal: normal}
		if current != nil {
			next.ultra = current.ultra
		}
		if service.primaryModels.CompareAndSwap(current, next) {
			service.syncWorkerPrimaryModels(next)
			return
		}
	}
}

// storePrimaryModels 整份替换主用模型设置并同步给 Worker 管理器
func (service *trackedService) storePrimaryModels(settings *primaryModelSettings) {
	service.primaryModels.Store(settings)
	service.syncWorkerPrimaryModels(settings)
}

func (service *trackedService) syncWorkerPrimaryModels(settings *primaryModelSettings) {
	if service.workers != nil {
		service.workers.setPrimaryModels(settings.normal.sorted(), settings.ultra.sorted())
	}
}

// primaryPolicyFor 返回请求（号池、模型；别名已解析为规范 ID）适用的主用模型规则以及模型是否在对应号池的列表里：
// Ultra 号池与 Pro 号池（/pro 沿用 ULTRA_PRIMARY_MODELS 与 ULTRA_PRIMARY_QUEUE_WAIT）只查 Ultra 列表（额度快速失败），
// 普通号池只查普通列表；不限号池（ULTRA_EXCLUSIVE=false 的普通路径）与普通号池与 Ultra 号池（同时 PRO_POOL=true 时的普通路径）
// 先查普通列表，命中按普通规则，没有再查 Ultra 列表，命中按 Ultra 规则
func (service *trackedService) primaryPolicyFor(pool aistudio.PoolScope, model string) (primaryPolicy, bool) {
	settings := service.primaryModels.Load()
	if settings == nil {
		return primaryPolicy{}, false
	}
	name := normalizeGuardModel(model)
	normal := primaryPolicy{queueWait: settings.normal.queueWait}
	ultra := primaryPolicy{queueWait: settings.ultra.queueWait, quotaFailFast: true}
	switch pool {
	case aistudio.PoolScopeUltra, aistudio.PoolScopePro:
		return ultra, settings.ultra.contains(name)
	case aistudio.PoolScopeNormal:
		return normal, settings.normal.contains(name)
	default:
		if settings.normal.contains(name) {
			return normal, true
		}
		return ultra, settings.ultra.contains(name)
	}
}

// StreamStartWait 返回流式请求写出响应头前等待首个事件的下限：主用模型为所在号池列表的排队上限加余量。带排队上限的请求从开始就扣住响应头、
// 只受 API 层 50 秒的总上限约束（见 pool_wait.go 的 pin），这个下限只在没有扣住时起作用：排队上限为 0 的请求，以及新问题按 MODEL_FALLBACKS 改用的
// 目标模型（从改用时刻起按它重新等；受保护的请求改用时不撤销扣住，见 poolWait.forTarget）。目标模型的运行里，预算按请求计，失败的尝试与退避都计入截止时间，排队超限与 Ultra 主用模型额度不足的
// 429 在这之前以 HTTP 状态返回，不是 200 之后的流内错误；请求自己现场冷启动延后截止时间时，Ultra 主用模型另外通过 aistudio.StreamStartHold
// 推迟写出响应头（见 holdStreamStart）；普通号池的主用模型在现场冷启动或候选冷却而延后截止时间时仍可能是流内错误。号池取请求 context 里的号池（/ultra 与
// 普通路径的标记，见 api.poolScopeMiddleware）；模型名是 API 层解析好的规范 ID，这里不再解析别名（那要在热路径上拿账户池锁）
//
// 其他模型（不在请求号池对应的列表里）按 其他模型排队上限（OTHER_QUEUE_WAIT）与出口限流判定成立期间的出口排队上限
// （egressQueueWaitMax，见 egress_guard.go）中较长者加余量（默认都是 30s，即 35s），让两种排队超限的 429 以 HTTP 状态返回，
// 而不是 200 之后的流内错误。其他模型的截止时间还会因出口排队与不在排队的时长（取得租约后的尝试、失败处理与换号退避）延后：
// 出口排队结束时写出响应头前的等待同步延长同样的时长；不在排队的那段进行中不按等待到期写出响应头、结束时按它的时长延长
// （见 leaseWaitBudget.holdStreamStart），尝试跨过原来写出响应头的时刻、失败后再排队超限也以 HTTP 状态返回；与主用模型一样，
// 请求自己现场冷启动或候选冷却延后了截止时间时仍可能是流内错误。两者都没有时（OTHER_QUEUE_WAIT=0 且没有出口判定）返回 0，
// 由 API 层按默认心跳间隔处理。API 层另把扣住响应头的总时长限制在 50 秒（streamStartHoldMax）：OTHER_QUEUE_WAIT 超过 45 秒，
// 或出口排队、尝试（含失败处理）与容量排队合计超过约 45 秒时，排队超限的 429 同样会变成流内错误
func (service *trackedService) StreamStartWait(ctx context.Context, model string) time.Duration {
	policy, listed := service.primaryPolicyFor(aistudio.PoolScopeFromContext(ctx), model)
	if !listed {
		wait := service.otherQueueWaitValue()
		if service.egress.anyLimited() {
			wait = max(wait, service.egressQueueWaitFor())
		}
		if wait <= 0 {
			return 0
		}
		return wait + primaryStreamStartGrace
	}
	return policy.queueWait + primaryStreamStartGrace
}

// primaryBudget 为主用模型的请求创建排队预算（整个请求共用一份，换号重试不重新计时）；不在号池对应的列表里时返回 nil
func (service *trackedService) primaryBudget(modelID string, pool aistudio.PoolScope) *leaseWaitBudget {
	policy, listed := service.primaryPolicyFor(pool, modelID)
	if !listed {
		return nil
	}
	budget := &leaseWaitBudget{
		limit: policy.queueWait, startedAt: time.Now(), modelID: modelID, pool: pool, quotaFailFast: policy.quotaFailFast,
	}
	if service.workers != nil {
		budget.expansionCredit = time.Duration(service.workers.initTimeout.Load())
	}
	return budget
}

// primaryQueueExceededMessage 为主用模型排队超限时写进请求进度的一句话，末尾追加超限时的候选快照（busy.Detail，见 waitQueued）
func primaryQueueExceededMessage(busy *aistudio.CapacityBusyError) string {
	return queueExceededMessage(busy, true)
}

// queueExceededMessage 为排队超限时写进请求进度的一句话，末尾追加超限时的候选快照（busy.Detail，见 waitQueued）。
// primary 为请求的模型在号池对应的主用列表里（首段“主用模型”，原有文案不变）；其他模型首段为“其他模型”：上限为其他模型排队上限
// （OTHER_QUEUE_WAIT），原因为出口限速或驻留账号该模型额度已用完时为出口排队的上限（egressQueueWaitMax）
func queueExceededMessage(busy *aistudio.CapacityBusyError, primary bool) string {
	subject := "主用模型"
	if !primary {
		subject = "其他模型"
	}
	if busy.Limit <= 0 {
		return fmt.Sprintf("%s不排队，立即返回 429 | 原因=%s | 总耗时=%s | 尝试=%d%s",
			subject, busy.Reason, busy.Elapsed.Round(time.Millisecond), busy.Attempt, busy.Detail)
	}
	return fmt.Sprintf("%s排队超过 %s，立即返回 429 | 原因=%s | 已排队=%s | 总耗时=%s | 尝试=%d%s",
		subject, busy.Limit, busy.Reason, busy.Waited.Round(time.Millisecond), busy.Elapsed.Round(time.Millisecond), busy.Attempt, busy.Detail)
}

// queueExceededMessageWith 与 queueExceededMessage 的写法相同，结尾（“立即返回 429”）由调用方给出：只给等额度试探结果超限时用
// （之后还会交给 MODEL_FALLBACKS 时写 modelFallbackEnding，见 quotaProbeQueueMessage）与带着续写状态的排队超限（写 resumeSwitchEnding）。
// queueExceededMessage 保持原来的写法、不经这里：其他排队超限不多一个格式化参数。两处的格式要一起改（TestQuotaProbeRunErrors 逐字比较两者）
func queueExceededMessageWith(busy *aistudio.CapacityBusyError, primary bool, ending string) string {
	subject := "主用模型"
	if !primary {
		subject = "其他模型"
	}
	if busy.Limit <= 0 {
		return fmt.Sprintf("%s不排队，%s | 原因=%s | 总耗时=%s | 尝试=%d%s",
			subject, ending, busy.Reason, busy.Elapsed.Round(time.Millisecond), busy.Attempt, busy.Detail)
	}
	return fmt.Sprintf("%s排队超过 %s，%s | 原因=%s | 已排队=%s | 总耗时=%s | 尝试=%d%s",
		subject, busy.Limit, ending, busy.Reason, busy.Waited.Round(time.Millisecond), busy.Elapsed.Round(time.Millisecond), busy.Attempt, busy.Detail)
}

// leaseWaitBudget 为一个主用模型请求的排队预算：截止时间 = 创建时间 + 排队上限 + 现场冷启动抵扣 + 冷却等待，按墙钟计。
// 截止时间已过后对账号忙碌、没有空闲槽位、Worker 启动或扩容中这些容量原因返回 CapacityBusyError；冷却原因不受限，
// 等待的时间也不计入。其他模型的排队预算（OTHER_QUEUE_WAIT，other 为真，见 other_queue.go）规则相同，另外两点：出口排队的时间
// 从截止时间里扣除（egress），只计选号里的排队、不按墙钟计（不在排队的时长同样扣除，见 outside）。只在请求 goroutine 内使用
// （generateWithRetry 与它同步调用的选号、现场冷启动），不需要加锁
type leaseWaitBudget struct {
	limit     time.Duration
	startedAt time.Time
	// coldStart 为请求自己现场冷启动的浏览器启动时长（合计不超过 INIT_TIMEOUT），cooling 为候选全部冷却时排队的时间：都延后截止时间
	coldStart time.Duration
	cooling   time.Duration
	// other 为其他模型（不在请求号池对应的主用列表里）的排队预算（OTHER_QUEUE_WAIT，见 otherBudget）；零值为主用模型的预算。
	// 创建后不再改变：出口排队、出口令牌优先与排队进度按它区分（见 primaryModel）
	other bool
	// egress 为其他模型按出口排队（出口限速、驻留账号该模型额度已用完）的时间：出口排队另有上限（egressQueueWaitMax），
	// 不计入其他模型的排队上限，同样延后截止时间（见 creditEgress）；主用模型的出口排队照常计入预算，总为 0
	egress time.Duration
	// outside 为其他模型的请求不在选号里排队的时长：取得租约之后的尝试本身（复制文件、上传附件、准备 WAA proof、等上游直到失败）、
	// 随后的失败处理（等同账号关闭失败的 Worker、换号退避、限流换号前的等待），以及回到原账号等 Worker 关闭。这些都不是因容量原因
	// 排队，同样延后截止时间（见 leaveQueue、rejoinQueue）；awaySince 为进行中的这一段的开始时刻，零值表示正在选号。
	// 主用模型的预算按墙钟计（失败的尝试与退避都计入），两者总为零
	outside   time.Duration
	awaySince time.Time
	// creditHold 为其他模型的流式请求写出响应头前的等待延长记录（见 holdStreamStart）：出口排队与不在排队的时长延后截止时间时，
	// 写出响应头前的等待同步延长同样的时长，不在排队的那段进行中不按等待到期写出响应头（见 leaveQueue）
	creditHold *aistudio.StreamStartHold
	// attempts 为已开始的尝试次数（每次选号加一），写进排队超限的错误
	attempts int
	modelID  string
	pool     aistudio.PoolScope
	// quotaFailFast 为没有额度时立即返回 429（Ultra 主用模型，见本文件开头）；创建后不再改变
	quotaFailFast bool
	// expansionCredit 为等待本次选号发起的后台扩容可以抵扣的上限（INIT_TIMEOUT，与 coldStart 共用），0 为不抵扣（N4，见 waitReasonExpanding）；
	// expansion 为 coldStart 中等后台扩容的部分（错误文案与现场冷启动分开写）
	expansionCredit time.Duration
	expansion       time.Duration
	// streamHold 为流式请求写出响应头前的等待延长记录（只有 quotaFailFast 的流式请求有，见 holdStreamStart），
	// 请求自己现场冷启动时推迟写出响应头；streamHeld 为进行中的现场冷启动是否推迟了写出响应头（beginColdStart 设置，creditColdStart 清除）
	streamHold *aistudio.StreamStartHold
	streamHeld bool
	// pw 为首个事件之前的等待状态（见 pool_wait.go）：工具续调的截止时间改为分界线，持有占位的请求延到最晚一轮，截止时间已过时先问它要不要占位；
	// 不套用的请求（见 poolWait.attach）为 nil
	pw *poolWait
}

// poolWait 返回挂在预算上的首个事件之前的等待状态；没有预算或不套用时为 nil
func (budget *leaseWaitBudget) poolWait() *poolWait {
	if budget == nil {
		return nil
	}
	return budget.pw
}

// dropPoolWait 从此不套用首个事件之前的等待规则（优先、分界线、占位与再来一轮）：这次运行带上了续写状态，之后的选号按原来的排队上限
func (budget *leaseWaitBudget) dropPoolWait() {
	if budget != nil {
		budget.pw = nil
	}
}

type leaseWaitBudgetKey struct{}

// withLeaseWaitBudget 把排队预算放进选号上下文：acquireLease 的签名不变，不等待的选号与其他调用方不受影响；budget 为 nil 时原样返回
func withLeaseWaitBudget(ctx context.Context, budget *leaseWaitBudget) context.Context {
	if budget == nil {
		return ctx
	}
	return context.WithValue(ctx, leaseWaitBudgetKey{}, budget)
}

// leaseWaitBudgetFromContext 返回选号上下文里的排队预算；没有时为 nil，wait 退化为不限时的等待
func leaseWaitBudgetFromContext(ctx context.Context) *leaseWaitBudget {
	budget, _ := ctx.Value(leaseWaitBudgetKey{}).(*leaseWaitBudget)
	return budget
}

// deadline 返回排队截止时间：其他模型的请求不在选号里时（awaySince 不为零）截止时间随时间延后，剩余的排队预算保持不变；
// 工具续调为分界线，持有占位的请求延到最晚一轮（见 poolWait.bound）
func (budget *leaseWaitBudget) deadline() time.Time {
	return budget.pw.bound(budget.startedAt.Add(budget.limit + budget.credited()))
}

// credited 返回不计入排队上限的时长合计：现场冷启动抵扣、冷却等待，以及其他模型的出口排队与不在排队的时长
func (budget *leaseWaitBudget) credited() time.Duration {
	return budget.coldStart + budget.cooling + budget.egress + budget.outside + budget.away()
}

// away 返回进行中的这一段不在排队的时长（正在选号时为 0）
func (budget *leaseWaitBudget) away() time.Duration {
	if budget.awaySince.IsZero() {
		return 0
	}
	return time.Since(budget.awaySince)
}

// failFastOnQuota 判断请求是否在没有额度时立即返回 429（Ultra 主用模型）；没有预算时为 false
func (budget *leaseWaitBudget) failFastOnQuota() bool {
	return budget != nil && budget.quotaFailFast
}

// primaryModel 判断预算是否属于主用模型（请求号池对应的 PRIMARY_MODELS 或 ULTRA_PRIMARY_MODELS）：出口令牌优先、出口排队计入预算、
// 容量原因的排队不写排队进度只对主用模型成立。没有预算或其他模型的预算（OTHER_QUEUE_WAIT）为 false
func (budget *leaseWaitBudget) primaryModel() bool {
	return budget != nil && !budget.other
}

// creditEgress 把其他模型按出口排队的时间从排队预算中扣除（延后截止时间）：出口排队整个请求另有上限（egressQueueWaitMax），
// 两个上限各管各的；流式请求写出响应头前的等待同步延长同样的时长（见 holdStreamStart）。主用模型的出口排队照常计入预算，
// 没有预算时同样不做任何事
func (budget *leaseWaitBudget) creditEgress(elapsed time.Duration) {
	if budget == nil || !budget.other || elapsed <= 0 {
		return
	}
	budget.egress += elapsed
	budget.creditHold.Extend(elapsed)
}

// leaveQueue 标记其他模型的请求离开排队：取得租约、开始一次尝试（generateWithRetry），或回到原账号等 Worker 关闭。
// 之后的时间不计入排队上限（截止时间随时间延后，剩余的排队预算保持不变），直到下一次选号开始（beginAttempt）或 rejoinQueue；
// 流式请求这期间不按等待到期写出响应头（aistudio.StreamStartHold.BeginAway，只受 API 层 50 秒的总上限约束，见 holdStreamStart）。
// 已离开时不重复记。返回这次调用是否开始了一段（调用方据此决定要不要自己调用 rejoinQueue）。
// 主用模型的预算按墙钟计、没有预算时都不做任何事，返回 false
func (budget *leaseWaitBudget) leaveQueue() bool {
	if budget == nil || !budget.other || !budget.awaySince.IsZero() {
		return false
	}
	budget.awaySince = time.Now()
	budget.creditHold.BeginAway()
	return true
}

// rejoinQueue 结束 leaveQueue 开始的一段：时长记进 outside（延后截止时间），流式请求写出响应头前的等待同步延长同样的时长、
// 恢复按等待到期写出（aistudio.StreamStartHold.EndAway，距写出响应头的剩余时间与离开时相同，见 holdStreamStart）。
// 改用其他模型（MODEL_FALLBACKS）时源模型的预算同样以此结束最后一次尝试开始的那段（见 generateForModel）。不在这样一段里时不做任何事
func (budget *leaseWaitBudget) rejoinQueue() {
	if budget == nil || budget.awaySince.IsZero() {
		return
	}
	away := time.Since(budget.awaySince)
	budget.awaySince = time.Time{}
	budget.outside += away
	budget.creditHold.EndAway(away)
}

// remaining 返回距排队截止时间还有多久（已过时不大于 0）
func (budget *leaseWaitBudget) remaining() time.Duration {
	return time.Until(budget.deadline())
}

// expired 判断排队截止时间是否已过；没有预算时为 false
func (budget *leaseWaitBudget) expired() bool {
	return budget != nil && budget.remaining() <= 0
}

// beginAttempt 记一次尝试（generateWithRetry 每次选号前调用）：其他模型的请求随之回到排队（结束上一次尝试开始的一段，见 rejoinQueue）；
// 没有预算时不做任何事
func (budget *leaseWaitBudget) beginAttempt() {
	if budget != nil {
		budget.rejoinQueue()
		budget.attempts++
	}
}

// holdStreamStart 让 Ultra 主用模型的流式请求在自己现场冷启动时推迟写出响应头（hold 来自请求 context，非流式请求为 nil）。源模型的运行从开始就
// 扣住响应头（见 pool_wait.go 的 pin），这里记下的延长只对 MODEL_FALLBACKS 改用的目标模型起决定作用：
// API 层写出响应头前只等 StreamStartWait（排队上限加余量），第一次尝试现场冷启动备用账号要 10–30 秒以上，启动结束后才回的额度 429
// 原先成了 200 之后的流内错误，客户端与中转拿不到 429 和 Retry-After。启动进行中写出响应头前的等待先延后这次启动还能抵扣的时长，
// 启动结束后改为按抵扣的时长延后，与排队截止时间同步：截止时间之前的 429 都以 HTTP 状态返回。推迟的总时长不超过抵扣的上限
// （INIT_TIMEOUT）：抵扣用完后（例如第一次启动挂到 INIT_TIMEOUT 失败、随后又现场冷启动另一个备用账号）不再推迟，抵扣不了的启动时间
// 不会让 429 以 HTTP 状态返回，多等只会让客户端更久收不到任何字节。API 层另把推迟限制在开始等首个事件后 50 秒内（见
// api.streamStartHoldMax），免得前面的反向代理按读超时断开。普通号池的主用模型不推迟（行为不变），那里冷启动后的排队超限仍可能是流内错误。
//
// 其他模型（OTHER_QUEUE_WAIT 开启时）同样不为现场冷启动推迟，另记下 creditHold：出口排队延后截止时间时，写出响应头前的等待同步延长
// 同样的时长（creditEgress）；不在排队的那段（取得租约后的尝试本身、失败处理与换号退避，回到原账号等 Worker 关闭，见 leaveQueue）
// 进行中不按等待到期写出响应头，结束时按它的时长延长（aistudio.StreamStartHold.BeginAway、EndAway）。API 层只等 StreamStartWait
// （上限加 5 秒），否则一次 8 秒后失败的尝试之后再排满上限，429 就晚于写出响应头的时刻、成了流内错误；原先只在下一次选号时才延长，
// 尝试本身跨过写出响应头的时刻（先排二十多秒、再有一次十几秒后才失败的尝试）时响应头已按时提交，之后的排队超限照样在流内返回。
// 代价是首个事件来得慢的请求要到首个事件或总上限才写出响应头（原先最晚 StreamStartWait）；扣住同样受 API 层 50 秒的限制
func (budget *leaseWaitBudget) holdStreamStart(hold *aistudio.StreamStartHold) {
	switch {
	case budget.failFastOnQuota():
		budget.streamHold = hold
	case budget != nil && budget.other:
		budget.creditHold = hold
	}
}

// beginColdStart 标记请求自己的现场冷启动（浏览器启动本身）开始，之后必须调用 creditColdStart；limit 为抵扣的上限（INIT_TIMEOUT）。
// 写出响应头前的等待最多再推迟这次启动还能抵扣的时长，抵扣已用完时不推迟。没有预算时不做任何事
func (budget *leaseWaitBudget) beginColdStart(limit time.Duration) {
	if budget == nil || budget.streamHold == nil {
		return
	}
	if credit := limit - budget.coldStart; credit > 0 {
		budget.streamHold.BeginColdStart(credit)
		budget.streamHeld = true
	}
}

// creditColdStart 把请求自己现场冷启动的浏览器启动时长从排队预算中抵扣（延后截止时间），合计不超过 limit（INIT_TIMEOUT）。
// 等待冷启动名额照常计入；同时结束 beginColdStart 的标记，写出响应头前的等待延后同样的时长。没有预算时不做任何事
func (budget *leaseWaitBudget) creditColdStart(elapsed time.Duration, limit time.Duration) {
	if budget == nil {
		return
	}
	credited := budget.coldStart
	if elapsed > 0 {
		budget.coldStart = max(budget.coldStart, min(budget.coldStart+elapsed, limit))
	}
	if budget.streamHeld {
		budget.streamHeld = false
		budget.streamHold.EndColdStart(budget.coldStart - credited)
	}
}

// wait 在截止时间前等待调度信号、兜底复查或请求取消：没有预算时与 waitScheduling 相同；等待原因是冷却时同样不限时，
// 等待的时间延后截止时间；截止时间已过时立即返回 CapacityBusyError；兜底复查计时器到期时刚好过了截止时间同样返回；
// 被调度信号唤醒时返回 nil，让调用方再复查一次候选。返回 CapacityBusyError 之前先问能不能占位（poolWait.stay：工具续调，或响应头已写出、
// 还没有内容的请求），能时按新的截止时间继续等
func (budget *leaseWaitBudget) wait(ctx context.Context, changed <-chan struct{}, delay time.Duration, reason string) error {
	if budget == nil {
		return waitScheduling(ctx, changed, delay)
	}
	if reason == waitReasonCooling {
		startedAt := time.Now()
		err := waitScheduling(ctx, changed, delay)
		budget.cooling += time.Since(startedAt)
		return err
	}
	// 等这次选号发起的后台扩容（N4）：在还能抵扣的时长内不受截止时间限制，等待的时间计入抵扣（与现场冷启动合计不超过 INIT_TIMEOUT）；
	// 抵扣用完后按普通容量原因处理。与现场冷启动一样经 beginColdStart/creditColdStart 同步推迟流式请求写出响应头：
	// 原先只延后了排队截止时间，API 层到“排队上限 + 余量”就先回 200，之后的 429 只能写进流里。
	// 等首轮预热的第一个 Worker（waitReasonFirstWarm）同样是在等一次后台冷启动，按同样的规则抵扣
	if credit := budget.expansionCredit - budget.coldStart; (reason == waitReasonExpanding || reason == waitReasonFirstWarm) && credit > 0 {
		budget.beginColdStart(budget.expansionCredit)
		startedAt := time.Now()
		err := waitScheduling(ctx, changed, min(delay, credit))
		before := budget.coldStart
		budget.creditColdStart(time.Since(startedAt), budget.expansionCredit)
		budget.expansion += budget.coldStart - before
		return err
	}
	remaining := budget.remaining()
	if remaining <= 0 {
		if !budget.pw.stay(reason) {
			return budget.exhausted(reason)
		}
		remaining = budget.remaining()
	}
	timer := time.NewTimer(min(delay, remaining))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	case <-timer.C:
		if budget.expired() && !budget.pw.stay(reason) {
			return budget.exhausted(reason)
		}
		return nil
	}
}

// exhausted 构造排队超限错误：已排队为总耗时减去现场冷启动、冷却等待与（其他模型的）出口排队和不在排队的时长；上限为实际用的那个
// （工具续调为到分界线为止、持有占位的为到最晚一轮为止的排队时长，否则为配置的排队上限）；建议重试间隔仍按配置的排队上限（为 0 时 5s），
// 限定在 1s 到 30s
func (budget *leaseWaitBudget) exhausted(reason string) error {
	retry := budget.limit
	if retry <= 0 {
		retry = primaryRetryFallback
	}
	retry = min(max(retry, primaryRetryMin), primaryRetryMax)
	now := time.Now()
	elapsed, credited, limit := now.Sub(budget.startedAt), budget.credited(), budget.limit
	if budget.pw.rebound() {
		limit = max(budget.deadline().Sub(budget.startedAt)-credited, 0).Round(time.Second)
	}
	return &aistudio.CapacityBusyError{
		ModelID: budget.modelID, Pool: budget.pool, Reason: reason,
		Waited: max(elapsed-credited, 0), Limit: limit,
		Elapsed: elapsed, ColdStart: budget.coldStart - budget.expansion, Expansion: budget.expansion,
		Attempt: budget.attempts, Until: now.Add(retry),
	}
}

// primaryModelsSummary 为热更新日志里的一句话概况：普通列表与 Ultra 列表各一段（Ultra 列表同时作用于 /ultra 与 /pro，写作 Ultra/Pro 主用模型）
func primaryModelsSummary(models []string, queueWait time.Duration, ultraModels []string, ultraQueueWait time.Duration) string {
	return primaryListSummary(models, queueWait) + " | Ultra/Pro 主用模型=" + primaryListSummary(ultraModels, ultraQueueWait)
}

func primaryListSummary(models []string, queueWait time.Duration) string {
	if len(models) == 0 {
		return "关闭"
	}
	return strings.Join(models, ",") + "（排队上限 " + queueWait.String() + "）"
}

// coldStartBlockedKey 的值为真时，标记在请求取到占位（见 pool_wait.go）之后解除
type coldStartBlockedKey struct{}

// withoutColdStart 标记选号只用已启动的 Worker（见 acquireLease）：不现场冷启动、不回收或替换空闲 Worker、不排队等后台扩容；热 Worker 都忙时
// 照常排队（受排队预算限制），只剩备用账号时为其中一个发起后台扩容后立即返回 *noImmediateLeaseError。整次选号有效：Build 试探、从不冷启动的
// Drive 选号与 long- 的续写运行用它
func withoutColdStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, coldStartBlockedKey{}, false)
}

// withoutColdStartAfterQuota 与 withoutColdStart 相同，标记 Ultra 主用模型每次额度失败后紧接着的那次选号；请求取到占位之后可能再等好几分钟，从那时起
// 照常用备用账号。只加在那一次选号的 context 上（generateForModel 的 selectCtx），不进整个请求共用的选号 context。
// 没有复用不等待的选号（acquireWarmLeaseNow）：它在分区有空槽时会现场冷启动，热 Worker 都忙时也不等，额度以外的容量原因
// （热 Worker 忙）会被当成没有额度提前返回
func withoutColdStartAfterQuota(ctx context.Context) context.Context {
	return context.WithValue(ctx, coldStartBlockedKey{}, true)
}

// coldStartBlocked 判断选号是否只用已启动的 Worker；untilPlace 为只到请求取到占位为止（见 withoutColdStartAfterQuota）
func coldStartBlocked(ctx context.Context) (blocked bool, untilPlace bool) {
	untilPlace, blocked = ctx.Value(coldStartBlockedKey{}).(bool)
	return blocked, untilPlace
}

// primaryQuotaClass 为额度失败的类别，各有自己的换号上限（见 quotaSwitchPolicy）
type primaryQuotaClass uint8

const (
	// primaryQuotaDaily 为每日类：换号上限 quotaSwitchPolicy.dailyLimit（Ultra 主用模型为 primaryQuotaSwitchLimit）
	primaryQuotaDaily primaryQuotaClass = iota + 1
	// primaryQuotaRate 为限流类（分钟限额、限流）：换号上限 quotaSwitchPolicy.rateLimitFor（Ultra 主用模型为 primaryRateLimitSwitchLimit）
	primaryQuotaRate
)

// primaryQuotaClassOf 返回一次额度 429 的类别：每日限额，或剩余不少于 rotationMinRemaining 的冷却（RetryInfo 很长的分钟限额、限流）
// 按每日类，其余按限流类
func primaryQuotaClassOf(cooldown aistudio.QuotaCooldown, now time.Time) primaryQuotaClass {
	if cooldown.Kind == aistudio.DailyQuotaKind || cooldown.Until.Sub(now) >= rotationMinRemaining {
		return primaryQuotaDaily
	}
	return primaryQuotaRate
}

// primaryQuotaTracker 记录一个生成请求遇到的额度失败（规则见 policy：Ultra 主用模型或普通号池）：daily 为遇到每日类的账号数、
// rate 为限流类的次数（上游额度 429；Ultra 主用模型另计租约账号在发出前被长冷却拦下，见 coolingDownLong）；until 为全部额度失败中
// 最早的冷却恢复时间，rateUntil 为限流类中最早的（不知道时为零值）；last 为最近一次的类别，lastErr 为最后一次额度错误。
// 每日类按账号计（dailyAccounts 为已记过每日类的账号）：每日限额的通道共用额度还在观察中（或定期复核）时会在同账号另一通道再试一次，
// 那次探测不是换号，再遇到每日类不重复计数。egress 与 egressKey 为最近一次限流类失败时账户所在出口的判定与出口键（限流类上限、
// 文案与 Retry-After 按它取）。与连续失败上限分开计数；只在请求 goroutine 内使用，不加锁
type primaryQuotaTracker struct {
	daily, rate      int
	until, rateUntil time.Time
	last             primaryQuotaClass
	lastErr          error
	dailyAccounts    map[string]struct{}
	policy           quotaSwitchPolicy
	egress           egressVerdict
	egressKey        string
	// fallback 为以额度用完结束后还会交给 MODEL_FALLBACKS（见 model_fallback.go modelFallbackPending）：结束日志不写“立即返回 429”
	fallback bool
	// resume 为这次运行带着续写状态（救援换号：full- 交出续写状态之后、long- 的续写运行，docs/anti-truncation.md 3.12.2）：以额度不足等结束时
	// 不对外返回这个错误，按失败方式结束（见 finishResumeState），结束日志不写“立即返回 429”，优先于 fallback
	resume bool
	// pw 为首个事件之前的等待状态（见 pool_wait.go）：响应头已写出的请求与工具续调以这些原因结束后可能再来一轮，结束日志不写“立即返回 429”
	pw *poolWait
}

// ending 返回这次运行以额度不足（及候选全部冷却、额度试探暂停、等额度试探结果超限）结束选号时日志结尾的口径
func (tracker *primaryQuotaTracker) ending() quotaEnding {
	return tracker.endingFor(true)
}

// endingFor 与 ending 相同，fallbackApplies 为假时（出口限流、出口限速排队超限不交给 MODEL_FALLBACKS）不看 fallback
func (tracker *primaryQuotaTracker) endingFor(fallbackApplies bool) quotaEnding {
	switch {
	case tracker.resume:
		return quotaEndResume
	case tracker.fallback && fallbackApplies:
		return quotaEndFallback
	case tracker.pw.waits(time.Now()):
		return quotaEndRerun
	}
	return quotaEndReturn
}

// endingCooled 与 ending 相同，用在以候选全部冷却结束时：每日额度重置就在眼前的，新问题也可能等到那时再来一轮（见 poolWait.resetNear）
func (tracker *primaryQuotaTracker) endingCooled() quotaEnding {
	if ending := tracker.ending(); ending != quotaEndReturn || !tracker.pw.resetNear(time.Now()) {
		return ending
	}
	return quotaEndRerun
}

// hits 返回两类额度失败的总次数
func (tracker *primaryQuotaTracker) hits() int {
	return tracker.daily + tracker.rate
}

// record 记一次额度失败；accountID 为这次尝试的账号，until 为这次写入的冷却恢复时间，零值表示不知道。
// 每日类同一账号只计一次（同账号换通道的探测不算换号），只更新最近一次的类别、错误与恢复时间
func (tracker *primaryQuotaTracker) record(class primaryQuotaClass, accountID string, err error, until time.Time) {
	tracker.last, tracker.lastErr = class, err
	tracker.until = earlierTime(tracker.until, until)
	if class == primaryQuotaRate {
		tracker.rate++
		tracker.rateUntil = earlierTime(tracker.rateUntil, until)
		return
	}
	if _, counted := tracker.dailyAccounts[accountID]; counted {
		return
	}
	if tracker.dailyAccounts == nil {
		tracker.dailyAccounts = make(map[string]struct{})
	}
	tracker.dailyAccounts[accountID] = struct{}{}
	tracker.daily++
}

// exhaustedReason 判断最近一次额度失败所在类别的次数是否已超过它的换号上限（按 policy，限流类按最近一次限流类失败时的出口判定），
// 返回结束原因：出口判定为限流时限流类达到上限为“上游出口限流”
func (tracker *primaryQuotaTracker) exhaustedReason() (string, bool) {
	switch {
	case tracker.last == primaryQuotaDaily && tracker.daily > tracker.policy.dailyLimit:
		return primaryQuotaReasonLimit, true
	case tracker.last == primaryQuotaRate && tracker.rate > tracker.policy.rateLimitFor(tracker.egress):
		if tracker.egress.Limited {
			return primaryQuotaReasonEgress, true
		}
		return primaryQuotaReasonRateLimit, true
	}
	return "", false
}

// failKind 返回额度不足的场景：Ultra 主用模型、出口限流换号已达上限，其余为普通号池的换号上限
func (tracker *primaryQuotaTracker) failKind(reason string) aistudio.QuotaFailKind {
	switch {
	case tracker.policy.ultra:
		return aistudio.QuotaFailUltraPrimary
	case reason == primaryQuotaReasonEgress:
		return aistudio.QuotaFailEgress
	default:
		return aistudio.QuotaFailSwitchLimit
	}
}

// failure 构造额度不足的 429：cooling 为“其余候选全部冷却”时选号返回的全部冷却错误，cause 为写进内部日志的最后一次错误
func (tracker *primaryQuotaTracker) failure(meta quotaFailureMeta, reason string, cooling *aistudio.AllCoolingError, cause error) *aistudio.PrimaryQuotaError {
	now := time.Now()
	if cause == nil {
		cause = tracker.lastErr
	}
	kind := tracker.failKind(reason)
	// 限流失败达到换号上限时只看限流类的恢复：每日类的长冷却不代表已启动的 Worker 何时能再用；出口限流按判定器给出的建议重试时间
	quotaUntil := tracker.until
	switch reason {
	case primaryQuotaReasonRateLimit:
		quotaUntil = tracker.rateUntil
	case primaryQuotaReasonEgress:
		quotaUntil = tracker.egress.RetryAt
	}
	failure := &aistudio.PrimaryQuotaError{
		ModelID: meta.modelID, Pool: meta.pool, Reason: reason, QuotaHits: tracker.daily, RateHits: tracker.rate,
		Elapsed: now.Sub(meta.startedAt), Until: primaryQuotaRetryAt(kind, reason, quotaUntil, cooling, now), Cause: cause,
		Kind: kind, Accounts: meta.accounts, EgressLimited: tracker.rate > 0 && tracker.egress.Limited,
	}
	if kind == aistudio.QuotaFailEgress {
		failure.Egress, failure.EgressLimit = tracker.egress.Label, tracker.egress.Limit
		if failure.Egress == "" {
			failure.Egress = aistudio.EgressLabel(tracker.egressKey)
		}
	}
	return failure
}

// primaryQuotaRetryAt 返回额度不足时的建议重试时间（Retry-After），不早于 1 秒后；kind 区分 Ultra 主用模型与普通号池：
//   - 其余候选全部冷却：号池里能服务它的账号都在冷却，取选号给出的最早恢复与本请求遇到的额度冷却中较早者，不设上限
//     （与 AllCoolingError 一致，每日限额就写真实的恢复时间）；
//   - 额度 429 后没有已启动的 Worker：5 秒后（限定在 1 到 30 秒），出口正常时这次选号已为备用账号发起后台扩容，届时多半已经启动；
//   - 限流失败已达换号上限：Ultra 主用模型的已启动 Worker 多半刚用满这一分钟，取本请求遇到的限流冷却中最早的恢复，不超过
//     cooldownQueueLimit（分钟窗口），不知道时 5 秒；普通号池为 5 秒，不取 30 秒的裸限流冷却：号池大，其他账号多半可用；
//   - 上游出口限流：quotaUntil 为判定器的建议重试时间（按出口限速与排队长度估计，已限定在 5 到 60 秒），没有时 5 秒；
//   - 每请求换号硬上限：5 秒；
//   - 每日类的换号上限、没有其他可换的账号：号池里可能还有没冷却的账号，判断要在账户池锁内分类全部候选、成本高，
//     取 5 秒后与本请求遇到的额度冷却中较早者
func primaryQuotaRetryAt(kind aistudio.QuotaFailKind, reason string, quotaUntil time.Time, cooling *aistudio.AllCoolingError, now time.Time) time.Time {
	floor := now.Add(primaryRetryMin)
	fallback := now.Add(min(max(primaryRetryFallback, primaryRetryMin), primaryRetryMax))
	var until time.Time
	switch reason {
	case primaryQuotaReasonNoWarm, primaryQuotaReasonCeiling:
		return fallback
	case primaryQuotaReasonEgress:
		until = quotaUntil
		if until.IsZero() {
			until = fallback
		}
	case primaryQuotaReasonCooling:
		if cooling != nil {
			until = cooling.Until
		}
		until = earlierTime(until, quotaUntil)
		if until.IsZero() {
			until = fallback
		}
	case primaryQuotaReasonRateLimit:
		if kind != aistudio.QuotaFailUltraPrimary {
			return fallback
		}
		// 已启动的 Worker 多半刚用满这一分钟：取本请求遇到的限流冷却中最早的恢复，不超过 cooldownQueueLimit；不知道时 5 秒
		until = quotaUntil
		if until.IsZero() {
			until = fallback
		}
		until = earlierTime(until, now.Add(cooldownQueueLimit))
	default:
		until = earlierTime(fallback, quotaUntil)
	}
	if until.Before(floor) {
		return floor
	}
	return until
}

// earlierTime 返回两个时间中较早的一个，零值表示不知道、不参与比较
func earlierTime(left time.Time, right time.Time) time.Time {
	switch {
	case left.IsZero():
		return right
	case right.IsZero() || left.Before(right):
		return left
	default:
		return right
	}
}

// primaryQuotaMessage 为额度不足立即返回时写进请求进度的一句话。Ultra 主用模型：额度失败为遇到每日类额度失败的账号数，
// 有限流类失败时另写限流失败；普通号池的换号上限与上游出口限流各有一句（首段固定，诊断脚本按首段匹配）。ending 为结尾的口径（见 quotaEnding）
func primaryQuotaMessage(quota *aistudio.PrimaryQuotaError, ending quotaEnding) string {
	// 额度用完后还会交给 MODEL_FALLBACKS（出口限流不改用，照写 429）：结果看之后的改用日志；带着续写状态时结果看“救援换号 | 未换成”一行
	endingText := ending.text("立即返回 429", quota.Reason != aistudio.QuotaReasonEgress)
	switch quota.Kind {
	case aistudio.QuotaFailSwitchLimit:
		return fmt.Sprintf("换号上限，%s | 原因=%s | 额度失败=%d | 限流失败=%d | 尝试账号=%d | 总耗时=%s | 建议重试=%s",
			endingText, quota.Reason, quota.QuotaHits, quota.RateHits, quota.Accounts, quota.Elapsed.Round(time.Millisecond), retryAfterText(quota.Until))
	case aistudio.QuotaFailEgress:
		return fmt.Sprintf("上游出口限流，换号已达上限，%s | 出口=%s | 限速=%s | 限流失败=%d | 尝试账号=%d | 总耗时=%s | 建议重试=%s",
			ending.text("立即返回 429", false), quota.Egress, egressLimitText(quota.EgressLimit), quota.RateHits, quota.Accounts,
			quota.Elapsed.Round(time.Millisecond), retryAfterText(quota.Until))
	case aistudio.QuotaFailProbePause:
		// 额度试探暂停中照常由 quotaProbePausedMessage 写（带恢复时刻与级别）；这里只是兜底，不带这两项
		return quotaProbePausedMessage(quota, quotaProbeDecision{}, ending)
	}
	hits := fmt.Sprintf("额度失败=%d", quota.QuotaHits)
	if quota.RateHits > 0 {
		hits += fmt.Sprintf(" | 限流失败=%d", quota.RateHits)
	}
	return fmt.Sprintf("Ultra 主用模型额度不足，%s | 原因=%s | %s | 总耗时=%s | 建议重试=%s",
		endingText, quota.Reason, hits, quota.Elapsed.Round(time.Millisecond), retryAfterText(quota.Until))
}

// modelFallbackEnding 为以额度用完结束、之后还会交给 MODEL_FALLBACKS 时选号日志的结尾（代替“立即返回 429”）：改用成功时请求不返回 429，
// 结果看紧接着的 `模型 … 额度用完（…），按 MODEL_FALLBACKS 改用 …` 或 `…改用其他模型也没有成功，按源模型的错误返回` 一行
const modelFallbackEnding = "结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型"

// resumeSwitchEnding 为带着续写状态（救援换号，docs/anti-truncation.md 3.12.2）以额度不足、候选全部冷却、额度试探暂停或排队超限结束选号时日志的
// 结尾（代替“立即返回 429/503”）：请求不按这个错误返回，结果看紧接着的 `救援换号 | 未换成：<原因>，交出已写内容`（失败方式 error 时为按配置返回错误）一行
const resumeSwitchEnding = "救援换号换不成，按失败方式结束"

// poolWaitEnding 为响应头已写出、还没有内容的请求与工具续调（见 pool_wait.go）以额度不足、候选全部冷却、额度试探或出口原因结束选号时日志的结尾
// （代替“立即返回 429”）：要不要再来一轮看紧接着的 `已回 200 还没有内容，…后再试` 或 `工具续调，…后再试` 一行，没有时按这个错误返回
const poolWaitEnding = "结束这次选号，可能稍后再试"

// quotaEnding 为以额度不足（及候选全部冷却、额度试探暂停、排队超限）结束选号时日志结尾的口径
type quotaEnding uint8

const (
	// quotaEndReturn 为对外直接返回（429；候选只被需要验证账号的冷却挡住时 503）
	quotaEndReturn quotaEnding = iota
	// quotaEndFallback 为之后还会交给 MODEL_FALLBACKS（modelFallbackEnding）
	quotaEndFallback
	// quotaEndResume 为带着续写状态，按失败方式结束（resumeSwitchEnding）
	quotaEndResume
	// quotaEndRerun 为响应头已写出、还没有内容，或是工具续调，可能用同一个模型再来一轮（poolWaitEnding）
	quotaEndRerun
)

// text 返回结尾：direct 为对外直接返回时的写法；fallbackApplies 为假时（出口限流、排队超限等不交给 MODEL_FALLBACKS 的结束）交给 MODEL_FALLBACKS
// 的口径也写 direct
func (ending quotaEnding) text(direct string, fallbackApplies bool) string {
	switch {
	case ending == quotaEndResume:
		return resumeSwitchEnding
	case ending == quotaEndFallback && fallbackApplies:
		return modelFallbackEnding
	case ending == quotaEndRerun:
		return poolWaitEnding
	}
	return direct
}

// primaryQuotaSwitchMessage 为额度失败后换号时写进请求进度的一句话：按最近一次额度失败的类别写，两类各按 计数/换号上限
// （每日类为账号数：同账号换通道的探测与紧接着的换号同为 N），第 N 次某类失败后是这一类的第 N 次换号，超过该类换号上限的那次失败
// 不再换号、按额度不足结束；kind 为冷却类型。
// sameAccount 为这次不换号、在同账号另一通道再试（每日限额的通道共用额度还在观察中，或冷却只写在本通道）。
// Ultra 主用模型的文案不变；普通号池见 normalQuotaSwitchMessage
func primaryQuotaSwitchMessage(tracker *primaryQuotaTracker, kind string, sameAccount bool, cause error) string {
	if !tracker.policy.ultra {
		return normalQuotaSwitchMessage(tracker, kind, sameAccount, cause)
	}
	retry := "换号重试（只用已启动的 Worker）"
	if sameAccount {
		retry = "同账号换通道重试 "
	}
	if tracker.last == primaryQuotaRate {
		return fmt.Sprintf("限流 429，%s| 限流失败=%d/%d | 类型=%s | 额度失败=%d/%d | 原因=%s",
			retry, tracker.rate, primaryRateLimitSwitchLimit, kind, tracker.daily, primaryQuotaSwitchLimit, progressReason(cause))
	}
	return fmt.Sprintf("额度 429，%s| 额度失败=%d/%d | 类型=%s | 原因=%s",
		retry, tracker.daily, primaryQuotaSwitchLimit, kind, progressReason(cause))
}

// normalQuotaSwitchMessage 为普通号池额度失败后换号时写进请求进度的一句话：每日类换号照常可以现场冷启动；限流类换号只用已启动的
// Worker，出口限流且限速生效时写明经出口限速排队（出口、限速），限速已判为无效时上限按放宽后的次数写
func normalQuotaSwitchMessage(tracker *primaryQuotaTracker, kind string, sameAccount bool, cause error) string {
	policy := tracker.policy
	if tracker.last == primaryQuotaRate {
		limit := policy.rateLimitFor(tracker.egress)
		switch {
		case sameAccount:
			return fmt.Sprintf("限流 429，同账号换通道重试 | 限流失败=%d/%d | 类型=%s | 额度失败=%d/%d | 原因=%s",
				tracker.rate, limit, kind, tracker.daily, policy.dailyLimit, progressReason(cause))
		case tracker.egress.Limited && tracker.egress.Throttled:
			label := tracker.egress.Label
			if label == "" {
				label = aistudio.EgressLabel(tracker.egressKey)
			}
			return fmt.Sprintf("限流 429，经出口限速换号重试 | 限流失败=%d/%d | 出口=%s | 限速=%s | 原因=%s",
				tracker.rate, limit, label, egressLimitText(tracker.egress.Limit), progressReason(cause))
		default:
			return fmt.Sprintf("限流 429，换号重试（只用已启动的 Worker）| 限流失败=%d/%d | 类型=%s | 额度失败=%d/%d | 原因=%s",
				tracker.rate, limit, kind, tracker.daily, policy.dailyLimit, progressReason(cause))
		}
	}
	retry := "换号重试"
	if sameAccount {
		retry = "同账号换通道重试"
	}
	return fmt.Sprintf("额度 429，%s | 额度失败=%d/%d | 类型=%s | 原因=%s",
		retry, tracker.daily, policy.dailyLimit, kind, progressReason(cause))
}

// primaryAllCoolingMessage 为 Ultra 主用模型还没遇到额度 429 时选号就遇到候选全部冷却、立即返回时写进请求进度的一句话：
// 最早恢复写还剩多久（与 Retry-After 一致）。候选全部只被需要验证账号的冷却挡住（Parked）时对外为 503、不带 Retry-After，
// 写“候选都在等人工验证账号……立即返回 503”，不写 30 天兜底上限的最早恢复（原先写“立即返回 429 | 最早恢复=720h0m0s”，实际返回 503）。
// ending 为结尾的口径（见 quotaEnding）
func primaryAllCoolingMessage(cooling *aistudio.AllCoolingError, ending quotaEnding) string {
	if cooling.Parked {
		if ending == quotaEndRerun {
			// 只能靠人工验证恢复，不再来一轮
			ending = quotaEndReturn
		}
		return "Ultra 主用模型候选都在等人工验证账号（需要验证账号的暂停，不会自行恢复），" + ending.text("立即返回 503", true)
	}
	return "Ultra 主用模型候选全部冷却，" + ending.text("立即返回 429", true) + " | 最早恢复=" + retryAfterText(cooling.Until)
}

// retryAfterText 返回建议重试时间距现在多久（按秒取整，至少 1 秒），与对外的 Retry-After 一致
func retryAfterText(until time.Time) string {
	return max(time.Until(until).Round(time.Second), time.Second).String()
}

// primaryQuotaSelectionReason 判断额度失败后的选号错误是否按额度不足结束（Ultra 主用模型与普通号池相同），返回原因与（全部冷却时的）冷却错误：
// 只用已启动 Worker 的选号没有立即可用的账号、其余候选全部冷却、没有其他符合条件的账号（已尝试的都被排除）。
// 号池一侧的暂时性原因（AccountsNotReadyError）在这里不算：调用方先照原样回到没等到关闭的原账号，回不去而上一次是额度失败时
// 再按没有其他可换的账号结束（见 generateWithRetry）；号池繁忙（已经是 429）、请求结束等其他错误照原样处理
func primaryQuotaSelectionReason(err error) (string, *aistudio.AllCoolingError, bool) {
	var noImmediate *noImmediateLeaseError
	var cooling *aistudio.AllCoolingError
	var notReady *aistudio.AccountsNotReadyError
	switch {
	case errors.As(err, &noImmediate):
		return primaryQuotaReasonNoWarm, nil, true
	case errors.As(err, &cooling) && cooling.Parked:
		// 本请求已在会自行恢复的账号上遇到额度失败（调用方只在 quota.hits() > 0 时调用），换号时其余候选全部只被需要验证账号的冷却挡住
		// （Parked 不看已尝试、被排除的账号）：与其余候选全部冷却一样按额度不足的 429 结束，Retry-After 只取本请求遇到的额度冷却
		// （不传 Parked 的冷却：它的 Until 是 30 天兜底上限）。同一时刻的新请求候选里有那个额度冷却的账号、同样得到 429 与它的恢复时间；
		// 原先原样上抛，这次请求得到 503、不带 Retry-After，与新请求不一致
		return primaryQuotaReasonCooling, nil, true
	case errors.As(err, &cooling):
		return primaryQuotaReasonCooling, cooling, true
	case errors.As(err, &notReady):
		return "", nil, false
	case errors.Is(err, aistudio.ErrNoEligibleAccount):
		return primaryQuotaReasonNoOther, nil, true
	default:
		return "", nil, false
	}
}

// noWarmWorker 判断选号错误是否为只用已启动 Worker 的选号没有热候选（见 withoutColdStart）
func noWarmWorker(err error) bool {
	var noImmediate *noImmediateLeaseError
	return errors.As(err, &noImmediate) && noImmediate.reason == primaryQuotaReasonNoWarm
}

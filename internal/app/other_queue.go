package app

import (
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 其他模型的排队上限（OTHER_QUEUE_WAIT，默认 30s，0 为关闭）。
//
// 主用模型（PRIMARY_MODELS、ULTRA_PRIMARY_MODELS，见 primary_models.go）的生成请求排队有上限，其余模型原先没有：号池里还有没冷却的号、
// 只是分区里的 Worker 都在忙时一直排到首事件前期限（REQUEST_TIMEOUT，线上调到 15 分钟），客户端看到的是十几分钟后的 504。
// 某个模型的额度用完而客户端持续请求时，等待的请求随到达速率线性堆积，每个都占着连接与内存。现在不在请求号池对应列表里的模型
// （下文称其他模型）同样带一份排队预算（截止时间、抵扣与超限的处理都由 leaseWaitBudget 实现）：
//   - 计入的容量原因：账号全部忙碌、没有空闲的 Worker 槽位、Worker 正在启动或扩容、Worker 容量已满（含等待冷启动名额）、
//     补充池 Worker 全部忙碌或正在扩容、等待首个 Worker 预热；累计超过上限按 CapacityBusyError 结束（对外 429，Retry-After 为上限，
//     限定在 1 到 30 秒，API 层另加抖动；响应头 X-AIStudio2API-Reason: local_queue；英文文案与号池繁忙相同），不换号、不冷却、
//     不退避，也不交给 MODEL_FALLBACKS（model_fallback.go 的 modelQuotaEnd 不认号池繁忙；额度失败后的换号同样如此）。唯一的例外是
//     等额度试探结果（waitReasonQuotaProbe，见 quota_probe.go）：同样计入上限、超限同样是 local_queue 的 429，但交给 MODEL_FALLBACKS；
//     上限为 0（关闭）时这一种等待不排队，立即返回 429；
//   - 不计入：候选全部冷却的等待（整个请求另有 1 分钟的累计上限，见 cooling_wait.go）；请求自己现场冷启动的浏览器启动时长、
//     等这次选号发起的后台扩容与首轮预热的第一个 Worker（合计不超过 INIT_TIMEOUT，与主用模型相同）；出口限速与驻留账号该模型额度
//     已用完这两种出口排队（另有整个请求 egressQueueWaitMax 的上限，逻辑不变，见 acquireLease）；不在选号里的时间（与主用模型不同，
//     主用模型按墙钟计）：取得租约之后的尝试本身（复制文件、上传附件、准备 WAA proof、等上游直到失败）、失败处理（等同账号关闭失败
//     的 Worker、换号退避、限流换号前的等待）与回到原账号等 Worker 关闭（见 leaveQueue）。原先按墙钟计时，一次 30 秒后才失败的
//     尝试就用完了预算，换号时只要要等就立即 429，实际一秒没排队，日志里的“已排队”还把上游时间算了进去；
//   - 其余与主用模型不同的地方都按“是否主用模型”区分（leaseWaitBudget.primaryModel）：出口令牌不优先、出口排队按单独的上限、
//     容量原因的排队照常写“排队等待”进度、超限一句写“其他模型排队超过 …”；额度换号规则与主用模型列表无关（quotaPolicyFor 只看
//     quotaFailFast），不变；
//   - 流式请求写出响应头前多等 max(OTHER_QUEUE_WAIT, 出口限流时的出口排队上限) + 5s（见 StreamStartWait）：出口排队结束时按它的时长
//     延长；不在选号里的那段（取得租约后的尝试、失败处理与换号退避）进行中不按等待到期写出响应头，结束时按它的时长延长（见
//     leaseWaitBudget.holdStreamStart），尝试跨过原来写出响应头的时刻、失败后再排队超限的 429 同样以 HTTP 状态返回。代价是首个事件
//     来得慢的请求要到首个事件或总上限才写出响应头（原先默认最晚 35 秒）。API 层把扣住响应头的总时长限制在 50 秒，所以上限不宜超过 45 秒，
//     出口排队、尝试（含失败处理）与容量排队合计超过约 45 秒时 429 同样会在流内返回；请求自己现场冷启动或候选冷却延后了截止时间时
//     也可能是流内错误（与普通号池的主用模型相同）。
// 0 表示关闭：不创建预算，与原先一样排到 REQUEST_TIMEOUT（例外是上面的等额度试探结果：立即返回 429；与 PRIMARY_QUEUE_WAIT 的 0 不同，
// 那里是不排队）。上限不能超过 REQUEST_TIMEOUT，保存后立即生效：新请求按新值，进行中的请求沿用开始时取的那一份。计数、视频、转写与 Live
// 等非生成请求不经这里，不受影响

// setOtherQueueWait 应用其他模型的排队上限（启动时与服务配置页保存后，立即生效）；负数按 0（关闭）
func (service *trackedService) setOtherQueueWait(wait time.Duration) {
	service.otherQueueWait.Store(int64(max(wait, 0)))
}

// otherQueueWaitValue 返回生效的其他模型排队上限，0 为关闭
func (service *trackedService) otherQueueWaitValue() time.Duration {
	if service == nil {
		return 0
	}
	return time.Duration(service.otherQueueWait.Load())
}

// otherBudget 为其他模型的生成请求创建排队预算（整个请求共用一份，换号重试不重新计时）：上限为此刻的 OTHER_QUEUE_WAIT，没有额度快速失败，
// 后台扩容与首轮预热的抵扣上限为 INIT_TIMEOUT（与主用模型相同）；关闭时返回 nil（原样排队到首事件前期限）
func (service *trackedService) otherBudget(modelID string, pool aistudio.PoolScope) *leaseWaitBudget {
	limit := service.otherQueueWaitValue()
	if limit <= 0 {
		return nil
	}
	budget := &leaseWaitBudget{limit: limit, startedAt: time.Now(), modelID: modelID, pool: pool, other: true}
	if service.workers != nil {
		budget.expansionCredit = time.Duration(service.workers.initTimeout.Load())
	}
	return budget
}

// requestBudget 返回生成请求的排队预算：模型在请求号池对应的主用列表里时按该列表的排队上限（primaryBudget），否则按其他模型的排队上限
// （otherBudget）；都没有时为 nil
func (service *trackedService) requestBudget(modelID string, pool aistudio.PoolScope) *leaseWaitBudget {
	if budget := service.primaryBudget(modelID, pool); budget != nil {
		return budget
	}
	return service.otherBudget(modelID, pool)
}

// otherQueueWaitSummary 为日志里的其他模型排队上限：0 写明关闭
func otherQueueWaitSummary(wait time.Duration) string {
	if wait <= 0 {
		return "0（关闭，排队到 REQUEST_TIMEOUT）"
	}
	return wait.String()
}

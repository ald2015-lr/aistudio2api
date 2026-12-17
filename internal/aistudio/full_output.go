package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

// full- 前缀的一次性交付（非流抗截断，docs/anti-truncation.md 3.7；前缀解析见 api 包 model_alias.go）：Generate 把交给下游的内容事件全部扣住
// （挂点甲：解码循环的 emitEvent，与工具约束的 guard.admit 并列，“都放行才放出”），直到这次 Generate 判定写完或救不回，再连同用量与结束事件
// 一次放出。续写、救援、结束标记与判定表与 long- 相同（续写计划在 Generate 里按请求算，见 newContinuationPlan）。
//
//   - 扣住开始时暂停首事件计时（FirstEventClock.PauseFirstEvent）：app 层仍在首事件前（换号循环、首事件判定不变），请求上下文退出首事件前的
//     固定期限，改按上游活动判空闲（generateContext.holdUpstream），续写各轮登记的这一轮结束函数在扣住期间同样生效。第一个可见正文放进缓冲时
//     另通知一次（FirstEventClock.MarkHeldContent，见 markContent）：之后扣住期间上游静默满 90 秒只结束这一轮、断点续写（第 5 步）。
//   - 放进扣住缓冲的那一刻就当作已交出（判定表的 D）：正文或客户端函数调用放进缓冲时局部 delivered 置真并 rounds.markDelivered()（思考不算），
//     之后的中断由续写接着写，不再“交出前重新生成”；calledFunction 只在客户端函数调用事件放进缓冲时置真（之后的上游拦截才会按 trailing.go
//     改成 stop，正文不能触发这条改写）。只扣住了思考或什么都没有时仍按交出前处理（重新生成、换号、HTTP 错误）。
//   - 放进缓冲时记下事件的上游到达时刻（Event.ReceivedAt）：降级判定按它计算出字速度，不按一次放出的时刻（docs/anti-truncation.md 3.20）。
//   - 缓冲在同账号重新生成时清空（与用量、输出、工具约束的核对一起），在停止序列出口与正常出口（发用量之前）先放出。
//   - 错误出口（fullHoldError）：*AntiTruncationFailedError（续写循环按失败方式返回错误）与工具约束违约 *ToolContractError（不算截断，与普通请求
//     相同）原样交出、扣住的内容丢掉；第 7 步的 *ResumableError（救援中的 429/401 换号接着写，见 resume.go）在这里原样交出、缓冲交给续写状态；
//     D=否 时交出原错误（现有规则）；D=是 的其他错误按失败方式：
//     partial 转成 max_tokens 结束、连同已写内容交出并带 ProviderReason，error 丢掉扣住的内容、交出 *AntiTruncationFailedError（两种都经
//     ContinuationFailed 交给生成服务按流内错误处理一次账号状态，error 的错误作为首个事件到达，生成服务不再按首事件错误处理、不换号）。
//     读不出的结束原因、策略提示帧嫌疑与 MALFORMED_RESPONSE 第二次出现在续写循环里已以结束事件收尾，不经过这里（上游拦截续写救不回时与其他原因
//     一样按失败方式）。
//   - 扣住期间本服务的期限到期只结束第一轮：建出续写计划时由 decodeRounds 登记这一轮的结束函数，建不出时由 Generate 登记（fullHeldRound），
//     结束后照上面的错误出口收尾，不结束整个请求、不丢扣住的内容（docs/anti-truncation.md 3.7.5 第 2 条）。
//   - 经 Playground 与 Build 发送时扣住（第 4 步起 Build 也挂续写计划，at4b 起 Build 上同样能包裹就包裹），Interaction 通道不扣住。
//     客户端要求流式时 api 层照常先扣住响应头（最多 50 秒），之后按各格式发心跳，写出函数不用改（3.7.2）；Interactions 入口的 full- 流式请求
//     已在协议层退回边写边发。

// fullHold 为一次 Generate 里 full- 请求扣住的内容事件，只在解码 goroutine 里读写；为 nil 时不扣住（各方法 nil 安全）
type fullHold struct {
	events []Event
	// paused 为本次发送已暂停首事件计时（扣住了第一个事件），heldAfter 为本次发送从开始到扣住第一个事件的耗时（重新生成时据此判断首事件超时
	// 够不够再来一次，见 firstEventElapsed）
	paused    bool
	heldAfter time.Duration
}

// newFullHold 为 full- 请求建立扣住缓冲（经 Playground 与 Build 发送都扣住；Interaction 通道不经过 Generate 的解码循环）；不是 full- 时返回 nil
func newFullHold(request GenerateRequest) *fullHold {
	if !request.FullOutput {
		return nil
	}
	return &fullHold{}
}

// admit 把一个放行的内容事件放进扣住缓冲，记下上游到达时刻；本次发送扣住第一个事件时暂停首事件计时（attemptStarted 为本次发送的开始时刻）
func (hold *fullHold) admit(ctx context.Context, event Event, attemptStarted time.Time) {
	now := time.Now()
	if !hold.paused {
		hold.paused = true
		hold.heldAfter = now.Sub(attemptStarted)
		if clock := firstEventClockFrom(ctx); clock != nil {
			clock.PauseFirstEvent()
		}
	}
	event.ReceivedAt = now
	hold.events = append(hold.events, event)
}

// preload 把救援换号前各次 Generate 扣住的内容事件（续写状态里的，第 7 步）按原顺序放进缓冲（保留原来的上游到达时刻），扣住即暂停首事件计时；
// 返回放进了可见正文（正文或客户端函数调用，见 fullHoldDelivers）
func (hold *fullHold) preload(ctx context.Context, events []Event) bool {
	if hold == nil || len(events) == 0 {
		return false
	}
	if !hold.paused {
		hold.paused = true
		if clock := firstEventClockFrom(ctx); clock != nil {
			clock.PauseFirstEvent()
		}
	}
	hold.events = append(hold.events, events...)
	return slices.ContainsFunc(events, fullHoldDelivers)
}

// take 交出扣住的事件（救援换号时交给续写状态，第 7 步），缓冲清空
func (hold *fullHold) take() []Event {
	if hold == nil {
		return nil
	}
	events := hold.events
	hold.events = nil
	return events
}

// holdsToolCall 判断缓冲里有客户端函数调用（救援换号接着写时据此恢复 calledFunction，见 Generate）
func (hold *fullHold) holdsToolCall() bool {
	if hold == nil {
		return false
	}
	return slices.ContainsFunc(hold.events, func(event Event) bool { return event.Kind == EventToolCall && event.ToolCall != nil })
}

// markContent 在本请求第一个可见正文放进扣住缓冲时调用（与局部 delivered 置真同一处：正文或客户端函数调用，包裹时为第一个有效 final 还原出的
// 正文或绕过的普通正文；思考不算）：经首事件计时通知生成服务（FirstEventClock.MarkHeldContent），之后扣住期间上游静默满阈值（90 秒）只结束
// 这一轮、断点续写（docs/anti-truncation.md 3.6.8、3.13，第 5 步）。建不出续写计划时不通知：不能断点续写，扣住期间仍只按 REQUEST_TIMEOUT
// 判断空闲（提早结束这一轮只会少拿内容）
func (hold *fullHold) markContent(ctx context.Context, plan *longOutputPlan) {
	if hold == nil || plan == nil {
		return
	}
	if clock := firstEventClockFrom(ctx); clock != nil {
		clock.MarkHeldContent()
	}
}

// release 按原顺序放出扣住的事件（停止序列出口、正常出口与按 max_tokens 交出已写内容时，在用量与结束事件之前）
func (hold *fullHold) release(send func(Event) error) error {
	if hold == nil {
		return nil
	}
	events := hold.events
	hold.events = nil
	for _, event := range events {
		if err := send(event); err != nil {
			return err
		}
	}
	return nil
}

// reset 在同账号重新生成时清空扣住的事件（属于被放弃的这次）：下一次发送扣住第一个事件时重新暂停首事件计时（重发时首事件计时已重新起算）
func (hold *fullHold) reset() {
	if hold == nil {
		return
	}
	hold.events, hold.paused, hold.heldAfter = nil, false, 0
}

// firstEventElapsed 返回判断首事件超时够不够再来一次时用的耗时：本次发送扣住过事件时为到扣住第一个事件的耗时，否则为 elapsed
func (hold *fullHold) firstEventElapsed(elapsed time.Duration) time.Duration {
	if hold == nil || !hold.paused {
		return elapsed
	}
	return min(elapsed, hold.heldAfter)
}

// fullHeldRound 为建不出续写计划的 full- 请求（3a：要求非文本输出、模型目录没有单轮上限等）在 Generate 里为第一轮登记的结束函数（建出计划时由
// decodeRounds 登记，见 continuation.go）：扣住期间本服务的期限到期时生成服务只结束这一轮（关闭当前的响应体，这次解码的错误换成
// *ContinuationInterruptedError），不结束整个请求、不丢扣住的内容，由 Generate 的错误出口收尾（已得到可见正文时按失败方式，没有时原样交回，
// 生成服务按原期限规则结束整个请求，docs/anti-truncation.md 3.7.5、3.13）。interrupt 在生成服务的计时器里调用，其余方法只在解码 goroutine 里调用；
// 为 nil 时各方法不做任何事
type fullHeldRound struct {
	mu sync.Mutex
	// body 为当前这次发送的响应体（重新生成后换成新的），cause 为这一轮被结束的原因（之后的发送立即关闭）
	body  io.Closer
	cause *ContinuationInterruptedError
	// ended 为已报告这一轮的最终结果（ContinuationResult，生成服务据此清除登记），只在解码 goroutine 里读写
	ended bool
}

// newFullHeldRound 在建不出续写计划的 full- 请求开始解码时登记第一轮的结束函数（报告 ContinuationFirstRound）；不扣住或建出了计划时返回 nil
func newFullHeldRound(ctx context.Context, hold *fullHold, plan *longOutputPlan) *fullHeldRound {
	if hold == nil || plan != nil {
		return nil
	}
	round := &fullHeldRound{}
	reportContinuation(ctx, ContinuationProgress{Stage: ContinuationFirstRound, Mode: "-", Round: 1, Interrupt: round.interrupt})
	return round
}

// interrupt 结束这一轮：记下原因（只记第一次）并关闭当前的响应体
func (round *fullHeldRound) interrupt(cause error) {
	round.mu.Lock()
	if round.cause == nil {
		round.cause = &ContinuationInterruptedError{Cause: cause}
	}
	body := round.body
	round.mu.Unlock()
	if body != nil {
		_ = body.Close()
	}
}

// attach 换上这次发送的响应体（只关一次的包装：结束这一轮、取消与 Generate 收尾可能先后关它）并返回它；这一轮已被结束时立即关闭
func (round *fullHeldRound) attach(body io.ReadCloser) io.ReadCloser {
	if round == nil {
		return body
	}
	wrapped := newOnceCloseBody(body)
	round.mu.Lock()
	round.body = wrapped
	interrupted := round.cause != nil
	round.mu.Unlock()
	if interrupted {
		_ = wrapped.Close()
	}
	return wrapped
}

// roundError 在这一轮被结束时把解码的错误换成结束的原因，其他情形原样返回
func (round *fullHeldRound) roundError(err error) error {
	if round == nil || err == nil {
		return err
	}
	round.mu.Lock()
	cause := round.cause
	round.mu.Unlock()
	if cause != nil {
		return cause
	}
	return err
}

// end 报告这一轮的最终结果（只报告一次）：生成服务清除登记，之后到期按原规则结束整个请求。放出扣住的内容之前调用；
// reported 为调用方已经报告过结果（fullHoldFailure），只记下不再报告
func (round *fullHeldRound) end(ctx context.Context, reported bool) {
	if round == nil || round.ended {
		return
	}
	round.ended = true
	if !reported {
		reportContinuation(ctx, ContinuationProgress{Stage: ContinuationResult})
	}
}

// fullHoldDelivers 判断事件放进扣住缓冲即算已交出（判定表的 D）：正文与客户端函数调用；思考、签名、来源等不算
func fullHoldDelivers(event Event) bool {
	switch event.Kind {
	case EventText:
		return event.Text != ""
	case EventToolCall:
		return event.ToolCall != nil
	}
	return false
}

// fullHoldExit 为 full- 扣住时错误出口的处理
type fullHoldExit int

const (
	// fullExitError 为交出错误（扣住的内容丢掉）：原错误，或按失败方式换成的 *AntiTruncationFailedError
	fullExitError fullHoldExit = iota
	// fullExitPartial 为按 max_tokens 结束、连同已写内容交出（失败方式 partial）
	fullExitPartial
	// fullExitResume 为救援换号（第 7 步）：扣住的内容交给续写状态，原错误（*ResumableError）交给生成服务的换号循环接着写，不受失败方式影响
	fullExitResume
)

// errResumeOnBuild 为带续写状态的尝试落到了 Build（本期 Build 不读续写状态，生成服务对这样的尝试限定 Playground，docs/anti-truncation.md 3.12.2）
var errResumeOnBuild = errors.New("带救援换号续写状态的尝试只能经 Playground 发送")

// fullHoldError 决定 full- 扣住时以错误结束的这次 Generate 怎样收尾（docs/anti-truncation.md 3.7.1 要注意第 1 条）：delivered 为已经得到过
// 可见正文（判定表的 D），failureError 为失败方式是 error。返回处理方式与要交出的错误（fullExitPartial 时为空）
func fullHoldError(err error, delivered bool, failureError bool) (fullHoldExit, error) {
	var failed *AntiTruncationFailedError
	var violation *ToolContractError
	var resumable *ResumableError
	switch {
	case errors.As(err, &failed):
		// 续写循环已按失败方式 error 结束（扣住的内容丢掉），原样交出
		return fullExitError, err
	case errors.As(err, &violation):
		// 工具约束违约（必须调用、指定函数、strict Schema 核对不过）是本服务自己的结束原因，不算截断（判定表“不算”，classifyRoundError 判为
		// passthrough）：不受失败方式影响，扣住的内容丢掉，与普通请求、long- 一样把违约交给生成服务（不换号，按原有映射返回错误），
		// 不改写成“输出中断”的 max_tokens，扣住的是函数调用时也不按 trailing.go 改成 stop
		return fullExitError, err
	case errors.As(err, &resumable):
		// 第 7 步：救援中的 429/401（与由 429 写入的额度类冷却）以 *ResumableError 原样交出，扣住缓冲交给续写状态，由换号循环接着写，不受失败方式影响
		return fullExitResume, err
	case !delivered:
		// 只扣住了思考或什么都没有：与现在完全相同（重新生成之后照旧换号、冷却或回 HTTP 错误），不转成 200 + length
		return fullExitError, err
	case failureError:
		return fullExitError, &AntiTruncationFailedError{Reason: ProviderReasonInterrupted, Cause: err}
	}
	return fullExitPartial, nil
}

// fullHoldFailure 报告 full- 扣住期间已得到可见正文后、续写循环以外以错误结束（建不出续写计划、本服务自己的结束原因等）：生成服务写一行原因并
// 照流内错误处理账号状态（两种失败方式都在这里处理一次：按失败方式 error 结束时错误作为首个事件交给换号循环，换号循环对它不再按首事件错误处理），
// 再报告抗截断的最终结果。plan 为这次的续写计划（没有时为 nil），result 为 partial 或 failed，shape 为读流中断时最后一个带内容的帧的形态摘要
func fullHoldFailure(ctx context.Context, plan *longOutputPlan, err error, result string, shape string) {
	class := classifyRoundError(err)
	mode := "-"
	if plan != nil {
		mode = plan.mode()
	}
	ending := "按 max_tokens 结束（已写内容完整返回）"
	if result == "failed" {
		ending = "按配置返回错误"
	}
	stop := "full- 一次性交付：输出中断，" + ending
	var interrupted *ContinuationInterruptedError
	if errors.As(err, &interrupted) {
		stop = fmt.Sprintf("full- 一次性交付：第 1 轮被本服务结束（%s），%s", interrupted.Error(), ending)
	}
	reportContinuation(ctx, ContinuationProgress{
		Stage: ContinuationFailed, Mode: mode, Round: 1, Stop: stop, Err: err, FrameShape: shape,
	})
	trigger := class.trigger
	if trigger == "" {
		trigger = "interrupted"
	}
	reportContinuation(ctx, ContinuationProgress{
		Stage: ContinuationResult, Mode: mode, Round: 1, Result: result, Recovery: result + ":" + trigger,
		Triggers: []string{class.label}, Finish: "max_tokens", Stop: class.label, Err: err,
	})
}

package aistudio

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// 非流式请求交出前扣住（过载功能开启时）：客户端要求非流式响应（GenerateRequest.Stream 为假）、app 层挂了过载策略（OVERLOAD_RETRY、
// OVERLOAD_PAUSE 不全为 0，见 overload.go）、经 Playground 发送（Build 不扣住）、不是 long-/full-、不是救援换号接着写、不会按官网分段
// （plainOfficialRequest，按发往上游的请求判断，与 sendPlayground 同一个请求）的请求：这次发送放行给 app 层的事件先放进缓冲（挂点在 deliverOne
// 里、工具约束与观察器之后），这次发送解码结束后（watch.resolve、settleAutoRetry 之后、任何重发判断之前）：
//
//   - 以模型过载（协议错误码 14，响应头或流尾形式）结束、缓冲里有事件、没有交出过函数调用、续写没有发第二轮、请求没有结束、不是完成帧之后的流尾错误
//     （*CompletedTrailerError）也不是命中停止序列：缓冲整段丢弃，delivered 改回假，rounds 与中断记录这一段改回未交出，停止序列匹配器清空，
//     照“客户端还没收到内容”的原有分支处理（允许时同账号原样重发、占重新生成次数、经 ObserveResend 计入判定；不允许、次数用完、不准入、剩余期限
//     不够时把错误作为首个事件交给 app 层，由换号规则处理、循环后包装成 ModelOverloadedError）
//   - 其他任何结果：缓冲按原顺序一次放出，之后这次发送的事件直接交出；随后的分支、用量与结束事件与不扣住时相同，只是更晚交给 app 层
//
// 放进缓冲的那一刻 delivered 照旧置真、rounds.markDelivered()（解码期间观察器、工具约束等读“已交出”的地方判断不变）。扣住第一个事件时暂停首事件
// 计时（FirstEventClock.PauseFirstEvent：app 层仍在首事件前，请求上下文改按上游活动判空闲，期限为总时长上限），并先交给 app 层一个
// EventReplyHeld（按顺序、在任何真正的事件之前）：app 层在这一刻按“收到首个上游事件”记过载判定与额度试探的成功（刹车解除、试探出结论、判定样本
// 的时刻与不扣住时相同），写扣住的说法；每个事件记下上游到达时刻（Event.ReceivedAt：降级判定按它算出字速度，访问日志的首事件耗时与排查记录的
// 事件时刻按它记）。丢弃时先告诉过载策略（ObserveDiscard：这次过载计入比例、不计入耗时估计）。三个出口（停止序列、错误、正常）在用量、结束或
// 错误事件之前再兜底放出一次（按构造这时缓冲为空）。为 nil 时不扣住（各方法 nil 安全），与原先逐字节相同
type replyHold struct {
	events []Event
	// released 为这次发送已放出或已丢弃（之后直接交出）；paused 为这次发送已暂停首事件计时，heldAfter 为从开始到扣住第一个事件的耗时
	released  bool
	paused    bool
	heldAfter time.Duration
}

// newReplyHold 为符合条件的请求建立缓冲；不符合时返回 nil
func newReplyHold(ctx context.Context, wire GenerateRequest, build bool, resumed bool, defaults GenerationDefaults) *replyHold {
	if wire.Stream || build || resumed || wire.LongOutput || wire.FullOutput ||
		OverloadPolicyFromContext(ctx) == nil || plainOfficialRequest(wire, defaults) {
		return nil
	}
	return &replyHold{}
}

// holding 判断这次发送的事件仍放进缓冲（还没放出或丢弃）
func (hold *replyHold) holding() bool {
	return hold != nil && !hold.released
}

// admit 把一个放行的事件放进缓冲：这次发送扣住第一个事件时暂停首事件计时、告诉过载策略（ObserveHeld），并交给 app 层一个 EventReplyHeld
// （交不出时返回那个错误：请求已结束，与直接交出失败时相同）
func (hold *replyHold) admit(ctx context.Context, event Event, attemptStarted time.Time, send func(Event) error) error {
	now := time.Now()
	event.ReceivedAt = now
	hold.events = append(hold.events, event)
	if hold.paused {
		return nil
	}
	hold.paused = true
	hold.heldAfter = now.Sub(attemptStarted)
	if clock := firstEventClockFrom(ctx); clock != nil {
		clock.PauseFirstEvent()
	}
	if policy := OverloadPolicyFromContext(ctx); policy != nil {
		policy.ObserveHeld()
	}
	return send(Event{Kind: EventReplyHeld, ReceivedAt: now})
}

// discardable 判断这次发送的结果可以整段丢弃、按还没交出处理（条件见类型说明）
func (hold *replyHold) discardable(ctx context.Context, err error, calledFunction bool, rounds *longOutputRounds) bool {
	if !hold.holding() || len(hold.events) == 0 || calledFunction || ctx.Err() != nil || rounds.started() {
		return false
	}
	var completed *CompletedTrailerError
	return ModelOverloadFailure(err) && !errors.As(err, &completed) && !errors.Is(err, errStopSequenceMatched)
}

// discard 丢弃缓冲里的事件（属于被放弃的这次发送）并返回它们（只用来写日志），先告诉过载策略这次过载发生在输出中途（ObserveDiscard）。
// 这次发送之后不再扣住（按构造不会再有事件经 deliverOne；万一有，照不扣住时直接交出，不悄悄丢掉），同账号重发前的 reset 重新扣住
func (hold *replyHold) discard(ctx context.Context) []Event {
	if policy := OverloadPolicyFromContext(ctx); policy != nil {
		policy.ObserveDiscard()
	}
	events := hold.events
	hold.events, hold.released = nil, true
	return events
}

// release 按原顺序放出缓冲，之后这次发送的事件直接交出；放出出错（客户端已断开）时返回那个错误。已放出或为 nil 时不做任何事
func (hold *replyHold) release(send func(Event) error) error {
	if hold == nil || hold.released {
		return nil
	}
	hold.released = true
	events := hold.events
	hold.events = nil
	for _, event := range events {
		if err := send(event); err != nil {
			return err
		}
	}
	return nil
}

// reset 在同账号重新发送之前清空（属于被放弃的这次，按构造这时缓冲已为空），下一次发送重新扣住、重新暂停首事件计时
func (hold *replyHold) reset() {
	if hold == nil {
		return
	}
	hold.events, hold.released, hold.paused, hold.heldAfter = nil, false, false, 0
}

// firstEventElapsed 返回判断首事件超时够不够再来一次时用的耗时：本次发送扣住过事件时为到扣住第一个事件的耗时（首事件计时那时已暂停）
func (hold *replyHold) firstEventElapsed(elapsed time.Duration) time.Duration {
	if hold == nil || !hold.paused {
		return elapsed
	}
	return min(elapsed, hold.heldAfter)
}

// replyDiscardInfo 为丢弃扣住的输出时写的一行 INFO（只记个数与字节数，不含内容）
func replyDiscardInfo(events []Event, err error, elapsed time.Duration) string {
	text, thought := 0, 0
	for _, event := range events {
		switch event.Kind {
		case EventText:
			text += len(event.Text)
		case EventReasoning:
			thought += len(event.Text)
		}
	}
	return fmt.Sprintf("非流式请求：上游在输出中途报模型过载（协议错误码 14，%s），扣住的输出还没交给客户端，整段丢弃，按客户端还没收到内容处理 | "+
		"事件=%d | 正文=%d 字节 | 思考=%d 字节 | 本次耗时=%s", ModelOverloadVariant(err), len(events), text, thought, elapsed.Round(time.Millisecond))
}

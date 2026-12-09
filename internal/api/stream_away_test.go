package api

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 不在主用列表里的模型（OTHER_QUEUE_WAIT，见 app 包 other_queue.go）取得租约后的尝试、失败处理与换号退避不计入排队上限：生成服务在这段
// 进行中调用 StreamStartHold.BeginAway，回到排队时 EndAway。这里测 API 层写出响应头前的等待怎样随它变化

// TestAwaitStreamStartHoldsWhileAway 这段进行中写出响应头前的等待过了也不开始推流：尝试跨过原来写出响应头的时刻、失败后回到排队再排队
// 超限时，号池繁忙仍按 HTTP 状态返回（原先只在回到排队时延长，响应头已在等待到期时提交，429 成了 200 之后的流内错误）；
// 没有等待延长记录时照旧在等待时间到时开始推流。这段的时长与生成服务一样按实测时长延长（见 app 包 leaseWaitBudget.rejoinQueue），
// 回到排队后的排队远短于原来的等待：机器繁忙、计时器晚到几十毫秒也不影响结果。
// 在 synctest 气泡里按假时钟走：600ms 的尝试、30ms 的排队与 200ms 的等待都从同一个假时刻算起，用时与等待延长收紧为假时钟下的
// 确切值（有延长记录时用时正好 630ms、延长正好 600ms，没有时用时正好 200ms）。原先按墙钟计，起协程（尝试从这时开始）到开始等待
// 之间停顿 350ms 以上时，等待开始时尝试已过去一大半，用时只剩约 280ms；awaySince 之后、BeginAway 之前停顿时，从 awaySince 算的
// 延长长于从开始等待算的用时；没有延长记录的一次在开始等待时停顿 1s，排队超限的错误先到、用时超过 600ms。这些都会让测试在 CI 上偶发失败
func TestAwaitStreamStartHoldsWhileAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait = 200 * time.Millisecond
		const attempt = 600 * time.Millisecond
		const queued = 30 * time.Millisecond
		run := func(ctx context.Context, hold *aistudio.StreamStartHold) (<-chan aistudio.Event, error, time.Duration) {
			events := make(chan aistudio.Event, 1)
			awaySince := time.Now()
			hold.BeginAway()
			go func() {
				time.Sleep(attempt)
				hold.EndAway(time.Since(awaySince))
				time.Sleep(queued)
				events <- aistudio.Event{Kind: aistudio.EventError, Err: &aistudio.CapacityBusyError{
					ModelID: "test-model", Reason: "账号全部忙碌", Waited: queued, Limit: queued, Until: time.Now().Add(time.Second),
				}}
				close(events)
			}()
			startedAt := time.Now()
			stream, err := awaitStreamStartWithin(ctx, events, wait, time.Minute)
			return stream, err, time.Since(startedAt)
		}
		hold := aistudio.NewStreamStartHold()
		stream, err, elapsed := run(aistudio.WithStreamStartHold(context.Background(), hold), hold)
		var busy *aistudio.CapacityBusyError
		if stream != nil || !errors.As(err, &busy) {
			t.Fatalf("stream=%v err=%v 用时 %s，期望尝试之后的排队超限在写出响应头前返回", stream, err, elapsed)
		}
		if elapsed != attempt+queued {
			t.Fatalf("用时 %s，期望等到尝试结束、再排队超限（%s）", elapsed, attempt+queued)
		}
		if extension, _ := hold.State(); extension != attempt {
			t.Fatalf("等待延长 %s，期望这段的实测时长 %s（短于总用时 %s）", extension, attempt, elapsed)
		}
		// 没有等待延长记录（非流式请求、主用模型的请求不调用它，效果相同）：等待时间到就开始推流，错误留在流里
		stream, err, elapsed = run(context.Background(), nil)
		if stream == nil || err != nil || elapsed != wait {
			t.Fatalf("stream=%v err=%v 用时 %s，没有等待延长记录时期望 %s 后开始推流", stream, err, elapsed, wait)
		}
		drainEvents(stream)
	})
}

// TestAwaitStreamStartAwayKeepsRemaining 这段结束后距写出响应头的剩余时间与这段开始时相同：开始时还剩约 170ms，这段 300ms 结束后
// 再过约 170ms 才开始推流，不是一结束就推流（错误事件稍晚一点交来时仍按 HTTP 状态返回），也不是一直扣住。
// 在 synctest 气泡里按假时钟走：30ms 时 BeginAway、330ms 时 EndAway、500ms 时开始推流都是确定的，用时收紧为正好 500ms
// （原先接受 490ms～1.5s）。原先按墙钟计，30ms 的 AfterFunc 回调要在 200ms 的等待到期前跑完 BeginAway，回调晚到 170ms 以上
// （例如停顿 350ms）时等待按原来的 200ms 到期、直接开始推流，CI 上会偶发失败
func TestAwaitStreamStartAwayKeepsRemaining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait = 200 * time.Millisecond
		const before = 30 * time.Millisecond
		const away = 300 * time.Millisecond
		hold := aistudio.NewStreamStartHold()
		events := make(chan aistudio.Event)
		defer close(events)
		ctx, cancel := context.WithTimeout(aistudio.WithStreamStartHold(context.Background(), hold), 5*time.Second)
		defer cancel()
		begin := time.AfterFunc(before, hold.BeginAway)
		defer begin.Stop()
		end := time.AfterFunc(before+away, func() { hold.EndAway(away) })
		defer end.Stop()
		startedAt := time.Now()
		stream, err := awaitStreamStartWithin(ctx, events, wait, time.Minute)
		elapsed := time.Since(startedAt)
		if stream == nil || err != nil {
			t.Fatalf("stream=%v err=%v 用时 %s，期望这段结束、剩余的等待过后开始推流", stream, err, elapsed)
		}
		if elapsed != wait+away {
			t.Fatalf("用时 %s，期望 %s（原等待 + 这段的时长）", elapsed, wait+away)
		}
	})
}

// TestAwaitStreamStartAwayHoldMax 这段一直不结束（尝试很久都没有首个事件）时只扣到总上限 holdMax 就开始推流，不一直压着响应头。
// 在 synctest 气泡里按假时钟走，用时收紧为正好 holdMax（原先接受 290ms～1.3s）。原先按墙钟计，等待中或等待返回到算用时之间
// 停顿 1s 以上时用时超过 holdMax 加 1s 的上限，CI 上会偶发失败
func TestAwaitStreamStartAwayHoldMax(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := aistudio.NewStreamStartHold()
		hold.BeginAway()
		const holdMax = 300 * time.Millisecond
		if elapsed := awaitHeldStream(t, hold, 50*time.Millisecond, holdMax); elapsed != holdMax {
			t.Fatalf("用时 %s，期望 %s（总上限）", elapsed, holdMax)
		}
	})
}

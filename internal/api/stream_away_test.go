package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 不在主用列表里的模型（OTHER_QUEUE_WAIT，见 app 包 other_queue.go）取得租约后的尝试、失败处理与换号退避不计入排队上限：生成服务在这段
// 进行中调用 StreamStartHold.BeginAway，回到排队时 EndAway。这里测 API 层写出响应头前的等待怎样随它变化

// TestAwaitStreamStartHoldsWhileAway 这段进行中写出响应头前的等待过了也不开始推流：尝试跨过原来写出响应头的时刻、失败后回到排队再排队
// 超限时，号池繁忙仍按 HTTP 状态返回（原先只在回到排队时延长，响应头已在等待到期时提交，429 成了 200 之后的流内错误）；
// 没有等待延长记录时照旧在等待时间到时开始推流。这段的时长与生成服务一样按实测时长延长（见 app 包 leaseWaitBudget.rejoinQueue），
// 回到排队后的排队远短于原来的等待：机器繁忙、计时器晚到几十毫秒也不影响结果
func TestAwaitStreamStartHoldsWhileAway(t *testing.T) {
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
	if elapsed < attempt+queued {
		t.Fatalf("用时 %s，期望等到尝试结束、再排队超限（%s）", elapsed, attempt+queued)
	}
	if extension, _ := hold.State(); extension < attempt || extension >= elapsed {
		t.Fatalf("等待延长 %s，期望这段的实测时长（不短于 %s，短于总用时 %s）", extension, attempt, elapsed)
	}
	// 没有等待延长记录（非流式请求、主用模型的请求不调用它，效果相同）：等待时间到就开始推流，错误留在流里
	stream, err, elapsed = run(context.Background(), nil)
	if stream == nil || err != nil || elapsed >= attempt {
		t.Fatalf("stream=%v err=%v 用时 %s，没有等待延长记录时期望约 %s 后开始推流", stream, err, elapsed, wait)
	}
	drainEvents(stream)
}

// TestAwaitStreamStartAwayKeepsRemaining 这段结束后距写出响应头的剩余时间与这段开始时相同：开始时还剩约 170ms，这段 300ms 结束后
// 再过约 170ms 才开始推流，不是一结束就推流（错误事件稍晚一点交来时仍按 HTTP 状态返回），也不是一直扣住
func TestAwaitStreamStartAwayKeepsRemaining(t *testing.T) {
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
	if elapsed < wait+away-10*time.Millisecond || elapsed > wait+away+time.Second {
		t.Fatalf("用时 %s，期望约 %s（原等待 + 这段的时长）", elapsed, wait+away)
	}
}

// TestAwaitStreamStartAwayHoldMax 这段一直不结束（尝试很久都没有首个事件）时只扣到总上限 holdMax 就开始推流，不一直压着响应头
func TestAwaitStreamStartAwayHoldMax(t *testing.T) {
	hold := aistudio.NewStreamStartHold()
	hold.BeginAway()
	const holdMax = 300 * time.Millisecond
	if elapsed := awaitHeldStream(t, hold, 50*time.Millisecond, holdMax); elapsed < holdMax-10*time.Millisecond || elapsed > holdMax+time.Second {
		t.Fatalf("用时 %s，期望约 %s（总上限）", elapsed, holdMax)
	}
}

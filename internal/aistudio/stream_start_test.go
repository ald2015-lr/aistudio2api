package aistudio

import (
	"context"
	"testing"
	"time"
)

// TestStreamStartHold 写出响应头前的等待延长记录：开始与结束成对计数，延长按每次结束给出的时长累加（不大于 0 的不计），
// 状态变化时通知等待方（不阻塞写入方）；nil 上的方法都安全，context 里没有时为 nil
func TestStreamStartHold(t *testing.T) {
	var none *StreamStartHold
	none.BeginColdStart(time.Second)
	none.EndColdStart(time.Second)
	if extension, starting := none.State(); extension != 0 || starting || none.Changed() != nil || none.Extension() != 0 {
		t.Fatal("nil 上的方法应不做任何事")
	}
	if StreamStartHoldFromContext(context.Background()) != nil || WithStreamStartHold(context.Background(), nil) != context.Background() {
		t.Fatal("没有等待延长记录时 context 应原样")
	}
	hold := NewStreamStartHold()
	if StreamStartHoldFromContext(WithStreamStartHold(context.Background(), hold)) != hold {
		t.Fatal("应从 context 取回同一份记录")
	}
	hold.BeginColdStart(time.Second)
	hold.BeginColdStart(400 * time.Millisecond)
	if _, starting := hold.State(); !starting {
		t.Fatal("开始后应为进行中")
	}
	hold.EndColdStart(300 * time.Millisecond)
	if extension, starting := hold.State(); !starting || extension != 300*time.Millisecond {
		t.Fatalf("还有一次启动没结束：延长 %s 进行中=%v", extension, starting)
	}
	hold.EndColdStart(-time.Second)
	hold.EndColdStart(0)
	if extension, starting := hold.State(); starting || extension != 300*time.Millisecond {
		t.Fatalf("延长 %s 进行中=%v，期望 300ms、不在进行中（多余的结束不让计数变负）", extension, starting)
	}
	if hold.Extension() != 300*time.Millisecond {
		t.Fatalf("全部结束后要延长的等待 = %s，期望只剩实测的 300ms", hold.Extension())
	}
	select {
	case <-hold.Changed():
	default:
		t.Fatal("状态变化后应有通知")
	}
	select {
	case <-hold.Changed():
		t.Fatal("通知只保留一个，不应阻塞写入方也不应堆积")
	default:
	}
}

// TestStreamStartHoldExtensionLimit 进行中的现场冷启动最多只把写出响应头前的等待延长开始时给出的上限（这次启动还能抵扣的时长），
// 不随启动时长一直增加；结束后改为实测时长。原先启动进行中一直推迟写出响应头，抵扣用完后再现场冷启动一次，响应头就被整段启动压着，
// 多等的时间换不来以 HTTP 状态返回的 429
func TestStreamStartHoldExtensionLimit(t *testing.T) {
	hold := NewStreamStartHold()
	hold.BeginColdStart(700 * time.Millisecond)
	if got := hold.Extension(); got != 700*time.Millisecond {
		t.Fatalf("第一次启动进行中要延长 %s，期望上限 700ms", got)
	}
	hold.EndColdStart(600 * time.Millisecond)
	if got := hold.Extension(); got != 600*time.Millisecond {
		t.Fatalf("第一次启动结束后要延长 %s，期望实测 600ms", got)
	}
	// 第二次启动只剩 100ms 可抵扣：进行中最多延长到 700ms，不因启动更久而继续推迟
	hold.BeginColdStart(100 * time.Millisecond)
	if got := hold.Extension(); got != 700*time.Millisecond {
		t.Fatalf("第二次启动进行中要延长 %s，期望 600ms + 剩余的 100ms", got)
	}
	hold.EndColdStart(100 * time.Millisecond)
	// 抵扣用完：开始时上限为 0，进行中不再延长
	hold.BeginColdStart(0)
	if got := hold.Extension(); got != 700*time.Millisecond {
		t.Fatalf("抵扣用完后的启动进行中要延长 %s，期望保持 700ms", got)
	}
	hold.EndColdStart(0)
	if extension, starting := hold.State(); starting || extension != 700*time.Millisecond {
		t.Fatalf("延长 %s 进行中=%v，期望 700ms、不在进行中", extension, starting)
	}
}

// TestStreamStartHoldExtend 生成服务直接延长写出响应头前的等待（不在主用列表里的模型的出口排队）：不大于 0 的不计，
// 与现场冷启动的延长累加，改用其他模型之后的延长照样算进改用之后的等待；状态变化时通知等待方；nil 上安全
func TestStreamStartHoldExtend(t *testing.T) {
	var none *StreamStartHold
	none.Extend(time.Second)
	if none.Extension() != 0 {
		t.Fatal("nil 上的 Extend 应不做任何事")
	}
	hold := NewStreamStartHold()
	hold.Extend(0)
	hold.Extend(-time.Second)
	select {
	case <-hold.Changed():
		t.Fatal("不延长时不应通知")
	default:
	}
	hold.Extend(300 * time.Millisecond)
	select {
	case <-hold.Changed():
	default:
		t.Fatal("延长后应有通知")
	}
	hold.BeginColdStart(time.Second)
	hold.EndColdStart(200 * time.Millisecond)
	hold.Extend(100 * time.Millisecond)
	if got := hold.Extension(); got != 600*time.Millisecond {
		t.Fatalf("要延长的等待 = %s，期望 300ms + 冷启动 200ms + 100ms", got)
	}
	startedAt := time.Now().Add(-2 * time.Second)
	if got := hold.Limit(startedAt, 5*time.Second); got != 5600*time.Millisecond {
		t.Fatalf("等待上限 = %s，期望 5s + 600ms", got)
	}
	// 改用其他模型后：从改用时刻起重新等，之后的延长照样加上
	hold.RestartWait(3 * time.Second)
	hold.Extend(400 * time.Millisecond)
	if got := hold.Limit(startedAt, 5*time.Second); got < 7400*time.Millisecond-50*time.Millisecond || got > 7400*time.Millisecond+50*time.Millisecond {
		t.Fatalf("改用后的等待上限 = %s，期望约 2s（改用时刻）+ 5s + 改用后的 400ms", got)
	}
}

// TestStreamStartHoldAway 不在排队的一段（不在主用列表里的模型取得租约后的尝试、失败处理与换号退避）：进行中时等待上限远大于 API 层的
// 总上限（只受总上限约束），重复开始不重新计；结束时按给出的时长延长，距写出响应头的剩余时间与开始时相同；开始与结束都通知等待方；
// 不在这样一段里时 EndAway 只延长；nil 上安全
func TestStreamStartHoldAway(t *testing.T) {
	var none *StreamStartHold
	none.BeginAway()
	none.EndAway(time.Second)
	if none.Limit(time.Now(), time.Second) != time.Second {
		t.Fatal("nil 上的 BeginAway、EndAway 应不做任何事")
	}
	hold := NewStreamStartHold()
	const wait = 5 * time.Second
	startedAt := time.Now().Add(-2 * time.Second)
	hold.BeginAway()
	select {
	case <-hold.Changed():
	default:
		t.Fatal("开始后应有通知")
	}
	if got := hold.Limit(startedAt, wait); got < time.Hour {
		t.Fatalf("进行中的等待上限 = %s，期望远大于 API 层的总上限", got)
	}
	hold.BeginAway()
	<-hold.Changed()
	hold.EndAway(3 * time.Second)
	select {
	case <-hold.Changed():
	default:
		t.Fatal("结束后应有通知")
	}
	if got := hold.Limit(startedAt, wait); got != wait+3*time.Second {
		t.Fatalf("结束后的等待上限 = %s，期望 5s + 这段的 3s", got)
	}
	if extension, starting := hold.State(); extension != 3*time.Second || starting {
		t.Fatalf("延长 %s 进行中=%v，期望 3s、没有现场冷启动", extension, starting)
	}
	// 不在这样一段里：只延长，不大于 0 的不计
	hold.EndAway(500 * time.Millisecond)
	hold.EndAway(-time.Second)
	if got := hold.Limit(startedAt, wait); got != wait+3500*time.Millisecond {
		t.Fatalf("等待上限 = %s，期望 5s + 3.5s", got)
	}
	// 与现场冷启动并存：冷启动结束、这段仍在进行时照样只受总上限约束
	hold.BeginAway()
	hold.BeginColdStart(time.Second)
	hold.EndColdStart(200 * time.Millisecond)
	if got := hold.Limit(startedAt, wait); got < time.Hour {
		t.Fatalf("冷启动结束、这段仍在进行时的等待上限 = %s", got)
	}
	hold.EndAway(0)
	if got := hold.Limit(startedAt, wait); got != wait+3700*time.Millisecond {
		t.Fatalf("等待上限 = %s，期望 5s + 3.5s + 冷启动 200ms", got)
	}
}

// TestStreamStartHoldAwayRestart 这段进行中改用其他模型（或首个事件之前重发）：改用之后的等待只再加这段在改用之后的部分，不把改用之前的
// 部分算进去（这段结束时 EndAway 按整段延长）；没有改用时整段都算
func TestStreamStartHoldAwayRestart(t *testing.T) {
	const wait = time.Second
	const target = 2 * time.Second
	hold := NewStreamStartHold()
	startedAt := time.Now()
	awayStarted := time.Now()
	hold.BeginAway()
	time.Sleep(200 * time.Millisecond)
	hold.RestartWait(target)
	restartedAt := time.Now()
	time.Sleep(100 * time.Millisecond)
	hold.EndAway(time.Since(awayStarted))
	after := time.Since(restartedAt)
	got := hold.Limit(startedAt, wait)
	want := restartedAt.Sub(startedAt) + target + after
	if got < want-30*time.Millisecond || got > want+30*time.Millisecond {
		t.Fatalf("改用后的等待上限 = %s，期望约 %s（改用时刻 + 目标模型的 2s + 改用之后的约 100ms，不含改用之前的约 200ms）", got, want)
	}
}

package app

import (
	"cmp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// 通用试探闸门（probe_gate.go）复查第一轮补的测试：Escalate 的计数、核对回调与 engaged（核对之后的成功不走不加锁的快速路径）、ProbeAccepted
// 的兜底时刻与记录回调、两种按失败翻倍的原因、额度试探只发一张票。全部用假时钟，直接调用闸门；另一个请求的调用在另一个协程里，等它停在
// 闸门的取锁上（见 gateLateCall）

// gateBrakingCount 返回闸门记下的刹车中的键数（在 mu 内读）
func gateBrakingCount(gate *probeGate) int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.braking
}

// gateEntryCopy 返回键的条目的副本（在 mu 内读；没有条目时为零值）
func gateEntryCopy(gate *probeGate, key gateKey) gateEntry {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	entry := gate.entries[key]
	if entry == nil {
		return gateEntry{}
	}
	copied := *entry
	copied.pending = append([]uint64(nil), entry.pending...)
	return copied
}

// gateMuHeld 判断调用方的协程持有闸门的 mu（回调里用：TryLock 失败即被持有；拿到时马上放掉，不影响变异后的代码继续运行）
func gateMuHeld(gate *probeGate) bool {
	if gate.mu.TryLock() {
		gate.mu.Unlock()
		return false
	}
	return true
}

// TestProbeGateEscalateTripCounted Escalate 从正常进入的一段计入刹车中的键数：另一个键随后解除时 engaged 仍为真，无锁的快速路径不会放过
// 这个键；升级已在刹车中的一段不改变键数
func TestProbeGateEscalateTripCounted(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyPro, 0)
	if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateTripped {
		t.Fatalf("正常的键应按级别 1 进入新的一段：%d", result)
	}
	if braking := gateBrakingCount(gate); braking != 2 {
		t.Fatalf("刹车中的键数 = %d，期望 2（Escalate 进入的一段要计入）", braking)
	}
	if !gate.Succeeded(gateKeyPro, "进行中的请求成功") {
		t.Fatal("Pro 暂停中的成功应解除")
	}
	if braking := gateBrakingCount(gate); braking != 1 || !gate.engaged.Load() {
		t.Fatalf("Pro 解除后仍有 1 个键在刹车中：braking=%d engaged=%v", braking, gate.engaged.Load())
	}
	decision := gate.AdmitAny([]gateKey{gateKeyNormal})
	if decision.pass || decision.state != gatePaused || decision.level != 1 ||
		!decision.until.Equal(harness.clock.Now().Add(30*time.Second)) {
		t.Fatalf("Escalate 进入的暂停应拒绝请求（级别 1、30s 后到期）：%+v", decision)
	}
	if gate.State(gateKeyNormal) != gatePaused {
		t.Fatal("State 也应看到暂停")
	}
	// 升级已在刹车中的一段：键数不变；解除后归零
	if result := gate.Escalate(gateKeyNormal, 2, "撤回", nil); result != gateEscalateRaised {
		t.Fatalf("级别更低时应升上去：%d", result)
	}
	if braking := gateBrakingCount(gate); braking != 1 {
		t.Fatalf("升级不应改变刹车中的键数：%d", braking)
	}
	if !gate.Succeeded(gateKeyNormal, "进行中的请求成功") {
		t.Fatal("Normal 暂停中的成功应解除")
	}
	if braking := gateBrakingCount(gate); braking != 0 || gate.engaged.Load() {
		t.Fatalf("全部解除后：braking=%d engaged=%v", braking, gate.engaged.Load())
	}
}

// TestProbeGateAcceptedDeadline ProbeAccepted 交回的兜底时刻为 max(暂停到期, 这一轮第一张票的认领) + hardCap：提前判定晚于认领（宽限、排队）
// 时也不从判定时刻起算，之后领的票不延长；hardCap 不大于 0 时为零值
func TestProbeGateAcceptedDeadline(t *testing.T) {
	t.Run("认领晚于到期", func(t *testing.T) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		harness.clock.Advance(20 * time.Second) // 到期 5s 后才有请求来认领
		claimedAt := harness.clock.Now()
		first := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		harness.clock.Advance(3 * time.Second)
		second := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		if first == nil || second == nil {
			t.Fatal("应领到两张票")
		}
		harness.clock.Advance(5 * time.Second)
		var recorded time.Time
		level, deadline, ok := gate.ProbeAccepted(second, "试探提前判定成功", func(_ int, at time.Time) { recorded = at })
		want := claimedAt.Add(30 * time.Second)
		if !ok || level != 0 || !deadline.Equal(want) || !recorded.Equal(want) {
			t.Fatalf("兜底时刻 = %v（记录 %v），期望第一张票的认领后 30s：%v（ok=%v level=%d）", deadline, recorded, want, ok, level)
		}
	})
	t.Run("到期时认领", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyNormal, 2)
		ticket := harness.claim(gateKeyNormal)
		until := gateTestStart.Add(60 * time.Second)
		harness.clock.Advance(5 * time.Second) // 宽限后判定
		level, deadline, ok := gate.ProbeAccepted(ticket, "试探提前判定成功", nil)
		if !ok || level != 2 || !deadline.Equal(until.Add(30*time.Second)) {
			t.Fatalf("兜底时刻 = %v，期望暂停到期后 30s：%v（ok=%v level=%d）", deadline, until.Add(30*time.Second), ok, level)
		}
	})
	t.Run("不设兜底上限", func(t *testing.T) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.hardCap = 0 })
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		ticket := harness.claim(gateKeyNormal)
		harness.clock.Advance(5 * time.Second)
		recorded := gateTestStart
		if _, deadline, ok := gate.ProbeAccepted(ticket, "试探提前判定成功", func(_ int, at time.Time) { recorded = at }); !ok ||
			!deadline.IsZero() || !recorded.IsZero() {
			t.Fatalf("hardCap 为 0 时兜底时刻为零值：%v（记录 %v） ok=%v", deadline, recorded, ok)
		}
	})
}

// TestProbeGateAcceptedAfterHardCap 这一轮已有试探失败、其余票到兜底上限仍在途，Sweep 还没来得及做时提前判定才到：ProbeAccepted 先做到时的
// 处理，按失败翻倍重新暂停（原因写明），这张票作废、不解除，记录回调不调用；兜底时刻之前到的提前判定照常解除
func TestProbeGateAcceptedAfterHardCap(t *testing.T) {
	setup := func(t *testing.T) (*gateHarness, *gateTicket) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		failed := harness.claim(gateKeyNormal)
		other := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		if other == nil {
			t.Fatal("应领到第二张票")
		}
		if until, ok := gate.ProbeFailed(failed); !ok || !until.IsZero() {
			t.Fatalf("其余票在途时失败应只记下：%v %v", until, ok)
		}
		harness.takeEvents()
		return harness, other
	}
	deadline := gateTestStart.Add(15*time.Second + 30*time.Second)
	t.Run("已过兜底时刻", func(t *testing.T) {
		harness, other := setup(t)
		gate := harness.gate
		harness.clock.Set(deadline)
		recorded := 0
		level, at, ok := gate.ProbeAccepted(other, "试探提前判定成功", func(int, time.Time) { recorded++ })
		if ok || level != 0 || !at.IsZero() || recorded != 0 {
			t.Fatalf("兜底上限之后的提前判定不应认：ok=%v level=%d at=%v 记录 %d 次", ok, level, at, recorded)
		}
		events := harness.takeEvents()
		if len(events) != 1 {
			t.Fatalf("应只有一个重新暂停的事件：%+v", events)
		}
		if event := events[0]; event.kind != gateProbeFailed || event.level != 1 || event.failed != 1 ||
			event.why != "有试探过载、其余试探到兜底上限仍没有结论" || !event.until.Equal(deadline.Add(30*time.Second)) || event.escalated {
			t.Fatalf("应按失败翻倍重新暂停：%+v", event)
		}
		if gate.State(gateKeyNormal) != gatePaused {
			t.Fatal("重新暂停后应为暂停中")
		}
		if _, _, kept := gate.LastRelease(gateKeyNormal); kept {
			t.Fatal("没有解除过，不应有解除记录")
		}
		if _, valid := gate.ProbeFailed(other); valid {
			t.Fatal("重新暂停后在途的票应作废")
		}
	})
	t.Run("兜底时刻之前", func(t *testing.T) {
		harness, other := setup(t)
		gate := harness.gate
		harness.clock.Set(deadline.Add(-time.Millisecond))
		if level, at, ok := gate.ProbeAccepted(other, "试探提前判定成功", nil); !ok || level != 0 || !at.Equal(deadline) {
			t.Fatalf("兜底时刻之前的提前判定应解除：ok=%v level=%d at=%v", ok, level, at)
		}
		if event := harness.lastEvent(); event.kind != gateReleased || event.failed != 1 || !event.levelKept {
			t.Fatalf("解除事件：%+v", event)
		}
	})
}

// TestProbeGateAcceptedRecord ProbeAccepted 的记录回调：票有效时调用恰好一次，级别与兜底时刻与返回值相同；在持有 mu 时、解除之前调用
// （这时条目仍在刹车中、解除事件还没有交给 notify）；旧票、已出过结论的票、重新暂停作废的票与 nil 都不调用
func TestProbeGateAcceptedRecord(t *testing.T) {
	t.Run("有效的票", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyNormal, 2)
		harness.clock.Advance(64 * time.Second) // 到期 4s 后认领
		ticket := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		if ticket == nil {
			t.Fatal("应领到试探票")
		}
		harness.clock.Advance(5 * time.Second)
		harness.takeEvents()
		calls := 0
		var gotLevel int
		var gotDeadline time.Time
		level, deadline, ok := gate.ProbeAccepted(ticket, "试探提前判定成功", func(level int, deadline time.Time) {
			calls++
			gotLevel, gotDeadline = level, deadline
			if !gateMuHeld(gate) {
				t.Error("记录回调应在持有闸门的 mu 时调用")
			}
			// 调用方持有 mu：直接读条目
			if entry := gate.entries[gateKeyNormal]; entry == nil || !entry.braking || entry.epoch != ticket.epoch {
				t.Errorf("记录回调应在解除之前调用：%+v", entry)
			}
			harness.mu.Lock()
			delivered := len(harness.events)
			harness.mu.Unlock()
			if delivered != 0 {
				t.Errorf("记录回调应在解除事件交给 notify 之前调用：已有 %d 个事件", delivered)
			}
		})
		want := gateTestStart.Add(64*time.Second + 30*time.Second)
		if !ok || level != 2 || !deadline.Equal(want) {
			t.Fatalf("应解除并交回级别 2 与兜底时刻 %v：level=%d deadline=%v ok=%v", want, level, deadline, ok)
		}
		if calls != 1 || gotLevel != level || !gotDeadline.Equal(deadline) {
			t.Fatalf("记录回调应以同样的级别与兜底时刻调用一次：%d 次，level=%d deadline=%v", calls, gotLevel, gotDeadline)
		}
		if event := harness.lastEvent(); event.kind != gateReleased || event.level != 2 || !event.levelKept {
			t.Fatalf("解除事件：%+v", event)
		}
		if _, _, again := gate.ProbeAccepted(ticket, "再一次", func(int, time.Time) { calls++ }); again || calls != 1 {
			t.Fatalf("已解除的票不应再认、不应再调用记录回调：ok=%v 调用 %d 次", again, calls)
		}
	})
	t.Run("无效的票", func(t *testing.T) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		gate := harness.gate
		calls := 0
		record := func(int, time.Time) { calls++ }
		expectStale := func(name string, ticket *gateTicket) {
			t.Helper()
			if _, _, ok := gate.ProbeAccepted(ticket, "试探提前判定成功", record); ok || calls != 0 {
				t.Fatalf("%s：不应认、不应调用记录回调（ok=%v 调用 %d 次）", name, ok, calls)
			}
		}
		expectStale("nil", nil)
		// 上一段的票：解除后再次成立
		gate.Trip(gateKeyNormal, 0)
		old := harness.claim(gateKeyNormal)
		gate.Succeeded(gateKeyNormal, "进行中的请求成功")
		gate.Trip(gateKeyNormal, 0)
		expectStale("上一段的票", old)
		// 已交还的票（其余票仍在途，这一段没有解除）
		returned := harness.claim(gateKeyNormal)
		inflight := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		if !gate.ProbeInconclusive(returned, "请求已取消") {
			t.Fatal("交还应认")
		}
		expectStale("已交还的票", returned)
		// 已失败的票（其余票仍在途）
		failed := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		if _, ok := gate.ProbeFailed(failed); !ok {
			t.Fatal("失败应认")
		}
		expectStale("已失败的票", failed)
		// 重新暂停作废的票
		if !gate.ProbeInconclusive(inflight, "请求已取消") {
			t.Fatal("最后一张交还应认")
		}
		if gate.State(gateKeyNormal) != gatePaused {
			t.Fatal("已有失败时最后一张交还应重新暂停")
		}
		expectStale("重新暂停作废的票", inflight)
	})
}

// TestProbeGateEscalateStill Escalate 的核对回调：在持有 mu 时、改变之前调用；返回假时结果为 gateEscalateSuperseded，状态与事件都不变；
// nil 为不核对；闸门关闭（base 为 0）时不调用
func TestProbeGateEscalateStill(t *testing.T) {
	t.Run("返回假时不进入", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		calls := 0
		result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool {
			calls++
			if !gateMuHeld(gate) {
				t.Error("核对回调应在持有闸门的 mu 时调用")
			}
			if entry := gate.entries[gateKeyNormal]; entry != nil && entry.braking {
				t.Error("核对回调应在进入暂停之前调用")
			}
			return false
		})
		if result != gateEscalateSuperseded || calls != 1 {
			t.Fatalf("核对返回假应不改变：%d（调用 %d 次）", result, calls)
		}
		if gate.engaged.Load() || gateBrakingCount(gate) != 0 || gate.State(gateKeyNormal) != gateNormal ||
			!gate.AdmitAny([]gateKey{gateKeyNormal}).pass {
			t.Fatal("核对返回假时键应保持正常")
		}
		if events := harness.takeEvents(); len(events) != 0 {
			t.Fatalf("核对返回假时不应有事件：%+v", events)
		}
	})
	t.Run("返回假时不升级", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		ticket := harness.claim(gateKeyNormal)
		harness.clock.Advance(2 * time.Second)
		before := gateEntryCopy(gate, gateKeyNormal)
		harness.takeEvents()
		calls := 0
		result := gate.Escalate(gateKeyNormal, 2, "撤回", func() bool {
			calls++
			if !gateMuHeld(gate) {
				t.Error("核对回调应在持有闸门的 mu 时调用")
			}
			if entry := gate.entries[gateKeyNormal]; entry == nil || entry.level != 0 || entry.epoch != before.epoch {
				t.Errorf("核对回调应在升级之前调用：%+v", entry)
			}
			return false
		})
		if result != gateEscalateSuperseded || calls != 1 {
			t.Fatalf("核对返回假应不改变：%d（调用 %d 次）", result, calls)
		}
		after := gateEntryCopy(gate, gateKeyNormal)
		if after.level != 0 || !after.until.Equal(before.until) || after.epoch != before.epoch || len(after.pending) != 1 {
			t.Fatalf("核对返回假时这一段不变：之前 %+v，之后 %+v", before, after)
		}
		if events := harness.takeEvents(); len(events) != 0 {
			t.Fatalf("核对返回假时不应有事件：%+v", events)
		}
		if _, ok := gate.ProbeFailed(ticket); !ok {
			t.Fatal("核对返回假时在途的票仍有效")
		}
	})
	t.Run("返回真与 nil", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		calls := 0
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool { calls++; return true }); result != gateEscalateTripped || calls != 1 {
			t.Fatalf("核对返回真应进入：%d（调用 %d 次）", result, calls)
		}
		if result := gate.Escalate(gateKeyPro, 1, "撤回", nil); result != gateEscalateTripped {
			t.Fatalf("nil 为不核对，应进入：%d", result)
		}
		if gate.State(gateKeyNormal) != gatePaused || gate.State(gateKeyPro) != gatePaused {
			t.Fatal("两个键都应暂停")
		}
	})
	t.Run("闸门关闭", func(t *testing.T) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.base = 0 })
		gate := harness.gate
		calls := 0
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool { calls++; return true }); result != gateEscalateOff || calls != 0 {
			t.Fatalf("闸门关闭时不核对、不改变：%d（调用 %d 次）", result, calls)
		}
		if gate.State(gateKeyNormal) != gateNormal {
			t.Fatal("闸门关闭时键应正常")
		}
	})
}

// gateLateCall 在另一个协程里调用 call（另一个请求），等它要么已返回（没有等闸门的锁）、要么停在取锁上（这个协程的栈里有 frame 与调用它的
// 测试），返回是否已返回与等它做完的函数（锁放开之后调用）。就绪轮询；真实时钟的上限只防挂死，到时即失败
func gateLateCall(t *testing.T, frame string, call func()) (returned bool, join func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	join = func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("另一个协程的调用 10 秒内没有做完")
		}
	}
	test, _, _ := strings.Cut(t.Name(), "/")
	buf := make([]byte, 1<<20)
	for limit := time.Now().Add(10 * time.Second); time.Now().Before(limit); time.Sleep(time.Millisecond) {
		select {
		case <-done:
			return true, join
		default:
		}
		n := runtime.Stack(buf, true)
		for n == len(buf) {
			buf = make([]byte, 2*len(buf))
			n = runtime.Stack(buf, true)
		}
		for _, goroutine := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(goroutine, "[sync.Mutex.Lock") && strings.Contains(goroutine, frame) && strings.Contains(goroutine, test) {
				return false, join
			}
		}
	}
	// 不在这里 Fatal：调用方可能在持有闸门的锁时（核对回调里）调用，先让它放开
	t.Errorf("10 秒内 %s 既没有返回、也没有停在闸门的取锁上", frame)
	return false, join
}

// TestProbeGateEscalateEngaged Escalate 与不加锁的快速路径（engaged）：键正常时核对之前 engaged 已置真，核对之后另一个请求的 Succeeded
// （没有别的键在刹车中）等闸门的锁，在进入之后把这一段解除；核对返回假时按刹车中的键数改回（没有别的键时为假，AdmitAny 又不加锁；别的键
// 在刹车中时仍为真）；键已在刹车中时（升级、已不低于）engaged 本来为真，不受影响
func TestProbeGateEscalateEngaged(t *testing.T) {
	t.Run("进入：核对之后的成功等锁", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		released, returned := false, false
		join := func() {}
		result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool {
			if !gate.engaged.Load() {
				t.Error("键正常时核对之前 engaged 应已置真")
			}
			// 核对已做完（依据仍成立）；另一个请求的成功在这之后记下、调用 Succeeded（闸门没有别的键在刹车中）
			returned, join = gateLateCall(t, "(*probeGate).Succeeded", func() {
				released = gate.Succeeded(gateKeyNormal, "进行中的请求成功")
			})
			return true
		})
		join()
		if returned {
			t.Error("核对之后的 Succeeded 应等闸门的锁，不应不加锁就返回")
		}
		if result != gateEscalateTripped || !released {
			t.Fatalf("应进入，随后的 Succeeded 解除这一段：result=%d released=%v", result, released)
		}
		if gate.State(gateKeyNormal) != gateNormal || gateBrakingCount(gate) != 0 || gate.engaged.Load() {
			t.Fatalf("解除之后键正常：braking=%d engaged=%v", gateBrakingCount(gate), gate.engaged.Load())
		}
		// 两边都在放开闸门的锁之后交给 notify，先后不定：只看各有一个
		events := harness.takeEvents()
		slices.SortFunc(events, func(a, b gateEvent) int { return cmp.Compare(a.kind, b.kind) })
		if len(events) != 2 || events[0].kind != gateTripped || !events[0].escalated || events[0].level != 1 ||
			events[1].kind != gateReleased || events[1].why != "进行中的请求成功" || events[1].level != 1 || !events[1].levelKept {
			t.Fatalf("进入（级别 1）与按成功解除各一个：%+v", events)
		}
		if level, _, ok := gate.LastRelease(gateKeyNormal); !ok || level != 1 {
			t.Fatalf("解除记下级别 1：%d %v", level, ok)
		}
	})
	t.Run("进入：核对之后没有成功", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool { return true }); result != gateEscalateTripped {
			t.Fatalf("应进入：%d", result)
		}
		if !gate.engaged.Load() || gateBrakingCount(gate) != 1 {
			t.Fatalf("进入之后 engaged 为真：engaged=%v braking=%d", gate.engaged.Load(), gateBrakingCount(gate))
		}
		if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); decision.pass || decision.state != gatePaused || decision.level != 1 {
			t.Fatalf("进入的暂停应拒绝请求：%+v", decision)
		}
	})
	t.Run("核对返回假：没有别的键在刹车中", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool {
			if !gate.engaged.Load() {
				t.Error("键正常时核对之前 engaged 应已置真")
			}
			return false
		})
		if result != gateEscalateSuperseded || gate.engaged.Load() || gateBrakingCount(gate) != 0 {
			t.Fatalf("核对返回假时 engaged 改回假：result=%d engaged=%v braking=%d", result, gate.engaged.Load(), gateBrakingCount(gate))
		}
		// AdmitAny 又不加锁：测试持有闸门的锁时它照样放行、直接返回
		var decision gateDecision
		gate.mu.Lock()
		returned, join := gateLateCall(t, "(*probeGate).AdmitAny", func() { decision = gate.AdmitAny([]gateKey{gateKeyNormal}) })
		gate.mu.Unlock()
		join()
		if !returned || !decision.pass {
			t.Fatalf("没有键在刹车中时 AdmitAny 应不加锁直接放行：returned=%v %+v", returned, decision)
		}
		if events := harness.takeEvents(); len(events) != 0 {
			t.Fatalf("核对返回假时不应有事件：%+v", events)
		}
	})
	t.Run("核对返回假：别的键在刹车中", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyPro, 0)
		harness.takeEvents()
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool { return false }); result != gateEscalateSuperseded {
			t.Fatalf("核对返回假应不改变：%d", result)
		}
		if !gate.engaged.Load() || gateBrakingCount(gate) != 1 {
			t.Fatalf("别的键仍在刹车中，engaged 为真：engaged=%v braking=%d", gate.engaged.Load(), gateBrakingCount(gate))
		}
		if decision := gate.AdmitAny([]gateKey{gateKeyPro}); decision.pass || decision.state != gatePaused {
			t.Fatalf("别的键的暂停仍拒绝请求：%+v", decision)
		}
		if !gate.AdmitAny([]gateKey{gateKeyNormal}).pass || gate.State(gateKeyNormal) != gateNormal {
			t.Fatal("核对返回假的键保持正常")
		}
		if !gate.Succeeded(gateKeyPro, "进行中的请求成功") || gate.engaged.Load() {
			t.Fatal("别的键的成功照常解除，之后没有键在刹车中")
		}
	})
	t.Run("升级与已不低于", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		harness.clock.Advance(2 * time.Second)
		harness.takeEvents()
		inBraking := func() bool {
			if !gate.engaged.Load() {
				t.Error("键在刹车中时 engaged 本来为真")
			}
			return true
		}
		if result := gate.Escalate(gateKeyNormal, 2, "撤回", inBraking); result != gateEscalateRaised {
			t.Fatalf("级别更低时应升上去：%d", result)
		}
		if !gate.engaged.Load() || gateBrakingCount(gate) != 1 {
			t.Fatalf("升级之后 engaged 仍为真：engaged=%v braking=%d", gate.engaged.Load(), gateBrakingCount(gate))
		}
		if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); decision.pass || decision.state != gatePaused || decision.level != 2 {
			t.Fatalf("升级的暂停应拒绝请求：%+v", decision)
		}
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", inBraking); result != gateEscalateAlready {
			t.Fatalf("已不低于时不变：%d", result)
		}
		if !gate.engaged.Load() || gateBrakingCount(gate) != 1 || gate.State(gateKeyNormal) != gatePaused {
			t.Fatalf("已不低于之后 engaged 仍为真：engaged=%v braking=%d", gate.engaged.Load(), gateBrakingCount(gate))
		}
		harness.takeEvents()
		// 升级之前的成功同样等锁（engaged 本来为真），在升级之后解除
		released, returned := false, false
		join := func() {}
		result := gate.Escalate(gateKeyNormal, 3, "撤回", func() bool {
			returned, join = gateLateCall(t, "(*probeGate).Succeeded", func() {
				released = gate.Succeeded(gateKeyNormal, "进行中的请求成功")
			})
			return true
		})
		join()
		if result != gateEscalateRaised || returned || !released || gate.State(gateKeyNormal) != gateNormal || gate.engaged.Load() {
			t.Fatalf("升级之后由那次成功解除：result=%d returned=%v released=%v", result, returned, released)
		}
		if level, _, ok := gate.LastRelease(gateKeyNormal); !ok || level != 3 {
			t.Fatalf("解除记下升到的级别 3：%d %v", level, ok)
		}
	})
	t.Run("到时解除之后进入：核对之后的成功等锁", func(t *testing.T) {
		// Escalate 先做到时的解除（试探超过兜底上限、这一轮没有失败）：唯一在刹车中的键随之正常，核对时 engaged 仍应已置真
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		harness.claim(gateKeyNormal)
		harness.clock.Advance(30 * time.Second)
		harness.takeEvents()
		released, returned := false, false
		join := func() {}
		result := gate.Escalate(gateKeyNormal, 1, "撤回", func() bool {
			if !gate.engaged.Load() {
				t.Error("到时解除之后键正常，核对之前 engaged 应已置真")
			}
			returned, join = gateLateCall(t, "(*probeGate).Succeeded", func() {
				released = gate.Succeeded(gateKeyNormal, "进行中的请求成功")
			})
			return true
		})
		join()
		if returned || result != gateEscalateTripped || !released || gate.State(gateKeyNormal) != gateNormal || gate.engaged.Load() {
			t.Fatalf("应进入、随后由那次成功解除：returned=%v result=%d released=%v state=%v",
				returned, result, released, gate.State(gateKeyNormal))
		}
		events := harness.takeEvents()
		kinds := make([]gateEventKind, 0, len(events))
		for _, event := range events {
			kinds = append(kinds, event.kind)
		}
		slices.Sort(kinds)
		if !slices.Equal(kinds, []gateEventKind{gateTripped, gateReleased, gateReleased}) {
			t.Fatalf("到时解除、进入、那次成功的解除各一个：%v", kinds)
		}
	})
}

// TestProbeGateEscalatedEvents Escalate 进入或升级的事件带 escalated（过载刹车的这一行不受同键限频）；其余事件都不带，包括 Escalate 里
// 先做的到时处理（兜底上限解除或按失败翻倍）；没有改变时没有事件
func TestProbeGateEscalatedEvents(t *testing.T) {
	t.Run("其余事件", func(t *testing.T) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		gate := harness.gate
		// 进入、领票、最后一张没有证据时按失败翻倍
		gate.Trip(gateKeyNormal, 0)
		first := harness.claim(gateKeyNormal)
		second := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
		gate.ProbeFailed(first)
		gate.ProbeInconclusive(second, "请求已取消")
		// 普通的试探失败、提前成功解除
		gate.ProbeFailed(harness.claim(gateKeyNormal))
		gate.ProbeAccepted(harness.claim(gateKeyNormal), "试探提前判定成功", nil)
		// 兜底上限按失败翻倍、兜底上限解除
		gate.Trip(gateKeyPro, 0)
		failed := harness.claim(gateKeyPro)
		gate.AdmitAny([]gateKey{gateKeyPro})
		gate.ProbeFailed(failed)
		harness.clock.Advance(30 * time.Second)
		gate.Sweep()
		harness.claim(gateKeyPro)
		harness.clock.Advance(30 * time.Second)
		gate.Sweep()
		// 到期后空闲解除、成功解除、ClearAll
		gate.Trip(gateKeyUltra, 0)
		harness.clock.Advance(15*time.Second + 10*time.Minute)
		gate.Sweep()
		gate.Trip(gateKeyUltra, 0)
		gate.Succeeded(gateKeyUltra, "进行中的请求成功")
		gate.Trip(gateKeyPro, 0)
		gate.ClearAll("设置关闭")
		kinds := map[gateEventKind]int{}
		for _, event := range harness.takeEvents() {
			kinds[event.kind]++
			if event.escalated {
				t.Errorf("不是 Escalate 引起的事件不应带 escalated：%+v", event)
			}
		}
		if kinds[gateTripped] == 0 || kinds[gateProbeClaimed] == 0 || kinds[gateProbeFailed] < 3 || kinds[gateReleased] < 5 {
			t.Fatalf("前提：各种事件都应出现：%v", kinds)
		}
	})
	t.Run("进入与升级", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Escalate(gateKeyNormal, 1, "撤回", nil)
		if event := harness.lastEvent(); event.kind != gateTripped || !event.escalated || event.level != 1 {
			t.Fatalf("Escalate 进入的事件应带 escalated：%+v", event)
		}
		gate.Escalate(gateKeyNormal, 2, "撤回", nil)
		if event := harness.lastEvent(); event.kind != gateProbeFailed || !event.escalated || event.level != 2 {
			t.Fatalf("Escalate 升级的事件应带 escalated：%+v", event)
		}
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateAlready {
			t.Fatalf("已不低于时不变：%d", result)
		}
		if result := gate.Escalate(gateKeyNormal, 3, "撤回", func() bool { return false }); result != gateEscalateSuperseded {
			t.Fatalf("核对返回假时不变：%d", result)
		}
		if events := harness.takeEvents(); len(events) != 0 {
			t.Fatalf("没有改变时不应有事件：%+v", events)
		}
	})
	t.Run("先做到时的解除", func(t *testing.T) {
		harness := newGateHarness(t)
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		harness.claim(gateKeyNormal)
		harness.clock.Advance(30 * time.Second)
		harness.takeEvents()
		if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateTripped {
			t.Fatalf("兜底上限解除后应按级别 1 进入新的一段：%d", result)
		}
		events := harness.takeEvents()
		if len(events) != 2 || events[0].kind != gateReleased || events[0].escalated ||
			events[1].kind != gateTripped || !events[1].escalated || events[1].level != 1 {
			t.Fatalf("兜底上限的解除不带 escalated、随后的进入带：%+v", events)
		}
	})
	t.Run("先按失败翻倍", func(t *testing.T) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		gate := harness.gate
		gate.Trip(gateKeyNormal, 0)
		failed := harness.claim(gateKeyNormal)
		gate.AdmitAny([]gateKey{gateKeyNormal})
		gate.ProbeFailed(failed)
		harness.clock.Advance(30 * time.Second)
		harness.takeEvents()
		if result := gate.Escalate(gateKeyNormal, 3, "撤回", nil); result != gateEscalateRaised {
			t.Fatalf("兜底上限按失败翻倍后级别仍更低，应升上去：%d", result)
		}
		events := harness.takeEvents()
		if len(events) != 2 || events[0].kind != gateProbeFailed || events[0].escalated || events[0].level != 1 ||
			events[1].kind != gateProbeFailed || !events[1].escalated || events[1].level != 3 || events[1].why != "撤回" {
			t.Fatalf("兜底上限的翻倍不带 escalated、随后的升级带：%+v", events)
		}
	})
}

// TestProbeGateRepauseWhy 这一轮有失败、延后翻倍时事件写明缘由：到兜底上限其余票仍在途（Sweep 与请求路径上都一样）、最后一张交还时没有成功；
// 最后一张失败时为普通的试探失败，缘由为空
func TestProbeGateRepauseWhy(t *testing.T) {
	setup := func(t *testing.T, count int) (*gateHarness, []*gateTicket) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		harness.gate.Trip(gateKeyNormal, 0)
		tickets := []*gateTicket{harness.claim(gateKeyNormal)}
		for len(tickets) < count {
			tickets = append(tickets, harness.gate.AdmitAny([]gateKey{gateKeyNormal}).ticket)
		}
		harness.gate.ProbeFailed(tickets[0])
		harness.takeEvents()
		return harness, tickets
	}
	expect := func(t *testing.T, harness *gateHarness, why string, failed int) {
		t.Helper()
		event := harness.lastEvent()
		if event.kind != gateProbeFailed || event.level != 1 || event.failed != failed || event.why != why ||
			!event.until.Equal(harness.clock.Now().Add(30*time.Second)) {
			t.Fatalf("应按失败翻倍（原因 %q、%d 次失败）：%+v", why, failed, event)
		}
	}
	t.Run("Sweep 到兜底上限", func(t *testing.T) {
		harness, _ := setup(t, 2)
		harness.clock.Advance(30 * time.Second)
		harness.gate.Sweep()
		expect(t, harness, "有试探过载、其余试探到兜底上限仍没有结论", 1)
	})
	t.Run("请求路径上到兜底上限", func(t *testing.T) {
		harness, _ := setup(t, 2)
		harness.clock.Advance(30 * time.Second)
		if decision := harness.gate.AdmitAny([]gateKey{gateKeyNormal}); decision.pass || decision.state != gatePaused {
			t.Fatalf("翻倍后应拒绝：%+v", decision)
		}
		expect(t, harness, "有试探过载、其余试探到兜底上限仍没有结论", 1)
	})
	t.Run("最后一张没有证据", func(t *testing.T) {
		harness, tickets := setup(t, 3)
		harness.gate.ProbeInconclusive(tickets[1], "请求已取消")
		if events := harness.takeEvents(); len(events) != 0 {
			t.Fatalf("还有票在途时不应翻倍：%+v", events)
		}
		harness.gate.ProbeInconclusive(tickets[2], "请求已取消")
		expect(t, harness, "有试探过载、其余试探结束而没有成功", 1)
	})
	t.Run("最后一张失败", func(t *testing.T) {
		harness, tickets := setup(t, 2)
		harness.gate.ProbeFailed(tickets[1])
		expect(t, harness, "", 2)
	})
}

// TestProbeGateQuotaSingleTicket 额度试探的闸门参数不设 maxProbes（QUOTA_PROBE_LIMIT 再大也是）：同时在途只有 1 张票，第一张在途时到期后的
// 其余请求被拒绝（建议 retryHint 后重试），每一轮都只发一张
func TestProbeGateQuotaSingleTicket(t *testing.T) {
	clock := newFakeClock(gateTestStart)
	guard := newQuotaProbeGuard(nil)
	guard.now = clock.Now
	guard.setLimit(3)
	params := guard.gateParams()
	if params.base <= 0 || gateProbeCap(params) != 1 {
		t.Fatalf("额度试探的闸门应开着、同时只发 1 张票：%+v（上限 %d）", params, gateProbeCap(params))
	}
	// 键没有学习期记录：闸门事件不改动额度试探的记录，只看闸门本身
	gate := guard.gate
	key := quotaProbeKeyA
	if _, ok := gate.Trip(key, 0); !ok {
		t.Fatal("应进入暂停")
	}
	for round := range 2 {
		entry := gateEntryCopy(gate, key)
		clock.Set(entry.until)
		first := gate.AdmitAny([]gateKey{key})
		if !first.pass || first.ticket == nil {
			t.Fatalf("第 %d 轮：到期后的第一个请求应领到试探票：%+v", round+1, first)
		}
		for range 2 {
			rejected := gate.AdmitAny([]gateKey{key})
			if rejected.pass || rejected.ticket != nil || rejected.state != gateProbing ||
				!rejected.until.Equal(clock.Now().Add(guard.params.retryHint)) {
				t.Fatalf("第 %d 轮：第一张票在途时其余请求应被拒绝：%+v", round+1, rejected)
			}
			clock.Advance(time.Minute)
		}
		if _, ok := gate.ProbeFailed(first.ticket); !ok {
			t.Fatalf("第 %d 轮：试探失败应认", round+1)
		}
	}
	if status := gate.Snapshot(); len(status) != 1 || status[0].probes != 2 || status[0].level != 2 {
		t.Fatalf("两轮各发一张票、翻倍两次：%+v", status)
	}
}

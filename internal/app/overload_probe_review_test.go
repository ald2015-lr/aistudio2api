package app

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 试探提前判定的复查（第一轮）在判定层与请求运行层的测试：撤回的时机（acceptEnd、acceptCarry、beginAttempt）、刹车设置改过、
// 真实的成功与提前判定、撤回的竞态、兜底时刻的边界、撤回与窗口再次成立的先后、多张票的运行日志全文与撤回行不受限频。全部用假时钟
// （newOverloadHarness）；竞态用闸门的时钟（probeGate.now 只在持有闸门的锁时调用）做钩子，让另一个请求的成功（或刹车设置的两次保存）
// 确定地落在要测的窗口里

// probeReviewNotes 记下一个运行的请求时间线（来源、级别、内容）
type probeReviewNotes struct {
	lines []string
}

func (notes *probeReviewNotes) add(source string, level string, message string) {
	notes.lines = append(notes.lines, source+" "+level+" "+message)
}

// warnings 返回 WARN 级别的时间线
func (notes *probeReviewNotes) warnings() []string {
	var lines []string
	for _, line := range notes.lines {
		if strings.HasPrefix(line, "service WARN ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// probeReviewAccept 让 Pro 分区的键在 level 级刹车、暂停到期，admit 一个试探（请求 req-probe）；认领后 queue 才同步发出（上游接下），
// 再过 probeAcceptGrace 按提前判定成功解除。返回试探、它的请求时间线与这期间的运行日志（不含刹车成立那一行）
func probeReviewAccept(t *testing.T, harness *overloadTestHarness, level int, queue time.Duration) (*overloadRun, *probeReviewNotes, []string) {
	t.Helper()
	guard := harness.guard
	pro := aistudio.PoolScopePro
	guard.gate.Trip(overloadTestKey(pro), level)
	harness.clock.Advance(guard.gateParams().base << level)
	harness.takeLogs()
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	if !probe.isProbe() {
		t.Fatal("暂停到期后应领到试探票")
	}
	notes := &probeReviewNotes{}
	probe.progress = notes.add
	harness.clock.Advance(queue)
	grace := probe.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
	harness.clock.Advance(grace.wait)
	grace.fire()
	if !probe.acceptOpen || harness.state(pro) != overloadNormal {
		t.Fatal("应提前判定成功")
	}
	return probe, notes, harness.takeLogs()
}

// probeReviewSuccesses 返回键在按结束时刻的窗口里记下的成功样本数
func probeReviewSuccesses(guard *overloadGuard, gk gateKey) int {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	successes := 0
	if key := guard.keys[gk]; key != nil {
		for _, slot := range key.ends {
			successes += slot.successes
		}
	}
	return successes
}

// probeReviewMarker 返回键的撤回记录（提前判定成功的票号；没有记录或没有键时为 0）
func probeReviewMarker(guard *overloadGuard, gk gateKey) uint64 {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if key := guard.keys[gk]; key != nil {
		return key.accepted
	}
	return 0
}

// probeReviewLevel 返回键在刹车中的级别（不在刹车中为 -1）
func probeReviewLevel(guard *overloadGuard, gk gateKey) int {
	for _, status := range guard.gate.Snapshot() {
		if status.key == gk {
			return status.level
		}
	}
	return -1
}

// probeReviewHook 把另一个请求（req-other）在 partition 的成功插进闸门的锁内：armed 时闸门下一次读时钟（持有闸门的锁）起一个协程调用
// observeSuccess，等它在 guard.mu 内记下这次成功（样本已加）再继续；它随后的 Succeeded 等闸门的锁放开（闸门没有键在刹车中时直接返回）。
// 刹车设置的两次保存也用它（见 hookProbeReviewSettings）。timedOut 为防挂死的上限到了、没等到就放闸门继续了（wait 判失败），escalate 为
// 触发时读时钟的是 probeGate.Escalate
type probeReviewHook struct {
	armed    atomic.Bool
	fired    atomic.Bool
	timedOut atomic.Bool
	escalate atomic.Bool
	done     chan struct{}
}

// probeReviewInEscalate 判断钩子（闸门的时钟）是在 probeGate.Escalate 里被调用的：跳过这里与钩子自己，看调用钩子的那一层
func probeReviewInEscalate() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for {
		frame, more := frames.Next()
		if !strings.Contains(frame.Function, "probeReviewInEscalate") && !strings.Contains(frame.Function, "hookProbeReview") {
			return strings.HasSuffix(frame.Function, ".(*probeGate).Escalate")
		}
		if !more {
			return false
		}
	}
}

func hookProbeReviewSuccess(harness *overloadTestHarness, partition aistudio.PoolScope) *probeReviewHook {
	guard := harness.guard
	gk := overloadTestKey(partition)
	hook := &probeReviewHook{done: make(chan struct{})}
	inner := guard.gate.now
	guard.gate.now = func() time.Time {
		if hook.armed.CompareAndSwap(true, false) {
			hook.fired.Store(true)
			hook.escalate.Store(probeReviewInEscalate())
			before := probeReviewSuccesses(guard, gk)
			go func() {
				defer close(hook.done)
				guard.observeSuccess(partition, overloadTestModel, "ov-002@example.com", "req-other", harness.clock.Now(), overloadOriginInflight)
			}()
			// 样本记下之后才放闸门继续；真实时钟的上限只防挂死（到了记下 timedOut，wait 判失败，不让测试按没插进去的成功往下走）
			for limit := time.Now().Add(10 * time.Second); probeReviewSuccesses(guard, gk) == before; runtime.Gosched() {
				if !time.Now().Before(limit) {
					hook.timedOut.Store(true)
					break
				}
			}
		}
		return inner()
	}
	return hook
}

// hookProbeReviewSettings 让刹车设置的两次保存（OVERLOAD_PAUSE 改为 0 再改回 pause：闸门 ClearAll、clears 递增）落在撤回在 guard.mu 内的
// 核对之后、Escalate 改变任何东西之前：armed 时闸门下一次读时钟（Escalate 持有闸门的锁，这之前只读过参数）先放开闸门的锁（ClearAll 要取它），
// 做完两次保存再取回，等于两次保存都在 Escalate 取锁之前做完（两次保存前后的参数相同）
func hookProbeReviewSettings(harness *overloadTestHarness, retry int, pause time.Duration) *probeReviewHook {
	guard := harness.guard
	hook := &probeReviewHook{done: make(chan struct{})}
	inner := guard.gate.now
	guard.gate.now = func() time.Time {
		if hook.armed.CompareAndSwap(true, false) {
			hook.fired.Store(true)
			hook.escalate.Store(probeReviewInEscalate())
			guard.gate.mu.Unlock()
			guard.setSettings(retry, 0)
			guard.setSettings(retry, pause)
			guard.gate.mu.Lock()
			close(hook.done)
		}
		return inner()
	}
	return hook
}

// wait 等插进去的成功做完（Succeeded 已返回；两次保存的钩子为两次保存已做完）
func (hook *probeReviewHook) wait(t *testing.T) {
	t.Helper()
	if !hook.fired.Load() {
		t.Fatal("钩子没有触发")
	}
	if hook.timedOut.Load() {
		t.Fatal("插进去的成功 10 秒内没有记下：钩子没等到就放闸门继续了")
	}
	select {
	case <-hook.done:
	case <-time.After(10 * time.Second):
		t.Fatal("插进去的成功没有做完")
	}
}

// 提前判定成功的那次尝试以别的错误结束（acceptEnd(false)，判定没有被证实）：本请求之后在别的分区的过载、成功都不是这张票的证据；之后在票所属
// 分区的第一个过载按撤回处理（时间线写明是之后的过载）、只撤回一次；第一个成功清掉它，按试探成功解除、另记一个样本，之后的过载不再撤回
func TestOverloadProbeReviewCarry(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	t.Run("之后的过载", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(time.Second)
		probe.acceptEnd(false)
		if probe.acceptOpen || !probe.acceptCarry {
			t.Fatal("以别的错误结束应留给之后")
		}
		probe.overloaded(aistudio.PoolScopeUltra, "ov-009@example.com", harness.clock.Now(), overloadRPC())
		if !probe.acceptCarry || probe.probeFailed || guard.gate.State(key) != gateNormal ||
			len(logsContaining(harness.takeLogs(), "提前判定有误")) != 0 || len(notes.warnings()) != 0 {
			t.Fatal("别的分区的过载不撤回")
		}
		harness.clock.Advance(2 * time.Second)
		probe.overloaded(pro, "ov-002@example.com", harness.clock.Now().Add(-time.Second), overloadRPC())
		logs := harness.takeLogs()
		misjudged := "WARN 模型过载试探提前判定有误 | 分区=Pro | 模型=" + overloadTestModel + " | 接下后=8s | 处理=重新暂停（级别 1） | 请求=req-probe"
		note := "service WARN 提前判定成功的试探没有收到首个事件就结束，本请求随后又过载（上游接下后 8s）| 处理=重新暂停（级别 1）"
		if probe.acceptCarry || !probe.probeFailed || guard.gate.State(key) != gatePaused || probeReviewLevel(guard, key) != 1 ||
			!slices.Contains(logs, misjudged) || !slices.Equal(notes.warnings(), []string{note}) {
			t.Fatalf("票所属分区的过载应撤回：日志=%q 时间线=%q", logs, notes.lines)
		}
		harness.clock.Advance(time.Second)
		probe.overloaded(pro, "ov-003@example.com", harness.clock.Now(), overloadRPC())
		if len(logsContaining(harness.takeLogs(), "提前判定有误")) != 0 || len(notes.warnings()) != 1 {
			t.Fatal("只撤回一次")
		}
	})
	t.Run("之后的成功", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 0, 0)
		probe.acceptEnd(false)
		probe.succeeded(aistudio.PoolScopeUltra, "ov-009@example.com", harness.clock.Now())
		if !probe.acceptCarry || probeReviewMarker(guard, key) != probe.ticket.id {
			t.Fatal("别的分区的成功不是这张票的证据")
		}
		// 窗口按沿用的级别再次成立：这张票第一个真实的成功证据按试探成功解除，另记一个样本（那次发送的样本已在提前判定时记过）
		guard.gate.Trip(key, 0)
		harness.takeLogs()
		probe.succeeded(pro, "ov-002@example.com", harness.clock.Now())
		logs := harness.takeLogs()
		if probe.acceptCarry || probe.acceptOpen || guard.gate.State(key) != gateNormal || probeReviewSuccesses(guard, key) != 2 ||
			probeReviewMarker(guard, key) != 0 || len(logsContaining(logs, "模型过载暂停解除 | 分区=Pro | 模型="+overloadTestModel+" | 原因=试探成功 |")) != 1 {
			t.Fatalf("成功应清掉留给之后的判定：样本 %d 日志=%q", probeReviewSuccesses(guard, key), logs)
		}
		probe.overloaded(pro, "ov-003@example.com", harness.clock.Now(), overloadRPC())
		if probe.probeFailed || len(logsContaining(harness.takeLogs(), "提前判定有误")) != 0 || len(notes.warnings()) != 0 {
			t.Fatal("成功之后的过载不再撤回")
		}
	})
}

// beginAttempt：上一次尝试提前判定成功之后既没有收到首个事件、也没有走到计入过载的地方就结束了，转为留给之后（acceptCarry）；之后的成功
// 不按确认（另记样本）、之后在票所属分区的过载按之后的过载撤回。不是提前判定的运行与 nil 不变
func TestOverloadProbeReviewBeginAttempt(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	t.Run("之后的成功", func(t *testing.T) {
		var nilRun *overloadRun
		nilRun.beginAttempt()
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		plain := guard.admit(pro, overloadTestModel, "req-plain", false)
		plain.beginAttempt()
		if plain.acceptOpen || plain.acceptCarry {
			t.Fatal("不是提前判定的运行不变")
		}
		probe, _, _ := probeReviewAccept(t, harness, 0, 0)
		probe.beginAttempt()
		probe.beginAttempt()
		if probe.acceptOpen || !probe.acceptCarry {
			t.Fatalf("应转为留给之后：open=%v carry=%v", probe.acceptOpen, probe.acceptCarry)
		}
		guard.gate.Trip(key, 0)
		harness.takeLogs()
		probe.succeeded(pro, "ov-002@example.com", harness.clock.Now())
		if probe.acceptCarry || probeReviewSuccesses(guard, key) != 2 || guard.gate.State(key) != gateNormal ||
			len(logsContaining(harness.takeLogs(), "原因=试探成功")) != 1 {
			t.Fatalf("下一次尝试的成功不是确认：样本 %d", probeReviewSuccesses(guard, key))
		}
	})
	t.Run("之后的过载", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(time.Second)
		probe.beginAttempt()
		harness.clock.Advance(2 * time.Second)
		// 与 runtime.go 相同的先后：计入这次过载之前 acceptEnd，再 overloadedFrom
		probe.acceptEnd(true)
		probe.overloaded(pro, "ov-002@example.com", harness.clock.Now().Add(-time.Second), overloadRPC())
		note := "service WARN 提前判定成功的试探没有收到首个事件就结束，本请求随后又过载（上游接下后 8s）| 处理=重新暂停（级别 1）"
		if guard.gate.State(key) != gatePaused || !probe.probeFailed || probe.acceptCarry || !slices.Equal(notes.warnings(), []string{note}) {
			t.Fatalf("之后的过载应按之后的过载撤回：时间线=%q", notes.lines)
		}
	})
}

// 刹车设置改过（OVERLOAD_PAUSE 改为 0，闸门 ClearAll 清掉级别）之后不撤回：只关刹车再改回（窗口保留）、两项都关再改回（窗口清空，关闭时
// 不处理也不写）；提前判定读到的次数与 ClearAll 时相同（它的解除先于 ClearAll）时同样不撤回，次数在 ClearAll 之后才递增；提前判定先读次数
// 再解除（改动落在解除的通知里时读到的是改动之前的）；两次保存落在撤回的核对与闸门之间时由闸门锁内的核对挡下。不清掉级别的改动（只改
// OVERLOAD_RETRY、OVERLOAD_PAUSE 改为别的非 0 值）照常撤回
func TestOverloadProbeReviewSettingsChanged(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	misjudged := "WARN 模型过载试探提前判定有误 | 分区=Pro | 模型=" + overloadTestModel + " | 接下后=8s | 处理=不处理（刹车设置改过） | 请求=req-probe"
	t.Run("只关刹车再改回", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 2, 0)
		harness.clock.Advance(time.Second)
		guard.setSettings(1, 0)
		guard.setSettings(1, 15*time.Second)
		if _, _, ok := guard.gate.LastRelease(key); ok || probeReviewMarker(guard, key) != probe.ticket.id {
			t.Fatal("前提：ClearAll 清掉级别，窗口与撤回记录保留")
		}
		harness.clock.Advance(2 * time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		note := "service WARN 提前判定成功的试探随后过载（上游接下后 8s）| 处理=不处理（刹车设置改过）"
		if guard.gate.State(key) != gateNormal || probe.probeFailed || !slices.Equal(logs, []string{misjudged}) ||
			!slices.Equal(notes.warnings(), []string{note}) {
			t.Fatalf("刹车设置改过不撤回：日志=%q 时间线=%q", logs, notes.lines)
		}
	})
	t.Run("两项都关再改回", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 2, 0)
		harness.clock.Advance(time.Second)
		guard.setSettings(0, 0)
		if outcome, paused := guard.retractAccepted(probe.ticket, "req-probe", 8*time.Second, probe.acceptClears); outcome != "" || paused {
			t.Fatalf("关闭时不处理：%q %v", outcome, paused)
		}
		probe.acceptEnd(true)
		if probe.probeFailed || len(notes.warnings()) != 0 || len(harness.takeLogs()) != 0 {
			t.Fatal("关闭时不写")
		}
		guard.setSettings(1, 15*time.Second)
		harness.clock.Advance(2 * time.Second)
		outcome, paused := guard.retractAccepted(probe.ticket, "req-probe", 8*time.Second, probe.acceptClears)
		if logs := harness.takeLogs(); outcome != "不处理（刹车设置改过）" || paused || guard.gate.State(key) != gateNormal ||
			!slices.Equal(logs, []string{misjudged}) {
			t.Fatalf("再开启后不撤回：%q %v 日志=%q", outcome, paused, logs)
		}
	})
	t.Run("ClearAll 时还没有递增", func(t *testing.T) {
		// 提前判定读次数恰在 ClearAll 取闸门的锁之前、它的解除先取到锁：读到的就是 ClearAll 持锁时的次数。用闸门的时钟（ClearAll 持锁时读）取它
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, _, _ := probeReviewAccept(t, harness, 2, 0)
		var seen []uint64
		inner := guard.gate.now
		guard.gate.now = func() time.Time {
			seen = append(seen, guard.clears.Load())
			return inner()
		}
		guard.setSettings(1, 0)
		guard.gate.now = inner
		guard.setSettings(1, 15*time.Second)
		if len(seen) != 1 {
			t.Fatalf("ClearAll 应读一次时钟：%v", seen)
		}
		harness.clock.Advance(3 * time.Second)
		outcome, paused := guard.retractAccepted(probe.ticket, "req-probe", 8*time.Second, seen[0])
		if outcome != "不处理（刹车设置改过）" || paused || guard.gate.State(key) != gateNormal {
			t.Fatalf("ClearAll 之后才递增：%q %v（ClearAll 时 %d，现在 %d）", outcome, paused, seen[0], guard.clears.Load())
		}
	})
	t.Run("解除的通知里改为 0 再改回", func(t *testing.T) {
		// 提前判定的解除写解除行（闸门的通知）期间两次保存：提前判定在解除之前读的次数，撤回时次数不同，不按清掉之前的级别 +1 暂停
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		guard.gate.Trip(key, 2)
		harness.clock.Advance(guard.gateParams().base << 2)
		probe := guard.admit(pro, overloadTestModel, "req-probe", false)
		notes := &probeReviewNotes{}
		probe.progress = notes.add
		inner := guard.gate.notify
		changed := 0
		guard.gate.notify = func(events []gateEvent) {
			inner(events)
			if changed == 0 && len(events) > 0 && events[0].kind == gateReleased && strings.Contains(events[0].why, "提前判定") {
				changed++
				guard.setSettings(1, 0)
				guard.setSettings(1, 15*time.Second)
			}
		}
		grace := probe.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
		harness.clock.Advance(grace.wait)
		grace.fire()
		if changed != 1 || !probe.acceptOpen || probeReviewMarker(guard, key) != probe.ticket.id {
			t.Fatal("前提：提前判定成功、解除的通知里两次保存")
		}
		if _, _, ok := guard.gate.LastRelease(key); ok {
			t.Fatal("前提：ClearAll 清掉级别")
		}
		if probe.acceptClears == guard.clears.Load() {
			t.Errorf("提前判定应在解除之前读次数：读到 %d，现在 %d", probe.acceptClears, guard.clears.Load())
		}
		harness.takeLogs()
		harness.clock.Advance(3 * time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		note := "service WARN 提前判定成功的试探随后过载（上游接下后 8s）| 处理=不处理（刹车设置改过）"
		if guard.gate.State(key) != gateNormal || probe.probeFailed || !slices.Equal(logs, []string{misjudged}) ||
			!slices.Equal(notes.warnings(), []string{note}) {
			t.Fatalf("解除之后改过设置不撤回：日志=%q 时间线=%q", logs, notes.lines)
		}
	})
	t.Run("不清掉级别的改动", func(t *testing.T) {
		// 只改 OVERLOAD_RETRY、把 OVERLOAD_PAUSE 改为别的非 0 值：不 ClearAll，次数不变，照常撤回（级别 1 按新的起始暂停 20s）
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 0, 0)
		clears := guard.clears.Load()
		guard.setSettings(2, 15*time.Second)
		guard.setSettings(2, 20*time.Second)
		if _, _, ok := guard.gate.LastRelease(key); !ok || probeReviewMarker(guard, key) != probe.ticket.id {
			t.Fatal("前提：没有 ClearAll，级别与撤回记录保留")
		}
		if guard.clears.Load() != clears {
			t.Errorf("不清掉级别的改动不应让次数递增：%d → %d", clears, guard.clears.Load())
		}
		harness.takeLogs()
		harness.clock.Advance(3 * time.Second)
		now := harness.clock.Now()
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		head := " | 分区=Pro | 模型=" + overloadTestModel
		want := []string{
			"WARN 模型过载，暂停新请求" + head + " | 试探提前判定有误（上游接下后 8s 报过载） | 级别=1（暂停 40s）| 恢复=" + overloadClockText(now.Add(40*time.Second)),
			"WARN 模型过载试探提前判定有误" + head + " | 接下后=8s | 处理=重新暂停（级别 1） | 请求=req-probe",
		}
		if guard.gate.State(key) != gatePaused || !probe.probeFailed || probeReviewLevel(guard, key) != 1 || !slices.Equal(logs, want) ||
			!slices.Equal(notes.warnings(), []string{"service WARN 提前判定成功的试探随后过载（上游接下后 8s）| 处理=重新暂停（级别 1）"}) {
			t.Fatalf("不清掉级别的改动照常撤回：日志=%q\n应为=%q\n时间线=%q", logs, want, notes.lines)
		}
	})
	t.Run("撤回的核对之后、闸门改变之前两次保存", func(t *testing.T) {
		// 撤回已在 guard.mu 内核对过（次数相同、记录仍在、记录已清掉），两次保存（改为 0 再改回）在闸门改变之前做完：闸门锁内的核对（still）
		// 看到次数不同，不暂停，处理写刹车设置改过（不写之后已有请求成功），不按试探失败记
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 2, 0)
		harness.takeLogs()
		harness.clock.Advance(3 * time.Second)
		hook := hookProbeReviewSettings(harness, 1, 15*time.Second)
		hook.armed.Store(true)
		probe.acceptEnd(true)
		hook.wait(t)
		if !hook.escalate.Load() {
			t.Fatal("前提：两次保存应落在 Escalate 里（撤回在 guard.mu 内的核对之后）")
		}
		if _, _, ok := guard.gate.LastRelease(key); ok || probe.acceptClears == guard.clears.Load() || probeReviewMarker(guard, key) != 0 {
			t.Fatalf("前提：ClearAll 清掉级别、次数递增（%d → %d）、撤回记录已由核对清掉", probe.acceptClears, guard.clears.Load())
		}
		logs := harness.takeLogs()
		note := "service WARN 提前判定成功的试探随后过载（上游接下后 8s）| 处理=不处理（刹车设置改过）"
		if guard.gate.State(key) != gateNormal || probe.probeFailed || guard.gate.engaged.Load() || len(guard.gate.Snapshot()) != 0 ||
			!slices.Equal(logs, []string{misjudged}) || !slices.Equal(notes.warnings(), []string{note}) {
			t.Fatalf("闸门改变之前改过设置不暂停：日志=%q 时间线=%q", logs, notes.lines)
		}
	})
}

// 真实的成功与提前判定、撤回的竞态（另一个请求的成功确定地插进窗口，见 probeReviewHook）：成功之后不撤回，撤回是升级已再次成立的一段时
// 同样；同一键有更新的提前判定之后，旧的那次随后过载不撤回（记录是新的那次的）
func TestOverloadProbeReviewSuccessRaces(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	t.Run("计时开始之后、提前判定之前", func(t *testing.T) {
		// 5s 到时，闸门在锁内解除之前，另一个请求的成功已在 guard.mu 内记下、它的 Succeeded 还在等闸门的锁（随后对已解除的键不起作用）：
		// 提前判定照常解除、记样本，但不记撤回用的记录；之后那次发送过载不撤回
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		guard.gate.Trip(key, 1)
		harness.clock.Advance(guard.gateParams().base << 1)
		probe := guard.admit(pro, overloadTestModel, "req-probe", false)
		grace := probe.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
		harness.clock.Advance(grace.wait)
		hook := hookProbeReviewSuccess(harness, pro)
		hook.armed.Store(true)
		grace.fire()
		hook.wait(t)
		if !probe.acceptOpen || guard.gate.State(key) != gateNormal || probeReviewMarker(guard, key) != 0 || probeReviewSuccesses(guard, key) != 2 {
			t.Fatalf("应解除、记样本，不记撤回记录：open=%v 记录=%d 样本=%d", probe.acceptOpen, probeReviewMarker(guard, key), probeReviewSuccesses(guard, key))
		}
		harness.takeLogs()
		harness.clock.Advance(3 * time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		if guard.gate.State(key) != gateNormal || probe.probeFailed || len(logsContaining(logs, "处理=不处理（之后已有请求成功）")) != 1 ||
			len(logsContaining(logs, "模型过载，暂停新请求")) != 0 {
			t.Fatalf("之后已有真实的成功不撤回：%q", logs)
		}
	})
	t.Run("提前判定解除之后", func(t *testing.T) {
		// 复查时的反例（TestZZAcceptMarkerRace）：解除的通知（写解除行）期间另一个请求收到首个事件。撤回记录已与解除一起在闸门的锁内记下，
		// 这个成功清掉它
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		guard.gate.Trip(key, 1)
		harness.clock.Advance(guard.gateParams().base << 1)
		probe := guard.admit(pro, overloadTestModel, "req-probe", false)
		inner := guard.gate.notify
		fired := 0
		guard.gate.notify = func(events []gateEvent) {
			inner(events)
			for _, event := range events {
				if event.kind == gateReleased && strings.Contains(event.why, "提前判定") {
					fired++
					guard.observeSuccess(pro, overloadTestModel, "ov-002@example.com", "req-other", harness.clock.Now(), overloadOriginInflight)
				}
			}
		}
		grace := probe.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
		harness.clock.Advance(grace.wait)
		grace.fire()
		if fired != 1 || probeReviewMarker(guard, key) != 0 {
			t.Fatalf("通知里的成功应清掉撤回记录：%d %d", fired, probeReviewMarker(guard, key))
		}
		harness.clock.Advance(3 * time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		if guard.gate.State(key) != gateNormal || probe.probeFailed || len(logsContaining(logs, "处理=不处理（之后已有请求成功）")) != 1 {
			t.Fatalf("之后已有真实的成功不撤回：%q", logs)
		}
	})
	t.Run("解除与撤回记录不可分", func(t *testing.T) {
		// 撤回记录与解除在闸门的锁内一起记下：解除的通知期间这个键又进入新的一段、另一个试探提前判定成功，留下的是新的那次的记录（它随后
		// 过载照常撤回），旧的那次不会在之后把它盖掉
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		guard.gate.Trip(key, 0)
		harness.clock.Advance(guard.gateParams().base)
		first := guard.admit(pro, overloadTestModel, "req-first", false)
		firstGrace := first.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
		harness.clock.Advance(firstGrace.wait)
		var second *overloadRun
		inner := guard.gate.notify
		guard.gate.notify = func(events []gateEvent) {
			inner(events)
			if second != nil || len(events) == 0 || events[0].kind != gateReleased {
				return
			}
			guard.gate.Trip(key, 0)
			harness.clock.Advance(guard.gateParams().base)
			second = guard.admit(pro, overloadTestModel, "req-probe", false)
			grace := second.acceptGrace(pro, "ov-002@example.com", harness.clock.Now(), true)
			harness.clock.Advance(grace.wait)
			grace.fire()
		}
		firstGrace.fire()
		if second == nil || !first.acceptOpen || !second.acceptOpen || probeReviewMarker(guard, key) != second.ticket.id {
			t.Fatalf("应留下新的那次的记录：%d", probeReviewMarker(guard, key))
		}
		harness.takeLogs()
		harness.clock.Advance(3 * time.Second)
		// 旧的那次先过载：记录不是它的，不处理，也不清掉新的那次的记录
		first.acceptEnd(true)
		if logs := harness.takeLogs(); guard.gate.State(key) != gateNormal || first.probeFailed ||
			!slices.Equal(logs, []string{"WARN 模型过载试探提前判定有误 | 分区=Pro | 模型=" + overloadTestModel +
				" | 接下后=28s | 处理=不处理（之后已有请求成功） | 请求=req-first"}) || probeReviewMarker(guard, key) != second.ticket.id {
			t.Fatalf("旧的那次随后过载不撤回：%q（记录 %d）", logs, probeReviewMarker(guard, key))
		}
		second.acceptEnd(true)
		if logs := harness.takeLogs(); guard.gate.State(key) != gatePaused || len(logsContaining(logs, "处理=重新暂停（级别 1） | 请求=req-probe")) != 1 {
			t.Fatalf("新的那次随后过载应撤回：%q", logs)
		}
	})
	t.Run("更新的提前判定之后旧的那次过载", func(t *testing.T) {
		// 第一次提前判定解除之后这个键又进入新的一段，另一个试探提前判定成功、盖掉记录：第一次的那次发送随后过载不撤回（不按新的那次的
		// 级别与兜底时刻暂停）
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		first, notes, _ := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(time.Second)
		guard.gate.Trip(key, 0)
		harness.clock.Advance(guard.gateParams().base)
		second := guard.admit(pro, overloadTestModel, "req-second", false)
		grace := second.acceptGrace(pro, "ov-002@example.com", harness.clock.Now(), true)
		harness.clock.Advance(grace.wait)
		grace.fire()
		if !second.acceptOpen || probeReviewMarker(guard, key) != second.ticket.id {
			t.Fatalf("前提：记录是新的那次的：%d", probeReviewMarker(guard, key))
		}
		harness.takeLogs()
		first.acceptEnd(true)
		logs := harness.takeLogs()
		misjudged := "WARN 模型过载试探提前判定有误 | 分区=Pro | 模型=" + overloadTestModel + " | 接下后=26s | 处理=不处理（之后已有请求成功） | 请求=req-probe"
		if guard.gate.State(key) != gateNormal || first.probeFailed || !slices.Equal(logs, []string{misjudged}) ||
			!slices.Equal(notes.warnings(), []string{"service WARN 提前判定成功的试探随后过载（上游接下后 26s）| 处理=不处理（之后已有请求成功）"}) ||
			probeReviewMarker(guard, key) != second.ticket.id {
			t.Fatalf("旧的那次随后过载不撤回：日志=%q 时间线=%q", logs, notes.lines)
		}
	})
	t.Run("再次成立之后撤回、闸门升级之前", func(t *testing.T) {
		// 提前判定解除之后窗口按沿用的级别 0 再次成立，撤回要把这一段升到级别 1；撤回已在 guard.mu 内读过记录，闸门升级之前另一个请求的成功
		// 在 guard.mu 内记下：闸门锁内的核对（升级也核对）返回假，不升级、不按试探失败记；那次成功的 Succeeded 随后解除这一段，级别仍为 0
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, notes, _ := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(time.Second)
		guard.gate.Trip(key, 0)
		harness.takeLogs()
		harness.clock.Advance(2 * time.Second)
		hook := hookProbeReviewSuccess(harness, pro)
		hook.armed.Store(true)
		probe.acceptEnd(true)
		hook.wait(t)
		if !hook.escalate.Load() {
			t.Fatal("前提：成功应插在 Escalate 里（撤回读过记录之后）")
		}
		logs := harness.takeLogs()
		misjudged := "WARN 模型过载试探提前判定有误 | 分区=Pro | 模型=" + overloadTestModel + " | 接下后=8s | 处理=不处理（之后已有请求成功） | 请求=req-probe"
		if probe.probeFailed || guard.gate.State(key) != gateNormal || len(logsContaining(logs, misjudged)) != 1 ||
			len(logsContaining(logs, "暂停延长")) != 0 || len(logsContaining(logs, "模型过载暂停解除 | 分区=Pro | 模型="+overloadTestModel+" | 原因=进行中的请求成功 |")) != 1 ||
			!slices.Equal(notes.warnings(), []string{"service WARN 提前判定成功的试探随后过载（上游接下后 8s）| 处理=不处理（之后已有请求成功）"}) {
			t.Fatalf("闸门升级之前已有真实的成功不升级：日志=%q 时间线=%q", logs, notes.lines)
		}
		if level, _, ok := guard.gate.LastRelease(key); !ok || level != 0 {
			t.Fatalf("那次成功按沿用的级别 0 解除：%d %v", level, ok)
		}
	})
	for _, engaged := range []bool{false, true} {
		// 撤回已在 guard.mu 内读过记录（记录仍在），闸门升级之前另一个请求的成功在 guard.mu 内记下：闸门锁内的核对（still）返回假，不暂停。
		// engaged 为另一个分区的键在刹车中：插进去的成功的 Succeeded 等闸门的锁、在 Escalate 之后才做；否则它直接返回
		t.Run(map[bool]string{false: "撤回读过记录之后、闸门升级之前", true: "撤回读过记录之后、闸门升级之前（Succeeded 在升级之后）"}[engaged], func(t *testing.T) {
			harness := newOverloadHarness(t, params, 1, 15*time.Second)
			guard := harness.guard
			probe, notes, _ := probeReviewAccept(t, harness, 0, 0)
			if engaged {
				guard.gate.Trip(overloadTestKey(aistudio.PoolScopeUltra), 0)
			}
			harness.takeLogs()
			harness.clock.Advance(3 * time.Second)
			hook := hookProbeReviewSuccess(harness, pro)
			hook.armed.Store(true)
			probe.acceptEnd(true)
			hook.wait(t)
			if !hook.escalate.Load() {
				t.Fatal("前提：成功应插在 Escalate 里（撤回读过记录之后）")
			}
			logs := harness.takeLogs()
			misjudged := "WARN 模型过载试探提前判定有误 | 分区=Pro | 模型=" + overloadTestModel + " | 接下后=8s | 处理=不处理（之后已有请求成功） | 请求=req-probe"
			if guard.gate.State(key) != gateNormal || probe.probeFailed || !slices.Equal(logs, []string{misjudged}) ||
				!slices.Equal(notes.warnings(), []string{"service WARN 提前判定成功的试探随后过载（上游接下后 8s）| 处理=不处理（之后已有请求成功）"}) {
				t.Fatalf("闸门升级之前已有真实的成功不暂停：日志=%q 时间线=%q", logs, notes.lines)
			}
		})
	}
}

// 计时开始之前的真实成功不算（核对的是计时开始以来的次数）：之后的撤回照常
func TestOverloadProbeReviewEarlierSuccess(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	guard.observeSuccess(pro, overloadTestModel, "ov-005@example.com", "req-before", harness.clock.Now(), overloadOriginInflight)
	probe, _, _ := probeReviewAccept(t, harness, 0, 0)
	if probeReviewMarker(guard, key) != probe.ticket.id {
		t.Fatal("计时开始之前的成功不影响撤回记录")
	}
	harness.clock.Advance(3 * time.Second)
	probe.acceptEnd(true)
	if guard.gate.State(key) != gatePaused || !probe.probeFailed || len(logsContaining(harness.takeLogs(), "处理=重新暂停（级别 1）")) != 1 {
		t.Fatal("应撤回")
	}
}

// 撤回的兜底时刻为 max(暂停到期, 这一轮第一张票的认领)+30s，不从提前判定起算：认领后 7s 才同步发出、再 5s 提前判定，过载恰在认领后 30s
// 时不撤回（与旧规则兜底上限解除之后的过载相同），早 1ns 时撤回
func TestOverloadProbeReviewRetractDeadline(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	for _, tc := range []struct {
		name    string
		early   time.Duration
		outcome string
		state   gateState
	}{
		{"恰在兜底时刻", 0, "处理=不处理（已过兜底时刻）", gateNormal},
		{"兜底时刻之前 1ns", time.Nanosecond, "处理=重新暂停（级别 1）", gatePaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newOverloadHarness(t, params, 1, 15*time.Second)
			queue := 7 * time.Second
			probe, _, _ := probeReviewAccept(t, harness, 0, queue)
			// 认领到提前判定已过 queue+probeAcceptGrace
			harness.clock.Advance(params.probeHardCap - queue - params.probeAcceptGrace - tc.early)
			probe.acceptEnd(true)
			logs := harness.takeLogs()
			if state := harness.guard.gate.State(key); state != tc.state || len(logsContaining(logs, "接下后=23s | "+tc.outcome+" | ")) != 1 {
				t.Fatalf("状态 %d：%q", state, logs)
			}
		})
	}
}

// 窗口在提前判定解除之后仍满足再次成立的条件（约 60 次过载，6 个账号、6 个请求）：与 runtime.go 相同，先撤回（acceptEnd 或之后的过载
// 在计入之前）再计入这次过载，只写一行撤回进入的暂停（级别 L+1），窗口不先按沿用的级别成立、再升级
func TestOverloadProbeReviewRetractBeforeWindow(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	for _, carried := range []bool{false, true} {
		t.Run(map[bool]string{false: "那次发送过载", true: "之后的尝试过载"}[carried], func(t *testing.T) {
			harness := newOverloadHarness(t, params, 1, 15*time.Second)
			guard := harness.guard
			probe, _, _ := probeReviewAccept(t, harness, 0, 0)
			harness.clock.Advance(3 * time.Second)
			now := harness.clock.Now()
			guard.mu.Lock()
			window := guard.keyLocked(key, now)
			for index := range 60 {
				// 开始于 now−110s～now−71s（已成熟），结束于 now−50s～now−11s（按结束时刻的最近一分钟里）
				offset := 40 * time.Second * time.Duration(index) / 60
				window.add(&guard.params, now.Add(-110*time.Second+offset), now.Add(-50*time.Second+offset), true,
					fmt.Sprintf("ov-%03d@example.com", 100+index%6), fmt.Sprintf("req-w%d", index%6))
			}
			holds := window.condition(&guard.params, now, guard.params.lowerRetrip).holds
			guard.mu.Unlock()
			if !holds {
				t.Fatal("前提：窗口应已满足再次成立的条件")
			}
			if carried {
				probe.acceptEnd(false)
				probe.beginAttempt()
			}
			probe.acceptEnd(true)
			probe.overloaded(pro, "ov-002@example.com", now.Add(-time.Second), overloadRPC())
			logs := harness.takeLogs()
			trips := logsContaining(logs, "模型过载，暂停新请求")
			if len(trips) != 1 || !strings.Contains(trips[0], " | 试探提前判定有误（上游接下后 8s 报过载） | 级别=1（暂停 30s）| ") ||
				len(logsContaining(logs, "暂停延长")) != 0 || probeReviewLevel(guard, key) != 1 {
				t.Fatalf("只应有撤回进入的一段：%q", logs)
			}
		})
	}
}

// 撤回：已在最高级别时按最高级别重新暂停（处理写的级别与闸门相同）；窗口已按更高的级别再次成立时不处理，不按试探失败记（之后换号成功
// 按进行中的请求成功解除）
func TestOverloadProbeReviewRetractLevel(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	t.Run("最高级别", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, _, _ := probeReviewAccept(t, harness, params.maxLevel, 0)
		harness.clock.Advance(3 * time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		if guard.gate.State(key) != gatePaused || probeReviewLevel(guard, key) != 3 || !probe.probeFailed ||
			len(logsContaining(logs, "处理=重新暂停（级别 3） | ")) != 1 || len(logsContaining(logs, "报过载） | 级别=3（暂停 2m0s）|")) != 1 {
			t.Fatalf("级别 %d：%q", probeReviewLevel(guard, key), logs)
		}
	})
	t.Run("已在更高级别", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		guard := harness.guard
		probe, _, _ := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(time.Second)
		guard.gate.Trip(key, 2)
		harness.clock.Advance(2 * time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		if probe.probeFailed || guard.gate.State(key) != gatePaused || probeReviewLevel(guard, key) != 2 ||
			len(logsContaining(logs, "处理=不处理（已在级别 1 或以上） | ")) != 1 || len(logsContaining(logs, "原因=试探提前判定有误")) != 0 {
			t.Fatalf("已在级别 2 时不处理：%q", logs)
		}
		probe.succeeded(pro, "ov-002@example.com", harness.clock.Now())
		if logs := harness.takeLogs(); len(logsContaining(logs, "原因=进行中的请求成功")) != 1 {
			t.Fatalf("没有暂停，换号成功不是试探请求换号后成功：%q", logs)
		}
	})
}

// 默认的同键限频（10s）：提前判定的解除行刚写过，撤回进入或升级暂停的那一行不受限频，紧接着写在误判行之前、不带合并说明（窗口在这之前
// 再次成立、被限频推迟的那一行先补写在它前面）；之后没有要补写的行
func TestOverloadProbeReviewRetractLinesOrder(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	head := " | 分区=Pro | 模型=" + overloadTestModel
	released := "INFO 模型过载暂停解除" + head + " | 原因=试探提前判定成功（上游已接下，5s 内没有报过载） | 共暂停=20s | 试探=1 次 | 拒绝=0 个请求 | 级别=0"
	t.Run("进入", func(t *testing.T) {
		harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
		probe, _, accepted := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(3 * time.Second)
		now := harness.clock.Now()
		probe.acceptEnd(true)
		logs := append(accepted, harness.takeLogs()...)
		want := []string{
			released,
			"WARN 模型过载，暂停新请求" + head + " | 试探提前判定有误（上游接下后 8s 报过载） | 级别=1（暂停 30s）| 恢复=" + overloadClockText(now.Add(30*time.Second)),
			"WARN 模型过载试探提前判定有误" + head + " | 接下后=8s | 处理=重新暂停（级别 1） | 请求=req-probe",
		}
		if !slices.Equal(logs, want) {
			t.Fatalf("日志=%q\n应为=%q", logs, want)
		}
		harness.clock.Advance(defaultOverloadParams().logInterval)
		harness.guard.sweep()
		if logs := harness.takeLogs(); len(logs) != 0 {
			t.Fatalf("不应有补写：%q", logs)
		}
	})
	t.Run("升级", func(t *testing.T) {
		harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
		probe, _, accepted := probeReviewAccept(t, harness, 0, 0)
		harness.clock.Advance(time.Second)
		tripped := harness.clock.Now()
		harness.guard.gate.Trip(key, 0)
		harness.clock.Advance(2 * time.Second)
		now := harness.clock.Now()
		probe.acceptEnd(true)
		logs := append(accepted, harness.takeLogs()...)
		want := []string{
			released,
			"WARN 模型过载，暂停新请求" + head + " | 级别=0（暂停 15s）| 恢复=" + overloadClockText(tripped.Add(15*time.Second)) +
				" | 10 秒内合并 1 次变化（成立 1、延长 0、解除 0）",
			"WARN 模型过载试探失败，暂停延长" + head + " | 级别=1（暂停 30s）| 恢复=" + overloadClockText(now.Add(30*time.Second)) +
				" | 本段已拒绝=0 | 试探=0 | 原因=试探提前判定有误（上游接下后 8s 报过载）",
			"WARN 模型过载试探提前判定有误" + head + " | 接下后=8s | 处理=暂停升到级别 1 | 请求=req-probe",
		}
		if !slices.Equal(logs, want) {
			t.Fatalf("日志=%q\n应为=%q", logs, want)
		}
		harness.clock.Advance(defaultOverloadParams().logInterval)
		harness.guard.sweep()
		if logs := harness.takeLogs(); len(logs) != 0 {
			t.Fatalf("不应有补写：%q", logs)
		}
	})
}

// 多张试探票的运行日志全文：一段暂停里第一轮有试探过载、其余到兜底上限仍没有结论，按失败翻倍；第二轮有试探过载、其余请求结束而没有成功，
// 再翻倍；第三轮一张过载、一张提前判定成功即解除：试探次数为整段的 9 次，过载只写最后一轮的 1 次
func TestOverloadMultiProbeLines(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	head := " | 分区=Pro | 模型=" + overloadTestModel
	start := harness.clock.Now()
	guard.gate.Trip(key, 0)
	harness.takeLogs()
	harness.clock.Advance(time.Second)
	if run := guard.admit(pro, overloadTestModel, "req-rejected", false); run.rejection() == nil {
		t.Fatal("暂停中应拒绝")
	}
	round := func(name string) []*overloadRun {
		runs := make([]*overloadRun, 3)
		for index := range runs {
			runs[index] = guard.admit(pro, overloadTestModel, fmt.Sprintf("req-%s%d", name, index), false)
			if !runs[index].isProbe() {
				t.Fatalf("第 %s 轮第 %d 个应领到票", name, index)
			}
		}
		return runs
	}
	expect := func(step string, want string) {
		t.Helper()
		if logs := harness.takeLogs(); !slices.Equal(logs, []string{want}) {
			t.Fatalf("%s：日志=%q\n应为=%q", step, logs, want)
		}
	}
	// 第一轮：一张过载（其余票在途，只记下、不写），到兜底上限时按失败翻倍
	harness.clock.Set(start.Add(15 * time.Second))
	first := round("a")
	harness.clock.Advance(time.Second)
	first[0].overloaded(pro, "ov-001@example.com", harness.clock.Now().Add(-time.Second), overloadRPC())
	if logs := harness.takeLogs(); len(logs) != 0 {
		t.Fatalf("其余票在途时不写失败行：%q", logs)
	}
	harness.clock.Set(start.Add(15*time.Second + params.probeHardCap))
	guard.sweep()
	until := harness.clock.Now().Add(30 * time.Second)
	expect("兜底上限", "WARN 模型过载试探失败，暂停延长"+head+" | 级别=1（暂停 30s）| 恢复="+overloadClockText(until)+
		" | 本段已拒绝=1 | 试探=3 | 原因=有试探过载、其余试探到兜底上限仍没有结论")
	// 第二轮：一张过载，其余两张的请求结束而没有证据：最后一张交还时按失败翻倍
	harness.clock.Set(until)
	second := round("b")
	harness.clock.Advance(time.Second)
	second[0].overloaded(pro, "ov-002@example.com", harness.clock.Now().Add(-time.Second), overloadRPC())
	second[1].settle("请求已取消")
	if logs := harness.takeLogs(); len(logs) != 0 {
		t.Fatalf("还有票在途时不写：%q", logs)
	}
	harness.clock.Advance(time.Second)
	second[2].settle("请求已取消")
	until = harness.clock.Now().Add(time.Minute)
	expect("最后一张没有证据", "WARN 模型过载试探失败，暂停延长"+head+" | 级别=2（暂停 1m0s）| 恢复="+overloadClockText(until)+
		" | 本段已拒绝=1 | 试探=6 | 原因=有试探过载、其余试探结束而没有成功")
	// 第三轮：一张过载（只记下），另一张提前判定成功：解除，不翻倍
	harness.clock.Set(until)
	third := round("c")
	harness.clock.Advance(time.Second)
	third[0].overloaded(pro, "ov-003@example.com", harness.clock.Now().Add(-time.Second), overloadRPC())
	grace := third[1].acceptGrace(pro, "ov-004@example.com", harness.clock.Now(), true)
	harness.clock.Advance(grace.wait)
	grace.fire()
	expect("解除", "INFO 模型过载暂停解除"+head+" | 原因=试探提前判定成功（上游已接下，5s 内没有报过载） | 共暂停=2m23s"+
		" | 试探=9 次（最后一轮 1 次过载） | 拒绝=1 个请求 | 级别=2（10 分钟内再次成立沿用）")
}

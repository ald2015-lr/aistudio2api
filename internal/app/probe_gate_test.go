package app

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 通用试探闸门（probe_gate.go）的测试：全部用假时钟

// gateTestStart 为闸门测试的起始时刻
var gateTestStart = time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)

// fakeClock 为测试时钟（并发安全）
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) Advance(span time.Duration) time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(span)
	return clock.now
}

func (clock *fakeClock) Set(at time.Time) {
	clock.mu.Lock()
	clock.now = at
	clock.mu.Unlock()
}

// gateHarness 为闸门测试环境：参数可改（atomic），事件全部记下；通知里调用 LastRelease 验证通知在释放 mu 之后
type gateHarness struct {
	t      *testing.T
	clock  *fakeClock
	params atomic.Pointer[gateParams]
	gate   *probeGate

	mu     sync.Mutex
	events []gateEvent
}

// defaultGateTestParams 为过载刹车的默认参数（OVERLOAD_PAUSE=15s）
func defaultGateTestParams() gateParams {
	return gateParams{base: 15 * time.Second, maxLevel: 3, hardCap: 30 * time.Second, levelHold: 10 * time.Minute,
		idleRelease: 10 * time.Minute, probeRetry: 5 * time.Second}
}

func newGateHarness(t *testing.T) *gateHarness {
	t.Helper()
	harness := &gateHarness{t: t, clock: newFakeClock(gateTestStart)}
	params := defaultGateTestParams()
	harness.params.Store(&params)
	harness.gate = newProbeGate("测试闸门", func() gateParams { return *harness.params.Load() }, harness.clock.Now, func(events []gateEvent) {
		for _, event := range events {
			// 通知在释放闸门的锁之后调用：这里再取锁不会死锁
			harness.gate.LastRelease(event.key)
		}
		harness.mu.Lock()
		harness.events = append(harness.events, events...)
		harness.mu.Unlock()
	})
	return harness
}

func (harness *gateHarness) setParams(change func(*gateParams)) {
	params := *harness.params.Load()
	change(&params)
	harness.params.Store(&params)
}

// takeEvents 返回并清空记下的事件
func (harness *gateHarness) takeEvents() []gateEvent {
	harness.mu.Lock()
	defer harness.mu.Unlock()
	events := harness.events
	harness.events = nil
	return events
}

// lastEvent 返回最后一个事件，没有时报错
func (harness *gateHarness) lastEvent() gateEvent {
	harness.t.Helper()
	events := harness.takeEvents()
	if len(events) == 0 {
		harness.t.Fatal("应有闸门事件")
	}
	return events[len(events)-1]
}

// claim 让键到期并领一张试探票
func (harness *gateHarness) claim(key gateKey) *gateTicket {
	harness.t.Helper()
	harness.gate.mu.Lock()
	until := harness.gate.entries[key].until
	harness.gate.mu.Unlock()
	if now := harness.clock.Now(); now.Before(until) {
		harness.clock.Set(until)
	}
	decision := harness.gate.AdmitAny([]gateKey{key})
	if !decision.pass || decision.ticket == nil {
		harness.t.Fatalf("到期后的第一个请求应领到试探票：%+v", decision)
	}
	return decision.ticket
}

var (
	gateKeyNormal = gateKey{partition: aistudio.PoolScopeNormal, model: "gemini-test-gate"}
	gateKeyUltra  = gateKey{partition: aistudio.PoolScopeUltra, model: "gemini-test-gate"}
	gateKeyPro    = gateKey{partition: aistudio.PoolScopePro, model: "gemini-test-gate"}
)

// TestProbeGateTripAndAdmit 触发后暂停 base：暂停中拒绝并给出到期时刻、拒绝数累加，重复触发不变；到期后第一个请求领票，试探中其余请求拒绝、
// 建议 probeRetry 后重试；其他键不受影响
func TestProbeGateTripAndAdmit(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	if gate.engaged.Load() || gate.State(gateKeyNormal) != gateNormal || !gate.AdmitAny([]gateKey{gateKeyNormal}).pass {
		t.Fatal("没有触发时应正常放行")
	}
	event, ok := gate.Trip(gateKeyNormal, 0)
	until := gateTestStart.Add(15 * time.Second)
	if !ok || event.kind != gateTripped || !event.until.Equal(until) || event.level != 0 || !event.since.Equal(gateTestStart) {
		t.Fatalf("触发事件=%+v ok=%v，期望暂停到 %s", event, ok, until)
	}
	if got := harness.lastEvent(); got.kind != gateTripped {
		t.Fatalf("通知应收到触发事件：%+v", got)
	}
	if _, again := gate.Trip(gateKeyNormal, 2); again {
		t.Fatal("已在刹车中时再次触发应不变")
	}
	if !gate.engaged.Load() || gate.State(gateKeyNormal) != gatePaused {
		t.Fatalf("触发后应暂停：%v", gate.State(gateKeyNormal))
	}
	harness.clock.Advance(3 * time.Second)
	for index := 1; index <= 3; index++ {
		decision := gate.AdmitAny([]gateKey{gateKeyNormal})
		if decision.pass || decision.ticket != nil || !decision.until.Equal(until) || decision.key != gateKeyNormal ||
			decision.rejected != index || decision.state != gatePaused {
			t.Fatalf("暂停中第 %d 个请求应拒绝、建议到期后重试：%+v", index, decision)
		}
	}
	if !gate.RetryAt(gateKeyNormal).Equal(until) {
		t.Fatalf("暂停中的建议重试时刻 = %v", gate.RetryAt(gateKeyNormal))
	}
	if !gate.AdmitAny([]gateKey{gateKeyUltra}).pass {
		t.Fatal("其他键不受影响")
	}
	harness.clock.Set(until)
	if gate.State(gateKeyNormal) != gateExpired || !gate.RetryAt(gateKeyNormal).Equal(until) {
		t.Fatalf("到期后应为到期未认领：%v", gate.State(gateKeyNormal))
	}
	probe := gate.AdmitAny([]gateKey{gateKeyNormal})
	if !probe.pass || probe.ticket == nil || probe.ticket.key != gateKeyNormal || probe.state != gateProbing {
		t.Fatalf("到期后的第一个请求应领到试探票：%+v", probe)
	}
	if got := harness.lastEvent(); got.kind != gateProbeClaimed || got.probes != 1 {
		t.Fatalf("领票事件=%+v", got)
	}
	harness.clock.Advance(2 * time.Second)
	rejected := gate.AdmitAny([]gateKey{gateKeyNormal})
	if rejected.pass || !rejected.until.Equal(harness.clock.Now().Add(5*time.Second)) || rejected.state != gateProbing {
		t.Fatalf("试探中其余请求应拒绝、建议 5s 后重试：%+v", rejected)
	}
	if gate.State(gateKeyNormal) != gateProbing {
		t.Fatalf("试探中状态 = %v", gate.State(gateKeyNormal))
	}
}

// TestProbeGateSingleProbe 到期后 50 个请求同时进入，只有 1 个领到试探票，其余 49 个拒绝（-race 下跑）
func TestProbeGateSingleProbe(t *testing.T) {
	harness := newGateHarness(t)
	harness.gate.Trip(gateKeyPro, 0)
	harness.clock.Advance(15 * time.Second)
	var tickets, rejected atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			<-start
			decision := harness.gate.AdmitAny([]gateKey{gateKeyPro})
			switch {
			case decision.ticket != nil:
				tickets.Add(1)
			case !decision.pass:
				rejected.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if tickets.Load() != 1 || rejected.Load() != 49 {
		t.Fatalf("试探票 %d 张、拒绝 %d 个，期望 1 张、49 个", tickets.Load(), rejected.Load())
	}
	if status := harness.gate.Snapshot(); len(status) != 1 || status[0].rejected != 49 || status[0].probes != 1 {
		t.Fatalf("快照=%+v", status)
	}
}

// TestProbeGateDoubling 试探失败级别 +1、从现在起重新暂停：15s、30s、60s、120s，之后停在 120s（maxLevel=3）；同一张票只认一次
func TestProbeGateDoubling(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	event, _ := gate.Trip(gateKeyNormal, 0)
	if got := event.until.Sub(event.at); got != 15*time.Second {
		t.Fatalf("起始暂停 = %s", got)
	}
	harness.takeEvents()
	for index, want := range []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 120 * time.Second} {
		ticket := harness.claim(gateKeyNormal)
		harness.clock.Advance(4 * time.Second)
		until, ok := gate.ProbeFailed(ticket)
		if !ok || until.Sub(harness.clock.Now()) != want {
			t.Fatalf("第 %d 次试探失败后暂停 %s，期望 %s", index+1, until.Sub(harness.clock.Now()), want)
		}
		if got := harness.lastEvent(); got.kind != gateProbeFailed || got.level != min(index+1, 3) || !got.until.Equal(until) {
			t.Fatalf("试探失败事件=%+v", got)
		}
		if _, again := gate.ProbeFailed(ticket); again {
			t.Fatal("同一张票只认一次")
		}
		if gate.State(gateKeyNormal) != gatePaused {
			t.Fatalf("试探失败后应重新暂停：%v", gate.State(gateKeyNormal))
		}
	}
}

// TestProbeGateSuccessKeepsLevel 任何成功立即解除，级别保留 levelHold（LastRelease 返回它）、之后清零；不在刹车中的成功不做任何事
func TestProbeGateSuccessKeepsLevel(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	if gate.Succeeded(gateKeyNormal, "进行中的请求成功") {
		t.Fatal("不在刹车中的成功不应解除任何东西")
	}
	gate.Trip(gateKeyNormal, 0)
	gate.ProbeFailed(harness.claim(gateKeyNormal))
	gate.ProbeFailed(harness.claim(gateKeyNormal))
	harness.clock.Advance(3 * time.Second)
	harness.takeEvents()
	if !gate.Succeeded(gateKeyNormal, "进行中的请求成功") {
		t.Fatal("暂停中的成功应解除")
	}
	released := harness.lastEvent()
	if released.kind != gateReleased || released.why != "进行中的请求成功" || released.level != 2 || released.probes != 2 {
		t.Fatalf("解除事件=%+v", released)
	}
	if gate.engaged.Load() || gate.State(gateKeyNormal) != gateNormal {
		t.Fatal("解除后应正常")
	}
	releasedAt := harness.clock.Now()
	if level, at, ok := gate.LastRelease(gateKeyNormal); !ok || level != 2 || !at.Equal(releasedAt) {
		t.Fatalf("解除后应保留级别：level=%d at=%v ok=%v", level, at, ok)
	}
	harness.clock.Set(releasedAt.Add(10*time.Minute - time.Millisecond))
	if _, _, ok := gate.LastRelease(gateKeyNormal); !ok {
		t.Fatal("levelHold 内应保留级别")
	}
	if next := gate.Sweep(); !next.IsZero() {
		t.Fatalf("只有解除记录时不需要定时器：%v", next)
	}
	harness.clock.Set(releasedAt.Add(10 * time.Minute))
	if _, _, ok := gate.LastRelease(gateKeyNormal); ok {
		t.Fatal("超过 levelHold 后级别应清零")
	}
	gate.Sweep()
	gate.mu.Lock()
	remaining := len(gate.entries)
	gate.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("超过 levelHold 的解除记录应被清理，剩 %d 个", remaining)
	}
}

// TestProbeGateInconclusive 试探请求结束而没有证据：解除、不翻倍（级别保留原值，之后沿用的仍是原级别），原因写进事件
func TestProbeGateInconclusive(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyUltra, 1)
	ticket := harness.claim(gateKeyUltra)
	harness.clock.Advance(2 * time.Second)
	harness.takeEvents()
	if !gate.ProbeInconclusive(ticket, "试探没有过载证据（额度不足）") {
		t.Fatal("有效的票应解除")
	}
	released := harness.lastEvent()
	if released.kind != gateReleased || released.why != "试探没有过载证据（额度不足）" || released.level != 1 {
		t.Fatalf("解除事件=%+v", released)
	}
	if gate.State(gateKeyUltra) != gateNormal {
		t.Fatal("没有证据时应解除")
	}
	if level, _, ok := gate.LastRelease(gateKeyUltra); !ok || level != 1 {
		t.Fatalf("没有证据不翻倍：保留的级别=%d ok=%v，期望 1", level, ok)
	}
	if gate.ProbeInconclusive(ticket, "再一次") {
		t.Fatal("已出结论的票不应再认")
	}
}

// TestProbeGateHardCap 试探的兜底上限：认领后 30s 没有结论即解除（请求路径上读状态时与 Sweep 都会做），解除后放行
func TestProbeGateHardCap(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	harness.clock.Advance(20 * time.Second) // 到期 5s 后才有请求来认领
	claimedAt := harness.clock.Now()
	ticket := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
	if ticket == nil {
		t.Fatal("应领到试探票")
	}
	if next := gate.Sweep(); !next.Equal(claimedAt.Add(30 * time.Second)) {
		t.Fatalf("下一次处理时刻 = %v，期望认领后 30s", next)
	}
	harness.clock.Set(claimedAt.Add(30*time.Second - time.Millisecond))
	if gate.State(gateKeyNormal) != gateProbing || gate.AdmitAny([]gateKey{gateKeyNormal}).pass {
		t.Fatal("兜底上限之前仍在试探中")
	}
	harness.takeEvents()
	harness.clock.Set(claimedAt.Add(30 * time.Second))
	if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); !decision.pass || decision.ticket != nil {
		t.Fatalf("超过兜底上限后应解除并正常放行：%+v", decision)
	}
	released := harness.lastEvent()
	if released.kind != gateReleased || !strings.HasPrefix(released.why, "试探超时放开（认领后 30s 没有结论）") {
		t.Fatalf("解除事件=%+v", released)
	}
	if _, ok := gate.ProbeFailed(ticket); ok {
		t.Fatal("兜底解除之后旧票的失败应忽略")
	}
	// Sweep 同样按兜底上限解除
	gate.Trip(gateKeyPro, 0)
	ticket = harness.claim(gateKeyPro)
	harness.clock.Advance(30 * time.Second)
	gate.Sweep()
	if gate.State(gateKeyPro) != gateNormal {
		t.Fatal("Sweep 应按兜底上限解除")
	}
	if gate.ProbeInconclusive(ticket, "迟到") {
		t.Fatal("兜底解除之后旧票应忽略")
	}
}

// TestProbeGateIdleRelease 到期后一直没有请求认领：idleRelease（10 分钟）后 Sweep 解除，原因写明；之前 Sweep 给出这个时刻
func TestProbeGateIdleRelease(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	idleAt := gateTestStart.Add(15*time.Second + 10*time.Minute)
	if next := gate.Sweep(); !next.Equal(idleAt) {
		t.Fatalf("下一次处理时刻 = %v，期望 %v", next, idleAt)
	}
	harness.clock.Set(idleAt.Add(-time.Millisecond))
	gate.Sweep()
	if gate.State(gateKeyNormal) != gateExpired {
		t.Fatal("空闲解除之前应仍是到期未认领")
	}
	harness.takeEvents()
	harness.clock.Set(idleAt)
	gate.Sweep()
	if gate.State(gateKeyNormal) != gateNormal {
		t.Fatal("到期后 10 分钟没有请求应解除")
	}
	if released := harness.lastEvent(); released.kind != gateReleased || released.why != "到期后 10 分钟没有请求" {
		t.Fatalf("解除事件=%+v", released)
	}
}

// TestProbeGateStaleTicket 跨段的旧票：上一段领的票在新的一段（试探中）里失败不翻倍、没有证据也不解除新的一段；同一段已出结论的票同样忽略
func TestProbeGateStaleTicket(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	old := harness.claim(gateKeyNormal)
	gate.Succeeded(gateKeyNormal, "进行中的请求成功")
	// 新的一段：同样到期、有了新的试探票
	harness.clock.Advance(time.Second)
	gate.Trip(gateKeyNormal, 0)
	current := harness.claim(gateKeyNormal)
	gate.mu.Lock()
	entry := gate.entries[gateKeyNormal]
	level, until := entry.level, entry.until
	gate.mu.Unlock()
	if _, ok := gate.ProbeFailed(old); ok {
		t.Fatal("上一段的旧票失败不应给新的一段翻倍")
	}
	if gate.ProbeInconclusive(old, "旧票没有证据") {
		t.Fatal("上一段的旧票不应解除新的一段")
	}
	gate.mu.Lock()
	changed := entry.level != level || !entry.until.Equal(until) || len(entry.pending) == 0 || !entry.braking
	gate.mu.Unlock()
	if changed || gate.State(gateKeyNormal) != gateProbing {
		t.Fatal("旧票不应改变新的一段")
	}
	if _, ok := gate.ProbeFailed(current); !ok {
		t.Fatal("本段的票应认")
	}
	next := harness.claim(gateKeyNormal)
	if gate.ProbeInconclusive(current, "已出过结论") {
		t.Fatal("同一段已出过结论的票应忽略")
	}
	if !gate.ProbeInconclusive(next, "试探没有过载证据（号池繁忙）") {
		t.Fatal("最新的票应认")
	}
}

// TestProbeGateClearAll 设置关闭：全部解除并清掉级别，返回解除的键数；之后 AdmitAny 不加锁放行
func TestProbeGateClearAll(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyNormal, 2)
	gate.Trip(gateKeyUltra, 0)
	gate.Trip(gateKeyPro, 0)
	gate.Succeeded(gateKeyPro, "进行中的请求成功")
	harness.takeEvents()
	if released := gate.ClearAll("设置关闭"); released != 2 {
		t.Fatalf("应解除 2 个，得到 %d", released)
	}
	events := harness.takeEvents()
	if len(events) != 2 || events[0].why != "设置关闭" || events[1].why != "设置关闭" {
		t.Fatalf("解除事件=%+v", events)
	}
	for _, key := range []gateKey{gateKeyNormal, gateKeyUltra, gateKeyPro} {
		if gate.State(key) != gateNormal {
			t.Fatalf("%v 应已解除", key)
		}
		if _, _, ok := gate.LastRelease(key); ok {
			t.Fatalf("%v 的级别应清掉", key)
		}
	}
	if gate.engaged.Load() || len(gate.Snapshot()) != 0 {
		t.Fatal("全部解除后不应在刹车中")
	}
}

// TestProbeGateFastPath 没有键在刹车中时 AdmitAny、Succeeded、State、RetryAt 不加锁：持有闸门的锁时调用也立即返回
func TestProbeGateFastPath(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.mu.Lock()
	done := make(chan bool, 1)
	go func() {
		pass := gate.AdmitAny([]gateKey{gateKeyNormal, gateKeyPro}).pass
		pass = pass && !gate.Succeeded(gateKeyNormal, "进行中的请求成功") && gate.State(gateKeyNormal) == gateNormal &&
			gate.RetryAt(gateKeyNormal).IsZero()
		done <- pass
	}()
	select {
	case pass := <-done:
		gate.mu.Unlock()
		if !pass {
			t.Fatal("没有刹车时应放行")
		}
	case <-time.After(5 * time.Second):
		gate.mu.Unlock()
		t.Fatal("没有刹车时请求路径不应加锁")
	}
}

// TestProbeGateAdmitAnyKeys 多个键：任一正常即放行；都暂停时拒绝并给出最早的到期；有到期未认领的键时认领到期最早的一个；
// 都在试探中时拒绝、建议 probeRetry 后重试
func TestProbeGateAdmitAnyKeys(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	keys := []gateKey{gateKeyNormal, gateKeyUltra}
	gate.Trip(gateKeyUltra, 0) // 到期 +15s
	if !gate.AdmitAny(keys).pass {
		t.Fatal("普通分区正常时应放行")
	}
	harness.clock.Advance(5 * time.Second)
	gate.Trip(gateKeyNormal, 0) // 到期 +20s
	decision := gate.AdmitAny(keys)
	if decision.pass || decision.key != gateKeyUltra || !decision.until.Equal(gateTestStart.Add(15*time.Second)) {
		t.Fatalf("都暂停时应拒绝并给出最早的到期（Ultra）：%+v", decision)
	}
	// 两个都到期：认领到期最早的 Ultra；Normal 仍是到期未认领，下一个请求认领它
	harness.clock.Set(gateTestStart.Add(21 * time.Second))
	first := gate.AdmitAny(keys)
	second := gate.AdmitAny(keys)
	if first.ticket == nil || first.ticket.key != gateKeyUltra || second.ticket == nil || second.ticket.key != gateKeyNormal {
		t.Fatalf("应先认领到期最早的 Ultra、再认领 Normal：%+v %+v", first, second)
	}
	third := gate.AdmitAny(keys)
	if third.pass || !third.until.Equal(harness.clock.Now().Add(5*time.Second)) || third.state != gateProbing {
		t.Fatalf("都在试探中时应拒绝、建议 5s 后重试：%+v", third)
	}
	// 一个试探失败（重新暂停 30s），另一个仍在试探中：拒绝，建议时刻取两者较早的（试探中 +5s）
	gate.ProbeFailed(first.ticket)
	fourth := gate.AdmitAny(keys)
	if fourth.pass || fourth.key != gateKeyNormal || !fourth.until.Equal(harness.clock.Now().Add(5*time.Second)) {
		t.Fatalf("应按试探中的键建议 5s 后重试：%+v", fourth)
	}
	// 试探中的键成功：解除，之后放行
	gate.Succeeded(gateKeyNormal, "试探成功")
	if !gate.AdmitAny(keys).pass {
		t.Fatal("一个键解除后应放行")
	}
}

// TestProbeGateSnapshot 快照只列刹车中的键，按开始时刻排序，带状态、级别、拒绝数、试探数与 epoch；已过兜底上限的不列
func TestProbeGateSnapshot(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyPro, 1)
	harness.clock.Advance(time.Second)
	gate.Trip(gateKeyNormal, 0)
	gate.AdmitAny([]gateKey{gateKeyNormal})
	statuses := gate.Snapshot()
	if len(statuses) != 2 || statuses[0].key != gateKeyPro || statuses[1].key != gateKeyNormal {
		t.Fatalf("快照=%+v", statuses)
	}
	pro, normal := statuses[0], statuses[1]
	if pro.state != gatePaused || pro.level != 1 || !pro.until.Equal(gateTestStart.Add(30*time.Second)) || pro.epoch == 0 {
		t.Fatalf("Pro=%+v", pro)
	}
	if normal.state != gatePaused || normal.rejected != 1 || normal.epoch == pro.epoch {
		t.Fatalf("Normal=%+v", normal)
	}
	harness.clock.Set(gateTestStart.Add(30 * time.Second))
	gate.AdmitAny([]gateKey{gateKeyPro})
	if statuses = gate.Snapshot(); statuses[0].state != gateProbing || !statuses[0].probeAt.Equal(harness.clock.Now()) || statuses[0].probes != 1 {
		t.Fatalf("试探中=%+v", statuses[0])
	}
	harness.clock.Advance(30 * time.Second)
	for _, status := range gate.Snapshot() {
		if status.key == gateKeyPro {
			t.Fatal("已过兜底上限的键不应列出")
		}
	}
}

// TestProbeGateDisabled base 为 0 时闸门关闭：Trip 不进入暂停；暂停中改为 0 时 AdmitAny 放行，试探失败改为解除
func TestProbeGateDisabled(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	harness.setParams(func(params *gateParams) { params.base = 0 })
	if _, ok := gate.Trip(gateKeyNormal, 0); ok || gate.engaged.Load() {
		t.Fatal("关闭时不应进入暂停")
	}
	harness.setParams(func(params *gateParams) { params.base = 15 * time.Second })
	gate.Trip(gateKeyNormal, 0)
	ticket := harness.claim(gateKeyNormal)
	harness.setParams(func(params *gateParams) { params.base = 0 })
	if !gate.AdmitAny([]gateKey{gateKeyNormal}).pass {
		t.Fatal("关闭后应放行")
	}
	if _, ok := gate.ProbeFailed(ticket); ok || gate.State(gateKeyNormal) != gateNormal {
		t.Fatal("关闭后试探失败应改为解除")
	}
	// 改为其他非 0 值：进行中的暂停不变，下一次按新值
	harness.setParams(func(params *gateParams) { params.base = 15 * time.Second })
	event, _ := gate.Trip(gateKeyUltra, 0)
	harness.setParams(func(params *gateParams) { params.base = 20 * time.Second })
	if gate.RetryAt(gateKeyUltra) != event.until {
		t.Fatal("进行中的暂停不变")
	}
	until, _ := gate.ProbeFailed(harness.claim(gateKeyUltra))
	if got := until.Sub(harness.clock.Now()); got != 40*time.Second {
		t.Fatalf("下一次按新值翻倍：%s，期望 40s", got)
	}
}

// TestProbeGateParamsUnderLock 参数在持有闸门的锁时读取（复查第 2 轮第 2 条）：关闭闸门的一方先把 base 改为 0 再 ClearAll，之后取到锁的 Trip
// 一定读到 0，不会在 ClearAll 之后又建立一段暂停。逐个方法检查 params 回调被调用时锁已被持有
func TestProbeGateParamsUnderLock(t *testing.T) {
	clock := newFakeClock(gateTestStart)
	var gate *probeGate
	calls, unlocked := 0, 0
	gate = newProbeGate("测试闸门", func() gateParams {
		calls++
		if gate.mu.TryLock() {
			gate.mu.Unlock()
			unlocked++
		}
		return defaultGateTestParams()
	}, clock.Now, nil)
	gate.Trip(gateKeyNormal, 0)
	gate.State(gateKeyNormal)
	gate.RetryAt(gateKeyNormal)
	gate.Snapshot()
	gate.Sweep()
	clock.Advance(15 * time.Second)
	ticket := gate.AdmitAny([]gateKey{gateKeyNormal}).ticket
	if ticket == nil {
		t.Fatal("到期后应领到试探票")
	}
	gate.ProbeFailed(ticket)
	clock.Advance(30 * time.Second)
	gate.ProbeInconclusive(gate.AdmitAny([]gateKey{gateKeyNormal}).ticket, "额度不足")
	gate.LastRelease(gateKeyNormal)
	if calls < 10 || unlocked != 0 {
		t.Fatalf("params 回调 %d 次，其中 %d 次没有持有闸门的锁", calls, unlocked)
	}
}

// TestProbeGateIdleReleaseClearsLevel 到期后空闲解除清掉级别（复查第 2 轮第 1 条）：这段时间没有任何请求、不知道现在的情况，之后再成立从第 0 级起；
// 试探超时放开与没有证据的解除照旧保留级别
func TestProbeGateIdleReleaseClearsLevel(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	ticket := harness.claim(gateKeyNormal)
	until, _ := gate.ProbeFailed(ticket) // 第 1 级
	harness.takeEvents()
	harness.clock.Set(until.Add(10 * time.Minute))
	gate.Sweep()
	released := harness.lastEvent()
	if released.kind != gateReleased || released.why != "到期后 10 分钟没有请求" || released.level != 1 || released.levelKept {
		t.Fatalf("解除事件=%+v", released)
	}
	if _, _, ok := gate.LastRelease(gateKeyNormal); ok {
		t.Fatal("空闲解除不应保留级别")
	}
	// 试探超时放开：保留级别
	gate.Trip(gateKeyUltra, 2)
	harness.claim(gateKeyUltra)
	harness.clock.Advance(30 * time.Second)
	gate.Sweep()
	if released := harness.lastEvent(); !strings.HasPrefix(released.why, "试探超时放开") || !released.levelKept {
		t.Fatalf("试探超时放开应保留级别：%+v", released)
	}
	if level, _, ok := gate.LastRelease(gateKeyUltra); !ok || level != 2 {
		t.Fatalf("试探超时放开应保留级别 2：%d %v", level, ok)
	}
}

// TestProbeGateMaxPause 暂停上限（maxPause，额度试探用）：base 2m、最高第 4 级、上限 30m 时依次为 2、4、8、16、30、30 分钟；
// maxPause 为 0（过载刹车）时不设上限，第 3 级仍为 15s·2^3
func TestProbeGateMaxPause(t *testing.T) {
	harness := newGateHarness(t)
	harness.setParams(func(params *gateParams) {
		params.base, params.maxLevel, params.maxPause, params.levelHold = 2*time.Minute, 4, 30*time.Minute, 0
	})
	key := gateKey{partition: aistudio.PoolScopeNormal, model: "m"}
	event, ok := harness.gate.Trip(key, 0)
	if !ok || event.until.Sub(event.at) != 2*time.Minute {
		t.Fatalf("第 0 级应暂停 2 分钟：%+v", event)
	}
	for _, want := range []time.Duration{4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		ticket := harness.claim(key)
		until, ok := harness.gate.ProbeFailed(ticket)
		if !ok || until.Sub(harness.clock.Now()) != want {
			t.Fatalf("试探失败应暂停 %s，实际 %s", want, until.Sub(harness.clock.Now()))
		}
	}
	if level := harness.gate.Snapshot()[0].level; level != 4 {
		t.Fatalf("级别不超过 maxLevel：%d", level)
	}
	if got := gatePauseFor(gateParams{base: 2 * time.Minute, maxPause: 30 * time.Minute}, 10); got != 30*time.Minute {
		t.Fatalf("级别再高也不超过 maxPause：%s", got)
	}
	overload := defaultGateTestParams()
	if overload.maxPause != 0 || gatePauseFor(overload, 3) != 120*time.Second {
		t.Fatalf("过载刹车不设上限：第 3 级 = %s", gatePauseFor(overload, 3))
	}
	if gatePauseFor(gateParams{base: 15 * time.Second, maxPause: -time.Second}, 3) != 120*time.Second {
		t.Fatal("maxPause 不大于 0 时不设上限")
	}
}

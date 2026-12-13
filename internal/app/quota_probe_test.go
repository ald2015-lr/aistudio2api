package app

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 额度试探（quota_probe.go、quota_probe_run.go）的单元测试：全部用假时钟（guard.now），不经请求路径

// quotaProbeHarness 为额度试探的测试环境：假时钟、唤醒次数与 onChange 收到的事件
type quotaProbeHarness struct {
	t      *testing.T
	clock  *fakeClock
	guard  *quotaProbeGuard
	wakes  atomic.Int64
	mu     sync.Mutex
	events []quotaProbeEvent
}

// newQuotaProbeHarness 建立上限为 limit 的额度试探
func newQuotaProbeHarness(t *testing.T, limit int) *quotaProbeHarness {
	t.Helper()
	harness := &quotaProbeHarness{t: t, clock: newFakeClock(gateTestStart)}
	harness.guard = newQuotaProbeGuard(func() { harness.wakes.Add(1) })
	harness.guard.now = harness.clock.Now
	harness.guard.onChange = func(events []quotaProbeEvent) {
		harness.mu.Lock()
		harness.events = append(harness.events, events...)
		harness.mu.Unlock()
	}
	harness.guard.setLimit(limit)
	return harness
}

// takeEvents 返回并清空收到的事件
func (harness *quotaProbeHarness) takeEvents() []quotaProbeEvent {
	harness.mu.Lock()
	defer harness.mu.Unlock()
	events := harness.events
	harness.events = nil
	return events
}

// status 返回键的快照
func (harness *quotaProbeHarness) status(key gateKey) (quotaProbeKeyStatus, bool) {
	for _, status := range harness.guard.snapshot() {
		if status.key == key {
			return status, true
		}
	}
	return quotaProbeKeyStatus{}, false
}

// mustStatus 返回键的快照，没有时报错
func (harness *quotaProbeHarness) mustStatus(key gateKey, state string) quotaProbeKeyStatus {
	harness.t.Helper()
	status, ok := harness.status(key)
	if !ok || status.state != state {
		harness.t.Fatalf("键 %+v 应为 %s：%+v（有=%t）", key, state, status, ok)
	}
	return status
}

// expectVerdict 判断一次并检查结论
func (harness *quotaProbeHarness) expectVerdict(key gateKey, claim bool, want quotaProbeVerdict) quotaProbeDecision {
	harness.t.Helper()
	decision := harness.guard.decide(key, claim)
	if decision.verdict != want {
		harness.t.Fatalf("decide(claim=%t) = %d（%+v），期望 %d", claim, decision.verdict, decision, want)
	}
	return decision
}

// claim 领一个名额（学习期名额或试探票）
func (harness *quotaProbeHarness) claim(key gateKey) *quotaProbeSlot {
	harness.t.Helper()
	decision := harness.expectVerdict(key, true, quotaProbeClaimed)
	if decision.slot == nil {
		harness.t.Fatal("领到名额时应给出 slot")
	}
	return decision.slot
}

// trip 让键经三次冷启动账号的每日额度失败进入暂停（第 0 级），返回到期时刻
func (harness *quotaProbeHarness) trip(key gateKey) time.Time {
	harness.t.Helper()
	var failure quotaProbeFailure
	for range harness.guard.params.tripStreak {
		failure = harness.guard.coldFailure(nil, key)
	}
	if !failure.paused || failure.level != 0 || failure.pause != 2*time.Minute {
		harness.t.Fatalf("连续三次冷启动的每日额度失败应暂停 2 分钟（第 0 级）：%+v", failure)
	}
	return failure.until
}

// expire 把时钟拨到键的暂停到期
func (harness *quotaProbeHarness) expire(key gateKey) {
	harness.t.Helper()
	until := harness.guard.gate.RetryAt(key)
	if until.IsZero() {
		harness.t.Fatal("键应在暂停中")
	}
	if now := harness.clock.Now(); now.Before(until) {
		harness.clock.Set(until)
	}
}

// probes 返回键的学习期名额数（没有记录为 -1）
func (harness *quotaProbeHarness) probes(key gateKey) int {
	harness.guard.mu.Lock()
	defer harness.guard.mu.Unlock()
	if rec := harness.guard.keys[key]; rec != nil {
		return rec.probes
	}
	return -1
}

// park 登记一个被挡在 key 上、冷启动被拒的等待者（按当前的唤醒序号，与选号被拒后登记相同；到达序号按登记先后递增），返回它
// （woken 取走它收到的唤醒，见 primary_request_budget_test.go）
func (harness *quotaProbeHarness) park(key gateKey) *dispatchWaiter {
	return harness.parkAs(key, false)
}

// parkAs 与 park 相同，expansion 为只被挡下后台扩容（见 quotaProbePark）
func (harness *quotaProbeHarness) parkAs(key gateKey, expansion bool) *dispatchWaiter {
	harness.guard.mu.Lock()
	woke := harness.guard.wokeLocked(key)
	harness.guard.mu.Unlock()
	waiter := &dispatchWaiter{order: dispatchOrders.Add(1), wake: make(chan struct{}, 1)}
	harness.guard.park(key, waiter, woke, expansion)
	return waiter
}

var (
	quotaProbeKeyA = gateKey{partition: aistudio.PoolScopeNormal, model: testRuntimeModel}
	quotaProbeKeyB = gateKey{partition: aistudio.PoolScopeUltra, model: testRuntimeModel}
	quotaProbeKeyC = gateKey{partition: aistudio.PoolScopeNormal, model: fallbackPlain}
)

// quotaProbeLease 取得账号的一个租约（测试结束时释放）
func quotaProbeLease(t *testing.T, pool *aistudio.AccountPool, accountID string) *aistudio.AccountLease {
	t.Helper()
	lease, err := pool.AcquireFor(context.Background(), aistudio.AccountSelection{AccountID: accountID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release() })
	return lease
}

// quotaProbeNotes 收集运行写的请求时间线
type quotaProbeNotes struct {
	mu    sync.Mutex
	lines []string
}

func (notes *quotaProbeNotes) note(level string, message string) {
	notes.mu.Lock()
	notes.lines = append(notes.lines, level+" "+message)
	notes.mu.Unlock()
}

func (notes *quotaProbeNotes) take() []string {
	notes.mu.Lock()
	defer notes.mu.Unlock()
	lines := notes.lines
	notes.lines = nil
	return lines
}

// TestQuotaProbeDisabled 1. 上限为 0（关闭）：begin 为 nil，观测与判断都不做事，没有记录、闸门不进入刹车；nil 的守卫与运行都安全；
// context 不变
func TestQuotaProbeDisabled(t *testing.T) {
	harness := newQuotaProbeHarness(t, 0)
	guard := harness.guard
	if run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req", false, nil); run != nil {
		t.Fatal("关闭时 begin 应为 nil")
	}
	guard.observeDaily(quotaProbeKeyA)
	for range 5 {
		if failure := guard.coldFailure(nil, quotaProbeKeyA); failure.streak != 0 || failure.paused {
			t.Fatalf("关闭时冷启动的失败不应计数：%+v", failure)
		}
	}
	guard.observeSuccess(quotaProbeKeyA)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeOpen)
	if ok, done, _ := guard.claimExpansion(quotaProbeKeyA, "a@example.com"); !ok || done != nil {
		t.Fatal("关闭时后台扩容应放行、没有回调")
	}
	if guard.adoptMark(quotaProbeKeyA, "a@example.com") != nil || len(guard.snapshot()) != 0 || guard.gate.engaged.Load() ||
		guard.active.Load() != 0 || guard.markCount.Load() != 0 {
		t.Fatal("关闭时不应有任何状态")
	}
	if harness.wakes.Load() != 0 || len(harness.takeEvents()) != 0 {
		t.Fatal("关闭时不应唤醒或产生事件")
	}

	var nilGuard *quotaProbeGuard
	if nilGuard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req", false, nil) != nil ||
		nilGuard.decide(quotaProbeKeyA, true).verdict != quotaProbeOpen || nilGuard.observeSuccess(quotaProbeKeyA) ||
		nilGuard.coldFailure(nil, quotaProbeKeyA).streak != 0 || nilGuard.release(nil, "") || nilGuard.adoptMark(quotaProbeKeyA, "a") != nil ||
		nilGuard.snapshot() != nil {
		t.Fatal("nil 的守卫应什么也不做")
	}
	nilGuard.observeDaily(quotaProbeKeyA)
	nilGuard.sweep()
	nilGuard.noteBlocked(quotaProbeDecision{})

	ctx := context.Background()
	var run *quotaProbeRun
	if withQuotaProbeRun(ctx, run) != ctx || withQuotaProbeBypass(ctx) != ctx || quotaProbeRunFrom(ctx) != nil || quotaProbeBypassed(ctx) {
		t.Fatal("没有运行时 context 应不变")
	}
	if run.gates(ctx, aistudio.AccountSelection{}, false) || run.engaged() || run.peek().verdict != quotaProbeOpen ||
		run.claim().verdict != quotaProbeOpen {
		t.Fatal("nil 的运行不受限")
	}
	if ok, done := run.expansion(true, "a@example.com"); !ok || done != nil {
		t.Fatal("nil 的运行放行后台扩容")
	}
	run.beginSelection()
	run.promoted("a@example.com")
	run.dropPending("x")
	run.bind(nil, false)
	run.beginAttempt()
	run.daily()
	run.succeeded()
	run.endAttempt(errors.New("x"))
	run.settle("x")
	run.noteDenied(quotaProbeDecision{verdict: quotaProbeWait})
	// 空模型同样为 nil
	harness.guard.setLimit(1)
	if guard.begin(aistudio.PoolScopeNormal, " models/ ", "req", false, nil) != nil {
		t.Fatal("模型为空时 begin 应为 nil")
	}
}

// TestQuotaProbeLearningClaim 2. 每日额度失败进入学习期：查询为 Claimable，领到一个名额，第二个等结果（建议 5 秒后重试）
func TestQuotaProbeLearningClaim(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeOpen)
	guard.observeDaily(quotaProbeKeyA)
	status := harness.mustStatus(quotaProbeKeyA, "learning")
	if !status.since.Equal(gateTestStart) || !status.until.Equal(gateTestStart.Add(10*time.Minute)) || status.streak != 0 || status.limit != 1 {
		t.Fatalf("学习期快照 = %+v", status)
	}
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	claimed := harness.expectVerdict(quotaProbeKeyA, true, quotaProbeClaimed)
	if claimed.ticket || claimed.inflight != 1 || claimed.limit != 1 {
		t.Fatalf("领到的名额 = %+v", claimed)
	}
	wait := harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
	if !wait.until.Equal(harness.clock.Now().Add(5*time.Second)) || wait.inflight != 1 || wait.reasonText() != "额度试探进行中" || !wait.denied() {
		t.Fatalf("名额已满时 = %+v", wait)
	}
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeWait)
	// 限流类 429 不进入学习期：分类在请求路径上（generateForModel 只对每日类调用 daily），见 TestQuotaProbeIntegrationRateClass
}

// TestQuotaProbeLearningWindow 3. 学习期到 最后一次每日额度失败 + 10 分钟：差 1ns 时仍在学习期，到时为 Open、记录删掉（decide 顺带，或 sweep）
func TestQuotaProbeLearningWindow(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	harness.clock.Advance(10*time.Minute - time.Nanosecond)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	harness.clock.Advance(time.Nanosecond)
	harness.takeEvents()
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeOpen)
	if guard.active.Load() != 0 || len(guard.snapshot()) != 0 {
		t.Fatal("学习期结束后记录应删掉")
	}
	if events := harness.takeEvents(); len(events) != 1 || events[0].kind != quotaProbeLearningEnded || events[0].why != "10 分钟内没有每日额度失败" {
		t.Fatalf("学习期结束的事件 = %+v", events)
	}
	// 新的每日额度失败刷新学习期；sweep 同样删掉到时的记录
	guard.observeDaily(quotaProbeKeyA)
	harness.clock.Advance(5 * time.Minute)
	guard.observeDaily(quotaProbeKeyA)
	harness.clock.Advance(9 * time.Minute)
	guard.sweep()
	harness.mustStatus(quotaProbeKeyA, "learning")
	harness.clock.Advance(time.Minute)
	guard.sweep()
	if guard.active.Load() != 0 {
		t.Fatal("sweep 应删掉学习期已结束的记录")
	}
}

// TestQuotaProbeSuccessExits 4. 任何成功立即退出学习期（连续失败清零），唤醒一次
func TestQuotaProbeSuccessExits(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.coldFailure(nil, quotaProbeKeyA)
	if failure := guard.coldFailure(nil, quotaProbeKeyA); failure.streak != 2 || failure.paused {
		t.Fatalf("两次冷启动的失败 = %+v", failure)
	}
	wakes := harness.wakes.Load()
	if !guard.observeSuccess(quotaProbeKeyA) {
		t.Fatal("成功应退出学习期")
	}
	if harness.wakes.Load() != wakes+1 {
		t.Fatalf("成功应唤醒一次，实际 %d 次", harness.wakes.Load()-wakes)
	}
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeOpen)
	if guard.observeSuccess(quotaProbeKeyA) || harness.wakes.Load() != wakes+1 {
		t.Fatal("没有记录时成功什么也不做")
	}
	if failure := guard.coldFailure(nil, quotaProbeKeyA); failure.streak != 1 {
		t.Fatalf("成功之后连续失败从 1 起：%+v", failure)
	}
}

// TestQuotaProbeParkedWake 唤醒（quota_probe.go 开头）：名额空出（放开、到时收回、冷启动账号每日额度失败、后台扩容的账号先被其他键用了）
// 不广播，按到达先后只唤醒登记在这个键上的一个等待者，它这一轮没有用上（没有领、也没有再被拒）就在等待或选号结束时交给下一个；
// 被拒的判断之后、登记之前已经唤醒过时登记即补上（不丢）；本轮领到名额的选号（现场冷启动或后台扩容，之前被拒过也一样）不登记，
// 放开自己的名额不会唤醒自己；后台扩容被拒同样登记；状态变化（成功、学习期结束、进入暂停、试探失败、试探票交还、设置变化）
// 唤醒登记的全部等待者（试探票交还回到学习期时按空着的名额数），成功、暂停、解除与设置变化另外广播
func TestQuotaProbeParkedWake(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	pool, _ := testAccountPool(t, "p1@example.com")
	newRun := func(id string) *quotaProbeRun {
		run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, id, false, nil)
		run.beginSelection()
		run.beginRound()
		return run
	}
	order := func() uint64 { return dispatchOrders.Add(1) }
	newWaiter := func() *dispatchWaiter { return &dispatchWaiter{order: order(), wake: make(chan struct{}, 1)} }
	// blocked 建立一个被名额挡下、登记了等待的选号（peek 被拒后 park）
	blocked := func(id string) (*quotaProbeRun, *dispatchWaiter) {
		run, waiter := newRun(id), newWaiter()
		if decision := run.peek(); decision.verdict != quotaProbeWait {
			t.Fatalf("前提：%s 被名额挡下，实际 %+v", id, decision)
		}
		run.park(waiter)
		return run, waiter
	}
	parkedCount := func() int {
		guard.mu.Lock()
		defer guard.mu.Unlock()
		count := 0
		for _, list := range guard.parked {
			count += len(list)
		}
		return count
	}
	guard.observeDaily(quotaProbeKeyA)

	// 被拒之后、登记之前空出：登记即唤醒
	holder := newRun("holder")
	if decision := holder.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：领到名额，实际 %+v", decision)
	}
	late := newRun("late")
	if decision := late.peek(); decision.verdict != quotaProbeWait {
		t.Fatalf("前提：名额被占着，实际 %+v", decision)
	}
	holder.dropPending("测试")
	lateWaiter := newWaiter()
	late.park(lateWaiter)
	if !woken(lateWaiter) {
		t.Fatal("被拒之后、登记之前空出的名额应在登记时唤醒")
	}
	late.endSelection("选号结束")

	// 先被拒、同一轮又领到名额：不登记，放开自己的名额不唤醒自己
	other := newRun("other")
	other.claim()
	self := newRun("self")
	if decision := self.peek(); decision.verdict != quotaProbeWait {
		t.Fatalf("前提：名额被占着，实际 %+v", decision)
	}
	other.dropPending("测试")
	if decision := self.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：空出之后领到名额，实际 %+v", decision)
	}
	selfWaiter := newWaiter()
	self.park(selfWaiter)
	wakes := harness.wakes.Load()
	self.dropPending("冷启动失败：测试")
	if woken(selfWaiter) || harness.wakes.Load() != wakes {
		t.Fatal("领到名额的选号放开自己的名额不应唤醒自己，也不广播")
	}
	self.endSelection("选号结束")

	// 后台扩容：先被拒、同一轮又领到（不经 beginRound）：同样不登记，扩容失败放开名额不唤醒自己
	other = newRun("other")
	other.claim()
	expander := newRun("expander")
	if ok, _ := expander.expansion(true, "p1@example.com"); ok {
		t.Fatal("前提：名额被占着时后台扩容被拒")
	}
	other.dropPending("测试")
	ok, done := expander.expansion(true, "p1@example.com")
	if !ok || done == nil {
		t.Fatal("前提：空出之后后台扩容领到名额")
	}
	expanderWaiter := newWaiter()
	expander.park(expanderWaiter)
	done(errAccountWorkerCleanupPending)
	if woken(expanderWaiter) || harness.wakes.Load() != wakes {
		t.Fatal("后台扩容领到名额的选号，扩容失败放开名额不应唤醒自己，也不广播")
	}
	expander.endSelection("选号结束")

	// 后台扩容被拒同样登记：名额空出时唤醒它
	other = newRun("other")
	other.claim()
	expander = newRun("expander")
	if ok, _ := expander.expansion(true, "p1@example.com"); ok {
		t.Fatal("前提：名额被占着时后台扩容被拒")
	}
	expander.park(expanderWaiter)
	other.dropPending("测试")
	if !woken(expanderWaiter) {
		t.Fatal("后台扩容被拒的选号应在名额空出时被唤醒")
	}
	expander.endSelection("选号结束")

	// 按到达先后：两个登记的等待者，空出一个名额只唤醒先到的；它再被拒即用掉（不传）；它这一轮没有用上时在等待（park）或选号结束时
	// 交给下一个
	holder = newRun("holder")
	holder.claim()
	first, firstWaiter := blocked("first")
	second, secondWaiter := blocked("second")
	holder.dropPending("测试")
	if !woken(firstWaiter) || woken(secondWaiter) {
		t.Fatal("空出一个名额应只唤醒先到的等待者")
	}
	holder = newRun("holder")
	holder.claim()
	first.beginRound()
	first.peek()
	first.park(firstWaiter)
	if woken(secondWaiter) {
		t.Fatal("先到的再被拒（名额已被别人领走）时不应把名额交给下一个")
	}
	holder.dropPending("测试")
	if !woken(firstWaiter) || woken(secondWaiter) {
		t.Fatal("再空出名额时仍应先唤醒先到的等待者")
	}
	first.beginRound()
	first.park(firstWaiter)
	if !woken(secondWaiter) {
		t.Fatal("先到的这一轮没有用上名额（没有领也没有被拒）时，要等待前应交给下一个")
	}
	// 接到名额的 second 这一轮领到了：要等待时不再交下去；third 只在 second 选号结束、名额放开时被唤醒
	second.beginRound()
	if decision := second.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：接到名额的选号领到，实际 %+v", decision)
	}
	third, thirdWaiter := blocked("third")
	second.park(newWaiter())
	if woken(thirdWaiter) {
		t.Fatal("领到名额的选号要等待时不应再把名额交给下一个")
	}
	second.endSelection("选号结束")
	if !woken(thirdWaiter) {
		t.Fatal("领到的名额在选号结束时放开，应唤醒下一个登记的")
	}
	// 接到名额、这一轮没有用上就结束选号：交给下一个
	holder = newRun("holder")
	holder.claim()
	fourth, fourthWaiter := blocked("fourth")
	third.beginRound()
	third.endSelection("选号结束")
	if !woken(fourthWaiter) {
		t.Fatal("接到名额、没有用上就结束选号时应交给下一个登记的")
	}
	fourth.beginRound()
	fourth.endSelection("选号结束")
	holder.endSelection("选号结束")
	first.endSelection("选号结束")
	if parkedCount() != 0 {
		t.Fatalf("选号都结束后仍有 %d 个登记", parkedCount())
	}

	// 冷启动账号每日额度失败（没有进入暂停）：空出名额，唤醒登记的选号、不广播
	prober := newRun("prober")
	prober.beginAttempt()
	prober.claim()
	prober.promoted("p1@example.com")
	prober.bind(quotaProbeLease(t, pool, "p1@example.com"), false)
	waited, waiter := blocked("blocked")
	wakes = harness.wakes.Load()
	prober.daily()
	if !woken(waiter) || harness.wakes.Load() != wakes {
		t.Fatalf("冷启动账号每日额度失败应只唤醒登记的选号（广播 %d 次）", harness.wakes.Load()-wakes)
	}
	waited.endSelection("选号结束")

	// 后台扩容的账号先被其他键用了：放开，唤醒登记在扩容所属键上的选号
	_, done, _ = guard.claimExpansion(quotaProbeKeyA, "p1@example.com")
	waited, waiter = blocked("blocked")
	if guard.adoptMark(quotaProbeKeyB, "p1@example.com") != nil || !woken(waiter) {
		t.Fatal("后台扩容的名额被其他键放开时应唤醒登记的选号")
	}
	done(nil)
	waited.endSelection("选号结束")

	// 状态变化唤醒登记的全部等待者：成功（另广播一次）
	holder = newRun("holder")
	holder.claim()
	_, waiter = blocked("blocked-1")
	_, waiter2 := blocked("blocked-2")
	wakes = harness.wakes.Load()
	if !guard.observeSuccess(quotaProbeKeyA) || harness.wakes.Load() != wakes+1 || !woken(waiter) || !woken(waiter2) {
		t.Fatal("成功应广播一次并唤醒登记的全部等待者")
	}
	holder.endSelection("选号结束")
	// 学习期结束（记录在判断时删掉；占着的名额先到 hardCap 收回）
	guard.observeDaily(quotaProbeKeyA)
	holder = newRun("holder")
	holder.claim()
	_, waiter = blocked("blocked-1")
	_, waiter2 = blocked("blocked-2")
	harness.clock.Advance(guard.params.learnWindow)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeOpen)
	if !woken(waiter) || !woken(waiter2) {
		t.Fatal("学习期结束应唤醒登记的全部等待者")
	}
	holder.endSelection("选号结束")
	// 进入暂停（另广播）
	guard.observeDaily(quotaProbeKeyA)
	holder = newRun("holder")
	holder.claim()
	_, waiter = blocked("blocked-1")
	_, waiter2 = blocked("blocked-2")
	wakes = harness.wakes.Load()
	until := harness.trip(quotaProbeKeyA)
	if harness.wakes.Load() <= wakes || !woken(waiter) || !woken(waiter2) {
		t.Fatal("进入暂停应广播并唤醒登记的全部等待者（被挡的选号立即按暂停返回）")
	}
	holder.endSelection("选号结束")
	// 试探票交还闸门（回到学习期，上限 1：唤醒先到的一个；另广播）
	harness.clock.Set(until)
	ticket := harness.claim(quotaProbeKeyA)
	waiter, waiter2 = harness.park(quotaProbeKeyA), harness.park(quotaProbeKeyA)
	wakes = harness.wakes.Load()
	guard.release(ticket, "测试")
	if harness.wakes.Load() <= wakes || !woken(waiter) || woken(waiter2) {
		t.Fatal("试探票交还闸门应广播，并按空着的名额数（1）唤醒先到的等待者")
	}
	guard.unpark(quotaProbeKeyA, waiter)
	guard.unpark(quotaProbeKeyA, waiter2)
	// 试探失败（暂停延长）：回到学习期后冷启动的每日额度失败按级别 +1 再暂停，到期领票、试探失败
	if failure := guard.coldFailure(nil, quotaProbeKeyA); !failure.paused {
		t.Fatalf("前提：回到学习期后冷启动的每日额度失败应再暂停：%+v", failure)
	}
	harness.expire(quotaProbeKeyA)
	ticket = harness.claim(quotaProbeKeyA)
	waiter, waiter2 = harness.park(quotaProbeKeyA), harness.park(quotaProbeKeyA)
	if failure := guard.coldFailure(ticket, quotaProbeKeyA); !failure.paused || !woken(waiter) || !woken(waiter2) {
		t.Fatalf("试探失败应唤醒登记的全部等待者：%+v", failure)
	}
	// 设置变化：全部键上登记的等待者都唤醒（另广播一次）
	waiter, waiter2 = harness.park(quotaProbeKeyA), harness.park(quotaProbeKeyB)
	wakes = harness.wakes.Load()
	if changed, _ := guard.setLimit(2); !changed || harness.wakes.Load() != wakes+1 || !woken(waiter) || !woken(waiter2) {
		t.Fatal("设置变化应广播一次并唤醒全部键上登记的等待者")
	}
	if parkedCount() != 0 {
		t.Fatalf("选号都结束后仍有 %d 个登记", parkedCount())
	}
}

// TestQuotaProbeExpansionPark 只被挡下后台扩容的登记（quotaProbePark.expansion）：本轮只有 expansion 被拒时登记为它，peek 或 claim
// 被拒过就不是（每轮开始、领到名额时重新算）；状态变化（成功、进入暂停、设置变化）只唤醒并撤掉被挡下冷启动的登记，它留着、不唤醒，
// 之后空出的名额照常按到达先后交给它
func TestQuotaProbeExpansionPark(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	newRun := func(id string) *quotaProbeRun {
		run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, id, false, nil)
		run.beginSelection()
		run.beginRound()
		return run
	}
	newWaiter := func() *dispatchWaiter {
		return &dispatchWaiter{order: dispatchOrders.Add(1), wake: make(chan struct{}, 1)}
	}
	// entry 返回 waiter 在键上的登记（没有时 ok 为假）
	entry := func(waiter *dispatchWaiter) (expansion bool, ok bool) {
		guard.mu.Lock()
		defer guard.mu.Unlock()
		for _, entry := range guard.parked[quotaProbeKeyA] {
			if entry.waiter == waiter {
				return entry.expansion, true
			}
		}
		return false, false
	}
	expectEntry := func(label string, waiter *dispatchWaiter, expansion bool) {
		t.Helper()
		if got, ok := entry(waiter); !ok || got != expansion {
			t.Fatalf("%s：登记=%t 只被挡下后台扩容=%t，期望登记、%t", label, ok, got, expansion)
		}
	}
	guard.observeDaily(quotaProbeKeyA)
	holder := newRun("holder")
	if decision := holder.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：领到名额，实际 %+v", decision)
	}
	refuseExpansion := func(run *quotaProbeRun) {
		t.Helper()
		if ok, _ := run.expansion(true, "p1@example.com"); ok {
			t.Fatal("前提：名额被占着时后台扩容被拒")
		}
	}
	refuseCold := func(run *quotaProbeRun) {
		t.Helper()
		if decision := run.peek(); decision.verdict != quotaProbeWait {
			t.Fatalf("前提：名额被占着时冷启动被拒，实际 %+v", decision)
		}
	}

	// 本轮怎么被拒决定登记的种类
	cold, coldWaiter := newRun("cold"), newWaiter()
	refuseCold(cold)
	cold.park(coldWaiter)
	expectEntry("冷启动被拒", coldWaiter, false)
	expander, expanderWaiter := newRun("expander"), newWaiter()
	refuseExpansion(expander)
	expander.park(expanderWaiter)
	expectEntry("只有后台扩容被拒", expanderWaiter, true)
	claimer, claimerWaiter := newRun("claimer"), newWaiter()
	if decision := claimer.claim(); decision.verdict != quotaProbeWait {
		t.Fatalf("前提：名额被占着时领名额被拒，实际 %+v", decision)
	}
	claimer.park(claimerWaiter)
	expectEntry("现场冷启动领名额被拒", claimerWaiter, false)
	claimer.endSelection("选号结束")
	both, bothWaiter := newRun("both"), newWaiter()
	refuseCold(both)
	refuseExpansion(both)
	both.park(bothWaiter)
	expectEntry("同一轮先冷启动、后后台扩容被拒", bothWaiter, false)
	both.beginRound()
	refuseExpansion(both)
	refuseCold(both)
	both.park(bothWaiter)
	expectEntry("同一轮先后台扩容、后冷启动被拒", bothWaiter, false)
	both.beginRound()
	refuseExpansion(both)
	both.park(bothWaiter)
	expectEntry("下一轮只有后台扩容被拒（每轮开始重新算）", bothWaiter, true)
	both.endSelection("选号结束")
	granted, grantedWaiter := newRun("granted"), newWaiter()
	refuseCold(granted)
	holder.dropPending("测试")
	if decision := granted.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：空出之后领到名额，实际 %+v", decision)
	}
	refuseExpansion(granted)
	granted.park(grantedWaiter)
	expectEntry("领到名额之后只有后台扩容被拒（领到时重新算）", grantedWaiter, true)
	granted.endSelection("选号结束")
	for _, waiter := range []*dispatchWaiter{coldWaiter, expanderWaiter, claimerWaiter, bothWaiter, grantedWaiter} {
		woken(waiter)
	}
	holder = newRun("holder")
	if decision := holder.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：再领到名额，实际 %+v", decision)
	}

	// 状态变化只唤醒、撤掉被挡下冷启动的；只被挡下后台扩容的留着，之后空出的名额照常交给它
	states := []struct {
		name   string
		change func()
		after  func()
	}{
		{name: "成功", change: func() { guard.observeSuccess(quotaProbeKeyA) }, after: func() {
			guard.observeDaily(quotaProbeKeyA)
			holder = newRun("holder")
			holder.claim()
		}},
		{name: "进入暂停", change: func() { harness.trip(quotaProbeKeyA) }, after: func() {
			guard.observeSuccess(quotaProbeKeyA)
			guard.observeDaily(quotaProbeKeyA)
			holder = newRun("holder")
			holder.claim()
		}},
		{name: "设置变化", change: func() { guard.setLimit(2) }, after: func() { guard.setLimit(1) }},
	}
	for _, state := range states {
		expander.beginRound()
		refuseExpansion(expander)
		expander.park(expanderWaiter)
		cold.beginRound()
		refuseCold(cold)
		cold.park(coldWaiter)
		expectEntry(state.name+"之前", expanderWaiter, true)
		state.change()
		if !woken(coldWaiter) {
			t.Fatalf("%s 应唤醒被挡下冷启动的登记", state.name)
		}
		if _, ok := entry(coldWaiter); ok {
			t.Fatalf("%s 应撤掉被挡下冷启动的登记", state.name)
		}
		if woken(expanderWaiter) {
			t.Fatalf("%s 不应唤醒只被挡下后台扩容的登记", state.name)
		}
		expectEntry(state.name+"之后", expanderWaiter, true)
		state.after()
		holder.dropPending("测试")
		if !woken(expanderWaiter) {
			t.Fatalf("%s 之后空出的名额应交给留着的、只被挡下后台扩容的登记", state.name)
		}
		holder.endSelection("选号结束")
		holder = newRun("holder")
		if decision := holder.claim(); decision.verdict != quotaProbeClaimed {
			t.Fatalf("前提：%s 之后再领到名额，实际 %+v", state.name, decision)
		}
	}
	expander.endSelection("选号结束")
	cold.endSelection("选号结束")
	holder.endSelection("选号结束")
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if len(guard.parked) != 0 {
		t.Fatalf("选号都结束后仍有登记：%v", guard.parked)
	}
}

// TestQuotaProbeLimitSlots 5. 上限 2：领两个，第三个等；放开一个后能再领；改为 1 时等在途的降到 1 以下才能再领
func TestQuotaProbeLimitSlots(t *testing.T) {
	harness := newQuotaProbeHarness(t, 2)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	first, second := harness.claim(quotaProbeKeyA), harness.claim(quotaProbeKeyA)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
	waiter, other := harness.park(quotaProbeKeyA), harness.park(quotaProbeKeyB)
	wakes := harness.wakes.Load()
	if !guard.release(first, "测试") || harness.wakes.Load() != wakes || !woken(waiter) || woken(other) {
		t.Fatal("放开名额应只唤醒被挡在这个键上的等待者、不广播")
	}
	guard.unpark(quotaProbeKeyA, waiter)
	guard.unpark(quotaProbeKeyB, other)
	if guard.release(first, "测试") {
		t.Fatal("同一个名额只出一次结论")
	}
	third := harness.claim(quotaProbeKeyA)
	if changed, released := guard.setLimit(1); !changed || released != 0 {
		t.Fatalf("改为 1：changed=%t released=%d", changed, released)
	}
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
	guard.release(second, "测试")
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
	guard.release(third, "测试")
	if decision := harness.expectVerdict(quotaProbeKeyA, true, quotaProbeClaimed); decision.inflight != 1 || decision.limit != 1 {
		t.Fatalf("降到上限以下后应能再领：%+v", decision)
	}
}

// TestQuotaProbeStreak 6. 冷启动的账号连续 3 次每日额度失败进入暂停 2 分钟：没有证据的结论不改连续失败，不是冷启动的每日额度失败不计入
func TestQuotaProbeStreak(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	if failure := guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA); failure.streak != 1 || failure.paused {
		t.Fatalf("第 1 次：%+v", failure)
	}
	guard.release(harness.claim(quotaProbeKeyA), "限流类 429，没有每日额度证据")
	if failure := guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA); failure.streak != 2 || failure.paused {
		t.Fatalf("第 2 次（中间的没有证据不计）：%+v", failure)
	}
	guard.observeDaily(quotaProbeKeyA)
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); status.streak != 2 {
		t.Fatalf("不是冷启动的每日额度失败不计入连续失败：%+v", status)
	}
	harness.clock.Advance(time.Second)
	failure := guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	until := harness.clock.Now().Add(2 * time.Minute)
	if failure.streak != 3 || !failure.paused || failure.pause != 2*time.Minute || !failure.until.Equal(until) || failure.level != 0 {
		t.Fatalf("第 3 次应暂停 2 分钟：%+v", failure)
	}
	paused := harness.expectVerdict(quotaProbeKeyA, true, quotaProbePaused)
	if !paused.until.Equal(until) || paused.level != 0 || paused.reasonText() != "额度试探暂停中" || !paused.denied() {
		t.Fatalf("暂停中 = %+v", paused)
	}
	if status := harness.mustStatus(quotaProbeKeyA, "paused"); !status.until.Equal(until) || status.streak != 3 {
		t.Fatalf("暂停中的快照 = %+v", status)
	}
}

// TestQuotaProbeAfterPause 7. 暂停到期后只放一个试探（试探票），其余等；试探票每日额度失败重新暂停 4、8、16、30、30 分钟
func TestQuotaProbeAfterPause(t *testing.T) {
	harness := newQuotaProbeHarness(t, 3)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	for _, want := range []struct {
		pause time.Duration
		level int
	}{{4 * time.Minute, 1}, {8 * time.Minute, 2}, {16 * time.Minute, 3}, {30 * time.Minute, 4}, {30 * time.Minute, 4}} {
		harness.expire(quotaProbeKeyA)
		harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
		decision := harness.expectVerdict(quotaProbeKeyA, true, quotaProbeClaimed)
		if !decision.ticket || decision.slot.ticket == nil {
			t.Fatalf("到期后的第一个应领到试探票：%+v", decision)
		}
		// 上限 3 也只放一个
		harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
		harness.expectVerdict(quotaProbeKeyA, false, quotaProbeWait)
		harness.clock.Advance(3 * time.Second)
		failure := guard.coldFailure(decision.slot, quotaProbeKeyA)
		if !failure.paused || failure.pause != want.pause || failure.level != want.level ||
			!failure.until.Equal(harness.clock.Now().Add(want.pause)) {
			t.Fatalf("试探失败应暂停 %s（第 %d 级）：%+v", want.pause, want.level, failure)
		}
		if paused := harness.expectVerdict(quotaProbeKeyA, true, quotaProbePaused); paused.level != want.level {
			t.Fatalf("暂停中的级别 = %d，期望 %d", paused.level, want.level)
		}
	}
}

// TestQuotaProbeSuccessResetsLevel 8. 第 2 级时一次成功（不是试探）解除并清零：之后再连续 3 次失败从 2 分钟起
func TestQuotaProbeSuccessResetsLevel(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	for range 2 {
		harness.expire(quotaProbeKeyA)
		guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	}
	if status := harness.mustStatus(quotaProbeKeyA, "paused"); status.level != 2 {
		t.Fatalf("前提：第 2 级，实际 %+v", status)
	}
	if !guard.observeSuccess(quotaProbeKeyA) || guard.gate.engaged.Load() {
		t.Fatal("成功应解除暂停")
	}
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeOpen)
	harness.trip(quotaProbeKeyA)
}

// TestQuotaProbeTicketInconclusive 9. 试探票没有证据：解除暂停、回到学习期（从解除起 10 分钟），连续失败与级别保留；
// 下一次冷启动的每日额度失败按级别 +1 再暂停
func TestQuotaProbeTicketInconclusive(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	harness.expire(quotaProbeKeyA)
	ticket := harness.claim(quotaProbeKeyA)
	harness.clock.Advance(time.Minute)
	releasedAt := harness.clock.Now()
	if !guard.release(ticket, "冷启动失败") || guard.gate.State(quotaProbeKeyA) != gateNormal {
		t.Fatal("试探票没有证据应解除暂停")
	}
	status := harness.mustStatus(quotaProbeKeyA, "learning")
	if status.streak != 3 || !status.until.Equal(releasedAt.Add(10*time.Minute)) {
		t.Fatalf("回到学习期（从解除起 10 分钟，连续失败保留）：%+v", status)
	}
	harness.clock.Advance(10*time.Minute - time.Nanosecond)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	failure := guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	if !failure.paused || failure.level != 1 || failure.pause != 4*time.Minute || failure.streak != 4 {
		t.Fatalf("回到学习期后下一次失败应按级别 +1 暂停 4 分钟：%+v", failure)
	}
}

// TestQuotaProbeIdleRelease 10. 暂停到期后 10 分钟没有请求来试探：整个清掉（之后从头学习）
func TestQuotaProbeIdleRelease(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	until := harness.trip(quotaProbeKeyA)
	harness.clock.Set(until.Add(10*time.Minute - time.Nanosecond))
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	harness.clock.Set(until.Add(10 * time.Minute))
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeOpen)
	if guard.gate.engaged.Load() || guard.active.Load() != 0 {
		t.Fatal("空闲解除应清掉暂停与记录")
	}
	if failure := guard.coldFailure(nil, quotaProbeKeyA); failure.streak != 1 {
		t.Fatalf("清掉之后从头学习：%+v", failure)
	}
}

// TestQuotaProbeHardCap 11. 学习期名额认领后 5 分钟没有结论即收回，之后的放开什么也不做；试探票的兜底由闸门做
func TestQuotaProbeHardCap(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	stale := harness.claim(quotaProbeKeyA)
	harness.clock.Advance(5*time.Minute - time.Nanosecond)
	guard.observeDaily(quotaProbeKeyA)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
	harness.clock.Advance(time.Nanosecond)
	waiter := harness.park(quotaProbeKeyA)
	wakes := harness.wakes.Load()
	fresh := harness.claim(quotaProbeKeyA)
	if harness.wakes.Load() != wakes || !woken(waiter) {
		t.Fatal("收回名额应唤醒被挡在这个键上的等待者、不广播")
	}
	guard.unpark(quotaProbeKeyA, waiter)
	if guard.release(stale, "迟到") || harness.probes(quotaProbeKeyA) != 1 {
		t.Fatalf("收回之后的放开应什么也不做：probes=%d", harness.probes(quotaProbeKeyA))
	}
	guard.release(fresh, "测试")

	harness.trip(quotaProbeKeyA)
	harness.expire(quotaProbeKeyA)
	ticket := harness.claim(quotaProbeKeyA)
	harness.clock.Advance(5 * time.Minute)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	if guard.gate.State(quotaProbeKeyA) != gateNormal {
		t.Fatal("试探票超过兜底上限应由闸门解除")
	}
	harness.mustStatus(quotaProbeKeyA, "learning")
	if guard.release(ticket, "迟到") {
		t.Fatal("闸门解除后试探票的放开什么也不做")
	}
}

// TestQuotaProbeKeysIndependent 12. 号池与模型不同的键互不影响
func TestQuotaProbeKeysIndependent(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	harness.expectVerdict(quotaProbeKeyB, true, quotaProbeOpen)
	harness.expectVerdict(quotaProbeKeyC, true, quotaProbeOpen)
	guard.observeDaily(quotaProbeKeyB)
	harness.claim(quotaProbeKeyB)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbePaused)
	harness.expectVerdict(quotaProbeKeyC, true, quotaProbeOpen)
	guard.observeSuccess(quotaProbeKeyB)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbePaused)
	guard.observeSuccess(quotaProbeKeyC)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbePaused)
}

// TestQuotaProbeTripSuccessRace 13. Trip 的决定与 gate.Trip 之间来了一次成功：暂停成立后立即解除，闸门不在刹车中
func TestQuotaProbeTripSuccessRace(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.coldFailure(nil, quotaProbeKeyA)
	guard.coldFailure(nil, quotaProbeKeyA)
	hooked := 0
	guard.tripHook = func(key gateKey) {
		hooked++
		guard.observeSuccess(key)
	}
	failure := guard.coldFailure(nil, quotaProbeKeyA)
	if hooked != 1 || failure.paused || guard.gate.engaged.Load() || guard.gate.State(quotaProbeKeyA) != gateNormal {
		t.Fatalf("成功之后不应留下暂停：hook=%d %+v", hooked, failure)
	}
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeOpen)
}

// TestQuotaProbeSettingsOff 14. 改为 0：清掉学习期、暂停、名额与后台扩容的名额，返回解除数并唤醒；之后的放开什么也不做，不会再 Trip；
// 再改为 1 从头开始
func TestQuotaProbeSettingsOff(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	guard.observeDaily(quotaProbeKeyB)
	slot := harness.claim(quotaProbeKeyB)
	guard.observeDaily(quotaProbeKeyC)
	if ok, done, _ := guard.claimExpansion(quotaProbeKeyC, "mark@example.com"); !ok || done == nil {
		t.Fatal("学习期的后台扩容应领到名额")
	}
	wakes := harness.wakes.Load()
	changed, released := guard.setLimit(0)
	if !changed || released != 3 || harness.wakes.Load() <= wakes {
		t.Fatalf("改为 0：changed=%t released=%d（期望 3：1 个暂停、2 个学习期），唤醒 %d 次", changed, released, harness.wakes.Load()-wakes)
	}
	if guard.gate.engaged.Load() || guard.active.Load() != 0 || guard.markCount.Load() != 0 || len(guard.snapshot()) != 0 {
		t.Fatal("改为 0 应清掉全部状态")
	}
	if guard.release(slot, "迟到") || guard.adoptMark(quotaProbeKeyC, "mark@example.com") != nil {
		t.Fatal("关闭之后旧名额的放开与取走都什么也不做")
	}
	for range 3 {
		guard.coldFailure(nil, quotaProbeKeyA)
	}
	if guard.gate.engaged.Load() || guard.active.Load() != 0 {
		t.Fatal("关闭之后不再建立记录或暂停")
	}
	if changed, _ := guard.setLimit(0); changed {
		t.Fatal("0 改为 0 不算变化")
	}

	// Trip 的决定之后、gate.Trip 之前关闭：闸门读到已关闭，不会在关闭之后留下暂停
	guard.setLimit(1)
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeOpen)
	guard.coldFailure(nil, quotaProbeKeyA)
	guard.coldFailure(nil, quotaProbeKeyA)
	guard.tripHook = func(gateKey) { guard.setLimit(0) }
	if failure := guard.coldFailure(nil, quotaProbeKeyA); failure.paused || guard.gate.engaged.Load() {
		t.Fatalf("关闭之后不应再 Trip：%+v", failure)
	}
	guard.tripHook = nil
	guard.setLimit(1)
	guard.observeDaily(quotaProbeKeyA)
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); status.streak != 0 || status.level != 0 {
		t.Fatalf("再开启从头开始：%+v", status)
	}

	// 只有学习期（闸门里没有任何键）时改为 0：闸门的解除没有事件、不唤醒，由 setLimit 自己唤醒排队的请求一次
	wakes = harness.wakes.Load()
	if changed, released := guard.setLimit(0); !changed || released != 1 || harness.wakes.Load() != wakes+1 {
		t.Fatalf("只有学习期时改为 0：changed=%t released=%d，唤醒 %d 次，期望解除 1 个、唤醒 1 次", changed, released,
			harness.wakes.Load()-wakes)
	}
}

// TestQuotaProbeBorrowedIgnored 15. 补充池借来的租约：成功不结束主号池的学习期，每日额度失败也不刷新；租约领到的名额放开
func TestQuotaProbeBorrowedIgnored(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	pool, _ := testAccountPool(t, "extra@example.com")
	guard.observeDaily(quotaProbeKeyA)
	run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-borrowed", false, nil)
	run.beginSelection()
	if decision := run.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：领到名额，实际 %+v", decision)
	}
	run.beginAttempt()
	run.bind(quotaProbeLease(t, pool, "extra@example.com"), true)
	if harness.probes(quotaProbeKeyA) != 0 {
		t.Fatal("借来的租约应放开名额")
	}
	harness.clock.Advance(time.Minute)
	run.daily()
	run.succeeded()
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); !status.until.Equal(gateTestStart.Add(10 * time.Minute)) {
		t.Fatalf("借来的租约的观测不应记：%+v", status)
	}
}

// TestQuotaProbeConcurrency 16. 64 个协程随机领名额、出结论（-race）：0 ≤ probes ≤ 上限，每一段暂停最多一张试探票；全部结束后没有名额在途
func TestQuotaProbeConcurrency(t *testing.T) {
	harness := newQuotaProbeHarness(t, 2)
	guard := harness.guard
	var violations atomic.Int64
	var tickets sync.Map
	check := func() {
		guard.mu.Lock()
		if rec := guard.keys[quotaProbeKeyA]; rec != nil && (rec.probes < 0 || rec.probes > 2) {
			violations.Add(1)
		}
		guard.mu.Unlock()
	}
	var group sync.WaitGroup
	for worker := range 64 {
		group.Go(func() {
			random := rand.New(rand.NewPCG(uint64(worker), 7))
			for range 200 {
				if random.IntN(10) == 0 {
					harness.clock.Advance(time.Duration(random.IntN(90)) * time.Second)
				}
				if random.IntN(8) == 0 {
					guard.observeDaily(quotaProbeKeyA)
				}
				decision := guard.decide(quotaProbeKeyA, true)
				check()
				if decision.verdict != quotaProbeClaimed {
					continue
				}
				if decision.slot.ticket != nil {
					if _, loaded := tickets.LoadOrStore(decision.slot.ticket.epoch, decision.slot.ticket.id); loaded {
						violations.Add(1)
					}
				}
				switch random.IntN(5) {
				case 0, 1:
					guard.coldFailure(decision.slot, quotaProbeKeyA)
				case 2:
					guard.conclude(decision.slot, true)
					guard.observeSuccess(quotaProbeKeyA)
				default:
					guard.release(decision.slot, "测试")
				}
				check()
			}
		})
	}
	group.Wait()
	if violations.Load() != 0 {
		t.Fatalf("不变量被违反 %d 次", violations.Load())
	}
	if probes := harness.probes(quotaProbeKeyA); probes > 0 {
		t.Fatalf("全部结束后不应有名额在途：%d", probes)
	}
}

// TestQuotaProbeLongPauseRetention 17. 长暂停期间（第 3 级 16 分钟，期间 12 分钟没有任何观测、清理照常）记录不删、级别不丢：
// 到期后的试探票没有证据回到学习期（连续失败保留），下一次冷启动的每日额度失败按第 4 级暂停 30 分钟
func TestQuotaProbeLongPauseRetention(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	for range 3 {
		harness.expire(quotaProbeKeyA)
		guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	}
	if status := harness.mustStatus(quotaProbeKeyA, "paused"); status.level != 3 || status.until.Sub(harness.clock.Now()) != 16*time.Minute {
		t.Fatalf("前提：第 3 级 16 分钟，实际 %+v", status)
	}
	for range 12 {
		harness.clock.Advance(time.Minute)
		guard.sweep()
		harness.expectVerdict(quotaProbeKeyA, false, quotaProbePaused)
	}
	if status := harness.mustStatus(quotaProbeKeyA, "paused"); status.level != 3 {
		t.Fatalf("长暂停期间级别不丢：%+v", status)
	}
	harness.expire(quotaProbeKeyA)
	guard.release(harness.claim(quotaProbeKeyA), "冷启动失败")
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); status.streak < 3 || status.level != 3 {
		t.Fatalf("没有证据回到学习期，连续失败与级别保留：%+v", status)
	}
	failure := guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	if !failure.paused || failure.level != 4 || failure.pause != 30*time.Minute {
		t.Fatalf("应按第 4 级暂停 30 分钟：%+v", failure)
	}
}

// TestQuotaProbeMarks 18. 后台扩容占的名额：同一键、同一账号第一次用上时归那次尝试；先被其他键用了即放开；扩容没有启动 Worker 时放开；
// Worker 就绪后 30 秒没有用上即收回；暂停到期后扩容领到的试探票同样收回（交还闸门）
func TestQuotaProbeMarks(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	ok, done, decision := guard.claimExpansion(quotaProbeKeyA, "a@example.com")
	if !ok || done == nil || decision.verdict != quotaProbeClaimed || guard.markCount.Load() != 1 {
		t.Fatalf("学习期的后台扩容应领到名额：ok=%t %+v", ok, decision)
	}
	if ok, _, denied := guard.claimExpansion(quotaProbeKeyA, "b@example.com"); ok || denied.verdict != quotaProbeWait {
		t.Fatalf("名额已满时不放行后台扩容：%+v", denied)
	}
	// 另一个键先用了这个账号：放开（没有额度证据）
	if guard.adoptMark(quotaProbeKeyB, "a@example.com") != nil || guard.markCount.Load() != 0 || harness.probes(quotaProbeKeyA) != 0 {
		t.Fatal("另一个键先用了账号时应放开名额")
	}
	done(nil)
	// 同一键：归那次尝试，在它出结论之前名额仍占着
	_, _, decision = guard.claimExpansion(quotaProbeKeyA, "b@example.com")
	if slot := guard.adoptMark(quotaProbeKeyA, "b@example.com"); slot != decision.slot || guard.markCount.Load() != 0 {
		t.Fatal("同一键第一次用上账号时应取走名额")
	}
	harness.expectVerdict(quotaProbeKeyA, true, quotaProbeWait)
	guard.release(decision.slot, "测试")
	// 扩容没有启动 Worker（不论什么错误）：放开，只唤醒被挡在这个键上的等待者、不广播（发起扩容的选号在等这次扩容，没有登记）
	for _, failure := range []error{errors.New("WAA Worker 启动失败"), errAccountWorkerCapacity, errEgressColdStartPaused,
		errAccountWorkerOpening, errAccountWorkerCleanupPending, errProxyPoolPortPaused} {
		_, done, _ = guard.claimExpansion(quotaProbeKeyA, "c@example.com")
		waiter := harness.park(quotaProbeKeyA)
		wakes := harness.wakes.Load()
		done(failure)
		if harness.probes(quotaProbeKeyA) != 0 || guard.markCount.Load() != 0 || harness.wakes.Load() != wakes || !woken(waiter) {
			t.Fatalf("扩容没有启动 Worker（%v）时应放开名额、只唤醒登记的等待者（广播 %d 次）", failure, harness.wakes.Load()-wakes)
		}
		guard.unpark(quotaProbeKeyA, waiter)
	}
	// Worker 就绪后 30 秒没有用上：收回
	_, done, _ = guard.claimExpansion(quotaProbeKeyA, "d@example.com")
	done(nil)
	harness.clock.Advance(30*time.Second - time.Nanosecond)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeWait)
	harness.clock.Advance(time.Nanosecond)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	if guard.markCount.Load() != 0 || guard.adoptMark(quotaProbeKeyA, "d@example.com") != nil {
		t.Fatal("收回后账号上不再有名额")
	}
	// 暂停到期后扩容领到试探票：就绪后 30 秒没有用上，交还闸门（解除、回到学习期）
	harness.trip(quotaProbeKeyA)
	harness.expire(quotaProbeKeyA)
	ok, done, decision = guard.claimExpansion(quotaProbeKeyA, "e@example.com")
	if !ok || !decision.ticket {
		t.Fatalf("到期后的后台扩容应领到试探票：%+v", decision)
	}
	done(nil)
	harness.clock.Advance(30 * time.Second)
	harness.expectVerdict(quotaProbeKeyA, false, quotaProbeClaimable)
	if guard.gate.State(quotaProbeKeyA) != gateNormal {
		t.Fatal("收回的试探票应交还闸门")
	}
	harness.mustStatus(quotaProbeKeyA, "learning")
}

// TestQuotaProbeStepRace 19. 闸门一步之后、学习期一步之前进入暂停：不占学习期名额，结论为暂停或等结果
func TestQuotaProbeStepRace(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	hooked := false
	guard.stepHook = func(key gateKey) {
		if !hooked {
			hooked = true
			guard.gate.Trip(key, 0)
		}
	}
	decision := guard.decide(quotaProbeKeyA, true)
	if decision.verdict != quotaProbePaused && decision.verdict != quotaProbeWait {
		t.Fatalf("闸门在两步之间变化时应为暂停或等结果：%+v", decision)
	}
	if !hooked || harness.probes(quotaProbeKeyA) != 0 {
		t.Fatalf("不应占学习期名额：probes=%d", harness.probes(quotaProbeKeyA))
	}
}

// TestQuotaProbeColdMarker 20. 冷启动的标记取得租约时消费：promoted 之后的第一次 bind 是冷启动，同账号的下一次 bind 不是
func TestQuotaProbeColdMarker(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	pool, _ := testAccountPool(t, "cold@example.com")
	lease := quotaProbeLease(t, pool, "cold@example.com")
	run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-cold", false, nil)
	run.beginAttempt()
	run.beginSelection()
	run.promoted("cold@example.com")
	run.bind(lease, false)
	run.daily()
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); status.streak != 1 {
		t.Fatalf("冷启动的尝试应计入连续失败：%+v", status)
	}
	run.endAttempt(errors.New("每日额度"))
	// 同账号换通道再试：新的一次 bind，不再是冷启动
	run.beginAttempt()
	run.bind(lease, false)
	run.daily()
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); status.streak != 1 {
		t.Fatalf("同账号的下一次尝试不是冷启动：%+v", status)
	}
}

// TestQuotaProbeEvents 21. P3 的事件：进入与退出学习期、暂停、试探失败、解除、清掉；选号被挡下每次选号只记一次
func TestQuotaProbeEvents(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	kinds := func() []quotaProbeEventKind {
		var kinds []quotaProbeEventKind
		for _, event := range harness.takeEvents() {
			kinds = append(kinds, event.kind)
		}
		return kinds
	}
	guard.observeDaily(quotaProbeKeyA)
	if got := kinds(); !slices.Equal(got, []quotaProbeEventKind{quotaProbeLearningStarted}) {
		t.Fatalf("进入学习期的事件 = %v", got)
	}
	harness.trip(quotaProbeKeyA)
	if got := kinds(); !slices.Equal(got, []quotaProbeEventKind{quotaProbeTripped}) {
		t.Fatalf("暂停的事件 = %v", got)
	}
	harness.expire(quotaProbeKeyA)
	guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	if got := kinds(); !slices.Equal(got, []quotaProbeEventKind{quotaProbeProbeFailed}) {
		t.Fatalf("试探失败的事件 = %v", got)
	}
	harness.expire(quotaProbeKeyA)
	guard.release(harness.claim(quotaProbeKeyA), "冷启动失败")
	events := harness.takeEvents()
	if len(events) != 2 || events[0].kind != quotaProbeReleased || events[0].why != "冷启动失败" ||
		events[1].kind != quotaProbeReleased || events[1].why != "试探没有额度证据（冷启动失败）" {
		t.Fatalf("试探票没有证据的事件 = %+v", events)
	}

	run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-events", false, nil)
	run.beginSelection()
	slot := harness.claim(quotaProbeKeyA)
	harness.takeEvents()
	for range 3 {
		run.noteDenied(run.peek())
	}
	if got := kinds(); !slices.Equal(got, []quotaProbeEventKind{quotaProbeBlocked}) {
		t.Fatalf("同一次选号只记一次拦下：%v", got)
	}
	run.beginSelection()
	run.noteDenied(run.peek())
	run.noteDenied(quotaProbeDecision{verdict: quotaProbeClaimable})
	if got := kinds(); !slices.Equal(got, []quotaProbeEventKind{quotaProbeBlocked}) {
		t.Fatalf("下一次选号再记一次：%v", got)
	}
	guard.release(slot, "测试")
	harness.takeEvents()
	guard.observeSuccess(quotaProbeKeyA)
	events = harness.takeEvents()
	if len(events) != 1 || events[0].kind != quotaProbeLearningEnded || events[0].why != "成功" {
		t.Fatalf("成功的事件 = %+v", events)
	}
	guard.observeDaily(quotaProbeKeyA)
	harness.takeEvents()
	guard.setLimit(0)
	if got := kinds(); !slices.Equal(got, []quotaProbeEventKind{quotaProbeCleared}) {
		t.Fatalf("设置关闭的事件 = %v", got)
	}
}

// TestQuotaProbeRunTimeline 运行写的请求时间线（规格第 7 节）：领名额、试探票与后台扩容的试探行，失败、成功与放开名额的行，
// 后台扩容被跳过每次选号只写一行
func TestQuotaProbeRunTimeline(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	pool, _ := testAccountPool(t, "p1@example.com", "p2@example.com", "p3@example.com")
	notes := &quotaProbeNotes{}
	newRun := func() *quotaProbeRun {
		return guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-timeline", false, notes.note)
	}
	model := " | 模型=" + testRuntimeModel + " | 号池=默认"
	guard.observeDaily(quotaProbeKeyA)

	// 学习期名额：领到、冷启动、绑定，失败计入连续失败
	run := newRun()
	run.beginSelection()
	run.beginAttempt()
	run.claim()
	run.promoted("p1@example.com")
	run.bind(quotaProbeLease(t, pool, "p1@example.com"), false)
	run.daily()
	want := []string{
		"INFO 额度试探：冷启动账号作为试探" + model + " | 在途=1/1 | 连续失败=0",
		"WARN 额度试探失败（每日额度用完）| 连续失败=1" + model,
	}
	if got := notes.take(); !slices.Equal(got, want) {
		t.Fatalf("学习期名额的时间线 = %q\n期望 %q", got, want)
	}
	// 后台扩容：领到名额写一行；名额满了每次选号只写一行
	other := newRun()
	other.beginSelection()
	ok, done := other.expansion(true, "p2@example.com")
	if !ok || done == nil {
		t.Fatal("后台扩容应领到名额")
	}
	blocked := newRun()
	blocked.beginSelection()
	for range 3 {
		if ok, _ := blocked.expansion(true, "p3@example.com"); ok {
			t.Fatal("名额已满时不应放行后台扩容")
		}
	}
	if ok, done := blocked.expansion(false, "p3@example.com"); !ok || done != nil {
		t.Fatal("不受限时放行、没有回调")
	}
	want = []string{
		"INFO 额度试探：后台扩容账号作为试探 | 账号=p2@example.com" + model + " | 在途=1/1",
		"INFO 额度试探进行中，不为该模型后台扩容，等已有 Worker 空出" + model,
	}
	if got := notes.take(); !slices.Equal(got, want) {
		t.Fatalf("后台扩容的时间线 = %q\n期望 %q", got, want)
	}
	done(nil)
	// 后台扩容的账号第一次被这个键用上：作为试探；成功退出学习期
	first := newRun()
	first.beginAttempt()
	first.bind(quotaProbeLease(t, pool, "p2@example.com"), false)
	first.succeeded()
	want = []string{
		"INFO 额度试探：后台扩容的账号第一次使用，作为试探" + model,
		"INFO 额度试探成功，退出学习期" + model,
	}
	if got := notes.take(); !slices.Equal(got, want) {
		t.Fatalf("后台扩容的账号的时间线 = %q\n期望 %q", got, want)
	}
	// 暂停中：后台扩容跳过；到期后的试探票没有证据，放开名额
	harness.trip(quotaProbeKeyA)
	paused := newRun()
	paused.beginSelection()
	paused.expansion(true, "p3@example.com")
	harness.expire(quotaProbeKeyA)
	ticket := newRun()
	ticket.beginSelection()
	ticket.beginAttempt()
	ticket.claim()
	ticket.promoted("p3@example.com")
	ticket.bind(quotaProbeLease(t, pool, "p3@example.com"), false)
	ticket.endAttempt(context.DeadlineExceeded)
	ticket.settle("请求超时")
	want = []string{
		"INFO 额度试探暂停中，不为该模型后台扩容，等已有 Worker 空出" + model,
		"INFO 额度试探：暂停到期，冷启动账号作为试探" + model + " | 级别=0",
		"INFO 额度试探没有额度证据，放开名额 | 原因=请求超时",
	}
	if got := notes.take(); !slices.Equal(got, want) {
		t.Fatalf("试探票的时间线 = %q\n期望 %q", got, want)
	}
	// 领到名额、选号没有冷启动（取得的是已有 Worker）：放开
	stray := newRun()
	stray.beginSelection()
	stray.claim()
	stray.dropPending("账号忙碌")
	stray.claim()
	stray.bind(quotaProbeLease(t, pool, "p1@example.com"), false)
	want = []string{
		"INFO 额度试探没有额度证据，放开名额 | 原因=账号忙碌",
		"INFO 额度试探没有额度证据，放开名额 | 原因=选号没有冷启动",
	}
	if got := notes.take(); !slices.Equal(got, want) {
		t.Fatalf("没有冷启动的时间线 = %q\n期望 %q", got, want)
	}
	// 放开名额（冷启动失败、账号忙碌）：不广播，只唤醒被挡下、登记了等待的选号；放开的选号自己本轮领到了名额、没有登记，不被唤醒
	self := newRun()
	self.beginSelection()
	self.beginRound()
	if decision := self.claim(); decision.verdict != quotaProbeClaimed {
		t.Fatalf("前提：领到名额，实际 %+v", decision)
	}
	waiting := newRun()
	waiting.beginSelection()
	waiting.beginRound()
	if decision := waiting.claim(); decision.verdict != quotaProbeWait {
		t.Fatalf("前提：名额被占着，实际 %+v", decision)
	}
	selfWaiter := &dispatchWaiter{wake: make(chan struct{}, 1)}
	waitingWaiter := &dispatchWaiter{wake: make(chan struct{}, 1)}
	self.park(selfWaiter)
	waiting.park(waitingWaiter)
	wakes := harness.wakes.Load()
	self.dropPending("冷启动失败：Worker 容量已满")
	if harness.wakes.Load() != wakes || harness.probes(quotaProbeKeyA) != 0 || woken(selfWaiter) || !woken(waitingWaiter) {
		t.Fatalf("放开名额：广播 %d 次、在途 %d、自己被唤醒=%t，期望 0 次、0、假，被挡的选号被唤醒", harness.wakes.Load()-wakes,
			harness.probes(quotaProbeKeyA), woken(selfWaiter))
	}
	if got, want := notes.take(), []string{"INFO 额度试探没有额度证据，放开名额 | 原因=冷启动失败：Worker 容量已满"}; !slices.Equal(got, want) {
		t.Fatalf("放开名额的时间线 = %q\n期望 %q", got, want)
	}
	// 下一轮开始撤掉登记：之后的空出不再唤醒它
	waiting.beginRound()
	again := harness.claim(quotaProbeKeyA)
	guard.release(again, "测试")
	if woken(waitingWaiter) {
		t.Fatal("下一轮开始后不应再被唤醒")
	}
	self.endSelection("选号结束")
	waiting.endSelection("选号结束")
	guard.mu.Lock()
	parked := len(guard.parked)
	guard.mu.Unlock()
	if parked != 0 {
		t.Fatalf("选号结束后仍有 %d 个键登记着等待", parked)
	}
}

// TestQuotaProbeBindAfterOff 领到名额、冷启动成功之后、取得租约之前功能被关闭（或关了又开）：名额已作废，bind 不再写试探行；
// 关闭时这次尝试的观测与放开什么也不写，关了又开时这次尝试仍是冷启动（每日额度失败计入新记录的连续失败）
func TestQuotaProbeBindAfterOff(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	pool, _ := testAccountPool(t, "p1@example.com", "p2@example.com")
	notes := &quotaProbeNotes{}
	model := " | 模型=" + testRuntimeModel + " | 号池=默认"
	claimed := func(account string) *quotaProbeRun {
		t.Helper()
		guard.observeDaily(quotaProbeKeyA)
		run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-bind-off", false, notes.note)
		run.beginSelection()
		run.beginAttempt()
		if decision := run.claim(); decision.verdict != quotaProbeClaimed {
			t.Fatalf("前提：领到名额，实际 %+v", decision)
		}
		run.promoted(account)
		return run
	}
	// 关闭：不写试探行；每日额度失败、放开与收尾都什么也不写
	run := claimed("p1@example.com")
	guard.setLimit(0)
	run.bind(quotaProbeLease(t, pool, "p1@example.com"), false)
	run.daily()
	run.endAttempt(nil)
	run.settle("请求成功")
	if got := notes.take(); len(got) != 0 {
		t.Fatalf("关闭之后的时间线 = %q，期望没有额度试探的行", got)
	}
	// 关了又开：旧名额不写试探行；这次尝试仍是冷启动，每日额度失败计入新记录
	guard.setLimit(1)
	run = claimed("p2@example.com")
	guard.setLimit(0)
	guard.setLimit(1)
	run.bind(quotaProbeLease(t, pool, "p2@example.com"), false)
	run.daily()
	if got, want := notes.take(), []string{"WARN 额度试探失败（每日额度用完）| 连续失败=1" + model}; !slices.Equal(got, want) {
		t.Fatalf("关了又开之后的时间线 = %q\n期望 %q", got, want)
	}
	if status := harness.mustStatus(quotaProbeKeyA, "learning"); status.streak != 1 || status.inflight != 0 {
		t.Fatalf("关了又开之后的快照 = %+v，期望连续失败 1、没有在途", status)
	}
}

// TestQuotaProbeRunErrors 暂停中的错误（Retry-After 取暂停到期与更早结束冷却的候选中较早者，至少 1 秒后）、试探进行中立即返回的错误、
// 拒绝的识别与日志文案
func TestQuotaProbeRunErrors(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	until := harness.trip(quotaProbeKeyA)
	run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-errors", false, nil)
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Pool: aistudio.PoolScopeNormal}
	now := harness.clock.Now()
	for _, test := range []struct {
		name     string
		earliest time.Time
		want     time.Time
	}{
		{name: "没有冷却的候选", want: until},
		{name: "候选更早结束冷却", earliest: now.Add(10 * time.Second), want: now.Add(10 * time.Second)},
		{name: "候选更晚结束冷却", earliest: until.Add(time.Minute), want: until},
		{name: "候选已经结束冷却", earliest: now.Add(-time.Second), want: until},
		{name: "不到 1 秒", earliest: now.Add(100 * time.Millisecond), want: now.Add(time.Second)},
	} {
		if decision := run.peek(); decision.verdict != quotaProbePaused {
			t.Fatalf("%s：前提为暂停中，实际 %+v", test.name, decision)
		}
		err := run.pausedError(selection, test.earliest)
		var quota *aistudio.PrimaryQuotaError
		if !errors.As(err, &quota) || quota.Kind != aistudio.QuotaFailProbePause || quota.Reason != aistudio.QuotaReasonProbePaused ||
			!quota.Until.Equal(test.want) || quota.ModelID != testRuntimeModel || !quotaProbeDenied(err) {
			t.Fatalf("%s：暂停中的错误 = %+v，期望 Until %s", test.name, quota, test.want)
		}
		if !run.lastDecision.until.Equal(until) {
			t.Fatalf("%s：最近一次判断应记下暂停到期 %s，实际 %s", test.name, until, run.lastDecision.until)
		}
	}
	quota := run.pausedError(selection, time.Time{}).(*aistudio.PrimaryQuotaError)
	quota.QuotaHits, quota.Accounts, quota.Elapsed = 2, 3, 1500*time.Millisecond
	message := quotaProbePausedMessage(quota, run.lastDecision, quotaEndReturn)
	if !strings.HasPrefix(message, "额度试探暂停中，不为该模型冷启动，立即返回 429 | 模型="+testRuntimeModel+" | 号池=默认 | 恢复="+
		overloadClockText(until)+" | 级别=0 | 额度失败=2 | 尝试账号=3 | 总耗时=1.5s | 建议重试=") {
		t.Fatalf("暂停中的日志 = %q", message)
	}
	if fallback := quotaProbePausedMessage(quota, run.lastDecision, quotaEndFallback); !strings.Contains(fallback, "，"+modelFallbackEnding+" | ") {
		t.Fatalf("交给 MODEL_FALLBACKS 时的结尾 = %q", fallback)
	}
	if resumed := quotaProbePausedMessage(quota, run.lastDecision, quotaEndResume); !strings.Contains(resumed, "，"+resumeSwitchEnding+" | ") {
		t.Fatalf("带着续写状态时的结尾 = %q", resumed)
	}
	if defensive := primaryQuotaMessage(quota, quotaEndReturn); strings.Contains(defensive, "恢复=") || strings.Contains(defensive, "级别=") ||
		!strings.HasPrefix(defensive, "额度试探暂停中，不为该模型冷启动，立即返回 429 | 模型="+testRuntimeModel+" | 号池=默认 | 额度失败=2") {
		t.Fatalf("primaryQuotaMessage 的兜底 = %q", defensive)
	}

	busy := run.waitBusyError(selection).(*aistudio.CapacityBusyError)
	if busy.Reason != waitReasonQuotaProbe || busy.Limit != 0 || !busy.Until.Equal(now.Add(5*time.Second)) {
		t.Fatalf("试探进行中立即返回的错误 = %+v", busy)
	}
	busy.Elapsed = 1200 * time.Millisecond
	if got := quotaProbeQueueMessage(busy, nil, quotaEndReturn); got != "其他模型排队上限已关闭（OTHER_QUEUE_WAIT=0），额度试探进行中不排队，立即返回 429 | 原因=等待额度试探结果 | 总耗时=1.2s" {
		t.Fatalf("没有排队上限时的日志 = %q", got)
	}
	budget := &leaseWaitBudget{limit: 10 * time.Second}
	exceeded := &aistudio.CapacityBusyError{Reason: waitReasonQuotaProbe, Limit: 10 * time.Second, Waited: 10 * time.Second, Elapsed: 12 * time.Second, Attempt: 1}
	if got := quotaProbeQueueMessage(exceeded, budget, quotaEndFallback); got != "主用模型排队超过 10s，"+modelFallbackEnding+" | 原因=等待额度试探结果 | 已排队=10s | 总耗时=12s | 尝试=1" {
		t.Fatalf("排队超限的日志 = %q", got)
	}
	if got := quotaProbeQueueMessage(exceeded, budget, quotaEndResume); got != "主用模型排队超过 10s，"+resumeSwitchEnding+" | 原因=等待额度试探结果 | 已排队=10s | 总耗时=12s | 尝试=1" {
		t.Fatalf("带着续写状态时排队超限的日志 = %q", got)
	}
	// 出口限流不交给 MODEL_FALLBACKS（照写立即返回 429），带着续写状态时同样不写
	egress := &aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailEgress, Reason: aistudio.QuotaReasonEgress, Egress: "direct", Until: now.Add(5 * time.Second)}
	if got := primaryQuotaMessage(egress, quotaEndFallback); !strings.HasPrefix(got, "上游出口限流，换号已达上限，立即返回 429 | ") {
		t.Fatalf("出口限流交给 MODEL_FALLBACKS 的口径 = %q", got)
	}
	if got := primaryQuotaMessage(egress, quotaEndResume); !strings.HasPrefix(got, "上游出口限流，换号已达上限，"+resumeSwitchEnding+" | ") {
		t.Fatalf("出口限流带着续写状态 = %q", got)
	}
	// 原有的排队超限文案逐字不变
	if got := queueExceededMessage(exceeded, false); got != "其他模型排队超过 10s，立即返回 429 | 原因=等待额度试探结果 | 已排队=10s | 总耗时=12s | 尝试=1" {
		t.Fatalf("queueExceededMessage = %q", got)
	}
	exceeded.Limit = 0
	if got := queueExceededMessage(exceeded, true); got != "主用模型不排队，立即返回 429 | 原因=等待额度试探结果 | 总耗时=12s | 尝试=1" {
		t.Fatalf("queueExceededMessage（不排队）= %q", got)
	}
	// queueExceededMessage 保持原来的写法（不经 queueExceededMessageWith）：两份格式结尾为“立即返回 429”时逐字相同
	for _, limit := range []time.Duration{0, 10 * time.Second} {
		for _, primary := range []bool{false, true} {
			exceeded.Limit = limit
			if with, plain := queueExceededMessageWith(exceeded, primary, "立即返回 429"), queueExceededMessage(exceeded, primary); with != plain {
				t.Fatalf("上限 %s 主用 %t：queueExceededMessageWith = %q，queueExceededMessage = %q", limit, primary, with, plain)
			}
		}
	}

	for _, test := range []struct {
		err  error
		want bool
	}{
		{err: &noImmediateLeaseError{reason: "额度试探进行中"}, want: true},
		{err: &noImmediateLeaseError{reason: "额度试探暂停中"}, want: true},
		{err: &noImmediateLeaseError{reason: primaryQuotaReasonNoWarm}, want: false},
		{err: &aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailSwitchLimit}, want: false},
		{err: busy, want: false},
		{err: nil, want: false},
	} {
		if got := quotaProbeDenied(test.err); got != test.want {
			t.Fatalf("quotaProbeDenied(%v) = %t", test.err, got)
		}
	}
	if got := quotaProbeSettingsLine(2, 0); got != "额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=2（学习期每个号池每个模型同时最多 2 个冷启动试探）" {
		t.Fatalf("设置行 = %q", got)
	}
	if got := quotaProbeSettingsLine(0, 3); got != "额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=0 | 已关闭（与旧版相同） | 解除 3 个学习期或暂停" {
		t.Fatalf("关闭的设置行 = %q", got)
	}
}

// TestQuotaProbeSettleWhy 名额没有证据就结束的原因摘要；过载刹车的试探被额度试探挡下时同样写明（过载刹车按没有过载证据解除）
func TestQuotaProbeSettleWhy(t *testing.T) {
	rate := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted"}
	overloaded := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "high demand"}
	paused := &aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailProbePause, Reason: aistudio.QuotaReasonProbePaused}
	waiting := &aistudio.CapacityBusyError{Reason: waitReasonQuotaProbe}
	for _, test := range []struct {
		err  error
		want string
	}{
		{err: nil, want: "请求成功"},
		{err: context.Canceled, want: "请求已取消"},
		{err: context.DeadlineExceeded, want: "请求超时"},
		{err: rate, want: "限流类 429，没有每日额度证据"},
		{err: overloaded, want: "模型过载（协议错误码 14），没有额度证据"},
		{err: aistudio.ErrAccountCoolingDown, want: "发出前已冷却"},
		{err: errEgressColdStartPaused, want: "出口暂停冷启动"},
		{err: errAccountWorkerCapacity, want: "Worker 容量已满"},
		{err: errAccountWorkerOpening, want: "冷启动失败"},
		{err: paused, want: "额度试探暂停中"},
		{err: errors.New(strings.Repeat("长", 80)), want: "其他失败：" + strings.Repeat("长", 60) + "…"},
	} {
		if got := quotaProbeSettleWhy(test.err); got != test.want {
			t.Fatalf("quotaProbeSettleWhy(%v) = %q，期望 %q", test.err, got, test.want)
		}
	}
	if got := overloadSettleWhy(paused); got != "额度试探暂停中" {
		t.Fatalf("overloadSettleWhy（暂停中）= %q", got)
	}
	if got := overloadSettleWhy(waiting); got != "等待额度试探结果" {
		t.Fatalf("overloadSettleWhy（等试探结果）= %q", got)
	}
	if got := overloadSettleWhy(&aistudio.CapacityBusyError{Reason: "账号全部忙碌"}); got != "号池繁忙" {
		t.Fatalf("overloadSettleWhy（其他号池繁忙）= %q", got)
	}
	if got := overloadSettleWhy(&aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailSwitchLimit}); got != "额度不足" {
		t.Fatalf("overloadSettleWhy（其他额度不足）= %q", got)
	}
}

// TestQuotaProbeBypassAndGates 受不受限：排查与指定账号的请求、固定账号、补充池的重放与标记不受限的选号（输入超限的重试）都不受限
func TestQuotaProbeBypassAndGates(t *testing.T) {
	harness := newQuotaProbeHarness(t, 1)
	guard := harness.guard
	ctx := context.Background()
	run := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req", false, nil)
	bypass := guard.begin(aistudio.PoolScopeNormal, testRuntimeModel, "req-trace", true, nil)
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Pool: aistudio.PoolScopeNormal}
	scoped := withQuotaProbeRun(ctx, run)
	if quotaProbeRunFrom(scoped) != run || !run.gates(scoped, selection, false) {
		t.Fatal("普通选号受限")
	}
	if bypass.gates(ctx, selection, false) || run.gates(scoped, selection, true) ||
		run.gates(scoped, aistudio.AccountSelection{ModelID: testRuntimeModel, Pool: aistudio.PoolScopeExtra}, false) {
		t.Fatal("排查、固定账号与补充池的重放不受限")
	}
	if marked := withQuotaProbeBypass(scoped); !quotaProbeBypassed(marked) || run.gates(marked, selection, false) {
		t.Fatal("标记不受限的选号不受限")
	}
	if run.engaged() {
		t.Fatal("没有记录时不在学习期")
	}
	guard.observeDaily(quotaProbeKeyA)
	if !run.engaged() {
		t.Fatal("学习期中 engaged 为真")
	}
	guard.setLimit(0)
	if run.gates(scoped, selection, false) || run.engaged() {
		t.Fatal("运行中途关闭后不再受限")
	}
}

// TestQuotaProbeGuardWiring 生成服务的额度试探：测试直接构造的服务在第一次使用时建立（上限 0），唤醒接到 Worker 管理器
func TestQuotaProbeGuardWiring(t *testing.T) {
	service, _ := firstEventTestService(t, nil, 0, "wire@example.com")
	guard := service.quotaProbeGuard()
	if guard != service.quotaProbeGuard() || guard.limitValue() != 0 || guard.wake == nil {
		t.Fatal("直接构造的服务应建立关闭的额度试探，唤醒已接上")
	}
	changed := service.workers.schedulingChanged()
	guard.wake()
	select {
	case <-changed:
	default:
		t.Fatal("额度试探的唤醒应唤醒排队的请求")
	}
	if changed, released := service.setQuotaProbeLimit(2); !changed || released != 0 || guard.limitValue() != 2 {
		t.Fatalf("setQuotaProbeLimit：changed=%t released=%d limit=%d", changed, released, guard.limitValue())
	}
	// 没有 Worker 管理器的服务同样安全
	bare := &trackedService{}
	bare.quotaProbeGuard().wakeUp()
}

// TestExpandInBackgroundThen 后台扩容结束时在关闭通道之前调用回调，带上 ensureWorker 的结果（这里是不存在的账号，不启动浏览器）；
// 回调为 nil 时与 expandInBackground 相同
func TestExpandInBackgroundThen(t *testing.T) {
	service, _ := firstEventTestService(t, nil, 0, "expand@example.com")
	var got atomic.Pointer[error]
	called := make(chan struct{})
	done := service.workers.expandInBackgroundThen("missing@example.com", testRuntimeModel, func(err error) {
		got.Store(&err)
		close(called)
	})
	<-done
	select {
	case <-called:
	default:
		t.Fatal("回调应在通道关闭之前调用")
	}
	if err := got.Load(); err == nil || *err == nil {
		t.Fatal("不存在的账号扩容应把错误交给回调")
	}
	<-service.workers.expandInBackgroundThen("missing@example.com", testRuntimeModel, nil)
	<-service.workers.expandInBackground("missing@example.com", testRuntimeModel)
}

// TestQuotaProbeTicketReturnWakes 试探票交还闸门、回到学习期时按空着的名额数唤醒登记的等待者（上限 2：先到的两个），不全部唤醒
func TestQuotaProbeTicketReturnWakes(t *testing.T) {
	harness := newQuotaProbeHarness(t, 2)
	guard := harness.guard
	harness.trip(quotaProbeKeyA)
	harness.expire(quotaProbeKeyA)
	ticket := harness.claim(quotaProbeKeyA)
	waiters := []*dispatchWaiter{harness.park(quotaProbeKeyA), harness.park(quotaProbeKeyA), harness.park(quotaProbeKeyA)}
	guard.release(ticket, "测试")
	if !woken(waiters[0]) || !woken(waiters[1]) || woken(waiters[2]) {
		t.Fatal("试探票交还后应唤醒先到的两个等待者（空着两个名额），第三个不唤醒")
	}
	harness.mustStatus(quotaProbeKeyA, "learning")
}

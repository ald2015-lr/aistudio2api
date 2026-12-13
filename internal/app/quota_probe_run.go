package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// quotaProbeRun 为一次 generateForModel 运行的额度试探状态（规则见 quota_probe.go）：这次选号为现场冷启动领到的名额（pending）、
// 冷启动的账号（coldPending，取得租约时消费），以及当前尝试是不是冷启动（active、activeCold）。功能关闭（上限为 0）、模型为空时为 nil，
// 方法都 nil 安全；运行中途关闭功能后方法都不再做事（放开自己的名额除外，那时已是旧名额、什么也不做）。改用其他模型时目标模型另建一份。
// 只在请求自己的协程里使用（选号与换号循环），不加锁。
//
// 请求路径的接入点（见 runtime.go 的 acquireLease 与 generateForModel）：
//   - 选号：gates 判断这次选号受不受限（排查、指定账号、固定账号的重放、补充池的重放与输入超限的重试不受限）；engaged 为真时，需要冷启动
//     之前先 peek 或 claim（暂停中或试探进行中拒绝；领到的名额记为 pending），后台扩容经 expansion 领名额；冷启动成功后 promoted 记下账号。
//     每轮开始 beginRound；要等待时 park：先把没有用上的空出名额交给下一个，本轮被拒时登记排队的等待者（这个键空出名额时按到达先后唤醒）；
//     键在学习期或刹车中的一轮（engaged 为真）要等待时只把调度系统的唤醒传给同队的下一个请求（forwards），以额度试探的拒绝结束时同样交下去
//     （拒绝块 D 的 refuse）；选号结束 endSelection
//   - 取得租约：bind 消费 pending 与 coldPending：租约就是这次冷启动的账号时这次尝试是冷启动（占着名额时就是试探）；否则放开名额，
//     再看后台扩容有没有为这个账号占名额（adoptMark）。补充池借来的账号不算冷启动，观测也不记
//   - 尝试：首个上游事件 succeeded（退出学习期）；每日类额度失败 daily（冷启动的计入连续失败，其余只刷新学习期）；结束时 endAttempt
//     放开没有结论的名额（没有额度证据）；请求结束（含改用其他模型、panic）settle
type quotaProbeRun struct {
	guard *quotaProbeGuard
	key   gateKey
	// bypass 为排查请求或指定账号的请求：选号不受限，观测照常
	bypass bool
	// label 为日志里的请求号池（overloadPoolLabel）
	label     string
	requestID string
	// note 写一行请求时间线（级别、内容）；为 nil 时不写
	note func(level string, message string)
	// pending 为这次选号为现场冷启动领到的名额，pendingDecision 为领到时的判断，pendingAccount 为它已绑定的冷启动账号（promoted）
	pending         *quotaProbeSlot
	pendingDecision quotaProbeDecision
	pendingAccount  string
	// coldPending 为这次选号现场冷启动成功的账号（不论有没有领名额），取得租约时消费
	coldPending string
	// active 为当前尝试持有、还没有出结论的名额；activeCold 为当前尝试是冷启动；activeBorrowed 为租约借自补充池（观测不记）
	active         *quotaProbeSlot
	activeCold     bool
	activeBorrowed bool
	activeAccount  string
	// deniedNoted、expansionNoted 为这次选号已记过拦下与后台扩容被跳过（每次选号各最多一次，beginSelection 清掉）
	deniedNoted    bool
	expansionNoted bool
	// guardedRound 为本轮选号受限、键在学习期或刹车中（engaged 为真；每轮开始 beginRound 清掉）：本轮要等待时只把调度系统的唤醒
	// 传给同队的下一个请求（见 forwards）
	guardedRound bool
	// refused 为本轮选号被额度试探拒绝（peek、claim 或后台扩容被拒；refusedWoke 为那次判断的 decision.woke）：本轮的等待登记在
	// guard.parked（parkedOn 为登记的等待者），这个键空出名额时被唤醒，状态变化时被挡下冷启动的被唤醒。每轮开始（beginRound）与
	// 选号结束（endSelection）时撤掉；本轮领到名额（claim 或 expansion 领到）时清掉：领到名额的选号不登记，放开自己的名额不会唤醒自己。
	// refusedCold 为本轮的冷启动被拒（peek 或 claim）；只有后台扩容被拒时登记为 expansion（见 quotaProbePark）
	refused     bool
	refusedCold bool
	refusedWoke uint64
	parkedOn    *dispatchWaiter
	// baton 为登记期间交给这次选号的空出名额（按到达先后交给最早登记的一个，见 quotaProbeGuard.freeLocked），撤掉登记时取走：
	// 领到名额或再被拒（名额已被别人领走）即用掉；没有用上（Worker 已就绪、在等别的、选号结束）时在要等待或选号结束时交给下一个登记的，
	// 只换下一轮（continue）时留着
	baton bool
	// lastDecision 为最近一次判断（暂停中的 429 与日志读取它的到期时刻与级别）
	lastDecision quotaProbeDecision
}

// begin 为一次 generateForModel 运行建立额度试探状态（scope 为请求号池，bypass 为排查请求或指定账号的请求，note 写请求时间线）；
// 功能关闭或模型为空时为 nil
func (guard *quotaProbeGuard) begin(scope aistudio.PoolScope, modelID string, requestID string, bypass bool,
	note func(level string, message string)) *quotaProbeRun {
	if guard.limitValue() <= 0 {
		return nil
	}
	model := overloadModelKey(modelID)
	if model == "" {
		return nil
	}
	return &quotaProbeRun{
		guard: guard, key: gateKey{partition: scope, model: model}, bypass: bypass, label: overloadPoolLabel(scope),
		requestID: requestID, note: note,
	}
}

// quotaProbeRunKey 与 quotaProbeBypassKey 为 context 的键
type (
	quotaProbeRunKey    struct{}
	quotaProbeBypassKey struct{}
)

// withQuotaProbeRun 把运行挂到选号的 context 上（run 为 nil 时 ctx 不变）
func withQuotaProbeRun(ctx context.Context, run *quotaProbeRun) context.Context {
	if run == nil {
		return ctx
	}
	return context.WithValue(ctx, quotaProbeRunKey{}, run)
}

// quotaProbeRunFrom 返回 context 上的运行；没有时为 nil
func quotaProbeRunFrom(ctx context.Context) *quotaProbeRun {
	if ctx == nil {
		return nil
	}
	run, _ := ctx.Value(quotaProbeRunKey{}).(*quotaProbeRun)
	return run
}

// withQuotaProbeBypass 标记这次选号不受额度试探限制（输入超限的重试：一次性、立即、目标账号的额度与这个键无关）；context 上没有运行时不变
func withQuotaProbeBypass(ctx context.Context) context.Context {
	if quotaProbeRunFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, quotaProbeBypassKey{}, true)
}

// quotaProbeBypassed 判断这次选号不受额度试探限制
func quotaProbeBypassed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	bypassed, _ := ctx.Value(quotaProbeBypassKey{}).(bool)
	return bypassed
}

// on 判断运行存在且功能开启
func (run *quotaProbeRun) on() bool {
	return run != nil && run.guard.limitValue() > 0
}

// gates 判断这次选号受额度试探限制：不是排查或指定账号的请求、不固定账号、不是补充池的重放、没有标记不受限
func (run *quotaProbeRun) gates(ctx context.Context, selection aistudio.AccountSelection, fixedAccount bool) bool {
	return run.on() && !run.bypass && !fixedAccount && selection.Pool != aistudio.PoolScopeExtra && !quotaProbeBypassed(ctx)
}

// beginSelection 开始一次选号：清掉“这次选号已记过”的标记
func (run *quotaProbeRun) beginSelection() {
	if run == nil {
		return
	}
	run.deniedNoted, run.expansionNoted = false, false
}

// beginRound 开始选号的一轮：撤掉上一轮被拒时的等待登记（取走登记期间交来的空出名额）
func (run *quotaProbeRun) beginRound() {
	if run == nil {
		return
	}
	run.unpark()
	run.refused, run.refusedCold, run.guardedRound = false, false, false
}

// endSelection 结束一次选号：撤掉等待登记，放开领到、还没用上的名额（why 为原因），交来的空出名额没有用上时交给下一个登记的
func (run *quotaProbeRun) endSelection(why string) {
	if run == nil {
		return
	}
	run.unpark()
	run.dropPending(why)
	run.passBaton()
	run.refused, run.refusedCold = false, false
}

// noteRefused 记下本轮被额度试探拒绝（cold 为冷启动被拒，否则为后台扩容被拒；同一轮多次被拒时取第一次的序号，登记时补上之后的唤醒）；
// 交来的空出名额已被别人领走，算用掉
func (run *quotaProbeRun) noteRefused(decision quotaProbeDecision, cold bool) {
	if !decision.denied() {
		return
	}
	run.baton = false
	run.refusedCold = run.refusedCold || cold
	if !run.refused {
		run.refused, run.refusedWoke = true, decision.woke
	}
}

// granted 记下本轮领到了名额（claim 或 expansion）：不登记等待，交来的空出名额已用掉
func (run *quotaProbeRun) granted() {
	run.unpark()
	run.refused, run.refusedCold, run.baton = false, false, false
}

// forwards 判断带排除列表的选号这一轮要等待时把唤醒交给同队的下一个请求（runtime.go 的 wait 里的 passOn；waiter 为它排队用的等待者，
// 不是第一次排队）。规则只看唤醒的来源：
//   - 没有运行（功能关闭等）或本轮键不在学习期与刹车中（guardedRound 为假）：与 P2 之前相同，一律交
//   - 本轮键在学习期或刹车中：只交调度系统的唤醒（上次等待以来 wakeHeads、joinAt、leave 或 passOn 唤醒过它，takeDispatched）。
//     账号或 Worker 空出的唤醒照常沿队列传到第一个用得上的请求，不论它前面的请求是不是被额度试探拒绝；额度试探唤醒登记的等待者（空出名额的
//     接力、状态变化时唤醒被挡下冷启动的）与每秒复查不沿队列传，不会每次空出名额都唤醒一串（同队的请求同一个键，传下去的多半同样被拒，
//     刚放开名额的选号再领再放开）。状态变化另经 wakeHeads 广播（guard.wake），那一次是调度系统的唤醒，照常转交：每次状态变化最多沿队列传一串
//
// 有运行时每次都取走记录（不论本轮受不受限），之前的唤醒不会留到之后受限的一轮再传。以额度试探的拒绝结束选号时，还没取走的记录在离开队列之前
// 同样交下去（runtime.go 拒绝块 D 的 refuse，见 dispatchQueue.passOnDispatched）
func (run *quotaProbeRun) forwards(waiter *dispatchWaiter) bool {
	if run == nil {
		return true
	}
	dispatched := waiter.takeDispatched()
	return !run.guardedRound || dispatched
}

// park 在选号要等待时调用（waiter 为选号排队用的等待者）：先把交来、本轮没有用上的空出名额交给下一个登记的（passBaton）；
// 本轮被拒时再登记等待者，这个键之后空出名额时按到达先后唤醒它；冷启动被拒的状态变化时也唤醒，只有后台扩容被拒的不（见 quotaProbeGuard.park）。
// 等待者变了（让出队列后重新排队）时换成新的
func (run *quotaProbeRun) park(waiter *dispatchWaiter) {
	if run == nil {
		return
	}
	run.passBaton()
	if !run.refused || waiter == nil || run.parkedOn == waiter {
		return
	}
	run.unpark()
	run.guard.park(run.key, waiter, run.refusedWoke, !run.refusedCold)
	run.parkedOn = waiter
}

// unpark 撤掉等待登记；登记期间交来了空出的名额时记下（baton）
func (run *quotaProbeRun) unpark() {
	if run.parkedOn == nil {
		return
	}
	if run.guard.unpark(run.key, run.parkedOn) {
		run.baton = true
	}
	run.parkedOn = nil
}

// passBaton 把交来、没有用上的空出名额交给这个键上登记的下一个等待者
func (run *quotaProbeRun) passBaton() {
	if !run.baton {
		return
	}
	run.baton = false
	run.guard.passBaton(run.key)
}

// engaged 判断键在学习期或刹车中（没有任何记录、闸门不在刹车中时只读上限、记录数与闸门三个原子值，不加锁），为真时记下本轮受限
// （guardedRound，见 forwards）
func (run *quotaProbeRun) engaged() bool {
	if !run.on() {
		return false
	}
	if run.guard.active.Load() == 0 && !run.guard.gate.engaged.Load() {
		return false
	}
	engaged := run.guard.decide(run.key, false).verdict != quotaProbeOpen
	run.guardedRound = engaged
	return engaged
}

// peek 查询这次冷启动能不能做（不领名额）
func (run *quotaProbeRun) peek() quotaProbeDecision {
	if !run.on() {
		return quotaProbeDecision{verdict: quotaProbeOpen}
	}
	decision := run.guard.decide(run.key, false)
	run.lastDecision = decision
	run.noteRefused(decision, true)
	return decision
}

// claim 为这次现场冷启动领名额：领到的名额或试探票记为 pending（之前没用上的先放开）
func (run *quotaProbeRun) claim() quotaProbeDecision {
	if !run.on() {
		return quotaProbeDecision{verdict: quotaProbeOpen}
	}
	if run.pending != nil {
		run.releasePending("重新选号")
	}
	decision := run.guard.decide(run.key, true)
	run.lastDecision = decision
	run.noteRefused(decision, true)
	if decision.verdict == quotaProbeClaimed {
		run.pending, run.pendingDecision, run.pendingAccount = decision.slot, decision, ""
		run.granted()
	}
	return decision
}

// expansion 为选号发起的后台扩容领名额：guarded 为假（不受限或键不在学习期）时放行、done 为 nil；领到时写一行（作为试探），
// 被拒时每次选号写一行（不为该模型后台扩容），done 交给 expandInBackgroundThen
func (run *quotaProbeRun) expansion(guarded bool, account string) (bool, func(error)) {
	if !guarded || !run.on() {
		return true, nil
	}
	ok, done, decision := run.guard.claimExpansion(run.key, account)
	run.noteRefused(decision, false)
	if ok && decision.verdict == quotaProbeClaimed {
		run.granted()
	}
	switch {
	case ok && decision.verdict == quotaProbeClaimed && decision.ticket:
		run.write("INFO", fmt.Sprintf("额度试探：暂停到期，后台扩容账号作为试探 | 账号=%s | 模型=%s | 号池=%s | 级别=%d",
			account, run.key.model, run.label, decision.level))
	case ok && decision.verdict == quotaProbeClaimed:
		run.write("INFO", fmt.Sprintf("额度试探：后台扩容账号作为试探 | 账号=%s | 模型=%s | 号池=%s | 在途=%d/%d",
			account, run.key.model, run.label, decision.inflight, decision.limit))
	case !ok && !run.expansionNoted:
		run.expansionNoted = true
		run.write("INFO", fmt.Sprintf("%s，不为该模型后台扩容，等已有 Worker 空出 | 模型=%s | 号池=%s",
			decision.reasonText(), run.key.model, run.label))
	}
	return ok, done
}

// promoted 记下这次选号现场冷启动成功的账号（不论有没有领名额：冷启动的账号第一次尝试都计入连续失败）；领到的名额绑定到它
func (run *quotaProbeRun) promoted(account string) {
	if run == nil {
		return
	}
	run.coldPending = account
	if run.pending != nil {
		run.pendingAccount = account
	}
}

// dropPending 放开这次选号领到、还没有绑定冷启动账号的名额（why 为原因；唤醒规则见 quotaProbeGuard.release）
func (run *quotaProbeRun) dropPending(why string) {
	if run == nil || run.pending == nil || run.pendingAccount != "" {
		return
	}
	run.releasePending(why)
}

// releasePending 放开 pending（不论有没有绑定账号）
func (run *quotaProbeRun) releasePending(why string) {
	slot := run.pending
	run.pending, run.pendingDecision, run.pendingAccount = nil, quotaProbeDecision{}, ""
	run.releaseSlot(slot, why)
}

// bind 在取得租约时消费 pending 与 coldPending（borrowed 为借自补充池）：借来的租约放开名额、不算冷启动；租约就是这次冷启动的账号时
// 这次尝试是冷启动（占着名额时就是试探，写一行）；否则放开名额，再取走后台扩容为这个账号占的名额（这次尝试就是它的试探）。
// 同账号换通道再试、Worker 重建后的重放与回到原账号都是新的一次 bind，不再是冷启动：每次冷启动只算一次
func (run *quotaProbeRun) bind(lease *aistudio.AccountLease, borrowed bool) {
	if run == nil {
		return
	}
	account := ""
	if lease != nil && lease.Account() != nil {
		account = lease.Account().ID
	}
	pending, decision, pendingAccount, cold := run.pending, run.pendingDecision, run.pendingAccount, run.coldPending
	run.pending, run.pendingDecision, run.pendingAccount, run.coldPending = nil, quotaProbeDecision{}, "", ""
	run.active, run.activeCold, run.activeBorrowed, run.activeAccount = nil, false, borrowed, account
	if borrowed {
		run.releaseSlot(pending, "借用补充池")
		return
	}
	if cold != "" && cold == account {
		run.activeCold = true
		if pending == nil {
			return
		}
		if pendingAccount != account {
			run.releaseSlot(pending, "选号没有冷启动")
			return
		}
		run.active = pending
		// 领名额之后功能已关闭（或关了又开）：名额已作废，不写试探行（这次尝试仍按冷启动观测，关闭时观测什么也不做）
		if !run.on() || !run.guard.current(pending) {
			return
		}
		if decision.ticket {
			run.write("INFO", fmt.Sprintf("额度试探：暂停到期，冷启动账号作为试探 | 模型=%s | 号池=%s | 级别=%d",
				run.key.model, run.label, decision.level))
		} else {
			run.write("INFO", fmt.Sprintf("额度试探：冷启动账号作为试探 | 模型=%s | 号池=%s | 在途=%d/%d | 连续失败=%d",
				run.key.model, run.label, decision.inflight, decision.limit, decision.streak))
		}
		return
	}
	run.releaseSlot(pending, "选号没有冷启动")
	if !run.on() || account == "" {
		return
	}
	if slot := run.guard.adoptMark(run.key, account); slot != nil {
		run.active, run.activeCold = slot, true
		run.write("INFO", fmt.Sprintf("额度试探：后台扩容的账号第一次使用，作为试探 | 模型=%s | 号池=%s", run.key.model, run.label))
	}
}

// beginAttempt 开始一次尝试：上一次尝试留下、没有结论的名额放开（没有额度证据）
func (run *quotaProbeRun) beginAttempt() {
	if run == nil {
		return
	}
	if slot := run.active; slot != nil {
		run.active = nil
		run.releaseSlot(slot, "上一次尝试没有额度证据")
	}
	run.activeCold, run.activeBorrowed, run.activeAccount = false, false, ""
}

// daily 记这次尝试的每日类额度失败：冷启动的尝试计入连续失败（可能进入或延长暂停，写一行），其余只刷新学习期；借来的租约不记
func (run *quotaProbeRun) daily() {
	if run == nil || run.activeBorrowed {
		return
	}
	if !run.activeCold {
		run.guard.observeDaily(run.key)
		return
	}
	slot := run.active
	run.active, run.activeCold = nil, false
	failure := run.guard.coldFailure(slot, run.key)
	if failure.streak <= 0 {
		return
	}
	message := fmt.Sprintf("额度试探失败（每日额度用完）| 连续失败=%d | 模型=%s | 号池=%s", failure.streak, run.key.model, run.label)
	if failure.paused {
		message += fmt.Sprintf(" | 暂停=%s | 恢复=%s", overloadSpan(failure.pause), overloadClockText(failure.until))
	}
	run.write("WARN", message)
}

// succeeded 记这次尝试的成功（首个上游事件）：占着的名额以成功出结论（写一行），再退出学习期、解除刹车；借来的租约不记
func (run *quotaProbeRun) succeeded() {
	if run == nil || run.activeBorrowed {
		return
	}
	if slot := run.active; slot != nil {
		run.active = nil
		if run.guard.conclude(slot, true) {
			run.write("INFO", fmt.Sprintf("额度试探成功，退出学习期 | 模型=%s | 号池=%s", run.key.model, run.label))
		}
	}
	run.activeCold = false
	run.guard.observeSuccess(run.key)
}

// endAttempt 在这次尝试结束时放开没有结论的名额（没有额度证据，原因按尝试的错误，见 quotaProbeSettleWhy）
func (run *quotaProbeRun) endAttempt(attemptErr error) {
	if run == nil {
		return
	}
	if slot := run.active; slot != nil {
		run.active = nil
		run.releaseSlot(slot, quotaProbeSettleWhy(attemptErr))
	}
	run.activeCold = false
}

// holdsSlot 判断运行还占着名额（这次选号领到的 pending，或当前尝试的 active）：调用方据此只在真要放开名额时才求原因摘要
// （quotaProbeSettleWhy、quotaProbeReasonText 等），功能关闭（运行为 nil）或没有领名额时失败路径上不做额外的 errors.As 与字符串运算
func (run *quotaProbeRun) holdsSlot() bool {
	return run != nil && (run.pending != nil || run.active != nil)
}

// settle 在请求结束（或改用其他模型、panic）时放开全部没有结论的名额（why 为原因）；幂等
func (run *quotaProbeRun) settle(why string) {
	if run == nil {
		return
	}
	if slot := run.active; slot != nil {
		run.active = nil
		run.releaseSlot(slot, why)
	}
	run.activeCold = false
	if run.pending != nil {
		run.releasePending(why)
	}
	run.coldPending = ""
}

// releaseSlot 放开本请求的名额，放开了时写一行
func (run *quotaProbeRun) releaseSlot(slot *quotaProbeSlot, why string) {
	if slot == nil {
		return
	}
	if run.guard.release(slot, why) {
		run.write("INFO", "额度试探没有额度证据，放开名额 | 原因="+why)
	}
}

// noteDenied 记这次选号被挡下（每次选号最多一次；P3 的计数）
func (run *quotaProbeRun) noteDenied(decision quotaProbeDecision) {
	if run == nil || run.deniedNoted || !decision.denied() {
		return
	}
	run.deniedNoted = true
	run.guard.noteBlocked(decision)
}

// pausedError 返回暂停中、需要冷启动的选号的错误（对外 429）：Until 为暂停到期，号池里有更早结束冷却的候选（earliest，多半是短暂限流的热 Worker）
// 时取那个时刻，至少 1 秒后；最近一次判断记下暂停到期（日志的“恢复=”）
func (run *quotaProbeRun) pausedError(selection aistudio.AccountSelection, earliest time.Time) error {
	now := run.guard.clock()
	decision := run.lastDecision
	if decision.verdict != quotaProbePaused || decision.until.IsZero() {
		decision.verdict, decision.key, decision.until = quotaProbePaused, run.key, run.guard.gate.RetryAt(run.key)
	}
	until := decision.until
	if earliest.After(now) && (until.IsZero() || earliest.Before(until)) {
		until = earliest
	}
	if floor := now.Add(time.Second); until.Before(floor) {
		until = floor
	}
	run.lastDecision = decision
	pool := selection.Pool
	if pool == aistudio.PoolScopeAll {
		pool = run.key.partition
	}
	return &aistudio.PrimaryQuotaError{
		ModelID: selection.ModelID, Pool: pool, Reason: aistudio.QuotaReasonProbePaused, Until: until, Kind: aistudio.QuotaFailProbePause,
	}
}

// waitBusyError 返回试探进行中、没有排队上限（OTHER_QUEUE_WAIT=0）时立即返回的错误（对外 429，local_queue）：建议 retryHint 后重试
func (run *quotaProbeRun) waitBusyError(selection aistudio.AccountSelection) error {
	pool := selection.Pool
	if pool == aistudio.PoolScopeAll {
		pool = run.key.partition
	}
	return &aistudio.CapacityBusyError{
		ModelID: selection.ModelID, Pool: pool, Reason: waitReasonQuotaProbe, Until: run.guard.clock().Add(run.guard.params.retryHint),
	}
}

// write 写一行请求时间线
func (run *quotaProbeRun) write(level string, message string) {
	if run.note != nil {
		run.note(level, message)
	}
}

// quotaProbeDenied 判断选号错误是额度试探的拒绝：Playground 优先或立即选号的 noImmediateLeaseError（试探进行中、暂停中），
// 或暂停中的 PrimaryQuotaError
func quotaProbeDenied(err error) bool {
	var noImmediate *noImmediateLeaseError
	if errors.As(err, &noImmediate) {
		return noImmediate.reason == quotaProbeReasonWaiting || noImmediate.reason == aistudio.QuotaReasonProbePaused
	}
	var quota *aistudio.PrimaryQuotaError
	return errors.As(err, &quota) && quota.Kind == aistudio.QuotaFailProbePause
}

// quotaProbeSettleWhy 返回名额没有额度证据就结束时的原因摘要（err 为尝试或请求的结束错误，nil 为请求成功）
func quotaProbeSettleWhy(err error) string {
	var quota *aistudio.PrimaryQuotaError
	var cooling *aistudio.AllCoolingError
	var busy *aistudio.CapacityBusyError
	var overloaded *aistudio.ModelOverloadedError
	var rpcError *aistudio.RPCError
	switch {
	case err == nil:
		return "请求成功"
	case errors.Is(err, context.Canceled):
		return "请求已取消"
	case errors.Is(err, context.DeadlineExceeded):
		return "请求超时"
	case errors.As(err, &quota) && quota.Kind == aistudio.QuotaFailProbePause:
		return aistudio.QuotaReasonProbePaused
	case errors.As(err, &quota):
		return "额度不足"
	case errors.As(err, &busy):
		return "号池繁忙"
	case errors.As(err, &overloaded) || aistudio.ModelOverloadFailure(err):
		return "模型过载（协议错误码 14），没有额度证据"
	case errors.Is(err, aistudio.ErrAccountCoolingDown):
		return "发出前已冷却"
	case errors.As(err, &cooling):
		return "候选全部冷却"
	case errors.As(err, &rpcError) && rpcError.HTTPStatus() == http.StatusTooManyRequests:
		return "限流类 429，没有每日额度证据"
	case errors.Is(err, errEgressColdStartPaused):
		// 先于容量已满：出口暂停冷启动包装了 errAccountWorkerCapacity
		return "出口暂停冷启动"
	case errors.Is(err, errAccountWorkerCapacity):
		return "Worker 容量已满"
	case errors.Is(err, errAccountWorkerOpening) || errors.Is(err, errAccountRuntimeBusy) || errors.Is(err, errWorkerAccountMissing):
		return "冷启动失败"
	}
	return "其他失败：" + quotaProbeReasonText(err)
}

// quotaProbePausedMessage 为暂停中、需要冷启动的请求以 429 结束时写进请求进度的一句话（decision 为最近一次判断：暂停到期与级别，
// 零值时不写这两项）；ending 为结尾的口径（之后还会交给 MODEL_FALLBACKS 时为 modelFallbackEnding，带着续写状态时为 resumeSwitchEnding）
func quotaProbePausedMessage(quota *aistudio.PrimaryQuotaError, decision quotaProbeDecision, endingKind quotaEnding) string {
	ending := endingKind.text("立即返回 429", true)
	model, pool := decision.key.model, overloadPoolLabel(decision.key.partition)
	if model == "" {
		model, pool = overloadModelKey(quota.ModelID), overloadPoolLabel(quota.Pool)
	}
	message := fmt.Sprintf("额度试探暂停中，不为该模型冷启动，%s | 模型=%s | 号池=%s", ending, model, pool)
	if decision.verdict == quotaProbePaused && !decision.until.IsZero() {
		message += fmt.Sprintf(" | 恢复=%s | 级别=%d", overloadClockText(decision.until), decision.level)
	}
	return message + fmt.Sprintf(" | 额度失败=%d | 尝试账号=%d | 总耗时=%s | 建议重试=%s",
		quota.QuotaHits, quota.Accounts, quota.Elapsed.Round(time.Millisecond), retryAfterText(quota.Until))
}

// quotaProbeQueueMessage 为等额度试探结果以 429 结束时写进请求进度的一句话：有排队预算时与排队超限相同（queueExceededMessageWith），
// 没有预算（其他模型排队上限为 0）时写明上限已关闭、不排队；ending 为结尾的口径（之后还会交给 MODEL_FALLBACKS 时为 modelFallbackEnding，带着
// 续写状态时为 resumeSwitchEnding）
func quotaProbeQueueMessage(busy *aistudio.CapacityBusyError, budget *leaseWaitBudget, endingKind quotaEnding) string {
	ending := endingKind.text("立即返回 429", true)
	if budget == nil {
		return fmt.Sprintf("其他模型排队上限已关闭（OTHER_QUEUE_WAIT=0），额度试探进行中不排队，%s | 原因=%s | 总耗时=%s",
			ending, busy.Reason, busy.Elapsed.Round(time.Millisecond))
	}
	return queueExceededMessageWith(busy, budget.primaryModel(), ending)
}

// quotaProbeSettingsLine 为保存设置后 QUOTA_PROBE_LIMIT 变化时的运行日志（released 为改为 0 时解除的学习期或暂停数）
func quotaProbeSettingsLine(limit int, released int) string {
	if limit <= 0 {
		return fmt.Sprintf("额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=0 | 已关闭（与旧版相同） | 解除 %d 个学习期或暂停", released)
	}
	return fmt.Sprintf("额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=%d（学习期每个号池每个模型同时最多 %d 个冷启动试探）", limit, limit)
}

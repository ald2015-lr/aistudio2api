package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// overloadRun 为一次 generateForModel 运行的模型过载状态：入口判断的结果（放行、试探票或刹车拒绝）与本请求的过载计数，由 overloadGuard.admit
// 建立；功能关闭时为 nil，方法都 nil 安全。改用其他模型时目标模型的运行另建一份。只在请求自己的换号循环里使用，不并发调用
// （同账号重发的策略回调在生成服务的协程里，只读建立策略时记下的状态，见 overloadAttemptPolicy）。
//
// 请求路径（接入点见 runtime.go 的 generateForModel）：
//   - 入口（选号之前）：请求号池能用到的分区对该模型都在刹车中时拒绝（503，没有发往上游）或领试探票；试探与入口时就在收紧中的请求从放行起
//     扣住流式响应头（aistudio.StreamStartHold.Pin），保证之后的 503 以 HTTP 状态返回
//   - 每次尝试：同账号重发挂上策略（过载收紧中、刹车中或试探时流尾过载不在同账号重发，交给换号规则）；收到首个上游事件记成功（刹车中即解除）
//   - 试探这次发送上游接下（HTTP 200）后 probeAcceptGrace 内没有首个事件、也没有报过载：提前判定成功（acceptGrace、accepted）
//   - 尝试以码 14 结束：提前判定成功的这次发送在首个事件之前以它结束（或那次发送以别的错误结束之后本请求在票所属分区的第一个过载）时先撤回
//     （acceptEnd、retract），再计入判定（可能就此成立刹车），试探在票所属分区的第一个过载处出结论（其余票在途时只记下），再按
//     decideAfterOverload 决定是否不再换号。
//     响应头还没写出时刹车中遇过载即停（OVERLOAD_RETRY>0）；已写出（已是 200 流）时按原有规则继续换号，不截停
//   - 循环结束：以过载结束的错误包装为过载快速失败或换号用尽仍过载（对外 503、Retry-After 与原因头）；试探请求没有过载证据就结束
//     （额度不足、全部冷却、号池繁忙、客户端取消、改用其他模型等）时交还这张票：最后一张时这一轮有过载即翻倍，否则解除刹车、不翻倍
type overloadRun struct {
	guard *overloadGuard
	model string
	// scope 为请求号池，partitions 为判断用的分区集合（请求号池所含的分区；有键刹车中或过载中时去掉该模型没有账号能生成的分区，
	// filtered 为已去掉：入口时没有刹车、之后才成立的，在进行中第一次需要时补做，见 servable）
	scope      aistudio.PoolScope
	partitions []aistudio.PoolScope
	filtered   bool
	requestID  string
	// bypass 为排查请求或指定账号的请求：不拒绝、不领票、不收紧，观测照常计入
	bypass bool
	// decision 为入口判断（刹车中时闸门给出的结果：拒绝或领票时写请求时间线）
	decision gateDecision
	// ticket 为本请求领到的试探票，ticketResolved 为已出结论（票所属分区的第一个过载或成功，或结束时没有证据）；probeFailed 为结论是
	// 过载（闸门已记下这次试探失败：其余票在途时只记下，否则已让暂停翻倍；提前判定被撤回、重新暂停时也是）：之后本请求按收紧规则再换的账号在
	// 票所属分区成功时，解除原因写“试探请求换号后成功”
	ticket         *gateTicket
	ticketResolved bool
	probeFailed    bool
	// headerAt 为这次尝试的 Generate 同步返回（上游接下：HTTP 200）的时刻，只在提前判定计时的尝试上有意义（见 acceptGrace），acceptBase 为
	// 那时键的真实成功次数（提前判定时核对，见 observeAccepted）；acceptOpen 为这次尝试的试探已提前判定成功（闸门已解除、样本已记），还没收到
	// 首个事件：收到时按确认处理（succeeded，不重复记样本），在首个事件之前以过载结束时撤回（acceptEnd）。acceptCarry 为提前判定成功的那次
	// 尝试没有收到首个事件、也不是以计入判定的过载结束（429、连接断开、首事件超时等，或之后改判为失败）：判定没有被证实，本请求之后在票所属
	// 分区的第一个过载按撤回处理、第一个成功按试探成功（与这张票没有提前判定时相同）。acceptClears 为提前判定时的 clears（撤回时核对）
	headerAt     time.Time
	acceptBase   uint64
	acceptOpen   bool
	acceptCarry  bool
	acceptClears uint64
	// fallbackTarget 为按 MODEL_FALLBACKS 改用过来的目标模型的运行：被刹车挡下、过载快速失败或换号用尽仍过载时记为目标“不可用”，之后试下一个
	// 目标或按源模型的错误结束（不是这个模型的 503），请求时间线照此写；最近一小时的计数不算它（见 overloadGuard.noteEnd）
	fallbackTarget bool
	// resumeRun 为 long- 已交出后救援换号的续写运行（docs/anti-truncation.md 3.12.2）：被刹车拒绝时交出已写内容、标“没写完”，不返回 503
	resumeRun bool
	// rejected 为刹车拒绝的错误（没有发往上游）
	rejected *aistudio.ModelOverloadedError
	// tightened 为本请求在收紧中（入口时各分区都在过载中，或遇到过载后按收紧规则继续换号）；after 为收紧后已再换的账号数
	tightened bool
	after     int
	// overloads 为本请求遇到的过载次数（含同账号重发前被放弃的），accounts 为遇到过过载的不同账号；lastPartition 为最近一次过载的租约分区
	overloads     int
	accounts      map[string]struct{}
	lastPartition aistudio.PoolScope
	// hold 为流式请求写出响应头前的等待延长记录（非流式请求为 nil），pins 为本运行扣住响应头的次数（改用其他模型前撤销）
	hold *aistudio.StreamStartHold
	pins int
	// progress 写请求时间线（来源、级别、内容；排查记录同样记下），由 attach 给出；为 nil 时不写
	progress func(source string, level string, message string)
	// committedNoted 为已写过“响应头已写出，按原规则换号”（每个请求只写一行）
	committedNoted bool
	// stopReason 为不再换号的原因（过载快速失败），stopText、stopPartition、stopUntil 为写进错误的原因、租约分区与建议重试时刻，
	// stopBraking 为 stopUntil 是刹车给出的恢复时刻（见 overloadGuard.retryAt）
	stopReason    overloadStopReason
	stopText      string
	stopPartition aistudio.PoolScope
	stopUntil     time.Time
	stopBraking   bool
}

// isProbe 判断本请求是不是试探
func (run *overloadRun) isProbe() bool {
	return run != nil && run.ticket != nil
}

// rejection 返回刹车拒绝的错误；放行时为 nil
func (run *overloadRun) rejection() error {
	if run == nil || run.rejected == nil {
		return nil
	}
	return run.rejected
}

// probePartition 返回试探票所属的分区；不是试探时 ok 为假
func (run *overloadRun) probePartition() (aistudio.PoolScope, bool) {
	if run == nil || run.ticket == nil {
		return 0, false
	}
	return run.ticket.key.partition, true
}

// partitionOf 返回租约账号的家分区（补充池借来的账号同样是它自己的分区）：每次尝试取一次，功能关闭（run 为 nil）时不查账户池
func (run *overloadRun) partitionOf(lease *aistudio.AccountLease) aistudio.PoolScope {
	if run == nil || lease == nil || lease.Account() == nil {
		return aistudio.PoolScopeNormal
	}
	return overloadPartitionOf(run.guard.pool.PoolOf(lease.Account().ID))
}

// servable 返回判断用的分区集合：多分区号池在有键刹车中或过载中时去掉该模型没有账号能生成的分区（入口时没去掉的在这里补做一次；
// 不去掉时号池里没有账号的分区总是“正常”，进行中的请求就不会按刹车停下）
func (run *overloadRun) servable() []aistudio.PoolScope {
	if !run.filtered && len(run.partitions) > 1 && (run.guard.gate.engaged.Load() || run.guard.hotKeys.Load() > 0) {
		run.partitions, run.filtered = run.guard.servablePartitions(run.partitions, run.model), true
	}
	return run.partitions
}

// effective 返回进行中的这次请求遇到过载时按哪种状态决定（见 overloadGuard.effectiveState）：lease 为租约账号的家分区
func (run *overloadRun) effective(lease aistudio.PoolScope) overloadKeyState {
	if run == nil {
		return overloadNormal
	}
	return run.guard.effectiveState(run.servable(), overloadPartitionOf(lease), run.model)
}

// attach 记下流式请求写出响应头前的等待延长记录（非流式为 nil）与写请求时间线的函数，并写入口判断的结果：刹车拒绝与领到试探票各写一行；
// 试探与入口时就在收紧中的请求从放行起扣住响应头（之后的 503 以 HTTP 状态返回，不是 200 之后的流内错误）
func (run *overloadRun) attach(hold *aistudio.StreamStartHold, progress func(source string, level string, message string)) {
	if run == nil {
		return
	}
	run.hold, run.progress = hold, progress
	decision := run.decision
	switch {
	case run.rejected != nil:
		remaining := overloadSpan(max(decision.until.Sub(run.guard.clock()), 0))
		state := fmt.Sprintf("恢复=%s（剩 %s）", overloadClockText(decision.until), remaining)
		if decision.state == gateProbing {
			state = fmt.Sprintf("试探中（建议 %s 后重试）", remaining)
		}
		// 改用其他模型的目标被挡下：不是这个请求的结果（记为目标“不可用”，之后按 MODEL_FALLBACKS 的结果或源模型的错误结束）
		head := "模型过载刹车中，未发往上游，返回 503"
		switch {
		case run.fallbackTarget:
			head = "目标模型过载刹车中，未发往上游，记为不可用"
		case run.resumeRun:
			head = "模型过载刹车中，救援换号不发往上游，交出已写内容"
		}
		run.note("service", "WARN", fmt.Sprintf("%s | 分区=%s | %s| 级别=%d",
			head, overloadPartitionLabel(decision.key.partition), state, decision.level))
	case run.ticket != nil:
		run.note("service", "INFO", fmt.Sprintf("本请求作为模型过载试探发送 | 分区=%s | 级别=%d",
			overloadPartitionLabel(run.ticket.key.partition), decision.level))
		run.pin()
	case run.tightened:
		run.pin()
	}
}

// note 写一行请求时间线
func (run *overloadRun) note(source string, level string, message string) {
	if run.progress != nil {
		run.progress(source, level, message)
	}
}

// pin 扣住流式响应头（每个运行最多扣一次）：返回扣住了（或本运行之前已扣住）；非流式请求、或 API 层已按等待到期写出响应头时为假
func (run *overloadRun) pin() bool {
	if run.hold == nil {
		return false
	}
	if run.pins > 0 {
		return true
	}
	if !run.hold.Pin() {
		return false
	}
	run.pins++
	return true
}

// unpin 撤销本运行对响应头的扣住（改用其他模型之前：目标模型按自己的等待写出响应头）。以错误结束时不撤销：错误事件交给 API 层之前
// 不能让它按等待到期先写出响应头
func (run *overloadRun) unpin() {
	if run == nil {
		return
	}
	for ; run.pins > 0; run.pins-- {
		run.hold.Unpin()
	}
}

// overloaded 记本请求的一次过载（partition 为租约账号的家分区，started 为这次发送的开始时刻）：提前判定没有得到证实时先撤回，再计入窗口
// （可能就此成立刹车），再在试探票所属分区的第一个过载处记试探失败（其余票在途时只记下，否则暂停翻倍）
func (run *overloadRun) overloaded(partition aistudio.PoolScope, accountID string, started time.Time, err error) {
	run.overloadedFrom(partition, accountID, started, err, false)
}

// overloadedFrom 同 overloaded；midOutput 为输出中途的过载（非流式交出前扣住后丢弃：只计入比例，不计入过载耗时的估计）
func (run *overloadRun) overloadedFrom(partition aistudio.PoolScope, accountID string, started time.Time, err error, midOutput bool) {
	if run == nil {
		return
	}
	partition = overloadPartitionOf(partition)
	run.overloads++
	run.lastPartition = partition
	if run.accounts == nil {
		run.accounts = make(map[string]struct{})
	}
	run.accounts[accountID] = struct{}{}
	if run.acceptCarry && partition == run.ticket.key.partition {
		// 提前判定成功的那次尝试没有收到首个事件就结束（不是过载）：这是这张票在所属分区的第一个过载，先撤回（在计入之前，与 acceptEnd 相同）
		run.acceptCarry = false
		run.retract(true)
	}
	var rpcError *aistudio.RPCError
	errors.As(err, &rpcError)
	run.guard.observeOverloadFrom(partition, run.model, accountID, run.requestID, started, rpcError, midOutput)
	if run.ticket != nil && !run.ticketResolved && partition == run.ticket.key.partition {
		run.ticketResolved = true
		_, run.probeFailed = run.guard.gate.ProbeFailed(run.ticket)
	}
}

// succeeded 记本请求的一次成功（收到首个上游事件）：该分区在刹车中即解除，原因按来源（试探票所属分区的第一个证据为试探成功，提前判定没有
// 得到证实之后的第一个成功也是；试探的过载已记下或已让暂停翻倍、按收紧规则再换的账号在票所属分区成功为试探请求换号后成功，级别照旧保留；
// 排查或指定账号的请求为排查请求成功，其余为进行中的请求成功）；试探票随之出结论
func (run *overloadRun) succeeded(partition aistudio.PoolScope, accountID string, started time.Time) {
	if run == nil {
		return
	}
	partition = overloadPartitionOf(partition)
	if run.acceptOpen && partition == run.ticket.key.partition {
		// 提前判定成功的那次发送收到首个事件（或被扣住）：判定对了，样本已在提前判定时记过
		run.acceptOpen = false
		run.guard.confirmAccepted(run.ticket)
		return
	}
	origin := overloadOriginInflight
	switch {
	case run.ticket != nil && !run.ticketResolved && partition == run.ticket.key.partition:
		run.ticketResolved = true
		origin = overloadOriginProbe
	case run.acceptCarry && partition == run.ticket.key.partition:
		// 提前判定成功的那次尝试没有收到首个事件就结束：这是这张票第一个真实的成功证据，按试探成功（记样本）
		run.acceptCarry = false
		origin = overloadOriginProbe
	case run.probeFailed && partition == run.ticket.key.partition:
		origin = overloadOriginProbeRetry
	case run.bypass:
		origin = overloadOriginTrace
	}
	run.guard.observeSuccess(partition, run.model, accountID, run.requestID, started, origin)
}

// acceptGrace 返回这次尝试等首个事件时试探提前判定成功的等待（交给 firstGenerateEvent）：本请求是试探、票还没有结论、租约在票所属分区、
// 这次尝试的 Generate 已同步发出且没有返回错误（上游接下：HTTP 200 与正确的内容类型，见 aistudio/client.go 的 validateRPCResponse；sent 为假时
// 是 long- 续写运行或救援换号的占位，Generate 的同步部分不发送）时为 probeAcceptGrace 后在本请求的协程里调用 accepted；否则不计时。
// started 为这次尝试的开始（提前判定时记的样本按它）
func (run *overloadRun) acceptGrace(partition aistudio.PoolScope, accountID string, started time.Time, sent bool) firstEventGrace {
	grace := time.Duration(0)
	if run != nil {
		grace = run.guard.params.probeAcceptGrace
	}
	if run == nil || !sent || grace <= 0 || run.ticket == nil || run.ticketResolved || overloadPartitionOf(partition) != run.ticket.key.partition {
		return firstEventGrace{}
	}
	run.headerAt = run.guard.clock()
	run.acceptBase = run.guard.successCount(run.ticket.key)
	return firstEventGrace{wait: grace, fire: func() { run.accepted(accountID, started) }}
}

// beginAttempt 在每次尝试开始时调用（本请求的协程）：上一次尝试提前判定成功之后既没有收到首个事件、也没有走到计入过载的地方（比如首个事件
// 与首事件超时同时到、之后按超时失败，或失败后提前结束了那次尝试的处理）就结束了，转为 acceptCarry（判定没有被证实，留给之后的尝试）
func (run *overloadRun) beginAttempt() {
	if run != nil && run.acceptOpen {
		run.acceptOpen, run.acceptCarry = false, true
	}
}

// accepted 在本请求的协程里调用（firstGenerateEvent 等首个事件时到时）：上游接下这次发送后 probeAcceptGrace 内既没有报过载、也还没有
// 首个事件，按试探成功出结论：票仍有效时闸门解除（级别保留）、这次发送的成功计入样本；票已作废时不记任何东西（之后照原规则）
func (run *overloadRun) accepted(accountID string, started time.Time) {
	if run.ticket == nil || run.ticketResolved {
		return
	}
	clears, ok := run.guard.observeAccepted(accountID, run.requestID, started, run.ticket, run.acceptBase)
	if !ok {
		return
	}
	run.ticketResolved, run.acceptOpen, run.acceptClears = true, true, clears
	run.note("service", "INFO", fmt.Sprintf("模型过载试探提前判定成功（上游已接下，%s内没有报过载），刹车解除 | 分区=%s",
		gateSpanText(run.guard.params.probeAcceptGrace), overloadPartitionLabel(run.ticket.key.partition)))
}

// acceptEnd 在这次尝试失败、按这次的错误计入过载判定之前调用（本请求的协程；overload 为这次失败计入判定的过载：请求仍在进行、这次已发往上游、
// 错误是模型过载，与随后调用 overloadedFrom 的条件相同）。提前判定成功的这次发送以过载结束（还没有收到首个事件）时撤回（见
// overloadGuard.retractAccepted，在计入这次过载之前：窗口不会先按沿用的级别再次成立），撤回暂停了时之后再换的账号成功按“试探请求换号后
// 成功”解除；以别的错误结束时转为 acceptCarry。收到首个事件、或首个事件就是按上游已响应处理的错误（抗截断救不回、带已写输出的续写状态、
// 工具约束违约）时已由 succeeded 确认，这里什么都不做
func (run *overloadRun) acceptEnd(overload bool) {
	if run == nil || !run.acceptOpen {
		return
	}
	run.acceptOpen = false
	if !overload {
		run.acceptCarry = true
		return
	}
	run.retract(false)
}

// retract 按撤回处理提前判定成功（carried 为那次发送以别的错误结束、这是本请求之后在票所属分区的第一个过载）：写请求时间线，撤回暂停了时
// 之后再换的账号成功按“试探请求换号后成功”解除
func (run *overloadRun) retract(carried bool) {
	after := run.guard.clock().Sub(run.headerAt)
	outcome, paused := run.guard.retractAccepted(run.ticket, run.requestID, after, run.acceptClears)
	if outcome == "" {
		// 刹车已关闭（两项都为 0）：不撤回、不写
		return
	}
	run.probeFailed = paused
	head := "提前判定成功的试探随后过载"
	if carried {
		head = "提前判定成功的试探没有收到首个事件就结束，本请求随后又过载"
	}
	run.note("service", "WARN", fmt.Sprintf("%s（上游接下后 %s）| 处理=%s", head, overloadSpan(after), outcome))
}

// settle 在本请求结束（或改用其他模型）时给还没出结论的试探票记“没有过载证据”：交还这张票，最后一张时这一轮有过载即翻倍，否则解除刹车、
// 不翻倍（why 为结束原因摘要）；幂等
func (run *overloadRun) settle(why string) {
	if run == nil || run.ticket == nil || run.ticketResolved {
		return
	}
	run.ticketResolved = true
	run.guard.gate.ProbeInconclusive(run.ticket, "试探没有过载证据（"+why+"）")
}

// overloadSettleReasonLimit 为解除日志里其他失败原因的最多字数
const overloadSettleReasonLimit = 60

// overloadSettleWhy 返回试探请求结束而没有过载证据时写进解除日志的结束原因摘要（err 为请求的结束错误，nil 为请求成功）
func overloadSettleWhy(err error) string {
	var quota *aistudio.PrimaryQuotaError
	var cooling *aistudio.AllCoolingError
	var busy *aistudio.CapacityBusyError
	var overloaded *aistudio.ModelOverloadedError
	switch {
	case err == nil:
		return "本请求在票所属分区以外成功"
	case errors.Is(err, context.Canceled):
		return "请求已取消"
	case errors.Is(err, context.DeadlineExceeded):
		return "请求超时"
	case errors.As(err, &quota):
		if quota.Kind == aistudio.QuotaFailProbePause {
			// 被额度试探（见 quota_probe.go）挡下：没有发往上游，也就没有过载证据
			return aistudio.QuotaReasonProbePaused
		}
		return "额度不足"
	case errors.As(err, &cooling) || errors.Is(err, aistudio.ErrAccountCoolingDown):
		return "候选全部冷却"
	case errors.As(err, &busy):
		if busy.Reason == waitReasonQuotaProbe {
			return waitReasonQuotaProbe
		}
		return "号池繁忙"
	case errors.As(err, &overloaded):
		return "过载不在票所属分区"
	}
	reason := []rune(progressReason(err))
	if len(reason) > overloadSettleReasonLimit {
		reason = append(reason[:overloadSettleReasonLimit], '…')
	}
	return "其他失败：" + string(reason)
}

// overloadAttemptPolicy 为一次尝试挂在 context 上的同账号重发策略（aistudio.OverloadPolicy，见 aistudio/generate.go 的重新生成循环）：
// 在生成服务的协程里调用，只读取建立时记下的本请求状态、判定与响应头的当前状态（都并发安全）；被放弃的过载计入判定，次数与最后一次重发的
// 时刻由 app 层在这次尝试结束后读取
type overloadAttemptPolicy struct {
	guard *overloadGuard
	model string
	// partitions 为建立时本请求判断用的分区集合，filtered 为已去掉该模型没有账号能生成的分区（没去掉时每次判断临时去掉，不改这份）
	partitions []aistudio.PoolScope
	filtered   bool
	partition  aistudio.PoolScope
	accountID  string
	requestID  string
	hold       *aistudio.StreamStartHold
	bypass     bool
	probe      bool
	tightened  bool
	// started 为这次尝试的开始（第一次发送的开始，见 lastSend）
	started time.Time
	// resends 为这次尝试里同账号重发前被放弃的过载次数，resentAt 为最后一次重发的时刻（UnixNano，0 为没有）
	resends  atomic.Int32
	resentAt atomic.Int64
	// discarded 为最近一次发送的过载发生在输出中途（生成服务丢弃了扣住的非流式输出，见 ObserveDiscard），由记它的 ObserveResend 或 app 层取走
	discarded atomic.Bool
	// heldPending 为生成服务扣住了一次发送的第一个事件（ObserveHeld）、这次发送在收到首个上游事件时的成功还没记进判定：app 层收到
	// EventReplyHeld 时（heldSucceeded）或生成服务之后判断同账号重发（AllowSameAccountResend，先于它读判定的状态）、记重发前的过载
	// （ObserveResend，先于它要记的过载）时谁先拿到锁谁记。EventReplyHeld 经事件流交给 app 层的协程，后两者在生成服务的协程里，没有这把锁时
	// 过载可能先记（刹车误成立、随即被这个成功解除），重发的判断也可能读到这个成功本该解除的刹车（同样的上游，换号或以 503 结束还是同账号重发
	// 看调度）。heldLast 为这次尝试最后一次发送扣住过（它的成功按上面记过，交出首个事件时不再重复记），ObserveResend 开始新的发送时清掉。
	// resentAt 也在锁下更新
	heldMu      sync.Mutex
	heldPending bool
	heldLast    bool
}

var _ aistudio.OverloadPolicy = (*overloadAttemptPolicy)(nil)

// policy 返回这次尝试的同账号重发策略（partition 为租约账号的家分区，started 为这次尝试的开始）；功能关闭时为 nil（不挂，重发与原先相同）
func (run *overloadRun) policy(partition aistudio.PoolScope, accountID string, started time.Time) *overloadAttemptPolicy {
	if run == nil {
		return nil
	}
	return &overloadAttemptPolicy{
		guard: run.guard, model: run.model, partitions: run.servable(), filtered: run.filtered, partition: overloadPartitionOf(partition),
		accountID: accountID, requestID: run.requestID, hold: run.hold,
		bypass: run.bypass, probe: run.ticket != nil, tightened: run.tightened, started: started,
	}
}

// AllowSameAccountResend 判断流尾的模型过载能否照旧在同账号重发：排查与指定账号的请求、响应头已写出（已是 200 流，按原有规则）、
// 或者租约分区按有效状态正常且本请求不是试探、没有在收紧中时照旧重发；过载收紧中、刹车中与试探时不重发，交给换号规则
func (policy *overloadAttemptPolicy) AllowSameAccountResend() bool {
	switch {
	case policy.bypass || policy.hold.Committed():
		return true
	case policy.probe || policy.tightened:
		return false
	}
	// 这次发送扣住时的成功还没记时先记：重发的判断与不扣住时一样，读到的状态已含这个成功（刹车中即已解除）
	policy.heldMu.Lock()
	policy.flushHeldLocked()
	policy.heldMu.Unlock()
	partitions := policy.partitions
	if !policy.filtered && len(partitions) > 1 {
		partitions = policy.guard.servablePartitions(partitions, policy.model)
	}
	return policy.guard.effectiveState(partitions, policy.partition, policy.model) == overloadNormal
}

// ObserveResend 记一次同账号重发前被放弃的过载（elapsed 为这次发送的耗时）：计入判定（可能就此成立刹车），次数与时刻留给 app 层。
// 刚丢弃过扣住的非流式输出时按输出中途的过载记（不计入过载耗时的估计）；这次发送扣住时的成功还没记时先在这里记（见 heldPending）
func (policy *overloadAttemptPolicy) ObserveResend(rpc *aistudio.RPCError, elapsed time.Duration) {
	policy.heldMu.Lock()
	defer policy.heldMu.Unlock()
	policy.flushHeldLocked()
	policy.heldLast = false
	now := policy.guard.clock()
	policy.resends.Add(1)
	policy.resentAt.Store(now.UnixNano())
	policy.guard.observeOverloadFrom(policy.partition, policy.model, policy.accountID, policy.requestID, now.Add(-elapsed), rpc,
		policy.discarded.Swap(false))
}

// ObserveDiscard 记下最近一次发送的过载发生在输出中途（生成服务丢弃了扣住的非流式输出）：记它的 ObserveResend 或 app 层的换号规则据此
// 不计入过载耗时的估计
func (policy *overloadAttemptPolicy) ObserveDiscard() {
	policy.discarded.Store(true)
}

// flushHeldLocked 在生成服务的协程里记还没记的扣住时的成功（调用方持有 heldMu）：按最后一次发送的开始，来源为排查请求或进行中的请求。
// 试探请求不在同账号重发（AllowSameAccountResend 在这之前返回），不会走到这里；万一走到，成功留给 app 层记（试探票的结论只在 app 层的协程里改）
func (policy *overloadAttemptPolicy) flushHeldLocked() {
	if !policy.heldPending || policy.probe {
		return
	}
	policy.heldPending = false
	origin := overloadOriginInflight
	if policy.bypass {
		origin = overloadOriginTrace
	}
	policy.guard.observeSuccess(policy.partition, policy.model, policy.accountID, policy.requestID, policy.lastSend(policy.started), origin)
}

// ObserveHeld 记下生成服务扣住了一次发送的第一个事件（上游已响应）：这次发送的成功待记（见 heldPending），这次发送扣住过（heldLast）
func (policy *overloadAttemptPolicy) ObserveHeld() {
	policy.heldMu.Lock()
	policy.heldPending, policy.heldLast = true, true
	policy.heldMu.Unlock()
}

// finalSendHeld 判断这次尝试最后一次发送扣住过：它的判定成功已在扣住时记过，交出首个事件时不再重复记。最后一次发送没有扣住任何事件
// （比如丢弃重发之后只回了结束帧）时为假，照常记。nil 上为假
func (policy *overloadAttemptPolicy) finalSendHeld() bool {
	if policy == nil {
		return false
	}
	policy.heldMu.Lock()
	defer policy.heldMu.Unlock()
	return policy.heldLast
}

// heldSucceeded 在 app 层收到 EventReplyHeld 时调用：扣住的发送的成功还没记（AllowSameAccountResend 或 ObserveResend 没有先记）时按最后一次
// 发送的开始交给 record 记（record 在锁内运行，之后的 AllowSameAccountResend 与 ObserveResend 等它记完）。nil 上直接按 started 记
func (policy *overloadAttemptPolicy) heldSucceeded(started time.Time, record func(time.Time)) {
	if policy == nil {
		record(started)
		return
	}
	policy.heldMu.Lock()
	defer policy.heldMu.Unlock()
	if policy.heldPending {
		policy.heldPending = false
		record(policy.lastSend(started))
	}
}

// takeDiscarded 取走“最近一次发送的过载发生在输出中途”（app 层记这次尝试最后的过载时用）。nil 上为假
func (policy *overloadAttemptPolicy) takeDiscarded() bool {
	return policy != nil && policy.discarded.Swap(false)
}

// lastSend 返回这次尝试最后一次发送的开始时刻：有同账号重发时为最后一次重发的时刻，否则为 started（这次尝试的开始）。nil 上为 started
func (policy *overloadAttemptPolicy) lastSend(started time.Time) time.Time {
	if policy == nil {
		return started
	}
	if at := policy.resentAt.Load(); at != 0 {
		if resent := time.Unix(0, at); resent.After(started) {
			return resent
		}
	}
	return started
}

// absorb 把这次尝试里同账号重发前被放弃的过载计入本请求的过载次数（app 层只看到最后一次）
func (run *overloadRun) absorb(policy *overloadAttemptPolicy) {
	if run == nil || policy == nil {
		return
	}
	if resends := int(policy.resends.Swap(0)); resends > 0 {
		run.overloads += resends
		if run.accounts == nil {
			run.accounts = make(map[string]struct{})
		}
		run.accounts[policy.accountID] = struct{}{}
	}
}

// overloadAttempt 为一次以模型过载结束、还可以换号的尝试（交给 afterOverload）：partition 为租约账号的家分区，label 为账号（写时间线的来源），
// err 为这次尝试本身的错误，backoff 为这次换号的退避（流式请求据此判断距写出响应头的剩余时间够不够再试一次）
type overloadAttempt struct {
	partition aistudio.PoolScope
	label     string
	err       error
	backoff   time.Duration
}

// afterOverload 决定以模型过载结束的这次尝试之后是否不再换号（规则见 decideAfterOverload），返回 true 时调用方不再换号（不回原账号、不退避）。
// 不再换号之前先扣住流式响应头：API 层恰好在这之前按等待到期写出了响应头（已是 200 流）时改为按原有规则继续换号，不截停（避免流内错误）。
// 继续换号且要扣住时扣住响应头，按收紧规则计数时记下已再换的账号数
func (run *overloadRun) afterOverload(attempt overloadAttempt) bool {
	if run == nil {
		return false
	}
	guard := run.guard
	partition := overloadPartitionOf(attempt.partition)
	in := overloadDecisionInput{
		retry: guard.retryValue(), effective: run.effective(partition), probe: run.isProbe(), tightened: run.tightened,
		bypass: run.bypass, committed: run.hold.Committed(), after: run.after,
	}
	if remaining, ok := run.hold.CapRemaining(guard.clock()); ok {
		in.streaming, in.capRemaining = true, remaining
		in.estimate, in.backoff = guard.estimate(partition, run.model), attempt.backoff
	}
	stop, reason, pin, tighten := decideAfterOverload(in, guard.params)
	if stop && run.hold != nil && !run.pin() {
		stop, pin, tighten, in.committed = false, false, false, true
	}
	switch {
	case stop:
		var rpcError *aistudio.RPCError
		errors.As(attempt.err, &rpcError)
		run.stopReason, run.stopPartition = reason, partition
		run.stopText = overloadStopText(reason, in.retry, in.capRemaining)
		run.stopUntil, run.stopBraking = guard.retryAt(aistudio.ModelOverloadKindFastFail, run.servable(), partition, run.model, rpcError, run.bypass)
		if run.fallbackTarget {
			// 改用其他模型的目标：不是这个请求的结果（记为目标“不可用”，之后按 MODEL_FALLBACKS 的结果或源模型的错误结束，不返回 503）
			run.note(attempt.label, "WARN", "目标模型过载快速失败，记为不可用 | 原因="+run.stopText)
		} else {
			run.note(attempt.label, "WARN", fmt.Sprintf("模型过载，不再换号，返回 503 | 原因=%s | 建议重试=%s",
				run.stopText, overloadRetryText(run.stopUntil.Sub(guard.clock()))))
		}
		return true
	case in.committed && !in.bypass && in.effective == overloadBraking && !run.committedNoted:
		run.committedNoted = true
		run.note(attempt.label, "INFO", "模型过载刹车中，响应头已写出，按原规则换号")
	}
	if pin {
		run.pin()
	}
	if tighten {
		run.tightened = true
		run.after++
		run.note(attempt.label, "WARN", fmt.Sprintf("模型过载，按收紧规则换号 | 本请求过载=%d | 还能再换=%d 个",
			run.overloads, max(in.retry-run.after, 0)))
	}
	return false
}

// overloadRetryText 返回请求时间线与错误文案里的建议重试间隔：向上取整到秒，至少 1 秒
func overloadRetryText(wait time.Duration) string {
	return fmt.Sprintf("%ds", max(int64(math.Ceil(wait.Seconds())), 1))
}

// wrapEnd 在换号循环结束后把以模型过载结束的错误包装成 aistudio.ModelOverloadedError（对外 503、Retry-After 与原因头，账本文案按情形区分）：
// 按收紧或刹车规则不再换号的为过载快速失败，其余（正常状态按原有规则换号用尽：连续失败上限、号池里没有其他可试的账户等）为换号用尽仍过载。
// 不变的情形：功能关闭、请求已结束（超时或取消）、首事件前期限截断（cut）、已是包装（刹车拒绝）、额度不足（分类在前）、最后的错误不是过载。
// tried 为本请求试过的账号数。最近一小时的计数不在这里记：请求最终以它结束时才记（改用其他模型的目标以过载结束时请求按源模型的错误结束，
// 不算，见 overloadGuard.noteEnd）
func (run *overloadRun) wrapEnd(ctx context.Context, err error, cut bool, tried int) error {
	if run == nil || err == nil || cut || ctx.Err() != nil {
		return err
	}
	var overloaded *aistudio.ModelOverloadedError
	var quota *aistudio.PrimaryQuotaError
	// 抗截断救不回、按失败方式 error 返回的错误（原因可能是过载收紧中不在同账号续写）：对外照 502 返回，不包装成过载的 503
	var failed *aistudio.AntiTruncationFailedError
	if errors.As(err, &overloaded) || errors.As(err, &quota) || errors.As(err, &failed) || !aistudio.ModelOverloadFailure(err) {
		return err
	}
	var rpcError *aistudio.RPCError
	errors.As(err, &rpcError)
	guard := run.guard
	kind, partition, until, braking, reason := aistudio.ModelOverloadKindExhausted, run.lastPartition, time.Time{}, false, ""
	if run.stopReason != overloadStopNone {
		kind, partition, until, braking, reason = aistudio.ModelOverloadKindFastFail, run.stopPartition, run.stopUntil, run.stopBraking, run.stopText
	} else {
		until, braking = guard.retryAt(kind, run.servable(), partition, run.model, rpcError, run.bypass)
	}
	retry := overloadRetryText(until.Sub(guard.clock()))
	detail := fmt.Sprintf("号池=%s | 模型=%s | 分区=%s", overloadPoolLabel(run.scope), run.model, overloadPartitionLabel(partition))
	if reason != "" {
		detail += " | 原因=" + reason
	}
	detail += fmt.Sprintf(" | 本请求过载 %d 次、试过 %d 个账号 | 建议重试=%s", run.overloads, tried, retry)
	switch {
	case kind != aistudio.ModelOverloadKindExhausted:
	case run.fallbackTarget:
		// 改用其他模型的目标：记为目标“不可用”，请求之后按 MODEL_FALLBACKS 的结果或源模型的错误结束，不返回 503
		run.note("service", "WARN", fmt.Sprintf("目标模型换号用尽仍过载，记为不可用 | 本请求过载=%d | 试过=%d 个账号", run.overloads, tried))
	default:
		run.note("service", "WARN", fmt.Sprintf("换号用尽仍过载，返回 503 | 本请求过载=%d | 试过=%d 个账号 | 建议重试=%s",
			run.overloads, tried, retry))
	}
	return &aistudio.ModelOverloadedError{
		Kind: kind, Model: run.model, Pool: run.scope, Partition: partition, Until: until, Braking: braking, Detail: detail, Cause: err,
	}
}

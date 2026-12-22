package aistudio

import (
	"context"
	"slices"
	"time"
)

// 失败兜底的观察器（AUTO_BUILTIN_TOOLS 不是 off，docs/auto-tools.md 5.3）：模型想调某个没开的内置工具时，只要客户端还没收到内容，同账号打开它重新生成。
// 现有规则“交出过任何事件就不再重新生成”是整个网关的不变量（交出的事件已经过 app 层的首事件判定、降级判定与访问日志，撤不回），而 thinking 模型
// “先思考、再以 MALFORMED_FUNCTION_CALL 结束”是常态，不扣住思考就永远兜不了底。所以可能兜底、且这次发送没有任何工具的请求先扣住思考（非流式一律扣到
// 本次结束；流式只对最后一条用户消息命中 4.8 提示词表的请求扣，最多 autoToolThoughtHoldLimit），幽灵调用与代码执行片段放进同一个缓冲先截住。
//
//   - 每次 Generate 一个，由 applyInitial 交来“总条件是否成立”与“可开集合”（按客户端的请求算，之后不对已加工具的请求重判），由 Generate 交来放行
//     （forward：工具约束核对加 deliverOne，观察器只在工具约束为空时武装，等同 deliverOne）与提交（commit：期限、次数、准入，全部通过即已占用一次重新生成
//     与一次重发名额）两个闭包。解码在 Generate 的同一个 goroutine 里运行，观察器的状态只在这个 goroutine 里读写
//   - 缓冲按到达顺序排列：扣住的思考、签名，截住的调用与片段都放进这同一个缓冲；放出时整个缓冲按原顺序经 forward 交出，一个不少，所以放出的事件与原来
//     内容、顺序完全相同，只是更晚交给 app 层，并且都在最终结束事件之前（Generate 的结束事件在重发循环之后才发出）
//   - 不变量：保留的信号要么由 Generate 的兜底分支消费（consume，之后 reset 丢弃缓冲），要么在出口前经 release 放出并退还占用的次数
//   - 不兜底时与原来的差别只有交给 app 层的时刻：正常回答时思考在正文第一个事件到来时一并放出；以拦截、other、断流等结束时在本次结束时放出，随后原有
//     分支看到 delivered 为真、照原样结束。首事件计时已暂停（PauseFirstEvent），不会因扣住被首事件超时打断
//   - 普通请求、抗截断关闭的 long-（legacy）与建不出续写计划的 full- 在 Generate 解码结束后 resolve；建出续写计划的 long-/full- 的第一轮在续写循环里、
//     判定之前由钩子 resolve（longOutputRounds.settleAuto，另传抗截断范围的三条排除条件，docs/auto-tools.md 5.5），Generate 之后的 resolve 返回同一结果；
//     续写发了第二轮之后观察器对之后的发送失效。full- 的思考不算交出，不扣思考，幽灵调用与代码执行片段先于 full- 的扣住缓冲截住

// autoToolThoughtHoldLimit 为流式请求扣住的上限（默认 15 秒，测试可改小）：距第一次往缓冲里放事件满这么久，由之后的第一个事件或 resolve 发现，把缓冲按原
// 顺序放出，这次发送不再兜底（写 L6）。没有定时器，客户端看到的延迟是“满上限后上游的下一个事件”到来的时刻；非流式不设上限
var autoToolThoughtHoldLimit = 15 * time.Second

// autoToolWatchOptions 为建观察器时 Generate 交来的这次 Generate 的情况与闭包
type autoToolWatchOptions struct {
	// stream 为客户端要求流式响应；legacy 为抗截断关闭的 long-（一次解码里可能跨轮，不扣思考）；full 为 full- 请求（思考本来不算交出，不扣思考）
	stream, legacy, full bool
	// unguarded 为这次 Generate 没有工具约束要扣住的事件（toolGuard 为 nil）：观察器只在这时武装
	unguarded bool
	rounds    *longOutputRounds
	budget    *RegenerationBudget
	// forward 放行一个事件（工具约束核对与 deliverOne：full- 放进扣住缓冲或交给 app 层、置 delivered 等），commit 提交一次重新生成（成功时返回占用的序号，
	// 不能时返回原因原文），delivered 返回本次 Generate 已经向客户端交出过内容；pendingText 返回停止序列匹配器暂存着正文（可能是停止序列的开头，还没
	// 经过观察器，之后跟着任何非正文事件——含结束事件——都会先被放出、交给客户端，所以同样按已交出算；没有停止序列时为 nil）
	forward     func(Event) error
	commit      func() (int, string)
	delivered   func() bool
	pendingText func() bool
}

// autoToolWatch 为失败兜底的观察器（见文件开头）
type autoToolWatch struct {
	ctx     context.Context
	plan    *autoToolPlan
	options autoToolWatchOptions

	// 以下为这次发送的状态（arm 起算，reset 丢弃）
	// sent 为这次发送已带的自动工具（客户端没声明工具，Tools.Google 就是自动加的）
	sent []string
	// armed 为这次发送能兜底；holdThoughts 为这次发送扣住思考；hintMissed 为只因流式请求没有命中 4.8 提示词表而没扣思考
	armed, holdThoughts, hintMissed bool
	// done 为观察器对这次发送已失效（放出过、到限、resolve 已算过），之后 admit 一律放行；resolved 为 resolve 已算过
	done, resolved bool
	// buffer 为按到达顺序扣住与截住的事件；captured 为缓冲里有截住的调用或片段
	buffer   []Event
	captured bool
	// bufferedAt 为第一次往缓冲里放事件的时刻，bufferedAfter 为本次发送从开始到那时的耗时（paused 为已暂停首事件计时）
	bufferedAt     time.Time
	bufferedAfter  time.Duration
	paused         bool
	attemptStarted time.Time
	// passedOther 为这次发送放行过思考、签名与“本可截住的调用或片段”（signalLike）以外的事件（“已交出的只有思考”据此判断）
	passedOther bool

	// signal 为已提交、还没消费的信号（resolve 提交后保留，由 Generate 的兜底分支消费，或在出口前经 release 退还）
	signal autoSignal
}

// newAutoToolWatch 建这次 Generate 的观察器：没有自动工具计划（off、救援换号接着写）、或总条件不成立且原因静默（客户端自己决定了工具、Interaction 通道、
// 本请求已停用等）时为 nil，Generate 走原路径。总条件因带原因的条件不成立（不是纯文本、结构化输出、历史有函数调用、拒绝记忆期内）时建一个从不武装的
// 观察器，只在出现信号时写 L4、补 want_*（3.1：不打开原因只在词表命中或出现兜底信号时写）
func newAutoToolWatch(ctx context.Context, plan *autoToolPlan, options autoToolWatchOptions) *autoToolWatch {
	if plan == nil || !plan.eligible && plan.reason == "" {
		return nil
	}
	return &autoToolWatch{ctx: ctx, plan: plan, options: options}
}

// resetSend 清空这次发送的状态（已提交的信号另由 consume、giveUp、release 处理）
func (w *autoToolWatch) resetSend() {
	signal := w.signal
	*w = autoToolWatch{ctx: w.ctx, plan: w.plan, options: w.options, signal: signal}
}

// arm 在每次发送开始解码之前重算这次发送能不能兜底（source 为这次发送的请求，attemptStarted 为这次发送的开始时刻）：配置不是 off、本请求没有停用、
// 总条件成立（applyInitial 按客户端的请求算的结果，不对已加工具的请求重判）、“可开集合 − 这次发送已带的工具”非空、本请求重新生成次数还有剩、续写还没发
// 第二轮、没有工具约束。思考扣住另要求不是 full-、不是 legacy long-、这次发送的请求没有任何工具（已提前开或兜底开过工具的，不再为第二种工具扣思考），
// 并且是非流式、或流式且最后一条用户消息命中 4.8 的提示词表（所有者 12-14 拍板，12.Q4）
func (w *autoToolWatch) arm(source GenerateRequest, attemptStarted time.Time) {
	if w == nil {
		return
	}
	w.resetSend()
	w.sent = slices.Clone(source.Tools.Google)
	w.attemptStarted = attemptStarted
	plan, options := w.plan, w.options
	w.armed = options.unguarded && plan.eligible && plan.options != nil && !plan.state.isDisabled() && len(w.openableLeft()) > 0 &&
		options.budget.Remaining() > 0 && !options.rounds.started()
	holdable := w.armed && !options.full && !options.legacy && len(w.sent) == 0
	w.holdThoughts = holdable && (!options.stream || plan.holdHint)
	w.hintMissed = holdable && options.stream && !plan.holdHint
}

// openableLeft 返回“可开集合 − 这次发送已带的工具”（按固定顺序）
func (w *autoToolWatch) openableLeft() []string {
	var left []string
	for _, tool := range w.plan.openable {
		if !slices.Contains(w.sent, tool) {
			left = append(left, tool)
		}
	}
	return left
}

// live 判断观察器对这次发送有效（已武装、还没失效）
func (w *autoToolWatch) live() bool {
	return w.armed && !w.done
}

// holding 判断缓冲里有扣住或截住、还没放出的事件（中断记录的“已交出”、legacy 与 Build 的“已交出”判断按已交出算：不兜底时它们随后原样放出，
// 与原来交出的时刻只差这一段；兜底放弃这次时由 Generate 改回未交出）
func (w *autoToolWatch) holding() bool {
	return w != nil && len(w.buffer) > 0
}

// holdExpired 判断流式请求还扣着事件、距第一次往缓冲里放事件已满 autoToolThoughtHoldLimit（admit 发现到限时已先放出，之后的信号按“客户端已收到内容”
// 处理；resolve 发现到限时原因为“思考已扣住满 15 秒”）
func (w *autoToolWatch) holdExpired() bool {
	return w.options.stream && len(w.buffer) > 0 && time.Since(w.bufferedAt) >= autoToolThoughtHoldLimit
}

// mayFallback 判断这次发送以 finish 结束时扣着的事件还可能被兜底放弃（legacy 的轮末报告据此决定写不写）：还扣着事件、结束不属于 5.1 先排除的那一类
// （autoExcludedFinish：读不出的结束原因、上游拦截类结束原因、malformed_response 等）、没有扣住满上限。扣着的事件都经第 2、3 步截住（或扣住的思考），resolve 第 1–3 项此时都成立，
// 只差第 4 项 commit（期限、次数、准入）要到 resolve 才知道
func (w *autoToolWatch) mayFallback(finish *Event) bool {
	return w.holding() && !autoExcludedFinish(finish) && !w.holdExpired()
}

// pass 放行一个事件（记下放行过思考、签名与本可截住的调用或片段以外的事件）
func (w *autoToolWatch) pass(event Event) error {
	if event.Kind != EventReasoning && event.Kind != EventThoughtSignature && !w.signalLike(event) {
		w.passedOther = true
	}
	return w.options.forward(event)
}

// signalLike 判断事件属于第 2、3 步截住的那一类：函数调用的名字映射到“可开集合 − 已带”里的内置工具，或代码执行在其中时的代码执行片段（不看已交出与
// 续写）。流式没命中 4.8 时思考先放行、delivered 已为真，这类事件随后截不住而放行；它们本身就是信号，扣住思考本可以截住它们兜底，所以不算“思考与签名
// 以外的内容”，L4 原因照写“流式请求没有查资料类字眼，思考未扣住”（docs/auto-tools.md 5.3）
func (w *autoToolWatch) signalLike(event Event) bool {
	switch event.Kind {
	case EventToolCall:
		return event.ToolCall != nil && slices.Contains(w.openableLeft(), builtinToolFor(event.ToolCall.Name))
	case EventExecutableCode, EventCodeExecutionResult:
		return slices.Contains(w.openableLeft(), autoToolCode)
	}
	return false
}

// flush 把缓冲按原顺序放出（经 forward，delivered 照常置真）；放出出错（客户端已断开）时返回那个错误，其余事件不再放出
func (w *autoToolWatch) flush() error {
	events := w.buffer
	w.buffer, w.captured = nil, false
	for _, event := range events {
		if err := w.pass(event); err != nil {
			return err
		}
	}
	return nil
}

// hold 把事件放进缓冲：这次发送第一次往缓冲里放事件时暂停首事件计时（上游已经有了响应；app 层同时退出首事件前的固定期限，改按上游活动判空闲）、记下
// 到这时的耗时；本请求第一次扣住思考时写 L5。captured 为截住的调用或片段
func (w *autoToolWatch) hold(event Event, captured bool) {
	if !w.paused {
		w.paused = true
		w.bufferedAt = time.Now()
		w.bufferedAfter = w.bufferedAt.Sub(w.attemptStarted)
		if clock := firstEventClockFrom(w.ctx); clock != nil {
			clock.PauseFirstEvent()
		}
	}
	if !captured && w.plan.state.noteOnce("L5") {
		ReportRequestInfo(w.ctx, autoHoldInfo(w.bufferedAfter))
	}
	w.buffer = append(w.buffer, event)
	w.captured = w.captured || captured
}

// capturable 判断这次发送可以截住这个事件：属于第 2、3 步那一类（signalLike）、本次还没交出过、此刻续写还没发第二轮
func (w *autoToolWatch) capturable(event Event) bool {
	return w.signalLike(event) && !w.delivered() && !w.options.rounds.started()
}

// delivered 判断本次 Generate 已经向客户端交出过内容，或停止序列匹配器暂存着随后一定交出的正文
func (w *autoToolWatch) delivered() bool {
	return w.options.delivered() || w.pendingText()
}

// pendingText 判断停止序列匹配器暂存着正文（暂存的正文没经过观察器，passedOther 不因它置真）
func (w *autoToolWatch) pendingText() bool {
	return w.options.pendingText != nil && w.options.pendingText()
}

// admit 处理一个内容事件（Generate 的 emitEvent 里，output.observe 与 HideThinking 换成签名事件之后、工具约束核对之前；用量与结束事件不经过这里）：
// 观察器对这次发送已失效时一律放行。否则先查扣住上限：到限就把缓冲按原顺序放出、再放行这个事件，这次发送之后观察器失效（写 L6）。没到限时：
//
//  0. 缓冲里已有截住的调用或片段，又来了第 2、3 步截不住的任何事件（含思考）：先放出缓冲，再放行这个事件，观察器失效；
//  1. 思考与独立签名：扣住思考时放进缓冲（第一次放时暂停首事件计时、写 L5）；不扣时直接放行，观察器不因此失效（思考一放行 delivered 即为真，第 2、3 步
//     自然不再成立；full- 的思考不算交出，之后的幽灵调用仍要截住）；
//  2. 函数调用，名字映射到内置工具、在“可开集合 − 已带”里、本次还没交出过、此刻续写还没发第二轮：截住（接连的几个都截住，信号取第一个）；
//  3. 代码执行片段，代码执行在“可开集合 − 已带”里、同样的条件：截住；
//  4. 其他事件（正文、媒体、来源、映射不到或条件不成立的调用与片段等）：先放出缓冲，再放行这个事件，观察器失效
func (w *autoToolWatch) admit(event Event) error {
	if !w.live() {
		return w.pass(event)
	}
	if w.holdExpired() {
		w.done = true
		if err := w.flush(); err != nil {
			return err
		}
		w.noteExpired()
		return w.pass(event)
	}
	switch {
	case w.capturable(event):
		// 第 2、3 步：截住（接连的几个调用或片段都截住，信号取第一个；代码执行片段通常是代码与结果两个 part）
		w.hold(event, true)
		return nil
	case w.captured:
		// 第 0 步
	case event.Kind == EventReasoning || event.Kind == EventThoughtSignature:
		if !w.holdThoughts {
			return w.pass(event)
		}
		w.hold(event, false)
		return nil
	}
	w.done = true
	if err := w.flush(); err != nil {
		return err
	}
	return w.pass(event)
}

// noteExpired 写扣住满上限、先交出的日志行（L6，每请求最多一行）
func (w *autoToolWatch) noteExpired() {
	if w.plan.state.noteOnce("L6") {
		ReportRequestInfo(w.ctx, autoHoldExpiredInfo())
	}
}

// noteSkipped 写有信号但没兜底的日志行（L4，每请求每工具一行），want 为真时补 want_*（模型想调但没打开）
func (w *autoToolWatch) noteSkipped(signal autoSignal, reason string, want bool) {
	if w.plan.state.noteOnce("L4:" + signal.tool) {
		ReportRequestInfo(w.ctx, autoSkipFallbackInfo(signal, reason))
	}
	if want {
		interruptRecordFrom(w.ctx).addFlag(autoWantFlag(signal.tool))
	}
}

// blocker 按 resolve 的第 1–3 项检查信号能不能打开（第 4 项 commit 由调用方做）：blocked 为开不了；reason 为原因原文（为空时静默：客户端自己决定了工具、
// 本请求已停用等不写日志）；want 为补 want_*（信号的工具已在这次发送里时不补：那是工具已开、调用格式坏了）
func (w *autoToolWatch) blocker(signal autoSignal, expired bool) (blocked bool, reason string, want bool) {
	plan := w.plan
	switch {
	case slices.Contains(w.sent, signal.tool):
		return true, autoReasonOpened(signal.tool), false
	case !plan.eligible || !plan.opens(signal.tool):
		reason, silent := plan.toolReason(signal.tool, plan.model)
		if silent {
			return true, "", false
		}
		return true, reason, true
	case plan.state.isDisabled():
		// 本请求已因上游报错停用自动工具（已写 L7 或 L10）
		return true, "", false
	case expired:
		return true, autoReasonHoldExpired(), true
	case w.delivered() || w.options.rounds.started():
		if w.hintMissed && !w.passedOther && !w.pendingText() {
			// 流式、没命中 4.8、已交出的只有思考（暂存的正文随后也会交出，有它时按“客户端已收到内容”）
			return true, autoReasonNoHint, true
		}
		return true, autoReasonDelivered, true
	}
	return false, "", false
}

// resolve 在这次发送解码结束后按 5.1 求兜底信号（每次发送只算一次；算完之后观察器对这次发送永久失效，之后 admit 一律放行）。finish 为这次的结束事件，
// output 为这次的输出（截住的调用与片段也在里面），wrapLast 为包裹轮的摘要，err 为解码的结果，excluded 为抗截断范围第一轮钩子另有的排除条件（普通请求与
// legacy 恒为假）。信号存在时依次检查：工具在“可开集合 − 已带”里（url_context 另查敏感链接）、没有扣住满上限、本次还没交出过且续写还没发第二轮、commit
// 成功（期限、次数、准入）。全部通过时保留缓冲与已提交的信号（Generate 的兜底分支随后一定重新生成）；否则把缓冲按原顺序放出，有信号而开不了时写 L4、
// 补 want_*。返回放出时的错误（客户端已断开）
func (w *autoToolWatch) resolve(finish *Event, output *generatedOutputParts, wrapLast wrapRoundInfo, err error, excluded bool) error {
	if w == nil || w.resolved {
		return nil
	}
	w.resolved, w.done = true, true
	signal := autoSignalFor(finish, output, wrapLast, err, excluded, w.sent)
	expired := w.holdExpired()
	reason, want, skipped := "", false, false
	if signal.tool != "" {
		var blocked bool
		if blocked, reason, want = w.blocker(signal, expired); !blocked {
			sequence, denied := w.options.commit()
			if denied == "" {
				signal.sequence = sequence
				w.signal = signal
				return nil
			}
			reason, want = denied, true
		}
		skipped = reason != ""
	}
	flushErr := w.flush()
	if expired {
		w.noteExpired()
	}
	if skipped {
		w.noteSkipped(signal, reason, want)
	}
	return flushErr
}

// committed 返回已提交、还没消费的信号（没有时 tool 为空）
func (w *autoToolWatch) committed() autoSignal {
	if w == nil {
		return autoSignal{}
	}
	return w.signal
}

// pending 判断有已提交、还没消费的信号
func (w *autoToolWatch) pending() bool {
	return w != nil && w.signal.tool != ""
}

// consume 消费已提交的信号（Generate 的兜底分支打开工具重新生成时；不退还次数）。缓冲留到随后的 reset 丢弃（属于被放弃的这次发送）
func (w *autoToolWatch) consume() {
	if w != nil {
		w.signal = autoSignal{}
	}
}

// giveUp 放弃已提交的信号（提交之后请求才被取消）：退还占用的次数，把缓冲按原顺序放出，写 L4、补 want_*。返回放出时的错误
func (w *autoToolWatch) giveUp(ctx context.Context, signal autoSignal, reason string) error {
	if w == nil {
		return nil
	}
	if w.signal.tool != "" {
		w.signal = autoSignal{}
		w.options.budget.giveBack()
	}
	err := w.flush()
	if w.plan.state.noteOnce("L4:" + signal.tool) {
		ReportRequestInfo(ctx, autoSkipFallbackInfo(signal, reason))
	}
	interruptRecordFrom(ctx).addFlag(autoWantFlag(signal.tool))
	return err
}

// release 在出口前放出（幂等）：缓冲里还有事件时按原顺序放出；还有未消费的已提交信号时清除它并退还占用的次数。Generate 在重发循环结束之后、处理停止序列与
// 结束事件之前调用一次（保留的信号要么已由兜底分支消费，要么在这里放出）。返回放出时的错误
func (w *autoToolWatch) release() error {
	if w == nil {
		return nil
	}
	if w.signal.tool != "" {
		w.signal = autoSignal{}
		w.options.budget.giveBack()
	}
	return w.flush()
}

// reset 在重新发送之前丢弃缓冲（属于被放弃的这次发送，与工具约束扣住的事件同理），下一次发送开始时 arm 重新武装（已带的工具变多、次数变少）
func (w *autoToolWatch) reset() {
	if w != nil {
		w.resetSend()
	}
}

// firstEventElapsed 返回判断首事件超时够不够再来一次时用的耗时：这次发送放进过缓冲时为到第一个放进缓冲的事件的耗时（首事件计时那时已暂停），否则为 elapsed
func (w *autoToolWatch) firstEventElapsed(elapsed time.Duration) time.Duration {
	if w == nil || !w.paused {
		return elapsed
	}
	return w.bufferedAfter
}

// noteAfterDelivery 在已交出之后观测（只记不动，5.6）：交出之后模型仍去调没开的内置工具时写 L4（原因“客户端已收到内容…”）并补 want_*，每请求每工具最多
// 一行。判断用 5.1 的信号（排除条件相同，excluded 为抗截断范围的三条，调用方只在这一轮没有以错误结束时调用；wrapLast 为这一轮的包裹摘要，工具包裹的 full-
// 里幽灵调用被 wrapRound.unpack 吞掉、结束说明已被改写，据它认出“包裹轮里的调用”，没有包裹时为零值）；工具已在这次发送的请求里时不记（工具已开、调用格式
// 坏了），总条件不成立（客户端声明了工具等）或本请求已因上游报错停用自动工具（已写 L7 或 L10）时也不记。检查点两处：抗截断范围的续写循环每轮末
// （continuation.go），普通请求、legacy 与建不出续写计划的 full- 在 Generate 的出口
func (w *autoToolWatch) noteAfterDelivery(finish *Event, parts generatedOutputParts, wrapLast wrapRoundInfo, excluded bool) {
	if w == nil || !w.plan.eligible || w.plan.state.isDisabled() {
		return
	}
	signal := autoSignalFor(finish, &parts, wrapLast, nil, excluded, w.sent)
	if signal.tool == "" || slices.Contains(w.sent, signal.tool) {
		return
	}
	w.noteSkipped(signal, autoReasonDelivered, true)
}

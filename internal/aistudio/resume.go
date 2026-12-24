package aistudio

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// 救援时换号（第 7 步，docs/anti-truncation.md 3.12；所有者第 22 条）：抗截断请求某一轮因账号失败——上游 429（额度类，与 app 的 applyQuotaCooldown
// 同一套判断，见 QuotaCooldownForError）、401（登录失效，DefinitiveAuthenticationFailure），或发送救援轮前被由 429 写入的额度类冷却拦下
// （AccountCoolingDownError 且冷却类别为每日限额或分钟限额/限流，判定表第 14a 行）——而这个请求允许换号（GenerateRequest.ResumeSwitch，3.12.4）、
// 换号次数还没用完（每请求最多 resumeMaxSwitches 次）时，续写循环不体面结束：先报告一次“准备换号”的进度（ContinuationSwitching，只写日志、
// 不处理账号状态），关闭这一轮的响应体，交出 *ResumableError（续写状态 + 原因）。这一轮及以前的用量、结束事件都不发出，留在状态里。
// 拦截类原因（内容类拦截阶梯第 4 级的拦截换号除外，见下）、策略提示帧嫌疑、504、过载（码 14 或 503 high demand）、403、由 403 写入的冷却（需要验证账号、
// 单模型 403 阶梯冷却、连续 403 自动暂停）与其他冷却、MALFORMED_RESPONSE 一律不走这条路（判定表的白名单只认上面三种）。
//
// 拦截换号（docs/anti-truncation.md 3.12、3.14.6，ANTI_TRUNCATION_BLOCK_SWITCH，默认关闭）：内容类拦截（safety、recitation、blocklist、
// prohibited_content、spii）的救援阶梯走到第 4 级时，这一级可以改在新账号上发，每请求最多 blockMaxSwitches 次、计入上面的 resumeMaxSwitches。
// 同样交出 *ResumableError，Cause 为 *BlockedSwitchError（不是账号失败）：生成服务据此可换号，但旧账号不冷却、不复核、不记 4xx 证据、不计连续失败、
// 不退避、不计出口失败。账号级或未知的拦截原因（pup_limited_disabled、escalation、provider_N、model_armor 等）一律不换号。
//
// full- 请求在扣住阶段：*ResumableError 就是 Generate 交给 app 的“首个事件”错误，app 的换号循环把状态挂到下一次尝试的 GenerateRequest.Resume 上，
// 限定 Playground。long- 请求已交出（at7b）：*ResumableError 作为流内错误交给 app 的转发，转发不交给客户端，按流内错误处理旧账号一次、释放旧租约，
// 生成服务另开一次“续写运行”（同样限定 Playground、只用已启动的 Worker、只试一个新账号），新账号的事件接着交给同一个下游，客户端只看到一条回复；
// 交出时停止序列匹配器暂存的正文与观察到的输出片段同样随状态交出（之前各轮已交给客户端，不放进 held）。
//
// 接着写（Generate 见到 Resume）：续写计划按状态（官网续写一律改成模拟续写：换号后没有续写凭证，与 3.11 同一条路径，新账号有没有能力码 91 都一样），
// 第 0 轮直接发续写轮（由续写循环自己预占、等准入并发送，与第二轮起相同；模拟续写，开头带接缝处理，思考降到最低；只交出了思考时不带模型轮），
// 用量、轮数、各类每请求 1 次的计数与同因护栏从状态接着算；full- 之前各轮的正文与来源先放进新一次 Generate 的扣住缓冲（旧的那次扣住的内容没有
// 交给 app），重新生成按内容已交出处理（不在新账号上从头重来）。包裹的 full- 按回执续接（W12）：包裹状态随续写状态交出，续接历史里的签名换号后
// 一律改为不带（编码时补跳过值，签名只对签发它的账号与会话有效）。模型目录与请求上下文按新账号重新取。

// resumeMaxSwitches 为每请求最多的救援换号次数（docs/anti-truncation.md 1.2 第 3 条、3.12.3）：与救援轮数上限、每请求 8 个不同账号的上限、
// app 换号循环原有的额度换号上限与登录失效换号上限同时生效，先到先停
const resumeMaxSwitches = 2

// blockMaxSwitches 为每请求最多因拦截换号的次数（docs/anti-truncation.md 3.12.3、3.14.6）：同时计入 resumeMaxSwitches
const blockMaxSwitches = 1

// 救援换号的原因（写进日志，docs/anti-truncation.md 3.12.5 的写法）；ResumeCauseBlockedFormat 为拦截换号的原因（%s 为拦截原因，如 prohibited_content）
const (
	ResumeCauseQuota         = "额度用完（429）"
	ResumeCauseAuth          = "登录失效（401）"
	ResumeCauseCooling       = "账号额度冷却（由 429 写入）"
	ResumeCauseBlockedFormat = "上游拦截（%s）"
)

// BlockedSwitchError 为拦截救援阶梯第 4 级换号接着写的原因（ResumableError.Cause；只写日志与尝试记录，不进客户端文本）。生成服务据此按可换号处理，
// 但不冷却、不复核、不记 4xx 证据、不计连续失败、不退避、不计出口失败（docs/anti-truncation.md 3.12.2、3.14.6）。Reason 为拦截原因（中断记录的写法）
type BlockedSwitchError struct {
	Reason string
}

func (e *BlockedSwitchError) Error() string {
	return fmt.Sprintf(ResumeCauseBlockedFormat, e.Reason)
}

// BlockedSwitch 判断错误链上有 *BlockedSwitchError（穿过 ResumableError.Unwrap）：这次交出的续写状态是拦截换号，不是账号失败
func BlockedSwitch(err error) bool {
	var blocked *BlockedSwitchError
	return errors.As(err, &blocked)
}

// ResumeState 为救援换号交出的续写状态（docs/anti-truncation.md 3.12.2 共同部分第 1 条）：已写正文与可见片段（含代码执行片段）、之前各轮的来源事件
// （带轮次，在 full- 的扣住内容里）、合并用量、累计输出与输出总上限、救援计数（已用救援轮数、触发码与标志，见 rescueRun）、每请求 1 次的各类计数与
// 同因护栏（请求级的 SameCauseGuard，与上下文上的是同一个对象）、已换号次数（rescueRun.switches）、计划方式（官网续写是否已转成模拟续写）、
// 包裹状态（W12）与 full- 的扣住内容。字段只在交出它的续写循环与接手的 Generate 里先后读写（经错误与事件流传递，不并发）
type ResumeState struct {
	// plan 为交出时的续写计划（副本）；run 为抗截断的计数与记录；wrap 为工具包裹的跨轮状态（没有包裹时为 nil）
	plan *longOutputPlan
	run  *rescueRun
	wrap *wrapRun
	// merged 为各轮合并用量；text 为各轮放行的正文，history 为各轮放行的片段（正文与代码执行，下一轮的模型轮按它构造）；visible 为累计可见正文
	// 字节数（S）；called 为之前各轮交出过客户端函数调用或媒体输出
	merged  *Usage
	text    string
	history roundHistory
	visible int
	called  bool
	// output 为累计输出 token，spent 为其中计入总上限的部分（见 decodeRounds），total 为输出总上限，firstLimit 为第一轮实际发送的上限
	output, spent, total, firstLimit int64
	// next 为接着发的那一轮（换号后的第 0 轮），round 为它的轮次（从 0 计）
	next  nextRound
	round int
	// checkRound 为出错的这一轮是有官网续写能力的模型的核对轮，checkStands 为核对前的 stop 仍然成立（见 rescueRun.checkStands）：换不成号就是核对没问成，
	// 按 checkEnding 的规则结束（见 GiveUp）
	checkRound, checkStands bool
	// endMarker 为原请求加了结束标记（接手的 Generate 照样加，系统指令与历史补的标记与之前各轮相同）
	endMarker bool
	// autoTools 为原请求自动打开的内置工具（AUTO_BUILTIN_TOOLS，按加入顺序，见 auto_tools.go）：接手的 Generate 在 restoreInjection 之前按原顺序原样加回，
	// 不按新账号重新判断（续写各轮的工具与之前各轮逐字节相同，docs/auto-tools.md 3.4）；没有自动工具时为空
	autoTools []string
	// autoSearchHandled 为原请求的搜索由自动打开内置工具负责（GenerateRequest.autoSearchHandled）：接手的 Generate 照它决定写不写“要求联网但没开工具”，
	// 不按新账号重新判断（第一次 Generate 没写的那一行续写时不补写）
	autoSearchHandled bool
	// held 为 full- 之前各次 Generate 扣住、还没交给 app 的内容事件（正文、来源、代码执行等，按原顺序；交出 *ResumableError 时由 Generate 填上）；
	// long- 之前各轮已交给客户端，恒为空
	held []Event
	// stopPending 为交出时停止序列匹配器暂存、还没放行的正文（可能是跨在换号接缝上的停止序列的开头，交出 *ResumableError 时由 Generate 填上）：
	// 不当作正文放进 held，接手的 Generate 接着匹配（判定表 3.4 停止序列一行：在合并后的流上匹配）；换不成号时作为正文补在 held 之后（GiveUp）
	stopPending string
	// observed 为之前各次 Generate 观察到的输出片段（停止序列放行之后、隐藏思考之前，见 generatedOutputParts）：接手的 Generate 从它接着记，命中停止序列
	// 时按合并后的输出本地补全用量（与同账号续写时一次 Generate 记全部各轮相同）
	observed generatedOutputParts
}

// ResumableError 为续写循环因账号失败交出续写状态、请生成服务换号接着写（第 7 步，docs/anti-truncation.md 3.12）。Cause 为这一轮的错误（429、401
// 或发出前被冷却拦下；拦截换号时为 *BlockedSwitchError），Reason 为写进日志的中文原因（ResumeCause*），Round 为出错的这一轮（从 1 计），Bytes 为已写的可见正文字节数；Output 为
// 这次 Generate（这个账号）已有上游输出（“已有上游输出”标记）：换号循环据此处理账号状态时不升档（applyQuotaCooldown 的 escalate 为假，共同部分
// 第 3 条）。换号后第 0 轮还没有任何输出就又遇到 429/401 时为假（这个账号没有出过字，按普通的首事件错误处理，也不占每请求 2 次的换号次数）
type ResumableError struct {
	State  *ResumeState
	Cause  error
	Reason string
	Round  int
	Bytes  int
	Output bool
}

func (e *ResumableError) Error() string {
	text := "抗截断：第 " + strconv.Itoa(e.Round) + " 轮因" + e.Reason + "交出续写状态，换号接着写"
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

func (e *ResumableError) Unwrap() error {
	return e.Cause
}

// resumeSwitchCause 判断一轮的错误是换号接着写的原因（判定表第 14a 行），返回写进日志的中文原因：上游 429（额度类，按 QuotaCooldownForError——
// 与 app 的 applyQuotaCooldown 同一套判断：输入超过上限的 429 不算）、401（DefinitiveAuthenticationFailure：Cookie 认证的 RPC 返回 401 或协议
// 错误码 16、登录页跳转），或发出前被由 429 写入的额度类冷却拦下（AccountCoolingDownError 且 CooldownClassOf 为每日限额或分钟限额/限流）。
// 需要验证账号（VerifyParked）、单模型 403 阶梯冷却、连续 403 自动暂停等由 403 写入的冷却（CooldownClassForbidden）与其他冷却（疑似登录失效
// 等待复核、暂时故障）不算；504、过载、403、其他 4xx 与拦截都不是
func resumeSwitchCause(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var cooling *AccountCoolingDownError
	if errors.As(err, &cooling) {
		if cooling.VerifyParked() {
			return "", false
		}
		switch CooldownClassOf(cooling.Reason) {
		case CooldownClassDaily, CooldownClassRate:
			return ResumeCauseCooling, true
		}
		return "", false
	}
	if ModelOverloadFailure(err) {
		return "", false
	}
	if DefinitiveAuthenticationFailure(err) {
		return ResumeCauseAuth, true
	}
	if _, ok := QuotaCooldownForError(err, time.Now()); ok {
		return ResumeCauseQuota, true
	}
	return "", false
}

// switchVerdict 为以账号失败结束的一轮给出换号接着写的判定（调用方已排除上游拦截（拦截类完成帧之后的流尾错误按错误体面结束，救援轮的请求被拦截
// 按第 17 行续写；内容类拦截阶梯第 4 级另走 BlockedSwitchError，见 rescueRun.blockSwitchVerdict）、策略提示帧嫌疑、本轮有工具调用、第一轮还没交出内容与可续写的错误）：请求允许换号、换号次数没用完、错误是 resumeSwitchCause 认的原因时，判定为一轮“换号后的续写轮”（断点续写的写法，触发码 switch，占救援轮数；
// 只交出了思考时不带模型轮、思考降到最低）。resend 为这一轮没有任何输出（发送阶段就失败、或一个事件都没收到）：换号后原样重发这一轮（救援轮在决定时
// 已计入救援轮数、不另占；延长轮这时占一轮救援，见 decodeRounds）。结构化输出的“只体面结束”计划照常体面结束（rescueVerdict）；官网续写在之前的轮次
// 已交出函数调用或媒体输出之后不换号（换号后要改用模拟续写，放不进已交出的调用，由 decodeRounds 改按账号失败体面结束）
func (run *rescueRun) switchVerdict(plan *longOutputPlan, outcome roundOutcome, resend bool) (roundVerdict, bool) {
	if !run.switchAllowed || run.switches >= resumeMaxSwitches {
		return roundVerdict{}, false
	}
	cause, ok := resumeSwitchCause(outcome.err)
	if !ok {
		return roundVerdict{}, false
	}
	verdict := run.rescueVerdict(plan, roundVerdict{
		action: actionRescue, kind: rescueBreak, trigger: "switch", label: cause, reason: ProviderReasonInterrupted,
		plain: outcome.visible == 0, switchAccount: true, resend: resend,
	})
	if verdict.action != actionRescue {
		return roundVerdict{}, false
	}
	return verdict, true
}

// planFor 返回接手的 Generate 用的续写计划（副本）：官网续写一律改成模拟续写（换号后没有续写凭证，与官网续写中途断开同一条路径，见
// afterOfficialBreak），能否原样以模型轮结尾按这次发送的通道现算（prefill.go 的名单与拒绝记忆）
func (state *ResumeState) planFor(channel Channel, now time.Time) *longOutputPlan {
	plan := *state.plan
	if plan.official {
		return plan.afterOfficialBreak(channel, now)
	}
	plan.prefill = NativePrefillModel(plan.model) && !prefillRecentlyRejected(channel, plan.model, now)
	return &plan
}

// restoreInjection 给接手的 Generate 的请求加上与原请求相同的注入：用了工具包裹的照样加 final 声明与交付规则（之后包裹降级的，降级后的基础请求由
// 续写循环按它重建），原请求加了结束标记的照样加（系统指令与历史补的标记与之前各轮相同）。都是按客户端请求确定的写法，与原请求逐字节相同
func (state *ResumeState) restoreInjection(request GenerateRequest) GenerateRequest {
	switch {
	case state.wrap != nil:
		return applyWrap(request)
	case state.endMarker:
		request, _ = withEndMarker(request)
	}
	return request
}

// rebaseWrap 把包裹状态接到接手的 Generate 上（request 为这次发出的第一轮请求，已按 restoreInjection 加上包裹）：回执续接的基础请求、去掉包裹的客户端
// 请求与降级后的基础请求按新请求重建（账号、请求上下文都是新的），续接历史里的签名一律改为不带（编码时补跳过值，W12：签名只对签发它的账号与会话有效）
func (state *ResumeState) rebaseWrap(ctx context.Context, request GenerateRequest) *wrapRun {
	run := state.wrap
	if run == nil {
		return nil
	}
	run.ctx = ctx
	run.base = request
	run.client = unwrapRequest(request)
	if run.degraded {
		run.plain, _ = withEndMarker(run.client)
	}
	history := make([]wrapEntry, len(run.history))
	for index, entry := range run.history {
		if entry.calls != nil {
			calls := make([]Part, len(entry.calls))
			for position, part := range entry.calls {
				part.ThoughtSignature = ""
				if part.FunctionCall != nil {
					call := *part.FunctionCall
					call.ThoughtSignature = ""
					part.FunctionCall = &call
				}
				calls[position] = part
			}
			entry.calls = calls
		}
		history[index] = entry
	}
	run.history = history
	return run
}

// cloneObserved 返回 observed 的独立副本（接手的 Generate 从它接着记；状态本身不改：这次尝试在交出新的状态之前失败时，换号循环把原状态挂到下一次
// 尝试上）。累加缓冲不复制（appendOutputText 按 Text 另起）
func (state *ResumeState) cloneObserved() generatedOutputParts {
	copied := generatedOutputParts{visible: slices.Clone(state.observed.visible), reasoning: slices.Clone(state.observed.reasoning)}
	for index, part := range copied.visible {
		if part.InlineData != nil {
			blob := *part.InlineData
			blob.Data = slices.Clone(blob.Data)
			copied.visible[index].InlineData = &blob
		}
	}
	return copied
}

// Round 返回交出时已合并进回复的上游生成轮数（发送阶段就失败的那一轮不算）
func (state *ResumeState) Round() int {
	if state == nil {
		return 0
	}
	return state.round
}

// GiveUp 在生成服务换不成号（没有可换的账号、换号上限用完等，docs/anti-truncation.md 3.12.2 full- 第 3 条）时按续写状态结束：失败方式 partial 时返回
// 要交给下游的事件（之前各轮扣住的内容、合并用量与 max_tokens 结束，ProviderReason=interrupted）；失败方式 error 时返回 *AntiTruncationFailedError
// （已写内容丢掉）。出错的这一轮是有官网续写能力的模型的核对轮时同 checkEnding：核对前的 stop 仍然成立就按 stop 结束（结果 recovered，标志
// check_failed），不成立时也不返回错误。progress 为抗截断的最终结果（ContinuationResult：生成服务写结果行与账本 recovery；触发码含 switch）。
// reason 为换不成的原因（写进结果行），cause 为最后的错误。ctx 为请求的上下文：partial 交出的扣住内容用上了原请求自动打开的工具时据此补 auto_used
// （docs/auto-tools.md 7.3，见 heldAutoUsed）
func (state *ResumeState) GiveUp(ctx context.Context, reason string, cause error) ([]Event, ContinuationProgress, error) {
	run := state.run
	failure := run.failureError && !state.checkRound
	result, stop := "partial", "换号没有成功（"+reason+"）"
	finish := Event{Kind: EventFinish, FinishReason: "max_tokens", ProviderReason: ProviderReasonInterrupted}
	switch {
	case state.checkStands:
		run.addFlag("check_failed")
		result, stop, finish = "recovered", fmt.Sprintf(checkFailedStop, stop), Event{Kind: EventFinish, FinishReason: "stop"}
	case failure:
		result = "failed"
	}
	progress := ContinuationProgress{
		Stage: ContinuationResult, Mode: state.plan.mode(), Round: state.round, Result: result, Recovery: run.recovery(result),
		Triggers: slices.Clone(run.labels), Rescues: run.rescues, Finish: finish.FinishReason, Stop: stop, Err: cause,
	}
	run.reported = true
	if failure {
		return nil, progress, &AntiTruncationFailedError{Reason: ProviderReasonInterrupted, Cause: cause}
	}
	if state.heldAutoUsed() {
		interruptRecordFrom(ctx).addFlag(flagAutoUsed)
	}
	events := make([]Event, 0, len(state.held)+3)
	events = append(events, state.held...)
	if state.stopPending != "" {
		// 停止序列匹配器在接缝前暂存的正文：没有接着写，不会再命中，照已写内容交出（与同账号续写结束时放出暂存正文相同）
		events = append(events, Event{Kind: EventText, Text: state.stopPending})
	}
	state.held, state.stopPending = nil, ""
	if state.merged != nil {
		usage := *state.merged
		events = append(events, Event{Kind: EventUsage, Usage: &usage})
	}
	return append(events, finish), progress, nil
}

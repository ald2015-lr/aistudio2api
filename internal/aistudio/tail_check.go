package aistudio

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 结尾核对（docs/anti-truncation.md 3.5.5）：模型已表示写完（结尾有 [[END]]，或包裹 more=false），可见正文结尾的代码块或自定义标签却没闭合时，
// 发一轮点名结构的核对，请模型只补上闭合或接着写完。开关为 ANTI_TRUNCATION_TAIL_CHECK（AntiTruncationOptions.TailCheckOff、TailChecks，默认
// fence,tag）。三个挂点：
//   - P1（合并）：本来要发标记核对（缺标记，判定表第 2 行）或包裹 W7 核对、而结尾结构没闭合时，改发结尾核对（结构提示加标记句，或回执指令以
//     wrapTailLeadUndecided 开头），一轮顶两轮，标志 tail_merged；失败语义与原来的核对完全相同（照常经 guard，不做收口检查与失败退回）；
//   - P2（写完之后，判定表第 1a 行）：判定为照上游结束、完成帧 stop 且标记在结尾（含 3.5.2 例外 3 删掉的、写在没闭合代码块里的标记）或包裹 W2，
//     结构没闭合时另发一轮（shapeVerdict，挂在护栏、拦截换号与尾部扣住之后，不经 guard，只看救援轮数、剩余额度与 64 轮三条，发不出就照 stop 结束
//     并写 LT2）；
//   - 收口检查与失败退回（只用于 P2 轮）：整轮落在接缝窗口里时，没有收住任何结构的回复丢掉（shapeGate）；新正文不到 1KB 就失败（断流、出错、
//     拦截、只有思考、从头重写、429 等）时按核对前的 stop 结束（shapeAfter），不受失败方式开关影响，错误挂在结束事件上交给生成服务。这种轮的接缝
//     窗口要凑到去掉重叠之后仍有 1KB 才放行（seamGuard.gated），接缝扣着开头时到达的非正文事件也先扣着（decodeRounds 的 deferred），按到达顺序插回
//     放行的正文，本轮结束时只跟着收口检查真放行、以完成帧 stop 结束的回复交出，不绕过收口检查。
//
// 有官网续写能力的模型（能力码 91，经 Playground 发送，longOutputPlan.continued）另有两条（docs/anti-truncation.md 3.5.5）：核对轮被上游拦截时不进拦截
// 救援阶梯、不重发，回复就此结束（guard）；本请求之前被内容拦截过、P2 轮又失败、结构还开着时不退回核对前的 stop，写出的字照交（shapeGate.keep），
// 断开的照普通救援轮接着续写，其余按没写完结束（length）。标记核对与 P1 轮没问成时怎样结束见 checkEnding。
//
// 核对轮（P1、P2）的接缝按发出时的结尾形态（rescueRun.shapeBefore，新口径）认代码块（seamGuard.useShapeFence：结束标记过滤器的 nextFence 认不出列表里、
// 引用里与缩进 4 格以上的栅栏），包裹时第一段前面只补一个换行（wrapRound.lineBreak）；停在标签头里时接缝不补空格（seamGuard.tagHead）。
//
// 次数：每请求 1 次（同因护栏 sameCauseShape，换号与改用其他模型共用），发出时同时记一次核对（sameCauseCheck），所以一个请求最多 2 轮核对；占
// ANTI_TRUNCATION_MAX_ROUNDS 与硬上限 16，写出 ≥1KB 新正文的照常退还。
//
// 检测：replytail.Classify（全文、接上客户端预填充、CommonMark 栅栏、行首自定义标签，HTML 注释里的不算）加三条触发口径（shapeCandidate）：信息串
// 不是单个语言名的 ~~~ 栅栏（Result.Bare：没有信息串，或 "~~~ 次日 ~~~" 一类分隔线、唱词写法）不触发（常被当作分隔线），栅栏长度超过 16 不触发，
// 自定义标签要有成对证据（系统指令、对话正文或本条回复里出现过 </name>）；停在写到一半的标签头里不要求证据。代码块与标签同时没闭合时按代码块处理
// （栅栏一定在最内层）。HTML 元素（<details> 等）不算。
//
// 日志与账本只记类别、码与字节数，不记正文、提示词与标签名：触发码 tail_fence、tail_tag；标志 tail_merged、tail_kept、tail_closed、tail_more、
// tail_short、tail_dropped、tail_failed、tail_unclosed

const (
	// shapeTagLimit 为一次核对最多点名的自定义标签个数（从最内层往外取）
	shapeTagLimit = 3
	// shapeFenceRunLimit 为能点名的栅栏最长长度：更长的栅栏照写进提示没有意义，不触发
	shapeFenceRunLimit = 16
)

// 结尾核对的触发码与中文原因（账本 recovery 与日志，docs/anti-truncation.md 3.17）
const (
	shapeTriggerFence = "tail_fence"
	shapeTriggerTag   = "tail_tag"
	shapeLabelFence   = "结尾代码块没闭合"
	shapeLabelTag     = "结尾标签没闭合"
	shapeLabelHead    = "结尾停在标签中间"
)

// 结尾核对写进请求日志的说明（INFO，docs/anti-truncation.md 3.17 的 LT2、LT3、LT6）与不续写的原因（LT4，经最终结果的“不续写：<原因>”写出）
const (
	// shapeSkipInfo 为结构没闭合、模型也表示写完了，却不核对（每请求最多一行，后接原因）
	shapeSkipInfo = "抗截断 | 结尾未闭合，不核对："
	// shapeDroppedInfo 为收口检查丢掉了结尾核对轮的回复（字节数）
	shapeDroppedInfo = "抗截断 | 结尾核对轮的回复没有收住结构，已丢弃（%d 字节）"
	// shapePreambleInfo 为收口检查去掉了结尾核对轮回复的第一行前言（沿用接缝日志的写法，规则名 seamRulePreamble）
	shapePreambleInfo = "自动续写 | 第 %d 轮接缝处理 | 规则=%s | 去掉=%d 字节"
	// shapeStillOpenStop 为发过结尾核对、请求结束时仍有结构没闭合
	shapeStillOpenStop = "结尾核对后仍没闭合"
	// shapeDroppedStop、shapeRewriteStop、shapeFailedStop 为结尾核对轮（P2）的失败退回：按核对前的 stop 结束
	shapeDroppedStop = "结尾核对轮的回复没有收住结构，已丢弃，按核对前的 stop 结束"
	shapeRewriteStop = "结尾核对轮从头重写，已丢弃，按核对前的 stop 结束"
	shapeFailedStop  = "结尾核对轮%s，按核对前的 stop 结束"
)

// 不核对的原因（LT2，写在 shapeSkipInfo 之后；救援轮数用完照抄 budgetStop 的文字）
const (
	shapeSkipTrailer   = "完成帧 stop 之后流尾报错"
	shapeSkipMalformed = "malformed_response 之后不核对"
	shapeSkipNoPair    = "标签没有成对写法"
	shapeSkipBare      = "裸 ~~~ 栅栏"
	shapeSkipUnnamed   = "闭合写法无法点名"
	shapeSkipRounds    = "达到最多轮数"
)

// seamRulePreamble 为收口检查去掉第一行前言时写进接缝日志的规则名（只用于结尾核对轮）
const seamRulePreamble = "去掉前言"

// shapeTagName 为能写进提示的标签名（标签正则本身只认 ASCII 名字，这里另限长度）
var shapeTagName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_:.-]{0,31}$`)

// closingTagPattern 匹配成对证据里的结束标签 </name>
var closingTagPattern = regexp.MustCompile(`</([A-Za-z][A-Za-z0-9_:.-]*)\s*>`)

// shapeCheck 为一次结尾核对要点名的结构：class 为类别（代码块或自定义标签）；closer 为闭合栅栏那一行（代码块）；tags 为要闭合的标签名（按打开
// 顺序，外层在前，原样大小写，最多 3 个）；head 为停在写到一半的标签头里；merged 为这一轮代替了标记核对或包裹 W7 核对（P1）
type shapeCheck struct {
	class  replytail.Classes
	closer string
	tags   []string
	head   bool
	merged bool
}

// trigger 返回账本 recovery 的触发码
func (check shapeCheck) trigger() string {
	if check.class == replytail.ClassFence {
		return shapeTriggerFence
	}
	return shapeTriggerTag
}

// label 返回写进日志的中文原因
func (check shapeCheck) label() string {
	switch {
	case check.class == replytail.ClassFence:
		return shapeLabelFence
	case check.head:
		return shapeLabelHead
	}
	return shapeLabelTag
}

// shapeCandidate 按触发口径（docs/anti-truncation.md 3.5.5）返回结尾要核对的结构；没有时为 nil，skip 为结构没闭合、却被附加规则拦下的原因（写 LT2；
// 类别没开着时为空，不写日志）。evidence 判断小写的标签名在系统指令或对话正文里出现过闭合写法（只在需要时调用）
func shapeCandidate(result replytail.Result, classes replytail.Classes, evidence func(string) bool) (*shapeCheck, string) {
	switch result.Kind {
	case "fence":
		switch {
		case classes&replytail.ClassFence == 0:
			return nil, ""
		case result.Bare:
			return nil, shapeSkipBare
		case result.Fence.Run > shapeFenceRunLimit:
			return nil, shapeSkipUnnamed
		}
		return &shapeCheck{class: replytail.ClassFence, closer: result.Fence.Closer()}, ""
	case "tag":
		if classes&replytail.ClassTag == 0 {
			return nil, ""
		}
		if result.Head {
			// 停在写到一半的标签头里：不要求成对证据（写完标签头本身不需要知道闭合写法）
			return &shapeCheck{class: replytail.ClassTag, head: true}, ""
		}
		// 从最内层往外取，遇到第一个没有成对证据（或名字写不进提示）的就停
		var names []string
		unnamed := false
		for index := len(result.Tags) - 1; index >= 0 && len(names) < shapeTagLimit; index-- {
			name := result.Tags[index]
			if !shapeTagName.MatchString(name) {
				unnamed = len(names) == 0
				break
			}
			lower := strings.ToLower(name)
			if !slices.Contains(result.Closed, lower) && (evidence == nil || !evidence(lower)) {
				break
			}
			names = append(names, name)
		}
		switch {
		case unnamed:
			return nil, shapeSkipUnnamed
		case len(names) == 0:
			return nil, shapeSkipNoPair
		}
		slices.Reverse(names)
		return &shapeCheck{class: replytail.ClassTag, tags: names}, ""
	}
	return nil, ""
}

// tagEvidence 返回成对证据的判断（小写的标签名在系统指令或对话里任何一条消息的正文中出现过 </name>，不分大小写；客户端预填充是对话的最后一条，
// 一并算进去）：第一次调用时扫一遍，结果按请求缓存在 rescueRun 上。本条回复里的闭合写法由 replytail.Result.Closed 另算（见 shapeCandidate）
func (run *rescueRun) tagEvidence(request GenerateRequest) func(string) bool {
	return func(lower string) bool {
		if !run.tagScanned {
			run.tagScanned = true
			run.tagNames = map[string]bool{}
			scan := func(text string) {
				if !strings.Contains(text, "</") {
					return
				}
				for _, match := range closingTagPattern.FindAllStringSubmatch(text, -1) {
					run.tagNames[strings.ToLower(match[1])] = true
				}
			}
			scan(request.System)
			for _, content := range request.Contents {
				for _, part := range content.Parts {
					if !part.Thought {
						scan(part.Text)
					}
				}
			}
		}
		return run.tagNames[lower]
	}
}

// mergeShape 把要发的标记核对或包裹 W7 核对换成结尾核对（P1 合并，docs/anti-truncation.md 3.5.5）：check 为这一轮结尾没闭合的结构（没有时为 nil，
// 照原判定），本请求还没发过结尾核对、结尾核对开着时换成 rescueShape（触发码、原因按结构，标志 tail_merged）
func (run *rescueRun) mergeShape(verdict roundVerdict, check *shapeCheck) roundVerdict {
	if check == nil || run.shapeClasses == 0 || run.same.usedClass(sameCauseShape) {
		return verdict
	}
	merged := *check
	merged.merged = true
	verdict.kind, verdict.trigger, verdict.label, verdict.shape = rescueShape, merged.trigger(), merged.label(), &merged
	verdict.flags = append(slices.Clone(verdict.flags), "tail_merged")
	return verdict
}

// shapeTagState 返回标签状态的写法（按打开顺序，外层在前）：1 个为 the <a> tag <one>，2 个为 the <a> and <b> tags <many>，3 个为
// the <a>, <b> and <c> tags <many>
func shapeTagState(tags []string, one, many string) string {
	quoted := make([]string, len(tags))
	for index, name := range tags {
		quoted[index] = "<" + name + ">"
	}
	switch len(quoted) {
	case 0:
		return ""
	case 1:
		return "the " + quoted[0] + " tag " + one
	}
	return "the " + strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1] + " tags " + many
}

// shapeClosers 返回闭合这些标签的写法（按闭合顺序，内层在前），如 </b></a>
func shapeClosers(tags []string) string {
	var closers strings.Builder
	for index := len(tags) - 1; index >= 0; index-- {
		closers.WriteString("</" + tags[index] + ">")
	}
	return closers.String()
}

// shapeCheckPrompt 返回结尾核对轮补在最后的用户消息（docs/anti-truncation.md 3.8.7）：按结构填 TailCheck*Prompt 的槽位，加了结束标记时后面接
// endMarkerContinuationSentence（写法同 continuationPrompt）
func shapeCheckPrompt(request GenerateRequest, check shapeCheck) string {
	var prompt string
	switch {
	case check.head:
		prompt = TailCheckHeadPrompt
	case check.class == replytail.ClassFence:
		prompt = fmt.Sprintf(TailCheckFencePrompt, check.closer)
	default:
		closing := "the closing tag "
		if len(check.tags) > 1 {
			closing = "the closing tags "
		}
		prompt = fmt.Sprintf(TailCheckTagPrompt, shapeTagState(check.tags, "was", "were"), closing+shapeClosers(check.tags))
	}
	if request.endMarker {
		prompt += " " + endMarkerContinuationSentence
	}
	return prompt
}

// wrapShapeInstruction 返回结尾核对轮最新一批最后一条回执带的指令（docs/anti-truncation.md 3.8.7）：P2 以 wrapTailLeadDelivered 开头，与 W7 合并的
// P1 以 wrapTailLeadUndecided 开头
func wrapShapeInstruction(check shapeCheck) string {
	lead := wrapTailLeadDelivered
	if check.merged {
		lead = wrapTailLeadUndecided
	}
	switch {
	case check.head:
		return fmt.Sprintf(wrapInstructionTailHead, lead)
	case check.class == replytail.ClassFence:
		return fmt.Sprintf(wrapInstructionTailFence, lead, check.closer)
	}
	return fmt.Sprintf(wrapInstructionTailTag, lead, shapeTagState(check.tags, "is", "are"), shapeClosers(check.tags))
}

// shapeVerdict 判断照上游结束的这一轮要不要另发结尾核对（P2，判定表第 1a 行，docs/anti-truncation.md 3.5.5）：调用方已判定为 actionEnd 且模型表示写完
// （标记在结尾，或包裹 W2）、结尾核对开着、救援轮数不为 0。返回要点名的结构；不发时为 nil，skip 为要写 LT2 的原因（空为不写）。先判这一轮的内容
// 与请求形态（本轮有调用或媒体、策略提示帧嫌疑、读不出的结束原因、没有可见正文、还可能被重新生成、官网续写的前几段交出过调用或媒体、结构化输出、
// 必须调用）与结构是否没闭合，不满足时不写日志；被触发口径的附加规则拦下的写那条原因；然后依次判本请求已核对过结尾（不写日志：请求结束时一定记
// tail_unclosed）、完成帧 stop（之后流尾报不可续写的错误时写 LT2）、出现过 MALFORMED_RESPONSE 与三条小护栏（救援轮数、剩余输出额度、64 轮）。
// 不经 guard：guard 会把写完了的回复改成 partial
func (run *rescueRun) shapeVerdict(
	plan *longOutputPlan, request GenerateRequest, outcome roundOutcome, remaining int64, round int, autoPending bool,
) (*shapeCheck, string) {
	finish := outcome.finish
	switch {
	case outcome.tools, outcome.policy, outcome.unreadable, outcome.visible == 0, !outcome.delivered && outcome.round == 0, autoPending:
		return nil, ""
	case outcome.called, plan.structured, request.Tools.ToolConfig.Mode == "required":
		return nil, ""
	case outcome.shapeCand == nil && outcome.shapeSkip == "":
		return nil, ""
	case run.same.usedClass(sameCauseShape):
		return nil, ""
	case outcome.shapeCand == nil:
		return nil, outcome.shapeSkip
	case finish == nil || finish.FinishReason != "stop" || finish.FinishUnreadable || outcome.err != nil:
		// 包裹 W2 而本轮完成帧不是 stop（被拦截、other 等）：模型已用 more=false 表态，不在刚出过问题的这一轮之后再追问
		return nil, ""
	case finish.CompletedTrailer != nil && !continuableRoundError(finish.CompletedTrailer):
		return nil, shapeSkipTrailer
	case run.same.usedClass(sameCauseMalformed) || run.malformedRegenerated:
		return nil, shapeSkipMalformed
	}
	if stop := run.budgetStop(); stop != "" {
		return nil, stop
	}
	if remaining < rescueMinBudget {
		return nil, fmt.Sprintf("剩余输出额度不足 %d", rescueMinBudget)
	}
	if round+1 >= longOutputMaxRounds {
		return nil, shapeSkipRounds
	}
	return outcome.shapeCand, ""
}

// noteShapeSkip 写一行“结尾未闭合，不核对：<原因>”（LT2，每请求最多一行，按固定的键去重）
func noteShapeSkip(ctx context.Context, same *SameCauseGuard, skip string) {
	if skip != "" && same.noteOnce(shapeSkipInfo) {
		ReportRequestInfo(ctx, shapeSkipInfo+skip)
	}
}

// shapeRoundState 为一轮结尾核对的结局：dropped 为收口检查丢掉了回复或接缝判为从头重写，failed 为 P2 轮的失败退回（按核对前的 stop 结束）
type shapeRoundState struct {
	dropped, failed bool
}

// shapeAfter 为结尾核对轮（P2）的失败退回（docs/anti-truncation.md 3.5.5），在判定之后、换号与护栏之前，按顺序取第一条命中的：
//   - 收口检查丢掉了回复（gateDropped）或接缝判为从头重写（rewrite）：按核对前的 stop 结束（checkPassed），记 tail_dropped；本轮不是以完成帧 stop
//     干净结束（clean）时另记 tail_failed；
//   - 交回错误（客户端断开、本服务自己的结束原因）、延长轮（写到单轮上限、还要延长）、以完成帧 stop 结束或包裹表示写完（W2）、核对通过的照上游结束：
//     不改。写到单轮上限而不再延长的（outcome.extendStop，如只有思考就写满一轮）先照 extendStopVerdict 改成照上游结束或体面结束，再按下面判断；
//   - 包裹 W5（模型说 more=true）而本轮有可见进展、本轮新可见正文 ≥1KB（fresh，真续写）、或有正文没经收口检查就放行了（ungated：接缝窗口凑满，
//     去掉重叠之后仍有 1KB 以上，按真续写放行；已经交出的不只是闭合写法，不能再说“按核对前的 stop”）：不改，照判定表；
//   - 其余（断流、出错、拦截、只有思考、没有回复、读不出的结束原因、策略提示帧嫌疑等，新正文不到 1KB）：按核对前的 stop 结束，记 tail_failed。
//
// 改写成的照上游结束带 checkPassed：结束原因改写为 stop，这一轮的错误挂在结束事件上交给生成服务（429 冷却、401 复核照常）；不走 finishGraceful，
// 失败方式 error 时也不会因为多问一句变成错误。走到这一步时已经放行的只可能是闭合符号（收口检查；接缝扣着开头时到达的非正文事件只跟着收口检查真放行、
// 以完成帧 stop 结束的回复交出，见 decodeRounds 的 deferred），结果要么与核对前相同，要么只多了闭合
func shapeAfter(verdict roundVerdict, outcome roundOutcome, fresh int, ungated, gateDropped, rewrite, clean bool) (roundVerdict, shapeRoundState) {
	ended := func(stop string) roundVerdict {
		return roundVerdict{action: actionEnd, checkPassed: true, stop: stop, noteStop: true, recordCause: verdict.recordCause}
	}
	if verdict.action == actionExtend && outcome.extendStop != "" {
		// 与 decodeRounds 随后的改写相同（照上游 max_tokens 结束等）：这里先改，免得“只有思考就写满一轮”被当成真续写放过去
		verdict = extendStopVerdict(outcome.extendStop)
	}
	finishStop := outcome.finish != nil && outcome.finish.FinishReason == "stop"
	switch {
	case gateDropped || rewrite:
		stop := shapeDroppedStop
		if rewrite {
			stop = shapeRewriteStop
		}
		return ended(stop), shapeRoundState{dropped: true, failed: !clean}
	case verdict.action == actionReturn, verdict.action == actionExtend:
		return verdict, shapeRoundState{}
	case verdict.action == actionEnd && (finishStop || verdict.complete || verdict.checkPassed):
		return verdict, shapeRoundState{}
	case verdict.action == actionRescue && verdict.kind == rescueWrapMore && outcome.progress:
		return verdict, shapeRoundState{}
	case fresh >= rescueProgressBytes, ungated:
		return verdict, shapeRoundState{}
	}
	return ended(fmt.Sprintf(shapeFailedStop, shapeFailReason(outcome, fresh))), shapeRoundState{failed: true}
}

// shapeFailReason 返回结尾核对轮失败的原因（写进“结尾核对轮<原因>，按核对前的 stop 结束”）：中途断开（<分类>）、出错（<分类>）、被上游拦截（<原因>）、
// 只有思考、没有回复、结束原因读不出、策略提示帧嫌疑；其他结束原因写“异常结束（<原因>）”
func shapeFailReason(outcome roundOutcome, fresh int) string {
	finish := outcome.finish
	switch {
	case outcome.policy:
		return "策略提示帧嫌疑"
	case outcome.unreadable || finish != nil && finish.FinishUnreadable:
		return "结束原因读不出"
	case outcome.err != nil:
		class := classifyRound(outcome)
		label := class.label
		if name, ok := breakCauses[class.cause]; ok {
			label = name
		}
		switch {
		case class.blocked:
			return "被上游拦截（" + class.cause + "）"
		case class.continuable:
			return "中途断开（" + label + "）"
		}
		return "出错（" + label + "）"
	case finish != nil && finish.FinishReason != "stop" && blockedFinish(finish.FinishReason):
		return "被上游拦截（" + recordName(finish.FinishReason) + "）"
	case fresh == 0 && outcome.reasoning:
		return "只有思考"
	case fresh == 0:
		return "没有回复"
	case finish != nil:
		return "异常结束（" + recordName(finish.FinishReason) + "）"
	}
	return "没有回复"
}

// noteShapeOutcome 在结尾核对轮结束时记下内容标志（docs/anti-truncation.md 3.17，四选一）：回复被丢掉为 tail_dropped，没有新的可见正文为 tail_kept，
// 新正文只有闭合符号与空白为 tail_closed，其余为 tail_more（闭合以外的内容不到 64 字节时另记 tail_short）；P2 的失败退回另记 tail_failed。added 为这一轮
// 放行的正文，before 为发核对时的结尾形态
func (run *rescueRun) noteShapeOutcome(added string, state shapeRoundState) {
	switch {
	case state.dropped:
		run.addFlag("tail_dropped")
	case !visibleProgress(added):
		run.addFlag("tail_kept")
	case replytail.ClosersOnly(added, run.shapeBefore):
		run.addFlag("tail_closed")
	default:
		run.addFlag("tail_more")
		if len(replytail.StripClosers(added, run.shapeBefore)) < rescueSamePlaceBytes {
			run.addFlag("tail_short")
		}
	}
	if state.failed {
		run.addFlag("tail_failed")
	}
}

// shapeUnclosed 在请求结束时判断：本请求发过结尾核对，而本条回复（接上客户端预填充）结尾仍有代码块或自定义标签没闭合（新口径的 fence、tag），
// 这时记标志 tail_unclosed。在请求结束时才判断：核对轮之后还可能有 W5 或断点续写把结构补上
func (run *rescueRun) shapeUnclosed(prefill, text string) bool {
	if !run.shapeSent {
		return false
	}
	if kind := replytail.Classify(prefill, text).Kind; kind != "fence" && kind != "tag" {
		return false
	}
	run.addFlag("tail_unclosed")
	return true
}

// shapeStopRewritable 判断请求结束时照上游结束的停止原因可以改写为“结尾核对后仍没闭合”：没有特别的原因，或只是核对通过、写完了一类的说明
// （包裹核对的 stop 文字、标记核对通过）；“核对后仍缺标记”、失败退回等其他原因照原样保留
func shapeStopRewritable(stop string) bool {
	switch stop {
	case "", wrapUndecidedStop, wrapCheckPassedStop, wrapCompleteStop, markerCheckPassedStop:
		return true
	}
	return false
}

// shapeGate 为结尾核对轮（P2）的收口检查（docs/anti-truncation.md 3.5.5）：这一轮的回复整轮落在接缝窗口里时，在接缝处理之后、结束标记过滤之前看一遍。
// prefill、base 为客户端预填充与核对前已写的正文，before 为核对前的结尾形态，marker 为这一轮加了结束标记；dropped 为丢掉的字节数，trimmed 为去掉的
// 前言字节数；passed 为真放行了回复（第 2 条的包裹 more=true，或第 4 条收住了结构）：接缝扣着的非正文事件只跟着这样的回复交出（见 decodeRounds
// 的 deferred），空白、只回标记或被丢掉的回复不带它们。keep 为这一轮没有以完成帧 stop 结束时，本来要丢掉的回复照样放行：有官网续写能力的模型、本请求
// 之前被内容拦截过时，这样的回复不按核对前的 stop 结束，已写的字不能丢
type shapeGate struct {
	prefill, base string
	before        replytail.Result
	marker        bool
	dropped       int
	trimmed       int
	passed        bool
	keep          bool
}

// apply 处理接缝放行的这一轮正文，返回要放行的部分：
//  1. 加了标记时先分出结尾独占一行的标记（splitEndMarker），之后只看前面的 body；
//  2. body 去掉空白后为空（只回了标记，或空回复）、包裹轮最后一个有效 final 为 more=true（模型明说没写完，交给 W5）：原样放行；
//  3. body 第一行像前言（preambleLike）、其余只有闭合写法时去掉第一行（保留它后面的换行；核对前的正文以换行结尾时连换行一起去掉）；
//  4. 本轮以完成帧 stop 结束（complete）时至少收住一个核对前没闭合的结构就放行（之后另开的新结构不影响，请求结束时记 tail_unclosed）；没有以 stop
//     结束时只有闭合写法、并且真收住了至少一个结构才放行（补上的闭合是安全的，写到一半的正文不是；粘在上一行末尾、实际没闭合的栅栏也不是）；
//  5. 其余只放行结尾的标记（过滤器照样删掉、记“标记在结尾”），body 丢掉；keep 而本轮没有以 stop 结束时原样放行（含前言）
func (gate *shapeGate) apply(text string, complete, moreTrue bool) string {
	body, trailer := text, ""
	if gate.marker {
		body, trailer = splitEndMarker(text)
	}
	if strings.TrimSpace(body) == "" {
		return text
	}
	if moreTrue {
		gate.passed = true
		return text
	}
	if _, rest, found := strings.Cut(body, "\n"); found && preambleLike(body) {
		rest = "\n" + rest
		if strings.HasSuffix(gate.base, "\n") {
			rest = rest[1:]
		}
		if strings.TrimSpace(rest) != "" && replytail.ClosersOnly(rest, gate.before) {
			gate.trimmed = len(body) - len(rest)
			body = rest
		}
	}
	if (complete || replytail.ClosersOnly(body, gate.before)) && replytail.ClosedAfter(gate.prefill, gate.base, body) >= 1 {
		gate.passed = true
		return body + trailer
	}
	gate.trimmed = 0
	if gate.keep && !complete {
		return text
	}
	gate.dropped = len(body)
	return trailer
}

// changed 判断收口检查改动了这一轮的开头（去掉了前言或丢掉了回复）：接缝的前言观测（“疑似前言（未删除）”、标志 preamble）不再成立
func (gate *shapeGate) changed() bool {
	return gate != nil && (gate.dropped > 0 || gate.trimmed > 0)
}

// note 写收口检查的请求日志：去掉前言（LT6，沿用接缝日志的写法）与丢掉回复（LT3），只记字节数。nil 安全
func (gate *shapeGate) note(ctx context.Context, round int) {
	if gate == nil {
		return
	}
	if gate.trimmed > 0 {
		ReportRequestInfo(ctx, fmt.Sprintf(shapePreambleInfo, round, seamRulePreamble, gate.trimmed))
	}
	if gate.dropped > 0 {
		ReportRequestInfo(ctx, fmt.Sprintf(shapeDroppedInfo, gate.dropped))
	}
}

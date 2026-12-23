package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// full- 的工具包裹（docs/anti-truncation.md 3.6）：full- 请求在 Playground 与 Build 上额外声明一个内部函数 final(content, more)，并在系统指令末尾
// 写明整篇回复在这一轮里按顺序拆成多次 final 调用连续发出（通常每次一个自然段，只在自然段之间分段），只有完成整篇的那一次 more=false。网关在每一轮的
// 解码回调里把 final 还原成正文，客户端只看到普通文字；more=true 而上游已正常结束就是“看似写完、其实没写完”，直接续写，不用核对（本轮只交出一段
// 就停的“发一段就停”例外，见 judgeWrap）。包裹时不加结束标记 [[END]]，more 就是结束记号。
//
// 适用条件（wrapEligible，3.6.2 的 12 条）：带 full-、包裹开着（FULL_OUTPUT_WRAP，默认开，经 AntiTruncationOptions.WrapDisabled 传入）、本次经
// Playground 或 Build 发送（第 4 步 at4b 起 Build 也包裹，3.6.9；模型经 Interaction 通道生成时不包裹）、模型目录有 function_declarations 能力且建得起
// 续写计划、客户端没有函数声明且 tool_choice 不是 none、没有 Google 内置工具（Build 上同样不包裹，不会写出 ANY + googleSearch）、不是结构化输出、
// 纯文本、历史里没有函数调用或函数结果、历史不以模型轮结尾、模型在 Playground 上没有官网续写能力（能力码 91：一次 final 调用整段到达，被拦截切断时
// 整段都没了，普通正文能留到断处；经 Build 发送时照样包裹）、本请求还没有降级、本模型（按通道）没有因连续 3 次“发一段就停”暂停包裹（进程内记忆，
// 见 wrap_pause.go）。
// 不满足时照常加结束标记（第一层）并写一次 `工具包裹 | 不包裹：<原因>`，满足时写 `工具包裹 | 已启用 | 声明=final`。
//
// Build 上的包裹（3.6.9）：注入、拆包、判定、回执续接、拼接去重与降级都与 Playground 相同（续写循环两个通道共用，见 continuation.go 的 roundWire）；
// 不同的只有编码：Build 能真正强制，EncodeBuildGenerateRequest 见到 GenerateRequest.wrap 时写 toolConfig.functionCallingConfig =
// {mode: ANY, allowedFunctionNames: ["final"]}（见 build.go 的 buildFunctionCallingConfig；不借 ToolConfig.Mode = "required"，那个字段工具约束的核对也读），
// final 声明照 Build 现有规则写进 functionDeclarations（parametersJsonSchema），回执续接的批次按 Gemini API 的 functionCall 与 functionResponse 写出
// （工具结果轮为 role=user，没有签名的调用照 Build 现有规则补跳过值）；降级之后 GenerateRequest.wrap 为空，ANY + ["final"] 随 final 声明一起去掉，
// tools 与 toolConfig 回到客户端原始请求的写法。函数参数在 Build 的流式与单次调用里同样整段到达，拆包不变。
//
// 注入（applyWrap）：在通过适用条件后、本次 Generate 发送之前加在 source 上（重新生成与改回补用户消息经 rebuild 照原样重建，不重复叠加）：
// final 声明追加到 Tools.Functions（ToolConfig.Mode 留空，即自动），交付规则接在客户端系统提示之后（换行连接，与 joinToolHints 的写法相同，
// 不改客户端系统提示本身的任何字节），记下客户端原系统提示、追加部分与原工具（降级时据此恢复）。final 不进客户端工具契约、不经过 toolGuard。
//
// 拆包（wrapRound.unpack，位置是硬要求）：在续写循环每一轮的解码回调 forward 里、pass 设置 state.tools 之前拆，final 绝不以函数调用事件到达
// Generate（否则“已交出函数调用”的处理会把之后的拦截改成 stop，越过安全边界）。有效的 final（content 为字符串）转成正文事件（分隔 + content，
// 清掉签名，原调用连同签名记进本轮状态供回执续接）；content 缺失或不是字符串记“参数不符”不交出；名字不是 final 的调用是幽灵调用，不交出、
// 只记名字；普通正文先放进本轮缓冲，轮末先去掉策略提示帧嫌疑那一帧的正文（不算正文、不交出），有有效 final 就丢掉（通道冲突），没有就是本轮
// 输出（绕过）；
// 独立签名不交给客户端；结束事件里含函数调用的结束说明一律改写成只含函数名与长度的英文（见 wrapFinishMessage），在结束事件到达 Generate 之前。
//
// 判定增量（judgeWrap，3.6.5 的 W1–W11；包裹轮以 stop 结束、本轮恰好 1 个有效 final 且 more=true 的“发一段就停”不按 W5 发回执，本请求立即
// 降级为不包裹）、回执续接（wrapRun.roundRequest，3.6.6）、拼接与去重（3.6.7）、降级（3.6.8）见各函数。
// 第 7 步（429/401 换号）时包裹状态（wrapRun）随续写状态一起交出；第 5 步的上游静默由生成服务计时（按上游网络字节，包裹轮里 final 参数生成期间
// 没有正文事件），这里只判断：包裹轮因静默被判断流连续第 2 次降级为不包裹（wrapDegradeQuiet，见 judgeWrap）

// final 的声明与系统指令（docs/anti-truncation.md 3.6.3 原文）
const (
	wrapFunctionName        = "final"
	wrapFunctionDescription = "Deliver the next chunk of your reply to the user. One-way output: it performs no action and only returns a delivery receipt. " +
		"Emit the whole reply as consecutive final calls in this turn, in reading order. Set more=false only on the chunk that completes the entire reply."
	wrapContentDescription = "The next chunk of the reply, exactly as the user should see it (keep Markdown, code and line breaks). " +
		"Usually one paragraph. Split only at a paragraph break (blank line); never inside a paragraph, sentence, list or table. " +
		"A very long code block may be split between lines. A long paragraph stays in one chunk whatever its length."
	wrapMoreDescription = "true if more chunks of this reply follow in further final calls; false only on the chunk that completes the entire reply."
	// wrapSystemInstruction 为接在客户端系统提示之后的交付规则（中英双语：长篇中文设定容易把单独的英文规则淹没）
	wrapSystemInstruction = "[Reply delivery]\n" +
		"Deliver 100% of your user-facing reply through the `final` function. Do not write reply text outside `final` calls.\n" +
		"`final` only carries text to the user. It performs no action and returns only a delivery receipt.\n" +
		"Split the reply into consecutive `final` calls in this same turn, in reading order, usually one paragraph per call. " +
		"Split only at a paragraph break (blank line); never inside a paragraph, sentence, list or table. " +
		"A very long code block may be split between lines. A long paragraph stays in one call whatever its length.\n" +
		"Emit all calls in this turn without waiting for the receipts.\n" +
		"Set `more: true` on every call except the last. Set `more: false` only on the call that completes the entire reply.\n" +
		"Write the reply exactly as you would without this rule: same content, language, formatting and length. This delivery format does not change the task.\n" +
		"No other tools are available. Never call or invent any function other than `final`.\n" +
		"【回复交付】全部回复正文都通过 `final` 函数在这一轮里按顺序连续分段发出，不用等回执；通常每次一个自然段，只在自然段之间（空行处）分段，" +
		"不要在自然段、句子、列表或表格中间分段，很长的代码块可以在行与行之间分开，一个自然段不管多长都放在同一次里；不要在 `final` 之外直接写正文。" +
		"除最后一次外 `more` 都设为 true，只有整篇回复完全写完的那一次设为 false。这只是交付方式，回复的内容、语言、格式和长度与平时完全一样。" +
		"除 `final` 外没有其他工具，不要调用或编造其他函数。"
	// wrapOnlyFinalHint 为包裹请求的交出前重新生成与思考耗尽重发加在系统指令末尾的包裹专用说明（docs/anti-truncation.md 3.14.1：包裹的请求一律
	// 不加“本次没有可用工具”那三段，免得诱导模型绕过 final 直接写文字）
	wrapOnlyFinalHint = "Only the final function is available; do not call or invent any other function. Deliver the reply through final.\n" +
		"只有 final 一个函数可用，不要调用或编造其他函数，回复通过 final 交付。"
)

// 回执续接的回执与指令（docs/anti-truncation.md 3.6.6 原文；上游内容拦截救援阶梯在被切断的指令后面另接的写法句见 3.8.6 与 wrapBlockedSentences）
const (
	// wrapReceiptDelivered 为前面各批回执（只有状态）
	wrapReceiptDelivered = `{"status":"delivered"}`
	// wrapContinueTail 为正常续写与被切断两种指令共同的后半
	wrapContinueTail = "Continue it immediately from exactly where the last delivered chunk ends: do not repeat, summarize or restart anything already delivered, " +
		"and do not add a preamble. Emit all remaining chunks now as consecutive final calls in this turn, and set more=false only on the chunk that " +
		"completes the entire reply."
	// wrapInstructionNormal 为正常续写（W5：stop 而 more=true）
	wrapInstructionNormal = "The chunks above were delivered. The reply is not finished yet. " + wrapContinueTail
	// wrapInstructionCut 为被切断（W3、W4、W8、W9、W10：上一段之后的内容丢了）
	wrapInstructionCut = "The reply was cut off after the chunks above; anything after them was not delivered. " + wrapContinueTail
	// wrapInstructionTool 为工具类原因（W8）在指令末尾再加的一句
	wrapInstructionTool = "No other tools exist; deliver the rest of the reply only through final."
	// wrapInstructionCheck 为核对（W7：最后一段没有表态是否写完）
	wrapInstructionCheck = "The last chunk did not state whether the reply is finished. If the entire reply is already complete, call final once with " +
		"content \"\" and more=false. Otherwise continue from exactly where the last delivered chunk ends, without repeating anything, and set " +
		"more=false only on the chunk that completes the entire reply."
	// wrapBypassPrompt 为绕过的那一轮（W6：模型直接写了文字）之后补的用户轮
	wrapBypassPrompt = "Your previous message was delivered as plain text. If it is already complete, call final once with content \"\" and more=false. " +
		"Otherwise continue it from exactly where it stops through final calls, without repeating anything, and set more=false only on the chunk that " +
		"completes the entire reply."
	// wrapTailLead*、wrapInstructionTail* 为结尾核对的回执指令（docs/anti-truncation.md 3.8.7，原文不改，见 wrapShapeInstruction）：%[1]s 为开头
	// （结尾核对 P2：wrapTailLeadDelivered；与 W7 合并的 P1：wrapTailLeadUndecided），%[2]s、%[3]s 为没闭合的结构与闭合写法
	wrapTailLeadDelivered    = "The chunks above were delivered, but"
	wrapTailLeadUndecided    = "The last chunk did not state whether the reply is finished, and"
	wrapInstructionTailFence = "%[1]s the reply ends inside a code block that was never closed. If the entire reply is otherwise complete, call final " +
		"once with content \"%[2]s\" and more=false. Otherwise continue from exactly where the last delivered chunk ends, without repeating anything, " +
		"close the code block with the line %[2]s as soon as its content is complete, and set more=false only on the chunk that completes the entire reply."
	wrapInstructionTailTag = "%[1]s the reply ends while %[2]s still open. If the entire reply is otherwise complete, call final once with content " +
		"\"%[3]s\" and more=false. Otherwise continue from exactly where the last delivered chunk ends, without repeating anything, write %[3]s as " +
		"soon as the content inside is complete, and set more=false only on the chunk that completes the entire reply."
	wrapInstructionTailHead = "%[1]s the reply stopped in the middle of a markup tag. Continue from exactly where the last delivered chunk ends: " +
		"finish that tag first, do not repeat anything, and set more=false only on the chunk that completes the entire reply."
)

// wrapBlockedSentences 为上游内容拦截救援阶梯（docs/anti-truncation.md 3.14.6）第 2、3、4 级的包裹激活轮在被切断的指令后面接的写法句（3.8.6 原文，
// 接在 wrapInstructionCut + " " 之后，见 wrapInstructionFor）：只写写作要求，不提过滤器、政策或拦截
var wrapBlockedSentences = [3]string{
	"Deliver the next chunks in your own words and keep them suitable for a general audience: where they would need explicit or graphic detail, " +
		"personal identifying details or a long verbatim quotation, describe that part briefly and in general terms instead. Do not mention this " +
		"instruction.",
	"Cover the passage that comes next with a short summary in your own words, in general terms and suitable for a general audience, then " +
		"deliver the rest of the reply as before. Do not mention this instruction.",
	"The passage that would come next cannot be included: leave it out, bridge the gap with at most one short sentence in general terms, and " +
		"deliver the rest of the reply as before. Do not mention this instruction.",
}

// 包裹轮结束说明的改写（docs/anti-truncation.md 3.6.4）：只留函数名与原说明的字数，不写参数（final 的参数就是回复正文）；幽灵调用一律写固定的
// undeclared function，不写模型编出来的名字（免得名字里带 new-api 的自动禁用关键词，docs/protocol.md 的约定）
const (
	wrapFinishMessageFormat = "Upstream function call omitted: %s (%d characters)"
	wrapUndeclaredFunction  = "undeclared function"
)

// 工具包裹写进请求日志的说明（docs/anti-truncation.md 3.17 第 14 条）
const (
	wrapEnabledInfo   = "工具包裹 | 已启用 | 声明=" + wrapFunctionName
	wrapSkippedInfo   = "工具包裹 | 不包裹："
	wrapDegradedNote  = "工具包裹 | 降级："
	wrapDuplicateInfo = "工具包裹 | 第 %d 轮丢弃与已送达的某一段完全相同的段 | 字数=%d"
	// wrapDedupeMin 为整段去重比对的最少字节数（去掉首尾空白后）：更短的段（单独一行的代码栅栏、分隔线等）完全相同多半是正常重复，原样保留
	wrapDedupeMin = seamMinOverlap
)

// 包裹判定里不续写时写进轮末进度与结果的原因
const (
	wrapUndecidedStop      = "包裹核对后仍未表态"
	wrapBypassStop         = "包裹核对后仍是绕过"
	wrapAfterMalformedStop = "包裹核对：malformed_response 之后不核对"
	wrapCompleteStop       = "more=false（写完了）"
	wrapCheckPassedStop    = "包裹核对通过"
	// wrapTrailerStop 为完成帧 stop 之后流尾报错（判定表第 15 行）时不在刚报错的账号上续写（按 3.16 体面结束），wrapTrailerCheckStop 为这时不核对
	// （按 stop 结束）
	wrapTrailerStop      = "完成帧 stop 之后流尾报错，不在同一账号上续写"
	wrapTrailerCheckStop = "完成帧 stop 之后流尾报错，不核对"
	// wrapNoRoundsCheckStop 为救援轮数配成 0（ANTI_TRUNCATION_MAX_ROUNDS=0）时 W6、W7 不核对（核对轮占救援轮数，发不出），按 stop 结束
	wrapNoRoundsCheckStop = "ANTI_TRUNCATION_MAX_ROUNDS=0，不核对"
	// wrapLostAgainStop 为包裹轮写到单轮上限、被切断的那段整段丢失（有正文 token 却没有还原出正文）连续第 2 次：不再延长，按 3.16 体面结束（见 decodeRounds）
	wrapLostAgainStop = "包裹轮写到单轮上限、被切断的那段连续整段丢失，不再延长"
)

// 降级原因（写进 `工具包裹 | 降级：<原因>`）
const (
	// wrapDegradeOneChunk 为“发一段就停”：包裹轮以 stop 结束、本轮恰好 1 个有效 final 且 more=true（疑似在等回执，见 judgeWrap）
	wrapDegradeOneChunk = "发一段就停（疑似在等回执）"
	// wrapDegradeQuiet 为包裹轮因上游静默被判断流连续第 2 次（第 5 步，见 judgeWrap）
	wrapDegradeQuiet = "包裹轮因上游静默被判断流连续第 2 次"
)

// ContinuationPrefillReceipt 为包裹的 full- 下一轮按回执续接（docs/anti-truncation.md 3.6.6）
const ContinuationPrefillReceipt = "回执续接"

// 包裹的 full- 续写轮的方式（写进请求日志，docs/anti-truncation.md 3.17 第 3 条）
const (
	ContinuationWrapContinue = "包裹续写"
	ContinuationWrapCheck    = "包裹核对"
)

// wrapParameters 为 final 的参数 Schema（docs/anti-truncation.md 3.6.3 原文）
var wrapParameters = json.RawMessage(`{"type":"object","properties":{` +
	`"content":{"type":"string","description":"` + wrapContentDescription + `"},` +
	`"more":{"type":"boolean","description":"` + wrapMoreDescription + `"}},` +
	`"required":["content","more"]}`)

// wrapDeclaration 返回 final 的函数声明
func wrapDeclaration() FunctionDeclaration {
	return FunctionDeclaration{Name: wrapFunctionName, Description: wrapFunctionDescription, Parameters: slices.Clone(wrapParameters)}
}

// wrapInjection 为包裹之前客户端的系统提示与工具（降级时据此恢复，见 unwrapRequest）
type wrapInjection struct {
	system, clientSystem, toolHints string
	tools                           Tools
}

// wrapJoin 在客户端系统提示之后换行追加交付规则（与 joinToolHints 的写法相同，但不去掉客户端系统提示首尾的空白：客户端系统提示逐字节不变）
func wrapJoin(system, addition string) string {
	if system == "" {
		return addition
	}
	return system + "\n" + addition
}

// applyWrap 给请求加上包裹：final 声明追加到函数列表（ToolConfig.Mode 留空），交付规则接在系统提示之后，记下原来的系统提示与工具。
// 不改传入请求的函数切片
func applyWrap(request GenerateRequest) GenerateRequest {
	if request.wrap != nil {
		return request
	}
	request.wrap = &wrapInjection{system: request.System, clientSystem: request.clientSystem, toolHints: request.toolHints, tools: request.Tools}
	functions := make([]FunctionDeclaration, 0, len(request.Tools.Functions)+1)
	functions = append(functions, request.Tools.Functions...)
	request.Tools.Functions = append(functions, wrapDeclaration())
	// 记下客户端原系统提示与追加部分（同 prepareToolRequest 的做法）
	if request.toolHints == "" {
		request.clientSystem, request.toolHints = request.System, wrapSystemInstruction
	} else {
		request.toolHints += "\n" + wrapSystemInstruction
	}
	request.System = wrapJoin(request.System, wrapSystemInstruction)
	return request
}

// unwrapRequest 去掉包裹：系统提示与工具恢复成包裹之前（客户端原始请求的字节），没有包裹时原样返回
func unwrapRequest(request GenerateRequest) GenerateRequest {
	injection := request.wrap
	if injection == nil {
		return request
	}
	request.System, request.clientSystem, request.toolHints, request.Tools = injection.system, injection.clientSystem, injection.toolHints, injection.tools
	request.wrap = nil
	return request
}

// wrapFinalName 判断函数名是 final（兼容 default_api:final、default_api.final 这种前缀写法）
func wrapFinalName(name string) bool {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(strings.TrimPrefix(name, "default_api:"), "default_api.")
	return name == wrapFunctionName
}

// wrapEligible 判断这次发送能不能包裹（docs/anti-truncation.md 3.6.2 的 12 条）：wanted 为请求带 full-（在包裹的范围内）；reason 为不包裹的原因
// （wanted 为真而 reason 为空即包裹，按下表的先后取第一条不满足的）。plan、planSkip 为续写计划与建不出时的原因；interaction 为模型经 Interaction
// 通道生成（经 Playground 与 Build 发送都能包裹，第 4 步 at4b 起）；degraded 为本请求已经降级为不包裹；paused 为本模型（按通道）因连续 3 次“发一段
// 就停”暂停包裹到的时刻（零值为没有暂停，见 wrap_pause.go；Generate 按这次发送的通道查记忆）
func wrapEligible(
	request GenerateRequest, model Model, defaults GenerationDefaults, plan *longOutputPlan, planSkip string, interaction, degraded bool,
	paused time.Time,
) (reason string, wanted bool) {
	if !request.FullOutput {
		return "", false
	}
	config := request.Config
	nonText := defaults.ImageRoute || config.SpeechConfig != nil || config.TranscriptionConfig != nil || config.ImageConfig != nil
	for _, modality := range config.ResponseModalities {
		nonText = nonText || modality != ResponseModalityText
	}
	tools := request.Tools
	switch {
	case request.AntiTruncation != nil && request.AntiTruncation.WrapDisabled:
		return "FULL_OUTPUT_WRAP 已关闭", true
	case degraded:
		return "本请求已降级为不包裹", true
	case interaction:
		return "模型经 Interaction 通道生成", true
	case nonText:
		return "不是纯文本请求（图片、语音、转写或要求非文本输出）", true
	case !model.Capabilities["function_declarations"]:
		return "模型目录没有 function_declarations 能力", true
	case plan == nil:
		return "建不出续写计划（" + planSkip + "）", true
	case tools.ToolConfig.Mode == "none":
		// 编码器在 tool_choice=none 时一个工具都不发，加进去的 final 会被丢掉（tools.go），改用结束标记
		return "tool_choice=none（客户端明确不要工具）", true
	case len(tools.Functions) > 0:
		return "客户端带了函数声明", true
	case len(tools.Google) > 0 || tools.GoogleSearch != nil:
		// Build 上同样不包裹：ANY + googleSearch 这种组合没有证据（docs/anti-truncation.md 3.6.9）
		return "带 Google 内置工具", true
	case plan.structured:
		return "结构化输出", true
	case toolHistory(request.Contents):
		return "历史里有函数调用或函数结果", true
	case prefillMessageIndex(request.Contents) >= 0:
		return "历史以模型轮结尾（客户端预填充或“继续”）", true
	case plan.continued:
		return "有官网续写能力的模型", true
	case !paused.IsZero():
		return wrapPausedReason(paused), true
	}
	return "", true
}

// applyWrapDecision 按 wrapEligible 决定这次发送包不包裹：包裹时加上 final 声明与交付规则、写“已启用”、请求标志补上 wrap；范围内不包裹时写原因。
// 两种日志每请求各最多一行（记在请求的同因护栏上，换号与改用其他模型的各次尝试共用）。范围外的请求原样返回、不写日志。paused 为本模型（按这次
// 发送的通道）暂停包裹到的时刻（见 wrap_pause.go）
func applyWrapDecision(
	ctx context.Context, request GenerateRequest, entry modelEntry, plan *longOutputPlan, planSkip string, interaction bool, same *SameCauseGuard,
	paused time.Time,
) GenerateRequest {
	reason, wanted := wrapEligible(request, entry.model, entry.defaults, plan, planSkip, interaction, same.wrapDegradedBefore(), paused)
	if !wanted {
		return request
	}
	if reason != "" {
		noteEndMarker(ctx, same, wrapSkippedInfo+reason)
		return request
	}
	noteEndMarker(ctx, same, wrapEnabledInfo)
	interruptRecordFrom(ctx).addFlag("wrap")
	return applyWrap(request)
}

// wrapFinishMessage 改写包裹轮结束事件里含函数调用的结束说明（docs/anti-truncation.md 3.6.4）：换成只含函数名与原说明字数的英文；
// call 为结束说明里被调用的名字（只取标识符，交给中断记录），没有改写时 changed 为假。工具类结束原因的说明即使认不出调用的写法也改写
func wrapFinishMessage(message string, reason string) (rewritten string, call string, length int, changed bool) {
	if strings.TrimSpace(message) == "" {
		return message, "", 0, false
	}
	call = wrapFinishCall(message)
	if call == "" && !toolFinishReason(reason) {
		return message, "", 0, false
	}
	label := wrapUndeclaredFunction
	if call != "" && wrapFinalName(call) {
		label = wrapFunctionName
	}
	length = utf8.RuneCountInString(message)
	return fmt.Sprintf(wrapFinishMessageFormat, label, length), call, length, true
}

// wrapCallPattern 匹配结束说明里的函数调用写法：标识符（可带 default_api. 或 default_api: 这类前缀）后面紧跟左括号
var wrapCallPattern = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*(?:[.:][A-Za-z_][A-Za-z0-9_]*)*)\(`)

// wrapFinishCall 返回结束说明里被调用的名字（跳过外层的 print，只取标识符，最长 64 字符），没有调用写法时为空串
func wrapFinishCall(message string) string {
	for _, match := range wrapCallPattern.FindAllStringSubmatch(message, -1) {
		if match[1] == "print" {
			continue
		}
		return truncateName(match[1])
	}
	return ""
}

// wrapMore 为一个有效 final 调用的 more：未表态（缺了或类型不对）、true、false
type wrapMore int

const (
	wrapMoreUnknown wrapMore = iota
	wrapMoreTrue
	wrapMoreFalse
)

// parseWrapArguments 读 final 的参数：content 必须是字符串（ok 为假时是“参数不符”），more 必须是布尔值（缺了或类型不对为未表态）
func parseWrapArguments(arguments json.RawMessage) (content string, more wrapMore, ok bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &fields); err != nil {
		return "", wrapMoreUnknown, false
	}
	raw, present := fields["content"]
	if !present || json.Unmarshal(raw, &content) != nil || !jsonStringLiteral(raw) {
		return "", wrapMoreUnknown, false
	}
	var flag bool
	if value, present := fields["more"]; present && jsonBoolLiteral(value) && json.Unmarshal(value, &flag) == nil {
		if flag {
			return content, wrapMoreTrue, true
		}
		return content, wrapMoreFalse, true
	}
	return content, wrapMoreUnknown, true
}

// jsonStringLiteral 判断原文是 JSON 字符串（不是 null：json.Unmarshal 把 null 读成空串不报错）
func jsonStringLiteral(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return strings.HasPrefix(trimmed, `"`)
}

// jsonBoolLiteral 判断原文是 true 或 false
func jsonBoolLiteral(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "true" || trimmed == "false"
}

// wrapEntry 为回执续接历史里的一项：一批有效 final 调用（模型轮 + 工具结果轮），或绕过的那一轮的普通正文（文字模型轮 + 用户轮提示）
type wrapEntry struct {
	calls []Part
	text  string
}

// wrapRun 为一次 Generate 里工具包裹的跨轮状态（只在解码 goroutine 里读写）。第 7 步换号时它随续写状态一起交出
type wrapRun struct {
	// ctx 为续写循环的上下文（写请求日志）
	ctx context.Context
	// base 为第一轮发出的包裹请求（回执续接按它构造：客户端原对话、tools、toolConfig、系统指令与安全设置与第一轮逐字节相同）；client 为去掉包裹的
	// 客户端请求（工具说明的迹象按它判断）；plain 为降级之后各轮的基础请求（去掉 final 声明与交付规则、加结束标记）
	base, client, plain GenerateRequest
	// degraded 为本请求已降级为不包裹（之后各轮的函数调用一律按幽灵调用拦下，见 wrapRound.unpack）
	degraded bool
	// history 为回执续接的历史（按发生顺序）
	history []wrapEntry
	// delivered 为已送达的段（整段去重）
	delivered map[string]bool
	// fence、line 为已拼接正文的代码栅栏状态（完整各行之后的栅栏与还没换行的当前行，规则见 openFence）；joined 为已拼接过正文，newline 为它以换行结尾
	fence, line     string
	joined, newline bool
	// instruction 为最近一次回执续接时最新一批最后一条回执带的指令（3.6.5 的 W11 在已有正文之后回到上一批的回执，指令照旧）
	instruction string
	// lost 为上一次还原出正文以来，写到单轮上限、被切断的那段整段丢失的轮数（W3 的延长只放行连续 1 次，见 decodeRounds 的 wrapLost）
	lost int
	// waived 为写到上限的各轮里丢掉、没有计入总上限的正文 token 合计（见 waive）；还没有正文就从头写时清零（之前各轮作废），换号接着写时照带
	waived int64
}

// batches 返回回执续接历史的项数（没有包裹时为 0）。nil 安全
func (run *wrapRun) batches() int {
	if run == nil {
		return 0
	}
	return len(run.history)
}

// waive 记下写到上限的一轮丢掉的正文 token（lost），返回其中仍要计入总上限的部分：一个请求这样不计入的合计最多一个总上限 total，超出的照计。
// 丢得不太多时正文照样写到总上限，每轮都丢掉大半时请求也一定收敛：包裹轮写到上限的输出合计不超过总上限的 2 倍（从头写之前作废的一轮另算）
func (run *wrapRun) waive(lost, total int64) int64 {
	allowed := min(lost, max(total-run.waived, 0))
	run.waived += allowed
	return lost - allowed
}

// newWrapRun 为第一轮发出的请求用了包裹的 Generate 建立跨轮状态（ctx 为续写循环的上下文），没有包裹时返回 nil
func newWrapRun(ctx context.Context, request GenerateRequest) *wrapRun {
	if request.wrap == nil {
		return nil
	}
	return &wrapRun{ctx: ctx, base: request, client: unwrapRequest(request), delivered: make(map[string]bool)}
}

// write 记下拼接进回复的一段正文（分隔规则用）
func (run *wrapRun) write(text string) {
	if text == "" {
		return
	}
	run.joined = true
	run.newline = strings.HasSuffix(text, "\n")
	combined := run.line + text
	lines := strings.Split(combined, "\n")
	for _, line := range lines[:len(lines)-1] {
		run.fence = nextFence(line, run.fence)
	}
	run.line = lines[len(lines)-1]
}

// openFence 返回已拼接正文结束时仍打开的代码栅栏（与 openFence(全文) 相同）
func (run *wrapRun) openFence() string {
	return nextFence(run.line, run.fence)
}

// separator 返回接在已拼接正文之后的下一段前面要补的分隔（docs/anti-truncation.md 3.6.7）：上一段以换行结尾或下一段以换行开头时直接拼；
// 否则在代码栅栏外补 "\n\n"，在栅栏内只补一个 "\n"。跨轮的第一段同样适用，回复的第一段前面不补
func (run *wrapRun) separator(next string) string {
	switch {
	case !run.joined, run.newline, strings.HasPrefix(next, "\n"), strings.HasPrefix(next, "\r\n"):
		return ""
	case run.openFence() != "":
		return "\n"
	}
	return "\n\n"
}

// duplicate 判断这一段与之前各轮已送达的某一段完全相同（去掉首尾空白后不少于 wrapDedupeMin 字节才比对）
func (run *wrapRun) duplicate(content string) bool {
	key := strings.TrimFunc(content, unicode.IsSpace)
	return len(key) >= wrapDedupeMin && run.delivered[key]
}

// remember 记下一段已送达（轮末才记，见 wrapRound.end）
func (run *wrapRun) remember(content string) {
	if key := strings.TrimFunc(content, unicode.IsSpace); len(key) >= wrapDedupeMin {
		run.delivered[key] = true
	}
}

// begin 开始一轮：active 为这一轮发出的请求用了包裹（拆包）；为假时是降级之后的一轮（不再包裹，只把函数调用按幽灵调用拦下）
func (run *wrapRun) begin(round int, active bool) *wrapRound {
	if run == nil {
		return nil
	}
	return &wrapRound{run: run, round: round, active: active, deduping: round > 0}
}

// wrapRound 为一轮的包裹状态（只在解码 goroutine 里读写）
type wrapRound struct {
	run   *wrapRun
	round int
	// active 为这一轮拆包；为假时是降级之后的一轮
	active bool
	// calls 为本轮的有效 final 调用（名字统一为 final，参数与签名原样，供回执续接）；more 为最后一个有效调用的 more
	calls []Part
	more  wrapMore
	// buffer 为本轮的普通正文缓冲，bufferModel 为它的事件标明的模型
	buffer      strings.Builder
	bufferModel string
	// bypass 为绕过的普通正文字节数（本轮没有有效 final 时），conflict 为通道冲突丢弃的字节数
	bypass, conflict int
	// ghosts 为幽灵调用的名字（只记名字，不记参数），mismatched 为参数不符的次数
	ghosts     []string
	mismatched int
	// segments 为各段的字数，lastArrival 为上一段的到达时刻，gap 为段间最长间隔
	segments    []int
	lastArrival time.Time
	gap         time.Duration
	// other 为本轮出现了引用、搜索来源、代码执行或媒体（包裹请求不带内置工具，正常不会出现）：照现有逻辑交出，按“本轮有其他输出”停止续写
	other bool
	// call 为改写前结束说明里被调用的名字（只取标识符），callLength 为原说明的字数（交给中断记录）
	call       string
	callLength int
	// builtin 为本轮第一个映射到内置工具的调用（幽灵调用的名字，或工具类结束原因下改写前结束说明里被调用的名字，见 builtinToolFor），builtinName 为那个名字
	// （只取标识符）：自动打开内置工具的失败兜底据此认出“包裹轮里的调用”（docs/auto-tools.md 5.1 第 3 项、5.5）。只多记，AUTO_BUILTIN_TOOLS=off 时不被读取
	builtin, builtinName string
	// emptyCheck 为本轮最后一个有效调用 content 为空串（核对轮回了 content=""、more=false 即核对通过）
	emptyCheck bool
	// deduping 为续写轮（第 2 轮起）还在开头：续写轮开头可能把已送达的段重发一遍（docs/anti-truncation.md 3.6.7），与之前各轮已送达的某一段完全相同
	// 的段丢弃；出现第一个不重复的段之后不再去重（之后再出现的相同段是回复本身的重复，如副歌、重复的代码块）。第一轮不去重
	deduping bool
	// fresh 为本轮送达的段（轮末才记进已送达：同一轮里合法重复的段不丢）
	fresh []string
	// glue 为本轮第一段直接接在已送达正文后面、不补段间分隔：结尾核对轮在上一段停在写到一半的标签头里时（docs/anti-truncation.md 3.5.5），那一段
	// 不是在自然段之间结束的，补 "\n\n" 会把标签头拆开。第一段送达后清掉
	glue bool
	// lineBreak 为本轮第一段前面要补分隔时只补一个 "\n"：结尾核对轮在上一段停在没闭合的代码块里时（按发出时的新口径，openFence 认不出列表里、
	// 引用里与缩进 4 格以上的栅栏），"\n\n" 会结束引用块（闭合栅栏随之另开一个代码块），或在代码里多出一个空行。第一段送达后清掉
	lineBreak bool
}

// separator 返回本轮下一段前面要补的分隔（见 wrapRun.separator）；glue 时第一段不补，lineBreak 时第一段要补的分隔换成一个 "\n"
func (round *wrapRound) separator(next string) string {
	switch {
	case round.glue:
		round.glue = false
		return ""
	case round.lineBreak:
		round.lineBreak = false
		if round.run.separator(next) == "" {
			return ""
		}
		return "\n"
	}
	return round.run.separator(next)
}

// rewriteFinish 改写结束事件的结束说明（见 wrapFinishMessage），记下被调用的名字与原说明的字数；工具类结束原因时另在改写前取原说明里被调用的名字
// （新写法 call:名字{…} 与旧写法 print(名字(…)），映射到内置工具时记下（builtin）
func (round *wrapRound) rewriteFinish(event Event) Event {
	if round == nil || event.Kind != EventFinish {
		return event
	}
	if toolFinishReason(event.FinishReason) {
		name := builtinCallName(event.FinishMessage)
		round.noteBuiltin(name)
	}
	message, call, length, changed := wrapFinishMessage(event.FinishMessage, event.FinishReason)
	if changed {
		event.FinishMessage = message
		round.call, round.callLength = call, length
	}
	return event
}

// unpack 处理这一轮的一个事件（用量与结束之外，已在 forward 里统计过），交给 deliver 的是还原后的事件（docs/anti-truncation.md 3.6.4 的事件表）
func (round *wrapRound) unpack(event Event, deliver func(Event) error) error {
	run := round.run
	switch event.Kind {
	case EventToolCall:
		if event.ToolCall == nil {
			return nil
		}
		if !round.active || !wrapFinalName(event.ToolCall.Name) {
			// 幽灵调用（客户端没有函数，它一定不该交出；降级之后 final 也不再声明）：不交出，只记名字（映射到内置工具时另记下，见 builtin）
			round.ghosts = append(round.ghosts, recordName(event.ToolCall.Name))
			round.noteBuiltin(event.ToolCall.Name)
			return nil
		}
		content, more, ok := parseWrapArguments(event.ToolCall.Arguments)
		if !ok {
			round.mismatched++
			return nil
		}
		call := *event.ToolCall
		call.Name = wrapFunctionName
		call.ThoughtSignature = event.ThoughtSignature
		round.calls = append(round.calls, Part{FunctionCall: &call, ThoughtSignature: event.ThoughtSignature})
		round.more = more
		round.emptyCheck = content == ""
		now := time.Now()
		if !round.lastArrival.IsZero() {
			round.gap = max(round.gap, now.Sub(round.lastArrival))
		}
		round.lastArrival = now
		round.segments = append(round.segments, utf8.RuneCountInString(content))
		if content == "" {
			return nil
		}
		if round.deduping {
			if run.duplicate(content) {
				ReportRequestInfo(run.ctx, fmt.Sprintf(wrapDuplicateInfo, round.round+1, utf8.RuneCountInString(content)))
				return nil
			}
			round.deduping = false
		}
		text := round.separator(content) + content
		run.write(text)
		round.fresh = append(round.fresh, content)
		restored := event
		restored.Kind, restored.Text, restored.ToolCall, restored.ThoughtSignature = EventText, text, nil, ""
		return deliver(restored)
	case EventText:
		if !round.active {
			return deliver(event)
		}
		round.buffer.WriteString(event.Text)
		round.bufferModel = event.ProviderModel
		return nil
	case EventThoughtSignature:
		if !round.active {
			return deliver(event)
		}
		// 独立签名不交给客户端（签名原本挂在函数调用上，回执续接用的历史里保留在调用上）
		return nil
	case EventGrounding, EventCitation, EventExecutableCode, EventCodeExecutionResult, EventMedia:
		round.other = round.other || round.active
	}
	return deliver(event)
}

// noteBuiltin 记下本轮第一个映射到内置工具的调用名（已有时不改）
func (round *wrapRound) noteBuiltin(name string) {
	if round.builtin != "" {
		return
	}
	if tool := builtinToolFor(name); tool != "" {
		round.builtin, round.builtinName = tool, recordName(name)
	}
}

// end 在这一轮结束时处理普通正文缓冲（docs/anti-truncation.md 3.6.4）：先过策略提示帧识别——policyBytes 为本轮形态异常的最后一个带内容帧（策略
// 提示帧嫌疑，3.4 第 21 行）里普通正文的字节数，它们在缓冲末尾，不算正文、不交出（之前形态正常的普通正文照常处理，判定仍先按 W1 结束）；之后有
// 有效 final 就丢掉缓冲（通道冲突），没有就是本轮输出（绕过），经分隔规则交给 deliver。最后把本轮的有效调用或绕过的正文记进回执续接的历史
func (round *wrapRound) end(policyBytes int, deliver func(Event) error) error {
	if round == nil || !round.active {
		return nil
	}
	run := round.run
	for _, content := range round.fresh {
		run.remember(content)
	}
	round.fresh = nil
	buffered := round.buffer.String()
	round.buffer.Reset()
	buffered = buffered[:max(len(buffered)-policyBytes, 0)]
	switch {
	case len(round.calls) > 0:
		round.conflict = len(buffered)
		run.history = append(run.history, wrapEntry{calls: slices.Clone(round.calls)})
	case buffered != "":
		round.bypass = len(buffered)
		text := round.separator(buffered) + buffered
		run.write(text)
		run.history = append(run.history, wrapEntry{text: buffered})
		return deliver(Event{Kind: EventText, Text: text, ProviderModel: round.bufferModel})
	}
	return nil
}

// judgement 返回这一轮的判定量（C、M、B、G）
func (round *wrapRound) judgement() wrapJudgement {
	if round == nil {
		return wrapJudgement{}
	}
	return wrapJudgement{
		active: round.active, guarded: !round.active, calls: len(round.calls), more: round.more, bypass: round.bypass,
		ghosts: len(round.ghosts), mismatched: round.mismatched, emptyCheck: round.emptyCheck && round.more == wrapMoreFalse,
	}
}

// info 返回这一轮交给 Generate 的摘要（交出前重新生成时决定加不加包裹专用说明）
func (round *wrapRound) info() wrapRoundInfo {
	if round == nil {
		return wrapRoundInfo{}
	}
	return wrapRoundInfo{ghosts: len(round.ghosts), mismatched: round.mismatched, call: round.call, builtin: round.builtin, builtinName: round.builtinName}
}

// logLine 返回这一轮的包裹日志行（docs/anti-truncation.md 3.17 第 14 条，INFO，不含正文）
func (round *wrapRound) logLine() string {
	counts := "-"
	if len(round.segments) > 0 {
		parts := make([]string, len(round.segments))
		for index, count := range round.segments {
			parts[index] = fmt.Sprint(count)
		}
		counts = strings.Join(parts, ",")
	}
	ghosts := "无"
	if len(round.ghosts) > 0 {
		var names []string
		for _, name := range round.ghosts {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		ghosts = strings.Join(names, ",")
	}
	return fmt.Sprintf("工具包裹 | 第 %d 轮 | 段数=%d | 各段字数=%s | 段间最长间隔=%.1fs | 绕过=%d 字节 | 通道冲突丢弃=%d 字节 | 幽灵调用=%s",
		round.round+1, len(round.calls), counts, round.gap.Seconds(), round.bypass, round.conflict, ghosts)
}

// wrapJudgement 为包裹轮的判定量（docs/anti-truncation.md 3.6.5）：active 为这一轮拆包，guarded 为降级之后的一轮；calls 为 C，more 为 M，
// bypass 为 B，ghosts 与 mismatched 合起来为 G；emptyCheck 为最后一个有效调用 content=""、more=false
type wrapJudgement struct {
	active, guarded    bool
	calls              int
	more               wrapMore
	bypass             int
	ghosts, mismatched int
	emptyCheck         bool
}

// wrapRoundInfo 为交给 Generate 的这一轮摘要：幽灵调用与参数不符的次数、结束说明里被调用的名字；builtin 与 builtinName 为本轮第一个映射到内置工具的
// 调用（工具与名字，见 wrapRound.builtin；只有自动打开内置工具的失败兜底读它，docs/auto-tools.md 5.1 第 3 项）
type wrapRoundInfo struct {
	ghosts, mismatched   int
	call                 string
	builtin, builtinName string
}

// toolSign 返回这一轮“想调工具”的迹象（写进日志），没有时为空串
func (info wrapRoundInfo) toolSign() string {
	switch {
	case info.ghosts > 0:
		return "幽灵调用"
	case info.mismatched > 0:
		return "final 参数不符"
	case info.call != "":
		return "结束说明里的调用 " + recordName(info.call)
	}
	return ""
}

// wrapRegenerationHint 返回包裹请求交出前重新生成与思考耗尽重发要加的说明（docs/anti-truncation.md 3.14.1 与 3.6.5 的 W11）：被放弃的这次有“想调
// 工具”的迹象时（按客户端请求判断，规则与 toolHintFor 相同；另加本轮的幽灵调用、final 参数不符与结束说明里的调用）只加包裹专用说明，不加“本次
// 没有可用工具”。上一次的结束不加说明时（hintExcludedFinish）一律不加
func wrapRegenerationHint(source GenerateRequest, finish *Event, output *generatedOutputParts, reasoning bool, last wrapRoundInfo) (string, string) {
	if hintExcludedFinish(finish) {
		// malformed_response、读不出的结束原因、策略提示帧等不加任何说明（3.14.1“什么时候加”第 4 条），本轮的幽灵调用与参数不符也不算迹象
		return "", ""
	}
	_, sign := toolHintFor(unwrapRequest(source), finish, output, reasoning, true)
	if sign == "" {
		sign = last.toolSign()
	}
	if sign == "" {
		return "", ""
	}
	return wrapOnlyFinalHint, sign
}

// instruction 返回最新一批最后一条回执带的指令（docs/anti-truncation.md 3.6.6）：上游内容拦截救援阶梯第 2–4 级在被切断的指令后面接 3.8.6 的写法句
// （最新一项是绕过的普通正文、没有回执时，写法句改接在绕过提示的用户轮后面，见 wrapLadderSentence 与 roundRequest）
func wrapInstructionFor(verdict roundVerdict) string {
	switch {
	case verdict.kind == rescueShape:
		// 结尾核对（P2 与 W7 的合并，docs/anti-truncation.md 3.5.5）：点名没闭合的结构
		return wrapShapeInstruction(*verdict.shape)
	case verdict.kind == rescueWrapMore:
		return wrapInstructionNormal
	case verdict.kind == rescueWrapCheck:
		return wrapInstructionCheck
	case verdict.wrapTool:
		return wrapInstructionCut + " " + wrapInstructionTool
	case verdict.ladder && verdict.rung >= 2:
		return wrapInstructionCut + " " + wrapBlockedSentences[min(verdict.rung, 4)-2]
	}
	return wrapInstructionCut
}

// wrapLadderSentence 返回回执指令里上游内容拦截救援阶梯第 2–4 级接在被切断的指令后面的写法句（3.8.6），没有时为空串（级 1、其他指令）。
// 回执续接历史的最新一项是绕过的普通正文（W6）时这一轮没有回执可带指令，写法句接在绕过提示的用户轮后面（一个空格），否则级 2–4 与级 1 的请求
// 完全相同（docs/anti-truncation.md 3.6.6、3.8.6）。按指令原文取，所以第 17 行的重发与思考耗尽重发沿用的指令带着同样的写法句
func wrapLadderSentence(instruction string) string {
	if sentence, ok := strings.CutPrefix(instruction, wrapInstructionCut+" "); ok && slices.Contains(wrapBlockedSentences[:], sentence) {
		return sentence
	}
	return ""
}

// wrapReceipt 返回带指令的回执
func wrapReceipt(instruction string) json.RawMessage {
	encoded, _ := json.Marshal(struct {
		Status      string `json:"status"`
		Instruction string `json:"instruction"`
	}{Status: "delivered", Instruction: instruction})
	return encoded
}

// latestText 判断回执续接历史的最新一项是绕过的普通正文（下一轮补绕过提示的用户轮）
func (run *wrapRun) latestText() bool {
	return len(run.history) > 0 && run.history[len(run.history)-1].calls == nil
}

// prefillMode 返回下一轮写进日志的接续方式
func (run *wrapRun) prefillMode(plain bool) string {
	switch {
	case plain || len(run.history) == 0:
		return ContinuationPrefillPlain
	case run.latestText():
		return ContinuationPrefillPrompt
	}
	return ContinuationPrefillReceipt
}

// roundRequest 返回包裹的下一轮（回执续接，docs/anti-truncation.md 3.6.6）：contents 为客户端原对话加上之前各轮中至少有一个有效调用的批次
// （每批一条模型轮：有效 final 调用，参数与签名原样；一条工具结果轮：每个调用一条 functionResponse，名字 final），前面各批的回执只写状态，
// 最新一批最后一条回执带指令；绕过的那一轮为文字模型轮加绕过提示的用户轮（是最新一项时，指令里拦截救援阶梯的写法句接在绕过提示后面，见
// wrapLadderSentence）；最新一轮一个有效调用都没有时回到上一批，上一批也没有（或 plain）时不加任何东西（不带模型轮的重发）。思考降到最低（断流类的不带模型轮重发保留原思考配置），输出上限为 limit；safetySettings、tools、
// toolConfig 与系统指令照第一轮
func (run *wrapRun) roundRequest(next nextRound) GenerateRequest {
	request := run.base
	if !next.plain && len(run.history) > 0 {
		contents := slices.Clone(request.Contents)
		last := len(run.history) - 1
		for index, entry := range run.history {
			if entry.calls == nil {
				prompt := wrapBypassPrompt
				if sentence := wrapLadderSentence(next.instruction); index == last && sentence != "" {
					prompt += " " + sentence
				}
				contents = append(contents,
					Content{Role: RoleAssistant, Parts: []Part{{Text: entry.text}}},
					Content{Role: RoleUser, Parts: []Part{{Text: prompt}}},
				)
				continue
			}
			results := make([]Part, len(entry.calls))
			for position, part := range entry.calls {
				receipt := json.RawMessage(wrapReceiptDelivered)
				if index == last && position == len(entry.calls)-1 {
					receipt = wrapReceipt(next.instruction)
				}
				results[position] = Part{FunctionResult: &FunctionResult{ID: part.FunctionCall.ID, Name: wrapFunctionName, Content: receipt}}
			}
			contents = append(contents,
				Content{Role: RoleAssistant, Parts: slices.Clone(entry.calls)},
				Content{Role: RoleTool, Parts: results},
			)
		}
		request.Contents = contents
	}
	limit := next.limit
	request.Config.MaxOutputTokens = &limit
	request.MinOutputTokens = 0
	if !next.keepThinking {
		request.Config = lowerContinuationThinking(request.Config)
	}
	request.toolHint = next.hint
	return request
}

// degrade 把本请求降级为不包裹（docs/anti-truncation.md 3.6.8）：之后各轮的基础请求去掉 final 声明与交付规则（tools 与客户端原始请求逐字节相同）、
// 加结束标记（3.5.1 第 3 条，历史补标记照常），写一行 `工具包裹 | 降级：<原因>`（WARN），记在请求的同因护栏上（换号与改用其他模型时不再包裹）
func (run *wrapRun) degrade(ctx context.Context, reason string, same *SameCauseGuard) {
	if run.degraded {
		return
	}
	run.degraded = true
	plain, marked := withEndMarker(run.client)
	run.plain = plain
	same.markWrapDegraded()
	ReportRequestNote(ctx, wrapDegradedNote+reason)
	noteEndMarker(ctx, same, fmt.Sprintf(endMarkerAddedInfo, marked))
}

// degradeRequest 返回降级后的下一轮（docs/anti-truncation.md 3.6.8）：之前各轮的回执批次与文字轮合并成一条纯文本模型轮（parts 为已累计的正文），
// 用户轮用续写提示（ContinuationPrompt，后面接结束标记的一句）；没有正文（plain）时不带模型轮、不加提示。思考降到最低，输出上限为 limit
func (run *wrapRun) degradeRequest(plan *longOutputPlan, parts []Part, next nextRound) GenerateRequest {
	if next.plain {
		parts = nil
	}
	round := plan.roundWithPrompt(run.plain, parts, next.limit, continuationPrompt(run.plain))
	round.toolHint = next.hint
	return round
}

// judgeWrap 按包裹的判定增量给出一轮结束后的动作（docs/anti-truncation.md 3.6.5；没写到的照 3.4，ok 为假时由 judge 判定）。先判 W1：明确拦截、
// 读不出的结束原因、输入被拦截与策略提示帧嫌疑照 3.4 第 16、17、21 行如实结束（judge 与 judgeError 已有，之前还原的正文照样交出；还原出的正文
// 不置 calledFunction，trailing.go 不会把拦截改成 stop）。交出前（第一轮还没得到可见正文）照 3.4 交给 Generate 的重新生成。其余：
//   - W2：最后一个有效调用 more=false（stop 或其他非拦截原因，之后才出错的也算）：写完了，按 stop 结束（错误挂在结束事件上交给生成服务）；
//   - W8：工具类结束原因、幽灵调用、参数不符：续写 1 轮（回执加“没有其他工具”）；第 2 次出现降级为不包裹再续写 1 轮（不受“无进展”“同一位置反复断”
//     与同因护栏限制，只放行这一次）。完成帧之后才出错的工具类中断：错误可续写（流尾 5xx 等）时同样按 W8，不可续写时交 judgeError 体面结束；
//   - 上游静默（第 5 步，W4 的一种）：第 1 次照 3.4 断点续写（回执续接、被切断的指令）；连续第 2 次降级为不包裹再续写 1 轮（与 W8 第 2 次一样只放行
//     这一次，降级原因 wrapDegradeQuiet，不计入包裹暂停记忆），降级后再出现按“同一类断流连续 2 次就停”；
//   - 发一段就停：stop、本轮恰好 1 个有效调用且 more=true（没有幽灵调用、参数不符，上面的 W1、W8 已优先判定；有效调用之外的普通正文是通道冲突、
//     不是绕过）：疑似在等回执，不按 W5 发回执续接，本请求立即降级为不包裹再续写 1 轮（触发码仍为 more，占救援轮数，与 W8 第 2 次的降级轮一样
//     只放行这一次：不受“无进展”“同一位置反复断”与同因护栏限制；recovery 标志 wrap_degraded、one_chunk），并计入进程内的包裹暂停记忆（见
//     wrap_pause.go）；
//   - W5：stop 且 more=true（有效调用 ≥2 个）：直接续写，不发核对轮，触发码 more；
//   - W7、W6：stop 而 more 未表态、或模型直接写了文字（绕过）：发 1 次核对轮（与标记核对共用每请求 1 次），核对过后按 stop 结束、不降级；
//   - W11（已有正文之后）：续写轮一个有效调用、绕过的正文都没有、只有思考（stop、other、unspecified，或只有思考就写到单轮上限、总上限还没到）：
//     思考耗尽重发，回到上一批的回执（见 wrapThoughtVerdict）；什么都没有就以 stop 结束：回复还没写完（最后一个有效调用不是 more=false），照 W5
//     再发一轮回执续接，救援轮之后由“无进展”护栏按 3.16 体面结束，不按 stop 交出半截回复；核对轮什么都没回（以 stop、other、unspecified 结束或
//     只有思考就写到单轮上限）一律按核对过结束（stop），不再发送；
//   - W3、W4、W9、W10、W11（还没有正文）：照 3.4（延长轮、断点续写、MALFORMED_RESPONSE、异常结束续写、思考耗尽），续写轮按回执续接（被切断的指令）。
//     W3 被切断的那段整段丢失（没有还原出正文）时照常延长，但只放行连续 1 次，再丢失就按 3.16 体面结束（见 decodeRounds 的 wrapLost）。
//
// 完成帧 stop 之后流尾报错（判定表第 15 行：错误挂在结束事件上，这一轮本身没有错误）时不在刚报错的账号上再发一轮：W5、W8、W11 与空回复按 3.16
// 体面结束，W6、W7 按 stop 结束，流尾错误都随结束事件交给生成服务（429 写冷却、401 复核照常；完成帧 stop 之后的流尾错误不是“一轮输出中途失败”，第 7 步也不换号）；按配置返回错误时它就是这一轮的
// 错误，随失败进度与返回的错误交出（见 finishGraceful）。
//
// 降级之后的各轮（guarded）：函数调用一律按幽灵调用拦下，以 stop 结束而有幽灵调用时按工具类原因续写，同因再现即按 3.14.2 停
func (run *rescueRun) judgeWrap(plan *longOutputPlan, outcome roundOutcome, wrap wrapJudgement) (roundVerdict, bool) {
	if !wrap.active && !wrap.guarded {
		return roundVerdict{}, false
	}
	reason := ""
	if outcome.finish != nil {
		reason = outcome.finish.FinishReason
	}
	switch {
	case !outcome.delivered && outcome.round == 0, wrapExplicitStop(outcome), outcome.tools:
		return roundVerdict{}, false
	}
	ghosts := wrap.ghosts + wrap.mismatched
	// trailer 为完成帧 stop 之后流尾报错（判定表第 15 行）
	trailer := outcome.err == nil && outcome.finish != nil && outcome.finish.CompletedTrailer != nil
	if wrap.guarded {
		if outcome.err == nil && reason == "stop" && wrap.ghosts > 0 {
			verdict := roundVerdict{
				action: actionRescue, kind: rescueAbnormal, trigger: "malformed", label: "unexpected_tool_call（降级后的幽灵调用）",
				reason: "unexpected_tool_call",
			}
			if trailer {
				return stopVerdict(verdict, wrapTrailerStop), true
			}
			return run.rescueVerdict(plan, verdict), true
		}
		return roundVerdict{}, false
	}
	if wrap.calls > 0 && wrap.more == wrapMoreFalse {
		stop := wrapCompleteStop
		if wrap.emptyCheck && outcome.checkRound {
			stop = wrapCheckPassedStop
		}
		return roundVerdict{action: actionEnd, complete: true, stop: stop}, true
	}
	// toolRound 为 W8：工具类结束原因，或以 stop 结束而有幽灵调用、参数不符
	toolRound := toolFinishReason(reason) || reason == "stop" && ghosts > 0
	if outcome.err != nil {
		if outcome.finish != nil && toolRound && classifyRoundError(outcome.err).continuable {
			// 完成帧之后才出错（流尾 5xx 等可续写的错误）的工具类中断：照 W8，回执加“没有其他工具”，第 2 次降级
			return run.wrapToolVerdict(plan, outcome, wrap, reason), true
		}
		if verdict := run.judge(plan, outcome); verdict.action == actionRescue && verdict.trigger == "quiet" && run.same.repeatedBreak(verdict.breakKind) &&
			outcome.roundText < rescueProgressBytes {
			// 包裹轮因上游静默被判断流连续第 2 次、这一轮没有明显进展（第 5 步）：不按“同一类断流连续 2 次就停”停，降级为不包裹再续写 1 轮（断点续写、
			// 续写提示，只放行这一次，docs/anti-truncation.md 3.6.8）；降级后再因静默断流才按 3.14.2 停。有明显进展时不算连续，照常断点续写
			verdict.degrade, verdict.quietDegrade = true, true
			return verdict, true
		}
		return roundVerdict{}, false
	}
	if toolRound {
		if trailer {
			return stopVerdict(wrapToolBase(wrap, reason), wrapTrailerStop), true
		}
		return run.wrapToolVerdict(plan, outcome, wrap, reason), true
	}
	// nothing 为续写轮一个有效调用、绕过的正文都没有（C=0、B=0；幽灵调用与参数不符已归 W8）
	nothing := wrap.calls == 0 && wrap.bypass == 0 && (outcome.round > 0 || outcome.delivered)
	// thoughtAfterText 为 W11 在已有正文之后（S>0）：这一轮只有思考。还没有正文时照 3.4 第 3 行（judge 的思考耗尽重发，不带模型轮）
	thoughtAfterText := nothing && outcome.visible > 0 && outcome.reasoning
	// checked 为核对轮什么都没回（只有思考或空回复）：核对过了，按 stop 结束、不再发送（每请求最多核对 1 次，所有者第 13 条，与标记核对轮相同）。
	// 以 stop、other、unspecified 结束或只有思考就写到单轮上限都一样：不发思考耗尽重发或异常结束续写（重发回到上一批的回执、沿用核对指令，等于
	// 第二次核对）
	checked := roundVerdict{action: actionEnd, complete: true, stop: wrapUndecidedStop, noteStop: true}
	switch reason {
	case "stop":
	case "other", "unspecified":
		switch {
		case nothing && outcome.checkRound:
			return checked, true
		case thoughtAfterText:
			return run.wrapThoughtVerdict(plan, reason), true
		}
		return roundVerdict{}, false
	case "max_tokens":
		switch {
		case !thoughtAfterText || !outcome.thoughtCapped:
		case outcome.checkRound:
			return checked, true
		default:
			return run.wrapThoughtVerdict(plan, reason), true
		}
		return roundVerdict{}, false
	default:
		return roundVerdict{}, false
	}
	var verdict roundVerdict
	switch {
	case wrap.calls == 1 && wrap.more == wrapMoreTrue && !trailer && !outcome.shapeRound:
		// 发一段就停（疑似在等回执）：本请求立即降级为不包裹再续写 1 轮（合并成纯文本模型轮、去掉 final 声明、加结束标记、补续写提示，见
		// decodeRounds）。完成帧 stop 之后流尾报错时照下面的 W5 体面结束（不在刚报错的账号上再发一轮），不算“发一段就停”；结尾核对轮回一段
		// more=true（先补一点、表示还没写完）也不算，照 W5 回执续接，不降级、不计入包裹暂停记忆（docs/anti-truncation.md 3.5.5）
		return run.rescueVerdict(plan, roundVerdict{
			action: actionRescue, kind: rescueWrapMore, trigger: "more", label: wrapDegradeOneChunk, reason: ProviderReasonInterrupted,
			degrade: true, oneChunk: true, plain: outcome.visible == 0,
		}), true
	case wrap.calls > 0 && wrap.more == wrapMoreTrue:
		verdict = roundVerdict{action: actionRescue, kind: rescueWrapMore, trigger: "more", label: "more=true 但上游已结束", reason: ProviderReasonInterrupted}
	case wrap.calls > 0:
		// W7 可与结尾核对合并（结尾结构没闭合时这一轮改发结尾核对，见 wrapCheckVerdict）；W6 有自己的绕过提示，不合并
		return run.wrapCheckVerdict(plan, trailer, "包裹核对（more 未表态）", wrapUndecidedStop, nil, outcome.shapeCand), true
	case wrap.bypass > 0:
		return run.wrapCheckVerdict(plan, trailer, "包裹核对（绕过）", wrapBypassStop, []string{"bypass"}, nil), true
	case !nothing:
		return roundVerdict{}, false
	case outcome.checkRound:
		return checked, true
	case thoughtAfterText:
		if trailer {
			return stopVerdict(run.thoughtVerdict(plan, reason), wrapTrailerStop), true
		}
		return run.wrapThoughtVerdict(plan, reason), true
	default:
		// 空回复：最后一个有效调用不是 more=false，回复还没写完。照 W5 再发一轮回执续接（还没有正文时不带模型轮）；上一轮也是救援轮时由“无进展”
		// 护栏按 3.16 体面结束
		verdict = roundVerdict{
			action: actionRescue, kind: rescueWrapMore, trigger: "more", label: "上游以 stop 结束但这一轮没有新的段", reason: ProviderReasonInterrupted,
			plain: outcome.visible == 0,
		}
	}
	if trailer {
		return stopVerdict(verdict, wrapTrailerStop), true
	}
	return run.rescueVerdict(plan, verdict), true
}

// wrapThoughtVerdict 为 3.6.5 的 W11 在已有正文之后（S>0）：续写轮只有思考。思考耗尽重发（每请求 1 次，占救援轮数，由同因护栏检查），回到上一批的
// 回执（docs/anti-truncation.md 3.6.6：历史不加东西，最新一批最后一条回执的指令与上一轮相同，见 decodeRounds），思考降到最低。plain 为假：输出上限
// 与其他救援轮相同（min(单轮上限, 总上限 − 已计入的输出)，不像还没有正文时那样作废之前各轮；只有思考的这一轮不计入），剩余输出额度护栏照常
func (run *rescueRun) wrapThoughtVerdict(plan *longOutputPlan, reason string) roundVerdict {
	verdict := run.thoughtVerdict(plan, reason)
	verdict.plain = false
	return verdict
}

// wrapExplicitStop 判断这一轮是 W1（读不出的结束原因、策略提示帧嫌疑）或本服务自己的结束原因：照 3.4 结束。
// 上游拦截类原因（blockedFinish）不在这里停，照 3.4 第 16 行断点续写
func wrapExplicitStop(outcome roundOutcome) bool {
	if outcome.policy || outcome.unreadable {
		return true
	}
	if finish := outcome.finish; finish != nil && finish.FinishUnreadable {
		return true
	}
	if outcome.err != nil {
		class := classifyRoundError(outcome.err)
		return class.passthrough
	}
	return false
}

// wrapToolBase 返回 W8（工具类结束原因、幽灵调用、参数不符）第 1 次的救援判定（异常结束续写的工具类，回执加“没有其他工具”）。救不回时的真实原因：
// 工具类结束原因为原名，幽灵调用为 unexpected_tool_call，参数不符为 malformed_function_call
func wrapToolBase(wrap wrapJudgement, reason string) roundVerdict {
	provider, label := reason, reason
	switch {
	case toolFinishReason(reason):
	case wrap.ghosts > 0:
		provider, label = "unexpected_tool_call", "unexpected_tool_call（幽灵调用）"
	default:
		provider, label = "malformed_function_call", "malformed_function_call（final 参数不符）"
	}
	return roundVerdict{action: actionRescue, kind: rescueAbnormal, trigger: "malformed", label: label, reason: provider, wrapTool: true}
}

// wrapToolVerdict 为 W8：第 1 次续写 1 轮（见 wrapToolBase），第 2 次降级为不包裹再续写 1 轮
func (run *rescueRun) wrapToolVerdict(plan *longOutputPlan, outcome roundOutcome, wrap wrapJudgement, reason string) roundVerdict {
	verdict := wrapToolBase(wrap, reason)
	if run.same.usedClass(sameCauseTool) {
		// 第 2 次：不按 3.14.2 停，降级为不包裹再续写 1 轮
		verdict.degrade, verdict.wrapTool = true, false
		verdict.plain = outcome.visible == 0
	}
	return run.rescueVerdict(plan, verdict)
}

// wrapCheckVerdict 为 W6、W7 的核对轮（与标记核对共用每请求 1 次，所有者第 13 条）：已核对过时按 stop 结束、不降级、不再发送；本请求出现过
// MALFORMED_RESPONSE 时不核对（安全边界：交出后续写每请求最多 1 轮，与标记核对相同）。trailer 为完成帧 stop 之后流尾报错（判定表第 15 行）：
// 不在刚报错的账号上再发一轮，按 stop 结束（与标记核对相同，流尾错误挂在结束事件上交给生成服务）。救援轮数配成 0 时同样不核对、按 stop 结束
// （与标记核对一致：轮数为 0 时不加结束标记，见 endMarkerSkipReason）。shape 为这一轮结尾没闭合的结构（W7 传 outcome.shapeCand，W6 传 nil）：
// 要发核对轮、本请求还没发过结尾核对时把这一轮换成结尾核对（P1 合并，docs/anti-truncation.md 3.5.5：回执指令以 wrapTailLeadUndecided 开头，
// 标志 tail_merged），失败语义与包裹核对相同
func (run *rescueRun) wrapCheckVerdict(plan *longOutputPlan, trailer bool, label, checkedStop string, flags []string, shape *shapeCheck) roundVerdict {
	switch {
	case trailer:
		return roundVerdict{action: actionEnd, stop: wrapTrailerCheckStop, flags: flags}
	case run.maxRounds == 0:
		// 救援轮数配成 0（ANTI_TRUNCATION_MAX_ROUNDS=0）：核对轮发不出，按核对过后的口径照上游 stop 结束（不按“救援轮数已用完”标成没写完）
		return roundVerdict{action: actionEnd, stop: wrapNoRoundsCheckStop, noteStop: true, flags: flags}
	case run.same.usedClass(sameCauseCheck):
		return roundVerdict{action: actionEnd, stop: checkedStop, noteStop: true, flags: flags}
	case run.same.usedClass(sameCauseMalformed) || run.malformedRegenerated:
		return roundVerdict{action: actionEnd, stop: wrapAfterMalformedStop, flags: flags}
	}
	verdict := roundVerdict{action: actionRescue, kind: rescueWrapCheck, trigger: "marker", label: label, reason: ProviderReasonInterrupted, flags: flags}
	return run.rescueVerdict(plan, run.mergeShape(verdict, shape))
}

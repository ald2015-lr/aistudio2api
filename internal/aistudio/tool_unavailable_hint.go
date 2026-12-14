package aistudio

import (
	"context"
	"strings"
)

// 抗截断的工具说明（docs/anti-truncation.md 3.14.1）：没开任何工具、提示里却要求联网搜索等情形下，上游常以 UNEXPECTED_TOOL_CALL、
// MALFORMED_FUNCTION_CALL 或只有思考结束，原样重来与接着写的输入里“想调工具却没有工具”的矛盾不变，结果多半相同（方案 2.4）。
// 模型已经表现出想调工具之后，重新生成与救援轮在系统指令末尾另起一段说明“这次能不能用工具”这一事实（GenerateRequest.toolHint，
// Playground 编码时接在系统指令之后）。只陈述事实，不改写、不编码、不拆分用户内容，不针对任何审核。
//
// 什么时候加（同时满足）：
//  1. 请求在抗截断范围内（带 long- 且建出了续写计划）。普通请求不加；
//  2. 这一次发送是交出前的重新生成或救援轮。第一轮永远不加（没截断的请求逐字节不变），延长轮不加（官网续写的延长轮复制原请求）；
//  3. 上一次生成有“想调工具”的迹象（见 toolHintFor）：没开任何工具的请求（no_tools）加前两段，带了工具的请求只在调用了没声明的函数
//     或没开的内置工具时加第三段；
//  4. 上一次的结束原因不属于明确拦截，也不是 MALFORMED_RESPONSE、策略提示帧嫌疑与输入被拦截（这几种不加任何东西；MALFORMED_RESPONSE
//     的续写轮与普通续写轮逐字节相同）。
//
// 每次决定都按上一次生成重新判断，不沿用前一次的说明：MALFORMED_RESPONSE、明确拦截之后的发送一定没有说明。
// 用了工具包裹的 full- 一律不加这三段，改用包裹专用说明（wrapOnlyFinalHint，见 wrap.go 的 wrapRegenerationHint）；包裹降级之后按这里的规则加

// 工具说明原文（中英双语：长篇中文预设容易把单独的英文规则淹没）
const (
	// toolUnavailableHint 为救援轮用（已经写出正文）
	toolUnavailableHint = "Tool availability: no tools are available in this conversation — you cannot search the web, open links, run code or call any function. Do not attempt or write out any tool call; keep writing in plain text using only what you already know.\n" +
		"工具说明：本次对话没有任何可用工具——不能联网搜索、不能打开链接、不能运行代码、不能调用任何函数。不要尝试或写出任何工具调用，只用你已经知道的内容，直接以文字往下写。"
	// toolUnavailableAnswerHint 为交出前重新生成与只交出了思考、不带模型轮的重发用（都还没写出正文），接在 toolUnavailableHint 之后
	toolUnavailableAnswerHint = "Answer directly in plain text; if up-to-date information would be needed, say briefly that you cannot search right now.\n" +
		"请直接用文字回答；如果需要最新信息，简短说明现在无法联网搜索。"
	// toolUndeclaredHint 为请求带了工具、模型却调用了没声明的函数或没开的内置工具时用
	toolUndeclaredHint = "Only the tools declared in this request may be used; do not call or write out any other tool.\n" +
		"只能使用本次请求里声明的工具，不要调用或写出其他任何工具。"
)

// 工具说明的类型（写进日志的“类型”与中断记录的“说明”）
const (
	toolHintKindUnavailable = "无可用工具"
	toolHintKindUndeclared  = "只能用声明的工具"
	toolHintKindWrap        = "只有 final 可用"
)

// toolHintKind 返回工具说明的类型，没有说明时为空串
func toolHintKind(hint string) string {
	switch {
	case hint == "":
		return ""
	case strings.HasPrefix(hint, toolUndeclaredHint):
		return toolHintKindUndeclared
	case strings.HasPrefix(hint, wrapOnlyFinalHint):
		return toolHintKindWrap
	}
	return toolHintKindUnavailable
}

// hintExcludedFinish 判断上一次的结束不加任何工具说明、也不算“想调工具”的迹象（docs/anti-truncation.md 3.14.1“什么时候加”第 4 条）：读不出的
// 结束原因、输入被拦截、策略提示帧、malformed_response、明确拦截与判定表第 16a 行的两种。没有结束事件（断流等）时为假
func hintExcludedFinish(finish *Event) bool {
	if finish == nil {
		return false
	}
	reason := finish.FinishReason
	return finish.FinishUnreadable || finish.PromptBlocked || finish.ProviderReason == ProviderReasonPolicyFrame || reason == "malformed_response" ||
		reason != "" && (blockedFinish(reason) || unfinishedFinish(reason))
}

// toolHintFor 按上一次生成的结果返回下一次发送要加的工具说明（docs/anti-truncation.md 3.14.1 第 3、4 条）与写进日志的迹象，
// 不加时都为空串。request 为发出的请求（工具、系统指令与对话按客户端的写法，不含已加的工具说明）；finish 为上一次的结束事件
// （以错误结束时为 nil）；output 为上一次放行的输出（正文、函数调用、代码执行等），reasoning 为上一次有思考；unwritten 为下一次发送
// 还没写出正文（交出前的重新生成，以及只交出了思考、不带模型轮与提示的重发），前两段说明后面另接第二段。调用方只在抗截断范围内调用：
// 重新生成与救援轮取说明，续写循环另按迹象给中断记录的“同因连续”分类（只用迹象）
//
// 没开任何工具（含 tool_choice=none）的请求，迹象满足其一：结束原因为 unexpected_tool_call、malformed_function_call；结束说明里取得出
// 被调用的名字；出现了函数调用（对这类请求都是幽灵调用）；出现代码执行片段；只有思考或空 STOP（都要收到完成帧：只有思考之后断流、
// 期限到期或浏览器无回应是断流，按断流处理，不算想调工具），而且请求的最后一条用户消息或系统提示要求联网搜索（ask_search）。带了工具的请求，迹象为调用了没声明的函数或没开的内置工具（函数调用、结束说明里的名字、代码执行片段），
// 或以 unexpected_tool_call 结束而结束说明里没有声明过的名字；调用声明过的函数却格式坏了（malformed_function_call）不加
func toolHintFor(request GenerateRequest, finish *Event, output *generatedOutputParts, reasoning bool, unwritten bool) (string, string) {
	reason, call := "", ""
	if finish != nil {
		if hintExcludedFinish(finish) {
			return "", ""
		}
		reason = finish.FinishReason
		call = finishCallName(finish.FinishMessage)
	}
	var calls []string
	visible, code := false, false
	if output != nil {
		for _, part := range output.visible {
			visible = true
			switch {
			case part.FunctionCall != nil:
				calls = append(calls, part.FunctionCall.Name)
			case part.ExecutableCode != nil, part.CodeExecutionResult != nil:
				code = true
			}
		}
	}
	toolClass := toolFinishReason(reason)
	if requestNoTools(request.Tools) {
		sign := ""
		switch {
		case toolClass:
			sign = reason
		case call != "":
			sign = "结束说明里的调用 " + call
		case len(calls) > 0:
			sign = "未声明的函数调用 " + recordName(calls[0])
		case code:
			sign = "代码执行片段"
		case finish != nil && !visible && reasoning && requestAskSearch(request):
			sign = "只有思考（要求联网）"
		case !visible && reason == "stop" && requestAskSearch(request):
			sign = "空回复（要求联网）"
		}
		if sign == "" {
			return "", ""
		}
		if unwritten {
			return toolUnavailableHint + "\n" + toolUnavailableAnswerHint, sign
		}
		return toolUnavailableHint, sign
	}
	sign := ""
	for _, name := range calls {
		if !declaredFunction(request.Tools, name) {
			sign = "未声明的函数调用 " + recordName(name)
			break
		}
	}
	switch {
	case sign != "":
	case code && !hasGoogleTool(request.Tools, "code_execution"):
		sign = "没开的代码执行"
	case call != "" && !declaredToolCall(request.Tools, call):
		sign = "结束说明里的调用 " + call + "（未声明）"
	case reason == "unexpected_tool_call" && call == "":
		sign = reason
	}
	if sign == "" {
		return "", ""
	}
	return toolUndeclaredHint, sign
}

// toolFinishReason 判断结束原因为工具类（unexpected_tool_call、malformed_function_call；同因护栏与判定表第 6、7 行按它判断）
func toolFinishReason(reason string) bool {
	return reason == "unexpected_tool_call" || reason == "malformed_function_call"
}

// requestNoTools 判断发往上游的请求没有任何函数与 Google 内置工具（含 tool_choice=none：编码器一个工具都不发，与请求标志 no_tools 相同）
func requestNoTools(tools Tools) bool {
	if tools.ToolConfig.Mode == "none" {
		return true
	}
	return len(tools.Functions) == 0 && len(tools.Google) == 0 && tools.GoogleSearch == nil
}

// requestAskSearch 判断请求的最后一条用户消息或系统提示要求联网搜索（与请求标志 ask_search 相同，只返回真假，不返回命中的文字）
func requestAskSearch(request GenerateRequest) bool {
	return askSearch(lastUserText(request.Contents)) || askSearch(request.System)
}

// declaredFunction 判断 name 是请求声明的函数（按原名或发往上游的截短名：续写循环看到的是截短名，Generate 看到的是换回的原名）
func declaredFunction(tools Tools, name string) bool {
	for _, declaration := range tools.Functions {
		if name == declaration.Name || name == wireFunctionName(declaration.Name) {
			return true
		}
	}
	return false
}

// declaredToolCall 判断结束说明里被调用的名字（如 default_api.lookup、google_search.search）属于请求声明的函数或开启的内置工具
func declaredToolCall(tools Tools, call string) bool {
	name := strings.TrimPrefix(call, "default_api.")
	if declaredFunction(tools, name) {
		return true
	}
	head, _, _ := strings.Cut(name, ".")
	if head == "google_search" && tools.GoogleSearch != nil {
		return true
	}
	return hasGoogleTool(tools, head)
}

// askSearchWithoutToolsInfo 为“提示里要求联网搜索，但请求没有开启搜索工具”的日志行（docs/anti-truncation.md 3.14.3，INFO，每请求最多一行，
// 只写命中的类别，不写命中的文字）
const askSearchWithoutToolsInfo = "抗截断 | 提示里要求联网搜索，但请求没有开启搜索工具（模型名加 -online 可开启）| 依据=联网/搜索类词语 | 本请求在抗截断范围内：截断后的重试会加工具说明"

// noteAskSearchWithoutTools 在抗截断范围内的请求没开任何工具、提示里又要求联网搜索时写一行说明（每请求最多一行，换号与改用模型的各次
// 尝试共用 guard 的记录）。只记日志，不改请求：第一轮就加工具说明第一期不做。autoSearch 为搜索由自动打开内置工具负责（AUTO_BUILTIN_TOOLS 不是 off、
// 适用条件的总条件成立且 google_search 在可开集合里，见 autoToolPlan.searchHandled；docs/auto-tools.md 4.6）：这时原句“截断后的重试会加工具说明”
// “模型名加 -online 可开启”不再准确，不写；off 时与自动工具不会接手搜索的请求（客户端声明过工具、结构化输出等）照原样写
func noteAskSearchWithoutTools(ctx context.Context, request GenerateRequest, guard *SameCauseGuard, autoSearch bool) {
	if autoSearch || !requestNoTools(request.Tools) || !requestAskSearch(request) || !guard.noteAskSearch() {
		return
	}
	ReportRequestInfo(ctx, askSearchWithoutToolsInfo)
}

// toolHintInfo 为加了工具说明的这次发送写的日志行（INFO，每次发送一行）：sign 为上一次的迹象
func toolHintInfo(sign, hint string) string {
	return "抗截断 | 已加工具说明 | 原因=上一次 " + sign + " | 类型=" + toolHintKind(hint)
}

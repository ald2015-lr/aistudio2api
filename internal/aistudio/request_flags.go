package aistudio

import (
	"regexp"
	"slices"
	"strings"
)

// 请求形态标志（账本 req_flags 列、request.finished 的 req_flags，见 docs/anti-truncation.md 3.17 与 3.14.3）：只返回标志，
// 不返回、也不记录命中的文字。用于排查“续写也不断中断”（没开工具却要求联网、历史里有工具的影子等）

// RequestFlagOptions 为请求形态里请求本身看不出来的部分：Full 为模型名带 full- 前缀，Wrap 为用了工具包裹（第 3 步起由生成服务填写）
type RequestFlagOptions struct {
	Full bool
	Wrap bool
}

// askSearchWords 为“要求联网、搜索”的中文词语（按原样包含匹配）
var askSearchWords = []string{
	"联网", "上网", "搜索一下", "搜一下", "查一下最新", "检索", "谷歌一下", "百度一下", "最新消息", "实时", "浏览网页",
}

// askSearchPattern 为“要求联网、搜索”的英文词语（不分大小写，按整词匹配：browser、browsed 不算 browse）
var askSearchPattern = regexp.MustCompile(`(?i)\b(search the web|web search|google it|look it up online|browse|latest news|real-time)\b`)

// askURLPattern 匹配 http(s) 链接
var askURLPattern = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"']+`)

// RequestFlags 返回请求形态标志，按 functions、required、google、schema、long、full、wrap、no_tools、ask_search、ask_url、tool_followup、
// tool_history 的顺序：
//   - functions：实际发往上游的函数声明（tool_choice=none 时编码器一个工具都不发，不算）；required：tool_choice 为必须调用或指定函数
//   - google：带 Google 内置工具（联网搜索、读网页、地图、代码执行；tool_choice=none 时同样不发，不算）；schema：结构化输出
//   - long、full：模型名带的前缀（账本的模型列不带前缀，靠这两个标志区分）；wrap：用了工具包裹
//   - no_tools：发往上游的请求没有任何函数与 Google 内置工具（含 tool_choice=none）
//   - ask_search：最后一条用户消息或系统提示含联网、搜索类词语；ask_url：最后一条用户消息带 http(s) 链接、又没开读网页（url_context）
//   - tool_followup：这次请求是工具续调（客户端把函数结果送回来接着生成，见 FollowUpRequest：含用文字协议调工具的客户端，与历史改写之前认出的）；
//     tool_history：对话历史里有函数调用或函数结果（改写之后看）。文字协议的续调不带 tool_history；改写之前认出的看改写之后还剩什么：Omni 模型整段
//     改写成文字，不带，只裁掉了最后一组调用、之前几轮还在的带，所以账本里分不出这两种与原生的续调
//
// request 为协议转换后的请求（long-、full- 前缀已去掉，由 request.LongOutput 或 Alias.Long 表示；full 由调用方经 options.Full 给出）
func RequestFlags(request GenerateRequest, options RequestFlagOptions) []string {
	tools := request.Tools
	none := tools.ToolConfig.Mode == "none"
	functions := !none && len(tools.Functions) > 0
	google := !none && (len(tools.Google) > 0 || tools.GoogleSearch != nil)
	var flags []string
	add := func(flag string, ok bool) {
		if ok {
			flags = append(flags, flag)
		}
	}
	add("functions", functions)
	add("required", tools.ToolConfig.Mode == "required")
	add("google", google)
	add("schema", structuredOutput(request.Config))
	// Interactions 入口的 full- 流式请求退回边写边发、按 long- 生成（Alias.FullStreamed）：名称带的是 full-，不记 long
	add("long", request.Alias != nil && request.Alias.Long || request.LongOutput && !(request.Alias != nil && request.Alias.FullStreamed))
	add("full", options.Full)
	add("wrap", options.Wrap)
	add("no_tools", !functions && !google)
	lastUser := lastUserText(request.Contents)
	add("ask_search", askSearch(lastUser) || askSearch(request.System))
	add("ask_url", askURLPattern.MatchString(lastUser) && !(google && hasGoogleTool(tools, "url_context")))
	add("tool_followup", FollowUpRequest(request))
	add("tool_history", toolHistory(request.Contents))
	return flags
}

// requestFlagOrder 为请求形态标志的顺序（与 RequestFlags 相同）；末尾是自动打开内置工具在 Generate 里补的 11 个（docs/auto-tools.md 7.3，经
// InterruptRecord.addFlag 补上，RequestFlags 本身不返回它们）：auto_search、auto_url、auto_code 为提前打开，regen_* 为兜底打开，want_* 为模型想调但没打开，
// auto_used 为自动工具确实用上了，auto_off 为本请求因上游报错停用了自动工具
var requestFlagOrder = []string{"functions", "required", "google", "schema", "long", "full", "wrap", "no_tools", "ask_search", "ask_url",
	"tool_followup", "tool_history",
	"auto_search", "auto_url", "auto_code", "regen_search", "regen_url", "regen_code", "want_search", "want_url", "want_code", "auto_used", "auto_off"}

// insertRequestFlag 按 requestFlagOrder 的顺序把 flag 插进逗号分隔的标志（已有时原样返回、changed 为假）
func insertRequestFlag(flags string, flag string) (string, bool) {
	var items []string
	if flags != "" {
		items = strings.Split(flags, ",")
	}
	if slices.Contains(items, flag) {
		return flags, false
	}
	rank := slices.Index(requestFlagOrder, flag)
	position := len(items)
	for index, item := range items {
		if order := slices.Index(requestFlagOrder, item); rank >= 0 && order > rank {
			position = index
			break
		}
	}
	items = slices.Insert(items, position, flag)
	return strings.Join(items, ","), true
}

// askSearch 判断文字里有联网、搜索类词语
func askSearch(text string) bool {
	if text == "" {
		return false
	}
	for _, word := range askSearchWords {
		if strings.Contains(text, word) {
			return true
		}
	}
	return askSearchPattern.MatchString(text)
}

// lastUserText 返回最后一条用户消息里的文字（不含思考），各段以换行连接；没有用户消息时为空串
func lastUserText(contents []Content) string {
	for index := len(contents) - 1; index >= 0; index-- {
		if contents[index].Role == RoleUser {
			return contentText(contents[index])
		}
	}
	return ""
}

// hasGoogleTool 判断请求带了名为 name 的 Google 内置工具
func hasGoogleTool(tools Tools, name string) bool {
	for _, tool := range tools.Google {
		if tool == name {
			return true
		}
	}
	return false
}

// ToolFollowUp 判断请求是不是工具续调（客户端把函数结果送回来接着生成）：从最后一条内容往前看，先遇到函数结果、还没有遇到模型消息。
// 只看最后一条会漏：从结果里取出的图片、末尾的系统消息、客户端接在结果后面的文字都单独成一条用户消息，排在结果之后。结果之后又有模型消息的不算，
// 包括客户端预填充、协议层在末尾补了请模型接着写的用户消息的。contents 为协议层整理后的历史：调用被客户端裁掉的结果已改写成文字说明，
// 不再是函数结果（tool_history 同样不算它）
func ToolFollowUp(contents []Content) bool {
	for _, content := range slices.Backward(contents) {
		if content.Role == RoleAssistant {
			return false
		}
		if slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			return true
		}
	}
	return false
}

// FollowUpRequest 判断请求是不是工具续调：最后一段是函数结果（ToolFollowUp），改写历史之前已经认出（request.ToolFollowUpHint），或者是用文字协议
// 调工具的客户端送回的结果（TextToolFollowUp）。请求标志 tool_followup 与首个事件之前的等待（app 包 pool_wait.go）都用它
func FollowUpRequest(request GenerateRequest) bool {
	return request.ToolFollowUpHint || ToolFollowUp(request.Contents) || TextToolFollowUp(request.Contents)
}

// textToolNamePattern 匹配 Cline、Roo Code、Kilo Code 一类客户端（XML 文字协议）送回工具结果的开头的工具名：“[read_file for 'a.go'] Result:”，
// 没有参数的写成“[attempt_completion] Result:”。工具名之后的说明各家各版本写法不同（“[read_file for 5 files]”、“[apply_diff for 'a.go' and 2 more
// files]”、“[switch_mode to 'code' because: …]”、“[new_task in Code mode: '…']”，Roo Code 单个文件的 read_file 还带一句提示，参数原样引用、可以有
// 方括号与换行、可以很长），只要求以“] Result:”结束（见 textToolResultName）。第一个分组为工具名，最长 128 个字符（远小于 textToolHeaderMax：
// textToolResultName 按它切开头，工具名更长时切片越界）
var textToolNamePattern = regexp.MustCompile(`^\[([A-Za-z_][A-Za-z0-9_-]{0,127})[\] ]`)

// textToolHeaderMax 为开头与结果正文在同一段文字里时，“[…] Result:”最晚在第几个字节结束；这几个客户端把开头单独放一段，那时不限长
const textToolHeaderMax = 64 << 10

// textToolFeedbackLead 为用户反馈说明里“<feedback>”最晚出现的位置：Cline 的“The user provided the following feedback:\n<feedback>”、
// “The user denied this operation and provided the following feedback:\n<feedback>”一类说明都很短
const textToolFeedbackLead = 256

// skipToolFeedback 去掉开头的用户反馈：Cline 批准时用户另写了话（以及新版里拒绝时）先送反馈说明“…<feedback>…</feedback>”，工具结果的开头
// 排在它后面（单独一段，或者与它连在同一段里），skipped 为去掉了。已经以“[工具名”开头的不动：Roo Code、Kilo Code 与旧版 Cline 先送开头，
// 拒绝或批准时的反馈、attempt_completion 的反馈写在结果里，合成一段时“<feedback>”就在开头之后不远
func skipToolFeedback(text string) (rest string, skipped bool) {
	if textToolNamePattern.MatchString(text) {
		return text, false
	}
	open := strings.Index(text[:min(len(text), textToolFeedbackLead)], "<feedback>")
	if open < 0 {
		return text, false
	}
	end := strings.Index(text[open:], "</feedback>")
	if end < 0 {
		return text, false
	}
	return strings.TrimSpace(text[open+end+len("</feedback>"):]), true
}

// textToolResultName 返回一条用户内容开头工具结果的工具名（见 textToolNamePattern），不是这种开头时为空串：看第一段非空的正文，单独一段、以
// “] Result:”结束的不限长，与结果连在一起的要在开头 textToolHeaderMax 字节之内有“] Result:”。开头是用户反馈时（见 skipToolFeedback）看反馈之后
// 第一段以“[工具名”开头的：Cline 把用户另附的图片、文件（“Files attached by the user:”）排在反馈与开头之间。反馈、文件与开头合成一段时认不出
func textToolResultName(content Content) string {
	var first string
	feedback := false
	for _, part := range content.Parts {
		text := strings.TrimSpace(part.Text)
		if text == "" || part.Thought {
			continue
		}
		if feedback {
			// 反馈之后的一段本身又带着反馈的（与开头连在一起）同样去掉
			if rest, _ := skipToolFeedback(text); textToolNamePattern.MatchString(rest) {
				first = rest
				break
			}
			continue
		}
		rest, skipped := skipToolFeedback(text)
		if !skipped || textToolNamePattern.MatchString(rest) {
			first = rest
			break
		}
		feedback = true
	}
	match := textToolNamePattern.FindStringSubmatch(first)
	switch {
	case match == nil:
		return ""
	case strings.HasSuffix(first, "] Result:"), strings.Contains(first[1+len(match[1]):min(len(first), textToolHeaderMax)], "] Result:"):
		return match[1]
	}
	return ""
}

// textToolNoUseText 为同一类客户端在模型没有调用工具时送回的提醒（照原文，只认开头）
const textToolNoUseText = "[ERROR] You did not use a tool in your previous response!"

// TextToolFollowUp 判断请求是用文字协议调工具的客户端送回的工具结果：模型把调用写成正文里的 XML 标签，客户端执行之后把结果作为普通用户消息送回，
// 历史里没有函数调用与结果，ToolFollowUp 看不出来。只认两种写法，并要求最后一条模型消息里有对应的调用（防误认靠这个：模型回复里恰好有不带属性、
// 名字相同的普通标签，如 <main>、<p>，用户又以“[main] … ] Result:”一类开头时仍会认作续调，只影响这一次排队的先后）：
//   - Cline、Roo Code、Kilo Code：模型消息之后第一段用户文字（开头的用户反馈不算）以“[工具名 …] Result:”开头（见 textToolResultName），
//     模型消息里有完整的开始标签 <工具名>；
//     客户端自己的提问工具（ask_followup_question、plan_mode_respond、attempt_completion 的反馈）送回的是用户的回答，同样算，与原生函数调用时相同；
//     或者是客户端在模型没有调用工具时送回的“[ERROR] You did not use a tool in your previous response!”（照样是这条工具链的下一步）
//   - Cherry Studio 一类按提示词调工具的写法：模型消息里有 <tool_use>，之后的用户文字里有 <tool_use_result>
func TextToolFollowUp(contents []Content) bool {
	model := -1
	for index := len(contents) - 1; index >= 0; index-- {
		if contents[index].Role == RoleAssistant {
			model = index
			break
		}
	}
	if model < 0 {
		return false
	}
	reply := contentText(contents[model])
	for _, content := range contents[model+1:] {
		if content.Role != RoleUser {
			continue
		}
		text := strings.TrimLeft(contentText(content), " \t\r\n")
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, textToolNoUseText) {
			return true
		}
		if name := textToolResultName(content); name != "" {
			// 要求完整的开始标签：这几个客户端的调用标签不带属性，只比前缀会把 <testcase、<input 一类的普通标签当成调用
			return strings.Contains(reply, "<"+name+">")
		}
		return strings.Contains(reply, "<tool_use>") && strings.Contains(text, "<tool_use_result>")
	}
	return false
}

// contentText 返回一条内容里的正文（不含思考），各段以换行连接
func contentText(content Content) string {
	var texts []string
	for _, part := range content.Parts {
		if part.Text != "" && !part.Thought {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// toolHistory 判断对话历史里有函数调用或函数结果
func toolHistory(contents []Content) bool {
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil || part.FunctionResult != nil {
				return true
			}
		}
	}
	return false
}

package aistudio

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 抗截断的结束标记（第二层，docs/anti-truncation.md 3.5）：请模型在整条回复写完后单独一行写 [[END]]，网关在每一轮的输出里把结尾的标记删掉。
// 上游给出 stop 却缺标记时发一轮标记核对（判定表第 2 行，见 rescue.go），用来认出“看似写完、其实没写完”的回复。
//
// 哪些请求加（见 endMarkerSkipReason）：本次经 Playground 或 Build 发送（第 4 步起 Build 也挂续写循环与过滤器）、建出了允许续写的计划（不是结构化
// 输出的“只体面结束”计划）、不是必须调用或指定函数、救援轮数（ANTI_TRUNCATION_MAX_ROUNDS）不为 0 的 long- 请求。官网续写计划（能力码 91）同样从第一段
// 起加（docs/anti-truncation.md 1.1 第 12 条），之后各段带着相同的注入，不在中途改系统指令。删标记的过滤器只挂在续写循环里，所以模型经
// Interaction 通道生成、建不出计划（目录没有单轮上限、图片、语音、转写、非文本输出）时请求体里一律没有标记规则。第 3 步起不能包裹、关了包裹或
// 包裹降级的 full- 也走同一注入与过滤：注入按 endMarkerWanted 判断范围，过滤器按每一轮实际发出的请求（GenerateRequest.endMarker）挂，包裹降级时
// 从下一轮起加。Build 上的 full- 自第 4 步 at4b 起与 Playground 一样能包裹就包裹（见 wrap.go 的 wrapEligible），不能包裹的照常加标记。
//
// 注入（withEndMarker）：
//   - 系统指令：Playground 与 Build 编码时在系统指令末尾另起一段追加 endMarkerInstruction（没有系统指令时新建），接在 3.14.1 的工具说明之前。不改
//     GenerateRequest.System 本身：工具约束加强一级的重新生成按客户端的系统指令重写工具要求（toolGuard.apply），直接改 System 会把规则丢掉；
//     请求标志、联网判断照旧按客户端的系统指令。reportSentInput 与停止序列的计数按加了规则的系统指令
//   - 历史补标记：历史里每一条以正文结尾的模型消息末尾追加一个新的正文 part "\n[[END]]"，不改原来的 part、不动思考签名（末尾只带签名的 part
//     跳过不看，见 endsWithText）；以函数调用、思考或其他内容结尾的不补；历史以模型轮结尾（客户端预填充或“继续”，含协议层已为它补了
//     PrefillContinuationPrompt 的）时最后这一条不补
//
// 识别（matchMarker，不分大小写）：两个 [ 或 ［、可选空格、END、可选空格、两个 ] 或 ］；Markdown 转义写法 \[\[END\]\]；外面可以包一层 **、__
// 或反引号；后面可以跟一个 . 或 。。
//
// 删除（endMarkerFilter，每轮一个）：只在结尾删——标记（连同包裹符号与句点）独占一行、之后到本轮结束只剩空白时整段删掉，连同它前面紧挨着的空白；
// 结尾是“栅栏内只有标记”的代码块时连同空栅栏一起删，标记是最后一个代码块的最后一行、后面只有闭合栅栏与空白时只删标记那一行；例外 3：本轮以
// 完成帧 stop 结束、结尾是没闭合的代码块里独占一行的标记、之后只剩空白时同样按结尾删（连同前面紧挨着的空白，代码块仍没闭合；流式时它一直扣在
// 过滤器里，还没交出），每请求最多写一行“结束标记写在没闭合的代码块里，已按结尾删除”，函数调用、代码执行或媒体之前（cut）不适用。出现在正文中间、
// 不独占一行、或在代码栅栏内（上面三种例外除外）一律原样放行，每请求最多写一行“正文中间出现结束标记，原样保留”。流式只扣住可能是标记开头的
// 几个字节连同前后的空白，来了不能接成标记的内容就放行。代码栅栏的开闭跨轮接上：每轮开始时从本条回复已有的正文（客户端预填充与之前各轮放行的
// 正文）算出仍打开的栅栏，行首状态每轮重新算；本轮还没放行过正文、整轮只是空白与一个标记时不论栅栏状态都按结尾删（核对轮只回了标记）。
// 函数调用、代码执行或媒体之前扣住的完整结尾序列删掉（模型照规则在调用之前写了标记）；本轮不是以完成帧 stop 结束（断流、出错、写到单轮上限）时
// 结尾写到一半的标记（独占一行，两个左括号之后已写到 END 的开头）丢掉，不交出也不写进下一轮的模型轮。
// 思考事件用同一个识别器只删标记字面量，不做判定（markerScanner）。
// 过滤在续写各轮的接缝处理之后（看到的正是客户端收到的正文）、Generate 的停止序列匹配之前；用量照上游（标记的 token 照常计入），回复指纹与重复回复检测按删掉标记后的正文算

const (
	// endMarkerText 为结束标记
	endMarkerText = "[[END]]"
	// endMarkerInstruction 为加在系统指令末尾的标记规则（docs/anti-truncation.md 3.5.1 原文，中英双语：长篇中文预设容易把单独的英文规则淹没）
	endMarkerInstruction = "Completion marker: when your entire reply is finished, end it with [[END]] on its own line as the very last text. " +
		"Write it exactly once and only after the whole reply is complete — never in your thinking, inside code, or in the middle of the reply. " +
		"It is removed automatically and the user never sees it.\n" +
		"结束标记：整条回复全部写完后，在最后单独一行写 [[END]]，作为回复的最后一段文字；只写一次，只在整条回复写完之后写，不要写在思考里、" +
		"代码块里或回复中间。它会被自动删除，用户看不到。"
	// endMarkerHistoryPart 为历史里以正文结尾的模型消息末尾追加的正文 part
	endMarkerHistoryPart = "\n" + endMarkerText
	// endMarkerContinuationSentence 为加了标记时接在续写提示（ContinuationPrompt）后面的一句（docs/anti-truncation.md 3.8.2）
	endMarkerContinuationSentence = "When the whole reply is finished, end it with [[END]] on its own line."
	// endMarkerMaxSpaces 为标记括号内每一侧最多认的空格数
	endMarkerMaxSpaces = 4
	// endMarkerMaxInfo 为“栅栏内只有标记”的代码块开头栅栏行的信息串最多字节数
	endMarkerMaxInfo = 64
)

// 结束标记写进请求日志的说明（docs/anti-truncation.md 3.17 第 1、2、9、23 条与第 6 条的“核对后仍缺标记”；第 23 条 endMarkerFencedEndInfo 为
// 没闭合的代码块里独占一行的标记在本轮以 stop 结束时按结尾删掉，3.5.2 例外 3，见 endMarkerFilter.settle）
const (
	endMarkerAddedInfo     = "抗截断 | 已加结束标记 [[END]] | 历史补标记=%d 条"
	endMarkerSkippedInfo   = "抗截断 | 不加结束标记："
	endMarkerMiddleInfo    = "抗截断 | 正文中间出现结束标记，原样保留"
	endMarkerFencedEndInfo = "抗截断 | 结束标记写在没闭合的代码块里，已按结尾删除"
	markerStillMissingStop = "核对后仍缺标记"
	// markerAfterMalformedStop 为本请求出现过 MALFORMED_RESPONSE、缺标记也不核对时写进轮末进度的原因
	markerAfterMalformedStop = "缺结束标记，malformed_response 之后不核对"
	// endMarkerNoRoundsSkip 为救援轮数配成 0 时不加结束标记的原因（写在“抗截断 | 不加结束标记：”之后）
	endMarkerNoRoundsSkip = "ANTI_TRUNCATION_MAX_ROUNDS=0（不发核对轮）"
)

// endMarkerWanted 判断请求在加结束标记的范围内：long- 请求与 full- 请求（能包裹的 full- 不加，见 endMarkerSkipReason；不能包裹、关了包裹的
// full- 照常加，包裹降级的从下一轮起加）；抗截断关闭的 long- 请求不加（见 legacy_long.go）。跳过的形态照 endMarkerSkipReason
func endMarkerWanted(request GenerateRequest) bool {
	return (request.LongOutput || request.FullOutput) && !legacyLongRequest(request)
}

// endMarkerSkipReason 判断这次发送加不加结束标记（docs/anti-truncation.md 3.5.1）：wanted 为请求在范围内；reason 为范围内不加的原因（为空即加）。
// plan 为这次发送建出的续写计划（建不出时为 nil，planSkip 为计划给出的原因）；interaction 为模型经 Interaction 通道生成。第 4 步起 Build 与
// Playground 一样挂续写计划、删标记的过滤器与核对轮，注入条件从“不经 Build、不经 Interaction”放宽为“不经 Interaction”。救援轮数配成 0
// （ANTI_TRUNCATION_MAX_ROUNDS=0）时不加：缺标记时的核对轮发不出，与结构化输出的“只体面结束”计划一样不加（以完成帧 stop 结束即照上游结束）
func endMarkerSkipReason(request GenerateRequest, plan *longOutputPlan, planSkip string, interaction bool) (reason string, wanted bool) {
	if !endMarkerWanted(request) {
		return "", false
	}
	switch {
	case interaction:
		return "模型经 Interaction 通道生成", true
	case plan == nil:
		return "建不出续写计划（" + planSkip + "）", true
	case request.wrap != nil:
		// 包裹时 more 就是结束记号（docs/anti-truncation.md 3.6.1）；降级之后从下一轮起另加（见 wrap.go 的 degrade）
		return "本请求用工具包裹", true
	case request.Tools.ToolConfig.Mode == "required":
		return "必须调用或指定函数", true
	case plan.structured:
		return "结构化输出", true
	case noRescueRounds(request):
		// 标记只用来在缺标记时发核对轮，核对轮占救援轮数：轮数为 0 时发不出，加了标记反而把漏写标记的完整回复按“救援轮数已用完”标成没写完
		return endMarkerNoRoundsSkip, true
	}
	return "", true
}

// noRescueRounds 判断请求配成不发救援轮（ANTI_TRUNCATION_MAX_ROUNDS=0）。没有抗截断参数时按默认轮数（见 newRescueRun）
func noRescueRounds(request GenerateRequest) bool {
	return request.AntiTruncation != nil && request.AntiTruncation.MaxRounds <= 0
}

// applyEndMarker 按 endMarkerSkipReason 给这次发送加上结束标记（加了时写“已加结束标记”，范围内不加时写原因；同一句每请求最多一行，记在请求的
// 同因护栏上，换号与改用其他模型的各次尝试共用）。范围外的请求原样返回、不写日志
func applyEndMarker(
	ctx context.Context, request GenerateRequest, plan *longOutputPlan, planSkip string, interaction bool, same *SameCauseGuard,
) GenerateRequest {
	reason, wanted := endMarkerSkipReason(request, plan, planSkip, interaction)
	if !wanted {
		return request
	}
	if reason != "" {
		noteEndMarker(ctx, same, endMarkerSkippedInfo+reason)
		return request
	}
	request, marked := withEndMarker(request)
	noteEndMarker(ctx, same, fmt.Sprintf(endMarkerAddedInfo, marked))
	return request
}

// noteEndMarker 写一行结束标记的请求日志（INFO）：同一句每请求最多一行
func noteEndMarker(ctx context.Context, same *SameCauseGuard, line string) {
	if same.noteOnce(line) {
		ReportRequestInfo(ctx, line)
	}
}

// withEndMarker 给请求加上结束标记规则并给历史补标记，返回加好的请求与补了标记的模型消息条数。不改传入请求的对话切片
func withEndMarker(request GenerateRequest) (GenerateRequest, int) {
	request.endMarker = true
	skip := prefillMessageIndex(request.Contents)
	var contents []Content
	marked := 0
	for index, content := range request.Contents {
		if index == skip || content.Role != RoleAssistant || !endsWithText(content.Parts) {
			continue
		}
		if contents == nil {
			contents = slices.Clone(request.Contents)
		}
		parts := make([]Part, 0, len(content.Parts)+1)
		parts = append(parts, content.Parts...)
		content.Parts = append(parts, Part{Text: endMarkerHistoryPart})
		contents[index] = content
		marked++
	}
	if contents != nil {
		request.Contents = contents
	}
	return request, marked
}

// prefillMessageIndex 返回客户端预填充（或“继续”）的那条模型消息的位置，没有时为 -1：历史以模型轮结尾时为最后一条；协议层已为它在末尾补了
// PrefillContinuationPrompt（不能原生预填充的模型，或原生预填充被拒后改回补用户消息）时为倒数第二条
func prefillMessageIndex(contents []Content) int {
	count := len(contents)
	switch {
	case count == 0:
		return -1
	case contents[count-1].Role == RoleAssistant:
		return count - 1
	case count >= 2 && contents[count-2].Role == RoleAssistant && len(contents[count-1].Parts) == 1 &&
		contents[count-1].Role == RoleUser && contents[count-1].Parts[0].Text == PrefillContinuationPrompt:
		return count - 2
	}
	return -1
}

// endsWithText 判断模型消息以正文结尾：跳过末尾只带思考签名的 part 之后，最后一个 part 是非空的正文，不是思考，也不带函数调用、媒体、
// 代码执行等其他内容。Anthropic 客户端回传的历史里，正文块之后的 redacted_thinking 转成只带签名的 part（api 层 decodeAnthropicContent）
func endsWithText(parts []Part) bool {
	last := len(parts) - 1
	for last >= 0 && signatureOnly(parts[last]) {
		last--
	}
	if last < 0 {
		return false
	}
	part := parts[last]
	return part.Text != "" && !part.Thought && contentFree(part)
}

// signatureOnly 判断 part 只带思考签名：没有正文与其他内容，也不是思考
func signatureOnly(part Part) bool {
	return part.ThoughtSignature != "" && part.Text == "" && !part.Thought && contentFree(part)
}

// contentFree 判断 part 不带函数调用、媒体、代码执行等正文以外的内容
func contentFree(part Part) bool {
	return part.InlineData == nil && part.ExternalMedia == nil && part.File == nil && part.FunctionCall == nil && part.FunctionResult == nil &&
		part.ExecutableCode == nil && part.CodeExecutionResult == nil && part.SpeechMetadata == nil
}

// joinEndMarker 在系统指令末尾另起一段追加标记规则（没有系统指令时就是规则本身）
func joinEndMarker(system string) string {
	if system == "" {
		return endMarkerInstruction
	}
	return system + "\n\n" + endMarkerInstruction
}

// systemWithEndMarker 返回这次发送实际带的系统指令（加了结束标记时末尾带规则；不含抗截断的工具说明）：reportSentInput 与停止序列的计数按它
func systemWithEndMarker(request GenerateRequest) string {
	if request.endMarker {
		return joinEndMarker(request.System)
	}
	return request.System
}

// continuationPrompt 返回续写轮补在最后的用户消息：加了结束标记时 ContinuationPrompt 后面接一句写完时单独一行写 [[END]]，否则逐字节不变
func continuationPrompt(request GenerateRequest) string {
	if request.endMarker {
		return ContinuationPrompt + " " + endMarkerContinuationSentence
	}
	return ContinuationPrompt
}

// blockedContinuationPrompt 返回拦截救援阶梯第 rung 级（2–4，docs/anti-truncation.md 3.14.6）补在最后的用户消息：BlockedContinuationPrompts[rung-2]，
// 加了结束标记时后面接同一句写完时单独一行写 [[END]]（与 continuationPrompt 相同）
func blockedContinuationPrompt(request GenerateRequest, rung int) string {
	prompt := BlockedContinuationPrompts[min(max(rung, 2), 4)-2]
	if request.endMarker {
		return prompt + " " + endMarkerContinuationSentence
	}
	return prompt
}

// markerSpaces 为标记括号内可选的空格写法
var markerSpaces = []string{" ", "\t", "\u3000"}

// markerWrappers 为标记外面可以包的一层（前后同一种）
var markerWrappers = []string{"**", "__", "`"}

// markerPeriods 为标记后面可以跟的句点
var markerPeriods = []string{".", "。"}

// markerToken 在 s 开头匹配 alternatives 中的一种（fold 为 ASCII 字母不分大小写）：n 为匹配的字节数，没有匹配时为 -1；more 为 s 整个是某一种
// 写法的前缀（还要更多输入才能判断）
func markerToken(s string, alternatives []string, fold bool) (n int, more bool) {
	for _, alternative := range alternatives {
		switch {
		case len(s) >= len(alternative) && markerEqual(s[:len(alternative)], alternative, fold):
			return len(alternative), false
		case len(s) < len(alternative) && markerEqual(s, alternative[:len(s)], fold):
			more = true
		}
	}
	return -1, more
}

// markerEqual 比较两个等长的字节串（fold 为 ASCII 字母不分大小写）
func markerEqual(a, b string, fold bool) bool {
	if !fold {
		return a == b
	}
	if len(a) != len(b) {
		return false
	}
	for index := 0; index < len(a); index++ {
		x, y := a[index], b[index]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// matchMarkerCore 在 s 开头匹配标记本体（不含包裹与句点）：两个 [ 或 ［、可选空格、END、可选空格、两个 ] 或 ］，或 Markdown 转义写法
// \[\[END\]\]（括号内同样可以有空格）。返回值同 markerToken；本体以闭合括号结束，完整匹配时不会再延长
func matchMarkerCore(s string, final bool) (int, bool) {
	more := false
	for _, form := range [][2][]string{{{"[", "［"}, {"]", "］"}}, {{`\[`}, {`\]`}}} {
		n, need := matchMarkerForm(s, form[0], form[1])
		if n > 0 {
			return n, false
		}
		more = more || need && !final
	}
	return -1, more
}

// matchMarkerForm 按一种括号写法匹配标记本体
func matchMarkerForm(s string, open, close []string) (int, bool) {
	position := 0
	step := func(alternatives []string, fold bool) (bool, bool) {
		n, more := markerToken(s[position:], alternatives, fold)
		if n < 0 {
			return false, more
		}
		position += n
		return true, false
	}
	spaces := func() bool {
		for range endMarkerMaxSpaces {
			n, more := markerToken(s[position:], markerSpaces, false)
			if more {
				return true
			}
			if n < 0 {
				return false
			}
			position += n
		}
		return false
	}
	for _, alternatives := range [][]string{open, open} {
		if ok, more := step(alternatives, false); !ok {
			return -1, more
		}
	}
	if spaces() {
		return -1, true
	}
	if ok, more := step([]string{"END"}, true); !ok {
		return -1, more
	}
	if spaces() {
		return -1, true
	}
	for _, alternatives := range [][]string{close, close} {
		if ok, more := step(alternatives, false); !ok {
			return -1, more
		}
	}
	return position, false
}

// matchMarker 在 s 开头匹配一个结束标记（含外层包裹与后面的句点），返回最长的匹配字节数（没有时为 -1）与 more：s 整个是某个标记的前缀、或已经
// 匹配完整但后面还可能接上句点或闭合包裹（final 为假时；final 为真表示 s 之后不会再有输入，more 恒为假）
func matchMarker(s string, final bool) (int, bool) {
	best, more := -1, false
	for _, wrapper := range markerWrappers {
		switch {
		case strings.HasPrefix(s, wrapper):
			n, need := matchWrappedMarker(s, wrapper, final)
			best, more = max(best, n), more || need
		case len(s) < len(wrapper) && strings.HasPrefix(wrapper, s):
			more = more || !final
		}
	}
	core, need := matchMarkerCore(s, final)
	more = more || need
	if core > 0 {
		n, need := markerPeriod(s, core, final)
		best, more = max(best, n), more || need
	}
	return best, more
}

// matchWrappedMarker 匹配外面包了一层 wrapper 的标记（前后同一种），后面可以跟句点
func matchWrappedMarker(s string, wrapper string, final bool) (int, bool) {
	core, more := matchMarkerCore(s[len(wrapper):], final)
	if core < 0 {
		return -1, more
	}
	position := len(wrapper) + core
	n, need := markerToken(s[position:], []string{wrapper}, false)
	if n < 0 {
		return -1, need && !final
	}
	return markerPeriod(s, position+n, final)
}

// markerPeriod 在 s[position:] 开头认一个可选的句点，返回连同句点的匹配长度与是否还可能接上句点
func markerPeriod(s string, position int, final bool) (int, bool) {
	n, more := markerToken(s[position:], markerPeriods, false)
	if n > 0 {
		return position + n, false
	}
	if position == len(s) {
		more = true
	}
	return position, more && !final
}

// markerStart 判断字节可能是标记（含包裹）的第一个字节
func markerStart(value byte) bool {
	switch value {
	case '[', '\\', '*', '_', '`', 0xEF: // 0xEF 为全角 ［ 的第一个字节
		return true
	}
	return false
}

// nextMarkerStart 按字节返回 s 里下一个可能是标记开头的位置，没有时为 -1（全角括号的第一个字节 0xEF 不会出现在多字节字符的中间，
// 不完整的全角字符因此也能留到下一段再判断）
func nextMarkerStart(s string) int {
	for index := 0; index < len(s); index++ {
		if markerStart(s[index]) {
			return index
		}
	}
	return -1
}

// markerScanner 在流式文本里找结束标记字面量（不管位置）：remove 为删掉（思考事件），否则只记下出现过（放行的正文，“正文中间出现结束标记”）。
// 删掉时只扣住末尾可能是标记开头的几个字节
type markerScanner struct {
	remove bool
	// carry 为上一段末尾可能是标记开头的字节（删掉时还没交出；只记录时已经交出，只用于跨段匹配）
	carry string
	found bool
}

// write 处理一段文本，返回可以交出的部分
func (scanner *markerScanner) write(text string) string {
	return scanner.scan(text, false)
}

// flush 在这段文本结束时（之后不会再接上）处理扣住的字节，返回可以交出的部分
func (scanner *markerScanner) flush() string {
	return scanner.scan("", true)
}

func (scanner *markerScanner) scan(text string, final bool) string {
	buffer := scanner.carry + text
	scanner.carry = ""
	var out strings.Builder
	// keep 交出一段文字（只记录时不交出：调用方不读返回值）
	keep := func(part string) {
		if scanner.remove {
			out.WriteString(part)
		}
	}
	for position := 0; position < len(buffer); {
		next := nextMarkerStart(buffer[position:])
		if next < 0 {
			keep(buffer[position:])
			break
		}
		keep(buffer[position : position+next])
		position += next
		n, more := matchMarker(buffer[position:], final)
		switch {
		case more:
			scanner.carry = buffer[position:]
			return out.String()
		case n > 0:
			scanner.found = true
			position += n
		default:
			size := markerUnit(buffer[position:])
			keep(buffer[position : position+size])
			position += size
		}
	}
	return out.String()
}

// endContext 为判断结尾序列时 s 开头所在的位置
type endContext struct {
	// lineStart 为 s 开头位于行首（已放行的正文为空或以换行结尾）
	lineStart bool
	// fenceNow 为 s 开头所在的这一行适用的代码栅栏（打开它的那串 ``` 或 ~~~，不在栅栏内时为空）；fenceNext 为已放行的当前行结束之后的栅栏状态
	fenceNow, fenceNext string
}

// endSequence 判断 s 是不是“标记在结尾”的序列（docs/anti-truncation.md 3.5.2）：viable 为 s 是这种序列的前缀（final 为假时，再来更多输入
// 可能凑成或延长），complete 为 s 整个就是这种序列（本轮在这里结束时删掉），keep 为删掉时留下的文字（标记是最后一个代码块的最后一行时为闭合栅栏）。
// 序列由开头的空白（连同其中的换行）与标记行组成：标记行在栅栏外为“标记独占一行、之后只剩空白”或“栅栏内只有标记的代码块”，在栅栏内为
// “标记独占一行、之后只有闭合栅栏与空白”
func endSequence(ctx endContext, s string, final bool) (viable, complete bool, keep string) {
	index, newline, indent := 0, false, 0
	for index < len(s) {
		r, size := utf8.DecodeRuneInString(s[index:])
		if r == utf8.RuneError && size <= 1 {
			if !utf8.FullRuneInString(s[index:]) && !final {
				// 不完整的多字节字符（全角空格或全角括号的前几个字节）：等下一段
				return true, false, ""
			}
			break
		}
		if !unicode.IsSpace(r) {
			break
		}
		switch {
		case r == '\n':
			newline, indent = true, 0
		case r == ' ' && indent >= 0:
			indent++
		default:
			// 缩进里有空格以外的空白：不能作为代码栅栏
			indent = -1
		}
		index += size
	}
	if index == len(s) {
		// 只有空白：之后还可能接上换行与标记
		return !final, false, ""
	}
	fence := ctx.fenceNow
	switch {
	case newline:
		fence = ctx.fenceNext
	case !ctx.lineStart:
		return false, false, ""
	}
	line := s[index:]
	if fence == "" {
		lineViable, lineComplete := markerLineAtEnd(line, final)
		blockViable, blockComplete := markerOnlyBlock(line, indent, final)
		return lineViable || blockViable, lineComplete || blockComplete, ""
	}
	viable, complete, closing := markerBeforeClose(line, fence, final)
	if newline {
		closing = "\n" + closing
	}
	return viable, complete, closing
}

// markerLineAtEnd 判断 s（从一行的标记处开始）是“标记，之后只剩空白”
func markerLineAtEnd(s string, final bool) (bool, bool) {
	n, more := matchMarker(s, final)
	if n < 0 {
		return more, false
	}
	switch state := trailingSpace(s[n:], final); state {
	case spaceIncomplete:
		return true, false
	case spaceOnly:
		return true, true
	}
	return more, false
}

// 空白检查的结果
const (
	spaceOnly       = iota // 全是空白
	spaceOther             // 有空白以外的字符
	spaceIncomplete        // 末尾有不完整的多字节字符，要等下一段
)

// trailingSpace 判断 s 是否全是空白
func trailingSpace(s string, final bool) int {
	for index := 0; index < len(s); {
		r, size := utf8.DecodeRuneInString(s[index:])
		if r == utf8.RuneError && size <= 1 {
			if !utf8.FullRuneInString(s[index:]) && !final {
				return spaceIncomplete
			}
			return spaceOther
		}
		if !unicode.IsSpace(r) {
			return spaceOther
		}
		index += size
	}
	return spaceOnly
}

// lineCursor 按行读一段文字，供结尾序列的几种代码块写法逐行核对
type lineCursor struct {
	s     string
	index int
}

// atEnd 判断已读到末尾
func (cursor *lineCursor) atEnd() bool {
	return cursor.index >= len(cursor.s)
}

// horizontal 跳过行内空白，返回跳过的空格数（遇到空格以外的行内空白时为 -1）
func (cursor *lineCursor) horizontal() int {
	spaces := 0
	for cursor.index < len(cursor.s) {
		r, size := utf8.DecodeRuneInString(cursor.s[cursor.index:])
		if r == '\n' || !unicode.IsSpace(r) {
			break
		}
		if r == ' ' && spaces >= 0 {
			spaces++
		} else {
			spaces = -1
		}
		cursor.index += size
	}
	return spaces
}

// blankLines 跳过空行（只有行内空白的行），停在下一个非空行的缩进之后，返回那一行的缩进空格数（-1 为缩进里有别的空白）
func (cursor *lineCursor) blankLines() int {
	for {
		spaces := cursor.horizontal()
		if cursor.atEnd() || cursor.s[cursor.index] != '\n' {
			return spaces
		}
		cursor.index++
	}
}

// fenceRun 在当前位置读一串栅栏字符 char，返回个数
func (cursor *lineCursor) fenceRun(char byte) int {
	count := 0
	for cursor.index < len(cursor.s) && cursor.s[cursor.index] == char {
		cursor.index++
		count++
	}
	return count
}

// markerOnlyBlock 判断 s（从一行的开头、缩进之后开始，indent 为缩进空格数）是“栅栏内只有标记”的代码块，之后只剩空白
func markerOnlyBlock(s string, indent int, final bool) (bool, bool) {
	if indent < 0 || indent > 3 || s == "" || s[0] != '`' && s[0] != '~' {
		return false, false
	}
	cursor := &lineCursor{s: s}
	char := s[0]
	open := cursor.fenceRun(char)
	if cursor.atEnd() {
		return !final, false
	}
	if open < 3 {
		return false, false
	}
	// 开头栅栏行的信息串（反引号栅栏的信息串里不能有反引号）
	info := cursor.index
	for !cursor.atEnd() && cursor.s[cursor.index] != '\n' {
		if char == '`' && cursor.s[cursor.index] == '`' || cursor.index-info >= endMarkerMaxInfo {
			return false, false
		}
		cursor.index++
	}
	if cursor.atEnd() {
		return !final, false
	}
	cursor.index++
	cursor.blankLines()
	if cursor.atEnd() {
		return !final, false
	}
	viable, complete, _ := markerBeforeClose(s[cursor.index:], s[:open], final)
	return viable, complete
}

// markerBeforeClose 判断 s（从栅栏内一行的标记处开始）是“标记独占一行，之后只有闭合栅栏 fence 与空白”，closing 为闭合栅栏那一行（去掉行尾空白）
func markerBeforeClose(s string, fence string, final bool) (bool, bool, string) {
	n, more := matchMarker(s, final)
	if n < 0 {
		return more, false, ""
	}
	cursor := &lineCursor{s: s, index: n}
	cursor.horizontal()
	if cursor.atEnd() {
		return !final, false, ""
	}
	if cursor.s[cursor.index] != '\n' {
		// 后面还可能接上句点或闭合包裹（全角句号只到了前几个字节等），或是不完整的多字节空白：等下一段
		return more || !final && !utf8.FullRuneInString(cursor.s[cursor.index:]), false, ""
	}
	cursor.index++
	start := cursor.index
	indent := cursor.blankLines()
	if cursor.atEnd() {
		return !final, false, ""
	}
	if indent < 0 || indent > 3 {
		return false, false, ""
	}
	lineStart := strings.LastIndexByte(s[:cursor.index], '\n') + 1
	lineStart = max(lineStart, start)
	run := cursor.fenceRun(fence[0])
	if cursor.atEnd() {
		// 闭合栅栏读到一半：够长时已经是完整的闭合栅栏
		return !final || run >= len(fence), run >= len(fence), s[lineStart:cursor.index]
	}
	if run < len(fence) {
		return false, false, ""
	}
	closing := s[lineStart:cursor.index]
	switch trailingSpace(s[cursor.index:], final) {
	case spaceIncomplete:
		return true, false, closing
	case spaceOnly:
		return true, true, closing
	}
	return false, false, ""
}

// nextFence 返回 line 这一行结束之后的代码栅栏状态（fence 为这一行开始时的状态；接缝、尾部扣住与包裹的拼接共用这套规则：行首最多 3 个空格，
// ``` 或 ~~~ 开头的行打开栅栏，闭合栅栏与打开的同一种字符、不短于它、后面只有空白）
func nextFence(line string, fence string) string {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || !strings.HasPrefix(trimmed, "```") && !strings.HasPrefix(trimmed, "~~~") {
		return fence
	}
	marker := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
	switch {
	case fence == "":
		return marker
	case marker[0] == fence[0] && len(marker) >= len(fence) && strings.TrimSpace(trimmed[len(marker):]) == "":
		return ""
	}
	return fence
}

// openFence 返回 text 结束时仍打开的代码栅栏（打开它的那串 ``` 或 ~~~，没有时为空；最后一行没有换行也按完整的一行算，规则见 nextFence）
func openFence(text string) string {
	fence := ""
	for line := range strings.SplitSeq(text, "\n") {
		fence = nextFence(line, fence)
	}
	return fence
}

// prefillText 返回客户端预填充（或“继续”）的那条模型消息的正文（不含思考），没有时为空：本条回复接在它后面写
func prefillText(contents []Content) string {
	index := prefillMessageIndex(contents)
	if index < 0 {
		return ""
	}
	var text strings.Builder
	for _, part := range contents[index].Parts {
		if !part.Thought {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// endMarkerFilter 为一轮正文的结束标记过滤器：扣住可能是结尾序列的末尾（见 endSequence），本轮结束时仍是完整的结尾序列就删掉
type endMarkerFilter struct {
	// pending 为扣住的正文
	pending string
	// line 为已放行正文的当前行（还没遇到换行），fence 为已放行的完整各行之后的代码栅栏状态（一轮开始时接上本条回复之前的正文，
	// 见 newRoundMarker；行首状态每轮重新算，续写轮开头单独写的标记照样按行首判断）
	line  strings.Builder
	fence string
	// released 为本轮已放行过正文
	released bool
	// atEnd 为本轮结束时标记在结尾、已删掉；fencedEnd 为删掉的是没闭合的代码块里独占一行的标记（3.5.2 例外 3，代码块仍没闭合）
	atEnd, fencedEnd bool
	// scan 在放行的正文里找标记字面量（只用于“正文中间出现结束标记”的日志）
	scan markerScanner
}

// context 返回扣住的正文开头所在的位置
func (filter *endMarkerFilter) context() endContext {
	line := filter.line.String()
	return endContext{lineStart: line == "", fenceNow: filter.fence, fenceNext: nextFence(line, filter.fence)}
}

// release 放行一段正文，更新所在行与代码栅栏的状态
func (filter *endMarkerFilter) release(out *strings.Builder, text string) {
	if text == "" {
		return
	}
	filter.released = true
	out.WriteString(text)
	filter.scan.write(text)
	for {
		head, rest, found := strings.Cut(text, "\n")
		filter.line.WriteString(head)
		if !found {
			return
		}
		filter.fence = nextFence(filter.line.String(), filter.fence)
		filter.line.Reset()
		text = rest
	}
}

// markerUnit 返回 s 开头一个字符的字节数（不完整或无效的 UTF-8 按一个字节）
func markerUnit(s string) int {
	_, size := utf8.DecodeRuneInString(s)
	return max(size, 1)
}

// write 处理一段正文，返回可以放行的部分
func (filter *endMarkerFilter) write(text string) string {
	filter.pending += text
	var out strings.Builder
	for filter.pending != "" {
		if viable, _, _ := endSequence(filter.context(), filter.pending, false); viable {
			break
		}
		size := markerUnit(filter.pending)
		if r, _ := utf8.DecodeRuneInString(filter.pending); unicode.IsSpace(r) {
			// 一段空白之后的字符不可能接成标记或代码栅栏时，这段空白里任何位置开始都不是结尾序列：整段放行（免得逐字符重复核对）
			end := strings.IndexFunc(filter.pending, func(r rune) bool { return !unicode.IsSpace(r) })
			if end > 0 && !markerStart(filter.pending[end]) && filter.pending[end] != '~' {
				size = end
			}
		}
		filter.release(&out, filter.pending[:size])
		filter.pending = filter.pending[size:]
	}
	return out.String()
}

// releaseAll 放行扣住的全部正文（之后出现了别的内容，扣住的不再是结尾）
func (filter *endMarkerFilter) releaseAll() string {
	var out strings.Builder
	filter.release(&out, filter.pending)
	filter.pending = ""
	return out.String()
}

// flush 在本轮结束时处理扣住的正文（见 settle，roundEnd 为真）。broken 为本轮不是以完成帧 stop 结束（断流、出错、写到单轮上限等）：结尾写到
// 一半的标记丢掉（见 partialMarker），不交出、也不写进下一轮的模型轮，免得续写轮接着写出后半截、拼成客户端看得到的标记
func (filter *endMarkerFilter) flush(broken bool) string {
	out, atEnd := filter.settle(broken, true)
	filter.atEnd = atEnd
	filter.scan.flush()
	return out
}

// cut 在函数调用、代码执行或媒体到来时处理扣住的正文（见 settle，不是轮末）：模型照规则在调用之前把标记写成最后一段文字时删掉（这一轮有 T，
// 判定本来就不要求标记，不记结尾），否则放行。没闭合的代码块里的标记照样放行（3.5.2 例外 3 只用于轮末）
func (filter *endMarkerFilter) cut() string {
	out, _ := filter.settle(false, false)
	return out
}

// settle 处理扣住的正文（之后本轮没有正文了，或之后是别的内容），返回放行的正文与是否删掉了结尾的标记：完整的结尾序列删掉（标记是最后一个
// 代码块的最后一行时留下闭合栅栏）；本轮还没放行过正文、扣住的只是空白与一个标记时，不论接上的代码栅栏状态如何都删掉（上一段停在没闭合的
// 代码块里、核对轮只回了标记）；roundEnd（本轮在这里结束，不是 cut）且不是 broken 时，没闭合的代码块里独占一行、之后只剩空白的标记按结尾删
// （3.5.2 例外 3，记 fencedEnd；broken 时这样的标记已按写到一半的标记丢掉，见下面）；broken 时写到一半的标记丢掉；其余放行
func (filter *endMarkerFilter) settle(broken, roundEnd bool) (string, bool) {
	var out strings.Builder
	if !filter.released && onlyMarker(filter.pending) {
		filter.pending = ""
		return "", true
	}
	for filter.pending != "" {
		ctx := filter.context()
		if _, complete, keep := endSequence(ctx, filter.pending, true); complete {
			filter.pending = ""
			filter.release(&out, keep)
			return out.String(), true
		}
		if roundEnd && !broken && fencedMarkerAtEnd(ctx, filter.pending) {
			// 3.5.2 例外 3：本轮以完成帧 stop 结束，结尾是没闭合的代码块里独占一行的标记、之后只剩空白（流式时它一直扣在这里，还没交出）：按结尾删，
			// 连同前面紧挨着的空白；代码块仍没闭合
			filter.pending, filter.fencedEnd = "", true
			return out.String(), true
		}
		if viable, _, _ := endSequence(ctx, filter.pending, false); broken && viable &&
			partialMarker(strings.TrimLeftFunc(filter.pending, unicode.IsSpace)) {
			filter.pending = ""
			break
		}
		size := markerUnit(filter.pending)
		filter.release(&out, filter.pending[:size])
		filter.pending = filter.pending[size:]
	}
	return out.String(), false
}

// fencedMarkerAtEnd 判断 s（从扣住处开始）是“空白（可含换行）+ 位于打开的代码栅栏里、独占一行的标记 + 只剩空白”（3.5.2 例外 3）：开头的空白里
// 有换行时标记在下一行，按已放行的当前行结束之后的栅栏状态；没有换行时 s 开头要位于行首，按这一行的栅栏状态
func fencedMarkerAtEnd(ctx endContext, s string) bool {
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	fence := ctx.fenceNow
	switch {
	case strings.Contains(s[:len(s)-len(trimmed)], "\n"):
		fence = ctx.fenceNext
	case !ctx.lineStart:
		return false
	}
	_, complete := markerLineAtEnd(trimmed, true)
	return fence != "" && complete
}

// splitEndMarker 把 text 末尾独占一行的结束标记连同它前后的空白分出来：body 为前面的部分，trailer 为分出的部分（没有时 body 就是 text、
// trailer 为空）。续写各轮的接缝处理只比对本轮开头，比对时不看结尾的标记（见 seam.go）
func splitEndMarker(text string) (body, trailer string) {
	trimmed := strings.TrimRightFunc(text, unicode.IsSpace)
	start := strings.LastIndexByte(trimmed, '\n') + 1
	if !onlyMarker(trimmed[start:]) {
		return text, ""
	}
	body = strings.TrimRightFunc(trimmed[:start], unicode.IsSpace)
	return body, text[len(body):]
}

// onlyMarker 判断 s 去掉前后的空白之后正好是一个标记
func onlyMarker(s string) bool {
	s = strings.TrimFunc(s, unicode.IsSpace)
	n, _ := matchMarker(s, true)
	return n > 0 && n == len(s)
}

// partialMarker 判断 s（一行从标记处开始，已知是结尾序列的前缀）是写到一半的标记：外层包裹之后已有两个左括号，可选空格之后已写到 END 的开头
// （只有括号时可能是 wiki 链接、Markdown 链接等的开头，不算）
func partialMarker(s string) bool {
	for _, wrapper := range markerWrappers {
		if strings.HasPrefix(s, wrapper) {
			s = s[len(wrapper):]
			break
		}
	}
	for _, open := range [][]string{{"[", "［"}, {`\[`}} {
		rest, ok := s, true
		for range 2 {
			n, _ := markerToken(rest, open, false)
			if n < 0 {
				ok = false
				break
			}
			rest = rest[n:]
		}
		if rest = strings.TrimLeft(rest, " \t\u3000"); ok && rest != "" && (rest[0] == 'E' || rest[0] == 'e') {
			return true
		}
	}
	return false
}

// middle 判断放行的正文里出现过结束标记（正文中间、不独占一行或在代码栅栏内，原样保留）
func (filter *endMarkerFilter) middle() bool {
	return filter.scan.found
}

// roundMarker 为一轮输出的结束标记处理：正文经 endMarkerFilter，思考经 markerScanner 只删字面量。函数调用、代码执行、媒体到来时先放行扣住的
// 思考，扣住的正文是完整的结尾序列时删掉（模型照规则在调用之前写了标记），否则放行（标记不再在结尾）；思考到来时放行扣住的正文；独立签名到来时
// 先放行扣住的思考（签名标志着一个思考 part 结束）；来源与引用不打断
type roundMarker struct {
	text    endMarkerFilter
	thought markerScanner
	// textModel、thoughtModel 为扣住正文、思考的事件标明的模型（放行扣住的部分时沿用）
	textModel, thoughtModel string
	// thoughtSignature 为末尾被扣住的思考事件带的思考签名（签名属于这一段思考的结尾）：放出扣住的思考时挂在放出的思考事件上，协议层照常把它挂在
	// 同一个思考块上；扣住的部分删光（思考末尾正好是一个标记）时作为独立签名事件交出
	thoughtSignature string
}

// newRoundMarker 新建一轮的结束标记处理：fence 为这一轮开始时本条回复已有正文（客户端预填充与之前各轮放行的正文）结束时仍打开的代码栅栏
// （见 openFence），过滤器从这个状态接着跟踪
func newRoundMarker(fence string) *roundMarker {
	return &roundMarker{text: endMarkerFilter{fence: fence}, thought: markerScanner{remove: true}}
}

// forward 处理一个事件，放行的事件交给 deliver
func (marker *roundMarker) forward(event Event, deliver func(Event) error) error {
	switch event.Kind {
	case EventText:
		if err := marker.flushThought(deliver); err != nil {
			return err
		}
		marker.textModel = event.ProviderModel
		return marker.deliverPart(event, marker.text.write(event.Text), deliver)
	case EventReasoning:
		if err := marker.releaseText(deliver, marker.text.releaseAll()); err != nil {
			return err
		}
		if marker.thoughtSignature != "" {
			// 上一个思考事件带的签名标志着那个思考 part 结束，标记不会跨过它接上：先放出扣住的思考（连同签名）
			if err := marker.flushThought(deliver); err != nil {
				return err
			}
		}
		marker.thoughtModel = event.ProviderModel
		text := marker.thought.write(event.Text)
		if event.ThoughtSignature != "" && marker.thought.carry != "" {
			// 带签名的思考末尾被扣住（停在可能是标记开头的字节上，如思考摘要的 "**"）：签名暂存，放出扣住的部分时挂上，免得签名先于这段思考
			// 单独交出、协议层在签名处关掉思考块后剩下的几个字符另开一个没有签名的思考块；扣住的部分也不跨过签名与下一个思考事件接上
			marker.thoughtSignature = event.ThoughtSignature
			event.ThoughtSignature = ""
			if text == "" {
				return nil
			}
		}
		return marker.deliverPart(event, text, deliver)
	case EventThoughtSignature:
		// 签名标志着一个思考 part 结束，标记不会跨过它接上：先放出扣住的思考，免得协议层在签名处关掉思考块后，剩下的几个字符另开一个思考块。
		// 扣住的正文不动（协议层在正文块打开时暂存签名）
		if err := marker.flushThought(deliver); err != nil {
			return err
		}
		return deliver(event)
	case EventGrounding, EventCitation:
		return deliver(event)
	}
	if err := marker.flushThought(deliver); err != nil {
		return err
	}
	text := ""
	switch event.Kind {
	case EventToolCall, EventMedia, EventExecutableCode, EventCodeExecutionResult:
		text = marker.text.cut()
	default:
		text = marker.text.releaseAll()
	}
	if err := marker.releaseText(deliver, text); err != nil {
		return err
	}
	return deliver(event)
}

// deliverPart 交出正文或思考事件放行的部分；整个被扣住而事件带思考签名时，签名作为独立签名事件交出（不丢；思考事件末尾被扣住时签名改为暂存，
// 见 forward）
func (marker *roundMarker) deliverPart(event Event, text string, deliver func(Event) error) error {
	if text != "" {
		event.Text = text
		return deliver(event)
	}
	if event.ThoughtSignature != "" {
		return deliver(Event{Kind: EventThoughtSignature, ThoughtSignature: event.ThoughtSignature, ProviderModel: event.ProviderModel})
	}
	return nil
}

// releaseText 交出放行的扣住正文
func (marker *roundMarker) releaseText(deliver func(Event) error, text string) error {
	if text != "" {
		return deliver(Event{Kind: EventText, Text: text, ProviderModel: marker.textModel})
	}
	return nil
}

// flushThought 放行扣住的思考（之后不会再接上）：暂存的签名挂在放出的思考事件上，扣住的部分删光时作为独立签名事件交出
func (marker *roundMarker) flushThought(deliver func(Event) error) error {
	signature := marker.thoughtSignature
	marker.thoughtSignature = ""
	if text := marker.thought.flush(); text != "" {
		return deliver(Event{Kind: EventReasoning, Text: text, ThoughtSignature: signature, ProviderModel: marker.thoughtModel})
	}
	if signature != "" {
		return deliver(Event{Kind: EventThoughtSignature, ThoughtSignature: signature, ProviderModel: marker.thoughtModel})
	}
	return nil
}

// endSegment 在官网续写的一段带着续写凭证结束时放行扣住的全部思考与正文：同一次生成接着写，扣住的不是整条回复的结尾，不删标记；也不留给下一段的
// 过滤器，下一段发不出时已写的正文一个字都不少。标记正好被切在两段之间时因此会原样交给客户端，并多发一轮标记核对（要整条回复正好在这一段的上限
// 附近写完才会遇到）
func (marker *roundMarker) endSegment(deliver func(Event) error) error {
	if err := marker.flushThought(deliver); err != nil {
		return err
	}
	return marker.releaseText(deliver, marker.text.releaseAll())
}

// finish 在本轮结束时放行扣住的思考与正文（结尾的标记删掉；broken 为本轮不是以完成帧 stop 结束，写到一半的标记丢掉，见 endMarkerFilter.flush）
func (marker *roundMarker) finish(deliver func(Event) error, broken bool) error {
	if err := marker.flushThought(deliver); err != nil {
		return err
	}
	return marker.releaseText(deliver, marker.text.flush(broken))
}

package app

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 回复的结尾形态（抗截断第 1 步的观测，账本 tail 列与 request.finished 的 tail，见 docs/anti-truncation.md 3.17）。
// 在 forwardEvents 里与回复指纹一起算：只保留可见正文的末尾 2 KB 与栅栏行（```）的奇偶，不保存正文。取值：
//   - 空串：没有正文
//   - fence：代码块栅栏没有闭合
//   - tag：停在未闭合的标签里（最后一个 "<" 在最后一个 ">" 之后，或末尾 2 KB 内打开的自定义标签没有闭合；HTML 元素与自闭合标签不算）
//   - end：最后一个非空白字符是句末符号、右括号或右引号、*、~、>、—、反引号或 emoji
//   - open：其他（停在句中）
//
// 这个指标会偏高（以普通词结尾的诗句、列表项也算 open），用它决定任何事之前先按模型输出分布人工抽查

// replyTailWindow 为判断结尾形态时保留的可见正文末尾字节数
const replyTailWindow = 2 << 10

// replyTailEnders 为算作“写完”的结尾字符：句末符号、右括号与右引号、*、~、>、—、反引号
const replyTailEnders = "。！？!?…." + ")]}」』】》）\"'”’" + "*~>—`"

// replyTailTagPattern 匹配一个标签：开头的 / 表示结束标签，名称之后的 / 表示自闭合
var replyTailTagPattern = regexp.MustCompile(`<(/?)([A-Za-z][A-Za-z0-9_:.-]*)(?:\s[^<>]*?)?(/?)>`)

// replyTailInlineCode 匹配行内代码（反引号之间、不跨行）
var replyTailInlineCode = regexp.MustCompile("`[^`\n]*`")

// replyTailHTMLTags 为 HTML 元素名：只有它们以外的标签（自定义标签，如 <status>、<thinking>）才参与“没有闭合”的判断
var replyTailHTMLTags = func() map[string]bool {
	names := strings.Fields(`a abbr address area article aside audio b base bdi bdo blockquote body br button canvas caption center cite
code col colgroup data datalist dd del details dfn dialog div dl dt em embed fieldset figcaption figure font footer form h1 h2 h3 h4
h5 h6 head header hgroup hr html i iframe img input ins kbd label legend li link main map mark menu meta meter nav noscript object ol
optgroup option output p param picture pre progress q rp rt ruby s samp script search section select slot small source span strike
strong style sub summary sup table tbody td template textarea tfoot th thead time title tr track tt u ul var video wbr svg path g
circle rect line polyline polygon ellipse text math`)
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}()

// replyOutcome 为转发给下游的回复的观测：delivered 为已交给下游正文、思考或调用（见 deliversContent），bytes 为可见正文字节数，
// 其余用于结尾形态
type replyOutcome struct {
	delivered bool
	bytes     int64
	// window 为可见正文的末尾：超过 2 倍 replyTailWindow 时才丢掉前面的部分（免得每段正文都整段复制），判断时只看最后 replyTailWindow 字节
	window []byte
	// fenceOpen 为已经结束的各行里栅栏行的奇偶（奇数为代码块没有闭合）；line 为当前这一行去掉行首空白后的开头（最多 3 字节），
	// lineIndent 为当前这一行还在行首空白里
	fenceOpen  bool
	line       []byte
	lineIndent bool
}

// newReplyOutcome 创建一个空的观测
func newReplyOutcome() *replyOutcome {
	return &replyOutcome{lineIndent: true}
}

// write 记下一段可见正文
func (outcome *replyOutcome) write(text string) {
	if text == "" {
		return
	}
	outcome.bytes += int64(len(text))
	for index := 0; index < len(text); index++ {
		switch char := text[index]; {
		case char == '\n':
			if fenceLine(outcome.line) {
				outcome.fenceOpen = !outcome.fenceOpen
			}
			outcome.line, outcome.lineIndent = outcome.line[:0], true
		case outcome.lineIndent && (char == ' ' || char == '\t' || char == '\r'):
		default:
			outcome.lineIndent = false
			if len(outcome.line) < 3 {
				outcome.line = append(outcome.line, char)
			}
		}
	}
	outcome.window = append(outcome.window, text...)
	if len(outcome.window) > 2*replyTailWindow {
		outcome.window = append(outcome.window[:0], outcome.window[len(outcome.window)-replyTailWindow:]...)
	}
}

// tailWindow 返回可见正文的末尾（最多 replyTailWindow 字节，从字符边界开始），以及前面的正文是否已被丢掉（这时第一行可能不完整）
func (outcome *replyOutcome) tailWindow() (string, bool) {
	start := max(len(outcome.window)-replyTailWindow, 0)
	for start < len(outcome.window) && !utf8.RuneStart(outcome.window[start]) {
		start++
	}
	return string(outcome.window[start:]), int64(len(outcome.window)-start) < outcome.bytes
}

// fenceLine 判断一行（去掉行首空白后的开头）是代码块栅栏
func fenceLine(head []byte) bool {
	return len(head) >= 3 && string(head[:3]) == "```"
}

// tail 返回结尾形态
func (outcome *replyOutcome) tail() string {
	window, trimmed := outcome.tailWindow()
	text := strings.TrimRightFunc(window, unicode.IsSpace)
	if outcome.bytes == 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	open := outcome.fenceOpen != fenceLine(outcome.line)
	if open {
		return "fence"
	}
	if replyTailInTag(stripReplyCode(window, open, trimmed)) {
		return "tag"
	}
	if replyTailEnded(text) {
		return "end"
	}
	return "open"
}

// stripReplyCode 去掉末尾窗口里代码块的内容与行内代码（标签判断不看代码）。finalOpen 为整段回复结束时代码块是否没有闭合，
// trimmed 为窗口前面的正文已被丢掉（第一行可能不完整，不当作栅栏行）：窗口开头是否在代码块里由最终状态与窗口内栅栏行数的奇偶推出
func stripReplyCode(window string, finalOpen bool, trimmed bool) string {
	lines := strings.Split(window, "\n")
	fences := 0
	for index, line := range lines {
		if (index > 0 || !trimmed) && fenceLine([]byte(strings.TrimLeft(line, " \t\r"))) {
			fences++
		}
	}
	inCode := finalOpen != (fences%2 == 1)
	kept := make([]string, 0, len(lines))
	for index, line := range lines {
		if (index > 0 || !trimmed) && fenceLine([]byte(strings.TrimLeft(line, " \t\r"))) {
			inCode = !inCode
			continue
		}
		if !inCode {
			kept = append(kept, replyTailInlineCode.ReplaceAllString(line, ""))
		}
	}
	return strings.Join(kept, "\n")
}

// replyTailInTag 判断正文停在未闭合的标签里：最后一个开始标签的 "<"（后面跟字母、/ 或 !）在最后一个 ">" 之后；或打开的自定义标签
// 没有闭合（HTML 元素与自闭合标签不算）
func replyTailInTag(text string) bool {
	last := -1
	for index := len(text) - 1; index >= 0; index-- {
		if text[index] == '<' && index+1 < len(text) {
			if next := text[index+1]; next == '/' || next == '!' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z' {
				last = index
				break
			}
		}
	}
	if last >= 0 && last > strings.LastIndexByte(text, '>') {
		return true
	}
	var open []string
	for _, match := range replyTailTagPattern.FindAllStringSubmatch(text, -1) {
		name := strings.ToLower(match[2])
		if replyTailHTMLTags[name] || match[3] == "/" {
			continue
		}
		if match[1] == "" {
			open = append(open, name)
			continue
		}
		for index := len(open) - 1; index >= 0; index-- {
			if open[index] == name {
				open = open[:index]
				break
			}
		}
	}
	return len(open) > 0
}

// replyTailEnded 判断正文（已去掉末尾空白）以算作“写完”的字符结尾：句末符号、右括号与右引号、*、~、>、—、反引号或 emoji
// （末尾的变体选择符、零宽连接符、肤色修饰与键帽符号跳过，看前面的字符）
func replyTailEnded(text string) bool {
	for text != "" {
		last, size := utf8.DecodeLastRuneInString(text)
		if last == '️' || last == '‍' || last == '⃣' || last >= 0x1f3fb && last <= 0x1f3ff {
			text = text[:len(text)-size]
			continue
		}
		return strings.ContainsRune(replyTailEnders, last) || emojiRune(last)
	}
	return false
}

// emojiRune 判断字符是 emoji（符号类 So，或常见的 emoji 码段）
func emojiRune(r rune) bool {
	return unicode.Is(unicode.So, r) || r >= 0x1f000 && r <= 0x1faff || r >= 0x2600 && r <= 0x27bf
}

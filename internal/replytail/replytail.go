// Package replytail 判断回复可见正文的结尾形态（抗截断的观测：账本 tail、tail_kind 列与 request.finished 的同名字段，见
// docs/anti-truncation.md 3.17）。
//
// 叶子包，只依赖标准库：生成服务（internal/app 的 forwardEvents）用它，之后续写循环（internal/aistudio）也要用，而 aistudio 不能
// import app。只记类别，不保存正文。
//
// 两个口径并存：
//   - LegacyTail（账本 tail 列，v1，口径不变，不看预填充）：只保留末尾 2 KB 与栅栏行（```）的奇偶。空串为没有正文；fence 为代码块栅栏没有
//     闭合；tag 为停在未闭合的标签里（最后一个 "<" 在最后一个 ">" 之后，或末尾 2 KB 内打开的自定义标签没有闭合；HTML 元素与自闭合标签
//     不算）；end 为最后一个非空白字符是句末符号、右括号或右引号、*、~、>、—、反引号或 emoji；open 为其他（停在句中）。
//   - Kind（账本 tail_kind 列，新口径，规则见 shape.go）：按全文、接上客户端预填充判断栅栏与标签，open 再细分 19 类（openkind.go）。
//     取值：空串、fence、fence_tilde、tag、tag_head、end，以及 open 的细分 call、heading、rule、table、table_cut、colon、comma、
//     connector、list、quote、url、digit、soft_end、cjk_prose、cjk_short、ascii_func、ascii_prose、ascii_short、other。
//
// 两个口径都会偏高（以普通词结尾的诗句、列表项也算 open），用它决定任何事之前先按模型输出分布人工抽查。Classify 是同一套新口径的
// 整段版本（续写循环手里有全文），Classes、ParseClasses 为结尾核对开着的类别（ANTI_TRUNCATION_TAIL_CHECK）
package replytail

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// legacyWindow 为判断结尾形态时保留的可见正文末尾字节数
const legacyWindow = 2 << 10

// enders 为算作“写完”的结尾字符：句末符号、右括号与右引号、*、~、>、—、反引号
const enders = "。！？!?…." + ")]}」』】》）\"'”’" + "*~>—`"

// tagPattern 匹配一个标签：开头的 / 表示结束标签，名称之后的 / 表示自闭合
var tagPattern = regexp.MustCompile(`<(/?)([A-Za-z][A-Za-z0-9_:.-]*)(?:\s[^<>]*?)?(/?)>`)

// legacyInlineCode 匹配行内代码（反引号之间、不跨行）
var legacyInlineCode = regexp.MustCompile("`[^`\n]*`")

// htmlTags 为 HTML 元素名：只有它们以外的标签（自定义标签，如 <status>、<thinking>）才参与“没有闭合”的判断
var htmlTags = func() map[string]bool {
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

// Shape 为一条回复可见正文的结尾形态观测：逐段 Write，随时可取 LegacyTail 与 Kind，不保存全文；不并发安全
type Shape struct {
	// bytes 为已写入的可见正文字节数（不含预填充）
	bytes int64
	// window 为可见正文的末尾：超过 2 倍 legacyWindow 时才丢掉前面的部分（免得每段正文都整段复制），判断时只看最后 legacyWindow 字节
	window []byte
	// fenceOpen 为已经结束的各行里栅栏行的奇偶（奇数为代码块没有闭合）；line 为当前这一行去掉行首空白后的开头（最多 3 字节），
	// lineIndent 为当前这一行还在行首空白里
	fenceOpen  bool
	line       []byte
	lineIndent bool

	// 以下为新口径（Kind）：state 为已经结束的各行的状态，current 为当前这一行（预填充之后接着写的正文与预填充的最后一行接在一起）；
	// solid 为回复正文（不含预填充）里最后一个非空白字符之后的位置，carry 为切在多字节字符中间留下的几个字节；
	// called 为正文之后交出过客户端函数调用，callAt 为那时的回复正文字节数
	state   shapeState
	current []byte
	solid   int64
	carry   []byte
	called  bool
	callAt  int64
}

// New 创建一个观测：prefill 为客户端预填充（或“继续”）的那条模型消息的正文，本条回复接在它后面写，没有时为空。预填充只用于新口径
// （代码块、标签与当前行的状态从它算起），不算回复正文；LegacyTail 不看它
func New(prefill string) *Shape {
	shape := &Shape{lineIndent: true}
	shape.feed(prefill)
	return shape
}

// Write 记下一段可见正文（可以在任意字节处切开，结论与整段写入相同）
func (shape *Shape) Write(text string) {
	if text == "" {
		return
	}
	shape.bytes += int64(len(text))
	shape.noteSolid(text)
	shape.feed(text)
	for index := 0; index < len(text); index++ {
		switch char := text[index]; {
		case char == '\n':
			if legacyFenceLine(shape.line) {
				shape.fenceOpen = !shape.fenceOpen
			}
			shape.line, shape.lineIndent = shape.line[:0], true
		case shape.lineIndent && (char == ' ' || char == '\t' || char == '\r'):
		default:
			shape.lineIndent = false
			if len(shape.line) < 3 {
				shape.line = append(shape.line, char)
			}
		}
	}
	shape.window = append(shape.window, text...)
	if len(shape.window) > 2*legacyWindow {
		shape.window = append(shape.window[:0], shape.window[len(shape.window)-legacyWindow:]...)
	}
}

// NoteCall 记下正文之后交出了客户端函数调用（新口径 open 的细分 call）；之后再有非空白的正文时不再算
func (shape *Shape) NoteCall() {
	shape.called, shape.callAt = true, shape.bytes
}

// Kind 返回新口径的结尾形态（账本 tail_kind 列的取值，见包注释），没有正文时为空串
func (shape *Shape) Kind() string {
	return shape.result().Sub
}

// tailWindow 返回可见正文的末尾（最多 legacyWindow 字节，从字符边界开始），以及前面的正文是否已被丢掉（这时第一行可能不完整）
func (shape *Shape) tailWindow() (string, bool) {
	start := max(len(shape.window)-legacyWindow, 0)
	for start < len(shape.window) && !utf8.RuneStart(shape.window[start]) {
		start++
	}
	return string(shape.window[start:]), int64(len(shape.window)-start) < shape.bytes
}

// legacyFenceLine 判断一行（去掉行首空白后的开头）是代码块栅栏
func legacyFenceLine(head []byte) bool {
	return len(head) >= 3 && string(head[:3]) == "```"
}

// LegacyTail 返回结尾形态（账本 tail 列的口径，取值见包注释）：空串、fence、tag、end 或 open
func (shape *Shape) LegacyTail() string {
	window, trimmed := shape.tailWindow()
	text := strings.TrimRightFunc(window, unicode.IsSpace)
	if shape.bytes == 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	open := shape.fenceOpen != legacyFenceLine(shape.line)
	if open {
		return "fence"
	}
	if legacyInTag(legacyStripCode(window, open, trimmed)) {
		return "tag"
	}
	if ended(text) {
		return "end"
	}
	return "open"
}

// legacyStripCode 去掉末尾窗口里代码块的内容与行内代码（标签判断不看代码）。finalOpen 为整段回复结束时代码块是否没有闭合，
// trimmed 为窗口前面的正文已被丢掉（第一行可能不完整，不当作栅栏行）：窗口开头是否在代码块里由最终状态与窗口内栅栏行数的奇偶推出
func legacyStripCode(window string, finalOpen bool, trimmed bool) string {
	lines := strings.Split(window, "\n")
	fences := 0
	for index, line := range lines {
		if (index > 0 || !trimmed) && legacyFenceLine([]byte(strings.TrimLeft(line, " \t\r"))) {
			fences++
		}
	}
	inCode := finalOpen != (fences%2 == 1)
	kept := make([]string, 0, len(lines))
	for index, line := range lines {
		if (index > 0 || !trimmed) && legacyFenceLine([]byte(strings.TrimLeft(line, " \t\r"))) {
			inCode = !inCode
			continue
		}
		if !inCode {
			kept = append(kept, legacyInlineCode.ReplaceAllString(line, ""))
		}
	}
	return strings.Join(kept, "\n")
}

// legacyInTag 判断正文停在未闭合的标签里：最后一个开始标签的 "<"（后面跟字母、/ 或 !）在最后一个 ">" 之后；或打开的自定义标签
// 没有闭合（HTML 元素与自闭合标签不算）
func legacyInTag(text string) bool {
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
	for _, match := range tagPattern.FindAllStringSubmatch(text, -1) {
		name := strings.ToLower(match[2])
		if htmlTags[name] || match[3] == "/" {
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

// ended 判断正文（已去掉末尾空白）以算作“写完”的字符结尾：句末符号、右括号与右引号、*、~、>、—、反引号或 emoji
// （末尾的变体选择符、零宽连接符、肤色修饰与键帽符号跳过，看前面的字符）
func ended(text string) bool {
	for text != "" {
		last, size := utf8.DecodeLastRuneInString(text)
		if last == '️' || last == '‍' || last == '⃣' || last >= 0x1f3fb && last <= 0x1f3ff {
			text = text[:len(text)-size]
			continue
		}
		return strings.ContainsRune(enders, last) || emojiRune(last)
	}
	return false
}

// emojiRune 判断字符是 emoji（符号类 So，或常见的 emoji 码段）
func emojiRune(r rune) bool {
	return unicode.Is(unicode.So, r) || r >= 0x1f000 && r <= 0x1faff || r >= 0x2600 && r <= 0x27bf
}

package replytail

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 新口径（账本 tail_kind 列与之后的结尾核对，docs/anti-truncation.md 3.17）：按全文判断，接上客户端预填充，逐行处理（\r\n 按 \n 算）。
// 只记状态，不保存全文：当前行、栅栏状态、自定义标签栈（最多 tagStackLimit 层）、出现过闭合写法的标签名（最多 closedLimit 个）、
// 去掉代码之后正文的末尾（判断停在标签头里，见 proseWindow）与最后一个非空行。
//
// 栅栏：认 ``` 与 ~~~，长度 ≥3；反引号栅栏的信息串里不能有反引号（"```npm i``` 就行" 不是栅栏）。判断打开之前先去掉行首的引用标记 ">"
// （记下层数）与列表标记（-、*、+、1.、1)），缩进不限。在代码块里时，只有同种字符、不短于打开的长度、后面只有空白的行（去掉同样层数的 ">"
// 之后）才算闭合，其余行一律是内容（~~~ 块里的 ``` 行、```` 块里的 ``` 行不再翻转状态）；引用层数少于打开时代码块随之结束。~~~ 栅栏的信息串
// 不是单个语言名（没有信息串，或像 "~~~ 次日 ~~~"、"~~~啦啦啦~~~" 那样带空格、波浪号或非 ASCII 字符）时记为 Bare（fence_tilde）：中文角色扮演
// 常把这样的行当分隔线或唱词，按栅栏照样跟踪，只是不触发结尾核对。
//
// 标签：先去掉代码（代码块内容、栅栏行；行内代码按等长反引号串配对去掉），再按行看：
//   - 停在标签头里（Head）：最后一个前面不是 [A-Za-z0-9_]、后面跟字母、/ 或 ! 的 "<"，从它到正文末尾正好是一个写到一半的标签头
//     （名称加属性语法，属性值可以写到一半），或者是没有 "-->" 的 "<!--"（a<b、Vec<T 不算）；只看去掉代码之后正文的末尾 proseWindow 字节。
//   - 没闭合的自定义标签（Tags）：tagPattern 匹配的开始标签，跳过 HTML 元素与自闭合标签；前一个字符不能是标识符字符，并且要么位于行首
//     （前面只有空白和 ">"），要么是这一行的最后一样东西；结束标签弹到同名那一层（不分大小写）。全文维护，不受窗口限制。标签不跨行匹配。
//     HTML 注释（<!-- … -->，可以跨行）里的标签不算（读者看不到，开始与结束标签都不记）；没闭合的 "<!--" 之后的部分同样不算（停在标签头里的
//     判断照旧看注释，见 head）。
//
// end 与 open 的分界与 LegacyTail 相同（ended）；open 再按最后一个非空行细分（openKind）。

const (
	// proseWindow 为判断停在标签头里时看的去掉代码之后正文的末尾字节数（保留不超过它的 2 倍，免得每行都整段复制）
	proseWindow = 4 << 10
	// tagStackLimit 为记下的没闭合自定义标签最多层数（超过时丢掉最外层）
	tagStackLimit = 16
	// closedLimit 为记下的出现过闭合写法的标签名最多个数（之后出现的不再记）
	closedLimit = 32
)

// Fence 为没闭合的代码块：打开它的字符（` 或 ~）、长度与所在的引用层数
type Fence struct {
	Char  byte
	Run   int
	Quote int
}

// Closer 返回闭合它的那一行：同样层数的引用标记加同样长度的同种字符
func (fence Fence) Closer() string {
	return strings.Repeat("> ", fence.Quote) + strings.Repeat(string(fence.Char), fence.Run)
}

// ClosedBy 判断 line 这一行（不含换行）闭合这个代码块：去掉同样层数的引用标记之后，是同种字符、不短于打开的长度、后面只有空白的一串（缩进不限，
// 与状态机里的闭合规则相同）。结尾核对轮的接缝据此判断新一轮第一行是不是闭合栅栏
func (fence Fence) ClosedBy(line string) bool {
	rest, depth := stripQuotes(strings.TrimSuffix(line, "\r"), fence.Quote)
	return fence.Char != 0 && depth == fence.Quote && closesFence(rest, fence.Char, fence.Run)
}

// Result 为一条回复（接上客户端预填充）的结尾形态，新口径，只有类别与结构，不含正文
type Result struct {
	// Kind 为 ""（没有正文）、fence、tag、end 或 open
	Kind string
	// Sub 为账本 tail_kind 列的取值：fence、fence_tilde、tag、tag_head、end，或 open 的 19 个细分（见 openKind），没有正文时为空
	Sub string
	// Fence 为没闭合的代码块，Kind 为 fence 时有效
	Fence Fence
	// Bare 为没闭合的是信息串不是单个语言名的 ~~~ 栅栏（没有信息串，或像 "~~~ 次日 ~~~" 那样的分隔线写法，见 tildeLanguage；Sub 为 fence_tilde）
	Bare bool
	// Tags 为没闭合的自定义标签，按打开顺序，原样大小写，最多 16 个
	Tags []string
	// Head 为停在写到一半的标签头或注释里
	Head bool
	// Closed 为出现过闭合写法的自定义标签名（小写，按第一次出现的顺序，最多 32 个，成对证据用）
	Closed []string

	// fenceGen 为没闭合的代码块是第几个打开的代码块，tagIDs 为 Tags 各层的编号，headAt 为标签头的 "<" 在去掉代码之后正文里的位置
	// （ClosedAfter 用来认出同一个结构）
	fenceGen int
	tagIDs   []int
	headAt   int64
}

// fenceState 为代码块状态：char 为 0 时不在代码块里；bare 为打开的是信息串不是单个语言名的 ~~~（见 tildeLanguage）；gen 为第几个打开的代码块
type fenceState struct {
	char  byte
	run   int
	quote int
	bare  bool
	gen   int
}

// tagEntry 为标签栈的一层：name 为原样大小写的名称，lower 为小写，id 为打开的顺序编号
type tagEntry struct {
	name  string
	lower string
	id    int
}

// shapeState 为新口径的逐行状态（不含当前行）：取结果时复制一份，把当前行当作最后一行接着处理，原状态不动
type shapeState struct {
	fence fenceState
	// opens 为打开过的代码块个数，ids 为打开过的自定义标签个数（编号用）
	opens, ids int
	stack      []tagEntry
	closed     []string
	// prose 为去掉代码之后正文的末尾（各行以 \n 连接），proseLen 为写进 prose 的总字节数，proseAny 为写进过至少一行；
	// lastGT 为最后一个 ">" 在去掉代码之后正文里的位置加 1（没有时为 0）
	prose    []byte
	proseLen int64
	proseAny bool
	lastGT   int64
	// last 为最后一个非空行（去掉行尾空白，保留行首）
	last string
	// comment 为正文停在一个还没闭合的 HTML 注释里（"<!--" 之后还没有 "-->"；只看代码以外的正文，见 stripComments）
	comment bool
	// watch 为 ClosedAfter 盯着的标签编号，shut 为其中被结束标签弹出的个数
	watch []int
	shut  int
}

// clone 复制状态（会改的切片另分配，改副本不影响原状态；watch 设好之后只读，共用）
func (state *shapeState) clone() *shapeState {
	copied := *state
	copied.stack = slices.Clone(state.stack)
	copied.closed = slices.Clone(state.closed)
	copied.prose = slices.Clone(state.prose)
	return &copied
}

// line 处理完整的一行（不含 \n；行尾的 \r 去掉）
func (state *shapeState) line(line string) {
	line = strings.TrimSuffix(line, "\r")
	next, code, opened := nextFence(line, state.fence)
	if opened {
		state.opens++
		next.gen = state.opens
	}
	state.fence = next
	if trimmed := strings.TrimRightFunc(line, unicode.IsSpace); trimmed != "" {
		state.last = trimmed
	}
	if code {
		return
	}
	prose := stripInlineCode(line)
	state.tags(state.stripComments(prose))
	state.appendProse(prose)
}

// stripComments 返回去掉 HTML 注释（<!-- … -->，可以跨行，接着上一行的 comment 状态）之后的一行，每段注释换成一个空格（不把两边的文字接成
// 一个标签，也不改变行首、行末的判断），并更新 comment。只用于标签栈：停在标签头里的判断照旧看注释（没闭合的 "<!--" 本身就是标签头）
func (state *shapeState) stripComments(prose string) string {
	if !state.comment && !strings.Contains(prose, "<!--") {
		return prose
	}
	var kept strings.Builder
	for prose != "" {
		if state.comment {
			end := strings.Index(prose, "-->")
			if end < 0 {
				break
			}
			state.comment, prose = false, prose[end+len("-->"):]
			kept.WriteByte(' ')
			continue
		}
		start := strings.Index(prose, "<!--")
		if start < 0 {
			kept.WriteString(prose)
			break
		}
		kept.WriteString(prose[:start])
		state.comment, prose = true, prose[start+len("<!--"):]
	}
	return kept.String()
}

// stripQuotes 去掉行首的引用标记（最多 limit 层，limit<0 为不限），返回剩下的部分与去掉的层数
func stripQuotes(line string, limit int) (string, int) {
	depth := 0
	for limit < 0 || depth < limit {
		trimmed := strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(trimmed, ">") {
			break
		}
		line = strings.TrimPrefix(trimmed[1:], " ")
		depth++
	}
	return line, depth
}

// listMarker 匹配行首的一个列表标记（-、*、+、1.、1)）及其后的空白
var listMarker = regexp.MustCompile(`^[ \t]*(?:[-*+]|\d{1,9}[.)])[ \t]+`)

// stripListMarkers 去掉行首的列表标记（嵌套的列表可能有几层）
func stripListMarkers(line string) string {
	for {
		loc := listMarker.FindStringIndex(line)
		if loc == nil {
			return line
		}
		line = line[loc[1]:]
	}
}

// fenceRun 返回 s 开头的栅栏字符（` 或 ~，不是时为 0）与连续的个数
func fenceRun(s string) (byte, int) {
	if s == "" || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}
	n := 0
	for n < len(s) && s[n] == s[0] {
		n++
	}
	return s[0], n
}

// nextFence 返回 line 这一行之后的代码块状态；code 为这一行属于代码（栅栏行或代码块内容），opened 为这一行打开了一个代码块
func nextFence(line string, state fenceState) (fenceState, bool, bool) {
	if state.char != 0 {
		rest, depth := stripQuotes(line, state.quote)
		if depth < state.quote {
			// 引用块结束：里面的代码块随之结束，这一行按普通行再判断
			state = fenceState{}
		} else {
			if closesFence(rest, state.char, state.run) {
				return fenceState{}, true, false
			}
			return state, true, false
		}
	}
	rest, depth := stripQuotes(line, -1)
	rest = strings.TrimLeft(stripListMarkers(rest), " \t")
	char, n := fenceRun(rest)
	if n < 3 || char == '`' && strings.ContainsRune(rest[n:], '`') {
		return state, false, false
	}
	return fenceState{char: char, run: n, quote: depth, bare: char == '~' && !tildeLanguage.MatchString(strings.TrimSpace(rest[n:]))}, true, true
}

// tildeLanguage 匹配 ~~~ 栅栏的信息串是单个语言名（只有 ASCII 字母、数字与 _+#.-，如 python、c++、objective-c）：不匹配的（没有信息串，或带空格、
// 波浪号、非 ASCII 字符，如 "~~~ 次日 ~~~"、"~~~啦啦啦~~~"、"~~~～～～"）按分隔线写法记 Bare，不触发结尾核对
var tildeLanguage = regexp.MustCompile(`^[A-Za-z0-9_+#.-]+$`)

// closesFence 判断（已去掉同样层数引用标记的）一行闭合 char 打开、长度为 run 的代码块：同种字符、不短于 run、后面只有空白
func closesFence(rest string, char byte, run int) bool {
	rest = strings.TrimLeft(rest, " \t")
	c, n := fenceRun(rest)
	return c == char && n >= run && strings.TrimSpace(rest[n:]) == ""
}

// stripInlineCode 去掉一行里的行内代码：一串 k 个反引号开头，到下一串恰好 k 个反引号为止；配不上的反引号原样保留
func stripInlineCode(line string) string {
	if strings.IndexByte(line, '`') < 0 {
		return line
	}
	var kept strings.Builder
	index := 0
	for index < len(line) {
		if line[index] != '`' {
			kept.WriteByte(line[index])
			index++
			continue
		}
		end := index
		for end < len(line) && line[end] == '`' {
			end++
		}
		run, closeAt := end-index, -1
		for at := end; at < len(line); {
			if line[at] != '`' {
				at++
				continue
			}
			stop := at
			for stop < len(line) && line[stop] == '`' {
				stop++
			}
			if stop-at == run {
				closeAt = stop
				break
			}
			at = stop
		}
		if closeAt < 0 {
			kept.WriteString(line[index:end])
			index = end
			continue
		}
		index = closeAt
	}
	return kept.String()
}

// identByte 判断字节是标识符字符（字母、数字、下划线）
func identByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// tags 按去掉代码之后的一行更新自定义标签栈与出现过闭合写法的标签名
func (state *shapeState) tags(prose string) {
	if strings.IndexByte(prose, '<') < 0 {
		return
	}
	for _, loc := range tagPattern.FindAllStringSubmatchIndex(prose, -1) {
		closing := loc[3] > loc[2]
		name := prose[loc[4]:loc[5]]
		lower := strings.ToLower(name)
		if htmlTags[lower] || loc[7] > loc[6] {
			continue
		}
		if closing {
			if len(state.closed) < closedLimit && !slices.Contains(state.closed, lower) {
				state.closed = append(state.closed, lower)
			}
			for index := len(state.stack) - 1; index >= 0; index-- {
				if state.stack[index].lower == lower {
					for _, entry := range state.stack[index:] {
						if slices.Contains(state.watch, entry.id) {
							state.shut++
						}
					}
					state.stack = state.stack[:index]
					break
				}
			}
			continue
		}
		if loc[0] > 0 && identByte(prose[loc[0]-1]) {
			continue // Vec<String>：泛型
		}
		if strings.TrimLeft(prose[:loc[0]], " \t>") != "" && strings.TrimSpace(prose[loc[1]:]) != "" {
			continue // 既不在行首、也不是这一行的最后一样东西：正文里提到的标签、占位符
		}
		if len(state.stack) == tagStackLimit {
			state.stack = slices.Delete(state.stack, 0, 1)
		}
		state.stack = append(state.stack, tagEntry{name: name, lower: lower, id: state.ids})
		state.ids++
	}
}

// appendProse 把去掉代码之后的一行接到 prose 末尾（与前面的行以 \n 隔开），记下最后一个 ">" 的位置
func (state *shapeState) appendProse(prose string) {
	if state.proseAny {
		state.prose = append(state.prose, '\n')
		state.proseLen++
	}
	state.proseAny = true
	if index := strings.LastIndexByte(prose, '>'); index >= 0 {
		state.lastGT = state.proseLen + int64(index) + 1
	}
	state.prose = append(state.prose, prose...)
	state.proseLen += int64(len(prose))
	if len(state.prose) > 2*proseWindow {
		state.prose = append(state.prose[:0], state.prose[len(state.prose)-proseWindow:]...)
	}
}

// tagHead 匹配正在写的标签头（从 "<" 到正文末尾）：注释开头，或名称加属性（属性值可以写到一半）
var tagHead = regexp.MustCompile(`^<(?:!--[\s\S]*|/?[A-Za-z][\w:.-]*(?:\s+[A-Za-z_:@][\w:.-]*(?:\s*=\s*(?:"[^"]*"?|'[^']*'?|[^\s"'<>=` +
	"`" + `]*))?)*\s*/?)$`)

// head 判断去掉代码之后正文的末尾停在写到一半的标签头或注释里，返回 "<" 在去掉代码之后正文里的位置
func (state *shapeState) head() (bool, int64) {
	start := max(len(state.prose)-proseWindow, 0)
	text := strings.TrimRightFunc(string(state.prose[start:]), unicode.IsSpace)
	base := state.proseLen - int64(len(state.prose)-start)
	for index := len(text) - 1; index >= 0; index-- {
		if text[index] != '<' || index+1 >= len(text) {
			continue
		}
		if next := text[index+1]; next == '/' || next == '!' || next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z' {
			if index > 0 && identByte(text[index-1]) {
				continue // a<b、Vec<T：不是标签
			}
			if strings.IndexByte(text[index:], '>') < 0 && tagHead.MatchString(text[index:]) {
				return true, base + int64(index)
			}
			break
		}
	}
	return false, 0
}

// feed 把一段正文（预填充或回复）接进新口径的状态：完整的行逐行处理，最后不完整的一行留在 current
func (shape *Shape) feed(text string) {
	for {
		index := strings.IndexByte(text, '\n')
		if index < 0 {
			shape.current = append(shape.current, text...)
			return
		}
		if len(shape.current) == 0 {
			shape.state.line(text[:index])
		} else {
			shape.current = append(shape.current, text[:index]...)
			shape.state.line(string(shape.current))
			shape.current = shape.current[:0]
		}
		text = text[index+1:]
	}
}

// noteSolid 记下回复正文里最后一个非空白字符之后的位置（solid，按字符判断；切在多字节字符中间时把不完整的几个字节留到下一段）
func (shape *Shape) noteSolid(text string) {
	data := text
	if len(shape.carry) > 0 {
		data = string(shape.carry) + text
		shape.carry = shape.carry[:0]
	}
	base := shape.bytes - int64(len(data))
	index := 0
	for index < len(data) {
		if c := data[index]; c < utf8.RuneSelf {
			if c != ' ' && (c < '\t' || c > '\r') {
				shape.solid = base + int64(index) + 1
			}
			index++
			continue
		}
		if !utf8.FullRuneInString(data[index:]) {
			shape.carry = append(shape.carry, data[index:]...)
			return
		}
		r, size := utf8.DecodeRuneInString(data[index:])
		if !unicode.IsSpace(r) {
			shape.solid = base + int64(index) + int64(size)
		}
		index += size
	}
}

// solidEnd 返回回复正文里最后一个非空白字符之后的位置（没有时为 0）；末尾不完整的字节不是空白
func (shape *Shape) solidEnd() int64 {
	if len(shape.carry) > 0 {
		return shape.bytes
	}
	return shape.solid
}

// final 返回把当前行当作最后一行处理之后的状态：当前行不空时在副本上处理，原状态不动（与整段正文最后一行没有换行时相同；
// 正文以换行结尾时当前行为空，不再多处理一个空行）
func (shape *Shape) final() *shapeState {
	if len(shape.current) == 0 {
		return &shape.state
	}
	state := shape.state.clone()
	state.line(string(shape.current))
	return state
}

// result 返回新口径的结尾形态
func (shape *Shape) result() Result {
	if shape.solidEnd() == 0 {
		return Result{}
	}
	state := shape.final()
	var result Result
	result.Head, result.headAt = state.head()
	for _, entry := range state.stack {
		result.Tags = append(result.Tags, entry.name)
		result.tagIDs = append(result.tagIDs, entry.id)
	}
	result.Closed = slices.Clone(state.closed)
	switch fence := state.fence; {
	case fence.char != 0:
		result.Kind, result.Sub = "fence", "fence"
		result.Fence, result.Bare, result.fenceGen = Fence{Char: fence.char, Run: fence.run, Quote: fence.quote}, fence.bare, fence.gen
		if fence.bare {
			result.Sub = "fence_tilde"
		}
	case result.Head:
		result.Kind, result.Sub = "tag", "tag_head"
	case len(result.Tags) > 0:
		result.Kind, result.Sub = "tag", "tag"
	case ended(state.last):
		result.Kind, result.Sub = "end", "end"
	default:
		result.Kind, result.Sub = "open", openKind(state.last)
		if shape.called && shape.callAt >= shape.solidEnd() {
			result.Sub = "call"
		}
	}
	return result
}

// Classify 返回 prefill（客户端预填充）之后接着写 text 的结尾形态（新口径）：与流式观测同一套实现，先写预填充再写正文
func Classify(prefill, text string) Result {
	shape := New(prefill)
	shape.Write(text)
	return shape.result()
}

// ClosersOnly 判断 added 去掉闭合 before 的栅栏行（只认第一行，之后同样的一行会另开代码块）、闭合 before 里没闭合标签的 </name>
// （不分大小写）与空白之后为空：内容本来就写完，只差闭合
func ClosersOnly(added string, before Result) bool {
	return StripClosers(added, before) == ""
}

// StripClosers 返回 added 去掉闭合 before 的栅栏行与 </name>（规则同 ClosersOnly）之后、再去掉首尾空白剩下的部分：闭合以外的内容
// （结尾核对按它的字节数记 tail_short）
func StripClosers(added string, before Result) string {
	fence := before.Fence.Char != 0
	var rest strings.Builder
	for line := range strings.SplitSeq(added, "\n") {
		if fence {
			if stripped, depth := stripQuotes(strings.TrimSuffix(line, "\r"), before.Fence.Quote); depth == before.Fence.Quote &&
				closesFence(stripped, before.Fence.Char, before.Fence.Run) {
				fence = false
				continue
			}
		}
		rest.WriteString(line)
		rest.WriteByte('\n')
	}
	names := make(map[string]bool, len(before.Tags))
	for _, name := range before.Tags {
		names[strings.ToLower(name)] = true
	}
	remaining := tagPattern.ReplaceAllStringFunc(rest.String(), func(tag string) string {
		match := tagPattern.FindStringSubmatch(tag)
		if match[1] == "/" && match[3] == "" && names[strings.ToLower(match[2])] {
			return ""
		}
		return tag
	})
	return strings.TrimSpace(remaining)
}

// ClosedAfter 返回 prefill+base 结束时没闭合的结构里，有几个在接着写入 added 的过程中被收住：栅栏被闭合（或随引用块结束）、标签被结束标签
// 弹出、写到一半的标签头写完（之后出现了 ">"）。added 之后又打开的新结构不抵消：回复先补上闭合、再另开一个代码块时照样算收住了
func ClosedAfter(prefill, base, added string) int {
	shape := New(prefill)
	shape.Write(base)
	before := shape.result()
	// 当前行在 before 里是副本上处理的：标签编号由同样的起点分配，这一行写完时真正处理的同一个标签编号相同
	shape.state.watch = slices.Clone(before.tagIDs)
	shape.state.shut = 0
	shape.Write(added)
	state := shape.final()
	closed := state.shut
	if before.Fence.Char != 0 && (state.fence.char == 0 || state.fence.gen != before.fenceGen) {
		closed++
	}
	if before.Head && state.lastGT > before.headAt {
		closed++
	}
	return closed
}

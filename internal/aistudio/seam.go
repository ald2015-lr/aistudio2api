package aistudio

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 续写各轮的接缝处理（docs/anti-truncation.md 3.9）
//
// 第一轮原样输出。模拟续写的第 2 轮起（延长轮与救援轮）扣住开头最多 seamWindow 字节（结尾核对轮 P2 见 gatedFull），凑够或本轮结束时按 1→4、6、5 的顺序处理；比对前先剥掉
// 新一轮开头的空白，某条规则命中时剥掉的空白与被去掉的部分一起丢弃，没有规则命中时新一轮按原样放行（开头的空白保留）：
//  1. 末尾重叠：新一轮开头与已输出正文末尾相同、且至少 seamMinOverlap 字节，去掉重叠部分（新一轮一字不差地把全部已写正文重写一遍再接着写，
//     已写正文不超过比对窗口时由这一条去掉重复，接着写的部分放行）
//  2. 重写半句：已输出正文最后一个句末符号之后的残句（4–200 个字符），新一轮以它开头时去掉（中文残句常不到 20 字节，规则 1 认不出）
//  3. 词中断开（只针对拉丁字母，只在补用户消息方式下）：已输出正文以 3 个及以上字母结尾，新一轮开头没有空白、以这串字母开头且后面紧跟
//     字母时去掉这串字母（续写提示要求停在词中间时把整个词重写一遍）
//  4. 从头重写：规则 1–3 都没命中，新一轮开头（去掉空白后）至少 min(64, 已输出长度) 字节、且不少于 20 字节与本条回复的开头相同（先重写开头、
//     后面又写得不一样）：丢弃这一轮，停止续写，按 3.16 结束（只比对回复开头，表格分隔行、代码、状态栏模板、叠句等正常重复不会误判）
//  5. 补空格（只在补用户消息方式下）：规则 1–4、6 都没命中，已输出正文以 ASCII 字母结尾、新一轮以 ASCII 字母开头且开头没有空白、
//     已输出正文不在未闭合的代码栅栏内（栅栏状态接上客户端预填充，见 newSeamGuard；结尾核对轮按发出时的新口径，见 useShapeFence）、也不停在
//     写到一半的标签头里（结尾核对轮点名标签头时，见 tagHead：标签头里的词中断开不是换了一个词）时，在两者之间补一个空格
//  6. 栅栏换行（所有续写轮，原生预填充方式也算；在规则 4 之后、段间分隔与规则 5 之前判断）：已输出正文停在没闭合的代码块里的一行中间（不以换行
//     结尾，最后一行去掉空白后不为空、也不只是一串栅栏字符），新一轮第一行（去掉行首空格与制表符）就是闭合这个代码块的栅栏时，先补一个 "\n"，
//     免得闭合栅栏粘在上一行末尾、实际没闭合。包裹的回执续接轮的正文已由段间分隔补过换行，不会命中。结尾核对轮（P1、P2）的代码块按发出时的新口径
//     判断（useShapeFence：列表里、引用里与缩进 4 格以上的栅栏 nextFence 认不出），第一行按 replytail 的规则闭合它（引用里的要带同样层数的 ">"），
//     而上文最后一行接上它还凑不成闭合栅栏时补换行
//
// 包裹的“发一段就停”降级轮（docs/anti-truncation.md 3.6.7、3.6.8）另有一条段间分隔：已输出正文正好结束在包裹交出的完整一段上（按交付规则就是
// 自然段的边界），规则 1–4、6 都没命中、新一轮开头没有空白时，照包裹的段间分隔在两者之间补 "\n\n"（代码栅栏内补 "\n"），代替规则 5（不补空格），
// 与回执续接时下一段前面补的分隔相同（规则 6 命中时补的也是栅栏内的 "\n"，结果相同）。W8 第 2 次的降级轮不补（照上面 1→6）
//
// 另做前言观测（只记，不删）：新一轮开头第一行不超过 40 个字、以冒号或换行结尾、以常见致意词开头。不用模糊匹配：宁可偶尔留下几个字的重复。
//
// 这一轮加了结束标记时，接缝处理在结束标记过滤之前（过滤器看到的正是客户端收到的正文）：比对时不看扣住部分结尾独占一行的标记（连同它前后的空白，
// 见 splitEndMarker），处理后原样接回去交给过滤器。短的一轮整轮扣在接缝里，结尾的标记不能被当成开头的残句、重叠或前言的一部分（上一段停在
// 写到一半的标记上、核对轮只回了标记，或续写轮只写一行就以标记结尾）

const (
	// seamRewriteBytes 为“从头重写”比对的回复开头字节数上限，seamRewriteMin 为最少字节数
	seamRewriteBytes = 64
	seamRewriteMin   = 20
	// seamFragmentMin、seamFragmentMax 为“重写半句”的残句字符数范围
	seamFragmentMin = 4
	seamFragmentMax = 200
	// seamWordMin 为“词中断开”结尾字母串的最少字母数
	seamWordMin = 3
	// seamPreambleRunes 为前言观测的第一行最多字符数
	seamPreambleRunes = 40
)

// 接缝处理命中的规则（写进请求日志）
const (
	seamRuleOverlap  = "末尾重叠"
	seamRuleFragment = "重写半句"
	seamRuleWord     = "词中断开"
	seamRuleSpace    = "补空格"
	// seamRuleSeparator 为“发一段就停”降级轮补的段间分隔（见文件开头）
	seamRuleSeparator = "段间分隔"
	// seamRuleFenceBreak 为规则 6：闭合栅栏前补的换行（见文件开头）
	seamRuleFenceBreak = "栅栏换行"
)

// seamPreambleWords 为前言观测认的常见致意词（新一轮第一行以它们开头，英文不分大小写）
var seamPreambleWords = []string{"好的", "当然", "继续", "接着", "以下", "下面", "sure", "okay", "ok,", "ok.", "certainly", "continuing", "here is", "here's"}

// seamGuard 为模拟续写新一轮开头的接缝处理：扣住开头最多 seamWindow 字节的正文，按上面的规则处理后放行
type seamGuard struct {
	// tail 为已输出正文的末尾（最多 seamWindow 字节），whole 为 tail 就是全部已输出正文
	tail  string
	whole bool
	// head 为本条回复的开头（去掉开头空白，最多 seamRewriteBytes 字节）；不到 seamRewriteMin 字节时不判断从头重写
	head string
	// prompt 为补用户消息方式（规则 3、5 只在这种方式下）；fenced 为已输出正文（接上客户端预填充）停在未闭合的代码栅栏内（规则 5 不补）；
	// marker 为这一轮加了结束标记（比对时不看结尾的标记）
	prompt, fenced, marker bool
	// fence 为已输出正文（接上客户端预填充）结束时仍打开的代码栅栏（打开它的那串 ``` 或 ~~~，没有时为空，规则见 end_marker.go 的 openFence、
	// nextFence，与结束标记过滤器共用）：规则 6 据此补换行
	fence string
	// shapeFence 为结尾核对轮发出时结尾没闭合的代码块（新口径，见 useShapeFence；其他轮次为 nil）：有它时规则 6 按它判断、规则 5 不补
	shapeFence *replytail.Fence
	// tagHead 为上文停在写到一半的标签头里（结尾核对轮点名标签头）：规则 5 不补空格（标签名、属性名或属性值写到一半，接着写的字母是同一个词）
	tagHead bool
	// gated 为结尾核对轮（P2，有收口检查）：扣住的正文要凑到规则实际去掉的部分之外仍有 seamWindow 字节才算窗口凑满、按真续写放行（见 gatedFull）
	gated bool
	// separator 为“发一段就停”降级轮接在包裹交出的完整一段之后时的段间分隔（栅栏外 "\n\n"、栅栏内 "\n"，见 wrapRun.separator）：规则 1–4、6 都没
	// 命中、新一轮开头没有空白时补上，代替规则 5；其他轮次为空
	separator string
	pending   strings.Builder
	// held 为最后一个被扣住的正文事件（放行时沿用它的模型名与累计正文数）
	held   Event
	active bool
	// trimmed 为去掉的字节数（含剥掉的空白），added 为补上的字节数；rule 为命中的规则，没有命中时为空
	trimmed, added int
	rule           string
	// rewrite 为判为从头重写（这一轮丢弃）；preamble 为开头疑似前言
	rewrite, preamble bool
}

// newSeamGuard 以已输出正文 text 建立接缝处理：fence 为本条回复已有正文（客户端预填充加上 text）结束时仍打开的代码栅栏（调用处传
// openFence(replyStart + text)：预填充打开的代码块同样算，规则 5、6 据此判断），prompt 为补用户消息方式，marker 为这一轮加了结束标记。
// text 为空时不扣住
func newSeamGuard(text, fence string, prompt, marker bool) *seamGuard {
	seam := &seamGuard{tail: text, whole: len(text) <= seamWindow, prompt: prompt, marker: marker, active: text != "", fence: fence}
	if !seam.whole {
		seam.tail = text[len(text)-seamWindow:]
	}
	if head := strings.TrimLeftFunc(text, unicode.IsSpace); len(head) >= seamRewriteMin {
		seam.head = head[:min(len(head), seamRewriteBytes)]
	}
	seam.fenced = fence != ""
	return seam
}

// useShapeFence 让接缝按结尾核对轮发出时的新口径判断代码块（docs/anti-truncation.md 3.5.5）：fence 为那时结尾没闭合的代码块（replytail：先去掉
// 引用与列表标记、缩进不限），规则 6 按它认闭合栅栏，规则 5 不补空格。结束标记过滤器的 nextFence（缩进最多 3 格、不去列表与引用标记）认不出
// "- ```bash"、"> ```python" 与缩进 4 格以上的栅栏，核对轮点名的闭合栅栏按它会粘在上一行末尾
func (seam *seamGuard) useShapeFence(fence replytail.Fence) {
	seam.shapeFence, seam.fenced = &fence, true
}

// hold 扣住一个正文事件，返回是否已凑够比对窗口。结尾核对轮（gated）见 gatedFull
func (seam *seamGuard) hold(event Event) bool {
	seam.pending.WriteString(event.Text)
	seam.held = event
	if seam.gated {
		return seam.gatedFull()
	}
	return seam.pending.Len() >= seamWindow
}

// gatedFull 判断结尾核对轮（gated）扣住的正文已凑满窗口。窗口凑满时按真续写放行、不经收口检查，所以要按规则实际去掉的部分算：扣住的正文（加了结束
// 标记时不看结尾独占一行的标记）去掉开头的空白之后长过 tail，规则 1–4 的结论就不会再变（重叠、残句与词中断开都是 tail 的后缀，回复开头不长于 tail），
// 这时照规则试算一遍（不改接缝的状态），去掉的部分之外仍有 seamWindow 字节才算满；判为从头重写时也算满（放行时照样丢弃这一轮）。所以要两条都满足：
// 去掉开头空白之后长过 tail（至少多 1 字节），并且总长不少于 seamWindow + 实际去掉的字节。没有重叠的真续写写到约 1KB 就放行，把上文 1000 字节重写
// 一遍再写半行的照样扣到本轮结束、经收口检查
func (seam *seamGuard) gatedFull() bool {
	body := seam.pending.String()
	if seam.marker {
		body, _ = splitEndMarker(body)
	}
	if len(strings.TrimLeftFunc(body, unicode.IsSpace)) <= len(seam.tail) {
		return false
	}
	probe := *seam
	probe.pending = strings.Builder{}
	probe.rules(body)
	return probe.rewrite || len(body)-probe.trimmed >= seamWindow
}

// offset 返回扣住的正文里偏移 at（扣住时的 pending 长度）在放行的正文里的位置：规则只改开头（去掉 trimmed 字节或补上 added 字节，结尾的标记原样
// 接回），at 落在去掉的部分里（含 0）时为 0。结尾核对轮据此把扣着的非正文事件按到达顺序插回放行的正文中间（见 decodeRounds 的 deferred）
func (seam *seamGuard) offset(at int) int {
	if at <= seam.trimmed {
		return 0
	}
	return at - seam.trimmed + seam.added
}

// release 按规则处理并返回放行的正文事件（没有可放行的正文、或判为从头重写时 ok 为假）；之后不再扣住
func (seam *seamGuard) release() (Event, bool) {
	if !seam.active {
		return Event{}, false
	}
	seam.active = false
	text := seam.pending.String()
	seam.pending.Reset()
	if text == "" {
		return Event{}, false
	}
	text = seam.apply(text)
	if seam.rewrite || text == "" {
		return Event{}, false
	}
	event := seam.held
	event.Text = text
	return event, true
}

// apply 对新一轮开头扣住的正文按规则处理，返回放行的正文。这一轮加了结束标记时，结尾独占一行的标记不参与比对，处理后原样接在后面
func (seam *seamGuard) apply(text string) string {
	if !seam.marker {
		return seam.rules(text)
	}
	body, trailer := splitEndMarker(text)
	if body == "" {
		return trailer
	}
	body = seam.rules(body)
	if seam.rewrite {
		return ""
	}
	return body + trailer
}

// rules 按规则 1→4、6、5 处理扣住的正文（不为空），返回放行的正文
func (seam *seamGuard) rules(text string) string {
	stripped := strings.TrimLeftFunc(text, unicode.IsSpace)
	lead := len(text) - len(stripped)
	seam.preamble = preambleLike(stripped)
	if overlap := seamOverlap(seam.tail, stripped); overlap > 0 {
		seam.trimmed, seam.rule = lead+overlap, seamRuleOverlap
		return stripped[overlap:]
	}
	if fragment := seam.fragment(); fragment != "" && strings.HasPrefix(stripped, fragment) {
		seam.trimmed, seam.rule = lead+len(fragment), seamRuleFragment
		return stripped[len(fragment):]
	}
	// 规则 3、5 看的是剥空白之前的开头：只在补用户消息方式下、新一轮开头没有空白时
	letters := seam.prompt && lead == 0
	if word := trailingLetters(seam.tail); letters && len(word) >= seamWordMin && len(text) > len(word) &&
		strings.HasPrefix(text, word) && asciiLetter(text[len(word)]) {
		seam.trimmed, seam.rule = len(word), seamRuleWord
		return text[len(word):]
	}
	if seam.head != "" && strings.HasPrefix(stripped, seam.head) {
		seam.rewrite = true
		return ""
	}
	if head, _, _ := strings.Cut(text, "\n"); seam.tail != "" && !strings.HasSuffix(seam.tail, "\n") && seam.closesFence(head) {
		// 栅栏换行（规则 6）：上文停在没闭合的代码块里的一行中间，新一轮第一行就是闭合栅栏：先补一个换行，免得闭合栅栏粘在上一行末尾、实际没闭合
		seam.added, seam.rule = 1, seamRuleFenceBreak
		return "\n" + text
	}
	if seam.separator != "" && lead == 0 {
		// “发一段就停”的降级轮：已输出正文结束在完整的一段上，照段间分隔另起一段（不按规则 5 补空格，也不把两段直接粘在一起）
		seam.added, seam.rule = len(seam.separator), seamRuleSeparator
		return seam.separator + text
	}
	if !letters {
		return text
	}
	if !seam.fenced && !seam.tagHead && seam.tail != "" && asciiLetter(seam.tail[len(seam.tail)-1]) && asciiLetter(text[0]) {
		seam.added, seam.rule = 1, seamRuleSpace
		return " " + text
	}
	return text
}

// closesFence 判断新一轮第一行 head 闭合上文停在里面的代码块（规则 6，上文不以换行结尾）：结尾核对轮按发出时的新口径（useShapeFence），上文最后
// 一行接上 head 已经凑成闭合栅栏时（写到一半的栅栏、只有缩进）不算；其余轮次按结束标记过滤器的 nextFence，上文最后一行去掉空白后为空或只是一串
// 栅栏字符时不算
func (seam *seamGuard) closesFence(head string) bool {
	last := lastLine(seam.tail)
	if seam.shapeFence != nil {
		return seam.shapeFence.ClosedBy(head) && !seam.shapeFence.ClosedBy(last+head)
	}
	return seam.fence != "" && nextFence(strings.TrimLeft(head, " \t"), seam.fence) == "" && !fenceRunOnly(last, seam.fence[0])
}

// fragment 返回已输出正文最后一个句末符号之后的残句（规则 2），不在 4–200 个字符之间、或末尾窗口里找不到句子的开头时为空
func (seam *seamGuard) fragment() string {
	start := sentenceBoundary(seam.tail, false)
	if start == 0 && !seam.whole {
		return ""
	}
	fragment := strings.TrimLeftFunc(seam.tail[start:], unicode.IsSpace)
	if count := utf8.RuneCountInString(fragment); count < seamFragmentMin || count > seamFragmentMax {
		return ""
	}
	return fragment
}

// sentenceBoundary 返回 text 里最后一个句子边界的偏移（边界之后的下一句从这里开始），没有边界时为 0。接缝规则 2 的残句（fragment）与拦截救援阶梯
// 的尾部扣住（rollback.go，docs/anti-truncation.md 3.9.1）共用这一套判定，见 eachSentenceBoundary
func sentenceBoundary(text string, fenced bool) int {
	last := 0
	eachSentenceBoundary(text, fenced, func(end int) { last = end })
	return last
}

// sentenceClosers 为句末符号后面可以跟着的右引号与右括号（属于前一句）
const sentenceClosers = `"'”’」』)）]】》`

// eachSentenceBoundary 按先后对 text 里的每个句子边界调用 visit（end 为边界的偏移）：句末符号指 `。！？!?…`、后面跟空白的 ASCII 句点（小数点、
// 缩写里的点不算；句点在 text 末尾时还不知道后面是什么，不算）与换行，后面可以跟右引号或右括号（属于前一句，边界在它们之后）。fenced 为在代码
// 栅栏内：只认换行，换行之后的括号属于下一行代码，不并入
func eachSentenceBoundary(text string, fenced bool, visit func(end int)) {
	for index := 0; index < len(text); {
		r, size := utf8.DecodeRuneInString(text[index:])
		end := index + size
		terminal := false
		switch r {
		case '\n':
			terminal = true
		case '。', '！', '？', '!', '?', '…':
			terminal = !fenced
		case '.':
			// ASCII 句点只在后面跟空白时算句末（小数点、缩写里的点不算）
			if next, _ := utf8.DecodeRuneInString(text[end:]); !fenced && end < len(text) && unicode.IsSpace(next) {
				terminal = true
			}
		}
		if terminal {
			// 句末符号后面可以跟右引号或右括号（属于前一句）
			for !fenced && end < len(text) {
				next, nextSize := utf8.DecodeRuneInString(text[end:])
				if !strings.ContainsRune(sentenceClosers, next) {
					break
				}
				end += nextSize
			}
			visit(end)
		}
		index += size
	}
}

// seamOverlap 返回 next 开头与 tail 末尾重复的最长字节数（不少于 seamMinOverlap，否则为 0）。tail 与 next 都是合法 UTF-8：
// 相同的字节序列在 next 中从字符边界开始、以完整字符结束，去掉后剩下的仍是合法 UTF-8
func seamOverlap(tail string, next string) int {
	for length := min(len(tail), len(next)); length >= seamMinOverlap; length-- {
		if strings.HasSuffix(tail, next[:length]) {
			return length
		}
	}
	return 0
}

// trailingLetters 返回 text 末尾连续的 ASCII 字母
func trailingLetters(text string) string {
	index := len(text)
	for index > 0 && asciiLetter(text[index-1]) {
		index--
	}
	return text[index:]
}

// asciiLetter 判断字节是 ASCII 字母
func asciiLetter(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

// lastLine 返回 text 最后一个换行之后的部分（没有换行时为整个 text）
func lastLine(text string) string {
	return text[strings.LastIndexByte(text, '\n')+1:]
}

// fenceRunOnly 判断一行去掉空白后为空，或者只由栅栏字符 char 组成（写到一半的栅栏，如两个反引号）：规则 6 不补换行，新一轮的栅栏接上它正好凑成整行
func fenceRunOnly(line string, char byte) bool {
	return strings.Trim(strings.TrimSpace(line), string(char)) == ""
}

// preambleLike 判断新一轮开头疑似前言：第一行不超过 seamPreambleRunes 个字、以冒号或换行结尾、以常见致意词开头
func preambleLike(text string) bool {
	line, _, newline := strings.Cut(text, "\n")
	line = strings.TrimSpace(line)
	if line == "" || utf8.RuneCountInString(line) > seamPreambleRunes {
		return false
	}
	if !newline && !strings.HasSuffix(line, ":") && !strings.HasSuffix(line, "：") {
		return false
	}
	lower := strings.ToLower(line)
	for _, word := range seamPreambleWords {
		if strings.HasPrefix(lower, word) {
			return true
		}
	}
	return false
}

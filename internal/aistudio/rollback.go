package aistudio

import (
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// 拦截救援阶梯期间的回退：尾部扣住（docs/anti-truncation.md 3.9.1）。
//
// 本请求出现过拦截救援阶梯判定之后（SameCauseGuard.blockSeen），从下一轮起每轮扣住最后一个句子边界之后的残句（每个 Generate 的第一轮一律不扣，
// 启用条件见 continuation.go 的 tailHoldWanted）：这一轮被内容拦截、判定按阶梯续写时丢掉，模型从上一个完整句子接着写；其余任何结局照常放出。挂在结束标记
// 过滤器之后、pass 之前，看到的正是客户端收到的正文；扣住的字节从未进入 pass，客户端（long- 已交出、full- 的扣住缓冲）、本条回复的已写正文与
// 模型历史（text、history）、可见字节数与判定计数四者一致。用量照实合并：上游用量含被丢掉的部分，与接缝、结束标记丢掉的部分一样计入

// rollbackWindow 为尾部扣住的窗口（字节）：残句超过它时整段放出，之后直通，到下一个句子边界再开始扣
const rollbackWindow = 1024

// tailHoldDisabled 只在测试里设置（默认 false）：为真时不扣，性质测试据此与关闭扣住时的结果逐字节比较
var tailHoldDisabled atomic.Bool

// tailHold 为一轮的尾部扣住：最后一个句子边界之后的残句先不放行，这一轮被内容拦截、判定按阶梯续写时丢掉（drop），其余结局照常放出（release）。
// 句子边界与接缝规则 2 共用一套判定（seam.go 的 eachSentenceBoundary）；代码栅栏内只认换行。为 nil 时（这一轮不扣）各方法直通
type tailHold struct {
	// pending 为还没放行的残句（从一个句子边界开始；skip 时为空）
	pending strings.Builder
	// template 为扣住正文所在事件的其他字段（Text、ThoughtSignature 清空，放出的部分沿用）；signature 为扣住的正文带着、还没交出的思考签名
	// （只随放出的第一段交出；整段丢掉时单独交出，见 drop）
	template  Event
	signature string
	// fence 为已放行正文当前这一行开始时的代码栅栏状态（栅栏内只认换行），line 为这一行已放行的部分（逐行维护栅栏，规则见 nextFence）
	fence string
	line  strings.Builder
	// skip 为扣住的正文没有停在句子边界上就整段放出了（残句超过 rollbackWindow，或之后是别的内容）：到下一个句子边界之前直通；lead 为这时已放行
	// 正文末尾可能与之后的正文接成边界的字符（句末符号、ASCII 句点或换行，见 leadAfter），找边界时接在新正文前面
	skip bool
	lead string
}

// newTailHold 新建一轮的尾部扣住：on 为这一轮要扣（见 tailHoldWanted），fence 为这一轮开始时本条回复已有正文结束时仍打开的代码栅栏
// （与结束标记过滤器同值，见 openFence），written 为之前各轮放行的正文（只看末尾：以句末符号结尾时，这一轮开头的右引号、右括号属于前一句，
// 照常放行）。不扣时返回 nil
func newTailHold(on bool, fence string, written string) *tailHold {
	if !on || tailHoldDisabled.Load() {
		return nil
	}
	hold := &tailHold{fence: fence}
	hold.lead = hold.leadAfter(written[max(len(written)-utf8.UTFMax*8, 0):])
	return hold
}

// forward 处理一个放行的事件：正文扣住最后一个句子边界之后的残句，其余放行给 pass；非正文事件（思考、调用、代码执行、来源、引用、媒体、独立签名）
// 先放出扣住的正文、再放行它，所以回退不越过代码执行片段，搜索来源的位置也不受影响
func (t *tailHold) forward(event Event, pass func(Event) error) error {
	if t == nil {
		return pass(event)
	}
	if event.Kind != EventText || event.Text == "" {
		if err := t.release(pass); err != nil {
			return err
		}
		return pass(event)
	}
	if event.ThoughtSignature != "" && t.pending.Len() > 0 {
		// 带签名的正文：签名属于这个事件，先放出扣住的部分，再以这个事件为模板
		if err := t.release(pass); err != nil {
			return err
		}
	}
	if t.pending.Len() == 0 {
		t.template, t.signature = event, event.ThoughtSignature
		t.template.Text, t.template.ThoughtSignature = "", ""
	}
	t.pending.WriteString(event.Text)
	return t.settle(pass, false)
}

// settle 放行扣住正文里最后一个句子边界之前的部分，残句继续扣住；final 为这一轮不再有正文（末尾的边界算数）。没有停在边界上的直通（skip）时
// 没有遇到边界就整段放行；残句超过 rollbackWindow 时整段放出、之后直通
func (t *tailHold) settle(pass func(Event) error, final bool) error {
	text := t.pending.String()
	cut := boundaryIn(text, t.fence, t.line.String(), t.lead, final)
	switch {
	case cut >= 0:
		t.skip, t.lead = false, ""
		t.pending.Reset()
		t.pending.WriteString(text[cut:])
		if err := t.emit(text[:cut], pass); err != nil {
			return err
		}
	case t.skip:
		lead := t.lead + text
		t.pending.Reset()
		if err := t.emit(text, pass); err != nil {
			return err
		}
		t.lead = t.leadAfter(lead)
		return nil
	}
	if !final && t.pending.Len() > rollbackWindow {
		return t.release(pass)
	}
	return nil
}

// release 放出扣住的全部正文（判定之后不按阶梯续写、这一轮照常结束，或之后是别的内容、残句超过窗口）：没有停在句子边界上，之后直通到下一个边界
func (t *tailHold) release(pass func(Event) error) error {
	if t == nil || t.pending.Len() == 0 {
		return nil
	}
	text := t.pending.String()
	lead := t.lead + text
	t.pending.Reset()
	if err := t.emit(text, pass); err != nil {
		return err
	}
	t.skip, t.lead = true, t.leadAfter(lead)
	return nil
}

// end 在这一轮结束时（结束标记过滤器放出扣住的部分之后）处理扣住的正文：keep 为假时全部放出（与不扣时字节相同）；为真（这一轮以阶梯资格原因
// 被拦截、已交出内容、没有调用与媒体）时放行到最后一个句子边界（末尾的边界这时算数），残句留着等判定之后决定去留（drop 或 release）
func (t *tailHold) end(pass func(Event) error, keep bool) error {
	if t == nil || t.pending.Len() == 0 {
		return nil
	}
	if !keep {
		return t.release(pass)
	}
	return t.settle(pass, true)
}

// drop 丢掉扣住的残句（判定按阶梯续写：从上一个完整句子接着写），返回丢掉的字节数。残句带着还没交出的思考签名时单独交出签名（照结束标记
// 过滤器 deliverPart 的写法，签名不丢）
func (t *tailHold) drop(pass func(Event) error) (int, error) {
	if t == nil {
		return 0, nil
	}
	dropped := t.pending.Len()
	t.pending.Reset()
	signature := t.signature
	t.signature = ""
	if signature != "" {
		return dropped, pass(Event{Kind: EventThoughtSignature, ThoughtSignature: signature, ProviderModel: t.template.ProviderModel})
	}
	return dropped, nil
}

// discard 作废扣住的部分，不放出也不交出签名（接缝规则 4 从头重写：整轮作废。按构造这时接缝还扣着这一轮的开头，这里为空，只是兜底）
func (t *tailHold) discard() {
	if t != nil {
		t.pending.Reset()
		t.signature = ""
	}
}

// pendingBytes 返回扣住的残句字节数
func (t *tailHold) pendingBytes() int {
	if t == nil {
		return 0
	}
	return t.pending.Len()
}

// emit 放行一段正文（沿用模板的字段，还没交出的签名随这一段交出），更新所在行与代码栅栏的状态
func (t *tailHold) emit(text string, pass func(Event) error) error {
	if text == "" {
		return nil
	}
	event := t.template
	event.Text = text
	event.ThoughtSignature, t.signature = t.signature, ""
	for rest := text; ; {
		head, tail, found := strings.Cut(rest, "\n")
		t.line.WriteString(head)
		if !found {
			break
		}
		t.fence = nextFence(t.line.String(), t.fence)
		t.line.Reset()
		rest = tail
	}
	return pass(event)
}

// leadAfter 返回已放行正文 text（末尾）之后找边界要接在新正文前面的字符：以换行结尾为换行；代码栅栏内只认换行，没有；栅栏外去掉末尾的右引号、
// 右括号之后以句末符号结尾时为这个符号（新正文开头是别的字符时接缝就是边界，是右引号、右括号时边界在它们之后）；以 ASCII 句点结尾时为句点
// （新正文以空白开头时接缝是边界）
func (t *tailHold) leadAfter(text string) string {
	if strings.HasSuffix(text, "\n") {
		return "\n"
	}
	if t.fence != "" {
		return ""
	}
	trimmed := strings.TrimRightFunc(text, func(r rune) bool { return strings.ContainsRune(sentenceClosers, r) })
	last, _ := utf8.DecodeLastRuneInString(trimmed)
	switch {
	case trimmed == "":
		return ""
	case strings.ContainsRune("。！？!?…\n", last):
		return string(last)
	case last == '.' && len(trimmed) == len(text):
		return "."
	}
	return ""
}

// boundaryIn 返回 text 里可以放行到的位置：最后一个句子边界的偏移（lead 与 text 的接缝本身是边界时为 0），没有时为 -1。fence 为 text 开头所在
// 这一行的代码栅栏状态，line 为这一行在 text 之前已放行的部分，之后逐行按 nextFence 更新；同一栅栏状态的连续各行一起判定（栅栏外换行之后的右引号、
// 右括号属于前一句，栅栏内只认换行、换行之后的括号属于下一行代码），lead 见 tailHold.lead。final 为之后不再有正文：末尾的边界算数；否则栅栏外末尾
// 的边界还可能被随后的右引号、右括号延长，先不算。所以放行到哪里只取决于正文本身，与上游怎么切块无关
func boundaryIn(text, fence, line, lead string, final bool) int {
	best := -1
	for offset := 0; offset < len(text); {
		fenced := fence != ""
		rest := text[offset:]
		run := len(rest)
		for start := 0; ; {
			newline := strings.IndexByte(rest[start:], '\n')
			if newline < 0 {
				break
			}
			end := start + newline
			fence = nextFence(line+rest[start:end], fence)
			line, start = "", end+1
			if (fence != "") != fenced {
				run = start
				break
			}
		}
		eachSentenceBoundary(lead+rest[:run], fenced, func(end int) {
			end -= len(lead)
			if end < 0 || !final && !fenced && offset+end == len(text) {
				return
			}
			best = offset + end
		})
		offset, lead = offset+run, ""
	}
	return best
}

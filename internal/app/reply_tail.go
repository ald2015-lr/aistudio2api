package app

import "github.com/Mag1cFall/AIStudio2API/internal/replytail"

// 回复的结尾形态（抗截断的观测，账本 tail、tail_kind 列与 request.finished 的同名字段，见 docs/anti-truncation.md 3.17）由叶子包
// internal/replytail 判断（取值与规则见那里的包注释）。在 forwardEvents 里与回复指纹一起算，不保存正文：tail 为 v1 口径（末尾 2 KB 与
// 栅栏行的奇偶，不看预填充），tail_kind 为新口径（全文的栅栏与标签状态，接上客户端预填充，open 细分 19 类）

// replyOutcome 为转发给下游的回复的观测：delivered 为已交给下游正文、思考或调用（见 deliversContent），bytes 为可见正文字节数，
// shape 用于结尾形态
type replyOutcome struct {
	delivered bool
	bytes     int64
	shape     *replytail.Shape
}

// newReplyOutcome 创建一个空的观测：prefill 为客户端预填充（或“继续”）的那条模型消息的正文（generationDiagnostics.replyPrefill），
// 本条回复接在它后面写，只用于 tail_kind
func newReplyOutcome(prefill string) *replyOutcome {
	return &replyOutcome{shape: replytail.New(prefill)}
}

// write 记下一段可见正文
func (outcome *replyOutcome) write(text string) {
	outcome.bytes += int64(len(text))
	outcome.shape.Write(text)
}

// noteCall 记下正文之后交给下游一个客户端函数调用（tail_kind 的 call）
func (outcome *replyOutcome) noteCall() {
	outcome.shape.NoteCall()
}

// tail 返回结尾形态：空串、fence、tag、end 或 open（replytail.Shape.LegacyTail，账本 tail 列的口径）
func (outcome *replyOutcome) tail() string {
	return outcome.shape.LegacyTail()
}

// kind 返回新口径的结尾形态（replytail.Shape.Kind，账本 tail_kind 列的取值），没有正文时为空串
func (outcome *replyOutcome) kind() string {
	return outcome.shape.Kind()
}

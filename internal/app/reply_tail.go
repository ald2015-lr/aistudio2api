package app

import "github.com/Mag1cFall/AIStudio2API/internal/replytail"

// 回复的结尾形态（抗截断第 1 步的观测，账本 tail 列与 request.finished 的 tail，见 docs/anti-truncation.md 3.17）由叶子包
// internal/replytail 判断（取值与规则见那里的包注释）。在 forwardEvents 里与回复指纹一起算：只保留可见正文的末尾 2 KB 与栅栏行
// （```）的奇偶，不保存正文

// replyOutcome 为转发给下游的回复的观测：delivered 为已交给下游正文、思考或调用（见 deliversContent），bytes 为可见正文字节数，
// shape 用于结尾形态
type replyOutcome struct {
	delivered bool
	bytes     int64
	shape     *replytail.Shape
}

// newReplyOutcome 创建一个空的观测
func newReplyOutcome() *replyOutcome {
	return &replyOutcome{shape: replytail.New()}
}

// write 记下一段可见正文
func (outcome *replyOutcome) write(text string) {
	outcome.bytes += int64(len(text))
	outcome.shape.Write(text)
}

// tail 返回结尾形态：空串、fence、tag、end 或 open（replytail.Shape.LegacyTail，账本 tail 列的口径）
func (outcome *replyOutcome) tail() string {
	return outcome.shape.LegacyTail()
}

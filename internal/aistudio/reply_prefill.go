package aistudio

// PrefillText 返回客户端预填充（或“继续”）的那条模型消息的正文（不含思考），没有时为空：本条回复接在它后面写。与续写循环的 replyStart
// 同一口径；生成服务按它给结尾形态的新口径（账本 tail_kind，internal/replytail）接上代码块与标签的状态
func PrefillText(contents []Content) string {
	return prefillText(contents)
}

package aistudio

import "strings"

// 完成帧 stop 之后流尾报错（抗截断判定表第 15 行，见 docs/anti-truncation.md 3.4）
//
// 上游先以 stop 结束生成（完成帧带结束原因与用量，回答已经完整），之后的流尾 google.rpc 状态又不为 0（5xx、429 等）。原先流尾错误先于
// 完成帧校验返回，已经完整的回答对客户端是一条流内错误（非流式为 5xx，内容丢掉）。抗截断范围内的请求（建出了续写计划，见 continuation.go）
// 改按正常完成：结束事件照常交给客户端，流尾错误挂在结束事件的 CompletedTrailer 上，生成服务写一行 WARN、写进请求日志与用量账本的
// 错误详情（独立的前缀，不复用“函数调用之后”的写法，见 trailing.go），照流内错误的规则处理账号状态；不续写。
// 完成帧之后又交出了内容、结束原因不是 stop（max_tokens、other 等）时不放宽，照旧按流尾错误处理（续写循环按判定表处理）；完成帧 stop
// 而这一轮还没有可见正文、工具调用或媒体（空回复、只有思考），或第一轮还没向下游交出内容时同样不放宽（续写循环把流尾错误还原，交出前
// 原样交回，由 Generate 与 app 层照原来的规则换号、冷却）。完成帧 stop 之后流尾读到一半出错（不是上游的流尾状态）按读流中断处理
// （见 stream_break.go）。
// 续写循环里按完成帧的其他结束原因如实结束、或照上游结束时（明确拦截、读不出的结束原因、写到上限不再续写，判定表第 16 行等），之后的
// 流尾错误同样挂在结束事件上（Finish 为那个结束原因），生成服务照流内错误处理账号状态；策略提示帧嫌疑压住第 15 行改按 max_tokens 体面结束时
// 结束事件也带着它（第 21 行只改客户端看到的结束方式）。范围外的请求与原来完全相同。
// Build 通道（第 4 步起）对所有请求都按这里处理完成 chunk stop 之后的流尾错误（解码器记在 BuildStreamDecoder.trailerAfterStop）：普通请求经
// settleBuildStreamBreak 在回答确实已经交出时交回 *CompletedTrailerError、由 Generate 挂到结束事件上，long-、full- 请求与 Playground 一样在续写循环里判断

// CompletedTrailerError 为完成帧之后的流尾错误：Err 为流尾解码出的上游错误（*RPCError，或流尾之后的其他错误）；Finish 为完成帧的
// 结束原因（空为 stop：回答已完整，判定表第 15 行）
type CompletedTrailerError struct {
	Err    error
	Finish string
}

func (e *CompletedTrailerError) Error() string {
	text := "回答已完整（完成帧 stop），之后流尾报错"
	if e.Finish != "" && e.Finish != "stop" {
		text = "上游已结束生成（完成帧 " + e.Finish + "），之后流尾报错"
	}
	if e.Err == nil {
		return text
	}
	return text + ": " + strings.TrimSpace(e.Err.Error())
}

func (e *CompletedTrailerError) Unwrap() error {
	return e.Err
}

// completedTrailer 判断流尾错误可以按回答已完整处理（DecodeGenerateStream 调用）：解码器接受（acceptCompletedTrailer，抗截断范围内）、
// 本轮已经以 stop 完成（见 stopCompleted）。这一轮有没有可见正文、是否已向下游交出由续写循环再判断（见 decodeRounds）
func (d *FrameDecoder) completedTrailer() bool {
	return d.acceptCompletedTrailer && d.stopCompleted()
}

// stopCompleted 判断本轮已经以 stop 完成：完成帧带能识别的结束原因 stop（不是官网续写要求下一轮，也不是补出的 unspecified），
// 完成帧之后没有再交出内容
func (d *FrameDecoder) stopCompleted() bool {
	return d.finished && !d.continuationRequired && !d.finishPadded && d.finishCode == 1 && !d.outputAfterFinish
}

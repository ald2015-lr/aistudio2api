package aistudio

import "io"

// stickyReadError 记住流式响应正文第一次读出的错误（io.EOF 除外），之后每次读都返回同一个错误；干净结束照旧返回 io.EOF。
//
// 浏览器通道的响应体（camoufoxnative 的 protectedResponseBody）读出错误时只报一次，之后返回 io.EOF；encoding/json 的 Decoder.More
// 在两帧之间读到错误时只返回 false、把错误丢掉，紧接着的 Token 再读，拿到的就是 io.EOF。于是页面读流报错（TypeError: NetworkError…）、
// BiDi 连接断开、浏览器 60 秒没有回应，只要落在两帧之间，都报成“协议位置 $[0]: EOF”，与上游干净收流分不开，账本与日志里看不到真实原因。
// 包一层之后 Token 读到的是原错误：协议错误里带原文（$[0]: <原错误>），错误链上也是原错误。
// WAA_BACKEND=go 的 HTTP/2 正文出错后本来就一直返回同一个错误，包了没有变化
type stickyReadError struct {
	source io.Reader
	err    error
}

func newStickyReadError(source io.Reader) io.Reader {
	return &stickyReadError{source: source}
}

// Read 只由解码协程调用（取消时关闭的是底层正文，不经这里）
func (reader *stickyReadError) Read(buffer []byte) (int, error) {
	if reader.err != nil {
		return 0, reader.err
	}
	count, err := reader.source.Read(buffer)
	if err != nil && err != io.EOF {
		reader.err = err
	}
	return count, err
}

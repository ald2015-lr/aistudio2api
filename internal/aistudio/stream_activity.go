package aistudio

import (
	"context"
	"io"
)

type streamActivityContextKey struct{}

type streamActivityReader struct {
	source io.Reader
	notify func(int)
}

// ContextWithStreamActivityObserver 记录上游响应体实际到达的字节
func ContextWithStreamActivityObserver(ctx context.Context, observer func(int)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, streamActivityContextKey{}, observer)
}

// streamSource 包装流式响应正文交给解码器：先记住第一次读出的非 EOF 错误（见 stickyReadError，帧间的读错误不再被改写成 EOF），
// 再统计实际到达的字节。GenerateContent（含重新生成与 Build 通道）、long- 续写的各轮与 Interaction 都经这里，camoufox 与 go 两种后端相同
func streamSource(ctx context.Context, body io.Reader) io.Reader {
	return observeStreamActivity(ctx, newStickyReadError(body))
}

func observeStreamActivity(ctx context.Context, source io.Reader) io.Reader {
	observer, _ := ctx.Value(streamActivityContextKey{}).(func(int))
	if observer == nil {
		return source
	}
	return &streamActivityReader{source: source, notify: observer}
}

func (reader *streamActivityReader) Read(buffer []byte) (int, error) {
	count, err := reader.source.Read(buffer)
	if count > 0 {
		reader.notify(count)
	}
	return count, err
}

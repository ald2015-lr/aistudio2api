package aistudio

import (
	"context"
	"time"
)

// InlineMediaTiming 为一次内联附件上传的分项耗时（参照原项目 Mag1cFall/AIStudio2API v0.3.17 的 InlineMediaTiming，字段按本服务的
// 上传流程取）：Token 为换 Drive token（GenerateAccessToken），Upload 为全部附件并发上传到全部返回，Bind 为绑定资源与写回账户状态，
// Uploaded 为上传并绑定的附件数。只在附件真的上传成功、改写为 Drive 文件引用时由 UploadInlineMediaToLease 写入；Build 通道、
// 记着 Drive 不可用或存储空间已满（记忆命中）、Drive 未授权、存储空间已满、上传或绑定失败时都不写，Uploaded 保持 0
type InlineMediaTiming struct {
	Token    time.Duration
	Upload   time.Duration
	Bind     time.Duration
	Uploaded int
}

type inlineMediaTimingContextKey struct{}

// ContextWithInlineMediaTiming 把内联附件的分项耗时记录挂到 context 上：app 层调用 UploadInlineMediaToLease 前挂上，返回后读出写日志
func ContextWithInlineMediaTiming(ctx context.Context, timing *InlineMediaTiming) context.Context {
	if timing == nil {
		return ctx
	}
	return context.WithValue(ctx, inlineMediaTimingContextKey{}, timing)
}

// InlineMediaTimingFromContext 返回 context 上的分项耗时记录，没有时为 nil
func InlineMediaTimingFromContext(ctx context.Context) *InlineMediaTiming {
	if ctx == nil {
		return nil
	}
	timing, _ := ctx.Value(inlineMediaTimingContextKey{}).(*InlineMediaTiming)
	return timing
}

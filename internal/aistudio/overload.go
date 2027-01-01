package aistudio

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// 模型过载：上游 503、协议错误码 14（google.rpc.Code UNAVAILABLE）。
//
// 线上两种文案（“This model is currently experiencing high demand…”与“The service is currently unavailable.”）都是码 14，
// 响应头 503 与 HTTP 200 加流尾 [14,…] 两种形式在 Playground、Build、Interaction 三个通道解码后都是 RPCError{StatusCode:503, Code:14}
// （响应头见 validateRPCResponse → DecodeRPCError，流尾见 trailerError，码 14 经 interactionStatusHTTP 换算为 503）。
// 这里只负责识别、对外包装的错误类型与同账号重发的策略接口；按（分区，模型）的判定、刹车与换号规则在 app 层（见 app/overload_guard.go）。
// 只认码 14，不看文案（以后的新文案照样识别）：其他 5xx（500/码 13 可能与请求内容有关、504/码 4 与长请求有关）、读不出错误体的 503
// （ResponseReadError）、没有协议错误码的 503 或 HTML 错误页（多半是中间代理或出口的问题）、页面级 NetworkError、429（账号额度）、
// Build 停用（PROXY_GENERATION_DISABLED，按 Build 暂停处理，见 build_pause.go）与 Interaction 最终状态 4（502、没有协议错误码）都不算

// modelOverloadCode 为模型过载的协议错误码（google.rpc.Code UNAVAILABLE）
const modelOverloadCode = 14

// ModelOverloadFailure 判断上游错误是否为模型过载：错误链上有协议错误码 14 的 RPCError（响应头与流尾两种形式相同；经 %w、errors.Join
// 或 ModelOverloadedError 包装后同样成立）。Build 停用（PROXY_GENERATION_DISABLED）即使带着码 14 也不算，交给 Build 暂停处理
func ModelOverloadFailure(err error) bool {
	var rpcError *RPCError
	if err == nil || !errors.As(err, &rpcError) {
		return false
	}
	return rpcError.Code == modelOverloadCode && !rpcError.buildGenerationDisabled()
}

// ModelOverloadVariant 返回模型过载的文案变体，只写日志：文案含 high demand 为 high_demand，含 unavailable 为 unavailable，
// 其他为 other；不是模型过载时为空
func ModelOverloadVariant(err error) string {
	if !ModelOverloadFailure(err) {
		return ""
	}
	var rpcError *RPCError
	errors.As(err, &rpcError)
	message := strings.ToLower(rpcError.Message)
	switch {
	case strings.Contains(message, "high demand"):
		return "high_demand"
	case strings.Contains(message, "unavailable"):
		return "unavailable"
	default:
		return "other"
	}
}

// ModelOverloadKind 为模型过载结束请求的三种情形，账本文案按它区分（见 ModelOverloadedError.Error）
type ModelOverloadKind uint8

const (
	// ModelOverloadKindPaused 为刹车拒绝：该模型在请求能用到的全部分区都在刹车中，请求没有发往上游
	ModelOverloadKindPaused ModelOverloadKind = iota + 1
	// ModelOverloadKindFastFail 为过载快速失败：刹车中、过载收紧中或试探请求遇到过载后按收紧规则不再换号
	ModelOverloadKindFastFail
	// ModelOverloadKindExhausted 为换号用尽仍过载：正常状态下按原有规则换号用尽（连续失败上限、号池账号数等），最后一次仍是过载
	ModelOverloadKindExhausted
)

// modelOverloadPrefixes 为各情形错误文案的开头：账本、运行日志与诊断脚本（tools/diag_busy.sh）按它分类，后两类另保留上游原文里的
// “协议错误码 14”，现有统计照样认得；刹车拒绝没有发往上游，不含这段原文，单独计数
var modelOverloadPrefixes = map[ModelOverloadKind]string{
	ModelOverloadKindPaused:    "模型过载刹车中，未发往上游",
	ModelOverloadKindFastFail:  "模型过载快速失败",
	ModelOverloadKindExhausted: "换号用尽仍过载",
}

// ModelOverloadedError 表示请求因模型过载结束：刹车拒绝、过载快速失败或换号用尽仍过载（Kind）。对外由 API 层统一按 503 UNAVAILABLE、
// 官方过载文案（“The model is overloaded. Please try again later.”）返回，带 Retry-After 与 X-AIStudio2API-Reason
// （刹车拒绝为 model_overload_pause，其余为 model_overloaded）；Error 返回的中文文本只进管理日志与账本
type ModelOverloadedError struct {
	Kind  ModelOverloadKind
	Model string
	// Pool 为请求号池（日志写 /pro、/ultra、默认）
	Pool PoolScope
	// Partition 为判定键的分区（普通、Ultra、Pro）；刹车拒绝时为最早可以恢复的分区
	Partition PoolScope
	// Until 为建议重试的时刻（Retry-After 按它计算）
	Until time.Time
	// Braking 为 Until 是刹车给出的恢复时刻（键在刹车中：刹车拒绝、刹车中快速失败或换号用尽，重试也会被拒绝）。按 MODEL_FALLBACKS 改用的
	// 目标模型以过载结束时只有这时 Until 参与最终 429 的 Retry-After；正常状态与只收紧时的 5s、15s 不参与，与功能关闭时相同
	Braking bool
	// Detail 为中文摘要（号池、模型、分区、原因、本请求过载次数等），接在情形开头之后
	Detail string
	// Cause 为最后一次上游过载（可能并入了清理错误）；刹车拒绝没有发往上游，为 nil
	Cause error
}

// Error 返回中文文本：情形开头 + " | " + Detail，有 Cause 时再接 "：" + 上游错误原文
func (e *ModelOverloadedError) Error() string {
	text := modelOverloadPrefixes[e.Kind]
	if text == "" {
		text = "模型过载"
	}
	if e.Detail != "" {
		text += " | " + e.Detail
	}
	if e.Cause != nil {
		text += "：" + e.Cause.Error()
	}
	return text
}

// Unwrap 返回最后一次上游过载（刹车拒绝为 nil）
func (e *ModelOverloadedError) Unwrap() error {
	return e.Cause
}

// RetryAt 返回建议重试的时刻
func (e *ModelOverloadedError) RetryAt() time.Time {
	return e.Until
}

// HTTPStatus 返回模型过载对应的公开状态码
func (e *ModelOverloadedError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

// ModelOverloadPaused 判断错误是否为刹车拒绝（请求没有发往上游）：账本据此记 overload_paused
func ModelOverloadPaused(err error) bool {
	var overloaded *ModelOverloadedError
	return err != nil && errors.As(err, &overloaded) && overloaded.Kind == ModelOverloadKindPaused
}

// OverloadPolicy 为同账号重发（客户端还没收到内容时流尾 5xx 在同账号原样重发，见 generate.go 的重新生成循环）遇到模型过载时的策略，
// 由 app 层每次尝试挂在 context 上；没有挂（功能关闭）时重发逻辑与原先逐字节相同
type OverloadPolicy interface {
	// AllowSameAccountResend 为假时流尾的模型过载不在同账号重发，直接交出错误、按 app 层的换号规则处理（不占重新生成次数）
	AllowSameAccountResend() bool
	// ObserveResend 在决定同账号重发之后、真正重发之前调用，记一次被放弃的过载（elapsed 为这次发送的耗时）；
	// 最后一次过载由 app 层的换号规则记，不在这里重复
	ObserveResend(err *RPCError, elapsed time.Duration)
	// ObserveDiscard 在非流式交出前扣住的输出因模型过载整段丢弃时调用（见 reply_hold.go），早于重发的判断：这次发送的过载发生在输出中途，
	// 之后记它（ObserveResend，或 app 层的换号规则）时只计入过载比例，不计入过载耗时的估计（那是流式请求判断扣住响应头的时间够不够再试一次用的，
	// 输出中途的过载与它无关）
	ObserveDiscard()
	// ObserveHeld 在非流式交出前扣住一次发送的第一个事件时（见 reply_hold.go）、交出 EventReplyHeld 之前同步调用：上游已经响应，这次发送在收到
	// 首个上游事件时的成功还没交给 app 层。app 层据此保证这次发送的成功先于之后的重发判断（AllowSameAccountResend）与它自己的过载
	// （ObserveResend）记入判定（这两个与 EventReplyHeld 分处两个协程，没有别的先后）
	ObserveHeld()
}

type overloadPolicyKey struct{}

// ContextWithOverloadPolicy 把同账号重发的过载策略放进尝试的 context；policy 为 nil 时原样返回
func ContextWithOverloadPolicy(ctx context.Context, policy OverloadPolicy) context.Context {
	if policy == nil {
		return ctx
	}
	return context.WithValue(ctx, overloadPolicyKey{}, policy)
}

// OverloadPolicyFromContext 返回尝试 context 里的过载策略；没有挂时为 nil
func OverloadPolicyFromContext(ctx context.Context) OverloadPolicy {
	if ctx == nil {
		return nil
	}
	policy, _ := ctx.Value(overloadPolicyKey{}).(OverloadPolicy)
	return policy
}

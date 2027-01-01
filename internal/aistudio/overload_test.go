package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 模型过载（上游 503、协议错误码 14，见 overload.go）的识别、文案变体、对外包装与同账号重发策略接口的测试

const (
	overloadHighDemand  = "This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later."
	overloadUnavailable = "The service is currently unavailable."
)

// overloadHeaderError 经 validateRPCResponse 解码响应头为 status 的错误响应
func overloadHeaderError(t *testing.T, status int, body string) error {
	t.Helper()
	_, err := validateRPCResponse("GenerateContent", &RPCResponse{
		StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)),
	})
	if err == nil {
		t.Fatalf("HTTP %d 应返回错误", status)
	}
	return err
}

// TestModelOverloadRecognition 只认协议错误码 14：响应头 503（独立状态与流式封装两种形状）、Playground、Build 与 Interaction 的流尾 [14,…]
// 都识别，经 %w、errors.Join 包装后同样识别；high demand 与 service unavailable 两种文案相同
func TestModelOverloadRecognition(t *testing.T) {
	for _, message := range []string{overloadHighDemand, overloadUnavailable} {
		status := `[14,"` + message + `"]`
		cases := map[string]error{
			"响应头 503":       overloadHeaderError(t, http.StatusServiceUnavailable, status),
			"响应头 503（流式封装）": overloadHeaderError(t, http.StatusServiceUnavailable, `[null,`+status+`]`),
			"Playground 流尾": DecodeGenerateStream(strings.NewReader(`[[],`+status+`]`), NewFrameDecoder(), func(Event) error { return nil }),
			"Build 流尾": DecodeBuildStream(strings.NewReader(`[[],`+status+`]`), &BuildStreamDecoder{},
				func(Event) error { return nil }),
			"Interaction 流尾":           DecodeInteractionStream(strings.NewReader(`[[],`+status+`]`), func(Event) error { return nil }),
			"Build trailerError":       trailerError(buildProxyStreamedMethod, json.RawMessage(status), nil),
			"Interaction trailerError": trailerError(interactionMethod, json.RawMessage(status), nil),
		}
		for name, err := range cases {
			var rpcError *RPCError
			if !errors.As(err, &rpcError) || rpcError.StatusCode != http.StatusServiceUnavailable || rpcError.Code != 14 {
				t.Fatalf("%s：应解码为 503、码 14 的 RPCError，得到 %T %v", name, err, err)
			}
			for _, wrapped := range []error{err, fmt.Errorf("包装: %w", err), errors.Join(errors.New("清理失败"), err)} {
				if !ModelOverloadFailure(wrapped) {
					t.Fatalf("%s：应识别为模型过载：%v", name, wrapped)
				}
			}
		}
	}
}

// TestModelOverloadExclusions 不认：没有协议错误码的 503（HTML 错误页）、读不出错误体的 503、500/码 13、504/码 4、429/码 8、
// 页面级 NetworkError、Build 停用（PROXY_GENERATION_DISABLED，即使带着码 14）、Interaction 最终状态 4（502、没有协议错误码，
// 原因里有 high demand 也不认）、取消与超时、nil
func TestModelOverloadExclusions(t *testing.T) {
	_, readErr := validateRPCResponse("GenerateContent", brokenErrorResponse(http.StatusServiceUnavailable, syscall.ECONNRESET))
	cases := map[string]error{
		"无码 503（HTML）": overloadHeaderError(t, http.StatusServiceUnavailable, "<html><body>503 Service Unavailable</body></html>"),
		"无码 503（空体）":   overloadHeaderError(t, http.StatusServiceUnavailable, ""),
		"读不出错误体的 503":  readErr,
		"500/13":       overloadHeaderError(t, http.StatusInternalServerError, `[13,"Internal error encountered."]`),
		"504/4":        overloadHeaderError(t, http.StatusGatewayTimeout, `[4,"Deadline expired before operation could complete."]`),
		"429/8":        overloadHeaderError(t, http.StatusTooManyRequests, `[8,"Resource has been exhausted (e.g. check quota)."]`),
		"429 流尾":       trailerError(buildProxyStreamedMethod, json.RawMessage(`[8,"Resource has been exhausted (e.g. check quota)."]`), nil),
		"NetworkError": fmt.Errorf("发送 AI Studio GenerateContent: %w", errors.New("TypeError: NetworkError when attempting to fetch resource.")),
		"Build 停用": DecodeBuildStream(strings.NewReader(`[[],[3,"PROXY_GENERATION_DISABLED: streamGenerateContent is not supported"]]`),
			&BuildStreamDecoder{}, func(Event) error { return nil }),
		"Build 停用（码 14）": trailerError(buildProxyStreamedMethod,
			json.RawMessage(`[14,"PROXY_GENERATION_DISABLED: streamGenerateContent is not supported"]`), nil),
		"interaction failed": interactionFailedError(json.RawMessage(`[[14,"`+overloadHighDemand+`"]]`), nil),
		"取消":                 context.Canceled,
		"超时":                 fmt.Errorf("等待上游: %w", context.DeadlineExceeded),
		"nil":                nil,
	}
	for name, err := range cases {
		if ModelOverloadFailure(err) {
			t.Fatalf("%s 不应识别为模型过载：%v", name, err)
		}
		if variant := ModelOverloadVariant(err); variant != "" {
			t.Fatalf("%s 不是模型过载，变体应为空，得到 %q", name, variant)
		}
	}
	var rpcError *RPCError
	if !errors.As(cases["interaction failed"], &rpcError) || rpcError.StatusCode != http.StatusBadGateway || rpcError.Code != 0 ||
		!strings.Contains(rpcError.Message, "high demand") {
		t.Fatalf("Interaction 最终状态 4 应为 502、没有协议错误码、原因保留在文案里：%#v", cases["interaction failed"])
	}
}

// TestModelOverloadVariant 文案变体只写日志：high demand、unavailable，其余为 other（不区分大小写）
func TestModelOverloadVariant(t *testing.T) {
	for message, want := range map[string]string{
		overloadHighDemand:                 "high_demand",
		"Model is under HIGH DEMAND":       "high_demand",
		overloadUnavailable:                "unavailable",
		"Backend overloaded, retry later.": "other",
		"":                                 "other",
	} {
		err := &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: message}
		if got := ModelOverloadVariant(fmt.Errorf("包装: %w", err)); got != want {
			t.Fatalf("文案 %q 的变体 = %q，期望 %q", message, got, want)
		}
	}
}

// TestModelOverloadedError 三种情形的中文文案开头、Detail 与上游原文的拼接、Unwrap 到上游 RPCError、RetryAt、HTTPStatus 与 errors.As 链；
// ModelOverloadPaused 只认刹车拒绝
func TestModelOverloadedError(t *testing.T) {
	until := time.Date(2026, 12, 7, 15, 3, 25, 0, time.UTC)
	upstream := &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: overloadHighDemand,
		RetryDelay: 12 * time.Second}
	for _, test := range []struct {
		kind   ModelOverloadKind
		cause  error
		prefix string
		paused bool
	}{
		{kind: ModelOverloadKindPaused, prefix: "模型过载刹车中，未发往上游 | 号池=/pro", paused: true},
		{kind: ModelOverloadKindFastFail, cause: upstream, prefix: "模型过载快速失败 | 号池=/pro"},
		{kind: ModelOverloadKindExhausted, cause: errors.Join(upstream, errors.New("释放租约失败")), prefix: "换号用尽仍过载 | 号池=/pro"},
	} {
		err := &ModelOverloadedError{Kind: test.kind, Model: "gemini-test-overload", Pool: PoolScopePro, Partition: PoolScopePro,
			Until: until, Detail: "号池=/pro | 模型=gemini-test-overload | 分区=Pro", Cause: test.cause}
		text := err.Error()
		if !strings.HasPrefix(text, test.prefix) {
			t.Fatalf("情形 %d 的文案 = %q，期望以 %q 开头", test.kind, text, test.prefix)
		}
		if err.RetryAt() != until || err.HTTPStatus() != http.StatusServiceUnavailable {
			t.Fatalf("情形 %d：RetryAt=%v HTTPStatus=%d", test.kind, err.RetryAt(), err.HTTPStatus())
		}
		wrapped := fmt.Errorf("生成重试: %w", err)
		var overloaded *ModelOverloadedError
		if !errors.As(wrapped, &overloaded) || overloaded != err {
			t.Fatalf("情形 %d：errors.As 应取回包装错误", test.kind)
		}
		if got := ModelOverloadPaused(wrapped); got != test.paused {
			t.Fatalf("情形 %d：ModelOverloadPaused = %v，期望 %v", test.kind, got, test.paused)
		}
		var rpcError *RPCError
		switch {
		case test.cause == nil:
			// 刹车拒绝没有发往上游：没有原文、不含“协议错误码 14”，账本与诊断脚本单独计数
			if errors.As(err, &rpcError) || err.Unwrap() != nil || strings.Contains(text, "协议错误码") || ModelOverloadFailure(err) {
				t.Fatalf("刹车拒绝不应带上游错误：%q", text)
			}
		default:
			// 后两类保留上游原文（含“协议错误码 14”），现有统计照样认得；Unwrap 到上游 RPCError
			if !errors.As(wrapped, &rpcError) || rpcError != upstream || !strings.Contains(text, "：AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: ") {
				t.Fatalf("情形 %d 应保留并能取回上游原文：%q", test.kind, text)
			}
			if !ModelOverloadFailure(err) {
				t.Fatalf("情形 %d 的错误链上有码 14，ModelOverloadFailure 应为真", test.kind)
			}
		}
	}
	// 没有 Detail 时只有开头（与上游原文）
	if text := (&ModelOverloadedError{Kind: ModelOverloadKindExhausted, Cause: upstream}).Error(); !strings.HasPrefix(text, "换号用尽仍过载：AI Studio") {
		t.Fatalf("没有 Detail 的文案 = %q", text)
	}
	if ModelOverloadPaused(nil) || ModelOverloadPaused(upstream) {
		t.Fatal("非包装错误不是刹车拒绝")
	}
}

// overloadPolicyStub 记录调用的同账号重发策略
type overloadPolicyStub struct{ allow bool }

func (stub *overloadPolicyStub) AllowSameAccountResend() bool           { return stub.allow }
func (stub *overloadPolicyStub) ObserveResend(*RPCError, time.Duration) {}
func (stub *overloadPolicyStub) ObserveDiscard()                        {}
func (stub *overloadPolicyStub) ObserveHeld()                           {}

// TestOverloadPolicyContext 策略挂在 context 上、能取回；nil 策略原样返回 context，没有挂时为 nil
func TestOverloadPolicyContext(t *testing.T) {
	base := context.Background()
	if ContextWithOverloadPolicy(base, nil) != base || OverloadPolicyFromContext(base) != nil {
		t.Fatal("nil 策略应原样返回 context，没有挂时取回 nil")
	}
	stub := &overloadPolicyStub{allow: true}
	ctx := ContextWithOverloadPolicy(base, stub)
	if got := OverloadPolicyFromContext(ctx); got != stub || !got.AllowSameAccountResend() {
		t.Fatalf("应取回挂上的策略，得到 %v", got)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if OverloadPolicyFromContext(child) != stub {
		t.Fatal("派生的 context 应继承策略")
	}
	var missing context.Context
	if OverloadPolicyFromContext(missing) != nil {
		t.Fatal("nil context 应返回 nil")
	}
}

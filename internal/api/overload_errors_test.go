package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 模型过载的对外返回（规格 6.1）：刹车拒绝、过载快速失败与换号用尽仍过载一律 503 UNAVAILABLE 与官方过载文案，Retry-After 与消息末尾的重试提示
// 按建议重试时刻；原因头只在这两类 503 上（model_overload_pause、model_overloaded），上游原样的 503 不写；limitReasonFor 先认包装

// overloadRelayKeywords 为中转据以自动禁用渠道的单词与短语：aistudio/tool_contract.go 的 relayDisableWords（按小写子串匹配）与 new-api 默认
// 的 7 条关键词
var overloadRelayKeywords = []string{
	"permission", "denied", "quota", "insufficient", "credit", "balance", "billing", "unauthorized", "authorized", "forbidden",
	"disabled", "deactivated", "suspended", "terminated", "expired", "violation", "restricted", "organization", "apikey",
	"notallowed", "欠费",
	"your credit balance is too low", "this organization has been disabled.", "you exceeded your current quota", "permission denied",
	"the security token included in the request is invalid", "operation not allowed", "your account is not authorized",
}

// overloadTestErrors 返回三种情形的过载错误（建议重试 15s 后）与上游原样的过载
func overloadTestErrors() (map[string]error, *aistudio.RPCError) {
	upstream := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14,
		Message: "This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later."}
	until := time.Now().Add(15 * time.Second)
	return map[string]error{
		LimitReasonOverloadPause: &aistudio.ModelOverloadedError{Kind: aistudio.ModelOverloadKindPaused, Model: "test-model", Until: until,
			Detail: "号池=/pro | 模型=test-model | 分区=Pro（恢复 15:03:25，级别 1）| 本段已拒绝=3"},
		LimitReasonModelOverloaded: &aistudio.ModelOverloadedError{Kind: aistudio.ModelOverloadKindFastFail, Model: "test-model", Until: until,
			Detail: "号池=/pro | 模型=test-model | 分区=Pro | 原因=刹车中遇过载即停", Cause: upstream},
		"exhausted": &aistudio.ModelOverloadedError{Kind: aistudio.ModelOverloadKindExhausted, Model: "test-model", Until: until,
			Detail: "号池=/pro | 模型=test-model | 分区=Pro", Cause: errors.Join(upstream, errors.New("删除临时副本失败"))},
	}, upstream
}

// TestOverloadPublicErrors 三种情形都按 503 UNAVAILABLE、官方过载文案（Kind=overloaded）返回；limitReasonFor 先认包装：包装能 Unwrap 到 RPCError，
// 放在后面会被当成 upstream_quota；刹车拒绝没有上游错误，不显式映射会成为 “The service is currently unavailable.”
func TestOverloadPublicErrors(t *testing.T) {
	errs, upstream := overloadTestErrors()
	for name, err := range errs {
		public := publicErrorFor(err, "test-model")
		if public.Status != http.StatusServiceUnavailable || public.RPC != "UNAVAILABLE" || public.Message != officialOverloadedMessage ||
			public.Kind != publicKindOverloaded {
			t.Fatalf("%s：%+v，期望 503 UNAVAILABLE 与官方过载文案", name, public)
		}
		want := LimitReasonModelOverloaded
		if name == LimitReasonOverloadPause {
			want = LimitReasonOverloadPause
		}
		if reason := limitReasonFor(err); reason != want || reason == LimitReasonUpstreamQuota {
			t.Fatalf("%s：limitReasonFor = %q，期望 %q（不能被当成 upstream_quota）", name, reason, want)
		}
	}
	var rpcError *aistudio.RPCError
	if !errors.As(errs[LimitReasonModelOverloaded], &rpcError) {
		t.Fatal("包装应能 Unwrap 到上游的 RPCError")
	}
	// 上游原样的过载（功能关闭）：映射不变，limitReasonFor 仍按 RPCError 认（只用于 429），503 上不写原因头
	if public := publicErrorFor(upstream, "test-model"); public.Status != http.StatusServiceUnavailable || public.Message != officialOverloadedMessage {
		t.Fatalf("上游原样的过载映射应不变：%+v", public)
	}
	recorder := httptest.NewRecorder()
	setLimitReason(recorder, upstream, http.StatusServiceUnavailable)
	if recorder.Header().Get(LimitReasonHeader) != "" {
		t.Fatal("上游原样的 503 不应写原因头")
	}
	// 其他 503（号池暂时不可用）同样不写；429 照旧
	recorder = httptest.NewRecorder()
	setLimitReason(recorder, aistudio.PoolNotReady("候选账户被其他进程占用", nil), http.StatusServiceUnavailable)
	if recorder.Header().Get(LimitReasonHeader) != "" {
		t.Fatal("其他 503 不应写原因头")
	}
	recorder = httptest.NewRecorder()
	setLimitReason(recorder, &aistudio.CapacityBusyError{ModelID: "test-model", Until: time.Now().Add(time.Second)}, http.StatusTooManyRequests)
	if recorder.Header().Get(LimitReasonHeader) != LimitReasonLocalQueue {
		t.Fatal("429 的原因头照旧")
	}
}

// TestOverloadWriters 三个写出函数（OpenAI、Gemini、Anthropic）与流内错误：503、Retry-After 与消息末尾的秒数一致、原因头为两个取值之一；
// Messages 为 overloaded_error（流内同样），Gemini 为 UNAVAILABLE；正文与原因值不含中转的自动禁用关键词
func TestOverloadWriters(t *testing.T) {
	errs, _ := overloadTestErrors()
	for name, err := range errs {
		want := LimitReasonModelOverloaded
		if name == LimitReasonOverloadPause {
			want = LimitReasonOverloadPause
		}
		for writer, write := range map[string]func(http.ResponseWriter, error){
			"openai": writeOpenAIRequestError, "gemini": writeGeminiRequestError, "anthropic": writeAnthropicRequestError,
		} {
			recorder := httptest.NewRecorder()
			write(recorder, err)
			body := recorder.Body.String()
			seconds, _ := strconv.Atoi(recorder.Header().Get("Retry-After"))
			if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get(LimitReasonHeader) != want || seconds < 15 || seconds > 18 ||
				!strings.Contains(body, "The model is overloaded. Please try again later. Please try again in "+strconv.Itoa(seconds)+"s.") {
				t.Fatalf("%s/%s：status=%d Retry-After=%q reason=%q body=%s", name, writer, recorder.Code,
					recorder.Header().Get("Retry-After"), recorder.Header().Get(LimitReasonHeader), body)
			}
			switch writer {
			case "anthropic":
				if !strings.Contains(body, `"type":"overloaded_error"`) {
					t.Fatalf("%s：Messages 格式应为 overloaded_error：%s", name, body)
				}
			case "gemini":
				if !strings.Contains(body, `"status":"UNAVAILABLE"`) || !strings.Contains(body, `"code":503`) {
					t.Fatalf("%s：Gemini 格式应为 503 UNAVAILABLE：%s", name, body)
				}
			}
			expectNoRelayKeywords(t, name+"/"+writer, body)
		}
		recorder := httptest.NewRecorder()
		for stream, body := range map[string]map[string]any{
			"openai": openAIStreamError(recorder, err), "gemini": geminiStreamError(recorder, err), "anthropic": anthropicStreamError(recorder, err),
		} {
			data, _ := json.Marshal(body)
			text := string(data)
			if !strings.Contains(text, "The model is overloaded. Please try again later. Please try again in ") {
				t.Fatalf("%s/流内 %s：应带重试提示：%s", name, stream, text)
			}
			if stream == "anthropic" && !strings.Contains(text, `"type":"overloaded_error"`) {
				t.Fatalf("%s：流内 Messages 错误应为 overloaded_error：%s", name, text)
			}
			expectNoRelayKeywords(t, name+"/流内 "+stream, text)
		}
	}
	for _, reason := range []string{LimitReasonModelOverloaded, LimitReasonOverloadPause} {
		expectNoRelayKeywords(t, "原因值", reason)
	}
}

// expectNoRelayKeywords 断言文本不含中转的自动禁用关键词（不分大小写；单词去掉下划线与连字符后比较）
func expectNoRelayKeywords(t *testing.T, name string, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	compact := strings.NewReplacer("_", "", "-", "", " ", "").Replace(lower)
	for _, keyword := range overloadRelayKeywords {
		if strings.Contains(lower, keyword) || !strings.Contains(keyword, " ") && strings.Contains(compact, keyword) {
			t.Fatalf("%s 含中转的自动禁用关键词 %q：%s", name, keyword, text)
		}
	}
}

// TestAwaitStreamStartPinned 生成服务扣住响应头（Pin）时等待到期也不写出：之后的错误按 HTTP 状态返回（不是 200 之后的流内错误）；
// 没有扣住时等待到期写出响应头并记下已写出，之后 Pin 返回假；扣住到总上限时照样写出
func TestAwaitStreamStartPinned(t *testing.T) {
	overloaded := errors.New("模型过载快速失败")
	hold := aistudio.NewStreamStartHold()
	ctx := aistudio.WithStreamStartHold(context.Background(), hold)
	events := make(chan aistudio.Event, 1)
	hold.Pin()
	go func() {
		time.Sleep(300 * time.Millisecond)
		events <- aistudio.Event{Kind: aistudio.EventError, Err: overloaded}
		close(events)
	}()
	startedAt := time.Now()
	stream, _, err := awaitStreamStartSince(ctx, events, 50*time.Millisecond, time.Minute, startedAt)
	if stream != nil || !errors.Is(err, overloaded) || time.Since(startedAt) < 300*time.Millisecond || hold.Committed() {
		t.Fatalf("扣住时应等到错误、按 HTTP 状态返回：stream=%v err=%v committed=%v", stream, err, hold.Committed())
	}

	free := aistudio.NewStreamStartHold()
	pending := make(chan aistudio.Event)
	defer close(pending)
	stream, ready, err := awaitStreamStartSince(aistudio.WithStreamStartHold(context.Background(), free), pending, 50*time.Millisecond, time.Minute, time.Now())
	if stream == nil || ready || err != nil || !free.Committed() || free.Pin() {
		t.Fatalf("没有扣住时等待到期应写出响应头并记下：stream=%v ready=%v err=%v committed=%v", stream, ready, err, free.Committed())
	}

	capped := aistudio.NewStreamStartHold()
	capped.Pin()
	never := make(chan aistudio.Event)
	defer close(never)
	startedAt = time.Now()
	stream, _, err = awaitStreamStartSince(aistudio.WithStreamStartHold(context.Background(), capped), never, 50*time.Millisecond, 300*time.Millisecond, startedAt)
	if elapsed := time.Since(startedAt); stream == nil || err != nil || elapsed < 300*time.Millisecond || elapsed > 3*time.Second || !capped.Committed() {
		t.Fatalf("扣住到总上限时应写出：stream=%v err=%v 用时 %s", stream, err, elapsed)
	}
}

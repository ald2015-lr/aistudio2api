package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestAccessLogMaxOutputAdjusted 最大输出一栏：发送时采用的值比客户端的大写“已提高到”，比客户端的小写“已封顶到”，相同（报告 0）时只写客户端的值；
// 客户端没给时只写“默认”
func TestAccessLogMaxOutputAdjusted(t *testing.T) {
	limit := func(value int64) *int64 { return &value }
	for _, test := range []struct {
		client   *int64
		adjusted int64
		want     string
	}{
		{client: limit(1000), adjusted: 8192, want: "1000，已提高到 8192"},
		{client: limit(100000), adjusted: 65536, want: "100000，已封顶到 65536"},
		{client: limit(65536), want: "65536"},
		{client: limit(0), adjusted: 8192, want: "0，已提高到 8192"},
		{want: "默认"},
	} {
		admin := &capturingAdmin{}
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			SetAccessLogTarget(r.Context(), "source-test", "")
			SetAccessLogGenerationConfig(r.Context(), aistudio.GenerationConfig{MaxOutputTokens: test.client})
			SetAccessLogMaxOutputAdjusted(r.Context(), test.adjusted)
			w.WriteHeader(http.StatusOK)
		})
		requestLoggingMiddleware(admin, inner).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		if entries := admin.finished(); len(entries) != 1 || entries[0].MaxOutputTokens != test.want {
			t.Fatalf("请求日志 = %+v，期望最大输出 %q", entries, test.want)
		}
	}
}

// TestAccessLogFallbackConfig 额度用完改用其他模型时改记目标模型的思考设置，seed 连同已追加的说明保留；最大输出的“已提高到”按最后一次尝试写，改用后先清掉。
// 按源模型的错误结束时一起恢复为源模型运行结束时的值
func TestAccessLogFallbackConfig(t *testing.T) {
	limit, seed, budget, temperature := int64(1000), int64(7), int64(1024), 0.5
	source := aistudio.GenerationConfig{MaxOutputTokens: &limit, Seed: &seed, ReasoningEffort: "low", Temperature: &temperature}
	target := source
	target.Seed, target.ReasoningEffort, target.ThinkingBudget = nil, "", &budget
	for _, test := range []struct {
		name                         string
		finish                       func(r *http.Request)
		model, from, limit, thinking string
	}{
		{name: "没有改用", finish: func(*http.Request) {}, model: "source-test", limit: "1000，已提高到 60000", thinking: "low"},
		{name: "最后一次尝试没有提高", finish: func(r *http.Request) { SetAccessLogMaxOutputAdjusted(r.Context(), 0) }, model: "source-test", limit: "1000", thinking: "low"},
		{name: "改用后还没发送", finish: func(r *http.Request) {
			SetAccessLogModelFallback(r.Context(), "source-test", "target-test")
			SetAccessLogFallbackConfig(r.Context(), target)
		}, model: "target-test", from: "source-test", limit: "1000", thinking: "预算1024"},
		{name: "改用后发送", finish: func(r *http.Request) {
			SetAccessLogModelFallback(r.Context(), "source-test", "target-test")
			SetAccessLogFallbackConfig(r.Context(), target)
			SetAccessLogMaxOutputAdjusted(r.Context(), 8192)
		}, model: "target-test", from: "source-test", limit: "1000，已提高到 8192", thinking: "预算1024"},
		{name: "恢复源模型", finish: func(r *http.Request) {
			adjusted := AccessLogMaxOutputAdjusted(r.Context())
			SetAccessLogModelFallback(r.Context(), "source-test", "target-test")
			SetAccessLogFallbackConfig(r.Context(), target)
			SetAccessLogMaxOutputAdjusted(r.Context(), 8192)
			RestoreAccessLogSource(r.Context(), AccessLogSource{Model: "models/source-test", Account: "a@example.com", Channel: "build", Config: source, MaxOutputAdjusted: adjusted})
		}, model: "source-test", limit: "1000，已提高到 60000", thinking: "low"},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := &capturingAdmin{}
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				SetAccessLogTarget(r.Context(), "source-test", "")
				SetAccessLogGenerationConfig(r.Context(), source)
				MarkAccessLogSeedIgnored(r.Context())
				MarkAccessLogSeedNote(r.Context(), "已加随机后缀")
				SetAccessLogMaxOutputAdjusted(r.Context(), 60000)
				test.finish(r)
				w.WriteHeader(http.StatusOK)
			})
			requestLoggingMiddleware(admin, inner).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
			entries := admin.finished()
			if len(entries) != 1 {
				t.Fatalf("请求日志 %d 条", len(entries))
			}
			entry := entries[0]
			if entry.Model != test.model || entry.FallbackFrom != test.from || entry.MaxOutputTokens != test.limit || entry.Thinking != test.thinking ||
				entry.Seed != "7（已忽略），已加随机后缀" || entry.Temperature != "0.5" {
				t.Fatalf("请求日志 model=%q fallback_from=%q 最大输出=%q 思考=%q seed=%q temperature=%q", entry.Model, entry.FallbackFrom,
					entry.MaxOutputTokens, entry.Thinking, entry.Seed, entry.Temperature)
			}
		})
	}
	// 没有请求日志的上下文什么都不做
	ctx := httptest.NewRequest(http.MethodPost, "/", nil).Context()
	SetAccessLogMaxOutputAdjusted(ctx, 8192)
	SetAccessLogFallbackConfig(ctx, target)
	if AccessLogMaxOutputAdjusted(ctx) != 0 {
		t.Fatal("没有请求日志时应为 0")
	}
}

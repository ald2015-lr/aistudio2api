package api

import (
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 抗截断第 2 步（api）：普通请求（不带 long-/full-，生成服务交出的结束事件不带 ProviderReason）的响应逐字节不变。
// 金样 testdata/anti_truncation_plain.golden 在改动前的代码上生成，之后只核对；ID、时间戳按固定写法替换后比较

var updatePlainGolden = flag.Bool("update", false, "重新生成 testdata 下的金样文件")

// plainGoldenEndpoints 为五种入口的流式与非流式
var plainGoldenEndpoints = []struct {
	name, path, body string
	header           map[string]string
}{
	{name: "chat", path: "/v1/chat/completions", body: `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`},
	{name: "chat-stream", path: "/v1/chat/completions",
		body: `{"model":"gemini-3.8-flash","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`},
	{name: "anthropic", path: "/v1/messages", body: `{"model":"gemini-3.8-flash","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
		header: map[string]string{"anthropic-version": "2023-06-01"}},
	{name: "anthropic-stream", path: "/v1/messages",
		body:   `{"model":"gemini-3.8-flash","stream":true,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`,
		header: map[string]string{"anthropic-version": "2023-06-01"}},
	{name: "responses", path: "/v1/responses", body: `{"model":"gemini-3.8-flash","input":"hi"}`},
	{name: "responses-stream", path: "/v1/responses", body: `{"model":"gemini-3.8-flash","stream":true,"input":"hi"}`},
	{name: "gemini", path: "/v1beta/models/gemini-3.8-flash:generateContent", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	{name: "gemini-stream", path: "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
		body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	{name: "interactions", path: "/v1beta/interactions", body: `{"model":"gemini-3.8-flash","input":"hi"}`},
	{name: "interactions-stream", path: "/v1beta/interactions", body: `{"model":"gemini-3.8-flash","input":"hi","stream":true}`},
}

// plainGoldenReplies 为普通请求的几种结束：正常结束、写到上限、上游异常结束（带上游说明与不带）、内容拦截、第 16a 行的两种原因、
// MALFORMED_RESPONSE、不认识的编号，以及上游把结束原因写成 PROMPT_<X> 这类表外名称（解码器保留为 prompt_<x>，与救援轮被拦截的
// 标记同形，但不带 PromptBlocked）。都不带 ProviderReason；prompt_* 两行的金样按 main（85bbd87）上的输出核对过
func plainGoldenReplies() []struct {
	name   string
	events []aistudio.Event
} {
	reply := func(finish aistudio.Event) []aistudio.Event {
		return []aistudio.Event{
			{Kind: aistudio.EventReasoning, Text: "先想一想"},
			{Kind: aistudio.EventText, Text: "第一段，"},
			{Kind: aistudio.EventText, Text: "第二段。"},
			{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 11, OutputTokens: 22, ReasoningTokens: 5, TotalTokens: 38}},
			finish,
		}
	}
	return []struct {
		name   string
		events []aistudio.Event
	}{
		{name: "stop", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})},
		{name: "max_tokens", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "max_tokens"})},
		{name: "other", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "other", FinishMessage: "Upstream note."})},
		{name: "unspecified", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "unspecified"})},
		{name: "safety", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "safety"})},
		{name: "language", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "language"})},
		{name: "too_many_tool_calls", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "too_many_tool_calls"})},
		{name: "missing_thought_signature", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "missing_thought_signature"})},
		{name: "malformed_response", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "malformed_response"})},
		{name: "provider_9", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "provider_9"})},
		{name: "prompt_blocked", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "prompt_blocked"})},
		{name: "prompt_safety", events: reply(aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "prompt_safety"})},
	}
}

// plainGoldenVolatile 为响应里每次不同的值：本服务生成的 ID（前缀_纳秒_序号）、Unix 秒、RFC 3339 时间
var plainGoldenVolatile = []struct {
	pattern *regexp.Regexp
	replace string
}{
	{regexp.MustCompile(`_\d{12,}_\d+`), "_<ID>"},
	{regexp.MustCompile(`"(created|created_at|completed_at)":\d+`), `"$1":0`},
	{regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z`), "<TIME>"},
}

func normalizePlainGolden(body string) string {
	for _, volatile := range plainGoldenVolatile {
		body = volatile.pattern.ReplaceAllString(body, volatile.replace)
	}
	return body
}

// renderPlainGolden 依次发出每种结束 × 每个入口的请求，返回规范化后的状态码与响应体
func renderPlainGolden(t *testing.T) string {
	t.Helper()
	var builder strings.Builder
	for _, reply := range plainGoldenReplies() {
		for _, endpoint := range plainGoldenEndpoints {
			service := &sequenceService{modelListService: modelListService{models: longTestModels()}, replies: [][]aistudio.Event{reply.events}}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
			builder.WriteString("=== " + reply.name + " " + endpoint.name + " " + http.StatusText(recorder.Code) + "\n")
			builder.WriteString(normalizePlainGolden(recorder.Body.String()))
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

// TestPlainResponsesUnchanged 普通请求在五种入口的流式与非流式下，各种结束原因的响应与改动前逐字节相同（ID、时间戳除外）
func TestPlainResponsesUnchanged(t *testing.T) {
	path := filepath.Join("testdata", "anti_truncation_plain.golden")
	got := renderPlainGolden(t)
	if *updatePlainGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		gotLines, wantLines := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for index := 0; index < max(len(gotLines), len(wantLines)); index++ {
			var gotLine, wantLine string
			if index < len(gotLines) {
				gotLine = gotLines[index]
			}
			if index < len(wantLines) {
				wantLine = wantLines[index]
			}
			if gotLine != wantLine {
				t.Fatalf("第 %d 行与金样不同:\n得到 %s\n期望 %s", index+1, gotLine, wantLine)
			}
		}
	}
}

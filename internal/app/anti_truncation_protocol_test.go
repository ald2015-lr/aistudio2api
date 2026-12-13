package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 2 步（api）的端到端测试：真实的 Playground 解码与续写循环（假上游）经公开协议入口写出。五种入口 × 流式与非流式：
// 第一轮断流、救援轮写完时客户端收到合并后的全文、只有一个正常结束与一份用量；第一轮之后流尾 504、救不回时按“没写完”结束并带真实原因
// （provider_finish_reason=interrupted；Gemini 写 finishMessage，Interactions 为 incomplete）；救援轮的请求被 promptFeedback 拦截（拦截原因
// other）时按内容拦截结束（结束事件的 PromptBlocked 经生成服务原样交到协议层），provider_finish_reason=prompt_other，Gemini 为 OTHER 加拦截说明

// antiTruncationProtocolService 返回经 API 发 long- 请求用的生成服务（upstream 按调用顺序返回 streams）
func antiTruncationProtocolService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	service := rescueRuntimeService(t, upstream)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
	for _, account := range []string{"alice@example.com", "bob@example.com"} {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// antiTruncationProtocolEndpoints 为五种入口的流式与非流式（模型名带 long-）
var antiTruncationProtocolEndpoints = []struct{ name, path, body string }{
	{name: "chat", path: "/v1/chat/completions", body: `{"model":"long-test-model","messages":[{"role":"user","content":"hi"}]}`},
	{name: "chat-stream", path: "/v1/chat/completions",
		body: `{"model":"long-test-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`},
	{name: "anthropic", path: "/v1/messages", body: `{"model":"long-test-model","max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`},
	{name: "anthropic-stream", path: "/v1/messages",
		body: `{"model":"long-test-model","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`},
	{name: "responses", path: "/v1/responses", body: `{"model":"long-test-model","input":"hi"}`},
	{name: "responses-stream", path: "/v1/responses", body: `{"model":"long-test-model","stream":true,"input":"hi"}`},
	{name: "gemini", path: "/v1beta/models/long-test-model:generateContent", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	{name: "gemini-stream", path: "/v1beta/models/long-test-model:streamGenerateContent?alt=sse",
		body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	{name: "interactions", path: "/v1beta/interactions", body: `{"model":"long-test-model","input":"hi"}`},
	{name: "interactions-stream", path: "/v1beta/interactions", body: `{"model":"long-test-model","input":"hi","stream":true}`},
}

// sseDocuments 读出 SSE 响应里每个 data 行的 JSON（跳过 [DONE]）
func sseDocuments(t *testing.T, body string) []map[string]any {
	t.Helper()
	var documents []map[string]any
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var document map[string]any
		if err := json.Unmarshal([]byte(data), &document); err != nil {
			t.Fatalf("SSE 数据不是 JSON: %q", data)
		}
		documents = append(documents, document)
	}
	return documents
}

// protocolText 读出响应里合并后的可见正文（不含思考）
func protocolText(t *testing.T, endpoint string, body string) string {
	t.Helper()
	stream := strings.HasSuffix(endpoint, "-stream")
	documents := []map[string]any{}
	if stream {
		documents = sseDocuments(t, body)
	} else {
		var document map[string]any
		if err := json.Unmarshal([]byte(body), &document); err != nil {
			t.Fatalf("%s：响应不是 JSON: %s", endpoint, body)
		}
		documents = append(documents, document)
	}
	object := func(value any, key string) map[string]any {
		m, _ := value.(map[string]any)
		inner, _ := m[key].(map[string]any)
		return inner
	}
	list := func(value any, key string) []any {
		m, _ := value.(map[string]any)
		items, _ := m[key].([]any)
		return items
	}
	text := func(value any, key string) string {
		m, _ := value.(map[string]any)
		s, _ := m[key].(string)
		return s
	}
	var builder strings.Builder
	for _, document := range documents {
		switch strings.TrimSuffix(endpoint, "-stream") {
		case "chat":
			for _, choice := range list(document, "choices") {
				if stream {
					builder.WriteString(text(object(choice, "delta"), "content"))
				} else {
					builder.WriteString(text(object(choice, "message"), "content"))
				}
			}
		case "anthropic":
			if !stream {
				for _, block := range list(document, "content") {
					if text(block, "type") == "text" {
						builder.WriteString(text(block, "text"))
					}
				}
			} else if delta := object(document, "delta"); document["type"] == "content_block_delta" && text(delta, "type") == "text_delta" {
				builder.WriteString(text(delta, "text"))
			}
		case "responses":
			if !stream {
				builder.WriteString(text(document, "output_text"))
			} else if document["type"] == "response.output_text.delta" {
				builder.WriteString(text(document, "delta"))
			}
		case "gemini":
			for _, candidate := range list(document, "candidates") {
				for _, part := range list(object(candidate, "content"), "parts") {
					if m, _ := part.(map[string]any); m["thought"] != true {
						builder.WriteString(text(part, "text"))
					}
				}
			}
		case "interactions":
			if !stream {
				for _, step := range list(document, "steps") {
					if text(step, "type") == "model_output" {
						for _, part := range list(step, "content") {
							builder.WriteString(text(part, "text"))
						}
					}
				}
			} else if delta := object(document, "delta"); document["event_type"] == "step.delta" && text(delta, "type") == "text" {
				builder.WriteString(text(delta, "text"))
			}
		}
	}
	return builder.String()
}

// responsesFinishes 读出 Responses 响应的结束：非流式为响应对象，流式为每个 response.completed、response.incomplete 事件里的响应对象；
// 每项为 status，incomplete 时接上 incomplete_details.reason
func responsesFinishes(t *testing.T, endpoint string, body string) []string {
	t.Helper()
	var responses []map[string]any
	if strings.HasSuffix(endpoint, "-stream") {
		for _, document := range sseDocuments(t, body) {
			if document["type"] == "response.completed" || document["type"] == "response.incomplete" {
				response, _ := document["response"].(map[string]any)
				responses = append(responses, response)
			}
		}
	} else {
		var response map[string]any
		if err := json.Unmarshal([]byte(body), &response); err != nil {
			t.Fatalf("响应不是 JSON: %s", body)
		}
		responses = append(responses, response)
	}
	var finishes []string
	for _, response := range responses {
		finish, _ := response["status"].(string)
		if details, ok := response["incomplete_details"].(map[string]any); ok {
			reason, _ := details["reason"].(string)
			finish += "/" + reason
		}
		finishes = append(finishes, finish)
	}
	return finishes
}

// TestAntiTruncationProtocolsEndToEnd 见文件开头
func TestAntiTruncationProtocolsEndToEnd(t *testing.T) {
	broken := `[[` + longTextOnlyFrame("第一轮写到一半，") + `]]`
	for _, test := range []struct {
		name    string
		streams []string
		text    string
		// finish 为各格式应出现且只出现一次的结束写法；provider 为 provider_finish_reason 的值（为空时不应出现；Gemini、Interactions 不写）
		finish   map[string]string
		provider string
		message  string
	}{
		{
			name:    "救回",
			streams: []string{broken, longFrames("救援轮接着写完。", 1, [3]int64{40, 20, 60})},
			text:    "第一轮写到一半，救援轮接着写完。",
			finish: map[string]string{"chat": `"finish_reason":"stop"`, "anthropic": `"stop_reason":"end_turn"`, "responses": "completed",
				"gemini": `"finishReason":"STOP"`, "interactions": `"status":"completed"`},
		},
		{
			name:    "救不回",
			streams: []string{`[[` + longTextOnlyFrame("第一轮写到一半，") + `],[4,"Deadline expired before operation could complete."]]`},
			text:    "第一轮写到一半，",
			finish: map[string]string{"chat": `"finish_reason":"length"`, "anthropic": `"stop_reason":"max_tokens"`,
				"responses": "incomplete/max_output_tokens", "gemini": `"finishReason":"MAX_TOKENS"`, "interactions": `"status":"incomplete"`},
			provider: "interrupted",
			message:  `"finishMessage":"Response was interrupted upstream; partial output returned."`,
		},
		{
			name:    "救援轮被拦截",
			streams: []string{broken, `[[[null,[2]]]]`},
			text:    "第一轮写到一半，",
			finish: map[string]string{"chat": `"finish_reason":"content_filter"`, "anthropic": `"stop_reason":"refusal"`,
				"responses": "incomplete/content_filter", "gemini": `"finishReason":"OTHER"`, "interactions": `"status":"incomplete"`},
			provider: "prompt_other",
			message:  `"finishMessage":"Prompt was blocked due to unknown reasons. (blockReason: OTHER)"`,
		},
	} {
		for _, endpoint := range antiTruncationProtocolEndpoints {
			t.Run(test.name+"/"+endpoint.name, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: test.streams}
				service := antiTruncationProtocolService(t, upstream)
				admin := &accessLogCapture{}
				recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
				body := recorder.Body.String()
				if recorder.Code != http.StatusOK || len(entries) != 1 {
					t.Fatalf("状态 %d，访问日志 %d 条: %s", recorder.Code, len(entries), body)
				}
				if calls := upstream.accounts(); len(calls) != len(test.streams) {
					t.Fatalf("上游收到 %d 次请求，期望 %d 次: %s", len(calls), len(test.streams), body)
				}
				if got := protocolText(t, endpoint.name, body); got != test.text {
					t.Fatalf("正文 = %q，期望合并后的 %q: %s", got, test.text, body)
				}
				format := strings.TrimSuffix(endpoint.name, "-stream")
				if format == "responses" {
					// Responses 的结束为最终的 response 对象（流式为唯一一个 response.completed 或 response.incomplete 事件）
					if finishes := responsesFinishes(t, endpoint.name, body); len(finishes) != 1 || finishes[0] != test.finish[format] {
						t.Fatalf("结束 = %q，期望只有一个 %q: %s", finishes, test.finish[format], body)
					}
				} else if count := strings.Count(body, test.finish[format]); count != 1 {
					t.Fatalf("结束写法 %s 出现 %d 次，期望一次: %s", test.finish[format], count, body)
				}
				for _, other := range []string{`"finish_reason":"stop"`, `"finish_reason":"length"`, `"stop_reason":"end_turn"`, `"stop_reason":"max_tokens"`,
					`"finishReason":"STOP"`, `"finishReason":"MAX_TOKENS"`, `"status":"incomplete"`} {
					if other != test.finish[format] && format != "responses" && strings.Contains(body, other) {
						t.Fatalf("不应有第二种结束 %s: %s", other, body)
					}
				}
				usageKeys := map[string]string{"chat": `"total_tokens":`, "anthropic": `"output_tokens":`, "responses": `"total_tokens":`,
					"gemini": `"usageMetadata":`, "interactions": `"total_tokens":`}
				usages := strings.Count(body, usageKeys[format])
				if endpoint.name == "anthropic-stream" {
					// message_start 带一份输入估算（output_tokens 为 0），合并后的用量只在 message_delta
					usages = strings.Count(body, `"type":"message_delta","usage":`)
				}
				if usages != 1 {
					t.Fatalf("用量出现 %d 次，期望一份: %s", usages, body)
				}
				wantProvider := 0
				if test.provider != "" && format != "gemini" && format != "interactions" {
					wantProvider = 1
				}
				if count := strings.Count(body, `"provider_finish_reason":"`+test.provider+`"`); count != wantProvider || strings.Count(body, `"provider_finish_reason"`) != wantProvider {
					t.Fatalf("provider_finish_reason 出现 %d 次，期望 %d 次: %s", count, wantProvider, body)
				}
				if format == "gemini" && test.message != "" && !strings.Contains(body, test.message) {
					t.Fatalf("Gemini 应按原因写 finishMessage %s: %s", test.message, body)
				}
				if format == "gemini" && test.message == "" && strings.Contains(body, "finishMessage") {
					t.Fatalf("救回时不应写 finishMessage: %s", body)
				}
			})
		}
	}
}

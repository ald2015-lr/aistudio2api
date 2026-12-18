package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 抗截断第 3 步 at3a（full- 前缀与一次性交付，docs/anti-truncation.md 3.2、3.7 与第 5 节第 3 步第 1、2、4 条）的协议层测试：前缀整理、
// 改用其他模型时重新判断、五种入口的标记与 Interactions 流式退回边写边发、扣住期间各格式的心跳

// TestApplyModelAliasFullOutput 带 full- 的请求与去掉前缀的同名请求整理结果完全相同，只多一次性交付的标记（Alias 记 Full）；两个前缀叠加时
// 两个标记都设；不是能经 Playground 调用的文本对话模型时按普通请求处理并留一行说明（措辞与 long- 相同）；未知模型保持原名
func TestApplyModelAliasFullOutput(t *testing.T) {
	s := &server{service: modelListService{models: longTestModels()}}
	base := func(model string) aistudio.GenerateRequest {
		return aistudio.GenerateRequest{Model: model, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "写长文"}}}}}
	}
	for _, name := range []string{"gemini-4-argon-low", "gemini-3.8-flash-nothinking-online", "plain-chat"} {
		plain := base(name)
		plainHide, _ := s.applyModelAlias(context.Background(), &plain, generateEntry{})
		for _, test := range []struct {
			prefix     string
			long, full bool
		}{
			{prefix: "full-", full: true}, {prefix: "FULL-", full: true},
			{prefix: "long-full-", long: true, full: true}, {prefix: "Full-Long-", long: true, full: true},
		} {
			request := base(test.prefix + name)
			hide, err := s.applyModelAlias(context.Background(), &request, generateEntry{})
			if err != nil || request.LongOutput != test.long || !request.FullOutput || hide != plainHide || request.Alias == nil ||
				request.Alias.Long != test.long || !request.Alias.Full {
				t.Fatalf("%s%s: long=%v full=%v alias=%+v err=%v", test.prefix, name, request.LongOutput, request.FullOutput, request.Alias, err)
			}
			request.LongOutput, request.FullOutput = false, false
			request.Alias.Long, request.Alias.Full = false, false
			if !reflect.DeepEqual(request, plain) {
				t.Fatalf("%s%s 去掉标记后应与不带前缀的请求相同:\n%+v\n%+v", test.prefix, name, request, plain)
			}
		}
	}
	for _, test := range []struct{ name, label string }{
		{name: "full-image-model", label: "full-"},
		{name: "full-build-only-chat", label: "full-"},
		{name: "long-full-gemini-omni-1.1-flash", label: "long- 与 full-"},
	} {
		request := base(test.name)
		if _, err := s.applyModelAlias(context.Background(), &request, generateEntry{}); err != nil {
			t.Fatal(err)
		}
		want := "模型名带 " + test.label + " 前缀，但 "
		if request.LongOutput || request.FullOutput || len(request.Notes) != 1 || !strings.HasPrefix(request.Notes[0], want) ||
			!strings.HasSuffix(request.Notes[0], "不是能经 Playground 调用的文本对话模型，不自动续写，按普通请求处理") {
			t.Fatalf("%s: 应按普通请求处理并留一行说明: %+v", test.name, request)
		}
	}
	for _, name := range []string{"full-unknown-model", "full-full-gemini-4-argon"} {
		request := base(name)
		if _, err := s.applyModelAlias(context.Background(), &request, generateEntry{}); err != nil {
			t.Fatal(err)
		}
		if request.FullOutput || request.LongOutput || request.Model != name {
			t.Fatalf("%s: 未知模型保持原名、不设标记: %+v", name, request)
		}
	}
	request := base("full-long-context-model")
	if _, err := s.applyModelAlias(context.Background(), &request, generateEntry{}); err != nil || request.Model != "long-context-model" || !request.FullOutput || request.LongOutput {
		t.Fatalf("full-long-context-model 应解析为目录 ID long-context-model、只带 full: %+v %v", request, err)
	}
	if got := s.resolveModelName(context.Background(), "full-long-gemini-4-argon-low"); got != "gemini-4-argon" {
		t.Fatalf("计数与签名缓存解析叠加写法 = %q", got)
	}
}

// TestRetargetFullOutput 额度用完改用其他模型时按目标模型重新判断 full-：目标能续写时保留，换到不适用的模型时清掉标记并写说明；
// Interactions 入口退回边写边发的请求（Alias.FullStreamed）在目标模型上同样按 long-
func TestRetargetFullOutput(t *testing.T) {
	models := longTestModels()
	find := func(id string) aistudio.Model {
		for _, model := range models {
			if model.ID == id {
				return model
			}
		}
		t.Fatalf("没有模型 %s", id)
		return aistudio.Model{}
	}
	request := aistudio.GenerateRequest{Model: "gemini-4-argon", FullOutput: true, LongOutputDefaultTokens: 100, Alias: &aistudio.RequestAlias{Full: true}}
	if notes := RetargetGenerateRequest(&request, find("gemini-3.8-flash")); len(notes) != 0 || !request.FullOutput || request.LongOutput ||
		request.LongOutputDefaultTokens != 0 {
		t.Fatalf("目标能续写：%+v %v", request, notes)
	}
	notes := RetargetGenerateRequest(&request, find("image-model"))
	if request.FullOutput || request.LongOutput || len(notes) != 1 || !strings.HasPrefix(notes[0], "模型名带 full- 前缀，但 image-model 不是") {
		t.Fatalf("换到不适用的模型：%+v %v", request, notes)
	}
	stacked := aistudio.GenerateRequest{Model: "gemini-4-argon", LongOutput: true, FullOutput: true, Alias: &aistudio.RequestAlias{Long: true, Full: true}}
	if notes := RetargetGenerateRequest(&stacked, find("build-only-chat")); stacked.FullOutput || stacked.LongOutput || len(notes) != 1 ||
		!strings.HasPrefix(notes[0], "模型名带 long- 与 full- 前缀") {
		t.Fatalf("叠加写法换到不适用的模型：%+v %v", stacked, notes)
	}
	streamed := aistudio.GenerateRequest{Model: "gemini-4-argon", LongOutput: true, Alias: &aistudio.RequestAlias{Full: true, FullStreamed: true}}
	if notes := RetargetGenerateRequest(&streamed, find("gemini-3.8-flash")); len(notes) != 0 || streamed.FullOutput || !streamed.LongOutput {
		t.Fatalf("退回边写边发的请求：%+v %v", streamed, notes)
	}
	// Interactions 入口的 full- 流式请求、源模型对 full- 不适用（只在 Build 可用，标记已清掉）：同样记下退回边写边发，改用能续写的模型时
	// 按 long-（不变回扣住整篇），不写退回的说明（源模型本来就不扣住）
	s := &server{service: modelListService{models: models}}
	unfit := aistudio.GenerateRequest{Model: "full-build-only-chat", Stream: true,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}}
	if _, err := s.applyModelAlias(context.Background(), &unfit, generateEntry{}); err != nil {
		t.Fatal(err)
	}
	streamFullOutputAsLong(&unfit)
	if unfit.FullOutput || unfit.LongOutput || unfit.Alias == nil || !unfit.Alias.Full || !unfit.Alias.FullStreamed ||
		slices.Contains(unfit.InfoNotes, interactionFullStreamNote) {
		t.Fatalf("源模型不适用时：full=%v long=%v alias=%+v notes=%v", unfit.FullOutput, unfit.LongOutput, unfit.Alias, unfit.InfoNotes)
	}
	if notes := RetargetGenerateRequest(&unfit, find("gemini-3.8-flash")); len(notes) != 0 || unfit.FullOutput || !unfit.LongOutput {
		t.Fatalf("源模型不适用、改用能续写的模型后应按 long-：full=%v long=%v notes=%v", unfit.FullOutput, unfit.LongOutput, notes)
	}
}

// TestFullOutputProtocolEntry 五种入口都把 full- 名称解析为目录模型并设一次性交付的标记（响应报告目录模型名）；Interactions 入口的流式请求
// 退回边写边发（按 long-，Alias.FullStreamed，写一行说明），非流式照样一次性交付；其他四种入口的流式请求不受影响
func TestFullOutputProtocolEntry(t *testing.T) {
	service := &longRecordingService{modelListService: modelListService{models: longTestModels()}}
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	for _, test := range []struct {
		path, body string
		streamed   bool
	}{
		{path: "/v1/chat/completions", body: `{"model":"full-gemini-4-argon-low","messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/chat/completions", body: `{"model":"full-gemini-4-argon-low","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/messages", body: `{"model":"full-gemini-4-argon-low","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/responses", body: `{"model":"full-gemini-4-argon-low","stream":true,"input":"hi"}`},
		{path: "/v1beta/models/full-gemini-4-argon-low:streamGenerateContent?alt=sse", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{path: "/v1beta/interactions", body: `{"model":"full-gemini-4-argon-low","input":"hi"}`},
		{path: "/v1beta/interactions", body: `{"model":"full-gemini-4-argon-low","input":"hi","stream":true}`, streamed: true},
	} {
		before := len(service.requests)
		recorder := postJSON(t, handler, test.path, test.body, map[string]string{"anthropic-version": "2023-06-01"})
		if recorder.Code != http.StatusOK || len(service.requests) != before+1 {
			t.Fatalf("%s %s: %d %s", test.path, test.body, recorder.Code, recorder.Body.String())
		}
		request := service.requests[len(service.requests)-1]
		if request.Model != "gemini-4-argon" || request.Config.ReasoningEffort != "low" || !strings.Contains(recorder.Body.String(), "第一轮") {
			t.Fatalf("%s %s: 生成请求 model=%s effort=%q", test.path, test.body, request.Model, request.Config.ReasoningEffort)
		}
		noted := slices.Contains(request.InfoNotes, interactionFullStreamNote)
		switch {
		case test.streamed && (request.FullOutput || !request.LongOutput || request.Alias == nil || !request.Alias.FullStreamed || !request.Alias.Full || !noted):
			t.Fatalf("Interactions 流式应退回边写边发：full=%v long=%v alias=%+v notes=%v", request.FullOutput, request.LongOutput, request.Alias, request.InfoNotes)
		case !test.streamed && (!request.FullOutput || request.LongOutput || noted || request.Alias.FullStreamed):
			t.Fatalf("%s %s：应照样一次性交付：full=%v long=%v notes=%v", test.path, test.body, request.FullOutput, request.LongOutput, request.InfoNotes)
		}
	}
}

// TestFullOutputHeartbeatWhileHeld 扣住期间（生成服务写完之前不交出任何事件）api 层照常提交响应头、按各格式发心跳，写完时一次写出全部内容，
// 写出函数不用改（心跳间隔调小）：OpenAI Chat 的数据型空块、Anthropic 的 ping、Responses 的 response.in_progress、Gemini SSE 的空候选块
func TestFullOutputHeartbeatWhileHeld(t *testing.T) {
	for _, test := range []struct {
		endpoint  string
		heartbeat func(t *testing.T, before string) bool
	}{
		{endpoint: "chat-stream", heartbeat: func(t *testing.T, before string) bool {
			return strings.Contains(before, `"choices":[{"delta":{},"finish_reason":null,"index":0}]`)
		}},
		{endpoint: "anthropic-stream", heartbeat: func(t *testing.T, before string) bool { return strings.Contains(before, "event: ping\n") }},
		{endpoint: "responses-stream", heartbeat: func(t *testing.T, before string) bool {
			return strings.Count(before, "event: response.in_progress\n") >= 2
		}},
		{endpoint: "gemini-stream", heartbeat: func(t *testing.T, before string) bool {
			return slices.Contains(geminiStreamKinds(t, before), "hb-text")
		}},
	} {
		t.Run(test.endpoint, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withHeartbeatInterval(t, 30*time.Millisecond)
				responsesProgressAfterOverride.Store(int64(30 * time.Millisecond))
				t.Cleanup(func() { responsesProgressAfterOverride.Store(0) })
				// 生成服务扣住整篇回复：等了 12 秒（超过写出响应头前的等待）才一次交出全部事件
				steps := []pacedStep{
					{delay: 12 * time.Second, event: aistudio.Event{Kind: aistudio.EventReasoning, Text: "想一想"}},
					{event: aistudio.Event{Kind: aistudio.EventText, Text: "第一段，"}},
					{event: aistudio.Event{Kind: aistudio.EventText, Text: "第二段。"}},
					{event: aistudio.Event{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 10, OutputTokens: 30, TotalTokens: 40}}},
					{event: aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}},
				}
				var endpoint struct {
					name, path, body string
					header           map[string]string
				}
				for _, candidate := range antiTruncationEndpoints() {
					if candidate.name == test.endpoint {
						endpoint = candidate
					}
				}
				endpoint.path = strings.Replace(endpoint.path, "long-", "full-", 1)
				endpoint.body = strings.Replace(endpoint.body, "long-", "full-", 1)
				service := &pacedEventsService{modelListService: modelListService{models: longTestModels()}, steps: steps}
				recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
				body := recorder.Body.String()
				// before 为第一段正文所在的 SSE 事件之前的部分（按完整事件切开）
				first := strings.Index(body, "第一段，")
				before := ""
				if first >= 0 {
					before = body[:strings.LastIndex(body[:first], "\n\n")+2]
				}
				if recorder.Code != http.StatusOK || first < 0 || !test.heartbeat(t, before) {
					t.Fatalf("扣住期间应有心跳: %s", body)
				}
				outcome := parseProtocolOutcome(t, endpoint.name, body)
				if outcome.text != "第一段，第二段。" || len(outcome.finishes) != 1 || outcome.usages != 1 {
					t.Fatalf("结果 = %+v: %s", outcome, body)
				}
			})
		})
	}
}

// TestFullOutputFailureErrorCommit 失败方式 error 时 full- 流式请求救不回（扣住的内容已丢掉，只交出 *AntiTruncationFailedError）：响应头还没
// 提交时回 502（固定英文文案），扣住超过写出响应头前的等待、响应头已提交（期间只有心跳）时写流内错误
func TestFullOutputFailureErrorCommit(t *testing.T) {
	const message = "The response was interrupted upstream and could not be completed. Please retry."
	failed := aistudio.Event{Kind: aistudio.EventError, Err: &aistudio.AntiTruncationFailedError{Reason: "interrupted", Cause: errors.New("读流出错")}}
	for _, name := range []string{"chat-stream", "anthropic-stream", "responses-stream", "gemini-stream"} {
		for _, delay := range []time.Duration{0, 12 * time.Second} {
			t.Run(fmt.Sprintf("%s/%s", name, delay), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					withHeartbeatInterval(t, time.Second)
					var endpoint struct {
						name, path, body string
						header           map[string]string
					}
					for _, candidate := range antiTruncationEndpoints() {
						if candidate.name == name {
							endpoint = candidate
						}
					}
					endpoint.path = strings.Replace(endpoint.path, "long-", "full-", 1)
					endpoint.body = strings.Replace(endpoint.body, "long-", "full-", 1)
					service := &pacedEventsService{modelListService: modelListService{models: longTestModels()}, steps: []pacedStep{{delay: delay, event: failed}}}
					recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
					body := recorder.Body.String()
					want := http.StatusBadGateway
					if delay > 0 {
						want = http.StatusOK
					}
					if recorder.Code != want || !strings.Contains(body, message) || strings.Contains(body, "读流出错") {
						t.Fatalf("状态 %d（期望 %d）: %s", recorder.Code, want, body)
					}
				})
			})
		}
	}
}

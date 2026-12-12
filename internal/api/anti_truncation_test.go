package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 抗截断第 2 步（api）：各格式写出救不回时的真实原因（provider_finish_reason / Gemini finishMessage）、救援轮被拦截的结束原因，
// 与按配置返回错误时的 502（docs/anti-truncation.md 3.7.4、3.15、3.16，第 5 节“第 2 步（api）”）

// antiTruncationProviderReasons 为 provider_finish_reason 的全部取值（3.15）
var antiTruncationProviderReasons = []string{
	"interrupted", "other", "unspecified", "malformed_function_call", "unexpected_tool_call", "malformed_response",
	"policy_frame", "too_many_tool_calls", "missing_thought_signature",
}

// assertNoRelayKeywords 断言对外文字不含 new-api 等中转的自动禁用关键词（overloadRelayKeywords，含 api/retry_hint_test.go 与
// docs/protocol.md 列出的那些）；按小写子串比对，另比对去掉空格与下划线后的写法（apikey、notallowed）
func assertNoRelayKeywords(t *testing.T, label string, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	squeezed := strings.NewReplacer(" ", "", "_", "").Replace(lower)
	for _, keyword := range append(append([]string(nil), overloadRelayKeywords...), "api_key", "not allowed") {
		if strings.Contains(lower, keyword) || strings.Contains(squeezed, strings.NewReplacer(" ", "", "_", "").Replace(keyword)) {
			t.Fatalf("%s 不应含中转的自动禁用关键词 %q: %s", label, keyword, text)
		}
	}
}

// antiTruncationEndpoints 为五种入口的流式与非流式（与普通请求金样同一组请求，模型名带 long-）
func antiTruncationEndpoints() []struct {
	name, path, body string
	header           map[string]string
} {
	endpoints := make([]struct {
		name, path, body string
		header           map[string]string
	}, 0, len(plainGoldenEndpoints))
	for _, endpoint := range plainGoldenEndpoints {
		endpoint.path = strings.Replace(endpoint.path, "models/gemini-3.8-flash", "models/long-gemini-3.8-flash", 1)
		endpoint.body = strings.Replace(endpoint.body, `"model":"gemini-3.8-flash"`, `"model":"long-gemini-3.8-flash"`, 1)
		endpoints = append(endpoints, endpoint)
	}
	return endpoints
}

// rescuedReply 为生成服务对 long- 请求交出的事件：第一轮的思考与半截正文、救援轮接着写的正文（救援轮的思考不输出），合并后的一份用量，
// 最后一个结束事件（救回时为 stop，救不回时为 max_tokens 加真实原因）
func rescuedReply(finish aistudio.Event) []aistudio.Event {
	finish.Kind = aistudio.EventFinish
	return []aistudio.Event{
		{Kind: aistudio.EventReasoning, Text: "第一轮的思考"},
		{Kind: aistudio.EventText, Text: "第一轮写到一半，"},
		{Kind: aistudio.EventText, Text: "救援轮接着写完。"},
		{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 10, OutputTokens: 300, ReasoningTokens: 5, TotalTokens: 315}},
		finish,
	}
}

// protocolOutcome 为从一个响应里读出的结果
type protocolOutcome struct {
	// text 为合并后的可见正文；finishes 为每个结束块的结束原因（Responses 为 status 或 status/incomplete_details.reason）
	text     string
	finishes []string
	// usages 为带最终用量的对象个数；providers 为规定位置上的 provider_finish_reason，providerKeys 为响应里 provider_finish_reason 出现的次数
	usages       int
	providers    []string
	providerKeys int
	// finishMessage 为 Gemini 的 finishMessage；textBlocks 为 Anthropic 流式的 text content block 个数
	finishMessage string
	textBlocks    int
}

func mapAt(value any, keys ...string) map[string]any {
	current, _ := value.(map[string]any)
	for _, key := range keys {
		current, _ = current[key].(map[string]any)
	}
	return current
}

func listAt(value map[string]any, key string) []any {
	list, _ := value[key].([]any)
	return list
}

// parseProtocolOutcome 按入口读出响应里的正文、结束原因、用量与 provider_finish_reason
func parseProtocolOutcome(t *testing.T, endpoint string, body string) protocolOutcome {
	t.Helper()
	outcome := protocolOutcome{providerKeys: strings.Count(body, `"provider_finish_reason"`)}
	stream := strings.HasSuffix(endpoint, "-stream")
	var documents []map[string]any
	if stream {
		documents = sseData(t, body)
	} else {
		var document map[string]any
		if err := json.Unmarshal([]byte(body), &document); err != nil {
			t.Fatalf("%s：响应不是 JSON: %s", endpoint, body)
		}
		documents = []map[string]any{document}
	}
	addProvider := func(object map[string]any) {
		if reason, ok := object["provider_finish_reason"].(string); ok {
			outcome.providers = append(outcome.providers, reason)
		}
	}
	for _, document := range documents {
		switch strings.TrimSuffix(endpoint, "-stream") {
		case "chat":
			for _, item := range listAt(document, "choices") {
				choice, _ := item.(map[string]any)
				if stream {
					content, _ := mapAt(choice, "delta")["content"].(string)
					outcome.text += content
				} else {
					content, _ := mapAt(choice, "message")["content"].(string)
					outcome.text += content
				}
				if finish, ok := choice["finish_reason"].(string); ok {
					outcome.finishes = append(outcome.finishes, finish)
				}
				addProvider(choice)
			}
			if usage := mapAt(document, "usage"); usage != nil {
				outcome.usages++
			}
		case "anthropic":
			if !stream {
				for _, item := range listAt(document, "content") {
					if block, _ := item.(map[string]any); block["type"] == "text" {
						text, _ := block["text"].(string)
						outcome.text += text
					}
				}
				outcome.finishes = append(outcome.finishes, fmt.Sprint(document["stop_reason"]))
				addProvider(document)
				if mapAt(document, "usage") != nil {
					outcome.usages++
				}
				continue
			}
			switch document["type"] {
			case "content_block_start":
				if mapAt(document, "content_block")["type"] == "text" {
					outcome.textBlocks++
				}
			case "content_block_delta":
				if delta := mapAt(document, "delta"); delta["type"] == "text_delta" {
					text, _ := delta["text"].(string)
					outcome.text += text
				}
			case "message_delta":
				delta := mapAt(document, "delta")
				outcome.finishes = append(outcome.finishes, fmt.Sprint(delta["stop_reason"]))
				addProvider(delta)
				if mapAt(document, "usage") != nil {
					outcome.usages++
				}
			}
		case "responses":
			response := document
			if stream {
				switch document["type"] {
				case "response.output_text.delta":
					delta, _ := document["delta"].(string)
					outcome.text += delta
					continue
				case "response.completed", "response.incomplete":
					response = mapAt(document, "response")
				default:
					continue
				}
			} else {
				outcome.text, _ = response["output_text"].(string)
			}
			finish := fmt.Sprint(response["status"])
			if details := mapAt(response, "incomplete_details"); details != nil {
				finish += "/" + fmt.Sprint(details["reason"])
			}
			outcome.finishes = append(outcome.finishes, finish)
			addProvider(response)
			if mapAt(response, "usage") != nil {
				outcome.usages++
			}
		case "gemini":
			for _, item := range listAt(document, "candidates") {
				candidate, _ := item.(map[string]any)
				for _, part := range listAt(mapAt(candidate, "content"), "parts") {
					if part, _ := part.(map[string]any); part["thought"] != true {
						text, _ := part["text"].(string)
						outcome.text += text
					}
				}
				if finish, ok := candidate["finishReason"].(string); ok {
					outcome.finishes = append(outcome.finishes, finish)
					outcome.finishMessage, _ = candidate["finishMessage"].(string)
				}
			}
			if mapAt(document, "usageMetadata") != nil {
				outcome.usages++
			}
		case "interactions":
			if !stream {
				for _, item := range listAt(document, "steps") {
					if step, _ := item.(map[string]any); step["type"] == "model_output" {
						for _, part := range listAt(step, "content") {
							text, _ := mapAt(part)["text"].(string)
							outcome.text += text
						}
					}
				}
				outcome.finishes = append(outcome.finishes, fmt.Sprint(document["status"]))
				if mapAt(document, "usage") != nil {
					outcome.usages++
				}
				continue
			}
			switch document["event_type"] {
			case "step.delta":
				if delta := mapAt(document, "delta"); delta["type"] == "text" {
					text, _ := delta["text"].(string)
					outcome.text += text
				}
			case "interaction.completed":
				interaction := mapAt(document, "interaction")
				outcome.finishes = append(outcome.finishes, fmt.Sprint(interaction["status"]))
				if mapAt(interaction, "usage") != nil {
					outcome.usages++
				}
			}
		}
	}
	return outcome
}

// antiTruncationFinishes 为各入口的结束原因：救不回（max_tokens）与救回（stop）
var antiTruncationFinishes = map[string]struct{ partial, recovered string }{
	"chat":         {partial: "length", recovered: "stop"},
	"anthropic":    {partial: "max_tokens", recovered: "end_turn"},
	"responses":    {partial: "incomplete/max_output_tokens", recovered: "completed"},
	"gemini":       {partial: "MAX_TOKENS", recovered: "STOP"},
	"interactions": {partial: "incomplete", recovered: "completed"},
}

// TestAntiTruncationProtocolOutputs 五种入口 × 流式与非流式：合并后的全文、只有一个结束原因与一份用量；救不回时 provider_finish_reason
// 在 OpenAI 的 choice 级、Anthropic 的 message_delta（非流式在 message 上，与现有附加字段位置相同）、Responses 的 response 上各出现一次，
// Gemini 不写这个字段、按原因写 finishMessage，Interactions 只有状态 incomplete；救回时按正常结束，不带 provider_finish_reason 与说明。
// Anthropic 流式只有一个 text content block（续写正文不新开）
func TestAntiTruncationProtocolOutputs(t *testing.T) {
	for _, test := range []struct {
		name     string
		finish   aistudio.Event
		provider string
	}{
		{name: "救不回", finish: aistudio.Event{FinishReason: "max_tokens", ProviderReason: "interrupted"}, provider: "interrupted"},
		{name: "救回", finish: aistudio.Event{FinishReason: "stop"}},
	} {
		for _, endpoint := range antiTruncationEndpoints() {
			t.Run(test.name+"/"+endpoint.name, func(t *testing.T) {
				service := &sequenceService{modelListService: modelListService{models: longTestModels()}, replies: [][]aistudio.Event{rescuedReply(test.finish)}}
				recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
				body := recorder.Body.String()
				if recorder.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", recorder.Code, body)
				}
				if request := service.request(t, 0); !request.LongOutput || request.Model != "gemini-3.8-flash" {
					t.Fatalf("应按 long- 请求交给生成服务: model=%s long=%v", request.Model, request.LongOutput)
				}
				format := strings.TrimSuffix(endpoint.name, "-stream")
				outcome := parseProtocolOutcome(t, endpoint.name, body)
				want := antiTruncationFinishes[format].recovered
				if test.provider != "" {
					want = antiTruncationFinishes[format].partial
				}
				if outcome.text != "第一轮写到一半，救援轮接着写完。" {
					t.Fatalf("正文 = %q，期望合并后的全文: %s", outcome.text, body)
				}
				if len(outcome.finishes) != 1 || outcome.finishes[0] != want {
					t.Fatalf("结束原因 = %q，期望只有一个 %q: %s", outcome.finishes, want, body)
				}
				if outcome.usages != 1 {
					t.Fatalf("用量出现 %d 次，期望一份: %s", outcome.usages, body)
				}
				switch {
				case test.provider == "" || format == "gemini" || format == "interactions":
					if outcome.providerKeys != 0 {
						t.Fatalf("不应带 provider_finish_reason: %s", body)
					}
				case len(outcome.providers) != 1 || outcome.providers[0] != test.provider || outcome.providerKeys != 1:
					t.Fatalf("provider_finish_reason = %q（共出现 %d 次），期望在规定位置出现一次 %q: %s", outcome.providers, outcome.providerKeys, test.provider, body)
				}
				if format == "gemini" {
					wantMessage := ""
					if test.provider != "" {
						wantMessage = geminiInterruptedFinishMessage
					}
					if outcome.finishMessage != wantMessage {
						t.Fatalf("finishMessage = %q，期望 %q", outcome.finishMessage, wantMessage)
					}
				}
				if endpoint.name == "anthropic-stream" && outcome.textBlocks != 1 {
					t.Fatalf("text content block %d 个，续写正文不应新开: %s", outcome.textBlocks, body)
				}
			})
		}
	}
}

// TestAntiTruncationProviderReasonValues provider_finish_reason 的每个取值原样写出；Gemini 按原因各用一句英文 finishMessage（优先于上游的
// finishMessage）；这些取值与文案都不含中转的自动禁用关键词
func TestAntiTruncationProviderReasonValues(t *testing.T) {
	wantMessages := map[string]string{
		"interrupted":               "Response was interrupted upstream; partial output returned.",
		"malformed_response":        "Response ended with a malformed upstream response; partial output returned.",
		"policy_frame":              "Response stopped after a suspected upstream notice frame; partial output returned.",
		"other":                     "Response ended early upstream (other); partial output returned.",
		"unspecified":               "Response ended early upstream (unspecified); partial output returned.",
		"malformed_function_call":   "Response ended early upstream (malformed_function_call); partial output returned.",
		"unexpected_tool_call":      "Response ended early upstream (unexpected_tool_call); partial output returned.",
		"too_many_tool_calls":       "Response ended early upstream (too_many_tool_calls); partial output returned.",
		"missing_thought_signature": "Response ended early upstream (missing_thought_signature); partial output returned.",
	}
	for _, reason := range antiTruncationProviderReasons {
		assertNoRelayKeywords(t, "provider_finish_reason "+reason, reason)
		assertNoRelayKeywords(t, "finishMessage "+reason, geminiProviderFinishMessage(reason))
		if got := geminiProviderFinishMessage(reason); got != wantMessages[reason] {
			t.Fatalf("%s：finishMessage = %q，期望 %q", reason, got, wantMessages[reason])
		}
		// 上游原有的结束说明不再写出：救不回时按真实原因说明
		finish := aistudio.Event{FinishReason: "max_tokens", ProviderReason: reason, FinishMessage: "Upstream note."}
		for _, endpoint := range antiTruncationEndpoints() {
			format := strings.TrimSuffix(endpoint.name, "-stream")
			service := &sequenceService{modelListService: modelListService{models: longTestModels()}, replies: [][]aistudio.Event{rescuedReply(finish)}}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
			outcome := parseProtocolOutcome(t, endpoint.name, recorder.Body.String())
			if recorder.Code != http.StatusOK || len(outcome.finishes) != 1 || outcome.finishes[0] != antiTruncationFinishes[format].partial {
				t.Fatalf("%s %s：status=%d 结束原因=%q: %s", reason, endpoint.name, recorder.Code, outcome.finishes, recorder.Body.String())
			}
			switch format {
			case "chat", "anthropic", "responses":
				if len(outcome.providers) != 1 || outcome.providers[0] != reason {
					t.Fatalf("%s %s：provider_finish_reason = %q", reason, endpoint.name, outcome.providers)
				}
			case "gemini":
				if outcome.finishMessage != wantMessages[reason] || strings.Contains(recorder.Body.String(), "Upstream note.") {
					t.Fatalf("%s %s：finishMessage = %q，期望按原因的说明且优先于上游说明", reason, endpoint.name, outcome.finishMessage)
				}
			}
		}
	}
}

// TestAntiTruncationPromptBlockedProtocols 救援轮的请求被 promptFeedback 拦截（判定表第 17 行，结束原因 prompt_<原因>，结束事件带
// PromptBlocked）：五种入口的流式与非流式都按内容拦截结束（content_filter、refusal、incomplete/content_filter、对应的 Gemini 枚举、
// incomplete），拦截原因为 other、unspecified、不认识的编号时也一样，不落到正常结束；已写内容保留，不附抗截断的 finishMessage，
// Gemini 的 finishMessage 与第一轮就被拦截时 400 的错误消息相同。同形的结束原因不带 PromptBlocked（上游写成 PROMPT_<X> 的表外名称）时
// 照未知的非标准原因写出：stop 加 provider_finish_reason，Gemini 为 OTHER、不补 finishMessage
func TestAntiTruncationPromptBlockedProtocols(t *testing.T) {
	for _, test := range []struct {
		reason, gemini, message string
	}{
		{reason: "prompt_safety", gemini: "SAFETY", message: "Prompt was blocked due to safety reasons. (blockReason: SAFETY)"},
		{reason: "prompt_prohibited_content", gemini: "PROHIBITED_CONTENT", message: "Prompt was blocked due to prohibited content. (blockReason: PROHIBITED_CONTENT)"},
		{reason: "prompt_blocklist", gemini: "BLOCKLIST",
			message: "Prompt was blocked due to the terms which are included from the terminology blocklist. (blockReason: BLOCKLIST)"},
		{reason: "prompt_image_safety", gemini: "IMAGE_SAFETY", message: "Candidates blocked due to unsafe image generation content. (blockReason: IMAGE_SAFETY)"},
		{reason: "prompt_other", gemini: "OTHER", message: "Prompt was blocked due to unknown reasons. (blockReason: OTHER)"},
		{reason: "prompt_unspecified", gemini: "OTHER", message: "Prompt was blocked. (blockReason: UNSPECIFIED)"},
		{reason: "prompt_provider_9", gemini: "OTHER", message: "Prompt was blocked. (blockReason: PROVIDER_9)"},
	} {
		if got := geminiFinishReason(test.reason, true); got != test.gemini {
			t.Fatalf("%s：Gemini 结束原因 = %q，期望 %q", test.reason, got, test.gemini)
		}
		if got := geminiFinishReason(test.reason, false); got != "OTHER" {
			t.Fatalf("%s 不带 PromptBlocked：Gemini 结束原因 = %q，期望 OTHER", test.reason, got)
		}
		assertNoRelayKeywords(t, test.reason+" finishMessage", test.message)
		// 与第一轮就被拦截时的 400 同一套文案（解码器给出的拦截原因与 prompt_ 之后的部分相同，见 aistudio 的 judgeError）
		firstRound := publicErrorFor(&aistudio.PromptFeedbackError{Reason: strings.TrimPrefix(test.reason, "prompt_")}, "test-model")
		if firstRound.Status != http.StatusBadRequest || firstRound.Message != test.message {
			t.Fatalf("%s：第一轮 400 的消息 = %d %q，期望与 finishMessage 相同的 %q", test.reason, firstRound.Status, firstRound.Message, test.message)
		}
		want := map[string]string{
			"chat": "content_filter", "anthropic": "refusal", "responses": "incomplete/content_filter", "gemini": test.gemini, "interactions": "incomplete",
		}
		spoofed := map[string]string{"chat": "stop", "anthropic": "end_turn", "responses": "completed", "gemini": "OTHER", "interactions": "completed"}
		for _, endpoint := range antiTruncationEndpoints() {
			format := strings.TrimSuffix(endpoint.name, "-stream")
			service := &sequenceService{modelListService: modelListService{models: longTestModels()},
				replies: [][]aistudio.Event{rescuedReply(aistudio.Event{FinishReason: test.reason})}}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
			body := recorder.Body.String()
			outcome := parseProtocolOutcome(t, endpoint.name, body)
			if recorder.Code != http.StatusOK || len(outcome.finishes) != 1 || outcome.finishes[0] != spoofed[format] || outcome.finishMessage != "" {
				t.Fatalf("%s 不带 PromptBlocked %s：status=%d 结束原因=%q finishMessage=%q: %s",
					test.reason, endpoint.name, recorder.Code, outcome.finishes, outcome.finishMessage, body)
			}
			if format != "gemini" && format != "interactions" && (len(outcome.providers) != 1 || outcome.providers[0] != test.reason) {
				t.Fatalf("%s 不带 PromptBlocked %s：provider_finish_reason = %q: %s", test.reason, endpoint.name, outcome.providers, body)
			}
			service = &sequenceService{modelListService: modelListService{models: longTestModels()},
				replies: [][]aistudio.Event{rescuedReply(aistudio.Event{FinishReason: test.reason, PromptBlocked: true})}}
			recorder = postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
			body = recorder.Body.String()
			outcome = parseProtocolOutcome(t, endpoint.name, body)
			if recorder.Code != http.StatusOK || outcome.text != "第一轮写到一半，救援轮接着写完。" || len(outcome.finishes) != 1 || outcome.finishes[0] != want[format] {
				t.Fatalf("%s %s：status=%d 正文=%q 结束原因=%q: %s", test.reason, endpoint.name, recorder.Code, outcome.text, outcome.finishes, body)
			}
			if format == "gemini" && outcome.finishMessage != test.message {
				t.Fatalf("%s %s：finishMessage = %q，期望拦截原因的官方说明 %q", test.reason, endpoint.name, outcome.finishMessage, test.message)
			}
			if format != "gemini" && format != "interactions" && (len(outcome.providers) != 1 || outcome.providers[0] != test.reason || outcome.providerKeys != 1) {
				t.Fatalf("%s %s：provider_finish_reason = %q（共出现 %d 次），期望一次 %q: %s", test.reason, endpoint.name, outcome.providers, outcome.providerKeys, test.reason, body)
			}
		}
	}
}

// TestAntiTruncationFailedErrorPublic 抗截断救不回、按配置返回错误（*aistudio.AntiTruncationFailedError，3.7.4）：一律 502 INTERNAL 与固定英文
// 文案，不按里面最后一轮的错误（上游 500、504、429、本服务期限）映射，不带 Retry-After、原因头与重试提示，上游原文不对外；断流类原因写
// interrupted 的句子，上游异常结束类原因写明原因，名单外的文字不进消息；文案不含中转的自动禁用关键词
func TestAntiTruncationFailedErrorPublic(t *testing.T) {
	causes := map[string]error{
		"无":      nil,
		"上游 500": &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "internal secret detail"},
		"上游 504": &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusGatewayTimeout, Code: 4, Message: "Deadline expired"},
		"上游 429": &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota"},
		"本服务期限":  &aistudio.ContinuationInterruptedError{Cause: &aistudio.RoundDeadlineError{Stage: aistudio.RoundDeadlineTotal, Reason: "总时长上限到期"}},
		"期限到期":   fmt.Errorf("读取上游: %w", context.DeadlineExceeded),
		"冷却":     &aistudio.AllCoolingError{ModelID: "test-model", Until: time.Now().Add(time.Minute)},
	}
	for _, test := range []struct {
		reason, want string
	}{
		{reason: "interrupted", want: "The response was interrupted upstream and could not be completed. Please retry."},
		{reason: "", want: "The response was interrupted upstream and could not be completed. Please retry."},
		{reason: "other", want: "The response ended early upstream (other) and could not be completed. Please retry."},
		{reason: "unspecified", want: "The response ended early upstream (unspecified) and could not be completed. Please retry."},
		{reason: "malformed_function_call", want: "The response ended early upstream (malformed_function_call) and could not be completed. Please retry."},
		{reason: "unexpected_tool_call", want: "The response ended early upstream (unexpected_tool_call) and could not be completed. Please retry."},
		{reason: "too_many_tool_calls", want: "The response ended early upstream (too_many_tool_calls) and could not be completed. Please retry."},
		{reason: "missing_thought_signature", want: "The response ended early upstream (missing_thought_signature) and could not be completed. Please retry."},
		{reason: "billing_unknown", want: "The response was interrupted upstream and could not be completed. Please retry."},
	} {
		assertNoRelayKeywords(t, "502 文案 "+test.reason, test.want)
		for name, cause := range causes {
			err := error(&aistudio.AntiTruncationFailedError{Reason: test.reason, Cause: cause})
			for _, wrapped := range []error{err, fmt.Errorf("生成: %w", err)} {
				public, seconds := publicErrorWithRetry(wrapped, "test-model")
				if public.Status != http.StatusBadGateway || public.RPC != "INTERNAL" || public.Message != test.want || seconds != 0 {
					t.Fatalf("%s/%s：对外错误 = %+v（重试 %d 秒），期望 502 INTERNAL %q", test.reason, name, public, seconds, test.want)
				}
				if status := statusFromError(wrapped); status != http.StatusBadGateway {
					t.Fatalf("%s/%s：statusFromError = %d", test.reason, name, status)
				}
			}
		}
	}
}

// TestAntiTruncationFailedErrorProtocols 五种入口：非流式在交出正文之后遇到 *AntiTruncationFailedError 时回 HTTP 502、官方格式的错误体与固定文案，
// 已写内容丢掉、上游原文不对外、不写 Retry-After 与原因头；流式（响应头已提交）写流内错误，消息相同
func TestAntiTruncationFailedErrorProtocols(t *testing.T) {
	const message = "The response was interrupted upstream and could not be completed. Please retry."
	cause := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota"}
	reply := []aistudio.Event{
		{Kind: aistudio.EventText, Text: "已写的一段"},
		{Kind: aistudio.EventError, Err: &aistudio.AntiTruncationFailedError{Reason: "interrupted", Cause: cause}},
	}
	for _, endpoint := range antiTruncationEndpoints() {
		t.Run(endpoint.name, func(t *testing.T) {
			service := &sequenceService{modelListService: modelListService{models: longTestModels()}, replies: [][]aistudio.Event{reply}}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
			body := recorder.Body.String()
			if !strings.Contains(body, message) || strings.Contains(body, "exceeded your current quota") {
				t.Fatalf("错误消息应为固定文案、不含上游原文: %s", body)
			}
			if recorder.Header().Get("Retry-After") != "" || recorder.Header().Get(LimitReasonHeader) != "" {
				t.Fatalf("不应写 Retry-After 与原因头: %v", recorder.Header())
			}
			if strings.HasSuffix(endpoint.name, "-stream") {
				if recorder.Code != http.StatusOK {
					t.Fatalf("流式在响应头提交后应写流内错误: status=%d", recorder.Code)
				}
				return
			}
			if recorder.Code != http.StatusBadGateway || strings.Contains(body, "已写的一段") {
				t.Fatalf("非流式应回 502、丢掉已写内容: status=%d body=%s", recorder.Code, body)
			}
		})
	}
}

// TestAntiTruncationHeartbeatBetweenRounds 续写两轮之间的空档（准备救援轮、等号池准入）里 OpenAI、Anthropic 与 Responses 照常写心跳
// （Gemini 见 TestLongOutputHeartbeatBetweenRounds），两轮的正文接在同一条流里、只有一个结束。在 synctest 气泡里按假时钟走
func TestAntiTruncationHeartbeatBetweenRounds(t *testing.T) {
	for _, test := range []struct {
		endpoint  string
		heartbeat func(body string) bool
	}{
		{endpoint: "chat-stream", heartbeat: func(body string) bool {
			return strings.Contains(body, `"choices":[{"delta":{},"finish_reason":null,"index":0}]`)
		}},
		{endpoint: "anthropic-stream", heartbeat: func(body string) bool { return strings.Contains(body, "event: ping\n") }},
		{endpoint: "responses-stream", heartbeat: func(body string) bool {
			return strings.Contains(body, "event: response.in_progress\n") || strings.Contains(body, ": ping\n")
		}},
	} {
		t.Run(test.endpoint, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withHeartbeatInterval(t, 30*time.Millisecond)
				responsesProgressAfterOverride.Store(int64(30 * time.Millisecond))
				t.Cleanup(func() { responsesProgressAfterOverride.Store(0) })
				steps := []pacedStep{
					{event: aistudio.Event{Kind: aistudio.EventText, Text: "第一轮写到一半，"}},
					{delay: 150 * time.Millisecond, event: aistudio.Event{Kind: aistudio.EventText, Text: "救援轮接着写完。"}},
					{event: aistudio.Event{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 10, OutputTokens: 300, TotalTokens: 310}}},
					{event: aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "max_tokens", ProviderReason: "interrupted"}},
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
				service := &pacedEventsService{modelListService: modelListService{models: longTestModels()}, steps: steps}
				recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
				body := recorder.Body.String()
				first, second := strings.Index(body, "第一轮写到一半，"), strings.Index(body, "救援轮接着写完。")
				if first < 0 || second < first || !test.heartbeat(body[first:second]) {
					t.Fatalf("两轮之间应有心跳: %s", body)
				}
				outcome := parseProtocolOutcome(t, endpoint.name, body)
				if outcome.text != "第一轮写到一半，救援轮接着写完。" || len(outcome.finishes) != 1 || len(outcome.providers) != 1 {
					t.Fatalf("结果 = %+v: %s", outcome, body)
				}
			})
		})
	}
}

// TestAntiTruncationErrorBeforeContent 第一轮还没交出内容就失败时与普通请求相同：*AntiTruncationFailedError 以外的错误照旧映射
// （这里为上游 429 → 429 与官方限流文案），不受新分支影响
func TestAntiTruncationErrorBeforeContent(t *testing.T) {
	upstream := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota"}
	if public := publicErrorFor(upstream, "test-model"); public.Status != http.StatusTooManyRequests || public.Message != officialExhaustedMessage {
		t.Fatalf("普通错误的映射不应改变: %+v", public)
	}
	if public := publicErrorFor(fmt.Errorf("x: %w", context.DeadlineExceeded), "test-model"); public.Status != http.StatusGatewayTimeout {
		t.Fatalf("期限到期的映射不应改变: %+v", public)
	}
	var failed *aistudio.AntiTruncationFailedError
	if errors.As(upstream, &failed) {
		t.Fatal("普通错误不应被认成抗截断失败")
	}
}

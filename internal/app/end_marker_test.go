package app

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 2 步子步（结束标记与标记核对轮）在生成服务与协议入口上的测试辅助：假上游模拟听话的模型

// endMarkerRule 为结束标记规则的开头（请求体带着它即加了结束标记）
const endMarkerRule = "Completion marker:"

// visibleTextPart 匹配流里只有正文的 part（[null,"正文"]；思考 part 后面还有字段）
var visibleTextPart = regexp.MustCompile(`\[null,"(?:[^"\\]|\\.)*"\]`)

// obeyEndMarker 模拟听话的模型：流里 stop 完成帧（不带内容、终止原因为 1）之前已经有正文时，在它之前补一个正文帧 "\n[[END]]"。原先写好的
// 流按“回复写完、以 stop 结束”构造，加了标记规则的请求里这样的回复结尾带着标记；空回复与只有思考的回复不补
func obeyEndMarker(stream string) string {
	marker := longTextOnlyFrame("\n[[END]]") + ","
	var out strings.Builder
	for {
		index := -1
		for _, pattern := range []string{`[[[null,1]`, `[[[null,1,`} {
			if found := strings.Index(stream, pattern); found >= 0 && (index < 0 || found < index) {
				index = found
			}
		}
		if index < 0 {
			out.WriteString(stream)
			return out.String()
		}
		out.WriteString(stream[:index])
		if visibleTextPart.MatchString(stream[:index]) {
			out.WriteString(marker)
		}
		out.WriteString(stream[index : index+3])
		stream = stream[index+3:]
	}
}

// sentBodies 返回各次发送的请求体
func (upstream *longRuntimeUpstream) sentBodies() []string {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return append([]string(nil), upstream.requests...)
}

// markerReplyStream 为听话的模型写完时的一轮：正文之后单独一行的 **[[END]]**（标记分在几个帧里），以 stop 结束
func markerReplyStream() string {
	return rawStream(longTextOnlyFrame("第一行。\n第二行"), longTextOnlyFrame("。\n**[[EN"), longTextOnlyFrame("D]]**\n"), `[[[null,1]],null,[10,5,15]]`)
}

// TestEndMarkerProtocolsEndToEnd 五种对外入口（OpenAI Chat、Responses、Gemini、Anthropic Messages、Interactions）× 流式与非流式：long- 请求的
// 请求体带结束标记规则，模型在结尾写的 [[END]]（分在几个帧里）一律删掉，客户端看不到；以 stop 正常结束，不发核对轮
func TestEndMarkerProtocolsEndToEnd(t *testing.T) {
	finishes := map[string]string{"chat": `"finish_reason":"stop"`, "anthropic": `"stop_reason":"end_turn"`, "responses": "completed",
		"gemini": `"finishReason":"STOP"`, "interactions": `"status":"completed"`}
	for _, endpoint := range antiTruncationProtocolEndpoints {
		t.Run(endpoint.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: []string{markerReplyStream()}, literal: true}
			service := antiTruncationProtocolService(t, upstream)
			admin := &accessLogCapture{}
			recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
			body := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(entries) != 1 || len(upstream.accounts()) != 1 {
				t.Fatalf("状态 %d，访问日志 %d 条，上游 %d 次: %s", recorder.Code, len(entries), len(upstream.accounts()), body)
			}
			if !strings.Contains(upstream.sentBodies()[0], endMarkerRule) {
				t.Fatal("long- 请求的请求体应带结束标记规则")
			}
			if got := protocolText(t, endpoint.name, body); got != "第一行。\n第二行。" {
				t.Fatalf("正文 = %q: %s", got, body)
			}
			for _, fragment := range []string{"[[END", "END]]", "[[EN", "D]]**"} {
				if strings.Contains(body, fragment) {
					t.Fatalf("客户端不应看到结束标记 %q: %s", fragment, body)
				}
			}
			format := strings.TrimSuffix(endpoint.name, "-stream")
			if format == "responses" {
				if got := responsesFinishes(t, endpoint.name, body); len(got) != 1 || got[0] != finishes[format] {
					t.Fatalf("结束 = %q: %s", got, body)
				}
			} else if !strings.Contains(body, finishes[format]) {
				t.Fatalf("应以 %s 结束: %s", finishes[format], body)
			}
			if !progressLogged(service, "抗截断 | 已加结束标记 [[END]] | 历史补标记=0 条") || entries[0].Recovery != "" {
				t.Fatalf("应写一行已加结束标记、没有救援记录（recovery=%q）", entries[0].Recovery)
			}
		})
	}
}

// TestEndMarkerCheckEndToEnd 标记核对轮经生成服务写日志：缺标记 → 核对轮（方式=标记核对，补用户消息，核对提示原文），只回标记 → 已救回、
// recovery=recovered:marker；仍缺 → 按 stop 结束，写“不续写：核对后仍缺标记”；只回标记之后流尾 5xx → 照样核对通过、按 stop 结束，流尾错误
// 照“回答已完整之后流尾报错”写 WARN（交给生成服务处理账号状态）。客户端看不到标记，只收到一份正文与一个 stop
func TestEndMarkerCheckEndToEnd(t *testing.T) {
	written := rawStream(longTextOnlyFrame("完整的回答。"), `[[[null,1]],null,[10,5,15]]`)
	for _, test := range []struct {
		name, second, text, result string
		// warn 为生成服务应写的 WARN（空为不写“之后流尾报错”）
		warn string
	}{
		{name: "只回标记", second: rawStream(longTextOnlyFrame("[[END]]"), `[[[null,1]],null,[10,2,12]]`), text: "完整的回答。",
			result: "抗截断 | 已救回 | 轮数=2 | 原因=缺结束标记 | 最终结束原因=stop"},
		{name: "仍缺标记", second: rawStream(longTextOnlyFrame("还有一段。"), `[[[null,1]],null,[10,5,15]]`), text: "完整的回答。还有一段。",
			result: "抗截断 | 不续写：核对后仍缺标记"},
		{name: "只回标记之后流尾 500", second: strings.TrimSuffix(rawStream(longTextOnlyFrame("[[END]]")), "]") + `,[13,"internal error"]]`,
			text: "完整的回答。", result: "抗截断 | 已救回 | 轮数=2 | 原因=缺结束标记 | 最终结束原因=stop",
			warn: "回答已完整（完成帧 stop），之后流尾报错，按正常完成 | 错误="},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: []string{written, test.second}, literal: true}
			service := antiTruncationProtocolService(t, upstream)
			admin := &accessLogCapture{}
			recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin,
				"/v1/chat/completions", `{"model":"long-test-model","messages":[{"role":"user","content":"hi"}]}`)
			body := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(entries) != 1 || len(upstream.accounts()) != 2 || protocolText(t, "chat", body) != test.text ||
				strings.Count(body, `"finish_reason":"stop"`) != 1 || strings.Contains(body, "END") {
				t.Fatalf("状态 %d，上游 %d 次: %s", recorder.Code, len(upstream.accounts()), body)
			}
			if !strings.Contains(upstream.sentBodies()[1], "Your previous message ended without the completion marker [[END]].") {
				t.Fatal("核对轮应补核对提示")
			}
			if entries[0].Recovery != "recovered:marker" {
				t.Fatalf("recovery = %q", entries[0].Recovery)
			}
			for _, line := range []string{
				"抗截断 | 已加结束标记 [[END]] | 历史补标记=0 条",
				"自动续写 | 第 1 轮结束 | 方式=标记核对 | 本轮结束原因=stop |",
				"| 下一步=第 2 轮（补用户消息）",
				test.result,
			} {
				if !progressLogged(service, line) {
					t.Fatalf("请求日志里没有 %q", line)
				}
			}
			if logged := progressLogged(service, "之后流尾报错"); logged != (test.warn != "") || test.warn != "" && !progressLogged(service, test.warn) {
				t.Fatalf("流尾报错的 WARN 应为 %q: %v", test.warn, serviceLogMessages(service.requests))
			}
		})
	}
}

// TestRecoveryResultMessageMarker 标记核对之后仍缺标记（发过救援轮、按 stop 结束）写“不续写：核对后仍缺标记”，不写“已救回”
func TestRecoveryResultMessageMarker(t *testing.T) {
	for _, progress := range []aistudio.ContinuationProgress{
		{Result: "recovered", Round: 2, Rescues: 1, Triggers: []string{"缺结束标记"}, Finish: "stop", Stop: "核对后仍缺标记"},
		{Round: 1, Finish: "stop", Stop: "核对后仍缺标记"},
	} {
		if level, message := recoveryResultMessage(progress); level != "INFO" || message != "抗截断 | 不续写：核对后仍缺标记" {
			t.Fatalf("结果 %+v：日志 = %s %q", progress, level, message)
		}
	}
}

// TestEndMarkerSignedThinkingAnthropic 带签名的思考末尾被结束标记过滤器扣住（思考摘要停在 "**" 上）：Anthropic 流式仍是一个带签名的思考块，
// 不在签名处把思考切成两个没有签名的块、中间夹 redacted_thinking（与不过滤时相同）
func TestEndMarkerSignedThinkingAnthropic(t *testing.T) {
	thought := func(text, signature string) string {
		part := `[null,"` + text + `",null,null,null,null,null,null,null,null,null,null,true`
		if signature != "" {
			part += `,null,"` + signature + `"`
		}
		return `[[[[[` + part + `]],"model"]]]]`
	}
	stream := rawStream(thought("**Planning the reply", ""), thought("**", "sig-a"), longTextOnlyFrame("答案。"), longTextOnlyFrame("\n[[END]]"),
		`[[[null,1]],null,[10,5,15]]`)
	upstream := &longRuntimeUpstream{streams: []string{stream}, literal: true}
	service := antiTruncationProtocolService(t, upstream)
	admin := &accessLogCapture{}
	recorder, _ := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/messages",
		`{"model":"long-test-model","stream":true,"max_tokens":8192,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || len(upstream.accounts()) != 1 || strings.Contains(body, "END") {
		t.Fatalf("状态 %d，上游 %d 次: %s", recorder.Code, len(upstream.accounts()), body)
	}
	if strings.Count(body, `"type":"thinking"`) != 1 || strings.Contains(body, "redacted_thinking") ||
		strings.Count(body, `"signature":"sig-a"`) != 1 || !strings.Contains(body, `"thinking":"**"`) {
		t.Fatalf("应是一个带签名的思考块: %s", body)
	}
	if strings.Index(body, `"thinking":"**"`) > strings.Index(body, `"signature":"sig-a"`) {
		t.Fatalf("签名应在思考之后: %s", body)
	}
}

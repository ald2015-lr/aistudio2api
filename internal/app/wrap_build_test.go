package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 4 步 at4b（Build 上的 full- 工具包裹，docs/anti-truncation.md 3.6.9）的生成服务端到端测试：号池里 Playground 都在冷却、Build 可用，能包裹
// 的 full- 请求（目录有 function_declarations 能力）落到 Build 时同样包裹，各轮请求体的 toolConfig 为 ANY + ["final"]；真实的 Build 解码与续写循环
// （假上游返回 final 调用）经 OpenAI Chat 与 Gemini 两种入口写出，客户端看不到任何 final、函数调用、tool_calls 与 functionCall

// wrapBuildProtocolService 返回经 API 发 full- 请求用的生成服务：Playground 都在冷却、Build 可用，模型目录有 function_declarations 能力（能包裹），
// unary 为只限付费权益的模型（Build 上经单次代理调用）
func wrapBuildProtocolService(t *testing.T, upstream *longRuntimeUpstream, unary bool) *trackedService {
	t.Helper()
	return buildProtocolServiceWith(t, upstream, unary, []int{1, 10}, map[string]bool{"chat_model": true, "function_declarations": true})
}

// buildFinalChunk 为一个 Gemini API 响应：若干 final 调用（content、more），finish 不为空时带 finishReason
func buildFinalChunk(finish string, chunks ...struct {
	content string
	more    bool
}) map[string]any {
	parts := make([]any, 0, len(chunks))
	for _, chunk := range chunks {
		parts = append(parts, map[string]any{"functionCall": map[string]any{"name": "final", "args": map[string]any{"content": chunk.content, "more": chunk.more}}})
	}
	if len(parts) == 0 {
		parts = append(parts, map[string]any{"text": ""})
	}
	candidate := map[string]any{"content": map[string]any{"role": "model", "parts": parts}}
	if finish != "" {
		candidate["finishReason"] = finish
	}
	return map[string]any{
		"candidates": []any{candidate}, "usageMetadata": map[string]any{"promptTokenCount": 20, "candidatesTokenCount": 5, "totalTokenCount": 25},
	}
}

// buildProxyItem 把一个 Gemini API 响应写成代理响应的一项（field 1 为 JSON 字符串）
func buildProxyItem(response map[string]any) string {
	encoded, _ := json.Marshal(response)
	quoted, _ := json.Marshal(string(encoded))
	return "[" + string(quoted) + "]"
}

// buildFinalRound 为 Build 上一轮包裹的响应：流式为每个 final 调用一个 chunk、最后一个完成 chunk；单次调用为一个响应（全部 final 调用与 finishReason）
func buildFinalRound(unary bool, finish string, chunks ...struct {
	content string
	more    bool
}) string {
	if unary {
		return buildProxyItem(buildFinalChunk(finish, chunks...))
	}
	items := make([]string, 0, len(chunks)+1)
	for _, item := range chunks {
		items = append(items, buildProxyItem(buildFinalChunk("", item)))
	}
	items = append(items, buildProxyItem(buildFinalChunk(finish)))
	return "[[" + strings.Join(items, ",") + "]]"
}

// TestWrapBuildProtocolsEndToEnd OpenAI Chat 与 Gemini 两种入口（流式与非流式）× Build 流式与单次调用：包裹的 full- 请求第一轮 stop 而 more=true（2 段）、
// 第二轮写完时客户端收到还原、拼接后的全文，只有一个正常结束，看不到任何 final、函数调用、tool_calls、functionCall；两轮都经 Build 发送、toolConfig 为
// ANY + ["final"]、不加结束标记规则；请求标志记 wrap，recovery 为 recovered:more；时间线写“工具包裹 | 已启用 | 声明=final”与经 Build 发送的说明
func TestWrapBuildProtocolsEndToEnd(t *testing.T) {
	finishes := map[string]string{"chat": `"finish_reason":"stop"`, "gemini": `"finishReason":"STOP"`}
	for _, unary := range []bool{false, true} {
		method := ":streamGenerateContent"
		if unary {
			method = ":generateContent"
		}
		for _, endpoint := range fullProtocolEndpoints() {
			format := strings.TrimSuffix(endpoint.name, "-stream")
			if format != "chat" && format != "gemini" {
				continue
			}
			t.Run(fmt.Sprintf("unary=%v/%s", unary, endpoint.name), func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: []string{
					buildFinalRound(unary, "STOP", chunk("第一段，", true), chunk("", true)),
					buildFinalRound(unary, "STOP", chunk("第二段写完。", false)),
				}}
				service := wrapBuildProtocolService(t, upstream, unary)
				upstream.pool = service.pool
				admin := &accessLogCapture{}
				recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
				body := recorder.Body.String()
				if recorder.Code != http.StatusOK || len(entries) != 1 {
					t.Fatalf("状态 %d，访问日志 %d 条: %s: %v", recorder.Code, len(entries), body, serviceLogMessages(service.requests))
				}
				if got := protocolText(t, endpoint.name, body); got != "第一段，\n\n第二段写完。" {
					t.Fatalf("正文 = %q: %s", got, body)
				}
				for _, leak := range []string{`"name":"final"`, `final(`, `"tool_calls"`, `"finish_reason":"tool_calls"`, "functionCall", `"function_call"`, `"more":`} {
					if strings.Contains(body, leak) {
						t.Fatalf("客户端不应看到 %s: %s", leak, body)
					}
				}
				if count := strings.Count(body, finishes[format]); count != 1 {
					t.Fatalf("结束写法 %s 出现 %d 次: %s", finishes[format], count, body)
				}
				sent := upstream.sentBodies()
				if len(sent) != 2 {
					t.Fatalf("上游收到 %d 次请求，期望 2 次", len(sent))
				}
				for index, request := range sent {
					if !strings.Contains(request, method) || !strings.Contains(request, `\"functionCallingConfig\":{\"allowedFunctionNames\":[\"final\"],\"mode\":\"ANY\"}`) ||
						strings.Contains(request, "Completion marker:") {
						t.Fatalf("第 %d 次请求应经 Build 发送（%s）、toolConfig 为 ANY + [\"final\"]、不加结束标记: %.400s", index+1, method, request)
					}
				}
				if !strings.Contains(sent[1], `\"functionResponse\"`) {
					t.Fatalf("第 2 次请求应按回执续接（functionResponse）")
				}
				if flags := "," + entries[0].RequestFlags + ","; !strings.Contains(flags, ",full,wrap,") {
					t.Fatalf("请求标志 = %q，期望补上 wrap", entries[0].RequestFlags)
				}
				if entries[0].Recovery != "recovered:more" {
					t.Fatalf("recovery = %q", entries[0].Recovery)
				}
				if !progressLogged(service, "工具包裹 | 已启用 | 声明=final") || !progressLogged(service, fmt.Sprintf(longOutputBuildNote, "full-")) ||
					!progressLogged(service, "方式=包裹续写") {
					t.Fatalf("时间线: %v", serviceLogMessages(service.requests))
				}
			})
		}
	}
}

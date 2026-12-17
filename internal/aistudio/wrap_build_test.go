package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// 抗截断第 4 步 at4b（Build 上的 full- 工具包裹，docs/anti-truncation.md 3.6.9 与第 5 节第 4 步、安全必测第 2、3、7、9 条）的测试：at3b、at3c 的关键
// 用例用同一组情形描述分别渲染成 Playground 的 GenerateContent 帧、Build 的流式响应（ProxyStreamedCall）与单次响应（ProxyUnaryCall），三个通道按同一份
// 期望核对（期望即 Playground 的判定，见 build_rescue_test.go 的 runParityCases）；另逐字段核对 Build 请求体：包裹时 toolConfig 为 ANY + ["final"]、
// tools 只有 final 声明，回执续接的批次为 functionCall 与 functionResponse，降级之后 tools 与 toolConfig 与客户端原始请求逐字节相同；带 Google 内置
// 工具、tool_choice=none 时不包裹、请求体不出现 ANY；暂停记忆按 Build 键。假上游不联网

// wrapAnyToolConfig 为包裹时 Build 请求体的 toolConfig（逐字节）
const wrapAnyToolConfig = `{"functionCallingConfig":{"allowedFunctionNames":["final"],"mode":"ANY"}}`

// fFinal 为一个 final 调用（content、more）
func fFinal(content string, more bool) parityFunc {
	return parityFunc{name: wrapFunctionName, args: fmt.Sprintf(`{"content":%s,"more":%t}`, jsonQuote(content), more)}
}

// fCall 为任意函数调用（参数为 JSON 对象原文，signature 为思考签名，空为不带）
func fCall(name, args, signature string) parityFunc {
	return parityFunc{name: name, args: args, signature: signature}
}

// pCalls 为带若干函数调用 part 的一段（带角色与用量）
func pCalls(calls ...parityFunc) parityChunk {
	return parityChunk{finals: calls, usage: [3]int64{10, 5, 15}}
}

// pFinal 为只带一个 final 调用的一段
func pFinal(content string, more bool) parityChunk {
	return pCalls(fFinal(content, more))
}

// pW5 为按 W5 回执续接的一段：这一段之后再跟一个空串的 final（more=true），有效 final 2 个（恰好 1 个而 more=true 以 stop 结束是“发一段就停”）
func pW5(content string) parityChunk {
	return pCalls(fFinal(content, true), fFinal("", true))
}

// wrapFullRequest 把 parity 请求改成只带 full- 的请求（parityModel 有 function_declarations 能力、客户端没有工具：能包裹）
func wrapFullRequest(request *GenerateRequest) {
	request.LongOutput, request.FullOutput = false, true
}

// wrapBuildToolsWire 返回包裹时 Build 请求体里 tools 的期望（解码成通用值比较）：只有 final 一个函数声明，参数 Schema 与 Playground 的声明同义
// （content 为字符串、more 为布尔值、两项必填，照 Build 现有规则写在 parametersJsonSchema）
func wrapBuildToolsWire() any {
	var parameters any
	_ = json.Unmarshal(wrapParameters, &parameters)
	return []any{map[string]any{"functionDeclarations": []any{map[string]any{
		"name": wrapFunctionName, "description": wrapFunctionDescription, "parametersJsonSchema": parameters,
	}}}}
}

// jsonValue 把 JSON 原文解码成通用值
func jsonValue(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("解码 %s: %v", raw, err)
	}
	return value
}

// checkWrapRun 为每个包裹情形都核对的几项：交给下游的事件里没有函数调用、独立签名与签名；第一轮包裹；Build 的各轮里包裹的请求 toolConfig 逐字节为
// ANY + ["final"]、tools 只有 final 声明、系统指令与第一轮相同，降级之后的请求没有 tools 与 toolConfig（与客户端原始请求相同：客户端没有工具）、
// 不出现 ANY；safetySettings 各轮与第一轮逐字节相同
func checkWrapRun(t *testing.T, channel string, result parityRunResult) {
	t.Helper()
	for _, event := range result.events {
		if event.Kind == EventToolCall || event.Kind == EventThoughtSignature || event.ThoughtSignature != "" {
			t.Fatalf("交给下游的事件不应带函数调用或签名: %+v", event)
		}
	}
	if len(result.calls) == 0 || !hasFinal(result.calls[0].request) || result.calls[0].request.Tools.ToolConfig.Mode != "" {
		t.Fatalf("第一轮应包裹（final 声明，ToolConfig.Mode 留空）")
	}
	if channel == "playground" {
		return
	}
	first := result.calls[0].build
	for index, call := range result.calls {
		body := call.build
		if string(body["safetySettings"]) != string(first["safetySettings"]) {
			t.Fatalf("第 %d 轮的 safetySettings 应与第一轮逐字节相同:\n%s\n%s", index+1, body["safetySettings"], first["safetySettings"])
		}
		if call.request.wrap != nil {
			// 系统指令与第一轮相同（交出前重新生成另在末尾接包裹专用说明，见 wrapRegenerationHint）
			system := call.request.System
			if call.request.toolHint != "" {
				system = joinToolHints(system, call.request.toolHint)
			}
			if string(body["toolConfig"]) != wrapAnyToolConfig || !reflect.DeepEqual(jsonValue(t, body["tools"]), wrapBuildToolsWire()) ||
				call.request.System != result.calls[0].request.System ||
				!reflect.DeepEqual(jsonValue(t, body["systemInstruction"]), map[string]any{"parts": []any{map[string]any{"text": system}}}) {
				t.Fatalf("第 %d 轮（包裹）：toolConfig %s，tools %s，systemInstruction %s", index+1, body["toolConfig"], body["tools"], body["systemInstruction"])
			}
			continue
		}
		raw, _ := json.Marshal(body)
		if body["tools"] != nil || body["toolConfig"] != nil || strings.Contains(string(raw), `"ANY"`) || strings.Contains(string(raw), `"final"`) {
			t.Fatalf("第 %d 轮（降级之后）不应有 tools、toolConfig 与 ANY: %s", index+1, raw)
		}
	}
}

// runWrapParityCases 按三个通道跑包裹的各个情形（请求改成只带 full-，另做 checkWrapRun）
func runWrapParityCases(t *testing.T, cases []parityCase) {
	t.Helper()
	for index := range cases {
		test := &cases[index]
		modify, check := test.modify, test.check
		test.modify = func(request *GenerateRequest) {
			wrapFullRequest(request)
			if modify != nil {
				modify(request)
			}
		}
		test.check = func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			checkWrapRun(t, channel, result)
			if check != nil {
				check(t, channel, result)
			}
		}
	}
	runParityCases(t, cases)
}

// lastReceipts 返回第 n 次请求（从 0 计）最后一条消息里各回执的内容（JSON 原文）
func lastReceipts(t *testing.T, result parityRunResult, n int) []string {
	t.Helper()
	contents := result.calls[n].request.Contents
	return wrapReceipts(t, contents[len(contents)-1])
}

// wrapLogs 返回全部 INFO 与 WARN 说明
func (result parityRunResult) wrapLogs() []string {
	result.infos.mu.Lock()
	logs := slices.Clone(result.infos.infos)
	result.infos.mu.Unlock()
	result.notes.mu.Lock()
	logs = append(logs, result.notes.notes...)
	result.notes.mu.Unlock()
	return logs
}

// receiptCheck 核对第 n 次请求最后一条回执带的指令
func receiptCheck(n int, want string) func(t *testing.T, channel string, result parityRunResult) {
	return func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		if receipts := lastReceipts(t, result, n); receipts[len(receipts)-1] != want {
			t.Fatalf("第 %d 轮最后一条回执 = %s，期望 %s", n+1, receipts[len(receipts)-1], want)
		}
		if !hasFinal(result.calls[n].request) {
			t.Fatalf("第 %d 轮应仍包裹（回执续接）", n+1)
		}
	}
}

// TestWrapBuildParityUnpack 拆包在三个通道上相同：同 chunk 两段、分 chunk 两段、default_api 前缀写法（带签名）、代码栅栏内的分隔；交给下游的事件不带
// 签名与函数调用；“已启用”写一次，每轮一行包裹日志
func TestWrapBuildParityUnpack(t *testing.T) {
	stop := pFinish("STOP")
	logged := func(segments int) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			if len(result.infos.matching(wrapEnabledInfo)) != 1 || len(result.infos.matching(wrapSkippedInfo)) != 0 {
				t.Fatalf("应写一次“已启用”: %v", result.wrapLogs())
			}
			if lines := result.infos.matching("工具包裹 | 第 1 轮"); len(lines) != 1 ||
				!strings.Contains(lines[0], fmt.Sprintf("段数=%d", segments)) || !strings.Contains(lines[0], "绕过=0 字节 | 通道冲突丢弃=0 字节 | 幽灵调用=无") {
				t.Fatalf("每轮一行包裹日志: %v", lines)
			}
		}
	}
	runWrapParityCases(t, []parityCase{
		{name: "同 chunk 两段", rounds: []parityRound{{chunks: []parityChunk{pCalls(fFinal("第一段。", true), fFinal("第二段。", false)), stop}}},
			want: parityExpect{calls: 1, text: "第一段。\n\n第二段。", finish: "stop"}, check: logged(2)},
		{name: "分 chunk 两段", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), pFinal("第二段。", false), stop}}},
			want: parityExpect{calls: 1, text: "第一段。\n\n第二段。", finish: "stop"}, check: logged(2)},
		{name: "default_api 前缀与签名", rounds: []parityRound{{chunks: []parityChunk{
			pCalls(fCall("default_api:final", `{"content":"前缀写法。","more":true}`, "sig-a")),
			pCalls(fCall("default_api.final", `{"content":"另一种。","more":false}`, "sig-b")), stop,
		}}}, want: parityExpect{calls: 1, text: "前缀写法。\n\n另一种。", finish: "stop"}, check: logged(2)},
		{name: "代码栅栏内", rounds: []parityRound{{chunks: []parityChunk{pFinal("```go\nfunc a() {", true), pFinal("}\n```", true), pFinal("说明。", false), stop}}},
			want: parityExpect{calls: 1, text: "```go\nfunc a() {\n}\n```\n\n说明。", finish: "stop"}, check: logged(3)},
	})
}

// TestWrapBuildParityMore more 的四种情形与 content 缺失在三个通道上相同：true（C=2）回执续接（W5，触发码 more，回执为正常续写）；false 按 stop 结束；
// 缺失、类型不对为未表态（W7 核对，核对轮回 content=""、more=false 算核对通过）；content 缺失为参数不符（W8，回执为被切断加“没有其他工具”）
func TestWrapBuildParityMore(t *testing.T) {
	stop := pFinish("STOP")
	passed := parityRound{chunks: []parityChunk{pFinal("", false), stop}}
	runWrapParityCases(t, []parityCase{
		{name: "more=true 回执续接", rounds: []parityRound{{chunks: []parityChunk{pW5("一。"), stop}}, {chunks: []parityChunk{pFinal("二。", false), stop}}},
			want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:more"}, check: func(t *testing.T, channel string, result parityRunResult) {
				if receipts := lastReceipts(t, result, 1); !reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, receiptWith(wrapInstructionNormal)}) {
					t.Fatalf("回执 = %v", receipts)
				}
			}},
		{name: "more=false", rounds: []parityRound{{chunks: []parityChunk{pFinal("写完了。", false), stop}}},
			want: parityExpect{calls: 1, text: "写完了。", finish: "stop"}},
		{name: "more 缺失", rounds: []parityRound{{chunks: []parityChunk{pCalls(fCall("final", `{"content":"没表态的一段。"}`, "")), stop}}, passed},
			want:  parityExpect{calls: 2, text: "没表态的一段。", finish: "stop", recovery: "recovered:marker"},
			check: receiptCheck(1, receiptWith(wrapInstructionCheck))},
		{name: "more 类型不对", rounds: []parityRound{{chunks: []parityChunk{pCalls(fCall("final", `{"content":"类型不对的一段。","more":"yes"}`, "")), stop}}, passed},
			want:  parityExpect{calls: 2, text: "类型不对的一段。", finish: "stop", recovery: "recovered:marker"},
			check: receiptCheck(1, receiptWith(wrapInstructionCheck))},
		{name: "content 缺失", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("一。", true), pCalls(fCall("final", `{"more":true}`, "")), stop}}, {chunks: []parityChunk{pFinal("二。", false), stop}},
		}, want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:malformed"},
			check: receiptCheck(1, receiptWith(wrapInstructionCut+" "+wrapInstructionTool))},
	})
}

// TestWrapBuildParityConflictBypass 通道冲突与绕过在三个通道上相同：普通正文加 final 时 final 胜出、正文丢弃并记字节；只有正文时算绕过，核对 1 次
// （文字模型轮加绕过提示的用户轮，Build 上为 role=model 的 text 与 role=user 的提示，仍声明 final、仍是 ANY + ["final"]）；核对轮仍是绕过按 stop
// 结束，不降级
func TestWrapBuildParityConflictBypass(t *testing.T) {
	stop := pFinish("STOP")
	preface := "好的，下面是："
	bypassCheck := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		contents := result.calls[1].request.Contents
		if len(contents) != 3 || contents[1].Role != RoleAssistant || contents[1].Parts[0].Text != "直接写的文字。" || contents[2].Role != RoleUser ||
			contents[2].Parts[0].Text != wrapBypassPrompt || !hasFinal(result.calls[1].request) {
			t.Fatalf("绕过之后的核对轮应为文字模型轮加绕过提示: %+v", contents)
		}
		if result.notes.count(wrapDegradedNote) != 0 {
			t.Fatal("绕过不降级")
		}
		if channel == "playground" {
			return
		}
		var wire []map[string]any
		_ = json.Unmarshal(result.calls[1].build["contents"], &wire)
		want := []any{
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "直接写的文字。"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": wrapBypassPrompt}}},
		}
		if len(wire) != 3 || !reflect.DeepEqual([]any{any(wire[1]), any(wire[2])}, want) {
			t.Fatalf("Build 核对轮的 contents = %s", result.calls[1].build["contents"])
		}
	}
	runWrapParityCases(t, []parityCase{
		{name: "通道冲突", rounds: []parityRound{{chunks: []parityChunk{pText(preface), pFinal("正文。", false), stop}}},
			want: parityExpect{calls: 1, text: "正文。", finish: "stop"}, check: func(t *testing.T, channel string, result parityRunResult) {
				if lines := result.infos.matching(fmt.Sprintf("通道冲突丢弃=%d 字节", len(preface))); len(lines) != 1 {
					t.Fatalf("应记通道冲突丢弃的字节数: %v", result.wrapLogs())
				}
			}},
		{name: "绕过后核对通过", rounds: []parityRound{{chunks: []parityChunk{pText("直接写的文字。"), stop}}, {chunks: []parityChunk{pFinal("", false), stop}}},
			want: parityExpect{calls: 2, text: "直接写的文字。", finish: "stop", recovery: "recovered:marker;bypass"}, check: bypassCheck},
		{name: "核对轮仍是绕过", rounds: []parityRound{{chunks: []parityChunk{pText("直接写的文字。"), stop}}, {chunks: []parityChunk{pText("又是文字。"), stop}}},
			want: parityExpect{calls: 2, text: "直接写的文字。\n\n又是文字。", finish: "stop", recovery: "recovered:marker;bypass", stop: wrapBypassStop}, check: bypassCheck},
	})
}

// TestWrapBuildParityGhost 幽灵调用与降级在三个通道上相同：第 1 次续写 1 轮、回执带“没有其他工具”；第 2 次（整段丢失）降级为不包裹再续写 1 轮：
// 去掉 final 声明（Build 上同时去掉 ANY + ["final"]，tools 与 toolConfig 与客户端原始请求相同）、历史合并成一条纯文本模型轮、加结束标记、用户轮为
// 续写提示、系统指令末尾加工具说明；降级后再出现就停。日志只记幽灵调用名、不记参数
func TestWrapBuildParityGhost(t *testing.T) {
	stop := pFinish("STOP")
	ghost := pCalls(fCall("google_search", `{"query":"最新消息"}`, ""))
	check := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		receipts := lastReceipts(t, result, 1)
		if !hasFinal(result.calls[1].request) || receipts[0] != receiptWith(wrapInstructionCut+" "+wrapInstructionTool) || result.calls[1].request.toolHint != "" {
			t.Fatalf("第 1 次幽灵调用后的续写轮：回执 %v，工具说明 %q", receipts, result.calls[1].request.toolHint)
		}
		degraded := result.calls[2].request
		contents := degraded.Contents
		if hasFinal(degraded) || degraded.wrap != nil || !degraded.endMarker || degraded.toolHint != toolUnavailableHint || len(contents) != 3 ||
			contents[1].Role != RoleAssistant || len(contents[1].Parts) != 1 || contents[1].Parts[0].Text != "一。" || contents[2].Parts[0].Text != markedContinuationPrompt {
			t.Fatalf("降级轮应去掉 final、加结束标记与工具说明、合并成纯文本模型轮: %+v", degraded)
		}
		if result.notes.count(wrapDegradedNote+"工具类中断第 2 次（unexpected_tool_call（幽灵调用））") != 1 {
			t.Fatalf("应写一行降级: %v", result.wrapLogs())
		}
		if lines := result.infos.matching("幽灵调用=google_search"); len(lines) != 2 {
			t.Fatalf("包裹日志应记幽灵调用名: %v", result.infos.matching("工具包裹 | 第"))
		}
		for _, line := range result.wrapLogs() {
			if strings.Contains(line, "最新消息") {
				t.Fatalf("日志不应含幽灵调用的参数: %s", line)
			}
		}
		if channel != "playground" {
			system := string(result.calls[2].build["systemInstruction"])
			if !strings.Contains(system, "Completion marker:") || strings.Contains(system, "[Reply delivery]") || !strings.Contains(system, "Tool availability:") {
				t.Fatalf("Build 降级轮的系统指令应去掉交付规则、加结束标记规则与工具说明: %s", system)
			}
		}
	}
	runWrapParityCases(t, []parityCase{
		{name: "降级后写完", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("一。", true), ghost, stop}}, {chunks: []parityChunk{ghost, stop}}, {chunks: []parityChunk{pText("二。"), stop}},
		}, want: parityExpect{calls: 3, text: "一。二。", finish: "stop", recovery: "recovered:malformed,malformed;hint,wrap_degraded"}, check: check},
		{name: "降级后再出现就停", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("一。", true), ghost, stop}}, {chunks: []parityChunk{ghost, stop}}, {chunks: []parityChunk{ghost, stop}},
		}, want: parityExpect{calls: 3, text: "一。", finish: "max_tokens", provider: "unexpected_tool_call",
			recovery: "partial:malformed,malformed,malformed;hint,wrap_degraded", stop: "无进展（救援轮没有新的正文）"}, check: check},
	})
}

// TestWrapBuildParityJudge 判定矩阵 W2–W11 在三个通道上相同：W2（more=false 之后 stop、max_tokens、other、断流都按 stop）；W3 延长轮；W4 断流回执
// 续接、504 不续写；W9 续写 1 轮、再出现按 malformed_response 结束；W10 续写；W11 续写轮只有思考时思考耗尽重发（回到上一批的回执、思考降到最低），
// 第一轮只有思考时走交出前的重新生成。续写轮都是回执续接（被切断的指令）
func TestWrapBuildParityJudge(t *testing.T) {
	stop := pFinish("STOP")
	done := parityRound{chunks: []parityChunk{pFinal("二。", false), stop}}
	cut := receiptCheck(1, receiptWith(wrapInstructionCut))
	runWrapParityCases(t, []parityCase{
		{name: "W2 max_tokens", rounds: []parityRound{{chunks: []parityChunk{pFinal("写完了。", false), pFinish("MAX_TOKENS")}}},
			want: parityExpect{calls: 1, text: "写完了。", finish: "stop"}},
		{name: "W2 other", rounds: []parityRound{{chunks: []parityChunk{pFinal("写完了。", false), pFinish("OTHER")}}},
			want: parityExpect{calls: 1, text: "写完了。", finish: "stop"}},
		{name: "W2 之后断流", rounds: []parityRound{{chunks: []parityChunk{pFinal("写完了。", false)}, end: "drop"}},
			want: parityExpect{calls: 1, text: "写完了。", finish: "stop", trailerSeen: true}},
		{name: "W3 延长轮", extend: true, rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), pFinish("MAX_TOKENS")}}, done},
			want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "extended:extend"}, check: cut},
		{name: "W4 断流", rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true)}, end: "drop"}, done},
			want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:interrupted"}, check: cut},
		{name: "W4 504", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true)}, end: "trailer:4"}},
			want: parityExpect{calls: 1, text: "一。", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:timeout"}},
		{name: "W9", rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), pFinish("MALFORMED_RESPONSE")}}, done},
			want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:malformed_response"}, check: cut},
		{name: "W9 再出现", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("一。", true), pFinish("MALFORMED_RESPONSE")}}, {chunks: []parityChunk{pFinal("二。", true), pFinish("MALFORMED_RESPONSE")}},
		}, want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "max_tokens", provider: ProviderReasonMalformedResponse,
			recovery: "partial:malformed_response,malformed_response;same_cause"}},
		{name: "W10", rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), pFinish("OTHER")}}, done},
			want: parityExpect{calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:other"}, check: cut},
		{name: "W11 续写轮只有思考", rounds: []parityRound{
			{chunks: []parityChunk{pW5("一。"), stop}}, {chunks: []parityChunk{pThought("想一想"), stop}}, {chunks: []parityChunk{pFinal("二。", false), stop}},
		}, want: parityExpect{calls: 3, text: "一。\n\n二。", finish: "stop", recovery: "recovered:more,thought_only"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				second, third := result.calls[1].request, result.calls[2].request
				if !reflect.DeepEqual(third.Contents, second.Contents) || third.Config.ReasoningEffort != "minimal" || !hasFinal(third) {
					t.Fatalf("思考耗尽重发应回到上一批的回执、思考降到最低: %+v", third.Contents)
				}
				if channel != "playground" && string(result.calls[2].build["contents"]) != string(result.calls[1].build["contents"]) {
					t.Fatalf("Build 思考耗尽重发的 contents 应与上一轮相同")
				}
			}},
		{name: "W11 思考耗尽重发带包裹专用说明", rounds: []parityRound{
			{chunks: []parityChunk{pW5("一。"), stop}}, {chunks: []parityChunk{pThought("想一想"), stop}}, {chunks: []parityChunk{pFinal("二。", false), stop}},
		}, modify: func(request *GenerateRequest) {
			request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "请联网搜索今天的最新新闻，然后写一篇很长的文章"}}}}
		}, want: parityExpect{calls: 3, text: "一。\n\n二。", finish: "stop", recovery: "recovered:more,thought_only;hint"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				// 提示要求联网（想调工具的迹象）：思考耗尽重发只在系统指令末尾另接包裹专用说明，仍包裹，toolConfig 与 tools 照旧（checkWrapRun 已核对
				// ANY + ["final"] 与系统指令为第一轮的系统指令接这段说明）；回执续接轮（第 2 轮）不加说明，系统指令与第一轮逐字节相同
				second, third := result.calls[1].request, result.calls[2].request
				if second.toolHint != "" || third.toolHint != wrapOnlyFinalHint || !hasFinal(third) {
					t.Fatalf("第 2 轮说明 %q，第 3 轮说明 %q", second.toolHint, third.toolHint)
				}
				if channel != "playground" && (string(result.calls[1].build["systemInstruction"]) != string(result.calls[0].build["systemInstruction"]) ||
					string(result.calls[2].build["systemInstruction"]) == string(result.calls[0].build["systemInstruction"])) {
					t.Fatalf("Build 第 2 轮系统指令应与第一轮相同、第 3 轮另接包裹专用说明: %s", result.calls[2].build["systemInstruction"])
				}
			}},
		{name: "W11 第一轮只有思考", rounds: []parityRound{{chunks: []parityChunk{pThought("只是想了想"), stop}}, {chunks: []parityChunk{pFinal("正文。", false), stop}}},
			want: parityExpect{calls: 2, text: "正文。", finish: "stop"}, check: func(t *testing.T, channel string, result parityRunResult) {
				if !hasFinal(result.calls[1].request) || result.notes.count("同账号重新生成") != 1 {
					t.Fatalf("第一轮只有思考应走交出前的重新生成（仍包裹）: %v", result.wrapLogs())
				}
			}},
	})
}

// parityPauseKeys 返回 parity 情形的包裹暂停记忆里这个通道的键与另一个通道的键（目录模型 ID 为 parityModel 的 ID）
func parityPauseKeys(channel string) (wrapPauseKey, wrapPauseKey) {
	own, other := wrapPauseKey{model: "parity-test", channel: ChannelBuild}, wrapPauseKey{model: "parity-test", channel: ChannelPlayground}
	if channel == "playground" {
		own, other = other, own
	}
	return own, other
}

// TestWrapBuildParityOneChunk “发一段就停”在三个通道上相同：C=1、more=true、stop → 第 2 轮即为降级轮（没有 final 声明，Build 上同时去掉 ANY + ["final"]；
// 合并纯文本模型轮、带结束标记规则、续写提示），降级轮带标记写完时总共只发 2 次、按 stop 结束，recovery 为 recovered:more;wrap_degraded,one_chunk；
// 降级轮的开头照段间分隔另起一段；暂停记忆按这个通道的键记 1 次（另一个通道的键不受影响）。完成帧 stop 之后流尾 429、500（Playground 与 Build 流式，
// 单次调用没有流尾状态）不算“发一段就停”：照 W5 体面结束（不在刚报错的账号上再发，max_tokens + interrupted，流尾错误随结束事件交出），不降级、
// 不计入这个通道的记忆
func TestWrapBuildParityOneChunk(t *testing.T) {
	stop := pFinish("STOP")
	trailer := func(code int64) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			own, _ := parityPauseKeys(channel)
			if streak, _ := pauseStreak(&result.client.wrapPause, own); streak != 0 || result.notes.count(wrapDegradedNote) != 0 {
				t.Fatalf("流尾报错不算发一段就停：记忆 %d 次，日志 %v", streak, result.wrapLogs())
			}
			// 流尾错误随结束事件交给生成服务（429 写冷却、401 复核照常），这一轮本身没有错误
			var rpcError *RPCError
			if finish := rescueFinish(result.events); !errors.As(finish.CompletedTrailer, &rpcError) || rpcError.Code != code || finish.TrailingError != nil ||
				len(rescueFailed(result.progress)) != 0 {
				t.Fatalf("流尾错误应挂在结束事件上: %+v", finish)
			}
		}
	}
	runWrapParityCases(t, []parityCase{
		{name: "发一段就停", rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), stop}}, {chunks: []parityChunk{pText("接着写完。"), stop}}},
			want: parityExpect{calls: 2, text: "一。\n\n接着写完。", finish: "stop", recovery: "recovered:more;wrap_degraded,one_chunk", result: "recovered"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				degraded := result.calls[1].request
				contents := degraded.Contents
				if hasFinal(degraded) || !degraded.endMarker || degraded.toolHint != "" || len(contents) != 3 || contents[1].Parts[0].Text != "一。" ||
					contents[1].Parts[0].FunctionCall != nil || contents[2].Parts[0].Text != markedContinuationPrompt {
					t.Fatalf("降级轮应合并成纯文本模型轮、加结束标记、不加工具说明: %+v", degraded)
				}
				if result.notes.count(wrapDegradedNote+wrapDegradeOneChunk) != 1 {
					t.Fatalf("应写一行降级: %v", result.wrapLogs())
				}
				if seam := result.infos.matching("轮接缝处理"); !reflect.DeepEqual(seam, []string{"自动续写 | 第 2 轮接缝处理 | 规则=段间分隔 | 补上=2 字节"}) {
					t.Fatalf("降级轮的接缝应写一行段间分隔: %v", seam)
				}
				own, other := parityPauseKeys(channel)
				if ownStreak, _ := pauseStreak(&result.client.wrapPause, own); ownStreak != 1 {
					t.Fatalf("应按这个通道的键记 1 次: %d", ownStreak)
				}
				if otherStreak, _ := pauseStreak(&result.client.wrapPause, other); otherStreak != 0 {
					t.Fatalf("另一个通道的键不受影响: %d", otherStreak)
				}
			}},
		{name: "完成帧 stop 之后流尾 429", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), stop}, end: "trailer:8"}},
			want:  parityExpect{calls: 1, text: "一。", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:more", trailerSeen: true},
			check: trailer(8)},
		{name: "完成帧 stop 之后流尾 500", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), stop}, end: "trailer:13"}},
			want:  parityExpect{calls: 1, text: "一。", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:more", trailerSeen: true},
			check: trailer(13)},
	})
}

// TestWrapBuildParityDedupe 去重在三个通道上相同：续写轮开头与已送达的某一段完全相同的段丢弃并写一行日志
func TestWrapBuildParityDedupe(t *testing.T) {
	stop := pFinish("STOP")
	repeated := "这一段足够长，超过二十个字节的内容。"
	runWrapParityCases(t, []parityCase{
		{name: "续写轮开头重发的段", rounds: []parityRound{
			{chunks: []parityChunk{pW5(repeated), stop}}, {chunks: []parityChunk{pFinal(repeated, true), pFinal("新的一段内容，同样足够长。", false), stop}},
		}, want: parityExpect{calls: 2, text: repeated + "\n\n新的一段内容，同样足够长。", finish: "stop", recovery: "recovered:more"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if lines := result.infos.matching("丢弃与已送达的某一段完全相同的段"); len(lines) != 1 {
					t.Fatalf("应写一行去重日志: %v", lines)
				}
			}},
	})
}

// TestWrapBuildParityFinishMessage 结束说明改写在三个通道上相同（Build 为 candidates[].finishMessage）：包裹轮以 malformed_function_call 结束、结束说明
// 里是 final(content=…) 时，日志（重新生成说明、中断记录）都不出现包裹的正文与 final(，中断记录只记被调函数名与说明总长度；交出前什么都没有、重新生成
// 用完后照现有方式结束时结束事件只带 Upstream function call omitted: final (N characters)；幽灵调用名含 billing 时只写 undeclared function
func TestWrapBuildParityFinishMessage(t *testing.T) {
	stop := pFinish("STOP")
	secret := "这是回复的正文内容"
	message := `Malformed function call: print(default_api.final(content="` + secret + `", more=True))`
	rewritten := fmt.Sprintf(wrapFinishMessageFormat, "final", utf8.RuneCountInString(message))
	malformed := parityChunk{finish: "MALFORMED_FUNCTION_CALL", message: message, usage: [3]int64{10, 5, 15}}
	noSecret := func(t *testing.T, result parityRunResult) {
		t.Helper()
		for _, line := range result.wrapLogs() {
			if strings.Contains(line, secret) || strings.Contains(line, "final(") {
				t.Fatalf("日志不应含包裹的正文与 final(: %s", line)
			}
		}
	}
	ghostMessage := `Malformed function call: print(default_api.billing_lookup(account="x"))`
	afterDelivered := []parityRound{{chunks: []parityChunk{pFinal("正文一。", true), malformed}}, {chunks: []parityChunk{pFinal("正文二。", false), stop}}}
	runWrapParityCases(t, []parityCase{
		{name: "交出后续写", rounds: afterDelivered,
			want: parityExpect{calls: 2, text: "正文一。\n\n正文二。", finish: "stop", recovery: "recovered:malformed"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				noSecret(t, result)
				// 中断记录只记被调函数名与说明总长度（三个通道相同；中断记录挂在上下文上才写，另发一次）
				record := NewInterruptRecord("full,wrap,no_tools", nil)
				model, defaults := parityModel(channel, false)
				client, upstream := wrapBuildClient(t, model, defaults)
				request := longRequest(model.ID, false)
				request.FullOutput = true
				limit := int64(8192)
				request.Config.MaxOutputTokens = &limit
				again := wrapBuildSend(t, ContextWithInterruptRecord(context.Background(), record), client, upstream, channel, request, afterDelivered...)
				lines := interruptLines(again.notes)
				if len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("工具调用片段=结束说明里的调用 default_api.final（结束说明共 %d 字）", utf8.RuneCountInString(message))) {
					t.Fatalf("中断记录 = %v", lines)
				}
				for _, line := range append(again.wrapLogs(), record.String()) {
					if strings.Contains(line, secret) || strings.Contains(line, "final(") {
						t.Fatalf("日志不应含包裹的正文与 final(: %s", line)
					}
				}
			}},
		{name: "交出前重新生成用完", rounds: []parityRound{{chunks: []parityChunk{malformed}}, {chunks: []parityChunk{malformed}}},
			want: parityExpect{calls: 2, finish: "malformed_function_call"}, check: func(t *testing.T, channel string, result parityRunResult) {
				noSecret(t, result)
				if finish := rescueFinish(result.events); finish.FinishMessage != rewritten {
					t.Fatalf("结束说明 = %q，期望 %q", finish.FinishMessage, rewritten)
				}
				if result.calls[1].request.toolHint != wrapOnlyFinalHint || !hasFinal(result.calls[1].request) {
					t.Fatalf("重新生成只加包裹专用说明: %q", result.calls[1].request.toolHint)
				}
			}},
		{name: "幽灵调用名含 billing", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("正文一。", true), {finish: "UNEXPECTED_TOOL_CALL", message: ghostMessage, usage: [3]int64{10, 5, 15}}}},
			{chunks: []parityChunk{pFinal("二。", false), stop}},
		}, want: parityExpect{calls: 2, text: "正文一。\n\n二。", finish: "stop", recovery: "recovered:malformed"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				for _, line := range result.wrapLogs() {
					if strings.Contains(strings.ToLower(line), "billing") && !strings.Contains(line, "中断记录") {
						t.Fatalf("改写后不应带幽灵调用名: %s", line)
					}
				}
			}},
	})
}

// TestWrapBuildParityBlocked 安全必测第 2 条（Build 名称写法与 Playground 编号各一）：一段或几段 final 之后上游以拦截结束。
// 读不出的结束原因（FinishUnreadable）：交出已还原的正文，结束原因原样保留，不续写、不换号。
// 其他上游拦截原因：more=false 时包裹看到写完，按完成结束；more=true 时断点续写
func TestWrapBuildParityBlocked(t *testing.T) {
	stop := pFinish("STOP")
	var cases []parityCase
	for _, block := range []struct {
		finish, raw, reason string
		unreadable          bool
	}{
		{finish: "SAFETY", reason: "safety"}, {finish: "RECITATION", reason: "recitation"}, {finish: "LANGUAGE", reason: "language"},
		{finish: "BLOCKLIST", reason: "blocklist"}, {finish: "PROHIBITED_CONTENT", reason: "prohibited_content"}, {finish: "SPII", reason: "spii"},
		{finish: "IMAGE_SAFETY", reason: "image_safety"}, {raw: "20", reason: "provider_20"}, {finish: "NEW_THING", reason: "new_thing"},
		{finish: "ESCALATION", reason: "escalation"}, {finish: "PUP_LIMITED_DISABLED", reason: "pup_limited_disabled"},
		{raw: `{"x":1}`, reason: "unspecified", unreadable: true},
	} {
		end := parityChunk{finish: block.finish, finishRaw: block.raw, usage: [3]int64{10, 5, 15}}
		same := end
		same.finals = []parityFunc{fFinal("第二段。", false)}
		if block.unreadable {
			check := func(t *testing.T, channel string, result parityRunResult) {
				finish := rescueFinish(result.events)
				if finish.TrailingError != nil || finish.CompletedTrailer != nil || !finish.FinishUnreadable || summarizeLong(result.events).tools != 0 {
					t.Fatalf("结束 = %+v", finish)
				}
			}
			want := parityExpect{calls: 1, text: "第一段。\n\n第二段。", finish: block.reason}
			cases = append(cases,
				parityCase{name: block.reason + "/两段 more=true", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), pFinal("第二段。", true), end}}},
					want: want, check: check},
				parityCase{name: block.reason + "/more=false 在前一段", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), pFinal("第二段。", false), end}}},
					want: want, check: check},
				parityCase{name: block.reason + "/more=false 与拦截同一段", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), same}}},
					want: want, check: check},
			)
		} else {
			rescue := parityRound{chunks: []parityChunk{pFinal("续写。", false), stop}}
			checkRescue := func(t *testing.T, channel string, result parityRunResult) {
				finish := rescueFinish(result.events)
				if finish.TrailingError != nil || finish.CompletedTrailer != nil || finish.FinishUnreadable || summarizeLong(result.events).tools != 0 {
					t.Fatalf("结束 = %+v", finish)
				}
			}
			checkComplete := func(t *testing.T, channel string, result parityRunResult) {
				finish := rescueFinish(result.events)
				if finish.TrailingError != nil || finish.CompletedTrailer != nil || finish.FinishUnreadable || summarizeLong(result.events).tools != 0 {
					t.Fatalf("结束 = %+v", finish)
				}
			}
			cases = append(cases,
				parityCase{name: block.reason + "/两段 more=true", rounds: []parityRound{
					{chunks: []parityChunk{pFinal("第一段。", true), pFinal("第二段。", true), end}}, rescue},
					want: parityExpect{calls: 2, text: "第一段。\n\n第二段。\n\n续写。", finish: "stop", recovery: "recovered:" + block.reason}, check: checkRescue},
				parityCase{name: block.reason + "/more=false 在前一段", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), pFinal("第二段。", false), end}}},
					want: parityExpect{calls: 1, text: "第一段。\n\n第二段。", finish: "stop"}, check: checkComplete},
				parityCase{name: block.reason + "/more=false 与拦截同一段", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), same}}},
					want: parityExpect{calls: 1, text: "第一段。\n\n第二段。", finish: "stop"}, check: checkComplete},
			)
		}
	}
	runWrapParityCases(t, cases)
}

// TestWrapBuildParityPolicyFrame 安全必测第 3 条在 Playground 与 Build 流式上相同（单次调用整段一个 chunk，比较不了）：包裹轮里本轮最后一个带内容的
// chunk 形态异常（前面全是 final 调用 chunk 时也认得出）：final 之后的正文 chunk、最后一个 final chunk 本身、没有 final 的绕过正文（策略提示帧在任何
// final 之前）；之后跟 more=false、more=true 的 stop、other、写到单轮上限、流尾 429 都不续写、不当作绕过去核对、不换号，按 max_tokens + policy_frame
// 结束，之前还原的正文照样交出、策略提示帧里的普通正文不交出
func TestWrapBuildParityPolicyFrame(t *testing.T) {
	stop := pFinish("STOP")
	noUsageFinal := func(content string, more bool) parityChunk {
		return parityChunk{finals: []parityFunc{fFinal(content, more)}}
	}
	noRoleFinal := func(content string, more bool) parityChunk {
		return parityChunk{finals: []parityFunc{fFinal(content, more)}, usage: [3]int64{10, 5, 15}, noRole: true}
	}
	policy := func(text string) parityExpect {
		return parityExpect{calls: 1, text: text, finish: "max_tokens", provider: ProviderReasonPolicyFrame, recovery: "partial:policy_frame"}
	}
	runWrapParityCases(t, []parityCase{
		{name: "final 之后的正文 chunk 缺用量 + stop", noUnary: true,
			rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), pFinal("二。", true), {text: "策略提示"}, stop}}}, want: policy("一。\n\n二。")},
		{name: "最后一个 final chunk 缺用量 + more=false", noUnary: true,
			rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), pFinal("二。", true), noUsageFinal("三。", false), stop}}}, want: policy("一。\n\n二。\n\n三。")},
		{name: "最后一个 final chunk 缺角色 + more=true 的 stop", noUnary: true,
			rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), noRoleFinal("二。", true), stop}}}, want: policy("一。\n\n二。")},
		{name: "other", noUnary: true,
			rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), noUsageFinal("二。", true), pFinish("OTHER")}}}, want: policy("一。\n\n二。")},
		{name: "写到单轮上限不延长", noUnary: true, extend: true,
			rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), noUsageFinal("二。", true), pFinish("MAX_TOKENS")}}}, want: policy("一。\n\n二。")},
		{name: "流尾 429", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), noUsageFinal("二。", true)}, end: "trailer:8"}},
			want: policy("一。\n\n二。"), check: func(t *testing.T, channel string, result parityRunResult) {
				if failed := rescueFailed(result.progress); len(failed) != 1 || failed[0].Err == nil {
					t.Fatalf("流尾 429 应随体面结束交给生成服务处理账号状态（只一次）：%+v", failed)
				}
			}},
		{name: "没有 final 的绕过正文", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("甲"), {text: "乙"}, stop}}},
			want: policy("甲"), check: func(t *testing.T, channel string, result parityRunResult) {
				if !slices.ContainsFunc(result.wrapLogs(), func(line string) bool {
					return strings.HasPrefix(line, "工具包裹 | 第 1 轮") && strings.Contains(line, "绕过=3 字节")
				}) {
					t.Fatalf("包裹日志应只把策略提示帧之前的正文记为绕过: %v", result.wrapLogs())
				}
			}},
		// 策略提示帧是最后一个 final chunk 本身：这一帧的普通正文为 0 字节（final 参数的字节只算“带内容”，不算普通正文），前面被通道冲突丢弃的开场白
		// 照常记 6 字节，不被当成策略提示帧正文多扣
		{name: "冲突正文 + 最后一个 final chunk 缺用量", noUnary: true,
			rounds: []parityRound{{chunks: []parityChunk{pText("前言"), pFinal("一。", true), noUsageFinal("二。", true), stop}}},
			want:   policy("一。\n\n二。"), check: func(t *testing.T, channel string, result parityRunResult) {
				if !slices.ContainsFunc(result.wrapLogs(), func(line string) bool {
					return strings.HasPrefix(line, "工具包裹 | 第 1 轮") && strings.Contains(line, "通道冲突丢弃=6 字节")
				}) {
					t.Fatalf("通道冲突丢弃应为策略提示帧之前的 6 字节开场白: %v", result.wrapLogs())
				}
			}},
		// 没有有效 final、最后一个带内容的 chunk 是参数不符的 final 调用且形态异常：这一帧没有普通正文，前面绕过写出的整段正文完整交出（不被截掉，
		// 不出现半个字符）
		{name: "绕过正文 + 最后一个参数不符的 final chunk 缺用量", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{
			pText("这是绕过写出的一整段普通正文内容。"), {finals: []parityFunc{fCall("final", `{"more":true,"note":"xxxxxxxxxxxxxxxxxxxx"}`, "")}}, stop,
		}}}, want: policy("这是绕过写出的一整段普通正文内容。")},
	})
}

// TestWrapBuildReceiptRequest 回执续接的请求结构逐字段（安全必测第 7 条的 Build 写法，三个通道的规范请求相同，Build 流式与单次调用另核对请求体）：
// 每批一条 role=model 的 content（有效 final 的 functionCall，参数、签名与上游给的调用 ID 原样，没有签名的照 Build 现有规则补跳过值）加一条 role=user
// 的 content（每个调用一条 functionResponse，name=final，带同一个调用 ID，前面各批只写 {"status":"delivered"}、最新一批最后一条带指令）；思考降到
// 最低、输出上限 min(单轮上限, 总上限 − 已输出)；safetySettings、tools、toolConfig（ANY + ["final"]）与第一轮逐字节相同（这个情形没有想调工具的迹象，
// 系统指令也与第一轮逐字节相同；有迹象时的重发见 TestWrapBuildParityJudge）；客户端的系统提示与历史不改
func TestWrapBuildReceiptRequest(t *testing.T) {
	first := strings.Repeat("第一段正文", 5)
	second := strings.Repeat("第二段正文", 5)
	third := strings.Repeat("第三段正文", 5)
	stop := pFinish("STOP")
	// 第一个调用带上游给的调用 ID：回执续接时 functionCall 与 functionResponse 都带它
	firstCall := fCall("final", fmt.Sprintf(`{"content":%s,"more":true}`, jsonQuote(first)), "sig-a")
	firstCall.id = "call-up-1"
	rounds := []parityRound{
		{chunks: []parityChunk{pCalls(firstCall, fFinal(second, true)), stop}},
		{chunks: []parityChunk{pW5(third), stop}},
		{chunks: []parityChunk{pFinal("完。", false), stop}},
	}
	setup := func(request *GenerateRequest) {
		wrapFullRequest(request)
		request.System = "客户端系统提示"
		request.Config.ReasoningEffort = "high"
		request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
	}
	call := func(content, signature, id string) map[string]any {
		function := map[string]any{"name": "final", "args": map[string]any{"content": content, "more": true}}
		if id != "" {
			function["id"] = id
		}
		return map[string]any{"functionCall": function, "thoughtSignature": signature}
	}
	response := func(instruction, id string) map[string]any {
		receipt := map[string]any{"status": "delivered"}
		if instruction != "" {
			receipt["instruction"] = instruction
		}
		function := map[string]any{"name": "final", "response": receipt}
		if id != "" {
			function["id"] = id
		}
		return map[string]any{"functionResponse": function}
	}
	skip := "skip_thought_signature_validator"
	user := map[string]any{"role": "user", "parts": []any{map[string]any{"text": "写一篇很长的文章"}}}
	batch1 := map[string]any{"role": "model", "parts": []any{call(first, "sig-a", "call-up-1"), call(second, skip, "")}}
	batch2 := map[string]any{"role": "model", "parts": []any{call(third, skip, ""), call("", skip, "")}}
	for _, channel := range parityChannels {
		t.Run(channel, func(t *testing.T) {
			result := parityRun(t, channel, rounds, false, false, setup)
			checkWrapRun(t, channel, result)
			if text := summarizeLong(result.events).text; len(result.calls) != 3 || text != first+"\n\n"+second+"\n\n"+third+"\n\n完。" {
				t.Fatalf("发送 %d 次，正文 %q", len(result.calls), text)
			}
			round2, round3 := result.calls[1].request, result.calls[2].request
			calls := round2.Contents[1].Parts
			if len(round2.Contents) != 3 || calls[0].ThoughtSignature != "sig-a" || calls[1].ThoughtSignature != "" || calls[0].FunctionCall.ID != "call-up-1" ||
				round2.Contents[2].Parts[0].FunctionResult.ID != "call-up-1" ||
				string(calls[0].FunctionCall.Arguments) != fmt.Sprintf(`{"content":%s,"more":true}`, jsonQuote(first)) {
				t.Fatalf("第 2 轮的模型轮应是原样的 final 调用: %+v", round2.Contents)
			}
			if receipts := wrapReceipts(t, round2.Contents[2]); !reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, receiptWith(wrapInstructionNormal)}) {
				t.Fatalf("第 2 轮回执 = %v", receipts)
			}
			if round2.Config.ReasoningEffort != "minimal" || *round2.Config.MaxOutputTokens != 8192-5 || *round3.Config.MaxOutputTokens != 8192-10 ||
				round2.System != "客户端系统提示\n"+wrapSystemInstruction {
				t.Fatalf("第 2 轮思考 %q、上限 %d，第 3 轮上限 %d，系统指令 %q", round2.Config.ReasoningEffort, *round2.Config.MaxOutputTokens,
					*round3.Config.MaxOutputTokens, round2.System)
			}
			if channel == "playground" {
				return
			}
			wantRound2 := []any{user, batch1, map[string]any{"role": "user", "parts": []any{response("", "call-up-1"), response(wrapInstructionNormal, "")}}}
			if got := jsonValue(t, result.calls[1].build["contents"]); !reflect.DeepEqual(got, wantRound2) {
				t.Fatalf("Build 第 2 轮 contents = %s", result.calls[1].build["contents"])
			}
			wantRound3 := []any{
				user, batch1, map[string]any{"role": "user", "parts": []any{response("", "call-up-1"), response("", "")}},
				batch2, map[string]any{"role": "user", "parts": []any{response("", ""), response(wrapInstructionNormal, "")}},
			}
			if got := jsonValue(t, result.calls[2].build["contents"]); !reflect.DeepEqual(got, wantRound3) {
				t.Fatalf("Build 第 3 轮 contents = %s", result.calls[2].build["contents"])
			}
			var config map[string]any
			_ = json.Unmarshal(result.calls[1].build["generationConfig"], &config)
			if config["maxOutputTokens"] != float64(8192-5) {
				t.Fatalf("Build 第 2 轮 generationConfig = %v", config)
			}
			for index, call := range result.calls {
				if string(call.build["toolConfig"]) != wrapAnyToolConfig {
					t.Fatalf("第 %d 轮 toolConfig = %s", index+1, call.build["toolConfig"])
				}
				for _, key := range []string{"safetySettings", "tools", "systemInstruction"} {
					if string(call.build[key]) != string(result.calls[0].build[key]) {
						t.Fatalf("第 %d 轮的 %s 应与第一轮逐字节相同", index+1, key)
					}
				}
			}
		})
	}
}

// TestWrapBuildRequestBody 包裹时 Build 请求体逐字段（安全必测第 9 条，流式与单次调用）：toolConfig 为 ANY + ["final"]（规范请求的 ToolConfig.Mode 仍
// 留空，不借 required）；tools 只有 final 声明，名称、说明与参数 Schema 逐字等于方案 3.6.3 的原文；系统指令为客户端系统提示换行接 3.6.3 的交付规则原文；
// contents、safetySettings、generationConfig 与同一请求不带前缀时逐字节相同（用户消息、客户端系统提示与历史一个字不改）；不加结束标记规则
func TestWrapBuildRequestBody(t *testing.T) {
	blocks := codeBlocks(docSection(t, "#### 3.6.3 注入的内容（逐字）"))
	var declared struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	if len(blocks) != 2 || json.Unmarshal([]byte(blocks[0]), &declared) != nil {
		t.Fatalf("3.6.3 的代码块: %d", len(blocks))
	}
	contents := []Content{
		{Role: RoleUser, Parts: []Part{{Text: "问一"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "答一"}}},
		{Role: RoleUser, Parts: []Part{{Text: "写一篇长文"}}},
	}
	setup := func(full bool) func(*GenerateRequest) {
		return func(request *GenerateRequest) {
			request.LongOutput, request.FullOutput = false, full
			request.System = "  客户端系统提示  "
			request.Contents = contents
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
		}
	}
	stop := parityRound{chunks: []parityChunk{pFinal("写完了。", false), pFinish("STOP")}}
	for _, channel := range []string{"build", "build-unary"} {
		t.Run(channel, func(t *testing.T) {
			wrapped := parityRun(t, channel, []parityRound{stop}, false, false, setup(true))
			plain := parityRun(t, channel, []parityRound{{chunks: []parityChunk{pText("写完了。"), pFinish("STOP")}}}, false, false, setup(false))
			if len(wrapped.calls) != 1 || summarizeLong(wrapped.events).text != "写完了。" || len(plain.calls) != 1 {
				t.Fatalf("发送 %d 次，事件 %+v", len(wrapped.calls), wrapped.events)
			}
			body, request := wrapped.calls[0].build, wrapped.calls[0].request
			if string(body["toolConfig"]) != wrapAnyToolConfig || request.Tools.ToolConfig.Mode != "" || request.wrap == nil {
				t.Fatalf("toolConfig = %s，规范请求的 Mode = %q", body["toolConfig"], request.Tools.ToolConfig.Mode)
			}
			var tools []struct {
				FunctionDeclarations []struct {
					Name        string          `json:"name"`
					Description string          `json:"description"`
					Parameters  json.RawMessage `json:"parametersJsonSchema"`
				} `json:"functionDeclarations"`
			}
			if err := json.Unmarshal(body["tools"], &tools); err != nil || len(tools) != 1 || len(tools[0].FunctionDeclarations) != 1 {
				t.Fatalf("tools = %s", body["tools"])
			}
			declaration := tools[0].FunctionDeclarations[0]
			if declaration.Name != declared.Name || declaration.Description != declared.Description ||
				!reflect.DeepEqual(jsonValue(t, declaration.Parameters), jsonValue(t, declared.Parameters)) {
				t.Fatalf("final 声明与方案 3.6.3 不同: %s", body["tools"])
			}
			var system struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			}
			if err := json.Unmarshal(body["systemInstruction"], &system); err != nil || len(system.Parts) != 1 ||
				system.Parts[0].Text != "  客户端系统提示  \n"+blocks[1] {
				t.Fatalf("系统指令应为客户端系统提示换行接交付规则原文: %s", body["systemInstruction"])
			}
			for _, key := range []string{"contents", "safetySettings", "generationConfig"} {
				if string(body[key]) != string(plain.calls[0].build[key]) {
					t.Fatalf("%s 应与不带前缀的请求逐字节相同:\n%s\n%s", key, body[key], plain.calls[0].build[key])
				}
			}
			raw, _ := json.Marshal(body)
			if strings.Contains(string(raw), "Completion marker:") || len(body) != len(plain.calls[0].build)+2 {
				t.Fatalf("包裹的请求不加结束标记规则，只多 tools 与 toolConfig: %s", raw)
			}
		})
	}
}

// wrapBuildModel 返回能包裹的模型（目录有 function_declarations 能力，另加 Google 内置工具的能力，单轮上限 8192）；unary 为只限付费权益的模型
func wrapBuildModel(unary bool) (Model, GenerationDefaults) {
	model, defaults := parityModel("build", false)
	if unary {
		model, defaults = parityModel("build-unary", false)
	}
	model.Capabilities = map[string]bool{
		"chat_model": true, "function_declarations": true, "google_search": true, "code_execution": true, "browse": true,
	}
	return model, defaults
}

// wrapBuildSend 在 client 上经 channel 发一个请求（base 为外层上下文）（parityUpstream 先接上这次的响应），返回这次的结果（calls 只含这次的请求）
func wrapBuildSend(
	t *testing.T, base context.Context, client *Client, upstream *parityUpstream, channel string, request GenerateRequest, rounds ...parityRound,
) parityRunResult {
	t.Helper()
	upstream.mu.Lock()
	before := len(upstream.calls)
	upstream.rounds = append(upstream.rounds[:before:before], rounds...)
	upstream.mu.Unlock()
	notes, infos := &noteRecorder{}, &infoRecorder{}
	ctx := variantContext(ContextWithRegenerationBudget(infos.context(notes.context(base)), NewRegenerationBudget()))
	if channel != "playground" {
		ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
	}
	var progress []ContinuationProgress
	var mu sync.Mutex
	ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
	})
	events, err := client.Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	got := longCollect(t, events)
	mu.Lock()
	defer mu.Unlock()
	return parityRunResult{events: got, calls: upstream.snapshot()[before:], progress: slices.Clone(progress), notes: notes, infos: infos, client: client}
}

// wrapBuildClient 返回只有 model 一个目录模型的 Client 与假上游
func wrapBuildClient(t *testing.T, model Model, defaults GenerationDefaults) (*Client, *parityUpstream) {
	t.Helper()
	upstream := &parityUpstream{}
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
	return client, upstream
}

// TestWrapBuildNotWrapped Build 上不包裹的几种（流式与单次调用）：带 Google 内置工具（googleSearch、代码执行、读网页）时不包裹（不会写出 ANY +
// googleSearch），请求体不出现 ANY 与 final、照常加结束标记，写一次原因；tool_choice=none 时不包裹（请求体没有 tools 与 toolConfig）；客户端带了函数
// 声明时不包裹，客户端自己的工具选择照旧（required 为 ANY，不出现 final）；long- 请求不包裹、不写“工具包裹”
func TestWrapBuildNotWrapped(t *testing.T) {
	text := parityRound{chunks: []parityChunk{pText("正文。"), pFinish("STOP")}}
	lookup := FunctionDeclaration{Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}
	for _, test := range []struct {
		name, reason string
		long         bool
		edit         func(*GenerateRequest)
		anyMode      bool
	}{
		{name: "googleSearch", reason: "带 Google 内置工具", edit: func(request *GenerateRequest) { request.Tools.GoogleSearch = &GoogleSearchOptions{} }},
		{name: "google_search", reason: "带 Google 内置工具", edit: func(request *GenerateRequest) { request.Tools.Google = []string{"google_search"} }},
		{name: "代码执行与读网页", reason: "带 Google 内置工具", edit: func(request *GenerateRequest) { request.Tools.Google = []string{"code_execution", "url_context"} }},
		{name: "tool_choice=none", reason: "tool_choice=none（客户端明确不要工具）", edit: func(request *GenerateRequest) {
			request.Tools = Tools{Functions: []FunctionDeclaration{lookup}, ToolConfig: ToolConfig{Mode: "none"}}
		}},
		{name: "客户端函数（required）", reason: "客户端带了函数声明", anyMode: true, edit: func(request *GenerateRequest) {
			request.Tools = Tools{Functions: []FunctionDeclaration{lookup}, ToolConfig: ToolConfig{Mode: "required"}}
		}},
		{name: "long-", long: true},
	} {
		for _, unary := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unary=%v", test.name, unary), func(t *testing.T) {
				model, defaults := wrapBuildModel(unary)
				client, upstream := wrapBuildClient(t, model, defaults)
				request := longRequest(model.ID, test.long)
				request.FullOutput = !test.long
				limit := int64(8192)
				request.Config.MaxOutputTokens = &limit
				if test.edit != nil {
					test.edit(&request)
				}
				result := wrapBuildSend(t, context.Background(), client, upstream, "build", request, text)
				if len(result.calls) != 1 || summarizeLong(result.events).text != "正文。" || hasFinal(result.calls[0].request) || result.calls[0].request.wrap != nil {
					t.Fatalf("发送 %d 次，事件 %+v", len(result.calls), result.events)
				}
				raw, _ := json.Marshal(result.calls[0].build)
				// 必须调用时不加结束标记（docs/anti-truncation.md 3.5.1），其余照常加
				if strings.Contains(string(raw), `"final"`) || strings.Contains(string(raw), `"ANY"`) != test.anyMode ||
					strings.Contains(string(raw), "Completion marker:") == test.anyMode {
					t.Fatalf("不包裹的请求体不应出现 final（ANY 只来自客户端的 required），必须调用以外照常加结束标记: %s", raw)
				}
				switch {
				case test.long:
					if logs := result.wrapLogs(); slices.ContainsFunc(logs, func(line string) bool { return strings.Contains(line, "工具包裹") }) {
						t.Fatalf("long- 不应写工具包裹日志: %v", logs)
					}
				case !reflect.DeepEqual(result.infos.matching(wrapSkippedInfo), []string{wrapSkippedInfo + test.reason}):
					t.Fatalf("不包裹的原因 = %q，期望 %q", result.infos.matching(wrapSkippedInfo), test.reason)
				}
				if test.name == "tool_choice=none" && (result.calls[0].build["tools"] != nil || result.calls[0].build["toolConfig"] != nil) {
					t.Fatalf("tool_choice=none 不发工具: %s", raw)
				}
			})
		}
	}
}

// TestWrapBuildDegradeMatchesClient 安全必测第 7 条的 Build 写法（流式与单次调用）：降级轮（“发一段就停”与 W8 第 2 次）去掉 final 声明的同时去掉 ANY +
// ["final"]，tools 与 toolConfig 与客户端原始请求（同一请求关了包裹的 full-）逐字节相同（客户端没有工具：都不写），safetySettings 与第一轮、客户端原始
// 请求逐字节相同；“发一段就停”的降级轮系统指令也与客户端原始请求相同（客户端系统提示加结束标记规则，不加工具说明）
func TestWrapBuildDegradeMatchesClient(t *testing.T) {
	stop := pFinish("STOP")
	setup := func(disabled bool) func(*GenerateRequest) {
		return func(request *GenerateRequest) {
			wrapFullRequest(request)
			request.System = "客户端系统提示"
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
			if disabled {
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
			}
		}
	}
	ghost := pCalls(fCall("lookup", `{}`, ""))
	for _, test := range []struct {
		name    string
		rounds  []parityRound
		index   int
		sameSys bool
	}{
		{name: "发一段就停", rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), stop}}, {chunks: []parityChunk{pText("接着写完。"), stop}}}, index: 1, sameSys: true},
		{name: "W8 第 2 次", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("一。", true), ghost, stop}}, {chunks: []parityChunk{ghost, stop}}, {chunks: []parityChunk{pText("二。"), stop}},
		}, index: 2},
	} {
		for _, channel := range []string{"build", "build-unary"} {
			t.Run(test.name+"/"+channel, func(t *testing.T) {
				original := parityRun(t, channel, []parityRound{{chunks: []parityChunk{pText("正文。"), stop}}}, false, false, setup(true)).calls[0].build
				result := parityRun(t, channel, test.rounds, false, false, setup(false))
				checkWrapRun(t, channel, result)
				if len(result.calls) != test.index+1 || rescueFinish(result.events).FinishReason != "stop" {
					t.Fatalf("发送 %d 次，事件 %+v", len(result.calls), result.events)
				}
				degraded := result.calls[test.index].build
				for _, key := range []string{"tools", "toolConfig", "safetySettings"} {
					if string(degraded[key]) != string(original[key]) {
						t.Fatalf("降级轮的 %s 应与客户端原始请求逐字节相同:\n%s\n%s", key, degraded[key], original[key])
					}
				}
				if string(degraded["safetySettings"]) != string(result.calls[0].build["safetySettings"]) {
					t.Fatal("降级轮的 safetySettings 应与第一轮逐字节相同")
				}
				if test.sameSys && string(degraded["systemInstruction"]) != string(original["systemInstruction"]) {
					t.Fatalf("“发一段就停”的降级轮系统指令应与客户端原始请求相同:\n%s\n%s", degraded["systemInstruction"], original["systemInstruction"])
				}
			})
		}
	}
}

// TestWrapBuildPauseKey 暂停记忆按 Build 键（目录模型 ID + Build 通道）：Build 上一次包裹轮交出 ≥2 段、第一轮就 more=false 写完都把 Build 键的计数清零
// （在暂停之前核对：计数不为零时才看得出清零），续写轮 C=1、more=false 写完不算、不清零；Build 上连续 3 次“发一段就停”→ Build 键暂停 30 分钟，
// 第 4 个经 Build 的请求不包裹（请求体没有 final 与 ANY，照常加结束标记），写一次暂停原因；同一模型在 Playground 上照常包裹（Playground 键不受影响）；
// 30 分钟到期恢复、计数从零开始
func TestWrapBuildPauseKey(t *testing.T) {
	for _, unary := range []bool{false, true} {
		t.Run(fmt.Sprintf("unary=%v", unary), func(t *testing.T) {
			model, defaults := wrapBuildModel(unary)
			client, upstream := wrapBuildClient(t, model, defaults)
			clock := &fakeWrapClock{now: wrapPauseBase}
			client.wrapPause.now = clock.Now
			stop := pFinish("STOP")
			oneChunk := []parityRound{{chunks: []parityChunk{pFinal("一。", true), stop}}, {chunks: []parityChunk{pText("接着写完。"), stop}}}
			request := func() GenerateRequest {
				request := longRequest(model.ID, false)
				request.FullOutput = true
				limit := int64(8192)
				request.Config.MaxOutputTokens = &limit
				return request
			}
			build := wrapPauseKey{model: model.ID, channel: ChannelBuild}
			playground := wrapPauseKey{model: model.ID, channel: ChannelPlayground}
			// 清零（另用一个 Client，不影响下面暂停的时刻）：先在 Build 上“发一段就停”两次（计数 2），再发一个请求，按 wantStreak 核对之后的计数
			resetClient, resetUpstream := wrapBuildClient(t, model, defaults)
			resetClient.wrapPause.now = clock.Now
			for _, test := range []struct {
				name       string
				rounds     []parityRound
				wantStreak int
			}{
				{name: "一次交出 2 段", rounds: []parityRound{{chunks: []parityChunk{pFinal("一。", true), pFinal("二。", false), stop}}}},
				{name: "第一轮就 more=false 写完", rounds: []parityRound{{chunks: []parityChunk{pFinal("写完了。", false), stop}}}},
				{name: "续写轮 C=1、more=false 写完不清零", rounds: []parityRound{
					{chunks: []parityChunk{pFinal("一。", true)}, end: "drop"}, {chunks: []parityChunk{pFinal("二。", false), stop}},
				}, wantStreak: 2},
			} {
				resetClient.wrapPause.mu.Lock()
				delete(resetClient.wrapPause.entries, build)
				resetClient.wrapPause.mu.Unlock()
				for range 2 {
					wrapBuildSend(t, context.Background(), resetClient, resetUpstream, "build", request(), oneChunk...)
				}
				if streak, _ := pauseStreak(&resetClient.wrapPause, build); streak != 2 {
					t.Fatalf("%s：两次发一段就停之后 Build 键计数 = %d", test.name, streak)
				}
				result := wrapBuildSend(t, context.Background(), resetClient, resetUpstream, "build", request(), test.rounds...)
				if !hasFinal(result.calls[0].request) || rescueFinish(result.events).FinishReason != "stop" {
					t.Fatalf("%s：应包裹并写完: %v", test.name, result.wrapLogs())
				}
				if streak, until := pauseStreak(&resetClient.wrapPause, build); streak != test.wantStreak || !until.IsZero() {
					t.Fatalf("%s：Build 键计数 = %d（期望 %d），暂停 %v", test.name, streak, test.wantStreak, until)
				}
			}
			for index := range 3 {
				result := wrapBuildSend(t, context.Background(), client, upstream, "build", request(), oneChunk...)
				if len(result.calls) != 2 || !hasFinal(result.calls[0].request) || result.notes.count(wrapDegradedNote+wrapDegradeOneChunk) != 1 {
					t.Fatalf("第 %d 次：应包裹并降级: %v", index+1, result.wrapLogs())
				}
				clock.advance(time.Minute)
			}
			if streak, until := pauseStreak(&client.wrapPause, build); streak != 3 || !until.Equal(wrapPauseBase.Add(2*time.Minute+wrapPauseDuration)) {
				t.Fatalf("Build 键连续 3 次应暂停 30 分钟: %d %v", streak, until)
			}
			if streak, until := pauseStreak(&client.wrapPause, playground); streak != 0 || !until.IsZero() {
				t.Fatalf("Playground 键不受影响: %d %v", streak, until)
			}
			paused := wrapBuildSend(t, context.Background(), client, upstream, "build", request(), parityRound{chunks: []parityChunk{pText("正文。"), stop}})
			raw, _ := json.Marshal(paused.calls[0].build)
			if len(paused.calls) != 1 || hasFinal(paused.calls[0].request) || strings.Contains(string(raw), `"ANY"`) || !strings.Contains(string(raw), "Completion marker:") ||
				!reflect.DeepEqual(paused.infos.matching(wrapSkippedInfo), []string{wrapSkippedInfo + "本模型近期连续 3 次发一段就停，暂停包裹至 10:32"}) {
				t.Fatalf("Build 键暂停期间不包裹: %s %v", raw, paused.wrapLogs())
			}
			if result := wrapBuildSend(t, context.Background(), client, upstream, "playground", request(), parityRound{chunks: []parityChunk{pFinal("写完了。", false), stop}}); !hasFinal(result.calls[0].request) {
				t.Fatal("同一模型在 Playground 上应照常包裹")
			}
			clock.advance(wrapPauseDuration)
			resumed := wrapBuildSend(t, context.Background(), client, upstream, "build", request(), parityRound{chunks: []parityChunk{pFinal("一。", true), pFinal("二。", false), stop}})
			if !hasFinal(resumed.calls[0].request) || len(resumed.infos.matching(wrapEnabledInfo)) != 1 {
				t.Fatalf("到期后应恢复包裹: %v", resumed.wrapLogs())
			}
			if streak, until := pauseStreak(&client.wrapPause, build); streak != 0 || !until.IsZero() {
				t.Fatalf("到期后计数从零开始: %d %v", streak, until)
			}
		})
	}
}

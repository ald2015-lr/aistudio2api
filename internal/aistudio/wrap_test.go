package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// 抗截断第 3 步 at3b（full- 的工具包裹，docs/anti-truncation.md 3.6 与第 5 节第 3 步第 6 条、安全必测第 2、3、7、9 条）的测试：假上游按调用顺序
// 返回预先写好的 GenerateContent 流（final 调用的参数按 google.protobuf.Struct 的线格式写），记下每次收到的请求

// wrapModel 为能包裹的模型：目录有 function_declarations 能力，单轮上限 8192
func wrapModel() (Model, GenerationDefaults) {
	model := Model{
		ID: "wrap-test", Methods: []string{"generateContent"}, InputTokenLimit: 1048576, OutputTokenLimit: 8192,
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true},
	}
	return model, GenerationDefaults{MaxOutputTokens: 8192}
}

// wrapRequest 为能包裹的 full- 请求（“只救援”计划：总上限 8192 一轮就够）
func wrapRequest(model string) GenerateRequest {
	return fullRequest(model)
}

// wrapJSON 为字符串的 JSON 写法
func wrapJSON(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// wrapArgs 为函数参数 Struct 的线格式（fields 为各项 [key, Value]）
func wrapArgs(fields ...string) string {
	return `[[` + strings.Join(fields, ",") + `]]`
}

// wrapContentField、wrapMoreField 为 content（字符串）、more（布尔值）两项
func wrapContentField(content string) string {
	return `["content",[null,null,` + wrapJSON(content) + `]]`
}

func wrapMoreField(more bool) string {
	return fmt.Sprintf(`["more",[null,null,null,%t]]`, more)
}

// wrapCallPart 为一个函数调用 part：name 为函数名，args 为参数 Struct 的线格式，signature 为思考签名（空为不带）
func wrapCallPart(name, args, signature string) string {
	part := `[null,null,null,null,null,null,null,null,null,null,[` + wrapJSON(name) + `,` + args + `]`
	if signature != "" {
		part += `,null,null,null,` + wrapJSON(signature)
	}
	return part + `]`
}

// wrapFinalPart 为一个 final 调用 part
func wrapFinalPart(content string, more bool) string {
	return wrapCallPart("final", wrapArgs(wrapContentField(content), wrapMoreField(more)), "")
}

// wrapFrame 为带若干 part 的流帧
func wrapFrame(parts ...string) string {
	return `[[[[[` + strings.Join(parts, ",") + `],"model"]]]]`
}

// wrapFinalFrame 为只带一个 final 调用的流帧
func wrapFinalFrame(content string, more bool) string {
	return wrapFrame(wrapFinalPart(content, more))
}

// wrapW5Frame 为按 W5 回执续接的一轮里 more=true 的一段：这一段之后再跟一个空串的 final（more=true），本轮有效 final 2 个、正文与只有这一段时
// 相同。at3c 起本轮恰好 1 个有效 final 且 more=true、以 stop 结束是“发一段就停”，本请求立即降级为不包裹（见 wrap_one_chunk_test.go），
// 要测 W5 之后各种情形的用例改用这一帧
func wrapW5Frame(content string) string {
	return wrapFrame(wrapFinalPart(content, true), wrapFinalPart("", true))
}

// wrapFinishWithMessage 为带结束说明（候选 field 4）的完成帧
func wrapFinishWithMessage(code int, message string) string {
	return fmt.Sprintf(`[[[null,%d,null,%s]],null,[10,5,15]]`, code, wrapJSON(message))
}

// wrapStop 为完成帧 stop（用量 输入 10、正文 5、总量 15）
var wrapStop = longFinishFrame(1, "", 10, 5, 15)

// wrapObservation 为一次请求的观察结果
type wrapObservation struct {
	events   []Event
	calls    []longCall
	progress []ContinuationProgress
	infos    *infoRecorder
	notes    *noteRecorder
}

// observeWrap 发送请求，返回事件、上游收到的请求、进度、INFO 与 WARN 说明
func observeWrap(t *testing.T, client *Client, upstream *longUpstream, ctx context.Context, request GenerateRequest) wrapObservation {
	t.Helper()
	infos, notes := &infoRecorder{}, &noteRecorder{}
	ctx = notes.context(infos.context(ctx))
	events, calls, progress := rescueRunRequest(t, client, upstream, ctx, request)
	return wrapObservation{events: events, calls: calls, progress: progress, infos: infos, notes: notes}
}

// allLogs 返回全部 INFO 与 WARN 说明
func (observation wrapObservation) allLogs() []string {
	observation.infos.mu.Lock()
	logs := slices.Clone(observation.infos.infos)
	observation.infos.mu.Unlock()
	observation.notes.mu.Lock()
	logs = append(logs, observation.notes.notes...)
	observation.notes.mu.Unlock()
	return logs
}

// hasFinal 判断请求声明了 final
func hasFinal(request GenerateRequest) bool {
	return slices.ContainsFunc(request.Tools.Functions, func(declaration FunctionDeclaration) bool { return declaration.Name == wrapFunctionName })
}

// wrapReceipts 返回一条工具结果轮里各回执的内容（JSON 原文）
func wrapReceipts(t *testing.T, content Content) []string {
	t.Helper()
	if content.Role != RoleTool {
		t.Fatalf("应是工具结果轮: %+v", content)
	}
	receipts := make([]string, len(content.Parts))
	for index, part := range content.Parts {
		if part.FunctionResult == nil || part.FunctionResult.Name != wrapFunctionName {
			t.Fatalf("第 %d 条应是 final 的回执: %+v", index, part)
		}
		receipts[index] = string(part.FunctionResult.Content)
	}
	return receipts
}

// receiptWith 为带指令的回执
func receiptWith(instruction string) string {
	return string(wrapReceipt(instruction))
}

// docSection 读方案文档里从 heading 开始、到下一个同级或更高级标题之前的一节
func docSection(t *testing.T, heading string) string {
	t.Helper()
	raw, err := os.ReadFile("../../docs/anti-truncation.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, heading)
	if start < 0 {
		t.Fatalf("方案里找不到 %q", heading)
	}
	rest := text[start+len(heading):]
	if end := strings.Index(rest, "\n#### "); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

// codeBlocks 返回一节里的各个代码块（不含栅栏行）
func codeBlocks(section string) []string {
	var blocks []string
	for _, match := range regexp.MustCompile("(?s)```[a-z]*\n(.*?)\n```").FindAllStringSubmatch(section, -1) {
		blocks = append(blocks, match[1])
	}
	return blocks
}

// TestWrapTextsVerbatim 安全必测第 9 条（文本部分）：final 的声明、交付规则、包裹专用说明、回执的四种指令与绕过提示逐字等于方案 3.6.3、3.6.6、3.14.1 的原文
func TestWrapTextsVerbatim(t *testing.T) {
	blocks := codeBlocks(docSection(t, "#### 3.6.3 注入的内容（逐字）"))
	if len(blocks) != 2 {
		t.Fatalf("3.6.3 应有 2 个代码块，得到 %d", len(blocks))
	}
	var declared struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(blocks[0]), &declared); err != nil {
		t.Fatal(err)
	}
	declaration := wrapDeclaration()
	var want, got any
	_ = json.Unmarshal(declared.Parameters, &want)
	_ = json.Unmarshal(declaration.Parameters, &got)
	if declared.Name != declaration.Name || declared.Description != declaration.Description || !reflect.DeepEqual(want, got) {
		t.Fatalf("final 声明与方案不同:\n%+v\n%+v", declared, declaration)
	}
	if blocks[1] != wrapSystemInstruction {
		t.Fatalf("交付规则与方案不同:\n%q\n%q", blocks[1], wrapSystemInstruction)
	}
	hints := codeBlocks(docSection(t, "#### 3.14.1 工具说明"))
	if len(hints) < 4 || hints[3] != wrapOnlyFinalHint {
		t.Fatalf("包裹专用说明与方案不同: %q", hints)
	}
	receipts := docSection(t, "#### 3.6.6 续写请求（回执续接）")
	quoted := regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(receipts, -1)
	var normal struct {
		Status, Instruction string
	}
	found := map[string]bool{}
	for _, match := range quoted {
		value := match[1]
		switch {
		case strings.HasPrefix(value, `{"status":"delivered","instruction":`):
			if err := json.Unmarshal([]byte(value), &normal); err != nil || normal.Instruction != wrapInstructionNormal || normal.Status != "delivered" {
				t.Fatalf("正常续写的回执与方案不同: %q", value)
			}
			found["normal"] = true
		case value == `{"status":"delivered"}`:
			found["delivered"] = value == wrapReceiptDelivered
		case strings.HasPrefix(value, "The reply was cut off"):
			found["cut"] = wrapInstructionCut == value+" "+strings.TrimPrefix(wrapInstructionNormal, "The chunks above were delivered. The reply is not finished yet. ")
		case strings.HasPrefix(value, "No other tools exist"):
			found["tool"] = value == wrapInstructionTool
		case strings.HasPrefix(value, `"The last chunk`):
			var check string
			found["check"] = json.Unmarshal([]byte(value), &check) == nil && check == wrapInstructionCheck
		case strings.HasPrefix(value, "Your previous message was delivered as plain text"):
			found["bypass"] = value == wrapBypassPrompt
		}
	}
	for _, name := range []string{"normal", "delivered", "cut", "tool", "check", "bypass"} {
		if !found[name] {
			t.Fatalf("回执续接的原文 %s 与方案不同或没找到: %v", name, found)
		}
	}
}

// TestWrapInjection 注入只做一次、声明的线格式与探针 1 一致（OBJECT=6、STRING=1、BOOLEAN=4，两项必填；根数组 11 项，不出现根 field 14）；
// 系统指令为客户端系统提示（逐字节不变，首尾空白照留）换行接交付规则；用户消息与历史逐字节不变、不补结束标记；交出前以工具类原因重新生成时
// 照原样重建（交付规则仍只有一段），只加包裹专用说明；“已启用”与“不加结束标记：本请求用工具包裹”各写一次；被放弃那次的结束说明在重新生成
// 说明里只有改写后的文字
func TestWrapInjection(t *testing.T) {
	model, defaults := wrapModel()
	secret := "被丢掉的回复正文"
	upstream := &longUpstream{streams: []string{
		longStream(wrapFinishWithMessage(10, `Malformed function call: print(default_api.final(content="`+secret+`", more=True))`)),
		longStream(wrapFinalFrame("第一段。", false), wrapStop),
	}}
	request := wrapRequest(model.ID)
	request.System = "  客户端系统提示  "
	request.Contents = []Content{
		{Role: RoleUser, Parts: []Part{{Text: "问一"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "答一"}}},
		{Role: RoleUser, Parts: []Part{{Text: "写一篇长文"}}},
	}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
	if len(observation.calls) != 2 {
		t.Fatalf("调用 %d 次，期望交出前重新生成 1 次", len(observation.calls))
	}
	for index, call := range observation.calls {
		sent := call.request
		if !reflect.DeepEqual(sent.Tools.Functions, []FunctionDeclaration{wrapDeclaration()}) || sent.Tools.ToolConfig.Mode != "" {
			t.Fatalf("第 %d 次：工具应只有 final、Mode 留空: %+v", index+1, sent.Tools)
		}
		if sent.System != request.System+"\n"+wrapSystemInstruction || strings.Count(sent.System, "[Reply delivery]") != 1 || sent.endMarker {
			t.Fatalf("第 %d 次：系统指令应为客户端系统提示换行接一段交付规则、不加结束标记: %q", index+1, sent.System)
		}
		if len(call.body) != 11 {
			t.Fatalf("第 %d 次：根数组 %d 项，期望 11 项（不出现根 field 14）", index+1, len(call.body))
		}
		declarations, _ := call.body[6].([]any)
		wire, _ := json.Marshal(declarations)
		wantWire := `[[null,[["final",` + wrapJSON(wrapFunctionDescription) + `,[6,null,null,null,null,null,[["content",[1,null,` +
			wrapJSON(wrapContentDescription) + `]],["more",[4,null,` + wrapJSON(wrapMoreDescription) + `]]],["content","more"]]]]]]`
		if string(wire) != wantWire {
			t.Fatalf("第 %d 次：声明的线格式 = %s", index+1, wire)
		}
	}
	if !reflect.DeepEqual(observation.calls[0].request.Contents, request.Contents) {
		t.Fatalf("用户消息与历史应逐字节不变: %+v", observation.calls[0].request.Contents)
	}
	system := fmt.Sprint(observation.calls[1].body[5])
	if !strings.Contains(system, wrapOnlyFinalHint) || strings.Contains(system, "no tools are available") || observation.calls[1].request.toolHint != wrapOnlyFinalHint {
		t.Fatalf("交出前重新生成只加包裹专用说明: %s", system)
	}
	summary := summarizeLong(observation.events)
	if summary.text != "第一段。" || summary.finishes[0] != "stop" || summary.tools != 0 {
		t.Fatalf("汇总 = %+v", summary)
	}
	if got := observation.infos.matching(wrapEnabledInfo); len(got) != 1 {
		t.Fatalf("“已启用”应只写一次: %v", got)
	}
	if got := observation.infos.matching("抗截断 | 不加结束标记：本请求用工具包裹"); len(got) != 1 {
		t.Fatalf("“不加结束标记：本请求用工具包裹”应只写一次: %v", observation.allLogs())
	}
	for _, line := range observation.allLogs() {
		if strings.Contains(line, secret) || strings.Contains(line, "final(") {
			t.Fatalf("日志不应含包裹的正文与 final(: %s", line)
		}
	}
	rewritten := fmt.Sprintf(wrapFinishMessageFormat, "final", utf8.RuneCountInString(`Malformed function call: print(default_api.final(content="`+secret+`", more=True))`))
	if observation.notes.count("同账号重新生成") != 1 || observation.notes.count(rewritten) != 1 {
		t.Fatalf("重新生成说明应只带改写后的结束说明 %q: %v", rewritten, observation.allLogs())
	}
}

// TestWrapSkipReasons 适用条件矩阵（3.6.2 的 11 条）：每条不满足时请求里没有 final，建得起续写计划的照常加结束标记，日志原因各写一次；
// 满足时写“已启用”
func TestWrapSkipReasons(t *testing.T) {
	model, defaults := wrapModel()
	type variant struct {
		name, reason string
		marker       bool
		edit         func(*GenerateRequest, *Model, *GenerationDefaults) context.Context
	}
	plainFunction := FunctionDeclaration{Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}
	for _, test := range []variant{
		{name: "关了包裹", reason: "FULL_OUTPUT_WRAP 已关闭", marker: true, edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
			return nil
		}},
		{name: "已降级", reason: "本请求已降级为不包裹", marker: true, edit: func(*GenerateRequest, *Model, *GenerationDefaults) context.Context {
			guard := NewSameCauseGuard()
			guard.markWrapDegraded()
			return ContextWithSameCauseGuard(context.Background(), guard)
		}},
		{name: "非文本", reason: "不是纯文本请求（图片、语音、转写或要求非文本输出）", edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.Config.ResponseModalities = []ResponseModality{ResponseModalityText, ResponseModalityImage}
			return nil
		}},
		{name: "没有函数能力", reason: "模型目录没有 function_declarations 能力", marker: true, edit: func(_ *GenerateRequest, model *Model, _ *GenerationDefaults) context.Context {
			model.Capabilities = map[string]bool{"chat_model": true}
			return nil
		}},
		{name: "建不出计划", reason: "建不出续写计划（模型目录没有单轮输出上限）", edit: func(request *GenerateRequest, _ *Model, defaults *GenerationDefaults) context.Context {
			defaults.MaxOutputTokens, request.Config.MaxOutputTokens = 0, clientMax(8192)
			return nil
		}},
		{name: "tool_choice=none", reason: "tool_choice=none（客户端明确不要工具）", marker: true, edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.Tools = Tools{Functions: []FunctionDeclaration{plainFunction}, ToolConfig: ToolConfig{Mode: "none"}}
			return nil
		}},
		{name: "客户端函数", reason: "客户端带了函数声明", marker: true, edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.Tools = Tools{Functions: []FunctionDeclaration{plainFunction}}
			return nil
		}},
		{name: "Google 内置工具", reason: "带 Google 内置工具", marker: true, edit: func(request *GenerateRequest, model *Model, _ *GenerationDefaults) context.Context {
			model.Capabilities["code_execution"] = true
			request.Tools = Tools{Google: []string{"code_execution"}}
			return nil
		}},
		{name: "结构化输出", reason: "结构化输出", edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.Config.ResponseMIMEType = "application/json"
			return nil
		}},
		{name: "历史有函数调用", reason: "历史里有函数调用或函数结果", marker: true, edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.Contents = []Content{
				{Role: RoleUser, Parts: []Part{{Text: "查一下"}}},
				{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "call-1", Name: "lookup", Arguments: json.RawMessage(`{"q":"x"}`)}}}},
				{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "call-1", Name: "lookup", Content: json.RawMessage(`{"ok":true}`)}}}},
				{Role: RoleUser, Parts: []Part{{Text: "接着写"}}},
			}
			return nil
		}},
		{name: "以模型轮结尾", reason: "历史以模型轮结尾（客户端预填充或“继续”）", marker: true, edit: func(request *GenerateRequest, _ *Model, _ *GenerationDefaults) context.Context {
			request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: "开头已经写了"}}})
			return nil
		}},
		{name: "官网续写", reason: "有官网续写能力的模型", marker: true, edit: func(request *GenerateRequest, model *Model, defaults *GenerationDefaults) context.Context {
			model.Capabilities["output_continuation"] = true
			defaults.ContinuedOutputTokens = 1048576
			defaults.MaxOutputTokens = 65536
			request.LongOutputDefaultTokens = 100000
			return nil
		}},
		{name: "官网续写的模型，总上限不超过一段", reason: "有官网续写能力的模型", marker: true, edit: func(request *GenerateRequest, model *Model, defaults *GenerationDefaults) context.Context {
			model.Capabilities["output_continuation"] = true
			defaults.ContinuedOutputTokens = 1048576
			defaults.MaxOutputTokens = 65536
			request.LongOutputDefaultTokens = 32768
			return nil
		}},
		{name: "官网续写的模型，不延长", reason: "有官网续写能力的模型", marker: true, edit: func(request *GenerateRequest, model *Model, defaults *GenerationDefaults) context.Context {
			model.Capabilities["output_continuation"] = true
			defaults.ContinuedOutputTokens = 1048576
			request.LongOutputDefaultTokens = 0
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := model, defaults
			model.Capabilities = map[string]bool{"chat_model": true, "function_declarations": true}
			request := wrapRequest(model.ID)
			ctx := test.edit(&request, &model, &defaults)
			if ctx == nil {
				ctx = context.Background()
			}
			upstream := &longUpstream{streams: []string{longStream(longTextFrame("正文。", false), wrapStop)}}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			if len(observation.calls) != 1 || hasFinal(observation.calls[0].request) {
				t.Fatalf("调用 %d 次，不包裹时请求里不应有 final: %+v", len(observation.calls), observation.calls[0].request.Tools)
			}
			if got := observation.infos.matching(wrapSkippedInfo); !reflect.DeepEqual(got, []string{wrapSkippedInfo + test.reason}) {
				t.Fatalf("不包裹的原因 = %q，期望只写一次 %q", got, test.reason)
			}
			if len(observation.infos.matching(wrapEnabledInfo)) != 0 {
				t.Fatal("不包裹时不应写“已启用”")
			}
			if observation.calls[0].request.endMarker != test.marker {
				t.Fatalf("结束标记 = %v，期望 %v", observation.calls[0].request.endMarker, test.marker)
			}
			if summary := summarizeLong(observation.events); summary.text != "正文。" {
				t.Fatalf("正文 = %q", summary.text)
			}
		})
	}
	// 第 2 条：模型经 Interaction 通道生成时不包裹，同样写一次原因（经 Build 发送自第 4 步 at4b 起照常包裹，见 wrap_build_test.go）
	{
		infos := &infoRecorder{}
		ctx := infos.context(context.Background())
		request := wrapRequest(model.ID)
		plan, _ := newContinuationPlan(request, defaults, model.ID)
		same := NewSameCauseGuard()
		for range 2 {
			got := applyWrapDecision(ctx, request, modelEntry{model: model, defaults: defaults}, plan, "", true, same, time.Time{})
			if got.wrap != nil || hasFinal(got) {
				t.Fatal("Interaction：不应包裹")
			}
		}
		if got := infos.matching(wrapSkippedInfo); !reflect.DeepEqual(got, []string{wrapSkippedInfo + "模型经 Interaction 通道生成"}) {
			t.Fatalf("Interaction：原因 = %q", got)
		}
	}
	// 满足全部条件：包裹，写“已启用”，请求标志补上 wrap（插在 full 之后）
	var published []string
	record := NewInterruptRecord("full,no_tools", nil)
	record.OnFlags(func(flags string) { published = append(published, flags) })
	upstream := &longUpstream{streams: []string{longStream(wrapFinalFrame("正文。", false), wrapStop)}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ContextWithInterruptRecord(context.Background(), record), wrapRequest(model.ID))
	if !hasFinal(observation.calls[0].request) || len(observation.infos.matching(wrapEnabledInfo)) != 1 || len(observation.infos.matching(wrapSkippedInfo)) != 0 {
		t.Fatalf("应包裹并写“已启用”: %v", observation.allLogs())
	}
	if !reflect.DeepEqual(published, []string{"full,wrap,no_tools"}) || record.requestFlags() != "full,wrap,no_tools" {
		t.Fatalf("请求标志 = %v（记录 %q），期望补上 wrap", published, record.requestFlags())
	}
}

// TestInsertRequestFlag 请求标志按 RequestFlags 的顺序插入，已有时不变
func TestInsertRequestFlag(t *testing.T) {
	for _, test := range []struct{ flags, want string }{
		{flags: "", want: "wrap"},
		{flags: "full", want: "full,wrap"},
		{flags: "long,full,no_tools,ask_search", want: "long,full,wrap,no_tools,ask_search"},
		{flags: "full,wrap,no_tools", want: "full,wrap,no_tools"},
		{flags: "schema,tool_history", want: "schema,wrap,tool_history"},
	} {
		if got, _ := insertRequestFlag(test.flags, "wrap"); got != test.want {
			t.Fatalf("%q 补 wrap = %q，期望 %q", test.flags, got, test.want)
		}
	}
}

// TestWrapUnpackSegments 拆包：同帧两段、分帧两段、分隔规则（上一段以换行结尾、下一段以换行开头、代码栅栏内只补一个换行、栅栏外补空行）、
// default_api:final、交给客户端的正文不带签名、不交出任何函数调用
func TestWrapUnpackSegments(t *testing.T) {
	model, defaults := wrapModel()
	for _, test := range []struct {
		name   string
		frames []string
		text   string
	}{
		{name: "同帧两段", frames: []string{wrapFrame(wrapFinalPart("第一段。", true), wrapFinalPart("第二段。", false))}, text: "第一段。\n\n第二段。"},
		{name: "分帧两段", frames: []string{wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", false)}, text: "第一段。\n\n第二段。"},
		{name: "上一段以换行结尾", frames: []string{wrapFinalFrame("第一段。\n", true), wrapFinalFrame("第二段。", false)}, text: "第一段。\n第二段。"},
		{name: "下一段以换行开头", frames: []string{wrapFinalFrame("第一段。", true), wrapFinalFrame("\n第二段。", false)}, text: "第一段。\n第二段。"},
		{name: "代码栅栏内", frames: []string{wrapFinalFrame("```go\nfunc a() {", true), wrapFinalFrame("}\n```", true), wrapFinalFrame("说明。", false)},
			text: "```go\nfunc a() {\n}\n```\n\n说明。"},
		{name: "default_api:final", frames: []string{
			wrapFrame(wrapCallPart("default_api:final", wrapArgs(wrapContentField("前缀写法。"), wrapMoreField(true)), "sig-a")),
			wrapFrame(`[null,null,null,null,null,null,null,null,null,null,null,null,null,null,"sig-only"]`),
			wrapFrame(wrapCallPart("default_api.final", wrapArgs(wrapContentField("另一种。"), wrapMoreField(false)), "sig-b")),
		}, text: "前缀写法。\n\n另一种。"},
		{name: "空串的一段", frames: []string{wrapFinalFrame("一。", true), wrapFinalFrame("", true), wrapFinalFrame("二。", false)}, text: "一。\n\n二。"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{longStream(append(test.frames, wrapStop)...)}}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
			summary := summarizeLong(observation.events)
			if len(observation.calls) != 1 || summary.text != test.text || summary.tools != 0 || summary.finishes[0] != "stop" {
				t.Fatalf("调用 %d 次，汇总 = %+v，期望正文 %q", len(observation.calls), summary, test.text)
			}
			for _, event := range observation.events {
				if event.ThoughtSignature != "" || event.Kind == EventToolCall || event.Kind == EventThoughtSignature {
					t.Fatalf("交给客户端的事件不应带签名或函数调用: %+v", event)
				}
			}
			if lines := observation.infos.matching("工具包裹 | 第 1 轮"); len(lines) != 1 || !strings.Contains(lines[0], "绕过=0 字节 | 通道冲突丢弃=0 字节 | 幽灵调用=无") {
				t.Fatalf("每轮一行包裹日志: %v", lines)
			}
		})
	}
}

// TestWrapThinkingFirstRoundOnly 思考：第一轮照常交出，第二轮起丢弃；W5（stop 而 more=true）直接续写
func TestWrapThinkingFirstRoundOnly(t *testing.T) {
	model, defaults := wrapModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一轮的思考", true), wrapW5Frame("一。"), wrapStop),
		longStream(longTextFrame("第二轮的思考", true), wrapFinalFrame("二。", false), wrapStop),
	}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	summary := summarizeLong(observation.events)
	if len(observation.calls) != 2 || summary.reasoning != "第一轮的思考" || summary.text != "一。\n\n二。" {
		t.Fatalf("调用 %d 次，汇总 = %+v", len(observation.calls), summary)
	}
}

// TestWrapMoreValues more 的四种情形与 content 缺失：true 直接续写（W5，触发码 more，不占核对次数，之后仍能核对 1 次）；false 按 stop 结束；
// 缺失或类型不对为未表态（W7 核对，核对轮回 content=""、more=false 算核对通过、不追加内容）；content 缺失为参数不符（W8，不交出）
func TestWrapMoreValues(t *testing.T) {
	model, defaults := wrapModel()
	undecided := wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("没表态的一段。")), ""))
	wrongType := wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("类型不对的一段。"), `["more",[null,null,"yes"]]`), ""))
	passed := wrapFinalFrame("", false)
	for _, test := range []struct {
		name     string
		streams  []string
		calls    int
		text     string
		recovery string
		last     string
	}{
		{name: "more=false", streams: []string{longStream(wrapFinalFrame("写完了。", false), wrapStop)}, calls: 1, text: "写完了。"},
		{name: "more=true 后未表态再核对", streams: []string{
			longStream(wrapW5Frame("一。"), wrapStop), longStream(undecided, wrapStop), longStream(passed, wrapStop),
		}, calls: 3, text: "一。\n\n没表态的一段。", recovery: "recovered:more,marker", last: receiptWith(wrapInstructionCheck)},
		{name: "more 缺失", streams: []string{longStream(undecided, wrapStop), longStream(passed, wrapStop)}, calls: 2, text: "没表态的一段。",
			recovery: "recovered:marker", last: receiptWith(wrapInstructionCheck)},
		{name: "more 类型不对", streams: []string{longStream(wrongType, wrapStop), longStream(passed, wrapStop)}, calls: 2, text: "类型不对的一段。",
			recovery: "recovered:marker", last: receiptWith(wrapInstructionCheck)},
		{name: "content 缺失", streams: []string{
			longStream(wrapFinalFrame("一。", true), wrapFrame(wrapCallPart("final", wrapArgs(wrapMoreField(true)), "")), wrapStop),
			longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", recovery: "recovered:malformed", last: receiptWith(wrapInstructionCut + " " + wrapInstructionTool)},
		{name: "content 不是字符串", streams: []string{
			longStream(wrapFinalFrame("一。", true), wrapFrame(wrapCallPart("final", wrapArgs(`["content",[null,5]]`, wrapMoreField(true)), "")), wrapStop),
			longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", recovery: "recovered:malformed", last: receiptWith(wrapInstructionCut + " " + wrapInstructionTool)},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
			summary := summarizeLong(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || summary.finishes[0] != "stop" || summary.tools != 0 {
				t.Fatalf("调用 %d 次（期望 %d），汇总 = %+v", len(observation.calls), test.calls, summary)
			}
			if result := rescueResult(observation.progress); result.Recovery != test.recovery {
				t.Fatalf("recovery = %q，期望 %q", result.Recovery, test.recovery)
			}
			if test.last != "" {
				contents := observation.calls[len(observation.calls)-1].request.Contents
				receipts := wrapReceipts(t, contents[len(contents)-1])
				if receipts[len(receipts)-1] != test.last {
					t.Fatalf("最后一轮的最后一条回执 = %s，期望 %s", receipts[len(receipts)-1], test.last)
				}
			}
		})
	}
}

// TestWrapChannelConflictAndBypass 通道冲突与绕过：普通正文加 final 时 final 胜出、正文丢弃并记字节；只有正文时算绕过，核对 1 次（文字模型轮加绕过
// 提示的用户轮，recovery 带 bypass）；核对轮回 content=""、more=false 时按 stop 结束；核对轮仍是绕过、仍未表态时按 stop 结束，不降级、不再发送
func TestWrapChannelConflictAndBypass(t *testing.T) {
	model, defaults := wrapModel()
	preface := "好的，下面是："
	upstream := &longUpstream{streams: []string{longStream(longTextFrame(preface, false), wrapFinalFrame("正文。", false), wrapStop)}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if summary := summarizeLong(observation.events); summary.text != "正文。" || len(observation.calls) != 1 {
		t.Fatalf("通道冲突时 final 胜出: %+v", summary)
	}
	if lines := observation.infos.matching(fmt.Sprintf("通道冲突丢弃=%d 字节", len(preface))); len(lines) != 1 {
		t.Fatalf("应记通道冲突丢弃的字节数: %v", observation.allLogs())
	}
	for _, test := range []struct {
		name     string
		second   string
		calls    int
		text     string
		stop     string
		recovery string
	}{
		{name: "核对通过", second: longStream(wrapFinalFrame("", false), wrapStop), text: "直接写的文字。", recovery: "recovered:marker;bypass"},
		{name: "核对轮仍是绕过", second: longStream(longTextFrame("又是文字。", false), wrapStop), text: "直接写的文字。\n\n又是文字。",
			stop: wrapBypassStop, recovery: "recovered:marker;bypass"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{longStream(longTextFrame("直接写的文字。", false), wrapStop), test.second, "不应再发"}}
			request := wrapRequest(model.ID)
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary := summarizeLong(observation.events)
			if len(observation.calls) != 2 || summary.text != test.text || summary.finishes[0] != "stop" {
				t.Fatalf("调用 %d 次，汇总 = %+v", len(observation.calls), summary)
			}
			contents := observation.calls[1].request.Contents
			if count := len(contents); count != 3 || contents[1].Role != RoleAssistant || contents[1].Parts[0].Text != "直接写的文字。" ||
				contents[2].Role != RoleUser || contents[2].Parts[0].Text != wrapBypassPrompt || !hasFinal(observation.calls[1].request) {
				t.Fatalf("绕过之后的核对轮应为文字模型轮加绕过提示: %+v", contents)
			}
			result := rescueResult(observation.progress)
			if result.Recovery != test.recovery || result.Stop != test.stop {
				t.Fatalf("结果 = %+v", result)
			}
			if observation.notes.count(wrapDegradedNote) != 0 {
				t.Fatal("第 2 次绕过不降级")
			}
			base, check := observation.calls[0].body, observation.calls[1].body
			if !reflect.DeepEqual(check[2], base[2]) || !reflect.DeepEqual(check[6], base[6]) || !reflect.DeepEqual(check[5], base[5]) || len(check) != len(base) {
				t.Fatal("核对轮的 safetySettings、tools、toolConfig 与系统指令应与第一轮逐字节相同")
			}
			if lines := observation.infos.matching("工具包裹 | 第 1 轮"); len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("绕过=%d 字节", len("直接写的文字。"))) {
				t.Fatalf("应记绕过的字节数: %v", lines)
			}
		})
	}
	// 核对过后仍未表态：按 stop 结束，不再发送
	upstream = &longUpstream{streams: []string{
		longStream(wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("一。")), "")), wrapStop),
		longStream(wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("二。")), "")), wrapStop),
		"不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if summary := summarizeLong(observation.events); len(observation.calls) != 2 || summary.text != "一。\n\n二。" || summary.finishes[0] != "stop" ||
		rescueResult(observation.progress).Stop != wrapUndecidedStop {
		t.Fatalf("核对过后仍未表态应按 stop 结束：调用 %d 次，汇总 %+v，结果 %+v", len(observation.calls), summary, rescueResult(observation.progress))
	}
}

// TestWrapGhostCalls 幽灵调用：不交给客户端，只记名字；第 1 次续写 1 轮、回执带“没有其他工具”；第 2 次（整段丢失、V 为空、新增不到 64 字节）照样
// 降级并再续写 1 轮：去掉 final 声明（tools 与客户端原始请求相同）、交付规则去掉、历史合并成一条纯文本模型轮、加结束标记、用户轮为续写提示、
// 系统指令末尾按普通请求的规则加工具说明；降级后再出现就停（同因重复）
func TestWrapGhostCalls(t *testing.T) {
	model, defaults := wrapModel()
	ghost := wrapFrame(wrapCallPart("google_search", wrapArgs(`["query",[null,null,"最新消息"]]`), ""))
	for _, test := range []struct {
		name     string
		third    string
		calls    int
		text     string
		finish   string
		provider string
	}{
		{name: "降级后写完", third: longStream(longTextFrame("二。", false), wrapStop), calls: 3, text: "一。二。", finish: "stop"},
		{name: "降级后再出现就停", third: longStream(ghost, wrapStop), calls: 3, text: "一。", finish: "max_tokens", provider: "unexpected_tool_call"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(wrapFinalFrame("一。", true), ghost, wrapStop),
				longStream(ghost, wrapStop),
				test.third,
				"不应再发",
			}}
			request := wrapRequest(model.ID)
			request.System = "客户端系统提示"
			// 非默认的安全设置：降级轮丢掉客户端的安全设置时编码出来的 safetySettings 才会与第一轮不同
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || summary.tools != 0 || finish.FinishReason != test.finish ||
				finish.ProviderReason != test.provider {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			second := observation.calls[1].request
			receipts := wrapReceipts(t, second.Contents[len(second.Contents)-1])
			if !hasFinal(second) || receipts[0] != receiptWith(wrapInstructionCut+" "+wrapInstructionTool) || second.toolHint != "" {
				t.Fatalf("第 1 次幽灵调用后的续写轮: 回执 %v，工具说明 %q", receipts, second.toolHint)
			}
			degraded := observation.calls[2]
			plain := request
			if hasFinal(degraded.request) || !reflect.DeepEqual(degraded.request.Tools, plain.Tools) || degraded.request.System != plain.System ||
				!degraded.request.endMarker || degraded.request.toolHint != toolUnavailableHint {
				t.Fatalf("降级轮应去掉 final 与交付规则、加结束标记与工具说明: %+v", degraded.request)
			}
			if len(degraded.body) > 6 && degraded.body[6] != nil {
				t.Fatalf("降级轮的 tools 应与客户端原始请求相同（没有工具）: %v", degraded.body[6])
			}
			contents := degraded.request.Contents
			if len(contents) != 3 || contents[1].Role != RoleAssistant || len(contents[1].Parts) != 1 || contents[1].Parts[0].Text != "一。" ||
				contents[2].Parts[0].Text != markedContinuationPrompt {
				t.Fatalf("降级轮应合并成一条纯文本模型轮加续写提示: %+v", contents)
			}
			if !reflect.DeepEqual(degraded.body[2], observation.calls[0].body[2]) {
				t.Fatalf("降级轮的安全设置应与第一轮相同: %v", degraded.body[2])
			}
			if observation.notes.count(wrapDegradedNote+"工具类中断第 2 次（unexpected_tool_call（幽灵调用））") != 1 {
				t.Fatalf("应写一行降级: %v", observation.allLogs())
			}
			if !strings.Contains(rescueResult(observation.progress).Recovery, "wrap_degraded") {
				t.Fatalf("recovery 应带 wrap_degraded: %+v", rescueResult(observation.progress))
			}
			if lines := observation.infos.matching("幽灵调用=google_search"); len(lines) != 2 {
				t.Fatalf("包裹日志应记幽灵调用名: %v", observation.infos.matching("工具包裹 | 第"))
			}
			for _, line := range observation.allLogs() {
				if strings.Contains(line, "最新消息") {
					t.Fatalf("日志不应含幽灵调用的参数: %s", line)
				}
			}
		})
	}
}

// TestWrapToolHints 工具说明：包裹请求的交出前重新生成与“只有思考”的重新生成里没有 “no tools are available”，只有包裹专用说明（只有思考时按
// 要求联网的迹象加）；tool_choice=none 的 full- 不包裹，改用结束标记
func TestWrapToolHints(t *testing.T) {
	model, defaults := wrapModel()
	for _, test := range []struct {
		name  string
		first string
		user  string
		hint  string
	}{
		{name: "unexpected_tool_call", first: longStream(longFinishFrame(12, "", 10, 0, 10)), user: "写一篇长文", hint: wrapOnlyFinalHint},
		{name: "只有思考（要求联网）", first: longStream(longTextFrame("想联网", true), wrapStop), user: "请联网搜索一下最新消息再写", hint: wrapOnlyFinalHint},
		{name: "只有思考", first: longStream(longTextFrame("只是想了想", true), wrapStop), user: "写一篇长文"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, longStream(wrapFinalFrame("正文。", false), wrapStop)}}
			request := wrapRequest(model.ID)
			request.Config.ReasoningEffort = "high"
			request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: test.user}}}}
			ctx, budget := regenerationTestBudget(context.Background())
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			if len(observation.calls) != 2 || budget.Used() != 1 {
				t.Fatalf("调用 %d 次、重新生成 %d 次", len(observation.calls), budget.Used())
			}
			second := observation.calls[1]
			if second.request.toolHint != test.hint || strings.Contains(fmt.Sprint(second.body[5]), "no tools are available") || !hasFinal(second.request) {
				t.Fatalf("重新生成的说明 = %q", second.request.toolHint)
			}
		})
	}
	// 交出前以 MALFORMED_RESPONSE 结束、被放弃的这次另有幽灵调用、final 参数不符或结束说明里的调用：重新生成不加任何说明（3.14.1“什么时候加”
	// 第 4 条，安全必测第 8 条）
	for _, test := range []struct {
		name  string
		first string
	}{
		{name: "幽灵调用", first: longStream(wrapFrame(wrapCallPart("lookup", wrapArgs(), "")), longFinishFrame(19, "", 10, 5, 15))},
		{name: "final 参数不符", first: longStream(wrapFrame(wrapCallPart("final", wrapArgs(wrapMoreField(true)), "")), longFinishFrame(19, "", 10, 5, 15))},
		{name: "结束说明里的调用", first: longStream(wrapFinishWithMessage(19, `print(default_api.lookup(id=1))`))},
	} {
		t.Run("malformed_response/"+test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, longStream(wrapFinalFrame("一。", false), wrapStop)}}
			ctx, budget := regenerationTestBudget(context.Background())
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ctx, wrapRequest(model.ID))
			if len(observation.calls) != 2 || budget.Used() != 1 {
				t.Fatalf("调用 %d 次、重新生成 %d 次", len(observation.calls), budget.Used())
			}
			second := observation.calls[1]
			if second.request.toolHint != "" || strings.Contains(fmt.Sprint(second.body[5]), "Only the final function") || !hasFinal(second.request) {
				t.Fatalf("MALFORMED_RESPONSE 之后的重新生成不应加说明: %q", second.request.toolHint)
			}
		})
	}
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("正文。", false), wrapStop)}}
	request := wrapRequest(model.ID)
	request.Tools.ToolConfig.Mode = "none"
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if hasFinal(observation.calls[0].request) || !observation.calls[0].request.endMarker {
		t.Fatal("tool_choice=none 的 full- 不包裹、改用结束标记")
	}
}

// TestWrapJudgeMatrix 判定矩阵 W2–W11：W2 more=false 以 stop、max_tokens、other 结束都按 stop；W3 写到单轮上限延长（回执为被切断）；W3 的
// “只有思考 + max_tokens”走交出前重新生成；W4 断流续写、504 续写 1 轮；W9 MALFORMED_RESPONSE 续写 1 轮、再出现就停；W10 other 续写 1 轮
func TestWrapJudgeMatrix(t *testing.T) {
	model, defaults := wrapModel()
	cut := receiptWith(wrapInstructionCut)
	for _, test := range []struct {
		name     string
		streams  []string
		limit    int64
		calls    int
		text     string
		finish   string
		provider string
		recovery string
		receipt  string
	}{
		{name: "W2 stop", streams: []string{longStream(wrapFinalFrame("写完了。", false), wrapStop)}, calls: 1, text: "写完了。", finish: "stop"},
		{name: "W2 max_tokens", streams: []string{longStream(wrapFinalFrame("写完了。", false), longFinishFrame(2, "", 10, 5, 15))}, calls: 1, text: "写完了。", finish: "stop"},
		{name: "W2 other", streams: []string{longStream(wrapFinalFrame("写完了。", false), longFinishFrame(5, "", 10, 5, 15))}, calls: 1, text: "写完了。", finish: "stop"},
		{name: "W2 之后断流", streams: []string{longStream(wrapFinalFrame("写完了。", false))}, calls: 1, text: "写完了。", finish: "stop"},
		{name: "W3 延长轮", limit: 20000, streams: []string{
			longStream(wrapFinalFrame("一。", true), longFinishFrame(2, "", 10, 5, 15)), longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "extended:extend", receipt: cut},
		{name: "W4 断流", streams: []string{
			longStream(wrapFinalFrame("一。", true)), longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:interrupted", receipt: cut},
		{name: "W4 504", streams: []string{
			regenStream(`[4,"Deadline expired before operation could complete."]`, wrapFinalFrame("一。", true)), longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:timeout", receipt: cut},
		{name: "W9", streams: []string{
			longStream(wrapFinalFrame("一。", true), longFinishFrame(19, "", 10, 5, 15)), longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:malformed_response", receipt: cut},
		{name: "W9 再出现", streams: []string{
			longStream(wrapFinalFrame("一。", true), longFinishFrame(19, "", 10, 5, 15)),
			longStream(wrapFinalFrame("二。", true), longFinishFrame(19, "", 10, 5, 15)),
		}, calls: 2, text: "一。\n\n二。", finish: "max_tokens", provider: ProviderReasonMalformedResponse, recovery: "partial:malformed_response,malformed_response;same_cause"},
		{name: "W10", streams: []string{
			longStream(wrapFinalFrame("一。", true), longFinishFrame(5, "", 10, 5, 15)), longStream(wrapFinalFrame("二。", false), wrapStop),
		}, calls: 2, text: "一。\n\n二。", finish: "stop", recovery: "recovered:other", receipt: cut},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			request := wrapRequest(model.ID)
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || finish.FinishReason != test.finish || finish.ProviderReason != test.provider ||
				summary.tools != 0 || finish.TrailingError != nil {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			if result := rescueResult(observation.progress); result.Recovery != test.recovery {
				t.Fatalf("recovery = %q，期望 %q", result.Recovery, test.recovery)
			}
			if test.receipt != "" {
				contents := observation.calls[1].request.Contents
				if receipts := wrapReceipts(t, contents[len(contents)-1]); receipts[len(receipts)-1] != test.receipt {
					t.Fatalf("回执 = %v", receipts)
				}
				if ends := roundEnds(observation.progress); len(ends) == 0 || ends[0].Mode != ContinuationWrapContinue || ends[0].Prefill != ContinuationPrefillReceipt {
					t.Fatalf("续写方式应为包裹续写、回执续接: %+v", ends)
				}
			}
		})
	}
	// W3 的“只有思考 + max_tokens”（第一轮一个字都没得到）：走交出前的同号重新生成，思考降到最低
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("想满了上限", true), longFinishFrame(2, "", 10, 0, 8192, 8192)),
		longStream(wrapFinalFrame("正文。", false), wrapStop),
	}}
	request := wrapRequest(model.ID)
	request.Config.ReasoningEffort = "high"
	ctx, budget := regenerationTestBudget(context.Background())
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	if len(observation.calls) != 2 || budget.Used() != 1 || observation.calls[1].request.Config.ReasoningEffort != "minimal" ||
		summarizeLong(observation.events).text != "正文。" {
		t.Fatalf("只有思考 + max_tokens：调用 %d 次、重新生成 %d 次、思考 %q", len(observation.calls), budget.Used(), observation.calls[1].request.Config.ReasoningEffort)
	}
}

// TestWrapRoundsLimit 救援轮数到 5：一直 stop 而 more=true，第 5 轮救援之后按“没写完”结束并带原因
func TestWrapRoundsLimit(t *testing.T) {
	model, defaults := wrapModel()
	var streams []string
	for index := range 7 {
		streams = append(streams, longStream(wrapW5Frame(fmt.Sprintf("第 %d 段：%s", index+1, strings.Repeat("足够长的正文", 6))), wrapStop))
	}
	upstream := &longUpstream{streams: streams}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	finish := rescueFinish(observation.events)
	result := rescueResult(observation.progress)
	if len(observation.calls) != 6 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
		result.Stop != "救援轮数已用完（5）" || result.Recovery != "partial:more,more,more,more,more,more" {
		t.Fatalf("调用 %d 次，结束 = %+v，结果 = %+v", len(observation.calls), finish, result)
	}
}

// TestWrapReceiptRequest 回执续接的请求结构（安全必测第 7 条的一部分）：每批一条模型轮（有效 final 调用，参数与签名原样；没有签名的编码时补跳过值）
// 加一条工具结果轮（每个调用一条 functionResponse，名字 final），前面各批回执只写状态，最新一批最后一条回执带指令；以用户角色结尾；思考降到最低；
// 输出上限为 min(单轮上限, 总上限 − 已计入的输出)；safetySettings、tools、toolConfig 与第一轮逐字节相同
func TestWrapReceiptRequest(t *testing.T) {
	model, defaults := wrapModel()
	first := strings.Repeat("第一段正文", 5)
	second := strings.Repeat("第二段正文", 5)
	third := strings.Repeat("第三段正文", 5)
	upstream := &longUpstream{streams: []string{
		longStream(wrapFrame(
			wrapCallPart("final", wrapArgs(wrapContentField(first), wrapMoreField(true)), "sig-a"),
			wrapCallPart("final", wrapArgs(wrapContentField(second), wrapMoreField(true)), ""),
		), wrapStop),
		longStream(wrapW5Frame(third), longFinishFrame(1, "", 300, 7, 307)),
		longStream(wrapFinalFrame("完。", false), wrapStop),
	}}
	request := wrapRequest(model.ID)
	request.Config.ReasoningEffort = "high"
	request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(observation.calls) != 3 {
		t.Fatalf("调用 %d 次", len(observation.calls))
	}
	if text := summarizeLong(observation.events).text; text != first+"\n\n"+second+"\n\n"+third+"\n\n完。" {
		t.Fatalf("正文 = %q", text)
	}
	round2 := observation.calls[1]
	contents := round2.request.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || len(contents[1].Parts) != 2 {
		t.Fatalf("第 2 轮历史 = %+v", contents)
	}
	calls := contents[1].Parts
	if calls[0].FunctionCall.Name != "final" || calls[0].ThoughtSignature != "sig-a" || calls[1].ThoughtSignature != "" ||
		string(calls[0].FunctionCall.Arguments) != `{"content":`+wrapJSON(first)+`,"more":true}` {
		t.Fatalf("模型轮应是原样的 final 调用: %+v %+v", calls[0].FunctionCall, calls[1].FunctionCall)
	}
	if receipts := wrapReceipts(t, contents[2]); !reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, receiptWith(wrapInstructionNormal)}) {
		t.Fatalf("第 2 轮回执 = %v", receipts)
	}
	// 线格式：第一个调用带原签名，第二个补跳过值；最后一条为用户角色（工具结果）
	wire, _ := json.Marshal(round2.body[1])
	if !strings.Contains(string(wire), `"sig-a"`) || strings.Count(string(wire), `"skip_thought_signature_validator"`) != 1 || !strings.HasSuffix(string(wire), `"user"]]`) {
		t.Fatalf("第 2 轮的 contents 线格式 = %s", wire)
	}
	if round2.request.Config.ReasoningEffort != "minimal" || *round2.request.Config.MaxOutputTokens != 8192-5 {
		t.Fatalf("第 2 轮思考 %q、上限 %d", round2.request.Config.ReasoningEffort, *round2.request.Config.MaxOutputTokens)
	}
	round3 := observation.calls[2].request.Contents
	if len(round3) != 5 {
		t.Fatalf("第 3 轮历史 = %+v", round3)
	}
	if receipts := wrapReceipts(t, round3[2]); !reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, wrapReceiptDelivered}) {
		t.Fatalf("前面一批的回执只写状态: %v", receipts)
	}
	if receipts := wrapReceipts(t, round3[4]); !reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, receiptWith(wrapInstructionNormal)}) {
		t.Fatalf("最新一批最后一条回执带指令: %v", receipts)
	}
	if *observation.calls[2].request.Config.MaxOutputTokens != 8192-5-7 {
		t.Fatalf("第 3 轮上限 = %d", *observation.calls[2].request.Config.MaxOutputTokens)
	}
	for index, call := range observation.calls[1:] {
		base := observation.calls[0].body
		if !reflect.DeepEqual(call.body[2], base[2]) || !reflect.DeepEqual(call.body[6], base[6]) || len(call.body) != len(base) || call.body[5] == nil ||
			!reflect.DeepEqual(call.body[5], base[5]) {
			t.Fatalf("第 %d 轮的 safetySettings、tools、toolConfig 与系统指令应与第一轮逐字节相同", index+2)
		}
	}
	if ends := roundEnds(observation.progress); len(ends) != 3 || ends[0].Mode != ContinuationWrapContinue || ends[2].Mode != ContinuationWrapContinue {
		t.Fatalf("进度 = %+v", ends)
	}
}

// TestWrapDedupe 去重：续写轮开头与之前各轮已送达的某一段完全相同的段丢弃并写日志；跨轮的开头与已累计正文末尾重叠的部分去掉（接缝处理）；短段
// （单独的代码栅栏等）不按重复丢。第一轮不去重，续写轮出现第一个新段之后不再去重：回复本身合法重复的段（副歌、重复的代码块）原样保留
func TestWrapDedupe(t *testing.T) {
	model, defaults := wrapModel()
	repeated := "这一段足够长，超过二十个字节的内容。"
	upstream := &longUpstream{streams: []string{
		longStream(wrapW5Frame(repeated), wrapStop),
		longStream(wrapFinalFrame(repeated, true), wrapFinalFrame("新的一段内容，同样足够长。", false), wrapStop),
	}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if text := summarizeLong(observation.events).text; text != repeated+"\n\n新的一段内容，同样足够长。" {
		t.Fatalf("正文 = %q", text)
	}
	if lines := observation.infos.matching("丢弃与已送达的某一段完全相同的段"); len(lines) != 1 {
		t.Fatalf("应写一行去重日志: %v", lines)
	}
	tail := "overlap-tail-overlap-tail-0123456789"
	upstream = &longUpstream{streams: []string{
		longStream(wrapW5Frame("开头的一段。"+tail), wrapStop),
		longStream(wrapFinalFrame(tail+" 接着写完。", false), wrapStop),
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if text := summarizeLong(observation.events).text; text != "开头的一段。"+tail+" 接着写完。" {
		t.Fatalf("重叠部分应去掉: %q", text)
	}
	// 续写轮去重以后没有新段落：无进展，按“没写完”结束
	upstream = &longUpstream{streams: []string{
		longStream(wrapW5Frame(repeated), wrapStop), longStream(wrapW5Frame(repeated), wrapStop), "不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if finish := rescueFinish(observation.events); len(observation.calls) != 2 || finish.FinishReason != "max_tokens" ||
		rescueResult(observation.progress).Stop != "无进展（救援轮没有新的正文）" || summarizeLong(observation.events).text != repeated {
		t.Fatalf("去重后没有新段落应停：调用 %d 次，结果 %+v", len(observation.calls), rescueResult(observation.progress))
	}
	upstream = &longUpstream{streams: []string{longStream(wrapFinalFrame("```", true), wrapFinalFrame("x", true), wrapFinalFrame("```", false), wrapStop)}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if text := summarizeLong(observation.events).text; text != "```\nx\n```" {
		t.Fatalf("短段不按重复丢: %q", text)
	}
	// 合法重复：同一轮里两次副歌都保留；续写轮开头重发的副歌丢弃，之后再出现的副歌保留
	chorus := "副歌：我们一起唱，唱到天亮，唱到星光都睡着。"
	song := "第一段主歌。\n\n" + chorus + "\n\n第二段主歌。\n\n" + chorus
	upstream = &longUpstream{streams: []string{longStream(
		wrapFinalFrame("第一段主歌。", true), wrapFinalFrame(chorus, true), wrapFinalFrame("第二段主歌。", true), wrapFinalFrame(chorus, false), wrapStop,
	)}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if text := summarizeLong(observation.events).text; text != song || len(observation.infos.matching("丢弃与已送达的某一段完全相同的段")) != 0 {
		t.Fatalf("同一轮里合法重复的段应保留: %q", text)
	}
	upstream = &longUpstream{streams: []string{
		longStream(wrapFinalFrame("第一段主歌。", true), wrapFinalFrame(chorus, true), wrapStop),
		longStream(wrapFinalFrame(chorus, true), wrapFinalFrame("第二段主歌。", true), wrapFinalFrame(chorus, false), wrapStop),
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if text := summarizeLong(observation.events).text; text != song || len(observation.infos.matching("丢弃与已送达的某一段完全相同的段")) != 1 {
		t.Fatalf("续写轮开头重发的段丢弃、之后的合法重复保留: %q", text)
	}
}

// TestWrapFinishMessageRewrite 结束说明改写：包裹轮以 malformed_function_call 结束、上游结束说明里是 final(content=…) 时，结束事件、请求日志
// （重新生成说明、中断记录）都不出现包裹的正文与 final(，只有 Upstream function call omitted: final (N characters)；中断记录只记被调函数名与说明总长度；
// 交出前什么都没有、重新生成用完后照现有方式结束时交出的结束事件同样只有改写后的文字；幽灵调用名含 billing 时只写 undeclared function；改写文字不含
// new-api 的自动禁用关键词
func TestWrapFinishMessageRewrite(t *testing.T) {
	model, defaults := wrapModel()
	secret := "这是回复的正文内容"
	message := `Malformed function call: print(default_api.final(content="` + secret + `", more=True))`
	rewritten := fmt.Sprintf(wrapFinishMessageFormat, "final", utf8.RuneCountInString(message))
	// 交出后：续写 1 轮，中断记录只记名字与长度
	record := NewInterruptRecord("full,wrap,no_tools", nil)
	upstream := &longUpstream{streams: []string{
		longStream(wrapFinalFrame("正文一。", true), wrapFinishWithMessage(10, message)),
		longStream(wrapFinalFrame("正文二。", false), wrapStop),
	}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ContextWithInterruptRecord(context.Background(), record), wrapRequest(model.ID))
	if summary := summarizeLong(observation.events); len(observation.calls) != 2 || summary.text != "正文一。\n\n正文二。" {
		t.Fatalf("调用 %d 次，汇总 = %+v", len(observation.calls), summary)
	}
	lines := interruptLines(observation.notes)
	// 还原出的正文计入本次正文（中断记录与账本 interrupts 列的 v<字节>）
	restored := len("正文一。")
	if len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("工具调用片段=结束说明里的调用 default_api.final（结束说明共 %d 字）", utf8.RuneCountInString(message))) ||
		!strings.Contains(lines[0], fmt.Sprintf("本次正文=%d 字节", restored)) {
		t.Fatalf("中断记录 = %v", lines)
	}
	if encoded := record.String(); !strings.Contains(encoded, "call:default_api.final") || !strings.Contains(encoded, fmt.Sprintf(",v%d,", restored)) {
		t.Fatalf("中断记录序列化 = %q", encoded)
	}
	for _, line := range append(observation.allLogs(), record.String()) {
		if strings.Contains(line, secret) || strings.Contains(line, "final(") {
			t.Fatalf("日志不应含包裹的正文与 final(: %s", line)
		}
	}
	// 交出前什么都没有：重新生成 1 次（加包裹专用说明），仍是工具类原因就不发第 2 次，按现有方式结束，结束事件只带改写后的文字
	upstream = &longUpstream{streams: []string{
		longStream(wrapFinishWithMessage(10, message)), longStream(wrapFinishWithMessage(10, message)), "不应再发",
	}}
	ctx, budget := regenerationTestBudget(context.Background())
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, ctx, wrapRequest(model.ID))
	finish := rescueFinish(observation.events)
	if len(observation.calls) != 2 || budget.Used() != 1 || finish.FinishReason != "malformed_function_call" || finish.FinishMessage != rewritten {
		t.Fatalf("调用 %d 次、重新生成 %d 次，结束 = %+v", len(observation.calls), budget.Used(), finish)
	}
	for _, line := range observation.allLogs() {
		if strings.Contains(line, secret) || strings.Contains(line, "final(") {
			t.Fatalf("日志不应含包裹的正文与 final(: %s", line)
		}
	}
	// 读不出的结束原因、结束说明里是 final(content=…)，随后流中途断开：结束事件由解码器记下的说明当场构造（不经过 forward 里的改写），同样只带
	// 改写后的文字
	upstream = &longUpstream{streams: []string{
		`[[` + wrapFinalFrame("第一段。", true) + `,[[[null,{"x":1},null,` + wrapJSON(message) + `]],null,[10,5,15]]`, "不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	finish = rescueFinish(observation.events)
	if len(observation.calls) != 1 || finish.FinishReason != "unspecified" || !finish.FinishUnreadable || finish.FinishMessage != rewritten ||
		summarizeLong(observation.events).text != "第一段。" {
		t.Fatalf("读不出的结束原因之后断流：调用 %d 次，结束 = %+v", len(observation.calls), finish)
	}
	for _, line := range observation.allLogs() {
		if strings.Contains(line, secret) || strings.Contains(line, "final(") {
			t.Fatalf("日志不应含包裹的正文与 final(: %s", line)
		}
	}
	// 幽灵调用名含 billing：只写 undeclared function
	ghostMessage := `Malformed function call: print(default_api.billing_lookup(account="x"))`
	upstream = &longUpstream{streams: []string{longStream(wrapFinalFrame("正文一。", true), wrapFinishWithMessage(12, ghostMessage)), longStream(wrapFinalFrame("二。", false), wrapStop)}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	for _, line := range observation.allLogs() {
		if strings.Contains(strings.ToLower(line), "billing") && !strings.Contains(line, "中断记录") {
			t.Fatalf("改写后不应带幽灵调用名: %s", line)
		}
	}
	got, call, length, changed := wrapFinishMessage(ghostMessage, "unexpected_tool_call")
	if !changed || got != fmt.Sprintf(wrapFinishMessageFormat, wrapUndeclaredFunction, utf8.RuneCountInString(ghostMessage)) || call != "default_api.billing_lookup" || length == 0 {
		t.Fatalf("幽灵调用的改写 = %q（%q）", got, call)
	}
	for _, keyword := range []string{"You exceeded your current quota", "Your credit balance is too low", "Permission denied",
		"This organization has been disabled", "Operation not allowed", "Your account is not authorized", "billing"} {
		for _, text := range []string{got, rewritten} {
			if strings.Contains(strings.ToLower(text), strings.ToLower(keyword)) {
				t.Fatalf("改写文字不应含 new-api 的自动禁用关键词 %q: %s", keyword, text)
			}
		}
	}
	for _, test := range []struct {
		message, reason string
		changed         bool
		label           string
	}{
		{message: "Blocked (policy).", reason: "safety"},
		{message: "", reason: "malformed_function_call"},
		{message: "The model emitted an invalid tool call.", reason: "unexpected_tool_call", changed: true, label: wrapUndeclaredFunction},
		{message: `final(content="正文", more=True)`, reason: "malformed_function_call", changed: true, label: "final"},
		{message: `Unexpected call default_api:final(content="x")`, reason: "stop", changed: true, label: "final"},
	} {
		got, _, _, changed := wrapFinishMessage(test.message, test.reason)
		if changed != test.changed || changed && got != fmt.Sprintf(wrapFinishMessageFormat, test.label, utf8.RuneCountInString(test.message)) ||
			!changed && got != test.message {
			t.Fatalf("%q（%s）改写 = %q %v", test.message, test.reason, got, changed)
		}
	}
}

// TestWrapStopSequenceAndUsage 停止序列在还原后的正文上命中；各轮用量合并、输入取第一轮（W5 回执续接的两轮：第一轮 C=2、more=true 以 stop 结束，
// 不是“发一段就停”的降级）
func TestWrapStopSequenceAndUsage(t *testing.T) {
	model, defaults := wrapModel()
	upstream := &longUpstream{streams: []string{longStream(wrapFinalFrame("前面的内容终止词后面的内容", false), wrapStop)}}
	request := wrapRequest(model.ID)
	request.Config.StopSequences = []string{"终止词"}
	client := longClient(t, upstream, model, defaults)
	client.transport = ceilingTransport{}
	observation := observeWrap(t, client, upstream, context.Background(), request)
	summary := summarizeLong(observation.events)
	if summary.text != "前面的内容" || rescueFinish(observation.events).FinishReason != "stop_sequence" {
		t.Fatalf("停止序列应在还原后的正文上命中: %+v", summary)
	}
	upstream = &longUpstream{streams: []string{
		longStream(wrapW5Frame("一。"), longFinishFrame(1, "", 100, 20, 120)),
		longStream(wrapFinalFrame("二。", false), longFinishFrame(1, "", 300, 30, 330)),
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	summary = summarizeLong(observation.events)
	if len(summary.usages) != 1 || summary.usages[0].InputTokens != 100 || summary.usages[0].OutputTokens != 50 || summary.usages[0].TotalTokens != 150 {
		t.Fatalf("用量 = %+v", summary.usages)
	}
	if len(observation.calls) != 2 || !hasFinal(observation.calls[1].request) || summary.text != "一。\n\n二。" ||
		rescueFinish(observation.events).FinishReason != "stop" || rescueResult(observation.progress).Recovery != "recovered:more" {
		t.Fatalf("应是 W5 回执续接写完：调用 %d 次，汇总 = %+v，结果 = %+v", len(observation.calls), summary, rescueResult(observation.progress))
	}
}

// TestWrapBlockedKeepsReason 安全必测第 2 条：一段或几段 final 之后上游以拦截类原因结束（第 1 条清单里的全部原因：safety、recitation、language、
// blocklist、prohibited_content、spii、image_*、provider_N、解码器保留的未知名称）：最后一个有效调用是 more=true 时断点续写（判定表第 16 行），
// 续写轮写完按 stop 结束；more=false（前一帧或与拦截同一帧）时已写完，按 W2 以 stop 结束、不再续写。读不出的结束原因（含之后流尾报错、发生在续写轮）
// 照 W1 如实结束：结束原因为 unspecified 且标明读不出，结果 blocked。不包裹的 full-（tool_choice=none）与包裹降级之后被拦截同样续写
func TestWrapBlockedKeepsReason(t *testing.T) {
	model, defaults := wrapModel()
	// finishFrame 为只带结束原因（原文）与用量的完成帧，sameFrame 为一个 final 调用与结束原因在同一帧
	finishFrame := func(raw string) string { return `[[[null,` + raw + `]],null,[10,5,15]]` }
	sameFrame := func(content string, more bool, raw string) string {
		return `[[[[[` + wrapFinalPart(content, more) + `],"model"],` + raw + `]],null,[10,5,15]]`
	}
	for _, block := range []struct {
		raw, reason string
		unreadable  bool
	}{
		{raw: "3", reason: "safety"}, {raw: "4", reason: "recitation"}, {raw: "6", reason: "language"}, {raw: "7", reason: "blocklist"},
		{raw: "8", reason: "prohibited_content"}, {raw: "9", reason: "spii"}, {raw: "11", reason: "image_safety"}, {raw: "20", reason: "provider_20"},
		{raw: `"NEW_THING"`, reason: "new_thing"}, {raw: `"ESCALATION"`, reason: "escalation"}, {raw: `"PUP_LIMITED_DISABLED"`, reason: "pup_limited_disabled"},
		{raw: `{"x":1}`, reason: "unspecified", unreadable: true},
	} {
		for _, variant := range []struct {
			name     string
			frames   []string
			moreTrue bool
		}{
			{name: "两段 more=true", frames: []string{wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", true), finishFrame(block.raw)}, moreTrue: true},
			{name: "最后一段 more=false（前一帧）", frames: []string{wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", false), finishFrame(block.raw)}},
			{name: "最后一段 more=false（同一帧）", frames: []string{wrapFinalFrame("第一段。", true), sameFrame("第二段。", false, block.raw)}},
		} {
			t.Run(block.reason+"/"+variant.name, func(t *testing.T) {
				expectCalls := 1
				expectFinish := block.reason
				expectText := "第一段。\n\n第二段。"
				streams := []string{longStream(variant.frames...), "不应再发"}
				if !block.unreadable && variant.moreTrue {
					rescue := longStream(wrapFinalFrame("续写。", false), wrapStop)
					streams = []string{longStream(variant.frames...), rescue, "不应再发"}
					expectCalls = 2
					expectFinish = "stop"
					expectText = "第一段。\n\n第二段。\n\n续写。"
				} else if !block.unreadable {
					expectFinish = "stop"
				}
				upstream := &longUpstream{streams: streams}
				observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
				summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
				if len(observation.calls) != expectCalls || summary.text != expectText || finish.FinishReason != expectFinish ||
					finish.FinishUnreadable != block.unreadable || finish.TrailingError != nil || finish.CompletedTrailer != nil ||
					finish.ProviderReason != "" || summary.tools != 0 {
					t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
				}
			})
		}
	}
	// 读不出的结束原因之后流尾报错（结束原因没有补成 unspecified，按出错的一轮判定）、最后一个有效调用是 more=false：同样如实结束，流尾错误挂在
	// 结束事件上交给生成服务
	upstream := &longUpstream{streams: []string{
		regenStream(`[13,"internal error"]`, wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", false), `[[[null,{"x":1}]]]`), "不应再发",
	}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
	var rpcError *RPCError
	if len(observation.calls) != 1 || summary.text != "第一段。\n\n第二段。" || finish.FinishReason != "unspecified" || !finish.FinishUnreadable ||
		finish.TrailingError != nil || finish.ProviderReason != "" || !errors.As(finish.CompletedTrailer, &rpcError) {
		t.Fatalf("读不出的结束原因之后流尾报错：调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
	}
	// 同样的情形发生在续写轮：读不出的结束原因如实结束，记结果 blocked（不是按 more=false 写完了的 recovered）
	upstream = &longUpstream{streams: []string{
		longStream(wrapW5Frame("第一段。"), wrapStop),
		regenStream(`[13,"internal error"]`, wrapFinalFrame("第二段。", false), `[[[null,{"x":1}]]]`), "不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	summary, finish = summarizeLong(observation.events), rescueFinish(observation.events)
	if result := rescueResult(observation.progress); len(observation.calls) != 2 || summary.text != "第一段。\n\n第二段。" ||
		finish.FinishReason != "unspecified" || !finish.FinishUnreadable || result.Result != "blocked" || result.Recovery != "blocked:more" {
		t.Fatalf("续写轮读不出的结束原因之后流尾报错：调用 %d 次，结束 = %+v，结果 = %+v", len(observation.calls), finish, result)
	}
	upstream = &longUpstream{streams: []string{
		longStream(longTextFrame("正文。", false), longFinishFrame(8, "", 10, 5, 15)),
		longStream(longTextFrame("续写。", false), longFinishFrame(1, "", 10, 5, 15)),
		"不应再发",
	}}
	request := wrapRequest(model.ID)
	request.Tools.ToolConfig.Mode = "none"
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if finish := rescueFinish(observation.events); len(observation.calls) != 2 || finish.FinishReason != "stop" || finish.TrailingError != nil {
		t.Fatalf("不包裹的 full- 被拦截也救: 调用 %d 次，结束 %+v", len(observation.calls), finish)
	}
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	upstream = &longUpstream{streams: []string{
		longStream(wrapFinalFrame("一。", true), ghost, wrapStop),
		longStream(ghost, wrapStop),
		longStream(longTextFrame("二。", false), longFinishFrame(3, "", 10, 5, 15)),
		longStream(longTextFrame("续写。", false), longFinishFrame(1, "", 10, 5, 15)),
		"不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	if finish := rescueFinish(observation.events); len(observation.calls) != 4 || finish.FinishReason != "stop" || finish.TrailingError != nil ||
		summarizeLong(observation.events).text != "一。二。续写。" {
		t.Fatalf("包裹降级之后被拦截也救：调用 %d 次，结束 %+v，正文 %s", len(observation.calls), finish, summarizeLong(observation.events).text)
	}
}

// wrapShapeFrame 为带一个 part 的流帧，role、usage、marker 为 content 带角色、帧带用量（frame[2]）、帧带生成标记（frame[4]）
func wrapShapeFrame(part string, role, usage, marker bool) string {
	content := `[[` + part + `]`
	if role {
		content += `,"model"`
	}
	content += `]`
	usageRaw, markerRaw := "null", "null"
	if usage {
		usageRaw = `[10,2,12]`
	}
	if marker {
		markerRaw = `["gen-1",1]`
	}
	return fmt.Sprintf(`[[[%s]],null,%s,null,%s]`, content, usageRaw, markerRaw)
}

// TestWrapPolicyFrame 安全必测第 3 条：包裹轮里本轮最后一个带内容的帧形态异常（前面全是 final 调用帧时也认得出）：不续写、不当作绕过去核对、
// 不换号，按第 21 行结束（max_tokens + policy_frame），之前还原的正文照样交出、策略提示帧里的普通正文不交出（只去掉那一帧，之前形态正常的绕过
// 正文照常交出，绕过字节数也不计那一帧）；之后跟 more=false、more=true 的 stop、other、流尾 429 都一样；第一轮还没得到可见正文（D=否）时不触发
// 交出前的同账号重发与重新生成
func TestWrapPolicyFrame(t *testing.T) {
	model, defaults := wrapModel()
	good := func(content string) string { return wrapShapeFrame(wrapFinalPart(content, true), true, true, true) }
	plain := func(text string, usage bool) string {
		return wrapShapeFrame(`[null,`+wrapJSON(text)+`]`, true, usage, true)
	}
	for _, test := range []struct {
		name   string
		first  string
		stream string
		text   string
		limit  int64
		bypass string
	}{
		{name: "最后一个 final 帧缺用量 + more=false", stream: longStream(good("一。"), good("二。"),
			wrapShapeFrame(wrapFinalPart("三。", false), true, false, true), wrapStop), text: "一。\n\n二。\n\n三。"},
		{name: "final 之后的正文帧缺用量 + stop", stream: longStream(good("一。"), good("二。"),
			wrapShapeFrame(`[null,"策略提示"]`, true, false, true), wrapStop), text: "一。\n\n二。"},
		{name: "more=true 的 stop", stream: longStream(good("一。"), wrapShapeFrame(wrapFinalPart("二。", true), false, true, true), wrapStop), text: "一。\n\n二。"},
		{name: "other", stream: longStream(good("一。"), wrapShapeFrame(wrapFinalPart("二。", true), true, true, false), longFinishFrame(5, "", 10, 5, 15)), text: "一。\n\n二。"},
		{name: "流尾 429", stream: regenStream(`[8,"Resource has been exhausted"]`, good("一。"), wrapShapeFrame(wrapFinalPart("二。", true), true, false, true)), text: "一。\n\n二。"},
		{name: "只有正文（绕过）", stream: longStream(plain("甲", true), plain("乙", false), wrapStop), text: "甲", bypass: "绕过=3 字节"},
		{name: "绕过正文多帧、策略提示帧带两段正文", stream: longStream(plain("甲", true), plain("乙", true),
			wrapShapeFrame(`[null,"丙"],[null,"丁"]`, true, false, true), wrapStop), text: "甲乙", bypass: "绕过=6 字节"},
		{name: "策略提示帧带思考与正文", stream: longStream(plain("甲", true), plain("乙", true),
			wrapShapeFrame(longPart("想", true)+","+longPart("丙", false), true, false, true), wrapStop), text: "甲乙", bypass: "绕过=6 字节"},
		{name: "续写轮绕过", first: longStream(wrapW5Frame("一。"), wrapStop), stream: longStream(plain("甲：前面正常的一段正文。", true),
			plain("乙", false), wrapStop), text: "一。\n\n甲：前面正常的一段正文。"},
		{name: "写到单轮上限（W3）", limit: 20000, stream: longStream(good("一。"), wrapShapeFrame(wrapFinalPart("二。", true), true, false, true),
			longFinishFrame(2, "", 10, 5, 15)), text: "一。\n\n二。"},
	} {
		t.Run(test.name, func(t *testing.T) {
			streams, calls := []string{test.stream, "不应再发"}, 1
			if test.first != "" {
				streams, calls = append([]string{test.first}, streams...), 2
			}
			upstream := &longUpstream{streams: streams}
			ctx, budget := regenerationTestBudget(context.Background())
			request := wrapRequest(model.ID)
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != calls || budget.Used() != 0 || summary.text != test.text || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != ProviderReasonPolicyFrame || len(summary.errs) != 0 {
				t.Fatalf("调用 %d 次、重新生成 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), budget.Used(), summary, finish)
			}
			if test.bypass != "" && !slices.ContainsFunc(observation.allLogs(), func(line string) bool {
				return strings.HasPrefix(line, "工具包裹 | 第 1 轮") && strings.Contains(line, test.bypass)
			}) {
				t.Fatalf("包裹日志应写 %s: %v", test.bypass, observation.allLogs())
			}
		})
	}
}

// TestWrapNotForOtherRequests 不带 full- 的请求（long- 与普通请求）在能包裹的模型上不包裹、不写任何“工具包裹”日志
func TestWrapNotForOtherRequests(t *testing.T) {
	model, defaults := wrapModel()
	for _, test := range []struct {
		name   string
		long   bool
		marker bool
	}{{name: "long-", long: true, marker: true}, {name: "普通请求"}} {
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("正文。", false), wrapStop)}}
		request := rescueRequest(model.ID)
		request.LongOutput = test.long
		observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if hasFinal(observation.calls[0].request) || observation.calls[0].request.endMarker != test.marker || observation.calls[0].request.System != "" {
			t.Fatalf("%s：不应包裹", test.name)
		}
		for _, line := range observation.allLogs() {
			if strings.HasPrefix(line, "工具包裹") {
				t.Fatalf("%s：不应写工具包裹日志: %s", test.name, line)
			}
		}
	}
}

// TestWrapOtherOutputStops 包裹轮里万一出现代码执行、搜索来源等其他输出：照现有逻辑交出，按“本轮有其他输出”停止续写（不再续写）
func TestWrapOtherOutputStops(t *testing.T) {
	model, defaults := wrapModel()
	code := `[null,null,null,null,null,null,null,[1,"print(1)"]]`
	upstream := &longUpstream{streams: []string{longStream(wrapFinalFrame("一。", true), wrapFrame(code), wrapStop), "不应再发"}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	executed := false
	for _, event := range observation.events {
		executed = executed || event.Kind == EventExecutableCode
	}
	if finish := rescueFinish(observation.events); len(observation.calls) != 1 || !executed || finish.FinishReason != "stop" || summarizeLong(observation.events).text != "一。" {
		t.Fatalf("调用 %d 次，代码执行 %v，结束 %+v", len(observation.calls), executed, finish)
	}
}

// TestWrapNoCheckAfterMalformed 本请求出现过 MALFORMED_RESPONSE（交出后续写过 1 轮）之后不发包裹核对（安全边界：交出后续写每请求最多 1 轮，与标记
// 核对相同）：续写轮仍未表态或仍是绕过时按 stop 结束，不再发送
func TestWrapNoCheckAfterMalformed(t *testing.T) {
	model, defaults := wrapModel()
	for _, test := range []struct {
		name   string
		second string
		flags  string
	}{
		{name: "未表态", second: longStream(wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("二。")), "")), wrapStop)},
		{name: "绕过", second: longStream(longTextFrame("二。", false), wrapStop), flags: ";bypass"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(wrapFinalFrame("一。", true), longFinishFrame(19, "", 10, 5, 15)), test.second, "不应再发",
			}}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			ends := roundEnds(observation.progress)
			if len(observation.calls) != 2 || summary.text != "一。\n\n二。" || finish.FinishReason != "stop" || len(ends) != 2 ||
				ends[1].Stop != wrapAfterMalformedStop {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v，进度 = %+v", len(observation.calls), summary, finish, ends)
			}
			if result := rescueResult(observation.progress); result.Recovery != "recovered:malformed_response"+test.flags {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

// TestWrapCompletedTrailer 包裹轮以完成帧 stop 结束、之后流尾报错（判定表第 15 行：错误挂在结束事件上，这一轮本身没有错误）：不在刚报错的账号上
// 续写或核对。W5（more=true）、stop 加幽灵调用（W8）、续写轮只有思考（W11）与空回复按 3.16 体面结束，W6、W7 按 stop 结束；流尾错误都随结束事件
// 交给生成服务（429 写冷却、401 复核照常处理），不丢
func TestWrapCompletedTrailer(t *testing.T) {
	model, defaults := wrapModel()
	quota := `[8,"Resource has been exhausted (e.g. check quota)."]`
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	undecided := wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("一。")), ""))
	moreTrue := longStream(wrapW5Frame("一。"), wrapStop)
	for _, test := range []struct {
		name             string
		streams          []string
		calls            int
		text             string
		finish, provider string
	}{
		{name: "W5 more=true", streams: []string{regenStream(quota, wrapFinalFrame("一。", true), wrapStop)}, calls: 1, text: "一。",
			finish: "max_tokens", provider: ProviderReasonInterrupted},
		{name: "W7 未表态", streams: []string{regenStream(quota, undecided, wrapStop)}, calls: 1, text: "一。", finish: "stop"},
		{name: "W6 绕过", streams: []string{regenStream(quota, longTextFrame("一。", false), wrapStop)}, calls: 1, text: "一。", finish: "stop"},
		{name: "W8 stop 加幽灵调用", streams: []string{regenStream(quota, wrapFinalFrame("一。", true), ghost, wrapStop)}, calls: 1, text: "一。",
			finish: "max_tokens", provider: "unexpected_tool_call"},
		{name: "W11 续写轮只有思考", streams: []string{moreTrue, regenStream(quota, longTextFrame("想一想", true), wrapStop)}, calls: 2, text: "一。",
			finish: "max_tokens", provider: ProviderReasonInterrupted},
		{name: "续写轮空回复", streams: []string{moreTrue, regenStream(quota, wrapStop)}, calls: 2, text: "一。",
			finish: "max_tokens", provider: ProviderReasonInterrupted},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			var rpcError *RPCError
			if len(observation.calls) != test.calls || summary.text != test.text || finish.FinishReason != test.finish ||
				finish.ProviderReason != test.provider || !errors.As(finish.CompletedTrailer, &rpcError) ||
				rpcError.StatusCode != http.StatusTooManyRequests || len(summary.errs) != 0 {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
		})
	}
}

// TestWrapToolFinishTrailer 包裹轮以工具类结束原因结束、之后流尾报错：错误可续写（流尾 5xx）时照 W8，回执加“没有其他工具”，第 2 次降级为不包裹
// 再续写 1 轮；不可续写（流尾 429）时不在同一账号上续写，按 3.16 体面结束，流尾错误随失败进度交给生成服务
func TestWrapToolFinishTrailer(t *testing.T) {
	model, defaults := wrapModel()
	internal := `[13,"internal error"]`
	upstream := &longUpstream{streams: []string{
		regenStream(internal, wrapFinalFrame("一。", true), longFinishFrame(10, "", 10, 5, 15)),
		regenStream(internal, wrapFinalFrame("二。", true), longFinishFrame(10, "", 10, 5, 15)),
		longStream(longTextFrame("三。", false), wrapStop),
		"不应再发",
	}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
	if len(observation.calls) != 3 || summary.text != "一。\n\n二。三。" || finish.FinishReason != "stop" {
		t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
	}
	second := observation.calls[1].request
	if receipts := wrapReceipts(t, second.Contents[len(second.Contents)-1]); receipts[len(receipts)-1] != receiptWith(wrapInstructionCut+" "+wrapInstructionTool) {
		t.Fatalf("第 1 次工具类中断之后的回执应带“没有其他工具”: %v", receipts)
	}
	if hasFinal(observation.calls[2].request) || observation.notes.count(wrapDegradedNote+"工具类中断第 2 次（malformed_function_call）") != 1 ||
		!strings.Contains(rescueResult(observation.progress).Recovery, "wrap_degraded") {
		t.Fatalf("第 2 次应降级为不包裹再续写 1 轮: %v", observation.allLogs())
	}
	quota := `[8,"Resource has been exhausted (e.g. check quota)."]`
	upstream = &longUpstream{streams: []string{regenStream(quota, wrapFinalFrame("一。", true), longFinishFrame(10, "", 10, 5, 15)), "不应再发"}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
	finish = rescueFinish(observation.events)
	failed := rescueFailed(observation.progress)
	var rpcError *RPCError
	if len(observation.calls) != 1 || finish.FinishReason != "max_tokens" || len(failed) != 1 || !errors.As(failed[0].Err, &rpcError) ||
		rpcError.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("流尾 429：调用 %d 次，结束 = %+v，失败进度 = %+v", len(observation.calls), finish, failed)
	}
}

// TestWrapThoughtOnlyAfterRescue 3.6.5 的 W11 在已有正文之后（S>0）：续写轮（W5、W4、W3 之后）一个有效调用、绕过的正文都没有，只有思考就结束时
// 不按 stop 交出半截回复：思考耗尽重发（每请求 1 次，占救援轮数），回到上一批的回执（历史与指令同上一轮），思考降到最低，输出上限照常
// （min(单轮上限, 总上限 − 已计入的输出)，只有思考的那一轮不计入）；以 other 结束、只有思考就写到单轮上限同样；再出现就按“没写完”结束。续写轮什么都没有（空 stop）同样不按 stop
// 结束，由“无进展”护栏体面结束（核对轮什么都没回见 TestWrapCheckRoundNothing）
func TestWrapThoughtOnlyAfterRescue(t *testing.T) {
	model, defaults := wrapModel()
	thought := longTextFrame("想一想", true)
	moreTrue := longStream(wrapW5Frame("一。"), wrapStop)
	done := longStream(wrapFinalFrame("二。", false), wrapStop)
	normal, cut := receiptWith(wrapInstructionNormal), receiptWith(wrapInstructionCut)
	for _, test := range []struct {
		name                                   string
		limit                                  int64
		streams                                []string
		calls                                  int
		text, finish, provider, recovery, stop string
		receipt                                string
		thirdLimit                             int64
	}{
		{name: "W5 之后只有思考 stop", streams: []string{moreTrue, longStream(thought, wrapStop), done}, calls: 3, text: "一。\n\n二。", finish: "stop",
			recovery: "recovered:more,thought_only", receipt: normal, thirdLimit: 8192 - 5},
		{name: "W5 之后只有思考 other", streams: []string{moreTrue, longStream(thought, longFinishFrame(5, "", 10, 5, 15)), done}, calls: 3,
			text: "一。\n\n二。", finish: "stop", recovery: "recovered:more,thought_only", receipt: normal, thirdLimit: 8192 - 5},
		{name: "W5 之后只有思考写到单轮上限", limit: 20000, streams: []string{moreTrue, longStream(thought, longFinishFrame(2, "", 10, 0, 8192, 8192)), done},
			calls: 3, text: "一。\n\n二。", finish: "stop", recovery: "recovered:more,thought_only", receipt: normal, thirdLimit: 8192},
		{name: "W4 断流之后只有思考 stop", streams: []string{longStream(wrapFinalFrame("一。", true)), longStream(thought, wrapStop), done}, calls: 3,
			text: "一。\n\n二。", finish: "stop", recovery: "recovered:interrupted,thought_only", receipt: cut},
		{name: "W3 延长轮之后只有思考 stop", limit: 20000, streams: []string{
			longStream(wrapFinalFrame("一。", true), longFinishFrame(2, "", 10, 5, 15)), longStream(thought, wrapStop), done,
		}, calls: 3, text: "一。\n\n二。", finish: "stop", recovery: "recovered:extend,thought_only", receipt: cut},
		{name: "思考耗尽重发之后又只有思考", streams: []string{moreTrue, longStream(thought, wrapStop), longStream(thought, wrapStop)}, calls: 3, text: "一。",
			finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:more,thought_only,thought_only;same_cause",
			stop: "思考耗尽重发已用过一次", receipt: normal},
		{name: "W5 之后空回复", streams: []string{moreTrue, longStream(wrapStop)}, calls: 2, text: "一。", finish: "max_tokens",
			provider: ProviderReasonInterrupted, recovery: "partial:more,more", stop: "无进展（救援轮没有新的正文）"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			request := wrapRequest(model.ID)
			request.Config.ReasoningEffort = "high"
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || finish.FinishReason != test.finish || finish.ProviderReason != test.provider {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			if result := rescueResult(observation.progress); result.Recovery != test.recovery || result.Stop != test.stop {
				t.Fatalf("结果 = %+v", result)
			}
			if test.receipt == "" {
				return
			}
			second, third := observation.calls[1].request, observation.calls[2].request
			receipts := wrapReceipts(t, third.Contents[len(third.Contents)-1])
			if !reflect.DeepEqual(third.Contents, second.Contents) || receipts[len(receipts)-1] != test.receipt || !hasFinal(third) ||
				third.Config.ReasoningEffort != "minimal" || third.toolHint != "" {
				t.Fatalf("思考耗尽重发应回到上一批的回执、思考降到最低: 回执 %v，思考 %q", receipts, third.Config.ReasoningEffort)
			}
			if test.thirdLimit > 0 && *third.Config.MaxOutputTokens != test.thirdLimit {
				t.Fatalf("思考耗尽重发的输出上限 = %d，期望 %d", *third.Config.MaxOutputTokens, test.thirdLimit)
			}
			if ends := roundEnds(observation.progress); len(ends) < 2 || ends[1].Mode != ContinuationRescueThought || ends[1].Prefill != ContinuationPrefillReceipt {
				t.Fatalf("进度 = %+v", ends)
			}
		})
	}
}

// TestWrapCheckRoundNothing 包裹核对轮什么都没回（只有思考或空回复）：以 stop、other、unspecified 结束或只有思考就写到单轮上限都一样——核对过了，
// 按 stop 结束、不再发送（每请求最多核对 1 次，所有者第 13 条）；不发思考耗尽重发或异常结束续写（重发会沿用核对指令，等于第二次核对）
func TestWrapCheckRoundNothing(t *testing.T) {
	model, defaults := wrapModel()
	thought := longTextFrame("想一想", true)
	undecided := longStream(wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("一。")), "")), wrapStop)
	for _, test := range []struct {
		name  string
		check string
		limit int64
	}{
		{name: "只有思考 stop", check: longStream(thought, wrapStop)},
		{name: "只有思考 other", check: longStream(thought, longFinishFrame(5, "", 10, 0, 10))},
		{name: "只有思考 unspecified", check: longStream(thought, longFinishFrame(0, "", 10, 0, 10))},
		{name: "只有思考写到单轮上限", limit: 20000, check: longStream(thought, longFinishFrame(2, "", 10, 0, 8192, 8192))},
		{name: "空回复 stop", check: longStream(wrapStop)},
		{name: "空回复 other", check: longStream(longFinishFrame(5, "", 10, 0, 10))},
		{name: "空回复 unspecified", check: longStream(longFinishFrame(0, "", 10, 0, 10))},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{undecided, test.check, longStream(wrapFinalFrame("", false), wrapStop), "不应再发"}}
			request := wrapRequest(model.ID)
			request.Config.ReasoningEffort = "high"
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != 2 || summary.text != "一。" || finish.FinishReason != "stop" || finish.ProviderReason != "" || len(summary.errs) != 0 {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			if result := rescueResult(observation.progress); result.Recovery != "recovered:marker" || result.Stop != wrapUndecidedStop {
				t.Fatalf("结果 = %+v", result)
			}
			checks := 0
			for _, call := range observation.calls {
				if contents := call.request.Contents; len(contents) > 0 && contents[len(contents)-1].Role == RoleTool {
					receipts := wrapReceipts(t, contents[len(contents)-1])
					if receipts[len(receipts)-1] == receiptWith(wrapInstructionCheck) {
						checks++
					}
				}
			}
			if checks != 1 {
				t.Fatalf("核对指令应只发 1 次，实际 %d 次", checks)
			}
		})
	}
}

// TestWrapMalformedGhostStreak 交出后以 MALFORMED_RESPONSE 结束、这一轮另有幽灵调用：中断记录的同因类别仍是 malformed_response（拦截、
// MALFORMED_RESPONSE 与策略提示帧没有“想调工具”的迹象），再次出现时写“同因连续=2”
func TestWrapMalformedGhostStreak(t *testing.T) {
	model, defaults := wrapModel()
	record := NewInterruptRecord("full,wrap,no_tools", nil)
	upstream := &longUpstream{streams: []string{
		longStream(wrapFinalFrame("一。", true), wrapFrame(wrapCallPart("lookup", wrapArgs(), "")), longFinishFrame(19, "", 10, 5, 15)),
		longStream(wrapFinalFrame("二。", true), longFinishFrame(19, "", 10, 5, 15)),
		"不应再发",
	}}
	observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, ContextWithInterruptRecord(context.Background(), record), wrapRequest(model.ID))
	if finish := rescueFinish(observation.events); len(observation.calls) != 2 || finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("调用 %d 次，结束 = %+v", len(observation.calls), finish)
	}
	if lines := interruptLines(observation.notes); len(lines) != 2 || strings.Contains(lines[0], "同因连续") || !strings.Contains(lines[1], "同因连续=2") {
		t.Fatalf("中断记录 = %v", lines)
	}
	if hint := observation.calls[1].request.toolHint; hint != "" {
		t.Fatalf("MALFORMED_RESPONSE 的续写轮不加说明: %q", hint)
	}
}

// TestWrapFailureErrorTrailer 失败方式 error（内部参数）下完成帧 stop 之后流尾报错的体面结束（W5、stop 加幽灵调用的 W8、续写轮只有思考的 W11、
// 续写轮空回复）：丢掉已写内容、交出 *AntiTruncationFailedError，流尾错误不丢——它就是这一轮的错误：Cause 为它（429 的 RPCError），失败进度带着它
// （full- 照流内错误处理账号状态：429 写冷却、401 复核，不只写日志），不在同一账号上再发
func TestWrapFailureErrorTrailer(t *testing.T) {
	model, defaults := wrapModel()
	quota := `[8,"Resource has been exhausted (e.g. check quota)."]`
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	moreTrue := longStream(wrapW5Frame("一。"), wrapStop)
	for _, test := range []struct {
		name    string
		streams []string
		calls   int
		reason  string
	}{
		{name: "W5 more=true", streams: []string{regenStream(quota, wrapFinalFrame("一。", true), wrapStop)}, calls: 1, reason: ProviderReasonInterrupted},
		{name: "W8 stop 加幽灵调用", streams: []string{regenStream(quota, wrapFinalFrame("一。", true), ghost, wrapStop)}, calls: 1, reason: "unexpected_tool_call"},
		{name: "W11 续写轮只有思考", streams: []string{moreTrue, regenStream(quota, longTextFrame("想一想", true), wrapStop)}, calls: 2,
			reason: ProviderReasonInterrupted},
		{name: "续写轮空回复", streams: []string{moreTrue, regenStream(quota, wrapStop)}, calls: 2, reason: ProviderReasonInterrupted},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			request := wrapRequest(model.ID)
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary := summarizeLong(observation.events)
			var failed *AntiTruncationFailedError
			var rpcError *RPCError
			if len(observation.calls) != test.calls || summary.text != "" || len(summary.finishes) != 0 || len(summary.errs) != 1 ||
				!errors.As(summary.errs[0], &failed) || failed.Reason != test.reason || !errors.As(failed.Cause, &rpcError) ||
				rpcError.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("调用 %d 次，汇总 = %+v，错误 = %+v", len(observation.calls), summary, failed)
			}
			progress := rescueFailed(observation.progress)
			rpcError = nil
			if len(progress) != 1 || progress[0].LogOnly || !errors.As(progress[0].Err, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests ||
				!strings.Contains(progress[0].Stop, "完成帧 stop 之后流尾报错") {
				t.Fatalf("失败进度 = %+v", progress)
			}
			if results := progressStages(observation.progress, ContinuationResult); len(results) != 1 || results[0].Result != "failed" ||
				!errors.As(results[0].Err, &rpcError) {
				t.Fatalf("结果 = %+v", results)
			}
		})
	}
}

// TestWrapLostSegmentRepeat 3.6.5 的 W3：包裹轮写到单轮上限、被切断的那段整段丢失（有正文 token 却没有还原出正文）时照常延长，但只放行连续 1 次：
// 上一次还原出正文以来已经整段丢失过一次、这一轮又是这样时不再延长（延长轮不受“无进展”护栏约束、不占救援轮数），按 3.16 体面结束（max_tokens +
// interrupted），不一轮接一轮地延长到输出总上限、按写满预算的 length 交出空回复；中间还原出过正文的不算连续
func TestWrapLostSegmentRepeat(t *testing.T) {
	model, defaults := wrapModel()
	cut := longStream(longFinishFrame(2, "", 10, 8192, 8202))
	cutAfter := func(content string) string {
		return longStream(wrapFinalFrame(content, true), longFinishFrame(2, "", 10, 8192, 8202))
	}
	for _, test := range []struct {
		name                             string
		streams                          []string
		calls                            int
		text, finish, provider, recovery string
		stop                             string
	}{
		{name: "第一轮起连续两轮整段丢失", streams: []string{cut, cut}, calls: 2, finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:extend", stop: wrapLostAgainStop},
		{name: "有正文之后连续两轮整段丢失", streams: []string{cutAfter("一。"), cut, cut}, calls: 3, text: "一。", finish: "max_tokens",
			provider: ProviderReasonInterrupted, recovery: "partial:extend,extend", stop: wrapLostAgainStop},
		{name: "整段丢失一次照常延长、还原出正文之后重新计", streams: []string{cut, cutAfter("一。"), cut, longStream(wrapFinalFrame("二。", false), wrapStop)},
			calls: 4, text: "一。\n\n二。", finish: "stop", recovery: "extended:extend,extend,extend"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			request := wrapRequest(model.ID)
			request.LongOutputDefaultTokens = 65536
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || finish.FinishReason != test.finish ||
				finish.ProviderReason != test.provider || len(summary.errs) != 0 {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			if result := rescueResult(observation.progress); result.Recovery != test.recovery || result.Stop != test.stop {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

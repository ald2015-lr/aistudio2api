package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// 抗截断第 2 步子步：工具相关的续写与“续写也不断中断”的缓解（docs/anti-truncation.md 3.10、3.14，第 5 节第 2 步测试 3 的工具说明部分、
// 14、15 与安全必测第 7、8 条）：工具说明只在规定情形出现、只有原文；同因重复就停；带函数声明与 Google 内置工具的请求也续写

// toolRescueModel 为单轮上限 8192、支持函数声明与各种 Google 内置工具的文本模型
func toolRescueModel() (Model, GenerationDefaults) {
	model, defaults := rescueModel()
	for _, capability := range []string{"function_declarations", "google_search", "code_execution", "browse"} {
		model.Capabilities[capability] = true
	}
	return model, defaults
}

// finishWithMessage 为带结束说明（候选 field 4）的完成帧
func finishWithMessage(code int, message string) string {
	quoted, _ := json.Marshal(message)
	return fmt.Sprintf(`[[[null,%d,null,%s]],null,[10,5,15]]`, code, quoted)
}

// codeFrame 为一段代码与它的执行结果（各一个 part）
func codeFrame() string {
	return `[[[[[[null,null,null,null,null,null,null,[1,"print(1)"]],[null,null,null,null,null,null,null,null,[1,"1"]]],"model"]]]]`
}

// bodyField 返回请求体根数组第 index 项（从 0 计）的写法，没有这一项时为 <absent>
func bodyField(call longCall, index int) string {
	if index >= len(call.body) {
		return "<absent>"
	}
	return fmt.Sprint(call.body[index])
}

// wireSystem 返回这次发送线格式里的系统指令写法（没有时为 <absent>）
func wireSystem(call longCall) string {
	if system := bodyField(call, 5); system != "<nil>" {
		return system
	}
	return "<absent>"
}

// hintedSystem 返回客户端没有系统指令、加了结束标记的 long- 请求线格式里的系统指令写法：标记规则之后接工具说明（hint 为空时只有标记规则）
func hintedSystem(hint string) string {
	return fmt.Sprint(encodeSystemInstruction(joinToolHints(endMarkerInstruction, hint)))
}

// markerSystem 为客户端没有系统指令、加了结束标记、没有工具说明的 long- 请求线格式里的系统指令写法
var markerSystem = hintedSystem("")

// TestToolHintFor 工具说明加不加（docs/anti-truncation.md 3.14.1 第 3、4 条）：没开工具时前两段（重新生成另接第二段），带了工具时只在调用了
// 没声明的工具时加第三段；明确拦截、读不出、MALFORMED_RESPONSE、策略提示帧、输入被拦截与第 16a 行之后一律不加，内容只有原文
func TestToolHintFor(t *testing.T) {
	plain := GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "写一篇文章"}}}}}
	askSearch := GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "请联网搜索一下今天的新闻"}}}}}
	declared := plain
	declared.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup"}}}
	online := plain
	online.Tools = Tools{Google: []string{"google_search"}}
	coding := plain
	coding.Tools = Tools{Google: []string{"code_execution"}}
	none := declared
	none.Tools.ToolConfig.Mode = "none"
	text := &generatedOutputParts{visible: []Part{{Text: "前半段"}}}
	call := func(name string) *generatedOutputParts {
		return &generatedOutputParts{visible: []Part{{Text: "前半段"}, {FunctionCall: &FunctionCall{Name: name}}}}
	}
	code := &generatedOutputParts{visible: []Part{{Text: "前半段"}, {ExecutableCode: &ExecutableCode{Code: "print(1)"}}}}
	finish := func(reason, message string) *Event {
		return &Event{Kind: EventFinish, FinishReason: reason, FinishMessage: message}
	}
	unavailable := toolUnavailableHint
	answer := toolUnavailableHint + "\n" + toolUnavailableAnswerHint
	for _, test := range []struct {
		name       string
		request    GenerateRequest
		finish     *Event
		output     *generatedOutputParts
		reasoning  bool
		unwritten  bool
		hint, sign string
	}{
		{name: "没开工具 unexpected_tool_call", request: plain, finish: finish("unexpected_tool_call", ""), output: text, hint: unavailable, sign: "unexpected_tool_call"},
		{name: "没开工具 malformed_function_call 重新生成", request: plain, finish: finish("malformed_function_call", ""), output: &generatedOutputParts{},
			unwritten: true, hint: answer, sign: "malformed_function_call"},
		{name: "结束说明里的调用", request: plain, finish: finish("other", "Malformed function call: print(default_api.google_search(query=\"x\"))"), output: text,
			hint: unavailable, sign: "结束说明里的调用 default_api.google_search"},
		{name: "幽灵调用", request: plain, finish: finish("stop", ""), output: call("google_search"), hint: unavailable, sign: "未声明的函数调用 google_search"},
		{name: "代码执行片段", request: plain, output: code, hint: unavailable, sign: "代码执行片段"},
		{name: "只有思考且要求联网", request: askSearch, finish: finish("max_tokens", ""), output: &generatedOutputParts{}, reasoning: true,
			hint: unavailable, sign: "只有思考（要求联网）"},
		{name: "空 STOP 且要求联网", request: askSearch, finish: finish("stop", ""), output: &generatedOutputParts{}, unwritten: true,
			hint: answer, sign: "空回复（要求联网）"},
		{name: "只有思考但没要求联网", request: plain, finish: finish("max_tokens", ""), output: &generatedOutputParts{}, reasoning: true},
		{name: "空 STOP 但没要求联网", request: plain, finish: finish("stop", ""), output: &generatedOutputParts{}},
		// 要求联网时“只有思考”“空 STOP”以外的情形不加：写过正文、空的 other、断流（只有思考之后断流也按断流处理，不算想调工具）
		{name: "要求联网但有正文的普通断流", request: askSearch, output: text, reasoning: true},
		{name: "要求联网、有正文与思考的 other", request: askSearch, finish: finish("other", ""), output: text, reasoning: true},
		{name: "要求联网的空 other", request: askSearch, finish: finish("other", ""), output: &generatedOutputParts{}},
		{name: "要求联网的空回复以断流结束", request: askSearch, output: &generatedOutputParts{}},
		{name: "要求联网只有思考之后断流", request: askSearch, output: &generatedOutputParts{}, reasoning: true},
		{name: "普通断流", request: plain, output: text},
		{name: "other 没有迹象", request: plain, finish: finish("other", ""), output: text},
		{name: "tool_choice=none 按没开工具", request: none, finish: finish("unexpected_tool_call", ""), output: text, hint: unavailable, sign: "unexpected_tool_call"},
		// 带了工具：调用声明过的函数却格式坏了不加；调用没声明的函数或没开的内置工具加第三段
		{name: "声明过的函数格式坏了", request: declared, finish: finish("malformed_function_call", "Malformed function call: print(default_api.lookup(id=))"), output: text},
		{name: "声明过的函数没有说明", request: declared, finish: finish("malformed_function_call", ""), output: text},
		{name: "调用没声明的函数", request: declared, finish: finish("malformed_function_call", "Malformed function call: print(default_api.google_search(q=1))"),
			output: text, hint: toolUndeclaredHint, sign: "结束说明里的调用 default_api.google_search（未声明）"},
		{name: "带工具 unexpected_tool_call", request: declared, finish: finish("unexpected_tool_call", ""), output: text, hint: toolUndeclaredHint, sign: "unexpected_tool_call"},
		{name: "带工具 unexpected_tool_call 调用声明过的函数", request: declared, finish: finish("unexpected_tool_call", "print(default_api.lookup(id=1))"), output: text},
		{name: "带工具的幽灵调用", request: declared, finish: finish("stop", ""), output: call("google_search"), hint: toolUndeclaredHint, sign: "未声明的函数调用 google_search"},
		{name: "带工具调用声明过的函数", request: declared, finish: finish("stop", ""), output: call("lookup")},
		{name: "-online 调用代码执行", request: online, output: code, hint: toolUndeclaredHint, sign: "没开的代码执行"},
		{name: "开了代码执行", request: coding, output: code},
		{name: "-online 调用搜索", request: online, finish: finish("malformed_function_call", "Malformed function call: print(google_search.search(queries=[\"x\"]))"), output: text},
		// 上游拦截之后也加说明（改为也救之后不再排除）；读不出、MALFORMED_RESPONSE、策略提示帧、输入被拦截与第 16a 行之后仍不加
		{name: "safety", request: plain, finish: finish("safety", "print(default_api.google_search(q=1))"), output: code,
			hint: unavailable, sign: "结束说明里的调用 default_api.google_search"},
		{name: "language", request: plain, finish: finish("language", ""), output: code, hint: unavailable, sign: "代码执行片段"},
		{name: "provider_20", request: plain, finish: finish("provider_20", ""), output: code, hint: unavailable, sign: "代码执行片段"},
		{name: "escalation", request: plain, finish: finish("escalation", ""), output: code, hint: unavailable, sign: "代码执行片段"},
		{name: "malformed_response", request: plain, finish: finish("malformed_response", ""), output: code},
		{name: "too_many_tool_calls", request: plain, finish: finish("too_many_tool_calls", ""), output: code},
		{name: "读不出", request: plain, finish: &Event{Kind: EventFinish, FinishReason: "unspecified", FinishUnreadable: true}, output: code},
		{name: "策略提示帧", request: plain, finish: &Event{Kind: EventFinish, FinishReason: "max_tokens", ProviderReason: ProviderReasonPolicyFrame}, output: code},
		{name: "输入被拦截", request: plain, finish: &Event{Kind: EventFinish, FinishReason: "prompt_other", PromptBlocked: true}, output: code},
	} {
		t.Run(test.name, func(t *testing.T) {
			hint, sign := toolHintFor(test.request, test.finish, test.output, test.reasoning, test.unwritten)
			if hint != test.hint || sign != test.sign {
				t.Fatalf("说明=%q 迹象=%q，期望 %q / %q", hint, sign, test.hint, test.sign)
			}
		})
	}
	// 说明原文（3.14.1）：中英双语，各段只陈述工具能不能用
	if toolUnavailableHint != "Tool availability: no tools are available in this conversation — you cannot search the web, open links, run code or call any function. Do not attempt or write out any tool call; keep writing in plain text using only what you already know.\n工具说明：本次对话没有任何可用工具——不能联网搜索、不能打开链接、不能运行代码、不能调用任何函数。不要尝试或写出任何工具调用，只用你已经知道的内容，直接以文字往下写。" ||
		toolUnavailableAnswerHint != "Answer directly in plain text; if up-to-date information would be needed, say briefly that you cannot search right now.\n请直接用文字回答；如果需要最新信息，简短说明现在无法联网搜索。" ||
		toolUndeclaredHint != "Only the tools declared in this request may be used; do not call or write out any other tool.\n只能使用本次请求里声明的工具，不要调用或写出其他任何工具。" {
		t.Fatal("工具说明原文与方案 3.14.1 不同")
	}
	if toolHintKind(answer) != "无可用工具" || toolHintKind(toolUndeclaredHint) != "只能用声明的工具" || toolHintKind("") != "" {
		t.Fatal("工具说明的类型不对")
	}
}

// TestToolHintRescueRounds 救援轮的工具说明：这一轮表现出想调工具时，下一轮的系统指令末尾带说明原文（只在线格式里，请求的 System 不变），
// 其他情形不加；MALFORMED_RESPONSE 之后的续写轮即使有迹象也不加、与普通续写轮逐字节相同；明确拦截不发下一轮；第一轮永远不加
func TestToolHintRescueRounds(t *testing.T) {
	model, defaults := toolRescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	written := longTextFrame("前半段正文", false)
	withTools := func(tools Tools) func(*GenerateRequest) {
		return func(request *GenerateRequest) { request.Tools = tools }
	}
	lookup := Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	askSearch := func(request *GenerateRequest) {
		request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "请联网搜索一下今天的新闻"}}}}
	}
	for _, test := range []struct {
		name    string
		first   string
		prepare func(*GenerateRequest)
		calls   int
		// system 为第 2 次发送线格式里的系统指令（<nil> 为没有）
		system   string
		recovery string
		info     string
	}{
		{name: "unexpected_tool_call", first: longStream(written, longFinishFrame(12, "", 10, 5, 15)), calls: 2,
			system: hintedSystem(toolUnavailableHint), recovery: "recovered:malformed;hint", info: "抗截断 | 已加工具说明 | 原因=上一次 unexpected_tool_call | 类型=无可用工具"},
		{name: "other 的结束说明里有调用", first: longStream(written, finishWithMessage(5, "print(default_api.google_search(query=\"news\"))")), calls: 2,
			system: hintedSystem(toolUnavailableHint), recovery: "recovered:other;hint",
			info: "抗截断 | 已加工具说明 | 原因=上一次 结束说明里的调用 default_api.google_search | 类型=无可用工具"},
		{name: "代码执行之后断流", first: longStream(written, codeFrame()), calls: 2,
			system: hintedSystem(toolUnavailableHint), recovery: "recovered:interrupted;hint", info: "原因=上一次 代码执行片段"},
		{name: "普通断流", first: longStream(written), calls: 2, system: markerSystem, recovery: "recovered:interrupted"},
		{name: "other 没有迹象", first: longStream(written, longFinishFrame(5, "", 10, 5, 15)), calls: 2, system: markerSystem, recovery: "recovered:other"},
		// 没开工具又要求联网、只交出了思考就断流（没有完成帧）：按断流原样重发（不降思考），不算想调工具，不加说明
		{name: "要求联网只交出思考后断流", first: longStream(longTextFrame("想一想", true)), prepare: askSearch, calls: 2,
			system: markerSystem, recovery: "recovered:interrupted"},
		// MALFORMED_RESPONSE 之后：这一轮有代码执行片段，续写轮仍不加任何说明
		{name: "代码执行之后 malformed_response", first: longStream(written, codeFrame(), longFinishFrame(19, "", 10, 5, 15)), calls: 2,
			system: markerSystem, recovery: "recovered:malformed_response"},
		// 上游拦截改为也救：发下一轮，有代码执行迹象时加工具说明
		{name: "代码执行之后 safety", first: longStream(written, codeFrame(), longFinishFrame(3, "", 10, 5, 15)), calls: 2,
			system: hintedSystem(toolUnavailableHint), recovery: "recovered:safety;hint", info: "原因=上一次 代码执行片段"},
		{name: "代码执行之后 language", first: longStream(written, codeFrame(), namedFinishFrame("LANGUAGE")), calls: 2,
			system: hintedSystem(toolUnavailableHint), recovery: "recovered:language;hint", info: "原因=上一次 代码执行片段"},
		// 带了工具：调用声明过的函数却格式坏了不加；调用没声明的函数加第三段
		{name: "声明过的函数格式坏了", first: longStream(written, finishWithMessage(10, "print(default_api.lookup(id=))")), prepare: withTools(lookup),
			calls: 2, system: markerSystem, recovery: "recovered:malformed"},
		{name: "调用没声明的函数", first: longStream(written, finishWithMessage(10, "print(default_api.google_search(q=1))")), prepare: withTools(lookup),
			calls: 2, system: hintedSystem(toolUndeclaredHint), recovery: "recovered:malformed;hint", info: "类型=只能用声明的工具"},
		{name: "tool_choice=none 按没开工具", first: longStream(written, longFinishFrame(12, "", 10, 5, 15)),
			prepare: withTools(Tools{Functions: lookup.Functions, ToolConfig: ToolConfig{Mode: "none"}}),
			calls:   2, system: hintedSystem(toolUnavailableHint), recovery: "recovered:malformed;hint"},
		{name: "-online 调用代码执行", first: longStream(written, codeFrame()), prepare: withTools(Tools{Google: []string{"google_search"}}),
			calls: 2, system: hintedSystem(toolUndeclaredHint), recovery: "recovered:interrupted;hint"},
		{name: "开了代码执行", first: longStream(written, codeFrame()), prepare: withTools(Tools{Google: []string{"code_execution"}}),
			calls: 2, system: markerSystem, recovery: "recovered:interrupted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, stop}}
			request := rescueRequest(model.ID)
			if test.prepare != nil {
				test.prepare(&request)
			}
			infos := &infoRecorder{}
			_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), request)
			if len(calls) != test.calls {
				t.Fatalf("调用 %d 次，期望 %d", len(calls), test.calls)
			}
			if system := wireSystem(calls[0]); system != markerSystem {
				t.Fatalf("第一轮永远不加工具说明（只有结束标记规则）: %s", system)
			}
			if test.calls < 2 {
				return
			}
			if system := wireSystem(calls[1]); system != test.system || calls[1].request.System != "" {
				t.Fatalf("第 2 次发送的系统指令 = %s（System=%q），期望 %s", system, calls[1].request.System, test.system)
			}
			if result := rescueResult(progress); result.Recovery != test.recovery {
				t.Fatalf("结果 = %+v，期望 %s", result, test.recovery)
			}
			// 每次加说明写一行（不加时没有）
			lines := infos.matching("已加工具说明")
			want := 0
			if test.system != markerSystem {
				want = 1
			}
			if len(lines) != want || want > 0 && !strings.Contains(lines[0], test.info) {
				t.Fatalf("工具说明日志 = %q，期望 %d 行、含 %q", lines, want, test.info)
			}
		})
	}
}

// TestToolHintMalformedRoundUnchanged 安全必测第 5、8 条：MALFORMED_RESPONSE 的续写轮请求与同一请求的普通断点续写轮逐字节相同（不加工具说明），
// 即使上一轮有代码执行片段这类想调工具的迹象
func TestToolHintMalformedRoundUnchanged(t *testing.T) {
	model, defaults := toolRescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	first := usageTextFrame("前半段正文", 10, 5)
	malformed := &longUpstream{streams: []string{longStream(first, codeFrame(), longFinishFrame(19, "", 10, 5, 15)), stop}}
	_, malformedCalls, _ := rescueRunRequest(t, longClient(t, malformed, model, defaults), malformed, context.Background(), rescueRequest(model.ID))
	plainBreak := &longUpstream{streams: []string{longStream(first, codeFrame()), stop}}
	_, breakCalls, _ := rescueRunRequest(t, longClient(t, plainBreak, model, defaults), plainBreak, context.Background(), rescueRequest(model.ID))
	if len(malformedCalls) != 2 || len(breakCalls) != 2 {
		t.Fatalf("调用 %d / %d 次", len(malformedCalls), len(breakCalls))
	}
	// 断点续写轮有代码执行迹象（没开工具）会加说明；MALFORMED_RESPONSE 的续写轮不加，除系统指令外两者逐字节相同
	if wireSystem(malformedCalls[1]) != markerSystem || wireSystem(breakCalls[1]) != hintedSystem(toolUnavailableHint) {
		t.Fatalf("系统指令：malformed=%s 断流=%s", wireSystem(malformedCalls[1]), wireSystem(breakCalls[1]))
	}
	withoutSystem := func(call longCall) string {
		body := slices.Clone(call.body)
		if len(body) > 5 {
			body[5] = nil
		}
		return fmt.Sprint(body)
	}
	if withoutSystem(malformedCalls[1]) != withoutSystem(breakCalls[1]) {
		t.Fatalf("MALFORMED_RESPONSE 续写轮的其余字段应与断点续写轮相同:\n%v\n%v", malformedCalls[1].body, breakCalls[1].body)
	}
}

// TestToolHintThoughtResend 思考耗尽重发（3.8.4）：请求没开工具又要求联网、只有思考就以 STOP 结束时，重发的系统指令末尾带前两段工具说明
// （重发不带模型轮与提示，正文还没写，与交出前的重新生成同一形态）：思考已交出（D=是，第 3 行，续写循环发重发）与没交出（D=否，隐藏思维链，
// 第 4 行，Generate 重新生成）两条路径加的说明相同；没要求联网时不带
func TestToolHintThoughtResend(t *testing.T) {
	model, defaults := toolRescueModel()
	answer := hintedSystem(toolUnavailableHint + "\n" + toolUnavailableAnswerHint)
	for _, test := range []struct {
		prompt string
		hidden bool
		system string
		// record 为中断记录（第 2 段：r 为续写循环的重发，g 为 Generate 的重新生成）
		record string
	}{
		{prompt: "请联网搜索一下今天的新闻", system: answer, record: "1.f=stop,d,v0,t9;2.r=stop,d,v14,t0,hint"},
		{prompt: "请联网搜索一下今天的新闻", hidden: true, system: answer, record: "1.f=stop,v0,t9;2.g=stop,d,v14,t0,hint"},
		{prompt: "写一篇文章", system: markerSystem, record: "1.f=stop,d,v0,t9;2.r=stop,d,v14,t0"},
	} {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("想一想", true), longFinishFrame(1, "", 10, 0, 410, 400)),
			longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		ctx, record, _ := recordContext(ContextWithRegenerationBudget(context.Background(), NewRegenerationBudget()), "no_tools")
		request := rescueRequest(model.ID)
		request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: test.prompt}}}}
		if test.hidden {
			request.Config.HideThinking = true
			request.Config.ReasoningEffort = "high"
		}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
		if len(calls) != 2 || wireSystem(calls[1]) != test.system || !reflect.DeepEqual(calls[1].request.Contents, request.Contents) {
			t.Fatalf("%s（隐藏思维链=%v）：调用=%d 系统指令=%s 对话=%+v", test.prompt, test.hidden, len(calls), wireSystem(calls[1]), calls[len(calls)-1].request.Contents)
		}
		if summary := summarizeLong(events); summary.text != "正文" {
			t.Fatalf("%s（隐藏思维链=%v）：汇总 = %+v", test.prompt, test.hidden, summary)
		}
		if text := record.String(); text != test.record {
			t.Fatalf("%s（隐藏思维链=%v）：中断记录 = %q，期望 %q", test.prompt, test.hidden, text, test.record)
		}
		if result := rescueResult(progress); !test.hidden && !strings.HasPrefix(result.Recovery, "recovered:thought_only") {
			t.Fatalf("%s：结果 = %+v", test.prompt, result)
		}
	}
}

// TestToolHintRegeneration 交出前的重新生成（判定表第 6 行、3.14.1、3.14.2）：范围内工具类原因第 1 次重新生成加工具说明（前两段，输入已经变了，
// 没有随机后缀也重新生成，有就照样换）；加了说明的这次仍是工具类原因（迹象或结束原因）就不发第 2 次；MALFORMED_RESPONSE 的重新生成不加、加过说明之后再因它
// 重新生成时去掉；流中断原样重发保留当次的说明；范围外照旧（2 次，只换随机后缀，没有说明）
func TestToolHintRegeneration(t *testing.T) {
	model, defaults := toolRescueModel()
	stop := longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))
	unexpected := longStream(longFinishFrame(12, "", 10, 0, 10))
	malformedCall := longStream(finishWithMessage(10, "Malformed function call: print(default_api.google_search(query=x))"))
	malformedResponse := longStream(longFinishFrame(19, "", 10, 0, 10))
	answer := hintedSystem(toolUnavailableHint + "\n" + toolUnavailableAnswerHint)
	withLookup := func(request *GenerateRequest) {
		request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	}
	for _, test := range []struct {
		name    string
		streams []string
		long    bool
		variant bool
		prepare func(*GenerateRequest)
		// systems 为各次发送线格式里的系统指令；finish 为交给下游的结束原因；notes 为期望出现的请求说明片段
		systems []string
		finish  string
		notes   []string
	}{
		{name: "没有随机后缀也加说明重新生成", streams: []string{unexpected, stop}, long: true,
			systems: []string{markerSystem, answer}, finish: "stop",
			notes: []string{"同账号重新生成 | 第 1/2 次 | 结束原因=unexpected_tool_call | 本次耗时=", "输入=已加工具说明"}},
		{name: "加了说明仍是工具类不发第 2 次", streams: []string{malformedCall, unexpected, stop}, long: true, variant: true,
			systems: []string{markerSystem, answer}, finish: "unexpected_tool_call",
			notes: []string{"输入=已换随机后缀，已加工具说明", "已加工具说明重新生成后仍是 unexpected_tool_call，同因重复，不再重新生成"}},
		{name: "范围外照旧", streams: []string{unexpected, unexpected, stop}, long: false, variant: true,
			systems: []string{"<absent>", "<absent>", "<absent>"}, finish: "stop", notes: []string{"输入=已换随机后缀"}},
		{name: "malformed_response 不加", streams: []string{malformedResponse, stop}, long: true, variant: true,
			systems: []string{markerSystem, markerSystem}, finish: "stop", notes: []string{"结束原因=malformed_response"}},
		{name: "加过说明之后因 malformed_response 重新生成时去掉", streams: []string{unexpected, malformedResponse, stop}, long: true, variant: true,
			systems: []string{markerSystem, answer, markerSystem}, finish: "stop"},
		{name: "流中断原样重发保留说明", streams: []string{unexpected, longStream(), stop}, long: true, variant: true,
			systems: []string{markerSystem, answer, answer}, finish: "stop", notes: []string{"结束原因=unexpected_tool_call", "流中断"}},
		{name: "要求联网的空回复", streams: []string{longStream(longFinishFrame(1, "", 10, 0, 10)), stop}, long: true,
			prepare: func(request *GenerateRequest) {
				request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "帮我上网查一下"}}}}
			},
			systems: []string{markerSystem, answer}, finish: "stop", notes: []string{"结束原因=空回复（stop 且没有任何输出）", "输入=已加工具说明"}},
		{name: "要求联网的只有思考（隐藏思维链）", streams: []string{longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 410, 400)), stop}, long: true,
			prepare: func(request *GenerateRequest) {
				request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "search the web for it"}}}}
				request.Config.HideThinking = true
				request.Config.ReasoningEffort = "high"
			},
			systems: []string{markerSystem, answer}, finish: "stop", notes: []string{"输入=思考降到最低，已加工具说明"}},
		{name: "声明过的函数格式坏了没有随机后缀不重新生成", streams: []string{longStream(finishWithMessage(10, "print(default_api.lookup(id=))")), stop}, long: true,
			prepare: withLookup, systems: []string{markerSystem}, finish: "malformed_function_call", notes: []string{regenerationNoVariantNote}},
		// 带了工具：第 1 次以 unexpected_tool_call 结束（结束说明里没有名字）加第三段说明；加了说明的这次以调用声明过的函数却格式坏了结束，
		// 不再有加说明的迹象，但结束原因仍是工具类：不发第 2 次（判定表第 6 行按结束原因判断）
		{name: "带工具时加了说明仍是工具类原因不发第 2 次", streams: []string{unexpected, longStream(finishWithMessage(10, "Malformed function call: print(default_api.lookup(id=))")), stop},
			long: true, variant: true, prepare: withLookup, systems: []string{markerSystem, hintedSystem(toolUndeclaredHint)}, finish: "malformed_function_call",
			notes: []string{"输入=已换随机后缀，已加工具说明", "已加工具说明重新生成后仍是 malformed_function_call，同因重复，不再重新生成"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			notes, infos := &noteRecorder{}, &infoRecorder{}
			ctx := ContextWithRegenerationBudget(infos.context(notes.context(context.Background())), NewRegenerationBudget())
			if test.variant {
				ctx = variantContext(ctx)
			}
			request := rescueRequest(model.ID)
			request.LongOutput = test.long
			if test.prepare != nil {
				test.prepare(&request)
			}
			events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			var systems []string
			for _, call := range calls {
				systems = append(systems, wireSystem(call))
				if call.request.System != request.System {
					t.Fatalf("工具说明不应改请求的 System: %q", call.request.System)
				}
			}
			summary := summarizeLong(events)
			if !slices.Equal(systems, test.systems) || len(summary.finishes) != 1 || summary.finishes[0] != test.finish {
				t.Fatalf("各次系统指令 = %q 结束 = %v，期望 %q / %s", systems, summary.finishes, test.systems, test.finish)
			}
			for _, note := range test.notes {
				if notes.count(note) == 0 {
					t.Fatalf("请求说明里没有 %q: %q", note, notes.notes)
				}
			}
			hinted := 0
			for _, system := range test.systems {
				if system != markerSystem && system != "<absent>" {
					hinted++
				}
			}
			if !test.long {
				hinted = 0
			}
			// 每次加了说明的重新生成写一行（流中断原样重发保留说明但不重新决定，不另写）
			if lines := infos.matching("抗截断 | 已加工具说明 | 原因=上一次 "); len(lines) > hinted || hinted > 0 && len(lines) == 0 {
				t.Fatalf("工具说明日志 = %q", lines)
			}
		})
	}
}

// TestToolHintAfterRegeneration 加了工具说明的重新生成交出正文之后：之后的救援轮按上一轮重新决定（没有新的迹象就不带说明，不沿用第一轮的），
// 账本 recovery 带标志 hint（交出前加过说明）
func TestToolHintAfterRegeneration(t *testing.T) {
	model, defaults := toolRescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longFinishFrame(12, "", 10, 0, 10)),
		longStream(longTextFrame("前半段正文", false)),
		longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	ctx := ContextWithRegenerationBudget(context.Background(), NewRegenerationBudget())
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 3 || summary.text != "前半段正文写完了。" {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
	answer := hintedSystem(toolUnavailableHint + "\n" + toolUnavailableAnswerHint)
	if systems := []string{wireSystem(calls[0]), wireSystem(calls[1]), wireSystem(calls[2])}; !slices.Equal(systems, []string{markerSystem, answer, markerSystem}) {
		t.Fatalf("各次系统指令 = %q，期望只有重新生成那次带说明", systems)
	}
	// 被放弃的第一次发送另报告一个空结果，取最后一个
	var result ContinuationProgress
	for _, item := range progress {
		if item.Stage == ContinuationResult {
			result = item
		}
	}
	if result.Recovery != "recovered:interrupted;hint" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestToolHintInterruptRecord 中断记录（3.17 第 13 条）：加了工具说明的那次发送带标志 hint，“中断记录”日志行带“说明=无可用工具”，同一类原因
// 连续出现 2 次起带“同因连续=N”（交出前的重新生成与交出后的救援轮都算，中间夹着别的原因从头计），下一步写“停止（同因重复，已加工具说明）”；
// 救援轮那一段按实际发出的请求记（带说明时有 hint）；范围外的请求两项都不写
func TestToolHintInterruptRecord(t *testing.T) {
	model, defaults := toolRescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name    string
		streams []string
		long    bool
		// prompt 不为空时取代默认的用户消息；extend 为能延长的计划（总上限 20000 大于单轮上限 8192）
		prompt string
		extend bool
		record string
		// lines 为各条“中断记录”日志行里期望出现的片段（同一行的多个片段用 \x00 分隔），absent 为各行都不应出现的片段
		lines  []string
		absent []string
	}{
		{name: "交出前重新生成", long: true, streams: []string{
			longStream(longFinishFrame(12, "", 10, 0, 10)), longStream(longFinishFrame(10, "", 10, 0, 10)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}, record: "1.f=unexpected_tool_call,v0,t0;2.g=malformed_function_call,v0,t0,hint",
			lines: []string{
				"| 工具调用片段=无 | 函数调用 Part=0 | 帧形态=无 |\x00下一步=同账号重新生成（输入=已加工具说明）",
				"| 函数调用 Part=0 | 说明=无可用工具 | 同因连续=2 | 帧形态=无 |\x00下一步=停止（同因重复，已加工具说明）",
			}},
		{name: "交出后的救援轮", long: true, streams: []string{
			longStream(longTextFrame("前半段正文", false), longFinishFrame(12, "", 10, 5, 15)),
			longStream(longTextFrame("救援轮写的正文", false), longFinishFrame(10, "", 10, 5, 15)), stop,
		}, record: "1.f=unexpected_tool_call,d,v15,t0;2.r=malformed_function_call,d,v21,t0,hint",
			lines: []string{
				"| 函数调用 Part=0 | 帧形态=正常 |\x00下一步=异常结束续写第 2 轮",
				"| 阶段=救援轮 | 原因=malformed_function_call(10) |\x00| 说明=无可用工具 | 同因连续=2 |\x00下一步=结束（按 max_tokens 返回已写内容）",
			}},
		{name: "中间夹着别的原因从头计", long: true, streams: []string{
			longStream(longTextFrame("前半段正文", false), longFinishFrame(12, "", 10, 5, 15)),
			longStream(longTextFrame("救援轮写的正文", false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame("又写了一段正文", false), longFinishFrame(10, "", 10, 5, 15)),
		}, record: "1.f=unexpected_tool_call,d,v15,t0;2.r=other,d,v21,t0,hint;3.r=malformed_function_call,d,v21,t0",
			lines:  []string{"下一步=异常结束续写第 2 轮", "下一步=异常结束续写第 3 轮", "下一步=结束（按 max_tokens 返回已写内容）"},
			absent: []string{"同因连续="}},
		{name: "同一类断流", long: true, streams: []string{
			longStream(longTextFrame("前半段正文", false)), longStream(longTextFrame("救援轮写的正文", false)), stop,
		}, record: "1.f=no_finish_frame,d,v15,t0;2.r=no_finish_frame,d,v21,t0",
			lines: []string{"| 原因=流结束前没有完成帧 |\x00下一步=断点续写第 2 轮", "| 函数调用 Part=0 | 同因连续=2 | 帧形态=正常 |\x00下一步=结束（按 max_tokens 返回已写内容）"}},
		// 两次同一类断流之间夹着写到单轮上限（延长轮）：从头计
		{name: "中间夹着延长轮从头计", long: true, extend: true, streams: []string{
			longStream(longTextFrame("前半段正文", false)), longStream(longTextFrame("救援轮写的正文", false), longFinishFrame(2, "", 10, 3000, 3010)),
			longStream(longTextFrame("延长轮写的正文", false)), stop,
		}, record: "1.f=no_finish_frame,d,v15,t0;2.r=max_tokens,d,v21,t0;3.e=no_finish_frame,d,v21,t0;4.r=stop,d,v20,t0",
			lines: []string{"下一步=断点续写第 2 轮", "下一步=断点续写第 4 轮"}, absent: []string{"同因连续="}},
		// 结束原因不是工具类、但有想调工具的迹象而加了说明的，按工具类计：没开工具又要求联网的空回复（交出前）、代码执行片段之后断流（交出后）
		{name: "要求联网的空回复按工具类计", long: true, prompt: "请联网搜索一下今天的新闻", streams: []string{
			longStream(longFinishFrame(1, "", 10, 0, 10)), longStream(longFinishFrame(12, "", 10, 0, 10)), stop,
		}, record: "1.f=stop,v0,t0;2.g=unexpected_tool_call,v0,t0,hint",
			lines: []string{"| 原因=stop(1) |\x00下一步=同账号重新生成（输入=已加工具说明）", "| 说明=无可用工具 | 同因连续=2 |\x00下一步=停止（同因重复，已加工具说明）"}},
		{name: "代码执行片段之后断流按工具类计", long: true, streams: []string{
			longStream(longTextFrame("前半段正文", false), codeFrame()), longStream(longTextFrame("救援轮写的正文", false), longFinishFrame(12, "", 10, 5, 15)), stop,
		}, record: "1.f=no_finish_frame,d,v15,t0,code;2.r=unexpected_tool_call,d,v21,t0,hint;3.r=stop,d,v20,t0,hint",
			lines: []string{"下一步=断点续写第 2 轮", "| 说明=无可用工具 | 同因连续=2 |\x00下一步=异常结束续写第 3 轮"}},
		// 思考已交出、要求联网的只有思考连续两次：第 2 段之后思考耗尽重发已用过（同因护栏拦下），不再发带说明的一次，类别照样按这一段本身的
		// 迹象算工具类（与没交出思考时交出前的重新生成一致）
		{name: "要求联网的只有思考连续两次按工具类计", long: true, prompt: "请联网搜索一下今天的新闻", streams: []string{
			longStream(longTextFrame("想一想", true), longFinishFrame(1, "", 10, 0, 410, 400)),
			longStream(longTextFrame("再想想", true), longFinishFrame(1, "", 10, 0, 410, 400)), stop,
		}, record: "1.f=stop,d,v0,t9;2.r=stop,d,v0,t9,hint",
			lines: []string{"下一步=思考耗尽重发第 2 轮", "| 说明=无可用工具 | 同因连续=2 |\x00下一步=结束（按 max_tokens 返回已写内容）"}},
		{name: "范围外不写", long: false, streams: []string{
			longStream(longFinishFrame(12, "", 10, 0, 10)), longStream(longFinishFrame(10, "", 10, 0, 10)), stop,
		}, record: "1.f=unexpected_tool_call,v0,t0;2.g=malformed_function_call,v0,t0;3.g=stop,d,v12,t0",
			lines: []string{"下一步=同账号重新生成（输入=已换随机后缀）", "下一步=同账号重新生成（输入=已换随机后缀）"}, absent: []string{"说明=", "同因连续="}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			notes := &noteRecorder{}
			ctx, record, _ := recordContext(notes.context(context.Background()), "no_tools")
			if !test.long {
				ctx = variantContext(ctx)
			}
			request := rescueRequest(model.ID)
			if test.extend {
				request = longRequest(model.ID, true)
				request.LongOutputDefaultTokens = 20000
			}
			request.LongOutput = test.long
			if test.prompt != "" {
				request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: test.prompt}}}}
			}
			rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			if text := record.String(); text != test.record {
				t.Fatalf("中断记录 = %q，期望 %q", text, test.record)
			}
			lines := interruptLines(notes)
			if len(lines) != len(test.lines) {
				t.Fatalf("中断记录日志 = %q", lines)
			}
			for index, want := range test.lines {
				for _, part := range strings.Split(want, "\x00") {
					if !strings.Contains(lines[index], part) {
						t.Fatalf("第 %d 行 %q 里没有 %q", index+1, lines[index], part)
					}
				}
				for _, part := range test.absent {
					if strings.Contains(lines[index], part) {
						t.Fatalf("第 %d 行 %q 不应有 %q", index+1, lines[index], part)
					}
				}
			}
			if strings.Contains(lines[0], "说明=") || strings.Contains(lines[0], "同因连续=") {
				t.Fatalf("第一次发送没有说明、也不会连续: %q", lines[0])
			}
		})
	}
}

// TestAskSearchWithoutToolsInfo 3.14.3：抗截断范围内、没开任何工具、提示里要求联网搜索的请求写一行说明（只写类别，不写命中的文字），每请求最多
// 一行（换号的各次尝试共用同因护栏状态）；范围外、开了工具或没要求联网时不写
func TestAskSearchWithoutToolsInfo(t *testing.T) {
	model, defaults := toolRescueModel()
	const prompt = "请联网搜索一下最新消息"
	for _, test := range []struct {
		name     string
		long     bool
		prompt   string
		tools    Tools
		lines    int
		attempts int
	}{
		{name: "范围内", long: true, prompt: prompt, lines: 1, attempts: 2},
		{name: "范围外", long: false, prompt: prompt, attempts: 1},
		{name: "开了搜索", long: true, prompt: prompt, tools: Tools{Google: []string{"google_search"}}, attempts: 1},
		{name: "开了函数", long: true, prompt: prompt, tools: Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}, attempts: 1},
		{name: "没要求联网", long: true, prompt: "写一篇文章", attempts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			infos := &infoRecorder{}
			ctx := ContextWithSameCauseGuard(infos.context(context.Background()), NewSameCauseGuard())
			for range test.attempts {
				upstream := &longUpstream{streams: []string{longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))}}
				request := rescueRequest(model.ID)
				request.LongOutput = test.long
				request.Tools = test.tools
				request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: test.prompt}}}}
				rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			}
			lines := infos.matching("提示里要求联网搜索")
			if len(lines) != test.lines {
				t.Fatalf("说明 = %q，期望 %d 行", lines, test.lines)
			}
			for _, line := range lines {
				if line != askSearchWithoutToolsInfo || strings.Contains(line, prompt) {
					t.Fatalf("说明 = %q", line)
				}
			}
		})
	}
	if askSearchWithoutToolsInfo != "抗截断 | 提示里要求联网搜索，但请求没有开启搜索工具（模型名加 -online 可开启）| 依据=联网/搜索类词语 | 本请求在抗截断范围内：截断后的重试会加工具说明" {
		t.Fatal("说明原文与方案 3.14.3 不同")
	}
}

// TestRescueSameCause 同因重复就停（3.14.2）：同一类断流连续 2 次就停（流尾 5xx 不分状态码），两次之间夹着别的原因时不算连续；同因护栏排在
// “救援轮数用完”“无进展”之后、“同一位置反复断”之前；同因护栏状态挂在上下文上时换号的各次尝试共用（不归零）
func TestRescueSameCause(t *testing.T) {
	model, defaults := rescueModel()
	segment := func(index int) string { return strings.Repeat(fmt.Sprintf("第%d段正文", index), 6) }
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name     string
		streams  []string
		rounds   int
		extend   bool
		calls    int
		stop     string
		recovery string
	}{
		{name: "同一类断流连续 2 次", streams: []string{longStream(longTextFrame(segment(1), false)), longStream(longTextFrame(segment(2), false)), stop},
			calls: 2, stop: "同因重复：流中断（流结束前没有完成帧） 连续 2 次", recovery: "partial:interrupted,interrupted;same_cause"},
		{name: "流尾 5xx 不分状态码", streams: []string{
			regenStream(`[13,"internal error"]`, longTextFrame(segment(1), false)), regenStream(`[14,"unavailable"]`, longTextFrame(segment(2), false)), stop,
		}, calls: 2, stop: "同因重复：流尾 HTTP 503 连续 2 次", recovery: "partial:interrupted,interrupted;same_cause"},
		{name: "中间夹着别的原因不算连续", streams: []string{
			longStream(longTextFrame(segment(1), false)), longStream(longTextFrame(segment(2), false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame(segment(3), false)), stop,
		}, calls: 4, recovery: "recovered:interrupted,other,interrupted"},
		// 同一位置反复断与同因重复都成立：同因重复在前
		{name: "同因先于同一位置", streams: []string{longStream(longTextFrame(segment(1), false)), longStream(longTextFrame("短", false)), stop},
			calls: 2, stop: "同因重复：流中断（流结束前没有完成帧） 连续 2 次", recovery: "partial:interrupted,interrupted;same_cause"},
		// 两次同一类断流之间夹着延长轮（断流 → 断点续写写到单轮上限 → 延长轮又断流）：不算连续，照常断点续写
		{name: "中间夹着延长轮不算连续", extend: true, streams: []string{
			longStream(longTextFrame(segment(1), false)), longStream(longTextFrame(segment(2), false), longFinishFrame(2, "", 10, 3000, 3010)),
			longStream(longTextFrame(segment(3), false)), stop,
		}, calls: 4, recovery: "recovered:interrupted,extend,interrupted"},
		// 救援轮数用完与同因重复都成立：救援轮数在前
		{name: "轮数先于同因", rounds: 1, streams: []string{
			longStream(longTextFrame(segment(1), false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame(segment(2), false), longFinishFrame(5, "", 10, 5, 15)), stop,
		}, calls: 2, stop: "救援轮数已用完（1）", recovery: "partial:other,other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			request := rescueRequest(model.ID)
			if test.extend {
				// 能延长的计划：总上限 20000 大于单轮上限 8192
				request = longRequest(model.ID, true)
				request.LongOutputDefaultTokens = 20000
			}
			if test.rounds > 0 {
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: test.rounds}
			}
			_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			result := rescueResult(progress)
			if len(calls) != test.calls || result.Stop != test.stop || result.Recovery != test.recovery {
				t.Fatalf("调用=%d 结果=%+v，期望 %d 次、%q、%s", len(calls), result, test.calls, test.stop, test.recovery)
			}
		})
	}
	t.Run("换号的各次尝试共用", func(t *testing.T) {
		ctx := ContextWithSameCauseGuard(context.Background(), NewSameCauseGuard())
		upstream := &longUpstream{streams: []string{longStream(longTextFrame(segment(1), false), longFinishFrame(5, "", 10, 5, 15)), stop}}
		_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
		if len(calls) != 2 || rescueResult(progress).Recovery != "recovered:other" {
			t.Fatalf("第一次：调用=%d 结果=%+v", len(calls), rescueResult(progress))
		}
		// 同一个请求的另一次尝试（同一份状态）：other 已经续写过 1 轮，再出现就停
		upstream = &longUpstream{streams: []string{longStream(longTextFrame(segment(2), false), longFinishFrame(5, "", 10, 5, 15)), stop}}
		_, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
		if result := rescueResult(progress); len(calls) != 1 || result.Stop != "同因重复：other ×2" || result.Recovery != "partial:other;same_cause" {
			t.Fatalf("同一请求的另一次尝试：调用=%d 结果=%+v", len(calls), result)
		}
		// 没挂状态的各次 Generate 各自从头计
		upstream = &longUpstream{streams: []string{longStream(longTextFrame(segment(3), false), longFinishFrame(5, "", 10, 5, 15)), stop}}
		if _, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID)); len(calls) != 2 {
			t.Fatalf("没挂状态时应照常续写：调用=%d", len(calls))
		}
	})
}

// TestFunctionDeclarationsContinue 第 5 节第 2 步测试 14（所有者第 5 条）：带函数声明的请求正文半截断流照常续写，救援轮的 tools 与 toolConfig
// 与第一轮逐字节相同；本轮有函数调用不续写；续写轮里出现函数调用照常交出、随即停止；tool_choice 为 required 时调用之前扣住（不算交出），
// 不涉及交出后续写；tool_choice=none 不算带函数声明
func TestFunctionDeclarationsContinue(t *testing.T) {
	model, defaults := toolRescueModel()
	lookup := []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	t.Run("正文半截断流续写", func(t *testing.T) {
		for _, tools := range []Tools{
			{Functions: lookup},
			{Functions: lookup, ToolConfig: ToolConfig{Mode: "none"}},
			{Functions: lookup, Google: []string{"google_search"}},
			{Functions: lookup, ToolConfig: ToolConfig{Mode: "validated"}},
		} {
			upstream := &longUpstream{streams: []string{longStream(longTextFrame("前半段", false)), stop}}
			request := rescueRequest(model.ID)
			request.Tools = tools
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
			events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			if summary := summarizeLong(events); len(calls) != 2 || summary.text != "前半段写完了。" || summary.finishes[0] != "stop" {
				t.Fatalf("%+v：调用=%d 汇总=%+v", tools, len(calls), summary)
			}
			// safetySettings、tools 与根 field 14（同时带函数与内置工具时的 include_server_side_tool_invocations）与第一轮逐字节相同
			for _, index := range []int{2, 6, 13} {
				if left, right := bodyField(calls[0], index), bodyField(calls[1], index); left != right {
					t.Fatalf("%+v：根 field %d 应与第一轮相同:\n%s\n%s", tools, index+1, left, right)
				}
			}
			if len(tools.Google) > 0 && bodyField(calls[1], 13) == "<absent>" {
				t.Fatalf("同时带函数与内置工具时每轮都应有根 field 14: %v", calls[1].body)
			}
		}
	})
	t.Run("本轮有函数调用不续写", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("我查一下。", false), longToolFrame("lookup")), stop}}
		request := rescueRequest(model.ID)
		request.Tools = Tools{Functions: lookup}
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if summary := summarizeLong(events); len(calls) != 1 || summary.tools != 1 || summary.finishes[0] != "stop" || len(summary.errs) != 0 {
			t.Fatalf("调用=%d 汇总=%+v，期望交出调用后按 stop 结束", len(calls), summary)
		}
	})
	t.Run("续写轮里出现函数调用", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("前半段", false)),
			longStream(longTextFrame("我查一下。", false), longToolFrame("lookup"), longFinishFrame(1, "", 10, 5, 15)),
			stop,
		}}
		request := rescueRequest(model.ID)
		request.Tools = Tools{Functions: lookup}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		summary := summarizeLong(events)
		if len(calls) != 2 || summary.tools != 1 || summary.text != "前半段我查一下。" || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
			t.Fatalf("调用=%d 汇总=%+v，期望交出调用、随即停止（OpenAI 结束原因据此为 tool_calls）", len(calls), summary)
		}
		var call *FunctionCall
		for _, event := range events {
			if event.Kind == EventToolCall {
				call = event.ToolCall
			}
		}
		if call == nil || call.Name != "lookup" || call.ID == "" {
			t.Fatalf("续写轮的函数调用应照常交出（带本地调用 ID）: %+v", call)
		}
		if result := rescueResult(progress); result.Recovery != "recovered:interrupted" {
			t.Fatalf("结果 = %+v", result)
		}
	})
	t.Run("tool_choice=required 不涉及交出后续写", func(t *testing.T) {
		prepared, contract, err := prepareToolRequest(GenerateRequest{
			ID: "req-long", Model: model.ID, AccountID: longTestAccount, LongOutput: true,
			Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "查一下"}}}}, Tools: Tools{Functions: lookup, ToolConfig: ToolConfig{Mode: "required"}},
		})
		if err != nil || contract == nil {
			t.Fatalf("prepareToolRequest: %v %v", contract, err)
		}
		limit := int64(8192)
		prepared.Config.MaxOutputTokens = &limit
		// 调用之前断流：扣住的正文不算交出，不发救援轮，按交出前的规则同账号重新生成（流中断，原样重发）
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("先说两句", false)),
			longStream(longTextFrame("先说两句", false), longToolFrame("lookup"), longFinishFrame(1, "", 10, 5, 15)),
			stop,
		}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), prepared)
		summary := summarizeLong(events)
		if len(calls) != 2 || summary.tools != 1 || summary.text != "先说两句" || summary.finishes[0] != "stop" || rescueResult(progress).Rescues != 0 {
			t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, rescueResult(progress))
		}
		// 调用出现后本轮即停：之后断流也不续写
		upstream = &longUpstream{streams: []string{longStream(longToolFrame("lookup"), longTextFrame("后面的正文", false)), stop}}
		events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), prepared)
		if summary := summarizeLong(events); len(calls) != 1 || summary.tools != 1 || len(summary.errs) != 0 {
			t.Fatalf("调用出现后不续写：调用=%d 汇总=%+v", len(calls), summary)
		}
	})
	t.Run("tool_choice=none 不算带函数声明", func(t *testing.T) {
		flags := RequestFlags(GenerateRequest{Tools: Tools{Functions: lookup, ToolConfig: ToolConfig{Mode: "none"}}}, RequestFlagOptions{})
		if slices.Contains(flags, "functions") || !slices.Contains(flags, "no_tools") || !requestNoTools(Tools{Functions: lookup, ToolConfig: ToolConfig{Mode: "none"}}) {
			t.Fatalf("请求标志 = %q", flags)
		}
	})
}

// TestGoogleToolsContinue 第 5 节第 2 步测试 15（所有者第 6 条）：带 Google 内置工具（含 -online 自动加的 google_search）的请求断流后续写，
// 救援轮保留原工具；aistudio 交出的各轮来源事件带轮次、ChunkIndices 不偏移，片段位置换算到合并后的正文；代码执行片段进入救援轮的模型轮；
// TOO_MANY_TOOL_CALLS 不续写、按第 16a 行标“没写完”
func TestGoogleToolsContinue(t *testing.T) {
	model, defaults := toolRescueModel()
	t.Run("-online 断流续写", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("第一轮", false), richGroundingFrame("https://example.com/a", 0, 9, "q1")),
			longStream(longTextFrame("第二轮", false), richGroundingFrame("https://example.com/b", 0, 9, "q2"), longFinishFrame(1, "", 10, 5, 15)),
		}}
		request := rescueRequest(model.ID)
		request.Tools = Tools{Google: []string{"google_search"}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != 2 || bodyField(calls[0], 6) != bodyField(calls[1], 6) || bodyField(calls[1], 6) == "<absent>" {
			t.Fatalf("调用=%d 工具：%s / %s，期望救援轮保留原工具", len(calls), bodyField(calls[0], 6), bodyField(calls[len(calls)-1], 6))
		}
		var groundings []Event
		for _, event := range events {
			if event.Kind == EventGrounding {
				groundings = append(groundings, event)
			}
		}
		if len(groundings) != 2 || groundings[0].Round != 0 || groundings[1].Round != 1 {
			t.Fatalf("来源事件 = %+v，期望两轮各一个、带轮次", groundings)
		}
		second := groundings[1].Grounding
		if !slices.Equal(second.Supports[0].ChunkIndices, []int{0}) || second.Chunks[0].URI != "https://example.com/b" ||
			second.Supports[0].Segment.StartIndex != 9 || second.Supports[0].Segment.EndIndex != 18 {
			t.Fatalf("第二轮来源 = %+v，期望下标不偏移、片段换算到合并正文", second)
		}
		if result := rescueResult(progress); result.Recovery != "recovered:interrupted" {
			t.Fatalf("结果 = %+v", result)
		}
	})
	t.Run("代码执行进入模型轮", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("先算一下", false), codeFrame()),
			longStream(longTextFrame("结果是 1。", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		request := rescueRequest(model.ID)
		request.Tools = Tools{Google: []string{"code_execution"}}
		_, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != 2 {
			t.Fatalf("调用 %d 次", len(calls))
		}
		contents := calls[1].request.Contents
		parts := contents[len(contents)-2].Parts
		if contents[len(contents)-2].Role != RoleAssistant || len(parts) != 3 || parts[0].Text != "先算一下" || parts[1].ExecutableCode == nil ||
			parts[2].CodeExecutionResult == nil || contents[len(contents)-1].Parts[0].Text != markedContinuationPrompt {
			t.Fatalf("救援轮的模型轮应按片段构造: %+v", contents)
		}
		if bodyField(calls[0], 6) != bodyField(calls[1], 6) {
			t.Fatalf("救援轮应保留代码执行工具")
		}
	})
	t.Run("TOO_MANY_TOOL_CALLS", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("先算一下", false), codeFrame(), namedFinishFrame("TOO_MANY_TOOL_CALLS")),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		request := rescueRequest(model.ID)
		request.Tools = Tools{Google: []string{"code_execution"}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		finish := rescueFinish(events)
		if len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != "too_many_tool_calls" {
			t.Fatalf("调用=%d 结束=%+v", len(calls), finish)
		}
		if result := rescueResult(progress); result.Recovery != "partial:too_many_tool_calls" {
			t.Fatalf("结果 = %+v", result)
		}
	})
}

// TestRoundHistoryParts 救援轮的模型轮按片段构造：相邻正文并成一个文字 part，代码执行与结果各一个 part、去掉签名；没有代码执行时与按合并
// 正文构造的模型轮相同
func TestRoundHistoryParts(t *testing.T) {
	var history roundHistory
	history.addText("甲")
	history.addText("乙")
	if parts := history.snapshot(); len(parts) != 1 || parts[0].Text != "甲乙" {
		t.Fatalf("片段 = %+v", parts)
	}
	history.addPart(Part{ExecutableCode: &ExecutableCode{Code: "print(1)"}, ThoughtSignature: "sig"})
	history.addText("丙")
	parts := history.snapshot()
	if len(parts) != 3 || parts[1].ThoughtSignature != "" || parts[2].Text != "丙" {
		t.Fatalf("片段 = %+v", parts)
	}
	history.addText("丁")
	if parts[2].Text != "丙" || history.snapshot()[2].Text != "丙丁" {
		t.Fatalf("快照应是副本: %+v / %+v", parts, history.snapshot())
	}
}

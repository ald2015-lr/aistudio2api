package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// 自动打开内置工具第一段经 Generate 的测试（docs/auto-tools.md 10.D1–D6）：提前开的编码（Playground 请求第 7 项、Build 的 tools）、模型不支持与安全网、
// full-/long- 的包裹与结束标记、legacy long-、请求标志与 auto_used、“要求联网但没开工具”一行、来源事件的 AutoSearch。假上游，不联网

// autoGroundingFrame 为带搜索查询与一个来源的流帧（候选 field 8 为 groundingMetadata：[null, chunks, supports, null, queries]）
func autoGroundingFrame() string {
	return `[[[[[[null,"带来源的回答"]],"model"],null,null,null,null,null,null,[null,[[["https://example.com/a","标题"]]],[[[0,0,6],[0]]],null,["最新新闻"]]]]]`
}

// autoRun 发一个请求，返回事件、假上游收到的请求与写的 INFO 日志
func autoRun(t *testing.T, model Model, defaults GenerationDefaults, ctx context.Context, request GenerateRequest, streams ...string) ([]Event, []longCall, *infoRecorder) {
	t.Helper()
	upstream := &longUpstream{streams: streams}
	infos := &infoRecorder{}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(ctx), request)
	return events, calls, infos
}

// autoField 返回请求体第 index 项的 JSON 写法（没有这一项时为 <absent>）
func autoField(t *testing.T, call longCall, index int) string {
	t.Helper()
	if index >= len(call.body) {
		return "<absent>"
	}
	encoded, err := json.Marshal(call.body[index])
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// plainStop 为“正文 + stop”的流
var autoPlainStop = longStream(longTextFrame("好的。", false), longFinishFrame(1, "", 10, 5, 15))

// TestAutoToolEarlyEncoding 见 docs/auto-tools.md 10.D1：Playground 请求第 7 项逐字节等于 3.2 的表（三种单独、三种同时按固定顺序），请求仍为 11 项、
// 没有第 14 项；可设分辨率模型的默认槽被替换；Build 的 tools 逐字节（googleSearch 在最后）；客户端声明了工具时不动
func TestAutoToolEarlyEncoding(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	for _, test := range []struct {
		name, prompt, wire, build string
	}{
		{"搜索", "网络搜索最新新闻", `[[null,null,null,[null,[[]]]]]`, `[{"googleSearch":{}}]`},
		{"读网页", "总结 https://example.com/post/1", `[[null,null,null,null,null,null,null,[]]]`, `[{"urlContext":{}}]`},
		{"代码执行", "运行这段代码", `[[[]]]`, `[{"codeExecution":{}}]`},
		{"三种同时", "网络搜索今天有什么新闻，顺便总结 https://example.com/post/1 再算一下 2 的 10 次方",
			`[[null,null,null,[null,[[]]]],[null,null,null,null,null,null,null,[]],[[]]]`,
			`[{"urlContext":{}},{"codeExecution":{}},{"googleSearch":{}}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, calls, _ := autoRun(t, model, defaults, context.Background(), autoToolRequest(model.ID, test.prompt), autoPlainStop)
			if len(calls) != 1 {
				t.Fatalf("上游 %d 次", len(calls))
			}
			if got := autoField(t, calls[0], 6); got != test.wire {
				t.Fatalf("请求第 7 项 = %s，期望 %s", got, test.wire)
			}
			if len(calls[0].body) != 11 {
				t.Fatalf("请求应为 11 项（没有第 14 项），实际 %d 项", len(calls[0].body))
			}
			// Build：同一组自动工具按 Build 的编码（googleSearch 固定排在最后）
			got, _, _ := autoApply(t, &Client{}, context.Background(), autoToolRequest(model.ID, test.prompt), model, defaults, ChannelBuild, false)
			tools, _, err := encodeBuildTools(got.Tools)
			if err != nil {
				t.Fatal(err)
			}
			encoded, _ := json.Marshal(tools)
			if string(encoded) != test.build {
				t.Fatalf("Build tools = %s，期望 %s", encoded, test.build)
			}
		})
	}
	// 可设分辨率的模型：没有显式工具时写默认槽，带了自动工具后改写为搜索（与 -online 相同）
	resolution := defaults
	resolution.OutputResolution = true
	_, calls, _ := autoRun(t, model, resolution, context.Background(), autoToolRequest(model.ID, "你好"), autoPlainStop)
	if got := autoField(t, calls[0], 6); got != `[[null,null,null,[null,[]]]]` {
		t.Fatalf("没有自动工具时应为默认槽：%s", got)
	}
	_, calls, _ = autoRun(t, model, resolution, context.Background(), autoToolRequest(model.ID, "网络搜索最新新闻"), autoPlainStop)
	if got := autoField(t, calls[0], 6); got != `[[null,null,null,[null,[[]]]]]` {
		t.Fatalf("带自动搜索时默认槽应被替换：%s", got)
	}
	// 客户端声明了工具（函数、-online、协议层丢掉的写法）与 off：请求第 7 项与原来相同
	for _, mutate := range []func(*GenerateRequest){
		func(r *GenerateRequest) { r.AutoTools = nil },
		func(r *GenerateRequest) { r.Tools.Dropped = true },
		func(r *GenerateRequest) { r.Alias = &RequestAlias{Online: true} },
	} {
		request := autoToolRequest(model.ID, "网络搜索最新新闻")
		mutate(&request)
		_, calls, infos := autoRun(t, model, defaults, context.Background(), request, autoPlainStop)
		if got := autoField(t, calls[0], 6); got != "<absent>" && got != "null" {
			t.Fatalf("不应加工具：%s", got)
		}
		if lines := infos.matching(autoToolsLogPrefix); len(lines) != 0 {
			t.Fatalf("不应写日志：%q", lines)
		}
	}
}

// TestAutoToolEarlyUnsupported 见 docs/auto-tools.md 10.D2：模型不支持时不加、写 L2，照原请求发送（不因自动工具返回 400）
func TestAutoToolEarlyUnsupported(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	model.Capabilities = map[string]bool{"chat_model": true}
	events, calls, infos := autoRun(t, model, defaults, context.Background(), autoToolRequest(model.ID, "网络搜索最新新闻"), autoPlainStop)
	if len(calls) != 1 || autoField(t, calls[0], 6) != "<absent>" && autoField(t, calls[0], 6) != "null" {
		t.Fatalf("不支持时不应加工具：%d %s", len(calls), autoField(t, calls[0], 6))
	}
	if summary := summarizeLong(events); summary.text != "好的。" || len(summary.errs) != 0 {
		t.Fatalf("应照原请求正常回答：%+v", summary)
	}
	if lines := infos.matching(autoToolsLogPrefix); fmt.Sprint(lines) !=
		"[自动打开内置工具 | 不提前打开 google_search：模型目录没有 google_search 能力 | 依据=联网/搜索类词语、时效信息类词语]" {
		t.Fatalf("L2 = %q", lines)
	}
}

// TestAutoToolEarlyAntiTruncation 见 docs/auto-tools.md 10.D3、D4：full- 提前开后不包裹（写现有的“带 Google 内置工具”），系统指令带结束标记规则、没有
// final 声明；long- 带标记；系统指令里没有任何工具说明；抗截断关闭的 long- 不提前开（L2），请求与 off 相同
func TestAutoToolEarlyAntiTruncation(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	for _, test := range []struct {
		name   string
		mutate func(*GenerateRequest)
	}{
		{"full-", func(r *GenerateRequest) { r.LongOutput, r.FullOutput = false, true }},
		{"long-", func(r *GenerateRequest) { r.LongOutput = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := rescueRequest(model.ID)
			request.AutoTools = &AutoToolsOptions{Early: true}
			request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "网络搜索最新新闻"}}}}
			test.mutate(&request)
			_, calls, infos := autoRun(t, model, defaults, context.Background(), request,
				longStream(longTextFrame("好的。", false), longTextFrame("\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)))
			if len(calls) == 0 || autoField(t, calls[0], 6) != `[[null,null,null,[null,[[]]]]]` {
				t.Fatalf("第一轮应带搜索：%s", autoField(t, calls[0], 6))
			}
			system := autoField(t, calls[0], 5)
			if !strings.Contains(system, "Completion marker:") || strings.Contains(system, wrapFunctionName) || strings.Contains(system, "tool") &&
				strings.Contains(system, "unavailable") {
				t.Fatalf("系统指令应只有结束标记规则：%s", system)
			}
			if strings.Contains(autoField(t, calls[0], 6), wrapFunctionName) {
				t.Fatalf("不应有 final 声明：%s", autoField(t, calls[0], 6))
			}
			if test.name == "full-" {
				if lines := infos.matching(wrapSkippedInfo); fmt.Sprint(lines) != "[工具包裹 | 不包裹：带 Google 内置工具]" {
					t.Fatalf("包裹日志 = %q", lines)
				}
			}
		})
	}
	// 抗截断关闭的 long-（legacy）：不提前开，写 L2；请求与 off 时相同
	legacy := rescueRequest(model.ID)
	legacy.AntiTruncation = &AntiTruncationOptions{Disabled: true}
	legacy.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "网络搜索最新新闻"}}}}
	off := legacy
	legacy.AutoTools = &AutoToolsOptions{Early: true}
	_, onCalls, infos := autoRun(t, model, defaults, context.Background(), legacy, autoPlainStop)
	_, offCalls, _ := autoRun(t, model, defaults, context.Background(), off, autoPlainStop)
	if fmt.Sprint(onCalls[0].body) != fmt.Sprint(offCalls[0].body) {
		t.Fatalf("legacy long- 的请求应与 off 相同：\n%v\n%v", onCalls[0].body, offCalls[0].body)
	}
	if lines := infos.matching(autoToolsLogPrefix); fmt.Sprint(lines) !=
		"[自动打开内置工具 | 不提前打开 google_search：抗截断关闭的 long- 只做失败兜底 | 依据=联网/搜索类词语、时效信息类词语]" {
		t.Fatalf("legacy L2 = %q", lines)
	}
}

// TestAutoToolEarlyFlags 见 docs/auto-tools.md 10.D5：auto_search 等按 requestFlagOrder 插在 tool_history 之后，no_tools、ask_search 照旧（描述客户端的请求）；来源事件出现时
// 补 auto_used（并给来源事件置 AutoSearch），没有时不补；客户端自己开的搜索不置 AutoSearch、不补 auto_used
func TestAutoToolEarlyFlags(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	if fmt.Sprint(requestFlagOrder[11:]) !=
		"[auto_search auto_url auto_code regen_search regen_url regen_code want_search want_url want_code auto_used auto_off]" ||
		requestFlagOrder[10] != "tool_history" {
		t.Fatalf("标志顺序 = %v", requestFlagOrder)
	}
	if flags, _ := insertRequestFlag("no_tools,ask_search,tool_history", "auto_search"); flags != "no_tools,ask_search,tool_history,auto_search" {
		t.Fatalf("插入 = %s", flags)
	}
	if flags, _ := insertRequestFlag("no_tools,auto_used", "auto_code"); flags != "no_tools,auto_code,auto_used" {
		t.Fatalf("插入 = %s", flags)
	}
	run := func(request GenerateRequest, stream string) (string, []Event) {
		record := NewInterruptRecord(strings.Join(RequestFlags(request, RequestFlagOptions{}), ","), nil)
		events, _, _ := autoRun(t, model, defaults, ContextWithInterruptRecord(context.Background(), record), request, stream)
		return record.requestFlags(), events
	}
	withSources := longStream(autoGroundingFrame(), longFinishFrame(1, "", 10, 5, 15))
	flags, events := run(autoToolRequest(model.ID, "网络搜索最新新闻"), withSources)
	// “网络搜索最新新闻”不命中现有的 ask_search（docs/auto-tools.md 0.3），ask_search 照旧不记
	if flags != "no_tools,auto_search,auto_used" {
		t.Fatalf("带来源时的标志 = %s", flags)
	}
	grounding := slices.IndexFunc(events, func(event Event) bool { return event.Kind == EventGrounding })
	if grounding < 0 || !events[grounding].AutoSearch {
		t.Fatalf("自动搜索的来源事件应置 AutoSearch：%+v", events)
	}
	if flags, _ := run(autoToolRequest(model.ID, "网络搜索最新新闻"), autoPlainStop); flags != "no_tools,auto_search" {
		t.Fatalf("没有来源时不补 auto_used：%s", flags)
	}
	if flags, _ := run(autoToolRequest(model.ID, "运行这段代码"), longStream(codeFrame(), longFinishFrame(1, "", 10, 5, 15))); flags != "no_tools,auto_code,auto_used" {
		t.Fatalf("代码执行片段应补 auto_used：%s", flags)
	}
	// 提前开了代码执行、来源事件来自（客户端没开的）搜索：不算用上
	if flags, _ := run(autoToolRequest(model.ID, "运行这段代码"), withSources); flags != "no_tools,auto_code" {
		t.Fatalf("来源与自动工具对不上时不补 auto_used：%s", flags)
	}
	// 客户端自己开的搜索：不置 AutoSearch、不补 auto_*
	client := autoToolRequest(model.ID, "网络搜索最新新闻")
	client.Tools.Google = []string{"google_search"}
	flags, events = run(client, withSources)
	if flags != "google" {
		t.Fatalf("客户端开的搜索：%s", flags)
	}
	for _, event := range events {
		if event.AutoSearch {
			t.Fatalf("客户端开的搜索不应置 AutoSearch：%+v", event)
		}
	}
	// off：不置 AutoSearch
	off := autoToolRequest(model.ID, "网络搜索最新新闻")
	off.AutoTools = nil
	flags, events = run(off, withSources)
	if flags != "no_tools" || slices.ContainsFunc(events, func(event Event) bool { return event.AutoSearch }) {
		t.Fatalf("off：%s", flags)
	}
	// 命中客户端的停止序列结束：之前交出的自动搜索来源照样算用上
	stop := autoToolRequest(model.ID, "网络搜索最新新闻")
	stop.Config.StopSequences = []string{"END-HERE"}
	flags, events = run(stop, longStream(autoGroundingFrame(), longTextFrame("后面 END-HERE 不要", false), longFinishFrame(1, "", 10, 5, 15)))
	if flags != "no_tools,auto_search,auto_used" || events[len(events)-1].FinishReason != "stop_sequence" {
		t.Fatalf("命中停止序列时应补 auto_used：%s（%v）", flags, eventKinds(events))
	}
	// 交出来源之后流尾报错（普通请求，边写边发）：已交出的来源算用上，照样补 auto_used
	flags, events = run(autoToolRequest(model.ID, "网络搜索最新新闻"), regenStream(resumeQuotaTrailer, autoGroundingFrame()))
	if flags != "no_tools,auto_search,auto_used" || events[len(events)-1].Kind != EventError {
		t.Fatalf("交出来源后流尾报错应补 auto_used：%s（%v）", flags, eventKinds(events))
	}
	// full- 扣住时以错误结束（只扣住了来源、还没有可见正文，交出原错误）：扣住的来源没有交出，不补 auto_used。流尾是裸限流 429（没有额度指标），客户端还没
	// 收到内容：按 5.8 情形三停用本请求的自动工具、补 auto_off（第 1c 段）
	full := fullRequest(model.ID)
	full.AutoTools = &AutoToolsOptions{Early: true}
	full.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "网络搜索最新新闻"}}}}
	fullRun := func(streams ...string) (string, []Event, int) {
		// 请求形态标志 full 由协议层按模型名前缀写（RequestFlagOptions），这里直接给出
		record := NewInterruptRecord("full,no_tools", nil)
		events, calls, _ := autoRun(t, model, defaults, ContextWithInterruptRecord(context.Background(), record), full, streams...)
		return record.requestFlags(), events, len(calls)
	}
	flags, events, _ = fullRun(regenStream(resumeQuotaTrailer, richGroundingFrame("https://example.com/a", 0, 0, "最新新闻")))
	if flags != "full,no_tools,auto_search,auto_off" || events[len(events)-1].Kind != EventError ||
		slices.ContainsFunc(events, func(event Event) bool { return event.Kind == EventGrounding }) {
		t.Fatalf("full- 扣住的来源没有交出时不应补 auto_used：%s（%v）", flags, eventKinds(events))
	}
	// 重新生成清零：full- 第一次只扣住了来源就遇流尾 5xx（客户端还没收到内容，同账号原样重发），第二次只有正文：被放弃那次的来源没有交出，不补 auto_used
	flags, events, sent := fullRun(regenStream(`[14,"The service is currently unavailable."]`, richGroundingFrame("https://example.com/a", 0, 0, "最新新闻")),
		longStream(longTextFrame("好的。", false), fullMarkerFrame, longFinishFrame(1, "", 10, 5, 15)))
	if sent != 2 || flags != "full,no_tools,auto_search" || slices.ContainsFunc(events, func(event Event) bool { return event.Kind == EventGrounding }) {
		t.Fatalf("重新生成之后不应补 auto_used：上游 %d 次，%s（%v）", sent, flags, eventKinds(events))
	}
}

// TestAutoToolAskSearchNote 见 docs/auto-tools.md 10.D6（第 13 节合并后整体复查第 6 条改了口径）：“要求联网但没开工具”（3.14.3）只在本请求真的自动打开了搜索
// （auto_search 或 regen_search）时不写：early 提前打开搜索后不写；fallback 兜底打开了搜索时不写；fallback 而模型照常回答（没有打开搜索）照写（留到这次
// Generate 结束时写）；fallback 兜底打开的是代码执行（regen_code）、搜索仍没开时照写（管理页标签与 diag_truncation.sh 与日志同一口径，
// 这类请求在那两处同样显示、照计，见 4.6）；early 提前打开读网页、代码执行时请求已带工具，不写（提前打开读网页后 400、同账号去掉工具重发也不写），off 下同样的提示照写；off 照写（原文不变）；模型不支持搜索时 fallback 也照写。客户端声明过工具（协议层
// 丢掉的写法、函数加 tool_choice=none、-online 加 none）、结构化输出、历史有函数调用、拒绝记忆期内、本请求已停用的请求，early 与 fallback 下照写、与 off 相同
func TestAutoToolAskSearchNote(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	plain, _ := autoToolModel("auto-test")
	delete(plain.Capabilities, "google_search")
	declared := []struct {
		name   string
		mutate func(*GenerateRequest)
	}{
		{"Tools.Dropped", func(request *GenerateRequest) { request.Tools.Dropped = true }},
		{"函数加 tool_choice=none", func(request *GenerateRequest) {
			request.Tools.Functions = []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
			request.Tools.ToolConfig.Mode = "none"
		}},
		{"tool_choice=none", func(request *GenerateRequest) { request.Tools.ToolConfig.Mode = "none" }},
		{"-online 加 none", func(request *GenerateRequest) {
			request.Alias = &RequestAlias{Online: true}
			request.Tools.ToolConfig.Mode = "none"
		}},
		{"结构化输出", func(request *GenerateRequest) { request.Config.ResponseSchema = json.RawMessage(`{"type":"object"}`) }},
		{"历史有函数调用", func(request *GenerateRequest) {
			request.Contents = append([]Content{
				{Role: RoleUser, Parts: []Part{{Text: "查"}}},
				{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{}`)}}}},
				{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "lookup", Content: json.RawMessage(`{}`)}}}},
			}, request.Contents...)
		}},
	}
	type noteCase struct {
		name    string
		options *AutoToolsOptions
		model   Model
		mutate  func(*GenerateRequest)
		prepare func(*Client, context.Context) context.Context
		lines   int
		// streams 为上游的响应（为空时照常回答）；flags 为期望的请求标志（为空时不查）；prompt 为最后一条用户消息（为空时用要求联网搜索的一句）；
		// errs 为上游第几次发送返回的错误
		streams []string
		flags   string
		prompt  string
		errs    map[int]error
	}
	answer := longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))
	searchCall := longStream(`[[[null,10,null,"Malformed function call: call:google_search{queries:[x]}"]],null,[10,5,15]]`)
	codeCall := longStream(`[[[null,10,null,"Malformed function call: call:code_execution{code:print(2**10)}"]],null,[10,5,15]]`)
	// urlPrompt、codePrompt 只命中提前开读网页、代码执行的词表（不命中提前开搜索），“实时”让 ask_search 成立：提前开了读网页或代码执行时请求已带工具
	// （requestNoTools 为假），同样不写；管理页标签与 diag_truncation.sh 因此也排除 auto_url、auto_code（docs/auto-tools.md 4.6）。off 时同样的提示照写
	const urlPrompt, codePrompt = "看看 https://example.com/a 的实时内容", "请运行代码计算 2**100 的实时结果"
	cases := []noteCase{
		{name: "early", options: &AutoToolsOptions{Early: true}, model: model, flags: "no_tools,auto_search"},
		{name: "fallback 而模型照常回答（没打开搜索）", options: &AutoToolsOptions{}, model: model, lines: 1, flags: "no_tools"},
		{name: "fallback 兜底打开了搜索", options: &AutoToolsOptions{}, model: model, streams: []string{searchCall, answer}, flags: "no_tools,regen_search"},
		{name: "fallback 兜底打开的是代码执行（搜索没开）", options: &AutoToolsOptions{}, model: model, streams: []string{codeCall, answer}, lines: 1, flags: "no_tools,regen_code"},
		{name: "off", model: model, lines: 1},
		{name: "early 提前打开读网页（请求已带工具）", options: &AutoToolsOptions{Early: true}, model: model, prompt: urlPrompt, flags: "no_tools,auto_url"},
		{name: "off 同样的读网页提示", model: model, prompt: urlPrompt, lines: 1},
		{name: "early 提前打开代码执行（请求已带工具）", options: &AutoToolsOptions{Early: true}, model: model, prompt: codePrompt, flags: "no_tools,auto_code"},
		{name: "off 同样的代码执行提示", model: model, prompt: codePrompt, lines: 1},
		{name: "early 提前打开读网页后上游 400、同账号去掉工具重发", options: &AutoToolsOptions{Early: true}, model: model, prompt: urlPrompt,
			errs: map[int]error{0: autoRejected400()}, streams: []string{answer, answer}, flags: "no_tools,auto_url,auto_off"},
		{name: "fallback 而模型不支持搜索", options: &AutoToolsOptions{}, model: plain, lines: 1},
		{name: "early 而拒绝记忆期内", options: &AutoToolsOptions{Early: true}, model: model, lines: 1,
			prepare: func(client *Client, ctx context.Context) context.Context {
				client.autoToolRejections.remember(model.ID, ChannelPlayground, time.Now().Add(time.Hour))
				return ctx
			}},
		{name: "early 而本请求已停用", options: &AutoToolsOptions{Early: true}, model: model, lines: 1,
			prepare: func(_ *Client, ctx context.Context) context.Context {
				state := NewAutoToolState()
				state.disable()
				return ContextWithAutoToolState(ctx, state)
			}},
	}
	for _, item := range declared {
		for _, mode := range []struct {
			name    string
			options *AutoToolsOptions
		}{{"early", &AutoToolsOptions{Early: true}}, {"fallback", &AutoToolsOptions{}}, {"off", nil}} {
			cases = append(cases, noteCase{name: mode.name + " 加" + item.name, options: mode.options, model: model, mutate: item.mutate, lines: 1})
		}
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			request := rescueRequest(model.ID)
			request.AutoTools = test.options
			prompt := test.prompt
			if prompt == "" {
				prompt = "请联网搜索一下最新消息"
			}
			request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: prompt}}}}
			if test.mutate != nil {
				test.mutate(&request)
			}
			streams := test.streams
			if streams == nil {
				streams = []string{answer}
			}
			upstream := &longUpstream{streams: streams, errs: test.errs}
			client := longClient(t, upstream, test.model, defaults)
			infos := &infoRecorder{}
			record := NewInterruptRecord("no_tools", nil)
			ctx := ContextWithInterruptRecord(ContextWithSameCauseGuard(infos.context(context.Background()), NewSameCauseGuard()), record)
			if test.prepare != nil {
				ctx = test.prepare(client, ctx)
			}
			_, calls, _ := rescueRunRequest(t, client, upstream, ctx, request)
			if len(calls) != len(streams) {
				t.Fatalf("发往上游 %d 次，期望 %d 次", len(calls), len(streams))
			}
			if test.flags != "" && record.requestFlags() != test.flags {
				t.Fatalf("请求标志 = %s，期望 %s", record.requestFlags(), test.flags)
			}
			if test.lines == 1 && autoField(t, calls[0], 6) != "null" {
				t.Fatalf("自动工具不应接手的请求发往上游的工具 = %s", autoField(t, calls[0], 6))
			}
			lines := infos.matching("提示里要求联网搜索")
			if len(lines) != test.lines || len(lines) == 1 && lines[0] != askSearchWithoutToolsInfo {
				t.Fatalf("说明 = %q，期望 %d 行", lines, test.lines)
			}
		})
	}
}

// TestAutoToolAskSearchNoteResume 救援换号接着写时“要求联网但没开工具”每请求最多一行（docs/auto-tools.md 4.6）：fallback 下第一次 Generate 没有打开搜索，
// 结束时（交出续写状态）照 off 写一行，接手的 Generate（续写状态里没有自动打开的工具）不再写；off 下第一次写过一行，接手时不再写
func TestAutoToolAskSearchNoteResume(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	for _, test := range []struct {
		name    string
		options *AutoToolsOptions
		lines   int
	}{
		{"fallback", &AutoToolsOptions{}, 1},
		{"off", nil, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(usageTextFrame("第一段，", 100, 4)),
				regenStream(resumeQuotaTrailer, usageTextFrame("第二段，", 200, 4)),
				longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 300, 5, 305)),
			}}
			client := resumeClient(t, upstream, model, defaults)
			request := resumeLongRequest(model.ID)
			request.AutoTools = test.options
			request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "请联网搜索一下最新消息"}}}}
			infos := &infoRecorder{}
			ctx := ContextWithSameCauseGuard(infos.context(context.Background()), NewSameCauseGuard())
			events, calls, _ := rescueRunRequest(t, client, upstream, ctx, request)
			_, resumable := longHandover(t, events)
			if len(calls) != 2 || len(resumable.State.autoTools) != 0 || resumable.State.autoSearchHandled != (test.options != nil) {
				t.Fatalf("第一次 Generate：上游 %d 次，状态 %v / %v", len(calls), resumable.State.autoTools, resumable.State.autoSearchHandled)
			}
			resumed := request
			resumed.AccountID, resumed.Resume = resumeAccountB, resumable.State
			events, calls, _ = rescueRunRequest(t, client, upstream, ctx, resumed)
			if len(calls) != 3 || calls[2].account != resumeAccountB || autoField(t, calls[2], 6) != "null" {
				t.Fatalf("换号后应在新账号上发一轮、不带工具：%d", len(calls))
			}
			if summary := summarizeLong(events); summary.text != "第三段。" || len(summary.errs) != 0 {
				t.Fatalf("汇总 = %+v", summary)
			}
			lines := infos.matching("提示里要求联网搜索")
			if len(lines) != test.lines || len(lines) == 1 && lines[0] != askSearchWithoutToolsInfo {
				t.Fatalf("说明 = %q，期望 %d 行", lines, test.lines)
			}
		})
	}
}

// TestAutoToolEarlyKeepsRequestFlags RequestFlags 仍描述客户端的请求（docs/auto-tools.md 4.6）：ask_search 照旧（要求联网的写法提前开搜索后照样记）
func TestAutoToolEarlyKeepsRequestFlags(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	request := autoToolRequest(model.ID, "请联网搜索一下最新消息")
	record := NewInterruptRecord(strings.Join(RequestFlags(request, RequestFlagOptions{}), ","), nil)
	_, calls, _ := autoRun(t, model, defaults, ContextWithInterruptRecord(context.Background(), record), request, autoPlainStop)
	if autoField(t, calls[0], 6) != `[[null,null,null,[null,[[]]]]]` || record.requestFlags() != "no_tools,ask_search,auto_search" {
		t.Fatalf("标志 = %s，请求第 7 项 = %s", record.requestFlags(), autoField(t, calls[0], 6))
	}
}

// TestAutoToolResumeRestores 救援换号（docs/auto-tools.md 3.4）：交出的续写状态记下本次 Generate 自动打开的工具（按加入顺序），换号后的 Generate 在
// restoreInjection 之前原样加回，不按新账号重新判断（新账号的模型目录没有这项能力、设置已改为 off 也照样），续写轮的 tools 与第一轮逐字节相同；
// 不写自动工具的日志
func TestAutoToolResumeRestores(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	upstream := &longUpstream{streams: []string{
		longStream(usageTextFrame("第一段，", 100, 4), richGroundingFrame("https://example.com/a", 0, 6, "查询")),
		regenStream(resumeQuotaTrailer, usageTextFrame("第二段，", 200, 4)),
		longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 300, 5, 305)),
	}}
	client := resumeClient(t, upstream, model, defaults)
	bare := model
	bare.Capabilities = map[string]bool{"chat_model": true}
	client.catalogs[resumeAccountB] = modelCatalog{models: []Model{bare}, entries: map[string]modelEntry{bare.ID: {model: bare, defaults: defaults}}}
	request := resumeRequest(model.ID)
	request.AutoTools = &AutoToolsOptions{Early: true}
	request.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "网络搜索最新新闻，再运行这段代码"}}}}
	// 两次 Generate 共用请求的中断记录（与生成服务相同）：第一个账号交出续写状态时扣住的来源还没交出，不补 auto_used；换号后连同扣住的来源一并交出时补上
	record := NewInterruptRecord("full,no_tools", nil)
	ctx := ContextWithInterruptRecord(context.Background(), record)
	events, calls, _ := rescueRunRequest(t, client, upstream, ctx, request)
	resumable := resumableFrom(t, events)
	if fmt.Sprint(resumable.State.autoTools) != "[google_search code_execution]" || len(calls) != 2 {
		t.Fatalf("续写状态应记下自动打开的工具：%v（上游 %d 次）", resumable.State.autoTools, len(calls))
	}
	if flags := record.requestFlags(); flags != "full,no_tools,auto_search,auto_code" {
		t.Fatalf("交出续写状态时扣住的来源没有交出，不应补 auto_used：%s", flags)
	}
	// 换不成号、按 partial 交出扣住的内容（GiveUp）：交出的来源用上了自动搜索，补 auto_used
	givenUp := NewInterruptRecord("full,no_tools,auto_search,auto_code", nil)
	given, _, err := resumable.State.clone().GiveUp(ContextWithInterruptRecord(context.Background(), givenUp), "没有可换的账号", errors.New("没有可换的账号"))
	if err != nil || !slices.ContainsFunc(given, func(event Event) bool { return event.Kind == EventGrounding }) ||
		givenUp.requestFlags() != "full,no_tools,auto_search,auto_code,auto_used" {
		t.Fatalf("换不成号按 partial 交出扣住的来源时应补 auto_used：%s（%v）", givenUp.requestFlags(), err)
	}
	resumed := request
	resumed.AccountID, resumed.Resume, resumed.AutoTools = resumeAccountB, resumable.State, nil
	infos := &infoRecorder{}
	events, calls, _ = rescueRunRequest(t, client, upstream, infos.context(ctx), resumed)
	if len(calls) != 3 || calls[2].account != resumeAccountB {
		t.Fatalf("换号后应在新账号上发一轮：%d", len(calls))
	}
	if autoField(t, calls[2], 6) != autoField(t, calls[0], 6) || autoField(t, calls[0], 6) != `[[null,null,null,[null,[[]]]],[[]]]` {
		t.Fatalf("续写轮的 tools 应与第一轮逐字节相同：%s / %s", autoField(t, calls[2], 6), autoField(t, calls[0], 6))
	}
	if lines := infos.matching(autoToolsLogPrefix); len(lines) != 0 {
		t.Fatalf("恢复时不写自动工具的日志：%q", lines)
	}
	if summary := summarizeLong(events); summary.text != "第一段，第二段，第三段。" || len(summary.errs) != 0 {
		t.Fatalf("汇总 = %+v", summary)
	}
	for _, event := range events {
		if event.Kind == EventGrounding && !event.AutoSearch {
			t.Fatalf("之前各轮的来源（自动搜索）应保留 AutoSearch：%+v", event)
		}
	}
	if !slices.ContainsFunc(events, func(event Event) bool { return event.Kind == EventGrounding }) ||
		record.requestFlags() != "full,no_tools,auto_search,auto_code,auto_used" {
		t.Fatalf("换号后交出的输出里有自动搜索的来源，应补 auto_used：%s", record.requestFlags())
	}
}

// TestAutoToolInteractionNoop 见 docs/auto-tools.md 10.I5：经 Interaction 通道生成的模型（Omni，能力码没有工具码）AutoTools 无效：发往上游的请求不带工具，
// 没有自动工具的日志与标志（条件表第 3 条，静默）
func TestAutoToolInteractionNoop(t *testing.T) {
	model, _ := autoToolModel("omni-test")
	defaults := GenerationDefaults{MaxOutputTokens: 8192, InteractionStream: true}
	request := autoToolRequest(model.ID, "网络搜索最新新闻，再运行这段代码")
	record := NewInterruptRecord("no_tools", nil)
	upstream := &longUpstream{streams: []string{"[]"}}
	infos := &infoRecorder{}
	ctx := ContextWithInterruptRecord(infos.context(context.Background()), record)
	if events, err := longClient(t, upstream, model, defaults).Generate(ctx, request); err == nil {
		longCollect(t, events)
	}
	calls := upstream.snapshot()
	if len(calls) != 1 || len(calls[0].request.Tools.Google) != 0 || len(calls[0].request.autoTools) != 0 {
		t.Fatalf("Interaction 请求不应带自动工具：%+v", calls)
	}
	if lines := infos.matching(autoToolsLogPrefix); len(lines) != 0 || record.requestFlags() != "no_tools" {
		t.Fatalf("不应有自动工具的日志与标志：%q %s", lines, record.requestFlags())
	}
}

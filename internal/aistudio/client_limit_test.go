package aistudio

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// 按普通请求处理的请求被客户端给出的最大输出截断时照官网如实返回（output_limit.go 的 clientLimitReached）：思考或正文把额度用完、还没调用必须调用的工具，不算违约、
// 不重新生成。只有思考、没有工具约束的请求本来就不重新生成，见 app/plain_max_output_test.go

// clientLimitNote 为不重新生成时请求说明的一行
const clientLimitNote = "要求调用工具 " + guardFunction + "，回复写到客户端给出的最大输出 16 仍没有调用，按 max_tokens 结束，不重新生成"

// clientLimitContext 把请求说明与请求日志的 INFO 都记进 notes
func clientLimitContext(notes *noteRecorder) context.Context {
	return ContextWithRequestInfoObserver(notes.context(context.Background()), func(info string) {
		notes.mu.Lock()
		notes.notes = append(notes.notes, info)
		notes.mu.Unlock()
	})
}

// clientLimitKinds 把事件流写成各事件的种类与文字，便于比较
func clientLimitKinds(events []Event) string {
	var parts []string
	for _, event := range events {
		switch event.Kind {
		case EventText, EventReasoning:
			parts = append(parts, string(event.Kind)+"("+event.Text+")")
		case EventFinish:
			parts = append(parts, string(event.Kind)+"("+event.FinishReason+")")
		default:
			parts = append(parts, string(event.Kind))
		}
	}
	return strings.Join(parts, " ")
}

// TestClientLimitRequiredTool 必须调用工具的请求经 Playground 发送（单轮上限 65536）：回复写到客户端给出的最大输出仍没有调用时只发一次，扣住的思考与正文按顺序
// 交出、按 max_tokens 结束；上限不是客户端给的（没给、被下限提高、截到单轮上限）、结束原因不是 max_tokens、或违约的是别的情形时照旧重新生成
func TestClientLimitRequiredTool(t *testing.T) {
	const limitFrame = `[[[null,2]],null,[10,3,29,null,null,null,null,null,null,16]]`
	cut := regenStream("", guardThoughtFrame, guardTextFrame, limitFrame)
	for _, test := range []struct {
		name   string
		client int64
		floor  int64
		first  string
		change func(*GenerateRequest)
		// unlimited 为模型目录没有单轮上限（long-、full- 建不出续写计划，按普通请求处理）
		unlimited bool
		// want 为只发一次时的事件，空为照旧重新生成（第二次交出调用）
		want string
	}{
		{name: "思考与正文", client: 16, first: cut, want: "reasoning(thinking) text(plain answer) usage finish(max_tokens)"},
		{name: "只有思考", client: 16, first: regenStream("", guardThoughtFrame, limitFrame), want: "reasoning(thinking) usage finish(max_tokens)"},
		{name: "什么都没有", client: 16, first: regenStream("", limitFrame), want: "usage finish(max_tokens)"},
		{name: "思考不返回", client: 16, first: cut, change: func(r *GenerateRequest) { r.Config.HideThinking = true },
			want: "text(plain answer) usage finish(max_tokens)"},
		{name: "停止序列只写了开头", client: 16, first: cut, change: func(r *GenerateRequest) { r.Config.StopSequences = []string{"answer!"} },
			want: "reasoning(thinking) text(plain ) text(answer) usage finish(max_tokens)"},
		{name: "恰好为单轮上限", client: 65536, first: cut, want: "reasoning(thinking) text(plain answer) usage finish(max_tokens)"},
		{name: "没给", first: cut},
		{name: "0按没给", client: -1, first: cut},
		{name: "被下限提高", client: 16, floor: 60000, first: cut},
		{name: "下限不高于客户端", client: 16, floor: 16, first: cut, want: "reasoning(thinking) text(plain answer) usage finish(max_tokens)"},
		{name: "截到单轮上限", client: 100000, first: cut},
		{name: "写完没有调用", client: 16, first: regenStream("", guardTextFrame, regenStopFrame)},
		{name: "调用格式错误", client: 16, first: regenStream("", regenMalformedFrame)},
		{name: "调用了没选的函数", client: 16, first: regenStream("", guardOtherCallFrom, limitFrame)},
		{name: "long-", client: 16, first: cut, change: func(r *GenerateRequest) { r.LongOutput = true }},
		{name: "full-", client: 16, first: cut, change: func(r *GenerateRequest) { r.FullOutput = true }},
		{name: "建不出续写计划的long-", client: 16, first: cut, unlimited: true, change: func(r *GenerateRequest) { r.LongOutput = true },
			want: "reasoning(thinking) text(plain answer) usage finish(max_tokens)"},
		{name: "建不出续写计划的full-", client: 16, first: cut, unlimited: true, change: func(r *GenerateRequest) { r.FullOutput = true },
			want: "reasoning(thinking) text(plain answer) usage finish(max_tokens)"},
		{name: "抗截断关闭的long-", client: 16, first: cut, change: func(r *GenerateRequest) { r.LongOutput, r.AntiTruncation = true, legacyOptions() }},
		{name: "建不出续写计划的抗截断关闭的long-", client: 16, first: cut, unlimited: true,
			change: func(r *GenerateRequest) { r.LongOutput, r.AntiTruncation = true, legacyOptions() },
			want:   "reasoning(thinking) text(plain answer) usage finish(max_tokens)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
				streamResponse(test.first), streamResponse(regenStream("", guardCallFrame, regenStopFrame)),
			}}
			request := guardRequest(t, guardTools("required", guardFunction, false))
			request.MinOutputTokens = test.floor
			if test.client != 0 {
				client := max(test.client, 0)
				request.Config.MaxOutputTokens = &client
			}
			if test.change != nil {
				test.change(&request)
			}
			client := guardClient(t, "test", upstream)
			if test.unlimited {
				entry := client.catalogs["alice@example.com"].entries["test"]
				entry.defaults.MaxOutputTokens = 0
				client.catalogs["alice@example.com"].entries["test"] = entry
			}
			notes, budget := &noteRecorder{}, NewRegenerationBudget()
			ctx := ContextWithRegenerationBudget(clientLimitContext(notes), budget)
			events, err := client.Generate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			got := collectEvents(t, events)
			noted := notes.count("要求调用工具 " + guardFunction + "，回复写到客户端给出的最大输出")
			if test.want == "" {
				if upstream.calls() != 2 || budget.Used() != 1 || noted != 0 || got[len(got)-3].Kind != EventToolCall || guardContractError(got) != nil {
					t.Fatalf("应照旧重新生成：发送 %d 次，重新生成 %d 次，事件 %s，说明 %q", upstream.calls(), budget.Used(), clientLimitKinds(got), notes.notes)
				}
				return
			}
			if kinds := clientLimitKinds(got); kinds != test.want {
				t.Fatalf("事件 = %s，期望 %s", kinds, test.want)
			}
			if usage := got[len(got)-2].Usage; usage == nil || usage.InputTokens != 10 || usage.ReasoningTokens != 16 {
				t.Fatalf("用量 = %+v", usage)
			}
			if upstream.calls() != 1 || budget.Used() != 0 || noted != 1 || notes.count("工具约束未满足") != 0 {
				t.Fatalf("应只发一次：发送 %d 次，重新生成 %d 次，说明 %q", upstream.calls(), budget.Used(), notes.notes)
			}
			if test.client == 16 && notes.count(clientLimitNote) != 1 {
				t.Fatalf("请求说明 = %q，期望 %q", notes.notes, clientLimitNote)
			}
		})
	}
}

// TestClientLimitInterruptRecord 先因函数调用格式错误重新生成一次、第二次写到客户端给出的最大输出：第二次扣住的内容交给了客户端，中断记录（用量账本的
// interrupts 列）里它带已交出标记 d，被放弃的第一次不带
func TestClientLimitInterruptRecord(t *testing.T) {
	const limitFrame = `[[[null,2]],null,[10,3,29,null,null,null,null,null,null,16]]`
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream("", regenMalformedFrame)), streamResponse(regenStream("", guardThoughtFrame, guardTextFrame, limitFrame)),
	}}
	request := guardRequest(t, guardTools("required", guardFunction, false))
	request.Config.MaxOutputTokens = plainOfficialMax(16)
	notes, published := &noteRecorder{}, ""
	record := NewInterruptRecord("functions", func(text string) { published = text })
	ctx := ContextWithInterruptRecord(ContextWithRegenerationBudget(clientLimitContext(notes), NewRegenerationBudget()), record)
	events, err := guardClient(t, "test", upstream).Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	got := collectEvents(t, events)
	if kinds := clientLimitKinds(got); upstream.calls() != 2 || kinds != "reasoning(thinking) text(plain answer) usage finish(max_tokens)" {
		t.Fatalf("发送 %d 次，事件 %s", upstream.calls(), kinds)
	}
	first, second, ok := strings.Cut(record.String(), ";")
	if !ok || !strings.HasPrefix(first, "1.f=malformed_function_call,v0,") || !strings.HasPrefix(second, "2.g=max_tokens,d,v12,") {
		t.Fatalf("中断记录 = %q，期望第二段带已交出标记", record)
	}
	if published != record.String() {
		t.Fatalf("写进访问日志的 = %q，期望与最后的中断记录 %q 相同", published, record)
	}
}

// TestClientLimitReached 目录没有单轮上限时客户端的值原样发送，算客户端的上限；不发最大输出的模型（NoMaxOutputTokens）与没有结束事件时不算。放弃等调用之后
// 的事件照常放行
func TestClientLimitReached(t *testing.T) {
	client := int64(16)
	request := GenerateRequest{Config: GenerationConfig{MaxOutputTokens: &client}}
	limited := &Event{Kind: EventFinish, FinishReason: "max_tokens"}
	for name, test := range map[string]struct {
		defaults GenerationDefaults
		finish   *Event
		want     bool
	}{
		"有单轮上限":   {defaults: GenerationDefaults{MaxOutputTokens: 8192}, finish: limited, want: true},
		"没有单轮上限":  {finish: limited, want: true},
		"不发最大输出":  {defaults: GenerationDefaults{MaxOutputTokens: 8192, NoMaxOutputTokens: true}, finish: limited},
		"没有结束事件":  {defaults: GenerationDefaults{MaxOutputTokens: 8192}},
		"结束原因不同":  {defaults: GenerationDefaults{MaxOutputTokens: 8192}, finish: &Event{Kind: EventFinish, FinishReason: "stop"}},
		"超过单轮上限时": {defaults: GenerationDefaults{MaxOutputTokens: 15}, finish: limited},
	} {
		if got := clientLimitReached(request, modelEntry{defaults: test.defaults}, ChannelPlayground, nil, test.finish, false); got != test.want {
			t.Errorf("%s：%v，期望 %v", name, got, test.want)
		}
	}
	guard := newToolGuard(guardRequest(t, guardTools("required", guardFunction, false)).toolContract)
	if pass, held, _ := guard.admit(Event{Kind: EventText, Text: "甲"}); len(pass) != 0 || !held {
		t.Fatalf("调用出现之前应扣住：%v", pass)
	}
	if events := guard.yield(); len(events) != 1 || events[0].Text != "甲" || len(guard.held) != 0 {
		t.Fatalf("交出的事件 = %v", events)
	}
	if pass, held, _ := guard.admit(Event{Kind: EventText, Text: "乙"}); len(pass) != 1 || held {
		t.Fatalf("之后的事件应放行：%v", pass)
	}
}

// TestClientLimitRequiredToolSegments 必须调用工具、按官网分段的请求：写满客户端给出的总上限仍没有调用时不重新生成，各段扣住的内容一并交出；没写满总上限就停下
// （要求续写却没给 token）、总上限被封顶（不是客户端给的值）、续写后的输入超限时照旧按违约处理
func TestClientLimitRequiredToolSegments(t *testing.T) {
	first := longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 10, 32768, 32778))
	again := longStream(longTextFrame("重来", false), handbackCall, longFinishFrame(1, "", 10, 5, 15))
	tooLong := &RPCError{StatusCode: 400, Code: 3, Message: "The input token count exceeds the maximum number of tokens allowed 131072"}
	second := func(code int, output int64) string {
		return longStream(longTextFrame("第二段", false), longFinishFrame(code, "tok-2", 10, output, 10+output))
	}
	for _, test := range []struct {
		name    string
		client  int64
		streams []string
		errs    map[int]error
		calls   int
		used    int
		text    string
		output  int64
		missing bool
	}{
		{name: "写满总上限", client: 60000, streams: []string{first, second(2, 27232), again}, calls: 2, text: "第一段第二段", output: 60000},
		{name: "写到总上限而用量略少", client: 60000, streams: []string{first, second(2, 27000), again}, calls: 2, text: "第一段第二段", output: 59768},
		{name: "以22写满总上限", client: 60000, streams: []string{first, second(22, 27232), again}, calls: 2, text: "第一段第二段", output: 60000},
		{name: "第一段没给token", client: 60000, calls: 2, used: 1, text: "重来", output: 5,
			streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(22, "", 10, 32768, 32778)), again}},
		{name: "最后一段写完也没调用", client: 60000, streams: []string{first, second(1, 27232), again}, calls: 3, used: 1, text: "重来", output: 5},
		{name: "总上限被封顶", client: 100000, streams: []string{first, second(2, 32768), again}, calls: 3, used: 1, text: "重来", output: 5},
		{name: "续写后的输入超限", client: 60000, streams: []string{first, "", again}, calls: 2, missing: true,
			errs: map[int]error{1: tooLong}},
		{name: "写完最后一段重新生成后续写的输入超限", client: 60000, streams: []string{first, second(1, 27232), first, "", again}, calls: 4, used: 1, missing: true,
			errs: map[int]error{3: tooLong}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := handbackModel()
			upstream := &longUpstream{literal: true, streams: test.streams, errs: test.errs}
			notes := &noteRecorder{}
			ctx, budget := regenerationTestBudget(clientLimitContext(notes))
			request := handbackRequest(t, model.ID, false, func(r *GenerateRequest) { r.Config.MaxOutputTokens = &test.client })
			summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			if len(calls) != test.calls || int(budget.Used()) != test.used || summary.text != test.text {
				t.Fatalf("上游 %d 次，重新生成 %d 次，%+v；说明 %q", len(calls), budget.Used(), summary, notes.notes)
			}
			var violation *ToolContractError
			if test.missing {
				if len(summary.errs) != 1 || !errors.As(summary.errs[0], &violation) || notes.count("回复写到客户端给出的最大输出") != 0 {
					t.Fatalf("错误 = %v，期望按违约结束；说明 %q", summary.errs, notes.notes)
				}
				return
			}
			if len(summary.errs) != 0 || len(summary.usages) != 1 || summary.usages[0].OutputTokens != test.output || len(summary.finishes) != 1 {
				t.Fatalf("%+v，期望正常结束、输出 %d", summary, test.output)
			}
			if limited := test.used == 0; limited != (summary.finishes[0] == "max_tokens") || limited != (summary.tools == 0) ||
				limited != (notes.count("回复写到客户端给出的最大输出 60000 仍没有调用") == 1) {
				t.Fatalf("%+v，说明 %q", summary, notes.notes)
			}
		})
	}
}

// TestClientLimitRequiredToolBuild 经 Build 发送：正文照常先交出，被客户端给出的最大输出截断、没有调用时按 max_tokens 结束、不报违约；没给上限或写完没有调用时照旧
// 以违约结束。抗截断关闭的 long- 经 Build 按普通请求发送客户端的值，同样不报违约；抗截断开着的 long- 照旧。都只发一次
func TestClientLimitRequiredToolBuild(t *testing.T) {
	const textChunk = `{"candidates":[{"content":{"role":"model","parts":[{"text":"plain answer"}]}}]}`
	finishChunk := func(reason string) string {
		return `{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"` + reason +
			`"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`
	}
	for _, test := range []struct {
		name, finish string
		client       int64
		limited      bool
		change       func(*GenerateRequest)
	}{
		{name: "被截断", finish: "MAX_TOKENS", client: 16, limited: true},
		{name: "没给上限", finish: "MAX_TOKENS"},
		{name: "写完没有调用", finish: "STOP", client: 16},
		{name: "抗截断关闭的long-", finish: "MAX_TOKENS", client: 16, limited: true, change: func(r *GenerateRequest) {
			r.LongOutput, r.AntiTruncation = true, legacyOptions()
		}},
		{name: "抗截断关闭的long-，被下限提高", finish: "MAX_TOKENS", client: 16, change: func(r *GenerateRequest) {
			r.LongOutput, r.AntiTruncation, r.MinOutputTokens = true, legacyOptions(), 60000
		}},
		{name: "long-", finish: "MAX_TOKENS", client: 16, change: func(r *GenerateRequest) { r.LongOutput = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(guardBuildStream(t, textChunk, finishChunk(test.finish)))}}
			notes := &noteRecorder{}
			ctx := ContextWithAccountLease(clientLimitContext(notes), &AccountLease{channel: ChannelBuild, account: &Account{ID: "alice@example.com"}})
			request := guardRequest(t, guardTools("required", guardFunction, false))
			if test.client > 0 {
				request.Config.MaxOutputTokens = &test.client
			}
			if test.change != nil {
				test.change(&request)
			}
			events, err := guardClient(t, "test", upstream).Generate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			got := collectEvents(t, events)
			guardSingleSend(t, upstream, notes)
			if (guardContractError(got) == nil) != test.limited || (notes.count(clientLimitNote) == 1) != test.limited || !guardHasText(got, "plain answer") {
				t.Fatalf("事件 = %s，说明 %q，期望截断 %v", clientLimitKinds(got), notes.notes, test.limited)
			}
			if test.limited && clientLimitKinds(got) != "text(plain answer) usage finish(max_tokens)" {
				t.Fatalf("事件 = %s", clientLimitKinds(got))
			}
		})
	}
}

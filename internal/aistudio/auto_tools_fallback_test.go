package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// 自动打开内置工具失败兜底在普通请求（含抗截断关闭的 long-）上的测试（docs/auto-tools.md 10.E1–E14 中不涉及抗截断范围的部分、10.C3 的“判断时机”、
// 10.I3 的 HideThinking 签名扣住）。E 组的流式用例默认用命中 4.8、但不命中提前开词表的提示“最新新闻”（设计里举的“搜一下最新新闻”会命中提前开的 S5，
// 第一次发送就带搜索）。假上游，不联网

// autoFallbackUpstream 为兜底测试的上游：按调用顺序把 rounds 渲染成对应通道的响应（Playground 为 GenerateContent 帧，Build 为代理响应），raw 中同一下标
// 非空时照它原样返回 Playground 流，bodies 中同一下标非空时以它为响应体（模拟上游在帧之间停顿），errs 中同一下标非空时这次发送以它失败（发送阶段的
// 上游错误）；记下每次发送的请求与请求体。请求带结束标记规则（long-、full-）时模拟听话的模型，在 stop 之前补 "\n[[END]]"（rounds 按 parityRound.obeyed，
// raw 按 obeyEndMarker），literal 为照原样返回
type autoFallbackUpstream struct {
	mu      sync.Mutex
	rounds  []parityRound
	raw     map[int]string
	bodies  map[int]io.ReadCloser
	errs    map[int]error
	send    func(ctx context.Context, index int)
	calls   []autoFallbackCall
	literal bool
}

// autoFallbackCall 为上游收到的一次请求：body 为 Playground 请求体（JSON 数组），build 为 Build 代理请求里的 Gemini API 请求
type autoFallbackCall struct {
	request GenerateRequest
	body    []any
	raw     string
	build   map[string]json.RawMessage
}

func (upstream *autoFallbackUpstream) DoProtected(ctx context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	call := autoFallbackCall{request: request, raw: string(rpc.Body)}
	if rpc.Method == "GenerateContent" {
		if err := json.Unmarshal(rpc.Body, &call.body); err != nil {
			return nil, err
		}
	} else {
		var wire []any
		if err := json.Unmarshal(rpc.Body, &wire); err != nil {
			return nil, err
		}
		body, _ := wire[1].(string)
		call.raw = body
		if err := json.Unmarshal([]byte(body), &call.build); err != nil {
			return nil, err
		}
	}
	upstream.mu.Lock()
	index := len(upstream.calls)
	upstream.calls = append(upstream.calls, call)
	upstream.mu.Unlock()
	if upstream.send != nil {
		upstream.send(ctx, index)
	}
	if err := upstream.errs[index]; err != nil {
		return nil, err
	}
	obey := !upstream.literal && strings.Contains(string(rpc.Body), "Completion marker:")
	var body io.ReadCloser
	switch {
	case upstream.bodies[index] != nil:
		body = upstream.bodies[index]
	case upstream.raw[index] != "":
		raw := upstream.raw[index]
		if obey {
			raw = obeyEndMarker(raw)
		}
		body = io.NopCloser(strings.NewReader(raw))
	case index >= len(upstream.rounds):
		return nil, fmt.Errorf("测试上游没有第 %d 次的响应", index+1)
	default:
		round := upstream.rounds[index]
		if obey {
			round = round.obeyed()
		}
		switch rpc.Method {
		case "GenerateContent":
			body = round.playground()
		case buildProxyStreamedMethod:
			body = round.buildStream()
		default:
			body = round.buildUnary()
		}
	}
	return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: body}, nil
}

func (upstream *autoFallbackUpstream) snapshot() []autoFallbackCall {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return slices.Clone(upstream.calls)
}

// autoFallbackResult 为一次运行的结果（err 为 Generate 在发送阶段返回的错误，没有时为 nil）
type autoFallbackResult struct {
	err    error
	events []Event
	calls  []autoFallbackCall
	notes  *noteRecorder
	infos  *infoRecorder
	record *InterruptRecord
	clock  *fakeFirstEventClock
	budget *RegenerationBudget
}

// autoFallbackSetup 为一次运行的环境：channel 为 playground（默认）、build；model 为空时用三种工具都支持的模型，defaults 为空时用它的目录默认值
// （单轮上限 8192，没有官网续写）；noVariant 为不挂换随机后缀的函数；window 为首事件超时（0 为关闭）；wrap 再包一层上下文；prepare 调整上游
type autoFallbackSetup struct {
	channel   string
	model     *Model
	defaults  *GenerationDefaults
	noVariant bool
	window    time.Duration
	wrap      func(context.Context) context.Context
	prepare   func(*autoFallbackUpstream)
}

// autoFallbackRun 发一个请求，返回事件、上游收到的请求、WARN/INFO 说明、中断记录、首事件计时与重新生成次数（Generate 返回错误时测试失败）
func autoFallbackRun(t *testing.T, request GenerateRequest, setup autoFallbackSetup, rounds ...parityRound) autoFallbackResult {
	t.Helper()
	client, upstream := autoFallbackClient(t, setup, rounds...)
	result := autoFallbackGenerate(t, client, upstream, request, setup)
	if result.err != nil {
		t.Fatal(result.err)
	}
	return result
}

// autoFallbackClient 按环境建假上游与目录里只有测试模型的 Client（同一个 Client 可以连发几个请求，上游按发送顺序取 rounds）
func autoFallbackClient(t *testing.T, setup autoFallbackSetup, rounds ...parityRound) (*Client, *autoFallbackUpstream) {
	t.Helper()
	model, defaults := autoToolModel("auto-test")
	if setup.model != nil {
		model = *setup.model
	}
	if setup.defaults != nil {
		defaults = *setup.defaults
	}
	upstream := &autoFallbackUpstream{rounds: rounds}
	if setup.prepare != nil {
		setup.prepare(upstream)
	}
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
	return client, upstream
}

// autoFallbackGenerate 在 client 上发一个请求（上游收到的请求只取这个请求发出的那几次），Generate 返回错误时记进结果的 err
func autoFallbackGenerate(t *testing.T, client *Client, upstream *autoFallbackUpstream, request GenerateRequest, setup autoFallbackSetup) autoFallbackResult {
	t.Helper()
	before := len(upstream.snapshot())
	result := autoFallbackResult{
		notes: &noteRecorder{}, infos: &infoRecorder{}, record: NewInterruptRecord("no_tools", nil), clock: &fakeFirstEventClock{restartOK: true, window: setup.window},
		budget: NewRegenerationBudget(),
	}
	ctx := result.infos.context(result.notes.context(context.Background()))
	ctx = ContextWithInterruptRecord(ctx, result.record)
	ctx = ContextWithFirstEventClock(ctx, result.clock)
	ctx = ContextWithRegenerationBudget(ctx, result.budget)
	if !setup.noVariant {
		ctx = variantContext(ctx)
	}
	if setup.channel == "build" {
		ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
	}
	if setup.wrap != nil {
		ctx = setup.wrap(ctx)
	}
	events, err := client.Generate(ctx, request)
	if err != nil {
		result.err = err
	} else {
		result.events = longCollect(t, events)
	}
	result.calls = upstream.snapshot()[before:]
	return result
}

// 上游输出的片段
var (
	autoSearchFinish = parityChunk{finish: "MALFORMED_FUNCTION_CALL", message: "Malformed function call: call:google_search{queries:[最新新闻 今日头条]}", usage: [3]int64{10, 5, 15}}
	autoCodeFinish   = parityChunk{finish: "MALFORMED_FUNCTION_CALL", message: "Malformed function call: call:code_execution{code:print(2**10)}", usage: [3]int64{10, 5, 15}}
	autoLookupFinish = parityChunk{finish: "MALFORMED_FUNCTION_CALL", message: "Malformed function call: call:lookup{}", usage: [3]int64{10, 5, 15}}
	autoOddFinish    = parityChunk{finish: "MALFORMED_FUNCTION_CALL", message: "Malformed function call: something odd", usage: [3]int64{10, 5, 15}}
	autoURLFinish    = parityChunk{finish: "UNEXPECTED_TOOL_CALL", message: "print(default_api.url_context(url='https://example.com/a'))", usage: [3]int64{10, 5, 15}}
)

// autoRound 把片段拼成一次发送的上游响应
func autoRound(chunks ...parityChunk) parityRound {
	return parityRound{chunks: chunks}
}

// autoAnswer 为“思考 + 正文 + stop”的一次发送
func autoAnswer(thought, text string) parityRound {
	return autoRound(pThought(thought), pText(text), pFinish("STOP"))
}

// autoEventDigest 把事件写成可比较的摘要（调用 ID、到达时刻等随运行变化的不写）
func autoEventDigest(events []Event) string {
	var out []string
	for _, event := range events {
		item := string(event.Kind)
		switch event.Kind {
		case EventText, EventReasoning:
			item += "=" + event.Text + "|" + event.ThoughtSignature
		case EventThoughtSignature:
			item += "=" + event.ThoughtSignature
		case EventToolCall:
			if event.ToolCall != nil {
				item += "=" + event.ToolCall.Name + string(event.ToolCall.Arguments)
			}
		case EventExecutableCode:
			if event.ExecutableCode != nil {
				item += "=" + event.ExecutableCode.Code
			}
		case EventUsage:
			if event.Usage != nil {
				item += fmt.Sprintf("=%d/%d/%d", event.Usage.InputTokens, event.Usage.OutputTokens, event.Usage.TotalTokens)
			}
		case EventFinish:
			item += fmt.Sprintf("=%s|%s|%s|%v|%v", event.FinishReason, event.ProviderReason, event.FinishMessage, event.FinishUnreadable, event.PromptBlocked)
		case EventError:
			item += fmt.Sprintf("=%v", event.Err)
		}
		out = append(out, item)
	}
	return strings.Join(out, " ; ")
}

// autoDurationPattern 为日志里随运行变化的时长；autoWantFlagPattern 为中断记录日志行“请求标志”里的 want_*（设计允许多出的标志）
var (
	autoDurationPattern = regexp.MustCompile(`\d+(\.\d+)?(ns|µs|us|ms|s|m|h)\b`)
	autoWantFlagPattern = regexp.MustCompile(`,want_(search|url|code)`)
)

// autoLines 返回说明（dropAuto 为去掉自动打开内置工具的行、去掉中断记录日志行里的 want_* 标志，即设计允许多出的部分），时长换成 <dur>
func autoLines(lines []string, dropAuto bool) []string {
	var out []string
	for _, line := range lines {
		if dropAuto && strings.HasPrefix(line, autoToolsLogPrefix) {
			continue
		}
		if dropAuto {
			line = autoWantFlagPattern.ReplaceAllString(line, "")
		}
		out = append(out, autoDurationPattern.ReplaceAllString(line, "<dur>"))
	}
	return out
}

// autoAssertSameAsOff 断言 early/fallback 下的结果与同样输入 off（AutoTools 为 nil）时相同：发送次数、客户端事件（内容与顺序）、结束原因、中断记录序列化
// 结果、WARN 说明与 INFO 说明（去掉自动打开内置工具的行，即 L4/L5/L6）
func autoAssertSameAsOff(t *testing.T, name string, got, off autoFallbackResult) {
	t.Helper()
	if len(got.calls) != len(off.calls) {
		t.Errorf("%s：上游 %d 次，off 为 %d 次", name, len(got.calls), len(off.calls))
	}
	if a, b := autoEventDigest(got.events), autoEventDigest(off.events); a != b {
		t.Errorf("%s：客户端事件与 off 不同：\n得到 %s\noff  %s", name, a, b)
	}
	if a, b := got.record.String(), off.record.String(); a != b {
		t.Errorf("%s：中断记录与 off 不同：\n得到 %s\noff  %s", name, a, b)
	}
	got.notes.mu.Lock()
	gotNotes := autoLines(got.notes.notes, true)
	got.notes.mu.Unlock()
	off.notes.mu.Lock()
	offNotes := autoLines(off.notes.notes, true)
	off.notes.mu.Unlock()
	if fmt.Sprint(gotNotes) != fmt.Sprint(offNotes) {
		t.Errorf("%s：WARN 说明与 off 不同：\n得到 %q\noff  %q", name, gotNotes, offNotes)
	}
	got.infos.mu.Lock()
	gotInfos := autoLines(got.infos.infos, true)
	got.infos.mu.Unlock()
	off.infos.mu.Lock()
	offInfos := autoLines(off.infos.infos, true)
	off.infos.mu.Unlock()
	if fmt.Sprint(gotInfos) != fmt.Sprint(offInfos) {
		t.Errorf("%s：INFO 说明与 off 不同：\n得到 %q\noff  %q", name, gotInfos, offInfos)
	}
}

// autoOff 返回关闭自动工具的同一请求
func autoOff(request GenerateRequest) GenerateRequest {
	request.AutoTools = nil
	return request
}

// autoStreaming 返回流式的同一请求
func autoStreaming(request GenerateRequest) GenerateRequest {
	request.Stream = true
	return request
}

// autoFallbackMode 返回 fallback 模式（不提前开）的同一请求
func autoFallbackMode(request GenerateRequest) GenerateRequest {
	request.AutoTools = &AutoToolsOptions{}
	return request
}

// autoWire6 返回 Playground 请求体第 7 项（工具位）的 JSON 写法
func autoWire6(t *testing.T, call autoFallbackCall) string {
	t.Helper()
	if len(call.body) <= 6 {
		return "<absent>"
	}
	encoded, err := json.Marshal(call.body[6])
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// autoLastUser 返回发往上游的请求最后一条用户消息的文字
func autoLastUser(call autoFallbackCall) string {
	return lastUserText(call.request.Contents)
}

// autoAutoLines 返回自动打开内置工具的 INFO 与 WARN 行（时长换成 <dur>）
func autoAutoLines(result autoFallbackResult) (infos, notes []string) {
	result.infos.mu.Lock()
	for _, line := range result.infos.infos {
		if strings.HasPrefix(line, autoToolsLogPrefix) {
			infos = append(infos, autoDurationPattern.ReplaceAllString(line, "<dur>"))
		}
	}
	result.infos.mu.Unlock()
	result.notes.mu.Lock()
	for _, line := range result.notes.notes {
		if strings.HasPrefix(line, autoToolsLogPrefix) {
			notes = append(notes, autoDurationPattern.ReplaceAllString(line, "<dur>"))
		}
	}
	result.notes.mu.Unlock()
	return infos, notes
}

const (
	// autoSearchWire 为只带搜索时 Playground 请求第 7 项的写法（docs/auto-tools.md 3.2）
	autoSearchWire = `[[null,null,null,[null,[[]]]]]`
	autoL5         = "自动打开内置工具 | 思考先扣住，等正文开始或本次生成结束再交出（模型若去调没开的内置工具，可同账号打开它重新生成） | 首个上游事件=<dur>"
	autoL3First    = "自动打开内置工具 | 客户端还没收到内容，模型去调没开的 google_search：同账号打开它重新生成 | 第 1/2 次 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search | 本次耗时=<dur> | 输入=已打开 google_search，已换随机后缀"
)

// TestAutoToolFallbackThoughtSearch 见 docs/auto-tools.md 10.E1、E2：普通请求，思考 + 10 + call:google_search{queries:[…]}（流式用命中 4.8 的提示与非流式各一）：
// 上游 2 次；第 2 次请求第 7 项为搜索、系统指令没有工具说明、随机后缀已换；客户端事件里没有第 1 次的思考，只有第 2 次的思考与正文，用量一次；暂停首事件计时；
// L5、L3 原文，日志里不出现查询词与结束说明原文；标志 regen_search；中断记录第 1 段“已交出=否”、下一步为同账号重新生成。无思考时同样兜底、不写 L5
func TestAutoToolFallbackThoughtSearch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "非流式", true: "流式"}[stream]
		request := autoToolRequest("auto-test", "最新新闻")
		request.Stream = stream
		result := autoFallbackRun(t, request, autoFallbackSetup{}, autoRound(pThought("第一次思考"), autoSearchFinish), autoAnswer("第二次思考", "带来源的回答"))
		if len(result.calls) != 2 {
			t.Fatalf("%s：上游 %d 次", name, len(result.calls))
		}
		if got := autoWire6(t, result.calls[0]); got != "<absent>" && got != "null" {
			t.Fatalf("%s：第 1 次不应带工具：%s", name, got)
		}
		if got := autoWire6(t, result.calls[1]); got != autoSearchWire {
			t.Fatalf("%s：第 2 次请求第 7 项 = %s", name, got)
		}
		if strings.Contains(result.calls[1].raw, "Tool availability") || result.calls[1].request.toolHint != "" {
			t.Fatalf("%s：兜底的那次不应加工具说明", name)
		}
		if autoLastUser(result.calls[0]) != "最新新闻" || autoLastUser(result.calls[1]) != "最新新闻"+variantMarker+"1" {
			t.Fatalf("%s：随机后缀：%q → %q", name, autoLastUser(result.calls[0]), autoLastUser(result.calls[1]))
		}
		if got := autoEventDigest(result.events); got != "reasoning=第二次思考| ; text=带来源的回答| ; usage=10/5/15 ; finish=stop|||false|false" {
			t.Fatalf("%s：客户端事件 = %s", name, got)
		}
		if result.clock.pauses.Load() != 1 {
			t.Fatalf("%s：扣住思考时应暂停首事件计时一次，实际 %d", name, result.clock.pauses.Load())
		}
		infos, notes := autoAutoLines(result)
		if fmt.Sprint(infos) != "["+autoL5+"]" || fmt.Sprint(notes) != "["+autoL3First+"]" {
			t.Fatalf("%s：日志\nINFO %q\nWARN %q", name, infos, notes)
		}
		for _, lines := range [][]string{result.notes.notes, result.infos.infos} {
			for _, line := range lines {
				if strings.Contains(line, "最新新闻") || strings.Contains(line, "今日头条") || strings.Contains(line, "queries") {
					t.Fatalf("%s：日志不应含查询词、提示或结束说明原文：%q", name, line)
				}
			}
		}
		if flags := result.record.requestFlags(); flags != "no_tools,regen_search" {
			t.Fatalf("%s：标志 = %s", name, flags)
		}
		if result.budget.Used() != 1 {
			t.Fatalf("%s：兜底应占用 1 次重新生成，实际 %d", name, result.budget.Used())
		}
		lines := interruptLines(result.notes)
		if len(lines) != 1 || !strings.Contains(lines[0], "| 已交出=否 |") ||
			!strings.HasSuffix(lines[0], "下一步=同账号重新生成（输入=已打开 google_search，已换随机后缀）") {
			t.Fatalf("%s：中断记录 = %q", name, lines)
		}
		if record := result.record.String(); !strings.HasPrefix(record, "1.f=malformed_function_call,v0,") {
			t.Fatalf("%s：中断记录第 1 段应为未交出：%s", name, record)
		}
	}
	// E2：无思考 + 10，同样兜底，不写 L5、不暂停首事件计时
	result := autoFallbackRun(t, autoStreaming(autoToolRequest("auto-test", "你好")), autoFallbackSetup{}, autoRound(autoSearchFinish), autoAnswer("想", "答"))
	infos, notes := autoAutoLines(result)
	if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != autoSearchWire || len(infos) != 0 || fmt.Sprint(notes) != "["+autoL3First+"]" ||
		result.clock.pauses.Load() != 0 {
		t.Fatalf("无思考：上游 %d 次，INFO %q，WARN %q，暂停 %d", len(result.calls), infos, notes, result.clock.pauses.Load())
	}
}

// TestAutoToolFallbackSignals 见 docs/auto-tools.md 10.E3–E5：12 + print(default_api.url_context(…)) 打开读网页；幽灵调用 google_search（有思考、无思考各一）
// 被截住，客户端收不到函数调用，第 2 次带搜索，结束事件不按“交出过函数调用”改写；代码执行片段被截住、打开代码执行
func TestAutoToolFallbackSignals(t *testing.T) {
	// E3
	result := autoFallbackRun(t, autoToolRequest("auto-test", "帮我看看"), autoFallbackSetup{}, autoRound(pThought("想"), autoURFinishOrSkip()), autoAnswer("想", "答"))
	if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != `[[null,null,null,null,null,null,null,[]]]` || result.record.requestFlags() != "no_tools,regen_url" {
		t.Fatalf("读网页：上游 %d 次，标志 %s", len(result.calls), result.record.requestFlags())
	}
	_, notes := autoAutoLines(result)
	if fmt.Sprint(notes) != "[自动打开内置工具 | 客户端还没收到内容，模型去调没开的 url_context：同账号打开它重新生成 | 第 1/2 次 | "+
		"迹象=结束原因 unexpected_tool_call，结束说明里的调用 default_api.url_context | 本次耗时=<dur> | 输入=已打开 url_context，已换随机后缀]" {
		t.Fatalf("读网页 L3 = %q", notes)
	}
	// E4：幽灵调用（有思考、无思考）
	for name, first := range map[string]parityRound{
		"有思考": autoRound(pThought("想"), parityChunk{call: "google_search"}, pFinish("STOP")),
		"无思考": autoRound(parityChunk{call: "google_search"}, pFinish("STOP")),
	} {
		result := autoFallbackRun(t, autoStreaming(autoToolRequest("auto-test", "最新新闻")), autoFallbackSetup{}, first, autoAnswer("第二次", "答"))
		summary := summarizeLong(result.events)
		if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != autoSearchWire || summary.tools != 0 || summary.text != "答" ||
			fmt.Sprint(summary.finishes) != "[stop]" {
			t.Fatalf("幽灵调用%s：上游 %d 次，事件 %s", name, len(result.calls), autoEventDigest(result.events))
		}
		if _, notes := autoAutoLines(result); len(notes) != 1 || !strings.Contains(notes[0], "迹象=幽灵函数调用 google_search") {
			t.Fatalf("幽灵调用%s：L3 = %q", name, notes)
		}
	}
	// E5：代码执行片段（ExecutableCode + CodeExecutionResult），没开代码执行
	code := longStream(`[[[[[[null,null,null,null,null,null,null,[1,"print(1)"]],[null,null,null,null,null,null,null,null,[1,"1"]]],"model"]]]]`, longFinishFrame(1, "", 10, 5, 15))
	result = autoFallbackRun(t, autoToolRequest("auto-test", "帮我看看这个"), autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{0: code}
	}}, parityRound{}, autoAnswer("想", "答"))
	if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != `[[[]]]` || strings.Contains(autoEventDigest(result.events), "executable_code") ||
		result.record.requestFlags() != "no_tools,regen_code" {
		t.Fatalf("代码执行片段：上游 %d 次，事件 %s，标志 %s", len(result.calls), autoEventDigest(result.events), result.record.requestFlags())
	}
	if _, notes := autoAutoLines(result); len(notes) != 1 || !strings.Contains(notes[0], "迹象=代码执行片段") {
		t.Fatalf("代码执行片段 L3 = %q", notes)
	}
}

// autoURFinishOrSkip 返回“12 + print(default_api.url_context(…))”的完成片段
func autoURFinishOrSkip() parityChunk {
	return autoURLFinish
}

// TestAutoToolFallbackNoSignal 见 docs/auto-tools.md 10.E6 与 E7 的第一句：没有信号（call:lookup{} 映射不到、other 带 print(google_search(…))、只有思考 + 空 STOP
// 且提示要求联网）与扣住后正常回答时，发送次数、客户端事件（内容与顺序）、结束原因、中断记录与日志（除 L5 外）与 off 完全相同；流式（命中 4.8）与非流式各跑
func TestAutoToolFallbackNoSignal(t *testing.T) {
	other := parityChunk{finish: "OTHER", message: "print(google_search(queries=['x']))", usage: [3]int64{10, 5, 15}}
	cases := []struct {
		name   string
		prompt string
		rounds []parityRound
	}{
		{"思考+call:lookup", "最新新闻", []parityRound{autoRound(pThought("想"), autoLookupFinish), autoAnswer("想", "答")}},
		{"无思考+call:lookup", "最新新闻", []parityRound{autoRound(autoLookupFinish), autoRound(autoLookupFinish), autoRound(autoLookupFinish)}},
		{"思考+other 带 print(google_search)", "最新新闻", []parityRound{autoRound(pThought("想"), other), autoAnswer("想", "答")}},
		{"只有思考+空 STOP", "请联网查一下最新新闻", []parityRound{autoRound(pThought("想"), pFinish("STOP")), autoAnswer("想", "答")}},
		{"扣住后正常回答", "最新新闻", []parityRound{autoAnswer("想", "答")}},
	}
	for _, test := range cases {
		for _, stream := range []bool{false, true} {
			request := autoToolRequest("auto-test", test.prompt)
			request.Stream = stream
			name := fmt.Sprintf("%s/流式=%v", test.name, stream)
			got := autoFallbackRun(t, autoFallbackMode(request), autoFallbackSetup{}, test.rounds...)
			off := autoFallbackRun(t, autoOff(request), autoFallbackSetup{}, test.rounds...)
			autoAssertSameAsOff(t, name, got, off)
			infos, notes := autoAutoLines(got)
			for _, line := range append(infos, notes...) {
				if line != autoL5 {
					t.Errorf("%s：没有信号时只应多 L5：%q", name, line)
				}
			}
			if got.record.requestFlags() != "no_tools" {
				t.Errorf("%s：标志 = %s", name, got.record.requestFlags())
			}
		}
	}
}

// autoDelayedBody 为在指定片段之前停顿的响应体（模拟上游在帧之间停顿）：pieces 依次交出，delays 为每段之前的停顿
type autoDelayedBody struct {
	pieces []string
	delays []time.Duration
	index  int
	reader *strings.Reader
}

func (body *autoDelayedBody) Read(buffer []byte) (int, error) {
	for body.reader == nil || body.reader.Len() == 0 {
		if body.index >= len(body.pieces) {
			return 0, io.EOF
		}
		if body.index < len(body.delays) && body.delays[body.index] > 0 {
			time.Sleep(body.delays[body.index])
		}
		body.reader = strings.NewReader(body.pieces[body.index])
		body.index++
	}
	return body.reader.Read(buffer)
}

func (body *autoDelayedBody) Close() error { return nil }

// autoDelayed 把帧按 delays 拆成停顿的响应体：frames[i] 之前停顿 delays[i]
func autoDelayed(frames []string, delays []time.Duration) *autoDelayedBody {
	pieces := make([]string, len(frames))
	for index, frame := range frames {
		prefix, suffix := ",", ""
		if index == 0 {
			prefix = "[["
		}
		if index == len(frames)-1 {
			suffix = "]]"
		}
		pieces[index] = prefix + frame + suffix
	}
	return &autoDelayedBody{pieces: pieces, delays: delays}
}

// autoSearch10Frame 为 Playground 的“10 + call:google_search{…}”完成帧
var autoSearch10Frame = `[[[null,10,null,"Malformed function call: call:google_search{queries:[最新新闻 今日头条]}"]],null,[10,5,15]]`

// TestAutoToolFallbackHoldLimit 见 docs/auto-tools.md 10.E7：流式扣住满上限（测试把 autoToolThoughtHoldLimit 调成 50ms）时，下一个思考事件到来即先放出并写 L6，
// 之后以 10 + call:google_search 结束不兜底，补 want_search、L4 原因“客户端已收到内容…”；思考停了、超过上限之后才来结束帧时 resolve 发现到限，不兜底，
// 放出思考、写 L6 与 L4（原因“思考已扣住满 …”）、补 want_search，上游只发 1 次；无思考、幽灵调用被截住后超过上限才来结束帧同样不兜底、调用照 off 交出；
// 非流式不受上限影响
func TestAutoToolFallbackHoldLimit(t *testing.T) {
	saved := autoToolThoughtHoldLimit
	autoToolThoughtHoldLimit = 50 * time.Millisecond
	t.Cleanup(func() { autoToolThoughtHoldLimit = saved })
	pause := 150 * time.Millisecond
	thought := longTextFrame("想", true)
	ghost := longToolFrame("google_search")
	stop := longFinishFrame(1, "", 10, 5, 15)
	run := func(request GenerateRequest, frames []string, delays []time.Duration) autoFallbackResult {
		return autoFallbackRun(t, request, autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			upstream.bodies = map[int]io.ReadCloser{0: autoDelayed(frames, delays)}
		}}, parityRound{}, autoAnswer("第二次", "答"))
	}
	hinted := autoStreaming(autoToolRequest("auto-test", "最新新闻"))
	l6 := "自动打开内置工具 | 思考已扣住 <dur>，先交出；这次生成之后不再因模型调内置工具而重新生成"
	// 下一个思考事件到来时发现到限
	result := run(hinted, []string{thought, thought, autoSearch10Frame}, []time.Duration{0, pause, 0})
	infos, notes := autoAutoLines(result)
	if len(result.calls) != 1 || len(notes) != 0 || fmt.Sprint(infos) != "["+autoL5+" "+l6+" "+
		"自动打开内置工具 | 模型去调 google_search，但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" ||
		result.record.requestFlags() != "no_tools,want_search" || autoEventDigest(result.events) != "reasoning=想| ; reasoning=想| ; usage=10/5/15 ; "+
		"finish=malformed_function_call||Malformed function call: call:google_search{queries:[最新新闻 今日头条]}|false|false" {
		t.Fatalf("admit 发现到限：上游 %d 次，INFO %q，WARN %q，标志 %s，事件 %s", len(result.calls), infos, notes, result.record.requestFlags(), autoEventDigest(result.events))
	}
	// 超过上限之后才来结束帧：resolve 发现到限
	result = run(hinted, []string{thought, autoSearch10Frame}, []time.Duration{0, pause})
	infos, _ = autoAutoLines(result)
	if len(result.calls) != 1 || fmt.Sprint(infos) != "["+autoL5+" "+l6+" "+
		"自动打开内置工具 | 模型去调 google_search，但思考已扣住满 <dur>，按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" ||
		result.record.requestFlags() != "no_tools,want_search" || summarizeLong(result.events).reasoning != "想" {
		t.Fatalf("resolve 发现到限：上游 %d 次，INFO %q，标志 %s", len(result.calls), infos, result.record.requestFlags())
	}
	// 无思考、幽灵调用被截住后超过上限才来结束帧：调用照 off 交出
	result = run(hinted, []string{ghost, stop}, []time.Duration{0, pause})
	off := autoFallbackRun(t, autoOff(hinted), autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.bodies = map[int]io.ReadCloser{0: autoDelayed([]string{ghost, stop}, []time.Duration{0, pause})}
	}}, parityRound{}, autoAnswer("第二次", "答"))
	autoAssertSameAsOff(t, "幽灵调用截住后到限", result, off)
	if result.record.requestFlags() != "no_tools,want_search" {
		t.Fatalf("幽灵调用截住后到限：标志 %s", result.record.requestFlags())
	}
	// 非流式不受上限影响：照常兜底
	result = run(autoToolRequest("auto-test", "最新新闻"), []string{thought, thought, autoSearch10Frame}, []time.Duration{0, pause, 0})
	if len(result.calls) != 2 || summarizeLong(result.events).reasoning != "第二次" {
		t.Fatalf("非流式不应到限：上游 %d 次，事件 %s", len(result.calls), autoEventDigest(result.events))
	}
}

// TestAutoToolFallbackCount 见 docs/auto-tools.md 10.E8 与 10.C3 的“判断时机”（都用无思考的帧）：两种工具各兜底一次（1/2、2/2），第 3 次失败照原规则结束；
// early 提前开了搜索之后无思考的 10 + call:code_execution 兜底打开代码执行（总条件按客户端的请求算，不因已加搜索而失效），第 2 次请求的工具为搜索 + 代码执行；
// 先原规则换后缀（1/2）再兜底（2/2）；次数用完时 L4 原文。另一例：第 1 次思考 + 10 call:google_search 兜底打开搜索，第 2 次有思考 + 10 call:code_execution
// 不兜底（这次已带工具，不扣思考，思考已交出），补 want_code、L4（客户端已收到内容…），上游共 2 次
func TestAutoToolFallbackCount(t *testing.T) {
	// 两种工具各兜底一次，第 3 次 10 + print(default_api.url_context(…))：次数用完
	result := autoFallbackRun(t, autoToolRequest("auto-test", "你好"), autoFallbackSetup{},
		autoRound(autoSearchFinish), autoRound(autoCodeFinish), autoRound(autoURLFinish), autoAnswer("不应", "发出"))
	if len(result.calls) != 3 || fmt.Sprint(result.calls[1].request.Tools.Google) != "[google_search]" ||
		fmt.Sprint(result.calls[2].request.Tools.Google) != "[google_search code_execution]" {
		t.Fatalf("两种工具各兜底一次：上游 %d 次", len(result.calls))
	}
	if finish := rescueFinish(result.events); finish.FinishReason != "unexpected_tool_call" {
		t.Fatalf("第 3 次失败应照原规则结束：%s", autoEventDigest(result.events))
	}
	infos, notes := autoAutoLines(result)
	if len(notes) != 2 || !strings.Contains(notes[0], "第 1/2 次") || !strings.Contains(notes[1], "模型去调没开的 code_execution") || !strings.Contains(notes[1], "第 2/2 次") ||
		!strings.Contains(notes[1], "输入=已打开 code_execution，已换随机后缀") {
		t.Fatalf("两次 L3 = %q", notes)
	}
	if fmt.Sprint(infos) != "[自动打开内置工具 | 模型去调 url_context，但重新生成次数已用完（2 次），按原有规则处理 | 迹象=结束原因 unexpected_tool_call，结束说明里的调用 default_api.url_context]" {
		t.Fatalf("次数用完 L4 = %q", infos)
	}
	if result.record.requestFlags() != "no_tools,regen_search,regen_code,want_url" {
		t.Fatalf("标志 = %s", result.record.requestFlags())
	}
	// 判断时机：early 提前开了搜索，无思考的 10 + call:code_execution 兜底打开代码执行
	result = autoFallbackRun(t, autoToolRequest("auto-test", "网络搜索最新新闻"), autoFallbackSetup{}, autoRound(autoCodeFinish), autoAnswer("想", "答"))
	if len(result.calls) != 2 || fmt.Sprint(result.calls[0].request.Tools.Google) != "[google_search]" ||
		fmt.Sprint(result.calls[1].request.Tools.Google) != "[google_search code_execution]" ||
		autoWire6(t, result.calls[1]) != `[[null,null,null,[null,[[]]]],[[]]]` || result.record.requestFlags() != "no_tools,auto_search,regen_code" {
		t.Fatalf("提前开搜索后兜底代码执行：上游 %d 次，标志 %s", len(result.calls), result.record.requestFlags())
	}
	// 先原规则换后缀（1/2）再兜底（2/2）
	result = autoFallbackRun(t, autoToolRequest("auto-test", "你好"), autoFallbackSetup{}, autoRound(autoOddFinish), autoRound(autoSearchFinish), autoAnswer("想", "答"))
	if len(result.calls) != 3 || len(result.calls[1].request.Tools.Google) != 0 || fmt.Sprint(result.calls[2].request.Tools.Google) != "[google_search]" ||
		autoLastUser(result.calls[2]) != "你好"+variantMarker+"2" || result.notes.count("客户端还没收到内容，同账号重新生成 | 第 1/2 次") != 1 {
		t.Fatalf("先换后缀再兜底：上游 %d 次，说明 %q", len(result.calls), result.notes.notes)
	}
	if _, notes := autoAutoLines(result); len(notes) != 1 || !strings.Contains(notes[0], "第 2/2 次") {
		t.Fatalf("先换后缀再兜底：L3 = %q", notes)
	}
	// 第 2 次有思考：已带工具不扣思考，不再为第二种工具兜底
	result = autoFallbackRun(t, autoToolRequest("auto-test", "最新新闻"), autoFallbackSetup{},
		autoRound(pThought("第一次"), autoSearchFinish), autoRound(pThought("第二次"), autoCodeFinish), autoAnswer("不应", "发出"))
	infos, _ = autoAutoLines(result)
	if len(result.calls) != 2 || result.record.requestFlags() != "no_tools,regen_search,want_code" || summarizeLong(result.events).reasoning != "第二次" ||
		len(infos) != 2 || infos[1] != "自动打开内置工具 | 模型去调 code_execution，但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理 | "+
		"迹象=结束原因 malformed_function_call，结束说明里的调用 code_execution" {
		t.Fatalf("第 2 次有思考：上游 %d 次，标志 %s，INFO %q", len(result.calls), result.record.requestFlags(), infos)
	}
	// 已开的搜索调用格式坏了：L4“本请求已打开过”，不补 want_*，照原规则换后缀重新生成
	result = autoFallbackRun(t, autoToolRequest("auto-test", "网络搜索最新新闻"), autoFallbackSetup{}, autoRound(autoSearchFinish), autoAnswer("想", "答"))
	infos, _ = autoAutoLines(result)
	if len(result.calls) != 2 || result.record.requestFlags() != "no_tools,auto_search" || len(infos) != 2 ||
		!strings.Contains(infos[1], "模型去调 google_search，但本请求已打开过 google_search，按原有规则处理") ||
		result.notes.count("客户端还没收到内容，同账号重新生成 | 第 1/2 次") != 1 {
		t.Fatalf("已开的搜索调用格式坏了：上游 %d 次，标志 %s，INFO %q", len(result.calls), result.record.requestFlags(), infos)
	}
}

// TestAutoToolFallbackNoVariant 见 docs/auto-tools.md 10.E9：没有随机后缀（没挂换输入函数、换不了）时照样兜底（打开工具已改变输入），输入只写“已打开 google_search”
func TestAutoToolFallbackNoVariant(t *testing.T) {
	for name, setup := range map[string]autoFallbackSetup{
		"没挂": {noVariant: true},
		"换不了": {noVariant: true, wrap: func(ctx context.Context) context.Context {
			return ContextWithRegenerationVariant(ctx, func(request GenerateRequest) (GenerateRequest, bool) { return request, false })
		}},
	} {
		result := autoFallbackRun(t, autoToolRequest("auto-test", "最新新闻"), setup, autoRound(pThought("想"), autoSearchFinish), autoAnswer("想", "答"))
		_, notes := autoAutoLines(result)
		if len(result.calls) != 2 || autoLastUser(result.calls[1]) != "最新新闻" || len(notes) != 1 || !strings.HasSuffix(notes[0], "| 输入=已打开 google_search") {
			t.Fatalf("%s：上游 %d 次，L3 %q", name, len(result.calls), notes)
		}
		if lines := interruptLines(result.notes); len(lines) != 1 || !strings.HasSuffix(lines[0], "下一步=同账号重新生成（输入=已打开 google_search）") {
			t.Fatalf("%s：中断记录 %q", name, lines)
		}
	}
}

// TestAutoToolFallbackAdmission 见 docs/auto-tools.md 10.E10（普通请求）：ReserveRegeneration 拒绝、剩余期限不足时放出扣住的思考、写 L4（原因照原文）、补
// want_search，按原规则结束，结束形态与 off 时同样输入相同（除日志）；准入被拒时已退还次数
func TestAutoToolFallbackAdmission(t *testing.T) {
	model, _ := autoToolModel("auto-test")
	leased := func(t *testing.T) autoFallbackSetup {
		pool := newRateTestPool(t, time.Minute, 1, 2, indexTestAccount(longTestAccount, BenefitTierFree, []Model{model}))
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: model.ID, Method: "generateContent"})
		t.Cleanup(func() { _ = lease.Release() })
		return autoFallbackSetup{
			wrap: func(ctx context.Context) context.Context { return ContextWithAccountLease(ctx, lease) },
			prepare: func(upstream *autoFallbackUpstream) {
				upstream.send = func(context.Context, int) { lease.RecordGenerationSent() }
			},
		}
	}
	rounds := []parityRound{autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出")}
	request := autoToolRequest(model.ID, "最新新闻")
	got := autoFallbackRun(t, request, leased(t), rounds...)
	off := autoFallbackRun(t, autoOff(request), leased(t), rounds...)
	autoAssertSameAsOff(t, "准入被拒", got, off)
	infos, _ := autoAutoLines(got)
	if len(got.calls) != 1 || got.budget.Remaining() != regenerationLimit || got.record.requestFlags() != "no_tools,want_search" || len(infos) != 2 ||
		infos[1] != "自动打开内置工具 | 模型去调 google_search，但每分钟名额 1/1（已发出 1、预占 0，ACCOUNT_RPM_LIMIT），按原有规则处理 | "+
			"迹象=结束原因 malformed_function_call，结束说明里的调用 google_search" {
		t.Fatalf("准入被拒：上游 %d 次，剩余 %d 次，标志 %s，INFO %q", len(got.calls), got.budget.Remaining(), got.record.requestFlags(), infos)
	}
	// 剩余期限不足：第一次发送用了 600ms，期限 1s
	synctest.Test(t, func(t *testing.T) {
		slow := func(timeout time.Duration) autoFallbackSetup {
			var cancel context.CancelFunc
			t.Cleanup(func() {
				if cancel != nil {
					cancel()
				}
			})
			return autoFallbackSetup{
				wrap: func(ctx context.Context) context.Context {
					ctx, cancel = context.WithTimeout(ctx, timeout)
					return ctx
				},
				prepare: func(upstream *autoFallbackUpstream) {
					upstream.send = func(_ context.Context, index int) {
						if index == 0 {
							time.Sleep(600 * time.Millisecond)
						}
					}
				},
			}
		}
		got := autoFallbackRun(t, request, slow(time.Second), rounds...)
		off := autoFallbackRun(t, autoOff(request), slow(time.Second), rounds...)
		autoAssertSameAsOff(t, "期限不足", got, off)
		infos, _ := autoAutoLines(got)
		if len(got.calls) != 1 || got.record.requestFlags() != "no_tools,want_search" || len(infos) != 2 ||
			infos[1] != "自动打开内置工具 | 模型去调 google_search，但剩余期限不足（不到本次耗时的 1.2 倍），不重新生成 | 剩余=<dur>，按原有规则处理 | "+
				"迹象=结束原因 malformed_function_call，结束说明里的调用 google_search" {
			t.Fatalf("期限不足：上游 %d 次，标志 %s，INFO %q", len(got.calls), got.record.requestFlags(), infos)
		}
		// 期限充裕：照常兜底
		if roomy := autoFallbackRun(t, request, slow(20*time.Second), rounds...); len(roomy.calls) != 2 {
			t.Fatalf("期限充裕时应兜底：上游 %d 次", len(roomy.calls))
		}
	})
}

// TestAutoToolFallbackBlocked 见 docs/auto-tools.md 10.E11（安全必测第 1 条在 AUTO_BUILTIN_TOOLS=early 下重跑）：思考 + 明确拦截（safety、recitation、
// language、blocklist、prohibited_content、spii、escalation、pup_limited_disabled、未知名称 new_thing、malformed_response，Playground 另有 provider_20 与
// 读不出的结束原因）与 promptFeedback，每种结束原因另有“思考 + 幽灵 google_search 调用 + 该结束原因”一例，Playground 与 Build 两个通道各跑一遍：非流式与
// 命中 4.8 的流式都扣住了思考（首事件计时暂停过），但不兜底、不重来、不换号（上游只发 1 次），客户端事件与结束原因、中断记录与日志和 off 完全相同，截住的
// 调用随缓冲原样放出；没有 L3、没有 regen_*
func TestAutoToolFallbackBlocked(t *testing.T) {
	type blocked struct {
		name    string
		channel string
		rounds  []parityRound
		// held 为这次发送有思考可扣（非流式与命中 4.8 的流式都应暂停过首事件计时）
		held bool
	}
	var cases []blocked
	for _, channel := range []string{"playground", "build"} {
		finishes := []parityChunk{
			pFinish("SAFETY"), pFinish("RECITATION"), pFinish("LANGUAGE"), pFinish("BLOCKLIST"), pFinish("PROHIBITED_CONTENT"), pFinish("SPII"),
			pFinish("ESCALATION"), pFinish("PUP_LIMITED_DISABLED"), pFinish("NEW_THING"), pFinish("MALFORMED_RESPONSE"),
		}
		if channel == "playground" {
			// 编号写法的 provider_20 与读不出的结束原因只有 Playground 有（Build 的 finishReason 是字符串，写成数字或对象是协议错误）
			finishes = append(finishes, parityChunk{finishRaw: "20", usage: [3]int64{10, 5, 15}}, parityChunk{finishRaw: `{"x":1}`, usage: [3]int64{10, 5, 15}})
		}
		for _, finish := range finishes {
			name := channel + "/" + finish.finish + finish.finishRaw
			cases = append(cases, blocked{name, channel, []parityRound{autoRound(pThought("想"), finish), autoAnswer("不应", "发出"), autoAnswer("不应", "发出")}, true})
			// 同一结束原因前面有截住的幽灵调用（本身就是信号，只因结束属于先排除的那一类而不兜底）：调用随缓冲原样放出
			cases = append(cases, blocked{"思考+幽灵调用+" + name, channel,
				[]parityRound{autoRound(pThought("想"), parityChunk{call: "google_search"}, finish), autoAnswer("不应", "发出"), autoAnswer("不应", "发出")}, true})
		}
		cases = append(cases, blocked{"promptFeedback/" + channel, channel, []parityRound{{end: "feedback:SAFETY"}, autoAnswer("不应", "发出")}, false})
	}
	for _, test := range cases {
		for _, stream := range []bool{false, true} {
			request := autoToolRequest("auto-test", "最新新闻")
			request.Stream = stream
			name := fmt.Sprintf("%s/流式=%v", test.name, stream)
			got := autoFallbackRun(t, request, autoFallbackSetup{channel: test.channel}, test.rounds...)
			off := autoFallbackRun(t, autoOff(request), autoFallbackSetup{channel: test.channel}, test.rounds...)
			autoAssertSameAsOff(t, name, got, off)
			if len(got.calls) != 1 {
				t.Errorf("%s：明确拦截不应重来：上游 %d 次", name, len(got.calls))
			}
			if _, notes := autoAutoLines(got); len(notes) != 0 || strings.Contains(got.record.requestFlags(), "regen_") {
				t.Errorf("%s：明确拦截不应兜底：%q %s", name, notes, got.record.requestFlags())
			}
			if paused := got.clock.pauses.Load() != 0; paused != test.held {
				t.Errorf("%s：应扣住思考=%v，首事件计时暂停 %d 次", name, test.held, got.clock.pauses.Load())
			}
		}
	}
}

// TestAutoToolFallbackUnsupported 见 docs/auto-tools.md 10.E12：模型三种工具都不支持时观察器不武装（不扣思考、不写 L5、不暂停首事件计时），有信号时补
// want_search、写 L4“模型目录没有 google_search 能力”，其余与 off 相同
func TestAutoToolFallbackUnsupported(t *testing.T) {
	model, _ := autoToolModel("auto-test")
	model.Capabilities = map[string]bool{"chat_model": true}
	rounds := []parityRound{autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出")}
	request := autoToolRequest(model.ID, "最新新闻")
	got := autoFallbackRun(t, request, autoFallbackSetup{model: &model}, rounds...)
	off := autoFallbackRun(t, autoOff(request), autoFallbackSetup{model: &model}, rounds...)
	autoAssertSameAsOff(t, "模型不支持", got, off)
	infos, _ := autoAutoLines(got)
	if got.clock.pauses.Load() != 0 || got.record.requestFlags() != "no_tools,want_search" || fmt.Sprint(infos) !=
		"[自动打开内置工具 | 模型去调 google_search，但模型目录没有 google_search 能力，按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" {
		t.Fatalf("模型不支持：暂停 %d，标志 %s，INFO %q", got.clock.pauses.Load(), got.record.requestFlags(), infos)
	}
	// 结构化输出（总条件因带原因的条件不成立）：有信号时写 L4（原因“结构化输出”）、补 want_search，不扣思考
	structured := autoToolRequest("auto-test", "最新新闻")
	structured.Config.ResponseMIMEType = "application/json"
	got = autoFallbackRun(t, structured, autoFallbackSetup{}, rounds...)
	off = autoFallbackRun(t, autoOff(structured), autoFallbackSetup{}, rounds...)
	autoAssertSameAsOff(t, "结构化输出", got, off)
	if infos, _ := autoAutoLines(got); fmt.Sprint(infos) != "[自动打开内置工具 | 模型去调 google_search，但结构化输出，按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" {
		t.Fatalf("结构化输出：INFO %q", infos)
	}
	// 客户端声明了工具：观察器为 nil，与 off 逐字节相同、不写任何行、不补标志
	declared := autoToolRequest("auto-test", "最新新闻")
	declared.Tools.Dropped = true
	got = autoFallbackRun(t, declared, autoFallbackSetup{}, rounds...)
	off = autoFallbackRun(t, autoOff(declared), autoFallbackSetup{}, rounds...)
	autoAssertSameAsOff(t, "客户端声明了工具", got, off)
	if infos, notes := autoAutoLines(got); len(infos)+len(notes) != 0 || got.record.requestFlags() != "no_tools" {
		t.Fatalf("客户端声明了工具：%q %q %s", infos, notes, got.record.requestFlags())
	}
}

// TestAutoToolFallbackBuild 见 docs/auto-tools.md 10.E13：Build 通道 finishMessage（JSON 字段）与 functionCall part 两种信号，第 2 次 Build 请求体带
// {"googleSearch":{}}
func TestAutoToolFallbackBuild(t *testing.T) {
	for name, first := range map[string]parityRound{
		"finishMessage": autoRound(pThought("想"), autoSearchFinish),
		"functionCall":  autoRound(pThought("想"), parityChunk{call: "google_search"}, pFinish("STOP")),
	} {
		result := autoFallbackRun(t, autoToolRequest("auto-test", "最新新闻"), autoFallbackSetup{channel: "build"}, first, autoAnswer("第二次", "答"))
		if len(result.calls) != 2 || string(result.calls[0].build["tools"]) != "" || string(result.calls[1].build["tools"]) != `[{"googleSearch":{}}]` {
			t.Fatalf("%s：上游 %d 次，tools %s → %s", name, len(result.calls), result.calls[0].build["tools"], result.calls[len(result.calls)-1].build["tools"])
		}
		if summary := summarizeLong(result.events); summary.reasoning != "第二次" || summary.text != "答" || summary.tools != 0 || result.record.requestFlags() != "no_tools,regen_search" {
			t.Fatalf("%s：事件 %s，标志 %s", name, autoEventDigest(result.events), result.record.requestFlags())
		}
	}
}

// TestAutoToolFallbackStreamHint 见 docs/auto-tools.md 10.E14（流式思考扣住的范围，12.Q4）：①流式、提示“你好”（不命中 4.8）、思考 + 10 + call:google_search：
// 思考实时交出（不扣、不写 L5、不暂停首事件计时），上游只发 1 次，客户端事件与结束形态与 off 相同，写 L4（原因“流式请求没有查资料类字眼，思考未扣住”）、
// 补 want_search；“思考 + 幽灵 google_search 调用 + STOP”与“思考 + 代码执行片段”同样（信号事件本身截不住而放行，不算“思考以外的内容”），分别补
// want_search、want_code；思考之后已交出正文时原因为“客户端已收到内容…”；②同样提示、无思考：照常兜底；③同样提示的非流式：扣住思考并兜底；④流式、提示
// “最新新闻”（命中 4.8、不命中提前开）：扣住思考并兜底；⑤流式、fallback 模式、提示“网络搜索最新新闻”（命中提前开词表，经 H0 算提示）：扣住思考并兜底
func TestAutoToolFallbackStreamHint(t *testing.T) {
	thoughtSearch := []parityRound{autoRound(pThought("第一次"), autoSearchFinish), autoAnswer("第二次", "答")}
	plain := autoStreaming(autoToolRequest("auto-test", "你好"))
	code := longStream(longTextFrame("第一次", true),
		`[[[[[[null,null,null,null,null,null,null,[1,"print(1)"]],[null,null,null,null,null,null,null,null,[1,"1"]]],"model"]]]]`, longFinishFrame(1, "", 10, 5, 15))
	noHint := "自动打开内置工具 | 模型去调 %s，但流式请求没有查资料类字眼，思考未扣住，按原有规则处理 | 迹象=%s"
	for _, test := range []struct {
		name, flags, info string
		rounds            []parityRound
		raw               string
	}{
		{"①", "no_tools,want_search", fmt.Sprintf(noHint, "google_search", "结束原因 malformed_function_call，结束说明里的调用 google_search"), thoughtSearch, ""},
		{"①幽灵调用", "no_tools,want_search", fmt.Sprintf(noHint, "google_search", "幽灵函数调用 google_search"),
			[]parityRound{autoRound(pThought("第一次"), parityChunk{call: "google_search"}, pFinish("STOP")), autoAnswer("第二次", "答")}, ""},
		{"①代码执行片段", "no_tools,want_code", fmt.Sprintf(noHint, "code_execution", "代码执行片段"), []parityRound{{}, autoAnswer("第二次", "答")}, code},
		{"①已交出正文", "no_tools,want_search", "自动打开内置工具 | 模型去调 google_search，但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理 | " +
			"迹象=结束原因 malformed_function_call，结束说明里的调用 google_search",
			[]parityRound{autoRound(pThought("第一次"), pText("半句"), autoSearchFinish), autoAnswer("第二次", "答")}, ""},
	} {
		setup := autoFallbackSetup{}
		if test.raw != "" {
			setup.prepare = func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: test.raw} }
		}
		got := autoFallbackRun(t, plain, setup, test.rounds...)
		off := autoFallbackRun(t, autoOff(plain), setup, test.rounds...)
		autoAssertSameAsOff(t, test.name, got, off)
		infos, _ := autoAutoLines(got)
		if got.clock.pauses.Load() != 0 || got.record.requestFlags() != test.flags || fmt.Sprint(infos) != "["+test.info+"]" {
			t.Fatalf("%s：暂停 %d，标志 %s，INFO %q", test.name, got.clock.pauses.Load(), got.record.requestFlags(), infos)
		}
	}
	// ②
	if got := autoFallbackRun(t, plain, autoFallbackSetup{}, autoRound(autoSearchFinish), autoAnswer("第二次", "答")); len(got.calls) != 2 {
		t.Fatalf("②：上游 %d 次", len(got.calls))
	}
	for name, request := range map[string]GenerateRequest{
		"③": autoToolRequest("auto-test", "你好"),
		"④": autoStreaming(autoToolRequest("auto-test", "最新新闻")),
		"⑤": autoStreaming(autoFallbackMode(autoToolRequest("auto-test", "网络搜索最新新闻"))),
	} {
		got := autoFallbackRun(t, request, autoFallbackSetup{}, thoughtSearch...)
		infos, _ := autoAutoLines(got)
		if len(got.calls) != 2 || summarizeLong(got.events).reasoning != "第二次" || len(infos) != 1 || infos[0] != autoL5 || got.clock.pauses.Load() != 1 {
			t.Fatalf("%s：上游 %d 次，事件 %s，INFO %q", name, len(got.calls), autoEventDigest(got.events), infos)
		}
	}
}

// TestAutoToolFallbackHideThinking 见 docs/auto-tools.md 10.I3（aistudio 部分）：includeThoughts=false（HideThinking）时带签名的思考换成签名事件后同样扣住，
// 兜底后不交出第 1 次的签名，只交出成功那次的签名
func TestAutoToolFallbackHideThinking(t *testing.T) {
	signed := func(text, signature string) string {
		quoted, _ := json.Marshal(text)
		return `[[[[[[null,` + string(quoted) + `,null,null,null,null,null,null,null,null,null,null,true,null,"` + signature + `"]],"model"]]]]`
	}
	request := autoToolRequest("auto-test", "最新新闻")
	request.Config.HideThinking = true
	result := autoFallbackRun(t, request, autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{
			0: longStream(signed("第一次", "sig-1"), autoSearch10Frame),
			1: longStream(signed("第二次", "sig-2"), longTextFrame("答", false), longFinishFrame(1, "", 10, 5, 15)),
		}
	}})
	if got := autoEventDigest(result.events); len(result.calls) != 2 || got != "thought_signature=sig-2 ; text=答| ; usage=10/5/15 ; finish=stop|||false|false" {
		t.Fatalf("HideThinking：上游 %d 次，事件 %s", len(result.calls), got)
	}
	if infos, _ := autoAutoLines(result); fmt.Sprint(infos) != "["+autoL5+"]" {
		t.Fatalf("HideThinking：签名事件扣住应写 L5：%q", infos)
	}
}

// autoProgressSetup 返回挂上续写进度观察者的环境：每条进度记成“阶段=…|第 N 轮|结束原因|下一步”（不续写时为原因）
func autoProgressSetup(setup autoFallbackSetup) (autoFallbackSetup, func() []string) {
	var mu sync.Mutex
	var lines []string
	setup.wrap = func(ctx context.Context) context.Context {
		return ContextWithContinuationObserver(ctx, func(progress ContinuationProgress) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf("阶段=%d|第 %d 轮|%s|next=%v|%s", progress.Stage, progress.Round, progress.RoundFinish, progress.Next, progress.Stop))
		})
	}
	return setup, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(lines)
	}
}

// autoRoundEnds 返回进度里的轮末报告
func autoRoundEnds(lines []string) []string {
	var ends []string
	prefix := fmt.Sprintf("阶段=%d|", ContinuationRoundEnd)
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			ends = append(ends, line)
		}
	}
	return ends
}

// TestAutoToolFallbackLegacyLong 见 docs/auto-tools.md 10.D4 的失败兜底与 5.3：抗截断关闭的 long-（legacy；LONG_OUTPUT_MAX_TOKENS=100000 大于测试模型的单轮
// 上限 8192，建出模拟续写计划，走 legacy 的续写解码）不扣思考（一次解码里可能跨轮），无思考的结束说明、幽灵调用（以 10 或 STOP 结束）照常兜底：上游 2 次，
// 客户端收不到第 1 次的调用，中断记录第 1 段为未交出，第 1 轮不写轮末报告（免得与随后的 L3 前后矛盾，5.5 的口径）；有思考时思考照常交出、不兜底，与 off
// 相同（只多 L4、want_*），轮末报告也与 off 相同。官网续写计划下第一轮截住的幽灵调用在第二轮第一个事件之前放出，放出顺序、轮末报告与 off 相同
func TestAutoToolFallbackLegacyLong(t *testing.T) {
	legacy := func(prompt string) GenerateRequest {
		request := autoToolRequest("auto-test", prompt)
		request.LongOutput = true
		request.LongOutputDefaultTokens = 100000
		request.AntiTruncation = &AntiTruncationOptions{Disabled: true}
		return request
	}
	// 计划确实建出、走 legacy 的续写解码：off 时正常回答写一条第 1 轮的轮末报告
	setup, progress := autoProgressSetup(autoFallbackSetup{})
	autoFallbackRun(t, autoOff(legacy("最新新闻")), setup, autoAnswer("想", "答"))
	if ends := autoRoundEnds(progress()); len(ends) != 1 || !strings.HasPrefix(ends[0], fmt.Sprintf("阶段=%d|第 1 轮|stop|next=false|上游结束", ContinuationRoundEnd)) {
		t.Fatalf("legacy 应建出模拟续写计划：进度 %q", progress())
	}
	for _, test := range []struct {
		name   string
		first  parityRound
		record string
	}{
		{"无思考+10", autoRound(autoSearchFinish), "1.f=malformed_function_call,v0,t0;"},
		{"幽灵调用+10", autoRound(parityChunk{call: "google_search"}, autoSearchFinish), "1.f=malformed_function_call,v0,t0,fc:google_search,ghost;"},
		{"幽灵调用+STOP", autoRound(parityChunk{call: "google_search"}, pFinish("STOP")), "1.f=stop,v0,t0,fc:google_search,ghost;"},
	} {
		setup, progress := autoProgressSetup(autoFallbackSetup{})
		result := autoFallbackRun(t, legacy("最新新闻"), setup, test.first, autoAnswer("想", "答"))
		if len(result.calls) != 2 || fmt.Sprint(result.calls[1].request.Tools.Google) != "[google_search]" || result.record.requestFlags() != "no_tools,regen_search" ||
			summarizeLong(result.events).tools != 0 || summarizeLong(result.events).text != "答" {
			t.Fatalf("%s：上游 %d 次，标志 %s，事件 %s", test.name, len(result.calls), result.record.requestFlags(), autoEventDigest(result.events))
		}
		if record := result.record.String(); !strings.HasPrefix(record, test.record) {
			t.Fatalf("%s：中断记录第 1 段应为未交出：%s", test.name, record)
		}
		// 兜底那次带搜索，第 2 次发送按 legacy 规则不模拟续写（报告一次原因），不写第 1 轮的轮末报告
		if ends := autoRoundEnds(progress()); len(ends) != 0 {
			t.Fatalf("%s：兜底放弃的第 1 轮不应写轮末报告：%q", test.name, progress())
		}
		if _, notes := autoAutoLines(result); len(notes) != 1 || !strings.Contains(notes[0], "同账号打开它重新生成 | 第 1/2 次") {
			t.Fatalf("%s：L3 = %q", test.name, notes)
		}
	}
	// 有思考：思考照常交出、不兜底
	rounds := []parityRound{autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出")}
	gotSetup, gotProgress := autoProgressSetup(autoFallbackSetup{})
	offSetup, offProgress := autoProgressSetup(autoFallbackSetup{})
	got := autoFallbackRun(t, legacy("最新新闻"), gotSetup, rounds...)
	off := autoFallbackRun(t, autoOff(legacy("最新新闻")), offSetup, rounds...)
	autoAssertSameAsOff(t, "legacy 有思考", got, off)
	if got.record.requestFlags() != "no_tools,want_search" || got.clock.pauses.Load() != 0 {
		t.Fatalf("legacy 有思考：标志 %s，暂停 %d", got.record.requestFlags(), got.clock.pauses.Load())
	}
	if a, b := gotProgress(), offProgress(); fmt.Sprint(a) != fmt.Sprint(b) || len(autoRoundEnds(a)) != 1 {
		t.Fatalf("legacy 有思考：进度与 off 不同：\n得到 %q\noff  %q", a, b)
	}
	// 截住了幽灵调用或代码执行片段、之后以不会兜底的原因结束（明确拦截与 malformed_response 属于 5.1 先排除的那一类）：扣着的事件原样放出，第 1 轮的
	// 轮末报告照写，进度、事件、上游次数、中断记录与 off 完全相同（扣着事件不等于还可能兜底）
	codeSafety := longStream(`[[[[[[null,null,null,null,null,null,null,[1,"print(1)"]],[null,null,null,null,null,null,null,null,[1,"1"]]],"model"]]]]`,
		longFinishFrame(3, "", 10, 5, 15))
	for _, test := range []struct {
		name    string
		first   parityRound
		prepare func(*autoFallbackUpstream)
		finish  string
	}{
		{name: "幽灵调用+SAFETY", first: autoRound(parityChunk{call: "google_search"}, pFinish("SAFETY")), finish: "safety"},
		{name: "幽灵调用+PROHIBITED_CONTENT", first: autoRound(parityChunk{call: "google_search"}, pFinish("PROHIBITED_CONTENT")), finish: "prohibited_content"},
		{name: "幽灵调用+MALFORMED_RESPONSE", first: autoRound(parityChunk{call: "google_search"}, pFinish("MALFORMED_RESPONSE")), finish: "malformed_response"},
		{name: "代码执行片段+SAFETY", prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: codeSafety} }, finish: "safety"},
	} {
		rounds := []parityRound{test.first, autoAnswer("不应", "发出"), autoAnswer("不应", "发出")}
		gotSetup, gotProgress := autoProgressSetup(autoFallbackSetup{prepare: test.prepare})
		offSetup, offProgress := autoProgressSetup(autoFallbackSetup{prepare: test.prepare})
		got := autoFallbackRun(t, legacy("最新新闻"), gotSetup, rounds...)
		off := autoFallbackRun(t, autoOff(legacy("最新新闻")), offSetup, rounds...)
		autoAssertSameAsOff(t, "legacy "+test.name, got, off)
		a, b := gotProgress(), offProgress()
		if fmt.Sprint(a) != fmt.Sprint(b) || len(autoRoundEnds(a)) != 1 ||
			!strings.HasPrefix(autoRoundEnds(a)[0], fmt.Sprintf("阶段=%d|第 1 轮|%s|next=false|上游结束", ContinuationRoundEnd, test.finish)) {
			t.Fatalf("legacy %s：进度与 off 不同：\n得到 %q\noff  %q", test.name, a, b)
		}
		if len(got.calls) != 1 || got.record.String() != off.record.String() || !strings.Contains(got.record.String(), ",d,") {
			t.Fatalf("legacy %s：上游 %d 次，中断记录 %s（off %s）", test.name, len(got.calls), got.record.String(), off.record.String())
		}
		if _, notes := autoAutoLines(got); len(notes) != 0 || strings.Contains(got.record.requestFlags(), "regen_") {
			t.Fatalf("legacy %s：不应兜底：WARN %q，标志 %s", test.name, notes, got.record.requestFlags())
		}
	}
	// 官网续写：第一轮截住的幽灵调用（之后以终止原因 22 要求续写），第二轮出现正文
	official := GenerationDefaults{MaxOutputTokens: 8192, ContinuedOutputTokens: 1048576}
	raw := func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{
			0: longStream(longToolFrame("google_search"), longFinishFrame(22, "tok-1", 100, 32000, 32100)),
			1: longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 100, 100, 200)),
		}
	}
	gotSetup, gotProgress = autoProgressSetup(autoFallbackSetup{defaults: &official, prepare: raw})
	offSetup, offProgress = autoProgressSetup(autoFallbackSetup{defaults: &official, prepare: raw})
	request := legacy("最新新闻")
	request.LongOutputDefaultTokens = 0
	got = autoFallbackRun(t, request, gotSetup)
	off = autoFallbackRun(t, autoOff(request), offSetup)
	autoAssertSameAsOff(t, "legacy 官网续写", got, off)
	if digest := autoEventDigest(got.events); len(got.calls) != 2 || !strings.HasPrefix(digest, "tool_call=google_search{} ; text=第二段| ; ") {
		t.Fatalf("legacy 官网续写：上游 %d 次，事件 %s", len(got.calls), digest)
	}
	if a, b := gotProgress(), offProgress(); fmt.Sprint(a) != fmt.Sprint(b) || len(autoRoundEnds(a)) != 2 {
		t.Fatalf("legacy 官网续写：进度与 off 不同：\n得到 %q\noff  %q", a, b)
	}
	if got.record.requestFlags() != "no_tools,want_search" {
		t.Fatalf("legacy 官网续写：标志 %s", got.record.requestFlags())
	}
}

// TestAutoToolFallbackSensitiveLink 见 docs/auto-tools.md 4.3 与 10.C4：请求里有带凭据或一次性参数的链接时，提前开的词表要求读网页也不打开（L2）并补 want_url；
// 兜底信号指向 url_context 时同样不打开，写 L4（原因“请求里有带凭据或一次性参数的链接”）、补 want_url，其余与 off 相同；搜索与代码执行照常可兜底
func TestAutoToolFallbackSensitiveLink(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	record := NewInterruptRecord("no_tools", nil)
	ctx := ContextWithInterruptRecord(context.Background(), record)
	// 最后一条用户消息要求读普通链接（同一条消息里有敏感链接时词表整条不算），敏感链接在系统提示里
	request := autoToolRequest(model.ID, "总结 https://example.com/post/1")
	request.System = "参考 https://example.com/verify?code=1"
	got, _, logs := autoApply(t, &Client{}, ctx, request, model, defaults, ChannelPlayground, false)
	if len(got.Tools.Google) != 0 || record.requestFlags() != "no_tools,want_url" ||
		fmt.Sprint(logs) != "[自动打开内置工具 | 不提前打开 url_context：请求里有带凭据或一次性参数的链接 | 依据=网页链接]" {
		t.Fatalf("提前开：工具 %v，标志 %s，日志 %q", got.Tools.Google, record.requestFlags(), logs)
	}
	// 只是其他原因不打开（模型不支持）时不补 want_url
	plain := model
	plain.Capabilities = map[string]bool{"chat_model": true}
	record = NewInterruptRecord("no_tools", nil)
	if _, _, _ = autoApply(t, &Client{}, ContextWithInterruptRecord(context.Background(), record), autoToolRequest(model.ID, "总结 https://example.com/post/1"), plain,
		defaults, ChannelPlayground, false); record.requestFlags() != "no_tools" {
		t.Fatalf("模型不支持时不补 want_url：%s", record.requestFlags())
	}
	// 兜底：敏感链接在历史消息里，信号指向 url_context
	sensitive := autoToolRequest(model.ID, "最新新闻")
	sensitive.Contents = append([]Content{{Role: RoleUser, Parts: []Part{{Text: "这是我的链接 https://example.com/x?access_token=1"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好"}}}},
		sensitive.Contents...)
	rounds := []parityRound{autoRound(pThought("想"), autoURLFinish), autoAnswer("不应", "发出")}
	early := autoFallbackRun(t, sensitive, autoFallbackSetup{}, rounds...)
	off := autoFallbackRun(t, autoOff(sensitive), autoFallbackSetup{}, rounds...)
	autoAssertSameAsOff(t, "兜底遇敏感链接", early, off)
	infos, _ := autoAutoLines(early)
	if early.record.requestFlags() != "no_tools,want_url" || len(infos) != 2 || infos[1] !=
		"自动打开内置工具 | 模型去调 url_context，但请求里有带凭据或一次性参数的链接，按原有规则处理 | 迹象=结束原因 unexpected_tool_call，结束说明里的调用 default_api.url_context" {
		t.Fatalf("兜底遇敏感链接：标志 %s，INFO %q", early.record.requestFlags(), infos)
	}
	// 同一请求的搜索照常兜底
	if result := autoFallbackRun(t, sensitive, autoFallbackSetup{}, autoRound(pThought("想"), autoSearchFinish), autoAnswer("想", "答")); len(result.calls) != 2 ||
		fmt.Sprint(result.calls[1].request.Tools.Google) != "[google_search]" {
		t.Fatalf("搜索应照常兜底：上游 %d 次", len(result.calls))
	}
}

// TestAutoToolFallbackResendFails 见 docs/auto-tools.md 5.3 的 reset：兜底提交后重新生成的那次发送失败（上游报错，测试上游只给了一次响应）时，被放弃那次
// 扣住的思考丢掉、不交给客户端（generate.go 收尾时的 watch.reset()；否则重发循环结束后的 release 会把它放出，客户端看到被放弃那次的思考，app 层也会因
// “已交出”而不再按 429 换号），客户端只收到错误；兜底占用的 1 次重新生成不退还。流式（命中 4.8）与非流式各一
func TestAutoToolFallbackResendFails(t *testing.T) {
	for _, stream := range []bool{false, true} {
		request := autoToolRequest("auto-test", "最新新闻")
		request.Stream = stream
		result := autoFallbackRun(t, request, autoFallbackSetup{}, autoRound(pThought("第一次思考"), autoSearchFinish))
		digest := autoEventDigest(result.events)
		if len(result.calls) != 2 || strings.Contains(digest, string(EventReasoning)) || !strings.HasPrefix(digest, string(EventError)+"=") || result.budget.Used() != 1 {
			t.Fatalf("流式=%v：上游 %d 次，事件 %s，已重新生成 %d 次", stream, len(result.calls), digest, result.budget.Used())
		}
		for _, event := range result.events {
			if event.Kind == EventReasoning || event.Kind == EventThoughtSignature {
				t.Fatalf("流式=%v：不应交出被放弃那次的思考：%s", stream, digest)
			}
		}
	}
}

// TestAutoToolFallbackFirstEventElapsed 见 docs/auto-tools.md 5.3 的 firstEventElapsed：判断首事件超时够不够再来一次时按“到第一个放进缓冲的事件的耗时”
// （扣住时首事件计时已暂停）。首事件超时 10s，思考立即到达、10 + call:google_search 在 9s 后才到：照常兜底（去掉这一项时按本次耗时 9s 判断，10s 不到它的
// 1.2 倍，不兜底）；不扣思考的对照（流式、提示“你好”、没有思考、同样停 9s）按本次耗时判断，写 L4（首事件超时不够）、上游只发 1 次
func TestAutoToolFallbackFirstEventElapsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setup := func(frames []string, delays []time.Duration) autoFallbackSetup {
			return autoFallbackSetup{window: 10 * time.Second, prepare: func(upstream *autoFallbackUpstream) {
				upstream.bodies = map[int]io.ReadCloser{0: autoDelayed(frames, delays)}
			}}
		}
		for _, stream := range []bool{false, true} {
			request := autoToolRequest("auto-test", "最新新闻")
			request.Stream = stream
			held := autoFallbackRun(t, request, setup([]string{longTextFrame("想", true), autoSearch10Frame}, []time.Duration{0, 9 * time.Second}),
				parityRound{}, autoAnswer("第二次", "答"))
			if len(held.calls) != 2 || summarizeLong(held.events).reasoning != "第二次" {
				t.Fatalf("扣住思考（流式=%v）：上游 %d 次，事件 %s", stream, len(held.calls), autoEventDigest(held.events))
			}
		}
		plain := autoFallbackRun(t, autoStreaming(autoToolRequest("auto-test", "你好")), setup([]string{autoSearch10Frame}, []time.Duration{9 * time.Second}),
			parityRound{}, autoAnswer("第二次", "答"))
		infos, _ := autoAutoLines(plain)
		if len(plain.calls) != 1 || plain.record.requestFlags() != "no_tools,want_search" || fmt.Sprint(infos) != "[自动打开内置工具 | 模型去调 google_search，但"+
			"首事件超时不到本次耗时的 1.2 倍（重发多半被首事件计时打断），不重新生成 | FIRST_EVENT_TIMEOUT=<dur>，按原有规则处理 | "+
			"迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" {
			t.Fatalf("不扣思考：上游 %d 次，标志 %s，INFO %q", len(plain.calls), plain.record.requestFlags(), infos)
		}
	})
}

// TestAutoToolFallbackBuildTrailer 见 docs/auto-tools.md 5.3（build.go 的流尾判断按 deliveredOrHeld）：Build 通道“幽灵 google_search 调用 + STOP + 流尾 13”，
// 观察器截住调用时流尾判断按已交出算（不兜底时调用随后原样放出），结束事件的流尾错误挂法（CompletedTrailer / TrailingError）与 off 相同；流式与非流式各一
func TestAutoToolFallbackBuildTrailer(t *testing.T) {
	rounds := []parityRound{{chunks: []parityChunk{{call: "google_search"}, pFinish("STOP")}, end: "trailer:13"}, autoAnswer("第二次", "答")}
	for _, stream := range []bool{false, true} {
		request := autoToolRequest("auto-test", "最新新闻")
		request.Stream = stream
		name := fmt.Sprintf("流式=%v", stream)
		got := autoFallbackRun(t, request, autoFallbackSetup{channel: "build"}, rounds...)
		off := autoFallbackRun(t, autoOff(request), autoFallbackSetup{channel: "build"}, rounds...)
		autoAssertSameAsOff(t, name, got, off)
		trailer := func(events []Event) string {
			for _, event := range events {
				if event.Kind == EventFinish {
					return fmt.Sprintf("completed=%v trailing=%v", event.CompletedTrailer != nil, event.TrailingError != nil)
				}
			}
			return "没有结束事件"
		}
		if a, b := trailer(got.events), trailer(off.events); a != b {
			t.Fatalf("%s：流尾错误挂法与 off 不同：%s，off %s", name, a, b)
		}
		// 流尾报错的这次以错误结束解码（不求信号、不兜底），调用随缓冲放出；结束时按“交出之后仍去调”只记 L4、补 want_search
		if trailer(got.events) != "completed=true trailing=false" || len(got.calls) != 1 || got.record.requestFlags() != "no_tools,want_search" {
			t.Fatalf("%s：%s，上游 %d 次，标志 %s", name, trailer(got.events), len(got.calls), got.record.requestFlags())
		}
	}
}

// TestAutoToolFallbackOpenedCode 见 docs/auto-tools.md 5.1（代码执行片段在已开代码执行时是工具正常用上，不算信号）：提示“运行这段代码：print(2**10)”
// （early 提前开代码执行），上游给代码执行片段 + 正文 + stop：只写 L1，不写“模型去调 code_execution …本请求已打开过”的 L4，不补 want_code，补 auto_used
func TestAutoToolFallbackOpenedCode(t *testing.T) {
	code := longStream(`[[[[[[null,null,null,null,null,null,null,[1,"print(2**10)"]],[null,null,null,null,null,null,null,null,[1,"1024"]]],"model"]]]]`,
		longTextFrame("结果是 1024", false), longFinishFrame(1, "", 10, 5, 15))
	for _, stream := range []bool{false, true} {
		request := autoToolRequest("auto-test", "运行这段代码：print(2**10)")
		request.Stream = stream
		result := autoFallbackRun(t, request, autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: code} }})
		infos, notes := autoAutoLines(result)
		if len(result.calls) != 1 || fmt.Sprint(result.calls[0].request.Tools.Google) != "[code_execution]" || len(notes) != 0 || len(infos) != 1 ||
			!strings.Contains(infos[0], "提前打开 code_execution") || result.record.requestFlags() != "no_tools,auto_code,auto_used" {
			t.Fatalf("流式=%v：上游 %d 次，INFO %q，WARN %q，标志 %s", stream, len(result.calls), infos, notes, result.record.requestFlags())
		}
		if summary := summarizeLong(result.events); summary.text != "结果是 1024" || !strings.Contains(autoEventDigest(result.events), "executable_code=print(2**10)") {
			t.Fatalf("流式=%v：事件 %s", stream, autoEventDigest(result.events))
		}
	}
}

package aistudio

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// 失败兜底的取名、扣住思考的提示词表与观察器本身的单元测试（docs/auto-tools.md 10.C2、10.C5、10.L2 与 5.3 的缓冲、提交与 release 不变量）。不联网

// TestBuiltinCallName 见 docs/auto-tools.md 10.C2：附录 B 取名表全部用例（builtinCallName 只取标识符，builtinToolFor 映射到内置工具，查不到为空）；
// finishCallName 不改（新写法照旧取不出）
func TestBuiltinCallName(t *testing.T) {
	for _, test := range []struct{ message, name, tool string }{
		{"Malformed function call: call:google_search{queries:[最新新闻 今日头条 国际 国内]}", "google_search", autoToolSearch},
		{"call:google_search.search{q:1}", "google_search.search", autoToolSearch},
		{"call:default_api.google_search{q:1}", "default_api.google_search", autoToolSearch},
		{"call:url_context{urls:[x]}", "url_context", autoToolURL},
		{"call:browse{url:x}", "browse", autoToolURL},
		{"call:concise_search{q:x}", "concise_search", autoToolSearch},
		{"call:google:search{q:x}", "google:search", autoToolSearch},
		{"call:code_execution{code:print(1)}", "code_execution", autoToolCode},
		{"call:python{code:print(1)}", "python", autoToolCode},
		{"call:tool_code{code:x=1;print(x)}", "tool_code", autoToolCode},
		{"Malformed function call: print(default_api.google_search(query='x'))", "default_api.google_search", autoToolSearch},
		{"print(google_search.search(queries=['x']))", "google_search.search", autoToolSearch},
		{"print(python.run(code='1'))", "python.run", autoToolCode},
		{"print(default_api.lookup(id=1))", "default_api.lookup", ""},
		{"call:lookup{id:1}", "lookup", ""},
		{"Malformed function call: something odd", "", ""},
		{"recall:google_search{q}", "", ""},
		{"function call: call:x{y:1}", "x", ""},
	} {
		name := builtinCallName(test.message)
		if name != test.name || builtinToolFor(name) != test.tool {
			t.Errorf("%q：名字 %q、工具 %q，期望 %q、%q", test.message, name, builtinToolFor(name), test.name, test.tool)
		}
	}
	// 整名表与头名表的其余写法（大小写、default_api: 前缀、头.任意、头:任意）
	for name, tool := range map[string]string{
		"search": autoToolSearch, "web_search": autoToolSearch, "Google.Search": autoToolSearch, "default_api:google_search": autoToolSearch,
		"browse.open": autoToolURL, "url_context:fetch": autoToolURL, "code_interpreter": autoToolCode, "PYTHON": autoToolCode, "google": "", "searcher": "",
	} {
		if got := builtinToolFor(name); got != tool {
			t.Errorf("builtinToolFor(%q) = %q，期望 %q", name, got, tool)
		}
	}
	if finishCallName("Malformed function call: call:google_search{queries:[x]}") != "" {
		t.Fatal("finishCallName 不改：新写法照旧取不出名字")
	}
}

// TestAutoToolHoldHints 见 docs/auto-tools.md 10.C5：4.8 的正例与反例；提前开词表命中的必然命中（H0）；零宽串不影响；超过 2000 字只看首尾；返回值只有类别
func TestAutoToolHoldHints(t *testing.T) {
	for _, text := range []string{
		"搜一下最新新闻", "最新新闻", "今天比特币多少钱", "帮我查查", "https://example.com/a 讲了什么", "看看这个\n```python\nprint(1)\n```", "算一下 3*7",
		"what's the news", "look it up", "这个 `print(2**10)` 输出什么", "最近的政策有什么变化", "www.example.com 是什么网站",
	} {
		if got := autoHoldHints(text); fmt.Sprint(got) != "[查资料类字眼]" {
			t.Errorf("%q 应命中：%v", text, got)
		}
	}
	for _, text := range []string{"你好呀", "*摸摸头* 今天陪我玩吧", "现在你是一个猫娘", "继续", "我们走吧", "检查一下我的语法", "调查一下这件事的原因", ""} {
		if got := autoHoldHints(text); got != nil {
			t.Errorf("%q 不应命中：%v", text, got)
		}
	}
	// 第 13 节合并后整体复查第 1 条：角色扮演叙述里的英文裸词、中文裸的“执行”“运行”、搜查/搜刮等、“现在的情况”、计算机，以及没有请求词的裸算式（状态栏
	// 数字）都不命中；同样的意思写成短语或带请求词时命中
	for _, text := range []string{
		"*I look up at her.*", "I run my fingers through her hair.", "Any news from the capital?", "I search the room for clues.", "What's the price for a room?",
		"The weather is cold.", "the final score was 3-2", "Let's go online and play.", "spider web", "Follow the dress code.", "*browses the market*",
		"Run the diagnostics, Jarvis.", "*执行任务前检查装备*", "请严格执行以上设定", "系统，运行一下扫描程序", "*搜查那间屋子*", "我们去搜刮一下战利品吧", "搜身", "搜集素材",
		"我观察了一下现在的情况", "*打开了计算机*", "It's 3/4 past noon.", "好感度 +5，当前 35/100", "HP: 80/100", "我查到了线索",
		// 合并后复查第二轮第 3、9 条补的短语不波及叙述：look up at、search the room、目前的情况、网上看到、网上找了
		"Could you look up at me?", "Can you search the room?", "Would you look up AT the stars?", "我观察了一下目前的情况", "*在网上看到一个有趣的帖子*",
		"我在网上找了很久", "Please, look up!",
	} {
		if got := autoHoldHints(text); got != nil {
			t.Errorf("%q 不应命中：%v", text, got)
		}
	}
	for _, text := range []string{
		"search the web for it", "search online", "look it up", "check that up", "latest news", "today's weather", "weather today", "what's the weather like",
		"weather forecast", "stock price", "exchange rate", "run this code", "the following script", "source code", "calculate 35/100", "计算 3/4", "python",
		"compute the sum", "这个 `print(2**10)` 输出什么", "你在搜什么", "价格", "多少钱", "最新版本", "google",
	} {
		if got := autoHoldHints(text); fmt.Sprint(got) != "[查资料类字眼]" {
			t.Errorf("%q 应命中：%v", text, got)
		}
	}
	// H0：提前开的三类词表命中的必然命中
	for index, text := range autoCorpusExpected {
		if len(autoTriggers(text)) > 0 && len(autoHoldHints(text)) == 0 {
			t.Errorf("应命中#%d：提前开命中而提示词表没命中", index+1)
		}
	}
	// 零宽串（随机后缀）不影响
	if autoHoldHints("\u200b\u200c最\u200d新新闻\ufeff") == nil || autoHoldHints("你\u200b好") != nil {
		t.Fatal("零宽字符不应影响提示词表")
	}
	// 超过 2000 字只看首尾各 500 字：中间的“搜索新闻”不算，结尾的算
	filler := strings.Repeat("啊", 1500)
	if autoHoldHints(filler+"搜索新闻"+filler) != nil {
		t.Fatal("长消息中间的字眼不应命中")
	}
	if autoHoldHints(filler+filler+"最新新闻") == nil {
		t.Fatal("长消息结尾的字眼应命中")
	}
}

// TestAutoToolHoldHintCorpus 见 docs/auto-tools.md 10.L2：4.8 在 L1 角色扮演语料与日常问答上的命中数不要求为 0，但写死上限，防止有人把表放宽到几乎全中；
// L1“应命中”类与只要求扣住思考的 autoHoldExpected 漏报为 0。失败时只打印样例编号。第 13 节合并后整体复查第 1 条收紧了表（英文只收短语，中文去掉裸的
// “执行”“运行”，裸算式不单独算），角色扮演语料并入酒馆角色扮演、状态栏与预设尾巴共 91 条：收紧前命中 59 条、收紧后 22 条，上限按 22 加 2 条余量；日常问答
// 30 条收紧前后都是 7 条，上限仍为 9。合并后复查第二轮补回的请求语气短语、排印撇号、what is/how's the weather、“最新情况”“上网看看”不改变这两个数
func TestAutoToolHoldHintCorpus(t *testing.T) {
	count := func(samples []string) (int, []int) {
		hits, misses := 0, []int(nil)
		for index, sample := range samples {
			if len(autoHoldHints(sample)) > 0 {
				hits++
			} else {
				misses = append(misses, index+1)
			}
		}
		return hits, misses
	}
	const roleplayLimit, dailyLimit = 24, 9
	if hits, _ := count(autoCorpusRoleplay); hits > roleplayLimit {
		t.Errorf("角色扮演命中 %d 条，超过上限 %d", hits, roleplayLimit)
	}
	if hits, _ := count(autoCorpusDaily); hits > dailyLimit {
		t.Errorf("日常问答命中 %d 条，超过上限 %d", hits, dailyLimit)
	}
	if _, misses := count(autoCorpusExpected); len(misses) != 0 {
		t.Errorf("应命中类漏报：%v", misses)
	}
	if _, misses := count(autoHoldExpected); len(misses) != 0 {
		t.Errorf("只要求扣住思考的应命中类漏报：%v", misses)
	}
	if len(autoCorpusRoleplay) != 91 {
		t.Fatalf("角色扮演语料 %d 条（改了语料要同步上面的上限与 docs/auto-tools.md 10.L2 的前后对比）", len(autoCorpusRoleplay))
	}
}

// autoWatchHarness 为观察器单元测试的环境：放行的事件按顺序记下，commit 按 denied 返回（为空时照真实的 take 占用次数）
type autoWatchHarness struct {
	watch     *autoToolWatch
	budget    *RegenerationBudget
	passed    []Event
	delivered bool
	denied    string
	infos     *infoRecorder
	record    *InterruptRecord
	started   time.Time
}

// newAutoWatchHarness 建一个按 plan 武装的观察器（plan 为 nil 时按“总条件成立、三种工具都可开”）
func newAutoWatchHarness(t *testing.T, stream bool, plan *autoToolPlan) *autoWatchHarness {
	t.Helper()
	if plan == nil {
		plan = &autoToolPlan{options: &AutoToolsOptions{}, state: NewAutoToolState(), eligible: true, openable: []string{autoToolSearch, autoToolURL, autoToolCode}}
	}
	harness := &autoWatchHarness{budget: NewRegenerationBudget(), infos: &infoRecorder{}, record: NewInterruptRecord("no_tools", nil), started: time.Now()}
	ctx := ContextWithInterruptRecord(harness.infos.context(context.Background()), harness.record)
	harness.watch = newAutoToolWatch(ctx, plan, autoToolWatchOptions{
		stream: stream, unguarded: true, rounds: &longOutputRounds{}, budget: harness.budget,
		forward: func(event Event) error {
			harness.passed = append(harness.passed, event)
			harness.delivered = true
			return nil
		},
		commit: func() (int, string) {
			if harness.denied != "" {
				return 0, harness.denied
			}
			sequence, ok := harness.budget.take()
			if !ok {
				return 0, autoReasonBudget()
			}
			return sequence, ""
		},
		delivered: func() bool { return harness.delivered },
	})
	harness.watch.arm(GenerateRequest{}, harness.started)
	return harness
}

// TestAutoToolWatchBuffer 见 docs/auto-tools.md 5.3：扣住的思考与截住的调用放进同一个按到达顺序的缓冲；没有信号时原样放出（顺序不变）；提交后保留缓冲与
// 信号，release 放出并退还次数（不变量），consume 之后 release 不再退次数，reset 丢弃缓冲；giveUp 放出、写 L4、补 want_*、退还次数；提交被拒时放出、写 L4
func TestAutoToolWatchBuffer(t *testing.T) {
	thought := Event{Kind: EventReasoning, Text: "想"}
	signature := Event{Kind: EventThoughtSignature, ThoughtSignature: "sig"}
	ghost := Event{Kind: EventToolCall, ToolCall: &FunctionCall{Name: "google_search", Arguments: []byte(`{}`)}}
	text := Event{Kind: EventText, Text: "答"}
	kinds := func(events []Event) string {
		var out []string
		for _, event := range events {
			out = append(out, string(event.Kind))
		}
		return strings.Join(out, ",")
	}
	// 没有信号：思考与签名扣住，正文到来时一并按原顺序放出，之后一律放行
	harness := newAutoWatchHarness(t, false, nil)
	for _, event := range []Event{thought, signature} {
		if err := harness.watch.admit(event); err != nil {
			t.Fatal(err)
		}
	}
	if len(harness.passed) != 0 || !harness.watch.holding() {
		t.Fatalf("思考应扣住：%s", kinds(harness.passed))
	}
	_ = harness.watch.admit(text)
	_ = harness.watch.admit(thought)
	if kinds(harness.passed) != "reasoning,thought_signature,text,reasoning" || harness.watch.holding() {
		t.Fatalf("放出顺序 = %s", kinds(harness.passed))
	}
	// 截住调用后又来事件：先放出缓冲再放行，观察器失效
	harness = newAutoWatchHarness(t, false, nil)
	_ = harness.watch.admit(thought)
	_ = harness.watch.admit(ghost)
	if len(harness.passed) != 0 {
		t.Fatalf("幽灵调用应截住：%s", kinds(harness.passed))
	}
	_ = harness.watch.admit(thought)
	if kinds(harness.passed) != "reasoning,tool_call,reasoning" || harness.watch.live() {
		t.Fatalf("截住后又来事件：%s", kinds(harness.passed))
	}
	// 提交：保留缓冲与信号；release 放出并退还次数（不变量）
	harness = newAutoWatchHarness(t, false, nil)
	_ = harness.watch.admit(thought)
	_ = harness.watch.admit(ghost)
	output := generatedOutputParts{}
	output.observe(thought)
	output.observe(ghost)
	if err := harness.watch.resolve(&Event{Kind: EventFinish, FinishReason: "stop"}, &output, wrapRoundInfo{}, nil, false); err != nil {
		t.Fatal(err)
	}
	signal := harness.watch.committed()
	if signal.tool != autoToolSearch || signal.sequence != 1 || signal.sign != "幽灵函数调用 google_search" || len(harness.passed) != 0 ||
		harness.budget.Remaining() != 1 || !harness.watch.pending() {
		t.Fatalf("应提交并保留缓冲：%+v，放行 %s，剩余 %d", signal, kinds(harness.passed), harness.budget.Remaining())
	}
	if err := harness.watch.release(); err != nil {
		t.Fatal(err)
	}
	if kinds(harness.passed) != "reasoning,tool_call" || harness.budget.Remaining() != 2 || harness.watch.pending() {
		t.Fatalf("release 应放出并退还次数：%s，剩余 %d", kinds(harness.passed), harness.budget.Remaining())
	}
	_ = harness.watch.release()
	if harness.budget.Remaining() != 2 || len(harness.passed) != 2 {
		t.Fatal("release 应幂等")
	}
	// 提交后由兜底分支消费：consume 之后 release 不再退次数，reset 丢弃缓冲
	harness = newAutoWatchHarness(t, false, nil)
	_ = harness.watch.admit(thought)
	_ = harness.watch.resolve(&Event{Kind: EventFinish, FinishReason: "malformed_function_call", FinishMessage: "Malformed function call: call:code_execution{code:print(1)}"},
		&generatedOutputParts{}, wrapRoundInfo{}, nil, false)
	if signal := harness.watch.committed(); signal.tool != autoToolCode || signal.sign != "结束原因 malformed_function_call，结束说明里的调用 code_execution" {
		t.Fatalf("结束说明的信号 = %+v", signal)
	}
	harness.watch.consume()
	harness.watch.reset()
	_ = harness.watch.release()
	if len(harness.passed) != 0 || harness.budget.Remaining() != 1 {
		t.Fatalf("消费后丢弃缓冲、不退次数：%s，剩余 %d", kinds(harness.passed), harness.budget.Remaining())
	}
	// giveUp：放出缓冲、写 L4、补 want_*、退还次数
	harness = newAutoWatchHarness(t, false, nil)
	_ = harness.watch.admit(thought)
	_ = harness.watch.resolve(&Event{Kind: EventFinish, FinishReason: "malformed_function_call", FinishMessage: "call:google_search{q:1}"},
		&generatedOutputParts{}, wrapRoundInfo{}, nil, false)
	signal = harness.watch.committed()
	if err := harness.watch.giveUp(harness.watch.ctx, signal, autoReasonEnded); err != nil {
		t.Fatal(err)
	}
	if kinds(harness.passed) != "reasoning" || harness.budget.Remaining() != 2 || harness.record.requestFlags() != "no_tools,want_search" ||
		fmt.Sprint(harness.infos.matching("模型去调")) != "[自动打开内置工具 | 模型去调 google_search，但请求已结束，按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" {
		t.Fatalf("giveUp：%s，剩余 %d，标志 %s，日志 %q", kinds(harness.passed), harness.budget.Remaining(), harness.record.requestFlags(), harness.infos.matching("模型去调"))
	}
	// 提交被拒（准入原文）：放出缓冲、写 L4（原因照原文）、补 want_*
	harness = newAutoWatchHarness(t, false, nil)
	harness.denied = "账号冷却至 15:04:05（原因=测试）"
	_ = harness.watch.admit(thought)
	_ = harness.watch.resolve(&Event{Kind: EventFinish, FinishReason: "unexpected_tool_call", FinishMessage: "call:url_context{urls:[x]}"},
		&generatedOutputParts{}, wrapRoundInfo{}, nil, false)
	if harness.watch.pending() || kinds(harness.passed) != "reasoning" || harness.record.requestFlags() != "no_tools,want_url" ||
		len(harness.infos.matching("但账号冷却至 15:04:05（原因=测试），按原有规则处理")) != 1 {
		t.Fatalf("提交被拒：%s，标志 %s，日志 %q", kinds(harness.passed), harness.record.requestFlags(), harness.infos.infos)
	}
	// 以错误结束、明确拦截、excluded：没有信号，缓冲原样放出，不写 L4
	for name, resolve := range map[string]func(*autoToolWatch) error{
		"断流": func(w *autoToolWatch) error {
			return w.resolve(nil, &output, wrapRoundInfo{}, errStreamInterruptedForTest, false)
		},
		"safety": func(w *autoToolWatch) error {
			return w.resolve(&Event{Kind: EventFinish, FinishReason: "safety"}, &output, wrapRoundInfo{}, nil, false)
		},
		"excluded": func(w *autoToolWatch) error {
			return w.resolve(&Event{Kind: EventFinish, FinishReason: "stop"}, &output, wrapRoundInfo{}, nil, true)
		},
	} {
		harness = newAutoWatchHarness(t, false, nil)
		_ = harness.watch.admit(thought)
		_ = harness.watch.admit(ghost)
		if err := resolve(harness.watch); err != nil {
			t.Fatal(err)
		}
		if harness.watch.pending() || kinds(harness.passed) != "reasoning,tool_call" || len(harness.infos.matching(autoToolsLogPrefix+"模型去调")) != 0 {
			t.Fatalf("%s：不应兜底：%s，日志 %q", name, kinds(harness.passed), harness.infos.infos)
		}
	}
}

// errStreamInterruptedForTest 为观察器单元测试里的“以错误结束”
var errStreamInterruptedForTest = fmt.Errorf("测试断流")

// TestAutoToolWatchArm 见 docs/auto-tools.md 5.3 的武装条件：总条件不成立、本请求已停用、“可开集合 − 已带”为空、次数用完、续写已发第二轮、有工具约束时不武装；
// 思考扣住另要求不是 full-、不是 legacy、这次发送没有任何工具、非流式或流式且命中 4.8
func TestAutoToolWatchArm(t *testing.T) {
	base := func() *autoToolPlan {
		return &autoToolPlan{options: &AutoToolsOptions{}, state: NewAutoToolState(), eligible: true, openable: []string{autoToolSearch, autoToolCode}}
	}
	check := func(name string, plan *autoToolPlan, options autoToolWatchOptions, source GenerateRequest, armed, hold, missed bool) {
		t.Helper()
		if options.budget == nil {
			options.budget = NewRegenerationBudget()
		}
		if options.rounds == nil {
			options.rounds = &longOutputRounds{}
		}
		watch := newAutoToolWatch(context.Background(), plan, options)
		watch.arm(source, time.Now())
		if watch.armed != armed || watch.holdThoughts != hold || watch.hintMissed != missed {
			t.Errorf("%s：武装 %v、扣思考 %v、没命中 %v，期望 %v、%v、%v", name, watch.armed, watch.holdThoughts, watch.hintMissed, armed, hold, missed)
		}
	}
	unguarded := autoToolWatchOptions{unguarded: true}
	check("非流式", base(), unguarded, GenerateRequest{}, true, true, false)
	check("流式没命中 4.8", base(), autoToolWatchOptions{unguarded: true, stream: true}, GenerateRequest{}, true, false, true)
	hinted := base()
	hinted.holdHint = true
	check("流式命中 4.8", hinted, autoToolWatchOptions{unguarded: true, stream: true}, GenerateRequest{}, true, true, false)
	check("legacy", base(), autoToolWatchOptions{unguarded: true, legacy: true}, GenerateRequest{}, true, false, false)
	check("full-", base(), autoToolWatchOptions{unguarded: true, full: true}, GenerateRequest{}, true, false, false)
	withSearch := GenerateRequest{Tools: Tools{Google: []string{autoToolSearch}}}
	check("这次发送已带搜索", base(), unguarded, withSearch, true, false, false)
	check("可开的都已带", base(), unguarded, GenerateRequest{Tools: Tools{Google: []string{autoToolSearch, autoToolCode}}}, false, false, false)
	check("有工具约束", base(), autoToolWatchOptions{}, GenerateRequest{}, false, false, false)
	spent := NewRegenerationBudget()
	spent.take()
	spent.take()
	check("次数用完", base(), autoToolWatchOptions{unguarded: true, budget: spent}, GenerateRequest{}, false, false, false)
	continued := &longOutputRounds{}
	continued.continued.Store(true)
	check("续写已发第二轮", base(), autoToolWatchOptions{unguarded: true, rounds: continued}, GenerateRequest{}, false, false, false)
	disabled := base()
	disabled.state.disable()
	check("本请求已停用", disabled, unguarded, GenerateRequest{}, false, false, false)
	reasoned := base()
	reasoned.eligible, reasoned.reason = false, autoReasonStructured
	check("总条件不成立（带原因）", reasoned, unguarded, GenerateRequest{}, false, false, false)
	silent := base()
	silent.eligible = false
	if newAutoToolWatch(context.Background(), silent, unguarded) != nil || newAutoToolWatch(context.Background(), nil, unguarded) != nil {
		t.Fatal("没有计划或静默的总条件不成立时观察器应为 nil")
	}
}

// TestAutoToolWatchHoldLimit 见 docs/auto-tools.md 5.3 的扣住上限：流式请求距第一次往缓冲里放事件满上限时，之后的第一个事件先放出缓冲（写 L6，每请求一行），
// 这次发送不再兜底；resolve 发现到限时同样放出，有信号时 L4 原因为“思考已扣住满 …”；非流式不设上限
func TestAutoToolWatchHoldLimit(t *testing.T) {
	saved := autoToolThoughtHoldLimit
	autoToolThoughtHoldLimit = 20 * time.Millisecond
	t.Cleanup(func() { autoToolThoughtHoldLimit = saved })
	thought := Event{Kind: EventReasoning, Text: "想"}
	hinted := &autoToolPlan{options: &AutoToolsOptions{}, state: NewAutoToolState(), eligible: true, openable: []string{autoToolSearch}, holdHint: true}
	harness := newAutoWatchHarness(t, true, hinted)
	_ = harness.watch.admit(thought)
	time.Sleep(40 * time.Millisecond)
	_ = harness.watch.admit(thought)
	if len(harness.passed) != 2 || harness.watch.live() || len(harness.infos.matching("思考已扣住 20ms，先交出")) != 1 {
		t.Fatalf("到限应先放出：放行 %d，日志 %q", len(harness.passed), harness.infos.infos)
	}
	_ = harness.watch.resolve(&Event{Kind: EventFinish, FinishReason: "malformed_function_call", FinishMessage: "call:google_search{q:1}"}, &generatedOutputParts{},
		wrapRoundInfo{}, nil, false)
	if harness.watch.pending() || len(harness.infos.matching("但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理")) != 1 ||
		len(harness.infos.matching("先交出")) != 1 {
		t.Fatalf("admit 发现到限、已放出之后有信号：日志 %q", harness.infos.infos)
	}
	// resolve 发现到限（还扣着）：放出、写 L6 与 L4（原因“思考已扣住满 …”）
	hinted = &autoToolPlan{options: &AutoToolsOptions{}, state: NewAutoToolState(), eligible: true, openable: []string{autoToolSearch}, holdHint: true}
	harness = newAutoWatchHarness(t, true, hinted)
	_ = harness.watch.admit(thought)
	time.Sleep(40 * time.Millisecond)
	_ = harness.watch.resolve(&Event{Kind: EventFinish, FinishReason: "malformed_function_call", FinishMessage: "call:google_search{q:1}"}, &generatedOutputParts{},
		wrapRoundInfo{}, nil, false)
	if harness.watch.pending() || len(harness.passed) != 1 || len(harness.infos.matching("但思考已扣住满 20ms，按原有规则处理")) != 1 ||
		len(harness.infos.matching("先交出")) != 1 || harness.record.requestFlags() != "no_tools,want_search" {
		t.Fatalf("resolve 发现到限：放行 %d，日志 %q，标志 %s", len(harness.passed), harness.infos.infos, harness.record.requestFlags())
	}
	// 整秒时写“15 秒”
	autoToolThoughtHoldLimit = 15 * time.Second
	if autoReasonHoldExpired() != "思考已扣住满 15 秒" || autoHoldExpiredInfo() != "自动打开内置工具 | 思考已扣住 15s，先交出；这次生成之后不再因模型调内置工具而重新生成" {
		t.Fatalf("上限写法：%q %q", autoReasonHoldExpired(), autoHoldExpiredInfo())
	}
	autoToolThoughtHoldLimit = 20 * time.Millisecond
	// 非流式不设上限
	plain := newAutoWatchHarness(t, false, nil)
	_ = plain.watch.admit(thought)
	time.Sleep(40 * time.Millisecond)
	_ = plain.watch.admit(thought)
	if len(plain.passed) != 0 || !plain.watch.live() {
		t.Fatalf("非流式不应到限：放行 %d", len(plain.passed))
	}
}

package aistudio

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// 官网续写模型（能力码 91）的请求在第 6 步（官网续写中途断开后改用模拟续写）之后逐字节、逐事件不变：官网续写正常走完（没有中断）的 long-、full-
// 请求与不带前缀的普通请求，各次发送的请求体、交给下游的事件、续写进度与请求日志说明对照第 6 步之前的代码跑出的金样
// （testdata/official_plain_golden.json，由同一组情形在第 6 步之前的提交上生成）。中途断开改用模拟续写的情形见 official_break_test.go。
// 带前缀而按官网分段的 5 个情形（marked）后来也加了结束标记（docs/anti-truncation.md 1.1 第 12 条）：金样仍是加标记之前的，不重新生成，比较前只在
// 金样上做两处替换（系统指令末尾接标记规则、“不加结束标记”那一行说明，见 markedOfficialGolden），其余逐字节相同；普通请求直接对照原金样。
// 官网续写的一段写到上限却没有续写凭证时，这一类请求后来改用模拟续写（见 token_lost_test.go），原来的一例随之去掉；换成不受影响的四例（结构化输出、
// 必须调用函数），金样在那项改动之前的提交上生成。
// 目录的单轮上限不低于总上限时，其他请求后来改为只发一轮普通请求（见 one_round_test.go）：总上限 40000 的两例改用单轮上限 32768 的模型（single），金样不变；
// 结构化输出与必须调用函数的请求照旧分段，另加总上限 65536、单轮上限 65536 的四例，金样在那项改动之前的提交上生成。
// 普通请求按官网分段的情形（客户端最大输出超过 32768，见 legacy_long.go 的 PlainOfficialCandidate）对照的是抗截断关闭的 long- 同一请求在这项改动
// 之前的提交上跑出的金样（情形的 golden）

// updateOfficialGolden 重新生成金样（只在情形对应的改动之前的提交上运行，见文件开头）
var updateOfficialGolden = flag.Bool("update-official-golden", false, "重新生成 testdata/official_plain_golden.json")

// officialPlainScenario 为一个情形：streams 为假上游按调用顺序返回的流，request 改动请求，model 改动模型目录行；golden 为生成金样时再对请求做的改动
// （金样来自另一种请求时用，nil 为没有）；marked 为金样之后加了结束标记的请求（见文件开头）；single 为模型目录的单轮上限，0 为 65536
type officialPlainScenario struct {
	name    string
	streams []string
	request func(*GenerateRequest)
	model   func(*Model)
	golden  func(*GenerateRequest)
	marked  bool
	single  int64
}

func officialPlainScenarios() []officialPlainScenario {
	limit := func(value int64) func(*GenerateRequest) {
		return func(request *GenerateRequest) { request.Config.MaxOutputTokens = &value }
	}
	total := func(value int64) func(*GenerateRequest) {
		return func(request *GenerateRequest) { request.LongOutputDefaultTokens = value }
	}
	plain := func(request *GenerateRequest) { request.LongOutput = false }
	full := func(request *GenerateRequest) { request.LongOutput, request.FullOutput = false, true }
	segmented := func(request *GenerateRequest) {
		plain(request)
		limit(60000)(request)
		request.MinOutputTokens = 60000
	}
	legacyLong := func(request *GenerateRequest) {
		request.LongOutput, request.AntiTruncation, request.LongOutputDefaultTokens = true, legacyOptions(), 60000
	}
	jsonOutput := func(request *GenerateRequest) { request.Config.ResponseMIMEType = "application/json" }
	required := func(request *GenerateRequest) { request.Tools = guardTools("required", "", false) }
	withFunctions := func(model *Model) { model.Capabilities["function_declarations"] = true }
	return []officialPlainScenario{
		{name: "官网续写三轮", marked: true, streams: []string{
			longStream(`[[[[[`+longPart("第一段", false)+`],"model"],null,null,null,null,null,null,null,"tok-early"]]]`, longFinishFrame(22, "tok-1", 100, 32000, 32100)),
			longStream(longTextFrame("第二段", false), longFinishFrame(2, "tok-2", 100, 32768, 32868)),
			longStream(longTextFrame("第三段", false), longFinishFrame(1, "", 100, 100, 200)),
		}},
		{name: "官网续写到客户端总上限", marked: true, single: 32768, request: total(40000), streams: []string{
			longStream(longTextFrame("前", false), longFinishFrame(2, "tok-1", 10, 32768, 32778)),
			longStream(longTextFrame("后", false), longFinishFrame(2, "tok-2", 10, 7232, 7242)),
		}},
		{name: "官网续写累计输出已达总上限", marked: true, single: 32768, request: total(40000), streams: []string{
			longStream(longTextFrame("前", false), longFinishFrame(22, "tok-1", 10, 32768, 40778, 8000)),
		}},
		{name: "结构化输出 22 没有续写 token", request: jsonOutput, streams: []string{longStream(longTextFrame(`{"a":`, false), longFinishFrame(22, "", 10, 32768, 32778)), "不应再发"}},
		{name: "结构化输出 max_tokens 没有续写 token", request: jsonOutput, streams: []string{longStream(longTextFrame(`{"a":`, false), longFinishFrame(2, "", 10, 32768, 32778)), "不应再发"}},
		{name: "必须调用函数 22 没有续写 token", request: required, model: withFunctions, streams: []string{longStream(longTextFrame("还没调用", false), longFinishFrame(22, "", 10, 32768, 32778)), "不应再发"}},
		{name: "必须调用函数 max_tokens 没有续写 token", request: required, model: withFunctions, streams: []string{longStream(longTextFrame("还没调用", false), longFinishFrame(2, "", 10, 32768, 32778)), "不应再发"}},
		{name: "结构化输出总上限 65536 两段", request: chained(jsonOutput, total(65536)), streams: []string{
			longStream(longTextFrame(`{"a":"甲`, false), longFinishFrame(22, "tok-1", 10, 32768, 32778)), longStream(longTextFrame(`乙"}`, false), longFinishFrame(1, "", 10, 5, 15)),
		}},
		{name: "结构化输出总上限 65536 第一段断开", request: chained(jsonOutput, total(65536)), streams: []string{longStream(longTextFrame(`{"a":`, false)), "不应再发"}},
		{name: "必须调用函数总上限 65536 两段", request: chained(required, total(65536)), model: withFunctions, streams: []string{
			longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 10, 0, 32778, 32768)), longStream(guardCallFrame, longFinishFrame(1, "", 10, 5, 15)),
		}},
		{name: "必须调用函数总上限 65536 断开之后停在 32768", request: chained(required, total(65536)), model: withFunctions, streams: []string{
			longStream(longTextFrame("想一想", true), usageTextFrame("先说一句，", 10, 1000)),
			longStream(longTextFrame("还没调用", false), longFinishFrame(2, "", 10, 32768, 32778)), "不应再发",
		}},
		{name: "官网续写带思考与搜索来源", marked: true, streams: []string{
			longStream(longTextFrame("想一想", true), longTextFrame("甲", false), longFinishFrame(22, "tok-1", 10, 32768, 32800, 22)),
			longStream(longTextFrame("再想想", true), longTextFrame("乙", false), longGroundingFrame(0, 3), longFinishFrame(1, "", 10, 5, 15)),
		}},
		{name: "full- 官网续写两轮", marked: true, request: full, streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 100, 32000, 32100)),
			longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 100, 100, 200)),
		}},
		{name: "官网续写模型的普通请求正常结束", request: plain, streams: []string{longStream(longTextFrame("普通", false), longFinishFrame(1, "", 10, 5, 15))}},
		{name: "官网续写模型的普通请求断流", request: plain, streams: []string{longStream(longTextFrame("普通", false))}},
		{name: "官网续写模型的普通请求 22", request: plain, streams: []string{longStream(longTextFrame("普通", false), longFinishFrame(22, "tok-1", 10, 5, 15))}},
		{name: "官网续写模型的普通请求交出后 other", request: plain, streams: []string{longStream(longTextFrame("普通", false), longFinishFrame(5, "", 10, 5, 15))}},
		{name: "官网续写模型的普通请求流尾 500", request: plain, streams: []string{regenStream(`[13,"internal error"]`, longTextFrame("普通", false))}},
		{name: "官网续写模型的普通请求 60000 两轮", request: segmented, golden: legacyLong, streams: []string{
			longStream(longTextFrame("想一想", true), longTextFrame("第一段", false), longFinishFrame(2, "tok-1", 100, 32000, 32868, 768)),
			longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 100, 20000, 20100)),
		}},
		{name: "官网续写模型的普通请求 60000 第二轮断开", request: segmented, golden: legacyLong, streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 100, 32768, 32868)),
			`[[` + longTextFrame("第二段半截", false) + `,`,
		}},
		{name: "官网续写模型总上限不超过一轮", request: total(20000), streams: []string{longStream(longTextFrame("短", false), longFinishFrame(1, "", 10, 5, 15))}},
	}
}

// markedOfficialGolden 把加结束标记之前的金样换成加了标记之后应有的样子：每次发送的系统指令 "be helpful" 后面另起一段接标记规则，请求日志里“不加结束标记：
// 官网续写计划”改为“已加结束标记”；每处恰好出现一次，其余字节不动
func markedOfficialGolden(t *testing.T, bodies []string, events string) ([]string, string) {
	t.Helper()
	replaceOnce := func(text, old, new string) string {
		if count := strings.Count(text, old); count != 1 {
			t.Fatalf("金样里 %q 出现 %d 次，期望 1 次:\n%s", old, count, text)
		}
		return strings.Replace(text, old, new, 1)
	}
	system, err := json.Marshal(joinEndMarker("be helpful"))
	if err != nil {
		t.Fatal(err)
	}
	marked := make([]string, len(bodies))
	for index, body := range bodies {
		marked[index] = replaceOnce(body, `"be helpful"`, string(system))
	}
	return marked, replaceOnce(events, endMarkerSkippedInfo+"官网续写计划", fmt.Sprintf(endMarkerAddedInfo, 0))
}

// officialRawUpstream 记下每次发送的原始请求体，再交给 longUpstream 按顺序返回流
type officialRawUpstream struct {
	inner  *longUpstream
	mu     sync.Mutex
	bodies []string
}

func (upstream *officialRawUpstream) DoProtected(ctx context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	upstream.mu.Lock()
	upstream.bodies = append(upstream.bodies, string(rpc.Body))
	upstream.mu.Unlock()
	return upstream.inner.DoProtected(ctx, request, rpc)
}

// officialPlainElapsed 匹配说明里每次运行不同的耗时（工具约束扣住那一行的写法为“首个上游事件=”）
var officialPlainElapsed = regexp.MustCompile(`((本次)?耗时|首个上游事件)=[^ |]+`)

// officialPlainDump 发送情形里的请求，返回各次发送的请求体、事件与进度、说明、中断记录的逐项写法，以及事件本身
func officialPlainDump(t *testing.T, scenario officialPlainScenario) ([]string, string, []Event) {
	t.Helper()
	model, defaults := longArgonModel()
	if scenario.single > 0 {
		model.OutputTokenLimit, defaults.MaxOutputTokens = scenario.single, scenario.single
	}
	if scenario.model != nil {
		scenario.model(&model)
	}
	upstream := &officialRawUpstream{inner: &longUpstream{streams: scenario.streams}}
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
	request := longRequest(model.ID, true)
	request.System = "be helpful"
	if scenario.request != nil {
		scenario.request(&request)
	}
	notes := &noteRecorder{}
	var mu sync.Mutex
	var infos, progress []string
	ctx := ContextWithRequestInfoObserver(notes.context(context.Background()), func(line string) {
		mu.Lock()
		infos = append(infos, line)
		mu.Unlock()
	})
	ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
		errText := "-"
		if item.Err != nil {
			errText = item.Err.Error()
		}
		mu.Lock()
		progress = append(progress, fmt.Sprintf("stage=%d|mode=%s|round=%d|finish=%s|in=%d|out=%d|output=%d|total=%d|next=%v|stop=%s|prefill=%s|trigger=%s|"+
			"sending=%v|result=%s|recovery=%s|triggers=%v|rescues=%d|final=%s|err=%s|interrupt=%v",
			item.Stage, item.Mode, item.Round, item.RoundFinish, item.RoundInput, item.RoundOutput, item.Output, item.Total, item.Next, item.Stop,
			item.Prefill, item.Trigger, item.Sending, item.Result, item.Recovery, item.Triggers, item.Rescues, item.Finish, errText, item.Interrupt != nil))
		mu.Unlock()
	})
	ctx, record, _ := recordContext(ctx, "long")
	events, err := client.Generate(ctx, request)
	if err != nil {
		return nil, "generate error: " + err.Error(), nil
	}
	got := collectEvents(t, events)
	upstream.mu.Lock()
	bodies := append([]string(nil), upstream.bodies...)
	upstream.mu.Unlock()
	notes.mu.Lock()
	defer notes.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	dump := buildPlainEventDump(got) + "\nprogress=" + strings.Join(progress, "\n") + "\nnotes=" + strings.Join(notes.notes, " / ") +
		"\ninfos=" + strings.Join(infos, " / ") + "\nrecord=" + record.String()
	return bodies, officialPlainElapsed.ReplaceAllString(dump, "耗时=X"), got
}

// TestOfficialPlainGolden 官网续写正常走完（没有中断）的 long-、full- 请求（三轮、到客户端总上限、累计输出已达总上限、带思考与搜索来源）、
// 没有续写 token 而不改用模拟续写的结构化输出与必须调用函数的请求与官网续写模型的普通请求（正常结束、断流、22、交出后 other、流尾 500）以及总上限不超过一轮的 long- 请求：各次发送的请求体、事件、
// 续写进度、请求日志说明与中断记录与第 6 步之前的金样逐字节相同（官网续写的 long-、full- 除结束标记规则与它的那行说明，见 markedOfficialGolden）；
// 普通请求 60000 按官网分段的两例与抗截断关闭的 long- 的金样相同
func TestOfficialPlainGolden(t *testing.T) {
	scenarios := officialPlainScenarios()
	if *updateOfficialGolden {
		golden := map[string]struct {
			Bodies []string `json:"bodies"`
			Events string   `json:"events"`
		}{}
		for _, scenario := range scenarios {
			if golden := scenario.golden; golden != nil {
				change := scenario.request
				scenario.request = func(request *GenerateRequest) { change(request); golden(request) }
			}
			bodies, events, _ := officialPlainDump(t, scenario)
			golden[scenario.name] = struct {
				Bodies []string `json:"bodies"`
				Events string   `json:"events"`
			}{bodies, events}
		}
		data, err := json.MarshalIndent(golden, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("testdata/official_plain_golden.json", append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile("testdata/official_plain_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]struct {
		Bodies []string `json:"bodies"`
		Events string   `json:"events"`
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden) != len(scenarios) {
		t.Fatalf("金样有 %d 个情形，测试有 %d 个", len(golden), len(scenarios))
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			want, ok := golden[scenario.name]
			if !ok {
				t.Fatal("金样里没有这个情形")
			}
			if scenario.marked {
				want.Bodies, want.Events = markedOfficialGolden(t, want.Bodies, want.Events)
			}
			bodies, events, _ := officialPlainDump(t, scenario)
			if strings.Join(bodies, "\n") != strings.Join(want.Bodies, "\n") {
				t.Fatalf("请求体与金样不同：\n得到 %q\n金样 %q", bodies, want.Bodies)
			}
			if events != want.Events {
				t.Fatalf("事件与金样不同：\n得到 %s\n金样 %s", events, want.Events)
			}
		})
	}
}

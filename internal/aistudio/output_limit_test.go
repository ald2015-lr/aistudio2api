package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// 发送的最大输出的记录（output_limit.go）：都经 Client.Generate 走真实的编码，报告的值与假上游收到的请求体核对

// outputLimitTruncated 为客户端的值被截到单轮上限时请求日志的一行
const outputLimitTruncated = "客户端最大输出 %d 超过模型单轮上限 %d，按 %d 发送（官网分段只在 Playground、能力码 91 的模型上进行）"

// outputLimitCapped 为按官网分段的普通请求被封顶时请求日志的一行
const outputLimitCapped = "客户端最大输出 %d 超过普通请求的总上限 %d，按 %d 分段发送"

// outputLimitRun 为一次 Generate 的结果：报告的值（提高或封顶，见 ContextWithAdjustedOutputObserver）、请求日志里的截断与封顶说明、排查记录里的提高说明，
// 以及上游第一次收到的最大输出（没发送该项时为 nil）
type outputLimitRun struct {
	adjusted     []int64
	infos, notes []string
	sent         any
}

// outputLimitGenerate 在只有 model 的目录上发一个请求，channel 为 playground（空）、build；guard 不为 nil 时作为这个请求的同因护栏状态（多次尝试共用）
func outputLimitGenerate(
	t *testing.T, request GenerateRequest, model Model, defaults GenerationDefaults, channel string, guard *SameCauseGuard,
) outputLimitRun {
	t.Helper()
	var run outputLimitRun
	trace := NewTrace()
	setup := autoFallbackSetup{channel: channel, model: &model, defaults: &defaults, wrap: func(ctx context.Context) context.Context {
		ctx = ContextWithAdjustedOutputObserver(ContextWithTrace(ctx, trace), func(value int64) { run.adjusted = append(run.adjusted, value) })
		return ContextWithSameCauseGuard(ctx, guard)
	}}
	got := autoFallbackRun2(t, request, setup, autoAnswer("想", "答"))
	if got.err != nil || len(got.calls) == 0 {
		t.Fatalf("上游 %d 次，错误 %v", len(got.calls), got.err)
	}
	run.infos, run.notes = outputLimitLines(got.infos.matching(""), trace)
	if call := got.calls[0]; call.build != nil {
		var config map[string]any
		if err := json.Unmarshal(call.build["generationConfig"], &config); err != nil {
			t.Fatal(err)
		}
		run.sent = config["maxOutputTokens"]
	} else if config, _ := call.body[3].([]any); len(config) > 3 {
		run.sent = config[3]
	}
	return run
}

// outputLimitLines 挑出请求日志里的截断、封顶说明与排查记录里的提高说明（去掉时间）
func outputLimitLines(infos []string, trace *Trace) (truncated []string, raised []string) {
	for _, info := range infos {
		if strings.HasPrefix(info, "客户端最大输出") {
			truncated = append(truncated, info)
		}
	}
	for _, note := range trace.data.Notes {
		if _, text, _ := strings.Cut(note, " "); strings.HasPrefix(text, "客户端设置的最大输出") {
			raised = append(raised, text)
		}
	}
	return truncated, raised
}

// TestOutputLimitReport 每次尝试发送前报告一次采用的最大输出：被下限提高时为 min(下限, 所选账户的模型上限)，与请求体一致；普通请求按官网分段而超过总上限
// （65536，单轮上限更高的模型为单轮上限）时为总上限，另写一行；都没有时为 0。客户端的值超过单轮上限、又不分段续写时写一行说明，分段的与没有超过的不写。
// long-、full- 请求不论客户端给多少都按 LONG_OUTPUT_MAX_TOKENS（这里为 65536）发送，与客户端的值不同时报告总上限、只写进排查记录；照普通请求处理的
// （语音等建不出计划的，抗截断关闭的 long- 经 Build）除外
func TestOutputLimitReport(t *testing.T) {
	long := func(request *GenerateRequest) { request.LongOutput, request.LongOutputDefaultTokens = true, 65536 }
	off := func(request *GenerateRequest) { request.LongOutput = true }
	full := func(request *GenerateRequest) { long(request); request.LongOutput, request.FullOutput = false, true }
	jsonMode := func(request *GenerateRequest) { long(request); request.Config.ResponseMIMEType = "application/json" }
	longSpeech := func(request *GenerateRequest) {
		long(request)
		request.Config.SpeechConfig = &SpeechConfig{VoiceName: "Zephyr"}
	}
	legacy := func(request *GenerateRequest) { long(request); request.AntiTruncation = legacyOptions() }
	legacyJSON := func(request *GenerateRequest) { legacy(request); request.Config.ResponseMIMEType = "application/json" }
	speech := func(request *GenerateRequest) { request.Config.SpeechConfig = &SpeechConfig{VoiceName: "Zephyr"} }
	for _, test := range []struct {
		name          string
		client, floor int64
		limit         int64
		continued     bool
		channel       string
		change        func(*GenerateRequest)
		raised        int64
		sent          int64
		truncated     bool
		// capped 为普通请求按官网分段时封顶到的总上限；total 为 long-、full- 请求的总上限（与客户端的值不同时报告）
		capped, total int64
	}{
		{name: "下限比模型上限小", client: 1000, floor: 60000, limit: 65536, raised: 60000, sent: 60000},
		{name: "下限超过模型上限", client: 1000, floor: 60000, limit: 8192, raised: 8192, sent: 8192},
		{name: "客户端恰好为模型上限", client: 8192, floor: 60000, limit: 8192, sent: 8192},
		{name: "客户端恰好为下限", client: 60000, floor: 60000, limit: 65536, sent: 60000},
		{name: "客户端在下限与模型上限之间", client: 60001, floor: 60000, limit: 65536, sent: 60001},
		{name: "低于下限但超过模型上限", client: 20000, floor: 60000, limit: 8192, sent: 8192, truncated: true},
		{name: "下限关闭", client: 1000, limit: 65536, sent: 1000},
		{name: "没给", floor: 60000, limit: 65536, sent: 65536},
		{name: "Build提高", client: 1000, floor: 60000, limit: 32768, continued: true, channel: "build", raised: 32768, sent: 32768},
		{name: "Build截断", client: 60000, floor: 60000, limit: 32768, continued: true, channel: "build", sent: 32768, truncated: true},
		{name: "没有能力码91", client: 60000, floor: 60000, limit: 32768, sent: 32768, truncated: true},
		{name: "官网分段", client: 40000, floor: 60000, limit: 32768, continued: true, sent: 32768},
		{name: "官网分段的总上限被提高", client: 40000, floor: 60000, limit: 65536, continued: true, raised: 60000, sent: 32768},
		{name: "官网分段恰好为总上限", client: 65536, limit: 32768, continued: true, sent: 32768},
		{name: "官网分段超过总上限", client: 65537, limit: 32768, continued: true, sent: 32768, capped: 65536},
		{name: "官网分段远超过总上限", client: 2000000, floor: 60000, limit: 65536, continued: true, sent: 32768, capped: 65536},
		{name: "官网分段单轮上限更高", client: 100000, limit: 131072, continued: true, sent: 32768},
		{name: "官网分段超过更高的单轮上限", client: 200000, limit: 131072, continued: true, sent: 32768, capped: 131072},
		{name: "没有能力码91超过65536", client: 100000, limit: 65536, sent: 65536, truncated: true},
		{name: "Build超过65536", client: 100000, limit: 65536, continued: true, channel: "build", sent: 65536, truncated: true},
		{name: "能力码91不分段", client: 60000, floor: 60000, limit: 32768, continued: true, change: speech, sent: 32768, truncated: true},
		{name: "long-客户端给得小", client: 16, limit: 32768, change: long, sent: 32768, total: 65536},
		{name: "long-客户端给得小、有下限", client: 1000, floor: 60000, limit: 8192, change: long, sent: 8192, total: 65536},
		{name: "long-客户端给得大", client: 100000, limit: 32768, change: long, sent: 32768, total: 65536},
		{name: "long-客户端恰好为总上限", client: 65536, limit: 32768, change: long, sent: 32768},
		{name: "long-客户端没给", limit: 32768, change: long, sent: 32768},
		{name: "long-一轮就够", client: 16, limit: 65536, change: long, sent: 65536, total: 65536},
		{name: "long-单轮上限更高", client: 100000, limit: 131072, change: long, sent: 65536, total: 65536},
		{name: "long-经Build", client: 16, limit: 32768, change: long, channel: "build", sent: 32768, total: 65536},
		{name: "long-官网分段", client: 16, limit: 32768, continued: true, change: long, sent: 32768, total: 65536},
		{name: "long-官网分段、客户端给得大", client: 1048576, limit: 32768, continued: true, change: long, sent: 32768, total: 65536},
		{name: "long-能力码91一轮就够", client: 16, limit: 65536, continued: true, change: long, sent: 65536, total: 65536},
		{name: "full-能力码91一轮就够、客户端给得大", client: 1048576, limit: 65536, continued: true, change: full, sent: 65536, total: 65536},
		{name: "long-能力码91的结构化输出照旧分段", client: 16, limit: 65536, continued: true, change: jsonMode, sent: 32768, total: 65536},
		{name: "long-结构化输出只发一轮", client: 16, limit: 32768, change: jsonMode, sent: 32768, total: 32768},
		{name: "long-不延长", client: 16, limit: 32768, change: off, sent: 32768, total: 32768},
		{name: "long-语音照普通请求", client: 60000, limit: 32768, change: longSpeech, sent: 32768, truncated: true},
		{name: "full-客户端给得小", client: 16, limit: 32768, change: full, sent: 32768, total: 65536},
		{name: "full-客户端给得大", client: 100000, limit: 65536, change: full, sent: 65536, total: 65536},
		{name: "抗截断关闭的long-客户端给得小", client: 16, limit: 32768, change: legacy, sent: 32768, total: 65536},
		{name: "抗截断关闭的long-客户端给得大", client: 100000, limit: 32768, change: legacy, sent: 32768, total: 65536},
		{name: "抗截断关闭的long-一轮就够", client: 16, limit: 65536, change: legacy, sent: 65536, total: 65536},
		{name: "抗截断关闭的long-官网分段", client: 16, limit: 65536, continued: true, change: legacy, sent: 32768, total: 65536},
		{name: "抗截断关闭的long-不续写", client: 16, limit: 32768, change: legacyJSON, sent: 32768, total: 32768},
		{name: "抗截断关闭的long-经Build", client: 60000, limit: 32768, change: legacy, channel: "build", sent: 32768, truncated: true},
		{name: "抗截断关闭的long-经Build、客户端给得小", client: 16, limit: 32768, change: legacy, channel: "build", sent: 16},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := plainOfficialModel(test.limit, test.continued)
			request := longRequest(model.ID, false)
			request.MinOutputTokens = test.floor
			if test.client > 0 {
				request.Config.MaxOutputTokens = &test.client
			}
			if test.change != nil {
				test.change(&request)
			}
			run := outputLimitGenerate(t, request, model, defaults, test.channel, nil)
			if len(run.adjusted) != 1 || run.adjusted[0] != test.raised+test.capped+test.total || run.sent != float64(test.sent) {
				t.Fatalf("报告 %v、上游收到 %v，期望提高到 %d、封顶到 %d、总上限 %d、发送 %d", run.adjusted, run.sent, test.raised, test.capped, test.total, test.sent)
			}
			var infos, notes []string
			if test.truncated {
				infos = []string{fmt.Sprintf(outputLimitTruncated, test.client, test.limit, test.limit)}
			}
			if test.capped > 0 {
				infos = []string{fmt.Sprintf(outputLimitCapped, test.client, test.capped, test.capped)}
			}
			if test.raised > 0 {
				notes = []string{fmt.Sprintf("客户端设置的最大输出 %d 低于下限，发送时已提高到 %d（不超过模型上限）", test.client, test.raised)}
			}
			if test.total > 0 {
				notes = []string{fmt.Sprintf("客户端设置的最大输出 %d 不改变 long-、full- 请求的总上限，按 %d 发送", test.client, test.total)}
			}
			if fmt.Sprint(run.infos) != fmt.Sprint(infos) || fmt.Sprint(run.notes) != fmt.Sprint(notes) {
				t.Fatalf("截断或封顶说明 %q，期望 %q；排查记录 %q，期望 %q", run.infos, infos, run.notes, notes)
			}
		})
	}
}

// TestOutputLimitNotSent NB3 范围没有能力码 64 时不发最大输出：不报告提高，也不写截断说明（另有“客户端的最大输出未发送”）
func TestOutputLimitNotSent(t *testing.T) {
	for _, client := range []int64{1000, 60000} {
		model, defaults := plainOfficialModel(32768, false)
		defaults.NoMaxOutputTokens = true
		request := longRequest(model.ID, false)
		request.MinOutputTokens, request.Config.MaxOutputTokens = 60000, &client
		if run := outputLimitGenerate(t, request, model, defaults, "", nil); fmt.Sprint(run.adjusted) != "[0]" || run.sent != nil || run.infos != nil || run.notes != nil {
			t.Fatalf("客户端 %d：%+v", client, run)
		}
	}
}

// TestOutputLimitUnknown 图片模型的目录行既没有输出上限也没有能力码 64：客户端的值原样发送，不报告提高，也不写“超过模型单轮上限 0”；没给时不发这一项
func TestOutputLimitUnknown(t *testing.T) {
	for _, client := range []int64{0, 1000, 100000} {
		model, defaults := plainOfficialModel(0, false)
		model.Capabilities["image_route"], defaults.ImageRoute, defaults.ImageMaxOutputOptional = true, true, true
		request := longRequest(model.ID, false)
		var sent any
		if client > 0 {
			request.Config.MaxOutputTokens, sent = &client, float64(client)
		}
		if run := outputLimitGenerate(t, request, model, defaults, "", nil); fmt.Sprint(run.adjusted) != "[0]" || run.sent != sent || run.infos != nil || run.notes != nil {
			t.Fatalf("客户端 %d：%+v", client, run)
		}
	}
}

// TestOutputLimitInteraction Interaction（Omni）不套下限：客户端的小值原样发送、不报告提高；超过模型上限时截断并写一行
func TestOutputLimitInteraction(t *testing.T) {
	for client, sent := range map[int64]float64{1000: 1000, 65536: 65536, 100000: 65536} {
		capture := &interactionCapture{}
		upstream, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: capture})
		if err != nil {
			t.Fatal(err)
		}
		model := omniTestModel()
		upstream.catalogs[longTestAccount] = modelCatalog{
			models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: omniTestDefaults()}},
		}
		var raised []int64
		var infos []string
		trace := NewTrace()
		ctx := ContextWithAdjustedOutputObserver(ContextWithTrace(context.Background(), trace), func(value int64) { raised = append(raised, value) })
		ctx = ContextWithRequestInfoObserver(ctx, func(info string) { infos = append(infos, info) })
		request := longRequest(model.ID, false)
		request.MinOutputTokens, request.Config.MaxOutputTokens = 60000, &client
		if _, err := upstream.Generate(ctx, request); err == nil || len(capture.bodies) != 1 {
			t.Fatalf("应发往上游一次（测试上游返回错误）：%d 次，%v", len(capture.bodies), err)
		}
		truncated, notes := outputLimitLines(infos, trace)
		var want []string
		if client > 65536 {
			want = []string{fmt.Sprintf(outputLimitTruncated, client, 65536, 65536)}
		}
		if fmt.Sprint(raised) != "[0]" || notes != nil || fmt.Sprint(truncated) != fmt.Sprint(want) {
			t.Fatalf("客户端 %d：报告 %v，排查记录 %q，截断说明 %q", client, raised, notes, truncated)
		}
		var body []any
		if err := json.Unmarshal(capture.bodies[0], &body); err != nil {
			t.Fatal(err)
		}
		config := body[3].([]any)[17].([]any)[1].([]any)
		if config[7] != sent {
			t.Fatalf("客户端 %d：上游收到 %v，期望 %v", client, config[7], sent)
		}
	}
}

// TestOutputLimitOncePerRequest 同一个请求的多次尝试（换号）各报告一次提高值，请求日志的截断、封顶说明与排查记录的提高说明只写一次；上限不同的账户各写一行
func TestOutputLimitOncePerRequest(t *testing.T) {
	guard := NewSameCauseGuard()
	attempt := func(client, limit int64, continued bool) outputLimitRun {
		model, defaults := plainOfficialModel(limit, continued)
		request := longRequest(model.ID, false)
		request.MinOutputTokens, request.Config.MaxOutputTokens = 60000, &client
		return outputLimitGenerate(t, request, model, defaults, "", guard)
	}
	for index, want := range []struct {
		client, limit, raised int64
		infos, notes          int
		// capped 为普通请求按官网分段时封顶到的总上限（模型有能力码 91）
		capped int64
	}{
		{client: 40000, limit: 32768, infos: 1}, {client: 40000, limit: 32768}, {client: 40000, limit: 8192, infos: 1},
		{client: 1000, limit: 8192, raised: 8192, notes: 1}, {client: 1000, limit: 8192, raised: 8192}, {client: 1000, limit: 32768, raised: 32768, notes: 1},
		{client: 100000, limit: 32768, capped: 65536, infos: 1}, {client: 100000, limit: 65536, capped: 65536}, {client: 100000, limit: 70000, capped: 70000, infos: 1},
	} {
		run := attempt(want.client, want.limit, want.capped > 0)
		if len(run.adjusted) != 1 || run.adjusted[0] != want.raised+want.capped || len(run.infos) != want.infos || len(run.notes) != want.notes {
			t.Fatalf("第 %d 次：%+v，期望 %+v", index+1, run, want)
		}
	}
}

// TestOutputLimitResume 救援换号后在新账号上接着写的尝试总上限照续写状态，不再报告：访问日志保留第一次尝试报告的值（新账号的模型上限不同也一样）
func TestOutputLimitResume(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(usageTextFrame("第一段，", 100, 4)), regenStream(resumeQuotaTrailer, usageTextFrame("第二段，", 200, 4)),
		longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 300, 5, 305)),
	}}
	client := resumeClient(t, upstream, model, defaults)
	smaller := defaults
	smaller.MaxOutputTokens = defaults.MaxOutputTokens / 2
	client.catalogs[resumeAccountB] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: smaller}}}
	var raised []int64
	ctx := ContextWithAdjustedOutputObserver(context.Background(), func(value int64) { raised = append(raised, value) })
	limit := int64(1)
	request := resumeRequest(model.ID)
	request.MinOutputTokens, request.Config.MaxOutputTokens = 60000, &limit
	events, _, _ := rescueRunRequest(t, client, upstream, ctx, request)
	state := resumableFrom(t, events).State
	if want := []int64{defaults.MaxOutputTokens}; !slices.Equal(raised, want) {
		t.Fatalf("第一次尝试报告 %v，期望 %v", raised, want)
	}
	request.AccountID, request.Resume = resumeAccountB, state
	events, calls, _ := rescueRunRequest(t, client, upstream, ctx, request)
	if got := summarizeLong(events); len(calls) != 3 || len(got.errs) != 0 || len(raised) != 1 {
		t.Fatalf("换号后上游共 %d 次，错误 %v，报告 %v（期望不再报告）", len(calls), got.errs, raised)
	}
}

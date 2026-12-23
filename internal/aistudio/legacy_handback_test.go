package aistudio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// 官网分段（不带前缀的请求，与抗截断关闭的 long-）第二段起失败或写完、而客户端还没收到任何内容时的处理（见 legacy_long.go 的 legacyHandBackRound）：必须调用
// 工具时扣着的内容不交出、不返回的思考也不交出，没有已写内容可留，与只发一段的请求一样重新生成，或把原错误交给生成服务

// handbackCall 为调用 guardFunction 的一帧
const handbackCall = `[[[[[[null,null,null,null,null,null,null,null,null,null,["` + guardFunction + `",[[["task",[null,null,"go"]]]]]]],"model"]]]]`

// handbackModel 为单轮上限 32768、有官网续写能力、支持函数调用的模型
func handbackModel() (Model, GenerationDefaults) {
	model, defaults := plainOfficialModel(32768, true)
	model.Capabilities["function_declarations"] = true
	return model, defaults
}

// handbackRequest 返回最大输出 60000（long- 为总上限 60000）、必须调用 guardFunction 的请求；long 为抗截断关闭的 long-
func handbackRequest(t *testing.T, model string, long bool, change func(*GenerateRequest)) GenerateRequest {
	t.Helper()
	request := longRequest(model, long)
	if long {
		request.AntiTruncation, request.LongOutputDefaultTokens = legacyOptions(), 60000
	}
	request.Config.MaxOutputTokens, request.Tools = plainOfficialMax(60000), guardTools("required", guardFunction, false)
	if change != nil {
		change(&request)
	}
	prepared, _, err := prepareToolRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

// handbackReset 返回写出 stream 之后连接被重置的响应体
func handbackReset(stream string) io.ReadCloser {
	return io.NopCloser(io.MultiReader(strings.NewReader(stream), errorReader{err: errors.New("read tcp: connection reset by peer")}))
}

type errorReader struct{ err error }

func (reader errorReader) Read([]byte) (int, error) { return 0, reader.err }

// handbackFailures 返回续写失败的各次进度
func handbackFailures(progress []ContinuationProgress) []ContinuationProgress {
	var failed []ContinuationProgress
	for _, item := range progress {
		if item.Stage == ContinuationFailed {
			failed = append(failed, item)
		}
	}
	return failed
}

// TestLegacyHandBackRequiredTool 必须调用工具的请求，第一段（扣着的正文）写满之后第二段的各种结局。plain 为不带前缀的请求，legacy 为抗截断关闭的 long-：
// 第二段以错误结束时两者相同（断流与流尾 5xx 同账号重新生成，发送失败与流尾 4xx 交回原错误，不变成“没有调用要求的工具”）；第二段写完、违约或命中停止
// 序列时，不带前缀的请求与只发一段时一样重新生成，long- 照旧按违约结束
func TestLegacyHandBackRequiredTool(t *testing.T) {
	first := longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 10, 32768, 32778))
	half, stop := longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)
	called, silent := longStream(half, handbackCall, stop), longStream(half, stop)
	wrong := longStream(half, longToolFrame("Kei_Search"), stop)
	again := longStream(longTextFrame("重来", false), handbackCall, stop)
	quota := &RPCError{StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	busy := &RPCError{StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "The model is overloaded."}
	tooLong := &RPCError{StatusCode: http.StatusBadRequest, Code: 3, Message: "The input token count exceeds the maximum number of tokens allowed 131072"}
	// outcome 为一次请求的结局：上游次数、重新生成次数、交出的正文；status 为交回的上游错误（0 为没有），contract 为按工具约束违约结束
	type outcome struct {
		calls, used int
		text        string
		status      int
		contract    bool
	}
	regenerated := outcome{calls: 3, used: 1, text: "重来"}
	missing := outcome{calls: 2, contract: true}
	for _, test := range []struct {
		name    string
		streams []string
		errs    map[int]error
		reset   bool
		change  func(*GenerateRequest)
		// failed 为报告的第 2 轮失败所在的阶段（“发送”“输出”，空为不报告失败）
		failed        string
		plain, legacy outcome
	}{
		{name: "第二段调用", streams: []string{first, called}, plain: outcome{calls: 2, text: "第一段第二段"}, legacy: outcome{calls: 2, text: "第一段第二段"}},
		{name: "第二段发送 429", streams: []string{first, "", again}, errs: map[int]error{1: quota}, failed: "发送",
			plain: outcome{calls: 2, status: 429}, legacy: outcome{calls: 2, status: 429}},
		{name: "第二段发送 503", streams: []string{first, "", again}, errs: map[int]error{1: busy}, failed: "发送",
			plain: outcome{calls: 2, status: 503}, legacy: outcome{calls: 2, status: 503}},
		{name: "第二段流尾 429", streams: []string{first, regenStream(`[8,"quota"]`, half), again}, failed: "输出",
			plain: outcome{calls: 2, status: 429}, legacy: outcome{calls: 2, status: 429}},
		{name: "第二段流尾 500", streams: []string{first, regenStream(`[13,"internal error"]`, half), again}, failed: "输出",
			plain: regenerated, legacy: regenerated},
		{name: "第二段断流", streams: []string{first, `[[` + half + `,`, again}, failed: "输出", plain: regenerated, legacy: regenerated},
		{name: "第二段连接重置", streams: []string{first, "", again}, reset: true, failed: "输出", plain: regenerated, legacy: regenerated},
		{name: "第二段没调用就写完", streams: []string{first, silent, again}, plain: regenerated, legacy: missing},
		{name: "第二段调用了没选的函数", streams: []string{first, wrong, again}, plain: regenerated, legacy: missing},
		{name: "第二段命中停止序列", streams: []string{first, silent, again}, change: func(request *GenerateRequest) { request.Config.StopSequences = []string{"二段"} },
			plain: regenerated, legacy: missing},
		{name: "重新生成之后第一段就没调用，再重新生成", streams: []string{first, `[[` + half + `,`, silent, first, again},
			failed: "输出", plain: outcome{calls: 5, used: 2, text: "第一段重来"}, legacy: outcome{calls: 5, used: 2, text: "第一段重来"}},
		{name: "每次都写两段不调用", streams: []string{first, silent, first, silent, first, silent}, plain: outcome{calls: 6, used: 2, contract: true}, legacy: missing},
		{name: "续写后的输入超限照旧按写完处理", streams: []string{first, "", again}, errs: map[int]error{1: tooLong}, failed: "发送",
			plain: missing, legacy: missing},
	} {
		for _, long := range []bool{false, true} {
			name, want := "普通请求", test.plain
			if long {
				name, want = "抗截断关闭的 long-", test.legacy
			}
			t.Run(test.name+"/"+name, func(t *testing.T) {
				model, defaults := handbackModel()
				upstream := &longUpstream{literal: true, streams: test.streams, errs: test.errs}
				if test.reset {
					upstream.bodies = map[int]io.ReadCloser{1: handbackReset(`[[` + half + `,`)}
				}
				notes := &noteRecorder{}
				ctx, budget := regenerationTestBudget(notes.context(context.Background()))
				summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, handbackRequest(t, model.ID, long, test.change))
				if len(calls) != want.calls || int(budget.Used()) != want.used || summary.text != want.text {
					t.Fatalf("上游 %d 次，重新生成 %d 次，%+v，期望 %+v；说明 %q", len(calls), budget.Used(), summary, want, notes.notes)
				}
				var rpc *RPCError
				var violation *ToolContractError
				switch {
				case want.status != 0:
					if len(summary.errs) != 1 || !errors.As(summary.errs[0], &rpc) || rpc.StatusCode != want.status {
						t.Fatalf("错误 = %v，期望原样交回 %d", summary.errs, want.status)
					}
				case want.contract:
					if len(summary.errs) != 1 || !errors.As(summary.errs[0], &violation) || violation.Attempts != want.used+1 {
						t.Fatalf("错误 = %v，期望共 %d 次之后按违约结束", summary.errs, want.used+1)
					}
				case len(summary.errs) != 0 || summary.tools != 1 || len(summary.finishes) != 1 || len(summary.usages) != 1:
					t.Fatalf("%+v，期望以一个调用正常结束", summary)
				}
				if want.contract && want.used == 0 && notes.count("工具约束未满足，续写已发第二轮，不重新生成") != 1 {
					t.Fatalf("应写明不重新生成的原因: %q", notes.notes)
				}
				failures := handbackFailures(progress)
				if (test.failed != "") != (len(failures) == 1) {
					t.Fatalf("第 2 轮失败的进度 = %+v", failures)
				}
				if test.failed == "" {
					return
				}
				// 交回的错误只写日志，账号状态由生成服务处理一次；按写完处理的照旧由续写进度处理
				handed := !InputTokenLimitError(failures[0].Err)
				if failures[0].Round != 2 || failures[0].Sending != (test.failed == "发送") || failures[0].LogOnly != handed ||
					strings.Contains(failures[0].Stop, "客户端还没收到任何内容，整个请求按失败处理") != handed {
					t.Fatalf("第 2 轮失败的进度 = %+v，期望只写日志 %v", failures[0], handed)
				}
			})
		}
	}
}

// TestLegacyHandBackInterrupted 必须调用工具、本服务结束第二段（ContinuationProgress.Interrupt）时照旧按 max_tokens 结束、由工具约束按违约交出，不当成断流在同账号
// 重发、绕过期限
func TestLegacyHandBackInterrupted(t *testing.T) {
	model, defaults := handbackModel()
	upstream := &longUpstream{literal: true, streams: []string{
		longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 10, 32768, 32778)), longStream(handbackCall, longFinishFrame(1, "", 10, 5, 15)),
	}}
	ctx, budget := regenerationTestBudget(context.Background())
	var failures []ContinuationProgress
	events := runLongEvents(t, longClient(t, upstream, model, defaults), ctx, handbackRequest(t, model.ID, false, nil), func(item ContinuationProgress) {
		if item.Interrupt != nil {
			item.Interrupt(errors.New("测试结束这一轮"))
		}
		failures = append(failures, handbackFailures([]ContinuationProgress{item})...)
	})
	var violation *ToolContractError
	if summary := summarizeLong(events); len(upstream.snapshot()) != 1 || budget.Used() != 0 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &violation) {
		t.Fatalf("上游 %d 次，重新生成 %d 次，%+v", len(upstream.snapshot()), budget.Used(), summary)
	}
	if len(failures) != 1 || failures[0].LogOnly || !strings.Contains(failures[0].Stop, "被本服务结束（测试结束这一轮）") {
		t.Fatalf("进度 = %+v", failures)
	}
}

// TestLegacyHandBackHiddenThinking 客户端不要思考（HideThinking）、前几段只有思考：什么都没交出，第二段发送 429 时交回原错误，断流或以函数调用格式错误结束时重新
// 生成；第二段正常写完时照常交出。自动打开内置工具的观察器扣着的思考随后会放出，不算没收到内容：第二段失败时照旧交出思考、按 max_tokens 结束
func TestLegacyHandBackHiddenThinking(t *testing.T) {
	first := longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 10, 0, 32778, 32768))
	answer := longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))
	quota := &RPCError{StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	for _, test := range []struct {
		name    string
		streams []string
		errs    map[int]error
		calls   int
		used    int
		text    string
	}{
		{name: "第二段正常写完", streams: []string{first, answer}, calls: 2, text: "正文"},
		{name: "第二段发送 429", streams: []string{first}, errs: map[int]error{1: quota}, calls: 2},
		{name: "第二段断流", streams: []string{first, `[[` + longTextFrame("再想", true) + `,`, answer}, calls: 3, used: 1, text: "正文"},
		{name: "第二段函数调用格式错误", streams: []string{first, longStream(`[[[null,10,null,"Malformed function call"]],null,[5,0,5]]`), answer},
			calls: 3, used: 1, text: "正文"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := plainOfficialModel(32768, true)
			upstream := &longUpstream{literal: true, streams: test.streams, errs: test.errs}
			request := longRequest(model.ID, false)
			request.Config.MaxOutputTokens, request.Config.HideThinking = plainOfficialMax(60000), true
			ctx, budget := regenerationTestBudget(context.Background())
			summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			var rpc *RPCError
			failed := len(summary.errs) == 1 && errors.As(summary.errs[0], &rpc) && rpc.StatusCode == http.StatusTooManyRequests
			if len(calls) != test.calls || int(budget.Used()) != test.used || summary.text != test.text || summary.reasoning != "" || failed != (test.text == "") {
				t.Fatalf("上游 %d 次，重新生成 %d 次，%+v", len(calls), budget.Used(), summary)
			}
		})
	}
	t.Run("观察器扣着的思考", func(t *testing.T) {
		setup := autoOfficialSetup()
		setup.prepare = func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{
				0: longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 100, 0, 32868, 32768)),
				1: regenStream(`[8,"quota"]`, longTextFrame("再想", true)),
			}
		}
		request := autoToolRequest(setup.model.ID, "写一篇长文")
		request.Config.MaxOutputTokens = plainOfficialMax(60000)
		got := autoFallbackRun2(t, request, setup, parityRound{}, parityRound{}, autoAnswer("想", "答"))
		if summary := summarizeLong(got.events); got.err != nil || len(got.calls) != 2 || got.budget.Used() != 0 || summary.reasoning != "想一想再想" ||
			len(summary.errs) != 0 || !slices.Equal(summary.finishes, []string{"max_tokens"}) {
			t.Fatalf("错误 %v，上游 %d 次，重新生成 %d 次，事件 %s", got.err, len(got.calls), got.budget.Used(), autoEventDigest(got.events))
		}
	})
}

// TestLegacyHandBackPrefillKept 历史以模型消息结尾、原样以模型轮发送（原生续写）的请求：第一段已被上游接受，第二段流尾的 400 不是上游拒绝原生续写，照原样交回，
// 不改成补用户消息重发，也不记进拒绝记忆
func TestLegacyHandBackPrefillKept(t *testing.T) {
	model, defaults := handbackModel()
	first := longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 10, 32768, 32778))
	rejected := regenStream(`[3,"Requests ending with a model turn are not supported"]`, longTextFrame("第二段", false))
	upstream := &longUpstream{literal: true, streams: []string{first, rejected, longStream(handbackCall, longFinishFrame(1, "", 10, 5, 15))}}
	request := handbackRequest(t, model.ID, false, func(request *GenerateRequest) {
		request.PrefillTail = true
		request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: "前面写了一半"}}})
	})
	ctx, budget := regenerationTestBudget(context.Background())
	summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	var rpc *RPCError
	if len(calls) != 2 || budget.Used() != 0 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &rpc) || rpc.StatusCode != http.StatusBadRequest {
		t.Fatalf("上游 %d 次，重新生成 %d 次，%+v", len(calls), budget.Used(), summary)
	}
	if prefillRecentlyRejected(ChannelPlayground, model.ID, time.Now()) {
		t.Fatal("不应记成上游拒绝原生续写")
	}
}

// TestLegacyOfficialGroundingRounds 按官网续写编码的各轮，搜索来源与引用事件带轮次（协议层的非流式累积按轮次合并）；不带前缀的请求与抗截断关闭的 long- 相同
func TestLegacyOfficialGroundingRounds(t *testing.T) {
	for _, long := range []bool{false, true} {
		model, defaults := plainOfficialModel(32768, true)
		upstream := &longUpstream{literal: true, streams: []string{
			longStream(longTextFrame("第一段", false), longGroundingFrame(0, 3), longFinishFrame(22, "tok-1", 10, 32768, 32778)),
			longStream(longTextFrame("第二段", false), longGroundingFrame(0, 3), longFinishFrame(1, "", 10, 5, 15)),
		}}
		request := longRequest(model.ID, long)
		request.Config.MaxOutputTokens = plainOfficialMax(60000)
		if long {
			request.AntiTruncation, request.LongOutputDefaultTokens = legacyOptions(), 60000
		}
		var rounds []int
		for _, event := range runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, nil) {
			if event.Kind == EventGrounding || event.Kind == EventCitation {
				rounds = append(rounds, event.Round)
			} else if event.Round != 0 {
				t.Fatalf("%s 事件不应带轮次: %+v", event.Kind, event)
			}
		}
		if !slices.Equal(rounds, []int{0, 1}) {
			t.Fatalf("long-=%v：来源事件的轮次 = %v，期望 0、1", long, rounds)
		}
	}
}

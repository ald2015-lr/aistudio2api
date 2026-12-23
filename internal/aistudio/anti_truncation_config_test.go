package aistudio

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// 抗截断参数按配置生效（docs/anti-truncation.md 3.2.3、3.4 护栏第 1 条，第 5 节第 8 步）：ANTI_TRUNCATION_MAX_ROUNDS 为 0 时不发救援轮，但交出前的
// “空回复”“只有思考”重新生成、救不回时保留内容并附 provider_finish_reason、完成帧之后流尾报错按完成照做；为 8 时最多 8 轮（延长轮不算）。
// 抗截断关闭的 long- 请求与第 2 步之前的对照见 legacy_long_test.go

// maxRoundsRequest 为救援轮数配成 rounds 的“只救援”long- 请求
func maxRoundsRequest(model string, rounds int) GenerateRequest {
	request := rescueRequest(model)
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: rounds}
	return request
}

// TestRescueMaxRoundsZero ANTI_TRUNCATION_MAX_ROUNDS=0：第一轮正文后断流不发救援轮（上游只收到 1 次），交出已写内容、按 max_tokens 加
// provider_finish_reason=interrupted 结束；交出前只有思考（隐藏思维链）照样同账号重新生成（思考降到最低，不占救援轮数）；空回复照样换随机后缀重新生成；
// 完成帧 stop 之后流尾报错按完成（stop，挂 CompletedTrailer），不按断流
func TestRescueMaxRoundsZero(t *testing.T) {
	model, defaults := rescueModel()
	t.Run("断流不发救援轮", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("第一轮写到一半，", false)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), maxRoundsRequest(model.ID, 0))
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 1 || summary.text != "第一轮写到一半，" || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
			finish.ProviderReason != ProviderReasonInterrupted {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
		}
		if result := rescueResult(progress); result.Stop != "救援轮数已用完（0）" || result.Rescues != 0 || result.Result != "partial" {
			t.Fatalf("结果 = %+v", result)
		}
	})
	t.Run("只有思考照样重新生成", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("想了很久", true), longFinishFrame(2, "", 10, 0, 410, 400)),
			longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		ctx, budget := regenerationTestBudget(context.Background())
		request := maxRoundsRequest(model.ID, 0)
		request.Config.HideThinking = true
		request.Config.ReasoningEffort = "high"
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
		if summary := summarizeLong(events); len(calls) != 2 || summary.text != "正文" || summary.finishes[0] != "stop" || budget.Used() != 1 ||
			calls[1].request.Config.ReasoningEffort != "minimal" {
			t.Fatalf("调用=%d 汇总=%+v 重新生成=%d", len(calls), summary, budget.Used())
		}
	})
	t.Run("空回复照样重新生成", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longFinishFrame(1, "", 10, 0, 10)),
			longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), maxRoundsRequest(model.ID, 0))
		if summary := summarizeLong(events); len(calls) != 2 || summary.text != "正文" || summary.finishes[0] != "stop" {
			t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
		}
	})
	t.Run("完成帧后误报按完成", func(t *testing.T) {
		stream := regenStream(`[13,"internal error"]`, longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15))
		upstream := &longUpstream{streams: []string{stream, stream}}
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), maxRoundsRequest(model.ID, 0))
		finish := rescueFinish(events)
		var completed *CompletedTrailerError
		if summary := summarizeLong(events); len(calls) != 1 || len(summary.errs) != 0 || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
			!errors.As(finish.CompletedTrailer, &completed) {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
		}
	})
	t.Run("不加结束标记，完整回复照上游结束", func(t *testing.T) {
		// 上游照原样返回（literal：不按规则补标记）。轮数为 0 时缺标记的核对轮发不出，不加标记（写一行原因），以完成帧 stop 结束的回复照上游 stop 结束，
		// 不按“救援轮数已用完”标成没写完；非流式按配置返回错误时同样不当作救不回
		for _, failure := range []bool{false, true} {
			upstream := &longUpstream{literal: true, streams: []string{longStream(longTextFrame("一轮写完。", false), longFinishFrame(1, "", 10, 5, 15)), "不应再发"}}
			request := maxRoundsRequest(model.ID, 0)
			request.AntiTruncation.FailureError = failure
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != 1 || summary.text != "一轮写完。" || len(summary.errs) != 0 || finish.FinishReason != "stop" || finish.ProviderReason != "" {
				t.Fatalf("failure=%v：调用=%d 汇总=%+v 结束=%+v", failure, len(observation.calls), summary, finish)
			}
			if strings.Contains(fmt.Sprint(observation.calls[0].body), "Completion marker:") || observation.calls[0].request.endMarker {
				t.Fatalf("failure=%v：轮数为 0 时不应加结束标记规则", failure)
			}
			if lines := observation.infos.matching(endMarkerSkippedInfo + endMarkerNoRoundsSkip); len(lines) != 1 ||
				len(observation.infos.matching("已加结束标记")) != 0 {
				t.Fatalf("failure=%v：应写一行不加标记的原因: %v", failure, observation.allLogs())
			}
			if result := rescueResult(observation.progress); result.Result != "" || result.Recovery != "" {
				t.Fatalf("failure=%v：结果 = %+v", failure, result)
			}
		}
		// 对照：轮数为 1 时照常加标记，缺标记发一轮核对
		upstream := &longUpstream{literal: true, streams: []string{
			longStream(longTextFrame("一轮写完。", false), longFinishFrame(1, "", 10, 5, 15)),
			longStream(longTextFrame("[[END]]", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), maxRoundsRequest(model.ID, 1))
		if len(observation.calls) != 2 || !strings.Contains(fmt.Sprint(observation.calls[0].body), "Completion marker:") ||
			rescueFinish(observation.events).FinishReason != "stop" {
			t.Fatalf("轮数为 1：调用=%d 结束=%+v", len(observation.calls), rescueFinish(observation.events))
		}
	})
	t.Run("关了包裹的 full- 也不加标记", func(t *testing.T) {
		// FULL_OUTPUT_WRAP=false 与 ANTI_TRUNCATION_MAX_ROUNDS=0 同时设置：full- 不包裹，核对轮发不出、也不加结束标记（请求体没有标记规则），
		// 两行原因都写；完成帧 stop 的回复照上游结束。这是“FULL_OUTPUT_WRAP=false 时 full- 一律用结束标记”在 0 轮时的例外（见 endMarkerSkipReason）；
		// 若所有者要求 0 轮时仍加标记，回退 endMarkerSkipReason 的 noRescueRounds 一条时这一例随之改
		wrapped, wrapDefaults := wrapModel()
		upstream := &longUpstream{literal: true, streams: []string{longStream(longTextFrame("一轮写完。", false), wrapStop), "不应再发"}}
		request := wrapRequest(wrapped.ID)
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0, WrapDisabled: true}
		observation := observeWrap(t, longClient(t, upstream, wrapped, wrapDefaults), upstream, context.Background(), request)
		summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
		if len(observation.calls) != 1 || summary.text != "一轮写完。" || len(summary.errs) != 0 || finish.FinishReason != "stop" || finish.ProviderReason != "" {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(observation.calls), summary, finish)
		}
		sent := observation.calls[0]
		if hasFinal(sent.request) || sent.request.wrap != nil || sent.request.endMarker || strings.Contains(fmt.Sprint(sent.body), "Completion marker:") ||
			strings.Contains(fmt.Sprint(sent.body), endMarkerText) {
			t.Fatalf("不应包裹、不应加结束标记规则: %s", fmt.Sprint(sent.body))
		}
		if got := observation.infos.matching(wrapSkippedInfo); len(got) != 1 || got[0] != wrapSkippedInfo+"FULL_OUTPUT_WRAP 已关闭" {
			t.Fatalf("应写一行不包裹的原因: %v", observation.allLogs())
		}
		if got := observation.infos.matching(endMarkerSkippedInfo); len(got) != 1 || got[0] != endMarkerSkippedInfo+endMarkerNoRoundsSkip ||
			len(observation.infos.matching("已加结束标记")) != 0 {
			t.Fatalf("应写一行不加标记的原因: %v", observation.allLogs())
		}
		// 对照：轮数为 1 时关了包裹照常加标记
		upstream = &longUpstream{literal: true, streams: []string{
			longStream(longTextFrame("一轮写完。", false), wrapStop),
			longStream(longTextFrame("[[END]]", false), wrapStop),
		}}
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 1, WrapDisabled: true}
		observation = observeWrap(t, longClient(t, upstream, wrapped, wrapDefaults), upstream, context.Background(), request)
		if len(observation.calls) == 0 || !observation.calls[0].request.endMarker || !strings.Contains(fmt.Sprint(observation.calls[0].body), "Completion marker:") {
			t.Fatalf("轮数为 1：关了包裹应加结束标记: 调用=%d", len(observation.calls))
		}
	})
	t.Run("包裹轮不核对", func(t *testing.T) {
		// full- 包裹：绕过（只写文字）与 more 未表态时核对轮发不出，按 stop 结束（与核对过后的口径相同）；非流式按配置返回错误时同样不当作救不回。
		// 发一段就停（1 个有效 final 且 more=true，模型自己说没写完）照样按救不回结束
		wrapped, wrapDefaults := wrapModel()
		undecided := longStream(wrapFrame(wrapCallPart("final", wrapArgs(wrapContentField("一。")), "")), wrapStop)
		for _, test := range []struct {
			name, stream, text, finish, provider string
			failure                              bool
		}{
			{name: "绕过", stream: longStream(longTextFrame("直接写的文字。", false), wrapStop), text: "直接写的文字。", finish: "stop"},
			{name: "绕过、error", stream: longStream(longTextFrame("直接写的文字。", false), wrapStop), text: "直接写的文字。", finish: "stop", failure: true},
			{name: "未表态", stream: undecided, text: "一。", finish: "stop"},
			{name: "发一段就停", stream: longStream(wrapFinalFrame("一段。", true), wrapStop), text: "一段。", finish: "max_tokens",
				provider: ProviderReasonInterrupted},
		} {
			t.Run(test.name, func(t *testing.T) {
				upstream := &longUpstream{streams: []string{test.stream, "不应再发"}}
				request := wrapRequest(wrapped.ID)
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0, FailureError: test.failure}
				observation := observeWrap(t, longClient(t, upstream, wrapped, wrapDefaults), upstream, context.Background(), request)
				summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
				if len(observation.calls) != 1 || summary.text != test.text || len(summary.errs) != 0 || finish.FinishReason != test.finish ||
					finish.ProviderReason != test.provider {
					t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(observation.calls), summary, finish)
				}
				if result := rescueResult(observation.progress); test.finish == "stop" && result.Stop != wrapNoRoundsCheckStop {
					t.Fatalf("结果 = %+v", result)
				}
			})
		}
	})
	t.Run("延长轮不算", func(t *testing.T) {
		// 单轮上限 100、总上限 356：写到单轮上限照样发延长轮（不占救援轮数），之后断流不发救援轮
		plain, plainDefaults := longPlainModel("plain-zero")
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("第一轮。", false), longFinishFrame(2, "", 10, 100, 110)),
			longStream(longTextFrame("第二轮写到一半，", false)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		request := longRequest(plain.ID, true)
		request.LongOutputDefaultTokens = 356
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0}
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, plain, plainDefaults), upstream, context.Background(), request)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 2 || summary.text != "第一轮。第二轮写到一半，" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
		}
	})
}

// TestRescueMaxRoundsEight ANTI_TRUNCATION_MAX_ROUNDS=8：每轮都断（两类断流交替、每轮新增足够的正文，不触发同因与同一位置护栏）时最多发 8 轮救援
// （上游共收到 9 次），之后按 max_tokens 加 provider_finish_reason 结束；配置之外的大值按 8 封顶
func TestRescueMaxRoundsEight(t *testing.T) {
	model, defaults := rescueModel()
	segment := func(index int) string { return strings.Repeat(fmt.Sprintf("第%d段正文", index), 6) }
	for _, rounds := range []int{8, 20} {
		var streams []string
		for index := range 9 {
			if index%2 == 0 {
				streams = append(streams, longStream(longTextFrame(segment(index), false)))
			} else {
				streams = append(streams, regenStream(`[13,"internal error"]`, longTextFrame(segment(index), false)))
			}
		}
		streams = append(streams, longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)))
		upstream := &longUpstream{streams: streams}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), maxRoundsRequest(model.ID, rounds))
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 9 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || !strings.HasSuffix(summary.text, segment(8)) {
			t.Fatalf("轮数 %d：调用=%d 结束=%+v", rounds, len(calls), finish)
		}
		if result := rescueResult(progress); result.Stop != "救援轮数已用完（8）" || result.Rescues != 8 || result.Result != "partial" {
			t.Fatalf("轮数 %d：结果 = %+v", rounds, result)
		}
	}
}

// TestLegacyLongNoAntiTruncation 抗截断关闭的 long- 请求与普通请求一样（第 2 步之前的规则）：不加结束标记（系统指令没有标记规则）、第一轮正文后
// 断流不发救援轮、按错误交回（与同样的普通请求相同）；完成帧 stop 之后流尾报错不按完成、空回复不重新生成；第二轮起失败按 max_tokens 结束、
// 不附 provider_finish_reason；没有抗截断的最终结果进度
func TestLegacyLongNoAntiTruncation(t *testing.T) {
	model, defaults := longPlainModel("legacy-plain")
	legacy := func() GenerateRequest {
		request := legacyRequest(model.ID, true)
		request.LongOutputDefaultTokens = 356
		return request
	}
	plain := func() GenerateRequest { return legacyRequest(model.ID, false) }
	run := func(t *testing.T, ctx context.Context, request GenerateRequest, streams ...string) (longSummary, []longCall, []ContinuationProgress) {
		t.Helper()
		upstream := &longUpstream{streams: streams}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
		return summarizeLong(events), calls, progress
	}
	t.Run("不加结束标记", func(t *testing.T) {
		summary, calls, progress := run(t, context.Background(), legacy(), longStream(longTextFrame("一轮写完。", false), longFinishFrame(1, "", 10, 5, 15)))
		if len(calls) != 1 || summary.text != "一轮写完。" || summary.finishes[0] != "stop" || rescueResult(progress).Stage != 0 {
			t.Fatalf("调用=%d 汇总=%+v 进度=%+v", len(calls), summary, progress)
		}
		if body := fmt.Sprint(calls[0].body); strings.Contains(body, "Completion marker:") || strings.Contains(body, endMarkerText) {
			t.Fatalf("不应加结束标记规则: %s", body)
		}
	})
	broken := longStream(longTextFrame("第一轮写到一半，", false))
	for _, test := range []struct {
		name    string
		ctx     func() context.Context
		streams []string
	}{
		{name: "第一轮断流", ctx: context.Background, streams: []string{broken, broken}},
		{name: "完成帧后流尾报错", ctx: context.Background, streams: []string{
			regenStream(`[13,"internal error"]`, longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15)),
			longStream(longTextFrame("重发的回答。", false), longFinishFrame(1, "", 10, 5, 15)),
		}},
		{name: "空回复", ctx: func() context.Context { return variantContext(context.Background()) }, streams: []string{
			longStream(longFinishFrame(1, "", 10, 0, 10)), longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, gotCalls, progress := run(t, test.ctx(), legacy(), test.streams...)
			want, wantCalls, _ := run(t, test.ctx(), plain(), test.streams...)
			if len(gotCalls) != len(wantCalls) || got.text != want.text || len(got.errs) != len(want.errs) || fmt.Sprint(got.finishes) != fmt.Sprint(want.finishes) {
				t.Fatalf("应与普通请求相同：long- 调用=%d %+v，普通请求调用=%d %+v", len(gotCalls), got, len(wantCalls), want)
			}
			if rescueResult(progress).Stage != 0 {
				t.Fatalf("不应有抗截断的最终结果: %+v", progress)
			}
		})
	}
	t.Run("第二轮起失败不附真实原因", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("第一轮。", false), longFinishFrame(2, "", 10, 100, 110)),
			longStream(longTextFrame("第二轮写到一半，", false)),
		}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), legacy())
		finish := rescueFinish(events)
		if len(calls) != 2 || summarizeLong(events).text != "第一轮。第二轮写到一半，" || finish.FinishReason != "max_tokens" || finish.ProviderReason != "" ||
			finish.ContinuationErr == nil || rescueResult(progress).Stage != 0 || len(rescueFailed(progress)) != 1 {
			t.Fatalf("调用=%d 结束=%+v 进度=%+v", len(calls), finish, progress)
		}
		if body := fmt.Sprint(calls[1].body); !strings.Contains(body, PrefillContinuationPrompt) || strings.Contains(body, "cut off before it was finished") {
			t.Fatalf("第二轮应补 PrefillContinuationPrompt（第 2 步之前的写法）: %s", body)
		}
	})
	t.Run("救援换号不生效", func(t *testing.T) {
		request := legacy()
		request.ResumeSwitch = true
		if resumeSwitchAllowed(request) || endMarkerWanted(request) {
			t.Fatal("抗截断关闭的 long- 不应允许救援换号、不应加结束标记")
		}
		if plan, reason := newContinuationPlan(request, defaults, model.ID); plan != nil || reason != "" {
			t.Fatalf("抗截断关闭的 long- 不应建抗截断的续写计划: %+v %q", plan, reason)
		}
	})
}

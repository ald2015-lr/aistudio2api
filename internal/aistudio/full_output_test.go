package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 抗截断第 3 步 at3a（full- 一次性交付，docs/anti-truncation.md 3.7 与第 5 节第 3 步第 2、3 条，含 3a）的 aistudio 测试：假上游按调用顺序返回
// 预先写好的 GenerateContent 流，Generate 扣住内容事件、写完或救不回时一次放出，扣住即算已交出（D），错误出口的三种处理与失败方式

// fullRequest 为“只救援”计划的 full- 请求（总上限 8192 一轮就够）
func fullRequest(model string) GenerateRequest {
	request := rescueRequest(model)
	request.LongOutput, request.FullOutput = false, true
	return request
}

// planlessFullRequest 为模型目录没有单轮上限、建不出续写计划的 full- 请求：按普通请求发送，最大输出为客户端给出的 8192
func planlessFullRequest(model string) GenerateRequest {
	request := fullRequest(model)
	request.Config.MaxOutputTokens = clientMax(8192)
	return request
}

// fullMarkerFrame 为听话的模型在回复末尾写的结束标记（自带响应体的测试要自己补；full- 请求同样加结束标记）
var fullMarkerFrame = longTextFrame("\n"+endMarkerText, false)

// fullObserved 发送请求，返回原始事件、假上游收到的请求与进度（ctx 上可另挂首事件计时等）
func fullObserved(t *testing.T, client *Client, upstream *longUpstream, ctx context.Context, request GenerateRequest) ([]Event, []longCall, []ContinuationProgress) {
	t.Helper()
	return rescueRunRequest(t, client, upstream, ctx, request)
}

// waitFor 轮询 condition 直到为真（最多 5 秒）
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时：%s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestFullOutputHoldsUntilDone 扣住：写完之前不放出任何内容事件（思考与正文都扣住），扣住开始时暂停首事件计时；写完时连同用量与结束事件
// 一次放出、顺序不变，结尾的结束标记照样删掉；放出的内容事件带上游到达时刻（ReceivedAt），用量与结束事件不带
func TestFullOutputHoldsUntilDone(t *testing.T) {
	model, defaults := rescueModel()
	reader, writer := io.Pipe()
	upstream := &longUpstream{streams: []string{""}, bodies: map[int]io.ReadCloser{0: reader}}
	clock := &fakeFirstEventClock{restartOK: true}
	ctx := ContextWithFirstEventClock(context.Background(), clock)
	events, err := longClient(t, upstream, model, defaults).Generate(ctx, fullRequest(model.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "[["+longTextFrame("想一想", true)+","+longTextFrame("第一段，", false)+","); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "扣住开始时暂停首事件计时", func() bool { return clock.pauses.Load() == 1 })
	select {
	case event := <-events:
		t.Fatalf("写完之前不应放出任何事件: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	released := time.Now()
	if _, err := io.WriteString(writer, longTextFrame("第二段。", false)+","+fullMarkerFrame+","+longFinishFrame(1, "", 10, 20, 30)+"]]"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	got := longCollect(t, events)
	if kinds := fmt.Sprint(rescueKinds(got)); kinds != "[reasoning text text usage finish]" {
		t.Fatalf("事件顺序 = %s", kinds)
	}
	summary := summarizeLong(got)
	if summary.text != "第一段，第二段。" || summary.reasoning != "想一想" || summary.finishes[0] != "stop" || rescueFinish(got).ProviderReason != "" {
		t.Fatalf("汇总 = %+v", summary)
	}
	for index, event := range got {
		switch {
		case index < 2 && (event.ReceivedAt.IsZero() || !event.ReceivedAt.Before(released)):
			t.Fatalf("第 %d 个事件的到达时刻应早于放出: %+v", index, event)
		case index == 2 && event.ReceivedAt.Before(released):
			t.Fatalf("第二段正文的到达时刻 = %v，应不早于 %v", event.ReceivedAt, released)
		case index > 2 && !event.ReceivedAt.IsZero():
			t.Fatalf("用量与结束事件不应带到达时刻: %+v", event)
		}
	}
	if calls := upstream.snapshot(); len(calls) != 1 || !calls[0].request.endMarker {
		t.Fatalf("调用=%d，full- 请求应加结束标记（工具包裹做好之前）", len(calls))
	}
}

// TestFullOutputBreakContinues 扣住期间已得到正文后断流（D=是）：由续写接着写（断点续写），不在同账号原样重发、不占重新生成次数；
// 合并后一次放出
func TestFullOutputBreakContinues(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("想一想", true), longTextFrame("第一段，", false)),
		longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 40, 340)),
	}}
	ctx, budget := regenerationTestBudget(context.Background())
	events, calls, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, ctx, fullRequest(model.ID))
	if len(calls) != 2 || budget.Used() != 0 {
		t.Fatalf("调用 %d 次、重新生成 %d 次，期望断点续写 1 轮、不重新生成", len(calls), budget.Used())
	}
	contents := calls[1].request.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || contents[1].Parts[0].Text != "第一段，" || contents[2].Parts[0].Text != markedContinuationPrompt {
		t.Fatalf("第 2 轮历史 = %+v", contents)
	}
	if kinds := fmt.Sprint(rescueKinds(events)); kinds != "[reasoning text text usage finish]" {
		t.Fatalf("事件顺序 = %s", kinds)
	}
	if summary := summarizeLong(events); summary.text != "第一段，接着写完。" || len(summary.usages) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}
	if result := rescueResult(progress); result.Recovery != "recovered:interrupted" || result.Round != 2 {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestFullOutputThoughtOnlyRegenerates 只扣住了思考就断流（D=否）：照现有规则在同账号重发（流中断），扣住缓冲随之清空（被放弃那次的思考
// 不交出），重发那次扣住时再暂停一次首事件计时
func TestFullOutputThoughtOnlyRegenerates(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("被放弃的思考", true)),
		longStream(longTextFrame("重发的思考", true), longTextFrame("正文。", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	clock := &fakeFirstEventClock{restartOK: true}
	ctx, budget := regenerationTestBudget(ContextWithFirstEventClock(context.Background(), clock))
	events, calls, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, ctx, fullRequest(model.ID))
	summary := summarizeLong(events)
	if len(calls) != 2 || budget.Used() != 1 || summary.reasoning != "重发的思考" || summary.text != "正文。" || summary.finishes[0] != "stop" {
		t.Fatalf("调用=%d 重新生成=%d 汇总=%+v", len(calls), budget.Used(), summary)
	}
	if !reflect.DeepEqual(calls[1].request.Contents, calls[0].request.Contents) {
		t.Fatalf("流中断应原样重发: %+v", calls[1].request.Contents)
	}
	if clock.pauses.Load() != 2 || clock.restarts.Load() < 1 {
		t.Fatalf("首事件计时：暂停 %d 次、重新起算 %d 次，期望每次发送扣住时各暂停一次", clock.pauses.Load(), clock.restarts.Load())
	}
}

// TestFullOutputPlanlessBreak 建不出续写计划的 full- 请求（3a）：得到正文后断流，不在同账号原样重发（扣住时局部 delivered 已置真）；
// 失败方式 partial 时按 max_tokens 结束、连同已写内容交出并带真实原因，错误经续写失败进度交给生成服务处理账号状态；error 时扣住的内容丢掉、
// 交出 *AntiTruncationFailedError。不带 full- 的同样请求照旧（交出正文后流内报错）
func TestFullOutputPlanlessBreak(t *testing.T) {
	model, _ := rescueModel()
	defaults := GenerationDefaults{}
	body := func() map[int]io.ReadCloser {
		return map[int]io.ReadCloser{0: &interruptedBody{data: strings.NewReader("[[" + longTextFrame("第一段", false))}}
	}
	upstream := &longUpstream{streams: []string{"", "不应重发"}, bodies: body()}
	events, calls, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), planlessFullRequest(model.ID))
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 1 || calls[0].request.endMarker || summary.text != "第一段" || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
		finish.ProviderReason != ProviderReasonInterrupted || finish.ContinuationErr == nil || len(summary.usages) != 1 {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
	if kinds := fmt.Sprint(rescueKinds(events)); kinds != "[text usage finish]" {
		t.Fatalf("事件顺序 = %s", kinds)
	}
	// 建不出计划时报告一次“本次不自动续写”（原因不为空，生成服务写“仍扣住输出、写完一次性交付”）
	if skipped := progressStages(progress, ContinuationSkipped); len(skipped) != 1 || skipped[0].Stop == "" {
		t.Fatalf("不续写的原因 = %+v", skipped)
	}
	failed := rescueFailed(progress)
	if len(failed) != 1 || failed[0].LogOnly || failed[0].Err == nil || !strings.HasPrefix(failed[0].Stop, "full- 一次性交付：输出中断，按 max_tokens 结束") {
		t.Fatalf("失败进度 = %+v", failed)
	}
	if result := rescueResult(progress); result.Result != "partial" || result.Recovery != "partial:interrupted" || result.Finish != "max_tokens" {
		t.Fatalf("结果 = %+v", result)
	}
	// 失败方式 error：扣住的内容丢掉，交出 *AntiTruncationFailedError（原因 interrupted，包着原错误）；失败进度同样处理账号状态（错误作为首个
	// 事件交给生成服务，生成服务对它不再按首事件错误处理），失败与结果各报告一次
	upstream = &longUpstream{streams: []string{"", "不应重发"}, bodies: body()}
	request := planlessFullRequest(model.ID)
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
	events, calls, progress = fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
	var antiFailed *AntiTruncationFailedError
	if summary := summarizeLong(events); len(calls) != 1 || summary.text != "" || len(summary.finishes) != 0 || len(summary.errs) != 1 ||
		!errors.As(summary.errs[0], &antiFailed) || antiFailed.Reason != ProviderReasonInterrupted || antiFailed.Cause == nil {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
	if failed := rescueFailed(progress); len(failed) != 1 || failed[0].LogOnly {
		t.Fatalf("失败进度 = %+v", failed)
	}
	if results := progressStages(progress, ContinuationResult); len(results) != 1 || results[0].Result != "failed" || results[0].Recovery != "failed:interrupted" {
		t.Fatalf("结果 = %+v", results)
	}
	// 不带 full- 的同样请求：与现在相同（交出正文后流内报错，不重发）
	upstream = &longUpstream{streams: []string{"", "不应重发"}, bodies: body()}
	plain := planlessFullRequest(model.ID)
	plain.FullOutput = false
	events, calls, progress = fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), plain)
	if summary := summarizeLong(events); len(calls) != 1 || summary.text != "第一段" || len(summary.errs) != 1 || len(summary.finishes) != 0 || len(progress) != 0 {
		t.Fatalf("普通请求：调用=%d 汇总=%+v 进度=%+v", len(calls), summary, progress)
	}
}

// progressStages 返回某一阶段的全部进度
func progressStages(progress []ContinuationProgress, stage ContinuationStage) []ContinuationProgress {
	var matched []ContinuationProgress
	for _, item := range progress {
		if item.Stage == stage {
			matched = append(matched, item)
		}
	}
	return matched
}

// TestFullOutputErrorBeforeContent 只扣住了思考（D=否）后流尾 403：照现有方式交出原错误（由 app 层换号、冷却或回 HTTP 错误），
// 失败方式 partial 下也不变成 200 + length；流尾 500 照现有规则同账号重发
func TestFullOutputErrorBeforeContent(t *testing.T) {
	model, defaults := rescueModel()
	thought := longTextFrame("想一想", true)
	stop := longStream(longTextFrame("正文。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, failure := range []bool{false, true} {
		upstream := &longUpstream{streams: []string{regenStream(`[7,"The caller does not have permission"]`, thought), stop}}
		request := fullRequest(model.ID)
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: failure}
		events, calls, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
		summary := summarizeLong(events)
		var rpcErr *RPCError
		var antiFailed *AntiTruncationFailedError
		if len(calls) != 1 || len(summary.finishes) != 0 || summary.reasoning != "" || len(summary.errs) != 1 || !errors.As(summary.errs[0], &rpcErr) ||
			rpcErr.StatusCode != http.StatusForbidden || errors.As(summary.errs[0], &antiFailed) || len(rescueFailed(progress)) != 0 {
			t.Fatalf("失败方式 error=%v：调用=%d 汇总=%+v", failure, len(calls), summary)
		}
	}
	upstream := &longUpstream{streams: []string{regenStream(`[13,"internal error"]`, thought), stop}}
	ctx, budget := regenerationTestBudget(context.Background())
	events, calls, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, ctx, fullRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 2 || budget.Used() != 1 || summary.text != "正文。" || summary.reasoning != "" {
		t.Fatalf("流尾 500：调用=%d 重新生成=%d 汇总=%+v", len(calls), budget.Used(), summary)
	}
}

// TestFullOutputFailureError 失败方式 error（内部参数）对全部 full- 请求生效（客户端要求流式也管）：扣住期间已写出内容后流尾 504 续写 1 轮又 504、403、
// 连续两次 500（同因重复）救不回时丢掉已写内容、交出 *AntiTruncationFailedError；策略提示帧嫌疑不受影响，照样交出已写内容；上游拦截照样断点续写救回。
// long- 的流式请求不受失败方式影响
func TestFullOutputFailureError(t *testing.T) {
	model, defaults := rescueModel()
	text := longTextFrame("第一段", false)
	for _, test := range []struct {
		name    string
		streams []string
		calls   int
	}{
		{name: "流尾 504 两次", streams: []string{
			regenStream(`[4,"Deadline expired before operation could complete."]`, text),
			regenStream(`[4,"Deadline expired before operation could complete."]`, longTextFrame("第二段", false)),
		}, calls: 2},
		{name: "流尾 403", streams: []string{regenStream(`[7,"The caller does not have permission"]`, text)}, calls: 1},
		{name: "连续两次 500", streams: []string{regenStream(`[13,"internal error"]`, text), regenStream(`[13,"internal error"]`, longTextFrame("第二段", false))}, calls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			request := fullRequest(model.ID)
			request.Stream = true
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
			events, calls, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
			summary := summarizeLong(events)
			var antiFailed *AntiTruncationFailedError
			if len(calls) != test.calls || summary.text != "" || len(summary.finishes) != 0 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &antiFailed) {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			// 续写循环已报告过失败与结果：Generate 的错误出口不再报告（各恰好一条）；full- 的失败进度照流内错误处理账号状态（不只写日志）
			if failed := rescueFailed(progress); len(failed) != 1 || failed[0].LogOnly {
				t.Fatalf("失败进度 = %+v", failed)
			}
			if results := progressStages(progress, ContinuationResult); len(results) != 1 || results[0].Result != "failed" {
				t.Fatalf("结果 = %+v", results)
			}
			// long- 的流式请求：失败方式不生效，照样交出已写内容、按 max_tokens 结束
			upstream = &longUpstream{streams: append(test.streams, "不应再发")}
			long := request
			long.LongOutput, long.FullOutput = true, false
			events, _, _ = fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), long)
			if summary := summarizeLong(events); len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" ||
				!strings.HasPrefix(summary.text, "第一段") {
				t.Fatalf("long- 流式：汇总 = %+v", summary)
			}
		})
	}
	// 策略提示帧嫌疑：不受失败方式影响（200 + 已写内容）
	frames := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	{
		upstream := &longUpstream{streams: []string{longStream(append(frames, longFinishFrame(1, "", 10, 5, 15))...)}, literal: true}
		request := fullRequest(model.ID)
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
		events, calls, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 1 || len(summary.errs) != 0 || summary.text != "甲乙丙" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame {
			t.Fatalf("策略提示帧：调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
		}
	}
	// 上游拦截（safety）：失败方式开启时照样断点续写（不按 FailureError 返回错误）
	{
		stop := longStream(longTextFrame("续写段", false), longFinishFrame(1, "", 10, 5, 15))
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("甲乙丙", false), longFinishFrame(3, "", 10, 5, 15)), stop}}
		request := fullRequest(model.ID)
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
		events, calls, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 2 || len(summary.errs) != 0 || summary.text != "甲乙丙续写段" || finish.FinishReason != "stop" {
			t.Fatalf("safety：调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
		}
	}
}

// TestFullOutputBlockedFinish 不包裹的 full- 扣住正文后上游以拦截结束：断点续写（判定表第 16 行改为也救）；
// 扣住的是客户端函数调用时照现有规则（交出函数调用之后被拦截按 stop，原因挂在 TrailingError 上）
func TestFullOutputBlockedFinish(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("续写段", false), longFinishFrame(1, "", 10, 5, 15))
	for _, code := range []int{3, 8} {
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("正文", false), longFinishFrame(code, "", 10, 5, 15)), stop}}
		events, calls, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), fullRequest(model.ID))
		finish := rescueFinish(events)
		if summary := summarizeLong(events); len(calls) != 2 || summary.text != "正文续写段" || finish.FinishReason != "stop" ||
			finish.TrailingError != nil || finish.ProviderReason != "" {
			t.Fatalf("结束原因 %d：调用=%d 汇总=%+v 结束=%+v", code, len(calls), summary, finish)
		}
		if result := rescueResult(progress); result.Result != "recovered" {
			t.Fatalf("结束原因 %d：结果 = %+v", code, result)
		}
	}
	upstream := &longUpstream{streams: []string{longStream(longToolFrame("lookup"), longFinishFrame(3, "", 10, 5, 15))}}
	events, _, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), fullRequest(model.ID))
	if finish := rescueFinish(events); finish.FinishReason != "stop" || finish.TrailingError == nil || summarizeLong(events).tools != 1 {
		t.Fatalf("扣住的函数调用之后被拦截：结束 = %+v", finish)
	}
}

// TestFullOutputStopSequence 命中停止序列：扣住的正文（停止序列之前的部分）先放出，再发结束事件
func TestFullOutputStopSequence(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("前文结束吧之后不应交出", false), longFinishFrame(1, "", 10, 5, 15))}}
	request := fullRequest(model.ID)
	request.Config.StopSequences = []string{"结束吧"}
	events, _, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if summary.text != "前文" || finish.FinishReason != "stop_sequence" || len(summary.errs) != 0 {
		t.Fatalf("汇总=%+v 结束=%+v", summary, finish)
	}
	if kinds := rescueKinds(events); kinds[0] != EventText || kinds[len(kinds)-1] != EventFinish {
		t.Fatalf("事件顺序 = %v", kinds)
	}
}

// TestFullOutputRequiredToolHold 与必须调用工具的扣住叠加时“都放行才放出”：调用出现之后工具约束放行，full- 仍扣住到写完一次放出
// （必须调用时不加结束标记）
func TestFullOutputRequiredToolHold(t *testing.T) {
	model, defaults := rescueModel()
	model.Capabilities["function_declarations"] = true
	reader, writer := io.Pipe()
	upstream := &longUpstream{streams: []string{""}, bodies: map[int]io.ReadCloser{0: reader}}
	request := fullRequest(model.ID)
	request.Tools = guardTools("required", "", false)
	request, contract, err := prepareToolRequest(request)
	if err != nil || contract == nil {
		t.Fatalf("prepareToolRequest: contract=%v err=%v", contract, err)
	}
	clock := &fakeFirstEventClock{restartOK: true}
	events, err := longClient(t, upstream, model, defaults).Generate(ContextWithFirstEventClock(variantContext(context.Background()), clock), request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "[["+longTextFrame("先说明，", false)+","+longToolFrame(guardFunction)+","); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "扣住时暂停首事件计时", func() bool { return clock.pauses.Load() >= 1 })
	select {
	case event := <-events:
		t.Fatalf("工具约束放行之后 full- 仍应扣住: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := io.WriteString(writer, longFinishFrame(1, "", 10, 5, 15)+"]]"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	got := longCollect(t, events)
	if kinds := fmt.Sprint(rescueKinds(got)); kinds != "[text tool_call usage finish]" {
		t.Fatalf("事件顺序 = %s", kinds)
	}
	if calls := upstream.snapshot(); len(calls) != 1 || calls[0].request.endMarker {
		t.Fatalf("调用=%d，必须调用时不加结束标记", len(calls))
	}
}

// TestFullOutputFirstRoundInterruptHeld 扣住期间本服务结束第一轮（生成服务在扣住期间同样调用第一轮登记的结束函数）：已得到正文（D=是）时
// 按判定表断点续写、不丢扣住的内容；只扣住了思考（D=否）时把结束原样交回（*ContinuationInterruptedError），不在同账号重新生成
func TestFullOutputFirstRoundInterruptHeld(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name  string
		first string
		calls int
	}{
		{name: "已得到正文", first: "[[" + longTextFrame("第一段，", false), calls: 2},
		{name: "只扣住了思考", first: "[[" + longTextFrame("想一想", true), calls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			gate := newGateBody(test.first)
			upstream := &longUpstream{streams: []string{"", stop}, bodies: map[int]io.ReadCloser{0: gate}}
			var mu sync.Mutex
			var progress []ContinuationProgress
			ctx, budget := regenerationTestBudget(context.Background())
			ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
				mu.Lock()
				progress = append(progress, item)
				mu.Unlock()
				if item.Stage == ContinuationFirstRound {
					go func() {
						<-gate.drained
						item.Interrupt(&RoundDeadlineError{Stage: RoundDeadlineIdle, Reason: "测试期限"})
					}()
				}
			})
			events, err := longClient(t, upstream, model, defaults).Generate(ctx, fullRequest(model.ID))
			if err != nil {
				t.Fatal(err)
			}
			summary, calls := summarizeLong(longCollect(t, events)), upstream.snapshot()
			if len(calls) != test.calls || budget.Used() != 0 {
				t.Fatalf("调用=%d 重新生成=%d 汇总=%+v", len(calls), budget.Used(), summary)
			}
			var interrupted *ContinuationInterruptedError
			switch test.calls {
			case 2:
				mu.Lock()
				result := rescueResult(progress)
				mu.Unlock()
				if summary.text != "第一段，接着写完。" || summary.finishes[0] != "stop" || result.Recovery != "recovered:idle" {
					t.Fatalf("汇总=%+v 结果=%+v", summary, result)
				}
			default:
				if summary.reasoning != "" || len(summary.errs) != 1 || !errors.As(summary.errs[0], &interrupted) || len(summary.finishes) != 0 {
					t.Fatalf("汇总 = %+v", summary)
				}
			}
		})
	}
}

// TestFullOutputPlanlessInterruptHeld 建不出续写计划的 full- 请求（3a）同样为第一轮登记结束函数：扣住期间本服务结束这一轮时只关掉这次的响应体，
// 不结束整个请求。已得到正文（D=是）时按失败方式收尾（partial 交出已写内容、按 max_tokens 结束并带 interrupted；error 交出
// *AntiTruncationFailedError），只扣住了思考（D=否）时把结束原样交回（*ContinuationInterruptedError），不在同账号重新生成。
// 每种情形登记一次、最终结果报告一次（生成服务据此清除登记）
func TestFullOutputPlanlessInterruptHeld(t *testing.T) {
	model, _ := rescueModel()
	for _, test := range []struct {
		name    string
		first   string
		failure bool
	}{
		{name: "已得到正文/partial", first: "[[" + longTextFrame("第一段，", false)},
		{name: "已得到正文/error", first: "[[" + longTextFrame("第一段，", false), failure: true},
		{name: "只扣住了思考", first: "[[" + longTextFrame("想一想", true)},
	} {
		t.Run(test.name, func(t *testing.T) {
			gate := newGateBody(test.first)
			upstream := &longUpstream{streams: []string{"", "不应重发"}, bodies: map[int]io.ReadCloser{0: gate}}
			var mu sync.Mutex
			var progress []ContinuationProgress
			ctx, budget := regenerationTestBudget(context.Background())
			ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
				mu.Lock()
				progress = append(progress, item)
				mu.Unlock()
				if item.Stage == ContinuationFirstRound {
					go func() {
						<-gate.drained
						item.Interrupt(&RoundDeadlineError{Stage: RoundDeadlineIdle, Reason: "测试期限"})
					}()
				}
			})
			request := planlessFullRequest(model.ID)
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: test.failure}
			events, err := longClient(t, upstream, model, GenerationDefaults{}).Generate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			got := longCollect(t, events)
			summary, calls := summarizeLong(got), upstream.snapshot()
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != 1 || budget.Used() != 0 {
				t.Fatalf("调用=%d 重新生成=%d 汇总=%+v", len(calls), budget.Used(), summary)
			}
			if first := progressStages(progress, ContinuationFirstRound); len(first) != 1 || first[0].Interrupt == nil {
				t.Fatalf("第一轮登记 = %+v", first)
			}
			results := progressStages(progress, ContinuationResult)
			if len(results) != 1 {
				t.Fatalf("最终结果应报告一次（清除登记），得到 %+v", results)
			}
			var interrupted *ContinuationInterruptedError
			var antiFailed *AntiTruncationFailedError
			failed := rescueFailed(progress)
			switch {
			case test.failure:
				if summary.text != "" || len(summary.finishes) != 0 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &antiFailed) ||
					!errors.As(antiFailed.Cause, &interrupted) || results[0].Result != "failed" {
					t.Fatalf("汇总=%+v 结果=%+v", summary, results)
				}
			case strings.Contains(test.name, "正文"):
				finish := rescueFinish(got)
				if summary.text != "第一段，" || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
					finish.ProviderReason != ProviderReasonInterrupted || !errors.As(finish.ContinuationErr, &interrupted) ||
					results[0].Result != "partial" || results[0].Recovery != "partial:idle" {
					t.Fatalf("汇总=%+v 结束=%+v 结果=%+v", summary, finish, results)
				}
				if len(failed) != 1 || failed[0].LogOnly || !strings.HasPrefix(failed[0].Stop, "full- 一次性交付：第 1 轮被本服务结束（测试期限），按 max_tokens 结束") {
					t.Fatalf("失败进度 = %+v", failed)
				}
			default:
				if summary.reasoning != "" || len(summary.errs) != 1 || !errors.As(summary.errs[0], &interrupted) || len(summary.finishes) != 0 ||
					len(failed) != 0 || results[0].Result != "" {
					t.Fatalf("汇总=%+v 失败=%+v 结果=%+v", summary, failed, results)
				}
			}
		})
	}
}

// TestFullOutputPlanlessEndBeforeRelease 建不出续写计划的 full- 请求正常写完时，第一轮登记的结束函数在放出扣住的内容之前清除（报告一次最终结果）：
// 放出之后生成服务已在首事件后，期限到期按原规则结束整个请求，不能再调用这个已作废的结束函数
func TestFullOutputPlanlessEndBeforeRelease(t *testing.T) {
	model, _ := rescueModel()
	reader, writer := io.Pipe()
	upstream := &longUpstream{streams: []string{""}, bodies: map[int]io.ReadCloser{0: reader}}
	var channel atomic.Pointer[<-chan Event]
	var mu sync.Mutex
	var pending []int
	ended := make(chan struct{})
	ctx := ContextWithContinuationObserver(context.Background(), func(item ContinuationProgress) {
		if item.Stage != ContinuationResult {
			return
		}
		buffered := -1
		if events := channel.Load(); events != nil {
			buffered = len(*events)
		}
		mu.Lock()
		pending = append(pending, buffered)
		mu.Unlock()
		close(ended)
	})
	events, err := longClient(t, upstream, model, GenerationDefaults{}).Generate(ctx, planlessFullRequest(model.ID))
	if err != nil {
		t.Fatal(err)
	}
	channel.Store(&events)
	// 记下事件通道之后才让上游写出（解码在这之前不会结束）
	if _, err := io.WriteString(writer, longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("没有报告最终结果（登记没有清除）")
	}
	summary := summarizeLong(longCollect(t, events))
	mu.Lock()
	defer mu.Unlock()
	if summary.text != "写完了。" || len(summary.finishes) != 1 || summary.finishes[0] != "stop" || len(pending) != 1 || pending[0] != 0 {
		t.Fatalf("汇总=%+v 报告最终结果时已放出的事件=%v（期望报告一次、在放出之前）", summary, pending)
	}
}

// TestFullOutputRoundEndReport 只带 full- 的请求第一轮就写完时不报告“这一轮结束”（时间线不多一行）；叠加 long- 时照 long- 报告；
// 计划记下 full
func TestFullOutputRoundEndReport(t *testing.T) {
	model, defaults := longPlainModel("full-plain")
	for _, test := range []struct {
		name       string
		long, full bool
		ends       int
	}{
		{name: "只带 full-", full: true, ends: 0},
		{name: "叠加 long-", long: true, full: true, ends: 1},
		{name: "只带 long-", long: true, ends: 1},
	} {
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))}}
		request := longRequest(model.ID, test.long)
		request.FullOutput = test.full
		request.LongOutputDefaultTokens = 1000
		events, _, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if summary := summarizeLong(events); summary.text != "写完了。" || len(roundEnds(progress)) != test.ends {
			t.Fatalf("%s：汇总=%+v 轮末进度=%+v", test.name, summary, roundEnds(progress))
		}
		plan, _ := newContinuationPlan(request, defaults, model.ID)
		if plan == nil || !plan.extend || plan.full != test.full {
			t.Fatalf("%s：计划 = %+v", test.name, plan)
		}
	}
	if plan, _ := newContinuationPlan(longRequest(model.ID, false), defaults, model.ID); plan != nil {
		t.Fatalf("不带前缀的请求不建计划: %+v", plan)
	}
}

// TestFullOutputRequestFlags 请求标志：full 由调用方经 options 给出；Interactions 入口的 full- 流式请求退回边写边发（按 long- 生成，
// Alias.FullStreamed）时只记 full、不记 long；两个前缀叠加时两个都记
func TestFullOutputRequestFlags(t *testing.T) {
	request := longRequest("m", false)
	request.FullOutput = true
	request.Alias = &RequestAlias{Full: true}
	if flags := RequestFlags(request, RequestFlagOptions{Full: true}); !containsString(flags, "full") || containsString(flags, "long") {
		t.Fatalf("full-：%v", flags)
	}
	request.LongOutput, request.FullOutput = true, false
	request.Alias = &RequestAlias{Full: true, FullStreamed: true}
	if flags := RequestFlags(request, RequestFlagOptions{Full: true}); !containsString(flags, "full") || containsString(flags, "long") {
		t.Fatalf("Interactions 退回边写边发：%v", flags)
	}
	request.FullOutput = true
	request.Alias = &RequestAlias{Long: true, Full: true}
	if flags := RequestFlags(request, RequestFlagOptions{Full: true}); !containsString(flags, "full") || !containsString(flags, "long") {
		t.Fatalf("叠加：%v", flags)
	}
}

// TestFullHoldError 错误出口的三种处理（docs/anti-truncation.md 3.7.1 要注意第 1 条）
func TestFullHoldError(t *testing.T) {
	cause := errors.New("读流出错")
	failed := &AntiTruncationFailedError{Reason: ProviderReasonInterrupted, Cause: cause}
	violation := &ToolContractError{Detail: "函数 \"Kei_Workflow\" 的参数不符合 strict Schema", Function: guardFunction}
	for _, test := range []struct {
		name               string
		err                error
		delivered, failure bool
		exit               fullHoldExit
		same, antiFailed   bool
	}{
		{name: "续写循环已按 error 结束", err: failed, delivered: true, failure: true, exit: fullExitError, same: true},
		{name: "D=否", err: cause, exit: fullExitError, same: true},
		{name: "D=否 error", err: cause, failure: true, exit: fullExitError, same: true},
		{name: "D=是 partial", err: cause, delivered: true, exit: fullExitPartial},
		{name: "D=是 error", err: cause, delivered: true, failure: true, exit: fullExitError, antiFailed: true},
		{name: "工具约束违约 partial", err: violation, delivered: true, exit: fullExitError, same: true},
		{name: "工具约束违约 error", err: violation, delivered: true, failure: true, exit: fullExitError, same: true},
	} {
		exit, err := fullHoldError(test.err, test.delivered, test.failure)
		var anti *AntiTruncationFailedError
		if exit != test.exit || test.same && err != test.err || test.antiFailed && (!errors.As(err, &anti) || !errors.Is(err, cause)) ||
			test.exit == fullExitPartial && err != nil {
			t.Fatalf("%s：exit=%v err=%v", test.name, exit, err)
		}
	}
	var hold *fullHold
	if hold.release(func(Event) error { return errors.New("不应调用") }) != nil || hold.firstEventElapsed(time.Second) != time.Second {
		t.Fatal("nil 扣住缓冲应按不扣住处理")
	}
	hold.reset()
	if newFullHold(GenerateRequest{}) != nil || newFullHold(GenerateRequest{FullOutput: true}) == nil {
		t.Fatal("只在 full- 请求时扣住（第 4 步起经 Playground 与 Build 发送都扣住）")
	}
	for _, event := range []Event{{Kind: EventReasoning, Text: "想"}, {Kind: EventThoughtSignature}, {Kind: EventText}, {Kind: EventToolCall}} {
		if fullHoldDelivers(event) {
			t.Fatalf("不算已交出: %+v", event)
		}
	}
	if !fullHoldDelivers(Event{Kind: EventText, Text: "字"}) || !fullHoldDelivers(Event{Kind: EventToolCall, ToolCall: &FunctionCall{Name: "f"}}) {
		t.Fatal("正文与客户端函数调用算已交出")
	}
}

// TestFullOutputToolContractAfterContent full- 扣住正文或客户端函数调用之后上游违反工具约束（strict Schema 核对不过，*ToolContractError）：
// 违约是本服务自己的结束原因，不算截断（判定表“不算”）。与 long- 一样交出 *ToolContractError，两种失败方式都不改写成 max_tokens（输出中断）、
// 扣住的是函数调用时也不改成 stop，扣住的内容丢掉，不写“full- 一次性交付：输出中断”的失败进度，不续写、不重新生成
func TestFullOutputToolContractAfterContent(t *testing.T) {
	model, defaults := rescueModel()
	model.Capabilities["function_declarations"] = true
	for _, test := range []struct {
		name  string
		first string
	}{
		{name: "正文之后违约", first: longTextFrame("先说明，", false)},
		{name: "函数调用之后违约", first: longToolFrame("Kei_Search")},
	} {
		for _, variant := range []struct {
			name             string
			long, full, fail bool
		}{
			{name: "long-", long: true},
			{name: "full- partial", full: true},
			{name: "full- error", full: true, fail: true},
		} {
			stream := longStream(test.first, longToolFrame(guardFunction), longFinishFrame(1, "", 10, 5, 15))
			upstream := &longUpstream{streams: []string{stream, "不应再发"}}
			request := fullRequest(model.ID)
			request.LongOutput, request.FullOutput = variant.long, variant.full
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: variant.fail}
			request.Tools = guardTools("auto", "", true)
			prepared, contract, err := prepareToolRequest(request)
			if err != nil || contract == nil {
				t.Fatalf("prepareToolRequest: contract=%v err=%v", contract, err)
			}
			events, calls, progress := fullObserved(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), prepared)
			summary, finish := summarizeLong(events), rescueFinish(events)
			var violation *ToolContractError
			var anti *AntiTruncationFailedError
			if len(calls) != 1 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &violation) || errors.As(summary.errs[0], &anti) ||
				finish.Kind == EventFinish || len(rescueFailed(progress)) != 0 {
				t.Errorf("%s %s：调用=%d 汇总=%+v 结束=%+v 失败进度=%d，期望交出 *ToolContractError、不改写成 max_tokens 或 stop", test.name,
					variant.name, len(calls), summary, finish, len(rescueFailed(progress)))
				continue
			}
			if variant.full && (summary.text != "" || summary.tools != 0) {
				t.Errorf("%s %s：扣住的内容应丢掉，汇总=%+v", test.name, variant.name, summary)
			}
		}
	}
}

// TestFullOutputPolicyFrameBeforeContent 与必须调用工具的扣住叠加、调用还没出现（工具约束扣着全部事件，full- 还没得到正文，D=否）时出现策略提示帧
// 嫌疑（安全必测第 3 条）：之后上游正常结束、流尾 429 或断流都按判定表第 21 行结束（max_tokens + policy_frame），不在同账号重发、不重新生成、
// 不按工具约束重来、不交回错误
func TestFullOutputPolicyFrameBeforeContent(t *testing.T) {
	model, defaults := rescueModel()
	model.Capabilities["function_declarations"] = true
	frames := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	for name, first := range map[string]string{
		"stop":   longStream(append(frames, longFinishFrame(1, "", 10, 5, 15))...),
		"流尾 429": regenStream(`[8,"Resource has been exhausted"]`, frames...),
		"断流":     longStream(frames...),
	} {
		upstream := &longUpstream{streams: []string{first, "不应再发"}, literal: true}
		request := fullRequest(model.ID)
		request.Tools = guardTools("required", "", false)
		request, contract, err := prepareToolRequest(request)
		if err != nil || contract == nil {
			t.Fatalf("prepareToolRequest: contract=%v err=%v", contract, err)
		}
		ctx, budget := regenerationTestBudget(context.Background())
		events, calls, _ := fullObserved(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 1 || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame || budget.Used() != 0 {
			t.Fatalf("%s：调用=%d 汇总=%+v 结束=%+v 重新生成=%d", name, len(calls), summary, finish, budget.Used())
		}
	}
}

package aistudio

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 交出前被上游内容拦截（docs/anti-truncation.md 3.14.6 的第 0 轮、判定表第 16 行 D=否）的测试：抗截断范围内、还没交出任何可见输出就以
// 拦截救援阶梯的 5 个原因结束时，把思考降到最低同账号重新生成 1 次（共用每请求 2 次的重新生成、准入与期限判断），客户端只看到重新生成的那次；
// 只改思考，用户内容、随机后缀、系统指令与工具都不变，换输入函数一次也不调用。思考已是最低或降低思考不改变发往上游的请求时不重新生成、写说明；
// ANTI_TRUNCATION_BLOCK_RETRIES=0、其他拦截原因、第一轮 promptFeedback、必须调用工具与普通请求照旧

// blockedThinkingModel 返回能调节思考等级的文本模型（目录默认等级为 HIGH）：levels 为目录列出的等级，不给时不限
func blockedThinkingModel(levels ...int64) (Model, GenerationDefaults) {
	model, defaults := rescueModel()
	defaults.Thinking, defaults.ThinkingLevel, defaults.DefaultThinkingLevel, defaults.ThinkingLevels = true, true, 3, levels
	return model, defaults
}

// blockedRequest 返回带随机后缀（零宽字符）、思考为 high 的“只救援”计划 long- 请求
func blockedRequest(model string) GenerateRequest {
	request := rescueRequest(model)
	request.Contents[0].Parts[0].Text += zeroWidthNonce
	request.Config.ReasoningEffort = "high"
	return request
}

// changingVariantContext 挂上计数、而且真的换输入的换输入函数（最后一条用户消息末尾多一个零宽字符，模拟 app 层换随机后缀）：拦截路径上一旦
// 调用，计数与请求体里的零宽字符数都会变
func changingVariantContext(ctx context.Context, calls *atomic.Int32) context.Context {
	return ContextWithRegenerationVariant(ctx, func(request GenerateRequest) (GenerateRequest, bool) {
		calls.Add(1)
		contents := append([]Content(nil), request.Contents...)
		for index := len(contents) - 1; index >= 0; index-- {
			if contents[index].Role != RoleUser || len(contents[index].Parts) == 0 {
				continue
			}
			parts := append([]Part(nil), contents[index].Parts...)
			parts[len(parts)-1].Text += "\u200b"
			contents[index].Parts = parts
			request.Contents = contents
			return request, true
		}
		return request, false
	})
}

// blockedObservation 为一次交出前被拦截的请求的观察结果
type blockedObservation struct {
	events   []Event
	calls    []longCall
	progress []ContinuationProgress
	notes    *noteRecorder
	budget   *RegenerationBudget
	variants int32
	clock    *fakeFirstEventClock
}

// observeBlocked 发送请求：挂上请求说明、重新生成次数、计数的换输入函数与首事件计时
func observeBlocked(t *testing.T, model Model, defaults GenerationDefaults, streams []string, request GenerateRequest) blockedObservation {
	t.Helper()
	notes, budget, clock := &noteRecorder{}, NewRegenerationBudget(), &fakeFirstEventClock{window: time.Minute, restartOK: true}
	var variants atomic.Int32
	ctx := ContextWithRegenerationBudget(changingVariantContext(notes.context(context.Background()), &variants), budget)
	ctx = ContextWithFirstEventClock(ctx, clock)
	upstream := &longUpstream{streams: streams}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	return blockedObservation{events: events, calls: calls, progress: progress, notes: notes, budget: budget, variants: variants.Load(), clock: clock}
}

// blockedNote 返回交出前被拦截时请求说明里的原因片段
func blockedNote(reason string) string {
	return fmt.Sprintf("结束原因=%s（交出前被上游拦截） | 本次耗时=", reason)
}

// TestBlockedBeforeDeliveryRegenerate 第 0 轮以内容类拦截结束、没有任何可见输出（long- 什么都没有；full- 只扣住了思考），客户端思考为 high：
// 降低思考重新生成 1 次（调用 2 次，占 1 次重新生成），客户端只看到第二次；两次请求除生成设置（思考）外逐字节相同，随机后缀不变、换输入函数
// 没有被调用、不加工具说明；请求说明写 L7 的原因与“输入=思考降到最低”，首事件计时重新起算
func TestBlockedBeforeDeliveryRegenerate(t *testing.T) {
	model, defaults := blockedThinkingModel()
	for _, reason := range []struct {
		name string
		code int
	}{{"prohibited_content", 8}, {"safety", 3}, {"recitation", 4}, {"blocklist", 7}, {"spii", 9}} {
		for _, full := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/full=%v", reason.name, full), func(t *testing.T) {
				blocked := longFinishFrame(reason.code, "", 10, 0, 10)
				streams := []string{longStream(blocked), ladderRound("正文。", ladderDone), "不应再发"}
				request, reasoning := blockedRequest(model.ID), ""
				if full {
					request.LongOutput, request.FullOutput = false, true
					streams[0] = longStream(longTextFrame("被放弃的思考", true), blocked)
					streams[1] = longStream(longTextFrame("重发的思考", true), longTextFrame("正文。", false), ladderDone)
					reasoning = "重发的思考"
				}
				observation := observeBlocked(t, model, defaults, streams, request)
				calls, summary := observation.calls, summarizeLong(observation.events)
				if len(calls) != 2 || observation.budget.Used() != 1 || observation.variants != 0 {
					t.Fatalf("调用=%d 重新生成=%d 换输入=%d，期望 2、1、0", len(calls), observation.budget.Used(), observation.variants)
				}
				if summary.text != "正文。" || summary.reasoning != reasoning || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
					t.Fatalf("客户端应只看到重新生成的那次: %+v", summary)
				}
				first, second := calls[0].request, calls[1].request
				if first.Config.ReasoningEffort != "high" || second.Config.ReasoningEffort != "minimal" || second.toolHint != "" {
					t.Fatalf("重新生成应只把思考降到最低: %q → %q，工具说明 %q", first.Config.ReasoningEffort, second.Config.ReasoningEffort, second.toolHint)
				}
				if !reflect.DeepEqual(first.Contents, second.Contents) || zeroWidthCount(calls[1]) != zeroWidthCount(calls[0]) || zeroWidthCount(calls[0]) == 0 {
					t.Fatalf("用户内容与随机后缀不应改变: %+v / %+v（零宽字符 %d、%d）", first.Contents, second.Contents, zeroWidthCount(calls[0]), zeroWidthCount(calls[1]))
				}
				if len(calls[0].body) != len(calls[1].body) {
					t.Fatalf("根数组长度不同: %d / %d", len(calls[0].body), len(calls[1].body))
				}
				for field := range calls[0].body {
					same := bodyField(calls[0], field) == bodyField(calls[1], field)
					if field == 3 && same || field != 3 && !same {
						t.Fatalf("除生成设置（根 field 4）外应逐字节相同，根 field %d：\n%s\n%s", field+1, bodyField(calls[0], field), bodyField(calls[1], field))
					}
				}
				if observation.notes.count("客户端还没收到内容，同账号重新生成 | 第 1/2 次 | "+blockedNote(reason.name)) != 1 ||
					observation.notes.count("输入=思考降到最低") != 1 || observation.notes.count("已换随机后缀") != 0 || observation.notes.count(blockedNoLowerNote) != 0 {
					t.Fatalf("请求说明 = %v", observation.notes.notes)
				}
				if observation.clock.restarts.Load() == 0 {
					t.Fatal("重新生成应重新起算首事件计时")
				}
			})
		}
	}
	// 没开工具、提示要求联网的 full-：只扣住了思考就被拦截，按“只有思考（要求联网）”本来会加工具说明；交出前拦截的重新生成只降低思考，
	// 系统指令与工具不变
	t.Run("要求联网也不加工具说明", func(t *testing.T) {
		request := blockedRequest(model.ID)
		request.LongOutput, request.FullOutput = false, true
		request.Contents[0].Parts[0].Text = "请联网搜索一下今天的新闻" + zeroWidthNonce
		observation := observeBlocked(t, model, defaults, []string{
			longStream(longTextFrame("想一想", true), ladderBlocked),
			longStream(longTextFrame("正文。", false), ladderDone), "不应再发",
		}, request)
		calls := observation.calls
		if len(calls) != 2 || calls[1].request.toolHint != "" || bodyField(calls[1], 5) != bodyField(calls[0], 5) ||
			calls[1].request.Config.ReasoningEffort != "minimal" || observation.notes.count("已加工具说明") != 0 {
			t.Fatalf("调用=%d 工具说明=%q 系统指令 %s / %s，说明 %v", len(calls), calls[len(calls)-1].request.toolHint, bodyField(calls[0], 5),
				bodyField(calls[len(calls)-1], 5), observation.notes.notes)
		}
	})
}

// TestBlockedBeforeDeliveryKeepsHint 同一请求里先因工具类原因（unexpected_tool_call、没有输出）换随机后缀、加工具说明重新生成，那一次又在交出前
// 被内容拦截：第二次重新生成只降低思考，之前加的工具说明照样带着（系统指令不变），随机后缀不再换；两次请求除生成设置外逐字节相同，请求说明只写
// “输入=思考降到最低”
func TestBlockedBeforeDeliveryKeepsHint(t *testing.T) {
	model, defaults := blockedThinkingModel()
	observation := observeBlocked(t, model, defaults, []string{
		longStream(longFinishFrame(12, "", 10, 0, 10)), longStream(ladderBlocked), ladderRound("正文。", ladderDone), "不应再发",
	}, blockedRequest(model.ID))
	calls := observation.calls
	if len(calls) != 3 || observation.budget.Used() != 2 || observation.variants != 1 || summarizeLong(observation.events).text != "正文。" {
		t.Fatalf("调用=%d 重新生成=%d 换输入=%d，期望 3、2、1", len(calls), observation.budget.Used(), observation.variants)
	}
	hinted, lowered := calls[1].request, calls[2].request
	if hinted.toolHint == "" || lowered.toolHint != hinted.toolHint || hinted.Config.ReasoningEffort != "high" || lowered.Config.ReasoningEffort != "minimal" {
		t.Fatalf("工具说明 %q → %q，思考 %q → %q", hinted.toolHint, lowered.toolHint, hinted.Config.ReasoningEffort, lowered.Config.ReasoningEffort)
	}
	if zeroWidthCount(calls[2]) != zeroWidthCount(calls[1]) || len(calls[1].body) != len(calls[2].body) {
		t.Fatalf("随机后缀不应再换：零宽字符 %d、%d", zeroWidthCount(calls[1]), zeroWidthCount(calls[2]))
	}
	for field := range calls[1].body {
		same := bodyField(calls[1], field) == bodyField(calls[2], field)
		if field == 3 && same || field != 3 && !same {
			t.Fatalf("除生成设置（根 field 4）外应逐字节相同，根 field %d：\n%s\n%s", field+1, bodyField(calls[1], field), bodyField(calls[2], field))
		}
	}
	if observation.notes.count("第 1/2 次 | 结束原因=unexpected_tool_call") != 1 || observation.notes.count("已加工具说明") != 1 ||
		observation.notes.count("第 2/2 次 | "+blockedNote("prohibited_content")) != 1 || observation.notes.count("输入=思考降到最低") != 1 {
		t.Fatalf("请求说明 = %v", observation.notes.notes)
	}
}

// TestBlockedBeforeDeliveryNoLower 降不了思考时不重新生成，写一行说明，按上游结果结束（换输入函数照样不调用）：客户端思考已是最低或关闭、
// 模型不支持调节思考、模型只列出一个思考等级（minimal 编码后与原来相同）；重新生成之后再被拦截时思考已是最低（每请求实际最多 1 次）
func TestBlockedBeforeDeliveryNoLower(t *testing.T) {
	blocked := ladderRound("", ladderBlocked)
	plain, plainDefaults := rescueModel()
	thinking, thinkingDefaults := blockedThinkingModel()
	single, singleDefaults := blockedThinkingModel(3)
	budget := int64(128)
	for _, test := range []struct {
		name     string
		model    Model
		defaults GenerationDefaults
		edit     func(request *GenerateRequest)
		streams  []string
		calls    int
		used     int
	}{
		{name: "思考已是最低", model: thinking, defaults: thinkingDefaults, edit: func(request *GenerateRequest) { request.Config.ReasoningEffort = "minimal" },
			streams: []string{blocked, "不应再发"}, calls: 1},
		{name: "关闭思考", model: thinking, defaults: thinkingDefaults, edit: func(request *GenerateRequest) { request.Config.ReasoningEffort = "none" },
			streams: []string{blocked, "不应再发"}, calls: 1},
		{name: "最低思考预算", model: thinking, defaults: thinkingDefaults, edit: func(request *GenerateRequest) {
			request.Config.ReasoningEffort, request.Config.ThinkingBudget = "", &budget
		}, streams: []string{blocked, "不应再发"}, calls: 1},
		{name: "模型不支持调节思考", model: plain, defaults: plainDefaults, streams: []string{blocked, "不应再发"}, calls: 1},
		{name: "模型只有一个思考等级", model: single, defaults: singleDefaults, streams: []string{blocked, "不应再发"}, calls: 1},
		{name: "重新生成后再被拦截", model: thinking, defaults: thinkingDefaults, streams: []string{blocked, blocked, "不应再发"}, calls: 2, used: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := blockedRequest(test.model.ID)
			if test.edit != nil {
				test.edit(&request)
			}
			observation := observeBlocked(t, test.model, test.defaults, test.streams, request)
			calls, finish := observation.calls, rescueFinish(observation.events)
			if len(calls) != test.calls || observation.budget.Used() != test.used || observation.variants != 0 {
				t.Fatalf("调用=%d 重新生成=%d 换输入=%d，期望 %d、%d、0", len(calls), observation.budget.Used(), observation.variants, test.calls, test.used)
			}
			if finish.FinishReason != "prohibited_content" || finish.ProviderReason != "" || summarizeLong(observation.events).text != "" {
				t.Fatalf("应按上游结果结束: %+v", finish)
			}
			if observation.notes.count(blockedNoLowerNote+" | "+blockedNote("prohibited_content")) != 1 || observation.notes.count("已换随机后缀") != 0 ||
				observation.notes.count("同账号重新生成") != test.used {
				t.Fatalf("请求说明 = %v", observation.notes.notes)
			}
			for _, call := range calls {
				if zeroWidthCount(call) != zeroWidthCount(calls[0]) || !reflect.DeepEqual(call.request.Contents, calls[0].request.Contents) {
					t.Fatalf("随机后缀与用户内容不应改变: %+v", call.request.Contents)
				}
			}
		})
	}
}

// TestBlockedBeforeDeliveryUnchanged 与之前相同的情形（不重新生成：不写交出前拦截的说明，不占重新生成次数，换输入函数不调用）：
// ANTI_TRUNCATION_BLOCK_RETRIES=0；不进阶梯的拦截原因（language、image_safety、provider_N、解码器保留的未知名称）；流尾另有错误（429）；
// 不在抗截断范围内的普通请求；第一轮 promptFeedback（对外 400 的错误）；必须调用工具（工具约束标记拦截、不重来；工具约束分支照旧先求一次
// 换输入、结果不用，没有发出任何请求）；已交出思考的 long-（D=是、S=0，照旧在续写循环里发一轮不带模型轮的救援轮，不是重新生成）
func TestBlockedBeforeDeliveryUnchanged(t *testing.T) {
	model, defaults := blockedThinkingModel()
	model.Capabilities["function_declarations"] = true
	called := longStream(longToolFrame(guardFunction), ladderDone)
	for _, test := range []struct {
		name    string
		streams []string
		edit    func(t *testing.T, request *GenerateRequest)
		check   func(t *testing.T, events []Event)
		// calls 为期望的发送次数（0 按 1），variants 为工具约束分支照旧求换输入的次数
		calls, variants int32
	}{
		{name: "BlockLegacy", streams: []string{ladderRound("", ladderBlocked)},
			edit: func(_ *testing.T, request *GenerateRequest) { request.AntiTruncation = ladderLegacy() }},
		{name: "language", streams: []string{longStream(longFinishFrame(6, "", 10, 0, 10))}},
		{name: "image_safety", streams: []string{longStream(longFinishFrame(11, "", 10, 0, 10))}},
		{name: "provider_20", streams: []string{longStream(longFinishFrame(20, "", 10, 0, 10))}},
		{name: "escalation", streams: []string{longStream(namedFinishFrame("ESCALATION"))}},
		{name: "流尾 429", streams: []string{regenStream(`[8,"Resource has been exhausted"]`, longFinishFrame(8, "", 10, 0, 10))},
			check: func(t *testing.T, events []Event) {
				if finish := rescueFinish(events); finish.CompletedTrailer == nil || finish.FinishReason != "prohibited_content" {
					t.Fatalf("流尾错误应挂在结束事件上交给生成服务: %+v", finish)
				}
			}},
		{name: "已交出思考", streams: []string{longStream(longTextFrame("想一想", true), ladderBlocked), ladderRound("正文。", ladderDone)}, calls: 2,
			check: func(t *testing.T, events []Event) {
				if summary := summarizeLong(events); summary.reasoning != "想一想" || summary.text != "正文。" {
					t.Fatalf("已交出的思考保留、救援轮接着写: %+v", summary)
				}
			}},
		{name: "普通请求", streams: []string{ladderRound("", ladderBlocked)},
			edit: func(_ *testing.T, request *GenerateRequest) { request.LongOutput = false }},
		{name: "第一轮 promptFeedback", streams: []string{longStream(`[null,[4]]`)},
			check: func(t *testing.T, events []Event) {
				var feedback *PromptFeedbackError
				if len(events) == 0 || !errors.As(events[len(events)-1].Err, &feedback) || !errors.Is(events[len(events)-1].Err, ErrInvalidArgument) {
					t.Fatalf("第一轮输入被拦截应照旧以 PromptFeedbackError 结束: %+v", events)
				}
			}},
		{name: "必须调用工具", streams: []string{ladderRound("", ladderBlocked), called},
			edit: func(t *testing.T, request *GenerateRequest) {
				request.Tools = guardTools("required", "", false)
				prepared, contract, err := prepareToolRequest(*request)
				if err != nil || contract == nil {
					t.Fatalf("prepareToolRequest: %v", err)
				}
				*request = prepared
			},
			check: func(t *testing.T, events []Event) {
				var violation *ToolContractError
				if len(events) == 0 || !errors.As(events[len(events)-1].Err, &violation) || violation.Blocked != "prohibited_content" {
					t.Fatalf("必须调用工具时照旧按工具约束结束: %+v", events)
				}
			}, variants: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := blockedRequest(model.ID)
			if test.edit != nil {
				test.edit(t, &request)
			}
			observation := observeBlocked(t, model, defaults, append(test.streams, "不应再发"), request)
			calls := max(test.calls, 1)
			if int32(len(observation.calls)) != calls || observation.budget.Used() != 0 || observation.variants != test.variants {
				t.Fatalf("调用=%d 重新生成=%d 换输入=%d，期望 %d、0、%d", len(observation.calls), observation.budget.Used(), observation.variants,
					calls, test.variants)
			}
			for _, call := range observation.calls {
				if zeroWidthCount(call) != zeroWidthCount(observation.calls[0]) || zeroWidthCount(call) == 0 {
					t.Fatalf("随机后缀不应改变: %d / %d", zeroWidthCount(call), zeroWidthCount(observation.calls[0]))
				}
			}
			if observation.notes.count("交出前被上游拦截") != 0 || observation.notes.count(blockedNoLowerNote) != 0 {
				t.Fatalf("不应写交出前拦截的说明: %v", observation.notes.notes)
			}
			if test.check != nil {
				test.check(t, observation.events)
			}
		})
	}
}

// TestBlockedBeforeDeliveryRoundReport 延长计划的第一轮交出前被拦截：这次结果可能被重新生成放弃，不报告“第 1 轮结束”，只报告重新生成那次的一轮；
// BlockLegacy 时不会重新生成，照旧报告被拦截的第一轮
func TestBlockedBeforeDeliveryRoundReport(t *testing.T) {
	model, defaults := blockedThinkingModel()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			request := longRequest(model.ID, true)
			request.LongOutputDefaultTokens = 20000
			request.Config.ReasoningEffort = "high"
			want, calls := "[stop]", 2
			if legacy {
				request.AntiTruncation = ladderLegacy()
				want, calls = "[prohibited_content]", 1
			}
			observation := observeBlocked(t, model, defaults, []string{ladderRound("", ladderBlocked), ladderRound("正文。", ladderDone), "不应再发"}, request)
			var finishes []string
			for _, end := range roundEnds(observation.progress) {
				finishes = append(finishes, end.RoundFinish)
			}
			if len(observation.calls) != calls || fmt.Sprint(finishes) != want {
				t.Fatalf("调用=%d 报告的各轮结束=%v，期望 %d 次、%s", len(observation.calls), finishes, calls, want)
			}
		})
	}
}

// TestBlockedRegenerationKind outputRegeneration 与 mayRegenerate 的交出前拦截分支：只认 ladderReason 的 5 个原因、没有可见输出、
// blocked 打开、结束事件没有流尾错误、结束原因读得出、没有 ProviderReason；有没有思考都算
func TestBlockedRegenerationKind(t *testing.T) {
	trailer := &CompletedTrailerError{Err: errors.New("流尾错误")}
	for _, test := range []struct {
		name    string
		finish  Event
		output  generatedOutputParts
		blocked bool
		want    regenerationKind
	}{
		{name: "内容拦截", finish: Event{FinishReason: "prohibited_content"}, blocked: true, want: regenerateBlocked},
		{name: "只有思考也算", finish: Event{FinishReason: "spii"}, output: generatedOutputParts{reasoning: []Part{{Text: "想", Thought: true}}}, blocked: true, want: regenerateBlocked},
		{name: "BlockLegacy", finish: Event{FinishReason: "prohibited_content"}},
		{name: "有可见输出", finish: Event{FinishReason: "safety"}, output: generatedOutputParts{visible: []Part{{Text: "字"}}}, blocked: true},
		{name: "language", finish: Event{FinishReason: "language"}, blocked: true},
		{name: "image_safety", finish: Event{FinishReason: "image_safety"}, blocked: true},
		{name: "流尾错误", finish: Event{FinishReason: "recitation", CompletedTrailer: trailer}, blocked: true},
		{name: "读不出", finish: Event{FinishReason: "blocklist", FinishUnreadable: true}, blocked: true},
		{name: "已按 3.16 结束", finish: Event{FinishReason: "safety", ProviderReason: ProviderReasonInterrupted}, blocked: true},
		{name: "空回复不受影响", finish: Event{FinishReason: "stop"}, blocked: true, want: regenerateEmpty},
	} {
		t.Run(test.name, func(t *testing.T) {
			finish := test.finish
			if got := outputRegeneration(&finish, &test.output, test.blocked); got != test.want {
				t.Fatalf("outputRegeneration = %d，期望 %d", got, test.want)
			}
			rounds := &longOutputRounds{antiTruncation: true, blockRegenerate: test.blocked}
			if got := rounds.mayRegenerate(&finish, test.output); got != (test.want != regenerateNone) {
				t.Fatalf("mayRegenerate = %v", got)
			}
			if test.want == regenerateBlocked {
				reason, kind := regenerationReason(nil, nil, &finish, regenerationScope{antiTruncation: true, output: &test.output, blocked: true})
				if kind != regenerateBlocked || reason != "结束原因="+finish.FinishReason+"（交出前被上游拦截）" {
					t.Fatalf("regenerationReason = %q, %d", reason, kind)
				}
				if _, kind := regenerationReason(nil, nil, &finish, regenerationScope{output: &test.output, blocked: true}); kind != regenerateNone {
					t.Fatalf("不在抗截断范围内不应重新生成: %d", kind)
				}
			}
		})
	}
}

// TestThinkingLoweredOnWire 降低思考是否改变发往上游的生成设置：能调等级的模型从 high 或目录默认降到 minimal 为真；已是最低或关闭、
// 模型不支持调节思考、只列出一个等级时为假；只支持思考预算的模型按预算换算
func TestThinkingLoweredOnWire(t *testing.T) {
	_, levels := blockedThinkingModel()
	_, single := blockedThinkingModel(3)
	_, plain := rescueModel()
	budgetOnly := GenerationDefaults{MaxOutputTokens: 8192, Thinking: true, ThinkingBudget: true}
	for _, test := range []struct {
		name     string
		effort   string
		defaults GenerationDefaults
		want     bool
	}{
		{name: "high", effort: "high", defaults: levels, want: true},
		{name: "目录默认", effort: "", defaults: levels, want: true},
		{name: "minimal", effort: "minimal", defaults: levels},
		{name: "none", effort: "none", defaults: levels},
		{name: "不支持调节思考", effort: "high", defaults: plain},
		{name: "只有一个等级", effort: "high", defaults: single},
		{name: "只支持预算", effort: "high", defaults: budgetOnly, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := GenerationConfig{ReasoningEffort: test.effort}
			if got := thinkingLoweredOnWire(config, lowerContinuationThinking(config), test.defaults); got != test.want {
				t.Fatalf("thinkingLoweredOnWire = %v，期望 %v", got, test.want)
			}
		})
	}
	if !strings.Contains(blockedNoLowerNote, "不换随机后缀") {
		t.Fatal("说明应写明拦截不换随机后缀")
	}
}

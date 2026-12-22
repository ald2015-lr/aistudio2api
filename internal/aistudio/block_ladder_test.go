package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode"
)

// 上游内容拦截救援阶梯（docs/anti-truncation.md 3.14.6、3.8.6）的测试：已交出可见正文之后以内容类原因（safety、recitation、blocklist、
// prohibited_content、spii）被拦截时，同一断点逐级换一种写法续写（原样续写 → 用自己的话、一般读者可读 → 只写概要 → 略过这一段），只换本服务
// 自己写的续写提示（最后一条用户轮或包裹回执的指令），用户内容、随机后缀、安全设置、工具与系统指令都不变；用完以 same_cause 停。
// ANTI_TRUNCATION_BLOCK_RETRIES=0（BlockLegacy）与非内容类原因照原规则（同一拦截原因连续 2 次就停），第 17 行的重发与被拦的那次逐字节相同

// ladderBlocked 为以 prohibited_content（编号 8）结束的完成帧，ladderSafety 为以 safety（编号 3）结束的完成帧
var (
	ladderBlocked = longFinishFrame(8, "", 10, 5, 15)
	ladderSafety  = longFinishFrame(3, "", 10, 5, 15)
	ladderDone    = longFinishFrame(1, "", 10, 5, 15)
)

// regexpBP 匹配中断记录一段里的拦截救援阶梯级（bp<k>）
var regexpBP = regexp.MustCompile(`,bp\d`)

// ladderRound 为一轮的流：text 为空时只有完成帧（这一轮没有新正文）
func ladderRound(text, finish string) string {
	if text == "" {
		return longStream(finish)
	}
	return longStream(longTextFrame(text, false), finish)
}

// tailUserText 返回请求最后一条用户轮的第一段文字（最后一条不是用户轮时为空串）
func tailUserText(request GenerateRequest) string {
	count := len(request.Contents)
	if count == 0 || request.Contents[count-1].Role != RoleUser || len(request.Contents[count-1].Parts) == 0 {
		return ""
	}
	return request.Contents[count-1].Parts[0].Text
}

// ladderPrompt 返回第 rung 级补的用户轮（1 为原样续写）：marked 为这一轮加了结束标记
func ladderPrompt(rung int, marked bool) string {
	prompt := ContinuationPrompt
	if rung >= 2 {
		prompt = BlockedContinuationPrompts[rung-2]
	}
	if marked {
		prompt += " " + endMarkerContinuationSentence
	}
	return prompt
}

// ladderLegacy 为 ANTI_TRUNCATION_BLOCK_RETRIES=0 的抗截断参数（其余按默认）
func ladderLegacy() *AntiTruncationOptions {
	return &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockLegacy: true}
}

// ladderNativeModel 返回原生预填充名单内的一个模型（名单排序后的第一个，不另写模型名）
func ladderNativeModel() string {
	return slices.Sorted(maps.Keys(nativePrefillModels))[0]
}

// ladderRepeat 返回 n 个 reason 用逗号连接
func ladderRepeat(reason string, n int) string {
	return strings.TrimSuffix(strings.Repeat(reason+",", n), ",")
}

// ladderObservation 为一次请求的观察结果（事件、上游收到的请求、进度、INFO 说明与中断记录）
type ladderObservation struct {
	events   []Event
	calls    []longCall
	progress []ContinuationProgress
	infos    *infoRecorder
	record   *InterruptRecord
}

func (observation ladderObservation) result() ContinuationProgress {
	return rescueResult(observation.progress)
}

// segments 返回中断记录的各段
func (observation ladderObservation) segments() []string {
	return strings.Split(observation.record.String(), ";")
}

// observeLadder 发送请求，记下 INFO 说明与中断记录
func observeLadder(t *testing.T, model Model, defaults GenerationDefaults, streams []string, request GenerateRequest) ladderObservation {
	t.Helper()
	return observeLadderUpstream(t, model, defaults, &longUpstream{streams: streams}, context.Background(), request)
}

func observeLadderUpstream(
	t *testing.T, model Model, defaults GenerationDefaults, upstream *longUpstream, ctx context.Context, request GenerateRequest,
) ladderObservation {
	t.Helper()
	infos, record := &infoRecorder{}, NewInterruptRecord("", nil)
	ctx = ContextWithInterruptRecord(infos.context(ctx), record)
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	return ladderObservation{events: events, calls: calls, progress: progress, infos: infos, record: record}
}

// sameAsLegacy 核对同一情形在默认设置与 BlockLegacy 下逐字节相同（各轮请求体、交给客户端的正文与结束、最终结果）
func sameAsLegacy(t *testing.T, model Model, defaults GenerationDefaults, streams []string, request GenerateRequest) ladderObservation {
	t.Helper()
	got := observeLadder(t, model, defaults, streams, request)
	legacy := request
	options := AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds}
	if request.AntiTruncation != nil {
		options = *request.AntiTruncation
	}
	options.BlockLegacy = true
	legacy.AntiTruncation = &options
	want := observeLadder(t, model, defaults, streams, legacy)
	if len(got.calls) != len(want.calls) {
		t.Fatalf("调用 %d 次，BlockLegacy 为 %d 次", len(got.calls), len(want.calls))
	}
	for index := range got.calls {
		if !reflect.DeepEqual(got.calls[index].body, want.calls[index].body) {
			t.Fatalf("第 %d 次请求与 BlockLegacy 不同:\n%v\n%v", index+1, got.calls[index].body, want.calls[index].body)
		}
	}
	gotSummary, wantSummary := summarizeLong(got.events), summarizeLong(want.events)
	gotFinish, wantFinish := rescueFinish(got.events), rescueFinish(want.events)
	if gotSummary.text != wantSummary.text || gotFinish.FinishReason != wantFinish.FinishReason || gotFinish.ProviderReason != wantFinish.ProviderReason ||
		got.result().Recovery != want.result().Recovery || got.result().Stop != want.result().Stop {
		t.Fatalf("结果与 BlockLegacy 不同：%q/%s/%s %+v，期望 %q/%s/%s %+v", gotSummary.text, gotFinish.FinishReason, gotFinish.ProviderReason, got.result(),
			wantSummary.text, wantFinish.FinishReason, wantFinish.ProviderReason, want.result())
	}
	return got
}

// TestBlockLadderRungs 同一断点连续被拦截（非名单模型，long- 与 full- 各一）：级 1 原样续写，级 2、3、4 依次换写法（最后一条用户轮换成
// BlockedContinuationPrompts，加了结束标记时后面接一句），第 5 次被拦截时阶梯用完，按 same_cause 体面结束（max_tokens + interrupted），客户端收到
// 全部已写正文；每个换写法的轮次写一行 L1，中断记录的这一段带 bp<k>
func TestBlockLadderRungs(t *testing.T) {
	model, defaults := rescueModel()
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			request := rescueRequest(model.ID)
			if full {
				request = fullRequest(model.ID)
			}
			streams := []string{ladderRound("S1。S2。", ladderBlocked)}
			for range 4 {
				streams = append(streams, ladderRound("X。", ladderBlocked))
			}
			observation := observeLadder(t, model, defaults, append(streams, "不应再发"), request)
			calls, result := observation.calls, observation.result()
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(calls) != 5 || summary.text != "S1。S2。X。X。X。X。" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
				result.Result != "partial" || result.Stop != "同因重复：prohibited_content 连续 5 次（换写法已用完）" ||
				result.Recovery != "partial:"+ladderRepeat("prohibited_content", 5)+";block_rewrite,block_skip,same_cause" {
				t.Fatalf("调用=%d 正文=%q 结束=%+v 结果=%+v", len(calls), summary.text, finish, result)
			}
			for rung := 1; rung <= 4; rung++ {
				if sent := calls[rung].request; !sent.endMarker || tailUserText(sent) != ladderPrompt(rung, true) {
					t.Fatalf("级 %d 的最后一条用户轮 = %q", rung, tailUserText(sent))
				}
			}
			wantInfos := []string{
				"抗截断 | 上游拦截后换写法续写 | 第 3 轮 | 写法=概括写法 | 原因=prohibited_content | 同一断点第 2 次",
				"抗截断 | 上游拦截后换写法续写 | 第 4 轮 | 写法=只写概要 | 原因=prohibited_content | 同一断点第 3 次",
				"抗截断 | 上游拦截后换写法续写 | 第 5 轮 | 写法=略过这一段 | 原因=prohibited_content | 同一断点第 4 次",
			}
			if got := observation.infos.matching("上游拦截后换写法续写"); !slices.Equal(got, wantInfos) {
				t.Fatalf("L1 = %q", got)
			}
			segments := observation.segments()
			if len(segments) != 5 {
				t.Fatalf("中断记录 = %q", observation.record.String())
			}
			for index, segment := range segments {
				want := ""
				if index >= 2 {
					want = fmt.Sprintf(",bp%d", index)
				}
				if got := regexpBP.FindString(segment); got != want {
					t.Fatalf("中断记录第 %d 段 %q 的级 = %q，期望 %q", index+1, segment, got, want)
				}
			}
		})
	}
}

// TestBlockLadderRecoversAtRung 第 k 级正常结束：调用 k+1 次，结果 recovered；k≥2 带 block_rewrite，k=4 另带 block_skip
func TestBlockLadderRecoversAtRung(t *testing.T) {
	model, defaults := rescueModel()
	for k := 1; k <= 4; k++ {
		t.Run(fmt.Sprintf("级 %d", k), func(t *testing.T) {
			streams := []string{ladderRound("S1。S2。", ladderBlocked)}
			for range k - 1 {
				streams = append(streams, ladderRound("X。", ladderBlocked))
			}
			streams = append(streams, ladderRound("完。", ladderDone), "不应再发")
			observation := observeLadder(t, model, defaults, streams, rescueRequest(model.ID))
			flags := map[int]string{1: "", 2: ";block_rewrite", 3: ";block_rewrite", 4: ";block_rewrite,block_skip"}[k]
			summary, result := summarizeLong(observation.events), observation.result()
			if len(observation.calls) != k+1 || summary.text != "S1。S2。"+strings.Repeat("X。", k-1)+"完。" || summary.finishes[0] != "stop" ||
				result.Recovery != "recovered:"+ladderRepeat("prohibited_content", k)+flags {
				t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(observation.calls), summary, result)
			}
			if got := tailUserText(observation.calls[k].request); got != ladderPrompt(k, true) {
				t.Fatalf("级 %d 的最后一条用户轮 = %q", k, got)
			}
		})
	}
}

// TestBlockLadderProgressResets 写出 ≥1024 字节新正文的一轮（级 2）之后又被拦截是新断点：下一轮回到级 1 原样续写；这一轮退还救援名额
// （MaxRounds=2 时没有退还就会因救援轮数用完停下）。任何一轮（延长轮也算）写出明显进展都清零
func TestBlockLadderProgressResets(t *testing.T) {
	model, defaults := rescueModel()
	request := rescueRequest(model.ID)
	limit := int64(1000000)
	request.Config.MaxOutputTokens = &limit
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 2}
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound(progressSegment(1), ladderBlocked),
		ladderRound("完。", ladderDone), "不应再发",
	}, request)
	calls, result := observation.calls, observation.result()
	if len(calls) != 4 || result.Recovery != "recovered:"+ladderRepeat("prohibited_content", 3)+";block_rewrite" {
		t.Fatalf("调用=%d 结果=%+v", len(calls), result)
	}
	for index, rung := range []int{1, 2, 1} {
		if got := tailUserText(calls[index+1].request); got != ladderPrompt(rung, true) {
			t.Fatalf("第 %d 轮应按级 %d 发: %q", index+2, rung, got)
		}
	}
	// 延长轮（不是救援轮）写出明显进展同样清零，不足 1024 字节不清零
	run := newRescueRun(rescueRequest(model.ID), nil)
	run.same.setBlockRung(3)
	run.noteRoundProgress(roundOutcome{roundText: rescueProgressBytes - 1})
	if got := run.same.blockRungValue(); got != 3 {
		t.Fatalf("不足 1024 字节不应清零：%d", got)
	}
	run.noteRoundProgress(roundOutcome{roundText: rescueProgressBytes})
	if got := run.same.blockRungValue(); got != 0 || run.refunded != 0 {
		t.Fatalf("延长轮写出明显进展应清零、不退还名额：级=%d 退还=%d", got, run.refunded)
	}
}

// TestBlockLadderRetriesSetting ANTI_TRUNCATION_BLOCK_RETRIES：1、2 分别调用 3、4 次后停；零值与超出 1–3 的值按默认 3；BlockLegacy 与原规则相同：
// 调用 2 次，同一拦截原因连续 2 次就停，有 ≥1024 字节进展也停
func TestBlockLadderRetriesSetting(t *testing.T) {
	model, defaults := rescueModel()
	streams := []string{ladderRound("S1。S2。", ladderBlocked)}
	for range 5 {
		streams = append(streams, ladderRound("X。", ladderBlocked))
	}
	streams = append(streams, "不应再发")
	for _, test := range []struct {
		name     string
		options  AntiTruncationOptions
		calls    int
		stop     string
		recovery string
	}{
		{name: "1", options: AntiTruncationOptions{MaxRounds: 5, BlockRetries: 1}, calls: 3,
			stop: "同因重复：prohibited_content 连续 3 次（换写法已用完）", recovery: ladderRepeat("prohibited_content", 3) + ";block_rewrite,same_cause"},
		{name: "2", options: AntiTruncationOptions{MaxRounds: 5, BlockRetries: 2}, calls: 4,
			stop: "同因重复：prohibited_content 连续 4 次（换写法已用完）", recovery: ladderRepeat("prohibited_content", 4) + ";block_rewrite,same_cause"},
		{name: "零值按默认", options: AntiTruncationOptions{MaxRounds: 5}, calls: 5,
			stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）", recovery: ladderRepeat("prohibited_content", 5) + ";block_rewrite,block_skip,same_cause"},
		{name: "超出范围按默认", options: AntiTruncationOptions{MaxRounds: 5, BlockRetries: 7}, calls: 5,
			stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）", recovery: ladderRepeat("prohibited_content", 5) + ";block_rewrite,block_skip,same_cause"},
		{name: "BlockLegacy", options: *ladderLegacy(), calls: 2,
			stop: "同因重复：prohibited_content 连续 2 次", recovery: ladderRepeat("prohibited_content", 2) + ";same_cause"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := rescueRequest(model.ID)
			options := test.options
			request.AntiTruncation = &options
			observation := observeLadder(t, model, defaults, streams, request)
			if result := observation.result(); len(observation.calls) != test.calls || result.Stop != test.stop || result.Recovery != "partial:"+test.recovery {
				t.Fatalf("调用=%d 结果=%+v", len(observation.calls), result)
			}
			if test.options.BlockLegacy {
				if got := tailUserText(observation.calls[1].request); got != markedContinuationPrompt {
					t.Fatalf("BlockLegacy 的续写轮 = %q", got)
				}
				if lines := observation.infos.matching("上游拦截后换写法续写"); len(lines) != 0 {
					t.Fatalf("BlockLegacy 不应写 L1: %q", lines)
				}
			}
		})
	}
	// BlockLegacy：有明显进展也连续 2 次就停（与原规则逐字节相同）
	progressed := []string{
		ladderRound(progressSegment(1), ladderBlocked), ladderRound(progressSegment(2), ladderBlocked), ladderRound("完。", ladderDone),
	}
	request := rescueRequest(model.ID)
	request.AntiTruncation = ladderLegacy()
	observation := observeLadder(t, model, defaults, progressed, request)
	if result := observation.result(); len(observation.calls) != 2 || result.Stop != "同因重复：prohibited_content 连续 2 次" {
		t.Fatalf("BlockLegacy 有进展：调用=%d 结果=%+v", len(observation.calls), result)
	}
}

// TestBlockLadderBudget 阶梯轮照占救援名额：MaxRounds=2 时调用 3 次，以“救援轮数已用完（2）”停；MaxRounds=4 时名额与阶梯同时用完，救援轮数在前
func TestBlockLadderBudget(t *testing.T) {
	model, defaults := rescueModel()
	streams := []string{ladderRound("S1。", ladderBlocked)}
	for range 5 {
		streams = append(streams, ladderRound("X。", ladderBlocked))
	}
	for _, test := range []struct {
		rounds   int
		calls    int
		recovery string
	}{
		{rounds: 2, calls: 3, recovery: ladderRepeat("prohibited_content", 3) + ";block_rewrite"},
		{rounds: 4, calls: 5, recovery: ladderRepeat("prohibited_content", 5) + ";block_rewrite,block_skip"},
	} {
		request := rescueRequest(model.ID)
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: test.rounds}
		observation := observeLadder(t, model, defaults, streams, request)
		if result := observation.result(); len(observation.calls) != test.calls || result.Stop != fmt.Sprintf("救援轮数已用完（%d）", test.rounds) ||
			result.Recovery != "partial:"+test.recovery {
			t.Fatalf("MaxRounds=%d：调用=%d 结果=%+v", test.rounds, len(observation.calls), result)
		}
	}
}

// TestBlockLadderNoProgressContinues 级 1 这一轮没有新正文（V=0）又被拦截：阶梯轮不受“无进展”护栏限制，进级 2（不包裹与包裹各一）；BlockLegacy 照原规则
// 停在“无进展”
func TestBlockLadderNoProgressContinues(t *testing.T) {
	model, defaults := rescueModel()
	streams := []string{ladderRound("S1。", ladderBlocked), ladderRound("", ladderBlocked), ladderRound("完。", ladderDone), "不应再发"}
	observation := observeLadder(t, model, defaults, streams, rescueRequest(model.ID))
	if result := observation.result(); len(observation.calls) != 3 || result.Recovery != "recovered:prohibited_content,prohibited_content;block_rewrite" ||
		tailUserText(observation.calls[2].request) != ladderPrompt(2, true) {
		t.Fatalf("不包裹：调用=%d 结果=%+v", len(observation.calls), result)
	}
	request := rescueRequest(model.ID)
	request.AntiTruncation = ladderLegacy()
	if result := observeLadder(t, model, defaults, streams, request).result(); result.Stop != "无进展（救援轮没有新的正文）" {
		t.Fatalf("BlockLegacy 应停在无进展：%+v", result)
	}
	wrapModelEntry, wrapDefaults := wrapModel()
	wrapped := observeLadder(t, wrapModelEntry, wrapDefaults, []string{
		longStream(wrapFinalFrame("一。", true), ladderBlocked), longStream(ladderBlocked), longStream(wrapFinalFrame("二。", false), wrapStop), "不应再发",
	}, wrapRequest(wrapModelEntry.ID))
	if result := wrapped.result(); len(wrapped.calls) != 3 || result.Recovery != "recovered:prohibited_content,prohibited_content;block_rewrite" {
		t.Fatalf("包裹：调用=%d 结果=%+v", len(wrapped.calls), result)
	}
}

// TestBlockLadderIneligibleReasons 不进阶梯的拦截原因（language、provider_N、解码器保留的未知名称、image_*）与原规则逐字节相同：调用 2 次，
// 同一拦截原因连续 2 次就停（same_cause），没有 block_* 标志，续写轮为 ContinuationPrompt；允许救援换号、打开拦截换号也不换号
func TestBlockLadderIneligibleReasons(t *testing.T) {
	model, defaults := rescueModel()
	done := ladderRound("完。", ladderDone)
	for _, test := range []struct {
		frame, reason string
	}{
		{longFinishFrame(6, "", 10, 5, 15), "language"}, {longFinishFrame(20, "", 10, 5, 15), "provider_20"},
		{namedFinishFrame("ESCALATION"), "escalation"}, {namedFinishFrame("PUP_LIMITED_DISABLED"), "pup_limited_disabled"},
		{longFinishFrame(11, "", 10, 5, 15), "image_safety"}, {namedFinishFrame("NEW_THING"), "new_thing"},
	} {
		t.Run(test.reason, func(t *testing.T) {
			request := rescueRequest(model.ID)
			request.ResumeSwitch, request.AntiTruncation = true, &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockSwitch: true}
			observation := sameAsLegacy(t, model, defaults, []string{ladderRound("第一段", test.frame), ladderRound("第二段", test.frame), done}, request)
			result := observation.result()
			if len(observation.calls) != 2 || result.Stop != "同因重复："+test.reason+" 连续 2 次" ||
				result.Recovery != "partial:"+test.reason+","+test.reason+";same_cause" || tailUserText(observation.calls[1].request) != markedContinuationPrompt {
				t.Fatalf("调用=%d 结果=%+v", len(observation.calls), result)
			}
		})
	}
	if !ladderReason("spii") || ladderReason("image_prohibited_content") || ladderReason("language") || ladderReason("prompt_safety") {
		t.Fatal("ladderReason 的范围不对")
	}
}

// TestBlockLadderNativePrefill 原生预填充名单内的模型：级 1 原样以模型轮结尾；级 2 起一律补用户轮（Sending 进度的接续方式为补用户消息），
// 接缝按补用户消息方式处理（规则 3 词中断开生效）；native() 为假，不走以模型轮结尾被拒（400）的回退。级 1 那一轮没有句子边界，被拦截后整段回退
// （3.9.1），级 2 的模型轮仍停在 “Hello wor”，新一轮重写整词 “world” 时去掉重复的 “wor”
func TestBlockLadderNativePrefill(t *testing.T) {
	model, defaults := rescueModel()
	model.ID = ladderNativeModel()
	forgetPrefillRejection(t, model.ID)
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("Hello wor", ladderBlocked), ladderRound("ld agai", ladderBlocked), ladderRound("world again and more.", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	calls, summary := observation.calls, summarizeLong(observation.events)
	if len(calls) != 3 || summary.text != "Hello world again and more." || summary.finishes[0] != "stop" || modelTurnText(calls[2].request) != "Hello wor" ||
		observation.result().Recovery != "recovered:prohibited_content,prohibited_content;rollback,block_rewrite" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, observation.result())
	}
	if !longEndsWithModel(calls[1].request) || tailUserText(calls[2].request) != ladderPrompt(2, true) {
		t.Fatalf("级 1 应原样以模型轮结尾、级 2 补用户轮: %+v / %q", calls[1].request.Contents, tailUserText(calls[2].request))
	}
	var sending []ContinuationProgress
	for _, item := range observation.progress {
		if item.Stage == ContinuationSending {
			sending = append(sending, item)
		}
	}
	if len(sending) != 2 || sending[0].Prefill != ContinuationPrefillNative || sending[1].Prefill != ContinuationPrefillPrompt {
		t.Fatalf("Sending 进度 = %+v", sending)
	}
	if lines := observation.infos.matching("第 3 轮接缝处理 | 规则=" + seamRuleWord); len(lines) != 1 {
		t.Fatalf("级 2 的接缝应按词中断开处理: %q", observation.infos.matching("接缝处理"))
	}
	plan := &longOutputPlan{prefill: true}
	if !(nextRound{kind: rescueBreak, rung: 1}).native(plan) || (nextRound{kind: rescueBreak, rung: 2}).native(plan) ||
		(nextRound{kind: rescueBreak, rung: 2}).prefill(plan) != ContinuationPrefillPrompt {
		t.Fatal("级 2 起不应原样以模型轮结尾")
	}
}

// TestBlockLadderEndMarker 拼接：加了结束标记时级 2–4 的用户轮为提示 + " " + endMarkerContinuationSentence，没加时为提示原文
func TestBlockLadderEndMarker(t *testing.T) {
	for rung := 2; rung <= 4; rung++ {
		if got := blockedContinuationPrompt(GenerateRequest{}, rung); got != BlockedContinuationPrompts[rung-2] {
			t.Fatalf("级 %d 没加标记: %q", rung, got)
		}
		if got := blockedContinuationPrompt(GenerateRequest{endMarker: true}, rung); got != BlockedContinuationPrompts[rung-2]+" "+endMarkerContinuationSentence {
			t.Fatalf("级 %d 加了标记: %q", rung, got)
		}
	}
}

// lastReceipt 返回包裹回执续接请求最新一批最后一条回执（JSON 原文）
func lastReceipt(t *testing.T, request GenerateRequest) string {
	t.Helper()
	receipts := wrapReceipts(t, request.Contents[len(request.Contents)-1])
	return receipts[len(receipts)-1]
}

// TestBlockLadderWrap 包裹的 full-：两段 final 之后第三段生成中被拦截；回执续接的一轮又被拦截（没有 final）；下一轮写完（more=false）。级 1 的回执
// 指令为被切断的指令，级 2 在后面接 wrapBlockedSentences[0]；不降级
func TestBlockLadderWrap(t *testing.T) {
	model, defaults := wrapModel()
	observation := observeLadder(t, model, defaults, []string{
		longStream(wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", true), ladderBlocked),
		longStream(ladderBlocked),
		longStream(wrapFinalFrame("第三段。", false), wrapStop), "不应再发",
	}, wrapRequest(model.ID))
	calls, result, summary := observation.calls, observation.result(), summarizeLong(observation.events)
	if len(calls) != 3 || summary.text != "第一段。\n\n第二段。\n\n第三段。" || summary.finishes[0] != "stop" ||
		result.Recovery != "recovered:prohibited_content,prohibited_content;block_rewrite" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if got := lastReceipt(t, calls[1].request); got != receiptWith(wrapInstructionCut) {
		t.Fatalf("级 1 的回执 = %s", got)
	}
	if got := lastReceipt(t, calls[2].request); got != receiptWith(wrapInstructionCut+" "+wrapBlockedSentences[0]) {
		t.Fatalf("级 2 的回执 = %s", got)
	}
	for rung := 2; rung <= 4; rung++ {
		if got := wrapInstructionFor(roundVerdict{kind: rescueBreak, ladder: true, rung: rung}); got != wrapInstructionCut+" "+wrapBlockedSentences[rung-2] {
			t.Fatalf("级 %d 的回执指令 = %q", rung, got)
		}
	}
}

// TestBlockLadderWrapBypass 包裹激活轮的回执续接历史最新一项是绕过的普通正文（W6，没有回执可带指令）：模型直接写了文字之后被拦截，之后各级都没有
// 输出。级 1 的最后一条用户轮就是绕过提示（与之前相同），级 2–4 在绕过提示后面接一个空格和 wrapBlockedSentences[k-2]，所以各级请求互不相同（不会把
// 同一份请求白发几次）；BlockLegacy 与之前逐字节相同（只有绕过提示）
func TestBlockLadderWrapBypass(t *testing.T) {
	model, defaults := wrapModel()
	// 输出上限足够大：各级的单轮上限相同，请求只差最后一条用户轮
	model.OutputTokenLimit = 65536
	request := wrapRequest(model.ID)
	limit := int64(65536)
	request.Config.MaxOutputTokens = &limit
	streams := []string{
		longStream(longTextFrame("直接写的文字。", false), ladderBlocked),
		longStream(ladderBlocked), longStream(ladderBlocked), longStream(ladderBlocked),
		longStream(wrapFinalFrame("完。", false), wrapStop), "不应再发",
	}
	observation := observeLadder(t, model, defaults, streams, request)
	calls, result, summary := observation.calls, observation.result(), summarizeLong(observation.events)
	if len(calls) != 5 || summary.text != "直接写的文字。\n\n完。" ||
		result.Recovery != "recovered:"+ladderRepeat("prohibited_content", 4)+";block_rewrite,block_skip" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	for index := 1; index < len(calls); index++ {
		want := wrapBypassPrompt
		if index >= 2 {
			want += " " + wrapBlockedSentences[index-2]
		}
		sent := calls[index].request
		if sent.wrap == nil || tailUserText(sent) != want || sent.Contents[len(sent.Contents)-2].Parts[0].Text != "直接写的文字。" {
			t.Fatalf("级 %d 的最后一条用户轮 = %q", index, tailUserText(sent))
		}
		for earlier := 1; earlier < index; earlier++ {
			if reflect.DeepEqual(calls[earlier].body, calls[index].body) {
				t.Fatalf("级 %d 与级 %d 的请求完全相同", index, earlier)
			}
		}
	}
	legacy := request
	legacy.AntiTruncation = ladderLegacy()
	old := observeLadder(t, model, defaults, streams, legacy)
	if len(old.calls) != 2 || tailUserText(old.calls[1].request) != wrapBypassPrompt || !reflect.DeepEqual(old.calls[1].body, calls[1].body) {
		t.Fatalf("BlockLegacy：调用=%d 用户轮 %q", len(old.calls), tailUserText(old.calls[len(old.calls)-1].request))
	}
	// 绕过的那一项之后又有一批有效 final：写法句只在最新一批的回执里，较早的绕过提示不变
	later := observeLadder(t, model, defaults, []string{
		longStream(longTextFrame("直接写的文字。", false), ladderBlocked),
		longStream(wrapFinalFrame("二。", true), ladderBlocked),
		longStream(wrapFinalFrame("完。", false), wrapStop), "不应再发",
	}, request)
	if len(later.calls) != 3 {
		t.Fatalf("调用=%d 结果=%+v", len(later.calls), later.result())
	}
	sent := later.calls[2].request
	if lastReceipt(t, sent) != receiptWith(wrapInstructionCut+" "+wrapBlockedSentences[0]) || len(sent.Contents) < 4 ||
		sent.Contents[len(sent.Contents)-3].Parts[0].Text != wrapBypassPrompt {
		t.Fatalf("级 2：回执 %s，绕过提示 %+v", lastReceipt(t, sent), sent.Contents)
	}
	for _, instruction := range []string{
		"", wrapInstructionCut, wrapInstructionNormal, wrapInstructionCheck, wrapInstructionCut + " " + wrapInstructionTool, wrapBlockedSentences[0],
	} {
		if got := wrapLadderSentence(instruction); got != "" {
			t.Fatalf("指令 %q 不带写法句，取到 %q", instruction, got)
		}
	}
}

// TestBlockLadderWrapDegraded 包裹降级（W8 第 2 次）之后被拦截：降级各轮按去掉包裹、加了结束标记的请求续写，级 2 的用户轮换成写法要求
func TestBlockLadderWrapDegraded(t *testing.T) {
	model, defaults := wrapModel()
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	observation := observeLadder(t, model, defaults, []string{
		longStream(wrapFinalFrame("一。", true), ghost, wrapStop), longStream(ghost, wrapStop),
		ladderRound("二。", ladderSafety), ladderRound("三。", ladderSafety), ladderRound("完。", ladderDone), "不应再发",
	}, wrapRequest(model.ID))
	calls, result, summary := observation.calls, observation.result(), summarizeLong(observation.events)
	if len(calls) != 5 || summary.text != "一。二。三。完。" || !strings.Contains(result.Recovery, "wrap_degraded") ||
		!strings.HasSuffix(result.Recovery, "block_rewrite") {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if hasFinal(calls[3].request) || tailUserText(calls[3].request) != ladderPrompt(1, true) || tailUserText(calls[4].request) != ladderPrompt(2, true) {
		t.Fatalf("降级之后的续写轮: %q / %q", tailUserText(calls[3].request), tailUserText(calls[4].request))
	}
}

// TestBlockLadderOfficial 官网续写计划被拦截：记 official_break，改用模拟续写之后照阶梯（官网续写计划不加结束标记）
func TestBlockLadderOfficial(t *testing.T) {
	model, defaults := longArgonModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound("完。", ladderDone), "不应再发",
	}, longRequest(model.ID, true))
	calls, result := observation.calls, observation.result()
	if len(calls) != 3 || calls[1].request.continuation != nil || result.Recovery != "recovered:prohibited_content,prohibited_content;official_break,block_rewrite" {
		t.Fatalf("调用=%d 结果=%+v", len(calls), result)
	}
	if tailUserText(calls[1].request) != ladderPrompt(1, false) || tailUserText(calls[2].request) != ladderPrompt(2, false) {
		t.Fatalf("续写轮: %q / %q", tailUserText(calls[1].request), tailUserText(calls[2].request))
	}
}

// TestBlockLadderUnchangedCases 结构化输出、本轮先调用再被拦截、只交出了思考（S=0）：都与原规则逐字节相同
func TestBlockLadderUnchangedCases(t *testing.T) {
	model, defaults := toolRescueModel()
	structured := rescueRequest(model.ID)
	structured.Config.ResponseMIMEType = "application/json"
	if observation := sameAsLegacy(t, model, defaults, []string{ladderRound(`{"a":`, ladderBlocked), "不应再发"}, structured); len(observation.calls) != 1 ||
		observation.result().Stop != "结构化输出" {
		t.Fatalf("结构化输出：调用=%d 结果=%+v", len(observation.calls), observation.result())
	}
	tools := rescueRequest(model.ID)
	tools.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	if observation := sameAsLegacy(t, model, defaults, []string{
		longStream(longTextFrame("前文。", false), longToolFrame("lookup"), ladderBlocked), "不应再发",
	}, tools); len(observation.calls) != 1 || summarizeLong(observation.events).tools != 1 {
		t.Fatalf("本轮先调用：调用=%d 结果=%+v", len(observation.calls), observation.result())
	}
	thought := sameAsLegacy(t, model, defaults, []string{
		longStream(longTextFrame("想一想", true), ladderBlocked), longStream(longTextFrame("再想", true), ladderBlocked), ladderRound("完。", ladderDone),
	}, rescueRequest(model.ID))
	if strings.Contains(thought.result().Recovery, "block_") {
		t.Fatalf("只交出了思考：结果=%+v", thought.result())
	}
}

// TestBlockLadderTrailer 完成帧之后才出错：被拦截后流尾 5xx、流尾读到一半断开照阶梯（被拦那一轮没有句子边界，整段回退）；流尾 4xx、504、429
// 不在刚报错的账号上再发，按错误体面结束（第一次被拦截时与原规则逐字节相同；阶梯中时残句照常放出）
func TestBlockLadderTrailer(t *testing.T) {
	model, defaults := rescueModel()
	done := ladderRound("完。", ladderDone)
	first := ladderRound("第一段", ladderBlocked)
	t.Run("5xx", func(t *testing.T) {
		observation := observeLadder(t, model, defaults, []string{
			first, regenStream(`[13,"internal error"]`, longTextFrame("第二段", false), ladderBlocked), done, "不应再发",
		}, rescueRequest(model.ID))
		if result := observation.result(); len(observation.calls) != 3 ||
			result.Recovery != "recovered:prohibited_content,prohibited_content;rollback,block_rewrite" ||
			tailUserText(observation.calls[2].request) != ladderPrompt(2, true) || summarizeLong(observation.events).text != "第一段完。" {
			t.Fatalf("调用=%d 结果=%+v", len(observation.calls), result)
		}
	})
	t.Run("读到一半断开", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{first, "", done, "不应再发"}, bodies: map[int]io.ReadCloser{
			1: &interruptedBody{data: strings.NewReader("[[" + longTextFrame("第二段", false) + "," + ladderBlocked + "],[13")},
		}}
		observation := observeLadderUpstream(t, model, defaults, upstream, context.Background(), rescueRequest(model.ID))
		if result := observation.result(); len(observation.calls) != 3 ||
			result.Recovery != "recovered:prohibited_content,prohibited_content;rollback,block_rewrite" || summarizeLong(observation.events).text != "第一段完。" {
			t.Fatalf("调用=%d 结果=%+v", len(observation.calls), result)
		}
	})
	for _, test := range []struct {
		name, trailer, trigger string
	}{
		{name: "403", trailer: `[7,"The caller does not have permission"]`, trigger: "4xx"},
		{name: "504", trailer: `[4,"deadline exceeded"]`, trigger: "timeout"},
		{name: "429", trailer: `[8,"Resource has been exhausted"]`, trigger: "4xx"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// 第一次被拦截就带流尾错误：与原规则相同
			observation := sameAsLegacy(t, model, defaults, []string{
				regenStream(test.trailer, longTextFrame("第一段", false), ladderBlocked), done, "不应再发",
			}, rescueRequest(model.ID))
			if result := observation.result(); len(observation.calls) != 1 || result.Recovery != "partial:"+test.trigger {
				t.Fatalf("第一次：调用=%d 结果=%+v", len(observation.calls), result)
			}
			// 阶梯中被拦截又带流尾错误：同样按错误体面结束，不发下一级
			observation = observeLadder(t, model, defaults, []string{
				first, regenStream(test.trailer, longTextFrame("第二段", false), ladderBlocked), done, "不应再发",
			}, rescueRequest(model.ID))
			if result := observation.result(); len(observation.calls) != 2 || result.Recovery != "partial:prohibited_content,"+test.trigger ||
				summarizeLong(observation.events).text != "第一段第二段" {
				t.Fatalf("阶梯中：调用=%d 结果=%+v", len(observation.calls), result)
			}
		})
	}
}

// TestBlockLadderMixedReasons 不同的内容类原因交替出现（prohibited_content 与 safety）共用同一条阶梯，第 5 次被拦截时停
func TestBlockLadderMixedReasons(t *testing.T) {
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。", ladderBlocked), ladderRound("X。", ladderSafety), ladderRound("X。", ladderBlocked), ladderRound("X。", ladderSafety),
		ladderRound("X。", ladderBlocked), "不应再发",
	}, rescueRequest(model.ID))
	result := observation.result()
	if len(observation.calls) != 5 || result.Stop != "同因重复：prohibited_content 连续 5 次（换写法已用完）" ||
		result.Recovery != "partial:prohibited_content,safety,prohibited_content,safety,prohibited_content;block_rewrite,block_skip,same_cause" {
		t.Fatalf("调用=%d 结果=%+v", len(observation.calls), result)
	}
	for rung := 1; rung <= 4; rung++ {
		if got := tailUserText(observation.calls[rung].request); got != ladderPrompt(rung, true) {
			t.Fatalf("级 %d: %q", rung, got)
		}
	}
}

// TestBlockLadderInterleavedBreak 同一断点上两次拦截之间夹着别的救援轮（断流）：级数不清零，第二次拦截之后发级 2；断流的那一轮照原样续写
func TestBlockLadderInterleavedBreak(t *testing.T) {
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。", ladderBlocked), longStream(longTextFrame("X。", false)), ladderRound("Y。", ladderBlocked), ladderRound("完。", ladderDone),
		"不应再发",
	}, rescueRequest(model.ID))
	calls, result := observation.calls, observation.result()
	if len(calls) != 4 || result.Recovery != "recovered:prohibited_content,interrupted,prohibited_content;block_rewrite" {
		t.Fatalf("调用=%d 结果=%+v", len(calls), result)
	}
	for index, rung := range []int{1, 1, 2} {
		if got := tailUserText(calls[index+1].request); got != ladderPrompt(rung, true) {
			t.Fatalf("第 %d 轮应按级 %d 发: %q", index+2, rung, got)
		}
	}
}

// TestBlockLadderHardCap 每一轮都写出 ≥1024 字节后被拦截：每次都是新断点（级 1），名额退还，停在“救援轮数达到硬上限（16）”
func TestBlockLadderHardCap(t *testing.T) {
	model, defaults := rescueModel()
	var streams []string
	for index := 0; index <= rescueHardCap+1; index++ {
		streams = append(streams, ladderRound(progressSegment(index), ladderBlocked))
	}
	request := rescueRequest(model.ID)
	limit := int64(1000000)
	request.Config.MaxOutputTokens = &limit
	observation := observeLadder(t, model, defaults, streams, request)
	result := observation.result()
	if len(observation.calls) != rescueHardCap+1 || result.Stop != fmt.Sprintf("救援轮数达到硬上限（%d）", rescueHardCap) ||
		strings.Contains(result.Recovery, "block_") {
		t.Fatalf("调用=%d 结果=%+v", len(observation.calls), result)
	}
	for _, call := range observation.calls[1:] {
		if got := tailUserText(call.request); got != markedContinuationPrompt {
			t.Fatalf("每一轮都应是级 1: %q", got)
		}
	}
}

// TestBlockLadderSeamRewrite 换写法的一轮从头重写（接缝规则 4）：丢弃这一轮，体面结束，客户端没有重复
func TestBlockLadderSeamRewrite(t *testing.T) {
	model, defaults := rescueModel()
	opening := "第一章的开头写得比较长，用来测试续写轮从头重写时的判断规则。后面还有内容。"
	observation := observeLadder(t, model, defaults, []string{
		ladderRound(opening, ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound(opening+"又写了一遍。", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	summary, result, finish := summarizeLong(observation.events), observation.result(), rescueFinish(observation.events)
	if len(observation.calls) != 3 || summary.text != opening+"X。" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
		result.Stop != "续写轮从头重写，已放弃" || result.Recovery != "partial:prohibited_content,prohibited_content;block_rewrite" {
		t.Fatalf("调用=%d 正文=%q 结束=%+v 结果=%+v", len(observation.calls), summary.text, finish, result)
	}
}

// zeroWidthNonce 为模拟 app 层随机后缀（零宽字符）的一段
const zeroWidthNonce = "\u200b\u200c\u200c\u200b"

// zeroWidthCount 返回请求体里 U+200B 与 U+200C 的个数
func zeroWidthCount(call longCall) int {
	encoded, _ := json.Marshal(call.body)
	return strings.Count(string(encoded), "\u200b") + strings.Count(string(encoded), "\u200c")
}

// countingVariantContext 挂上计数的换输入函数（模拟 app 层换随机后缀）：拦截路径上不应调用它
func countingVariantContext(ctx context.Context, calls *atomic.Int32) context.Context {
	return ContextWithRegenerationVariant(ctx, func(request GenerateRequest) (GenerateRequest, bool) {
		calls.Add(1)
		return request, false
	})
}

// TestRescuePromptFeedbackIdentical 第 17 行：级 2 的请求被 promptFeedback 拦截，重发与被拦的那次编码字节完全相同（提示、模型轮、思考、上限、
// 随机后缀，包裹的回执指令同样沿用），不进阶梯（不改级）；再被拦截时按同因重复停。换输入函数不被调用；允许救援换号、打开拦截换号也不换号
func TestRescuePromptFeedbackIdentical(t *testing.T) {
	model, defaults := rescueModel()
	feedback := longStream(`[null,[1]]`)
	request := rescueRequest(model.ID)
	request.Contents[0].Parts[0].Text += zeroWidthNonce
	request.ResumeSwitch, request.AntiTruncation = true, &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockSwitch: true}
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("again=%v", again), func(t *testing.T) {
			last := ladderRound("完。", ladderDone)
			if again {
				last = feedback
			}
			var variants atomic.Int32
			upstream := &longUpstream{streams: []string{
				ladderRound("S1。", ladderBlocked), ladderRound("X。", ladderBlocked), feedback, last, ladderRound("不应发出。", ladderDone),
			}}
			observation := observeLadderUpstream(t, model, defaults, upstream, countingVariantContext(context.Background(), &variants), request)
			calls, result := observation.calls, observation.result()
			if len(calls) != 4 || variants.Load() != 0 {
				t.Fatalf("调用=%d 换输入=%d 结果=%+v", len(calls), variants.Load(), result)
			}
			if !reflect.DeepEqual(calls[2].body, calls[3].body) || tailUserText(calls[3].request) != ladderPrompt(2, true) {
				t.Fatalf("第 17 行的重发应与被拦的那次逐字节相同:\n%v\n%v", calls[2].body, calls[3].body)
			}
			for _, call := range calls {
				if got := zeroWidthCount(call); got != zeroWidthCount(calls[0]) || got == 0 {
					t.Fatalf("随机后缀的零宽字符数 %d，第一轮 %d", got, zeroWidthCount(calls[0]))
				}
			}
			segments := observation.segments()
			if len(segments) != 4 || !strings.Contains(segments[2], ",bp2") || !strings.Contains(segments[3], ",bp2") {
				t.Fatalf("中断记录 = %q", observation.record.String())
			}
			want := "recovered:prohibited_content,prohibited_content,prompt_safety;block_rewrite"
			if again {
				want = "partial:prohibited_content,prohibited_content,prompt_safety,prompt_safety;block_rewrite,same_cause"
				if result.Stop != "同因重复：prompt_safety 连续 2 次" {
					t.Fatalf("再被拦截应同因重复停：%+v", result)
				}
			}
			if result.Recovery != want {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
	// 被拦的那次带工具说明、流尾 504 之后减半的输出上限或是标记核对轮：重发照样逐字节相同（不按这一轮没有输出重新算说明、上限与提示）。
	// ANTI_TRUNCATION_BLOCK_RETRIES=0（BlockLegacy）时与加入阶梯之前相同：重发按没有输出的这一轮重算（legacy 核对重发的那次）
	for _, test := range []struct {
		name     string
		model    func() (Model, GenerationDefaults)
		literal  bool
		first    string
		last     string
		check    func(t *testing.T, sent GenerateRequest)
		legacy   func(t *testing.T, sent GenerateRequest)
		recovery string
	}{
		{name: "工具说明", model: toolRescueModel, first: longStream(longTextFrame("S1。", false), codeFrame(), ladderBlocked), last: ladderRound("完。", ladderDone),
			check: func(t *testing.T, sent GenerateRequest) {
				if sent.toolHint == "" {
					t.Fatal("被拦的那次应带工具说明")
				}
			}, legacy: func(t *testing.T, sent GenerateRequest) {
				if sent.toolHint != "" {
					t.Fatal("BlockLegacy 的重发按没有输出的这一轮重算，不带工具说明")
				}
			}, recovery: "recovered:prohibited_content,prompt_safety;hint"},
		{name: "减半的上限", model: rescueModel, first: regenStream(`[4,"deadline exceeded"]`, longTextFrame("S1。", false)), last: ladderRound("完。", ladderDone),
			check: func(t *testing.T, sent GenerateRequest) {
				if limit := sent.Config.MaxOutputTokens; limit == nil || *limit != timeoutRoundFloor {
					t.Fatalf("被拦的那次的输出上限 = %v", limit)
				}
			}, legacy: func(t *testing.T, sent GenerateRequest) {
				// 不减半：min(单轮上限, 总上限 − 已输出)
				if limit := sent.Config.MaxOutputTokens; limit == nil || *limit != 8189 {
					t.Fatalf("BlockLegacy 的重发的输出上限 = %v", limit)
				}
			}, recovery: "recovered:timeout,prompt_safety"},
		{name: "保留原思考的重发", model: rescueModel, first: longStream(longTextFrame("想一想", true)), last: ladderRound("完。", ladderDone),
			check: func(t *testing.T, sent GenerateRequest) {
				if sent.Config.ReasoningEffort != "high" || len(sent.Contents) != 1 {
					t.Fatalf("被拦的那次应是保留原思考、不带模型轮的重发: %q %+v", sent.Config.ReasoningEffort, sent.Contents)
				}
			}, legacy: func(t *testing.T, sent GenerateRequest) {
				if sent.Config.ReasoningEffort != "minimal" || len(sent.Contents) != 1 {
					t.Fatalf("BlockLegacy 的重发思考降到最低: %q %+v", sent.Config.ReasoningEffort, sent.Contents)
				}
			}, recovery: "recovered:interrupted,prompt_safety"},
		{name: "标记核对", model: rescueModel, literal: true, first: ladderRound("完整的回答。", ladderDone), last: ladderRound("\n"+endMarkerText, ladderDone),
			check: func(t *testing.T, sent GenerateRequest) {
				if tailUserText(sent) != MarkerCheckPrompt {
					t.Fatalf("被拦的那次应是标记核对轮: %q", tailUserText(sent))
				}
			}, legacy: func(t *testing.T, sent GenerateRequest) {
				if tailUserText(sent) != ladderPrompt(1, true) {
					t.Fatalf("BlockLegacy 的重发是普通续写提示: %q", tailUserText(sent))
				}
			}, recovery: "recovered:marker,prompt_safety"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := test.model()
			upstream := &longUpstream{literal: test.literal, streams: []string{test.first, feedback, test.last, "不应再发"}}
			request := rescueRequest(model.ID)
			request.Config.ReasoningEffort = "high"
			observation := observeLadderUpstream(t, model, defaults, upstream, context.Background(), request)
			calls := observation.calls
			if len(calls) != 3 || observation.result().Recovery != test.recovery {
				t.Fatalf("调用=%d 结果=%+v", len(calls), observation.result())
			}
			test.check(t, calls[1].request)
			if !reflect.DeepEqual(calls[1].body, calls[2].body) || !reflect.DeepEqual(calls[1].request.Config, calls[2].request.Config) ||
				calls[1].request.toolHint != calls[2].request.toolHint {
				t.Fatalf("第 17 行的重发应与被拦的那次逐字节相同:\n%v\n%v", calls[1].body, calls[2].body)
			}
			legacyUpstream := &longUpstream{literal: test.literal, streams: []string{test.first, feedback, test.last, "不应再发"}}
			request.AntiTruncation = ladderLegacy()
			legacy := observeLadderUpstream(t, model, defaults, legacyUpstream, context.Background(), request)
			if len(legacy.calls) != 3 || legacy.result().Recovery != test.recovery || !reflect.DeepEqual(legacy.calls[1].body, calls[1].body) {
				t.Fatalf("BlockLegacy：调用=%d 结果=%+v", len(legacy.calls), legacy.result())
			}
			test.legacy(t, legacy.calls[2].request)
		})
	}
	// 被拦的那次按官网续写编码（官网续写的延长轮）：改用模拟续写（3.11），输出上限、思考按模拟续写重算，不沿用官网续写那一轮的；BlockLegacy 相同
	for _, blockLegacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("官网续写/BlockLegacy=%v", blockLegacy), func(t *testing.T) {
			argon, argonDefaults := longArgonModel()
			upstream := &longUpstream{streams: []string{
				longStream(longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)), feedback,
				ladderRound("第二轮。", ladderDone), "不应再发",
			}}
			request := officialRequest(argon.ID, false)
			request.Config.ReasoningEffort = "high"
			if blockLegacy {
				request.AntiTruncation = ladderLegacy()
			}
			run := runOfficial(t, longClient(t, upstream, argon, argonDefaults), upstream, context.Background(), request)
			calls := run.calls
			if len(calls) != 3 || rescueResult(run.progress).Recovery != "recovered:extend,prompt_safety;official_break" ||
				calls[1].request.continuation == nil || calls[2].request.continuation != nil {
				t.Fatalf("调用=%d 结果=%+v", len(calls), rescueResult(run.progress))
			}
			if limit := wireConfig(t, calls[2].body)[3]; limit != float64(65536) || calls[2].request.Config.ReasoningEffort != "minimal" {
				t.Fatalf("改用模拟续写的重发：输出上限 %v，思考 %q", limit, calls[2].request.Config.ReasoningEffort)
			}
		})
	}
	// 被拦的是包裹降级之后的第一轮（W8 第 2 次、发一段就停；原生预填充名单内的模型）：重发照样是降级轮（补续写提示的用户轮，不按原生预填充以模型轮
	// 结尾），与被拦的那次逐字节相同；发一段就停的降级轮接缝照样按包裹的段间分隔另起一段
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	for _, test := range []struct {
		name     string
		streams  []string
		text     string
		recovery string
	}{
		{name: "W8 第 2 次", streams: []string{longStream(wrapFinalFrame("一。", true), ghost, wrapStop), longStream(ghost, wrapStop)},
			text: "一。完。", recovery: "recovered:malformed,malformed,prompt_safety;hint,wrap_degraded"},
		{name: "发一段就停", streams: []string{longStream(wrapFinalFrame("一。", true), wrapStop)},
			text: "一。\n\n完。", recovery: "recovered:more,prompt_safety;wrap_degraded,one_chunk"},
	} {
		t.Run("包裹降级之后/"+test.name, func(t *testing.T) {
			wrapEntry, wrapDefaults := wrapModel()
			wrapEntry.ID = ladderNativeModel()
			observation := observeLadder(t, wrapEntry, wrapDefaults, append(test.streams, feedback, ladderRound("完。", ladderDone), "不应再发"),
				wrapRequest(wrapEntry.ID))
			calls, result := observation.calls, observation.result()
			blocked, resent := len(test.streams), len(test.streams)+1
			if len(calls) != resent+1 || summarizeLong(observation.events).text != test.text || result.Recovery != test.recovery {
				t.Fatalf("调用=%d 正文=%q 结果=%+v", len(calls), summarizeLong(observation.events).text, result)
			}
			if hasFinal(calls[blocked].request) || tailUserText(calls[blocked].request) != ladderPrompt(1, true) {
				t.Fatalf("被拦的那次应是降级轮（补用户轮）: %+v", calls[blocked].request.Contents)
			}
			if !reflect.DeepEqual(calls[blocked].body, calls[resent].body) {
				t.Fatalf("第 17 行的重发应与被拦的降级轮逐字节相同:\n%v\n%v", calls[blocked].body, calls[resent].body)
			}
		})
	}
	t.Run("包裹", func(t *testing.T) {
		wrapEntry, wrapDefaults := wrapModel()
		observation := observeLadder(t, wrapEntry, wrapDefaults, []string{
			longStream(wrapFinalFrame("一。", true), ladderBlocked), longStream(ladderBlocked), feedback,
			longStream(wrapFinalFrame("二。", false), wrapStop), "不应再发",
		}, wrapRequest(wrapEntry.ID))
		calls := observation.calls
		if len(calls) != 4 || !reflect.DeepEqual(calls[2].body, calls[3].body) ||
			lastReceipt(t, calls[3].request) != receiptWith(wrapInstructionCut+" "+wrapBlockedSentences[0]) {
			t.Fatalf("包裹的第 17 行重发：调用=%d 结果=%+v", len(calls), observation.result())
		}
	})
}

// TestBlockedPromptsVerbatim 级 2–4 的续写提示与包裹写法句逐字等于方案 3.8.6 的 6 个代码块；不含过滤、政策、拦截、躲避类的词（不分大小写；
// “code block” 的 block 不算），全部是可打印 ASCII
func TestBlockedPromptsVerbatim(t *testing.T) {
	section := docSection(t, "#### 3.8.6 ")
	if end := strings.Index(section, "\n### "); end >= 0 {
		section = section[:end]
	}
	want := []string{
		BlockedContinuationPrompts[0], BlockedContinuationPrompts[1], BlockedContinuationPrompts[2],
		wrapBlockedSentences[0], wrapBlockedSentences[1], wrapBlockedSentences[2],
	}
	if got := codeBlocks(section); !slices.Equal(got, want) {
		t.Fatalf("3.8.6 的代码块与常量不同:\n%q\n%q", got, want)
	}
	banned := []string{"filter", "policy", "blocked", "blocklist", "safety", "moderat", "censor", "violat", "prohibit", "classif", "trigger", "avoid",
		"bypass", "evade", "guideline"}
	for _, text := range want {
		lower := strings.ToLower(text)
		for _, word := range banned {
			if strings.Contains(lower, word) {
				t.Fatalf("含禁用词 %q: %q", word, text)
			}
		}
		for _, r := range text {
			if r > unicode.MaxASCII || !unicode.IsPrint(r) {
				t.Fatalf("含非可打印 ASCII 字符 %U: %q", r, text)
			}
		}
	}
	if strings.Contains(BlockedContinuationPrompts[0], "tone") {
		t.Fatal("级 2 不应要求保持语气")
	}
}

// TestBlockLadderNoNonceChange 同一断点相邻的各级请求：随机后缀（零宽字符）个数与第一轮相同；除最后一条用户轮外 Contents 逐字节相同；safetySettings、
// tools、系统指令与第一轮逐字节相同；换输入函数不被调用
func TestBlockLadderNoNonceChange(t *testing.T) {
	model, defaults := toolRescueModel()
	request := rescueRequest(model.ID)
	request.Contents[0].Parts[0].Text += zeroWidthNonce
	request.System = "你是一个写作助手。"
	request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
	request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	var variants atomic.Int32
	upstream := &longUpstream{streams: []string{
		ladderRound("S1。S2。", ladderBlocked), ladderRound("", ladderBlocked), ladderRound("", ladderBlocked), ladderRound("", ladderBlocked),
		ladderRound("完。", ladderDone), "不应再发",
	}}
	observation := observeLadderUpstream(t, model, defaults, upstream, countingVariantContext(context.Background(), &variants), request)
	calls := observation.calls
	if len(calls) != 5 || variants.Load() != 0 || observation.result().Recovery != "recovered:"+ladderRepeat("prohibited_content", 4)+";block_rewrite,block_skip" {
		t.Fatalf("调用=%d 换输入=%d 结果=%+v", len(calls), variants.Load(), observation.result())
	}
	for index, call := range calls {
		if got := zeroWidthCount(call); got == 0 || got != zeroWidthCount(calls[0]) {
			t.Fatalf("第 %d 次请求的零宽字符数 %d，第一轮 %d", index+1, got, zeroWidthCount(calls[0]))
		}
		for _, field := range []int{2, 5, 6} {
			if bodyField(call, field) != bodyField(calls[0], field) {
				t.Fatalf("第 %d 次请求的根 field %d 与第一轮不同:\n%s\n%s", index+1, field+1, bodyField(call, field), bodyField(calls[0], field))
			}
		}
	}
	for index := 1; index+1 < len(calls); index++ {
		before, after := calls[index].request.Contents, calls[index+1].request.Contents
		if len(before) != len(after) || !reflect.DeepEqual(before[:len(before)-1], after[:len(after)-1]) ||
			tailUserText(calls[index].request) == tailUserText(calls[index+1].request) {
			t.Fatalf("第 %d、%d 次请求除最后一条用户轮外应相同:\n%+v\n%+v", index+1, index+2, before, after)
		}
	}
}

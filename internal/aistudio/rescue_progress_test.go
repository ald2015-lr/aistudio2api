package aistudio

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// 有明显进展的救援（docs/anti-truncation.md 3.4 护栏、3.14.2）：救援轮写出 rescueProgressBytes 以上的新正文时，之后再以同一类断流或
// other/unspecified 结束不算同因重复、并退还它占的救援名额（每请求合计不超过 rescueHardCap）；ANTI_TRUNCATION_BLOCK_RETRIES=0 时同一上游拦截原因
// 连续 2 次照样停，内容类拦截按拦截救援阶梯（有进展的一轮之后是新断点，回到级 1）。
// 流尾 504 交出后续写 1 轮、这一轮输出上限减半（不低于 timeoutRoundFloor），写到减半的上限照样延长

// progressSegment 返回一段超过 rescueProgressBytes 的正文
func progressSegment(index int) string {
	return strings.Repeat(fmt.Sprintf("第%d段正文。", index), rescueProgressBytes/16+1)
}

func TestRescueProgressSameCause(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name     string
		streams  []string
		rounds   int
		legacy   bool
		calls    int
		stop     string
		recovery string
	}{
		{name: "同一类断流有进展照常续写", streams: []string{
			longStream(longTextFrame(progressSegment(1), false)), longStream(longTextFrame(progressSegment(2), false)),
			longStream(longTextFrame(progressSegment(3), false)), stop,
		}, calls: 4, recovery: "recovered:interrupted,interrupted,interrupted"},
		{name: "有进展之后没有进展再断就停", streams: []string{
			longStream(longTextFrame(progressSegment(1), false)), longStream(longTextFrame(progressSegment(2), false)),
			longStream(longTextFrame("短的一段", false)), stop,
		}, calls: 3, stop: "同因重复：流中断（流结束前没有完成帧） 连续 2 次", recovery: "partial:interrupted,interrupted,interrupted;same_cause"},
		{name: "other 有进展再出现照常续写", streams: []string{
			longStream(longTextFrame(progressSegment(1), false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame(progressSegment(2), false), longFinishFrame(5, "", 10, 5, 15)), stop,
		}, calls: 3, recovery: "recovered:other,other"},
		{name: "other 没有进展再出现就停", streams: []string{
			longStream(longTextFrame(progressSegment(1), false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame("短的一段", false), longFinishFrame(5, "", 10, 5, 15)), stop,
		}, calls: 2, stop: "同因重复：other ×2", recovery: "partial:other,other;same_cause"},
		{name: "同一拦截原因有进展也连续 2 次就停（BlockLegacy）", legacy: true, streams: []string{
			longStream(longTextFrame(progressSegment(1), false), longFinishFrame(3, "", 10, 5, 15)),
			longStream(longTextFrame(progressSegment(2), false), longFinishFrame(3, "", 10, 5, 15)), stop,
		}, calls: 2, stop: "同因重复：safety 连续 2 次", recovery: "partial:safety,safety;same_cause"},
		// 拦截救援阶梯（3.14.6）：写出明显进展的一轮之后再被拦截是新断点，回到级 1 原样续写（不换写法），照常续写
		{name: "内容类拦截有进展是新断点", streams: []string{
			longStream(longTextFrame(progressSegment(1), false), longFinishFrame(3, "", 10, 5, 15)),
			longStream(longTextFrame(progressSegment(2), false), longFinishFrame(3, "", 10, 5, 15)), stop,
		}, calls: 3, recovery: "recovered:safety,safety"},
		{name: "有进展的救援轮退还名额", rounds: 1, streams: []string{
			longStream(longTextFrame(progressSegment(1), false)), longStream(longTextFrame(progressSegment(2), false)),
			longStream(longTextFrame(progressSegment(3), false)), stop,
		}, calls: 4, recovery: "recovered:interrupted,interrupted,interrupted"},
		{name: "没有进展的救援轮照占名额", rounds: 1, streams: []string{
			longStream(longTextFrame(progressSegment(1), false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame("短的一段", false)), stop,
		}, calls: 2, stop: "救援轮数已用完（1）", recovery: "partial:other,interrupted"},
		{name: "名额为 0 不救援", rounds: -1, streams: []string{longStream(longTextFrame(progressSegment(1), false)), stop},
			calls: 1, stop: "救援轮数已用完（0）", recovery: "partial:interrupted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			request := rescueRequest(model.ID)
			// 有进展的轮次写得多：总上限放大，免得剩余额度护栏先到
			limit := int64(1000000)
			request.Config.MaxOutputTokens = &limit
			if test.rounds != 0 {
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: max(test.rounds, 0)}
			}
			if test.legacy {
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockLegacy: true}
			}
			_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			result := rescueResult(progress)
			if len(calls) != test.calls || result.Stop != test.stop || result.Recovery != test.recovery {
				t.Fatalf("调用=%d 结果 stop=%q recovery=%q，期望 %d 次、%q、%s", len(calls), result.Stop, result.Recovery, test.calls, test.stop, test.recovery)
			}
		})
	}
}

// TestRescueHardCap 有明显进展的救援轮退还名额，但每请求合计不超过 rescueHardCap 轮
func TestRescueHardCap(t *testing.T) {
	model, defaults := rescueModel()
	streams := make([]string, 0, rescueHardCap+2)
	for index := 0; index <= rescueHardCap+1; index++ {
		streams = append(streams, longStream(longTextFrame(progressSegment(index), false)))
	}
	upstream := &longUpstream{streams: streams}
	request := rescueRequest(model.ID)
	limit := int64(1000000)
	request.Config.MaxOutputTokens = &limit
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	result := rescueResult(progress)
	wantStop := fmt.Sprintf("救援轮数达到硬上限（%d）", rescueHardCap)
	if len(calls) != rescueHardCap+1 || result.Stop != wantStop || !strings.HasPrefix(result.Recovery, "partial:interrupted,") {
		t.Fatalf("调用=%d 结果 stop=%q recovery=%q，期望 %d 次、%q", len(calls), result.Stop, result.Recovery, rescueHardCap+1, wantStop)
	}
	if finish := rescueFinish(events); finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
		t.Fatalf("结束 = %+v", finish)
	}
}

// TestRescueTimeout 流尾 504（交出后）续写 1 轮，这一轮的输出上限减半；写到减半的上限、总上限还没到时照样延长（只救援的计划也是）；
// 再次 504 就停；交出前的 504 照旧原样交回
func TestRescueTimeout(t *testing.T) {
	model, defaults := rescueModel()
	timeout := func(text string) string { return regenStream(`[4,"deadline exceeded"]`, longTextFrame(text, false)) }
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	t.Run("续写 1 轮、上限减半", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{timeout("第一段"), stop}}
		_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		if result := rescueResult(progress); len(calls) != 2 || result.Recovery != "recovered:timeout" {
			t.Fatalf("调用=%d 结果 stop=%q recovery=%q", len(calls), result.Stop, result.Recovery)
		}
		if got := calls[1].request.Config.MaxOutputTokens; got == nil || *got != timeoutRoundFloor {
			t.Fatalf("续写轮的输出上限 = %v，期望 %d", got, timeoutRoundFloor)
		}
	})
	t.Run("写到减半的上限照样延长", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			timeout("第一段"), longStream(longTextFrame("第二段", false), longFinishFrame(2, "", 10, timeoutRoundFloor, timeoutRoundFloor+10)), stop,
		}}
		_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		if result := rescueResult(progress); len(calls) != 3 || result.Recovery != "recovered:timeout,extend" {
			t.Fatalf("调用=%d 结果 stop=%q recovery=%q", len(calls), result.Stop, result.Recovery)
		}
		if got := calls[2].request.Config.MaxOutputTokens; got == nil || *got <= 0 || *got > 8192-timeoutRoundFloor {
			t.Fatalf("延长轮的输出上限 = %v，期望剩余额度以内", got)
		}
	})
	t.Run("写到单轮上限还要延长时流尾 504", func(t *testing.T) {
		// 能延长的计划（总上限 20000）：第一轮写到单轮上限 8192 之后流尾 504，按 504 续写 1 轮，上限为剩余额度与单轮上限的较小者减半
		upstream := &longUpstream{streams: []string{
			regenStream(`[4,"deadline exceeded"]`, longTextFrame("第一段", false), longFinishFrame(2, "", 10, 8192, 8202)), stop,
		}}
		request := longRequest(model.ID, true)
		request.LongOutputDefaultTokens = 20000
		_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if result := rescueResult(progress); len(calls) != 2 || result.Recovery != "recovered:timeout" {
			t.Fatalf("调用=%d 结果 stop=%q recovery=%q", len(calls), result.Stop, result.Recovery)
		}
		if got := calls[1].request.Config.MaxOutputTokens; got == nil || *got != 4096 {
			t.Fatalf("续写轮的输出上限 = %v，期望 4096", got)
		}
	})
	t.Run("再次 504 就停", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{timeout("第一段"), timeout(progressSegment(2)), stop}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		result := rescueResult(progress)
		if len(calls) != 2 || result.Stop != "流尾 504 已续写过一次" || result.Recovery != "partial:timeout,timeout;same_cause" {
			t.Fatalf("调用=%d 结果 stop=%q recovery=%q", len(calls), result.Stop, result.Recovery)
		}
		if finish := rescueFinish(events); finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
			t.Fatalf("结束 = %+v", finish)
		}
	})
}

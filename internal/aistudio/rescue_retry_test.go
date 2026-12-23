package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// 救援轮因传输失败没写出正文时同一轮原样再发（docs/anti-truncation.md 3.4 的“无进展”，rescue.go 的 emptyRetry），与续写的一轮在发送时网络断开按断流
// 处理（classifyRound）的测试：断流、流尾 5xx、静默、浏览器无回应都再发，最多连续 2 次、各占一轮救援名额；再发的请求整个请求体与没写出正文的那一轮
// 逐字节相同（阶梯各级、核对轮、包裹回执等）；同一类断流连续 2 次、504、空闲期限、4xx、MALFORMED_RESPONSE 之后与请求已经不同的情形不再发。
// 假上游按调用顺序返回写好的响应，不联网

// 续写一轮发送时的网络错误（生产的文字：camoufoxnative 的页面错误、控制连接断开与命令超时，经 doProtected 加上“发送 AI Studio …: ”）
var (
	sendNetwork = errors.New("TypeError: NetworkError when attempting to fetch resource.")
	sendReset   = errors.New("read tcp 127.0.0.1:50000->127.0.0.1:443: read: connection reset by peer")
	sendBroken  = errors.New("BiDi 连接已断开: websocket: close 1006 (abnormal closure): unexpected EOF")
	sendStall   = fmt.Errorf("浏览器发送受保护请求: BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded)
	send503     = &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 13, Message: "internal error"}
	// send400 的说明里带着断开类的字样：已有上游状态的错误按状态分类，不看文字
	send400 = &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Invalid argument: connection closed."}
)

// retryBlocked、retryDone 为写出 text 后被内容拦截、写完的一轮；retryEOF、retryReset 为零字节就干净结束、连接重置的一轮；retryFail 为发送失败的一轮
func retryBlocked(text string) parityRound {
	chunks := []parityChunk{pFinish("PROHIBITED_CONTENT")}
	if text != "" {
		chunks = []parityChunk{pText(text), pFinish("PROHIBITED_CONTENT")}
	}
	return parityRound{chunks: chunks}
}

func retryDone(text string) parityRound {
	return parityRound{chunks: []parityChunk{pText(text), pFinish("STOP")}}
}

func retryFail(err error) parityRound { return parityRound{fail: err} }

var (
	retryEOF   = parityRound{end: "empty:eof"}
	retryReset = parityRound{end: "empty:reset"}
)

// retryLine 为第 round 轮没写出正文、同一轮再发时写的一行
func retryLine(round int, label string, count int) string {
	return fmt.Sprintf("抗截断 | 第 %d 轮没有写出正文（%s），同一轮再发一次 | 连续第 %d 次", round, label, count)
}

// resentCheck 核对恰好下标（从 0 计）在 resent 里的请求与上一次整个请求体逐字节相同，其他各次都不同；再发的说明写了同样多行
func resentCheck(resent ...int) func(t *testing.T, channel string, result parityRunResult) {
	return func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		for index := 1; index < len(result.calls); index++ {
			same := result.calls[index].raw == result.calls[index-1].raw
			if same != slices.Contains(resent, index) {
				t.Fatalf("第 %d 次与上一次的请求体相同=%v，期望再发的为 %v\n%s\n%s", index+1, same, resent, result.calls[index-1].raw, result.calls[index].raw)
			}
		}
		if lines := result.infos.matching("同一轮再发一次"); len(lines) != len(resent) {
			t.Fatalf("再发的说明 = %q，期望 %d 行", lines, len(resent))
		}
	}
}

// checks 依次调用各个核对
func checks(list ...func(t *testing.T, channel string, result parityRunResult)) func(t *testing.T, channel string, result parityRunResult) {
	return func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		for _, check := range list {
			check(t, channel, result)
		}
	}
}

// retryLines 核对再发的说明逐行相同
func retryLines(want ...string) func(t *testing.T, channel string, result parityRunResult) {
	return func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		if lines := result.infos.matching("同一轮再发一次"); !slices.Equal(lines, want) {
			t.Fatalf("再发的说明 = %q，期望 %q", lines, want)
		}
	}
}

// retryPrefixes 把每个情形另复制一份只带 full-、不包裹的，期望相同
func retryPrefixes(cases []parityCase) []parityCase {
	out := slices.Clone(cases)
	for _, test := range cases {
		full := test
		full.name += "（full-）"
		full.modify = chained(test.modify, tailFull(false))
		out = append(out, full)
	}
	return out
}

// TestRescueEmptyRetry 救援轮因传输失败没写出正文：换了一种断流就把同一轮原样再发（断流后 5xx、5xx 后断流、拦截后断流），最多连续 2 次；同一类断流连续
// 第 2 次照旧停；有一轮写出正文后重新计数。每次再发各占一轮救援名额，写一行说明，recovery 只加一个 break_retry。long- 与 full- 在三个通道上相同
func TestRescueEmptyRetry(t *testing.T) {
	const noProgress = "无进展（救援轮没有新的正文）"
	// written 为救援轮写出的一段（超过“同一位置反复断”的 64 字节，不到退还名额的 1KB）
	written := strings.Repeat("她把伞收好，沿着河边慢慢往回走。", 2)
	partial := func(calls int, recovery string) parityExpect {
		return parityExpect{calls: calls, text: "第一段", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: recovery, stop: noProgress}
	}
	broken := parityRound{chunks: []parityChunk{pText("第一段")}}
	runParityCases(t, retryPrefixes([]parityCase{
		{name: "断流后 503", rounds: []parityRound{broken, retryFail(send503), retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"},
			check: checks(resentCheck(2), retryLines(retryLine(2, "流尾 HTTP 503", 1)))},
		{name: "5xx 后断流", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}, end: "trailer:13"}, retryEOF, retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"},
			check: resentCheck(2)},
		{name: "拦截后断流", rounds: []parityRound{retryBlocked("第一段"), retryReset, retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:prohibited_content,interrupted;break_retry"},
			check: checks(resentCheck(2), retryLines(retryLine(2, "流中断（连接重置）", 1)))},
		{name: "拦截后浏览器无回应", rounds: []parityRound{retryBlocked("第一段"), {end: "empty:stall"}, retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:prohibited_content,stall;break_retry"},
			check: checks(resentCheck(2), retryLines(retryLine(2, "流中断（浏览器无回应）", 1)))},
		{name: "只有思考就断开", rounds: []parityRound{retryBlocked("第一段"), {chunks: []parityChunk{pThought("想一想")}}, retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:prohibited_content,interrupted;break_retry"},
			check: resentCheck(2)},
		{name: "同一类断流连续 2 次", rounds: []parityRound{broken, {end: ""}, retryDone("不应发出")},
			want: partial(2, "partial:interrupted,interrupted"), check: resentCheck()},
		{name: "再发后同一类断流", rounds: []parityRound{retryBlocked("第一段"), retryReset, retryReset, retryDone("不应发出")},
			want: partial(3, "partial:prohibited_content,interrupted,interrupted;break_retry"), check: resentCheck(2)},
		{name: "连续三种断流", rounds: []parityRound{retryBlocked("第一段"), retryReset, retryFail(send503), {end: "empty:stall"}, retryDone("不应发出")},
			want:  partial(4, "partial:prohibited_content,interrupted,interrupted,stall;break_retry"),
			check: checks(resentCheck(2, 3), retryLines(retryLine(2, "流中断（连接重置）", 1), retryLine(3, "流尾 HTTP 503", 2)))},
		{name: "写出正文后重新计数", noUnary: true, rounds: []parityRound{
			retryBlocked("第一段"), retryReset, retryFail(send503), {chunks: []parityChunk{pText(written)}, end: "reset"}, retryEOF, retryDone("写完。"),
		},
			want: parityExpect{calls: 6, text: "第一段" + written + "写完。", finish: "stop",
				recovery: "recovered:prohibited_content,interrupted,interrupted,interrupted,interrupted;break_retry"},
			check: checks(resentCheck(2, 3, 5), retryLines(
				retryLine(2, "流中断（连接重置）", 1), retryLine(3, "流尾 HTTP 503", 2), retryLine(5, "流中断（帧中途 EOF）", 1)))},
	}))
}

// TestRescueEmptyRetryBody 再发的请求与没写出正文的那一轮整个请求体逐字节相同，不论那一轮是哪一种：拦截救援阶梯第 1、2 级（再发不动阶梯，之后再被
// 拦截才进下一级）、标记核对、合并的结尾核对、结尾核对（P2，再发的那一轮才记核对的结局）、包裹的回执续接、包裹核对与阶梯写法句、包裹降级之后的第一轮
// （接缝照样另起一段）、504 之后减半的上限（再发的那一轮写满它时照样延长）、加了工具说明的续写轮（还没有正文时的重发见 TestRescueEmptyRetryThoughts）
func TestRescueEmptyRetryBody(t *testing.T) {
	stop := pFinish("STOP")
	lastUser := func(want string, indexes ...int) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			for _, index := range indexes {
				if got := lastContents(result.calls[index].request, 1)[0]; got != "user:"+want {
					t.Fatalf("第 %d 次的最后一条用户轮 = %q，期望 %q", index+1, got, want)
				}
			}
		}
	}
	// modes 核对各轮写进日志的方式（从第 2 轮起）
	modes := func(want ...string) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			var got []string
			for _, item := range progressStages(result.progress, ContinuationSending) {
				got = append(got, item.Mode)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("各轮的方式 = %q，期望 %q", got, want)
			}
		}
	}
	limits := func(want int64, indexes ...int) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			for _, index := range indexes {
				if limit := result.calls[index].request.Config.MaxOutputTokens; limit == nil || *limit != want {
					t.Fatalf("第 %d 次的输出上限 = %v，期望 %d", index+1, limit, want)
				}
			}
		}
	}
	runParityCases(t, retryPrefixes([]parityCase{
		{name: "阶梯第 1 级", rounds: []parityRound{retryBlocked("第一段"), retryEOF, retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:prohibited_content,interrupted;break_retry"},
			check: checks(resentCheck(2), lastUser(ladderPrompt(1, true), 1, 2), modes(ContinuationRescueBreak, ContinuationRescueBreak))},
		{name: "阶梯第 2 级", rounds: []parityRound{retryBlocked("第一段"), retryBlocked(""), retryFail(send503), retryBlocked(""), retryDone("第二段")},
			want: parityExpect{calls: 5, text: "第一段第二段", finish: "stop",
				recovery: "recovered:prohibited_content,prohibited_content,interrupted,prohibited_content;block_rewrite,break_retry"},
			check: checks(resentCheck(3), lastUser(ladderPrompt(2, true), 2, 3), lastUser(ladderPrompt(3, true), 4))},
		{name: "标记核对", literal: true, rounds: []parityRound{retryDone("完整的回答。"), retryReset, retryDone(endMarkerText)},
			want:  parityExpect{calls: 3, text: "完整的回答。", finish: "stop", recovery: "recovered:marker,interrupted;break_retry"},
			check: checks(resentCheck(2), lastUser(MarkerCheckPrompt, 1, 2), modes(ContinuationRescueMarker, ContinuationRescueMarker))},
		{name: "合并的结尾核对", literal: true, rounds: []parityRound{tailStop(tailU), retryFail(send503), tailStop("```\n" + endMarkerText)},
			want:  parityExpect{calls: 3, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence,interrupted;tail_merged,break_retry,tail_closed"},
			check: checks(resentCheck(2), lastUser(tailFencePrompt, 1, 2), modes(ContinuationRescueShape, ContinuationRescueShape))},
		{name: "结尾核对", literal: true, rounds: []parityRound{tailURound(), retryReset, tailStop("```\n" + endMarkerText)},
			want:  parityExpect{calls: 3, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence,interrupted;break_retry,tail_closed"},
			check: checks(resentCheck(2), lastUser(tailFencePrompt, 1, 2), modes(ContinuationRescueShape, ContinuationRescueShape))},
		{name: "504 之后减半的上限", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}, end: "trailer:4"}, retryEOF, retryDone("第二段")},
			want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:timeout,interrupted;break_retry"},
			check: checks(resentCheck(2), limits(4096, 1, 2))},
		{name: "减半的一轮再发后写满", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}, end: "trailer:4"}, retryReset,
			{chunks: []parityChunk{{text: "第二段", usage: [3]int64{10, 4094, 4104}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 4094, 4104}}}}, retryDone("第三段")},
			want:  parityExpect{calls: 4, text: "第一段第二段第三段", finish: "stop", recovery: "recovered:timeout,interrupted,extend;break_retry"},
			check: checks(resentCheck(2), limits(4096, 1, 2))},
		{name: "加了工具说明", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pFinish("MALFORMED_FUNCTION_CALL")}}, retryFail(send503), retryDone("第二段")},
			want: parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:malformed,interrupted;hint,break_retry"},
			check: checks(resentCheck(2), func(t *testing.T, channel string, result parityRunResult) {
				if !strings.Contains(result.calls[2].request.toolHint, toolUnavailableHint) {
					t.Fatalf("再发的一轮应带同样的工具说明：%q", result.calls[2].request.toolHint)
				}
			})},
	}))
	undecided := pCalls(parityFunc{name: wrapFunctionName, args: `{"content":"第一段"}`})
	runWrapParityCases(t, []parityCase{
		{name: "包裹/回执续接", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("第一段", true)}, end: "drop"}, retryFail(send503), {chunks: []parityChunk{pFinal("第二段", false), stop}},
		}, want: parityExpect{calls: 3, text: "第一段\n\n第二段", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"},
			check: checks(resentCheck(2), receiptCheck(1, receiptWith(wrapInstructionCut)), receiptCheck(2, receiptWith(wrapInstructionCut)))},
		{name: "包裹/核对", rounds: []parityRound{{chunks: []parityChunk{undecided, stop}}, retryEOF, {chunks: []parityChunk{pFinal("", false), stop}}},
			want:  parityExpect{calls: 3, text: "第一段", finish: "stop", recovery: "recovered:marker,interrupted;break_retry"},
			check: checks(resentCheck(2), receiptCheck(2, receiptWith(wrapInstructionCheck)), modes(ContinuationWrapCheck, ContinuationWrapCheck))},
		{name: "包裹/阶梯第 2 级", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("第一段", true), pFinish("PROHIBITED_CONTENT")}}, retryBlocked(""), retryReset, {chunks: []parityChunk{pFinal("第二段", false), stop}},
		}, want: parityExpect{calls: 4, text: "第一段\n\n第二段", finish: "stop",
			recovery: "recovered:prohibited_content,prohibited_content,interrupted;block_rewrite,break_retry"},
			check: checks(resentCheck(3), receiptCheck(3, receiptWith(wrapInstructionCut+" "+wrapBlockedSentences[0])))},
		{name: "包裹/降级之后的第一轮", rounds: []parityRound{{chunks: []parityChunk{pFinal("第一段。", true), stop}}, retryReset, retryDone("第二段。")},
			want:  parityExpect{calls: 3, text: "第一段。\n\n第二段。", finish: "stop", recovery: "recovered:more,interrupted;wrap_degraded,one_chunk,break_retry"},
			check: checks(resentCheck(2), lastUser(markedContinuationPrompt, 1, 2))},
	})
}

// TestRescueEmptyRetryThoughts 还没有正文时的重发（不带模型轮）又没写出正文：思考耗尽重发（思考降到最低）与只有思考时断流的重发（保留思考配置）都原样再发。
// 只测 long-：full- 扣住思考，第一轮只有思考时由 Generate 重新生成
func TestRescueEmptyRetryThoughts(t *testing.T) {
	high := func(request *GenerateRequest) { request.Config.ReasoningEffort = "high" }
	resent := func(effort string) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			if last := result.calls[2].request; result.calls[1].raw != result.calls[2].raw || len(last.Contents) != 1 || last.Config.ReasoningEffort != effort {
				t.Fatalf("再发应不带模型轮、思考 %s、整个请求体相同:\n%s\n%s", effort, result.calls[1].raw, result.calls[2].raw)
			}
			retryLines(retryLine(2, "流尾 HTTP 503", 1))(t, channel, result)
		}
	}
	runParityCases(t, []parityCase{
		{name: "思考耗尽重发", modify: high, rounds: []parityRound{{chunks: []parityChunk{pThought("想一想"), pFinish("MAX_TOKENS")}}, retryFail(send503), retryDone("写出正文。")},
			want: parityExpect{calls: 3, text: "写出正文。", finish: "stop", recovery: "recovered:thought_only,interrupted;break_retry"}, check: resent("minimal")},
		{name: "只有思考时断流", modify: high, rounds: []parityRound{{chunks: []parityChunk{pThought("想一想")}}, retryFail(send503), retryDone("写出正文。")},
			want: parityExpect{calls: 3, text: "写出正文。", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"}, check: resent("high")},
	})
}

// TestRescueEmptyRetryQuiet 拦截之后的救援轮因上游静默没写出正文：同一轮原样再发；再静默时同一类断流连续 2 次，不包裹的停；包裹轮照旧降级为不包裹再续写
// 1 轮，这一轮又断开时照降级轮原样再发
func TestRescueEmptyRetryQuiet(t *testing.T) {
	quiet := quietRound{quiet: true}
	round := func(value parityRound) quietRound { return quietRound{parityRound: value} }
	blockedFinal := round(parityRound{chunks: []parityChunk{pFinal("第一段", true), pFinish("PROHIBITED_CONTENT")}})
	for _, channel := range quietChannels {
		for _, test := range []struct {
			name                   string
			rounds                 []quietRound
			modify                 func(*GenerateRequest)
			resent                 []int
			text, finish, recovery string
		}{
			{name: "静默一次", rounds: []quietRound{round(retryBlocked("第一段")), quiet, round(retryDone("第二段"))}, resent: []int{2},
				text: "第一段第二段", finish: "stop", recovery: "recovered:prohibited_content,quiet;break_retry"},
			{name: "静默两次", rounds: []quietRound{round(retryBlocked("第一段")), quiet, quiet, round(retryDone("不应发出"))}, resent: []int{2},
				text: "第一段", finish: "max_tokens", recovery: "partial:prohibited_content,quiet,quiet;break_retry"},
			{name: "包裹静默两次后降级", modify: wrapFullRequest, resent: []int{2, 4},
				rounds: []quietRound{blockedFinal, quiet, quiet, round(parityRound{fail: sendReset}), round(retryDone("第二段"))},
				text:   "第一段第二段", finish: "stop", recovery: "recovered:prohibited_content,quiet,quiet,interrupted;break_retry,wrap_degraded"},
		} {
			t.Run(test.name+"/"+channel, func(t *testing.T) {
				result, _ := quietRun(t, channel, test.rounds, test.modify)
				summary, outcome := summarizeLong(result.events), rescueResult(result.progress)
				if summary.text != test.text || rescueFinish(result.events).FinishReason != test.finish || outcome.Recovery != test.recovery {
					t.Fatalf("发送 %d 次，汇总 %+v，结果 %+v", len(result.calls), summary, outcome)
				}
				resentCheck(test.resent...)(t, channel, result)
			})
		}
	}
}

// TestRescueSendBreak 续写的一轮在发送时网络就断了（页面 NetworkError、连接重置、浏览器断开、浏览器无回应）：按断流处理，不再直接体面结束。延长轮改发
// 断点续写（不算原样再发），救援轮把同一轮原样再发；轮末与说明写断流的分类
func TestRescueSendBreak(t *testing.T) {
	limitRound := parityRound{chunks: []parityChunk{{text: "第一段", usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}}
	bigBudget := func(request *GenerateRequest) { request.LongOutputDefaultTokens = 100000 }
	var cases []parityCase
	for _, test := range []struct {
		name           string
		err            error
		trigger, label string
	}{
		{"页面 NetworkError", sendNetwork, "interrupted", "流中断（页面读流报错）"},
		{"连接重置", sendReset, "interrupted", "流中断（连接重置）"},
		{"浏览器断开", sendBroken, "interrupted", "流中断（浏览器连接断开）"},
		{"浏览器无回应", sendStall, "stall", "流中断（浏览器无回应）"},
	} {
		roundFinish := func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			if end := roundEndOf(result.progress, 2); end.RoundFinish != test.label || end.Trigger != test.trigger || !end.Next {
				t.Fatalf("第 2 轮结束 = %+v，期望原因 %s", end, test.label)
			}
		}
		cases = append(cases,
			parityCase{name: test.name + "/延长轮", extend: true, modify: bigBudget, rounds: []parityRound{limitRound, retryFail(test.err), retryDone("第二段")},
				want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:extend," + test.trigger},
				check: checks(roundFinish, resentCheckNone)},
			parityCase{name: test.name + "/救援轮", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, retryFail(test.err), retryDone("第二段")},
				want:  parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted," + test.trigger + ";break_retry"},
				check: checks(roundFinish, resentCheck(2), retryLines(retryLine(2, test.label, 1)))},
		)
	}
	// 浏览器无回应每请求最多续写 1 轮，发送时无回应同样计入：原样再发的那一轮又没有回应就停
	cases = append(cases, parityCase{name: "浏览器无回应连续 2 次", rounds: []parityRound{retryBlocked("第一段"), retryFail(sendStall), retryFail(sendStall), retryDone("不应发出")},
		want: parityExpect{calls: 3, text: "第一段", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:prohibited_content,stall,stall;break_retry",
			stop: "无进展（救援轮没有新的正文）"},
		check: resentCheck(2)})
	runParityCases(t, retryPrefixes(cases))
}

// resentCheckNone 核对没有写再发的说明（延长轮断开后改发的断点续写不算再发：请求体可能恰好相同，不比）
func resentCheckNone(t *testing.T, _ string, result parityRunResult) {
	t.Helper()
	if lines := result.infos.matching("同一轮再发一次"); len(lines) != 0 {
		t.Fatalf("不应写再发的说明：%q", lines)
	}
}

// TestRescueSendBreakOfficial 官网续写（能力码 91）的下一段在发送时网络就断了：与读流时断开相同，改用模拟续写接着写（official_break、一行说明）；切换后的
// 第一轮又没写出正文时原样再发，方式照写“模拟续写（官网续写中断后）”。结构化输出照旧体面结束，不发救援轮
func TestRescueSendBreakOfficial(t *testing.T) {
	model, defaults := longArgonModel()
	segment := longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 100, 50, 150))
	done := longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15))
	for _, prefix := range officialPrefixes {
		t.Run(prefix.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{segment, "", "", done}, errs: map[int]error{1: sendNetwork, 2: send503}}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, prefix.full))
			summary, result := summarizeLong(run.events), rescueResult(run.progress)
			if len(run.calls) != 4 || summary.text != "第一段第二段" || rescueFinish(run.events).FinishReason != "stop" ||
				result.Recovery != "recovered:extend,interrupted,interrupted;official_break,break_retry" {
				t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(run.calls), summary, result)
			}
			assertOfficialWire(t, run.calls[1], "第 2 次")
			assertSimulatedWire(t, run.calls[2], "第 3 次")
			if run.calls[2].raw != run.calls[3].raw {
				t.Fatalf("再发应整个请求体相同:\n%s\n%s", run.calls[2].raw, run.calls[3].raw)
			}
			if run.notes.count(officialSwitchNote(2, 50)) != 1 || run.notes.count("之后改用模拟续写") != 1 {
				t.Fatalf("说明 = %v", run.notes.notes)
			}
			for index, item := range progressStages(run.progress, ContinuationSending)[1:] {
				if item.Mode != ContinuationSimulatedAfterOfficial {
					t.Fatalf("切换后第 %d 次的方式 = %s", index+1, item.Mode)
				}
			}
		})
	}
	t.Run("结构化输出", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{segment, "", done}, errs: map[int]error{1: sendNetwork}}
		request := officialRequest(model.ID, false)
		request.Config.ResponseMIMEType = "application/json"
		run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		finish, result := rescueFinish(run.events), rescueResult(run.progress)
		if len(run.calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
			result.Recovery != "partial:extend,interrupted;official_break" || result.Stop != "结构化输出" {
			t.Fatalf("调用=%d 结束=%+v 结果=%+v", len(run.calls), finish, result)
		}
	})
}

// TestRescueSendStillEnds 续写的一轮发送失败而不是断开：认不出的错误、HTTP 400、4xx 与 504 的错误正文没读完、冷却、登录失效、续写后的输入超过上限，延长轮与
// 救援轮都照旧体面结束、不再发送；本服务的总时长上限结束正在发送的这一轮时也一样（发送返回的页面错误不算断流）
func TestRescueSendStillEnds(t *testing.T) {
	model, defaults := longPlainModel("retry-ends")
	first := map[string]string{
		"延长轮": longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
		"救援轮": longStream(longTextFrame("第一段", false)),
	}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 100000
	ended := func(t *testing.T, events []Event, calls []longCall, trigger string, progress []ContinuationProgress) {
		t.Helper()
		summary, finish, result := summarizeLong(events), rescueFinish(events), rescueResult(progress)
		if len(calls) != 2 || summary.text != "第一段" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
			!strings.HasPrefix(result.Recovery, "partial:") || !strings.HasSuffix(result.Recovery, ","+trigger) || len(rescueFailed(progress)) != 1 {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v 结果=%+v", len(calls), summary, finish, result)
		}
	}
	for kind, stream := range first {
		for _, test := range []struct {
			name, trigger string
			err           error
		}{
			{"认不出的错误", "interrupted", errors.New("WAA worker 已更新")},
			{"HTTP 400", "4xx", send400},
			{"HTTP 400 的错误正文没读完", "interrupted", &ResponseReadError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Err: sendNetwork}},
			{"HTTP 504 的错误正文没读完", "interrupted", &ResponseReadError{Method: "GenerateContent", StatusCode: http.StatusGatewayTimeout, Err: sendReset}},
			{"冷却", "4xx", &AccountCoolingDownError{AccountID: longTestAccount, ModelID: model.ID, Until: time.Now().Add(time.Hour), Reason: "connection reset"}},
			{"登录失效", "interrupted", fmt.Errorf("%w: 续签失败: connection reset by peer", ErrAuthenticationRequired)},
			{"输入超过上限", "4xx", errors.New("connection closed: The input token count exceeds the maximum number of tokens allowed 131072.")},
		} {
			t.Run(kind+"/"+test.name, func(t *testing.T) {
				upstream := &longUpstream{streams: []string{stream, "", "不应再发"}, errs: map[int]error{1: test.err}}
				events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
				ended(t, events, calls, test.trigger, progress)
			})
		}
		t.Run(kind+"/总时长上限", func(t *testing.T) {
			var interrupt func(error)
			sends := 0
			upstream := &longUpstream{streams: []string{stream, "", "不应再发"}}
			upstream.gate = func(ctx context.Context) error {
				if sends++; sends != 2 {
					return nil
				}
				interrupt(&RoundDeadlineError{Stage: RoundDeadlineTotal, Reason: "测试期限"})
				<-ctx.Done()
				return sendNetwork
			}
			var progress []ContinuationProgress
			ctx := ContextWithContinuationObserver(context.Background(), func(item ContinuationProgress) {
				progress = append(progress, item)
				if item.Stage == ContinuationRoundEnd && item.Next {
					interrupt = item.Interrupt
				}
			})
			stream, err := longClient(t, upstream, model, defaults).Generate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			events := longCollect(t, stream)
			ended(t, events, upstream.snapshot(), "deadline", progress)
		})
	}
}

// TestRescueEmptyRetryRefused 救援轮没写出正文而不能原样再发，照旧按“无进展”结束：只写了空白（空白已交出）、流尾 504、出现过 MALFORMED_RESPONSE（交出后续写
// 过）、救援轮跑过代码执行（片段已记进模型轮）、包裹轮只重发了已送达的段（批次已记进回执历史）；救援轮数用完、过载收紧时按各自的护栏停
func TestRescueEmptyRetryRefused(t *testing.T) {
	const noProgress = "无进展（救援轮没有新的正文）"
	model, defaults := rescueModel()
	overload := &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "This model is currently experiencing high demand."}
	first := ladderRound("第一段", ladderBlocked)
	code := `[[[[[[null,null,null,null,null,null,null,[1,"print(1)"]],[null,null,null,null,null,null,null,null,[1,"1"]]],"model"]]]]`
	for _, test := range []struct {
		name          string
		streams       []string
		errs          map[int]error
		bodies        map[int]io.ReadCloser
		modify        func(*GenerateRequest)
		policy        *fakeOverloadPolicy
		calls         int
		text          string
		trigger, stop string
	}{
		{name: "只写了空白", streams: []string{first, "", ""}, bodies: map[int]io.ReadCloser{1: &interruptedBody{data: strings.NewReader("[[" + longTextFrame("\n\n", false))}},
			calls: 2, text: "第一段\n\n", trigger: "interrupted", stop: noProgress},
		{name: "流尾 504", streams: []string{first, regenStream(`[4,"Deadline expired before operation could complete."]`)}, calls: 2, text: "第一段",
			trigger: "timeout", stop: noProgress},
		{name: "MALFORMED_RESPONSE 之后", streams: []string{longStream(longTextFrame("第一段", false), namedFinishFrame("MALFORMED_RESPONSE")), ""},
			errs: map[int]error{1: send503}, calls: 2, text: "第一段", trigger: "interrupted", stop: noProgress},
		{name: "跑过代码执行", streams: []string{first, ""}, bodies: map[int]io.ReadCloser{1: &interruptedBody{data: strings.NewReader("[[" + code)}},
			calls: 2, text: "第一段", trigger: "interrupted", stop: noProgress},
		{name: "救援轮数为 1", streams: []string{first, ""}, errs: map[int]error{1: send503}, calls: 2, text: "第一段", trigger: "interrupted",
			modify: func(request *GenerateRequest) { request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 1} }, stop: "救援轮数已用完（1）"},
		{name: "过载收紧", streams: []string{first, ""}, errs: map[int]error{1: overload}, policy: &fakeOverloadPolicy{}, calls: 2, text: "第一段",
			trigger: "interrupted", stop: "过载收紧中不在同账号重发"},
		{name: "过载时允许同号重发", streams: []string{first, "", ladderRound("第二段", ladderDone)}, errs: map[int]error{1: overload},
			policy: &fakeOverloadPolicy{allow: true}, calls: 3, text: "第一段第二段"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发"), errs: test.errs, bodies: test.bodies}
			ctx := context.Background()
			if test.policy != nil {
				ctx = ContextWithOverloadPolicy(ctx, test.policy)
			}
			request := rescueRequest(model.ID)
			if test.modify != nil {
				test.modify(&request)
			}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			summary, result := summarizeLong(events), rescueResult(progress)
			if len(calls) != test.calls || summary.text != test.text || result.Stop != test.stop {
				t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
			}
			if test.trigger != "" && (!strings.HasSuffix(strings.Split(result.Recovery, ";")[0], ","+test.trigger) || strings.Contains(result.Recovery, "break_retry")) {
				t.Fatalf("recovery = %q", result.Recovery)
			}
		})
	}
	repeated := "这一段足够长，超过去重要求的最少字节数，重发时整段去掉。"
	runWrapParityCases(t, []parityCase{
		{name: "只重发了已送达的段", rounds: []parityRound{
			{chunks: []parityChunk{pFinal(repeated, true), pFinish("PROHIBITED_CONTENT")}}, {chunks: []parityChunk{pFinal(repeated, true)}, end: "drop"}, retryDone("不应发出"),
		}, want: parityExpect{calls: 2, text: repeated, finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:prohibited_content,interrupted", stop: noProgress}},
	})
}

// TestRescueEmptyRetryLastRound 结尾核对轮是第 64 轮（最多轮数）、因传输失败没写出正文：不能再发，照失败退回按核对前的 stop 结束，不变成没写完
func TestRescueEmptyRetryLastRound(t *testing.T) {
	model, defaults := longPlainModel("retry-last-round")
	var streams []string
	for index := range longOutputMaxRounds - 2 {
		streams = append(streams, longStream(longTextFrame(fmt.Sprintf("第 %d 轮。", index+1), false), longFinishFrame(2, "", 10, 100, 110)))
	}
	streams = append(streams, tailFirst(), "", "不应再发")
	upstream := &longUpstream{streams: streams, errs: map[int]error{longOutputMaxRounds - 1: send503}, literal: true}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 100000
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	finish, result := rescueFinish(events), rescueResult(progress)
	if len(calls) != longOutputMaxRounds || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
		result.Stop != "结尾核对轮中途断开（流尾 HTTP 503），按核对前的 stop 结束" || strings.Contains(result.Recovery, "break_retry") {
		t.Fatalf("调用=%d 结束=%+v 结果=%+v", len(calls), finish, result)
	}
}

// TestRescueEmptyRetryPrefill 原生预填充的救援轮被 400 拒绝、改补用户消息重发，这一次没写出正文：再发的请求与改补用户消息的那一次相同（不再试原生预填充）
func TestRescueEmptyRetryPrefill(t *testing.T) {
	model, defaults := rescueModel()
	model.ID = "gemini-3-flash-preview"
	forgetPrefillRejection(t, model.ID)
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("第一段", false)), "", "", longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))},
		errs: map[int]error{
			1: &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"},
			2: sendNetwork,
		},
	}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 4 || summary.text != "第一段写完了。" || rescueResult(progress).Recovery != "recovered:interrupted,interrupted;break_retry" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, rescueResult(progress))
	}
	if !longEndsWithModel(calls[1].request) || !longEndsWithUser(calls[2].request) || calls[2].raw != calls[3].raw {
		t.Fatalf("再发应与改补用户消息的那一次相同:\n%s\n%s", calls[2].raw, calls[3].raw)
	}
}

// TestRescueEmptyRetryAfterSwitch 延长轮因 429 换号、在新账号上原样重发（已占一轮救援）时没写出正文：同样再发，请求体相同，记作断点续写；再发的次数随续写
// 状态带到新账号上接着算
func TestRescueEmptyRetryAfterSwitch(t *testing.T) {
	model, defaults := rescueModel()
	quota := &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	done := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305))
	request := fullRequest(model.ID)
	request.LongOutputDefaultTokens = 20000
	request.ResumeSwitch = true
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("第一段，", false), longFinishFrame(2, "", 100, 8192, 8292)), "", "", done},
		errs:    map[int]error{1: quota, 2: send503},
	}
	client := resumeClient(t, upstream, model, defaults)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	state := resumableFrom(t, events).State
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, state)
	if result := rescueResult(progress); len(calls) != 4 || summarizeLong(events).text != "第一段，接着写完。" || result.Recovery != "recovered:extend,switch,interrupted;break_retry" ||
		result.Rescues != 2 {
		t.Fatalf("调用=%d 结果=%+v", len(calls), result)
	}
	if calls[2].raw != calls[3].raw || calls[3].account != resumeAccountB {
		t.Fatalf("应在新账号上原样再发:\n%s\n%s", calls[2].raw, calls[3].raw)
	}
	if modes := progressStages(progress, ContinuationSending); len(modes) != 2 || modes[1].Mode != ContinuationRescueBreak {
		t.Fatalf("再发的方式 = %+v", modes)
	}

	// 换号前已连续再发 2 次：新账号上没写出正文时不再发
	upstream = &longUpstream{
		streams: []string{ladderRound("第一段，", ladderBlocked), "", "", "", "", done},
		errs:    map[int]error{1: sendReset, 2: send503, 3: quota, 4: sendNetwork},
	}
	request = resumeRequest(model.ID)
	client = resumeClient(t, upstream, model, defaults)
	events, _, _ = rescueRunRequest(t, client, upstream, context.Background(), request)
	state = resumableFrom(t, events).State
	_, calls, progress = resumeOn(t, client, upstream, request, resumeAccountB, state)
	if result := rescueResult(progress); len(calls) != 5 || result.Stop != "无进展（救援轮没有新的正文）" ||
		result.Recovery != "partial:prohibited_content,interrupted,interrupted,switch,interrupted;break_retry" {
		t.Fatalf("调用=%d 结果=%+v", len(calls), result)
	}
}

// TestRescueEmptyRetryGuard 护栏的每一条：基准为拦截之后的救援轮因断流没写出正文（可以再发），各行只改一处就不再发，停止原因照原来的文字
func TestRescueEmptyRetryGuard(t *testing.T) {
	const noProgress = "无进展（救援轮没有新的正文）"
	for _, test := range []struct {
		name   string
		change func(run *rescueRun, verdict *roundVerdict, outcome *roundOutcome)
		retry  bool
		stop   string
	}{
		{name: "断流", retry: true},
		{name: "静默", retry: true, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) {
			verdict.trigger, verdict.breakKind = "quiet", "quiet"
		}},
		{name: "浏览器无回应", retry: true, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) {
			verdict.trigger, verdict.breakKind, verdict.stall = "stall", "", true
		}},
		{name: "上一轮以同一触发码、另一类断流结束", retry: true, change: func(run *rescueRun, _ *roundVerdict, _ *roundOutcome) {
			run.prevTrigger = "interrupted"
			run.same.setLastBreak("trailer_5xx")
		}},
		{name: "已再发 1 次", retry: true, change: func(run *rescueRun, _ *roundVerdict, _ *roundOutcome) { run.emptyRetries = 1 }},
		{name: "已再发 2 次", stop: noProgress, change: func(run *rescueRun, _ *roundVerdict, _ *roundOutcome) { run.emptyRetries = 2 }},
		{name: "同一类断流", stop: noProgress, change: func(run *rescueRun, _ *roundVerdict, _ *roundOutcome) { run.same.setLastBreak("conn_reset") }},
		{name: "浏览器无回应已续写过", stop: noProgress, change: func(run *rescueRun, verdict *roundVerdict, _ *roundOutcome) {
			verdict.trigger, verdict.breakKind, verdict.stall = "stall", "", true
			run.same.take(sameCauseStall)
		}},
		{name: "空闲期限", stop: noProgress, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) {
			verdict.trigger, verdict.breakKind = "idle", ""
		}},
		{name: "504", stop: noProgress, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) {
			verdict.trigger, verdict.breakKind, verdict.timeout = "timeout", "", true
		}},
		{name: "上游拦截（不进阶梯）", stop: noProgress, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) { *verdict = blockedVerdict("language") }},
		{name: "异常结束", stop: noProgress, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) {
			verdict.kind, verdict.trigger = rescueAbnormal, "other"
		}},
		{name: "换号", stop: noProgress, change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) { verdict.switchAccount = true }},
		{name: "4xx 的错误正文没读完", stop: noProgress, change: func(_ *rescueRun, _ *roundVerdict, outcome *roundOutcome) {
			outcome.err = &ResponseReadError{StatusCode: http.StatusForbidden, Err: io.ErrUnexpectedEOF}
		}},
		{name: "504 的错误正文没读完", stop: noProgress, change: func(_ *rescueRun, _ *roundVerdict, outcome *roundOutcome) {
			outcome.err = &ResponseReadError{StatusCode: http.StatusGatewayTimeout, Err: io.ErrUnexpectedEOF}
		}},
		{name: "5xx 的错误正文没读完", retry: true, change: func(_ *rescueRun, _ *roundVerdict, outcome *roundOutcome) {
			outcome.err = &ResponseReadError{StatusCode: http.StatusBadGateway, Err: io.ErrUnexpectedEOF}
		}},
		{name: "交出了空白", stop: noProgress, change: func(_ *rescueRun, _ *roundVerdict, outcome *roundOutcome) { outcome.roundText = 2 }},
		{name: "记进了下一轮的请求", stop: noProgress, change: func(_ *rescueRun, _ *roundVerdict, outcome *roundOutcome) { outcome.recorded = true }},
		{name: "交出后续写过 MALFORMED_RESPONSE", stop: noProgress, change: func(run *rescueRun, _ *roundVerdict, _ *roundOutcome) { run.same.take(sameCauseMalformed) }},
		{name: "交出前因 MALFORMED_RESPONSE 重新生成过", stop: noProgress, change: func(run *rescueRun, _ *roundVerdict, _ *roundOutcome) { run.malformedRegenerated = true }},
		{name: "剩余额度不足", stop: "剩余输出额度不足 256", change: func(_ *rescueRun, verdict *roundVerdict, _ *roundOutcome) { verdict.label = "剩余额度不足" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRescueRun(GenerateRequest{LongOutput: true}, nil)
			run.rescues, run.prevRescue, run.prevTrigger = 1, true, "prohibited_content"
			run.same.setLastBreak("blocked:prohibited_content")
			verdict := roundVerdict{action: actionRescue, kind: rescueBreak, trigger: "interrupted", label: "流中断（连接重置）", breakKind: "conn_reset"}
			outcome := roundOutcome{round: 1, err: sendReset, delivered: true, visible: 100}
			if test.change != nil {
				test.change(run, &verdict, &outcome)
			}
			remaining := int64(rescueMinBudget)
			if verdict.label == "剩余额度不足" {
				remaining--
			}
			got := run.guard(context.Background(), verdict, outcome, remaining)
			if test.retry != (got.action == actionRescue && got.retryEmpty) || got.stop != test.stop {
				t.Fatalf("判定 = %+v", got)
			}
		})
	}
	// 延长轮没写出正文不算“无进展”，也不算原样再发
	run := newRescueRun(GenerateRequest{LongOutput: true}, nil)
	verdict := roundVerdict{action: actionRescue, kind: rescueBreak, trigger: "interrupted", breakKind: "conn_reset"}
	if got := run.guard(context.Background(), verdict, roundOutcome{round: 1, err: sendReset, visible: 100}, rescueMinBudget); got.action != actionRescue || got.retryEmpty {
		t.Fatalf("延长轮的判定 = %+v", got)
	}
}

// TestSendFailureCause 发送阶段错误的分类：外面包着“发送 …: ”等说明时照样认出浏览器控制连接的几种；页面快照里的文字、多行错误里后面各行的文字不算
func TestSendFailureCause(t *testing.T) {
	wrap := func(err error) error {
		return fmt.Errorf("发送 AI Studio GenerateContent: %w", err)
	}
	for _, test := range []struct {
		name, want string
		err        error
	}{
		{"页面 NetworkError", "page_read_error", wrap(sendNetwork)},
		{"页面 NetworkError 后取消命令超时", "page_read_error", wrap(errors.Join(sendNetwork, fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded)))},
		{"连接重置", "conn_reset", wrap(sendReset)},
		{"浏览器断开", "browser_disconnected", wrap(fmt.Errorf("浏览器发送受保护请求: %w", sendBroken))},
		{"浏览器断开、后面各行带 TypeError", "browser_disconnected", wrap(errors.New("BiDi 连接已断开: Camoufox 已退出\nTypeError: connection closed"))},
		{"浏览器命令失败", "browser_error", wrap(errors.New(`BiDi script.evaluate 失败: {"error":"no such frame"}`))},
		{"浏览器无回应", "browser_stall", wrap(sendStall)},
		{"认不出的错误", "read_error", wrap(errors.New("WAA worker 已关闭"))},
		{"页面快照里的文字", "read_error", fmt.Errorf("准备 fresh WAA proof: %w", errors.New(`官网 prompt 状态未同步 | 页面={"body":"Check your connection","errors":["TypeError"]}`))},
	} {
		if got := sendFailureCause(test.err); got != test.want {
			t.Errorf("%s：%s，期望 %s", test.name, got, test.want)
		}
	}
}

package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 结尾核对（docs/anti-truncation.md 3.5.5、3.8.7，tail_check.go）的测试：模型已表示写完（结尾有 [[END]]，或包裹 more=false）而结尾的代码块或自定义标签
// 没闭合时另发一轮点名结构的核对（P2）；缺标记、包裹 W7 而结构没闭合时与标记核对、包裹核对合成一轮（P1）；收口检查、失败退回、预算与排除的模式。
// 假上游按调用顺序返回写好的响应（literal：模型自己写标记），不联网

// tailU 为第 1 轮的正文：结尾的 go 代码块没闭合；模型在没闭合的代码块里写了标记、以 stop 结束（3.5.2 例外 3 删掉标记，客户端看到的就是 tailU）
const tailU = "示例：\n```go\nfunc main() {}"

// tailUClosed 为结尾核对补上闭合之后客户端看到的正文（栅栏换行先补了 \n）
const tailUClosed = tailU + "\n```"

// tailStop 为以 stop 结束、正文为 text 的一轮
func tailStop(text string) parityRound {
	return parityRound{chunks: []parityChunk{pText(text), pFinish("STOP")}}
}

// tailURound 为第 1 轮：tailU 之后单独一行写标记，以 stop 结束
func tailURound() parityRound {
	return tailStop(tailU + "\n" + endMarkerText)
}

// tailMarked 为加了结束标记的请求（不包裹）
var tailMarked = GenerateRequest{endMarker: true}

// tailFenceCheck、tailOneTag、tailTwoTags、tailHeadCheck 为点名代码块（```）、一个标签、两个标签与标签头的结尾核对
var (
	tailFenceCheck = shapeCheck{class: replytail.ClassFence, closer: "```"}
	tailOneTag     = shapeCheck{class: replytail.ClassTag, tags: []string{"status"}}
	tailTwoTags    = shapeCheck{class: replytail.ClassTag, tags: []string{"scene", "status"}}
	tailHeadCheck  = shapeCheck{class: replytail.ClassTag, head: true}
)

// tailFencePrompt 为点名 ``` 的结尾核对提示（加了结束标记，渲染例 1）
var tailFencePrompt = "Your previous message ended inside a code block that was never closed. If the message is otherwise complete, write only the " +
	"closing line ``` to finish it. Otherwise continue it from the exact point where it stops: output only the text that comes next, without " +
	"repeating, summarizing or restarting anything, and without any preamble, comment or explanation; keep the same language and formatting, and " +
	"close the code block with the line ``` as soon as its content is complete. When the whole reply is finished, end it with [[END]] on its own line."

// tailOff 关掉结尾核对（ANTI_TRUNCATION_TAIL_CHECK=off）
func tailOff(request *GenerateRequest) {
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, TailCheckOff: true}
}

// tailFull 把 parity 请求改成只带 full-、不包裹的请求（failure 为救不回时返回错误）
func tailFull(failure bool) func(*GenerateRequest) {
	return func(request *GenerateRequest) {
		request.LongOutput, request.FullOutput = false, true
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true, FailureError: failure}
	}
}

// chained 依次调用各个修改
func chained(modifies ...func(*GenerateRequest)) func(*GenerateRequest) {
	return func(request *GenerateRequest) {
		for _, modify := range modifies {
			if modify != nil {
				modify(request)
			}
		}
	}
}

// withSystem 设置系统指令
func withSystem(system string) func(*GenerateRequest) {
	return func(request *GenerateRequest) { request.System = system }
}

// bothPrefixes 把每个情形另复制一份只带 full-、不包裹的（加了 FailureError：结尾核对不会因此把 stop 变成错误），期望相同
func bothPrefixes(cases []parityCase) []parityCase {
	out := slices.Clone(cases)
	for _, test := range cases {
		full := test
		full.name += "（full- 加 FailureError）"
		full.modify = chained(test.modify, tailFull(true))
		out = append(out, full)
	}
	return out
}

// noMarkerLeak 核对客户端任何事件里都没有 [[END]]
func noMarkerLeak(t *testing.T, events []Event) {
	t.Helper()
	for _, event := range events {
		if strings.Contains(event.Text, endMarkerText) {
			t.Fatalf("客户端事件里出现了标记：%+v", event)
		}
	}
}

// tailSecondRound 核对第 2 轮是结尾核对：补用户消息 prompt、思考降到最低，第 1 轮结束的进度为“方式=结尾核对、接续方式=补用户消息、触发码=trigger”
func tailSecondRound(t *testing.T, result parityRunResult, prompt, trigger string) {
	t.Helper()
	second := result.calls[1].request
	if got := lastContents(second, 1); got[0] != "user:"+prompt {
		t.Fatalf("第 2 轮最后一条用户轮 = %q，期望 %q", got[0], prompt)
	}
	if second.Config.ReasoningEffort != "minimal" || second.toolHint != "" {
		t.Fatalf("第 2 轮：思考 %q、工具说明 %q", second.Config.ReasoningEffort, second.toolHint)
	}
	first := roundEndOf(result.progress, 1)
	if !first.Next || first.Mode != ContinuationRescueShape || first.Prefill != ContinuationPrefillPrompt || first.Trigger != trigger {
		t.Fatalf("第 1 轮结束的进度 = %+v", first)
	}
}

// TestTailCheckFenceClosed 第 1 轮把标记写在没闭合的代码块里、以 stop 结束（3.5.2 例外 3 删掉标记）：发一轮结尾核对（补用户消息，点名闭合栅栏 ```，
// 后接标记句；思考降到最低；方式“结尾核对”），核对轮回 ```\n[[END]]：栅栏换行先补 \n，收口检查放行，标记删掉，客户端任何事件里都没有 [[END]]；
// recovery 为 recovered:tail_fence;tail_closed，按 stop 结束。long- 与 full-（不包裹，加 FailureError）在三个通道上相同
func TestTailCheckFenceClosed(t *testing.T) {
	check := func(t *testing.T, channel string, result parityRunResult) {
		tailSecondRound(t, result, tailFencePrompt, shapeTriggerFence)
		noMarkerLeak(t, result.events)
		if outcome := rescueResult(result.progress); outcome.Round != 2 || outcome.Stop != "" || !slices.Equal(outcome.Triggers, []string{shapeLabelFence}) {
			t.Fatalf("最终结果 = %+v", outcome)
		}
		if lines := result.infos.matching("规则=" + seamRuleFenceBreak); !slices.Equal(lines, []string{"自动续写 | 第 2 轮接缝处理 | 规则=栅栏换行 | 补上=1 字节"}) {
			t.Fatalf("栅栏换行的日志 = %q", lines)
		}
		if lines := result.infos.matching(shapeSkipInfo); len(lines) != 0 {
			t.Fatalf("发了核对就不应写不核对的原因：%q", lines)
		}
	}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "核对轮只补闭合", literal: true, rounds: []parityRound{tailURound(), tailStop("```\n" + endMarkerText)},
			want: parityExpect{calls: 2, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence;tail_closed"}, check: check},
	}))
}

// TestTailCheckContentFlags 核对轮回复的各种内容（docs/anti-truncation.md 3.5.5 的逐形态表）：接着写了一点再闭合为 tail_more、闭合以外不到 64 字节另记
// tail_short；只回标记为 tail_kept（结构仍没闭合，请求结束记 tail_unclosed，停止原因“结尾核对后仍没闭合”）；开头一行前言加闭合时收口检查去掉前言
// （规则=去掉前言，不记 preamble）；把残句重写一遍再闭合时由接缝规则 2 去掉（规则=重写半句）；补上闭合之后又另开一个自定义标签时照样放行（收住了原来的
// 栅栏），不再发第 3 轮，请求结束记 tail_unclosed
func TestTailCheckContentFlags(t *testing.T) {
	logged := func(rule string, want ...string) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			noMarkerLeak(t, result.events)
			if lines := result.infos.matching("规则=" + rule); !slices.Equal(lines, want) {
				t.Fatalf("规则=%s 的日志 = %q，期望 %q", rule, lines, want)
			}
			if lines := result.infos.matching("疑似前言"); len(lines) != 0 {
				t.Fatalf("不应写前言观测：%q", lines)
			}
		}
	}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "接着写了一点再闭合", literal: true, rounds: []parityRound{tailURound(), tailStop("\n// done\n```\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: tailU + "\n// done\n```", finish: "stop", recovery: "recovered:tail_fence;tail_more,tail_short"},
			check: logged(seamRuleFenceBreak)},
		{name: "只补闭合、缺标记", literal: true, rounds: []parityRound{tailURound(), tailStop("```")},
			want:  parityExpect{calls: 2, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence;tail_closed", stop: markerStillMissingStop},
			check: logged(seamRuleFenceBreak, "自动续写 | 第 2 轮接缝处理 | 规则=栅栏换行 | 补上=1 字节")},
		{name: "只回标记", literal: true, rounds: []parityRound{tailURound(), tailStop(endMarkerText)},
			want:  parityExpect{calls: 2, text: tailU, finish: "stop", recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: shapeStillOpenStop},
			check: logged(seamRulePreamble)},
		{name: "前言加闭合", literal: true, rounds: []parityRound{tailURound(), tailStop("好的：\n```\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence;tail_closed"},
			check: logged(seamRulePreamble, "自动续写 | 第 2 轮接缝处理 | 规则=去掉前言 | 去掉=9 字节")},
		{name: "重写残句再闭合", literal: true, rounds: []parityRound{tailURound(), tailStop("func main() {}\n```\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence;tail_closed"},
			check: logged(seamRuleFragment, "自动续写 | 第 2 轮接缝处理 | 规则=重写半句 | 去掉=14 字节")},
		{name: "闭合后另开标签", literal: true, modify: withSystem("附注写成 <note>…</note>。"),
			rounds: []parityRound{tailURound(), tailStop("```\n<note>\n补充\n" + endMarkerText)},
			want: parityExpect{calls: 2, text: tailUClosed + "\n<note>\n补充", finish: "stop",
				recovery: "recovered:tail_fence;tail_more,tail_short,tail_unclosed", stop: shapeStillOpenStop}},
	}))
}

// TestTailCheckNarrationDropped 收口检查（只用于 P2 轮）：核对轮整轮落在接缝窗口里、没有收住任何结构的回复整段丢掉（LT3 记字节数），客户端从未见到
// 旁白；标记独占一行时照删（e1），不独占一行时随正文一起丢掉、不泄露（e2），没有标记的旁白同样丢掉（e4）。按核对前的 stop 结束，停止原因写明丢弃，
// recovery 为 tail_dropped,tail_unclosed（以 stop 干净结束，不记 tail_failed）
func TestTailCheckNarrationDropped(t *testing.T) {
	narration := strings.Repeat("这一段是解释，", 15)
	dropped := func(bytes int) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			noMarkerLeak(t, result.events)
			for _, event := range result.events {
				if strings.Contains(event.Text, "finished") || strings.Contains(event.Text, "好的") || strings.Contains(event.Text, "解释") {
					t.Fatalf("客户端事件里出现了旁白：%+v", event)
				}
			}
			if lines := result.infos.matching("没有收住结构"); !slices.Equal(lines, []string{fmt.Sprintf(shapeDroppedInfo, bytes)}) {
				t.Fatalf("LT3 = %q", lines)
			}
		}
	}
	want := parityExpect{calls: 2, text: tailU, finish: "stop", recovery: "recovered:tail_fence;tail_dropped,tail_unclosed", stop: shapeDroppedStop}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "旁白后单独一行写标记", literal: true, rounds: []parityRound{tailURound(), tailStop("I have finished the reply.\n" + endMarkerText)},
			want: want, check: dropped(len("I have finished the reply."))},
		{name: "旁白后接着写标记", literal: true, rounds: []parityRound{tailURound(), tailStop("好的，上一条回复已经完整。" + endMarkerText)},
			want: want, check: dropped(len("好的，上一条回复已经完整。" + endMarkerText))},
		{name: "没有标记的旁白", literal: true, rounds: []parityRound{tailURound(), tailStop(narration)},
			want: want, check: dropped(len(narration))},
	}))
}

// tailRewriteFirst 为从头重写的情形的第 1 轮正文：超过 64 字节，结尾的 go 代码块没闭合
const tailRewriteFirst = "示例代码如下，先定义一个函数再调用它：\n```go\nfunc main() {\n\tfmt.Println(\"hello\")\n}"

// TestTailCheckRewrite 核对轮以本条回复的开头重写（不少于 min(64, 已输出长度) 字节，接缝规则 4）、后文不同：这一轮丢弃，按核对前的 stop 结束（不是
// max_tokens；full- 加 FailureError 时也不出错误事件），recovery 为 tail_dropped,tail_unclosed，停止原因“结尾核对轮从头重写…”
func TestTailCheckRewrite(t *testing.T) {
	rewrite := tailRewriteFirst[:64] + "func other() {}\n```\n" + endMarkerText
	if !strings.HasPrefix(tailRewriteFirst, tailRewriteFirst[:64]) || len(tailRewriteFirst) <= 64 {
		t.Fatal("第 1 轮要超过 64 字节")
	}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "从头重写", literal: true, rounds: []parityRound{tailStop(tailRewriteFirst + "\n" + endMarkerText), tailStop(rewrite)},
			want: parityExpect{calls: 2, text: tailRewriteFirst, finish: "stop", recovery: "recovered:tail_fence;tail_dropped,tail_unclosed",
				stop: shapeRewriteStop},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if failed := rescueFailed(result.progress); len(failed) != 0 {
					t.Fatalf("按 stop 结束，不应报告续写失败：%+v", failed)
				}
			}},
	}))
}

// TestTailCheckBreak 核对轮没有以完成帧 stop 结束（断流）：只有闭合写法时放行（补上的闭合是安全的），写到一半的正文丢掉；新正文不到 1KB 都按核对前的
// stop 结束（结束事件带这一轮的错误，交给生成服务），记 tail_failed，不发下一轮断点续写
func TestTailCheckBreak(t *testing.T) {
	failedStop := func(t *testing.T, channel string, result parityRunResult) {
		noMarkerLeak(t, result.events)
		if stop := rescueResult(result.progress).Stop; !strings.HasPrefix(stop, "结尾核对轮中途断开（") || !strings.HasSuffix(stop, "，按核对前的 stop 结束") {
			t.Fatalf("停止原因 = %q", stop)
		}
	}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "只回闭合栅栏就断流", literal: true, rounds: []parityRound{tailURound(), {chunks: []parityChunk{pText("```")}}},
			want:  parityExpect{calls: 2, text: tailUClosed, finish: "stop", recovery: "recovered:tail_fence;tail_closed,tail_failed", trailerSeen: true},
			check: failedStop},
		{name: "闭合后写到一半断流", literal: true, rounds: []parityRound{tailURound(), {chunks: []parityChunk{pText("```\n\n补充：")}}},
			want: parityExpect{calls: 2, text: tailU, finish: "stop", recovery: "recovered:tail_fence;tail_dropped,tail_failed,tail_unclosed",
				trailerSeen: true, stop: shapeDroppedStop}},
	}))
}

// tailFirst 为 Playground 上的第 1 轮：tailU 之后单独一行写标记，以 stop 结束
func tailFirst() string {
	return longStream(longTextFrame(tailU+"\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15))
}

// tailRun 在 Playground 上发送请求（literal），返回事件、请求、进度与 INFO 说明
func tailRun(t *testing.T, upstream *longUpstream, request GenerateRequest) ([]Event, []longCall, []ContinuationProgress, *infoRecorder) {
	t.Helper()
	upstream.literal = true
	model, defaults := rescueModel()
	request.Model = model.ID
	infos := &infoRecorder{}
	ctx := variantContext(ContextWithRegenerationBudget(infos.context(context.Background()), NewRegenerationBudget()))
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	return events, calls, progress, infos
}

// TestTailCheckFailsEmpty 失败退回（docs/anti-truncation.md 3.5.5）：核对轮什么都没写就发送失败（HTTP 500、页面 NetworkError，同一轮原样再发一次后再失败）、只有思考就写到单轮上限、以
// PROHIBITED_CONTENT 结束而没有正文、请求被 promptFeedback 拦截、发送时 429（允许救援换号）——都按核对前的 stop 结束（只有思考那一例也不是 max_tokens），
// recovery 为 tail_kept,tail_failed,tail_unclosed，调用 2 次（前两种为 3 次，多一个标志 break_retry）：不交出 ResumableError、不换号、其他情形不重发、
// 不进拦截阶梯（没有 block_rewrite）；有错误的结束事件带原错误（CompletedTrailer）。long- 与 full-（加 FailureError：救不回时本来会返回错误）结果相同：结尾核对不会把模型表示写完的 stop 变成 partial 或错误
func TestTailCheckFailsEmpty(t *testing.T) {
	quota := &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	internal := &RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "internal error"}
	for _, test := range []struct {
		name    string
		second  string
		err     error
		trailer bool
		// reason 为停止原因里“结尾核对轮”与“，按核对前的 stop 结束”之间的部分（空为只核对前后缀）
		reason string
		// resent 为核对轮因传输失败没写出正文、同一轮原样再发了一次（以同一类断流再失败才退回）
		resent bool
	}{
		{name: "HTTP 500 无帧", err: internal, trailer: true, reason: "中途断开（流尾 HTTP 500）", resent: true},
		{name: "发送时页面 NetworkError", err: sendNetwork, trailer: true, reason: "中途断开（页面读流报错）", resent: true},
		{name: "只有思考就写到单轮上限", second: longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 8197, 8187)), reason: "只有思考"},
		{name: "PROHIBITED_CONTENT 无正文", second: longStream(longFinishFrame(8, "", 10, 0, 10)), reason: "被上游拦截（prohibited_content）"},
		{name: "promptFeedback", second: longStream(`[null,[2]]`), trailer: true, reason: "被上游拦截（prompt_other）"},
		{name: "发送时 429", err: quota, trailer: true},
	} {
		for _, full := range []bool{false, true} {
			name := test.name
			if full {
				name += "（full- 加 FailureError）"
			}
			t.Run(name, func(t *testing.T) {
				upstream := &longUpstream{streams: []string{tailFirst(), test.second, "不应再发"}}
				if test.err != nil {
					upstream.errs = map[int]error{1: test.err}
				}
				wantCalls, recovery := 2, "recovered:tail_fence;tail_kept,tail_failed,tail_unclosed"
				if test.resent {
					upstream.errs[2] = test.err
					wantCalls, recovery = 3, "recovered:tail_fence,interrupted;break_retry,tail_kept,tail_failed,tail_unclosed"
				}
				request := rescueRequest("")
				if full {
					request = fullRequest("")
					request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true, FailureError: true}
				}
				request.ResumeSwitch = true
				events, calls, progress, _ := tailRun(t, upstream, request)
				summary, finish, result := summarizeLong(events), rescueFinish(events), rescueResult(progress)
				if len(calls) != wantCalls || summary.text != tailU || len(summary.errs) != 0 || len(summary.finishes) != 1 || finish.FinishReason != "stop" ||
					finish.ProviderReason != "" || len(summary.usages) != 1 {
					t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
				}
				if result.Recovery != recovery || result.Result != "recovered" ||
					!strings.HasPrefix(result.Stop, "结尾核对轮"+test.reason) || !strings.HasSuffix(result.Stop, "，按核对前的 stop 结束") {
					t.Fatalf("结果 = %+v", result)
				}
				if (finish.CompletedTrailer != nil) != test.trailer {
					t.Fatalf("CompletedTrailer = %v，期望带错误 %v", finish.CompletedTrailer, test.trailer)
				}
				if test.err != nil && (finish.CompletedTrailer == nil || !strings.Contains(finish.CompletedTrailer.Error(), test.err.Error())) {
					t.Fatalf("结束事件应带原错误 %v：%v", test.err, finish.CompletedTrailer)
				}
				if failed := rescueFailed(progress); len(failed) != 0 {
					t.Fatalf("不应报告续写失败：%+v", failed)
				}
				for _, item := range progress {
					if item.Stage == ContinuationSwitching {
						t.Fatalf("不应换号：%+v", item)
					}
				}
			})
		}
	}
}

// TestTailCheckLongContinuation 核对轮写出 ≥1KB 之后才断流：真续写，照判定表断点续写，补上闭合后按 stop 结束；recovery 为
// recovered:tail_fence,interrupted;tail_more。核对轮写出 ≥1KB 退还名额：ANTI_TRUNCATION_MAX_ROUNDS=1 时之后的断点续写照样发得出
func TestTailCheckLongContinuation(t *testing.T) {
	long := "\n" + strings.Repeat("// 这一行注释写得长一些，凑够一千多字节。\n", 30)
	if len(long) < rescueProgressBytes+400 {
		t.Fatalf("核对轮新正文只有 %d 字节", len(long))
	}
	upstream := &longUpstream{streams: []string{
		tailFirst(),
		longStream(longTextFrame(long, false)),
		longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := rescueRequest("")
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 1}
	events, calls, progress, _ := tailRun(t, upstream, request)
	summary, result := summarizeLong(events), rescueResult(progress)
	if len(calls) != 3 || summary.text != tailU+long+"```" || rescueFinish(events).FinishReason != "stop" {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
	if result.Recovery != "recovered:tail_fence,interrupted;tail_more" || result.Rescues != 2 || result.Stop != "" {
		t.Fatalf("结果 = %+v", result)
	}
	if got := lastContents(calls[2].request, 1)[0]; got != "user:"+markedContinuationPrompt {
		t.Fatalf("第 3 轮应是断点续写：%q", got)
	}
}

// tailTagPrompt 为点名一个标签 <status> 的结尾核对提示（加了结束标记，渲染例 2）
var tailTagPrompt = "Your previous message ended while the <status> tag was still open. If the message is otherwise complete, write only the closing " +
	"tag </status> to finish it. Otherwise continue it from the exact point where it stops: output only the text that comes next, without " +
	"repeating, summarizing or restarting anything, and without any preamble, comment or explanation; keep the same language and formatting, " +
	"and write the closing tag </status> as soon as the content inside is complete. When the whole reply is finished, end it with [[END]] on its own line."

// TestTailCheckTag 自定义标签：行首打开的 <status> 到结尾没闭合，系统指令里有闭合写法（成对证据）时发结尾核对（渲染例 2），核对轮补 </status> 就收住
// （行内闭合，不需要分隔）；系统指令与历史里都没有闭合写法时不核对（调用 1 次，recovery 为空，LT2“标签没有成对写法”）；本条回复前文里出现过闭合写法
// 同样算证据；预填充里的闭合写法也算（预填充是对话的最后一条）
func TestTailCheckTag(t *testing.T) {
	first := "正文。\n<status>\nHP 10"
	for _, test := range []struct {
		name, system, prefill, first string
		// history 为历史里（用户提问之后、再一条用户消息之前）一条模型消息的各 part
		history              []Part
		calls                int
		text, recovery, skip string
	}{
		{name: "系统指令里有闭合写法", system: "状态栏格式：<status>…</status>", first: first, calls: 2, text: first + "</status>",
			recovery: "recovered:tail_tag;tail_closed"},
		{name: "没有成对写法", first: first, calls: 1, text: first, skip: shapeSkipNoPair},
		{name: "本条回复前文里有闭合写法", first: "<status>HP 9</status>\n" + first, calls: 2, text: "<status>HP 9</status>\n" + first + "</status>",
			recovery: "recovered:tail_tag;tail_closed"},
		{name: "预填充里有闭合写法", prefill: "<status>HP 8</status>\n", first: first, calls: 2, text: first + "</status>",
			recovery: "recovered:tail_tag;tail_closed"},
		{name: "历史里有闭合写法", history: []Part{{Text: "<status>HP 7</status>"}}, first: first, calls: 2, text: first + "</status>",
			recovery: "recovered:tail_tag;tail_closed"},
		{name: "只在思考里有闭合写法", history: []Part{{Text: "<status>HP 7</status>", Thought: true}, {Text: "好的。"}}, first: first, calls: 1,
			text: first, skip: shapeSkipNoPair},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(longTextFrame(test.first+"\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
				longStream(longTextFrame("</status>\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
			}}
			request := rescueRequest("")
			request.System = test.system
			if test.history != nil {
				request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: test.history},
					Content{Role: RoleUser, Parts: []Part{{Text: "继续写"}}})
			}
			if test.prefill != "" {
				request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: test.prefill}}})
			}
			events, calls, progress, infos := tailRun(t, upstream, request)
			summary, result := summarizeLong(events), rescueResult(progress)
			if len(calls) != test.calls || summary.text != test.text || rescueFinish(events).FinishReason != "stop" || result.Recovery != test.recovery {
				t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
			}
			noMarkerLeak(t, events)
			if test.calls == 2 {
				if got := lastContents(calls[1].request, 1)[0]; got != "user:"+tailTagPrompt {
					t.Fatalf("第 2 轮的提示 = %q", got)
				}
			}
			var skips []string
			if test.skip != "" {
				skips = []string{shapeSkipInfo + test.skip}
			}
			if lines := infos.matching(shapeSkipInfo); !slices.Equal(lines, skips) {
				t.Fatalf("LT2 = %q，期望 %q", lines, skips)
			}
		})
	}
}

// TestTailCheckTagHead 停在写到一半的标签头里（不包裹：标记独占一行、在栅栏外，按结尾删）：不要求成对证据，发结尾核对（TailCheckHeadPrompt 加标记句），
// 核对轮把标签头写完再接着写：收住了 1 个结构，recovery 为 recovered:tail_tag;tail_more,tail_short
func TestTailCheckTagHead(t *testing.T) {
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("前文。<span style=\"color:\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
		longStream(longTextFrame("red\">完</span>\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, progress, _ := tailRun(t, upstream, rescueRequest(""))
	summary, result := summarizeLong(events), rescueResult(progress)
	if len(calls) != 2 || summary.text != "前文。<span style=\"color:red\">完</span>" || result.Recovery != "recovered:tail_tag;tail_more,tail_short" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if got := lastContents(calls[1].request, 1)[0]; got != "user:"+TailCheckHeadPrompt+" "+endMarkerContinuationSentence {
		t.Fatalf("第 2 轮的提示 = %q", got)
	}
	if !slices.Equal(result.Triggers, []string{shapeLabelHead}) {
		t.Fatalf("原因 = %q", result.Triggers)
	}
}

// TestTailCheckMerged P1（合并）：第 1 轮以 stop 结束、缺标记，代码块没闭合：本来要发的标记核对换成结尾核对（结构提示加标记句，不是 MarkerCheckPrompt），
// 一轮顶两轮（调用 2 次，与原来的标记核对一样），recovery 为 recovered:tail_fence;tail_merged,tail_closed，不再发第 3 轮。关掉结尾核对时照原来发标记
// 核对（recovered:marker，MarkerCheckPrompt）
func TestTailCheckMerged(t *testing.T) {
	first := "示例：\n```go\nx := 1\n"
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprintf("off=%v", off), func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(longTextFrame(first, false), longFinishFrame(1, "", 10, 5, 15)),
				longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
				"不应再发",
			}}
			request := rescueRequest("")
			prompt, recovery, mode := tailFencePrompt, "recovered:tail_fence;tail_merged,tail_closed", ContinuationRescueShape
			if off {
				tailOff(&request)
				prompt, recovery, mode = MarkerCheckPrompt, "recovered:marker", ContinuationRescueMarker
			}
			events, calls, progress, _ := tailRun(t, upstream, request)
			summary, result := summarizeLong(events), rescueResult(progress)
			if len(calls) != 2 || summary.text != first+"```" || result.Recovery != recovery || result.Stop != "" {
				t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
			}
			if got := lastContents(calls[1].request, 1)[0]; got != "user:"+prompt {
				t.Fatalf("第 2 轮的提示 = %q", got)
			}
			if first := roundEndOf(progress, 1); first.Mode != mode || first.Prefill != ContinuationPrefillPrompt {
				t.Fatalf("第 1 轮结束的进度 = %+v", first)
			}
		})
	}
}

// TestTailCheckNativePrefill 原生预填充名单内的模型：结尾核对轮同样补用户消息（不原样以模型轮结尾），接续方式写“补用户消息”
func TestTailCheckNativePrefill(t *testing.T) {
	model, defaults := rescueModel()
	model.ID = "gemini-3-flash-preview"
	forgetPrefillRejection(t, model.ID)
	upstream := &longUpstream{streams: []string{tailFirst(), longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15))},
		literal: true}
	request := rescueRequest(model.ID)
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 || summarizeLong(events).text != tailUClosed || rescueResult(progress).Recovery != "recovered:tail_fence;tail_closed" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summarizeLong(events), rescueResult(progress))
	}
	if got := lastContents(calls[1].request, 1)[0]; got != "user:"+tailFencePrompt {
		t.Fatalf("第 2 轮应补用户消息：%q", got)
	}
	if first := roundEndOf(progress, 1); first.Prefill != ContinuationPrefillPrompt {
		t.Fatalf("接续方式 = %q", first.Prefill)
	}
}

// TestTailCheckNativeRejected 原生预填充名单内的模型、结尾核对轮发送时被上游以“不接受以模型轮结尾”拒绝（400）：结尾核对轮本来就补了用户消息，不按原生
// 预填充被拒改发（不重发、不记拒绝），按失败退回照核对前的 stop 结束
func TestTailCheckNativeRejected(t *testing.T) {
	model, defaults := rescueModel()
	model.ID = "gemini-3-flash-preview"
	forgetPrefillRejection(t, model.ID)
	rejected := &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}
	upstream := &longUpstream{streams: []string{tailFirst(), "", "不应再发"}, errs: map[int]error{1: rejected}, literal: true}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if result := rescueResult(progress); len(calls) != 2 || summarizeLong(events).text != tailU || rescueFinish(events).FinishReason != "stop" ||
		result.Recovery != "recovered:tail_fence;tail_kept,tail_failed,tail_unclosed" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summarizeLong(events), result)
	}
	if !NativePrefillModel(model.ID) || prefillRecentlyRejected(ChannelPlayground, model.ID, time.Now()) {
		t.Fatal("结尾核对轮被拒不应记成原生预填充被拒")
	}
}

// TestTailCheckToolHint 工具说明：第 1 轮有想调工具的迹象（结束说明里的调用）时，P2 的结尾核对轮不加说明（模型已表示写完，只请它补闭合）；与标记核对
// 合并的 P1 照标记核对的规则加说明
func TestTailCheckToolHint(t *testing.T) {
	message := `Malformed function call: print(default_api.google_search(queries=["x"]))`
	for _, test := range []struct {
		name, first string
		hint        bool
	}{
		{name: "P2", first: tailU + "\n" + endMarkerText},
		{name: "P1", first: tailU + "\n", hint: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(longTextFrame(test.first, false), wrapFinishWithMessage(1, message)),
				longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
			}}
			_, calls, progress, _ := tailRun(t, upstream, rescueRequest(""))
			if len(calls) != 2 || !strings.HasPrefix(rescueResult(progress).Recovery, "recovered:tail_fence;") {
				t.Fatalf("调用=%d 结果=%+v", len(calls), rescueResult(progress))
			}
			if hinted := calls[1].request.toolHint != ""; hinted != test.hint {
				t.Fatalf("工具说明 = %q，期望加 %v", calls[1].request.toolHint, test.hint)
			}
		})
	}
}

// TestTailCheckMergedResend P1 的核对轮被 promptFeedback 拦截（第 17 行）：重发与被拦的那次逐字节相同（仍是结尾核对的提示），内容标志只按重发的那一轮记一次
func TestTailCheckMergedResend(t *testing.T) {
	first := "示例：\n```go\nx := 1\n"
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame(first, false), longFinishFrame(1, "", 10, 5, 15)),
		longStream(`[null,[2]]`),
		longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, progress, _ := tailRun(t, upstream, rescueRequest(""))
	summary, result := summarizeLong(events), rescueResult(progress)
	if len(calls) != 3 || summary.text != first+"```" || result.Recovery != "recovered:tail_fence,prompt_other;tail_merged,tail_closed" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if fmt.Sprint(calls[1].body) != fmt.Sprint(calls[2].body) || lastContents(calls[2].request, 1)[0] != "user:"+tailFencePrompt {
		t.Fatalf("重发应与被拦的那次逐字节相同：%q", lastContents(calls[2].request, 1))
	}
}

// TestTailCheckAfterMarkerCheck 每请求最多 2 轮核对：第 1 轮缺标记、结构闭合，先发一轮标记核对；核对轮接着写又打开了代码块、把标记写在里面（例外 3 删掉），
// 再发一轮结尾核对（P2），共 3 次调用，recovery 为 recovered:marker,tail_fence;tail_closed
func TestTailCheckAfterMarkerCheck(t *testing.T) {
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一段。", false), longFinishFrame(1, "", 10, 5, 15)),
		longStream(longTextFrame("\n```python\nx=1\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
		longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, progress, _ := tailRun(t, upstream, rescueRequest(""))
	summary, result := summarizeLong(events), rescueResult(progress)
	if len(calls) != 3 || summary.text != "第一段。\n```python\nx=1\n```" || result.Recovery != "recovered:marker,tail_fence;tail_closed" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if got := lastContents(calls[1].request, 1)[0]; got != "user:"+MarkerCheckPrompt {
		t.Fatalf("第 2 轮应是标记核对：%q", got)
	}
	if got := lastContents(calls[2].request, 1)[0]; got != "user:"+fmt.Sprintf(TailCheckFencePrompt, "```")+" "+endMarkerContinuationSentence {
		t.Fatalf("第 3 轮应是结尾核对：%q", got)
	}
}

// TestTailCheckBudget 小护栏（P2 不经 guard）：ANTI_TRUNCATION_MAX_ROUNDS=1、第 1 轮断流后续写用掉了那 1 轮（不到 1KB，不退还），续写轮以“写完了”结束而
// 代码块没闭合：不核对，照 stop 结束（recovered:interrupted，不是 partial），LT2“救援轮数已用完（1）”
func TestTailCheckBudget(t *testing.T) {
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("示例：\n```go\nfunc main() {", false)),
		longStream(longTextFrame("}\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
		"不应再发",
	}}
	request := rescueRequest("")
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 1}
	events, calls, progress, infos := tailRun(t, upstream, request)
	summary, result := summarizeLong(events), rescueResult(progress)
	if len(calls) != 2 || summary.text != tailU || rescueFinish(events).FinishReason != "stop" || result.Recovery != "recovered:interrupted" ||
		result.Result != "recovered" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if lines := infos.matching(shapeSkipInfo); !slices.Equal(lines, []string{shapeSkipInfo + "救援轮数已用完（1）"}) {
		t.Fatalf("LT2 = %q", lines)
	}
}

// TestTailCheckTrailer 完成帧 stop 之后流尾报错：不可续写（403）时不在刚报错的账号上再发一轮（调用 1 次，LT2“完成帧 stop 之后流尾报错”），可续写（500）
// 时照发
func TestTailCheckTrailer(t *testing.T) {
	for _, test := range []struct {
		name, trailer string
		calls         int
		recovery      string
		skip          []string
	}{
		{name: "流尾 403", trailer: `[7,"The caller does not have permission"]`, calls: 1, skip: []string{shapeSkipInfo + shapeSkipTrailer}},
		{name: "流尾 500", trailer: `[13,"internal error"]`, calls: 2, recovery: "recovered:tail_fence;tail_closed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				regenStream(test.trailer, longTextFrame(tailU+"\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
				longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
			}}
			events, calls, progress, infos := tailRun(t, upstream, rescueRequest(""))
			if result := rescueResult(progress); len(calls) != test.calls || rescueFinish(events).FinishReason != "stop" || result.Recovery != test.recovery {
				t.Fatalf("调用=%d 结果=%+v", len(calls), result)
			}
			if lines := infos.matching(shapeSkipInfo); !slices.Equal(lines, test.skip) {
				t.Fatalf("LT2 = %q", lines)
			}
		})
	}
}

// TestTailCheckLadder 与拦截救援阶梯共存：核对轮写出 1KB 以上之后被 PROHIBITED_CONTENT 拦截：不退回，照阶梯续写（新断点从级 1 原样续写），触发码同时有
// tail_fence 与拦截原因
func TestTailCheckLadder(t *testing.T) {
	long := "\n" + strings.Repeat("// 这一行注释写得长一些，凑够一千多字节。\n", 30)
	upstream := &longUpstream{streams: []string{
		tailFirst(),
		longStream(longTextFrame(long, false), longFinishFrame(8, "", 10, 5, 15)),
		longStream(longTextFrame("```\n"+endMarkerText, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, progress, _ := tailRun(t, upstream, rescueRequest(""))
	summary, result := summarizeLong(events), rescueResult(progress)
	if len(calls) != 3 || summary.text != tailU+long+"```" || result.Recovery != "recovered:tail_fence,prohibited_content;tail_more" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if got := lastContents(calls[2].request, 1)[0]; got != "user:"+markedContinuationPrompt {
		t.Fatalf("第 3 轮应原样续写（阶梯级 1）：%q", got)
	}
}

// TestTailCheckWrap 包裹的 full-：最后一个有效 final 为 more=false（W2）、本轮完成帧 stop 而代码块没闭合时发结尾核对（回执续接，最新一批最后一条回执带
// wrapInstructionTailFence，开头 wrapTailLeadDelivered；方式“结尾核对”）；核对轮 final 段间分隔在栅栏内补 \n、收住。核对轮回 content="" 或什么都没回为
// tail_kept（照 W2、核对过按 stop 结束，不记 tail_failed）；回一段 more=true 不算“发一段就停”（不降级、不记 one_chunk），照 W5 回执续接；W7（more 未
// 表态）与结尾核对合并（回执以 wrapTailLeadUndecided 开头，tail_merged）；W2 而本轮完成帧不是 stop（被拦截）不核对；停在标签头里时核对轮第一段直接接上，
// 不补段间分隔
func TestTailCheckWrap(t *testing.T) {
	first := parityRound{chunks: []parityChunk{pFinal("示例：\n```go\nfunc main() {", false), pFinish("STOP")}}
	opened := "示例：\n```go\nfunc main() {"
	fenceReceipt := receiptCheck(1, receiptWith("The chunks above were delivered, but the reply ends inside a code block that was never closed. "+
		"If the entire reply is otherwise complete, call final once with content \"```\" and more=false. Otherwise continue from exactly where the "+
		"last delivered chunk ends, without repeating anything, close the code block with the line ``` as soon as its content is complete, and set "+
		"more=false only on the chunk that completes the entire reply."))
	shapeMode := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		if first := roundEndOf(result.progress, 1); !first.Next || first.Mode != ContinuationRescueShape || first.Prefill != ContinuationPrefillReceipt ||
			first.Trigger != shapeTriggerFence {
			t.Fatalf("第 1 轮结束的进度 = %+v", first)
		}
		for _, line := range result.wrapLogs() {
			if strings.Contains(line, "降级") {
				t.Fatalf("不应降级：%q", line)
			}
		}
	}
	both := func(checks ...func(t *testing.T, channel string, result parityRunResult)) func(t *testing.T, channel string, result parityRunResult) {
		return func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			for _, check := range checks {
				check(t, channel, result)
			}
		}
	}
	runWrapParityCases(t, []parityCase{
		{name: "W2 后补上闭合", rounds: []parityRound{first, {chunks: []parityChunk{pFinal("}\n```", false), pFinish("STOP")}}},
			want:  parityExpect{calls: 2, text: opened + "\n}\n```", finish: "stop", recovery: "recovered:tail_fence;tail_more,tail_short"},
			check: both(fenceReceipt, shapeMode)},
		{name: "核对轮回空串", rounds: []parityRound{first, {chunks: []parityChunk{pFinal("", false), pFinish("STOP")}}},
			want:  parityExpect{calls: 2, text: opened, finish: "stop", recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: shapeStillOpenStop},
			check: both(fenceReceipt, shapeMode)},
		{name: "核对轮什么都没回", rounds: []parityRound{first, {chunks: []parityChunk{pFinish("STOP")}}},
			want:  parityExpect{calls: 2, text: opened, finish: "stop", recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: shapeStillOpenStop},
			check: both(fenceReceipt, shapeMode)},
		{name: "核对轮回一段 more=true", rounds: []parityRound{first, {chunks: []parityChunk{pFinal("}\n", true), pFinish("STOP")}},
			{chunks: []parityChunk{pFinal("```", false), pFinish("STOP")}}},
			want:  parityExpect{calls: 3, text: opened + "\n}\n```", finish: "stop", recovery: "recovered:tail_fence,more;tail_more,tail_short"},
			check: both(fenceReceipt, shapeMode, receiptCheck(2, receiptWith(wrapInstructionNormal)))},
		{name: "W7 合并", rounds: []parityRound{
			{chunks: []parityChunk{pCalls(fCall(wrapFunctionName, `{"content":"示例：\n`+"```"+`go\nfunc main() {"}`, "")), pFinish("STOP")}},
			{chunks: []parityChunk{pFinal("```", false), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: opened + "\n```", finish: "stop", recovery: "recovered:tail_fence;tail_merged,tail_closed"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				receipts := lastReceipts(t, result, 1)
				if !strings.Contains(receipts[len(receipts)-1], `"instruction":"The last chunk did not state whether the reply is finished, and the reply ends inside a code block`) {
					t.Fatalf("W7 合并的回执 = %s", receipts[len(receipts)-1])
				}
			}},
		{name: "W2 而完成帧是 SAFETY", rounds: []parityRound{{chunks: []parityChunk{pFinal(opened, false), pFinish("SAFETY")}}},
			want: parityExpect{calls: 1, text: opened, finish: "stop"}},
		{name: "停在标签头里", rounds: []parityRound{
			{chunks: []parityChunk{pFinal("前文。<span style=\"color:", false), pFinish("STOP")}},
			{chunks: []parityChunk{pFinal("red\">完</span>", false), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "前文。<span style=\"color:red\">完</span>", finish: "stop", recovery: "recovered:tail_tag;tail_more,tail_short"},
			check: receiptCheck(1, receiptWith("The chunks above were delivered, but the reply stopped in the middle of a markup tag. Continue from "+
				"exactly where the last delivered chunk ends: finish that tag first, do not repeat anything, and set more=false only on the chunk that "+
				"completes the entire reply."))},
	})
}

// TestTailCheckVerdict P2 的判定与小护栏（shapeVerdict，单元）：先看这一轮的内容与请求形态、结构是否没闭合（不满足不写日志），被附加规则拦下的写原因，
// 然后依次是已核对过结尾（不写日志）、完成帧 stop 之后的流尾错误、MALFORMED_RESPONSE、救援轮数、剩余输出额度、64 轮
func TestTailCheckVerdict(t *testing.T) {
	stop := &Event{Kind: EventFinish, FinishReason: "stop"}
	base := roundOutcome{round: 1, finish: stop, delivered: true, visible: 10, marker: true, markerAtEnd: true, shapeCand: &tailFenceCheck}
	plan := &longOutputPlan{}
	for _, test := range []struct {
		name    string
		modify  func(*roundOutcome, *rescueRun, *longOutputPlan, *GenerateRequest)
		left    int64
		round   int
		pending bool
		sent    bool
		skip    string
	}{
		{name: "照发", left: 256, sent: true},
		{name: "第 0 轮已交出", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { o.round = 0 }, left: 1000, sent: true},
		{name: "第 0 轮还没交出", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.round, o.delivered = 0, false
		}, left: 1000},
		{name: "本轮有调用", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { o.tools = true }, left: 1000},
		{name: "策略提示帧嫌疑", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { o.policy = true }, left: 1000},
		{name: "读不出的结束原因", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { o.unreadable = true }, left: 1000},
		{name: "没有可见正文", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { o.visible = 0 }, left: 1000},
		{name: "兜底信号还没消费", left: 1000, pending: true},
		{name: "官网续写", modify: func(_ *roundOutcome, _ *rescueRun, p *longOutputPlan, _ *GenerateRequest) { p.official = true }, left: 1000, sent: true},
		{name: "官网续写的前几段交出过调用", modify: func(o *roundOutcome, _ *rescueRun, p *longOutputPlan, _ *GenerateRequest) {
			p.official, o.called = true, true
		}, left: 1000},
		{name: "结构化输出", modify: func(_ *roundOutcome, _ *rescueRun, p *longOutputPlan, _ *GenerateRequest) { p.structured = true }, left: 1000},
		{name: "必须调用", modify: func(_ *roundOutcome, _ *rescueRun, _ *longOutputPlan, r *GenerateRequest) {
			r.Tools.ToolConfig.Mode = "required"
		}, left: 1000},
		{name: "结构闭合", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { o.shapeCand = nil }, left: 1000},
		{name: "裸 ~~~", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.shapeCand, o.shapeSkip = nil, shapeSkipBare
		}, left: 1000, skip: shapeSkipBare},
		{name: "已核对过结尾（裸 ~~~ 也不写）", modify: func(o *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.shapeCand, o.shapeSkip = nil, shapeSkipBare
			run.same.take(sameCauseShape)
		}, left: 1000},
		{name: "已核对过结尾", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			run.same.take(sameCauseShape)
		}, left: 1000},
		{name: "标记核对用过不影响", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			run.same.take(sameCauseCheck)
		}, left: 1000,
			sent: true},
		{name: "完成帧不是 stop", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.finish = &Event{Kind: EventFinish, FinishReason: "safety"}
		}, left: 1000},
		{name: "完成帧之后出错", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.err = &ContinuationInterruptedError{Cause: &RoundDeadlineError{Stage: RoundDeadlineQuiet}}
		}, left: 1000},
		{name: "流尾 4xx", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.finish = &Event{Kind: EventFinish, FinishReason: "stop", CompletedTrailer: &CompletedTrailerError{
				Err: &RPCError{Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7}, Finish: "stop"}}
		}, left: 1000, skip: shapeSkipTrailer},
		{name: "流尾 5xx", modify: func(o *roundOutcome, _ *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			o.finish = &Event{Kind: EventFinish, FinishReason: "stop", CompletedTrailer: &CompletedTrailerError{
				Err: &RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13}, Finish: "stop"}}
		}, left: 1000, sent: true},
		{name: "malformed_response 续写过", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			run.same.take(sameCauseMalformed)
		}, left: 1000, skip: shapeSkipMalformed},
		{name: "交出前因 malformed_response 重新生成过", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			run.malformedRegenerated = true
		}, left: 1000, skip: shapeSkipMalformed},
		{name: "救援轮数已用完", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) { run.rescues = 5 }, left: 1000,
			skip: "救援轮数已用完（5）"},
		{name: "退还过名额", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			run.rescues, run.refunded = 5, 1
		}, left: 1000,
			sent: true},
		{name: "救援轮数达到硬上限", modify: func(_ *roundOutcome, run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) {
			run.rescues, run.refunded = rescueHardCap, rescueHardCap
		}, left: 1000, skip: "救援轮数达到硬上限（16）"},
		{name: "剩余输出额度不足", left: 255, skip: "剩余输出额度不足 256"},
		{name: "达到最多轮数", left: 1000, round: longOutputMaxRounds - 1, skip: shapeSkipRounds},
		{name: "最多轮数之前一轮", left: 1000, round: longOutputMaxRounds - 2, sent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRescueRun(rescueRequest("m"), nil)
			outcome, testPlan, request := base, *plan, rescueRequest("m")
			if test.modify != nil {
				test.modify(&outcome, run, &testPlan, &request)
			}
			check, skip := run.shapeVerdict(&testPlan, request, outcome, test.left, test.round, test.pending)
			if (check != nil) != test.sent || skip != test.skip {
				t.Fatalf("核对=%v 原因=%q，期望 %v %q", check, skip, test.sent, test.skip)
			}
		})
	}
}

// TestTailCheckCandidate 触发口径（shapeCandidate）：信息串不是单个语言名的 ~~~（没有信息串，或 "~~~ 次日 ~~~" 一类分隔线、唱词写法）不触发（裸 ~~~
// 栅栏），栅栏长度超过 16 不触发（闭合写法无法点名），引用块里的栅栏闭合写法
// 带同样层数的 >；标签从最内层往外最多取 3 个、遇到第一个没有成对证据的就停（本条回复里的闭合写法也算），名字太长时无法点名；停在标签头里不要求证据；
// 类别没开着时不触发也不写原因；HTML 容器与 HTML 注释里的标签不算
func TestTailCheckCandidate(t *testing.T) {
	evidence := func(names ...string) func(string) bool {
		return func(name string) bool { return slices.Contains(names, name) }
	}
	long := "<" + strings.Repeat("a", 33) + ">"
	for _, test := range []struct {
		name, text string
		classes    replytail.Classes
		evidence   func(string) bool
		want       *shapeCheck
		skip       string
	}{
		{name: "代码块", text: "```go\nx", want: &tailFenceCheck},
		{name: "四个反引号", text: "````md\nx", want: &shapeCheck{class: replytail.ClassFence, closer: "````"}},
		{name: "带信息串的 ~~~", text: "~~~python\nx", want: &shapeCheck{class: replytail.ClassFence, closer: "~~~"}},
		{name: "引用块里", text: "> ```go\n> x", want: &shapeCheck{class: replytail.ClassFence, closer: "> ```"}},
		{name: "裸 ~~~", text: "第一幕\n~~~\n第二幕", skip: shapeSkipBare},
		{name: "~~~ 次日 ~~~", text: "她推开门。\n\n~~~ 次日 ~~~\n\n阳光洒进来。", skip: shapeSkipBare},
		{name: "~~~ 唱词", text: "她轻声哼着：\n~~~啦啦啦~~~", skip: shapeSkipBare},
		{name: "~~~ 接全角波浪号", text: "第一幕\n~~~～～～\n第二幕", skip: shapeSkipBare},
		{name: "~~~ 空格后的语言名", text: "~~~ c++\nint x;", want: &shapeCheck{class: replytail.ClassFence, closer: "~~~"}},
		{name: "栅栏太长", text: strings.Repeat("`", 17) + "go\nx", skip: shapeSkipUnnamed},
		{name: "栅栏 16 个", text: strings.Repeat("`", 16) + "go\nx", want: &shapeCheck{class: replytail.ClassFence, closer: strings.Repeat("`", 16)}},
		{name: "只开 tag 时代码块不触发", text: "```go\nx", classes: replytail.ClassTag},
		{name: "代码块与标签都没闭合按代码块", text: "<status>\n```go\nx", evidence: evidence("status"), want: &tailFenceCheck},
		{name: "一个标签", text: "<status>\nHP", evidence: evidence("status"), want: &tailOneTag},
		{name: "两个标签", text: "<scene>\n<status>\nHP", evidence: evidence("status", "scene"), want: &tailTwoTags},
		{name: "最多三个", text: "<one>\n<two>\n<three>\n<four>\nx", evidence: evidence("one", "two", "three", "four"),
			want: &shapeCheck{class: replytail.ClassTag, tags: []string{"two", "three", "four"}}},
		{name: "外层没有证据就停", text: "<scene>\n<status>\nHP", evidence: evidence("status"), want: &tailOneTag},
		{name: "内层没有证据", text: "<scene>\n<status>\nHP", evidence: evidence("scene"), skip: shapeSkipNoPair},
		{name: "本条回复里的闭合写法", text: "<status>1</status>\n<status>\nHP", want: &tailOneTag},
		{name: "大小写照原样", text: "<Status>\nHP", evidence: evidence("status"), want: &shapeCheck{class: replytail.ClassTag, tags: []string{"Status"}}},
		{name: "名字太长", text: long + "\nx", evidence: evidence(strings.Repeat("a", 33)), skip: shapeSkipUnnamed},
		{name: "标签头", text: "前文。<span style=\"color:", want: &tailHeadCheck},
		{name: "只开 fence 时标签不触发", text: "<status>\nHP", classes: replytail.ClassFence, evidence: evidence("status")},
		{name: "HTML 容器", text: "<details>\n<summary>概要</summary>\n内容"},
		{name: "注释里的标签", text: "<!--\n<status>\n-->\n正文。", evidence: evidence("status")},
		{name: "闭合的", text: "```go\nx\n```"},
	} {
		t.Run(test.name, func(t *testing.T) {
			classes := test.classes
			if classes == 0 {
				classes = replytail.DefaultClasses
			}
			got, skip := shapeCandidate(replytail.Classify("", test.text), classes, test.evidence)
			if skip != test.skip || (got == nil) != (test.want == nil) || got != nil && fmt.Sprint(*got) != fmt.Sprint(*test.want) {
				t.Fatalf("结果 %+v %q，期望 %+v %q", got, skip, test.want, test.skip)
			}
		})
	}
}

// TestTailCheckGate 收口检查（shapeGate.apply，单元）：只回标记或空回复、包裹 more=true 原样放行；以 stop 结束时收住至少一个结构就放行（之后另开的结构
// 不影响），没收住的丢掉、只放行结尾的标记；没有以 stop 结束时只有闭合写法、并且真收住了结构才放行（粘在上一行末尾的闭合栅栏不算）；第一行前言加
// 闭合时去掉前言（核对前的正文以换行结尾时连换行一起去掉）。passed 只在真放行了回复（收住了结构，或包裹 more=true 而不只是空白）时为真
func TestTailCheckGate(t *testing.T) {
	before := replytail.Classify("", tailU)
	for _, test := range []struct {
		name, base, text   string
		complete, moreTrue bool
		noMarker           bool
		// keep 为 shapeGate.keep，kept 为因它照样放行（不算收住了结构，passed 为假）
		keep, kept       bool
		want             string
		dropped, trimmed int
	}{
		{name: "闭合加标记", text: "\n```\n[[END]]", complete: true, want: "\n```\n[[END]]"},
		{name: "只回标记", text: "\n[[END]]", complete: true, want: "\n[[END]]"},
		{name: "空回复", text: "  \n", complete: true, want: "  \n"},
		{name: "包裹 more=true", text: "旁白", complete: true, moreTrue: true, noMarker: true, want: "旁白"},
		{name: "包裹 more=true 只有空白", text: "\n", complete: true, moreTrue: true, noMarker: true, want: "\n"},
		{name: "旁白", text: "旁白。\n[[END]]", complete: true, want: "\n[[END]]", dropped: len("旁白。")},
		{name: "标记不独占一行", text: "旁白。[[END]]", complete: true, want: "", dropped: len("旁白。[[END]]")},
		{name: "闭合后另开结构", text: "\n```\n<note>\nx\n[[END]]", complete: true, want: "\n```\n<note>\nx\n[[END]]"},
		{name: "接着写再闭合", text: "\n// x\n```\n[[END]]", complete: true, want: "\n// x\n```\n[[END]]"},
		{name: "没以 stop 结束只有闭合", text: "\n```", want: "\n```"},
		{name: "没以 stop 结束写到一半", text: "\n// x\n```\n补充：", want: "", dropped: len("\n// x\n```\n补充：")},
		{name: "前言", text: "好的：\n```\n[[END]]", complete: true, want: "\n```\n[[END]]", trimmed: len("好的：")},
		{name: "前言（上文以换行结尾）", base: tailU + "\n", text: "好的：\n```\n[[END]]", complete: true, want: "```\n[[END]]", trimmed: len("好的：\n")},
		{name: "前言后面不只是闭合", text: "好的：\n// x\n```\n[[END]]", complete: true, want: "好的：\n// x\n```\n[[END]]"},
		{name: "前言后面什么都没有", text: "好的：\n[[END]]", complete: true, want: "\n[[END]]", dropped: len("好的：")},
		{name: "前言但没收住", text: "好的：\n旁白\n[[END]]", complete: true, want: "\n[[END]]", dropped: len("好的：\n旁白")},
		{name: "粘在行末的闭合栅栏（没以 stop 结束）", base: "步骤：\n- ```bash\nnpm i", text: "```", want: "", dropped: len("```")},
		{name: "粘在行末的闭合栅栏（stop）", base: "步骤：\n- ```bash\nnpm i", text: "```\n[[END]]", complete: true, want: "\n[[END]]",
			dropped: len("```")},
		{name: "列表里的栅栏补了换行（没以 stop 结束）", base: "步骤：\n- ```bash\nnpm i", text: "\n```", want: "\n```"},
		{name: "照样放行：没以 stop 结束写到一半", keep: true, kept: true, text: "\n// x\n```\n补充：", want: "\n// x\n```\n补充："},
		{name: "照样放行：前言但没收住", keep: true, kept: true, text: "好的：\n旁白", want: "好的：\n旁白"},
		{name: "照样放行：只有闭合照旧", keep: true, text: "\n```", want: "\n```"},
		{name: "照样放行：前言照旧去掉", keep: true, text: "好的：\n```", want: "\n```", trimmed: len("好的：")},
		{name: "照样放行只管没以 stop 结束的", keep: true, text: "旁白。\n[[END]]", complete: true, want: "\n[[END]]", dropped: len("旁白。")},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := test.base
			if base == "" {
				base = tailU
			}
			gate := &shapeGate{base: base, before: replytail.Classify("", base), marker: !test.noMarker, keep: test.keep}
			if test.base == "" {
				gate.before = before
			}
			got := gate.apply(test.text, test.complete, test.moreTrue)
			if got != test.want || gate.dropped != test.dropped || gate.trimmed != test.trimmed || gate.changed() != (test.dropped > 0 || test.trimmed > 0) {
				t.Fatalf("放行 %q（丢 %d、去前言 %d），期望 %q（%d、%d）", got, gate.dropped, gate.trimmed, test.want, test.dropped, test.trimmed)
			}
			// passed：真放行了回复（收住了结构，或包裹 more=true），接缝扣着的非正文事件只跟着这样的回复交出；空白、只回标记、被丢掉与因 keep 放行的回复不算
			if passed := test.dropped == 0 && !test.kept && strings.TrimSpace(strings.ReplaceAll(test.want, endMarkerText, "")) != ""; gate.passed != passed {
				t.Fatalf("passed = %v，期望 %v", gate.passed, passed)
			}
		})
	}
}

// TestTailCheckAfter 失败退回（shapeAfter，单元）：按顺序取第一条命中的
func TestTailCheckAfter(t *testing.T) {
	stop := &Event{Kind: EventFinish, FinishReason: "stop"}
	other := &Event{Kind: EventFinish, FinishReason: "other"}
	blocked := &Event{Kind: EventFinish, FinishReason: "prohibited_content"}
	breakErr := &ContinuationInterruptedError{Cause: &RoundDeadlineError{Stage: RoundDeadlineQuiet}}
	rescue := roundVerdict{action: actionRescue, kind: rescueBreak, flags: []string{"same_cause"}, recordCause: "policy_frame"}
	for _, test := range []struct {
		name                  string
		verdict               roundVerdict
		outcome               roundOutcome
		fresh                 int
		ungated               bool
		dropped, rewrite      bool
		clean                 bool
		ended                 bool
		stop                  string
		wantDropped, wantFail bool
	}{
		{name: "收口检查丢掉了回复（stop）", verdict: roundVerdict{action: actionEnd}, outcome: roundOutcome{finish: stop}, dropped: true, clean: true,
			ended: true, stop: shapeDroppedStop, wantDropped: true},
		{name: "收口检查丢掉了回复（断流）", verdict: rescue, dropped: true, ended: true, stop: shapeDroppedStop, wantDropped: true, wantFail: true},
		{name: "从头重写", verdict: roundVerdict{action: actionGraceful, recordCause: "rewrite"}, rewrite: true, clean: true, ended: true,
			stop: shapeRewriteStop, wantDropped: true},
		{name: "交回错误", verdict: roundVerdict{action: actionReturn}},
		{name: "延长轮", verdict: roundVerdict{action: actionExtend}},
		{name: "stop 照上游结束", verdict: roundVerdict{action: actionEnd, stop: markerStillMissingStop}, outcome: roundOutcome{finish: stop}},
		{name: "W2", verdict: roundVerdict{action: actionEnd, complete: true}, outcome: roundOutcome{finish: other}},
		{name: "核对通过", verdict: roundVerdict{action: actionEnd, checkPassed: true}, outcome: roundOutcome{err: breakErr}},
		{name: "W5 有进展", verdict: roundVerdict{action: actionRescue, kind: rescueWrapMore}, outcome: roundOutcome{finish: stop, progress: true}},
		{name: "W5 没有进展", verdict: roundVerdict{action: actionRescue, kind: rescueWrapMore}, outcome: roundOutcome{finish: stop}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "没有回复"), wantFail: true},
		{name: "1KB 以上的真续写", verdict: rescue, outcome: roundOutcome{err: breakErr}, fresh: rescueProgressBytes},
		{name: "不到 1KB 就断流", verdict: rescue, outcome: roundOutcome{err: breakErr}, fresh: rescueProgressBytes - 1, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "中途断开（正文开始后上游静默）"), wantFail: true},
		{name: "窗口凑满放行过（不经收口检查）之后断流", verdict: rescue, outcome: roundOutcome{err: breakErr}, fresh: rescueProgressBytes - 10, ungated: true},
		{name: "窗口凑满放行过，收口检查仍先看丢弃", verdict: rescue, ungated: true, dropped: true, ended: true, stop: shapeDroppedStop,
			wantDropped: true, wantFail: true},
		{name: "流结束前没有完成帧", verdict: rescue, outcome: roundOutcome{err: errMissingFinishFrame}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "中途断开（流结束前没有完成帧）"), wantFail: true},
		{name: "流尾 503", verdict: rescue, outcome: roundOutcome{err: &RPCError{Method: "GenerateContent", StatusCode: 503, Code: 14}}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "中途断开（流尾 HTTP 503）"), wantFail: true},
		{name: "发送时 429", verdict: rescue, outcome: roundOutcome{err: &RPCError{Method: "GenerateContent", StatusCode: 429, Code: 8}}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "出错（流尾 HTTP 429）"), wantFail: true},
		{name: "请求被拦截", verdict: rescue, outcome: roundOutcome{err: &PromptFeedbackError{Reason: "other"}}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "被上游拦截（prompt_other）"), wantFail: true},
		{name: "体面结束", verdict: roundVerdict{action: actionGraceful}, outcome: roundOutcome{finish: other}, fresh: 10, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "异常结束（other）"), wantFail: true},
		{name: "被拦截", verdict: rescue, outcome: roundOutcome{finish: blocked}, ended: true, stop: fmt.Sprintf(shapeFailedStop, "被上游拦截（prohibited_content）"),
			wantFail: true},
		{name: "如实结束", verdict: roundVerdict{action: actionBlocked}, outcome: roundOutcome{unreadable: true}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "结束原因读不出"), wantFail: true},
		{name: "策略提示帧嫌疑", verdict: roundVerdict{action: actionGraceful}, outcome: roundOutcome{finish: stop, policy: true}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "策略提示帧嫌疑"), wantFail: true},
		{name: "只有思考写到上限", verdict: roundVerdict{action: actionEnd, stop: "本轮没有新的正文（思考占满单轮上限），不续写"},
			outcome: roundOutcome{finish: &Event{Kind: EventFinish, FinishReason: "max_tokens"}, reasoning: true}, ended: true,
			stop: fmt.Sprintf(shapeFailedStop, "只有思考"), wantFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, state := shapeAfter(test.verdict, test.outcome, test.fresh, test.ungated, test.dropped, test.rewrite, test.clean)
			if test.ended {
				want := roundVerdict{action: actionEnd, checkPassed: true, stop: test.stop, noteStop: true, recordCause: test.verdict.recordCause}
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("判定 = %+v，期望 %+v", got, want)
				}
			} else if fmt.Sprint(got) != fmt.Sprint(test.verdict) {
				t.Fatalf("判定不应改：%+v", got)
			}
			if state.dropped != test.wantDropped || state.failed != test.wantFail {
				t.Fatalf("结局 = %+v，期望丢弃 %v、失败 %v", state, test.wantDropped, test.wantFail)
			}
		})
	}
}

// TestTailCheckOutcomeFlags 内容标志（noteShapeOutcome）：四选一，tail_more 另可带 tail_short（闭合以外不到 64 字节），失败退回另记 tail_failed
func TestTailCheckOutcomeFlags(t *testing.T) {
	for _, test := range []struct {
		name, added string
		state       shapeRoundState
		want        []string
	}{
		{name: "丢弃", added: "", state: shapeRoundState{dropped: true, failed: true}, want: []string{"tail_dropped", "tail_failed"}},
		{name: "没有新正文", added: " \n", want: []string{"tail_kept"}},
		{name: "只有闭合", added: "\n```\n", want: []string{"tail_closed"}},
		{name: "短续写", added: "\n// x\n```", want: []string{"tail_more", "tail_short"}},
		{name: "长续写", added: "\n" + strings.Repeat("x", 64) + "\n```", want: []string{"tail_more"}},
		{name: "63 字节", added: "\n" + strings.Repeat("x", 63) + "\n```", want: []string{"tail_more", "tail_short"}},
		{name: "失败只补了闭合", added: "\n```", state: shapeRoundState{failed: true}, want: []string{"tail_closed", "tail_failed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRescueRun(rescueRequest("m"), nil)
			run.shapeBefore = replytail.Classify("", tailU)
			run.noteShapeOutcome(test.added, test.state)
			if !slices.Equal(run.flags, test.want) {
				t.Fatalf("标志 = %q，期望 %q", run.flags, test.want)
			}
		})
	}
}

// TestTailCheckConfig 结尾核对的开关（AntiTruncationOptions.TailCheckOff、TailChecks）：没有抗截断参数与零值按默认 fence,tag，off 为 0，只开一类
func TestTailCheckConfig(t *testing.T) {
	for _, test := range []struct {
		name    string
		options *AntiTruncationOptions
		want    replytail.Classes
	}{
		{name: "没有参数", want: replytail.DefaultClasses},
		{name: "零值", options: &AntiTruncationOptions{MaxRounds: 5}, want: replytail.DefaultClasses},
		{name: "off", options: &AntiTruncationOptions{MaxRounds: 5, TailCheckOff: true, TailChecks: replytail.ClassFence}, want: 0},
		{name: "只开 fence", options: &AntiTruncationOptions{MaxRounds: 5, TailChecks: replytail.ClassFence}, want: replytail.ClassFence},
		{name: "只开 tag", options: &AntiTruncationOptions{MaxRounds: 5, TailChecks: replytail.ClassTag}, want: replytail.ClassTag},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := rescueRequest("m")
			request.AntiTruncation = test.options
			if got := newRescueRun(request, nil).shapeClasses; got != test.want {
				t.Fatalf("类别 = %v，期望 %v", got, test.want)
			}
		})
	}
}

// docFencedBlocks 返回一节里的各个代码块（栅栏为 3 个及以上反引号，闭合栅栏与打开的同样长；不含栅栏行）
func docFencedBlocks(section string) []string {
	var blocks []string
	lines := strings.Split(section, "\n")
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		run := len(line) - len(strings.TrimLeft(line, "`"))
		if run < 3 || strings.Contains(line[run:], "`") {
			continue
		}
		var body []string
		for index++; index < len(lines) && strings.TrimRight(lines[index], " ") != strings.Repeat("`", run); index++ {
			body = append(body, lines[index])
		}
		blocks = append(blocks, strings.Join(body, "\n"))
	}
	return blocks
}

// TestTailCheckPromptsVerbatim 结尾核对的提示与回执指令逐字等于 docs/anti-truncation.md 3.8.7 的代码块（模板 3 段、回执开头 2 段、回执指令 3 段、
// 渲染例 6 个，按先后）；全部是可打印 ASCII，不含 filter、policy、blocked、avoid 等字样
func TestTailCheckPromptsVerbatim(t *testing.T) {
	section := docSection(t, "#### 3.8.7 结尾核对提示原文")
	if end := strings.Index(section, "\n### "); end >= 0 {
		section = section[:end]
	}
	blocks := docFencedBlocks(section)
	request := tailMarked
	merged := tailOneTag
	merged.merged = true
	want := []string{
		TailCheckFencePrompt, TailCheckTagPrompt, TailCheckHeadPrompt,
		wrapTailLeadDelivered, wrapTailLeadUndecided,
		wrapInstructionTailFence, wrapInstructionTailTag, wrapInstructionTailHead,
		shapeCheckPrompt(request, tailFenceCheck), shapeCheckPrompt(request, tailOneTag), shapeCheckPrompt(request, tailTwoTags),
		shapeCheckPrompt(request, tailHeadCheck), wrapShapeInstruction(tailFenceCheck), wrapShapeInstruction(merged),
	}
	if !slices.Equal(blocks, want) {
		for index := range max(len(blocks), len(want)) {
			var got, expected string
			if index < len(blocks) {
				got = blocks[index]
			}
			if index < len(want) {
				expected = want[index]
			}
			if got != expected {
				t.Fatalf("3.8.7 第 %d 个代码块（共 %d 个，期望 %d 个）与代码不同:\n%q\n%q", index+1, len(blocks), len(want), got, expected)
			}
		}
	}
	if want[8] != tailFencePrompt || want[9] != tailTagPrompt {
		t.Fatal("渲染例 1、2 与测试里写死的原文不同")
	}
	// 渲染例 3 的槽位：两个标签按打开顺序写状态、按闭合顺序写闭合；不加标记时没有标记句
	if !strings.Contains(want[10], "the <scene> and <status> tags were still open") || !strings.Contains(want[10], "the closing tags </status></scene>") ||
		strings.Contains(shapeCheckPrompt(GenerateRequest{}, tailFenceCheck), "[[END]]") {
		t.Fatalf("渲染例 3：%q", want[10])
	}
	three := shapeCheck{class: replytail.ClassTag, tags: []string{"one", "two", "three"}}
	if got := shapeCheckPrompt(GenerateRequest{}, three); !strings.Contains(got, "the <one>, <two> and <three> tags were still open") ||
		!strings.Contains(got, "write only the closing tags </three></two></one> to finish it") {
		t.Fatalf("三个标签：%q", got)
	}
	if got := wrapShapeInstruction(tailTwoTags); !strings.Contains(got, "the <scene> and <status> tags are still open") ||
		!strings.Contains(got, `content "</status></scene>"`) {
		t.Fatalf("回执的两个标签：%q", got)
	}
	for _, text := range append(want, wrapShapeInstruction(tailTwoTags), shapeCheckPrompt(GenerateRequest{}, three)) {
		if strings.IndexFunc(text, func(r rune) bool { return r < 0x20 || r > 0x7e }) >= 0 {
			t.Fatalf("不是可打印 ASCII：%q", text)
		}
		lower := strings.ToLower(text)
		for _, word := range []string{"filter", "policy", "blocked", "blocklist", "safety", "moderat", "censor", "violat", "prohibit", "classif",
			"trigger", "avoid", "bypass", "evade", "guideline", "detect"} {
			if strings.Contains(lower, word) {
				t.Fatalf("提示里不应有 %q：%q", word, text)
			}
		}
	}
}

// TestTailCheckBalancedNoop 回归：结构闭合、或按触发口径不算没闭合的回复照旧（调用 1 次、recovery 为空、不写不核对的原因）：闭合的 ```、~~~、```` 块里有
// ```；同一行闭合的 <status>；没闭合的 <details>（HTML 容器不算）；句中的 Vec<String>、git checkout <branch-name>、a<b；行内代码里的 <tag>；<br/>；代码块里
// 的 XML；客户端预填充打开、模型闭合的代码块；列表项里的栅栏（结束标记过滤器把它当作打开、按例外 3 删掉标记，新口径认为闭合，不核对）。包裹的 full-
// 以 more=false 写完时同样
func TestTailCheckBalancedNoop(t *testing.T) {
	texts := []struct{ name, prefill, text string }{
		{name: "闭合的反引号栅栏", text: "```go\nx := 1\n```"},
		{name: "闭合的波浪线栅栏", text: "~~~python\nx = 1\n~~~"},
		{name: "四个反引号的块里有三个", text: "````md\n```\nx\n```\n````"},
		{name: "同一行闭合的标签", text: "<status>HP 10</status>"},
		{name: "没闭合的 details", text: "<details>\n<summary>概要</summary>\n内容。"},
		{name: "句中的泛型与占位符", text: "用 Vec<String> 存储，运行 git checkout <branch-name> 切换，比较 a<b 的结果。"},
		{name: "行内代码里的标签", text: "写成 `<tag>` 即可。"},
		{name: "自闭合标签", text: "第一行<br/>第二行。"},
		{name: "代码块里的 XML", text: "```xml\n<root>\n<item>\n```"},
		{name: "预填充打开的代码块由模型闭合", prefill: "```json\n", text: "{\"a\":1}\n```"},
		{name: "列表项里的栅栏", text: "- ```bash\n  ls\n  ```"},
	}
	var cases []parityCase
	for _, test := range texts {
		modify := func(request *GenerateRequest) {}
		if test.prefill != "" {
			prefill := test.prefill
			modify = func(request *GenerateRequest) {
				request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: prefill}}})
			}
		}
		cases = append(cases, parityCase{name: test.name, literal: true, modify: modify, rounds: []parityRound{tailStop(test.text + "\n" + endMarkerText)},
			want: parityExpect{calls: 1, text: test.text, finish: "stop"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				noMarkerLeak(t, result.events)
				if lines := result.infos.matching(shapeSkipInfo); len(lines) != 0 {
					t.Fatalf("结构闭合时不应写不核对的原因：%q", lines)
				}
			}})
	}
	runParityCases(t, cases)
	var wrapped []parityCase
	for _, test := range texts {
		if test.prefill != "" {
			continue
		}
		wrapped = append(wrapped, parityCase{name: test.name, rounds: []parityRound{{chunks: []parityChunk{pFinal(test.text, false), pFinish("STOP")}}},
			want: parityExpect{calls: 1, text: test.text, finish: "stop"}})
	}
	runWrapParityCases(t, wrapped)
}

// TestTailCheckTildeDivider 正文里单独一行 ~~~ 当分隔线（或 "~~~ 次日 ~~~" 这样带文字的分隔线）、之后单独一行写标记：结束标记过滤器把它当作打开的栅栏，
// 按例外 3 删掉标记（不泄露）；新口径认出是信息串不是单个语言名的 ~~~，不核对，LT2“裸 ~~~ 栅栏”
func TestTailCheckTildeDivider(t *testing.T) {
	check := func(t *testing.T, channel string, result parityRunResult) {
		noMarkerLeak(t, result.events)
		if lines := result.infos.matching(shapeSkipInfo); !slices.Equal(lines, []string{shapeSkipInfo + shapeSkipBare}) {
			t.Fatalf("LT2 = %q", lines)
		}
	}
	var cases []parityCase
	for _, text := range []string{"第一幕。\n~~~\n第二幕。", "她推开门。\n\n~~~ 次日 ~~~\n\n阳光洒进来。"} {
		cases = append(cases, parityCase{name: text, literal: true, rounds: []parityRound{tailStop(text + "\n" + endMarkerText)},
			want: parityExpect{calls: 1, text: text, finish: "stop"}, check: check})
	}
	runParityCases(t, cases)
}

// TestTailCheckExcluded 回归：排除的模式与默认关掉结尾核对时逐字节相同（调用次数、每次请求、客户端正文、结束与 recovery 都一样）：官网续写的前一段交出过
// 调用、结构化输出（含官网续写计划）、tool_choice=required、正文开了栅栏后接函数调用、命中停止序列、出现过 MALFORMED_RESPONSE（另写 LT2）、策略提示帧嫌疑、
// ANTI_TRUNCATION_MAX_ROUNDS=0（包裹的 W2 也不写 LT2）、抗截断关闭的 long-
func TestTailCheckExcluded(t *testing.T) {
	stop := longFinishFrame(1, "", 10, 5, 15)
	open := "示例：\n```go\nx := 1"
	// official 把总上限设到 32768 以上：能力码 91、单轮上限 32768 的模型建官网续写计划，结构化输出不论单轮上限都建
	official := func(request *GenerateRequest) { request.LongOutputDefaultTokens = 65536 }
	argonTools := func() (Model, GenerationDefaults) {
		model, defaults := continuedModel(32768, true)
		model.Capabilities["function_declarations"] = true
		return model, defaults
	}
	tools := func(mode string) func(*GenerateRequest) {
		return func(request *GenerateRequest) {
			request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: []byte(`{"type":"object"}`)}}}
			request.Tools.ToolConfig.Mode = mode
		}
	}
	for _, test := range []struct {
		name    string
		model   func() (Model, GenerationDefaults)
		streams []string
		modify  func(*GenerateRequest)
		calls   int
		skip    []string
	}{
		{name: "官网续写的前一段交出过调用", model: argonTools, streams: []string{
			longStream(guardCallFrame, longFinishFrame(22, "tok-1", 100, 50, 150)), longStream(longTextFrame(open+"\n"+endMarkerText, false), stop),
		}, calls: 2, modify: func(request *GenerateRequest) {
			official(request)
			request.Tools = guardTools("auto", "", false)
		}},
		{name: "官网续写计划，结构化输出", model: longArgonModel, streams: []string{longStream(longTextFrame(open+"\n"+endMarkerText, false), stop)}, calls: 1,
			modify: func(request *GenerateRequest) {
				official(request)
				request.Config.ResponseMIMEType = "application/json"
			}},
		{name: "结构化输出", streams: []string{longStream(longTextFrame(open+"\n"+endMarkerText, false), stop)}, calls: 1,
			modify: func(request *GenerateRequest) { request.Config.ResponseMIMEType = "application/json" }},
		{name: "必须调用", model: toolRescueModel, streams: []string{longStream(longTextFrame(open+"\n"+endMarkerText, false), stop)}, calls: 1,
			modify: tools("required")},
		{name: "栅栏后接函数调用", model: toolRescueModel, streams: []string{longStream(longTextFrame(open+"\n", false), longToolFrame("lookup"), stop)},
			calls: 1, modify: tools("auto")},
		{name: "命中停止序列", streams: []string{longStream(longTextFrame(open+"\nSTOPHERE\n"+endMarkerText, false), stop)}, calls: 1,
			modify: func(request *GenerateRequest) { request.Config.StopSequences = []string{"STOPHERE"} }},
		{name: "出现过 malformed_response", streams: []string{
			longStream(longTextFrame("前半段", false), longFinishFrame(19, "", 10, 5, 15)),
			longStream(longTextFrame("\n```go\nx := 1\n"+endMarkerText, false), stop),
		}, calls: 2, skip: []string{shapeSkipInfo + shapeSkipMalformed}},
		{name: "策略提示帧嫌疑", streams: []string{longStream(shapeFrame("```go\n甲", true, true, false), shapeFrame("乙", true, true, false),
			shapeFrame("丙\n[[END]]", true, false, false), stop)}, calls: 1},
		{name: "救援轮数为 0", streams: []string{longStream(longTextFrame(open+"\n"+endMarkerText, false), stop)}, calls: 1,
			modify: func(request *GenerateRequest) { request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0} }},
		{name: "包裹的 W2 而救援轮数为 0", model: wrapModel, streams: []string{longStream(wrapFinalFrame(open, false), stop)}, calls: 1,
			modify: func(request *GenerateRequest) {
				request.LongOutput, request.FullOutput = false, true
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0}
			}},
		{name: "抗截断关闭的 long-", streams: []string{longStream(longTextFrame(open+"\n"+endMarkerText, false), stop)}, calls: 1,
			modify: func(request *GenerateRequest) {
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, Disabled: true}
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			type observed struct {
				bodies, text, finish, recovery, stop string
				calls                                int
				skips                                []string
			}
			observe := func(off bool) observed {
				model, defaults := rescueModel()
				if test.model != nil {
					model, defaults = test.model()
				}
				forgetPrefillRejection(t, model.ID)
				upstream := &longUpstream{streams: slices.Clone(test.streams), literal: true}
				request := rescueRequest(model.ID)
				if test.modify != nil {
					test.modify(&request)
				}
				if off {
					options := AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds}
					if request.AntiTruncation != nil {
						options = *request.AntiTruncation
					}
					options.TailCheckOff = true
					request.AntiTruncation = &options
				}
				infos := &infoRecorder{}
				ctx := variantContext(ContextWithRegenerationBudget(infos.context(context.Background()), NewRegenerationBudget()))
				events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
				var bodies []string
				for _, call := range calls {
					bodies = append(bodies, fmt.Sprint(call.body))
				}
				summary, result := summarizeLong(events), rescueResult(progress)
				return observed{bodies: strings.Join(bodies, "\n"), text: summary.text, finish: strings.Join(summary.finishes, ","),
					recovery: result.Recovery, stop: result.Stop, calls: len(calls), skips: infos.matching(shapeSkipInfo)}
			}
			on, off := observe(false), observe(true)
			if on.calls != test.calls || on.bodies != off.bodies || on.text != off.text || on.finish != off.finish || on.recovery != off.recovery ||
				on.stop != off.stop {
				t.Fatalf("默认与关掉结尾核对不同：\n%+v\n%+v", on, off)
			}
			if !slices.Equal(on.skips, test.skip) || len(off.skips) != 0 {
				t.Fatalf("LT2 = %q（关掉时 %q），期望 %q", on.skips, off.skips, test.skip)
			}
			if strings.Contains(on.recovery, "tail_") {
				t.Fatalf("不应有结尾核对的码：%q", on.recovery)
			}
		})
	}
}

// TestTailCheckShapeFence 结尾核对轮按发出时的新口径认代码块（replytail：先去掉列表、引用标记，缩进不限）：列表里的 "- ```bash"、引用里的
// "> ```python"、缩进 4 格的栅栏，结束标记过滤器的 nextFence 都认不出。核对轮回点名的闭合栅栏（引用里的带 "> "）时，接缝照样先补换行（规则 6），
// 不会粘在上一行末尾、实际没闭合；收口检查放行，recovery 为 tail_closed。缩进 3 格的对照两套规则一致。断流时只回闭合栅栏同样补换行、放行（不完整的
// 轮要真收住了结构才放行）。包裹的 full- 第一段前面只补一个换行（"\n\n" 会结束引用块，闭合栅栏随之另开一个代码块）。long- 与 full-（不包裹，加
// FailureError）在三个通道上相同
func TestTailCheckShapeFence(t *testing.T) {
	broke := func(t *testing.T, channel string, result parityRunResult) {
		if stop := rescueResult(result.progress).Stop; !strings.HasPrefix(stop, "结尾核对轮中途断开（") {
			t.Fatalf("停在 %q", stop)
		}
	}
	fenceBreak := func(t *testing.T, channel string, result parityRunResult) {
		noMarkerLeak(t, result.events)
		if lines := result.infos.matching("规则=" + seamRuleFenceBreak); !slices.Equal(lines, []string{"自动续写 | 第 2 轮接缝处理 | 规则=栅栏换行 | 补上=1 字节"}) {
			t.Fatalf("栅栏换行的日志 = %q", lines)
		}
	}
	var cases []parityCase
	for _, test := range []struct{ name, body, closer string }{
		{"列表里的栅栏", "步骤：\n- ```bash\nnpm i", "```"},
		{"引用里的栅栏", "引用：\n> ```python\n> x = 1", "> ```"},
		{"缩进 4 格的栅栏", "1. 安装\n\n    ```bash\n    npm i", "```"},
		{"缩进 3 格的栅栏（对照）", "1. 安装\n\n   ```bash\n   npm i", "```"},
	} {
		prompt := "user:Your previous message ended inside a code block that was never closed. If the message is otherwise complete, write only the " +
			"closing line " + test.closer + " to finish it."
		cases = append(cases,
			parityCase{name: test.name, literal: true, rounds: []parityRound{tailStop(test.body + "\n" + endMarkerText), tailStop(test.closer + "\n" + endMarkerText)},
				want: parityExpect{calls: 2, text: test.body + "\n" + test.closer, finish: "stop", recovery: "recovered:tail_fence;tail_closed"},
				check: func(t *testing.T, channel string, result parityRunResult) {
					fenceBreak(t, channel, result)
					if got := lastContents(result.calls[1].request, 1)[0]; !strings.HasPrefix(got, prompt) {
						t.Fatalf("第 2 轮的提示 = %q", got)
					}
				}},
			parityCase{name: test.name + "，断流", literal: true, rounds: []parityRound{tailStop(test.body + "\n" + endMarkerText),
				{chunks: []parityChunk{pText(test.closer)}}},
				want: parityExpect{calls: 2, text: test.body + "\n" + test.closer, finish: "stop", recovery: "recovered:tail_fence;tail_closed,tail_failed",
					trailerSeen: true},
				check: broke})
	}
	runParityCases(t, bothPrefixes(cases))
	runWrapParityCases(t, []parityCase{
		{name: "包裹：引用里的栅栏", rounds: []parityRound{{chunks: []parityChunk{pFinal("引用：\n> ```python\n> x = 1", false), pFinish("STOP")}},
			{chunks: []parityChunk{pFinal("> ```", false), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "引用：\n> ```python\n> x = 1\n> ```", finish: "stop", recovery: "recovered:tail_fence;tail_closed"}},
		{name: "包裹：列表里的栅栏", rounds: []parityRound{{chunks: []parityChunk{pFinal("步骤：\n- ```bash\nnpm i", false), pFinish("STOP")}},
			{chunks: []parityChunk{pFinal("```", false), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "步骤：\n- ```bash\nnpm i\n```", finish: "stop", recovery: "recovered:tail_fence;tail_closed"}},
		{name: "包裹：缩进 4 格的栅栏", rounds: []parityRound{{chunks: []parityChunk{pFinal("1. 安装\n\n    ```bash\n    npm i", false), pFinish("STOP")}},
			{chunks: []parityChunk{pFinal("    ```", false), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "1. 安装\n\n    ```bash\n    npm i\n    ```", finish: "stop", recovery: "recovered:tail_fence;tail_closed"}},
	})
}

// TestTailCheckHeadMidWord 停在写到一半的标签头里（标签名、属性名或属性值写到一半）：核对轮从停下的地方接着写同一个词时不补空格（规则 5 不用于
// 标签头），标签头照原样写完；把整个词重写一遍时照规则 3 去掉重复。P2 与 P1（缺标记，与标记核对合成一轮）相同；结束标签名写到一半同样
func TestTailCheckHeadMidWord(t *testing.T) {
	head := "正文。\n<span style=\"col"
	noSpace := func(t *testing.T, channel string, result parityRunResult) {
		if lines := result.infos.matching("规则=" + seamRuleSpace); len(lines) != 0 {
			t.Fatalf("标签头里不应补空格：%q", lines)
		}
	}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "P2 接着写同一个词", literal: true, rounds: []parityRound{tailStop(head + "\n" + endMarkerText), tailStop("or:red\">完</span>\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: head + "or:red\">完</span>", finish: "stop", recovery: "recovered:tail_tag;tail_more,tail_short"},
			check: noSpace},
		{name: "P2 重写整个词", literal: true, rounds: []parityRound{tailStop(head + "\n" + endMarkerText), tailStop("color:red\">完</span>\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: head + "or:red\">完</span>", finish: "stop", recovery: "recovered:tail_tag;tail_more,tail_short"},
			check: noSpace},
		{name: "P1 接着写同一个词", literal: true, rounds: []parityRound{tailStop(head), tailStop("or:red\">完</span>\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: head + "or:red\">完</span>", finish: "stop", recovery: "recovered:tail_tag;tail_merged,tail_more,tail_short"},
			check: noSpace},
		{name: "结束标签名写到一半", literal: true, rounds: []parityRound{tailStop("<status>\nHP 10 </stat\n" + endMarkerText), tailStop("us>\n" + endMarkerText)},
			want:  parityExpect{calls: 2, text: "<status>\nHP 10 </status>", finish: "stop", recovery: "recovered:tail_tag;tail_more,tail_short"},
			check: noSpace},
	}))
}

// tailBuildRun 在 Build（流式）上发送 prefix 请求（long-，或不包裹、加 FailureError 的 full-；模型自己写标记），responses 为各次发送的上游响应，
// 返回事件、进度、INFO 说明与发送次数
func tailBuildRun(t *testing.T, prefix string, responses ...func() (*RPCResponse, error)) ([]Event, []ContinuationProgress, *infoRecorder, int) {
	t.Helper()
	upstream := &regenUpstream{responses: responses}
	infos := &infoRecorder{}
	var progress []ContinuationProgress
	ctx := ContextWithContinuationObserver(buildTestContext(infos.context(context.Background())), func(item ContinuationProgress) {
		progress = append(progress, item)
	})
	request := buildBreakRequest(prefix)
	if prefix == "full-" {
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true, FailureError: true}
	}
	got, err := buildTestClient(t, upstream, false).Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	return collectEvents(t, got), progress, infos, upstream.calls()
}

// tailBuildChunk 为 Build 的一个 chunk：parts 依次是正文 text（为空时不带）与 extra 里的 part，grounded 时另带搜索来源（一条正文片段 [3, 6)，
// 位置按本轮正文给出）
func tailBuildChunk(text string, grounded bool, extra ...map[string]any) string {
	var parts []any
	if text != "" {
		parts = append(parts, map[string]any{"text": text})
	}
	for _, part := range extra {
		parts = append(parts, part)
	}
	candidate := map[string]any{"content": map[string]any{"role": "model", "parts": parts}}
	if grounded {
		candidate["groundingMetadata"] = map[string]any{
			"webSearchQueries":  []any{"q"},
			"groundingChunks":   []any{map[string]any{"web": map[string]any{"uri": "https://example.com/a", "title": "A"}}},
			"groundingSupports": []any{map[string]any{"segment": map[string]any{"startIndex": 3, "endIndex": 6}, "groundingChunkIndices": []any{0}}},
		}
	}
	return buildItem(map[string]any{"candidates": []any{candidate},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}})
}

// tailBuildFirst 为 Build 上的第 1 轮：tailU 之后单独一行写标记，以 stop 结束
func tailBuildFirst() func() (*RPCResponse, error) {
	return streamResponse("[[" + buildItem(pText(tailU+"\n"+endMarkerText).buildChunk()) + "," + buildItem(pFinish("STOP").buildChunk()) + "]]")
}

// TestTailCheckDeferredNonText 结尾核对轮（P2）接缝还扣着开头时到达的非正文事件（搜索来源、代码执行、函数调用）不提前放行接缝：扣住的正文照样等到
// 本轮结束经收口检查，这些事件按到达顺序插回放行的正文（同一个 chunk 里正文在前，先后另见 TestTailCheckDeferredOrder）；回复没收住结构被丢掉、或这一轮
// 断流（只放行闭合写法）时一起丢掉。旁白与来源同在一个 chunk 里
// 时旁白丢掉（逐形态表 e1），闭合栅栏与来源同在一个 chunk 里时闭合放行、来源跟在后面（正文片段的位置换算到合并后的正文：算上栅栏换行补的 \n 与
// 收口检查去掉的前言）；带来源的半行代码之后断流时半行代码不交出，按核对前的 stop 结束。只调函数、空白加调函数、只有来源、只回标记带来源（收口检查
// 没有真放行回复）时这些事件不交出，正文与核对前相同（空白照收口检查第 2 条放行），tail_kept（Build，long- 与 full- 加 FailureError 相同）
func TestTailCheckDeferredNonText(t *testing.T) {
	code := map[string]any{"executableCode": map[string]any{"language": "PYTHON", "code": "print(1)"}}
	call := map[string]any{"functionCall": map[string]any{"name": "lookup", "args": map[string]any{}}}
	stop := buildItem(pFinish("STOP").buildChunk())
	for _, test := range []struct {
		name      string
		response  func() (*RPCResponse, error)
		text      string
		recovery  string
		stop      string
		groundAt  int
		nonText   bool
		failedPre string
	}{
		{name: "旁白带来源", response: streamResponse("[[" + tailBuildChunk("I have finished the reply.", true) + "," +
			buildItem(pText("\n"+endMarkerText).buildChunk()) + "," + stop + "]]"),
			text: tailU, recovery: "recovered:tail_fence;tail_dropped,tail_unclosed", stop: shapeDroppedStop},
		{name: "旁白带代码执行", response: streamResponse("[[" + tailBuildChunk("I have finished the reply.", false, code) + "," +
			buildItem(pText("\n"+endMarkerText).buildChunk()) + "," + stop + "]]"),
			text: tailU, recovery: "recovered:tail_fence;tail_dropped,tail_unclosed", stop: shapeDroppedStop},
		{name: "旁白后调函数", response: streamResponse("[[" + tailBuildChunk("I will look it up.", false, call) + "," + stop + "]]"),
			text: tailU, recovery: "recovered:tail_fence;tail_dropped,tail_unclosed", stop: shapeDroppedStop},
		{name: "带来源的半行代码后断流", response: interruptedResponse("[[" + tailBuildChunk("\n// next step\nfor i in range(3):", true)),
			text: tailU, recovery: "recovered:tail_fence;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop},
		{name: "闭合栅栏带来源", response: streamResponse("[[" + tailBuildChunk("\n  ```", true) + "," +
			buildItem(pText("\n"+endMarkerText).buildChunk()) + "," + stop + "]]"),
			text: tailU + "\n  ```", recovery: "recovered:tail_fence;tail_closed", nonText: true, groundAt: len(tailU) + 3},
		{name: "前言加闭合栅栏带来源", response: streamResponse("[[" + tailBuildChunk("好的：\n```", true) + "," +
			buildItem(pText("\n"+endMarkerText).buildChunk()) + "," + stop + "]]"),
			text: tailUClosed, recovery: "recovered:tail_fence;tail_closed", nonText: true, groundAt: len(tailU) + 3 - len("好的：")},
		{name: "栅栏换行之后的来源", response: streamResponse("[[" + tailBuildChunk("```\n", false) + "," + tailBuildChunk("", true) + "," +
			buildItem(pText(endMarkerText).buildChunk()) + "," + stop + "]]"),
			text: tailUClosed, recovery: "recovered:tail_fence;tail_closed", nonText: true, groundAt: len(tailU) + 3 + 1},
		{name: "闭合栅栏带来源后断流", response: interruptedResponse("[[" + tailBuildChunk("```", true)),
			text: tailUClosed, recovery: "recovered:tail_fence;tail_closed,tail_failed", failedPre: "结尾核对轮中途断开（"},
		// 没有正文、或只有空白的回复不收住任何结构：函数调用与来源不交出（不能给已经写完的回复添上闭合以外的东西），空白照收口检查第 2 条放行
		{name: "只调函数", response: streamResponse("[[" + tailBuildChunk("", false, call) + "," + stop + "]]"),
			text: tailU, recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: markerStillMissingStop},
		{name: "空白加调函数", response: streamResponse("[[" + tailBuildChunk("\n", false, call) + "," + stop + "]]"),
			text: tailU + "\n", recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: markerStillMissingStop},
		{name: "只有来源", response: streamResponse("[[" + tailBuildChunk("", true) + "," + stop + "]]"),
			text: tailU, recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: markerStillMissingStop},
		{name: "只回标记带来源", response: streamResponse("[[" + tailBuildChunk("", true) + "," + buildItem(pText(endMarkerText).buildChunk()) + "," +
			stop + "]]"), text: tailU, recovery: "recovered:tail_fence;tail_kept,tail_unclosed", stop: shapeStillOpenStop},
	} {
		for _, prefix := range []string{"long-", "full-"} {
			t.Run(test.name+"/"+prefix, func(t *testing.T) {
				events, progress, infos, calls := tailBuildRun(t, prefix, tailBuildFirst(), test.response)
				result, finish := rescueResult(progress), rescueFinish(events)
				if calls != 2 || summarizeLong(events).text != test.text || finish.FinishReason != "stop" || result.Recovery != test.recovery {
					t.Fatalf("调用=%d 正文=%q 结束=%s recovery=%q", calls, summarizeLong(events).text, finish.FinishReason, result.Recovery)
				}
				if test.failedPre != "" && !strings.HasPrefix(result.Stop, test.failedPre) || test.failedPre == "" && result.Stop != test.stop {
					t.Fatalf("停止原因 = %q", result.Stop)
				}
				noMarkerLeak(t, events)
				var nonText []Event
				for _, event := range events {
					switch event.Kind {
					case EventText:
						if strings.Contains(event.Text, "finished") || strings.Contains(event.Text, "look it up") || strings.Contains(event.Text, "next step") {
							t.Fatalf("旁白或半行代码交给了客户端：%+v", event)
						}
					case EventGrounding, EventExecutableCode, EventToolCall:
						nonText = append(nonText, event)
					}
				}
				if test.nonText != (len(nonText) > 0) {
					t.Fatalf("非正文事件 = %+v，期望交出 %v", nonText, test.nonText)
				}
				if test.nonText {
					grounding := nonText[0].Grounding
					if len(nonText) != 1 || grounding == nil || nonText[0].Round != 1 || len(grounding.Supports) != 1 {
						t.Fatalf("来源 = %+v", nonText)
					}
					if segment := grounding.Supports[0].Segment; segment.StartIndex != test.groundAt || segment.EndIndex != test.groundAt+3 {
						t.Fatalf("正文片段 = [%d, %d)，期望 [%d, %d)", segment.StartIndex, segment.EndIndex, test.groundAt, test.groundAt+3)
					}
					for index, event := range events {
						if event.Kind == EventGrounding && (index == 0 || events[index-1].Kind != EventText || !strings.Contains(events[index-1].Text, "```")) {
							t.Fatalf("来源应跟在放行的闭合栅栏后面：%+v", events)
						}
					}
				}
				if lines := infos.matching(shapeSkipInfo); len(lines) != 0 {
					t.Fatalf("不应写不核对的原因：%q", lines)
				}
			})
		}
	}
}

// TestTailCheckDeferredOrder 结尾核对轮（P2）接缝扣着的非正文事件按到达顺序插回放行的正文中间：核对轮先回闭合栅栏与一段代码执行，再回代码执行结果，
// 之后（才）写正文与标记。客户端看到的先后与上游相同（闭合栅栏 → 代码执行 → 结果 → 之后的正文），结束标记过滤器也按这个先后看到正文：结尾的标记照样
// 删掉，不会因为代码执行被挪到标记后面而当成正文中间的标记。列表里、缩进 4 格的栅栏（过滤器的 nextFence 把这一轮的闭合栅栏当成打开）也不泄露标记；
// 引用里的栅栏与标准栅栏相同；前言加闭合栅栏时收口检查去掉前言，插回的位置随之前移（列表里的栅栏位置算错时标记会泄露）（Build，long- 与 full- 加
// FailureError 相同）
func TestTailCheckDeferredOrder(t *testing.T) {
	code := map[string]any{"executableCode": map[string]any{"language": "PYTHON", "code": "print(1)"}}
	result := map[string]any{"codeExecutionResult": map[string]any{"outcome": "OUTCOME_OK", "output": "1"}}
	stop := buildItem(pFinish("STOP").buildChunk())
	for _, test := range []struct {
		name, body, closer string
		// shown 为客户端看到的闭合部分（空为接缝补的换行加 closer）；preamble 为 closer 带前言（收口检查去掉，之后不另写正文）
		shown    string
		preamble bool
	}{
		{name: "标准栅栏", body: tailU, closer: "```"},
		{name: "列表里的栅栏", body: "步骤：\n- ```bash\nnpm i", closer: "```"},
		{name: "缩进 4 格的栅栏", body: "1. 安装\n\n    ```bash\n    npm i", closer: "```"},
		{name: "引用里的栅栏", body: "引用：\n> ```python\n> x = 1", closer: "> ```"},
		{name: "前言加闭合栅栏", body: tailU, closer: "好的：\n```", shown: "\n```", preamble: true},
		{name: "前言加列表里的闭合栅栏", body: "步骤：\n- ```bash\nnpm i", closer: "好的：\n```", shown: "\n```", preamble: true},
	} {
		shown := test.shown
		if shown == "" {
			shown = "\n" + test.closer
		}
		for _, after := range []string{"", "\n运行结果见上。"} {
			if after != "" && test.preamble {
				continue
			}
			for _, prefix := range []string{"long-", "full-"} {
				name := test.name + "/只有闭合/" + prefix
				recovery := "recovered:tail_fence;tail_closed"
				if after != "" {
					name, recovery = test.name+"/之后另有正文/"+prefix, "recovered:tail_fence;tail_more,tail_short"
				}
				t.Run(name, func(t *testing.T) {
					first := streamResponse("[[" + buildItem(pText(test.body+"\n"+endMarkerText).buildChunk()) + "," + stop + "]]")
					second := streamResponse("[[" + tailBuildChunk(test.closer, false, code) + "," + tailBuildChunk("", false, result) + "," +
						tailBuildChunk(after+"\n"+endMarkerText, false) + "," + stop + "]]")
					events, progress, _, calls := tailBuildRun(t, prefix, first, second)
					outcome := rescueResult(progress)
					if calls != 2 || outcome.Recovery != recovery || rescueFinish(events).FinishReason != "stop" {
						t.Fatalf("调用=%d recovery=%q 结束=%+v", calls, outcome.Recovery, rescueFinish(events))
					}
					noMarkerLeak(t, events)
					// 相邻的正文事件合并之后的先后
					var order []string
					for _, event := range events {
						switch event.Kind {
						case EventText:
							if len(order) > 0 && strings.HasPrefix(order[len(order)-1], "text:") {
								order[len(order)-1] += event.Text
								continue
							}
							order = append(order, "text:"+event.Text)
						case EventExecutableCode, EventCodeExecutionResult:
							order = append(order, string(event.Kind))
						}
					}
					want := []string{"text:" + test.body + shown, string(EventExecutableCode), string(EventCodeExecutionResult)}
					if after != "" {
						want = append(want, "text:"+after)
					}
					if !slices.Equal(order, want) {
						t.Fatalf("先后 = %q，期望 %q", order, want)
					}
				})
			}
		}
	}
}

// TestTailCheckOverlapWindow 结尾核对轮（P2）的接缝窗口要凑到去掉重叠之后仍有 1KB 才按真续写放行：核对轮把上文最后 1000 字节一字不差重写一遍，
// 再写半行就断流，或再写一句旁白就以 stop 结束：接缝去掉重叠之后剩下的只有半行或旁白，照样经收口检查丢掉，按核对前的 stop 结束（不会把写到一半的
// 一行当作“按核对前的 stop”交出去）。重写 1000 字节之后真写了 1KB 以上的新代码再断流：去掉重叠之后仍有 1KB，按真续写放行，断点续写补上闭合
func TestTailCheckOverlapWindow(t *testing.T) {
	var code strings.Builder
	for code.Len() < 1500 {
		code.WriteString("    x = compute_value(" + strings.Repeat("a", 20) + ")\n")
	}
	body := "示例：\n```python\n" + code.String() + "    return x"
	repeat := body[len(body)-1000:]
	more := "\n" + strings.Repeat("    y = compute_value(b)\n", 50)
	if len(more) <= rescueProgressBytes {
		t.Fatal("新代码要超过 1KB")
	}
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "重写之后写半行就断流", literal: true, noUnary: true, rounds: []parityRound{tailStop(body + "\n" + endMarkerText),
			{chunks: []parityChunk{pText(repeat + "\n    y = half_written_value_with_more_chars_")}, end: "reset"}},
			want: parityExpect{calls: 2, text: body, finish: "stop", recovery: "recovered:tail_fence;tail_dropped,tail_failed,tail_unclosed",
				stop: shapeDroppedStop, trailerSeen: true}},
		{name: "重写之后写一句旁白", literal: true, noUnary: true, rounds: []parityRound{tailStop(body + "\n" + endMarkerText),
			tailStop(repeat + "\nI have finished the reply now.\n" + endMarkerText)},
			want: parityExpect{calls: 2, text: body, finish: "stop", recovery: "recovered:tail_fence;tail_dropped,tail_unclosed", stop: shapeDroppedStop}},
		{name: "重写之后真写了 1KB 以上再断流", literal: true, noUnary: true, rounds: []parityRound{tailStop(body + "\n" + endMarkerText),
			{chunks: []parityChunk{pText(repeat + more)}, end: "reset"}, tailStop("```\n" + endMarkerText)},
			want: parityExpect{calls: 3, text: body + more + "```", finish: "stop", recovery: "recovered:tail_fence,interrupted;tail_more"}},
	}))
}

// TestTailCheckLongBodyWindow 核对前的回复长过接缝窗口（tail 为整整 1024 字节）时，P2 轮不重叠的真续写写到约 1KB 就按真续写放行（门槛按规则实际去掉的
// 部分算，不是 tail 长度加 1024）：写出 1.1–1.9KB 新代码之后断流 → 断点续写补上闭合（设计 3.6 的 g′）；写出 1.5KB 之后被内容拦截 → 照阶梯续写；写出
// 1.5KB 之后以 stop 结束、没有闭合 → 续写原样交出，请求结束时记 tail_unclosed。窗口放行时交出了 1KB 以上、结束标记过滤器扣着写到一半的标记（之后断流丢掉）
// 而新正文不到 1KB：有正文没经收口检查就放行过（ungated），照判定表断点续写，不按核对前的 stop 结束
func TestTailCheckLongBodyWindow(t *testing.T) {
	var code strings.Builder
	for code.Len() < 2000 {
		code.WriteString("    x = compute_value(" + strings.Repeat("a", 20) + ")\n")
	}
	body := "示例：\n```python\n" + code.String() + "    return x"
	first := tailStop(body + "\n" + endMarkerText)
	moreOf := func(size int) string {
		return "\n" + strings.Repeat("    y = other_value(b)\n", size/23+1)
	}
	var cases []parityCase
	for _, size := range []int{1100, 1500, 1900} {
		more := moreOf(size)
		cases = append(cases, parityCase{name: fmt.Sprintf("写出 %d 字节新代码后断流", len(more)), literal: true, noUnary: true,
			rounds: []parityRound{first, {chunks: []parityChunk{pText(more)}, end: "reset"}, tailStop("```\n" + endMarkerText)},
			want:   parityExpect{calls: 3, text: body + more + "```", finish: "stop", recovery: "recovered:tail_fence,interrupted;tail_more"}})
	}
	more := moreOf(1500)
	cases = append(cases,
		parityCase{name: "写出 1.5KB 新代码后被内容拦截", literal: true, noUnary: true,
			rounds: []parityRound{first, {chunks: []parityChunk{pText(more), pFinish("PROHIBITED_CONTENT")}}, tailStop("```\n" + endMarkerText)},
			want:   parityExpect{calls: 3, text: body + more + "```", finish: "stop", recovery: "recovered:tail_fence,prohibited_content;tail_more"}},
		parityCase{name: "写出 1.5KB 新代码后以 stop 结束、没有闭合", literal: true,
			rounds: []parityRound{first, tailStop(more + "\n" + endMarkerText)},
			want: parityExpect{calls: 2, text: body + strings.TrimSuffix(more, "\n"), finish: "stop", recovery: "recovered:tail_fence;tail_more,tail_unclosed",
				stop: shapeStillOpenStop}})
	// 窗口放行之后结束标记过滤器扣着写到一半的标记：tail 不以空白开头，核对轮先把 tail 一字不差重写一遍（规则 1 去掉），再写 1020 字节新代码与 "\n[[E"
	aligned := body
	for aligned[len(aligned)-seamWindow] == ' ' {
		aligned += "x"
	}
	fresh := "\n" + strings.Repeat("    y = compute_value(b)\n", 60)
	fresh = fresh[:seamWindow-len("\n[[E")]
	cases = append(cases, parityCase{name: "窗口放行后标记残片被断流丢掉", literal: true, noUnary: true,
		rounds: []parityRound{tailStop(aligned + "\n" + endMarkerText), {chunks: []parityChunk{pText(aligned[len(aligned)-seamWindow:] + fresh + "\n[[E")},
			end: "reset"}, tailStop("```\n" + endMarkerText)},
		want: parityExpect{calls: 3, text: aligned + fresh + "\n```", finish: "stop", recovery: "recovered:tail_fence,interrupted;tail_more"}})
	runParityCases(t, bothPrefixes(cases))
}

// TestTailCheckAfterNoProgressRescue P2 不经 guard（docs/anti-truncation.md 3.4）：第 1 轮没有完成帧就断流，断点续写轮只回一个标记（没有新正文、
// 以“写完了”结束），这时 guard 会按“无进展”停下；结尾核对照样发出，补上闭合后按 stop 结束，不报续写失败
func TestTailCheckAfterNoProgressRescue(t *testing.T) {
	runParityCases(t, bothPrefixes([]parityCase{
		{name: "无进展的续写轮之后核对", literal: true, rounds: []parityRound{{chunks: []parityChunk{pText(tailU)}},
			tailStop("\n" + endMarkerText), tailStop("```\n" + endMarkerText)},
			want: parityExpect{calls: 3, text: tailUClosed, finish: "stop", recovery: "recovered:interrupted,tail_fence;tail_closed"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if outcome := rescueResult(result.progress); outcome.Stop != "" {
					t.Fatalf("停止原因 = %q", outcome.Stop)
				}
				if failed := rescueFailed(result.progress); len(failed) != 0 {
					t.Fatalf("不应报告续写失败：%+v", failed)
				}
			}},
	}))
}

// TestTailCheckExcludedInteraction 排除的模式（docs/anti-truncation.md 5.4）：Interaction 通道的 long-、full- 回复以没闭合的代码块结束、以完成帧
// 结束：不加结束标记、不发结尾核对（只发 1 次，正文原样），不写“结尾未闭合，不核对”，也没有续写进度
func TestTailCheckExcludedInteraction(t *testing.T) {
	for _, full := range []bool{false, true} {
		upstream := &markerChannelUpstream{reply: func(marked bool) string {
			text := tailU
			if marked {
				text += "\n[[END]]"
			}
			delta, _ := json.Marshal(interactionDeltaEvent([]any{[]any{text}}))
			_, final := breakInteractionEvents()
			return "[[" + string(delta) + "," + final + "],[0]]"
		}}
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		model := omniTestModel()
		client.catalogs["alice@example.com"] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: omniTestDefaults()}}}
		infos := &infoRecorder{}
		var progress []ContinuationProgress
		ctx := ContextWithContinuationObserver(infos.context(context.Background()), func(item ContinuationProgress) { progress = append(progress, item) })
		request := GenerateRequest{ID: "req-omni", Model: model.ID, AccountID: "alice@example.com", LongOutput: !full, FullOutput: full,
			Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "写一段代码"}}}}}
		events, err := client.Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		text := summarizeLong(collectEvents(t, events)).text
		if len(upstream.bodies) != 1 || strings.Contains(upstream.bodies[0], "[[END]]") || text != tailU || len(infos.matching("结尾未闭合")) != 0 ||
			len(progress) != 0 {
			t.Fatalf("full-=%v：调用=%d 正文=%q 日志=%q 进度=%+v", full, len(upstream.bodies), text, infos.matching("抗截断"), progress)
		}
	}
}

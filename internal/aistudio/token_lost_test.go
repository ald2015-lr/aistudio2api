package aistudio

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// 官网续写的一段写到本段上限、总上限还没写满，上游却没有给续写凭证（docs/anti-truncation.md 3.11.2）的测试：改用一次模拟续写接着写，recovery 记 token_lost、写一行
// WARN，不算中途断开；还没有正文时照思考耗尽重发。模拟续写接不了的（交出过函数调用或媒体、结构化输出、必须调用函数）与总上限已经写满的照旧按 max_tokens 结束；
// 其中结构化输出与必须调用函数的请求体与事件对照改动之前的金样（TestOfficialPlainGolden）。不带前缀与抗截断关闭的请求见 TestPlainOfficialStops 与
// TestLegacyOfficialContinuationStops（没有改）

// tokenLostNote 为官网续写第 round 轮写到上限却没有续写凭证时写的说明
func tokenLostNote(round int) string {
	return fmt.Sprintf("自动续写 | 官网续写第 %d 轮写到上限却没有续写凭证，之后改用模拟续写", round)
}

// tokenlessSegment 为写出 text、以 code 结束而没有续写凭证的一段，用量为正文 output token
func tokenlessSegment(text string, code int, output int64) string {
	return longStream(longTextFrame(text, false), longFinishFrame(code, "", 10, output, 10+output))
}

// tokenlessThought 为只有思考就写满一段（32768 token）、以 code 结束的一段，token 为续写凭证（空为没有）
func tokenlessThought(code int, token string) string {
	return longStream(longTextFrame("想一想", true), longFinishFrame(code, token, 10, 0, 32778, 32768))
}

// TestTokenLost 各种情形，long- 与 full- 各一遍，总上限超过 65536 的另用目录单轮上限 65536 跑一遍（不超过时只发一轮普通请求，不分段）：发送次数、各次的编码、
// 提示与输出上限、正文、结束、recovery、方式与说明都写死
func TestTokenLost(t *testing.T) {
	last := continuedRound("下半。"+continuedEnd, 1)
	media := `[[[[[[null,null,["image/png","aGVsbG8="]]],"model"]]]]`
	functions := func(request *GenerateRequest) { request.Tools = guardTools("auto", "", false) }
	lost := []string{tokenLostNote(1)}
	simulated := []string{ContinuationSimulated}
	for _, test := range []struct {
		name string
		// streams 返回假上游的各轮，limit 为目录单轮上限；errs 为各次发送的错误
		streams func(limit int64) []string
		errs    map[int]error
		// total 为总上限，0 为 65536
		total  int64
		modify func(*GenerateRequest)
		// streamed 为只跑 long-（full- 扣住时第一轮的思考不算交出，另见 TestTokenLostHeldThoughts）
		streamed bool
		// official 为按官网续写编码的次数，limits 返回之后各次的输出上限；prompts、written 为各次的提示与第一次模拟续写的模型轮（空为没有模型轮）
		official         int
		limits           func(limit int64) []int64
		prompts, written string
		text             string
		finish, provider string
		recovery         string
		modes, notes     []string
	}{
		{name: "22", streams: func(int64) []string { return []string{tokenlessSegment("上半。", 22, 32768), last} },
			official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "extended:extend;token_lost", modes: simulated, notes: lost},
		{name: "max_tokens", streams: func(int64) []string { return []string{tokenlessSegment("上半。", 2, 32768), last} },
			official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "extended:extend;token_lost", modes: simulated, notes: lost},
		{name: "只在中间帧给过凭证的 max_tokens", streams: func(int64) []string {
			return []string{longStream(officialMidFrame("上半。", "tok-mid", 10, 5), longFinishFrame(2, "", 10, 32768, 32778)), last}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "extended:extend;token_lost", modes: simulated, notes: lost},
		{name: "第二段没有凭证", total: 262144, streams: func(int64) []string {
			return []string{continuedSegment("上半。"), tokenlessSegment("中段。", 2, 32768), last}
		}, official: 2, limits: func(limit int64) []int64 { return []int64{limit} }, prompts: "首轮 首轮 续写", written: "上半。中段。", text: "上半。中段。下半。", finish: "stop",
			recovery: "extended:extend,extend;token_lost", modes: []string{ContinuationOfficial, ContinuationSimulated}, notes: []string{tokenLostNote(2)}},
		{name: "之后的延长轮又写满", total: 262144, streams: func(limit int64) []string {
			return []string{tokenlessSegment("上半。", 22, 32768), longStream(longTextFrame("中段。", false), longFinishFrame(2, "tok-x", 10, limit, 10+limit)), last}
		}, official: 1, limits: func(limit int64) []int64 { return []int64{limit, limit} }, prompts: "首轮 续写 续写", written: "上半。", text: "上半。中段。下半。", finish: "stop",
			recovery: "extended:extend,extend;token_lost", modes: []string{ContinuationSimulated, ContinuationSimulated}, notes: lost},
		{name: "写到一半的标记丢掉", streams: func(int64) []string { return []string{tokenlessSegment("上半。\n[[EN", 22, 32768), last} },
			official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "extended:extend;token_lost", modes: simulated, notes: lost},

		// 总上限：剩余 256 token 起接着写；最后一段（累计上限就是总上限）以 max_tokens 结束时写满的是总上限，有没有凭证都不再写
		{name: "最后一段 22、还剩 256", streams: func(int64) []string {
			return []string{continuedSegment("上半。"), tokenlessSegment("中段。", 22, 32768-256), last}
		}, official: 2, limits: func(int64) []int64 { return []int64{256} }, prompts: "首轮 首轮 续写", written: "上半。中段。", text: "上半。中段。下半。", finish: "stop",
			recovery: "extended:extend,extend;token_lost", modes: []string{ContinuationOfficial, ContinuationSimulated}, notes: []string{tokenLostNote(2)}},
		{name: "最后一段 22、只剩 255", streams: func(int64) []string {
			return []string{continuedSegment("上半。"), tokenlessSegment("中段。", 22, 32768-255), "不应再发"}
		}, official: 2, prompts: "首轮 首轮", text: "上半。中段。", finish: "max_tokens", recovery: "extended:extend", modes: []string{ContinuationOfficial}},
		{name: "第一段连同思考写满总上限", total: 40000, streams: func(int64) []string {
			return []string{longStream(longTextFrame("上半。", false), longFinishFrame(22, "", 10, 32768, 40778, 8000)), "不应再发"}
		}, official: 1, prompts: "首轮", text: "上半。", finish: "max_tokens"},
		{name: "最后一段 max_tokens", streams: func(int64) []string {
			return []string{continuedSegment("上半。"), tokenlessSegment("中段。", 2, 20000), "不应再发"}
		}, official: 2, prompts: "首轮 首轮", text: "上半。中段。", finish: "max_tokens", recovery: "extended:extend", modes: []string{ContinuationOfficial}},
		{name: "最后一段 max_tokens 带凭证", streams: func(int64) []string {
			return []string{continuedSegment("上半。"), longStream(longTextFrame("中段。", false), longFinishFrame(2, "tok-2", 10, 20000, 20010)), "不应再发"}
		}, official: 2, prompts: "首轮 首轮", text: "上半。中段。", finish: "max_tokens", recovery: "extended:extend", modes: []string{ContinuationOfficial}},

		// 只有思考
		{name: "只有思考的 22", streamed: true, streams: func(int64) []string {
			return []string{tokenlessThought(22, ""), continuedRound("正文。"+continuedEnd, 1)}
		},
			official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 首轮", text: "正文。", finish: "stop",
			recovery: "recovered:thought_only;token_lost", modes: []string{ContinuationRescueThought}, notes: lost},
		{name: "只有思考的 max_tokens", streamed: true, streams: func(int64) []string {
			return []string{tokenlessThought(2, ""), continuedRound("正文。"+continuedEnd, 1)}
		},
			official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 首轮", text: "正文。", finish: "stop",
			recovery: "recovered:thought_only;token_lost", modes: []string{ContinuationRescueThought}, notes: lost},
		{name: "两段都只有思考", total: 262144, streams: func(int64) []string {
			return []string{tokenlessThought(22, "tok-1"), tokenlessThought(2, ""), continuedRound("正文。"+continuedEnd, 1)}
		}, official: 2, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 首轮 首轮", text: "正文。", finish: "stop",
			recovery: "recovered:extend,thought_only;token_lost", modes: []string{ContinuationOfficial, ContinuationRescueThought}, notes: []string{tokenLostNote(2)}},
		{name: "重发又只有思考", streamed: true, streams: func(int64) []string {
			return []string{tokenlessThought(22, ""), longStream(longTextFrame("再想想", true), longFinishFrame(1, "", 10, 0, 20, 10)), "不应再发"}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 首轮", finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:thought_only,thought_only;token_lost,same_cause", modes: []string{ContinuationRescueThought}, notes: lost},
		{name: "之前已有正文、这一段只有思考", total: 262144, streams: func(int64) []string {
			return []string{continuedSegment("上半。"), tokenlessThought(2, ""), last}
		}, official: 2, limits: func(limit int64) []int64 { return []int64{limit} }, prompts: "首轮 首轮 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "extended:extend,extend;token_lost", modes: []string{ContinuationOfficial, ContinuationSimulated}, notes: []string{tokenLostNote(2)}},

		// 模拟续写接不了的照旧
		{name: "这一段交出了调用", modify: functions, streams: func(int64) []string {
			return []string{longStream(longTextFrame("先查一下。", false), guardCallFrame, longFinishFrame(22, "", 10, 32768, 32778)), "不应再发"}
		}, official: 1, prompts: "首轮", text: "先查一下。", finish: "max_tokens"},
		{name: "这一段交出了媒体", streams: func(int64) []string {
			return []string{longStream(longTextFrame("看图。", false), media, longFinishFrame(2, "", 10, 32768, 32778)), "不应再发"}
		}, official: 1, prompts: "首轮", text: "看图。", finish: "max_tokens"},
		{name: "前一段交出过调用", modify: functions, streams: func(int64) []string {
			return []string{longStream(guardCallFrame, longFinishFrame(22, "tok-1", 100, 50, 150)), tokenlessSegment("之后的正文。", 22, 100), "不应再发"}
		}, official: 2, prompts: "首轮 首轮", text: "之后的正文。", finish: "max_tokens", recovery: "extended:extend", modes: []string{ContinuationOfficial}},
		{name: "策略提示帧嫌疑", streams: func(int64) []string {
			return []string{longStream(shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false),
				longFinishFrame(22, "", 10, 32768, 32778)), "不应再发"}
		}, official: 1, prompts: "首轮", text: "甲乙丙", finish: "max_tokens", provider: ProviderReasonPolicyFrame, recovery: "partial:policy_frame"},

		// 之后照模拟续写的规则走，都不记 official_break
		{name: "之后缺标记", streams: func(int64) []string {
			return []string{tokenlessSegment("上半。", 22, 32768), continuedRound("下半，她", 1), continuedRound("笑了。"+continuedEnd, 1)}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768, 32728} }, prompts: "首轮 续写 标记核对", written: "上半。", text: "上半。下半，她笑了。", finish: "stop",
			recovery: "recovered:extend,marker;token_lost", modes: []string{ContinuationSimulated, ContinuationRescueMarker}, notes: lost},
		{name: "之后缺标记、标签开着", streams: func(int64) []string {
			return []string{tokenlessSegment(continuedOpen, 2, 32768), continuedRound("她", 1), continuedRound(continuedClose+continuedEnd, 1)}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768, 32728} }, prompts: "首轮 续写 结尾核对", written: continuedOpen,
			text: continuedOpen + "她" + continuedClose, finish: "stop", recovery: "recovered:extend,tail_tag;token_lost,tail_merged,tail_more,tail_short",
			modes: []string{ContinuationSimulated, ContinuationRescueShape}, notes: lost},
		{name: "之后核对被拦", streams: func(int64) []string {
			return []string{tokenlessSegment("上半。", 22, 32768), continuedRound("下半。", 1), continuedRound("", 8), "不应再发"}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768, 32728} }, prompts: "首轮 续写 标记核对", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "recovered:extend,marker;token_lost,check_failed", modes: []string{ContinuationSimulated, ContinuationRescueMarker}, notes: lost},
		{name: "之后被内容拦截", streams: func(int64) []string {
			return []string{tokenlessSegment("上半。", 22, 32768), continuedRound("中段，", 8), last}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768, 32728} }, prompts: "首轮 续写 续写", written: "上半。", text: "上半。中段，下半。", finish: "stop",
			recovery: "recovered:extend,prohibited_content;token_lost", modes: []string{ContinuationSimulated, ContinuationRescueBreak}, notes: lost},
		{name: "延长轮发送时网络断开", streams: func(int64) []string { return []string{tokenlessSegment("上半。", 22, 32768), "", last} }, errs: map[int]error{1: sendNetwork},
			official: 1, limits: func(int64) []int64 { return []int64{32768, 32768} }, prompts: "首轮 续写 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "recovered:extend,interrupted;token_lost", modes: []string{ContinuationSimulated, ContinuationRescueBreak}, notes: lost},
		{name: "延长轮发送 429", streams: func(int64) []string { return []string{tokenlessSegment("上半。", 22, 32768), "", "不应再发"} }, errs: map[int]error{1: continuedQuota},
			official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 续写", written: "上半。", text: "上半。", finish: "max_tokens",
			provider: ProviderReasonInterrupted, recovery: "partial:extend,4xx;token_lost", modes: simulated, notes: lost},

		// 写到上限之后流尾又出错：照断开处理，与带凭证时相同
		{name: "流尾 500", streams: func(int64) []string {
			return []string{regenStream(`[13,"internal error"]`, longTextFrame("上半。", false), longFinishFrame(22, "", 10, 32768, 32778)), last}
		}, official: 1, limits: func(int64) []int64 { return []int64{32768} }, prompts: "首轮 续写", written: "上半。", text: "上半。下半。", finish: "stop",
			recovery: "recovered:interrupted;official_break", modes: []string{ContinuationSimulatedAfterOfficial}, notes: []string{officialSwitchNote(1, 32768)}},
		{name: "流尾 429", streams: func(int64) []string {
			return []string{regenStream(resumeQuotaTrailer, longTextFrame("上半。", false), longFinishFrame(2, "", 10, 32768, 32778)), "不应再发"}
		}, official: 1, prompts: "首轮", text: "上半。", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:4xx;official_break"},
	} {
		for _, prefix := range officialPrefixes {
			if test.streamed && prefix.full {
				continue
			}
			for _, limit := range []int64{32768, 65536} {
				if limit == 65536 && test.total <= limit {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/%d", test.name, prefix.name, limit), func(t *testing.T) {
					model, defaults := continuedModel(limit, true)
					model.Capabilities["function_declarations"] = true
					upstream := &longUpstream{streams: test.streams(limit), errs: test.errs, literal: true}
					request := continuedRequest(model.ID, prefix.full)
					request.Config.ReasoningEffort = "high"
					if test.total > 0 {
						request.LongOutputDefaultTokens = test.total
					}
					if test.modify != nil {
						test.modify(&request)
					}
					run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
					var prompts, modes []string
					var limits []int64
					for index, call := range run.calls {
						label := fmt.Sprintf("第 %d 次", index+1)
						prompts = append(prompts, continuedPromptKind(call))
						if index < test.official {
							assertOfficialWire(t, call, label)
							continue
						}
						assertSimulatedWire(t, call, label)
						limits = append(limits, *call.request.Config.MaxOutputTokens)
						if index == test.official && test.written != "" {
							assertContinuationContents(t, call, test.written, label)
						} else if index == test.official && !reflect.DeepEqual(call.request.Contents, request.Contents) {
							t.Fatalf("%s不应带模型轮与提示：%+v", label, call.request.Contents)
						}
						if effort := call.request.Config.ReasoningEffort; effort != "minimal" {
							t.Fatalf("%s的思考 = %q，期望降到最低", label, effort)
						}
					}
					var wantLimits []int64
					if test.limits != nil {
						wantLimits = test.limits(limit)
					}
					if strings.Join(prompts, " ") != test.prompts || !slices.Equal(limits, wantLimits) {
						t.Fatalf("各次发送 = %q 模拟续写的输出上限 = %v，期望 %v", prompts, limits, wantLimits)
					}
					for _, item := range progressStages(run.progress, ContinuationSending) {
						modes = append(modes, item.Mode)
					}
					var notes []string
					for _, note := range run.notes.notes {
						if strings.Contains(note, "之后改用模拟续写") {
							notes = append(notes, note)
						}
					}
					if !slices.Equal(modes, test.modes) || !slices.Equal(notes, test.notes) {
						t.Fatalf("方式 = %q 说明 = %q", modes, run.notes.notes)
					}
					summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
					if summary.text != test.text || finish.FinishReason != test.finish || finish.ProviderReason != test.provider || len(summary.errs) != 0 ||
						len(summary.usages) != 1 || result.Recovery != test.recovery {
						t.Fatalf("汇总 = %+v 结束 = %+v 结果 = %+v，期望 %q", summary, finish, result, test.recovery)
					}
				})
			}
		}
	}
}

// TestTokenLostHeldThoughts full- 扣住时第一轮只有思考就写满一段而没有凭证：思考没有交给客户端，照判定表第 4 行由 Generate 降低思考重新生成（仍按官网续写编码），
// 不改用模拟续写，与改动之前相同
func TestTokenLostHeldThoughts(t *testing.T) {
	for _, code := range []int{22, 2} {
		model, defaults := continuedModel(32768, true)
		upstream := &longUpstream{streams: []string{tokenlessThought(code, ""), continuedRound("正文。"+continuedEnd, 1)}, literal: true}
		run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, true))
		if len(run.calls) != 2 {
			t.Fatalf("终止原因 %d：调用 %d 次", code, len(run.calls))
		}
		assertOfficialWire(t, run.calls[1], "重新生成")
		if summary := summarizeLong(run.events); summary.text != "正文。" || rescueResult(run.progress).Recovery != "" || run.notes.count("之后改用模拟续写") != 0 ||
			run.notes.count("客户端还没收到内容，同账号重新生成") != 1 {
			t.Fatalf("终止原因 %d：汇总=%+v 结果=%+v 说明=%v", code, summary, rescueResult(run.progress), run.notes.notes)
		}
	}
}

// TestTokenLostProgress 没有凭证的那一段的轮末进度：照写上游的结束原因，下一步为模拟续写的延长轮；合并后的用量输入取官网续写的那一段，各轮的输出相加
func TestTokenLostProgress(t *testing.T) {
	model, defaults := continuedModel(32768, true)
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("想一想", true), longTextFrame("上半。", false), longFinishFrame(22, "", 100, 32000, 32868, 768)),
		longStream(longTextFrame("下半。"+continuedEnd, false), longFinishFrame(1, "", 40000, 50, 40053, 3)),
	}, literal: true}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, false))
	ends := roundEnds(run.progress)
	if len(ends) != 2 || ends[0].Mode != ContinuationSimulated || ends[0].RoundFinish != "continuation" || !ends[0].Next || ends[0].Stop != "" ||
		ends[0].Trigger != "extend" || ends[0].Prefill != ContinuationPrefillPrompt || ends[0].Output != 32768 || ends[1].Next || ends[1].Stop != "上游结束" {
		t.Fatalf("每轮进度 = %+v", ends)
	}
	summary, result := summarizeLong(run.events), rescueResult(run.progress)
	if len(summary.usages) != 1 || summary.usages[0].InputTokens != 100 || summary.usages[0].OutputTokens != 32050 || summary.usages[0].ReasoningTokens != 771 ||
		summary.usages[0].TotalTokens != 32868+53 {
		t.Fatalf("合并用量 = %+v", summary.usages)
	}
	if result.Result != "extended" || result.Rescues != 0 || result.Mode != ContinuationSimulated || result.Finish != "stop" || result.Stop != "" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestTokenLostNativePrefill 原生预填充名单里的模型：改用模拟续写的延长轮原样以已写正文的模型轮结尾，不补提示
func TestTokenLostNativePrefill(t *testing.T) {
	const native = "gemini-3.1-pro-preview"
	forgetPrefillRejection(t, native)
	model, defaults := continuedModel(32768, true)
	model.ID = native
	upstream := &longUpstream{streams: []string{tokenlessSegment("上半。", 22, 32768), continuedRound("下半。"+continuedEnd, 1)}, literal: true}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(native, false))
	if len(run.calls) != 2 {
		t.Fatalf("调用 %d 次", len(run.calls))
	}
	assertSimulatedWire(t, run.calls[1], "第 2 次")
	if contents := run.calls[1].request.Contents; len(contents) != 2 || contents[1].Role != RoleAssistant || !reflect.DeepEqual(contents[1].Parts, []Part{{Text: "上半。"}}) {
		t.Fatalf("应原样以模型轮结尾：%+v", contents)
	}
	if ends := roundEnds(run.progress); ends[0].Prefill != ContinuationPrefillNative || summarizeLong(run.events).text != "上半。下半。" {
		t.Fatalf("每轮进度 = %+v 汇总 = %+v", ends, summarizeLong(run.events))
	}
}

// TestTokenLostNoRescueRounds ANTI_TRUNCATION_MAX_ROUNDS=0（不发救援轮、不加标记）：延长轮不占救援轮数，照样改用模拟续写；只有思考的重发是救援轮，发不出，
// 按没写完结束：没有改用模拟续写，不记标志、不写说明
func TestTokenLostNoRescueRounds(t *testing.T) {
	model, defaults := continuedModel(32768, true)
	for _, test := range []struct {
		name, first, text, finish, recovery string
		calls, notes                        int
	}{
		{name: "有正文", first: tokenlessSegment("上半。", 22, 32768), calls: 2, text: "上半。下半。", finish: "stop", recovery: "extended:extend;token_lost", notes: 1},
		{name: "只有思考", first: tokenlessThought(22, ""), calls: 1, finish: "max_tokens", recovery: "partial:thought_only"},
	} {
		upstream := &longUpstream{streams: []string{test.first, continuedRound("下半。", 1)}, literal: true}
		request := continuedRequest(model.ID, false)
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0}
		run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
		if len(run.calls) != test.calls || summary.text != test.text || finish.FinishReason != test.finish || result.Recovery != test.recovery ||
			run.notes.count("之后改用模拟续写") != test.notes {
			t.Fatalf("%s：调用=%d 汇总=%+v 结果=%+v 说明=%v", test.name, len(run.calls), summary, result, run.notes.notes)
		}
	}
}

// TestTokenLostLastRound 第 64 轮（一个请求最多的轮数）没有续写凭证：不再发，照旧按 max_tokens 结束，没有改用模拟续写，不记标志、不写说明
func TestTokenLostLastRound(t *testing.T) {
	model, defaults := continuedModel(32768, true)
	streams := slices.Repeat([]string{longStream(longTextFrame("一段。", false), longFinishFrame(22, "tok-1", 10, 5, 15))}, longOutputMaxRounds-1)
	upstream := &longUpstream{streams: append(streams, tokenlessSegment("最后一段。", 22, 5), "不应再发"), literal: true}
	request := continuedRequest(model.ID, false)
	request.LongOutputDefaultTokens = 1048576
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	ends, result := roundEnds(run.progress), rescueResult(run.progress)
	if len(run.calls) != longOutputMaxRounds || ends[len(ends)-1].Stop != "达到最多轮数" || rescueFinish(run.events).FinishReason != "max_tokens" ||
		strings.Contains(result.Recovery, "token_lost") || run.notes.count("之后改用模拟续写") != 0 {
		t.Fatalf("调用=%d 最后一轮=%+v 结果=%+v 说明=%v", len(run.calls), ends[len(ends)-1], result, run.notes.notes)
	}
}

// TestTokenLostSwitch 改用模拟续写的延长轮遇 429 而允许换号：换号后原样重发这一轮。交出的状态已是模拟续写、没有断开，接手后不补记 official_break、不写中途断开
func TestTokenLostSwitch(t *testing.T) {
	model, defaults := continuedModel(32768, true)
	upstream := &longUpstream{streams: []string{tokenlessSegment("上半。", 22, 32768), "", continuedRound("下半。"+continuedEnd, 1)},
		errs: map[int]error{1: continuedQuota}, literal: true}
	client := resumeClient(t, upstream, model, defaults)
	request := continuedRequest(model.ID, true)
	request.ResumeSwitch = true
	run := runOfficial(t, client, upstream, context.Background(), request)
	state := resumableFrom(t, run.events).State
	if state.plan.official || state.plan.broken || state.text != "上半。" || state.next.kind != 0 || state.next.switched || run.notes.count(tokenLostNote(1)) != 1 {
		t.Fatalf("续写状态 = %+v 计划 = %+v 说明 = %v", state.next, state.plan, run.notes.notes)
	}
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, state)
	if len(calls) != 3 || calls[2].raw != calls[1].raw || calls[2].account != resumeAccountB {
		t.Fatalf("换号后应原样重发（调用 %d 次）：\n%s\n%s", len(calls), calls[len(calls)-1].raw, calls[1].raw)
	}
	if finish, result := rescueFinish(events), rescueResult(progress); finish.FinishReason != "stop" || result.Recovery != "recovered:extend,switch;token_lost" ||
		result.Mode != ContinuationSimulated {
		t.Fatalf("结束 = %+v 结果 = %+v", finish, result)
	}
}

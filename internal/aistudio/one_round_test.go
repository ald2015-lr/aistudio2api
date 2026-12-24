package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// 有官网续写能力（能力码 91）、目录单轮上限不低于总上限的模型上，long-、full- 请求只发一轮普通请求、不按官网分段（docs/anti-truncation.md 3.11.1）的测试：哪些
// 请求只发一轮、请求体与没有能力码 91 的同一模型相同，以及目录的上限写高了、一轮写到 32768 附近就停时照样接着写。结构化输出与必须调用函数的请求照旧分段：编码见
// TestOneRoundPlan，请求体与事件对照改动之前的金样（TestOfficialPlainGolden）。假上游按调用顺序返回流，不联网

// cappedRound 为写出 text、写到上限（max_tokens）的一轮，用量为正文 output、思考 thought token
func cappedRound(text string, output, thought int64) string {
	return longStream(longTextFrame(text, false), longFinishFrame(2, "", 10, output, 10+output+thought, thought))
}

// TestOneRoundPlan 续写计划按目录单轮上限、总上限与请求的形态：不加结束标记的结构化输出与必须调用函数的请求在总上限超过 32768 时照旧分段；其余在总上限超过
// 32768、也超过目录的单轮上限时才分段，不分段时与没有能力码 91 的模型同一种计划（第一轮的上限、能否延长都相同）。经 Build 一律不分段
func TestOneRoundPlan(t *testing.T) {
	tools := func(mode, pick string) func(*GenerateRequest) {
		return func(request *GenerateRequest) { request.Tools = guardTools(mode, pick, false) }
	}
	shapes := []struct {
		name string
		// segments 为写到上限之后只有官网分段能接着写的请求
		segments bool
		modify   func(*GenerateRequest)
	}{
		{name: "普通文本"},
		{name: "text/plain", modify: func(request *GenerateRequest) { request.Config.ResponseMIMEType = "text/plain" }},
		{name: "客户端函数", modify: tools("auto", "")},
		{name: "validated", modify: tools("validated", "")},
		{name: "tool_choice=none", modify: tools("none", "")},
		{name: "联网搜索", modify: func(request *GenerateRequest) { request.Tools = Tools{Google: []string{"google_search"}} }},
		{name: "以模型轮结尾", modify: func(request *GenerateRequest) {
			request.Contents = append(slices.Clone(request.Contents), Content{Role: RoleAssistant, Parts: []Part{{Text: "从前"}}})
		}},
		{name: "JSON 模式", segments: true, modify: func(request *GenerateRequest) { request.Config.ResponseMIMEType = "application/json" }},
		{name: "response schema", segments: true, modify: func(request *GenerateRequest) { request.Config.ResponseSchema = json.RawMessage(`{"type":"object"}`) }},
		{name: "必须调用函数", segments: true, modify: tools("required", "")},
		{name: "指定函数", segments: true, modify: tools("required", guardFunction)},
	}
	for _, shape := range shapes {
		for _, limit := range []int64{8192, 32768, 49152, 65536, 131072} {
			for _, total := range []int64{0, 32768, 40000, 49152, 65536, 262144} {
				for _, prefix := range officialPrefixes {
					model, defaults := continuedModel(limit, true)
					_, bare := continuedModel(limit, false)
					request := continuedRequest(model.ID, prefix.full)
					request.LongOutputDefaultTokens = total
					if shape.modify != nil {
						shape.modify(&request)
					}
					name := fmt.Sprintf("%s/单轮 %d/总上限 %d/%s", shape.name, limit, total, prefix.name)
					oneRound := max(32768, limit)
					if shape.segments {
						oneRound = 32768
					}
					plan, reason := newContinuationPlan(request, defaults, model.ID)
					if plan == nil || reason != "" || plan.official != (total > oneRound) || !plan.continued {
						t.Fatalf("%s：计划 = %+v（%s），期望分段=%v", name, plan, reason, total > oneRound)
					}
					if plan.official {
						if plan.total != total || plan.roundLimit != 32768 || plan.catalogLimit != limit || !plan.extend || plan.structured != structuredOutput(request.Config) {
							t.Fatalf("%s：分段的计划 = %+v", name, plan)
						}
						continue
					}
					same, _ := newContinuationPlan(request, bare, model.ID)
					same.continued = true
					if *plan != *same || *plan.firstRequest(request).Config.MaxOutputTokens != min(limit, plan.total) {
						t.Fatalf("%s：计划 = %+v，没有能力码 91 时 = %+v", name, plan, same)
					}
					if build, _ := newContinuationPlanFor(request, defaults, model.ID, ChannelBuild); build == nil || build.official || build.continued {
						t.Fatalf("%s：经 Build 的计划 = %+v", name, build)
					}
				}
			}
		}
	}
}

// TestOneRoundRequest 单轮上限 65536、总上限 65536：第一轮的请求体与没有能力码 91 的同一模型逐字节相同（普通编码、最大输出 65536、带结束标记规则），写完就结束，
// 只发一次。full- 照样不包裹
func TestOneRoundRequest(t *testing.T) {
	for _, prefix := range officialPrefixes {
		var raws []string
		for _, capable := range []bool{true, false} {
			model, defaults := continuedModel(65536, capable)
			upstream := &longUpstream{streams: []string{longStream(longTextFrame("很长的一篇。"+continuedEnd, false), longFinishFrame(1, "", 10, 60000, 60010)), "不应再发"}, literal: true}
			request := continuedRequest(model.ID, prefix.full)
			request.Config.MaxOutputTokens = clientMax(1000)
			if !capable && prefix.full {
				// 没有能力码 91 的模型本来会包裹
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
			}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			if summary := summarizeLong(run.events); len(run.calls) != 1 || summary.text != "很长的一篇。" || !slices.Equal(summary.finishes, []string{"stop"}) ||
				summary.usages[0].OutputTokens != 60000 || rescueResult(run.progress).Recovery != "" {
				t.Fatalf("%s：调用 %d 次，%+v", prefix.name, len(run.calls), summary)
			}
			assertSimulatedWire(t, run.calls[0], prefix.name)
			if limits := sentLimits(t, run.calls); limits[0] != 65536 || !run.calls[0].request.endMarker || run.calls[0].request.wrap != nil {
				t.Fatalf("%s：最大输出 %v 请求 %+v", prefix.name, limits, run.calls[0].request)
			}
			raws = append(raws, run.calls[0].raw)
		}
		if raws[0] != raws[1] {
			t.Fatalf("%s：有能力码 91 时的请求体不同：\n%s\n%s", prefix.name, raws[0], raws[1])
		}
	}
}

// TestOneRoundStepped 目录的单轮上限写高了：普通编码的一轮以 max_tokens 结束时，写到了 32768 附近（32512 起）、离这一轮发送的上限还差 256 以上，写满的就只是
// 这一轮，照样延长（模拟续写，不占救援轮数，不记 official_break）。没有能力码 91 的模型、不延长的设置、交出过调用、上游没有报告用量时照旧结束；写满发送的上限
// 就是写满了总上限。limits 为各次发送的最大输出
func TestOneRoundStepped(t *testing.T) {
	last := continuedRound("下半。"+continuedEnd, 1)
	thought := longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 32778, 32768))
	unreported := "长"
	for localTextTokens(unreported) < 33000 {
		unreported += strings.Repeat("雨下了一整夜，她坐在灯下写信。", 500)
	}
	type row struct {
		name    string
		streams []string
		single  int64
		total   int64
		modify  func(*GenerateRequest)
		// streamed 为只跑 long-（full- 扣住时思考不算交出）
		streamed         bool
		limits           []int64
		text             string
		finish, recovery string
		modes            []string
		// plain 为没有能力码 91 的模型的各次最大输出（空为与 limits 相同），plainText、plainFinish、plainRecovery 为它的结果
		plain                                 []int64
		plainText, plainFinish, plainRecovery string
	}
	var rows []row
	for _, output := range []int64{100, 32511, 65280, 65281, 65535, 65536} {
		// 离 32768 太远，或就在发送的上限附近
		rows = append(rows, row{name: fmt.Sprintf("写到 %d", output), streams: []string{cappedRound("上半。", output, 0), "不应再发"}, limits: []int64{65536}, text: "上半。",
			finish: "max_tokens", plainText: "上半。", plainFinish: "max_tokens"})
	}
	for _, output := range []int64{32512, 32768, 40000, 65279} {
		rows = append(rows, row{name: fmt.Sprintf("写到 %d", output), streams: []string{cappedRound("上半。", output, 0), last}, limits: []int64{65536, 65536 - output},
			text: "上半。下半。", finish: "stop", recovery: "extended:extend", modes: []string{ContinuationSimulated}, plain: []int64{65536}, plainText: "上半。", plainFinish: "max_tokens"})
	}
	rows = append(rows,
		row{name: "连同思考写到 32768", streams: []string{cappedRound("上半。", 2768, 30000), last}, limits: []int64{65536, 32768}, text: "上半。下半。", finish: "stop",
			recovery: "extended:extend", modes: []string{ContinuationSimulated}, plain: []int64{65536}, plainText: "上半。", plainFinish: "max_tokens"},
		// 延长轮的上限就是剩余额度：写满它就是写满了总上限
		row{name: "两轮写满总上限", streams: []string{cappedRound("上半。", 32768, 0), cappedRound("下半。", 32768, 0), "不应再发"}, limits: []int64{65536, 32768}, text: "上半。下半。",
			finish: "max_tokens", recovery: "extended:extend", modes: []string{ContinuationSimulated}, plain: []int64{65536}, plainText: "上半。", plainFinish: "max_tokens"},
		row{name: "每轮都停在 32768", single: 131072, total: 131072, streams: []string{cappedRound("一。", 32768, 0), cappedRound("二。", 32768, 0), cappedRound("三。", 32768, 0),
			cappedRound("四。", 32768, 0), "不应再发"}, limits: []int64{131072, 98304, 65536, 32768}, text: "一。二。三。四。", finish: "max_tokens", recovery: "extended:extend,extend,extend",
			modes: []string{ContinuationSimulated, ContinuationSimulated, ContinuationSimulated}, plain: []int64{131072}, plainText: "一。", plainFinish: "max_tokens"},
		// 救援轮与核对轮同样
		row{name: "断流之后的救援轮", streams: []string{longStream(usageTextFrame("开头，", 10, 10000)), cappedRound("上半。", 32768, 0), last}, limits: []int64{65536, 55536, 22768},
			text: "开头，上半。下半。", finish: "stop", recovery: "recovered:interrupted,extend", modes: []string{ContinuationRescueBreak, ContinuationSimulated},
			plain: []int64{65536, 55536}, plainText: "开头，上半。", plainFinish: "max_tokens", plainRecovery: "recovered:interrupted"},
		row{name: "标记核对轮", streams: []string{continuedRound("开头，", 1), cappedRound("上半。", 32768, 0), last}, limits: []int64{65536, 65496, 32728}, text: "开头，上半。下半。",
			finish: "stop", recovery: "recovered:marker,extend", modes: []string{ContinuationRescueMarker, ContinuationSimulated},
			plain: []int64{65536, 65496}, plainText: "开头，上半。", plainFinish: "max_tokens", plainRecovery: "recovered:marker"},
		// 写到上限之后流尾又出错：照断流处理，不当成写满了总上限
		row{name: "流尾 500", streams: []string{regenStream(`[13,"internal error"]`, longTextFrame("上半。", false), longFinishFrame(2, "", 10, 40000, 40010)), last},
			limits: []int64{65536, 25536}, text: "上半。下半。", finish: "stop", recovery: "recovered:interrupted", modes: []string{ContinuationRescueBreak},
			plain: []int64{65536}, plainText: "上半。", plainFinish: "max_tokens"},
		// 只有思考：照思考耗尽重发，与没有能力码 91 时相同
		row{name: "只有思考", streamed: true, streams: []string{thought, last}, limits: []int64{65536, 65536}, text: "下半。", finish: "stop", recovery: "recovered:thought_only",
			modes: []string{ContinuationRescueThought}, plainText: "下半。", plainFinish: "stop", plainRecovery: "recovered:thought_only"},
		// 照旧结束的
		row{name: "不延长", total: -1, streams: []string{cappedRound("上半。", 40000, 0), "不应再发"}, limits: []int64{65536}, text: "上半。", finish: "max_tokens",
			plainText: "上半。", plainFinish: "max_tokens"},
		row{name: "总上限 32768", total: 32768, streams: []string{cappedRound("上半。", 32512, 0), "不应再发"}, limits: []int64{32768}, text: "上半。", finish: "max_tokens",
			plainText: "上半。", plainFinish: "max_tokens"},
		row{name: "交出过调用", modify: func(request *GenerateRequest) { request.Tools = guardTools("auto", "", false) }, streams: []string{
			longStream(longTextFrame("上半。", false), guardCallFrame, longFinishFrame(2, "", 10, 40000, 40010)), "不应再发",
		}, limits: []int64{65536}, text: "上半。", finish: "max_tokens", plainText: "上半。", plainFinish: "max_tokens"},
		row{name: "没有报告用量", streams: []string{longStream(longTextFrame(unreported, false), longFinishFrame(2, "")), "不应再发"}, limits: []int64{65536}, text: unreported,
			finish: "max_tokens", plainText: unreported, plainFinish: "max_tokens"},
	)
	for _, test := range rows {
		for _, prefix := range officialPrefixes {
			if test.streamed && prefix.full {
				continue
			}
			for _, capable := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/%v", test.name, prefix.name, capable), func(t *testing.T) {
					single, total := max(test.single, 65536), test.total
					switch {
					case total == 0:
						total = 65536
					case total < 0:
						total = 0
					}
					model, defaults := continuedModel(single, capable)
					model.Capabilities["function_declarations"] = true
					upstream := &longUpstream{streams: test.streams, literal: true}
					request := continuedRequest(model.ID, prefix.full)
					request.LongOutputDefaultTokens = total
					request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
					if test.modify != nil {
						test.modify(&request)
					}
					run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
					limits, text, finish, recovery := test.limits, test.text, test.finish, test.recovery
					if !capable {
						text, finish, recovery = test.plainText, test.plainFinish, test.plainRecovery
						if test.plain != nil {
							limits = test.plain
						}
					}
					for index, call := range run.calls {
						assertSimulatedWire(t, call, fmt.Sprintf("第 %d 次", index+1))
					}
					summary, end, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
					if got := sentLimits(t, run.calls); !slices.Equal(got, limits) {
						t.Fatalf("各次的最大输出 = %v，期望 %v；结果 %+v", got, limits, result)
					}
					if summary.text != text || end.FinishReason != finish || end.ProviderReason != "" || len(summary.errs) != 0 || result.Recovery != recovery {
						t.Fatalf("汇总 = %d 字节 %v 结束 = %+v 结果 = %+v，期望 %q", len(summary.text), summary.finishes, end, result, recovery)
					}
					var modes []string
					for _, item := range progressStages(run.progress, ContinuationSending) {
						modes = append(modes, item.Mode)
					}
					if capable && !slices.Equal(modes, test.modes) || run.notes.count("之后改用模拟续写") != 0 {
						t.Fatalf("方式 = %q 说明 = %q", modes, run.notes.notes)
					}
				})
			}
		}
	}
}

// TestOneRoundSteppedAfterSegments 总上限配得比目录的单轮上限高（98304）时照旧分段；中途断开改用模拟续写之后，一轮停在 32768 附近同样照样延长
func TestOneRoundSteppedAfterSegments(t *testing.T) {
	model, defaults := continuedModel(65536, true)
	upstream := &longUpstream{streams: []string{
		continuedSegment("开头，"), longStream(usageTextFrame("中间，", 10, 10000)), cappedRound("上半。", 32768, 0), continuedRound("下半。"+continuedEnd, 1),
	}, literal: true}
	request := continuedRequest(model.ID, false)
	request.LongOutputDefaultTokens = 98304
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if limits, result := sentLimits(t, run.calls), rescueResult(run.progress); !slices.Equal(limits, []int64{32768, 65536, 55536, 22768}) ||
		summarizeLong(run.events).text != "开头，中间，上半。下半。" || result.Recovery != "recovered:extend,interrupted,extend;official_break" {
		t.Fatalf("各次的最大输出 = %v，结果 %+v", limits, result)
	}
	assertOfficialWire(t, run.calls[1], "第 2 次")
	assertSimulatedWire(t, run.calls[2], "第 3 次")
}

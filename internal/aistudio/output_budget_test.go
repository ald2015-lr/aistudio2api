package aistudio

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// long-、full- 请求的输出总上限（LONG_OUTPUT_MAX_TOKENS，默认 65536；所有者 12-23，docs/anti-truncation.md 3.4“每个请求的总上限”）：对所有模型固定取它，
// 客户端给出的最大输出不论大小都不改变它；白耗的输出（救援轮的思考、没有交给客户端的正文、还没有正文就从头重写之前的各轮）不计入，不让正文提前停下。
// 假上游按调用顺序返回流，不联网

// withUsage 给一帧内容补上到这一帧为止的用量（上游每帧都报；读流中断的一轮按最近一帧的算）
func withUsage(frame string, output, reasoning int64) string {
	return fmt.Sprintf(`%s,null,[10,%d,%d,null,null,null,null,null,null,%d]]`, strings.TrimSuffix(frame, "]"), output, 10+output+reasoning, reasoning)
}

// sentLimits 返回各次发送的最大输出（请求体里的值；官网续写各轮为累计上限）
func sentLimits(t *testing.T, calls []longCall) []int64 {
	t.Helper()
	var limits []int64
	for _, call := range calls {
		limits = append(limits, int64(wireConfig(t, call.body)[3].(float64)))
	}
	return limits
}

// budgetRun 在单轮上限为 single（official 为真时另有能力码 91）的模型上发送 long- 请求，返回事件、各次发送的最大输出与进度
func budgetRun(t *testing.T, single int64, official bool, streams []string, change func(*GenerateRequest)) ([]Event, []int64, []ContinuationProgress) {
	t.Helper()
	model, defaults := plainOfficialModel(single, official)
	model.Capabilities["function_declarations"] = true
	upstream := &longUpstream{streams: streams}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 65536
	if change != nil {
		change(&request)
	}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
	return events, sentLimits(t, calls), progress
}

// TestLongOutputTotalFixed 客户端给出的最大输出（没给、很小、很大）与最大输出下限都不改变 long-、full- 请求的总上限，也不改变各轮发给上游的上限；抗截断
// 开着与关闭、有没有官网续写能力、单轮上限大小都一样：模型一直写时恰好写到 65536 结束，写完时照上游结束
func TestLongOutputTotalFixed(t *testing.T) {
	endless := func(single int64) []string {
		var streams []string
		for count := int64(0); count < 65536; count += single {
			streams = append(streams, longStream(longTextFrame("一段。", false), longFinishFrame(2, "", 10, single, 10+single)))
		}
		return append(streams, "不应再发")
	}
	segments := []string{
		longStream(longTextFrame("一段。", false), longFinishFrame(22, "tok-1", 10, 32768, 32778)),
		longStream(longTextFrame("一段。", false), longFinishFrame(2, "tok-2", 10, 32768, 32778)), "不应再发",
	}
	repeat := func(limit int64, count int) []int64 { return slices.Repeat([]int64{limit}, count) }
	for _, test := range []struct {
		name     string
		single   int64
		official bool
		streams  []string
		want     []int64
		// segmented 为抗截断关闭的 long- 照旧按官网分段（不看目录的单轮上限）
		segmented bool
	}{
		{name: "单轮 8192", single: 8192, streams: endless(8192), want: repeat(8192, 8)},
		{name: "单轮 32768", single: 32768, streams: endless(32768), want: repeat(32768, 2)},
		{name: "单轮 65536", single: 65536, streams: endless(65536), want: repeat(65536, 1)},
		{name: "能力码 91、单轮 32768", single: 32768, official: true, streams: segments, want: []int64{32768, 65536}},
		{name: "能力码 91、单轮 65536", single: 65536, official: true, streams: endless(65536), want: repeat(65536, 1), segmented: true},
	} {
		for prefix, change := range map[string]func(*GenerateRequest){
			"long-":        func(*GenerateRequest) {},
			"full-":        func(request *GenerateRequest) { request.LongOutput, request.FullOutput = false, true },
			"抗截断关闭的 long-": func(request *GenerateRequest) { request.AntiTruncation = legacyOptions() },
		} {
			streams, want := test.streams, test.want
			if test.segmented && prefix == "抗截断关闭的 long-" {
				streams, want = segments, []int64{32768, 65536}
			}
			for _, client := range []int64{0, 16, 40000, 65536, 5000000} {
				for _, floor := range []int64{0, 60000} {
					name := fmt.Sprintf("%s/%s/客户端 %d/下限 %d", test.name, prefix, client, floor)
					events, limits, _ := budgetRun(t, test.single, test.official, streams, func(request *GenerateRequest) {
						change(request)
						request.MinOutputTokens = floor
						if request.FullOutput {
							// 不包裹：假上游直接写正文
							request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
						}
						if client > 0 {
							request.Config.MaxOutputTokens = clientMax(client)
						}
					})
					summary := summarizeLong(events)
					if !slices.Equal(limits, want) || summary.text != strings.Repeat("一段。", len(want)) ||
						!slices.Equal(summary.finishes, []string{"max_tokens"}) || summary.usages[0].OutputTokens != 65536 {
						t.Fatalf("%s：各轮上限 %v，期望 %v；%+v", name, limits, want, summary)
					}
					if finish := rescueFinish(events); finish.ProviderReason != "" {
						t.Fatalf("%s：写满总上限应如实结束：%+v", name, finish)
					}
				}
			}
		}
	}
}

// TestLongOutputTotalZero LONG_OUTPUT_MAX_TOKENS=0（不延长）：只写一轮，上限为模型的单轮上限（能力码 91 的模型同样，不分段），写到单轮上限就结束，与客户端
// 给出的值无关；被掐断时照样救援。抗截断关闭时同样只写一轮
func TestLongOutputTotalZero(t *testing.T) {
	full := longStream(longTextFrame("一段。", false), longFinishFrame(2, "", 10, 32768, 32778))
	for _, official := range []bool{false, true} {
		for _, client := range []int64{0, 16, 100000} {
			for _, legacy := range []bool{false, true} {
				off := func(request *GenerateRequest) {
					request.LongOutputDefaultTokens = 0
					if client > 0 {
						request.Config.MaxOutputTokens = clientMax(client)
					}
					if legacy {
						request.AntiTruncation = legacyOptions()
					}
				}
				name := fmt.Sprintf("能力码 91=%v/客户端 %d/抗截断关闭=%v", official, client, legacy)
				events, limits, _ := budgetRun(t, 32768, official, []string{full, "不应再发"}, off)
				if summary := summarizeLong(events); !slices.Equal(limits, []int64{32768}) || !slices.Equal(summary.finishes, []string{"max_tokens"}) {
					t.Fatalf("%s：各轮上限 %v，%+v", name, limits, summary)
				}
				if legacy {
					continue
				}
				events, limits, _ = budgetRun(t, 32768, official, []string{
					longStream(usageTextFrame("写到一半，", 10, 1000)), longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 10, 5, 15)),
				}, off)
				if summary := summarizeLong(events); !slices.Equal(limits, []int64{32768, 31768}) || summary.text != "写到一半，接着写完。" {
					t.Fatalf("%s：断流后的各轮上限 %v，%+v", name, limits, summary)
				}
			}
		}
	}
}

// TestLongOutputWastedRounds 白耗的输出不计入总上限（默认 65536）：各例的 limits 为各次发送的最大输出，按“剩余额度 = 总上限 − 交给客户端的输出”算。
// uncounted 为最后一次每轮进度里不计入总上限的 token
func TestLongOutputWastedRounds(t *testing.T) {
	thought := longTextFrame("想了很久", true)
	done := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	text := progressSegment(1)
	wrapped := func(request *GenerateRequest) { request.LongOutput, request.FullOutput = false, true }
	wrappedDone := longStream(wrapFinalFrame("写完了。", false), wrapStop)
	segment := localTextTokens(text)
	// second 为包裹的第二段：交出时前面补 "\n\n"
	second := progressSegment(2)
	secondSegment := localTextTokens("\n\n" + second)
	// eighth 为写完 long 之后丢掉的部分恰好不低于这一轮正文（交出的加丢掉的）八分之一时的 token 数，大于 rescueMinBudget
	long := strings.Repeat(text, 8)
	longSegment, eighth := localTextTokens(long), int64(0)
	for eighth < (longSegment+eighth)/8 {
		eighth++
	}
	if eighth <= rescueMinBudget+1 {
		t.Fatalf("长正文只有 %d token", longSegment)
	}
	for _, test := range []struct {
		name      string
		single    int64
		official  bool
		streams   []string
		change    func(*GenerateRequest)
		limits    []int64
		text      string
		finish    string
		uncounted int64
		// voided 为第一轮没有写出正文、第二轮从头写
		voided bool
	}{
		// 只有思考就断流（判定表第 10 行）：不带模型轮从头写，第一轮的 40000 作废；原先第 2 轮只剩 25536
		{name: "只有思考就断流", voided: true, single: 65536, streams: []string{longStream(withUsage(thought, 0, 40000)), done},
			limits: []int64{65536, 65536}, text: "写完了。", finish: "stop", uncounted: 40000},
		// 思考几乎用完全部额度时断流：原先剩余额度不足 256，直接交出空回复
		{name: "思考用完额度时断流", voided: true, single: 65536, streams: []string{longStream(withUsage(thought, 0, 65400)), done},
			limits: []int64{65536, 65536}, text: "写完了。", finish: "stop", uncounted: 65400},
		// 思考写满一轮（第 3 行）：思考耗尽重发之后照样能写到 65536；原先总上限改成“已输出 + 第一轮上限”，单轮 32768 的模型只能再写一轮
		{name: "思考写满一轮", voided: true, single: 32768, streams: []string{
			longStream(thought, longFinishFrame(2, "", 10, 0, 32778, 32768)),
			longStream(longTextFrame("上半。", false), longFinishFrame(2, "", 10, 32768, 32778)),
			longStream(longTextFrame("下半。", false), longFinishFrame(2, "", 10, 32768, 32778)), "不应再发",
		}, limits: []int64{32768, 32768, 32768}, text: "上半。下半。", finish: "max_tokens", uncounted: 32768},
		// 从头重写的那一轮的思考就是这条回复自己的思考，照计
		{name: "重写那一轮的思考照计", voided: true, single: 65536, streams: []string{
			longStream(withUsage(thought, 0, 40000)), longStream(thought, withUsage(longTextFrame(text, false), 1000, 30000)), done,
		}, limits: []int64{65536, 65536, 34536}, text: text + "写完了。", finish: "stop", uncounted: 40000},
		// 救援轮的思考不交给客户端，不计：原先第 3 轮只剩 65536−1000−20000−2000
		{name: "救援轮的思考", single: 65536, streams: []string{
			longStream(usageTextFrame("开头，", 10, 1000)), longStream(thought, withUsage(longTextFrame(text, false), 2000, 20000)), done,
		}, limits: []int64{65536, 64536, 62536}, text: "开头，" + text + "写完了。", finish: "stop", uncounted: 20000},
		// 被拦截的救援轮只想了一想、没有正文：整轮不计
		{name: "拦截后没有正文的一轮", single: 65536, streams: []string{
			longStream(usageTextFrame("开头。", 10, 1000), ladderBlocked), longStream(thought, longFinishFrame(8, "", 10, 0, 30010, 30000)),
			longStream(thought, longFinishFrame(8, "", 10, 0, 30010, 30000)), done,
		}, limits: []int64{65536, 65531, 65531, 65531}, text: "开头。写完了。", finish: "stop", uncounted: 60000},
		// 救援轮的思考占了剩余额度、写到上限：没有写满总上限，照样延长补足
		{name: "救援轮的思考占满剩余额度", single: 65536, streams: []string{
			longStream(usageTextFrame("开头，", 10, 1000)), longStream(thought, longTextFrame(text, false), longFinishFrame(2, "", 10, 44536, 64546, 20000)), done,
		}, limits: []int64{65536, 64536, 20000}, text: "开头，" + text + "写完了。", finish: "stop", uncounted: 20000},
		// 单轮上限低于总上限的模型同样补足：只写满了剩余额度，其中 20000 是不计入的思考
		{name: "延长之后的救援轮占满剩余额度", single: 32768, streams: []string{
			longStream(longTextFrame(text, false), longFinishFrame(2, "", 10, 32768, 32778)), longStream(usageTextFrame("接着，", 10, 1000)),
			longStream(thought, longTextFrame("又一段，", false), longFinishFrame(2, "", 10, 11768, 31778, 20000)), done,
		}, limits: []int64{32768, 32768, 31768, 20000}, text: text + "接着，又一段，写完了。", finish: "stop", uncounted: 20000},
		// 剩余额度不足 256 就不补：再发一轮只能写几个字
		{name: "剩余额度恰好256", single: 65536, streams: []string{
			longStream(usageTextFrame("开头，", 10, 1000)), longStream(thought, longTextFrame(text, false), longFinishFrame(2, "", 10, 64280, 64546, 256)), done,
		}, limits: []int64{65536, 64536, 256}, text: "开头，" + text + "写完了。", finish: "stop", uncounted: 256},
		{name: "剩余额度差一点到256", single: 65536, streams: []string{
			longStream(usageTextFrame("开头，", 10, 1000)), longStream(thought, longTextFrame(text, false), longFinishFrame(2, "", 10, 64281, 64546, 255)), "不应再发",
		}, limits: []int64{65536, 64536}, text: "开头，" + text, finish: "max_tokens", uncounted: 255},
		// 官网续写（单轮上限 49152，低于总上限）第一段只有思考、第二段断流：改用模拟续写从头写，第一段作废
		{name: "官网续写只有思考就断流", single: 49152, official: true, streams: []string{
			longStream(thought, longFinishFrame(22, "tok-1", 10, 0, 32778, 32768)), longStream(withUsage(thought, 0, 20000)), done,
		}, limits: []int64{32768, 65536, 49152}, text: "写完了。", finish: "stop", uncounted: 52768},
		// 官网续写的下一段接着同一次生成写：第一段的思考照计，第二段写到累计 65536 就结束（上游仍给续写 token 也不再发）
		{name: "官网续写第一段只有思考", single: 49152, official: true, streams: []string{
			longStream(thought, longFinishFrame(22, "tok-1", 10, 0, 32778, 32768)), longStream(longTextFrame("正文。", false), longFinishFrame(22, "tok-2", 10, 32768, 32778)),
			"不应再发",
		}, limits: []int64{32768, 65536}, text: "正文。", finish: "max_tokens"},
		// 官网续写有正文之后断流：两段的正文与思考都交给了客户端，照计
		{name: "官网续写有正文之后断流", single: 49152, official: true, streams: []string{
			longStream(thought, longTextFrame("前半，", false), longFinishFrame(22, "tok-1", 10, 30000, 32778, 2768)),
			longStream(thought, withUsage(longTextFrame("中间，", false), 1000, 500)), done,
		}, limits: []int64{32768, 65536, 65536 - 32768 - 1500}, text: "前半，中间，写完了。", finish: "stop"},
		// 官网续写中断后的思考耗尽重发照第一轮的上限 32768 发，写到它时总上限还没到，照样延长
		{name: "官网续写中断后的思考耗尽重发", single: 49152, official: true, streams: []string{
			longStream(thought, longFinishFrame(1, "", 10, 0, 30010, 30000)),
			longStream(longTextFrame("上半。", false), longFinishFrame(2, "", 10, 32768, 32778)), done,
		}, limits: []int64{32768, 32768, 32768}, text: "上半。写完了。", finish: "stop", uncounted: 30000},
		// 结尾核对（P2）同样按计入的输出算剩余额度：救援轮想了很久，仍然发得出核对
		{name: "救援轮想了很久之后的结尾核对", single: 65536, streams: []string{
			longStream(usageTextFrame("示例：\n```go\nx := 1", 10, 1000)), longStream(thought, longTextFrame("\ny := 2", false), longFinishFrame(1, "", 10, 100, 64410, 64300)),
			longStream(longTextFrame("\n```", false), longFinishFrame(1, "", 10, 5, 15)),
		}, limits: []int64{65536, 64536, 64436}, text: "示例：\n```go\nx := 1\ny := 2\n```", finish: "stop", uncounted: 64300},
		// 工具包裹：一次写完整篇的调用超过单轮上限、整段丢失（W3），默认总上限等于单轮上限，照样再写一轮
		{name: "包裹整段丢失", voided: true, single: 65536, change: wrapped, streams: []string{longStream(longFinishFrame(2, "", 10, 64936, 65546, 600)), wrappedDone},
			limits: []int64{65536, 65536}, text: "写完了。", finish: "stop", uncounted: 65536},
		// 已有正文之后又整段丢失：丢失的那一轮不计
		{name: "包裹已有正文后整段丢失", single: 32768, change: wrapped, streams: []string{
			longStream(wrapFinalFrame(text, true), longFinishFrame(2, "", 10, segment, segment+10)), longStream(longFinishFrame(2, "", 10, 32768, 32778)), wrappedDone,
		}, limits: []int64{32768, 32768, 32768}, text: text + "\n\n写完了。", finish: "stop", uncounted: 32768},
		// 断流时写到一半的调用丢失：只计交出的那一段
		{name: "包裹断流丢掉半截调用", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(text, true), segment+30000, 0)), wrappedDone,
		}, limits: []int64{65536, 65536 - segment}, text: text + "\n\n写完了。", finish: "stop", uncounted: 30000},
		{name: "包裹丢掉的不到一半", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(text, true), segment+300, 0)), wrappedDone,
		}, limits: []int64{65536, 65536 - segment}, text: text + "\n\n写完了。", finish: "stop", uncounted: 300},
		// 已有正文之后只有思考就写满剩余额度（W11）：没有写满总上限，照常思考耗尽重发
		{name: "包裹已有正文后只有思考写满", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(text, true), segment, 0)), longStream(thought, longFinishFrame(2, "", 10, 0, 65546-segment, 65536-segment)), wrappedDone,
		}, limits: []int64{65536, 65536 - segment, 65536 - segment}, text: text + "\n\n写完了。", finish: "stop", uncounted: 65536 - segment},
		// 差别小（分词差异、调用本身的几个 token）时照上游的数目计
		{name: "包裹没有丢失", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(text, true), segment+200, 0)), wrappedDone,
		}, limits: []int64{65536, 65536 - segment - 200}, text: text + "\n\n写完了。", finish: "stop"},
		// 写得长时差别要到八分之一才算丢失：不到时（这里超过 256）照上游的数目计
		{name: "包裹长段差别不到八分之一", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(long, true), longSegment+eighth-1, 0)), wrappedDone,
		}, limits: []int64{65536, 65536 - longSegment - eighth + 1}, text: long + "\n\n写完了。", finish: "stop"},
		{name: "包裹长段丢掉八分之一", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(long, true), longSegment+eighth, 0)), wrappedDone,
		}, limits: []int64{65536, 65536 - longSegment}, text: long + "\n\n写完了。", finish: "stop", uncounted: eighth},
		// 第一轮整段丢失之后从头写：作废的一轮不占“丢掉而不计入的合计”，之后写到上限丢掉的 30000 照样不计
		{name: "包裹整段丢失之后又丢掉一部分", voided: true, single: 65536, change: wrapped, streams: []string{
			longStream(longFinishFrame(2, "", 10, 65536, 65546)), longStream(wrapFinalFrame(text, true), longFinishFrame(2, "", 10, segment+30000, segment+30010)), wrappedDone,
		}, limits: []int64{65536, 65536, 65536 - segment}, text: text + "\n\n写完了。", finish: "stop", uncounted: 65536 + 30000},
		// 断流丢掉的部分由救援轮数管，不占这个合计：之后写到上限丢掉的 60000 照样不计
		{name: "包裹断流丢掉之后又写到上限丢掉", single: 65536, change: wrapped, streams: []string{
			longStream(withUsage(wrapFinalFrame(text, true), segment+30000, 0)), longStream(wrapFinalFrame(second, true), longFinishFrame(2, "", 10, secondSegment+60000, 65546)), wrappedDone,
		}, limits: []int64{65536, 65536 - segment, 65536 - segment - secondSegment}, text: text + "\n\n" + second + "\n\n写完了。", finish: "stop", uncounted: 90000},
	} {
		t.Run(test.name, func(t *testing.T) {
			events, limits, progress := budgetRun(t, test.single, test.official, test.streams, test.change)
			summary, finish := summarizeLong(events), rescueFinish(events)
			if !slices.Equal(limits, test.limits) || summary.text != test.text || finish.FinishReason != test.finish || finish.ProviderReason != "" {
				t.Fatalf("各轮上限 %v，期望 %v；正文 %q，结束 %+v", limits, test.limits, summary.text, finish)
			}
			ends := roundEnds(progress)
			// 决定从头写时，第一轮的进度就写明整轮作废
			if first := ends[0]; test.voided && (first.Uncounted != first.Output || first.Output == 0) {
				t.Fatalf("第一轮作废时的进度 = %+v", first)
			}
			if last := ends[len(ends)-1]; last.Uncounted != test.uncounted || last.Total != 65536 {
				t.Fatalf("最后一轮的进度 = %+v，期望不计入 %d、总上限 65536", last, test.uncounted)
			}
			// 用量照实合并，含白耗的部分
			if last := ends[len(ends)-1]; summary.usages[0].OutputTokens+summary.usages[0].ReasoningTokens != last.Output {
				t.Fatalf("用量 = %+v，累计输出 %d", summary.usages[0], last.Output)
			}
		})
	}
}

// TestLongOutputWastedStops 白耗的输出不计入之后仍有界：包裹连续两轮整段丢失就停（不再延长），救援轮没有新正文就停；失败的那一行进度写明不计入的部分
func TestLongOutputWastedStops(t *testing.T) {
	lost := longStream(longFinishFrame(2, "", 10, 65536, 65546))
	events, limits, _ := budgetRun(t, 65536, false, []string{lost, lost, "不应再发"}, func(request *GenerateRequest) {
		request.LongOutput, request.FullOutput = false, true
	})
	if finish := rescueFinish(events); !slices.Equal(limits, []int64{65536, 65536}) || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
		t.Fatalf("连续整段丢失：各轮上限 %v，结束 %+v", limits, finish)
	}
	thought := longStream(withUsage(longTextFrame("想了很久", true), 0, 30000))
	events, limits, progress := budgetRun(t, 65536, false, []string{longStream(usageTextFrame("开头，", 10, 1000)), thought, "不应再发"}, nil)
	failed := rescueFailed(progress)
	if finish := rescueFinish(events); !slices.Equal(limits, []int64{65536, 64536}) || finish.ProviderReason != ProviderReasonInterrupted || len(failed) != 1 ||
		failed[0].Output != 31000 || failed[0].Uncounted != 30000 || failed[0].Total != 65536 {
		t.Fatalf("救援轮没有新正文：各轮上限 %v，结束 %+v，失败进度 %+v", limits, finish, failed)
	}
}

// TestLongOutputLostSegmentsBounded 包裹的模型每轮只写完一小段、接着写一个装不下的调用（写到上限、整个丢掉）：丢掉而不计入的合计最多一个总上限，之后照计，
// 输出合计不超过总上限的 2 倍就按 length 结束；原先丢掉的全都不计入，一直延长到最多 64 轮（单轮 65536 时约 419 万 token）。丢得少时正文照样写到总上限
func TestLongOutputLostSegmentsBounded(t *testing.T) {
	wrapped := func(request *GenerateRequest) { request.LongOutput, request.FullOutput = false, true }
	for _, test := range []struct {
		name   string
		single int64
		// share 为每轮用掉的上限里写进完整一段的部分（分母）；0 为每段只有几个字
		share  int64
		rounds int
	}{
		{name: "单轮 65536", single: 65536, rounds: 2},
		{name: "单轮 32768", single: 32768, rounds: 4},
		{name: "单轮 8192", single: 8192, rounds: 16},
		// 每轮丢掉约一半：两轮的输出顶一轮，正文仍写到约 65536
		{name: "单轮 8192 丢掉一半", single: 8192, share: 2, rounds: 16},
	} {
		t.Run(test.name, func(t *testing.T) {
			var streams []string
			var delivered int64
			for index := range longOutputMaxRounds {
				text := fmt.Sprintf("第%d段。", index)
				if test.share > 0 {
					text = strings.Repeat(text, int(test.single/test.share/localTextTokens(text)))
				}
				streams = append(streams, longStream(wrapFinalFrame(text, true), longFinishFrame(2, "", 10, test.single, test.single+10)))
				if index < test.rounds {
					delivered += localTextTokens(text)
				}
			}
			events, limits, progress := budgetRun(t, test.single, false, streams, wrapped)
			finish, ends := rescueFinish(events), roundEnds(progress)
			if last := ends[len(ends)-1]; len(limits) < test.rounds || len(limits) > test.rounds+1 || last.Output > 2*65536+test.single || last.Uncounted > 65536 ||
				last.Stop != "达到输出总上限" || finish.FinishReason != "max_tokens" || finish.ProviderReason != "" {
				t.Fatalf("发送 %d 轮，期望约 %d 轮；最后一轮 %+v，结束 %+v", len(limits), test.rounds, last, finish)
			}
			if test.share > 0 && delivered < 60000 {
				t.Fatalf("交出的正文只有 %d token", delivered)
			}
		})
	}
}

// TestLongOutputLostSegmentsResume 换号接着写时“丢掉而不计入的合计”照带：旧账号上写到上限丢掉 40000，新账号上又丢掉 40000 时只剩 25536 可以不计
func TestLongOutputLostSegmentsResume(t *testing.T) {
	model, defaults := plainOfficialModel(65536, false)
	model.Capabilities["function_declarations"] = true
	var texts []string
	var sizes []int64
	for index := range 3 {
		texts = append(texts, progressSegment(index+1))
		sizes = append(sizes, localTextTokens(texts[index]))
	}
	cut := func(index int) string {
		return longStream(wrapFinalFrame(texts[index], true), longFinishFrame(2, "", 10, sizes[index]+40000, sizes[index]+40010))
	}
	upstream := &longUpstream{streams: []string{
		cut(0), regenStream(resumeQuotaTrailer, withUsage(wrapFinalFrame(texts[1], true), sizes[1], 0)), cut(2), longStream(wrapFinalFrame("写完了。", false), wrapStop),
	}}
	client := resumeClient(t, upstream, model, defaults)
	request := resumeRequest(model.ID)
	request.LongOutputDefaultTokens = 65536
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	request.AccountID, request.Resume = resumeAccountB, resumableFrom(t, events).State
	events, calls, progress := rescueRunRequest(t, client, upstream, context.Background(), request)
	written := sizes[0] + sizes[1]
	want := []int64{65536, 65536 - sizes[0], 65536 - written, 65536 - written - sizes[2] - (80000 - 65536)}
	if limits := sentLimits(t, calls); !slices.Equal(limits, want) || rescueFinish(events).FinishReason != "stop" {
		t.Fatalf("各轮上限 %v，期望 %v；%+v", limits, want, summarizeLong(events))
	}
	ends := roundEnds(progress)
	if last := ends[len(ends)-1]; last.Uncounted != 65536 {
		t.Fatalf("最后一轮的进度 = %+v，期望不计入 65536", last)
	}
}

// TestOutputTotalNearlyFull 上游报告的用量可能比发送的上限少几个 token：剩余额度不足 256 就算写满总上限，不为它再发一轮，如实按 max_tokens 结束（原先第 3 轮按
// 只剩的几个 token 发送，它遇到 429 时写满的回复被标成没写完）；还够 256 时照样再写一轮。官网续写的最后一段（累计上限就是总上限）以 22 加续写 token 结束时
// 同样，没写满时照样接着写。按官网分段的普通请求照客户端给的值分段，还没到最后一段时剩得再少也发
func TestOutputTotalNearlyFull(t *testing.T) {
	// 各轮的正文不同（相同的开头会被接缝去掉）：full 为写到上限结束的一轮，segment 为官网续写以 22 加续写 token 结束的一段
	texts := []string{"第一段。", "接着是第二段。", "最后是第三段。"}
	full := func(round int, output int64) string {
		return longStream(longTextFrame(texts[round-1], false), longFinishFrame(2, "", 10, output, 10+output))
	}
	segment := func(round int, output int64) string {
		return longStream(longTextFrame(texts[round-1], false), longFinishFrame(22, fmt.Sprintf("tok-%d", round), 10, output, 10+output))
	}
	long := func(*GenerateRequest) {}
	legacy := func(request *GenerateRequest) { request.AntiTruncation = legacyOptions() }
	plain := func(client int64) func(*GenerateRequest) {
		return func(request *GenerateRequest) {
			request.LongOutput, request.Config.MaxOutputTokens = false, clientMax(client)
		}
	}
	total := func(total int64, change func(*GenerateRequest)) func(*GenerateRequest) {
		return func(request *GenerateRequest) {
			change(request)
			request.LongOutputDefaultTokens = total
		}
	}
	for _, test := range []struct {
		name     string
		official bool
		streams  []string
		change   func(*GenerateRequest)
		limits   []int64
	}{
		{name: "long-少2个", streams: []string{full(1, 32766), full(2, 32766)}, change: long, limits: []int64{32768, 32768}},
		{name: "long-少255个", streams: []string{full(1, 32768), full(2, 32513)}, change: long, limits: []int64{32768, 32768}},
		{name: "long-少256个", streams: []string{full(1, 32768), full(2, 32512), full(3, 256)}, change: long, limits: []int64{32768, 32768, 256}},
		{name: "抗截断关闭的long-少2个", streams: []string{full(1, 32766), full(2, 32766)}, change: legacy, limits: []int64{32768, 32768}},
		{name: "抗截断关闭的long-少255个", streams: []string{full(1, 32768), full(2, 32513)}, change: legacy, limits: []int64{32768, 32768}},
		{name: "抗截断关闭的long-少256个", streams: []string{full(1, 32768), full(2, 32512), full(3, 256)}, change: legacy, limits: []int64{32768, 32768, 256}},
		{name: "官网long-少8个", official: true, streams: []string{segment(1, 32768), segment(2, 32760)}, change: long, limits: []int64{32768, 65536}},
		{name: "官网抗截断关闭的long-少8个", official: true, streams: []string{segment(1, 32768), segment(2, 32760)}, change: legacy,
			limits: []int64{32768, 65536}},
		{name: "官网普通请求少8个", official: true, streams: []string{segment(1, 32768), segment(2, 32760)}, change: plain(65536), limits: []int64{32768, 65536}},
		// 最后一段没写满就以 22 结束：照样接着写（累计上限仍是总上限）
		{name: "官网long-没写满", official: true, streams: []string{segment(1, 32768), segment(2, 20000), full(3, 12768)}, change: long,
			limits: []int64{32768, 65536, 65536}},
		{name: "官网抗截断关闭的long-没写满", official: true, streams: []string{segment(1, 32768), segment(2, 20000), full(3, 12768)}, change: legacy,
			limits: []int64{32768, 65536, 65536}},
		{name: "官网普通请求没写满", official: true, streams: []string{segment(1, 32768), segment(2, 20000), full(3, 12768)}, change: plain(65536),
			limits: []int64{32768, 65536, 65536}},
		// 总上限只比整段多一点：普通请求照客户端给的值再发一段，long- 剩余额度不足 256 就不再延长
		{name: "官网普通请求给33000", official: true, streams: []string{segment(1, 32768), full(2, 232)}, change: plain(33000), limits: []int64{32768, 33000}},
		{name: "官网long-总上限33000", official: true, streams: []string{segment(1, 32768)}, change: total(33000, long), limits: []int64{32768}},
		{name: "官网抗截断关闭的long-总上限33000", official: true, streams: []string{segment(1, 32768)}, change: total(33000, legacy), limits: []int64{32768}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events, limits, progress := budgetRun(t, 32768, test.official, append(slices.Clone(test.streams), "不应再发"), test.change)
			summary, finish, ends := summarizeLong(events), rescueFinish(events), roundEnds(progress)
			if !slices.Equal(limits, test.limits) || summary.text != strings.Join(texts[:len(test.limits)], "") || len(summary.errs) != 0 {
				t.Fatalf("各轮上限 %v，期望 %v；正文 %q，错误 %v", limits, test.limits, summary.text, summary.errs)
			}
			if finish.FinishReason != "max_tokens" || finish.ProviderReason != "" || len(progressStages(progress, ContinuationFailed)) != 0 || len(ends) != len(test.limits) {
				t.Fatalf("应如实按写满结束：%+v，进度 %+v", finish, ends)
			}
		})
	}
}

// TestLongOutputThoughtNearlyFull 工具包裹的延长轮只有思考、写到离总上限只差几个 token：总上限已经写满，如实按 max_tokens 结束，不当成思考耗尽、
// 因剩余额度不足而标成没写完
func TestLongOutputThoughtNearlyFull(t *testing.T) {
	text := progressSegment(1)
	text = strings.Repeat(text, int(32768/localTextTokens(text)))
	events, limits, _ := budgetRun(t, 32768, false, []string{
		longStream(wrapFinalFrame(text, true), longFinishFrame(2, "", 10, 32768, 32778)),
		longStream(longTextFrame("想了很久", true), longFinishFrame(2, "", 10, 0, 32770, 32760)), "不应再发",
	}, func(request *GenerateRequest) { request.LongOutput, request.FullOutput = false, true })
	if finish := rescueFinish(events); !slices.Equal(limits, []int64{32768, 32768}) || finish.FinishReason != "max_tokens" || finish.ProviderReason != "" ||
		summarizeLong(events).text != text {
		t.Fatalf("各轮上限 %v，结束 %+v", limits, finish)
	}
}

// TestLongOutputWastedZero LONG_OUTPUT_MAX_TOKENS=0（不延长）时写到单轮上限就结束，白耗的输出也不补写一轮（包裹整段丢失的回复照旧按 length 结束）
func TestLongOutputWastedZero(t *testing.T) {
	events, limits, _ := budgetRun(t, 65536, false, []string{longStream(longFinishFrame(2, "", 10, 64936, 65546, 600)), "不应再发"}, func(request *GenerateRequest) {
		request.LongOutput, request.FullOutput, request.LongOutputDefaultTokens = false, true, 0
	})
	if summary := summarizeLong(events); !slices.Equal(limits, []int64{65536}) || summary.text != "" || !slices.Equal(summary.finishes, []string{"max_tokens"}) {
		t.Fatalf("各轮上限 %v，%+v", limits, summary)
	}
}

// TestLongOutputWastedResume 换号接着写时计入总上限的输出随续写状态带到新账号：救援轮的思考、作废的思考不占新账号上的额度
func TestLongOutputWastedResume(t *testing.T) {
	thought := longTextFrame("想了很久", true)
	done := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	text := progressSegment(1)
	for _, test := range []struct {
		name     string
		official bool
		streams  []string
		limits   []int64
		// uncounted 为“准备换号”那一行进度里不计入总上限的部分
		uncounted int64
	}{
		{name: "救援轮的思考", uncounted: 20000, streams: []string{
			longStream(usageTextFrame("开头，", 10, 1000)), regenStream(resumeQuotaTrailer, thought, withUsage(longTextFrame("中间，", false), 500, 20000)), done,
		}, limits: []int64{65536, 64536, 64036}},
		// 新账号上又断流一次：之后的一轮仍按换号之前计入的输出接着算
		{name: "换号之后又断流", uncounted: 20000, streams: []string{
			longStream(usageTextFrame("开头，", 10, 1000)), regenStream(resumeQuotaTrailer, thought, withUsage(longTextFrame("中间，", false), 500, 20000)),
			longStream(usageTextFrame(text, 10, 700)), done,
		}, limits: []int64{65536, 64536, 64036, 63336}},
		{name: "只有思考就遇 429", uncounted: 40000, streams: []string{regenStream(resumeQuotaTrailer, withUsage(thought, 0, 40000)), done}, limits: []int64{65536, 65536}},
		{name: "官网续写只有思考、第二段发送就遇 429", official: true, streams: []string{longStream(thought, longFinishFrame(22, "tok-1", 10, 0, 32778, 32768)), "", done},
			limits: []int64{32768, 65536, 49152}},
	} {
		t.Run(test.name, func(t *testing.T) {
			single := int64(65536)
			if test.official {
				// 低于总上限：按官网分段
				single = 49152
			}
			model, defaults := plainOfficialModel(single, test.official)
			upstream := &longUpstream{streams: test.streams}
			if test.official {
				upstream.errs = map[int]error{1: &RPCError{Method: gcMethod, StatusCode: 429, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}}
			}
			client := resumeClient(t, upstream, model, defaults)
			request := longRequest(model.ID, true)
			request.LongOutputDefaultTokens, request.ResumeSwitch = 65536, true
			events, _, progress := rescueRunRequest(t, client, upstream, context.Background(), request)
			_, resumable := longHandover(t, events)
			if switching := progressStages(progress, ContinuationSwitching); len(switching) != 1 || switching[0].Uncounted != test.uncounted || switching[0].Total != 65536 {
				t.Fatalf("准备换号的进度 = %+v，期望不计入 %d", switching, test.uncounted)
			}
			request.AccountID, request.Resume = resumeAccountB, resumable.State
			events, calls, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
			if limits := sentLimits(t, calls); !slices.Equal(limits, test.limits) || rescueFinish(events).FinishReason != "stop" {
				t.Fatalf("各轮上限 %v，期望 %v；%+v", limits, test.limits, summarizeLong(events))
			}
		})
	}
}

// TestLongOutputRegenerationBudget 交出前的重新生成（空回复、只有思考、函数调用格式错误等）各从头算：被放弃的那次不占总上限（抗截断开着与关闭都一样）
func TestLongOutputRegenerationBudget(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		events, limits, progress := budgetRun(t, 32768, false, []string{
			longStream(longFinishFrame(10, "", 10, 30000, 30010)), // 函数调用格式错误，没有内容
			longStream(longTextFrame("上半。", false), longFinishFrame(2, "", 10, 32768, 32778)),
			longStream(longTextFrame("下半。", false), longFinishFrame(2, "", 10, 32768, 32778)), "不应再发",
		}, func(request *GenerateRequest) {
			if legacy {
				request.AntiTruncation = legacyOptions()
			}
		})
		if summary := summarizeLong(events); !slices.Equal(limits, []int64{32768, 32768, 32768}) || summary.text != "上半。下半。" ||
			!slices.Equal(summary.finishes, []string{"max_tokens"}) || len(roundEnds(progress)) != 2 {
			t.Fatalf("抗截断关闭=%v：各轮上限 %v，%+v", legacy, limits, summary)
		}
	}
}

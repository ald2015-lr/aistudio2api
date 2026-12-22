package aistudio

import (
	"context"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// 抗截断第 3 步补充子步 at3c（所有者 12-13 拍板的两处调整，docs/anti-truncation.md 3.6.3、3.6.5、3.6.8）的测试：分段规则的新原文只讲交付格式；
// “发一段就停”（包裹轮以 stop 结束、本轮恰好 1 个有效 final 且 more=true）立即降级为不包裹；进程内的包裹暂停记忆（按“目录模型 ID + 通道”，
// 连续 3 次暂停 30 分钟）。假上游与 wrap_test.go 相同，不联网

// fakeWrapClock 为可拨动的假时钟（并发安全）
type fakeWrapClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *fakeWrapClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeWrapClock) advance(duration time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(duration)
	clock.mu.Unlock()
}

// wrapPauseBase 为假时钟的起点（UTC 10:00，暂停 30 分钟到 10:30）
var wrapPauseBase = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// pauseStreak 返回记忆里这个键连续“发一段就停”的次数与暂停到的时刻
func pauseStreak(memory *wrapPauseMemory, key wrapPauseKey) (int, time.Time) {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	entry := memory.entries[key]
	return entry.streak, entry.until
}

// oneChunkStreams 为一次“发一段就停”的请求：第一轮恰好 1 个有效 final 且 more=true 以 stop 结束，降级轮写完（听话的假上游补结束标记）
func oneChunkStreams(content string) []string {
	return []string{longStream(wrapFinalFrame(content, true), wrapStop), longStream(longTextFrame("接着写完。", false), wrapStop)}
}

// observeMore 在同一个 Client 上再发一个请求：先把这次要用的流接到假上游后面，返回的 calls 只含这次请求的
func observeMore(t *testing.T, client *Client, upstream *longUpstream, ctx context.Context, request GenerateRequest, streams ...string) wrapObservation {
	t.Helper()
	upstream.mu.Lock()
	before := len(upstream.calls)
	upstream.streams = append(upstream.streams[:before:before], streams...)
	upstream.mu.Unlock()
	observation := observeWrap(t, client, upstream, ctx, request)
	observation.calls = observation.calls[before:]
	return observation
}

// eventsWithoutTimes 返回去掉到达时刻（随运行变化）的事件
func eventsWithoutTimes(events []Event) []Event {
	cleaned := make([]Event, len(events))
	for index, event := range events {
		event.ReceivedAt = time.Time{}
		cleaned[index] = event
	}
	return cleaned
}

// TestWrapInstructionDeliveryOnly 分段规则的新原文（3.6.3，安全必测第 9 条的一部分）：只讲交付格式——只在自然段之间分段、通常每次一个自然段、
// 在这一轮里连续发完不用等回执，去掉 300～600 字的建议；声明、交付规则与回执里不含任何审核、拦截、措辞类的词语
func TestWrapInstructionDeliveryOnly(t *testing.T) {
	for _, want := range []string{
		"usually one paragraph per call. Split only at a paragraph break (blank line); never inside a paragraph, sentence, list or table.",
		"A very long code block may be split between lines. A long paragraph stays in one call whatever its length.\n",
		"\nEmit all calls in this turn without waiting for the receipts.\n",
		"在这一轮里按顺序连续分段发出，不用等回执；通常每次一个自然段",
	} {
		if !strings.Contains(wrapSystemInstruction, want) {
			t.Fatalf("交付规则缺少 %q", want)
		}
	}
	if !strings.HasSuffix(wrapContentDescription, "Usually one paragraph. Split only at a paragraph break (blank line); never inside a paragraph, sentence, "+
		"list or table. A very long code block may be split between lines. A long paragraph stays in one chunk whatever its length.") {
		t.Fatalf("content 的说明 = %q", wrapContentDescription)
	}
	texts := []string{
		wrapSystemInstruction, wrapFunctionDescription, wrapContentDescription, wrapMoreDescription, wrapOnlyFinalHint,
		wrapInstructionNormal, wrapInstructionCut, wrapInstructionTool, wrapInstructionCheck, wrapBypassPrompt,
	}
	for _, old := range []string{"300", "600", "1-2 paragraphs", "1～2 段", "table row", "code line"} {
		for _, text := range texts {
			if strings.Contains(text, old) {
				t.Fatalf("新原文不应再有 %q: %q", old, text)
			}
		}
	}
	// “code block” 是代码块，不算拦截类词语；其余按词根比对
	forbidden := regexp.MustCompile(`(?i)moderat|censor|safety|filter|polic|refus|violat|forbid|prohibit|sensitiv|block(ed|ing|list)|` +
		`审核|拦截|屏蔽|过滤|敏感|违规|安全|措辞|规避|躲`)
	for _, text := range texts {
		if match := forbidden.FindString(text); match != "" {
			t.Fatalf("交付规则不应含审核或拦截类词语 %q: %q", match, text)
		}
	}
}

// TestWrapOneChunkDegrade “发一段就停”：第一轮 C=1、more=true、stop → 不发回执续接，第 2 轮即为降级轮：没有 final 声明、合并成纯文本模型轮、
// 带结束标记规则、用户轮为续写提示，系统指令、safetySettings 与 tools 与客户端原始请求（不包裹的 full-）逐字节相同、不加工具说明；降级轮带标记
// 写完时总共只发 2 次、按 stop 结束，recovery 为 recovered:more;wrap_degraded,one_chunk，写一行 WARN `工具包裹 | 降级：发一段就停（疑似在等回执）`。
// 降级轮的开头照段间分隔另起一段（与回执续接相同，接缝写一行“段间分隔”）。降级轮缺标记时之后按不包裹的 full- 规则继续（标记核对 1 轮）
func TestWrapOneChunkDegrade(t *testing.T) {
	model, defaults := wrapModel()
	request := wrapRequest(model.ID)
	request.System = "客户端系统提示"
	// 非默认的安全设置：降级轮丢掉客户端的安全设置时编码出来的 safetySettings 才会与第一轮不同
	request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}

	// 客户端原始请求（不包裹的 full-：关了包裹）第一轮编码出的请求体
	plainUpstream := &longUpstream{streams: []string{longStream(longTextFrame("正文。", false), wrapStop)}}
	plainRequest := request
	plainRequest.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
	original := observeWrap(t, longClient(t, plainUpstream, model, defaults), plainUpstream, context.Background(), plainRequest).calls[0]

	upstream := &longUpstream{streams: append(oneChunkStreams("一。"), "不应再发")}
	client := longClient(t, upstream, model, defaults)
	observation := observeWrap(t, client, upstream, context.Background(), request)
	summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
	if len(observation.calls) != 2 || summary.text != "一。\n\n接着写完。" || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
		summary.tools != 0 || finish.TrailingError != nil {
		t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
	}
	if result := rescueResult(observation.progress); result.Recovery != "recovered:more;wrap_degraded,one_chunk" || result.Result != "recovered" {
		t.Fatalf("结果 = %+v", result)
	}
	if !hasFinal(observation.calls[0].request) {
		t.Fatal("第一轮应包裹")
	}
	degraded := observation.calls[1]
	if hasFinal(degraded.request) || degraded.request.wrap != nil || !reflect.DeepEqual(degraded.request.Tools, request.Tools) ||
		degraded.request.System != request.System || !degraded.request.endMarker || degraded.request.toolHint != "" {
		t.Fatalf("降级轮应去掉 final 与交付规则、加结束标记、不加工具说明: %+v", degraded.request)
	}
	contents := degraded.request.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || len(contents[1].Parts) != 1 || contents[1].Parts[0].Text != "一。" ||
		contents[1].Parts[0].FunctionCall != nil || contents[2].Role != RoleUser || contents[2].Parts[0].Text != markedContinuationPrompt ||
		!reflect.DeepEqual(contents[0], request.Contents[0]) {
		t.Fatalf("降级轮应合并成一条纯文本模型轮加续写提示: %+v", contents)
	}
	if len(degraded.body) != len(original.body) {
		t.Fatalf("降级轮的根数组 %d 项，客户端原始请求 %d 项", len(degraded.body), len(original.body))
	}
	for _, field := range []int{2, 5, 6} {
		if field < len(original.body) && !reflect.DeepEqual(degraded.body[field], original.body[field]) {
			t.Fatalf("降级轮的 field %d 应与客户端原始请求逐字节相同:\n%v\n%v", field+1, degraded.body[field], original.body[field])
		}
	}
	if !reflect.DeepEqual(degraded.body[2], observation.calls[0].body[2]) {
		t.Fatalf("降级轮的安全设置应与第一轮相同: %v", degraded.body[2])
	}
	if got := observation.notes.count("工具包裹 | 降级：发一段就停（疑似在等回执）"); got != 1 {
		t.Fatalf("应写一行降级（WARN）: %v", observation.allLogs())
	}
	if len(observation.infos.matching("工具包裹 | 第 1 轮 | 段数=1")) != 1 || len(observation.infos.matching("工具包裹 | 第 2 轮")) != 0 {
		t.Fatalf("只有包裹轮写包裹日志: %v", observation.infos.matching("工具包裹 | 第"))
	}
	if seam := observation.infos.matching("轮接缝处理"); !reflect.DeepEqual(seam, []string{"自动续写 | 第 2 轮接缝处理 | 规则=段间分隔 | 补上=2 字节"}) {
		t.Fatalf("降级轮的接缝应写一行段间分隔: %v", seam)
	}
	if ends := roundEnds(observation.progress); len(ends) != 2 || ends[0].Trigger != "more" || ends[0].Prefill != ContinuationPrefillPrompt || !ends[0].Next ||
		ends[0].Mode != ContinuationSimulated || ends[1].Mode != ContinuationSimulated {
		t.Fatalf("第 1 轮结束的进度 = %+v", ends)
	}
	// 降级轮已去掉 final 声明、是纯文本续写：发送进度记为模拟续写、补用户消息，不记包裹续写
	for _, item := range observation.progress {
		if item.Stage == ContinuationSending && item.Round == 2 && (item.Mode != ContinuationSimulated || item.Prefill != ContinuationPrefillPrompt) {
			t.Fatalf("降级轮的发送进度 = %+v", item)
		}
	}
	for _, line := range observation.allLogs() {
		if strings.Contains(line, "一。") || strings.Contains(line, "接着写完") {
			t.Fatalf("日志不应含正文: %s", line)
		}
	}
	if streak, until := pauseStreak(&client.wrapPause, wrapPauseKey{model: model.ID, channel: ChannelPlayground}); streak != 1 || !until.IsZero() {
		t.Fatalf("记忆应记 1 次、不暂停: %d %v", streak, until)
	}

	// 降级轮缺标记（照原样返回的假上游）：按不包裹的 full- 规则发 1 次标记核对，核对轮只回标记即 stop
	upstream = &longUpstream{literal: true, streams: []string{
		longStream(wrapFinalFrame("一。", true), wrapStop),
		longStream(longTextFrame("接着写完。", false), wrapStop),
		longStream(fullMarkerFrame, wrapStop),
		"不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	summary, finish = summarizeLong(observation.events), rescueFinish(observation.events)
	if len(observation.calls) != 3 || summary.text != "一。\n\n接着写完。" || finish.FinishReason != "stop" ||
		rescueResult(observation.progress).Recovery != "recovered:more,marker;wrap_degraded,one_chunk" {
		t.Fatalf("降级轮缺标记：调用 %d 次，汇总 = %+v，结果 = %+v", len(observation.calls), summary, rescueResult(observation.progress))
	}
	if check := observation.calls[2].request; hasFinal(check) || check.Contents[len(check.Contents)-1].Parts[0].Text != MarkerCheckPrompt {
		t.Fatalf("降级之后的核对轮应是不包裹的标记核对: %+v", check.Contents)
	}

	// W5 回执续接之后，续写轮恰好 1 个不到 64 字节的有效 final、more=true、stop：同样认定为发一段就停并降级。降级轮与 W8 第 2 次一样只放行这一次，
	// 不受“同一位置反复断”（新增不到 64 字节又同因）与“无进展”限制，不能在这里体面结束、交出半截回复
	upstream = &longUpstream{streams: []string{
		longStream(wrapW5Frame("一。"), wrapStop),
		longStream(wrapFinalFrame("二。", true), wrapStop),
		longStream(longTextFrame("三。", false), wrapStop),
		"不应再发",
	}}
	observation = observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	summary, finish = summarizeLong(observation.events), rescueFinish(observation.events)
	if len(observation.calls) != 3 || summary.text != "一。\n\n二。\n\n三。" || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
		rescueResult(observation.progress).Recovery != "recovered:more,more;wrap_degraded,one_chunk" {
		t.Fatalf("W5 之后短的发一段就停：调用 %d 次，汇总 = %+v，结束 = %+v，结果 = %+v", len(observation.calls), summary, finish,
			rescueResult(observation.progress))
	}
	if !hasFinal(observation.calls[1].request) || hasFinal(observation.calls[2].request) || observation.calls[2].request.toolHint != "" ||
		observation.notes.count(wrapDegradedNote+wrapDegradeOneChunk) != 1 {
		t.Fatalf("第 2 轮应仍包裹、第 3 轮为降级轮: %v", observation.allLogs())
	}
}

// TestWrapOneChunkSeam “发一段就停”降级轮的接缝（docs/anti-truncation.md 3.6.7、3.9）：之前各轮交出的都是完整的一段（按交付规则就是自然段的边界），
// 降级轮开头的接缝规则 1–4 都没命中、开头没有空白时照包裹的段间分隔另起一段——栅栏外补 \n\n、栅栏内补 \n，与同样两段走 W5 回执续接时相同；英文
// 不会两段直接粘在一起，以字母结尾的一段（标题）也不按规则 5 补空格。降级轮自己先写了空行、开头是空格（接着同一段写）或把上一段重写一遍（末尾重叠）
// 时不另补。W8 第 2 次的降级轮照接缝规则 1–5（见 TestWrapGhostCalls，at3b 行为不变）
func TestWrapOneChunkSeam(t *testing.T) {
	model, defaults := wrapModel()
	for _, test := range []struct {
		name, first, second string
		text, seam          string
	}{
		{name: "英文两段", first: "The first paragraph ends here.", second: "The second paragraph starts here.",
			text: "The first paragraph ends here.\n\nThe second paragraph starts here.", seam: "规则=段间分隔 | 补上=2 字节"},
		{name: "中文两段", first: "第一段写完了。", second: "第二段从这里开始。", text: "第一段写完了。\n\n第二段从这里开始。", seam: "规则=段间分隔 | 补上=2 字节"},
		{name: "以字母结尾的标题", first: "## Intro", second: "The body starts here.", text: "## Intro\n\nThe body starts here.",
			seam: "规则=段间分隔 | 补上=2 字节"},
		{name: "代码栅栏内", first: "```go\nfunc a() {}", second: "func b() {}\n```", text: "```go\nfunc a() {}\nfunc b() {}\n```",
			seam: "规则=段间分隔 | 补上=1 字节"},
		{name: "自己先写了空行", first: "The first paragraph ends here.", second: "\n\nThe second paragraph starts here.",
			text: "The first paragraph ends here.\n\nThe second paragraph starts here."},
		{name: "开头是空格", first: "The first paragraph ends here.", second: " And it goes on.", text: "The first paragraph ends here. And it goes on."},
		{name: "重写上一段再接着写", first: "The first paragraph ends here.", second: "The first paragraph ends here.\n\nThe second one.",
			text: "The first paragraph ends here.\n\nThe second one.", seam: "规则=末尾重叠 | 去掉=30 字节"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(wrapFinalFrame(test.first, true), wrapStop), longStream(longTextFrame(test.second, false), wrapStop), "不应再发",
			}}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
			if summary := summarizeLong(observation.events); len(observation.calls) != 2 || summary.text != test.text || summary.finishes[0] != "stop" {
				t.Fatalf("调用 %d 次，汇总 = %+v", len(observation.calls), summary)
			}
			if result := rescueResult(observation.progress); result.Recovery != "recovered:more;wrap_degraded,one_chunk" {
				t.Fatalf("recovery = %q（不应带 seam_space）", result.Recovery)
			}
			var want []string
			if test.seam != "" {
				want = []string{"自动续写 | 第 2 轮接缝处理 | " + test.seam}
			}
			if seam := observation.infos.matching("轮接缝处理"); !reflect.DeepEqual(seam, want) {
				t.Fatalf("接缝日志 = %v，期望 %v", seam, want)
			}
			// 对照：同样两段走 W5 回执续接（第一轮 2 个有效 final），交出的正文相同
			if test.seam != "规则=段间分隔 | 补上=2 字节" && test.seam != "规则=段间分隔 | 补上=1 字节" {
				return
			}
			upstream = &longUpstream{streams: []string{
				longStream(wrapW5Frame(test.first), wrapStop), longStream(wrapFinalFrame(test.second, false), wrapStop), "不应再发",
			}}
			w5 := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), wrapRequest(model.ID))
			if summary := summarizeLong(w5.events); summary.text != test.text || rescueResult(w5.progress).Recovery != "recovered:more" {
				t.Fatalf("W5 对照：汇总 = %+v，结果 = %+v", summary, rescueResult(w5.progress))
			}
		})
	}
}

// TestWrapOneChunkGuardBlocked 认出“发一段就停”而护栏不让发降级轮（救援轮数用完；0 为不发救援轮）：本请求不降级、按 3.16 体面结束（max_tokens、
// 标“没写完”），账本没有 wrap_degraded、one_chunk，也不写降级的 WARN；最终结果的触发原因里有“发一段就停（疑似在等回执）”。暂停记忆认出即记
// （模型的行为与能不能再发一轮无关），照样记 1 次
func TestWrapOneChunkGuardBlocked(t *testing.T) {
	model, defaults := wrapModel()
	long := "这一段足够长，超过六十四个字节，免得被当成同一位置反复断，再多写一点内容。"
	for _, test := range []struct {
		name     string
		rounds   int
		streams  []string
		calls    int
		text     string
		recovery string
		stop     string
	}{
		{name: "救援轮数已用完", rounds: 1, streams: []string{
			longStream(wrapW5Frame("一。"+long), wrapStop), longStream(wrapFinalFrame("二。"+long, true), wrapStop)},
			calls: 2, text: "一。" + long + "\n\n二。" + long, recovery: "partial:more,more", stop: "救援轮数已用完（1）"},
		{name: "不发救援轮", rounds: 0, streams: []string{longStream(wrapFinalFrame("一。"+long, true), wrapStop)},
			calls: 1, text: "一。" + long, recovery: "partial:more", stop: "救援轮数已用完（0）"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := wrapRequest(model.ID)
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: test.rounds}
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			client := longClient(t, upstream, model, defaults)
			observation := observeWrap(t, client, upstream, context.Background(), request)
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != ProviderReasonInterrupted {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			result := rescueResult(observation.progress)
			if result.Recovery != test.recovery || result.Stop != test.stop || !slices.Contains(result.Triggers, wrapDegradeOneChunk) {
				t.Fatalf("结果 = %+v", result)
			}
			if observation.notes.count(wrapDegradedNote) != 0 {
				t.Fatalf("护栏不让发降级轮时不写降级: %v", observation.allLogs())
			}
			if streak, until := pauseStreak(&client.wrapPause, wrapPauseKey{model: model.ID, channel: ChannelPlayground}); streak != 1 || !until.IsZero() {
				t.Fatalf("认出发一段就停即计入记忆: %d %v", streak, until)
			}
		})
	}
}

// TestWrapOneChunkHintFromClientRequest “发一段就停”降级轮的工具说明按普通请求的规则、按去掉包裹的客户端请求判断：W5 之后的续写轮只给出一个空串 final
// 或只重发已送达的段（本轮没有可见正文）、more=true、stop，而用户要求联网时，降级轮照规则带上工具说明（recovery 带 hint）；没有这类迹象时不加
func TestWrapOneChunkHintFromClientRequest(t *testing.T) {
	model, defaults := wrapModel()
	search := wrapRequest(model.ID)
	search.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: "请联网搜索一下今天的新闻，写一篇长文"}}}}
	repeated := "这一段足够长，超过二十个字节的内容。"
	for _, test := range []struct {
		name     string
		request  GenerateRequest
		streams  []string
		hint     string
		recovery string
	}{
		{name: "空串段且要求联网", request: search, streams: []string{longStream(wrapW5Frame("一。"), wrapStop), longStream(wrapFinalFrame("", true), wrapStop)},
			hint: toolUnavailableHint, recovery: "recovered:more,more;hint,wrap_degraded,one_chunk"},
		{name: "只重发已送达的段且要求联网", request: search, streams: []string{
			longStream(wrapFinalFrame(repeated, true), wrapFinalFrame("第二段同样足够长的内容。", true), wrapStop),
			longStream(wrapFinalFrame(repeated, true), wrapStop)}, hint: toolUnavailableHint, recovery: "recovered:more,more;hint,wrap_degraded,one_chunk"},
		{name: "空串段而没有迹象", request: wrapRequest(model.ID), streams: []string{longStream(wrapW5Frame("一。"), wrapStop),
			longStream(wrapFinalFrame("", true), wrapStop)}, recovery: "recovered:more,more;wrap_degraded,one_chunk"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, longStream(longTextFrame("接着写完。", false), wrapStop), "不应再发")}
			observation := observeWrap(t, longClient(t, upstream, model, defaults), upstream, context.Background(), test.request)
			if len(observation.calls) != 3 || observation.notes.count(wrapDegradedNote+wrapDegradeOneChunk) != 1 {
				t.Fatalf("应在第 3 次降级: 调用 %d 次，%v", len(observation.calls), observation.allLogs())
			}
			degraded := observation.calls[2].request
			if hasFinal(degraded) || degraded.toolHint != test.hint {
				t.Fatalf("降级轮的工具说明 = %q，期望 %q", degraded.toolHint, test.hint)
			}
			if result := rescueResult(observation.progress); result.Recovery != test.recovery || rescueFinish(observation.events).FinishReason != "stop" {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

// TestWrapOneChunkPrecedence “发一段就停”的识别只在没有其他异常时：同一轮有幽灵调用、参数不符时照 W8 续写（回执带“没有其他工具”），只有普通正文
// （绕过）时照 W6 核对，策略提示帧嫌疑照 W1 如实结束、上游拦截照第 16 行断点续写（都不降级）；完成帧 stop 之后流尾报错时照 W5 体面结束、不在同一账号上再发。
// 这些情形都不写降级、不计入暂停记忆。有效 final 之外另有开场白（通道冲突，不是绕过）时仍是“发一段就停”
func TestWrapOneChunkPrecedence(t *testing.T) {
	model, defaults := wrapModel()
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	mismatched := wrapFrame(wrapCallPart("final", wrapArgs(wrapMoreField(true)), ""))
	plain := func(text string) string { return wrapShapeFrame(`[null,`+wrapJSON(text)+`]`, true, true, true) }
	done := longStream(wrapFinalFrame("二。", false), wrapStop)
	for _, test := range []struct {
		name             string
		streams          []string
		calls            int
		text             string
		finish, provider string
		recovery         string
		receipt          string
		degraded         bool
	}{
		{name: "幽灵调用", streams: []string{longStream(wrapFinalFrame("一。", true), ghost, wrapStop), done}, calls: 2, text: "一。\n\n二。",
			finish: "stop", recovery: "recovered:malformed", receipt: receiptWith(wrapInstructionCut + " " + wrapInstructionTool)},
		{name: "参数不符", streams: []string{longStream(wrapFinalFrame("一。", true), mismatched, wrapStop), done}, calls: 2, text: "一。\n\n二。",
			finish: "stop", recovery: "recovered:malformed", receipt: receiptWith(wrapInstructionCut + " " + wrapInstructionTool)},
		{name: "绕过", streams: []string{longStream(longTextFrame("一。", false), wrapStop), longStream(wrapFinalFrame("", false), wrapStop)}, calls: 2,
			text: "一。", finish: "stop", recovery: "recovered:marker;bypass"},
		{name: "策略提示帧嫌疑", streams: []string{longStream(plain("开场白。"), wrapShapeFrame(wrapFinalPart("一。", true), false, true, true), wrapStop)},
			calls: 1, text: "一。", finish: "max_tokens", provider: ProviderReasonPolicyFrame, recovery: "partial:policy_frame"},
		{name: "上游拦截也救", streams: []string{longStream(wrapFinalFrame("一。", true), longFinishFrame(3, "", 10, 5, 15)),
			longStream(wrapFinalFrame("二。", false), wrapStop)}, calls: 2, text: "一。\n\n二。",
			finish: "stop", recovery: "recovered:safety"},
		{name: "完成帧 stop 之后流尾报错", streams: []string{regenStream(`[8,"Resource has been exhausted (e.g. check quota)."]`,
			wrapFinalFrame("一。", true), wrapStop)}, calls: 1, text: "一。", finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:more"},
		{name: "通道冲突仍是发一段就停", streams: []string{longStream(longTextFrame("好的，下面是：", false), wrapFinalFrame("一。", true), wrapStop),
			longStream(longTextFrame("二。", false), wrapStop)}, calls: 2, text: "一。\n\n二。", finish: "stop",
			recovery: "recovered:more;wrap_degraded,one_chunk", degraded: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: append(test.streams, "不应再发")}
			client := longClient(t, upstream, model, defaults)
			observation := observeWrap(t, client, upstream, context.Background(), wrapRequest(model.ID))
			summary, finish := summarizeLong(observation.events), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summary.text != test.text || finish.FinishReason != test.finish ||
				finish.ProviderReason != test.provider || finish.TrailingError != nil || summary.tools != 0 {
				t.Fatalf("调用 %d 次，汇总 = %+v，结束 = %+v", len(observation.calls), summary, finish)
			}
			if result := rescueResult(observation.progress); result.Recovery != test.recovery {
				t.Fatalf("recovery = %q，期望 %q", result.Recovery, test.recovery)
			}
			if test.receipt != "" {
				contents := observation.calls[1].request.Contents
				if receipts := wrapReceipts(t, contents[len(contents)-1]); receipts[len(receipts)-1] != test.receipt || !hasFinal(observation.calls[1].request) {
					t.Fatalf("回执 = %v", receipts)
				}
			}
			degradedNotes := observation.notes.count(wrapDegradedNote)
			streak, _ := pauseStreak(&client.wrapPause, wrapPauseKey{model: model.ID, channel: ChannelPlayground})
			if test.degraded != (degradedNotes == 1) || test.degraded != (streak == 1) {
				t.Fatalf("降级 %d 行、记忆 %d 次，期望降级 %v: %v", degradedNotes, streak, test.degraded, observation.allLogs())
			}
		})
	}
}

// TestWrapTwoChunksStillW5 有效 final ≥2 个而 more=true 的 stop 仍按 W5 发回执续接（不降级），并把这个键的“发一段就停”计数清零；第一轮就 more=false
// 写完同样清零（续写轮 C=1、more=false 写完不算，不清零）；W8 第 2 次的降级不计入记忆
func TestWrapTwoChunksStillW5(t *testing.T) {
	model, defaults := wrapModel()
	key := wrapPauseKey{model: model.ID, channel: ChannelPlayground}
	upstream := &longUpstream{}
	client := longClient(t, upstream, model, defaults)
	for range 2 {
		observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	}
	if streak, _ := pauseStreak(&client.wrapPause, key); streak != 2 {
		t.Fatalf("连续 2 次发一段就停，记忆 = %d", streak)
	}
	observation := observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID),
		longStream(wrapFinalFrame("一。", true), wrapFinalFrame("二。", true), wrapStop), longStream(wrapFinalFrame("三。", false), wrapStop))
	if summary := summarizeLong(observation.events); len(observation.calls) != 2 || summary.text != "一。\n\n二。\n\n三。" ||
		rescueResult(observation.progress).Recovery != "recovered:more" || observation.notes.count(wrapDegradedNote) != 0 {
		t.Fatalf("C=2 应按 W5 续写：调用 %d 次，汇总 = %+v，结果 = %+v", len(observation.calls), summary, rescueResult(observation.progress))
	}
	second := observation.calls[1].request
	if receipts := wrapReceipts(t, second.Contents[len(second.Contents)-1]); !hasFinal(second) ||
		!reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, receiptWith(wrapInstructionNormal)}) {
		t.Fatalf("W5 的回执续接: %v", receipts)
	}
	if streak, _ := pauseStreak(&client.wrapPause, key); streak != 0 {
		t.Fatalf("交出 ≥2 个有效 final 应清零，记忆 = %d", streak)
	}
	// 第一轮就 more=false 写完：清零
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), longStream(wrapFinalFrame("写完了。", false), wrapStop))
	if streak, _ := pauseStreak(&client.wrapPause, key); streak != 0 {
		t.Fatalf("第一轮就 more=false 写完应清零，记忆 = %d", streak)
	}
	// W8 第 2 次的降级不计入
	ghost := wrapFrame(wrapCallPart("lookup", wrapArgs(), ""))
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	observation = observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID),
		longStream(wrapFinalFrame("一。", true), ghost, wrapStop), longStream(ghost, wrapStop), longStream(longTextFrame("二。", false), wrapStop))
	if observation.notes.count(wrapDegradedNote+"工具类中断第 2 次") != 1 || strings.Contains(rescueResult(observation.progress).Recovery, "one_chunk") {
		t.Fatalf("应是 W8 第 2 次的降级: %v %+v", observation.allLogs(), rescueResult(observation.progress))
	}
	if streak, _ := pauseStreak(&client.wrapPause, key); streak != 1 {
		t.Fatalf("W8 的降级不计入、也不清零，记忆 = %d", streak)
	}
	// 续写轮（不是第一轮）恰好 1 个有效 final 且 more=false 写完，不是“第一轮就 more=false 写完”：不清零。第一轮有效 final 加幽灵调用照 W8（第 1 次，
	// 不认定、不清零），续写轮写完；计数保持 2，紧接着再来一次发一段就停就开始暂停
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	observation = observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID),
		longStream(wrapFinalFrame("一。", true), ghost, wrapStop), longStream(wrapFinalFrame("二。", false), wrapStop))
	if summary := summarizeLong(observation.events); len(observation.calls) != 2 || summary.text != "一。\n\n二。" ||
		rescueResult(observation.progress).Recovery != "recovered:malformed" {
		t.Fatalf("应是 W8 第 1 次续写后写完：调用 %d 次，汇总 = %+v，结果 = %+v", len(observation.calls), summary, rescueResult(observation.progress))
	}
	if streak, until := pauseStreak(&client.wrapPause, key); streak != 2 || !until.IsZero() {
		t.Fatalf("续写轮 C=1、more=false 写完不应清零，记忆 = %d %v", streak, until)
	}
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	if streak, until := pauseStreak(&client.wrapPause, key); streak != 3 || until.IsZero() {
		t.Fatalf("没被清零时再来一次应开始暂停，记忆 = %d %v", streak, until)
	}
}

// TestWrapPauseAfterThreeOneChunks 进程内暂停记忆：同一模型（Playground）连续 3 次发一段就停 → 第 4 个请求不包裹（请求里没有 final，照常加结束标记，
// 与关了包裹的 full- 请求体逐字节相同），写一次 `工具包裹 | 不包裹：本模型近期连续 3 次发一段就停，暂停包裹至 10:30`；暂停期间不包裹的请求不影响
// 计数；假时钟过 30 分钟后恢复包裹（写“已启用”），计数从零开始；不同模型互不影响。中途一次交出 ≥2 段即清零，之后要再连续 3 次才暂停
func TestWrapPauseAfterThreeOneChunks(t *testing.T) {
	model, defaults := wrapModel()
	other := model
	other.ID = "wrap-test-other"
	key := wrapPauseKey{model: model.ID, channel: ChannelPlayground}
	upstream := &longUpstream{}
	client := longClient(t, upstream, model, defaults)
	client.catalogs[longTestAccount].entries[other.ID] = modelEntry{model: other, defaults: defaults}
	clock := &fakeWrapClock{now: wrapPauseBase}
	client.wrapPause.now = clock.Now

	for index := range 3 {
		observation := observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
		if len(observation.calls) != 2 || !hasFinal(observation.calls[0].request) || observation.notes.count(wrapDegradedNote+wrapDegradeOneChunk) != 1 {
			t.Fatalf("第 %d 次：应包裹并降级: %v", index+1, observation.allLogs())
		}
		clock.advance(time.Minute)
	}
	if streak, until := pauseStreak(&client.wrapPause, key); streak != 3 || !until.Equal(wrapPauseBase.Add(2*time.Minute+wrapPauseDuration)) {
		t.Fatalf("连续 3 次应暂停 30 分钟: %d %v", streak, until)
	}
	reason := wrapSkippedInfo + "本模型近期连续 3 次发一段就停，暂停包裹至 10:32"
	paused := observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), longStream(longTextFrame("正文。", false), wrapStop))
	if len(paused.calls) != 1 || hasFinal(paused.calls[0].request) || !paused.calls[0].request.endMarker ||
		!reflect.DeepEqual(paused.infos.matching(wrapSkippedInfo), []string{reason}) || len(paused.infos.matching(wrapEnabledInfo)) != 0 {
		t.Fatalf("暂停期间不包裹: 调用 %d 次，日志 %v", len(paused.calls), paused.allLogs())
	}
	if summary := summarizeLong(paused.events); summary.text != "正文。" || summary.finishes[0] != "stop" {
		t.Fatalf("暂停期间的 full- 照常加结束标记写完: %+v", summary)
	}
	if streak, _ := pauseStreak(&client.wrapPause, key); streak != 3 {
		t.Fatalf("暂停期间不包裹的请求不影响计数: %d", streak)
	}
	// 与关了包裹的 full- 请求体逐字节相同（不包裹的 full- 不变）
	disabled := wrapRequest(model.ID)
	disabled.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
	plainUpstream := &longUpstream{streams: []string{longStream(longTextFrame("正文。", false), wrapStop)}}
	plain := observeWrap(t, longClient(t, plainUpstream, model, defaults), plainUpstream, context.Background(), disabled)
	if !reflect.DeepEqual(paused.calls[0].body, plain.calls[0].body) || !reflect.DeepEqual(eventsWithoutTimes(paused.events), eventsWithoutTimes(plain.events)) {
		t.Fatalf("暂停期间的请求应与关了包裹的 full- 逐字节、逐事件相同:\n%v\n%v", paused.calls[0].body, plain.calls[0].body)
	}
	// 交出前重新生成（同一个请求再发一次）：原因每请求只写一次
	regen := observeMore(t, client, upstream, variantContext(context.Background()), wrapRequest(model.ID),
		longStream(longFinishFrame(12, "", 10, 0, 10)), longStream(longTextFrame("正文。", false), wrapStop))
	if len(regen.calls) != 2 || len(regen.infos.matching(wrapSkippedInfo)) != 1 || hasFinal(regen.calls[1].request) {
		t.Fatalf("重新生成时暂停原因只写一次: 调用 %d 次，%v", len(regen.calls), regen.infos.matching(wrapSkippedInfo))
	}
	// 另一个模型不受影响
	if observation := observeMore(t, client, upstream, context.Background(), wrapRequest(other.ID), longStream(wrapFinalFrame("写完了。", false), wrapStop)); !hasFinal(observation.calls[0].request) {
		t.Fatal("另一个模型应照常包裹")
	}
	// 30 分钟到期：自动恢复包裹，计数从零开始
	clock.advance(wrapPauseDuration)
	resumed := observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	if !hasFinal(resumed.calls[0].request) || len(resumed.infos.matching(wrapEnabledInfo)) != 1 || len(resumed.infos.matching(wrapSkippedInfo)) != 0 {
		t.Fatalf("到期后应恢复包裹: %v", resumed.allLogs())
	}
	if streak, until := pauseStreak(&client.wrapPause, key); streak != 1 || !until.IsZero() {
		t.Fatalf("恢复后计数从零开始: %d %v", streak, until)
	}
	// 中途一次交出 ≥2 段清零：之后再 2 次不暂停，第 3 次才暂停
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID),
		longStream(wrapFinalFrame("一。", true), wrapFinalFrame("二。", false), wrapStop))
	for range 2 {
		observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...)
	}
	if observation := observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), oneChunkStreams("一。")...); !hasFinal(observation.calls[0].request) {
		t.Fatal("清零之后第 3 次之前应照常包裹")
	}
	if observation := observeMore(t, client, upstream, context.Background(), wrapRequest(model.ID), longStream(longTextFrame("正文。", false), wrapStop)); hasFinal(observation.calls[0].request) {
		t.Fatal("清零之后再连续 3 次应暂停")
	}
}

// TestWrapPauseMemory 记忆本身（键 = 目录模型 ID + 通道）：Playground 与 Build、不同模型各记各的；连续第 3 次开始暂停 30 分钟；暂停期间再记不延长、
// 清零只清计数不解除暂停；到期自动恢复、计数从零开始；没有注入时钟时用 time.Now；零值可用；只对 full- 请求查记忆
func TestWrapPauseMemory(t *testing.T) {
	clock := &fakeWrapClock{now: wrapPauseBase}
	memory := &wrapPauseMemory{now: clock.Now}
	playground := wrapPauseKey{model: "m1", channel: ChannelPlayground}
	build := wrapPauseKey{model: "m1", channel: ChannelBuild}
	another := wrapPauseKey{model: "m2", channel: ChannelPlayground}
	for index := range 2 {
		if _, started := memory.noteOneChunk(playground); started {
			t.Fatalf("第 %d 次不应暂停", index+1)
		}
	}
	memory.noteOneChunk(build)
	memory.noteOneChunk(another)
	until, started := memory.noteOneChunk(playground)
	if !started || !until.Equal(wrapPauseBase.Add(30*time.Minute)) || !memory.pausedUntil(playground).Equal(until) {
		t.Fatalf("连续第 3 次应暂停到 10:30: %v %v", until, started)
	}
	if !memory.pausedUntil(build).IsZero() || !memory.pausedUntil(another).IsZero() {
		t.Fatal("Build 与另一个模型不受影响")
	}
	if streak, _ := pauseStreak(memory, build); streak != 1 {
		t.Fatalf("Build 键各记各的: %d", streak)
	}
	if got := wrapPausedReason(until); got != "本模型近期连续 3 次发一段就停，暂停包裹至 10:30" {
		t.Fatalf("暂停原因 = %q", got)
	}
	clock.advance(10 * time.Minute)
	if again, started := memory.noteOneChunk(playground); started || !again.Equal(until) {
		t.Fatalf("暂停期间再记不延长: %v %v", again, started)
	}
	memory.reset(playground)
	if streak, paused := pauseStreak(memory, playground); streak != 0 || !paused.Equal(until) || !memory.pausedUntil(playground).Equal(until) {
		t.Fatalf("清零只清计数、不解除暂停: %d %v", streak, paused)
	}
	clock.advance(20*time.Minute - time.Second)
	if memory.pausedUntil(playground).IsZero() {
		t.Fatal("还没到期")
	}
	clock.advance(time.Second)
	if !memory.pausedUntil(playground).IsZero() {
		t.Fatal("30 分钟到期应自动恢复")
	}
	if streak, _ := pauseStreak(memory, playground); streak != 0 {
		t.Fatalf("到期后计数从零开始: %d", streak)
	}
	memory.reset(build)
	if streak, _ := pauseStreak(memory, build); streak != 0 || len(memory.entries) != 1 {
		t.Fatalf("清零后不留空记录: %d %v", streak, memory.entries)
	}
	// 零值可用，没有注入时钟时用 time.Now
	var zero wrapPauseMemory
	for range wrapPauseStreak {
		until, started = zero.noteOneChunk(playground)
	}
	if !started || until.Before(time.Now().Add(29*time.Minute)) || until.After(time.Now().Add(31*time.Minute)) {
		t.Fatalf("零值记忆按 time.Now 暂停: %v %v", until, started)
	}
	// 只对 full- 请求查记忆
	client := &Client{}
	client.wrapPause.now = clock.Now
	for range wrapPauseStreak {
		client.wrapPause.noteOneChunk(another)
	}
	full := wrapRequest("m2")
	if client.wrapPausedUntil(full, "m2", ChannelPlayground).IsZero() || !client.wrapPausedUntil(full, "m2", ChannelBuild).IsZero() {
		t.Fatal("full- 请求按模型与通道查记忆")
	}
	full.FullOutput = false
	if !client.wrapPausedUntil(full, "m2", ChannelPlayground).IsZero() {
		t.Fatal("不带 full- 的请求不查记忆")
	}
}

// TestWrapEligiblePaused 适用条件第 12 条（本模型没有暂停包裹）排在最后：别的条件不满足时写别的原因；只有暂停时写暂停原因
func TestWrapEligiblePaused(t *testing.T) {
	model, defaults := wrapModel()
	request := wrapRequest(model.ID)
	plan, _ := newContinuationPlan(request, defaults, model.ID)
	until := wrapPauseBase.Add(wrapPauseDuration)
	if reason, wanted := wrapEligible(request, model, defaults, plan, "", false, false, until); !wanted ||
		reason != "本模型近期连续 3 次发一段就停，暂停包裹至 10:30" {
		t.Fatalf("原因 = %q", reason)
	}
	if reason, _ := wrapEligible(request, model, defaults, plan, "", false, false, time.Time{}); reason != "" {
		t.Fatalf("没有暂停时应包裹: %q", reason)
	}
	request.Tools.ToolConfig.Mode = "none"
	if reason, _ := wrapEligible(request, model, defaults, plan, "", false, false, until); reason != "tool_choice=none（客户端明确不要工具）" {
		t.Fatalf("别的条件不满足时写别的原因: %q", reason)
	}
	if reason, _ := wrapEligible(wrapRequest(model.ID), model, defaults, plan, "", false, true, until); reason != "本请求已降级为不包裹" {
		t.Fatalf("已降级优先: %q", reason)
	}
	plainRequest := wrapRequest(model.ID)
	plainRequest.FullOutput = false
	if _, wanted := wrapEligible(plainRequest, model, defaults, plan, "", false, false, until); wanted {
		t.Fatal("不带 full- 的请求不在包裹范围内")
	}
}

// TestWrapPauseMemoryConcurrent 记忆并发安全（-race）：许多请求同时记“发一段就停”、清零与查询，暂停只开始一次
func TestWrapPauseMemoryConcurrent(t *testing.T) {
	clock := &fakeWrapClock{now: wrapPauseBase}
	memory := &wrapPauseMemory{now: clock.Now}
	keys := []wrapPauseKey{{model: "m1", channel: ChannelPlayground}, {model: "m1", channel: ChannelBuild}, {model: "m2", channel: ChannelPlayground}}
	var wait sync.WaitGroup
	var mu sync.Mutex
	starts := map[wrapPauseKey]int{}
	for worker := range 32 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range 50 {
				key := keys[(worker+index)%len(keys)]
				if _, started := memory.noteOneChunk(key); started {
					mu.Lock()
					starts[key]++
					mu.Unlock()
				}
				memory.pausedUntil(key)
				if worker%8 == 0 && index%10 == 0 {
					memory.reset(keys[2])
				}
			}
		}()
	}
	wait.Wait()
	for _, key := range keys[:2] {
		if starts[key] != 1 || memory.pausedUntil(key).IsZero() {
			t.Fatalf("%v 的暂停应只开始一次: %d", key, starts[key])
		}
	}
	// 包裹请求在同一个 Client 上并发：记忆与请求各自的状态互不干扰
	model, defaults := wrapModel()
	upstream := &longUpstream{}
	for range 8 {
		upstream.streams = append(upstream.streams, longStream(wrapFinalFrame("写完了。", false), wrapStop))
	}
	client := longClient(t, upstream, model, defaults)
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			events, err := client.Generate(context.Background(), wrapRequest(model.ID))
			if err != nil {
				t.Error(err)
				return
			}
			for event := range events {
				if event.Kind == EventFinish && event.FinishReason != "stop" {
					t.Errorf("结束 = %+v", event)
				}
			}
		}()
	}
	wait.Wait()
	if streak, until := pauseStreak(&client.wrapPause, wrapPauseKey{model: model.ID, channel: ChannelPlayground}); streak != 0 || !until.IsZero() {
		t.Fatalf("第一轮就写完的请求不计数: %d %v", streak, until)
	}
	if calls := upstream.snapshot(); len(calls) != 8 {
		t.Fatalf("应发 8 次，实际 %d 次", len(calls))
	}
}

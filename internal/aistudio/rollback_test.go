package aistudio

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// 拦截救援阶梯期间的回退（尾部扣住，docs/anti-truncation.md 3.9.1）的测试：本请求出现过阶梯判定之后，从下一轮起每轮扣住最后一个句子边界之后的残句，
// 这一轮被内容拦截、判定按阶梯续写时丢掉，其余结局照常放出；客户端、本条回复的已写正文、模型历史与可见字节数一致；每个 Generate 的第一轮不扣；
// 非阶梯结局与不扣时逐字节相同；放出的永远是合法 UTF-8；非正文事件先放出扣住的正文

// holdProbe 为单元测试里的尾部扣住：pass 记下放行的事件，fail 不为 nil 时 pass 记下之后返回它
type holdProbe struct {
	hold   *tailHold
	events []Event
	fail   error
}

func newHoldProbe(fence, written string) *holdProbe {
	return &holdProbe{hold: newTailHold(true, fence, written)}
}

func (probe *holdProbe) pass(event Event) error {
	probe.events = append(probe.events, event)
	return probe.fail
}

// text 返回放行的正文
func (probe *holdProbe) text() string {
	var text strings.Builder
	for _, event := range probe.events {
		if event.Kind == EventText {
			text.WriteString(event.Text)
		}
	}
	return text.String()
}

// write 依次放进几段正文
func (probe *holdProbe) write(t *testing.T, chunks ...string) {
	t.Helper()
	for _, chunk := range chunks {
		if err := probe.hold.forward(Event{Kind: EventText, Text: chunk, ProviderModel: "m"}, probe.pass); err != nil {
			t.Fatal(err)
		}
	}
}

// modelTurnText 返回请求最后一条模型轮的正文（不含思考；没有模型轮时为空串）
func modelTurnText(request GenerateRequest) string {
	for index := len(request.Contents) - 1; index >= 0; index-- {
		if request.Contents[index].Role != RoleAssistant {
			continue
		}
		var text strings.Builder
		for _, part := range request.Contents[index].Parts {
			if !part.Thought {
				text.WriteString(part.Text)
			}
		}
		return text.String()
	}
	return ""
}

// clientTexts 返回交给客户端的各个正文事件
func clientTexts(events []Event) []string {
	var texts []string
	for _, event := range events {
		if event.Kind == EventText {
			texts = append(texts, event.Text)
		}
	}
	return texts
}

// withoutTailHold 在关闭尾部扣住的情况下运行 run（测试钩子，结束时恢复）
func withoutTailHold(run func()) {
	tailHoldDisabled.Store(true)
	defer tailHoldDisabled.Store(false)
	run()
}

// sameAsUnheld 核对同一情形在尾部扣住打开与关闭时逐字节相同（各轮请求体、交给客户端的正文、结束与最终结果），返回打开时的观察结果
func sameAsUnheld(t *testing.T, model Model, defaults GenerationDefaults, streams []string, request GenerateRequest) ladderObservation {
	t.Helper()
	got := observeLadder(t, model, defaults, streams, request)
	var want ladderObservation
	withoutTailHold(func() { want = observeLadder(t, model, defaults, streams, request) })
	if len(got.calls) != len(want.calls) {
		t.Fatalf("调用 %d 次，不扣时 %d 次", len(got.calls), len(want.calls))
	}
	for index := range got.calls {
		if !reflect.DeepEqual(got.calls[index].body, want.calls[index].body) {
			t.Fatalf("第 %d 次请求与不扣时不同:\n%v\n%v", index+1, got.calls[index].body, want.calls[index].body)
		}
	}
	gotSummary, wantSummary := summarizeLong(got.events), summarizeLong(want.events)
	gotFinish, wantFinish := rescueFinish(got.events), rescueFinish(want.events)
	if gotSummary.text != wantSummary.text || !slices.Equal(gotSummary.finishes, wantSummary.finishes) || gotFinish.ProviderReason != wantFinish.ProviderReason ||
		got.result().Recovery != want.result().Recovery || got.result().Stop != want.result().Stop || got.record.String() != want.record.String() {
		t.Fatalf("结果与不扣时不同：%q/%v/%s %+v %q，期望 %q/%v/%s %+v %q", gotSummary.text, gotSummary.finishes, gotFinish.ProviderReason, got.result(),
			got.record.String(), wantSummary.text, wantSummary.finishes, wantFinish.ProviderReason, want.result(), want.record.String())
	}
	return got
}

// TestBlockRollbackFull full-：第 0 轮 “S1。S2。” 被拦截（码 8），第 1 轮（级 1）“X。Y前” 又被拦截，第 2 轮（级 2）“Z。” 写完。客户端只收到
// “S1。S2。X。Z。”（没有 “Y前”）；级 2 的模型轮恰好是 “S1。S2。X。”（合法 UTF-8）；带 rollback 标志，L2 写丢掉 4 字节，中断记录第 2 段带 rb4
func TestBlockRollbackFull(t *testing.T) {
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。S2。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), ladderRound("Z。", ladderDone), "不应再发",
	}, fullRequest(model.ID))
	calls, result, summary := observation.calls, observation.result(), summarizeLong(observation.events)
	if len(calls) != 3 || summary.text != "S1。S2。X。Z。" || summary.finishes[0] != "stop" ||
		result.Recovery != "recovered:prohibited_content,prohibited_content;rollback,block_rewrite" {
		t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(calls), summary, result)
	}
	if turn := modelTurnText(calls[2].request); turn != "S1。S2。X。" || !utf8.ValidString(turn) {
		t.Fatalf("级 2 的模型轮 = %q", turn)
	}
	if tailUserText(calls[2].request) != ladderPrompt(2, true) {
		t.Fatalf("级 2 的用户轮 = %q", tailUserText(calls[2].request))
	}
	if got := observation.infos.matching("退回到上一个完整句子"); !slices.Equal(got, []string{"抗截断 | 第 2 轮被上游拦截，退回到上一个完整句子 | 丢掉未交出的 4 字节"}) {
		t.Fatalf("L2 = %q", got)
	}
	segments := observation.segments()
	if len(segments) != 3 || strings.Contains(segments[0], ",rb") || !strings.Contains(segments[1], ",rb4") || strings.Contains(segments[2], ",rb") {
		t.Fatalf("中断记录 = %q", observation.record.String())
	}
}

// TestBlockRollbackLong long- 同上：交给客户端的每个正文事件里都没有 “Y前”，下一轮的模型轮恰好是客户端已收到的正文；救回之后又在流尾 429 换号时，
// 交出的续写状态里的已写正文、模型历史与可见字节数都与客户端收到的一致（被丢掉的字节从未进入它们）
func TestBlockRollbackLong(t *testing.T) {
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。S2。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), ladderRound("Z。", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	texts := clientTexts(observation.events)
	if got := strings.Join(texts, ""); got != "S1。S2。X。Z。" || len(observation.calls) != 3 {
		t.Fatalf("客户端正文 = %q，调用 %d 次", got, len(observation.calls))
	}
	for _, text := range texts {
		if strings.ContainsAny(text, "Y前") || !utf8.ValidString(text) {
			t.Fatalf("交给客户端的正文事件 %q 含被丢掉的字节", text)
		}
	}
	if turn := modelTurnText(observation.calls[2].request); turn != "S1。S2。X。" {
		t.Fatalf("级 2 的模型轮 = %q", turn)
	}
	// 级 2 写到一半遇到流尾 429：换号接着写，交出的续写状态与客户端一致
	upstream := &longUpstream{streams: []string{
		ladderRound("S1。S2。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), regenStream(resumeQuotaTrailer, longTextFrame("Z。W", false)),
	}}
	request := rescueRequest(model.ID)
	request.ResumeSwitch = true
	events, _, _ := rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
	var resumable *ResumableError
	if last := events[len(events)-1]; last.Kind != EventError || !errors.As(last.Err, &resumable) || resumable.State == nil {
		t.Fatalf("应以 *ResumableError 结束：%+v", last)
	}
	client := strings.Join(clientTexts(events), "")
	state := resumable.State
	var history strings.Builder
	for _, part := range state.history.snapshot() {
		history.WriteString(part.Text)
	}
	if client != "S1。S2。X。Z。W" || state.text != client || history.String() != client || state.visible != len(client) || resumable.Bytes != len(client) {
		t.Fatalf("客户端 %q，状态 text=%q history=%q visible=%d bytes=%d", client, state.text, history.String(), state.visible, resumable.Bytes)
	}
}

// TestBlockRollbackFirstRoundNotHeld 每个 Generate 的第一轮不扣：第 0 轮 “S1。S2前” 被拦截时整段照常交出（long-、full- 各一），级 1 的模型轮为
// “S1。S2前”，第 0 轮交给客户端的事件与不扣时相同
func TestBlockRollbackFirstRoundNotHeld(t *testing.T) {
	model, defaults := rescueModel()
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			request := rescueRequest(model.ID)
			if full {
				request = fullRequest(model.ID)
			}
			streams := []string{ladderRound("S1。S2前", ladderBlocked), ladderRound("完。", ladderDone), "不应再发"}
			observation := sameAsUnheld(t, model, defaults, streams, request)
			if turn := modelTurnText(observation.calls[1].request); turn != "S1。S2前" || summarizeLong(observation.events).text != "S1。S2前完。" ||
				strings.Contains(observation.result().Recovery, "rollback") {
				t.Fatalf("级 1 的模型轮 = %q，结果 %+v", turn, observation.result())
			}
			var unheld ladderObservation
			withoutTailHold(func() { unheld = observeLadder(t, model, defaults, streams, request) })
			if got, want := clientTexts(observation.events), clientTexts(unheld.events); !full && !slices.Equal(got[:1], want[:1]) {
				t.Fatalf("第 0 轮的事件 %q，不扣时 %q", got, want)
			}
		})
	}
}

// TestBlockRollbackWholeRound 级 1 的这一轮只有 “Y前”（没有句子边界）就又被拦截：整轮丢掉，级 2 的模型轮与级 1 相同、只是提示换了；不触发“无进展”
func TestBlockRollbackWholeRound(t *testing.T) {
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。S2。", ladderBlocked), ladderRound("Y前", ladderBlocked), ladderRound("Z。", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	calls, result := observation.calls, observation.result()
	if len(calls) != 3 || summarizeLong(observation.events).text != "S1。S2。Z。" || result.Result != "recovered" ||
		result.Recovery != "recovered:prohibited_content,prohibited_content;rollback,block_rewrite" {
		t.Fatalf("调用=%d 结果=%+v", len(calls), result)
	}
	if !reflect.DeepEqual(calls[2].request.Contents[:len(calls[2].request.Contents)-1], calls[1].request.Contents[:len(calls[1].request.Contents)-1]) ||
		tailUserText(calls[1].request) != ladderPrompt(1, true) || tailUserText(calls[2].request) != ladderPrompt(2, true) {
		t.Fatalf("级 2 的请求应只换提示：%q / %q", modelTurnText(calls[2].request), tailUserText(calls[2].request))
	}
	if got := observation.infos.matching("退回到上一个完整句子"); len(got) != 1 || !strings.HasSuffix(got[0], "丢掉未交出的 4 字节") {
		t.Fatalf("L2 = %q", got)
	}
}

// TestBlockRollbackLeadingCloser 上一轮以句末符号结尾、这一轮开头是右引号：右引号属于前一句，照常交出，只丢它之后的残句
func TestBlockRollbackLeadingCloser(t *testing.T) {
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("他说：“好。", ladderBlocked), ladderRound("”然后", ladderBlocked), ladderRound("完。", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	if summarizeLong(observation.events).text != "他说：“好。”完。" || modelTurnText(observation.calls[2].request) != "他说：“好。”" ||
		!strings.Contains(observation.result().Recovery, "rollback") {
		t.Fatalf("正文 %q，级 2 的模型轮 %q，结果 %+v", summarizeLong(observation.events).text, modelTurnText(observation.calls[2].request), observation.result())
	}
}

// TestBlockRollbackReleaseOnStop 不按阶梯续写的结局照常放出扣住的残句，在结束事件之前，客户端拿到的与不扣时相同：阶梯用完、救援轮数用完、
// 剩余输出额度不足、达到最多轮数
func TestBlockRollbackReleaseOnStop(t *testing.T) {
	model, defaults := rescueModel()
	plainModel, plainDefaults := longPlainModel("plain-rollback")
	extendRequest := longRequest(plainModel.ID, true)
	huge := int64(1000000)
	extendRequest.Config.MaxOutputTokens = &huge
	extendFrame := longFinishFrame(2, "", 10, 100, 110)
	var extended []string
	extended = append(extended, ladderRound("S1。", ladderBlocked))
	for range longOutputMaxRounds - 2 {
		extended = append(extended, longStream(longTextFrame("E。", false), extendFrame))
	}
	extended = append(extended, ladderRound("X。Y前", ladderBlocked), "不应再发")
	budget := rescueRequest(model.ID)
	budget.AntiTruncation = &AntiTruncationOptions{MaxRounds: 1}
	remaining := rescueRequest(model.ID)
	limit := int64(265)
	remaining.Config.MaxOutputTokens = &limit
	for _, test := range []struct {
		name            string
		model           Model
		defaults        GenerationDefaults
		streams         []string
		request         GenerateRequest
		text, stop      string
		rollback, calls int
	}{
		{name: "阶梯用完", model: model, defaults: defaults, streams: []string{
			ladderRound("S1。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), ladderRound("X。Y前", ladderBlocked),
			ladderRound("X。Y前", ladderBlocked), ladderRound("X。Y前", ladderBlocked), "不应再发",
		}, request: rescueRequest(model.ID), text: "S1。X。X。X。X。Y前", stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）", rollback: 3, calls: 5},
		{name: "救援轮数用完", model: model, defaults: defaults, streams: []string{
			ladderRound("S1。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), "不应再发",
		}, request: budget, text: "S1。X。Y前", stop: "救援轮数已用完（1）", calls: 2},
		{name: "剩余输出额度不足", model: model, defaults: defaults, streams: []string{
			ladderRound("S1。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), "不应再发",
		}, request: remaining, text: "S1。X。Y前", stop: fmt.Sprintf("剩余输出额度不足 %d", rescueMinBudget), calls: 2},
		{name: "达到最多轮数", model: plainModel, defaults: plainDefaults, streams: extended, request: extendRequest,
			text: "S1。" + strings.Repeat("E。", longOutputMaxRounds-2) + "X。Y前", stop: "达到最多轮数", calls: longOutputMaxRounds},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := sameAsUnheldText(t, test.model, test.defaults, test.streams, test.request)
			result, finish := observation.result(), rescueFinish(observation.events)
			if len(observation.calls) != test.calls || summarizeLong(observation.events).text != test.text || result.Stop != test.stop ||
				finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
				t.Fatalf("调用=%d 正文=%q 结束=%s/%s 结果=%+v", len(observation.calls), summarizeLong(observation.events).text, finish.FinishReason,
					finish.ProviderReason, result)
			}
			if got := len(observation.infos.matching("退回到上一个完整句子")); got != test.rollback {
				t.Fatalf("L2 %d 行，期望 %d", got, test.rollback)
			}
			// 残句在结束事件之前放出
			last := -1
			for index, event := range observation.events {
				if event.Kind == EventText && strings.HasSuffix(event.Text, "Y前") {
					last = index
				}
				if event.Kind == EventFinish && (last < 0 || last > index) {
					t.Fatalf("残句应在结束事件之前放出：%+v", observation.events)
				}
			}
		})
	}
}

// sameAsUnheldText 核对客户端收到的正文与不扣时相同（请求体不比：之前的阶梯轮回退过，模型轮本来就不同），返回打开时的观察结果
func sameAsUnheldText(t *testing.T, model Model, defaults GenerationDefaults, streams []string, request GenerateRequest) ladderObservation {
	t.Helper()
	got := observeLadder(t, model, defaults, streams, request)
	if strings.Contains(got.result().Recovery, "rollback") {
		return got
	}
	var want ladderObservation
	withoutTailHold(func() { want = observeLadder(t, model, defaults, streams, request) })
	if summarizeLong(got.events).text != summarizeLong(want.events).text || got.result().Recovery != want.result().Recovery {
		t.Fatalf("正文 %q / %+v，不扣时 %q / %+v", summarizeLong(got.events).text, got.result(), summarizeLong(want.events).text, want.result())
	}
	return got
}

// rollbackSamples 为性质测试的正文素材（中文、英文、右引号、右括号、代码栅栏、emoji 与 ZWJ 序列、没有句子边界的长段）
var rollbackSamples = []string{
	"他说：“好。”然后走了", "Hello. World! ", "pi is 3.14 and", "第一行\n第二行", "```go\nx := f(a)。\n```\n说明。", "（括号里。）后面",
	"👩\u200d👩\u200d👧 一家人！", "末尾没有标点", "e.g. this", "……", "!?", "」』",
}

// rollbackChunks 把 text 按 rng 随机切成若干段（在字符边界上切）
func rollbackChunks(rng *rand.Rand, text string) []string {
	runes := []rune(text)
	var chunks []string
	for len(runes) > 0 {
		size := min(1+rng.IntN(6), len(runes))
		chunks = append(chunks, string(runes[:size]))
		runes = runes[size:]
	}
	return chunks
}

// TestBlockRollbackNonBlockIdentical 性质测试：阶梯判定之后的一轮以 stop、max_tokens、other、断流、流尾 5xx、流尾 504 结束（不是阶梯资格的拦截），
// 正文随机切块：交给客户端的正文字节、各轮请求、结束与最终结果都与关闭扣住时逐字节相同（long-、full- 各一）
func TestBlockRollbackNonBlockIdentical(t *testing.T) {
	model, defaults := rescueModel()
	endings := map[string]func(frames ...string) string{
		"stop":       func(frames ...string) string { return longStream(append(frames, ladderDone)...) },
		"max_tokens": func(frames ...string) string { return longStream(append(frames, longFinishFrame(2, "", 10, 5, 15))...) },
		"other":      func(frames ...string) string { return longStream(append(frames, longFinishFrame(5, "", 10, 5, 15))...) },
		"断流":         func(frames ...string) string { return longStream(frames...) },
		"流尾 5xx":     func(frames ...string) string { return regenStream(`[13,"internal error"]`, frames...) },
		"流尾 504":     func(frames ...string) string { return regenStream(`[4,"deadline exceeded"]`, frames...) },
	}
	rng := rand.New(rand.NewPCG(7, 11))
	for _, name := range slices.Sorted(maps.Keys(endings)) {
		for _, full := range []bool{false, true} {
			for trial := range 7 {
				t.Run(fmt.Sprintf("%s/full=%v/%d", name, full, trial), func(t *testing.T) {
					var text strings.Builder
					for range 1 + rng.IntN(4) {
						text.WriteString(rollbackSamples[rng.IntN(len(rollbackSamples))])
					}
					if trial == 0 {
						// 整轮没有句子边界（全部扣到轮末）：照常放出，进展与“无进展”的判断与不扣时相同
						text.Reset()
						text.WriteString("末尾没有标点")
					}
					var frames []string
					for _, chunk := range rollbackChunks(rng, text.String()) {
						frames = append(frames, longTextFrame(chunk, false))
					}
					request := rescueRequest(model.ID)
					if full {
						request = fullRequest(model.ID)
					}
					streams := []string{ladderRound("S1。", ladderBlocked), endings[name](frames...), ladderRound("完。", ladderDone), ladderRound("完。", ladderDone)}
					sameAsUnheld(t, model, defaults, streams, request)
				})
			}
		}
	}
}

// TestTailHoldBoundaries 句子边界与窗口：右引号、右括号属于前一句（跨切块也一样），ASCII 句点只在后面跟空白时算，小数点不算，换行算，代码栅栏内
// 只认换行，残句超过 1024 字节整段放出、之后直通到下一个边界；这一轮开头的右引号接在之前已写正文的句末符号后面；轮末时末尾的边界算数
func TestTailHoldBoundaries(t *testing.T) {
	long := strings.Repeat("字", rollbackWindow/3+10)
	for _, test := range []struct {
		name, fence, written string
		chunks               []string
		released, pending    string
	}{
		{name: "右引号", chunks: []string{"他说：“好。”然后"}, released: "他说：“好。”", pending: "然后"},
		{name: "右引号跨切块", chunks: []string{"他说：“好。", "”然后"}, released: "他说：“好。”", pending: "然后"},
		{name: "句末在切块末尾先不放", chunks: []string{"他说：“好。"}, pending: "他说：“好。"},
		{name: "右括号", chunks: []string{"（括号里。）后面"}, released: "（括号里。）", pending: "后面"},
		{name: "ASCII 句点加空白", chunks: []string{"Hello. World"}, released: "Hello.", pending: " World"},
		{name: "句点在末尾还不知道", chunks: []string{"Hello."}, pending: "Hello."},
		{name: "句点之后的空白在下一段", chunks: []string{"Hello.", " World"}, released: "Hello.", pending: " World"},
		{name: "小数点", chunks: []string{"pi is 3.14 and"}, pending: "pi is 3.14 and"},
		{name: "感叹号", chunks: []string{"Wow! Next"}, released: "Wow!", pending: " Next"},
		{name: "换行", chunks: []string{"line one\nline"}, released: "line one\n", pending: "line"},
		{name: "栅栏内只认换行", fence: "```", chunks: []string{"x = f(a)。 y\nz。w"}, released: "x = f(a)。 y\n", pending: "z。w"},
		{name: "打开栅栏", chunks: []string{"说明。\n```go\nfmt.Println(1)。x"}, released: "说明。\n```go\n", pending: "fmt.Println(1)。x"},
		{name: "闭合栅栏之后", fence: "```", chunks: []string{"end\n```\n」后"}, released: "end\n```\n", pending: "」后"},
		{name: "栅栏外换行之后的右引号", chunks: []string{"一\n」后"}, released: "一\n」", pending: "后"},
		{name: "栅栏内换行之后的括号属于下一行", fence: "```", chunks: []string{"x = 1\n)y"}, released: "x = 1\n", pending: ")y"},
		{name: "闭合栅栏之后的右引号不接前面的句末", written: "前文。", chunks: []string{"a\n```\ncode\n```\n」后"}, released: "a\n```\ncode\n```\n",
			pending: "」后"},
		{name: "超过窗口整段放出", chunks: []string{long}, released: long},
		{name: "超过窗口之后到下一个边界", chunks: []string{long, "又", "一句。下"}, released: long + "又一句。", pending: "下"},
		{name: "超过窗口之后接缝是边界", chunks: []string{long + "。", "下"}, released: long + "。", pending: "下"},
		{name: "之前以句末结尾", written: "前文。", chunks: []string{"」接着"}, released: "」", pending: "接着"},
		{name: "之前停在句中", written: "前文", chunks: []string{"」接着"}, pending: "」接着"},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe := newHoldProbe(test.fence, test.written)
			probe.write(t, test.chunks...)
			if probe.text() != test.released || probe.hold.pending.String() != test.pending || probe.hold.pendingBytes() != len(test.pending) {
				t.Fatalf("放行 %q、扣住 %q，期望 %q、%q", probe.text(), probe.hold.pending.String(), test.released, test.pending)
			}
		})
	}
	// 轮末：keep 时末尾的边界算数（“X。” 整段放出），残句留着；不 keep 时全部放出
	for _, test := range []struct {
		text              string
		keep              bool
		released, pending string
	}{
		{"X。", true, "X。", ""}, {"X。Y前", true, "X。", "Y前"}, {"X。Y前", false, "X。Y前", ""}, {"他说：“好。”", true, "他说：“好。”", ""},
		{"Hello.", true, "", "Hello."},
	} {
		probe := newHoldProbe("", "")
		probe.write(t, test.text)
		if err := probe.hold.end(probe.pass, test.keep); err != nil || probe.text() != test.released || probe.hold.pending.String() != test.pending {
			t.Fatalf("%q keep=%v：放行 %q、扣住 %q", test.text, test.keep, probe.text(), probe.hold.pending.String())
		}
	}
	// 关闭（on 为假，或测试钩子）时为 nil，各方法直通
	var off *tailHold
	probe := &holdProbe{}
	if newTailHold(false, "", "") != nil || off.forward(Event{Kind: EventText, Text: "a"}, probe.pass) != nil || off.end(probe.pass, true) != nil ||
		off.release(probe.pass) != nil || off.pendingBytes() != 0 || probe.text() != "a" {
		t.Fatal("不扣时应直通")
	}
	if dropped, err := off.drop(probe.pass); dropped != 0 || err != nil {
		t.Fatal("不扣时 drop 应为 0")
	}
	off.discard()
	withoutTailHold(func() {
		if newTailHold(true, "", "") != nil {
			t.Fatal("测试钩子打开时不应扣")
		}
	})
	// 带签名、seed 与模板：放出的部分沿用第一个扣住事件的模型
	probe = newHoldProbe("", "")
	probe.write(t, "甲", "乙。丙")
	if len(probe.events) != 1 || probe.events[0].ProviderModel != "m" || probe.events[0].Text != "甲乙。" {
		t.Fatalf("放行的事件 %+v", probe.events)
	}
}

// referenceBoundaries 为性质测试的参照（独立于实现逐字符判定整段正文）：written 之后接着写 text，返回 text 里每个句子边界的偏移（0 为接缝）。
// fence 为 text 开头那一行的代码栅栏状态（text 从新的一行开始逐行更新，与续写循环接上结束标记过滤器的写法相同；written 按这个状态判定）。
// 句末符号：换行一律算；栅栏外另有 。！？!?… 与后面跟空白的 ASCII 句点；栅栏外句末符号后面同在栅栏外的右引号、右括号并入前一句
func referenceBoundaries(written, text, fence string) map[int]bool {
	full := written + text
	offset := len(written)
	fenced := make([]bool, len(full))
	for index := range offset {
		fenced[index] = fence != ""
	}
	state, lineStart := fence, offset
	for index := offset; index < len(full); index++ {
		fenced[index] = state != ""
		if full[index] == '\n' {
			state, lineStart = nextFence(full[lineStart:index], state), index+1
		}
	}
	boundaries := map[int]bool{}
	for index := 0; index < len(full); {
		r, size := utf8.DecodeRuneInString(full[index:])
		end := index + size
		terminal := r == '\n' || !fenced[index] && strings.ContainsRune("。！？!?…", r)
		if r == '.' && !fenced[index] && end < len(full) {
			next, _ := utf8.DecodeRuneInString(full[end:])
			terminal = unicode.IsSpace(next)
		}
		if terminal {
			for !fenced[index] && end < len(full) && !fenced[end] {
				next, nextSize := utf8.DecodeRuneInString(full[end:])
				if !strings.ContainsRune(`"'”’」』)）]】》`, next) {
					break
				}
				end += nextSize
			}
			if end >= offset {
				boundaries[end-offset] = true
			}
		}
		index += size
	}
	return boundaries
}

// holdChecker 逐段核对尾部扣住的状态（性质测试用，按增量核对，长输入也是线性的）：sofar 为这一轮到目前放进去的全部正文，boundaries 为参照的
// 句子边界（升序），checked 为已核对过的放行事件个数，released 为放行正文的字节数
type holdChecker struct {
	probe      *holdProbe
	sofar      strings.Builder
	boundaries []int
	checked    int
	released   int
}

// check 核对：放行的正文依次就是 sofar 的开头、每个事件都是合法 UTF-8；放行加扣住 = sofar；扣住的不超过窗口；扣住的不为空时从一个句子边界
// （或这一轮开头）开始，而且之后到 sofar 末尾之前（final 时含末尾）再没有边界，即扣住的是最后一个边界之后的残句（与上游怎么切块无关）
func (checker *holdChecker) check(t *testing.T, final bool) {
	t.Helper()
	sofar := checker.sofar.String()
	for _, event := range checker.probe.events[checker.checked:] {
		if !utf8.ValidString(event.Text) {
			t.Fatalf("放行的事件不是合法 UTF-8：%q", event.Text)
		}
		if event.Kind != EventText {
			continue
		}
		if !strings.HasPrefix(sofar[checker.released:], event.Text) {
			t.Fatalf("放行的 %q 不接着之前放行的正文（偏移 %d）", event.Text, checker.released)
		}
		checker.released += len(event.Text)
	}
	checker.checked = len(checker.probe.events)
	pending := checker.probe.hold.pending.String()
	if sofar[checker.released:] != pending {
		t.Fatalf("放行 %d 字节 + 扣住 %q ≠ 输入（%d 字节）", checker.released, pending, len(sofar))
	}
	if len(pending) > rollbackWindow {
		t.Fatalf("扣住 %d 字节超过窗口", len(pending))
	}
	if pending == "" {
		return
	}
	start := checker.released
	index, found := slices.BinarySearch(checker.boundaries, start)
	if start != 0 && !found {
		t.Fatalf("扣住的 %q 不从句子边界开始（偏移 %d，输入 %q）", pending, start, sofar)
	}
	if found {
		index++
	}
	if index < len(checker.boundaries) {
		if next := checker.boundaries[index]; next < len(sofar) || final && next == len(sofar) {
			t.Fatalf("扣住的 %q 里还有句子边界 %d（输入 %q）", pending, next, sofar)
		}
	}
}

// FuzzTailHold 随机切块（中日韩文字、emoji 与 ZWJ 序列、代码栅栏、右引号、超过窗口的长段，中间夹着非正文事件）：放行加扣住始终等于输入，扣住的
// 始终从最后一个句子边界开始（或整段放出、直通到下一个边界），不超过窗口；放行的每个事件都是合法 UTF-8；轮末 keep 时放行到最后一个边界，drop
// 丢掉的正是扣住的部分
func FuzzTailHold(f *testing.F) {
	for _, sample := range rollbackSamples {
		f.Add(sample, []byte{2, 5, 1}, uint8(0), true)
	}
	f.Add("一句话。”引号」后面\n```\ncode。line\n```\n」结束", []byte{1, 1, 1, 13, 1, 2}, uint8(3), true)
	f.Add(strings.Repeat("长", 400)+"。尾"+strings.Repeat("x", 1100)+". next", []byte{100, 50, 13, 7}, uint8(1), false)
	f.Add("👩\u200d👩\u200d👧\u200d👦🏳\ufe0f\u200d🌈。e\u0301！", []byte{1, 2, 3}, uint8(2), true)
	f.Add("A.\n```go\nfmt.Println(\"。\")\n```\n。」B", []byte{3, 26, 4}, uint8(5), true)
	written := []string{"", "前文。", "前文", "前文。」", "Hi.", "```go\n", "```go\ncode\n", "说明\n```\n"}
	f.Fuzz(func(t *testing.T, text string, cuts []byte, prefix uint8, keep bool) {
		text = strings.ToValidUTF8(text, "?")
		if len(text) > 1<<16 {
			text = strings.ToValidUTF8(text[:1<<16], "")
		}
		before := written[int(prefix)%len(written)]
		fence := openFence(before)
		reference := referenceBoundaries(before, text, fence)
		checker := &holdChecker{probe: newHoldProbe(fence, before), boundaries: slices.Sorted(maps.Keys(reference))}
		probe := checker.probe
		runes := []rune(text)
		for index := 0; len(runes) > 0; index++ {
			cut := byte(3)
			if len(cuts) > 0 {
				cut = cuts[index%len(cuts)]
			}
			size := min(1+int(cut%9), len(runes))
			if cut%13 == 0 && cut > 0 {
				// 中间夹一个非正文事件（来源）：先放出扣住的正文，再放行它
				if err := probe.hold.forward(Event{Kind: EventGrounding}, probe.pass); err != nil {
					t.Fatal(err)
				}
				if last := probe.events[len(probe.events)-1]; last.Kind != EventGrounding || probe.hold.pendingBytes() != 0 {
					t.Fatalf("非正文事件应在扣住的正文之后放行：%+v", probe.events)
				}
			}
			if cut%11 == 0 {
				size = min(len(runes), 1+int(cut)*7)
			}
			chunk := string(runes[:size])
			runes = runes[size:]
			checker.sofar.WriteString(chunk)
			probe.write(t, chunk)
			checker.check(t, false)
		}
		if err := probe.hold.end(probe.pass, keep); err != nil {
			t.Fatal(err)
		}
		if !keep && probe.hold.pendingBytes() != 0 {
			t.Fatal("不 keep 时应全部放出")
		}
		checker.check(t, true)
		held := probe.hold.pending.String()
		if dropped, err := probe.hold.drop(probe.pass); err != nil || dropped != len(held) || probe.hold.pendingBytes() != 0 ||
			checker.released+dropped != len(text) {
			t.Fatalf("drop 丢掉 %d 字节，扣住的是 %q", dropped, held)
		}
	})
}

// TestTailHoldNonTextFlush 残句之后出现来源、引用、代码执行与结果、函数调用、思考、独立签名：先放出残句，再放行这个事件（顺序不变）；放出之后
// 直通到下一个句子边界（回退不越过它们）。续写循环里搜索来源的位置与不扣时相同
func TestTailHoldNonTextFlush(t *testing.T) {
	for _, event := range []Event{
		{Kind: EventGrounding, Grounding: &GroundingMetadata{}}, {Kind: EventCitation}, {Kind: EventExecutableCode, ExecutableCode: &ExecutableCode{Code: "1"}},
		{Kind: EventCodeExecutionResult, CodeExecutionResult: &CodeExecutionResult{Output: "1"}}, {Kind: EventToolCall}, {Kind: EventReasoning, Text: "想"},
		{Kind: EventThoughtSignature, ThoughtSignature: "sig"}, {Kind: EventMedia},
	} {
		probe := newHoldProbe("", "")
		probe.write(t, "A。B")
		if err := probe.hold.forward(event, probe.pass); err != nil {
			t.Fatal(err)
		}
		probe.write(t, "C前")
		kinds := []EventKind{}
		for _, got := range probe.events {
			kinds = append(kinds, got.Kind)
		}
		if !slices.Equal(kinds, []EventKind{EventText, EventText, event.Kind, EventText}) || probe.text() != "A。BC前" || probe.hold.pendingBytes() != 0 {
			t.Fatalf("%s：事件 %v，放行 %q，扣住 %d", event.Kind, kinds, probe.text(), probe.hold.pendingBytes())
		}
		// 这一轮开头只有右引号就遇到非正文事件：右引号接在之前已写正文的句末之后，放出之后接缝仍是边界，接着扣
		probe = newHoldProbe("", "前文。")
		probe.write(t, "」")
		if err := probe.hold.forward(event, probe.pass); err != nil {
			t.Fatal(err)
		}
		probe.write(t, "后")
		if probe.text() != "」" || probe.hold.pending.String() != "后" {
			t.Fatalf("%s：开头的右引号之后放行 %q，扣住 %q", event.Kind, probe.text(), probe.hold.pending.String())
		}
		// 残句停在句末：非正文事件之后接着扣（接缝就是边界）
		probe = newHoldProbe("", "")
		probe.write(t, "A。")
		if err := probe.hold.forward(event, probe.pass); err != nil {
			t.Fatal(err)
		}
		probe.write(t, "C前")
		if probe.text() != "A。" || probe.hold.pending.String() != "C前" || probe.events[len(probe.events)-1].Kind != event.Kind {
			t.Fatalf("%s：放行 %q，扣住 %q", event.Kind, probe.text(), probe.hold.pending.String())
		}
	}
	// 续写循环：搜索来源与代码执行在阶梯轮里先放出残句，来源位置与不扣时相同；代码执行之后被拦截只丢它之后的残句
	model, defaults := rescueModel()
	observation := observeLadder(t, model, defaults, []string{
		ladderRound("S1。", ladderBlocked),
		longStream(longTextFrame("X。Y", false), longGroundingFrame(0, 2), longTextFrame("Z前", false), ladderBlocked),
		ladderRound("完。", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	var grounding *GroundingMetadata
	for _, event := range observation.events {
		if event.Kind == EventGrounding {
			grounding = event.Grounding
		}
	}
	var unheld ladderObservation
	withoutTailHold(func() {
		unheld = observeLadder(t, model, defaults, []string{
			ladderRound("S1。", ladderBlocked),
			longStream(longTextFrame("X。Y", false), longGroundingFrame(0, 2), longTextFrame("Z前", false), ladderBlocked),
			ladderRound("完。", ladderDone), "不应再发",
		}, rescueRequest(model.ID))
	})
	var want *GroundingMetadata
	for _, event := range unheld.events {
		if event.Kind == EventGrounding {
			want = event.Grounding
		}
	}
	if grounding == nil || !reflect.DeepEqual(grounding, want) || summarizeLong(observation.events).text != "S1。X。YZ前完。" {
		t.Fatalf("来源 %+v（不扣时 %+v），正文 %q", grounding, want, summarizeLong(observation.events).text)
	}
	observation = observeLadder(t, model, defaults, []string{
		ladderRound("S1。", ladderBlocked), longStream(longTextFrame("X。", false), codeFrame(), longTextFrame("Z前", false), ladderBlocked),
		ladderRound("完。", ladderDone), "不应再发",
	}, rescueRequest(model.ID))
	calls := observation.calls
	parts := calls[2].request.Contents[len(calls[2].request.Contents)-2].Parts
	if summarizeLong(observation.events).text != "S1。X。完。" || len(parts) == 0 || parts[len(parts)-1].CodeExecutionResult == nil ||
		!strings.Contains(observation.result().Recovery, "rollback") {
		t.Fatalf("代码执行之后的残句：正文 %q，模型轮 %+v，结果 %+v", summarizeLong(observation.events).text, parts, observation.result())
	}
}

// TestTailHoldSignature 扣住的正文带着还没交出的思考签名：丢掉时签名作为独立签名事件交出；放出时签名随放出的第一段；带签名的正文到来时先放出之前
// 扣住的部分，再以它为模板
func TestTailHoldSignature(t *testing.T) {
	probe := newHoldProbe("", "")
	if err := probe.hold.forward(Event{Kind: EventText, Text: "残句", ThoughtSignature: "sig-1", ProviderModel: "m"}, probe.pass); err != nil {
		t.Fatal(err)
	}
	dropped, err := probe.hold.drop(probe.pass)
	if err != nil || dropped != len("残句") || len(probe.events) != 1 || probe.events[0].Kind != EventThoughtSignature ||
		probe.events[0].ThoughtSignature != "sig-1" || probe.events[0].ProviderModel != "m" {
		t.Fatalf("丢掉 %d 字节，事件 %+v", dropped, probe.events)
	}
	probe = newHoldProbe("", "")
	if err := probe.hold.forward(Event{Kind: EventText, Text: "一。二", ThoughtSignature: "sig-2"}, probe.pass); err != nil {
		t.Fatal(err)
	}
	if err := probe.hold.forward(Event{Kind: EventText, Text: "三", ThoughtSignature: "sig-3"}, probe.pass); err != nil {
		t.Fatal(err)
	}
	if err := probe.hold.release(probe.pass); err != nil {
		t.Fatal(err)
	}
	var signatures []string
	for _, event := range probe.events {
		signatures = append(signatures, event.Text+"/"+event.ThoughtSignature)
	}
	if !slices.Equal(signatures, []string{"一。/sig-2", "二/", "三/sig-3"}) {
		t.Fatalf("放出的事件 %q", signatures)
	}
}

// TestTailHoldEndMarker 加了结束标记的请求：半截标记加残句被拦截时两者都丢（标记由结束标记过滤器丢、残句由回退丢）；正常 stop 时标记删掉、残句
// 照常放出，标记在结尾（不发核对轮）
func TestTailHoldEndMarker(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{literal: true, streams: []string{
		ladderRound("S1。", ladderBlocked), ladderRound("X。Y前\n[[EN", ladderBlocked), ladderRound("完。\n[[END]]", ladderDone), "不应再发",
	}}
	observation := observeLadderUpstream(t, model, defaults, upstream, context.Background(), rescueRequest(model.ID))
	if summarizeLong(observation.events).text != "S1。X。完。" || modelTurnText(observation.calls[2].request) != "S1。X。" ||
		!strings.Contains(observation.result().Recovery, "rollback") {
		t.Fatalf("正文 %q，级 2 的模型轮 %q，结果 %+v", summarizeLong(observation.events).text, modelTurnText(observation.calls[2].request), observation.result())
	}
	upstream = &longUpstream{literal: true, streams: []string{
		ladderRound("S1。", ladderBlocked), ladderRound("X。Y前\n[[END]]", ladderDone), "不应再发",
	}}
	observation = observeLadderUpstream(t, model, defaults, upstream, context.Background(), rescueRequest(model.ID))
	if len(observation.calls) != 2 || summarizeLong(observation.events).text != "S1。X。Y前" || observation.result().Recovery != "recovered:prohibited_content" {
		t.Fatalf("调用=%d 正文 %q，结果 %+v", len(observation.calls), summarizeLong(observation.events).text, observation.result())
	}
}

// TestTailHoldOffCases 不扣的情形：启用条件逐项（阶梯关闭、救援轮数为 0、没有出现过阶梯判定、这个 Generate 的第一轮、官网续写编码、结构化输出、
// 带停止序列、包裹激活轮）；经续写循环的带停止序列、包裹激活轮、BlockLegacy 与不扣时逐字节相同
func TestTailHoldOffCases(t *testing.T) {
	model, defaults := rescueModel()
	base := func() (*rescueRun, *longOutputPlan, GenerateRequest) {
		request := rescueRequest(model.ID)
		run := newRescueRun(request, nil)
		run.same.markBlockSeen()
		return run, &longOutputPlan{}, request
	}
	if run, plan, request := base(); !tailHoldWanted(run, plan, request, nil, 1, 0, false, false) {
		t.Fatal("出现过阶梯判定之后的第 2 轮应扣")
	}
	for name, change := range map[string]func(*rescueRun, *longOutputPlan, *GenerateRequest) (round, start int, official, wrap bool){
		"阶梯关闭": func(run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) (int, int, bool, bool) {
			run.ladderOn = false
			return 1, 0, false, false
		},
		"救援轮数为 0": func(run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) (int, int, bool, bool) {
			run.maxRounds = 0
			return 1, 0, false, false
		},
		"没有阶梯判定": func(run *rescueRun, _ *longOutputPlan, _ *GenerateRequest) (int, int, bool, bool) {
			run.same = NewSameCauseGuard()
			return 1, 0, false, false
		},
		"第 0 轮":    func(*rescueRun, *longOutputPlan, *GenerateRequest) (int, int, bool, bool) { return 0, 0, false, false },
		"换号接手的第一轮": func(*rescueRun, *longOutputPlan, *GenerateRequest) (int, int, bool, bool) { return 3, 3, false, false },
		"官网续写编码":   func(*rescueRun, *longOutputPlan, *GenerateRequest) (int, int, bool, bool) { return 1, 0, true, false },
		"结构化输出": func(_ *rescueRun, plan *longOutputPlan, _ *GenerateRequest) (int, int, bool, bool) {
			plan.structured = true
			return 1, 0, false, false
		},
		"带停止序列": func(_ *rescueRun, _ *longOutputPlan, r *GenerateRequest) (int, int, bool, bool) {
			r.Config.StopSequences = []string{"@@"}
			return 1, 0, false, false
		},
		"包裹激活轮": func(*rescueRun, *longOutputPlan, *GenerateRequest) (int, int, bool, bool) { return 1, 0, false, true },
	} {
		run, plan, request := base()
		round, start, official, wrap := change(run, plan, &request)
		if tailHoldWanted(run, plan, request, nil, round, start, official, wrap) {
			t.Fatalf("%s 时不应扣", name)
		}
	}
	if run, plan, request := base(); tailHoldWanted(run, plan, request, &longOutputRounds{stopSequences: true}, 1, 0, false, false) {
		t.Fatal("停止序列在本地匹配（Playground）时不应扣")
	}
	streams := []string{ladderRound("S1。", ladderBlocked), ladderRound("X。Y前", ladderBlocked), ladderRound("完。", ladderDone), "不应再发"}
	stop := rescueRequest(model.ID)
	stop.Config.StopSequences = []string{"@@"}
	for name, request := range map[string]GenerateRequest{"带停止序列": stop, "BlockLegacy": func() GenerateRequest {
		request := rescueRequest(model.ID)
		request.AntiTruncation = ladderLegacy()
		return request
	}()} {
		if observation := sameAsUnheld(t, model, defaults, streams, request); strings.Contains(observation.result().Recovery, "rollback") ||
			!strings.Contains(summarizeLong(observation.events).text, "Y前") {
			t.Fatalf("%s：结果 %+v", name, observation.result())
		}
	}
	// 包裹激活轮：回执续接的一轮写出 “X。Y前” 之后被拦截，照常交出（被拦的那段 final 本来就整段到不了）
	wrapModel, wrapDefaults := wrapModel()
	observation := sameAsUnheld(t, wrapModel, wrapDefaults, []string{
		longStream(wrapFinalFrame("第一段。", true), ladderBlocked), longStream(wrapFinalFrame("X。Y前", true), ladderBlocked),
		longStream(wrapFinalFrame("完。", false), wrapStop), "不应再发",
	}, wrapRequest(wrapModel.ID))
	if strings.Contains(observation.result().Recovery, "rollback") || !strings.Contains(summarizeLong(observation.events).text, "X。Y前") {
		t.Fatalf("包裹激活轮：正文 %q，结果 %+v", summarizeLong(observation.events).text, observation.result())
	}
}

// TestTailHoldResumedFirstRound 换号接手之后的第一轮不扣（这个 Generate 的第一轮），之后各轮照常扣：同因护栏是请求级的，出现过阶梯判定的记录随续写
// 状态带过去
func TestTailHoldResumedFirstRound(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		ladderRound("S1。", ladderBlocked), regenStream(resumeQuotaTrailer, longTextFrame("X。", false)),
		ladderRound("Y。Z前", ladderBlocked), ladderRound("W。V前", ladderBlocked), ladderRound("完。", ladderDone),
	}}
	client := resumeClient(t, upstream, model, defaults)
	request := resumeRequest(model.ID)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	resumable := resumableFrom(t, events)
	if !resumable.State.run.same.blockSeenBefore() {
		t.Fatal("续写状态应带着出现过阶梯判定的记录")
	}
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, resumable.State)
	if summary := summarizeLong(events); summary.text != "S1。X。Y。Z前W。完。" || len(calls) != 5 {
		t.Fatalf("调用=%d 正文=%q", len(calls), summary.text)
	}
	if modelTurnText(calls[3].request) != "S1。X。Y。Z前" || modelTurnText(calls[4].request) != "S1。X。Y。Z前W。" ||
		!strings.Contains(rescueResult(progress).Recovery, "rollback") {
		t.Fatalf("模型轮 %q / %q，结果 %+v", modelTurnText(calls[3].request), modelTurnText(calls[4].request), rescueResult(progress))
	}
}

// TestTailHoldClientGone 判定之后放出残句时客户端已断开：放出返回错误、原样交回，不 panic，最终结果照常报告
func TestTailHoldClientGone(t *testing.T) {
	gone := errors.New("客户端已断开")
	probe := newHoldProbe("", "")
	probe.write(t, "A。B")
	probe.fail = gone
	if err := probe.hold.release(probe.pass); !errors.Is(err, gone) || probe.hold.pendingBytes() != 0 {
		t.Fatalf("release = %v，扣住 %d", err, probe.hold.pendingBytes())
	}
	probe = newHoldProbe("", "")
	if err := probe.hold.forward(Event{Kind: EventText, Text: "残句", ThoughtSignature: "sig"}, probe.pass); err != nil {
		t.Fatal(err)
	}
	probe.fail = gone
	if dropped, err := probe.hold.drop(probe.pass); !errors.Is(err, gone) || dropped != len("残句") {
		t.Fatalf("drop = %d, %v", dropped, err)
	}
	// 续写循环：剩余输出额度不足（不按阶梯续写）时放出残句，这时客户端已断开（请求上下文已取消，事件缓冲已满、没有人读）。第 1 轮先写一段超过接缝窗口的
	// 正文（接缝立即放行），之后每段 “A。” 在下一段到来时放出：第 0 轮 1 个事件 + 第 1 轮 7 个事件正好占满 Generate 的事件缓冲（generate.go 的 events，
	// 容量 8），判定钩子里核对缓冲已满再取消，放出残句的发送只能失败
	model, defaults := rescueModel()
	frames := []string{longTextFrame(strings.Repeat("长", seamWindow/3+1)+"。", false)}
	for range 6 {
		frames = append(frames, longTextFrame("A。", false))
	}
	frames = append(frames, longTextFrame("Y前", false), ladderBlocked)
	upstream := &longUpstream{streams: []string{ladderRound("S1。", ladderBlocked), longStream(frames...), "不应再发"}}
	request := rescueRequest(model.ID)
	limit := int64(265)
	request.Config.MaxOutputTokens = &limit
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var progress []ContinuationProgress
	ended := make(chan struct{}, 1)
	ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
		if item.Stage == ContinuationResult {
			select {
			case ended <- struct{}{}:
			default:
			}
		}
	})
	var channel atomic.Value
	full := make(chan bool, 1)
	autoVerdictHook = func(round int, verdict roundVerdict) roundVerdict {
		if round != 1 {
			return verdict
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if events, ok := channel.Load().(<-chan Event); ok && len(events) == cap(events) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		events, _ := channel.Load().(<-chan Event)
		full <- events != nil && len(events) == cap(events)
		cancel()
		return verdict
	}
	t.Cleanup(func() { autoVerdictHook = nil })
	events, err := longClient(t, upstream, model, defaults).Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	channel.Store(events)
	select {
	case ok := <-full:
		if !ok {
			t.Fatal("判定时事件缓冲没有占满（事件个数或缓冲容量变了，调整本测试第 1 轮的段数）")
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("判定钩子没有被调用（事件缓冲提前满了？）")
	}
	// 放出残句的发送失败、报告了最终结果之后才开始读：读得早会腾出缓冲的空位，取消之后的发送两边都就绪，残句有时仍会交出去
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("客户端断开之后没有报告最终结果")
	}
	got := longCollect(t, events)
	mu.Lock()
	defer mu.Unlock()
	// 与其他客户端断开的出口相同：原样交回，最终结果补报一个空结果（不按体面结束报告 partial）
	if text := summarizeLong(got).text; strings.Contains(text, "Y前") || !strings.HasSuffix(text, "A。") || rescueResult(progress).Stage != ContinuationResult ||
		rescueResult(progress).Result != "" {
		t.Fatalf("正文 %q，最终结果 %+v", text, rescueResult(progress))
	}
}

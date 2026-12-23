package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// 抗截断第 2 步（aistudio，docs/anti-truncation.md 第 5 节"第 2 步（aistudio）"与安全必测）的测试：假上游按调用顺序返回预先写好的
// GenerateContent 流，判定表、护栏、救援轮的请求构造与救不回时的结束方式。工具说明、函数声明与 Google 工具的续写、结束标记另有子步

// rescueModel 为单轮上限 8192、不能原生预填充的文本模型（单轮上限远大于救援的剩余额度护栏 1024）
func rescueModel() (Model, GenerationDefaults) {
	model := Model{ID: "rescue-test", Methods: []string{"generateContent"}, InputTokenLimit: 1048576, OutputTokenLimit: 8192, Capabilities: map[string]bool{"chat_model": true}}
	return model, GenerationDefaults{MaxOutputTokens: 8192}
}

// rescueRequest 为"只救援"计划的 long- 请求：总上限 8192（LONG_OUTPUT_MAX_TOKENS）一轮就够，不延长
func rescueRequest(model string) GenerateRequest {
	request := longRequest(model, true)
	request.LongOutputDefaultTokens = 8192
	return request
}

// rescueRun 发送请求，返回原始事件、假上游收到的请求与进度
func rescueRunRequest(t *testing.T, client *Client, upstream *longUpstream, ctx context.Context, request GenerateRequest) ([]Event, []longCall, []ContinuationProgress) {
	t.Helper()
	var mu sync.Mutex
	var progress []ContinuationProgress
	ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
	})
	events, err := client.Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	got := longCollect(t, events)
	mu.Lock()
	defer mu.Unlock()
	return got, upstream.snapshot(), append([]ContinuationProgress(nil), progress...)
}

// rescueFinish 返回最后一个结束事件（没有时为零值）
func rescueFinish(events []Event) Event {
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].Kind == EventFinish {
			return events[index]
		}
	}
	return Event{}
}

// rescueResult 返回抗截断的最终结果进度（没有时为零值）
func rescueResult(progress []ContinuationProgress) ContinuationProgress {
	for _, item := range progress {
		if item.Stage == ContinuationResult {
			return item
		}
	}
	return ContinuationProgress{}
}

// rescueFailed 返回续写失败的进度
func rescueFailed(progress []ContinuationProgress) []ContinuationProgress {
	var failed []ContinuationProgress
	for _, item := range progress {
		if item.Stage == ContinuationFailed {
			failed = append(failed, item)
		}
	}
	return failed
}

// usageTextFrame 为带用量（frame[2]，[输入, 正文, 总量]）的正文帧
func usageTextFrame(text string, input, output int64) string {
	return fmt.Sprintf(`[[[[[%s],"model"]]],null,[%d,%d,%d]]`, longPart(text, false), input, output, input+output)
}

// namedFinishFrame 为结束原因写成名称的完成帧（如 "ESCALATION"）
func namedFinishFrame(name string) string {
	return fmt.Sprintf(`[[[null,%q]],null,[10,5,15]]`, name)
}

// signedThoughtFrame 为带思考签名的思考帧
func signedThoughtFrame(text, signature string) string {
	quoted, _ := json.Marshal(text)
	return `[[[[[[null,` + string(quoted) + strings.Repeat(`,null`, 10) + `,true,null,"` + signature + `"]],"model"]]]]`
}

// eventKinds 返回事件种类序列
func rescueKinds(events []Event) []EventKind {
	kinds := make([]EventKind, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// gateBody 交出 data 之后阻塞，直到被关闭（关闭后返回错误）；drained 在 data 读完时关闭（测试据此在这一轮中途结束它）
type gateBody struct {
	data      *strings.Reader
	drained   chan struct{}
	closed    chan struct{}
	drainOnce sync.Once
	closeOnce sync.Once
}

func newGateBody(data string) *gateBody {
	return &gateBody{data: strings.NewReader(data), drained: make(chan struct{}), closed: make(chan struct{})}
}

func (body *gateBody) Read(buffer []byte) (int, error) {
	if body.data.Len() > 0 {
		return body.data.Read(buffer)
	}
	body.drainOnce.Do(func() { close(body.drained) })
	<-body.closed
	return 0, io.ErrClosedPipe
}

func (body *gateBody) Close() error {
	body.closeOnce.Do(func() { close(body.closed) })
	return nil
}

// TestRescueBreakContinues 第一轮正文后没有完成帧（第 10 行）：第 2 轮请求的 contents 末尾是逐字等于已写正文的模型轮加 ContinuationPrompt 原文；
// 思考降到最低，输出上限 = 总上限 − 已计入的输出；合并后的事件顺序正确，用量与结束事件只出现一次，第 2 轮的思考不输出
func TestRescueBreakContinues(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("想一想", true), longTextFrame("第一段正文，", false)),
		longStream(longTextFrame("第二轮的思考", true), longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 40, 360, 20)),
	}}
	request := rescueRequest(model.ID)
	request.Config.ReasoningEffort = "high"
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 {
		t.Fatalf("调用 %d 次，期望 2", len(calls))
	}
	contents := calls[1].request.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || len(contents[1].Parts) != 1 || contents[1].Parts[0].Text != "第一段正文，" ||
		contents[2].Role != RoleUser || contents[2].Parts[0].Text != markedContinuationPrompt {
		t.Fatalf("第 2 轮历史 = %+v", contents)
	}
	ends := roundEnds(progress)
	if len(ends) != 2 || !ends[0].Next || ends[0].Mode != ContinuationRescueBreak || ends[0].Prefill != ContinuationPrefillPrompt ||
		ends[0].Trigger != "interrupted" || ends[0].RoundFinish != "流中断（流结束前没有完成帧）" {
		t.Fatalf("各轮进度 = %+v", ends)
	}
	config := calls[1].request.Config
	if config.ReasoningEffort != "minimal" || config.MaxOutputTokens == nil || *config.MaxOutputTokens != 8192-ends[0].Output {
		t.Fatalf("第 2 轮设置 = %+v（已输出 %d），期望思考最低、上限为总上限减已输出", config, ends[0].Output)
	}
	if kinds := fmt.Sprint(rescueKinds(events)); kinds != "[reasoning text text usage finish]" {
		t.Fatalf("事件顺序 = %s", kinds)
	}
	summary := summarizeLong(events)
	if summary.text != "第一段正文，接着写完。" || summary.reasoning != "想一想" || len(summary.usages) != 1 || len(summary.finishes) != 1 ||
		summary.finishes[0] != "stop" || rescueFinish(events).ProviderReason != "" {
		t.Fatalf("汇总 = %+v", summary)
	}
	if result := rescueResult(progress); result.Result != "recovered" || result.Recovery != "recovered:interrupted" || result.Rescues != 1 ||
		result.Round != 2 || result.Finish != "stop" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestRescueStreamErrorKinds 读流出错、流尾 500 断点续写；流尾 504 续写 1 轮（recovered:timeout），续写轮再次 504 时体面结束
// （interrupted，同因）；浏览器无回应续写 1 轮，第 2 轮再次无回应时体面结束
func TestRescueStreamErrorKinds(t *testing.T) {
	model, defaults := rescueModel()
	stall := fmt.Errorf("浏览器没有回应: %w", context.DeadlineExceeded)
	stop := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name     string
		streams  []string
		bodies   map[int]io.ReadCloser
		calls    int
		finish   string
		reason   string
		recovery string
		stop     string
	}{
		{
			name: "读流出错", streams: []string{"", stop},
			bodies: map[int]io.ReadCloser{0: &interruptedBody{data: strings.NewReader("[[" + longTextFrame("第一段", false))}},
			calls:  2, finish: "stop", recovery: "recovered:interrupted",
		},
		{
			name: "流尾 500", streams: []string{regenStream(`[13,"internal error"]`, longTextFrame("第一段", false)), stop},
			calls: 2, finish: "stop", recovery: "recovered:interrupted",
		},
		{
			name: "流尾 504", streams: []string{regenStream(`[4,"deadline exceeded"]`, longTextFrame("第一段", false)), stop},
			calls: 2, finish: "stop", recovery: "recovered:timeout",
		},
		{
			name: "流尾 504 两次",
			streams: []string{
				regenStream(`[4,"deadline exceeded"]`, longTextFrame("第一段", false)),
				regenStream(`[4,"deadline exceeded"]`, longTextFrame("第二段", false)), stop,
			},
			calls: 2, finish: "max_tokens", reason: ProviderReasonInterrupted, recovery: "partial:timeout,timeout;same_cause", stop: "流尾 504 已续写过一次",
		},
		{
			name: "浏览器无回应两次", streams: []string{"", ""},
			bodies: map[int]io.ReadCloser{
				0: newOnceErrorBody(stall, "[["+longTextFrame("第一段", false)),
				1: newOnceErrorBody(stall, "[["+longTextFrame(strings.Repeat("第二段", 30), false)),
			},
			calls: 2, finish: "max_tokens", reason: ProviderReasonInterrupted, recovery: "partial:stall,stall;same_cause", stop: "浏览器无回应已续写过一次",
		},
		// 确定性的格式不符（方案 3.4 "不算"）：交出后 JSON 语法错误（帧之间出现非法字符、括号不配对）与字段类型变了都不续写，按 3.16 体面结束
		{
			name: "交出后 JSON 语法错误（非法字符）", streams: []string{"[[" + longTextFrame("第一段", false) + ",@@@]]", stop, stop},
			calls: 1, finish: "max_tokens", reason: ProviderReasonInterrupted, recovery: "partial:interrupted", stop: "协议解析错误（JSON 语法错误）",
		},
		{
			name: "交出后 JSON 语法错误（括号不配对）", streams: []string{"[[" + longTextFrame("第一段", false) + "}]", stop, stop},
			calls: 1, finish: "max_tokens", reason: ProviderReasonInterrupted, recovery: "partial:interrupted", stop: "协议解析错误（JSON 语法错误）",
		},
		{
			name:    "交出后字段类型变了",
			streams: []string{longStream(longTextFrame("第一段", false), `[[[[[[null,{"text":1}]],"model"]]]]`), stop, stop},
			calls:   1, finish: "max_tokens", reason: ProviderReasonInterrupted, recovery: "partial:interrupted", stop: "协议解析错误",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams, bodies: test.bodies}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
			summary, finish := summarizeLong(events), rescueFinish(events)
			if len(calls) != test.calls || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != test.finish ||
				finish.ProviderReason != test.reason || !strings.HasPrefix(summary.text, "第一段") {
				t.Fatalf("调用=%d 汇总=%+v 原因=%q", len(calls), summary, finish.ProviderReason)
			}
			result := rescueResult(progress)
			if result.Recovery != test.recovery || test.stop != "" && result.Stop != test.stop {
				t.Fatalf("结果 = %+v，期望 %s（%s）", result, test.recovery, test.stop)
			}
		})
	}
}

// TestRescueOverloadPolicy 流尾模型过载（码 14）且过载策略不允许同号重发：不续写、体面结束；同样的过载在策略允许时（响应头已提前写出等）
// 照旧同号救援；非过载原因的断流不看这个策略
func TestRescueOverloadPolicy(t *testing.T) {
	model, defaults := rescueModel()
	overload := regenStream(`[14,"This model is currently experiencing high demand."]`, longTextFrame("第一段", false))
	stop := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name   string
		first  string
		allow  bool
		calls  int
		finish string
	}{
		{name: "过载收紧中", first: overload, calls: 1, finish: "max_tokens"},
		{name: "允许同号重发", first: overload, allow: true, calls: 2, finish: "stop"},
		{name: "非过载断流", first: longStream(longTextFrame("第一段", false)), calls: 2, finish: "stop"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, stop}}
			ctx := ContextWithOverloadPolicy(context.Background(), &fakeOverloadPolicy{allow: test.allow})
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
			if summary := summarizeLong(events); len(calls) != test.calls || len(summary.finishes) != 1 || summary.finishes[0] != test.finish {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			if test.calls == 1 && rescueResult(progress).Stop != "过载收紧中不在同账号重发" {
				t.Fatalf("结果 = %+v", rescueResult(progress))
			}
		})
	}
}

// TestRescueAbnormalFinish other、unspecified、malformed_function_call、unexpected_tool_call 在正文之后出现：异常结束续写（每类每请求 1 轮）；
// 同一类第二次出现不再续写（按 max_tokens 结束，真实原因为原结束原因）；工具类与 other/unspecified 分开计数
func TestRescueAbnormalFinish(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	more := strings.Repeat("新写出的正文", 6)
	for _, test := range []struct {
		name     string
		streams  []string
		calls    int
		finish   string
		reason   string
		recovery string
		stop     string
		// hinted 为系统指令末尾带工具说明（救援轮原文）的各次发送（从 0 计），其余发送的系统指令为空
		hinted []int
	}{
		{name: "other", streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(5, "", 10, 5, 15)), stop},
			calls: 2, finish: "stop", recovery: "recovered:other"},
		{name: "unspecified", streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(0, "", 10, 5, 15)), stop},
			calls: 2, finish: "stop", recovery: "recovered:unspecified"},
		{name: "malformed_function_call", streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(10, "", 10, 5, 15)), stop},
			calls: 2, finish: "stop", recovery: "recovered:malformed;hint", hinted: []int{1}},
		{name: "unexpected_tool_call", streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(12, "", 10, 5, 15)), stop},
			calls: 2, finish: "stop", recovery: "recovered:malformed;hint", hinted: []int{1}},
		{name: "other 两次", streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame(more, false), longFinishFrame(5, "", 10, 5, 15)),
			stop,
		}, calls: 2, finish: "max_tokens", reason: "other", recovery: "partial:other,other;same_cause", stop: "同因重复：other ×2"},
		// 工具类与 other/unspecified 分开计数：先以 other 续写过 1 轮、之后又以工具类原因结束时，工具类还能续写 1 轮（这一轮加工具说明）
		{name: "other 之后工具类", streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(5, "", 10, 5, 15)),
			longStream(longTextFrame(more, false), longFinishFrame(10, "", 10, 5, 15)),
			stop,
		}, calls: 3, finish: "stop", recovery: "recovered:other,malformed;hint", hinted: []int{2}},
		// 工具类原因加了工具说明后再出现一次就停（同因重复），交出已写内容、按"没写完"结束
		{name: "工具类两次", streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(12, "", 10, 5, 15)),
			longStream(longTextFrame(more, false), longFinishFrame(10, "", 10, 5, 15)),
			stop,
		}, calls: 2, finish: "max_tokens", reason: "malformed_function_call", recovery: "partial:malformed,malformed;hint,same_cause",
			stop: "同因重复：malformed_function_call ×2，已加工具说明", hinted: []int{1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
			summary, finish := summarizeLong(events), rescueFinish(events)
			if len(calls) != test.calls || len(summary.finishes) != 1 || summary.finishes[0] != test.finish || finish.ProviderReason != test.reason {
				t.Fatalf("调用=%d 汇总=%+v 原因=%q", len(calls), summary, finish.ProviderReason)
			}
			if result := rescueResult(progress); result.Recovery != test.recovery || result.Stop != test.stop {
				t.Fatalf("结果 = %+v，期望 %s（%s）", result, test.recovery, test.stop)
			}
			for index, call := range calls {
				// 工具类原因的续写轮系统指令末尾带工具说明原文（只在线格式里，不改请求的 System，接在结束标记规则之后）；其余各轮只有结束标记规则
				want := markerSystem
				if slices.Contains(test.hinted, index) {
					want = hintedSystem(toolUnavailableHint)
				}
				system := "<nil>"
				if len(call.body) > 5 {
					system = fmt.Sprint(call.body[5])
				}
				if system != want || call.request.System != "" {
					t.Fatalf("第 %d 次发送的系统指令 = %s，期望 %s", index+1, system, want)
				}
			}
		})
	}
}

// TestRescueThoughtOnlyResend 思考耗尽（D=是，第 3 行）：分别以 max_tokens、stop、unspecified 结束且只有思考 → 确实发出重发（剩余额度不足 1024
// 也发），请求里不带模型轮与提示、思考降到最低、输出上限等于第一轮上限；合并用量 = 第一轮思考 + 第二轮输出；重发后仍只有思考 → 不再重发
func TestRescueThoughtOnlyResend(t *testing.T) {
	model, defaults := rescueModel()
	limit := int64(500)
	for _, code := range []int{2, 1, 0} {
		t.Run(decodeFinishReason(int64(code)), func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(longTextFrame("想了很久", true), longFinishFrame(code, "", 10, 0, 410, 400)),
				longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 30, 50, 10)),
			}}
			request := longRequest(model.ID, true)
			request.LongOutputDefaultTokens = limit
			request.Config.ReasoningEffort = "high"
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			if len(calls) != 2 {
				t.Fatalf("调用 %d 次，期望发出思考耗尽重发", len(calls))
			}
			second := calls[1].request
			if !reflect.DeepEqual(second.Contents, request.Contents) || second.Config.ReasoningEffort != "minimal" ||
				second.Config.MaxOutputTokens == nil || *second.Config.MaxOutputTokens != limit {
				t.Fatalf("重发请求 = %+v / %+v", second.Contents, second.Config)
			}
			summary := summarizeLong(events)
			if summary.text != "正文" || summary.reasoning != "想了很久" || len(summary.usages) != 1 ||
				summary.usages[0].ReasoningTokens != 410 || summary.usages[0].OutputTokens != 30 || summary.finishes[0] != "stop" {
				t.Fatalf("汇总 = %+v", summary)
			}
			if ends := roundEnds(progress); len(ends) != 2 || ends[0].Mode != ContinuationRescueThought || ends[0].Prefill != ContinuationPrefillPlain {
				t.Fatalf("各轮进度 = %+v", ends)
			}
		})
	}
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("想了很久", true), longFinishFrame(2, "", 10, 0, 410, 400)),
		longStream(longTextFrame("还在想", true), longFinishFrame(2, "", 10, 0, 510, 500)),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = limit
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if finish := rescueFinish(events); len(calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
		t.Fatalf("重发后仍只有思考：调用=%d 结束=%+v", len(calls), finish)
	}
	if result := rescueResult(progress); result.Stop != "思考耗尽重发已用过一次" || result.Recovery != "partial:thought_only,thought_only;same_cause" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestRescueThoughtOnlyRegenerate 思考耗尽（D=否，隐藏思维链，第 4 行）：走 Generate 的重新生成，原因"只有思考"，思考降到最低（不要求随机后缀），
// 首事件计时重新起算，占每请求 2 次的预算；带签名的思考以独立签名事件交出后只有思考 → D=是，在续写循环里重发（第 3 行，不占重新生成次数）
func TestRescueThoughtOnlyRegenerate(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("想了很久", true), longFinishFrame(2, "", 10, 0, 410, 400)),
		longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	notes := &noteRecorder{}
	clock := &fakeFirstEventClock{window: time.Minute, restartOK: true}
	ctx, budget := regenerationTestBudget(ContextWithFirstEventClock(notes.context(context.Background()), clock))
	request := rescueRequest(model.ID)
	request.Config.HideThinking = true
	request.Config.ReasoningEffort = "high"
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	if summary := summarizeLong(events); len(calls) != 2 || summary.text != "正文" || summary.finishes[0] != "stop" || budget.Used() != 1 {
		t.Fatalf("调用=%d 汇总=%+v 重新生成=%d", len(calls), summary, budget.Used())
	}
	if calls[1].request.Config.ReasoningEffort != "minimal" || clock.restarts.Load() == 0 {
		t.Fatalf("重新生成应把思考降到最低并重新起算首事件计时: %+v，起算 %d 次", calls[1].request.Config, clock.restarts.Load())
	}
	if notes.count("结束原因=只有思考（max_tokens，正文为空）") != 1 || notes.count("输入=思考降到最低") != 1 {
		t.Fatalf("请求说明 = %v", notes.notes)
	}

	upstream = &longUpstream{streams: []string{
		longStream(signedThoughtFrame("想了很久", "sig-1"), longFinishFrame(2, "", 10, 0, 410, 400)),
		longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	ctx, budget = regenerationTestBudget(context.Background())
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	if summary := summarizeLong(events); len(calls) != 2 || summary.text != "正文" || budget.Used() != 0 ||
		rescueResult(progress).Recovery != "recovered:thought_only" {
		t.Fatalf("带签名的隐藏思考：调用=%d 汇总=%+v 重新生成=%d 结果=%+v", len(calls), summary, budget.Used(), rescueResult(progress))
	}
}

// TestRescueAfterThoughtsOnly 只交出了思考（S=0、D=是）后各类中断：断流按原思考配置重发 1 次（不降思考）；浏览器无回应、空闲期限到期、
// malformed_response 都改为不带模型轮的重发（后两种之外按断流类保留思考）。请求的 contents 里没有空正文的模型轮、编码不报错
func TestRescueAfterThoughtsOnly(t *testing.T) {
	model, defaults := rescueModel()
	thought := longTextFrame("想一想", true)
	stop := longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))
	stall := fmt.Errorf("浏览器没有回应: %w", context.DeadlineExceeded)
	for _, test := range []struct {
		name     string
		streams  []string
		bodies   map[int]io.ReadCloser
		idle     bool
		thinking string
	}{
		{name: "断流", streams: []string{longStream(thought), stop}, thinking: "high"},
		{name: "浏览器无回应", streams: []string{"", stop}, bodies: map[int]io.ReadCloser{0: newOnceErrorBody(stall, "[["+thought)}, thinking: "high"},
		{name: "空闲期限", streams: []string{"", stop}, idle: true, thinking: "high"},
		{name: "malformed_response", streams: []string{longStream(thought, longFinishFrame(19, "", 10, 0, 20, 10)), stop}, thinking: "minimal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bodies := test.bodies
			var gate *gateBody
			if test.idle {
				gate = newGateBody("[[" + thought)
				bodies = map[int]io.ReadCloser{0: gate}
			}
			upstream := &longUpstream{streams: test.streams, bodies: bodies}
			ctx := context.Background()
			if gate != nil {
				ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
					if item.Stage == ContinuationFirstRound {
						go func() {
							<-gate.drained
							item.Interrupt(&RoundDeadlineError{Stage: RoundDeadlineIdle, Reason: "测试期限"})
						}()
					}
				})
			}
			request := rescueRequest(model.ID)
			request.Config.ReasoningEffort = "high"
			events, err := longClient(t, upstream, model, defaults).Generate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			summary, calls := summarizeLong(longCollect(t, events)), upstream.snapshot()
			if len(calls) != 2 || summary.text != "正文" || summary.reasoning != "想一想" || len(summary.errs) != 0 || summary.finishes[0] != "stop" {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			if second := calls[1].request; !reflect.DeepEqual(second.Contents, request.Contents) || second.Config.ReasoningEffort != test.thinking {
				t.Fatalf("重发请求 = %+v / 思考=%q，期望不带模型轮、思考=%q", second.Contents, second.Config.ReasoningEffort, test.thinking)
			}
		})
	}
	// simulatedRound 收到空的片段（只交出了思考）不追加模型轮（空正文的模型轮编码直接失败）
	plan := &longOutputPlan{roundLimit: 100, total: 1000}
	request := plan.simulatedRound(longRequest("rescue-test", true), nil, 100)
	if len(request.Contents) != 1 {
		t.Fatalf("空正文不应追加模型轮: %+v", request.Contents)
	}
	if _, err := EncodeGenerateContentRequest(request, GenerationDefaults{MaxOutputTokens: 100}, RequestContext{}); err != nil {
		t.Fatalf("编码不应报错: %v", err)
	}
}

// TestRegenerateEmptyReply 交出前空回复（stop 且没有任何 part，第 5 行）：换随机后缀同号重新生成；没有随机后缀时不重新生成（写原因）。
// 空 stop 不是 ABNORMAL_FINISH_ERROR 认的异常结束原因（重新生成用完后仍按空回复返回，不变成 502）
func TestRegenerateEmptyReply(t *testing.T) {
	model, defaults := rescueModel()
	empty := longStream(longFinishFrame(1, "", 10, 0, 10))
	stop := longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))
	notes := &noteRecorder{}
	upstream := &longUpstream{streams: []string{empty, stop}}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(notes.context(context.Background())), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 2 || summary.text != "正文" {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
	if notes.count("同账号重新生成 | 第 1/2 次 | 结束原因=空回复（stop 且没有任何输出） | 本次耗时=") != 1 || notes.count("输入=已换随机后缀") != 1 {
		t.Fatalf("请求说明 = %v", notes.notes)
	}
	notes = &noteRecorder{}
	upstream = &longUpstream{streams: []string{empty, stop}}
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, notes.context(context.Background()), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 1 || summary.finishes[0] != "stop" || notes.count(regenerationNoVariantNote) != 1 {
		t.Fatalf("没有随机后缀：调用=%d 汇总=%+v 说明=%v", len(calls), summary, notes.notes)
	}
	if AbnormalFinishReason("stop") {
		t.Fatal("空 stop 不应算异常结束原因")
	}
}

// TestRescueExtendAndPolicyFrame 写到单轮上限、总上限未到：延长轮，不占救援轮数；本轮最后一个带内容的帧形态异常（策略提示帧嫌疑）时不发延长轮，
// 按 max_tokens + policy_frame 结束；写满总上限如实 max_tokens、不附真实原因
func TestRescueExtendAndPolicyFrame(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	extend := longRequest(model.ID, true)
	extend.LongOutputDefaultTokens = 20000
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 8192, 8202)), stop}}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), extend)
	if summary := summarizeLong(events); len(calls) != 2 || summary.finishes[0] != "stop" {
		t.Fatalf("延长轮：调用=%d 汇总=%+v", len(calls), summary)
	}
	if result := rescueResult(progress); result.Result != "extended" || result.Recovery != "extended:extend" || result.Rescues != 0 {
		t.Fatalf("延长轮不占救援轮数：结果 = %+v", result)
	}
	policy := longStream(shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false),
		longFinishFrame(2, "", 10, 8192, 8202))
	upstream = &longUpstream{streams: []string{policy, stop}}
	events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), extend)
	if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame {
		t.Fatalf("策略提示帧嫌疑：调用=%d 结束=%+v", len(calls), finish)
	}
	if result := rescueResult(progress); result.Recovery != "partial:policy_frame" {
		t.Fatalf("结果 = %+v", result)
	}
	limit := int64(500)
	full := longRequest(model.ID, true)
	full.LongOutputDefaultTokens = limit
	upstream = &longUpstream{streams: []string{longStream(longTextFrame("写满了", false), longFinishFrame(2, "", 10, 500, 510)), stop}}
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), full)
	if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != "" {
		t.Fatalf("写满总上限：调用=%d 结束=%+v", len(calls), finish)
	}
}

// TestRescueLimitThenTrailer 写到上限（完成帧 max_tokens）之后流尾又报错：本来也不再延长时（只救援计划写满、延长计划写满总上限）照上游结束，
// 如实 max_tokens（判定表第 9 行，不附 ProviderReason，不记救援），流尾错误挂在结束事件上（CompletedTrailer，完成帧为 max_tokens）交给
// 生成服务处理账号状态；还要延长时照原来按错误判定（流尾 429 体面结束、不在同一账号发延长轮，流尾 500 断点续写）；策略提示帧嫌疑仍压住
// 第 9 行（max_tokens + policy_frame）
func TestRescueLimitThenTrailer(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 10, 5, 15))
	quota, internal := `[8,"Resource has been exhausted"]`, `[13,"internal error"]`
	extend := longRequest(model.ID, true)
	extend.LongOutputDefaultTokens = 20000
	for _, test := range []struct {
		name     string
		request  GenerateRequest
		streams  []string
		status   int
		calls    int
		text     string
		finish   string
		reason   string
		trailer  bool
		recovery string
	}{
		{name: "只救援计划写满后流尾 429", request: rescueRequest(model.ID), status: http.StatusTooManyRequests,
			streams: []string{regenStream(quota, longTextFrame("写满了预算的正文", false), longFinishFrame(2, "", 10, 8192, 8202)), stop},
			calls:   1, text: "写满了预算的正文", finish: "max_tokens", trailer: true},
		{name: "只救援计划写满后流尾 500", request: rescueRequest(model.ID), status: http.StatusInternalServerError,
			streams: []string{regenStream(internal, longTextFrame("写满了预算的正文", false), longFinishFrame(2, "", 10, 8192, 8202)), stop},
			calls:   1, text: "写满了预算的正文", finish: "max_tokens", trailer: true},
		{name: "延长计划写满总上限后流尾 429", request: extend, status: http.StatusTooManyRequests,
			streams: []string{
				longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 8192, 8202)),
				longStream(longTextFrame("第二段", false), longFinishFrame(2, "", 10, 8192, 8202)),
				regenStream(quota, longTextFrame("第三段", false), longFinishFrame(2, "", 10, 3616, 3626)), stop,
			},
			calls: 3, text: "第一段第二段第三段", finish: "max_tokens", trailer: true, recovery: "extended:extend,extend"},
		{name: "延长计划还要延长时流尾 429", request: extend, status: http.StatusTooManyRequests,
			streams: []string{regenStream(quota, longTextFrame("第一段", false), longFinishFrame(2, "", 10, 8192, 8202)), stop},
			calls:   1, text: "第一段", finish: "max_tokens", reason: ProviderReasonInterrupted, recovery: "partial:4xx"},
		{name: "延长计划还要延长时流尾 500", request: extend, status: http.StatusInternalServerError,
			streams: []string{regenStream(internal, longTextFrame("第一段", false), longFinishFrame(2, "", 10, 8192, 8202)), stop},
			calls:   2, text: "第一段接着写完。", finish: "stop", recovery: "recovered:interrupted"},
		{name: "策略提示帧嫌疑写满后流尾 429", request: rescueRequest(model.ID), status: http.StatusTooManyRequests,
			streams: []string{regenStream(quota, shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false),
				longFinishFrame(2, "", 10, 8192, 8202)), stop},
			calls: 1, text: "甲乙丙", finish: "max_tokens", reason: ProviderReasonPolicyFrame, recovery: "partial:policy_frame"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), test.request)
			summary, finish := summarizeLong(events), rescueFinish(events)
			if len(calls) != test.calls || summary.text != test.text || len(summary.errs) != 0 || finish.FinishReason != test.finish ||
				finish.ProviderReason != test.reason {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
			}
			var completed *CompletedTrailerError
			var rpcError *RPCError
			if test.trailer != errors.As(finish.CompletedTrailer, &completed) ||
				test.trailer && (completed.Finish != "max_tokens" || !errors.As(completed, &rpcError) || rpcError.StatusCode != test.status ||
					finish.ContinuationErr != nil || len(rescueFailed(progress)) != 0) {
				t.Fatalf("结束事件 = %+v，失败进度 = %+v", finish, rescueFailed(progress))
			}
			if result := rescueResult(progress); result.Recovery != test.recovery {
				t.Fatalf("结果 = %+v，期望 %q", result, test.recovery)
			}
		})
	}
	// 官网续写：22 之后流尾 429，累计输出已达总上限（本来也不再发 22 号延长轮）时同样照上游按 max_tokens 结束，不论带不带续写 token；还要延长时
	// 体面结束见 TestContinuationTrailerError，没有续写 token 而还要延长（改用模拟续写）时见 TestTokenLost
	argon, argonDefaults := longArgonModel()
	for name, frame := range map[string]string{
		"累计输出已达总上限":            longFinishFrame(22, "tok-1", 10, 1048576, 1048586),
		"累计输出已达总上限、没有续写 token": longFinishFrame(22, "", 10, 1048576, 1048586),
	} {
		upstream := &longUpstream{streams: []string{regenStream(quota, longTextFrame("第一轮", false), frame), stop}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, argon, argonDefaults), upstream, context.Background(), longRequest(argon.ID, true))
		finish := rescueFinish(events)
		var completed *CompletedTrailerError
		if len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != "" || !errors.As(finish.CompletedTrailer, &completed) ||
			completed.Finish != "max_tokens" || len(rescueFailed(progress)) != 0 || rescueResult(progress).Recovery != "" {
			t.Fatalf("官网续写%s：调用=%d 结束=%+v 结果=%+v", name, len(calls), finish, rescueResult(progress))
		}
	}
	// 还没有可见正文（只交出了思考）就写到上限、之后流尾 429：回答谈不上写满，照原来按错误体面结束（随失败进度写冷却），不挂 CompletedTrailer
	upstream := &longUpstream{streams: []string{regenStream(quota, longTextFrame("只有思考", true), longFinishFrame(2, "", 10, 100, 110)), stop}}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, argon, argonDefaults), upstream, context.Background(), longRequest(argon.ID, true))
	if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
		finish.CompletedTrailer != nil || len(rescueFailed(progress)) != 1 {
		t.Fatalf("只有思考写到上限后流尾 429：调用=%d 结束=%+v 失败进度=%+v", len(calls), finish, rescueFailed(progress))
	}
	// 必须调用工具、事件扣住（D=否）时写满上限后流尾 429：照原来把 429 原样交回（交给 app 层换号），不按照上游结束、不在同一账号上按工具约束重来
	model.Capabilities["function_declarations"] = true
	request := rescueRequest(model.ID)
	request.Tools = guardTools("required", "", false)
	request, contract, err := prepareToolRequest(request)
	if err != nil || contract == nil {
		t.Fatalf("prepareToolRequest: %v", err)
	}
	called := longStream(longToolFrame(guardFunction), longFinishFrame(1, "", 10, 5, 15))
	upstream = &longUpstream{streams: []string{regenStream(quota, longTextFrame("扣住的正文", false), longFinishFrame(2, "", 10, 8192, 8202)), called, called}}
	ctx, budget := regenerationTestBudget(context.Background())
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	summary := summarizeLong(events)
	var rpcError *RPCError
	if len(calls) != 1 || budget.Used() != 0 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("扣住时写满后流尾 429：调用=%d 重新生成=%d 汇总=%+v", len(calls), budget.Used(), summary)
	}
}

// TestRescuePolicyFrameSafety 安全必测第 3 条：策略提示帧嫌疑之后跟完成帧 stop、other、流尾 429、断流，都不续写、不重来、不换号，按
// max_tokens + policy_frame 结束（不受非流式失败开关影响）；还没交出内容（必须调用工具时事件被扣住，D=否）时同样按它结束，不重新生成
func TestRescuePolicyFrameSafety(t *testing.T) {
	// 假上游照原样返回（不补结束标记）：策略提示帧之后跟缺标记的 stop 也不发核对轮（安全必测第 3 条）
	model, defaults := rescueModel()
	frames := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	stop := longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name  string
		first string
	}{
		{name: "stop", first: longStream(append(frames, longFinishFrame(1, "", 10, 5, 15))...)},
		{name: "other", first: longStream(append(frames, longFinishFrame(5, "", 10, 5, 15))...)},
		{name: "流尾 429", first: regenStream(`[8,"Resource has been exhausted"]`, frames...)},
		{name: "断流", first: longStream(frames...)},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, stop}, literal: true}
			request := rescueRequest(model.ID)
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
			events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
			summary, finish := summarizeLong(events), rescueFinish(events)
			if len(calls) != 1 || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame ||
				summary.text != "甲乙丙" {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
			}
		})
	}
	// 必须调用工具：事件扣住到调用出现（D=否），策略提示帧嫌疑之后上游正常结束也不按工具约束重来
	model.Capabilities["function_declarations"] = true
	upstream := &longUpstream{streams: []string{longStream(append(frames, longFinishFrame(1, "", 10, 5, 15))...), stop}, literal: true}
	request := rescueRequest(model.ID)
	request.Tools = guardTools("required", "", false)
	request, contract, err := prepareToolRequest(request)
	if err != nil || contract == nil {
		t.Fatalf("prepareToolRequest: contract=%v err=%v", contract, err)
	}
	ctx, budget := regenerationTestBudget(variantContext(context.Background()))
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 1 || len(summary.errs) != 0 || summary.text != "" || finish.FinishReason != "max_tokens" ||
		finish.ProviderReason != ProviderReasonPolicyFrame || budget.Used() != 0 {
		t.Fatalf("D=否：调用=%d 汇总=%+v 结束=%+v 重新生成=%d", len(calls), summary, finish, budget.Used())
	}
	// D=否 时策略提示帧之后以流尾 429、500 或断流收尾：同样按 policy_frame 结束，错误不交回 Generate 与 app 层（不换号、不报错、不重新生成）
	for name, first := range map[string]string{
		"流尾 429": regenStream(`[8,"Resource has been exhausted"]`, frames...),
		"流尾 500": regenStream(`[13,"internal error"]`, frames...),
		"断流":     longStream(frames...),
	} {
		upstream := &longUpstream{streams: []string{first, stop}, literal: true}
		ctx, budget := regenerationTestBudget(variantContext(context.Background()))
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 1 || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame ||
			budget.Used() != 0 {
			t.Fatalf("D=否 %s：调用=%d 汇总=%+v 结束=%+v 重新生成=%d", name, len(calls), summary, finish, budget.Used())
		}
	}
	// 策略提示帧嫌疑让位于上游拦截类结束原因（第 16 行）：照样断点续写，不变成 max_tokens + policy_frame
	plain := rescueRequest(model.ID)
	for _, test := range []struct {
		name     string
		streams  []string
		reason   string
		recovery string
		ncalls   int
	}{
		{name: "第一轮", streams: []string{longStream(append(slices.Clone(frames), longFinishFrame(3, "", 10, 5, 15))...), stop}, reason: "stop", recovery: "recovered:safety", ncalls: 2},
		{name: "救援轮", streams: []string{
			longStream(longTextFrame("第一段", false)), longStream(append(slices.Clone(frames), longFinishFrame(8, "", 10, 5, 15))...), stop,
		}, reason: "stop", recovery: "recovered:interrupted,prohibited_content", ncalls: 3},
	} {
		upstream := &longUpstream{streams: test.streams}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), plain)
		finish, result := rescueFinish(events), rescueResult(progress)
		if len(calls) != test.ncalls || finish.FinishReason != test.reason || finish.ProviderReason != "" || result.Recovery != test.recovery || strings.Contains(result.Recovery, "policy_frame") {
			t.Fatalf("%s 拦截：调用=%d 结束=%+v 结果=%+v", test.name, len(calls), finish, result)
		}
	}
}

// TestRescueTrailingCallAfterRescue 救援轮交出函数调用之后断流：体面结束（max_tokens + interrupted）被 Generate 改按 stop 结束时，真实原因
// （ProviderReason）一并清掉，不出现"stop 加 provider_finish_reason"这种自相矛盾的结束；错误挂在 TrailingError 上
func TestRescueTrailingCallAfterRescue(t *testing.T) {
	model, defaults := rescueModel()
	model.Capabilities["function_declarations"] = true
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("先查一下资料。", false)),
		longStream(longToolFrame("Kei_Search")),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := rescueRequest(model.ID)
	request.Tools = guardTools("auto", "", false)
	request, _, err := prepareToolRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 2 || summary.tools != 1 || finish.FinishReason != "stop" || finish.ProviderReason != "" || finish.TrailingError == nil {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
}

// TestRescueMalformedAcrossAttempts 本请求交出前已因 MALFORMED_RESPONSE 重新生成过（换号之前的那次尝试）：换号后的尝试交出后再出现时
// 视为"再次出现"，不续写（判定表第 7a 行按请求算，记在请求级的同因护栏上；生成服务照生产的接法同时挂重新生成次数与同因护栏）
func TestRescueMalformedAcrossAttempts(t *testing.T) {
	model, defaults := rescueModel()
	malformed := longFinishFrame(19, "", 10, 5, 15)
	upstream := &longUpstream{streams: []string{
		// 第一次尝试：交出前 MALFORMED_RESPONSE，同账号重新生成；重新生成的那次以流尾 429 结束（交出前，原样交给 app 层换号）
		longStream(malformed), regenStream(`[8,"Resource has been exhausted"]`),
		// 换号后的尝试：交出正文之后 MALFORMED_RESPONSE
		longStream(longTextFrame("第一段正文", false), malformed),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	client := longClient(t, upstream, model, defaults)
	ctx, budget := regenerationTestBudget(ContextWithSameCauseGuard(variantContext(context.Background()), NewSameCauseGuard()))
	events, calls, _ := rescueRunRequest(t, client, upstream, ctx, rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 2 || len(summary.errs) != 1 || budget.Used() != 1 {
		t.Fatalf("第一次尝试：调用=%d 汇总=%+v 重新生成=%d", len(calls), summary, budget.Used())
	}
	events, calls, progress := rescueRunRequest(t, client, upstream, ctx, rescueRequest(model.ID))
	finish := rescueFinish(events)
	if len(calls) != 3 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("换号后的尝试：调用=%d 结束=%+v", len(calls), finish)
	}
	if result := rescueResult(progress); result.Stop != "malformed_response 已续写过一次" || result.Rescues != 0 {
		t.Fatalf("换号后的尝试：结果 = %+v", result)
	}
}

// TestRescueFinalReportClearsRound 每个出口都报告一次最终结果：第一轮命中停止序列、第一轮还没交出内容就以错误交回 Generate 时同样在最后
// 报告一个（空的）ContinuationResult，生成服务据此清除第一轮登记的结束函数
func TestRescueFinalReportClearsRound(t *testing.T) {
	model, defaults := rescueModel()
	stopSequence := rescueRequest(model.ID)
	stopSequence.Config.StopSequences = []string{"结束吧"}
	for _, test := range []struct {
		name    string
		stream  string
		request GenerateRequest
	}{
		{name: "命中停止序列", stream: longStream(longTextFrame("前文结束吧后文", false), longFinishFrame(1, "", 10, 5, 15)), request: stopSequence},
		{name: "交出前流尾 429", stream: regenStream(`[8,"Resource has been exhausted"]`), request: rescueRequest(model.ID)},
	} {
		upstream := &longUpstream{streams: []string{test.stream}}
		_, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), test.request)
		if len(calls) != 1 || len(progress) < 2 || progress[0].Stage != ContinuationFirstRound || progress[len(progress)-1].Stage != ContinuationResult {
			t.Fatalf("%s：调用=%d 进度=%+v，期望最后报告最终结果", test.name, len(calls), progress)
		}
	}
}

// TestRescueFirstRoundRequestUnchanged 第一层不改请求：只救援的计划（总上限一轮就够、LONG_OUTPUT_MAX_TOKENS=0）与结构化输出的只体面结束计划，第一轮
// 编码出的请求体与最大输出相同的普通请求逐字节相同
func TestRescueFirstRoundRequestUnchanged(t *testing.T) {
	model, defaults := rescueModel()
	limit := int64(4096)
	for name, change := range map[string]func(*GenerateRequest){
		"总上限小于单轮上限": func(request *GenerateRequest) {
			request.Config.MaxOutputTokens, request.LongOutputDefaultTokens = &limit, limit
		},
		"总上限等于单轮上限":                func(request *GenerateRequest) { request.LongOutputDefaultTokens = 8192 },
		"LONG_OUTPUT_MAX_TOKENS=0": func(request *GenerateRequest) {},
		"结构化输出": func(request *GenerateRequest) {
			request.Config.ResponseMIMEType = "application/json"
		},
	} {
		var bodies [2][]any
		for index, long := range []bool{false, true} {
			upstream := &longUpstream{streams: []string{longStream(longTextFrame("一", false), longFinishFrame(1, "", 10, 5, 15))}}
			request := longRequest(model.ID, long)
			change(&request)
			_, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			if len(calls) != 1 {
				t.Fatalf("%s long=%v: 调用 %d 次", name, long, len(calls))
			}
			bodies[index] = calls[0].body
		}
		// 结束标记注入另测（end_marker_test.go）：除系统指令里的标记规则外逐字节相同；结构化输出不加标记
		stripped, marked := stripMarkerSystem(bodies[1])
		if left, right := fmt.Sprint(bodies[0]), fmt.Sprint(stripped); left != right || marked != (name != "结构化输出") {
			t.Fatalf("%s: 第一轮请求体应与普通请求逐字节相同（标记规则=%v）:\n%s\n%s", name, marked, left, right)
		}
	}
}

// TestRescueGuards 护栏：连续断流到第 5 轮救援之后体面结束；救援轮只吐出空白 → 无进展；救援轮新增不到 64 字节又以同一原因结束 → 停；
// 剩余额度不足 256 → 停；第 2 轮先重写回复开头（超过 64 字节）、后面又写得不一样 → 从头重写并放弃（这一轮丢弃）；第 2 轮一字不差地
// 重写全部已写正文再接着写 → 按末尾重叠去重后救回（接缝规则 1 先于规则 4）
func TestRescueGuards(t *testing.T) {
	model, defaults := rescueModel()
	segment := func(index int) string { return strings.Repeat(fmt.Sprintf("第%d段正文", index), 6) }
	// written 为不循环的已写正文（超过 64 字节）
	written := "今天上午我们先去了城东的图书馆，借了三本关于古代建筑的书，然后在附近的小店吃了午饭。"
	t.Run("救援轮数用完", func(t *testing.T) {
		var streams []string
		for index := range 6 {
			if index%2 == 0 {
				streams = append(streams, longStream(longTextFrame(segment(index), false)))
			} else {
				streams = append(streams, regenStream(`[13,"internal error"]`, longTextFrame(segment(index), false)))
			}
		}
		streams = append(streams, longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)))
		upstream := &longUpstream{streams: streams}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 6 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
			!strings.HasSuffix(summary.text, segment(5)) {
			t.Fatalf("调用=%d 结束=%+v 正文=%q", len(calls), finish, summary.text)
		}
		if result := rescueResult(progress); result.Stop != "救援轮数已用完（5）" || result.Rescues != 5 || result.Result != "partial" {
			t.Fatalf("结果 = %+v", result)
		}
	})
	for _, test := range []struct {
		name    string
		limit   int64
		streams []string
		calls   int
		text    string
		stop    string
	}{
		{name: "无进展", streams: []string{
			longStream(longTextFrame(segment(1), false)), longStream(longTextFrame("\n\n", false)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}, calls: 2, text: segment(1) + "\n\n", stop: "无进展（救援轮没有新的正文）"},
		// 两次断流的类别不同（同一类连续 2 次另按同因护栏停，见 TestRescueSameCause），触发码同为 interrupted
		{name: "同一位置反复断", streams: []string{
			longStream(longTextFrame(segment(1), false)), regenStream(`[13,"internal error"]`, longTextFrame("短", false)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}, calls: 2, text: segment(1) + "短", stop: "同一位置反复断（救援轮新增 3 字节又以同一原因结束）"},
		{name: "剩余额度不足", limit: 1500, streams: []string{
			longStream(usageTextFrame(segment(1), 10, 1300)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}, calls: 1, text: segment(1), stop: "剩余输出额度不足 256"},
		{name: "从头重写", streams: []string{
			longStream(longTextFrame(written, false)),
			longStream(longTextFrame(written[:66]+"后面写得不一样了。", false), longFinishFrame(1, "", 10, 5, 15)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}, calls: 2, text: written, stop: "续写轮从头重写，已放弃"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			request := rescueRequest(model.ID)
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(events), rescueFinish(events)
			if len(calls) != test.calls || summary.text != test.text || finish.FinishReason != "max_tokens" || finish.ProviderReason == "" {
				t.Fatalf("调用=%d 正文=%q 结束=%+v", len(calls), summary.text, finish)
			}
			if result := rescueResult(progress); result.Stop != test.stop {
				t.Fatalf("结果 = %+v，期望停止原因 %q", result, test.stop)
			}
		})
	}
	t.Run("一字不差重写全部已写正文", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame(written, false)),
			longStream(longTextFrame(written+"下午又去了博物馆。", false), longFinishFrame(1, "", 10, 5, 15)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 2 || summary.text != written+"下午又去了博物馆。" || finish.FinishReason != "stop" || finish.ProviderReason != "" {
			t.Fatalf("调用=%d 正文=%q 结束=%+v", len(calls), summary.text, finish)
		}
		if result := rescueResult(progress); result.Result != "recovered" || result.Recovery != "recovered:interrupted" {
			t.Fatalf("结果 = %+v", result)
		}
	})
	// 非流式请求生成很久（超过 v1 的 100 秒）照样救援：v1 的非流式救援时间上限已删（第 11 条）
	synctest.Test(t, func(t *testing.T) {
		var sends int
		upstream := &longUpstream{
			streams: []string{
				longStream(longTextFrame(segment(1), false)),
				longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15)),
			},
			send: func(context.Context) {
				sends++
				if sends == 1 {
					time.Sleep(101 * time.Second)
				}
			},
		}
		request := rescueRequest(model.ID)
		request.Stream = false
		stream, err := longClient(t, upstream, model, defaults).Generate(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		// 假时钟下不用 longCollect（它的 10 秒超时会先于上游的 101 秒到时）
		var events []Event
		for event := range stream {
			events = append(events, event)
		}
		if summary, calls := summarizeLong(events), upstream.snapshot(); len(calls) != 2 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
			t.Fatalf("非流式超过 100 秒：调用=%d 汇总=%+v", len(calls), summary)
		}
	})
}

// TestRescueRoundDeadlines 本服务的期限：空闲期限到期（第一轮与救援轮各一次）→ 断点续写；总时长到期（第一轮与救援轮各一次）→ 体面结束、保留内容。
// 两者只按 RoundDeadlineError 的 Stage 区分（说明文字相同）
func TestRescueRoundDeadlines(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name     string
		round    int
		stage    RoundDeadlineStage
		calls    int
		finish   string
		recovery string
	}{
		{name: "第一轮空闲期限", round: 0, stage: RoundDeadlineIdle, calls: 2, finish: "stop", recovery: "recovered:idle"},
		{name: "第一轮总时长", round: 0, stage: RoundDeadlineTotal, calls: 1, finish: "max_tokens", recovery: "partial:deadline"},
		{name: "救援轮空闲期限", round: 1, stage: RoundDeadlineIdle, calls: 3, finish: "stop", recovery: "recovered:interrupted,idle"},
		{name: "救援轮总时长", round: 1, stage: RoundDeadlineCeiling, calls: 2, finish: "max_tokens", recovery: "partial:interrupted,deadline"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gate := newGateBody("[[" + longTextFrame(strings.Repeat("被结束的这一轮", 4), false))
			streams := []string{longStream(longTextFrame("第一段", false)), "", stop}
			bodies := map[int]io.ReadCloser{test.round: gate}
			if test.round == 0 {
				streams = []string{"", stop}
			}
			upstream := &longUpstream{streams: streams, bodies: bodies}
			var progress []ContinuationProgress
			var mu sync.Mutex
			ctx := ContextWithContinuationObserver(context.Background(), func(item ContinuationProgress) {
				mu.Lock()
				progress = append(progress, item)
				mu.Unlock()
				if item.Stage == ContinuationFirstRound && test.round == 0 || item.Stage == ContinuationRoundEnd && item.Next && item.Round == test.round {
					interrupt := item.Interrupt
					go func() {
						<-gate.drained
						interrupt(&RoundDeadlineError{Stage: test.stage, Reason: "测试期限"})
					}()
				}
			})
			events, err := longClient(t, upstream, model, defaults).Generate(ctx, rescueRequest(model.ID))
			if err != nil {
				t.Fatal(err)
			}
			got := longCollect(t, events)
			summary, calls := summarizeLong(got), upstream.snapshot()
			if len(calls) != test.calls || len(summary.errs) != 0 || summary.finishes[0] != test.finish || !strings.Contains(summary.text, "被结束的这一轮") {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			mu.Lock()
			defer mu.Unlock()
			if result := rescueResult(progress); result.Recovery != test.recovery {
				t.Fatalf("结果 = %+v，期望 %s", result, test.recovery)
			}
			if test.finish == "max_tokens" {
				var interrupted *ContinuationInterruptedError
				if failed := rescueFailed(progress); len(failed) != 1 || !errors.As(failed[0].Err, &interrupted) ||
					!strings.Contains(failed[0].Stop, "被本服务结束（测试期限）") {
					t.Fatalf("失败进度 = %+v", failed)
				}
			}
		})
	}
	// 第一轮被本服务结束而还没交出内容（D=否）：不重新生成，按原期限规则结束
	interrupted := &ContinuationInterruptedError{Cause: &RoundDeadlineError{Stage: RoundDeadlineTotal}}
	if reason, _ := regenerationReason(interrupted, io.ErrClosedPipe, nil, regenerationScope{antiTruncation: true}); reason != "" {
		t.Fatalf("被本服务结束的第一轮不应重新生成，得到 %q", reason)
	}
	if !continuableRoundError(&ContinuationInterruptedError{Cause: &RoundDeadlineError{Stage: RoundDeadlineQuiet}}) ||
		continuableRoundError(&ContinuationInterruptedError{Cause: &RoundDeadlineError{Stage: RoundDeadlineCeiling}}) {
		t.Fatal("静默可续写、绝对总时长上限不可续写")
	}
}

// TestRescueLeaseMarking 只有救援的请求不标记租约为 long-（救援轮的预占不标记，排空超时不变）；延长轮的预占照常标记
func TestRescueLeaseMarking(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		name    string
		request func() GenerateRequest
		first   string
		marked  bool
	}{
		{name: "救援轮", request: func() GenerateRequest { return rescueRequest(model.ID) }, first: longStream(longTextFrame("第一段", false))},
		{name: "延长轮", request: func() GenerateRequest {
			request := longRequest(model.ID, true)
			request.LongOutputDefaultTokens = 20000
			return request
		}, first: longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 8192, 8202)), marked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := newRateTestPool(t, time.Minute, 0, 2, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
			lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
			defer func() { _ = lease.Release() }()
			var active []bool
			upstream := &longUpstream{
				streams: []string{test.first, longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))},
				send:    func(context.Context) { active = append(active, pool.LongOutputActive(longTestAccount)) },
			}
			_, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ContextWithAccountLease(context.Background(), lease), test.request())
			if len(calls) != 2 || len(active) != 2 || active[0] || active[1] != test.marked {
				t.Fatalf("调用=%d 各次发送时的标记=%v，期望第二轮 %v", len(calls), active, test.marked)
			}
		})
	}
}

// TestRescueClientErrors 4xx（第 7 步之前不换号）：流尾 429、401、403、400 都体面结束，失败进度带原错误（生成服务据此写冷却、复核登录）
func TestRescueClientErrors(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		trailer string
		status  int
	}{
		{`[8,"Resource has been exhausted"]`, http.StatusTooManyRequests},
		{`[16,"Request had invalid authentication credentials"]`, http.StatusUnauthorized},
		{`[7,"The caller does not have permission"]`, http.StatusForbidden},
		{`[3,"Request contains an invalid argument"]`, http.StatusBadRequest},
	} {
		upstream := &longUpstream{streams: []string{
			regenStream(test.trailer, longTextFrame("第一段", false)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		finish := rescueFinish(events)
		var rpcError *RPCError
		failed := rescueFailed(progress)
		if len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
			len(failed) != 1 || !errors.As(failed[0].Err, &rpcError) || rpcError.StatusCode != test.status || failed[0].LogOnly {
			t.Fatalf("HTTP %d：调用=%d 结束=%+v 失败=%+v", test.status, len(calls), finish, failed)
		}
		if result := rescueResult(progress); result.Recovery != "partial:4xx" {
			t.Fatalf("HTTP %d：结果 = %+v", test.status, result)
		}
	}
}

// TestCompletedTrailer 完成帧 stop 之后流尾 500（第 15 行）：抗截断范围内按正常完成，CompletedTrailerError 非空，不发下一轮；范围外照旧报错
func TestCompletedTrailer(t *testing.T) {
	model, defaults := rescueModel()
	stream := regenStream(`[13,"internal error"]`, longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15))
	upstream := &longUpstream{streams: []string{stream, stream}}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	finish := rescueFinish(events)
	var completed *CompletedTrailerError
	var rpcError *RPCError
	if summary := summarizeLong(events); len(calls) != 1 || len(summary.errs) != 0 || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
		!errors.As(finish.CompletedTrailer, &completed) || !errors.As(finish.CompletedTrailer, &rpcError) || rpcError.StatusCode != http.StatusInternalServerError {
		t.Fatalf("范围内：调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
	if text := completed.Error(); strings.Contains(text, "函数调用") || !strings.HasPrefix(text, "回答已完整（完成帧 stop），之后流尾报错") {
		t.Fatalf("错误文案 = %q", text)
	}
	upstream = &longUpstream{streams: []string{stream, stream}}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), longRequest(model.ID, false))
	if summary := summarizeLong(events); len(calls) != 1 || len(summary.errs) != 1 || len(summary.finishes) != 0 || len(progress) != 0 {
		t.Fatalf("范围外：调用=%d 汇总=%+v 进度=%v", len(calls), summary, progress)
	}

	quota := `[8,"Resource has been exhausted (e.g. check quota)."]`
	ok := longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15))
	// 空回复（stop、没有任何输出）之后流尾 429：回答谈不上完整，不按第 15 行放宽，429 照原来交出（app 层换号、写冷却），不在同一账号上按
	// 空回复重新生成
	upstream = &longUpstream{streams: []string{regenStream(quota, longFinishFrame(1, "", 10, 0, 10)), ok}}
	ctx, budget := regenerationTestBudget(variantContext(context.Background()))
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 1 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &rpcError) ||
		rpcError.StatusCode != http.StatusTooManyRequests || budget.Used() != 0 {
		t.Fatalf("空回复之后流尾 429：调用=%d 汇总=%+v 重新生成=%d", len(calls), summary, budget.Used())
	}
	// 只有思考（已交出）之后流尾 429：不发思考耗尽重发，按 4xx 体面结束，429 随失败进度交给生成服务写冷却
	upstream = &longUpstream{streams: []string{regenStream(quota, longTextFrame("想了一下", true), longFinishFrame(1, "", 10, 0, 110, 100)), ok}}
	events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
	failed := rescueFailed(progress)
	if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.CompletedTrailer != nil || len(failed) != 1 ||
		!errors.As(failed[0].Err, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("只有思考之后流尾 429：调用=%d 结束=%+v 失败进度=%+v", len(calls), finish, failed)
	}
	// 策略提示帧嫌疑压住第 15 行改按 max_tokens + policy_frame 结束：流尾 429 仍挂在结束事件上（生成服务写冷却，不算资格验证成功）
	policy := regenStream(quota, shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false),
		longFinishFrame(1, "", 10, 5, 15))
	upstream = &longUpstream{streams: []string{policy, ok}, literal: true}
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame ||
		!errors.As(finish.CompletedTrailer, &completed) || !errors.As(finish.CompletedTrailer, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("策略提示帧嫌疑加流尾 429：调用=%d 结束=%+v", len(calls), finish)
	}
	// 完成帧 stop 之后流尾读到一半连接重置（不是上游的流尾状态）：回答已经完整，按读流中断照正常完成（写 WARN），不续写
	notes := &noteRecorder{}
	upstream = &longUpstream{
		streams: []string{"", ok},
		bodies: map[int]io.ReadCloser{0: &interruptedBody{data: strings.NewReader("[[" + longTextFrame("完整的回答。", false) + "," + markerFrame + "," +
			longFinishFrame(1, "", 10, 5, 15) + "],[13")}},
	}
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, notes.context(context.Background()), rescueRequest(model.ID))
	if summary, finish := summarizeLong(events), rescueFinish(events); len(calls) != 1 || summary.text != "完整的回答。" || finish.FinishReason != "stop" ||
		finish.CompletedTrailer != nil || len(summary.errs) != 0 {
		t.Fatalf("stop 之后流尾读到一半重置：调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
	if notes.count(streamBreakNote) != 1 || notes.count("情形=完成帧之后") != 1 {
		t.Fatalf("应写一行读流中断按正常完成的 WARN: %q", notes.notes)
	}
}

// TestRescueRoundEndedAfterFinish 完成帧 stop 已经收到（回答完整）、上游迟迟不收流，本服务的期限（首事件后空闲期限、总时长上限）到期
// 只结束这一轮：按完成帧照上游结束，不发救援轮、不在完整的回答后面多接一段，也不把它标成没写完
func TestRescueRoundEndedAfterFinish(t *testing.T) {
	model, defaults := rescueModel()
	for _, stage := range []RoundDeadlineStage{RoundDeadlineIdle, RoundDeadlineTotal} {
		t.Run(string(stage), func(t *testing.T) {
			gate := newGateBody("[[" + longTextFrame("完整的回答。", false) + "," + markerFrame + "," + longFinishFrame(1, "", 10, 5, 15))
			upstream := &longUpstream{
				streams: []string{"", longStream(longTextFrame("多出来的续写", false), longFinishFrame(1, "", 10, 5, 15))},
				bodies:  map[int]io.ReadCloser{0: gate},
			}
			var mu sync.Mutex
			var progress []ContinuationProgress
			ctx := ContextWithContinuationObserver(context.Background(), func(item ContinuationProgress) {
				mu.Lock()
				progress = append(progress, item)
				mu.Unlock()
				if item.Stage == ContinuationFirstRound {
					interrupt := item.Interrupt
					go func() {
						<-gate.drained
						interrupt(&RoundDeadlineError{Stage: stage, Reason: "测试期限"})
					}()
				}
			})
			events, err := longClient(t, upstream, model, defaults).Generate(ctx, rescueRequest(model.ID))
			if err != nil {
				t.Fatal(err)
			}
			collected := longCollect(t, events)
			summary, finish, calls := summarizeLong(collected), rescueFinish(collected), upstream.snapshot()
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != 1 || summary.text != "完整的回答。" || finish.FinishReason != "stop" || finish.ProviderReason != "" || len(summary.errs) != 0 {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
			}
			if result := rescueResult(progress); result.Result != "" || result.Recovery != "" {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

// TestRescueStructuredOutput 结构化输出建"只体面结束"计划：交出后断流、other 不续写，按 3.16 保留内容、标"没写完"；交出前的重新生成照做
func TestRescueStructuredOutput(t *testing.T) {
	model, defaults := rescueModel()
	structured := func() GenerateRequest {
		request := rescueRequest(model.ID)
		request.Config.ResponseMIMEType = "application/json"
		return request
	}
	for _, first := range []string{
		longStream(longTextFrame(`{"items":["a",`, false)),
		longStream(longTextFrame(`{"items":["a",`, false), longFinishFrame(5, "", 10, 5, 15)),
	} {
		upstream := &longUpstream{streams: []string{first, longStream(longTextFrame(`"b"]}`, false), longFinishFrame(1, "", 10, 5, 15))}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), structured())
		finish := rescueFinish(events)
		if len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason == "" || summarizeLong(events).text != `{"items":["a",` {
			t.Fatalf("调用=%d 结束=%+v", len(calls), finish)
		}
		if result := rescueResult(progress); result.Stop != "结构化输出" || result.Rescues != 0 {
			t.Fatalf("结果 = %+v", result)
		}
	}
	upstream := &longUpstream{streams: []string{
		longStream(longFinishFrame(1, "", 10, 0, 10)), longStream(longTextFrame(`{"ok":true}`, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), structured())
	if summary := summarizeLong(events); len(calls) != 2 || summary.text != `{"ok":true}` {
		t.Fatalf("交出前重新生成：调用=%d 汇总=%+v", len(calls), summary)
	}
}

// TestRescueUnfinishedFinish 第 16a 行：too_many_tool_calls、missing_thought_signature 在交出后不续写、不重来，按 max_tokens + 原结束原因结束，
// recovery 为 partial:<原因>；还没交出内容时照现在结束
func TestRescueUnfinishedFinish(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		code   int
		reason string
	}{{13, "too_many_tool_calls"}, {18, "missing_thought_signature"}} {
		stop := longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(test.code, "", 10, 5, 15)), stop}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
		if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != test.reason {
			t.Fatalf("%s：调用=%d 结束=%+v", test.reason, len(calls), finish)
		}
		if result := rescueResult(progress); result.Recovery != "partial:"+test.reason {
			t.Fatalf("%s：结果 = %+v", test.reason, result)
		}
		upstream = &longUpstream{streams: []string{longStream(longFinishFrame(test.code, "", 10, 0, 10)), stop}}
		events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
		if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != test.reason || finish.ProviderReason != "" {
			t.Fatalf("%s 交出前：调用=%d 结束=%+v", test.reason, len(calls), finish)
		}
		// 完成帧之后流尾 500：照第 16a 行体面结束，不续写；流尾错误随失败进度交给生成服务处理账号状态
		upstream = &longUpstream{streams: []string{regenStream(`[13,"internal error"]`, longTextFrame("第一段", false), longFinishFrame(test.code, "", 10, 5, 15)), stop}}
		events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
		if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != test.reason {
			t.Fatalf("%s 流尾 500：调用=%d 结束=%+v", test.reason, len(calls), finish)
		}
		var rpcError *RPCError
		if failed, result := rescueFailed(progress), rescueResult(progress); result.Recovery != "partial:"+test.reason || len(failed) != 1 ||
			!errors.As(failed[0].Err, &rpcError) || rpcError.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s 流尾 500：结果=%+v 失败进度=%+v", test.reason, result, failed)
		}
	}
}

// TestRescueOfficialBreak 官网续写计划（第 6 步起，判定表第 22 行）：第一轮中途断流 → 第 2 轮改用模拟续写接着写（不带续写 token、恢复根 field 11），
// recovery 带 official_break（详细的情形见 official_break_test.go）
func TestRescueOfficialBreak(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一段", false)), longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), longRequest(model.ID, true))
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 2 || len(summary.errs) != 0 || summary.text != "第一段第二段" || finish.FinishReason != "stop" || finish.ProviderReason != "" {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
	if calls[1].request.continuation != nil || len(calls[1].body) != 11 || calls[1].body[10] != float64(1) {
		t.Fatalf("第 2 轮应按模拟续写编码: %v", calls[1].body)
	}
	if result := rescueResult(progress); result.Recovery != "recovered:interrupted;official_break" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestRescueStopSequenceAcrossSeam 停止序列跨越接缝：在合并后的流上匹配，按 stop_sequence 结束
func TestRescueStopSequenceAcrossSeam(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("前文结束", false)),
		longStream(longTextFrame("吧之后不应交出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := rescueRequest(model.ID)
	request.Config.StopSequences = []string{"结束吧"}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 2 || summary.text != "前文" || finish.FinishReason != "stop_sequence" || finish.StopSequence != "结束吧" {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
	// 救援轮命中停止序列也是救回：最终结果照常报告（合并了 2 轮，结束原因 stop_sequence），账本的 rounds 与 recovery 不停在上一轮
	if result := rescueResult(progress); result.Result != "recovered" || result.Recovery != "recovered:interrupted" || result.Round != 2 ||
		result.Finish != "stop_sequence" || result.Rescues != 1 {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestRescueNativePrefill 原生预填充的模型救援轮原样以模型轮结尾；上游以 400 拒绝时在这一轮内改补用户消息（ContinuationPrompt）重发
func TestRescueNativePrefill(t *testing.T) {
	model, defaults := rescueModel()
	model.ID = "gemini-3-flash-preview"
	forgetPrefillRejection(t, model.ID)
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("第一段", false)), "",
			longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15)),
		},
		errs: map[int]error{1: &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}},
	}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 3 || summary.text != "第一段写完了。" || summary.finishes[0] != "stop" {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
	if !longEndsWithModel(calls[1].request) || !longEndsWithUser(calls[2].request) {
		t.Fatalf("救援轮应先原生预填充、被拒后补用户消息: %+v / %+v", calls[1].request.Contents, calls[2].request.Contents)
	}
	if ends := roundEnds(progress); len(ends) != 2 || ends[0].Prefill != ContinuationPrefillNative || ends[0].Mode != ContinuationRescueBreak {
		t.Fatalf("各轮进度 = %+v", ends)
	}
}

// TestRescueUnreadableFinish 结束原因读不出（对象）：随后干净结束 → 不发下一轮，不触发空回复、只有思考的重新生成；上游真实给出的
// UNSPECIFIED（名称写法）照第 7 行续写
func TestRescueUnreadableFinish(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, first := range []string{
		longStream(`[[[null,{"x":1}]]]`),
		longStream(`[[[[[[null,"第一段"]],"model"],{"x":1}]]]`),
	} {
		upstream := &longUpstream{streams: []string{first, stop}}
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
		if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "unspecified" || !finish.FinishUnreadable || finish.ProviderReason != "" {
			t.Fatalf("读不出的结束原因：调用=%d 结束=%+v", len(calls), finish)
		}
	}
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("第一段", false), namedFinishFrame("UNSPECIFIED")), stop}}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 2 || summary.finishes[0] != "stop" {
		t.Fatalf("上游给出的 UNSPECIFIED：调用=%d 汇总=%+v", len(calls), summary)
	}
	// 读不出的结束原因之后流尾 500、或之后断流（没有走到补 unspecified 的那一步）：同样如实结束，不当成断流续写
	unreadable := `[[[null,{"x":1}]],null,[10,5,15]]`
	for _, test := range []struct {
		name   string
		stream string
		body   io.ReadCloser
	}{
		{name: "流尾 500", stream: regenStream(`[13,"internal error"]`, longTextFrame("第一段", false), unreadable)},
		{name: "之后断流", body: &interruptedBody{data: strings.NewReader("[[" + longTextFrame("第一段", false) + "," + unreadable + ",")}},
	} {
		upstream := &longUpstream{streams: []string{test.stream, stop}}
		if test.body != nil {
			upstream.bodies = map[int]io.ReadCloser{0: test.body}
		}
		events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 1 || len(summary.errs) != 0 || summary.text != "第一段" || finish.FinishReason != "unspecified" || !finish.FinishUnreadable ||
			finish.ProviderReason != "" || finish.CompletedTrailer == nil {
			t.Fatalf("读不出的结束原因%s：调用=%d 汇总=%+v 结束=%+v", test.name, len(calls), summary, finish)
		}
	}
}

// TestRescueExplicitBlocks 上游拦截逐个测（Playground 的编号与名称写法，判定表第 16 行）：交出内容后断点续写（与其他截断类原因相同），下一轮正常完成时
// recovery 为 recovered；连续两轮以同一拦截原因结束时，内容类原因（safety、recitation、blocklist、prohibited_content、spii）按拦截救援阶梯第 2 级换写法
// 续写（3.14.6），其他原因与 ANTI_TRUNCATION_BLOCK_RETRIES=0 时就停（同因重复），按 max_tokens + interrupted 结束，不把拦截原因写给客户端；第一轮
// 还没交出内容时照上游结束（之后的流尾错误挂在结束事件上，不因它重新生成）
func TestRescueExplicitBlocks(t *testing.T) {
	model, defaults := rescueModel()
	done := longStream(longTextFrame("续写完成。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		frame   string
		reason  string
		content bool
	}{
		{longFinishFrame(3, "", 10, 5, 15), "safety", true}, {longFinishFrame(4, "", 10, 5, 15), "recitation", true},
		{longFinishFrame(6, "", 10, 5, 15), "language", false}, {longFinishFrame(7, "", 10, 5, 15), "blocklist", true},
		{longFinishFrame(8, "", 10, 5, 15), "prohibited_content", true}, {longFinishFrame(9, "", 10, 5, 15), "spii", true},
		{longFinishFrame(20, "", 10, 5, 15), "provider_20", false}, {namedFinishFrame("NEW_THING"), "new_thing", false},
		{namedFinishFrame("ESCALATION"), "escalation", false}, {namedFinishFrame("PUP_LIMITED_DISABLED"), "pup_limited_disabled", false},
	} {
		// 第一轮交出内容后被拦截：断点续写，下一轮正常完成
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("第一段", false), test.frame), done, done}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
		if summary, finish := summarizeLong(events), rescueFinish(events); len(calls) != 2 || summary.text != "第一段续写完成。" ||
			finish.FinishReason != "stop" || finish.ProviderReason != "" || rescueResult(progress).Recovery != "recovered:"+test.reason {
			t.Fatalf("%s：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, len(calls), summary, finish, rescueResult(progress))
		}
		// 救援轮被拦截：同样断点续写
		upstream = &longUpstream{streams: []string{longStream(longTextFrame("第一段", false)), longStream(longTextFrame("第二段", false), test.frame), done}}
		events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		if summary, finish := summarizeLong(events), rescueFinish(events); len(calls) != 3 || summary.text != "第一段第二段续写完成。" ||
			finish.FinishReason != "stop" || rescueResult(progress).Recovery != "recovered:interrupted,"+test.reason {
			t.Fatalf("%s 救援轮：调用=%d 汇总=%+v 结果=%+v", test.reason, len(calls), summary, rescueResult(progress))
		}
		// 续写轮又以同一拦截原因结束：内容类原因按拦截救援阶梯第 2 级换写法续写，被拦的续写轮没有句子边界、整段是未交出的残句，回退丢掉
		// （3.9.1，标志 rollback）；其他原因与 BlockLegacy 时同因重复就停，保留已写内容
		for _, legacy := range []bool{false, true} {
			upstream = &longUpstream{streams: []string{
				longStream(longTextFrame("第一段", false), test.frame), longStream(longTextFrame("第二段", false), test.frame), done,
			}}
			request := rescueRequest(model.ID)
			if legacy {
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockLegacy: true}
			}
			events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish, result := summarizeLong(events), rescueFinish(events), rescueResult(progress)
			if test.content && !legacy {
				if len(calls) != 3 || summary.text != "第一段续写完成。" || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
					result.Recovery != "recovered:"+test.reason+","+test.reason+";rollback,block_rewrite" ||
					!reflect.DeepEqual(calls[2].request.Contents[1], calls[1].request.Contents[1]) ||
					tailUserText(calls[1].request) != markedContinuationPrompt ||
					tailUserText(calls[2].request) != BlockedContinuationPrompts[0]+" "+endMarkerContinuationSentence {
					t.Fatalf("%s 换写法：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, len(calls), summary, finish, result)
				}
				continue
			}
			if len(calls) != 2 || summary.text != "第一段第二段" ||
				finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || result.Result != "partial" ||
				result.Recovery != "partial:"+test.reason+","+test.reason+";same_cause" || result.Stop != "同因重复："+test.reason+" 连续 2 次" {
				t.Fatalf("%s 同因重复（legacy=%v）：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, legacy, len(calls), summary, finish, result)
			}
		}
		// 完成帧之后又出错（流尾 500、流尾读到一半连接重置）：已交出内容时同样断点续写，下一轮正常完成；交出前的第一轮照上游结束
		trailer500 := func(frames ...string) string { return regenStream(`[13,"internal error"]`, frames...) }
		reset := func(frames ...string) io.ReadCloser {
			return &interruptedBody{data: strings.NewReader("[[" + strings.Join(frames, ",") + "],[13")}
		}
		for _, variant := range []struct {
			name     string
			streams  []string
			bodies   map[int]io.ReadCloser
			calls    int
			text     string
			recovery string
		}{
			{name: "第一轮流尾 500", streams: []string{trailer500(longTextFrame("第一段", false), test.frame), done, done},
				calls: 2, text: "第一段续写完成。", recovery: "recovered:" + test.reason},
			{name: "第一轮流尾读到一半连接重置", streams: []string{"", done, done},
				bodies: map[int]io.ReadCloser{0: reset(longTextFrame("第一段", false), test.frame)},
				calls:  2, text: "第一段续写完成。", recovery: "recovered:" + test.reason},
			{name: "交出前流尾 500", streams: []string{trailer500(test.frame), done, done}, calls: 1},
			{name: "救援轮流尾 500", streams: []string{longStream(longTextFrame("第一段", false)), trailer500(longTextFrame("第二段", false), test.frame), done},
				calls: 3, text: "第一段第二段续写完成。", recovery: "recovered:interrupted," + test.reason},
			{name: "救援轮流尾读到一半连接重置", streams: []string{longStream(longTextFrame("第一段", false)), "", done},
				bodies: map[int]io.ReadCloser{1: reset(longTextFrame("第二段", false), test.frame)},
				calls:  3, text: "第一段第二段续写完成。", recovery: "recovered:interrupted," + test.reason},
		} {
			upstream = &longUpstream{streams: variant.streams, bodies: variant.bodies}
			events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), rescueRequest(model.ID))
			summary, finish := summarizeLong(events), rescueFinish(events)
			if variant.calls == 1 {
				// 交出前：照上游结束，不续写、不重新生成，流尾错误挂在结束事件上
				var completed *CompletedTrailerError
				if len(calls) != 1 || summary.text != "" || finish.FinishReason != test.reason || !errors.As(finish.CompletedTrailer, &completed) ||
					rescueResult(progress).Result != "" {
					t.Fatalf("%s %s：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, variant.name, len(calls), summary, finish, rescueResult(progress))
				}
			} else {
				if len(calls) != variant.calls || len(summary.errs) != 0 || summary.text != variant.text ||
					finish.FinishReason != "stop" || rescueResult(progress).Recovery != variant.recovery {
					t.Fatalf("%s %s：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, variant.name, len(calls), summary, finish, rescueResult(progress))
				}
			}
		}
	}
}

// TestRescueRequiredToolBlocked 必须调用工具（事件扣住，D=否）时上游以拦截类结束原因结束：结束原因读不出（FinishUnreadable）时按
// actionBlocked 处理不重来；contentBlockedFinish 名单上的原因（safety 等）由工具约束标记 Blocked、不重来（1 次）；不在名单上的拦截原因
// （language、escalation 等）不标 Blocked，照旧重新生成（2 次、工具约束满足）；对外说明只在结束原因是已知名称时写出它
func TestRescueRequiredToolBlocked(t *testing.T) {
	model, defaults := rescueModel()
	model.Capabilities["function_declarations"] = true
	called := longStream(longToolFrame(guardFunction), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name, frame, blocked, public string
		hardBlock                    bool
	}{
		{name: "safety", frame: longFinishFrame(3, "", 10, 5, 15), blocked: "safety", public: "The model stopped (safety) without calling any of the required tools (Kei_Workflow, Kei_Search).", hardBlock: true},
		{name: "language", frame: longFinishFrame(6, "", 10, 5, 15), blocked: "language"},
		{name: "escalation", frame: namedFinishFrame("ESCALATION"), blocked: "escalation"},
		{name: "billing_hold", frame: namedFinishFrame("BILLING_HOLD"), blocked: "billing_hold"},
		{name: "provider_20", frame: longFinishFrame(20, "", 10, 5, 15), blocked: "provider_20"},
		{name: "读不出", frame: `[[[null,{"x":1}]],null,[10,5,15]]`, blocked: "unspecified", public: "The model stopped (unspecified) without calling any of the required tools (Kei_Workflow, Kei_Search)."},
	} {
		for _, long := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/long=%v", test.name, long), func(t *testing.T) {
				upstream := &longUpstream{streams: []string{longStream(longTextFrame("先写一点正文", false), test.frame), called, called}}
				request := rescueRequest(model.ID)
				request.LongOutput = long
				request.Tools = guardTools("required", "", false)
				request, contract, err := prepareToolRequest(request)
				if err != nil || contract == nil {
					t.Fatalf("prepareToolRequest: %v", err)
				}
				ctx, budget := regenerationTestBudget(context.Background())
				events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
				summary := summarizeLong(events)
				var violation *ToolContractError
				blocked := len(events) > 0 && errors.As(events[len(events)-1].Err, &violation) && violation.Blocked == test.blocked
				expectBlocked := test.hardBlock || (long && test.blocked == "unspecified")
				switch {
				case expectBlocked:
					// contentBlockedFinish 名单上的原因或读不出+long：标记 Blocked、不重来
					if len(calls) != 1 || budget.Used() != 0 || summary.tools != 0 || !blocked {
						t.Fatalf("应按拦截结束、不重来：调用=%d 重新生成=%d 汇总=%+v 违约=%+v", len(calls), budget.Used(), summary, violation)
					}
					if public := violation.PublicMessage(); public != test.public {
						t.Fatalf("对外说明 = %q，期望 %q", public, test.public)
					}
				case len(calls) != 2 || budget.Used() != 1 || summary.tools != 1:
					// 其他情况：照旧重新生成
					t.Fatalf("应照旧重新生成：调用=%d 重新生成=%d 汇总=%+v", len(calls), budget.Used(), summary)
				}
			})
		}
	}
}

// TestRescuePromptFeedback 安全必测第 4 条：救援轮被 promptFeedback 拦截（判定表第 17 行）：这一轮没有新正文也不算无进展，断点续写；
// 重发得到正文就救回；同一拦截原因连续 2 次就停（同因重复，same_cause），按 max_tokens + interrupted 结束，不把拦截原因写给客户端
func TestRescuePromptFeedback(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		code   int
		reason string
	}{{2, "prompt_other"}, {0, "prompt_unspecified"}, {1, "prompt_safety"}} {
		blocked := longStream(fmt.Sprintf(`[null,[%d]]`, test.code))
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("第一段", false)), blocked, longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		result := rescueResult(progress)
		if summary, finish := summarizeLong(events), rescueFinish(events); len(calls) != 3 || len(summary.errs) != 0 || summary.text != "第一段第二段" ||
			finish.FinishReason != "stop" || finish.ProviderReason != "" || result.Recovery != "recovered:interrupted,"+test.reason {
			t.Fatalf("%s 救回：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, len(calls), summary, finish, result)
		}
		upstream = &longUpstream{streams: []string{longStream(longTextFrame("第一段", false)), blocked, blocked, longStream(longTextFrame("不应发出", false))}}
		events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
		result = rescueResult(progress)
		if summary, finish := summarizeLong(events), rescueFinish(events); len(calls) != 3 || len(summary.errs) != 0 || summary.text != "第一段" ||
			finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || result.Result != "partial" ||
			result.Recovery != "partial:interrupted,"+test.reason+","+test.reason+";same_cause" {
			t.Fatalf("%s 连续拦截：调用=%d 汇总=%+v 结束=%+v 结果=%+v", test.reason, len(calls), summary, finish, result)
		}
	}
}

// TestRescueMalformedResponse 安全必测第 5 条：MALFORMED_RESPONSE 交出后续写恰好 1 轮，续写轮请求与普通断点续写轮逐字节相同（不加任何说明）；
// 第二次出现按 max_tokens + malformed_response 结束；交出前已因它重新生成过的，交出后再出现不续写；按配置返回错误时同样不返回错误
func TestRescueMalformedResponse(t *testing.T) {
	model, defaults := rescueModel()
	malformed := longFinishFrame(19, "", 10, 5, 15)
	// 正文帧带与完成帧相同的用量：两种情形的已输出一样，第 2 轮的输出上限相同
	first := usageTextFrame("第一段正文", 10, 5)
	upstream := &longUpstream{streams: []string{
		longStream(first, malformed), longStream(longTextFrame(strings.Repeat("续写", 30), false), malformed),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := rescueRequest(model.ID)
	request.Stream = false
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if summary, finish := summarizeLong(events), rescueFinish(events); len(calls) != 2 || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
		finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
	if result := rescueResult(progress); result.Stop != "malformed_response 已续写过一次" || result.Result != "partial" {
		t.Fatalf("结果 = %+v", result)
	}
	breakUpstream := &longUpstream{streams: []string{longStream(first), longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))}}
	_, breakCalls, _ := rescueRunRequest(t, longClient(t, breakUpstream, model, defaults), breakUpstream, context.Background(), request)
	if len(breakCalls) != 2 || fmt.Sprint(breakCalls[1].body) != fmt.Sprint(calls[1].body) {
		t.Fatalf("MALFORMED_RESPONSE 续写轮应与断点续写轮逐字节相同:\n%v\n%v", calls[1].body, breakCalls[1].body)
	}
	// 每一轮都是 MALFORMED_RESPONSE 之后流尾 500：错误不能把它变成断点续写（每请求最多 1 轮，不是 5 轮）
	var trailing []string
	for index := range 7 {
		trailing = append(trailing, regenStream(`[13,"internal error"]`, longTextFrame(strings.Repeat(fmt.Sprintf("第%d段", index), 30), false), malformed))
	}
	upstream = &longUpstream{streams: trailing}
	events, calls, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if finish := rescueFinish(events); len(calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("完成帧之后流尾 500：调用=%d 结束=%+v", len(calls), finish)
	}
	if result := rescueResult(progress); result.Recovery != "partial:malformed_response,malformed_response;same_cause" {
		t.Fatalf("完成帧之后流尾 500：结果 = %+v", result)
	}
	// 交出前已因它重新生成过：交出后再出现视为再次出现
	upstream = &longUpstream{streams: []string{
		longStream(malformed), longStream(first, malformed), longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), request)
	if finish := rescueFinish(events); len(calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("交出前重新生成过：调用=%d 结束=%+v", len(calls), finish)
	}
}

// TestRescueMalformedAcrossModelFallback 判定表第 7a 行与 3.14.2："交出前已因 MALFORMED_RESPONSE 重新生成过"记在请求级的同因护栏上，
// 额度用完改用其他模型（MODEL_FALLBACKS 按目标模型重新调用 generateForModel，重新生成次数每次运行各建一份）时不丢：源模型交出前因它
// 重新生成、重新生成那次 429；改用的模型交出正文后又以它结束，视为再次出现，不续写（0 轮）
func TestRescueMalformedAcrossModelFallback(t *testing.T) {
	model, defaults := rescueModel()
	malformed := longFinishFrame(19, "", 10, 5, 15)
	ctx := ContextWithSameCauseGuard(variantContext(context.Background()), NewSameCauseGuard())
	// 源模型那次运行：第一次 MALFORMED_RESPONSE（还没交出）→ 同账号重新生成 → 流尾 429（额度用完，交给 app 层换号或改用模型）
	source := &longUpstream{streams: []string{longStream(malformed), regenStream(`[8,"Resource has been exhausted"]`)}}
	events, calls, _ := rescueRunRequest(t, longClient(t, source, model, defaults), source, ContextWithRegenerationBudget(ctx, NewRegenerationBudget()), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 2 || len(summary.errs) != 1 || summary.text != "" {
		t.Fatalf("源模型：调用=%d 汇总=%+v", len(calls), summary)
	}
	// 改用的模型那次运行：新的重新生成次数、同一份同因护栏
	target := &longUpstream{streams: []string{
		longStream(usageTextFrame("第一段正文", 10, 5), malformed), longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events, calls, progress := rescueRunRequest(t, longClient(t, target, model, defaults), target, ContextWithRegenerationBudget(ctx, NewRegenerationBudget()), rescueRequest(model.ID))
	if finish := rescueFinish(events); len(calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("改用的模型：调用=%d 结束=%+v", len(calls), finish)
	}
	if result := rescueResult(progress); result.Stop != "malformed_response 已续写过一次" || result.Recovery != "partial:malformed_response;same_cause" {
		t.Fatalf("改用的模型：结果 = %+v", result)
	}
}

// TestRescueRunWithoutSameCauseGuard 续写循环没有拿到请求的同因护栏状态时自己建一份：每请求 1 轮的各类上限（含 MALFORMED_RESPONSE 交出后
// 续写最多 1 轮这条安全边界）照常拦住，不因少传了状态放行
func TestRescueRunWithoutSameCauseGuard(t *testing.T) {
	for name, rounds := range map[string]*longOutputRounds{"没有 rounds": nil, "rounds 没带状态": {antiTruncation: true}} {
		run := newRescueRun(rescueRequest("rescue-test"), rounds)
		for _, verdict := range []roundVerdict{
			{action: actionRescue, kind: rescueMalformed, trigger: "malformed_response"},
			{action: actionRescue, kind: rescueAbnormal, trigger: "malformed", reason: "unexpected_tool_call"},
			{action: actionRescue, kind: rescueAbnormal, trigger: "other", reason: "other"},
			{action: actionRescue, kind: rescueThought, trigger: "thought_only"},
		} {
			if stop := run.sameCause(verdict, roundOutcome{}); stop != "" {
				t.Fatalf("%s：第一次 %v 应放行，得到 %q", name, verdict.kind, stop)
			}
			run.take(verdict)
			if stop := run.sameCause(verdict, roundOutcome{}); stop == "" {
				t.Fatalf("%s：%v/%s 已发过一轮，第二次应拦住", name, verdict.kind, verdict.trigger)
			}
		}
	}
}

// TestSameCauseClass 中断记录"同因连续"的类别与计数：工具类结束原因与幽灵调用为工具类，上游真实给出的 other/unspecified（读不出、补成的
// unspecified 不算）、malformed_response、同一类断流（流尾 5xx 不分状态码）、浏览器无回应各为一类，其他结束为空；空类别把连续计数清零
func TestSameCauseClass(t *testing.T) {
	for _, test := range []struct {
		segment interruptSegment
		class   string
	}{
		{interruptSegment{cause: "unexpected_tool_call", code: 12}, sameCauseTool},
		{interruptSegment{cause: "malformed_function_call", code: 10}, sameCauseTool},
		{interruptSegment{cause: "stop", code: 1, ghost: "google_search", functionParts: 1}, sameCauseTool},
		{interruptSegment{cause: "other", code: 5}, sameCauseOther},
		{interruptSegment{cause: "unspecified", code: 0}, sameCauseOther},
		{interruptSegment{cause: "unspecified", code: -1}, ""},
		{interruptSegment{cause: "malformed_response", code: 19}, sameCauseMalformed},
		{interruptSegment{cause: "browser_stall", code: -1}, sameCauseStall},
		{interruptSegment{cause: "no_finish_frame", code: -1}, "break:no_finish_frame"},
		{interruptSegment{cause: "trailer_5xx:500", code: -1}, "break:trailer_5xx"},
		{interruptSegment{cause: "trailer_5xx:503", code: -1}, "break:trailer_5xx"},
		{interruptSegment{cause: "trailer_504", code: -1}, ""},
		{interruptSegment{cause: "safety", code: 3, ghost: "google_search"}, ""},
		{interruptSegment{cause: "stop", code: 1, textBytes: 10}, ""},
		{interruptSegment{cause: "max_tokens", code: 2, textBytes: 10}, ""},
		{interruptSegment{cause: "idle", code: -1}, ""},
		{interruptSegment{cause: "policy_frame", code: -1}, ""},
	} {
		if class := test.segment.sameCauseClass(); class != test.class {
			t.Fatalf("%s(%d) ghost=%q：类别 = %q，期望 %q", test.segment.cause, test.segment.code, test.segment.ghost, class, test.class)
		}
	}
	guard := NewSameCauseGuard()
	var streaks []int
	for _, class := range []string{sameCauseTool, sameCauseTool, sameCauseOther, "", sameCauseOther, sameCauseOther, sameCauseOther} {
		streaks = append(streaks, guard.noteStreak(class))
	}
	if want := []int{1, 2, 1, 0, 1, 2, 3}; !slices.Equal(streaks, want) {
		t.Fatalf("连续次数 = %v，期望 %v", streaks, want)
	}
	if (*SameCauseGuard)(nil).noteStreak(sameCauseTool) != 0 {
		t.Fatal("没有状态时不计")
	}
}

// TestRescueRequestFieldsUnchanged 安全必测第 7 条：救援轮与思考耗尽重发的 safetySettings、tools、toolConfig 与第一轮逐字节相同，系统指令不变
func TestRescueRequestFieldsUnchanged(t *testing.T) {
	model, defaults := rescueModel()
	model.Capabilities["function_declarations"] = true
	threshold := "BLOCK_ONLY_HIGH"
	for name, streams := range map[string][]string{
		"断点续写": {longStream(longTextFrame("第一段", false)), longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))},
		"思考耗尽重发": {
			longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 410, 400)),
			longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15)),
		},
	} {
		upstream := &longUpstream{streams: streams}
		request := rescueRequest(model.ID)
		request.System = "系统指令"
		request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: threshold}}
		request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
		_, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != 2 {
			t.Fatalf("%s：调用 %d 次", name, len(calls))
		}
		for _, index := range []int{2, 5, 6} {
			if left, right := fmt.Sprint(calls[0].body[index]), fmt.Sprint(calls[1].body[index]); left != right {
				t.Fatalf("%s：根 field %d 应与第一轮相同:\n%s\n%s", name, index+1, left, right)
			}
		}
	}
}

// TestRescueFailureErrorMode 安全必测第 10 条：按配置返回错误（非流式）时，救不回返回 *AntiTruncationFailedError、已写内容丢掉；策略提示帧嫌疑与
// MALFORMED_RESPONSE 第二次出现（见 TestRescueMalformedResponse）仍是结束事件；上游拦截断点续写救回、不返回错误；流式请求固定交出已写内容
func TestRescueFailureErrorMode(t *testing.T) {
	model, defaults := rescueModel()
	request := rescueRequest(model.ID)
	request.Stream = false
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
	upstream := &longUpstream{streams: []string{regenStream(`[3,"Request contains an invalid argument."]`, longTextFrame("第一段", false))}}
	events, _, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	summary := summarizeLong(events)
	var failed *AntiTruncationFailedError
	if len(summary.errs) != 1 || !errors.As(summary.errs[0], &failed) || failed.Reason != ProviderReasonInterrupted || len(summary.finishes) != 0 {
		t.Fatalf("汇总 = %+v", summary)
	}
	if result := rescueResult(progress); result.Result != "failed" || result.Recovery != "failed:4xx" {
		t.Fatalf("结果 = %+v", result)
	}
	if items := rescueFailed(progress); len(items) != 1 || !items[0].LogOnly {
		t.Fatalf("按配置返回错误时失败进度只写日志: %+v", items)
	}
	done := longStream(longTextFrame("续写完成。", false), longFinishFrame(1, "", 10, 5, 15))
	upstream = &longUpstream{streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(3, "", 10, 5, 15)), done}}
	events, _, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if summary := summarizeLong(events); len(summary.errs) != 0 || summary.finishes[0] != "stop" {
		t.Fatalf("上游拦截续写后不返回错误: %+v", summary)
	}
	request.Stream = true
	upstream = &longUpstream{streams: []string{regenStream(`[3,"Request contains an invalid argument."]`, longTextFrame("第一段", false))}}
	events, _, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if summary := summarizeLong(events); len(summary.errs) != 0 || summary.finishes[0] != "max_tokens" || summary.text != "第一段" {
		t.Fatalf("流式固定交出已写内容: %+v", summary)
	}
}

// TestRescueOutOfScopeUnchanged 范围外不变：普通请求在空回复、只有思考、完成帧 stop 后流尾 500、交出正文后断流、交出后工具类原因等情形下，
// 请求次数、事件与现在相同，不报告续写进度
func TestRescueOutOfScopeUnchanged(t *testing.T) {
	model, defaults := rescueModel()
	stop := longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name   string
		first  string
		finish string
		errs   int
	}{
		{name: "空回复", first: longStream(longFinishFrame(1, "", 10, 0, 10)), finish: "stop"},
		{name: "只有思考", first: longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 410, 400)), finish: "max_tokens"},
		{name: "完成帧后流尾 500", first: regenStream(`[13,"internal error"]`, longTextFrame("完整。", false), longFinishFrame(1, "", 10, 5, 15)), errs: 1},
		{name: "交出正文后断流", first: longStream(longTextFrame("第一段", false)), errs: 1},
		{name: "交出后工具类原因", first: longStream(longTextFrame("第一段", false), longFinishFrame(10, "", 10, 5, 15)), finish: "malformed_function_call"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, stop}}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, variantContext(context.Background()), longRequest(model.ID, false))
			summary := summarizeLong(events)
			if len(calls) != 1 || len(summary.errs) != test.errs || len(progress) != 0 || test.finish != "" && (len(summary.finishes) != 1 || summary.finishes[0] != test.finish) {
				t.Fatalf("调用=%d 汇总=%+v 进度=%v", len(calls), summary, progress)
			}
			if finish := rescueFinish(events); finish.ProviderReason != "" || finish.CompletedTrailer != nil {
				t.Fatalf("范围外不应带抗截断字段: %+v", finish)
			}
		})
	}
}

// TestRescueCancelDuringRound 客户端在救援轮中途取消：不发下一轮，循环与取消并发安全（-race）
func TestRescueCancelDuringRound(t *testing.T) {
	model, defaults := rescueModel()
	gate := newGateBody("[[" + longTextFrame("救援轮写出的一段", false))
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("第一段", false)), "", longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))},
		bodies:  map[int]io.ReadCloser{1: gate},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-gate.drained
		cancel()
	}()
	events, err := longClient(t, upstream, model, defaults).Generate(ctx, rescueRequest(model.ID))
	if err != nil {
		t.Fatal(err)
	}
	longCollect(t, events)
	if calls := upstream.snapshot(); len(calls) != 2 {
		t.Fatalf("取消后不应发第 3 轮，调用 %d 次", len(calls))
	}
}

// TestRescueInterruptRecordStages 中断记录接上新的阶段与原因码：救援轮记 r，空闲期限记 idle，策略提示帧嫌疑记 policy_frame
func TestRescueInterruptRecordStages(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{literal: true, streams: []string{
		longStream(longTextFrame("第一段", false)),
		longStream(shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false),
			longFinishFrame(1, "", 10, 5, 15)),
	}}
	ctx, record, _ := recordContext(context.Background(), "long")
	rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
	if text := record.String(); text != "1.f=no_finish_frame,d,v9,t0;2.r=policy_frame,d,v9,t0,shape" {
		t.Fatalf("中断记录 = %q", text)
	}
	if got := roundDeadlineCause(&ContinuationInterruptedError{Cause: &RoundDeadlineError{Stage: RoundDeadlineIdle}}); got != "idle" {
		t.Fatalf("空闲期限的原因码 = %q", got)
	}
}

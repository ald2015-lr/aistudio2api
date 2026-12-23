package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// 不带前缀的请求按官网分段续写（见 legacy_long.go 的 PlainOfficialCandidate、plainOfficialRequest）：能力码 91 的模型经 Playground 发送、客户端给出的
// 最大输出超过 32768 时，编码、续写判断、第二轮起失败的处理与用量合并照抗截断关闭的 long- 的官网分支；其余普通请求逐字节不变。两轮的请求体、
// 事件、进度与日志说明另有金样（official_plain_golden_test.go）

// plainOfficialModel 返回单轮上限为 single 的文本模型；continued 为真时有官网续写能力（能力码 91，续写总量 1048576）
func plainOfficialModel(single int64, continued bool) (Model, GenerationDefaults) {
	model := Model{
		ID: "plain-official-test", Methods: []string{"generateContent"}, InputTokenLimit: 1048576, OutputTokenLimit: single,
		Capabilities: map[string]bool{"chat_model": true},
	}
	defaults := GenerationDefaults{MaxOutputTokens: single}
	if continued {
		model.Capabilities["output_continuation"] = true
		defaults.ContinuedOutputTokens = 1048576
	}
	return model, defaults
}

func plainOfficialMax(value int64) *int64 { return &value }

// plainOfficialRun 为一次 Generate 的结果：假上游收到的请求、交给下游的事件与续写进度
type plainOfficialRun struct {
	calls    []longCall
	events   []Event
	progress []ContinuationProgress
}

// failed 返回第 2 轮失败的进度（没有时为零值）
func (run plainOfficialRun) failed() ContinuationProgress {
	for _, item := range run.progress {
		if item.Stage == ContinuationFailed && item.Round == 2 {
			return item
		}
	}
	return ContinuationProgress{}
}

// plainOfficialGenerate 发一个不带前缀的请求：clientMax 为客户端给出的最大输出（nil 为没给），floor 为最大输出下限（MIN_OUTPUT_TOKENS，0 为关闭）
func plainOfficialGenerate(t *testing.T, single int64, continued bool, clientMax *int64, floor int64, upstream *longUpstream) plainOfficialRun {
	t.Helper()
	model, defaults := plainOfficialModel(single, continued)
	upstream.literal = true
	request := longRequest(model.ID, false)
	request.Config.MaxOutputTokens, request.MinOutputTokens = clientMax, floor
	var run plainOfficialRun
	run.events = runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, func(item ContinuationProgress) {
		run.progress = append(run.progress, item)
	})
	run.calls = upstream.snapshot()
	return run
}

// plainOfficialWire 为一次发送里与分段有关的各项：config[3]（最大输出）、config[45]（field 46）、根数组长度、根 field 11 与根 field 17（续写 token）
type plainOfficialWire struct {
	max, field46 any
	root         int
	field11      any
	field17      any
}

func plainOfficialWireOf(t *testing.T, call longCall) plainOfficialWire {
	t.Helper()
	config := wireConfig(t, call.body)
	at := func(list []any, index int) any {
		if len(list) > index {
			return list[index]
		}
		return nil
	}
	return plainOfficialWire{max: at(config, 3), field46: at(config, 45), root: len(call.body), field11: at(call.body, 10), field17: at(call.body, 16)}
}

// plainOfficialTwoRounds 为写满第一段（32768）、第二段写完的两轮：第一段以 code 结束并带续写 token
func plainOfficialTwoRounds(code int) []string {
	return []string{
		longStream(longTextFrame("第一段", false), longFinishFrame(code, "tok-1", 10, 32768, 32778)),
		longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 20000, 20010)),
	}
}

// TestPlainOfficialByteIdentity 客户端最大输出没给、不超过 32768（含被下限抬到 60000 的小值）：请求体与没有能力码 91 的同一模型逐字节相同
// （field 11 为 1、没有 field 46），写到单轮上限、上游带着续写 token 结束时也只发一轮，事件相同，不报告任何进度
func TestPlainOfficialByteIdentity(t *testing.T) {
	for _, single := range []int64{32768, 65536} {
		for _, floor := range []int64{0, 60000} {
			for name, clientMax := range map[string]*int64{"不给": nil, "1000": plainOfficialMax(1000), "32768": plainOfficialMax(32768)} {
				for finish, code := range map[string]int{"stop": 1, "max_tokens": 2, "22": 22} {
					t.Run(fmt.Sprintf("目录%d下限%d客户端%s结束%s", single, floor, name, finish), func(t *testing.T) {
						token := ""
						if code != 1 {
							token = "tok-1"
						}
						streams := []string{longStream(longTextFrame("答", false), longFinishFrame(code, token, 10, 5, 15))}
						got := plainOfficialGenerate(t, single, true, clientMax, floor, &longUpstream{streams: streams})
						base := plainOfficialGenerate(t, single, false, clientMax, floor, &longUpstream{streams: streams})
						if len(got.calls) != 1 || len(base.calls) != 1 || !reflect.DeepEqual(got.calls[0].body, base.calls[0].body) {
							t.Fatalf("请求体应与没有能力码 91 时相同：%v / %v", got.calls, base.calls)
						}
						if wire := plainOfficialWireOf(t, got.calls[0]); wire.field46 != nil || wire.field11 != float64(1) || wire.root != 11 {
							t.Fatalf("普通编码 = %+v", wire)
						}
						if len(got.progress) != 0 || buildPlainEventDump(got.events) != buildPlainEventDump(base.events) {
							t.Fatalf("进度 %v，事件 %s / %s", got.progress, buildPlainEventDump(got.events), buildPlainEventDump(base.events))
						}
					})
				}
			}
		}
	}
}

// TestPlainOfficialNoCapability 没有能力码 91 的模型：客户端给得再大也照旧截到目录的单轮上限、只发一轮
func TestPlainOfficialNoCapability(t *testing.T) {
	streams := []string{longStream(longTextFrame("答", false), longFinishFrame(2, "tok-1", 10, 65536, 65546))}
	got := plainOfficialGenerate(t, 65536, false, plainOfficialMax(100000), 60000, &longUpstream{streams: streams})
	if want := (plainOfficialWire{max: float64(65536), root: 11, field11: float64(1)}); len(got.calls) != 1 || plainOfficialWireOf(t, got.calls[0]) != want {
		t.Fatalf("上游 %d 次，编码 %+v，期望 %+v", len(got.calls), plainOfficialWireOf(t, got.calls[0]), want)
	}
	if len(got.progress) != 0 {
		t.Fatalf("不分段时不应报告进度：%+v", got.progress)
	}
}

// TestPlainOfficialContinues 客户端最大输出超过 32768 时按官网分段：第 0 轮上限 32768、field 46 为 1、省略 field 11（根数组到 field 5 为止），第 1 轮
// 按累计上限、带续写 token（根数组 17 项）；正文接成一条流，用量合并一次，照上游的结束原因结束、不带真实原因。阈值按客户端原值与 32768 比，
// 与目录单轮上限无关；总上限先套用最大输出下限（不超过目录单轮上限），再封顶到 65536（目录单轮上限更高的为单轮上限）
func TestPlainOfficialContinues(t *testing.T) {
	for _, test := range []struct {
		name                     string
		single, clientMax, floor int64
		code                     int
		second                   float64
		total                    int64
	}{
		{name: "目录32768客户端60000", single: 32768, clientMax: 60000, floor: 60000, code: 2, second: 60000, total: 60000},
		{name: "以22结束", single: 32768, clientMax: 60000, floor: 60000, code: 22, second: 60000, total: 60000},
		{name: "目录65536客户端60000", single: 65536, clientMax: 60000, floor: 60000, code: 2, second: 60000, total: 60000},
		{name: "目录32768客户端40000", single: 32768, clientMax: 40000, floor: 60000, code: 2, second: 40000, total: 40000},
		{name: "目录65536客户端40000由下限抬到60000", single: 65536, clientMax: 40000, floor: 60000, code: 2, second: 60000, total: 60000},
		{name: "下限关闭客户端40000", single: 65536, clientMax: 40000, floor: 0, code: 2, second: 40000, total: 40000},
		{name: "下限关闭刚过阈值", single: 32768, clientMax: 32769, floor: 0, code: 2, second: 32769, total: 32769},
		{name: "客户端恰好65536", single: 32768, clientMax: 65536, code: 2, second: 65536, total: 65536},
		{name: "客户端65537封顶到65536", single: 32768, clientMax: 65537, code: 2, second: 65536, total: 65536},
		{name: "客户端2000000封顶到65536", single: 32768, clientMax: 2000000, floor: 60000, code: 2, second: 65536, total: 65536},
		{name: "目录65536客户端2000000封顶到65536", single: 65536, clientMax: 2000000, code: 2, second: 65536, total: 65536},
		{name: "目录131072客户端100000不封顶", single: 131072, clientMax: 100000, code: 2, second: 65536, total: 100000},
		{name: "目录131072客户端2000000截到单轮上限", single: 131072, clientMax: 2000000, code: 2, second: 65536, total: 131072},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := plainOfficialGenerate(t, test.single, true, &test.clientMax, test.floor, &longUpstream{streams: plainOfficialTwoRounds(test.code)})
			if len(got.calls) != 2 {
				t.Fatalf("上游 %d 次，期望 2 次", len(got.calls))
			}
			first := plainOfficialWire{max: float64(32768), field46: float64(1), root: 5}
			second := plainOfficialWire{max: test.second, field46: float64(1), root: 17, field17: "tok-1"}
			if a, b := plainOfficialWireOf(t, got.calls[0]), plainOfficialWireOf(t, got.calls[1]); a != first || b != second {
				t.Fatalf("各轮编码 = %+v / %+v，期望 %+v / %+v", a, b, first, second)
			}
			summary := summarizeLong(got.events)
			if want := (Usage{InputTokens: 10, OutputTokens: 52768, TotalTokens: 52778}); summary.text != "第一段第二段" || len(summary.usages) != 1 ||
				summary.usages[0] != want || len(summary.errs) != 0 {
				t.Fatalf("%+v，期望用量 %+v", summary, want)
			}
			if finish := rescueFinish(got.events); len(summary.finishes) != 1 || finish.FinishReason != "stop" || finish.ProviderReason != "" ||
				finish.ContinuationErr != nil {
				t.Fatalf("结束事件 = %+v（共 %d 个）", finish, len(summary.finishes))
			}
			ends := roundEnds(got.progress)
			if len(ends) != 2 || !ends[0].Next || ends[1].Next || ends[1].Stop != "上游结束" || ends[1].Mode != ContinuationOfficial || ends[1].Total != test.total {
				t.Fatalf("每轮进度 = %+v，期望两轮、总上限 %d", ends, test.total)
			}
		})
	}
}

// TestPlainOfficialStops 不再续写的情形：写到总上限（含最后一轮以 max_tokens 带续写 token 结束、累计输出已到总上限）、要求续写却没给 token、最后一个带内容的帧
// 形态异常（策略提示帧嫌疑）时按 max_tokens 结束、不附真实原因；第一轮就写完或以函数调用结束时只有一轮。第一轮都按官网编码发送
func TestPlainOfficialStops(t *testing.T) {
	full := func(token string, output int64) string { return longFinishFrame(2, token, 10, output, 10+output) }
	suspected := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	for _, test := range []struct {
		name    string
		streams []string
		finish  string
		output  int64
		stop    string
	}{
		{name: "写到总上限", streams: []string{
			longStream(longTextFrame("甲", false), full("tok-1", 32768)), longStream(longTextFrame("乙", false), full("tok-2", 27232)),
		}, finish: "max_tokens", output: 60000, stop: "上游结束"},
		{name: "累计输出已到总上限", streams: []string{longStream(longTextFrame("甲", false), longFinishFrame(22, "tok-1", 10, 60000, 60010))},
			finish: "max_tokens", output: 60000, stop: "达到输出总上限"},
		{name: "没给续写 token", streams: []string{longStream(longTextFrame("甲", false), longFinishFrame(22, "", 10, 32768, 32778))},
			finish: "max_tokens", output: 32768, stop: "上游要求续写但没有续写 token，按 max_tokens 结束"},
		{name: "策略提示帧嫌疑", streams: []string{longStream(append(slices.Clone(suspected), longFinishFrame(22, "tok-1", 10, 32768, 32778))...)},
			finish: "max_tokens", output: 32768, stop: legacyPolicyFrameStop},
		{name: "一轮写完", streams: []string{longStream(longTextFrame("短回答", false), longFinishFrame(1, "", 10, 100, 110))},
			finish: "stop", output: 100, stop: "上游结束"},
		{name: "函数调用", streams: []string{longStream(longTextFrame("先说", false), longToolFrame("lookup"), longFinishFrame(1, "", 10, 100, 110))},
			finish: "stop", output: 100, stop: "上游结束"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := plainOfficialGenerate(t, 32768, true, plainOfficialMax(60000), 60000, &longUpstream{streams: test.streams})
			if len(got.calls) != len(test.streams) {
				t.Fatalf("上游 %d 次，期望 %d 次", len(got.calls), len(test.streams))
			}
			if want := (plainOfficialWire{max: float64(32768), field46: float64(1), root: 5}); plainOfficialWireOf(t, got.calls[0]) != want {
				t.Fatalf("第一轮编码 = %+v", plainOfficialWireOf(t, got.calls[0]))
			}
			summary, finish := summarizeLong(got.events), rescueFinish(got.events)
			if len(summary.finishes) != 1 || finish.FinishReason != test.finish || finish.ProviderReason != "" || finish.ContinuationErr != nil ||
				len(summary.usages) != 1 || summary.usages[0].OutputTokens != test.output || len(summary.errs) != 0 {
				t.Fatalf("%+v，结束事件 %+v", summary, finish)
			}
			if ends := roundEnds(got.progress); len(ends) != len(test.streams) || ends[len(ends)-1].Next || ends[len(ends)-1].Stop != test.stop {
				t.Fatalf("每轮进度 = %+v，期望最后一轮的原因 %q", ends, test.stop)
			}
		})
	}
}

// TestPlainOfficialRoundFailure 第 2 轮输出中途断开、流尾报错或发送失败：交出已写内容，按 max_tokens 结束（带续写错误、不带真实原因），合并用量保留
// 第 1 轮的输入，并报告 ContinuationFailed（生成服务据此写日志、处理账号状态）
func TestPlainOfficialRoundFailure(t *testing.T) {
	quota := &RPCError{StatusCode: 429, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	first := plainOfficialTwoRounds(2)[0]
	for _, test := range []struct {
		name     string
		upstream *longUpstream
		text     string
		sending  bool
		status   int
	}{
		{name: "输出中途断开", upstream: &longUpstream{streams: []string{first, longStream(longTextFrame("第二段半截", false))}}, text: "第一段第二段半截"},
		{name: "流尾报错", text: "第一段第二段半截", status: 429, upstream: &longUpstream{streams: []string{
			first, regenStream(`[8,"Resource has been exhausted (e.g. check quota)."]`, longTextFrame("第二段半截", false)),
		}}},
		{name: "发送失败", upstream: &longUpstream{streams: []string{first}, errs: map[int]error{1: quota}}, text: "第一段", sending: true, status: 429},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := plainOfficialGenerate(t, 32768, true, plainOfficialMax(60000), 60000, test.upstream)
			summary, finish := summarizeLong(got.events), rescueFinish(got.events)
			if len(got.calls) != 2 || summary.text != test.text || len(summary.errs) != 0 || len(summary.finishes) != 1 || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != "" || finish.ContinuationErr == nil {
				t.Fatalf("上游 %d 次，%+v，结束事件 %+v", len(got.calls), summary, finish)
			}
			if len(summary.usages) != 1 || summary.usages[0].InputTokens != 10 || summary.usages[0].OutputTokens < 32768 {
				t.Fatalf("合并用量 = %+v，期望保留第 1 轮的输入", summary.usages)
			}
			failed := got.failed()
			var rpc *RPCError
			if failed.Err == nil || failed.Sending != test.sending || failed.LogOnly || failed.Mode != ContinuationOfficial ||
				(test.status != 0) != errors.As(failed.Err, &rpc) || rpc != nil && rpc.StatusCode != test.status {
				t.Fatalf("应报告第 2 轮失败（发送阶段=%v）：%+v", test.sending, got.progress)
			}
		})
	}
}

// plainOfficialBlockedBody 为写出一段正文后停住的响应体：第二次读时先调 stalled（测试据此结束这一轮），再一直等到关闭
type plainOfficialBlockedBody struct {
	prefix  io.Reader
	stalled func()
	once    sync.Once
	closed  chan struct{}
}

func (body *plainOfficialBlockedBody) Read(buffer []byte) (int, error) {
	if count, err := body.prefix.Read(buffer); err == nil {
		return count, nil
	}
	body.stalled()
	<-body.closed
	return 0, errors.New("响应体已关闭")
}

func (body *plainOfficialBlockedBody) Close() error {
	body.once.Do(func() { close(body.closed) })
	return nil
}

// TestPlainOfficialRoundInterrupted 本服务的期限结束第 2 轮（生成服务经 ContinuationProgress.Interrupt）：决定续写时就结束的不再发送，输出中途结束的交出
// 已收到的正文，都按 max_tokens 体面结束，原因写“被本服务结束”
func TestPlainOfficialRoundInterrupted(t *testing.T) {
	reason := errors.New("测试结束这一轮")
	model, defaults := plainOfficialModel(32768, true)
	request := longRequest(model.ID, false)
	request.Config.MaxOutputTokens = plainOfficialMax(60000)
	for _, test := range []struct {
		name  string
		calls int
		text  string
	}{{name: "决定续写时", calls: 1, text: "第一段"}, {name: "输出中途", calls: 2, text: "第一段第二段半截"}} {
		t.Run(test.name, func(t *testing.T) {
			var interrupt func(error)
			body := &plainOfficialBlockedBody{
				prefix: strings.NewReader(`[[` + longTextFrame("第二段半截", false) + `,`), closed: make(chan struct{}), stalled: func() { interrupt(reason) },
			}
			upstream := &longUpstream{literal: true, streams: plainOfficialTwoRounds(22)[:1], bodies: map[int]io.ReadCloser{1: body}}
			var progress []ContinuationProgress
			events := runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, func(item ContinuationProgress) {
				progress = append(progress, item)
				if item.Stage == ContinuationRoundEnd && item.Next {
					if interrupt = item.Interrupt; test.calls == 1 {
						interrupt(reason)
					}
				}
			})
			summary, finish := summarizeLong(events), rescueFinish(events)
			if len(upstream.snapshot()) != test.calls || summary.text != test.text || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != "" || len(summary.usages) != 1 || summary.usages[0].InputTokens != 10 {
				t.Fatalf("上游 %d 次，%+v，结束事件 %+v", len(upstream.snapshot()), summary, finish)
			}
			failed := plainOfficialRun{progress: progress}.failed()
			var interrupted *ContinuationInterruptedError
			if !errors.As(failed.Err, &interrupted) || !errors.Is(failed.Err, reason) || !strings.Contains(failed.Stop, "续写第 2 轮被本服务结束（测试结束这一轮）") {
				t.Fatalf("进度 = %+v，期望写明第 2 轮被本服务结束", progress)
			}
		})
	}
}

// TestPlainOfficialFirstRoundUnchanged 第一轮以各种原因结束、不续写时，交给客户端的事件、请求说明与重新生成的次数都与没有能力码 91 的同一模型相同：官网编码只改
// 第一轮的请求体，不改第一轮失败时的处理（重新生成、交出错误换号、终止原因），也不附真实原因
func TestPlainOfficialFirstRoundUnchanged(t *testing.T) {
	stop := longFinishFrame(1, "", 10, 5, 15)
	malformed := `[[[null,10,null,"Malformed function call"]],null,[5,0,5]]`
	text := longTextFrame("正文", false)
	for name, streams := range map[string][]string{
		"写完":          {longStream(text, stop)},
		"思考加正文":       {longStream(longTextFrame("想", true), text, longFinishFrame(1, "", 10, 5, 25, 10))},
		"只有思考":        {longStream(longTextFrame("想", true), longFinishFrame(1, "", 10, 0, 20, 10))},
		"空回复":         {longStream(stop)},
		"有正文之后 other": {longStream(text, longFinishFrame(5, "", 10, 5, 15))},
		"没有正文就被安全拦截":  {longStream(longFinishFrame(3, "", 10, 0, 10))},
		"函数调用格式错误后重新生成":       {longStream(malformed), longStream(text, stop)},
		"有正文之后函数调用格式错误":       {longStream(text, malformed)},
		"没有正文就断流后重新生成":        {`[[`, longStream(text, stop)},
		"有正文之后断流":             {`[[` + text + `,`},
		"没有正文就流尾 400":         {regenStream(`[3,"Request contains an invalid argument."]`)},
		"有正文之后流尾 500":         {regenStream(`[13,"internal error"]`, text)},
		"写完之后流尾 500":          {regenStream(`[13,"internal error"]`, text, stop)},
		"函数调用之后流尾 429":        {regenStream(`[8,"quota"]`, longToolFrame("lookup"))},
		"max_tokens 没有 token": {longStream(text, longFinishFrame(2, "", 10, 5, 15))},
	} {
		t.Run(name, func(t *testing.T) {
			run := func(continued bool) string {
				model, defaults := plainOfficialModel(65536, continued)
				upstream := &longUpstream{literal: true, streams: streams}
				request := longRequest(model.ID, false)
				request.Config.MaxOutputTokens = plainOfficialMax(60000)
				notes := &noteRecorder{}
				ctx, budget := regenerationTestBudget(notes.context(context.Background()))
				events, err := longClient(t, upstream, model, defaults).Generate(ctx, request)
				dump := fmt.Sprintf("错误=%v", err)
				if err == nil {
					dump = buildPlainEventDump(longCollect(t, events))
				}
				calls := upstream.snapshot()
				if wire := plainOfficialWireOf(t, calls[0]); (wire.field46 != nil) != continued {
					t.Fatalf("能力码 91=%v 时的第一轮编码 = %+v", continued, wire)
				}
				notes.mu.Lock()
				defer notes.mu.Unlock()
				// 说明里的耗时按毫秒写，两次运行可能差几毫秒
				return officialPlainElapsed.ReplaceAllString(
					fmt.Sprintf("上游 %d 次，重新生成 %d 次\n%s\n说明 %q", len(calls), budget.Used(), dump, notes.notes), "耗时=X")
			}
			if got, want := run(true), run(false); got != want {
				t.Fatalf("按官网分段时：%s\n普通编码时：%s", got, want)
			}
		})
	}
}

// TestPlainOfficialSameAsLegacyLong 各种请求形态与上游结果下，不带前缀、最大输出 60000 的请求与抗截断关闭的 long- 同一请求逐字节、逐事件相同（各轮请求体、事件、
// 续写进度、请求日志说明与中断记录）：结构化输出、函数声明、必须调用工具、Google 内置工具、停止序列、历史以模型消息结尾、思考设置都照样分段，后续轮
// 沿用第一轮的这些内容（必须调用工具而客户端还没收到任何内容时的失败另见 legacy_handback_test.go）
func TestPlainOfficialSameAsLegacyLong(t *testing.T) {
	two := plainOfficialTwoRounds(22)
	declared := Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}}
	// required 按生成服务发送前的步骤建立工具契约（prepareToolRequest）：正文扣到第二轮的调用出现才交出
	required := func(request *GenerateRequest) {
		request.Tools = declared
		request.Tools.ToolConfig = ToolConfig{Mode: "required"}
		prepared, _, err := prepareToolRequest(*request)
		if err != nil {
			t.Fatal(err)
		}
		*request = prepared
	}
	for _, test := range []struct {
		name    string
		streams []string
		request func(*GenerateRequest)
		calls   int
		text    string
	}{
		{name: "普通对话", streams: two, calls: 2, text: "第一段第二段"},
		{name: "结构化输出", streams: two, calls: 2, text: "第一段第二段", request: func(request *GenerateRequest) {
			request.Config.ResponseMIMEType, request.Config.ResponseSchema = "application/json", json.RawMessage(`{"type":"string"}`)
		}},
		{name: "函数声明", streams: two, calls: 2, text: "第一段第二段", request: func(request *GenerateRequest) { request.Tools = declared }},
		{name: "必须调用工具", calls: 2, text: "第一段", request: required,
			streams: []string{two[0], longStream(longToolFrame("lookup"), longFinishFrame(1, "", 10, 5, 15))}},
		{name: "Google 内置工具", streams: two, calls: 2, text: "第一段第二段",
			request: func(request *GenerateRequest) { request.Tools = Tools{GoogleSearch: &GoogleSearchOptions{}} }},
		{name: "停止序列在第二轮命中", calls: 2, text: "第一段第二段", request: func(request *GenerateRequest) { request.Config.StopSequences = []string{"END"} },
			streams: []string{two[0], longStream(longTextFrame("第二段END之后", false), longFinishFrame(1, "", 10, 20000, 20010))}},
		{name: "停止序列跨轮命中", calls: 2, text: "第一段", request: func(request *GenerateRequest) { request.Config.StopSequences = []string{"END"} },
			streams: []string{
				longStream(longTextFrame("第一段E", false), longFinishFrame(22, "tok-1", 10, 32768, 32778)),
				longStream(longTextFrame("ND第二段", false), longFinishFrame(1, "", 10, 20000, 20010)),
			}},
		{name: "历史以模型消息结尾", streams: two, calls: 2, text: "第一段第二段", request: func(request *GenerateRequest) {
			request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: "前面写了一半"}}})
		}},
		{name: "思考强度", streams: two, calls: 2, text: "第一段第二段", request: func(request *GenerateRequest) { request.Config.ReasoningEffort = "high" }},
		{name: "后续轮的思考照常交出", calls: 2, text: "正文", streams: []string{
			longStream(longTextFrame("想一想", true), longFinishFrame(2, "tok-1", 10, 0, 32778, 32768)),
			longStream(longTextFrame("再想想", true), longTextFrame("正文", false), longFinishFrame(1, "", 10, 100, 200, 90)),
		}},
		{name: "第二轮带搜索来源", calls: 2, text: "第一段第二段", streams: []string{
			two[0], longStream(longTextFrame("第二段", false), longGroundingFrame(0, 3), longFinishFrame(1, "", 10, 5, 15)),
		}},
		{name: "第二轮被拦截", streams: []string{two[0], longStream(longTextFrame("半截", false), longFinishFrame(3, "", 10, 5, 15))}, calls: 2, text: "第一段半截"},
		{name: "第二轮断开", streams: []string{two[0], longStream(longTextFrame("半截", false))}, calls: 2, text: "第一段半截"},
		{name: "函数调用之后第二轮断开", streams: []string{
			longStream(longToolFrame("lookup"), longFinishFrame(22, "tok-1", 10, 32768, 32778)), longStream(longTextFrame("半截", false)),
		}, calls: 2, text: "半截"},
		{name: "第二轮发送失败", streams: two[:1], calls: 2, text: "第一段"},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := func(long bool) ([]string, string, []Event) {
				return officialPlainDump(t, officialPlainScenario{streams: test.streams, model: func(model *Model) {
					model.Capabilities["function_declarations"], model.Capabilities["google_search"] = true, true
				}, request: func(request *GenerateRequest) {
					if request.LongOutput = long; long {
						request.AntiTruncation, request.LongOutputDefaultTokens = legacyOptions(), 60000
					}
					request.Config.MaxOutputTokens, request.MinOutputTokens = plainOfficialMax(60000), 60000
					if test.request != nil {
						test.request(request)
					}
				}})
			}
			bodies, dump, events := run(false)
			legacyBodies, legacyDump, _ := run(true)
			if len(bodies) != test.calls || summarizeLong(events).text != test.text {
				t.Fatalf("上游 %d 次，%s，期望 %d 次、正文 %q", len(bodies), dump, test.calls, test.text)
			}
			if !slices.Equal(bodies, legacyBodies) {
				t.Fatalf("请求体与抗截断关闭的 long- 不同：\n得到 %q\n期望 %q", bodies, legacyBodies)
			}
			if dump != legacyDump {
				t.Fatalf("事件与抗截断关闭的 long- 不同：\n得到 %s\n期望 %s", dump, legacyDump)
			}
		})
	}
}

// TestPlainOfficialSkipNotReported 建不出计划时不报告原因、照普通请求发送（续写总量不超过 32768 的模型）；抗截断关闭的 long- 照旧报告一次
func TestPlainOfficialSkipNotReported(t *testing.T) {
	model, defaults := plainOfficialModel(32768, true)
	defaults.ContinuedOutputTokens = 32768
	for _, long := range []bool{false, true} {
		upstream := &longUpstream{literal: true, streams: []string{longStream(longTextFrame("答", false), longFinishFrame(1, "", 10, 5, 15))}}
		request := longRequest(model.ID, long)
		request.AntiTruncation, request.LongOutputDefaultTokens = legacyOptions(), 60000
		request.Config.MaxOutputTokens = plainOfficialMax(60000)
		_, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if want := (plainOfficialWire{max: float64(32768), root: 11, field11: float64(1)}); len(calls) != 1 || plainOfficialWireOf(t, calls[0]) != want {
			t.Fatalf("long-=%v：上游 %d 次，编码 %+v，期望普通编码", long, len(calls), plainOfficialWireOf(t, calls[0]))
		}
		reported := len(progress) == 1 && progress[0].Stage == ContinuationSkipped && strings.Contains(progress[0].Stop, "不超过官网续写的单轮上限")
		if long != reported || !long && len(progress) != 0 {
			t.Fatalf("long-=%v：进度 %+v", long, progress)
		}
	}
}

// TestPlainOfficialLeaseAndRateWindow 每一段在同一个租约上发送、各占一次账号每分钟名额（第二轮等窗口释放）；决定发第二轮之后租约才标记为续写租约（排空超时按续写的
// 绝对总时长上限），释放后清除。在 synctest 气泡里按假时钟走
func TestPlainOfficialLeaseAndRateWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 600 * time.Millisecond
		pool := newRateTestPool(t, window, 1, 1, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
		var lives []int
		var marked []bool
		upstream := &longUpstream{literal: true, streams: plainOfficialTwoRounds(22), send: func(ctx context.Context) {
			current, ok := AccountLeaseFromContext(ctx)
			if !ok {
				t.Error("发送时没有租约")
				return
			}
			if err := current.beginGenerationSend(indexTestModel); err != nil {
				t.Errorf("记发送: %v", err)
			}
			live, _, _, _ := rateSnapshot(pool, current.Account().ID)
			lives, marked = append(lives, live), append(marked, pool.LongOutputActive(longTestAccount))
		}}
		model, defaults := plainOfficialModel(32768, true)
		request := longRequest(model.ID, false)
		request.Config.MaxOutputTokens = plainOfficialMax(60000)
		startedAt := time.Now()
		summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, ContextWithAccountLease(context.Background(), lease), request)
		if len(calls) != 2 || calls[0].account != longTestAccount || calls[1].account != longTestAccount || summary.text != "第一段第二段" {
			t.Fatalf("上游 %d 次，%+v", len(calls), summary)
		}
		waited := slices.ContainsFunc(progress, func(item ContinuationProgress) bool { return item.Stage == ContinuationWaiting && item.Round == 2 })
		if elapsed := time.Since(startedAt); elapsed != window || !waited || !slices.Equal(lives, []int{1, 1}) {
			t.Fatalf("用时 %s，等待=%v，各轮发送后窗口内 %v 次，期望第二轮等窗口释放（正好 %s）", elapsed, waited, lives, window)
		}
		if !slices.Equal(marked, []bool{false, true}) {
			t.Fatalf("各轮发送时的续写租约标记 = %v，期望从第二轮起", marked)
		}
		if err := lease.Release(); err != nil || pool.LongOutputActive(longTestAccount) {
			t.Fatalf("释放后不应还有续写租约：%v", err)
		}
	})
}

// TestPlainOfficialUnreadableTail 自动打开内置工具（docs/auto-tools.md 附录 A28）：按官网分段、提前开了搜索的普通请求，第一轮只出现过读不出的结束原因、之后流尾
// 报错时不走 5.8 的退路（与按普通编码的请求相同，只发 1 次）；没有读不出的结束原因时照常去掉工具重发（对照）
func TestPlainOfficialUnreadableTail(t *testing.T) {
	const rejected = `[3,"Request contains an invalid argument."]`
	for _, test := range []struct {
		name  string
		raw   string
		calls int
	}{
		{name: "读不出的结束原因", raw: regenStream(rejected, `[[[null,{"x":1}]],null,[10,5,15]]`), calls: 1},
		{name: "对照", raw: autoTrailer(rejected), calls: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			setup := autoOfficialSetup()
			setup.prepare = func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: test.raw} }
			request := autoToolRequest(setup.model.ID, "网络搜索最新新闻")
			request.Config.MaxOutputTokens = plainOfficialMax(60000)
			got := autoFallbackRun2(t, request, setup, parityRound{}, autoAnswer("想", "答"))
			if got.err != nil || len(got.calls) != test.calls || autoWire6(t, got.calls[0]) != autoSearchWire {
				t.Fatalf("错误 %v，上游 %d 次，期望 %d 次", got.err, len(got.calls), test.calls)
			}
			if config := wireConfig(t, got.calls[0].body); len(config) != 46 || config[45] != float64(1) {
				t.Fatalf("这次发送应按官网分段编码：config=%v", config)
			}
		})
	}
}

// TestPlainOfficialHeldThoughtsAcrossRounds 自动打开内置工具扣住思考（非流式、这次发送没带工具）跨轮：第 1 轮只有思考就写满一段（22 带续写 token），第 2 轮思考加
// 正文；扣住的思考在正文到来时按原顺序放出，不丢、不重来、不兜底，上游 2 次
func TestPlainOfficialHeldThoughtsAcrossRounds(t *testing.T) {
	setup := autoOfficialSetup()
	setup.prepare = func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{
			0: longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 100, 0, 32868, 32768)),
			1: longStream(longTextFrame("再想", true), longTextFrame("正文", false), longFinishFrame(1, "", 100, 100, 300, 100)),
		}
	}
	request := autoToolRequest(setup.model.ID, "写一篇长文")
	request.Config.MaxOutputTokens = plainOfficialMax(60000)
	got := autoFallbackRun2(t, request, setup, parityRound{}, parityRound{})
	if summary := summarizeLong(got.events); got.err != nil || len(got.calls) != 2 || summary.reasoning != "想一想再想" || summary.text != "正文" ||
		got.budget.Used() != 0 {
		t.Fatalf("错误 %v，上游 %d 次，重新生成 %d 次，事件 %s", got.err, len(got.calls), got.budget.Used(), autoEventDigest(got.events))
	}
	var order []EventKind
	for _, event := range got.events {
		if event.Kind == EventReasoning || event.Kind == EventText {
			order = append(order, event.Kind)
		}
	}
	if !slices.Equal(order, []EventKind{EventReasoning, EventReasoning, EventText}) {
		t.Fatalf("事件顺序 = %v", order)
	}
}

// TestPlainOfficialBuildUnchanged 经 Build 发送的不变：能力码 91、目录单轮上限 32768、客户端 60000 时照旧截到 32768、只发一次，请求体与没有能力码 91 的同一模型
// 逐字节相同，不报告进度
func TestPlainOfficialBuildUnchanged(t *testing.T) {
	run := func(continued bool) string {
		model, defaults := plainOfficialModel(32768, continued)
		model.Capabilities["function_declarations"] = true
		request := longRequest(model.ID, false)
		request.Config.MaxOutputTokens = plainOfficialMax(60000)
		progress := 0
		setup := autoFallbackSetup{channel: "build", model: &model, defaults: &defaults, wrap: func(ctx context.Context) context.Context {
			return ContextWithContinuationObserver(ctx, func(ContinuationProgress) { progress++ })
		}}
		got := autoFallbackRun2(t, request, setup, autoAnswer("想", "答"))
		if got.err != nil || len(got.calls) != 1 || got.calls[0].build == nil || progress != 0 {
			t.Fatalf("错误 %v，上游 %d 次，进度 %d 次", got.err, len(got.calls), progress)
		}
		var config map[string]any
		if err := json.Unmarshal(got.calls[0].build["generationConfig"], &config); err != nil || config["maxOutputTokens"] != float64(32768) {
			t.Fatalf("generationConfig = %v（%v）", config, err)
		}
		return got.calls[0].raw
	}
	if got, want := run(true), run(false); got != want {
		t.Fatalf("请求体：\n%s\n%s", got, want)
	}
}

// TestPlainOfficialPlan 续写计划表：不带前缀的请求只在模型有能力码 91、客户端原值超过 32768 时建官网计划（总上限套用下限、封顶到 65536），排除条件与抗截断关闭的
// long- 相同；带前缀的请求与 PlainOfficialCandidate 为假的请求不建
func TestPlainOfficialPlan(t *testing.T) {
	single32768 := GenerationDefaults{MaxOutputTokens: 32768, ContinuedOutputTokens: 1048576}
	single65536 := GenerationDefaults{MaxOutputTokens: 65536, ContinuedOutputTokens: 1048576}
	excluded := func(change func(*GenerationDefaults)) GenerationDefaults {
		defaults := single32768
		change(&defaults)
		return defaults
	}
	request := func(clientMax int64, change func(*GenerateRequest)) GenerateRequest {
		value := GenerateRequest{MinOutputTokens: 60000}
		if clientMax != 0 {
			value.Config.MaxOutputTokens = &clientMax
		}
		if change != nil {
			change(&value)
		}
		return value
	}
	for _, test := range []struct {
		name      string
		request   GenerateRequest
		defaults  GenerationDefaults
		candidate bool
		// total 为计划的总上限，0 为不建计划
		total int64
	}{
		{name: "目录32768客户端60000", request: request(60000, nil), defaults: single32768, candidate: true, total: 60000},
		{name: "目录65536客户端32769由下限抬到60000", request: request(32769, nil), defaults: single65536, candidate: true, total: 60000},
		{name: "客户端超过65536", request: request(2000000, nil), defaults: single32768, candidate: true, total: 65536},
		{name: "单轮上限高于65536时为单轮上限", request: request(2000000, nil), candidate: true, total: 100000,
			defaults: GenerationDefaults{MaxOutputTokens: 100000, ContinuedOutputTokens: 1048576}},
		{name: "续写总量低于65536时为续写总量", request: request(2000000, nil), candidate: true, total: 40000,
			defaults: excluded(func(d *GenerationDefaults) { d.ContinuedOutputTokens = 40000 })},
		{name: "long- 的总上限不影响普通请求", request: request(2000000, func(r *GenerateRequest) { r.LongOutputDefaultTokens = 262144 }),
			defaults: single32768, candidate: true, total: 65536},
		{name: "客户端32768", request: request(32768, nil), defaults: single32768},
		{name: "小值由下限抬到60000", request: request(1000, nil), defaults: single65536},
		{name: "没给", request: request(0, nil), defaults: single32768},
		{name: "负值", request: request(-1, nil), defaults: single32768},
		{name: "没有能力码91", request: request(100000, nil), defaults: GenerationDefaults{MaxOutputTokens: 65536}, candidate: true},
		{name: "Interaction", request: request(60000, nil), defaults: excluded(func(d *GenerationDefaults) { d.InteractionStream = true }), candidate: true},
		{name: "图片模型", request: request(60000, nil), defaults: excluded(func(d *GenerationDefaults) { d.ImageRoute = true }), candidate: true},
		{name: "目录没有单轮上限", request: request(60000, nil), defaults: excluded(func(d *GenerationDefaults) { d.MaxOutputTokens = 0 }), candidate: true},
		{name: "续写总量不超过32768", request: request(60000, nil), defaults: excluded(func(d *GenerationDefaults) { d.ContinuedOutputTokens = 32768 }), candidate: true},
		{name: "语音", request: request(60000, func(r *GenerateRequest) { r.Config.SpeechConfig = &SpeechConfig{VoiceName: "Zephyr"} }),
			defaults: single32768, candidate: true},
		{name: "转写", request: request(60000, func(r *GenerateRequest) { r.Config.TranscriptionConfig = &TranscriptionConfig{} }),
			defaults: single32768, candidate: true},
		{name: "图片配置", request: request(60000, func(r *GenerateRequest) { r.Config.ImageConfig = &ImageConfig{} }), defaults: single32768, candidate: true},
		{name: "非文本输出", request: request(60000, func(r *GenerateRequest) { r.Config.ResponseModalities = []ResponseModality{ResponseModalityImage} }),
			defaults: single32768, candidate: true},
		{name: "结构化输出照样分段", request: request(60000, func(r *GenerateRequest) { r.Config.ResponseMIMEType = "application/json" }),
			defaults: single32768, candidate: true, total: 60000},
		{name: "Google 内置工具照样分段", request: request(60000, func(r *GenerateRequest) { r.Tools.GoogleSearch = &GoogleSearchOptions{} }),
			defaults: single32768, candidate: true, total: 60000},
		{name: "被开关去掉前缀的请求带着抗截断参数", request: request(60000, func(r *GenerateRequest) { r.AntiTruncation = legacyOptions() }),
			defaults: single32768, candidate: true, total: 60000},
		{name: "抗截断开着的long-", request: request(60000, func(r *GenerateRequest) { r.LongOutput, r.LongOutputDefaultTokens = true, 65536 }), defaults: single32768},
		{name: "full-", request: request(60000, func(r *GenerateRequest) { r.FullOutput, r.LongOutputDefaultTokens = true, 65536 }), defaults: single32768},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := PlainOfficialCandidate(test.request); got != test.candidate {
				t.Fatalf("PlainOfficialCandidate = %v，期望 %v", got, test.candidate)
			}
			plan, _ := newLegacyLongPlan(test.request, test.defaults, "plain-official-test")
			if test.total == 0 {
				if plan != nil {
					t.Fatalf("不应建计划：%+v", plan)
				}
				return
			}
			if want := (legacyLongPlan{official: true, model: "plain-official-test", total: test.total, roundLimit: 32768}); plan == nil || *plan != want {
				t.Fatalf("计划 = %+v，期望 %+v", plan, want)
			}
		})
	}
}

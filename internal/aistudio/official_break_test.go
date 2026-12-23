package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 抗截断第 6 步（官网续写模型的断点续写，docs/anti-truncation.md 3.11 与第 5 节“第 6 步”）的测试：能力码 91 的模型按官网续写计划发送，
// 某一轮中途断开、又允许救援时，从下一轮起本请求永久改用模拟续写的编码与规则。官网续写正常走完与普通请求逐字节不变见 official_plain_golden_test.go

// officialMidFrame 为官网续写编码下带一段正文的中间帧（没有结束原因）：token 不为空时候选 field 9 带续写凭证，output 大于 0 时帧带用量
// （frame[2]，[输入, 正文, 总量]）
func officialMidFrame(text, token string, input, output int64) string {
	candidate := `[[` + longPart(text, false) + `],"model"]`
	if token != "" {
		candidate += `,null,null,null,null,null,null,null,"` + token + `"`
	}
	frame := `[[[` + candidate + `]]`
	if output > 0 {
		frame += fmt.Sprintf(`,null,[%d,%d,%d]`, input, output, input+output)
	}
	return frame + `]`
}

// officialRun 为一次请求的结果：事件、假上游收到的请求、续写进度、请求说明（WARN）与中断记录
type officialRun struct {
	events   []Event
	calls    []longCall
	progress []ContinuationProgress
	notes    *noteRecorder
	record   *InterruptRecord
}

// runOfficial 发送请求（ctx 上另挂请求说明与中断记录）
func runOfficial(t *testing.T, client *Client, upstream *longUpstream, ctx context.Context, request GenerateRequest) officialRun {
	t.Helper()
	notes := &noteRecorder{}
	ctx, record, _ := recordContext(notes.context(ctx), "long")
	events, calls, progress := rescueRunRequest(t, client, upstream, ctx, request)
	return officialRun{events: events, calls: calls, progress: progress, notes: notes, record: record}
}

// officialRequest 为能力码 91 的模型上的 long- 请求（full 为真时只带 full-）：按官网续写计划发送（总上限 1048576，与 inputTokenLimit 相同）
func officialRequest(model string, full bool) GenerateRequest {
	request := longRequest(model, true)
	request.LongOutputDefaultTokens = 1048576
	if full {
		request.LongOutput, request.FullOutput = false, true
	}
	return request
}

// officialPrefixes 为 long- 与 full- 两组
var officialPrefixes = []struct {
	name string
	full bool
}{{"long-", false}, {"full-", true}}

// officialSwitchNote 为官网续写第 round 轮中途断开、之后改用模拟续写时写的说明（docs/anti-truncation.md 3.17 第 17 条）
func officialSwitchNote(round int, written int64) string {
	return fmt.Sprintf("自动续写 | 官网续写第 %d 轮中途断开，之后改用模拟续写 | 已写=%d token", round, written)
}

// assertOfficialWire 断言这次发送按官网续写编码：generation config field 46 为 1、省略根 field 11
func assertOfficialWire(t *testing.T, call longCall, label string) {
	t.Helper()
	config := wireConfig(t, call.body)
	if call.request.continuation == nil || len(config) != 46 || config[45] != float64(1) || len(call.body) > 10 && call.body[10] != nil {
		t.Fatalf("%s应按官网续写编码: %v", label, call.body)
	}
}

// assertSimulatedWire 断言这次发送按模拟续写编码（continuation 为 nil）：不写 generation config field 46、根 field 11 为 1、不带续写 token（根 field 17）
func assertSimulatedWire(t *testing.T, call longCall, label string) {
	t.Helper()
	config := wireConfig(t, call.body)
	if call.request.continuation != nil || len(config) >= 46 || len(call.body) <= 10 || call.body[10] != float64(1) || len(call.body) > 16 {
		t.Fatalf("%s应按模拟续写编码（不写 field 46、恢复根 field 11、没有续写 token）: %v", label, call.body)
	}
}

// assertContinuationContents 断言模拟续写的这一轮历史末尾是逐字等于已写正文的模型轮加续写提示（ContinuationPrompt 原文与结束标记那一句：官网续写计划
// 从第一段起就加了标记）
func assertContinuationContents(t *testing.T, call longCall, written string, label string) {
	t.Helper()
	contents := call.request.Contents
	count := len(contents)
	if count < 3 || contents[count-2].Role != RoleAssistant || len(contents[count-2].Parts) != 1 || contents[count-2].Parts[0].Text != written ||
		contents[count-1].Role != RoleUser || contents[count-1].Parts[0].Text != markedContinuationPrompt {
		t.Fatalf("%s的历史末尾应是已写正文 %q 的模型轮加续写提示: %+v", label, written, contents)
	}
}

// sameWireField 判断两次发送的根 field（index 从 0 计）逐字节相同
func sameWireField(t *testing.T, left, right longCall, index int) bool {
	t.Helper()
	field := func(body []any) string {
		if index >= len(body) {
			// 末尾没有值的项不发送（见 trimWireNil）：与写成 null 相同
			return "null"
		}
		encoded, err := json.Marshal(body[index])
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	return field(left.body) == field(right.body)
}

// TestOfficialBreakSwitchesToSimulated 第一轮（官网续写编码）交出正文后中途断流（判定表第 10、22 行），long- 与 full- 各一组：第 2 轮改用模拟续写的编码
// （continuation 为 nil：field 46 不写、field 11 恢复，没有续写 token），历史末尾是已写正文的模型轮加续写提示（argon 不在原生预填充名单里），思考降到
// 最低，单轮上限为目录单轮上限（65536，不再是官网的 32768）；安全必测第 7 条：safetySettings、tools（含 include_server_side_tool_invocations）与系统
// 指令与第一轮逐字节相同；用量按模拟方式合并（输入取之前的基准）；进度的方式写“模拟续写（官网续写中断后）”，接续方式为补用户消息；切换时写一行说明；
// recovery 带 official_break；中断记录的日志行记下中间帧带过续写凭证（只记帧序号）
func TestOfficialBreakSwitchesToSimulated(t *testing.T) {
	for _, prefix := range officialPrefixes {
		t.Run(prefix.name, func(t *testing.T) {
			model, defaults := longArgonModel()
			model.Capabilities["function_declarations"] = true
			model.Capabilities["google_search"] = true
			upstream := &longUpstream{streams: []string{
				longStream(officialMidFrame("第一段", "tok-mid", 100, 50)),
				longStream(longTextFrame("第二段。", false), longFinishFrame(1, "", 300, 20, 320)),
			}}
			request := officialRequest(model.ID, prefix.full)
			request.System = "系统指令"
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
			request.Tools = Tools{
				Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
				Google:    []string{"google_search"},
			}
			request.Config.ReasoningEffort = "high"
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			calls := run.calls
			if len(calls) != 2 {
				t.Fatalf("调用 %d 次，期望第一轮加 1 轮模拟续写", len(calls))
			}
			assertOfficialWire(t, calls[0], "第 1 轮")
			assertSimulatedWire(t, calls[1], "第 2 轮")
			assertContinuationContents(t, calls[1], "第一段", "第 2 轮")
			if limit := wireConfig(t, calls[0].body)[3]; limit != float64(32768) {
				t.Fatalf("第 1 轮的输出上限 = %v，期望官网续写的 32768", limit)
			}
			if limit := wireConfig(t, calls[1].body)[3]; limit != float64(65536) {
				t.Fatalf("第 2 轮的输出上限 = %v，期望目录单轮上限 65536", limit)
			}
			if calls[0].request.Config.ReasoningEffort != "high" || calls[1].request.Config.ReasoningEffort != "minimal" {
				t.Fatalf("思考：第 1 轮 %q、第 2 轮 %q，期望第 2 轮降到最低", calls[0].request.Config.ReasoningEffort, calls[1].request.Config.ReasoningEffort)
			}
			for _, index := range []int{2, 5, 6, 13} {
				if !sameWireField(t, calls[0], calls[1], index) {
					t.Fatalf("根 field %d 应与第一轮逐字节相同:\n%v\n%v", index+1, calls[0].body, calls[1].body)
				}
			}
			summary := summarizeLong(run.events)
			if summary.text != "第一段第二段。" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
				t.Fatalf("汇总 = %+v", summary)
			}
			if prefix.full {
				if kinds := fmt.Sprint(rescueKinds(run.events)); kinds != "[text text usage finish]" {
					t.Fatalf("full- 的事件顺序 = %s，期望合并后一次放出", kinds)
				}
			}
			if len(summary.usages) != 1 || summary.usages[0].InputTokens != 100 || summary.usages[0].OutputTokens != 70 || summary.usages[0].TotalTokens != 170 {
				t.Fatalf("合并用量 = %+v，期望输入取第一轮 100、正文 50+20、总量 150+20", summary.usages)
			}
			ends := roundEnds(run.progress)
			if len(ends) != 2 || !ends[0].Next || ends[0].Mode != ContinuationSimulatedAfterOfficial || ends[0].Prefill != ContinuationPrefillPrompt ||
				ends[0].Trigger != "interrupted" || ends[0].RoundFinish != "流中断（流结束前没有完成帧）" || ends[1].Next || ends[1].Round != 2 ||
				ends[1].Mode != ContinuationSimulatedAfterOfficial {
				t.Fatalf("每轮进度 = %+v", ends)
			}
			if result := rescueResult(run.progress); result.Result != "recovered" || result.Recovery != "recovered:interrupted;official_break" ||
				result.Round != 2 || result.Mode != ContinuationSimulatedAfterOfficial {
				t.Fatalf("结果 = %+v", result)
			}
			if count := run.notes.count("之后改用模拟续写"); count != 1 || run.notes.count(officialSwitchNote(1, 50)) != 1 {
				t.Fatalf("切换说明 = %v，期望恰好一行", run.notes.notes)
			}
			lines := interruptLines(run.notes)
			if len(lines) != 1 || !strings.Contains(lines[0], "阶段=首轮") || !strings.Contains(lines[0], "中间帧续写凭证=有（第 1 帧）") ||
				!strings.Contains(lines[0], "下一步="+ContinuationSimulatedAfterOfficial+"第 2 轮") || strings.Contains(lines[0], "tok-mid") {
				t.Fatalf("中断记录日志行 = %v", lines)
			}
			if text := run.record.String(); text != "1.f=no_finish_frame,d,v9,t0;2.r=stop,d,v20,t0" {
				t.Fatalf("中断记录 = %q", text)
			}
		})
	}
}

// TestOfficialBreakNativePrefill 原生预填充名单里的能力码 91 模型：切换后的救援轮按现有原生预填充规则原样以已写正文的模型轮结尾（不加续写提示）；
// 上游以 400 拒绝时在这一轮内改补用户消息重发并记住；近期被拒过的模型切换后直接补用户消息
func TestOfficialBreakNativePrefill(t *testing.T) {
	const native = "gemini-3.1-pro-preview"
	forgetPrefillRejection(t, native)
	model, defaults := longArgonModel()
	model.ID = native
	streams := func() []string {
		return []string{longStream(longTextFrame("第一段", false)), longStream(longTextFrame("第二段。", false), longFinishFrame(1, "", 30, 5, 35))}
	}
	upstream := &longUpstream{streams: streams()}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(native, false))
	if len(run.calls) != 2 {
		t.Fatalf("调用 %d 次", len(run.calls))
	}
	assertSimulatedWire(t, run.calls[1], "原生预填充的第 2 轮")
	contents := run.calls[1].request.Contents
	if last := contents[len(contents)-1]; len(contents) != 2 || last.Role != RoleAssistant || last.Parts[0].Text != "第一段" {
		t.Fatalf("原生预填充应原样以已写正文的模型轮结尾: %+v", contents)
	}
	if ends := roundEnds(run.progress); len(ends) != 2 || ends[0].Prefill != ContinuationPrefillNative || ends[0].Mode != ContinuationSimulatedAfterOfficial {
		t.Fatalf("每轮进度 = %+v", ends)
	}
	if summary := summarizeLong(run.events); summary.text != "第一段第二段。" || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}

	// 发送时上游拒绝以模型轮结尾：这一轮内改补用户消息重发，记住这个模型
	rejected := &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported."}
	upstream = &longUpstream{streams: []string{streams()[0], "", streams()[1]}, errs: map[int]error{1: rejected}}
	run = runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(native, false))
	if len(run.calls) != 3 || !prefillRecentlyRejected(ChannelPlayground, native, time.Now()) {
		t.Fatalf("调用 %d 次，期望被拒后在这一轮内补用户消息重发并记住", len(run.calls))
	}
	assertSimulatedWire(t, run.calls[2], "补用户消息重发的第 2 轮")
	assertContinuationContents(t, run.calls[2], "第一段", "补用户消息重发的第 2 轮")
	if summary := summarizeLong(run.events); summary.text != "第一段第二段。" || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}

	// 近期被拒过：切换后直接补用户消息
	upstream = &longUpstream{streams: streams()}
	run = runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(native, false))
	assertContinuationContents(t, run.calls[1], "第一段", "近期被拒过的模型的第 2 轮")
	if ends := roundEnds(run.progress); len(ends) != 2 || ends[0].Prefill != ContinuationPrefillPrompt {
		t.Fatalf("每轮进度 = %+v", ends)
	}
}

// TestOfficialBreakAfterSwitchStaysSimulated 切换之后不再切回官网续写：模拟续写的救援轮写出一段（不少于 64 字节，不算同一位置反复断）后再断一次
// （另一类断流：流尾 500）仍按模拟续写发下一轮，历史末尾的模型轮含之前全部已写正文（官网续写各轮也累计）；之后的轮次写各自的方式
func TestOfficialBreakAfterSwitchStaysSimulated(t *testing.T) {
	model, defaults := longArgonModel()
	second := strings.Repeat("第二段", 8)
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一段", false)),
		regenStream(`[13,"internal error"]`, usageTextFrame(second, 400, 30)),
		longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 500, 10, 510)),
	}}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
	if len(run.calls) != 3 {
		t.Fatalf("调用 %d 次", len(run.calls))
	}
	assertOfficialWire(t, run.calls[0], "第 1 轮")
	assertSimulatedWire(t, run.calls[1], "第 2 轮")
	assertSimulatedWire(t, run.calls[2], "第 3 轮")
	assertContinuationContents(t, run.calls[2], "第一段"+second, "第 3 轮")
	ends := roundEnds(run.progress)
	if len(ends) != 3 || ends[0].Mode != ContinuationSimulatedAfterOfficial || ends[1].Mode != ContinuationRescueBreak || ends[1].Prefill != ContinuationPrefillPrompt ||
		ends[2].Next {
		t.Fatalf("每轮进度 = %+v", ends)
	}
	if result := rescueResult(run.progress); result.Recovery != "recovered:interrupted,interrupted;official_break" {
		t.Fatalf("结果 = %+v", result)
	}
	if run.notes.count("之后改用模拟续写") != 1 {
		t.Fatalf("切换说明只写一次: %v", run.notes.notes)
	}
	// 中间帧续写凭证只在官网续写编码的这一轮记：切换后的救援轮（解码器不读续写 token）再断时不写这个字段
	lines := interruptLines(run.notes)
	if len(lines) != 2 || !strings.Contains(lines[0], "阶段=首轮") || !strings.Contains(lines[0], "中间帧续写凭证=无") ||
		!strings.Contains(lines[1], "阶段=救援轮") || strings.Contains(lines[1], "中间帧续写凭证") {
		t.Fatalf("中断记录日志行 = %v", lines)
	}
}

// TestOfficialBreakThoughtOnly 第一轮（官网续写编码）只交出了思考就断流：按原思考配置不带模型轮重发（判定表第 10 行 S=0），同样改用模拟续写的编码，
// 输出上限为目录单轮上限；只交出了思考就以 stop 结束（判定表第 3 行，思考耗尽重发）：同样改用模拟续写，不带模型轮、思考降到最低、输出上限等于第一轮
// 实际发送的上限（官网续写第 0 轮的 32768）
func TestOfficialBreakThoughtOnly(t *testing.T) {
	model, defaults := longArgonModel()
	for _, test := range []struct {
		name, first, effort string
		limit               float64
	}{
		{name: "只交出思考后断流", first: longStream(longTextFrame("想一想", true)), effort: "high", limit: 65536},
		{name: "只交出思考就 stop", first: longStream(longTextFrame("想一想", true), longFinishFrame(1, "", 10, 0, 410, 400)), effort: "minimal", limit: 32768},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{test.first, longStream(longTextFrame("正文。", false), longFinishFrame(1, "", 10, 5, 15))}}
			request := officialRequest(model.ID, false)
			request.Config.ReasoningEffort = "high"
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			if len(run.calls) != 2 {
				t.Fatalf("调用 %d 次", len(run.calls))
			}
			assertSimulatedWire(t, run.calls[1], "第 2 轮")
			if contents := run.calls[1].request.Contents; len(contents) != 1 || run.calls[1].request.Config.ReasoningEffort != test.effort ||
				wireConfig(t, run.calls[1].body)[3] != test.limit {
				t.Fatalf("第 2 轮应不带模型轮、思考为 %s、输出上限为 %v: %+v %v", test.effort, test.limit, contents, run.calls[1].body)
			}
			if ends := roundEnds(run.progress); len(ends) != 2 || ends[0].Prefill != ContinuationPrefillPlain || ends[0].Mode != ContinuationSimulatedAfterOfficial {
				t.Fatalf("每轮进度 = %+v", ends)
			}
			if result := rescueResult(run.progress); !strings.HasSuffix(result.Recovery, ";official_break") || result.Result != "recovered" {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

// TestOfficialBreakBeforeDelivery 第一轮交出前（D=否）断流：仍按现有交出前的规则在同账号重发，重发的第一轮仍按官网续写编码，不改用模拟续写、不写切换说明
func TestOfficialBreakBeforeDelivery(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		longStream(),
		longStream(longTextFrame("正文", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	ctx, _ := regenerationTestBudget(context.Background())
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, ctx, officialRequest(model.ID, false))
	if len(run.calls) != 2 {
		t.Fatalf("调用 %d 次", len(run.calls))
	}
	assertOfficialWire(t, run.calls[0], "第一次发送")
	assertOfficialWire(t, run.calls[1], "交出前重发")
	if summary := summarizeLong(run.events); summary.text != "正文" || summary.finishes[0] != "stop" || run.notes.count("之后改用模拟续写") != 0 ||
		rescueResult(run.progress).Recovery != "" {
		t.Fatalf("汇总 = %+v 说明 = %v 结果 = %+v", summary, run.notes.notes, rescueResult(run.progress))
	}
}

// TestOfficialBreakStructuredOutput 结构化输出：官网续写计划原本允许，中途断开后改成模拟续写同样救不了，long- 与 full- 各一组：不发模拟救援轮，交出已写
// 内容、按 max_tokens 结束（标没写完），provider_finish_reason 照实际中断原因（断流为 interrupted、异常结束为原结束原因），recovery 带 official_break，
// 不写切换说明；中断记录的日志行记下中间帧没有带过续写凭证
func TestOfficialBreakStructuredOutput(t *testing.T) {
	for _, prefix := range officialPrefixes {
		for _, test := range []struct {
			name, first, provider, recovery string
		}{
			{name: "断流", first: longStream(longTextFrame(`{"items":["a",`, false)), provider: ProviderReasonInterrupted, recovery: "partial:interrupted;official_break"},
			{name: "other", first: longStream(longTextFrame(`{"items":["a",`, false), longFinishFrame(5, "", 10, 5, 15)), provider: "other", recovery: "partial:other;official_break"},
		} {
			t.Run(prefix.name+test.name, func(t *testing.T) {
				model, defaults := longArgonModel()
				upstream := &longUpstream{streams: []string{test.first, longStream(longTextFrame(`"b"]}`, false), longFinishFrame(1, "", 10, 5, 15))}}
				request := officialRequest(model.ID, prefix.full)
				request.Config.ResponseMIMEType = "application/json"
				run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
				summary, finish := summarizeLong(run.events), rescueFinish(run.events)
				if len(run.calls) != 1 || summary.text != `{"items":["a",` || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" || finish.ProviderReason != test.provider {
					t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(run.calls), summary, finish)
				}
				assertOfficialWire(t, run.calls[0], "第 1 轮")
				if result := rescueResult(run.progress); result.Result != "partial" || result.Recovery != test.recovery || result.Stop != "结构化输出" {
					t.Fatalf("结果 = %+v", result)
				}
				if run.notes.count("之后改用模拟续写") != 0 {
					t.Fatalf("不应写切换说明: %v", run.notes.notes)
				}
				if lines := interruptLines(run.notes); len(lines) != 1 || !strings.Contains(lines[0], "中间帧续写凭证=无") {
					t.Fatalf("中断记录日志行 = %v", lines)
				}
			})
		}
	}
}

// TestOfficialBreakInputLimit 模拟续写的救援轮把已写正文作为输入发回上游：超过账号输入上限（按 429 或 400 返回）时按现有 InputTokenLimitError 停止、体面
// 结束（不换号、不从头重来，不再发下一轮）；按配置返回错误时返回 *AntiTruncationFailedError（long- 非流式只写日志、full- 照流内错误处理账号状态一次）
func TestOfficialBreakInputLimit(t *testing.T) {
	model, defaults := longArgonModel()
	for _, limitErr := range []*RPCError{
		{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "The input token count exceeds the maximum number of tokens allowed 131072"},
		{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "The input token count (1100000) exceeds the maximum number of tokens allowed (1048576)."},
	} {
		t.Run(fmt.Sprint(limitErr.StatusCode), func(t *testing.T) {
			newUpstream := func() *longUpstream {
				return &longUpstream{streams: []string{longStream(longTextFrame("很长的已写正文", false)), "", "不应再发"}, errs: map[int]error{1: limitErr}}
			}
			upstream := newUpstream()
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
			summary, finish := summarizeLong(run.events), rescueFinish(run.events)
			if len(run.calls) != 2 || summary.text != "很长的已写正文" || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != ProviderReasonInterrupted {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(run.calls), summary, finish)
			}
			assertSimulatedWire(t, run.calls[1], "超限的第 2 轮")
			failed := rescueFailed(run.progress)
			if len(failed) != 1 || failed[0].Round != 2 || !failed[0].Sending || !strings.Contains(failed[0].Stop, "续写后的输入超过账号输入上限") ||
				!InputTokenLimitError(failed[0].Err) || failed[0].Mode != ContinuationSimulatedAfterOfficial {
				t.Fatalf("失败进度 = %+v", failed)
			}
			if result := rescueResult(run.progress); result.Result != "partial" || !strings.HasPrefix(result.Recovery, "partial:interrupted,") ||
				!strings.HasSuffix(result.Recovery, ";official_break") {
				t.Fatalf("结果 = %+v", result)
			}
			for _, prefix := range officialPrefixes {
				upstream = newUpstream()
				request := officialRequest(model.ID, prefix.full)
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
				run = runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
				summary := summarizeLong(run.events)
				// full- 扣住的已写内容丢掉；long- 的正文已经边写边交出（非流式由协议层累积，收到错误时丢掉）
				var antiFailed *AntiTruncationFailedError
				if len(run.calls) != 2 || prefix.full && summary.text != "" || len(summary.finishes) != 0 || len(summary.errs) != 1 ||
					!errors.As(summary.errs[0], &antiFailed) || !InputTokenLimitError(antiFailed.Cause) {
					t.Fatalf("%s 按配置返回错误：调用=%d 汇总=%+v", prefix.name, len(run.calls), summary)
				}
				if failed := rescueFailed(run.progress); len(failed) != 1 || failed[0].LogOnly == prefix.full {
					t.Fatalf("%s 失败进度 = %+v", prefix.name, failed)
				}
				if result := rescueResult(run.progress); result.Result != "failed" || !strings.HasSuffix(result.Recovery, ";official_break") {
					t.Fatalf("%s 结果 = %+v", prefix.name, result)
				}
			}
		})
	}
}

// TestOfficialBreakAfterFunctionCall 官网续写在交出客户端函数调用的一轮之后照样接着写，之后中途断开：模拟续写的模型轮放不进已交出的调用，不改用模拟续写，
// 体面结束。这一轮以错误中断（断流）时 Generate 改按 stop，原因挂在 TrailingError 上；这一轮以 other、malformed_response 等完成帧结束（没有错误）时
// 照实际原因按 max_tokens 结束、不挂 TrailingError（与“完成帧为其他非 stop 原因时原样交出”一致）
func TestOfficialBreakAfterFunctionCall(t *testing.T) {
	for _, test := range []struct {
		name     string
		second   string
		finish   string
		provider string
		trailing bool
		recovery string
	}{
		{
			name: "断流", second: longStream(longTextFrame("调用之后的正文", false)),
			finish: "stop", trailing: true, recovery: "partial:extend,interrupted;official_break",
		},
		{
			name: "other 结束", second: longStream(longTextFrame("调用之后的正文", false), longFinishFrame(5, "", 10, 5, 15)),
			finish: "max_tokens", provider: "other", recovery: "partial:extend,other;official_break",
		},
		{
			name: "malformed_response 结束", second: longStream(longTextFrame("调用之后的正文", false), longFinishFrame(19, "", 10, 5, 15)),
			finish: "max_tokens", provider: ProviderReasonMalformedResponse, recovery: "partial:extend,malformed_response;official_break",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := longArgonModel()
			model.Capabilities["function_declarations"] = true
			request := officialRequest(model.ID, false)
			request.Tools = guardTools("auto", "", false)
			upstream := &longUpstream{streams: []string{
				longStream(guardCallFrame, longFinishFrame(22, "tok-1", 100, 50, 150)),
				test.second,
				longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
			}}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(run.events), rescueFinish(run.events)
			if len(run.calls) != 2 || summary.tools != 1 || summary.text != "调用之后的正文" || len(summary.errs) != 0 || finish.FinishReason != test.finish ||
				finish.ProviderReason != test.provider || (finish.TrailingError != nil) != test.trailing {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(run.calls), summary, finish)
			}
			if result := rescueResult(run.progress); result.Recovery != test.recovery || result.Stop != officialBreakAfterCallStop {
				t.Fatalf("结果 = %+v", result)
			}
			if run.notes.count("之后改用模拟续写") != 0 {
				t.Fatalf("不应写切换说明: %v", run.notes.notes)
			}
		})
	}
}

// TestOfficialBreakAfterMedia 官网续写在交出媒体输出的一轮之后照样接着写，之后中途断开：与交出函数调用相同，不改用模拟续写，体面结束；只交出过媒体输出、没有
// 函数调用时不改按 stop，照实际中断原因结束（max_tokens + interrupted）
func TestOfficialBreakAfterMedia(t *testing.T) {
	model, defaults := longArgonModel()
	media := `[[[[[[null,null,["image/png","aGVsbG8="]]],"model"]]]]`
	upstream := &longUpstream{streams: []string{
		longStream(media, longFinishFrame(22, "tok-1", 100, 50, 150)),
		longStream(longTextFrame("媒体之后的正文", false)),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
	summary, finish := summarizeLong(run.events), rescueFinish(run.events)
	if len(run.calls) != 2 || len(eventsOfKind(run.events, EventMedia)) != 1 || summary.text != "媒体之后的正文" || len(summary.errs) != 0 ||
		finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || finish.TrailingError != nil {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(run.calls), summary, finish)
	}
	if result := rescueResult(run.progress); result.Recovery != "partial:extend,interrupted;official_break" || result.Stop != officialBreakAfterCallStop {
		t.Fatalf("结果 = %+v", result)
	}
	if run.notes.count("之后改用模拟续写") != 0 {
		t.Fatalf("不应写切换说明: %v", run.notes.notes)
	}
}

// TestOfficialBreakSafetyRules 上游拦截、策略提示帧与 MALFORMED_RESPONSE 在官网计划上与切换后都照判定表（long- 与 full- 各一组）：
// 官网续写编码的这一轮（含第一轮）被拦截时改用模拟续写断点续写（记 official_break）；策略提示帧嫌疑后断流按第 21 行结束、不改用模拟续写（不记
// official_break）；切换后的救援轮被拦截同样断点续写，出现策略提示帧按第 21 行结束；官网续写编码的这一轮以 MALFORMED_RESPONSE 结束时改用模拟续写续写恰好 1 轮（不加任何说明），再次
// 出现按 malformed_response 结束；切换后第一次出现 MALFORMED_RESPONSE 同样续写 1 轮
func TestOfficialBreakSafetyRules(t *testing.T) {
	policy := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	broken := longStream(longTextFrame("第一段", false))
	malformed := longStream(longTextFrame("第一段", false), longFinishFrame(19, "", 10, 5, 15))
	for _, prefix := range officialPrefixes {
		for _, test := range []struct {
			name           string
			streams        []string
			calls          int
			text           string
			finish         string
			provider       string
			result         string
			recovery       string
			switched       bool
			officialRounds int // 使用官网续写编码的轮次数，0 表示默认 1 轮
		}{
			{
				name: "官网续写的这一轮被拦截改为也救", streams: []string{
					longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
					longStream(longTextFrame("第二段", false), longFinishFrame(3, "", 10, 5, 15)),
					longStream(longTextFrame("第三段。\n[[END]]", false), longFinishFrame(1, "", 10, 5, 15)),
				},
				calls: 3, text: "第一段第二段第三段。", finish: "stop", result: "recovered", recovery: "recovered:extend,safety;official_break",
				switched: true, officialRounds: 2,
			},
			{
				name: "官网续写第一轮被拦截改为也救", streams: []string{
					longStream(longTextFrame("第一段", false), longFinishFrame(8, "", 10, 5, 15)),
					longStream(longTextFrame("第二段。\n[[END]]", false), longFinishFrame(1, "", 10, 5, 15)),
				},
				calls: 2, text: "第一段第二段。", finish: "stop", result: "recovered", recovery: "recovered:prohibited_content;official_break",
				switched: true,
			},
			{
				name: "官网续写的这一轮策略提示帧后断流", streams: []string{longStream(policy...)},
				calls: 1, text: "甲乙丙", finish: "max_tokens", provider: ProviderReasonPolicyFrame, result: "partial", recovery: "partial:policy_frame",
			},
			{
				name: "切换后的救援轮被拦截改为也救", streams: []string{broken,
					longStream(longTextFrame("第二段", false), longFinishFrame(3, "", 10, 5, 15)),
					longStream(longTextFrame("第三段。\n[[END]]", false), longFinishFrame(1, "", 10, 5, 15)),
				},
				calls: 3, text: "第一段第二段第三段。", finish: "stop", result: "recovered", recovery: "recovered:interrupted,safety;official_break", switched: true,
			},
			{
				name: "切换后的救援轮出现策略提示帧", streams: []string{broken, longStream(append(policy, longFinishFrame(1, "", 10, 5, 15))...)},
				calls: 2, text: "第一段甲乙丙", finish: "max_tokens", provider: ProviderReasonPolicyFrame, result: "partial",
				recovery: "partial:interrupted,policy_frame;official_break", switched: true,
			},
			{
				name: "官网续写的这一轮 MALFORMED_RESPONSE 两次", streams: []string{malformed, longStream(longTextFrame("第二段", false), longFinishFrame(19, "", 10, 5, 15)), "不应再发"},
				calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonMalformedResponse, result: "partial",
				recovery: "partial:malformed_response,malformed_response;official_break,same_cause", switched: true,
			},
			{
				name: "切换后第一次 MALFORMED_RESPONSE", streams: []string{
					broken, longStream(longTextFrame("第二段", false), longFinishFrame(19, "", 10, 5, 15)),
					longStream(longTextFrame("第三段。\n[[END]]", false), longFinishFrame(1, "", 10, 5, 15)),
				},
				calls: 3, text: "第一段第二段第三段。", finish: "stop", result: "recovered", recovery: "recovered:interrupted,malformed_response;official_break",
				switched: true,
			},
		} {
			t.Run(prefix.name+test.name, func(t *testing.T) {
				model, defaults := longArgonModel()
				upstream := &longUpstream{streams: test.streams, literal: true}
				run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, prefix.full))
				summary, finish := summarizeLong(run.events), rescueFinish(run.events)
				if len(run.calls) != test.calls || summary.text != test.text || len(summary.errs) != 0 || finish.FinishReason != test.finish ||
					finish.ProviderReason != test.provider || finish.TrailingError != nil {
					t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(run.calls), summary, finish)
				}
				if result := rescueResult(run.progress); result.Result != test.result || result.Recovery != test.recovery {
					t.Fatalf("结果 = %+v", result)
				}
				if switched := run.notes.count("之后改用模拟续写") == 1; switched != test.switched {
					t.Fatalf("切换说明 = %v，期望切换=%v", run.notes.notes, test.switched)
				}
				officialRounds := 1
				if test.officialRounds > 0 {
					officialRounds = test.officialRounds
				}
				for index, call := range run.calls[1:] {
					round := index + 2
					if test.switched && round > officialRounds {
						assertSimulatedWire(t, call, fmt.Sprintf("第 %d 轮", round))
						if !sameWireField(t, run.calls[0], call, 5) {
							t.Fatalf("切换后的救援轮不应加任何说明: %v", call.body)
						}
					}
				}
			})
		}
	}
}

// TestFrameDecoderMidToken 官网续写编码时记下第一个带续写 token 的中间帧（没有结束原因的帧）的序号，不按官网续写编码时不记（只作观测）
func TestFrameDecoderMidToken(t *testing.T) {
	decode := func(decoder *FrameDecoder, frames ...string) {
		t.Helper()
		_ = DecodeGenerateStream(strings.NewReader(longStream(frames...)), decoder, func(Event) error { return nil })
	}
	decoder := &FrameDecoder{continuable: true}
	decode(decoder, longTextFrame("甲", false), officialMidFrame("乙", "tok-a", 0, 0), officialMidFrame("丙", "tok-b", 0, 0), longFinishFrame(22, "tok-c", 10, 5, 15))
	if state := decoder.finishState(); !state.official || state.midToken != 2 || state.token != "tok-c" {
		t.Fatalf("结束状态 = %+v，期望官网续写编码、第 2 帧带过凭证", state)
	}
	decoder = &FrameDecoder{continuable: true}
	decode(decoder, longTextFrame("甲", false), longFinishFrame(22, "tok-c", 10, 5, 15))
	if state := decoder.finishState(); !state.official || state.midToken != 0 {
		t.Fatalf("只有完成帧带凭证时中间帧应记为没有: %+v", state)
	}
	decoder = NewFrameDecoder()
	decode(decoder, officialMidFrame("乙", "tok-a", 0, 0))
	if state := decoder.finishState(); state.official || state.midToken != 0 {
		t.Fatalf("不按官网续写编码时不记: %+v", state)
	}
}

// TestOfficialBreakTerminalRoundBody 第 2 轮的响应体在切换后的第 3 轮发送之前关闭（官网续写的轮次与切换后的轮次一样只关一次）
func TestOfficialBreakTerminalRoundBody(t *testing.T) {
	model, defaults := longArgonModel()
	second := &onceCloseRecorder{Reader: strings.NewReader(longStream(longTextFrame("第二段", false)))}
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 10, 100, 110)), "", longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 10, 5, 15))},
		bodies:  map[int]io.ReadCloser{1: second},
	}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
	if len(run.calls) != 3 || second.closes != 1 {
		t.Fatalf("调用=%d 第 2 轮响应体关闭 %d 次", len(run.calls), second.closes)
	}
	assertSimulatedWire(t, run.calls[2], "第 3 轮")
	assertContinuationContents(t, run.calls[2], "第一段第二段", "第 3 轮")
}

// TestOfficialBreakFullHeld full- 落在官网续写计划上：第一轮中途断开、改用模拟续写之后照样扣住，切换后的救援轮写完之前不放出任何事件，写完时连同用量
// 与结束事件一次放出
func TestOfficialBreakFullHeld(t *testing.T) {
	model, defaults := longArgonModel()
	reader, writer := io.Pipe()
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("第一段", false)), ""}, bodies: map[int]io.ReadCloser{1: reader}}
	events, err := longClient(t, upstream, model, defaults).Generate(context.Background(), officialRequest(model.ID, true))
	if err != nil {
		t.Fatal(err)
	}
	// 先等第 2 轮发出再写管道（第 2 轮在第一轮的流读完后就发出，不依赖这次写入）：没有切换时这里 5 秒内以等待超时失败，不会卡在没有读端的写入上
	waitFor(t, "切换后的救援轮开始发送", func() bool { return len(upstream.snapshot()) == 2 })
	if _, err := io.WriteString(writer, "[["+longTextFrame("第二段", false)+","); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		t.Fatalf("切换后的救援轮写完之前不应放出任何事件: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := io.WriteString(writer, longTextFrame("写完。", false)+","+longFinishFrame(1, "", 10, 5, 15)+"]]"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	got := longCollect(t, events)
	// 救援轮开头的正文先扣住比对接缝，放行时并成一段
	if kinds := fmt.Sprint(rescueKinds(got)); kinds != "[text text usage finish]" {
		t.Fatalf("事件顺序 = %s", kinds)
	}
	if summary := summarizeLong(got); summary.text != "第一段第二段写完。" || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}
	assertSimulatedWire(t, upstream.snapshot()[1], "切换后的救援轮")
}

// TestOfficialBreakSwitchedExtend 切换后的延长轮（3.11.2 表第 8 行，按模拟续写的停止与延长规则；之后不再切回）：切换后的救援轮以 max_tokens 写满目录单轮
// 上限（65536），下一轮是模拟续写的延长轮：模拟编码（不写 field 46、恢复根 field 11、不带续写 token），历史末尾是之前全部已写正文的模型轮加续写提示，输出上限为
// min(目录单轮上限, 总上限 − 已计入的输出)，方式为“模拟续写（官网续写中断后）”；完成帧候选 field 9 带续写 token 时同样不读（不按官网续写转入下一轮）。用量按模拟方式
// 合并（输入取官网续写第一轮的基准）
func TestOfficialBreakSwitchedExtend(t *testing.T) {
	for _, token := range []string{"", "tok-x"} {
		t.Run("token="+token, func(t *testing.T) {
			model, defaults := longArgonModel()
			upstream := &longUpstream{streams: []string{
				longStream(officialMidFrame("第一段", "", 100, 50)),
				longStream(longTextFrame("第二段", false), longFinishFrame(2, token, 300, 65536, 65836)),
				longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 400, 10, 410)),
			}}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
			if len(run.calls) != 3 {
				t.Fatalf("调用 %d 次，期望第一轮、切换后的救援轮与 1 轮延长轮", len(run.calls))
			}
			assertOfficialWire(t, run.calls[0], "第 1 轮")
			assertSimulatedWire(t, run.calls[1], "切换后的救援轮")
			assertSimulatedWire(t, run.calls[2], "切换后的延长轮")
			assertContinuationContents(t, run.calls[2], "第一段第二段", "切换后的延长轮")
			if limit := wireConfig(t, run.calls[2].body)[3]; limit != float64(65536) {
				t.Fatalf("延长轮的输出上限 = %v，期望 min(65536, 总上限 − 已计入的输出) = 65536", limit)
			}
			summary := summarizeLong(run.events)
			if summary.text != "第一段第二段第三段。" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
				t.Fatalf("汇总 = %+v", summary)
			}
			if len(summary.usages) != 1 || summary.usages[0].InputTokens != 100 || summary.usages[0].OutputTokens != 50+65536+10 ||
				summary.usages[0].TotalTokens != 150+65536+10 {
				t.Fatalf("合并用量 = %+v，期望按模拟方式合并（输入取第一轮 100）", summary.usages)
			}
			ends := roundEnds(run.progress)
			if len(ends) != 3 || ends[0].Trigger != "interrupted" || ends[0].Mode != ContinuationSimulatedAfterOfficial ||
				ends[1].Trigger != "extend" || !ends[1].Next || ends[1].Mode != ContinuationSimulatedAfterOfficial || ends[1].Prefill != ContinuationPrefillPrompt ||
				ends[1].RoundFinish != "max_tokens" || ends[2].Next {
				t.Fatalf("每轮进度 = %+v", ends)
			}
			if result := rescueResult(run.progress); result.Result != "recovered" || result.Recovery != "recovered:interrupted,extend;official_break" ||
				result.Mode != ContinuationSimulatedAfterOfficial {
				t.Fatalf("结果 = %+v", result)
			}
			if run.notes.count("之后改用模拟续写") != 1 {
				t.Fatalf("切换说明只写一次: %v", run.notes.notes)
			}
		})
	}
}

// TestOfficialBreakSwitchedThoughtCapped 切换后的轮次只有思考就以 max_tokens 结束：按模拟续写的停止规则（本轮没有新的正文）照上游结束，不发延长轮
// （不按官网续写的“没有续写 token”停止，也不按总上限停止）
func TestOfficialBreakSwitchedThoughtCapped(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		longStream(officialMidFrame("第一段", "", 100, 50)),
		longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 300, 0, 65836, 65536)),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
	if len(run.calls) != 2 {
		t.Fatalf("调用 %d 次，期望切换后只有思考就写满单轮上限时不发延长轮", len(run.calls))
	}
	assertSimulatedWire(t, run.calls[1], "切换后的救援轮")
	summary := summarizeLong(run.events)
	if summary.text != "第一段" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("汇总 = %+v", summary)
	}
	if ends := roundEnds(run.progress); len(ends) != 2 || ends[1].Next || ends[1].Stop != "本轮没有新的正文（思考占满单轮上限），不续写" {
		t.Fatalf("每轮进度 = %+v，期望按模拟续写的停止规则（本轮没有新的正文）结束", ends)
	}
	if result := rescueResult(run.progress); result.Recovery != "recovered:interrupted;official_break" || result.Finish != "max_tokens" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestOfficialBreakCodeExecutionHistory 官网续写编码的这一轮同样累计代码执行片段（3.11.2 表第 1 行）：第一轮依次交出正文、代码、执行结果、正文后中途断开，
// 切换后救援轮的模型轮按片段构造（正文、代码、结果、正文，都不带签名），能照常编码
func TestOfficialBreakCodeExecutionHistory(t *testing.T) {
	model, defaults := longArgonModel()
	codePart := `[null,null,null,null,null,null,null,[1,"print(1)"],null,null,null,null,null,null,"sig-code"]`
	resultPart := `[null,null,null,null,null,null,null,null,[1,"1"]]`
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("先算一下", false), `[[[[[`+codePart+`,`+resultPart+`],"model"]]]]`, longTextFrame("结果是", false)),
		longStream(longTextFrame(" 1。", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
	if len(run.calls) != 2 {
		t.Fatalf("调用 %d 次", len(run.calls))
	}
	assertSimulatedWire(t, run.calls[1], "切换后的救援轮")
	contents := run.calls[1].request.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || contents[2].Role != RoleUser || contents[2].Parts[0].Text != markedContinuationPrompt {
		t.Fatalf("救援轮的对话 = %+v", contents)
	}
	parts := contents[1].Parts
	if len(parts) != 4 || parts[0].Text != "先算一下" || parts[1].ExecutableCode == nil || parts[1].ExecutableCode.Code != "print(1)" ||
		parts[2].CodeExecutionResult == nil || parts[2].CodeExecutionResult.Output != "1" || parts[3].Text != "结果是" {
		t.Fatalf("模型轮应按片段构造（正文、代码、结果、正文）: %+v", parts)
	}
	for index, part := range parts {
		if part.ThoughtSignature != "" {
			t.Fatalf("模型轮第 %d 个片段不应带签名: %+v", index, part)
		}
	}
	if _, err := EncodeGenerateContentRequest(run.calls[1].request, defaults, RequestContext{}); err != nil {
		t.Fatalf("按片段构造的模型轮应能编码: %v", err)
	}
	if summary := summarizeLong(run.events); summary.text != "先算一下结果是 1。" || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}
}

// TestOfficialBreakNonContinuableError 官网续写计划上以不可续写的错误结束的一轮（不发救援轮，按错误体面结束）：交出正文后的流尾 429、401（判定表第 14a 行，第 7 步
// 之前体面结束）与“交出正文后以 other 结束、之后流尾 429 或 504”（第 7 行的情形被不可续写的错误拦下）都是官网续写中途断开，recovery 带 official_break（第 22 行）；
// 模拟续写计划上的流尾 429 不带。对照：没有完成帧的流尾 504（第 12 行）续写 1 轮，从这一轮起改用模拟续写（recovered:timeout;official_break）
func TestOfficialBreakNonContinuableError(t *testing.T) {
	const quota = `[8,"Resource has been exhausted (e.g. check quota)."]`
	text := longTextFrame("第一段", false)
	for _, test := range []struct {
		name, first, recovery string
		plain                 bool
	}{
		{name: "交出后流尾 429", first: regenStream(quota, text), recovery: "partial:4xx;official_break"},
		{name: "交出后流尾 401", first: regenStream(`[16,"Request had invalid authentication credentials."]`, text), recovery: "partial:4xx;official_break"},
		{name: "other 之后流尾 429", first: regenStream(quota, text, longFinishFrame(5, "", 10, 5, 15)), recovery: "partial:4xx;official_break"},
		{name: "22 之后流尾 429", first: regenStream(quota, text, longFinishFrame(22, "tok-1", 10, 5, 15)), recovery: "partial:4xx;official_break"},
		{
			name: "other 之后流尾 504", first: regenStream(`[4,"Deadline expired before operation could complete."]`, text, longFinishFrame(5, "", 10, 5, 15)),
			recovery: "partial:timeout;official_break",
		},
		{name: "模拟续写计划的流尾 429", first: regenStream(quota, text), recovery: "partial:4xx", plain: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := longArgonModel()
			request := officialRequest(model.ID, false)
			if test.plain {
				model, defaults = longPlainModel("plain-test")
				request = longRequest(model.ID, true)
				request.LongOutputDefaultTokens = 356
			}
			upstream := &longUpstream{streams: []string{test.first, longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))}}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, finish := summarizeLong(run.events), rescueFinish(run.events)
			if len(run.calls) != 1 || summary.text != "第一段" || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != ProviderReasonInterrupted {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(run.calls), summary, finish)
			}
			if result := rescueResult(run.progress); result.Result != "partial" || result.Recovery != test.recovery {
				t.Fatalf("结果 = %+v，期望 recovery=%s", result, test.recovery)
			}
			if run.notes.count("之后改用模拟续写") != 0 {
				t.Fatalf("不应写切换说明: %v", run.notes.notes)
			}
		})
	}
	t.Run("交出后流尾 504 续写 1 轮", func(t *testing.T) {
		model, defaults := longArgonModel()
		upstream := &longUpstream{streams: []string{
			regenStream(`[4,"Deadline expired before operation could complete."]`, text),
			longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
		summary := summarizeLong(run.events)
		if len(run.calls) != 2 || summary.text != "第一段接着写完。" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
			t.Fatalf("调用=%d 汇总=%+v", len(run.calls), summary)
		}
		assertSimulatedWire(t, run.calls[1], "第 2 轮")
		if result := rescueResult(run.progress); result.Result != "recovered" || result.Recovery != "recovered:timeout;official_break" {
			t.Fatalf("结果 = %+v", result)
		}
		if run.notes.count("之后改用模拟续写") != 1 {
			t.Fatalf("应写一行切换说明: %v", run.notes.notes)
		}
	})
}

// TestOfficialBreakEstimatedUsage 官网续写的延长轮一发出就流尾 500（没有任何帧、没有用量），之后改用模拟续写救回：这一轮的用量只有本地估算的输出，按模拟方式
// 并入（保留官网续写第一轮的输入与总量基准），最终用量的输入不是 0
func TestOfficialBreakEstimatedUsage(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 100, 32000, 32100)),
		regenStream(`[13,"internal error"]`),
		longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 40000, 10, 40010)),
	}}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), officialRequest(model.ID, false))
	if len(run.calls) != 3 {
		t.Fatalf("调用 %d 次", len(run.calls))
	}
	assertOfficialWire(t, run.calls[1], "官网续写的第 2 轮")
	assertSimulatedWire(t, run.calls[2], "切换后的救援轮")
	summary := summarizeLong(run.events)
	if summary.text != "第一段第三段。" || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}
	if len(summary.usages) != 1 || summary.usages[0].InputTokens != 100 || summary.usages[0].OutputTokens != 32010 || summary.usages[0].TotalTokens != 32110 {
		t.Fatalf("合并用量 = %+v，期望输入保留第一轮的 100、正文 32000+10、总量 32100+10", summary.usages)
	}
	if result := rescueResult(run.progress); result.Recovery != "recovered:extend,interrupted;official_break" {
		t.Fatalf("结果 = %+v", result)
	}
}

package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 抗截断关闭（ANTI_TRUNCATION_ENABLED=false，AntiTruncationOptions.Disabled）时 long- 与第 2 步之前逐字节相同的对照测试（docs/anti-truncation.md
// 3.2.3、第 5 节第 8 步）：下面的 TestLegacy* 是第 2 步之前（第 1 步提交 27251b9）的 continuation_test.go、continuation_merge_test.go、
// continuation_admission_test.go 里的 long- 测试原样搬来（只把请求换成抗截断关闭的 long- 请求、把计划与接缝换成冻结的 legacy 实现），
// 断言的正文、上游请求体、进度与结束事件都是那时的。另有几项补充（legacy 不加结束标记、不发救援轮、经 Build 按普通请求、完成帧后流尾报错照普通请求），
// 以及与那时不同的两处（策略提示帧嫌疑不发延长轮，官网续写中途出错、没有用量的一轮保留输入）

// legacyOptions 为抗截断关闭时生成服务填写的抗截断参数
func legacyOptions() *AntiTruncationOptions {
	return &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, Disabled: true}
}

// legacyRequest 与 longRequest 相同，long 为真时另带抗截断关闭的参数
func legacyRequest(model string, long bool) GenerateRequest {
	request := longRequest(model, long)
	if long {
		request.AntiTruncation = legacyOptions()
	}
	return request
}

// legacyEndsWithUser 判断模拟续写的请求以补上的用户消息结尾（第 2 步之前的写法：PrefillContinuationPrompt）
func legacyEndsWithUser(request GenerateRequest) bool {
	count := len(request.Contents)
	return count > 0 && request.Contents[count-1].Role == RoleUser && len(request.Contents[count-1].Parts) > 0 &&
		request.Contents[count-1].Parts[0].Text == PrefillContinuationPrompt
}

// TestLegacyOfficialContinuationEncoding 为第 2 步之前（27251b9 的 continuation_test.go）的 TestOfficialContinuationEncoding 原样搬来、按抗截断关闭的 long- 请求跑：官网续写的编码：generation config field 46 为 1、根 field 11 省略，第 N 轮的输出上限为
// min(总上限, (N+1)×32768)，续写轮带根 field 17 的续写 token；第一轮末尾的 null 不发，没有系统提示与工具时根数组到 field 5（WAA proof）为止；
// 不续写的请求仍是 11 项、field 11 为 1、没有 field 46
func TestLegacyOfficialContinuationEncoding(t *testing.T) {
	_, defaults := longArgonModel()
	request := legacyRequest("argon-test", false)
	plain, err := EncodeGenerateContentRequest(request, defaults, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	var wire []any
	if err := json.Unmarshal(plain, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire) != 11 || wire[10] != float64(1) || len(wireConfig(t, wire)) >= 46 || wireConfig(t, wire)[3] != float64(65536) {
		t.Fatalf("普通请求应保持 11 项、field 11 为 1、没有续写字段: %s", plain)
	}
	for _, test := range []struct {
		round  int
		token  string
		total  int64
		length int
		limit  float64
	}{
		{round: 0, total: 1048576, length: 5, limit: 32768},
		{round: 2, token: "tok-2", total: 1048576, length: 17, limit: 98304},
		{round: 1, token: "tok-1", total: 40000, length: 17, limit: 40000},
	} {
		request.continuation = &officialContinuation{round: test.round, token: test.token, total: test.total}
		raw, err := EncodeGenerateContentRequest(request, defaults, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		var body []any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		config := wireConfig(t, body)
		if len(body) != test.length || len(body) > 10 && body[10] != nil || len(config) != 46 || config[45] != float64(1) || config[3] != test.limit {
			t.Fatalf("第 %d 轮编码不对: %s", test.round, raw)
		}
		if test.token != "" && body[16] != test.token {
			t.Fatalf("第 %d 轮应在根 field 17 带续写 token: %s", test.round, raw)
		}
	}
}

// TestLegacyOfficialContinuationRounds 为第 2 步之前（27251b9 的 continuation_test.go）的 TestOfficialContinuationRounds 原样搬来、按抗截断关闭的 long- 请求跑：官网续写在同一账号上连发三轮：第二、三轮带上一轮最近的续写 token、累计上限递增、省略根 field 11；
// 各轮正文接成一条流，用量与结束事件只在最后发一次（输入取最后一轮，正文累加，总量为最后一轮总量加之前各轮的输出）
func TestLegacyOfficialContinuationRounds(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		longStream(`[[[[[`+longPart("第一段", false)+`],"model"],null,null,null,null,null,null,null,"tok-early"]]]`, longFinishFrame(22, "tok-1", 100, 32000, 32100)),
		longStream(longTextFrame("第二段", false), longFinishFrame(2, "tok-2", 100, 32768, 32868)),
		longStream(longTextFrame("第三段", false), longFinishFrame(1, "", 100, 100, 200)),
	}}
	client := longClient(t, upstream, model, defaults)
	summary, calls, progress := runLong(t, client, upstream, context.Background(), legacyRequest(model.ID, true))
	if len(calls) != 3 || summary.text != "第一段第二段第三段" || len(summary.errs) != 0 {
		t.Fatalf("调用=%d 正文=%q 错误=%v，期望三轮接成一条", len(calls), summary.text, summary.errs)
	}
	for index, want := range []struct {
		token string
		limit float64
	}{{"", 32768}, {"tok-1", 65536}, {"tok-2", 98304}} {
		body := calls[index].body
		config := wireConfig(t, body)
		if len(body) > 10 && body[10] != nil || config[45] != float64(1) || config[3] != want.limit || calls[index].account != longTestAccount {
			t.Fatalf("第 %d 轮请求不对: %v", index+1, body)
		}
		if want.token == "" && len(body) != 5 || want.token != "" && (len(body) != 17 || body[16] != want.token) {
			t.Fatalf("第 %d 轮续写 token 不对: %v", index+1, body)
		}
	}
	if len(summary.usages) != 1 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("用量=%v 结束=%v，期望各一次且结束为 stop", summary.usages, summary.finishes)
	}
	if usage := summary.usages[0]; usage.InputTokens != 100 || usage.OutputTokens != 32000+32768+100 || usage.TotalTokens != 200+32000+32768 {
		t.Fatalf("合并用量 = %+v", usage)
	}
	ends := roundEnds(progress)
	if len(ends) != 3 || !ends[0].Next || !ends[1].Next || ends[2].Next || ends[0].Mode != ContinuationOfficial ||
		ends[0].RoundFinish != "continuation" || ends[1].RoundFinish != "max_tokens" || ends[2].Output != 32000+32768+100 {
		t.Fatalf("每轮进度 = %+v", ends)
	}
}

// TestLegacyOfficialContinuationStops 为第 2 步之前（27251b9 的 continuation_test.go）的 TestOfficialContinuationStops 原样搬来、按抗截断关闭的 long- 请求跑（总上限改为 LONG_OUTPUT_MAX_TOKENS，所有者 12-23）：官网续写到总上限（40000）时第二轮按 max_tokens 照常结束；终止原因 22 没有续写 token 时
// 不报错，按 max_tokens 结束；总上限不超过 32768 时按普通请求发送（与不带 long- 逐字节相同）
func TestLegacyOfficialContinuationStops(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("前", false), longFinishFrame(2, "tok-1", 10, 32768, 32778)),
		longStream(longTextFrame("后", false), longFinishFrame(2, "tok-2", 10, 7232, 7242)),
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 40000
	summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 || wireConfig(t, calls[1].body)[3] != float64(40000) || summary.text != "前后" ||
		len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d 正文=%q 结束=%v，期望第二轮按总上限 40000 结束", len(calls), summary.text, summary.finishes)
	}

	upstream = &longUpstream{streams: []string{longStream(longTextFrame("只有一轮", false), longFinishFrame(22, "", 10, 5, 15))}}
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), legacyRequest(model.ID, true))
	if len(calls) != 1 || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" ||
		len(roundEnds(progress)) != 1 || !strings.Contains(roundEnds(progress)[0].Stop, "没有续写 token") {
		t.Fatalf("22 没有 token: 调用=%d %+v %+v", len(calls), summary, progress)
	}

	small := int64(20000)
	for _, long := range []bool{false, true} {
		upstream = &longUpstream{streams: []string{longStream(longTextFrame("短", false), longFinishFrame(2, "tok", 10, 5, 15))}}
		request := legacyRequest(model.ID, long)
		request.Config.MaxOutputTokens, request.LongOutputDefaultTokens = &small, small
		_, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != 1 || len(calls[0].body) != 11 || calls[0].body[10] != float64(1) || wireConfig(t, calls[0].body)[3] != float64(20000) {
			t.Fatalf("long=%v 总上限不超过 32768 时应按普通请求发送: %v", long, calls)
		}
	}
}

// TestLegacySimulatedContinuationSeam 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationSeam 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写：第一轮以 max_tokens 结束且有正文时把已输出的正文作为模型轮接在历史末尾、补一条请模型接着写的
// 用户消息再发一轮（输出上限为剩余总量与单轮上限中较小的，思考按最低）；新一轮开头与已输出正文末尾重复的部分去掉，新一轮的思考不输出；
// 合并用量的输入取第一轮
func TestLegacySimulatedContinuationSeam(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	first := "开头的一段。the quick brown fox jumps over"
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("先想想", true), longTextFrame(first, false), longFinishFrame(2, "", 50, 90, 160, 20)),
		longStream(longTextFrame("再想一遍", true), longTextFrame("the quick brown ", false), longTextFrame("fox jumps over the lazy dog.", false),
			longFinishFrame(1, "", 400, 20, 430, 10)),
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 370
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 {
		t.Fatalf("调用 %d 次，期望 2", len(calls))
	}
	if want := first + " the lazy dog."; summary.text != want || summary.reasoning != "先想想" {
		t.Fatalf("正文=%q 思考=%q，期望去掉接缝处重复、只保留第一轮的思考", summary.text, summary.reasoning)
	}
	second := calls[1].request
	contents := second.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || contents[1].Parts[0].Text != first ||
		contents[2].Role != RoleUser || contents[2].Parts[0].Text != PrefillContinuationPrompt {
		t.Fatalf("第二轮历史 = %+v", contents)
	}
	if second.Config.MaxOutputTokens == nil || *second.Config.MaxOutputTokens != 100 || second.Config.ReasoningEffort != "minimal" || calls[1].account != longTestAccount {
		t.Fatalf("第二轮设置 = %+v", second.Config)
	}
	if len(summary.usages) != 1 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("用量=%v 结束=%v", summary.usages, summary.finishes)
	}
	if usage := summary.usages[0]; usage.InputTokens != 50 || usage.OutputTokens != 110 || usage.ReasoningTokens != 30 || usage.TotalTokens != 160+30 {
		t.Fatalf("合并用量 = %+v", usage)
	}
	ends := roundEnds(progress)
	if len(ends) != 2 || !ends[0].Next || ends[0].Prefill != ContinuationPrefillPrompt || ends[0].RoundOutput != 110 || ends[1].Output != 140 || ends[0].Mode != ContinuationSimulated {
		t.Fatalf("每轮进度 = %+v", ends)
	}
}

// TestLegacySimulatedContinuationNativePrefill 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationNativePrefill 原样搬来、按抗截断关闭的 long- 请求跑：能原生预填充的模型原样以模型轮结尾发送；上游仍以 400 拒绝时改为补用户消息重发这一轮
func TestLegacySimulatedContinuationNativePrefill(t *testing.T) {
	model, defaults := longPlainModel("gemini-3-flash-preview")
	forgetPrefillRejection(t, model.ID)
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
			"",
			longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
		},
		errs: map[int]error{1: &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}},
	}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 3 || summary.text != "第一段第二段" || len(summary.errs) != 0 {
		t.Fatalf("调用=%d 正文=%q 错误=%v", len(calls), summary.text, summary.errs)
	}
	if contents := calls[1].request.Contents; len(contents) != 2 || contents[1].Role != RoleAssistant {
		t.Fatalf("原生预填充应以模型轮结尾: %+v", contents)
	}
	if contents := calls[2].request.Contents; len(contents) != 3 || contents[2].Role != RoleUser || contents[2].Parts[0].Text != PrefillContinuationPrompt {
		t.Fatalf("被拒绝后应补用户消息重发: %+v", contents)
	}
	sending := 0
	for _, item := range progress {
		if item.Stage == ContinuationSending && item.Round == 2 {
			sending++
		}
	}
	if ends := roundEnds(progress); len(ends) != 2 || ends[0].Prefill != ContinuationPrefillNative || sending != 2 {
		t.Fatalf("进度 = %+v", progress)
	}
}

// TestLegacySimulatedContinuationStopRules 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationStopRules 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写不续写的情形：自然结束、本轮有工具调用、本轮只有思考、本轮上限已由总上限决定、
// 总上限不超过单轮上限（与最大输出相同的普通请求逐字节相同）、不带 long-（以 max_tokens 结束也只发一次）
func TestLegacySimulatedContinuationStopRules(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	type outcome struct {
		calls  int
		finish string
	}
	for _, test := range []struct {
		name string
		long bool
		// single 为模型的单轮上限（0 为 longPlainModel 的 100）
		single  int64
		total   int64
		limit   *int64
		streams []string
		want    outcome
		stop    string
	}{
		{name: "自然结束", long: true, total: 356, streams: []string{longStream(longTextFrame("完", false), longFinishFrame(1, "", 10, 5, 15))},
			want: outcome{1, "stop"}, stop: "上游结束"},
		{name: "工具调用", long: true, total: 356, streams: []string{longStream(longTextFrame("查一下", false), longToolFrame("lookup"), longFinishFrame(2, "", 10, 100, 110))},
			want: outcome{1, "max_tokens"}, stop: "工具调用"},
		{name: "只有思考", long: true, total: 356, streams: []string{longStream(longTextFrame("一直在想", true), longFinishFrame(2, "", 10, 0, 110, 100))},
			want: outcome{1, "max_tokens"}, stop: "没有新的正文"},
		{name: "到总上限", long: true, single: 8192, total: 12288, streams: []string{
			longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 8192, 8202)),
			// 第二轮的上限已由总上限决定（4096）：以 max_tokens 结束就不再续写，即使上游报告的输出（3000）还没到总上限
			longStream(longTextFrame("二", false), longFinishFrame(2, "", 10, 3000, 3010)),
		}, want: outcome{2, "max_tokens"}, stop: "总上限"},
		{name: "不带 long-", long: false, total: 356, streams: []string{longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110))},
			want: outcome{1, "max_tokens"}},
	} {
		upstream := &longUpstream{streams: test.streams}
		defaults := defaults
		if test.single > 0 {
			defaults.MaxOutputTokens = test.single
		}
		request := legacyRequest(model.ID, test.long)
		request.LongOutputDefaultTokens = test.total
		summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != test.want.calls || len(summary.finishes) != 1 || summary.finishes[0] != test.want.finish || len(summary.usages) != 1 {
			t.Fatalf("%s: 调用=%d 结束=%v 用量=%v，期望 %+v", test.name, len(calls), summary.finishes, summary.usages, test.want)
		}
		ends := roundEnds(progress)
		if test.stop == "" && len(ends) != 0 || test.stop != "" && (len(ends) != test.want.calls || !strings.Contains(ends[len(ends)-1].Stop, test.stop)) {
			t.Fatalf("%s: 进度 = %+v，期望不续写原因含 %q", test.name, ends, test.stop)
		}
		if test.name == "到总上限" && *calls[1].request.Config.MaxOutputTokens != 4096 {
			t.Fatalf("第二轮输出上限 = %d，期望剩余的 4096", *calls[1].request.Config.MaxOutputTokens)
		}
	}
	// 总上限不超过单轮上限：只发一轮，请求体与客户端给出同样上限的普通请求相同
	limit := int64(80)
	var bodies [2][]any
	for index, long := range []bool{false, true} {
		upstream := &longUpstream{streams: []string{longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 80, 90))}}
		request := legacyRequest(model.ID, long)
		request.Config.MaxOutputTokens, request.LongOutputDefaultTokens = &limit, limit
		_, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != 1 {
			t.Fatalf("long=%v: 调用 %d 次", long, len(calls))
		}
		bodies[index] = calls[0].body
	}
	if left, right := fmt.Sprint(bodies[0]), fmt.Sprint(bodies[1]); left != right {
		t.Fatalf("不续写的 long- 请求应与普通请求逐字节相同:\n%s\n%s", left, right)
	}
}

// TestLegacyLongOutputRoundFailure 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputRoundFailure 原样搬来、按抗截断关闭的 long- 请求跑：第二轮起发送失败：不报错，已输出的正文完整保留，按 max_tokens 结束并带第一轮的用量（非流式由此
// 拿到全部已输出的内容，流式有用量）；第一轮失败与普通请求相同，以该错误结束
func TestLegacyLongOutputRoundFailure(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	unavailable := &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "unavailable"}
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("已经输出", false), longFinishFrame(2, "", 10, 100, 110))},
		errs:    map[int]error{1: unavailable},
	}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 || summary.text != "已经输出" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d %+v，期望保留已输出正文、不报错、按 max_tokens 结束", len(calls), summary)
	}
	if len(summary.usages) != 1 || summary.usages[0].InputTokens != 10 || summary.usages[0].OutputTokens != 100 || summary.usages[0].TotalTokens != 110 {
		t.Fatalf("用量 = %+v，期望第一轮的用量一次", summary.usages)
	}
	failed := false
	for _, item := range progress {
		failed = failed || item.Stage == ContinuationFailed && item.Round == 2 && item.Sending && errors.Is(item.Err, unavailable) &&
			strings.Contains(item.Stop, "发送失败，按 max_tokens 结束")
	}
	if !failed {
		t.Fatalf("进度应报告第 2 轮发送失败（带原错误）: %+v", progress)
	}

	// 第一轮失败：与不带 long- 的请求相同，以该错误结束
	upstream = &longUpstream{errs: map[int]error{0: unavailable}}
	client := longClient(t, upstream, model, defaults)
	if _, err := client.Generate(context.Background(), request); !errors.Is(err, unavailable) {
		t.Fatalf("第一轮发送失败应原样返回错误，得到 %v", err)
	}
	upstream = &longUpstream{streams: []string{`[[` + longTextFrame("第一轮", false)}}
	summary, _, _ = runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if summary.text != "第一轮" || len(summary.errs) != 1 || len(summary.finishes) != 0 {
		t.Fatalf("第一轮输出中断应以错误结束: %+v", summary)
	}
}

// TestLegacyLongOutputRoundStreamError 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputRoundStreamError 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写后续轮次开头的正文先扣住比对接缝：这一轮输出中途出错（帧解析失败）时，扣住的正文照样交给
// 客户端，接着按 max_tokens 结束、带合并用量（这一轮按已收到的输出估算），不报错
func TestLegacyLongOutputRoundStreamError(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一轮的正文。", false), longFinishFrame(2, "", 10, 100, 110)),
		`[[` + longTextFrame("第二轮已收到的正文", false) + `,{"broken"`,
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 || summary.text != "第一轮的正文。第二轮已收到的正文" || len(summary.errs) != 0 ||
		len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d %+v，期望第二轮已收到的正文照样输出并按 max_tokens 结束", len(calls), summary)
	}
	if len(summary.usages) != 1 || summary.usages[0].InputTokens != 10 || summary.usages[0].OutputTokens <= 100 {
		t.Fatalf("用量 = %+v，期望第一轮用量加上第二轮按已收到的输出估算的正文", summary.usages)
	}
	failed := false
	for _, item := range progress {
		failed = failed || item.Stage == ContinuationFailed && item.Round == 2 && !item.Sending && item.Err != nil &&
			strings.Contains(item.Stop, "输出中断")
	}
	if !failed {
		t.Fatalf("进度应报告第 2 轮输出中断: %+v", progress)
	}
}

// TestLegacyLongOutputInputLimitStops 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputInputLimitStops 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写把已输出的正文发回上游：部分账号的输入上限（131072，按 429 返回）在续写轮被超过时
// 不报错，按 max_tokens 结束并带合并用量
func TestLegacyLongOutputInputLimitStops(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	capErr := &RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message: "The input token count exceeds the maximum number of tokens allowed 131072",
	}
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110)),
			longStream(longTextFrame("二", false), longFinishFrame(2, "", 150, 100, 250)),
		},
		errs: map[int]error{2: capErr},
	}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 1000
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 3 || summary.text != "一二" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d %+v，期望第 3 轮输入超限时按 max_tokens 结束", len(calls), summary)
	}
	if len(summary.usages) != 1 || summary.usages[0].OutputTokens != 200 || summary.usages[0].InputTokens != 10 {
		t.Fatalf("用量 = %+v，期望前两轮合并", summary.usages)
	}
	stopped := false
	for _, item := range progress {
		stopped = stopped || item.Stage == ContinuationFailed && item.Round == 3 && strings.Contains(item.Stop, "输入超过账号输入上限")
	}
	if !stopped {
		t.Fatalf("进度应报告输入超限停止: %+v", progress)
	}
}

// TestLegacyLongOutputSameLeaseAndRateWindow 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputSameLeaseAndRateWindow 原样搬来、按抗截断关闭的 long- 请求跑：续写的每一轮都在同一个租约上发送（不换号），各计入该账号的每分钟上限；窗口已满时
// 先等窗口释放（报告等待进度）再发下一轮。
// 在 synctest 气泡里按假时钟走：第 1 轮的发送到第 2 轮发送、第 3 轮准入时一定还在 600ms 的窗口里，第 3 轮正好在它过期时发出。
// 原先按墙钟计，第 1 轮发送之后停顿超过约 600ms 时它已出窗口，窗口内的发送数成了 [1 1 2]、第 3 轮不用等，CI 上会偶发失败。
// 气泡里假时钟不会自己走，第 1、2 轮会记在同一时刻、一起出窗口（发送数 [1 2 1]），分不出第 3 轮等的是哪一次发送：
// 假上游每次发送后让假时钟前进 1ms（确定的假时间，不是余量），发送数要正好是 [1 2 2]，用时正好是窗口加第 3 轮发送后的 1ms
func TestLegacyLongOutputSameLeaseAndRateWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 600 * time.Millisecond
		pool := newRateTestPool(t, window, 2, 2,
			indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()), indexTestAccount("b@example.com", BenefitTierFree, indexTestCatalog()))
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
		defer func() { _ = lease.Release() }()
		model, defaults := longPlainModel("plain-test")
		// lives 为每轮发送（与 WorkerProtectedTransport 一样经租约记一次发送）之后账号窗口内的发送数
		var lives []int
		upstream := &longUpstream{
			streams: []string{
				longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(longTextFrame("二", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(longTextFrame("三", false), longFinishFrame(1, "", 10, 5, 15)),
			},
			send: func(ctx context.Context) {
				if current, ok := AccountLeaseFromContext(ctx); ok {
					if err := current.beginGenerationSend(indexTestModel); err != nil {
						t.Errorf("记发送: %v", err)
					}
					live, _, _, _ := rateSnapshot(pool, current.Account().ID)
					lives = append(lives, live)
				}
				time.Sleep(time.Millisecond)
			},
		}
		request := legacyRequest(model.ID, true)
		request.LongOutputDefaultTokens = 1000
		startedAt := time.Now()
		summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, ContextWithAccountLease(context.Background(), lease), request)
		if len(calls) != 3 || summary.text != "一二三" {
			t.Fatalf("调用=%d 正文=%q", len(calls), summary.text)
		}
		for index, call := range calls {
			if call.account != longTestAccount {
				t.Fatalf("第 %d 轮在 %s 上发送，期望同一账号", index+1, call.account)
			}
		}
		// 第 3 轮等到第 1 轮的发送过期才发：窗口内始终不超过上限 2；没有等待时第 3 轮发送后窗口内会有 3 次
		if !slices.Equal(lives, []int{1, 2, 2}) {
			t.Fatalf("每轮发送后窗口内的发送数 = %v，期望依次计入、第 3 轮正好等到第 1 轮的发送过期，发送后不超过上限 2（[1 2 2]）", lives)
		}
		waited := false
		for _, item := range progress {
			waited = waited || item.Stage == ContinuationWaiting && item.Round == 3 && item.Wait > 0
		}
		if elapsed := time.Since(startedAt); !waited || elapsed != window+time.Millisecond {
			t.Fatalf("第 3 轮应等账号每分钟窗口释放: 等待=%v 用时=%s（期望正好 %s）进度=%+v", waited, elapsed, window+time.Millisecond, progress)
		}
		if admission := lease.continuationAdmission(indexTestModel, time.Now().Add(window)); admission.wait != 0 {
			t.Fatalf("窗口过去后不应再等，得到 %s", admission.wait)
		}
		pool.SetAccountRateLimit(0)
		if admission := lease.continuationAdmission(indexTestModel, time.Now()); admission.wait != 0 {
			t.Fatalf("关闭每分钟上限后不应等待，得到 %s", admission.wait)
		}
		if _, _, pending, _ := rateSnapshot(pool, longTestAccount); pending != 0 {
			t.Fatalf("各轮发出后预占 = %d，期望 0（续写的预占在发送时抵掉）", pending)
		}
	})
}

// TestLegacyNewLongOutputPlan 抗截断关闭的 long- 的续写计划（第 2 步之前的规则，总上限按所有者 12-23 改为固定取 LONG_OUTPUT_MAX_TOKENS）：客户端给出的
// 最大输出（更小、更大，或被最大输出下限提高的）不改变总上限，也不改变第一轮发送的上限；能力码 91 的模型同样受它约束。总上限不超过单轮上限（含 0）时
// 不续写、只发一轮，上限为 min(总上限, 单轮上限)；Interaction 模型、图片与语音请求、非文本输出不续写，照普通请求发送客户端的值
func TestLegacyNewLongOutputPlan(t *testing.T) {
	_, argon := longArgonModel()
	_, plain := longPlainModel("plain-test")
	single := func(limit int64) GenerationDefaults { return GenerationDefaults{MaxOutputTokens: limit} }
	for _, test := range []struct {
		name     string
		total    int64
		defaults GenerationDefaults
		official bool
		// want 为计划的总上限，建不出计划时为 0；first 为第一轮发送的上限；reason 为建不出计划的原因
		want, first int64
		reason      string
	}{
		{name: "能力码 91 默认", total: 65536, defaults: argon, official: true, want: 65536, first: 32768},
		{name: "能力码 91 设得更大", total: 262144, defaults: argon, official: true, want: 262144, first: 32768},
		{name: "能力码 91 一段就够", total: 32768, defaults: argon, first: 32768, reason: "总上限 32768 不超过官网续写的单轮上限 32768"},
		{name: "能力码 91 不延长", total: 0, defaults: argon, first: 65536, reason: "LONG_OUTPUT_MAX_TOKENS=0（不延长）"},
		{name: "单轮 65536 默认", total: 65536, defaults: single(65536), first: 65536, reason: "总上限 65536 不超过模型单轮上限 65536"},
		{name: "单轮 8192 默认", total: 65536, defaults: single(8192), want: 65536, first: 8192},
		{name: "单轮上限更高", total: 65536, defaults: single(131072), first: 65536, reason: "总上限 65536 不超过模型单轮上限 131072"},
		{name: "单轮 65536 设得更大", total: 262144, defaults: single(65536), want: 262144, first: 65536},
		{name: "单轮 65536 不延长", total: 0, defaults: single(65536), first: 65536, reason: "LONG_OUTPUT_MAX_TOKENS=0（不延长）"},
	} {
		for _, client := range []*int64{nil, clientMax(16), clientMax(40000), clientMax(5000000)} {
			for _, floor := range []int64{0, 60000} {
				request := GenerateRequest{
					LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: test.total, MinOutputTokens: floor,
					Config: GenerationConfig{MaxOutputTokens: client},
				}
				plan, reason := newLegacyLongPlan(request, test.defaults, "plan-test")
				var first GenerateRequest
				switch {
				case plan == nil && test.want == 0:
					first = legacySingleRequest(request, test.defaults)
				case plan != nil && plan.official == test.official && plan.total == test.want:
					first = plan.firstRequest(request)
				default:
					t.Fatalf("%s: 计划 = %+v，期望 %+v", test.name, plan, test)
				}
				if reason != test.reason {
					t.Fatalf("%s: 原因 = %q，期望 %q", test.name, reason, test.reason)
				}
				if test.official {
					if first.continuation == nil || first.continuation.total != test.want {
						t.Fatalf("%s: 第一轮的官网续写 = %+v", test.name, first.continuation)
					}
				} else if first.Config.MaxOutputTokens == nil || *first.Config.MaxOutputTokens != test.first || first.MinOutputTokens != 0 {
					t.Fatalf("%s: 第一轮 = %+v，期望上限 %d", test.name, first.Config, test.first)
				}
			}
		}
	}
	interaction := plain
	interaction.InteractionStream = true
	image := plain
	image.ImageRoute = true
	for name, test := range map[string]struct {
		request  GenerateRequest
		defaults GenerationDefaults
		reason   string
	}{
		"不带 long-":       {GenerateRequest{LongOutputDefaultTokens: 262144}, plain, ""},
		"Interaction 模型": {GenerateRequest{LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: 262144}, interaction, "Interaction"},
		"图片模型":           {GenerateRequest{LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: 262144}, image, "图片模型"},
		"语音请求":           {GenerateRequest{LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: 262144, Config: GenerationConfig{SpeechConfig: &SpeechConfig{VoiceName: "Zephyr"}}}, plain, "语音"},
		"非文本输出":          {GenerateRequest{LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: 262144, Config: GenerationConfig{ResponseModalities: []ResponseModality{ResponseModalityImage}}}, plain, "非文本输出"},
	} {
		plan, reason := newLegacyLongPlan(test.request, test.defaults, "plan-test")
		if plan != nil || test.reason == "" && reason != "" || test.reason != "" && !strings.Contains(reason, test.reason) {
			t.Fatalf("%s: 不应续写，得到 %+v，原因 %q（期望含 %q）", name, plan, reason, test.reason)
		}
		request := test.request
		request.Config.MaxOutputTokens, request.MinOutputTokens = clientMax(16), 60000
		if single := legacySingleRequest(request, test.defaults); *single.Config.MaxOutputTokens != 16 || single.MinOutputTokens != 60000 {
			t.Fatalf("%s: 应照普通请求发送客户端的值，得到 %+v", name, single.Config)
		}
	}
	// 原样以模型轮结尾与客户端预填充共用 prefill.go 的名单与拒绝记忆：名单内、近期没被拒过的模型原生预填充，被拒过的直接补用户消息
	forgetPrefillRejection(t, "gemini-3.1-pro-preview")
	native := GenerateRequest{LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: 262144}
	if plan, _ := newLegacyLongPlan(native, plain, "gemini-3.1-pro-preview"); plan == nil || !plan.prefill || plan.model != "gemini-3.1-pro-preview" {
		t.Fatalf("名单内的模型应原生预填充: %+v", plan)
	}
	if plan, _ := newLegacyLongPlan(native, plain, "gemini-2.5-pro"); plan == nil || plan.prefill {
		t.Fatalf("名单外的模型应补用户消息: %+v", plan)
	}
	rememberPrefillRejected(ChannelPlayground, "gemini-3.1-pro-preview", time.Now())
	if plan, _ := newLegacyLongPlan(native, plain, "gemini-3.1-pro-preview"); plan == nil || plan.prefill {
		t.Fatalf("近期被拒过的模型应直接补用户消息（与客户端预填充共用记忆）: %+v", plan)
	}
}

// TestLegacySeamOverlapAndUsageMerge 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSeamOverlapAndUsageMerge 原样搬来、按抗截断关闭的 long- 请求跑：接缝去重至少 20 字节才认定重复（中文按字节、去掉后仍是合法 UTF-8）；两种续写方式的用量合并
func TestLegacySeamOverlapAndUsageMerge(t *testing.T) {
	if got := seamOverlap("前文……the quick brown foxes", "the quick brown foxes jump"); got != len("the quick brown foxes") {
		t.Fatalf("重复 20 字节以上应去掉，得到 %d", got)
	}
	if got := seamOverlap("前文……the quick brown fox", "the quick brown fox jumps"); got != 0 {
		t.Fatalf("19 字节的相同前后缀按巧合保留，得到 %d", got)
	}
	if got := seamOverlap("前文 brown fox", "brown fox jumps"); got != 0 {
		t.Fatalf("不到 20 字节的相同前后缀按巧合保留，得到 %d", got)
	}
	tail := "这是已经输出的一段中文正文，写到这里"
	next := "一段中文正文，写到这里然后接着写"
	if got := seamOverlap(tail, next); got != len("一段中文正文，写到这里") || !strings.HasPrefix(next[got:], "然后") {
		t.Fatalf("中文接缝 = %d", got)
	}
	previous := Usage{InputTokens: 100, OutputTokens: 30, ReasoningTokens: 20, ToolTokens: 5, TotalTokens: 155}
	next2 := Usage{InputTokens: 900, OutputTokens: 40, ReasoningTokens: 10, TotalTokens: 950}
	if got := mergeContinuedUsage(previous, next2, true); got.InputTokens != 900 || got.OutputTokens != 70 || got.ReasoningTokens != 30 || got.ToolTokens != 5 || got.TotalTokens != 950+55 {
		t.Fatalf("官网续写合并 = %+v", got)
	}
	if got := mergeContinuedUsage(previous, next2, false); got.InputTokens != 100 || got.OutputTokens != 70 || got.TotalTokens != 155+50 {
		t.Fatalf("模拟续写合并 = %+v", got)
	}
	missing := Usage{InputTokens: 10, TotalTokens: 40, ReasoningTokens: 5, OutputTokensMissing: true}
	if got := mergeContinuedUsage(missing, missing, false); got.OutputTokens != 50 || got.OutputTokensMissing {
		t.Fatalf("缺正文 token 时按总量补上: %+v", got)
	}
}

// TestLegacyLongOutputPlanStructuredAndTools 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputPlanStructuredAndTools 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写不用于结构化输出（response schema，或 application/json、text/x.enum 这类不是普通文本的
// 输出类型）与带 Google 内置工具（联网搜索、URL Context 等）的请求：按普通请求发送并给出原因。官网续写由上游接着同一次生成往下写，
// 不受影响；text/plain 与只有函数工具的请求照常模拟续写（有函数调用的一轮另按停止规则不续写）
func TestLegacyLongOutputPlanStructuredAndTools(t *testing.T) {
	_, argon := longArgonModel()
	_, plain := longPlainModel("plain-test")
	base := GenerateRequest{LongOutput: true, AntiTruncation: legacyOptions(), LongOutputDefaultTokens: 262144}
	withConfig := func(config GenerationConfig) GenerateRequest {
		request := base
		request.Config = config
		return request
	}
	withTools := func(tools Tools) GenerateRequest {
		request := base
		request.Tools = tools
		return request
	}
	for name, test := range map[string]struct {
		request GenerateRequest
		reason  string
	}{
		"response schema": {withConfig(GenerationConfig{ResponseSchema: json.RawMessage(`{"type":"object"}`)}), "结构化输出（JSON Schema 或 JSON 模式）不能模拟续写"},
		"JSON 模式":         {withConfig(GenerationConfig{ResponseMIMEType: "application/json"}), "结构化输出"},
		"枚举":              {withConfig(GenerationConfig{ResponseMIMEType: " Text/X.Enum "}), "结构化输出"},
		"联网搜索":            {withTools(Tools{GoogleSearch: &GoogleSearchOptions{WebSearch: true}}), "Google 内置工具"},
		"URL Context":     {withTools(Tools{Google: []string{"url_context"}}), "Google 内置工具"},
	} {
		if plan, reason := newLegacyLongPlan(test.request, plain, "plain-test"); plan != nil || !strings.Contains(reason, test.reason) {
			t.Fatalf("%s: 模拟续写不应续写，得到 %+v，原因 %q（期望含 %q）", name, plan, reason, test.reason)
		}
		if plan, reason := newLegacyLongPlan(test.request, argon, "argon-test"); plan == nil || !plan.official || reason != "" {
			t.Fatalf("%s: 官网续写不受影响，得到 %+v（%s）", name, plan, reason)
		}
	}
	for name, request := range map[string]GenerateRequest{
		"text/plain": withConfig(GenerationConfig{ResponseMIMEType: "text/plain"}),
		"只有函数工具":     withTools(Tools{Functions: []FunctionDeclaration{{Name: "lookup"}}}),
	} {
		if plan, reason := newLegacyLongPlan(request, plain, "plain-test"); plan == nil || plan.official || reason != "" {
			t.Fatalf("%s: 应照常模拟续写，得到 %+v（%s）", name, plan, reason)
		}
	}
}

// TestLegacySimulatedContinuationStructuredOutput 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationStructuredOutput 原样搬来、按抗截断关闭的 long- 请求跑：带 response schema 的 long- 请求在没有官网续写能力的模型上只发一轮：第一轮以 max_tokens
// 截在 JSON 中间也不续写（第二轮带着同一个 schema 会从头输出一个新的 JSON，拼起来不合法），报告一次不续写的原因、按 max_tokens 结束；
// 有官网续写能力的模型照常官网续写，合并后是一个合法的 JSON
func TestLegacySimulatedContinuationStructuredOutput(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"items":{"type":"array","items":{"type":"string"}}}}`)
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame(`{"items":["a","b",`, false), longFinishFrame(2, "", 10, 100, 110)),
		longStream(longTextFrame(`{"items":["c"]}`, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	request.Config.ResponseMIMEType, request.Config.ResponseSchema = "application/json", schema
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 1 || summary.text != `{"items":["a","b",` || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d %+v，期望只发一轮、按 max_tokens 结束", len(calls), summary)
	}
	skipped := 0
	for _, item := range progress {
		if item.Stage == ContinuationSkipped && strings.Contains(item.Stop, "结构化输出") {
			skipped++
		}
	}
	if skipped != 1 || len(roundEnds(progress)) != 0 {
		t.Fatalf("进度 = %+v，期望报告一次不续写的原因", progress)
	}

	argon, argonDefaults := longArgonModel()
	upstream = &longUpstream{streams: []string{
		longStream(longTextFrame(`{"items":["a",`, false), longFinishFrame(22, "tok-1", 10, 32768, 32778)),
		longStream(longTextFrame(`"b"]}`, false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request = legacyRequest(argon.ID, true)
	request.Config.ResponseMIMEType, request.Config.ResponseSchema = "application/json", schema
	summary, calls, _ = runLong(t, longClient(t, upstream, argon, argonDefaults), upstream, context.Background(), request)
	if len(calls) != 2 || summary.text != `{"items":["a","b"]}` || !json.Valid([]byte(summary.text)) {
		t.Fatalf("官网续写调用=%d 正文=%q，期望照常续写成一个合法的 JSON", len(calls), summary.text)
	}
}

// TestLegacySimulatedContinuationGrounding 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationGrounding 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写：有搜索来源（groundingMetadata）的一轮之后不再续写；只在后续轮次出现的搜索来源，
// 正文片段的位置换算到合并后的正文（加上之前各轮放行的正文字节数、减去接缝去掉的重复字节数）
func TestLegacySimulatedContinuationGrounding(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("第一轮", false), longGroundingFrame(0, 9), longFinishFrame(2, "", 10, 100, 110)),
		longStream(longTextFrame("不应发送", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	_, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if ends := roundEnds(progress); len(calls) != 1 || len(ends) != 1 || !strings.Contains(ends[0].Stop, "本轮有搜索来源") {
		t.Fatalf("调用=%d 进度=%+v，期望有搜索来源的一轮之后不续写", len(calls), ends)
	}

	first := "开头的一段。the quick brown fox jumps over"
	repeated := "the quick brown fox jumps over"
	tail := " the lazy dog."
	upstream = &longUpstream{streams: []string{
		longStream(longTextFrame(first, false), longFinishFrame(2, "", 10, 100, 110)),
		longStream(longTextFrame(repeated+tail, false), longGroundingFrame(len(repeated), len(repeated)+len(tail)), longFinishFrame(1, "", 10, 5, 15)),
	}}
	events := runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, nil)
	text := ""
	var grounding *GroundingMetadata
	for _, event := range events {
		switch event.Kind {
		case EventText:
			text += event.Text
		case EventGrounding:
			grounding = event.Grounding
		}
	}
	if text != first+tail || grounding == nil || len(grounding.Supports) != 1 {
		t.Fatalf("正文=%q 来源=%+v", text, grounding)
	}
	segment := grounding.Supports[0].Segment
	if segment.StartIndex != len(first) || segment.EndIndex != len(first)+len(tail) || text[segment.StartIndex:segment.EndIndex] != tail {
		t.Fatalf("片段位置 = [%d, %d)，期望换算到合并正文的 [%d, %d)", segment.StartIndex, segment.EndIndex, len(first), len(first)+len(tail))
	}
}

// TestLegacySimulatedContinuationFollowUpSignatures 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationFollowUpSignatures 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写后续轮次的正文不带思考签名（思考只保留在第一轮），函数调用的签名保留；
// 第一轮正文的签名原样保留
func TestLegacySimulatedContinuationFollowUpSignatures(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	toolPart := `[null,null,null,null,null,null,null,null,null,null,["lookup"],null,null,null,"sig-tool"]`
	upstream := &longUpstream{streams: []string{
		longStream(`[[[[[`+longSignedPart("第一轮的正文", "sig-1")+`],"model"]]]]`, longFinishFrame(2, "", 10, 100, 110)),
		longStream(`[[[[[`+longSignedPart("第二轮的正文", "sig-2")+`,`+toolPart+`],"model"]]]]`, longFinishFrame(2, "", 10, 100, 110)),
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 1000
	events := runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, nil)
	var texts, signatures []string
	toolSignature := ""
	for _, event := range events {
		switch event.Kind {
		case EventText:
			texts = append(texts, event.Text)
			signatures = append(signatures, event.ThoughtSignature)
		case EventToolCall:
			toolSignature = event.ToolCall.ThoughtSignature + "|" + event.ThoughtSignature
		}
	}
	if strings.Join(texts, "") != "第一轮的正文第二轮的正文" || len(signatures) != 2 || signatures[0] != "sig-1" || signatures[1] != "" {
		t.Fatalf("正文=%q 签名=%q，期望第二轮的正文不带签名", texts, signatures)
	}
	if toolSignature != "sig-tool|sig-tool" {
		t.Fatalf("函数调用签名 = %q，期望保留", toolSignature)
	}
}

// TestLegacySimulatedContinuationOtherOutputStops 为第 2 步之前（27251b9 的 continuation_test.go）的 TestSimulatedContinuationOtherOutputStops 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写：以 max_tokens 结束的一轮有代码执行（或媒体输出）时不续写
func TestLegacySimulatedContinuationOtherOutputStops(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	codePart := `[null,null,null,null,null,null,null,[1,"print(1)"]]`
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("先算一下", false), `[[[[[`+codePart+`],"model"]]]]`, longFinishFrame(2, "", 10, 100, 110)),
		longStream(longTextFrame("不应发送", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	ends := roundEnds(progress)
	if len(calls) != 1 || len(ends) != 1 || ends[0].Next || ends[0].Stop != "本轮有代码执行或媒体输出，不续写" ||
		len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d 进度=%+v 结束=%v，期望有代码执行的一轮之后不续写", len(calls), ends, summary.finishes)
	}
}

// TestLegacyLongOutputRoundInterrupted 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputRoundInterrupted 原样搬来、按抗截断关闭的 long- 请求跑：生成服务经 Interrupt 结束第二轮（本服务的期限到期）：发送前结束时按发送失败、输出中途结束时按输出中断
// 体面结束，已输出的内容（含第二轮扣住待比对接缝的正文）完整返回、按 max_tokens 结束并带合并用量，不报错；Err 为结束的原因
func TestLegacyLongOutputRoundInterrupted(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	reason := errors.New("测试结束这一轮")
	// 发送阶段：第二轮的发送一直等到这一轮的上下文结束（模拟准备 WAA proof、等响应头），开始等之后才结束这一轮
	sending := make(chan struct{}, 1)
	var upstream *longUpstream
	upstream = &longUpstream{
		streams: []string{longStream(longTextFrame("第一轮的正文。", false), longFinishFrame(2, "", 10, 100, 110))},
		gate: func(ctx context.Context) error {
			if len(upstream.snapshot()) < 2 {
				return nil
			}
			sending <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
				return errors.New("发送没有随这一轮结束")
			}
		},
	}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	var mu sync.Mutex
	var progress []ContinuationProgress
	interrupt := make(chan func(error), 1)
	observer := func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
		if item.Stage == ContinuationRoundEnd && item.Next {
			interrupt <- item.Interrupt
		}
	}
	go func() {
		stop := <-interrupt
		<-sending
		stop(reason)
	}()
	startedAt := time.Now()
	summary := summarizeLong(runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, observer))
	if elapsed := time.Since(startedAt); elapsed > 2*time.Second {
		t.Fatalf("用时 %s，期望结束这一轮时正在进行的发送随之结束", elapsed)
	}
	if len(upstream.snapshot()) != 2 || summary.text != "第一轮的正文。" || len(summary.errs) != 0 ||
		len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" || len(summary.usages) != 1 || summary.usages[0].OutputTokens != 100 {
		t.Fatalf("%+v，期望第二轮发送前被结束时体面结束", summary)
	}
	assertInterrupted := func(sending bool) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		for _, item := range progress {
			var interrupted *ContinuationInterruptedError
			if item.Stage == ContinuationFailed && item.Round == 2 && item.Sending == sending && errors.As(item.Err, &interrupted) &&
				errors.Is(item.Err, reason) && strings.Contains(item.Stop, "续写第 2 轮被本服务结束（测试结束这一轮），按 max_tokens 结束") {
				return
			}
		}
		t.Fatalf("进度 = %+v，期望报告第 2 轮被本服务结束（发送阶段=%v）", progress, sending)
	}
	assertInterrupted(true)

	// 输出中途：第二轮的响应体写出一段正文后停住，结束这一轮时关闭响应体，扣住的正文照样交给客户端
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	written := make(chan struct{})
	go func() {
		_, _ = writer.Write([]byte(`[[` + longTextFrame("第二轮写出的一段", false) + `,`))
		close(written)
	}()
	upstream = &longUpstream{
		streams: []string{longStream(longTextFrame("第一轮的正文。", false), longFinishFrame(2, "", 10, 100, 110))},
		bodies:  map[int]io.ReadCloser{1: reader},
	}
	progress = nil
	interrupt = make(chan func(error), 1)
	observer = func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
		if item.Stage == ContinuationRoundEnd && item.Next {
			interrupt <- item.Interrupt
		}
	}
	go func() {
		stop := <-interrupt
		<-written
		time.Sleep(50 * time.Millisecond)
		stop(reason)
	}()
	summary = summarizeLong(runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, observer))
	if summary.text != "第一轮的正文。第二轮写出的一段" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" ||
		len(summary.usages) != 1 {
		t.Fatalf("%+v，期望第二轮输出中途被结束时交出已收到的正文并体面结束", summary)
	}
	assertInterrupted(false)

	// 决定续写时就结束这一轮（离绝对总时长上限不到一个空闲期限）：不再发送第二轮，同样体面结束
	upstream = &longUpstream{streams: []string{longStream(longTextFrame("第一轮的正文。", false), longFinishFrame(2, "", 10, 100, 110))}}
	progress = nil
	observer = func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
		if item.Stage == ContinuationRoundEnd && item.Next {
			item.Interrupt(reason)
		}
	}
	summary = summarizeLong(runLongEvents(t, longClient(t, upstream, model, defaults), context.Background(), request, observer))
	if calls := upstream.snapshot(); len(calls) != 1 || summary.text != "第一轮的正文。" || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d %+v，期望不再发送第二轮、按 max_tokens 结束", len(calls), summary)
	}
	assertInterrupted(true)
}

// TestLegacyLongOutputClosesPreviousRound 为第 2 步之前（27251b9 的 continuation_test.go）的 TestLongOutputClosesPreviousRound 原样搬来、按抗截断关闭的 long- 请求跑：续写每发送一轮之前先关闭上一轮已读完的响应体：发第二轮时第一轮（Generate 持有的响应）已关闭，
// 发第三轮时第二轮已关闭；模拟续写的原生预填充在流尾被拒、在同一轮内补用户消息重发时，被拒的那一次同样先关闭。原先第一轮的响应体
// 挂到整个请求结束，第二轮起要等下一轮的上下文取消后在另一个 goroutine 里关。请求结束时全部关闭，输出与不改时相同。
// 每个响应体的底层恰好关闭一次：第一轮由 decodeLongRounds 关过之后 Generate 结束时不再关，第二轮起取消这一轮的回调与 closePrevious
// 不重复关闭（底层 Close 不一定能重复，见 onceCloseBody）
func TestLegacyLongOutputClosesPreviousRound(t *testing.T) {
	model, defaults := longPlainModel("gemini-3-flash-preview")
	forgetPrefillRejection(t, model.ID)
	streams := []string{
		longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
		// 第二轮以模型轮原样发送：流尾 400 拒绝，在这一轮内改补用户消息重发
		`[[],[3,"Requests ending with a model turn are not supported"]]`,
		longStream(longTextFrame("第二段", false), longFinishFrame(2, "", 10, 100, 110)),
		longStream(longTextFrame("第三段", false), longFinishFrame(1, "", 10, 5, 15)),
	}
	tracked := make([]*trackedBody, len(streams))
	bodies := make(map[int]io.ReadCloser, len(streams))
	for index, stream := range streams {
		tracked[index] = &trackedBody{Reader: strings.NewReader(stream)}
		bodies[index] = tracked[index]
	}
	var mu sync.Mutex
	var open []string
	upstream := &longUpstream{bodies: bodies}
	upstream.send = func(context.Context) {
		upstream.mu.Lock()
		index := len(upstream.calls) - 1
		upstream.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		for previous := range index {
			if closes := tracked[previous].closes.Load(); closes != 1 {
				open = append(open, fmt.Sprintf("发送第 %d 次时第 %d 次的响应体关闭了 %d 次", index+1, previous+1, closes))
			}
		}
	}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 1000
	summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != len(streams) || summary.text != "第一段第二段第三段" || len(summary.errs) != 0 || summary.finishes[len(summary.finishes)-1] != "stop" {
		t.Fatalf("调用=%d 正文=%q 结束=%v 错误=%v", len(calls), summary.text, summary.finishes, summary.errs)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(open) != 0 {
		t.Fatalf("续写发下一轮之前应先关闭上一轮的响应体（恰好一次）：%v", open)
	}
	for index, body := range tracked {
		if closes := body.closes.Load(); closes != 1 {
			t.Fatalf("请求结束后第 %d 次的响应体关闭了 %d 次，期望恰好 1 次", index+1, closes)
		}
	}
}

// TestLegacyContinuationPrefillSharedWithClientPrefill 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestContinuationPrefillSharedWithClientPrefill 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写的原生预填充与客户端预填充共用 prefill.go 的名单、拒绝判断与按“模型 + 通道”的记忆：
// 续写第二轮被上游以 400 拒绝（说明用的是另一种写法 last turn，也按同一个判断识别）时在这一轮内改补用户消息重发、写一行与客户端预填充
// 相同写法的说明，之后同模型的普通客户端预填充请求直接补用户消息；反过来，客户端预填充被拒后，同模型的 long- 请求续写时直接补用户消息，
// 不再白试一次原生预填充
func TestLegacyContinuationPrefillSharedWithClientPrefill(t *testing.T) {
	model, defaults := longPlainModel("gemini-3.1-pro-preview")
	forgetPrefillRejection(t, model.ID)
	rejected := &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Please ensure that the last turn is a user turn"}
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
			"",
			longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
			longStream(longTextFrame("疑是地上霜。", false), longFinishFrame(1, "", 10, 5, 15)),
		},
		errs: map[int]error{1: rejected},
	}
	client := longClient(t, upstream, model, defaults)
	notes := &noteRecorder{}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	summary, calls, progress := runLong(t, client, upstream, notes.context(context.Background()), request)
	if len(calls) != 3 || summary.text != "第一段第二段" || len(summary.errs) != 0 {
		t.Fatalf("调用=%d 正文=%q 错误=%v", len(calls), summary.text, summary.errs)
	}
	if !longEndsWithModel(calls[1].request) || !legacyEndsWithUser(calls[2].request) {
		t.Fatalf("第二轮应先原生预填充、被拒后在这一轮内补用户消息重发: %+v / %+v", calls[1].request.Contents, calls[2].request.Contents)
	}
	for _, item := range progress {
		if item.Stage == ContinuationFailed {
			t.Fatalf("被拒后改补用户消息重发，不应按这一轮失败结束: %+v", item)
		}
	}
	if notes.count("自动续写第 2 轮：上游不接受以模型轮结尾的请求，改回在末尾补用户消息重试一次 | 模型=gemini-3.1-pro-preview | 通道=playground") != 1 {
		t.Fatalf("应写一行与客户端预填充被拒时相同写法的说明: %v", notes.notes)
	}
	if !prefillRecentlyRejected(ChannelPlayground, model.ID, time.Now()) {
		t.Fatal("续写轮被拒应记进与客户端预填充共用的记忆")
	}
	// 之后同模型的普通客户端预填充请求：直接补用户消息，只发一次
	summary, calls, _ = runLong(t, client, upstream, context.Background(), clientPrefillRequest(model.ID))
	if len(calls) != 4 || summary.text != "疑是地上霜。" || !legacyEndsWithUser(calls[3].request) {
		t.Fatalf("记住拒绝后客户端预填充应直接补用户消息: 调用=%d 正文=%q 内容=%+v", len(calls), summary.text, calls[len(calls)-1].request.Contents)
	}

	// 反过来：客户端预填充（long- 请求的第一轮）被拒、改回补用户消息后，同一请求的续写各轮直接补用户消息
	forgetPrefillRejection(t, model.ID)
	upstream = &longUpstream{
		streams: []string{
			"",
			longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
			longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
		},
		errs: map[int]error{0: &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}},
	}
	client = longClient(t, upstream, model, defaults)
	request = clientPrefillRequest(model.ID)
	request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 356, legacyOptions()
	summary, calls, progress = runLong(t, client, upstream, context.Background(), request)
	if len(calls) != 3 || summary.text != "第一段第二段" || len(summary.errs) != 0 {
		t.Fatalf("调用=%d 正文=%q 错误=%v", len(calls), summary.text, summary.errs)
	}
	if !longEndsWithModel(calls[0].request) || !legacyEndsWithUser(calls[1].request) || !legacyEndsWithUser(calls[2].request) {
		t.Fatalf("第一轮被拒改回补用户消息后，续写轮也应直接补用户消息: %+v", calls[2].request.Contents)
	}
	if ends := roundEnds(progress); len(ends) != 2 || ends[0].Prefill != ContinuationPrefillPrompt {
		t.Fatalf("续写计划应按共用的记忆补用户消息: %+v", ends)
	}
}

// TestLegacyContinuationPrefillTrailerRejection 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestContinuationPrefillTrailerRejection 原样搬来、按抗截断关闭的 long- 请求跑：续写第二轮原样以模型轮结尾、上游在流尾以 400 拒绝（这一轮没有任何输出）时，与发送时被拒一样
// 在这一轮内改补用户消息重发（不按这一轮失败结束、不丢后面的续写），并记进共用的记忆
func TestLegacyContinuationPrefillTrailerRejection(t *testing.T) {
	model, defaults := longPlainModel("gemini-3-flash-preview")
	forgetPrefillRejection(t, model.ID)
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
			regenStream(`[3,"Requests ending with a model turn are not supported"]`),
			longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
		},
	}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 356
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 3 || summary.text != "第一段第二段" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("调用=%d 正文=%q 错误=%v 结束=%v", len(calls), summary.text, summary.errs, summary.finishes)
	}
	if !longEndsWithModel(calls[1].request) || !legacyEndsWithUser(calls[2].request) {
		t.Fatalf("流尾被拒后应在这一轮内补用户消息重发: %+v", calls[2].request.Contents)
	}
	for _, item := range progress {
		if item.Stage == ContinuationFailed {
			t.Fatalf("流尾被拒不应按这一轮失败结束: %+v", item)
		}
	}
	if !prefillRecentlyRejected(ChannelPlayground, model.ID, time.Now()) {
		t.Fatal("流尾被拒应记进共用的记忆")
	}
}

// TestLegacyLongOutputFirstRoundPrefillRetryError 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestLongOutputFirstRoundPrefillRetryError 原样搬来、按抗截断关闭的 long- 请求跑：long- 请求的第一轮是客户端预填充、被上游拒绝且本账号名额已满时，与普通请求一样交出
// *PrefillRetryError 由 app 层换号再试（续写的第二轮起被拒时在本轮内等号池准入后重发，见 TestPrefillRejectedResendWaitsWindow）
func TestLegacyLongOutputFirstRoundPrefillRetryError(t *testing.T) {
	pool := newRateTestPool(t, time.Minute, 1, 2, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
	lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
	defer func() { _ = lease.Release() }()
	recorder := &sendRecorder{t: t, pool: pool}
	model, defaults := longPlainModel("gemini-3-flash-preview")
	forgetPrefillRejection(t, model.ID)
	upstream := &longUpstream{
		errs: map[int]error{0: &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}},
		gate: recorder.send,
	}
	request := clientPrefillRequest(model.ID)
	request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 356, legacyOptions()
	_, err := longClient(t, upstream, model, defaults).Generate(ContextWithAccountLease(context.Background(), lease), request)
	var retry *PrefillRetryError
	if !errors.As(err, &retry) || !strings.Contains(retry.Denied, "每分钟名额 1/1") {
		t.Fatalf("第一轮被拒且名额已满时应交出 PrefillRetryError：%v", err)
	}
	if calls := upstream.snapshot(); len(calls) != 1 {
		t.Fatalf("不应在本账号重发：调用=%d", len(calls))
	}
}

// TestLegacyLongOutputRegenerationKeepsOfficialPlan 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestLongOutputRegenerationKeepsOfficialPlan 原样搬来、按抗截断关闭的 long- 请求跑：官网续写的第一轮还没交出任何事件就以函数调用格式错误结束时照常重新生成（换随机后缀）：
// 重发的第一轮仍按续写计划编码（generation config field 46 为 1、省略根 field 11，末尾的 null 不发、根数组到 field 5 为止），之后照常续写；合并用量只含交出的这几轮
// （被放弃那次的 777 不并进来），重新生成只占一次次数，续写轮数不占重新生成次数；被放弃那次不报告“第 1 轮结束”，
// 进度只有交出的三轮（从重新生成的那次算起第 1 轮）
func TestLegacyLongOutputRegenerationKeepsOfficialPlan(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{
		streams: []string{
			longStream(`[[[null,10,null,"Malformed function call: print(default_api.lookup(id=))"]],null,[5,777,782]]`),
			longStream(longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
			longStream(longTextFrame("第二轮", false), longFinishFrame(22, "tok-2", 20, 30, 50)),
			longStream(longTextFrame("第三轮", false), longFinishFrame(1, "", 30, 7, 37)),
		},
	}
	ctx, budget := regenerationTestBudget(context.Background())
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, legacyRequest(model.ID, true))
	if len(calls) != 4 || summary.text != "第一轮第二轮第三轮" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("调用=%d 正文=%q 错误=%v 结束=%v", len(calls), summary.text, summary.errs, summary.finishes)
	}
	for index, call := range calls[:2] {
		config := wireConfig(t, call.body)
		if len(config) != 46 || config[45] != float64(1) || len(call.body) != 5 {
			t.Fatalf("第 %d 次发送（重新生成前后的第一轮）应按官网续写编码: config=%v body=%v", index+1, config, call.body)
		}
	}
	last := func(request GenerateRequest) string {
		parts := request.Contents[len(request.Contents)-1].Parts
		return parts[len(parts)-1].Text
	}
	if strings.Contains(last(calls[0].request), variantMarker) || !strings.Contains(last(calls[1].request), variantMarker) {
		t.Fatalf("因结束原因重新生成应换输入: %q / %q", last(calls[0].request), last(calls[1].request))
	}
	if len(calls[2].body) != 17 || calls[2].body[16] != "tok-1" || !strings.Contains(last(calls[2].request), variantMarker) {
		t.Fatalf("续写轮应接在重新生成的那次之后（换过的输入、续写 token）: body=%v", calls[2].body)
	}
	if len(summary.usages) != 1 || summary.usages[0].OutputTokens != 137 || summary.usages[0].InputTokens != 30 {
		t.Fatalf("合并用量 = %+v，期望只含交出的三轮（正文 100+30+7）", summary.usages)
	}
	if budget.Used() != 1 {
		t.Fatalf("重新生成次数 = %d，期望 1（续写轮数不占重新生成次数）", budget.Used())
	}
	if ends := roundEnds(progress); len(ends) != 3 || !ends[0].Next || ends[0].Round != 1 || !ends[1].Next || ends[2].Next || ends[2].Round != 3 {
		t.Fatalf("每轮进度 = %+v，期望被放弃那次不报告、交出的三轮各一条", ends)
	}
}

// TestLegacyLongOutputFirstRoundRegenerableEnd 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestLongOutputFirstRoundRegenerableEnd 原样搬来、按抗截断关闭的 long- 请求跑：第一轮就结束时“第 1 轮结束”进度只在这次结果不会被重新生成放弃时报告：还没交出任何事件
// （隐藏的思考不算）、又以函数调用格式错误结束时不报告（不论随后重新生成与否，不重新生成的原因另有请求说明）；已交出正文、
// 或没有内容但以其他原因结束时照常报告
func TestLegacyLongOutputFirstRoundRegenerableEnd(t *testing.T) {
	malformed := `[[[null,10,null,"Malformed function call"]],null,[5,0,5]]`
	stop := longFinishFrame(1, "", 10, 5, 15)
	for _, test := range []struct {
		name    string
		streams []string
		variant bool
		hide    bool
		// calls 为期望的发送次数，ends 为期望报告的各轮结束的结束原因，finish 为交给下游的结束原因，note 为期望的请求说明片段
		calls  int
		ends   []string
		finish string
		note   string
	}{
		{
			name: "没有可换的输入不重新生成", streams: []string{longStream(malformed)},
			calls: 1, finish: "malformed_function_call", note: "不因结束原因重新生成",
		},
		{
			name: "重新生成后按新结果报告", streams: []string{longStream(malformed), longStream(longTextFrame("正文", false), stop)}, variant: true,
			calls: 2, ends: []string{"stop"}, finish: "stop", note: "同账号重新生成",
		},
		{
			name: "只有隐藏的思考仍算没交出", streams: []string{longStream(longTextFrame("想一想", true), malformed), longStream(longTextFrame("正文", false), stop)},
			variant: true, hide: true, calls: 2, ends: []string{"stop"}, finish: "stop", note: "同账号重新生成",
		},
		{
			name: "已交出正文照常报告", streams: []string{longStream(longTextFrame("前半段", false), malformed)}, variant: true,
			calls: 1, ends: []string{"malformed_function_call"}, finish: "malformed_function_call",
		},
		{
			name: "没有内容但不能重新生成照常报告", streams: []string{longStream(stop)}, variant: true,
			calls: 1, ends: []string{"stop"}, finish: "stop",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := longArgonModel()
			upstream := &longUpstream{streams: test.streams}
			recorder := &noteRecorder{}
			ctx := ContextWithRegenerationBudget(recorder.context(context.Background()), NewRegenerationBudget())
			if test.variant {
				ctx = variantContext(ctx)
			}
			request := legacyRequest(model.ID, true)
			request.Config.HideThinking = test.hide
			summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			if len(calls) != test.calls || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != test.finish {
				t.Fatalf("调用=%d 错误=%v 结束=%v，期望调用 %d 次、以 %s 结束", len(calls), summary.errs, summary.finishes, test.calls, test.finish)
			}
			ends := roundEnds(progress)
			var finishes []string
			for _, end := range ends {
				if end.Next || end.Round != 1 {
					t.Fatalf("只有一轮时不应续写: %+v", end)
				}
				finishes = append(finishes, end.RoundFinish)
			}
			if fmt.Sprint(finishes) != fmt.Sprint(test.ends) {
				t.Fatalf("报告的各轮结束 = %v，期望 %v", finishes, test.ends)
			}
			if test.note != "" && recorder.count(test.note) != 1 {
				t.Fatalf("请求说明 = %v，期望一条含 %q", recorder.notes, test.note)
			}
		})
	}
}

// TestLegacyLongOutputNoRegenerationAfterSecondRound 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestLongOutputNoRegenerationAfterSecondRound 原样搬来、按抗截断关闭的 long- 请求跑：续写决定发第二轮之后不再重新生成：第一轮只有隐藏的思考（没有交出任何事件）就要求续写，
// 第二轮以函数调用格式错误结束时按上游结果结束，不从第一轮重来
func TestLegacyLongOutputNoRegenerationAfterSecondRound(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 10, 0, 60, 50)),
			longStream(`[[[null,10,null,"Malformed function call"]],null,[20,0,20]]`),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		},
	}
	request := legacyRequest(model.ID, true)
	request.Config.HideThinking = true
	ctx, budget := regenerationTestBudget(context.Background())
	summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	if len(calls) != 2 || len(summary.finishes) != 1 || summary.finishes[0] != "malformed_function_call" || budget.Used() != 0 {
		t.Fatalf("调用=%d 结束=%v 重新生成=%d，期望第二轮之后不再重新生成", len(calls), summary.finishes, budget.Used())
	}
}

// TestLegacyLongOutputRoundsKeepFirstEventClock 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestLongOutputRoundsKeepFirstEventClock 原样搬来、按抗截断关闭的 long- 请求跑：首事件计时：第一轮里的重新生成照批次 B 每次重发重新起算（重发前一次、开始向上游发送时一次），
// 续写的后续轮次不重新起算，且在原始上下文上发送（请求阶段照常报给生成服务的阶段观察者）
func TestLegacyLongOutputRoundsKeepFirstEventClock(t *testing.T) {
	model, defaults := longArgonModel()
	var sending atomic.Int32
	upstream := &longUpstream{
		streams: []string{
			longStream(`[[[null,10,null,"Malformed function call"]]]`),
			longStream(longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
			longStream(longTextFrame("第二轮", false), longFinishFrame(1, "", 20, 30, 50)),
		},
		send: func(ctx context.Context) { reportRequestPhase(ctx, RequestPhaseSendingUpstream) },
	}
	clock := &fakeFirstEventClock{window: 10 * time.Second, restartOK: true}
	ctx := ContextWithRequestPhaseObserver(context.Background(), func(phase RequestPhase) {
		if phase == RequestPhaseSendingUpstream {
			sending.Add(1)
		}
	})
	ctx, _ = regenerationTestBudget(ContextWithFirstEventClock(ctx, clock))
	summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, legacyRequest(model.ID, true))
	if len(calls) != 3 || summary.text != "第一轮第二轮" || len(summary.errs) != 0 {
		t.Fatalf("调用=%d 正文=%q 错误=%v", len(calls), summary.text, summary.errs)
	}
	if restarts := clock.restarts.Load(); restarts != 2 {
		t.Fatalf("首事件计时重新起算 %d 次，期望只有第一轮的重新生成起算 2 次（续写轮不起算）", restarts)
	}
	if count := sending.Load(); count != 2 {
		t.Fatalf("原始阶段观察者收到 %d 次开始发送，期望第一次发送与续写的第二轮各一次（重新生成的重发不报告）", count)
	}
}

// TestLegacyContinuationTrailerError 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestContinuationTrailerError 原样搬来、按抗截断关闭的 long- 请求跑：同一个响应里既以终止原因 22 要求续写、流尾又是 google.rpc 错误时按错误处理、不再续写：第一轮与普通请求相同，
// 已交出的正文之后以流尾错误（429）结束；第二轮起按这一轮失败体面结束（已输出内容完整返回、按 max_tokens 结束、带合并用量，
// 失败原因为流尾错误，账号状态照常处理）；流尾状态码为 0 时照常续写
func TestLegacyContinuationTrailerError(t *testing.T) {
	model, defaults := longArgonModel()
	// 第一轮：22 + 续写 token，流尾 429
	upstream := &longUpstream{
		streams: []string{
			regenStream(`[8,"Resource has been exhausted (e.g. check quota)."]`, longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		},
	}
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), legacyRequest(model.ID, true))
	var rpcError *RPCError
	if len(calls) != 1 || summary.text != "第一轮" || len(summary.errs) != 1 || !errors.As(summary.errs[0], &rpcError) ||
		rpcError.StatusCode != http.StatusTooManyRequests || len(summary.finishes) != 0 {
		t.Fatalf("第一轮流尾错误：调用=%d 正文=%q 错误=%v 结束=%v", len(calls), summary.text, summary.errs, summary.finishes)
	}
	if len(roundEnds(progress)) != 0 {
		t.Fatalf("第一轮流尾错误不应报告续写进度: %+v", progress)
	}
	// 第二轮：22 + 续写 token，流尾 503
	upstream = &longUpstream{
		streams: []string{
			longStream(longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
			regenStream(`[14,"The service is currently unavailable."]`, longTextFrame("第二轮", false), longFinishFrame(22, "tok-2", 20, 30, 50)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		},
	}
	summary, calls, progress = runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), legacyRequest(model.ID, true))
	if len(calls) != 2 || summary.text != "第一轮第二轮" || len(summary.errs) != 0 || len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" ||
		len(summary.usages) != 1 {
		t.Fatalf("第二轮流尾错误：调用=%d 正文=%q 错误=%v 结束=%v 用量=%v", len(calls), summary.text, summary.errs, summary.finishes, summary.usages)
	}
	failed := 0
	for _, item := range progress {
		if item.Stage == ContinuationFailed {
			failed++
			if item.Round != 2 || item.Sending || !errors.As(item.Err, &rpcError) || rpcError.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("第二轮失败进度 = %+v", item)
			}
		}
	}
	if failed != 1 {
		t.Fatalf("应报告一次第二轮失败: %+v", progress)
	}
	// 流尾状态码为 0：照常续写
	upstream = &longUpstream{
		streams: []string{
			regenStream(`[0,""]`, longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
			longStream(longTextFrame("第二轮", false), longFinishFrame(1, "", 20, 30, 50)),
		},
	}
	summary, calls, _ = runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), legacyRequest(model.ID, true))
	if len(calls) != 2 || summary.text != "第一轮第二轮" || len(summary.errs) != 0 || calls[1].body[16] != "tok-1" {
		t.Fatalf("流尾状态码 0：调用=%d 正文=%q 错误=%v", len(calls), summary.text, summary.errs)
	}
}

// TestLegacyResendAdmissionSharedByRegenerationAndContinuation 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestResendAdmissionSharedByRegenerationAndContinuation 原样搬来、按抗截断关闭的 long- 请求跑：重新生成（含续写回退的重发）与续写的下一轮共用同一套准入：同样计入其他租约的预占
// （续写的预占挡住别的租约的重新生成），自己的预占不挡自己，同一租约不重复预占，不准入的说明写法相同，释放租约时退还没发出的预占
func TestLegacyResendAdmissionSharedByRegenerationAndContinuation(t *testing.T) {
	pool := newRateTestPool(t, time.Minute, 3, 3, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
	selection := AccountSelection{ModelID: indexTestModel, Method: "generateContent"}
	leaseA := mustTryAcquire(t, pool, selection)
	leaseB := mustTryAcquire(t, pool, selection)
	defer func() { _ = leaseB.Release() }()
	leaseA.RecordGenerationSent()
	leaseB.RecordGenerationSent()
	// A 为续写的下一轮预占：自己的预占不挡自己
	leaseA.ReserveContinuation(true)
	if admission := leaseA.continuationAdmission(indexTestModel, time.Now()); admission.wait != 0 {
		t.Fatalf("续写自己的预占不应挡住自己: %+v", admission)
	}
	// B 重新生成：A 的续写预占同样计入
	if denied := leaseB.ReserveRegeneration(indexTestModel); denied != "每分钟名额 3/3（已发出 2、预占 1，ACCOUNT_RPM_LIMIT）" {
		t.Fatalf("续写的预占应挡住其他租约的重新生成：%q", denied)
	}
	// A 发出后再为下一轮预占：窗口已满，等待的说明与重新生成不准入的说明写法相同；同一租约再要重新生成时不重复预占
	leaseA.RecordGenerationSent()
	leaseA.ReserveContinuation(true)
	admission := leaseA.continuationAdmission(indexTestModel, time.Now())
	if admission.wait <= 0 || admission.reason != ContinuationWaitRate || admission.detail != "每分钟名额 3/3（已发出 3、预占 0，ACCOUNT_RPM_LIMIT）" {
		t.Fatalf("续写等待 = %+v", admission)
	}
	if denied := leaseA.ReserveRegeneration(indexTestModel); denied != admission.detail {
		t.Fatalf("同一状态下重新生成的不准入说明 = %q，续写等待的说明 = %q，写法应相同", denied, admission.detail)
	}
	if _, _, pending, _ := rateSnapshot(pool, longTestAccount); pending != 1 {
		t.Fatalf("预占 = %d，期望同一租约不重复预占", pending)
	}
	_ = leaseA.Release()
	pool.mu.Lock()
	continuing := len(pool.byID[longTestAccount].rate.continuing)
	pool.mu.Unlock()
	if _, _, pending, _ := rateSnapshot(pool, longTestAccount); pending != 0 || continuing != 0 {
		t.Fatalf("释放租约应退还没发出的预占：预占=%d 续写登记=%d", pending, continuing)
	}
}

// TestLegacyResendAdmissionSharedEgress 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestResendAdmissionSharedEgress 原样搬来、按抗截断关闭的 long- 请求跑：出口令牌桶：重新生成不准入时不预占、不消耗令牌；续写的下一轮预占时消耗一个令牌并等到它可用，
// 等待的说明与重新生成不准入的说明写法相同；同一租约不重复消耗；释放租约时退还消耗的令牌
func TestLegacyResendAdmissionSharedEgress(t *testing.T) {
	pool := newEgressTestPool(4, longTestAccount)
	pool.SetEgressRateLimit("", EgressLaneNormal, 6)
	lease := mustTryAcquire(t, pool, egressPrimarySelection)
	lease.RecordGenerationSent()
	tat := func() int64 {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return lease.egress.tat
	}
	before := tat()
	denied := lease.ReserveRegeneration(indexTestModel)
	if denied != "出口 "+EgressLabel("")+"（普通通道）限速 6 次/分钟，令牌未到" || tat() != before {
		t.Fatalf("重新生成不准入时不应消耗令牌：%q tat %d → %d", denied, before, tat())
	}
	lease.ReserveContinuation(true)
	charged := tat()
	admission := lease.continuationAdmission(indexTestModel, time.Now())
	if charged <= before || admission.wait <= 0 || admission.reason != ContinuationWaitEgress || admission.detail != denied {
		t.Fatalf("续写预占应消耗令牌并等待，说明与重新生成相同：tat %d → %d，等待 %+v", before, charged, admission)
	}
	if again := lease.ReserveRegeneration(indexTestModel); again != denied || tat() != charged {
		t.Fatalf("同一租约不应重复消耗令牌：%q tat %d → %d", again, charged, tat())
	}
	_ = lease.Release()
	if refunded := tat(); refunded >= charged {
		t.Fatalf("释放租约应退还续写预占消耗的令牌：tat %d → %d", charged, refunded)
	}
}

// TestLegacyContinuationRoundsUseDeferredCookies 为第 2 步之前（27251b9 的 continuation_merge_test.go）的 TestContinuationRoundsUseDeferredCookies 原样搬来、按抗截断关闭的 long- 请求跑：long- 续写在同一租约上连发几轮时，Cookie 写盘节流照常：每轮返回后上游轮换的 SIDCC 暂存、
// 30 秒内不写盘，下一轮发送前 Go 通道读取（ReloadStorageState）拿到的是上一轮写回的最新值，与每次都写盘时发出的 Cookie 相同；
// 整段结束后写盘时写出最后一轮的值
func TestLegacyContinuationRoundsUseDeferredCookies(t *testing.T) {
	pool := testPoolWithAccount(t, "alice@example.com")
	lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "alice@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	path := lease.Account().StoragePath
	if err := lease.ReplaceCookies(rotatingTestCookies("OLD", "s0")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	var sent []string
	var round int
	model, defaults := longArgonModel()
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("第一轮", false), longFinishFrame(22, "tok-1", 10, 100, 110)),
			longStream(longTextFrame("第二轮", false), longFinishFrame(22, "tok-2", 20, 30, 50)),
			longStream(longTextFrame("第三轮", false), longFinishFrame(1, "", 30, 7, 37)),
		},
		send: func(ctx context.Context) {
			// 像 Go 通道一样发送前读取认证状态，发出后按上游的 Set-Cookie 写回轮换的 SIDCC
			current, _ := AccountLeaseFromContext(ctx)
			state, err := current.ReloadStorageState()
			if err != nil {
				t.Error(err)
				return
			}
			value, _ := state.CookieValue("SIDCC", aiStudioOrigin+"/", time.Now())
			sent = append(sent, value)
			round++
			if err := current.ReplaceCookies(rotatingTestCookies("OLD", fmt.Sprintf("s%d", round))); err != nil {
				t.Error(err)
			}
		},
	}
	client := longClient(t, upstream, model, defaults)
	client.catalogs["alice@example.com"] = client.catalogs[longTestAccount]
	request := legacyRequest(model.ID, true)
	request.AccountID = "alice@example.com"
	summary, calls, _ := runLong(t, client, upstream, ContextWithAccountLease(context.Background(), lease), request)
	if len(calls) != 3 || summary.text != "第一轮第二轮第三轮" || len(summary.errs) != 0 {
		t.Fatalf("调用=%d 正文=%q 错误=%v", len(calls), summary.text, summary.errs)
	}
	if strings.Join(sent, ",") != "s0,s1,s2" {
		t.Fatalf("各轮发送前读到的 SIDCC = %v，期望每轮都是上一轮写回的最新值", sent)
	}
	if after, _ := os.Stat(path); !after.ModTime().Equal(before.ModTime()) || diskCookie(t, path, "SIDCC") != "s0" {
		t.Fatal("30 秒内只有轮换 Cookie 变化时续写各轮不应写盘")
	}
	if err := pool.FlushDeferredStorage("alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := diskCookie(t, path, "SIDCC"); got != "s3" {
		t.Fatalf("写盘时应写出最后一轮的 SIDCC，得到 %q", got)
	}
}

// TestLegacyContinuationCountsOtherLeasePending 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestContinuationCountsOtherLeasePending 原样搬来、按抗截断关闭的 long- 请求跑：续写的下一轮按“已发出 + 其他租约的预占”判断每分钟窗口：上限 2，long 请求 A 第一轮发出后
// 同账号的租约 B 还没发出（预占 1），A 的第二轮要等 A 第一轮的发送过期，窗口内的发送数始终不超过 2；A 等待期间重新预占的名额让
// 新的选号看到窗口已满。原先只数已发出的请求，A 立即发出第二轮，B 随后发出，窗口内 3 次。
// 在 synctest 气泡里按假时钟走：A 第一轮的发送到第二轮准入时一定还在 600ms 的窗口里，第二轮正好在它过期时发出。原先按墙钟计，
// 第一轮结束到第二轮准入之间停顿超过约 600ms 时 A 第一轮的发送已出窗口，第二轮不等就发出、进度里没有等窗口，CI 上会偶发失败
func TestLegacyContinuationCountsOtherLeasePending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 600 * time.Millisecond
		pool := newRateTestPool(t, window, 2, 3, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
		selection := AccountSelection{ModelID: indexTestModel, Method: "generateContent"}
		leaseA := mustTryAcquire(t, pool, selection)
		defer func() { _ = leaseA.Release() }()
		leaseB := mustTryAcquire(t, pool, selection)
		defer func() { _ = leaseB.Release() }()
		recorder := &sendRecorder{t: t, pool: pool}
		model, defaults := longPlainModel("plain-test")
		upstream := &longUpstream{
			streams: []string{
				longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(longTextFrame("二", false), longFinishFrame(1, "", 10, 5, 15)),
			},
			gate: recorder.send,
		}
		var bSent sync.Once
		blockedNew := true
		ctx, progress := observeProgress(ContextWithAccountLease(context.Background(), leaseA), func(item ContinuationProgress) {
			if item.Stage != ContinuationWaiting {
				return
			}
			bSent.Do(func() {
				// A 等待中：重新预占的名额让窗口对新的选号已满；随后 B 发出
				if lease, _, _ := pool.TryAcquireFor(context.Background(), selection); lease != nil {
					blockedNew = false
					_ = lease.Release()
				}
				recorder.record(leaseB)
			})
		})
		request := legacyRequest(model.ID, true)
		request.LongOutputDefaultTokens = 1000
		summary := runLongWith(t, longClient(t, upstream, model, defaults), ctx, request)
		bSent.Do(func() { recorder.record(leaseB) })
		if summary.text != "一二" || len(summary.errs) != 0 {
			t.Fatalf("正文=%q 错误=%v", summary.text, summary.errs)
		}
		lives, times, _ := recorder.snapshot()
		if len(lives) != 3 || slices.Max(lives) > 2 {
			t.Fatalf("每次发送后窗口内的发送数 = %v，期望 3 次且始终不超过上限 2", lives)
		}
		if !waitedFor(progress(), 2, ContinuationWaitRate) || !blockedNew {
			t.Fatalf("第 2 轮应因其他租约的预占等窗口（等待中新选号取不到租约=%v）: %+v", blockedNew, progress())
		}
		// 依次为 A 第一轮、A 等待中 B 的发送、A 第二轮：第二轮正好在 A 第一轮的发送过期时发出
		if waited := times[2].Sub(times[0]); waited != window {
			t.Fatalf("A 的第二轮在第一轮发出后 %s 发出，期望正好等到第一轮的发送过期（%s）", waited, window)
		}
		if _, _, pending, _ := rateSnapshot(pool, longTestAccount); pending != 0 {
			t.Fatalf("全部发出后预占 = %d，期望 0", pending)
		}
	})
}

// TestLegacyContinuationWaitHoldsReservation 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestContinuationWaitHoldsReservation 原样搬来、按抗截断关闭的 long- 请求跑：续写的下一轮在等号池准入期间为租约占着一个每分钟名额（waitNextRound 的 ReserveContinuation）：
// 上限 1，第一轮以 max_tokens 结束后第二轮等第一轮的发送过期；等待期间账号的预占为 1、续写登记 1 项，第一轮的发送过期的那一刻
// （测试把窗口缩到 1ms）同账号新的选号仍取不到这个账号，不会与这一轮同时被准入、窗口内超过上限；第二轮发出后预占与登记都清空。
// 原先没有这次预占时，窗口一过期新的租约与第二轮会同时准入，上游返回分钟限额 429，这一轮失败、账号被冷却。
// 在 synctest 气泡里按假时钟走：第一轮的发送到第二轮准入时一定还在 400ms 的窗口里，第二轮一定先等窗口。原先按墙钟计，
// 第一轮结束到第二轮准入之间停顿超过 400ms 时第一轮的发送已出窗口，第二轮不等就发出、进度里没有等窗口，CI 上会偶发失败
func TestLegacyContinuationWaitHoldsReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 400 * time.Millisecond
		pool := newRateTestPool(t, window, 1, 2, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
		selection := AccountSelection{ModelID: indexTestModel, Method: "generateContent"}
		lease := mustTryAcquire(t, pool, selection)
		defer func() { _ = lease.Release() }()
		recorder := &sendRecorder{t: t, pool: pool}
		model, defaults := longPlainModel("plain-test")
		upstream := &longUpstream{
			streams: []string{
				longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(longTextFrame("二", false), longFinishFrame(1, "", 10, 5, 15)),
			},
			gate: recorder.send,
		}
		var once sync.Once
		var waiting struct {
			live, pending, continuing int
			admitted                  bool
		}
		ctx, progress := observeProgress(ContextWithAccountLease(context.Background(), lease), func(item ContinuationProgress) {
			if item.Stage != ContinuationWaiting || item.Round != 2 {
				return
			}
			once.Do(func() {
				// 第二轮等待中：第一轮的发送过期（窗口缩到 1ms），这一轮还没重新检查准入
				time.Sleep(5 * time.Millisecond)
				pool.SetRateWindowForTest(time.Millisecond)
				waiting.live, _, waiting.pending, _ = rateSnapshot(pool, longTestAccount)
				pool.mu.Lock()
				waiting.continuing = len(pool.byID[longTestAccount].rate.continuing)
				pool.mu.Unlock()
				if other, _, _ := pool.TryAcquireFor(context.Background(), selection); other != nil {
					waiting.admitted = true
					_ = other.Release()
				}
			})
		})
		request := legacyRequest(model.ID, true)
		request.LongOutputDefaultTokens = 1000
		summary := runLongWith(t, longClient(t, upstream, model, defaults), ctx, request)
		if summary.text != "一二" || len(summary.errs) != 0 || len(upstream.snapshot()) != 2 {
			t.Fatalf("正文=%q 错误=%v 调用=%d，期望两轮完整结束", summary.text, summary.errs, len(upstream.snapshot()))
		}
		if !waitedFor(progress(), 2, ContinuationWaitRate) {
			t.Fatalf("第 2 轮应等账号每分钟窗口: %+v", progress())
		}
		if waiting.live != 0 || waiting.pending != 1 || waiting.continuing != 1 || waiting.admitted {
			t.Fatalf("第 2 轮等待期间：窗口内发送=%d 预占=%d 续写登记=%d 新选号取得租约=%v，期望 0、1、1、取不到",
				waiting.live, waiting.pending, waiting.continuing, waiting.admitted)
		}
		pool.mu.Lock()
		pending, continuing := pool.byID[longTestAccount].rate.pending, len(pool.byID[longTestAccount].rate.continuing)
		pool.mu.Unlock()
		if pending != 0 || continuing != 0 {
			t.Fatalf("第 2 轮发出后预占=%d 续写登记=%d，期望都为 0", pending, continuing)
		}
	})
}

// TestLegacyContinuationReservationOrder 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestContinuationReservationOrder 原样搬来、按抗截断关闭的 long- 请求跑：同账号两个续写预占按登记先后发出：上限 1 时先登记的不等后登记的（否则两个续写互相等对方的预占），
// 后登记的等先登记的发出、再等它的发送过期；释放后登记清空。
// 在 synctest 气泡里按假时钟走：先登记的发出到后登记的判断准入之间假时钟不前进，后登记的正好要等一个完整的 400ms 窗口。
// 原先按墙钟计，这之间的停顿一比一地从等待里扣掉，超过 200ms 时等待不到半个窗口、超过 400ms 时已不用等，CI 上会偶发失败
func TestLegacyContinuationReservationOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 400 * time.Millisecond
		pool := newRateTestPool(t, time.Millisecond, 0, 2, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
		leaseA := mustTryAcquire(t, pool, rateTestSelection)
		leaseB := mustTryAcquire(t, pool, rateTestSelection)
		leaseA.RecordGenerationSent()
		leaseB.RecordGenerationSent()
		// 两个租约的第一轮都已发出并过了窗口
		time.Sleep(5 * time.Millisecond)
		pool.SetRateWindowForTest(time.Millisecond)
		pool.SetRateWindowForTest(window)
		if live, _, _, _ := rateSnapshot(pool, longTestAccount); live != 0 {
			t.Fatalf("窗口内还有 %d 次发送", live)
		}
		pool.SetAccountRateLimit(1)
		leaseA.ReserveContinuation(true)
		leaseB.ReserveContinuation(true)
		if admission := leaseA.continuationAdmission(indexTestModel, time.Now()); admission.wait != 0 {
			t.Fatalf("先登记的续写等了 %s，期望不等后登记的续写预占", admission.wait)
		}
		if admission := leaseB.continuationAdmission(indexTestModel, time.Now()); admission.wait <= 0 || admission.reason != ContinuationWaitRate {
			t.Fatalf("后登记的续写应等先登记的发出，得到 %s %q", admission.wait, admission.reason)
		}
		leaseA.RecordGenerationSent()
		if admission := leaseB.continuationAdmission(indexTestModel, time.Now()); admission.wait != window || admission.reason != ContinuationWaitRate {
			t.Fatalf("先登记的发出后，后登记的应正好等它的发送过期（%s），得到 %s %q", window, admission.wait, admission.reason)
		}
		if err := leaseB.Release(); err != nil {
			t.Fatal(err)
		}
		if err := leaseA.Release(); err != nil {
			t.Fatal(err)
		}
		pool.mu.Lock()
		rate := pool.byID[longTestAccount].rate
		pending, continuing := rate.pending, len(rate.continuing)
		pool.mu.Unlock()
		if pending != 0 || continuing != 0 {
			t.Fatalf("释放后预占=%d 续写登记=%d，期望都为 0", pending, continuing)
		}
		// 已释放的租约不再预占
		leaseA.ReserveContinuation(true)
		if _, _, pending, _ := rateSnapshot(pool, longTestAccount); pending != 0 {
			t.Fatalf("已释放的租约预占了 %d 个名额", pending)
		}
	})
}

// TestLegacyPrefillRejectedResendWaitsWindow 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestPrefillRejectedResendWaitsWindow 原样搬来、按抗截断关闭的 long- 请求跑：原生预填充被 400 拒绝后的重发同样等账号每分钟窗口（被拒的那次已计入窗口）：上限 2 时三次发送后
// 窗口内不超过 2；并在进程内记住这个模型，之后的请求直接补用户消息，不再白试一次。
// 在 synctest 气泡里按假时钟走：第一轮的发送到被拒的那次记入窗口、到重发准入时一定还在 600ms 的窗口里，重发正好在它过期时发出。
// 原先按墙钟计，第一轮结束到被拒的那次发送之间停顿超过约 600ms 时第一轮的发送已出窗口，窗口内的发送数成了 [1 1 2]，CI 上会偶发失败。
// 气泡里假时钟不会自己走，第一轮与被拒的那次会记在同一时刻、一起出窗口（发送数 [1 2 1]），分不出重发等的是哪一次发送：
// 假上游每次发送后让假时钟前进 1ms（确定的假时间，不是余量），发送数要正好是 [1 2 2]
func TestLegacyPrefillRejectedResendWaitsWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const window = 600 * time.Millisecond
		pool := newRateTestPool(t, window, 2, 2, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
		defer func() { _ = lease.Release() }()
		recorder := &sendRecorder{t: t, pool: pool}
		model, defaults := longPlainModel("gemini-3-flash-preview")
		forgetPrefillRejection(t, model.ID)
		rejected := &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}
		upstream := &longUpstream{
			streams: []string{
				longStream(longTextFrame("第一段", false), longFinishFrame(2, "", 10, 100, 110)),
				"",
				longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15)),
				longStream(longTextFrame("再一段", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(longTextFrame("又一段", false), longFinishFrame(1, "", 10, 5, 15)),
			},
			errs: map[int]error{1: rejected},
			gate: func(ctx context.Context) error {
				err := recorder.send(ctx)
				time.Sleep(time.Millisecond)
				return err
			},
		}
		client := longClient(t, upstream, model, defaults)
		ctx, progress := observeProgress(ContextWithAccountLease(context.Background(), lease), nil)
		request := legacyRequest(model.ID, true)
		request.LongOutputDefaultTokens = 356
		summary := runLongWith(t, client, ctx, request)
		if summary.text != "第一段第二段" || len(summary.errs) != 0 {
			t.Fatalf("正文=%q 错误=%v", summary.text, summary.errs)
		}
		lives, times, _ := recorder.snapshot()
		if !slices.Equal(lives, []int{1, 2, 2}) || !times[1].After(times[0]) || !times[2].Equal(times[0].Add(window)) {
			t.Fatalf("每次发送后窗口内的发送数 = %v、发送时刻 = %v，期望 [1 2 2]：重发正好等到第一轮的发送过期、不超过上限 2", lives, times)
		}
		if !waitedFor(progress(), 2, ContinuationWaitRate) {
			t.Fatalf("重发前应等账号每分钟窗口: %+v", progress())
		}
		// 之后的请求：直接补用户消息，只发两次
		summary = runLongWith(t, client, context.Background(), request)
		calls := upstream.snapshot()
		if summary.text != "再一段又一段" || len(calls) != 5 {
			t.Fatalf("正文=%q 调用=%d，期望第二个请求只发两次", summary.text, len(calls))
		}
		if contents := calls[4].request.Contents; len(contents) != 3 || contents[2].Role != RoleUser || contents[2].Parts[0].Text != PrefillContinuationPrompt {
			t.Fatalf("记住拒绝后应直接补用户消息: %+v", contents)
		}
		// 与客户端预填充共用 prefill.go 的记忆：按“模型 + 通道”（不分大小写、去掉 models/）保留 prefillRejectionTTL
		if !prefillRecentlyRejected(ChannelPlayground, "models/GEMINI-3-flash-preview", time.Now()) ||
			prefillRecentlyRejected(ChannelBuild, model.ID, time.Now()) ||
			prefillRecentlyRejected(ChannelPlayground, model.ID, time.Now().Add(prefillRejectionTTL+time.Second)) {
			t.Fatal("拒绝记录应按模型与通道（不分大小写、去掉 models/）保留 prefillRejectionTTL")
		}
	})
}

// TestLegacyContinuationEgressToken 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestContinuationEgressToken 原样搬来、按抗截断关闭的 long- 请求跑：出口被判定限流（令牌桶限速）时续写的下一轮同样消耗一个令牌：令牌桶已空时等到令牌可用再发，
// 消耗的令牌让之后的选择排在它后面；没有限速时不等。
// 在 synctest 气泡里按假时钟走：第一轮结束时清空的令牌桶到第 2 轮准入时一定还空着，第 2 轮正好在令牌可用时发出（清空后 hold 加一个
// 令牌间隔）。原先按墙钟计，清空令牌桶到第 2 轮准入之间停顿超过约 400ms 时令牌已经回来，第 2 轮不等就发出、进度里没有等出口令牌；
// 清空令牌桶到记下清空时刻之间停顿 350ms 时量出的等待只剩约 50ms、不到 hold 的 3/4，CI 上都会偶发失败
func TestLegacyContinuationEgressToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newEgressTestPool(2, longTestAccount)
		pool.mu.Lock()
		pool.egressWindow = 600 * time.Millisecond
		pool.mu.Unlock()
		pool.SetEgressRateLimit("", EgressLaneNormal, 6)
		rate := egressLane(pool, "", EgressLaneNormal)
		// 指定账户的选号不受出口门控，照常预占
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
		defer func() { _ = lease.Release() }()
		recorder := &sendRecorder{t: t, pool: pool}
		model, defaults := longPlainModel("plain-test")
		upstream := &longUpstream{
			streams: []string{
				longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(longTextFrame("二", false), longFinishFrame(1, "", 10, 5, 15)),
			},
			gate: recorder.send,
		}
		const hold = 300 * time.Millisecond
		// 出口窗口 600ms、限速 6 次的令牌间隔：续写不是主用，准入条件给主用留一个令牌，要等到清空后 hold 加一个令牌间隔
		const interval = 600 * time.Millisecond / 6
		var drainedAt time.Time
		ctx, progress := observeProgress(ContextWithAccountLease(context.Background(), lease), func(item ContinuationProgress) {
			if item.Stage == ContinuationRoundEnd && item.Next {
				// 第一轮结束时出口令牌桶已空 hold
				drainEgress(pool, rate, hold)
				drainedAt = time.Now()
			}
		})
		request := legacyRequest(model.ID, true)
		request.LongOutputDefaultTokens = 1000
		summary := runLongWith(t, longClient(t, upstream, model, defaults), ctx, request)
		if summary.text != "一二" || len(summary.errs) != 0 {
			t.Fatalf("正文=%q 错误=%v", summary.text, summary.errs)
		}
		_, times, _ := recorder.snapshot()
		if len(times) != 2 || times[1].Sub(drainedAt) != hold+interval {
			t.Fatalf("第 2 轮在令牌桶清空后 %s 发出，期望正好等到令牌可用（%s）", times[len(times)-1].Sub(drainedAt), hold+interval)
		}
		if !waitedFor(progress(), 2, ContinuationWaitEgress) {
			t.Fatalf("第 2 轮应报告等出口令牌: %+v", progress())
		}
		if status, _ := egressLaneSnapshot(pool, "", EgressLaneNormal); status.Pending != 0 || status.Sent1m != 2 {
			t.Fatalf("出口通道 预占=%d 发送=%d，期望 0 与 2", status.Pending, status.Sent1m)
		}
		// 关闭限速后续写不等出口
		pool.SetEgressRateLimit("", EgressLaneNormal, 0)
		lease.ReserveContinuation(true)
		if admission := lease.continuationAdmission(indexTestModel, time.Now()); admission.wait != 0 {
			t.Fatalf("没有出口限速时等了 %s（%s）", admission.wait, admission.reason)
		}
	})
}

// TestLegacyContinuationShortCooldownWait 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestContinuationShortCooldownWait 原样搬来、按抗截断关闭的 long- 请求跑：轮与轮交界时账号刚进入分钟限额这类短冷却：续写的下一轮等冷却结束再发（不直接发送后失败）；
// 长冷却（每日限额）不等，发送被冷却拦下后按 max_tokens 结束、已输出内容完整返回。在 synctest 气泡里按假时钟走：轮末写入的
// 300ms 分钟限额冷却到第 2 轮准入时一定还在，第 2 轮正好在冷却结束时发出。原先按墙钟计，写入冷却到第 2 轮准入之间停顿超过 300ms 时
// 冷却已到期，第 2 轮不等就发出、进度里没有“等账号短冷却”，CI 上会偶发失败
func TestLegacyContinuationShortCooldownWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		model, defaults := longPlainModel("plain-test")
		for _, test := range []struct {
			name   string
			hold   time.Duration
			reason string
			short  bool
		}{
			{name: "分钟限额", hold: 300 * time.Millisecond, reason: MinuteQuotaKind + ": test", short: true},
			{name: "每日限额", hold: 10 * time.Hour, reason: DailyQuotaKind + ": test"},
		} {
			pool := newRateTestPool(t, time.Minute, 0, 2, indexTestAccount(longTestAccount, BenefitTierFree, indexTestCatalog()))
			lease := mustTryAcquire(t, pool, AccountSelection{ModelID: indexTestModel, Method: "generateContent", AccountID: longTestAccount})
			recorder := &sendRecorder{t: t, pool: pool}
			upstream := &longUpstream{
				streams: []string{
					longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 100, 110)),
					longStream(longTextFrame("二", false), longFinishFrame(1, "", 10, 5, 15)),
				},
				gate: recorder.send,
			}
			var until time.Time
			ctx, progress := observeProgress(ContextWithAccountLease(context.Background(), lease), func(item ContinuationProgress) {
				if item.Stage == ContinuationRoundEnd && item.Next {
					until = time.Now().Add(test.hold)
					if err := pool.MarkCooldownIfGeneration(longTestAccount, "", pool.ModelAccessGeneration(longTestAccount), time.Now(), until, test.reason); err != nil {
						t.Errorf("%s: 写冷却: %v", test.name, err)
					}
				}
			})
			request := legacyRequest(model.ID, true)
			request.LongOutputDefaultTokens = 1000
			summary := runLongWith(t, longClient(t, upstream, model, defaults), ctx, request)
			_, times, errs := recorder.snapshot()
			if test.short {
				if summary.text != "一二" || len(times) != 2 || errs[1] != nil || !times[1].Equal(until) {
					t.Fatalf("%s: 正文=%q 发送=%v 错误=%v，期望等到冷却结束（%s）时发出第 2 轮", test.name, summary.text, times, errs, until)
				}
				if !waitedFor(progress(), 2, ContinuationWaitCooldown) {
					t.Fatalf("%s: 应报告等账号短冷却: %+v", test.name, progress())
				}
			} else {
				var cooling *AccountCoolingDownError
				if summary.text != "一" || len(errs) != 2 || !errors.As(errs[1], &cooling) || len(summary.errs) != 0 ||
					len(summary.finishes) != 1 || summary.finishes[0] != "max_tokens" {
					t.Fatalf("%s: 正文=%q 发送错误=%v 汇总=%+v，期望不等、被冷却拦下后按 max_tokens 结束", test.name, summary.text, errs, summary)
				}
				if waitedFor(progress(), 2, ContinuationWaitCooldown) {
					t.Fatalf("%s: 长冷却不应等待", test.name)
				}
			}
			_ = lease.Release()
		}
	})
}

// TestLegacyLongOutputSkippedReason 为第 2 步之前（27251b9 的 continuation_admission_test.go）的 TestLongOutputSkippedReason 原样搬来、按抗截断关闭的 long- 请求跑：long- 请求不续写时报告一次原因（按普通请求发送）；续写的请求不报告
func TestLegacyLongOutputSkippedReason(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("一", false), longFinishFrame(2, "", 10, 80, 90))}}
	request := legacyRequest(model.ID, true)
	request.LongOutputDefaultTokens = 80
	_, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 1 || len(progress) != 1 || progress[0].Stage != ContinuationSkipped ||
		!strings.Contains(progress[0].Stop, "总上限 80 不超过模型单轮上限 100") {
		t.Fatalf("调用=%d 进度=%+v，期望报告一次不续写的原因", len(calls), progress)
	}
	upstream = &longUpstream{streams: []string{longStream(longTextFrame("一", false), longFinishFrame(1, "", 10, 5, 15))}}
	request = legacyRequest(model.ID, false)
	if _, _, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request); len(progress) != 0 {
		t.Fatalf("不带 long- 的请求不应报告进度: %+v", progress)
	}
}

// TestLegacyLongOutputPolicyFrameNoExtend 为续写判断上与第 2 步之前不同的唯一一处（安全边界，判定表第 21 行）：抗截断关闭的 long- 本轮最后一个带内容的
// 帧形态异常（策略提示帧嫌疑）时，即使本轮以 max_tokens 结束（模拟续写）或上游要求官网续写（22 带续写 token），也不发延长轮，只发 1 次上游请求，
// 结束事件照上游原样（max_tokens，不附 provider_finish_reason）；形态正常时照第 2 步之前续写（对照）
func TestLegacyLongOutputPolicyFrameNoExtend(t *testing.T) {
	policyFrames := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	normalFrames := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, true, false)}
	plainModel, plainDefaults := longPlainModel("plain-test")
	argonModel, argonDefaults := longArgonModel()
	for _, test := range []struct {
		name     string
		model    Model
		defaults GenerationDefaults
		finish   string
		next     string
	}{
		{name: "模拟续写", model: plainModel, defaults: plainDefaults, finish: longFinishFrame(2, "", 10, 100, 110),
			next: longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))},
		{name: "官网续写", model: argonModel, defaults: argonDefaults, finish: longFinishFrame(22, "tok-1", 10, 32768, 32778),
			next: longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := legacyRequest(test.model.ID, true)
			request.LongOutputDefaultTokens = 10 * test.defaults.MaxOutputTokens
			upstream := &longUpstream{streams: []string{longStream(append(slices.Clone(policyFrames), test.finish)...), test.next}}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, test.model, test.defaults), upstream, context.Background(), request)
			summary := summarizeLong(events)
			if finish := rescueFinish(events); len(calls) != 1 || summary.text != "甲乙丙" || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != "" || len(summary.errs) != 0 {
				t.Fatalf("策略提示帧嫌疑：调用=%d 正文=%q 结束=%+v 错误=%v", len(calls), summary.text, finish, summary.errs)
			}
			if ends := roundEnds(progress); len(ends) != 1 || ends[0].Next || ends[0].Stop != legacyPolicyFrameStop {
				t.Fatalf("每轮进度 = %+v", ends)
			}
			if result := rescueResult(progress); result.Stage != 0 {
				t.Fatalf("legacy 不报告抗截断结果: %+v", result)
			}
			// 对照：形态正常时照第 2 步之前续写（发出第二轮）
			upstream = &longUpstream{streams: []string{longStream(append(slices.Clone(normalFrames), test.finish)...), test.next}}
			events, calls, _ = rescueRunRequest(t, longClient(t, upstream, test.model, test.defaults), upstream, context.Background(), request)
			if summary := summarizeLong(events); len(calls) != 2 || summary.text != "甲乙丙写完了。" || rescueFinish(events).FinishReason != "stop" {
				t.Fatalf("形态正常：调用=%d 正文=%q 结束=%+v", len(calls), summary.text, rescueFinish(events))
			}
		})
	}
}

// 抗截断关闭的 long- 本来就不续写的轮次（完成帧 stop 写完、官网续写没有续写 token、第二轮 stop 写完）即使最后一个带内容的帧形态异常，
// 每轮进度的原因与结束事件也照抗截断之前写（安全边界只改本来要发延长轮的轮次，见 legacyPolicyFrameStop）
func TestLegacyLongOutputPolicyFrameStopUnchanged(t *testing.T) {
	policyFrames := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false)}
	plainModel, plainDefaults := longPlainModel("plain-test")
	argonModel, argonDefaults := longArgonModel()
	for _, test := range []struct {
		name     string
		model    Model
		defaults GenerationDefaults
		streams  []string
		text     string
		finish   string
		stops    []string
	}{
		{name: "模拟续写第一轮 stop", model: plainModel, defaults: plainDefaults,
			streams: []string{longStream(append(slices.Clone(policyFrames), longFinishFrame(1, "", 10, 5, 15))...)},
			text:    "甲乙丙", finish: "stop", stops: []string{"上游结束"}},
		{name: "官网续写第一轮 stop", model: argonModel, defaults: argonDefaults,
			streams: []string{longStream(append(slices.Clone(policyFrames), longFinishFrame(1, "", 10, 5, 15))...)},
			text:    "甲乙丙", finish: "stop", stops: []string{"上游结束"}},
		{name: "官网续写 22 没有续写 token", model: argonModel, defaults: argonDefaults,
			streams: []string{longStream(append(slices.Clone(policyFrames), longFinishFrame(22, "", 10, 32768, 32778))...)},
			text:    "甲乙丙", finish: "max_tokens", stops: []string{"上游要求续写但没有续写 token，按 max_tokens 结束"}},
		{name: "模拟续写第二轮 stop", model: plainModel, defaults: plainDefaults,
			streams: []string{
				longStream(longTextFrame("开头。", false), longFinishFrame(2, "", 10, 100, 110)),
				longStream(append(slices.Clone(policyFrames), longFinishFrame(1, "", 10, 5, 15))...),
			},
			text: "开头。甲乙丙", finish: "stop", stops: []string{"", "上游结束"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := legacyRequest(test.model.ID, true)
			request.LongOutputDefaultTokens = 10 * test.defaults.MaxOutputTokens
			upstream := &longUpstream{streams: test.streams}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, test.model, test.defaults), upstream, context.Background(), request)
			summary := summarizeLong(events)
			if finish := rescueFinish(events); len(calls) != len(test.streams) || summary.text != test.text || finish.FinishReason != test.finish ||
				finish.ProviderReason != "" || len(summary.errs) != 0 {
				t.Fatalf("调用=%d 正文=%q 结束=%+v 错误=%v", len(calls), summary.text, finish, summary.errs)
			}
			ends := roundEnds(progress)
			if len(ends) != len(test.stops) {
				t.Fatalf("每轮进度 = %+v", ends)
			}
			for i, end := range ends {
				if end.Stop != test.stops[i] || end.Next != (i < len(test.stops)-1) {
					t.Fatalf("第 %d 轮进度 = %+v，期望原因 %q", i+1, end, test.stops[i])
				}
			}
		})
	}
}

// TestLegacyOfficialMissingRoundUsage 抗截断关闭的 long- 官网续写第二轮起上游没有给出用量（中途出错，或正常写完却没带用量、用量读不出）：这一轮只有本地估算的
// 输出，按模拟方式并入，合并后的输入与总量基准保留之前各轮的（原先按官网方式合并，交给客户端与账本的输入变成 0）；这一轮给出过用量时照官网方式，输入取
// 这一轮的。parity 的各例另与抗截断开着的 long- 在同样的上游下比较（两份续写循环的合并用量相同；流尾 429 在那边同样以这一轮结束，不发救援轮）
func TestLegacyOfficialMissingRoundUsage(t *testing.T) {
	const quota = `[8,"Resource has been exhausted (e.g. check quota)."]`
	first := longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 100, 32000, 32100))
	partial := longTextFrame("写到一半的第二段", false)
	model, defaults := longArgonModel()
	run := func(t *testing.T, request GenerateRequest, streams []string, finish string) Usage {
		t.Helper()
		upstream := &longUpstream{streams: streams}
		summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if len(calls) != len(streams) || len(summary.errs) != 0 || len(summary.usages) != 1 || len(summary.finishes) != 1 || summary.finishes[0] != finish {
			t.Fatalf("调用=%d %+v，期望 %d 轮、合并用量一次、以 %s 结束", len(calls), summary, len(streams), finish)
		}
		return summary.usages[0]
	}
	for _, test := range []struct {
		name    string
		streams []string
		// input、output 为合并后的输入与上游给出的正文之和；estimated 为正文里另有本地估算的部分（大于 0，数值不写死）
		input, output int64
		estimated     bool
		parity        bool
		finish        string
	}{
		{name: "一发出就流尾报错", streams: []string{first, regenStream(quota)}, input: 100, output: 32000, parity: true, finish: "max_tokens"},
		{name: "有正文之后流尾报错", streams: []string{first, regenStream(quota, partial)}, input: 100, output: 32000, estimated: true, parity: true, finish: "max_tokens"},
		{name: "有正文之后断流", streams: []string{first, `[[` + partial}, input: 100, output: 32000, estimated: true, finish: "max_tokens"},
		{
			name:    "第三轮中途出错保留前两轮合并后的输入",
			streams: []string{first, longStream(partial, longFinishFrame(22, "tok-2", 110, 32768, 32878)), regenStream(quota, partial)},
			input:   110, output: 32000 + 32768, estimated: true, parity: true, finish: "max_tokens",
		},
		{
			name:    "出错之前给出过用量",
			streams: []string{first, regenStream(quota, partial, longFinishFrame(22, "tok-2", 120, 30, 150))},
			input:   120, output: 32030, parity: true, finish: "max_tokens",
		},
		{
			name:    "正常写完",
			streams: []string{first, longStream(partial, longFinishFrame(1, "", 120, 30, 150))},
			input:   120, output: 32030, parity: true, finish: "stop",
		},
		{
			name:    "正常写完但没有给出用量",
			streams: []string{first, longStream(partial, longFinishFrame(1, ""))},
			input:   100, output: 32000, estimated: true, parity: true, finish: "stop",
		},
		{
			name:    "正常写完但用量读不出",
			streams: []string{first, longStream(partial, `[[[null,1]],null,"x"]`)},
			input:   100, output: 32000, estimated: true, parity: true, finish: "stop",
		},
		{
			name:    "要求续写的第二轮没有给出用量，第三轮给出了",
			streams: []string{first, longStream(partial, longFinishFrame(22, "tok-2")), longStream(partial, longFinishFrame(1, "", 130, 30, 160))},
			input:   130, output: 32030, estimated: true, parity: true, finish: "stop",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			usage := run(t, legacyRequest(model.ID, true), test.streams, test.finish)
			estimate := usage.OutputTokens - test.output
			if usage.InputTokens != test.input || (estimate > 0) != test.estimated || estimate < 0 || usage.TotalTokens != usage.InputTokens+usage.OutputTokens {
				t.Fatalf("合并用量 = %+v，期望输入 %d、正文 %d（另有估算=%v）、总量为两者之和", usage, test.input, test.output, test.estimated)
			}
			if test.parity {
				if other := run(t, longRequest(model.ID, true), test.streams, test.finish); other != usage {
					t.Fatalf("抗截断关闭 %+v，抗截断开着 %+v，期望合并用量相同", usage, other)
				}
			}
		})
	}
}

package aistudio

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 抗截断第 7 步 at7b（long- 已交出后的救援换号，docs/anti-truncation.md 3.12.2 long- 部分、3.12.3 与第 5 节第 7 步第 2–5 条、安全必测第 6、11 条）的
// aistudio 测试：long- 请求的续写循环因 429/401/由 429 写入的额度类冷却交出 *ResumableError（作为流内错误，之前各轮的正文已交出；这一轮及以前的用量、
// 结束事件都不发出），换号后的 Generate 按续写状态接着写（只交出新账号写的部分，用量合并且只出一次）；long- 的续写运行只试一个新账号，新账号第 0 轮
// 一个字都没有就又失败也计一次换号。生成服务一侧见 app 包 long_resume_switch_test.go

// resumeLongRequest 为允许救援换号的 long- 请求（“只救援”计划）
func resumeLongRequest(model string) GenerateRequest {
	request := rescueRequest(model)
	request.ResumeSwitch = true
	return request
}

// longHandover 返回 long- 交出续写状态时的事件：之前交出的事件与最后一个 *ResumableError（必须是最后一个事件，前面没有用量与结束事件）
func longHandover(t *testing.T, events []Event) ([]Event, *ResumableError) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("没有事件")
	}
	last := events[len(events)-1]
	var resumable *ResumableError
	if last.Kind != EventError || !errors.As(last.Err, &resumable) || resumable.State == nil {
		t.Fatalf("最后一个事件应是 *ResumableError，得到 %+v", events)
	}
	before := events[:len(events)-1]
	for _, event := range before {
		if event.Kind == EventUsage || event.Kind == EventFinish || event.Kind == EventError {
			t.Fatalf("交出续写状态之前不应有用量、结束或错误事件: %+v", events)
		}
	}
	return before, resumable
}

// TestResumeLongHandsOverAndContinues long- 已交出正文后，救援轮输出中途遇流尾 429、401（第 5 节第 7 步第 2 条的 aistudio 部分）：之前各轮的正文照常
// 交出，这一轮的错误换成 *ResumableError 作为最后一个流内事件（用量与结束事件不发出），先报告一次“准备换号”（只写日志，没有续写失败）；续写状态
// 不带扣住内容（之前各轮已交给客户端）。换号后的 Generate 第 0 轮直接是续写轮（模型轮为已写正文），只交出新账号写的部分，用量各轮合并且只出一次，
// 第 0 轮登记结束函数，recovery 带 switch
func TestResumeLongHandsOverAndContinues(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		name, trailer, cause string
	}{
		{"429", resumeQuotaTrailer, ResumeCauseQuota},
		{"401", resumeAuthTrailer, ResumeCauseAuth},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(usageTextFrame("第一段，", 100, 4)),
				regenStream(test.trailer, usageTextFrame("第二段，", 200, 4)),
				longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 300, 5, 305)),
			}}
			client := resumeClient(t, upstream, model, defaults)
			request := resumeLongRequest(model.ID)
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"}}
			events, calls, progress := rescueRunRequest(t, client, upstream, context.Background(), request)
			delivered, resumable := longHandover(t, events)
			if summary := summarizeLong(delivered); summary.text != "第一段，第二段，" {
				t.Fatalf("交出之前的正文 = %+v", summary)
			}
			if len(calls) != 2 || resumable.Reason != test.cause || resumable.Round != 2 || !resumable.Output || resumable.Bytes != len("第一段，第二段，") {
				t.Fatalf("调用=%d 交出=%+v", len(calls), resumable)
			}
			switching := progressStages(progress, ContinuationSwitching)
			if len(switching) != 1 || switching[0].Round != 2 || switching[0].Stop != test.cause || len(rescueFailed(progress)) != 0 {
				t.Fatalf("应只报告一次准备换号、不报告续写失败: %+v", progress)
			}
			if result := rescueResult(progress); result.Result != "" || result.Recovery != "" {
				t.Fatalf("交出续写状态时不报告最终结果: %+v", result)
			}
			state := resumable.State
			if state.round != 2 || len(state.held) != 0 || state.run.switches != 1 || state.text != "第一段，第二段，" || state.merged == nil {
				t.Fatalf("续写状态 = 轮次 %d 扣住 %d 换号 %d 已写 %q", state.round, len(state.held), state.run.switches, state.text)
			}

			events, calls, progress = resumeOn(t, client, upstream, request, resumeAccountB, state)
			if len(calls) != 3 || calls[2].account != resumeAccountB {
				t.Fatalf("换号后应在新账号上只发一轮: %+v", calls)
			}
			contents := calls[2].request.Contents
			if len(contents) != 3 || contents[1].Role != RoleAssistant || contents[1].Parts[0].Text != "第一段，第二段，" ||
				!strings.HasPrefix(contents[2].Parts[0].Text, ContinuationPrompt) {
				t.Fatalf("第 0 轮应直接是续写轮: %+v", contents)
			}
			// 安全必测第 7 条：换号后的续写轮 safetySettings 与 tools 与第一轮逐字节相同
			for _, field := range []int{5, 6} {
				if !reflect.DeepEqual(calls[2].body[field], calls[0].body[field]) {
					t.Fatalf("换号后续写轮的字段 %d 与第一轮不同: %v / %v", field, calls[2].body[field], calls[0].body[field])
				}
			}
			summary := summarizeLong(events)
			if summary.text != "第三段。" || len(summary.finishes) != 1 || summary.finishes[0] != "stop" || len(summary.usages) != 1 || len(summary.errs) != 0 {
				t.Fatalf("换号后只交出新账号写的部分: %+v", summary)
			}
			if usage := summary.usages[0]; usage.InputTokens != 100 || usage.OutputTokens != 13 || usage.TotalTokens != 113 {
				t.Fatalf("用量应各轮合并且只算一次: %+v", usage)
			}
			first := progressStages(progress, ContinuationFirstRound)
			if len(first) != 1 || first[0].Round != 3 || first[0].Interrupt == nil {
				t.Fatalf("第 0 轮登记的结束函数 = %+v", first)
			}
			if result := rescueResult(progress); result.Result != "recovered" || result.Recovery != "recovered:interrupted,switch" || result.Rescues != 2 {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

// TestResumeLongRunCountsEverySwitch long- 的续写运行只试一个新账号（docs/anti-truncation.md 3.12.3）：新账号第 0 轮发送就 429（一个字都没有）时交出的
// *ResumableError 不带“已有上游输出”标记（生成服务按首事件错误处理这个账号），但照样计一次换号、记 switch（full- 由换号循环再换、不计）；换号 2 次后
// 第三个账号又是 429 时不再交出，按判定表第 14 行体面结束（失败进度带 NoOwnOutput）
func TestResumeLongRunCountsEverySwitch(t *testing.T) {
	model, defaults := rescueModel()
	quota := &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	upstream := &longUpstream{
		streams: []string{regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4))},
		errs:    map[int]error{1: quota, 2: quota},
	}
	client := resumeClient(t, upstream, model, defaults)
	request := resumeLongRequest(model.ID)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	_, first := longHandover(t, events)
	if first.State.run.switches != 1 || !first.Output {
		t.Fatalf("第 1 次换号 = %+v，次数 %d", first, first.State.run.switches)
	}
	events, _, progress := resumeOn(t, client, upstream, request, resumeAccountB, first.State)
	again := resumableFrom(t, events)
	if again.Output || again.State.run.switches != 2 || again.Round != 2 || again.State.round != 1 || again.State.text != "第一段，" {
		t.Fatalf("新账号第 0 轮发送就 429：交出 %+v 次数 %d 轮次 %d", again, again.State.run.switches, again.State.round)
	}
	if len(progressStages(progress, ContinuationSwitching)) != 1 || len(rescueFailed(progress)) != 0 {
		t.Fatalf("进度 = %+v", progress)
	}
	if first.State.run.switches != 1 {
		t.Fatalf("原状态不应被改: %d", first.State.run.switches)
	}

	events, calls, progress := resumeOn(t, client, upstream, request, longTestAccount, again.State)
	finish := rescueFinish(events)
	failed := rescueFailed(progress)
	summary := summarizeLong(events)
	if len(calls) != 3 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || summary.text != "" ||
		len(summary.usages) != 1 || summary.usages[0].OutputTokens != 4 || len(failed) != 1 || !failed[0].NoOwnOutput {
		t.Fatalf("换号 2 次后又是 429：调用=%d 结束=%+v 汇总=%+v 失败=%+v", len(calls), finish, summary, failed)
	}
	if result := rescueResult(progress); result.Recovery != "partial:switch,switch,4xx" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestResumeLongStopSequenceAcrossSeam long- 交出续写状态时，停止序列匹配器暂存、还没放行的正文（可能是跨在接缝上的停止序列的开头）不交给客户端，
// 随状态交出（判定表 3.4：在合并后的流上匹配）：接手的 Generate 接着匹配，跨接缝同样命中、按 stop_sequence 结束，命中时的本地用量按合并后的输出算
// （与同账号断点续写相同）；换不成号时照已写内容交出
func TestResumeLongStopSequenceAcrossSeam(t *testing.T) {
	model, defaults := rescueModel()
	client := func(upstream *longUpstream) *Client {
		client, err := NewClient(ClientOptions{Transport: resumeCountTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		catalog := modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
		client.catalogs[longTestAccount], client.catalogs[resumeAccountB] = catalog, catalog
		return client
	}
	request := resumeLongRequest(model.ID)
	request.Config.StopSequences = []string{"结束吧"}
	after := longStream(longTextFrame("吧之后不应交出", false), longFinishFrame(1, "", 300, 5, 305))

	// 对照：同账号断点续写（第一轮断流）
	upstream := &longUpstream{streams: []string{longStream(usageTextFrame("第一段，结束", 100, 4)), after}}
	controlEvents, _, _ := rescueRunRequest(t, client(upstream), upstream, context.Background(), request)
	control := summarizeLong(controlEvents)
	if control.text != "第一段，" || rescueFinish(controlEvents).FinishReason != "stop_sequence" || len(control.usages) != 1 {
		t.Fatalf("对照：汇总=%+v", control)
	}

	upstream = &longUpstream{streams: []string{regenStream(resumeQuotaTrailer, usageTextFrame("第一段，结束", 100, 4)), after}}
	switched := client(upstream)
	events, _, _ := rescueRunRequest(t, switched, upstream, context.Background(), request)
	delivered, resumable := longHandover(t, events)
	state := resumable.State
	if summarizeLong(delivered).text != "第一段，" || state.stopPending != "结束" || len(state.held) != 0 || len(state.observed.visible) == 0 {
		t.Fatalf("交出：已交出 %q 暂存 %q 扣住 %d 观察 %d", summarizeLong(delivered).text, state.stopPending, len(state.held), len(state.observed.visible))
	}
	if given, _, _ := state.clone().GiveUp(context.Background(), "没有可换的账号", errors.New("没有可换的账号")); summarizeLong(given).text != "结束" ||
		rescueFinish(given).FinishReason != "max_tokens" {
		t.Fatalf("换不成时暂存的正文应照已写内容交出: %+v", given)
	}
	events, _, _ = resumeOn(t, switched, upstream, request, resumeAccountB, state)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if summary.text != "" || finish.FinishReason != "stop_sequence" || finish.StopSequence != "结束吧" || len(summary.usages) != 1 ||
		summary.usages[0] != control.usages[0] {
		t.Fatalf("跨接缝：汇总=%+v 结束=%+v，对照用量 %+v", summary, finish, control.usages[0])
	}
}

// TestResumeLongSwitchBeforeSend long- 发送救援轮前发现账号处于由 429 写入的额度类冷却（判定表第 14a 行）：换号、新账号原样重发这一轮；需要验证账号与
// 单模型 403 阶梯冷却不换号，交出已写内容、标“没写完”（安全必测第 11 条）
func TestResumeLongSwitchBeforeSend(t *testing.T) {
	model, defaults := rescueModel()
	until := time.Now().Add(time.Hour)
	for _, test := range []struct {
		name, reason string
		switches     bool
	}{
		{"每日限额", DailyQuotaKind + ": quota", true},
		{"需要验证账号", ModelVerifyRequiredReason, false},
		{"单模型 403 阶梯冷却", ForbiddenModelReasonPrefix + "denied", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			sends := 0
			upstream := &longUpstream{streams: []string{
				longStream(usageTextFrame("第一段，", 100, 4)),
				"",
				longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305)),
			}}
			upstream.gate = func(ctx context.Context) error {
				sends++
				if sends == 2 {
					return &AccountCoolingDownError{AccountID: longTestAccount, Until: until, Reason: test.reason}
				}
				return nil
			}
			client := resumeClient(t, upstream, model, defaults)
			events, calls, progress := rescueRunRequest(t, client, upstream, context.Background(), resumeLongRequest(model.ID))
			if !test.switches {
				finish := rescueFinish(events)
				var cooling *AccountCoolingDownError
				failed := rescueFailed(progress)
				if len(calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
					summarizeLong(events).text != "第一段，" || len(failed) != 1 || !errors.As(failed[0].Err, &cooling) ||
					len(progressStages(progress, ContinuationSwitching)) != 0 {
					t.Fatalf("不换号：调用=%d 结束=%+v 失败=%+v", len(calls), finish, failed)
				}
				return
			}
			delivered, resumable := longHandover(t, events)
			if summarizeLong(delivered).text != "第一段，" || resumable.Reason != ResumeCauseCooling || resumable.State.round != 1 {
				t.Fatalf("交出 = %+v", resumable)
			}
			events, calls, _ = resumeOn(t, client, upstream, resumeLongRequest(model.ID), resumeAccountB, resumable.State)
			if len(calls) != 3 || calls[2].account != resumeAccountB || summarizeLong(events).text != "接着写完。" {
				t.Fatalf("应在新账号上原样重发这一轮: 调用 %+v 事件 %+v", calls, events)
			}
		})
	}
}

// TestResumeLongOfficialPlan long- 官网续写计划（能力码 91）中途因 429 换号：换号后按模拟续写接着写（新账号没有能力码 91 也一样，第 5 节第 7 步第 5 条），
// recovery 带 official_break 与 switch
func TestResumeLongOfficialPlan(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		regenStream(resumeQuotaTrailer, usageTextFrame("官网续写写到一半，", 100, 8)),
		longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305)),
	}}
	client := longClient(t, upstream, model, defaults)
	plain := Model{ID: model.ID, Methods: model.Methods, InputTokenLimit: model.InputTokenLimit, OutputTokenLimit: 65536, Capabilities: map[string]bool{"chat_model": true}}
	client.catalogs[resumeAccountB] = modelCatalog{models: []Model{plain}, entries: map[string]modelEntry{plain.ID: {model: plain, defaults: GenerationDefaults{MaxOutputTokens: 65536}}}}
	request := longRequest(model.ID, true)
	request.ResumeSwitch = true
	events, calls, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	delivered, resumable := longHandover(t, events)
	if len(calls) != 1 || len(wireConfig(t, calls[0].body)) != 46 || summarizeLong(delivered).text != "官网续写写到一半，" {
		t.Fatalf("第一轮应按官网续写编码并照常交出: %+v", calls)
	}
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, resumable.State)
	body := calls[1].body
	if len(calls) != 2 || calls[1].request.continuation != nil || len(wireConfig(t, body)) >= 46 {
		t.Fatalf("换号后应按模拟续写编码: %v", body)
	}
	if contents := calls[1].request.Contents; len(contents) != 3 || contents[1].Parts[0].Text != "官网续写写到一半，" {
		t.Fatalf("模型轮 = %+v", contents)
	}
	if summary := summarizeLong(events); summary.text != "接着写完。" || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}
	if result := rescueResult(progress); !strings.Contains(result.Recovery, "official_break") || !strings.Contains(result.Recovery, "switch") {
		t.Fatalf("结果 = %+v", result)
	}
}

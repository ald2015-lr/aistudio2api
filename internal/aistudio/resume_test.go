package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 抗截断第 7 步 at7a（救援换号的共同部分与 full- 扣住阶段，docs/anti-truncation.md 3.12、判定表第 14a 行、3.6.5 的 W12 与第 5 节第 7 步第 1、3、4、5
// 条与安全必测第 6、11 条）的 aistudio 测试：续写循环因 429/401/由 429 写入的额度类冷却交出 *ResumableError（只写日志的“准备换号”进度，不报告
// ContinuationFailed），换号后的 Generate 按续写状态接着写（第 0 轮直接是续写轮，之前各轮的正文先放进扣住缓冲，用量与计数接着算），不换号的情形
// 照原来体面结束。生成服务的换号循环见 app 包 resume_switch_test.go

// resumeAccountB 为换号后的新账号（目录与 longTestAccount 相同）
const resumeAccountB = "b@example.com"

// resumeQuotaTrailer、resumeAuthTrailer 为流尾 429（额度类）与 401（登录失效）
const (
	resumeQuotaTrailer = `[8,"Resource has been exhausted (e.g. check quota)."]`
	resumeAuthTrailer  = `[16,"Request had invalid authentication credentials"]`
)

// resumeClient 返回两个账号目录相同的 Client
func resumeClient(t *testing.T, upstream *longUpstream, model Model, defaults GenerationDefaults) *Client {
	t.Helper()
	client := longClient(t, upstream, model, defaults)
	client.catalogs[resumeAccountB] = client.catalogs[longTestAccount]
	return client
}

// resumeRequest 为允许救援换号的 full- 请求（“只救援”计划）
func resumeRequest(model string) GenerateRequest {
	request := fullRequest(model)
	request.ResumeSwitch = true
	return request
}

// resumableFrom 返回事件流里唯一的错误（必须是 *ResumableError，且没有别的事件）
func resumableFrom(t *testing.T, events []Event) *ResumableError {
	t.Helper()
	var resumable *ResumableError
	if len(events) != 1 || events[0].Kind != EventError || !errors.As(events[0].Err, &resumable) || resumable.State == nil {
		t.Fatalf("应只交出一个 *ResumableError，得到 %+v", events)
	}
	return resumable
}

// resumeOn 在 account 上按续写状态接着写
func resumeOn(t *testing.T, client *Client, upstream *longUpstream, request GenerateRequest, account string, state *ResumeState) ([]Event, []longCall, []ContinuationProgress) {
	t.Helper()
	request.AccountID = account
	request.Resume = state
	return rescueRunRequest(t, client, upstream, context.Background(), request)
}

// TestResumeSwitchCause 换号的触发只认 429（额度类）、401 与由 429 写入的额度类冷却（判定表第 14a 行、安全必测第 6、11 条）：需要验证账号、
// 单模型 403 阶梯冷却、连续 403 自动暂停与其他冷却、403、504、过载、输入超过上限的 429 都不换号
func TestResumeSwitchCause(t *testing.T) {
	until := time.Now().Add(time.Hour)
	for _, test := range []struct {
		name  string
		err   error
		cause string
	}{
		{"429 额度类", &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}, ResumeCauseQuota},
		{"包在发送错误里的 429", errors.Join(errors.New("发送"), &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8}), ResumeCauseQuota},
		{"401", &RPCError{Method: "GenerateContent", StatusCode: http.StatusUnauthorized, Code: 16}, ResumeCauseAuth},
		{"每日限额冷却", &AccountCoolingDownError{Until: until, Reason: DailyQuotaKind + ": quota"}, ResumeCauseCooling},
		{"分钟限额冷却", &AccountCoolingDownError{Until: until, Reason: MinuteQuotaKind + ": quota"}, ResumeCauseCooling},
		{"限流冷却", &AccountCoolingDownError{Until: until, Reason: RateLimitKind}, ResumeCauseCooling},
		{"需要验证账号（整户）", &AccountCoolingDownError{Until: until, Reason: VerifyRequiredPauseReason}, ""},
		{"需要验证账号（单模型）", &AccountCoolingDownError{Until: until, Reason: ModelVerifyRequiredReason}, ""},
		{"单模型 403 阶梯冷却", &AccountCoolingDownError{Until: until, Reason: ForbiddenModelReasonPrefix + "denied"}, ""},
		{"连续 403 自动暂停", &AccountCoolingDownError{Until: until, Reason: "10 分钟内 2 个模型连续 3 " + ForbiddenPauseReasonSuffix}, ""},
		{"其他冷却", &AccountCoolingDownError{Until: until, Reason: "暂时故障"}, ""},
		{"403", &RPCError{Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7}, ""},
		{"504", &RPCError{Method: "GenerateContent", StatusCode: http.StatusGatewayTimeout, Code: 4}, ""},
		{"过载", &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "The model is overloaded."}, ""},
		{"输入超过上限的 429", &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
			Message: "The input token count exceeds the maximum number of tokens allowed 131072."}, ""},
		{"Drive 的 401", &RPCError{Method: "DriveUpload", StatusCode: http.StatusUnauthorized, Code: 16}, ""},
	} {
		cause, ok := resumeSwitchCause(test.err)
		if ok != (test.cause != "") || cause != test.cause {
			t.Errorf("%s：原因=%q ok=%v，期望 %q", test.name, cause, ok, test.cause)
		}
	}
}

// TestResumeSwitchHandsOverAndContinues full- 扣住期间已得到正文后，救援轮输出中途遇流尾 429、401：不体面结束，先报告“准备换号”（只写日志、没有
// ContinuationFailed），交出 *ResumableError（这一轮及以前的用量、结束事件都不发出）；换号后的 Generate 第 0 轮直接是续写轮（模型轮为已写正文、补续写
// 提示、思考降到最低），之前各轮的正文先放进扣住缓冲，最终一次放出，用量各轮合并且只出一次，recovery 带 switch
func TestResumeSwitchHandsOverAndContinues(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		name, trailer, cause string
	}{
		{"429", resumeQuotaTrailer, ResumeCauseQuota},
		{"401", resumeAuthTrailer, ResumeCauseAuth},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(usageTextFrame("第一段，", 100, 4), richGroundingFrame("https://example.com/a", 0, 6, "查询")),
				regenStream(test.trailer, usageTextFrame("第二段，", 200, 4)),
				longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 300, 5, 305)),
			}}
			client := resumeClient(t, upstream, model, defaults)
			request := resumeRequest(model.ID)
			request.Config.ReasoningEffort = "high"
			// 安全必测第 7、9 条：换号后续写轮的 safetySettings、系统指令（含结束标记规则）与 tools 与第一轮逐字节相同
			request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"}}
			request.System = "系统提示"
			clock := &fakeFirstEventClock{restartOK: true}
			events, calls, progress := rescueRunRequest(t, client, upstream, ContextWithFirstEventClock(context.Background(), clock), request)
			resumable := resumableFrom(t, events)
			if len(calls) != 2 || resumable.Reason != test.cause || resumable.Round != 2 || !resumable.Output || resumable.Bytes != len("第一段，第二段，") {
				t.Fatalf("调用=%d 交出=%+v", len(calls), resumable)
			}
			var rpcError *RPCError
			if !errors.As(resumable, &rpcError) {
				t.Fatalf("错误链上应带原错误: %v", resumable)
			}
			switching := progressStages(progress, ContinuationSwitching)
			if len(switching) != 1 || switching[0].Round != 2 || switching[0].Stop != test.cause || switching[0].VisibleBytes != len("第一段，第二段，") ||
				len(rescueFailed(progress)) != 0 {
				t.Fatalf("应只报告一次准备换号、不报告续写失败: %+v", progress)
			}
			if result := rescueResult(progress); result.Result != "" || result.Recovery != "" {
				t.Fatalf("交出续写状态时不报告最终结果: %+v", result)
			}
			if resumable.State.round != 2 || len(resumable.State.held) != 3 || resumable.State.run.switches != 1 {
				t.Fatalf("续写状态 = 轮次 %d 扣住 %d 换号 %d", resumable.State.round, len(resumable.State.held), resumable.State.run.switches)
			}

			clock = &fakeFirstEventClock{restartOK: true}
			resumed := request
			resumed.AccountID, resumed.Resume = resumeAccountB, resumable.State
			events, calls, progress = rescueRunRequest(t, client, upstream, ContextWithFirstEventClock(context.Background(), clock), resumed)
			if len(calls) != 3 || calls[2].account != resumeAccountB || calls[2].request.AccountID != resumeAccountB {
				t.Fatalf("换号后应在新账号上只发一轮: %+v", calls)
			}
			contents := calls[2].request.Contents
			if len(contents) != 3 || contents[1].Role != RoleAssistant || contents[1].Parts[0].Text != "第一段，第二段，" || contents[2].Role != RoleUser ||
				!strings.HasPrefix(contents[2].Parts[0].Text, ContinuationPrompt) {
				t.Fatalf("第 0 轮应直接是续写轮: %+v", contents)
			}
			if calls[2].request.Config.ReasoningEffort != "minimal" || *calls[2].request.Config.MaxOutputTokens != 8192-8 {
				t.Fatalf("续写轮思考 %q、上限 %d", calls[2].request.Config.ReasoningEffort, *calls[2].request.Config.MaxOutputTokens)
			}
			if !calls[0].request.endMarker || !calls[2].request.endMarker {
				t.Fatalf("换号前后都应带结束标记: %v %v", calls[0].request.endMarker, calls[2].request.endMarker)
			}
			for _, field := range []int{2, 5, 6} {
				if !reflect.DeepEqual(calls[2].body[field], calls[0].body[field]) {
					t.Fatalf("换号后续写轮的字段 %d 与第一轮不同: %v / %v", field, calls[2].body[field], calls[0].body[field])
				}
			}
			if calls[0].body[5] == nil || calls[0].body[2] == nil {
				t.Fatalf("第一轮应带系统指令与 safetySettings: %v", calls[0].body)
			}
			summary := summarizeLong(events)
			if summary.text != "第一段，第二段，第三段。" || len(summary.finishes) != 1 || summary.finishes[0] != "stop" || len(summary.usages) != 1 ||
				len(summary.errs) != 0 {
				t.Fatalf("汇总 = %+v", summary)
			}
			if usage := summary.usages[0]; usage.InputTokens != 100 || usage.OutputTokens != 13 || usage.TotalTokens != 113 {
				t.Fatalf("用量应各轮合并且只算一次: %+v", usage)
			}
			// 之前各轮的来源随扣住内容先放进扣住缓冲，带原来的轮次（协议层的非流式累积按轮次合并），排在换号后写出的正文之前
			groundings, sourceBeforeNew := 0, false
			for index, event := range events {
				if event.Kind == EventGrounding {
					groundings++
					sourceBeforeNew = event.Round == 0 && event.Grounding != nil && len(event.Grounding.Chunks) == 1 &&
						event.Grounding.Chunks[0].URI == "https://example.com/a" && index < len(events)-3
				}
			}
			if groundings != 1 || !sourceBeforeNew {
				t.Fatalf("之前各轮的来源应先放进扣住缓冲: %+v", events)
			}
			if clock.pauses.Load() != 1 || clock.contents.Load() < 1 {
				t.Fatalf("预先放进扣住缓冲时应暂停首事件计时并通知已有正文: pauses=%d contents=%d", clock.pauses.Load(), clock.contents.Load())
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

// TestResumeSwitchBeforeSend 发送救援轮前发现账号处于由 429 写入的额度类冷却（判定表第 14a 行）：这一轮没有任何输出，换号后原样重发这一轮（不另占
// 救援轮数）；需要验证账号、单模型 403 阶梯冷却与其他冷却不换号，照原来体面结束（安全必测第 11 条）
func TestResumeSwitchBeforeSend(t *testing.T) {
	model, defaults := rescueModel()
	until := time.Now().Add(time.Hour)
	for _, test := range []struct {
		name, reason string
		switches     bool
	}{
		{"每日限额", DailyQuotaKind + ": quota", true},
		{"限流", RateLimitKind, true},
		{"需要验证账号", ModelVerifyRequiredReason, false},
		{"单模型 403 阶梯冷却", ForbiddenModelReasonPrefix + "denied", false},
		{"其他冷却", "暂时故障", false},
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
			events, calls, progress := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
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
			resumable := resumableFrom(t, events)
			if resumable.Reason != ResumeCauseCooling || resumable.Round != 2 || !resumable.Output || resumable.State.round != 1 ||
				resumable.State.next.kind != rescueBreak {
				t.Fatalf("交出 = %+v 状态轮次 %d", resumable, resumable.State.round)
			}
			events, calls, progress = resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, resumable.State)
			contents := calls[2].request.Contents
			if len(calls) != 3 || calls[2].account != resumeAccountB || len(contents) != 3 || contents[1].Parts[0].Text != "第一段，" {
				t.Fatalf("应在新账号上原样重发这一轮: %+v", calls)
			}
			if summary := summarizeLong(events); summary.text != "第一段，接着写完。" || summary.finishes[0] != "stop" {
				t.Fatalf("汇总 = %+v", summary)
			}
			if result := rescueResult(progress); result.Rescues != 1 || result.Recovery != "recovered:interrupted,switch" {
				t.Fatalf("原样重发不另占救援轮数: %+v", result)
			}
		})
	}
}

// TestResumeNoSwitch 不换号的情形（判定表第 14a 行、安全必测第 6 条、第 5 节第 7 步第 3 条）：403、504、过载、明确拦截、MALFORMED_RESPONSE、策略
// 提示帧嫌疑之后的 429 照原来结束（体面结束、如实结束或同账号续写），不交出续写状态；请求不允许换号（指定账号、带已上传文件、借自补充池的跨号池
// 账号，ResumeSwitch 为假）遇 429 照第 14 行体面结束。full- 与 long-（at7b 起 long- 同样换号）各跑一遍
func TestResumeNoSwitch(t *testing.T) {
	model, defaults := rescueModel()
	text := usageTextFrame("第一段，", 100, 4)
	finishOK := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305))
	policy := regenStream(resumeQuotaTrailer, shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false))
	for _, kind := range []string{"full-", "long-"} {
		allowed, notAllowed := resumeRequest(model.ID), fullRequest(model.ID)
		if kind == "long-" {
			allowed, notAllowed = resumeLongRequest(model.ID), rescueRequest(model.ID)
		}
		for _, test := range []struct {
			name    string
			stream  string
			request GenerateRequest
			literal bool
			finish  string
		}{
			{name: "403", stream: regenStream(`[7,"The caller does not have permission"]`, text), finish: "max_tokens"},
			{name: "504", stream: regenStream(`[4,"Deadline expired before operation could complete."]`, text), finish: "max_tokens"},
			{name: "过载", stream: regenStream(`[14,"The model is overloaded."]`, text), finish: "stop"},
			{name: "明确拦截后的 429", stream: regenStream(resumeQuotaTrailer, text, namedFinishFrame("SAFETY")), finish: "stop"},
			{name: "MALFORMED_RESPONSE 后的 429", stream: regenStream(resumeQuotaTrailer, text, namedFinishFrame("MALFORMED_RESPONSE")), finish: "max_tokens"},
			{name: "策略提示帧嫌疑后的 429", stream: policy, literal: true, finish: "max_tokens"},
			{name: "不允许换号", stream: regenStream(resumeQuotaTrailer, text), request: notAllowed, finish: "max_tokens"},
		} {
			t.Run(kind+test.name, func(t *testing.T) {
				upstream := &longUpstream{streams: []string{test.stream, finishOK}, literal: test.literal}
				request := test.request
				if request.Model == "" {
					request = allowed
				}
				events, calls, progress := rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
				var resumable *ResumableError
				for _, event := range events {
					if event.Kind == EventError && errors.As(event.Err, &resumable) {
						t.Fatalf("不应交出续写状态: %+v", events)
					}
				}
				for _, call := range calls {
					if call.account != longTestAccount {
						t.Fatalf("不应换号: %+v", calls)
					}
				}
				if finish := rescueFinish(events); finish.FinishReason != test.finish || len(progressStages(progress, ContinuationSwitching)) != 0 {
					t.Fatalf("结束 = %+v（期望 %s），进度 %+v", finish, test.finish, progress)
				}
			})
		}
	}
}

// TestResumeSwitchLimits 次数（第 5 节第 7 步第 4 条）：每请求最多换 2 次号，第 3 次 429 照第 14 行体面结束（失败进度带 429，生成服务照常写冷却）；
// 救援轮数用完（配成 0）时不换号、不记 switch
func TestResumeSwitchLimits(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		regenStream(resumeQuotaTrailer, usageTextFrame("一，", 100, 2)),
		regenStream(resumeQuotaTrailer, usageTextFrame("二，", 200, 2)),
		regenStream(resumeQuotaTrailer, usageTextFrame("三，", 300, 2)),
	}}
	client := resumeClient(t, upstream, model, defaults)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
	first := resumableFrom(t, events)
	events, _, _ = resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, first.State)
	second := resumableFrom(t, events)
	if second.State.run.switches != 2 || second.Round != 2 {
		t.Fatalf("第 2 次换号 = %+v，次数 %d", second, second.State.run.switches)
	}
	events, calls, progress := resumeOn(t, client, upstream, resumeRequest(model.ID), longTestAccount, second.State)
	finish := rescueFinish(events)
	failed := rescueFailed(progress)
	var rpcError *RPCError
	if len(calls) != 3 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || summarizeLong(events).text != "一，二，三，" ||
		len(failed) != 1 || !errors.As(failed[0].Err, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("换号 2 次后又是 429：调用=%d 结束=%+v 失败=%+v", len(calls), finish, failed)
	}
	if result := rescueResult(progress); result.Recovery != "partial:switch,switch,4xx" {
		t.Fatalf("结果 = %+v", result)
	}

	request := resumeRequest(model.ID)
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0}
	upstream = &longUpstream{streams: []string{regenStream(resumeQuotaTrailer, usageTextFrame("一，", 100, 2))}}
	events, _, progress = rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if finish := rescueFinish(events); finish.FinishReason != "max_tokens" || len(rescueFailed(progress)) != 1 || rescueResult(progress).Recovery != "partial:4xx" {
		t.Fatalf("救援轮数用完：结束 %+v 结果 %+v", finish, rescueResult(progress))
	}
}

// TestResumeFirstSendFailure 换号后第 0 轮还没有任何输出就又遇到 429：交出不带“已有上游输出”标记的 *ResumableError（换号循环按普通的首事件错误处理
// 这个账号），不占每请求 2 次的换号次数，状态里的轮次与已写内容不变
func TestResumeFirstSendFailure(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{
		streams: []string{regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4))},
		errs:    map[int]error{1: &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}},
	}
	client := resumeClient(t, upstream, model, defaults)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
	first := resumableFrom(t, events)
	events, calls, progress := resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, first.State)
	again := resumableFrom(t, events)
	if len(calls) != 2 || again.Output || again.State.run.switches != 1 || again.State.round != first.State.round || again.State.text != "第一段，" ||
		len(again.State.held) != 1 || len(rescueFailed(progress)) != 0 {
		t.Fatalf("第 0 轮发送就失败：调用=%d 交出=%+v 状态=%+v", len(calls), again, again.State)
	}
}

// TestResumeSameCauseCarries 同因护栏换号后接着算（第 5 节第 7 步 5b）：换号前已做过的异常结束续写（other），换号后同样的原因再出现就停，不再续写；
// 原样重发的那一轮不另占救援轮数
func TestResumeSameCauseCarries(t *testing.T) {
	model, defaults := rescueModel()
	sends := 0
	upstream := &longUpstream{streams: []string{
		longStream(usageTextFrame("第一段，", 100, 4), namedFinishFrame("OTHER")),
		"",
		longStream(usageTextFrame("第二段，", 200, 4), namedFinishFrame("OTHER")),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}, literal: true}
	upstream.gate = func(ctx context.Context) error {
		sends++
		if sends == 2 {
			return &AccountCoolingDownError{AccountID: longTestAccount, Until: time.Now().Add(time.Hour), Reason: DailyQuotaKind + ": quota"}
		}
		return nil
	}
	client := resumeClient(t, upstream, model, defaults)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
	resumable := resumableFrom(t, events)
	events, calls, progress := resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, resumable.State)
	finish := rescueFinish(events)
	result := rescueResult(progress)
	if len(calls) != 3 || finish.FinishReason != "max_tokens" || finish.ProviderReason != "other" || summarizeLong(events).text != "第一段，第二段，" ||
		result.Rescues != 1 || !strings.Contains(result.Recovery, "same_cause") || !strings.Contains(result.Recovery, "switch") {
		t.Fatalf("同因重复应换号后接着算：调用=%d 结束=%+v 结果=%+v", len(calls), finish, result)
	}
}

// TestResumeOfficialPlan 官网续写计划（能力码 91）中途因 429 换号：换号后按模拟续写接着写（没有续写凭证，与 3.11 同一条路径；新账号没有能力码 91
// 也一样）：第 0 轮不写 field 46、恢复根 field 11，已写正文作为模型轮发回，recovery 带 official_break
func TestResumeOfficialPlan(t *testing.T) {
	model, defaults := longArgonModel()
	upstream := &longUpstream{streams: []string{
		regenStream(resumeQuotaTrailer, usageTextFrame("官网续写写到一半，", 100, 8)),
		longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305)),
	}}
	client := longClient(t, upstream, model, defaults)
	plain := Model{ID: model.ID, Methods: model.Methods, InputTokenLimit: model.InputTokenLimit, OutputTokenLimit: 65536, Capabilities: map[string]bool{"chat_model": true}}
	client.catalogs[resumeAccountB] = modelCatalog{models: []Model{plain}, entries: map[string]modelEntry{plain.ID: {model: plain, defaults: GenerationDefaults{MaxOutputTokens: 65536}}}}
	request := fullRequest(model.ID)
	request.Config.MaxOutputTokens = nil
	request.ResumeSwitch = true
	events, calls, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	resumable := resumableFrom(t, events)
	if len(calls) != 1 || len(wireConfig(t, calls[0].body)) != 46 {
		t.Fatalf("第一轮应按官网续写编码: %+v", calls)
	}
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, resumable.State)
	body := calls[1].body
	if len(calls) != 2 || calls[1].request.continuation != nil || len(wireConfig(t, body)) >= 46 || len(body) < 11 || body[10] != float64(1) {
		t.Fatalf("换号后应按模拟续写编码: %v", body)
	}
	if contents := calls[1].request.Contents; len(contents) != 3 || contents[1].Parts[0].Text != "官网续写写到一半，" {
		t.Fatalf("模型轮 = %+v", contents)
	}
	if summary := summarizeLong(events); summary.text != "官网续写写到一半，接着写完。" || summary.finishes[0] != "stop" {
		t.Fatalf("汇总 = %+v", summary)
	}
	if result := rescueResult(progress); !strings.Contains(result.Recovery, "official_break") || !strings.Contains(result.Recovery, "switch") {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestResumeWrapReceipt 包裹的 full- 换号（3.6.5 的 W12）：包裹状态随续写状态交出，换号后按回执续接（被切断的指令），续接历史里的签名一律改为不带、
// 编码时补跳过值；系统指令、safetySettings 与工具（含 final 声明）与第一轮逐字节相同，客户端看到的是还原后的全文
func TestResumeWrapReceipt(t *testing.T) {
	model, defaults := wrapModel()
	first := strings.Repeat("第一段正文", 5)
	second := strings.Repeat("第二段正文", 5)
	upstream := &longUpstream{streams: []string{
		regenStream(resumeQuotaTrailer, wrapFrame(
			wrapCallPart("final", wrapArgs(wrapContentField(first), wrapMoreField(true)), "sig-a"),
			wrapCallPart("final", wrapArgs(wrapContentField(second), wrapMoreField(true)), "sig-b"),
		)),
		longStream(wrapFinalFrame("完。", false), wrapStop),
	}}
	client := longClient(t, upstream, model, defaults)
	client.catalogs[resumeAccountB] = client.catalogs[longTestAccount]
	request := wrapRequest(model.ID)
	request.ResumeSwitch = true
	events, calls, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	resumable := resumableFrom(t, events)
	if len(calls) != 1 || !hasFinal(calls[0].request) || resumable.State.wrap == nil {
		t.Fatalf("第一轮应包裹: %+v", calls)
	}
	events, calls, _ = resumeOn(t, client, upstream, request, resumeAccountB, resumable.State)
	if len(calls) != 2 || !hasFinal(calls[1].request) || calls[1].request.AccountID != resumeAccountB {
		t.Fatalf("换号后应仍包裹、在新账号上发送: %+v", calls)
	}
	contents := calls[1].request.Contents
	if len(contents) != 3 || contents[1].Role != RoleAssistant || len(contents[1].Parts) != 2 {
		t.Fatalf("回执续接的历史 = %+v", contents)
	}
	for _, part := range contents[1].Parts {
		if part.ThoughtSignature != "" || part.FunctionCall == nil || part.FunctionCall.ThoughtSignature != "" {
			t.Fatalf("换号后续接历史里的签名应改为不带: %+v", part)
		}
	}
	if receipts := wrapReceipts(t, contents[2]); !reflect.DeepEqual(receipts, []string{wrapReceiptDelivered, receiptWith(wrapInstructionCut)}) {
		t.Fatalf("回执 = %v", receipts)
	}
	wire, _ := json.Marshal(calls[1].body[1])
	if strings.Contains(string(wire), "sig-a") || strings.Contains(string(wire), "sig-b") || strings.Count(string(wire), `"skip_thought_signature_validator"`) != 2 {
		t.Fatalf("线格式应补跳过值、不带原签名: %s", wire)
	}
	for _, field := range []int{2, 5, 6} {
		if !reflect.DeepEqual(calls[1].body[field], calls[0].body[field]) {
			t.Fatalf("换号后的系统指令、safetySettings 与工具（字段 %d）应与第一轮逐字节相同: %v / %v", field, calls[1].body[field], calls[0].body[field])
		}
	}
	if tools, _ := json.Marshal(calls[0].body[6]); !strings.Contains(string(tools), `"final"`) {
		t.Fatalf("第一轮的工具里应有 final 声明: %s", tools)
	}
	if text := summarizeLong(events).text; text != first+"\n\n"+second+"\n\n完。" {
		t.Fatalf("正文 = %q", text)
	}
	// 状态里的续接历史同样已改为不带签名：之后再换号的尝试不会把原账号的签名带回去
	if call := resumable.State.wrap.history[0].calls[0]; call.ThoughtSignature != "" || call.FunctionCall.ThoughtSignature != "" {
		t.Fatalf("状态里的续接历史仍带签名: %+v", call)
	}
}

// TestResumeGiveUp 生成服务换不成号时按续写状态结束：partial 交出之前各轮扣住的内容、合并用量与 max_tokens 结束（provider_finish_reason=interrupted），
// 结果为 partial 且带 switch；失败方式 error 时返回 *AntiTruncationFailedError，不交出内容
func TestResumeGiveUp(t *testing.T) {
	model, defaults := rescueModel()
	for _, failure := range []bool{false, true} {
		upstream := &longUpstream{streams: []string{regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4))}}
		request := resumeRequest(model.ID)
		if failure {
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, FailureError: true}
		}
		events, _, _ := rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
		resumable := resumableFrom(t, events)
		cause := errors.New("没有可换的账号")
		given, progress, err := resumable.State.GiveUp(context.Background(), "没有可换的账号", cause)
		if failure {
			var failed *AntiTruncationFailedError
			if !errors.As(err, &failed) || len(given) != 0 || progress.Result != "failed" || progress.Recovery != "failed:switch" {
				t.Fatalf("失败方式 error：事件 %+v 结果 %+v 错误 %v", given, progress, err)
			}
			continue
		}
		summary := summarizeLong(given)
		finish := rescueFinish(given)
		if err != nil || summary.text != "第一段，" || len(summary.usages) != 1 || summary.usages[0].OutputTokens != 4 || finish.FinishReason != "max_tokens" ||
			finish.ProviderReason != ProviderReasonInterrupted || progress.Result != "partial" || progress.Recovery != "partial:switch" || progress.Round != 1 {
			t.Fatalf("partial：事件 %+v 结果 %+v 错误 %v", given, progress, err)
		}
	}
}

// TestResumeSwitchExtensionCounts 写到单轮上限后发延长轮时发送阶段遇 429 换号（判定表第 14a 行：换号接着写占救援轮数）：延长轮决定时只计入了延长轮数，
// 换号时占一轮救援——交出的状态里救援轮数为 1、触发码 extend,switch；换不成时结果为 partial（救援轮数 1，生成服务写“未救回”而不是“不续写”），
// 换号接着写完时结果为 recovered（不是 extended）。救援轮数配成 0 时不换号，按账号失败体面结束、不记 switch
func TestResumeSwitchExtensionCounts(t *testing.T) {
	model, defaults := rescueModel()
	quota := &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	streams := func() []string {
		return []string{
			longStream(longTextFrame("第一段，", false), longFinishFrame(2, "", 100, 8192, 8292)),
			"",
			longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305)),
		}
	}
	request := fullRequest(model.ID)
	limit := int64(20000)
	request.Config.MaxOutputTokens = &limit
	request.ResumeSwitch = true
	upstream := &longUpstream{streams: streams(), errs: map[int]error{1: quota}}
	client := resumeClient(t, upstream, model, defaults)
	events, calls, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	resumable := resumableFrom(t, events)
	state := resumable.State
	if len(calls) != 2 || !resumable.Output || state.next.kind != 0 || state.run.rescues != 1 || state.run.extensions != 1 ||
		!reflect.DeepEqual(state.run.triggers, []string{"extend", "switch"}) {
		t.Fatalf("交出：调用=%d 救援=%d 延长=%d 触发=%v", len(calls), state.run.rescues, state.run.extensions, state.run.triggers)
	}
	if _, given, _ := state.clone().GiveUp(context.Background(), "没有可换的账号", errors.New("没有可换的账号")); given.Result != "partial" || given.Rescues != 1 ||
		given.Recovery != "partial:extend,switch" {
		t.Fatalf("换不成：%+v", given)
	}
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, state)
	result := rescueResult(progress)
	if len(calls) != 3 || calls[2].account != resumeAccountB || summarizeLong(events).text != "第一段，接着写完。" || result.Result != "recovered" ||
		result.Recovery != "recovered:extend,switch" || result.Rescues != 1 {
		t.Fatalf("换号接着写完：调用=%d 结果=%+v", len(calls), result)
	}

	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0}
	upstream = &longUpstream{streams: streams(), errs: map[int]error{1: quota}}
	events, calls, progress = rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
	finish := rescueFinish(events)
	if result := rescueResult(progress); len(calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
		result.Recovery != "partial:extend,4xx" || len(progressStages(progress, ContinuationSwitching)) != 0 || !strings.Contains(result.Stop, "救援轮数已用完") {
		t.Fatalf("救援轮数用完：调用=%d 结束=%+v 结果=%+v", len(calls), finish, result)
	}
}

// clone 返回续写状态的副本（测试用：GiveUp 会改状态里的计数与扣住内容）
func (state *ResumeState) clone() *ResumeState {
	copied := *state
	copied.run = state.run.clone()
	return &copied
}

// TestResumeOfficialAfterCallNoSwitch 官网续写在交出客户端函数调用的一轮之后照样接着写，之后的延长轮输出中途遇流尾 429：换号接着写要改用模拟续写，
// 放不进已交出的调用，这时不能换号——与不允许换号时完全相同（按账号失败体面结束，记 4xx 与 official_break，不记 switch），不交出续写状态
func TestResumeOfficialAfterCallNoSwitch(t *testing.T) {
	model, defaults := longArgonModel()
	model.Capabilities["function_declarations"] = true
	run := func(allowed bool) officialRun {
		request := officialRequest(model.ID, true)
		request.Tools = guardTools("auto", "", false)
		request.ResumeSwitch = allowed
		upstream := &longUpstream{streams: []string{
			longStream(guardCallFrame, longFinishFrame(22, "tok-1", 100, 50, 150)),
			regenStream(resumeQuotaTrailer, longTextFrame("调用之后的正文", false)),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		return runOfficial(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
	}
	allowed, control := run(true), run(false)
	for _, event := range allowed.events {
		var resumable *ResumableError
		if event.Kind == EventError && errors.As(event.Err, &resumable) {
			t.Fatalf("不应交出续写状态: %v", resumable)
		}
	}
	got, want := rescueResult(allowed.progress), rescueResult(control.progress)
	if len(allowed.calls) != 2 || strings.Contains(got.Recovery, "switch") || got.Recovery != want.Recovery || got.Stop != want.Stop ||
		got.Recovery != "partial:extend,4xx;official_break" || len(progressStages(allowed.progress, ContinuationSwitching)) != 0 {
		t.Fatalf("调用=%d 结果=%+v，对照=%+v", len(allowed.calls), got, want)
	}
}

// TestResumeSwitchPromptBlocked 换号后的续写轮被拦截（安全必测第 4 条；新账号上第 0 轮就是救援轮）：
// promptFeedback 无正文 → 无进展护栏挡住救援 → 体面结束 partial；SAFETY 有正文 → 救援续写
func TestResumeSwitchPromptBlocked(t *testing.T) {
	model, defaults := rescueModel()

	t.Run("promptFeedback", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4)),
			longStream(`[null,[1]]`),
			longStream(longTextFrame("补写。", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		client := resumeClient(t, upstream, model, defaults)
		events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
		resumable := resumableFrom(t, events)
		events, calls, progress := resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, resumable.State)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) != 2 || len(summary.errs) != 0 || !strings.HasPrefix(summary.text, "第一段，") || finish.FinishReason != "max_tokens" ||
			rescueResult(progress).Result != "partial" || len(progressStages(progress, ContinuationSwitching)) != 0 {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v 结果=%+v", len(calls), summary, finish, rescueResult(progress))
		}
	})

	t.Run("SAFETY", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4)),
			longStream(longTextFrame("第二段", false), namedFinishFrame("SAFETY")),
			longStream(longTextFrame("第三段。", false), longFinishFrame(1, "", 10, 5, 15)),
		}, literal: true}
		client := resumeClient(t, upstream, model, defaults)
		events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
		resumable := resumableFrom(t, events)
		events, calls, progress := resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, resumable.State)
		summary, finish := summarizeLong(events), rescueFinish(events)
		if len(calls) < 2 || len(summary.errs) != 0 || !strings.HasPrefix(summary.text, "第一段，") || !strings.Contains(summary.text, "第二段") ||
			len(progressStages(progress, ContinuationSwitching)) != 0 {
			t.Fatalf("调用=%d 汇总=%+v 结束=%+v 结果=%+v", len(calls), summary, finish, rescueResult(progress))
		}
		result := rescueResult(progress)
		if !strings.Contains(result.Recovery, "safety") {
			t.Fatalf("恢复记录应包含 safety: %+v", result)
		}
	})
}

// TestResumeMalformedCarries 换号前已因 MALFORMED_RESPONSE 续写过 1 轮（同因护栏随续写状态交出，5b），换号后又出现 MALFORMED_RESPONSE：不再续写
// （安全边界：交出后每请求最多 1 轮），按它体面结束
func TestResumeMalformedCarries(t *testing.T) {
	model, defaults := rescueModel()
	malformed := longFinishFrame(19, "", 10, 5, 15)
	upstream := &longUpstream{streams: []string{
		longStream(usageTextFrame("第一段，", 100, 4), malformed),
		regenStream(resumeQuotaTrailer, usageTextFrame("第二段，", 200, 4)),
		longStream(usageTextFrame("第三段，", 300, 4), malformed),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	client := resumeClient(t, upstream, model, defaults)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
	resumable := resumableFrom(t, events)
	events, calls, _ := resumeOn(t, client, upstream, resumeRequest(model.ID), resumeAccountB, resumable.State)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 3 || summary.text != "第一段，第二段，第三段，" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonMalformedResponse {
		t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
	}
}

// resumeCountTransport 对普通 RPC（CountTokens）返回固定的权威输入总数 42：命中停止序列时 Generate 按它与本地输出补全用量
type resumeCountTransport struct{}

func (resumeCountTransport) Do(context.Context, RPCRequest) (*RPCResponse, error) {
	return &RPCResponse{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: io.NopCloser(strings.NewReader(`[42]`)),
	}, nil
}

// TestResumeStopSequenceAcrossSeam 停止序列跨在换号接缝上（判定表 3.4 停止序列一行：在合并后的流上匹配）：第一轮写出“第一段，结束”后流尾 429 换号，
// 匹配器暂存的“结束”不当作正文放进扣住缓冲，随续写状态交出；新账号写出“吧之后不应交出”，合并后命中“结束吧”——客户端只收到“第一段，”，按 stop_sequence
// 结束，正文与用量与同账号断点续写（匹配器跨轮持续）完全相同。换不成号时暂存的正文照已写内容交出；新账号第 0 轮一个字没有就又交出时暂存的正文原样带走
func TestResumeStopSequenceAcrossSeam(t *testing.T) {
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
	request := resumeRequest(model.ID)
	request.Config.StopSequences = []string{"结束吧"}
	after := longStream(longTextFrame("吧之后不应交出", false), longFinishFrame(1, "", 300, 5, 305))

	// 对照：同账号断点续写（第一轮断流）
	upstream := &longUpstream{streams: []string{longStream(usageTextFrame("第一段，结束", 100, 4)), after}}
	controlEvents, controlCalls, _ := rescueRunRequest(t, client(upstream), upstream, context.Background(), request)
	control, controlFinish := summarizeLong(controlEvents), rescueFinish(controlEvents)
	if len(controlCalls) != 2 || control.text != "第一段，" || controlFinish.FinishReason != "stop_sequence" || len(control.usages) != 1 {
		t.Fatalf("对照：调用=%d 汇总=%+v 结束=%+v", len(controlCalls), control, controlFinish)
	}

	upstream = &longUpstream{
		streams: []string{regenStream(resumeQuotaTrailer, usageTextFrame("第一段，结束", 100, 4)), "", after},
		errs:    map[int]error{1: &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}},
	}
	switched := client(upstream)
	events, _, _ := rescueRunRequest(t, switched, upstream, context.Background(), request)
	resumable := resumableFrom(t, events)
	state := resumable.State
	if state.stopPending != "结束" || state.text != "第一段，结束" || summarizeLong(state.held).text != "第一段，" {
		t.Fatalf("交出：暂存=%q 已写=%q 扣住=%q", state.stopPending, state.text, summarizeLong(state.held).text)
	}
	if _, given, _ := state.clone().GiveUp(context.Background(), "没有可换的账号", errors.New("没有可换的账号")); given.Result != "partial" {
		t.Fatalf("换不成：%+v", given)
	}
	if given, _, _ := state.clone().GiveUp(context.Background(), "没有可换的账号", errors.New("没有可换的账号")); summarizeLong(given).text != "第一段，结束" {
		t.Fatalf("换不成时暂存的正文应照已写内容交出: %q", summarizeLong(given).text)
	}

	// 新账号第 0 轮发送就 429（一个字没有）：交出的新状态原样带走暂存的正文，原状态不改
	events, _, _ = resumeOn(t, switched, upstream, request, resumeAccountB, state)
	again := resumableFrom(t, events)
	if again.Output || again.State.stopPending != "结束" || summarizeLong(again.State.held).text != "第一段，" || state.stopPending != "结束" {
		t.Fatalf("第 0 轮发送就失败：暂存=%q 扣住=%q 原状态暂存=%q", again.State.stopPending, summarizeLong(again.State.held).text, state.stopPending)
	}

	events, calls, progress := resumeOn(t, switched, upstream, request, longTestAccount, again.State)
	summary, finish := summarizeLong(events), rescueFinish(events)
	if len(calls) != 3 || summary.text != control.text || finish.FinishReason != "stop_sequence" || finish.StopSequence != "结束吧" ||
		len(summary.usages) != 1 || summary.usages[0] != control.usages[0] || len(summary.errs) != 0 {
		t.Fatalf("跨接缝：调用=%d 汇总=%+v 结束=%+v，对照用量 %+v", len(calls), summary, finish, control.usages[0])
	}
	if contents := calls[2].request.Contents; len(contents) != 3 || contents[1].Parts[0].Text != "第一段，结束" {
		t.Fatalf("续写轮的模型轮应是上游写出的全部正文（含暂存部分）: %+v", contents)
	}
	if result := rescueResult(progress); len(progressStages(progress, ContinuationSwitching)) != 0 || result.Result == "partial" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestResumeOfficialResendSwitchNote 官网续写（能力码 91）的延长轮在发送阶段就因 429 换号（原样重发的路径，交出时计划还是官网续写）：换号后按模拟续写
// 接着写，在新账号接着写的这次写一行“官网续写第 N 轮中途断开，之后改用模拟续写”（docs/anti-truncation.md 3.17 第 17 条，与已有输出之后换号时口径相同），
// 交出前不写；新账号请求不带续写凭证，recovery 带 official_break 与 switch
func TestResumeOfficialResendSwitchNote(t *testing.T) {
	model, defaults := longArgonModel()
	quota := &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
	upstream := &longUpstream{
		streams: []string{
			longStream(longTextFrame("官网续写第一轮，", false), longFinishFrame(22, "tok-1", 100, 50, 150)),
			"",
			longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305)),
		},
		errs: map[int]error{1: quota},
	}
	client := resumeClient(t, upstream, model, defaults)
	request := officialRequest(model.ID, true)
	request.ResumeSwitch = true
	first := runOfficial(t, client, upstream, context.Background(), request)
	resumable := resumableFrom(t, first.events)
	if !resumable.State.plan.official || resumable.State.next.official != 1 || first.notes.count("之后改用模拟续写") != 0 {
		t.Fatalf("交出：计划官网=%v 下一轮=%+v 说明=%v", resumable.State.plan.official, resumable.State.next, first.notes.notes)
	}
	resumed := request
	resumed.AccountID, resumed.Resume = resumeAccountB, resumable.State
	second := runOfficial(t, client, upstream, context.Background(), resumed)
	if len(second.calls) != 3 || second.calls[2].account != resumeAccountB || second.calls[2].request.continuation != nil {
		t.Fatalf("换号后应在新账号上按模拟续写发送: %+v", second.calls)
	}
	if second.notes.count("之后改用模拟续写") != 1 || second.notes.count(officialSwitchNote(2, 50)) != 1 {
		t.Fatalf("改用模拟续写的说明 = %v，期望恰好一行", second.notes.notes)
	}
	result := rescueResult(second.progress)
	if summarizeLong(second.events).text != "官网续写第一轮，接着写完。" || !strings.Contains(result.Recovery, "official_break") ||
		!strings.Contains(result.Recovery, "switch") {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestResumeSwitchNotAllowedAfterResume 接手的 Generate 按这次尝试的请求重新判断允许救援换号（3.12.4：新账号可能是借自补充池的跨号池账号，生成服务
// 这时设 ResumeSwitch 为假）：在 A 上交出状态后以不许换号的请求在 B 上接着写，B 写出“第二段，”后流尾 429——不再交出续写状态，按判定表第 14 行体面结束
// （max_tokens + interrupted，失败进度带 429，recovery 只有 A 那一次 switch 并记 4xx）
func TestResumeSwitchNotAllowedAfterResume(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4)),
		regenStream(resumeQuotaTrailer, usageTextFrame("第二段，", 200, 4)),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	client := resumeClient(t, upstream, model, defaults)
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), resumeRequest(model.ID))
	resumable := resumableFrom(t, events)
	notAllowed := resumeRequest(model.ID)
	notAllowed.ResumeSwitch = false
	events, calls, progress := resumeOn(t, client, upstream, notAllowed, resumeAccountB, resumable.State)
	for _, event := range events {
		var again *ResumableError
		if event.Kind == EventError && errors.As(event.Err, &again) {
			t.Fatalf("不许换号的请求不应再交出续写状态: %v", again)
		}
	}
	finish := rescueFinish(events)
	failed := rescueFailed(progress)
	var rpcError *RPCError
	if len(calls) != 2 || calls[1].account != resumeAccountB || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
		summarizeLong(events).text != "第一段，第二段，" || len(failed) != 1 || !errors.As(failed[0].Err, &rpcError) ||
		rpcError.StatusCode != http.StatusTooManyRequests || len(progressStages(progress, ContinuationSwitching)) != 0 {
		t.Fatalf("调用=%d 结束=%+v 失败=%+v", len(calls), finish, failed)
	}
	if result := rescueResult(progress); result.Recovery != "partial:switch,4xx" {
		t.Fatalf("结果 = %+v", result)
	}
}

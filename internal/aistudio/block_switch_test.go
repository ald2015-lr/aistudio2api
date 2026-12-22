package aistudio

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// 拦截换号（ANTI_TRUNCATION_BLOCK_SWITCH，docs/anti-truncation.md 3.12、3.14.6）的 aistudio 测试：内容类拦截救援阶梯走到第 4 级（略过这一段）时，
// 打开拦截换号、请求允许救援换号、每请求 2 次救援换号与 1 次拦截换号都没用完时，这一级改在新账号上发——交出 *ResumableError（Cause 为
// *BlockedSwitchError，不是账号失败），触发码 switch、标志 block_switch，被扣住的残句先丢掉；新账号上的第 0 轮就是第 4 级（补用户轮），再被拦就按
// 阶梯用完停，不第二次换号。被护栏拦下、不满足条件时与不换号逐字节相同，不记 switch。生成服务一侧见 app 包 block_switch_test.go

// blockSwitchReason 为测试里的拦截原因（结束原因编号 8）
const blockSwitchReason = "prohibited_content"

// blockSwitchOptions 返回打开拦截换号的抗截断参数（其余按默认：5 轮、换写法 3 种）
func blockSwitchOptions() *AntiTruncationOptions {
	return &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockSwitch: true}
}

// blockSwitchRequest 返回允许救援换号、打开拦截换号的 long- 或 full- 请求（“只救援”计划，加了结束标记）
func blockSwitchRequest(model string, full bool) GenerateRequest {
	request := resumeLongRequest(model)
	if full {
		request = resumeRequest(model)
	}
	request.AntiTruncation = blockSwitchOptions()
	return request
}

// blockSwitchStreams 为同一断点连续 4 次被拦截的四轮：第 0 轮 “S1。S2。”，级 1–3 各 “X。”，最后一轮（级 3 那一轮）末尾多一个被扣住的残句 “Y前”
func blockSwitchStreams() []string {
	return []string{
		ladderRound("S1。S2。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound("X。Y前", ladderBlocked),
	}
}

// blockSwitchWritten 为交出续写状态时客户端已看到的正文（不含残句）
const blockSwitchWritten = "S1。S2。X。X。X。"

// blockSwitchRun 为一次 Generate 的观察结果
type blockSwitchRun struct {
	events   []Event
	calls    []longCall
	progress []ContinuationProgress
	infos    *infoRecorder
	record   *InterruptRecord
}

// observeBlockSwitch 在 account 上发送请求（state 不为 nil 时按续写状态接着写），记下 INFO 说明与中断记录
func observeBlockSwitch(t *testing.T, client *Client, upstream *longUpstream, request GenerateRequest, account string, state *ResumeState) blockSwitchRun {
	t.Helper()
	request.AccountID, request.Resume = account, state
	infos, record := &infoRecorder{}, NewInterruptRecord("", nil)
	ctx := ContextWithInterruptRecord(infos.context(context.Background()), record)
	events, calls, progress := rescueRunRequest(t, client, upstream, ctx, request)
	return blockSwitchRun{events: events, calls: calls, progress: progress, infos: infos, record: record}
}

// handedOver 返回这次 Generate 交出的 *ResumableError（long- 为最后一个事件，之前是已交出的正文；full- 为唯一的事件）与之前交出的事件
func handedOver(t *testing.T, events []Event, full bool) ([]Event, *ResumableError) {
	t.Helper()
	if full {
		return nil, resumableFrom(t, events)
	}
	return longHandover(t, events)
}

// noHandover 断言事件里没有交出续写状态
func noHandover(t *testing.T, events []Event) {
	t.Helper()
	for _, event := range events {
		var resumable *ResumableError
		if event.Kind == EventError && errors.As(event.Err, &resumable) {
			t.Fatalf("不应交出续写状态: %v", resumable)
		}
	}
}

// TestBlockSwitchHandsOver 级 4 决定时交出续写状态（full- 与 long-）：*ResumableError 的错误链上是 *BlockedSwitchError（原因 prohibited_content，
// 没有 RPCError），Reason 为“上游拦截（prohibited_content）”，带“已有上游输出”标记；换号次数与拦截换号次数各 1；触发码以 switch 结尾、标志带
// block_switch；只报告一次准备换号（Err 为 *BlockedSwitchError），没有续写失败与最终结果；续写状态的下一轮是级 4，已写正文等于客户端看到的
// （被扣住的残句已丢掉）；L1 写一行“略过这一段，换号”
func TestBlockSwitchHandsOver(t *testing.T) {
	model, defaults := rescueModel()
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			upstream := &longUpstream{streams: append(blockSwitchStreams(), "不应在原账号上再发")}
			client := resumeClient(t, upstream, model, defaults)
			run := observeBlockSwitch(t, client, upstream, blockSwitchRequest(model.ID, full), longTestAccount, nil)
			delivered, resumable := handedOver(t, run.events, full)
			if len(run.calls) != 4 || slices.ContainsFunc(run.calls, func(call longCall) bool { return call.account != longTestAccount }) {
				t.Fatalf("调用 %+v", run.calls)
			}
			var blocked *BlockedSwitchError
			var rpcError *RPCError
			if !errors.As(resumable, &blocked) || blocked.Reason != blockSwitchReason || !BlockedSwitch(resumable) || errors.As(resumable, &rpcError) {
				t.Fatalf("错误链上应只有 *BlockedSwitchError: %v", resumable)
			}
			label := "上游拦截（" + blockSwitchReason + "）"
			if resumable.Reason != label || blocked.Error() != label || resumable.Round != 4 || !resumable.Output || resumable.Bytes != len(blockSwitchWritten) {
				t.Fatalf("交出 = %+v", resumable)
			}
			state := resumable.State
			if state.run.switches != 1 || state.run.blockSwitches != 1 || state.round != 4 || state.next.rung != 4 || state.next.blockReason != blockSwitchReason ||
				state.next.kind != rescueBreak || state.text != blockSwitchWritten || state.visible != len(blockSwitchWritten) {
				t.Fatalf("续写状态 = 换号 %d 拦截换号 %d 轮次 %d 下一轮 %+v 已写 %q", state.run.switches, state.run.blockSwitches, state.round, state.next, state.text)
			}
			wantTriggers := []string{blockSwitchReason, blockSwitchReason, blockSwitchReason, "switch"}
			// 第 4 级还没在任何账号上发出：block_skip 要到新账号真正接着写时才记
			wantFlags := []string{"block_rewrite", "rollback", "block_switch"}
			if !slices.Equal(state.run.triggers, wantTriggers) || state.run.labels[3] != label || !slices.Equal(state.run.flags, wantFlags) {
				t.Fatalf("触发码 %v（%v）标志 %v", state.run.triggers, state.run.labels, state.run.flags)
			}
			switching := progressStages(run.progress, ContinuationSwitching)
			if len(switching) != 1 || switching[0].Round != 4 || switching[0].Stop != label || !BlockedSwitch(switching[0].Err) ||
				switching[0].RoundFinish != blockSwitchReason || switching[0].VisibleBytes != len(blockSwitchWritten) || len(rescueFailed(run.progress)) != 0 {
				t.Fatalf("应只报告一次准备换号: %+v", run.progress)
			}
			if result := rescueResult(run.progress); result.Result != "" || result.Recovery != "" {
				t.Fatalf("交出续写状态时不报告最终结果: %+v", result)
			}
			// 客户端（long- 已交出的事件、full- 随状态交出的扣住内容）从未见到残句
			shown := summarizeLong(delivered).text
			if full {
				shown = summarizeLong(state.held).text
			}
			if shown != blockSwitchWritten {
				t.Fatalf("已交出的正文 = %q", shown)
			}
			wantInfo := "抗截断 | 上游拦截后换写法续写 | 第 5 轮 | 写法=略过这一段，换号 | 原因=" + blockSwitchReason + " | 同一断点第 4 次"
			if got := run.infos.matching("上游拦截后换写法续写"); len(got) != 3 || got[2] != wantInfo {
				t.Fatalf("L1 = %q", got)
			}
			if got := run.infos.matching("退回到上一个完整句子"); !slices.Equal(got, []string{fmt.Sprintf(blockRollbackInfo, 4, len("Y前"))}) {
				t.Fatalf("L2 = %q", got)
			}
			// 换不成号（GiveUp）：第 4 级从未发出，recovery 不带 block_skip（管理页不显示“拦截后略过一段”）；block_switch 与触发码 switch 留着
			// （“换号未成功”）
			_, givenUp, _ := state.GiveUp(context.Background(), "没有可换的账号", resumable)
			if want := "partial:" + strings.Join(wantTriggers, ",") + ";block_rewrite,rollback,block_switch"; givenUp.Recovery != want {
				t.Fatalf("换不成号时 recovery = %q，期望 %q", givenUp.Recovery, want)
			}
		})
	}
}

// TestBlockSwitchContinues 新账号按续写状态接着写（full- 与 long-）：第 0 轮的最后一条用户轮就是级 4 的提示（补用户轮，模型轮为丢掉残句之后的已写正文），
// 写完按 recovered 结束、recovery 带 block_switch，新账号上不再写 L1；新账号再被拦截、写不到 1024 字节时阶梯用完，按 same_cause 停，不第二次换号
// （中断记录的这一段带 bp4）
func TestBlockSwitchContinues(t *testing.T) {
	model, defaults := rescueModel()
	for _, full := range []bool{false, true} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprintf("full=%v/again=%v", full, again), func(t *testing.T) {
				last := ladderRound("Z。", ladderDone)
				if again {
					last = ladderRound("Z。", ladderBlocked)
				}
				upstream := &longUpstream{streams: append(blockSwitchStreams(), last, "不应再发")}
				client := resumeClient(t, upstream, model, defaults)
				request := blockSwitchRequest(model.ID, full)
				first := observeBlockSwitch(t, client, upstream, request, longTestAccount, nil)
				_, resumable := handedOver(t, first.events, full)
				run := observeBlockSwitch(t, client, upstream, request, resumeAccountB, resumable.State)
				noHandover(t, run.events)
				if len(run.calls) != 5 || run.calls[4].account != resumeAccountB {
					t.Fatalf("换号后应在新账号上只发一轮: %+v", run.calls)
				}
				sent := run.calls[4].request
				contents := sent.Contents
				if tailUserText(sent) != ladderPrompt(4, true) || len(contents) != 3 || contents[1].Role != RoleAssistant ||
					contents[1].Parts[0].Text != blockSwitchWritten {
					t.Fatalf("新账号上的第 0 轮应是级 4（补用户轮）: %+v", contents)
				}
				if got := run.infos.matching("上游拦截后换写法续写"); len(got) != 0 {
					t.Fatalf("新账号上不应再写 L1: %q", got)
				}
				text := summarizeLong(run.events).text
				result, finish := rescueResult(run.progress), rescueFinish(run.events)
				prefix := ""
				if full {
					prefix = blockSwitchWritten
				}
				triggers := ladderRepeat(blockSwitchReason, 3) + ",switch"
				if !again {
					if text != prefix+"Z。" || finish.FinishReason != "stop" ||
						result.Recovery != "recovered:"+triggers+";block_rewrite,rollback,block_switch,block_skip" {
						t.Fatalf("正文 %q 结束 %+v 结果 %+v", text, finish, result)
					}
					return
				}
				if text != prefix+"Z。" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
					result.Stop != "同因重复："+blockSwitchReason+" 连续 5 次（换写法已用完）" ||
					result.Recovery != "partial:"+triggers+","+blockSwitchReason+";block_rewrite,rollback,block_switch,block_skip,same_cause" {
					t.Fatalf("新账号再被拦截：正文 %q 结束 %+v 结果 %+v", text, finish, result)
				}
				// 新账号上被拦的这一段按级 4 发出
				if record := run.record.String(); !strings.Contains(record, ",bp4") {
					t.Fatalf("中断记录 = %q", record)
				}
			})
		}
	}
}

// TestBlockSwitchWrapBypass 包裹的 full-，回执续接历史的最新一项是绕过的普通正文（没有回执）：第 4 级改在新账号上发时，新账号上第 0 轮的最后一条
// 用户轮照样是绕过提示接 wrapBlockedSentences[2]（与在原账号上发第 4 级相同），不是与级 1 相同的绕过提示
func TestBlockSwitchWrapBypass(t *testing.T) {
	model, defaults := wrapModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("直接写的文字。", false), ladderBlocked),
		longStream(ladderBlocked), longStream(ladderBlocked), longStream(ladderBlocked),
		longStream(wrapFinalFrame("完。", false), wrapStop), "不应再发",
	}}
	client := resumeClient(t, upstream, model, defaults)
	request := wrapRequest(model.ID)
	request.ResumeSwitch, request.AntiTruncation = true, blockSwitchOptions()
	first := observeBlockSwitch(t, client, upstream, request, longTestAccount, nil)
	_, resumable := handedOver(t, first.events, true)
	if len(first.calls) != 4 || !BlockedSwitch(resumable) || resumable.State.next.rung != 4 {
		t.Fatalf("调用=%d 交出 %+v", len(first.calls), resumable)
	}
	run := observeBlockSwitch(t, client, upstream, request, resumeAccountB, resumable.State)
	noHandover(t, run.events)
	if len(run.calls) != 5 || run.calls[4].account != resumeAccountB {
		t.Fatalf("换号后应在新账号上只发一轮: %+v", run.calls)
	}
	sent := run.calls[4].request
	if want := wrapBypassPrompt + " " + wrapBlockedSentences[2]; sent.wrap == nil || tailUserText(sent) != want {
		t.Fatalf("新账号上第 0 轮的用户轮 = %q", tailUserText(sent))
	}
	if result := rescueResult(run.progress); result.Recovery != "recovered:"+ladderRepeat(blockSwitchReason, 3)+",switch;block_rewrite,block_switch,block_skip" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestBlockSwitchSharesLimit 拦截换号与 429/401 共用每请求 2 次救援换号：先因 429 换号两次之后，级 4 在当时的账号上发（不交出）；先拦截换号、新账号上
// 又遇 429 时还能再换 1 次（照 429 换号），第三个账号上再遇 429 就不能再换，按账号失败体面结束
func TestBlockSwitchSharesLimit(t *testing.T) {
	model, defaults := rescueModel()
	const carol = "c@example.com"
	t.Run("先两次 429", func(t *testing.T) {
		upstream := &longUpstream{streams: []string{
			regenStream(resumeQuotaTrailer, usageTextFrame("一，", 100, 2)),
			regenStream(resumeQuotaTrailer, usageTextFrame("二，", 200, 2)),
			ladderRound("S1。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound("X。", ladderBlocked),
			ladderRound("Z。", ladderDone), "不应再发",
		}}
		client := resumeClient(t, upstream, model, defaults)
		client.catalogs[carol] = client.catalogs[longTestAccount]
		request := blockSwitchRequest(model.ID, true)
		request.AntiTruncation.MaxRounds = 8
		_, first := handedOver(t, observeBlockSwitch(t, client, upstream, request, longTestAccount, nil).events, true)
		_, second := handedOver(t, observeBlockSwitch(t, client, upstream, request, resumeAccountB, first.State).events, true)
		if second.State.run.switches != 2 || BlockedSwitch(second) {
			t.Fatalf("第 2 次换号 = %+v，次数 %d", second, second.State.run.switches)
		}
		run := observeBlockSwitch(t, client, upstream, request, carol, second.State)
		noHandover(t, run.events)
		if len(run.calls) != 7 || slices.ContainsFunc(run.calls[2:], func(call longCall) bool { return call.account != carol }) ||
			tailUserText(run.calls[6].request) != ladderPrompt(4, true) {
			t.Fatalf("级 4 应在当时的账号上发: %+v", run.calls)
		}
		if result := rescueResult(run.progress); result.Result != "recovered" || strings.Contains(result.Recovery, "block_switch") ||
			strings.Count(result.Recovery, "switch") != 2 {
			t.Fatalf("结果 = %+v", result)
		}
	})
	t.Run("先拦截换号再遇 429", func(t *testing.T) {
		upstream := &longUpstream{streams: append(blockSwitchStreams(),
			regenStream(resumeQuotaTrailer, usageTextFrame("Z，", 300, 2)),
			regenStream(resumeQuotaTrailer, usageTextFrame("W，", 400, 2)),
			"不应再发",
		)}
		client := resumeClient(t, upstream, model, defaults)
		client.catalogs[carol] = client.catalogs[longTestAccount]
		request := blockSwitchRequest(model.ID, true)
		request.AntiTruncation.MaxRounds = 8
		_, first := handedOver(t, observeBlockSwitch(t, client, upstream, request, longTestAccount, nil).events, true)
		_, second := handedOver(t, observeBlockSwitch(t, client, upstream, request, resumeAccountB, first.State).events, true)
		if second.State.run.switches != 2 || second.State.run.blockSwitches != 1 || BlockedSwitch(second) || second.Reason != ResumeCauseQuota {
			t.Fatalf("拦截换号之后的 429 应照常换号: %+v，次数 %d/%d", second, second.State.run.switches, second.State.run.blockSwitches)
		}
		run := observeBlockSwitch(t, client, upstream, request, carol, second.State)
		noHandover(t, run.events)
		finish, result := rescueFinish(run.events), rescueResult(run.progress)
		if len(run.calls) != 6 || run.calls[5].account != carol || finish.FinishReason != "max_tokens" || len(rescueFailed(run.progress)) != 1 ||
			strings.Count(result.Recovery, "switch") != 3 || !strings.Contains(result.Recovery, ",switch,switch,4xx;") {
			// 触发码 switch 共 2 个，block_switch 标志另算 1 次
			t.Fatalf("第三个账号上的 429 不能再换号：调用=%d 结束=%+v 结果=%+v", len(run.calls), finish, result)
		}
	})
}

// TestBlockSwitchNotFor 不因拦截换号的情形：拦截换号关闭、请求不允许救援换号、旧版 long-（抗截断关闭）、结构化输出、官网续写已交出调用、
// 第 17 行（救援轮的请求被 promptFeedback 拦截）、非内容类原因、ANTI_TRUNCATION_BLOCK_RETRIES=0、最高级不是第 4 级（1、2）：都不交出续写状态，
// 最高级在原账号上发
func TestBlockSwitchNotFor(t *testing.T) {
	model, defaults := rescueModel()
	blocked := func(n int) []string {
		streams := []string{ladderRound("S1。", ladderBlocked)}
		for range n - 1 {
			streams = append(streams, ladderRound("X。", ladderBlocked))
		}
		return append(streams, "不应再发")
	}
	language := longFinishFrame(6, "", 10, 5, 15)
	feedback := longStream(`[null,[1]]`)
	for _, test := range []struct {
		name    string
		streams []string
		edit    func(request *GenerateRequest)
		calls   int
		stop    string
		// top 为最后一次调用要发的级（0 为不检查）
		top int
	}{
		{name: "拦截换号关闭", streams: blocked(5), edit: func(request *GenerateRequest) { request.AntiTruncation.BlockSwitch = false },
			calls: 5, stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）", top: 4},
		{name: "不允许救援换号", streams: blocked(5), edit: func(request *GenerateRequest) { request.ResumeSwitch = false },
			calls: 5, stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）", top: 4},
		{name: "旧版 long-", streams: blocked(5), edit: func(request *GenerateRequest) { request.AntiTruncation.Disabled = true }, calls: 1},
		{name: "结构化输出", streams: blocked(5), edit: func(request *GenerateRequest) { request.Config.ResponseMIMEType = "application/json" },
			calls: 1, stop: "结构化输出"},
		{name: "第 17 行", streams: []string{
			ladderRound("S1。", ladderBlocked), ladderRound("X。", ladderBlocked), ladderRound("X。", ladderBlocked), feedback, feedback, "不应再发",
		}, calls: 5, stop: "同因重复：prompt_safety 连续 2 次", top: 3},
		{name: "非内容类原因", streams: []string{ladderRound("S1。", language), ladderRound("X。", language), "不应再发"},
			calls: 2, stop: "同因重复：language 连续 2 次", top: 1},
		{name: "BlockLegacy", streams: blocked(5), edit: func(request *GenerateRequest) { request.AntiTruncation.BlockLegacy = true },
			calls: 2, stop: "同因重复：prohibited_content 连续 2 次", top: 1},
		{name: "BlockRetries=1", streams: blocked(5), edit: func(request *GenerateRequest) { request.AntiTruncation.BlockRetries = 1 },
			calls: 3, stop: "同因重复：prohibited_content 连续 3 次（换写法已用完）", top: 2},
		{name: "BlockRetries=2", streams: blocked(5), edit: func(request *GenerateRequest) { request.AntiTruncation.BlockRetries = 2 },
			calls: 4, stop: "同因重复：prohibited_content 连续 4 次（换写法已用完）", top: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			request := blockSwitchRequest(model.ID, false)
			if test.edit != nil {
				test.edit(&request)
			}
			run := observeBlockSwitch(t, resumeClient(t, upstream, model, defaults), upstream, request, longTestAccount, nil)
			noHandover(t, run.events)
			result := rescueResult(run.progress)
			if len(run.calls) != test.calls || slices.ContainsFunc(run.calls, func(call longCall) bool { return call.account != longTestAccount }) ||
				result.Stop != test.stop || strings.Contains(result.Recovery, "switch") || len(progressStages(run.progress, ContinuationSwitching)) != 0 {
				t.Fatalf("调用=%d 结果=%+v", len(run.calls), result)
			}
			if test.top > 0 && tailUserText(run.calls[len(run.calls)-1].request) != ladderPrompt(test.top, true) {
				t.Fatalf("最后一次调用的用户轮 = %q，期望级 %d", tailUserText(run.calls[len(run.calls)-1].request), test.top)
			}
			if test.name == "第 17 行" && !reflect.DeepEqual(run.calls[3].body, run.calls[4].body) {
				t.Fatal("第 17 行的重发应与被拦的那次逐字节相同")
			}
		})
	}
	t.Run("官网续写已交出调用", func(t *testing.T) {
		argon, argonDefaults := longArgonModel()
		argon.Capabilities["function_declarations"] = true
		request := officialRequest(argon.ID, true)
		request.Tools = guardTools("auto", "", false)
		request.ResumeSwitch, request.AntiTruncation = true, blockSwitchOptions()
		upstream := &longUpstream{streams: []string{
			longStream(guardCallFrame, longFinishFrame(22, "tok-1", 100, 50, 150)),
			ladderRound("调用之后的正文", ladderBlocked),
			"不应再发",
		}}
		run := runOfficial(t, resumeClient(t, upstream, argon, argonDefaults), upstream, context.Background(), request)
		noHandover(t, run.events)
		if result := rescueResult(run.progress); len(run.calls) != 2 || result.Stop != officialBreakAfterCallStop || strings.Contains(result.Recovery, "switch") {
			t.Fatalf("调用=%d 结果=%+v", len(run.calls), result)
		}
	})
}

// TestBlockSwitchGuarded 级 4 被护栏或 64 轮检查拦下（救援轮数用完、剩余输出额度不足、达到最多轮数）：按 3.16 体面结束，不交出续写状态，不记 switch
// 触发码，也不记 block_switch（管理页不会误显示“换号未成功”）
func TestBlockSwitchGuarded(t *testing.T) {
	model, defaults := rescueModel()
	plainModel, plainDefaults := longPlainModel("plain-block-switch")
	four := append(blockSwitchStreams(), "不应再发")
	budget := blockSwitchRequest(model.ID, true)
	budget.AntiTruncation.MaxRounds = 3
	// 剩余额度：每轮输出 5 token，级 3 决定时（已输出 15）还剩 260，级 4 决定时（已输出 20）只剩 255
	remaining := blockSwitchRequest(model.ID, true)
	limit := int64(275)
	remaining.Config.MaxOutputTokens = &limit
	extend := longRequest(plainModel.ID, true)
	huge := int64(1000000)
	extend.Config.MaxOutputTokens = &huge
	extend.ResumeSwitch, extend.AntiTruncation = true, blockSwitchOptions()
	var extended []string
	for range longOutputMaxRounds - 4 {
		extended = append(extended, longStream(longTextFrame("E。", false), longFinishFrame(2, "", 10, 100, 110)))
	}
	extended = append(extended, four...)
	for _, test := range []struct {
		name     string
		model    Model
		defaults GenerationDefaults
		streams  []string
		request  GenerateRequest
		calls    int
		stop     string
	}{
		{name: "救援轮数用完", model: model, defaults: defaults, streams: four, request: budget, calls: 4, stop: "救援轮数已用完（3）"},
		{name: "剩余输出额度不足", model: model, defaults: defaults, streams: four, request: remaining, calls: 4,
			stop: fmt.Sprintf("剩余输出额度不足 %d", rescueMinBudget)},
		{name: "达到最多轮数", model: plainModel, defaults: plainDefaults, streams: extended, request: extend, calls: longOutputMaxRounds, stop: "达到最多轮数"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			run := observeBlockSwitch(t, resumeClient(t, upstream, test.model, test.defaults), upstream, test.request, longTestAccount, nil)
			noHandover(t, run.events)
			result, finish := rescueResult(run.progress), rescueFinish(run.events)
			if len(run.calls) != test.calls || result.Stop != test.stop || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
				strings.Contains(result.Recovery, "switch") || len(progressStages(run.progress, ContinuationSwitching)) != 0 {
				t.Fatalf("调用=%d 结束=%+v 结果=%+v", len(run.calls), finish, result)
			}
			// 被护栏拦下：残句照常放出，客户端不少内容
			if text := summarizeLong(run.events).text; !strings.HasSuffix(text, "X。Y前") {
				t.Fatalf("正文 = %q", text)
			}
		})
	}
}

// TestBlockSwitchVerdictConditions 拦截换号的条件（blockSwitchVerdict）：每一条不成立都原样返回（不改触发码、原因、标志）；成立时改为换号，原来的标志
// 切片不被改写
func TestBlockSwitchVerdictConditions(t *testing.T) {
	model, _ := rescueModel()
	plan := &longOutputPlan{model: model.ID}
	baseRun := func() *rescueRun {
		return &rescueRun{blockRetries: 3, blockSwitchOn: true, switchAllowed: true, ownOutput: true, same: NewSameCauseGuard()}
	}
	// backing 的第二格是哨兵：判定的标志切片还有空余容量，追加时不能写进它（判定按值传递，原来的切片可能被别处共用）
	backing := []string{"official_break", "sentinel"}
	baseVerdict := func() roundVerdict {
		return roundVerdict{
			action: actionRescue, kind: rescueBreak, trigger: blockSwitchReason, label: blockSwitchReason, ladder: true, rung: 4, blockReason: blockSwitchReason,
			flags: backing[:1],
		}
	}
	got := baseRun().blockSwitchVerdict(plan, baseVerdict())
	if !got.switchAccount || !got.blockSwitch || got.trigger != "switch" || got.label != "上游拦截（"+blockSwitchReason+"）" ||
		!slices.Equal(got.flags, []string{"official_break", "block_switch"}) || !slices.Equal(backing, []string{"official_break", "sentinel"}) ||
		got.rung != 4 {
		t.Fatalf("条件都成立时应换号、不改写原来的标志切片: %+v %v", got, backing)
	}
	for _, test := range []struct {
		name    string
		run     func(run *rescueRun)
		verdict func(verdict *roundVerdict)
		plan    *longOutputPlan
	}{
		{name: "不发救援轮", verdict: func(verdict *roundVerdict) { verdict.action = actionGraceful }},
		{name: "不是阶梯轮", verdict: func(verdict *roundVerdict) { verdict.ladder = false }},
		{name: "已因 429 换号", verdict: func(verdict *roundVerdict) { verdict.switchAccount = true }},
		{name: "级 3", verdict: func(verdict *roundVerdict) { verdict.rung = 3 }},
		{name: "级 4 不是最高级", run: func(run *rescueRun) { run.blockRetries = 2 }},
		{name: "拦截换号关闭", run: func(run *rescueRun) { run.blockSwitchOn = false }},
		{name: "不允许救援换号", run: func(run *rescueRun) { run.switchAllowed = false }},
		{name: "救援换号已用完", run: func(run *rescueRun) { run.switches = resumeMaxSwitches }},
		{name: "拦截换号已用完", run: func(run *rescueRun) { run.blockSwitches = blockMaxSwitches }},
		{name: "这个账号还没有输出", run: func(run *rescueRun) { run.ownOutput = false }},
		{name: "结构化输出", plan: &longOutputPlan{model: model.ID, structured: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			run, verdict, current := baseRun(), baseVerdict(), plan
			if test.run != nil {
				test.run(run)
			}
			if test.verdict != nil {
				test.verdict(&verdict)
			}
			if test.plan != nil {
				current = test.plan
			}
			if got := run.blockSwitchVerdict(current, verdict); !reflect.DeepEqual(got, verdict) {
				t.Fatalf("不应换号: %+v", got)
			}
		})
	}
	run := baseRun()
	run.switches = resumeMaxSwitches - 1
	if got := run.blockSwitchVerdict(plan, baseVerdict()); !got.blockSwitch {
		t.Fatal("还剩 1 次救援换号时应能拦截换号")
	}
}

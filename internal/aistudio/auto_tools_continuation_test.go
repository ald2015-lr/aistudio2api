package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// 自动打开内置工具在抗截断范围（建出续写计划的 long-/full-）上的测试（docs/auto-tools.md 10.E10、E14 的 long-/full- 子例，10.F1–F10）：第一轮的钩子在
// 判定之前求兜底信号（另有策略提示帧嫌疑、只出现过读不出的结束原因、写到单轮上限三条排除条件），保留信号时交回 Generate 打开工具重新生成，否则判定与
// off 时相同；工具包裹的 full- 由包裹轮的摘要认出调用、兜底时去掉包裹改用结束标记；交出之后只记不动，救援轮、核对轮、延长轮与换号续写轮的工具与第一轮
// 逐字节相同。E 组的流式用例默认用命中 4.8、不命中提前开词表的提示“最新新闻”。假上游，不联网

// autoLongRequest 返回“只救援”计划的 long- 请求（总上限 8192 一轮就够，建出续写计划，加结束标记）
func autoLongRequest(prompt string) GenerateRequest {
	request := autoToolRequest("auto-test", prompt)
	request.LongOutput, request.LongOutputDefaultTokens = true, 8192
	return request
}

// autoFullRequest 返回 full- 请求：wrap 为真时照默认用工具包裹（测试模型有函数声明能力），为假时关掉包裹（FULL_OUTPUT_WRAP=false，改用结束标记）
func autoFullRequest(prompt string, wrap bool) GenerateRequest {
	request := autoLongRequest(prompt)
	request.LongOutput, request.FullOutput = false, true
	if !wrap {
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
	}
	return request
}

// autoCaptureProgress 在环境上挂续写进度观察者（保留环境原有的 wrap），返回取进度的函数：每条写成“阶段|轮|本轮结束原因|下一步|不续写原因|结果|recovery”
func autoCaptureProgress(setup autoFallbackSetup) (autoFallbackSetup, func() []string) {
	var mu sync.Mutex
	var lines []string
	inner := setup.wrap
	setup.wrap = func(ctx context.Context) context.Context {
		if inner != nil {
			ctx = inner(ctx)
		}
		return ContextWithContinuationObserver(ctx, func(progress ContinuationProgress) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf("阶段=%d|第 %d 轮|%s|next=%v|%s|%s|%s", progress.Stage, progress.Round, progress.RoundFinish, progress.Next,
				progress.Stop, progress.Result, progress.Recovery))
		})
	}
	return setup, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(lines)
	}
}

// autoRunPair 在 early（或 request 自带的模式）与 off 下各跑一次同样的输入（两次的环境分开给：带账号租约的环境不能共用），返回两次的结果与续写进度
func autoRunPair(t *testing.T, request GenerateRequest, gotSetup, offSetup autoFallbackSetup, rounds ...parityRound) (got, off autoFallbackResult, gotProgress, offProgress []string) {
	t.Helper()
	gotSetup, gotLines := autoCaptureProgress(gotSetup)
	got = autoFallbackRun(t, request, gotSetup, rounds...)
	offSetup, offLines := autoCaptureProgress(offSetup)
	off = autoFallbackRun(t, autoOff(request), offSetup, rounds...)
	return got, off, gotLines(), offLines()
}

// autoAssertLongSameAsOff 在 autoAssertSameAsOff 之外另比较续写进度（轮末报告、不续写原因、最终结果与 recovery）
func autoAssertLongSameAsOff(t *testing.T, name string, got, off autoFallbackResult, gotProgress, offProgress []string) {
	t.Helper()
	autoAssertSameAsOff(t, name, got, off)
	if fmt.Sprint(gotProgress) != fmt.Sprint(offProgress) {
		t.Errorf("%s：续写进度与 off 不同：\n得到 %q\noff  %q", name, gotProgress, offProgress)
	}
}

// autoRequestFields 返回安全必测第 7 条逐字节比较的部分：Playground 请求体里 safetySettings（第 3 项）、tools（第 7 项，工具配置也编在这里）与
// include_server_side_tool_invocations（第 14 项）的 JSON 写法，以及规范请求的 Tools（含 ToolConfig）
func autoRequestFields(t *testing.T, call autoFallbackCall) string {
	t.Helper()
	fields := []string{fmt.Sprintf("%+v", call.request.Tools)}
	for _, index := range []int{2, 6, 13} {
		if index >= len(call.body) {
			fields = append(fields, "<absent>")
			continue
		}
		encoded, err := json.Marshal(call.body[index])
		if err != nil {
			t.Fatal(err)
		}
		fields = append(fields, string(encoded))
	}
	return strings.Join(fields, " | ")
}

// autoHasRoundEnd 判断进度里有第 round 轮的轮末报告
func autoHasRoundEnd(progress []string, round int) bool {
	prefix := fmt.Sprintf("阶段=%d|第 %d 轮|", ContinuationRoundEnd, round)
	return slices.ContainsFunc(progress, func(line string) bool { return strings.HasPrefix(line, prefix) })
}

// TestAutoToolContinuationAdmission 见 docs/auto-tools.md 10.E10 的 long-/full- 子例：第一轮“思考 + 10 + call:google_search”，ReserveRegeneration 拒绝、剩余
// 期限不足时 commit 在钩子里失败、不保留信号，扣住的思考在判定之前放出，判定照 off：long- 为“只交出了思考 + 工具类原因”体面结束（max_tokens，
// 对外 length + provider_finish_reason；recovery=partial:malformed）；full- 的思考不算交出，与 off 同样按原规则处理（准入、期限同样不允许原规则的重新生成）。客户端事件、
// 结束原因、中断记录、续写进度与 off 相同，上游只发 1 次；准入被拒时已退还次数
func TestAutoToolContinuationAdmission(t *testing.T) {
	model, _ := autoToolModel("auto-test")
	leased := func(t *testing.T) autoFallbackSetup {
		pool := newRateTestPool(t, time.Minute, 1, 2, indexTestAccount(longTestAccount, BenefitTierFree, []Model{model}))
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: model.ID, Method: "generateContent"})
		t.Cleanup(func() { _ = lease.Release() })
		return autoFallbackSetup{
			wrap: func(ctx context.Context) context.Context { return ContextWithAccountLease(ctx, lease) },
			prepare: func(upstream *autoFallbackUpstream) {
				upstream.send = func(context.Context, int) { lease.RecordGenerationSent() }
			},
		}
	}
	rounds := []parityRound{autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出")}
	for name, request := range map[string]GenerateRequest{
		"long-":      autoLongRequest("最新新闻"),
		"不包裹的 full-": autoFullRequest("最新新闻", false),
		"包裹的 full-":  autoFullRequest("最新新闻", true),
	} {
		got, off, gotProgress, offProgress := autoRunPair(t, request, leased(t), leased(t), rounds...)
		autoAssertLongSameAsOff(t, name+"/准入被拒", got, off, gotProgress, offProgress)
		infos, notes := autoAutoLines(got)
		if len(got.calls) != 1 || got.budget.Remaining() != regenerationLimit || !strings.Contains(got.record.requestFlags(), "want_search") || len(notes) != 0 ||
			!slices.ContainsFunc(infos, func(line string) bool {
				return strings.HasPrefix(line, "自动打开内置工具 | 模型去调 google_search，但每分钟名额 1/1（已发出 1、预占 0，ACCOUNT_RPM_LIMIT），按原有规则处理 | 迹象=")
			}) {
			t.Fatalf("%s/准入被拒：上游 %d 次，剩余 %d 次，标志 %s，INFO %q，WARN %q", name, len(got.calls), got.budget.Remaining(), got.record.requestFlags(), infos, notes)
		}
		if name == "long-" {
			finish := rescueFinish(got.events)
			if finish.FinishReason != "max_tokens" || finish.ProviderReason != "malformed_function_call" ||
				!slices.ContainsFunc(gotProgress, func(line string) bool { return strings.HasSuffix(line, "|partial|partial:malformed") }) {
				t.Fatalf("long-/准入被拒：应体面结束：%s，进度 %q", autoEventDigest(got.events), gotProgress)
			}
		}
	}
	// 剩余期限不足：第一次发送用了 600ms，期限 1s
	synctest.Test(t, func(t *testing.T) {
		slow := func(timeout time.Duration) autoFallbackSetup {
			var cancel context.CancelFunc
			t.Cleanup(func() {
				if cancel != nil {
					cancel()
				}
			})
			return autoFallbackSetup{
				wrap: func(ctx context.Context) context.Context {
					ctx, cancel = context.WithTimeout(ctx, timeout)
					return ctx
				},
				prepare: func(upstream *autoFallbackUpstream) {
					upstream.send = func(_ context.Context, index int) {
						if index == 0 {
							time.Sleep(600 * time.Millisecond)
						}
					}
				},
			}
		}
		for name, request := range map[string]GenerateRequest{"long-": autoLongRequest("最新新闻"), "不包裹的 full-": autoFullRequest("最新新闻", false)} {
			got, off, gotProgress, offProgress := autoRunPair(t, request, slow(time.Second), slow(time.Second), rounds...)
			autoAssertLongSameAsOff(t, name+"/期限不足", got, off, gotProgress, offProgress)
			infos, _ := autoAutoLines(got)
			if len(got.calls) != 1 || !strings.Contains(got.record.requestFlags(), "want_search") || !slices.ContainsFunc(infos, func(line string) bool {
				return strings.HasPrefix(line, "自动打开内置工具 | 模型去调 google_search，但剩余期限不足（不到本次耗时的 1.2 倍），不重新生成 | 剩余=<dur>，按原有规则处理 | ")
			}) {
				t.Fatalf("%s/期限不足：上游 %d 次，标志 %s，INFO %q", name, len(got.calls), got.record.requestFlags(), infos)
			}
			// 期限充裕：照常兜底
			if roomy := autoFallbackRun(t, request, slow(20*time.Second), rounds...); len(roomy.calls) != 2 {
				t.Fatalf("%s/期限充裕时应兜底：上游 %d 次", name, len(roomy.calls))
			}
		}
	})
}

// TestAutoToolContinuationStreamHint 见 docs/auto-tools.md 10.E14 的 long-/full- 子例（12.Q4）：①流式、提示“你好”（不命中 4.8）、思考 + 10 +
// call:google_search：long- 的思考实时交出（不扣、不写 L5），上游只发 1 次，与 off 相同（只多 L4“流式请求没有查资料类字眼，思考未扣住”与 want_search）；
// 不包裹的 full- 本来就扣住全部内容、思考不算交出，观察器不扣思考（不写 L5），照常兜底（客户端看不到第 1 次的思考，与扣不扣思考无关）；④流式、提示“最新新闻”
// （命中 4.8、不命中提前开）：long- 扣住思考并兜底，不包裹的 full- 照常兜底
func TestAutoToolContinuationStreamHint(t *testing.T) {
	rounds := []parityRound{autoRound(pThought("第一次"), autoSearchFinish), autoAnswer("第二次", "答")}
	// ① long-
	plainLong := autoStreaming(autoLongRequest("你好"))
	got, off, gotProgress, offProgress := autoRunPair(t, plainLong, autoFallbackSetup{}, autoFallbackSetup{}, rounds...)
	autoAssertLongSameAsOff(t, "①long-", got, off, gotProgress, offProgress)
	infos, _ := autoAutoLines(got)
	if len(got.calls) != 1 || got.clock.pauses.Load() != 0 || got.record.requestFlags() != "no_tools,want_search" || fmt.Sprint(infos) !=
		"[自动打开内置工具 | 模型去调 google_search，但流式请求没有查资料类字眼，思考未扣住，按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search]" {
		t.Fatalf("①long-：上游 %d 次，暂停 %d，标志 %s，INFO %q", len(got.calls), got.clock.pauses.Load(), got.record.requestFlags(), infos)
	}
	// ① 不包裹的 full-
	result := autoFallbackRun(t, autoStreaming(autoFullRequest("你好", false)), autoFallbackSetup{}, rounds...)
	infos, notes := autoAutoLines(result)
	if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != autoSearchWire || len(infos) != 0 || len(notes) != 1 ||
		autoEventDigest(result.events) != "reasoning=第二次| ; text=答| ; usage=10/5/15 ; finish=stop|||false" {
		t.Fatalf("①full-：上游 %d 次，INFO %q，WARN %q，事件 %s", len(result.calls), infos, notes, autoEventDigest(result.events))
	}
	// ④
	for name, request := range map[string]GenerateRequest{
		"④long-": autoStreaming(autoLongRequest("最新新闻")), "④full-": autoStreaming(autoFullRequest("最新新闻", false)),
	} {
		result := autoFallbackRun(t, request, autoFallbackSetup{}, rounds...)
		infos, notes := autoAutoLines(result)
		wantInfos := 0
		if name == "④long-" {
			wantInfos = 1
		}
		if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != autoSearchWire || len(infos) != wantInfos || fmt.Sprint(notes) != "["+autoL3First+"]" ||
			summarizeLong(result.events).reasoning != "第二次" || summarizeLong(result.events).text != "答" || result.record.requestFlags() != "no_tools,regen_search" {
			t.Fatalf("%s：上游 %d 次，INFO %q，WARN %q，事件 %s，标志 %s", name, len(result.calls), infos, notes, autoEventDigest(result.events), result.record.requestFlags())
		}
	}
}

// TestAutoToolContinuationFirstRound 见 docs/auto-tools.md 10.F1：long- 第一轮思考 + 10 + call:google_search：续写循环不写第 1 轮的轮末报告（保留信号的第一轮
// 按“还可能被重新生成放弃”处理）、交回 Generate；Generate 打开搜索重新生成，系统指令里没有“无可用工具”说明；之后正文中途断流 → 断点续写轮的
// safetySettings、toolConfig、tools 与重新生成后的第一轮逐字节相同（安全必测第 7 条扩充），系统指令只多结束标记规则以外不变
func TestAutoToolContinuationFirstRound(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "非流式", true: "流式"}[stream]
		request := autoLongRequest("最新新闻")
		request.Stream = stream
		request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
		setup, progress := autoCaptureProgress(autoFallbackSetup{})
		result := autoFallbackRun(t, request, setup,
			autoRound(pThought("第一次"), autoSearchFinish),
			parityRound{chunks: []parityChunk{pThought("第二次"), pText("前半段，")}, end: "reset"},
			autoRound(pText("后半段。"), pFinish("STOP")))
		if len(result.calls) != 3 {
			t.Fatalf("%s：上游 %d 次", name, len(result.calls))
		}
		lines := progress()
		if ends := slices.DeleteFunc(slices.Clone(lines), func(line string) bool {
			return !strings.HasPrefix(line, fmt.Sprintf("阶段=%d|", ContinuationRoundEnd))
		}); len(ends) != 2 || !strings.HasPrefix(ends[0], fmt.Sprintf("阶段=%d|第 1 轮|流中断", ContinuationRoundEnd)) {
			// 保留信号的那次第一轮不写轮末报告：两条都属于重新生成后的那次发送（第 1 轮断流、第 2 轮写完）
			t.Fatalf("%s：轮末报告 %q", name, lines)
		}
		if autoWire6(t, result.calls[0]) != "<absent>" && autoWire6(t, result.calls[0]) != "null" || autoWire6(t, result.calls[1]) != autoSearchWire {
			t.Fatalf("%s：第 2 次应打开搜索：%s → %s", name, autoWire6(t, result.calls[0]), autoWire6(t, result.calls[1]))
		}
		if strings.Contains(result.calls[1].raw, "Tool availability") || result.calls[1].request.toolHint != "" {
			t.Fatalf("%s：兜底的那次不应加工具说明", name)
		}
		if a, b := autoRequestFields(t, result.calls[2]), autoRequestFields(t, result.calls[1]); a != b {
			t.Fatalf("%s：断点续写轮与重新生成后的第一轮应逐字节相同：\n%s\n%s", name, a, b)
		}
		if strings.Contains(result.calls[2].raw, "Tool availability") || result.calls[2].request.System != result.calls[1].request.System {
			t.Fatalf("%s：断点续写轮的系统指令不应变", name)
		}
		if summary := summarizeLong(result.events); summary.reasoning != "第二次" || summary.text != "前半段，后半段。" || fmt.Sprint(summary.finishes) != "[stop]" {
			t.Fatalf("%s：事件 %s", name, autoEventDigest(result.events))
		}
		if _, notes := autoAutoLines(result); fmt.Sprint(notes) != "["+autoL3First+"]" || result.record.requestFlags() != "no_tools,regen_search" {
			t.Fatalf("%s：L3 %q，标志 %s", name, notes, result.record.requestFlags())
		}
	}
}

// TestAutoToolContinuationNoSignal 见 docs/auto-tools.md 10.F2：long- 第一轮思考 + other、思考 + max_tokens（无信号）时判定与 off 相同（体面结束或延长），
// 客户端事件、结束原因、中断记录、日志（除 L5 外）与续写进度都与 off 相同；不包裹的 full- 同样
func TestAutoToolContinuationNoSignal(t *testing.T) {
	other := parityChunk{finish: "OTHER", message: "print(google_search(queries=['x']))", usage: [3]int64{10, 5, 15}}
	for _, test := range []struct {
		name   string
		rounds []parityRound
	}{
		{"思考+other", []parityRound{autoRound(pThought("想"), other), autoAnswer("想", "答"), autoAnswer("想", "答")}},
		{"思考+max_tokens", []parityRound{autoRound(pThought("想"), pFinish("MAX_TOKENS")), autoAnswer("想", "答"), autoAnswer("想", "答")}},
	} {
		for name, request := range map[string]GenerateRequest{
			"long-": autoLongRequest("最新新闻"), "long-流式": autoStreaming(autoLongRequest("最新新闻")), "不包裹的 full-": autoFullRequest("最新新闻", false),
		} {
			got, off, gotProgress, offProgress := autoRunPair(t, request, autoFallbackSetup{}, autoFallbackSetup{}, test.rounds...)
			autoAssertLongSameAsOff(t, name+"/"+test.name, got, off, gotProgress, offProgress)
			infos, notes := autoAutoLines(got)
			for _, line := range append(infos, notes...) {
				if line != autoL5 {
					t.Errorf("%s/%s：没有信号时只应多 L5：%q", name, test.name, line)
				}
			}
		}
	}
}

// TestAutoToolContinuationAfterDelivery 见 docs/auto-tools.md 10.F3（5.6 交出之后不改工具，续写循环每轮末的观测）：long- 交出正文后以工具类原因结束，四例
// （另有第 2 轮起的一例与工具包裹的 full- 两例，见函数末尾）：
//   - 请求无工具，10 + call:code_execution{…}：异常结束续写 1 轮，tools 不变，系统指令加 3.14.1 第一段，补 want_code、写 L4（客户端已收到内容…）；
//   - 提前开过搜索，新写法 10 + call:code_execution{…}：只续写 1 轮、不加任何说明（finishCallName 取不出名字），want_code、L4；
//   - 提前开过搜索，旧写法 10 + print(code_execution(…))：续写 1 轮，加第三段“只能使用本次请求里声明的工具”，want_code、L4；
//   - 提前开过搜索，幽灵 code_execution 函数调用 Part（stop）：按第 18 行不续写，want_code、L4。
//
// 续写轮的 safetySettings、toolConfig、tools 都与第一轮逐字节相同
func TestAutoToolContinuationAfterDelivery(t *testing.T) {
	codePrint := parityChunk{finish: "MALFORMED_FUNCTION_CALL", message: "print(code_execution(code='print(2**10)'))", usage: [3]int64{10, 5, 15}}
	const l4 = "自动打开内置工具 | 模型去调 code_execution，但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理 | 迹象="
	for _, test := range []struct {
		name, prompt, flags, sign, hint string
		rounds                          []parityRound
		calls                           int
	}{
		{"无工具+新写法", "你好", "no_tools,want_code", "结束原因 malformed_function_call，结束说明里的调用 code_execution", toolUnavailableHint,
			[]parityRound{autoRound(pText("前半段，"), autoCodeFinish), autoRound(pText("后半段。"), pFinish("STOP"))}, 2},
		{"提前开搜索+新写法", "网络搜索最新新闻", "no_tools,auto_search,want_code", "结束原因 malformed_function_call，结束说明里的调用 code_execution", "",
			[]parityRound{autoRound(pText("前半段，"), autoCodeFinish), autoRound(pText("后半段。"), pFinish("STOP"))}, 2},
		{"提前开搜索+旧写法", "网络搜索最新新闻", "no_tools,auto_search,want_code", "结束原因 malformed_function_call，结束说明里的调用 code_execution", toolUndeclaredHint,
			[]parityRound{autoRound(pText("前半段，"), codePrint), autoRound(pText("后半段。"), pFinish("STOP"))}, 2},
		{"提前开搜索+幽灵调用", "网络搜索最新新闻", "no_tools,auto_search,want_code", "幽灵函数调用 code_execution", "",
			[]parityRound{autoRound(pText("前半段，"), parityChunk{call: "code_execution"}, pFinish("STOP")), autoAnswer("不应", "发出")}, 1},
	} {
		result := autoFallbackRun(t, autoLongRequest(test.prompt), autoFallbackSetup{}, test.rounds...)
		if len(result.calls) != test.calls {
			t.Fatalf("%s：上游 %d 次", test.name, len(result.calls))
		}
		infos, notes := autoAutoLines(result)
		if result.record.requestFlags() != test.flags || len(notes) != 0 || !slices.Contains(infos, l4+test.sign) {
			t.Fatalf("%s：标志 %s，INFO %q，WARN %q", test.name, result.record.requestFlags(), infos, notes)
		}
		if test.calls < 2 {
			continue
		}
		if a, b := autoRequestFields(t, result.calls[1]), autoRequestFields(t, result.calls[0]); a != b {
			t.Fatalf("%s：续写轮的工具应与第一轮逐字节相同：\n%s\n%s", test.name, a, b)
		}
		hint := result.calls[1].request.toolHint
		if test.hint == "" && hint != "" || test.hint != "" && !strings.HasPrefix(hint, test.hint) {
			t.Fatalf("%s：续写轮的工具说明 = %q", test.name, hint)
		}
		if summary := summarizeLong(result.events); summary.text != "前半段，后半段。" {
			t.Fatalf("%s：事件 %s", test.name, autoEventDigest(result.events))
		}
	}

	// 检查点 1 在第 2 轮及以后（第一轮的钩子不经过这里）：long- 第一轮交出正文后断流，救援轮交出“中段，”后以 10 + call:code_execution{…} 结束，下一轮写完。
	// 每轮末的观测记 want_code 与 L4，各轮的工具与第一轮逐字节相同
	later := autoFallbackRun(t, autoLongRequest("你好"), autoFallbackSetup{},
		parityRound{chunks: []parityChunk{pText("前半段，")}, end: "reset"},
		autoRound(pText("中段，"), autoCodeFinish),
		autoRound(pText("后半段。"), pFinish("STOP")))
	infos, notes := autoAutoLines(later)
	if len(later.calls) != 3 || later.record.requestFlags() != "no_tools,want_code" || len(notes) != 0 ||
		!slices.Contains(infos, l4+"结束原因 malformed_function_call，结束说明里的调用 code_execution") ||
		summarizeLong(later.events).text != "前半段，中段，后半段。" {
		t.Fatalf("第 2 轮：上游 %d 次，标志 %s，INFO %q，WARN %q，事件 %s", len(later.calls), later.record.requestFlags(), infos, notes, autoEventDigest(later.events))
	}
	for index := 1; index < len(later.calls); index++ {
		if a, b := autoRequestFields(t, later.calls[index]), autoRequestFields(t, later.calls[0]); a != b {
			t.Fatalf("第 2 轮：第 %d 次的工具应与第一轮逐字节相同：\n%s\n%s", index+1, a, b)
		}
	}

	// 工具包裹的 full-：包裹轮里的幽灵调用被 wrapRound.unpack 吞掉、工具类结束说明在到达这里之前被改写，每轮末的观测按这一轮的包裹摘要认出（5.1 第 3 项）。
	// 第一轮 W5 两段后以 stop 结束、发回执续接；第二轮交出一段后①以 10 + call:code_execution{…} 结束，②出现幽灵 google_search 调用；之后写完
	codeMessage := wrapFinishWithMessage(10, "Malformed function call: call:code_execution{code:print(2**10)}")
	for name, test := range map[string]struct {
		second, flags, sign string
	}{
		"10+call:code_execution": {longStream(wrapFrame(wrapFinalPart("中段。", true)), codeMessage), "wrap,no_tools,want_code", "code_execution"},
		"幽灵 google_search":       {longStream(wrapW5Frame("中段。"), wrapFrame(autoGhostPart), wrapStop), "wrap,no_tools,want_search", "google_search"},
	} {
		setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			upstream.literal = true
			upstream.raw = map[int]string{
				0: longStream(wrapW5Frame("前半段。"), wrapStop),
				1: test.second,
				2: longStream(wrapW5Frame("后半段。"), wrapStop),
				3: longStream(wrapFinalFrame("完。", false), wrapStop),
			}
		}}
		result := autoFallbackRun(t, autoFullRequest("你好", true), setup)
		infos, notes := autoAutoLines(result)
		tool := strings.TrimPrefix(test.flags, "wrap,no_tools,want_")
		want := "自动打开内置工具 | 模型去调 " + map[string]string{"code": autoToolCode, "search": autoToolSearch}[tool] +
			"，但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理 | 迹象=包裹轮里的调用 " + test.sign
		if result.calls[0].request.wrap == nil || result.record.requestFlags() != test.flags || len(notes) != 0 || !slices.Contains(infos, want) {
			t.Fatalf("包裹的 full-/%s：上游 %d 次，标志 %s，INFO %q，WARN %q", name, len(result.calls), result.record.requestFlags(), infos, notes)
		}
		for index := 1; index < len(result.calls); index++ {
			if a, b := autoRequestFields(t, result.calls[index]), autoRequestFields(t, result.calls[0]); a != b {
				t.Fatalf("包裹的 full-/%s：第 %d 次的工具应与第一轮逐字节相同：\n%s\n%s", name, index+1, a, b)
			}
		}
	}
}

// TestAutoToolContinuationWrapped 见 docs/auto-tools.md 10.F4：工具包裹的 full-，第一轮“思考 + 10 + call:google_search”（结束说明在到达 Generate 之前被改写）
// 与“思考 + 幽灵 google_search 调用”（被 wrapRound.unpack 吞掉）各一，Playground 与 Build 各跑：由包裹轮的摘要认出调用（迹象“包裹轮里的调用 google_search”），
// 去掉包裹、加结束标记、打开搜索重新生成；第 2 次请求没有 final 声明（Build 上没有 ANY + ["final"]），系统指令带结束标记规则；L3 的输入为“已打开
// google_search，已去掉工具包裹（改用结束标记），已换随机后缀”；请求标志含 wrap 与 regen_search
func TestAutoToolContinuationWrapped(t *testing.T) {
	for _, channel := range []string{"playground", "build"} {
		for name, first := range map[string]parityRound{
			"10+call:google_search": autoRound(pThought("想"), autoSearchFinish),
			"幽灵调用":                  autoRound(pThought("想"), parityChunk{call: "google_search"}, pFinish("STOP")),
		} {
			name = channel + "/" + name
			result := autoFallbackRun(t, autoFullRequest("最新新闻", true), autoFallbackSetup{channel: channel}, first, autoAnswer("第二次", "答"))
			if len(result.calls) != 2 || result.calls[0].request.wrap == nil || !hasFinal(result.calls[0].request) {
				t.Fatalf("%s：上游 %d 次，第 1 次应包裹", name, len(result.calls))
			}
			second := result.calls[1]
			if second.request.wrap != nil || hasFinal(second.request) || fmt.Sprint(second.request.Tools.Google) != "[google_search]" ||
				!strings.Contains(second.raw, "Completion marker:") {
				t.Fatalf("%s：第 2 次应去掉包裹、加结束标记、打开搜索：%+v", name, second.request.Tools)
			}
			if channel == "build" {
				if string(second.build["toolConfig"]) != "" || string(second.build["tools"]) != `[{"googleSearch":{}}]` {
					t.Fatalf("%s：第 2 次 Build 请求体 toolConfig=%s tools=%s", name, second.build["toolConfig"], second.build["tools"])
				}
			} else if autoWire6(t, second) != autoSearchWire {
				t.Fatalf("%s：第 2 次请求第 7 项 = %s", name, autoWire6(t, second))
			}
			_, notes := autoAutoLines(result)
			if len(notes) != 1 || !strings.Contains(notes[0], "| 迹象=包裹轮里的调用 google_search |") ||
				!strings.HasSuffix(notes[0], "| 输入=已打开 google_search，已去掉工具包裹（改用结束标记），已换随机后缀") {
				t.Fatalf("%s：L3 = %q", name, notes)
			}
			if flags := result.record.requestFlags(); flags != "wrap,no_tools,regen_search" {
				t.Fatalf("%s：标志 = %s", name, flags)
			}
			if got := autoEventDigest(result.events); got != "reasoning=第二次| ; text=答| ; usage=10/5/15 ; finish=stop|||false" {
				t.Fatalf("%s：事件 = %s", name, got)
			}
		}
	}
}

// TestAutoToolContinuationWrappedNoRounds 见 docs/auto-tools.md 5.5、10.F4 的例外：ANTI_TRUNCATION_MAX_ROUNDS=0 时包裹照常启用（wrapEligible 不看轮数），
// 兜底去掉包裹后 applyEndMarker 因轮数为 0 不加结束标记（核对轮发不出）。第 2 次请求既没有包裹也没有标记，L3 的输入只写“已去掉工具包裹”，
// 不写“改用结束标记”，与同一请求的 INFO“不加结束标记：ANTI_TRUNCATION_MAX_ROUNDS=0”一致
func TestAutoToolContinuationWrappedNoRounds(t *testing.T) {
	for _, channel := range []string{"playground", "build"} {
		for name, first := range map[string]parityRound{
			"10+call:google_search": autoRound(pThought("想"), autoSearchFinish),
			"幽灵调用":                  autoRound(pThought("想"), parityChunk{call: "google_search"}, pFinish("STOP")),
		} {
			name = channel + "/" + name
			request := autoFullRequest("最新新闻", true)
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0}
			result := autoFallbackRun(t, request, autoFallbackSetup{channel: channel}, first, autoAnswer("第二次", "答"))
			if len(result.calls) != 2 || result.calls[0].request.wrap == nil || !hasFinal(result.calls[0].request) {
				t.Fatalf("%s：上游 %d 次，第 1 次应包裹", name, len(result.calls))
			}
			second := result.calls[1]
			if second.request.wrap != nil || hasFinal(second.request) || second.request.endMarker || strings.Contains(second.raw, "Completion marker:") ||
				fmt.Sprint(second.request.Tools.Google) != "[google_search]" {
				t.Fatalf("%s：第 2 次应去掉包裹、不加结束标记、打开搜索：endMarker=%v %+v", name, second.request.endMarker, second.request.Tools)
			}
			infos, notes := autoAutoLines(result)
			if len(notes) != 1 || strings.Contains(notes[0], "改用结束标记") ||
				!strings.HasSuffix(notes[0], "| 输入=已打开 google_search，已去掉工具包裹，已换随机后缀") {
				t.Fatalf("%s：L3 = %q", name, notes)
			}
			result.infos.mu.Lock()
			skipped := slices.Contains(result.infos.infos, endMarkerSkippedInfo+endMarkerNoRoundsSkip)
			added := slices.ContainsFunc(result.infos.infos, func(line string) bool { return strings.HasPrefix(line, "抗截断 | 已加结束标记") })
			result.infos.mu.Unlock()
			if !skipped || added {
				t.Fatalf("%s：应写“不加结束标记：ANTI_TRUNCATION_MAX_ROUNDS=0”、不写“已加结束标记”：INFO %q", name, infos)
			}
			if flags := result.record.requestFlags(); flags != "wrap,no_tools,regen_search" {
				t.Fatalf("%s：标志 = %s", name, flags)
			}
			if got := autoEventDigest(result.events); got != "reasoning=第二次| ; text=答| ; usage=10/5/15 ; finish=stop|||false" {
				t.Fatalf("%s：事件 = %s", name, got)
			}
		}
	}
}

// TestAutoToolContinuationUnwrapped 见 docs/auto-tools.md 10.F5：不包裹的 full-（FULL_OUTPUT_WRAP=false）第一轮幽灵 google_search 调用：先于 full- 的扣住缓冲
// 截住（不进扣住缓冲、不置 calledFunction），打开搜索重新生成；之后的正文照扣住一次交出，结束原因不因交出过函数调用改写
func TestAutoToolContinuationUnwrapped(t *testing.T) {
	for _, stream := range []bool{false, true} {
		request := autoFullRequest("最新新闻", false)
		request.Stream = stream
		result := autoFallbackRun(t, request, autoFallbackSetup{}, autoRound(parityChunk{call: "google_search"}, pFinish("STOP")), autoAnswer("第二次", "答"))
		if len(result.calls) != 2 || autoWire6(t, result.calls[1]) != autoSearchWire || result.record.requestFlags() != "no_tools,regen_search" {
			t.Fatalf("流式=%v：上游 %d 次，标志 %s", stream, len(result.calls), result.record.requestFlags())
		}
		if got := autoEventDigest(result.events); got != "reasoning=第二次| ; text=答| ; usage=10/5/15 ; finish=stop|||false" {
			t.Fatalf("流式=%v：事件 = %s", stream, got)
		}
		if _, notes := autoAutoLines(result); len(notes) != 1 || !strings.Contains(notes[0], "迹象=幽灵函数调用 google_search") {
			t.Fatalf("流式=%v：L3 = %q", stream, notes)
		}
	}
}

// TestAutoToolContinuationNoPlan 见 docs/auto-tools.md 5.5“不包裹的 full-（建不出计划等）”：模型目录没有单轮输出上限时 full- 建不出续写计划（也不包裹），
// 第 1c 段起同样建观察器（不扣思考，幽灵调用与代码执行片段先于 full- 的扣住缓冲截住），在 Generate 解码结束后 resolve，出口按 plan == nil 观测。流式与
// 非流式各一：
//   - 幽灵 google_search、思考 + 幽灵 google_search、思考 + 10 + call:google_search：上游 2 次，第 2 次带搜索，客户端看不到第 1 次的思考与调用；
//   - 无信号对照（思考 + 幽灵 lookup 调用、思考 + 正文 stop）：与 off 相同（只多 L5 以外的行都不许出现）；
//   - 交出正文后以 10 + call:code_execution 结束：不兜底，与 off 相同，写 L4“客户端已收到内容…”、补 want_code
func TestAutoToolContinuationNoPlan(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	defaults.MaxOutputTokens = 0
	setup := func() autoFallbackSetup { return autoFallbackSetup{model: &model, defaults: &defaults} }
	noPlan := func(t *testing.T, label string, result autoFallbackResult) {
		t.Helper()
		result.infos.mu.Lock()
		defer result.infos.mu.Unlock()
		if !slices.Contains(result.infos.infos, endMarkerSkippedInfo+"建不出续写计划（模型目录没有单轮输出上限）") {
			t.Fatalf("%s：应建不出续写计划：INFO %q", label, result.infos.infos)
		}
	}
	request := func(stream bool) GenerateRequest {
		// 客户端给出单轮上限（目录没有时请求按它编码），续写计划仍因目录没有单轮输出上限建不出（continuation.go 的 newContinuationPlanFor）
		request := autoFullRequest("最新新闻", true)
		limit := int64(8192)
		request.Config.MaxOutputTokens = &limit
		request.Stream = stream
		return request
	}
	for _, stream := range []bool{false, true} {
		for name, first := range map[string]parityRound{
			"幽灵调用":                     autoRound(parityChunk{call: "google_search"}, pFinish("STOP")),
			"思考+幽灵调用":                  autoRound(pThought("想"), parityChunk{call: "google_search"}, pFinish("STOP")),
			"思考+10+call:google_search": autoRound(pThought("想"), autoSearchFinish),
		} {
			label := fmt.Sprintf("流式=%v/%s", stream, name)
			result := autoFallbackRun(t, request(stream), setup(), first, autoAnswer("第二次", "答"))
			noPlan(t, label, result)
			if len(result.calls) != 2 || autoWire6(t, result.calls[0]) == autoSearchWire || autoWire6(t, result.calls[1]) != autoSearchWire ||
				result.calls[0].request.wrap != nil || result.calls[1].request.wrap != nil {
				t.Fatalf("%s：上游 %d 次，应在第 2 次打开搜索", label, len(result.calls))
			}
			if got := autoEventDigest(result.events); got != "reasoning=第二次| ; text=答| ; usage=10/5/15 ; finish=stop|||false" {
				t.Fatalf("%s：客户端不应看到第 1 次的思考与调用：事件 = %s", label, got)
			}
			if flags := result.record.requestFlags(); flags != "no_tools,regen_search" {
				t.Fatalf("%s：标志 = %s", label, flags)
			}
			if _, notes := autoAutoLines(result); len(notes) != 1 || !strings.Contains(notes[0], "客户端还没收到内容，模型去调没开的 google_search") {
				t.Fatalf("%s：L3 = %q", label, notes)
			}
		}
		for name, first := range map[string]parityRound{
			"思考+幽灵 lookup": autoRound(pThought("想"), parityChunk{call: "lookup"}, pFinish("STOP")),
			"思考+正文 stop":   autoAnswer("想", "答"),
		} {
			label := fmt.Sprintf("流式=%v/%s", stream, name)
			got, off, gotProgress, offProgress := autoRunPair(t, request(stream), setup(), setup(), first, autoAnswer("不应", "发出"))
			noPlan(t, label, got)
			autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
			if infos, notes := autoAutoLines(got); len(infos)+len(notes) != 0 || got.record.requestFlags() != "no_tools" {
				t.Errorf("%s：无信号不应写自动工具的日志：INFO %q，WARN %q，标志 %s", label, infos, notes, got.record.requestFlags())
			}
		}
		label := fmt.Sprintf("流式=%v/交出正文后 10+call:code_execution", stream)
		got, off, gotProgress, offProgress := autoRunPair(t, request(stream), setup(), setup(), autoRound(pText("前半段，"), autoCodeFinish), autoAnswer("不应", "发出"))
		noPlan(t, label, got)
		autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
		infos, notes := autoAutoLines(got)
		if len(notes) != 0 || got.record.requestFlags() != "no_tools,want_code" || !slices.Contains(infos, "自动打开内置工具 | 模型去调 code_execution，但"+
			autoReasonDelivered+"，按原有规则处理 | 迹象=结束原因 malformed_function_call，结束说明里的调用 code_execution") {
			t.Errorf("%s：INFO %q，WARN %q，标志 %s，事件 %s", label, infos, notes, got.record.requestFlags(), autoEventDigest(got.events))
		}
		// Generate 出口的观测（5.6 检查点 2）：Build 通道交出正文、幽灵 code_execution 调用、STOP 之后流尾 13。这次解码以错误结束，resolve 不求信号；
		// 流尾错误随后按完成照做（CompletedTrailer），出口按 plan == nil 以最终结束事件与已交出的输出观测，写 L4、补 want_code
		label = fmt.Sprintf("流式=%v/Build 交出正文后幽灵 code_execution + 流尾 13", stream)
		build := setup()
		build.channel = "build"
		trailer := parityRound{chunks: []parityChunk{pText("前半段，"), {call: "code_execution"}, pFinish("STOP")}, end: "trailer:13"}
		got, off, gotProgress, offProgress = autoRunPair(t, request(stream), build, build, trailer, autoAnswer("不应", "发出"))
		noPlan(t, label, got)
		autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
		infos, notes = autoAutoLines(got)
		if len(got.calls) != 1 || len(notes) != 0 || got.record.requestFlags() != "no_tools,want_code" || !slices.Contains(infos, "自动打开内置工具 | 模型去调 code_execution，但"+
			autoReasonDelivered+"，按原有规则处理 | 迹象=幽灵函数调用 code_execution") {
			t.Errorf("%s：上游 %d 次，INFO %q，WARN %q，标志 %s，事件 %s", label, len(got.calls), infos, notes, got.record.requestFlags(), autoEventDigest(got.events))
		}
	}
}

// TestAutoToolContinuationResume 见 docs/auto-tools.md 10.F6（兜底打开的情形；提前开的情形见 TestAutoToolResumeRestores）：包裹的 full- 第一轮兜底打开搜索
// （去掉包裹、改用结束标记）之后，扣住正文期间流尾 429 → 交出续写状态（记下兜底打开的 google_search），换号后的续写轮在新账号目录没有这项能力时照样原样
// 带上，safetySettings、tools 与重新生成后的那一轮逐字节相同，系统指令同样带结束标记规则、不再包裹
func TestAutoToolContinuationResume(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{1: regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4))}
	}}
	client, upstream := autoFallbackClient(t, setup, autoRound(pThought("想"), autoSearchFinish), parityRound{}, autoRound(pText("第二段。"), pFinish("STOP")))
	bare := model
	bare.Capabilities = map[string]bool{"chat_model": true}
	client.catalogs[resumeAccountB] = modelCatalog{models: []Model{bare}, entries: map[string]modelEntry{bare.ID: {model: bare, defaults: defaults}}}
	request := autoFullRequest("最新新闻", true)
	request.ResumeSwitch = true
	first := autoFallbackGenerate(t, client, upstream, request, setup)
	if first.err != nil || len(first.calls) != 2 {
		t.Fatalf("第一个账号：上游 %d 次，错误 %v", len(first.calls), first.err)
	}
	resumable := resumableFrom(t, first.events)
	if fmt.Sprint(resumable.State.autoTools) != "[google_search]" {
		t.Fatalf("续写状态应记下兜底打开的工具：%v", resumable.State.autoTools)
	}
	resumed := request
	resumed.AccountID, resumed.Resume, resumed.AutoTools = resumeAccountB, resumable.State, nil
	second := autoFallbackGenerate(t, client, upstream, resumed, setup)
	if second.err != nil || len(second.calls) != 1 {
		t.Fatalf("换号后：上游 %d 次，错误 %v", len(second.calls), second.err)
	}
	if a, b := autoRequestFields(t, second.calls[0]), autoRequestFields(t, first.calls[1]); a != b {
		t.Fatalf("换号后续写轮的工具应与重新生成后的那一轮逐字节相同：\n%s\n%s", a, b)
	}
	if second.calls[0].request.wrap != nil || hasFinal(second.calls[0].request) || !strings.Contains(second.calls[0].raw, "Completion marker:") {
		t.Fatalf("换号后不应再包裹，应带结束标记规则")
	}
	if summary := summarizeLong(second.events); summary.text != "第一段，第二段。" || len(summary.errs) != 0 {
		t.Fatalf("换号后：事件 %s", autoEventDigest(second.events))
	}
}

// autoOfficialSetup 返回有官网续写能力（能力码 91）且带三种内置工具能力的模型环境（单轮上限 32768：总上限更大时按官网分段；续写总上限 1048576）
func autoOfficialSetup() autoFallbackSetup {
	model, _ := autoToolModel("argon-auto")
	model.OutputTokenLimit = 32768
	model.Capabilities["output_continuation"] = true
	defaults := GenerationDefaults{MaxOutputTokens: 32768, ContinuedOutputTokens: 1048576}
	return autoFallbackSetup{model: &model, defaults: &defaults}
}

// TestAutoToolContinuationOfficial 见 docs/auto-tools.md 10.F7：官网续写计划（能力码 91）+ 提前开：编码不报错，第一轮带搜索，延长轮复制原请求（含工具、
// 带续写 token）
func TestAutoToolContinuationOfficial(t *testing.T) {
	setup := autoOfficialSetup()
	setup.prepare = func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{
			0: longStream(longTextFrame("第一段", false), longFinishFrame(22, "tok-1", 100, 32000, 32100)),
			1: longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 100, 100, 200)),
		}
	}
	request := autoToolRequest(setup.model.ID, "网络搜索最新新闻")
	request.LongOutput, request.LongOutputDefaultTokens = true, 65536
	result := autoFallbackRun(t, request, setup)
	if len(result.calls) != 2 || summarizeLong(result.events).text != "第一段第二段" || len(summarizeLong(result.events).errs) != 0 {
		t.Fatalf("上游 %d 次，事件 %s", len(result.calls), autoEventDigest(result.events))
	}
	if autoWire6(t, result.calls[0]) != autoSearchWire || autoWire6(t, result.calls[1]) != autoSearchWire {
		t.Fatalf("延长轮应复制原请求的工具：%s / %s", autoWire6(t, result.calls[0]), autoWire6(t, result.calls[1]))
	}
	if body := result.calls[1].body; len(body) != 17 || body[16] != "tok-1" {
		t.Fatalf("第 2 轮应是带续写 token 的延长轮：%v", body)
	}
	if result.record.requestFlags() != "no_tools,auto_search" {
		t.Fatalf("标志 = %s", result.record.requestFlags())
	}
}

// autoGhostPart 为 google_search 的幽灵函数调用 part
const autoGhostPart = `[null,null,null,null,null,null,null,null,null,null,["google_search"]]`

// TestAutoToolContinuationPolicyFrame 见 docs/auto-tools.md 10.F8（复查意见第 1、11 条；安全必测第 3 条在 early 与 fallback 下重跑）：long- 与不包裹的 full-
// 各两例——①“幽灵 google_search 调用 + 最后一帧形态异常”；②“思考 + 10 + call:google_search + 最后一帧形态异常”（形态按带正文的帧比较，异常的是最后
// 一个正文帧）——early 与 fallback 下各跑，流式与非流式各一；另加包裹的 full- 一例：包裹轮两帧参数不合法的 final（记 mismatched、不交出，D=否）+ 形态异常
// 的最后一帧 + 10 + call:google_search（包裹轮里的调用）。全部：上游只发 1 次，钩子的 excluded 为真、没有信号，客户端事件（含思考与调用的内容、顺序）、
// 结束原因（max_tokens + policy_frame；①交出过幽灵调用，照第 18 行按上游 stop 结束）、中断记录、日志（除 L5 外）与续写进度和 off 相同，不写 L3/L4、
// 不补 regen_*/want_*
func TestAutoToolContinuationPolicyFrame(t *testing.T) {
	// 带内容的帧是有正文的帧（思考与幽灵调用不算，包裹轮的 final 调用帧也算）：不包裹时最后一个正文帧缺用量即形态异常，它之前的正文照常交出（D=是）
	ghost := longStream(wrapShapeFrame(autoGhostPart, true, true, true), shapeFrame("甲", true, true, true), shapeFrame("乙", true, false, true),
		longFinishFrame(1, "", 10, 5, 15))
	thought := longStream(wrapShapeFrame(longPart("想", true), true, true, true), shapeFrame("甲", true, true, true), shapeFrame("乙", true, false, true),
		autoSearch10Frame)
	badFinal := wrapCallPart("final", wrapArgs(`["text",[null,null,"x"]]`), "")
	wrapped := longStream(wrapShapeFrame(badFinal, true, true, true), wrapShapeFrame(badFinal, true, false, true), autoSearch10Frame)
	type policyCase struct {
		name    string
		request GenerateRequest
		raw     string
	}
	var cases []policyCase
	for _, mode := range []string{"early", "fallback"} {
		for _, stream := range []bool{false, true} {
			for prefix, request := range map[string]GenerateRequest{"long-": autoLongRequest("最新新闻"), "不包裹的 full-": autoFullRequest("最新新闻", false)} {
				request.Stream = stream
				if mode == "fallback" {
					request = autoFallbackMode(request)
				}
				label := fmt.Sprintf("%s/%s/流式=%v", mode, prefix, stream)
				cases = append(cases, policyCase{label + "/①幽灵调用", request, ghost}, policyCase{label + "/②思考+10", request, thought})
			}
			wrap := autoFullRequest("最新新闻", true)
			wrap.Stream = stream
			if mode == "fallback" {
				wrap = autoFallbackMode(wrap)
			}
			cases = append(cases, policyCase{fmt.Sprintf("%s/包裹的 full-/流式=%v", mode, stream), wrap, wrapped})
		}
	}
	for _, test := range cases {
		setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			upstream.raw, upstream.literal = map[int]string{0: test.raw}, true
		}}
		got, off, gotProgress, offProgress := autoRunPair(t, test.request, setup, setup, autoAnswer("不应", "发出"))
		autoAssertLongSameAsOff(t, test.name, got, off, gotProgress, offProgress)
		// ①交出过幽灵调用，判定表第 18 行（outcome.tools）先于第 21 行，照上游 stop 结束（与 off 相同）；其余按第 21 行结束
		finish := rescueFinish(got.events)
		policy := finish.FinishReason == "max_tokens" && finish.ProviderReason == ProviderReasonPolicyFrame
		if len(got.calls) != 1 || policy == strings.HasSuffix(test.name, "①幽灵调用") {
			t.Errorf("%s：上游 %d 次，结束 %s/%s", test.name, len(got.calls), finish.FinishReason, finish.ProviderReason)
		}
		// 排除条件在求信号之前：没有信号，也就不写 L4、不补 want_*（已交出的情形本来也兜不了底，但不应按“模型想调工具”记）
		infos, notes := autoAutoLines(got)
		if len(notes) != 0 || slices.ContainsFunc(infos, func(line string) bool { return line != autoL5 }) || got.record.requestFlags() != "no_tools" &&
			got.record.requestFlags() != "wrap,no_tools" || got.budget.Used() != 0 {
			t.Errorf("%s：策略提示帧嫌疑不应兜底：INFO %q，WARN %q，标志 %s（重新生成 %d 次）", test.name, infos, notes, got.record.requestFlags(), got.budget.Used())
		}
	}
}

// TestAutoToolContinuationSecondRound 见 docs/auto-tools.md 10.F9（复查意见第 9 条）：官网续写计划下第一轮只有思考就写到上限（结束原因 continuation，
// 走延长）、第二轮出现幽灵 google_search 调用：钩子因写到上限（excluded）不保留信号，第二轮观察器对之后的事件一律放行，调用照常交出（不包裹的 full-
// 进扣住缓冲）、照原规则结束，与 off 相同。不包裹的 full- 与 long- 各一，流式与非流式各一
func TestAutoToolContinuationSecondRound(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for name, full := range map[string]bool{"long-": false, "不包裹的 full-": true} {
			setup := autoOfficialSetup()
			setup.prepare = func(upstream *autoFallbackUpstream) {
				upstream.raw = map[int]string{
					0: longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 100, 32000, 32100)),
					1: longStream(longToolFrame("google_search"), longTextFrame("答", false), longFinishFrame(1, "", 100, 100, 200)),
				}
			}
			request := autoToolRequest(setup.model.ID, "最新新闻")
			request.Stream, request.LongOutputDefaultTokens = stream, 65536
			if full {
				request.FullOutput = true
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
			} else {
				request.LongOutput = true
			}
			label := fmt.Sprintf("%s/流式=%v", name, stream)
			got, off, gotProgress, offProgress := autoRunPair(t, request, setup, setup)
			autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
			if len(got.calls) != 2 || summarizeLong(got.events).tools != 1 {
				t.Errorf("%s：上游 %d 次，事件 %s", label, len(got.calls), autoEventDigest(got.events))
			}
			if _, notes := autoAutoLines(got); len(notes) != 0 || strings.Contains(got.record.requestFlags(), "regen_") {
				t.Errorf("%s：第二轮不应兜底：%q %s", label, notes, got.record.requestFlags())
			}
		}
	}
}

// TestAutoToolContinuationExtendExcluded 见 docs/auto-tools.md 5.1 第 3 条、10.F9（钩子排除条件“写到单轮上限或上游要求续写”）：第一轮只有幽灵 google_search
// 调用（观察器截住，之后没有别的事件），一例配官网续写 22（结束原因 continuation），一例配延长计划下的 max_tokens；long- 与不包裹的 full- 各跑：钩子因
// 写到上限不保留信号，扣住的调用在判定之前放出，判定走延长，与 off 相同（客户端事件、中断记录、日志与续写进度），不写“续写循环没有交回第一轮”
func TestAutoToolContinuationExtendExcluded(t *testing.T) {
	ghost := longToolFrame("google_search")
	for _, full := range []bool{false, true} {
		for name, test := range map[string]struct {
			setup func() autoFallbackSetup
			limit int64
			raw   []string
		}{
			"官网续写 22": {autoOfficialSetup, 65536, []string{longStream(ghost, longFinishFrame(22, "tok-1", 100, 32000, 32100)),
				longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 100, 100, 200))}},
			"延长计划 max_tokens": {func() autoFallbackSetup { return autoFallbackSetup{} }, 20000, []string{longStream(ghost, longFinishFrame(2, "", 10, 5, 15)),
				longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 10, 5, 15))}},
		} {
			label := fmt.Sprintf("%s/full=%v", name, full)
			setup := test.setup()
			raw := test.raw
			setup.prepare = func(upstream *autoFallbackUpstream) {
				upstream.raw, upstream.literal = map[int]string{0: raw[0], 1: raw[1]}, true
			}
			model := "auto-test"
			if setup.model != nil {
				model = setup.model.ID
			}
			request := autoToolRequest(model, "最新新闻")
			request.LongOutputDefaultTokens = test.limit
			if full {
				request.FullOutput = true
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
			} else {
				request.LongOutput = true
			}
			got, off, gotProgress, offProgress := autoRunPair(t, request, setup, setup, autoAnswer("不应", "发出"), autoAnswer("不应", "发出"))
			autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
			infos, notes := autoAutoLines(got)
			if got.clock.pauses.Load() == 0 || len(notes) != 0 || got.budget.Used() != 0 || strings.Contains(got.record.requestFlags(), "want_") ||
				slices.ContainsFunc(infos, func(line string) bool { return strings.Contains(line, autoReasonNoReturn) }) {
				t.Errorf("%s：写到上限的第一轮不应保留信号：暂停 %d，INFO %q，WARN %q，标志 %s", label, got.clock.pauses.Load(), infos, notes, got.record.requestFlags())
			}
		}
	}
}

// TestAutoToolContinuationCompletedTrailer 见 docs/auto-tools.md 5.5、5.8 前提（完成帧 stop 之后流尾报错，判定表第 15 行）：long- 与不包裹的 full- 第一轮为
// 幽灵 google_search 调用（观察器截住）+ stop + 流尾 500 或 429：观察器还扣着的调用按已交出算（不兜底时随后原样放出），流尾错误挂在结束事件上、按正常
// 完成；钩子把挂着流尾错误的结束当作以错误结束，不兜底。与 off 相同（客户端事件、中断记录、日志与续写进度），上游只发 1 次，不写 L3
func TestAutoToolContinuationCompletedTrailer(t *testing.T) {
	for _, trailer := range []string{`[13,"Internal error encountered."]`, resumeQuotaTrailer} {
		for name, request := range map[string]GenerateRequest{"long-": autoLongRequest("最新新闻"), "不包裹的 full-": autoFullRequest("最新新闻", false)} {
			for _, stream := range []bool{false, true} {
				label := fmt.Sprintf("%s/流尾 %s/流式=%v", name, trailer, stream)
				request.Stream = stream
				raw := regenStream(trailer, longToolFrame("google_search"), longFinishFrame(1, "", 10, 5, 15))
				setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
					upstream.raw, upstream.literal = map[int]string{0: raw}, true
				}}
				got, off, gotProgress, offProgress := autoRunPair(t, request, setup, setup, autoAnswer("不应", "发出"), autoAnswer("不应", "发出"))
				autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
				_, notes := autoAutoLines(got)
				if got.clock.pauses.Load() == 0 || len(got.calls) != 1 || len(notes) != 0 || summarizeLong(got.events).tools != 1 || got.budget.Used() != 0 {
					t.Errorf("%s：暂停 %d，上游 %d 次，WARN %q，事件 %s", label, got.clock.pauses.Load(), len(got.calls), notes, autoEventDigest(got.events))
				}
			}
		}
	}
}

// TestAutoToolContinuationStopPending 见 docs/auto-tools.md 5.5（交出过任何事件就不再重新生成）：long- 请求带停止序列，第一轮“思考 + 正文 Obs（是停止序列
// Observation: 的开头，被匹配器暂存、还没经过观察器）+ 10 + call:google_search”。暂存的正文在本轮结束事件发出时一定交给客户端，所以按已交出算：钩子
// 不保留信号，与 off 相同（客户端事件、中断记录、日志与续写进度），只多 L4（客户端已收到内容…）与 want_search，上游只发 1 次。不包裹的 full- 同样
// （暂存的正文放进扣住缓冲即算交出），流式与非流式各一
func TestAutoToolContinuationStopPending(t *testing.T) {
	rounds := []parityRound{autoRound(pThought("想"), pText("Obs"), autoSearchFinish), autoAnswer("第二次", "答"), autoAnswer("第三次", "答")}
	for name, request := range map[string]GenerateRequest{"long-": autoLongRequest("最新新闻"), "不包裹的 full-": autoFullRequest("最新新闻", false)} {
		for _, stream := range []bool{false, true} {
			label := fmt.Sprintf("%s/流式=%v", name, stream)
			request.Stream = stream
			request.Config.StopSequences = []string{"Observation:"}
			got, off, gotProgress, offProgress := autoRunPair(t, request, autoFallbackSetup{}, autoFallbackSetup{}, rounds...)
			autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
			infos, notes := autoAutoLines(got)
			if len(got.calls) != len(off.calls) || len(notes) != 0 || !strings.Contains(got.record.requestFlags(), "want_search") ||
				strings.Contains(got.record.requestFlags(), "regen_") || !slices.ContainsFunc(infos, func(line string) bool {
				return strings.HasPrefix(line, "自动打开内置工具 | 模型去调 google_search，但"+autoReasonDelivered)
			}) {
				t.Errorf("%s：暂存的正文按已交出算，不应兜底：上游 %d/%d 次，INFO %q，WARN %q，标志 %s", label, len(got.calls), len(off.calls), infos, notes,
					got.record.requestFlags())
			}
			if summary := summarizeLong(got.events); !strings.HasPrefix(summary.text, "Obs") || strings.Contains(summary.reasoning, "第二次") {
				t.Errorf("%s：事件 %s", label, autoEventDigest(got.events))
			}
		}
	}
	// 流式、提示不命中 4.8（思考不扣、直接放行）：交出的除了思考还有暂存的正文（随后一定交给客户端），L4 的原因同样是“客户端已收到内容…”，
	// 不是“流式请求没有查资料类字眼，思考未扣住”（与不带停止序列的 long-、普通请求一致，5.3）
	for name, request := range map[string]GenerateRequest{"long-": autoLongRequest("你好"), "普通": autoToolRequest("auto-test", "你好")} {
		for _, stops := range [][]string{{"Observation:"}, nil} {
			label := fmt.Sprintf("%s/停止序列=%v", name, stops)
			request.Stream = true
			request.Config.StopSequences = stops
			got, off, gotProgress, offProgress := autoRunPair(t, request, autoFallbackSetup{}, autoFallbackSetup{}, rounds...)
			autoAssertLongSameAsOff(t, label, got, off, gotProgress, offProgress)
			infos, notes := autoAutoLines(got)
			if len(notes) != 0 || !strings.Contains(got.record.requestFlags(), "want_search") || strings.Contains(got.record.requestFlags(), "regen_") ||
				!slices.ContainsFunc(infos, func(line string) bool {
					return strings.HasPrefix(line, "自动打开内置工具 | 模型去调 google_search，但"+autoReasonDelivered)
				}) || slices.ContainsFunc(infos, func(line string) bool { return strings.Contains(line, autoReasonNoHint) }) {
				t.Errorf("%s：上游 %d 次，INFO %q，WARN %q，标志 %s", label, len(got.calls), infos, notes, got.record.requestFlags())
			}
			if summary := summarizeLong(got.events); !strings.HasPrefix(summary.reasoning, "想") || !strings.HasPrefix(summary.text, "Obs") {
				t.Errorf("%s：事件 %s", label, autoEventDigest(got.events))
			}
		}
	}
}

// TestAutoToolContinuationVerdictCheck 见 docs/auto-tools.md 10.F10（5.5 判定后核对，按构造不会发生）：用测试钩子让判定在第一轮的钩子已保留信号时返回
// 体面结束：扣住的思考先于结束事件放出，占用的重新生成次数已退还，写 L4（原因“续写循环没有交回第一轮”）、补 want_search，上游只发 1 次
func TestAutoToolContinuationVerdictCheck(t *testing.T) {
	autoVerdictHook = func(round int, verdict roundVerdict) roundVerdict {
		if round == 0 && verdict.action == actionEnd {
			return roundVerdict{action: actionGraceful, trigger: "malformed", label: "测试", reason: "malformed_function_call"}
		}
		return verdict
	}
	t.Cleanup(func() { autoVerdictHook = nil })
	result := autoFallbackRun(t, autoLongRequest("最新新闻"), autoFallbackSetup{}, autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出"))
	kinds := rescueKinds(result.events)
	reasoning, finish := slices.Index(kinds, EventReasoning), slices.Index(kinds, EventFinish)
	if len(result.calls) != 1 || reasoning < 0 || finish < 0 || reasoning > finish || result.budget.Used() != 0 {
		t.Fatalf("上游 %d 次，事件 %v，重新生成 %d 次", len(result.calls), kinds, result.budget.Used())
	}
	infos, notes := autoAutoLines(result)
	if len(notes) != 0 || !slices.Contains(infos, "自动打开内置工具 | 模型去调 google_search，但续写循环没有交回第一轮，按原有规则处理 | "+
		"迹象=结束原因 malformed_function_call，结束说明里的调用 google_search") || result.record.requestFlags() != "no_tools,want_search" {
		t.Fatalf("INFO %q，WARN %q，标志 %s", infos, notes, result.record.requestFlags())
	}
}

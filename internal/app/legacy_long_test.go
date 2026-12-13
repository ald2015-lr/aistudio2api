package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 抗截断关闭（ANTI_TRUNCATION_ENABLED=false）时 long- 在生成服务这一侧与第 2 步之前逐字节相同的对照测试（docs/anti-truncation.md 3.2.3、第 5 节
// 第 8 步）：下面的 TestLegacy* 是第 2 步之前（第 1 步提交 27251b9）的 long_output_test.go、long_output_round_test.go 里的 long- 测试原样搬来
// （只把请求换成抗截断关闭的 long- 请求、经 Build 的说明换成那时的写法、续写进度接收方按抗截断关闭的请求建），断言的正文、进度行、账号状态
// 与期限都是那时的

// legacyAppOptions 为抗截断关闭时生成服务填写的抗截断参数（prepareAntiTruncation 在 ANTI_TRUNCATION_ENABLED=false 时的结果）
func legacyAppOptions() *aistudio.AntiTruncationOptions {
	options := antiTruncationSettings{enabled: false, maxRounds: aistudio.AntiTruncationDefaultRounds, wrap: true}.options()
	return &options
}

// runLegacyChannelRequest 与 runLongChannelRequest 相同，请求按抗截断关闭的 long- 请求发送
func runLegacyChannelRequest(t *testing.T, service *trackedService, recorder *channelRecorder, id string) []string {
	t.Helper()
	request := aistudio.GenerateRequest{
		ID: id, Model: streamTestModel, LongOutput: true, LongOutputDefaultTokens: 300, AntiTruncation: legacyAppOptions(),
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	before := len(recorder.called())
	requestCtx, requestCancel := context.WithTimeout(service.lifecycle, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	go service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, time.Now(), request, "", events, newGenerationDiagnostics(request, "未发送"))
	for event := range events {
		if event.Kind == aistudio.EventError {
			t.Fatalf("请求失败: %v", event.Err)
		}
	}
	return recorder.called()[before:]
}

// TestLegacyLongOutputRuntimeRounds 为第 2 步之前（27251b9 的 long_output_test.go）的 TestLongOutputRuntimeRounds 原样搬来、按抗截断关闭的 long- 请求跑：模拟续写跑完两轮：同一账号、每轮计入每分钟上限（第二轮等窗口释放）；两轮之间等窗口（比首事件后空闲期限长）
// 不触发空闲期限，下一轮准备与等响应头（比首事件超时长）不触发首事件超时；开始新一轮时总时长上限重新计算（整段比总时长上限长仍完整结束）；
// 客户端收到一条连续的流，用量与结束事件各一次，每轮一行进度，请求只登记一次完成。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：300ms 的首事件前期限与 800ms 的总时长上限从建好 gc 起算，第一轮在 0 时
// 发出并收到首个事件，第二轮等 700ms 的每分钟窗口释放、再等上游的 200ms，整段正好 900ms。原先按墙钟计，建好 gc 之后、第一轮收到首个事件
// 之前一次 350ms 的调度、GC 或写盘停顿就让 300ms 的首事件前期限先到期（本服务首事件前期限 300ms 到期，state=failed）；
// 用时由不少于 850ms 收紧为正好 900ms
func TestLegacyLongOutputRuntimeRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{
			streams: []string{
				longFrames("第一轮的正文。", 2, [3]int64{20, 100, 120}),
				longFrames("第二轮接着写完。", 1, [3]int64{150, 30, 180}),
			},
			delays: map[int]time.Duration{1: 200 * time.Millisecond},
		}
		service, pool := longRuntimeService(t, upstream, 150*time.Millisecond)
		upstream.pool = pool
		const window = 700 * time.Millisecond
		pool.SetRateWindowForTest(window)
		pool.SetAccountRateLimit(1)
		states := watchRequestStates(t, service)
		// 首事件前期限与首事件后空闲期限 300ms，总时长上限 800ms：整段正好 900ms（第二轮等窗口 700ms、上游 200ms）
		gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, 800*time.Millisecond)
		request := deadlineRequest("req-long-runtime")
		request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 300, legacyAppOptions()
		result := runDeadlineRequest(t, service, states, request, gc)
		if result.err != nil || result.state != "completed" {
			t.Fatalf("err=%v state=%s，期望两轮完整结束", result.err, result.state)
		}
		if elapsed := result.endedAt.Sub(result.startedAt); elapsed != window+200*time.Millisecond {
			t.Fatalf("用时 %s（假时钟），期望正好 %s：第二轮等窗口释放、再等上游，整段长于总时长上限 800ms", elapsed, window+200*time.Millisecond)
		}
		text, usages, finishes := "", 0, 0
		var usage *aistudio.Usage
		for _, event := range result.events {
			switch event.Kind {
			case aistudio.EventText:
				text += event.Text
			case aistudio.EventUsage:
				usages++
				usage = event.Usage
			case aistudio.EventFinish:
				finishes++
			}
		}
		if text != "第一轮的正文。第二轮接着写完。" || usages != 1 || finishes != 1 || usage.InputTokens != 20 || usage.OutputTokens != 130 {
			t.Fatalf("正文=%q 用量=%d 次 %+v 结束=%d 次，期望一条连续的流、合并用量各一次", text, usages, usage, finishes)
		}
		accounts := upstream.accounts()
		if len(accounts) != 2 || accounts[0] != accounts[1] {
			t.Fatalf("各轮账号 = %v，期望同一账号", accounts)
		}
		if !progressLogged(service, "自动续写第 2 轮等待账号每分钟窗口") {
			t.Fatalf("第二轮应等账号每分钟窗口: %v", serviceLogMessages(service.requests))
		}
		// 后续轮次的准备 WAA proof、等响应头只算上游有进展，不再逐阶段写（第一轮照常各写一行）
		for _, line := range []string{
			"自动续写 | 第 1 轮结束 | 方式=模拟续写 | 本轮结束原因=max_tokens | 本轮输入=20 | 本轮输出=100 | 累计输出=100 | 总上限=300 | 下一步=第 2 轮（补用户消息）",
			"自动续写 | 第 2 轮结束 | 方式=模拟续写 | 本轮结束原因=stop | 本轮输入=150 | 本轮输出=30 | 累计输出=130 | 总上限=300 | 下一步=结束（上游结束）",
			"收到上游首个事件", "WAA proof 完成", "上游已返回响应头",
		} {
			if count := progressCount(service, line); count != 1 {
				t.Fatalf("进度 %q 写了 %d 次，期望 1 次: %v", line, count, serviceLogMessages(service.requests))
			}
		}
		if progressLogged(service, "本服务期限截断") || progressLogged(service, "上游首事件超时") || progressLogged(service, "被本服务结束") {
			t.Fatalf("两轮之间不应触发期限: %v", serviceLogMessages(service.requests))
		}
		// 租约在整段输出期间标记为服务 long- 请求（排空超时与后台关闭按续写的绝对总时长上限），释放后清除
		if active := upstream.longOutputActive(); len(active) != 2 || !active[0] || !active[1] || pool.LongOutputActive(accounts[0]) {
			t.Fatalf("各轮发送时的续写租约标记 = %v，结束后 = %v，期望进行中为真、结束后为假", active, pool.LongOutputActive(accounts[0]))
		}
		assertLeasesReleased(t, pool)
	})
}

// TestLegacyLongOutputRuntimeRoundFailure 为第 2 步之前（27251b9 的 long_output_test.go）的 TestLongOutputRuntimeRoundFailure 原样搬来、按抗截断关闭的 long- 请求跑：续写的第二轮发送遇到额度 429（该模型 2 小时的额度冷却）：请求按 max_tokens 正常结束，
// 第一轮的正文与用量完整交给客户端（不是错误）；账号照流内错误的规则写回冷却，这次结束不算模型资格验证成功（否则冷却被清掉）；
// 请求日志写一行原因，用量账本与请求结果各一次
func TestLegacyLongOutputRuntimeRoundFailure(t *testing.T) {
	upstream := &longRuntimeUpstream{
		streams: []string{longFrames("第一轮的正文。", 2, [3]int64{20, 100, 120})},
		errs: map[int]error{1: &aistudio.RPCError{
			Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota", RetryDelay: 2 * time.Hour,
		}},
	}
	service, pool := longRuntimeService(t, upstream, 0)
	states := watchRequestStates(t, service)
	gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
	request := deadlineRequest("req-long-failure")
	request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 300, legacyAppOptions()
	result := runDeadlineRequest(t, service, states, request, gc)
	if result.err != nil || result.errEvents != 0 || result.state != "completed" {
		t.Fatalf("err=%v 错误事件=%d state=%s，期望按 max_tokens 正常结束", result.err, result.errEvents, result.state)
	}
	text, finish := "", ""
	usages := 0
	for _, event := range result.events {
		switch event.Kind {
		case aistudio.EventText:
			text += event.Text
		case aistudio.EventUsage:
			usages++
			if event.Usage.OutputTokens != 100 {
				t.Fatalf("用量 = %+v，期望第一轮的用量", event.Usage)
			}
		case aistudio.EventFinish:
			finish = event.FinishReason
		}
	}
	if text != "第一轮的正文。" || usages != 1 || finish != "max_tokens" {
		t.Fatalf("正文=%q 用量=%d 次 结束=%q", text, usages, finish)
	}
	accounts := upstream.accounts()
	if len(accounts) != 2 || accounts[0] != accounts[1] {
		t.Fatalf("各轮账号 = %v，期望同一账号、不换号重试", accounts)
	}
	if !progressLoggedAll(service, "自动续写 | 续写第 2 轮发送失败，按 max_tokens 结束（已输出的内容完整返回）", "方式=模拟续写") {
		t.Fatalf("应写一行续写失败的原因: %v", serviceLogMessages(service.requests))
	}
	pool.WaitBackground()
	if !pool.AccountCoolingDown(accounts[0], testRuntimeModel) || pool.AccountCoolingDown(accounts[0], "") {
		t.Fatal("续写轮的额度 429 应照流内错误写回该模型的冷却，且结束后不被模型资格验证清掉")
	}
	if pool.LongOutputActive(accounts[0]) {
		t.Fatal("请求结束后不应还有续写租约")
	}
}

// TestLegacyLongOutputRuntimeRoundClientError 为第 2 步之前（27251b9 的 long_output_test.go）的 TestLongOutputRuntimeRoundClientError 原样搬来、按抗截断关闭的 long- 请求跑：续写第二轮发送时或流内（流尾状态）收到带 google.rpc.BadRequest details 的上游 400：请求照样按
// max_tokens 正常结束（已输出的内容完整返回），并照流内错误的规则在执行账号名下记一行“上游返回 4xx”证据（details 原文不丢），
// 末尾带“自动续写第 2 轮”，只记一行（不再另记“已输出内容后”）
func TestLegacyLongOutputRuntimeRoundClientError(t *testing.T) {
	const badRequest = `[3,"Request contains an invalid argument.",[["type.googleapis.com/google.rpc.BadRequest",[[["contents[1]","bad"]]]]]]`
	const want = `上游返回 4xx | 方法=GenerateContent | HTTP=400 | 协议错误码=3 | 文案=Request contains an invalid argument. | ` +
		`详情类型=google.rpc.BadRequest | 详情=[["type.googleapis.com/google.rpc.BadRequest",[[["contents[1]","bad"]]]]] | 自动续写第 2 轮`
	first := longFrames("第一轮的正文。", 2, [3]int64{20, 100, 120})
	for _, test := range []struct {
		name     string
		upstream *longRuntimeUpstream
		text     string
	}{
		{name: "发送时", text: "第一轮的正文。", upstream: &longRuntimeUpstream{
			streams: []string{first},
			errs:    map[int]error{1: aistudio.DecodeRPCError("GenerateContent", http.StatusBadRequest, []byte(badRequest))},
		}},
		{name: "流内", text: "第一轮的正文。第二轮的一部分", upstream: &longRuntimeUpstream{
			streams: []string{first, `[[[[[[[[null,"第二轮的一部分"]],"model"]]]]],` + badRequest + `]`},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, _ := longRuntimeService(t, test.upstream, 0)
			states := watchRequestStates(t, service)
			gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
			request := deadlineRequest("req-long-client-error")
			request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 300, legacyAppOptions()
			result := runDeadlineRequest(t, service, states, request, gc)
			if result.err != nil || result.errEvents != 0 || result.state != "completed" {
				t.Fatalf("err=%v 错误事件=%d state=%s，期望按 max_tokens 正常结束", result.err, result.errEvents, result.state)
			}
			text, finish := "", ""
			for _, event := range result.events {
				switch event.Kind {
				case aistudio.EventText:
					text += event.Text
				case aistudio.EventFinish:
					finish = event.FinishReason
				}
			}
			accounts := test.upstream.accounts()
			if text != test.text || finish != "max_tokens" || len(accounts) != 2 || accounts[0] != accounts[1] {
				t.Fatalf("正文=%q 结束=%q 各轮账号=%v，期望 %q、max_tokens、同一账号两轮", text, finish, accounts, test.text)
			}
			service.requests.mu.Lock()
			var evidence []string
			for _, entry := range service.requests.logs {
				if entry.Event == "request.progress" && strings.HasPrefix(entry.Message, "上游返回 4xx") {
					evidence = append(evidence, entry.Source+" "+entry.Level+" "+entry.Message)
				}
			}
			service.requests.mu.Unlock()
			if len(evidence) != 1 || evidence[0] != accounts[0]+" WARN "+want {
				t.Fatalf("证据行 = %q\n期望 %q", evidence, accounts[0]+" WARN "+want)
			}
			if !progressLoggedAll(service, "自动续写 | 续写第 2 轮", "按 max_tokens 结束（已输出的内容完整返回）") {
				t.Fatalf("应写一行续写失败的原因: %v", serviceLogMessages(service.requests))
			}
		})
	}
}

// TestLegacyLongOutputRuntimeSkipped 为第 2 步之前（27251b9 的 long_output_test.go）的 TestLongOutputRuntimeSkipped 原样搬来、按抗截断关闭的 long- 请求跑：long- 请求按模型目录不续写时（客户端给出的上限不超过单轮上限）写一行原因，一个请求最多一次
func TestLegacyLongOutputRuntimeSkipped(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: []string{longFrames("一轮就够。", 2, [3]int64{20, 80, 100})}}
	service, _ := longRuntimeService(t, upstream, 0)
	states := watchRequestStates(t, service)
	gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
	request := deadlineRequest("req-long-skipped")
	limit := int64(80)
	request.Config.MaxOutputTokens = &limit
	request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 300, legacyAppOptions()
	result := runDeadlineRequest(t, service, states, request, gc)
	if result.err != nil || result.state != "completed" || len(upstream.accounts()) != 1 {
		t.Fatalf("err=%v state=%s 调用=%v", result.err, result.state, upstream.accounts())
	}
	if count := progressCount(service, "模型名带 long- 前缀，本次不自动续写：总上限 80 不超过模型单轮上限 100，按普通请求处理"); count != 1 {
		t.Fatalf("不续写的原因写了 %d 次，期望 1 次: %v", count, serviceLogMessages(service.requests))
	}
}

// TestLegacyLongOutputRuntimeRoundDeadlines 为第 2 步之前（27251b9 的 long_output_round_test.go）的 TestLongOutputRuntimeRoundDeadlines 原样搬来、按抗截断关闭的 long- 请求跑：第二轮起本服务的期限到期只结束这一轮，续写体面结束：请求按 max_tokens 正常完成（不是错误、
// 状态 completed），已输出的内容（含第二轮已收到、扣住待比对接缝的正文）完整返回、用量一次，写一行原因，不写“本服务期限截断”。
// 依次为：第二轮发送后迟迟没有响应头（超过首事件后空闲期限，也验证开始发送时恢复了两轮之间暂停的空闲计时）、第二轮写出一段后停住、
// 第二轮上游一直有字节却没有新的事件直到这一轮的总时长上限。每个子测试在自己的 synctest 气泡里按假时钟走：第一轮在建立请求上下文的
// 同一假时刻写完，用时正好是第二轮被结束的期限（300ms、300ms、900ms）。原先按墙钟计，300ms 的首事件前期限从建立请求上下文时算起，
// 测试协程在建立上下文与开始请求之间被挂起（调度、GC）超过 300ms 时整个请求按首事件前期限失败，不是只结束第二轮，CI 上会偶发失败
func TestLegacyLongOutputRuntimeRoundDeadlines(t *testing.T) {
	first := longFrames("第一轮的正文。", 2, [3]int64{20, 100, 120})
	for _, test := range []struct {
		name        string
		delays      map[int]time.Duration
		bodies      map[int]func() io.ReadCloser
		idle, total time.Duration
		text        string
		reason      string
		elapsed     time.Duration
		// record 为这一轮输出中被结束、写一行中断记录
		record bool
	}{
		{
			name: "发送后没有响应头", delays: map[int]time.Duration{1: 3 * time.Second}, idle: 300 * time.Millisecond, total: 10 * time.Second,
			text: "第一轮的正文。", reason: "续写第 2 轮被本服务结束（本服务首事件后空闲期限 300ms 到期），按 max_tokens 结束（已输出的内容完整返回）",
			elapsed: 300 * time.Millisecond,
		},
		{
			name: "写出一段后停住", bodies: map[int]func() io.ReadCloser{1: stallingBody(`[[` + longTextOnlyFrame("第二轮写出的一段") + `,`)},
			idle: 300 * time.Millisecond, total: 10 * time.Second,
			text: "第一轮的正文。第二轮写出的一段", reason: "续写第 2 轮被本服务结束（本服务首事件后空闲期限 300ms 到期）",
			elapsed: 300 * time.Millisecond, record: true,
		},
		{
			name: "这一轮的总时长上限", bodies: map[int]func() io.ReadCloser{1: tricklingBody(`[[`+longTextOnlyFrame("第二轮写出的一段")+`,`, 50*time.Millisecond)},
			idle: 300 * time.Millisecond, total: 900 * time.Millisecond,
			text: "第一轮的正文。第二轮写出的一段", reason: "续写第 2 轮被本服务结束（本服务总时长上限 900ms 到期）",
			elapsed: 900 * time.Millisecond, record: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: []string{first}, delays: test.delays, bodies: test.bodies}
				service, pool := longRuntimeService(t, upstream, 0)
				states := watchRequestStates(t, service)
				gc := newGenerateContext(service.lifecycle, time.Now(), test.idle, test.total)
				request := deadlineRequest("req-long-deadline")
				request.LongOutput, request.LongOutputDefaultTokens, request.AntiTruncation = true, 300, legacyAppOptions()
				result := runDeadlineRequest(t, service, states, request, gc)
				if result.err != nil || result.errEvents != 0 || result.state != "completed" {
					t.Fatalf("err=%v 错误事件=%d state=%s，期望第二轮被结束后按 max_tokens 正常完成: %v",
						result.err, result.errEvents, result.state, serviceLogMessages(service.requests))
				}
				outcome := summarizeLongRound(result)
				if outcome.text != test.text || outcome.finish != "max_tokens" || outcome.usages != 1 || outcome.outputs < 100 {
					t.Fatalf("结果 = %+v，期望正文 %q、按 max_tokens 结束、合并用量一次", outcome, test.text)
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != test.elapsed {
					t.Fatalf("用时 %s，期望期限到期就结束这一轮（假时钟下正好 %s）", elapsed, test.elapsed)
				}
				if count := progressCount(service, test.reason); count != 1 {
					t.Fatalf("原因 %q 写了 %d 次，期望 1 次: %v", test.reason, count, serviceLogMessages(service.requests))
				}
				if progressLogged(service, "本服务期限截断") {
					t.Fatalf("第二轮被结束不应按整个请求的期限截断: %v", serviceLogMessages(service.requests))
				}
				// 中断记录照第 2 步之前：本服务的期限结束输出中的这一轮一律按“本服务期限到期”（deadline）记，不细分成“本服务首事件后空闲期限到期”
				// （idle，抗截断的写法；plainRoundInterrupt 把 RoundDeadlineError 换成同样文字的普通错误）。发送时就被结束的这一轮没有中断记录
				records := 0
				if test.record {
					records = 1
				}
				if count := progressCount(service, "中断记录 | 第 2 次 | 阶段=延长轮 | 原因=本服务期限到期 | 已交出=是 |"); count != records ||
					progressCount(service, "中断记录 |") != records || progressLogged(service, "原因=本服务首事件后空闲期限到期") {
					t.Fatalf("中断记录应按“本服务期限到期”记 %d 次（得到 %d 次）: %v", records, count, serviceLogMessages(service.requests))
				}
				if accounts := upstream.accounts(); len(accounts) != 2 || accounts[0] != accounts[1] {
					t.Fatalf("各轮账号 = %v，期望同一账号、不换号", accounts)
				}
				assertLeasesReleased(t, pool)
			})
		})
	}
}

// TestLegacyLongOutputObserverDeadlines 为第 2 步之前（27251b9 的 long_output_round_test.go）的 TestLongOutputObserverDeadlines 原样搬来、按抗截断关闭的 long- 请求跑：续写进度接收方：决定发下一轮时从此刻重新计算总时长上限并登记这一轮的结束函数（首事件后空闲期限到期时
// 只结束这一轮一次），离绝对总时长上限不到一个首事件后空闲期限时立即结束这一轮（不再发下一轮）；这一轮结束后清除登记。
// 在 synctest 气泡里按假时钟走：建立请求上下文、切到首事件后与调用接收方之间测试协程不阻塞，假时钟不前进。原先按墙钟计，建立上下文与
// 切到首事件后之间被挂起（调度、GC）约 1s 以上时 1s 的首事件前期限到期、切到首事件后失败；第二次建立上下文之后、接收方决定发下一轮
// 之前被挂起超过 300ms 的绝对总时长上限时，重设的总时长计时器立即到期，它的结束原因（总时长上限到期）可能先于接收方的“不到一个空闲期限”
// 送达，CI 上会偶发失败
func TestLegacyLongOutputObserverDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
		run := func(longLimit time.Duration) (*generateContext, func(aistudio.ContinuationProgress), chan error) {
			t.Helper()
			gc := newGenerateContext(service.lifecycle, time.Now(), time.Second, 2*time.Second)
			t.Cleanup(gc.cancel)
			if !gc.beginStreaming() {
				t.Fatal("切到首事件后失败")
			}
			if longLimit > 0 {
				gc.mu.Lock()
				gc.longLimit = longLimit
				gc.mu.Unlock()
			}
			observer := service.continuationObserver(continuationAttempt{legacy: true,
				requestID: "req-observer", accountLabel: "alice@example.com", phase: gc, activity: &upstreamActivity{},
			})
			return gc, observer, make(chan error, 4)
		}
		gc, observer, interrupted := run(0)
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true, Interrupt: func(err error) { interrupted <- err }})
		select {
		case err := <-interrupted:
			t.Fatalf("离绝对总时长上限还远时不应结束这一轮: %v", err)
		default:
		}
		reason := errors.New("空闲期限到期")
		if !gc.interruptLongRound(reason) || <-interrupted != reason {
			t.Fatal("登记后空闲期限到期应只结束这一轮")
		}
		if gc.interruptLongRound(reason) {
			t.Fatal("这一轮已经结束过一次，再到期应按原规则结束整个请求")
		}
		// 下一轮重新登记：又可以只结束这一轮一次
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 2, Next: true, Interrupt: func(err error) { interrupted <- err }})
		if !gc.interruptLongRound(reason) || <-interrupted != reason {
			t.Fatal("新的一轮登记后空闲期限到期应只结束这一轮")
		}
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 3, Next: true, Interrupt: func(err error) { interrupted <- err }})
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 4, Next: false, Stop: "上游结束"})
		if gc.interruptLongRound(reason) || gc.Err() != nil {
			t.Fatalf("不再续写后应清除登记，err=%v", gc.Err())
		}
		select {
		case err := <-interrupted:
			t.Fatalf("不应结束已经结束的一轮: %v", err)
		default:
		}

		_, observer, interrupted = run(300 * time.Millisecond)
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true, Interrupt: func(err error) { interrupted <- err }})
		select {
		case err := <-interrupted:
			if !strings.Contains(err.Error(), "离续写的绝对总时长上限 300ms 不到 1s，不再续写") {
				t.Fatalf("结束原因 = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("离绝对总时长上限不到一个空闲期限时应立即结束这一轮")
		}
	})
}

// TestLegacyLongOutputSelectsPlaygroundAcrossAccounts 为第 2 步之前（27251b9 的 long_output_round_test.go）的 TestLongOutputSelectsPlaygroundAcrossAccounts 原样搬来、按抗截断关闭的 long- 请求跑：long- 请求先在所有账号的 Playground 里选号：某个账号的 Playground 冷却、它的 Build 可用时
// 取另一个账号的 Playground（轮询多次都不落到冷却账号的 Build）；所有账号的 Playground 都不可用时才退回 Build（按普通请求处理，写一行说明）
func TestLegacyLongOutputSelectsPlaygroundAcrossAccounts(t *testing.T) {
	const accountA, accountB = "long-a@example.com", "long-b@example.com"
	service, pool, recorder := longChannelService(t, accountA, accountB)
	cool := func(accountID string) {
		t.Helper()
		// 检查时间晚于预先写入的模型资格（一小时后），冷却才会写入；只冷却 Playground（作用域为模型本身），Build 仍可用
		checkedAt := time.Now().Add(90 * time.Minute)
		write, err := pool.TryMarkCooldownIfGeneration(accountID, streamTestModel, pool.ModelAccessGeneration(accountID), checkedAt, checkedAt.Add(2*time.Hour), "测试冷却")
		if err != nil || write != aistudio.CooldownWritten {
			t.Fatalf("写入冷却: %v %v", write, err)
		}
		if !service.pool.AccountChannelAvailable(accountID, aistudio.AccountSelection{ModelID: streamTestModel, Method: "generateContent", BuildOnly: true}) {
			t.Fatal("测试要求该账号的 Build 仍可用")
		}
	}
	cool(accountA)
	for index := range 4 {
		if calls := runLegacyChannelRequest(t, service, recorder, "req-long-select"); !slices.Equal(calls, []string{accountB + "/playground"}) {
			t.Fatalf("第 %d 次尝试 = %v，期望取另一个账号的 Playground", index+1, calls)
		}
	}
	if progressLogged(service, legacyLongBuildNote) {
		t.Fatal("取到 Playground 时不应写经 Build 发送的说明")
	}
	cool(accountB)
	calls := runLegacyChannelRequest(t, service, recorder, "req-long-fallback")
	if len(calls) != 1 || !strings.HasSuffix(calls[0], "/build") || !progressLogged(service, legacyLongBuildNote) {
		t.Fatalf("尝试 = %v，期望所有 Playground 都冷却时退回 Build 并写一行说明", calls)
	}
}

// TestLegacyLongOutputNotUsedAsBuildProbe 为第 2 步之前（27251b9 的 long_output_round_test.go）的 TestLongOutputNotUsedAsBuildProbe 原样搬来、按抗截断关闭的 long- 请求跑：Build 生成暂停期间，到了试探时间且超过 buildProbeRelax 仍没有别的请求可试时，long- 请求也不拿来
// 做 Build 试探（Build 上不续写），照常走 Playground；同样时刻的普通请求才拿来试探
func TestLegacyLongOutputNotUsedAsBuildProbe(t *testing.T) {
	upstream := &buildOffUpstream{}
	accounts := []string{buildOffA, buildOffB, buildOffC}
	service, pool, now := buildOffService(t, upstream, []aistudio.Channel{aistudio.ChannelBuild, aistudio.ChannelPlayground}, accounts, accounts)
	pauseBuildGlobally(t, service, accounts...)
	*now = now.Add(buildPauseInterval + time.Minute + buildProbeRelax)
	upstream.recovered.Store(true)
	request := aistudio.GenerateRequest{
		ID: "req-long-probe", Model: buildOffShared, LongOutput: true, LongOutputDefaultTokens: 300, AntiTruncation: legacyAppOptions(),
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(service.lifecycle, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	go service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, time.Now(), request, "", events, newGenerationDiagnostics(request, "未发送"))
	for range events {
	}
	if calls := upstream.called(); len(calls) != 1 || !strings.HasSuffix(calls[0], "/playground") || !pool.BuildGenerationPaused() {
		t.Fatalf("long- 请求的尝试 = %v，期望不拿来做 Build 试探", calls)
	}
	if _, err, calls, _ := runBuildOffRequest(t, service, upstream, buildOffShared, false, "req-plain-probe"); err != nil ||
		len(calls) != 1 || !strings.HasSuffix(calls[0], "/build") {
		t.Fatalf("普通请求的尝试 = %v err = %v，期望拿来试探（确认测试条件成立）", calls, err)
	}
}

// TestLegacyContinuationObserverMergedRules 为第 2 步之前（27251b9 的 long_output_round_test.go）的 TestContinuationObserverMergedRules 原样搬来、按抗截断关闭的 long- 请求跑：续写进度接收方与批次 B 的共用规则：等待号池准入的进度行写出与重新生成不准入时相同写法的原因
// （每分钟名额、出口令牌或冷却截止，见 aistudio/resend_admission.go）；决定发下一轮时置上“已进入续写后续轮次”的标记，之后的请求阶段
// 不再写阶段日志、不启动首事件计时（续写各轮不重新起算首事件计时）。在 synctest 气泡里按假时钟走：建立请求上下文与切到首事件后之间
// 测试协程不阻塞，假时钟不前进，1s 的首事件前期限一定还没到。原先按墙钟计，两者之间被挂起（调度、GC）约 1s 以上时首事件前期限到期、
// 切到首事件后失败，CI 上会偶发失败
func TestLegacyContinuationObserverMergedRules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
		gc := newGenerateContext(service.lifecycle, time.Now(), time.Second, 2*time.Second)
		t.Cleanup(gc.cancel)
		if !gc.beginStreaming() {
			t.Fatal("切到首事件后失败")
		}
		rounds := &atomic.Bool{}
		observer := service.continuationObserver(continuationAttempt{legacy: true,
			requestID: "req-merged", accountLabel: "alice@example.com", phase: gc, activity: &upstreamActivity{}, rounds: rounds,
		})
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Mode: aistudio.ContinuationSimulated, Round: 1, Next: true, Interrupt: func(error) {}})
		if !rounds.Load() {
			t.Fatal("决定发下一轮时应置上已进入续写后续轮次的标记")
		}
		detail := "每分钟名额 3/3（已发出 3、预占 0，ACCOUNT_RPM_LIMIT）"
		observer(aistudio.ContinuationProgress{
			Stage: aistudio.ContinuationWaiting, Mode: aistudio.ContinuationSimulated, Round: 2, Wait: 12 * time.Second,
			WaitReason: aistudio.ContinuationWaitRate, WaitDetail: detail,
		})
		if !progressLogged(service, "自动续写第 2 轮等待账号每分钟窗口 | 方式=模拟续写 | 原因="+detail+" | 等待=12s") {
			t.Fatal("等待进度行应写出与重新生成不准入时相同写法的原因")
		}
	})
}

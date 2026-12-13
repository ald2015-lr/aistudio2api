package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 2 步在生成服务这一侧的测试：第一轮也登记结束函数、期限按阶段传入（RoundDeadlineError，不比对文字）、最终结果的日志行、
// 完成帧 stop 之后流尾报错按正常完成（独立的日志与账本前缀）

// rescueRuntimeService 与 longRuntimeService 相同，但目录里的 testRuntimeModel 单轮上限为 8192（远大于救援的剩余额度护栏 1024）
func rescueRuntimeService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = []int{1}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	service.setLongOutput(true, 300)
	return service
}

// TestRecoveryResultMessage 抗截断最终结果的日志行（方案 3.17 第 6 条）：已救回、未救回按 max_tokens 返回、按配置返回错误、救援轮被拦截、
// 没发救援轮时的“不续写：<原因>”；只有延长轮时不写
func TestRecoveryResultMessage(t *testing.T) {
	failure := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusGatewayTimeout, Code: 4, Message: "deadline exceeded"}
	for _, test := range []struct {
		progress aistudio.ContinuationProgress
		level    string
		message  string
	}{
		{aistudio.ContinuationProgress{Result: "recovered", Round: 2, Rescues: 1, Triggers: []string{"流中断（流结束前没有完成帧）"}, Finish: "stop"},
			"INFO", "抗截断 | 已救回 | 轮数=2 | 原因=流中断（流结束前没有完成帧） | 最终结束原因=stop"},
		{aistudio.ContinuationProgress{Result: "partial", Round: 6, Rescues: 5, Triggers: []string{"流中断", "流中断"}, Stop: "救援轮数已用完（5）"},
			"WARN", "抗截断 | 未救回，按 max_tokens 返回已写内容 | 轮数=6 | 原因=流中断,流中断 | 停止原因=救援轮数已用完（5）"},
		{aistudio.ContinuationProgress{Result: "failed", Round: 2, Rescues: 1, Triggers: []string{"流中断"}, Stop: "流尾 HTTP 504", Err: failure},
			"WARN", "抗截断 | 未救回，按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error） | 轮数=2 | 原因=流中断 | 停止原因=流尾 HTTP 504 | 最后错误="},
		{aistudio.ContinuationProgress{Result: "blocked", Round: 2, Rescues: 1, Finish: "prohibited_content"},
			"WARN", "抗截断 | 救援轮被上游拦截，如实返回 | 结束原因=prohibited_content | 轮数=2"},
		{aistudio.ContinuationProgress{Result: "partial", Round: 1, Stop: "流尾 HTTP 504"}, "INFO", "抗截断 | 不续写：流尾 HTTP 504"},
		{aistudio.ContinuationProgress{Result: "extended", Round: 3}, "", ""},
	} {
		level, message := recoveryResultMessage(test.progress)
		if level != test.level || !strings.HasPrefix(message, test.message) || test.message == "" && message != "" {
			t.Fatalf("结果 %+v：日志 = %s %q，期望 %s %q", test.progress, level, message, test.level, test.message)
		}
	}
}

// TestGenerateContextFirstRound 第一轮也登记这一轮的结束函数：首事件后总时长上限到期只结束第一轮（阶段 total），首事件后空闲期限经
// interruptLongRound 只结束第一轮；首事件前扣住上游事件期间（还没交出任何事件）到期不调用第一轮的结束函数，按原规则结束整个请求；
// 第二轮起扣住期间到期按阶段（idle、total）结束这一轮；总时长上限已截到绝对总时长上限时阶段为 ceiling
func TestGenerateContextFirstRound(t *testing.T) {
	stageOf := func(t *testing.T, err error) aistudio.RoundDeadlineStage {
		t.Helper()
		var deadline *aistudio.RoundDeadlineError
		if !errors.As(err, &deadline) {
			t.Fatalf("结束原因 %v 不是 RoundDeadlineError", err)
		}
		return deadline.Stage
	}
	t.Run("首事件后总时长上限", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gc := newGenerateContext(context.Background(), time.Now(), time.Second, 2*time.Second)
			t.Cleanup(gc.cancel)
			if !gc.beginStreaming() {
				t.Fatal("切到首事件后失败")
			}
			interrupted := make(chan error, 2)
			gc.beginFirstRound(func(err error) { interrupted <- err })
			time.Sleep(2*time.Second + time.Millisecond)
			if err := <-interrupted; stageOf(t, err) != aistudio.RoundDeadlineTotal || gc.Err() != nil {
				t.Fatalf("总时长上限到期应只结束第一轮: stage=%v err=%v", stageOf(t, err), gc.Err())
			}
		})
	})
	t.Run("首事件后空闲期限", func(t *testing.T) {
		gc := newGenerateContext(context.Background(), time.Now(), time.Minute, time.Hour)
		t.Cleanup(gc.cancel)
		gc.beginStreaming()
		var got error
		gc.beginFirstRound(func(err error) { got = err })
		cause := &aistudio.RoundDeadlineError{Stage: aistudio.RoundDeadlineIdle, Reason: "本服务首事件后空闲期限 1m0s 到期"}
		if !gc.interruptLongRound(cause) || got != cause || gc.interruptLongRound(cause) {
			t.Fatalf("空闲期限到期应只结束第一轮一次: %v", got)
		}
		gc.endLongRound()
		if gc.interruptLongRound(cause) {
			t.Fatal("清除登记后不应再结束这一轮")
		}
	})
	t.Run("扣住期间第一轮", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gc := newGenerateContext(context.Background(), time.Now(), time.Second, time.Hour)
			t.Cleanup(gc.cancel)
			gc.holdUpstream(func(now, progress time.Time) time.Duration { return now.Sub(progress) })
			called := false
			gc.beginFirstRound(func(error) { called = true })
			time.Sleep(time.Second + time.Millisecond)
			if called || !errors.Is(gc.Err(), context.DeadlineExceeded) {
				t.Fatalf("扣住期间第一轮到期应按原规则结束整个请求: called=%v err=%v", called, gc.Err())
			}
		})
	})
	for _, test := range []struct {
		name  string
		total time.Duration
		wait  time.Duration
		stage aistudio.RoundDeadlineStage
	}{
		{name: "扣住期间第二轮空闲", total: time.Hour, wait: time.Second + time.Millisecond, stage: aistudio.RoundDeadlineIdle},
		{name: "扣住期间第二轮总时长", total: 2 * time.Second, wait: 2*time.Second + time.Millisecond, stage: aistudio.RoundDeadlineTotal},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gc := newGenerateContext(context.Background(), time.Now(), time.Second, test.total)
				t.Cleanup(gc.cancel)
				// 上游一直有字节（空闲计时不到期）时只按总时长到期；没有字节时按空闲到期
				quiet := func(now, progress time.Time) time.Duration { return now.Sub(progress) }
				if test.stage == aistudio.RoundDeadlineTotal {
					quiet = func(time.Time, time.Time) time.Duration { return 0 }
				}
				gc.holdUpstream(quiet)
				interrupted := make(chan error, 2)
				gc.beginLongRound(func(err error) { interrupted <- err })
				time.Sleep(test.wait)
				if err := <-interrupted; stageOf(t, err) != test.stage || gc.Err() != nil {
					t.Fatalf("阶段 = %v err=%v，期望 %v、只结束这一轮", stageOf(t, err), gc.Err(), test.stage)
				}
			})
		})
	}
	t.Run("绝对总时长上限", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gc := newGenerateContext(context.Background(), time.Now(), time.Second, 2*time.Second)
			t.Cleanup(gc.cancel)
			gc.mu.Lock()
			gc.longLimit = 3 * time.Second
			gc.mu.Unlock()
			gc.beginStreaming()
			time.Sleep(1500 * time.Millisecond)
			interrupted := make(chan error, 2)
			// 从此刻重新计算的 2 秒越过了 3 秒的绝对总时长上限：截到它，到期阶段为 ceiling
			gc.beginLongRound(func(err error) { interrupted <- err })
			time.Sleep(2 * time.Second)
			if err := <-interrupted; stageOf(t, err) != aistudio.RoundDeadlineCeiling {
				t.Fatalf("阶段 = %v，期望 ceiling", stageOf(t, err))
			}
		})
	})
}

// TestContinuationObserverClearsAndCeiling 续写进度接收方：第一轮登记的结束函数在空的最终结果（第一轮就结束、命中停止序列、交回错误等出口，
// aistudio 每个出口都报告一次）之后清除，之后的期限按原规则结束整个请求，空结果不写日志；决定发下一轮时离绝对总时长上限不到一个首事件后
// 空闲期限，按 ceiling 阶段结束下一轮（续写体面结束，不按 idle 再试一次救援）
func TestContinuationObserverClearsAndCeiling(t *testing.T) {
	service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
	gc := newGenerateContext(context.Background(), time.Now(), time.Minute, time.Hour)
	t.Cleanup(gc.cancel)
	gc.beginStreaming()
	observer := service.continuationObserver(continuationAttempt{
		requestID: "req-clear", accountLabel: "alice@example.com", phase: gc, activity: &upstreamActivity{},
	})
	observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationFirstRound, Round: 1, Interrupt: func(error) {}})
	before := len(serviceLogMessages(service.requests))
	observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationResult, Mode: aistudio.ContinuationSimulated, Finish: "stop_sequence"})
	if gc.interruptLongRound(&aistudio.RoundDeadlineError{Stage: aistudio.RoundDeadlineIdle}) {
		t.Fatal("空的最终结果之后应清除第一轮登记的结束函数")
	}
	if after := len(serviceLogMessages(service.requests)); after != before {
		t.Fatalf("空的最终结果不应写日志: %v", serviceLogMessages(service.requests))
	}
	// 绝对总时长上限只剩 30 秒，不到一个首事件后空闲期限（1 分钟）
	gc.mu.Lock()
	gc.longLimit = 30 * time.Second
	gc.mu.Unlock()
	var interrupted error
	observer(aistudio.ContinuationProgress{
		Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true, Interrupt: func(err error) { interrupted = err },
	})
	var deadline *aistudio.RoundDeadlineError
	if !errors.As(interrupted, &deadline) || deadline.Stage != aistudio.RoundDeadlineCeiling {
		t.Fatalf("离绝对总时长上限不到一个空闲期限：结束原因 = %v，期望 ceiling 阶段", interrupted)
	}
}

// TestContinuationObserverAntiTruncation 续写进度接收方：第一轮开始时登记结束函数；最终结果写一行日志并清除登记；按配置返回错误时失败进度
// 只写日志，不另写 4xx 证据、不处理账号状态
func TestContinuationObserverAntiTruncation(t *testing.T) {
	service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
	gc := newGenerateContext(context.Background(), time.Now(), time.Minute, time.Hour)
	t.Cleanup(gc.cancel)
	gc.beginStreaming()
	observer := service.continuationObserver(continuationAttempt{
		requestID: "req-anti", accountLabel: "alice@example.com", phase: gc, activity: &upstreamActivity{},
	})
	var interrupted error
	observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationFirstRound, Round: 1, Interrupt: func(err error) { interrupted = err }})
	cause := &aistudio.RoundDeadlineError{Stage: aistudio.RoundDeadlineIdle}
	if !gc.interruptLongRound(cause) || interrupted != cause {
		t.Fatal("第一轮开始时应登记结束函数")
	}
	observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationFirstRound, Round: 1, Interrupt: func(error) {}})
	observer(aistudio.ContinuationProgress{
		Stage: aistudio.ContinuationResult, Round: 2, Result: "recovered", Recovery: "recovered:idle", Rescues: 1,
		Triggers: []string{"本服务首事件后空闲期限到期"}, Finish: "stop",
	})
	if gc.interruptLongRound(cause) {
		t.Fatal("最终结果之后应清除登记")
	}
	if !progressLogged(service, "抗截断 | 已救回 | 轮数=2 | 原因=本服务首事件后空闲期限到期 | 最终结束原因=stop") {
		t.Fatalf("应写一行已救回: %v", serviceLogMessages(service.requests))
	}
	quota := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted"}
	observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationFailed, Round: 1, Stop: "第 1 轮输出中断，按配置返回错误", Err: quota, LogOnly: true})
	if progressCount(service, "上游返回 4xx") != 0 {
		t.Fatalf("只写日志的失败进度不应另写 4xx 证据: %v", serviceLogMessages(service.requests))
	}
	observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationFailed, Round: 1, Stop: "第 1 轮输出中断，按 max_tokens 结束", Err: quota})
	if progressCount(service, "上游返回 4xx") != 1 {
		t.Fatalf("体面结束的失败进度照流内错误写 4xx 证据: %v", serviceLogMessages(service.requests))
	}
}

// TestRuntimeFirstRoundIdleRescue 第一轮写出一段后上游停住：首事件后空闲期限到期只结束第一轮（阶段 idle），生成服务断点续写第 2 轮接着写，
// 请求正常完成（不是期限截断），各轮进度、最终结果按方案的写法
func TestRuntimeFirstRoundIdleRescue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{
			streams: []string{"", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
			bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + longTextOnlyFrame("第一轮写出的一段") + `,`)},
		}
		service := rescueRuntimeService(t, upstream)
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, 10*time.Second)
		request := deadlineRequest("req-first-idle")
		limit := int64(8192)
		request.Config.MaxOutputTokens = &limit
		request.LongOutput = true
		result := runDeadlineRequest(t, service, states, request, gc)
		outcome := summarizeLongRound(result)
		if result.err != nil || result.errEvents != 0 || result.state != "completed" || outcome.text != "第一轮写出的一段接着写完。" || outcome.finish != "stop" {
			t.Fatalf("err=%v 错误事件=%d state=%s 结果=%+v: %v", result.err, result.errEvents, result.state, outcome, serviceLogMessages(service.requests))
		}
		if !progressLoggedAll(service, "自动续写 | 第 1 轮结束 | 方式=断点续写 | 本轮结束原因=本服务首事件后空闲期限到期", "下一步=第 2 轮（补用户消息）") ||
			!progressLogged(service, "抗截断 | 已救回 | 轮数=2 | 原因=本服务首事件后空闲期限到期 | 最终结束原因=stop") {
			t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
		}
		if progressLogged(service, "本服务期限截断") {
			t.Fatalf("第一轮被结束不应按整个请求的期限截断: %v", serviceLogMessages(service.requests))
		}
		if accounts := upstream.accounts(); len(accounts) != 2 || accounts[0] != accounts[1] {
			t.Fatalf("各轮账号 = %v，期望同一账号", accounts)
		}
	})
}

// TestRuntimeCompletedTrailer 完成帧 stop 之后流尾报错（判定表第 15 行）：请求按正常完成，写一行独立的 WARN（不含“函数调用”）；
// 请求日志与账本的错误详情用独立的前缀
func TestRuntimeCompletedTrailer(t *testing.T) {
	stream := strings.TrimSuffix(longFrames("完整的回答。", 1, [3]int64{20, 5, 25}), "]") + `,[13,"internal error"]]`
	upstream := &longRuntimeUpstream{streams: []string{stream}}
	service := rescueRuntimeService(t, upstream)
	states := watchRequestStates(t, service)
	gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
	request := deadlineRequest("req-completed-trailer")
	limit := int64(8192)
	request.Config.MaxOutputTokens = &limit
	request.LongOutput = true
	result := runDeadlineRequest(t, service, states, request, gc)
	if outcome := summarizeLongRound(result); result.err != nil || result.errEvents != 0 || result.state != "completed" || outcome.finish != "stop" {
		t.Fatalf("err=%v 错误事件=%d state=%s 结果=%+v", result.err, result.errEvents, result.state, outcome)
	}
	if !progressLogged(service, "回答已完整（完成帧 stop），之后流尾报错，按正常完成 | 错误=") || progressLogged(service, "函数调用之后") {
		t.Fatalf("应写独立的 WARN: %v", serviceLogMessages(service.requests))
	}
	// 流尾 429：照流内错误写额度冷却；这次结束不算模型资格验证成功（验证会清掉刚写回的冷却），后台写入结束后冷却仍在
	quota := strings.TrimSuffix(longFrames("完整的回答。", 1, [3]int64{20, 5, 25}), "]") + `,[8,"Resource has been exhausted (e.g. check quota)."]]`
	upstream = &longRuntimeUpstream{streams: []string{quota}}
	service = rescueRuntimeService(t, upstream)
	states = watchRequestStates(t, service)
	gc = newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
	request = deadlineRequest("req-completed-trailer-429")
	request.Config.MaxOutputTokens = &limit
	request.LongOutput = true
	result = runDeadlineRequest(t, service, states, request, gc)
	if outcome := summarizeLongRound(result); result.err != nil || result.errEvents != 0 || result.state != "completed" || outcome.finish != "stop" {
		t.Fatalf("流尾 429：err=%v 错误事件=%d state=%s 结果=%+v", result.err, result.errEvents, result.state, outcome)
	}
	accounts := upstream.accounts()
	if len(accounts) != 1 {
		t.Fatalf("流尾 429：各次发送的账号 = %v，期望只发一次", accounts)
	}
	if _, _, cooling := modelCooldownUntil(t, service.pool, accounts[0], testRuntimeModel); !cooling {
		t.Fatalf("流尾 429 应写额度冷却: %v", serviceLogMessages(service.requests))
	}
	service.pool.WaitBackground()
	if _, _, cooling := modelCooldownUntil(t, service.pool, accounts[0], testRuntimeModel); !cooling {
		t.Fatal("完成帧之后流尾报错的结束不应算模型资格验证成功、清掉刚写回的冷却")
	}
	data := requestLogData(api.AccessLog{CompletedTrailer: "AI Studio GenerateContent 返回 HTTP 500"})
	if data.Error != completedTrailerPrefix+"AI Studio GenerateContent 返回 HTTP 500" || strings.Contains(data.Error, "函数调用") {
		t.Fatalf("错误详情 = %q", data.Error)
	}
	if data := requestLogData(api.AccessLog{}); data.Error != "" {
		t.Fatalf("没有流尾错误时错误详情应为空: %q", data.Error)
	}
	// 完成帧不是 stop（明确拦截、读不出、写满总上限），或交给客户端的结束原因不是 stop（策略提示帧嫌疑压住第 15 行）：错误详情写明完成帧与
	// 交给客户端的结束原因，不写“回答已完整”“已按正常完成”
	for _, test := range []struct{ frame, delivered, want string }{
		{frame: "stop", delivered: "stop", want: completedTrailerPrefix},
		{frame: "safety", delivered: "safety", want: "上游已结束生成（完成帧 safety）后流尾报错（按 safety 交给客户端）: "},
		{frame: "max_tokens", delivered: "max_tokens", want: "上游已结束生成（完成帧 max_tokens）后流尾报错（按 max_tokens 交给客户端）: "},
		{frame: "stop", delivered: "max_tokens", want: "上游已结束生成（完成帧 stop）后流尾报错（按 max_tokens 交给客户端）: "},
	} {
		data := requestLogData(api.AccessLog{
			FinishReason: test.delivered, CompletedTrailer: "AI Studio GenerateContent 返回 HTTP 500", CompletedTrailerFinish: test.frame,
		})
		if data.Error != test.want+"AI Studio GenerateContent 返回 HTTP 500" {
			t.Fatalf("完成帧 %s、交给客户端 %s：错误详情 = %q", test.frame, test.delivered, data.Error)
		}
	}
}

// TestAccessLogCompletedTrailerFinish 经 API 层发 long- 请求，上游以 safety 结束后流尾 500：请求按 safety 交给客户端，访问日志记下完成帧的
// 结束原因，请求日志与账本的错误详情不写“回答已完整”“已按正常完成”
func TestAccessLogCompletedTrailerFinish(t *testing.T) {
	stream := strings.TrimSuffix(longFrames("被拦截前的一段。", 3, [3]int64{20, 5, 25}), "]") + `,[13,"internal error"]]`
	upstream := &longRuntimeUpstream{streams: []string{stream}}
	service := rescueRuntimeService(t, upstream)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
	for _, account := range []string{"alice@example.com", "bob@example.com"} {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	admin := &accessLogCapture{}
	body := `{"model":"long-` + testRuntimeModel + `","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions", body)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"finish_reason":"content_filter"`) || len(entries) != 1 {
		t.Fatalf("状态 %d，访问日志 %d 条，响应 %s", recorder.Code, len(entries), recorder.Body.String())
	}
	entry := entries[0]
	if entry.FinishReason != "safety" || entry.CompletedTrailerFinish != "safety" || !strings.Contains(entry.CompletedTrailer, "HTTP 500") {
		t.Fatalf("访问日志 finish=%q trailer=%q trailer_finish=%q", entry.FinishReason, entry.CompletedTrailer, entry.CompletedTrailerFinish)
	}
	data := requestLogData(entry)
	if strings.Contains(data.Error, "回答已完整") || strings.Contains(data.Error, "按正常完成") || !strings.Contains(data.Error, "完成帧 safety") {
		t.Fatalf("错误详情 = %q", data.Error)
	}
}

// TestPrepareAntiTruncation 选号前给 long- 请求填上抗截断参数（没有应用过配置时为默认值：每请求最多救援 5 轮、救不回交出已写内容）；普通请求不填
func TestPrepareAntiTruncation(t *testing.T) {
	service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
	service.setLongOutput(true, 300)
	request := deadlineRequest("req-prepare")
	request.LongOutput = true
	service.prepareAntiTruncation(&request)
	if options := request.AntiTruncation; options == nil || options.MaxRounds != aistudio.AntiTruncationDefaultRounds || options.FailureError ||
		request.LongOutputDefaultTokens != 300 {
		t.Fatalf("抗截断参数 = %+v，默认总上限 %d", request.AntiTruncation, request.LongOutputDefaultTokens)
	}
	plain := deadlineRequest("req-plain")
	service.prepareAntiTruncation(&plain)
	if plain.AntiTruncation != nil {
		t.Fatalf("普通请求不应填抗截断参数: %+v", plain.AntiTruncation)
	}
	service.setLongOutput(false, 300)
	disabled := deadlineRequest("req-disabled")
	disabled.LongOutput = true
	service.prepareAntiTruncation(&disabled)
	if disabled.LongOutput || disabled.AntiTruncation == nil || !progressLogged(service, longOutputDisabledNote) {
		t.Fatalf("开关关闭时按普通请求处理: %+v", disabled)
	}
}

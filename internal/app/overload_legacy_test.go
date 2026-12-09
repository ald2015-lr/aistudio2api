package app

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// OVERLOAD_RETRY 与 OVERLOAD_PAUSE 都为 0 时与旧版逐项一致（规格 0-10、原则 8）：现状追踪的 A1（响应头 503）、A3（流尾 503，同账号重发 2 次）、
// A5（3 个账号）、B1–B3（三种格式非流式）、B4/B7（流式：10s 先回 200、之后流内错误）、C1（主用预算到期仍按号池繁忙 429 结束）。逐项比较
// 尝试次数、发送间隔、对外正文（与现状追踪实测的旧版输出逐字节相同）、没有 Retry-After 与原因头、出口观测、同账号重发次数；判定不建任何观测

// overloadOldBodies 为旧版对上游过载的对外正文（现状追踪 B1–B3 实测；Messages 的 request_id 每次不同，比较前去掉）
var overloadOldBodies = map[string]string{
	"chat":     `{"error":{"code":null,"message":"The model is overloaded. Please try again later.","param":null,"type":"server_error"}}`,
	"messages": `{"error":{"message":"The model is overloaded. Please try again later.","type":"overloaded_error"},"type":"error"}`,
	"gemini":   `{"error":{"code":503,"message":"The model is overloaded. Please try again later.","status":"UNAVAILABLE"}}`,
}

var overloadRequestIDField = regexp.MustCompile(`,"request_id":"[^"]*"`)

// expectLegacyOff 断言判定没有建任何观测与刹车（功能关闭）
func expectLegacyOff(t *testing.T, guard *overloadGuard) {
	t.Helper()
	guard.mu.Lock()
	keys := len(guard.keys)
	guard.mu.Unlock()
	if keys != 0 || guard.gate.engaged.Load() || len(guard.gate.Snapshot()) != 0 {
		t.Fatalf("功能关闭时判定不应建观测或刹车：键 %d", keys)
	}
	if _, ok := guard.snapshot(); ok {
		t.Fatal("功能关闭时状态接口不提供 model_overload")
	}
}

// egressCounts 返回出口判定器在判定窗口内记下的成功、裸 429 与其他失败（全部出口合计）
func egressTotals(service *trackedService) egressCounts {
	guard := service.egress
	guard.mu.Lock()
	defer guard.mu.Unlock()
	var total egressCounts
	for _, state := range guard.states {
		total.add(state.history.sum(time.Now(), egressJudgeWindow, -1))
	}
	return total
}

// expectSendGaps 断言相邻两次发送的间隔不短于 gaps（退避 200/400/800/1600ms）
func expectSendGaps(t *testing.T, sends []overloadSend, gaps ...time.Duration) {
	t.Helper()
	if len(sends) != len(gaps)+1 {
		t.Fatalf("发送 %d 次，期望 %d 次", len(sends), len(gaps)+1)
	}
	for index, gap := range gaps {
		if got := sends[index+1].at.Sub(sends[index].at); got < gap {
			t.Fatalf("第 %d、%d 次发送间隔 %s，期望不短于 %s", index+1, index+2, got, gap)
		}
	}
}

// TestOverloadLegacyTimeline 现状追踪 A1–A5（两项都为 0）：换号次数、退避与同账号重发与旧版相同，最终错误是上游原样的 RPCError（不包装）；
// 前 2 次过载、第 3 次成功时照常交出正文
func TestOverloadLegacyTimeline(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		trailer  bool
		latency  time.Duration
		succeed  int // 从全部第几次发送起成功（0 为一直过载）
		accounts int
		sends    int
		gaps     []time.Duration
	}{
		{name: "A1 响应头 503", accounts: 6, sends: 5, gaps: []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond}},
		{name: "A2 每次 300ms 才回 503", latency: 300 * time.Millisecond, accounts: 6, sends: 5,
			gaps: []time.Duration{500 * time.Millisecond, 700 * time.Millisecond, 1100 * time.Millisecond, 1900 * time.Millisecond}},
		{name: "A3 流尾 503", trailer: true, accounts: 6, sends: 7},
		{name: "A4 前 2 次 503 第 3 次成功", succeed: 3, accounts: 6, sends: 3, gaps: []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}},
		{name: "A5 号池只有 3 个账号", accounts: 3, sends: 3, gaps: []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			transport := &overloadTransport{latency: test.latency}
			switch {
			case test.trailer:
				transport.reply = replyAlways(overloadReplyTrailer)
			case test.succeed > 0:
				transport.reply = func(_ overloadSend, index int) overloadReply {
					if index >= test.succeed {
						return overloadReplySuccess
					}
					return overloadReplyHeader
				}
			}
			env := newOverloadEnv(t, transport, defaultOverloadParams(), 0, 0, switchTestIDs(test.accounts)...)
			result := <-startGenerated(t, env.service, overloadTestRequest("req-legacy-"+test.name), nil)
			var rpcError *aistudio.RPCError
			var overloaded *aistudio.ModelOverloadedError
			switch {
			case test.succeed > 0:
				if result.err != nil || result.nonError() == 0 {
					t.Fatalf("第 %d 次成功时应交出正文：%v", test.succeed, result.err)
				}
			case !errors.As(result.err, &rpcError) || rpcError.Code != 14 || errors.As(result.err, &overloaded):
				t.Fatalf("最终错误应为上游原样的过载（不包装）：%v", result.err)
			}
			sends := transport.snapshot()
			if len(sends) != test.sends {
				t.Fatalf("发送 %d 次，期望 %d 次", len(sends), test.sends)
			}
			if test.gaps != nil {
				expectSendGaps(t, sends, test.gaps...)
			}
			if test.trailer {
				// 第一个账号原样重发 2 次（共 3 次），之后 4 个账号各 1 次
				if sends[0].account != sends[1].account || sends[1].account != sends[2].account || sends[3].account == sends[0].account {
					t.Fatalf("同账号重发：发送账号 %v", sends)
				}
				expectProgress(t, env.service, "同账号重新生成 | 第 1/2 次 | 流尾错误=HTTP 503", "同账号重新生成 | 第 2/2 次 | 流尾错误=HTTP 503")
				if progressLogged(env.service, "过载收紧中不在同账号重发") {
					t.Fatal("关闭时不应跳过同账号重发")
				}
			}
			overloads := test.sends - 2*boolInt(test.trailer)
			if test.succeed > 0 {
				overloads = test.succeed - 1
			}
			if other := egressTotals(env.service).other; other != overloads {
				t.Fatalf("出口判定的其他失败 %d 次，期望每次以过载结束的尝试各 1 次（%d）", other, overloads)
			}
			expectLegacyOff(t, env.guard)
		})
	}
}

// boolInt 把真假换成 1 与 0
func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// overloadTestRequest 为直接调用生成服务的请求
func overloadTestRequest(id string) aistudio.GenerateRequest {
	return aistudio.GenerateRequest{ID: id, Model: testRuntimeModel, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}}
}

// TestOverloadLegacyPublic 现状追踪 B1–B3（两项都为 0，非流式三种格式）：HTTP 503、正文与旧版逐字节相同、没有 Retry-After 与原因头、
// 账本 state=failed、错误为上游原文
func TestOverloadLegacyPublic(t *testing.T) {
	t.Parallel()
	transport := &overloadTransport{}
	env := newOverloadEnv(t, transport, defaultOverloadParams(), 0, 0, switchTestIDs(6)...)
	for index, protocol := range []string{"chat", "messages", "gemini"} {
		path, body := overloadRequestFor(protocol, false)
		response := env.post(t, path, body)
		got := overloadRequestIDField.ReplaceAllString(strings.TrimSpace(response.body), "")
		if response.status != http.StatusServiceUnavailable || got != overloadOldBodies[protocol] ||
			response.header.Get("Retry-After") != "" || response.reason() != "" {
			t.Fatalf("%s：status=%d Retry-After=%q reason=%q body=%s，期望与旧版相同", protocol, response.status,
				response.header.Get("Retry-After"), response.reason(), response.body)
		}
		entry := env.last(t, index+1)
		if state, _, _ := requestOutcome(entry); state != "failed" || !strings.HasPrefix(entry.Error, "AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: ") ||
			len(entry.Attempts) != 5 || entry.OverloadPaused {
			t.Fatalf("%s 账本：state=%s error=%q attempts=%d", protocol, state, entry.Error, len(entry.Attempts))
		}
	}
	if transport.count() != 15 {
		t.Fatalf("上游 %d 次，期望每个请求 5 次", transport.count())
	}
	expectLegacyOff(t, env.guard)
}

// TestOverloadLegacyStream 现状追踪 B4–B7（两项都为 0，流式，每次约 2s 才回 503）：没有排队预算（B4、B7）与主用模型排队上限 1s（B6）时
// 10s 先回 200 推流，之后的过载在流内返回，与旧版同样的错误事件（没有重试提示）；OTHER_QUEUE_WAIT=30s（B5）时尝试进行中一直扣住响应头，
// 最后按 HTTP 503 返回旧版正文。访问日志都按 503 记。B8（每次 11s，50s 总上限先回 200）与 B5 同一机制，只是更慢，不另跑。
// 每一行在 synctest 气泡里按假时钟走（t.Parallel 留在气泡外；公开 API 经内存管道，见 newOverloadBubbleEnv）：B4、B6、B7 的响应头正好在
// 10s 时写出，用时断言由 9.5s～11s 收紧为正好 10s。原先按墙钟计，10s 的写出定时器到期之后、或客户端收到响应头之后记下用时之前，一次 1s 的
// 调度、GC 或写盘停顿就让用时超过 11s 而失败。B5 与它们共用同一段代码，一起放进气泡（上游每次 2s 的假耗时在假时钟下走完）
func TestOverloadLegacyStream(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		protocol string
		latency  time.Duration
		other    time.Duration
		primary  time.Duration
		stream   bool
		want     string
	}{
		{name: "B4 Chat", protocol: "chat", latency: 2 * time.Second, stream: true, want: "data: " + overloadOldBodies["chat"]},
		{name: "B5 Chat OTHER_QUEUE_WAIT=30s", protocol: "chat", latency: 2 * time.Second, other: 30 * time.Second, want: overloadOldBodies["chat"]},
		{name: "B6 Chat 主用模型排队上限 1s", protocol: "chat", latency: 2200 * time.Millisecond, primary: time.Second, stream: true, want: "data: " + overloadOldBodies["chat"]},
		{name: "B7 Messages", protocol: "messages", latency: 2 * time.Second, stream: true, want: "event: error\ndata: " + overloadOldBodies["messages"]},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				transport := &overloadTransport{latency: test.latency}
				env := newOverloadBubbleEnv(t, transport, defaultOverloadParams(), 0, 0, switchTestIDs(6)...)
				env.service.setOtherQueueWait(test.other)
				if test.primary > 0 {
					env.service.setPrimaryModels([]string{testRuntimeModel}, test.primary)
				}
				path, body := overloadRequestFor(test.protocol, true)
				response := env.post(t, path, body)
				if !test.stream {
					if response.status != http.StatusServiceUnavailable || isEventStream(response) || strings.TrimSpace(response.body) != test.want {
						t.Fatalf("status=%d body=%s，期望一直扣住、最后按 HTTP 503 返回旧版正文", response.status, response.body)
					}
				} else if response.status != http.StatusOK || !isEventStream(response) || response.headerAt != 10*time.Second {
					t.Fatalf("status=%d 响应头 %s（假时钟），期望正好 10s 时先回 200", response.status, response.headerAt)
				}
				if !strings.Contains(response.body, test.want) || strings.Contains(response.body, "Please try again in") {
					t.Fatalf("错误应与旧版相同：%s", response.body)
				}
				if transport.count() != 5 || response.header.Get("Retry-After") != "" || response.reason() != "" {
					t.Fatalf("上游 %d 次 Retry-After=%q reason=%q", transport.count(), response.header.Get("Retry-After"), response.reason())
				}
				if entry := env.last(t, 1); entry.Status != http.StatusServiceUnavailable {
					t.Fatalf("访问日志 status=%d，期望 503", entry.Status)
				}
				expectLegacyOff(t, env.guard)
			})
		})
	}
}

// TestOverloadLegacyPrimaryMasked 现状追踪 C1、C2（两项都为 0）：其余账号都忙时 503 之后的换号以号池繁忙 429 结束（503 被盖掉），与旧版相同——
// C1 主用模型排队上限 1s（预算已过、只接受立即可用的账号，不退避）、C2 其他模型 OTHER_QUEUE_WAIT=2s（退避 0.2s 后排满 2s）；
// 开启且刹车中时 C1 同样的请求以过载 503 结束（停在下一次选号之前）。
// 在 testing/synctest 的气泡里按假时钟走（环境见 newOverloadBubbleEnv：这个测试不经公开 API，但环境里的 httptest 服务器在气泡里也要走内存管道）：
// “C1 开启刹车中”300ms 时成立的刹车一定落在请求已过入口、第一次发送（1.2s）还没回来的时候。原先按墙钟计，建好定时器到发起请求之间停顿
// 超过约 300ms 时刹车已先成立，请求在入口被拒（模型过载刹车中，未发往上游）；刹车在 1.2s 的 503 之后才成立时又以号池繁忙结束。
// C1、C2 的用时由不少于 1.2s、3.4s 收紧为假时钟下正好 1.2s、3.4s
func TestOverloadLegacyPrimaryMasked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, test := range []struct {
			name    string
			enabled bool
			primary time.Duration
			other   time.Duration
			took    time.Duration
		}{
			{name: "C1", primary: time.Second, took: 1200 * time.Millisecond},
			{name: "C2", other: 2 * time.Second, took: 3400 * time.Millisecond},
			{name: "C1 开启刹车中", enabled: true, primary: time.Second},
		} {
			accounts := switchTestIDs(3)
			transport := &overloadTransport{latency: 1200 * time.Millisecond}
			retry, pause := 0, time.Duration(0)
			if test.enabled {
				retry, pause = 1, time.Minute
			}
			env := newOverloadBubbleEnv(t, transport, defaultOverloadParams(), retry, pause, accounts...)
			env.pool.SetPerAccountConcurrency(1)
			release1 := holdLease(t, env.pool, accounts[1])
			release2 := holdLease(t, env.pool, accounts[2])
			if test.primary > 0 {
				env.service.setPrimaryModels([]string{testRuntimeModel}, test.primary)
			}
			env.service.setOtherQueueWait(test.other)
			if test.enabled {
				timer := time.AfterFunc(300*time.Millisecond, func() { env.guard.gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0) })
				defer timer.Stop()
			}
			result := <-startGenerated(t, env.service, overloadTestRequest("req-legacy-"+test.name), nil)
			release1()
			release2()
			var busy *aistudio.CapacityBusyError
			if !test.enabled {
				if elapsed := result.endedAt.Sub(result.startedAt); !errors.As(result.err, &busy) || transport.count() != 1 || elapsed != test.took {
					t.Fatalf("%s：关闭时应以号池繁忙结束：err=%v 上游 %d 次 用时 %s（期望 %s）", test.name, result.err, transport.count(), elapsed, test.took)
				}
				expectLegacyOff(t, env.guard)
				continue
			}
			overloaded := requireOverloadError(t, result.err, aistudio.ModelOverloadKindFastFail)
			if errors.As(result.err, &busy) || transport.count() != 1 || overloaded.Partition != aistudio.PoolScopeNormal {
				t.Fatalf("刹车中应以过载快速失败结束、不再选号：err=%v 上游 %d 次", result.err, transport.count())
			}
		}
	})
}

// TestOverloadSameAccountResend 同账号重发（流尾 503）：正常状态（开启、判定没有成立）照旧在第一个账号重发 2 次，中间两次计入判定；
// 刹车中的试探不在同账号重发，写明交给换号规则，过载后再换 1 个账号
func TestOverloadSameAccountResend(t *testing.T) {
	t.Run("正常状态照旧重发", func(t *testing.T) {
		transport := &overloadTransport{reply: replyAlways(overloadReplyTrailer)}
		env := newOverloadEnv(t, transport, defaultOverloadParams(), 1, 15*time.Second, switchTestIDs(6)...)
		result := <-startGenerated(t, env.service, overloadTestRequest("req-resend-normal"), nil)
		requireOverloadError(t, result.err, aistudio.ModelOverloadKindExhausted)
		sends := transport.snapshot()
		if len(sends) != 7 || sends[0].account != sends[2].account {
			t.Fatalf("正常状态应照旧在第一个账号重发 2 次（共 7 次）：%v", sends)
		}
		env.guard.mu.Lock()
		key := env.guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]
		samples := 0
		if key != nil {
			samples = key.recentCount
		}
		env.guard.mu.Unlock()
		if samples != 7 {
			t.Fatalf("重发前被放弃的 2 次应计入判定（共 7 个过载样本），实际 %d 个", samples)
		}
		if !strings.Contains(result.err.Error(), "本请求过载 7 次、试过 5 个账号") {
			t.Fatalf("过载次数应含重发前的 2 次：%v", result.err)
		}
	})
	t.Run("试探不重发", func(t *testing.T) {
		transport := &overloadTransport{reply: replyAlways(overloadReplyTrailer)}
		env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, 200*time.Millisecond, switchTestIDs(6)...)
		key := overloadKeyOf(aistudio.PoolScopeNormal)
		env.guard.gate.Trip(key, 0)
		waitGateState(t, env.guard, key, gateExpired)
		result := <-startGenerated(t, env.service, overloadTestRequest("req-resend-probe"), nil)
		requireOverloadError(t, result.err, aistudio.ModelOverloadKindFastFail)
		sends := transport.snapshot()
		if len(sends) != 2 || sends[0].account == sends[1].account {
			t.Fatalf("试探不应在同账号重发，过载后再换 1 个账号：%v", sends)
		}
		if progressCountAll(env.service, "流尾为模型过载（协议错误码 14），过载收紧中不在同账号重发，交给换号规则") != 2 ||
			progressLogged(env.service, "同账号重新生成 | 第 1/2 次") {
			t.Fatal("应写明不在同账号重发")
		}
	})
}

// TestOverloadPrimaryBudgetRejected 刹车拒绝的请求不排队、不建租约（访问日志的排队为 0、attempts 为空），也不占主用模型的排队预算。
// 在 synctest 气泡里按假时钟走（公开 API 经内存管道，见 newOverloadBubbleEnv）：入口拒绝不等任何定时器，用时与排队在假时钟下都正好为 0，
// Retry-After 为 1 分钟暂停的剩余（建立暂停与拒绝之间假时钟不动，正好 60 秒，另加 0～3 秒抖动）。原先按墙钟计，用时要求不超过 1s：
// 发出请求到读完 503 之间（如 admit 判定拒绝之后）一次 1s 的调度、GC 或写盘停顿就超限失败。用时与排队由不超过 1s、50ms 收紧为正好 0，
// Retry-After 由 55～63 秒收紧为 60～63 秒
func TestOverloadPrimaryBudgetRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &overloadTransport{reply: replyAlways(overloadReplySuccess)}
		env := newOverloadBubbleEnv(t, transport, overloadIntegrationParams(), 1, time.Minute, switchTestIDs(2)...)
		env.service.setPrimaryModels([]string{testRuntimeModel}, time.Second)
		env.guard.gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0)
		response := env.chat(t, false)
		expectOverloadResponse(t, response, api.LimitReasonOverloadPause, 60, 63)
		entry := env.last(t, 1)
		if entry.QueueWait != 0 || len(entry.Attempts) != 0 || entry.Account != "" || transport.count() != 0 || response.elapsed != 0 {
			t.Fatalf("刹车拒绝不应排队、取得租约或发送：排队 %s、尝试 %d、账号 %q、上游 %d 次、用时 %s（假时钟下排队与用时应正好为 0）", entry.QueueWait,
				len(entry.Attempts), entry.Account, transport.count(), response.elapsed)
		}
		if entry.Model != testRuntimeModel {
			t.Fatalf("访问日志的模型 %q", entry.Model)
		}
	})
}

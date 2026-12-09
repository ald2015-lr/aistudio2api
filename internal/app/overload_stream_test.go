package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 模型过载的流式请求（规格 5.3、原则 4 与 6）：刹车拒绝与试探的 503 以 HTTP 状态返回；响应头已写出（已是 200 流）的进行中请求按原有规则继续换号、
// 不截停；距 API 层扣住上限的剩余不够再试一次时不再试；OVERLOAD_RETRY=0 时按原有规则、流式仍受扣住上限约束；改用其他模型前撤销扣住。
// API 层的心跳与扣住上限用真实值（10s、50s），这里的用时按它们安排

// isEventStream 判断响应是否已按流式写出（200 之后的错误只能放进流里）
func isEventStream(response overloadResponse) bool {
	return strings.Contains(response.header.Get("Content-Type"), "event-stream")
}

// TestOverloadStreamPausedRejection 三种流式协议在暂停中被拒绝：HTTP 503（不是 200 之后的流内错误），model_overload_pause，Retry-After 与消息末尾
// 秒数一致；Chat 为 server_error，Messages 为 overloaded_error，Gemini 为 UNAVAILABLE；没有发往上游
func TestOverloadStreamPausedRejection(t *testing.T) {
	transport := &overloadTransport{reply: replyAlways(overloadReplySuccess)}
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, time.Minute, switchTestIDs(2)...)
	env.guard.gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0)
	for _, test := range []struct {
		protocol string
		want     string
	}{
		{protocol: "chat", want: `"type":"server_error"`},
		{protocol: "gemini", want: `"status":"UNAVAILABLE"`},
		{protocol: "messages", want: `"type":"overloaded_error"`},
	} {
		path, body := overloadRequestFor(test.protocol, true)
		response := env.post(t, path, body)
		expectOverloadResponse(t, response, api.LimitReasonOverloadPause, 55, 63)
		if isEventStream(response) || !strings.Contains(response.body, test.want) || response.elapsed > 2*time.Second {
			t.Fatalf("%s：content-type=%q 用时 %s body=%s，期望立即以 HTTP 503 返回且带 %s", test.protocol,
				response.header.Get("Content-Type"), response.elapsed, response.body, test.want)
		}
	}
	if transport.count() != 0 {
		t.Fatalf("暂停中不应发往上游，实际 %d 次", transport.count())
	}
}

// TestOverloadStreamProbeHTTPStatus 主用模型（排队上限 1s，API 层 10s 写出响应头）的流式试探：两次各 5.5s 的过载跨过 10s，试探从放行起扣住
// 响应头，仍以 HTTP 503 返回（关闭时同样的两次尝试在 10s 先回 200、之后流内错误，见现状追踪 B6）
func TestOverloadStreamProbeHTTPStatus(t *testing.T) {
	t.Parallel()
	for _, protocol := range []string{"chat", "gemini", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			transport := &overloadTransport{latency: 5500 * time.Millisecond}
			params := overloadIntegrationParams()
			params.probeHardCap = time.Minute
			env := newOverloadEnv(t, transport, params, 1, 200*time.Millisecond, switchTestIDs(4)...)
			env.service.setPrimaryModels([]string{testRuntimeModel}, time.Second)
			key := overloadKeyOf(aistudio.PoolScopeNormal)
			env.guard.gate.Trip(key, 0)
			waitGateState(t, env.guard, key, gateExpired)
			path, body := overloadRequestFor(protocol, true)
			response := env.post(t, path, body)
			expectOverloadResponse(t, response, api.LimitReasonModelOverloaded, 1, 3)
			if isEventStream(response) || response.headerAt < 10500*time.Millisecond || transport.count() != 2 {
				t.Fatalf("试探应在两次尝试之后以 HTTP 503 返回：content-type=%q 响应头 %s 上游 %d 次", response.header.Get("Content-Type"),
					response.headerAt, transport.count())
			}
			if statuses := env.guard.gate.Snapshot(); len(statuses) != 1 || statuses[0].level != 1 {
				t.Fatalf("试探失败应翻倍：%+v", statuses)
			}
		})
	}
}

// TestOverloadStreamCommitted 刹车在请求进行中成立：响应头已写出（等待到期、已是 200 流）时按原有规则继续换号、不截停，最终 200 + 流内过载错误，
// 消息末尾带重试提示，请求进度写一行“响应头已写出，按原规则换号”；响应头还没写出时在下一次过载处停下，以 HTTP 503 返回。
// 每一行在 testing/synctest 的气泡里按假时钟走（t.Parallel 留在气泡外；公开 API 经内存管道，见 newOverloadBubbleEnv）：“未写出”1s 时成立的刹车
// 一定落在请求已过入口、第一次尝试（3s）还没回来的时候。原先按墙钟计，建好定时器到请求过入口之间停顿 1s 时刹车已先成立，请求在入口被拒
// （model_overload_pause）。“已写出”两行与它共用同一段代码，一起放进气泡：10s 写出响应头、10.5s 成立刹车、11s 第一次尝试过载的先后在假时钟下
// 也是确定的（按墙钟只差 0.5s～1s）。“未写出”的 Retry-After 由 50～63 秒收紧为假时钟下的 58～61 秒（3s 时结束，离 1s 时成立的 1 分钟暂停
// 到期剩 58s，另加 0～3 秒抖动）
func TestOverloadStreamCommitted(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		protocol  string
		first     time.Duration // 第一次尝试的用时
		trip      time.Duration // 刹车成立的时刻
		committed bool
		want      string
	}{
		{name: "Chat 已写出", protocol: "chat", first: 11 * time.Second, trip: 10500 * time.Millisecond, committed: true, want: `"type":"server_error"`},
		{name: "Messages 已写出", protocol: "messages", first: 11 * time.Second, trip: 10500 * time.Millisecond, committed: true, want: `"type":"overloaded_error"`},
		{name: "Chat 未写出", protocol: "chat", first: 3 * time.Second, trip: time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				transport := &overloadTransport{delay: func(index int) time.Duration {
					if index == 1 {
						return test.first
					}
					return 0
				}}
				env := newOverloadBubbleEnv(t, transport, defaultOverloadParams(), 1, time.Minute, switchTestIDs(6)...)
				timer := time.AfterFunc(test.trip, func() { env.guard.gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0) })
				defer timer.Stop()
				path, body := overloadRequestFor(test.protocol, true)
				response := env.post(t, path, body)
				if !test.committed {
					expectOverloadResponse(t, response, api.LimitReasonModelOverloaded, 58, 61)
					if isEventStream(response) || transport.count() != 1 {
						t.Fatalf("响应头还没写出时应在下一次过载处停下、以 HTTP 503 返回：上游 %d 次 content-type=%q", transport.count(), response.header.Get("Content-Type"))
					}
					return
				}
				if response.status != http.StatusOK || !isEventStream(response) || transport.count() != 5 {
					t.Fatalf("响应头已写出时应按原有规则换满 5 个账号、以 200 流返回：status=%d 上游 %d 次", response.status, transport.count())
				}
				if !strings.Contains(response.body, test.want) || !strings.Contains(response.body, "The model is overloaded. Please try again later. Please try again in ") {
					t.Fatalf("流内错误应为过载并带重试提示：%s", response.body)
				}
				if overloadLogged(env.service, "模型过载刹车中，响应头已写出，按原规则换号") != 1 {
					t.Fatal("应写一行响应头已写出、按原规则换号")
				}
				if entry := env.last(t, 1); !strings.HasPrefix(entry.Error, "换号用尽仍过载") || entry.Status != http.StatusServiceUnavailable {
					t.Fatalf("账本 status=%d error=%q", entry.Status, entry.Error)
				}
			})
		})
	}
}

// injectOverloadEstimate 给键记 count 次耗时为 duration 的过载（不同账号与请求，不够判定的样本数），让估计的下一次尝试耗时为 duration
func injectOverloadEstimate(env *overloadEnv, count int, duration time.Duration) {
	for index := range count {
		env.guard.observeOverload(aistudio.PoolScopeNormal, testRuntimeModel, fmt.Sprintf("estimate-%d@example.com", index),
			fmt.Sprintf("req-estimate-%d", index), time.Now().Add(-duration), overloadRPC())
	}
}

// TestOverloadStreamHoldCap 扣住上限（原则 4）：流式试探遇到过载时距 API 层扣住上限（调用生成服务起 50s）只剩 50s，而估计的下一次尝试要 46s，
// 加退避与 5s 余量不够，不再试一次，以 HTTP 503 返回；非流式不套用这个上限，照常再换 1 个账号。
// 流式与非流式各是一个子测试，各在 synctest 气泡里按假时钟走（公开 API 经内存管道，见 newOverloadBubbleEnv）：假上游不耗时，流式第一次过载时
// 距扣住上限正好剩 50s；试探认领后 1s 内没有结论即解除（overloadIntegrationParams 的 probeHardCap），假时钟只在气泡里的协程都阻塞时前进，
// 认领之后的停顿不会让这个上限到期。原先按墙钟计，调用生成服务到第一次过载后的决定之间一次 500ms 以上的调度、GC 或写盘停顿就让剩余舍入为
// 49s（“只剩 49s”）；停顿 1s 时试探按“试探超时放开”解除，Retry-After 由 1～3 秒变成 5 秒。Retry-After 收紧为假时钟下的正好 1 秒
func TestOverloadStreamHoldCap(t *testing.T) {
	for _, test := range []struct {
		name   string
		stream bool
	}{{name: "流式", stream: true}, {name: "非流式", stream: false}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &overloadTransport{}
				env := newOverloadBubbleEnv(t, transport, overloadIntegrationParams(), 1, 200*time.Millisecond, switchTestIDs(4)...)
				injectOverloadEstimate(env, 3, 46*time.Second)
				key := overloadKeyOf(aistudio.PoolScopeNormal)
				if state := env.guard.gate.State(key); state != gateNormal {
					t.Fatalf("注入的样本不应让判定成立：%d", state)
				}
				env.guard.gate.Trip(key, 0)
				waitGateState(t, env.guard, key, gateExpired)
				response := env.chat(t, test.stream)
				expectOverloadResponse(t, response, api.LimitReasonModelOverloaded, 1, 1)
				entry := env.last(t, 1)
				if test.stream {
					if transport.count() != 1 || !strings.Contains(entry.Error, "原因=距写出响应头只剩 50s、不够再试一次") {
						t.Fatalf("流式：上游 %d 次 error=%q，期望剩余不够时不再试", transport.count(), entry.Error)
					}
					return
				}
				if transport.count() != 2 || !strings.Contains(entry.Error, "原因=已再换 1 个账号") {
					t.Fatalf("非流式：上游 %d 次 error=%q，期望不套用扣住上限、再换 1 个账号", transport.count(), entry.Error)
				}
			})
		})
	}
}

// TestOverloadRetryZero OVERLOAD_RETRY=0（不收紧）、OVERLOAD_PAUSE>0：刹车照样拒绝新请求，但进行中的请求与试探遇到过载都按原有规则换号
// （换满 5 个，以换号用尽仍过载结束；刹车中结束时建议重试按暂停到期，不是 5s，免得客户端几秒后重试又被拒绝）；流式试探仍受扣住上限约束
// （剩余不够时不再试一次）。
// 每个子测试在 testing/synctest 的气泡里按假时钟走（公开 API 经内存管道，见 newOverloadBubbleEnv）：“进行中”100ms 时成立的刹车一定落在请求
// 已过入口、第一次发送（300ms）还没回来的时候；两个试探子测试的试探认领后 1s 内一定出结论（overloadIntegrationParams 的 probeHardCap）。
// 原先按墙钟计，“进行中”建好定时器到请求过入口之间停顿超过约 100ms 时刹车已先成立，请求在入口被拒（model_overload_pause）；试探认领后、
// 第一次发往上游之前停顿 1s，试探按超时解除：“试探”的第一次过载不再让暂停翻倍，流式试探的 Retry-After 也由 1～3 秒变成 5 秒
func TestOverloadRetryZero(t *testing.T) {
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	t.Run("进行中", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			transport := &overloadTransport{latency: 300 * time.Millisecond}
			env := newOverloadBubbleEnv(t, transport, defaultOverloadParams(), 0, time.Minute, switchTestIDs(6)...)
			timer := time.AfterFunc(100*time.Millisecond, func() { env.guard.gate.Trip(key, 0) })
			defer timer.Stop()
			response := env.chat(t, false)
			// 暂停 1 分钟、0.1 秒时成立，请求 4.5 秒时结束（假时钟）：剩 55.6 秒，向上取整为 56 秒，另加 0～3 秒抖动
			expectOverloadResponse(t, response, api.LimitReasonModelOverloaded, 56, 59)
			if transport.count() != 5 || !strings.HasPrefix(env.last(t, 1).Error, "换号用尽仍过载") || strings.Contains(env.last(t, 1).Error, "建议重试=5s") {
				t.Fatalf("OVERLOAD_RETRY=0 时进行中的请求应按原有规则换 5 个账号、按暂停到期建议重试：上游 %d 次 error=%q", transport.count(), env.last(t, 1).Error)
			}
			if rejected := env.chat(t, false); rejected.reason() != api.LimitReasonOverloadPause || transport.count() != 5 {
				t.Fatal("OVERLOAD_RETRY=0 时刹车照样拒绝新请求")
			}
		})
	})
	t.Run("试探", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			transport := &overloadTransport{}
			env := newOverloadBubbleEnv(t, transport, overloadIntegrationParams(), 0, 200*time.Millisecond, switchTestIDs(6)...)
			env.guard.gate.Trip(key, 0)
			waitGateState(t, env.guard, key, gateExpired)
			response := env.chat(t, false)
			expectOverloadResponse(t, response, api.LimitReasonModelOverloaded, 1, 8)
			if transport.count() != 5 || !strings.HasPrefix(env.last(t, 1).Error, "换号用尽仍过载") {
				t.Fatalf("OVERLOAD_RETRY=0 时试探应按原有规则换 5 个账号：上游 %d 次", transport.count())
			}
			if statuses := env.guard.gate.Snapshot(); len(statuses) != 1 || statuses[0].level != 1 {
				t.Fatalf("试探的第一次过载仍让暂停翻倍：%+v", statuses)
			}
		})
	})
	t.Run("流式试探受扣住上限约束", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			transport := &overloadTransport{}
			env := newOverloadBubbleEnv(t, transport, overloadIntegrationParams(), 0, 200*time.Millisecond, switchTestIDs(6)...)
			injectOverloadEstimate(env, 3, 46*time.Second)
			env.guard.gate.Trip(key, 0)
			waitGateState(t, env.guard, key, gateExpired)
			response := env.chat(t, true)
			expectOverloadResponse(t, response, api.LimitReasonModelOverloaded, 1, 3)
			if isEventStream(response) || transport.count() != 1 || !strings.Contains(env.last(t, 1).Error, "原因=距写出响应头只剩") {
				t.Fatalf("流式试探剩余不够时应不再试：上游 %d 次", transport.count())
			}
		})
	})
}

// TestOverloadFallbackUnpin 试探请求（从放行起扣住响应头）在源模型额度用完、改用其他模型之前撤销扣住，目标模型按自己的等待写出响应头；
// 源模型那边没有过载证据就结束：解除刹车、不翻倍。
// 在 synctest 气泡里按假时钟走：试探认领后 1s 内没有结论即解除（overloadIntegrationParams 的 probeHardCap），假时钟只在气泡里的协程都阻塞时
// 前进，认领之后的 CPU、GC 或写盘停顿不会让这个上限到期。原先按墙钟计，认领之后（入口领到试探票之后）一次 1s 的停顿就让刹车先按
// “试探超时放开”解除，不再写“试探没有过载证据（候选全部冷却，改用其他模型）”的结论行
func TestOverloadFallbackUnpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accounts := []string{"fallback-a@example.com", "fallback-b@example.com"}
		upstream := &fallbackUpstream{}
		service, pool := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
		guard := service.overloadGuard()
		guard.params = overloadIntegrationParams()
		service.setOverloadSettings(1, 200*time.Millisecond)
		key := gateKey{partition: aistudio.PoolScopeUltra, model: fallbackSource}
		guard.gate.Trip(key, 0)
		waitGateState(t, guard, key, gateExpired)
		coolAll(t, pool, fallbackSource, 3*time.Hour, accounts...)
		hold := aistudio.NewStreamStartHold()
		startedAt := time.Now()
		ctx, cancel := context.WithTimeout(aistudio.WithStreamStartHold(aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopeUltra), hold), 20*time.Second)
		defer cancel()
		events, err := service.Generate(ctx, aistudio.GenerateRequest{ID: "req-overload-fallback", Model: fallbackSource,
			Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		text := ""
		for event := range events {
			if event.Kind == aistudio.EventText {
				text += event.Text
			}
			if event.Kind == aistudio.EventError {
				t.Fatalf("改用应成功：%v", event.Err)
			}
		}
		if text != "reply from "+fallbackTarget {
			t.Fatalf("应改用 %s：%q", fallbackTarget, text)
		}
		if limit := hold.Limit(startedAt, time.Second); limit >= time.Hour {
			t.Fatalf("改用之后响应头仍被扣住：等待上限 %s", limit)
		}
		if state := guard.gate.State(key); state != gateNormal {
			t.Fatalf("试探没有过载证据应解除：%d", state)
		}
		if level, _, ok := guard.gate.LastRelease(key); !ok || level != 0 {
			t.Fatalf("没有证据不翻倍：级别 %d", level)
		}
		if overloadLogged(service, "原因=试探没有过载证据（候选全部冷却，改用其他模型）") != 1 {
			t.Fatal("应写解除结论行")
		}
	})
}

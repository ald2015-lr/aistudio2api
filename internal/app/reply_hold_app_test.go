package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// app 层端到端：非流式请求在过载功能开启时，正文之后的流尾码 14 按没交出处理

func newReplyScript(partial func(index int) bool) *overloadTransport {
	transport := &overloadTransport{}
	transport.reply = func(_ overloadSend, index int) overloadReply {
		if partial(index) {
			return overloadReplyPartialTrailer
		}
		return overloadReplySuccess
	}
	return transport
}

func TestReplyHoldAppNonStream(t *testing.T) {
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	for _, test := range []struct {
		name    string
		retry   int
		pause   time.Duration
		partial func(index int) bool
		stream  bool
		check   func(t *testing.T, env *overloadEnv, response overloadResponse, sends []overloadSend)
	}{
		{
			name: "功能开启：同账号重发后成功", retry: 1, pause: time.Second, partial: func(index int) bool { return index == 1 },
			check: func(t *testing.T, env *overloadEnv, response overloadResponse, sends []overloadSend) {
				if response.status != http.StatusOK || !strings.Contains(response.body, `"hi"`) || strings.Contains(response.body, "first") {
					t.Fatalf("status=%d body=%s", response.status, response.body)
				}
				if len(sends) != 2 || sends[0].account != sends[1].account {
					t.Fatalf("应在同账号重发 1 次：%+v", sends)
				}
				entry := env.last(t, 1)
				if entry.Status != http.StatusOK || len(entry.Attempts) != 0 || entry.Error != "" {
					t.Fatalf("账本 status=%d attempts=%d error=%q", entry.Status, len(entry.Attempts), entry.Error)
				}
			},
		},
		{
			name: "功能开启：次数用完后换号成功", retry: 1, pause: time.Second, partial: func(index int) bool { return index <= 3 },
			check: func(t *testing.T, env *overloadEnv, response overloadResponse, sends []overloadSend) {
				if response.status != http.StatusOK || !strings.Contains(response.body, `"hi"`) || strings.Contains(response.body, "first") {
					t.Fatalf("status=%d body=%s", response.status, response.body)
				}
				if len(sends) != 4 || sends[0].account != sends[2].account || sends[3].account == sends[0].account {
					t.Fatalf("应同账号 3 次（首发 + 2 次重新生成）后换号：%+v", sends)
				}
				entry := env.last(t, 1)
				if entry.Status != http.StatusOK || len(entry.Attempts) != 1 {
					t.Fatalf("账本 status=%d attempts=%d error=%q", entry.Status, len(entry.Attempts), entry.Error)
				}
				t.Logf("attempts=%+v", entry.Attempts)
			},
		},
		{
			name: "功能开启：一直过载，换号用尽按模型过载返回", retry: 1, pause: time.Second, partial: func(int) bool { return true },
			check: func(t *testing.T, env *overloadEnv, response overloadResponse, sends []overloadSend) {
				if response.status != http.StatusServiceUnavailable || response.reason() != api.LimitReasonModelOverloaded || strings.Contains(response.body, "first") {
					t.Fatalf("status=%d reason=%q body=%s", response.status, response.reason(), response.body)
				}
				entry := env.last(t, 1)
				if !strings.HasPrefix(entry.Error, "换号用尽仍过载") {
					t.Fatalf("账本 error=%q", entry.Error)
				}
				t.Logf("上游 %d 次，attempts=%d，error=%q，闸门=%d", len(sends), len(entry.Attempts), entry.Error, env.guard.gate.State(key))
			},
		},
		{
			name: "功能关闭：照旧按流内错误返回", retry: 0, pause: 0, partial: func(index int) bool { return index == 1 },
			check: func(t *testing.T, env *overloadEnv, response overloadResponse, sends []overloadSend) {
				if len(sends) != 1 || response.status == http.StatusOK {
					t.Fatalf("功能关闭时不应重发或换号：上游 %d 次 status=%d", len(sends), response.status)
				}
				t.Logf("status=%d reason=%q body=%s", response.status, response.reason(), response.body)
			},
		},
		{
			name: "功能开启、流式：不扣住", retry: 1, pause: time.Second, partial: func(index int) bool { return index == 1 }, stream: true,
			check: func(t *testing.T, env *overloadEnv, response overloadResponse, sends []overloadSend) {
				if len(sends) != 1 || !strings.Contains(response.body, "first") {
					t.Fatalf("流式不应扣住：上游 %d 次 body=%s", len(sends), response.body)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := newReplyScript(test.partial)
				env := newOverloadBubbleEnv(t, transport, overloadIntegrationParams(), test.retry, test.pause, switchTestIDs(6)...)
				response := env.chat(t, test.stream)
				test.check(t, env, response, transport.snapshot())
			})
		})
	}
}

// app 层端到端（假时钟）：非流式交出前扣住与首事件耗时、REQUEST_TIMEOUT（15m）、FIRST_EVENT_TIMEOUT=0 的生产设置

const (
	heldFirstFrame = `[[[[[[null,"first"]],"model"]]]]`
	heldTextFrame  = `[[[[[[null,"hi"]],"model"]]]]`
	heldStopFrame  = `[[[null,1]]]`
	heldTrailer14  = `[14,"` + overloadUpstreamMessage + `"]`
)

// heldStep 为响应体的一段：先等 delay（假时钟）再写 data
type heldStep struct {
	delay time.Duration
	data  string
}

// heldTransport 为按发送序号（从 1 起）给出分段响应体的假上游
type heldTransport struct {
	mu     sync.Mutex
	script func(index int) []heldStep
	sends  []overloadSend
}

func (transport *heldTransport) DoProtected(ctx context.Context, request aistudio.GenerateRequest, _ aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		lease.RecordGenerationSent()
	}
	transport.mu.Lock()
	transport.sends = append(transport.sends, overloadSend{at: time.Now(), account: request.AccountID, request: request.ID})
	index := len(transport.sends)
	transport.mu.Unlock()
	steps := transport.script(index)
	reader, writer := io.Pipe()
	go func() {
		for _, step := range steps {
			if step.delay > 0 {
				timer := time.NewTimer(step.delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					_ = writer.CloseWithError(ctx.Err())
					return
				}
			}
			if _, err := writer.Write([]byte(step.data)); err != nil {
				return
			}
		}
		_ = writer.Close()
	}()
	return playgroundResponse(http.StatusOK, reader), nil
}

func (transport *heldTransport) snapshot() []overloadSend {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return append([]overloadSend(nil), transport.sends...)
}

// heldEnv 同 newOverloadBubbleEnv，上游换成 heldTransport（REQUEST_TIMEOUT=15m，FIRST_EVENT_TIMEOUT=0）
func heldEnv(t *testing.T, transport *heldTransport, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	return heldEnvWith(t, transport, catalogTestRow(testRuntimeModel, 0.7), retry, pause, accounts...)
}

// heldEnvWith 同 heldEnv，模型目录用 row
func heldEnvWith(t *testing.T, transport *heldTransport, row []any, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: transport})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	for _, accountID := range accounts {
		client.PrimeAccountCatalog(accountID, aistudio.BenefitTierFree, catalog)
	}
	service, pool := runningGenerateService(t, nil, context.Background(), 15*time.Minute, accounts...)
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		t.Fatal(err)
	}
	service.service = pooled
	service.egress = newEgressGuard(pool, service.requests)
	guard := service.overloadGuard()
	guard.params = overloadIntegrationParams()
	service.setOverloadSettings(retry, pause)
	env := &overloadEnv{service: service, pool: pool, guard: guard}
	env.serve(t, true)
	return env
}

// heldModes 为功能开启（OVERLOAD_RETRY=1、OVERLOAD_PAUSE=1s）与关闭
var heldModes = []struct {
	name  string
	retry int
	pause time.Duration
}{{name: "开启", retry: 1, pause: time.Second}, {name: "关闭"}}

// 首事件耗时（账本 first_event_ms）：扣住时按生成服务本来交出首个事件的时刻记，与功能关闭时相同（2s），不是放出的时刻（32s）；
// 15 秒时的进度日志写非流式扣住的说法，不写“等待工具调用”
func TestReplyHoldAppFirstEventMetric(t *testing.T) {
	for _, mode := range heldModes {
		t.Run(mode.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: func(int) []heldStep {
					return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {30 * time.Second, "," + heldStopFrame + "]]"}}
				}}
				env := heldEnv(t, transport, mode.retry, mode.pause, switchTestIDs(2)...)
				response := env.chat(t, false)
				entry := env.last(t, 1)
				if response.status != http.StatusOK || entry.Status != http.StatusOK {
					t.Fatalf("status=%d body=%s", response.status, response.body)
				}
				if entry.FirstEvent < 2*time.Second || entry.FirstEvent >= 3*time.Second || entry.Latency < 32*time.Second {
					t.Fatalf("首事件耗时 %s、总耗时 %s：首事件应约 2s", entry.FirstEvent, entry.Latency)
				}
				// 15 秒时写“扣住”的说法（带已等待），交出时写“已交出”（带事件），各一行
				waiting := overloadLogged(env.service, replyHoldNote, "已等待=")
				released := overloadLogged(env.service, replyHoldReleasedNote, "事件=")
				misleading := overloadLogged(env.service, "等待工具调用") + overloadLogged(env.service, "扣住的上游事件已交出")
				if mode.retry > 0 && (waiting != 1 || released != 1 || misleading != 0) || mode.retry == 0 && waiting+released+misleading != 0 {
					t.Fatalf("进度日志：扣住 %d 行，已交出 %d 行，旧说法 %d 行", waiting, released, misleading)
				}
				t.Logf("first_event=%s latency=%s first_output=%s", entry.FirstEvent, entry.Latency, entry.FirstOutput)
			})
		})
	}
}

// 长生成超过 REQUEST_TIMEOUT（15m，FIRST_EVENT_TIMEOUT=0）：开启时扣住期间按上游活动判空闲、期限为总时长上限，与关闭时首事件之后相同，
// 41 分钟写完照常 200；上游中途静默 16 分钟时两者都按本服务期限 504
func TestReplyHoldAppLongGenerationDeadlines(t *testing.T) {
	long := func(int) []heldStep {
		steps := []heldStep{{time.Second, "[[" + heldFirstFrame}}
		for range 4 {
			steps = append(steps, heldStep{10 * time.Minute, "," + heldTextFrame})
		}
		return append(steps, heldStep{time.Minute, "," + heldStopFrame + "]]"})
	}
	silent := func(int) []heldStep {
		return []heldStep{{time.Second, "[[" + heldFirstFrame}, {16 * time.Minute, "," + heldStopFrame + "]]"}}
	}
	for _, mode := range heldModes {
		t.Run(mode.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := heldEnv(t, &heldTransport{script: long}, mode.retry, mode.pause, switchTestIDs(2)...)
				response := env.chat(t, false)
				if response.status != http.StatusOK || response.elapsed < 41*time.Minute {
					t.Fatalf("长生成：status=%d elapsed=%s body=%s", response.status, response.elapsed, response.body)
				}
			})
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: silent}
				env := heldEnv(t, transport, mode.retry, mode.pause, switchTestIDs(2)...)
				response := env.chat(t, false)
				if response.status != http.StatusGatewayTimeout || len(transport.snapshot()) != 1 {
					t.Fatalf("静默：status=%d 发送=%d elapsed=%s body=%s", response.status, len(transport.snapshot()), response.elapsed, response.body)
				}
				if text := env.last(t, 1).Error; strings.Contains(text, "等待工具调用") ||
					mode.retry > 0 && !strings.HasPrefix(text, "本服务扣住期间空闲期限 15m0s 到期（非流式请求扣住输出到本次生成结束，上游没有动静）") {
					t.Fatalf("静默：错误文本 %q", text)
				}
				t.Logf("静默：status=%d elapsed=%s error=%q", response.status, response.elapsed, env.last(t, 1).Error)
			})
		})
	}
}

// 12 分钟后正文之后码 14（开启）：剩余期限按扣住期间的总时长上限算，够再来一次，同账号重发，24 分钟时 200（超过 REQUEST_TIMEOUT 也不截断）；
// 关闭时照旧在 12 分钟交出流内错误（非流式客户端 503）
func TestReplyHoldAppLateOverloadResends(t *testing.T) {
	script := func(index int) []heldStep {
		if index == 1 {
			return []heldStep{{time.Second, "[[" + heldFirstFrame}, {12 * time.Minute, "]," + heldTrailer14 + "]"}}
		}
		return []heldStep{{time.Second, "[[" + heldTextFrame}, {12 * time.Minute, "," + heldStopFrame + "]]"}}
	}
	for _, mode := range heldModes {
		t.Run(mode.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: script}
				env := heldEnv(t, transport, mode.retry, mode.pause, switchTestIDs(2)...)
				response := env.chat(t, false)
				sends := transport.snapshot()
				entry := env.last(t, 1)
				if mode.retry > 0 {
					if response.status != http.StatusOK || len(sends) != 2 || sends[0].account != sends[1].account ||
						strings.Contains(response.body, "first") || !strings.Contains(response.body, `"hi"`) {
						t.Fatalf("开启：status=%d 发送=%v body=%s", response.status, sends, response.body)
					}
					// 首事件耗时为交出回复的那次发送的首个事件（第二次发送开始后 1 秒）
					if entry.FirstEvent < 12*time.Minute || entry.FirstEvent > 13*time.Minute {
						t.Fatalf("开启：首事件耗时 %s", entry.FirstEvent)
					}
				} else if response.status != http.StatusServiceUnavailable || len(sends) != 1 {
					t.Fatalf("关闭：status=%d 发送=%d body=%s", response.status, len(sends), response.body)
				}
				t.Logf("status=%d 发送=%d elapsed=%s first_event=%s error=%q", response.status, len(sends), response.elapsed, entry.FirstEvent, entry.Error)
			})
		})
	}
}

// 上游一直在写、总时长上限（调到 20m）到期：扣住期间按总时长上限结束，错误写总时长上限的说法
func TestReplyHoldAppTotalLimitText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		steady := func(int) []heldStep {
			steps := []heldStep{{time.Second, "[[" + heldFirstFrame}}
			for range 8 {
				steps = append(steps, heldStep{5 * time.Minute, "," + heldTextFrame})
			}
			return append(steps, heldStep{time.Minute, "," + heldStopFrame + "]]"})
		}
		env := heldEnv(t, &heldTransport{script: steady}, 1, time.Second, switchTestIDs(2)...)
		env.service.maxDuration.Store(int64(20 * time.Minute))
		response := env.chat(t, false)
		if text := env.last(t, 1).Error; response.status != http.StatusGatewayTimeout ||
			!strings.HasPrefix(text, "本服务总时长上限 20m0s 到期（非流式请求扣住输出到本次生成结束）") {
			t.Fatalf("status=%d 错误文本 %q", response.status, text)
		}
	})
}

// 说法按实际扣住与否：max_tokens 40000、模型没有官网续写能力时生成服务照样扣住（不按官网分段），进度日志与扣住期间到期的错误写非流式扣住的
// 说法，不写“等待工具调用”
func TestReplyHoldAppWordingFollowsActualHold(t *testing.T) {
	body := `{"model":"` + testRuntimeModel + `","stream":false,"max_tokens":40000,"messages":[{"role":"user","content":"hi"}]}`
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(int) []heldStep {
			return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {30 * time.Second, "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
		response := env.post(t, "/v1/chat/completions", body)
		entry := env.last(t, 1)
		if response.status != http.StatusOK || entry.FirstEvent >= 3*time.Second {
			t.Fatalf("status=%d 首事件耗时 %s（应扣住、按上游到达记约 2s）", response.status, entry.FirstEvent)
		}
		if held, misleading := overloadLogged(env.service, replyHoldNote), overloadLogged(env.service, "等待工具调用"); held != 1 || misleading != 0 {
			t.Fatalf("进度日志：非流式扣住 %d 行，等待工具调用 %d 行", held, misleading)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(int) []heldStep {
			return []heldStep{{time.Second, "[[" + heldFirstFrame}, {16 * time.Minute, "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
		response := env.post(t, "/v1/chat/completions", body)
		if text := env.last(t, 1).Error; response.status != http.StatusGatewayTimeout || strings.Contains(text, "等待工具调用") ||
			!strings.Contains(text, "非流式请求扣住输出") {
			t.Fatalf("status=%d 错误文本 %q", response.status, text)
		}
	})
}

// 刹车中的排查请求（不拦截）上游 2s 返回首个事件、60s 写完：流式与非流式都在收到首个上游事件时解除，10s 时已是正常（扣住不推迟到写完）
func TestReplyHoldAppTraceReleasesBrakeAtArrival(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(map[bool]string{true: "流式", false: "非流式"}[stream], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: func(int) []heldStep {
					return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {58 * time.Second, "," + heldStopFrame + "]]"}}
				}}
				env := heldEnv(t, transport, 1, 5*time.Minute, switchTestIDs(2)...)
				key := overloadKeyOf(aistudio.PoolScopeNormal)
				env.guard.gate.Trip(key, 0)
				done := make(chan overloadResponse, 1)
				go func() {
					path, body := overloadRequestFor("chat", stream)
					done <- env.post(t, "/trace"+path, body)
				}()
				time.Sleep(10 * time.Second)
				synctest.Wait()
				state := env.guard.gate.State(key)
				response := <-done
				if state != gateNormal || response.status != http.StatusOK {
					t.Fatalf("10s 时闸门状态 %d（应已解除），status=%d", state, response.status)
				}
			})
		})
	}
}

// 非流式试探：上游 2s 返回首个事件、60s 写完，试探在收到首个上游事件时出结论（试探成功、解除），10s 时另一个请求照常放行
func TestReplyHoldAppProbeConcludesAtArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(int) []heldStep {
			return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {58 * time.Second, "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, 5*time.Second, switchTestIDs(2)...)
		env.guard.params.probeHardCap = defaultOverloadParams().probeHardCap
		key := overloadKeyOf(aistudio.PoolScopeNormal)
		env.guard.gate.Trip(key, 0)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		done := make(chan overloadResponse, 1)
		go func() { done <- env.chat(t, false) }()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		state := env.guard.gate.State(key)
		concluded := overloadLogged(env.service, "模型过载暂停解除", "原因=试探成功")
		other := make(chan overloadResponse, 1)
		go func() { other <- env.chat(t, false) }()
		if response := <-done; response.status != http.StatusOK || state != gateNormal || concluded != 1 {
			t.Fatalf("试探发出 10s 后闸门状态 %d、试探成功 %d 行（应已出结论），试探 status=%d", state, concluded, response.status)
		}
		if response := <-other; response.status != http.StatusOK {
			t.Fatalf("试探出结论后的请求 status=%d reason=%q", response.status, response.reason())
		}
	})
}

// 非流式请求输出 40 秒后流尾码 14（同账号重发两次都一样，之后换号成功）：丢弃的三次只计入过载比例，不计入过载耗时的估计（流式请求判断扣住
// 响应头的时间够不够再试一次用它），估计与之前相同
func TestReplyHoldAppDiscardKeepsEstimate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index <= 3 {
				return []heldStep{{time.Second, "[[" + heldFirstFrame}, {40 * time.Second, "]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(3)...)
		before := env.guard.estimate(aistudio.PoolScopeNormal, testRuntimeModel)
		response := env.chat(t, false)
		after := env.guard.estimate(aistudio.PoolScopeNormal, testRuntimeModel)
		sends := transport.snapshot()
		if response.status != http.StatusOK || len(sends) != 4 || sends[0].account != sends[2].account || sends[3].account == sends[0].account {
			t.Fatalf("status=%d 发送 %d 次 body=%s", response.status, len(sends), response.body)
		}
		if after != before {
			t.Fatalf("过载耗时的估计 %s → %s：输出中途的过载不应计入", before, after)
		}
		if overloadLogged(env.service, "非流式请求：上游在输出中途报模型过载") != 3 {
			t.Fatal("应丢弃三次")
		}
		// 判定样本：每次扣住的发送在扣住第一个事件时记一次成功（4 次），丢弃的三次各记一次过载；交出时不重复记成功
		overloads, successes := 0, 0
		env.guard.mu.Lock()
		if key := env.guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
			for _, slot := range key.ends {
				overloads += slot.overloads
				successes += slot.successes
			}
		}
		env.guard.mu.Unlock()
		if overloads != 3 || successes != 4 {
			t.Fatalf("判定样本：过载 %d、成功 %d，期望 3、4", overloads, successes)
		}
	})
}

// 排查记录按上游到达的时刻记事件：首个事件 2s、中途停 25s，扣住时与不扣住时相同（不按这次发送结束时放出的时刻）
func TestReplyHoldAppTraceUsesUpstreamTimes(t *testing.T) {
	for _, mode := range heldModes {
		t.Run(mode.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: func(int) []heldStep {
					return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {25 * time.Second, "," + heldTextFrame},
						{10 * time.Second, "," + heldStopFrame + "]]"}}
				}}
				env := heldEnv(t, transport, mode.retry, mode.pause, switchTestIDs(2)...)
				trace := aistudio.NewTrace()
				trace.Activate()
				events, err := env.service.Generate(aistudio.ContextWithTrace(env.service.lifecycle, trace), overloadTestRequest("req-reply-trace"))
				if err != nil {
					t.Fatal(err)
				}
				for event := range events {
					if event.Kind == aistudio.EventError {
						t.Fatalf("生成失败：%v", event.Err)
					}
				}
				raw, err := trace.Finish()
				if err != nil {
					t.Fatal(err)
				}
				var data struct {
					Reply struct {
						FirstEventMS float64 `json:"first_event_ms"`
						MaxGapMS     float64 `json:"max_gap_ms"`
					} `json:"reply"`
				}
				if err := json.Unmarshal(raw, &data); err != nil {
					t.Fatal(err)
				}
				if data.Reply.FirstEventMS < 2000 || data.Reply.FirstEventMS >= 3000 || data.Reply.MaxGapMS < 25000 || data.Reply.MaxGapMS >= 26000 {
					t.Fatalf("排查记录：首个事件 %.0fms、最长停顿 %.0fms，期望约 2000、25000", data.Reply.FirstEventMS, data.Reply.MaxGapMS)
				}
			})
		})
	}
}

// brakeTransport：提示词含 slow 的请求 200（1s 正文、60s 写完），其余响应头 503、协议错误码 14
type brakeTransport struct {
	mu    sync.Mutex
	sends []overloadSend
}

func (transport *brakeTransport) DoProtected(ctx context.Context, request aistudio.GenerateRequest, _ aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		lease.RecordGenerationSent()
	}
	transport.mu.Lock()
	transport.sends = append(transport.sends, overloadSend{at: time.Now(), account: request.AccountID, request: request.ID})
	transport.mu.Unlock()
	slow := false
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			slow = slow || strings.Contains(part.Text, "slow")
		}
	}
	if !slow {
		return playgroundResponse(http.StatusServiceUnavailable, io.NopCloser(strings.NewReader(heldTrailer14))), nil
	}
	return (&heldTransport{script: func(int) []heldStep {
		return []heldStep{{time.Second, "[[" + heldFirstFrame}, {59 * time.Second, "," + heldStopFrame + "]]"}}
	}}).DoProtected(ctx, request, aistudio.RPCRequest{})
}

// 判定按发送时刻分桶、成熟（这里调成 5s）后判断：4 个 60 秒的成功生成与几次过载，只差客户端要不要流式。扣住的非流式请求在收到首个上游事件
// （1s）时就计入成功，与流式相同，样本里有成功、不成立刹车（成功推迟到写完时，样本里只剩过载，刹车误成立）
func TestReplyHoldAppSuccessSampledAtArrival(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(map[bool]string{true: "流式", false: "非流式"}[stream], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &brakeTransport{}
				client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: transport})
				if err != nil {
					t.Fatal(err)
				}
				catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, catalogTestRow(testRuntimeModel, 0.7))))
				if err != nil {
					t.Fatal(err)
				}
				accounts := switchTestIDs(16)
				for _, accountID := range accounts {
					client.PrimeAccountCatalog(accountID, aistudio.BenefitTierFree, catalog)
				}
				service, pool := runningGenerateService(t, nil, context.Background(), 15*time.Minute, accounts...)
				pooled, err := aistudio.NewPooledService(pool, client)
				if err != nil {
					t.Fatal(err)
				}
				service.service = pooled
				service.egress = newEgressGuard(pool, service.requests)
				guard := service.overloadGuard()
				guard.params = overloadIntegrationParams()
				guard.params.maturity = 5 * time.Second
				service.setOverloadSettings(1, time.Second)
				env := &overloadEnv{service: service, pool: pool, guard: guard}
				env.serve(t, true)
				body := func(text string, stream bool) string {
					return `{"model":"` + testRuntimeModel + `","stream":` + map[bool]string{true: "true", false: "false"}[stream] +
						`,"messages":[{"role":"user","content":"` + text + `"}]}`
				}
				var wait sync.WaitGroup
				for range 4 {
					wait.Go(func() { env.post(t, "/v1/chat/completions", body("slow", stream)) })
				}
				for range 2 {
					wait.Go(func() { env.post(t, "/v1/chat/completions", body("fail", false)) })
				}
				time.Sleep(12 * time.Second)
				env.post(t, "/v1/chat/completions", body("fail", false))
				tripped := overloadLogged(env.service, "模型过载，暂停新请求")
				wait.Wait()
				if tripped != 0 {
					t.Fatalf("样本里有 4 个成功，刹车不应成立（成立 %d 次）", tripped)
				}
			})
		})
	}
}

// 同一次发送的正文与流尾码 14 在同一次读取里到达：扣住第一个事件后生成服务不等 app 层就丢弃、同账号重发（ObserveResend 在生成服务的协程里，
// EventReplyHeld 经事件流交给 app 层的协程）。判定样本仍是这次发送的成功在前、它自己的过载在后（overloadAttemptPolicy.heldPending），
// 窗口里差一个过载就成立刹车时不因先后颠倒误成立、随即被这个成功解除。先后取决于调度，各重复 10 次
func TestReplyHoldAppSuccessBeforeOwnOverload(t *testing.T) {
	script := func(index int) []heldStep {
		if index == 1 {
			return []heldStep{{time.Second, "[[" + heldFirstFrame + "]," + heldTrailer14 + "]"}}
		}
		return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
	}
	t.Run("样本顺序", func(t *testing.T) {
		for run := range 10 {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: script}
				env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
				response := env.chat(t, false)
				sends := transport.snapshot()
				if response.status != http.StatusOK || len(sends) != 2 || sends[0].account != sends[1].account {
					t.Fatalf("status=%d 发送 %d 次 body=%s", response.status, len(sends), response.body)
				}
				order := ""
				env.guard.mu.Lock()
				if key := env.guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
					for index := 0; index < key.recentCount; index++ {
						order += map[bool]string{true: "O", false: "S"}[key.recent[index].overload]
					}
				}
				env.guard.mu.Unlock()
				if order != "SOS" {
					t.Fatalf("第 %d 次：判定样本顺序 %s，期望 SOS（第 1 次发送的成功、它的过载、第 2 次的成功）", run, order)
				}
			})
		}
	})
	t.Run("不误成立刹车", func(t *testing.T) {
		for run := range 10 {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: script}
				env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
				now := time.Now()
				for index := range 4 {
					env.guard.observeOverload(aistudio.PoolScopeNormal, testRuntimeModel, fmt.Sprintf("seed-%d@example.com", index%2),
						fmt.Sprintf("seed-req-%d", index%2), now.Add(-500*time.Millisecond), overloadRPC())
				}
				response := env.chat(t, false)
				if response.status != http.StatusOK {
					t.Fatalf("status=%d body=%s", response.status, response.body)
				}
				if tripped := overloadLogged(env.service, "模型过载，暂停新请求"); tripped != 0 {
					t.Fatalf("第 %d 次：刹车成立 %d 次（按进行中的请求成功解除 %d 次）", run, tripped,
						overloadLogged(env.service, "模型过载暂停解除", "进行中的请求成功"))
				}
			})
		}
	})
}

// FIRST_EVENT_TIMEOUT=30s：第 1 次发送 1s 出正文、41s 流尾码 14（丢弃），同账号重发照样重新起算首事件计时。EventReplyHeld 不是首事件，
// 不停计时（停了之后 RestartFirstEvent 返回假，重发按取消处理、换号失败）
func TestReplyHoldAppMarkerKeepsFirstEventClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{time.Second, "[[" + heldFirstFrame}, {40 * time.Second, "]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
		env.service.firstEventTimeout.Store(int64(30 * time.Second))
		response := env.chat(t, false)
		sends := transport.snapshot()
		if response.status != http.StatusOK || len(sends) != 2 || sends[0].account != sends[1].account {
			t.Fatalf("status=%d 发送 %d 次（应同账号重发 1 次）body=%s", response.status, len(sends), response.body)
		}
	})
}

// 额度试探学习期中，上游 2s 返回首个事件、60s 写完：非流式扣住时也在收到首个上游事件的那一刻按成功退出学习期（10s 时已退出，与流式相同），
// 不是写完之后，更不是因为交出时跳过而永远不记
func TestReplyHoldAppQuotaProbeAtArrival(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(map[bool]string{true: "流式", false: "非流式"}[stream], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: func(int) []heldStep {
					return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {58 * time.Second, "," + heldStopFrame + "]]"}}
				}}
				env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
				env.service.setQuotaProbeLimit(1)
				guard := env.service.quotaProbeGuard()
				keys := []gateKey{{partition: aistudio.PoolScopeAll, model: testRuntimeModel}, {partition: aistudio.PoolScopeNormal, model: testRuntimeModel}}
				for _, key := range keys {
					guard.observeDaily(key)
				}
				learning := func() int {
					count := 0
					for _, status := range guard.snapshot() {
						for _, key := range keys {
							if status.key == key && status.state == "learning" {
								count++
							}
						}
					}
					return count
				}
				if got := learning(); got != 2 {
					t.Fatalf("学习期的键 %d 个，期望 2", got)
				}
				done := make(chan overloadResponse, 1)
				go func() { done <- env.chat(t, stream) }()
				time.Sleep(10 * time.Second)
				synctest.Wait()
				at10 := learning()
				response := <-done
				if response.status != http.StatusOK || at10 != 1 {
					t.Fatalf("10s 时学习期的键 %d 个（应已有一个按成功退出），status=%d，结束后 %d 个", at10, response.status, learning())
				}
			})
		})
	}
}

// 同一次尝试里：第 1 次发送输出中途码 14（丢弃、同账号重发，按输出中途记）、第 2 次 3s 没有输出就码 14（首事件之前的过载，计入过载耗时的
// 估计）、第 3 次成功。“输出中途”只作用于丢弃的那一次（ObserveResend 取走），第 2 次的 3s 进过载耗时
func TestReplyHoldAppDiscardFlagConsumedByResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			switch index {
			case 1:
				return []heldStep{{time.Second, "[[" + heldFirstFrame}, {40 * time.Second, "]," + heldTrailer14 + "]"}}
			case 2:
				return []heldStep{{3 * time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(3)...)
		response := env.chat(t, false)
		sends := transport.snapshot()
		if response.status != http.StatusOK || len(sends) != 3 || sends[0].account != sends[1].account {
			t.Fatalf("status=%d 发送 %d 次 body=%s", response.status, len(sends), response.body)
		}
		count, first := 0, time.Duration(0)
		env.guard.mu.Lock()
		if key := env.guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
			if count = key.durationCount; count > 0 {
				first = key.durations[0]
			}
		}
		env.guard.mu.Unlock()
		if count != 1 || first < 2*time.Second || first > 4*time.Second {
			t.Fatalf("过载耗时样本 %d 个（首个 %s），期望只有第 2 次发送的约 3s", count, first)
		}
	})
}

// 同账号重发之后那次发送的成功按重发的时刻分桶（lastSend），不按这次尝试的开始：第 1 次 1s 出正文、41s 码 14（丢弃），第 2 次 1s 写完
func TestReplyHoldAppHeldSuccessUsesLastSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{time.Second, "[[" + heldFirstFrame}, {40 * time.Second, "]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
		response := env.chat(t, false)
		sends := transport.snapshot()
		if response.status != http.StatusOK || len(sends) != 2 {
			t.Fatalf("status=%d 发送 %d 次", response.status, len(sends))
		}
		want := overloadBucketIndex(sends[1].at, env.guard.params.bucket)
		found := false
		env.guard.mu.Lock()
		if key := env.guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
			for _, slot := range key.starts {
				found = found || slot.index >= want-1 && slot.index <= want && slot.successes > 0
			}
		}
		env.guard.mu.Unlock()
		if !found {
			t.Fatalf("第 2 次发送的成功样本不在重发时刻的桶 %d 里", want)
		}
	})
}

// full- 的排查记录照旧按放出的时刻记事件（只有非流式交出前扣住按上游到达的时刻）：首个事件 2s 到、37s 写完，full- 写完时一次放出
func TestReplyHoldAppFullTraceKeepsReleaseTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(int) []heldStep {
			return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {25 * time.Second, "," + heldTextFrame},
				{10 * time.Second, "," + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
		trace := aistudio.NewTrace()
		trace.Activate()
		request := overloadTestRequest("req-full-trace")
		request.FullOutput, request.LongOutputDefaultTokens = true, 356
		events, err := env.service.Generate(aistudio.ContextWithTrace(env.service.lifecycle, trace), request)
		if err != nil {
			t.Fatal(err)
		}
		for event := range events {
			if event.Kind == aistudio.EventError {
				t.Fatalf("生成失败：%v", event.Err)
			}
		}
		raw, err := trace.Finish()
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			Reply struct {
				FirstEventMS float64 `json:"first_event_ms"`
			} `json:"reply"`
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		if data.Reply.FirstEventMS < 30000 {
			t.Fatalf("full- 排查记录的首个事件 %.0fms，期望按放出的时刻（约 37000）", data.Reply.FirstEventMS)
		}
	})
}

// 每次尝试开始时清掉上一次尝试的扣住说法：过载收紧中（OVERLOAD_PAUSE=0、分区已收紧），第 1 次尝试正文之后码 14（丢弃，收紧中不在同账号重发）、
// 换号后第 2 次尝试只有思考（自动打开内置工具的观察器扣住等正文，没有非流式扣住提示）之后 16 分钟没有动静：到期错误按第 2 次写
// 自动打开内置工具的说法，不沿用第 1 次的非流式扣住
func TestReplyHoldAppWordingResetPerAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{time.Second, "[[" + autoGoldenThought}, {time.Second, "," + heldTextFrame}, {40 * time.Second, "]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + autoGoldenThought}, {16 * time.Minute, "," + heldStopFrame + "]]"}}
		}}
		row := catalogTestRow(testRuntimeModel, 0.7)
		row[6], row[64] = 8192, []int{1, 9, 10, 12, 13}
		env := heldEnvWith(t, transport, row, 1, 0, switchTestIDs(2)...)
		env.service.setAutoBuiltinTools("early")
		env.guard.mu.Lock()
		key := env.guard.keyLocked(overloadKeyOf(aistudio.PoolScopeNormal), time.Now())
		key.hot, key.hotSince, key.lastSeen = true, time.Now(), time.Now()
		env.guard.hotKeys.Add(1)
		env.guard.mu.Unlock()
		response := env.chat(t, false)
		sends := transport.snapshot()
		text := env.last(t, 1).Error
		if response.status != http.StatusGatewayTimeout || len(sends) != 2 || sends[0].account == sends[1].account ||
			!strings.Contains(text, "自动打开内置工具扣住思考") {
			t.Fatalf("status=%d 发送 %d 次 error=%q（期望换号后按自动打开内置工具的说法到期）", response.status, len(sends), text)
		}
	})
}

// seedBrake 在分区普通、模型 test-model 上记 count 个来自不同账号与请求的过载（成立刹车用）
func seedBrake(guard *overloadGuard, count int) {
	now := time.Now()
	for index := range count {
		guard.observeOverload(aistudio.PoolScopeNormal, testRuntimeModel, fmt.Sprintf("seed-%d@example.com", index),
			fmt.Sprintf("seed-req-%d", index), now.Add(-500*time.Millisecond), overloadRPC())
	}
}

// 生成服务判断同账号重发时，这次发送扣住时的成功还没由 app 层记（EventReplyHeld 还在事件流里）：先记这个成功再读判定的状态，
// 与不扣住时一样看到刹车已被它解除，同账号重发；之后 app 层收到提示时不再重复记
func TestReplyHoldAppResendDecisionSeesHeldSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := heldEnv(t, &heldTransport{script: func(int) []heldStep { return nil }}, 1, time.Second, switchTestIDs(2)...)
		guard, key := env.guard, overloadKeyOf(aistudio.PoolScopeNormal)
		run := guard.admit(aistudio.PoolScopeNormal, testRuntimeModel, "req-held-decision", false)
		if run == nil || run.rejection() != nil {
			t.Fatal("应放行")
		}
		seedBrake(guard, 5)
		if guard.gate.State(key) == gateNormal {
			t.Fatal("刹车应已成立")
		}
		now := time.Now()
		policy := run.policy(aistudio.PoolScopeNormal, "switch-00@example.com", now)
		policy.ObserveHeld()
		if !policy.AllowSameAccountResend() || guard.gate.State(key) != gateNormal {
			t.Fatalf("判断重发前应先记扣住时的成功、解除刹车：闸门 %v", guard.gate.State(key))
		}
		recorded := 0
		policy.heldSucceeded(now, func(time.Time) { recorded++ })
		if recorded != 0 || overloadLogged(env.service, "模型过载暂停解除", "进行中的请求成功") != 1 {
			t.Fatalf("app 层又记了 %d 次，解除日志 %d 行", recorded, overloadLogged(env.service, "模型过载暂停解除", "进行中的请求成功"))
		}
	})
}

// 端到端：第 1 次发送期间别的请求把刹车成立，这次发送的正文与流尾码 14 同一次读到。扣住时的成功先于重发的判断记下、解除刹车，
// 同样的上游总是同账号重发成功（不看调度：app 层先处理提示与生成服务先判断重发结果相同）
func TestReplyHoldAppResendDecisionStable(t *testing.T) {
	for run := range 10 {
		synctest.Test(t, func(t *testing.T) {
			transport := &heldTransport{script: func(index int) []heldStep {
				if index == 1 {
					return []heldStep{{time.Second, "[[" + heldFirstFrame + "]," + heldTrailer14 + "]"}}
				}
				return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
			}}
			env := heldEnv(t, transport, 1, time.Second, switchTestIDs(3)...)
			go func() {
				time.Sleep(500 * time.Millisecond)
				seedBrake(env.guard, 12)
			}()
			response := env.chat(t, false)
			sends := transport.snapshot()
			if response.status != http.StatusOK || len(sends) != 2 || sends[0].account != sends[1].account {
				t.Fatalf("第 %d 次：status=%d 发送 %d 次 body=%s（应同账号重发成功）", run, response.status, len(sends), response.body)
			}
		})
	}
}

// 丢弃重发之后最后一次发送只回了结束帧（没有扣住任何事件、没有提示）：它的成功在交出首个事件时照常记，判定样本为成功、过载、成功
func TestReplyHoldAppEmptyFinalSendSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{time.Second, "[[" + heldFirstFrame}, {10 * time.Second, "]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldStopFrame + "]]"}}
		}}
		env := heldEnv(t, transport, 1, time.Second, switchTestIDs(2)...)
		response := env.chat(t, false)
		sends := transport.snapshot()
		order := ""
		env.guard.mu.Lock()
		if key := env.guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
			for index := 0; index < key.recentCount; index++ {
				order += map[bool]string{true: "O", false: "S"}[key.recent[index].overload]
			}
		}
		env.guard.mu.Unlock()
		if response.status != http.StatusOK || len(sends) != 2 || order != "SOS" {
			t.Fatalf("status=%d 发送 %d 次，判定样本 %s，期望 SOS", response.status, len(sends), order)
		}
	})
}

// 生成服务的协程里先记扣住时的成功（ObserveResend 在 app 层收到提示之前）：排查请求按“排查请求成功”解除刹车、成功在过载之前；
// 已重发过一次时按最后一次重发的时刻分桶，不按这次尝试的开始
func TestReplyHoldAppResendRecordsHeldSuccess(t *testing.T) {
	t.Run("排查请求", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := heldEnv(t, &heldTransport{script: func(int) []heldStep { return nil }}, 1, time.Second, switchTestIDs(2)...)
			guard := env.guard
			run := guard.admit(aistudio.PoolScopeNormal, testRuntimeModel, "req-held-trace", true)
			seedBrake(guard, 5)
			if guard.gate.State(overloadKeyOf(aistudio.PoolScopeNormal)) == gateNormal {
				t.Fatal("刹车应已成立")
			}
			policy := run.policy(aistudio.PoolScopeNormal, "switch-00@example.com", time.Now())
			policy.ObserveHeld()
			policy.ObserveResend(overloadRPC(), time.Second)
			// 环已写满（5 个种子之后又 2 个）：从下一次写入的位置起按时间顺序读
			order := ""
			guard.mu.Lock()
			if key := guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
				for index := range key.recentCount {
					sample := key.recent[(key.recentNext+len(key.recent)-key.recentCount+index)%len(key.recent)]
					order += map[bool]string{true: "O", false: "S"}[sample.overload]
				}
			}
			guard.mu.Unlock()
			if overloadLogged(env.service, "模型过载暂停解除", "排查请求成功") != 1 || !strings.HasSuffix(order, "SO") {
				t.Fatalf("解除日志（排查请求成功）%d 行，判定样本 %s（应以 SO 结尾）",
					overloadLogged(env.service, "模型过载暂停解除", "排查请求成功"), order)
			}
		})
	})
	t.Run("按最后一次重发分桶", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := heldEnv(t, &heldTransport{script: func(int) []heldStep { return nil }}, 1, time.Second, switchTestIDs(2)...)
			guard := env.guard
			run := guard.admit(aistudio.PoolScopeNormal, testRuntimeModel, "req-held-bucket", false)
			started := time.Now()
			policy := run.policy(aistudio.PoolScopeNormal, "switch-00@example.com", started)
			time.Sleep(30 * time.Second)
			resent := time.Now()
			policy.ObserveResend(overloadRPC(), 30*time.Second)
			time.Sleep(20 * time.Second)
			policy.ObserveHeld()
			policy.ObserveResend(overloadRPC(), 20*time.Second)
			want, first := overloadBucketIndex(resent, guard.params.bucket), overloadBucketIndex(started, guard.params.bucket)
			atResent, atStart := 0, 0
			guard.mu.Lock()
			if key := guard.keys[overloadKeyOf(aistudio.PoolScopeNormal)]; key != nil {
				for _, slot := range key.starts {
					switch slot.index {
					case want:
						atResent += slot.successes
					case first:
						atStart += slot.successes
					}
				}
			}
			guard.mu.Unlock()
			if atResent != 1 || atStart != 0 {
				t.Fatalf("成功样本：重发时刻的桶 %d 个、尝试开始的桶 %d 个，期望 1、0", atResent, atStart)
			}
		})
	})
}

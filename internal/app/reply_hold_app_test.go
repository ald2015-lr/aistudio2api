package app

import (
	"context"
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
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: transport})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, catalogTestRow(testRuntimeModel, 0.7))))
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
				held := overloadLogged(env.service, replyHoldNote) + overloadLogged(env.service, replyHoldReleasedNote)
				misleading := overloadLogged(env.service, "等待工具调用") + overloadLogged(env.service, "扣住的上游事件已交出")
				if mode.retry > 0 && (held != 2 || misleading != 0) || mode.retry == 0 && held+misleading != 0 {
					t.Fatalf("进度日志：非流式扣住 %d 行，旧说法 %d 行", held, misleading)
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
				if text := env.last(t, 1).Error; strings.Contains(text, "等待工具调用") || mode.retry > 0 && !strings.Contains(text, "非流式请求扣住输出") {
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

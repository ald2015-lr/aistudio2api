package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 抗截断第 7 步 at7b（long- 已交出后的救援换号，docs/anti-truncation.md 3.12.2 long- 部分、3.12.3–3.12.5 与第 5 节第 7 步第 2–6 条（含 5a、5b）、
// 安全必测第 6、11 条）的生成服务测试：真实的 aistudio.Client 接在假上游上，经公开协议入口发 long- 请求。已交出正文后救援轮遇 429、401、由 429 写入的
// 额度类冷却：转发不交出这个错误，旧账号的状态只处理一次、旧租约释放，续写运行在新账号上接着写，同一个下游继续收到正文，客户端只看到一条回复；
// 账本 account 与访问日志的目标账号是最后一个账号、之前的账号在 attempts 里、recovery 含 switch；续写运行只试一个新账号、只用已启动的 Worker、
// 不改用其他模型，换不成时交出已写内容、标“没写完”

// longResumeEndpoint 为 long- 请求的入口（流式四种与非流式 OpenAI Chat），finish 为正常结束的写法
type longResumeEndpoint struct{ name, path, body, finish string }

var longResumeEndpoints = []longResumeEndpoint{
	{"chat-stream", "/v1/chat/completions",
		`{"model":"long-test-model","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, `"finish_reason":"stop"`},
	{"anthropic-stream", "/v1/messages",
		`{"model":"long-test-model","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`, `"stop_reason":"end_turn"`},
	{"gemini-stream", "/v1beta/models/long-test-model:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, `"finishReason":"STOP"`},
	{"responses-stream", "/v1/responses", `{"model":"long-test-model","stream":true,"input":"hi"}`, `"type":"response.completed"`},
	{"chat", "/v1/chat/completions", `{"model":"long-test-model","messages":[{"role":"user","content":"hi"}]}`, `"finish_reason":"stop"`},
}

// longResumeChatStream 为 OpenAI Chat 流式的 long- 请求
var longResumeChatStream = longResumeEndpoints[0]

// longResumeRun 经 endpoint 发 long- 请求（generate 为 nil 时用 service 本身），返回响应与访问日志
func longResumeRun(t *testing.T, service *trackedService, generate aistudio.Service, endpoint longResumeEndpoint) (int, string, api.AccessLog) {
	t.Helper()
	if generate == nil {
		generate = service
	}
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(generate, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
	if len(entries) != 1 {
		t.Fatalf("访问日志 %d 条: %s", len(entries), recorder.Body.String())
	}
	return recorder.Code, recorder.Body.String(), entries[0]
}

// singleReply 断言客户端只看到一条回复：流式各入口只有一个回复的开头（同一个回复 ID、一个 message_start / response.created），没有错误事件
func singleReply(t *testing.T, endpoint string, body string) {
	t.Helper()
	if strings.Contains(body, `"error":{`) || strings.Contains(body, "event: error") {
		t.Fatalf("%s：不应有错误事件: %s", endpoint, body)
	}
	if !strings.HasSuffix(endpoint, "-stream") {
		return
	}
	ids := map[string]bool{}
	for _, document := range sseDocuments(t, body) {
		for _, key := range []string{"id", "responseId"} {
			if id, ok := document[key].(string); ok && id != "" {
				ids[id] = true
			}
		}
	}
	switch endpoint {
	case "anthropic-stream":
		if strings.Count(body, `"type":"message_start"`) != 1 {
			t.Fatalf("应只有一个 message_start: %s", body)
		}
	case "responses-stream":
		if strings.Count(body, `"type":"response.created"`) != 1 {
			t.Fatalf("应只有一个 response.created: %s", body)
		}
	default:
		if len(ids) > 1 {
			t.Fatalf("%s：一条回复应只有一个 ID，得到 %v", endpoint, ids)
		}
	}
}

// longUsageTextFrame 为带用量（[输入, 正文, 总量]）、不带结束的正文帧
func longUsageTextFrame(text string, input, output int64) string {
	quoted, _ := json.Marshal(text)
	return `[[[[[[null,` + string(quoted) + `]],"model"]]],null,[` + itoa(input) + `,` + itoa(output) + `,` + itoa(input+output) + `]]`
}

// TestLongResumeSwitchEndToEnd long- 已交出正文后救援轮输出中途遇流尾 401、429（第 5 节第 7 步第 2 条）：OpenAI Chat、Anthropic Messages、Gemini、
// Responses 流式各一与非流式 OpenAI Chat 一例，客户端只看到一条回复、收到合并后的全文与一个正常结束；旧账号的状态只处理一次（401 复核标记一次、429 写一次
// 不升档的冷却，4xx 证据一行，坏号记忆不多记，5a），旧租约在新账号发送前已释放（-race 下同样核对）；第 2 次选号限定 Playground、排除旧账号；访问日志的
// 目标账号为新账号、attempts 记旧账号、recovery 含 switch，首事件时间、首个分块时间（生成速度从 alice 的第一个分块起算）与排队时长不被续写运行覆盖（alice 的
// 第 2 轮与新账号的第 0 轮各晚 300ms 才回，新账号取得租约时已过 300ms），回复指纹按整条回复累计；最终用量只算一次（各轮合并：旧账号交出续写状态时不发用量，
// 新账号交出的用量已含之前各轮，不再累计）；新租约照常标记 long-；“救援换号”一行在新账号选到后写一次
func TestLongResumeSwitchEndToEnd(t *testing.T) {
	replySum := sha256.Sum256([]byte("第一段，第二段，第三段。"))
	replyHash := hex.EncodeToString(replySum[:])[:12]
	for _, trailer := range []struct{ name, text, cause string }{
		{"401", resumeAuthTrailer, aistudio.ResumeCauseAuth},
		{"429", resumeQuotaTrailer, aistudio.ResumeCauseQuota},
	} {
		for _, endpoint := range longResumeEndpoints {
			t.Run(trailer.name+"/"+endpoint.name, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: []string{
					`[[` + longUsageTextFrame("第一段，", 100, 4) + `]]`,
					`[[` + longUsageTextFrame("第二段，", 200, 4) + `],` + trailer.text + `]`,
					longFrames("第三段。", 1, [3]int64{300, 5, 305}),
				}, delays: map[int]time.Duration{1: 300 * time.Millisecond, 2: 300 * time.Millisecond}}
				var overlap []string
				// active 为新账号发送时请求登记表里的活动请求数：旧的转发返回时不登记请求结束（defer 里的 finish 只在最后执行一次）
				active := -1
				var overlapMu sync.Mutex
				var service *trackedService
				service = resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, func(inner aistudio.ProtectedTransport) aistudio.ProtectedTransport {
					return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
						if request.AccountID == resumeTestBob {
							states := service.pool.CandidateStates([]string{resumeTestAlice, resumeTestBob}, testRuntimeModel)
							overlapMu.Lock()
							if states[resumeTestAlice].Active != 0 || states[resumeTestBob].Active != 1 {
								overlap = append(overlap, request.AccountID)
							}
							active = service.requests.count()
							overlapMu.Unlock()
						}
						return inner.DoProtected(ctx, request, rpc)
					})
				})
				terminal := countTerminalStates(t, service)
				upstream.pool = service.pool
				selections := resumeSelections(t, nil)
				baseline := generationGoroutineBaseline()
				code, body, entry := longResumeRun(t, service, nil, endpoint)
				// 无 goroutine 泄漏：旧尝试的解码 goroutine、旧转发与续写运行在请求结束后都已退出
				assertNoGenerationLeak(t, baseline)
				if code != http.StatusOK || protocolText(t, endpoint.name, body) != "第一段，第二段，第三段。" || strings.Count(body, endpoint.finish) != 1 {
					t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
				}
				singleReply(t, endpoint.name, body)
				if calls := upstream.accounts(); len(calls) != 3 || calls[0] != resumeTestAlice || calls[1] != resumeTestAlice || calls[2] != resumeTestBob {
					t.Fatalf("上游调用 %v: %v", calls, serviceLogMessages(service.requests))
				}
				if requests := upstream.requests; !strings.Contains(requests[2], "第一段，第二段，") || strings.Contains(requests[2], "第三段") {
					t.Fatalf("换号后的第 0 轮应直接是续写轮（带已写正文）: %s", requests[2])
				}
				if active := upstream.longOutputActive(); len(active) != 3 || !active[2] {
					t.Fatalf("新租约应照常标记 long-: %v", active)
				}
				overlapMu.Lock()
				if len(overlap) != 0 || active != 1 {
					t.Fatalf("新租约发送时旧租约还占着 %v，或请求已被登记为结束（活动请求 %d）", overlap, active)
				}
				overlapMu.Unlock()
				if states := terminal(); len(states) != 1 || states[0] != "completed" || progressLogged(service, "panic") {
					t.Fatalf("请求应只登记一次结束（completed）: %v: %v", states, serviceLogMessages(service.requests))
				}
				got := selections()
				if len(got) != 2 || !got[0].PlaygroundFirst || !got[1].PlaygroundOnly || got[1].BuildOnly ||
					len(got[1].ExcludedAccountIDs) != 1 || got[1].ExcludedAccountIDs[0] != resumeTestAlice {
					t.Fatalf("选号条件 = %+v", got)
				}
				if entry.Account != resumeTestBob || len(entry.Attempts) != 1 || entry.Attempts[0].Account != resumeTestAlice ||
					!strings.Contains(entry.Attempts[0].Error, trailer.cause) || entry.Recovery != "recovered:interrupted,switch" || entry.FinishReason != "stop" ||
					entry.OutBytes != int64(len("第一段，第二段，第三段。")) || entry.ReplyHash != replyHash || !entry.Delivered {
					t.Fatalf("访问日志 = account %q attempts %+v recovery %q finish %q out %d hash %q", entry.Account, entry.Attempts, entry.Recovery,
						entry.FinishReason, entry.OutBytes, entry.ReplyHash)
				}
				if entry.FirstEvent <= 0 || entry.FirstEvent >= 300*time.Millisecond {
					t.Fatalf("首事件时间 = %s（应为 alice 的首事件，不被新账号覆盖）", entry.FirstEvent)
				}
				if entry.FirstOutput <= 0 || entry.FirstOutput >= 300*time.Millisecond || entry.QueueWait >= 300*time.Millisecond {
					t.Fatalf("首个分块时间 = %s、排队时长 = %s（应为 alice 的，不被续写运行覆盖或清掉）", entry.FirstOutput, entry.QueueWait)
				}
				if usage := entry.Usage; usage == nil || usage.InputTokens != 100 || usage.OutputTokens != 13 || usage.TotalTokens != 113 {
					t.Fatalf("最终用量 = %+v，期望各轮合并且只算一次（输入取第一轮 100、正文 4+4+5）", usage)
				}
				switchLine := "救援换号 | 第 2 轮 | 原账号=" + resumeTestAlice + " | 原因=" + trailer.cause + " | 已输出=" +
					itoa(int64(len("第一段，第二段，"))) + " 字节 | 新账号=" + resumeTestBob
				if progressCount(service, switchLine) != 1 || progressCount(service, "自动续写 | 第 2 轮因账号失败准备换号接着写") != 1 ||
					progressLogged(service, "未救回") || progressLogged(service, "未及时结束") || progressLogged(service, "救援换号 | 未换成") {
					t.Fatalf("换号的日志不对: %v", serviceLogMessages(service.requests))
				}
				if progressCount(service, "上游返回 4xx") != 1 || progressCount(service, "| 自动续写第 2 轮") != 1 {
					t.Fatalf("4xx 证据应只写一行: %v", serviceLogMessages(service.requests))
				}
				if trailer.text == resumeQuotaTrailer {
					if runtimeLogCount(service, "账号冷却 |") != 1 || runtimeLogCount(service, "第 2 档") != 0 || service.workers.badAccountMemory().bad(resumeTestAlice) {
						t.Fatalf("429 应只写一次不升档的冷却、坏号记忆不多记: %v", serviceLogMessages(service.requests))
					}
				} else if runtimeLogCount(service, "账号冷却 |") != 0 || runtimeLogCount(service, "账号需要登录") != 1 {
					t.Fatalf("401 不写额度冷却、登录失效只标记一次: %v", serviceLogMessages(service.requests))
				}
			})
		}
	}
}

// generationGoroutineFrames 为生成链路的函数：栈里（含 created by 一行）带其中之一的 goroutine 算作这条链路的 goroutine
var generationGoroutineFrames = []string{
	"generateWithRetry", "generateForModel", "forwardEvents", "drainAttemptEvents", "watchRelayIdle", "decodeRounds", "aistudio.(*Client).Generate",
}

// generationGoroutines 返回栈里带生成链路帧的 goroutine 数与它们的栈
func generationGoroutines() (int, string) {
	var buffer bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buffer, 2)
	var hits []string
	for _, block := range strings.Split(buffer.String(), "\n\n") {
		for _, frame := range generationGoroutineFrames {
			if strings.Contains(block, frame) {
				hits = append(hits, block)
				break
			}
		}
	}
	return len(hits), strings.Join(hits, "\n\n")
}

// generationGoroutineBaseline 等之前的测试留下的生成链路 goroutine 退出（最多 1 秒），返回剩下的个数作为基线
func generationGoroutineBaseline() int {
	count, _ := generationGoroutines()
	for deadline := time.Now().Add(time.Second); count > 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		count, _ = generationGoroutines()
	}
	return count
}

// assertNoGenerationLeak 请求结束后限时（2 秒）等生成链路的 goroutine 回到基线以下（无泄漏：旧尝试的解码 goroutine、旧转发、续写运行都已退出），超时则失败
func assertNoGenerationLeak(t *testing.T, baseline int) {
	t.Helper()
	count, stacks := generationGoroutines()
	for deadline := time.Now().Add(2 * time.Second); count > baseline && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		count, stacks = generationGoroutines()
	}
	if count > baseline {
		t.Fatalf("请求结束后遗留 %d 个生成链路 goroutine（基线 %d）:\n%s", count, baseline, stacks)
	}
}

// countTerminalStates 订阅请求登记表，返回各次登记的最终状态（completed、failed、cancelled，按先后）
func countTerminalStates(t *testing.T, service *trackedService) func() []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events := service.requests.activateSubscriber(service.requests.subscribe(ctx), nil, nil)
	var mu sync.Mutex
	var states []string
	go func() {
		for event := range events {
			request, ok := event.Data.(api.AdminRequest)
			if event.Type != "request" || !ok {
				continue
			}
			switch request.State {
			case "completed", "failed", "cancelled":
				mu.Lock()
				states = append(states, request.State)
				mu.Unlock()
			}
		}
	}()
	return func() []string {
		// 登记表的事件异步送达：等一小会儿再取
		waitUntil(time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(states) > 0
		})
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), states...)
	}
}

// TestLongResumeSwitchClientGone 换号等待（续写运行选号）期间客户端断开：不再向新账号发送，事件流限时关闭，请求只登记一次结束（cancelled），两个账号的
// 租约都已释放，没有遗留的生成链路 goroutine（旧转发返回时不取消请求、不关闭事件流，收尾全由续写运行按客户端断开处理一次）
func TestLongResumeSwitchClientGone(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	clientCtx, clientCancel := context.WithCancel(context.Background())
	defer clientCancel()
	resumeSelections(t, func(index int, selection aistudio.AccountSelection) error {
		if index == 1 {
			// 续写运行的选号：客户端在这时断开
			clientCancel()
			time.Sleep(50 * time.Millisecond)
		}
		return nil
	})
	request := aistudio.GenerateRequest{
		ID: "req-relay-client-gone", Model: testRuntimeModel, Stream: true, LongOutput: true,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(clientCtx, 20*time.Second)
	defer requestCancel()
	terminal := countTerminalStates(t, service)
	baseline := generationGoroutineBaseline()
	events := make(chan aistudio.Event, 64)
	service.requests.start(clientCtx, request, requestCancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.generateWithRetry(clientCtx, requestCtx, requestCancel, time.Now(), request, "", events, newGenerationDiagnostics(request, "未发送"))
	}()
	text := ""
	timeout := time.After(10 * time.Second)
	for open := true; open; {
		select {
		case event, ok := <-events:
			if open = ok; ok && event.Kind == aistudio.EventText {
				text += event.Text
			}
		case <-timeout:
			t.Fatalf("客户端断开后事件流没有关闭: %v", serviceLogMessages(service.requests))
		}
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("客户端断开后生成没有返回: %v", serviceLogMessages(service.requests))
	}
	if text != "第一段，第二段，" {
		t.Fatalf("断开前交出的正文 = %q", text)
	}
	if calls := upstream.accounts(); !slices.Equal(calls, []string{resumeTestAlice, resumeTestAlice}) {
		t.Fatalf("客户端断开后不应再向新账号发送: %v: %v", calls, serviceLogMessages(service.requests))
	}
	if states := terminal(); len(states) != 1 || states[0] != "cancelled" {
		t.Fatalf("请求应只登记一次结束（cancelled）: %v: %v", states, serviceLogMessages(service.requests))
	}
	got := service.pool.CandidateStates([]string{resumeTestAlice, resumeTestBob}, testRuntimeModel)
	if got[resumeTestAlice].Active != 0 || got[resumeTestBob].Active != 0 {
		t.Fatalf("租约未全部释放: %+v", got)
	}
	assertNoGenerationLeak(t, baseline)
}

// TestLongResumeSwitchEgressOnce 端口限流计数与出口观测只记一次（5a）：旧账号收到首事件时记过一次成功，换号时的 429 只按流内错误记一次裸限流、不计入
// 出口的其他失败；新账号接着写完再记一次成功
func TestLongResumeSwitchEgressOnce(t *testing.T) {
	for _, test := range []struct {
		name, trailer string
		bare          int
	}{
		{"429", resumeQuotaTrailer, 1},
		{"401", resumeAuthTrailer, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: resumeStreams(test.trailer)}
			service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
			service.egress = newEgressGuard(service.pool, service.requests)
			code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，第三段。" || entry.Account != resumeTestBob {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			if counts := egressTotals(service); counts.success != 2 || counts.other != 0 || counts.bare != test.bare {
				t.Fatalf("出口观测 = %+v，期望成功 2、其他失败 0、裸 429 %d", counts, test.bare)
			}
		})
	}
}

// TestLongResumeSwitchNoEscalate 出过字的账号不升档（5a）：alice 此前已有一次到期的连续限流第 1 档，已交出正文后的 429 换号时仍写第 1 档
func TestLongResumeSwitchNoEscalate(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	seedRateLimit(t, service, resumeTestAlice)
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，第三段。" || entry.Account != resumeTestBob {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if runtimeLogCount(service, "连续限流=第 1 档") != 1 || runtimeLogCount(service, "连续限流=第 2 档") != 0 {
		t.Fatalf("出过字的账号不应升档: %v", serviceLogMessages(service.requests))
	}
}

// TestLongResumeSwitchCoolingBeforeSend 发送救援轮前发现账号处于由 429 写入的额度类冷却（判定表第 14a 行）：换号接着写，新账号上原样重发这一轮；
// 拦下它的冷却不再写一次冷却、没有 4xx 证据（请求没有发到上游）
func TestLongResumeSwitchCoolingBeforeSend(t *testing.T) {
	cooling := &aistudio.AccountCoolingDownError{AccountID: resumeTestAlice, ModelID: testRuntimeModel, Until: time.Now().Add(time.Hour), Reason: aistudio.DailyQuotaKind + ": quota"}
	upstream := &longRuntimeUpstream{
		streams: []string{`[[` + longTextOnlyFrame("第一段，") + `]]`, "", longFrames("接着写完。", 1, [3]int64{300, 5, 305})},
		errs:    map[int]error{1: cooling},
	}
	service := antiTruncationProtocolService(t, upstream)
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，接着写完。" {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); len(calls) != 3 || calls[2] != resumeTestBob {
		t.Fatalf("上游调用 %v", calls)
	}
	if entry.Account != resumeTestBob || !strings.Contains(entry.Recovery, "switch") ||
		!progressLogged(service, "原因="+aistudio.ResumeCauseCooling) || runtimeLogCount(service, "账号冷却 |") != 0 || progressCount(service, "上游返回 4xx") != 0 {
		t.Fatalf("访问日志 %+v: %v", entry, serviceLogMessages(service.requests))
	}
}

// TestLongResumeSwitchDowngradeGuard 降级判定请求（这里把测试模型放进降级判定）遇 429 照常换号接着写（3.12.4），续写运行的转发重新接上降级判定（新租约）
func TestLongResumeSwitchDowngradeGuard(t *testing.T) {
	saved := conversationMemory
	conversationMemory = &downgradeMemory{entries: make(map[string][]downgradeMemoryEntry)}
	t.Cleanup(func() { conversationMemory = saved })
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	guard := config.DefaultDowngradeGuard()
	guard.Enabled, guard.Models = true, []string{testRuntimeModel}
	service.setDowngradeGuard(guard)
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，第三段。" {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); len(calls) != 3 || calls[2] != resumeTestBob || entry.Account != resumeTestBob || !strings.Contains(entry.Recovery, "switch") {
		t.Fatalf("上游调用 %v、访问日志 %+v", calls, entry)
	}
}

// TestLongResumeSwitchGivesUp 续写运行换不成（第 5 节第 7 步第 2 条）：号池里只剩 Build 能接（带续写状态的选号只在 Playground 上）、选号失败（号池里只有
// 原账号）、过载刹车拒绝（续写运行重新过一次刹车）、新账号没有已启动的 Worker（续写运行不等冷启动）时都不按错误结束：交出已写内容、标“没写完”
// （200 + length + provider_finish_reason=interrupted，流已开始，HTTP 状态不变），写 `救援换号 | 未换成：<原因>，交出已写内容` 与未救回的结果行；
// 账本目标账号为最后一个出过字的账号、recovery 为 partial 且含 switch，两个结尾形态按整条回复写（tail 为 open、tail_kind 为 comma）；
// 旧账号的状态只处理一次
func TestLongResumeSwitchGivesUp(t *testing.T) {
	for _, test := range []string{"只有 Build 能接", "选号失败", "过载刹车拒绝", "不等冷启动"} {
		t.Run(test, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
			accounts := []string{resumeTestAlice, resumeTestBob}
			if test == "选号失败" {
				accounts = accounts[:1]
			}
			service := resumeService(t, upstream, accounts, nil)
			if test == "过载刹车拒绝" {
				// alice 的转发开始时（首个事件已记过成功侧，免得“进行中的请求成功”随即解除），该模型在各分区都进入刹车：之后的续写运行在选号之前被拒绝
				var once sync.Once
				hook := func(string) {
					once.Do(func() {
						for _, partition := range []aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopePro, aistudio.PoolScopeUltra} {
							if _, tripped := service.overloadGuard().gate.Trip(gateKey{partition: partition, model: testRuntimeModel}, 1); !tripped {
								t.Errorf("分区 %v 没有进入刹车", partition)
							}
						}
					})
				}
				saved := forwardEventsPrologueHook.Swap(&hook)
				t.Cleanup(func() { forwardEventsPrologueHook.Store(saved) })
			}
			switch test {
			case "只有 Build 能接":
				resumeSelections(t, func(index int, selection aistudio.AccountSelection) error {
					if selection.PlaygroundOnly {
						return aistudio.ErrNoEligibleAccount
					}
					return nil
				})
			case "过载刹车拒绝":
				service.setOverloadSettings(1, time.Minute)
			case "不等冷启动":
				// bob 没有已启动的 Worker（能现场冷启动）：续写运行的选号只用已启动的 Worker，不现场冷启动 bob（最多为它发起一次后台扩容），交出已写内容
				t.Setenv("XDG_CACHE_HOME", t.TempDir())
				service.workers.accounts[resumeTestBob].worker = nil
				service.workers.accounts[resumeTestBob].warm.Store(false)
				service.workers.camoufox = "camoufox-test"
				service.workers.launch = func(ctx context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
					select {
					case <-time.After(50 * time.Millisecond):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					worker, _ := aistudio.NewStubWorker(accountID, 0)
					return worker, nil
				}
			}
			code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，" || strings.Count(body, `"finish_reason":"length"`) != 1 ||
				strings.Count(body, `"provider_finish_reason":"interrupted"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			singleReply(t, "chat-stream", body)
			if calls := upstream.accounts(); len(calls) != 2 || calls[1] != resumeTestAlice {
				t.Fatalf("上游调用 %v（换不成时不应发往别的账号或 Build）: %v", calls, serviceLogMessages(service.requests))
			}
			if !progressLogged(service, "救援换号 | 未换成：") || !progressLogged(service, "，交出已写内容") || progressLogged(service, "救援换号 | 第 2 轮") ||
				!progressLogged(service, "抗截断 | 未救回，按 max_tokens 返回已写内容") {
				t.Fatalf("应写未换成与未救回: %v", serviceLogMessages(service.requests))
			}
			if test == "过载刹车拒绝" && !progressLogged(service, "模型过载刹车中，救援换号不发往上游，交出已写内容") {
				t.Fatalf("刹车拒绝应写明交出已写内容: %v", serviceLogMessages(service.requests))
			}
			// 实际交出已写内容（200）：选号、额度与过载的结束行都不写对外返回错误的结尾
			for _, wrong := range []string{"立即返回 429", "返回 503", "记为不可用", "按 503 返回"} {
				if progressLogged(service, wrong) {
					t.Fatalf("时间线不应写“%s”: %v", wrong, serviceLogMessages(service.requests))
				}
			}
			if progressCount(service, "上游返回 4xx") != 1 || runtimeLogCount(service, "账号冷却 |") != 1 {
				t.Fatalf("账号状态只处理一次: %v", serviceLogMessages(service.requests))
			}
			if entry.Account != resumeTestAlice || entry.Recovery != "partial:interrupted,switch" || entry.FinishReason != "max_tokens" || !entry.Delivered ||
				entry.OutBytes != int64(len("第一段，第二段，")) || entry.Usage == nil || len(entry.ReplyHash) != 12 || entry.Status != http.StatusOK ||
				len(entry.Attempts) != 1 || entry.Attempts[0].Account != resumeTestAlice || entry.Tail != "open" || entry.TailKind != "comma" {
				t.Fatalf("访问日志 = %+v", entry)
			}
		})
	}
}

// TestLongResumeSwitchLimits 次数（第 5 节第 7 步第 2、4 条，3.12.3）：long- 的续写运行只试一个新账号——新账号第 0 轮发送就 429 时计一次换号，次数没用完时
// 再开一次续写运行（换到第三个账号写完）；换号 2 次后又是 429、新账号又 429 而次数已用完时都按第 14 行体面结束（200 + length）
func TestLongResumeSwitchLimits(t *testing.T) {
	carol := "carol@example.com"
	accounts := []string{resumeTestAlice, resumeTestBob, carol}
	cut := func(text, trailer string) string {
		return `[[` + longTextOnlyFrame(text) + `],` + trailer + `]`
	}
	for _, test := range []struct {
		name     string
		streams  []string
		errs     map[int]error
		text     string
		finish   string
		lines    int
		account  string
		attempts []string
	}{
		{name: "换号 2 次后又是 429", streams: []string{cut("一，", resumeQuotaTrailer), cut("二，", resumeQuotaTrailer), cut("三，", resumeQuotaTrailer)},
			text: "一，二，三，", finish: "length", lines: 2, account: carol, attempts: []string{resumeTestAlice, resumeTestBob}},
		{name: "新账号又 429 再开一次续写运行", streams: []string{cut("一，", resumeQuotaTrailer), "", longFrames("接着写完。", 1, [3]int64{300, 5, 305})},
			errs: map[int]error{1: quotaRPC()}, text: "一，接着写完。", finish: "stop", lines: 2, account: carol, attempts: []string{resumeTestAlice, resumeTestBob}},
		{name: "新账号又 429 次数已用完", streams: []string{cut("一，", resumeQuotaTrailer), "", ""},
			errs: map[int]error{1: quotaRPC(), 2: quotaRPC()}, text: "一，", finish: "length", lines: 2, account: carol, attempts: []string{resumeTestAlice, resumeTestBob}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: test.streams, errs: test.errs}
			service := resumeService(t, upstream, accounts, nil)
			selections := resumeSelections(t, nil)
			code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != test.text || strings.Count(body, `"finish_reason":"`+test.finish+`"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			singleReply(t, "chat-stream", body)
			calls := upstream.accounts()
			if len(calls) != 3 || calls[0] == calls[1] || calls[1] == calls[2] || calls[0] == calls[2] {
				t.Fatalf("上游调用 %v: %v", calls, serviceLogMessages(service.requests))
			}
			got := selections()
			if len(got) != 3 || len(got[2].ExcludedAccountIDs) != 2 || !got[2].PlaygroundOnly {
				t.Fatalf("每次续写运行只选一次号、排除之前的账号: %+v", got)
			}
			if progressCount(service, "救援换号 | 第") != test.lines || strings.Count(entry.Recovery, "switch") != 2 {
				t.Fatalf("换号行 %d 条、recovery %q: %v", progressCount(service, "救援换号 | 第"), entry.Recovery, serviceLogMessages(service.requests))
			}
			if entry.Account != test.account || len(entry.Attempts) != len(test.attempts) {
				t.Fatalf("访问日志 = account %q attempts %+v", entry.Account, entry.Attempts)
			}
			for index, account := range test.attempts {
				if entry.Attempts[index].Account != account {
					t.Fatalf("attempts = %+v", entry.Attempts)
				}
			}
		})
	}
}

// TestLongResumeSwitchNewAccountTimeout 续写运行的新账号在交出首个事件之前因不换号的错误失败（这里是首事件超时）时不换到第三个账号（3.12.3：long- 的
// 一次续写运行只试一个新账号；换号只针对 429/401）：交出已写内容、标“没写完”（200 + length + provider_finish_reason=interrupted），访问日志的目标账号为
// 最后一个出过字的账号
func TestLongResumeSwitchNewAccountTimeout(t *testing.T) {
	carol := "carol@example.com"
	streams := append(resumeStreams(resumeQuotaTrailer), longFrames("不应再发。", 1, [3]int64{300, 5, 305}))
	upstream := &longRuntimeUpstream{streams: streams, delays: map[int]time.Duration{2: 3 * time.Second}}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob, carol}, nil)
	service.firstEventTimeout.Store(int64(200 * time.Millisecond))
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，" || strings.Count(body, `"finish_reason":"length"`) != 1 ||
		strings.Count(body, `"provider_finish_reason":"interrupted"`) != 1 {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	singleReply(t, "chat-stream", body)
	if calls := upstream.accounts(); !slices.Equal(calls, []string{resumeTestAlice, resumeTestAlice, resumeTestBob}) {
		t.Fatalf("上游调用 %v（新账号首事件超时后不应换到第三个账号）: %v", calls, serviceLogMessages(service.requests))
	}
	if progressCount(service, "救援换号 | 第 2 轮") != 1 || !progressLogged(service, "救援换号 | 未换成：") {
		t.Fatalf("应换到 bob 一次、之后写未换成: %v", serviceLogMessages(service.requests))
	}
	if entry.Account != resumeTestAlice || entry.Recovery != "partial:interrupted,switch" || entry.FinishReason != "max_tokens" {
		t.Fatalf("访问日志 = account %q recovery %q finish %q", entry.Account, entry.Recovery, entry.FinishReason)
	}
}

// TestLongResumeSwitchFirstEventClock 续写运行的首事件超时与普通尝试同一口径（docs/anti-truncation.md 3.12.6 at7b“FIRST_EVENT_TIMEOUT 照常”）：带续写状态的
// Generate 在同步部分不发送，第 0 轮由续写循环等号池准入、准备 WAA proof 后才发出，计时从向上游发送时起（号池准入与 proof 不计入），不从拿到事件流时起。
// FIRST_EVENT_TIMEOUT=200ms，被测账号报告准备 WAA proof 之后先等 300ms 才发出、发出后立即返回：普通 long- 尝试（只有 alice）与续写运行（alice 写出后
// 流尾 429，换到 bob）都照常写完，不写首事件超时、不写“未换成”。发出之后迟迟不回时续写运行仍按首事件超时结束见 TestLongResumeSwitchNewAccountTimeout
func TestLongResumeSwitchFirstEventClock(t *testing.T) {
	for _, test := range []struct {
		name     string
		streams  []string
		accounts []string
		slow     string
		text     string
		calls    []string
	}{
		{"普通尝试", []string{longFrames("一次写完。", 1, [3]int64{300, 5, 305})}, []string{resumeTestAlice}, resumeTestAlice, "一次写完。",
			[]string{resumeTestAlice}},
		{"续写运行", resumeStreams(resumeQuotaTrailer), []string{resumeTestAlice, resumeTestBob}, resumeTestBob, "第一段，第二段，第三段。",
			[]string{resumeTestAlice, resumeTestAlice, resumeTestBob}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: test.streams}
			service := resumeService(t, upstream, test.accounts, func(inner aistudio.ProtectedTransport) aistudio.ProtectedTransport {
				return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
					if request.AccountID == test.slow {
						// 准备 WAA proof（向上游发送之前）：假上游随后照 WorkerProtectedTransport 的顺序报告向上游发送
						aistudio.ReportRequestPhaseForTest(ctx, aistudio.RequestPhasePreparingWAA)
						select {
						case <-time.After(300 * time.Millisecond):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return inner.DoProtected(ctx, request, rpc)
				})
			})
			service.firstEventTimeout.Store(int64(200 * time.Millisecond))
			code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != test.text || strings.Count(body, `"finish_reason":"stop"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			singleReply(t, "chat-stream", body)
			if calls := upstream.accounts(); !slices.Equal(calls, test.calls) {
				t.Fatalf("上游调用 %v: %v", calls, serviceLogMessages(service.requests))
			}
			if progressLogged(service, "上游首事件超时") || progressLogged(service, "救援换号 | 未换成") {
				t.Fatalf("准备 WAA proof 的时间不应计入首事件超时: %v", serviceLogMessages(service.requests))
			}
			if entry.Account != test.slow || entry.FinishReason != "stop" {
				t.Fatalf("访问日志 = account %q recovery %q finish %q", entry.Account, entry.Recovery, entry.FinishReason)
			}
		})
	}
}

// TestLongResumeSwitchCeiling 续写运行与每请求 8 个不同账号上限同时生效（第 5 节第 7 步第 4 条，先到先停）：首事件前依次在 7 个账号上失败（4 次每日额度
// 429、2 次 500、1 次 401，都没到各自的上限），第 8 个账号写出后流尾 401。这时生成服务的 2 次救援换号、登录失效换号上限都还没用完，第 9 个账号也可用，
// 但本请求已试过 8 个不同账号：不再开续写运行，交出已写内容、标“没写完”（200 + length），第 9 个账号从未被调用
func TestLongResumeSwitchCeiling(t *testing.T) {
	var accounts []string
	for index := 1; index <= generateSwitchCeiling+1; index++ {
		accounts = append(accounts, fmt.Sprintf("a%d@example.com", index))
	}
	server := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "Internal error encountered."}
	auth := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusUnauthorized, Code: 16, Message: "Request had invalid authentication credentials"}
	daily := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message: "You exceeded your current quota, please check your plan and billing details."}
	upstream := &longRuntimeUpstream{
		streams: []string{"", "", "", "", "", "", "",
			`[[` + longTextOnlyFrame("第一段，") + `]]`,
			`[[` + longTextOnlyFrame("第二段，") + `],` + resumeAuthTrailer + `]`,
			longFrames("不应再发。", 1, [3]int64{300, 5, 305}),
		},
		errs: map[int]error{0: daily, 1: daily, 2: daily, 3: daily, 4: server, 5: server, 6: auth},
	}
	service := resumeService(t, upstream, accounts, nil)
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，" || strings.Count(body, `"finish_reason":"length"`) != 1 ||
		strings.Count(body, `"provider_finish_reason":"interrupted"`) != 1 {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	singleReply(t, "chat-stream", body)
	calls := upstream.accounts()
	distinct := map[string]bool{}
	for _, call := range calls {
		distinct[call] = true
	}
	if len(calls) != generateSwitchCeiling+1 || len(distinct) != generateSwitchCeiling || calls[generateSwitchCeiling-1] != calls[generateSwitchCeiling] {
		t.Fatalf("上游调用 %v（试过 %d 个不同账号，不应再换到第 %d 个）: %v", calls, len(distinct), generateSwitchCeiling+1, serviceLogMessages(service.requests))
	}
	if progressLogged(service, "救援换号 | 第") || progressCountAll(service, "救援换号 | 未换成：", "每请求换号上限") != 1 {
		t.Fatalf("应按“每请求换号上限”写未换成、不写换号行: %v", serviceLogMessages(service.requests))
	}
	if entry.Account != calls[generateSwitchCeiling] || entry.Recovery != "partial:interrupted,switch" || entry.FinishReason != "max_tokens" {
		t.Fatalf("访问日志 = account %q recovery %q finish %q", entry.Account, entry.Recovery, entry.FinishReason)
	}
}

// TestLongResumeSwitchLimitsCarry 续写运行与首事件前的换号共用每请求的登录失效换号上限与额度换号上限（第 5 节第 7 步第 4 条，先到先停）：alice 首事件前
// 401（或裸 429）换到 bob，bob 写出后流尾 401/429 换到 carol，carol 写出后又是 401/429。这时生成服务的 2 次救援换号还没用完、dave 也可用，但本请求的登录
// 失效换号（第 3 次登录失效，上限 2 次换号）或限流类额度换号（第 3 次限流，上限 2 次）已用完：不再换号，交出已写内容、标“没写完”
func TestLongResumeSwitchLimitsCarry(t *testing.T) {
	carol, dave := "carol@example.com", "dave@example.com"
	for _, test := range []struct {
		name    string
		first   error
		trailer string
		reason  string
	}{
		{"401", &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusUnauthorized, Code: 16, Message: "Request had invalid authentication credentials"},
			resumeAuthTrailer, "登录失效换号已达上限"},
		{"429", quotaRPC(), resumeQuotaTrailer, "额度换号已达上限"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: []string{"",
				`[[` + longTextOnlyFrame("第一段，") + `]]`,
				`[[` + longTextOnlyFrame("第二段，") + `],` + test.trailer + `]`,
				`[[` + longTextOnlyFrame("第三段，") + `],` + test.trailer + `]`,
				longFrames("不应再发。", 1, [3]int64{300, 5, 305}),
			}, errs: map[int]error{0: test.first}}
			service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob, carol, dave}, nil)
			code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，第三段，" || strings.Count(body, `"finish_reason":"length"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			singleReply(t, "chat-stream", body)
			if calls := upstream.accounts(); !slices.Equal(calls, []string{resumeTestAlice, resumeTestBob, resumeTestBob, carol}) {
				t.Fatalf("上游调用 %v（每请求的换号上限已到，不应换到 dave）: %v", calls, serviceLogMessages(service.requests))
			}
			if progressCount(service, "救援换号 | 第") != 1 || progressCountAll(service, "救援换号 | 未换成：", test.reason) != 1 {
				t.Fatalf("应换到 carol 一次、之后按“%s”写未换成: %v", test.reason, serviceLogMessages(service.requests))
			}
			// switch 按交出续写状态记（与换不成时相同）：bob、carol 各交出一次
			if entry.Account != carol || entry.Recovery != "partial:interrupted,switch,switch" {
				t.Fatalf("访问日志 = account %q recovery %q", entry.Account, entry.Recovery)
			}
		})
	}
}

// relayUploadService 包住真实 Client，模拟 Playground 把内联附件上传到租约账号的 Drive：改写成那个账号的文件引用（drive-of-<账号名>），记下上传到的账号
type relayUploadService struct {
	aistudio.Service
	mu      sync.Mutex
	uploads []string
}

func (service *relayUploadService) UploadInlineMediaToLease(
	_ context.Context, lease *aistudio.AccountLease, contents []aistudio.Content, temporary *aistudio.TemporaryFileCopies,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	account := lease.Account().ID
	service.mu.Lock()
	service.uploads = append(service.uploads, account)
	service.mu.Unlock()
	rewritten := make([]aistudio.Content, len(contents))
	for index, content := range contents {
		rewritten[index] = content
		rewritten[index].Parts = append([]aistudio.Part(nil), content.Parts...)
		for partIndex := range rewritten[index].Parts {
			part := &rewritten[index].Parts[partIndex]
			if part.InlineData != nil {
				part.File = &aistudio.FileRef{ID: "drive-of-" + strings.Split(account, "@")[0], Name: "inline-media-1", MIME: part.InlineData.MIME}
				part.InlineData = nil
			}
		}
	}
	return rewritten, temporary, nil
}

func (service *relayUploadService) uploaded() []string {
	service.mu.Lock()
	defer service.mu.Unlock()
	return slices.Clone(service.uploads)
}

// TestLongResumeSwitchInlineMedia 带内联附件（图片）的 long- 请求救援换号：Playground 上非 Interaction 模型的尝试把内联附件上传到租约账号的 Drive、改写成
// 那个账号的临时副本引用，旧转发返回时副本已清理。续写运行用尝试之前的原始内容，在新账号上自己再上传一次，续写轮里只有新账号的文件引用，没有之前账号的；
// 新账号还没交出首个事件就又 429、再开一次续写运行时同样（第三个账号自己上传）
func TestLongResumeSwitchInlineMedia(t *testing.T) {
	carol := "carol@example.com"
	for _, test := range []struct {
		name     string
		streams  []string
		errs     map[int]error
		accounts []string
	}{
		{name: "流内换号", streams: resumeStreams(resumeQuotaTrailer), accounts: []string{resumeTestAlice, resumeTestBob}},
		{name: "新账号又 429 再开一次续写运行",
			streams: []string{`[[` + longTextOnlyFrame("第一段，") + `]]`, `[[` + longTextOnlyFrame("第二段，") + `],` + resumeQuotaTrailer + `]`, "",
				longFrames("第三段。", 1, [3]int64{300, 5, 305})},
			errs: map[int]error{2: quotaRPC()}, accounts: []string{resumeTestAlice, resumeTestBob, carol}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: test.streams, errs: test.errs}
			service := resumeService(t, upstream, test.accounts, nil)
			uploader := &relayUploadService{Service: service.service}
			service.service = uploader
			endpoint := longResumeEndpoint{"chat-stream", "/v1/chat/completions",
				`{"model":"long-test-model","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi"},` +
					`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`,
				`"finish_reason":"stop"`}
			code, body, entry := longResumeRun(t, service, nil, endpoint)
			upstream.mu.Lock()
			requests := slices.Clone(upstream.requests)
			calls := slices.Clone(upstream.calls)
			upstream.mu.Unlock()
			last := calls[len(calls)-1]
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，第三段。" || entry.Account != last || len(calls) != len(test.accounts)+1 {
				t.Fatalf("状态 %d account %q calls %v: %s: %v", code, entry.Account, calls, body, serviceLogMessages(service.requests))
			}
			// 每个选到的账号各上传一次，最后一次是写完的账号（续写运行选号的先后不固定，按账号集合比较）
			if got := uploader.uploaded(); len(got) != len(test.accounts) || got[0] != resumeTestAlice || got[len(got)-1] != last || !sameAccounts(got, test.accounts) {
				t.Fatalf("上传到的账号 = %v，期望 %v 各一次", got, test.accounts)
			}
			final := requests[len(requests)-1]
			if !strings.Contains(requests[0], "drive-of-alice") || !strings.Contains(final, "drive-of-"+strings.Split(last, "@")[0]) {
				t.Fatalf("各次发送的账号 %v；最后一个账号的续写轮应带它自己的文件引用", calls)
			}
			for _, account := range test.accounts {
				if account != last && strings.Contains(final, "drive-of-"+strings.Split(account, "@")[0]) {
					t.Fatalf("最后一个账号 %s 的续写轮带着之前账号 %s 已清理的文件引用", last, account)
				}
			}
		})
	}
}

// sameAccounts 判断两组账号（不计先后）相同
func sameAccounts(left, right []string) bool {
	a, b := slices.Clone(left), slices.Clone(right)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// TestLongResumeSwitchNoModelFallback 续写运行不改用其他模型（MODEL_FALLBACKS，第 5 节第 7 步第 5 条）：新账号第 0 轮也 429、再没有可换的账号时，交出
// 已写内容而不是改用其他模型接着写
func TestLongResumeSwitchNoModelFallback(t *testing.T) {
	const target = "fallback-target-model"
	upstream := &longRuntimeUpstream{
		streams: []string{`[[` + longTextOnlyFrame("第一段，") + `],` + resumeQuotaTrailer + `]`, "", ""},
		errs:    map[int]error{1: quotaRPC()},
	}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	models := []aistudio.Model{
		{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: target, Name: target, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	for _, account := range []string{resumeTestAlice, resumeTestBob} {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	service.setModelFallbacks(testRuntimeModel+"="+target, "all")
	code, body, _ := longResumeRun(t, service, nil, longResumeChatStream)
	if progressLogged(service, "MODEL_FALLBACKS") || code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，" ||
		len(upstream.accounts()) != 2 || !progressLogged(service, "救援换号 | 未换成：") {
		t.Fatalf("续写运行不应改用其他模型：状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
}

// TestLongResumeSwitchFallbackTargetBraked 原请求是 MODEL_FALLBACKS 改用过来的目标模型（源模型在全部账号上冷却）时，续写运行照样带着改用进度，被过载刹车
// 拒绝时仍按续写运行的口径写（模型过载刹车中，救援换号不发往上游，交出已写内容），不按目标模型的“记为不可用”写、不再试下一个目标：交出已写内容、标“没写完”
func TestLongResumeSwitchFallbackTargetBraked(t *testing.T) {
	const source = "fallback-source-model"
	accounts := []string{resumeTestAlice, resumeTestBob}
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, accounts, nil)
	models := []aistudio.Model{
		{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: source, Name: source, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	service.setModelFallbacks(source+"="+testRuntimeModel, config.ModelFallbackScopeAll)
	coolAll(t, service.pool, source, 3*time.Hour, accounts...)
	service.setOverloadSettings(1, time.Minute)
	// 目标模型的转发开始时（首个事件已记过成功侧），它在各分区都进入刹车：之后的续写运行在选号之前被拒绝
	var once sync.Once
	hook := func(string) {
		once.Do(func() {
			for _, partition := range []aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopePro, aistudio.PoolScopeUltra} {
				if _, tripped := service.overloadGuard().gate.Trip(gateKey{partition: partition, model: testRuntimeModel}, 1); !tripped {
					t.Errorf("分区 %v 没有进入刹车", partition)
				}
			}
		})
	}
	saved := forwardEventsPrologueHook.Swap(&hook)
	t.Cleanup(func() { forwardEventsPrologueHook.Store(saved) })
	endpoint := longResumeEndpoint{"chat-stream", "/v1/chat/completions",
		`{"model":"long-` + source + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`, `"finish_reason":"stop"`}
	code, body, entry := longResumeRun(t, service, nil, endpoint)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，" || strings.Count(body, `"finish_reason":"length"`) != 1 ||
		strings.Count(body, `"provider_finish_reason":"interrupted"`) != 1 {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); !slices.Equal(calls, []string{resumeTestAlice, resumeTestAlice}) {
		t.Fatalf("上游调用 %v: %v", calls, serviceLogMessages(service.requests))
	}
	if !progressLogged(service, "按 MODEL_FALLBACKS 改用 "+testRuntimeModel) || !progressLogged(service, "模型过载刹车中，救援换号不发往上游，交出已写内容") ||
		progressLogged(service, "记为不可用") || progressLogged(service, "返回 503") || !progressLogged(service, "救援换号 | 未换成：") {
		t.Fatalf("续写运行被刹车拒绝应按续写运行的口径写: %v", serviceLogMessages(service.requests))
	}
	if entry.Account != resumeTestAlice || entry.Recovery != "partial:interrupted,switch" {
		t.Fatalf("访问日志 = account %q recovery %q", entry.Account, entry.Recovery)
	}
}

// TestLongResumeSwitchNotAllowed 不换号（第 5 节第 7 步第 3 条、安全必测第 6、11 条）：指定账号的 429、403、504（同账号续写 1 轮救回）、过载、上游拦截之后的 429（不在刚报错的
// 账号上续写，按错误体面结束）、MALFORMED_RESPONSE 之后的 429，发送救援轮前账号处于需要验证账号的冷却或单模型 403 阶梯冷却：照原来结束（交出已写内容），不换号、不写“救援换号”、
// recovery 不含 switch。带已上传文件、借自补充池的跨号池账号的规则与接线见 TestResumeSwitchAllowedRule、TestLongResumeSwitchFlagWiring（各有一例经
// generateWithRetry 断言这次尝试的请求不允许换号）
func TestLongResumeSwitchNotAllowed(t *testing.T) {
	until := time.Now().Add(time.Hour)
	first := `[[` + longTextOnlyFrame("第一段，") + `]]`
	for _, test := range []struct {
		name    string
		streams []string
		errs    map[int]error
		pinned  bool
		text    string
		finish  string
	}{
		{name: "指定账号的 429", streams: resumeStreams(resumeQuotaTrailer), pinned: true, text: "第一段，第二段，", finish: "length"},
		{name: "403", streams: resumeStreams(`[7,"The caller does not have permission"]`), text: "第一段，第二段，", finish: "length"},
		{name: "504", streams: resumeStreams(`[4,"Deadline expired before operation could complete."]`), text: "第一段，第二段，第三段。", finish: "stop"},
		{name: "过载", streams: resumeStreams(`[14,"The model is overloaded."]`), text: "第一段，第二段，", finish: "length"},
		{name: "明确拦截之后的 429", streams: []string{first, `[[` + longTextOnlyFrame("第二段，") + `,` + appNamedFinishFrame("SAFETY") + `],` + resumeQuotaTrailer + `]`},
			text: "第一段，第二段，", finish: "length"},
		{name: "MALFORMED_RESPONSE 之后的 429", streams: []string{first, `[[` + longTextOnlyFrame("第二段，") + `,` + appNamedFinishFrame("MALFORMED_RESPONSE") + `],` + resumeQuotaTrailer + `]`},
			text: "第一段，第二段，", finish: "length"},
		{name: "需要验证账号的冷却", streams: []string{first, ""},
			errs: map[int]error{1: &aistudio.AccountCoolingDownError{AccountID: resumeTestAlice, ModelID: testRuntimeModel, Until: until, Reason: aistudio.ModelVerifyRequiredReason}},
			text: "第一段，", finish: "length"},
		{name: "单模型 403 阶梯冷却", streams: []string{first, ""},
			errs: map[int]error{1: &aistudio.AccountCoolingDownError{AccountID: resumeTestAlice, ModelID: testRuntimeModel, Until: until, Reason: aistudio.ForbiddenModelReasonPrefix + "denied"}},
			text: "第一段，", finish: "length"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: test.streams, errs: test.errs}
			service := antiTruncationProtocolService(t, upstream)
			var generate aistudio.Service = service
			if test.pinned {
				generate = pinnedAccountService{service, resumeTestAlice}
			}
			code, body, entry := longResumeRun(t, service, generate, longResumeChatStream)
			if code != http.StatusOK || protocolText(t, "chat-stream", body) != test.text || strings.Count(body, `"finish_reason":"`+test.finish+`"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			for _, call := range upstream.accounts() {
				if call != resumeTestAlice {
					t.Fatalf("不应换号: %v", upstream.accounts())
				}
			}
			if progressLogged(service, "救援换号") || progressLogged(service, "准备换号") || strings.Contains(entry.Recovery, "switch") || entry.Account != resumeTestAlice {
				t.Fatalf("不应换号: recovery %q account %q: %v", entry.Recovery, entry.Account, serviceLogMessages(service.requests))
			}
		})
	}
}

// appNamedFinishFrame 为结束原因写成名称的完成帧（如 "SAFETY"），带用量
func appNamedFinishFrame(name string) string {
	quoted, _ := json.Marshal(name)
	return `[[[null,` + string(quoted) + `]],null,[10,5,15]]`
}

// TestLongResumeSwitchSameCauseCarries 同因护栏换号后接着算（5b）：换号之前已用过 MALFORMED_RESPONSE 续写（每请求最多 1 轮），换号后新账号又以
// MALFORMED_RESPONSE 结束时不再续写，按“没写完”结束（provider_finish_reason=malformed_response），新账号只发一轮
func TestLongResumeSwitchSameCauseCarries(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: []string{
		`[[` + longTextOnlyFrame("第一段，") + `,` + appNamedFinishFrame("MALFORMED_RESPONSE") + `]]`,
		`[[` + longTextOnlyFrame("第二段，") + `],` + resumeQuotaTrailer + `]`,
		`[[` + longTextOnlyFrame("第三段，") + `,` + appNamedFinishFrame("MALFORMED_RESPONSE") + `]]`,
		longFrames("不应再发。", 1, [3]int64{300, 5, 305}),
	}, literal: true}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != "第一段，第二段，第三段，" || strings.Count(body, `"finish_reason":"length"`) != 1 ||
		strings.Count(body, `"provider_finish_reason":"malformed_response"`) != 1 {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); len(calls) != 3 || calls[2] != resumeTestBob {
		t.Fatalf("上游调用 %v（换号后不应再续写 MALFORMED_RESPONSE）: %v", calls, serviceLogMessages(service.requests))
	}
	if entry.Account != resumeTestBob || !strings.Contains(entry.Recovery, "switch") {
		t.Fatalf("访问日志 %+v", entry)
	}
}

// TestLongResumeSwitchQuietCarries 续写运行里上游静默照常接续（第 5 步）：本请求早已有正文，新账号的第 0 轮写出一段后停住时，续写模式的转发同样按 90 秒
// （这里调成 200ms）的静默只结束这一轮、在新账号上断点续写写完。第 0 轮只来了一段思考就停住时，续写轮的思考不交给客户端（后续轮次丢掉思考），新账号还没有
// 首个事件，由续写运行的首事件看守（watchRelayIdle）按上游活动同样满一个静默阈值就结束这一轮（不等首事件后空闲期限），这一轮没有写出正文，在新账号上把
// 同一轮原样再发一次写完。都不等 REQUEST_TIMEOUT；用时正好一个静默阈值（其余各轮在同一假时刻完成），静默写第 3 轮。
// 续写模式的转发从进入时起就查静默（不等这次转发的第一个正文事件）：续写运行交给转发的首个事件来自续写轮（思考已丢掉、开头经接缝处理），实际上是正文、
// 调用或结束事件，与从第一个正文事件起查结果相同，这里不另构造
func TestLongResumeSwitchQuietCarries(t *testing.T) {
	for _, test := range []struct {
		name, stalled, text, finish string
		accounts                    int
	}{
		{"正文后停住", `[[` + longTextOnlyFrame("第三段，") + `,`, "第一段，第二段，第三段，接着写完。", "stop", 4},
		{"只交出思考后停住", `[[` + quietThoughtFrame + `,`, "第一段，第二段，接着写完。", "stop", 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{`[[` + longTextOnlyFrame("第一段，") + `]]`, `[[` + longTextOnlyFrame("第二段，") + `],` + resumeQuotaTrailer + `]`, "",
						longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
					bodies: map[int]func() io.ReadCloser{2: stallingBody(test.stalled)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-relay", false), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != test.text || outcome.finish != test.finish || outcome.usages != 1 {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestLimit {
					t.Fatalf("用时 %s，期望续写运行里静默满阈值 %s 就结束这一轮", elapsed, quietTestLimit)
				}
				if accounts := upstream.accounts(); len(accounts) != test.accounts || accounts[1] == accounts[2] || len(accounts) == 4 && accounts[2] != accounts[3] {
					t.Fatalf("各轮账号 = %v", accounts)
				}
				if progressLevelCount(service, "WARN", quietLogLine(3)) != 1 || !progressLogged(service, "救援换号 | 第 2 轮") || progressLogged(service, "本服务期限截断") {
					t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestLongResumeSwitchWaitIdle 续写运行在新账号交出首个事件之前同样看守空闲（generateContext.watchRelayIdle）：换号的选号等了 3 个首事件后空闲期限，不算
// 空闲；新账号这一轮发出后一直没有响应时，本请求早已有正文，按上游静默阈值只结束这一轮（第 0 轮照常登记了结束函数），不等总时长上限；这一轮没有写出正文，
// 在新账号上把同一轮原样再发一次：写得出就写完；仍没有响应时同样满一个阈值就结束这一轮（看守只结束这一轮，不结束这次尝试），静默连续 2 次按护栏（无进展）
// 交出已写内容、标“没写完”。用时正好是选号的等待加每一轮一个静默阈值
func TestLongResumeSwitchWaitIdle(t *testing.T) {
	for _, test := range []struct {
		name, text, finish string
		delays             map[int]time.Duration
		// quiet 为没有响应、按静默结束的轮数
		quiet  int
		logged string
	}{
		{"再发一次写完", "第一段，第二段，接着写完。", "stop", map[int]time.Duration{2: time.Hour}, 1, "抗截断 | 已救回"},
		{"再发仍没有响应", "第一段，第二段，", "max_tokens", map[int]time.Duration{2: time.Hour, 3: time.Hour}, 2, "抗截断 | 未救回"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{`[[` + longTextOnlyFrame("第一段，") + `]]`, `[[` + longTextOnlyFrame("第二段，") + `],` + resumeQuotaTrailer + `]`, "",
						longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
					delays: test.delays,
				}
				service := rescueRuntimeService(t, upstream)
				resumeSelections(t, func(index int, selection aistudio.AccountSelection) error {
					if index == 1 {
						time.Sleep(3 * quietTestIdle)
					}
					return nil
				})
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				result := runDeadlineRequest(t, service, states, quietRequest("req-relay-wait", false), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != test.text || outcome.finish != test.finish {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != 3*quietTestIdle+time.Duration(test.quiet)*quietTestLimit {
					t.Fatalf("用时 %s，期望选号等待 %s 加 %d 个静默阈值 %s", elapsed, 3*quietTestIdle, test.quiet, quietTestLimit)
				}
				if accounts := upstream.accounts(); len(accounts) != 4 || accounts[1] == accounts[2] || accounts[2] != accounts[3] {
					t.Fatalf("各轮账号 = %v", accounts)
				}
				if progressLevelCount(service, "WARN", quietLogLine(3)) != 1 || progressLevelCount(service, "WARN", quietLogLine(4)) != test.quiet-1 {
					t.Fatalf("第 3、4 轮的静默: %v", serviceLogMessages(service.requests))
				}
				if progressLogged(service, "本服务期限截断") || progressLogged(service, "救援换号的新账号没有交出首个事件") ||
					!progressLogged(service, "第 3 轮没有写出正文（正文开始后上游静默），同一轮再发一次 | 连续第 1 次") || !progressLogged(service, test.logged) {
					t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestRelayIdleWatch 续写运行的空闲看守（generateContext.watchRelayIdle）：暂停计时期间不到期；恢复后静默满阈值只结束登记的这一轮，再过一个阈值仍没有
// 首个事件（这一轮已结束过）时结束这次尝试、stop 返回期限错误；停止后不再到期。nil 安全
func TestRelayIdleWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gc := newGenerateContext(context.Background(), time.Now(), quietTestIdle, 10*time.Second)
		defer gc.cancel()
		gc.setQuietLimit(quietTestLimit)
		// 续写运行在首事件之后
		gc.beginStreaming()
		var mu sync.Mutex
		var interrupted []error
		var cancelled error
		snapshot := func() ([]error, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]error(nil), interrupted...), cancelled
		}
		gc.beginFirstRound(func(cause error) {
			mu.Lock()
			interrupted = append(interrupted, cause)
			mu.Unlock()
		})
		activity := &upstreamActivity{}
		activity.pause()
		watch := gc.watchRelayIdle(activity.quietFor, func(cause error) {
			mu.Lock()
			cancelled = cause
			mu.Unlock()
		})
		time.Sleep(5 * quietTestIdle)
		if got, err := snapshot(); len(got) != 0 || err != nil {
			t.Fatalf("暂停计时期间不应到期: %v %v", got, err)
		}
		activity.resume()
		time.Sleep(quietTestLimit)
		synctest.Wait()
		got, err := snapshot()
		var deadline *aistudio.RoundDeadlineError
		if len(got) != 1 || !errors.As(got[0], &deadline) || deadline.Stage != aistudio.RoundDeadlineQuiet || err != nil {
			t.Fatalf("静默满阈值应只结束这一轮: %v %v", got, err)
		}
		time.Sleep(quietTestLimit)
		synctest.Wait()
		got, err = snapshot()
		if err == nil || !errors.Is(err, context.DeadlineExceeded) || watch.stop() != err || len(got) != 1 {
			t.Fatalf("这一轮已结束过仍没有动静时应结束这次尝试: %v / %v", err, got)
		}
		stopped := gc.watchRelayIdle(activity.quietFor, func(cause error) { t.Errorf("停止后不应到期: %v", cause) })
		if err := stopped.stop(); err != nil {
			t.Fatalf("没有到期时 stop 返回 nil: %v", err)
		}
		time.Sleep(5 * quietTestIdle)
		var none *generateContext
		if none.watchRelayIdle(activity.quietFor, nil) != nil || (*relayIdleWatch)(nil).stop() != nil {
			t.Fatal("nil 时应为空操作")
		}
	})
}

// TestRelaySwitchStop 续写运行计入每请求换号上限（quota_switch.go）：之前各次运行试过的账号到 generateSwitchCeiling 个、登录失效换号超过上限、额度换号
// 超过按类上限时不再换号（返回原因）；换号循环已经计过的不重复判断
func TestRelaySwitchStop(t *testing.T) {
	cause := quotaRPC()
	policy := quotaSwitchPolicy{counted: true, dailyLimit: normalQuotaSwitchLimit, rateLimit: normalRateLimitSwitchLimit}
	quota := primaryQuotaTracker{policy: policy}
	if err := relaySwitchStop(generateSwitchCeiling, 0, false, false, &quota, cause); err == nil || !strings.Contains(err.Error(), "每请求换号上限") {
		t.Fatalf("8 个账号：%v", err)
	}
	if err := relaySwitchStop(2, authFailureSwitchLimit+1, true, false, &quota, cause); err == nil || !strings.Contains(err.Error(), "登录失效换号已达上限") {
		t.Fatalf("登录失效：%v", err)
	}
	if err := relaySwitchStop(2, authFailureSwitchLimit+1, false, false, &quota, cause); err != nil {
		t.Fatalf("这一轮不是登录失效时不按登录失效上限: %v", err)
	}
	for range normalRateLimitSwitchLimit + 1 {
		if auth, counted := countRelayedSwitch(&aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8}, "a@example.com", policy, &quota); auth || !counted {
			t.Fatalf("裸限流应计入额度失败: auth=%v counted=%v", auth, counted)
		}
	}
	if err := relaySwitchStop(2, 0, false, true, &quota, cause); err == nil || !strings.Contains(err.Error(), "额度换号已达上限") {
		t.Fatalf("额度：%v（限流类 %d 次）", err, quota.rate)
	}
	var adopted primaryQuotaTracker
	adopted.adopt(quota)
	if adopted.rate != quota.rate || adopted.last != quota.last {
		t.Fatalf("续写运行应接过之前的额度计数: %+v", adopted)
	}
	if auth, counted := countRelayedSwitch(&aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusUnauthorized, Code: 16}, "a@example.com", policy, &quota); !auth || counted {
		t.Fatalf("401 应计为登录失效: auth=%v counted=%v", auth, counted)
	}
}

// runLongOutput 经 generateWithRetry 发一个 long- 请求（parent 为请求的 context，account 不为空时为指定账号，resourceID 不为空时为带已上传文件的请求），
// 返回错误事件
func runLongOutput(t *testing.T, service *trackedService, parent context.Context, model string, account string, resourceID string) error {
	t.Helper()
	request := aistudio.GenerateRequest{
		ID: "req-long-resume-flag", Model: model, Stream: true, LongOutput: true, AccountID: account,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(parent, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	service.requests.start(parent, request, requestCancel)
	go service.generateWithRetry(parent, requestCtx, requestCancel, time.Now(), request, resourceID, events, newGenerationDiagnostics(request, "未发送"))
	var err error
	for event := range events {
		if event.Kind == aistudio.EventError {
			err = event.Err
		}
	}
	return err
}

// resumeFlagFileUpstream 为能把文件引用复制到租约账号的 resumeFlagUpstream（带已上传文件的请求每次尝试都经它整理内容；这里原样返回）
type resumeFlagFileUpstream struct{ *resumeFlagUpstream }

func (upstream resumeFlagFileUpstream) CopyFileReferencesToLease(
	_ context.Context, _ *aistudio.AccountLease, contents []aistudio.Content,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	return contents, nil, nil
}

// TestLongResumeSwitchFlagWiring long- 请求同样按 3.12.4 设置“允许救援换号”（at7b 起 long- 也设，aistudio 据此交出续写状态）：不固定账号的允许；指定账号、
// 带已上传文件（文件在原账号的 Drive 上）、只能经 Build 处理的请求（buildOnly）、借自补充池的跨号池账号不允许（遇 429/401 照第 14 行体面结束）
func TestLongResumeSwitchFlagWiring(t *testing.T) {
	t.Run("不固定账号与指定账号", func(t *testing.T) {
		upstream := &resumeFlagUpstream{}
		service, _ := firstEventTestService(t, upstream, 0, resumeTestAlice)
		service.setLongOutput(true, 356)
		if err := runLongOutput(t, service, service.lifecycle, testRuntimeModel, "", ""); err != nil {
			t.Fatal(err)
		}
		if err := runLongOutput(t, service, service.lifecycle, testRuntimeModel, resumeTestAlice, ""); err != nil {
			t.Fatal(err)
		}
		if got, want := upstream.recorded(), []string{resumeTestAlice + "/playground/true", resumeTestAlice + "/playground/false"}; !slices.Equal(got, want) {
			t.Fatalf("各次尝试 = %v，期望 %v", got, want)
		}
	})
	t.Run("带已上传文件", func(t *testing.T) {
		upstream := &resumeFlagUpstream{}
		service, pool := firstEventTestService(t, resumeFlagFileUpstream{upstream}, 0, resumeTestAlice, resumeTestBob)
		service.setLongOutput(true, 356)
		const resourceID = "files/long-resume-flag"
		if err := pool.BindResource(resourceID, resumeTestAlice); err != nil {
			t.Fatal(err)
		}
		if err := runLongOutput(t, service, service.lifecycle, testRuntimeModel, "", resourceID); err != nil {
			t.Fatal(err)
		}
		if got, want := upstream.recorded(), []string{resumeTestAlice + "/playground/false"}; !slices.Equal(got, want) {
			t.Fatalf("各次尝试 = %v，期望 %v（带已上传文件的请求不允许换号）", got, want)
		}
	})
	t.Run("只能经 Build", func(t *testing.T) {
		upstream := &resumeFlagUpstream{fail: func(account, channel string) error {
			if channel == string(aistudio.ChannelPlayground) {
				return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: inputCapMessage}
			}
			return nil
		}}
		both := []aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild}
		service, _ := inputLimitService(t, &inputLimitUpstream{}, both, map[string]inputLimitAccount{
			inputLimitA: {tier: aistudio.BenefitTierFree, playground: true, build: true},
		})
		service.service = upstream
		service.setLongOutput(true, 356)
		if err := runLongOutput(t, service, service.lifecycle, streamTestModel, "", ""); err != nil {
			t.Fatalf("应在 Build 上完成: %v", err)
		}
		want := []string{inputLimitA + "/playground/true", inputLimitA + "/build/false"}
		if got := upstream.recorded(); !slices.Equal(got, want) {
			t.Fatalf("各次尝试 = %v，期望 %v", got, want)
		}
	})
	t.Run("借自补充池", func(t *testing.T) {
		normal, lent := "flag-normal@example.com", "flag-pro@example.com"
		env := newBorrowEnv(t, []string{normal}, nil, []string{lent}, 1, 1)
		env.service.setLongOutput(true, 356)
		env.cool(t, lent)
		env.promote(t, normal)
		env.lend(t, lent)
		var flags []string
		var flagMu sync.Mutex
		for _, account := range []string{normal, lent} {
			env.upstream.beforeAccount(account, func(_ context.Context, request aistudio.GenerateRequest) error {
				flagMu.Lock()
				flags = append(flags, fmt.Sprintf("%s/%v", request.AccountID, request.ResumeSwitch))
				flagMu.Unlock()
				return nil
			})
		}
		release := occupy(t, env.pool, normal)
		err := runLongOutput(t, env.service, aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal), testRuntimeModel, "", "")
		release()
		if err != nil {
			t.Fatal(err)
		}
		flagMu.Lock()
		defer flagMu.Unlock()
		if want := []string{lent + "/false"}; !slices.Equal(flags, want) {
			t.Fatalf("各次尝试 = %v，期望 %v（跨号池借来的账号不允许换号）", flags, want)
		}
	})
}

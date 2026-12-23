package app

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 按官网分段的请求要求必须调用工具时，前几段扣着、客户端什么都没收到：第二段起失败时与只发一段的请求一样重新生成、冷却换号或报错，不变成 502
// “没有调用要求的函数”（见 aistudio/legacy_long.go 的 legacyHandBackRound）

const (
	plainOfficialTool     = `,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}],"tool_choice":"required"`
	plainOfficialToolCall = `[[[[[[null,null,null,null,null,null,null,null,null,null,["lookup"]]],"model"]]]]`
)

// plainOfficialCalled 为调用 lookup 后写完的一次生成，plainOfficialCut 为写到一半断开的一段
var (
	plainOfficialCalled = `[[` + plainOfficialToolCall + `,[[[null,1]],null,[100,20,120]]]]`
	plainOfficialCut    = `[[` + longTextOnlyFrame("第二段半截") + `,`
)

func plainOfficialQuotaError() *aistudio.RPCError {
	return &aistudio.RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota", RetryDelay: 2 * time.Hour,
	}
}

// TestPlainOfficialRequiredTool 第一段写满、第二段以各种方式失败（发送 429、503，流尾 429，断流，连接重置）或写完也没调用：客户端照样拿到工具调用，流式与非流式相同。
// 429、503 换号（429 冷却发出它的账号、写一行证据），其余在同账号重新生成；作废的两段不计入访问日志的轮数
func TestPlainOfficialRequiredTool(t *testing.T) {
	first := plainOfficialFrames("只说不调", 22, "tok-1", 32768)
	alice, bob := plainOfficialAccounts[0], plainOfficialAccounts[1]
	switched, resent := []string{alice, alice, bob}, []string{alice, alice, alice}
	for _, test := range []struct {
		name     string
		second   string
		err      error
		reset    bool
		accounts []string
		cooled   bool
		log      string
	}{
		{name: "发送 429", err: plainOfficialQuotaError(), accounts: switched, cooled: true, log: "续写第 2 轮发送失败，客户端还没收到任何内容"},
		{name: "发送 503", err: &aistudio.RPCError{Method: "GenerateContent", StatusCode: 503, Code: 13, Message: "Internal error."}, accounts: switched,
			log: "续写第 2 轮发送失败，客户端还没收到任何内容"},
		{name: "流尾 429", second: `[[` + longTextOnlyFrame("第二段半截") + `],[8,"You exceeded your current quota"]]`, accounts: switched, cooled: true,
			log: "续写第 2 轮输出中断，客户端还没收到任何内容"},
		{name: "断流", second: plainOfficialCut, accounts: resent, log: "客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 流中断"},
		{name: "连接重置", reset: true, accounts: resent, log: "客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 流中断"},
		{name: "写完也没调用", second: plainOfficialFrames("还是不调", 1, "", 20), accounts: resent, log: "工具约束未满足，同账号重新生成"},
	} {
		for _, stream := range []string{"", `,"stream":true`} {
			t.Run(test.name+stream, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: []string{first, test.second, plainOfficialCalled}}
				if test.err != nil {
					upstream.errs = map[int]error{1: test.err}
				}
				if test.reset {
					upstream.bodies = map[int]func() io.ReadCloser{1: func() io.ReadCloser {
						reader, writer := io.Pipe()
						go func() {
							_, _ = writer.Write([]byte(plainOfficialCut))
							_ = writer.CloseWithError(errors.New("read tcp: connection reset by peer"))
						}()
						return reader
					}}
				}
				service := plainOfficialService(t, upstream)
				service.repeatNonce.Store(true)
				status, body, entry := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, plainOfficialEndpoints[0].body(`,"max_tokens":60000`+stream+plainOfficialTool))
				service.pool.WaitBackground()
				logs := serviceLogMessages(service.requests)
				if status != http.StatusOK || strings.Count(body, `"name":"lookup"`) != 1 || strings.Contains(body, "只说不调") || strings.Contains(body, `"error"`) {
					t.Fatalf("状态 %d: %s\n%v", status, body, logs)
				}
				if accounts := upstream.accounts(); fmt.Sprint(accounts) != fmt.Sprint(test.accounts) {
					t.Fatalf("各次发送的账号 = %v，期望 %v: %v", accounts, test.accounts, logs)
				}
				if progressCount(service, test.log) != 1 || progressLogged(service, "已输出的内容完整返回") || progressLogged(service, "不重新生成") {
					t.Fatalf("应写一行 %q: %v", test.log, logs)
				}
				if entry.Rounds != 1 || entry.Recovery != "" || entry.Error != "" {
					t.Fatalf("访问日志 轮数=%d recovery=%q 错误=%q，期望只记交出的这一段", entry.Rounds, entry.Recovery, entry.Error)
				}
				if evidence := progressCount(service, "上游返回 4xx"); (evidence == 1) != test.cooled || evidence > 1 ||
					service.pool.AccountCoolingDown(alice, plainOfficialModelID) != test.cooled || service.pool.AccountCoolingDown(bob, plainOfficialModelID) {
					t.Fatalf("4xx 证据 %d 行，期望冷却=%v: %v", evidence, test.cooled, logs)
				}
			})
		}
	}
}

// TestPlainOfficialVoidedRounds 作废的几段不留在访问日志的轮数里：两个账号都在第二段 429，请求按 429 失败；写了两段没有调用、重新生成的两次都只写一段就结束，
// 请求按 502 失败
func TestPlainOfficialVoidedRounds(t *testing.T) {
	first := plainOfficialFrames("第一段", 22, "tok-1", 32768)
	silent := plainOfficialFrames("只说不调", 1, "", 20)
	for _, test := range []struct {
		name     string
		upstream *longRuntimeUpstream
		status   int
	}{
		{name: "第二段都 429", status: http.StatusTooManyRequests, upstream: &longRuntimeUpstream{
			streams: []string{first, "", first}, errs: map[int]error{1: plainOfficialQuotaError(), 3: plainOfficialQuotaError()},
		}},
		{name: "重新生成后只写一段", status: http.StatusBadGateway, upstream: &longRuntimeUpstream{streams: []string{first, silent, silent, silent}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := plainOfficialService(t, test.upstream)
			service.repeatNonce.Store(true)
			calls := max(len(test.upstream.streams), len(test.upstream.errs)*2)
			status, body, entry := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, plainOfficialEndpoints[0].body(`,"max_tokens":100000`+plainOfficialTool))
			if status != test.status || len(test.upstream.accounts()) != calls {
				t.Fatalf("状态 %d，上游 %v: %s\n%v", status, test.upstream.accounts(), body, serviceLogMessages(service.requests))
			}
			if entry.Rounds != 0 || entry.Recovery != "" || !progressLogged(service, "自动续写 | 第 1 轮结束") {
				t.Fatalf("访问日志 轮数=%d recovery=%q，期望清掉: %v", entry.Rounds, entry.Recovery, serviceLogMessages(service.requests))
			}
		})
	}
}

// TestPlainOfficialRequiredToolDeadlines 必须调用工具时本服务的期限（每个子测试在自己的 synctest 气泡里按假时钟走）：第二段停住而还没有调用时按原规则结束整个请求
// （对外 504，与只发一段时相同），不等第二次到期，也不变成 502；第二段违约、重新生成之后交出了调用再停住时，按首事件后空闲期限一次结束，不去结束已经作废
// 的那一段
func TestPlainOfficialRequiredToolDeadlines(t *testing.T) {
	first := plainOfficialFrames("第一段", 22, "tok-1", 32768)
	wrong := `[[` + strings.Replace(plainOfficialToolCall, "lookup", "other", 1) + `,[[[null,1]],null,[100,20,120]]]]`
	const idle = 300 * time.Millisecond
	for _, test := range []struct {
		name     string
		upstream *longRuntimeUpstream
		hidden   bool
		total    time.Duration
		prefix   string
		elapsed  time.Duration
		calls    int
		tools    int
	}{
		{name: "第一段只有不返回的思考，第二段停住", hidden: true, total: 10 * time.Second, elapsed: idle, calls: 2, prefix: "本服务扣住期间空闲期限 300ms 到期",
			upstream: &longRuntimeUpstream{
				streams: []string{strings.Replace(first, longTextOnlyFrame("第一段"), `[[[[[[null,"想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`, 1)},
				bodies:  map[int]func() io.ReadCloser{1: stallingBody(plainOfficialCut)},
			}},
		{name: "第二段停住", total: 10 * time.Second, elapsed: idle, calls: 2, prefix: "本服务扣住期间空闲期限 300ms 到期",
			upstream: &longRuntimeUpstream{streams: []string{first}, bodies: map[int]func() io.ReadCloser{1: stallingBody(plainOfficialCut)}}},
		{name: "第二段发送后没有响应头", total: 10 * time.Second, elapsed: idle, calls: 2, prefix: "本服务扣住期间空闲期限 300ms 到期",
			upstream: &longRuntimeUpstream{streams: []string{first}, delays: map[int]time.Duration{1: 3 * time.Second}}},
		{name: "第二段到总时长上限", total: 900 * time.Millisecond, elapsed: 900 * time.Millisecond, calls: 2, prefix: "本服务总时长上限 900ms 到期",
			upstream: &longRuntimeUpstream{streams: []string{first}, bodies: map[int]func() io.ReadCloser{1: tricklingBody(plainOfficialCut, 50*time.Millisecond)}}},
		{name: "重新生成后交出调用再停住", total: 10 * time.Second, elapsed: idle, calls: 3, tools: 1, prefix: "本服务首事件后空闲期限 300ms 到期",
			upstream: &longRuntimeUpstream{streams: []string{first, wrong}, bodies: map[int]func() io.ReadCloser{2: stallingBody(`[[` + plainOfficialToolCall + `,`)}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service := plainOfficialService(t, test.upstream)
				states := watchRequestStates(t, service)
				gc := newGenerateContext(service.lifecycle, time.Now(), idle, test.total)
				request := deadlineRequest("req-plain-official-tool")
				limit := int64(60000)
				request.Model, request.Config.MaxOutputTokens, request.Config.HideThinking = plainOfficialModelID, &limit, test.hidden
				request.Tools = aistudio.Tools{
					Functions:  []aistudio.FunctionDeclaration{{Name: "lookup", Parameters: []byte(`{"type":"object","properties":{}}`)}},
					ToolConfig: aistudio.ToolConfig{Mode: "required"},
				}
				result := runDeadlineRequest(t, service, states, request, gc)
				err, tools := result.err, 0
				for _, event := range result.events {
					switch event.Kind {
					case aistudio.EventError:
						err = event.Err
					case aistudio.EventToolCall:
						tools++
					}
				}
				assertServiceDeadline(t, err, test.prefix)
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != test.elapsed || result.state != "failed" || tools != test.tools ||
					len(test.upstream.accounts()) != test.calls {
					t.Fatalf("用时 %s（假时钟），期望 %s；状态 %s，调用 %d 个，上游 %v: %v", elapsed, test.elapsed, result.state, tools, test.upstream.accounts(),
						serviceLogMessages(service.requests))
				}
				assertLeasesReleased(t, service.pool)
			})
		})
	}
}

// TestPlainOfficialGroundingAcrossRounds 两段各带一份搜索来源：Gemini 非流式合并两段的来源（下标依次后移），与带 long- 前缀的同一请求相同；流式按段各发一份
func TestPlainOfficialGroundingAcrossRounds(t *testing.T) {
	source := func(uri string) string {
		return fmt.Sprintf(`[[[null,null,null,null,null,null,null,[null,[[["%s","t"]]],[[[0,0,3],[0]]]]]]]`, uri)
	}
	round := func(text, uri string, code int, token string) string {
		frames := plainOfficialFrames(text, code, token, 32768)
		return strings.Replace(frames, `[[`+longTextOnlyFrame(text)+`,`, `[[`+longTextOnlyFrame(text)+`,`+source(uri)+`,`, 1)
	}
	replies := map[string]string{}
	for _, prefix := range []string{"", "long-"} {
		second := "第二段"
		if prefix != "" {
			// long- 请求加了结束标记：听话的模型写在结尾（网关删掉），不另发核对
			second += "\n[[END]]"
		}
		upstream := &longRuntimeUpstream{streams: []string{
			round("第一段", "https://example.com/a", 2, "tok-1"), round(second, "https://example.com/b", 1, ""),
		}}
		service := plainOfficialService(t, upstream)
		status, body, _ := plainOfficialPost(t, service, "/v1beta/models/"+prefix+plainOfficialModelID+":generateContent",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":60000}}`)
		if status != http.StatusOK || len(upstream.requests) != 2 {
			t.Fatalf("状态 %d，上游 %d 次: %s", status, len(upstream.requests), body)
		}
		start := strings.Index(body, `"groundingMetadata"`)
		if start < 0 {
			t.Fatalf("没有来源: %s", body)
		}
		replies[prefix] = body[start : strings.Index(body[start:], `"index"`)+start]
	}
	if got := replies[""]; got != replies["long-"] || !strings.Contains(got, "https://example.com/a") || !strings.Contains(got, "https://example.com/b") ||
		!strings.Contains(got, `"groundingChunkIndices":[0]`) || !strings.Contains(got, `"groundingChunkIndices":[1]`) {
		t.Fatalf("来源 = %s\nlong- = %s", got, replies["long-"])
	}
}

// TestLegacyLongRoundHeldDeadline generateContext 单元：beginLegacyLongRound 登记第二轮起的结束函数之后，扣住上游事件期间空闲期限到期。工具约束扣着时按原规则结束整个
// 请求；自动打开内置工具的观察器扣着时只结束这一轮（扣着的思考随后放出）；首事件交出之后、清除登记之后改由 beginLongRound 登记的轮次都只结束这一轮
func TestLegacyLongRoundHeldDeadline(t *testing.T) {
	const idle = 100 * time.Millisecond
	for _, test := range []struct {
		name    string
		prepare func(gc *generateContext, interrupt func(error))
		whole   bool
	}{
		{name: "工具约束扣着", whole: true, prepare: func(gc *generateContext, interrupt func(error)) { gc.beginLegacyLongRound(interrupt) }},
		{name: "观察器扣着思考", prepare: func(gc *generateContext, interrupt func(error)) {
			gc.setAutoToolsHold(true)
			gc.beginLegacyLongRound(interrupt)
		}},
		{name: "首事件已交出", prepare: func(gc *generateContext, interrupt func(error)) {
			gc.beginLegacyLongRound(interrupt)
			gc.beginStreaming()
			gc.interruptLongRound(errors.New("空闲"))
		}},
		{name: "清除后改用 beginLongRound", prepare: func(gc *generateContext, interrupt func(error)) {
			gc.beginLegacyLongRound(func(error) { t.Error("已清除登记的轮次不应再被结束") })
			gc.endLongRound()
			gc.beginLongRound(interrupt)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gc := newGenerateContext(t.Context(), time.Now(), idle, time.Second)
				defer gc.cancel()
				if !gc.holdUpstream((&heldActivity{}).quiet) {
					t.Fatal("首事件前应能扣住")
				}
				rounds := 0
				test.prepare(gc, func(error) { rounds++ })
				time.Sleep(idle + 10*time.Millisecond)
				synctest.Wait()
				if whole := gc.Err() != nil; whole != test.whole || (rounds == 1) == test.whole {
					t.Fatalf("整个请求结束=%v（%v），结束这一轮 %d 次，期望整个请求结束=%v", whole, gc.Err(), rounds, test.whole)
				}
			})
		})
	}
}

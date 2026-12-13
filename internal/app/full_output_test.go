package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 抗截断第 3 步 at3a（full- 前缀与一次性交付，docs/anti-truncation.md 3.2、3.7、3.13、3.20 与第 5 节第 3 步第 1–5 条）的生成服务测试：
// 五种入口经真实的 Playground 解码与续写循环（假上游）一次性写出、失败方式 error 时 502 且不换号、扣住期间第一轮被本服务结束、
// 只带 full- 时总时长不重算与租约不标记 long-、选号前的处理与日志、降级判定按上游到达时刻计速

// fullProtocolEndpoints 为五种入口的流式与非流式（模型名带 full-）
func fullProtocolEndpoints() []struct{ name, path, body string } {
	endpoints := make([]struct{ name, path, body string }, 0, len(antiTruncationProtocolEndpoints))
	for _, endpoint := range antiTruncationProtocolEndpoints {
		endpoint.path = strings.Replace(endpoint.path, "long-", "full-", 1)
		endpoint.body = strings.Replace(endpoint.body, "long-", "full-", 1)
		endpoints = append(endpoints, endpoint)
	}
	return endpoints
}

// failureErrorService 经抗截断参数把失败方式设为 error（与 ANTI_TRUNCATION_NONSTREAM_FAILURE=error 相同，按配置的写法见 anti_truncation_config_test.go；协议层不设
// 抗截断参数，生成服务保留已带的参数）
type failureErrorService struct {
	*trackedService
}

func (service failureErrorService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	request.AntiTruncation = &aistudio.AntiTruncationOptions{MaxRounds: aistudio.AntiTruncationDefaultRounds, FailureError: true}
	return service.trackedService.Generate(ctx, request)
}

// TestFullOutputProtocolsEndToEnd 五种入口 × 流式与非流式的 full- 请求：第一轮断流、救援轮写完时客户端收到合并后的全文、只有一个正常结束与
// 一份用量；第一轮之后流尾 504 救不回时按“没写完”结束并带真实原因；Interactions 入口的流式请求退回边写边发（结果相同）。请求标志记 full、
// 不记 long；时间线写“已识别”
func TestFullOutputProtocolsEndToEnd(t *testing.T) {
	broken := `[[` + longTextOnlyFrame("第一轮写到一半，") + `]]`
	for _, test := range []struct {
		name     string
		streams  []string
		text     string
		finish   map[string]string
		provider string
	}{
		{
			name: "救回", streams: []string{broken, longFrames("救援轮接着写完。", 1, [3]int64{40, 20, 60})}, text: "第一轮写到一半，救援轮接着写完。",
			finish: map[string]string{"chat": `"finish_reason":"stop"`, "anthropic": `"stop_reason":"end_turn"`, "responses": "completed",
				"gemini": `"finishReason":"STOP"`, "interactions": `"status":"completed"`},
		},
		{
			name:    "救不回",
			streams: []string{`[[` + longTextOnlyFrame("第一轮写到一半，") + `],[4,"Deadline expired before operation could complete."]]`},
			text:    "第一轮写到一半，",
			finish: map[string]string{"chat": `"finish_reason":"length"`, "anthropic": `"stop_reason":"max_tokens"`,
				"responses": "incomplete/max_output_tokens", "gemini": `"finishReason":"MAX_TOKENS"`, "interactions": `"status":"incomplete"`},
			provider: "interrupted",
		},
	} {
		for _, endpoint := range fullProtocolEndpoints() {
			t.Run(test.name+"/"+endpoint.name, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: test.streams}
				service := antiTruncationProtocolService(t, upstream)
				admin := &accessLogCapture{}
				recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
				body := recorder.Body.String()
				if recorder.Code != http.StatusOK || len(entries) != 1 {
					t.Fatalf("状态 %d，访问日志 %d 条: %s", recorder.Code, len(entries), body)
				}
				if calls := upstream.accounts(); len(calls) != len(test.streams) {
					t.Fatalf("上游收到 %d 次请求，期望 %d 次: %s", len(calls), len(test.streams), body)
				}
				if got := protocolText(t, endpoint.name, body); got != test.text {
					t.Fatalf("正文 = %q，期望合并后的 %q: %s", got, test.text, body)
				}
				format := strings.TrimSuffix(endpoint.name, "-stream")
				if format == "responses" {
					if finishes := responsesFinishes(t, endpoint.name, body); len(finishes) != 1 || finishes[0] != test.finish[format] {
						t.Fatalf("结束 = %q，期望只有一个 %q: %s", finishes, test.finish[format], body)
					}
				} else if count := strings.Count(body, test.finish[format]); count != 1 {
					t.Fatalf("结束写法 %s 出现 %d 次，期望一次: %s", test.finish[format], count, body)
				}
				wantProvider := 0
				if test.provider != "" && format != "gemini" && format != "interactions" {
					wantProvider = 1
				}
				if count := strings.Count(body, `"provider_finish_reason":"`+test.provider+`"`); count != wantProvider || strings.Count(body, `"provider_finish_reason"`) != wantProvider {
					t.Fatalf("provider_finish_reason 出现 %d 次，期望 %d 次: %s", count, wantProvider, body)
				}
				flags := "," + entries[0].RequestFlags + ","
				if !strings.Contains(flags, ",full,") || strings.Contains(flags, ",long,") {
					t.Fatalf("请求标志 = %q，期望记 full、不记 long", entries[0].RequestFlags)
				}
				if !progressLogged(service, "模型名带 full- 前缀已识别，发送时按模型目录决定是否自动续写") {
					t.Fatalf("应写“已识别”: %v", serviceLogMessages(service.requests))
				}
				streamed := progressLogged(service, "Interactions 入口的流式请求改为边写边发")
				if streamed != (endpoint.name == "interactions-stream") {
					t.Fatalf("Interactions 流式退回边写边发的说明 = %v: %v", streamed, serviceLogMessages(service.requests))
				}
			})
		}
	}
}

// TestFullOutputFailureErrorNotRetried 失败方式 error（内部参数）时，扣住期间已写出内容后流尾 504、403、429：响应头还没提交时回 502（固定英文
// 文案，流式请求同样还没提交响应头），本服务内不换号、不从头重来（两个账号可用，上游只收到 1 次请求）；“按配置返回错误”的失败行只写一行。
// 账号状态只按流内错误的规则处理一次（与 long- 非流式相同）：4xx 证据一行（末尾“自动续写第 1 轮”），403 不冷却、不登记无权限账户，
// 429 写一次不升档的冷却（“自动续写的后续轮次”），不按首事件错误再处理
func TestFullOutputFailureErrorNotRetried(t *testing.T) {
	for _, trailer := range []string{
		`[4,"Deadline expired before operation could complete."]`, `[7,"The caller does not have permission"]`, `[8,"Resource has been exhausted (e.g. check quota)."]`,
	} {
		for _, endpoint := range fullProtocolEndpoints() {
			if endpoint.name != "chat" && endpoint.name != "chat-stream" && endpoint.name != "anthropic" && endpoint.name != "gemini-stream" {
				continue
			}
			t.Run(trailer[:2]+"/"+endpoint.name, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: []string{`[[` + longTextOnlyFrame("第一轮写到一半，") + `],` + trailer + `]`, "不应再发"}}
				service := antiTruncationProtocolService(t, upstream)
				// 之前另一个模型的一次 403：上游这次正常返回过回复，与失败方式 partial 时一样记成功侧（连续 403 的计数清零）
				service.forbidden.record("alice@example.com", "other-model", time.Now())
				admin := &accessLogCapture{}
				var generate aistudio.Service = failureErrorService{service}
				if trailer[:2] == "[8" {
					// 第 7 步起允许换号的 full- 请求遇 429 换号接着写（不受失败方式影响，见 resume_switch_test.go）；这里固定到账号（不允许救援换号），
					// 核对不换号时的 429 仍按失败方式 error 返回、账号状态只处理一次
					generate = pinnedFailureErrorService{service, "alice@example.com"}
				}
				handler := api.NewHandler(generate, api.Config{APIKey: "sk-test", Admin: admin})
				recorder, _ := postFallbackTo(t, handler, admin, endpoint.path, endpoint.body)
				body := recorder.Body.String()
				if recorder.Code != http.StatusBadGateway || !strings.Contains(body, "The response was interrupted upstream and could not be completed. Please retry.") ||
					strings.Contains(body, "第一轮写到一半") {
					t.Fatalf("状态 %d: %s", recorder.Code, body)
				}
				if calls := upstream.accounts(); len(calls) != 1 {
					t.Fatalf("上游收到 %d 次请求，期望只有 1 次（不换号、不从头重来）", len(calls))
				}
				if progressCount(service, "自动续写 | 第 1 轮输出中断，按配置返回错误") != 1 || progressCount(service, "按配置返回错误 | 方式=") != 1 {
					t.Fatalf("失败行应恰好一行: %v", serviceLogMessages(service.requests))
				}
				evidence, cooled := 0, 0
				switch trailer[:2] {
				case "[7", "[8":
					evidence = 1
				}
				if trailer[:2] == "[8" {
					cooled = 1
				}
				if progressCount(service, "上游返回 4xx") != evidence || progressCount(service, "上游返回 4xx | 方法=GenerateContent") != progressCount(service, "| 自动续写第 1 轮") {
					t.Fatalf("4xx 证据应只按流内错误记 %d 行: %v", evidence, serviceLogMessages(service.requests))
				}
				service.forbidden.mu.Lock()
				forbidden := len(service.forbidden.events["alice@example.com"])
				service.forbidden.mu.Unlock()
				if runtimeLogCount(service, "类型=无权限") != 0 || len(service.permissionDenied.list()) != 0 || forbidden != 0 {
					t.Fatalf("应记成功侧、403 不冷却、不登记无权限账户、不计入连续 403（计数 %d）: %v", forbidden, serviceLogMessages(service.requests))
				}
				if runtimeLogCount(service, "账号冷却 | 类型=限流") != cooled || runtimeLogCount(service, "连续限流=第 1 档 | 自动续写的后续轮次") != cooled {
					t.Fatalf("429 应只按流内错误写一次不升档的冷却: %v", serviceLogMessages(service.requests))
				}
			})
		}
	}
	// 救援轮发送时上游回账号输入上限（判定表第 14 行，错误文字里带着输入超限），号池里有更高权益的账号（Pro）或第一个账号就是 Pro：
	// 仍按 502 交出，不改用更高权益的账号、不改走 Build、不从头重来（上游只收到 2 次请求），也不写输入超限的再试或“按 400 返回”。
	// 救援轮发送时 Worker 已更新（errAccountWorkerReplaced）：同样不在原账号重建后重放、不换号
	capErr := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3,
		Message: "The input token count exceeds the maximum number of tokens allowed 131072."}
	for _, test := range []struct {
		name, pro string
		err       error
	}{
		{name: "输入超限/更高权益在号池里", pro: "bob@example.com", err: capErr},
		{name: "输入超限/第一个账号就是 Pro", pro: "alice@example.com", err: capErr},
		{name: "Worker 已更新", err: fmt.Errorf("发送续写轮: %w", errAccountWorkerReplaced)},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{
				streams: []string{`[[` + longTextOnlyFrame("第一轮写到一半，") + `]]`, "", longFrames("从头再写。", 1, [3]int64{40, 20, 60})},
				errs:    map[int]error{1: test.err},
			}
			service := antiTruncationProtocolService(t, upstream)
			if test.pro != "" {
				models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
				if err := service.pool.SetCatalog(test.pro, aistudio.BenefitTierPro, models); err != nil {
					t.Fatal(err)
				}
			}
			admin := &accessLogCapture{}
			handler := api.NewHandler(failureErrorService{service}, api.Config{APIKey: "sk-test", Admin: admin})
			recorder, _ := postFallbackTo(t, handler, admin, "/v1/chat/completions", `{"model":"full-test-model","messages":[{"role":"user","content":"hi"}]}`)
			body := recorder.Body.String()
			if recorder.Code != http.StatusBadGateway || strings.Contains(body, "从头再写") || strings.Contains(body, "第一轮写到一半") {
				t.Fatalf("状态 %d: %s", recorder.Code, body)
			}
			if calls := upstream.accounts(); len(calls) != 2 || calls[0] != calls[1] {
				t.Fatalf("上游调用 %v，期望同一账号 2 次（第一轮 + 救援轮，不换号、不从头重来）: %v", calls, serviceLogMessages(service.requests))
			}
			for _, unwanted := range []string{"更高权益", "改用 Build", "按 400 返回", "换号重试", "重放"} {
				if progressLogged(service, unwanted) {
					t.Fatalf("不应写 %q: %v", unwanted, serviceLogMessages(service.requests))
				}
			}
			if !progressLogged(service, "按配置返回错误") {
				t.Fatalf("应写按配置返回错误: %v", serviceLogMessages(service.requests))
			}
		})
	}
	failed := &aistudio.AntiTruncationFailedError{Reason: "interrupted", Cause: &aistudio.RPCError{Method: "GenerateContent", StatusCode: 500, Code: 13, Message: "internal"}}
	if retryableGenerateAccountError(context.Background(), failed) {
		t.Fatal("按失败方式 error 返回的错误不应换号")
	}
	cooling := &aistudio.AntiTruncationFailedError{Reason: "interrupted", Cause: &aistudio.AccountCoolingDownError{AccountID: "alice@example.com"}}
	if _, _, quota := modelQuotaEnd(cooling, time.Now()); quota {
		t.Fatal("按失败方式 error 返回的错误不应按额度用完改用其他模型")
	}
	guard := newOverloadGuard(nil, nil, nil)
	guard.setSettings(1, time.Minute)
	run := guard.admit(aistudio.PoolScopeUltra, testRuntimeModel, "req-full-overload", false)
	overloaded := &aistudio.AntiTruncationFailedError{Reason: "interrupted", Cause: overloadRPC()}
	var wrapped *aistudio.ModelOverloadedError
	if err := run.wrapEnd(context.Background(), overloaded, false, 1); err != error(overloaded) {
		t.Fatalf("按失败方式 error 返回的错误不应包装成过载: %v", err)
	}
	if err := run.wrapEnd(context.Background(), overloadRPC(), false, 1); !errors.As(err, &wrapped) {
		t.Fatalf("对照：上游过载本身应包装成过载，得到 %v", err)
	}
}

// TestFullOutputFailureErrorAfterModelFallback 源模型额度用完、按 MODEL_FALLBACKS 改用目标模型之后，目标模型上的 full- 请求按失败方式 error
// 结束（*AntiTruncationFailedError）：照这个错误交出（对外 502），不再改用后面的目标从头重来，也不换成源模型的 429（docs/anti-truncation.md 3.7.4）
func TestFullOutputFailureErrorAfterModelFallback(t *testing.T) {
	for _, test := range []struct {
		name      string
		fallbacks string
	}{
		{name: "一个目标", fallbacks: fallbackSource + "=" + fallbackTarget},
		{name: "两个目标", fallbacks: fallbackSource + "=" + fallbackTarget + "|" + fallbackBudget},
	} {
		t.Run(test.name, func(t *testing.T) {
			accounts := ultraTestIDs(2)
			failed := &aistudio.AntiTruncationFailedError{Reason: aistudio.ProviderReasonInterrupted,
				Cause: &aistudio.RPCError{Method: "GenerateContent", StatusCode: 504, Code: 4, Message: "Deadline expired before operation could complete."}}
			upstream := &fallbackUpstream{}
			wrapped := &antiFailedTargetUpstream{fallbackUpstream: upstream, model: fallbackTarget, err: failed}
			service, pool := fallbackService(t, wrapped, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
			service.setLongOutput(true, 0)
			service.setModelFallbacks(test.fallbacks, config.ModelFallbackScopeUltra)
			coolAll(t, pool, fallbackSource, 3*time.Hour, accounts...)
			body := `{"model":"full-` + fallbackSource + `","messages":[{"role":"user","content":"hi"}]}`
			recorder, _ := postFallback(t, service, "/ultra/v1/chat/completions", body)
			text := recorder.Body.String()
			if recorder.Code != http.StatusBadGateway || !strings.Contains(text, "interrupted upstream and could not be completed") ||
				recorder.Header().Get("Retry-After") != "" {
				t.Fatalf("期望 502（抗截断救不回，按配置返回错误）、不带 Retry-After，得到 %d %q: %s: %v", recorder.Code,
					recorder.Header().Get("Retry-After"), text, serviceLogMessages(service.requests))
			}
			if models := upstream.models(); len(models) != 1 || models[0] != fallbackTarget {
				t.Fatalf("上游收到 %v，期望只有第一个目标 %s（不改用下一个目标从头重来）", models, fallbackTarget)
			}
			if !progressLogged(service, "目标模型抗截断救不回，按配置返回错误") || progressLogged(service, "按源模型的错误返回") {
				t.Fatalf("改用结束的日志不对: %v", serviceLogMessages(service.requests))
			}
		})
	}
}

// antiFailedTargetUpstream 让指定模型的生成以 err 作为首个事件结束（与 full- 扣住后按失败方式 error 结束时相同），其余照 fallbackUpstream
type antiFailedTargetUpstream struct {
	*fallbackUpstream
	model string
	err   error
}

func (upstream *antiFailedTargetUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	if request.Model != upstream.model {
		return upstream.fallbackUpstream.Generate(ctx, request)
	}
	upstream.mu.Lock()
	upstream.calls = append(upstream.calls, fallbackCall{model: request.Model, account: request.AccountID, request: request})
	upstream.mu.Unlock()
	if !request.FullOutput {
		return nil, fmt.Errorf("目标模型 %s 的请求应仍是 full-", request.Model)
	}
	events := make(chan aistudio.Event, 1)
	events <- aistudio.Event{Kind: aistudio.EventError, Err: upstream.err}
	close(events)
	return events, nil
}

// TestFullOutputHeldFirstRound 扣住期间（还没有交出首事件）首事件后空闲期限到期：第一轮登记的结束函数同样调用（只结束这一轮）。已得到正文时
// 断点续写、请求正常完成，不按整个请求的期限截断、不丢扣住的内容；只扣住了思考时按原规则结束整个请求（本服务扣住期间空闲期限到期，
// 写明 full- 一次性交付），不换号、不同账号重新生成
func TestFullOutputHeldFirstRound(t *testing.T) {
	for _, test := range []struct {
		name, first string
		calls       int
	}{
		{name: "已得到正文", first: `[[` + longTextOnlyFrame("第一轮写出的一段") + `,`, calls: 2},
		{name: "只扣住了思考", first: `[[` + `[[[[[[null,"想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]],`, calls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{"", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
					bodies:  map[int]func() io.ReadCloser{0: stallingBody(test.first)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, 10*time.Second)
				request := deadlineRequest("req-full-held")
				limit := int64(8192)
				request.Config.MaxOutputTokens = &limit
				request.FullOutput = true
				result := runDeadlineRequest(t, service, states, request, gc)
				if calls := upstream.accounts(); len(calls) != test.calls {
					t.Fatalf("上游收到 %d 次请求，期望 %d 次: %v", len(calls), test.calls, serviceLogMessages(service.requests))
				}
				outcome := summarizeLongRound(result)
				if test.calls == 2 {
					if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段接着写完。" || outcome.finish != "stop" || outcome.usages != 1 {
						t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
					}
					if progressLogged(service, "本服务期限截断") || !progressLogged(service, "抗截断 | 已救回 | 轮数=2 | 原因=本服务首事件后空闲期限到期") {
						t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
					}
					return
				}
				assertServiceDeadline(t, result.err, "本服务扣住期间空闲期限 300ms 到期（full- 一次性交付扣住输出，上游没有动静）")
				if result.state != "failed" || outcome.text != "" || result.nonError() != 0 {
					t.Fatalf("state=%s 结果=%+v", result.state, outcome)
				}
			})
		})
	}
}

// TestFullOutputHeldDeadlineEnds 扣住期间本服务的期限到期只结束第一轮，按失败方式收尾（3.7.4、3.7.5 第 2 条；扣住期间到期的两种阶段与
// 建不出续写计划的 3a 请求）：上游一直有字节、总时长上限到期，或建不出续写计划（要求非文本输出）的请求得到正文后上游停住、空闲期限到期。
// 已得到正文时失败方式 partial 交出已写内容、按 max_tokens 结束（不是 504、不丢扣住的内容），error 交出 *AntiTruncationFailedError
// （对外 502，不是本服务期限截断的 504）；都只调用上游 1 次。建不出计划、只扣住了思考时按原规则以期限到期结束整个请求（504）
func TestFullOutputHeldDeadlineEnds(t *testing.T) {
	text := `[[` + longTextOnlyFrame("第一轮写出的一段") + `,`
	thought := `[[` + `[[[[[[null,"想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]],`
	for _, test := range []struct {
		name        string
		body        func() io.ReadCloser
		total       time.Duration
		planless    bool
		failure     bool
		reason      string
		deadlineErr string
	}{
		{name: "总时长/partial", body: tricklingBody(text, 100*time.Millisecond), total: 2 * time.Second,
			reason: "第 1 轮被本服务结束（本服务总时长上限 2s 到期（full- 一次性交付扣住输出）），按 max_tokens 结束"},
		{name: "总时长/error", body: tricklingBody(text, 100*time.Millisecond), total: 2 * time.Second, failure: true,
			reason: "第 1 轮被本服务结束（本服务总时长上限 2s 到期（full- 一次性交付扣住输出）），按配置返回错误"},
		{name: "建不出计划/空闲/partial", body: stallingBody(text), total: 10 * time.Second, planless: true,
			reason: "full- 一次性交付：第 1 轮被本服务结束（本服务扣住期间空闲期限 300ms 到期（full- 一次性交付扣住输出，上游没有动静）），按 max_tokens 结束"},
		{name: "建不出计划/空闲/error", body: stallingBody(text), total: 10 * time.Second, planless: true, failure: true,
			reason: "full- 一次性交付：第 1 轮被本服务结束（本服务扣住期间空闲期限 300ms 到期（full- 一次性交付扣住输出，上游没有动静）），按配置返回错误"},
		{name: "建不出计划/只扣住了思考", body: stallingBody(thought), total: 10 * time.Second, planless: true,
			deadlineErr: "本服务扣住期间空闲期限 300ms 到期（full- 一次性交付扣住输出，上游没有动静）"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{"", longFrames("不应再发。", 1, [3]int64{40, 20, 60})},
					bodies:  map[int]func() io.ReadCloser{0: test.body},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, test.total)
				request := deadlineRequest("req-full-held-deadline")
				limit := int64(8192)
				request.Config.MaxOutputTokens = &limit
				request.FullOutput = true
				request.AntiTruncation = &aistudio.AntiTruncationOptions{MaxRounds: aistudio.AntiTruncationDefaultRounds, FailureError: test.failure}
				if test.planless {
					request.Config.ResponseModalities = []aistudio.ResponseModality{aistudio.ResponseModalityText, "IMAGE"}
				}
				result := runDeadlineRequest(t, service, states, request, gc)
				outcome := summarizeLongRound(result)
				if calls := upstream.accounts(); len(calls) != 1 {
					t.Fatalf("上游收到 %d 次请求，期望 1 次: %v", len(calls), serviceLogMessages(service.requests))
				}
				if test.planless && !progressLogged(service, "本次不自动续写：请求要求非文本输出，仍扣住输出、写完一次性交付") {
					t.Fatalf("应写不续写的原因: %v", serviceLogMessages(service.requests))
				}
				var failed *aistudio.AntiTruncationFailedError
				var cut *serviceDeadlineError
				switch {
				case test.deadlineErr != "":
					assertServiceDeadline(t, result.err, test.deadlineErr)
					if result.state != "failed" || outcome.text != "" || result.nonError() != 0 {
						t.Fatalf("state=%s 结果=%+v", result.state, outcome)
					}
					return
				case test.failure:
					if !errors.As(result.err, &failed) || errors.As(result.err, &cut) || result.state != "failed" || outcome.text != "" || result.nonError() != 0 {
						t.Fatalf("err=%v（%T）state=%s 结果=%+v: %v", result.err, result.err, result.state, outcome, serviceLogMessages(service.requests))
					}
				default:
					if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段" || outcome.finish != "max_tokens" || outcome.usages != 1 {
						t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
					}
				}
				if progressCount(service, test.reason) != 1 || progressLogged(service, "本服务期限截断") {
					t.Fatalf("应写一行 %q、不写期限截断: %v", test.reason, serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestFullOutputDurationAndDrain 只带 full- 的请求：续写的后续轮次不重新计算总时长上限（第二轮等到总时长上限到期时只结束这一轮，保留内容
// 按 max_tokens 结束）、租约与续写预占都不标记 long-（排空超时不变）；叠加 long- 时按 long-（每轮重新计算总时长上限、租约标记 long-），
// 同样的时序写完两轮
func TestFullOutputDurationAndDrain(t *testing.T) {
	for _, test := range []struct {
		name       string
		long, full bool
		text       string
		finish     string
		active     bool
	}{
		{name: "只带 full-", full: true, text: "第一轮的正文。", finish: "max_tokens"},
		{name: "叠加 long-", long: true, full: true, text: "第一轮的正文。第二轮接着写完。", finish: "stop", active: true},
	} {
		t.Run(test.name, func(t *testing.T) {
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
				// 总时长上限 800ms：第二轮等窗口 700ms、上游 200ms，整段 900ms；不重新计算时第二轮在 800ms 被结束
				gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, 800*time.Millisecond)
				request := deadlineRequest("req-full-duration")
				request.LongOutput, request.FullOutput, request.LongOutputDefaultTokens = test.long, test.full, 300
				result := runDeadlineRequest(t, service, states, request, gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != test.text || outcome.finish != test.finish || outcome.usages != 1 {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				active := upstream.longOutputActive()
				if len(active) != 2 || active[0] != test.active || active[1] != test.active {
					t.Fatalf("各轮发送时的 long- 租约标记 = %v，期望都为 %v", active, test.active)
				}
				if test.long {
					return
				}
				if !progressLogged(service, "续写第 2 轮被本服务结束（本服务总时长上限 800ms 到期（full- 一次性交付扣住输出）），按 max_tokens 结束") {
					t.Fatalf("第二轮应在总时长上限到期时被结束: %v", serviceLogMessages(service.requests))
				}
				assertLeasesReleased(t, pool)
			})
		})
	}
}

// TestFullOutputObserverDeadlines 只带 full- 时续写进度接收方：决定发下一轮时只登记这一轮的结束函数、不重新计算总时长上限，开始发送时同样
// 不重新计算；离总时长上限（不是绝对总时长上限）不到一个空闲期限时不再发下一轮（阶段 total）；叠加 long- 时照 long- 重新计算
func TestFullOutputObserverDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
		run := func(fullOnly bool) (*generateContext, func(aistudio.ContinuationProgress), chan error) {
			gc := newGenerateContext(service.lifecycle, time.Now(), time.Second, 3*time.Second)
			t.Cleanup(gc.cancel)
			if !gc.beginStreaming() {
				t.Fatal("切到首事件后失败")
			}
			observer := service.continuationObserver(continuationAttempt{
				requestID: "req-full-observer", accountLabel: "alice@example.com", phase: gc, activity: &upstreamActivity{},
				prefix: "full-", fullOnly: fullOnly,
			})
			return gc, observer, make(chan error, 4)
		}
		gc, observer, interrupted := run(true)
		original, _ := gc.Deadline()
		time.Sleep(time.Second)
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true, Interrupt: func(err error) { interrupted <- err }})
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationSending, Round: 2})
		if deadline, _ := gc.Deadline(); !deadline.Equal(original) {
			t.Fatalf("只带 full- 时总时长上限 = %v，期望不重新计算（%v）", deadline, original)
		}
		reason := errors.New("空闲期限到期")
		if !gc.interruptLongRound(reason) || <-interrupted != reason {
			t.Fatal("登记后空闲期限到期应只结束这一轮")
		}
		time.Sleep(1500 * time.Millisecond)
		observer(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 2, Next: true, Interrupt: func(err error) { interrupted <- err }})
		select {
		case err := <-interrupted:
			var deadline *aistudio.RoundDeadlineError
			if !errors.As(err, &deadline) || deadline.Stage != aistudio.RoundDeadlineTotal || !strings.Contains(err.Error(), "离总时长上限 3s 不到 1s，不再续写") {
				t.Fatalf("结束原因 = %v", err)
			}
		default:
			t.Fatal("离总时长上限不到一个空闲期限时应立即结束这一轮")
		}
		gc.cancel()
		stacked, stackedObserver, stackedInterrupted := run(false)
		stackedOriginal, _ := stacked.Deadline()
		time.Sleep(time.Second)
		stackedObserver(aistudio.ContinuationProgress{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true, Interrupt: func(err error) { stackedInterrupted <- err }})
		if deadline, _ := stacked.Deadline(); !deadline.After(stackedOriginal) {
			t.Fatalf("叠加 long- 时总时长上限 = %v，期望重新计算（晚于 %v）", deadline, stackedOriginal)
		}
	})
}

// TestPrepareAntiTruncationFull 选号前处理 full-：填上抗截断参数（已带的参数保留）；两个前缀叠加时另写一行；LONG_OUTPUT_ENABLED=false
// 时只关 long-（第 8 步之后），full- 照常；ANTI_TRUNCATION_ENABLED=false 时 full- 按普通请求处理并写一行说明；Interaction 模型清掉标记（措辞与 long- 相同）
func TestPrepareAntiTruncationFull(t *testing.T) {
	service, pool := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
	if err := pool.SetCatalog("alice@example.com", aistudio.BenefitTierFree, []aistudio.Model{
		{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: "gemini-omni-test", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "interactions_api": true}},
	}); err != nil {
		t.Fatal(err)
	}
	service.setLongOutput(true, 300)
	request := deadlineRequest("req-full-prepare")
	request.FullOutput = true
	service.prepareAntiTruncation(&request)
	if !request.FullOutput || request.AntiTruncation == nil || request.AntiTruncation.MaxRounds != aistudio.AntiTruncationDefaultRounds ||
		request.AntiTruncation.FailureError || request.LongOutputDefaultTokens != 300 || progressLogged(service, fullOutputStackedNote) {
		t.Fatalf("full-：%+v", request)
	}
	stacked := deadlineRequest("req-full-stacked")
	stacked.LongOutput, stacked.FullOutput = true, true
	stacked.AntiTruncation = &aistudio.AntiTruncationOptions{MaxRounds: 3, FailureError: true}
	service.prepareAntiTruncation(&stacked)
	if !stacked.LongOutput || !stacked.FullOutput || stacked.AntiTruncation.MaxRounds != 3 || !stacked.AntiTruncation.FailureError ||
		!progressLogged(service, "模型名带 long- 与 full- 前缀已识别") || progressCount(service, "同时带 long- 与 full-：一次性交付，总时长按 long-") != 1 {
		t.Fatalf("叠加：%+v: %v", stacked, serviceLogMessages(service.requests))
	}
	omni := deadlineRequest("req-full-omni")
	omni.Model, omni.FullOutput = "gemini-omni-test", true
	service.prepareAntiTruncation(&omni)
	if omni.FullOutput || omni.LongOutput || !progressLogged(service, "模型名带 full- 前缀，但该模型经 Interaction 通道生成") {
		t.Fatalf("Interaction 模型：%+v", omni)
	}
	// 第 8 步之后 LONG_OUTPUT_ENABLED=false 只关 long-：full- 照常
	service.setLongOutput(false, 300)
	longOff := deadlineRequest("req-full-long-off")
	longOff.FullOutput = true
	service.prepareAntiTruncation(&longOff)
	if !longOff.FullOutput || longOff.LongOutput || longOff.AntiTruncation == nil || longOff.AntiTruncation.Disabled ||
		progressLogged(service, "模型名带 full- 前缀，但自动续写已关闭") {
		t.Fatalf("LONG_OUTPUT_ENABLED=false 时 full- 应照常：%+v", longOff)
	}
	// ANTI_TRUNCATION_ENABLED=false：full- 去掉前缀按普通请求处理，写一行说明
	service.setLongOutput(true, 300)
	service.setAntiTruncation(antiTruncationSettings{enabled: false, maxRounds: 5, wrap: true})
	disabled := deadlineRequest("req-full-disabled")
	disabled.FullOutput = true
	service.prepareAntiTruncation(&disabled)
	if disabled.FullOutput || disabled.LongOutput || disabled.AntiTruncation == nil || !disabled.AntiTruncation.Disabled ||
		!progressLogged(service, "模型名带 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false），按普通请求处理") {
		t.Fatalf("开关关闭：%+v", disabled)
	}
	service.setAntiTruncation(defaultAntiTruncationSettings)
	streamed := deadlineRequest("req-full-streamed")
	streamed.LongOutput, streamed.Alias = true, &aistudio.RequestAlias{Full: true, FullStreamed: true}
	if prefix := antiTruncationPrefix(streamed); prefix != "full-" {
		t.Fatalf("Interactions 退回边写边发的前缀写法 = %q", prefix)
	}
	// 两个前缀叠加、只关一个开关时只去掉对应的前缀；Interactions 入口的 long-full- 流式请求（叠加后退回边写边发：LongOutput、Alias.Long、Alias.Full、
	// Alias.FullStreamed）与其他入口的同名请求一致。只带 full- 的流式请求按 full- 的开关判断（LONG_OUTPUT_ENABLED 不管它）
	stackedStreamedAlias := aistudio.RequestAlias{Long: true, Full: true, FullStreamed: true}
	fullStreamedAlias := aistudio.RequestAlias{Full: true, FullStreamed: true}
	for _, test := range []struct {
		name               string
		long, full         bool
		alias              *aistudio.RequestAlias
		longOn, antiOn     bool
		wantLong, wantFull bool
		legacy             bool
		note, prefix       string
		aliasLong          bool
	}{
		{name: "叠加、只关抗截断", long: true, full: true, longOn: true, wantLong: true, legacy: true,
			note: stackedFullDisabledNote, prefix: "模型名带 long- 前缀已识别"},
		{name: "叠加、只关 long-", long: true, full: true, antiOn: true, wantFull: true,
			note: stackedLongDisabledNote, prefix: "模型名带 full- 前缀已识别"},
		{name: "叠加、两个都关", long: true, full: true, note: stackedBothDisabledNote},
		{name: "叠加流式、只关抗截断", long: true, alias: &stackedStreamedAlias, longOn: true, wantLong: true, legacy: true, aliasLong: true,
			note: stackedFullDisabledNote, prefix: "模型名带 long- 前缀已识别"},
		{name: "叠加流式、只关 long-", long: true, alias: &stackedStreamedAlias, antiOn: true, wantLong: true,
			note: stackedLongDisabledStreamedNote, prefix: "模型名带 full- 前缀已识别"},
		{name: "叠加流式、两个都关", long: true, alias: &stackedStreamedAlias, aliasLong: true, note: stackedBothDisabledNote},
		{name: "full- 流式、关抗截断", long: true, alias: &fullStreamedAlias, longOn: true, note: fullOutputDisabledNote},
		{name: "full- 流式、关 long-", long: true, alias: &fullStreamedAlias, antiOn: true, wantLong: true, prefix: "模型名带 full- 前缀已识别"},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
			probe.setLongOutput(test.longOn, 300)
			probe.setAntiTruncation(antiTruncationSettings{enabled: test.antiOn, maxRounds: 5, wrap: true})
			request := deadlineRequest("req-stacked")
			request.LongOutput, request.FullOutput = test.long, test.full
			request.Alias = test.alias
			probe.prepareAntiTruncation(&request)
			if request.LongOutput != test.wantLong || request.FullOutput != test.wantFull || legacyLongOutput(request) != test.legacy {
				t.Fatalf("LongOutput=%v FullOutput=%v legacy=%v", request.LongOutput, request.FullOutput, legacyLongOutput(request))
			}
			if test.note != "" && progressCount(probe, test.note) != 1 {
				t.Fatalf("说明（%s）: %v", test.note, serviceLogMessages(probe.requests))
			}
			for _, note := range []string{fullOutputDisabledNote, longOutputDisabledNote, stackedBothDisabledNote, stackedLongDisabledNote,
				stackedFullDisabledNote, stackedLongDisabledStreamedNote} {
				if note != test.note && progressLogged(probe, note) {
					t.Fatalf("不应写的说明（%s）: %v", note, serviceLogMessages(probe.requests))
				}
			}
			if test.prefix != "" && !progressLogged(probe, test.prefix) || test.prefix == "" && progressLogged(probe, "前缀已识别") {
				t.Fatalf("已识别（%q）: %v", test.prefix, serviceLogMessages(probe.requests))
			}
			// 叠加流式只关 long- 时去掉名称里的 long-（Alias 换副本，不改调用方的那份）；其他情形 Alias.Long 照旧
			if test.alias != nil && request.Alias.Long != test.aliasLong {
				t.Fatalf("Alias = %+v", request.Alias)
			}
		})
	}
	if !stackedStreamedAlias.Long {
		t.Fatal("prepareAntiTruncation 不应改调用方的 Alias")
	}
	// 建不出续写计划时：full- 请求写“仍扣住输出、写完一次性交付”（不写按普通请求处理），long- 照旧
	for _, test := range []struct {
		attempt continuationAttempt
		want    string
	}{
		{attempt: continuationAttempt{requestID: "req-full-skip", prefix: "full-", full: true, fullOnly: true},
			want: "模型名带 full- 前缀，本次不自动续写：模型目录没有单轮输出上限，仍扣住输出、写完一次性交付"},
		{attempt: continuationAttempt{requestID: "req-long-skip", prefix: "long-"},
			want: "模型名带 long- 前缀，本次不自动续写：模型目录没有单轮输出上限，按普通请求处理"},
	} {
		test.attempt.activity = &upstreamActivity{}
		service.continuationObserver(test.attempt)(aistudio.ContinuationProgress{Stage: aistudio.ContinuationSkipped, Stop: "模型目录没有单轮输出上限"})
		if !progressLogged(service, test.want) {
			t.Fatalf("不续写的说明: %v", serviceLogMessages(service.requests))
		}
	}
}

// TestFullOutputHoldWaitLog 扣住超过首事件等待的提示时间时写“full- 一次性交付：扣住输出直到写完”（不写“等待工具调用”，也不按上游首事件慢
// 写 WARN）
func TestFullOutputHoldWaitLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		upstream := &longRuntimeUpstream{streams: []string{""}, bodies: map[int]func() io.ReadCloser{0: func() io.ReadCloser { return reader }}}
		go func() {
			_, _ = writer.Write([]byte(`[[` + longTextOnlyFrame("第一段，") + `,`))
			time.Sleep(streamStallThreshold + time.Second)
			_, _ = writer.Write([]byte(longTextOnlyFrame("第二段。") + `,` + longTextOnlyFrame("\n[[END]]") + `,[[[null,1]],null,[10,5,15]]]]`))
			_ = writer.Close()
		}()
		service := rescueRuntimeService(t, upstream)
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), time.Minute, time.Hour)
		request := deadlineRequest("req-full-wait")
		limit := int64(8192)
		request.Config.MaxOutputTokens = &limit
		request.FullOutput = true
		result := runDeadlineRequest(t, service, states, request, gc)
		if outcome := summarizeLongRound(result); result.err != nil || outcome.text != "第一段，第二段。" || outcome.finish != "stop" {
			t.Fatalf("err=%v 结果=%+v", result.err, outcome)
		}
		if !progressLogged(service, "full- 一次性交付：扣住输出直到写完 | 已等待=") || progressLogged(service, "等待工具调用") ||
			progressLogged(service, "上游首事件等待") {
			t.Fatalf("等待日志: %v", serviceLogMessages(service.requests))
		}
	})
}

// TestDowngradeGuardReceivedAt 降级判定接在 full- 一次放出的事件流之后（3b）：速度按事件的上游到达时刻（ReceivedAt）计算，结论与不扣住时
// 相同——正常速度不误判成降级，降级速度能判出；不带到达时刻、一次放出时同样的降级速度凑不满判定窗口，判不出（这正是要按到达时刻的原因）
func TestDowngradeGuardReceivedAt(t *testing.T) {
	burst := func(stream bool, spacing time.Duration, cumulative []int64, received bool) error {
		service := guardTestService(t)
		request := aistudio.GenerateRequest{ID: "guard-full", Model: "gemini-guard-test", System: "guard-full-system", Contents: guardContents("q1", "a1", "q2"), Stream: stream}
		gate, rejected := service.prepareDowngradeGate(context.Background(), request, request.Contents)
		if rejected != nil || gate == nil {
			t.Fatal("准备判定失败")
		}
		upstream := make(chan aistudio.Event, len(cumulative)+2)
		start := time.Now().Add(-time.Duration(len(cumulative)) * spacing)
		for index, tokens := range cumulative {
			event := aistudio.Event{Kind: aistudio.EventText, Text: strings.Repeat("字", 20), UpstreamOutputTokens: tokens}
			if received {
				event.ReceivedAt = start.Add(time.Duration(index) * spacing)
			}
			upstream <- event
		}
		upstream <- aistudio.Event{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{OutputTokens: cumulative[len(cumulative)-1]}}
		upstream <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
		close(upstream)
		out, wait := gate.start(context.Background(), func() {}, upstream)
		var waitErr error
		if wait != nil {
			waitErr = wait()
		}
		for range out {
		}
		if waitErr != nil {
			return waitErr
		}
		if err := gate.rejection(); err != nil {
			return err
		}
		return nil
	}
	normal := []int64{10, 110, 210, 310, 410}      // 每秒 100 token
	downgraded := []int64{10, 260, 510, 760, 1010} // 每秒 250 token
	for _, stream := range []bool{false, true} {
		if err := burst(stream, time.Second, normal, true); err != nil {
			t.Fatalf("流式=%v：正常速度不应判为降级: %v", stream, err)
		}
		var downgradedErr *aistudio.ModelDowngradedError
		if err := burst(stream, time.Second, downgraded, true); !errors.As(err, &downgradedErr) {
			t.Fatalf("流式=%v：按到达时刻应判出降级，得到 %v", stream, err)
		}
		if err := burst(stream, time.Second, downgraded, false); err != nil {
			t.Fatalf("流式=%v：不带到达时刻一次放出时凑不满判定窗口（对照），得到 %v", stream, err)
		}
	}
}

// runFullChannelRequest 执行一次只带 full- 的请求，返回这次请求的各次尝试（“账号/通道”）
func runFullChannelRequest(t *testing.T, service *trackedService, recorder *channelRecorder, id string) []string {
	t.Helper()
	request := aistudio.GenerateRequest{
		ID: id, Model: streamTestModel, FullOutput: true, LongOutputDefaultTokens: 300,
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

// TestFullOutputChannelSelection full- 请求与 long- 一样先在所有账号的 Playground 里选号（PlaygroundFirst），所有 Playground 都不可用时才退回
// Build（第 4 步起 Build 上同样扣住、续写与抗截断，写一行写明 full- 的说明）；Build 生成暂停期间也不拿来做 Build 试探
func TestFullOutputChannelSelection(t *testing.T) {
	const accountA, accountB = "full-a@example.com", "full-b@example.com"
	service, pool, recorder := longChannelService(t, accountA, accountB)
	cool := func(accountID string) {
		t.Helper()
		checkedAt := time.Now().Add(90 * time.Minute)
		write, err := pool.TryMarkCooldownIfGeneration(accountID, streamTestModel, pool.ModelAccessGeneration(accountID), checkedAt, checkedAt.Add(2*time.Hour), "测试冷却")
		if err != nil || write != aistudio.CooldownWritten {
			t.Fatalf("写入冷却: %v %v", write, err)
		}
	}
	cool(accountA)
	for index := range 4 {
		if calls := runFullChannelRequest(t, service, recorder, "req-full-select"); len(calls) != 1 || calls[0] != accountB+"/playground" {
			t.Fatalf("第 %d 次尝试 = %v，期望取另一个账号的 Playground", index+1, calls)
		}
	}
	cool(accountB)
	calls := runFullChannelRequest(t, service, recorder, "req-full-fallback")
	note := fmt.Sprintf(longOutputBuildNote, "full-")
	if len(calls) != 1 || !strings.HasSuffix(calls[0], "/build") || !progressLogged(service, note) {
		t.Fatalf("尝试 = %v，期望所有 Playground 都冷却时退回 Build 并写一行说明: %v", calls, serviceLogMessages(service.requests))
	}

	upstream := &buildOffUpstream{}
	accounts := []string{buildOffA, buildOffB, buildOffC}
	probeService, probePool, now := buildOffService(t, upstream, []aistudio.Channel{aistudio.ChannelBuild, aistudio.ChannelPlayground}, accounts, accounts)
	pauseBuildGlobally(t, probeService, accounts...)
	*now = now.Add(buildPauseInterval + time.Minute + buildProbeRelax)
	upstream.recovered.Store(true)
	request := aistudio.GenerateRequest{
		ID: "req-full-probe", Model: buildOffShared, FullOutput: true, LongOutputDefaultTokens: 300,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(probeService.lifecycle, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	go probeService.generateWithRetry(probeService.lifecycle, requestCtx, requestCancel, time.Now(), request, "", events, newGenerationDiagnostics(request, "未发送"))
	for range events {
	}
	if calls := upstream.called(); len(calls) != 1 || !strings.HasSuffix(calls[0], "/playground") || !probePool.BuildGenerationPaused() {
		t.Fatalf("full- 请求的尝试 = %v，期望不拿来做 Build 试探", calls)
	}
}

// TestFullOutputSwitchBeforeContent 只扣住了思考（还没得到正文）就以流尾 403 结束：与普通请求相同按首事件前的错误换号（换到另一个账号写完），
// 不转成 200 + length
func TestFullOutputSwitchBeforeContent(t *testing.T) {
	thought := `[[[[[[null,"想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`
	upstream := &longRuntimeUpstream{streams: []string{
		`[[` + thought + `],[7,"The caller does not have permission"]]`,
		longFrames("换号后写完。", 1, [3]int64{10, 5, 15}),
	}}
	service := rescueRuntimeService(t, upstream)
	states := watchRequestStates(t, service)
	gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
	request := deadlineRequest("req-full-switch")
	limit := int64(8192)
	request.Config.MaxOutputTokens = &limit
	request.FullOutput = true
	result := runDeadlineRequest(t, service, states, request, gc)
	outcome := summarizeLongRound(result)
	if result.err != nil || result.state != "completed" || outcome.text != "换号后写完。" || outcome.finish != "stop" {
		t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
	}
	if accounts := upstream.accounts(); len(accounts) != 2 || accounts[0] == accounts[1] {
		t.Fatalf("各次发送的账号 = %v，期望换到另一个账号", accounts)
	}
}

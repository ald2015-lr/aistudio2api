package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 3 步 at3b（full- 的工具包裹，docs/anti-truncation.md 3.6 与第 5 节第 3 步第 6 条）的生成服务端到端测试：真实的 Playground 解码与续写循环
// （假上游返回 final 调用）经公开协议入口写出，客户端看不到任何 final、函数调用与 tool_calls；请求标志记 wrap；结束说明改写覆盖管理日志、
// ABNORMAL_FINISH_ERROR 的错误与账本错误列、Gemini 原生接口的 finishMessage

// wrapProtocolService 返回经 API 发 full- 请求用的生成服务：模型目录有 function_declarations 能力（能包裹），单轮上限 8192
func wrapProtocolService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = []int{1, 10}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	service.setLongOutput(true, 356)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models := []aistudio.Model{{
		ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true},
	}}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// wrapFinalStream 为一轮包裹的 GenerateContent 流：若干 final 调用（content、more），以 code 结束（结束说明为 message，空为不带）
func wrapFinalStream(code int, message string, chunks ...struct {
	content string
	more    bool
}) string {
	var frames []string
	for _, chunk := range chunks {
		content, _ := json.Marshal(chunk.content)
		frames = append(frames, fmt.Sprintf(`[[[[[[null,null,null,null,null,null,null,null,null,null,["final",[[["content",[null,null,%s]],["more",[null,null,null,%t]]]]]]],"model"]]]]`,
			content, chunk.more))
	}
	finish := fmt.Sprintf(`[null,%d`, code)
	if message != "" {
		quoted, _ := json.Marshal(message)
		finish += `,null,` + string(quoted)
	}
	frames = append(frames, `[[`+finish+`]],null,[10,5,15]]`)
	return `[[` + strings.Join(frames, ",") + `]]`
}

// chunk 为一个 final 调用
func chunk(content string, more bool) struct {
	content string
	more    bool
} {
	return struct {
		content string
		more    bool
	}{content, more}
}

// TestWrapProtocolsEndToEnd 五种入口（OpenAI Chat、Responses、Gemini、Anthropic Messages 的流式与非流式，Interactions 非流式）包裹的 full- 请求：
// 第一轮 stop 而 more=true、第二轮写完时客户端收到还原、拼接后的全文，只有一个正常结束，看不到任何 final、函数调用、tool_use 与
// finish_reason=tool_calls；请求标志记 wrap；时间线写“工具包裹 | 已启用 | 声明=final”与每轮的包裹日志
func TestWrapProtocolsEndToEnd(t *testing.T) {
	finishes := map[string]string{"chat": `"finish_reason":"stop"`, "anthropic": `"stop_reason":"end_turn"`, "responses": "completed",
		"gemini": `"finishReason":"STOP"`, "interactions": `"status":"completed"`}
	for _, endpoint := range fullProtocolEndpoints() {
		if endpoint.name == "interactions-stream" {
			// Interactions 入口的 full- 流式请求退回边写边发（按 long-，不包裹，at3a）
			continue
		}
		t.Run(endpoint.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: []string{
				// 第一轮跟一个空串的 final（more=true）：有效 final 2 个，按 W5 回执续接（恰好 1 个而 more=true 是“发一段就停”，at3c 起立即降级）
				wrapFinalStream(1, "", chunk("第一段，", true), chunk("", true)),
				wrapFinalStream(1, "", chunk("第二段写完。", false)),
			}}
			service := wrapProtocolService(t, upstream)
			admin := &accessLogCapture{}
			recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
			body := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(entries) != 1 || len(upstream.accounts()) != 2 {
				t.Fatalf("状态 %d，访问日志 %d 条，上游 %d 次: %s", recorder.Code, len(entries), len(upstream.accounts()), body)
			}
			if got := protocolText(t, endpoint.name, body); got != "第一段，\n\n第二段写完。" {
				t.Fatalf("正文 = %q: %s", got, body)
			}
			for _, leak := range []string{`"name":"final"`, `final(`, `"tool_calls"`, `"finish_reason":"tool_calls"`, `"tool_use"`, "functionCall", `"function_call"`, `"more":`} {
				if strings.Contains(body, leak) {
					t.Fatalf("客户端不应看到 %s: %s", leak, body)
				}
			}
			format := strings.TrimSuffix(endpoint.name, "-stream")
			if format == "responses" {
				if got := responsesFinishes(t, endpoint.name, body); len(got) != 1 || got[0] != finishes[format] {
					t.Fatalf("结束 = %q: %s", got, body)
				}
			} else if count := strings.Count(body, finishes[format]); count != 1 {
				t.Fatalf("结束写法 %s 出现 %d 次: %s", finishes[format], count, body)
			}
			if flags := "," + entries[0].RequestFlags + ","; !strings.Contains(flags, ",full,wrap,no_tools,") {
				t.Fatalf("请求标志 = %q，期望补上 wrap", entries[0].RequestFlags)
			}
			if entries[0].Recovery != "recovered:more" {
				t.Fatalf("recovery = %q", entries[0].Recovery)
			}
			// 回复指纹按包裹还原、拼接后的全文算
			digest := sha256.Sum256([]byte("第一段，\n\n第二段写完。"))
			if entries[0].ReplyHash != hex.EncodeToString(digest[:])[:12] {
				t.Fatalf("reply_hash = %q", entries[0].ReplyHash)
			}
			if !progressLogged(service, "工具包裹 | 已启用 | 声明=final") || !progressLogged(service, "工具包裹 | 第 2 轮 | 段数=1") ||
				!progressLogged(service, "方式=包裹续写") {
				t.Fatalf("时间线: %v", serviceLogMessages(service.requests))
			}
			for _, request := range upstream.requests {
				if !strings.Contains(request, `"final"`) || strings.Contains(request, endMarkerRule) {
					t.Fatalf("包裹的请求应声明 final、不加结束标记")
				}
			}
		})
	}
}

// TestWrapFinishMessageAbnormal 结束说明改写在生成服务一侧的几处：第一轮以 malformed_function_call 结束、上游结束说明里是 final(content=…)，交出前
// 重新生成 1 次仍是工具类原因：ABNORMAL_FINISH_ERROR 打开时 502，访问日志与账本错误列、管理日志的“上游结束说明”与重新生成说明里都只有
// Upstream function call omitted: final (N characters)；Gemini 原生接口照现有方式结束时 finishMessage 同样只有改写后的文字
func TestWrapFinishMessageAbnormal(t *testing.T) {
	secret := "这是回复的正文内容"
	message := `Malformed function call: print(default_api.final(content="` + secret + `", more=True))`
	rewritten := fmt.Sprintf("Upstream function call omitted: final (%d characters)", utf8.RuneCountInString(message))
	check := func(t *testing.T, service *trackedService, texts ...string) {
		t.Helper()
		for _, line := range append(serviceLogMessages(service.requests), texts...) {
			if strings.Contains(line, secret) || strings.Contains(line, "final(") {
				t.Fatalf("不应出现包裹的正文与 final(: %s", line)
			}
		}
		if !progressLogged(service, "上游结束说明") || !progressLogged(service, rewritten) {
			t.Fatalf("管理日志应只带改写后的结束说明: %v", serviceLogMessages(service.requests))
		}
	}
	t.Run("ABNORMAL_FINISH_ERROR", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{wrapFinalStream(10, message), wrapFinalStream(10, message)}}
		service := wrapProtocolService(t, upstream)
		service.setAbnormalFinishError(true)
		admin := &accessLogCapture{}
		recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions",
			`{"model":"full-test-model","messages":[{"role":"user","content":"hi"}]}`)
		if recorder.Code != http.StatusBadGateway || len(entries) != 1 || len(upstream.accounts()) != 2 {
			t.Fatalf("状态 %d，访问日志 %d 条，上游 %d 次: %s", recorder.Code, len(entries), len(upstream.accounts()), recorder.Body.String())
		}
		row := requestRow(entries[0], time.Now())
		if !strings.Contains(entries[0].Error, rewritten) || !strings.Contains(row.Error, rewritten) {
			t.Fatalf("错误应只带改写后的结束说明: %q / %q", entries[0].Error, row.Error)
		}
		check(t, service, entries[0].Error, row.Error, recorder.Body.String())
	})
	t.Run("Gemini finishMessage", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{wrapFinalStream(10, message), wrapFinalStream(10, message)}}
		service := wrapProtocolService(t, upstream)
		admin := &accessLogCapture{}
		recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin,
			"/v1beta/models/full-test-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		body := recorder.Body.String()
		if recorder.Code != http.StatusOK || len(entries) != 1 || !strings.Contains(body, `"finishMessage":"`+rewritten+`"`) {
			t.Fatalf("状态 %d: %s", recorder.Code, body)
		}
		check(t, service, body, entries[0].Error)
	})
}

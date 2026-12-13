package app

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 2 步子步（工具相关）的端到端测试：真实的 Playground 解码与续写循环（假上游）经公开协议入口写出。带函数声明的 long- 请求在续写轮
// 出现函数调用时照常交出、随即停止（OpenAI 结束原因 tool_calls）；带 Google 内置工具的 long- 请求各轮的来源带轮次经生成服务交到协议层，
// Gemini 非流式合并成一份；同因护栏状态每个请求一份（换号的各次尝试共用）

// toolProtocolService 返回支持函数声明、联网搜索与代码执行的 long- 生成服务（upstream 按调用顺序返回 streams）
func toolProtocolService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	// 能力码：1 对话、9 代码执行、10 函数声明、12 联网搜索
	row[64] = []int{1, 9, 10, 12}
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
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true, "google_search": true, "code_execution": true}}}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// rawStream 把帧接成一个 GenerateContent 流（没有完成帧时按断流）
func rawStream(frames ...string) string {
	return `[[` + strings.Join(frames, ",") + `]]`
}

// TestAntiTruncationToolCallsEndToEnd 带函数声明的 long- 请求：第一轮正文半截断流、救援轮出现函数调用 → 调用照常交出、随即停止，OpenAI Chat
// 的结束原因为 tool_calls（流式与非流式），不带 provider_finish_reason；救援轮的工具声明与第一轮相同
func TestAntiTruncationToolCallsEndToEnd(t *testing.T) {
	tools := `"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]`
	for _, stream := range []bool{false, true} {
		upstream := &longRuntimeUpstream{streams: []string{
			rawStream(longTextOnlyFrame("前半段，")),
			rawStream(longTextOnlyFrame("我查一下。"), `[[[[[[null,null,null,null,null,null,null,null,null,null,["lookup"]]],"model"]]]]`,
				`[[[null,1]],null,[10,5,15]]`),
		}}
		service := toolProtocolService(t, upstream)
		admin := &accessLogCapture{}
		body := `{"model":"long-` + testRuntimeModel + `","max_tokens":8192,` + tools + `,"messages":[{"role":"user","content":"查一下"}]}`
		if stream {
			body = `{"model":"long-` + testRuntimeModel + `","stream":true,"max_tokens":8192,` + tools + `,"messages":[{"role":"user","content":"查一下"}]}`
		}
		recorder, _ := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions", body)
		text := recorder.Body.String()
		if recorder.Code != http.StatusOK || !strings.Contains(text, `"finish_reason":"tool_calls"`) || strings.Contains(text, "provider_finish_reason") ||
			!strings.Contains(text, `"name":"lookup"`) {
			t.Fatalf("stream=%v：状态 %d 响应 %s", stream, recorder.Code, text)
		}
		if got := protocolText(t, map[bool]string{false: "chat", true: "chat-stream"}[stream], text); got != "前半段，我查一下。" {
			t.Fatalf("stream=%v：正文 = %q", stream, got)
		}
		if calls := upstream.accounts(); len(calls) != 2 {
			t.Fatalf("stream=%v：上游调用 %d 次", stream, len(calls))
		}
	}
}

// TestAntiTruncationMultiRoundSourcesEndToEnd 带 Google 内置工具的 long- 请求：第一轮带来源后断流、救援轮又带自己的来源，Gemini 非流式合并成
// 一份（后一轮的下标偏移），流式每块带本轮自己的来源；各轮的轮次经生成服务原样交到协议层
func TestAntiTruncationMultiRoundSourcesEndToEnd(t *testing.T) {
	grounding := func(uri string, start, end int) string {
		return `[[[null,null,null,null,null,null,null,[null,[[["` + uri + `","标题"]]],[[[0,` + itoa(int64(start)) + `,` + itoa(int64(end)) + `],[0]]]]]]]`
	}
	streams := func() []string {
		return []string{
			rawStream(longTextOnlyFrame("第一轮"), grounding("https://example.com/a", 0, 9)),
			rawStream(longTextOnlyFrame("第二轮"), grounding("https://example.com/b", 0, 9), `[[[null,1]],null,[10,5,15]]`),
		}
	}
	upstream := &longRuntimeUpstream{streams: streams()}
	service := toolProtocolService(t, upstream)
	admin := &accessLogCapture{}
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"googleSearch":{}}]}`
	recorder, _ := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin,
		"/v1beta/models/long-"+testRuntimeModel+":generateContent", body)
	var response struct {
		Candidates []struct {
			GroundingMetadata struct {
				GroundingChunks []struct {
					Web struct{ URI string } `json:"web"`
				} `json:"groundingChunks"`
				GroundingSupports []struct {
					Segment               struct{ StartIndex, EndIndex int } `json:"segment"`
					GroundingChunkIndices []int                              `json:"groundingChunkIndices"`
				} `json:"groundingSupports"`
			} `json:"groundingMetadata"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); recorder.Code != http.StatusOK || err != nil || len(response.Candidates) != 1 {
		t.Fatalf("状态 %d 响应 %s", recorder.Code, recorder.Body.String())
	}
	metadata := response.Candidates[0].GroundingMetadata
	if len(metadata.GroundingChunks) != 2 || metadata.GroundingChunks[1].Web.URI != "https://example.com/b" || len(metadata.GroundingSupports) != 2 ||
		!slices.Equal(metadata.GroundingSupports[1].GroundingChunkIndices, []int{1}) || metadata.GroundingSupports[1].Segment.StartIndex != 9 {
		t.Fatalf("合并后的来源 = %+v，期望两轮依次追加、后一轮下标偏移、片段换算到合并正文", metadata)
	}

	upstream = &longRuntimeUpstream{streams: streams()}
	service = toolProtocolService(t, upstream)
	recorder, _ = postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin,
		"/v1beta/models/long-"+testRuntimeModel+":streamGenerateContent?alt=sse", body)
	chunks := 0
	for _, document := range sseDocuments(t, recorder.Body.String()) {
		candidates, _ := document["candidates"].([]any)
		for _, item := range candidates {
			candidate, _ := item.(map[string]any)
			metadata, _ := candidate["groundingMetadata"].(map[string]any)
			if metadata == nil {
				continue
			}
			chunks++
			sources, _ := metadata["groundingChunks"].([]any)
			supports, _ := metadata["groundingSupports"].([]any)
			for _, supportItem := range supports {
				support, _ := supportItem.(map[string]any)
				indices, _ := support["groundingChunkIndices"].([]any)
				for _, index := range indices {
					if value, _ := index.(float64); int(value) >= len(sources) {
						t.Fatalf("流式的每块来源应自洽: %v", metadata)
					}
				}
			}
		}
	}
	if chunks != 2 {
		t.Fatalf("流式应逐块写出两份来源，得到 %d: %s", chunks, recorder.Body.String())
	}
}

// TestSameCauseGuardPerRequest 同因护栏状态每个请求一份、换号的各次尝试共用（在 generateWithRetry 里建）：第一个账号在首事件前以额度 429 结束、
// 换号后的尝试照常完成，“提示里要求联网搜索，但请求没有开启搜索工具”的说明整个请求只写一行；救援轮加工具说明写一行进度
func TestSameCauseGuardPerRequest(t *testing.T) {
	upstream := &longRuntimeUpstream{
		streams: []string{
			"",
			rawStream(longTextOnlyFrame("前半段，"), `[[[null,12]],null,[10,5,15]]`),
			rawStream(longTextOnlyFrame("接着写完。"), `[[[null,1]],null,[10,5,15]]`),
		},
		errs: map[int]error{0: &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted"}},
	}
	service := toolProtocolService(t, upstream)
	admin := &accessLogCapture{}
	body := `{"model":"long-` + testRuntimeModel + `","max_tokens":8192,"messages":[{"role":"user","content":"请联网搜索一下最新消息"}]}`
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions", body)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "前半段，接着写完。") {
		t.Fatalf("状态 %d 响应 %s", recorder.Code, recorder.Body.String())
	}
	if accounts := upstream.accounts(); len(accounts) != 3 || accounts[0] == accounts[1] || accounts[1] != accounts[2] {
		t.Fatalf("各次发送的账号 = %v，期望第一个账号 429 后换号、续写在新账号上", accounts)
	}
	if count := progressCount(service, "提示里要求联网搜索，但请求没有开启搜索工具"); count != 1 {
		t.Fatalf("联网说明写了 %d 行，期望整个请求一行: %v", count, serviceLogMessages(service.requests))
	}
	if !progressLogged(service, "抗截断 | 已加工具说明 | 原因=上一次 unexpected_tool_call | 类型=无可用工具") {
		t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
	}
	if len(entries) != 1 || !strings.Contains(entries[0].Recovery, ";hint") || !strings.Contains(entries[0].RequestFlags, "ask_search") {
		t.Fatalf("访问日志 = %+v", entries)
	}
}

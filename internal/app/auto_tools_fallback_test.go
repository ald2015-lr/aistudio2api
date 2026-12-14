package app

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 自动打开内置工具失败兜底经公开协议入口与生成服务的测试（docs/auto-tools.md 10.I 中普通请求的兜底场景、10.I3 的 Gemini HideThinking、10.G1、10.G2、
// 10.E8 的 ABNORMAL_FINISH_ERROR=true）。假上游，不联网

// 上游的帧：第二次思考（与金样里的第一次思考区分）与“10 + call:code_execution{…}”
const (
	autoFallbackThought2 = `[[[[[[null,"再想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`
	autoFallbackCode10   = `[[[null,10,null,"Malformed function call: call:code_execution{code:print(2**10)}"]],null,[10,5,15]]`
	autoFallbackURL12    = `[[[null,12,null,"print(default_api.url_context(url='https://example.com/a'))"]],null,[10,5,15]]`
)

// autoFallbackLogs 返回请求日志里包含 marker 的行
func autoFallbackLogs(service *trackedService, marker string) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var lines []string
	for _, entry := range service.requests.logs {
		if strings.Contains(entry.Message, marker) {
			lines = append(lines, entry.Message)
		}
	}
	return lines
}

// TestAutoToolsFallbackEntries 见 docs/auto-tools.md 10.I（普通请求的兜底场景）：提示“最新新闻”（命中 4.8、不命中提前开）、第 1 次上游思考 + 10 +
// call:google_search{…}、第 2 次思考 + 带来源的回答：每个入口流式与非流式上游都发 2 次（第 2 次带搜索），客户端只看到成功那次（没有第 1 次的思考），
// 访问日志（账本 req_flags）补 regen_search 与 auto_used
func TestAutoToolsFallbackEntries(t *testing.T) {
	for _, entry := range []struct{ name, path, body string }{
		{"chat", "/v1/chat/completions", `{"model":"test-model","messages":[{"role":"user","content":"最新新闻"}]}`},
		{"chat-stream", "/v1/chat/completions", `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"responses", "/v1/responses", `{"model":"test-model","input":"最新新闻"}`},
		{"responses-stream", "/v1/responses", `{"model":"test-model","stream":true,"input":"最新新闻"}`},
		{"gemini", "/v1beta/models/test-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"最新新闻"}]}]}`},
		{"gemini-stream", "/v1beta/models/test-model:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"最新新闻"}]}]}`},
		{"anthropic", "/v1/messages", `{"model":"test-model","max_tokens":8192,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"anthropic-stream", "/v1/messages", `{"model":"test-model","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"interactions", "/v1beta/interactions", `{"model":"test-model","input":"最新新闻"}`},
		{"interactions-stream", "/v1beta/interactions", `{"model":"test-model","input":"最新新闻","stream":true}`},
	} {
		t.Run(entry.name, func(t *testing.T) {
			upstream := &autoToolsEntryUpstream{streams: []string{
				autoGoldenStream(autoGoldenThought, autoGoldenSearch10), autoGoldenStream(autoFallbackThought2, autoGoldenSources, autoGoldenStop),
			}}
			service := autoToolsEntryService(t, upstream, "early")
			recorder, bodies, entries := autoToolsPost(t, service, upstream, entry.path, entry.body)
			text := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(bodies) != 2 || strings.Contains(bodies[0], autoSearchWire) || !strings.Contains(bodies[1], autoSearchWire) {
				t.Fatalf("状态 %d，上游 %d 次：%v\n%s", recorder.Code, len(bodies), bodies, text)
			}
			if strings.Contains(text, "先想一想") || !strings.Contains(text, "带来源的回答") {
				t.Fatalf("客户端只应看到成功那次：%s", text)
			}
			if len(entries) != 1 || entries[0].RequestFlags != "no_tools,regen_search,auto_used" {
				t.Fatalf("访问日志的请求标志 = %+v", entries)
			}
			if lines := autoFallbackLogs(service, "自动打开内置工具 | 客户端还没收到内容，模型去调没开的 google_search：同账号打开它重新生成 | 第 1/2 次"); len(lines) != 1 {
				t.Fatalf("L3 应写一行：%q", lines)
			}
		})
	}
}

// TestAutoToolsFallbackGeminiHideThinking 见 docs/auto-tools.md 10.I3：Gemini 入口 includeThoughts=false（HideThinking）时带签名的思考换成签名事件后同样
// 扣住，兜底后客户端只收到成功那次的签名，不交出第 1 次的签名
func TestAutoToolsFallbackGeminiHideThinking(t *testing.T) {
	signed := func(text, signature string) string {
		return `[[[[[[null,"` + text + `",null,null,null,null,null,null,null,null,null,null,true,null,"` + signature + `"]],"model"]]]]`
	}
	for _, path := range []string{"/v1beta/models/test-model:generateContent", "/v1beta/models/test-model:streamGenerateContent?alt=sse"} {
		upstream := &autoToolsEntryUpstream{streams: []string{
			autoGoldenStream(signed("第一次", "sig-first"), autoGoldenSearch10), autoGoldenStream(signed("第二次", "sig-second"), autoGoldenText, autoGoldenStop),
		}}
		service := autoToolsEntryService(t, upstream, "early")
		recorder, bodies, _ := autoToolsPost(t, service, upstream, path,
			`{"contents":[{"role":"user","parts":[{"text":"最新新闻"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":false}}}`)
		text := recorder.Body.String()
		if recorder.Code != http.StatusOK || len(bodies) != 2 || strings.Contains(text, "sig-first") || !strings.Contains(text, "sig-second") ||
			strings.Contains(text, "第一次") || strings.Contains(text, "第二次") {
			t.Fatalf("%s：状态 %d，上游 %d 次，响应 %s", path, recorder.Code, len(bodies), text)
		}
	}
}

// TestAutoToolsFallbackAbnormalFinish 见 docs/auto-tools.md 10.E8 与 5.7：两种工具各兜底一次（1/2、2/2），第 3 次仍以 10 结束、客户端什么都没收到：
// ABNORMAL_FINISH_ERROR=true 时照原规则返回 502，文案 “tried 3 times”（含兜底那两次）
func TestAutoToolsFallbackAbnormalFinish(t *testing.T) {
	upstream := &autoToolsEntryUpstream{streams: []string{
		autoGoldenStream(autoGoldenSearch10), autoGoldenStream(autoFallbackCode10), autoGoldenStream(autoFallbackURL12),
	}}
	service := autoToolsEntryService(t, upstream, "early")
	service.setAbnormalFinishError(true)
	recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/chat/completions", `{"model":"test-model","messages":[{"role":"user","content":"你好"}]}`)
	text := recorder.Body.String()
	if recorder.Code != http.StatusBadGateway || !strings.Contains(text, "(tried 3 times)") || len(bodies) != 3 {
		t.Fatalf("状态 %d，上游 %d 次，响应 %s", recorder.Code, len(bodies), text)
	}
	if !strings.Contains(bodies[1], autoSearchWire) || !strings.Contains(bodies[2], `[[null,null,null,[null,[[]]]],[[]]]`) {
		t.Fatalf("第 2、3 次应依次加上搜索与代码执行：%v", bodies[1:])
	}
	if len(entries) != 1 || entries[0].RequestFlags != "no_tools,regen_search,regen_code,want_url" {
		t.Fatalf("访问日志的请求标志 = %+v", entries)
	}
}

// autoQuotaError 为带 quota_metric 的模型额度 429（与工具无关，app 层照原规则冷却、换号）
func autoQuotaError() *aistudio.RPCError {
	return &aistudio.RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message: "Quota exceeded for quota metric 'Generate requests' and limit 'Generate requests per minute per user'.",
		Metadata: map[string]string{
			"quota_limit_value": "12", "quota_unit": "1/min/{project}/{user}", "window_start_time": strconv.FormatInt(time.Now().Unix(), 10),
			"quota_metric": "alkalimakersuite-pa.googleapis.com/generate_requests_global", "quota_limit": "GeneratePerMinutePerProjectPerUser",
		},
	}
}

// TestAutoToolsFallbackSwitch 见 docs/auto-tools.md 10.G1：第 1 个账号的第 1 次发送思考 + 10 + call:google_search（非流式，思考扣住），兜底打开搜索后，
// 重新生成的那次发送遇到带 quota_metric 的模型额度 429 → 换号：被放弃那次扣住的思考丢掉、不交给客户端（否则 app 层按“已交出”不再换号，返回 429）；
// 第 2 个账号第一次发送就带搜索（AutoToolState 记下的兜底打开过的工具），重新生成次数共用（第 2 个账号再以 10 + call:code_execution 结束时兜底打开代码执行，
// 为第 2/2 次）
func TestAutoToolsFallbackSwitch(t *testing.T) {
	upstream := &autoToolsEntryUpstream{
		streams: []string{
			autoGoldenStream(autoGoldenThought, autoGoldenSearch10), "", autoGoldenStream(autoFallbackCode10), autoGoldenStream(autoGoldenSources, autoGoldenStop),
		},
		errs: map[int]error{1: autoQuotaError()},
	}
	service := autoToolsEntryService(t, upstream, "early")
	recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/chat/completions", `{"model":"test-model","messages":[{"role":"user","content":"你好"}]}`)
	_, accounts := upstream.sent()
	if recorder.Code != http.StatusOK || len(bodies) != 4 || accounts[0] != accounts[1] || accounts[1] == accounts[2] || accounts[2] != accounts[3] {
		t.Fatalf("状态 %d，账号 %v，响应 %s", recorder.Code, accounts, recorder.Body.String())
	}
	if text := recorder.Body.String(); strings.Contains(text, "先想一想") || !strings.Contains(text, "带来源的回答") {
		t.Fatalf("不应交出被放弃那次扣住的思考：%s", text)
	}
	if strings.Contains(bodies[0], autoSearchWire) || !strings.Contains(bodies[1], autoSearchWire) || !strings.Contains(bodies[2], autoSearchWire) ||
		!strings.Contains(bodies[3], `[[null,null,null,[null,[[]]]],[[]]]`) {
		t.Fatalf("第 2 个账号第一次发送就应带搜索，兜底再加代码执行：%v", bodies)
	}
	if lines := autoFallbackLogs(service, "自动打开内置工具 | 客户端还没收到内容，模型去调没开的 code_execution：同账号打开它重新生成 | 第 2/2 次"); len(lines) != 1 {
		t.Fatalf("重新生成次数应共用（第 2/2 次）：%q", lines)
	}
	if len(entries) != 1 || entries[0].RequestFlags != "no_tools,regen_search,regen_code,auto_used" {
		t.Fatalf("访问日志的请求标志 = %+v", entries)
	}
}

// TestAutoToolsFallbackModelFallback 见 docs/auto-tools.md 10.G2：源模型的第 1 次发送兜底打开搜索、重新生成的那次遇到模型额度 429，唯一的账号冷却后按
// MODEL_FALLBACKS 改用不支持搜索的目标模型：目标那次不带搜索、写 L2（这次的模型不支持兜底打开过的 google_search）；目标不因自动工具被跳过（app 层的请求里
// 从来没有自动工具，FallbackTargetUnsupported 不受影响）
func TestAutoToolsFallbackModelFallback(t *testing.T) {
	const source, target = "test-auto-source", "test-auto-target"
	var mu sync.Mutex
	var bodies, models []string
	transport := aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
		if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
			lease.RecordGenerationSent()
		}
		mu.Lock()
		index := len(bodies)
		bodies = append(bodies, string(rpc.Body))
		models = append(models, strings.TrimPrefix(request.Model, "models/"))
		mu.Unlock()
		var stream string
		switch index {
		case 0:
			stream = autoGoldenStream(autoGoldenSearch10)
		case 1:
			return nil, autoQuotaError()
		default:
			stream = autoGoldenStream(autoGoldenText, autoGoldenStop)
		}
		return &aistudio.RPCResponse{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}},
			Body: io.NopCloser(strings.NewReader(stream)),
		}, nil
	})
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: transport})
	if err != nil {
		t.Fatal(err)
	}
	sourceRow, targetRow := catalogTestRow(source, 0.7), catalogTestRow(target, 0.7)
	sourceRow[6], targetRow[6] = 8192, 8192
	sourceRow[64] = []int{1, 9, 10, 12, 13}
	catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, sourceRow, targetRow)))
	if err != nil {
		t.Fatal(err)
	}
	const account = "alice@example.com"
	client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, catalog)
	service, pool := runningGenerateService(t, nil, context.Background(), 15*time.Minute, account)
	models2 := []aistudio.Model{
		{ID: source, Name: source, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true, "google_search": true, "browse": true, "code_execution": true}},
		{ID: target, Name: target, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	if err := pool.SetCatalog(account, aistudio.BenefitTierFree, models2); err != nil {
		t.Fatal(err)
	}
	service.replaceModelSnapshot(models2)
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		t.Fatal(err)
	}
	service.service = pooled
	service.egress = newEgressGuard(pool, service.requests)
	service.setModelFallbacks(source+"="+target, config.ModelFallbackScopeAll)
	service.setAutoBuiltinTools("early")
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions",
		`{"model":"`+source+`","messages":[{"role":"user","content":"你好"}]}`)
	mu.Lock()
	defer mu.Unlock()
	if recorder.Code != http.StatusOK || len(bodies) != 3 || models[2] != target {
		t.Fatalf("状态 %d，上游模型 %v，响应 %s", recorder.Code, models, recorder.Body.String())
	}
	if !strings.Contains(bodies[1], autoSearchWire) || strings.Contains(bodies[2], autoSearchWire) {
		t.Fatalf("源模型的重新生成应带搜索、目标不带：%v", bodies)
	}
	if lines := autoFallbackLogs(service, "自动打开内置工具 | 不提前打开 google_search：这次的模型不支持兜底打开过的 google_search"); len(lines) != 1 {
		t.Fatalf("目标那次应写 L2：%q", lines)
	}
	if lines := autoFallbackLogs(service, "不支持请求的工具"); len(lines) != 0 {
		t.Fatalf("目标不应因自动工具被跳过：%q", lines)
	}
	if len(entries) != 1 || !strings.Contains(entries[0].RequestFlags, "regen_search") {
		t.Fatalf("访问日志 = %+v", entries)
	}
}

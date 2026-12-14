package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 自动打开内置工具第一段经公开协议入口的测试（docs/auto-tools.md 10.I1–I5 的提前开部分、10.D7）：提前打开的搜索、代码执行在五种入口上的来源与代码写法，
// Anthropic 入口对自动打开的搜索不输出搜索块、不报搜索次数（与 -online 对照），客户端只带协议层丢掉的工具写法时不动手；换号后 L1 不重复。假上游，不联网

// autoToolsEntryUpstream 为入口测试的上游：按发送顺序返回 streams，errs 中同一下标非空时以它失败；记下每次发送的账号与请求体
type autoToolsEntryUpstream struct {
	mu       sync.Mutex
	streams  []string
	errs     map[int]error
	bodies   []string
	accounts []string
	// delays 为第 index 次（从 0 计）发送返回前的等待（模拟上游首事件慢；上下文取消时提前返回）。设置了它时每次发送另报告“向上游发送”阶段
	// （首事件超时从这一刻起算，与 longRuntimeUpstream 相同）
	delays map[int]time.Duration
}

func (upstream *autoToolsEntryUpstream) protected() aistudio.ProtectedTransport {
	return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
		account := request.AccountID
		if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
			lease.RecordGenerationSent()
			account = lease.Account().ID
		}
		upstream.mu.Lock()
		index := len(upstream.bodies)
		upstream.bodies = append(upstream.bodies, string(rpc.Body))
		upstream.accounts = append(upstream.accounts, account)
		upstream.mu.Unlock()
		if upstream.delays != nil {
			aistudio.ReportRequestPhaseForTest(ctx, aistudio.RequestPhaseSendingUpstream)
		}
		if delay := upstream.delays[index]; delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := upstream.errs[index]; err != nil {
			return nil, err
		}
		if index >= len(upstream.streams) {
			return nil, io.ErrUnexpectedEOF
		}
		return &aistudio.RPCResponse{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}},
			Body: io.NopCloser(strings.NewReader(upstream.streams[index])),
		}, nil
	})
}

func (upstream *autoToolsEntryUpstream) sent() ([]string, []string) {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return append([]string(nil), upstream.bodies...), append([]string(nil), upstream.accounts...)
}

// autoToolsEntryService 返回目录带三种内置工具能力的生成服务（同金样），自动打开内置工具设为 mode
func autoToolsEntryService(t *testing.T, upstream *autoToolsEntryUpstream, mode string) *trackedService {
	t.Helper()
	service := autoToolsGoldenService(t, &autoToolsGoldenUpstream{})
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = []int{1, 9, 10, 12, 13}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"alice@example.com", "bob@example.com"} {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service.service = client
	service.setAutoBuiltinTools(mode)
	return service
}

// autoToolsPost 经公开协议入口发一个请求，返回响应、上游请求体与访问日志
func autoToolsPost(t *testing.T, service *trackedService, upstream *autoToolsEntryUpstream, path, body string) (*httptest.ResponseRecorder, []string, []api.AccessLog) {
	t.Helper()
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, path, body)
	bodies, _ := upstream.sent()
	return recorder, bodies, entries
}

const autoSearchWire = `[[null,null,null,[null,[[]]]]]`

// TestAutoToolsEarlyEntries 见 docs/auto-tools.md 10.I1–I5（提前开的来源形态）：提示“网络搜索最新新闻”、上游带搜索查询与来源时
//   - OpenAI Chat：annotations 带 url_citation（非流式在 message 上，流式在末尾）；代码执行以 Markdown 进正文
//   - Responses：只有 annotations，没有 web_search_call 项；代码执行有 code_interpreter_call 项
//   - Gemini：groundingMetadata
//   - Anthropic：没有 server_tool_use/web_search_tool_result 块、用量里没有 server_tool_use，正文末尾有 Sources: 列表（流式与非流式）
//   - Interactions（非 Omni）：正文正常、不输出来源
//
// 上游请求第 7 项为搜索，访问日志（账本 req_flags）补 auto_search、auto_used
func TestAutoToolsEarlyEntries(t *testing.T) {
	search := autoGoldenStream(autoGoldenSources, autoGoldenStop)
	for _, entry := range []struct {
		name, path, body string
		has, lacks       []string
	}{
		{"chat", "/v1/chat/completions", `{"model":"test-model","messages":[{"role":"user","content":"网络搜索最新新闻"}]}`,
			[]string{`"annotations":[{"type":"url_citation"`, `"url":"https://example.com/a"`}, nil},
		{"chat-stream", "/v1/chat/completions", `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`,
			[]string{`"annotations":[{"type":"url_citation"`}, nil},
		{"responses", "/v1/responses", `{"model":"test-model","input":"网络搜索最新新闻"}`,
			[]string{`"annotations":[`, `"url":"https://example.com/a"`}, []string{"web_search_call"}},
		{"responses-stream", "/v1/responses", `{"model":"test-model","stream":true,"input":"网络搜索最新新闻"}`,
			[]string{`"annotations":[`}, []string{"web_search_call"}},
		{"gemini", "/v1beta/models/test-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}]}`,
			[]string{`"groundingMetadata":`, `"webSearchQueries":["最新新闻"]`}, nil},
		{"gemini-stream", "/v1beta/models/test-model:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}]}`,
			[]string{`"groundingMetadata":`}, nil},
		{"anthropic", "/v1/messages", `{"model":"test-model","max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`,
			[]string{`Sources:`, `https://example.com/a`}, []string{"server_tool_use", "web_search_tool_result", "web_search_requests"}},
		{"anthropic-stream", "/v1/messages", `{"model":"test-model","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`,
			[]string{`Sources:`, `https://example.com/a`}, []string{"server_tool_use", "web_search_tool_result", "web_search_requests"}},
		{"interactions", "/v1beta/interactions", `{"model":"test-model","input":"网络搜索最新新闻"}`,
			[]string{`带来源的回答`}, []string{"example.com/a", "grounding"}},
		{"interactions-stream", "/v1beta/interactions", `{"model":"test-model","input":"网络搜索最新新闻","stream":true}`,
			[]string{`带来源的回答`}, []string{"example.com/a", "grounding"}},
	} {
		t.Run(entry.name, func(t *testing.T) {
			upstream := &autoToolsEntryUpstream{streams: []string{search}}
			service := autoToolsEntryService(t, upstream, "early")
			recorder, bodies, entries := autoToolsPost(t, service, upstream, entry.path, entry.body)
			text := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], autoSearchWire) {
				t.Fatalf("状态 %d，上游 %d 次：%v\n%s", recorder.Code, len(bodies), bodies, text)
			}
			for _, want := range entry.has {
				if !strings.Contains(text, want) {
					t.Fatalf("响应应有 %s：%s", want, text)
				}
			}
			for _, unwanted := range entry.lacks {
				if strings.Contains(text, unwanted) {
					t.Fatalf("响应不应有 %s：%s", unwanted, text)
				}
			}
			if len(entries) != 1 || entries[0].RequestFlags != "no_tools,auto_search,auto_used" {
				t.Fatalf("访问日志的请求标志 = %+v", entries)
			}
		})
	}
	// 代码执行：OpenAI Chat 以 Markdown 进正文，Responses 有 code_interpreter_call 项，Gemini 为原生 part，Anthropic 以 Markdown 进正文
	code := autoGoldenStream(autoGoldenCode, autoGoldenText, autoGoldenStop)
	for _, entry := range []struct{ name, path, body, want string }{
		{"chat", "/v1/chat/completions", `{"model":"test-model","messages":[{"role":"user","content":"运行这段代码"}]}`, "```"},
		{"responses", "/v1/responses", `{"model":"test-model","input":"运行这段代码"}`, `"type":"code_interpreter_call"`},
		{"gemini", "/v1beta/models/test-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"运行这段代码"}]}]}`, `"executableCode":`},
		{"anthropic", "/v1/messages", `{"model":"test-model","max_tokens":8192,"messages":[{"role":"user","content":"运行这段代码"}]}`, "```"},
	} {
		t.Run("代码执行/"+entry.name, func(t *testing.T) {
			upstream := &autoToolsEntryUpstream{streams: []string{code}}
			service := autoToolsEntryService(t, upstream, "early")
			recorder, bodies, entries := autoToolsPost(t, service, upstream, entry.path, entry.body)
			if recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], `null,[[[]]],null`) {
				t.Fatalf("状态 %d，上游请求应带代码执行：%v", recorder.Code, bodies)
			}
			if !strings.Contains(recorder.Body.String(), entry.want) {
				t.Fatalf("响应应有 %s：%s", entry.want, recorder.Body.String())
			}
			if len(entries) != 1 || entries[0].RequestFlags != "no_tools,auto_code,auto_used" {
				t.Fatalf("访问日志的请求标志 = %+v", entries)
			}
		})
	}
}

// TestAutoToolsAnthropicOnlineContrast 见 docs/auto-tools.md 10.I4：模型名带 -online 的同一上游照旧输出搜索块与 web_search_requests（与 505ba73 相同，
// 自动工具不动手、不置 AutoSearch）；off 时同一上游同样照旧（这次没有搜索工具，来源照旧投影成搜索块）；客户端只带工具搜索或 mcp_servers 时不动手；
// thinking.disabled 不影响提前开
func TestAutoToolsAnthropicOnlineContrast(t *testing.T) {
	search := autoGoldenStream(autoGoldenSources, autoGoldenStop)
	for _, stream := range []bool{false, true} {
		name := "非流式"
		if stream {
			name = "流式"
		}
		t.Run(name, func(t *testing.T) {
			streamField := ""
			if stream {
				streamField = `"stream":true,`
			}
			upstream := &autoToolsEntryUpstream{streams: []string{search}}
			service := autoToolsEntryService(t, upstream, "early")
			recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/messages",
				`{"model":"test-model-online",`+streamField+`"max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`)
			text := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], autoSearchWire) {
				t.Fatalf("-online 应照旧带搜索：%d %v", recorder.Code, bodies)
			}
			for _, want := range []string{`"type":"server_tool_use"`, `"type":"web_search_tool_result"`, `"web_search_requests":1`} {
				if !strings.Contains(text, want) {
					t.Fatalf("-online 应照旧输出 %s：%s", want, text)
				}
			}
			if strings.Contains(text, "Sources:") || len(entries) != 1 || strings.Contains(entries[0].RequestFlags, "auto_") {
				t.Fatalf("-online 不应有 Sources: 列表与 auto_* 标志：%s %+v", text, entries)
			}
			// off：同一上游照旧
			offUpstream := &autoToolsEntryUpstream{streams: []string{search}}
			off := autoToolsEntryService(t, offUpstream, "off")
			recorder, bodies, _ = autoToolsPost(t, off, offUpstream, "/v1/messages",
				`{"model":"test-model",`+streamField+`"max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`)
			if strings.Contains(bodies[0], autoSearchWire) || !strings.Contains(recorder.Body.String(), `"web_search_requests":1`) {
				t.Fatalf("off 时照旧：%v %s", bodies, recorder.Body.String())
			}
		})
	}
	for _, body := range []string{
		`{"model":"test-model","max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}],"tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search"}]}`,
		`{"model":"test-model","max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}],"mcp_servers":[{"type":"url","url":"https://example.com/mcp","name":"x"}]}`,
	} {
		upstream := &autoToolsEntryUpstream{streams: []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}}
		service := autoToolsEntryService(t, upstream, "early")
		recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/messages", body)
		if recorder.Code != http.StatusOK || len(bodies) != 1 || strings.Contains(bodies[0], autoSearchWire) || strings.Contains(entries[0].RequestFlags, "auto_") {
			t.Fatalf("客户端带了协议层丢掉的工具写法时不应动手：%d %v %+v", recorder.Code, bodies, entries)
		}
	}
	upstream := &autoToolsEntryUpstream{streams: []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}}
	service := autoToolsEntryService(t, upstream, "early")
	recorder, bodies, _ := autoToolsPost(t, service, upstream, "/v1/messages",
		`{"model":"test-model","max_tokens":8192,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`)
	if recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], autoSearchWire) {
		t.Fatalf("thinking.disabled 时照常提前开：%d %v", recorder.Code, bodies)
	}
}

// TestAutoToolsEarlyPrefixes 见 docs/auto-tools.md 10.I（每个入口的 long-、full- 各一，流式与非流式都有）：long- 与 full- 在提前开后第一轮带搜索，full- 不包裹（写现有的
// “工具包裹 | 不包裹：带 Google 内置工具”），回答照常交出
func TestAutoToolsEarlyPrefixes(t *testing.T) {
	for _, entry := range []struct{ name, path, body string }{
		{"chat long-", "/v1/chat/completions", `{"model":"long-test-model","messages":[{"role":"user","content":"网络搜索最新新闻"}]}`},
		{"chat full-", "/v1/chat/completions", `{"model":"full-test-model","messages":[{"role":"user","content":"网络搜索最新新闻"}]}`},
		{"anthropic long-", "/v1/messages", `{"model":"long-test-model","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`},
		{"anthropic full-", "/v1/messages", `{"model":"full-test-model","max_tokens":8192,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`},
		{"responses long-", "/v1/responses", `{"model":"long-test-model","input":"网络搜索最新新闻"}`},
		{"responses full-", "/v1/responses", `{"model":"full-test-model","stream":true,"input":"网络搜索最新新闻"}`},
		{"gemini long-", "/v1beta/models/long-test-model:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}]}`},
		{"gemini full-", "/v1beta/models/full-test-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}]}`},
		{"interactions long-", "/v1beta/interactions", `{"model":"long-test-model","input":"网络搜索最新新闻"}`},
		{"interactions full-", "/v1beta/interactions", `{"model":"full-test-model","input":"网络搜索最新新闻"}`},
	} {
		t.Run(entry.name, func(t *testing.T) {
			upstream := &autoToolsEntryUpstream{streams: []string{
				autoGoldenStream(autoGoldenSources, `[[[[[[null,"\n[[END]]"]],"model"]]]]`, autoGoldenStop),
			}}
			service := autoToolsEntryService(t, upstream, "early")
			recorder, bodies, entries := autoToolsPost(t, service, upstream, entry.path, entry.body)
			if recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], autoSearchWire) ||
				!strings.Contains(recorder.Body.String(), "带来源的回答") || strings.Contains(recorder.Body.String(), "[[END]]") {
				t.Fatalf("状态 %d，上游 %v：%s", recorder.Code, bodies, recorder.Body.String())
			}
			if strings.Contains(bodies[0], `"final"`) {
				t.Fatalf("不应包裹：%s", bodies[0])
			}
			if strings.Contains(entry.name, "full-") && !progressLogged(service, "工具包裹 | 不包裹：带 Google 内置工具") {
				t.Fatalf("full- 应写不包裹的原因")
			}
			if len(entries) != 1 || !strings.Contains(entries[0].RequestFlags, "auto_search") {
				t.Fatalf("请求标志 = %+v", entries)
			}
		})
	}
}

// TestAutoToolsEarlyOnceAcrossSwitch 见 docs/auto-tools.md 10.D7：第一个账号的发送遇到带 quota_metric 的模型额度 429（与工具无关）换号，第二个账号同样
// 提前开（请求第 7 项同为搜索），L1 只写一行，auto_search 只记一次
func TestAutoToolsEarlyOnceAcrossSwitch(t *testing.T) {
	quota := &aistudio.RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message: "Quota exceeded for quota metric 'Generate requests' and limit 'Generate requests per minute per user'.",
		Metadata: map[string]string{
			"quota_limit_value": "12", "quota_unit": "1/min/{project}/{user}", "window_start_time": strconv.FormatInt(time.Now().Unix(), 10),
			"quota_metric": "alkalimakersuite-pa.googleapis.com/generate_requests_global", "quota_limit": "GeneratePerMinutePerProjectPerUser",
		},
	}
	upstream := &autoToolsEntryUpstream{streams: []string{"", autoGoldenStream(autoGoldenSources, autoGoldenStop)}, errs: map[int]error{0: quota}}
	service := autoToolsEntryService(t, upstream, "early")
	recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/chat/completions",
		`{"model":"test-model","messages":[{"role":"user","content":"网络搜索最新新闻"}]}`)
	_, accounts := upstream.sent()
	if recorder.Code != http.StatusOK || len(bodies) != 2 || accounts[0] == accounts[1] {
		t.Fatalf("应换号发两次：%d %v %s", recorder.Code, accounts, recorder.Body.String())
	}
	for index, body := range bodies {
		if !strings.Contains(body, autoSearchWire) {
			t.Fatalf("第 %d 个账号的发送应同样提前开：%s", index+1, body)
		}
	}
	lines := 0
	service.requests.mu.Lock()
	for _, entry := range service.requests.logs {
		if strings.Contains(entry.Message, "自动打开内置工具 | 提前打开 google_search") {
			lines++
			if entry.Message != "自动打开内置工具 | 提前打开 google_search | 依据=联网/搜索类词语、时效信息类词语 | 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）" {
				t.Errorf("L1 = %q", entry.Message)
			}
		}
	}
	service.requests.mu.Unlock()
	if lines != 1 {
		t.Fatalf("L1 应只写一行，实际 %d 行", lines)
	}
	if len(entries) != 1 || entries[0].RequestFlags != "no_tools,auto_search,auto_used" {
		t.Fatalf("访问日志的请求标志 = %+v", entries)
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
}

// TestAutoToolsSensitiveLinkEntries 见第 13 节合并后整体复查第 7、9 条与合并后复查第二轮第 5 条（端到端，early，经 OpenAI Chat 入口）：提示“总结一下 <链接>”，
// 链接带凭据类参数时不论写法（ASCII 方括号、括号、分号分隔、camelCase 键名、路径参数、IPv6 字面量、嵌套下标、哈希路由片段、JSON 的 \u0026，合并后复查
// 第三轮第 1 条的紧挨着的几个链接）第一次发往上游的请求都不带读网页、标志没有 auto_url；对照：普通链接（含相邻的普通 Markdown 链接）照常提前开读网页（auto_url）
func TestAutoToolsSensitiveLinkEntries(t *testing.T) {
	const urlWire = "[null,null,null,null,null,null,null,[]]"
	answer := autoGoldenStream(autoGoldenText, autoGoldenStop)
	post := func(t *testing.T, link string) (string, string) {
		upstream := &autoToolsEntryUpstream{streams: []string{answer}}
		service := autoToolsEntryService(t, upstream, "early")
		body := `{"model":"test-model","messages":[{"role":"user","content":"总结一下 ` + link + `"}]}`
		recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/chat/completions", body)
		if recorder.Code != http.StatusOK || len(bodies) != 1 || len(entries) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次，响应 %s", link, recorder.Code, len(bodies), recorder.Body.String())
		}
		return bodies[0], entries[0].RequestFlags
	}
	for _, link := range []string{
		"https://example.com/export?access_token=abc123",
		"https://example.com/export?fields[]=name&access_token=abc123",
		"https://example.com/dl?name=report(1).pdf&token=abc123",
		"https://example.com/a?x=1;token=abc123",
		"https://example.com/a?accessToken=abc123",
		"https://example.com/a?client_secret=abc123",
		"https://example.com/app;jsessionid=ABC123",
		"http://[2001:db8::1]/reset?token=abc123",
		// 合并后复查第二轮第 5 条：嵌套下标里的凭据键、哈希路由片段、JSON 的 \u0026 写法（请求体里写成 \\u0026，消息文字里是字面的 \u0026）
		"https://example.com/a?user[password]=abc123",
		"https://example.com/a?data[access_token]=abc123",
		"https://example.com/#/verify?code=123456",
		`https://example.com/a?x=1\\u0026token=abc123`,
		// 合并后复查第三轮第 1 条：紧挨着的几个链接（紧凑 JSON 数组，请求体里引号写成 \"；相邻的 Markdown 链接；逗号连写），后一个带凭据或一次性路径
		`[\"https://example.com/a?x=1\",\"https://example.com/cb?token=abc123\"]`,
		"[a](https://example.com/a?x=1)[b](https://example.com/cb?token=abc123)",
		"https://example.com/a?x=1,https://example.com/cb?access_token=abc123",
		`{\"links\":[\"https://example.com/a?page=1\",\"https://example.com/reset?x=1\"]}`,
	} {
		wire, flags := post(t, link)
		if strings.Contains(wire, urlWire) || strings.Contains(flags, "auto_url") {
			t.Fatalf("%s：带凭据的链接不应自动打开读网页：标志 %s", link, flags)
		}
	}
	for _, link := range []string{"https://example.com/export?fields[]=name&sort=asc", "[a](https://example.com/a?x=1)[b](https://example.com/b)"} {
		wire, flags := post(t, link)
		if !strings.Contains(wire, urlWire) || !strings.Contains(flags, "auto_url") {
			t.Fatalf("%s：普通链接应提前开读网页：标志 %s", link, flags)
		}
	}
}

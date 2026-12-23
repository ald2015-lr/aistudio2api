package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 自动打开内置工具“关闭”时与原行为逐字节一致的金样（docs/auto-tools.md 10.B1）：五种入口（OpenAI Chat 流式与非流式、Responses 流式、Gemini 流式与
// 非流式、Anthropic 流式与非流式、Interactions 非流式）× 九种上游表现与提示，外加 long-、full-、明确拦截、Gemini snake_case 工具、OpenAI 旧版 functions
// 与 Gemini 解码出错各一例，记下每次上游请求体、客户端响应字节、请求日志（运行日志与 request.finished）与访问日志（账本行），与
// testdata/auto_tools_off_golden.json 逐字节比较。假上游的模型目录带能力码 12、13、9（联网搜索、读网页、代码执行），否则自动工具根本不会动。
//
// 怎么做到“关闭”：这个文件只用 505ba73 已有的接口，直接写 trackedService{…} 字面量构造服务（firstEventTestService），不经过配置加载与启动应用；
// 没有应用过自动工具设置的服务即为 off（docs/auto-tools.md 2.2）。所以同一个文件在 505ba73 的基准副本里用 -update 生成金样（同一组场景跑两遍、
// 逐字节相同才写入），回到新代码直接比对。prepare 给新代码另加的检查（显式 off、early 的敏感性检查）一个设置服务的入口，金样测试本身传 nil。
// 访问日志 api.AccessLog 没有 JSON 标签、整条写进金样：结尾形态加 TailKind（docs/anti-truncation.md 3.17）时在新代码上 -update 重新生成，
// 核对过与原金样只差每条访问记录 Tail 之后的那一项 TailKind；总上限改为固定取 LONG_OUTPUT_MAX_TOKENS（所有者 12-23）时同样重新生成，只差“前缀已识别”
// 那一行的写法与测试服务的总上限（300 改为 8192，不小于测试模型的单轮上限）

const autoToolsOffGoldenFile = "auto_tools_off_golden.json"

// autoToolsGoldenUpstream 为金样场景的假上游：按发送顺序返回 streams（用完之后返回错误），记下每次发送的请求体
type autoToolsGoldenUpstream struct {
	mu      sync.Mutex
	streams []string
	bodies  []string
}

func (upstream *autoToolsGoldenUpstream) protected() aistudio.ProtectedTransport {
	return aistudio.ProtectedTransportFunc(func(ctx context.Context, _ aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
		if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
			lease.RecordGenerationSent()
		}
		upstream.mu.Lock()
		index := len(upstream.bodies)
		upstream.bodies = append(upstream.bodies, string(rpc.Body))
		upstream.mu.Unlock()
		if index >= len(upstream.streams) {
			return nil, io.ErrUnexpectedEOF
		}
		return &aistudio.RPCResponse{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}},
			Body: io.NopCloser(strings.NewReader(upstream.streams[index])),
		}, nil
	})
}

func (upstream *autoToolsGoldenUpstream) sent() []string {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return append([]string(nil), upstream.bodies...)
}

// autoToolsGoldenService 返回金样场景的生成服务：两个账号，模型目录带能力码 1、9、10、12、13（对话、代码执行、函数声明、联网搜索、读网页）
func autoToolsGoldenService(t *testing.T, upstream *autoToolsGoldenUpstream) *trackedService {
	t.Helper()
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
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	service.setLongOutput(true, 8192)
	// 与默认配置相同：给提示加随机后缀（REPEAT_PROMPT_NONCE），因结束原因重新生成时换后缀（金样里归一为 <nonce>）
	service.repeatNonce.Store(true)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true, "google_search": true, "code_execution": true, "browse": true}}}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// 上游的帧（Playground GenerateContent 的写法）
const (
	autoGoldenThought  = `[[[[[[null,"先想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`
	autoGoldenText     = `[[[[[[null,"好的，这是回答。"]],"model"]]]]`
	autoGoldenStop     = `[[[null,1]],null,[10,5,15]]`
	autoGoldenSafety   = `[[[null,3]],null,[10,5,15]]`
	autoGoldenPhantom  = `[[[[[[null,null,null,null,null,null,null,null,null,null,["google_search"]]],"model"]]]]`
	autoGoldenCode     = `[[[[[[null,null,null,null,null,null,null,[1,"print(1)"]],[null,null,null,null,null,null,null,null,[1,"1"]]],"model"]]]]`
	autoGoldenSources  = `[[[[[[null,"带来源的回答"]],"model"],null,null,null,null,null,null,[null,[[["https://example.com/a","标题"]]],[[[0,0,6],[0]]],null,["最新新闻"]]]]]`
	autoGoldenSearch10 = `[[[null,10,null,"Malformed function call: call:google_search{queries:[最新新闻 今日头条 国际 国内]}"]],null,[10,5,15]]`
)

// autoGoldenStream 把帧接成一个 GenerateContent 流
func autoGoldenStream(frames ...string) string {
	return `[[` + strings.Join(frames, ",") + `]]`
}

// autoGoldenEntry 为一个入口：path 为路径（{model} 换成模型名），body 为请求体（{model}、{prompt} 换成模型名与提示的 JSON 字符串内容）
type autoGoldenEntry struct {
	name, path, body string
}

var autoGoldenEntries = []autoGoldenEntry{
	{"chat", "/v1/chat/completions", `{"model":"{model}","messages":[{"role":"user","content":"{prompt}"}]}`},
	{"chat-stream", "/v1/chat/completions", `{"model":"{model}","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"{prompt}"}]}`},
	{"responses-stream", "/v1/responses", `{"model":"{model}","stream":true,"input":"{prompt}"}`},
	{"gemini", "/v1beta/models/{model}:generateContent", `{"contents":[{"role":"user","parts":[{"text":"{prompt}"}]}]}`},
	{"gemini-stream", "/v1beta/models/{model}:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"{prompt}"}]}]}`},
	{"anthropic", "/v1/messages", `{"model":"{model}","max_tokens":8192,"messages":[{"role":"user","content":"{prompt}"}]}`},
	{"anthropic-stream", "/v1/messages", `{"model":"{model}","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"{prompt}"}]}`},
	{"interactions", "/v1beta/interactions", `{"model":"{model}","input":"{prompt}"}`},
}

// autoGoldenScenario 为一种上游表现与提示
type autoGoldenScenario struct {
	name, prompt string
	streams      []string
}

var autoGoldenScenarios = []autoGoldenScenario{
	{"思考+正文", "你好", []string{autoGoldenStream(autoGoldenThought, autoGoldenText, autoGoldenStop)}},
	{"思考+10搜索调用", "搜一下最新新闻", []string{autoGoldenStream(autoGoldenThought, autoGoldenSearch10), autoGoldenStream(autoGoldenThought, autoGoldenSearch10),
		autoGoldenStream(autoGoldenThought, autoGoldenSearch10)}},
	{"无思考+10", "搜一下最新新闻", []string{autoGoldenStream(autoGoldenSearch10), autoGoldenStream(autoGoldenSearch10), autoGoldenStream(autoGoldenSearch10)}},
	{"思考+幽灵搜索调用", "搜一下最新新闻", []string{autoGoldenStream(autoGoldenThought, autoGoldenPhantom, autoGoldenStop)}},
	{"代码执行片段", "帮我看看这个", []string{autoGoldenStream(autoGoldenCode, autoGoldenStop)}},
	{"网络搜索最新新闻+正常", "网络搜索最新新闻", []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}},
	{"提示带链接", "总结 https://example.com/post/1", []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}},
	{"运行这段代码", "运行这段代码：print(2**10)", []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}},
	{"上游带搜索来源", "最新新闻有哪些？", []string{autoGoldenStream(autoGoldenSources, autoGoldenStop)}},
}

// autoGoldenCase 为金样里的一次请求
type autoGoldenCase struct {
	key, path, body string
	streams         []string
}

// autoGoldenCases 返回金样的全部请求：入口 × 场景，外加单独的几例
func autoGoldenCases() []autoGoldenCase {
	var cases []autoGoldenCase
	fill := func(template, model, prompt string) string {
		quoted, _ := json.Marshal(prompt)
		return strings.NewReplacer("{model}", model, "{prompt}", strings.Trim(string(quoted), `"`)).Replace(template)
	}
	for _, scenario := range autoGoldenScenarios {
		for _, entry := range autoGoldenEntries {
			cases = append(cases, autoGoldenCase{
				key: scenario.name + "/" + entry.name, path: fill(entry.path, testRuntimeModel, ""), body: fill(entry.body, testRuntimeModel, scenario.prompt),
				streams: scenario.streams,
			})
		}
	}
	chat := autoGoldenEntries[0]
	repeat := func(stream string, count int) []string {
		streams := make([]string, count)
		for index := range streams {
			streams[index] = stream
		}
		return streams
	}
	cases = append(cases,
		autoGoldenCase{key: "long-/思考+10搜索调用", path: chat.path, body: fill(chat.body, "long-"+testRuntimeModel, "搜一下最新新闻"),
			streams: repeat(autoGoldenStream(autoGoldenThought, autoGoldenSearch10), 4)},
		autoGoldenCase{key: "full-/包裹+幽灵搜索调用", path: chat.path, body: fill(chat.body, "full-"+testRuntimeModel, "搜一下最新新闻"),
			streams: repeat(autoGoldenStream(autoGoldenThought, autoGoldenPhantom, autoGoldenStop), 4)},
		autoGoldenCase{key: "普通/思考+safety", path: chat.path, body: fill(chat.body, testRuntimeModel, "网络搜索最新新闻"),
			streams: []string{autoGoldenStream(autoGoldenThought, autoGoldenSafety)}},
		// 协议层悄悄丢掉的 Gemini 工具写法：起初用 snake_case 的 google_search，它现在照 camelCase 映射、真的发送搜索，改用同样被丢掉的
		// file_search（本服务不支持的工具）。在 505ba73 里两者都是认不出的键、请求逐字节相同，金样这一项不变
		autoGoldenCase{key: "Gemini snake_case 工具", path: "/v1beta/models/" + testRuntimeModel + ":generateContent",
			body:    `{"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}],"tools":[{"file_search":{}}]}`,
			streams: []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}},
		autoGoldenCase{key: "OpenAI 旧版 functions", path: chat.path,
			body:    `{"model":"` + testRuntimeModel + `","messages":[{"role":"user","content":"网络搜索最新新闻"}],"functions":[{"name":"lookup","parameters":{"type":"object"}}]}`,
			streams: []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}},
		autoGoldenCase{key: "Gemini 解码出错", path: "/v1beta/models/" + testRuntimeModel + ":generateContent",
			body: `{"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}],"tools":["x"]}`},
	)
	return cases
}

// autoGoldenRecord 为一次请求记下的内容
type autoGoldenRecord struct {
	Upstream []string `json:"upstream"`
	Status   int      `json:"status"`
	Response string   `json:"response"`
	Logs     []string `json:"logs"`
	Access   []string `json:"access"`
}

var (
	// autoGoldenIDPattern 为响应与日志里随运行变化的 ID（响应 ID、调用 ID、工具块 ID 等）
	autoGoldenIDPattern = regexp.MustCompile(`\b(chatcmpl|resp|msg|rs|fc|call|srvtoolu|toolu|ci|ws|interaction|int|step|req|cmpl|gen)[-_][A-Za-z0-9_-]{6,}`)
	// autoGoldenTimePattern 为响应里的时间戳与日志里的时长、时刻
	autoGoldenTimePattern     = regexp.MustCompile(`"(created|created_at|completed_at|createTime|updated|updateTime)":\s*("[^"]*"|\d+(\.\d+)?)`)
	autoGoldenDurationPattern = regexp.MustCompile(`\b\d+(\.\d+)?(ns|µs|us|ms|s|m|h)\b`)
	autoGoldenClockPattern    = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}\b`)
	autoGoldenSecretPattern   = regexp.MustCompile(`"(encrypted_content|signature|thoughtSignature|thought_signature)":"[^"]*"`)
	// autoGoldenNoncePattern 为随机后缀（零宽字符串）
	autoGoldenNoncePattern = regexp.MustCompile("[\u200b\u200c\u200d\ufeff]+")
)

// autoGoldenNormalize 把随运行变化的部分换成占位符
func autoGoldenNormalize(text string) string {
	text = autoGoldenNoncePattern.ReplaceAllString(text, "<nonce>")
	text = autoGoldenIDPattern.ReplaceAllString(text, "<id>")
	text = autoGoldenTimePattern.ReplaceAllString(text, `"$1":"<time>"`)
	text = autoGoldenSecretPattern.ReplaceAllString(text, `"$1":"<sealed>"`)
	text = autoGoldenClockPattern.ReplaceAllString(text, "<clock>")
	return autoGoldenDurationPattern.ReplaceAllString(text, "<dur>")
}

// autoGoldenRun 跑一次请求，返回记下的内容（prepare 不为 nil 时先用它设置服务）
func autoGoldenRun(t *testing.T, test autoGoldenCase, prepare func(*trackedService)) autoGoldenRecord {
	t.Helper()
	upstream := &autoToolsGoldenUpstream{streams: test.streams}
	service := autoToolsGoldenService(t, upstream)
	if prepare != nil {
		prepare(service)
	}
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, test.path, test.body)
	// 等请求在服务里结束（流式响应写完后 request.finished 可能稍晚）
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		service.requests.mu.Lock()
		finished := len(service.requests.active) == 0
		service.requests.mu.Unlock()
		if finished {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	record := autoGoldenRecord{Status: recorder.Code, Response: autoGoldenNormalize(recorder.Body.String())}
	for _, body := range upstream.sent() {
		record.Upstream = append(record.Upstream, autoGoldenNormalize(body))
	}
	service.requests.mu.Lock()
	logs := append([]api.AdminLog(nil), service.requests.logs...)
	service.requests.mu.Unlock()
	for _, entry := range logs {
		entry.Time = time.Time{}
		if entry.Request != nil {
			request := *entry.Request
			request.DurationMS = 0
			entry.Request = &request
		}
		encoded, _ := json.Marshal(entry)
		record.Logs = append(record.Logs, autoGoldenNormalize(string(encoded)))
	}
	// 请求日志里有几行来自不同的协程（收到首个事件与中断记录等），先后随调度变化：按内容排序后比较（每一行的内容仍逐字节比较）
	sort.Strings(record.Logs)
	for _, entry := range entries {
		entry.Latency, entry.FirstEvent, entry.FirstOutput, entry.QueueWait, entry.Proof = 0, 0, 0, 0, 0
		for index := range entry.Attempts {
			entry.Attempts[index].DurationMS = 0
		}
		encoded, _ := json.Marshal(entry)
		record.Access = append(record.Access, autoGoldenNormalize(string(encoded)))
	}
	return record
}

// autoToolsOffGoldenRecords 跑完金样的全部请求，返回按键排序的 JSON（prepare 见 autoGoldenRun）
func autoToolsOffGoldenRecords(t *testing.T, prepare func(*trackedService)) []byte {
	t.Helper()
	records := make(map[string]autoGoldenRecord)
	var keys []string
	for _, test := range autoGoldenCases() {
		records[test.key] = autoGoldenRun(t, test, prepare)
		keys = append(keys, test.key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	builder.WriteString("{\n")
	for index, key := range keys {
		encodedKey, _ := json.Marshal(key)
		encoded, err := json.MarshalIndent(records[key], "  ", "  ")
		if err != nil {
			t.Fatal(err)
		}
		builder.WriteString("  " + string(encodedKey) + ": " + string(encoded))
		if index < len(keys)-1 {
			builder.WriteString(",")
		}
		builder.WriteString("\n")
	}
	builder.WriteString("}\n")
	return []byte(builder.String())
}

// autoGoldenDiff 返回两份金样第一处不同的键（逐键比较，便于定位）
func autoGoldenDiff(want, got []byte) string {
	var wantRecords, gotRecords map[string]json.RawMessage
	if json.Unmarshal(want, &wantRecords) != nil || json.Unmarshal(got, &gotRecords) != nil {
		return "金样不是 JSON"
	}
	var keys []string
	for key := range wantRecords {
		keys = append(keys, key)
	}
	for key := range gotRecords {
		if _, ok := wantRecords[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		if string(wantRecords[key]) != string(gotRecords[key]) {
			return fmt.Sprintf("%s：\n期望 %s\n实际 %s", key, wantRecords[key], gotRecords[key])
		}
	}
	return ""
}

// TestAutoToolsOffGolden 见文件开头
func TestAutoToolsOffGolden(t *testing.T) {
	got := autoToolsOffGoldenRecords(t, nil)
	path := filepath.Join("testdata", autoToolsOffGoldenFile)
	if *updateGolden {
		again := autoToolsOffGoldenRecords(t, nil)
		if diff := autoGoldenDiff(got, again); diff != "" || string(got) != string(again) {
			t.Fatalf("同一组场景跑两遍结果不同，不能写入金样：%s", diff)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("自动打开内置工具关闭时与基准不同：%s", autoGoldenDiff(want, got))
	}
}

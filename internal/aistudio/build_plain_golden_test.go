package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// 不带 long-、full- 前缀的 Build 请求在第 4 步（Build 通道的抗截断）之后逐字节、逐事件不变：请求体、交给下游的事件与请求日志说明对照第 4 步之前的
// 代码跑出的金样（testdata/build_plain_golden.json，由同一组情形在第 4 步之前的提交上生成）。只有“回答已完整后断开按完成”的情形（完成 chunk stop
// 之后读流出错、断开或流尾报错，见 build_completed_test.go）按方案改变，这里的情形都不含它

// TestBuildPlainGolden 不带前缀的 Build 请求（流式与单次调用；正常结束、写到上限、拦截、未知结束原因、函数调用、没有完成 chunk、两块之间读流出错、
// 没有完成 chunk 的流尾 500、完成 chunk 之后又有正文再断开、写到上限之后断开、交出前没有完成 chunk 的重新生成、单次调用读到一半出错）：
// 各次发送的请求体、事件与请求日志说明与金样逐字节相同
func TestBuildPlainGolden(t *testing.T) {
	data, err := os.ReadFile("testdata/build_plain_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]struct {
		Bodies []string `json:"bodies"`
		Events string   `json:"events"`
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	scenarios := buildPlainScenarios()
	if len(golden) != len(scenarios) {
		t.Fatalf("金样有 %d 个情形，测试有 %d 个", len(golden), len(scenarios))
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			want, ok := golden[scenario.name]
			if !ok {
				t.Fatal("金样里没有这个情形")
			}
			bodies, events := runBuildPlainScenario(t, scenario)
			events = buildPlainElapsed.ReplaceAllString(events, "本次耗时=X")
			if strings.Join(bodies, "\n") != strings.Join(want.Bodies, "\n") {
				t.Fatalf("请求体与金样不同：\n得到 %q\n金样 %q", bodies, want.Bodies)
			}
			if events != want.Events {
				t.Fatalf("事件与金样不同：\n得到 %s\n金样 %s", events, want.Events)
			}
		})
	}
}

// buildPlainElapsed 匹配重新生成说明里的耗时（每次运行不同）
var buildPlainElapsed = regexp.MustCompile(`本次耗时=[^ |]+`)

// buildPlainScenario 为不带前缀的 Build 请求的一个情形：请求体与交给下游的事件与第 4 步之前逐字节、逐事件相同（金样取自第 4 步之前的代码）
type buildPlainScenario struct {
	name      string
	unary     bool
	responses []func() (*RPCResponse, error)
}

// buildPlainChunk 为一段 Build 代理返回的 GenerateContentResponse JSON
func buildPlainChunk(parts string, finish string) string {
	chunk := `{"candidates":[{"content":{"role":"model","parts":[` + parts + `]}`
	if finish != "" {
		chunk += `,"finishReason":"` + finish + `"`
	}
	return chunk + `}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":4,"totalTokenCount":16},"modelVersion":"test-002"}`
}

// buildPlainItems 把 chunk 拼成 ProxyStreamedCall 响应列表的各项（不含外层括号）
func buildPlainItems(chunks ...string) string {
	items := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		encoded, _ := json.Marshal(chunk)
		items = append(items, "["+string(encoded)+"]")
	}
	return strings.Join(items, ",")
}

// buildPlainUnary 为 ProxyUnaryCall 的响应
func buildPlainUnary(chunk string) string {
	encoded, _ := json.Marshal(chunk)
	return "[" + string(encoded) + "]"
}

func buildPlainScenarios() []buildPlainScenario {
	first := `{"text":"第一段"}`
	second := `{"text":"第二段"}`
	call := `{"functionCall":{"name":"Kei_Search","args":{"q":"go"}}}`
	stop := buildPlainChunk(second, "STOP")
	return []buildPlainScenario{
		{name: "正常结束", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, ""), stop) + "]]")}},
		{name: "正常结束带流尾 0", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, ""), stop) + "],[0]]")}},
		{name: "写到上限", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, ""), buildPlainChunk(second, "MAX_TOKENS")) + "]]")}},
		{name: "拦截", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, ""), buildPlainChunk(second, "SAFETY")) + "]]")}},
		{name: "未知结束原因", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, ""), buildPlainChunk(second, "ESCALATION")) + "]]")}},
		{name: "函数调用", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first+","+call, "STOP")) + "]]")}},
		{name: "没有完成 chunk", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, ""), buildPlainChunk(second, "")) + "]]")}},
		{name: "两块之间读流出错", responses: []func() (*RPCResponse, error){onceErrorResponse(syscall.ECONNRESET, "[["+buildPlainItems(buildPlainChunk(first, "")))}},
		{name: "没有完成 chunk 的流尾 500", responses: []func() (*RPCResponse, error){streamResponse("[[" + buildPlainItems(buildPlainChunk(first, "")) + `],[13,"internal error"]]`)}},
		{name: "完成 chunk 之后又有正文再断开", responses: []func() (*RPCResponse, error){onceErrorResponse(syscall.ECONNRESET, "[["+buildPlainItems(stop, buildPlainChunk(first, "")))}},
		{name: "写到上限之后断开", responses: []func() (*RPCResponse, error){onceErrorResponse(syscall.ECONNRESET, "[["+buildPlainItems(buildPlainChunk(first, "MAX_TOKENS")))}},
		{name: "交出前没有完成 chunk", responses: []func() (*RPCResponse, error){streamResponse("[[]]"), streamResponse("[[]]"), streamResponse("[[]]")}},
		{name: "单次调用正常结束", unary: true, responses: []func() (*RPCResponse, error){streamResponse(buildPlainUnary(buildPlainChunk(first+","+second, "STOP")))}},
		{name: "单次调用写到上限", unary: true, responses: []func() (*RPCResponse, error){streamResponse(buildPlainUnary(buildPlainChunk(first, "MAX_TOKENS")))}},
		{name: "单次调用没有完成 chunk", unary: true, responses: []func() (*RPCResponse, error){streamResponse(buildPlainUnary(buildPlainChunk(first, "")))}},
		{name: "单次调用读到一半出错", unary: true, responses: []func() (*RPCResponse, error){
			onceErrorResponse(syscall.ECONNRESET, `["{\"candidates\":`), onceErrorResponse(syscall.ECONNRESET, `["{\"candidates\":`),
			onceErrorResponse(syscall.ECONNRESET, `["{\"candidates\":`),
		}},
	}
}

// buildPlainRequest 为不带前缀的 Build 请求：系统提示、多轮历史、函数声明（validated，toolConfig 带 VALIDATED）、安全设置、输出上限与温度
func buildPlainRequest() GenerateRequest {
	request := regenRequest("test",
		Content{Role: RoleUser, Parts: []Part{{Text: "第一个问题"}}},
		Content{Role: RoleAssistant, Parts: []Part{{Text: "第一个回答"}}},
		Content{Role: RoleUser, Parts: []Part{{Text: "第二个问题"}}},
	)
	request.System = "be helpful"
	limit, temperature := int64(2048), 0.5
	request.Config.MaxOutputTokens, request.Config.Temperature = &limit, &temperature
	request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
	request.Tools = Tools{
		Functions:  []FunctionDeclaration{{Name: "Kei_Search", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}},
		ToolConfig: ToolConfig{Mode: "validated"},
	}
	return request
}

// runBuildPlainScenario 经 Client.Generate 走 Build 通道发送不带前缀的请求，返回各次发送的请求体与事件的逐项写法
func runBuildPlainScenario(t *testing.T, scenario buildPlainScenario) ([]string, string) {
	t.Helper()
	upstream := &regenUpstream{responses: scenario.responses}
	client := guardClient(t, "test", upstream)
	if scenario.unary {
		catalog := client.catalogs["alice@example.com"]
		entry := catalog.entries["test"]
		entry.model.AccessModes = []int64{int64(BenefitTierUltra)}
		catalog.models = []Model{entry.model}
		catalog.entries = map[string]modelEntry{"test": entry}
		client.catalogs["alice@example.com"] = catalog
	}
	notes := &noteRecorder{}
	var infoMu sync.Mutex
	var infos []string
	ctx := ContextWithRequestInfoObserver(notes.context(context.Background()), func(line string) {
		infoMu.Lock()
		infos = append(infos, line)
		infoMu.Unlock()
	})
	ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: "alice@example.com"}})
	events, err := client.Generate(ctx, buildPlainRequest())
	if err != nil {
		return nil, "generate error: " + err.Error()
	}
	got := collectEvents(t, events)
	upstream.mu.Lock()
	bodies := append([]string(nil), upstream.bodies...)
	upstream.mu.Unlock()
	notes.mu.Lock()
	defer notes.mu.Unlock()
	infoMu.Lock()
	defer infoMu.Unlock()
	return bodies, buildPlainEventDump(got) + "\nnotes=" + strings.Join(notes.notes, " / ") + "\ninfos=" + strings.Join(infos, " / ")
}

// buildPlainEventDump 逐项写出事件（导出字段的 JSON 与不序列化的结果字段；不含交出时刻）
func buildPlainEventDump(events []Event) string {
	errText := func(err error) string {
		if err == nil {
			return "-"
		}
		return err.Error()
	}
	var lines []string
	for _, event := range events {
		encoded, _ := json.Marshal(event)
		lines = append(lines, fmt.Sprintf("%s|err=%s|cont=%s|provider=%q|blocked=%v|round=%d|unreadable=%v|trailer=%s|trailing=%s|up=%d/%d",
			encoded, errText(event.Err), errText(event.ContinuationErr), event.ProviderReason, event.PromptBlocked, event.Round, event.FinishUnreadable,
			errText(event.CompletedTrailer), errText(event.TrailingError), event.UpstreamPromptTokens, event.UpstreamOutputTokens))
	}
	// 本地补的调用 ID 每次不同，按占位写
	return buildPlainCallID.ReplaceAllString(strings.Join(lines, "\n"), "call_local_X")
}

// buildPlainCallID 匹配本地补的调用 ID
var buildPlainCallID = regexp.MustCompile(`call_local_[0-9]+_[0-9]+`)

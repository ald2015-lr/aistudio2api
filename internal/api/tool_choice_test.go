package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func decodeInto(t *testing.T, raw string, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), target); err != nil {
		t.Fatal(err)
	}
}

// TestOpenAIToolChoiceCompatibility Chat 的 required、指定函数、strict、parallel_tool_calls=false、web_search_options 不再返回 400
func TestOpenAIToolChoiceCompatibility(t *testing.T) {
	var request chatRequest
	decodeInto(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"get_weather","strict":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}],
		"tool_choice":{"type":"function","function":{"name":"get_weather"}},"parallel_tool_calls":false,
		"web_search_options":{"search_context_size":"low","user_location":{"type":"approximate"}}}`, &request)
	generate, err := request.toGenerateRequest("id")
	if err != nil {
		t.Fatal(err)
	}
	config := generate.Tools.ToolConfig
	if config.Mode != "required" || !slices.Equal(config.AllowedFunctionNames, []string{"get_weather"}) ||
		config.ParallelCalls == nil || *config.ParallelCalls || !generate.Tools.Functions[0].Strict {
		t.Fatalf("tool config=%+v functions=%+v", config, generate.Tools.Functions)
	}
	if search := generate.Tools.GoogleSearch; search == nil || search.ContextSize != "low" || len(search.UserLocation) == 0 {
		t.Fatalf("搜索偏好=%+v", generate.Tools.GoogleSearch)
	}
	if choice, err := openAIToolChoice(json.RawMessage(`"required"`)); err != nil || choice.Mode != "required" {
		t.Fatalf("required: %+v %v", choice, err)
	}
	// Responses 写法：name 与 namespace 在顶层
	if choice, err := openAIToolChoice(json.RawMessage(`{"type":"function","name":"search","namespace":"docs"}`)); err != nil || choice.AllowedFunctionNames[0] != "docs.search" {
		t.Fatalf("Responses 指定函数: %+v %v", choice, err)
	}
	if _, err := openAIToolChoice(json.RawMessage(`{"type":"function"}`)); err == nil {
		t.Fatal("缺少函数名应返回错误")
	}
}

// TestResponsesNamespaceAndOptions Responses 的命名空间函数以全名发送，输出还原命名空间；truncation=auto 被接受
func TestResponsesNamespaceAndOptions(t *testing.T) {
	var request responsesRequest
	decodeInto(t, `{"model":"m","truncation":"auto","parallel_tool_calls":false,
		"input":[{"type":"message","role":"user","content":"hi"},{"type":"function_call","call_id":"c1","namespace":"docs","name":"search","arguments":"{}"},
			{"type":"function_call_output","call_id":"c1","output":"ok"}],
		"tools":[{"type":"namespace","name":"docs","tools":[{"type":"function","name":"search","strict":true}]},
			{"type":"namespace","name":"code","tools":[{"type":"function","name":"search"}]},
			{"type":"web_search","search_context_size":"high","filters":{"allowed_domains":["go.dev"]}}]}`, &request)
	generate, _, err := request.toGenerateRequest("id", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !generate.Truncate || generate.Tools.ToolConfig.ParallelCalls == nil || *generate.Tools.ToolConfig.ParallelCalls {
		t.Fatalf("truncate=%v tool config=%+v", generate.Truncate, generate.Tools.ToolConfig)
	}
	names := []string{generate.Tools.Functions[0].Name, generate.Tools.Functions[1].Name}
	if !slices.Equal(names, []string{"docs.search", "code.search"}) || !generate.Tools.Functions[0].Strict {
		t.Fatalf("函数=%+v", generate.Tools.Functions)
	}
	if call := generate.Contents[1].Parts[0].FunctionCall; call == nil || call.Name != "docs.search" {
		t.Fatalf("function_call 输入=%+v", generate.Contents[1])
	}
	if search := generate.Tools.GoogleSearch; search == nil || search.ContextSize != "high" || search.AllowedDomains[0] != "go.dev" {
		t.Fatalf("搜索偏好=%+v", generate.Tools.GoogleSearch)
	}
	var unnamed responsesRequest
	decodeInto(t, `{"model":"m","input":"hi","tools":[{"type":"namespace","name":"docs","tools":[{"type":"function","name":""}]}]}`, &unnamed)
	if _, _, err := unnamed.toGenerateRequest("id", nil); err == nil {
		t.Fatal("命名空间内缺少函数名应返回错误")
	}
	item := responseFunctionCall(aistudio.FunctionCall{ID: "c2", Name: "docs.search", Arguments: json.RawMessage(`{}`)}, request.Tools)
	if item["namespace"] != "docs" || item["name"] != "search" {
		t.Fatalf("输出项=%v", item)
	}
}

// TestResponsesDefaultNamespace Codex 的写法：顶层函数的历史调用带 namespace "functions"，也可以把函数放进名为 functions 的命名空间工具，
// 指定函数时同样带 namespace "functions"。默认命名空间与没有命名空间相同，一律用原名（声明、历史调用、tool_choice 一致，上游 a68acad），
// 其他命名空间照旧是 <命名空间>.<名>；输出的调用按声明还原命名空间
func TestResponsesDefaultNamespace(t *testing.T) {
	var request responsesRequest
	decodeInto(t, `{"model":"m",
		"input":[{"type":"message","role":"user","content":"列出文件"},
			{"type":"function_call","call_id":"call_a","namespace":"functions","name":"shell","arguments":"{\"command\":[\"ls\"]}"},
			{"type":"function_call_output","call_id":"call_a","output":"README.md"},
			{"type":"function_call","call_id":"call_b","namespace":"functions","name":"apply_patch","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_b","output":"ok"},
			{"type":"function_call","call_id":"call_c","namespace":"mcp__docs","name":"search","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_c","output":"hit"}],
		"tools":[{"type":"function","name":"shell","parameters":{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"}}}}},
			{"type":"namespace","name":"functions","tools":[{"type":"function","name":"apply_patch"}]},
			{"type":"namespace","name":"mcp__docs","tools":[{"type":"function","name":"search"}]}],
		"tool_choice":{"type":"function","name":"apply_patch","namespace":"functions"}}`, &request)
	generate, _, err := request.toGenerateRequest("id", nil)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, function := range generate.Tools.Functions {
		declared = append(declared, function.Name)
	}
	if !slices.Equal(declared, []string{"shell", "apply_patch", "mcp__docs.search"}) {
		t.Fatalf("函数声明 = %v", declared)
	}
	var called []string
	for _, content := range generate.Contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				called = append(called, part.FunctionCall.Name)
			}
		}
	}
	if !slices.Equal(called, []string{"shell", "apply_patch", "mcp__docs.search"}) {
		t.Fatalf("历史调用 = %v，期望与声明一致", called)
	}
	if config := generate.Tools.ToolConfig; config.Mode != "required" || !slices.Equal(config.AllowedFunctionNames, []string{"apply_patch"}) {
		t.Fatalf("tool_choice = %+v，期望指定 apply_patch", config)
	}
	for namespace, want := range map[string]string{"": "shell", "functions": "shell", "mcp__docs": "mcp__docs.shell"} {
		choice, err := openAIToolChoice(json.RawMessage(fmt.Sprintf(`{"type":"function","name":"shell","namespace":%q}`, namespace)))
		if err != nil || !slices.Equal(choice.AllowedFunctionNames, []string{want}) {
			t.Fatalf("namespace %q 的指定函数 = %+v %v，期望 %s", namespace, choice, err, want)
		}
	}
	for _, test := range []struct{ name, namespace, short string }{
		{name: "apply_patch", namespace: "functions", short: "apply_patch"},
		{name: "mcp__docs.search", namespace: "mcp__docs", short: "search"},
		{name: "shell", short: "shell"},
	} {
		item := responseFunctionCall(aistudio.FunctionCall{ID: "c9", Name: test.name, Arguments: json.RawMessage(`{}`)}, request.Tools)
		if namespace, _ := item["namespace"].(string); namespace != test.namespace || item["name"] != test.short {
			t.Fatalf("%s 的输出项 = %v", test.name, item)
		}
	}
}

// TestGeminiFunctionCallingModes Gemini 的 ANY、VALIDATED 与 allowedFunctionNames 被接受
func TestGeminiFunctionCallingModes(t *testing.T) {
	groups := []geminiToolGroup{}
	decodeInto(t, `[{"functionDeclarations":[{"name":"a"},{"name":"b"}]}]`, &groups)
	for mode, want := range map[string]string{"ANY": "required", "VALIDATED": "validated", "": "auto", "NONE": "none"} {
		var config geminiToolConfig
		config.FunctionCallingConfig.Mode = mode
		config.FunctionCallingConfig.AllowedFunctionNames = []string{"b"}
		tools, err := mapGeminiTools(groups, config)
		if err != nil || tools.ToolConfig.Mode != want || tools.ToolConfig.AllowedFunctionNames[0] != "b" {
			t.Fatalf("mode %q: %+v %v", mode, tools.ToolConfig, err)
		}
	}
}

// TestAnthropicToolCompatibility Anthropic 的 any、指定工具、disable_parallel_tool_use、cache_control、strict 与 thinking disabled
func TestAnthropicToolCompatibility(t *testing.T) {
	var request anthropicRequest
	decodeInto(t, `{"model":"m","max_tokens":16,"thinking":{"type":"disabled"},
		"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"get_weather","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"},"strict":true,"defer_loading":false},
			{"type":"web_search_20250305","name":"web_search","max_uses":3,"cache_control":{"type":"ephemeral"},"allowed_domains":["go.dev"],"user_location":{"type":"approximate","city":"Paris"}}],
		"tool_choice":{"type":"tool","name":"get_weather","disable_parallel_tool_use":true}}`, &request)
	generate, err := request.toGenerateRequest("id")
	if err != nil {
		t.Fatal(err)
	}
	config := generate.Tools.ToolConfig
	if config.Mode != "required" || config.AllowedFunctionNames[0] != "get_weather" || config.ParallelCalls == nil || *config.ParallelCalls {
		t.Fatalf("tool config=%+v", config)
	}
	if !generate.Tools.Functions[0].Strict || !generate.Config.HideThinking || generate.Config.ReasoningEffort != "minimal" {
		t.Fatalf("functions=%+v config=%+v", generate.Tools.Functions, generate.Config)
	}
	if search := generate.Tools.GoogleSearch; search == nil || search.AllowedDomains[0] != "go.dev" || !strings.Contains(string(search.UserLocation), "Paris") {
		t.Fatalf("搜索偏好=%+v", generate.Tools.GoogleSearch)
	}
	// output_config 不带 effort 时不能把关闭思考覆盖回默认强度
	var withOutput anthropicRequest
	decodeInto(t, `{"model":"m","max_tokens":16,"thinking":{"type":"disabled"},"output_config":{},"messages":[{"role":"user","content":"hi"}]}`, &withOutput)
	if generate, err := withOutput.toGenerateRequest("id"); err != nil || generate.Config.ReasoningEffort != "minimal" || !generate.Config.HideThinking {
		t.Fatalf("output_config 覆盖了关闭思考: %+v %v", generate.Config, err)
	}
	if choice, err := anthropicToolChoice(json.RawMessage(`{"type":"any"}`)); err != nil || choice.Mode != "required" {
		t.Fatalf("any: %+v %v", choice, err)
	}
}

// TestToolContractErrorIsBadGateway 工具约束违约按 502 返回
func TestToolContractErrorIsBadGateway(t *testing.T) {
	err := &aistudio.ToolContractError{Detail: "x"}
	if got := publicErrorFor(err, "m"); got.Status != http.StatusBadGateway {
		t.Fatalf("public error=%+v", got)
	}
	if statusFromError(err) != http.StatusBadGateway {
		t.Fatal("statusFromError 应为 502")
	}
	if got := publicErrorFor(err, "m"); got.Message != aistudio.ToolContractPublicMessage {
		t.Fatalf("没有违约种类时用笼统的说明: %q", got.Message)
	}
	// 写明违约种类与次数（原样用 aistudio 给出的英文说明），状态仍为 502
	missing := &aistudio.ToolContractError{Kind: aistudio.ToolContractMissingCall, Required: []string{"Kei_Workflow"}, SingleFunction: true, Attempts: 3}
	if got := publicErrorFor(fmt.Errorf("包装: %w", missing), "m"); got.Status != http.StatusBadGateway ||
		got.Message != "The model did not call the required function Kei_Workflow (tried 3 times). Please retry." {
		t.Fatalf("public error=%+v", got)
	}
}

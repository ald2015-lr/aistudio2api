package api

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 协议层悄悄丢掉的工具写法（docs/auto-tools.md 3.1、10.C3b）：映射照旧，只多记一个不输出的 Tools.Dropped，自动打开内置工具据此把请求当作“客户端
// 声明过工具”；解码出错时的错误文字与 505ba73 逐字节相同（这段文字经访问日志与账本记录，加 json.RawMessage 字段的写法不改变它）。
// Gemini 的 snake_case 函数声明与内置工具起初也在这里，现在与 camelCase 照同一规则映射（tool_forms_test.go），不再置 Dropped，
// 映射出的工具本身就让请求算“客户端声明过工具”

// droppedGemini 解码并映射一个 Gemini 请求
func droppedGemini(t *testing.T, body string) (aistudio.GenerateRequest, error) {
	t.Helper()
	var request geminiRequest
	if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(body)), &request); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if err := request.normalizeVariants(); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	return request.toGenerateRequest("req", "test-model")
}

// TestAutoToolDroppedDecode 见 docs/auto-tools.md 10.C3b
func TestAutoToolDroppedDecode(t *testing.T) {
	user := `"contents":[{"role":"user","parts":[{"text":"网络搜索最新新闻"}]}]`
	for _, test := range []struct {
		name, body string
		dropped    bool
		functions  int
		google     string
		search     bool
	}{
		// snake_case 写法与 camelCase 照同一规则映射（原先 Dropped=true、工具本身丢掉），映射出的工具让请求算“客户端声明过工具”
		{"snake_case 搜索（照常映射）", `{` + user + `,"tools":[{"google_search":{}}]}`, false, 0, "[]", true},
		{"snake_case 函数（照常映射）", `{` + user + `,"tools":[{"function_declarations":[{"name":"f"}]}]}`, false, 1, "[]", false},
		{"snake_case 代码执行（照常映射）", `{` + user + `,"tools":[{"code_execution":{}}]}`, false, 0, "[code_execution]", false},
		{"snake_case 读网页（照常映射）", `{` + user + `,"tools":[{"url_context":{}}]}`, false, 0, "[url_context]", false},
		{"snake_case 旧版检索（照常映射）", `{` + user + `,"tools":[{"google_search_retrieval":{}}]}`, false, 0, "[google_search]", false},
		{"snake_case 地图与图片搜索（照常映射）", `{` + user + `,"tools":[{"google_maps":{}},{"image_search":{}}]}`, false, 0, "[google_maps image_search]", false},
		{"不支持的 fileSearch", `{` + user + `,"tools":[{"fileSearch":{"x":1}}]}`, true, 0, "[]", false},
		{"不支持的 file_search", `{` + user + `,"tools":[{"file_search":{}}]}`, true, 0, "[]", false},
		{"不支持的 computerUse", `{` + user + `,"tools":[{"computerUse":{}}]}`, true, 0, "[]", false},
		{"不支持的 computer_use", `{` + user + `,"tools":[{"computer_use":{}}]}`, true, 0, "[]", false},
		{"不支持的 mcpServers", `{` + user + `,"tools":[{"mcpServers":[{"name":"x"}]}]}`, true, 0, "[]", false},
		{"不支持的 mcp_servers", `{` + user + `,"tools":[{"mcp_servers":[{"name":"x"}]}]}`, true, 0, "[]", false},
		{"不支持的 enterpriseWebSearch", `{` + user + `,"tools":[{"enterpriseWebSearch":{}}]}`, true, 0, "[]", false},
		{"不支持的 enterprise_web_search", `{` + user + `,"tools":[{"enterprise_web_search":{}}]}`, true, 0, "[]", false},
		{"不支持的 retrieval", `{` + user + `,"tools":[{"retrieval":{"vertexAiSearch":{}}}]}`, true, 0, "[]", false},
		{"第二个工具组里的不支持工具", `{` + user + `,"tools":[{"codeExecution":{}},{"file_search":{}}]}`, true, 0, "[code_execution]", false},
		{"批量写法里的不支持工具", `{"requests":[{` + user + `,"tools":[{"computer_use":{}}]}]}`, true, 0, "[]", false},
		{"第二个工具组里的 snake_case（照常映射）", `{` + user + `,"tools":[{"codeExecution":{}},{"google_search":{}}]}`, false, 0, "[code_execution]", true},
		{"批量写法里的 snake_case（照常映射）", `{"requests":[{` + user + `,"tools":[{"google_search":{}}]}]}`, false, 0, "[]", true},
		{"空的 functionDeclarations（空声明，可开）", `{` + user + `,"tools":[{"functionDeclarations":[]}]}`, false, 0, "[]", false},
		{"空的 function_declarations（空声明，可开）", `{` + user + `,"tools":[{"function_declarations":[]}]}`, false, 0, "[]", false},
		{"空的工具组（可开）", `{` + user + `,"tools":[{}]}`, false, 0, "[]", false},
		{"null 的 snake_case 字段（可开）", `{` + user + `,"tools":[{"google_search":null,"function_declarations":null}]}`, false, 0, "[]", false},
		{"没有工具（可开）", `{` + user + `}`, false, 0, "[]", false},
		{"camelCase 照旧映射", `{` + user + `,"tools":[{"codeExecution":{}}]}`, false, 0, "[code_execution]", false},
	} {
		t.Run("gemini/"+test.name, func(t *testing.T) {
			request, err := droppedGemini(t, test.body)
			if err != nil {
				t.Fatal(err)
			}
			google := fmt.Sprint(request.Tools.Google)
			if request.Tools.Dropped != test.dropped || len(request.Tools.Functions) != test.functions || google != test.google ||
				(request.Tools.GoogleSearch != nil) != test.search {
				t.Fatalf("Dropped=%t 函数=%d Google=%s 搜索=%v，期望 %t %d %s 搜索=%t", request.Tools.Dropped, len(request.Tools.Functions), google,
					request.Tools.GoogleSearch, test.dropped, test.functions, test.google, test.search)
			}
		})
	}
	for _, test := range []struct {
		name, body string
		dropped    bool
	}{
		{"旧版 functions", `{"model":"m","messages":[{"role":"user","content":"hi"}],"functions":[{"name":"lookup"}]}`, true},
		{"旧版 function_call none", `{"model":"m","messages":[{"role":"user","content":"hi"}],"function_call":"none"}`, true},
		{"旧版 function_call 对象", `{"model":"m","messages":[{"role":"user","content":"hi"}],"function_call":{"name":"lookup"}}`, true},
		{"空的 functions（可开）", `{"model":"m","messages":[{"role":"user","content":"hi"}],"functions":[]}`, false},
		{"null（可开）", `{"model":"m","messages":[{"role":"user","content":"hi"}],"functions":null,"function_call":null}`, false},
		{"空的 tools（可开）", `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[]}`, false},
	} {
		t.Run("chat/"+test.name, func(t *testing.T) {
			var request chatRequest
			if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(test.body)), &request); err != nil {
				t.Fatal(err)
			}
			mapped, err := request.toGenerateRequest("req")
			if err != nil {
				t.Fatal(err)
			}
			if mapped.Tools.Dropped != test.dropped || len(mapped.Tools.Functions) != 0 || mapped.Tools.ToolConfig.Mode != "auto" && mapped.Tools.ToolConfig.Mode != "" {
				t.Fatalf("Dropped=%t 函数=%d mode=%q，期望 %t、映射照旧", mapped.Tools.Dropped, len(mapped.Tools.Functions), mapped.Tools.ToolConfig.Mode, test.dropped)
			}
		})
	}
	for _, test := range []struct {
		name, body string
		dropped    bool
		functions  int
	}{
		{"只带工具搜索", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search"}]}`, true, 0},
		{"工具搜索 bm25", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"tool_search_tool_bm25_20251119","name":"tool_search"}]}`, true, 0},
		{"MCP toolset", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"mcp_toolset","mcp_server_name":"x"}]}`, true, 0},
		{"顶层 mcp_servers", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"mcp_servers":[{"type":"url","url":"https://example.com/mcp","name":"x"}]}`, true, 0},
		{"空的 mcp_servers（可开）", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"mcp_servers":[]}`, false, 0},
		{"没有工具（可开）", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, false, 0},
		{"函数照常映射", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`, false, 1},
	} {
		t.Run("anthropic/"+test.name, func(t *testing.T) {
			var request anthropicRequest
			if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(test.body)), &request); err != nil {
				t.Fatal(err)
			}
			mapped, err := request.toGenerateRequest("req")
			if err != nil {
				t.Fatal(err)
			}
			if mapped.Tools.Dropped != test.dropped || len(mapped.Tools.Functions) != test.functions {
				t.Fatalf("Dropped=%t 函数=%d，期望 %t %d", mapped.Tools.Dropped, len(mapped.Tools.Functions), test.dropped, test.functions)
			}
		})
	}

	// 解码出错时的错误文字：与 505ba73 逐字节相同（在 505ba73 的副本里用同一段解码跑出的原文）
	for _, test := range []struct{ body, want string }{
		{`{"contents":[],"tools":["x"]}`, "json: cannot unmarshal string into Go struct field geminiRequest.tools of type api.geminiToolGroup"},
		{`{"contents":[],"tools":[1]}`, "json: cannot unmarshal number into Go struct field geminiRequest.tools of type api.geminiToolGroup"},
		{`{"contents":[],"tools":[{"functionDeclarations":"x"}]}`, "json: cannot unmarshal string into Go struct field geminiToolGroup.tools.functionDeclarations of type []struct { Name string \"json:\\\"name\\\"\"; Description string \"json:\\\"description\\\"\"; Parameters json.RawMessage \"json:\\\"parameters\\\"\"; ParametersJSONSchema json.RawMessage \"json:\\\"parametersJsonSchema\\\"\" }"},
		{`{"contents":[],"tools":[{"functionDeclarations":[{"name":1}]}]}`, "json: cannot unmarshal number into Go struct field .tools.functionDeclarations.name of type string"},
		{`{"contents":[],"tools":[{"googleSearch":{}},{"functionDeclarations":[{"name":"a","description":5}]}]}`, "json: cannot unmarshal number into Go struct field .tools.functionDeclarations.description of type string"},
		{`{"contents":[],"tools":{"a":1}}`, "json: cannot unmarshal object into Go struct field geminiRequest.tools of type []api.geminiToolGroup"},
		{`{"requests":[{"contents":[],"tools":[{"functionDeclarations":[{"name":true}]}]}]}`, "json: cannot unmarshal bool into Go struct field .requests.tools.functionDeclarations.name of type string"},
		{`{"requests":[{"contents":[],"tools":["x"]}]}`, "json: cannot unmarshal string into Go struct field geminiRequest.requests.tools of type api.geminiToolGroup"},
	} {
		var request geminiRequest
		err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(test.body)), &request)
		if fmt.Sprint(err) != test.want {
			t.Errorf("Gemini %s 的错误文字变了：\n%q\n期望\n%q", test.body, fmt.Sprint(err), test.want)
		}
	}
	var chat chatRequest
	if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(`{"model":"m","messages":[],"tools":[1]}`)), &chat); fmt.Sprint(err) !=
		"json: cannot unmarshal number into Go struct field chatRequest.tools of type api.openAITool" {
		t.Errorf("OpenAI 的错误文字变了：%v", err)
	}
	// 新字段写了任意 JSON 都能解码（旧版服务端本来就忽略这些键），不因此报错
	if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(`{"model":"m","messages":[],"functions":"x","function_call":{}}`)), &chat); err != nil {
		t.Errorf("functions 写成字符串时不应解码失败：%v", err)
	}
	var anthropic anthropicRequest
	if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(`{"model":"m","messages":[],"tools":[1]}`)), &anthropic); fmt.Sprint(err) !=
		"json: cannot unmarshal number into Go struct field anthropicRequest.tools of type api.knownTool" {
		t.Errorf("Anthropic 的错误文字变了：%v", err)
	}
	if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(`{"model":"m","messages":[],"mcp_servers":"x"}`)), &anthropic); err != nil {
		t.Errorf("mcp_servers 写成字符串时不应解码失败：%v", err)
	}
}

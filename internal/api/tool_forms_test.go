package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 工具的其他写法：Gemini 原生的 snake_case 工具键（SillyTavern 的 Google 源、one-api 的 Gemini 渠道发 function_declarations 与 google_search，
// 官方 REST 两种写法都接受）与 new-api 约定的伪函数名（googleSearch、codeExecution、urlContext）。原先前者被悄悄丢掉（只置 Dropped），
// 后者被当成普通函数声明；现在都映射成对应的工具，之后与其他写法一样按模型目录校验，图片模型按目录去掉接不了的（aistudio/image_tools.go）

// toolFormsSchema 为测试用的函数参数 Schema
const toolFormsSchema = `{"type":"object","properties":{"m":{"type":"string"}}}`

// toolFormsGemini 用 tools 与额外的顶层字段拼一个 Gemini 请求，解码、合并兼容写法并映射
func toolFormsGemini(t *testing.T, tools, extra string) (aistudio.Tools, error) {
	t.Helper()
	request, err := droppedGemini(t, `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"tools":`+tools+extra+`}`)
	return request.Tools, err
}

// TestGeminiSnakeCaseToolsMatchCamelCase snake_case 写法与 camelCase 写法映射出的工具逐项相同（函数、搜索选项、Google 工具、tool_choice），
// 映射结果非空、不置 Dropped
func TestGeminiSnakeCaseToolsMatchCamelCase(t *testing.T) {
	fn := `{"name":"save_memory","description":"save","parameters":` + toolFormsSchema + `}`
	for _, test := range []struct{ name, camel, snake, extra string }{
		{"函数", `[{"functionDeclarations":[` + fn + `]}]`, `[{"function_declarations":[` + fn + `]}]`, ""},
		{"函数（没写参数）", `[{"functionDeclarations":[{"name":"ping"}]}]`, `[{"function_declarations":[{"name":"ping"}]}]`, ""},
		{"函数（parametersJsonSchema）", `[{"functionDeclarations":[{"name":"f","parameters":{"type":"object"},"parametersJsonSchema":` + toolFormsSchema + `}]}]`,
			`[{"function_declarations":[{"name":"f","parameters":{"type":"object"},"parameters_json_schema":` + toolFormsSchema + `}]}]`, ""},
		{"函数 + ANY 指定函数（SillyTavern 的 tool_config）", `[{"functionDeclarations":[` + fn + `]}]`, `[{"function_declarations":[` + fn + `]}]`,
			`,"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":["save_memory"]}}`},
		{"搜索", `[{"googleSearch":{}}]`, `[{"google_search":{}}]`, ""},
		{"搜索（网页与图片）", `[{"googleSearch":{"searchTypes":{"webSearch":{},"imageSearch":{}}}}]`,
			`[{"google_search":{"search_types":{"web_search":{},"image_search":{}}}}]`, ""},
		{"搜索（只有图片）", `[{"googleSearch":{"searchTypes":{"imageSearch":{}}}}]`, `[{"google_search":{"search_types":{"image_search":{}}}}]`, ""},
		{"搜索（时间范围）", `[{"googleSearch":{"timeRangeFilter":{"startTime":"2026-01-01T00:00:00Z","endTime":"2026-02-01T00:00:00Z"}}}]`,
			`[{"google_search":{"time_range_filter":{"start_time":"2026-01-01T00:00:00Z","end_time":"2026-02-01T00:00:00Z"}}}]`, ""},
		{"旧版检索", `[{"googleSearchRetrieval":{"dynamicRetrievalConfig":{"mode":"MODE_DYNAMIC"}}}]`,
			`[{"google_search_retrieval":{"dynamic_retrieval_config":{"mode":"MODE_DYNAMIC"}}}]`, ""},
		{"代码执行、读网页、地图、图片搜索", `[{"codeExecution":{}},{"urlContext":{}},{"googleMaps":{}},{"imageSearch":{}}]`,
			`[{"code_execution":{}},{"url_context":{}},{"google_maps":{}},{"image_search":{}}]`, ""},
		{"SillyTavern 的 Google 源（函数一组、搜索一组）", `[{"functionDeclarations":[` + fn + `]},{"googleSearch":{}}]`,
			`[{"function_declarations":[` + fn + `]},{"google_search":{}}]`, `,"tool_config":{"function_calling_config":{"mode":"AUTO"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			camel, err := toolFormsGemini(t, test.camel, test.extra)
			if err != nil {
				t.Fatal(err)
			}
			snake, err := toolFormsGemini(t, test.snake, test.extra)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(camel, snake) {
				t.Fatalf("两种写法映射结果不同：\ncamelCase  %+v\nsnake_case %+v", camel, snake)
			}
			if snake.Dropped || len(snake.Functions)+len(snake.Google) == 0 && snake.GoogleSearch == nil {
				t.Fatalf("snake_case 应照常映射、不置 Dropped：%+v", snake)
			}
		})
	}
}

// TestGeminiSnakeCaseToolDetails 两种写法的细节：googleSearch 里的键两种写法都认（camelCase 外层也认 snake_case 内层），同一项两种写法都写了时以
// camelCase 为准；同一工具组里两种写法都有时一并映射（函数 camelCase 在前）；parametersJsonSchema 为 null 时不覆盖 parameters
func TestGeminiSnakeCaseToolDetails(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name, tools string
		web, image  bool
		start, end  time.Time
	}{
		{"snake 外层、camelCase 内层", `[{"google_search":{"searchTypes":{"imageSearch":{}}}}]`, false, true, time.Time{}, time.Time{}},
		{"camelCase 外层、snake 内层", `[{"googleSearch":{"search_types":{"image_search":{}}}}]`, false, true, time.Time{}, time.Time{}},
		{"searchTypes 里两种写法混用", `[{"google_search":{"search_types":{"webSearch":{},"image_search":{}}}}]`, true, true, time.Time{}, time.Time{}},
		{"searchTypes 与 search_types 都写了，以 camelCase 为准", `[{"google_search":{"searchTypes":{"webSearch":{}},"search_types":{"image_search":{}}}}]`,
			true, false, time.Time{}, time.Time{}},
		{"search_types 两项都没启用时按网页", `[{"google_search":{"search_types":{"web_search":null}}}]`, true, false, time.Time{}, time.Time{}},
		{"time_range_filter 只写开始", `[{"google_search":{"time_range_filter":{"start_time":"2026-01-01T00:00:00Z"}}}]`, true, false, start, time.Time{}},
		{"startTime 与 start_time 都写了，以 camelCase 为准",
			`[{"google_search":{"time_range_filter":{"startTime":"2026-01-01T00:00:00Z","start_time":"2026-02-01T00:00:00Z","end_time":"2026-02-01T00:00:00Z"}}}]`,
			true, false, start, end},
		{"同一工具组里 googleSearch 与 google_search 合并", `[{"googleSearch":{},"google_search":{"search_types":{"image_search":{}}}}]`, true, true, time.Time{}, time.Time{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tools, err := toolFormsGemini(t, test.tools, "")
			if err != nil {
				t.Fatal(err)
			}
			search := tools.GoogleSearch
			if search == nil || search.WebSearch != test.web || search.ImageSearch != test.image {
				t.Fatalf("搜索选项 %+v，期望网页=%t 图片=%t", search, test.web, test.image)
			}
			var gotStart, gotEnd time.Time
			if search.TimeRange != nil {
				gotStart, gotEnd = search.TimeRange.StartTime, search.TimeRange.EndTime
			}
			if !gotStart.Equal(test.start) || !gotEnd.Equal(test.end) {
				t.Fatalf("时间范围 %v～%v，期望 %v～%v", gotStart, gotEnd, test.start, test.end)
			}
		})
	}

	tools, err := toolFormsGemini(t, `[{"functionDeclarations":[{"name":"a"}],"function_declarations":[{"name":"b","parameters":`+toolFormsSchema+
		`,"parameters_json_schema":null,"parametersJsonSchema":null}]}]`, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, function := range tools.Functions {
		names = append(names, function.Name)
	}
	if !slices.Equal(names, []string{"a", "b"}) || string(tools.Functions[0].Parameters) != `{"type":"object","properties":{}}` ||
		string(tools.Functions[1].Parameters) != toolFormsSchema {
		t.Fatalf("同一工具组两种写法的函数 %+v，期望 a、b 依次映射，null 的 Schema 不覆盖 parameters", tools.Functions)
	}
	// parametersJsonSchema 两种写法都写了时以 camelCase 为准
	tools, err = toolFormsGemini(t, `[{"function_declarations":[{"name":"f","parameters_json_schema":{"type":"object"},"parametersJsonSchema":`+toolFormsSchema+`}]}]`, "")
	if err != nil || len(tools.Functions) != 1 || string(tools.Functions[0].Parameters) != toolFormsSchema {
		t.Fatalf("函数 %+v（%v），期望取 parametersJsonSchema", tools.Functions, err)
	}
}

// TestGeminiToolFormErrors 写错时返回 400，错误文字带客户端写的键名；camelCase 写法的错误文字与原先相同
func TestGeminiToolFormErrors(t *testing.T) {
	for _, test := range []struct{ tools, want string }{
		{`[{"google_search":"on"}]`, "google_search must be an object"},
		{`[{"googleSearch":"on"}]`, "googleSearch must be an object"},
		{`[{"google_search":{"time_range_filter":{"start_time":"bad"}}}]`, "google_search.time_range_filter.start_time: "},
		{`[{"google_search":{"timeRangeFilter":{"end_time":"bad"}}}]`, "google_search.timeRangeFilter.end_time: "},
		{`[{"googleSearch":{"timeRangeFilter":{"startTime":"bad"}}}]`, "googleSearch.timeRangeFilter.startTime: "},
		{`[{"googleSearch":{"timeRangeFilter":{"endTime":"bad"}}}]`, "googleSearch.timeRangeFilter.endTime: "},
		{`[{"function_declarations":{"name":"f"}}]`, "function_declarations must be an array of function declarations"},
		{`[{"function_declarations":[{"name":1}]}]`, "function_declarations must be an array of function declarations"},
		{`[{"function_declarations":[{"description":"no name"}]}]`, "function declaration name is required"},
		{`[{"functionDeclarations":[{"description":"no name"}]}]`, "function declaration name is required"},
		{`[{"google_search_retrieval":"on"}]`, "google_search_retrieval must be an object"},
		{`[{"googleSearchRetrieval":"on"}]`, "googleSearchRetrieval must be an object"},
	} {
		_, err := toolFormsGemini(t, test.tools, "")
		if err == nil || !strings.HasPrefix(err.Error(), test.want) {
			t.Fatalf("%s：错误 %v，期望以 %q 开头", test.tools, err, test.want)
		}
	}
}

// toolFormsChat 解码并映射一个 OpenAI Chat 请求（extra 为 messages 之后的字段，含开头的逗号）
func toolFormsChat(t *testing.T, extra string) aistudio.GenerateRequest {
	t.Helper()
	var request chatRequest
	body := `{"model":"m","messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`
	if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewBufferString(body)), &request); err != nil {
		t.Fatal(err)
	}
	mapped, err := request.toGenerateRequest("req")
	if err != nil {
		t.Fatal(err)
	}
	return mapped
}

// TestOpenAINewAPIBuiltinFunctions new-api 的伪函数名 googleSearch、codeExecution、urlContext 没有声明参数时按对应的 Google 内置工具映射；
// 带了参数、名字大小写不同的同名函数照常声明；与真函数、web_search_options 一起时各归各位；tool_choice 指定伪函数名时只开启它对应的内置工具
func TestOpenAINewAPIBuiltinFunctions(t *testing.T) {
	fn := func(name, parameters string) string {
		tool := `{"type":"function","function":{"name":"` + name + `"`
		if parameters != "" {
			tool += `,"parameters":` + parameters
		}
		return tool + `}}`
	}
	for _, test := range []struct {
		name, tools      string
		functions        []string
		google           string
		search, required bool
	}{
		{"googleSearch 没写参数", fn("googleSearch", ""), nil, "[google_search]", false, false},
		{"googleSearch 参数为 null", fn("googleSearch", "null"), nil, "[google_search]", false, false},
		{"googleSearch 参数为空对象", fn("googleSearch", "{}"), nil, "[google_search]", false, false},
		{"googleSearch 参数为没有属性的对象", fn("googleSearch", `{"type":"object","properties":{}}`), nil, "[google_search]", false, false},
		{"googleSearch 参数为 zod 生成的空对象", fn("googleSearch",
			`{"type":"object","properties":{},"required":[],"additionalProperties":false,"$schema":"http://json-schema.org/draft-07/schema#"}`),
			nil, "[google_search]", false, false},
		{"codeExecution", fn("codeExecution", `{"type":"object"}`), nil, "[code_execution]", false, false},
		{"urlContext", fn("urlContext", `{"properties":null,"required":null}`), nil, "[url_context]", false, false},
		{"带参数的 googleSearch 是客户端自己的函数", fn("googleSearch", toolFormsSchema), []string{"googleSearch"}, "[]", false, false},
		{"带 required 的 urlContext 是客户端自己的函数", fn("urlContext", `{"type":"object","required":["url"]}`), []string{"urlContext"}, "[]", false, false},
		{"参数不是对象的 codeExecution 是客户端自己的函数", fn("codeExecution", `{"type":"string"}`), []string{"codeExecution"}, "[]", false, false},
		{"带其他 Schema 键的 googleSearch 是客户端自己的函数", fn("googleSearch", `{"type":"object","anyOf":[{"required":["q"]}]}`), []string{"googleSearch"}, "[]", false, false},
		{"名字大小写不同不认", fn("GoogleSearch", "") + "," + fn("google_search", "") + "," + fn("codeexecution", ""),
			[]string{"GoogleSearch", "google_search", "codeexecution"}, "[]", false, false},
		{"与真函数一起：各归各位、按请求顺序", fn("save_memory", toolFormsSchema) + "," + fn("urlContext", "") + "," + fn("googleSearch", "") + "," +
			fn("codeExecution", "") + "," + fn("googleSearch", "{}"), []string{"save_memory"}, "[url_context google_search code_execution]", false, false},
		{"与 web_search 一起只算一次", fn("googleSearch", "") + `,{"type":"web_search"}`, nil, "[google_search]", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			mapped := toolFormsChat(t, `,"tools":[`+test.tools+`]`)
			var names []string
			for _, function := range mapped.Tools.Functions {
				names = append(names, function.Name)
			}
			if !slices.Equal(names, test.functions) || fmt.Sprint(mapped.Tools.Google) != test.google || (mapped.Tools.GoogleSearch != nil) != test.search {
				t.Fatalf("函数 %q Google %v 搜索 %v，期望 %q %s", names, mapped.Tools.Google, mapped.Tools.GoogleSearch, test.functions, test.google)
			}
		})
	}

	// web_search_options 与伪函数：搜索选项照旧，google_search 只列一次
	mapped := toolFormsChat(t, `,"tools":[`+fn("googleSearch", "")+`],"web_search_options":{"search_context_size":"high"}`)
	if fmt.Sprint(mapped.Tools.Google) != "[google_search]" || mapped.Tools.GoogleSearch == nil || mapped.Tools.GoogleSearch.ContextSize != "high" {
		t.Fatalf("web_search_options 与伪函数：%+v", mapped.Tools)
	}
	// tool_choice required + 只有伪函数：按必须使用内置工具处理，选号前的校验照常通过
	mapped = toolFormsChat(t, `,"tools":[`+fn("googleSearch", "")+`],"tool_choice":"required"`)
	if mapped.Tools.ToolConfig.Mode != "required" || len(mapped.Tools.Functions) != 0 || aistudio.ValidateToolChoice(mapped.Tools) != nil {
		t.Fatalf("required + 伪函数：%+v（%v）", mapped.Tools, aistudio.ValidateToolChoice(mapped.Tools))
	}
	// tool_choice 指定伪函数名：与 Anthropic 指定 server tool 相同，仍为必须调用、只开启它对应的内置工具（真函数与其余内置工具不带），
	// 选号前的校验照常通过；web_search_options 只在指定的是 googleSearch 时生效。不改写时这个名字已不是函数，会按“引用了未声明函数”400
	named := func(name string) string {
		return `"tool_choice":{"type":"function","function":{"name":"` + name + `"}}`
	}
	realFn := fn("save_memory", toolFormsSchema)
	for _, test := range []struct {
		name, extra string
		google      string
		search      string
	}{
		{"只有伪函数", `,"tools":[` + fn("googleSearch", "") + `],` + named("googleSearch"), "[google_search]", ""},
		{"与真函数、其他伪函数一起：只留指定的", `,"tools":[` + realFn + "," + fn("googleSearch", "") + "," + fn("codeExecution", "") + `,{"type":"url_context"}],` +
			named("codeExecution"), "[code_execution]", ""},
		{"指定 googleSearch：搜索选项照旧", `,"tools":[` + fn("googleSearch", "") + "," + fn("urlContext", "") + `],` + named("googleSearch") +
			`,"web_search_options":{"search_context_size":"high"}`, "[google_search]", "high"},
		{"指定 urlContext：搜索选项不开启搜索", `,"tools":[` + fn("urlContext", "") + `],` + named("urlContext") +
			`,"web_search_options":{"search_context_size":"high"}`, "[url_context]", ""},
	} {
		mapped := toolFormsChat(t, test.extra)
		config := mapped.Tools.ToolConfig
		search := ""
		if mapped.Tools.GoogleSearch != nil {
			search = mapped.Tools.GoogleSearch.ContextSize
		}
		if config.Mode != "required" || len(config.AllowedFunctionNames) != 0 || len(mapped.Tools.Functions) != 0 ||
			fmt.Sprint(mapped.Tools.Google) != test.google || search != test.search || (search == "") != (mapped.Tools.GoogleSearch == nil) {
			t.Fatalf("指定伪函数名，%s：%+v（搜索 %+v）", test.name, mapped.Tools, mapped.Tools.GoogleSearch)
		}
		if err := aistudio.ValidateToolChoice(mapped.Tools); err != nil {
			t.Fatalf("指定伪函数名，%s：选号前的校验 %v", test.name, err)
		}
	}
	// 带参数的同名函数是客户端自己的函数：照常按指定函数处理
	mapped = toolFormsChat(t, `,"tools":[`+fn("googleSearch", toolFormsSchema)+`],`+named("googleSearch"))
	if config := mapped.Tools.ToolConfig; config.Mode != "required" || !slices.Equal(config.AllowedFunctionNames, []string{"googleSearch"}) ||
		len(mapped.Tools.Functions) != 1 || len(mapped.Tools.Google) != 0 || aistudio.ValidateToolChoice(mapped.Tools) != nil {
		t.Fatalf("指定带参数的同名函数：%+v", mapped.Tools)
	}
	// 同一个名字既有伪函数又有带参数的真函数：指定的是真函数，照常按指定函数处理，伪函数照旧映射成内置工具
	mapped = toolFormsChat(t, `,"tools":[`+fn("googleSearch", "")+","+fn("googleSearch", toolFormsSchema)+`],`+named("googleSearch"))
	if config := mapped.Tools.ToolConfig; config.Mode != "required" || !slices.Equal(config.AllowedFunctionNames, []string{"googleSearch"}) ||
		len(mapped.Tools.Functions) != 1 || fmt.Sprint(mapped.Tools.Google) != "[google_search]" || aistudio.ValidateToolChoice(mapped.Tools) != nil {
		t.Fatalf("伪函数与同名真函数都在、指定这个名字：%+v", mapped.Tools)
	}
	// 指定没有声明的伪函数名：照旧按“引用了未声明函数”在选号前返回 400
	mapped = toolFormsChat(t, `,"tools":[`+fn("googleSearch", "")+`],`+named("urlContext"))
	if err := aistudio.ValidateToolChoice(mapped.Tools); err == nil || !strings.Contains(err.Error(), "未声明函数") {
		t.Fatalf("指定没有声明的伪函数名：%v，期望引用了未声明函数", err)
	}
	// 伪函数的声明不发送：映射结果里没有这个名字的函数（排查记录、编码器都看不到它）
	raw, _ := json.Marshal(toolFormsChat(t, `,"tools":[`+fn("googleSearch", "")+`]`).Tools)
	if strings.Contains(string(raw), "googleSearch") {
		t.Fatalf("伪函数不应作为函数声明：%s", raw)
	}
}

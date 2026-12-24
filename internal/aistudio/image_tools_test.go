package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// 图片模型按所选账户的目录行去掉接不了的工具（image_tools.go）的测试

// imageToolsTestModel 返回图片模型（能力码 21）的目录行，另带 caps 列出的能力
func imageToolsTestModel(caps ...string) Model {
	capabilities := map[string]bool{"image_route": true}
	for _, capability := range caps {
		capabilities[capability] = true
	}
	return Model{ID: nb3TestID, Capabilities: capabilities}
}

// cloneTestTools 深拷贝 Tools（核对调用方的切片与指针没有被改）
func cloneTestTools(tools Tools) Tools {
	cloned := tools
	cloned.Functions = slices.Clone(tools.Functions)
	cloned.Google = slices.Clone(tools.Google)
	if tools.GoogleSearch != nil {
		search := *tools.GoogleSearch
		search.AllowedDomains = slices.Clone(search.AllowedDomains)
		cloned.GoogleSearch = &search
	}
	cloned.ToolConfig.AllowedFunctionNames = slices.Clone(tools.ToolConfig.AllowedFunctionNames)
	if tools.ToolConfig.ParallelCalls != nil {
		parallel := *tools.ToolConfig.ParallelCalls
		cloned.ToolConfig.ParallelCalls = &parallel
	}
	return cloned
}

// TestDropImageTools 逐项去掉目录没列出的工具（U1）：每行核对返回的 Tools、去掉的清单、一并忽略的 tool_choice 与照常发送的清单；
// 写了说明的行整理后都能过 validateRequestedTools 与 ValidateToolChoice；调用方的 Google 切片与 GoogleSearch 指针内容不变（U1-m）。
// all 的行（k 起，NB3 图片任务真的发送）不看目录，目录列出的工具也一律去掉，清单不带能力码
func TestDropImageTools(t *testing.T) {
	no := false
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object"}`)}
	remove := FunctionDeclaration{Name: "delete_memory", Parameters: json.RawMessage(`{"type":"object"}`)}
	for _, test := range []struct {
		name    string
		tools   Tools
		caps    []string
		want    Tools
		dropped []string
		choice  string
		kept    []string
		// invalid 为整理后 validateRequestedTools 照旧报的错（与目录无关的写法冲突）
		invalid string
		// all 为 NB3 图片任务真的发送（整组工具不发）
		all bool
	}{
		{
			name: "a 函数，无码 10", tools: Tools{Functions: []FunctionDeclaration{save}},
			want: Tools{Dropped: true}, dropped: []string{"1 个函数声明（能力码 10）"},
		},
		{
			name: "b 函数，有码 10", tools: Tools{Functions: []FunctionDeclaration{save}}, caps: []string{"function_declarations"},
			want: Tools{Functions: []FunctionDeclaration{save}},
		},
		{
			name: "c 函数 + required", tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required"}},
			want: Tools{Dropped: true}, dropped: []string{"1 个函数声明（能力码 10）"}, choice: "tool_choice required",
		},
		{
			name: "c' 函数 + validated", tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "validated"}},
			want: Tools{Dropped: true}, dropped: []string{"1 个函数声明（能力码 10）"}, choice: "tool_choice validated",
		},
		{
			name: "d 两个函数 + 指定其一 + 不并行",
			tools: Tools{Functions: []FunctionDeclaration{save, remove}, ToolConfig: ToolConfig{
				Mode: "required", AllowedFunctionNames: []string{"save_memory"}, ParallelCalls: &no,
			}},
			want: Tools{Dropped: true}, dropped: []string{"2 个函数声明（能力码 10）"}, choice: "tool_choice 指定的函数 save_memory",
		},
		{
			name: "e 函数 + 搜索（有码 12）+ required", caps: []string{"google_search"},
			tools: Tools{Functions: []FunctionDeclaration{save}, GoogleSearch: &GoogleSearchOptions{}, ToolConfig: ToolConfig{Mode: "required"}},
			want:  Tools{GoogleSearch: &GoogleSearchOptions{}, Dropped: true}, dropped: []string{"1 个函数声明（能力码 10）"},
			choice: "tool_choice required", kept: []string{"google_search"},
		},
		{
			name: "f 函数（有码 10）+ code_execution（无码 9）+ required", caps: []string{"function_declarations"},
			tools:   Tools{Functions: []FunctionDeclaration{save}, Google: []string{"code_execution"}, ToolConfig: ToolConfig{Mode: "required", ParallelCalls: &no}},
			want:    Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required", ParallelCalls: &no}, Dropped: true},
			dropped: []string{"code_execution（能力码 9）"}, kept: []string{"1 个函数声明"},
		},
		{
			name: "g 网页与图片搜索，只有码 54", caps: []string{"image_search"},
			tools:   Tools{GoogleSearch: &GoogleSearchOptions{WebSearch: true, ImageSearch: true, ContextSize: "high"}},
			want:    Tools{GoogleSearch: &GoogleSearchOptions{ImageSearch: true, ContextSize: "high"}, Dropped: true},
			dropped: []string{"google_search（能力码 12）"}, kept: []string{"image_search"},
		},
		{
			name: "h 搜索，无码 12，required", tools: Tools{GoogleSearch: &GoogleSearchOptions{}, ToolConfig: ToolConfig{Mode: "required"}},
			want: Tools{Dropped: true}, dropped: []string{"google_search（能力码 12）"}, choice: "tool_choice required",
		},
		{
			name: "i code_execution、url_context、google_search，只有码 12", caps: []string{"google_search"},
			tools:   Tools{Google: []string{"code_execution", "url_context", "google_search"}},
			want:    Tools{Google: []string{"google_search"}, Dropped: true},
			dropped: []string{"code_execution（能力码 9）", "url_context（能力码 13）"}, kept: []string{"google_search"},
		},
		{
			name: "j tool_choice none", tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}},
			want: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}},
		},
		{
			name: "l 地图 + 代码执行，能力都有；不认识的工具", caps: []string{"google_maps", "code_execution"},
			tools: Tools{Google: []string{"google_maps", "code_execution", "file_search"}},
			want:  Tools{Google: []string{"google_maps", "code_execution", "file_search"}}, invalid: "未知 Google tool",
		},
		{
			name:  "n web_search_options 同时写 GoogleSearch 与 google_search，无码 12：清单只列一次",
			tools: Tools{GoogleSearch: &GoogleSearchOptions{ContextSize: "low"}, Google: []string{"google_search", "url_context"}},
			caps:  []string{"browse"}, want: Tools{Google: []string{"url_context"}, Dropped: true},
			dropped: []string{"google_search（能力码 12）"}, kept: []string{"url_context"},
		},
		{
			name:    "o image_search 与 google_maps，什么都不剩",
			tools:   Tools{Google: []string{"image_search", "google_maps"}, ToolConfig: ToolConfig{Mode: "required"}},
			want:    Tools{Dropped: true},
			dropped: []string{"image_search（能力码 54）", "google_maps（能力码 58）"}, choice: "tool_choice required",
		},
		{
			name: "p 函数（有码 10）+ 网页搜索（有码 12）+ 图片搜索（无码 54）+ 指定函数",
			caps: []string{"function_declarations", "google_search"},
			tools: Tools{Functions: []FunctionDeclaration{save, remove}, GoogleSearch: &GoogleSearchOptions{WebSearch: true, ImageSearch: true},
				Google: []string{"google_search"}, ToolConfig: ToolConfig{Mode: "required", AllowedFunctionNames: []string{"delete_memory"}}},
			want: Tools{Functions: []FunctionDeclaration{save, remove}, GoogleSearch: &GoogleSearchOptions{WebSearch: true},
				Google: []string{"google_search"}, ToolConfig: ToolConfig{Mode: "required", AllowedFunctionNames: []string{"delete_memory"}}, Dropped: true},
			dropped: []string{"image_search（能力码 54）"}, kept: []string{"2 个函数声明", "google_search"},
		},
		{
			// 没有函数、只去掉部分 Google 工具、还剩工具：required 留给剩下的搜索（客户端本来就要求调用工具），tool_choice 不动
			name: "q 搜索 + 代码执行（只有码 12）+ required", caps: []string{"google_search"},
			tools:   Tools{Google: []string{"google_search", "code_execution"}, ToolConfig: ToolConfig{Mode: "required"}},
			want:    Tools{Google: []string{"google_search"}, ToolConfig: ToolConfig{Mode: "required"}, Dropped: true},
			dropped: []string{"code_execution（能力码 9）"}, kept: []string{"google_search"},
		},
		{
			name: "r 网页与图片搜索（只有码 12）+ required", caps: []string{"google_search"},
			tools:   Tools{GoogleSearch: &GoogleSearchOptions{WebSearch: true, ImageSearch: true}, ToolConfig: ToolConfig{Mode: "required"}},
			want:    Tools{GoogleSearch: &GoogleSearchOptions{WebSearch: true}, ToolConfig: ToolConfig{Mode: "required"}, Dropped: true},
			dropped: []string{"image_search（能力码 54）"}, kept: []string{"google_search"},
		},
		{
			name: "s image_search 按码 54 判断（只有码 12）", caps: []string{"google_search"},
			tools: Tools{Google: []string{"image_search"}}, want: Tools{Dropped: true}, dropped: []string{"image_search（能力码 54）"},
		},
		{
			name: "s' image_search（有码 54）", caps: []string{"image_search"},
			tools: Tools{Google: []string{"image_search"}}, want: Tools{Google: []string{"image_search"}},
		},
		{
			name: "t google_maps 按码 58 判断（只有码 9）", caps: []string{"code_execution"},
			tools: Tools{Google: []string{"google_maps"}}, want: Tools{Dropped: true}, dropped: []string{"google_maps（能力码 58）"},
		},
		{
			name: "t' google_maps（有码 58）", caps: []string{"google_maps"},
			tools: Tools{Google: []string{"google_maps"}}, want: Tools{Google: []string{"google_maps"}},
		},
		{
			name: "k 图片任务：目录列出的工具也全去，清单不带能力码", all: true,
			caps: []string{"function_declarations", "google_search", "image_search", "code_execution", "browse"},
			tools: Tools{Functions: []FunctionDeclaration{save, remove}, GoogleSearch: &GoogleSearchOptions{WebSearch: true, ImageSearch: true, ContextSize: "high"},
				Google: []string{"google_search", "code_execution", "url_context"}, ToolConfig: ToolConfig{Mode: "required", ParallelCalls: &no}},
			want:    Tools{Dropped: true},
			dropped: []string{"2 个函数声明", "google_search", "image_search", "code_execution", "url_context"}, choice: "tool_choice required",
		},
		{
			name: "k2 图片任务 + 指定函数", all: true, caps: []string{"function_declarations"},
			tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required", AllowedFunctionNames: []string{"save_memory"}}},
			want:  Tools{Dropped: true}, dropped: []string{"1 个函数声明"}, choice: "tool_choice 指定的函数 save_memory",
		},
		{
			name: "k3 图片任务：地图 + 代码执行一并去掉，不再有写法冲突", all: true, caps: []string{"google_maps", "code_execution"},
			tools: Tools{Google: []string{"google_maps", "code_execution"}}, want: Tools{Dropped: true},
			dropped: []string{"google_maps", "code_execution"},
		},
		{
			name: "k4 图片任务：不认识的工具名不动", all: true, caps: []string{"google_search"},
			tools: Tools{Google: []string{"google_search", "file_search"}}, want: Tools{Google: []string{"file_search"}, Dropped: true},
			dropped: []string{"google_search"}, kept: []string{"file_search"}, invalid: "未知 Google tool",
		},
		{
			name: "k5 图片任务 + tool_choice none", all: true,
			tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}},
			want:  Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}},
		},
		{name: "k6 图片任务、不带工具", all: true, caps: []string{"google_search"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := imageToolsTestModel(test.caps...)
			before := cloneTestTools(test.tools)
			got, drop := dropImageTools(test.tools, model, test.all)
			if !reflect.DeepEqual(test.tools, before) {
				t.Fatalf("调用方的工具被改了：%+v，原先 %+v", test.tools, before)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("工具 = %+v（搜索 %+v），期望 %+v（搜索 %+v）", got, got.GoogleSearch, test.want, test.want.GoogleSearch)
			}
			if !slices.Equal(drop.dropped, test.dropped) || drop.choice != test.choice || !slices.Equal(drop.kept, test.kept) {
				t.Fatalf("去掉 %q、tool_choice %q、照常发送 %q；期望 %q、%q、%q", drop.dropped, drop.choice, drop.kept, test.dropped, test.choice, test.kept)
			}
			err := validateRequestedTools(got, model)
			if test.invalid != "" {
				if err == nil || !strings.Contains(err.Error(), test.invalid) {
					t.Fatalf("validateRequestedTools = %v，期望照旧报 %q", err, test.invalid)
				}
				return
			}
			if err != nil {
				t.Fatalf("整理后 validateRequestedTools = %v", err)
			}
			if err := ValidateToolChoice(got); err != nil {
				t.Fatalf("整理后 ValidateToolChoice = %v", err)
			}
		})
	}
}

// TestDropImageToolsMatchesValidation dropImageTools 与 validateRequestedTools 的能力对应一一相同：目录行只列一种能力时，每种 Google 工具
// （Google[] 里的 5 种与 GoogleSearch 的网页、图片搜索）保留与否，与 validateRequestedTools 对只带它的请求是否通过一致。对应错了时，
// 该去掉的留下来照旧本地 400，不该去掉的被悄悄去掉
func TestDropImageToolsMatchesValidation(t *testing.T) {
	tools := map[string]Tools{
		"code_execution": {Google: []string{"code_execution"}},
		"google_search":  {Google: []string{"google_search"}},
		"url_context":    {Google: []string{"url_context"}},
		"image_search":   {Google: []string{"image_search"}},
		"google_maps":    {Google: []string{"google_maps"}},
		"搜索选项（网页）":       {GoogleSearch: &GoogleSearchOptions{WebSearch: true}},
		"搜索选项（图片）":       {GoogleSearch: &GoogleSearchOptions{ImageSearch: true}},
		"搜索选项（都没写，按网页）":  {GoogleSearch: &GoogleSearchOptions{}},
	}
	for name, request := range tools {
		for _, capability := range []string{"code_execution", "google_search", "browse", "image_search", "google_maps", "function_declarations"} {
			model := imageToolsTestModel(capability)
			got, drop := dropImageTools(request, model, false)
			valid := validateRequestedTools(request, model) == nil
			if kept := len(drop.dropped) == 0; kept != valid {
				t.Errorf("%s，目录只有 %s：保留=%v（去掉 %q），validateRequestedTools 通过=%v", name, capability, kept, drop.dropped, valid)
			}
			if err := validateRequestedTools(got, model); err != nil {
				t.Errorf("%s，目录只有 %s：整理后 validateRequestedTools = %v", name, capability, err)
			}
		}
	}
}

// TestGenerateImageToolsConflict 与目录无关的写法冲突（U4）：图片模型的 Google Maps 与 Code Execution、URL Context 同时使用时，不论这次选中
// 账户的目录行列出哪一边（两边都列、只列地图、都不列），都在去掉工具之前按参数错误返回、错误文字相同、上游 0 次、不写说明；原先目录缺一边时
// 那一边被去掉，冲突看不到，同一请求按所选账户时而 400、时而照常发送并写“照常发送：google_maps”。tool_choice none 时不发工具，照常发送。
// 其他本地校验不过（不认识的 Google 工具名、停止序列太长）的请求同样不写“已忽略、照常发送”的说明。文本模型照旧按目录报错
func TestGenerateImageToolsConflict(t *testing.T) {
	nb3Edit := func(row []any) { row[75], row[76], row[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 2 }
	catalog := nb3Catalog(t, nb3TestRow(), nb3TextRow(),
		nb3Row("nb3-maps-code", []int{9, 21, 47, 49, 58, 102}, nb3Edit), nb3Row("nb3-maps", []int{21, 47, 49, 58, 102}, nb3Edit))
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object","properties":{"m":{"type":"string"}}}`)}
	request := func(model string, tools Tools) GenerateRequest {
		t.Helper()
		request := regenRequest(model)
		request.Tools = tools
		prepared, _, err := prepareToolRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return prepared
	}
	const conflict = "google_maps 不能与 code_execution 或 url_context 同时使用"
	if err := validateRequestedTools(Tools{Google: []string{"google_maps", "code_execution"}},
		imageToolsTestModel("google_maps", "code_execution")); err == nil || err.Error() != conflict {
		t.Fatalf("前提：validateRequestedTools 的冲突文字 = %v", err)
	}
	for _, model := range []string{"nb3-maps-code", "nb3-maps", nb3TestID} {
		for _, tools := range []Tools{
			{Google: []string{"google_maps", "code_execution"}},
			{Google: []string{"google_maps", "url_context", "code_execution"}},
			{Functions: []FunctionDeclaration{save}, Google: []string{"url_context", "google_maps"}, ToolConfig: ToolConfig{Mode: "required"}},
		} {
			bodies, notes, err := runImageToolsGenerate(t, catalog, request(model, tools), false)
			if !errors.Is(err, ErrInvalidArgument) || !strings.HasSuffix(err.Error(), ": "+conflict) || len(bodies) != 0 || len(notes) != 0 {
				t.Errorf("%s %+v：错误 %v、请求体 %d 个、说明 %q，期望冲突的参数错误、不发送、不写说明", model, tools, err, len(bodies), notes)
			}
		}
		bodies, notes, err := runImageToolsGenerate(t, catalog, request(model, Tools{
			Google: []string{"google_maps", "code_execution"}, ToolConfig: ToolConfig{Mode: "none"},
		}), false)
		if err != nil || len(bodies) != 1 || len(notes) != 0 {
			t.Errorf("%s none：错误 %v、请求体 %d 个、说明 %q，期望照常发送", model, err, len(bodies), notes)
		}
	}

	// 其他本地校验不过：不认识的工具名（原先先写“code_execution（能力码 9）；照常发送：file_search”再 400）、停止序列太长
	bodies, notes, err := runImageToolsGenerate(t, catalog, request(nb3TestID, Tools{Google: []string{"code_execution", "file_search"}}), false)
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "未知 Google tool") || len(bodies) != 0 || len(notes) != 0 {
		t.Errorf("不认识的工具名：错误 %v、请求体 %d 个、说明 %q，期望参数错误、不写说明", err, len(bodies), notes)
	}
	stops := request(nb3TestID, Tools{Functions: []FunctionDeclaration{save}})
	stops.Config.StopSequences = []string{strings.Repeat("x", maxStopSequenceBytes+1)}
	bodies, notes, err = runImageToolsGenerate(t, catalog, stops, false)
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "stop sequence") || len(bodies) != 0 || len(notes) != 0 {
		t.Errorf("停止序列太长：错误 %v、请求体 %d 个、说明 %q，期望参数错误、不写说明", err, len(bodies), notes)
	}
	// 文本模型不在范围：照旧按目录先报缺能力（目录没有码 58）
	bodies, notes, err = runImageToolsGenerate(t, catalog, request("golden-text", Tools{Google: []string{"google_maps", "code_execution"}}), false)
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "不支持 google_maps") || len(bodies) != 0 || len(notes) != 0 {
		t.Errorf("文本模型：错误 %v、请求体 %d 个、说明 %q，期望照旧报不支持 google_maps", err, len(bodies), notes)
	}
}

// TestImageToolsNote 说明原文：清单以“、”连接，tool_choice 与照常发送各跟一段；NB3 图片任务真的发送时换成任务的一行（N3）
func TestImageToolsNote(t *testing.T) {
	for _, test := range []struct {
		drop imageToolsDrop
		want string
		task string
	}{
		{imageToolsDrop{dropped: []string{"1 个函数声明（能力码 10）"}},
			"模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）", ""},
		{imageToolsDrop{dropped: []string{"1 个函数声明（能力码 10）"}, choice: "tool_choice 指定的函数 save_memory、delete_memory"},
			"模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）；tool_choice 指定的函数 save_memory、delete_memory 一并忽略", ""},
		{imageToolsDrop{dropped: []string{"code_execution（能力码 9）", "url_context（能力码 13）"}, kept: []string{"google_search"}},
			"模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：code_execution（能力码 9）、url_context（能力码 13）；照常发送：google_search", ""},
		{imageToolsDrop{dropped: []string{"google_search（能力码 12）"}, choice: "tool_choice required", kept: []string{"2 个函数声明"}},
			"模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：google_search（能力码 12）；tool_choice required 一并忽略；照常发送：2 个函数声明", ""},
		{imageToolsDrop{dropped: []string{"google_search"}}, "图片任务 upscale 不带工具（与官方说明一致），已忽略、不发给上游：google_search", "upscale"},
		{imageToolsDrop{dropped: []string{"1 个函数声明", "code_execution"}, choice: "tool_choice required"},
			"图片任务 svg_layering 不带工具（与官方说明一致），已忽略、不发给上游：1 个函数声明、code_execution；tool_choice required 一并忽略", "svg_layering"},
	} {
		if got := imageToolsNote(nb3TestID, test.task, test.drop); got != test.want {
			t.Errorf("说明 = %q\n期望 %q", got, test.want)
		}
	}
}

// TestImageToolModel 范围（U2）：图片模型为真；图片 + 视频、带 interactions_api、文本、语音、Omni 为假
func TestImageToolModel(t *testing.T) {
	for _, test := range []struct {
		caps []string
		want bool
	}{
		{[]string{"image_route", "aspect_ratio", "output_resolution"}, true},
		{[]string{"image_route", "capability_code_102"}, true},
		{[]string{"image_route", "video_route"}, false},
		{[]string{"image_route", "interactions_api"}, false},
		{[]string{"chat_model", "function_declarations", "google_search"}, false},
		{[]string{"speech_route"}, false},
		{[]string{"chat_model", "thinking", "interactions_api"}, false},
		{nil, false},
	} {
		capabilities := map[string]bool{}
		for _, capability := range test.caps {
			capabilities[capability] = true
		}
		if got := imageToolModel(Model{ID: "m", Capabilities: capabilities}); got != test.want {
			t.Errorf("imageToolModel(%v) = %v，期望 %v", test.caps, got, test.want)
		}
	}
	// 目录解析出的行：NB3 与旧图片模型在范围内，文本模型、视频图片行与带 field 79 的 Omni 不在
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil), nb3TextRow(),
		nb3Row("video-image", []int{20, 21}, nil),
		nb3Row("golden-omni", []int{1, 25, 52, 59}, func(row []any) { row[6], row[78] = 65536, []any{nil, nil, false, 2} }))
	for id, want := range map[string]bool{nb3TestID: true, "golden-banana": true, "golden-text": false, "video-image": false, "golden-omni": false} {
		if got := imageToolModel(catalog.entries[id].model); got != want {
			t.Errorf("目录行 %s：imageToolModel = %v，期望 %v（能力 %v）", id, got, want, catalog.entries[id].model.Capabilities)
		}
	}
}

// TestPrepareImageToolsUndoRedo 先 prepareToolRequest（PooledService.Generate 的做法）再 prepareImageTools（U3）：
// (1) 函数 + required + 系统提示：系统提示恢复为客户端原文、契约为 nil；
// (2) 函数 + 搜索（有码 12，带搜索深度、域名限制）+ 不并行：搜索偏好保留，“Call at most one function” 去掉；
// (3) 函数（有码 10）+ code_execution（无码 9）+ required：重新整理后的必须调用要求只写函数，不再写 code_execution，契约仍要求调用；
// (4) none、有码 10、文本模型时请求原样不动、没有说明
func TestPrepareImageToolsUndoRedo(t *testing.T) {
	no := false
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object","properties":{"m":{"type":"string"}}}`)}
	entry := func(caps ...string) modelEntry { return modelEntry{model: imageToolsTestModel(caps...)} }
	prepare := func(t *testing.T, request GenerateRequest) GenerateRequest {
		t.Helper()
		prepared, _, err := prepareToolRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return prepared
	}

	t.Run("撤回系统指令与契约", func(t *testing.T) {
		request := prepare(t, GenerateRequest{System: "你是画师", Tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required"}}})
		if request.System == "你是画师" || request.toolContract == nil {
			t.Fatalf("前提：prepareToolRequest 应写要求并建契约：%q %v", request.System, request.toolContract)
		}
		notes, err := prepareImageTools(&request, entry(), false)
		if err != nil {
			t.Fatal(err)
		}
		want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）；tool_choice required 一并忽略"
		if !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
		if request.System != "你是画师" || request.toolContract != nil || request.clientSystem != "" || request.toolHints != "" {
			t.Fatalf("系统提示 %q、契约 %v、clientSystem %q、toolHints %q，期望恢复客户端原文、没有契约", request.System, request.toolContract,
				request.clientSystem, request.toolHints)
		}
		if !reflect.DeepEqual(request.Tools, Tools{Dropped: true}) {
			t.Fatalf("工具 = %+v", request.Tools)
		}
	})

	t.Run("保留的搜索留下搜索偏好", func(t *testing.T) {
		request := prepare(t, GenerateRequest{System: "你是画师", Tools: Tools{
			Functions:    []FunctionDeclaration{save},
			GoogleSearch: &GoogleSearchOptions{ContextSize: "high", AllowedDomains: []string{"example.com"}},
			ToolConfig:   ToolConfig{ParallelCalls: &no},
		}})
		if !strings.Contains(request.System, toolSingleHint) || request.toolContract == nil {
			t.Fatalf("前提：应写单次调用要求并建契约：%q", request.System)
		}
		notes, err := prepareImageTools(&request, entry("google_search"), false)
		if err != nil {
			t.Fatal(err)
		}
		want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）；照常发送：google_search"
		if !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
		hints := "Use high search context depth.\nRestrict web searches to these domains using site: queries: example.com"
		if request.System != "你是画师\n"+hints || request.clientSystem != "你是画师" || request.toolHints != hints {
			t.Fatalf("系统提示 %q（clientSystem %q、toolHints %q），期望只留搜索偏好", request.System, request.clientSystem, request.toolHints)
		}
		if request.toolContract != nil || request.Tools.GoogleSearch == nil || len(request.Tools.Functions) != 0 || request.Tools.ToolConfig.ParallelCalls != nil {
			t.Fatalf("契约 %v、工具 %+v", request.toolContract, request.Tools)
		}
	})

	t.Run("函数保留时按剩下的工具重写必须调用的要求", func(t *testing.T) {
		request := prepare(t, GenerateRequest{System: "你是画师", Tools: Tools{
			Functions: []FunctionDeclaration{save}, Google: []string{"code_execution"}, ToolConfig: ToolConfig{Mode: "required"},
		}})
		if !strings.Contains(request.System, "code_execution") {
			t.Fatalf("前提：必须调用的要求应列出 code_execution：%q", request.System)
		}
		notes, err := prepareImageTools(&request, entry("function_declarations"), false)
		if err != nil {
			t.Fatal(err)
		}
		want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：code_execution（能力码 9）；照常发送：1 个函数声明"
		if !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
		if strings.Contains(request.System, "code_execution") || !strings.Contains(request.System, "save_memory") || !strings.HasPrefix(request.System, "你是画师\n") {
			t.Fatalf("系统提示 = %q，期望只要求调用 save_memory", request.System)
		}
		if request.toolContract == nil || !request.toolContract.required || request.toolContract.serverSide ||
			!slices.Equal(request.toolContract.toolNames, []string{"save_memory"}) || request.Tools.ToolConfig.Mode != "required" {
			t.Fatalf("契约 %+v、tool_choice %+v", request.toolContract, request.Tools.ToolConfig)
		}
	})

	t.Run("不动的情形", func(t *testing.T) {
		for _, test := range []struct {
			name    string
			request GenerateRequest
			entry   modelEntry
		}{
			{"none", GenerateRequest{System: "s", Tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}}}, entry()},
			{"有码 10", GenerateRequest{System: "s", Tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required"}}},
				entry("function_declarations")},
			{"文本模型", GenerateRequest{System: "s", Tools: Tools{GoogleSearch: &GoogleSearchOptions{ContextSize: "high"}}},
				modelEntry{model: Model{ID: "golden-text", Capabilities: map[string]bool{"chat_model": true}}}},
		} {
			request := prepare(t, test.request)
			before := request
			notes, err := prepareImageTools(&request, test.entry, false)
			if err != nil || notes != nil || !reflect.DeepEqual(request, before) {
				t.Fatalf("%s：说明 %q、错误 %v、请求改了=%v", test.name, notes, err, !reflect.DeepEqual(request, before))
			}
		}
	})
}

// imageToolsStream 为一段正文帧与完成帧（Playground GenerateContent 的写法）
const imageToolsStream = "[[" + `[[[[[[null,"好的"]],"model"]]]]` + "," + `[[[null,1]],null,[10,5,15]]` + "]]"

// runImageToolsGenerate 经 Client.Generate 发一次请求（账户目录为 catalog；build 为挂 Build 租约），返回各次发送的请求体与请求说明；
// 出错时返回错误
func runImageToolsGenerate(t *testing.T, catalog modelCatalog, request GenerateRequest, build bool) ([]string, []string, error) {
	t.Helper()
	response := streamResponse(imageToolsStream)
	if build {
		response = streamResponse("[[" + buildPlainItems(buildPlainChunk(`{"text":"好的"}`, "STOP")) + "]]")
	}
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){response}}
	client := regenClient(t, "test", upstream)
	client.catalogs["alice@example.com"] = catalog
	notes := &noteRecorder{}
	ctx := notes.context(context.Background())
	if build {
		ctx = buildTestContext(ctx)
	}
	events, err := client.Generate(ctx, request)
	if err == nil {
		if got := collectEvents(t, events); joinedText(got) != "好的" {
			t.Fatalf("事件 %+v", got)
		}
	}
	upstream.mu.Lock()
	bodies := append([]string(nil), upstream.bodies...)
	upstream.mu.Unlock()
	notes.mu.Lock()
	defer notes.mu.Unlock()
	return bodies, append([]string(nil), notes.notes...), err
}

// TestGenerateImageToolsPerAccount 经 Client.Generate（U4）：
// (1) NB3 行带函数：上游 1 次，请求体与不带工具时逐字节相同（根 field 7 为默认扩展槽），说明一行 N1；
// (2) 这个账户的目录行没有码 12（合并目录有码 12 时 -online 追加的搜索）：去掉、写 N1，不再按账户返回 400；
// (3) Build 租约：请求体没有 tools、toolConfig，与不带工具时相同；
// (4) 文本模型 {1,9,10,12,13} 带 image_search（无码 54）：照旧参数错误、不发送；
// (5) 目录列出码 10、12 的图片模型：工具照发，没有说明
func TestGenerateImageToolsPerAccount(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3TextRow(),
		nb3Row("nb3-tools", []int{10, 12, 21, 47, 49, 102}, func(row []any) { row[75], row[76], row[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 2 }))
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object","properties":{"m":{"type":"string"}}}`)}
	withTools := func(model string, tools Tools) GenerateRequest {
		request := regenRequest(model)
		request.Tools = tools
		return request
	}
	prepared := func(t *testing.T, request GenerateRequest) GenerateRequest {
		t.Helper()
		request, _, err := prepareToolRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return request
	}
	plainPlayground, _, err := runImageToolsGenerate(t, catalog, regenRequest(nb3TestID), false)
	if err != nil || len(plainPlayground) != 1 {
		t.Fatalf("不带工具：%v %v", plainPlayground, err)
	}
	var root []any
	if err := json.Unmarshal([]byte(plainPlayground[0]), &root); err != nil || len(root) < 7 || root[6] == nil {
		t.Fatalf("不带工具的请求体应带默认扩展槽：%s", plainPlayground[0])
	}

	t.Run("NB3 带函数", func(t *testing.T) {
		bodies, notes, err := runImageToolsGenerate(t, catalog, prepared(t, withTools(nb3TestID, Tools{
			Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required"},
		})), false)
		if err != nil || len(bodies) != 1 || bodies[0] != plainPlayground[0] {
			t.Fatalf("错误 %v；请求体 %q，期望与不带工具时相同 %s", err, bodies, plainPlayground[0])
		}
		want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）；tool_choice required 一并忽略"
		if !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
	})

	t.Run("账户没有码 12 的搜索", func(t *testing.T) {
		bodies, notes, err := runImageToolsGenerate(t, catalog, prepared(t, withTools(nb3TestID, Tools{Google: []string{"google_search"}})), false)
		if err != nil || len(bodies) != 1 || bodies[0] != plainPlayground[0] {
			t.Fatalf("错误 %v；请求体 %q", err, bodies)
		}
		if want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：google_search（能力码 12）"; !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
	})

	t.Run("Build 通道", func(t *testing.T) {
		plain, _, err := runImageToolsGenerate(t, catalog, regenRequest(nb3TestID), true)
		if err != nil || len(plain) != 1 || !strings.Contains(plain[0], "generationConfig") {
			t.Fatalf("Build 不带工具：%v %v", plain, err)
		}
		bodies, notes, err := runImageToolsGenerate(t, catalog, prepared(t, withTools(nb3TestID, Tools{
			Functions: []FunctionDeclaration{save}, Google: []string{"code_execution"}, ToolConfig: ToolConfig{Mode: "required"},
		})), true)
		if err != nil || len(bodies) != 1 || bodies[0] != plain[0] || strings.Contains(bodies[0], "tools") || strings.Contains(bodies[0], "toolConfig") {
			t.Fatalf("错误 %v；Build 请求体 %q，期望没有 tools、toolConfig，与不带工具时相同 %s", err, bodies, plain[0])
		}
		want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）、code_execution（能力码 9）；tool_choice required 一并忽略"
		if !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
	})

	t.Run("文本模型照旧 400", func(t *testing.T) {
		bodies, notes, err := runImageToolsGenerate(t, catalog, prepared(t, withTools("golden-text", Tools{Google: []string{"image_search"}})), false)
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "不支持 image_search") || len(bodies) != 0 || len(notes) != 0 {
			t.Fatalf("错误 %v、请求体 %d 个、说明 %q，期望照旧参数错误、不发送", err, len(bodies), notes)
		}
	})

	t.Run("经号池（先追加工具要求再选号发送）", func(t *testing.T) {
		// PooledService.Generate 先按工具设置追加系统指令里的要求再交给 Client.Generate：去掉函数后要求一并撤回，与不带工具时逐字节相同
		pooled := func(request GenerateRequest) ([]string, []string) {
			t.Helper()
			upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(imageToolsStream)}}
			client := regenClient(t, "test", upstream)
			client.catalogs["alice@example.com"] = catalog
			pool := testPoolWithAccount(t, "alice@example.com")
			if err := pool.SetCatalog("alice@example.com", BenefitTierFree, catalog.models); err != nil {
				t.Fatal(err)
			}
			service, err := NewPooledService(pool, client)
			if err != nil {
				t.Fatal(err)
			}
			lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "alice@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			notes := &noteRecorder{}
			events, err := service.Generate(notes.context(ContextWithAccountLease(context.Background(), lease)), request)
			if err != nil {
				t.Fatal(err)
			}
			collectEvents(t, events)
			upstream.mu.Lock()
			defer upstream.mu.Unlock()
			notes.mu.Lock()
			defer notes.mu.Unlock()
			return append([]string(nil), upstream.bodies...), append([]string(nil), notes.notes...)
		}
		plain := regenRequest(nb3TestID)
		plain.System = "你是画师"
		baseline, _ := pooled(plain)
		request := withTools(nb3TestID, Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "required"}})
		request.System = "你是画师"
		bodies, notes := pooled(request)
		if len(baseline) != 1 || len(bodies) != 1 || bodies[0] != baseline[0] || strings.Contains(bodies[0], "save_memory") {
			t.Fatalf("请求体 %q，期望与不带工具时相同 %q", bodies, baseline)
		}
		want := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）；tool_choice required 一并忽略"
		if !slices.Equal(notes, []string{want}) {
			t.Fatalf("说明 = %q", notes)
		}
	})

	t.Run("目录列出的工具照发", func(t *testing.T) {
		bodies, notes, err := runImageToolsGenerate(t, catalog, prepared(t, withTools("nb3-tools", Tools{
			Functions: []FunctionDeclaration{save}, Google: []string{"google_search"},
		})), false)
		if err != nil || len(bodies) != 1 || !strings.Contains(bodies[0], `"save_memory"`) || len(notes) != 0 {
			t.Fatalf("错误 %v、请求体 %q、说明 %q，期望工具照发、没有说明", err, bodies, notes)
		}
	})
}

// 对话历史里的工具痕迹（C2）：图片模型的目录行没有函数声明能力（码 10）时，历史里的函数调用、函数结果与代码执行改为文本发送

// imageToolHistoryNote4 为改写 4 个 part 时的说明原文
const imageToolHistoryNote4 = "模型目录没有给图片模型 gemini-nano-banana-3 列出函数声明能力（能力码 10）：对话历史里的 4 个函数调用、函数结果与代码执行已改为文本发送"

// imageToolHistoryContents 返回带工具痕迹的对话：函数调用（带思考签名）、代码执行与结果，只带调用 ID 的函数结果所在的 tool 消息，
// 以及 tool 消息之后的用户消息（改写后与它合并）；共 4 个要改写的 part
func imageToolHistoryContents() []Content {
	return []Content{
		{Role: RoleUser, Parts: []Part{{Text: "记住我喜欢猫，再算一下 1+1"}}},
		{Role: RoleAssistant, Parts: []Part{
			{FunctionCall: &FunctionCall{ID: "call_1", Name: "save_memory", Arguments: json.RawMessage(`{"content":"喜欢猫"}`), ThoughtSignature: "sig-1"},
				ThoughtSignature: "sig-1"},
			{ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(1+1)"}},
			{CodeExecutionResult: &CodeExecutionResult{Outcome: "OUTCOME_OK", Output: "2"}},
		}},
		{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "call_1", Content: json.RawMessage(`{"result":"saved"}`)}}}},
		{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}},
	}
}

// imageToolHistoryText 为 imageToolHistoryContents 由客户端直接写成文字时的对话（与 InteractionToolHistoryAsText 的写法相同）
func imageToolHistoryText() []Content {
	return []Content{
		{Role: RoleUser, Parts: []Part{{Text: "记住我喜欢猫，再算一下 1+1"}}},
		{Role: RoleAssistant, Parts: []Part{
			{Text: `Tool call save_memory: {"content":"喜欢猫"}`}, {Text: "Executable code (PYTHON):\nprint(1+1)"}, {Text: "Code execution result (OUTCOME_OK):\n2"},
		}},
		{Role: RoleUser, Parts: []Part{{Text: `Tool result save_memory: {"result":"saved"}`}, {Text: "画一只猫"}}},
	}
}

// TestPrepareImageToolsHistory 历史里的工具痕迹（U5）：图片模型的目录行没有码 10 时，函数调用、函数结果与代码执行改为文本（与
// InteractionToolHistoryAsText 的输出相同，tool 消息改为用户消息并与随后的用户消息合并），写一行说明；与请求带不带工具、tool_choice 是否为
// none 无关，目录有码 9 时代码执行照样改写；同时去掉了工具时去掉工具的一行在前。目录有码 10、文本模型（即使没有码 10）、没有工具痕迹时原样不动。
// 调用方的对话不被改（换号时下一个账户拿到的仍是客户端原来的对话），对改写后的请求再调用一次不再改写
func TestPrepareImageToolsHistory(t *testing.T) {
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object","properties":{"m":{"type":"string"}}}`)}
	image := func(caps ...string) modelEntry { return modelEntry{model: imageToolsTestModel(caps...)} }
	text := modelEntry{model: Model{ID: "golden-text", Capabilities: map[string]bool{"chat_model": true, "google_search": true}}}
	converted, count := InteractionToolHistoryAsText(imageToolHistoryContents())
	if count != 4 || !reflect.DeepEqual(converted, imageToolHistoryText()) {
		t.Fatalf("前提：InteractionToolHistoryAsText 改写 %d 个 part：%+v", count, converted)
	}
	toolsNote := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）"
	none := Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}}
	for _, test := range []struct {
		name      string
		tools     Tools
		entry     modelEntry
		convert   bool
		notes     []string
		wantTools Tools
	}{
		{"没有码 10、不带工具", Tools{}, image(), true, []string{imageToolHistoryNote4}, Tools{}},
		{"有码 9 也照样改写代码执行", Tools{}, image("code_execution", "google_search"), true, []string{imageToolHistoryNote4}, Tools{}},
		{"tool_choice none：工具不动，历史照样改写", none, image(), true, []string{imageToolHistoryNote4}, none},
		{"同时去掉工具：去掉工具的一行在前", Tools{Functions: []FunctionDeclaration{save}}, image(), true, []string{toolsNote, imageToolHistoryNote4},
			Tools{Dropped: true}},
		{"有码 10", Tools{Functions: []FunctionDeclaration{save}}, image("function_declarations"), false, nil,
			Tools{Functions: []FunctionDeclaration{save}}},
		{"文本模型（没有码 10）", Tools{GoogleSearch: &GoogleSearchOptions{}}, text, false, nil, Tools{GoogleSearch: &GoogleSearchOptions{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := imageToolHistoryContents()
			snapshot, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			request := GenerateRequest{Model: test.entry.model.ID, Contents: original, Tools: test.tools}
			notes, err := prepareImageTools(&request, test.entry, false)
			if err != nil || !slices.Equal(notes, test.notes) {
				t.Fatalf("说明 %q、错误 %v，期望 %q", notes, err, test.notes)
			}
			if after, _ := json.Marshal(original); string(after) != string(snapshot) {
				t.Fatalf("调用方的对话被改了：\n%s\n原来 %s", after, snapshot)
			}
			if !reflect.DeepEqual(request.Tools, test.wantTools) {
				t.Fatalf("工具 = %+v，期望 %+v", request.Tools, test.wantTools)
			}
			if !test.convert {
				if len(request.Contents) != len(original) || &request.Contents[0] != &original[0] {
					t.Fatalf("对话应原样不动：%+v", request.Contents)
				}
				return
			}
			if !reflect.DeepEqual(request.Contents, imageToolHistoryText()) {
				t.Fatalf("改写后的对话 = %+v", request.Contents)
			}
			again := request
			if notes, err := prepareImageTools(&again, test.entry, false); err != nil || len(slices.DeleteFunc(notes, func(note string) bool {
				return note == toolsNote
			})) != 0 || !reflect.DeepEqual(again.Contents, request.Contents) {
				t.Fatalf("再调用一次不应再改写：说明 %q、错误 %v", notes, err)
			}
		})
	}

	// 没有要改写的 part：纯文字对话，以及只带文字的 tool 消息（不单独改角色、不合并），对话原样不动、没有说明
	for name, contents := range map[string][]Content{
		"纯文字对话": {{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好的"}}},
			{Role: RoleUser, Parts: []Part{{Text: "再画一只"}}}},
		"只带文字的 tool 消息": {{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}, {Role: RoleTool, Parts: []Part{{Text: "saved"}}},
			{Role: RoleUser, Parts: []Part{{Text: "再画一只"}}}},
	} {
		request := GenerateRequest{Model: nb3TestID, Contents: contents}
		notes, err := prepareImageTools(&request, image(), false)
		if err != nil || notes != nil || len(request.Contents) != len(contents) || &request.Contents[0] != &contents[0] || request.Contents[1].Role != contents[1].Role {
			t.Fatalf("%s：说明 %q、错误 %v、对话 %+v，期望原样不动", name, notes, err, request.Contents)
		}
	}
}

// TestGenerateImageToolHistory 经 Client.Generate（U5 的发送路径）：NB3 行（没有码 10）的历史带函数调用、结果与代码执行时，Playground 与 Build
// 的请求体都与客户端直接写成同样文字时逐字节相同，说明一行；目录列出码 10 的图片模型与文本模型照旧原样发送函数调用与结果，没有说明
func TestGenerateImageToolHistory(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3TextRow(),
		nb3Row("nb3-tools", []int{10, 12, 21, 47, 49, 102}, func(row []any) { row[75], row[76], row[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 2 }))
	for _, build := range []bool{false, true} {
		channel := map[bool]string{false: "Playground", true: "Build"}[build]
		want, _, err := runImageToolsGenerate(t, catalog, regenRequest(nb3TestID, imageToolHistoryText()...), build)
		if err != nil || len(want) != 1 {
			t.Fatalf("%s 文字写法：%v %v", channel, want, err)
		}
		bodies, notes, err := runImageToolsGenerate(t, catalog, regenRequest(nb3TestID, imageToolHistoryContents()...), build)
		if err != nil || len(bodies) != 1 || bodies[0] != want[0] {
			t.Fatalf("%s：错误 %v；请求体 %q，期望与客户端写成文字时相同 %s", channel, err, bodies, want[0])
		}
		if !slices.Equal(notes, []string{imageToolHistoryNote4}) {
			t.Fatalf("%s：说明 = %q", channel, notes)
		}
	}
	for _, model := range []string{"nb3-tools", "golden-text"} {
		bodies, notes, err := runImageToolsGenerate(t, catalog, regenRequest(model, imageToolHistoryContents()...), false)
		if err != nil || len(bodies) != 1 || len(notes) != 0 || strings.Contains(bodies[0], "Tool call") ||
			!strings.Contains(bodies[0], `["save_memory",`) || !strings.Contains(bodies[0], `"sig-1"`) {
			t.Fatalf("%s：错误 %v、说明 %q、请求体 %q，期望照旧原样发送函数调用（带思考签名）与结果", model, err, notes, bodies)
		}
	}
}

// NB3 图片任务不带工具（C3）：放大（upscale）与分层 SVG（svg_layering）任务真的发送时（Playground 通道、所选账户的目录行属于 NB3 范围）
// 整组工具不发，不看目录

// imageTaskToolsNote 为任务整组不带工具时的说明原文（list 为不带能力码的清单）
func imageTaskToolsNote(task, list string) string {
	return "图片任务 " + task + " 不带工具（与官方说明一致），已忽略、不发给上游：" + list
}

// TestPrepareImageToolsTask 任务真的发送（U6）：NB3 范围的账户 + upscale 或 svg_layering + Playground 时，目录列出的工具也全去，只写任务的一行
// （不写按目录去掉的一行），系统指令里的工具要求与核对契约一并撤回，任务本身不动；历史里的工具痕迹照旧按码 10 另记一行，写在后面。Build 通道、
// 账户不在 NB3 范围、没有任务、不认识的任务名时工具照常按目录处理；tool_choice none 时不动。调用方的工具与图片设置不变。地图与代码执行
// 同时使用的写法冲突不论任务发不发送都按参数错误返回
func TestPrepareImageToolsTask(t *testing.T) {
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object","properties":{"m":{"type":"string"}}}`)}
	listed := []string{"function_declarations", "google_search", "code_execution"}
	nb3 := func(caps ...string) modelEntry {
		return modelEntry{model: imageToolsTestModel(caps...), defaults: GenerationDefaults{ImageV3: true}}
	}
	old := func(caps ...string) modelEntry { return modelEntry{model: imageToolsTestModel(caps...)} }
	full := Tools{Functions: []FunctionDeclaration{save}, GoogleSearch: &GoogleSearchOptions{ContextSize: "high"}, Google: []string{"google_search", "code_execution"},
		ToolConfig: ToolConfig{Mode: "required"}}
	search := Tools{Google: []string{"google_search"}}
	byCatalog := "模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：google_search（能力码 12）"
	for _, test := range []struct {
		name      string
		task      string
		tools     Tools
		history   bool
		entry     modelEntry
		build     bool
		notes     []string
		wantTools Tools
		// keepSystem 为系统提示应保留工具要求（工具照发）
		keepSystem bool
	}{
		{name: "upscale：目录列出的函数、搜索、代码执行全去", task: "upscale", tools: full, entry: nb3(listed...),
			notes: []string{imageTaskToolsNote("upscale", "1 个函数声明、google_search、code_execution；tool_choice required 一并忽略")}, wantTools: Tools{Dropped: true}},
		{name: "svg_layering：目录没列出的也只写任务的一行", task: "svg_layering", tools: search, entry: nb3(),
			notes: []string{imageTaskToolsNote("svg_layering", "google_search")}, wantTools: Tools{Dropped: true}},
		{name: "任务 + 历史（没有码 10）：任务的一行在前", task: "upscale", tools: search, history: true, entry: nb3("google_search"),
			notes: []string{imageTaskToolsNote("upscale", "google_search"), imageToolHistoryNote4}, wantTools: Tools{Dropped: true}},
		{name: "Build 通道：工具照发", task: "upscale", tools: full, entry: nb3(listed...), build: true, wantTools: full, keepSystem: true},
		{name: "Build 通道：照旧按目录去掉", task: "upscale", tools: search, entry: nb3(), build: true, notes: []string{byCatalog},
			wantTools: Tools{Dropped: true}},
		{name: "账户不在 NB3 范围：工具照发", task: "svg_layering", tools: full, entry: old(listed...), wantTools: full, keepSystem: true},
		{name: "账户不在 NB3 范围：照旧按目录去掉", task: "upscale", tools: search, entry: old(), notes: []string{byCatalog}, wantTools: Tools{Dropped: true}},
		{name: "没有任务：工具照发", tools: full, entry: nb3(listed...), wantTools: full, keepSystem: true},
		{name: "不认识的任务名：工具照发", task: "TASK_UNSPECIFIED", tools: full, entry: nb3(listed...), wantTools: full, keepSystem: true},
		{name: "tool_choice none：不动", task: "upscale", tools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}},
			entry: nb3(), wantTools: Tools{Functions: []FunctionDeclaration{save}, ToolConfig: ToolConfig{Mode: "none"}}, keepSystem: true},
		{name: "任务、不带工具：没有说明", task: "upscale", entry: nb3(listed...)},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := &ImageConfig{AspectRatio: "1:1", Task: test.task}
			request := GenerateRequest{Model: nb3TestID, System: "你是画师", Tools: test.tools, Config: GenerationConfig{ImageConfig: config}}
			if test.history {
				request.Contents = imageToolHistoryContents()
			}
			request, _, err := prepareToolRequest(request)
			if err != nil {
				t.Fatal(err)
			}
			toolSystem := request.System
			before := cloneTestTools(test.tools)
			notes, err := prepareImageTools(&request, test.entry, test.build)
			if err != nil || !slices.Equal(notes, test.notes) {
				t.Fatalf("说明 %q、错误 %v，期望 %q", notes, err, test.notes)
			}
			if !reflect.DeepEqual(test.tools, before) || *config != (ImageConfig{AspectRatio: "1:1", Task: test.task}) || request.Config.ImageConfig != config {
				t.Fatalf("调用方的工具或图片设置被改了：%+v、%+v", test.tools, *config)
			}
			if !reflect.DeepEqual(request.Tools, test.wantTools) {
				t.Fatalf("工具 = %+v，期望 %+v", request.Tools, test.wantTools)
			}
			if test.keepSystem {
				if request.System != toolSystem {
					t.Fatalf("工具照发时系统提示应不变：%q，原先 %q", request.System, toolSystem)
				}
				return
			}
			if request.System != "你是画师" || request.toolContract != nil || request.toolHints != "" {
				t.Fatalf("系统提示 %q、契约 %v，期望恢复客户端原文、没有契约", request.System, request.toolContract)
			}
		})
	}

	// 地图与代码执行的写法冲突：任务真的发送、不发送（Build 通道、账户不在 NB3 范围、没有任务）都在去掉之前按参数错误返回，不写说明；
	// 号池里同一请求不会按选中的账户与通道时而 400、时而照常发送
	for _, test := range []struct {
		name  string
		task  string
		entry modelEntry
		build bool
	}{
		{"任务真的发送", "upscale", nb3("google_maps", "code_execution"), false}, {"任务真的发送、目录都没列", "svg_layering", nb3(), false},
		{"Build 通道", "upscale", nb3(), true}, {"账户不在 NB3 范围", "upscale", old(), false}, {"没有任务", "", nb3(), false},
	} {
		request := GenerateRequest{Model: nb3TestID, Tools: Tools{Google: []string{"google_maps", "code_execution"}},
			Config: GenerationConfig{ImageConfig: &ImageConfig{Task: test.task}}}
		notes, err := prepareImageTools(&request, test.entry, test.build)
		if err == nil || err.Error() != "google_maps 不能与 code_execution 或 url_context 同时使用" || notes != nil {
			t.Errorf("%s：说明 %q、错误 %v，期望写法冲突", test.name, notes, err)
		}
	}
}

// TestGenerateImageToolsTask 经 Client.Generate（U6 的发送路径）：NB3 行（列出码 10、12）带函数与搜索、任务为 upscale 时，Playground 请求体与同一任务
// 不带工具时逐字节相同（field 27 照旧带任务），只写任务的一行；Build 通道不发任务、工具照发；地图与代码执行同时使用时两个通道都是参数错误、不发送；
// 账户的目录行不在 NB3 范围时不发任务、工具照发
func TestGenerateImageToolsTask(t *testing.T) {
	catalog := nb3Catalog(t,
		nb3Row("nb3-tools", []int{10, 12, 21, 47, 49, 102}, func(row []any) { row[75], row[76], row[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 2 }),
		nb3OldImageRow("old-tools", func(row []any) { row[64] = []int{10, 12, 21, 47, 49} }))
	if !catalog.entries["nb3-tools"].defaults.ImageV3 || catalog.entries["old-tools"].defaults.ImageV3 ||
		!catalog.entries["old-tools"].model.Capabilities["function_declarations"] {
		t.Fatalf("前提：nb3-tools 属于 NB3 范围、old-tools 不属于且列出码 10")
	}
	save := FunctionDeclaration{Name: "save_memory", Parameters: json.RawMessage(`{"type":"object","properties":{"m":{"type":"string"}}}`)}
	request := func(model string, tools Tools) GenerateRequest {
		request := regenRequest(model, Content{Role: RoleUser, Parts: []Part{{InlineData: &Blob{MIME: "image/png", Data: []byte("image")}}}})
		request.Config.ImageConfig = &ImageConfig{Task: "upscale"}
		request.Tools = tools
		prepared, _, err := prepareToolRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return prepared
	}
	tools := Tools{Functions: []FunctionDeclaration{save}, Google: []string{"google_search"}}
	note := imageTaskToolsNote("upscale", "1 个函数声明、google_search")

	plain, _, err := runImageToolsGenerate(t, catalog, request("nb3-tools", Tools{}), false)
	if err != nil || len(plain) != 1 || !strings.Contains(plain[0], `[null,"2K",null,1]`) {
		t.Fatalf("前提：不带工具时 field 27 带任务：%v %q", err, plain)
	}
	bodies, notes, err := runImageToolsGenerate(t, catalog, request("nb3-tools", tools), false)
	if err != nil || len(bodies) != 1 || bodies[0] != plain[0] {
		t.Fatalf("Playground：错误 %v；请求体 %q，期望与同一任务不带工具时相同 %s", err, bodies, plain[0])
	}
	if !slices.Equal(notes, []string{note}) {
		t.Fatalf("Playground：说明 = %q", notes)
	}

	// 地图与代码执行：任务发不发送（Playground、Build）都是同一个参数错误，不发送、不写说明
	for _, build := range []bool{false, true} {
		bodies, notes, err = runImageToolsGenerate(t, catalog, request("nb3-tools", Tools{Google: []string{"google_maps", "code_execution"}}), build)
		if !errors.Is(err, ErrInvalidArgument) || !strings.HasSuffix(err.Error(), ": google_maps 不能与 code_execution 或 url_context 同时使用") ||
			len(bodies) != 0 || len(notes) != 0 {
			t.Fatalf("地图与代码执行（Build=%v）：错误 %v；请求体 %q；说明 %q，期望写法冲突的参数错误", build, err, bodies, notes)
		}
	}

	bodies, notes, err = runImageToolsGenerate(t, catalog, request("nb3-tools", tools), true)
	if err != nil || len(bodies) != 1 || !strings.Contains(bodies[0], "save_memory") || !strings.Contains(bodies[0], "googleSearch") ||
		strings.Contains(bodies[0], "upscale") {
		t.Fatalf("Build：错误 %v；请求体 %q，期望工具照发", err, bodies)
	}
	if !slices.Equal(notes, []string{imageOptionsBuildNote}) {
		t.Fatalf("Build：说明 = %q，期望只有 Build 不带任务的一行", notes)
	}

	bodies, notes, err = runImageToolsGenerate(t, catalog, request("old-tools", tools), false)
	if err != nil || len(bodies) != 1 || !strings.Contains(bodies[0], `"save_memory"`) {
		t.Fatalf("不在 NB3 范围：错误 %v；请求体 %q，期望工具照发", err, bodies)
	}
	if !slices.Equal(notes, []string{imageOptionOutOfScopeNote("task")}) {
		t.Fatalf("不在 NB3 范围：说明 = %q，期望只有不发任务的一行", notes)
	}
}

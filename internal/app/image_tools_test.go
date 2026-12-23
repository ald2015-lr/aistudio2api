package app

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 图片模型按所选账户的目录行去掉接不了的工具（aistudio/image_tools.go）在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游。
// 原先 NB3 等图片模型带了目录没列出的工具（new-api、Cherry Studio 自动附带的 save_memory 等函数、联网搜索、代码执行）时本地 400、
// 上游 0 次；现在去掉这些工具照常出图，请求日志记一行

// imageToolsOldImage 为不在 NB3 范围的旧图片模型（能力码 21、47、49）
const imageToolsOldImage = imageV3GoldenImage

// imageToolsNotePrefix 为说明的开头（按模型 ID 拼）
func imageToolsNotePrefix(model string) string {
	return "模型目录没有给图片模型 " + model + " 列出这些工具，已忽略、不发给上游："
}

// imageToolsRows 返回 NB3（{21,47,49,102}）、旧图片模型（{21,47,49}）与文本模型 T 的目录行
func imageToolsRows() [][]any {
	old := imageV3GoldenRow(imageToolsOldImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	return [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil), old, nb3AppTextRow(nil)}
}

// imageToolsNotes 返回请求日志里本功能的说明（按写入顺序；含 NB3 图片任务的说明：整组不带工具的一行与 image_task_test.go 核对的几行）
func imageToolsNotes(service *trackedService) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var notes []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && (strings.HasPrefix(entry.Message, "模型目录没有给图片模型 ") || strings.HasPrefix(entry.Message, "图片任务 ")) {
			notes = append(notes, entry.Message)
		}
	}
	return notes
}

// imageToolsFunction 为客户端附带的函数参数 Schema
const imageToolsSchema = `{"type":"object","properties":{"m":{"type":"string"}}}`

// imageToolsEntry 为一个入口：body 按模型名与工具相关的额外字段（含开头的逗号，空串为不带工具）拼出请求体；variants 为这个入口的工具写法
type imageToolsEntry struct {
	name, path string
	body       func(model, extra string) string
	variants   map[string]string
}

// imageToolsVariantNotes 为各写法在 NB3 与旧图片模型（都没有码 9、10、12、13）上的说明清单部分
var imageToolsVariantNotes = map[string]string{
	"函数":          "1 个函数声明（能力码 10）",
	"函数+required": "1 个函数声明（能力码 10）；tool_choice required 一并忽略",
	"指定函数":        "1 个函数声明（能力码 10）；tool_choice 指定的函数 save_memory 一并忽略",
	"搜索":          "google_search（能力码 12）",
	"代码执行+读网页":    "code_execution（能力码 9）、url_context（能力码 13）",
}

func imageToolsEntries() []imageToolsEntry {
	chatFn := `{"type":"function","function":{"name":"save_memory","description":"save","parameters":` + imageToolsSchema + `}}`
	responsesFn := `{"type":"function","name":"save_memory","parameters":` + imageToolsSchema + `}`
	anthropicFn := `{"name":"save_memory","input_schema":` + imageToolsSchema + `}`
	geminiFn := `{"functionDeclarations":[{"name":"save_memory","parameters":` + imageToolsSchema + `}]}`
	gemini := func(_, extra string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]` + extra + `}`
	}
	geminiVariants := map[string]string{
		"函数":          `,"tools":[` + geminiFn + `]`,
		"函数+required": `,"tools":[` + geminiFn + `],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}`,
		"指定函数":        `,"tools":[` + geminiFn + `],"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["save_memory"]}}`,
		"搜索":          `,"tools":[{"googleSearch":{}}]`,
		"代码执行+读网页":    `,"tools":[{"codeExecution":{}},{"urlContext":{}}]`,
	}
	return []imageToolsEntry{
		{
			name: "chat", path: "/v1/chat/completions",
			body: func(model, extra string) string {
				return `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`
			},
			variants: map[string]string{
				"函数":          `,"tools":[` + chatFn + `]`,
				"函数+required": `,"tools":[` + chatFn + `],"tool_choice":"required"`,
				"指定函数":        `,"tools":[` + chatFn + `],"tool_choice":{"type":"function","function":{"name":"save_memory"}}`,
				// web_search_options 同时写 GoogleSearch 与 google_search，清单只列一次
				"搜索":       `,"web_search_options":{"search_context_size":"high"}`,
				"代码执行+读网页": `,"tools":[{"type":"code_interpreter"},{"type":"url_context"}]`,
			},
		},
		{
			name: "responses", path: "/v1/responses",
			body: func(model, extra string) string {
				return `{"model":"` + model + `","input":"画一只猫"` + extra + `}`
			},
			variants: map[string]string{
				"函数":          `,"tools":[` + responsesFn + `]`,
				"函数+required": `,"tools":[` + responsesFn + `],"tool_choice":"required"`,
				"指定函数":        `,"tools":[` + responsesFn + `],"tool_choice":{"type":"function","name":"save_memory"}`,
				"搜索":          `,"tools":[{"type":"web_search"}]`,
				"代码执行+读网页":    `,"tools":[{"type":"code_interpreter","container":{"type":"auto"}},{"type":"url_context"}]`,
			},
		},
		{
			name: "anthropic", path: "/v1/messages",
			body: func(model, extra string) string {
				return `{"model":"` + model + `","max_tokens":1024,"messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`
			},
			variants: map[string]string{
				"函数":          `,"tools":[` + anthropicFn + `]`,
				"函数+required": `,"tools":[` + anthropicFn + `],"tool_choice":{"type":"any"}`,
				"指定函数":        `,"tools":[` + anthropicFn + `],"tool_choice":{"type":"tool","name":"save_memory"}`,
				"搜索":          `,"tools":[{"type":"web_search_20250305","name":"web_search"}]`,
				"代码执行+读网页": `,"tools":[{"type":"code_execution_20250522","name":"code_execution"},` +
					`{"type":"web_fetch_20250910","name":"web_fetch"}]`,
			},
		},
		{name: "gemini", path: "/v1beta/models/{model}:generateContent", body: gemini, variants: geminiVariants},
		{name: "gemini-stream", path: "/v1beta/models/{model}:streamGenerateContent?alt=sse", body: gemini, variants: geminiVariants},
		{
			// Interactions 的 tool_choice 只接受 auto、none，没有 required 与指定函数
			name: "interactions", path: "/v1beta/interactions",
			body: func(model, extra string) string {
				return `{"model":"` + model + `","input":"画一只猫"` + extra + `}`
			},
			variants: map[string]string{
				"函数":       `,"tools":[` + responsesFn + `]`,
				"搜索":       `,"tools":[{"type":"google_search"}]`,
				"代码执行+读网页": `,"tools":[{"type":"code_execution"},{"type":"url_context"}]`,
			},
		},
	}
}

// imageToolsPost 用 rows 作目录起一个服务，发一次请求；返回状态、上游请求体（随机后缀归一）、访问日志错误列与服务
func imageToolsPost(t *testing.T, rows [][]any, path, body string, setup func(*trackedService)) (int, []string, string, *trackedService) {
	t.Helper()
	service, upstream := nb3AppService(t, rows, autoGoldenStream(autoGoldenText, autoGoldenStop))
	if setup != nil {
		setup(service)
	}
	recorder, entries := nb3AppPost(t, service, path, body)
	errText := ""
	if len(entries) > 0 {
		errText = entries[len(entries)-1].Error
	}
	sent := upstream.sent()
	for index := range sent {
		sent[index] = autoGoldenNoncePattern.ReplaceAllString(sent[index], "<nonce>")
	}
	return recorder.Code, sent, errText, service
}

// TestImageToolsApp NB3 与旧图片模型 × Chat、Responses、Anthropic、Gemini 非流式与流式、Interactions × 函数、函数 + required、指定函数、
// 联网搜索、代码执行 + 读网页（A1，含 HTTP 层的原始复现：原先全部本地 400、上游 0 次）：200，上游 1 次，请求体与同入口不带工具时逐字节相同，
// 请求日志只有一行说明且原文精确，访问日志错误列为空
func TestImageToolsApp(t *testing.T) {
	rows := imageToolsRows()
	for _, entry := range imageToolsEntries() {
		for _, model := range []string{nb3AppID, imageToolsOldImage} {
			path := strings.ReplaceAll(entry.path, "{model}", model)
			status, plain, errText, _ := imageToolsPost(t, rows, path, entry.body(model, ""), nil)
			if status != http.StatusOK || len(plain) != 1 || errText != "" {
				t.Fatalf("%s %s 不带工具：状态 %d，上游 %d 次，错误列 %q", entry.name, model, status, len(plain), errText)
			}
			for _, variant := range []string{"函数", "函数+required", "指定函数", "搜索", "代码执行+读网页"} {
				extra, ok := entry.variants[variant]
				if !ok {
					continue
				}
				t.Run(entry.name+"/"+model+"/"+variant, func(t *testing.T) {
					status, sent, errText, service := imageToolsPost(t, rows, path, entry.body(model, extra), nil)
					if status != http.StatusOK || len(sent) != 1 || errText != "" {
						t.Fatalf("状态 %d，上游 %d 次，错误列 %q，期望 200、上游 1 次、错误列为空", status, len(sent), errText)
					}
					if sent[0] != plain[0] {
						t.Fatalf("请求体与不带工具时不同：\n带工具   %s\n不带工具 %s", sent[0], plain[0])
					}
					want := imageToolsNotePrefix(model) + imageToolsVariantNotes[variant]
					if notes := imageToolsNotes(service); !slices.Equal(notes, []string{want}) {
						t.Fatalf("说明 = %q\n期望一行 %q", notes, want)
					}
				})
			}
		}
	}
}

// TestImageToolsCatalogListed 目录给图片模型列出码 9、10、12、13（A2）：工具照发、没有说明
func TestImageToolsCatalogListed(t *testing.T) {
	const model = "golden-banana-tools"
	listed := imageV3GoldenRow(model, []int{9, 10, 12, 13, 21, 47, 49}, 32768)
	listed[75], listed[76] = []int{1, 3}, []int{1, 2, 3, 4}
	rows := [][]any{listed}
	for _, entry := range imageToolsEntries() {
		if entry.name != "chat" && entry.name != "gemini" && entry.name != "anthropic" {
			continue
		}
		path := strings.ReplaceAll(entry.path, "{model}", model)
		_, plain, _, _ := imageToolsPost(t, rows, path, entry.body(model, ""), nil)
		for _, variant := range []string{"函数", "搜索", "代码执行+读网页"} {
			status, sent, errText, service := imageToolsPost(t, rows, path, entry.body(model, entry.variants[variant]), nil)
			if status != http.StatusOK || len(sent) != 1 || errText != "" || len(plain) != 1 || sent[0] == plain[0] {
				t.Fatalf("%s %s：状态 %d，上游 %d 次，错误列 %q，期望工具照发", entry.name, variant, status, len(sent), errText)
			}
			if variant == "函数" && !strings.Contains(sent[0], `"save_memory"`) {
				t.Fatalf("%s：函数应照发：%s", entry.name, sent[0])
			}
			if notes := imageToolsNotes(service); len(notes) != 0 {
				t.Fatalf("%s %s：不应有说明：%q", entry.name, variant, notes)
			}
		}
	}
}

// TestImageToolsChoiceEdges tool_choice 的边界（A3、A4）：none + 函数与原先相同（不发工具，根 field 7 为 null），没有说明；
// required 而没有工具照旧在选号前 400、上游 0 次
func TestImageToolsChoiceEdges(t *testing.T) {
	rows := imageToolsRows()
	fn := `{"type":"function","function":{"name":"save_memory","parameters":` + imageToolsSchema + `}}`
	chat := func(extra string) string {
		return `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`
	}
	status, sent, errText, service := imageToolsPost(t, rows, "/v1/chat/completions", chat(`,"tools":[`+fn+`],"tool_choice":"none"`), nil)
	if status != http.StatusOK || len(sent) != 1 || errText != "" || strings.Contains(sent[0], "save_memory") {
		t.Fatalf("none：状态 %d，上游 %d 次，错误列 %q", status, len(sent), errText)
	}
	if root, _ := nb3AppConfig(t, sent[0]); len(root) < 7 || root[6] != nil {
		t.Fatalf("none 与原先相同，根 field 7 为 null：%s", sent[0])
	}
	if notes := imageToolsNotes(service); len(notes) != 0 {
		t.Fatalf("none 不应有说明：%q", notes)
	}
	status, sent, _, service = imageToolsPost(t, rows, "/v1/chat/completions", chat(`,"tool_choice":"required"`), nil)
	if status != http.StatusBadRequest || len(sent) != 0 || len(imageToolsNotes(service)) != 0 {
		t.Fatalf("required 没有工具：状态 %d，上游 %d 次，期望照旧 400、不发送", status, len(sent))
	}
}

// TestImageToolsMapsConflict 与目录无关的写法冲突（A4'）：NB3 的 Google Maps 与 Code Execution、URL Context 同时使用时，目录行两边都列、
// 只列地图、都不列（现实的 NB3 行）都是同一个 400：上游 0 次、错误列为冲突、不写说明。原先目录缺一边时那一边被去掉、冲突看不到，
// 号池里同一请求按选中的账户时而 400、时而照常发送；还会先写一行“照常发送：google_maps”再本地 400
func TestImageToolsMapsConflict(t *testing.T) {
	const conflict = "google_maps 不能与 code_execution 或 url_context 同时使用"
	chat := `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"}],"tools":[{"type":"google_maps"},{"type":"code_interpreter"}]}`
	gemini := `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"tools":[{"googleMaps":{}},{"urlContext":{}},{"codeExecution":{}}]}`
	for _, codes := range [][]int{{9, 13, 21, 47, 49, 58, 102}, {21, 47, 49, 58, 102}, {21, 47, 49, 102}} {
		rows := [][]any{nb3AppRow(codes, nil)}
		for path, body := range map[string]string{"/v1/chat/completions": chat, "/v1beta/models/" + nb3AppID + ":generateContent": gemini} {
			status, sent, errText, service := imageToolsPost(t, rows, path, body, nil)
			if status != http.StatusBadRequest || len(sent) != 0 || !strings.Contains(errText, conflict) {
				t.Fatalf("目录 %v %s：状态 %d，上游 %d 次，错误列 %q，期望冲突的 400、不发送", codes, path, status, len(sent), errText)
			}
			if notes := imageToolsNotes(service); len(notes) != 0 {
				t.Fatalf("目录 %v %s：本地 400 不应写说明：%q", codes, path, notes)
			}
		}
	}
}

// TestImageToolsTextModelUnchanged 文本模型照旧（A8）：目录没有码 10 的文本模型带函数，照旧 400 参数错误、上游 0 次、没有说明
func TestImageToolsTextModelUnchanged(t *testing.T) {
	rows := [][]any{nb3AppTextRow(func(row []any) { row[64] = []int{1, 9, 12, 13} })}
	body := `{"model":"` + imageV3GoldenText + `","messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"save_memory","parameters":` + imageToolsSchema + `}}]}`
	status, sent, errText, service := imageToolsPost(t, rows, "/v1/chat/completions", body, nil)
	if status != http.StatusBadRequest || len(sent) != 0 || !strings.Contains(errText, "不支持 function declarations") {
		t.Fatalf("状态 %d，上游 %d 次，错误列 %q，期望照旧 400、不发送", status, len(sent), errText)
	}
	if notes := imageToolsNotes(service); len(notes) != 0 {
		t.Fatalf("文本模型不应有说明：%q", notes)
	}
}

// TestImageToolsOnlineSuffix 图片模型名带 -online（A5）：合并目录有码 12 时照发搜索、没有说明；没有码 12 时照旧写 -online 已忽略，
// 不写本功能的说明（账户目录与合并目录不一致的情形见 aistudio 的 TestGenerateImageToolsPerAccount）
func TestImageToolsOnlineSuffix(t *testing.T) {
	chat := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}]}`
	}
	withSearch := [][]any{nb3AppRow([]int{12, 21, 47, 49, 102}, nil)}
	_, plain, _, _ := imageToolsPost(t, withSearch, "/v1/chat/completions", chat(nb3AppID), nil)
	status, sent, errText, service := imageToolsPost(t, withSearch, "/v1/chat/completions", chat(nb3AppID+"-online"), nil)
	if status != http.StatusOK || len(sent) != 1 || errText != "" || len(plain) != 1 || sent[0] == plain[0] {
		t.Fatalf("目录有码 12：状态 %d，上游 %d 次，错误列 %q，期望照发搜索", status, len(sent), errText)
	}
	if notes := imageToolsNotes(service); len(notes) != 0 {
		t.Fatalf("目录有码 12 时不应有说明：%q", notes)
	}
	status, sent, errText, service = imageToolsPost(t, imageToolsRows(), "/v1/chat/completions", chat(nb3AppID+"-online"), nil)
	if status != http.StatusOK || len(sent) != 1 || errText != "" {
		t.Fatalf("目录没有码 12：状态 %d，上游 %d 次，错误列 %q", status, len(sent), errText)
	}
	if !progressLogged(service, "模型目录没有给 "+nb3AppID+" 列出联网能力（能力码 12），-online 已忽略") || len(imageToolsNotes(service)) != 0 {
		t.Fatalf("目录没有码 12 时照旧写 -online 已忽略、不写本功能的说明：%q", imageToolsNotes(service))
	}
}

// TestImageToolsAutoToolsSilent 自动打开内置工具 off、fallback、early × 函数 + required × 提示命中词表（A7）：请求体与不带工具时相同，
// 没有任何自动工具的行与“不是纯文本请求”（去掉工具后仍按“客户端声明过工具”静默）；对照：early 下不带工具的同一请求写“不是纯文本请求”
func TestImageToolsAutoToolsSilent(t *testing.T) {
	rows := imageToolsRows()
	prompt := "网络搜索最新新闻，画一只猫"
	chat := func(extra string) string {
		return `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"` + prompt + `"}]` + extra + `}`
	}
	tools := `,"tools":[{"type":"function","function":{"name":"save_memory","parameters":` + imageToolsSchema + `}}],"tool_choice":"required"`
	_, plain, _, control := imageToolsPost(t, rows, "/v1/chat/completions", chat(""),
		func(service *trackedService) { service.setAutoBuiltinTools(config.AutoBuiltinToolsEarly) })
	if !progressLogged(control, "不是纯文本请求") {
		t.Fatal("对照：early 下不带工具的请求应写“不是纯文本请求”（证明提示命中词表）")
	}
	for _, mode := range []string{config.AutoBuiltinToolsOff, config.AutoBuiltinToolsFallback, config.AutoBuiltinToolsEarly} {
		status, sent, errText, service := imageToolsPost(t, rows, "/v1/chat/completions", chat(tools),
			func(service *trackedService) { service.setAutoBuiltinTools(mode) })
		if status != http.StatusOK || len(sent) != 1 || errText != "" || len(plain) != 1 || sent[0] != plain[0] {
			t.Fatalf("%s：状态 %d，上游 %d 次，错误列 %q，请求体应与不带工具时相同", mode, status, len(sent), errText)
		}
		if progressLogged(service, "自动打开内置工具") || progressLogged(service, "不是纯文本请求") || progressLogged(service, "不提前打开") {
			t.Fatalf("%s：去掉工具后自动工具不应写任何行", mode)
		}
		if len(imageToolsNotes(service)) != 1 {
			t.Fatalf("%s：说明 %q", mode, imageToolsNotes(service))
		}
	}
}

// TestImageToolsCountTokensUnchanged countTokens 不去掉工具（A10）：Gemini countTokens 与 Anthropic count_tokens 带函数时，CountTokens
// 请求体照旧带函数声明、没有说明（计数不产生本地 400，与 Omni 相同不改）；snake_case 的 function_declarations 现在同样映射、照样计数
// （原先悄悄丢掉、不计）。历史里的函数调用与结果同样照原样计数，不改为文本（C2 只改生成请求）
func TestImageToolsCountTokensUnchanged(t *testing.T) {
	for _, test := range []struct{ name, path, body string }{
		{"gemini 历史", "/v1beta/models/" + nb3AppID + ":countTokens", `{"contents":[{"role":"user","parts":[{"text":"记住我喜欢猫"}]},` +
			`{"role":"model","parts":[{"functionCall":{"name":"save_memory","args":{"content":"喜欢猫"}}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"save_memory","response":{"result":"saved"}}}]},` +
			`{"role":"user","parts":[{"text":"画一只猫"}]}]}`},
		{"gemini", "/v1beta/models/" + nb3AppID + ":countTokens", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],` +
			`"tools":[{"functionDeclarations":[{"name":"save_memory","parameters":` + imageToolsSchema + `}]}]}`},
		{"gemini snake_case", "/v1beta/models/" + nb3AppID + ":countTokens", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],` +
			`"tools":[{"function_declarations":[{"name":"save_memory","parameters":` + imageToolsSchema + `}]}]}`},
		{"anthropic", "/v1/messages/count_tokens", `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"}],` +
			`"tools":[{"name":"save_memory","input_schema":` + imageToolsSchema + `}]}`},
	} {
		transport := &imageV3GoldenTransport{catalog: catalogTestRaw(t, imageToolsRows()...)}
		service := imageV3GoldenService(t, &autoToolsGoldenUpstream{}, transport)
		recorder, _ := nb3AppPost(t, service, test.path, test.body)
		counted := false
		for _, call := range transport.sent() {
			if strings.HasPrefix(call, "CountTokens ") {
				counted = true
				if !strings.Contains(call, `"save_memory"`) || strings.Contains(call, "Tool call") {
					t.Fatalf("%s：CountTokens 请求体应照旧带函数声明（历史里的函数调用照原样）：%s", test.name, call)
				}
			}
		}
		if recorder.Code != http.StatusOK || !counted || len(imageToolsNotes(service)) != 0 {
			t.Fatalf("%s：状态 %d，计数=%v，说明 %q：%s", test.name, recorder.Code, counted, imageToolsNotes(service), recorder.Body.String())
		}
	}
}

// imageToolsQuotaUpstream 为改用测试的假上游：发给旧图片模型的生成请求一律返回 429 额度用完，其余返回一段正文；记下每次的请求体
type imageToolsQuotaUpstream struct {
	mu     sync.Mutex
	bodies []string
}

func (upstream *imageToolsQuotaUpstream) protected() aistudio.ProtectedTransport {
	return aistudio.ProtectedTransportFunc(func(ctx context.Context, _ aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
		if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
			lease.RecordGenerationSent()
		}
		upstream.mu.Lock()
		upstream.bodies = append(upstream.bodies, string(rpc.Body))
		upstream.mu.Unlock()
		status, body := http.StatusOK, autoGoldenStream(autoGoldenText, autoGoldenStop)
		if strings.Contains(string(rpc.Body), `"models/`+imageToolsOldImage+`"`) {
			status, body = http.StatusTooManyRequests, `[8,"Resource has been exhausted (e.g. check quota)."]`
		}
		return &aistudio.RPCResponse{
			StatusCode: status, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}},
			Body: io.NopCloser(strings.NewReader(body)),
		}, nil
	})
}

// TestImageToolsModelFallbackKeepsTools 旧图片模型带函数、额度用完、MODEL_FALLBACKS 配了文本目标（A9）：发给图片模型的请求不带函数
// （每个账户各记一行说明），改用后发给文本模型的请求照旧带客户端的函数（去工具只改单次尝试的副本，改用目标按自己的目录校验）
func TestImageToolsModelFallbackKeepsTools(t *testing.T) {
	upstream := &imageToolsQuotaUpstream{}
	service := imageV3GoldenService(t, upstream, &imageV3GoldenTransport{catalog: catalogTestRaw(t, imageToolsRows()...)})
	service.quotaJitter = func() time.Duration { return 0 }
	service.setModelFallbacks(imageToolsOldImage+"="+imageV3GoldenText, config.ModelFallbackScopeAll)
	recorder, entries := nb3AppPost(t, service, "/v1/chat/completions", `{"model":"`+imageToolsOldImage+`","messages":[{"role":"user","content":"画一只猫"}],`+
		`"tools":[{"type":"function","function":{"name":"save_memory","parameters":`+imageToolsSchema+`}}]}`)
	if recorder.Code != http.StatusOK || len(entries) == 0 || entries[len(entries)-1].Error != "" {
		t.Fatalf("状态 %d，访问日志 %+v：%s", recorder.Code, entries, recorder.Body.String())
	}
	upstream.mu.Lock()
	bodies := append([]string(nil), upstream.bodies...)
	upstream.mu.Unlock()
	source, target := 0, 0
	for _, body := range bodies {
		switch {
		case strings.Contains(body, `"models/`+imageToolsOldImage+`"`):
			source++
			if strings.Contains(body, `"save_memory"`) {
				t.Fatalf("发给图片模型的请求不应带函数：%s", body)
			}
		case strings.Contains(body, `"models/`+imageV3GoldenText+`"`):
			target++
			if !strings.Contains(body, `"save_memory"`) {
				t.Fatalf("改用后发给文本模型的请求应照旧带客户端的函数：%s", body)
			}
		}
	}
	if source == 0 || target != 1 || !progressLogged(service, "按 MODEL_FALLBACKS 改用 "+imageV3GoldenText) {
		t.Fatalf("图片模型 %d 次、文本模型 %d 次，期望先发图片模型、额度用完后改用文本模型一次", source, target)
	}
	if notes := imageToolsNotes(service); len(notes) != source {
		t.Fatalf("每次发给图片模型都应记一行说明：%q（%d 次）", notes, source)
	}
}

// 工具的其他写法（C1b）：Gemini 原生的 snake_case 工具键（SillyTavern 的 Google 源、one-api 的 Gemini 渠道）与 new-api 的伪函数名
// googleSearch、codeExecution、urlContext 映射成对应的工具后，与其他写法一样按目录逐项去掉，请求日志的清单按映射后的工具写

// imageToolsGemini 拼 Gemini 请求体（tools 为工具组数组，extra 为其后的顶层字段，都可为空）
func imageToolsGemini(tools, extra string) string {
	body := `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]`
	if tools != "" {
		body += `,"tools":` + tools
	}
	return body + extra + `}`
}

// imageToolsChatBody 拼 Chat 请求体（tools 为工具数组的内容，可为空）
func imageToolsChatBody(model, tools string) string {
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}]`
	if tools != "" {
		body += `,"tools":[` + tools + `]`
	}
	return body + `}`
}

// imageToolsChatNamed 拼 Chat 请求体：tools 同 imageToolsChatBody，tool_choice 为 choice（JSON）
func imageToolsChatNamed(model, tools, choice string) string {
	return strings.TrimSuffix(imageToolsChatBody(model, tools), "}") + `,"tool_choice":` + choice + `}`
}

// imageToolsChoice 为 tool_choice 指定名为 name 的函数
func imageToolsChoice(name string) string {
	return `{"type":"function","function":{"name":"` + name + `"}}`
}

// imageToolsPseudo 为 new-api 的伪函数（没有参数）
func imageToolsPseudo(name string) string {
	return `{"type":"function","function":{"name":"` + name + `","parameters":{"type":"object","properties":{}}}}`
}

// TestImageToolsOtherForms 图片模型：snake_case 的函数声明与搜索、new-api 的伪函数按目录去掉，清单按映射后的工具写；目录有码 12 时 snake_case
// 的搜索与伪函数 googleSearch 照常发送，请求体与 camelCase googleSearch、Chat web_search 逐字节相同（原先 snake_case 的搜索悄悄丢掉、没有说明；
// snake_case 函数加 ANY 时本地 400；伪函数被当成函数声明）。tool_choice 指定伪函数名时只开启它对应的内置工具、必须调用，目录有码 12 时
// 与 web_search 加 required 逐字节相同
func TestImageToolsOtherForms(t *testing.T) {
	snakeFn := `{"function_declarations":[{"name":"save_memory","parameters":` + imageToolsSchema + `}]}`
	chatFn := `{"type":"function","function":{"name":"save_memory","parameters":` + imageToolsSchema + `}}`
	geminiPaths := []string{"/v1beta/models/" + nb3AppID + ":generateContent", "/v1beta/models/" + nb3AppID + ":streamGenerateContent?alt=sse"}
	chatPath := "/v1/chat/completions"
	type formCase struct{ name, path, body, note string }
	var cases []formCase
	for _, path := range geminiPaths {
		cases = append(cases,
			formCase{"snake 函数", path, imageToolsGemini(`[`+snakeFn+`]`, ""), "1 个函数声明（能力码 10）"},
			formCase{"snake 函数 + ANY 指定函数", path, imageToolsGemini(`[`+snakeFn+`]`,
				`,"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":["save_memory"]}}`),
				"1 个函数声明（能力码 10）；tool_choice 指定的函数 save_memory 一并忽略"},
			formCase{"snake 搜索", path, imageToolsGemini(`[{"google_search":{}}]`, ""), "google_search（能力码 12）"},
			formCase{"snake 搜索（search_types 网页与图片）", path, imageToolsGemini(`[{"google_search":{"search_types":{"web_search":{},"image_search":{}}}}]`, ""),
				"google_search（能力码 12）、image_search（能力码 54）"},
			formCase{"SillyTavern 的 Google 源", path, imageToolsGemini(`[`+snakeFn+`,{"google_search":{}}]`, `,"tool_config":{"function_calling_config":{"mode":"AUTO"}}`),
				"1 个函数声明（能力码 10）、google_search（能力码 12）"},
			formCase{"snake 代码执行与读网页", path, imageToolsGemini(`[{"code_execution":{}},{"url_context":{}}]`, ""), "code_execution（能力码 9）、url_context（能力码 13）"},
		)
	}
	cases = append(cases,
		formCase{"伪函数 googleSearch", chatPath, imageToolsChatBody(nb3AppID, imageToolsPseudo("googleSearch")), "google_search（能力码 12）"},
		formCase{"伪函数 codeExecution、urlContext", chatPath, imageToolsChatBody(nb3AppID, imageToolsPseudo("codeExecution")+","+imageToolsPseudo("urlContext")),
			"code_execution（能力码 9）、url_context（能力码 13）"},
		formCase{"伪函数 googleSearch 与真函数", chatPath, imageToolsChatBody(nb3AppID, chatFn+","+imageToolsPseudo("googleSearch")),
			"1 个函数声明（能力码 10）、google_search（能力码 12）"},
		// tool_choice 指定伪函数名：只开启它对应的内置工具、必须调用（原先按引用了未声明函数在选号前 400）
		formCase{"指定伪函数 googleSearch", chatPath, imageToolsChatNamed(nb3AppID, imageToolsPseudo("googleSearch"), imageToolsChoice("googleSearch")),
			"google_search（能力码 12）；tool_choice required 一并忽略"},
		formCase{"真函数与伪函数、指定 codeExecution", chatPath, imageToolsChatNamed(nb3AppID,
			chatFn+","+imageToolsPseudo("googleSearch")+","+imageToolsPseudo("codeExecution"), imageToolsChoice("codeExecution")),
			"code_execution（能力码 9）；tool_choice required 一并忽略"},
	)
	rows := imageToolsRows()
	plain := map[string]string{}
	for _, path := range append(geminiPaths, chatPath) {
		body := imageToolsGemini("", "")
		if path == chatPath {
			body = imageToolsChatBody(nb3AppID, "")
		}
		status, sent, _, _ := imageToolsPost(t, rows, path, body, nil)
		if status != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s 不带工具：状态 %d，上游 %d 次", path, status, len(sent))
		}
		plain[path] = sent[0]
	}
	for _, test := range cases {
		t.Run(strings.TrimPrefix(test.path, "/v1beta/models/"+nb3AppID)+"/"+test.name, func(t *testing.T) {
			status, sent, errText, service := imageToolsPost(t, rows, test.path, test.body, nil)
			if status != http.StatusOK || len(sent) != 1 || errText != "" {
				t.Fatalf("状态 %d，上游 %d 次，错误列 %q，期望 200、上游 1 次", status, len(sent), errText)
			}
			if sent[0] != plain[test.path] {
				t.Fatalf("请求体与不带工具时不同：\n带工具   %s\n不带工具 %s", sent[0], plain[test.path])
			}
			want := imageToolsNotePrefix(nb3AppID) + test.note
			if notes := imageToolsNotes(service); !slices.Equal(notes, []string{want}) {
				t.Fatalf("说明 = %q\n期望一行 %q", notes, want)
			}
		})
	}

	// 目录有码 12：snake_case 的搜索、伪函数 googleSearch 照常发送，与 camelCase googleSearch、Chat web_search 的请求体逐字节相同
	searchRows := [][]any{nb3AppRow([]int{12, 21, 47, 49, 102}, nil)}
	for _, test := range []struct{ name, path, body, same, note string }{
		{"snake 搜索", geminiPaths[0], imageToolsGemini(`[{"google_search":{}}]`, ""), imageToolsGemini(`[{"googleSearch":{}}]`, ""), ""},
		{"SillyTavern 的 Google 源", geminiPaths[1], imageToolsGemini(`[`+snakeFn+`,{"google_search":{}}]`, ""), imageToolsGemini(`[{"googleSearch":{}}]`, ""),
			"1 个函数声明（能力码 10）；照常发送：google_search"},
		{"伪函数 googleSearch", chatPath, imageToolsChatBody(nb3AppID, imageToolsPseudo("googleSearch")), imageToolsChatBody(nb3AppID, `{"type":"web_search"}`), ""},
		{"伪函数 googleSearch 与真函数", chatPath, imageToolsChatBody(nb3AppID, chatFn+","+imageToolsPseudo("googleSearch")),
			imageToolsChatBody(nb3AppID, `{"type":"web_search"}`), "1 个函数声明（能力码 10）；照常发送：google_search"},
		{"指定伪函数 googleSearch", chatPath, imageToolsChatNamed(nb3AppID, chatFn+","+imageToolsPseudo("googleSearch"), imageToolsChoice("googleSearch")),
			imageToolsChatNamed(nb3AppID, `{"type":"web_search"}`, `"required"`), ""},
	} {
		_, same, _, _ := imageToolsPost(t, searchRows, test.path, test.same, nil)
		status, sent, errText, service := imageToolsPost(t, searchRows, test.path, test.body, nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" || len(same) != 1 || sent[0] != same[0] || !strings.Contains(sent[0], "[[null,null,null,[") {
			t.Fatalf("目录有码 12，%s：状态 %d，上游 %d 次，错误列 %q，请求体应照发搜索：\n%v\n对照 %v", test.name, status, len(sent), errText, sent, same)
		}
		var want []string
		if test.note != "" {
			want = []string{imageToolsNotePrefix(nb3AppID) + test.note}
		}
		if notes := imageToolsNotes(service); !slices.Equal(notes, want) {
			t.Fatalf("目录有码 12，%s：说明 = %q，期望 %q", test.name, notes, want)
		}
	}
}

// TestImageToolsOtherFormsTextModel 文本模型（C1b 的行为变化）：snake_case 的函数声明与搜索、new-api 的伪函数原先悄悄丢掉或当成函数声明，
// 现在与 camelCase、web_search、code_interpreter 写法的请求体逐字节相同（tool_choice 指定伪函数名时与对应写法加 required 相同）；
// 目录没有对应能力时与 camelCase 写法一样本地 400、上游 0 次
func TestImageToolsOtherFormsTextModel(t *testing.T) {
	rows := [][]any{nb3AppTextRow(nil)}
	geminiPath := "/v1beta/models/" + imageV3GoldenText + ":generateContent"
	chatPath := "/v1/chat/completions"
	fnSchema := `[{"name":"save_memory","parameters":` + imageToolsSchema + `}]`
	for _, test := range []struct{ name, path, body, same, marker string }{
		{"snake 函数", geminiPath, imageToolsGemini(`[{"function_declarations":`+fnSchema+`}]`, ""), imageToolsGemini(`[{"functionDeclarations":`+fnSchema+`}]`, ""),
			`"save_memory"`},
		{"snake 函数 + ANY", geminiPath, imageToolsGemini(`[{"function_declarations":`+fnSchema+`}]`, `,"tool_config":{"function_calling_config":{"mode":"ANY"}}`),
			imageToolsGemini(`[{"functionDeclarations":`+fnSchema+`}]`, `,"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}`), `"save_memory"`},
		{"snake 搜索", geminiPath, imageToolsGemini(`[{"google_search":{}}]`, ""), imageToolsGemini(`[{"googleSearch":{}}]`, ""), "[[null,null,null,["},
		{"伪函数 googleSearch", chatPath, imageToolsChatBody(imageV3GoldenText, imageToolsPseudo("googleSearch")),
			imageToolsChatBody(imageV3GoldenText, `{"type":"web_search"}`), "[[null,null,null,["},
		{"伪函数 codeExecution", chatPath, imageToolsChatBody(imageV3GoldenText, imageToolsPseudo("codeExecution")),
			imageToolsChatBody(imageV3GoldenText, `{"type":"code_interpreter"}`), ""},
		// tool_choice 指定伪函数名：与 web_search 加 required 逐字节相同（只开启搜索、必须调用；原先强制调用名为 googleSearch 的函数）
		{"指定伪函数 googleSearch", chatPath, imageToolsChatNamed(imageV3GoldenText, imageToolsPseudo("googleSearch"), imageToolsChoice("googleSearch")),
			imageToolsChatNamed(imageV3GoldenText, `{"type":"web_search"}`, `"required"`), "[[null,null,null,["},
		{"真函数与伪函数、指定 urlContext", chatPath, imageToolsChatNamed(imageV3GoldenText,
			`{"type":"function","function":{"name":"save_memory","parameters":`+imageToolsSchema+`}},`+imageToolsPseudo("codeExecution")+","+
				imageToolsPseudo("urlContext"), imageToolsChoice("urlContext")),
			imageToolsChatNamed(imageV3GoldenText, `{"type":"url_context"}`, `"required"`), ""},
	} {
		plainBody := imageToolsGemini("", "")
		if test.path == chatPath {
			plainBody = imageToolsChatBody(imageV3GoldenText, "")
		}
		_, plainSent, _, _ := imageToolsPost(t, rows, test.path, plainBody, nil)
		_, same, _, _ := imageToolsPost(t, rows, test.path, test.same, nil)
		status, sent, errText, service := imageToolsPost(t, rows, test.path, test.body, nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" || len(same) != 1 || sent[0] != same[0] {
			t.Fatalf("%s：状态 %d，上游 %d 次，错误列 %q，请求体应与对照写法相同：\n%v\n对照 %v", test.name, status, len(sent), errText, sent, same)
		}
		if len(plainSent) != 1 || sent[0] == plainSent[0] || !strings.Contains(sent[0], test.marker) || strings.Contains(sent[0], "googleSearch") ||
			strings.Contains(sent[0], "codeExecution") {
			t.Fatalf("%s：工具应照发（不是函数声明）：%s", test.name, sent[0])
		}
		if notes := imageToolsNotes(service); len(notes) != 0 {
			t.Fatalf("%s：文本模型不应有说明：%q", test.name, notes)
		}
	}
	// 目录没有码 12 的文本模型：snake_case 的搜索与 camelCase 一样本地 400（原先悄悄丢掉、200）
	noSearch := [][]any{nb3AppTextRow(func(row []any) { row[64] = []int{1, 9, 10, 13} })}
	for _, body := range []string{imageToolsGemini(`[{"google_search":{}}]`, ""), imageToolsGemini(`[{"googleSearch":{}}]`, "")} {
		status, sent, errText, _ := imageToolsPost(t, noSearch, geminiPath, body, nil)
		if status != http.StatusBadRequest || len(sent) != 0 || !strings.Contains(errText, "不支持 google_search") {
			t.Fatalf("目录没有码 12：状态 %d，上游 %d 次，错误列 %q，期望 400、不发送：%s", status, len(sent), errText, body)
		}
	}
}

// 对话历史里的工具痕迹（C2）：同一段对话先用文本模型调用过 save_memory 等函数、再切到图片模型时，图片模型的目录行没有函数声明能力（码 10）
// 就把历史里的函数调用、函数结果与代码执行改为文本发送（与 Omni 同一写法），请求日志记一行；原先原样发给没有函数能力的图片模型

// imageToolsHistoryNote 为历史改为文本时的说明（按模型 ID 与改写的 part 数拼）
func imageToolsHistoryNote(model string, count int) string {
	return "模型目录没有给图片模型 " + model + " 列出函数声明能力（能力码 10）：对话历史里的 " + strconv.Itoa(count) + " 个函数调用、函数结果与代码执行已改为文本发送"
}

// 改写后的文字（JSON 字符串里的写法）
const (
	imageToolsCallText   = `Tool call save_memory: {\"content\":\"喜欢猫\"}`
	imageToolsResultText = `Tool result save_memory: {\"result\":\"saved\"}`
)

// imageToolsHistoryCase 为一种入口的带工具痕迹的历史：history 与 text 按模型名拼出请求体（extra 为其后的顶层字段，可为空），text 为客户端把
// 同样的内容直接写成文字；count 为改写的 part 数。noNonce 为最后一条用户消息带着工具结果：旧图片模型的零宽随机后缀在协议层按客户端原样的
// 最后一条消息决定，带工具结果的消息不加（原有规则，不变），所以这一例只有写成文字的请求带随机后缀
type imageToolsHistoryCase struct {
	name, path    string
	history, text func(model, extra string) string
	count         int
	noNonce       bool
}

func imageToolsHistoryCases() []imageToolsHistoryCase {
	chat := func(messages string) func(model, extra string) string {
		return func(model, extra string) string {
			return `{"model":"` + model + `","messages":[{"role":"user","content":"记住我喜欢猫"},` + messages +
				`{"role":"assistant","content":"好的，记住了"},{"role":"user","content":"画一只猫"}]` + extra + `}`
		}
	}
	responses := func(items string) func(model, extra string) string {
		return func(model, extra string) string {
			return `{"model":"` + model + `","input":[{"role":"user","content":"记住我喜欢猫"},` + items +
				`{"role":"assistant","content":"好的，记住了"},{"role":"user","content":"画一只猫"}]` + extra + `}`
		}
	}
	anthropic := func(messages string) func(model, extra string) string {
		return func(model, extra string) string {
			return `{"model":"` + model + `","max_tokens":1024,"messages":[{"role":"user","content":"记住我喜欢猫"},` + messages + `]` + extra + `}`
		}
	}
	gemini := func(contents string) func(model, extra string) string {
		return func(_, extra string) string { return `{"contents":[` + contents + `]` + extra + `}` }
	}
	return []imageToolsHistoryCase{
		{
			name: "Chat tool_calls 与 role=tool", path: "/v1/chat/completions", count: 2,
			history: chat(`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"save_memory",` +
				`"arguments":"{\"content\":\"喜欢猫\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":"saved"},`),
			text: chat(`{"role":"assistant","content":"` + imageToolsCallText + `"},{"role":"user","content":"` + imageToolsResultText + `"},`),
		},
		{
			name: "Responses function_call 与 function_call_output", path: "/v1/responses", count: 2,
			history: responses(`{"type":"function_call","call_id":"call_1","name":"save_memory","arguments":"{\"content\":\"喜欢猫\"}"},` +
				`{"type":"function_call_output","call_id":"call_1","output":"saved"},`),
			text: responses(`{"role":"assistant","content":"` + imageToolsCallText + `"},{"role":"user","content":"` + imageToolsResultText + `"},`),
		},
		{
			name: "Anthropic tool_use 与 tool_result", path: "/v1/messages", count: 2,
			history: anthropic(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"save_memory","input":{"content":"喜欢猫"}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"saved"}]},` +
				`{"role":"assistant","content":"好的，记住了"},{"role":"user","content":"画一只猫"}`),
			text: anthropic(`{"role":"assistant","content":"` + imageToolsCallText + `"},{"role":"user","content":"` + imageToolsResultText + `"},` +
				`{"role":"assistant","content":"好的，记住了"},{"role":"user","content":"画一只猫"}`),
		},
		{
			// 工具结果与新的提问在同一条用户消息里：改写后合并成一条用户消息
			name: "Anthropic tool_result 与文字同一条消息", path: "/v1/messages", count: 2, noNonce: true,
			history: anthropic(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"save_memory","input":{"content":"喜欢猫"}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"saved"},{"type":"text","text":"画一只猫"}]}`),
			text: anthropic(`{"role":"assistant","content":"` + imageToolsCallText + `"},` +
				`{"role":"user","content":[{"type":"text","text":"` + imageToolsResultText + `"},{"type":"text","text":"画一只猫"}]}`),
		},
		{
			name: "Gemini functionCall 与 functionResponse", path: "/v1beta/models/{model}:generateContent", count: 2,
			history: gemini(`{"role":"user","parts":[{"text":"记住我喜欢猫"}]},` +
				`{"role":"model","parts":[{"functionCall":{"name":"save_memory","args":{"content":"喜欢猫"}}}]},` +
				`{"role":"user","parts":[{"functionResponse":{"name":"save_memory","response":{"result":"saved"}}}]},` +
				`{"role":"model","parts":[{"text":"好的，记住了"}]},{"role":"user","parts":[{"text":"画一只猫"}]}`),
			text: gemini(`{"role":"user","parts":[{"text":"记住我喜欢猫"}]},{"role":"model","parts":[{"text":"` + imageToolsCallText + `"}]},` +
				`{"role":"user","parts":[{"text":"` + imageToolsResultText + `"}]},` +
				`{"role":"model","parts":[{"text":"好的，记住了"}]},{"role":"user","parts":[{"text":"画一只猫"}]}`),
		},
		{
			name: "Gemini 流式 executableCode 与 codeExecutionResult", path: "/v1beta/models/{model}:streamGenerateContent?alt=sse", count: 2,
			history: gemini(`{"role":"user","parts":[{"text":"算一下 1+1"}]},{"role":"model","parts":[` +
				`{"executableCode":{"language":"PYTHON","code":"print(1+1)"}},{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"2"}},` +
				`{"text":"结果是 2"}]},{"role":"user","parts":[{"text":"画一只猫"}]}`),
			text: gemini(`{"role":"user","parts":[{"text":"算一下 1+1"}]},{"role":"model","parts":[` +
				`{"text":"Executable code (PYTHON):\nprint(1+1)"},{"text":"Code execution result (OUTCOME_OK):\n2"},` +
				`{"text":"结果是 2"}]},{"role":"user","parts":[{"text":"画一只猫"}]}`),
		},
	}
}

// TestImageToolsHistory NB3 与旧图片模型（都没有码 10）× Chat、Responses、Anthropic（含工具结果与文字同一条消息）、Gemini 非流式与流式
// （含代码执行）的工具痕迹（A11）：200，上游 1 次，请求体与客户端把同样的内容直接写成文字时逐字节相同，请求日志只有一行说明且原文精确；
// 客户端照常附带函数时去掉工具的一行在前；tool_choice 为 none 时工具照旧不发、历史照样改写
func TestImageToolsHistory(t *testing.T) {
	rows := imageToolsRows()
	for _, test := range imageToolsHistoryCases() {
		for _, model := range []string{nb3AppID, imageToolsOldImage} {
			t.Run(test.name+"/"+model, func(t *testing.T) {
				path := strings.ReplaceAll(test.path, "{model}", model)
				_, want, _, control := imageToolsPost(t, rows, path, test.text(model, ""), nil)
				if len(want) != 1 || len(imageToolsNotes(control)) != 0 {
					t.Fatalf("对照（写成文字）：上游 %d 次，说明 %q", len(want), imageToolsNotes(control))
				}
				status, sent, errText, service := imageToolsPost(t, rows, path, test.history(model, ""), nil)
				if status != http.StatusOK || len(sent) != 1 || errText != "" {
					t.Fatalf("状态 %d，上游 %d 次，错误列 %q，期望 200、上游 1 次、错误列为空", status, len(sent), errText)
				}
				if test.noNonce && model == imageToolsOldImage {
					if strings.Contains(sent[0], "<nonce>") || !strings.Contains(want[0], "<nonce>") {
						t.Fatalf("前提：只有写成文字的请求带随机后缀：\n工具痕迹 %s\n写成文字 %s", sent[0], want[0])
					}
					want[0] = strings.Replace(want[0], "<nonce>", "", 1)
				}
				if sent[0] != want[0] {
					t.Fatalf("请求体与客户端写成文字时不同：\n工具痕迹 %s\n写成文字 %s", sent[0], want[0])
				}
				if notes := imageToolsNotes(service); !slices.Equal(notes, []string{imageToolsHistoryNote(model, test.count)}) {
					t.Fatalf("说明 = %q", notes)
				}
			})
		}
	}

	chat := imageToolsHistoryCases()[0]
	fn := `,"tools":[{"type":"function","function":{"name":"save_memory","parameters":` + imageToolsSchema + `}}]`
	for _, test := range []struct {
		name, extra, textExtra string
		notes                  []string
	}{
		// new-api 等每一轮都附带函数：去掉函数的一行在前，请求体与写成文字、不带工具时相同
		{"照常附带函数", fn, "", []string{imageToolsNotePrefix(nb3AppID) + "1 个函数声明（能力码 10）", imageToolsHistoryNote(nb3AppID, 2)}},
		{"tool_choice none", fn + `,"tool_choice":"none"`, fn + `,"tool_choice":"none"`, []string{imageToolsHistoryNote(nb3AppID, 2)}},
	} {
		_, want, _, _ := imageToolsPost(t, rows, chat.path, chat.text(nb3AppID, test.textExtra), nil)
		status, sent, errText, service := imageToolsPost(t, rows, chat.path, chat.history(nb3AppID, test.extra), nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" || len(want) != 1 || sent[0] != want[0] {
			t.Fatalf("%s：状态 %d，上游 %d 次，错误列 %q，请求体应与写成文字时相同：\n%v\n对照 %v", test.name, status, len(sent), errText, sent, want)
		}
		if notes := imageToolsNotes(service); !slices.Equal(notes, test.notes) {
			t.Fatalf("%s：说明 = %q，期望 %q", test.name, notes, test.notes)
		}
	}
}

// TestImageToolsHistoryUnchanged 不改写的情形（A11 的对照）：目录给图片模型列出码 10，以及文本模型（目录有码 10，或没有码 10 也不带工具），
// 历史里的函数调用照旧原样发送（带跳过签名校验的占位值），没有说明
func TestImageToolsHistoryUnchanged(t *testing.T) {
	listed := imageV3GoldenRow("golden-banana-tools", []int{9, 10, 12, 13, 21, 47, 49}, 32768)
	listed[75], listed[76] = []int{1, 3}, []int{1, 2, 3, 4}
	noFunctions := func(row []any) { row[64] = []int{1, 9, 12, 13} }
	cases := imageToolsHistoryCases()
	for _, test := range []struct {
		name  string
		rows  [][]any
		model string
	}{
		{"图片模型、目录有码 10", [][]any{listed}, "golden-banana-tools"},
		{"文本模型、目录有码 10", [][]any{nb3AppTextRow(nil)}, imageV3GoldenText},
		{"文本模型、目录没有码 10", [][]any{nb3AppTextRow(noFunctions)}, imageV3GoldenText},
	} {
		for _, entry := range []imageToolsHistoryCase{cases[0], cases[4]} {
			path := strings.ReplaceAll(entry.path, "{model}", test.model)
			status, sent, errText, service := imageToolsPost(t, test.rows, path, entry.history(test.model, ""), nil)
			if status != http.StatusOK || len(sent) != 1 || errText != "" {
				t.Fatalf("%s %s：状态 %d，上游 %d 次，错误列 %q", test.name, entry.name, status, len(sent), errText)
			}
			if strings.Contains(sent[0], "Tool call") || !strings.Contains(sent[0], `["save_memory",`) || !strings.Contains(sent[0], "skip_thought_signature_validator") {
				t.Fatalf("%s %s：历史里的函数调用应照旧原样发送：%s", test.name, entry.name, sent[0])
			}
			if notes := imageToolsNotes(service); len(notes) != 0 {
				t.Fatalf("%s %s：不应有说明：%q", test.name, entry.name, notes)
			}
		}
	}
}

// TestImageToolsHistoryModelFallback 旧图片模型（没有码 10）的历史带函数调用、额度用完、MODEL_FALLBACKS 配了文本目标：发给图片模型的请求
// 历史改为文本（每次各记一行说明），改用后发给文本模型的请求照旧是客户端原来的历史（改写只改单次尝试的副本，不写回调用方的对话）
func TestImageToolsHistoryModelFallback(t *testing.T) {
	upstream := &imageToolsQuotaUpstream{}
	service := imageV3GoldenService(t, upstream, &imageV3GoldenTransport{catalog: catalogTestRaw(t, imageToolsRows()...)})
	service.quotaJitter = func() time.Duration { return 0 }
	service.setModelFallbacks(imageToolsOldImage+"="+imageV3GoldenText, config.ModelFallbackScopeAll)
	recorder, entries := nb3AppPost(t, service, "/v1/chat/completions", imageToolsHistoryCases()[0].history(imageToolsOldImage, ""))
	if recorder.Code != http.StatusOK || len(entries) == 0 || entries[len(entries)-1].Error != "" {
		t.Fatalf("状态 %d，访问日志 %+v：%s", recorder.Code, entries, recorder.Body.String())
	}
	upstream.mu.Lock()
	bodies := append([]string(nil), upstream.bodies...)
	upstream.mu.Unlock()
	source, target := 0, 0
	for _, body := range bodies {
		switch {
		case strings.Contains(body, `"models/`+imageToolsOldImage+`"`):
			source++
			if !strings.Contains(body, imageToolsCallText) || strings.Contains(body, "skip_thought_signature_validator") {
				t.Fatalf("发给图片模型的请求历史应改为文本：%s", body)
			}
		case strings.Contains(body, `"models/`+imageV3GoldenText+`"`):
			target++
			if strings.Contains(body, "Tool call") || !strings.Contains(body, `["save_memory",`) || !strings.Contains(body, "skip_thought_signature_validator") {
				t.Fatalf("改用后发给文本模型的请求应照旧是客户端原来的历史：%s", body)
			}
		}
	}
	if source == 0 || target != 1 || !progressLogged(service, "按 MODEL_FALLBACKS 改用 "+imageV3GoldenText) {
		t.Fatalf("图片模型 %d 次、文本模型 %d 次，期望先发图片模型、额度用完后改用文本模型一次", source, target)
	}
	if notes := imageToolsNotes(service); len(notes) != source || notes[0] != imageToolsHistoryNote(imageToolsOldImage, 2) {
		t.Fatalf("每次发给图片模型都应记一行说明：%q（%d 次）", notes, source)
	}
}

// NB3 图片任务不带工具（C3）：放大（upscale）与分层 SVG（svg_layering）任务真的发送时整组工具不发，不看目录（官方说明这两种任务不带工具），
// 请求日志写任务的一行，不写按目录去掉的一行

// imageToolsTaskNote 为任务整组不带工具时的说明原文（list 为不带能力码的清单）
func imageToolsTaskNote(task, list string) string {
	return "图片任务 " + task + " 不带工具（与官方说明一致），已忽略、不发给上游：" + list
}

// TestImageToolsTask NB3（目录列出码 9、10、12）的放大与分层 SVG 任务 × OpenAI Chat（image_config、-online、函数 + required、历史）与 Gemini 非流式、
// 流式（函数 + 搜索 + 代码执行 + ANY）：200，上游 1 次，请求体与同一任务不带工具时逐字节相同（field 27 照旧带任务），请求日志只有任务的一行
// （历史另记的一行在后）；对照：同样的工具不带任务时照发、没有说明。旧图片模型不在 NB3 范围，任务在协议层就不收，工具照旧按目录去掉
func TestImageToolsTask(t *testing.T) {
	rows := [][]any{nb3AppRow([]int{9, 10, 12, 21, 47, 49, 102}, nil)}
	// 放大的这一轮只有图片（带文字时另有说明，见 image_task_test.go）
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	chatPicture := `[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + picture + `"}}]`
	chat := func(model, extra string) string {
		content := `"画一只猫"`
		if strings.Contains(extra, `"task":"upscale"`) {
			content = chatPicture
		}
		return `{"model":"` + model + `","messages":[{"role":"user","content":` + content + `}]` + extra + `}`
	}
	fn := `{"type":"function","function":{"name":"save_memory","parameters":` + imageToolsSchema + `}}`
	geminiTools := `[{"functionDeclarations":[{"name":"save_memory","parameters":` + imageToolsSchema + `}]},{"googleSearch":{}},{"codeExecution":{}}]`
	gemini := func(tools, task string) string {
		part := `{"text":"画一只猫"}`
		if task == "UPSCALE" {
			part = `{"inlineData":{"mimeType":"image/png","data":"` + picture + `"}}`
		}
		body := `{"contents":[{"role":"user","parts":[` + part + `]}]`
		if tools != "" {
			body += `,"tools":` + tools + `,"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}`
		}
		if task != "" {
			body += `,"generationConfig":{"imageConfig":{"task":"` + task + `"}}`
		}
		return body + `}`
	}
	geminiPath := "/v1beta/models/" + nb3AppID + ":generateContent"
	streamPath := "/v1beta/models/" + nb3AppID + ":streamGenerateContent?alt=sse"
	upscale, svg := `,"image_config":{"task":"upscale"}`, `,"image_config":{"task":"svg_layering"}`
	for _, test := range []struct {
		name, path, body, plain string
		// field27 为 GenerationConfig 第 27 项（核对任务照发）
		field27 []any
		note    string
	}{
		{"Chat -online + upscale", "/v1/chat/completions", chat(nb3AppID+"-online", upscale), chat(nb3AppID, upscale),
			[]any{nil, "2K", nil, float64(1)}, imageToolsTaskNote("upscale", "google_search")},
		{"Chat 函数 + required + svg_layering", "/v1/chat/completions", chat(nb3AppID, `,"tools":[`+fn+`],"tool_choice":"required"`+svg), chat(nb3AppID, svg),
			[]any{nil, "2K", nil, float64(2)}, imageToolsTaskNote("svg_layering", "1 个函数声明；tool_choice required 一并忽略")},
		{"Chat web_search_options + 代码执行 + upscale", "/v1/chat/completions",
			chat(nb3AppID, `,"web_search_options":{},"tools":[{"type":"code_interpreter"}]`+upscale), chat(nb3AppID, upscale),
			[]any{nil, "2K", nil, float64(1)}, imageToolsTaskNote("upscale", "google_search、code_execution")},
		{"Gemini 函数 + 搜索 + 代码执行 + ANY + UPSCALE", geminiPath, gemini(geminiTools, "UPSCALE"), gemini("", "UPSCALE"),
			[]any{nil, "2K", nil, float64(1)}, imageToolsTaskNote("upscale", "1 个函数声明、google_search、code_execution；tool_choice required 一并忽略")},
		{"Gemini 流式 snake_case 搜索 + ANY + svg_layering", streamPath, gemini(`[{"google_search":{}}]`, "svg_layering"), gemini("", "svg_layering"),
			[]any{nil, "2K", nil, float64(2)}, imageToolsTaskNote("svg_layering", "google_search；tool_choice required 一并忽略")},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, plain, _, control := imageToolsPost(t, rows, test.path, test.plain, nil)
			if len(plain) != 1 || len(imageToolsNotes(control)) != 0 {
				t.Fatalf("对照（同一任务不带工具）：上游 %d 次，说明 %q", len(plain), imageToolsNotes(control))
			}
			status, sent, errText, service := imageToolsPost(t, rows, test.path, test.body, nil)
			if status != http.StatusOK || len(sent) != 1 || errText != "" {
				t.Fatalf("状态 %d，上游 %d 次，错误列 %q，期望 200、上游 1 次、错误列为空", status, len(sent), errText)
			}
			if sent[0] != plain[0] {
				t.Fatalf("请求体与同一任务不带工具时不同：\n带工具   %s\n不带工具 %s", sent[0], plain[0])
			}
			if _, config := nb3AppConfig(t, sent[0]); len(config) <= 26 || !reflect.DeepEqual(config[26], test.field27) {
				t.Fatalf("GenerationConfig = %v，期望第 27 项 %v（任务照发）", config, test.field27)
			}
			if notes := imageToolsNotes(service); !slices.Equal(notes, []string{test.note}) {
				t.Fatalf("说明 = %q\n期望一行 %q", notes, test.note)
			}
		})
	}

	t.Run("任务 + 历史：任务的一行在前", func(t *testing.T) {
		history := imageToolsHistoryCases()[0]
		last := func(body string) string {
			return strings.Replace(body, `"content":"画一只猫"`, `"content":`+chatPicture, 1)
		}
		// 目录没有码 10：历史改为文本
		_, want, _, _ := imageToolsPost(t, imageToolsRows(), history.path, last(history.text(nb3AppID, upscale)), nil)
		status, sent, errText, service := imageToolsPost(t, imageToolsRows(), history.path, last(history.history(nb3AppID, `,"tools":[`+fn+`]`+upscale)), nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" || len(want) != 1 || sent[0] != want[0] {
			t.Fatalf("状态 %d，上游 %d 次，错误列 %q，请求体应与写成文字、不带工具时相同：\n%v\n对照 %v", status, len(sent), errText, sent, want)
		}
		notes := []string{imageToolsTaskNote("upscale", "1 个函数声明"), imageToolsHistoryNote(nb3AppID, 2)}
		if got := imageToolsNotes(service); !slices.Equal(got, notes) {
			t.Fatalf("说明 = %q，期望 %q", got, notes)
		}
	})

	t.Run("对照：不带任务时目录列出的工具照发", func(t *testing.T) {
		_, plain, _, _ := imageToolsPost(t, rows, geminiPath, gemini("", ""), nil)
		status, sent, errText, service := imageToolsPost(t, rows, geminiPath, gemini(geminiTools, ""), nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" || len(plain) != 1 || sent[0] == plain[0] || !strings.Contains(sent[0], `"save_memory"`) {
			t.Fatalf("状态 %d，上游 %d 次，错误列 %q，期望工具照发：%v", status, len(sent), errText, sent)
		}
		if notes := imageToolsNotes(service); len(notes) != 0 {
			t.Fatalf("不应有说明：%q", notes)
		}
	})

	t.Run("旧图片模型：任务不收，工具照旧按目录去掉", func(t *testing.T) {
		path := "/v1beta/models/" + imageToolsOldImage + ":generateContent"
		body := `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"tools":[{"googleSearch":{}}],"generationConfig":{"imageConfig":{"task":"upscale"}}}`
		status, sent, errText, service := imageToolsPost(t, imageToolsRows(), path, body, nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" {
			t.Fatalf("状态 %d，上游 %d 次，错误列 %q", status, len(sent), errText)
		}
		if notes := imageToolsNotes(service); !slices.Equal(notes, []string{imageToolsNotePrefix(imageToolsOldImage) + "google_search（能力码 12）"}) {
			t.Fatalf("说明 = %q，期望只有按目录去掉的一行", notes)
		}
	})
}

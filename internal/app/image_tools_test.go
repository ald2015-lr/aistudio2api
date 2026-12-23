package app

import (
	"context"
	"io"
	"net/http"
	"slices"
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

// imageToolsNotes 返回请求日志里本功能的说明（按写入顺序）
func imageToolsNotes(service *trackedService) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var notes []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && strings.HasPrefix(entry.Message, "模型目录没有给图片模型 ") {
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
// 请求体照旧带函数声明、没有说明（计数不产生本地 400，与 Omni 相同不改）
func TestImageToolsCountTokensUnchanged(t *testing.T) {
	for _, test := range []struct{ name, path, body string }{
		{"gemini", "/v1beta/models/" + nb3AppID + ":countTokens", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],` +
			`"tools":[{"functionDeclarations":[{"name":"save_memory","parameters":` + imageToolsSchema + `}]}]}`},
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
				if !strings.Contains(call, `"save_memory"`) {
					t.Fatalf("%s：CountTokens 请求体应照旧带函数声明：%s", test.name, call)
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

package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// Nano Banana 3（gemini-nano-banana-3，下称 NB3）第 1 步在服务层的测试：不加随机后缀、不调整最大输出下限（含目录别名），图片模型的 field 79
// 不生效，额度用完不改用，与自动工具、抗截断、long-/full- 前缀的开关组合。服务与假上游用 image_v3_off 金样的同一套（imageV3GoldenService）

const nb3AppID = "gemini-nano-banana-3"

// 请求日志里的说明（与 aistudio 的原文相同）
const (
	nb3AppMaxOutputNote   = "模型目录不设输出上限（没有能力码 64），客户端的最大输出未发送"
	nb3AppInteractionNote = "模型目录给这个图片模型标了 Interaction 配置（field 79），本服务按 GenerateContent 发送"
)

// nb3AppRow 返回 NB3 的目录行：能力码 codes（不含 64），没有输出上限，宽高比 [1,3]，分辨率 [1,2,3,4,5]，field 91=2；edit 不为 nil 时再改
func nb3AppRow(codes []int, edit func([]any)) []any {
	row := imageV3GoldenRow(nb3AppID, codes, nil)
	row[75], row[76], row[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 2
	if edit != nil {
		edit(row)
	}
	return row
}

// nb3AppAlias 给目录行加一个目录别名
func nb3AppAlias(alias string) func([]any) {
	return func(row []any) { row[56] = []any{[]any{"models/" + alias}} }
}

// nb3AppTextRow 返回文本模型 T 的目录行（与 image_v3_off 金样相同），edit 不为 nil 时再改
func nb3AppTextRow(edit func([]any)) []any {
	row := imageV3GoldenRow(imageV3GoldenText, []int{1, 9, 10, 12, 13}, 8192)
	if edit != nil {
		edit(row)
	}
	return row
}

// nb3AppService 返回用 rows 作模型目录的生成服务与假上游（streams 为上游依次返回的流）
func nb3AppService(t *testing.T, rows [][]any, streams ...string) (*trackedService, *autoToolsGoldenUpstream) {
	t.Helper()
	upstream := &autoToolsGoldenUpstream{streams: streams}
	service := imageV3GoldenService(t, upstream, &imageV3GoldenTransport{catalog: catalogTestRaw(t, rows...)})
	return service, upstream
}

// nb3AppPost 发一次请求并等它在服务里结束，返回响应与访问日志
func nb3AppPost(t *testing.T, service *trackedService, path string, body string) (*httptest.ResponseRecorder, []api.AccessLog) {
	t.Helper()
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, path, body)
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
	return recorder, entries
}

// nb3AppConfig 解出 GenerateContent 请求体的根数组与 GenerationConfig（根数组下标 3）
func nb3AppConfig(t *testing.T, body string) ([]any, []any) {
	t.Helper()
	var root []any
	if err := json.Unmarshal([]byte(body), &root); err != nil || len(root) < 4 {
		t.Fatalf("不是 GenerateContent 请求体：%s", body)
	}
	config, _ := root[3].([]any)
	return root, config
}

// TestNB3NoPromptNonce REPEAT_PROMPT_NONCE 开、MIN_OUTPUT_TOKENS 大于客户端的最大输出：NB3 的上游请求体没有零宽随机后缀，访问日志没有
// “已提高到”与“已加随机后缀”，客户端的最大输出不发送并写一行说明，默认 2K；用 NB3 不含 nano-banana-3 的目录别名请求时同样如此。
// gemini-nano-banana-2.1 照旧加后缀（只认 NB3 这一代），文本模型 T 用目录别名请求时照旧加后缀、照旧提高最大输出
func TestNB3NoPromptNonce(t *testing.T) {
	rows := [][]any{
		nb3AppRow([]int{21, 47, 49, 102}, nb3AppAlias("golden-painter-latest")),
		imageV3GoldenRow("gemini-nano-banana-2.1", []int{21, 47, 49}, 32768),
		nb3AppTextRow(nb3AppAlias("golden-writer-latest")),
	}
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	chat := func(model string) (string, string) {
		return "/v1/chat/completions", `{"model":"` + model + `","max_tokens":100,"messages":[{"role":"user","content":"画一只猫"}]}`
	}
	gemini := func(model string) (string, string) {
		return "/v1beta/models/" + model + ":generateContent",
			`{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{"maxOutputTokens":100}}`
	}
	for _, test := range []struct {
		name, model, canonical string
		entry                  func(string) (string, string)
		nb3                    bool
	}{
		{"NB3 Chat", nb3AppID, nb3AppID, chat, true},
		{"NB3 Gemini", nb3AppID, nb3AppID, gemini, true},
		{"NB3 目录别名 Chat", "golden-painter-latest", nb3AppID, chat, true},
		{"NB3 目录别名 Gemini", "golden-painter-latest", nb3AppID, gemini, true},
		{"nano-banana-2.1", "gemini-nano-banana-2.1", "gemini-nano-banana-2.1", chat, false},
		{"文本模型目录别名", "golden-writer-latest", imageV3GoldenText, chat, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, upstream := nb3AppService(t, rows, stream)
			service.minOutputTokens.Store(2048)
			path, body := test.entry(test.model)
			recorder, entries := nb3AppPost(t, service, path, body)
			sent := upstream.sent()
			if recorder.Code != http.StatusOK || len(sent) != 1 || len(entries) != 1 {
				t.Fatalf("状态 %d，上游 %d 次，访问日志 %d 条：%s", recorder.Code, len(sent), len(entries), recorder.Body.String())
			}
			root, config := nb3AppConfig(t, sent[0])
			if root[0] != "models/"+test.canonical {
				t.Fatalf("上游模型 = %v，期望 %s", root[0], test.canonical)
			}
			nonce := autoGoldenNoncePattern.MatchString(sent[0])
			raised := strings.Contains(entries[0].MaxOutputTokens, "已提高到")
			seedNote := strings.Contains(entries[0].Seed, "已加随机后缀")
			if nonce == test.nb3 || raised == test.nb3 || seedNote == test.nb3 {
				t.Fatalf("随机后缀=%v、已提高到=%v（%q）、已加随机后缀=%v（%q），NB3=%v", nonce, raised, entries[0].MaxOutputTokens,
					seedNote, entries[0].Seed, test.nb3)
			}
			if !test.nb3 {
				return
			}
			if len(config) > 3 && config[3] != nil {
				t.Fatalf("NB3 不应发最大输出：%v", config)
			}
			if len(config) <= 26 || !reflect.DeepEqual(config[26], []any{nil, "2K"}) {
				t.Fatalf("NB3 默认 2K：%v", config)
			}
			if !progressLogged(service, nb3AppMaxOutputNote) {
				t.Fatal("客户端给了最大输出时应写一行说明")
			}
		})
	}
}

// TestNanoBananaV3Name 名字判断只认 nano-banana-3 这一代：其后是结尾、- 或 .；大小写不敏感
func TestNanoBananaV3Name(t *testing.T) {
	for name, want := range map[string]bool{
		"gemini-nano-banana-3": true, "models/gemini-nano-banana-3": true, "Gemini-Nano-Banana-3-4K": true, "gemini-nano-banana-3.1-preview": true,
		"long-gemini-nano-banana-3": true, "gemini-nano-banana-2.1": false, "gemini-nano-banana-30": false, "gemini-nano-banana": false,
		"nano-banana-3x": false, "gemini-nano-banana-31-nano-banana-3": true, "": false,
	} {
		if got := nanoBananaV3Name(name); got != want {
			t.Errorf("nanoBananaV3Name(%q) = %v，期望 %v", name, got, want)
		}
		if got := randomSeedApplicable(name, aistudio.GenerationConfig{}); want && got {
			t.Errorf("randomSeedApplicable(%q) 应为假", name)
		}
	}
	if !randomSeedApplicable("gemini-nano-banana-2.1", aistudio.GenerationConfig{}) {
		t.Fatal("nano-banana-2.1 照旧按名字算文字生成")
	}
}

// TestNB3InteractionGuardApp NB3 的目录行带 [null,null,false,2]（与 Omni 相同的 field 79）：不当成 Interaction 模型，带函数声明的请求
// 不被去掉工具，编码成 GenerateContent，请求日志写 field 79 的说明；目录行不带函数声明能力（码 10）时按图片模型的规则去掉函数、照常按
// GenerateContent 发送并写一行说明（不经 CreateInteractionStream，不写 Omni 的“不带工具”说明；在去掉工具之前曾按参数错误返回 400）
func TestNB3InteractionGuardApp(t *testing.T) {
	interaction := func(row []any) { row[78] = []any{nil, nil, false, 2} }
	body := `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"}],` +
		`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}]}`
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)

	service, upstream := nb3AppService(t, [][]any{nb3AppRow([]int{10, 21, 47, 49, 102}, interaction)}, stream)
	if service.pool.InteractionModel(nb3AppID) {
		t.Fatal("带 field 79 的图片模型不应算 Interaction 模型")
	}
	recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", body)
	sent := upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	if root, _ := nb3AppConfig(t, sent[0]); root[0] != "models/"+nb3AppID || !strings.Contains(sent[0], `"lookup"`) {
		t.Fatalf("应编码成带函数声明的 GenerateContent：%s", sent[0])
	}
	if !progressLogged(service, nb3AppInteractionNote) || progressLogged(service, "CreateInteractionStream 不带工具") {
		t.Fatal("请求日志应写 field 79 的说明、不应去掉工具")
	}

	service, upstream = nb3AppService(t, [][]any{nb3AppRow([]int{21, 47, 49, 102}, interaction)}, stream)
	recorder, _ = nb3AppPost(t, service, "/v1/chat/completions", body)
	sent = upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("目录没有函数声明能力时应去掉函数照常发送：状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	if root, _ := nb3AppConfig(t, sent[0]); root[0] != "models/"+nb3AppID || strings.Contains(sent[0], `"lookup"`) {
		t.Fatalf("应编码成不带函数声明的 GenerateContent：%s", sent[0])
	}
	note := "模型目录没有给图片模型 " + nb3AppID + " 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）"
	if progressCountAll(service, note) != 1 || !progressLogged(service, nb3AppInteractionNote) || progressLogged(service, "CreateInteractionStream 不带工具") {
		t.Fatal("请求日志应写一行去掉函数的说明与 field 79 的说明、不应写 Omni 的不带工具说明")
	}
}

// TestNB3NoModelFallback MODEL_FALLBACKS 把 NB3 配成源模型、目标为文本模型：NB3 额度用完时不改用（Chat 请求不带图片参数时 app 层看不出
// 它是图片请求），按原错误返回并写明“源模型是图片模型（Nano Banana 3）”；同样配置下旧图片模型照旧改用（行为与原先相同）
func TestNB3NoModelFallback(t *testing.T) {
	accounts := ultraTestIDs(1)
	service, pool := fallbackService(t, &fallbackUpstream{}, aistudio.BenefitTierUltra, config.ModelFallbackScopeAll, accounts...)
	parsed, err := aistudio.ParseModels(strings.NewReader(catalogTestRaw(t,
		nb3AppRow([]int{21, 47, 49, 102}, nil), imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768))))
	if err != nil {
		t.Fatal(err)
	}
	if !aistudio.ImageV3Model(parsed[0]) || aistudio.ImageV3Model(parsed[1]) {
		t.Fatalf("目录样本不对：%+v", parsed)
	}
	catalog := append(fallbackCatalog(), parsed...)
	if err := pool.SetCatalog(accounts[0], aistudio.BenefitTierUltra, catalog); err != nil {
		t.Fatal(err)
	}
	service.replaceModelSnapshot(catalog)
	service.setModelFallbacks(nb3AppID+"="+fallbackTarget+","+imageV3GoldenImage+"="+fallbackTarget, config.ModelFallbackScopeAll)
	ctx := aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopeUltra)
	for _, test := range []struct {
		model   string
		blocked bool
	}{{nb3AppID, true}, {imageV3GoldenImage, false}} {
		cooling := &aistudio.AllCoolingError{ModelID: test.model, Until: time.Now().Add(time.Hour)}
		request := aistudio.GenerateRequest{
			ID: "req-" + test.model, Model: test.model, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画一只猫"}}}},
		}
		next, run, err := service.continueWithModelFallback(ctx, request, "", newGenerationDiagnostics(request, "未发送"), time.Now(), nil, cooling)
		logged := progressLoggedAll(service, "模型 "+test.model+" 额度用完", "源模型是图片模型（Nano Banana 3）", "不按 MODEL_FALLBACKS 改用")
		if test.blocked {
			if next != nil || run != nil || err != cooling || !logged {
				t.Fatalf("%s：next=%v run=%v err=%v 日志=%v，期望不改用、错误不变、写明原因", test.model, next, run, err, logged)
			}
			continue
		}
		if next == nil || next.Model != fallbackTarget || logged {
			t.Fatalf("%s：next=%v err=%v，旧图片模型应照旧改用 %s", test.model, next, err, fallbackTarget)
		}
	}
}

// TestNB3SwitchCombinations 自动打开内置工具（关、fallback、early）× 抗截断（开、关）× 模型名前缀（无、long-、full-）与 NB3 组合：
// NB3 的上游请求体都与全关、不带前缀时逐字节相同（不加工具、不包裹、没有结束标记），只发一次；long-、full- 写“前缀不适用”的说明。
// 同样的组合下文本模型 T 的上游请求体与目录里没有 NB3 时逐字节相同（NB3 只影响 NB3；关闭的组合另由现有金样覆盖）
func TestNB3SwitchCombinations(t *testing.T) {
	nb3Row := nb3AppRow([]int{12, 13, 21, 47, 49, 102}, nil)
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	streams := make([]string, 12)
	for index := range streams {
		streams[index] = stream
	}
	run := func(rows [][]any, mode string, antiTruncation bool, model string) ([]string, *trackedService) {
		t.Helper()
		service, upstream := nb3AppService(t, rows, streams...)
		service.setAutoBuiltinTools(mode)
		service.setAntiTruncation(antiTruncationSettings{enabled: antiTruncation, maxRounds: 5, wrap: true})
		recorder, _ := nb3AppPost(t, service, "/v1/chat/completions",
			`{"model":"`+model+`","messages":[{"role":"user","content":"网络搜索最新新闻，画一只猫"}]}`)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s %s 抗截断=%v：状态 %d %s", model, mode, antiTruncation, recorder.Code, recorder.Body.String())
		}
		var bodies []string
		for _, body := range upstream.sent() {
			bodies = append(bodies, autoGoldenNoncePattern.ReplaceAllString(body, "<nonce>"))
		}
		return bodies, service
	}
	plain, _ := run([][]any{nb3Row}, config.AutoBuiltinToolsOff, false, nb3AppID)
	if len(plain) != 1 {
		t.Fatalf("NB3 全关时上游 %d 次", len(plain))
	}
	for _, mode := range []string{config.AutoBuiltinToolsOff, config.AutoBuiltinToolsFallback, config.AutoBuiltinToolsEarly} {
		for _, antiTruncation := range []bool{false, true} {
			for _, prefix := range []string{"", "long-", "full-"} {
				name := fmt.Sprintf("%s/抗截断=%v/前缀=%q", mode, antiTruncation, prefix)
				bodies, service := run([][]any{nb3Row}, mode, antiTruncation, prefix+nb3AppID)
				if !reflect.DeepEqual(bodies, plain) {
					t.Fatalf("%s：NB3 的上游请求体与全关时不同：\n%v\n%v", name, bodies, plain)
				}
				if prefix != "" && !progressLogged(service, "但 "+nb3AppID+" 不是能经 Playground 调用的文本对话模型") {
					t.Fatalf("%s：应写“前缀不适用”的说明", name)
				}
				withNB3, _ := run([][]any{nb3AppTextRow(nil), nb3Row}, mode, antiTruncation, prefix+imageV3GoldenText)
				withoutNB3, _ := run([][]any{nb3AppTextRow(nil)}, mode, antiTruncation, prefix+imageV3GoldenText)
				if len(withNB3) == 0 || !reflect.DeepEqual(withNB3, withoutNB3) {
					t.Fatalf("%s：文本模型的上游请求体因目录里有 NB3 而不同：\n%v\n%v", name, withNB3, withoutNB3)
				}
			}
		}
	}
}

// 图片背景与任务没有发送时的请求说明（与 aistudio 的原文相同）
const (
	nb3AppBuildImageNote      = "Build 通道不带图片背景与任务（与原项目相同），background、task 未发送"
	nb3AppNoBackgroundNote    = "所选账户的模型目录没有背景选项（能力码 102），background 未发送"
	nb3AppIgnoredImageOptions = "generationConfig.imageConfig.background、generationConfig.imageConfig.task 只对 Nano Banana 3 这类图片模型生效"
)

// nb3BuildService 返回经 API 层调用的生成服务：两个账号的 Playground 目录与 Build 目录都由 rows 的同一份原文解析，Playground 上的 NB3 都在冷却，
// NB3 的请求落到 Build（账户的 Playground 目录里有 NB3，按 Playground 的目录行编码）；上游照 streams 原样返回
func nb3BuildService(t *testing.T, upstream *longRuntimeUpstream, rows ...[]any) *trackedService {
	t.Helper()
	upstream.literal = true
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	raw := catalogTestRaw(t, rows...)
	data, err := aistudio.ParseModelCatalogRaw([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models, err := aistudio.ParseModels(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	pool := service.pool
	pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
	for _, account := range accounts {
		if err := pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
		if err := pool.SetBuildCatalog(account, models); err != nil {
			t.Fatal(err)
		}
		// 只冷却 Playground（作用域为模型本身），Build 仍可用
		checkedAt := time.Now().Add(90 * time.Minute)
		write, err := pool.TryMarkCooldownIfGeneration(account, nb3AppID, pool.ModelAccessGeneration(account), checkedAt, checkedAt.Add(2*time.Hour), "测试冷却")
		if err != nil || write != aistudio.CooldownWritten {
			t.Fatalf("写入冷却: %v %v", write, err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// TestNB3ImageOptionsApp 经 Gemini 入口发给 NB3 的背景与任务：Playground 上所选账户有码 102 时 GenerationConfig 第 27 项为 [null,"2K",2,2]、不写说明
// （用不含原名的目录别名请求时同样如此）；账户没有码 102（靠 field 91=2 在范围内）时只发任务、写一行；分层 SVG 为 [null,"2K",null,2]，上游的 SVG 与 PNG 预览两段 inlineData 原样返回；经 Build 通道发送时 imageConfig 只有尺寸、不带背景与任务，写一行说明；
// 旧图片模型写同样的值时上游请求体与不带这些字段时逐字节相同，写一行协议层说明
func TestNB3ImageOptionsApp(t *testing.T) {
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	path := "/v1beta/models/" + nb3AppID + ":generateContent"
	body := `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{"imageConfig":{"background":"TRANSPARENT","task":"SVG_LAYERING"}}}`

	for _, test := range []struct {
		name  string
		codes []int
		path  string
		image []any
		note  string
	}{
		{"有码 102", []int{21, 47, 49, 102}, path, []any{nil, "2K", float64(2), float64(2)}, ""},
		{"没有码 102", []int{21, 47, 49}, path, []any{nil, "2K", nil, float64(2)}, nb3AppNoBackgroundNote},
		// 用不含原名的目录别名请求：生成服务换成正式 ID 按 NB3 生成，协议层同样认出 NB3，背景与任务照发、没有“不在范围”的说明
		{"目录别名", []int{21, 47, 49, 102}, "/v1beta/models/golden-painter-latest:generateContent", []any{nil, "2K", float64(2), float64(2)}, ""},
	} {
		service, upstream := nb3AppService(t, [][]any{nb3AppRow(test.codes, nb3AppAlias("golden-painter-latest"))}, stream)
		recorder, _ := nb3AppPost(t, service, test.path, body)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", test.name, recorder.Code, len(sent), recorder.Body.String())
		}
		if root, config := nb3AppConfig(t, sent[0]); root[0] != "models/"+nb3AppID || len(config) <= 26 || !reflect.DeepEqual(config[26], test.image) {
			t.Fatalf("%s：上游模型 %v，GenerationConfig = %v，期望第 27 项 %v", test.name, root[0], config, test.image)
		}
		if test.note != "" && !progressLogged(service, test.note) || progressLogged(service, nb3AppBuildImageNote) ||
			test.note == "" && progressLogged(service, nb3AppNoBackgroundNote) || progressLogged(service, nb3AppIgnoredImageOptions) {
			t.Fatalf("%s：说明 %v", test.name, serviceLogMessages(service.requests))
		}
	}

	// 分层 SVG：GenerationConfig 第 27 项为 [null,"2K",null,2]，上游的 SVG 与 PNG 预览两段 inlineData 原样返回
	frames := imageV3GoldenFrames(t)
	service, svgUpstream := nb3AppService(t, [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil)}, frames["svg"])
	svgRecorder, _ := nb3AppPost(t, service, path,
		`{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{"imageConfig":{"task":"svg_layering"}}}`)
	if sent := svgUpstream.sent(); svgRecorder.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("分层 SVG：状态 %d，上游 %d 次：%s", svgRecorder.Code, len(sent), svgRecorder.Body.String())
	} else if _, config := nb3AppConfig(t, sent[0]); len(config) <= 26 || !reflect.DeepEqual(config[26], []any{nil, "2K", nil, float64(2)}) {
		t.Fatalf("分层 SVG：GenerationConfig = %v", config)
	}
	var svgResponse struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					InlineData *struct {
						MIMEType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(svgRecorder.Body.Bytes(), &svgResponse); err != nil || len(svgResponse.Candidates) != 1 {
		t.Fatalf("分层 SVG 的响应：%v %s", err, svgRecorder.Body.String())
	}
	var mimes []string
	for _, part := range svgResponse.Candidates[0].Content.Parts {
		if part.InlineData != nil {
			mimes = append(mimes, part.InlineData.MIMEType)
			if part.InlineData.MIMEType == "image/svg+xml" && part.InlineData.Data != base64.StdEncoding.EncodeToString([]byte(imageV3GoldenSVG)) {
				t.Fatalf("SVG 应原样返回：%s", part.InlineData.Data)
			}
		}
	}
	if !reflect.DeepEqual(mimes, []string{"image/svg+xml", "image/png"}) {
		t.Fatalf("分层 SVG 的响应应有 SVG 与 PNG 预览两段 inlineData：%v %s", mimes, svgRecorder.Body.String())
	}

	// Build：imageConfig 只有尺寸，写一行说明
	upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
	service = nb3BuildService(t, upstream, nb3AppRow([]int{21, 47, 49, 102}, nil))
	recorder, _ := nb3AppPost(t, service, path, body)
	sent := upstream.sentBodies()
	if recorder.Code != http.StatusOK || len(sent) != 1 || !strings.Contains(sent[0], ":generateContent") && !strings.Contains(sent[0], ":streamGenerateContent") {
		t.Fatalf("Build：状态 %d，上游 %d 次：%s %v", recorder.Code, len(sent), recorder.Body.String(), sent)
	}
	if !strings.Contains(sent[0], `\"imageConfig\":{\"imageSize\":\"2K\"}`) || strings.Contains(sent[0], "background") || strings.Contains(sent[0], "svg") ||
		strings.Contains(sent[0], "maxOutputTokens") {
		t.Fatalf("Build 的请求体应只带尺寸：%s", sent[0])
	}
	if !progressLogged(service, nb3AppBuildImageNote) {
		t.Fatalf("Build：应写说明：%v", serviceLogMessages(service.requests))
	}

	// 旧图片模型：上游请求体与不带这些字段时相同，写一行协议层说明
	oldBody := strings.Replace(body, `"background":"TRANSPARENT","task":"SVG_LAYERING"`, `"aspectRatio":"16:9","background":"TRANSPARENT","task":"SVG_LAYERING"`, 1)
	plainBody := strings.Replace(body, `"background":"TRANSPARENT","task":"SVG_LAYERING"`, `"aspectRatio":"16:9"`, 1)
	oldPath := "/v1beta/models/" + imageV3GoldenImage + ":generateContent"
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	var bodies []string
	for index, request := range []string{oldBody, plainBody} {
		service, upstream := nb3AppService(t, [][]any{old}, stream)
		recorder, _ := nb3AppPost(t, service, oldPath, request)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("旧图片模型：状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
		}
		bodies = append(bodies, sent[0])
		if ignored := progressLogged(service, nb3AppIgnoredImageOptions); ignored != (index == 0) {
			t.Fatalf("旧图片模型：协议层说明 %v：%v", ignored, serviceLogMessages(service.requests))
		}
	}
	if bodies[0] != bodies[1] {
		t.Fatalf("旧图片模型带背景与任务时上游请求体应不变\n%s\n%s", bodies[0], bodies[1])
	}
}

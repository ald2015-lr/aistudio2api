package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// GenerateContent 根数组与 generation config 末尾的 null 不再发送（照原项目 v0.3.18；v0.3.18/v0.3.19 移植评估的 T1，用户 12-10 批）的测试。
//
// trailingNullBeforeFile 是改前（main 37975fb）的编码器对 trailingNullCases 各情形的输出，由仓库外的一次性生成器写出，不随代码重新生成：
// 改后的请求在两个数组末尾补回 null 到改前的项数，必须与它逐字节相同（字段、取值、顺序都不变，只少了末尾的 null）；
// 改前末尾本来就不是 null 的情形逐字节相同。以后有意改变其中某个情形的请求时，在这份文件里对改前的字节做同样的修改
const trailingNullBeforeFile = "testdata/generate_trailing_null_before.json"

// trailingNullCase 为一种请求：kind 为 generate（Playground GenerateContent）、build（Build 代理的 JSON 请求体，复用
// encodeGenerationConfig）或 count（CountTokens，自己的编码，不经这里）；root、config 为改后 GenerateContent 根数组与 generation config
// 的项数；changed 为真时改后与改前不同（改前末尾有 null）
type trailingNullCase struct {
	name         string
	kind         string
	encode       func() ([]byte, error)
	root, config int
	changed      bool
}

// trailingNullModel 为测试用的模型名（不用真实模型名）
const trailingNullModel = "test-model"

func trailingNullText(text string) []Content {
	return []Content{{Role: RoleUser, Parts: []Part{{Text: text}}}}
}

// trailingNullCases 覆盖各类模型与请求：有无能力码 18、思考与不思考、思考参数、语音、输出模态、媒体分辨率、seed、画图配置、
// 末尾为有意发送的 0（seed 0、temperature 0）、工具、long- 各轮（官网续写与模拟续写）、Build 与 CountTokens
func trailingNullCases() []trailingNullCase {
	pointer := func(value float64) *float64 { return &value }
	integer := func(value int64) *int64 { return &value }
	topK := 40
	civic := GenerationDefaults{MaxOutputTokens: 8192}
	plain := GenerationDefaults{MaxOutputTokens: 8192, NoEnhancedCivicAnswers: true}
	sampled := plain
	sampled.Temperature, sampled.TopP, sampled.TopK = pointer(1), pointer(0.95), &topK
	thinking := plain
	thinking.Thinking = true
	levels := plain
	levels.ThinkingLevel, levels.DefaultThinkingLevel, levels.ThinkingLevels = true, 3, []int64{1, 2, 3}
	budget := plain
	budget.ThinkingBudget = true
	image := plain
	image.ImageRoute = true
	resolution := image
	resolution.OutputResolution = true
	resolutionBudget := resolution
	resolutionBudget.ThinkingBudget = true
	official := GenerationDefaults{MaxOutputTokens: 65536, ContinuedOutputTokens: 1048576}
	officialPlain := official
	officialPlain.NoEnhancedCivicAnswers = true

	base := func() GenerateRequest {
		return GenerateRequest{Model: trailingNullModel, Contents: trailingNullText("你好")}
	}
	with := func(change func(*GenerateRequest)) GenerateRequest {
		request := base()
		change(&request)
		return request
	}
	functions := []FunctionDeclaration{{Name: "lookup", Description: "查询", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}}
	generate := func(request GenerateRequest, defaults GenerationDefaults) func() ([]byte, error) {
		return func() ([]byte, error) { return EncodeGenerateContentRequest(request, defaults, RequestContext{}) }
	}
	// long 按 long- 请求生成续写计划，round 为 0 时编码第一轮，否则编码官网续写的第 round 轮或模拟续写的下一轮
	long := func(request GenerateRequest, defaults GenerationDefaults, round int) func() ([]byte, error) {
		return func() ([]byte, error) {
			request.LongOutput = true
			if defaults.ContinuedOutputTokens > 0 {
				request.LongOutputDefaultTokens = defaults.ContinuedOutputTokens
			}
			plan, skip := newContinuationPlan(request, defaults, trailingNullModel)
			if plan == nil {
				return nil, fmt.Errorf("没有续写计划：%s", skip)
			}
			first := plan.firstRequest(request)
			switch {
			case round == 0:
				request = first
			case plan.official:
				request = plan.officialRound(request, round, fmt.Sprintf("tok-%d", round))
			default:
				request = plan.simulatedRound(first, []Part{{Text: "已经写出的正文"}}, plan.roundLimit)
				// 续写提示已由抗截断换成 ContinuationPrompt（见 prefill.go）：这里比较的是末尾 null 的处理，换回改前的提示再与改前的请求体比
				if contents := request.Contents; len(contents) > 0 && contents[len(contents)-1].Parts[0].Text == ContinuationPrompt {
					contents[len(contents)-1].Parts = []Part{{Text: PrefillContinuationPrompt}}
				}
			}
			return EncodeGenerateContentRequest(request, defaults, RequestContext{})
		}
	}
	build := func(request GenerateRequest, defaults GenerationDefaults) func() ([]byte, error) {
		return func() ([]byte, error) {
			_, body, err := EncodeBuildGenerateRequest(request, defaults, defaults.ImageRoute, false)
			return body, err
		}
	}
	count := func(request TokenCountRequest) func() ([]byte, error) {
		return func() ([]byte, error) { return EncodeCountTokensRequest(request) }
	}
	speech := func(request *GenerateRequest) {
		request.Config.SpeechConfig = &SpeechConfig{VoiceName: "Zephyr"}
		request.Config.ResponseModalities = []ResponseModality{ResponseModalityAudio}
	}
	simulated := plain
	return []trailingNullCase{
		// 普通请求：根数组以 field 11 的 1 结尾，不变；generation config 只有“不带能力码 18、不思考、没有更靠后的项”时末尾是 null
		{name: "带能力码 18", kind: "generate", encode: generate(base(), civic), root: 11, config: 14},
		{name: "不带能力码 18", kind: "generate", encode: generate(base(), plain), root: 11, config: 4, changed: true},
		{name: "不带能力码 18、采样参数与输出上限", kind: "generate", root: 11, config: 7, changed: true,
			encode: generate(with(func(request *GenerateRequest) { request.Config.MaxOutputTokens = integer(1024) }), sampled)},
		{name: "不带能力码 18、stop 与 JSON schema", kind: "generate", root: 11, config: 9, changed: true,
			encode: generate(with(func(request *GenerateRequest) {
				request.Config.StopSequences = []string{"END"}
				request.Config.ResponseMIMEType = "application/json"
				request.Config.ResponseSchema = json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
			}), plain)},
		{name: "不带能力码 18、不思考的模型带 reasoning_effort", kind: "generate", root: 11, config: 4, changed: true,
			encode: generate(with(func(request *GenerateRequest) { request.Config.ReasoningEffort = "high" }), plain)},
		{name: "不带能力码 18、不思考的模型带思考预算", kind: "generate", root: 11, config: 4, changed: true,
			encode: generate(with(func(request *GenerateRequest) { request.Config.ThinkingBudget = integer(1024) }), plain)},
		{name: "不带能力码 18、会思考的模型", kind: "generate", encode: generate(base(), thinking), root: 11, config: 17},
		{name: "不带能力码 18、思考等级", kind: "generate", root: 11, config: 17,
			encode: generate(with(func(request *GenerateRequest) { request.Config.ReasoningEffort = "low" }), levels)},
		{name: "不带能力码 18、思考预算", kind: "generate", root: 11, config: 17,
			encode: generate(with(func(request *GenerateRequest) { request.Config.ThinkingBudget = integer(1024) }), budget)},
		{name: "带能力码 18、思考等级", kind: "generate", root: 11, config: 17, encode: generate(base(), func() GenerationDefaults {
			defaults := levels
			defaults.NoEnhancedCivicAnswers = false
			return defaults
		}())},
		{name: "不带能力码 18、TTS", kind: "generate", encode: generate(with(speech), plain), root: 11, config: 16},
		{name: "带能力码 18、TTS", kind: "generate", encode: generate(with(speech), civic), root: 11, config: 16},
		{name: "不带能力码 18、输出模态", kind: "generate", root: 11, config: 15,
			encode: generate(with(func(request *GenerateRequest) {
				request.Config.ResponseModalities = []ResponseModality{ResponseModalityText}
			}), plain)},
		{name: "不带能力码 18、媒体分辨率", kind: "generate", root: 11, config: 18,
			encode: generate(with(func(request *GenerateRequest) { request.Config.MediaResolution = "MEDIA_RESOLUTION_LOW" }), plain)},
		{name: "不带能力码 18、seed", kind: "generate", root: 11, config: 19,
			encode: generate(with(func(request *GenerateRequest) { request.Config.Seed = integer(7) }), plain)},
		// 客户端有意发送的 0 不是 null，必须留在末尾（trimWireNil 只认 nil）：seed 0 本来就是最后一项，不变；
		// temperature 0（没有 top_p、top_k）后面原是一串 null，截到 temperature 为止
		{name: "不带能力码 18、seed 0", kind: "generate", root: 11, config: 19,
			encode: generate(with(func(request *GenerateRequest) { request.Config.Seed = integer(0) }), plain)},
		{name: "不带能力码 18、temperature 0", kind: "generate", root: 11, config: 5, changed: true,
			encode: generate(with(func(request *GenerateRequest) { request.Config.Temperature = pointer(0) }), plain)},
		{name: "图片模型、画图配置", kind: "generate", root: 11, config: 27,
			encode: generate(with(func(request *GenerateRequest) {
				request.Config.ImageConfig = &ImageConfig{AspectRatio: "16:9"}
				request.Config.ResponseModalities = []ResponseModality{ResponseModalityImage}
			}), image)},
		{name: "可设置分辨率的图片模型", kind: "generate", encode: generate(base(), resolution), root: 11, config: 27},
		{name: "不带能力码 18、转写", kind: "generate", root: 11, config: 32,
			encode: generate(with(func(request *GenerateRequest) {
				request.Config.TranscriptionConfig = &TranscriptionConfig{WordTimestamps: true}
			}), plain)},
		{name: "带能力码 18、系统提示与函数", kind: "generate", root: 11, config: 14,
			encode: generate(with(func(request *GenerateRequest) {
				request.System = "你是测试助手"
				request.Tools.Functions = functions
			}), civic)},
		{name: "不带能力码 18、函数", kind: "generate", root: 11, config: 4, changed: true,
			encode: generate(with(func(request *GenerateRequest) { request.Tools.Functions = functions }), plain)},
		{name: "内置工具与函数并用", kind: "generate", root: 14, config: 14,
			encode: generate(with(func(request *GenerateRequest) {
				request.Tools.Functions = functions
				request.Tools.Google = []string{"code_execution"}
			}), civic)},
		{name: "只用内置工具", kind: "generate", root: 11, config: 14,
			encode: generate(with(func(request *GenerateRequest) { request.Tools.Google = []string{"url_context"} }), civic)},
		{name: "tool_choice none", kind: "generate", root: 11, config: 14,
			encode: generate(with(func(request *GenerateRequest) {
				request.Tools.Functions = functions
				request.Tools.ToolConfig.Mode = "none"
			}), civic)},

		// long- 官网续写：第一轮省略根 field 11，根数组末尾原是一串 null，现在截到最后一项有值的字段、至少到 field 5（WAA proof）；
		// generation config 补到 46 项，以 field 46 的 1 结尾，不变；续写轮以根 field 17 的续写 token 结尾，不变
		{name: "long- 官网续写第一轮", kind: "generate", encode: long(base(), official, 0), root: 5, config: 46, changed: true},
		{name: "long- 官网续写第一轮、不带能力码 18", kind: "generate", encode: long(base(), officialPlain, 0), root: 5, config: 46, changed: true},
		{name: "long- 官网续写第一轮、系统提示", kind: "generate", root: 6, config: 46, changed: true,
			encode: long(with(func(request *GenerateRequest) { request.System = "你是测试助手" }), official, 0)},
		{name: "long- 官网续写第一轮、函数", kind: "generate", root: 7, config: 46, changed: true,
			encode: long(with(func(request *GenerateRequest) { request.Tools.Functions = functions }), official, 0)},
		{name: "long- 官网续写第一轮、tool_choice none", kind: "generate", root: 6, config: 46, changed: true,
			encode: long(with(func(request *GenerateRequest) {
				request.System = "你是测试助手"
				request.Tools.Functions = functions
				request.Tools.ToolConfig.Mode = "none"
			}), official, 0)},
		{name: "long- 官网续写第一轮、内置工具与函数并用", kind: "generate", root: 14, config: 46,
			encode: long(with(func(request *GenerateRequest) {
				request.Tools.Functions = functions
				request.Tools.Google = []string{"code_execution"}
			}), official, 0)},
		{name: "long- 官网续写第二轮", kind: "generate", encode: long(base(), official, 1), root: 17, config: 46},
		{name: "long- 官网续写第三轮、不带能力码 18", kind: "generate", encode: long(base(), officialPlain, 2), root: 17, config: 46},

		// long- 模拟续写：各轮都是普通请求的形态（根 field 11 为 1），generation config 同普通请求
		{name: "long- 模拟续写第一轮、不带能力码 18", kind: "generate", root: 11, config: 4, changed: true,
			encode: long(with(func(request *GenerateRequest) { request.LongOutputDefaultTokens = 200000 }), simulated, 0)},
		{name: "long- 模拟续写第二轮、不带能力码 18", kind: "generate", root: 11, config: 4, changed: true,
			encode: long(with(func(request *GenerateRequest) { request.LongOutputDefaultTokens = 200000 }), simulated, 1)},
		{name: "long- 模拟续写第二轮、带能力码 18", kind: "generate", root: 11, config: 14,
			encode: long(with(func(request *GenerateRequest) { request.LongOutputDefaultTokens = 200000 }), civic, 1)},

		// Build 复用 encodeGenerationConfig 做校验与取值，请求体是按字段名写的 JSON 对象，不受影响
		{name: "Build 不带能力码 18", kind: "build", encode: build(base(), plain)},
		{name: "Build 思考、seed、媒体分辨率、画图与语音", kind: "build", encode: build(with(func(request *GenerateRequest) {
			request.Config.Seed = integer(7)
			request.Config.MediaResolution = "MEDIA_RESOLUTION_HIGH"
			request.Config.ImageConfig = &ImageConfig{AspectRatio: "1:1", ImageSize: "2K"}
			request.Config.ThinkingBudget = integer(512)
		}), resolutionBudget)},
		{name: "Build TTS", kind: "build", encode: build(with(speech), plain)},
		{name: "Build 函数与系统提示", kind: "build", encode: build(with(func(request *GenerateRequest) {
			request.System = "你是测试助手"
			request.Tools.Functions = functions
		}), budget)},

		// CountTokens 有自己的编码，不经过 GenerateContent 的编码器
		{name: "CountTokens 系统提示与函数", kind: "count", encode: count(TokenCountRequest{
			Model: trailingNullModel, System: "你是测试助手", Contents: trailingNullText("你好"), Tools: Tools{Functions: functions},
		})},
		{name: "CountTokens 纯文本", kind: "count", encode: count(TokenCountRequest{Model: trailingNullModel, Contents: trailingNullText("你好")})},
	}
}

// readTrailingNullBefore 读改前的请求体：按情形名索引，值为原始字节
func readTrailingNullBefore(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(trailingNullBeforeFile)
	if err != nil {
		t.Fatal(err)
	}
	var before map[string]json.RawMessage
	if err := json.Unmarshal(data, &before); err != nil {
		t.Fatalf("解析 %s：%v", trailingNullBeforeFile, err)
	}
	return before
}

// trailingNullArray 把 JSON 数组解析成各项的原始字节
func trailingNullArray(t *testing.T, raw []byte, what string) []json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("%s 不是 JSON 数组：%v（%s）", what, err, raw)
	}
	return items
}

// padTrailingNull 在 GenerateContent 的 generation config（根数组第 4 项）与根数组末尾补 null，分别补到 config、root 项
func padTrailingNull(t *testing.T, body []byte, root, config int) []byte {
	t.Helper()
	items := trailingNullArray(t, body, "根数组")
	fields := trailingNullArray(t, items[3], "generation config")
	for len(fields) < config {
		fields = append(fields, json.RawMessage("null"))
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	items[3] = encoded
	for len(items) < root {
		items = append(items, json.RawMessage("null"))
	}
	padded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return padded
}

// TestGenerateContentTrailingNull 对每种请求核对：
//
//	(a) 改后的 GenerateContent 根数组至少 5 项（WAA proof 写在 field 5），多于 5 项时最后一项不是 null；generation config 最后一项不是 null；
//	(b) 两个数组末尾补回 null 到改前的项数，与改前逐字节相同；
//	(c) 改前末尾本来就不是 null 的情形（含 Build 与 CountTokens）逐字节相同，其余情形确实变短
func TestGenerateContentTrailingNull(t *testing.T) {
	before := readTrailingNullBefore(t)
	cases := trailingNullCases()
	if len(before) != len(cases) {
		t.Fatalf("%s 有 %d 个情形，表里有 %d 个", trailingNullBeforeFile, len(before), len(cases))
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			old, ok := before[test.name]
			if !ok {
				t.Fatalf("%s 里没有这个情形", trailingNullBeforeFile)
			}
			body, err := test.encode()
			if err != nil {
				t.Fatal(err)
			}
			if test.kind != "generate" {
				if test.changed || !bytes.Equal(body, old) {
					t.Fatalf("%s 请求体应与改前逐字节相同：\n改后 %s\n改前 %s", test.kind, body, old)
				}
				return
			}
			root := trailingNullArray(t, body, "根数组")
			if len(root) < 5 {
				t.Fatalf("根数组只有 %d 项，至少要到 field 5（WAA proof）：%s", len(root), body)
			}
			if len(root) > 5 && string(root[len(root)-1]) == "null" {
				t.Fatalf("根数组末尾还有 null：%s", body)
			}
			config := trailingNullArray(t, root[3], "generation config")
			if len(config) > 0 && string(config[len(config)-1]) == "null" {
				t.Fatalf("generation config 末尾还有 null：%s", root[3])
			}
			if len(root) != test.root || len(config) != test.config {
				t.Fatalf("根数组 %d 项、generation config %d 项，期望 %d、%d：%s", len(root), len(config), test.root, test.config, body)
			}
			oldRoot := trailingNullArray(t, old, "改前的根数组")
			oldConfig := trailingNullArray(t, oldRoot[3], "改前的 generation config")
			if len(oldRoot) < len(root) || len(oldConfig) < len(config) {
				t.Fatalf("改后比改前长：根数组 %d→%d、generation config %d→%d", len(oldRoot), len(root), len(oldConfig), len(config))
			}
			if padded := padTrailingNull(t, body, len(oldRoot), len(oldConfig)); !bytes.Equal(padded, old) {
				t.Fatalf("末尾补回 null 后与改前不同：\n补齐 %s\n改前 %s", padded, old)
			}
			if same := bytes.Equal(body, old); same == test.changed {
				t.Fatalf("改后与改前相同=%v，期望 %v：\n改后 %s\n改前 %s", same, !test.changed, body, old)
			}
		})
	}
}

// TestGenerateContentTrailingNullProofField 最短的请求（long- 官网续写第一轮、没有系统提示与工具）截到 5 项后，Worker 照常把 WAA proof
// 写进 field 5（runtime_native.go 要求根数组至少有 ProofField 项），写入后仍是 5 项、以 proof 结尾，其余各项不变
func TestGenerateContentTrailingNullProofField(t *testing.T) {
	var minimal trailingNullCase
	for _, test := range trailingNullCases() {
		if test.name == "long- 官网续写第一轮" {
			minimal = test
		}
	}
	if minimal.encode == nil {
		t.Fatal("表里没有“long- 官网续写第一轮”")
	}
	body, err := minimal.encode()
	if err != nil {
		t.Fatal(err)
	}
	worker, _ := NewStubWorkerWithHooks("a@example.com", StubWorkerHooks{Proof: func(context.Context) (string, error) { return "!proof", nil }})
	prepared, err := worker.Prepare(context.Background(), ProtectedRequest{Body: body, Prompt: "你好", ProofField: 5})
	if err != nil {
		t.Fatalf("写入 WAA proof：%v（%s）", err, body)
	}
	root := trailingNullArray(t, body, "根数组")
	got := trailingNullArray(t, prepared.Body, "写入 proof 后的根数组")
	if len(got) != 5 || string(got[4]) != `"!proof"` {
		t.Fatalf("写入 proof 后应为 5 项、以 proof 结尾：%s", prepared.Body)
	}
	for index := range 4 {
		var want, have any
		if json.Unmarshal(root[index], &want) != nil || json.Unmarshal(got[index], &have) != nil || fmt.Sprint(want) != fmt.Sprint(have) {
			t.Fatalf("第 %d 项在写入 proof 后变了：%s → %s", index+1, root[index], got[index])
		}
	}
}

// TestTrimWireNil 只去掉末尾为 nil 的项、至少保留 keep 项：末尾的 0、0.0、空串、false 与空数组是有意发送的值，不能当作 null 去掉
func TestTrimWireNil(t *testing.T) {
	for _, test := range []struct {
		name   string
		values []any
		keep   int
		want   int
	}{
		{name: "全是 nil", values: []any{nil, nil, nil}, want: 0},
		{name: "全是 nil、保留 2 项", values: []any{nil, nil, nil}, keep: 2, want: 2},
		{name: "末尾 nil 之前是整数 0", values: []any{"a", int64(0), nil, nil}, want: 2},
		{name: "末尾是浮点 0", values: []any{nil, float64(0)}, want: 2},
		{name: "末尾是空串", values: []any{nil, ""}, want: 2},
		{name: "末尾是 false", values: []any{nil, false}, want: 2},
		{name: "末尾是空数组", values: []any{nil, []any{}}, want: 2},
		{name: "末尾是空字符串切片", values: []any{nil, []string{}}, want: 2},
		{name: "keep 大于有值的项", values: []any{int64(1), nil, nil, nil, nil, nil}, keep: 5, want: 5},
		{name: "不足 keep 项不补", values: []any{int64(1), nil}, keep: 5, want: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := trimWireNil(append([]any(nil), test.values...), test.keep)
			if len(got) != test.want {
				t.Fatalf("trimWireNil(%#v, %d) 剩 %d 项，期望 %d", test.values, test.keep, len(got), test.want)
			}
			for index := range got {
				if fmt.Sprintf("%#v", got[index]) != fmt.Sprintf("%#v", test.values[index]) {
					t.Fatalf("第 %d 项变了：%#v → %#v", index+1, test.values[index], got[index])
				}
			}
		})
	}
}

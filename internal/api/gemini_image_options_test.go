package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Gemini 原生的图片背景与任务（imageConfig.background、imageConfig.task、responseFormat.image.background，见 image_options.go）：只对合并目录判为
// NB3 范围的模型解析、校验并写进图片设置，其他模型忽略并写一行说明

const (
	// imageOptionsNB3 为 NB3（能力码 102、默认 2K），imageOptionsNB3Size 为只靠默认分辨率 2K 在范围内的图片模型
	imageOptionsNB3     = "gemini-nano-banana-3"
	imageOptionsNB3Size = "golden-painter"
	// imageOptionsOld、imageOptionsText 为不在范围的旧图片模型与文本模型
	imageOptionsOld  = "golden-banana"
	imageOptionsText = "golden-text"
)

// imageOptionsModels 为测试用的合并目录
func imageOptionsModels() []aistudio.Model {
	methods := []string{"generateContent"}
	return []aistudio.Model{
		{ID: imageOptionsNB3, Methods: methods, Capabilities: map[string]bool{"image_route": true, "capability_code_102": true}, ImageDefaultSize: "2K"},
		{ID: imageOptionsNB3Size, Methods: methods, Capabilities: map[string]bool{"image_route": true}, ImageDefaultSize: "2K"},
		{ID: imageOptionsOld, Methods: methods, Capabilities: map[string]bool{"image_route": true}},
		{ID: imageOptionsText, Methods: methods, Capabilities: map[string]bool{"chat_model": true}},
	}
}

// imageOptionsCatalogService 为记下目录读取次数、可以让目录取不到的生成服务（读取在后台刷新里也可能发生，计数用原子量）
type imageOptionsCatalogService struct {
	recordingService
	err   error
	reads atomic.Int64
}

func (service *imageOptionsCatalogService) Models(context.Context) ([]aistudio.Model, error) {
	service.reads.Add(1)
	if service.err != nil {
		return nil, service.err
	}
	return service.models, nil
}

// imageOptionsApply 按 Gemini 入口的顺序整理一份请求：解析 JSON（generationConfig 部分为 config，例如 `"generationConfig":{...}`）、toGenerateRequest、
// applyImageOptions，返回整理前后的请求
func imageOptionsApply(t *testing.T, s *server, model string, config string) (before aistudio.GenerateRequest, after aistudio.GenerateRequest, err error) {
	t.Helper()
	before, after, _, err = imageOptionsApplyFormat(t, s, model, config)
	return before, after, err
}

// imageOptionsApplyFormat 同 imageOptionsApply，另返回要在本机转换的输出格式
func imageOptionsApplyFormat(t *testing.T, s *server, model string, config string) (before aistudio.GenerateRequest, after aistudio.GenerateRequest,
	format *outputImageFormat, err error) {
	t.Helper()
	var input geminiRequest
	if err := json.Unmarshal([]byte(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}],`+config+`}`), &input); err != nil {
		t.Fatalf("%s：%v", config, err)
	}
	if err := input.normalizeVariants(); err != nil {
		t.Fatalf("%s：%v", config, err)
	}
	request, err := input.toGenerateRequest("test", model)
	if err != nil {
		t.Fatalf("%s：%v", config, err)
	}
	before = request
	if request.Config.ImageConfig != nil {
		copied := *request.Config.ImageConfig
		before.Config.ImageConfig = &copied
	}
	original := request.Config.ImageConfig
	var snapshot aistudio.ImageConfig
	if original != nil {
		snapshot = *original
	}
	format, err = s.applyImageOptions(context.Background(), &request, input.GenerationConfig.imageOptions())
	if original != nil && *original != snapshot {
		t.Fatalf("%s：applyImageOptions 改动了原来的 ImageConfig：%+v", config, *original)
	}
	return before, request, format, err
}

// TestGeminiImageOptionsNB3 NB3：任务（原项目 v0.4.1 TestGeminiResponseFormatImageMIME 里与任务有关的 4 例）、背景的各种写法（大小写、BACKGROUND_ 前缀、
// BACKGROUND_UNSPECIFIED、null）、写错与类型不对时的英文报错（responseFormat.image 里写错时前缀不同）、snake_case 写法、responseFormat.image 与
// imageConfig 的合并（背景后写的优先、按字段合并，宽高比与尺寸照旧整个替换）、responseFormat 的数组与对象写法；只靠默认分辨率 2K 在范围内的
// 模型同样收下背景（发不发由所选账户的目录决定）。收下的值写进新的 ImageConfig，不改原来的；没有说明
func TestGeminiImageOptionsNB3(t *testing.T) {
	s := &server{service: modelListService{models: imageOptionsModels()}}
	image := func(aspect, size, background, task string) *aistudio.ImageConfig {
		return &aistudio.ImageConfig{AspectRatio: aspect, ImageSize: size, Background: background, Task: task}
	}
	const (
		backgroundError = "generationConfig.imageConfig: background must be auto, opaque or transparent"
		formatError     = "generationConfig.responseFormat.image: background must be auto, opaque or transparent"
		taskError       = "generationConfig.imageConfig: task must be upscale or svg_layering"
	)
	for _, test := range []struct {
		name   string
		config string
		want   *aistudio.ImageConfig
		err    string
	}{
		// 原项目的 4 例
		{"upscale task", `"generationConfig":{"imageConfig":{"task":"UPSCALE"}}`, image("", "", "", "upscale"), ""},
		{"svg_layering task", `"generationConfig":{"imageConfig":{"task":"SVG_LAYERING"}}`, image("", "", "", "svg_layering"), ""},
		{"task unspecified", `"generationConfig":{"imageConfig":{"task":"TASK_UNSPECIFIED"}}`, image("", "", "", ""), ""},
		{"invalid task", `"generationConfig":{"imageConfig":{"task":"PAINT"}}`, nil, taskError},
		// 任务的其他写法
		{"任务带空白与大小写", `"generationConfig":{"imageConfig":{"task":" Svg_Layering ","imageSize":"4K"}}`, image("", "4K", "", "svg_layering"), ""},
		{"任务 null", `"generationConfig":{"imageConfig":{"task":null,"aspectRatio":"1:1"}}`, image("1:1", "", "", ""), ""},
		{"任务是数字", `"generationConfig":{"imageConfig":{"task":7}}`, nil, taskError},
		{"任务是布尔", `"generationConfig":{"imageConfig":{"task":true}}`, nil, taskError},
		{"任务带 TASK_ 前缀", `"generationConfig":{"imageConfig":{"task":"TASK_UPSCALE"}}`, nil, taskError},
		// 背景
		{"透明", `"generationConfig":{"imageConfig":{"background":"TRANSPARENT"}}`, image("", "", "transparent", ""), ""},
		{"BACKGROUND_ 前缀", `"generationConfig":{"imageConfig":{"background":"BACKGROUND_OPAQUE","aspectRatio":"1:1"}}`, image("1:1", "", "opaque", ""), ""},
		{"小写前缀与空白", `"generationConfig":{"imageConfig":{"background":" background_auto "}}`, image("", "", "auto", ""), ""},
		{"BACKGROUND_UNSPECIFIED", `"generationConfig":{"imageConfig":{"background":"BACKGROUND_UNSPECIFIED"}}`, image("", "", "", ""), ""},
		{"背景空串", `"generationConfig":{"imageConfig":{"background":""}}`, image("", "", "", ""), ""},
		{"背景 null", `"generationConfig":{"imageConfig":{"background":null,"imageSize":"4K"}}`, image("", "4K", "", ""), ""},
		{"背景写错", `"generationConfig":{"imageConfig":{"background":"PAINT"}}`, nil, backgroundError},
		{"背景是数字", `"generationConfig":{"imageConfig":{"background":1}}`, nil, backgroundError},
		{"背景是对象", `"generationConfig":{"imageConfig":{"background":{}}}`, nil, backgroundError},
		{"背景与任务", `"generationConfig":{"imageConfig":{"background":"transparent","task":"upscale","imageSize":"4K"}}`, image("", "4K", "transparent", "upscale"), ""},
		{"背景与任务都写错先报背景", `"generationConfig":{"imageConfig":{"background":"PAINT","task":7}}`, nil, backgroundError},
		// snake_case
		{"snake_case", `"generation_config":{"image_config":{"aspect_ratio":"16:9","background":"TRANSPARENT","task":"UPSCALE"}}`,
			image("16:9", "", "transparent", "upscale"), ""},
		{"snake_case 的 responseFormat", `"generation_config":{"response_format":{"image":{"aspect_ratio":"1:1","background":"OPAQUE"}}}`,
			image("1:1", "", "opaque", ""), ""},
		// responseFormat.image
		{"responseFormat 的背景优先", `"generationConfig":{"imageConfig":{"background":"auto"},"responseFormat":{"image":{"background":"TRANSPARENT"}}}`,
			image("", "", "transparent", ""), ""},
		{"宽高比整个替换、背景按字段合并", `"generationConfig":{"imageConfig":{"aspectRatio":"16:9","background":"OPAQUE"},"responseFormat":{"image":{"aspectRatio":"1:1"}}}`,
			image("1:1", "", "opaque", ""), ""},
		{"responseFormat.image 只写背景时宽高比与尺寸照旧被整个替换", `"generationConfig":{"imageConfig":{"aspectRatio":"16:9","imageSize":"4K","background":"OPAQUE"},"responseFormat":{"image":{"background":"TRANSPARENT"}}}`,
			image("", "", "transparent", ""), ""},
		{"responseFormat 的 BACKGROUND_UNSPECIFIED 不覆盖", `"generationConfig":{"imageConfig":{"background":"OPAQUE"},"responseFormat":{"image":{"background":"BACKGROUND_UNSPECIFIED"}}}`,
			image("", "", "opaque", ""), ""},
		{"数组写法", `"generationConfig":{"responseFormat":[{"image":{"background":"TRANSPARENT"}}]}`, image("", "", "transparent", ""), ""},
		{"对象写法", `"generationConfig":{"responseFormat":{"image":{"background":"TRANSPARENT"}}}`, image("", "", "transparent", ""), ""},
		{"数组里后写的优先", `"generationConfig":{"responseFormat":[{"image":{"background":"OPAQUE"}},{"text":{"mimeType":"TEXT_PLAIN"}},{"image":{"background":"transparent"}}]}`,
			image("", "", "transparent", ""), ""},
		{"responseFormat 写错", `"generationConfig":{"imageConfig":{"background":"auto"},"responseFormat":{"image":{"background":"glass"}}}`, nil, formatError},
		{"responseFormat 前面写错也报", `"generationConfig":{"responseFormat":[{"image":{"background":"glass"}},{"image":{"background":"opaque"}}]}`, nil, formatError},
		{"responseFormat 的背景是数字", `"generationConfig":{"responseFormat":{"image":{"background":1}}}`, nil, formatError},
		{"responseFormat 的背景是对象", `"generationConfig":{"responseFormat":[{"image":{"background":{}}}]}`, nil, formatError},
		{"responseFormat 的背景是布尔", `"generationConfig":{"responseFormat":{"image":{"background":true}}}`, nil, formatError},
		{"responseFormat.image 不认 task", `"generationConfig":{"responseFormat":{"image":{"task":"UPSCALE","imageSize":"IMAGE_SIZE_FOUR_K"}}}`,
			image("", "4K", "", ""), ""},
	} {
		for _, model := range []string{imageOptionsNB3, imageOptionsNB3Size} {
			_, request, err := imageOptionsApply(t, s, model, test.config)
			if test.err != "" {
				if err == nil || err.Error() != test.err {
					t.Fatalf("%s（%s）：错误 = %v，期望 %q", test.name, model, err, test.err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s（%s）：%v", test.name, model, err)
			}
			if !reflect.DeepEqual(request.Config.ImageConfig, test.want) {
				t.Fatalf("%s（%s）：ImageConfig = %+v，期望 %+v", test.name, model, request.Config.ImageConfig, test.want)
			}
			if len(request.Notes) != 0 {
				t.Fatalf("%s（%s）：NB3 不应写说明：%q", test.name, model, request.Notes)
			}
		}
	}
}

// TestGeminiImageOptionsOutsideScope 不在 NB3 范围的旧图片模型、文本模型、目录里查不到的模型与目录取不到时：不解析、不报错（写错的值与类型不对的
// 写法也一样），发给生成服务的请求与不带这些字段时相同，请求说明写一行（列出写了值的字段与模型）。没写任何新字段（含都为 null）时不读目录、
// 不写说明
func TestGeminiImageOptionsOutsideScope(t *testing.T) {
	healthy := &imageOptionsCatalogService{}
	healthy.models = imageOptionsModels()
	broken := &imageOptionsCatalogService{err: errors.New("目录取不到")}
	for _, test := range []struct {
		name    string
		service *imageOptionsCatalogService
		model   string
		label   string // 说明里的模型名
	}{
		{"旧图片模型", healthy, imageOptionsOld, imageOptionsOld},
		{"文本模型", healthy, imageOptionsText, imageOptionsText},
		{"目录里查不到", healthy, "gemini-nano-banana-9", "gemini-nano-banana-9"},
		{"目录取不到", broken, imageOptionsNB3, imageOptionsNB3},
	} {
		s := &server{service: test.service}
		for _, config := range []struct {
			with, without, fields string
		}{
			{`"generationConfig":{"imageConfig":{"aspectRatio":"16:9","background":"TRANSPARENT","task":"UPSCALE"}}`,
				`"generationConfig":{"imageConfig":{"aspectRatio":"16:9"}}`,
				"generationConfig.imageConfig.background、generationConfig.imageConfig.task"},
			{`"generationConfig":{"imageConfig":{"background":"PAINT","task":7}}`, `"generationConfig":{"imageConfig":{}}`,
				"generationConfig.imageConfig.background、generationConfig.imageConfig.task"},
			{`"generationConfig":{"imageConfig":{"task":{"x":1}}}`, `"generationConfig":{"imageConfig":{}}`, "generationConfig.imageConfig.task"},
			{`"generationConfig":{"imageConfig":{"background":"auto"},"responseFormat":[{"image":{"aspectRatio":"1:1","background":"glass"}}]}`,
				`"generationConfig":{"responseFormat":[{"image":{"aspectRatio":"1:1"}}]}`,
				"generationConfig.imageConfig.background、generationConfig.responseFormat.image.background"},
			{`"generationConfig":{"responseFormat":{"image":{"background":"OPAQUE"}}}`, `"generationConfig":{"responseFormat":{"image":{}}}`,
				"generationConfig.responseFormat.image.background"},
			// responseFormat.image.background 写成不是字符串的值：同样按原文收下，不因类型报错
			{`"generationConfig":{"responseFormat":[{"image":{"aspectRatio":"1:1","background":1}}]}`,
				`"generationConfig":{"responseFormat":[{"image":{"aspectRatio":"1:1"}}]}`, "generationConfig.responseFormat.image.background"},
			{`"generationConfig":{"responseFormat":{"image":{"background":{}}}}`, `"generationConfig":{"responseFormat":{"image":{}}}`,
				"generationConfig.responseFormat.image.background"},
			{`"generationConfig":{"responseFormat":{"image":{"imageSize":"2K","background":true}}}`, `"generationConfig":{"responseFormat":{"image":{"imageSize":"2K"}}}`,
				"generationConfig.responseFormat.image.background"},
			{`"generation_config":{"image_config":{"aspect_ratio":"16:9","background":"TRANSPARENT","task":"UPSCALE"}}`,
				`"generation_config":{"image_config":{"aspect_ratio":"16:9"}}`,
				"generationConfig.imageConfig.background、generationConfig.imageConfig.task"},
		} {
			_, with, err := imageOptionsApply(t, s, test.model, config.with)
			if err != nil {
				t.Fatalf("%s：不在范围不应报错：%s：%v", test.name, config.with, err)
			}
			_, without, _ := imageOptionsApply(t, s, test.model, config.without)
			want := imageOptionsIgnoredNote(strings.Split(config.fields, "、"), test.label)
			if len(with.Notes) != 1 || with.Notes[0] != want {
				t.Fatalf("%s：说明 = %q，期望一行 %q", test.name, with.Notes, want)
			}
			with.Notes = nil
			if !reflect.DeepEqual(with, without) {
				t.Fatalf("%s：%s\n发给生成服务的请求 %+v\n不带这些字段时 %+v", test.name, config.with, with.Config.ImageConfig, without.Config.ImageConfig)
			}
		}
	}
	// 不在范围时宽高比与尺寸照旧由 responseFormat.image 整个替换（与原先相同）
	if _, request, err := imageOptionsApply(t, &server{service: healthy}, imageOptionsOld,
		`"generationConfig":{"imageConfig":{"aspectRatio":"16:9","imageSize":"4K"},"responseFormat":{"image":{"background":"OPAQUE"}}}`); err != nil ||
		!reflect.DeepEqual(request.Config.ImageConfig, &aistudio.ImageConfig{}) {
		t.Fatalf("responseFormat.image 应整个替换 imageConfig 的宽高比与尺寸：%+v %v", request.Config.ImageConfig, err)
	}
	if note := imageOptionsIgnoredNote([]string{"generationConfig.imageConfig.background"}, imageOptionsOld); note !=
		"generationConfig.imageConfig.background 只对 Nano Banana 3 这类图片模型生效（golden-banana 不在范围内），已忽略" {
		t.Fatalf("说明原文 = %q", note)
	}

	// 没写任何新字段：不读目录、不写说明，请求不变
	quiet := &imageOptionsCatalogService{}
	quiet.models = imageOptionsModels()
	s := &server{service: quiet}
	for _, config := range []string{
		`"generationConfig":{"imageConfig":{"aspectRatio":"16:9","imageSize":"auto"}}`,
		`"generationConfig":{"imageConfig":{"background":null,"task":null},"responseFormat":{"image":{"background":null}}}`,
		`"generationConfig":{"responseFormat":[{"image":{"aspectRatio":"1:1"}},{"text":{"mimeType":"TEXT_PLAIN"}}]}`,
		`"generationConfig":{"temperature":0.5}`,
	} {
		before, after, err := imageOptionsApply(t, s, imageOptionsNB3, config)
		if err != nil || !reflect.DeepEqual(before, after) || len(after.Notes) != 0 {
			t.Fatalf("%s：没写新字段时请求应不变：%v %+v", config, err, after)
		}
	}
	if reads := quiet.reads.Load(); reads != 0 {
		t.Fatalf("没写新字段时不应读目录，读了 %d 次", reads)
	}
}

// TestGeminiImageOptionsHTTP 经 Gemini 入口：generateContent 与 streamGenerateContent 对 NB3 收下背景与任务、写进发给生成服务的图片设置；
// 写错时 400、英文文案（不回显客户端的值，含禁词的写法同样不带禁词），不调用生成服务；旧图片模型写同样的值（含写错的）照常生成，发出的请求
// 与不带这些字段时相同（除说明）；countTokens 不看这些字段，写错也照常计数
func TestGeminiImageOptionsHTTP(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	body := func(config string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{` + config + `}}`
	}
	paths := func(model string) []string {
		return []string{"/v1beta/models/" + model + ":generateContent", "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"}
	}
	for _, path := range paths(imageOptionsNB3) {
		service.last = nil
		recorder := postJSON(t, handler, path, body(`"imageConfig":{"aspectRatio":"16:9","background":"TRANSPARENT","task":"svg_layering"}`), nil)
		want := &aistudio.ImageConfig{AspectRatio: "16:9", Background: "transparent", Task: "svg_layering"}
		if recorder.Code != http.StatusOK || service.last == nil || !reflect.DeepEqual(service.last.Config.ImageConfig, want) || len(service.last.Notes) != 0 {
			t.Fatalf("%s：%d %s %+v", path, recorder.Code, recorder.Body.String(), service.last)
		}
	}

	// 写错：400，文案固定、不带客户端的值与禁词
	for _, test := range []struct {
		config  string
		message string
	}{
		{`"imageConfig":{"background":"PAINT"}`, "generationConfig.imageConfig: background must be auto, opaque or transparent"},
		{`"imageConfig":{"background":"forbidden"}`, "generationConfig.imageConfig: background must be auto, opaque or transparent"},
		{`"imageConfig":{"task":7}`, "generationConfig.imageConfig: task must be upscale or svg_layering"},
		{`"imageConfig":{"task":"quota"}`, "generationConfig.imageConfig: task must be upscale or svg_layering"},
		{`"responseFormat":{"image":{"background":"permission denied"}}`, "generationConfig.responseFormat.image: background must be auto, opaque or transparent"},
	} {
		for _, path := range paths(imageOptionsNB3) {
			service.last = nil
			recorder := postJSON(t, handler, path, body(test.config), nil)
			var response struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
					Status  string `json:"status"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest ||
				response.Error.Message != test.message || response.Error.Status != "INVALID_ARGUMENT" || service.last != nil {
				t.Fatalf("%s %s：%d %s（生成服务被调用：%v）", path, test.config, recorder.Code, recorder.Body.String(), service.last != nil)
			}
			lower := strings.ToLower(response.Error.Message)
			for _, keyword := range overloadRelayKeywords {
				if strings.Contains(lower, keyword) {
					t.Fatalf("%s：文案带中转禁用关键词 %q：%s", test.config, keyword, response.Error.Message)
				}
			}
		}
	}

	// 旧图片模型：写同样的值（含写错的）照常生成，与不带这些字段时相同，说明一行
	for _, path := range paths(imageOptionsOld) {
		service.last = nil
		if recorder := postJSON(t, handler, path, body(`"imageConfig":{"aspectRatio":"16:9"}`), nil); recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", path, recorder.Code, recorder.Body.String())
		}
		plain := *service.last
		service.last = nil
		recorder := postJSON(t, handler, path, body(`"imageConfig":{"aspectRatio":"16:9","background":"forbidden","task":"UPSCALE"}`), nil)
		if recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：旧图片模型不应报错：%d %s", path, recorder.Code, recorder.Body.String())
		}
		with := *service.last
		if len(with.Notes) != 1 || !strings.Contains(with.Notes[0], "（"+imageOptionsOld+" 不在范围内），已忽略") {
			t.Fatalf("%s：说明 = %q", path, with.Notes)
		}
		with.Notes, with.ID, plain.ID = nil, "", ""
		if !reflect.DeepEqual(with, plain) {
			t.Fatalf("%s：旧图片模型发给生成服务的请求应与不带这些字段时相同\n%+v\n%+v", path, with, plain)
		}
	}

	// countTokens：写错也照常计数
	service.counted = nil
	if recorder := postJSON(t, handler, "/v1beta/models/"+imageOptionsNB3+":countTokens", body(`"imageConfig":{"background":"PAINT","task":7}`), nil); recorder.Code != http.StatusOK ||
		service.counted == nil {
		t.Fatalf("countTokens：%d %s", recorder.Code, recorder.Body.String())
	}
}

// TestGeminiImageConfigDecodeErrors imageConfig 与 responseFormat.image 写成不是对象（或其中的宽高比类型不对）时，所有模型照旧 400，文案与
// 0d4e240 逐字节相同（在 0d4e240 的副本里经同一入口跑出的原文；文案带 Go 类型名，两处必须照旧共用 geminiImageConfig）；新字段写成不是字符串的值时
// 不因类型报错（不在范围照常生成，NB3 为背景写错的 400）
func TestGeminiImageConfigDecodeErrors(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	body := func(config string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{` + config + `}}`
	}
	type geminiErrorBody struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	for _, test := range []struct{ config, message string }{
		{`"responseFormat":{"image":"x"}`, "json: cannot unmarshal string into Go struct field geminiGenerationConfig.generationConfig.responseFormat.image of type api.geminiImageConfig"},
		{`"responseFormat":[{"image":1}]`, "json: cannot unmarshal number into Go struct field geminiGenerationConfig.generationConfig.responseFormat.image of type api.geminiImageConfig"},
		{`"responseFormat":{"image":{"aspectRatio":1}}`, "json: cannot unmarshal number into Go struct field geminiGenerationConfig.generationConfig.responseFormat.image.aspectRatio of type string"},
		{`"imageConfig":{"aspectRatio":1}`, "json: cannot unmarshal number into Go struct field geminiImageConfig.generationConfig.imageConfig.aspectRatio of type string"},
		{`"imageConfig":"x"`, "json: cannot unmarshal string into Go struct field geminiGenerationConfig.generationConfig.imageConfig of type api.geminiImageConfig"},
	} {
		for _, model := range []string{imageOptionsText, imageOptionsOld, imageOptionsNB3} {
			service.last = nil
			recorder := postJSON(t, handler, "/v1beta/models/"+model+":generateContent", body(test.config), nil)
			var response geminiErrorBody
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest || response.Error.Code != http.StatusBadRequest ||
				response.Error.Message != test.message || response.Error.Status != "INVALID_ARGUMENT" || service.last != nil {
				t.Fatalf("%s %s：%d %s\n期望文案 %q", model, test.config, recorder.Code, recorder.Body.String(), test.message)
			}
		}
	}

	// 新字段写成不是字符串的值：不在范围照常生成，NB3 为背景写错
	for _, value := range []string{`1`, `{}`, `true`, `[]`} {
		for _, config := range []string{`"responseFormat":{"image":{"background":` + value + `}}`, `"imageConfig":{"background":` + value + `,"task":` + value + `}`} {
			for _, model := range []string{imageOptionsText, imageOptionsOld} {
				service.last = nil
				if recorder := postJSON(t, handler, "/v1beta/models/"+model+":generateContent", body(config), nil); recorder.Code != http.StatusOK || service.last == nil {
					t.Fatalf("%s %s：不在范围不应报错：%d %s", model, config, recorder.Code, recorder.Body.String())
				}
			}
			service.last = nil
			recorder := postJSON(t, handler, "/v1beta/models/"+imageOptionsNB3+":generateContent", body(config), nil)
			var response geminiErrorBody
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest ||
				!strings.HasSuffix(response.Error.Message, ": background must be auto, opaque or transparent") || service.last != nil {
				t.Fatalf("NB3 %s：%d %s", config, recorder.Code, recorder.Body.String())
			}
		}
	}
}

// TestGeminiImageOptionsCatalogAlias 用目录别名（capability_options.aliases，不含原名）请求：生成服务按别名换成正式 ID 照常生成，协议层也按别名指向的
// 目录行判断。NB3 的别名收下背景与任务（去掉首尾空白与 models/ 后照样认），写错时 400；旧图片模型的别名照旧忽略，说明里写正式 ID，发出的请求与
// 不带这些字段时相同。别名后面再带后缀、前面带 long- 时生成服务不按别名换正式 ID，协议层同样按查不到处理（说明里写请求的名称）
func TestGeminiImageOptionsCatalogAlias(t *testing.T) {
	const (
		nb3Alias = "golden-painter-latest"
		oldAlias = "golden-banana-latest"
	)
	models := imageOptionsModels()
	models[0].CapabilityOptions = map[string][]string{"aliases": {nb3Alias}}
	models[2].CapabilityOptions = map[string][]string{"aliases": {oldAlias}}
	service := &mediaFilterService{}
	service.models = models
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	body := func(config string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{` + config + `}}`
	}
	paths := func(model string) []string {
		return []string{"/v1beta/models/" + model + ":generateContent", "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"}
	}

	// NB3 的别名：收下背景与任务，模型名照旧是别名（生成服务再换成正式 ID），没有说明
	for _, path := range paths(nb3Alias) {
		service.last = nil
		recorder := postJSON(t, handler, path, body(`"imageConfig":{"background":"TRANSPARENT","task":"UPSCALE"}`), nil)
		want := &aistudio.ImageConfig{Background: "transparent", Task: "upscale"}
		if recorder.Code != http.StatusOK || service.last == nil || service.last.Model != nb3Alias ||
			!reflect.DeepEqual(service.last.Config.ImageConfig, want) || len(service.last.Notes) != 0 {
			t.Fatalf("%s：%d %s %+v", path, recorder.Code, recorder.Body.String(), service.last)
		}
	}
	// NB3 的别名写错：400，不调用生成服务
	for _, test := range []struct{ config, message string }{
		{`"imageConfig":{"background":"PAINT"}`, "generationConfig.imageConfig: background must be auto, opaque or transparent"},
		{`"imageConfig":{"task":7}`, "generationConfig.imageConfig: task must be upscale or svg_layering"},
		{`"responseFormat":{"image":{"background":"glass"}}`, "generationConfig.responseFormat.image: background must be auto, opaque or transparent"},
	} {
		for _, path := range paths(nb3Alias) {
			service.last = nil
			recorder := postJSON(t, handler, path, body(test.config), nil)
			var response struct {
				Error struct {
					Message string `json:"message"`
					Status  string `json:"status"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest ||
				response.Error.Message != test.message || response.Error.Status != "INVALID_ARGUMENT" || service.last != nil {
				t.Fatalf("%s %s：%d %s（生成服务被调用：%v）", path, test.config, recorder.Code, recorder.Body.String(), service.last != nil)
			}
		}
	}

	// 旧图片模型的别名：照常生成，与不带这些字段时相同，说明一行（写正式 ID）
	for _, path := range paths(oldAlias) {
		service.last = nil
		if recorder := postJSON(t, handler, path, body(`"imageConfig":{"aspectRatio":"16:9"}`), nil); recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", path, recorder.Code, recorder.Body.String())
		}
		plain := *service.last
		service.last = nil
		recorder := postJSON(t, handler, path, body(`"imageConfig":{"aspectRatio":"16:9","background":"PAINT","task":"UPSCALE"}`), nil)
		if recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：旧图片模型的别名不应报错：%d %s", path, recorder.Code, recorder.Body.String())
		}
		with := *service.last
		want := imageOptionsIgnoredNote([]string{"generationConfig.imageConfig.background", "generationConfig.imageConfig.task"}, imageOptionsOld)
		if len(with.Notes) != 1 || with.Notes[0] != want {
			t.Fatalf("%s：说明 = %q，期望 %q", path, with.Notes, want)
		}
		with.Notes, with.ID, plain.ID = nil, "", ""
		if !reflect.DeepEqual(with, plain) {
			t.Fatalf("%s：旧图片模型的别名发给生成服务的请求应与不带这些字段时相同\n%+v\n%+v", path, with, plain)
		}
	}

	// 名称的其他写法（直接按 Gemini 入口的整理顺序调 applyImageOptions）
	s := &server{service: modelListService{models: models}}
	const config = `"generationConfig":{"imageConfig":{"background":"OPAQUE","task":"SVG_LAYERING"}}`
	for _, name := range []string{" " + nb3Alias + " ", "models/" + nb3Alias} {
		_, request, err := imageOptionsApply(t, s, name, config)
		if err != nil || !reflect.DeepEqual(request.Config.ImageConfig, &aistudio.ImageConfig{Background: "opaque", Task: "svg_layering"}) || len(request.Notes) != 0 {
			t.Fatalf("%q：%v %+v %q", name, err, request.Config.ImageConfig, request.Notes)
		}
	}
	for _, name := range []string{"long-" + nb3Alias, nb3Alias + "-high", "golden-painter-v0"} {
		_, request, err := imageOptionsApply(t, s, name, config)
		want := imageOptionsIgnoredNote([]string{"generationConfig.imageConfig.background", "generationConfig.imageConfig.task"}, name)
		if err != nil || request.Config.ImageConfig == nil || *request.Config.ImageConfig != (aistudio.ImageConfig{}) || len(request.Notes) != 1 || request.Notes[0] != want {
			t.Fatalf("%q：%v %+v %q", name, err, request.Config.ImageConfig, request.Notes)
		}
	}
}

// TestGeminiImageOutputFormat NB3 的输出格式（outputMimeType、outputCompressionQuality、imageOutputOptions、responseFormat.image.mimeType）：原项目
// v0.4.1 TestGeminiResponseFormatImageMIME 里其余 11 例（期望改为 outputImageFormat；invalid mime 的文案改为不回显客户端的值），另加各写法的
// 优先级、压缩质量的写法、snake_case、写错与类型不对的英文报错（含禁词的写法不带禁词，背景与任务先报）、不转换的三种情形（webp、透明背景要 JPEG、
// 8K）的说明。只写输出格式时图片设置与没写时相同（输出格式不发给上游）
func TestGeminiImageOutputFormat(t *testing.T) {
	s := &server{service: modelListService{models: imageOptionsModels()}}
	format := func(mimeType string, compression ...int) *outputImageFormat {
		result := &outputImageFormat{MIME: mimeType}
		if len(compression) > 0 {
			result.Compression = &compression[0]
		}
		return result
	}
	const (
		mimeError        = "generationConfig.imageConfig.outputMimeType must be image/png, image/jpeg or image/webp"
		optionsMIMEError = "generationConfig.imageConfig.imageOutputOptions.mimeType must be image/png, image/jpeg or image/webp"
		formatMIMEError  = "generationConfig.responseFormat.image.mimeType must be IMAGE_PNG or IMAGE_JPEG"
		qualityError     = "generationConfig.imageConfig.outputCompressionQuality must be between 0 and 100"
		optionsQuality   = "generationConfig.imageConfig.imageOutputOptions.compressionQuality must be between 0 and 100"
		optionsObject    = "generationConfig.imageConfig.imageOutputOptions must be an object"
	)
	for _, test := range []struct {
		name   string
		config string
		want   *outputImageFormat
		notes  []string
		err    string
	}{
		// 原项目的 11 例
		{"PNG", `"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, format("image/png"), nil, ""},
		{"JPEG", `"responseFormat":{"image":{"mimeType":"image_jpeg"}}`, format("image/jpeg"), nil, ""},
		{"unspecified", `"responseFormat":{"image":{"mimeType":"MIME_TYPE_UNSPECIFIED"}}`, nil, nil, ""},
		{"last mime overrides", `"responseFormat":[{"image":{"mimeType":"IMAGE_PNG"}},{"image":{"mimeType":"IMAGE_JPEG"}}]`, format("image/jpeg"), nil, ""},
		{"PNG with transparent", `"imageConfig":{"background":"TRANSPARENT"},"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, format("image/png"), nil, ""},
		{"PNG mime string", `"responseFormat":{"image":{"mimeType":"image/png"}}`, format("image/png"), nil, ""},
		{"imageOutputOptions PNG", `"imageConfig":{"imageOutputOptions":{"mimeType":"image/png"}}`, format("image/png"), nil, ""},
		{"outputMimeType JPEG", `"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":85}`, format("image/jpeg", 85), nil, ""},
		{"responseFormat overrides imageConfig mime", `"imageConfig":{"outputMimeType":"image/jpeg"},"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`,
			format("image/png"), nil, ""},
		{"invalid compression", `"imageConfig":{"outputCompressionQuality":101}`, nil, nil, qualityError},
		{"invalid mime", `"responseFormat":{"image":{"mimeType":"IMAGE_WEBP"}}`, nil, nil, formatMIMEError},
		// 优先级与写法
		{"imageOutputOptions 覆盖 outputMimeType", `"imageConfig":{"outputMimeType":"image/png","imageOutputOptions":{"mimeType":"IMAGE_JPEG","compressionQuality":70},"outputCompressionQuality":40}`,
			format("image/jpeg", 70), nil, ""},
		{"imageOutputOptions 只写质量", `"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":40,"imageOutputOptions":{"compressionQuality":0}}`,
			format("image/jpeg", 0), nil, ""},
		{"responseFormat 的 unspecified 不覆盖", `"imageConfig":{"outputMimeType":"IMAGE_JPEG"},"responseFormat":{"image":{"mimeType":"MIME_TYPE_UNSPECIFIED"}}`,
			format("image/jpeg"), nil, ""},
		{"大小写与空白", `"imageConfig":{"outputMimeType":" Image/JPEG "}`, format("image/jpeg"), nil, ""},
		{"空串与 null", `"imageConfig":{"outputMimeType":"","outputCompressionQuality":null,"imageOutputOptions":null},"responseFormat":{"image":{"mimeType":null}}`, nil, nil, ""},
		{"只给质量", `"imageConfig":{"outputCompressionQuality":40}`, format("", 40), nil, ""},
		{"质量写成 85.0", `"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":85.0}`, format("image/jpeg", 85), nil, ""},
		{"质量 0 与 100", `"imageConfig":{"outputCompressionQuality":0,"imageOutputOptions":{"compressionQuality":100}}`, format("", 100), nil, ""},
		{"snake_case", `"generation_config":{"image_config":{"output_mime_type":"image/jpeg","output_compression_quality":60}}`, format("image/jpeg", 60), nil, ""},
		{"snake_case 的 imageOutputOptions", `"generation_config":{"image_config":{"image_output_options":{"mime_type":"image/png"}}}`, format("image/png"), nil, ""},
		{"snake_case 的 responseFormat", `"generation_config":{"response_format":{"image":{"mime_type":"IMAGE_JPEG"}}}`, format("image/jpeg"), nil, ""},
		// 不转换的情形
		{"webp", `"imageConfig":{"outputMimeType":"image/webp","outputCompressionQuality":50}`, nil, []string{imageOutputWebPNote}, ""},
		{"imageOutputOptions 的 webp", `"imageConfig":{"imageOutputOptions":{"mimeType":"IMAGE_WEBP"}}`, nil, []string{imageOutputWebPNote}, ""},
		{"webp 被 responseFormat 覆盖", `"imageConfig":{"outputMimeType":"image/webp"},"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, format("image/png"), nil, ""},
		{"透明背景要 JPEG", `"imageConfig":{"background":"transparent","outputMimeType":"image/jpeg"}`, nil, []string{imageOutputTransparentJPEGNote}, ""},
		{"responseFormat 的透明背景要 JPEG", `"responseFormat":{"image":{"background":"TRANSPARENT","mimeType":"IMAGE_JPEG"}}`, nil, []string{imageOutputTransparentJPEGNote}, ""},
		{"不透明背景要 JPEG", `"imageConfig":{"background":"opaque","outputMimeType":"image/jpeg"}`, format("image/jpeg"), nil, ""},
		{"透明背景只给质量", `"imageConfig":{"background":"transparent","outputCompressionQuality":50}`, format("", 50), nil, ""},
		{"8K", `"imageConfig":{"imageSize":"8K","outputMimeType":"image/jpeg"}`, nil, []string{imageOutputEightKNote}, ""},
		{"8k 小写", `"imageConfig":{"imageSize":"8k","outputCompressionQuality":30}`, nil, []string{imageOutputEightKNote}, ""},
		{"8K 枚举名", `"responseFormat":{"image":{"imageSize":"IMAGE_SIZE_EIGHT_K","mimeType":"IMAGE_PNG"}}`, nil, []string{imageOutputEightKNote}, ""},
		{"4K 照常", `"imageConfig":{"imageSize":"4K","outputMimeType":"image/png"}`, format("image/png"), nil, ""},
		// 写错与类型不对
		{"带禁词的 MIME", `"imageConfig":{"outputMimeType":"image/forbidden"}`, nil, nil, mimeError},
		{"MIME 是数字", `"imageConfig":{"outputMimeType":7}`, nil, nil, mimeError},
		{"GIF", `"imageConfig":{"outputMimeType":"IMAGE_GIF"}`, nil, nil, mimeError},
		{"image/jpg 不认", `"imageConfig":{"outputMimeType":"image/jpg"}`, nil, nil, mimeError},
		{"imageOutputOptions 的 MIME 写错", `"imageConfig":{"imageOutputOptions":{"mimeType":"quota"}}`, nil, nil, optionsMIMEError},
		{"responseFormat 的 GIF", `"responseFormat":{"image":{"mimeType":"IMAGE_GIF"}}`, nil, nil, formatMIMEError},
		{"responseFormat 前面写错也报", `"responseFormat":[{"image":{"mimeType":"image/webp"}},{"image":{"mimeType":"IMAGE_PNG"}}]`, nil, nil, formatMIMEError},
		{"质量是字符串", `"imageConfig":{"outputCompressionQuality":"85"}`, nil, nil, qualityError},
		{"质量有小数", `"imageConfig":{"outputCompressionQuality":85.5}`, nil, nil, qualityError},
		{"质量为负", `"imageConfig":{"outputCompressionQuality":-1}`, nil, nil, qualityError},
		{"imageOutputOptions 的质量写错", `"imageConfig":{"imageOutputOptions":{"compressionQuality":300}}`, nil, nil, optionsQuality},
		{"imageOutputOptions 不是对象", `"imageConfig":{"imageOutputOptions":"x"}`, nil, nil, optionsObject},
		{"imageOutputOptions 是数组", `"imageConfig":{"imageOutputOptions":[]}`, nil, nil, optionsObject},
		{"先报 MIME 再报质量", `"imageConfig":{"outputMimeType":"x","outputCompressionQuality":101}`, nil, nil, mimeError},
		{"背景先报", `"imageConfig":{"background":"PAINT","outputMimeType":"x"}`, nil, nil, "generationConfig.imageConfig: background must be auto, opaque or transparent"},
		{"任务先报", `"imageConfig":{"task":7,"outputCompressionQuality":101}`, nil, nil, "generationConfig.imageConfig: task must be upscale or svg_layering"},
	} {
		config := test.config
		if !strings.HasPrefix(config, `"generation_config"`) {
			config = `"generationConfig":{` + config + `}`
		}
		for _, model := range []string{imageOptionsNB3, imageOptionsNB3Size} {
			before, request, got, err := imageOptionsApplyFormat(t, s, model, config)
			if test.err != "" {
				if err == nil || err.Error() != test.err || got != nil {
					t.Fatalf("%s（%s）：错误 = %v，期望 %q", test.name, model, err, test.err)
				}
				expectNoRelayKeywords(t, test.name, err.Error())
				continue
			}
			if err != nil {
				t.Fatalf("%s（%s）：%v", test.name, model, err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("%s（%s）：输出格式 = %+v，期望 %+v", test.name, model, got, test.want)
			}
			if !slices.Equal(request.Notes, test.notes) {
				t.Fatalf("%s（%s）：说明 %q，期望 %q", test.name, model, request.Notes, test.notes)
			}
			// 输出格式不进图片设置：没写背景与任务时与整理前相同
			if !strings.Contains(config, "background") && !reflect.DeepEqual(before.Config.ImageConfig, request.Config.ImageConfig) {
				t.Fatalf("%s（%s）：图片设置不应因输出格式改变：%+v → %+v", test.name, model, before.Config.ImageConfig, request.Config.ImageConfig)
			}
		}
	}
	for note, want := range map[string]string{
		imageOutputWebPNote:            "webp 不在本机转换（不引入新库），按模型原样返回",
		imageOutputTransparentJPEGNote: "透明背景不转成 JPEG，按模型原样返回",
		imageOutputEightKNote:          "8K 图片不在本机转换，按模型原样返回",
	} {
		if note != want {
			t.Fatalf("说明原文 = %q，期望 %q", note, want)
		}
	}
}

// TestGeminiImageOutputFormatOutsideScope 不在 NB3 范围的旧图片模型、文本模型、目录里查不到的模型与目录取不到时：输出格式不解析、不报错（写错与
// 类型不对也一样）、不转换，发给生成服务的请求与不写时相同，说明一行（与背景、任务同时写时各一行）；只写了 null、空对象时不读目录、不写说明
func TestGeminiImageOutputFormatOutsideScope(t *testing.T) {
	healthy := &imageOptionsCatalogService{}
	healthy.models = imageOptionsModels()
	broken := &imageOptionsCatalogService{err: errors.New("目录取不到")}
	for _, test := range []struct {
		name    string
		service *imageOptionsCatalogService
		model   string
		label   string
	}{
		{"旧图片模型", healthy, imageOptionsOld, imageOptionsOld},
		{"文本模型", healthy, imageOptionsText, imageOptionsText},
		{"目录里查不到", healthy, "gemini-nano-banana-9", "gemini-nano-banana-9"},
		{"目录取不到", broken, imageOptionsNB3, imageOptionsNB3},
	} {
		s := &server{service: test.service}
		for _, config := range []struct{ with, without, fields string }{
			{`"generationConfig":{"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":300,"imageOutputOptions":{"mimeType":"IMAGE_WEBP"}}}`,
				`"generationConfig":{"imageConfig":{}}`, ""},
			{`"generationConfig":{"responseFormat":{"image":{"mimeType":"IMAGE_GIF"}}}`, `"generationConfig":{"responseFormat":{"image":{}}}`, ""},
			{`"generationConfig":{"imageConfig":{"aspectRatio":"16:9","outputMimeType":"image/forbidden","imageOutputOptions":"x"}}`,
				`"generationConfig":{"imageConfig":{"aspectRatio":"16:9"}}`, ""},
			{`"generationConfig":{"imageConfig":{"outputCompressionQuality":{}}}`, `"generationConfig":{"imageConfig":{}}`, ""},
			{`"generationConfig":{"imageConfig":{"background":"TRANSPARENT","outputMimeType":"image/png"}}`, `"generationConfig":{"imageConfig":{}}`,
				"generationConfig.imageConfig.background"},
		} {
			_, with, format, err := imageOptionsApplyFormat(t, s, test.model, config.with)
			if err != nil || format != nil {
				t.Fatalf("%s %s：不在范围不应报错、不应转换：%v %+v", test.name, config.with, err, format)
			}
			_, without, _ := imageOptionsApply(t, s, test.model, config.without)
			want := []string{imageOutputIgnoredNote(test.label)}
			if config.fields != "" {
				want = append([]string{imageOptionsIgnoredNote(strings.Split(config.fields, "、"), test.label)}, want...)
			}
			if !slices.Equal(with.Notes, want) {
				t.Fatalf("%s %s：说明 %q，期望 %q", test.name, config.with, with.Notes, want)
			}
			with.Notes = nil
			if !reflect.DeepEqual(with, without) {
				t.Fatalf("%s %s：发给生成服务的请求应与不写时相同\n%+v\n%+v", test.name, config.with, with.Config.ImageConfig, without.Config.ImageConfig)
			}
		}
	}

	quiet := &imageOptionsCatalogService{}
	quiet.models = imageOptionsModels()
	s := &server{service: quiet}
	for _, config := range []string{
		`"generationConfig":{"imageConfig":{"outputMimeType":null,"outputCompressionQuality":null,"imageOutputOptions":{}}}`,
		`"generationConfig":{"imageConfig":{"imageOutputOptions":{"mimeType":null}},"responseFormat":[{"image":{"mimeType":null}}]}`,
	} {
		before, after, format, err := imageOptionsApplyFormat(t, s, imageOptionsNB3, config)
		if err != nil || format != nil || !reflect.DeepEqual(before, after) || len(after.Notes) != 0 {
			t.Fatalf("%s：没写输出格式时请求应不变：%v %+v", config, err, after)
		}
	}
	if reads := quiet.reads.Load(); reads != 0 {
		t.Fatalf("没写输出格式时不应读目录，读了 %d 次", reads)
	}
}

// TestGeminiImageOutputFormatHTTP 经 Gemini 入口（generateContent 与 streamGenerateContent）：NB3 写错输出格式时 400、英文文案（不回显客户端的值、
// 不含禁词），不调用生成服务；新字段写成不是字符串的值时文本模型与旧图片模型照常生成（解码不因类型报错，与原先忽略未知字段相同）；countTokens
// 写错也照常计数
func TestGeminiImageOutputFormatHTTP(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	body := func(config string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{` + config + `}}`
	}
	paths := func(model string) []string {
		return []string{"/v1beta/models/" + model + ":generateContent", "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"}
	}
	for _, test := range []struct{ config, message string }{
		{`"responseFormat":{"image":{"mimeType":"IMAGE_WEBP"}}`, "generationConfig.responseFormat.image.mimeType must be IMAGE_PNG or IMAGE_JPEG"},
		{`"imageConfig":{"outputCompressionQuality":101}`, "generationConfig.imageConfig.outputCompressionQuality must be between 0 and 100"},
		{`"imageConfig":{"outputMimeType":"image/forbidden"}`, "generationConfig.imageConfig.outputMimeType must be image/png, image/jpeg or image/webp"},
		{`"imageConfig":{"imageOutputOptions":{"mimeType":"permission denied"}}`,
			"generationConfig.imageConfig.imageOutputOptions.mimeType must be image/png, image/jpeg or image/webp"},
		{`"imageConfig":{"imageOutputOptions":"quota"}`, "generationConfig.imageConfig.imageOutputOptions must be an object"},
	} {
		for _, path := range paths(imageOptionsNB3) {
			service.last = nil
			recorder := postJSON(t, handler, path, body(test.config), nil)
			var response struct {
				Error struct {
					Message string `json:"message"`
					Status  string `json:"status"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest ||
				response.Error.Message != test.message || response.Error.Status != "INVALID_ARGUMENT" || service.last != nil {
				t.Fatalf("%s %s：%d %s（生成服务被调用：%v）", path, test.config, recorder.Code, recorder.Body.String(), service.last != nil)
			}
			expectNoRelayKeywords(t, test.config, recorder.Body.String())
		}
	}
	for _, config := range []string{
		`"imageConfig":{"outputMimeType":1,"outputCompressionQuality":"x","imageOutputOptions":7}`,
		`"responseFormat":{"image":{"mimeType":{}}}`,
		`"responseFormat":[{"image":{"mimeType":["IMAGE_PNG"]}}]`,
	} {
		for _, model := range []string{imageOptionsText, imageOptionsOld} {
			for _, path := range paths(model) {
				service.last = nil
				if recorder := postJSON(t, handler, path, body(config), nil); recorder.Code != http.StatusOK || service.last == nil ||
					len(service.last.Notes) != 1 || service.last.Notes[0] != imageOutputIgnoredNote(model) {
					t.Fatalf("%s %s：不在范围不应报错：%d %s %+v", path, config, recorder.Code, recorder.Body.String(), service.last)
				}
			}
		}
		service.counted = nil
		if recorder := postJSON(t, handler, "/v1beta/models/"+imageOptionsNB3+":countTokens", body(config), nil); recorder.Code != http.StatusOK || service.counted == nil {
			t.Fatalf("countTokens %s：%d %s", config, recorder.Code, recorder.Body.String())
		}
	}
}

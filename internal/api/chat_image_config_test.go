package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Chat 顶层 image_config（见 image_options.go 的 applyChatImageConfig）：不是图片模型时丢掉（发出的请求与没写时相同），不在 NB3 范围的
// 图片模型只取宽高比与分辨率，NB3 范围全部校验

const (
	// chatImageSpeech、chatImageOmni、chatImageVeo、chatImageVideo 为不是图片模型的语音模型、Omni、Veo 与同时带图片与视频路由的模型
	chatImageSpeech = "golden-voice-tts"
	chatImageOmni   = "golden-omni"
	chatImageVeo    = "golden-veo"
	chatImageVideo  = "golden-banana-video"
)

// chatImageConfigModels 为测试用的合并目录：NB3、只靠默认分辨率 2K 在范围内的图片模型、旧图片模型、文本模型（同 imageOptionsModels），另加
// 语音模型、能输出视频的 Omni、Veo 与带视频路由的图片模型
func chatImageConfigModels() []aistudio.Model {
	methods := []string{"generateContent"}
	return append(imageOptionsModels(),
		aistudio.Model{ID: chatImageSpeech, Methods: methods, Capabilities: map[string]bool{"speech_route": true}},
		aistudio.Model{
			ID: chatImageOmni, Methods: methods, Capabilities: map[string]bool{"chat_model": true, "thinking": true, "interactions_api": true},
			CapabilityOptions: map[string][]string{"video_output_resolutions": {"720p"}, "video_tasks": {"text_to_video"}},
		},
		aistudio.Model{ID: chatImageVeo, Methods: []string{"predictLongRunning"}, Capabilities: map[string]bool{"video_route": true}},
		aistudio.Model{ID: chatImageVideo, Methods: methods, Capabilities: map[string]bool{"image_route": true, "video_route": true, "capability_code_102": true}},
	)
}

// chatImageApply 按 Chat 入口的顺序整理一份请求：解析 JSON（image_config 原文为 config，空串为不写）、toGenerateRequest、applyImageOptions
func chatImageApply(t *testing.T, s *server, model string, config string) (aistudio.GenerateRequest, error) {
	t.Helper()
	request, _, err := chatImageApplyFormat(t, s, model, config)
	return request, err
}

// chatImageApplyFormat 同 chatImageApply，另返回要在本机转换的输出格式
func chatImageApplyFormat(t *testing.T, s *server, model string, config string) (aistudio.GenerateRequest, *outputImageFormat, error) {
	t.Helper()
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"draw"}]`
	if config != "" {
		body += `,"image_config":` + config
	}
	var input chatRequest
	if err := json.Unmarshal([]byte(body+`}`), &input); err != nil {
		t.Fatalf("%s：%v", config, err)
	}
	request, err := input.toGenerateRequest("test")
	if err != nil {
		t.Fatalf("%s：%v", config, err)
	}
	format, err := s.applyImageOptions(context.Background(), &request, imageRequestOptions{field: chatImageConfigField, chat: input.imageSources()})
	return request, format, err
}

// chatImage 返回 Chat 写进的图片设置（FromChat 为真；image_size 为 auto 时 ChatSizeAuto 为真）
func chatImage(aspect, size, background, task string) *aistudio.ImageConfig {
	return &aistudio.ImageConfig{
		AspectRatio: aspect, ImageSize: size, Background: background, Task: task,
		FromChat: true, ChatSizeAuto: strings.EqualFold(size, "auto"),
	}
}

// TestChatImageConfigNB3 NB3 范围（能力码 102 与只靠默认分辨率 2K 的两种）：宽高比、分辨率、背景与任务都收下（4k 换成 4K、auto 标上
// ChatSizeAuto、像素尺寸原样），取到的值都为空时不建图片设置；写错与类型不对时英文报错（文案不回显客户端的值）；只写 output_format、
// output_compression 时不建图片设置、没有说明（输出格式见 TestChatImageOutputFormat）
func TestChatImageConfigNB3(t *testing.T) {
	s := &server{service: modelListService{models: chatImageConfigModels()}}
	const (
		objectError     = "image_config must be an object"
		aspectError     = "image_config.aspect_ratio must be a string"
		sizeError       = "image_config.image_size must be a string"
		backgroundError = "image_config.background must be auto, opaque or transparent"
		taskError       = "image_config.task must be upscale or svg_layering"
	)
	for _, test := range []struct {
		name   string
		config string
		want   *aistudio.ImageConfig
		notes  []string
		err    string
	}{
		{"宽高比、分辨率与背景", `{"aspect_ratio":"16:9","image_size":"4k","background":"transparent"}`, chatImage("16:9", "4K", "transparent", ""), nil, ""},
		{"分层 SVG", `{"task":"svg_layering"}`, chatImage("", "", "", "svg_layering"), nil, ""},
		{"放大与不透明背景", `{"background":"BACKGROUND_OPAQUE","task":"UPSCALE","image_size":"2K"}`, chatImage("", "2K", "opaque", "upscale"), nil, ""},
		{"auto", `{"image_size":"auto"}`, chatImage("", "auto", "", ""), nil, ""},
		{"AUTO 带空白", `{"image_size":" AUTO ","aspect_ratio":"1:1"}`, chatImage("1:1", "AUTO", "", ""), nil, ""},
		{"1k", `{"image_size":"1k"}`, chatImage("", "1K", "", ""), nil, ""},
		{"512 带空白", `{"image_size":" 512 "}`, chatImage("", "512", "", ""), nil, ""},
		{"8k", `{"image_size":"8k"}`, chatImage("", "8K", "", ""), nil, ""},
		{"像素尺寸原样", `{"image_size":"768x512"}`, chatImage("", "768x512", "", ""), nil, ""},
		{"宽高比去空白", `{"aspect_ratio":" 9:16 "}`, chatImage("9:16", "", "", ""), nil, ""},
		{"空对象", `{}`, nil, nil, ""},
		{"全为 null、空串与枚举零值", `{"aspect_ratio":null,"image_size":"","background":"BACKGROUND_UNSPECIFIED","task":"TASK_UNSPECIFIED"}`, nil, nil, ""},
		{"其他键忽略", `{"quality":"high","n":2,"Aspect":"1:1"}`, nil, nil, ""},
		{"只写输出格式", `{"output_format":"jpeg"}`, nil, nil, ""},
		{"宽高比与压缩质量", `{"aspect_ratio":"1:1","output_compression":50}`, chatImage("1:1", "", "", ""), nil, ""},
		{"输出格式为 null", `{"output_format":null,"output_compression":null}`, nil, nil, ""},
		// 写错与类型不对
		{"不是对象（字符串）", `"x"`, nil, nil, objectError},
		{"不是对象（数组）", `[]`, nil, nil, objectError},
		{"不是对象（数字）", `1`, nil, nil, objectError},
		{"不是对象（布尔）", `true`, nil, nil, objectError},
		{"宽高比是数字", `{"aspect_ratio":1}`, nil, nil, aspectError},
		{"宽高比是对象", `{"aspect_ratio":{}}`, nil, nil, aspectError},
		{"分辨率是数字", `{"image_size":4}`, nil, nil, sizeError},
		{"分辨率是数组", `{"image_size":["4K"]}`, nil, nil, sizeError},
		{"背景写错", `{"background":"glass"}`, nil, nil, backgroundError},
		{"背景是数字", `{"background":1}`, nil, nil, backgroundError},
		{"背景带禁词", `{"background":"forbidden"}`, nil, nil, backgroundError},
		{"任务写错", `{"task":"paint"}`, nil, nil, taskError},
		{"任务是数字", `{"task":7}`, nil, nil, taskError},
		{"任务带禁词", `{"task":"quota"}`, nil, nil, taskError},
		{"先报宽高比", `{"aspect_ratio":1,"image_size":2,"background":"glass","task":7}`, nil, nil, aspectError},
		{"再报分辨率", `{"image_size":2,"background":"glass","task":7}`, nil, nil, sizeError},
		{"再报背景", `{"background":"glass","task":7,"output_format":"x"}`, nil, nil, backgroundError},
	} {
		for _, model := range []string{imageOptionsNB3, imageOptionsNB3Size} {
			request, err := chatImageApply(t, s, model, test.config)
			if test.err != "" {
				if err == nil || err.Error() != test.err {
					t.Fatalf("%s（%s）：错误 = %v，期望 %q", test.name, model, err, test.err)
				}
				expectNoRelayKeywords(t, test.name, err.Error())
				continue
			}
			if err != nil {
				t.Fatalf("%s（%s）：%v", test.name, model, err)
			}
			if !reflect.DeepEqual(request.Config.ImageConfig, test.want) {
				t.Fatalf("%s（%s）：ImageConfig = %+v，期望 %+v", test.name, model, request.Config.ImageConfig, test.want)
			}
			if !slices.Equal(request.Notes, test.notes) {
				t.Fatalf("%s（%s）：说明 %q，期望 %q", test.name, model, request.Notes, test.notes)
			}
		}
	}
}

// TestChatImageConfigOldImage 不在 NB3 范围的旧图片模型：只取宽高比与分辨率（4k 换成 4K），不是字符串、空串与 auto 按没写，原文不是对象时什么也不取，
// 都不报错；背景与任务写了值时写一行说明、不发送；output_format、output_compression 写了值时另写一行说明（不在本机转换，按模型原样返回）。
// 取到的值都为空时不建图片设置
func TestChatImageConfigOldImage(t *testing.T) {
	s := &server{service: modelListService{models: chatImageConfigModels()}}
	for _, test := range []struct {
		config string
		want   *aistudio.ImageConfig
		notes  []string
	}{
		{`{"aspect_ratio":"16:9","background":"transparent"}`, chatImage("16:9", "", "", ""), []string{chatImageOptionsIgnoredNote(chatImageConfigField)}},
		{`{"aspect_ratio":"16:9","image_size":"4k"}`, chatImage("16:9", "4K", "", ""), nil},
		{`{"image_size":"768x512"}`, chatImage("", "768x512", "", ""), nil},
		{`{"image_size":"auto"}`, nil, nil},
		{`{"image_size":" Auto ","aspect_ratio":"1:1"}`, chatImage("1:1", "", "", ""), nil},
		{`{"aspect_ratio":1,"image_size":true}`, nil, nil},
		{`{"aspect_ratio":1,"image_size":"2k"}`, chatImage("", "2K", "", ""), nil},
		{`{"aspect_ratio":""}`, nil, nil},
		{`"x"`, nil, nil},
		{`[1]`, nil, nil},
		{`{}`, nil, nil},
		{`{"background":"glass","task":7}`, nil, []string{chatImageOptionsIgnoredNote(chatImageConfigField)}},
		{`{"task":"upscale"}`, nil, []string{chatImageOptionsIgnoredNote(chatImageConfigField)}},
		{`{"background":null,"task":null}`, nil, nil},
		{`{"output_format":"jpeg","output_compression":300}`, nil, []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{`{"output_format":"jpeg"}`, nil, []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{`{"aspect_ratio":"1:1","output_format":"png","output_compression":50}`, chatImage("1:1", "", "", ""), []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{`{"output_format":7}`, nil, []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{`{"output_compression":"high"}`, nil, []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{`{"output_format":null,"output_compression":null}`, nil, nil},
		{`{"aspect_ratio":"16:9","background":"forbidden","task":"svg_layering","output_format":"quota"}`, chatImage("16:9", "", "", ""),
			[]string{chatImageOptionsIgnoredNote(chatImageConfigField), imageOutputIgnoredNote(imageOptionsOld)}},
	} {
		request, format, err := chatImageApplyFormat(t, s, imageOptionsOld, test.config)
		if format != nil {
			t.Fatalf("%s：旧图片模型不应在本机转换：%+v", test.config, *format)
		}
		if err != nil {
			t.Fatalf("%s：旧图片模型不应报错：%v", test.config, err)
		}
		if !reflect.DeepEqual(request.Config.ImageConfig, test.want) {
			t.Fatalf("%s：ImageConfig = %+v，期望 %+v", test.config, request.Config.ImageConfig, test.want)
		}
		if request.Config.ImageConfig != nil && request.Config.ImageConfig.ChatSizeAuto {
			t.Fatalf("%s：旧图片模型不应标 ChatSizeAuto", test.config)
		}
		if !slices.Equal(request.Notes, test.notes) {
			t.Fatalf("%s：说明 %q，期望 %q", test.config, request.Notes, test.notes)
		}
	}
	if chatImageOptionsIgnoredNote(chatImageConfigField) != "image_config.background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效" ||
		imageOutputIgnoredNote(imageOptionsOld) != "输出格式只对 Nano Banana 3 这类图片模型在本机转换（golden-banana 不在范围内），按模型原样返回" {
		t.Fatalf("说明原文：%q %q", chatImageOptionsIgnoredNote(chatImageConfigField), imageOutputIgnoredNote(imageOptionsOld))
	}
}

// chatImageNotImageConfigs 为发给不是图片模型时都要丢掉的 image_config 写法（含写错与类型不对的）
var chatImageNotImageConfigs = []string{
	`{"aspect_ratio":"16:9","image_size":"4K","background":"forbidden","task":"UPSCALE","output_format":"quota","output_compression":300}`,
	`{"aspect_ratio":"16:9","image_size":"4k","background":"transparent","task":"svg_layering"}`,
	`{"image_size":"auto"}`,
	`{"aspect_ratio":1,"image_size":[],"background":{},"task":7}`,
	`{}`,
	`"x"`,
	`[]`,
	`0`,
}

// TestChatImageConfigNotImage 经 Chat 入口（非流式与流式）发给文本模型、语音模型、Omni、Veo、带视频路由的图片模型与合并目录里查不到的模型：
// 发给生成服务的请求与不带 image_config 时相同（图片设置为 nil），请求说明写一行（模型为解析到的目录 ID，查不到时为请求的名称）；
// image_config 为 null 时不写说明
func TestChatImageConfigNotImage(t *testing.T) {
	service := &mediaFilterService{}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	send := func(model string, stream bool, config string) aistudio.GenerateRequest {
		t.Helper()
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"draw"}]`
		if stream {
			body += `,"stream":true`
		}
		if config != "" {
			body += `,"image_config":` + config
		}
		service.last = nil
		recorder := postJSON(t, handler, "/v1/chat/completions", body+`}`, nil)
		if recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s %s：不是图片模型不应报错：%d %s", model, config, recorder.Code, recorder.Body.String())
		}
		request := *service.last
		request.ID = ""
		return request
	}
	for _, test := range []struct{ model, label string }{
		{imageOptionsText, imageOptionsText},
		{" " + imageOptionsText + "-high", imageOptionsText},
		{chatImageSpeech, chatImageSpeech},
		{chatImageOmni, chatImageOmni},
		{chatImageVeo, chatImageVeo},
		{chatImageVideo, chatImageVideo},
		{"gemini-nano-banana-9", "gemini-nano-banana-9"},
	} {
		for _, stream := range []bool{false, true} {
			plain := send(test.model, stream, "")
			if plain.Config.ImageConfig != nil || len(plain.Notes) != 0 {
				t.Fatalf("%s：不带 image_config 时 %+v %q", test.model, plain.Config.ImageConfig, plain.Notes)
			}
			if with := send(test.model, stream, "null"); !reflect.DeepEqual(with, plain) {
				t.Fatalf("%s：image_config 为 null 时应与没写相同\n%+v\n%+v", test.model, with, plain)
			}
			for _, config := range chatImageNotImageConfigs {
				with := send(test.model, stream, config)
				want := chatImageConfigNotImageNote(test.label, chatImageConfigField)
				if len(with.Notes) != 1 || with.Notes[0] != want {
					t.Fatalf("%s %s：说明 %q，期望一行 %q", test.model, config, with.Notes, want)
				}
				with.Notes = nil
				if !reflect.DeepEqual(with, plain) {
					t.Fatalf("%s %s：发给生成服务的请求应与不带 image_config 时相同\n%+v\n%+v", test.model, config, with, plain)
				}
			}
		}
	}
	if note := chatImageConfigNotImageNote(imageOptionsText, chatImageConfigField); note != "image_config 只对图片模型生效（golden-text 不是图片模型），已忽略，发出的请求与没写时相同" {
		t.Fatalf("说明原文 = %q", note)
	}
}

// TestChatImageConfigCatalog 合并目录取不到时按“不是图片模型”处理（NB3 也一样）：不解析、不报错、不改请求，写一行说明；image_config 省略或为 null
// 时不读目录、不写说明
func TestChatImageConfigCatalog(t *testing.T) {
	broken := &imageOptionsCatalogService{err: errors.New("目录取不到")}
	s := &server{service: broken}
	for _, model := range []string{imageOptionsNB3, imageOptionsOld, imageOptionsText} {
		plain, _ := chatImageApply(t, s, model, "")
		for _, config := range append([]string{`{"background":"glass","task":7}`, `{"aspect_ratio":"16:9","image_size":"4K"}`}, chatImageNotImageConfigs...) {
			request, err := chatImageApply(t, s, model, config)
			want := chatImageConfigNotImageNote(model, chatImageConfigField)
			if err != nil || len(request.Notes) != 1 || request.Notes[0] != want {
				t.Fatalf("%s %s：目录取不到时应按不是图片模型处理：%v %q", model, config, err, request.Notes)
			}
			request.Notes = nil
			if !reflect.DeepEqual(request, plain) {
				t.Fatalf("%s %s：请求应与没写时相同：%+v", model, config, request.Config.ImageConfig)
			}
		}
	}

	quiet := &imageOptionsCatalogService{}
	quiet.models = chatImageConfigModels()
	s = &server{service: quiet}
	for _, config := range []string{"", "null", " null "} {
		for _, model := range []string{imageOptionsNB3, imageOptionsText} {
			input := chatRequest{Model: model, Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"draw"`)}}, ImageConfig: json.RawMessage(config)}
			if config == "" {
				input.ImageConfig = nil
			}
			request, err := input.toGenerateRequest("test")
			if err != nil {
				t.Fatal(err)
			}
			before := request
			if format, err := s.applyImageOptions(context.Background(), &request, imageRequestOptions{field: chatImageConfigField, chat: input.imageSources()}); err != nil ||
				format != nil || !reflect.DeepEqual(request, before) {
				t.Fatalf("%s %q：没写 image_config 时请求应不变：%v %+v", model, config, err, request)
			}
		}
	}
	if reads := quiet.reads.Load(); reads != 0 {
		t.Fatalf("没写 image_config 时不应读目录，读了 %d 次", reads)
	}
}

// TestChatImageConfigHTTP 经 Chat 入口（非流式与流式）：NB3 收下并写进发给生成服务的图片设置；写错时 400（OpenAI 格式，文案固定、不回显客户端的值、
// 不含中转禁用关键词），不调用生成服务；旧图片模型写错与类型不对时照常生成，只取宽高比与分辨率，写说明；用不含原名的目录别名请求 NB3 时同样生效
func TestChatImageConfigHTTP(t *testing.T) {
	models := chatImageConfigModels()
	models[0].CapabilityOptions = map[string][]string{"aliases": {"golden-painter-latest"}}
	service := &mediaFilterService{}
	service.models = models
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	body := func(model string, stream bool, config string) string {
		head := `{"model":"` + model + `",`
		if stream {
			head += `"stream":true,`
		}
		return head + `"messages":[{"role":"user","content":"draw"}],"image_config":` + config + `}`
	}
	for _, model := range []string{imageOptionsNB3, "golden-painter-latest"} {
		for _, stream := range []bool{false, true} {
			service.last = nil
			recorder := postJSON(t, handler, "/v1/chat/completions", body(model, stream, `{"aspect_ratio":"16:9","image_size":"4k","background":"transparent"}`), nil)
			want := chatImage("16:9", "4K", "transparent", "")
			if recorder.Code != http.StatusOK || service.last == nil || !reflect.DeepEqual(service.last.Config.ImageConfig, want) || len(service.last.Notes) != 0 {
				t.Fatalf("%s 流式=%v：%d %s %+v", model, stream, recorder.Code, recorder.Body.String(), service.last)
			}
		}
	}

	for _, test := range []struct{ config, message string }{
		{`"x"`, "image_config must be an object"},
		{`{"aspect_ratio":16}`, "image_config.aspect_ratio must be a string"},
		{`{"image_size":4}`, "image_config.image_size must be a string"},
		{`{"background":"glass"}`, "image_config.background must be auto, opaque or transparent"},
		{`{"background":"forbidden"}`, "image_config.background must be auto, opaque or transparent"},
		{`{"background":"permission denied"}`, "image_config.background must be auto, opaque or transparent"},
		{`{"task":"quota"}`, "image_config.task must be upscale or svg_layering"},
		{`{"task":7}`, "image_config.task must be upscale or svg_layering"},
	} {
		for _, stream := range []bool{false, true} {
			service.last = nil
			recorder := postJSON(t, handler, "/v1/chat/completions", body(imageOptionsNB3, stream, test.config), nil)
			var response struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest ||
				response.Error.Message != test.message || response.Error.Type != "invalid_request_error" || service.last != nil {
				t.Fatalf("%s 流式=%v：%d %s（生成服务被调用：%v）", test.config, stream, recorder.Code, recorder.Body.String(), service.last != nil)
			}
			expectNoRelayKeywords(t, test.config, recorder.Body.String())
		}
	}

	// 旧图片模型：写错与类型不对照常生成，只取宽高比与分辨率
	service.last = nil
	recorder := postJSON(t, handler, "/v1/chat/completions",
		body(imageOptionsOld, false, `{"aspect_ratio":"16:9","image_size":4,"background":"forbidden","task":7}`), nil)
	if recorder.Code != http.StatusOK || service.last == nil || !reflect.DeepEqual(service.last.Config.ImageConfig, chatImage("16:9", "", "", "")) ||
		!slices.Equal(service.last.Notes, []string{chatImageOptionsIgnoredNote(chatImageConfigField)}) {
		t.Fatalf("旧图片模型：%d %s %+v", recorder.Code, recorder.Body.String(), service.last)
	}
}

// TestChatRequestDecodeErrors 请求体写错时所有模型照旧 400，响应与 8e2bc71 逐字节相同（在 8e2bc71 的副本里经同一入口跑出的原文）：image_config
// 按原文收下（json.RawMessage），解码错误的文案（带 Go 类型名）不因新字段变化；image_config 写错与请求体其他地方写错同时出现时报后者
func TestChatRequestDecodeErrors(t *testing.T) {
	service := &mediaFilterService{}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	const messages = `"messages":[{"role":"user","content":"draw"}]`
	openAIError := func(message string) string {
		return `{"error":{"code":null,"message":"` + message + `","param":null,"type":"invalid_request_error"}}` + "\n"
	}
	for _, test := range []struct{ extra, body string }{
		{`"messages":"x"`, openAIError("json: cannot unmarshal string into Go struct field chatRequest.messages of type []api.chatMessage")},
		{messages + `,"temperature":"hot"`, openAIError("json: cannot unmarshal string into Go struct field chatRequest.temperature of type float64")},
		{messages + `,"video_config":"x"`, openAIError("json: cannot unmarshal string into Go struct field chatRequest.video_config of type api.videoConfigRequest")},
		{messages + `,"video_config":{"aspect_ratio":1}`,
			openAIError("json: cannot unmarshal number into Go struct field videoConfigRequest.video_config.aspect_ratio of type string")},
		{messages + `,"stream":"yes"`, openAIError("json: cannot unmarshal string into Go struct field chatRequest.stream of type bool")},
		{messages + `,"image_config":{"a":}`, openAIError("invalid character '}' looking for beginning of value")},
		{messages + `,"image_config":"x","n":"2"`, openAIError("json: cannot unmarshal string into Go struct field chatRequest.n of type int64")},
		{messages + `,"tools":{}`, openAIError("json: cannot unmarshal object into Go struct field chatRequest.tools of type []api.openAITool")},
		{messages + `,"image_config":"x","n":2`, openAIError("n must be 1")},
	} {
		for _, model := range []string{imageOptionsText, imageOptionsOld, imageOptionsNB3} {
			service.last = nil
			recorder := postJSON(t, handler, "/v1/chat/completions", `{"model":"`+model+`",`+test.extra+`}`, nil)
			if recorder.Code != http.StatusBadRequest || recorder.Body.String() != test.body || service.last != nil {
				t.Fatalf("%s %s：%d %s\n期望 %s", model, test.extra, recorder.Code, recorder.Body.String(), test.body)
			}
		}
	}
}

// TestChatImageOutputFormat NB3 范围的 image_config.output_format、output_compression：png、jpeg、jpg、webp（不分大小写、去空白），压缩质量 0～100
// 的整数；写错与类型不对时英文报错（不回显客户端的值、不含禁词，前面的项先报）；webp、透明背景要 JPEG、8K 不转换并写说明；只写输出格式时不建图片
// 设置。文本模型等不是图片模型的照旧整个丢掉（不转换、只有“不是图片模型”一行说明）
func TestChatImageOutputFormat(t *testing.T) {
	s := &server{service: modelListService{models: chatImageConfigModels()}}
	format := func(mimeType string, compression ...int) *outputImageFormat {
		result := &outputImageFormat{MIME: mimeType}
		if len(compression) > 0 {
			result.Compression = &compression[0]
		}
		return result
	}
	const (
		formatError      = "image_config.output_format must be png, jpeg or webp"
		compressionError = "image_config.output_compression must be between 0 and 100"
	)
	for _, test := range []struct {
		name   string
		config string
		want   *outputImageFormat
		image  *aistudio.ImageConfig
		notes  []string
		err    string
	}{
		{"png", `{"output_format":"png"}`, format("image/png"), nil, nil, ""},
		{"jpeg", `{"output_format":"jpeg","output_compression":85}`, format("image/jpeg", 85), nil, nil, ""},
		{"jpg 大写带空白", `{"output_format":" JPG "}`, format("image/jpeg"), nil, nil, ""},
		{"只给质量", `{"output_compression":0}`, format("", 0), nil, nil, ""},
		{"质量 100.0", `{"output_format":"jpeg","output_compression":100.0}`, format("image/jpeg", 100), nil, nil, ""},
		{"与宽高比一起", `{"aspect_ratio":"16:9","output_format":"png"}`, format("image/png"), chatImage("16:9", "", "", ""), nil, ""},
		{"空串与 null", `{"output_format":"","output_compression":null}`, nil, nil, nil, ""},
		{"webp", `{"output_format":"webp","output_compression":50}`, nil, nil, []string{imageOutputWebPNote}, ""},
		{"透明背景要 JPEG", `{"background":"transparent","output_format":"jpeg"}`, nil, chatImage("", "", "transparent", ""), []string{imageOutputTransparentJPEGNote}, ""},
		{"透明背景要 PNG", `{"background":"transparent","output_format":"png"}`, format("image/png"), chatImage("", "", "transparent", ""), nil, ""},
		{"8k", `{"image_size":"8k","output_format":"png"}`, nil, chatImage("", "8K", "", ""), []string{imageOutputEightKNote}, ""},
		{"分层 SVG 要 JPEG", `{"task":"svg_layering","output_format":"jpeg"}`, format("image/jpeg"), chatImage("", "", "", "svg_layering"), nil, ""},
		{"带禁词的格式", `{"output_format":"quota"}`, nil, nil, nil, formatError},
		{"gif", `{"output_format":"gif"}`, nil, nil, nil, formatError},
		{"MIME 写法不认", `{"output_format":"image/png"}`, nil, nil, nil, formatError},
		{"格式是数字", `{"output_format":7}`, nil, nil, nil, formatError},
		{"质量超出", `{"output_format":"jpeg","output_compression":101}`, nil, nil, nil, compressionError},
		{"质量是字符串", `{"output_compression":"high"}`, nil, nil, nil, compressionError},
		{"质量有小数", `{"output_compression":0.5}`, nil, nil, nil, compressionError},
		{"先报格式", `{"output_format":"x","output_compression":-1}`, nil, nil, nil, formatError},
		{"任务先报", `{"task":"paint","output_format":"x"}`, nil, nil, nil, "image_config.task must be upscale or svg_layering"},
	} {
		for _, model := range []string{imageOptionsNB3, imageOptionsNB3Size} {
			request, got, err := chatImageApplyFormat(t, s, model, test.config)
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
			if !reflect.DeepEqual(request.Config.ImageConfig, test.image) {
				t.Fatalf("%s（%s）：ImageConfig = %+v，期望 %+v", test.name, model, request.Config.ImageConfig, test.image)
			}
			if !slices.Equal(request.Notes, test.notes) {
				t.Fatalf("%s（%s）：说明 %q，期望 %q", test.name, model, request.Notes, test.notes)
			}
		}
	}

	// 不是图片模型：整个丢掉，不转换，写错也不报错
	for _, model := range []string{imageOptionsText, chatImageSpeech, chatImageOmni} {
		for _, config := range []string{`{"output_format":"jpeg","output_compression":85}`, `{"output_format":"quota","output_compression":300}`} {
			request, got, err := chatImageApplyFormat(t, s, model, config)
			if err != nil || got != nil || request.Config.ImageConfig != nil || !slices.Equal(request.Notes, []string{chatImageConfigNotImageNote(model, chatImageConfigField)}) {
				t.Fatalf("%s %s：不是图片模型应整个丢掉：%v %+v %+v %q", model, config, err, got, request.Config.ImageConfig, request.Notes)
			}
		}
	}
}

// TestChatImageOutputFormatHTTP 经 Chat 入口（非流式与流式）：NB3 写错输出格式时 400（OpenAI 格式，文案固定、不回显客户端的值、不含禁词），不调用
// 生成服务
func TestChatImageOutputFormatHTTP(t *testing.T) {
	service := &mediaFilterService{}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	for _, test := range []struct{ config, message string }{
		{`{"output_format":"quota"}`, "image_config.output_format must be png, jpeg or webp"},
		{`{"output_format":"forbidden"}`, "image_config.output_format must be png, jpeg or webp"},
		{`{"output_compression":101}`, "image_config.output_compression must be between 0 and 100"},
		{`{"output_compression":"denied"}`, "image_config.output_compression must be between 0 and 100"},
	} {
		for _, stream := range []bool{false, true} {
			body := `{"model":"` + imageOptionsNB3 + `","messages":[{"role":"user","content":"draw"}],"image_config":` + test.config
			if stream {
				body += `,"stream":true`
			}
			service.last = nil
			recorder := postJSON(t, handler, "/v1/chat/completions", body+`}`, nil)
			var response struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusBadRequest ||
				response.Error.Message != test.message || response.Error.Type != "invalid_request_error" || service.last != nil {
				t.Fatalf("%s 流式=%v：%d %s（生成服务被调用：%v）", test.config, stream, recorder.Code, recorder.Body.String(), service.last != nil)
			}
			expectNoRelayKeywords(t, test.config, recorder.Body.String())
		}
	}
}

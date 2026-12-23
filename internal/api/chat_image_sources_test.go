package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Chat 图片设置的另两种写法 imageConfig、extra_body.google.image_config（new-api 的 OpenAI 渠道会转发的两种，见 image_options.go 的
// imageSources）：取值、报错与说明同 image_config，写在几处时每一项按 image_config、imageConfig、extra_body 的顺序取

// chatImageFields 返回 Chat 请求体里图片设置的 JSON 片段（带前面的逗号）：依次为 image_config、imageConfig、extra_body.google.image_config 的原文，
// 空串为不写
func chatImageFields(configs ...string) string {
	var body string
	for index, format := range []string{`,"image_config":@`, `,"imageConfig":@`, `,"extra_body":{"google":{"thinking_config":{"include_thoughts":true},"image_config":@}}`} {
		if index < len(configs) && configs[index] != "" {
			body += strings.Replace(format, "@", configs[index], 1)
		}
	}
	return body
}

// chatImageCamel 把一份 image_config 的键名换成 camelCase（值不动）；不是对象时原样返回
func chatImageCamel(config string) string {
	return strings.NewReplacer(`"aspect_ratio":`, `"aspectRatio":`, `"image_size":`, `"imageSize":`, `"output_format":`, `"outputFormat":`,
		`"output_compression":`, `"outputCompression":`).Replace(config)
}

// chatImageSend 经 Chat 入口发一份请求（fields 为图片设置的 JSON 片段），返回状态、错误文案与发给生成服务的请求（没调用时为 nil）
func chatImageSend(t *testing.T, handler http.Handler, service *mediaFilterService, model string, stream bool, fields string) (int, string, *aistudio.GenerateRequest) {
	t.Helper()
	if stream {
		fields += `,"stream":true`
	}
	service.last = nil
	recorder := postJSON(t, handler, "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"draw"}]`+fields+`}`, nil)
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if recorder.Code != http.StatusOK {
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("%s %s：%v：%s", model, fields, err, recorder.Body.String())
		}
		expectNoRelayKeywords(t, fields, recorder.Body.String())
	}
	if service.last != nil {
		service.last.ID = ""
	}
	return recorder.Code, response.Error.Message, service.last
}

// TestChatImageAliases 同一份设置写成 image_config、imageConfig（camelCase 与 snake_case 键名）、extra_body.google.image_config（两种键名）时结果相同：
// 发给生成服务的请求、状态与报错都一样，只有报错与说明里的字段名换成客户端用的写法。模型包括 NB3（两种）、旧图片模型、文本等不是图片模型的、
// 带图片后缀的与查不到的，流式与非流式
func TestChatImageAliases(t *testing.T) {
	configs := []string{
		`{"aspect_ratio":"16:9","image_size":"4k","background":"transparent"}`,
		`{"aspect_ratio":" 9:16 ","image_size":" AUTO "}`,
		`{"image_size":"512","task":"UPSCALE","background":"BACKGROUND_OPAQUE"}`,
		`{"task":"svg_layering","output_format":"jpg","output_compression":70}`,
		`{"output_format":"webp"}`, `{"background":"transparent","output_format":"jpeg"}`, `{"image_size":"8k","output_format":"png"}`,
		`{"aspect_ratio":null,"image_size":"","background":"BACKGROUND_UNSPECIFIED","task":"TASK_UNSPECIFIED","output_format":null}`,
		`{"quality":"high","n":2}`, `{}`, `null`,
		`"x"`, `[]`, `1`, `true`,
		`{"aspect_ratio":1}`, `{"image_size":["4K"]}`, `{"background":"forbidden"}`, `{"background":1}`, `{"task":"quota"}`, `{"task":7}`,
		`{"output_format":"image/png"}`, `{"output_format":7}`, `{"output_compression":101}`, `{"output_compression":"denied"}`,
		`{"aspect_ratio":"1:1","image_size":4,"background":"glass","output_format":"quota"}`,
	}
	service := &mediaFilterService{}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	invalid := 0
	for _, model := range []string{imageOptionsNB3, imageOptionsNB3Size, imageOptionsNB3 + "-4k-1x1", imageOptionsOld, imageOptionsText, chatImageOmni, "gemini-nano-banana-9"} {
		for _, stream := range []bool{false, true} {
			for _, config := range configs {
				code, message, want := chatImageSend(t, handler, service, model, stream, chatImageFields(config))
				if code != http.StatusOK {
					invalid++
				}
				for _, alias := range []struct{ field, fields string }{
					{chatImageConfigCamelField, chatImageFields("", chatImageCamel(config))},
					{chatImageConfigCamelField, chatImageFields("", config)},
					{chatImageConfigExtraField, chatImageFields("", "", config)},
					{chatImageConfigExtraField, chatImageFields("", "", chatImageCamel(config))},
				} {
					gotCode, gotMessage, got := chatImageSend(t, handler, service, model, stream, alias.fields)
					wantMessage := strings.Replace(message, chatImageConfigField, alias.field, 1)
					if alias.field == chatImageConfigCamelField {
						wantMessage = snakeToCamel(wantMessage)
						// 只换字段名：取值里的 svg_layering 照旧
						wantMessage = strings.Replace(wantMessage, "svgLayering", "svg_layering", 1)
					}
					if gotCode != code || gotMessage != wantMessage || (got == nil) != (want == nil) {
						t.Fatalf("%s %s：%d %q，写成 image_config 时 %d，期望文案 %q", model, alias.fields, gotCode, gotMessage, code, wantMessage)
					}
					if want == nil {
						continue
					}
					expected := *want
					expected.Notes = nil
					for _, note := range want.Notes {
						expected.Notes = append(expected.Notes, strings.Replace(note, chatImageConfigField, alias.field, 1))
					}
					if !reflect.DeepEqual(*got, expected) {
						t.Fatalf("%s %s：与 image_config 的结果不同\n%+v %+v\n%+v %+v", model, alias.fields, *got, got.Config.ImageConfig, expected, expected.Config.ImageConfig)
					}
				}
			}
		}
	}
	if invalid == 0 {
		t.Fatal("没有一份写错的设置返回 400，用例没有起作用")
	}
}

// TestChatImageSources 按优先级收下写了值的各处图片设置：null 与省略不算，extra_body、google 不是对象或里面没有 image_config 时不算（不报错）
func TestChatImageSources(t *testing.T) {
	for _, test := range []struct {
		fields string
		want   []string
	}{
		{``, nil},
		{chatImageFields(`null`, `null`, `null`), nil},
		{chatImageFields(`{}`, `{}`, `{}`), []string{chatImageConfigField, chatImageConfigCamelField, chatImageConfigExtraField}},
		{`,"extra_body":{"google":{"image_config":1}},"imageConfig":"x"`, []string{chatImageConfigCamelField, chatImageConfigExtraField}},
		{`,"extra_body":null`, nil},
		{`,"extra_body":"x"`, nil},
		{`,"extra_body":[{"google":{"image_config":{}}}]`, nil},
		{`,"extra_body":{"google":null}`, nil},
		{`,"extra_body":{"google":"x"}`, nil},
		{`,"extra_body":{"google":{"thinking_config":{"thinking_budget":1}}}`, nil},
		{`,"extra_body":{"image_config":{"image_size":"4K"}}`, nil},
		{`,"google":{"image_config":{"image_size":"4K"}}`, nil},
	} {
		var request chatRequest
		if err := json.Unmarshal([]byte(`{"model":"m"`+test.fields+`}`), &request); err != nil {
			t.Fatalf("%s：%v", test.fields, err)
		}
		var got []string
		for _, source := range request.imageSources() {
			got = append(got, source.field)
		}
		if !slices.Equal(got, test.want) {
			t.Fatalf("%s：%q，期望 %q", test.fields, got, test.want)
		}
	}
}

// TestChatImagePriority 写在几处时每一项分别取排在最前、写了值的那一处（null、空串与枚举零值不算写了），后面写得不同时一行说明列出各项以哪一处
// 为准，写得一样（不分大小写、4k 与 4K）不写；每一处都校验，先报排在前面的一处；旧图片模型同样取宽高比与分辨率，auto 不算；模型名后缀给了的那一项
// 不取、也不写说明；发给文本模型时一行说明列出各处
func TestChatImagePriority(t *testing.T) {
	service := &mediaFilterService{}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	const conflict = "图片设置在几处写得不同："
	for _, test := range []struct {
		name, model, fields string
		image               *aistudio.ImageConfig
		notes               []string
		err                 string
	}{
		{"三处各补一项", imageOptionsNB3, chatImageFields(`{"aspect_ratio":"16:9"}`, `{"imageSize":"4K"}`, `{"background":"transparent"}`),
			chatImage("16:9", "4K", "transparent", ""), nil, ""},
		{"空对象不挡住后面的", imageOptionsNB3, chatImageFields(`{}`, `{}`, `{"task":"upscale"}`), chatImage("", "", "", "upscale"), nil, ""},
		{"空值不挡住后面的", imageOptionsNB3,
			chatImageFields(`{"aspect_ratio":"","image_size":null,"background":"BACKGROUND_UNSPECIFIED"}`, `{"task":"TASK_UNSPECIFIED","aspectRatio":"1:1"}`,
				`{"image_size":"2k","background":"opaque","task":"svg_layering"}`), chatImage("1:1", "2K", "opaque", "svg_layering"), nil, ""},
		{"image_config 优先于 imageConfig", imageOptionsNB3, chatImageFields(`{"aspect_ratio":"16:9"}`, `{"aspectRatio":"1:1"}`),
			chatImage("16:9", "", "", ""), []string{conflict + "aspect_ratio 以 image_config 为准"}, ""},
		{"imageConfig 优先于 extra_body", imageOptionsNB3, chatImageFields("", `{"imageSize":"1K"}`, `{"image_size":"4K"}`),
			chatImage("", "1K", "", ""), []string{conflict + "image_size 以 imageConfig 为准"}, ""},
		{"image_config 优先于 extra_body", imageOptionsNB3, chatImageFields(`{"task":"upscale"}`, "", `{"task":"svg_layering"}`),
			chatImage("", "", "", "upscale"), []string{conflict + "task 以 image_config 为准"}, ""},
		{"各项一行说明", imageOptionsNB3,
			chatImageFields(`{"aspect_ratio":"16:9","background":"auto"}`, `{"aspectRatio":"1:1","imageSize":"2K","task":"upscale"}`,
				`{"aspect_ratio":"4:3","image_size":"4K","background":"transparent","task":"svg_layering"}`),
			chatImage("16:9", "2K", "auto", "upscale"),
			[]string{conflict + "aspect_ratio 以 image_config 为准，image_size 以 imageConfig 为准，background 以 image_config 为准，task 以 imageConfig 为准"}, ""},
		{"第三处才不同", imageOptionsNB3, chatImageFields(`{"image_size":"4k"}`, `{"imageSize":"4K"}`, `{"image_size":"2K"}`),
			chatImage("", "4K", "", ""), []string{conflict + "image_size 以 image_config 为准"}, ""},
		{"写得一样", imageOptionsNB3, chatImageFields(`{"image_size":"4k","background":"opaque"}`, `{"imageSize":" 4K ","background":"OPAQUE"}`, `{"task":"UPSCALE"}`),
			chatImage("", "4K", "opaque", "upscale"), nil, ""},
		{"auto 也算写了", imageOptionsNB3, chatImageFields(`{"image_size":"auto"}`, `{"imageSize":"4K"}`),
			chatImage("", "auto", "", ""), []string{conflict + "image_size 以 image_config 为准"}, ""},
		{"前面写错", imageOptionsNB3, chatImageFields(`{"task":"x"}`, `{"aspectRatio":1}`), nil, nil, "image_config.task must be upscale or svg_layering"},
		{"后面写错", imageOptionsNB3, chatImageFields(`{"aspect_ratio":"1:1"}`, "", `{"aspect_ratio":1}`), nil, nil,
			"extra_body.google.image_config.aspect_ratio must be a string"},
		{"后面不是对象", imageOptionsNB3, chatImageFields(`{"aspect_ratio":"1:1"}`, `[]`), nil, nil, "imageConfig must be an object"},
		{"后缀优先、其余照取", imageOptionsNB3 + "-4k", chatImageFields(`{"image_size":"1K"}`, `{"imageSize":"2K","aspectRatio":"1:1"}`),
			chatImage("1:1", "4K", "", ""), nil, ""},
		{"后缀给了宽高比", imageOptionsNB3 + "-16x9", chatImageFields(`{"aspect_ratio":"4:3"}`, `{"aspectRatio":"1:1","imageSize":"2K"}`),
			chatImage("16:9", "2K", "", ""), nil, ""},
		{"后缀时照常校验", imageOptionsNB3 + "-4k", chatImageFields("", `{"imageSize":4}`), nil, nil, "imageConfig.imageSize must be a string"},
		{"旧图片模型各补一项", imageOptionsOld, chatImageFields(`{"image_size":"auto","aspect_ratio":7}`, `{"aspectRatio":"16:9"}`, `{"image_size":"2k"}`),
			chatImage("16:9", "2K", "", ""), nil, ""},
		{"旧图片模型不是对象的一处", imageOptionsOld, chatImageFields(`"x"`, `{"aspectRatio":"16:9"}`), chatImage("16:9", "", "", ""), nil, ""},
		{"旧图片模型的说明", imageOptionsOld,
			chatImageFields(`{"aspect_ratio":"16:9","background":"glass"}`, `{"aspectRatio":"1:1","imageOutputOptions":7}`, `{"task":"upscale","output_format":"png"}`),
			chatImage("16:9", "", "", ""), []string{
				"image_config.background、task 与 extra_body.google.image_config.background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效",
				imageOutputIgnoredNote(imageOptionsOld), conflict + "aspect_ratio 以 image_config 为准",
			}, ""},
		{"文本模型", imageOptionsText, chatImageFields(`{"aspect_ratio":"16:9"}`, `"x"`, `{"aspect_ratio":"1:1"}`), nil, []string{
			"image_config、imageConfig、extra_body.google.image_config 只对图片模型生效（golden-text 不是图片模型），已忽略，发出的请求与没写时相同"}, ""},
	} {
		for _, stream := range []bool{false, true} {
			code, message, request := chatImageSend(t, handler, service, test.model, stream, test.fields)
			if test.err != "" {
				if code != http.StatusBadRequest || message != test.err || request != nil {
					t.Fatalf("%s：%d %q，期望 400 %q（生成服务被调用：%v）", test.name, code, message, test.err, request != nil)
				}
				continue
			}
			if code != http.StatusOK || request == nil {
				t.Fatalf("%s：%d %q", test.name, code, message)
			}
			if got := request.Config.ImageConfig; !reflect.DeepEqual(got, test.image) {
				t.Fatalf("%s：图片设置 %+v，期望 %+v", test.name, got, test.image)
			}
			if !slices.Equal(request.Notes, test.notes) {
				t.Fatalf("%s：说明 %q，期望 %q", test.name, request.Notes, test.notes)
			}
		}
	}
}

// TestChatImageAliasOutput 输出格式：几处写了时每一项按优先级取；imageConfig 与 extra_body.google.image_config 另认 Gemini imageConfig 的写法
// （outputMimeType、outputCompressionQuality、imageOutputOptions，snake_case 键名同样），同一处两种写法都写了时以 output_format、output_compression
// 为准；写错时报客户端用的字段名；image_config 里照旧不认这种写法。旧图片模型写了只记一行，空的 imageOutputOptions 不算写了
func TestChatImageAliasOutput(t *testing.T) {
	s := &server{service: modelListService{models: chatImageConfigModels()}}
	apply := func(model string, fields string) (aistudio.GenerateRequest, *outputImageFormat, error) {
		t.Helper()
		var input chatRequest
		if err := json.Unmarshal([]byte(`{"model":"`+model+`","messages":[{"role":"user","content":"draw"}]`+fields+`}`), &input); err != nil {
			t.Fatal(err)
		}
		request, err := input.toGenerateRequest("test")
		if err != nil {
			t.Fatal(err)
		}
		format, err := s.applyImageOptions(t.Context(), &request, imageRequestOptions{field: chatImageConfigField, chat: input.imageSources()})
		return request, format, err
	}
	format := func(mimeType string, compression ...int) *outputImageFormat {
		result := &outputImageFormat{MIME: mimeType}
		if len(compression) > 0 {
			result.Compression = &compression[0]
		}
		return result
	}
	const conflict = "图片设置在几处写得不同："
	for _, test := range []struct {
		name, fields string
		want         *outputImageFormat
		notes        []string
		err          string
	}{
		{"格式与质量分在两处", chatImageFields(`{"output_format":"jpeg"}`, `{"outputCompression":0}`), format("image/jpeg", 0), nil, ""},
		{"两处都写", chatImageFields(`{"output_format":"png","output_compression":100}`, `{"outputFormat":"jpeg","outputCompression":50}`), format("image/png", 100),
			[]string{conflict + "output_format 以 image_config 为准，output_compression 以 image_config 为准"}, ""},
		{"两处写得一样", chatImageFields(`{"output_format":"jpg","output_compression":50}`, `{"outputMimeType":"IMAGE_JPEG","outputCompressionQuality":50.0}`),
			format("image/jpeg", 50), nil, ""},
		{"后面要 webp 不生效", chatImageFields("", `{"outputFormat":"png"}`, `{"output_format":"webp"}`), format("image/png"),
			[]string{conflict + "output_format 以 imageConfig 为准"}, ""},
		{"透明背景与 JPEG 在两处", chatImageFields(`{"background":"transparent"}`, `{"outputFormat":"jpeg"}`), nil, []string{imageOutputTransparentJPEGNote}, ""},
		{"Gemini 写法", chatImageFields("", `{"outputMimeType":"IMAGE_JPEG","outputCompressionQuality":80}`), format("image/jpeg", 80), nil, ""},
		{"Gemini 写法 snake_case", chatImageFields("", "", `{"output_mime_type":"image/jpeg","output_compression_quality":80}`), format("image/jpeg", 80), nil, ""},
		{"imageOutputOptions", chatImageFields("", `{"imageOutputOptions":{"mimeType":"image/png"}}`), format("image/png"), nil, ""},
		{"image_output_options", chatImageFields("", "", `{"image_output_options":{"mime_type":"image/jpeg","compression_quality":60}}`), format("image/jpeg", 60), nil, ""},
		{"imageOutputOptions 优先于 outputMimeType", chatImageFields("", `{"outputMimeType":"image/jpeg","imageOutputOptions":{"mimeType":"image/png"}}`),
			format("image/png"), nil, ""},
		{"Gemini 写法的 webp", chatImageFields("", `{"outputMimeType":"IMAGE_WEBP"}`), nil, []string{imageOutputWebPNote}, ""},
		{"同一处以 output_format 为准", chatImageFields("", `{"outputMimeType":"image/jpeg","outputCompressionQuality":80,"output_format":"png","output_compression":10}`),
			format("image/png", 10), nil, ""},
		{"同一处没写的一项照取", chatImageFields("", `{"outputCompressionQuality":80,"outputFormat":"jpeg"}`), format("image/jpeg", 80), nil, ""},
		{"image_config 不认 Gemini 写法", chatImageFields(`{"output_mime_type":"image/png","outputMimeType":"x","image_output_options":7}`), nil, nil, ""},
		{"image_config 不认 camelCase 键名", chatImageFields(`{"outputFormat":"png","aspectRatio":1}`), nil, nil, ""},
		{"outputMimeType 写错", chatImageFields("", `{"outputMimeType":"quota"}`), nil, nil, "imageConfig.outputMimeType must be image/png, image/jpeg or image/webp"},
		{"output_mime_type 写错", chatImageFields("", "", `{"output_mime_type":"quota"}`), nil, nil,
			"extra_body.google.image_config.output_mime_type must be image/png, image/jpeg or image/webp"},
		{"outputCompressionQuality 写错", chatImageFields("", `{"outputCompressionQuality":101}`), nil, nil, "imageConfig.outputCompressionQuality must be between 0 and 100"},
		{"imageOutputOptions 不是对象", chatImageFields("", `{"imageOutputOptions":7}`), nil, nil, "imageConfig.imageOutputOptions must be an object"},
		{"imageOutputOptions.mimeType 写错", chatImageFields("", `{"imageOutputOptions":{"mimeType":7}}`), nil, nil,
			"imageConfig.imageOutputOptions.mimeType must be image/png, image/jpeg or image/webp"},
		{"image_output_options.compression_quality 写错", chatImageFields("", "", `{"image_output_options":{"compression_quality":"x"}}`), nil, nil,
			"extra_body.google.image_config.image_output_options.compression_quality must be between 0 and 100"},
		{"两种写法都写错先报 Gemini 的", chatImageFields("", `{"outputFormat":"x","outputMimeType":"x"}`), nil, nil,
			"imageConfig.outputMimeType must be image/png, image/jpeg or image/webp"},
	} {
		request, got, err := apply(imageOptionsNB3, test.fields)
		if test.err != "" {
			if err == nil || err.Error() != test.err || got != nil {
				t.Fatalf("%s：错误 = %v，期望 %q", test.name, err, test.err)
			}
			expectNoRelayKeywords(t, test.name, err.Error())
			continue
		}
		if err != nil || !reflect.DeepEqual(got, test.want) || !slices.Equal(request.Notes, test.notes) {
			t.Fatalf("%s：%v %+v %q，期望 %+v %q", test.name, err, got, request.Notes, test.want, test.notes)
		}
	}

	for _, test := range []struct {
		fields string
		notes  []string
	}{
		{chatImageFields("", `{"outputMimeType":"quota"}`), []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{chatImageFields("", `{"outputCompressionQuality":300}`), []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{chatImageFields("", "", `{"image_output_options":{"mime_type":"image/png"}}`), []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{chatImageFields("", `{"imageOutputOptions":7}`, `{"output_compression":7}`), []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{chatImageFields(`{"output_format":"png"}`, `{"imageSize":"auto"}`), []string{imageOutputIgnoredNote(imageOptionsOld)}},
		{chatImageFields("", `{"imageOutputOptions":{}}`), nil},
		{chatImageFields(`{"output_mime_type":"image/png"}`), nil},
	} {
		request, got, err := apply(imageOptionsOld, test.fields)
		if err != nil || got != nil || request.Config.ImageConfig != nil || !slices.Equal(request.Notes, test.notes) {
			t.Fatalf("旧图片模型 %s：%v %+v %+v %q，期望 %q", test.fields, err, got, request.Config.ImageConfig, request.Notes, test.notes)
		}
	}
}

// TestChatImageAliasConvert 经 Chat 入口用两种别名要 JPEG：模型给的 PNG 在本机转成 JPEG，与 image_config 相同；没写时照旧是 PNG
func TestChatImageAliasConvert(t *testing.T) {
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: convertTestPNG(t, 8)}},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	for _, test := range []struct{ fields, mime string }{
		{"", "image/png"},
		{chatImageFields(`{"output_format":"jpeg"}`), "image/jpeg"},
		{chatImageFields("", `{"outputFormat":"jpeg"}`), "image/jpeg"},
		{chatImageFields("", `{"imageOutputOptions":{"mimeType":"IMAGE_JPEG"}}`), "image/jpeg"},
		{chatImageFields("", "", `{"output_format":"jpeg"}`), "image/jpeg"},
	} {
		for _, stream := range []string{"", `,"stream":true`} {
			recorder := postJSON(t, handler, "/v1/chat/completions",
				`{"model":"`+imageOptionsNB3+`","messages":[{"role":"user","content":"draw"}]`+test.fields+stream+`}`, nil)
			if body := recorder.Body.String(); recorder.Code != http.StatusOK || strings.Count(body, "(data:image/") != 1 ||
				!strings.Contains(body, "(data:"+test.mime+";base64,") {
				t.Fatalf("%s%s：%d %s", test.fields, stream, recorder.Code, body)
			}
		}
	}
}

// TestChatImageNotesDocumented docs/logging.md 登记了 Chat 图片设置的几行说明；说明不含 new-api 的自动禁用关键词
func TestChatImageNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{
		chatImageConfigNotImageNote("<模型>", "<写法>"), chatImageOptionsIgnoredNote("<写法>"), imageOutputIgnoredNote("<模型>"),
		chatImageConflictNote([]string{"<字段> 以 <写法> 为准"}),
	} {
		assertNoRelayKeywords(t, note, note)
		if !strings.Contains(string(data), "| `"+note+"` |") {
			t.Errorf("docs/logging.md 没有 %q", note)
		}
	}
}

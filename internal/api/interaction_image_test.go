package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Interactions 入口的 NB3 图片设置（interaction_image.go）：response_format 的 background、mime_type，generation_config.image_config，图片的
// image_metadata 注解与 google_search 的 search_types；只对合并目录判为 NB3 范围的模型生效，其他模型发出的请求不变

// interactionImageBody 返回一份 Interactions 请求体，fields 为 model、input 之后的字段（含开头的逗号）
func interactionImageBody(model string, fields string) string {
	return `{"model":"` + model + `","input":"draw a cat"` + fields + `}`
}

// interactionImageSend 发一次请求，返回状态、响应与交给生成服务的请求（没有调用时为 nil）
func interactionImageSend(t *testing.T, handler http.Handler, service *imageEventsService, body string) (int, string, *aistudio.GenerateRequest) {
	t.Helper()
	service.last = nil
	recorder := postJSON(t, handler, "/v1beta/interactions", body, nil)
	return recorder.Code, recorder.Body.String(), service.last
}

// interactionImageError 返回 Gemini 格式的 400 错误体
func interactionImageError(t *testing.T, message string) string {
	t.Helper()
	return `{"error":{"code":400,"message":` + mustJSONText(t, message) + `,"status":"INVALID_ARGUMENT"}}`
}

// interactionImagesService 返回目录为 openAIImagesModels（NB3 带目录别名）的生成服务，每次生成都给一张 JPEG
func interactionImagesService(t *testing.T) (*imageEventsService, http.Handler) {
	t.Helper()
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: convertTestJPEG(t, 8)}, ThoughtSignature: "sig-image"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = openAIImagesModels()
	return service, NewHandler(service, Config{APIKey: "sk-test"})
}

// TestInteractionImageOptions NB3（正式 ID、models/ 前缀、目录别名）：背景与任务写进图片设置，image_config 的宽高比与分辨率只补 response_format 没写的
// 那一项、写得不同时按 response_format 并写一行说明；response_format 收对象与数组，后写的优先；不转换格式的情形写一行说明；写错时在选号前返回
// 英文 400，文案不带客户端的值。流式与非流式相同
func TestInteractionImageOptions(t *testing.T) {
	service, handler := interactionImagesService(t)
	image := func(aspect, size, background, task string) *aistudio.ImageConfig {
		return &aistudio.ImageConfig{AspectRatio: aspect, ImageSize: size, Background: background, Task: task}
	}
	overlap := func(fields string) string {
		return "response_format 与 generation_config.image_config 写了不同的 " + fields + "，按 response_format 的发送"
	}
	for _, test := range []struct {
		name   string
		fields string
		want   *aistudio.ImageConfig
		notes  []string
		err    string
	}{
		{"都没写", ``, nil, nil, ""},
		{"都为 null", `,"generation_config":{"image_config":null},"response_format":{"type":"image","background":null}`, image("", "", "", ""), nil, ""},
		// response_format
		{"透明", `,"response_format":{"type":"image","background":"transparent","aspect_ratio":"1:1","image_size":"2K"}`, image("1:1", "2K", "transparent", ""), nil, ""},
		{"数组", `,"response_format":[{"type":"text"},{"type":"image","background":"OPAQUE"}]`, image("", "", "opaque", ""), nil, ""},
		{"多个图片项后写的优先", `,"response_format":[{"type":"image","background":"opaque","aspect_ratio":"1:1"},{"type":"image","image_size":"4K"}]`,
			image("", "4K", "opaque", ""), nil, ""},
		{"背景写错", `,"response_format":{"type":"image","background":"glass"}`, nil, nil, "response_format: background must be auto, opaque or transparent"},
		{"前面的背景写错也报", `,"response_format":[{"type":"image","background":1},{"type":"image","background":"auto"}]`, nil, nil,
			"response_format: background must be auto, opaque or transparent"},
		// generation_config.image_config
		{"放大", `,"generation_config":{"image_config":{"task":"upscale"}},"response_format":{"type":"image","image_size":"4K","mime_type":"image/png"}`,
			image("", "4K", "", "upscale"), nil, ""},
		{"没有 response_format", `,"generation_config":{"image_config":{"task":"svg_layering","aspect_ratio":" 3:4 ","image_size":"1K"}}`,
			image("3:4", "1K", "", "svg_layering"), nil, ""},
		{"两处各写一项", `,"generation_config":{"image_config":{"aspect_ratio":"16:9"}},"response_format":{"type":"image","image_size":"2K","background":"auto"}`,
			image("16:9", "2K", "auto", ""), nil, ""},
		{"两处写得相同", `,"generation_config":{"image_config":{"aspect_ratio":"16:9","image_size":"2k"}},"response_format":{"type":"image","aspect_ratio":"16:9","image_size":"2K"}`,
			image("16:9", "2K", "", ""), nil, ""},
		{"分辨率写得不同", `,"generation_config":{"image_config":{"image_size":"4K","task":"upscale"}},"response_format":{"type":"image","image_size":"2K"}`,
			image("", "2K", "", "upscale"), []string{overlap("image_size")}, ""},
		{"两项都写得不同", `,"generation_config":{"image_config":{"aspect_ratio":"1:1","image_size":"4K"}},"response_format":{"type":"image","aspect_ratio":"16:9","image_size":"2K"}`,
			image("16:9", "2K", "", ""), []string{overlap("aspect_ratio、image_size")}, ""},
		{"image_config 是空对象", `,"generation_config":{"image_config":{}}`, nil, nil, ""},
		{"没有认识的键", `,"generation_config":{"image_config":{"person_generation":"allow_all","background":"transparent"}}`, nil, nil, ""},
		{"image_config 不是对象", `,"generation_config":{"image_config":"4K"}`, nil, nil, "generation_config.image_config must be an object"},
		{"宽高比不是字符串", `,"generation_config":{"image_config":{"aspect_ratio":1}}`, nil, nil, "generation_config.image_config.aspect_ratio must be a string"},
		{"分辨率不是字符串", `,"generation_config":{"image_config":{"image_size":512}}`, nil, nil, "generation_config.image_config.image_size must be a string"},
		{"任务写错", `,"generation_config":{"image_config":{"task":"forbidden"}}`, nil, nil, "generation_config.image_config: task must be upscale or svg_layering"},
		// mime_type：收下、不进图片设置
		{"PNG", `,"response_format":{"type":"image","mime_type":"image/png"}`, image("", "", "", ""), nil, ""},
		{"JPEG", `,"response_format":[{"type":"image","mime_type":"IMAGE/JPEG","aspect_ratio":"1:1"}]`, image("1:1", "", "", ""), nil, ""},
		{"透明要 JPEG", `,"response_format":{"type":"image","mime_type":"image/jpeg","background":"transparent"}`, image("", "", "transparent", ""),
			[]string{imageOutputTransparentJPEGNote}, ""},
		{"8K 要 PNG", `,"generation_config":{"image_config":{"image_size":"8K"}},"response_format":{"type":"image","mime_type":"image/png"}`,
			image("", "8K", "", ""), []string{imageOutputEightKNote}, ""},
		{"webp", `,"response_format":{"type":"image","mime_type":"image/webp"}`, nil, nil, "response_format.mime_type must be image/png or image/jpeg"},
		{"格式写错", `,"response_format":[{"type":"image","mime_type":"forbidden"},{"type":"image","mime_type":"image/png"}]`, nil, nil,
			"response_format.mime_type must be image/png or image/jpeg"},
		// 原先的报错不变
		{"交付方式", `,"response_format":{"type":"image","mime_type":"image/png","delivery":"uri"}`, nil, nil, "response_format.delivery must be inline"},
	} {
		for _, model := range []string{imageOptionsNB3, "models/" + imageOptionsNB3, openAIImagesAlias} {
			for _, stream := range []string{"", `,"stream":true`} {
				status, response, request := interactionImageSend(t, handler, service, interactionImageBody(model, test.fields+stream))
				if test.err != "" {
					if status != http.StatusBadRequest || strings.TrimSpace(response) != interactionImageError(t, test.err) || request != nil {
						t.Fatalf("%s（%s）：%d %s，期望 %q", test.name, model, status, response, test.err)
					}
					expectNoRelayKeywords(t, test.name, test.err)
					continue
				}
				if status != http.StatusOK || request == nil {
					t.Fatalf("%s（%s）：%d %s", test.name, model, status, response)
				}
				if !reflect.DeepEqual(request.Config.ImageConfig, test.want) || !slices.Equal(request.Notes, test.notes) {
					t.Fatalf("%s（%s）：ImageConfig %+v 说明 %q；期望 %+v %q", test.name, model, request.Config.ImageConfig, request.Notes, test.want, test.notes)
				}
			}
		}
	}
}

// TestInteractionImageOptionsOutsideScope 旧图片模型、文本模型、目录里查不到的名称（含只按图片后缀才认得出的 NB3 名称）与目录取不到时：background、
// image_config（写错、类型不对的也一样）不改发出的请求，写一行说明；mime_type 照旧返回原来的 400（同时有别的错误时，先报哪一个也不变）。没写新字段时
// 不查目录
func TestInteractionImageOptionsOutsideScope(t *testing.T) {
	const fields = `"aspect_ratio":"16:9","image_size":"1K"`
	service, handler := interactionImagesService(t)
	missing := &imageOptionsCatalogService{err: errors.New("模型目录暂不可用")}
	missingHandler := NewHandler(missing, Config{APIKey: "sk-test"})
	send := func(t *testing.T, model string, body string) (int, string, *aistudio.GenerateRequest) {
		t.Helper()
		if model != "" {
			return interactionImageSend(t, handler, service, strings.ReplaceAll(body, "{model}", model))
		}
		missing.last = nil
		recorder := postJSON(t, missingHandler, "/v1beta/interactions", strings.ReplaceAll(body, "{model}", imageOptionsNB3), nil)
		return recorder.Code, recorder.Body.String(), missing.last
	}
	// 空串为目录取不到
	for _, model := range []string{imageOptionsOld, "golden-banana-latest", imageOptionsText, "missing-model", imageOptionsNB3 + "-4k", ""} {
		name := model
		if name == "" {
			name = imageOptionsNB3
		}
		status, _, plain := send(t, model, interactionImageBody("{model}", `,"response_format":{"type":"image",`+fields+`}`))
		if status != http.StatusOK || plain == nil || len(plain.Notes) != 0 {
			t.Fatalf("%q：没写新字段时 %d %+v", model, status, plain)
		}
		for _, test := range []struct{ fields, noted string }{
			{`,"response_format":{"type":"image",` + fields + `,"background":"transparent"}`, "response_format.background"},
			{`,"response_format":{"type":"image",` + fields + `,"background":{"x":1}}`, "response_format.background"},
			{`,"generation_config":{"image_config":{"task":"upscale","aspect_ratio":"1:1","image_size":"4K"}},"response_format":{"type":"image",` + fields + `,"background":"opaque"}`,
				"generation_config.image_config.aspect_ratio、generation_config.image_config.image_size、generation_config.image_config.task、response_format.background"},
			{`,"generation_config":{"image_config":{"task":7}},"response_format":{"type":"image",` + fields + `}`, "generation_config.image_config.task"},
			{`,"generation_config":{"image_config":[1]},"response_format":{"type":"image",` + fields + `}`, "generation_config.image_config"},
		} {
			status, response, request := send(t, model, interactionImageBody("{model}", test.fields))
			if status != http.StatusOK || request == nil {
				t.Fatalf("%q %s：%d %s", model, test.fields, status, response)
			}
			if want := []string{imageOptionsIgnoredNote([]string{test.noted}, name)}; !slices.Equal(request.Notes, want) {
				t.Fatalf("%q %s：说明 %q，期望 %q", model, test.fields, request.Notes, want)
			}
			if got := interactionImageComparable(request); !reflect.DeepEqual(got, interactionImageComparable(plain)) {
				t.Fatalf("%q %s：发出的请求应与没写时相同\n%+v\n%+v", model, test.fields, got, plain)
			}
		}
		for _, test := range []struct{ fields, want string }{
			{`,"response_format":{"type":"image","mime_type":"image/png"}`, "image mime_type is selected by the model"},
			{`,"response_format":{"type":"image","mime_type":"image/webp","background":"glass"},"tools":[{"type":"mcp"}]`, "image mime_type is selected by the model"},
			{`,"response_format":[{"type":"image","mime_type":"image/png"},{"type":"image","delivery":"uri"}]`, "image mime_type is selected by the model"},
		} {
			status, response, request := send(t, model, interactionImageBody("{model}", test.fields))
			if status != http.StatusBadRequest || request != nil || strings.TrimSpace(response) != interactionImageError(t, test.want) {
				t.Fatalf("%q %s：%d %s，期望 %q", model, test.fields, status, response, test.want)
			}
		}
	}

	// 没写新字段：不查目录
	for _, body := range []string{
		`{"model":"m","input":"hi"}`,
		`{"model":"m","input":[{"type":"image","mime_type":"image/png","data":"AAAA","annotations":[{"type":"image_metadata"}]}],` +
			`"response_format":[{"type":"text","mime_type":"text/plain"},{"type":"image","aspect_ratio":"1:1","background":null}],` +
			`"generation_config":{"image_config":null},"tools":[{"type":"google_search"},{"type":"google_search","search_types":["web_search"]}]}`,
	} {
		var request interactionRequest
		if err := json.Unmarshal([]byte(body), &request); err != nil {
			t.Fatal(err)
		}
		lookup := imageModelLookup(func() (aistudio.Model, bool) {
			t.Fatalf("%s：没写新字段时不应查目录", body)
			return aistudio.Model{}, false
		})
		generate, err := request.toGenerateRequest("int_test", lookup)
		if err == nil {
			err = applyInteractionSearchTypes(&generate, request.Tools, lookup)
		}
		if err == nil {
			err = applyImageReferencesFor(&generate, interactionImageReference, false, lookup)
		}
		if err == nil {
			_, err = applyImageOptionsFor(&generate, request.imageOptions(), lookup)
		}
		if err != nil || len(generate.Notes) != 0 {
			t.Fatalf("%s：%v %q", body, err, generate.Notes)
		}
	}
}

// interactionImageComparable 返回去掉每次不同的 ID 与说明的请求
func interactionImageComparable(request *aistudio.GenerateRequest) aistudio.GenerateRequest {
	copied := *request
	copied.ID, copied.Notes = "", nil
	return copied
}

// interactionImageOutputs 返回响应（非流式或流式）里 model_output 的图片：类型与字节
func interactionImageOutputs(t *testing.T, response string, stream bool) ([]string, [][]byte) {
	t.Helper()
	var steps []any
	if stream {
		steps = signatureTestSteps(t, response)
	} else {
		var body struct {
			Steps []any `json:"steps"`
		}
		if err := json.Unmarshal([]byte(response), &body); err != nil {
			t.Fatalf("%v：%s", err, response)
		}
		steps = body.Steps
	}
	var mimes []string
	var data [][]byte
	for _, step := range steps {
		content, _ := step.(map[string]any)["content"].([]any)
		for _, item := range content {
			block := item.(map[string]any)
			if block["type"] != "image" {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(block["data"].(string))
			if err != nil {
				t.Fatal(err)
			}
			mimes, data = append(mimes, block["mime_type"].(string)), append(data, decoded)
		}
	}
	return mimes, data
}

// interactionImageID 返回响应（非流式或流式）的交互 ID
func interactionImageID(t *testing.T, response string, stream bool) string {
	t.Helper()
	if stream {
		events := interactionSSE(t, response)
		last := events[len(events)-1]
		if last.name != "interaction.completed" {
			t.Fatalf("最后一个事件为 %s：%s", last.name, response)
		}
		return last.data["interaction"].(map[string]any)["id"].(string)
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(response), &body); err != nil {
		t.Fatal(err)
	}
	return body.ID
}

// TestInteractionImageConversion 要求了 mime_type 时响应里的图片转成要求的格式，SVG 原样，流式与非流式相同；没要求时图片字节与模型给的相同。
// 续接状态保存模型原来的图片：带 previous_interaction_id 的下一轮发给上游的是转换之前的字节与签名（SVG 上游不接受，去掉、留下签名、写一行说明）；
// store 为 false 的不保存
func TestInteractionImageConversion(t *testing.T) {
	jpegData, pngData, svg := convertTestJPEG(t, 8), convertTestPNG(t, 8), []byte(`<svg width="8" height="8"></svg>`)
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "好了", ThoughtSignature: "sig-text"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/svg+xml", Data: svg}, ThoughtSignature: "sig-svg"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}, ThoughtSignature: "sig-png"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: jpegData}, ThoughtSignature: "sig-jpeg"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	original := "assistant[text:好了+sig:sig-text|+sig:sig-svg|inline:image/png:" + mediaHash(pngData) + "+sig:sig-png|inline:image/jpeg:" + mediaHash(jpegData) + "+sig:sig-jpeg]"
	for _, stream := range []bool{false, true} {
		suffix := ""
		if stream {
			suffix = `,"stream":true`
		}
		for _, test := range []struct {
			format string
			mimes  []string
		}{
			{"", []string{"image/svg+xml", "image/png", "image/jpeg"}},
			{"image/png", []string{"image/svg+xml", "image/png", "image/png"}},
			{"image/jpeg", []string{"image/svg+xml", "image/jpeg", "image/jpeg"}},
		} {
			fields := suffix
			if test.format != "" {
				fields += `,"response_format":[{"type":"text"},{"type":"image","mime_type":"` + test.format + `"}]`
			}
			status, response, _ := interactionImageSend(t, handler, service, interactionImageBody(imageOptionsNB3, fields))
			if status != http.StatusOK {
				t.Fatalf("%q：%d %s", test.format, status, response)
			}
			mimes, data := interactionImageOutputs(t, response, stream)
			if !slices.Equal(mimes, test.mimes) || !bytes.Equal(data[0], svg) {
				t.Fatalf("%q 流式=%v：图片 %v，期望 %v", test.format, stream, mimes, test.mimes)
			}
			for index, source := range [][]byte{pngData, jpegData} {
				if same := bytes.Equal(data[index+1], source); same != (mimes[index+1] == []string{"image/png", "image/jpeg"}[index]) {
					t.Fatalf("%q 流式=%v：第 %d 张 %s，与模型给的相同=%v", test.format, stream, index+1, mimes[index+1], same)
				}
				if kind := http.DetectContentType(data[index+1]); kind != mimes[index+1] {
					t.Fatalf("%q 流式=%v：第 %d 张写的是 %s，内容是 %s", test.format, stream, index+1, mimes[index+1], kind)
				}
			}

			// 下一轮：上游收到的是转换之前的图片
			next := `{"model":"` + imageOptionsNB3 + `","previous_interaction_id":"` + interactionImageID(t, response, stream) + `","input":"换成蓝天"}`
			status, response, request := interactionImageSend(t, handler, service, next)
			if status != http.StatusOK || len(request.Contents) != 3 {
				t.Fatalf("%q 流式=%v 下一轮：%d %s", test.format, stream, status, response)
			}
			if got := describeContents(request.Contents[1:2]); got != original {
				t.Fatalf("%q 流式=%v 下一轮的模型消息：\n%s\n期望\n%s", test.format, stream, got, original)
			}
			if want := []string{modelMediaDroppedNote([]string{"image/svg+xml"})}; !slices.Equal(request.Notes, want) {
				t.Fatalf("%q 流式=%v 下一轮的说明 %q，期望 %q", test.format, stream, request.Notes, want)
			}
		}
		// store 为 false：不保存
		status, response, _ := interactionImageSend(t, handler, service, interactionImageBody(imageOptionsNB3, suffix+`,"store":false,"response_format":{"type":"image","mime_type":"image/png"}`))
		if status != http.StatusOK {
			t.Fatalf("store false：%d %s", status, response)
		}
		if mimes, _ := interactionImageOutputs(t, response, stream); !slices.Equal(mimes, []string{"image/svg+xml", "image/png", "image/png"}) {
			t.Fatalf("store false：图片 %v", mimes)
		}
		status, response, _ = interactionImageSend(t, handler, service,
			`{"model":"`+imageOptionsNB3+`","previous_interaction_id":"`+interactionImageID(t, response, stream)+`","input":"换成蓝天"}`)
		if status != http.StatusBadRequest || !strings.Contains(response, "previous_interaction_id was not found") {
			t.Fatalf("store false 不应保存：%d %s", status, response)
		}
	}
}

// TestInteractionImageReferences 图片内容块的 image_metadata 注解（官方的 base_image、mask，不分大小写）：NB3 在用户消息的图片后紧跟一段英文说明，写在
// 步骤 content 里与直接写成内容块的都一样；写错时 400，下标为客户端请求里的位置、文案不带客户端的值；model 消息里的忽略并写一行说明。带
// previous_interaction_id 的下一轮，上一轮的说明仍在图片后面。其他模型发出的请求与没写时相同，写一行说明
func TestInteractionImageReferences(t *testing.T) {
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "改好了"}, {Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	image := func(data []byte, annotations ...any) map[string]any {
		block := map[string]any{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString(data)}
		if len(annotations) > 0 {
			block["annotations"] = annotations
		}
		return block
	}
	metadata := func(reference any) map[string]any {
		return map[string]any{"type": "image_metadata", "reference_type": reference}
	}
	text := func(value string) map[string]any { return map[string]any{"type": "text", "text": value} }
	step := func(kind string, content ...any) map[string]any {
		return map[string]any{"type": kind, "content": content}
	}
	send := func(model string, previous string, input ...any) (int, string, *aistudio.GenerateRequest) {
		t.Helper()
		body := map[string]any{"model": model, "input": input}
		if previous != "" {
			body["previous_interaction_id"] = previous
		}
		status, response, request := interactionImageSend(t, handler, service, mustJSONText(t, body))
		if request != nil {
			referenceCheckCleared(t, model, request.Contents)
		}
		return status, response, request
	}
	base, mask := referenceInlineHash(testImage), referenceInlineHash(referenceTestMask)
	edited := "user[" + base + "|text:" + referenceTestBaseText + "|" + mask + "|text:" + referenceTestMaskText + "|text:把白色区域改成蓝天]"
	for _, test := range []struct {
		name  string
		input []any
		want  string
		notes []string
	}{
		{"内容块", []any{image(testImage, metadata("base_image")), image(referenceTestMask, metadata("mask")), text("把白色区域改成蓝天")}, edited, nil},
		{"步骤", []any{step("user_input", image(testImage, metadata(" BASE_IMAGE ")), image(referenceTestMask, metadata("Mask")), text("把白色区域改成蓝天"))}, edited, nil},
		{"多个注解取最后一个写了角色的", []any{image(testImage, metadata("mask"), map[string]any{"type": "url_citation", "reference_type": "x"}, metadata("base_image"), metadata(nil)), text("改")},
			"user[" + base + "|text:" + referenceTestBaseText + "|text:改]", []string{interactionImageReference.baseOnlyNote()}},
		{"没写角色", []any{image(testImage, map[string]any{"type": "image_metadata"}, metadata("REFERENCE_TYPE_UNSPECIFIED")), text("改")}, "user[" + base + "|text:改]", nil},
		{"写在文字上不算", []any{map[string]any{"type": "text", "text": "改", "annotations": []any{metadata("bogus")}}}, "user[text:改]", nil},
		{"model 消息里的忽略", []any{step("user_input", text("画")), step("model_output", image(testImage, metadata("bogus"))), step("user_input", text("改"))},
			"user[text:画] assistant[" + base + "] user[text:改]",
			[]string{"annotations.reference_type 只对用户消息里的图片生效，model 消息里的已忽略"}},
	} {
		status, response, request := send(imageOptionsNB3, "", test.input...)
		if status != http.StatusOK {
			t.Fatalf("%s：%d %s", test.name, status, response)
		}
		notes := slices.DeleteFunc(slices.Clone(request.Notes), func(note string) bool { return strings.HasPrefix(note, imageSignatureMissingNote) })
		if got := describeContents(request.Contents); got != test.want || !slices.Equal(notes, test.notes) {
			t.Fatalf("%s：\n%s\n期望\n%s\n说明 %q，期望 %q", test.name, got, test.want, notes, test.notes)
		}
	}
	for _, test := range []struct {
		name  string
		input []any
		path  string
	}{
		{"内容块", []any{text("改"), image(testImage, metadata("forbidden"))}, "input[1]"},
		{"步骤", []any{map[string]any{"type": "thought", "signature": "s"}, step("user_input", text("画"), text("")),
			step("user_input", text("改"), image(testImage, metadata("base_image")), image(testImage, metadata(7)))}, "input[2].content[2]"},
	} {
		status, response, request := send(imageOptionsNB3, "", test.input...)
		want := test.path + ".annotations: reference_type must be base_image or mask"
		if status != http.StatusBadRequest || request != nil || strings.TrimSpace(response) != interactionImageError(t, want) {
			t.Fatalf("%s：%d %s，期望 %q", test.name, status, response, want)
		}
	}

	// 续接：上一轮的说明仍在；这一轮写错时的下标不受续接历史影响
	_, response, _ := send(imageOptionsNB3, "", image(testImage, metadata("base_image")), image(referenceTestMask, metadata("mask")), text("把白色区域改成蓝天"))
	previous := interactionImageID(t, response, false)
	if status, response, request := send(imageOptionsNB3, previous, text("再亮一点")); status != http.StatusOK ||
		describeContents(request.Contents) != edited+" assistant[text:改好了] user[text:再亮一点]" {
		t.Fatalf("续接：%d %s %+v", status, response, request)
	}
	// 换成别的模型接着聊：历史照存下的发送，不写说明
	if status, _, request := send(imageOptionsText, previous, text("图里有什么")); status != http.StatusOK || len(request.Notes) != 0 ||
		describeContents(request.Contents) != edited+" assistant[text:改好了] user[text:图里有什么]" {
		t.Fatalf("换模型续接：%d %+v", status, request)
	}
	if status, response, _ := send(imageOptionsNB3, previous, image(testImage, metadata("x"))); status != http.StatusBadRequest ||
		!strings.Contains(response, "input[0].annotations: reference_type") {
		t.Fatalf("续接时写错：%d %s", status, response)
	}

	// 其他模型：写错的也不报错；说明里的模型名去掉末尾的 [1m]
	for _, model := range []string{imageOptionsOld, imageOptionsText, "missing-model", "missing-model[1m]", imageOptionsNB3 + "-4k"} {
		_, _, plain := send(model, "", image(testImage), image(referenceTestMask), text("改"))
		status, response, request := send(model, "", image(testImage, metadata("base_image")), image(referenceTestMask, metadata("bogus")), text("改"))
		if status != http.StatusOK || !reflect.DeepEqual(interactionImageComparable(request), interactionImageComparable(plain)) {
			t.Fatalf("%s：%d %s", model, status, response)
		}
		if want := []string{imageOptionsIgnoredNote([]string{"annotations.reference_type"}, strings.TrimSuffix(model, "[1m]"))}; !slices.Equal(request.Notes, want) || len(plain.Notes) != 0 {
			t.Fatalf("%s：说明 %q，期望 %q", model, request.Notes, want)
		}
	}
}

// TestInteractionSearchTypes google_search 的 search_types：NB3 写了 image_search 时开图片搜索，只写它时不搜网页，没写或只有不支持的取值时搜网页，
// 不支持的取值写一行说明，写错类型时 400；其他模型照旧只搜网页，要求了别的才写一行说明；Responses 不认，回显的 tools 照旧不带
func TestInteractionSearchTypes(t *testing.T) {
	service, handler := interactionImagesService(t)
	web := &aistudio.GoogleSearchOptions{WebSearch: true}
	for _, test := range []struct {
		tools  string
		google []string
		search *aistudio.GoogleSearchOptions
		note   bool
		// noted 为其他模型写一行说明
		noted bool
	}{
		{`{"type":"google_search"}`, []string{"google_search"}, web, false, false},
		{`{"type":"google_search","search_types":null}`, []string{"google_search"}, web, false, false},
		{`{"type":"google_search","search_types":[]}`, []string{"google_search"}, web, false, false},
		{`{"type":"google_search","search_types":["web_search"]}`, []string{"google_search"}, web, false, false},
		{`{"type":"google_search","search_types":["web_search","image_search"]}`, []string{"google_search", "image_search"}, web, false, true},
		{`{"type":"google_search","search_types":["image_search"]}`, []string{"image_search"}, nil, false, true},
		{`{"type":"google_search","search_types":"image_search"}`, []string{"image_search"}, nil, false, true},
		{`{"type":"google_search","search_types":["image_search","enterprise_web_search"]}`, []string{"image_search"}, nil, true, true},
		{`{"type":"google_search","search_types":["enterprise_web_search"]}`, []string{"google_search"}, web, true, true},
		{`{"type":"code_execution"},{"type":"google_search","search_types":["image_search"]},{"type":"url_context"}`,
			[]string{"code_execution", "url_context", "image_search"}, nil, false, true},
		{`{"type":"google_search"},{"type":"google_search","search_types":["image_search"]}`, []string{"google_search", "image_search"}, web, false, true},
		{`{"type":"google_search","search_types":["enterprise_web_search"]},{"type":"google_search","search_types":["image_search"]}`,
			[]string{"google_search", "image_search"}, web, true, true},
		{`{"type":"google_search","search_types":["image_search"]},{"type":"google_search","search_types":["web_search"]}`,
			[]string{"google_search", "image_search"}, web, false, true},
	} {
		body := func(model string) string { return interactionImageBody(model, `,"tools":[`+test.tools+`]`) }
		status, response, request := interactionImageSend(t, handler, service, body(imageOptionsNB3))
		if status != http.StatusOK {
			t.Fatalf("%s：%d %s", test.tools, status, response)
		}
		var notes []string
		if test.note {
			notes = []string{"google_search.search_types 只支持 web_search 与 image_search，其他取值已忽略"}
		}
		if !slices.Equal(request.Tools.Google, test.google) || !reflect.DeepEqual(request.Tools.GoogleSearch, test.search) || !slices.Equal(request.Notes, notes) {
			t.Fatalf("%s：%v %+v 说明 %q；期望 %v %+v %q", test.tools, request.Tools.Google, request.Tools.GoogleSearch, request.Notes, test.google, test.search, notes)
		}
		for _, model := range []string{imageOptionsOld, imageOptionsText, "missing-model"} {
			_, _, request := interactionImageSend(t, handler, service, body(model))
			if slices.Contains(request.Tools.Google, "image_search") || !slices.Contains(request.Tools.Google, "google_search") || !reflect.DeepEqual(request.Tools.GoogleSearch, web) {
				t.Fatalf("%s %s：应照旧只搜网页：%+v", model, test.tools, request.Tools)
			}
			var notes []string
			if test.noted {
				notes = []string{imageOptionsIgnoredNote([]string{"google_search.search_types"}, model)}
			}
			if !slices.Equal(request.Notes, notes) {
				t.Fatalf("%s %s：说明 %q，期望 %q", model, test.tools, request.Notes, notes)
			}
		}
	}
	for _, value := range []string{`{"image_search":{}}`, `[1]`, `7`} {
		fields := `,"tools":[{"type":"google_search","search_types":` + value + `}]`
		status, response, _ := interactionImageSend(t, handler, service, interactionImageBody(imageOptionsNB3, fields))
		if want := "google_search.search_types must be an array of web_search or image_search"; status != http.StatusBadRequest ||
			strings.TrimSpace(response) != interactionImageError(t, want) {
			t.Fatalf("%s：%d %s，期望 %q", value, status, response, want)
		}
		status, _, request := interactionImageSend(t, handler, service, interactionImageBody(imageOptionsOld, fields))
		if status != http.StatusOK || !slices.Equal(request.Tools.Google, []string{"google_search"}) || len(request.Notes) != 1 {
			t.Fatalf("旧图片模型 %s：%d %+v", value, status, request)
		}
	}

	recorder := postJSON(t, handler, "/v1/responses", `{"model":"`+imageOptionsNB3+`","input":"hi","tools":[`+
		`{"type":"web_search","search_types":["image_search"]},{"type":"namespace","name":"n","tools":[{"type":"function","name":"f","search_types":["image_search"]}]}]}`, nil)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "search_types") || !strings.Contains(recorder.Body.String(), `"tools":[{"type":"web_search"}`) ||
		slices.Contains(service.last.Tools.Google, "image_search") {
		t.Fatalf("Responses：%d %s", recorder.Code, recorder.Body.String())
	}
}

// TestInteractionImageNotesDocumented docs/logging.md 登记了 Interactions 入口新写的几行说明；说明不含 new-api 的自动禁用关键词
func TestInteractionImageNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{
		interactionSearchTypesNote, interactionImageReference.modelTurnNote(), geminiImageReference.modelTurnNote(),
		imageOptionsIgnoredNote([]string{interactionImageReference.role}, "<模型>"),
		imageConfigOverlapNote([]string{"<字段>"}),
	} {
		assertNoRelayKeywords(t, note, note)
		if !strings.Contains(string(data), "| `"+note+"` |") {
			t.Errorf("docs/logging.md 没有 %q", note)
		}
	}
}

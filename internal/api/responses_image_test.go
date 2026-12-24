package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Responses 在图片模型上的出图写法（responses_image.go）：image_generation 工具与指定它的 tool_choice、把 input 里的 image_generation_call 还原成
// 图片；文本模型与 Interactions 照旧

// responsesImagesOmni 为测试目录里的 Omni 模型
const responsesImagesOmni = "golden-omni"

// responsesImagesService 返回目录为 openAIImagesModels 加 Omni 的生成服务，每次生成都给一张带签名的 JPEG
func responsesImagesService(t *testing.T) (*imageEventsService, http.Handler) {
	t.Helper()
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: convertTestJPEG(t, 8)}, ThoughtSignature: "sig-image"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = append(openAIImagesModels(), aistudio.Model{ID: responsesImagesOmni, Methods: []string{"generateContent"},
		Capabilities: map[string]bool{"image_route": true, "video_route": true, "interactions_api": true}})
	return service, NewHandler(service, Config{APIKey: "sk-test"})
}

// responsesImageSend 发一次请求，返回状态、响应与交给生成服务的请求（没有调用时为 nil；去掉每次不同的 ID）
func responsesImageSend(t *testing.T, handler http.Handler, service *imageEventsService, path string, body string) (int, string, *aistudio.GenerateRequest) {
	t.Helper()
	service.last = nil
	recorder := postJSON(t, handler, path, body, nil)
	if service.last != nil {
		service.last.ID = ""
	}
	return recorder.Code, strings.TrimSpace(recorder.Body.String()), service.last
}

func responsesImageBody(model string, fields string) string {
	return `{"model":"` + model + `","input":"draw a cat"` + fields + `}`
}

// responsesImageError 返回 OpenAI 格式的 400 错误体
func responsesImageError(t *testing.T, message string) string {
	t.Helper()
	return `{"error":{"code":null,"message":` + mustJSONText(t, message) + `,"param":null,"type":"invalid_request_error"}}`
}

// TestResponsesImageTool image_generation 工具在图片模型（NB3 的正式 ID、models/ 前缀、目录别名）上摘掉、图片设置照 /v1/images/generations 映射；除图片设置、
// 说明与“要图片”的模态外，交给生成服务的请求与没有这个工具时相同；写错时在选号前返回英文 400，文案不带客户端的值。流式与非流式相同
func TestResponsesImageTool(t *testing.T) {
	service, handler := responsesImagesService(t)
	tool := func(fields string) string { return `,"tools":[{"type":"image_generation"` + fields + `}]` }
	for _, test := range []struct {
		name, fields string
		image        *aistudio.ImageConfig
		notes        []string
		err          string
	}{
		{"没有设置", tool(``), nil, nil, ""},
		{"都为 null 或 auto", tool(`,"size":"auto","quality":"auto","background":null,"output_format":null,"output_compression":null,"input_image_mask":null`), nil, nil, ""},
		{"忽略的字段", tool(`,"model":"golden-image-tool","action":"edit","moderation":"low","partial_images":2,"input_fidelity":"high"`), nil, nil, ""},
		{"尺寸、质量与背景", tool(`,"size":"1536x1024","quality":"high","background":"transparent"`),
			&aistudio.ImageConfig{AspectRatio: "3:2", ImageSize: "4K", Background: "transparent"}, nil, ""},
		{"1K", tool(`,"size":"1024x1024"`), &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, nil, ""},
		{"8K", tool(`,"quality":"max","background":"auto"`), &aistudio.ImageConfig{ImageSize: "8K", Background: "auto"}, nil, ""},
		{"512", tool(`,"size":"512x512"`), &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, []string{aistudio.ImageV3Size512Note}, ""},
		{"格式", tool(`,"output_format":"png","output_compression":50`), nil, nil, ""},
		{"webp", tool(`,"output_format":"webp"`), nil, []string{imageOutputWebPNote}, ""},
		{"SVG", tool(`,"output_format":"svg"`), &aistudio.ImageConfig{Task: "svg_layering"}, nil, ""},
		{"遮罩", tool(`,"input_image_mask":{"image_url":"data:image/png;base64,AAAA"},"quality":"low"`), &aistudio.ImageConfig{ImageSize: "1K"},
			[]string{responsesImageMaskNote}, ""},
		{"声明了几个时取最后一个", `,"tools":[{"type":"image_generation","quality":"low","background":"opaque"},{"type":"image_generation","quality":"high"}]`,
			&aistudio.ImageConfig{ImageSize: "4K"}, nil, ""},
		{"尺寸写错", tool(`,"size":"forbidden"`), nil, nil,
			"image_generation tool: size must be auto or WIDTHxHEIGHT, for example 1024x1024, 1536x1024 or 1024x1792"},
		{"尺寸不是字符串", tool(`,"size":1024`), nil, nil, "image_generation tool: size must be a string"},
		{"质量写错", tool(`,"quality":"ultra"`), nil, nil, "image_generation tool: quality must be auto, low, medium, high, xhigh or max"},
		{"质量不是字符串", tool(`,"quality":["low"]`), nil, nil, "image_generation tool: quality must be a string"},
		{"背景写错", tool(`,"background":1`), nil, nil, "image_generation tool: background must be auto, opaque or transparent"},
		{"格式写错", tool(`,"output_format":"bmp"`), nil, nil, "image_generation tool: output_format must be png, jpeg, webp, gif or svg"},
		{"格式不是字符串", tool(`,"output_format":{}`), nil, nil, "image_generation tool: output_format must be a string"},
		{"压缩质量写错", tool(`,"output_compression":101`), nil, nil, "image_generation tool: output_compression must be between 0 and 100"},
	} {
		for _, model := range []string{imageOptionsNB3, "models/" + imageOptionsNB3, openAIImagesAlias} {
			for _, stream := range []string{"", `,"stream":true`} {
				status, response, request := responsesImageSend(t, handler, service, "/v1/responses", responsesImageBody(model, test.fields+stream))
				if test.err != "" {
					if status != http.StatusBadRequest || response != responsesImageError(t, test.err) || request != nil {
						t.Fatalf("%s（%s）：%d %s，期望 %q", test.name, model, status, response, test.err)
					}
					expectNoRelayKeywords(t, test.name, test.err)
					continue
				}
				if status != http.StatusOK || request == nil {
					t.Fatalf("%s（%s）：%d %s", test.name, model, status, response)
				}
				if !reflect.DeepEqual(request.Config.ImageConfig, test.image) || !slices.Equal(request.Notes, test.notes) {
					t.Fatalf("%s（%s）：图片设置 %+v 说明 %q；期望 %+v %q", test.name, model, request.Config.ImageConfig, request.Notes, test.image, test.notes)
				}
				if !slices.Equal(request.Config.ResponseModalities, []aistudio.ResponseModality{aistudio.ResponseModalityImage}) {
					t.Fatalf("%s：模态 %v", test.name, request.Config.ResponseModalities)
				}
				_, _, plain := responsesImageSend(t, handler, service, "/v1/responses", responsesImageBody(model, stream))
				request.Config.ImageConfig, request.Config.ResponseModalities, request.Notes = nil, nil, nil
				if !reflect.DeepEqual(request, plain) {
					t.Fatalf("%s（%s）：其余部分应与没有这个工具时相同：\n%+v\n%+v", test.name, model, request, plain)
				}
			}
		}
	}
}

// TestResponsesImageToolChoice 指定 image_generation 的 tool_choice（没有声明工具也认）与声明了它时的 required 按 auto；其余工具照常声明，allowed_tools
// 没有列出的不发；auto、none 与指定函数照原样；与这个工具无关的写法照旧（required 不动，没有列出它的 allowed_tools 仍是 400）
func TestResponsesImageToolChoice(t *testing.T) {
	service, handler := responsesImagesService(t)
	const all = `,"tools":[{"type":"web_search"},{"type":"image_generation","quality":"low"},{"type":"function","name":"save"},{"type":"url_context"}]`
	const unsupported = "named tool_choice requires type function and a name"
	for _, test := range []struct {
		name, fields string
		mode         string
		allowed      []string // 指定的函数
		google       []string
		functions    int
		image        bool // 认作要图片
		size         string
		err          string
	}{
		{"没有写", all, "auto", nil, []string{"google_search", "url_context"}, 1, true, "1K", ""},
		{"auto", all + `,"tool_choice":"auto"`, "auto", nil, []string{"google_search", "url_context"}, 1, true, "1K", ""},
		{"none", all + `,"tool_choice":"none"`, "none", nil, []string{"google_search", "url_context"}, 1, true, "1K", ""},
		{"required", all + `,"tool_choice":"required"`, "auto", nil, []string{"google_search", "url_context"}, 1, true, "1K", ""},
		{"指定它", all + `,"tool_choice":{"type":"image_generation"}`, "auto", nil, []string{"google_search", "url_context"}, 1, true, "1K", ""},
		{"指定函数", all + `,"tool_choice":{"type":"function","name":"save"}`, "required", []string{"save"}, []string{"google_search", "url_context"}, 1, true, "1K", ""},
		{"没有声明工具也认", `,"tool_choice":{"type":"image_generation"}`, "auto", nil, nil, 0, true, "", ""},
		{"allowed_tools", all + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"image_generation"},{"type":"web_search"}]}`,
			"auto", nil, []string{"google_search"}, 0, true, "1K", ""},
		{"allowed_tools 里的函数", all + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"save"},{"type":"image_generation"},{"type":"function","name":"other"}]}`,
			"auto", nil, nil, 1, true, "1K", ""},
		{"allowed_tools 里只有别的函数", all + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"image_generation"},{"type":"function","name":"other"}]}`,
			"auto", nil, nil, 0, true, "1K", ""},
		{"allowed_tools 没有列出它", all + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search"}]}`, "", nil, nil, 0, false, "", unsupported},
		{"写错", all + `,"tool_choice":"image_generation"`, "", nil, nil, 0, false, "", `unsupported tool_choice "image_generation"`},
		{"没有声明它时的 required", `,"tools":[{"type":"web_search"}],"tool_choice":"required"`, "required", nil, []string{"google_search"}, 0, false, "", ""},
		{"别的内置工具", `,"tool_choice":{"type":"code_interpreter"}`, "", nil, nil, 0, false, "", unsupported},
	} {
		status, response, request := responsesImageSend(t, handler, service, "/v1/responses", responsesImageBody(imageOptionsNB3, test.fields))
		if test.err != "" {
			if status != http.StatusBadRequest || response != responsesImageError(t, test.err) || request != nil {
				t.Fatalf("%s：%d %s，期望 %q", test.name, status, response, test.err)
			}
			continue
		}
		if status != http.StatusOK || request == nil {
			t.Fatalf("%s：%d %s", test.name, status, response)
		}
		size := ""
		if request.Config.ImageConfig != nil {
			size = request.Config.ImageConfig.ImageSize
		}
		config := request.Tools.ToolConfig
		if config.Mode != test.mode || !slices.Equal(config.AllowedFunctionNames, test.allowed) || !slices.Equal(request.Tools.Google, test.google) ||
			len(request.Tools.Functions) != test.functions || size != test.size || (request.Config.ResponseModalities != nil) != test.image {
			t.Fatalf("%s：工具 %+v，分辨率 %q，模态 %v", test.name, request.Tools, size, request.Config.ResponseModalities)
		}
	}
}

// TestResponsesImageToolOtherModels 旧图片模型（含目录别名）认这个工具：size、quality 照 /v1/images/generations 的原有映射，别的忽略。文本模型、Omni、
// 目录里没有的名称、NB3 带图片后缀的名称与目录取不到时照旧 400；Interactions 与 Responses 共用工具映射，NB3 上也照旧 400
func TestResponsesImageToolOtherModels(t *testing.T) {
	service, handler := responsesImagesService(t)
	const settings = `,"tools":[{"type":"image_generation","size":"1024x1792","background":{"a":1},"output_compression":"x","output_format":"jpeg"}],"tool_choice":{"type":"image_generation"}`
	for _, model := range []string{imageOptionsOld, "golden-banana-latest"} {
		status, response, request := responsesImageSend(t, handler, service, "/v1/responses", responsesImageBody(model, settings))
		want := &aistudio.ImageConfig{AspectRatio: "9:16"}
		if status != http.StatusOK || request == nil || !reflect.DeepEqual(request.Config.ImageConfig, want) || len(request.Notes) != 2 ||
			!strings.Contains(request.Notes[0], "1024x1792") || !strings.Contains(request.Notes[1], "output_format=jpeg") {
			t.Fatalf("%s：%d %s %+v", model, status, response, request)
		}
		status, response, _ = responsesImageSend(t, handler, service, "/v1/responses", responsesImageBody(model, `,"tools":[{"type":"image_generation","quality":"max"}]`))
		if status != http.StatusBadRequest || response != responsesImageError(t, "image_generation tool: quality must be auto, low, medium or high") {
			t.Fatalf("%s 的 quality max 应与 /v1/images/generations 一样报错：%d %s", model, status, response)
		}
	}
	// 说明接在已有的后面：还原不到的图片与 size 各一行
	_, _, request := responsesImageSend(t, handler, service, "/v1/responses", `{"model":"`+imageOptionsOld+
		`","input":[{"type":"image_generation_call","id":"ig_1"},{"role":"user","content":"draw"}],"tools":[{"type":"image_generation","size":"1024x1792"}]`+`}`)
	if request == nil || len(request.Notes) != 2 || !strings.HasPrefix(request.Notes[0], responsesImageMissingNote) || !strings.Contains(request.Notes[1], "1024x1792") {
		t.Fatalf("说明 %+v", request)
	}

	const unsupported = `unsupported tool type "image_generation"`
	const named = "named tool_choice requires type function and a name"
	missing := &imageEventsService{events: service.events}
	offline := NewHandler(&imageOptionsCatalogService{err: errors.New("目录取不到")}, Config{APIKey: "sk-test"})
	for _, test := range []struct {
		model   string
		handler http.Handler
	}{
		{imageOptionsText, handler}, {responsesImagesOmni, handler}, {"golden-missing", handler}, {imageOptionsNB3 + "-4k", handler}, {imageOptionsNB3, offline},
	} {
		for fields, want := range map[string]string{
			`,"tools":[{"type":"image_generation","size":1}]`:                                                                 unsupported,
			`,"tools":[{"type":"image_generation"}],"tool_choice":{"type":"image_generation"}`:                                unsupported,
			`,"tool_choice":{"type":"image_generation"}`:                                                                      named,
			`,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"image_generation"}]}`:                     named,
			`,"tools":[{"type":"namespace","name":"a","tools":[{"type":"image_generation"}]}],"tool_choice":"required"`:       `namespace "a" tool type "image_generation" is not supported`,
			`,"tools":[{"type":"function","name":"x"},{"type":"image_generation"}],"tool_choice":{"type":"image_generation"}`: unsupported,
		} {
			status, response, request := responsesImageSend(t, test.handler, missing, "/v1/responses", responsesImageBody(test.model, fields))
			if status != http.StatusBadRequest || response != responsesImageError(t, want) || request != nil || service.last != nil && service.last.Model == test.model {
				t.Fatalf("%s%s：%d %s", test.model, fields, status, response)
			}
		}
	}
	for fields, want := range map[string]string{
		`,"tools":[{"type":"image_generation"}]`:                           `unsupported interaction tool "image_generation"`,
		`,"generation_config":{"tool_choice":{"type":"image_generation"}}`: "generation_config.tool_choice must be auto or none",
	} {
		status, response, request := responsesImageSend(t, handler, service, "/v1beta/interactions", responsesImageBody(imageOptionsNB3, fields))
		if status != http.StatusBadRequest || response != interactionImageError(t, want) || request != nil {
			t.Fatalf("Interactions%s：%d %s", fields, status, response)
		}
	}
	// 共用的映射本身不认这个工具
	if _, err := mapResponsesTools([]responsesTool{{Type: "image_generation"}}, nil); err == nil || err.Error() != unsupported {
		t.Fatalf("mapResponsesTools：%v", err)
	}
}

// responsesImageReply 为响应对象里测试要看的部分
type responsesImageReply struct {
	ID         string           `json:"id"`
	Tools      json.RawMessage  `json:"tools"`
	ToolChoice json.RawMessage  `json:"tool_choice"`
	Output     []map[string]any `json:"output"`
}

// responsesImagePost 发一次请求，返回响应对象；流式时为 response.completed 里的，并核对 output_item.done 与它一致、开头的事件回显同样的工具
func responsesImagePost(t *testing.T, handler http.Handler, body string) responsesImageReply {
	t.Helper()
	recorder := postJSON(t, handler, "/v1/responses", body, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s：%d %s", body, recorder.Code, recorder.Body.String())
	}
	var reply responsesImageReply
	if !strings.Contains(body, `"stream":true`) {
		if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	events := sseData(t, recorder.Body.String())
	last := events[len(events)-1]
	if last["type"] != "response.completed" {
		t.Fatalf("流没有正常结束：%s", recorder.Body.String())
	}
	if err := json.Unmarshal([]byte(mustJSONText(t, last["response"])), &reply); err != nil {
		t.Fatal(err)
	}
	var done []map[string]any
	for _, event := range events {
		switch event["type"] {
		case "response.output_item.done":
			done = append(done, event["item"].(map[string]any))
		case "response.created", "response.in_progress":
			if echoed := mustJSONText(t, event["response"].(map[string]any)["tools"]); echoed != string(reply.Tools) {
				t.Fatalf("%v 回显的工具 %s，期望 %s", event["type"], echoed, reply.Tools)
			}
		}
	}
	if !reflect.DeepEqual(done, reply.Output) {
		t.Fatalf("output_item.done 与 response.completed 不一致：\n%v\n%v", done, reply.Output)
	}
	return reply
}

// TestResponsesImageOutput 工具要求了输出格式时在本机转换，输出项带实际格式的 output_format，没要求时没有这个字段；响应回显客户端写的工具设置（遮罩等
// 不支持的除外）与 tool_choice，不带这个工具的请求回显不变。流式与非流式相同
func TestResponsesImageOutput(t *testing.T) {
	service, handler := responsesImagesService(t)
	pngData, jpegData := convertTestPNG(t, 16), convertTestJPEG(t, 16)
	for _, test := range []struct {
		name, model, fields string
		source, want        string
		same                bool   // 图片字节与模型给的相同
		format              string // 输出项的 output_format，空串为没有
		tools               string
	}{
		{"没有工具", imageOptionsNB3, ``, "image/jpeg", "image/jpeg", true, "", `[]`},
		{"别的工具", imageOptionsNB3, `,"tools":[{"type":"web_search","size":"x","output_format":"png"}]`, "image/jpeg", "image/jpeg", true, "", `[{"type":"web_search"}]`},
		{"没写格式", imageOptionsNB3, `,"tools":[{"type":"image_generation","size":"1024x1024","output_format":""}]`, "image/jpeg", "image/jpeg", true, "",
			`[{"output_format":"","size":"1024x1024","type":"image_generation"}]`},
		{"转 PNG", imageOptionsNB3, `,"tools":[{"type":"url_context"},{"type":"image_generation","output_format":"png","quality":"low","background":"opaque","model":"golden-image-tool","input_image_mask":{"file_id":"a"}}]`,
			"image/jpeg", "image/png", false, "png", `[{"type":"url_context"},{"background":"opaque","output_format":"png","quality":"low","type":"image_generation"}]`},
		{"转 JPEG", openAIImagesAlias, `,"tools":[{"type":"image_generation","output_format":"jpeg","output_compression":40}]`, "image/png", "image/jpeg", false, "jpeg",
			`[{"output_compression":40,"output_format":"jpeg","type":"image_generation"}]`},
		{"webp 不转换", imageOptionsNB3, `,"tools":[{"type":"image_generation","output_format":"webp"}]`, "image/jpeg", "image/jpeg", true, "jpeg",
			`[{"output_format":"webp","type":"image_generation"}]`},
		{"旧图片模型不转换", imageOptionsOld, `,"tools":[{"type":"image_generation","output_format":"jpeg"}]`, "image/png", "image/png", true, "png",
			`[{"output_format":"jpeg","type":"image_generation"}]`},
	} {
		source := map[string][]byte{"image/png": pngData, "image/jpeg": jpegData}[test.source]
		service.events = []aistudio.Event{
			{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: test.source, Data: source}},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}
		for _, stream := range []string{"", `,"stream":true`} {
			reply := responsesImagePost(t, handler, responsesImageBody(test.model, `,"tool_choice":"auto"`+test.fields+stream))
			if len(reply.Output) != 1 || reply.Output[0]["type"] != "image_generation_call" || reply.Output[0]["id"] != "ig_"+reply.ID+"_0" {
				t.Fatalf("%s：输出 %v", test.name, reply.Output)
			}
			data, err := base64.StdEncoding.DecodeString(reply.Output[0]["result"].(string))
			_, kind, decodeErr := image.DecodeConfig(bytes.NewReader(data))
			if err != nil || decodeErr != nil || "image/"+kind != test.want || bytes.Equal(data, source) != test.same {
				t.Fatalf("%s：图片是 %s，与模型给的相同=%v：%v %v", test.name, kind, bytes.Equal(data, source), err, decodeErr)
			}
			format, written := reply.Output[0]["output_format"]
			if written != (test.format != "") || written && format != test.format {
				t.Fatalf("%s：output_format = %v，期望 %q", test.name, format, test.format)
			}
			if string(reply.Tools) != test.tools || string(reply.ToolChoice) != `"auto"` {
				t.Fatalf("%s：回显 %s %s，期望 %s", test.name, reply.Tools, reply.ToolChoice, test.tools)
			}
		}
	}
}

// responsesImageHistory 发一次请求，返回交给生成服务的历史与两类说明
func responsesImageHistory(t *testing.T, handler http.Handler, service *imageEventsService, model, items, fields string) (string, []string, []string) {
	t.Helper()
	status, response, request := responsesImageSend(t, handler, service, "/v1/responses", `{"model":"`+model+`","input":[`+items+`]`+fields+`}`)
	if status != http.StatusOK || request == nil {
		t.Fatalf("%s：%d %s", items, status, response)
	}
	return describeContents(request.Contents), request.Notes, request.InfoNotes
}

// TestResponsesImageHistory input 里的 image_generation_call 在图片模型上还原成模型消息里的图片：标准与 URL 安全的 Base64、data URL 都认，类型按内容认；
// 官方示例把它写在这次的要求之后，这时用户消息排到最后；没有内容又查不到、不是图片的跳过并写一行说明。旧图片模型同样还原，没有签名的说明；文本模型、Omni
// 与目录里没有的名称照旧跳过、没有说明
func TestResponsesImageHistory(t *testing.T) {
	service, handler := responsesImagesService(t)
	png, jpeg := "inline:image/png:"+mediaHash(modelMediaPNG), "inline:image/jpeg:"+mediaHash(modelMediaJPEG)
	call := func(result string) string {
		return `{"type":"image_generation_call","id":"ig_other_0","status":"completed","result":` + mustJSONText(t, result) + `}`
	}
	encode := base64.StdEncoding.EncodeToString
	pngCall, jpegCall := call(encode(modelMediaPNG)), call(encode(modelMediaJPEG))
	const draw, edit = `{"role":"user","content":"画"}`, `{"role":"user","content":"改"}`
	const said = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"好了"}]}`
	missing := func(count string) []string { return []string{responsesImageMissingNote + "：" + count + " 张"} }
	for _, test := range []struct {
		name, items string
		want        string // NB3 与旧图片模型
		skipped     string // 其他模型
		notes       []string
	}{
		{"输出原样放回", draw + `,{"type":"reasoning","summary":[]},` + said + `,` + pngCall + `,` + edit,
			"user[text:画] assistant[text:好了|" + png + "] user[text:改]", "user[text:画] assistant[text:好了] user[text:改]", nil},
		{"两张", draw + `,` + pngCall + `,` + jpegCall + `,` + edit, "user[text:画] assistant[" + png + "|" + jpeg + "] user[text:改]", "user[text:画] user[text:改]", nil},
		{"data URL", draw + `,` + call("data:image/webp;base64,"+encode(modelMediaPNG)) + `,` + edit,
			"user[text:画] assistant[" + png + "] user[text:改]", "user[text:画] user[text:改]", nil},
		{"URL 安全、没有填充", draw + `,` + call(base64.RawURLEncoding.EncodeToString(modelMediaPNG)) + `,` + edit,
			"user[text:画] assistant[" + png + "] user[text:改]", "user[text:画] user[text:改]", nil},
		{"SVG", draw + `,` + call(encode([]byte("\uFEFF"+svgHistorySample))) + `,` + pngCall + `,` + edit,
			"user[text:画] assistant[" + svgFence(svgHistorySample) + "|" + png + "] user[text:改]", "user[text:画] user[text:改]", nil},
		{"图片之后有两条用户消息", draw + `,` + pngCall + `,{"role":"user","content":"再等等"},` + edit,
			"user[text:画] assistant[" + png + "] user[text:再等等] user[text:改]", "user[text:画] user[text:再等等] user[text:改]", nil},
		// 图片写在这次的要求之后
		{"要求在前", edit + `,` + pngCall, "assistant[" + png + "] user[text:改]", "user[text:改]", nil},
		{"要求在前、两张与跳过的项", draw + `,` + said + `,` + edit + `,` + pngCall + `,{"type":"web_search_call","id":"ws_1"},` + jpegCall + `,{"role":"system","content":"s"}`,
			"user[text:画] assistant[text:好了|" + png + "|" + jpeg + "] user[text:改]", "user[text:画] assistant[text:好了] user[text:改]", nil},
		{"图片之前是工具结果", draw + `,{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"1"},` + pngCall,
			"user[text:画] assistant[] tool[] assistant[" + png + "] user[text:" + prefillContinuationPrompt + "]", "user[text:画] assistant[] tool[]", nil},
		// 还原不到
		{"没有内容", draw + `,{"type":"image_generation_call","id":"ig_resp_1_2_0","status":"completed"},` + edit, "user[text:画] user[text:改]", "user[text:画] user[text:改]", missing("1")},
		{"不是图片", draw + `,` + call("aGk=") + `,` + call("***") + `,{"type":"image_generation_call","id":7,"result":{"a":1}},{"type":"image_generation_call","result":null},` + pngCall + `,` + edit,
			"user[text:画] assistant[" + png + "] user[text:改]", "user[text:画] user[text:改]", missing("4")},
		{"没有 id", `{"type":"image_generation_call","result":` + mustJSONText(t, encode(modelMediaPNG)) + `},{"type":"image_generation_call","result":"x"},` + edit,
			"assistant[" + png + "] user[text:改]", "user[text:改]", missing("1")},
		{"引用找不到的图片", draw + `,{"type":"item_reference","id":"ig_resp_1_2_0"},{"type":"item_reference","id":"msg_resp_1_2"},{"type":"item_reference"},` + edit,
			"user[text:画] user[text:改]", "user[text:画] user[text:改]", missing("1")},
	} {
		for _, model := range []string{imageOptionsNB3, imageOptionsOld, imageOptionsText, responsesImagesOmni, "golden-missing"} {
			got, notes, info := responsesImageHistory(t, handler, service, model, test.items, `,"store":false`)
			picture := model == imageOptionsNB3 || model == imageOptionsOld
			if !picture {
				if test.skipped != "" && got != test.skipped || len(notes)+len(info) != 0 {
					t.Fatalf("%s（%s）：%s，说明 %q %q", test.name, model, got, notes, info)
				}
				continue
			}
			if test.want != "" && got != test.want {
				t.Fatalf("%s（%s）：\n%s\n期望\n%s", test.name, model, got, test.want)
			}
			notes = slices.DeleteFunc(notes, func(note string) bool {
				return model == imageOptionsNB3 && strings.HasPrefix(note, imageSignatureMissingNote)
			})
			if !slices.Equal(notes, test.notes) {
				t.Fatalf("%s（%s）：说明 %q，期望 %q", test.name, model, notes, test.notes)
			}
			if svg := slices.Contains(info, svgHistoryNote(1)); svg != (test.name == "SVG") {
				t.Fatalf("%s（%s）：INFO 说明 %q", test.name, model, info)
			}
		}
	}
}

// TestResponsesImageHistoryByID 只有 id 的 image_generation_call（官方示例的写法）与引用它的 item_reference（AI SDK 默认的写法）从本服务保存的回复里取出
// 图片：取的是模型原来的输出（没有转换格式）、带着思考签名，服务重启后同样；几张图按序号取，重复引用只放一次；previous_response_id 的续接链里已有的
// 不再放一次（带着内容放回也一样，指定更早一张的见 TestResponsesImageRepeat）；store:false 没有保存、序号超出的写一行说明
func TestResponsesImageHistoryByID(t *testing.T) {
	service, _ := responsesImagesService(t)
	saved := newMemoryStatePersister()
	handler := NewHandler(service, Config{APIKey: "sk-test", ResponseStates: saved})
	pngData, jpegData := convertTestPNG(t, 8), convertTestJPEG(t, 8)
	service.events = []aistudio.Event{
		{Kind: aistudio.EventText, Text: "两张"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}, ThoughtSignature: "sig-one"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: jpegData}, ThoughtSignature: "sig-two"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}
	first := responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, `,"tools":[{"type":"image_generation","output_format":"png"}]`))
	ids := []string{"ig_" + first.ID + "_0", "ig_" + first.ID + "_1"}
	converted, _ := first.Output[2]["result"].(string)
	if len(first.Output) != 3 || first.Output[2]["id"] != ids[1] || !strings.HasPrefix(converted, "iVBORw0KGgo") {
		t.Fatalf("测试前提：第二张应转成 PNG：%v", first.Output)
	}
	one, two := "inline:image/png:"+mediaHash(pngData)+"+sig:sig-one", "inline:image/jpeg:"+mediaHash(jpegData)+"+sig:sig-two"
	call := func(id string) string { return `{"type":"image_generation_call","id":"` + id + `"}` }
	reference := func(id string) string { return `{"type":"item_reference","id":"` + id + `"}` }
	const edit = `{"role":"user","content":"改"}`
	history := "user[text:draw a cat] assistant[text:两张|" + one + "|" + two + "]"
	missing := []string{responsesImageMissingNote + "：1 张"}
	restarted := NewHandler(service, Config{APIKey: "sk-test", ResponseStates: saved})
	for _, test := range []struct {
		name, items, fields string
		want                string
		notes               []string
	}{
		{"官方示例", edit + `,` + call(ids[1]), ``, "assistant[" + two + "] user[text:改]", nil},
		{"AI SDK", `{"role":"user","content":"画"},` + reference("msg_"+first.ID) + `,` + reference(ids[0]) + `,` + reference(ids[1]) + `,` + edit, ``,
			"user[text:画] assistant[" + one + "|" + two + "] user[text:改]", nil},
		{"重复引用", call(ids[0]) + `,` + reference(ids[0]) + `,` + edit, ``, "assistant[" + one + "] user[text:改]", nil},
		{"内容认不出时按 id", `{"type":"image_generation_call","id":"` + ids[0] + `","result":"[omitted]"},` + edit, ``, "assistant[" + one + "] user[text:改]", nil},
		{"带回保存的那一份", `{"type":"image_generation_call","id":"` + ids[0] + `","result":"` + base64.StdEncoding.EncodeToString(pngData) + `"},` + edit, ``,
			"assistant[" + one + "] user[text:改]", nil},
		{"续接链里已有", edit + `,` + call(ids[0]) + `,` + reference(ids[1]) + `,{"type":"image_generation_call","id":"` + ids[1] + `","result":"` + converted + `"}`,
			`,"previous_response_id":"` + first.ID + `"`, history + " user[text:改]", nil},
		{"序号超出", call("ig_"+first.ID+"_2") + `,` + edit, ``, "user[text:改]", missing},
		{"序号写错", call("ig_"+first.ID+"_-1") + `,` + edit, ``, "user[text:改]", missing},
		{"没有序号", call("ig_"+first.ID) + `,` + edit, ``, "user[text:改]", missing},
		{"序号不是数字", call("ig_"+first.ID+"_x") + `,` + edit, ``, "user[text:改]", missing},
	} {
		for name, handler := range map[string]http.Handler{"": handler, "重启后": restarted} {
			got, notes, info := responsesImageHistory(t, handler, service, imageOptionsNB3, test.items, `,"store":false`+test.fields)
			if got != test.want || !slices.Equal(notes, test.notes) || len(info) != 0 {
				t.Fatalf("%s%s：\n%s\n期望\n%s\n说明 %q %q", test.name, name, got, test.want, notes, info)
			}
		}
	}
	// 不在续接链里的回复照常取出
	second := responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, `,"previous_response_id":"`+first.ID+`"`))
	third := responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, ``))
	got, notes, _ := responsesImageHistory(t, handler, service, imageOptionsNB3, edit+`,`+call("ig_"+third.ID+"_0"), `,"previous_response_id":"`+second.ID+`"`)
	if want := history + " " + strings.TrimSuffix(history, "]") + "|" + one + "] user[text:改]"; got != want || len(notes) != 0 {
		t.Fatalf("续接链之外的回复：\n%s\n期望\n%s\n说明 %q", got, want, notes)
	}
	// store:false 没有保存
	third = responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, `,"store":false`))
	if got, notes, _ := responsesImageHistory(t, handler, service, imageOptionsNB3, call("ig_"+third.ID+"_0")+`,`+edit, ``); got != "user[text:改]" || !slices.Equal(notes, missing) {
		t.Fatalf("没有保存的回复：%s %q", got, notes)
	}
	// 那次回复没有输出：节点最后一条是用户自己的消息，不当成输出
	service.events = service.events[3:]
	empty := responsesImagePost(t, handler, `{"model":"`+imageOptionsNB3+`","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`+
		base64.StdEncoding.EncodeToString(pngData)+`"}]}]}`)
	if got, notes, _ := responsesImageHistory(t, handler, service, imageOptionsNB3, call("ig_"+empty.ID+"_0")+`,`+edit, ``); got != "user[text:改]" || !slices.Equal(notes, missing) {
		t.Fatalf("没有输出的回复：%s %q", got, notes)
	}
}

// TestResponsesImageSVG output_format 为 svg 时按分层 SVG 任务发送，输出项各带实际格式；下一轮不论带 previous_response_id 还是把输出放回 input，SVG 都改成
// 源码文字；没有用图片写法的续接照旧去掉 SVG、写原有的说明。回复里有图片而没有 SVG 时运行日志写一行，一张图都没有时不写
func TestResponsesImageSVG(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	service, handler := responsesImagesService(t)
	vector := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/svg+xml; charset=utf-8", Data: []byte(svgHistorySample)}, ThoughtSignature: "sig-svg"}
	preview := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: modelMediaPNG}, ThoughtSignature: "sig-png"}
	finish := aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	const tool = `,"tools":[{"type":"image_generation","output_format":"svg"}]`
	png := "inline:image/png:" + mediaHash(modelMediaPNG) + "+sig:sig-png"
	for _, stream := range []string{"", `,"stream":true`} {
		service.events = []aistudio.Event{vector, preview, finish}
		reply := responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, tool+stream))
		if len(reply.Output) != 2 || reply.Output[0]["output_format"] != "svg" || reply.Output[1]["output_format"] != "png" || logs.Len() != 0 {
			t.Fatalf("输出 %v，运行日志 %s", reply.Output, logs.String())
		}
		want := "user[text:draw a cat] assistant[" + svgFence(svgHistorySample) + "+sig:sig-svg|" + png + "] user[text:改]"
		const edit = `{"role":"user","content":"改"}`
		got, notes, info := responsesImageHistory(t, handler, service, imageOptionsNB3, edit, `,"previous_response_id":"`+reply.ID+`"`+tool)
		if got != want || len(notes) != 0 || !slices.Equal(info, []string{svgHistoryNote(1)}) {
			t.Fatalf("续接：\n%s\n期望\n%s\n说明 %q %q", got, want, notes, info)
		}
		items := `{"role":"user","content":"draw a cat"},` + mustJSONText(t, reply.Output[0]) + `,` + mustJSONText(t, reply.Output[1]) + `,` + edit
		if got, notes, _ = responsesImageHistory(t, handler, service, imageOptionsNB3, items, ``); got != want || len(notes) != 0 {
			t.Fatalf("放回 input：\n%s\n期望\n%s\n说明 %q", got, want, notes)
		}
		// 带 previous_response_id，又把续接链里已有的输出放回 input、没有声明工具：不再放一次，SVG 同样改成源码
		byID := func(item map[string]any) string {
			return `{"type":"image_generation_call","id":` + mustJSONText(t, item["id"]) + `}`
		}
		for name, back := range map[string]string{
			"带内容": mustJSONText(t, reply.Output[0]) + `,` + mustJSONText(t, reply.Output[1]), "只有 id": byID(reply.Output[0]) + `,` + byID(reply.Output[1]),
			"只有预览图的 id": byID(reply.Output[1]),
		} {
			got, notes, info = responsesImageHistory(t, handler, service, imageOptionsNB3, back+`,`+edit, `,"previous_response_id":"`+reply.ID+`"`)
			if got != want || len(notes) != 0 || !slices.Equal(info, []string{svgHistoryNote(1)}) {
				t.Fatalf("续接又放回 input（%s）：\n%s\n期望\n%s\n说明 %q %q", name, got, want, notes, info)
			}
		}
		got, notes, info = responsesImageHistory(t, handler, service, imageOptionsNB3, edit, `,"previous_response_id":"`+reply.ID+`"`)
		if want := "user[text:draw a cat] assistant[+sig:sig-svg|" + png + "] user[text:改]"; got != want || len(notes) != 1 ||
			!strings.Contains(notes[0], "上游不接受的内联媒体") || len(info) != 0 {
			t.Fatalf("没有用图片写法的续接应照旧：\n%s\n期望\n%s\n说明 %q %q", got, want, notes, info)
		}

		for _, test := range []struct {
			fields  string
			events  []aistudio.Event
			missing bool
		}{
			{tool, []aistudio.Event{preview, finish}, true},
			{tool, []aistudio.Event{{Kind: aistudio.EventText, Text: "no"}, finish}, false},
			{``, []aistudio.Event{preview, finish}, false},
		} {
			logs.Reset()
			service.events = test.events
			responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, test.fields+stream))
			if strings.Contains(logs.String(), imageSVGMissingNote) != test.missing {
				t.Fatalf("%s：运行日志 %s", test.fields, logs.String())
			}
			logs.Reset()
		}
	}
}

// TestResponsesImageStored 要求了格式转换时，续接状态保存模型原来的图片：下一轮带 previous_response_id 发回的是它；把响应里转换过的图片放回 input 时
// 发送的是客户端带回的那一份，思考签名同样还原
func TestResponsesImageStored(t *testing.T) {
	service, handler := responsesImagesService(t)
	jpegData := service.events[0].Media.Data
	for _, stream := range []string{"", `,"stream":true`} {
		reply := responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, `,"tools":[{"type":"image_generation","output_format":"png"}]`+stream))
		const edit = `{"role":"user","content":"改"}`
		got, notes, _ := responsesImageHistory(t, handler, service, imageOptionsNB3, edit, `,"previous_response_id":"`+reply.ID+`"`)
		if want := "user[text:draw a cat] assistant[inline:image/jpeg:" + mediaHash(jpegData) + "+sig:sig-image] user[text:改]"; got != want || len(notes) != 0 {
			t.Fatalf("续接：%s，期望 %s，说明 %q", got, want, notes)
		}
		converted, err := base64.StdEncoding.DecodeString(reply.Output[0]["result"].(string))
		if err != nil {
			t.Fatal(err)
		}
		got, notes, info := responsesImageHistory(t, handler, service, imageOptionsNB3, mustJSONText(t, reply.Output[0])+`,`+edit, ``)
		if want := "assistant[inline:image/png:" + mediaHash(converted) + "+sig:sig-image] user[text:改]"; got != want || len(notes) != 0 ||
			!slices.Equal(info, []string{imageSignatureRestoredNote + " | 还原的图片=1"}) {
			t.Fatalf("放回 input：%s，期望 %s，说明 %q %q", got, want, notes, info)
		}
	}
}

// TestResponsesImageNotesDocumented docs/logging.md 登记了新写的几行说明；说明不含 new-api 的自动禁用关键词
func TestResponsesImageNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{responsesImageMaskNote, responsesImageMissingNote + "：<张数> 张", responsesImageRepeatedNote + "：<张数> 张"} {
		if !strings.Contains(string(data), "| `"+note+"` |") {
			t.Errorf("docs/logging.md 没有 %q", note)
		}
		expectNoRelayKeywords(t, note, note)
	}
}

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/mediastore"
)

// Gemini 原生用户消息里图片的参考图角色（imageMetadata.referenceType，见 image_options.go 的 applyImageReferences）：只对合并目录判为 NB3 范围的
// 模型在图片后紧跟一段英文说明、写错时 400（下标是客户端请求里的位置）；其他模型与 model 消息里的忽略并写一行说明；生成与 countTokens 一致

// 说明原文（原项目 v0.4.1 internal/api/image_edits.go 的原文，遮罩一句把 "for the first image" 换成 "for the base image"）
const (
	referenceTestBaseText = "The previous image is the base image to edit."
	referenceTestMaskText = "The previous image is an edit mask for the base image: white pixels mark the area to edit and black pixels mark the area to keep. " +
		"Apply the following edit only inside the white area and keep everything else unchanged."
)

// 测试用的几张图（内容各不相同，便于在发出的历史里区分）
var (
	referenceTestMask   = append(append([]byte(nil), testImage...), 0x33)
	referenceTestResult = append(append([]byte(nil), testImage...), 0x44)
)

// referenceInline 返回一个内联图片 part；metadata 不为 nil 时写在 key（imageMetadata 或 image_metadata）下
func referenceInline(data []byte, key string, metadata any) map[string]any {
	part := map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(data)}}
	if metadata != nil {
		part[key] = metadata
	}
	return part
}

// referenceType 返回 {referenceType: value}
func referenceType(value any) map[string]any {
	return map[string]any{"referenceType": value}
}

// referenceInlineHash 为 describeParts 里内联 PNG 的写法
func referenceInlineHash(data []byte) string {
	return "inline:image/png:" + mediaHash(data)
}

// referenceError 为参考图角色写错时的文案
func referenceError(path string) string {
	return path + ".imageMetadata: reference_type must be base_image or mask"
}

// referencePaths 为 Gemini 原生的三个入口
func referencePaths(model string) []string {
	return []string{
		"/v1beta/models/" + model + ":generateContent",
		"/v1beta/models/" + model + ":streamGenerateContent?alt=sse",
		"/v1beta/models/" + model + ":countTokens",
	}
}

// referencePost 发一次请求并返回发给生成服务（countTokens 为计数）的历史与请求说明；status 不是 200 时历史为 nil
func referencePost(t *testing.T, handler http.Handler, service *mediaFilterService, path string, body string) (int, string, []aistudio.Content, []string) {
	t.Helper()
	service.last, service.counted = nil, nil
	recorder := postJSON(t, handler, path, body, nil)
	if recorder.Code != http.StatusOK {
		if service.last != nil || service.counted != nil {
			t.Fatalf("%s：返回 %d 却调用了生成服务", path, recorder.Code)
		}
		return recorder.Code, recorder.Body.String(), nil, nil
	}
	if strings.Contains(path, ":countTokens") {
		if service.counted == nil {
			t.Fatalf("%s：没有计数", path)
		}
		return recorder.Code, recorder.Body.String(), service.counted.Contents, nil
	}
	if service.last == nil {
		t.Fatalf("%s：没有调用生成服务", path)
	}
	return recorder.Code, recorder.Body.String(), service.last.Contents, service.last.Notes
}

// referenceCheckCleared 断言交给生成服务的历史里没有残留的参考图角色与位置
func referenceCheckCleared(t *testing.T, name string, contents []aistudio.Content) {
	t.Helper()
	for index, content := range contents {
		for partIndex, part := range content.Parts {
			if part.ImageReferenceType != "" || part.ImageReferencePath != "" {
				t.Fatalf("%s：contents[%d].parts[%d] 残留参考图角色 %q %q", name, index, partIndex, part.ImageReferenceType, part.ImageReferencePath)
			}
		}
	}
}

// TestImageReferenceType imageMetadata.referenceType 的各种写法：大小写与空白、snake_case（外层与内层各自都认，camelCase 优先）、null、空串与
// REFERENCE_TYPE_UNSPECIFIED 为没写；别的值、不是字符串、imageMetadata 不是对象为 invalid
func TestImageReferenceType(t *testing.T) {
	for _, test := range []struct {
		part string
		want string
	}{
		{`{"imageMetadata":{"referenceType":"BASE_IMAGE"}}`, "base_image"},
		{`{"imageMetadata":{"referenceType":"MASK"}}`, "mask"},
		{`{"imageMetadata":{"referenceType":" Mask "}}`, "mask"},
		{`{"imageMetadata":{"referenceType":"base_image"}}`, "base_image"},
		{`{"image_metadata":{"reference_type":"BASE_IMAGE"}}`, "base_image"},
		{`{"imageMetadata":{"reference_type":"mask"}}`, "mask"},
		{`{"image_metadata":{"referenceType":"MASK"}}`, "mask"},
		{`{"imageMetadata":{"referenceType":"MASK"},"image_metadata":{"reference_type":"BOGUS"}}`, "mask"},
		{`{"imageMetadata":null,"image_metadata":{"reference_type":"MASK"}}`, "mask"},
		{`{"imageMetadata":{"referenceType":"MASK","reference_type":"BOGUS"}}`, "mask"},
		{`{"imageMetadata":{"referenceType":null,"reference_type":"BASE_IMAGE"}}`, "base_image"},
		{`{"imageMetadata":{"referenceType":"REFERENCE_TYPE_UNSPECIFIED"}}`, ""},
		{`{"imageMetadata":{"referenceType":""}}`, ""},
		{`{"imageMetadata":{"referenceType":null}}`, ""},
		{`{"imageMetadata":{}}`, ""},
		{`{"imageMetadata":null}`, ""},
		{`{}`, ""},
		{`{"imageMetadata":{"referenceType":"BOGUS"}}`, "invalid"},
		{`{"imageMetadata":{"referenceType":"REFERENCE_TYPE_MASK"}}`, "invalid"},
		{`{"imageMetadata":{"referenceType":"denied"}}`, "invalid"},
		{`{"imageMetadata":{"referenceType":1}}`, "invalid"},
		{`{"imageMetadata":{"referenceType":["MASK"]}}`, "invalid"},
		{`{"imageMetadata":"MASK"}`, "invalid"},
		{`{"imageMetadata":[]}`, "invalid"},
		{`{"image_metadata":5}`, "invalid"},
	} {
		var part geminiPart
		if err := json.Unmarshal([]byte(test.part), &part); err != nil {
			t.Fatalf("%s：%v", test.part, err)
		}
		if got := part.imageReferenceType(); got != test.want {
			t.Fatalf("%s：参考图角色 = %q，期望 %q", test.part, got, test.want)
		}
	}
}

// TestImageReferenceFieldsNotSerialized Part 的两个新字段不进 JSON（请求日志、排查记录与缓存按 JSON 写 Part 时与没有这两个字段时相同）
func TestImageReferenceFieldsNotSerialized(t *testing.T) {
	plain := aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: testImage}}
	with := plain
	with.ImageReferenceType, with.ImageReferencePath = "mask", "contents[0].parts[0]"
	left, _ := json.Marshal(plain)
	right, _ := json.Marshal(with)
	if string(left) != string(right) {
		t.Fatalf("参考图角色不应写进 JSON：%s", right)
	}
}

// TestImageReferencesNB3 NB3：BASE_IMAGE、MASK（含 snake_case 与小写）的图片后紧跟说明（原文），文件与外部地址同样；生成（流式与非流式）与
// countTokens 发出的历史相同；没有请求说明，交给生成服务的历史里没有残留的角色与位置
func TestImageReferencesNB3(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	body := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{
			referenceInline(testImage, "imageMetadata", referenceType("BASE_IMAGE")),
			referenceInline(referenceTestMask, "image_metadata", map[string]any{"reference_type": "mask"}),
			map[string]any{"text": "把白色区域改成蓝天"},
		}},
	}})
	want := []string{
		referenceInlineHash(testImage), "text:" + referenceTestBaseText,
		referenceInlineHash(referenceTestMask), "text:" + referenceTestMaskText,
		"text:把白色区域改成蓝天",
	}
	files := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{
			map[string]any{"fileData": map[string]any{"mimeType": "image/png", "fileUri": "files/base-image"}, "imageMetadata": referenceType("Base_Image")},
			map[string]any{"file_data": map[string]any{"mime_type": "image/png", "file_uri": "https://images.example.com/mask.png"},
				"imageMetadata": referenceType("MASK")},
			map[string]any{"text": "换成蓝天"},
		}},
	}})
	filesWant := []string{
		"file:files/base-image", "text:" + referenceTestBaseText,
		"file:https://images.example.com/mask.png", "text:" + referenceTestMaskText,
		"text:换成蓝天",
	}
	for _, test := range []struct {
		name string
		body string
		want []string
	}{{"内联", body, want}, {"文件与外部地址", files, filesWant}} {
		var generated []aistudio.Content
		for _, path := range referencePaths(imageOptionsNB3) {
			status, response, contents, notes := referencePost(t, handler, service, path, test.body)
			if status != http.StatusOK {
				t.Fatalf("%s %s：%d %s", test.name, path, status, response)
			}
			if len(contents) != 1 || !slices.Equal(describeParts(contents[0].Parts), test.want) {
				t.Fatalf("%s %s：发出的历史 %s\n期望 %q", test.name, path, describeContents(contents), test.want)
			}
			if len(notes) != 0 {
				t.Fatalf("%s %s：NB3 不应有请求说明：%q", test.name, path, notes)
			}
			referenceCheckCleared(t, test.name+" "+path, contents)
			if strings.Contains(path, ":countTokens") {
				if !reflect.DeepEqual(contents, generated) {
					t.Fatalf("%s：countTokens 计数的历史与生成请求不同\n%s\n%s", test.name, describeContents(contents), describeContents(generated))
				}
				continue
			}
			generated = contents
		}
	}
}

// TestImageReferencesInvalid NB3 写错（别的值、不是字符串、imageMetadata 不是对象）：生成与 countTokens 都在调用生成服务前返回 400
// INVALID_ARGUMENT，文案为 contents[I].parts[J].imageMetadata: reference_type must be base_image or mask，不回显客户端的值、不带中转禁用关键词
func TestImageReferencesInvalid(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	for _, test := range []struct {
		name     string
		metadata any
		key      string
	}{
		{"别的值", referenceType("BOGUS"), "imageMetadata"},
		{"禁词 denied", referenceType("denied"), "imageMetadata"},
		{"禁词 quota", map[string]any{"reference_type": "quota"}, "image_metadata"},
		{"数字", referenceType(7), "imageMetadata"},
		{"不是对象", "MASK", "imageMetadata"},
		{"数组", []any{"MASK"}, "image_metadata"},
	} {
		body := mustJSONText(t, map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "改一下"},
				referenceInline(testImage, "imageMetadata", referenceType("BASE_IMAGE")),
				referenceInline(referenceTestMask, test.key, test.metadata),
			}},
		}})
		for _, path := range referencePaths(imageOptionsNB3) {
			status, response, _, _ := referencePost(t, handler, service, path, body)
			var decoded struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
					Status  string `json:"status"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(response), &decoded); err != nil || status != http.StatusBadRequest ||
				decoded.Error.Message != referenceError("contents[0].parts[2]") || decoded.Error.Status != "INVALID_ARGUMENT" {
				t.Fatalf("%s %s：%d %s", test.name, path, status, response)
			}
			lower := strings.ToLower(decoded.Error.Message)
			for _, keyword := range overloadRelayKeywords {
				if strings.Contains(lower, keyword) {
					t.Fatalf("%s：文案带中转禁用关键词 %q：%s", test.name, keyword, decoded.Error.Message)
				}
			}
			if strings.Contains(decoded.Error.Message, "BOGUS") {
				t.Fatalf("%s：文案不应回显客户端的值：%s", test.name, decoded.Error.Message)
			}
		}
	}
}

// TestImageReferencesClientIndex 报错的 contents[I].parts[J] 是客户端请求里的位置：前面有并进系统指令的 system 消息、空 parts 消息、会被合并的
// 相邻 model 消息与相邻的工具结果用户消息、工具结果里移到随后用户消息最前面的图片，图片本身是经本服务链接恢复的 fileData；写对时说明紧跟在各自的
// 图片后面
func TestImageReferencesClientIndex(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, dir := newMediaHandler(t, service, &mediaSettingsStub{})
	name, err := mediastore.New(dir).Save(testImage, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString
	request := func(restored any, mask any) string {
		return mustJSONText(t, map[string]any{"contents": []any{
			map[string]any{"role": "system", "parts": []any{map[string]any{"text": "简短回答"}}},
			map[string]any{"role": "user", "parts": []any{}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画一只猫"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "我先找一张参考图"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "fetch", "args": map[string]any{}}}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "lookup", "args": map[string]any{}}}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"functionResponse": map[string]any{
				"name": "fetch", "response": map[string]any{"ok": true},
				"parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": b64(referenceTestResult)}}},
			}}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"functionResponse": map[string]any{"name": "lookup", "response": map[string]any{"ok": true}}}}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "用上一张图改"},
				map[string]any{"fileData": map[string]any{"mimeType": "image/png", "fileUri": "https://ai.example.com/media/" + name}, "imageMetadata": restored},
				referenceInline(referenceTestMask, "imageMetadata", mask),
			}},
		}})
	}
	toolMedia := aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png"}}
	want := []string{
		"text:" + toolMediaIntro, "text:" + fmt.Sprintf("[工具 fetch 返回的%s 1]", mediaKind(toolMedia)), referenceInlineHash(referenceTestResult),
		"text:用上一张图改", referenceInlineHash(testImage), "text:" + referenceTestBaseText, referenceInlineHash(referenceTestMask), "text:" + referenceTestMaskText,
	}
	var generated []aistudio.Content
	for _, path := range referencePaths(imageOptionsNB3) {
		status, response, contents, _ := referencePost(t, handler, service, path, request(referenceType("BASE_IMAGE"), referenceType("MASK")))
		if status != http.StatusOK || len(contents) != 4 {
			t.Fatalf("%s：%d %s %s", path, status, response, describeContents(contents))
		}
		if got := describeParts(contents[3].Parts); !slices.Equal(got, want) {
			t.Fatalf("%s：最后一条用户消息 %q\n期望 %q", path, got, want)
		}
		referenceCheckCleared(t, path, contents)
		if strings.Contains(path, ":countTokens") {
			if !reflect.DeepEqual(contents, generated) {
				t.Fatalf("countTokens 计数的历史与生成请求不同\n%s\n%s", describeContents(contents), describeContents(generated))
			}
		} else {
			generated = contents
		}

		// 恢复出的图片写错、遮罩写错：下标都是客户端写的位置（整理后分别在 contents[3].parts[4]、contents[3].parts[5]）
		for _, wrong := range []struct {
			restored, mask any
			path           string
		}{
			{referenceType("denied"), referenceType("MASK"), "contents[8].parts[1]"},
			{referenceType("BASE_IMAGE"), referenceType("BOGUS"), "contents[8].parts[2]"},
		} {
			status, response, _, _ := referencePost(t, handler, service, path, request(wrong.restored, wrong.mask))
			if status != http.StatusBadRequest || !strings.Contains(response, `"message":"`+referenceError(wrong.path)+`"`) {
				t.Fatalf("%s 写错 %s：%d %s", path, wrong.path, status, response)
			}
		}
	}
}

// TestImageReferencesClientPartIndex 报错的 parts[J] 是客户端写的下标，不是 mapGeminiParts 转换后的位置：出错图片前面有被去掉的空文本、思考文本
// （转换后的下标更小），或展开成结果与图片两段的带媒体函数结果（转换后的下标更大）时，生成与 countTokens 的报错都是客户端写的 contents[I].parts[J]
func TestImageReferencesClientPartIndex(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	wrong := referenceInline(referenceTestMask, "imageMetadata", referenceType("BOGUS"))
	thought := map[string]any{"text": "先想一想", "thought": true}
	toolMedia := map[string]any{"functionResponse": map[string]any{
		"name": "fetch", "response": map[string]any{"ok": true},
		"parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(referenceTestResult)}}},
	}}
	for _, test := range []struct {
		name     string
		contents []any
		path     string // 客户端写的位置；转换后的位置见各行注释
	}{
		// 转换后为 parts[0]
		{"前面是空文本", []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": ""}, wrong}}}, "contents[0].parts[1]"},
		// 转换后为 parts[0]
		{"前面是思考文本", []any{map[string]any{"role": "user", "parts": []any{thought, wrong}}}, "contents[0].parts[1]"},
		// 转换后为 parts[1]
		{"前面有空文本、思考文本与写对的图片", []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": ""}, thought, referenceInline(testImage, "imageMetadata", referenceType("BASE_IMAGE")), wrong,
		}}}, "contents[0].parts[3]"},
		// 转换后为 parts[2]（函数结果一段、它带的图片一段）
		{"前面是带媒体的函数结果", []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画一只猫"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "fetch", "args": map[string]any{}}}}},
			map[string]any{"role": "user", "parts": []any{toolMedia, wrong}},
		}, "contents[2].parts[1]"},
	} {
		body := mustJSONText(t, map[string]any{"contents": test.contents})
		for _, path := range referencePaths(imageOptionsNB3) {
			status, response, _, _ := referencePost(t, handler, service, path, body)
			if status != http.StatusBadRequest || !strings.Contains(response, `"message":"`+referenceError(test.path)+`"`) {
				t.Fatalf("%s %s：%d %s\n期望 %s", test.name, path, status, response, referenceError(test.path))
			}
		}
	}
}

// TestImageReferencesToolResultTurn 带函数结果的用户消息（整理后为 tool 角色）里的图片按用户消息处理：NB3 写错时生成与 countTokens 都返回 400
// （客户端写的下标），写对时说明紧跟在图片后面（仍在这条 tool 消息里），生成与 countTokens 的历史相同；只标了底图的写一行请求说明
func TestImageReferencesToolResultTurn(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	request := func(image map[string]any) string {
		return mustJSONText(t, map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画一只猫"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "fetch", "args": map[string]any{}}}}},
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"functionResponse": map[string]any{"name": "fetch", "response": map[string]any{"ok": true}}},
				image,
			}},
		}})
	}
	wrong := request(referenceInline(testImage, "imageMetadata", referenceType("BOGUS")))
	for _, path := range referencePaths(imageOptionsNB3) {
		status, response, _, _ := referencePost(t, handler, service, path, wrong)
		if status != http.StatusBadRequest || !strings.Contains(response, `"message":"`+referenceError("contents[2].parts[1]")+`"`) {
			t.Fatalf("%s 写错：%d %s", path, status, response)
		}
	}
	for _, test := range []struct {
		name  string
		image map[string]any
		want  []string
		notes []string
	}{
		{"BASE_IMAGE", referenceInline(testImage, "imageMetadata", referenceType("BASE_IMAGE")),
			[]string{referenceInlineHash(testImage), "text:" + referenceTestBaseText}, []string{geminiImageReference.baseOnlyNote()}},
		{"mask", referenceInline(referenceTestMask, "image_metadata", map[string]any{"reference_type": "mask"}),
			[]string{referenceInlineHash(referenceTestMask), "text:" + referenceTestMaskText}, nil},
	} {
		var generated []aistudio.Content
		for _, path := range referencePaths(imageOptionsNB3) {
			status, response, contents, notes := referencePost(t, handler, service, path, request(test.image))
			if status != http.StatusOK || len(contents) != 3 {
				t.Fatalf("%s %s：%d %s %s", test.name, path, status, response, describeContents(contents))
			}
			tool := contents[2]
			if tool.Role != aistudio.RoleTool || len(tool.Parts) != 3 || tool.Parts[0].FunctionResult == nil ||
				!slices.Equal(describeParts(tool.Parts[1:]), test.want) {
				t.Fatalf("%s %s：工具结果消息 %s\n期望 tool[|%s]", test.name, path, describeContents(contents[2:]), strings.Join(test.want, "|"))
			}
			if !strings.Contains(path, ":countTokens") && !slices.Equal(notes, test.notes) {
				t.Fatalf("%s %s：请求说明 %q，期望 %q", test.name, path, notes, test.notes)
			}
			referenceCheckCleared(t, test.name+" "+path, contents)
			if strings.Contains(path, ":countTokens") {
				if !reflect.DeepEqual(contents, generated) {
					t.Fatalf("%s：countTokens 计数的历史与生成请求不同\n%s\n%s", test.name, describeContents(contents), describeContents(generated))
				}
				continue
			}
			generated = contents
		}
	}
}

// TestImageReferenceFieldsSurvive 参考图角色与位置经恢复媒体链接（恢复出的内联图片带着；没能恢复、改成链接文本的不带，那张图不插说明）、模型历史
// SVG 改写（只动 model 消息里的 SVG）与整理分轮（相邻 model 消息合并、工具结果的图片移到随后的用户消息）之后仍在原来的图片上，位置仍是客户端写的下标
func TestImageReferenceFieldsSurvive(t *testing.T) {
	reference := func(part aistudio.Part, kind string, path string) aistudio.Part {
		part.ImageReferenceType, part.ImageReferencePath = kind, path
		return part
	}
	type field struct{ kind, path, described string }
	collect := func(contents []aistudio.Content) []field {
		var fields []field
		for _, content := range contents {
			for _, part := range content.Parts {
				if part.ImageReferenceType != "" {
					fields = append(fields, field{part.ImageReferenceType, part.ImageReferencePath, strings.Join(describeParts([]aistudio.Part{part}), "")})
				}
			}
		}
		return fields
	}

	// 恢复媒体链接
	store := mediastore.New(t.TempDir())
	name, err := store.Save(testImage, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	link := "https://ai.example.com/media/" + name
	missing := "https://ai.example.com/media/" + strings.Repeat("e", 64) + ".png"
	contents := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{
			{Text: "改一下"},
			reference(aistudio.Part{File: &aistudio.FileRef{ID: link, MIME: "image/png"}}, "base_image", "contents[2].parts[1]"),
			reference(aistudio.Part{File: &aistudio.FileRef{ID: missing, MIME: "image/png"}}, "mask", "contents[2].parts[2]"),
		}},
	}
	restoreMediaLinksWithin(store, contents, maxRestoredMediaBytes, false)
	if got, want := collect(contents), []field{
		{"base_image", "contents[2].parts[1]", referenceInlineHash(testImage)},
	}; !reflect.DeepEqual(got, want) || len(contents[0].Parts) != 3 ||
		describeParts(contents[0].Parts)[2] != "text:"+mediaLinkText(missing, strings.Repeat("e", 64)+".png") {
		t.Fatalf("恢复媒体链接之后 %+v %s\n期望 %+v", got, describeContents(contents), want)
	}

	// 模型历史 SVG 改写：用户消息里的 SVG 与 model 消息里的 PNG 不动
	svg := reference(aistudio.Part{InlineData: &aistudio.Blob{MIME: "text/plain", Data: []byte(svgHistorySample)}}, "mask", "contents[0].parts[0]")
	png := reference(aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: modelMediaPNG}}, "mask", "contents[1].parts[1]")
	converted, count := svgHistoryAsText([]aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{svg}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{InlineData: &aistudio.Blob{MIME: "image/svg+xml", Data: []byte(svgHistorySample)}}, png}},
	})
	if got, want := collect(converted), []field{
		{"mask", "contents[0].parts[0]", "inline:text/plain:" + mediaHash([]byte(svgHistorySample))},
		{"mask", "contents[1].parts[1]", referenceInlineHash(modelMediaPNG)},
	}; count != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("模型历史 SVG 改写之后（改了 %d 个）%+v\n期望 %+v", count, got, want)
	}

	// 整理分轮
	normalized, _, _ := normalizeTurnSplits([]aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画"}}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{reference(aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: modelMediaPNG}}, "mask", "contents[1].parts[0]")}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{FunctionCall: &aistudio.FunctionCall{Name: "fetch", Arguments: json.RawMessage(`{}`)}}}},
		{Role: aistudio.RoleTool, Parts: []aistudio.Part{
			{FunctionResult: &aistudio.FunctionResult{Name: "fetch", Content: json.RawMessage(`{}`)}},
			{InlineData: &aistudio.Blob{MIME: "image/png", Data: referenceTestResult}, FromToolResult: true},
		}},
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{
			{Text: "改"}, reference(aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: testImage}}, "base_image", "contents[4].parts[1]"),
		}},
	})
	if len(normalized) != 4 || len(normalized[1].Parts) != 2 || len(normalized[3].Parts) != 5 {
		t.Fatalf("整理分轮的结果与预期的形状不同：%s", describeContents(normalized))
	}
	if got, want := collect(normalized), []field{
		{"mask", "contents[1].parts[0]", referenceInlineHash(modelMediaPNG)},
		{"base_image", "contents[4].parts[1]", referenceInlineHash(testImage)},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("整理分轮之后 %+v\n期望 %+v", got, want)
	}
}

// referenceOutsideBodies 返回带参考图角色（含写错的、model 消息里的）的请求与同样内容不带 imageMetadata 的请求
func referenceOutsideBodies(t *testing.T) (string, string) {
	t.Helper()
	build := func(with bool) string {
		metadata := func(value string) any {
			if !with {
				return nil
			}
			return referenceType(value)
		}
		return mustJSONText(t, map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{
				referenceInline(testImage, "imageMetadata", metadata("BASE_IMAGE")),
				referenceInline(referenceTestMask, "imageMetadata", metadata("BOGUS")),
				map[string]any{"text": "改一下"},
			}},
			map[string]any{"role": "model", "parts": []any{referenceInline(modelMediaPNG, "imageMetadata", metadata("MASK")), map[string]any{"text": "好"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "继续"}}},
		}})
	}
	return build(true), build(false)
}

// TestImageReferencesOutsideScope 旧图片模型、文本模型、合并目录里查不到的模型（含末尾带 [1m] 的）：不插说明、写错也不报错，发给生成服务的请求与
// 不写 imageMetadata 时相同（只多一行说明，查不到时说明里的模型名去掉末尾的 [1m]，与背景、任务那行写法相同），countTokens 计数的历史相同；
// 合并目录取不到时同样
func TestImageReferencesOutsideScope(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	with, plain := referenceOutsideBodies(t)
	for _, test := range []struct{ model, label string }{
		{imageOptionsOld, imageOptionsOld}, {imageOptionsText, imageOptionsText}, {"golden-missing", "golden-missing"},
		{"golden-missing%5B1m%5D", "golden-missing"}, {imageOptionsOld + "%5B1m%5D", imageOptionsOld},
	} {
		model, note := test.model, test.label+" 不在范围内"
		for _, path := range referencePaths(model) {
			status, response, plainContents, plainNotes := referencePost(t, handler, service, path, plain)
			if status != http.StatusOK {
				t.Fatalf("%s 不写：%d %s", path, status, response)
			}
			var plainRequest aistudio.GenerateRequest
			if service.last != nil {
				plainRequest = *service.last
			}
			status, response, withContents, withNotes := referencePost(t, handler, service, path, with)
			if status != http.StatusOK {
				t.Fatalf("%s：不在 NB3 范围不应报错：%d %s", path, status, response)
			}
			if !reflect.DeepEqual(withContents, plainContents) {
				t.Fatalf("%s：发出的历史与不写时不同\n%s\n%s", path, describeContents(withContents), describeContents(plainContents))
			}
			if strings.Contains(path, ":countTokens") {
				continue
			}
			wantNote := "imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效（" + note + "），已忽略"
			if len(plainNotes) != 0 || !slices.Equal(withNotes, []string{wantNote}) {
				t.Fatalf("%s：说明 %q（不写时 %q）", path, withNotes, plainNotes)
			}
			withRequest := *service.last
			withRequest.Notes, withRequest.ID, plainRequest.ID = nil, "", ""
			if !reflect.DeepEqual(withRequest, plainRequest) {
				t.Fatalf("%s：发给生成服务的请求与不写时不同\n%+v\n%+v", path, withRequest, plainRequest)
			}
		}
	}

	// 合并目录取不到：按不在范围处理
	broken := &imageOptionsCatalogService{err: errors.New("目录取不到")}
	brokenHandler, _ := newMediaHandler(t, broken, &mediaSettingsStub{})
	path := "/v1beta/models/" + imageOptionsNB3 + ":generateContent"
	if recorder := postJSON(t, brokenHandler, path, plain, nil); recorder.Code != http.StatusOK || broken.last == nil {
		t.Fatalf("目录取不到 不写：%d %s", recorder.Code, recorder.Body.String())
	}
	plainRequest := *broken.last
	broken.last = nil
	if recorder := postJSON(t, brokenHandler, path, with, nil); recorder.Code != http.StatusOK || broken.last == nil {
		t.Fatalf("目录取不到：%d %s", recorder.Code, recorder.Body.String())
	}
	withRequest := *broken.last
	if !slices.Equal(withRequest.Notes, []string{"imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效（" + imageOptionsNB3 + " 不在范围内），已忽略"}) {
		t.Fatalf("目录取不到：说明 %q", withRequest.Notes)
	}
	withRequest.Notes, withRequest.ID, plainRequest.ID = nil, "", ""
	if !reflect.DeepEqual(withRequest, plainRequest) {
		t.Fatalf("目录取不到：发给生成服务的请求与不写时不同")
	}

	// 同一请求还写了背景（模型名解析之后才写说明）：查不到、目录取不到时两行说明里的模型名相同，都去掉末尾的 [1m]
	background := mustJSONText(t, map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{
			referenceInline(testImage, "imageMetadata", referenceType("MASK")), map[string]any{"text": "改"},
		}}},
		"generationConfig": map[string]any{"imageConfig": map[string]any{"background": "TRANSPARENT"}},
	})
	for _, test := range []struct {
		name    string
		handler http.Handler
		last    func() *aistudio.GenerateRequest
		model   string
		label   string
	}{
		{"查不到", handler, func() *aistudio.GenerateRequest { return service.last }, "golden-missing%5B1m%5D", "golden-missing"},
		{"目录取不到", brokenHandler, func() *aistudio.GenerateRequest { return broken.last }, imageOptionsNB3 + "%5B1m%5D", imageOptionsNB3},
	} {
		service.last, broken.last = nil, nil
		recorder := postJSON(t, test.handler, "/v1beta/models/"+test.model+":generateContent", background, nil)
		if recorder.Code != http.StatusOK || test.last() == nil {
			t.Fatalf("%s 带背景：%d %s", test.name, recorder.Code, recorder.Body.String())
		}
		want := []string{
			imageOptionsIgnoredNote([]string{"imageMetadata.referenceType"}, test.label),
			imageOptionsIgnoredNote([]string{"generationConfig.imageConfig.background"}, test.label),
		}
		if notes := test.last().Notes; !slices.Equal(notes, want) {
			t.Fatalf("%s 带背景：说明 %q\n期望 %q", test.name, notes, want)
		}
	}
}

// TestImageReferencesModelTurn NB3：model 消息里图片的参考图角色（含写错的）不插说明、不报错，写一行说明；同一请求里用户消息的照常插入（只标了底图，另写一行）
func TestImageReferencesModelTurn(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	body := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画"}}},
		map[string]any{"role": "model", "parts": []any{
			referenceInline(modelMediaPNG, "imageMetadata", referenceType("MASK")),
			referenceInline(testImage, "imageMetadata", referenceType("BOGUS")),
			map[string]any{"text": "好"},
		}},
		map[string]any{"role": "user", "parts": []any{referenceInline(referenceTestMask, "imageMetadata", referenceType("BASE_IMAGE")), map[string]any{"text": "改"}}},
	}})
	want := "user[text:画] assistant[" + referenceInlineHash(modelMediaPNG) + "|" + referenceInlineHash(testImage) + "|text:好] " +
		"user[" + referenceInlineHash(referenceTestMask) + "|text:" + referenceTestBaseText + "|text:改]"
	for _, path := range referencePaths(imageOptionsNB3) {
		status, response, contents, notes := referencePost(t, handler, service, path, body)
		if status != http.StatusOK || describeContents(contents) != want {
			t.Fatalf("%s：%d %s\n%s\n期望\n%s", path, status, response, describeContents(contents), want)
		}
		referenceCheckCleared(t, path, contents)
		// model 消息里的两张图片没有带签名，另有一行还原不到签名的说明（见 image_signature.go）
		missing, _ := imageSignatureNote(imageSignatureRestore{unknown: 2})
		if !strings.Contains(path, ":countTokens") && !slices.Equal(notes, []string{"imageMetadata.referenceType 只对用户消息里的图片生效，model 消息里的已忽略", geminiImageReference.baseOnlyNote(), missing}) {
			t.Fatalf("%s：说明 %q", path, notes)
		}
	}
}

// TestApplyImageReferencesKeepsCallerContents applyImageReferences 与 insertImageReferences 不改调用方持有的历史（清空与插入都在复制上进行）：
// NB3 范围只留下用户消息里写对的角色，model 消息里的清空并写一行说明，insertImageReferences 再在媒体 part（外部地址同样是媒体）后插说明、不是媒体的
// 不插；不在范围的全部清空、写一行说明；写错或张数不对时请求原样不变、不写说明；没有任何图片写了角色时不查目录、不改请求，insertImageReferences 原样返回
func TestApplyImageReferencesKeepsCallerContents(t *testing.T) {
	service := &imageOptionsCatalogService{}
	service.models = imageOptionsModels()
	s := &server{service: service}
	external := &aistudio.ExternalMedia{MIME: "image/png", URL: "https://media.example.com/base.png"}
	build := func(model string, mask string) aistudio.GenerateRequest {
		return aistudio.GenerateRequest{Model: model, Contents: []aistudio.Content{
			{Role: aistudio.RoleUser, Parts: []aistudio.Part{
				{InlineData: &aistudio.Blob{MIME: "image/png", Data: testImage}, ImageReferenceType: "base_image", ImageReferencePath: "contents[0].parts[0]"},
				{InlineData: &aistudio.Blob{MIME: "image/png", Data: referenceTestMask}, ImageReferenceType: mask, ImageReferencePath: "contents[0].parts[1]"},
				{Text: "改"},
			}},
			{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{
				{InlineData: &aistudio.Blob{MIME: "image/png", Data: modelMediaPNG}, ImageReferenceType: "invalid", ImageReferencePath: "contents[1].parts[0]"},
				{Text: "好"},
			}},
			{Role: aistudio.RoleUser, Parts: []aistudio.Part{
				{ExternalMedia: external, ImageReferenceType: "base_image", ImageReferencePath: "contents[2].parts[0]"},
				{Text: "再改"},
			}},
		}}
	}
	for _, test := range []struct {
		model, mask string
		kept        []string // applyImageReferences 之后还带着角色的 part（类型|位置）
		want, last  []string // insertImageReferences 之后的两条用户消息
		notes       []string
	}{
		{imageOptionsNB3, "mask", []string{"base_image|contents[0].parts[0]", "mask|contents[0].parts[1]", "base_image|contents[2].parts[0]"},
			[]string{referenceInlineHash(testImage), "text:" + referenceTestBaseText, referenceInlineHash(referenceTestMask),
				"text:" + referenceTestMaskText, "text:改"},
			[]string{"external:" + external.URL, "text:" + referenceTestBaseText, "text:再改"},
			[]string{geminiImageReference.modelTurnNote(), geminiImageReference.baseOnlyNote()}},
		{imageOptionsOld, "invalid", nil,
			[]string{referenceInlineHash(testImage), referenceInlineHash(referenceTestMask), "text:改"},
			[]string{"external:" + external.URL, "text:再改"},
			[]string{"imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效（" + imageOptionsOld + " 不在范围内），已忽略"}},
	} {
		request := build(test.model, test.mask)
		original := request.Contents
		snapshot := cloneContentsDeep(original)
		if err := s.applyImageReferences(context.Background(), &request, false); err != nil {
			t.Fatalf("%s：%v", test.model, err)
		}
		if !reflect.DeepEqual(original, snapshot) {
			t.Fatalf("%s：改动了调用方持有的历史：%s", test.model, describeContents(original))
		}
		var kept []string
		for _, content := range request.Contents {
			for _, part := range content.Parts {
				if part.ImageReferenceType != "" || part.ImageReferencePath != "" {
					kept = append(kept, part.ImageReferenceType+"|"+part.ImageReferencePath)
				}
			}
		}
		if !slices.Equal(kept, test.kept) || !slices.Equal(request.Notes, test.notes) {
			t.Fatalf("%s：留下的角色 %q 说明 %q", test.model, kept, request.Notes)
		}
		decided := request.Contents
		decidedSnapshot := cloneContentsDeep(decided)
		inserted := insertImageReferences(decided)
		if !reflect.DeepEqual(decided, decidedSnapshot) {
			t.Fatalf("%s：插说明改动了传入的历史：%s", test.model, describeContents(decided))
		}
		if test.kept == nil && &inserted[0] != &decided[0] {
			t.Fatalf("%s：没有要插的说明时应原样返回传入的历史", test.model)
		}
		if got := describeParts(inserted[0].Parts); !slices.Equal(got, test.want) ||
			!slices.Equal(describeParts(inserted[1].Parts), []string{referenceInlineHash(modelMediaPNG), "text:好"}) ||
			!slices.Equal(describeParts(inserted[2].Parts), test.last) {
			t.Fatalf("%s：%s", test.model, describeContents(inserted))
		}
		referenceCheckCleared(t, test.model, inserted)
	}

	for _, test := range []struct{ mask, want string }{
		{"invalid", referenceError("contents[0].parts[1]")},
		{"base_image", referenceTwiceError("contents[0].parts[1].imageMetadata", "base_image", "contents[0].parts[0]")},
	} {
		request := build(imageOptionsNB3, test.mask)
		original := request.Contents
		snapshot := cloneContentsDeep(original)
		if err := s.applyImageReferences(context.Background(), &request, false); err == nil || err.Error() != test.want {
			t.Fatalf("写错：%v，期望 %s", err, test.want)
		}
		if &request.Contents[0] != &original[0] || !reflect.DeepEqual(request.Contents, snapshot) || len(request.Notes) != 0 {
			t.Fatalf("写错时请求应原样不变：%s %q", describeContents(request.Contents), request.Notes)
		}
	}

	// 插说明只看 part 是不是媒体与所在消息的角色：不是媒体的（链接文本）与 model 消息里的不插，角色照样清空
	leftover := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "![image](https://ai.example.com/media/x.png)", ImageReferenceType: "mask", ImageReferencePath: "contents[0].parts[0]"}}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{InlineData: &aistudio.Blob{MIME: "image/png", Data: modelMediaPNG}, ImageReferenceType: "base_image", ImageReferencePath: "contents[1].parts[0]"}}},
	}
	if inserted := insertImageReferences(leftover); describeContents(inserted) != "user[text:![image](https://ai.example.com/media/x.png)] assistant["+referenceInlineHash(modelMediaPNG)+"]" {
		t.Fatalf("不是媒体与 model 消息里的不应插说明：%s", describeContents(inserted))
	} else {
		referenceCheckCleared(t, "不是媒体", inserted)
	}

	reads := service.reads.Load()
	plain := aistudio.GenerateRequest{Model: imageOptionsNB3, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画"}}}}}
	contents := plain.Contents
	if err := s.applyImageReferences(context.Background(), &plain, false); err != nil || &plain.Contents[0] != &contents[0] || len(plain.Notes) != 0 ||
		service.reads.Load() != reads {
		t.Fatalf("没写角色时不应查目录或改请求：%v %q，目录读取 %d 次", err, plain.Notes, service.reads.Load()-reads)
	}
	if inserted := insertImageReferences(contents); &inserted[0] != &contents[0] {
		t.Fatal("没写角色时 insertImageReferences 应原样返回传入的历史")
	}
}

// TestImageReferencesInteractionsUnchanged Interactions 入口的图片内容块带 Gemini 的键（imageMetadata、image_metadata）或别的类型的注解时，发给生成
// 服务的请求与不带时相同：参考图角色只认官方的 image_metadata 注解（见 TestInteractionImageReferences）
func TestImageReferencesInteractionsUnchanged(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	build := func(with bool) string {
		image := map[string]any{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString(testImage)}
		if with {
			image["imageMetadata"] = referenceType("BOGUS")
			image["image_metadata"] = map[string]any{"reference_type": "MASK"}
			image["annotations"] = []any{map[string]any{"type": "reference_type", "reference_type": "mask"}}
		}
		return mustJSONText(t, map[string]any{"model": imageOptionsNB3, "input": []any{
			map[string]any{"type": "user_input", "content": []any{image, map[string]any{"type": "text", "text": "改一下"}}},
		}})
	}
	service.last = nil
	if recorder := postJSON(t, handler, "/v1beta/interactions", build(false), nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("不带：%d %s", recorder.Code, recorder.Body.String())
	}
	plain := *service.last
	service.last = nil
	if recorder := postJSON(t, handler, "/v1beta/interactions", build(true), nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("带同名键：%d %s", recorder.Code, recorder.Body.String())
	}
	with := *service.last
	with.ID, plain.ID = "", ""
	if !reflect.DeepEqual(with, plain) {
		t.Fatalf("Interactions 带同名键时发给生成服务的请求应与不带时相同\n%+v\n%+v", with, plain)
	}
	referenceCheckCleared(t, "Interactions", with.Contents)
}

// TestImageReferenceDecodeErrorsUnchanged 请求体解码失败的 400 文案对所有模型与 eb3c94e 逐字节相同（在 eb3c94e 的副本里经同一入口跑出的原文：
// imageMetadata 按原文收下，不改变其他字段的类型错误与语法错误）；imageMetadata、image_metadata 写成任何类型都不因类型报错，旧图片模型照常生成
func TestImageReferenceDecodeErrorsUnchanged(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	const png = `{"mimeType":"image/png","data":"iVBORw0KGgo="}`
	for _, test := range []struct {
		body    string
		message string
	}{
		{`{"contents":[{"role":"user","parts":[{"inlineData":"x","imageMetadata":{"referenceType":"MASK"}}]}]}`,
			"json: cannot unmarshal string into Go struct field geminiPart.contents.parts.inlineData of type api.geminiBlobPart"},
		{`{"contents":[{"role":"user","parts":[{"text":5,"imageMetadata":{"referenceType":"MASK"}}]}]}`,
			"json: cannot unmarshal number into Go struct field geminiPart.contents.parts.text of type string"},
		{`{"contents":[{"role":"user","parts":[{"inlineData":` + png + `,"imageMetadata":{"referenceType":"MASK"},"speechMetadata":"x"}]}]}`,
			"json: cannot unmarshal string into Go struct field geminiPart.contents.parts.speechMetadata of type aistudio.SpeechMetadata"},
		{`{"contents":[{"role":"user","parts":[{"inlineData":` + png + `,"imageMetadata":}]}]}`, "invalid character '}' looking for beginning of value"},
		{`{"contents":[{"role":"user","parts":[{"inlineData":` + png + `,"imageMetadata":{"referenceType":"MASK"}}]}]`, "unexpected EOF"},
		{`{"contents":[{"role":"user","parts":[{"imageMetadata":{"referenceType":"MASK"}}]}]}`, "parts[0] must contain exactly one data field"},
		{`{"contents":[{"role":"user","parts":[{"inlineData":` + png + `,"imageMetadata":{"referenceType":"MASK"}},{"inlineData":{"mimeType":"image/png"},"image_metadata":5}]}]}`,
			"inlineData requires mimeType and data"},
		{`{"contents":[{"role":"user","parts":[{"inlineData":` + png + `,"imageMetadata":{"referenceType":7},"image_metadata":"x"}]}],"generationConfig":{"imageConfig":"x"}}`,
			"json: cannot unmarshal string into Go struct field geminiGenerationConfig.generationConfig.imageConfig of type api.geminiImageConfig"},
	} {
		want := `{"error":{"code":400,"message":` + mustJSONText(t, test.message) + `,"status":"INVALID_ARGUMENT"}}`
		for _, model := range []string{imageOptionsNB3, imageOptionsOld} {
			for _, path := range referencePaths(model) {
				status, response, _, _ := referencePost(t, handler, service, path, test.body)
				if status != http.StatusBadRequest || strings.TrimSpace(response) != want {
					t.Fatalf("%s %s：%d %s\n期望 %s", path, test.body, status, response, want)
				}
			}
		}
	}

	// 类型不对的 imageMetadata：旧图片模型照常生成（与 eb3c94e 不认这个字段时相同），NB3 为参考图角色写错的 400
	for _, metadata := range []string{`"imageMetadata":5`, `"image_metadata":"x"`, `"imageMetadata":{"referenceType":[1]}`, `"imageMetadata":{"reference_type":{}}`} {
		body := `{"contents":[{"role":"user","parts":[{"inlineData":` + png + `,` + metadata + `}]}]}`
		for _, path := range referencePaths(imageOptionsOld) {
			if status, response, _, _ := referencePost(t, handler, service, path, body); status != http.StatusOK {
				t.Fatalf("%s %s：旧图片模型不应报错：%d %s", path, metadata, status, response)
			}
		}
		for _, path := range referencePaths(imageOptionsNB3) {
			if status, response, _, _ := referencePost(t, handler, service, path, body); status != http.StatusBadRequest ||
				!strings.Contains(response, referenceError("contents[0].parts[0]")) {
				t.Fatalf("%s %s：%d %s", path, metadata, status, response)
			}
		}
	}
}

// referenceWithoutNote 返回去掉 note 之后的请求说明与 note 出现的次数
func referenceWithoutNote(notes []string, note string) ([]string, int) {
	var rest []string
	count := 0
	for _, line := range notes {
		if line == note {
			count++
			continue
		}
		rest = append(rest, line)
	}
	return rest, count
}

// TestImageReferencesDecidedBeforeRewrite 参考图角色按客户端写的原样决定，不受之后的恢复媒体链接、模型历史 SVG 改写与去掉模型消息里的媒体影响：
// NB3 写错时不论文件在不在、同一条消息里有没有这张图的链接文本（fileData 不带签名、没能恢复时整段去掉）都返回同样的 400；不在 NB3 范围的、
// model 消息里的，图片之后被改成链接文本、源码文字或整段去掉时同样写那一行说明，发出的历史与不写时相同；模型名末尾带 [1m] 时与生成时按同一个模型
func TestImageReferencesDecidedBeforeRewrite(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, dir := newMediaHandler(t, service, &mediaSettingsStub{})
	name, err := mediastore.New(dir).Save(testImage, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	present := "https://ai.example.com/media/" + name
	missing := "https://ai.example.com/media/" + strings.Repeat("e", 64) + ".png"
	fileData := func(uri string, metadata any) map[string]any {
		part := map[string]any{"fileData": map[string]any{"mimeType": "image/png", "fileUri": uri}}
		if metadata != nil {
			part["imageMetadata"] = metadata
		}
		return part
	}
	type bodyCase struct {
		name  string
		build func(metadata any) string
	}
	user := func(label string, text string, uri string) bodyCase {
		return bodyCase{label, func(metadata any) string {
			return mustJSONText(t, map[string]any{"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": text}, fileData(uri, metadata)}},
			}})
		}}
	}
	model := func(label string, part func(metadata any) []any) bodyCase {
		return bodyCase{label, func(metadata any) string {
			return mustJSONText(t, map[string]any{"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画"}}},
				map[string]any{"role": "model", "parts": append(part(metadata), map[string]any{"text": "好"})},
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": "继续"}}},
			}})
		}}
	}
	userCases := []bodyCase{
		user("同一条消息里已有链接文本、文件已清理", "![image]("+missing+")", missing),
		user("正文里带这张图的链接、文件已清理", "see ![a]("+missing+")", missing),
		user("没有链接文本、文件已清理", "改", missing),
		user("同一条消息里已有链接文本、文件还在", "![image]("+present+")", present),
		user("没有链接文本、文件还在", "改", present),
	}
	modelCases := []bodyCase{
		model("model 消息里改成源码文字的 SVG", func(metadata any) []any {
			part := map[string]any{"inlineData": map[string]any{"mimeType": "image/svg+xml", "data": base64.StdEncoding.EncodeToString([]byte(svgHistorySample))}}
			if metadata != nil {
				part["imageMetadata"] = metadata
			}
			return []any{part}
		}),
		model("model 消息里被去掉的 AVIF", func(metadata any) []any {
			part := map[string]any{"inlineData": map[string]any{"mimeType": "image/avif", "data": base64.StdEncoding.EncodeToString(modelMediaAVIF)}}
			if metadata != nil {
				part["imageMetadata"] = metadata
			}
			return []any{part}
		}),
		model("model 消息里已有链接文本、文件已清理的 fileData", func(metadata any) []any {
			return []any{map[string]any{"text": "![image](" + missing + ")"}, fileData(missing, metadata)}
		}),
	}

	// NB3 写错：三个入口都在调用生成服务前返回同样的 400
	for _, test := range userCases {
		for _, path := range referencePaths(imageOptionsNB3) {
			status, response, _, _ := referencePost(t, handler, service, path, test.build(referenceType("BOGUS")))
			if status != http.StatusBadRequest || !strings.Contains(response, `"message":"`+referenceError("contents[0].parts[1]")+`"`) {
				t.Fatalf("%s %s：NB3 写错应返回 400：%d %s", test.name, path, status, response)
			}
		}
	}

	// 不在 NB3 范围（用户消息与 model 消息）与 NB3 的 model 消息：发出的历史与不写时相同，只多一行说明
	ignored := "imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效（" + imageOptionsOld + " 不在范围内），已忽略"
	for _, test := range []struct {
		model, note, value string
		cases              []bodyCase
	}{
		{imageOptionsOld, ignored, "BOGUS", userCases},
		{imageOptionsOld, ignored, "MASK", modelCases},
		{imageOptionsNB3, geminiImageReference.modelTurnNote(), "BOGUS", modelCases},
	} {
		for _, body := range test.cases {
			for _, path := range referencePaths(test.model) {
				status, response, plainContents, plainNotes := referencePost(t, handler, service, path, body.build(nil))
				if status != http.StatusOK {
					t.Fatalf("%s %s 不写：%d %s", body.name, path, status, response)
				}
				status, response, withContents, withNotes := referencePost(t, handler, service, path, body.build(referenceType(test.value)))
				if status != http.StatusOK {
					t.Fatalf("%s %s：不应报错：%d %s", body.name, path, status, response)
				}
				if !reflect.DeepEqual(withContents, plainContents) {
					t.Fatalf("%s %s：发出的历史与不写时不同\n%s\n%s", body.name, path, describeContents(withContents), describeContents(plainContents))
				}
				if strings.Contains(path, ":countTokens") {
					continue
				}
				if rest, count := referenceWithoutNote(withNotes, test.note); count != 1 || !slices.Equal(rest, plainNotes) {
					t.Fatalf("%s %s：说明 %q（不写时 %q），应只多一行 %q", body.name, path, withNotes, plainNotes, test.note)
				}
			}
		}
	}

	// 在模型名解析之前查目录：模型名末尾带 [1m]（URL 里转义）时与生成时看到的是同一个模型，三个入口都按 NB3 返回 400
	wrong := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{referenceInline(testImage, "imageMetadata", referenceType("BOGUS"))}},
	}})
	for _, path := range referencePaths(imageOptionsNB3 + "%5B1m%5D") {
		if status, response, _, _ := referencePost(t, handler, service, path, wrong); status != http.StatusBadRequest ||
			!strings.Contains(response, `"message":"`+referenceError("contents[0].parts[0]")+`"`) {
			t.Fatalf("%s：%d %s", path, status, response)
		}
	}
}

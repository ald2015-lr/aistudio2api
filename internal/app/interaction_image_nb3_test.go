package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// NB3 经 Interactions 入口的端到端测试（公开入口到上游请求体）：请求体照官方 Nano Banana 3 示例的写法

// interactionImageAppReply 解出 Interactions 的非流式回复：交互 ID 与各张图片的类型
func interactionImageAppReply(t *testing.T, name, body string) (string, []string) {
	t.Helper()
	var reply struct {
		ID    string `json:"id"`
		Steps []struct {
			Content []struct {
				Type string `json:"type"`
				MIME string `json:"mime_type"`
			} `json:"content"`
		} `json:"steps"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("%s：%v：%s", name, err, body)
	}
	var mimes []string
	for _, step := range reply.Steps {
		for _, content := range step.Content {
			if content.Type == "image" {
				mimes = append(mimes, content.MIME)
			}
		}
	}
	return reply.ID, mimes
}

// interactionImageAppImage 返回一个图片内容块，reference 不为空时带参考图角色
func interactionImageAppImage(data string, reference string) string {
	block := `{"type":"image","mime_type":"image/png","data":"` + data + `"`
	if reference != "" {
		block += `,"annotations":[{"type":"image_metadata","reference_type":"` + reference + `"}]`
	}
	return block + `}`
}

// TestNB3InteractionsApp 官方示例的几种请求：透明 PNG、分层 SVG、放大、硬遮罩、图片搜索。GenerationConfig 第 27 项、内容与工具都照写的发给上游，
// mime_type 不发、在本机转换；带 previous_interaction_id 的下一轮发给上游的是模型原来的图片。Build 通道照 Gemini 原生的规则不带背景与任务、写一行
func TestNB3InteractionsApp(t *testing.T) {
	const path = "/v1beta/interactions"
	frames := imageV3GoldenFrames(t)
	row := nb3AppRow([]int{12, 21, 47, 49, 54, 102}, nil)
	base := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	mask := base64.StdEncoding.EncodeToString(imageEditAppPNG(t, 4, 4, false))
	const (
		baseText = "text:The previous image is the base image to edit."
		maskText = "text:The previous image is an edit mask for the base image: white pixels mark the area to edit and black pixels mark the area to keep. " +
			"Apply the following edit only inside the white area and keep everything else unchanged."
	)
	draw := []string{"text:画一只猫"}
	body := func(input, fields string) string {
		return `{"model":"` + nb3AppID + `","input":` + input + fields + `}`
	}
	for _, test := range []struct {
		name, input, fields, frame string
		image                      []any
		parts                      []string
		mimes                      []string
		// search 为搜索工具第 4 项里的检索类型，nil 为没有要求搜索（工具一项为默认槽，检索类型是空的）
		search []any
		// dropped 为 Build 通道不带背景或任务
		dropped bool
	}{
		{"透明 PNG", `"画一只猫"`, `,"response_format":{"type":"image","mime_type":"image/png","aspect_ratio":"1:1","image_size":"2K","background":"transparent"}`,
			"png", []any{"1:1", "2K", float64(2)}, draw, []string{"image/png"}, nil, true},
		{"JPEG 转 PNG", `"画一只猫"`, `,"response_format":{"type":"image","mime_type":"image/png","aspect_ratio":"16:9","image_size":"1K"}`,
			"jpeg", []any{"16:9", "1K"}, draw, []string{"image/png"}, nil, false},
		{"分层 SVG", `"画一只猫"`, `,"generation_config":{"image_config":{"task":"svg_layering"},"thinking_level":"medium"},"response_format":{"type":"image","aspect_ratio":"3:4","image_size":"2K"}`,
			"svg", []any{"3:4", "2K", nil, float64(2)}, draw, []string{"image/svg+xml", "image/png"}, nil, true},
		{"放大", `[` + interactionImageAppImage(base, "") + `]`,
			`,"generation_config":{"image_config":{"task":"upscale"}},"response_format":{"type":"image","image_size":"4K","mime_type":"image/png"}`,
			"png", []any{nil, "4K", nil, float64(1)}, []string{"inline:image/png:" + base}, []string{"image/png"}, nil, true},
		{"硬遮罩", `[` + interactionImageAppImage(base, "base_image") + `,` + interactionImageAppImage(mask, "mask") + `,{"type":"text","text":"换成红色跑车"}]`,
			`,"generation_config":{"thinking_level":"medium"},"response_format":{"type":"image","mime_type":"image/jpeg","image_size":"2K"}`,
			"png", []any{nil, "2K"}, []string{"inline:image/png:" + base, baseText, "inline:image/png:" + mask, maskText, "text:换成红色跑车"},
			[]string{"image/jpeg"}, nil, false},
		{"图片搜索", `"画一只猫"`, `,"tools":[{"type":"google_search","search_types":["web_search","image_search"]}],"response_format":[{"type":"text"},{"type":"image"}]`,
			"png", []any{nil, "2K"}, draw, []string{"image/png"}, []any{[]any{}, []any{}}, false},
		{"只搜图片", `"画一只猫"`, `,"tools":[{"type":"google_search","search_types":["image_search"]}]`,
			"png", []any{nil, "2K"}, draw, []string{"image/png"}, []any{nil, []any{}}, false},
	} {
		service, upstream := nb3AppService(t, [][]any{row}, frames[test.frame], frames[test.frame])
		recorder, entries := nb3AppPost(t, service, path, body(test.input, test.fields))
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 || len(entries) == 0 || entries[len(entries)-1].Error != "" {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", test.name, recorder.Code, len(sent), recorder.Body.String())
		}
		root, config := nb3AppConfig(t, sent[0])
		if len(config) != 27 || !reflect.DeepEqual(config[26], any(test.image)) {
			t.Fatalf("%s：GenerationConfig = %v，期望第 27 项 %v", test.name, config, test.image)
		}
		if got := imageReferenceAppParts(t, sent[0], false); !slices.Equal(got, test.parts) {
			t.Fatalf("%s：发往上游的内容 %q，期望 %q", test.name, got, test.parts)
		}
		search := test.search
		if search == nil {
			search = []any{}
		}
		if want := any([]any{[]any{nil, nil, nil, []any{nil, search}}}); !reflect.DeepEqual(root[6], want) {
			t.Fatalf("%s：工具 %v，期望 %v", test.name, root[6], want)
		}
		if _, mimes := interactionImageAppReply(t, test.name, recorder.Body.String()); !slices.Equal(mimes, test.mimes) {
			t.Fatalf("%s：图片 %v，期望 %v", test.name, mimes, test.mimes)
		}
		if progressLogged(service, "已忽略") || progressLogged(service, "未发送") {
			t.Fatalf("%s：说明 %v", test.name, serviceLogMessages(service.requests))
		}

		build := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
		service = nb3BuildService(t, build, row)
		// 图片原样内联（Build 通道不上传 Drive）
		service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
		recorder, _ = nb3AppPost(t, service, path, body(test.input, test.fields))
		bodies := build.sentBodies()
		if recorder.Code != http.StatusOK || len(bodies) != 1 {
			t.Fatalf("%s 经 Build：状态 %d，上游 %d 次：%s", test.name, recorder.Code, len(bodies), recorder.Body.String())
		}
		if strings.Contains(bodies[0], "transparent") || strings.Contains(bodies[0], "svg") || strings.Contains(bodies[0], "upscale") ||
			strings.Contains(bodies[0], `\"imageSearch\"`) != (test.search != nil) ||
			strings.Count(bodies[0], "The previous image is") != strings.Count(strings.Join(test.parts, ""), "The previous image is") ||
			progressLogged(service, nb3AppBuildImageNote) != test.dropped {
			t.Fatalf("%s 经 Build：请求体 %s，说明 %v", test.name, bodies[0], serviceLogMessages(service.requests))
		}
	}

	// 续接：要求 PNG、模型给的是 JPEG，下一轮发给上游的模型消息是原来的 JPEG
	service, upstream := nb3AppService(t, [][]any{row}, frames["jpeg"], frames["jpeg"])
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: &accessLogCapture{}})
	fields := `,"response_format":{"type":"image","mime_type":"image/png","image_size":"1K"}`
	recorder, _ := postFallbackTo(t, handler, &accessLogCapture{}, path, body(`"画一只猫"`, fields))
	id, mimes := interactionImageAppReply(t, "第一轮", recorder.Body.String())
	if recorder.Code != http.StatusOK || !slices.Equal(mimes, []string{"image/png"}) {
		t.Fatalf("第一轮：%d %v", recorder.Code, mimes)
	}
	recorder, _ = postFallbackTo(t, handler, &accessLogCapture{}, path, body(`"加一点烟"`, fields+`,"previous_interaction_id":"`+id+`"`))
	sent := upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 2 {
		t.Fatalf("第二轮：%d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	if jpegData := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "jpeg")); !strings.Contains(sent[1], `["image/jpeg","`+jpegData+`"]`) || strings.Contains(sent[1], "image/png") {
		t.Fatalf("第二轮应带模型原来的 JPEG：%s", sent[1])
	}
}

// TestInteractionsOldImageModelApp 旧图片模型经 Interactions：带 background、image_config、参考图角色与 search_types 时上游请求体与响应都与不带时相同
// （只写请求说明），mime_type 照旧 400、不发上游
func TestInteractionsOldImageModelApp(t *testing.T) {
	const path = "/v1beta/interactions"
	frames := imageV3GoldenFrames(t)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{12, 21, 47, 49, 54}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	base := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	send := func(body string) (int, string, []string, *trackedService) {
		t.Helper()
		service, upstream := nb3AppService(t, [][]any{old}, frames["jpeg"])
		recorder, _ := nb3AppPost(t, service, path, body)
		sent := upstream.sent()
		if len(sent) == 0 {
			return recorder.Code, "", nil, service
		}
		_, mimes := interactionImageAppReply(t, "旧图片模型", recorder.Body.String())
		return recorder.Code, sent[0], mimes, service
	}
	body := func(reference, format, fields, tool string) string {
		return `{"model":"` + imageV3GoldenImage + `","input":[` + interactionImageAppImage(base, reference) + `,{"type":"text","text":"画一只猫"}],` +
			`"response_format":{"type":"image","aspect_ratio":"16:9","image_size":"1K"` + format + `}` + fields + `,"tools":[{"type":"google_search"` + tool + `}]}`
	}
	status, plain, plainMIMEs, _ := send(body("", "", "", ""))
	if status != http.StatusOK || !slices.Equal(plainMIMEs, []string{"image/jpeg"}) {
		t.Fatalf("不带新字段：%d %v", status, plainMIMEs)
	}
	status, with, mimes, service := send(body("mask", `,"background":"transparent"`,
		`,"generation_config":{"image_config":{"task":"upscale","aspect_ratio":"1:1","image_size":"4K"}}`, `,"search_types":["image_search"]`))
	if status != http.StatusOK || with != plain || !slices.Equal(mimes, plainMIMEs) {
		t.Fatalf("应与不带新字段时相同：%d %v\n%s\n%s", status, mimes, with, plain)
	}
	for _, field := range []string{"google_search.search_types", "annotations.reference_type", "response_format.background"} {
		if !progressLogged(service, field+" 只对 Nano Banana 3 这类图片模型生效（"+imageV3GoldenImage+" 不在范围内），已忽略") {
			t.Fatalf("没有 %s 的说明：%v", field, serviceLogMessages(service.requests))
		}
	}
	if status, sent, _, _ := send(body("", `,"mime_type":"image/png"`, "", "")); status != http.StatusBadRequest || sent != "" {
		t.Fatalf("mime_type 应照旧 400：%d %s", status, sent)
	}
}

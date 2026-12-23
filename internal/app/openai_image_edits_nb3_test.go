package app

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 图片编辑（/v1/images/edits）的端到端测试：公开入口到上游请求体

// imageEditAppPNG 返回 width×height 的 PNG；hole 为真时左半边完全透明、右半边不透明（OpenAI 写法的遮罩），否则为不透明的灰度图
func imageEditAppPNG(t *testing.T, width, height int, hole bool) []byte {
	t.Helper()
	var picture image.Image = image.NewGray(image.Rect(0, 0, width, height))
	if hole {
		mask := image.NewNRGBA(image.Rect(0, 0, width, height))
		for y := range height {
			for x := width / 2; x < width; x++ {
				mask.SetNRGBA(x, y, color.NRGBA{R: 80, A: 255})
			}
		}
		picture = mask
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// imageEditAppBody 返回 JSON 写法的编辑请求体，fields 为其余字段（含开头的逗号）
func imageEditAppBody(model string, fields string, images ...[]byte) string {
	var items []string
	for _, data := range images {
		items = append(items, `{"image_url":"data:image/png;base64,`+base64.StdEncoding.EncodeToString(data)+`"}`)
	}
	return `{"model":"` + model + `","prompt":"改成蓝天","images":[` + strings.Join(items, ",") + `]` + fields + `}`
}

// imageEditAppMask 核对发往上游的遮罩（Base64）为 width×height 的黑白 PNG：左半边为白（要改），右半边为黑
func imageEditAppMask(t *testing.T, name, encoded string, width, height int) {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("%s：遮罩不是 Base64：%v", name, err)
	}
	decoded, err := png.Decode(bytes.NewReader(data))
	if err != nil || decoded.Bounds().Size() != image.Pt(width, height) {
		t.Fatalf("%s：遮罩 %v %v", name, decoded, err)
	}
	for y := range height {
		for x := range width {
			want := uint32(0)
			if x < width/2 {
				want = 0xffff
			}
			if r, g, b, a := decoded.At(x, y).RGBA(); r != want || g != want || b != want || a != 0xffff {
				t.Fatalf("%s：遮罩 (%d,%d) 为 %x %x %x %x，期望灰度 %x", name, x, y, r, g, b, a, want)
			}
		}
	}
}

// TestNB3ImageEditsApp NB3 经 /v1/images/edits：图片与提示词按顺序内联发往上游；1K 以内的图片没写尺寸时 GenerationConfig 没有第 27 项（省略尺寸），
// 更大的照旧为目录默认的 2K，写了 size、背景时与生成相同；遮罩换成黑白 PNG，第一张图片与遮罩后各有一句说明；multipart 与 JSON 发出的请求相同
func TestNB3ImageEditsApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	const (
		path     = "/v1/images/edits"
		baseText = "text:The previous image is the base image to edit."
		maskText = "text:The previous image is an edit mask for the base image: white pixels mark the area to edit and black pixels mark the area to keep. " +
			"Apply the following edit only inside the white area and keep everything else unchanged."
		prompt = "text:改成蓝天"
	)
	small, second, large, hole := imageEditAppPNG(t, 40, 30, false), imageEditAppPNG(t, 8, 8, false), imageEditAppPNG(t, 1200, 1200, false), imageEditAppPNG(t, 40, 30, true)
	inline := func(data []byte) string { return "inline:image/png:" + base64.StdEncoding.EncodeToString(data) }
	mask := `,"mask":{"image_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(hole) + `"}`
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil)}
	send := func(name string, body string) string {
		t.Helper()
		service, upstream := nb3AppService(t, rows, frames["jpeg"])
		recorder, entries := nb3AppPost(t, service, path, body)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 || len(entries) == 0 || entries[len(entries)-1].Error != "" || entries[len(entries)-1].Path != path {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", name, recorder.Code, len(sent), recorder.Body.String())
		}
		if mimes, _ := openAIImagesAppFormats(t, recorder.Body.String()); !slices.Equal(mimes, []string{"image/jpeg"}) {
			t.Fatalf("%s：图片 %v", name, mimes)
		}
		return sent[0]
	}
	for _, test := range []struct {
		name, fields string
		images       [][]byte
		image        any
		want         []string
	}{
		{"1K 以内", ``, [][]byte{small}, nil, []string{inline(small), prompt}},
		{"更大", ``, [][]byte{small, large}, []any{nil, "2K"}, []string{inline(small), inline(large), prompt}},
		{"写了尺寸", `,"size":"1024x1024","quality":"auto"`, [][]byte{small}, []any{"1:1", "1K"}, []string{inline(small), prompt}},
		{"背景", `,"background":"transparent"`, [][]byte{small}, []any{nil, nil, float64(2)}, []string{inline(small), prompt}},
		{"遮罩", mask, [][]byte{small, second}, nil, []string{inline(small), baseText, inline(second), "遮罩", maskText, prompt}},
	} {
		body := send(test.name, imageEditAppBody(nb3AppID, test.fields, test.images...))
		root, config := nb3AppConfig(t, body)
		var image any
		if len(config) > 26 {
			image = config[26]
		}
		if root[0] != "models/"+nb3AppID || !reflect.DeepEqual(image, test.image) {
			t.Fatalf("%s：上游模型 %v，第 27 项 %v，期望 %v", test.name, root[0], image, test.image)
		}
		got := imageReferenceAppParts(t, body, false)
		if at := slices.Index(test.want, "遮罩"); at >= 0 && at < len(got) {
			encoded, ok := strings.CutPrefix(got[at], "inline:image/png:")
			if !ok {
				t.Fatalf("%s：第 %d 个 part 不是 PNG：%q", test.name, at, got)
			}
			imageEditAppMask(t, test.name, encoded, 40, 30)
			got[at] = "遮罩"
		}
		if !slices.Equal(got, test.want) {
			t.Fatalf("%s：发往上游的内容 %.200q\n期望 %.200q", test.name, got, test.want)
		}
	}

	// multipart 发出的请求与 JSON 相同
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	for name, value := range map[string]string{"model": nb3AppID, "prompt": "改成蓝天", "n": "1"} {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []struct {
		name string
		data []byte
	}{{"image[]", small}, {"image[]", second}, {"mask", hole}} {
		part, err := writer.CreateFormFile(file.name, "a.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	service, upstream := nb3AppService(t, rows, frames["jpeg"])
	request := httptest.NewRequest(http.MethodPost, path, &form)
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	api.NewHandler(service, api.Config{APIKey: "sk-test"}).ServeHTTP(recorder, request)
	sent := upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("multipart：状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	fromJSON := send("JSON", imageEditAppBody(nb3AppID, mask, small, second))
	jsonRoot, jsonConfig := nb3AppConfig(t, fromJSON)
	formRoot, formConfig := nb3AppConfig(t, sent[0])
	if !reflect.DeepEqual(jsonRoot[1], formRoot[1]) || !reflect.DeepEqual(jsonConfig, formConfig) {
		t.Fatalf("multipart 与 JSON 发出的请求不同\n%.400s\n%.400s", sent[0], fromJSON)
	}
}

// TestImageEditsChannelsApp Build 通道同样省略尺寸；合并目录判为 NB3、所选账户的目录行不在范围时不把 auto 字样发出去，与旧图片模型没写尺寸时相同；
// 旧图片模型的遮罩后为原项目的编辑说明，没有底图说明
func TestImageEditsChannelsApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	const path = "/v1/images/edits"
	small, hole := imageEditAppPNG(t, 40, 30, false), imageEditAppPNG(t, 40, 30, true)
	mask := `,"mask":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(hole) + `"`
	nb3Row := nb3AppRow([]int{21, 47, 49, 102}, nil)

	build := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
	service := nb3BuildService(t, build, nb3Row)
	// 图片原样内联（假上游不支持 Drive）
	service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
	recorder, _ := nb3AppPost(t, service, path, imageEditAppBody(nb3AppID, mask, small))
	if sent := build.sentBodies(); recorder.Code != http.StatusBadGateway || len(sent) != 1 || strings.Contains(sent[0], "imageSize") || strings.Contains(sent[0], "auto") ||
		!strings.Contains(sent[0], base64.StdEncoding.EncodeToString(small)) || !strings.Contains(sent[0], "edit mask for the base image") {
		t.Fatalf("Build：状态 %d，请求体 %v", recorder.Code, sent)
	}

	imageOf := func(body string) any {
		t.Helper()
		if _, config := nb3AppConfig(t, body); len(config) > 26 {
			return config[26]
		}
		return nil
	}
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	service, upstream := nb3AppService(t, [][]any{old}, frames["jpeg"])
	recorder, _ = nb3AppPost(t, service, path, imageEditAppBody(imageV3GoldenImage, mask, small))
	sent := upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("旧图片模型：状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	parts := imageReferenceAppParts(t, sent[0], false)
	if len(parts) != 4 || !strings.HasPrefix(parts[2], "text:The previous image is an edit mask for the first image: ") || parts[3] != "text:改成蓝天" {
		t.Fatalf("旧图片模型的内容 %.200q", parts)
	}
	imageEditAppMask(t, "旧图片模型", strings.TrimPrefix(parts[1], "inline:image/png:"), 40, 30)
	plain := imageOf(sent[0])

	stale := imageV3GoldenRow(nb3AppID, []int{21, 47, 49}, 32768)
	stale[75], stale[76] = []int{1, 3}, []int{1, 2, 3, 4}
	split := &autoToolsGoldenUpstream{streams: []string{frames["png"]}}
	service = chatImageAppSplitService(t, split, [][]any{stale}, [][]any{nb3Row})
	recorder, _ = nb3AppPost(t, service, path, imageEditAppBody(nb3AppID, ``, small))
	if sent := split.sent(); recorder.Code != http.StatusOK || len(sent) != 1 || !reflect.DeepEqual(imageOf(sent[0]), plain) ||
		!progressLogged(service, "所选账户的模型目录不在 Nano Banana 3 范围，image_size auto 未发送（按没写处理）") {
		t.Fatalf("目录行不在范围：状态 %d，第 27 项应为 %v：%v，说明 %v", recorder.Code, plain, sent, serviceLogMessages(service.requests))
	}
}

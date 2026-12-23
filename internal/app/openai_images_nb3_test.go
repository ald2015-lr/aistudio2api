package app

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// NB3 经 /v1/images/generations 的端到端测试（公开入口到上游请求体）与 512 分辨率在各入口的改写

// openAIImagesAppBody 返回 /v1/images/generations 的请求体，fields 为 model、prompt 之后的字段（含开头的逗号）
func openAIImagesAppBody(model string, fields string) string {
	return `{"model":"` + model + `","prompt":"画一只猫"` + fields + `}`
}

// openAIImagesAppFormats 返回响应里各张图片的 MIME 与 output_format
func openAIImagesAppFormats(t *testing.T, body string) ([]string, string) {
	t.Helper()
	var response struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
		OutputFormat string `json:"output_format"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatalf("%v：%s", err, body)
	}
	var mimes []string
	for _, item := range response.Data {
		mimeType, _, _ := strings.Cut(strings.TrimPrefix(item.URL, "data:"), ";")
		mimes = append(mimes, mimeType)
	}
	return mimes, response.OutputFormat
}

// TestNB3OpenAIImagesApp NB3 经 /v1/images/generations：size 选到 1K 时 GenerationConfig 第 27 项明确带 1K，没写 size、quality 时照旧为目录默认的
// 2K；8K、背景与分层 SVG 任务照发；要求的格式在本机转换，不发给上游；账户没有码 102 时不发背景、经 Build 时背景与任务都不发，各写一行
func TestNB3OpenAIImagesApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	const path = "/v1/images/generations"
	full, noBackground := []int{21, 47, 49, 102}, []int{21, 47, 49}
	for _, test := range []struct {
		name, model, fields, frame string
		codes                      []int
		image                      []any
		mimes                      []string
		format                     string
		note                       string
	}{
		{"没写", nb3AppID, ``, "jpeg", full, []any{nil, "2K"}, []string{"image/jpeg"}, "", ""},
		{"1024x1024", nb3AppID, `,"size":"1024x1024"`, "jpeg", full, []any{"1:1", "1K"}, []string{"image/jpeg"}, "", ""},
		{"512x512", nb3AppID, `,"size":"512x512"`, "jpeg", full, []any{"1:1", "1K"}, []string{"image/jpeg"}, "", aistudio.ImageV3Size512Note},
		{"透明 PNG", nb3AppID, `,"size":"1024x1024","background":"transparent","output_format":"png"`, "png", full,
			[]any{"1:1", "1K", float64(2)}, []string{"image/png"}, "png", ""},
		{"JPEG 转 PNG", nb3AppID, `,"quality":"xhigh","output_format":"png"`, "jpeg", full, []any{nil, "4K"}, []string{"image/png"}, "png", ""},
		{"8K 不转换", nb3AppID, `,"quality":"max","output_format":"png"`, "jpeg", full, []any{nil, "8K"}, []string{"image/jpeg"}, "jpeg",
			"8K 图片不在本机转换，按模型原样返回"},
		{"分层 SVG", nb3AppID, `,"output_format":"svg"`, "svg", full, []any{nil, "2K", nil, float64(2)}, []string{"image/svg+xml", "image/png"}, "svg", ""},
		{"目录别名", "golden-painter-latest", `,"size":"1024x1024","background":"opaque"`, "jpeg", full, []any{"1:1", "1K", float64(3)},
			[]string{"image/jpeg"}, "", ""},
		{"没有码 102", nb3AppID, `,"background":"transparent","output_format":"svg"`, "svg", noBackground, []any{nil, "2K", nil, float64(2)},
			[]string{"image/svg+xml", "image/png"}, "svg", nb3AppNoBackgroundNote},
	} {
		service, upstream := nb3AppService(t, [][]any{nb3AppRow(test.codes, nb3AppAlias("golden-painter-latest"))}, frames[test.frame])
		recorder, entries := nb3AppPost(t, service, path, openAIImagesAppBody(test.model, test.fields))
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 || len(entries) == 0 || entries[len(entries)-1].Error != "" {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", test.name, recorder.Code, len(sent), recorder.Body.String())
		}
		if root, config := nb3AppConfig(t, sent[0]); root[0] != "models/"+nb3AppID || len(config) != 27 || !reflect.DeepEqual(config[26], test.image) {
			t.Fatalf("%s：上游模型 %v，GenerationConfig = %v，期望第 27 项 %v", test.name, root[0], config, test.image)
		}
		if mimes, format := openAIImagesAppFormats(t, recorder.Body.String()); !slices.Equal(mimes, test.mimes) || format != test.format {
			t.Fatalf("%s：图片 %v，output_format %q；期望 %v %q", test.name, mimes, format, test.mimes, test.format)
		}
		if test.note != "" && !progressLogged(service, test.note) ||
			test.note != aistudio.ImageV3Size512Note && progressLogged(service, aistudio.ImageV3Size512Note) {
			t.Fatalf("%s：说明 %v", test.name, serviceLogMessages(service.requests))
		}
	}

	// Build：背景与任务都不带，只有宽高比与尺寸，写一行说明（假上游只回文字，响应照旧 502）
	upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
	service := nb3BuildService(t, upstream, nb3AppRow(full, nil))
	recorder, _ := nb3AppPost(t, service, path, openAIImagesAppBody(nb3AppID, `,"size":"1024x1024","background":"opaque","output_format":"svg"`))
	sent := upstream.sentBodies()
	if recorder.Code != http.StatusBadGateway || len(sent) != 1 || strings.Contains(sent[0], "opaque") || strings.Contains(sent[0], "svg") ||
		!strings.Contains(sent[0], `\"imageConfig\":{\"aspectRatio\":\"1:1\",\"imageSize\":\"1K\"}`) || !progressLogged(service, nb3AppBuildImageNote) {
		t.Fatalf("Build：状态 %d，请求体 %v，说明 %v", recorder.Code, sent, serviceLogMessages(service.requests))
	}
}

// TestOpenAIImagesOldModelApp 旧图片模型经 /v1/images/generations：带 background、output_compression、output_format 时上游请求体与响应里的图片都与
// 不带时相同，1024x1024 照旧只写宽高比，512x512 照旧发 512、没有改为 1K 的说明
func TestOpenAIImagesOldModelApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	send := func(fields string) (string, []string, *trackedService) {
		t.Helper()
		service, upstream := nb3AppService(t, [][]any{old}, frames["jpeg"])
		recorder, _ := nb3AppPost(t, service, "/v1/images/generations", openAIImagesAppBody(imageV3GoldenImage, fields))
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", fields, recorder.Code, len(sent), recorder.Body.String())
		}
		mimes, _ := openAIImagesAppFormats(t, recorder.Body.String())
		return sent[0], mimes, service
	}
	for size, image := range map[string][]any{"1024x1024": {"1:1"}, "512x512": {"1:1", "512"}} {
		plain, plainMIMEs, _ := send(`,"size":"` + size + `"`)
		with, mimes, service := send(`,"size":"` + size + `","background":"transparent","output_format":"png","output_compression":40`)
		if with != plain || !slices.Equal(mimes, plainMIMEs) || !slices.Equal(mimes, []string{"image/jpeg"}) {
			t.Fatalf("%s：应与不带新字段时相同\n%s\n%s\n%v", size, with, plain, mimes)
		}
		if _, config := nb3AppConfig(t, plain); len(config) <= 26 || !reflect.DeepEqual(config[26], image) {
			t.Fatalf("%s：GenerationConfig = %v", size, config)
		}
		if progressLogged(service, aistudio.ImageV3Size512Note) {
			t.Fatalf("%s：旧图片模型不应写 512 的说明：%v", size, serviceLogMessages(service.requests))
		}
	}
}

// TestNB3Size512App 512 在能要求它的各入口（Gemini 原生的 imageConfig 与 responseFormat、OpenAI Chat 的 image_config、模型名后缀 -512、
// Interactions）都改为 1K 并写一行，Playground 与 Build 相同；旧图片模型照旧发 512、没有说明；所选账户的目录行不在 NB3 范围时照旧原样发送，
// /v1/images/generations 在协议层选档，这时也是 1K
func TestNB3Size512App(t *testing.T) {
	const gemini = `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{`
	type entry struct{ name, path, body string }
	entries := func(model string) []entry {
		generate := "/v1beta/models/" + model + ":generateContent"
		return []entry{
			{"imageConfig", generate, gemini + `"imageConfig":{"imageSize":"512"}}}`},
			{"imageConfig 流式", "/v1beta/models/" + model + ":streamGenerateContent?alt=sse", gemini + `"imageConfig":{"imageSize":"512"}}}`},
			{"responseFormat 枚举名", generate, gemini + `"responseFormat":{"image":{"imageSize":"IMAGE_SIZE_FIVE_TWELVE"}}}}`},
			{"Chat", "/v1/chat/completions", chatImageAppBody(model, false, "画一只猫", `{"image_size":"512"}`)},
			{"Interactions", "/v1beta/interactions", `{"model":"` + model + `","input":"画一只猫","response_format":{"type":"image","image_size":"512"}}`},
		}
	}
	nb3Row := nb3AppRow([]int{21, 47, 49, 102}, nil)
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	imageOf := func(name, body string) any {
		t.Helper()
		_, config := nb3AppConfig(t, body)
		if len(config) <= 26 {
			t.Fatalf("%s：GenerationConfig = %v", name, config)
		}
		return config[26]
	}
	check := func(name string, service *trackedService, code int, sent []string, size string, noted bool) {
		t.Helper()
		if code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次", name, code, len(sent))
		}
		if image := imageOf(name, sent[0]); !reflect.DeepEqual(image, []any{nil, size}) {
			t.Fatalf("%s：第 27 项 %v，期望分辨率 %s", name, image, size)
		}
		if progressLogged(service, aistudio.ImageV3Size512Note) != noted {
			t.Fatalf("%s：说明 %v", name, serviceLogMessages(service.requests))
		}
	}
	suffixed := entry{"模型名后缀", "/v1/chat/completions", chatImageAppBody(nb3AppID+"-512", false, "画一只猫", "")}
	for _, test := range append(entries(nb3AppID), suffixed) {
		service, upstream := nb3AppService(t, [][]any{nb3Row}, stream)
		recorder, _ := nb3AppPost(t, service, test.path, test.body)
		check(test.name, service, recorder.Code, upstream.sent(), "1K", true)

		build := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
		service = nb3BuildService(t, build, nb3Row)
		recorder, _ = nb3AppPost(t, service, test.path, test.body)
		if sent := build.sentBodies(); recorder.Code != http.StatusOK || len(sent) != 1 || !strings.Contains(sent[0], `\"imageConfig\":{\"imageSize\":\"1K\"}`) ||
			!progressLogged(service, aistudio.ImageV3Size512Note) {
			t.Fatalf("%s 经 Build：状态 %d，请求体 %v，说明 %v", test.name, recorder.Code, sent, serviceLogMessages(service.requests))
		}
	}
	// 旧图片模型
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	for _, test := range entries(imageV3GoldenImage) {
		service, upstream := nb3AppService(t, [][]any{old}, stream)
		recorder, _ := nb3AppPost(t, service, test.path, test.body)
		check("旧图片模型 "+test.name, service, recorder.Code, upstream.sent(), "512", false)
	}
	// 合并目录判为 NB3、所选账户的目录行不在范围
	staleRow := imageV3GoldenRow(nb3AppID, []int{21, 47, 49}, 32768)
	staleRow[75], staleRow[76] = []int{1, 3}, []int{1, 2, 3, 4}
	for _, test := range []struct {
		entry
		image []any
		noted bool
	}{
		{entries(nb3AppID)[0], []any{nil, "512"}, false},
		{entry{"images", "/v1/images/generations", openAIImagesAppBody(nb3AppID, `,"size":"512x512"`)}, []any{"1:1", "1K"}, true},
	} {
		upstream := &autoToolsGoldenUpstream{streams: []string{imageV3GoldenFrames(t)["png"]}}
		service := chatImageAppSplitService(t, upstream, [][]any{staleRow}, [][]any{nb3Row})
		recorder, _ := nb3AppPost(t, service, test.path, test.body)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 || !reflect.DeepEqual(imageOf(test.name, sent[0]), any(test.image)) ||
			progressLogged(service, aistudio.ImageV3Size512Note) != test.noted {
			t.Fatalf("目录行不在范围 %s：状态 %d，请求体 %v，说明 %v", test.name, recorder.Code, sent, serviceLogMessages(service.requests))
		}
	}
}

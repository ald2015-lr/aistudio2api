package api

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestUpscaleSmallInput 放大到 8K 时量出太小的输入图片：面积不超过 2048 个 32×32 的块、长边又不到 4096 的算太小；只看真的会放大的图片；读不出大小的、
// 目标不是 8K 的、别的任务不算
func TestUpscaleSmallInput(t *testing.T) {
	png := func(width, height int) aistudio.Part {
		return aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: editTestSizedPNG(t, width, height)}}
	}
	webp := aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/webp", Data: editTestWebP(1024, 768, nil)}}
	user := func(parts ...aistudio.Part) []aistudio.Content {
		return []aistudio.Content{{Role: aistudio.RoleUser, Parts: parts}}
	}
	eightK := aistudio.ImageConfig{Task: "upscale", ImageSize: "8K"}
	for _, test := range []struct {
		name     string
		image    aistudio.ImageConfig
		contents []aistudio.Content
		want     string
	}{
		{"1K", eightK, user(png(1024, 1024)), "1024x1024"},
		{"1080p", eightK, user(png(1920, 1080)), "1920x1080"},
		{"正好 2048 块", eightK, user(png(2048, 1024)), "2048x1024"},
		{"超过 2048 块", eightK, user(png(2048, 1025)), ""},
		{"长边不到 4096", eightK, user(png(4095, 64)), "4095x64"},
		{"长边 4096", eightK, user(png(4096, 64)), ""},
		{"几张里太小的都列出", eightK, user(png(1024, 1024), png(2048, 2048), webp), "1024x1024、1024x768"},
		{"枚举名与小写", aistudio.ImageConfig{Task: "upscale", ImageSize: "IMAGE_SIZE_EIGHT_K"}, user(png(512, 512)), "512x512"},
		{"8k", aistudio.ImageConfig{Task: "upscale", ImageSize: " 8k "}, user(png(512, 512)), "512x512"},
		{"上一条模型消息里的", eightK, append(append(user(aistudio.Part{Text: "a"}), aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{png(1024, 1024)}}),
			user(aistudio.Part{Text: "upscale it"})...), "1024x1024"},
		{"历史里不放大的不看", eightK, append(append(user(png(512, 512)), aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "b"}}}),
			user(png(2048, 2048))...), ""},
		{"文件读不出大小", eightK, user(aistudio.Part{File: &aistudio.FileRef{ID: "file-1", MIME: "image/png"}}), ""},
		{"4K", aistudio.ImageConfig{Task: "upscale", ImageSize: "4K"}, user(png(1024, 1024)), ""},
		{"分层 SVG", aistudio.ImageConfig{Task: "svg_layering", ImageSize: "8K"}, user(png(1024, 1024)), ""},
		{"没有任务", aistudio.ImageConfig{ImageSize: "8K"}, user(png(1024, 1024)), ""},
	} {
		if got := upscaleSmallInput(test.image, test.contents); got != test.want {
			t.Errorf("%s：太小的图片 %q，期望 %q", test.name, got, test.want)
		}
	}
}

// TestUpscaleSmallInputEntries Gemini 原生、OpenAI Chat（含模型名后缀给的 8K）与 Interactions 放大到 8K 时都把太小的输入图片交给生成服务，由它在任务真的
// 发送时写说明；协议层不写说明、不改尺寸
func TestUpscaleSmallInputEntries(t *testing.T) {
	service, handler := interactionImagesService(t)
	data := base64.StdEncoding.EncodeToString(editTestSizedPNG(t, 64, 32))
	chat := func(model, fields string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}]}]` +
			`,"image_config":{"task":"upscale"` + fields + `}}`
	}
	for _, test := range []struct{ name, path, body string }{
		{"Gemini", "/v1beta/models/" + imageOptionsNB3 + ":generateContent", `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + data + `"}}]}],` +
			`"generationConfig":{"imageConfig":{"task":"UPSCALE","imageSize":"8K"}}}`},
		{"Chat", "/v1/chat/completions", chat(imageOptionsNB3, `,"image_size":"8k"`)},
		{"Chat 后缀", "/v1/chat/completions", chat(imageOptionsNB3+"-8k", "")},
		{"Interactions", "/v1beta/interactions", `{"model":"` + imageOptionsNB3 + `","input":[{"type":"image","mime_type":"image/png","data":"` + data + `"}],` +
			`"generation_config":{"image_config":{"task":"upscale"}},"response_format":{"type":"image","image_size":"8K"}}`},
	} {
		service.last = nil
		recorder := postJSON(t, handler, test.path, test.body, nil)
		if recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", test.name, recorder.Code, recorder.Body.String())
		}
		if image := service.last.Config.ImageConfig; image == nil || image.UpscaleSmallInput != "64x32" || image.ImageSize != "8K" || len(service.last.Notes) != 0 {
			t.Errorf("%s：图片设置 %+v，说明 %q", test.name, image, service.last.Notes)
		}
	}
}

// TestLayeringSignatureNoteHeld 要求分层 SVG、模型历史里有还原不到签名的图片：四个能写这个任务的入口都不写“没有带回思考签名、照原样发送”，改放进图片设置
// 交给生成服务（任务没有发送时才写）；放大与没有任务时照旧写。别的说明不受影响
func TestLayeringSignatureNoteHeld(t *testing.T) {
	service, handler := interactionImagesService(t)
	data := base64.StdEncoding.EncodeToString(modelMediaPNG)
	note := imageSignatureMissingNote + " | 没有登记的图片=1（不是这个模型经本服务生成的、图片内容变了、服务重启过，或登记已淘汰）"
	config := func(format, task string) string {
		if task == "" {
			return ""
		}
		return strings.ReplaceAll(format, "TASK", task)
	}
	entries := []struct {
		name, path string
		body       func(task string) string
	}{
		{"Gemini", "/v1beta/models/" + imageOptionsNB3 + ":generateContent", func(task string) string {
			return `{"contents":[{"role":"user","parts":[{"text":"画"}]},{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + data + `"}}]},` +
				`{"role":"user","parts":[{"text":"改"}]}]` + config(`,"generationConfig":{"imageConfig":{"task":"TASK"}}`, task) + `}`
		}},
		{"Chat", "/v1/chat/completions", func(task string) string {
			return `{"model":"` + imageOptionsNB3 + `","messages":[{"role":"user","content":"画"},{"role":"assistant","content":"![media](data:image/png;base64,` + data + `)"},` +
				`{"role":"user","content":"改"}]` + config(`,"image_config":{"task":"TASK"}`, task) + `}`
		}},
		{"Interactions", "/v1beta/interactions", func(task string) string {
			return `{"model":"` + imageOptionsNB3 + `","input":[{"type":"user_input","content":[{"type":"text","text":"画"}]},{"type":"model_output","content":[{"type":"image",` +
				`"mime_type":"image/png","data":"` + data + `"}]},{"type":"user_input","content":[{"type":"text","text":"改"}]}]` +
				config(`,"generation_config":{"image_config":{"task":"TASK"}}`, task) + `}`
		}},
		{"Responses", "/v1/responses", func(task string) string {
			format := ""
			if task == "svg_layering" {
				format = `,"output_format":"svg"`
			}
			return `{"model":"` + imageOptionsNB3 + `","input":[{"role":"user","content":"画"},{"type":"image_generation_call","result":"` + data + `"},{"role":"user","content":"改"}],` +
				`"tools":[{"type":"image_generation"` + format + `}]}`
		}},
	}
	for _, entry := range entries {
		for _, task := range []string{"svg_layering", "upscale", ""} {
			if entry.name == "Responses" && task == "upscale" {
				continue
			}
			service.last = nil
			if recorder := postJSON(t, handler, entry.path, entry.body(task), nil); recorder.Code != http.StatusOK || service.last == nil {
				t.Fatalf("%s %s：%d %s", entry.name, task, recorder.Code, recorder.Body.String())
			}
			held, written := "", []string{note}
			if task == "svg_layering" {
				held, written = note, nil
			}
			got := ""
			if image := service.last.Config.ImageConfig; image != nil {
				got = image.UnsignedHistory
			}
			if !slices.Equal(service.last.Notes, written) || got != held {
				t.Errorf("%s %q：说明 %q，留给生成服务的 %q\n期望 %q、%q", entry.name, task, service.last.Notes, got, written, held)
			}
		}
	}

	// 只移走这一条，别的说明留着
	image := &aistudio.ImageConfig{Task: imageTaskSVG}
	request := &aistudio.GenerateRequest{Notes: []string{"别的", note, "另一条"}, Config: aistudio.GenerationConfig{ImageConfig: image}}
	if holdImageSignatureNote(request); !slices.Equal(request.Notes, []string{"别的", "另一条"}) || image.UnsignedHistory != note {
		t.Errorf("说明 %q，留下的 %q", request.Notes, image.UnsignedHistory)
	}
	if holdImageSignatureNote(request); len(request.Notes) != 2 || image.UnsignedHistory != note {
		t.Errorf("再调用一次不应丢掉留下的说明：%q %q", request.Notes, image.UnsignedHistory)
	}
}

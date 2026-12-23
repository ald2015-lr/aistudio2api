package api

import (
	"bytes"
	"context"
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

// OpenAI Images（/v1/images/generations）的图片设置在 NB3 范围的映射（openai_images.go）：size 与 quality 选分辨率、背景、输出格式与分层 SVG；
// 其他模型发出的请求与响应照旧

// openAIImagesAlias 为测试目录里 NB3 的目录别名（不含原名）
const openAIImagesAlias = "golden-painter-latest"

// openAIImagesModels 为测试用的合并目录：NB3（宽高比 1:1、2:3、3:2、9:16、16:9，分辨率 1K、2K、4K、512，另列出 8K，带目录别名）、没有列出 8K 与
// 分辨率的 NB3 范围模型、旧图片模型（同样的宽高比与分辨率，带目录别名）、文本模型
func openAIImagesModels() []aistudio.Model {
	models := imageOptionsModels()
	ratios, sizes := []string{"1:1", "2:3", "3:2", "9:16", "16:9"}, []string{"1K", "2K", "4K", "512"}
	models[0].ImageEightK = true
	models[0].CapabilityOptions = map[string][]string{"image_aspect_ratios": ratios, "image_output_resolutions": sizes, "aliases": {openAIImagesAlias}}
	models[2].CapabilityOptions = map[string][]string{"image_aspect_ratios": ratios, "image_output_resolutions": sizes, "aliases": {"golden-banana-latest"}}
	return models
}

// TestOpenAIImageV3Config NB3 范围的 size 与 quality：选到 1K 时明确写 1K（含原先只写宽高比的三种尺寸），目录列出 8K 时可以选到 8K，更接近 512 时
// 按 1K 并写说明（目录列不列 512 都一样）；quality 优先于 size，xhigh 为 4K、max 为 8K，没有列出 8K 时按 4K 并写说明；没有列出分辨率时按官方的
// 1K、2K、4K；写错时英文报错
func TestOpenAIImageV3Config(t *testing.T) {
	models := openAIImagesModels()
	full, bare := models[0], models[1]
	without512 := full
	without512.CapabilityOptions = map[string][]string{"image_aspect_ratios": {"1:1", "16:9"}, "image_output_resolutions": {"1K", "2K", "4K"}}
	resolution := func(size, value string) string {
		return "图片 size " + size + " 按最接近的分辨率 " + value + " 发送"
	}
	ratio := func(size, value string) string {
		return "图片 size " + size + " 按最接近的宽高比 " + value + " 发送（不缩放、不裁切）"
	}
	for _, test := range []struct {
		name          string
		model         aistudio.Model
		size, quality string
		want          aistudio.ImageConfig
		notes         []string
	}{
		{"都没写", full, "", "", aistudio.ImageConfig{}, nil},
		{"都为 auto", full, " Auto ", "AUTO", aistudio.ImageConfig{}, nil},
		{"1024x1024", full, "1024x1024", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, nil},
		{"1536x1024", full, "1536x1024", "auto", aistudio.ImageConfig{AspectRatio: "3:2", ImageSize: "1K"}, nil},
		{"1024X1536", full, "1024X1536", "", aistudio.ImageConfig{AspectRatio: "2:3", ImageSize: "1K"}, nil},
		{"1024x1024 没有列出分辨率", bare, "1024x1024", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, nil},
		{"DALL·E 横图", full, "1792x1024", "", aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "1K"}, []string{ratio("1792x1024", "16:9")}},
		{"768x768 更接近 1K", full, "768x768", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, nil},
		{"512x512", full, "512x512", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, []string{aistudio.ImageV3Size512Note}},
		{"256x256 目录没有 512", without512, "256x256", "auto", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, []string{aistudio.ImageV3Size512Note}},
		{"512x512 没有列出分辨率", bare, "512x512", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, []string{aistudio.ImageV3Size512Note}},
		{"640x360", full, "640x360", "", aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "1K"}, []string{aistudio.ImageV3Size512Note}},
		{"2048x2048", full, "2048x2048", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "2K"}, []string{resolution("2048x2048", "2K")}},
		{"4096x4096 没有列出分辨率", bare, "4096x4096", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K"}, []string{resolution("4096x4096", "4K")}},
		{"8192x8192", full, "8192x8192", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "8K"}, []string{resolution("8192x8192", "8K")}},
		{"接近 16:9 的 8K", full, "10880x6000", "", aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "8K"},
			[]string{ratio("10880x6000", "16:9"), resolution("10880x6000", "8K")}},
		{"8192x8192 没有列出 8K", bare, "8192x8192", "", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K"}, []string{resolution("8192x8192", "4K")}},
		{"low", full, "", "low", aistudio.ImageConfig{ImageSize: "1K"}, nil},
		{"standard", full, "", "standard", aistudio.ImageConfig{ImageSize: "1K"}, nil},
		{"medium", full, "", "medium", aistudio.ImageConfig{ImageSize: "2K"}, nil},
		{"hd", full, "1024x1024", "hd", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "2K"}, nil},
		{"high", full, "", "high", aistudio.ImageConfig{ImageSize: "4K"}, nil},
		{"xhigh", full, "1024x1024", " XHigh ", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K"}, nil},
		{"max", full, "", "max", aistudio.ImageConfig{ImageSize: "8K"}, nil},
		{"max 没有列出 8K", bare, "1024x1024", "max", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K"}, []string{imageQualityMaxNote}},
		{"quality 优先于 512", full, "512x512", "medium", aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "2K"}, nil},
	} {
		got, notes, err := openAIImageV3Config(test.size, test.quality, test.model)
		if err != nil || got != test.want || !slices.Equal(notes, test.notes) {
			t.Fatalf("%s：%+v 说明 %q 错误 %v；期望 %+v %q", test.name, got, notes, err, test.want, test.notes)
		}
	}
	for _, test := range []struct{ size, quality, want string }{
		{"big", "", "size must be auto or WIDTHxHEIGHT, for example 1024x1024, 1536x1024 or 1024x1792"},
		{"0x100", "max", "size must be auto or WIDTHxHEIGHT, for example 1024x1024, 1536x1024 or 1024x1792"},
		{"1024x1024", "forbidden", "quality must be auto, low, medium, high, xhigh or max"},
	} {
		if _, _, err := openAIImageV3Config(test.size, test.quality, full); err == nil || err.Error() != test.want {
			t.Fatalf("%q %q：错误 %v，期望 %q", test.size, test.quality, err, test.want)
		}
		expectNoRelayKeywords(t, test.size, test.want)
	}
	// 选档不改动目录里的切片
	if !slices.Equal(full.CapabilityOptions["image_output_resolutions"], []string{"1K", "2K", "4K", "512"}) {
		t.Fatalf("目录的分辨率被改动：%v", full.CapabilityOptions["image_output_resolutions"])
	}
}

// openAIImagesApply 按 /v1/images/generations 的顺序整理一份请求：解析 JSON（fields 为 model、prompt 之后的字段），再写图片设置
func openAIImagesApply(t *testing.T, s *server, model string, fields string) (aistudio.GenerateRequest, *outputImageFormat, error) {
	t.Helper()
	var input openAIImageRequest
	if err := json.Unmarshal([]byte(`{"model":"`+model+`","prompt":"draw"`+fields+`}`), &input); err != nil {
		t.Fatalf("%s：%v", fields, err)
	}
	request := aistudio.GenerateRequest{Model: input.Model}
	format, err := s.applyOpenAIImageOptions(context.Background(), &request, openAIImageFields{
		size: input.Size, quality: input.Quality, background: input.Background, outputFormat: input.OutputFormat, outputCompression: input.OutputCompression,
	})
	return request, format, err
}

// TestOpenAIImageV3Options NB3 范围（正式 ID、目录别名）的 background、output_format 与 output_compression：背景与分层 SVG 任务写进图片设置，
// png、jpeg 与压缩质量交给本机转换，webp、gif、透明背景要 JPEG、8K 不转换、各写一行说明；没写时不建图片设置；写错时英文报错、文案不带客户端的值、
// 请求不变
func TestOpenAIImageV3Options(t *testing.T) {
	s := &server{service: modelListService{models: openAIImagesModels()}}
	convert := func(mime string, compression *int) *outputImageFormat {
		return &outputImageFormat{MIME: mime, Compression: compression, KeepFullQuality: true}
	}
	for _, test := range []struct {
		name, fields string
		image        *aistudio.ImageConfig
		format       *outputImageFormat
		notes        []string
	}{
		{"没写", ``, nil, nil, nil},
		{"都为 null、空串或 auto", `,"size":"auto","quality":"auto","background":null,"output_format":"","output_compression":null`, nil, nil, nil},
		{"枚举零值", `,"background":"BACKGROUND_UNSPECIFIED","output_format":null`, nil, nil, nil},
		{"透明背景", `,"background":"transparent"`, &aistudio.ImageConfig{Background: "transparent"}, nil, nil},
		{"不透明背景与尺寸", `,"background":" Opaque ","size":"1024x1024"`, &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K", Background: "opaque"}, nil, nil},
		{"自动背景", `,"background":"auto"`, &aistudio.ImageConfig{Background: "auto"}, nil, nil},
		{"png", `,"output_format":"png"`, nil, convert("image/png", nil), nil},
		{"透明 PNG", `,"output_format":"PNG","background":"transparent"`, &aistudio.ImageConfig{Background: "transparent"}, convert("image/png", nil), nil},
		{"jpg 与压缩质量", `,"output_format":" jpg ","output_compression":80`, nil, convert("image/jpeg", convertTestQuality(80)), nil},
		{"只写压缩质量", `,"output_compression":85.0`, nil, convert("", convertTestQuality(85)), nil},
		{"svg", `,"output_format":"SVG","quality":"low"`, &aistudio.ImageConfig{ImageSize: "1K", Task: "svg_layering"}, nil, nil},
		{"svg 与背景、压缩质量", `,"output_format":"svg","background":"opaque","output_compression":50`,
			&aistudio.ImageConfig{Background: "opaque", Task: "svg_layering"}, nil, nil},
		{"svg 与 8K", `,"output_format":"svg","quality":"max"`, &aistudio.ImageConfig{ImageSize: "8K", Task: "svg_layering"}, nil, nil},
		{"webp", `,"output_format":"webp","size":"512x512"`, &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}, nil,
			[]string{aistudio.ImageV3Size512Note, imageOutputWebPNote}},
		{"gif", `,"output_format":"gif"`, nil, nil, []string{imageOutputGIFNote}},
		{"透明背景要 JPEG", `,"output_format":"jpeg","background":"transparent"`, &aistudio.ImageConfig{Background: "transparent"}, nil,
			[]string{imageOutputTransparentJPEGNote}},
		{"8K 要 PNG", `,"output_format":"png","quality":"max"`, &aistudio.ImageConfig{ImageSize: "8K"}, nil, []string{imageOutputEightKNote}},
	} {
		for _, model := range []string{imageOptionsNB3, openAIImagesAlias} {
			request, format, err := openAIImagesApply(t, s, model, test.fields)
			if err != nil {
				t.Fatalf("%s（%s）：%v", test.name, model, err)
			}
			if !reflect.DeepEqual(request.Config.ImageConfig, test.image) || !reflect.DeepEqual(format, test.format) || !slices.Equal(request.Notes, test.notes) {
				t.Fatalf("%s（%s）：图片设置 %+v 格式 %+v 说明 %q；期望 %+v %+v %q", test.name, model, request.Config.ImageConfig, format, request.Notes,
					test.image, test.format, test.notes)
			}
			if request.Model != model || request.Tools.Google != nil {
				t.Fatalf("%s：只应改图片设置与说明：%+v", test.name, request)
			}
		}
	}
	const formatError = "output_format must be png, jpeg, webp, gif or svg"
	for _, test := range []struct{ fields, want string }{
		{`,"background":"glass"`, "background must be auto, opaque or transparent"},
		{`,"background":1`, "background must be auto, opaque or transparent"},
		{`,"background":["auto"],"size":"512x512"`, "background must be auto, opaque or transparent"},
		{`,"output_format":"bmp"`, formatError},
		{`,"output_format":"quota"`, formatError},
		{`,"output_compression":101`, "output_compression must be between 0 and 100"},
		{`,"output_format":"svg","output_compression":"80"`, "output_compression must be between 0 and 100"},
		{`,"quality":"ultra"`, "quality must be auto, low, medium, high, xhigh or max"},
		{`,"size":"wide","background":"glass"`, "size must be auto or WIDTHxHEIGHT, for example 1024x1024, 1536x1024 or 1024x1792"},
	} {
		request, format, err := openAIImagesApply(t, s, imageOptionsNB3, test.fields)
		if err == nil || err.Error() != test.want || format != nil || request.Config.ImageConfig != nil || request.Notes != nil {
			t.Fatalf("%s：错误 %v，格式 %v，请求 %+v；期望 %q", test.fields, err, format, request, test.want)
		}
		expectNoRelayKeywords(t, test.fields, err.Error())
	}
}

// TestOpenAIImagesOtherModels 不在 NB3 范围的模型（旧图片模型、它的目录别名、文本模型、目录里没有的名称、NB3 带图片后缀的名称，以及目录取不到时的
// NB3）照旧：background、output_compression 忽略，写了类型不对的值也不报错；1K 与原先三种尺寸不写分辨率；512 照旧；output_format 不是 png 时
// 写不转码的说明；quality 的 xhigh、max 与原先一样 400
func TestOpenAIImagesOtherModels(t *testing.T) {
	models := openAIImagesModels()
	s := &server{service: modelListService{models: models}}
	offline := &server{service: &imageOptionsCatalogService{err: errors.New("目录取不到")}}
	const ignored = `,"background":{"a":1},"output_compression":"x"`
	for _, test := range []struct {
		name  string
		s     *server
		model string
		sizes bool // 目录里有分辨率选项
	}{
		{"旧图片模型", s, imageOptionsOld, true},
		{"旧图片模型的目录别名", s, "golden-banana-latest", false},
		{"文本模型", s, imageOptionsText, false},
		{"目录里没有", s, "unknown-painter", false},
		{"NB3 带图片后缀", s, imageOptionsNB3 + "-4k", false},
		{"目录取不到", offline, imageOptionsNB3, false},
	} {
		small, smallNotes := "", 0
		if test.sizes {
			small, smallNotes = "512", 1
		}
		for _, item := range []struct {
			fields string
			image  *aistudio.ImageConfig
			notes  int
		}{
			{ignored, nil, 0},
			{`,"size":"1024x1024"` + ignored, &aistudio.ImageConfig{AspectRatio: "1:1"}, 0},
			{`,"size":"1024x1024","output_format":"svg"`, &aistudio.ImageConfig{AspectRatio: "1:1"}, 1},
			{`,"size":"512x512"`, &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: small}, smallNotes},
			{`,"quality":"high","output_format":"png"`, &aistudio.ImageConfig{ImageSize: "4K"}, 0},
		} {
			request, format, err := openAIImagesApply(t, test.s, test.model, item.fields)
			if err != nil || format != nil || !reflect.DeepEqual(request.Config.ImageConfig, item.image) || len(request.Notes) != item.notes {
				t.Fatalf("%s%s：图片设置 %+v 格式 %+v 说明 %q 错误 %v", test.name, item.fields, request.Config.ImageConfig, format, request.Notes, err)
			}
		}
		for _, quality := range []string{"xhigh", "max"} {
			if _, _, err := openAIImagesApply(t, test.s, test.model, `,"quality":"`+quality+`"`); err == nil || err.Error() != "quality must be auto, low, medium or high" {
				t.Fatalf("%s：quality %s 应与原先一样报错：%v", test.name, quality, err)
			}
		}
	}
}

// openAIImagesResponse 为 /v1/images/generations 的响应
type openAIImagesResponse struct {
	Data []struct {
		B64JSON       string `json:"b64_json"`
		URL           string `json:"url"`
		RevisedPrompt string `json:"revised_prompt"`
	} `json:"data"`
	OutputFormat *string `json:"output_format"`
}

// openAIImagesPost 经公开入口发一次请求，返回响应、各张图片的 MIME 与字节（b64_json 与 url 须一致）
func openAIImagesPost(t *testing.T, handler http.Handler, model string, fields string) (openAIImagesResponse, []string, [][]byte) {
	t.Helper()
	recorder := postJSON(t, handler, "/v1/images/generations", `{"model":"`+model+`","prompt":"draw"`+fields+`}`, nil)
	var response openAIImagesResponse
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Fatalf("%s%s：%d %s", model, fields, recorder.Code, recorder.Body.String())
	}
	var mimes []string
	var data [][]byte
	for _, item := range response.Data {
		mimeType, encoded, ok := strings.Cut(strings.TrimPrefix(item.URL, "data:"), ";base64,")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if !ok || err != nil || encoded != item.B64JSON {
			t.Fatalf("%s%s：b64_json 与 url 不一致：%v", model, fields, item)
		}
		mimes, data = append(mimes, mimeType), append(data, decoded)
	}
	return response, mimes, data
}

// TestOpenAIImagesOutputHTTP 端到端：NB3 要求 png、jpeg 时返回的图片在本机转成要求的格式，响应的 output_format 为实际格式；压缩质量生效，100 时
// 已经是 JPEG 的原样；不写 output_format 时图片与响应照旧；webp、gif、透明背景要 JPEG、8K 按模型原样返回、output_format 为实际格式；转码失败时按
// 模型原样返回；旧图片模型写同样的字段时不转换
func TestOpenAIImagesOutputHTTP(t *testing.T) {
	pngData, jpegData := convertTestPNG(t, 16), convertTestJPEG(t, 16)
	service := &imageEventsService{}
	service.models = openAIImagesModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	give := func(mimeType string, data []byte) {
		service.events = []aistudio.Event{
			{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: mimeType, Data: data}},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}
	}
	for _, test := range []struct {
		name, model, fields string
		source              string
		want, format        string // format 为响应的 output_format，空串为没有
		same                bool   // 图片字节与模型给的相同
	}{
		{"没写", imageOptionsNB3, ``, "image/jpeg", "image/jpeg", "", true},
		{"JPEG 转 PNG", imageOptionsNB3, `,"output_format":"png"`, "image/jpeg", "image/png", "png", false},
		{"PNG 转 JPEG", imageOptionsNB3, `,"output_format":"jpeg"`, "image/png", "image/jpeg", "jpeg", false},
		{"已经是 PNG", openAIImagesAlias, `,"output_format":"png","output_compression":10`, "image/png", "image/png", "png", true},
		{"已经是 JPEG", imageOptionsNB3, `,"output_format":"jpeg"`, "image/jpeg", "image/jpeg", "jpeg", true},
		{"JPEG 重新压缩", imageOptionsNB3, `,"output_format":"jpeg","output_compression":20`, "image/jpeg", "image/jpeg", "jpeg", false},
		{"JPEG 与压缩质量 100", imageOptionsNB3, `,"output_format":"jpeg","output_compression":100`, "image/jpeg", "image/jpeg", "jpeg", true},
		{"PNG 与压缩质量 100 转 JPEG", imageOptionsNB3, `,"output_format":"jpeg","output_compression":100`, "image/png", "image/jpeg", "jpeg", false},
		{"只写压缩质量 100", imageOptionsNB3, `,"output_compression":100`, "image/jpeg", "image/jpeg", "", true},
		{"只写压缩质量", imageOptionsNB3, `,"output_compression":20`, "image/jpeg", "image/jpeg", "", false},
		{"webp", imageOptionsNB3, `,"output_format":"webp"`, "image/jpeg", "image/jpeg", "jpeg", true},
		{"gif", imageOptionsNB3, `,"output_format":"gif"`, "image/png", "image/png", "png", true},
		{"透明背景要 JPEG", imageOptionsNB3, `,"output_format":"jpeg","background":"transparent"`, "image/png", "image/png", "png", true},
		{"8K 要 PNG", imageOptionsNB3, `,"output_format":"png","size":"8192x8192"`, "image/jpeg", "image/jpeg", "jpeg", true},
		{"旧图片模型", imageOptionsOld, `,"output_format":"jpeg","output_compression":20,"background":"transparent"`, "image/png", "image/png", "png", true},
	} {
		source := pngData
		if test.source == "image/jpeg" {
			source = jpegData
		}
		give(test.source, source)
		response, mimes, data := openAIImagesPost(t, handler, test.model, test.fields)
		if !slices.Equal(mimes, []string{test.want}) || bytes.Equal(data[0], source) != test.same {
			t.Fatalf("%s：图片 %v，与模型给的相同=%v", test.name, mimes, bytes.Equal(data[0], source))
		}
		if decoded, kind, err := image.Decode(bytes.NewReader(data[0])); err != nil || "image/"+kind != test.want || decoded.Bounds().Dx() != 16 {
			t.Fatalf("%s：图片解不回：%v %s", test.name, err, kind)
		}
		if test.format == "" && response.OutputFormat != nil || test.format != "" && (response.OutputFormat == nil || *response.OutputFormat != test.format) {
			t.Fatalf("%s：output_format = %v，期望 %q", test.name, response.OutputFormat, test.format)
		}
	}
	// 转码失败：按模型原样返回，output_format 为实际格式
	broken := pngData[:len(pngData)/2]
	give("image/png", broken)
	response, mimes, data := openAIImagesPost(t, handler, imageOptionsNB3, `,"output_format":"jpeg"`)
	if !slices.Equal(mimes, []string{"image/png"}) || !bytes.Equal(data[0], broken) || response.OutputFormat == nil || *response.OutputFormat != "png" {
		t.Fatalf("转码失败应原样返回：%v %v", mimes, response.OutputFormat)
	}
}

// TestOpenAIImagesSVGHTTP output_format 为 svg：任务按 svg_layering 发送，data 里 SVG 在前、PNG 预览在后（上游先给预览时也一样），output_format 为
// svg；回复里没有 SVG 时返回预览、output_format 为 png，运行日志写一行；一张图都没有时照旧 502、不写这一行；没有要求 svg 时图片的先后不变
func TestOpenAIImagesSVGHTTP(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	pngData, svg := convertTestPNG(t, 8), []byte(`<svg width="8" height="8"></svg>`)
	vector := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/svg+xml; charset=utf-8", Data: svg}}
	preview := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}}
	finish := aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	service := &imageEventsService{}
	service.models = openAIImagesModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	const svgType = "image/svg+xml; charset=utf-8"
	for _, test := range []struct {
		name, fields string
		events       []aistudio.Event
		mimes        []string
		format       string
		missing      bool
	}{
		{"先 SVG 后预览", `,"output_format":"svg"`, []aistudio.Event{vector, preview, finish}, []string{svgType, "image/png"}, "svg", false},
		{"先预览后 SVG", `,"output_format":"svg"`, []aistudio.Event{preview, vector, finish}, []string{svgType, "image/png"}, "svg", false},
		{"只有 SVG", `,"output_format":"svg"`, []aistudio.Event{vector, finish}, []string{svgType}, "svg", false},
		{"没有 SVG", `,"output_format":"svg","output_compression":50`, []aistudio.Event{preview, finish}, []string{"image/png"}, "png", true},
		{"没有要求 svg", `,"output_format":"png"`, []aistudio.Event{preview, vector, finish}, []string{"image/png", svgType}, "png", false},
	} {
		logs.Reset()
		service.events = test.events
		response, mimes, data := openAIImagesPost(t, handler, imageOptionsNB3, test.fields)
		if !slices.Equal(mimes, test.mimes) || response.OutputFormat == nil || *response.OutputFormat != test.format {
			t.Fatalf("%s：图片 %v，output_format %v", test.name, mimes, response.OutputFormat)
		}
		if test.format == "svg" && !bytes.Equal(data[0], svg) || test.missing && !bytes.Equal(data[0], pngData) {
			t.Fatalf("%s：图片内容与模型给的不同", test.name)
		}
		if strings.Contains(logs.String(), imageSVGMissingNote) != test.missing {
			t.Fatalf("%s：运行日志 %s", test.name, logs.String())
		}
		if image := service.last.Config.ImageConfig; strings.Contains(test.fields, "svg") != (image != nil && image.Task == "svg_layering") {
			t.Fatalf("%s：图片设置 %+v", test.name, image)
		}
	}
	// 一张图都没有：502，不写“没有 SVG”
	logs.Reset()
	service.events = []aistudio.Event{{Kind: aistudio.EventText, Text: "no"}, finish}
	recorder := postJSON(t, handler, "/v1/images/generations", `{"model":"`+imageOptionsNB3+`","prompt":"draw","output_format":"svg"}`, nil)
	if recorder.Code != http.StatusBadGateway || strings.Contains(logs.String(), imageSVGMissingNote) {
		t.Fatalf("没有图片：%d %s", recorder.Code, logs.String())
	}
}

// TestReportImageSVGMissing 没有 SVG 的一行写进运行日志（WARN，带请求 ID）与排查记录，不写请求日志的错误列（那会按失败记）；没有请求日志元数据与
// 排查记录时不出错
func TestReportImageSVGMissing(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, metadata, trace := convertTestContext()
	reportImageSVGMissing(ctx)
	var line struct {
		Level     string `json:"level"`
		Msg       string `json:"msg"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil || line.Level != "WARN" || line.Msg != imageSVGMissingNote || line.RequestID != "req_convert" {
		t.Fatalf("运行日志 %s %v", logs.String(), err)
	}
	if metadata.err != "" {
		t.Fatalf("不应写请求日志的错误：%q", metadata.err)
	}
	if notes := convertTestTraceNotes(t, trace); !slices.Equal(notes, []string{imageSVGMissingNote}) {
		t.Fatalf("排查记录 %q", notes)
	}
	reportImageSVGMissing(context.Background())
}

// TestOpenAIImagesErrorHTTP NB3 的字段写错时返回 OpenAI 格式的 400、不发给生成服务；解析请求体的错误（output_format 不是字符串）照旧
func TestOpenAIImagesErrorHTTP(t *testing.T) {
	service := &imageEventsService{}
	service.models = openAIImagesModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	for _, fields := range []string{`"background":"glass"`, `"output_format":"bmp"`, `"output_compression":-1`, `"quality":"ultra"`, `"size":"x"`, `"output_format":1`} {
		recorder := postJSON(t, handler, "/v1/images/generations", `{"model":"`+imageOptionsNB3+`","prompt":"draw",`+fields+`}`, nil)
		var response struct {
			Error struct{ Message, Type string } `json:"error"`
		}
		if json.Unmarshal(recorder.Body.Bytes(), &response) != nil || recorder.Code != http.StatusBadRequest || response.Error.Type != "invalid_request_error" ||
			response.Error.Message == "" || service.last != nil {
			t.Fatalf("%s：%d %s", fields, recorder.Code, recorder.Body.String())
		}
	}
}

// TestOpenAIImagesNotesDocumented docs/logging.md 登记了 NB3 图片请求新写的几行说明；说明不含 new-api 的自动禁用关键词
func TestOpenAIImagesNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{aistudio.ImageV3Size512Note, imageQualityMaxNote, imageOutputGIFNote, imageSVGMissingNote} {
		if !strings.Contains(string(data), "`"+note+"`") {
			t.Errorf("docs/logging.md 没有 %q", note)
		}
		expectNoRelayKeywords(t, note, note)
	}
}

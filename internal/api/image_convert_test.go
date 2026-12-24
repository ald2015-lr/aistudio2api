package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 本机图片格式转换（image_convert.go）：PNG 与 JPEG 互转、SVG 与同格式原样、像素上限、转码失败写进请求日志与排查记录、同时最多转换 2 张

// convertTestPicture 返回内存生成的 size×size 图片：渐变色，左上角一个像素半透明（alpha 为 128）
func convertTestPicture(size int) *image.NRGBA {
	picture := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			picture.Set(x, y, color.NRGBA{R: uint8(x * 255 / size), G: uint8(y * 255 / size), B: 96, A: 255})
		}
	}
	picture.Set(0, 0, color.NRGBA{R: 0, G: 0, B: 0, A: 128})
	return picture
}

// convertTestPNG 与 convertTestJPEG 返回 convertTestPicture 编码后的字节（JPEG 没有透明通道，质量 90）
func convertTestPNG(t testing.TB, size int) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, convertTestPicture(size)); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func convertTestJPEG(t testing.TB, size int) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, convertTestPicture(size), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// convertTestRun 把 events 依次送进 convertImageEvents，返回转发出来的全部事件
func convertTestRun(ctx context.Context, format *outputImageFormat, events ...aistudio.Event) []aistudio.Event {
	source := make(chan aistudio.Event, len(events))
	for _, event := range events {
		source <- event
	}
	close(source)
	var out []aistudio.Event
	for event := range convertImageEvents(ctx, source, format) {
		out = append(out, event)
	}
	return out
}

// convertTestContext 返回带请求日志元数据与排查记录的上下文（与请求日志中间件、排查路由相同的挂法）
func convertTestContext() (context.Context, *accessLogMetadata, *aistudio.Trace) {
	metadata := &accessLogMetadata{requestID: "req_convert"}
	trace := aistudio.NewTrace()
	ctx := aistudio.ContextWithTrace(context.WithValue(context.Background(), accessLogContextKey{}, metadata), trace)
	return ctx, metadata, trace
}

// convertTestTraceNotes 结束排查记录，返回其中的说明（去掉时刻前缀）
func convertTestTraceNotes(t *testing.T, trace *aistudio.Trace) []string {
	t.Helper()
	raw, err := trace.Finish()
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Notes []string `json:"notes"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	notes := make([]string, 0, len(data.Notes))
	for _, note := range data.Notes {
		_, text, _ := strings.Cut(note, " ")
		notes = append(notes, text)
	}
	return notes
}

func convertTestQuality(value int) *int { return &value }

// TestConvertImageEventsFormats 转换的各种情形：PNG 转 JPEG（半透明像素先画到白底）、JPEG 转 PNG，都能解回且尺寸不变；JPEG 的压缩质量生效
// （质量 1 小于默认质量，0 按 1）；只给压缩质量时只重新压缩 JPEG、PNG 原样；已是目标格式且（目标为 PNG 或没给压缩质量）时字节与 Media 都不变；
// SVG、视频、只有地址的图片、文字与思考原样；转换后事件的其他字段（思考签名等）不变，上游给的 Media 不被改动；没有写请求日志的错误
func TestConvertImageEventsFormats(t *testing.T) {
	pngData, jpegData := convertTestPNG(t, 16), convertTestJPEG(t, 16)
	svg := []byte(`<svg width="4" height="4"></svg>`)
	jpegType, pngType := "image/jpeg", "image/png"
	for _, test := range []struct {
		name   string
		format outputImageFormat
		media  aistudio.Media
		want   string // 转换后的 MIME；空为原样（Media 与原来是同一份）
	}{
		{"PNG 转 JPEG", outputImageFormat{MIME: jpegType}, aistudio.Media{MIME: pngType, Data: pngData, Width: 16, Height: 16}, jpegType},
		{"PNG 转 JPEG 带质量", outputImageFormat{MIME: jpegType, Compression: convertTestQuality(85)}, aistudio.Media{MIME: pngType, Data: pngData}, jpegType},
		{"JPEG 转 PNG", outputImageFormat{MIME: pngType}, aistudio.Media{MIME: jpegType, Data: jpegData}, pngType},
		{"JPEG 转 PNG（MIME 带参数与大写）", outputImageFormat{MIME: pngType}, aistudio.Media{MIME: "Image/JPEG; q=1", Data: jpegData}, pngType},
		{"JPEG 按质量重新压缩", outputImageFormat{MIME: jpegType, Compression: convertTestQuality(10)}, aistudio.Media{MIME: jpegType, Data: jpegData}, jpegType},
		{"JPEG 按质量 100 重新压缩（Gemini、Chat）", outputImageFormat{MIME: jpegType, Compression: convertTestQuality(100)}, aistudio.Media{MIME: jpegType, Data: jpegData}, jpegType},
		{"质量 100 时保留原图（OpenAI Images）", outputImageFormat{MIME: jpegType, Compression: convertTestQuality(100), KeepFullQuality: true}, aistudio.Media{MIME: jpegType, Data: jpegData}, ""},
		{"只给质量：JPEG 重新压缩", outputImageFormat{Compression: convertTestQuality(10)}, aistudio.Media{MIME: jpegType, Data: jpegData}, jpegType},
		{"只给质量：PNG 原样", outputImageFormat{Compression: convertTestQuality(10)}, aistudio.Media{MIME: pngType, Data: pngData}, ""},
		{"已是 JPEG、没给质量", outputImageFormat{MIME: jpegType}, aistudio.Media{MIME: jpegType, Data: jpegData}, ""},
		{"已是 PNG、给了质量", outputImageFormat{MIME: pngType, Compression: convertTestQuality(10)}, aistudio.Media{MIME: pngType, Data: pngData}, ""},
		{"SVG 原样", outputImageFormat{MIME: jpegType}, aistudio.Media{MIME: "image/svg+xml", Data: svg}, ""},
		{"SVG（带参数）原样", outputImageFormat{MIME: pngType}, aistudio.Media{MIME: "IMAGE/SVG+XML;charset=utf-8", Data: svg}, ""},
		{"视频原样", outputImageFormat{MIME: jpegType}, aistudio.Media{MIME: "video/mp4", Data: pngData}, ""},
		{"只有地址原样", outputImageFormat{MIME: jpegType}, aistudio.Media{MIME: pngType, URL: "https://example.com/a.png"}, ""},
	} {
		ctx, metadata, _ := convertTestContext()
		media := test.media
		original := append([]byte(nil), media.Data...)
		events := convertTestRun(ctx, &test.format,
			aistudio.Event{Kind: aistudio.EventText, Text: "这是图片"},
			aistudio.Event{Kind: aistudio.EventMedia, Media: &media, ThoughtSignature: "sig"},
			aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})
		if len(events) != 3 || events[0].Text != "这是图片" || events[2].FinishReason != "stop" || events[1].ThoughtSignature != "sig" {
			t.Fatalf("%s：事件 %+v", test.name, events)
		}
		got := events[1].Media
		if !bytes.Equal(media.Data, original) || media.MIME != test.media.MIME {
			t.Fatalf("%s：上游给的 Media 被改动", test.name)
		}
		if metadata.err != "" {
			t.Fatalf("%s：不应写请求日志的错误：%s", test.name, metadata.err)
		}
		if test.want == "" {
			if got != &media {
				t.Fatalf("%s：应原样转发同一份 Media：%+v", test.name, got)
			}
			continue
		}
		if got == &media || got.MIME != test.want || bytes.Equal(got.Data, original) || got.Width != media.Width || got.Height != media.Height {
			t.Fatalf("%s：转换结果 MIME=%s 字节相同=%v", test.name, got.MIME, bytes.Equal(got.Data, original))
		}
		decoded, kind, err := image.Decode(bytes.NewReader(got.Data))
		if err != nil || "image/"+kind != test.want || decoded.Bounds().Dx() != 16 || decoded.Bounds().Dy() != 16 {
			t.Fatalf("%s：转换结果解不回：%v %s %v", test.name, err, kind, decoded)
		}
		if test.want == jpegType && test.media.MIME == pngType {
			// 半透明像素画到白底：约为 (127,127,127)（黑色 alpha 128 叠在白底上；JPEG 有损，周围像素的颜色会渗进来），不会是直接编码时的近黑色
			r, g, b, _ := decoded.At(0, 0).RGBA()
			if r>>8 < 96 || g>>8 < 96 || b>>8 < 96 {
				t.Fatalf("%s：半透明像素应先画到白底：%d %d %d", test.name, r>>8, g>>8, b>>8)
			}
		}
	}

	// 调色板 PNG（解出 Paletted，不是 NRGBA）带全透明的颜色：同样先画到白底，透明处为白色，不透明处颜色不变
	palette := image.NewPaletted(image.Rect(0, 0, 16, 16), color.Palette{color.NRGBA{A: 0}, color.NRGBA{R: 200, G: 30, B: 30, A: 255}})
	for y := range 16 {
		for x := 8; x < 16; x++ {
			palette.SetColorIndex(x, y, 1)
		}
	}
	var paletteData bytes.Buffer
	if err := png.Encode(&paletteData, palette); err != nil {
		t.Fatal(err)
	}
	events := convertTestRun(context.Background(), &outputImageFormat{MIME: jpegType},
		aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: pngType, Data: paletteData.Bytes()}})
	decoded, err := jpeg.Decode(bytes.NewReader(events[0].Media.Data))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := decoded.At(2, 2).RGBA(); r>>8 < 230 || g>>8 < 230 || b>>8 < 230 {
		t.Fatalf("调色板 PNG 的透明处应为白色：%d %d %d", r>>8, g>>8, b>>8)
	}
	if r, g, _, _ := decoded.At(13, 8).RGBA(); r>>8 < 160 || g>>8 > 80 {
		t.Fatalf("调色板 PNG 的不透明处颜色应不变：%d %d", r>>8, g>>8)
	}

	// 压缩质量生效：同一张 PNG，质量 1 小于默认质量；0 按 1；没给时按 jpeg.DefaultQuality
	big := convertTestPNG(t, 64)
	encode := func(compression *int) []byte {
		t.Helper()
		events := convertTestRun(context.Background(), &outputImageFormat{MIME: jpegType, Compression: compression},
			aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: pngType, Data: big}})
		return events[0].Media.Data
	}
	low, zero, standard, fallback := encode(convertTestQuality(1)), encode(convertTestQuality(0)), encode(convertTestQuality(jpeg.DefaultQuality)), encode(nil)
	if len(low) >= len(standard) || !bytes.Equal(low, zero) || !bytes.Equal(standard, fallback) {
		t.Fatalf("压缩质量：1=%d 0=%d 默认=%d 没给=%d", len(low), len(zero), len(standard), len(fallback))
	}

	// 转 PNG 用标准库编码器的最快压缩级别（4K 图默认级别要多花数秒，一直占着整个进程仅有的 2 个转换名额）：与按 png.BestSpeed 编码的字节相同，
	// 与默认级别不同（核对这条测试分得出两种级别）
	bigJPEG := convertTestJPEG(t, 64)
	decodedJPEG, err := jpeg.Decode(bytes.NewReader(bigJPEG))
	if err != nil {
		t.Fatal(err)
	}
	var fastest, defaultLevel bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&fastest, rgbaImage(decodedJPEG)); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&defaultLevel, rgbaImage(decodedJPEG)); err != nil {
		t.Fatal(err)
	}
	events = convertTestRun(context.Background(), &outputImageFormat{MIME: pngType}, aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: jpegType, Data: bigJPEG}})
	if !bytes.Equal(events[0].Media.Data, fastest.Bytes()) || bytes.Equal(fastest.Bytes(), defaultLevel.Bytes()) {
		t.Fatalf("转 PNG 应用最快压缩级别：%d 字节，最快级别 %d 字节，默认级别 %d 字节", len(events[0].Media.Data), fastest.Len(), defaultLevel.Len())
	}
}

// convertTestMetadata 为 convertTestTagged 写进图片的几种元数据的内容，按写入的顺序
var convertTestMetadata = []string{"c2pa-content-credentials", "exif-camera", "icc-display-p3", "xmp-creator"}

// convertTestTagged 给 PNG 或 JPEG 加上文件里的元数据：C2PA 内容凭证（JPEG 的 APP11 段、PNG 的 caBX 块）、EXIF（APP1、eXIf）、色彩配置（APP2、iCCP）与
// XMP（APP1、iTXt）。写在图像数据之前，画面不变
func convertTestTagged(t testing.TB, mimeType string, data []byte) []byte {
	t.Helper()
	var tags bytes.Buffer
	if mimeType == "image/jpeg" {
		for index, header := range []string{"\xebJP\x00\x01\x00\x00\x00\x01", "\xe1Exif\x00\x00", "\xe2ICC_PROFILE\x00\x01\x01", "\xe1http://ns.adobe.com/xap/1.0/\x00"} {
			payload := header[1:] + convertTestMetadata[index]
			tags.Write([]byte{0xff, header[0]})
			tags.Write(binary.BigEndian.AppendUint16(nil, uint16(len(payload)+2)))
			tags.WriteString(payload)
		}
		return slices.Concat(data[:2], tags.Bytes(), data[2:]) // SOI 之后
	}
	for index, header := range []string{"caBX", "eXIf", "iCCPicc\x00\x00", "iTXtXML:com.adobe.xmp\x00\x00\x00\x00\x00"} {
		chunk := []byte(header + convertTestMetadata[index])
		tags.Write(binary.BigEndian.AppendUint32(nil, uint32(len(chunk)-4)))
		tags.Write(chunk)
		tags.Write(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(chunk)))
	}
	const header = 8 + 4 + 4 + 13 + 4 // 文件头与 IHDR 块
	return slices.Concat(data[:header], tags.Bytes(), data[header:])
}

// TestConvertImageEventsMetadata 钉住两份 README 与 docs/protocol.md 的“格式、分辨率与超时”写的元数据规则：本机转换（换格式，或按压缩质量重新压缩 JPEG）后
// 图片文件里的 C2PA 内容凭证、EXIF、色彩配置与 XMP 都没有了；没写输出格式、已是要求的格式又没写压缩质量时一个字节都不改，元数据都在
func TestConvertImageEventsMetadata(t *testing.T) {
	jpegType, pngType := "image/jpeg", "image/png"
	sources := map[string][]byte{
		jpegType: convertTestTagged(t, jpegType, convertTestJPEG(t, 16)),
		pngType:  convertTestTagged(t, pngType, convertTestPNG(t, 16)),
	}
	for _, test := range []struct {
		name    string
		format  *outputImageFormat
		source  string
		dropped bool
	}{
		{"JPEG 转 PNG", &outputImageFormat{MIME: pngType}, jpegType, true},
		{"PNG 转 JPEG", &outputImageFormat{MIME: jpegType}, pngType, true},
		{"JPEG 按质量重新压缩", &outputImageFormat{MIME: jpegType, Compression: convertTestQuality(90)}, jpegType, true},
		{"没写输出格式：JPEG", nil, jpegType, false},
		{"没写输出格式：PNG", nil, pngType, false},
		{"已是 JPEG", &outputImageFormat{MIME: jpegType}, jpegType, false},
		{"已是 PNG", &outputImageFormat{MIME: pngType}, pngType, false},
	} {
		source := sources[test.source]
		ctx, metadata, _ := convertTestContext()
		out := convertTestRun(ctx, test.format, aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: test.source, Data: source}})
		if len(out) != 1 || metadata.err != "" {
			t.Fatalf("%s：事件 %+v，错误列 %q", test.name, out, metadata.err)
		}
		got := out[0].Media.Data
		if bytes.Equal(got, source) == test.dropped {
			t.Errorf("%s：图片字节与原来相同=%v", test.name, !test.dropped)
		}
		for _, tag := range convertTestMetadata {
			if !bytes.Contains(source, []byte(tag)) || bytes.Contains(got, []byte(tag)) == test.dropped {
				t.Errorf("%s：元数据 %s 应去掉=%v", test.name, tag, test.dropped)
			}
		}
		if _, _, err := image.Decode(bytes.NewReader(got)); err != nil {
			t.Errorf("%s：解不回图片：%v", test.name, err)
		}
	}
}

// TestOpaqueImage 编 JPEG 前画到白底：带透明通道的 NRGBA 就地混合（黑色 alpha 128 为 127，完全透明为白色，不透明的不变），结果完全不透明；
// 全不透明的 NRGBA 同样按共用像素的 RGBA 交给 JPEG 编码器（快速路径，编码结果与按 NRGBA 编码相同）；调色板等其他类型画到新的白底上；其他类型
// 已经完全不透明的原样返回
func TestOpaqueImage(t *testing.T) {
	picture := image.NewNRGBA(image.Rect(0, 0, 3, 1))
	picture.SetNRGBA(0, 0, color.NRGBA{A: 128})
	picture.SetNRGBA(1, 0, color.NRGBA{R: 10, G: 20, B: 30, A: 0})
	picture.SetNRGBA(2, 0, color.NRGBA{R: 10, G: 20, B: 30, A: 255})
	flattened := opaqueImage(picture)
	if opaque, ok := flattened.(interface{ Opaque() bool }); !ok || !opaque.Opaque() {
		t.Fatalf("画到白底后应完全不透明：%T", flattened)
	}
	for x, want := range []color.RGBA{{127, 127, 127, 255}, {255, 255, 255, 255}, {10, 20, 30, 255}} {
		if got := color.RGBAModel.Convert(flattened.At(x, 0)).(color.RGBA); got != want {
			t.Fatalf("像素 %d = %v，期望 %v", x, got, want)
		}
	}
	palette := image.NewPaletted(image.Rect(0, 0, 2, 1), color.Palette{color.NRGBA{A: 0}, color.NRGBA{R: 200, A: 255}})
	palette.SetColorIndex(1, 0, 1)
	flattened = opaqueImage(palette)
	if opaque, ok := flattened.(interface{ Opaque() bool }); !ok || !opaque.Opaque() ||
		color.RGBAModel.Convert(flattened.At(0, 0)) != (color.RGBA{255, 255, 255, 255}) || color.RGBAModel.Convert(flattened.At(1, 0)) != (color.RGBA{200, 0, 0, 255}) {
		t.Fatalf("调色板画到白底：%v %v", flattened.At(0, 0), flattened.At(1, 0))
	}
	solid := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for index := range solid.Pix {
		solid.Pix[index] = 0xff
	}
	if opaqueImage(solid) != image.Image(solid) {
		t.Fatal("完全不透明的图片应原样返回")
	}

	// 带透明通道而全不透明的 NRGBA（常见的 PNG 色彩类型 6）：像素不变，按共用像素的 RGBA 返回
	opaqueNRGBA := convertTestPicture(16)
	opaqueNRGBA.SetNRGBA(0, 0, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	if !opaqueNRGBA.Opaque() {
		t.Fatal("测试图片应完全不透明")
	}
	var direct bytes.Buffer
	if err := jpeg.Encode(&direct, opaqueNRGBA, nil); err != nil {
		t.Fatal(err)
	}
	pixels := append([]byte(nil), opaqueNRGBA.Pix...)
	view, ok := opaqueImage(opaqueNRGBA).(*image.RGBA)
	if !ok || &view.Pix[0] != &opaqueNRGBA.Pix[0] || view.Rect != opaqueNRGBA.Rect || !bytes.Equal(opaqueNRGBA.Pix, pixels) {
		t.Fatalf("全不透明的 NRGBA 应按共用像素的 RGBA 返回、像素不变：%T", opaqueImage(opaqueNRGBA))
	}
	var fast bytes.Buffer
	if err := jpeg.Encode(&fast, view, nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fast.Bytes(), direct.Bytes()) {
		t.Fatal("按 RGBA 编码的 JPEG 应与按 NRGBA 编码的相同")
	}
}

// TestConvertImageEventsNilFormat 没要求格式时原样返回同一个 channel（不起过滤 goroutine，事件与字节都不变）
func TestConvertImageEventsNilFormat(t *testing.T) {
	source := make(chan aistudio.Event, 1)
	if got := convertImageEvents(context.Background(), source, nil); got != (<-chan aistudio.Event)(source) {
		t.Fatal("format 为 nil 时应返回同一个 channel")
	}
}

// TestConvertedImagesRestore 转换时按顺序记下各张图片原来的内容（没有转换的也记，SVG 不算），换回时对号入座、不改传入的切片；没有要求格式时不记
func TestConvertedImagesRestore(t *testing.T) {
	media := func(mimeType string, data []byte) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: mimeType, Data: data}, ThoughtSignature: mimeType}
	}
	pngData, jpegData := convertTestPNG(t, 4), convertTestJPEG(t, 4)
	source := []aistudio.Event{
		{Kind: aistudio.EventText, Text: "a"}, media("image/svg+xml", []byte("<svg/>")), media("image/png", pngData), media("image/jpeg", jpegData),
		media("image/png", []byte("坏的")),
	}
	run := func(format *outputImageFormat, images *convertedImages) []aistudio.Event {
		events := make(chan aistudio.Event, len(source))
		for _, event := range source {
			events <- event
		}
		close(events)
		var got []aistudio.Event
		for event := range convertImageEventsKeeping(context.Background(), events, format, images) {
			got = append(got, event)
		}
		return got
	}
	images := &convertedImages{}
	converted := run(&outputImageFormat{MIME: "image/png"}, images)
	if converted[3].Media.MIME != "image/png" || len(images.originals) != 3 {
		t.Fatalf("转换后 %+v，记下 %d 张", converted[3].Media, len(images.originals))
	}
	before := slices.Clone(converted)
	if restored := images.restore(converted); !reflect.DeepEqual(restored, source) || !reflect.DeepEqual(converted, before) {
		t.Fatalf("换回后 %+v；传入的切片 %+v", restored, converted)
	}
	images = &convertedImages{}
	if plain := run(nil, images); len(images.originals) != 0 || &images.restore(plain)[0] != &plain[0] || &(*convertedImages)(nil).restore(plain)[0] != &plain[0] {
		t.Fatalf("没有转换时不应记下图片：%d", len(images.originals))
	}
}

// TestConvertImageEventsPixelLimit 宽×高超过像素上限的图片原样返回，请求日志的 error 写“像素上限”一句、排查记录写同一句；已有错误时不覆盖；
// 正好等于上限的照常转换
func TestConvertImageEventsPixelLimit(t *testing.T) {
	saved := imageConvertMaxPixels
	t.Cleanup(func() { imageConvertMaxPixels = saved })
	imageConvertMaxPixels = 16*16 - 1
	pngData := convertTestPNG(t, 16)
	const message = "图片超过本机转换像素上限，本次按模型原样返回"

	ctx, metadata, trace := convertTestContext()
	media := &aistudio.Media{MIME: "image/png", Data: pngData}
	events := convertTestRun(ctx, &outputImageFormat{MIME: "image/jpeg"}, aistudio.Event{Kind: aistudio.EventMedia, Media: media})
	if len(events) != 1 || events[0].Media != media {
		t.Fatalf("超过像素上限应原样返回：%+v", events)
	}
	if metadata.err != message {
		t.Fatalf("请求日志的错误 = %q，期望 %q", metadata.err, message)
	}
	if notes := convertTestTraceNotes(t, trace); len(notes) != 1 || notes[0] != message {
		t.Fatalf("排查记录 = %q", notes)
	}

	// 已有错误（运行时写入的完整错误链）时不覆盖
	ctx, metadata, _ = convertTestContext()
	metadata.err = "原有错误"
	convertTestRun(ctx, &outputImageFormat{MIME: "image/jpeg"}, aistudio.Event{Kind: aistudio.EventMedia, Media: media})
	if metadata.err != "原有错误" {
		t.Fatalf("已有错误时不应覆盖：%q", metadata.err)
	}

	imageConvertMaxPixels = 16 * 16
	ctx, metadata, _ = convertTestContext()
	events = convertTestRun(ctx, &outputImageFormat{MIME: "image/jpeg"}, aistudio.Event{Kind: aistudio.EventMedia, Media: media})
	if events[0].Media.MIME != "image/jpeg" || metadata.err != "" {
		t.Fatalf("正好等于上限应照常转换：%s %q", events[0].Media.MIME, metadata.err)
	}
}

// TestConvertImageEventsFailure 解码失败（读不出尺寸的乱码、尺寸读得出但内容截断的 PNG、标准库解不了的 webp）时原样返回，请求日志的 error 写
// “图片转码失败，本次按模型原样返回: <原因>”，排查记录写同一句；之后的事件照常转发。占过名额才失败（截断的 PNG）或转码 panic 时名额都还回去
// （整个进程只有 2 个，漏掉就会让之后所有转换卡在等名额上）；panic 转成错误事件结束本请求，不让进程退出
func TestConvertImageEventsFailure(t *testing.T) {
	savedSlots, savedTranscode := imageConvertSlots, imageTranscode
	t.Cleanup(func() { imageConvertSlots, imageTranscode = savedSlots, savedTranscode })
	imageConvertSlots = make(chan struct{}, imageConvertConcurrency)
	slotsReleased := func(name string) {
		t.Helper()
		if held := len(imageConvertSlots); held != 0 {
			t.Fatalf("%s：转换名额没有还回去，仍占 %d 个", name, held)
		}
	}
	pngData := convertTestPNG(t, 16)
	// 只有文件头的 webp：标准库解不了（本服务不引入 webp 解码）
	webp := []byte("RIFF\x1a\x00\x00\x00WEBPVP8 \x0e\x00\x00\x00\x30\x01\x00\x9d\x01\x2a\x04\x00\x04\x00")
	for _, test := range []struct {
		name  string
		media aistudio.Media
	}{
		{"乱码", aistudio.Media{MIME: "image/png", Data: []byte("not an image")}},
		{"截断的 PNG", aistudio.Media{MIME: "image/png", Data: pngData[:len(pngData)/2]}},
		{"webp", aistudio.Media{MIME: "image/webp", Data: webp}},
	} {
		ctx, metadata, trace := convertTestContext()
		media := test.media
		events := convertTestRun(ctx, &outputImageFormat{MIME: "image/jpeg"},
			aistudio.Event{Kind: aistudio.EventMedia, Media: &media},
			aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}},
			aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})
		if len(events) != 3 || events[0].Media != &media || events[1].Media.MIME != "image/jpeg" || events[2].FinishReason != "stop" {
			t.Fatalf("%s：转码失败的一张应原样返回，之后照常：%+v", test.name, events)
		}
		const prefix = "图片转码失败，本次按模型原样返回: "
		if !strings.HasPrefix(metadata.err, prefix) || len(metadata.err) == len(prefix) {
			t.Fatalf("%s：请求日志的错误 = %q", test.name, metadata.err)
		}
		if notes := convertTestTraceNotes(t, trace); len(notes) != 1 || notes[0] != metadata.err {
			t.Fatalf("%s：排查记录 = %q，期望 %q", test.name, notes, metadata.err)
		}
		slotsReleased(test.name)
	}
	// 没有请求日志元数据与排查记录时（例如内部调用）同样原样返回、不出错
	media := aistudio.Media{MIME: "image/png", Data: []byte("not an image")}
	if events := convertTestRun(context.Background(), &outputImageFormat{MIME: "image/jpeg"}, aistudio.Event{Kind: aistudio.EventMedia, Media: &media}); events[0].Media != &media {
		t.Fatal("没有请求日志时应原样返回")
	}

	// 连续多于名额数的截断 PNG（每张都占过名额才解码失败）：每张之后名额都还回去，之后的转换照常
	truncated := aistudio.Media{MIME: "image/png", Data: pngData[:len(pngData)/2]}
	for index := range imageConvertConcurrency + 1 {
		events := convertTestRun(context.Background(), &outputImageFormat{MIME: "image/jpeg"}, aistudio.Event{Kind: aistudio.EventMedia, Media: &truncated})
		if len(events) != 1 || events[0].Media != &truncated {
			t.Fatalf("第 %d 张截断的 PNG 应原样返回：%+v", index+1, events)
		}
		slotsReleased(fmt.Sprintf("第 %d 张截断的 PNG", index+1))
	}

	// 转码 panic：转发出的唯一事件为错误事件（之后的事件不再转发），channel 照常关闭，名额还回去
	imageTranscode = func([]byte, string, *int) ([]byte, error) { panic("转码 panic") }
	events := convertTestRun(context.Background(), &outputImageFormat{MIME: "image/jpeg"},
		aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}},
		aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})
	if len(events) != 1 || events[0].Kind != aistudio.EventError || events[0].Err == nil {
		t.Fatalf("转码 panic 应转成一个错误事件：%+v", events)
	}
	slotsReleased("转码 panic")
}

// TestConvertImageEventsConcurrency 整个进程同时最多转换 2 张：三个请求各有一张要转换的图片，前两张在转换中（挂住）时第三张等名额；放行一张后
// 第三张才开始。等名额时客户端断开（ctx 取消）：这一张原样返回，不写请求日志
func TestConvertImageEventsConcurrency(t *testing.T) {
	savedSlots, savedTranscode := imageConvertSlots, imageTranscode
	t.Cleanup(func() { imageConvertSlots, imageTranscode = savedSlots, savedTranscode })
	pngData := convertTestPNG(t, 4)
	synctest.Test(t, func(t *testing.T) {
		imageConvertSlots = make(chan struct{}, imageConvertConcurrency)
		entered := make(chan struct{}, 8)
		release := make(chan struct{})
		imageTranscode = func(data []byte, target string, compression *int) ([]byte, error) {
			entered <- struct{}{}
			<-release
			return transcodeImage(data, target, compression)
		}
		results := make(chan aistudio.Event, 3)
		for range 3 {
			go func() {
				events := convertTestRun(context.Background(), &outputImageFormat{MIME: "image/jpeg"},
					aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}})
				results <- events[0]
			}()
		}
		synctest.Wait()
		if len(entered) != imageConvertConcurrency || imageConvertConcurrency != 2 {
			t.Fatalf("同时在转换的应为 2 张，实际 %d 张（上限常量 %d）", len(entered), imageConvertConcurrency)
		}
		release <- struct{}{}
		synctest.Wait()
		if len(entered) != 3 || len(results) != 1 {
			t.Fatalf("放行一张后第三张应开始：进入 %d 张，完成 %d 张", len(entered), len(results))
		}
		close(release)
		for range 3 {
			if event := <-results; event.Media.MIME != "image/jpeg" {
				t.Fatalf("应转换成 JPEG：%s", event.Media.MIME)
			}
		}

		// 名额占满时客户端断开：原样放行，不写请求日志与排查记录
		imageConvertSlots <- struct{}{}
		imageConvertSlots <- struct{}{}
		ctx, metadata, trace := convertTestContext()
		ctx, cancel := context.WithCancel(ctx)
		media := &aistudio.Media{MIME: "image/png", Data: pngData}
		done := make(chan aistudio.Event, 1)
		go func() {
			done <- convertImageEvent(ctx, aistudio.Event{Kind: aistudio.EventMedia, Media: media}, outputImageFormat{MIME: "image/jpeg"})
		}()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("名额占满时应等待")
		}
		cancel()
		if event := <-done; event.Media != media {
			t.Fatalf("ctx 取消后应原样放行：%+v", event.Media)
		}
		if metadata.err != "" {
			t.Fatalf("客户端断开时不应写请求日志：%q", metadata.err)
		}
		if notes := convertTestTraceNotes(t, trace); len(notes) != 0 {
			t.Fatalf("客户端断开时不应写排查记录：%q", notes)
		}
		// 整条流：取消之后照常结束（channel 关闭），不挂住
		ctx, cancel = context.WithCancel(context.Background())
		cancel()
		for range convertTestRun(ctx, &outputImageFormat{MIME: "image/jpeg"}, aistudio.Event{Kind: aistudio.EventMedia, Media: media}) {
		}
		<-imageConvertSlots
		<-imageConvertSlots
	})
}

// convertTestSlotContext 模拟“开始转换时客户端还在、抢到转换名额的同时断开”（名额空闲与 ctx 取消同时就绪时 select 随机选一路）：持有名额时
// Err 为已取消。Done 不关闭，只用来核对抢到名额之后的那次检查
type convertTestSlotContext struct{ context.Context }

func (convertTestSlotContext) Err() error {
	if len(imageConvertSlots) > 0 {
		return context.Canceled
	}
	return nil
}

// TestConvertImageEventsCancelled 客户端已断开（ctx 取消）而名额空闲时不再转换：不解码、不占名额、不写请求日志与排查记录，图片原样；抢到名额时
// 已断开的还回名额、不转换；整条流取消后不再转换、不再转发（读完上游后关闭）。名额空闲与 ctx 取消同时就绪时 select 随机选一路，所以各重复多次
func TestConvertImageEventsCancelled(t *testing.T) {
	savedSlots, savedTranscode := imageConvertSlots, imageTranscode
	t.Cleanup(func() { imageConvertSlots, imageTranscode = savedSlots, savedTranscode })
	imageConvertSlots = make(chan struct{}, imageConvertConcurrency)
	calls := 0
	imageTranscode = func(data []byte, target string, compression *int) ([]byte, error) {
		calls++
		return transcodeImage(data, target, compression)
	}
	pngData := convertTestPNG(t, 4)
	format := outputImageFormat{MIME: "image/jpeg"}

	ctx, metadata, trace := convertTestContext()
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	// 读不出尺寸的乱码：已断开时不再读尺寸，也就不写“转码失败”
	for _, data := range [][]byte{pngData, []byte("not an image")} {
		for range 64 {
			media := &aistudio.Media{MIME: "image/png", Data: data}
			if event := convertImageEvent(ctx, aistudio.Event{Kind: aistudio.EventMedia, Media: media}, format); event.Media != media {
				t.Fatalf("已断开时应原样返回：%s", event.Media.MIME)
			}
		}
	}
	if calls != 0 || len(imageConvertSlots) != 0 {
		t.Fatalf("已断开时不应转换：转换 %d 次，占用名额 %d 个", calls, len(imageConvertSlots))
	}
	if metadata.err != "" {
		t.Fatalf("已断开时不应写请求日志：%q", metadata.err)
	}
	if notes := convertTestTraceNotes(t, trace); len(notes) != 0 {
		t.Fatalf("已断开时不应写排查记录：%q", notes)
	}

	// 抢到名额时已断开：还回名额，不转换
	media := &aistudio.Media{MIME: "image/png", Data: pngData}
	if event := convertImageEvent(convertTestSlotContext{context.Background()}, aistudio.Event{Kind: aistudio.EventMedia, Media: media}, format); event.Media != media {
		t.Fatalf("抢到名额时已断开应原样返回：%s", event.Media.MIME)
	}
	if calls != 0 || len(imageConvertSlots) != 0 {
		t.Fatalf("抢到名额时已断开不应转换：转换 %d 次，占用名额 %d 个", calls, len(imageConvertSlots))
	}

	// 整条流：取消后不转换、不转发，channel 照常关闭
	for range 32 {
		events := convertTestRun(ctx, &format,
			aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}},
			aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}},
			aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})
		if len(events) != 0 {
			t.Fatalf("取消后不应再转发事件：转发了 %d 个，第一个为 %s", len(events), events[0].Kind)
		}
	}
	if calls != 0 {
		t.Fatalf("取消后不应再转换：转换 %d 次", calls)
	}
}

// imageEventsService 为每次生成都返回同一组事件的生成服务（events 里的 Media 每次复制一份），记下最后一次请求
type imageEventsService struct {
	modelListService
	events []aistudio.Event
	last   *aistudio.GenerateRequest
}

func (service *imageEventsService) Generate(_ context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	copied := request
	service.last = &copied
	events := make(chan aistudio.Event, len(service.events))
	for _, event := range service.events {
		if event.Media != nil {
			media := *event.Media
			event.Media = &media
		}
		events <- event
	}
	close(events)
	return events, nil
}

// convertTestResponseImages 取出响应（Gemini 的 inlineData 或 Chat 的 Markdown data URI，非流式或流式）里的图片，按出现顺序返回 MIME 与解出的字节
var convertTestResponseImage = regexp.MustCompile(`"inlineData":\{"data":"([A-Za-z0-9+/=]+)","mimeType":"([^"]+)"\}|\]\(data:([^;]+);base64,([A-Za-z0-9+/=]+)\)`)

func convertTestResponseImages(t *testing.T, body string) ([]string, [][]byte) {
	t.Helper()
	var mimes []string
	var data [][]byte
	for _, match := range convertTestResponseImage.FindAllStringSubmatch(body, -1) {
		mimeType, encoded := match[2], match[1]
		if match[3] != "" {
			mimeType, encoded = match[3], match[4]
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("响应里的图片不是 Base64：%v", err)
		}
		mimes = append(mimes, mimeType)
		data = append(data, decoded)
	}
	return mimes, data
}

// TestImageOutputFormatHTTP 端到端（生成服务给一张 PNG 与 SVG）：NB3 经 Gemini generateContent、streamGenerateContent、Chat 非流式与流式要求 JPEG 时，
// 响应里的 PNG 换成能解回的 JPEG（Gemini 的 inlineData.mimeType、Chat 的 data URI 类型随之改变），SVG 原样；不写输出格式时图片字节与生成服务给的
// 相同；旧图片模型写同样的要求时不转换（与不写时的响应字节相同）
func TestImageOutputFormatHTTP(t *testing.T) {
	pngData := convertTestPNG(t, 8)
	svg := []byte(`<svg width="8" height="8"></svg>`)
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "这是图片"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/svg+xml", Data: svg}},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	type entry struct{ name, path, body string }
	requests := func(model, gemini, chat string) []entry {
		geminiBody := `{"contents":[{"role":"user","parts":[{"text":"draw"}]}]` + gemini + `}`
		chatBody := func(stream bool) string {
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"draw"}]` + chat
			if stream {
				body += `,"stream":true`
			}
			return body + `}`
		}
		return []entry{
			{"Gemini 非流式", "/v1beta/models/" + model + ":generateContent", geminiBody},
			{"Gemini 流式", "/v1beta/models/" + model + ":streamGenerateContent?alt=sse", geminiBody},
			{"Chat 非流式", "/v1/chat/completions", chatBody(false)},
			{"Chat 流式", "/v1/chat/completions", chatBody(true)},
		}
	}
	// NB3 要求 JPEG：PNG 换成 JPEG，SVG 原样
	for _, request := range requests(imageOptionsNB3, `,"generationConfig":{"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":80}}`,
		`,"image_config":{"output_format":"jpg","output_compression":80}`) {
		recorder := postJSON(t, handler, request.path, request.body, nil)
		mimes, data := convertTestResponseImages(t, recorder.Body.String())
		if recorder.Code != http.StatusOK || !slices.Equal(mimes, []string{"image/svg+xml", "image/jpeg"}) || !bytes.Equal(data[0], svg) {
			t.Fatalf("%s：%d 图片 %v：%s", request.name, recorder.Code, mimes, recorder.Body.String())
		}
		if decoded, kind, err := image.Decode(bytes.NewReader(data[1])); err != nil || kind != "jpeg" || decoded.Bounds().Dx() != 8 {
			t.Fatalf("%s：转换后的图片解不回：%v %s", request.name, err, kind)
		}
		if service.last.Config.ImageConfig != nil && !strings.HasPrefix(request.name, "Gemini") {
			t.Fatalf("%s：只写输出格式时不应建图片设置：%+v", request.name, service.last.Config.ImageConfig)
		}
	}
	// NB3 不写输出格式、旧图片模型写了输出格式：图片字节与生成服务给的相同
	for _, test := range []struct{ model, gemini, chat string }{
		{imageOptionsNB3, "", ""},
		{imageOptionsNB3, `,"generationConfig":{"imageConfig":{"aspectRatio":"16:9"}}`, `,"image_config":{"aspect_ratio":"16:9"}`},
		{imageOptionsOld, `,"generationConfig":{"imageConfig":{"outputMimeType":"image/jpeg"}}`, `,"image_config":{"output_format":"jpeg"}`},
	} {
		for _, request := range requests(test.model, test.gemini, test.chat) {
			recorder := postJSON(t, handler, request.path, request.body, nil)
			mimes, data := convertTestResponseImages(t, recorder.Body.String())
			if recorder.Code != http.StatusOK || !slices.Equal(mimes, []string{"image/svg+xml", "image/png"}) || !bytes.Equal(data[1], pngData) {
				t.Fatalf("%s %s：应按模型原样返回：%d %v", test.model, request.name, recorder.Code, mimes)
			}
		}
	}
}

// TestImageOutputFormatHeartbeatAtCommit 要求了输出格式的流式请求（NB3，Gemini 与 Chat）：首个事件（一张要转换的图片）在等待内就到了、响应头随即提交，
// 但它要等转换（这里两个转换名额都被占着）才交出；提交响应头时仍要立刻写一块心跳（与隐藏思维链时相同），不能等一个心跳间隔。没要求格式时首个帧
// 就是这张图片，没有多余的心跳块。在 synctest 气泡里按假时钟走（见 TestHiddenReasoningHeartbeatAtCommit）
func TestImageOutputFormatHeartbeatAtCommit(t *testing.T) {
	withHeartbeatInterval(t, 3*time.Second)
	savedSlots := imageConvertSlots
	t.Cleanup(func() { imageConvertSlots = savedSlots })
	pngData := convertTestPNG(t, 4)
	for _, test := range []struct {
		name, path, body string
		// blocks 为提交响应头时要立刻读到的 data 块数；check 核对最后一块
		blocks int
		check  func(data string) bool
		// converted 为放行后图片应是 JPEG
		converted bool
	}{
		{
			name: "Gemini 要求 JPEG", path: "/v1beta/models/" + imageOptionsNB3 + ":streamGenerateContent?alt=sse",
			body:   `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{"imageConfig":{"outputMimeType":"image/jpeg"}}}`,
			blocks: 1, converted: true,
			check: func(data string) bool {
				var chunk map[string]any
				return json.Unmarshal([]byte(data), &chunk) == nil && geminiHeartbeatChunk(chunk)
			},
		},
		{
			name: "Gemini 不要求格式", path: "/v1beta/models/" + imageOptionsNB3 + ":streamGenerateContent?alt=sse",
			body: `{"contents":[{"role":"user","parts":[{"text":"draw"}]}]}`, blocks: 1,
			check: func(data string) bool { return strings.Contains(data, `"mimeType":"image/png"`) },
		},
		{
			name: "OpenAI Chat 要求 JPEG", path: "/v1/chat/completions",
			body:   `{"model":"` + imageOptionsNB3 + `","stream":true,"messages":[{"role":"user","content":"draw"}],"image_config":{"output_format":"jpeg"}}`,
			blocks: 2, converted: true,
			check: func(data string) bool {
				return strings.Contains(data, `"delta":{}`) && !strings.Contains(data, `"finish_reason":"`)
			},
		},
		{
			name: "OpenAI Chat 不要求格式", path: "/v1/chat/completions",
			body:   `{"model":"` + imageOptionsNB3 + `","stream":true,"messages":[{"role":"user","content":"draw"}]}`,
			blocks: 2,
			check:  func(data string) bool { return strings.Contains(data, "data:image/png;base64,") },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// 两个转换名额都占着：首个事件（图片）要等名额才能转换
				imageConvertSlots = make(chan struct{}, imageConvertConcurrency)
				imageConvertSlots <- struct{}{}
				imageConvertSlots <- struct{}{}
				release := make(chan struct{})
				service := &headStartService{
					modelListService: modelListService{models: imageOptionsModels()}, release: release,
					head: []aistudio.Event{{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}}},
					rest: []aistudio.Event{{Kind: aistudio.EventText, Text: "答案"}, {Kind: aistudio.EventFinish, FinishReason: "stop"}},
				}
				server, client := newPipeServer(t, NewHandler(service, Config{APIKey: "sk-test"}))
				sentAt := time.Now()
				response, cancel, err := startStreamVia(t, client, server, test.path, test.body)
				if err != nil {
					t.Fatal(err)
				}
				defer cancel()
				defer response.Body.Close()
				reader := bufio.NewReader(response.Body)
				var last string
				for blocks := 0; blocks < test.blocks; {
					line, err := reader.ReadString('\n')
					if err != nil {
						t.Fatal(err)
					}
					if data, ok := strings.CutPrefix(line, "data: "); ok {
						blocks++
						last = strings.TrimSpace(data)
					}
				}
				if elapsed := time.Since(sentAt); elapsed != 0 {
					t.Fatalf("用时 %s 才读到提交响应头时的块，期望立刻读到（心跳间隔 3s）", elapsed)
				}
				if !test.check(last) {
					t.Fatalf("提交响应头时的块不对: %s", last)
				}
				<-imageConvertSlots
				<-imageConvertSlots
				close(release)
				rest, _ := io.ReadAll(reader)
				if !strings.Contains(string(rest), "答案") {
					t.Fatalf("放行后应收到正文: %q", rest)
				}
				if converted := strings.Contains(string(rest), "image/jpeg"); converted != test.converted {
					t.Fatalf("图片转换为 JPEG = %v，期望 %v: %q", converted, test.converted, rest)
				}
			})
		})
	}
}

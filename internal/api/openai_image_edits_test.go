package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 图片编辑（/v1/images/edits，openai_image_edits.go）：遮罩转换、没写尺寸时按输入图片的大小定分辨率、两种请求体的解析、发给生成服务的内容与响应

// editTestMask* 为 4×3 的真实 PNG 遮罩（Pillow 编码），同一套透明度，见 editTestMaskWhite；RGBA 为彩色带透明通道，LA 为灰度带透明通道，
// RGB 没有透明通道
const (
	editTestMaskRGBA = "iVBORw0KGgoAAAANSUhEUgAAAAQAAAADCAYAAAC09K7GAAAAKklEQVR4nDXHQQ0AIAwAsY5MB0omDnmoAh7AJX1cTLbOlxSE20iqvVmIA340BCXCjNFJAAAAAElFTkSuQmCC"
	editTestMaskLA   = "iVBORw0KGgoAAAANSUhEUgAAAAQAAAADCAQAAAAe/WZNAAAAHklEQVR4nAXBAREAMAgEIN5byrWxuAr5CxQi+imMHCq2AuXL5mZIAAAAAElFTkSuQmCC"
	editTestMaskRGB  = "iVBORw0KGgoAAAANSUhEUgAAAAQAAAADCAIAAAA7ljmRAAAAGElEQVR4nGM8wcDAIAdFLAwMNgwwgMIBADE8AaTGsSLxAAAAAElFTkSuQmCC"
)

// editTestMaskWhite 为 editTestMask* 换成黑白之后每个像素是不是白色：原图的 alpha 依次为 255 255 255 255、255 0 0 128、1 0 254 255，只有 0 要改
var editTestMaskWhite = []bool{false, false, false, false, false, true, true, false, false, true, false, false}

// editTestWebP* 为 37×21 的真实 WebP（Pillow 编码）：有损、无损、带透明通道（VP8X）
const (
	editTestWebPLossy    = "UklGRkgAAABXRUJQVlA4IDwAAABQAwCdASolABUAPtFmrVEoJaQipWgBABoJZwDKpoAANa6r6AD+Ex/jebzWtb//FodaHWhtjoTKuJ+uAAA="
	editTestWebPLossless = "UklGRh4AAABXRUJQVlA4TBEAAAAvJAAFAAdQ5CrUo/+BiOh/AAA="
	editTestWebPExtended = "UklGRmwAAABXRUJQVlA4WAoAAAAQAAAAJAAAFAAAQUxQSAoAAAABB1CyiAhERP8DVlA4IDwAAABQAwCdASolABUAPtFmrVEoJaQipWgBABoJZwDKpoAANa6r6AD+Ex/jebzWtb//FodaHWhtjoTKuJ+uAAA="
)

func editTestDecode(t testing.TB, encoded string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// editTestSizedPNG 返回文件头写着 width×height 的 PNG（像素数据仍是小图的，只读文件头时有效），不用真的编码大图
func editTestSizedPNG(t testing.TB, width, height int) []byte {
	t.Helper()
	data := editTestDecode(t, editTestMaskRGB)
	binary.BigEndian.PutUint32(data[16:], uint32(width))
	binary.BigEndian.PutUint32(data[20:], uint32(height))
	binary.BigEndian.PutUint32(data[29:], crc32.ChecksumIEEE(data[12:29]))
	return data
}

// editTestHoleMask 返回 width×height 的遮罩：左半边完全透明（要改），右半边不透明
func editTestHoleMask(t testing.TB, width, height int) []byte {
	t.Helper()
	picture := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := width / 2; x < width; x++ {
			picture.SetNRGBA(x, y, color.NRGBA{R: 9, G: 9, B: 9, A: 255})
		}
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// editTestGray 解出黑白遮罩的每个像素是不是白色；不是灰度 PNG、有别的灰度时失败
func editTestGray(t testing.TB, data []byte) ([]bool, image.Point) {
	t.Helper()
	decoded, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	gray, ok := decoded.(*image.Gray)
	if !ok {
		t.Fatalf("应为灰度 PNG，实际 %T", decoded)
	}
	size := gray.Bounds().Size()
	white := make([]bool, 0, size.X*size.Y)
	for y := range size.Y {
		for x := range size.X {
			value := gray.GrayAt(x, y).Y
			if value != 0 && value != 255 {
				t.Fatalf("(%d,%d) 灰度 %d，只应有黑与白", x, y, value)
			}
			white = append(white, value == 255)
		}
	}
	return white, size
}

// TestEditMaskPNG 遮罩换成同样大小的黑白灰度 PNG：完全透明的像素为白（要改），半透明与不透明的为黑（保留），各种带透明度的 PNG（彩色、灰度、调色板、
// 16 位）相同；没有完全透明的像素（没有透明通道、全都不透明）、JPEG、解不开的内容返回同一个英文错误
func TestEditMaskPNG(t *testing.T) {
	encode := func(picture image.Image) []byte {
		var buffer bytes.Buffer
		if err := png.Encode(&buffer, picture); err != nil {
			t.Fatal(err)
		}
		return buffer.Bytes()
	}
	alphas := []uint8{255, 255, 255, 255, 255, 0, 0, 128, 1, 0, 254, 255}
	deep := image.NewNRGBA64(image.Rect(0, 0, 4, 3))
	palette := color.Palette{color.NRGBA{A: 255}, color.NRGBA{R: 9, A: 128}, color.NRGBA{G: 9}}
	paletted := image.NewPaletted(image.Rect(0, 0, 4, 3), palette)
	for i, alpha := range alphas {
		deep.SetNRGBA64(i%4, i/4, color.NRGBA64{R: 0x1234, A: uint16(alpha) << 8})
		index := uint8(0)
		if alpha == 0 {
			index = 2
		} else if alpha < 255 {
			index = 1
		}
		paletted.SetColorIndex(i%4, i/4, index)
	}
	for name, data := range map[string][]byte{
		"彩色带透明通道": editTestDecode(t, editTestMaskRGBA), "灰度带透明通道": editTestDecode(t, editTestMaskLA),
		"16 位": encode(deep), "调色板": encode(paletted),
	} {
		converted, size, err := editMaskPNG(context.Background(), data)
		if err != nil || size != image.Pt(4, 3) {
			t.Fatalf("%s：%v %v", name, size, err)
		}
		if white, got := editTestGray(t, converted); got != size || !slices.Equal(white, editTestMaskWhite) {
			t.Fatalf("%s：%v %v\n期望 %v", name, got, white, editTestMaskWhite)
		}
	}
	for name, data := range map[string][]byte{
		"没有透明通道": editTestDecode(t, editTestMaskRGB), "JPEG": convertTestJPEG(t, 4), "WebP": editTestDecode(t, editTestWebPExtended),
		"全都不透明": encode(image.NewGray(image.Rect(0, 0, 4, 3))), "不是图片": []byte("mask"), "没有内容": nil,
		"像素数据残缺": editTestDecode(t, editTestMaskRGBA)[:60],
	} {
		if _, _, err := editMaskPNG(context.Background(), data); err != errOpenAIImageMask {
			t.Fatalf("%s：错误 %v", name, err)
		}
	}
	if len(imageConvertSlots) != 0 {
		t.Fatalf("转换名额没有还回：%d", len(imageConvertSlots))
	}
}

// TestEditMaskPNGLimits 超过像素上限的遮罩只读文件头就报错；转换名额占满时等待，客户端断开后返回取消；拿到名额后照常转换并还回
func TestEditMaskPNGLimits(t *testing.T) {
	if _, _, err := editMaskPNG(context.Background(), editTestSizedPNG(t, 5000, 4001)); err != errOpenAIImageMaskLarge {
		t.Fatalf("超过上限：%v", err)
	}
	previousSlots, previousPixels := imageConvertSlots, imageConvertMaxPixels
	t.Cleanup(func() { imageConvertSlots, imageConvertMaxPixels = previousSlots, previousPixels })
	imageConvertSlots, imageConvertMaxPixels = make(chan struct{}, 1), 12
	imageConvertSlots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := editMaskPNG(ctx, editTestDecode(t, editTestMaskRGBA)); !errors.Is(err, context.Canceled) {
		t.Fatalf("名额占满又已断开：%v", err)
	}
	<-imageConvertSlots
	if _, _, err := editMaskPNG(context.Background(), editTestDecode(t, editTestMaskRGBA)); err != nil || len(imageConvertSlots) != 0 {
		t.Fatalf("恰好到上限应照常转换：%v，占用 %d", err, len(imageConvertSlots))
	}
}

// editTestEXIF 返回方向为 orientation 的 EXIF（TIFF 内容）：第一个目录里先有一项别的，再是方向
func editTestEXIF(order binary.AppendByteOrder, orientation uint16) []byte {
	data := []byte("II*\x00")
	if order == binary.AppendByteOrder(binary.BigEndian) {
		data = []byte("MM\x00*")
	}
	data = order.AppendUint16(order.AppendUint32(data, 8), 2)
	for _, entry := range [][2]uint16{{0x010f, 7}, {0x0112, orientation}} {
		data = order.AppendUint32(order.AppendUint16(order.AppendUint16(data, entry[0]), 3), 1)
		data = append(order.AppendUint16(data, entry[1]), 0, 0)
	}
	return order.AppendUint32(data, 0)
}

// editTestJPEG 返回 width×height 的 JPEG，exif 不为 nil 时写在 APP0 与注释之后
func editTestJPEG(t testing.TB, width, height int, exif []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	data := buffer.Bytes()
	if exif == nil {
		return data
	}
	segment := func(marker byte, content []byte) []byte {
		return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(2+len(content))), content...)
	}
	return slices.Concat(data[:2], segment(0xfe, []byte("note")), segment(0xe1, []byte("http://ns.example.com/xap/1.0/")), []byte{0xff},
		segment(0xe1, append([]byte("Exif\x00\x00"), exif...)), data[2:])
}

// editTestWebP 返回画布为 width×height、带 EXIF 块的 WebP（只有文件头，没有图像）
func editTestWebP(width, height int, exif []byte) []byte {
	canvas := binary.LittleEndian.AppendUint32(nil, uint32(width-1))[:3]
	canvas = append(canvas, binary.LittleEndian.AppendUint32(nil, uint32(height-1))[:3]...)
	data := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x08\x00\x00\x00"), canvas...)
	// 奇数长度的块后面补一个字节
	data = append(data, "ICCP\x03\x00\x00\x00abc\x00EXIF"...)
	return append(binary.LittleEndian.AppendUint32(data, uint32(len(exif))), exif...)
}

// editTestPNGWithEXIF 返回文件头写着 width×height、末尾带 eXIf 块的 PNG
func editTestPNGWithEXIF(t testing.TB, width, height int, exif []byte) []byte {
	t.Helper()
	data := editTestSizedPNG(t, width, height)
	chunk := append(binary.BigEndian.AppendUint32(nil, uint32(len(exif))), "eXIf"...)
	chunk = append(append(chunk, exif...), 0, 0, 0, 0)
	return slices.Concat(data[:len(data)-12], chunk, data[len(data)-12:])
}

// TestSidewaysImage 按 EXIF 方向要转 90° 的图片：JPEG、WebP 与 PNG，大小端两种；方向 1 到 4、没有 EXIF 与残缺的 EXIF 不算
func TestSidewaysImage(t *testing.T) {
	little, big := binary.AppendByteOrder(binary.LittleEndian), binary.AppendByteOrder(binary.BigEndian)
	for orientation := range uint16(10) {
		want := orientation >= 5 && orientation <= 8
		for name, data := range map[string][]byte{
			"JPEG": editTestJPEG(t, 30, 20, editTestEXIF(little, orientation)), "JPEG 大端": editTestJPEG(t, 30, 20, editTestEXIF(big, orientation)),
			"WebP": editTestWebP(30, 20, editTestEXIF(little, orientation)), "WebP 带 Exif 头": editTestWebP(30, 20, append([]byte("Exif\x00\x00"), editTestEXIF(big, orientation)...)),
			"PNG": editTestPNGWithEXIF(t, 30, 20, editTestEXIF(big, orientation)),
		} {
			blob := openAIImageBlob(data)
			if size, ok := inlineImageSize(aistudio.Part{InlineData: blob}); !ok || size != image.Pt(30, 20) {
				t.Fatalf("前提：%s 的宽高 %v %v", name, size, ok)
			}
			if got := sidewaysImage(blob); got != want {
				t.Errorf("%s 方向 %d：%v，期望 %v", name, orientation, got, want)
			}
		}
	}
	turned := editTestEXIF(little, 6)
	for name, data := range map[string][]byte{
		"JPEG": editTestJPEG(t, 30, 20, turned), "WebP": editTestWebP(30, 20, turned), "PNG": editTestPNGWithEXIF(t, 30, 20, turned),
	} {
		// 截到任何一处都不出错；完整的 EXIF 之前截断时读不出
		for length := range len(data) {
			got := sidewaysImage(&aistudio.Blob{Data: data[:length]})
			if got && length < bytes.Index(data, turned)+len(turned)-4 {
				t.Errorf("%s 截到 %d 字节：不应读出方向", name, length)
			}
		}
	}
	for name, exif := range map[string][]byte{
		"字节序不对": append([]byte("XX"), turned[2:]...), "目录在外面": append(append([]byte{}, turned[:4]...), 0xff, 0xff, 0xff, 0xff), "没有这一项": editTestEXIF(little, 6)[:22], "空": {},
	} {
		if orientation := exifOrientation(exif); orientation != 0 {
			t.Errorf("%s：方向 %d", name, orientation)
		}
	}
	for name, data := range map[string][]byte{"没有 EXIF 的 JPEG": editTestJPEG(t, 30, 20, nil), "没有 EXIF 的 WebP": editTestDecode(t, editTestWebPExtended), "空": nil} {
		if sidewaysImage(&aistudio.Blob{Data: data}) {
			t.Errorf("%s：不应算要转 90°", name)
		}
	}
}

// TestInlineImageSize 只读文件头读出 PNG、JPEG 与三种 WebP 的宽高；残缺的 WebP、HEIC、地址与文件 ID 读不出
func TestInlineImageSize(t *testing.T) {
	inline := func(data []byte) aistudio.Part { return aistudio.Part{InlineData: openAIImageBlob(data)} }
	for name, test := range map[string]struct {
		data []byte
		want image.Point
	}{
		"PNG": {editTestSizedPNG(t, 1200, 896), image.Pt(1200, 896)}, "JPEG": {convertTestJPEG(t, 16), image.Pt(16, 16)},
		"WebP 有损": {editTestDecode(t, editTestWebPLossy), image.Pt(37, 21)}, "WebP 无损": {editTestDecode(t, editTestWebPLossless), image.Pt(37, 21)},
		"WebP 带透明通道": {editTestDecode(t, editTestWebPExtended), image.Pt(37, 21)},
	} {
		if size, ok := inlineImageSize(inline(test.data)); !ok || size != test.want {
			t.Fatalf("%s：%v %v", name, size, ok)
		}
	}
	lossy, lossless := editTestDecode(t, editTestWebPLossy), editTestDecode(t, editTestWebPLossless)
	lossy[23], lossless[20] = 0, 0
	heic := append([]byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"), make([]byte, 64)...)
	for name, part := range map[string]aistudio.Part{
		"有损帧头不对": inline(lossy), "无损签名不对": inline(lossless), "WebP 残缺": inline(editTestDecode(t, editTestWebPLossy)[:29]),
		"未知的块": inline([]byte("RIFF\x00\x00\x00\x00WEBPJUNK" + strings.Repeat("\x00", 20))), "HEIC": inline(heic),
		"地址": {ExternalMedia: &aistudio.ExternalMedia{MIME: "image/png", URL: "https://example.com/a.png"}}, "文件 ID": {File: &aistudio.FileRef{ID: "file-1"}},
	} {
		if part == (aistudio.Part{}) || part.InlineData == nil && part.File == nil && part.ExternalMedia == nil {
			t.Fatalf("%s：没有认成图片", name)
		}
		if size, ok := inlineImageSize(part); ok {
			t.Fatalf("%s：不应读出宽高 %v", name, size)
		}
	}
	if part := inline(heic); part.InlineData.MIME != "image/heic" {
		t.Fatalf("HEIC 的 MIME %q", part.InlineData.MIME)
	}
}

// editTestForm 按先后写出 multipart 请求体的各个 part
type editTestField struct {
	name, filename string
	data           []byte
}

func editTestText(name, value string) editTestField {
	return editTestField{name: name, data: []byte(value)}
}

func editTestForm(t testing.TB, fields ...editTestField) (body []byte, contentType string) {
	t.Helper()
	var buffer bytes.Buffer
	writer := multipart.NewWriter(&buffer)
	for _, field := range fields {
		header := textproto.MIMEHeader{}
		disposition := fmt.Sprintf(`form-data; name="%s"`, field.name)
		if field.filename != "" {
			disposition += fmt.Sprintf(`; filename="%s"`, field.filename)
			// 与 new-api 相同：按扩展名写 MIME，默认 image/png，可能与内容不符
			header.Set("Content-Type", "image/png")
		}
		header.Set("Content-Disposition", disposition)
		part, err := writer.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(field.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes(), writer.FormDataContentType()
}

func editTestRequest(body []byte, contentType string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", contentType)
	return request
}

// editTestDescribe 把 part 写成便于比较的文字：内联为 inline:类型:内容哈希，文件为 file:ID，外部地址为 url:类型:地址，文字为 text:内容
func editTestDescribe(parts []aistudio.Part) []string {
	var described []string
	for _, part := range parts {
		switch {
		case part.ImageReferenceType != "":
			described = append(described, "没有去掉的角色:"+part.ImageReferenceType)
		case part.InlineData != nil:
			described = append(described, "inline:"+part.InlineData.MIME+":"+referenceInlineHash(part.InlineData.Data))
		case part.File != nil:
			described = append(described, "file:"+part.File.ID)
		case part.ExternalMedia != nil:
			described = append(described, "url:"+part.ExternalMedia.MIME+":"+part.ExternalMedia.URL)
		default:
			described = append(described, "text:"+part.Text)
		}
	}
	return described
}

// TestParseOpenAIImageEditForm multipart：image、image[]、image[0] 与 images 按出现的顺序都算图片，MIME 按内容写（扩展名标错的改正），GIF 转成 PNG；
// 没有文件名的 part 可以是地址、data URL 或文件 ID；空的表单项忽略；数字字段按 JSON 的类型换好；不认识的字段忽略；markup 记下；JSON 写同样的内容
// 得到同样的结果
func TestParseOpenAIImageEditForm(t *testing.T) {
	pngData, jpegData, mask := convertTestPNG(t, 8), convertTestJPEG(t, 8), editTestDecode(t, editTestMaskRGBA)
	webp := editTestDecode(t, editTestWebPLossy)
	inline := func(mimeType string, data []byte) string {
		return "inline:" + mimeType + ":" + referenceInlineHash(data)
	}
	dataURL := func(mimeType string, data []byte) string {
		return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
	}
	body, contentType := editTestForm(t,
		editTestText("model", "golden"), editTestField{"image[]", "a.png", pngData}, editTestText("n", " 1 "), editTestText("user", "u"),
		editTestField{"image[]", "b.png", jpegData}, editTestField{"image", "c", webp}, editTestText("image[7]", "https://example.com/d.jpg"),
		editTestText("images[]", " file-1 "), editTestText("image", ""), editTestText("size", "1024x1024"), editTestText("quality", "high"),
		editTestText("background", "transparent"), editTestText("output_format", "jpeg"), editTestText("output_compression", "80"),
		editTestText("images", dataURL("image/jpeg", pngData)), editTestField{"mask", "mask.png", mask}, editTestText("prompt", " 改成蓝天 "),
		editTestText("response_format", "b64_json"), editTestText("svg[model]", "x"), editTestField{"markup", "m.png", pngData})
	form, err := parseOpenAIImageEdit(editTestRequest(body, contentType))
	if err != nil {
		t.Fatal(err)
	}
	wantImages := []string{inline("image/png", pngData), inline("image/jpeg", jpegData), inline("image/webp", webp), "url:image/jpeg:https://example.com/d.jpg",
		"file:file-1", inline("image/png", pngData)}
	want := openAIImageRequest{Model: "golden", Prompt: " 改成蓝天 ", N: 1, Size: "1024x1024", Quality: "high", ResponseFormat: "b64_json", OutputFormat: "jpeg",
		Background: json.RawMessage(`"transparent"`), OutputCompression: json.RawMessage("80")}
	if got := editTestDescribe(form.images); !slices.Equal(got, wantImages) {
		t.Fatalf("图片 %q\n期望 %q", got, wantImages)
	}
	if !slices.Equal(editTestDescribe(form.mask), []string{inline("image/png", mask)}) || !form.markup || !reflect.DeepEqual(form.request, want) {
		t.Fatalf("遮罩 %q，markup %v，其余 %+v", editTestDescribe(form.mask), form.markup, form.request)
	}

	encoded, err := json.Marshal(map[string]any{
		"model": "golden", "prompt": " 改成蓝天 ", "n": 1, "size": "1024x1024", "quality": "high", "background": "transparent", "output_format": "jpeg",
		"output_compression": 80, "response_format": "b64_json", "markup": map[string]any{"file_id": "file-2"}, "image": "",
		"images": []any{
			map[string]any{"image_url": dataURL("image/png", pngData)}, map[string]any{"image_url": map[string]any{"url": dataURL("image/png", jpegData)}},
			dataURL("image/webp", webp), map[string]any{"type": "image_url", "url": "https://example.com/d.jpg"}, map[string]any{"file_id": "file-1"},
			dataURL("", pngData), nil,
		},
		"mask": map[string]any{"image_url": dataURL("image/png", mask)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 与生成一样不检查 Content-Type
	for _, contentType := range []string{"application/json", ""} {
		parsed, err := parseOpenAIImageEdit(editTestRequest(encoded, contentType))
		if err != nil || !reflect.DeepEqual(parsed, form) {
			t.Fatalf("JSON（%q）与 multipart 应相同：%v\n%+v\n%+v", contentType, err, parsed.request, form.request)
		}
	}

	// 单个 image、数组形式的 mask、markup 为空
	single, err := parseOpenAIImageEdit(editTestRequest([]byte(`{"image":{"file_id":"file-1"},"mask":[{"file_id":"file-2"}],"markup":null}`), "application/json"))
	if err != nil || !slices.Equal(editTestDescribe(single.images), []string{"file:file-1"}) || !slices.Equal(editTestDescribe(single.mask), []string{"file:file-2"}) || single.markup {
		t.Fatalf("单个：%+v %v", single, err)
	}
	// 没选文件的表单项（没有文件名、没有内容）与空的 n 按没写
	body, contentType = editTestForm(t, editTestText("image", "\r\n"), editTestText("mask", ""), editTestText("markup", ""), editTestText("n", ""))
	if empty, err := parseOpenAIImageEdit(editTestRequest(body, contentType)); err != nil || !reflect.DeepEqual(empty, openAIImageEdit{}) {
		t.Fatalf("空表单：%+v %v", empty, err)
	}
	// GIF 取首帧转成 PNG
	picture := editTestDecode(t, "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7")
	body, contentType = editTestForm(t, editTestField{"image", "a.gif", picture})
	if parsed, err := parseOpenAIImageEdit(editTestRequest(body, contentType)); err != nil || len(parsed.images) != 1 ||
		parsed.images[0].InlineData.MIME != "image/png" || !bytes.HasPrefix(parsed.images[0].InlineData.Data, []byte("\x89PNG")) {
		t.Fatalf("GIF：%+v %v", parsed, err)
	}
}

// TestParseOpenAIImageEditErrors 解析请求体的错误：不是图片的文件、写错的地址与文件 ID、JSON 里不认识的写法、n 不是数字、请求体中途断掉、part 太多、
// 没有分隔符；对外文案是英文，不带客户端的值
func TestParseOpenAIImageEditErrors(t *testing.T) {
	const (
		imageMessage = "each image must be a PNG, JPEG or WebP image, given as a file, an image URL, a base64 data URL or a file ID"
		maskMessage  = "mask must be a PNG image whose fully transparent pixels mark the area to edit"
	)
	form := func(fields ...editTestField) *http.Request { return editTestRequest(editTestForm(t, fields...)) }
	cut, contentType := editTestForm(t, editTestText("model", "golden"), editTestField{"image", "a.png", convertTestPNG(t, 8)})
	many := make([]editTestField, openAIImageEditMaxParts+1)
	for i := range many {
		many[i] = editTestText("ignored", "x")
	}
	jsonRequest := func(body string) *http.Request { return editTestRequest([]byte(body), "application/json") }
	for name, test := range map[string]struct {
		request *http.Request
		want    string
	}{
		"文件不是图片":        {form(editTestField{"image", "secret.txt", []byte("secret")}), imageMessage},
		"图片文件没有内容":      {form(editTestField{"image", "secret.png", nil}), imageMessage},
		"SVG 不收":        {form(editTestField{"image[]", "a.svg", []byte(`<svg width="8" height="8"></svg>`)}), imageMessage},
		"遮罩文件不是图片":      {form(editTestField{"mask", "secret.png", []byte("secret")}), maskMessage},
		"不带前缀的 Base64":  {form(editTestText("image", strings.Repeat("QUJD", 100))), imageMessage},
		"不像文件 ID 的文字":   {form(editTestText("image", "secret value")), imageMessage},
		"JSON 没有认识的键":   {jsonRequest(`{"images":[{"secret":"x"}]}`), imageMessage},
		"JSON 不是对象":     {jsonRequest(`{"images":[7]}`), imageMessage},
		"JSON 遮罩写错":     {jsonRequest(`{"mask":{"secret":"x"}}`), maskMessage},
		"data URL 不是图片": {jsonRequest(`{"images":["data:image/png;base64,c2VjcmV0"]}`), imageMessage},
		"data URL 不是 Base64": {jsonRequest(`{"mask":"data:image/png,secret"}`),
			"mask: data URL must use base64"},
		"n 不是数字":  {form(editTestText("n", "secret")), "n must be an integer"},
		"图片中途断掉":  {editTestRequest(cut[:len(cut)-80], contentType), "unexpected EOF"},
		"结束边界不完整": {editTestRequest(cut[:len(cut)-4], contentType), "multipart: NextPart: EOF"},
		"part 太多": {form(many...), "multipart: message too large"},
		"没有分隔符":   {editTestRequest(cut, "multipart/form-data"), "no multipart boundary param in Content-Type"},
		"两段 JSON": {jsonRequest(`{} {}`), "request body must contain one JSON value"},
	} {
		_, err := parseOpenAIImageEdit(test.request)
		if err == nil {
			t.Fatalf("%s：没有报错", name)
		}
		if got := publicInvalidMessage(err); got != test.want || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s：%q（%v）\n期望 %q", name, got, err, test.want)
		}
		expectNoRelayKeywords(t, name, test.want)
	}
	if _, err := parseOpenAIImageEdit(form(many[1:]...)); err != nil {
		t.Fatalf("恰好 %d 个 part：%v", openAIImageEditMaxParts, err)
	}
}

// imageEditService 为按 events 回复、可以下载文件的生成服务
type imageEditService struct {
	imageEventsService
	files map[string][]byte
	// downloaded 为下载过的文件 ID，closed 为关掉的下载数
	downloaded []string
	closed     int
	fileErr    error
}

type imageEditFile struct {
	io.Reader
	service *imageEditService
}

func (file imageEditFile) Close() error {
	file.service.closed++
	return nil
}

func (service *imageEditService) UploadFile(context.Context, aistudio.UploadRequest) (aistudio.FileRef, error) {
	return aistudio.FileRef{}, errors.New("unused")
}

func (service *imageEditService) FileMetadata(context.Context, string) (aistudio.FileMetadata, error) {
	return aistudio.FileMetadata{}, errors.New("unused")
}

func (service *imageEditService) DeleteFile(context.Context, string) error {
	return errors.New("unused")
}

func (service *imageEditService) DownloadFile(_ context.Context, id string) (aistudio.MediaStream, error) {
	service.downloaded = append(service.downloaded, id)
	if service.fileErr != nil {
		return aistudio.MediaStream{}, service.fileErr
	}
	data, ok := service.files[id]
	if !ok {
		return aistudio.MediaStream{}, fmt.Errorf("%w: %s", aistudio.ErrResourceNotFound, id)
	}
	return aistudio.MediaStream{Body: imageEditFile{bytes.NewReader(data), service}, Size: int64(len(data))}, nil
}

func newImageEditService(t testing.TB) *imageEditService {
	service := &imageEditService{}
	service.models = openAIImagesModels()
	service.events = []aistudio.Event{
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: convertTestJPEG(t, 16)}},
		{Kind: aistudio.EventFinish, FinishReason: "stop", Usage: &aistudio.Usage{InputTokens: 1300, OutputTokens: 1120, TotalTokens: 2420}},
	}
	return service
}

// editTestPost 经公开入口发一次 multipart 编辑请求，返回状态与响应
func editTestPost(t testing.TB, handler http.Handler, fields ...editTestField) (int, []byte) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, editTestRequest(editTestForm(t, fields...)))
	return recorder.Code, recorder.Body.Bytes()
}

// TestOpenAIImageEditsParts 发给生成服务的内容：没有遮罩时为图片加提示词；有遮罩时遮罩换成黑白、排在图片之后，NB3（含目录别名）在第一张图片与遮罩
// 后各有一句说明（第 6 步的参考图角色），其他图片模型与目录里没有的模型在遮罩后有一句原项目的编辑说明；markup 忽略并写一行说明
func TestOpenAIImageEditsParts(t *testing.T) {
	first, second := editTestSizedPNG(t, 1024, 768), convertTestJPEG(t, 8)
	mask := editTestDecode(t, editTestMaskRGBA)
	service := newImageEditService(t)
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	inline := func(mimeType string, data []byte) string {
		return "inline:" + mimeType + ":" + referenceInlineHash(data)
	}
	const editText = "text:The previous image is an edit mask for the first image: white pixels mark the area to edit and black pixels mark the area to keep. " +
		"Apply the following edit only inside the white area and keep everything else unchanged."
	const masked = "遮罩"
	for _, test := range []struct {
		name, model string
		mask, two   bool
		want        []string
	}{
		{"NB3 没有遮罩", imageOptionsNB3, false, true, []string{inline("image/png", first), inline("image/jpeg", second), "text:draw"}},
		{"NB3 遮罩", imageOptionsNB3, true, false, []string{inline("image/png", first), "text:" + referenceTestBaseText, masked, "text:" + referenceTestMaskText, "text:draw"}},
		{"NB3 别名、两张图", openAIImagesAlias, true, true, []string{inline("image/png", first), "text:" + referenceTestBaseText, inline("image/jpeg", second), masked,
			"text:" + referenceTestMaskText, "text:draw"}},
		{"旧图片模型遮罩", imageOptionsOld, true, true, []string{inline("image/png", first), inline("image/jpeg", second), masked, editText, "text:draw"}},
		{"旧图片模型没有遮罩", imageOptionsOld, false, false, []string{inline("image/png", first), "text:draw"}},
		{"目录里没有的模型", "golden-unknown", true, false, []string{inline("image/png", first), masked, editText, "text:draw"}},
	} {
		fields := []editTestField{editTestText("model", test.model), editTestText("prompt", "draw"), {"image[]", "a.png", first}}
		if test.two {
			fields = append(fields, editTestField{"image[]", "b.jpg", second})
		}
		if test.mask {
			fields = append(fields, editTestField{"mask", "mask.png", mask})
		}
		service.last = nil
		if status, body := editTestPost(t, handler, fields...); status != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", test.name, status, body)
		}
		if len(service.last.Contents) != 1 || service.last.Contents[0].Role != aistudio.RoleUser || len(service.last.Notes) != 0 ||
			!slices.Equal(service.last.Config.ResponseModalities, []aistudio.ResponseModality{aistudio.ResponseModalityImage}) {
			t.Fatalf("%s：请求 %+v", test.name, service.last)
		}
		got := editTestDescribe(service.last.Contents[0].Parts)
		if at := slices.Index(test.want, masked); at >= 0 && at < len(got) {
			blob := service.last.Contents[0].Parts[at].InlineData
			if blob == nil || blob.MIME != "image/png" {
				t.Fatalf("%s：第 %d 个 part 应为黑白遮罩：%q", test.name, at, got)
			}
			if white, size := editTestGray(t, blob.Data); size != image.Pt(4, 3) || !slices.Equal(white, editTestMaskWhite) {
				t.Fatalf("%s：遮罩 %v %v", test.name, size, white)
			}
			got[at] = masked
		}
		if !slices.Equal(got, test.want) {
			t.Fatalf("%s：内容 %q\n期望 %q", test.name, got, test.want)
		}
	}
	if status, body := editTestPost(t, handler, editTestText("model", imageOptionsNB3), editTestText("prompt", "draw"), editTestField{"image", "a.png", first},
		editTestField{"markup", "m.png", mask}); status != http.StatusOK || !slices.Equal(service.last.Notes, []string{imageMarkupIgnoredNote}) || len(service.last.Contents[0].Parts) != 2 {
		t.Fatalf("markup：%d %s %q", status, body, service.last.Notes)
	}
}

// TestOpenAIImageEditsSize NB3 没写 size 与 quality 时，图片都在 1K 以内（按面积，留 13% 余量）不指定分辨率（image_size 为 auto，编码时省略），有更大的、
// 读不出大小的图片时照旧不写（编码层补目录默认的 2K）；写了 size、quality 时与生成的映射相同；分层 SVG 照旧用默认分辨率；旧图片模型照旧不写。
// 宽高比不写时总是不发
func TestOpenAIImageEditsSize(t *testing.T) {
	service := newImageEditService(t)
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	small, large := editTestSizedPNG(t, 1024, 1024), editTestSizedPNG(t, 2048, 2048)
	auto := &aistudio.ImageConfig{ImageSize: "auto", ChatSizeAuto: true}
	for _, test := range []struct {
		name, model string
		fields      []editTestField
		images      [][]byte
		want        *aistudio.ImageConfig
	}{
		{"1024×1024", imageOptionsNB3, nil, [][]byte{small}, auto},
		{"auto", openAIImagesAlias, []editTestField{editTestText("size", "auto"), editTestText("quality", "Auto")}, [][]byte{small}, auto},
		{"上一代模型的 1K 图", imageOptionsNB3, nil, [][]byte{editTestSizedPNG(t, 1200, 896), editTestSizedPNG(t, 672, 1584)}, auto},
		{"上一代模型 1:8 与 8:1 的 1K 图", imageOptionsNB3, nil, [][]byte{editTestSizedPNG(t, 384, 3072), editTestSizedPNG(t, 3072, 384)}, auto},
		{"恰好到余量", imageOptionsNB3, nil, [][]byte{editTestSizedPNG(t, 1, openAIImage1KPixels)}, auto},
		{"超过余量", imageOptionsNB3, nil, [][]byte{editTestSizedPNG(t, 1, openAIImage1KPixels+1)}, nil},
		{"1536×1024", imageOptionsNB3, nil, [][]byte{editTestSizedPNG(t, 1536, 1024)}, nil},
		{"2K", imageOptionsNB3, nil, [][]byte{large}, nil},
		{"第二张更大", imageOptionsNB3, nil, [][]byte{small, large}, nil},
		{"WebP", imageOptionsNB3, nil, [][]byte{editTestDecode(t, editTestWebPExtended)}, auto},
		{"另有地址", imageOptionsNB3, []editTestField{editTestText("image", "https://example.com/a.png")}, [][]byte{small}, nil},
		{"另有文件 ID", imageOptionsNB3, []editTestField{editTestText("image", "file-1")}, [][]byte{small}, nil},
		{"写了 size", imageOptionsNB3, []editTestField{editTestText("size", "1024x1024")}, [][]byte{large}, &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}},
		{"写了 quality", imageOptionsNB3, []editTestField{editTestText("quality", "max")}, [][]byte{small}, &aistudio.ImageConfig{ImageSize: "8K"}},
		{"背景", imageOptionsNB3, []editTestField{editTestText("background", "transparent")}, [][]byte{small},
			&aistudio.ImageConfig{ImageSize: "auto", ChatSizeAuto: true, Background: "transparent"}},
		{"分层 SVG", imageOptionsNB3, []editTestField{editTestText("output_format", "svg")}, [][]byte{small}, &aistudio.ImageConfig{Task: "svg_layering"}},
		{"旧图片模型", imageOptionsOld, []editTestField{editTestText("background", "transparent")}, [][]byte{small}, nil},
		{"旧图片模型写了 size", imageOptionsOld, []editTestField{editTestText("size", "2048x2048")}, [][]byte{small}, &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "2K"}},
	} {
		fields := append([]editTestField{editTestText("model", test.model), editTestText("prompt", "draw")}, test.fields...)
		for _, data := range test.images {
			fields = append(fields, editTestField{"image", "a.png", data})
		}
		service.last = nil
		if status, body := editTestPost(t, handler, fields...); status != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", test.name, status, body)
		}
		if got := service.last.Config.ImageConfig; !reflect.DeepEqual(got, test.want) {
			t.Fatalf("%s：图片设置 %+v，期望 %+v", test.name, got, test.want)
		}
	}
}

// TestOpenAIImageEditsResponse 响应与生成共用：默认同时带 b64_json 与 url，output_format 按要求在本机转换并写实际格式；用量的输入按本地分词分成文字与
// 图片，合计不变
func TestOpenAIImageEditsResponse(t *testing.T) {
	service := newImageEditService(t)
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	fields := []editTestField{editTestText("model", imageOptionsNB3), editTestText("prompt", "draw"), {"image", "a.png", convertTestPNG(t, 8)}}
	var response struct {
		openAIImagesResponse
		Usage struct {
			Input   int64            `json:"input_tokens"`
			Output  int64            `json:"output_tokens"`
			Total   int64            `json:"total_tokens"`
			Details map[string]int64 `json:"input_tokens_details"`
		} `json:"usage"`
	}
	status, body := editTestPost(t, handler, append(fields, editTestText("output_format", "png"))...)
	if err := json.Unmarshal(body, &response); err != nil || status != http.StatusOK || len(response.Data) != 1 {
		t.Fatalf("%d %v %s", status, err, body)
	}
	if item := response.Data[0]; !strings.HasPrefix(item.URL, "data:image/png;base64,iVBOR") || !strings.HasSuffix(item.URL, item.B64JSON) || item.B64JSON == "" ||
		response.OutputFormat == nil || *response.OutputFormat != "png" {
		t.Fatalf("图片 %.60s，output_format %v", item.URL, response.OutputFormat)
	}
	words := aistudio.EstimatedInputTokens(aistudio.GenerateRequest{Contents: []aistudio.Content{{Parts: []aistudio.Part{{Text: "draw"}}}}})
	if usage := response.Usage; usage.Input != 1300 || usage.Output != 1120 || usage.Total != 2420 || words <= 0 ||
		!reflect.DeepEqual(usage.Details, map[string]int64{"text_tokens": words, "image_tokens": 1300 - words}) {
		t.Fatalf("用量 %+v，文字应为 %d", response.Usage, words)
	}
	// 上游给的输入比估算的文字还少时全部算文字，不出现负数
	service.events[1].Usage = &aistudio.Usage{InputTokens: 1, OutputTokens: 1}
	response.Usage.Details = nil
	_, body = editTestPost(t, handler, fields...)
	if err := json.Unmarshal(body, &response); err != nil || !reflect.DeepEqual(response.Usage.Details, map[string]int64{"text_tokens": 1, "image_tokens": 0}) {
		t.Fatalf("用量 %+v %v", response.Usage, err)
	}
	// 没有图片：与生成相同，内容拦截 400，其余 502（各种原因见 openai_image_result_test.go）
	service.events = []aistudio.Event{{Kind: aistudio.EventFinish, FinishReason: "image_safety"}}
	if status, body = editTestPost(t, handler, fields...); status != http.StatusBadRequest || !strings.Contains(string(body), "(finishReason: IMAGE_SAFETY)") {
		t.Fatalf("内容拦截：%d %s", status, body)
	}
	service.events = []aistudio.Event{{Kind: aistudio.EventFinish, FinishReason: "image_other"}}
	if status, body = editTestPost(t, handler, fields...); status != http.StatusBadGateway || !strings.Contains(string(body), "did not return an image: finish reason image_other") {
		t.Fatalf("没有图片：%d %s", status, body)
	}
}

// TestOpenAIImageEditsMask 遮罩的核对与来源：宽高比与第一张图片相同（含同比例缩小）时照发，不同时 400；横竖对调的只在第一张图片按 EXIF 方向要转 90° 时
// 照发；第一张图片读不出大小时不核对；文件 ID 经文件服务下载并关闭，不存在时 404，太大时 400；外部地址、没有透明像素、两个遮罩 400。出错的都不发给生成服务
func TestOpenAIImageEditsMask(t *testing.T) {
	service := newImageEditService(t)
	service.files = map[string][]byte{"mask-1": editTestDecode(t, editTestMaskRGBA), "large": make([]byte, openAIImageMaskMaxBytes+1)}
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	mask := func(width, height int) editTestField {
		return editTestField{"mask", "mask.png", editTestHoleMask(t, width, height)}
	}
	picture := func(width, height int) editTestField {
		return editTestField{"image", "a.png", editTestSizedPNG(t, width, height)}
	}
	const (
		sizeMessage = "mask must have the same dimensions as the first image"
		maskMessage = "mask must be a PNG image whose fully transparent pixels mark the area to edit"
	)
	for _, test := range []struct {
		name    string
		fields  []editTestField
		status  int
		message string
	}{
		{"同样大小", []editTestField{picture(40, 30), mask(40, 30)}, 200, ""},
		{"同比例缩小", []editTestField{picture(1921, 1080), mask(160, 90)}, 200, ""},
		{"横竖对调", []editTestField{picture(4000, 3000), mask(30, 40)}, 400, sizeMessage},
		{"没有方向的 JPEG 横竖对调", []editTestField{{"image", "a.jpg", editTestJPEG(t, 80, 60, nil)}, mask(30, 40)}, 400, sizeMessage},
		{"倒过来的照片横竖对调", []editTestField{{"image", "a.jpg", editTestJPEG(t, 80, 60, editTestEXIF(binary.BigEndian, 3))}, mask(30, 40)}, 400, sizeMessage},
		{"竖拍的照片，遮罩照看到的方向", []editTestField{{"image", "a.jpg", editTestJPEG(t, 80, 60, editTestEXIF(binary.BigEndian, 6))}, mask(30, 40)}, 200, ""},
		{"竖拍的照片，遮罩照存储的方向", []editTestField{{"image", "a.jpg", editTestJPEG(t, 80, 60, editTestEXIF(binary.BigEndian, 6))}, mask(40, 30)}, 200, ""},
		{"竖拍的照片，比例不同", []editTestField{{"image", "a.jpg", editTestJPEG(t, 80, 60, editTestEXIF(binary.BigEndian, 6))}, mask(40, 40)}, 400, sizeMessage},
		{"竖拍的 WebP", []editTestField{{"image", "a.webp", editTestWebP(80, 60, editTestEXIF(binary.LittleEndian, 8))}, mask(30, 40)}, 200, ""},
		{"比例不同", []editTestField{picture(1024, 1024), mask(40, 30)}, 400, sizeMessage},
		{"比例相差一点", []editTestField{picture(1000, 1000), mask(103, 100)}, 400, sizeMessage},
		{"只核对第一张", []editTestField{picture(40, 30), picture(1000, 100), mask(40, 30)}, 200, ""},
		{"第一张是地址", []editTestField{editTestText("image", "https://example.com/a.png"), mask(7, 90)}, 200, ""},
		{"文件 ID", []editTestField{picture(40, 30), editTestText("mask", "mask-1")}, 200, ""},
		{"文件不存在", []editTestField{picture(40, 30), editTestText("mask", "gone")}, 404, "file not found"},
		{"文件太大", []editTestField{picture(40, 30), editTestText("mask", "large")}, 400, "mask is too large: it must not exceed 20 million pixels or 64 MB"},
		{"外部地址", []editTestField{picture(40, 30), editTestText("mask", "https://example.com/m.png")}, 400,
			"mask must be an uploaded file, a base64 data URL or a file ID; image URLs are not downloaded for the mask"},
		{"没有透明像素", []editTestField{picture(40, 30), {"mask", "mask.png", editTestDecode(t, editTestMaskRGB)}}, 400, maskMessage},
		{"两个遮罩", []editTestField{picture(40, 30), mask(40, 30), mask(40, 30)}, 400, "only one mask is supported"},
	} {
		service.last, service.downloaded = nil, nil
		status, body := editTestPost(t, handler, append([]editTestField{editTestText("model", imageOptionsNB3), editTestText("prompt", "draw")}, test.fields...)...)
		var response struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    any    `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &response)
		if status != test.status || response.Error.Message != test.message || (service.last != nil) != (test.status == 200) ||
			test.status != 200 && response.Error.Type != "invalid_request_error" || test.status == 404 && response.Error.Code != "file_not_found" {
			t.Fatalf("%s：%d %s", test.name, status, body)
		}
		if test.message != "" {
			expectNoRelayKeywords(t, test.name, test.message)
		}
		if test.name == "文件 ID" {
			parts := service.last.Contents[0].Parts
			if white, _ := editTestGray(t, parts[2].InlineData.Data); !slices.Equal(service.downloaded, []string{"mask-1"}) || !slices.Equal(white, editTestMaskWhite) {
				t.Fatalf("文件 ID：下载 %v，遮罩 %v", service.downloaded, white)
			}
		}
	}
	if service.closed != 2 {
		t.Fatalf("下载的文件没有都关掉：%d", service.closed)
	}
	// 下载失败按请求错误返回
	service.fileErr = &aistudio.CapacityBusyError{}
	if status, body := editTestPost(t, handler, editTestText("model", imageOptionsNB3), editTestText("prompt", "draw"), picture(40, 30), editTestText("mask", "mask-1")); status != http.StatusTooManyRequests {
		t.Fatalf("下载失败：%d %s", status, body)
	}
	// 生成服务不能读文件
	plain := &imageEventsService{events: service.events}
	plain.models = openAIImagesModels()
	if status, body := editTestPost(t, NewHandler(plain, Config{APIKey: "sk-test"}), editTestText("model", imageOptionsNB3), editTestText("prompt", "draw"),
		picture(40, 30), editTestText("mask", "mask-1")); status != http.StatusBadRequest || !strings.Contains(string(body), "file content is unavailable") {
		t.Fatalf("不能读文件：%d %s", status, body)
	}
}

// TestOpenAIImageEditsErrors 与生成相同的校验与报错：缺 model、prompt，n 超过上限，图片设置写错，请求体超过上限，生成服务报错；另要图片。经公开入口时
// 没有密钥 401、GET 404，请求日志记下这条路径与错误
func TestOpenAIImageEditsErrors(t *testing.T) {
	service := newImageEditService(t)
	admin := &capturingAdmin{}
	handler := NewHandler(service, Config{APIKey: "sk-test", Admin: admin})
	picture := base64.StdEncoding.EncodeToString(convertTestPNG(t, 8))
	field := `"images":[{"image_url":"data:image/png;base64,` + picture + `"}]`
	errorOf := func(recorder *httptest.ResponseRecorder) string {
		var response struct {
			Error struct{ Message, Type string } `json:"error"`
		}
		if json.Unmarshal(recorder.Body.Bytes(), &response) != nil || response.Error.Type != "invalid_request_error" {
			t.Fatalf("%d %s", recorder.Code, recorder.Body.String())
		}
		return response.Error.Message
	}
	for _, body := range []string{
		`"prompt":"draw"`, `"model":"` + imageOptionsNB3 + `","prompt":" "`, `"model":"` + imageOptionsNB3 + `","prompt":"draw","n":5`,
		`"model":"` + imageOptionsNB3 + `","prompt":"draw","size":"x"`, `"model":"` + imageOptionsNB3 + `","prompt":"draw","background":"glass"`,
		`"model":"` + imageOptionsOld + `","prompt":"draw","quality":"max"`,
	} {
		generate := postJSON(t, handler, "/v1/images/generations", `{`+body+`}`, nil)
		edit := postJSON(t, handler, "/v1/images/edits", `{`+body+`,`+field+`}`, nil)
		if edit.Code != http.StatusBadRequest || edit.Code != generate.Code || errorOf(edit) != errorOf(generate) || service.last != nil {
			t.Fatalf("%s：编辑 %d %s，生成 %d %s", body, edit.Code, edit.Body.String(), generate.Code, generate.Body.String())
		}
	}
	valid := `{"model":"` + imageOptionsNB3 + `","prompt":"draw"`
	if recorder := postJSON(t, handler, "/v1/images/edits", valid+`}`, nil); recorder.Code != http.StatusBadRequest || errorOf(recorder) != "image is required" || service.last != nil {
		t.Fatalf("没有图片：%d %s", recorder.Code, recorder.Body.String())
	}
	if entries := admin.finished(); len(entries) == 0 {
		t.Fatal("没有请求日志")
	} else if entry := entries[len(entries)-1]; entry.Path != "/v1/images/edits" || entry.Status != http.StatusBadRequest || entry.Error != "image is required" || !entry.Authorized {
		t.Fatalf("请求日志 %+v", entry)
	}
	if recorder := postJSON(t, handler, "/v1/images/edits", valid+`,`+field+`}`, map[string]string{"Authorization": "Bearer wrong"}); recorder.Code != http.StatusUnauthorized || service.last != nil {
		t.Fatalf("密钥不对：%d %s", recorder.Code, recorder.Body.String())
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/images/edits", nil)
	request.Header.Set("Authorization", "Bearer sk-test")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("GET：%d", recorder.Code)
	}
	// 请求体超过上限（处理链的 bodyLimitMiddleware 用同一种读取器）：两种写法都与生成相同
	s := &server{service: service}
	form, contentType := editTestForm(t, editTestText("model", imageOptionsNB3), editTestText("prompt", "draw"), editTestField{"image", "a.png", convertTestPNG(t, 8)})
	limited := func(handle http.HandlerFunc, body []byte, contentType string) string {
		request, recorder := editTestRequest(body, contentType), httptest.NewRecorder()
		request.Body = http.MaxBytesReader(recorder, request.Body, 64)
		handle(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("超过上限：%d %s", recorder.Code, recorder.Body.String())
		}
		return errorOf(recorder)
	}
	want := limited(s.handleOpenAIImages, []byte(valid+`,`+field+`}`), "application/json")
	if got := limited(s.handleOpenAIImageEdits, []byte(valid+`,`+field+`}`), "application/json"); got != want {
		t.Fatalf("JSON 超过上限 %q，生成为 %q", got, want)
	}
	if got := limited(s.handleOpenAIImageEdits, form, contentType); !strings.HasSuffix(got, want) || service.last != nil {
		t.Fatalf("multipart 超过上限 %q，生成为 %q", got, want)
	}
	// 生成服务报错
	service.events = []aistudio.Event{{Kind: aistudio.EventError, Err: aistudio.ErrModelNotFound}}
	if recorder := postJSON(t, handler, "/v1/images/edits", valid+`,`+field+`}`, nil); recorder.Code != http.StatusNotFound {
		t.Fatalf("生成服务报错：%d %s", recorder.Code, recorder.Body.String())
	}
}

// TestOpenAIImageEditNotesDocumented docs/logging.md 登记了编辑接口写的说明；说明不含 new-api 的自动禁用关键词
func TestOpenAIImageEditNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "`"+imageMarkupIgnoredNote+"`") {
		t.Errorf("docs/logging.md 没有 %q", imageMarkupIgnoredNote)
	}
	expectNoRelayKeywords(t, "markup", imageMarkupIgnoredNote)
}

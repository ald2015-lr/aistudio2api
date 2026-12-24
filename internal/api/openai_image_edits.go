package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Images 的图片编辑（POST /v1/images/edits）。请求体有两种写法，字段与 /v1/images/generations 相同，另带要改的图片与遮罩：
//
//	multipart/form-data  image、image[]（也认 image[0] 等下标与 images）为图片文件，可以重复；mask 为遮罩文件
//	application/json     images（也认 image）为数组或单个，每项是 {"image_url": 地址或 data URL} 或 {"file_id": 文件 ID}（也认字符串与 {"url"}）；
//	                     mask 为一项
//
// size、quality、background、output_format 等的映射、响应、用量与报错都与生成共用（见 media.go、openai_images.go）；请求体上限、密钥校验、请求日志
// 在公开 API 的处理链里，同样共用。发给模型的是一条用户消息：图片、遮罩、提示词依次排列。
//
// 遮罩：OpenAI 用完全透明的像素标出要改的地方，Google 的遮罩用白色标出要改的地方、黑色保留，并且不支持只有透明度的遮罩（官方说明），所以先在本机
// 换成同样大小的黑白 PNG，再配一句英文说明发送：NB3 范围复用参考图角色（第一张图片为底图、遮罩为遮罩，见 insertImageReferences），其他图片模型用
// 原项目的编辑说明 imageEditMaskInstruction。AI Studio 网页协议有没有硬遮罩字段没有证实，这里不发，遮罩因此只是很强的提示，不保证遮罩之外逐像素
// 不变（官方对硬遮罩同样不保证逐像素，OpenAI 也说明遮罩只是引导）
//
// 尺寸（只对 NB3 范围，size 与 quality 都没写或为 auto 时）：图片都在 1K 以内时不指定分辨率，由模型按原图的大小出图；有更大的、或读不出大小的图片时
// 照旧发送目录默认的 2K。公开 API 的说明是省略尺寸时按输入的大小、最高 1K 出图：小图照发 2K 会被放大，大图不发会缩到 1K；AI Studio 网页协议省略
// 尺寸时是否一样没有证实

const (
	// openAIImageEditMaxParts 为 multipart 请求体最多的 part 数（与标准库 ParseMultipartForm 的上限相同）
	openAIImageEditMaxParts = 1000
	// openAIImageMaskMaxBytes 为按文件 ID 读取的遮罩文件的大小上限
	openAIImageMaskMaxBytes = 64 << 20
	// openAIImage1KPixels 为“1K 以内”的像素上限：1K 档按面积定，1:1 为 1024×1024；上一代图片模型同一档的部分宽高比更大（官方尺寸表里最大的是 1:8 与
	// 8:1 的 384×3072、3072×384，多 12.5%），留 13% 余量，免得它们输出的 1K 图被当成更大的图。略大于 1K 的图（1088×1088 以内）因此也算 1K，出图时
	// 可能略微缩小
	openAIImage1KPixels = 1024 * 1024 * 113 / 100
	// openAIImageMaskRatioTolerance 为遮罩与第一张图片的宽高比（取对数）允许的差：同比例缩小后的取整误差在这以内
	openAIImageMaskRatioTolerance = 0.02
)

// imageMarkupIgnoredNote 为 /v1/images/edits 带了 markup（画在第一张图上的标记层）时写进请求日志的说明（docs/logging.md “API 请求”一节）
const imageMarkupIgnoredNote = "/v1/images/edits 的 markup（画在图上的标记）不支持，已忽略；图片、mask 与提示词照常发送"

// 图片与遮罩的参数错误（400，文案不回显客户端的值）
var (
	errOpenAIImageInput     = imageEditError("each image must be a PNG, JPEG or WebP image, given as a file, an image URL, a base64 data URL or a file ID")
	errOpenAIImageMask      = imageEditError("mask must be a PNG image whose fully transparent pixels mark the area to edit")
	errOpenAIImageMaskURL   = imageEditError("mask must be an uploaded file, a base64 data URL or a file ID; image URLs are not downloaded for the mask")
	errOpenAIImageMaskSize  = imageEditError("mask must have the same dimensions as the first image")
	errOpenAIImageMaskLarge = imageEditError("mask is too large: it must not exceed 20 million pixels or 64 MB")
)

func imageEditError(message string) error {
	return fmt.Errorf("%w: %s", aistudio.ErrInvalidArgument, message)
}

// openAIFileIDPattern 为 /v1/files 的文件 ID 的写法：写成了不带 data: 前缀的 Base64 等的不当成文件 ID 去查
var openAIFileIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)

// openAIImageEdit 为解析好的编辑请求
type openAIImageEdit struct {
	request openAIImageRequest
	images  []aistudio.Part
	mask    []aistudio.Part
	markup  bool
}

func (s *server) handleOpenAIImageEdits(w http.ResponseWriter, r *http.Request) {
	edit, err := parseOpenAIImageEdit(r)
	if err != nil {
		writeOpenAIInvalid(w, err)
		return
	}
	request := edit.request
	message := s.openAIImagesInvalid(r.Context(), request)
	switch {
	case message != "":
	case len(edit.images) == 0:
		message = "image is required"
	case len(edit.mask) > 1:
		message = "only one mask is supported"
	}
	if message != "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", message)
		return
	}
	model, ok := s.openAIImageModel(r.Context(), request.Model)
	fields := request.imageFields()
	fields.smallInputs = openAIImagesWithin1K(edit.images)
	generateRequest := request.generateRequest(nil)
	convert, err := applyOpenAIImageModelOptions(&generateRequest, model, ok, fields)
	if err != nil {
		writeOpenAIInvalid(w, err)
		return
	}
	parts := edit.images
	if len(edit.mask) > 0 {
		mask, err := s.openAIImageMask(r.Context(), edit.mask[0], edit.images[0])
		if err != nil {
			switch {
			case !shouldWriteRequestError(r, err):
			case errors.Is(err, aistudio.ErrResourceNotFound):
				writeOpenAIError(w, http.StatusNotFound, "file_not_found", "file not found")
			default:
				writeOpenAIRequestError(w, err)
			}
			return
		}
		parts = maskedEditParts(edit.images, mask, ok && aistudio.ImageV3Model(model))
	}
	generateRequest.Contents[0].Parts = append(parts, aistudio.Part{Text: request.Prompt})
	if edit.markup {
		generateRequest.Notes = append(generateRequest.Notes, imageMarkupIgnoredNote)
	}
	s.respondOpenAIImages(w, r, request, generateRequest, convert)
}

// parseOpenAIImageEdit 按 Content-Type 解析编辑请求：multipart/form-data 之外一律按 JSON（与生成一样不检查 Content-Type）
func parseOpenAIImageEdit(r *http.Request) (openAIImageEdit, error) {
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "multipart/form-data" {
		return parseOpenAIImageEditForm(r)
	}
	var body struct {
		openAIImageRequest
		Image  json.RawMessage `json:"image"`
		Images json.RawMessage `json:"images"`
		Mask   json.RawMessage `json:"mask"`
		Markup json.RawMessage `json:"markup"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return openAIImageEdit{}, err
	}
	edit := openAIImageEdit{request: body.openAIImageRequest, markup: imageOptionPresent(body.Markup)}
	for _, field := range []struct {
		name   string
		raw    json.RawMessage
		target *[]aistudio.Part
	}{{"image", body.Image, &edit.images}, {"images", body.Images, &edit.images}, {"mask", body.Mask, &edit.mask}} {
		parts, err := openAIImageEditReferences(field.name, field.raw)
		if err != nil {
			return openAIImageEdit{}, err
		}
		*field.target = append(*field.target, parts...)
	}
	return edit, nil
}

// parseOpenAIImageEditForm 逐个读取 multipart 的 part，图片按出现的顺序排列；不认识的字段忽略。图片直接留在内存里（之后要内联发送），不写临时文件，
// 总大小由公开 API 的请求体上限限制
func parseOpenAIImageEditForm(r *http.Request) (openAIImageEdit, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return openAIImageEdit{}, err
	}
	var edit openAIImageEdit
	for count := 1; ; count++ {
		part, err := reader.NextPart()
		// 只认裸的 io.EOF（读到结束边界）；结束边界不完整时标准库返回包着 io.EOF 的错误，要照错误处理
		if err == io.EOF {
			return edit, nil
		}
		if err == nil && count > openAIImageEditMaxParts {
			err = multipart.ErrMessageTooLarge
		}
		if err == nil {
			err = edit.readFormPart(part)
		}
		if err != nil {
			return openAIImageEdit{}, err
		}
	}
}

// readFormPart 读取一个 part 写进对应的字段：数值按生成请求 JSON 的类型转换，写错的照样报错或由之后的校验报错
func (edit *openAIImageEdit) readFormPart(part *multipart.Part) error {
	name, request := part.FormName(), &edit.request
	texts := map[string]*string{
		"model": &request.Model, "prompt": &request.Prompt, "size": &request.Size, "quality": &request.Quality,
		"response_format": &request.ResponseFormat, "output_format": &request.OutputFormat,
	}
	images := name == "image" || name == "images" || strings.HasPrefix(name, "image[") || strings.HasPrefix(name, "images[")
	if _, text := texts[name]; !text && !images && !slices.Contains([]string{"n", "background", "output_compression", "mask", "markup"}, name) {
		return nil
	}
	data, err := io.ReadAll(part)
	if err != nil {
		return err
	}
	switch {
	case images:
		return appendOpenAIImageUpload(&edit.images, "image", part.FileName(), data)
	case name == "mask":
		return appendOpenAIImageUpload(&edit.mask, "mask", part.FileName(), data)
	case name == "markup":
		edit.markup = edit.markup || len(data) > 0
	case name == "n":
		if text := strings.TrimSpace(string(data)); text != "" {
			if request.N, err = strconv.Atoi(text); err != nil {
				return errors.New("n must be an integer")
			}
		}
	case name == "background":
		request.Background, err = json.Marshal(string(data))
	case name == "output_compression":
		request.OutputCompression = data
	default:
		*texts[name] = string(data)
	}
	return err
}

// appendOpenAIImageUpload 把 multipart 里的一张图片加进 target：没有文件名的 part 不是图片时按文字读（地址、data URL 或文件 ID），空的没有文件名的
// part（没选文件的表单项）忽略
func appendOpenAIImageUpload(target *[]aistudio.Part, field string, filename string, data []byte) error {
	if filename == "" && len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if blob := openAIImageBlob(data); blob != nil {
		*target = append(*target, aistudio.Part{InlineData: blob})
		return nil
	}
	if filename != "" {
		return imageInputError(field)
	}
	part, err := openAIImageReferencePart(field, string(data))
	if err != nil {
		return err
	}
	*target = append(*target, part)
	return nil
}

// openAIImageEditReferences 解析 JSON 里的 image、images 或 mask：数组或单个；没写、null 与空串为没有
func openAIImageEditReferences(field string, raw json.RawMessage) ([]aistudio.Part, error) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		items = []json.RawMessage{raw}
	}
	var parts []aistudio.Part
	for _, item := range items {
		if !imageOptionPresent(item) || bytes.Equal(bytes.TrimSpace(item), []byte(`""`)) {
			continue
		}
		part, err := openAIImageReferencePart(field, openAIImageReferenceText(item))
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// openAIImageReferenceText 取出一项里的地址、data URL 或文件 ID：字符串，或带 image_url（字符串或 {"url"}）、url、file_id 的对象；都没有时为空串
func openAIImageReferenceText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var object struct {
		ImageURL json.RawMessage `json:"image_url"`
		URL      string          `json:"url"`
		FileID   string          `json:"file_id"`
	}
	if json.Unmarshal(raw, &object) != nil {
		return ""
	}
	address, _ := imageURLString(object.ImageURL)
	return firstNonEmpty(address, object.URL, object.FileID)
}

// openAIImageReferencePart 把地址、data URL 或文件 ID 换成图片 part：http(s) 地址交给上游读取，data URL 解码后内联，其余按 /v1/files 的文件 ID
// （与 OpenAI Chat 的 image_url 相同）；data URL 里不是图片，或不像文件 ID 的文字（写成了不带前缀的 Base64 等）返回英文参数错误
func openAIImageReferencePart(field string, value string) (aistudio.Part, error) {
	value = strings.TrimSpace(value)
	if remote, ok := remoteMediaPart(value, "image/*"); ok {
		return remote, nil
	}
	part, err := fileOrInlinePart(value, "")
	if err != nil {
		return aistudio.Part{}, fmt.Errorf("%s: %w", field, err)
	}
	if part.InlineData != nil {
		part.InlineData = openAIImageBlob(part.InlineData.Data)
	}
	if part.InlineData == nil && !openAIFileIDPattern.MatchString(value) {
		return aistudio.Part{}, imageInputError(field)
	}
	return part, nil
}

// imageInputError 返回图片（或遮罩）认不出来时的参数错误
func imageInputError(field string) error {
	if field == "mask" {
		return errOpenAIImageMask
	}
	return errOpenAIImageInput
}

// openAIImageBlob 按文件头认出图片格式并写上标准 MIME（new-api 等中转按扩展名写 MIME，常与内容不符，标错的类型会被上游拒绝），GIF 取首帧转成 PNG；
// 不是认得的图片（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF、GIF）时返回 nil
func openAIImageBlob(data []byte) *aistudio.Blob {
	blob := normalizedImageBlob("", data)
	mimeType, ok := aistudio.InteractionInlineImageMIME(aistudio.Part{InlineData: blob})
	if !ok {
		return nil
	}
	blob.MIME = mimeType
	return blob
}

// openAIImagesWithin1K 判断图片都在 1K 以内；有读不出大小的（地址、文件 ID、HEIC 等）时为假，照旧按目录默认的 2K，不冒缩小的风险
func openAIImagesWithin1K(images []aistudio.Part) bool {
	return !slices.ContainsFunc(images, func(part aistudio.Part) bool {
		size, ok := inlineImageSize(part)
		return !ok || int64(size.X)*int64(size.Y) > openAIImage1KPixels
	})
}

// inlineImageSize 只读文件头返回内联图片的宽高（不管 EXIF 方向）：PNG、JPEG 与 WebP，其他格式与不是内联的 ok 为假
func inlineImageSize(part aistudio.Part) (image.Point, bool) {
	if part.InlineData == nil {
		return image.Point{}, false
	}
	data := part.InlineData.Data
	if part.InlineData.MIME == "image/webp" {
		return webPSize(data)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	return image.Pt(config.Width, config.Height), err == nil && config.Width > 0 && config.Height > 0
}

// webPSize 从 WebP 的第一个块读出宽高（标准库没有 WebP 解码）：VP8X 为画布大小，VP8L 为无损位流头，VP8 为有损关键帧头
func webPSize(data []byte) (image.Point, bool) {
	if len(data) < 30 {
		return image.Point{}, false
	}
	switch body := data[20:]; string(data[12:16]) {
	case "VP8X":
		return image.Pt(1+int(uint32(body[4])|uint32(body[5])<<8|uint32(body[6])<<16), 1+int(uint32(body[7])|uint32(body[8])<<8|uint32(body[9])<<16)), true
	case "VP8L":
		bits := binary.LittleEndian.Uint32(body[1:])
		return image.Pt(1+int(bits&0x3fff), 1+int(bits>>14&0x3fff)), body[0] == 0x2f
	case "VP8 ":
		size := image.Pt(int(binary.LittleEndian.Uint16(body[6:])&0x3fff), int(binary.LittleEndian.Uint16(body[8:])&0x3fff))
		return size, body[3] == 0x9d && body[4] == 0x01 && body[5] == 0x2a && size.X > 0 && size.Y > 0
	}
	return image.Point{}, false
}

// sidewaysImage 判断图片按 EXIF 方向（5 到 8）要转 90° 显示：存储的宽高与看到的横竖相反。认 JPEG、WebP 与 PNG 里的 EXIF，没有或读不出时为假
func sidewaysImage(blob *aistudio.Blob) bool {
	orientation := exifOrientation(imageEXIF(blob.Data))
	return orientation >= 5 && orientation <= 8
}

// imageEXIF 取出图片里 EXIF 的 TIFF 内容，没有时为 nil：JPEG 的 APP1 段、WebP 的 EXIF 块、PNG 的 eXIf 块
func imageEXIF(data []byte) []byte {
	header := []byte("Exif\x00\x00")
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xd8}):
		// 段为 0xFF、标记、含自身的两字节长度；到图像数据（SOS）为止，EXIF 总在它之前
		for rest := data[2:]; len(rest) >= 4 && rest[0] == 0xff && rest[1] != 0xda; {
			if rest[1] == 0xff {
				rest = rest[1:]
				continue
			}
			end := 2 + int(binary.BigEndian.Uint16(rest[2:]))
			if end > len(rest) {
				break
			}
			if segment := rest[4:max(end, 4)]; rest[1] == 0xe1 && bytes.HasPrefix(segment, header) {
				return segment[len(header):]
			}
			rest = rest[end:]
		}
	case bytes.HasPrefix(data, []byte("RIFF")):
		for rest := data[min(12, len(data)):]; len(rest) >= 8; {
			size := int64(binary.LittleEndian.Uint32(rest[4:]))
			if 8+size > int64(len(rest)) {
				break
			}
			if string(rest[:4]) == "EXIF" {
				return bytes.TrimPrefix(rest[8:8+size], header)
			}
			rest = rest[min(8+size+size%2, int64(len(rest))):]
		}
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		for rest := data[8:]; len(rest) >= 12; {
			size := int64(binary.BigEndian.Uint32(rest))
			if 12+size > int64(len(rest)) {
				break
			}
			if string(rest[4:8]) == "eXIf" {
				return rest[8 : 8+size]
			}
			rest = rest[12+size:]
		}
	}
	return nil
}

// exifOrientation 从 EXIF 的 TIFF 内容读出方向（第一个目录里的 0x0112，SHORT），没有或读不出时为 0
func exifOrientation(tiff []byte) int {
	var order binary.ByteOrder = binary.LittleEndian
	switch {
	case bytes.HasPrefix(tiff, []byte("MM\x00*")):
		order = binary.BigEndian
	case !bytes.HasPrefix(tiff, []byte("II*\x00")):
		return 0
	}
	if len(tiff) < 8 {
		return 0
	}
	offset := int64(order.Uint32(tiff[4:]))
	if offset+2 > int64(len(tiff)) {
		return 0
	}
	entries := tiff[offset+2:]
	for range order.Uint16(tiff[offset:]) {
		if len(entries) < 12 {
			return 0
		}
		if order.Uint16(entries) == 0x0112 {
			return int(order.Uint16(entries[8:]))
		}
		entries = entries[12:]
	}
	return 0
}

// maskedEditParts 把换好的黑白遮罩排在图片之后并配上说明，不改动传入的切片
func maskedEditParts(images []aistudio.Part, mask aistudio.Part, v3 bool) []aistudio.Part {
	parts := append(slices.Clone(images), mask)
	if !v3 {
		return append(parts, aistudio.Part{Text: imageEditMaskInstruction})
	}
	parts[0].ImageReferenceType, parts[len(parts)-1].ImageReferenceType = imageReferenceBase, imageReferenceMask
	return insertImageReferences([]aistudio.Content{{Role: aistudio.RoleUser, Parts: parts}})[0].Parts
}

// openAIImageMask 取出遮罩的内容、核对它与第一张图片的宽高比，换成黑白 PNG（见 editMaskPNG）。图片按 EXIF 方向要转 90° 的（手机竖拍的照片等），存储的
// 宽高与看到的横竖相反，遮罩照看到的方向画（官方要求的）或照存储的方向画都收；其他图片横竖对调的遮罩对不上，照样报错。大小不同而比例相同的照样发送（遮罩与
// 图片一样只是给模型看的输入）；第一张图片读不出大小时不核对
func (s *server) openAIImageMask(ctx context.Context, mask aistudio.Part, first aistudio.Part) (aistudio.Part, error) {
	data, err := s.openAIImageMaskData(ctx, mask)
	if err != nil {
		return aistudio.Part{}, err
	}
	converted, size, err := editMaskPNG(ctx, data)
	if err != nil {
		return aistudio.Part{}, err
	}
	if base, ok := inlineImageSize(first); ok {
		want, got := math.Log(float64(base.X)/float64(base.Y)), math.Log(float64(size.X)/float64(size.Y))
		difference := math.Abs(want - got)
		if sidewaysImage(first.InlineData) {
			difference = min(difference, math.Abs(want+got))
		}
		if difference > openAIImageMaskRatioTolerance {
			return aistudio.Part{}, errOpenAIImageMaskSize
		}
	}
	return aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: converted}}, nil
}

// openAIImageMaskData 返回遮罩文件的内容：遮罩要在本机转换，内联的直接取，文件 ID 经文件服务下载；本服务不替客户端下载外部地址
func (s *server) openAIImageMaskData(ctx context.Context, mask aistudio.Part) ([]byte, error) {
	switch {
	case mask.InlineData != nil:
		return mask.InlineData.Data, nil
	case mask.File == nil:
		return nil, errOpenAIImageMaskURL
	}
	files, ok := s.service.(aistudio.FileService)
	if !ok {
		return nil, imageEditError("file content is unavailable")
	}
	media, err := files.DownloadFile(ctx, mask.File.ID)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(media.Body, openAIImageMaskMaxBytes+1))
	if err = errors.Join(err, media.Body.Close()); err != nil {
		return nil, err
	}
	if len(data) > openAIImageMaskMaxBytes {
		return nil, errOpenAIImageMaskLarge
	}
	return data, nil
}

// editMaskPNG 把 OpenAI 写法的遮罩换成同样大小的黑白灰度 PNG：完全透明（alpha 为 0）的像素为白色（要改），其余为黑色（保留），返回换好的 PNG 与宽高。
// 解不开的、一个完全透明的像素都没有的返回 errOpenAIImageMask：没有透明通道的黑白图在各家的约定相反（有的白色是要改的地方，有的是黑色），不去猜。
// 与图片格式转换共用像素上限与转换名额（见 image_convert.go），两个名额都在用时等
func editMaskPNG(ctx context.Context, data []byte) ([]byte, image.Point, error) {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, image.Point{}, errOpenAIImageMask
	}
	if int64(config.Width)*int64(config.Height) > imageConvertMaxPixels {
		return nil, image.Point{}, errOpenAIImageMaskLarge
	}
	select {
	case imageConvertSlots <- struct{}{}:
		defer func() { <-imageConvertSlots }()
	case <-ctx.Done():
		return nil, image.Point{}, ctx.Err()
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, image.Point{}, errOpenAIImageMask
	}
	bounds := source.Bounds()
	mask := image.NewGray(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	editable := false
	nrgba, direct := source.(*image.NRGBA)
	for y := range bounds.Dy() {
		row := mask.Pix[y*mask.Stride : y*mask.Stride+bounds.Dx()]
		for x := range row {
			var alpha uint32
			if direct {
				alpha = uint32(nrgba.Pix[nrgba.PixOffset(bounds.Min.X+x, bounds.Min.Y+y)+3])
			} else {
				_, _, _, alpha = source.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
			}
			if alpha == 0 {
				row[x], editable = 0xff, true
			}
		}
	}
	if !editable {
		return nil, image.Point{}, errOpenAIImageMask
	}
	var buffer bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buffer, mask); err != nil {
		return nil, image.Point{}, fmt.Errorf("遮罩编码为 PNG 失败: %w", err)
	}
	return buffer.Bytes(), bounds.Size(), nil
}

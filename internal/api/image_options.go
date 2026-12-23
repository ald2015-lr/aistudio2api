package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Nano Banana 3 一代图片模型（NB3 范围，见 aistudio.ImageV3Model）的背景、任务与本机转换的输出格式，以及 Chat 的图片设置在各协议中的写法：
//
//	Gemini         generationConfig.imageConfig {background, task, outputMimeType, outputCompressionQuality,
//	               imageOutputOptions {mimeType, compressionQuality}}
//	               generationConfig.responseFormat[].image {background, mimeType}（背景与 imageConfig.background 按出现顺序合并，后写的优先；
//	               宽高比与尺寸照旧由 responseFormat.image 整个替换 imageConfig 的）
//	Interactions   response_format 里 type 为 image 的一项 {background, mime_type}，generation_config.image_config {task, aspect_ratio, image_size}
//	               （见 interaction_image.go）
//	OpenAI Chat    顶层 image_config {aspect_ratio, image_size, background, task, output_format, output_compression}（本服务的扩展字段，
//	               OpenAI SDK 的 extra_body 会合并到顶层），别名 imageConfig、extra_body.google.image_config（new-api 会转发的写法，见
//	               imageSources；键名 snake_case、camelCase 都认，另认上面 Gemini imageConfig 的输出格式写法）
//
// 取值：background 为 auto、opaque、transparent（不分大小写，可带 BACKGROUND_ 前缀，BACKGROUND_UNSPECIFIED 按没写）；task 为 upscale、
// svg_layering（不分大小写，TASK_UNSPECIFIED 按没写）；null 与省略为没写。Chat 的 image_size 去掉首尾空白，512、1k、2k、4k、8k 不分大小写
// 换成 512、1K、2K、4K、8K，auto 只对 NB3 范围有意义（由编码层省略尺寸），其他写法（如 768x512）原样发送。
// 输出格式：Gemini imageConfig 的两种写法取 IMAGE_PNG、IMAGE_JPEG、IMAGE_WEBP 或 image/png、image/jpeg、image/webp（不分大小写，
// MIME_TYPE_UNSPECIFIED 按没写），responseFormat.image.mimeType 不收 webp；按 outputMimeType、imageOutputOptions、各项
// responseFormat.image.mimeType 的顺序后写的优先（与原项目 v0.4.1 相同）。Chat 的 output_format 取 png、jpeg、jpg、webp（不分大小写）。
// 压缩质量为 0～100 的整数，后写的优先。
//
// Gemini 与 Interactions 的背景、任务与输出格式只对合并目录判为 NB3 范围的模型解析与校验，写错时 400（文案不回显客户端的值）；其他模型不解析、
// 不报错，写一行请求说明，发出的请求与没写时相同、响应按模型原样返回（Interactions 的 mime_type 例外：其他模型照旧 400）。
// Chat 的图片设置按合并目录分三种：不是图片模型（含目录取不到、查不到）时不解析、整个丢掉，发出的请求与没写时相同（图片设置非 nil 会关掉
// 自动工具、包裹、续写、额度用完改用与随机后缀，所以必须在这里丢掉）；不在 NB3 范围的图片模型只取宽高比与分辨率（类型不对的不取、auto 按没写），
// 背景、任务与输出格式丢掉，不报错；NB3 范围全部校验，写错时 400。
// OpenAI Images 的 background、output_format 等共用这里的取值与 imageOutputDecision，映射见 openai_images.go。收下的值写进
// Config.ImageConfig，发送前再按所选账户的目录与通道决定发不发（Build 不带背景与任务、账户没有能力码 102 不带背景、账户不在 NB3 范围不带任务与
// Chat 的 image_size auto、NB3 的 512 改为 1K，见 aistudio.prepareImageConfigForAccount）。输出格式不发给上游，只在协议层决定本机转不转换（见 image_convert.go）：
// 要求 webp（不引入新库）或 gif、透明背景要 JPEG、尺寸为 8K 时不转换，写一行说明，按模型原样返回。countTokens 不看这些字段（计数不看 generationConfig），只有下面角色的张数要看有没有任务
//
// 另有 Gemini 用户消息里图片的参考图角色 contents[].parts[].imageMetadata.referenceType（或 image_metadata.reference_type）：BASE_IMAGE、MASK
// （不分大小写，REFERENCE_TYPE_UNSPECIFIED 按没写），只对 NB3 范围在该图片后紧跟一段英文说明，写错或张数不对（见 checkTurn）时 400；生成与 countTokens
// 经同样的两个函数处理（applyImageReferences 在恢复媒体链接之前按客户端写的原样决定报错与说明，insertImageReferences 在整理分轮之后插说明）。
// Interactions 写在图片内容块的 annotations 里，规则相同。Chat 的图片块没有对应字段

// 报错与说明里的字段前缀
const (
	geminiImageConfigField         = "generationConfig.imageConfig"
	geminiImageResponseFormatField = "generationConfig.responseFormat.image"
	chatImageConfigField           = "image_config"
	chatImageConfigCamelField      = "imageConfig"
	chatImageConfigExtraField      = "extra_body.google.image_config"
)

// imageOptionRaw 为一处图片参数的原文与它所在的字段（报错与说明用）
type imageOptionRaw struct {
	field string
	raw   json.RawMessage
}

// imageRequestOptions 为协议层收到、要按合并目录决定是否生效的图片参数原文。Gemini 的宽高比与尺寸照旧在 toGenerateRequest 写进
// Config.ImageConfig（与原先逐字节相同），这里只放新字段：一律按原文收下（类型不对的值对其他模型不报错），只在 NB3 范围才解析
type imageRequestOptions struct {
	// field 为任务所在的字段（报错用）：Gemini 为 "generationConfig.imageConfig"，Interactions 为 "generation_config.image_config"，Chat 为
	// "image_config"（这时只看 chat）
	field string
	// notObject 为 field 写了值但不是对象，aspectRatio、imageSize 为 field 里的宽高比与分辨率原文：只有 Interactions 设（原先整个不读），Gemini 的
	// 照旧在 toGenerateRequest 处理
	notObject              bool
	aspectRatio, imageSize json.RawMessage
	// chat 为 Chat 写了值的各处图片设置，按优先级排好
	chat []chatImageSource
	// background 为各处背景原文：imageConfig.background，再依次为各项 responseFormat.image.background（后写的优先）
	background []imageOptionRaw
	// task 为 imageConfig.task 原文
	task json.RawMessage
	// output 为各处输出格式原文：imageConfig 的 outputMimeType 与 outputCompressionQuality、imageConfig.imageOutputOptions，再依次为各项
	// responseFormat.image.mimeType（后写的优先）
	output []imageOutputRaw
}

// imageOutputRaw 为一处输出格式的原文：MIME 类型与压缩质量两项（responseFormat.image 只有 MIME 类型）
type imageOutputRaw struct {
	// mimeField、compressionField 为两项的字段全名（报错用）
	mimeField, compressionField string
	mime, compression           json.RawMessage
	// allowWebP 为 MIME 类型接受 webp（imageConfig 的两种写法；responseFormat.image 只接受 PNG 与 JPEG，与原项目 v0.4.1 相同）
	allowWebP bool
	// mimeNames 为不接受 webp 时报错按 image/png 这种写法列出取值（Interactions 没有枚举名）
	mimeNames bool
	// notObject 为写了值但不是对象的字段全名（imageConfig.imageOutputOptions），没有时为空
	notObject string
}

// written 判断这一处写了输出格式（不是对象的 imageOutputOptions 也算）
func (item imageOutputRaw) written() bool {
	return item.notObject != "" || imageOptionPresent(item.mime) || imageOptionPresent(item.compression)
}

// outputImageFormat 为要在本机转换的输出格式（见 image_convert.go）：MIME 为 image/png 或 image/jpeg，为空时只按 Compression 重新压缩
// JPEG 图片；Compression 为 0～100 的压缩质量（只用于 JPEG），nil 为没给（按 jpeg.DefaultQuality）
type outputImageFormat struct {
	MIME        string
	Compression *int
	// KeepFullQuality 表示压缩质量为 100 时，已经是 JPEG 的图片原样返回、不重新压缩：100 是 OpenAI Images 的 output_compression 默认值，客户端把
	// 默认值写出来时不该换来一张更大又重新压缩过的图。只有 OpenAI Images 与 Responses 的 image_generation 工具设；Gemini 与 Chat 照旧按 100 重新压缩
	KeepFullQuality bool
}

// 不在本机转换输出格式时写进请求日志的说明（docs/logging.md “API 请求”一节）
const (
	// imageOutputWebPNote：NB3 要求 webp（只用 Go 标准库，没有 webp 编码）
	imageOutputWebPNote = "webp 不在本机转换（不引入新库），按模型原样返回"
	// imageOutputGIFNote：NB3 要求 gif（只有 OpenAI Images 的 output_format 有这个取值，指动图）
	imageOutputGIFNote = "gif 不在本机转换（模型只输出单张图片），按模型原样返回"
	// imageOutputTransparentJPEGNote：NB3 要求透明背景又要 JPEG（JPEG 没有透明通道，与原项目 v0.4.1 相同）
	imageOutputTransparentJPEGNote = "透明背景不转成 JPEG，按模型原样返回"
	// imageOutputEightKNote：NB3 要求 8K（图片可能几十 MB，转换占内存过多）
	imageOutputEightKNote = "8K 图片不在本机转换，按模型原样返回"
)

// imageOutputIgnoredNote 为模型不在 NB3 范围（含合并目录里查不到、Chat 的旧图片模型）时写了输出格式的说明
func imageOutputIgnoredNote(model string) string {
	return fmt.Sprintf("输出格式只对 Nano Banana 3 这类图片模型在本机转换（%s 不在范围内），按模型原样返回", model)
}

// outputWritten 判断写了任何输出格式
func (options imageRequestOptions) outputWritten() bool {
	return slices.ContainsFunc(options.output, imageOutputRaw.written)
}

// outputFormat 按出现顺序解析各处输出格式（NB3 范围才调用）：每一处都校验，写错返回英文参数错误（不回显客户端的值）；合法的非空值后写的优先
func (options imageRequestOptions) outputFormat() (outputImageFormat, error) {
	var format outputImageFormat
	for _, item := range options.output {
		if item.notObject != "" {
			return outputImageFormat{}, fmt.Errorf("%s must be an object", item.notObject)
		}
		mimeType, err := parseImageOutputMIME(item)
		if err != nil {
			return outputImageFormat{}, err
		}
		if mimeType != "" {
			format.MIME = mimeType
		}
		if item.compressionField == "" {
			continue
		}
		compression, err := parseImageCompression(item.compression, item.compressionField)
		if err != nil {
			return outputImageFormat{}, err
		}
		if compression != nil {
			format.Compression = compression
		}
	}
	return format, nil
}

// parseImageOutputMIME 解析一处输出 MIME 类型原文：没写、空串与 MIME_TYPE_UNSPECIFIED 为 ""；IMAGE_PNG、image/png 为 image/png，
// IMAGE_JPEG、image/jpeg 为 image/jpeg，IMAGE_WEBP、image/webp 在 allowWebP 时为 image/webp（不分大小写）；其他值与不是字符串的写法返回
// 英文参数错误，文案只列字段名与允许的取值、不回显客户端的值（原项目 v0.4.1 回显，客户端的值可能带中转的自动禁用关键词）
func parseImageOutputMIME(item imageOutputRaw) (string, error) {
	if !imageOptionPresent(item.mime) {
		return "", nil
	}
	var text string
	if json.Unmarshal(item.mime, &text) == nil {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "", "mime_type_unspecified":
			return "", nil
		case "image_png", "image/png":
			return "image/png", nil
		case "image_jpeg", "image/jpeg":
			return "image/jpeg", nil
		case "image_webp", "image/webp":
			if item.allowWebP {
				return "image/webp", nil
			}
		}
	}
	allowed := "IMAGE_PNG or IMAGE_JPEG"
	switch {
	case item.allowWebP:
		allowed = "image/png, image/jpeg or image/webp"
	case item.mimeNames:
		allowed = "image/png or image/jpeg"
	}
	return "", fmt.Errorf("%s must be %s", item.mimeField, allowed)
}

// parseImageCompression 解析压缩质量原文：没写为 nil；0～100 的整数（含 85.0 这样整数值的数字）为取值；其他值与不是数字的写法返回英文参数错误
func parseImageCompression(raw json.RawMessage, field string) (*int, error) {
	if !imageOptionPresent(raw) {
		return nil, nil
	}
	var number float64
	if json.Unmarshal(raw, &number) != nil || number != math.Trunc(number) || number < 0 || number > 100 {
		return nil, fmt.Errorf("%s must be between 0 and 100", field)
	}
	value := int(number)
	return &value, nil
}

// imageOutputDecision 按 NB3 范围收下的输出格式与图片设置决定本机转不转换：没要求格式时为 nil；要求 webp、gif、透明背景要 JPEG、尺寸为 8K 时
// 不转换，写一行说明并返回 nil；其他返回要转换的格式
func imageOutputDecision(request *aistudio.GenerateRequest, format outputImageFormat) *outputImageFormat {
	if format.MIME == "" && format.Compression == nil {
		return nil
	}
	var background, size string
	if image := request.Config.ImageConfig; image != nil {
		background, size = image.Background, strings.TrimSpace(image.ImageSize)
	}
	switch {
	case format.MIME == "image/webp":
		request.Notes = append(request.Notes, imageOutputWebPNote)
	case format.MIME == imageMIMEGIF:
		request.Notes = append(request.Notes, imageOutputGIFNote)
	case format.MIME == "image/jpeg" && background == "transparent":
		request.Notes = append(request.Notes, imageOutputTransparentJPEGNote)
	case eightKImageSize(size):
		request.Notes = append(request.Notes, imageOutputEightKNote)
	default:
		return &format
	}
	return nil
}

// imageOptionPresent 判断原文写了值：省略与 null 为没写
func imageOptionPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// imageTask 判断客户端要求了放大或分层 SVG（写错的不算，由 applyImageOptionsFor 报错）
func (options imageRequestOptions) imageTask() bool {
	task, _ := imageTaskValue(options.task)
	return task != ""
}

// writtenFields 返回写了值的字段（说明用，按 imageConfig 里的宽高比、分辨率（只有 Interactions）、背景、任务与 responseFormat.image.background
// 的先后，去重）；都没写时为空
func (options imageRequestOptions) writtenFields() []string {
	var fields []string
	add := func(field string) {
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	if options.notObject {
		add(options.field)
	}
	if imageOptionPresent(options.aspectRatio) {
		add(options.field + ".aspect_ratio")
	}
	if imageOptionPresent(options.imageSize) {
		add(options.field + ".image_size")
	}
	for _, item := range options.background {
		if item.field == options.field && imageOptionPresent(item.raw) {
			add(item.field + ".background")
		}
	}
	if imageOptionPresent(options.task) {
		add(options.field + ".task")
	}
	for _, item := range options.background {
		if item.field != options.field && imageOptionPresent(item.raw) {
			add(item.field + ".background")
		}
	}
	return fields
}

// imageBackgroundValue 解析背景原文：没写、空串与 BACKGROUND_UNSPECIFIED 为 ""；auto、opaque、transparent（不分大小写，可带 BACKGROUND_
// 前缀）为小写取值；其他值与不是字符串的写法 ok 为假（与原项目 v0.4.1 相同，另按枚举零值认 BACKGROUND_UNSPECIFIED）
func imageBackgroundValue(raw json.RawMessage) (string, bool) {
	if !imageOptionPresent(raw) {
		return "", true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false
	}
	switch value := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(text)), "background_"); value {
	case "", "unspecified":
		return "", true
	case "auto", "opaque", "transparent":
		return value, true
	}
	return "", false
}

// imageTaskValue 解析任务原文：没写、空串与 TASK_UNSPECIFIED 为 ""；upscale、svg_layering（不分大小写）为小写取值；其他值与不是字符串的
// 写法 ok 为假（与原项目 v0.4.1 相同）
func imageTaskValue(raw json.RawMessage) (string, bool) {
	if !imageOptionPresent(raw) {
		return "", true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false
	}
	switch value := strings.ToLower(strings.TrimSpace(text)); value {
	case "", "task_unspecified":
		return "", true
	case "upscale", "svg_layering":
		return value, true
	}
	return "", false
}

// imageOptionsIgnoredNote 为模型不在 NB3 范围（含合并目录里查不到）时写进请求日志的说明：fields 为写了值的字段
func imageOptionsIgnoredNote(fields []string, model string) string {
	return fmt.Sprintf("%s 只对 Nano Banana 3 这类图片模型生效（%s 不在范围内），已忽略", strings.Join(fields, "、"), model)
}

// imageConfigOverlapNote 为 Interactions 的 generation_config.image_config 与 response_format 写了不同的宽高比、分辨率时写进请求日志的说明
// （fields 为写得不同的字段）：官方说明两处的字段不重叠时才能一起写，response_format 是现行写法，以它为准
func imageConfigOverlapNote(fields []string) string {
	return fmt.Sprintf("%s 与 %s 写了不同的 %s，按 %s 的发送", interactionImageFormatField, interactionImageConfigField,
		strings.Join(fields, "、"), interactionImageFormatField)
}

// imageModelLookup 返回请求的模型在合并目录里的一行（目录取不到或查不到时 ok 为假），用到时才查
type imageModelLookup func() (model aistudio.Model, ok bool)

// v3 判断模型在 NB3 范围
func (lookup imageModelLookup) v3() bool {
	model, ok := lookup()
	return ok && aistudio.ImageV3Model(model)
}

// imageOutputModel 判断目录行是图片模型：能力码 21，没有视频码 20（NB3 与旧图片模型都算，Omni 与视频模型不算）
func imageOutputModel(model aistudio.Model) bool {
	return model.Capabilities["image_route"] && !model.Capabilities["video_route"]
}

// imageReplyModel 判断目录行的模型是不是用图片回复，只用来决定响应怎么写、/v1/images 能不能一次要几张：imageOutputModel 的都算；只在 Build 通道可用的
// 模型目录行没有路由能力（见 aistudio.ParseBuildModels），看起来与文本模型一样，图片模型按名称认（含 image 或 nano-banana，与 buildOnlyLevelModel 排除
// 图片模型同样只能看名称），其余按不是图片模型，文本模型的响应因此不变。图片设置与工具照旧只看 imageOutputModel：没有目录信息时不知道该怎么换算
func imageReplyModel(model aistudio.Model) bool {
	if imageOutputModel(model) {
		return true
	}
	name := strings.ToLower(model.ID)
	return buildOnlyModel(model) && isTextChatModel(model) && (strings.Contains(name, "image") || strings.Contains(name, "nano-banana"))
}

// noteModelName 返回说明里写的模型名（model、ok 为查到的目录行）：目录 ID；查不到时为请求的名称，末尾的 [1m] 按 applyModelAlias 的去法去掉，
// 模型名解析前后写的说明一致
func noteModelName(model aistudio.Model, ok bool, requested string) string {
	if ok {
		return model.ID
	}
	return strings.TrimSpace(trimOneMillionContext(requested))
}

// applyImageOptions 在 prepareGenerate 之后调用（模型名已解析），按合并目录决定 Gemini 原生与 OpenAI Chat 入口里 NB3 才生效的图片参数（Chat 的见
// applyChatImageConfig，Gemini 的见 applyImageOptionsFor）
func (s *server) applyImageOptions(ctx context.Context, request *aistudio.GenerateRequest, options imageRequestOptions) (*outputImageFormat, error) {
	if options.field == chatImageConfigField {
		return s.applyChatImageConfig(ctx, request, options.chat)
	}
	return applyImageOptionsFor(request, options, func() (aistudio.Model, bool) { return s.requestCatalogModel(ctx, request.Model) })
}

// applyImageOptionsFor 按合并目录决定 Gemini 与 Interactions 里 NB3 才生效的图片参数，lookup 按入口的规则查模型：没写任何新字段时直接返回
// （不查目录、不改请求）；NB3 范围内解析与校验，写错返回英文参数错误（调用方按 400 返回），收下的背景与任务写进 Config.ImageConfig（先复制再改），
// Interactions 的 image_config 里的宽高比与分辨率只补 response_format 没写的那一项；不在范围（含合并目录取不到、查不到这个模型）时不解析、
// 不改请求，写一行请求说明（背景与任务一行、输出格式一行）。返回要在本机转换的输出格式（没要求、不在范围或不转换时为 nil，见 imageOutputDecision）
func applyImageOptionsFor(request *aistudio.GenerateRequest, options imageRequestOptions, lookup imageModelLookup) (*outputImageFormat, error) {
	fields := options.writtenFields()
	output := options.outputWritten()
	if len(fields) == 0 && !output {
		return nil, nil
	}
	model, ok := lookup()
	if !ok || !aistudio.ImageV3Model(model) {
		name := noteModelName(model, ok, request.Model)
		if len(fields) > 0 {
			request.Notes = append(request.Notes, imageOptionsIgnoredNote(fields, name))
		}
		if output {
			request.Notes = append(request.Notes, imageOutputIgnoredNote(name))
		}
		return nil, nil
	}
	if options.notObject {
		return nil, fmt.Errorf("%s must be an object", options.field)
	}
	aspect, valid := chatImageText(options.aspectRatio)
	if !valid {
		return nil, fmt.Errorf("%s.aspect_ratio must be a string", options.field)
	}
	size, valid := chatImageText(options.imageSize)
	if !valid {
		return nil, fmt.Errorf("%s.image_size must be a string", options.field)
	}
	// 每一处都校验；合法的非空值后写的优先（responseFormat.image 只覆盖背景，没写背景时保留 imageConfig 的）
	background := ""
	for _, item := range options.background {
		value, valid := imageBackgroundValue(item.raw)
		if !valid {
			return nil, fmt.Errorf("%s: background must be auto, opaque or transparent", item.field)
		}
		if value != "" {
			background = value
		}
	}
	task, valid := imageTaskValue(options.task)
	if !valid {
		return nil, fmt.Errorf("%s: task must be upscale or svg_layering", options.field)
	}
	format, err := options.outputFormat()
	if err != nil {
		return nil, err
	}
	if aspect != "" || size != "" || background != "" || task != "" {
		// 先复制再改：不动协议层其他地方可能还持有的图片设置
		var image aistudio.ImageConfig
		if request.Config.ImageConfig != nil {
			image = *request.Config.ImageConfig
		}
		var overlap []string
		fill := func(target *string, value string, name string) {
			switch current := strings.TrimSpace(*target); {
			case value == "" || strings.EqualFold(current, value):
			case current == "":
				*target = value
			default:
				overlap = append(overlap, name)
			}
		}
		fill(&image.AspectRatio, aspect, "aspect_ratio")
		fill(&image.ImageSize, size, "image_size")
		if len(overlap) > 0 {
			request.Notes = append(request.Notes, imageConfigOverlapNote(overlap))
		}
		if background != "" {
			image.Background = background
		}
		if task != "" {
			image.Task = task
		}
		image.UpscaleSmallInput = upscaleSmallInput(image, request.Contents)
		request.Config.ImageConfig = &image
		holdImageSignatureNote(request)
	}
	return imageOutputDecision(request, format), nil
}

// upscaleMinPixels、upscaleMinLongSide 为放大到 8K 时输入图片的下限（官方说明：超过 2048 个 32×32 的块，约 210 万像素；或长边不小于 4096）
const (
	upscaleMinPixels   = 2048 * 32 * 32
	upscaleMinLongSide = 4096
)

// upscaleSmallInput 量出放大到 8K 时太小的输入图片（官方说明没有从 1K 直接放大到 8K 的办法，返回 400），返回它们的宽高，没有时为空串：发送时写一行
// 说明，不替客户端换尺寸（见 aistudio.ImageConfig.UpscaleSmallInput）。读不出大小的（文件 ID、地址、HEIC 等）不算
func upscaleSmallInput(image aistudio.ImageConfig, contents []aistudio.Content) string {
	if image.Task != "upscale" || !eightKImageSize(image.ImageSize) {
		return ""
	}
	var small []string
	for _, part := range aistudio.UpscaleImages(contents) {
		if size, ok := inlineImageSize(part); ok && size.X*size.Y <= upscaleMinPixels && max(size.X, size.Y) < upscaleMinLongSide {
			small = append(small, fmt.Sprintf("%dx%d", size.X, size.Y))
		}
	}
	return strings.Join(small, "、")
}

// eightKImageSize 判断客户端写的分辨率是 8K（含 Gemini 的枚举名）
func eightKImageSize(size string) bool {
	size = strings.TrimSpace(size)
	return strings.EqualFold(size, "8K") || size == "IMAGE_SIZE_EIGHT_K"
}

// chatImageSource 为 OpenAI Chat 请求里图片设置的一处写法：field 为字段全名（报错与说明用），raw 为原文
type chatImageSource struct {
	field string
	raw   json.RawMessage
}

// imageSources 按优先级返回写了值的各处图片设置（null 算没写）：image_config、imageConfig、extra_body.google.image_config。后两种是 new-api 的 OpenAI
// 渠道会原样转发的写法：没打开“透传请求体”时它按自己的字段重新拼请求，不认识的 image_config 在那里就丢了。extra_body 或里面的 google 不是对象时
// 当没写：它们还可能装着别的设置，不因此报错
func (request chatRequest) imageSources() []chatImageSource {
	var extra struct {
		Google struct {
			ImageConfig json.RawMessage `json:"image_config"`
		} `json:"google"`
	}
	_ = json.Unmarshal(request.ExtraBody, &extra)
	sources := []chatImageSource{
		{chatImageConfigField, request.ImageConfig},
		{chatImageConfigCamelField, request.ImageConfigCamel},
		{chatImageConfigExtraField, extra.Google.ImageConfig},
	}
	return slices.DeleteFunc(sources, func(source chatImageSource) bool { return !imageOptionPresent(source.raw) })
}

// chatImageConfig 为一处写法的各项原文：一律按原文收下（类型不对的值对其他模型不报错），按合并目录判定之后才解析；其余键忽略。最后三项是 Gemini
// imageConfig 的输出格式写法，image_config 里不认
type chatImageConfig struct {
	AspectRatio              json.RawMessage `json:"aspect_ratio"`
	ImageSize                json.RawMessage `json:"image_size"`
	Background               json.RawMessage `json:"background"`
	Task                     json.RawMessage `json:"task"`
	OutputFormat             json.RawMessage `json:"output_format"`
	OutputCompression        json.RawMessage `json:"output_compression"`
	OutputMIMEType           json.RawMessage `json:"-"`
	OutputCompressionQuality json.RawMessage `json:"-"`
	ImageOutputOptions       json.RawMessage `json:"-"`
}

// chatImageAlias 为 image_config 以外两种写法的各项原文，字段与 chatImageConfig 一一对应，键名已统一成 camelCase
type chatImageAlias struct {
	AspectRatio              json.RawMessage `json:"aspectRatio"`
	ImageSize                json.RawMessage `json:"imageSize"`
	Background               json.RawMessage `json:"background"`
	Task                     json.RawMessage `json:"task"`
	OutputFormat             json.RawMessage `json:"outputFormat"`
	OutputCompression        json.RawMessage `json:"outputCompression"`
	OutputMIMEType           json.RawMessage `json:"outputMimeType"`
	OutputCompressionQuality json.RawMessage `json:"outputCompressionQuality"`
	ImageOutputOptions       json.RawMessage `json:"imageOutputOptions"`
}

// config 解出一处写法的各项原文，不是对象时 ok 为假。image_config 只认 snake_case 键名（与原先相同）；另外两种 snake_case 与 camelCase 都认，
// 键名用 generationConfig 的那一套统一（见 gemini_config_keys.go）
func (source chatImageSource) config() (fields chatImageConfig, ok bool) {
	if source.field == chatImageConfigField {
		err := json.Unmarshal(source.raw, &fields)
		return fields, err == nil
	}
	raw, err := camelizeConfig(source.raw)
	if err != nil {
		return fields, false
	}
	var alias chatImageAlias
	err = json.Unmarshal(raw, &alias)
	return chatImageConfig(alias), err == nil
}

// key 返回一项（snake_case 名）的字段全名，报错用：imageConfig 里按 camelCase 写
func (source chatImageSource) key(name string) string {
	if source.field == chatImageConfigCamelField {
		name = snakeToCamel(name)
	}
	return source.field + "." + name
}

// outputs 返回按 Gemini 写法写的输出格式（image_config 没有这种写法，两处都是没写）
func (source chatImageSource) outputs(fields chatImageConfig) []imageOutputRaw {
	return imageConfigOutputs(source.key, fields.OutputMIMEType, fields.OutputCompressionQuality, fields.ImageOutputOptions)
}

// chatImageValues 为一处写法收下的图片设置，field 为它的字段全名；空着的项为没写
type chatImageValues struct {
	field                          string
	aspect, size, background, task string
	format                         outputImageFormat
}

// values 解析并校验一处写法（只用于 NB3 范围），写错返回英文参数错误（调用方按 400 返回，文案不回显客户端的值）
func (source chatImageSource) values() (chatImageValues, error) {
	values := chatImageValues{field: source.field}
	fields, ok := source.config()
	if !ok {
		return values, fmt.Errorf("%s must be an object", source.field)
	}
	if values.aspect, ok = chatImageText(fields.AspectRatio); !ok {
		return values, fmt.Errorf("%s must be a string", source.key("aspect_ratio"))
	}
	if values.size, ok = chatImageText(fields.ImageSize); !ok {
		return values, fmt.Errorf("%s must be a string", source.key("image_size"))
	}
	values.size = chatImageSize(values.size)
	if values.background, ok = imageBackgroundValue(fields.Background); !ok {
		return values, fmt.Errorf("%s must be auto, opaque or transparent", source.key("background"))
	}
	if values.task, ok = imageTaskValue(fields.Task); !ok {
		return values, fmt.Errorf("%s must be upscale or svg_layering", source.key("task"))
	}
	var err error
	values.format, err = source.outputFormat(fields)
	return values, err
}

// basicValues 取一处写法里不在 NB3 范围的图片模型也认的宽高比与分辨率：不是字符串时不取，auto 按没写（不把这个字样发给不认它的模型），不报错。
// options、output 为写了要丢掉的背景或任务、输出格式
func (source chatImageSource) basicValues() (values chatImageValues, options, output bool) {
	fields, _ := source.config()
	values.field = source.field
	values.aspect, _ = chatImageText(fields.AspectRatio)
	values.size, _ = chatImageText(fields.ImageSize)
	values.size = chatImageSize(values.size)
	if strings.EqualFold(values.size, "auto") {
		values.size = ""
	}
	options = imageOptionPresent(fields.Background) || imageOptionPresent(fields.Task)
	output = imageOptionPresent(fields.OutputFormat) || imageOptionPresent(fields.OutputCompression) ||
		slices.ContainsFunc(source.outputs(fields), imageOutputRaw.written)
	return values, options, output
}

// chatImagePick 从各处写法（按优先级排好）里取一项写了值的第一处，text 返回这一项的文字（空串为没写）；differs 为后面还有写得不同的（不分大小写）。
// 都没写时返回零值
func chatImagePick(values []chatImageValues, text func(chatImageValues) string) (first chatImageValues, differs bool) {
	for _, item := range values {
		switch value := text(item); {
		case value == "":
		case first.field == "":
			first = item
		case !strings.EqualFold(value, text(first)):
			differs = true
		}
	}
	return first, differs
}

// chatImageOptionsIgnoredNote 为不在 NB3 范围的图片模型在 Chat 的图片设置（fields 为写了背景或任务的各处）里写了背景或任务时写进请求日志的说明
// （docs/logging.md “API 请求”一节）
func chatImageOptionsIgnoredNote(fields ...string) string {
	return strings.Join(fields, ".background、task 与 ") + ".background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效"
}

// chatImageConfigNotImageNote 为 Chat 的图片设置（fields 为写了值的各处）发给不是图片模型（含合并目录里查不到、目录取不到）时的说明
func chatImageConfigNotImageNote(model string, fields ...string) string {
	return fmt.Sprintf("%s 只对图片模型生效（%s 不是图片模型），已忽略，发出的请求与没写时相同", strings.Join(fields, "、"), model)
}

// chatImageConflictNote 为同一项在 Chat 的几处图片设置里写得不同时的说明：items 为各项以哪一处为准
func chatImageConflictNote(items []string) string {
	return "图片设置在几处写得不同：" + strings.Join(items, "，")
}

// chatImageText 读取图片设置里一项字符串原文（去掉首尾空白）：省略与 null 为空串；不是字符串时 ok 为假
func chatImageText(raw json.RawMessage) (string, bool) {
	if !imageOptionPresent(raw) {
		return "", true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", false
	}
	return strings.TrimSpace(text), true
}

// chatImageSize 规范 Chat 的 image_size（已去掉首尾空白）：512、1k、2k、4k、8k 不分大小写换成 512、1K、2K、4K、8K；其他写法（auto、768x512
// 等）原样，是否接受由编码层与上游决定（与 Gemini 的 imageSize 相同）
func chatImageSize(size string) string {
	switch upper := strings.ToUpper(size); upper {
	case "512", "1K", "2K", "4K", "8K":
		return upper
	}
	return size
}

// imageOutputFormatName 把 OpenAI 写法的输出格式 png、jpeg、jpg、webp（不分大小写，去掉首尾空白）换成 MIME 类型，空串为没写；其他写法 ok 为假
func imageOutputFormatName(name string) (mimeType string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return "", true
	case "png":
		return "image/png", true
	case "jpeg", "jpg":
		return "image/jpeg", true
	case "webp":
		return "image/webp", true
	}
	return "", false
}

// outputFormat 解析 Chat 一处写法里的输出格式（NB3 范围才调用）：output_format 取 png、jpeg、jpg、webp（见 imageOutputFormatName），省略、null 与
// 空串为没写；output_compression 同 Gemini 的压缩质量。同一处还按 Gemini 写法写了时，以这两项为准。写错返回英文参数错误（不回显客户端的值）
func (source chatImageSource) outputFormat(fields chatImageConfig) (outputImageFormat, error) {
	format, err := imageRequestOptions{output: source.outputs(fields)}.outputFormat()
	if err != nil {
		return outputImageFormat{}, err
	}
	text, valid := chatImageText(fields.OutputFormat)
	var mimeType string
	if valid {
		mimeType, valid = imageOutputFormatName(text)
	}
	if !valid {
		return outputImageFormat{}, fmt.Errorf("%s must be png, jpeg or webp", source.key("output_format"))
	}
	if mimeType != "" {
		format.MIME = mimeType
	}
	compression, err := parseImageCompression(fields.OutputCompression, source.key("output_compression"))
	if err != nil {
		return outputImageFormat{}, err
	}
	if compression != nil {
		format.Compression = compression
	}
	return format, nil
}

// applyChatImageConfig 按合并目录整理 Chat 的图片设置（sources 为写了值的各处，按优先级排好，见 imageSources）：都没写时直接返回（不查目录、不改
// 请求）。
//   - 不是图片模型（没有 image_route、带 video_route，含合并目录取不到、查不到）：不解析、不改请求（图片设置保持 nil，自动工具、包裹、续写、
//     额度用完改用与随机后缀照旧），写一行说明；
//   - 不在 NB3 范围的图片模型：只取宽高比与分辨率（见 basicValues），背景、任务写了值时写一行说明，输出格式写了值时另写一行说明（按模型原样
//     返回），不报错；原文不是对象的一处什么也不取；
//   - NB3 范围：每一处都校验（见 values），写错返回英文参数错误；image_size 为 auto 时原样交给编码层并标上 ChatSizeAuto（所选账户不在 NB3 范围时
//     不发送）。
//
// 写在几处时每一项分别取排在最前、写了值的那一处；后面的写得不同时写一行说明（列出各项以哪一处为准）。
// 模型名带了 NB3 图片后缀（request.Alias 的 ImageAspectRatio、ImageSize，见 applyImageV3Alias）时后缀优先：各处的宽高比、分辨率照常校验，
// 但不覆盖后缀给的那一项（与 Omni 视频后缀优先于 video_config 相同），写得不同也不写说明；宽高比记在 Alias.RequestAspectRatio。
// 取到的值都为空时不建图片设置（NB3 由编码层补默认分辨率）；写进的图片设置标上 FromChat（发送前清空后整个去掉）。返回要在本机转换的输出格式
// （只对 NB3 范围，没要求或不转换时为 nil，见 imageOutputDecision）
func (s *server) applyChatImageConfig(ctx context.Context, request *aistudio.GenerateRequest, sources []chatImageSource) (*outputImageFormat, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	model, ok := s.requestCatalogModel(ctx, request.Model)
	if !ok || !imageOutputModel(model) {
		name := strings.TrimSpace(request.Model)
		if ok {
			name = model.ID
		}
		fields := make([]string, len(sources))
		for index, source := range sources {
			fields[index] = source.field
		}
		request.Notes = append(request.Notes, chatImageConfigNotImageNote(name, fields...))
		return nil, nil
	}
	v3 := aistudio.ImageV3Model(model)
	values := make([]chatImageValues, len(sources))
	var ignored []string
	ignoredOutput := false
	for index, source := range sources {
		if v3 {
			var err error
			if values[index], err = source.values(); err != nil {
				return nil, err
			}
			continue
		}
		var options, output bool
		if values[index], options, output = source.basicValues(); options {
			ignored = append(ignored, source.field)
		}
		ignoredOutput = ignoredOutput || output
	}
	if len(ignored) > 0 {
		request.Notes = append(request.Notes, chatImageOptionsIgnoredNote(ignored...))
	}
	if ignoredOutput {
		request.Notes = append(request.Notes, imageOutputIgnoredNote(model.ID))
	}
	// 模型名的图片后缀优先：后缀给了的那一项不取请求里的（后缀只对 NB3 范围，见 applyImageV3Alias），宽高比另外留下，所选账户没有列出后缀的宽高比时用
	if alias := request.Alias; alias != nil {
		if alias.ImageAspectRatio != "" {
			first, _ := chatImagePick(values, func(item chatImageValues) string { return item.aspect })
			alias.RequestAspectRatio = first.aspect
		}
		for index := range values {
			if alias.ImageAspectRatio != "" {
				values[index].aspect = ""
			}
			if alias.ImageSize != "" {
				values[index].size = ""
			}
		}
	}
	var conflicts []string
	pick := func(name string, text func(chatImageValues) string) chatImageValues {
		first, differs := chatImagePick(values, text)
		if differs {
			conflicts = append(conflicts, name+" 以 "+first.field+" 为准")
		}
		return first
	}
	aspect := pick("aspect_ratio", func(item chatImageValues) string { return item.aspect }).aspect
	size := pick("image_size", func(item chatImageValues) string { return item.size }).size
	background := pick("background", func(item chatImageValues) string { return item.background }).background
	task := pick("task", func(item chatImageValues) string { return item.task }).task
	format := outputImageFormat{
		MIME: pick("output_format", func(item chatImageValues) string { return item.format.MIME }).format.MIME,
		Compression: pick("output_compression", func(item chatImageValues) string {
			if item.format.Compression == nil {
				return ""
			}
			return strconv.Itoa(*item.format.Compression)
		}).format.Compression,
	}
	if len(conflicts) > 0 {
		request.Notes = append(request.Notes, chatImageConflictNote(conflicts))
	}
	if aspect != "" || size != "" || background != "" || task != "" {
		// 先复制再改（Chat 的 generationConfig 不建图片设置，这里通常是新建）
		var image aistudio.ImageConfig
		if request.Config.ImageConfig != nil {
			image = *request.Config.ImageConfig
		}
		if aspect != "" {
			image.AspectRatio = aspect
		}
		if size != "" {
			image.ImageSize = size
			image.ChatSizeAuto = v3 && strings.EqualFold(size, "auto")
		}
		if background != "" {
			image.Background = background
		}
		if task != "" {
			image.Task = task
		}
		image.FromChat = true
		image.UpscaleSmallInput = upscaleSmallInput(image, request.Contents)
		request.Config.ImageConfig = &image
		holdImageSignatureNote(request)
	}
	return imageOutputDecision(request, format), nil
}

// requestCatalogModel 按合并目录（别名目录，见 aliasCatalogFor）解析请求模型，long-、full- 前缀与后缀写法同 resolveRequestPrefixes；
// 解析不到时再按目录别名（capability_options.aliases，见 catalogAliasModel）查：NB3 若有不含原名的目录别名，客户端用别名请求时生成服务按
// 别名换成正式 ID（aistudio.AccountPool.CanonicalModelIDIn）照常按 NB3 生成，这里也要认出来，背景与任务才生效、写错才报错。
// 目录取不到或都查不到时 ok 为假（按“不在 NB3 范围”处理）。aliasCatalogFor 在 applyModelAlias 里刚调过，这里命中同一份快照。
// 按它决定图片参数的只有 Gemini 原生与 OpenAI Chat 入口，NB3 带图片后缀的名称在这两个入口按 NB3 生成，这里同样认出（不像 openAIImageModel、
// anthropic.go 那样排除 alias.imageSuffixed()；Interactions 不认图片后缀，用 openAIImageModel），参考图角色、背景与任务才与生成一致
func (s *server) requestCatalogModel(ctx context.Context, name string) (aistudio.Model, bool) {
	models, err := s.aliasCatalogFor(ctx, name)
	if err != nil {
		return aistudio.Model{}, false
	}
	if model, _, _, _, _, ok := resolveRequestPrefixes(models, name); ok {
		return model, true
	}
	return catalogAliasModel(models, name)
}

// catalogAliasModel 按目录别名找模型：去掉首尾空白与 models/ 后，返回第一个 capability_options.aliases 含这个名称的目录行（与
// lookupPublicModelIn 的目录别名一步相同；不剥后缀、不认 long-、full- 前缀，与生成服务按别名换正式 ID 时一样只认原样的别名）
func catalogAliasModel(models []aistudio.Model, name string) (aistudio.Model, bool) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "models/")
	if name == "" {
		return aistudio.Model{}, false
	}
	for _, model := range models {
		if slices.Contains(model.CapabilityOptions["aliases"], name) {
			return model, true
		}
	}
	return aistudio.Model{}, false
}

// 参考图角色（Part.ImageReferenceType）的取值
const (
	imageReferenceBase    = "base_image"
	imageReferenceMask    = "mask"
	imageReferenceInvalid = "invalid"
)

// imageEditMaskInstruction 为原项目 v0.4.1 图片编辑接口里遮罩的说明（原文照搬）；参考图角色为 mask 时把其中的 "for the first image" 换成
// "for the base image"（与原项目相同，见 imageMaskInstruction）。/v1/images/edits 的遮罩：NB3 范围按角色，其他图片模型用这一句原文
const imageEditMaskInstruction = "The previous image is an edit mask for the first image: white pixels mark the area to edit and black pixels mark the area to keep. Apply the following edit only inside the white area and keep everything else unchanged."

// imageBaseInstruction、imageMaskInstruction 为 NB3 范围在参考图角色为 base_image、mask 的图片后紧跟的说明（原项目 v0.4.1 原文）。放大与分层 SVG
// 任务真的发送时生成服务按原文认出它们、不发角色与遮罩（见 aistudio 的 prepareImageTask）
const (
	imageBaseInstruction = aistudio.ImageBaseReferenceText
	imageMaskInstruction = aistudio.ImageMaskReferenceText
)

// imageReferenceField 为一个入口里参考图角色的字段名：block 为图片上的字段（报错用，接在图片的位置后面），role 为角色（说明用）
type imageReferenceField struct{ block, role string }

// geminiImageReference 为 Gemini 原生 part 上的 imageMetadata，interactionImageReference 为 Interactions 图片内容块的 annotations
var (
	geminiImageReference      = imageReferenceField{block: "imageMetadata", role: "imageMetadata.referenceType"}
	interactionImageReference = imageReferenceField{block: "annotations", role: "annotations.reference_type"}
)

// modelTurnNote 为 NB3 范围的请求在 model 消息里的图片写了参考图角色时的说明（docs/logging.md “API 请求”一节）
func (field imageReferenceField) modelTurnNote() string {
	return field.role + " 只对用户消息里的图片生效，model 消息里的已忽略"
}

// baseOnlyNote 为 NB3 范围的请求有一轮只标了底图、没有标遮罩时的说明（docs/logging.md “API 请求”一节）
func (field imageReferenceField) baseOnlyNote() string {
	return field.role + " 有一轮只标了底图、没有标遮罩：官方说明这样返回 400，本服务只用一句文字说明底图，照原样发送"
}

// checkTurn 按官方说明核对一轮用户消息（contents 的一项）里参考图角色的张数，不对时返回英文参数错误：底图、遮罩各最多一张；有遮罩、另有两张以上
// 图片时要标出底图，否则看不出遮罩是哪一张的。baseOnly 为只标了底图、没有标遮罩：官方说明返回 400，但这里的角色只是图片后的一句说明（发往上游的
// 请求里没有角色字段），照发也能用，由调用方写一行说明。
//
// 官方说明出自公开 API，AI Studio 网页协议有没有角色字段没有证实。只有遮罩、另外最多一张图片时不用标底图（没有别的图片时改的是上一轮的图）。
// 工具结果里取出的图片与看不出类型的文件不算另外的图片：宁可照发，不误拒
func (field imageReferenceField) checkTurn(content aistudio.Content) (baseOnly bool, err error) {
	marked := make(map[string]string, 2)
	others := 0
	for _, part := range content.Parts {
		reference := part.ImageReferenceType
		if reference == "" {
			if imageInputPart(part) && !part.FromToolResult {
				others++
			}
			continue
		}
		if first, ok := marked[reference]; ok {
			return false, fmt.Errorf("%s.%s: only one %s is allowed per turn, and %s is already marked as %s",
				part.ImageReferencePath, field.block, reference, first, reference)
		}
		marked[reference] = part.ImageReferencePath
	}
	mask, base := marked[imageReferenceMask], marked[imageReferenceBase]
	if mask != "" && base == "" && others >= 2 {
		return false, fmt.Errorf("%s.%s: when a turn has a mask and two or more other images, one of those images must be marked as %s",
			mask, field.block, imageReferenceBase)
	}
	return base != "" && mask == "", nil
}

// imageInputPart 判断一个输入 part 是图片（内联或文件，按类型看）；没写类型、看不出来的文件不算，外部地址只有 YouTube 视频
func imageInputPart(part aistudio.Part) bool {
	mimeType := ""
	switch {
	case part.InlineData != nil:
		mimeType = part.InlineData.MIME
	case part.File != nil:
		mimeType = part.File.MIME
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/")
}

// imageReferenceType 读取 Gemini part 的参考图角色原文：imageMetadata（没写或为 null 时看 image_metadata）里的 referenceType（没写或为 null 时看
// reference_type）。没写、null、空串与 REFERENCE_TYPE_UNSPECIFIED 为 ""；BASE_IMAGE、MASK（不分大小写，去掉首尾空白）为 base_image、mask；
// imageMetadata 不是对象、referenceType 不是字符串或是别的值为 invalid（与原项目 v0.4.1 相同的取值，原项目在解析时对所有模型报错，这里只记下，
// 由 applyImageReferences 只对 NB3 范围报错）
func (p geminiPart) imageReferenceType() string {
	metadata := p.ImageMetadata
	if !imageOptionPresent(metadata) {
		metadata = p.ImageMetadataSnake
	}
	if !imageOptionPresent(metadata) {
		return ""
	}
	var fields struct {
		ReferenceType      json.RawMessage `json:"referenceType"`
		ReferenceTypeSnake json.RawMessage `json:"reference_type"`
	}
	if json.Unmarshal(metadata, &fields) != nil {
		return imageReferenceInvalid
	}
	raw := fields.ReferenceType
	if !imageOptionPresent(raw) {
		raw = fields.ReferenceTypeSnake
	}
	if !imageOptionPresent(raw) {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return imageReferenceInvalid
	}
	switch value := strings.ToLower(strings.TrimSpace(text)); value {
	case "", "reference_type_unspecified":
		return ""
	case imageReferenceBase, imageReferenceMask:
		return value
	}
	return imageReferenceInvalid
}

// imageReferencePart 给 mapGeminiParts 转换出的图片或文件 part 记下客户端写的参考图角色与它在 parts 里的下标 index（toGenerateRequest 再补上
// 消息下标）；没写角色时原样返回
func imageReferencePart(part aistudio.Part, source geminiPart, index int) aistudio.Part {
	if reference := source.imageReferenceType(); reference != "" {
		part.ImageReferenceType, part.ImageReferencePath = reference, fmt.Sprintf("parts[%d]", index)
	}
	return part
}

// withImageReference 把 source 的参考图角色与位置带到替换它的媒体 part 上（恢复媒体链接时恢复出的内联图片，见 restoreMediaLinks）
func withImageReference(part aistudio.Part, source aistudio.Part) aistudio.Part {
	part.ImageReferenceType, part.ImageReferencePath = source.ImageReferenceType, source.ImageReferencePath
	return part
}

// contentHasImageReference 判断一条消息里有图片写了参考图角色
func contentHasImageReference(content aistudio.Content) bool {
	return slices.ContainsFunc(content.Parts, func(part aistudio.Part) bool { return part.ImageReferenceType != "" })
}

// applyImageReferences 按合并目录决定 Gemini 原生请求里图片的参考图角色（见 applyImageReferencesFor）。在模型名解析（prepareGenerate）之前查：
// 末尾的 [1m]、long-、full- 前缀与目录别名由 requestCatalogModel 解析，与生成时看到的是同一个模型
func (s *server) applyImageReferences(ctx context.Context, request *aistudio.GenerateRequest, task bool) error {
	return applyImageReferencesFor(request, geminiImageReference, task, func() (aistudio.Model, bool) { return s.requestCatalogModel(ctx, request.Model) })
}

// applyImageReferencesFor 按合并目录决定请求里图片的参考图角色（Part.ImageReferenceType，见 mapGeminiParts），field 为入口里的字段名，lookup 按入口的
// 规则查模型。Gemini 原生在 toGenerateRequest 之后、恢复媒体链接之前调用（生成与 countTokens 共用 handleGeminiAction 里的这一处），按客户端写的
// 原样决定，报不报错、写不写说明不受之后恢复媒体链接（文件在不在、同一条消息里有没有这张图的链接文本）、模型历史 SVG 改写与去掉模型消息里媒体的
// 影响；Interactions 在 handleInteraction 里调用。没有任何图片写了角色时直接返回（不查目录、不改请求）。
//   - NB3 范围：用户消息（不是 model 消息；带函数结果、整理后为 tool 角色的同样算）里写错的返回英文参数错误
//     contents[I].parts[J].imageMetadata: reference_type must be base_image or mask（Interactions 为 input[I].content[J].annotations: …；I、J 为
//     客户端请求里的下标，不回显客户端的值），调用方按 400 返回、请求不变；都写对时再逐轮核对张数（checkTurn，历史里的轮次同样），不对的同样 400，
//     只标了底图的写一行请求说明；写对的（base_image、mask）留在 part 上，随恢复媒体链接与整理分轮带到最终的图片上，由 insertImageReferences 在
//     图片后插说明；model 消息里的不插、不报错，写一行请求说明；
//   - task 为客户端要求放大或分层 SVG：不核对张数、不写只标了底图的说明，这两种任务真的发送时角色与遮罩本来就不发（见 aistudio 的 prepareImageTask）；
//   - 不在 NB3 范围（含合并目录取不到、查不到这个模型）：不插、不报错（写错的也一样），写一行请求说明，发出的请求与没写时相同。
//
// 改写时复制 Contents 与消息的 Parts，不改调用方持有的切片；返回 nil 时只剩 NB3 范围用户消息里写对的角色与位置
func applyImageReferencesFor(request *aistudio.GenerateRequest, field imageReferenceField, task bool, lookup imageModelLookup) error {
	if !slices.ContainsFunc(request.Contents, contentHasImageReference) {
		return nil
	}
	model, ok := lookup()
	v3 := ok && aistudio.ImageV3Model(model)
	contents := slices.Clone(request.Contents)
	modelTurn, baseOnly := false, false
	for index, content := range contents {
		if !contentHasImageReference(content) {
			continue
		}
		user := content.Role != aistudio.RoleAssistant
		parts := slices.Clone(content.Parts)
		for partIndex := range parts {
			part := &parts[partIndex]
			switch {
			case part.ImageReferenceType == "" || !v3:
			case !user:
				modelTurn = true
			case part.ImageReferenceType == imageReferenceInvalid:
				return fmt.Errorf("%s.%s: reference_type must be base_image or mask", part.ImageReferencePath, field.block)
			default:
				continue
			}
			part.ImageReferenceType, part.ImageReferencePath = "", ""
		}
		contents[index].Parts = parts
	}
	if !task {
		// 到这里只剩 NB3 范围用户消息里写对的角色
		for _, content := range contents {
			only, err := field.checkTurn(content)
			if err != nil {
				return err
			}
			baseOnly = baseOnly || only
		}
	}
	if !v3 {
		request.Notes = append(request.Notes, imageOptionsIgnoredNote([]string{field.role}, noteModelName(model, ok, request.Model)))
	}
	if modelTurn {
		request.Notes = append(request.Notes, field.modelTurnNote())
	}
	if baseOnly {
		request.Notes = append(request.Notes, field.baseOnlyNote())
	}
	request.Contents = contents
	return nil
}

// insertImageReferences 给 applyImageReferencesFor 留下的参考图角色插说明。Gemini 原生在整理分轮之后调用（生成在 prepareGenerate 之后、countTokens 在
// normalizeTurns 之后，两处调用这同一个函数，计数与实际发送的内容一致），Interactions 见 handleInteraction。用户消息（不是 model 消息，含 tool
// 角色）里角色为 base_image、mask 的图片（内联、文件或外部地址）后面紧跟一段英文说明（imageBaseInstruction、imageMaskInstruction，原项目 v0.4.1
// 原文）；恢复媒体链接时没能恢复、改成链接文本或去掉的图片不带角色，不插说明。返回的历史里不再有角色与位置（这两个字段不交给生成服务）；没有要插的
// 时原样返回传入的切片，插入时复制 Contents 与改动的消息的 Parts
func insertImageReferences(contents []aistudio.Content) []aistudio.Content {
	if !slices.ContainsFunc(contents, contentHasImageReference) {
		return contents
	}
	contents = slices.Clone(contents)
	for index, content := range contents {
		if !contentHasImageReference(content) {
			continue
		}
		parts := make([]aistudio.Part, 0, len(content.Parts)+1)
		for _, part := range content.Parts {
			reference := part.ImageReferenceType
			part.ImageReferenceType, part.ImageReferencePath = "", ""
			parts = append(parts, part)
			switch {
			case content.Role == aistudio.RoleAssistant || part.InlineData == nil && part.File == nil && part.ExternalMedia == nil:
			case reference == imageReferenceBase:
				parts = append(parts, aistudio.Part{Text: imageBaseInstruction})
			case reference == imageReferenceMask:
				parts = append(parts, aistudio.Part{Text: imageMaskInstruction})
			}
		}
		contents[index].Parts = parts
	}
	return contents
}

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Images（/v1/images/generations 与 /v1/images/edits）与 Responses 的 image_generation 工具（见 responses_image.go）的图片设置在 NB3 范围
// （aistudio.ImageV3Model）的映射。其他模型照旧由 openAIImageConfig 处理，background、output_compression 等字段忽略，发出的请求不变：
//
//	size                宽高比与其他模型相同；分辨率按面积取最接近的一档，选到 1K 时也明确写 1K（NB3 不写尺寸时按目录默认的 2K 出图），目录列出
//	                    8K 时可以选到 8K，更接近 512 时按 1K 并写一行说明（NB3 不支持 512，见 aistudio.ImageV3Size512Note）；auto 与省略不指定
//	quality             low、standard 为 1K，medium、hd 为 2K，high、xhigh 为 4K，max 为 8K（目录没有列出 8K 时按 4K 并写一行说明）；写了时优先于 size
//	background          auto、opaque、transparent，发给上游
//	output_format       png、jpeg（也收 jpg）在本机转换（见 image_convert.go），svg 按分层 SVG 任务（svg_layering）发送；webp、gif 模型不输出、
//	                    本机也不转换，按模型原样返回并写一行说明
//	output_compression  0～100，同 Chat 的 image_config.output_compression：只用于 JPEG；100（OpenAI 的默认值）时已经是 JPEG 的图片不重新压缩
//
// 写错时 400（OpenAI 格式，文案不回显客户端的值）。官方说明出自公开 API，AI Studio 网页协议是否同样处理没有证实

// openAIImageFields 为 OpenAI Images 请求里的图片设置。background、outputCompression 按原文收下：其他模型写了类型不对的值也照旧忽略、不报错
type openAIImageFields struct {
	size, quality     string
	background        json.RawMessage
	outputFormat      string
	outputCompression json.RawMessage
	// smallInputs 只有图片编辑设：输入图片都在 1K 以内，没写 size 与 quality 时不指定分辨率（见 openai_image_edits.go）
	smallInputs bool
}

const (
	// imageMIMESVG 为分层 SVG 的 MIME；imageMIMEGIF 只用来认出 output_format 为 gif 的请求
	imageMIMESVG = "image/svg+xml"
	imageMIMEGIF = "image/gif"
	// imageTaskSVG 为分层 SVG 任务
	imageTaskSVG = "svg_layering"
)

// imageQualityMaxNote 为 NB3 的 quality 为 max、模型目录却没有列出 8K 时写进请求日志的说明（docs/logging.md “API 请求”一节）
const imageQualityMaxNote = "图片 quality max 对应 8K，模型目录没有列出 8K，按 4K 发送"

// imageSVGMissingNote 为要求了 output_format svg、回复里却没有 SVG 时写进排查记录与运行日志的说明（docs/logging.md “API 请求”一节）：
// 官方说明 SVG 可能缺，这时仍有 PNG 预览；任务按所选账户与通道没有发送时（另有说明）同样没有 SVG
const imageSVGMissingNote = "要求了 output_format svg，回复里没有 SVG，按模型给的图片返回（响应的 output_format 为实际格式）"

// openAIImageModel 按合并目录解析 OpenAI Images 与 Interactions 请求的模型（见 openAICatalogModel），目录别名只认 NB3 范围的：其他模型的别名照旧按
// 没有这个模型处理，发出的请求不变
func (s *server) openAIImageModel(ctx context.Context, name string) (aistudio.Model, bool) {
	model, alias, ok := s.openAICatalogModel(ctx, name)
	return model, ok && (!alias || aistudio.ImageV3Model(model))
}

// openAICatalogModel 按合并目录解析不认图片后缀的入口（OpenAI Images、Interactions、Responses）的模型，alias 为真表示名称是目录别名（生成服务会
// 换成正式 ID，见 requestCatalogModel）。目录取不到或没有这个模型时 ok 为假；只按 NB3 图片后缀才解析得到的名称同样（这几个入口原样转发这类名称）
func (s *server) openAICatalogModel(ctx context.Context, name string) (model aistudio.Model, alias bool, ok bool) {
	models, err := s.aliasCatalogFor(ctx, name)
	if err != nil {
		return aistudio.Model{}, false, false
	}
	if model, options, _, _, ok := resolveLongRequestModel(models, name); ok {
		return model, false, !options.imageSuffixed()
	}
	model, ok = catalogAliasModel(models, name)
	return model, true, ok
}

// applyOpenAIImageV3 把 OpenAI Images 的图片设置写进 NB3 范围模型的请求（图片设置与请求说明，见文件开头），返回要在本机转换的输出格式（没要求、
// 不转换或要求 SVG 时为 nil）。写错时返回英文参数错误，请求不变。什么都没写（size、quality 为 auto 也算）时不建图片设置，与原先相同
func applyOpenAIImageV3(request *aistudio.GenerateRequest, model aistudio.Model, fields openAIImageFields) (*outputImageFormat, error) {
	image, notes, err := openAIImageV3Config(fields.size, fields.quality, model)
	if err != nil {
		return nil, err
	}
	background, valid := imageBackgroundValue(fields.background)
	if !valid {
		return nil, errors.New("background must be auto, opaque or transparent")
	}
	format, err := openAIImageV3Format(fields.outputFormat, fields.outputCompression)
	if err != nil {
		return nil, err
	}
	image.Background = background
	svg := format.MIME == imageMIMESVG
	if svg {
		// 分层 SVG 的预览照旧按默认分辨率：官方说明这个任务省略尺寸时是 2K，不随输入图片的大小
		image.Task = imageTaskSVG
	} else if fields.smallInputs && image.ImageSize == "" {
		// 所选账户的目录行不在 NB3 范围时不把 auto 字样发出去，见 prepareImageConfigForAccount
		image.ImageSize, image.ChatSizeAuto = "auto", true
	}
	if image != (aistudio.ImageConfig{}) {
		request.Config.ImageConfig = &image
	}
	request.Notes = append(request.Notes, notes...)
	if svg {
		return nil, nil
	}
	return imageOutputDecision(request, format), nil
}

// openAIImageV3Config 把 size 与 quality 换成 NB3 范围的宽高比与分辨率（见文件开头），返回要写进请求日志的说明
func openAIImageV3Config(size string, quality string, model aistudio.Model) (aistudio.ImageConfig, []string, error) {
	var image aistudio.ImageConfig
	var notes []string
	size = strings.ToLower(strings.TrimSpace(size))
	nearest := ""
	if size != "" && size != "auto" {
		width, height, ok := parseImageSize(size)
		if !ok {
			return image, nil, errOpenAIImageSize
		}
		ratio, exact := openAIImageRatio(size, width, height, model.CapabilityOptions)
		if image.AspectRatio = ratio; !exact {
			notes = append(notes, imageSizeRatioNote(size, ratio))
		}
		nearest = nearestImageResolution(width, height, imageV3Resolutions(model))
	}
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "", "auto":
		switch image.ImageSize = nearest; nearest {
		case "", "1K":
		case "512":
			image.ImageSize = "1K"
			notes = append(notes, aistudio.ImageV3Size512Note)
		default:
			notes = append(notes, imageSizeResolutionNote(size, nearest))
		}
	case "low", "standard":
		image.ImageSize = "1K"
	case "medium", "hd":
		image.ImageSize = "2K"
	case "high", "xhigh":
		image.ImageSize = "4K"
	case "max":
		if image.ImageSize = "8K"; !model.ImageEightK {
			image.ImageSize = "4K"
			notes = append(notes, imageQualityMaxNote)
		}
	default:
		return aistudio.ImageConfig{}, nil, errors.New("quality must be auto, low, medium, high, xhigh or max")
	}
	return image, notes, nil
}

// imageV3Resolutions 返回按 size 选档时 NB3 范围模型的候选分辨率：目录 image_output_resolutions 列出的（没有列出时取官方说明的 1K、2K、4K），
// 目录列出 8K 时加上 8K（不在 image_output_resolutions 里，见 Model.ImageEightK）；512 总在候选里，选到时按 1K 发送并写说明
func imageV3Resolutions(model aistudio.Model) []string {
	resolutions := model.CapabilityOptions["image_output_resolutions"]
	if len(resolutions) == 0 {
		resolutions = []string{"1K", "2K", "4K"}
	}
	resolutions = append(slices.Clone(resolutions), "512")
	if model.ImageEightK {
		resolutions = append(resolutions, "8K")
	}
	return resolutions
}

// nearestImageResolution 按面积（取对数比较）返回 resolutions 里最接近 width×height 的一档，读不出时为空串
func nearestImageResolution(width int, height int, resolutions []string) string {
	area := math.Log(float64(width) * float64(height))
	return aistudio.NearestOption(area, resolutions, func(option string) (float64, bool) {
		edge, ok := imageResolutionEdges[option]
		return math.Log(edge * edge), ok
	})
}

// openAIImageV3Format 解析 output_format 与 output_compression：svg、gif 之外与 Chat 的写法相同（见 imageOutputFormatName），省略、null 与空串为
// 没写。写错返回英文参数错误
func openAIImageV3Format(name string, compression json.RawMessage) (outputImageFormat, error) {
	format := outputImageFormat{KeepFullQuality: true}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "svg":
		format.MIME = imageMIMESVG
	case "gif":
		format.MIME = imageMIMEGIF
	default:
		mimeType, valid := imageOutputFormatName(name)
		if !valid {
			return outputImageFormat{}, errors.New("output_format must be png, jpeg, webp, gif or svg")
		}
		format.MIME = mimeType
	}
	quality, err := parseImageCompression(compression, "output_compression")
	if err != nil {
		return outputImageFormat{}, err
	}
	format.Compression = quality
	return format, nil
}

// openAIImageSVGRequested 判断请求按分层 SVG 任务发送（output_format 为 svg，见 applyOpenAIImageV3）
func openAIImageSVGRequested(request aistudio.GenerateRequest) bool {
	image := request.Config.ImageConfig
	return image != nil && image.Task == imageTaskSVG
}

// svgMedia 判断一项输出是 SVG
func svgMedia(media aistudio.Media) bool {
	return imageBaseMIME(media.MIME) == imageMIMESVG
}

// svgMediaFirst 把 SVG 排到前面、其余保持顺序，不改动传入的切片：官方说明分层 SVG 的回复先 SVG、后 PNG 预览，网页协议的顺序没有证实；只读第一张
// 图片的客户端据此拿到 SVG
func svgMediaFirst(media []aistudio.Media) []aistudio.Media {
	var svg, others []aistudio.Media
	for _, item := range media {
		if svgMedia(item) {
			svg = append(svg, item)
		} else {
			others = append(others, item)
		}
	}
	return append(svg, others...)
}

// reportImageSVGMissing 把“要求了 SVG、回复里没有”写进排查记录与运行日志（WARN，带请求 ID）。事件已经读完，不能再写请求说明；请求照常成功，
// 不写请求日志的错误列（那会按失败记）
func reportImageSVGMissing(ctx context.Context) {
	requestID := ""
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		requestID = metadata.id()
	}
	aistudio.TraceFromContext(ctx).Note(imageSVGMissingNote)
	slog.Warn(imageSVGMissingNote, "request_id", requestID)
}

// 按 size 换成最接近的宽高比、分辨率时写进请求日志的说明（docs/logging.md “API 请求”一节），所有模型共用
func imageSizeRatioNote(size string, ratio string) string {
	return fmt.Sprintf("图片 size %s 按最接近的宽高比 %s 发送（不缩放、不裁切）", size, ratio)
}

func imageSizeResolutionNote(size string, resolution string) string {
	return fmt.Sprintf("图片 size %s 按最接近的分辨率 %s 发送", size, resolution)
}

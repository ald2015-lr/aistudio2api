package aistudio

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ImageV3Model 判断模型属于“NB3 范围”（gemini-nano-banana-3 这一代图片模型）：图片模型（能力码 21，且不带视频码 20），并且目录给出的
// 默认分辨率（field 91）在 2K 及以上，或能指定背景（能力码 102）。新的默认分辨率、auto 省略、背景、任务、本机格式转换、参考图角色、
// 图片模型名后缀、“不带能力码 64 时不发最大输出”、不发结构化输出只对这类模型生效。
// 默认 1K 的图片模型即使带了 field 91，默认分辨率与原先相同，不算在内（例如 nano-banana-2.1 带 field 91=1 也不受影响）；
// 判断只看目录：编码层按选中账户自己的目录行，协议层按各账户合并后的目录（能力码取或、默认分辨率取较大档）
func ImageV3Model(model Model) bool {
	caps := model.Capabilities
	return caps["image_route"] && !caps["video_route"] &&
		(imageSizeRank(model.ImageDefaultSize) >= imageSizeRank("2K") || caps["capability_code_102"])
}

// imageSizeRank 返回图片分辨率的档位（512 < 1K < 2K < 4K < 8K），空串与其他写法为 0
func imageSizeRank(size string) int {
	switch size {
	case "512":
		return 1
	case "1K":
		return 2
	case "2K":
		return 3
	case "4K":
		return 4
	case "8K":
		return 5
	}
	return 0
}

// largerImageSize 返回两个分辨率中较大的一档（合并多个账户的目录用）；档位相同时取字符串较大者，结果与先后顺序无关
func largerImageSize(left string, right string) string {
	leftRank, rightRank := imageSizeRank(left), imageSizeRank(right)
	if rightRank > leftRank || rightRank == leftRank && right > left {
		return right
	}
	return left
}

// CatalogAspectRatio 判断 ratio（如 16:9）是模型目录宽高比编号表（图片 field 76 与视频选项共用，见 aspectRatios）里的取值：协议层按它认
// NB3 图片模型名的宽高比后缀（-16x9、-21x9、-1x8 等，见 api 的 stripImageSuffix）。认出来的后缀生不生效另看 ImageV3AspectRatio
func CatalogAspectRatio(ratio string) bool {
	for _, known := range aspectRatios {
		if known == ratio {
			return true
		}
	}
	return false
}

// imageV3AspectRatios 为官方 API 参考列出的 14 种宽高比（目录编号表里只有 9:21 不在内）
var imageV3AspectRatios = []string{
	"1:1", "1:4", "4:1", "1:8", "8:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9",
}

// ImageV3AspectRatio 判断模型名后缀给的宽高比 ratio 能不能给 NB3 范围的 model 用：目录行列出了宽高比（image_aspect_ratios，field 76）时按目录，
// 没有列出时按官方说明的 14 种。官方说明（Google Cloud 的公开 API 文档）没有列出的宽高比返回 400、可以写在提示词里；AI Studio 网页协议是否同样
// 拒绝没有证实。只管后缀：客户端在请求参数里写的宽高比照旧原样发送
func ImageV3AspectRatio(model Model, ratio string) bool {
	ratios := model.CapabilityOptions["image_aspect_ratios"]
	if len(ratios) == 0 {
		ratios = imageV3AspectRatios
	}
	return slices.Contains(ratios, ratio)
}

// ImageAspectSuffix 返回宽高比在模型名里的后缀写法（16:9 为 -16x9），说明用
func ImageAspectSuffix(ratio string) string {
	return "-" + strings.Replace(ratio, ":", "x", 1)
}

// 选中账户的目录行让本次发送偏离客户端要求时写进该请求管理日志的说明（docs/logging.md “API 请求”一节）
const (
	// nb3MaxOutputNotSentNote：NB3 范围的模型目录没有能力码 64，客户端给的最大输出不发送（与官网相同）
	nb3MaxOutputNotSentNote = "模型目录不设输出上限（没有能力码 64），客户端的最大输出未发送"
	// imageMaxOutputFallbackNote：不在 NB3 范围的图片模型目录既没有输出上限也没有能力码 64、客户端也没给最大输出，原先在本地报错，
	// 现在不发最大输出（见 imageMaxOutputFallback）
	imageMaxOutputFallbackNote = "模型目录没有输出上限也没有能力码 64，客户端也没给最大输出，最大输出未发送（原先在本地报错）"
	// imageInteractionConfigIgnoredNote：图片模型的目录行带 field 79（Interaction 配置），按 GenerateContent 发送（见 interactionConfig.ignoredForImage）
	imageInteractionConfigIgnoredNote = "模型目录给这个图片模型标了 Interaction 配置（field 79），本服务按 GenerateContent 发送"
)

// nb3Notes 返回按选中账户的目录行整理这次请求时要写进管理日志的说明（Client.Generate 在选中账户、确定通道之后逐条报告）：
// NB3 范围不发客户端的最大输出、图片模型最大输出兜底生效、图片模型的 field 79 被忽略。其他模型、其他情形返回空
func nb3Notes(request GenerateRequest, entry modelEntry) []string {
	defaults := entry.defaults
	var notes []string
	if defaults.NoMaxOutputTokens && request.Config.MaxOutputTokens != nil {
		notes = append(notes, nb3MaxOutputNotSentNote)
	}
	// 与编码时同一判断（编码前同样先按最大输出下限调整，见 EncodeGenerateContentRequest、EncodeBuildGenerateRequest）
	if imageMaxOutputFallback(applyOutputFloor(request.Config, request.MinOutputTokens, defaults.MaxOutputTokens), defaults) {
		notes = append(notes, imageMaxOutputFallbackNote)
	}
	if defaults.InteractionConfigIgnored {
		notes = append(notes, imageInteractionConfigIgnoredNote)
	}
	return notes
}

// ImageV3Size512Note 为 NB3 范围的请求要求 512 分辨率、改按 1K 发送时写进请求日志的说明（docs/logging.md “API 请求”一节）：官方说明
// Nano Banana 3 不支持 512，最小为 1K。说的是公开 API，没有写明会怎么报错；AI Studio 网页协议是否同样不收没有证实，所以改成能收的一档照常发送。
// 目录行的分辨率列表里有 512 时同样改，以官方说明为准。各入口在选中账户之后由 prepareImageConfigForAccount 统一改；OpenAI Images 与 Responses 的
// image_generation 工具按 size 选档时在协议层就改（见 api 的 openAIImageV3Config）
const ImageV3Size512Note = "Nano Banana 3 不支持 512 分辨率（官方说明），按最小的 1K 发送"

// imageSize512 判断客户端写的分辨率是 512：取值 512，或 Gemini 的枚举名（imageConfig 的 imageSize 不换枚举名，原样到这里）
func imageSize512(size string) bool {
	size = strings.TrimSpace(size)
	return size == "512" || size == "IMAGE_SIZE_FIVE_TWELVE"
}

// imageCustomSize 为像素尺寸写法（如 768x512）
var imageCustomSize = regexp.MustCompile(`^(?i)\s*\d+\s*x\s*\d+\s*$`)

// imageCustomSizeAspectNote 为 NB3 范围的请求既写了像素尺寸又有宽高比时的说明（docs/logging.md “API 请求”一节）。官方说明（只有 Google Cloud 的公开
// API 文档写了像素尺寸）两样不能一起写，否则返回 400；像素尺寸已经定下了宽高比，所以留像素尺寸、不发宽高比，宽高比出自模型名后缀时也一样。
// AI Studio 网页协议收不收像素尺寸、两样一起写时是否同样拒绝都没有证实，单独写的像素尺寸照旧原样发送
const imageCustomSizeAspectNote = "Nano Banana 3 的像素尺寸与宽高比不能一起写（官方说明），按像素尺寸发送，宽高比未发送"

// imageAspectSuffixAccountNote 为模型名后缀给的宽高比在各账户合并后的目录里有、这次选中账户的目录行却没有列出时的说明，replaced 为改发请求参数里写的宽高比
// （不写它的值：客户端可以写成任何文字）
func imageAspectSuffixAccountNote(ratio string, replaced bool) string {
	note := fmt.Sprintf("所选账户的模型目录没有列出宽高比 %s，模型名后缀 %s 的宽高比未发送", ratio, ImageAspectSuffix(ratio))
	if replaced {
		note += "，按请求参数里的宽高比发送"
	}
	return note
}

// 图片背景与任务按所选账户的目录与通道没有发送时写进该请求管理日志的说明（docs/logging.md “API 请求”一节）
const (
	// imageOptionsBuildNote：Build 通道（Gemini API generateContent）不带图片背景与任务，与原项目相同
	imageOptionsBuildNote = "Build 通道不带图片背景与任务（与原项目相同），background、task 未发送"
	// imageBackgroundUnsupportedNote：所选账户的目录行没有能力码 102（不能指定背景）
	imageBackgroundUnsupportedNote = "所选账户的模型目录没有背景选项（能力码 102），background 未发送"
	// imageChatSizeAutoNote：Chat 的 image_config.image_size 为 auto，或图片编辑的输入图片都在 1K 以内、协议层定为 auto（见 ChatSizeAuto；都按
	// 合并目录判为 NB3 范围），所选账户的目录行却不在 NB3 范围：不把 auto 字样发给不认它的模型，按没写尺寸处理
	imageChatSizeAutoNote = "所选账户的模型目录不在 Nano Banana 3 范围，image_size auto 未发送（按没写处理）"
)

// imageOptionOutOfScopeNote 为所选账户的目录行不在 NB3 范围时丢掉 field（task；不是图片模型却带码 102 时的 background）的说明
func imageOptionOutOfScopeNote(field string) string {
	return fmt.Sprintf("所选账户的模型目录不在 Nano Banana 3 范围，%s 未发送", field)
}

// prepareImageConfigForAccount 按所选账户的目录行与通道整理图片背景、任务、Chat 的 image_size auto、512 分辨率与宽高比（协议层按各账户合并后的目录
// 收下，这里按这次选中的账户再定），返回丢掉或改写时要写进管理日志的说明（Client.Generate 在选中账户、确定通道之后逐条报告，换号时各记各的）：
//   - Chat 写的与图片编辑定的 image_size auto（ChatSizeAuto）只在账户目录行属于 NB3 范围时保留（由编码层省略尺寸），否则按没写尺寸处理；
//     Gemini 写的 imageSize auto 不看（照旧原样交给编码层）；
//   - 512 分辨率在账户目录行属于 NB3 范围时改为 1K（不分通道与入口，见 ImageV3Size512Note）；不在范围的照旧原样发送。放大任务真的发送时已由
//     prepareImageTask 去掉 512、背景与宽高比，到这里没有；
//   - 账户目录行属于 NB3 范围时宽高比不与像素尺寸一起发（见 imageCustomSizeAspectNote），模型名后缀给的宽高比不在这一行列出的里面时也不发（见
//     ImageV3AspectRatio），改发请求参数里写的（没有写时不发），不分通道与入口；请求参数写的宽高比不看目录。不在范围的照旧原样发送；
//   - Build 通道背景与任务都不带（Gemini API 的 imageConfig 只写宽高比与尺寸，与原项目相同）；
//   - 背景只在账户目录行属于 NB3 范围且有能力码 102 时保留；
//   - 任务只在账户目录行属于 NB3 范围时保留。分层 SVG 没有保留时历史照发，补写协议层先留下的说明（ImageConfig.UnsignedHistory）。
//
// 要改时先复制 ImageConfig 再改（指针在换号的各次尝试之间共用，下一个账户要看到客户端原来的要求）；清空后四项都为空时：Chat 写的（FromChat）
// 整个去掉（与 Chat 没写 image_config 时相同，自动工具等按没有图片设置判断），其余照旧保留非 nil 的空 ImageConfig（与 Gemini 写了空
// imageConfig 时相同，编码结果只看宽高比与尺寸）。没有要丢的项时原样返回、没有说明
func prepareImageConfigForAccount(request *GenerateRequest, entry modelEntry, build bool) []string {
	config := request.Config.ImageConfig
	if config == nil {
		return nil
	}
	defaults := entry.defaults
	dropAuto := config.ChatSizeAuto && !defaults.ImageV3
	raise512 := defaults.ImageV3 && imageSize512(config.ImageSize)
	aspect, aspectNote := imageAspectReplacement(*request, entry)
	if config.Background == "" && config.Task == "" && !dropAuto && !raise512 && aspectNote == "" {
		return nil
	}
	copied := *config
	var notes []string
	if dropAuto {
		copied.ImageSize, copied.ChatSizeAuto = "", false
		notes = append(notes, imageChatSizeAutoNote)
	}
	if raise512 {
		copied.ImageSize = "1K"
		notes = append(notes, ImageV3Size512Note)
	}
	if aspectNote != "" {
		copied.AspectRatio = aspect
		notes = append(notes, aspectNote)
	}
	if build {
		if copied.Background != "" || copied.Task != "" {
			copied.Background, copied.Task = "", ""
			notes = append(notes, imageOptionsBuildNote)
		}
	} else {
		if copied.Background != "" && !(defaults.ImageV3 && defaults.ImageBackground) {
			copied.Background = ""
			if defaults.ImageBackground {
				// 目录行带码 102 却不在 NB3 范围（不是图片模型，或带视频码 20）
				notes = append(notes, imageOptionOutOfScopeNote("background"))
			} else {
				notes = append(notes, imageBackgroundUnsupportedNote)
			}
		}
		if copied.Task != "" && !defaults.ImageV3 {
			copied.Task = ""
			notes = append(notes, imageOptionOutOfScopeNote("task"))
		}
	}
	if copied.Task == "" && copied.UnsignedHistory != "" {
		notes = append(notes, copied.UnsignedHistory)
		copied.UnsignedHistory = ""
	}
	if len(notes) == 0 {
		return nil
	}
	if copied.FromChat && copied.AspectRatio == "" && copied.ImageSize == "" && copied.Background == "" && copied.Task == "" {
		// Chat 写的都清掉了：与没写 image_config 时相同
		request.Config.ImageConfig = nil
	} else {
		request.Config.ImageConfig = &copied
	}
	return notes
}

// imageAspectReplacement 返回账户目录行属于 NB3 范围、这次不能照发宽高比时的说明与改发的宽高比（aspect 为空表示不发）；照发或本来就没有宽高比时说明为空串。
// 两种情形，都占时只算前一种：写了像素尺寸，不发宽高比；宽高比出自模型名后缀（协议层记在 Alias，后缀优先于请求参数）而这一行没有列出它，改发请求参数里
// 写的，与名称没有带这个后缀时相同，所以两处写得一样时照发、没有说明
func imageAspectReplacement(request GenerateRequest, entry modelEntry) (aspect string, note string) {
	config, alias := request.Config.ImageConfig, request.Alias
	switch {
	case !entry.defaults.ImageV3 || strings.TrimSpace(config.AspectRatio) == "":
	case imageCustomSize.MatchString(config.ImageSize):
		return "", imageCustomSizeAspectNote
	case alias == nil || alias.ImageAspectRatio == "" || alias.RequestAspectRatio == alias.ImageAspectRatio:
	case !ImageV3AspectRatio(entry.model, alias.ImageAspectRatio):
		return alias.RequestAspectRatio, imageAspectSuffixAccountNote(alias.ImageAspectRatio, alias.RequestAspectRatio != "")
	}
	return "", ""
}

// imageTextFormatInfo 为 NB3 范围的请求只写了纯文本的 responseMimeType（text/plain）、没有要求结构化输出时的说明（INFO：纯文本本来就是默认值，
// 不发与没写相同，客户端的要求没有少）
const imageTextFormatInfo = "Nano Banana 3 不收 responseMimeType（官方说明），纯文本格式未发送（与没写相同）"

// imageStructuredOutputNote 为 NB3 范围的请求要求结构化输出、没有发送时的说明，fields 为去掉的字段（Gemini 的字段名，各入口的写法见
// docs/logging.md）；不写客户端给的格式与 Schema
func imageStructuredOutputNote(fields []string) string {
	return "Nano Banana 3 不支持结构化输出（官方说明），" + strings.Join(fields, "、") + " 未发送，其余照常发送，回复不一定是 JSON"
}

// prepareImageStructuredOutput 在所选账户的目录行属于 NB3 范围时去掉 responseMimeType 与 Schema，返回要写进请求日志的说明（note 为 WARN，info 为
// INFO；没有去掉时都为空串）。原先 JSON 模式与 Schema 原样发送。各入口（Chat 与 Responses 的 json_object、json_schema，Messages 的
// output_config.format、output_format，Gemini 的 responseMimeType、responseSchema、responseJsonSchema、responseFormat.text，Interactions 的
// response_format）都落到 GenerationConfig 的这两项，Playground 与 Build 都从它编码，只在这里去掉一次；报告实际输入时附在 Schema 说明里的字数也不再算。
//
// 官方说明（公开 API）：两套文档的模型页都把结构化输出列为不支持；写明“设置 responseMimeType、responseSchema、responseJsonSchema 返回 400”的只有
// Google Cloud 一套。AI Studio 网页协议是否同样拒绝没有证实，按不收处理。原文说的是设置 responseMimeType 而不只是设置成 JSON，所以 text/plain 也不发。
//
// request 为这次尝试的副本：换号后的下一个账户仍看到客户端原来的要求，目录行不在范围的账户与其他图片模型照旧发送
func prepareImageStructuredOutput(request *GenerateRequest, entry modelEntry) (note string, info string) {
	config := &request.Config
	if !entry.defaults.ImageV3 || config.ResponseMIMEType == "" && len(config.ResponseSchema) == 0 {
		return "", ""
	}
	if structuredOutput(*config) {
		var fields []string
		if config.ResponseMIMEType != "" {
			fields = append(fields, "responseMimeType")
		}
		if len(config.ResponseSchema) > 0 {
			fields = append(fields, "responseSchema")
		}
		note = imageStructuredOutputNote(fields)
	} else {
		info = imageTextFormatInfo
	}
	config.ResponseMIMEType, config.ResponseSchema = "", nil
	return note, info
}

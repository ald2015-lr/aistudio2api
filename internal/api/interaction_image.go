package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Interactions 入口的 Nano Banana 3（NB3 范围，见 aistudio.ImageV3Model）图片设置，照官方 Nano Banana 3 示例的写法：
//
//	response_format（type 为 image）     aspect_ratio、image_size 所有图片模型都认，与原先相同；background 发给上游；mime_type 取 image/png、
//	                                    image/jpeg，在本机转换（见 image_convert.go），不发给上游
//	generation_config.image_config      task 为 upscale、svg_layering；aspect_ratio、image_size 只补 response_format 没写的那一项
//	图片内容块的 annotations              {type:"image_metadata", reference_type:"base_image" 或 "mask"}，图片后紧跟一段英文说明
//	tools 里 google_search 的 search_types  web_search、image_search（图片搜索）
//
// 取值、报错、说明与本机转换都和 Gemini 原生入口共用（image_options.go），这里只把 Interactions 的字段换成那边的写法，另管 search_types 与每个
// 请求只查一次的合并目录。其他模型（含目录取不到、查不到）发出的请求与没写这些字段时相同：mime_type 照旧返回 400，其余忽略并写一行请求说明。
// 模型名不认图片后缀（-4k 等，见 applyModelAlias），这类名称按查不到处理。官方说明出自公开 API，AI Studio 网页协议是否同样处理没有证实

// 报错与说明里的字段名
const (
	interactionImageFormatField = "response_format"
	interactionImageConfigField = "generation_config.image_config"
	interactionSearchTypesField = "google_search.search_types"
)

// interactionSearchTypesNote 为 NB3 的 search_types 里有不支持的取值（enterprise_web_search 等）时写进请求日志的说明（docs/logging.md “API 请求”一节）
const interactionSearchTypesNote = interactionSearchTypesField + " 只支持 web_search 与 image_search，其他取值已忽略"

// imageOptions 收集要按合并目录决定是否生效的图片参数原文。response_format 有多个 image 项时背景与格式都是后写的优先（与 Gemini 的
// responseFormat 数组相同）；解析不了的 response_format 已由 toGenerateRequest 报错
func (request interactionRequest) imageOptions() imageRequestOptions {
	options := imageRequestOptions{field: interactionImageConfigField}
	if raw := request.Generation.Image; imageOptionPresent(raw) {
		var config struct {
			AspectRatio json.RawMessage `json:"aspect_ratio"`
			ImageSize   json.RawMessage `json:"image_size"`
			Task        json.RawMessage `json:"task"`
		}
		options.notObject = json.Unmarshal(raw, &config) != nil
		options.aspectRatio, options.imageSize, options.task = config.AspectRatio, config.ImageSize, config.Task
	}
	formats, _ := interactionList[interactionFormat](request.Formats)
	for _, format := range formats {
		if format.Type != "image" {
			continue
		}
		options.background = append(options.background, imageOptionRaw{field: interactionImageFormatField, raw: format.Background})
		if format.MIME != "" {
			mimeType, _ := json.Marshal(format.MIME)
			options.output = append(options.output, imageOutputRaw{
				mimeField: interactionImageFormatField + ".mime_type", mime: mimeType, mimeNames: true,
			})
		}
	}
	return options
}

// imageReference 返回图片内容块 annotations 里参考图角色的原文，换成 Gemini 的 image_metadata 写法交给 mapGeminiParts；没写时为空。有多个
// image_metadata 时取最后一个写了角色的
func (content interactionInput) imageReference() json.RawMessage {
	var reference json.RawMessage
	for _, annotation := range content.Annotations {
		if annotation.Type == "image_metadata" && imageOptionPresent(annotation.ReferenceType) {
			reference = annotation.ReferenceType
		}
	}
	if reference == nil {
		return nil
	}
	metadata, _ := json.Marshal(map[string]json.RawMessage{"reference_type": reference})
	return metadata
}

// interactionSearchTypes 为 search_types 的取值：web、image 为写了网页、图片搜索，other 为写了别的取值
type interactionSearchTypes struct{ web, image, other bool }

// parseInteractionSearchTypes 解析 search_types 原文（数组，也收单个字符串）；不是字符串时返回英文参数错误
func parseInteractionSearchTypes(raw json.RawMessage) (interactionSearchTypes, error) {
	var types interactionSearchTypes
	values, err := interactionList[string](raw)
	if err != nil {
		return types, errors.New(interactionSearchTypesField + " must be an array of web_search or image_search")
	}
	for _, value := range values {
		switch value {
		case "web_search":
			types.web = true
		case "image_search":
			types.image = true
		default:
			types.other = true
		}
	}
	return types, nil
}

// applyInteractionSearchTypes 按 google_search 的 search_types 给 NB3 开图片搜索：tools 为客户端写的工具，request 的工具已按它们映射（google_search
// 一律为网页搜索，见 toGenerateRequest）。没写 search_types 的 google_search 与没有认识的取值时为网页搜索；只写了 image_search 时换成图片搜索，
// 两种都写了时两种都开，多个 google_search 合在一起算（与 Gemini 的 searchTypes 相同）。写错类型时返回英文参数错误，有不支持的取值时写一行说明。
// 其他模型照旧只搜网页，要求了网页搜索以外的才写一行说明
func applyInteractionSearchTypes(request *aistudio.GenerateRequest, tools []responsesTool, lookup imageModelLookup) error {
	var wanted interactionSearchTypes
	written := false
	for _, tool := range tools {
		if tool.Type != "google_search" {
			continue
		}
		raw := json.RawMessage(tool.SearchTypes)
		if !rawJSONConfigured(raw) {
			wanted.web = true
			continue
		}
		written = true
		types, err := parseInteractionSearchTypes(raw)
		if err != nil {
			if lookup.v3() {
				return err
			}
			types.other = true
		}
		wanted.web = wanted.web || types.web || !types.image
		wanted.image = wanted.image || types.image
		wanted.other = wanted.other || types.other
	}
	if !written || !wanted.image && !wanted.other {
		return nil
	}
	if model, ok := lookup(); !ok || !aistudio.ImageV3Model(model) {
		request.Notes = append(request.Notes, imageOptionsIgnoredNote([]string{interactionSearchTypesField}, noteModelName(model, ok, request.Model)))
		return nil
	}
	if wanted.other {
		request.Notes = append(request.Notes, interactionSearchTypesNote)
	}
	if !wanted.image {
		return nil
	}
	request.Tools.Google = appendUnique(slices.Clone(request.Tools.Google), "image_search")
	if !wanted.web {
		request.Tools.GoogleSearch = nil
		request.Tools.Google = slices.DeleteFunc(request.Tools.Google, func(name string) bool { return name == "google_search" })
	}
	return nil
}

// markImageReference 给 input 里第 index 个内容块（content 为它在步骤 content 里的下标，不在步骤里时为 -1）转换出的图片记下它在客户端请求里的位置
// （参考图角色写错时报错用）
func markImageReference(parts []aistudio.Part, index int, content int) {
	for position := range parts {
		if parts[position].ImageReferenceType == "" {
			continue
		}
		parts[position].ImageReferencePath = fmt.Sprintf("input[%d]", index)
		if content >= 0 {
			parts[position].ImageReferencePath += fmt.Sprintf(".content[%d]", content)
		}
	}
}

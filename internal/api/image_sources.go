package api

import (
	"slices"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Nano Banana 3 图片搜索的来源。官方说明（Gemini Developer API 的图片搜索一节）把展示来源列为使用条件：必须给出图片所在网页的链接
// （“You must provide a link to the webpage containing the source image”）。这里说的是公开 API，AI Studio 网页是否另有规定没有证实，按同样的
// 要求办。网页来源怎样交给客户端，图片来源就怎样交：
//
//	Gemini 原生    groundingMetadata（来源块另有图片地址 imageUri，搜索词为 imageSearchQueries）
//	OpenAI Chat    annotations
//	Responses      正文的 annotations；没有正文时补一条正文为空的 message 承载。图片搜索词另写成 web_search_call
//	Anthropic      正文末尾的 Sources: 列表；同时搜了网页时在搜索结果块里
//	Interactions   原先网页来源也不输出，这里按官方的写法给图片或文字加 url_citation（见 interactionImageSources）
//
// 只处理生成服务标了 aistudio.Event.ImageSources 的来源事件（所选账户的目录行属于 NB3 范围），其他模型的来源照旧

// groundedImages 返回一份来源里的图片来源；没有网页地址的不算（没有可以给的链接）
func groundedImages(metadata aistudio.GroundingMetadata) []aistudio.GroundingChunk {
	var images []aistudio.GroundingChunk
	for _, chunk := range metadata.Chunks {
		if chunk.Source == "image" && chunk.URI != "" {
			images = append(images, chunk)
		}
	}
	return images
}

// addImageSources 记下一份来源里的图片来源，并把引用里还没有的网页补进引用：有正文片段对应（groundingSupports）时引用只列片段指到的来源
// （见 groundingCitations），片段没有指到的图片来源原先只有 Gemini 原生看得到
func (result *generationResult) addImageSources(round int, metadata aistudio.GroundingMetadata) {
	for _, image := range groundedImages(metadata) {
		if !slices.Contains(result.imageSources, image) {
			result.imageSources = append(result.imageSources, image)
		}
		if !slices.ContainsFunc(result.citations, func(citation aistudio.Citation) bool { return citation.URL == image.URI }) {
			result.addCitations(round, []aistudio.Citation{{URL: image.URI, Title: image.Title, Publisher: image.Source}})
		}
	}
}

// interactionImageSources 把图片来源写成官方 Interactions 的 url_citation，挂到 model_output 的内容上：流式里来源先到时等下一个内容，
// 后到时挂到正在输出的内容上，回复里一直没有能挂的内容时由 rest 补一段文字
type interactionImageSources struct {
	seen    []aistudio.GroundingChunk
	pending []aistudio.GroundingChunk
}

// add 收下来源事件里没见过的图片来源；其他事件不管
func (sources *interactionImageSources) add(event aistudio.Event) {
	if !event.ImageSources || event.Grounding == nil {
		return
	}
	for _, image := range groundedImages(*event.Grounding) {
		if !slices.Contains(sources.seen, image) {
			sources.seen = append(sources.seen, image)
			sources.pending = append(sources.pending, image)
		}
	}
}

// take 返回要挂到 contentType 类型的内容上的 url_citation 与流式增量的类型；没有待挂的来源，或这种内容不能带引用时没有 url_citation
func (sources *interactionImageSources) take(contentType string) ([]map[string]any, string) {
	var delta string
	switch contentType {
	case "image":
		delta = "image_annotation_delta"
	case "text":
		delta = "text_annotation_delta"
	default:
		return nil, ""
	}
	annotations := make([]map[string]any, 0, len(sources.pending))
	for _, image := range sources.pending {
		annotation := map[string]any{"type": "url_citation", "url": image.URI}
		if image.Title != "" {
			annotation["title"] = image.Title
		}
		if image.ImageURI != "" {
			annotation["image_url"] = image.ImageURI
		}
		annotations = append(annotations, annotation)
	}
	sources.pending = nil
	return annotations, delta
}

// annotate 把待挂的来源挂到最后一步的最后一个内容上（非流式）；最后一步不是 model_output，或内容不是图片、文字时留着
func (sources *interactionImageSources) annotate(steps []map[string]any) {
	if len(steps) == 0 {
		return
	}
	// 只有 model_output 步骤有 content
	contents, _ := steps[len(steps)-1]["content"].([]map[string]any)
	if len(contents) == 0 {
		return
	}
	content := contents[len(contents)-1]
	kind, _ := content["type"].(string)
	if annotations, _ := sources.take(kind); len(annotations) > 0 {
		previous, _ := content["annotations"].([]map[string]any)
		content["annotations"] = append(previous, annotations...)
	}
}

// rest 在回复结束、来源还没有内容可挂时（最后一步不是图片或文字）返回列出它们的一段文字，与 Anthropic 的 Sources: 列表相同；没有时 ok 为假
func (sources *interactionImageSources) rest() (event aistudio.Event, ok bool) {
	if len(sources.pending) == 0 {
		return aistudio.Event{}, false
	}
	citations := make([]aistudio.Citation, 0, len(sources.pending))
	for _, image := range sources.pending {
		citations = append(citations, aistudio.Citation{URL: image.URI, Title: image.Title})
	}
	return aistudio.Event{Kind: aistudio.EventText, Text: renderCitationsMarkdown(citations)}, true
}

package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Chat 回复里的 images 字段（OpenRouter 的写法）：
//
//	非流式  message.images = [{"type":"image_url","image_url":{"url":"data:image/png;base64,…"},"index":0}]
//	流式    delta.images，写法相同；index 在整个回复里从 0 连续编号
//
// OpenAI Chat 自己没有放生成图片的字段，本服务一直把图片写成正文里的 Markdown。OpenRouter 的 AI SDK 等客户端只从 images 取图，正文里的图片它们
// 当文字处理。客户端在请求的 modalities 里写了 image（OpenRouter 要求图片输出的写法）才输出，没写时响应逐字节照旧；写了之后正文里的 Markdown
// 仍然保留：回传历史时靠它还原上一张图（见 assistantImageParts，请求消息里的 images 不读）。
//
// 流式时图片在正文之后单独占一块，不与正文合在同一块：一张图已经有几 MB 到几十 MB，合在一块会让最长的一行翻倍，中转与客户端对单行长度有上限
// （如 new-api v0.9.0 为 10MB），超过时整个流中断。
//
// modalities 只决定响应写法，不改发往上游的请求：图片模型本来就按图片加文字请求（见 aistudio 的 applyModelMediaDefaults）

// imagesRequested 判断请求的 modalities 里写了 image（不分大小写）。原先不读这个字段，写法不对时（不是数组、有的项不是字符串）按没写处理，不报错
func (request chatRequest) imagesRequested() bool {
	var modalities []json.RawMessage
	if json.Unmarshal(request.Modalities, &modalities) != nil {
		return false
	}
	return slices.ContainsFunc(modalities, func(raw json.RawMessage) bool {
		var modality string
		return json.Unmarshal(raw, &modality) == nil && strings.EqualFold(strings.TrimSpace(modality), string(aistudio.ResponseModalityImage))
	})
}

// chatImagesFor 判断这次回复要不要另外输出 images，在模型名解析之后调用：客户端写了 modalities 且是图片模型（NB3 与旧图片模型都算，只在
// Build 通道可用的按名称认，见 imageReplyModel）。文本模型经代码执行画出的图仍只在正文里；没写 modalities 时不查目录
func (s *server) chatImagesFor(ctx context.Context, request chatRequest, model string) bool {
	if !request.imagesRequested() {
		return false
	}
	row, ok := s.requestCatalogModel(ctx, model)
	return ok && imageReplyModel(row)
}

// chatImages 返回 events 里的图片，写成 images 的各项，第一项的 index 为 first；没有图片时为空（不输出这个字段）
func chatImages(events []aistudio.Event, first int) []map[string]any {
	var images []map[string]any
	for _, event := range events {
		if event.Kind != aistudio.EventMedia || event.Media == nil || mediaLinkLabel(event.Media.MIME) != "image" {
			continue
		}
		images = append(images, map[string]any{
			"type": "image_url", "image_url": map[string]any{"url": mediaURL(*event.Media)}, "index": first + len(images),
		})
	}
	return images
}

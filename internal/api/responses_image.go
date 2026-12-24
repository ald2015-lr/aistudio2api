package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Responses 的出图写法，只对图片模型（按合并目录判断，见 imageOutputModel）：
//
//	tools        {"type":"image_generation"}：图片模型本来就会出图，这个工具不发给上游，它的 size、quality、background、output_format、
//	             output_compression 与 /v1/images/generations 同一套映射（NB3 范围见 openai_images.go，旧图片模型只认 size 与 quality）；
//	             input_image_mask 不支持，写一行说明；action、model、moderation、input_fidelity、partial_images 等忽略
//	tool_choice  {"type":"image_generation"}，或 allowed_tools 里列出它：按 auto 发送（没有声明工具也认）；声明了它时的 required 同样
//	input        image_generation_call 还原成模型消息里的图片：取 result；只有 id（官方示例的写法，AI SDK 默认用 item_reference 引用）时取本服务
//	             保存的那次回复里的图片。思考签名由 prepareGenerate 按内容还原（见 image_signature.go），从续接状态取出的本来就带着。
//	             previous_response_id 的历史里已有的不再放一次，除非它写在这次的要求旁边、离要求最近的却是别的图片（见 arrange）。续接状态里
//	             各节点共用这些图片（见 response_state_pictures.go）
//
// 其他模型（含目录取不到、查不到）照旧：工具与 tool_choice 返回 400，image_generation_call 与 item_reference 跳过。mapResponsesTools 与
// Interactions 共用，不在那里认这个工具：这里先摘掉再交给它，Interactions 因此仍返回 400

// responsesImageToolType 为图片生成工具的类型
const responsesImageToolType = "image_generation"

// 写进请求日志的说明（docs/logging.md “API 请求”一节）
const (
	// responsesImageMaskNote：image_generation 工具写了 input_image_mask
	responsesImageMaskNote = "image_generation 工具的 input_image_mask 不支持，已忽略，遮罩之外也可能改动；只改一部分请用 /v1/images/edits"
	// responsesImageMissingNote 接还原不到的个数
	responsesImageMissingNote = "input 里的 image_generation_call 没有可用的图片内容，本服务也没有保存那次回复，已跳过，模型看不到这几张图片"
	// responsesImageRepeatedNote 接没有再放一次的个数（见 arrange）
	responsesImageRepeatedNote = "input 引用的较早的图片在 previous_response_id 的历史里已经有了，没有再放一次（要改较早的一张时，只把它写在这次的要求旁边）"
)

// responsesImageTool 为 image_generation 工具的图片设置。一律按原文收下，类型不对的值留到确定是图片模型之后才报错；编码时省略，回显见
// responsesToolsEcho
type responsesImageTool struct {
	Size              inputOnlyJSON `json:"size,omitzero"`
	Quality           inputOnlyJSON `json:"quality,omitzero"`
	Background        inputOnlyJSON `json:"background,omitzero"`
	OutputFormat      inputOnlyJSON `json:"output_format,omitzero"`
	OutputCompression inputOnlyJSON `json:"output_compression,omitzero"`
	InputImageMask    inputPresence `json:"input_image_mask,omitzero"`
}

// inputPresence 只记下客户端写没写一个字段（null 算没写），不留原文（遮罩可能是几 MB 的 data URL），也不写出去
type inputPresence bool

func (present *inputPresence) UnmarshalJSON(data []byte) error {
	*present = inputPresence(imageOptionPresent(data))
	return nil
}

// IsZero 总为真，让 omitzero 省略这个字段
func (inputPresence) IsZero() bool {
	return true
}

// fields 返回 /v1/images/generations 写法的图片设置
func (tool responsesImageTool) fields() (openAIImageFields, error) {
	fields := openAIImageFields{background: json.RawMessage(tool.Background), outputCompression: json.RawMessage(tool.OutputCompression)}
	for _, item := range []struct {
		name   string
		raw    inputOnlyJSON
		target *string
	}{{"size", tool.Size, &fields.size}, {"quality", tool.Quality, &fields.quality}, {"output_format", tool.OutputFormat, &fields.outputFormat}} {
		text, ok := chatImageText(json.RawMessage(item.raw))
		if !ok {
			return openAIImageFields{}, fmt.Errorf("%s must be a string", item.name)
		}
		*item.target = text
	}
	return fields, nil
}

// responsesImageFormatRequested 判断请求的 image_generation 工具写了 output_format
func responsesImageFormatRequested(tools []responsesTool) bool {
	return slices.ContainsFunc(tools, func(tool responsesTool) bool {
		format, _ := chatImageText(json.RawMessage(tool.OutputFormat))
		return tool.Type == responsesImageToolType && format != ""
	})
}

// responsesToolsEcho 返回响应里回显的 tools：image_generation 工具带上客户端写的图片设置，其余工具照原样编码
func responsesToolsEcho(tools []responsesTool) any {
	if tools == nil {
		return []responsesTool{}
	}
	if !slices.ContainsFunc(tools, responsesTool.imageGeneration) {
		return tools
	}
	echoed := make([]any, len(tools))
	for index, tool := range tools {
		if !tool.imageGeneration() {
			echoed[index] = tool
			continue
		}
		fields := map[string]any{"type": tool.Type}
		for name, raw := range map[string]inputOnlyJSON{
			"size": tool.Size, "quality": tool.Quality, "background": tool.Background,
			"output_format": tool.OutputFormat, "output_compression": tool.OutputCompression,
		} {
			if imageOptionPresent(json.RawMessage(raw)) {
				fields[name] = json.RawMessage(raw)
			}
		}
		echoed[index] = fields
	}
	return echoed
}

// imageGeneration 判断是图片生成工具
func (tool responsesTool) imageGeneration() bool {
	return tool.Type == responsesImageToolType
}

// responsesImages 为一次 Responses 请求的出图写法（见文件开头）；为 nil 时都不认
type responsesImages struct {
	// lookup 按合并目录查请求的模型：用到时才查，一个请求只查一次
	lookup imageModelLookup
	// states 为续接状态，previous 为 previous_response_id：只有 id 的图片从续接状态里取，续接链里已有的不再放一次
	states   *responseStateStore
	previous string
	// requested 为声明了 image_generation 工具或用 tool_choice 指定了它，tool 为工具的图片设置（声明了几个时取最后一个）
	requested bool
	tool      responsesImageTool
	// referenced 为 input 里带回或引用了图片（续接链里已有、没有再放一次的也算）
	referenced bool
	// items 为 input 里的各张图片，放在哪里由 arrange 定
	items []responsesPicture
	// missing、repeated 为还原不到的与引用了却没有再放的较早图片（见 arrange）的张数，restored 为各 id 还原出的图片，blobs 为还原出的图片
	missing, repeated int
	restored          map[string]aistudio.Part
	blobs             map[*aistudio.Blob]bool
}

// responsesPicture 为 input 里的一张图片：content 为它在对话里的下标（每张单独一条模型消息）。saved 为已有的那一份：续接链里的，或这次 input 里前面已经
// 还原过而这里只写了 id 的，没有时为空。已有的先在对话里留一条空消息，要再放一次时才解码 item
type responsesPicture struct {
	content int
	id      string
	item    responsesInputItem
	saved   aistudio.Part
}

// held 判断这张图片已有一份
func (picture responsesPicture) held() bool {
	return picture.saved.InlineData != nil
}

func (s *server) responsesImages(ctx context.Context, request responsesRequest) *responsesImages {
	name := request.Model
	return &responsesImages{
		lookup: sync.OnceValues(func() (aistudio.Model, bool) {
			model, _, ok := s.openAICatalogModel(ctx, name)
			return model, ok
		}),
		states: s.responseStates, previous: request.PreviousResponseID, restored: make(map[string]aistudio.Part), blobs: make(map[*aistudio.Blob]bool),
	}
}

// enabled 判断请求的模型是图片模型
func (images *responsesImages) enabled() bool {
	if images == nil {
		return false
	}
	model, ok := images.lookup()
	return ok && imageOutputModel(model)
}

// used 判断请求用了这里的写法（图片模型上才为真）
func (images *responsesImages) used() bool {
	return images.requested || images.referenced
}

// takeTool 在图片模型上摘掉 image_generation 工具与指定它的 tool_choice，返回交给 mapResponsesTools 的其余部分；没写它们、不是图片模型时原样返回。
// 图片模型本来就会出图，所以指定它、声明了它又写 required 时，余下的工具都按 auto。allowed_tools 列出它时，没有列出的工具不发
func (images *responsesImages) takeTool(tools []responsesTool, choice json.RawMessage) ([]responsesTool, json.RawMessage) {
	var object struct {
		Type  string          `json:"type"`
		Tools []responsesTool `json:"tools"`
	}
	named := json.Unmarshal(choice, &object) == nil && (object.Type == responsesImageToolType ||
		object.Type == "allowed_tools" && slices.ContainsFunc(object.Tools, responsesTool.imageGeneration))
	if !named && !slices.ContainsFunc(tools, responsesTool.imageGeneration) || !images.enabled() {
		return tools, choice
	}
	images.requested = true
	var others []responsesTool
	for _, tool := range tools {
		switch {
		case tool.imageGeneration():
			images.tool = tool.responsesImageTool
		case object.Type == "allowed_tools" && !slices.ContainsFunc(object.Tools, func(allowed responsesTool) bool {
			return allowed.Type == tool.Type && allowed.Name == tool.Name
		}):
		default:
			others = append(others, tool)
		}
	}
	var mode string
	if named || json.Unmarshal(choice, &mode) == nil && mode == "required" {
		choice = nil
	}
	return others, choice
}

// apply 把 image_generation 工具的图片设置写进请求（映射、报错与说明同 /v1/images/generations），返回要在本机转换的输出格式（没有时为 nil）；写错时
// 返回英文参数错误。没有还原到的图片、没有再放一次的较早图片各写一行说明
func (images *responsesImages) apply(request *aistudio.GenerateRequest) (*outputImageFormat, error) {
	if images.missing > 0 {
		request.Notes = append(request.Notes, fmt.Sprintf("%s：%d 张", responsesImageMissingNote, images.missing))
	}
	if images.repeated > 0 {
		request.InfoNotes = append(request.InfoNotes, fmt.Sprintf("%s：%d 张", responsesImageRepeatedNote, images.repeated))
	}
	if !images.requested {
		return nil, nil
	}
	// 与 /v1/images/generations 相同，标明要的是图片：发给上游的模态不变（图片模型总是图片加文字），旧图片模型不当成文本对话（不加零宽随机后缀、
	// 不提高最大输出、额度用完不改用文本模型）
	request.Config.ResponseModalities = []aistudio.ResponseModality{aistudio.ResponseModalityImage}
	if images.tool.InputImageMask {
		request.Notes = append(request.Notes, responsesImageMaskNote)
	}
	fields, err := images.tool.fields()
	if err != nil {
		return nil, fmt.Errorf("image_generation tool: %w", err)
	}
	model, ok := images.lookup()
	format, err := applyOpenAIImageModelOptions(request, model, ok, fields)
	if err != nil {
		return nil, fmt.Errorf("image_generation tool: %w", err)
	}
	return format, nil
}

// picture 返回 input 里一个 image_generation_call，或引用图片输出项的 item_reference 的图片 id；其他项 ok 为假
func (item responsesInputItem) picture() (id string, ok bool) {
	id, _ = chatImageText(item.ID)
	return id, item.Type == "image_generation_call" || item.Type == "item_reference" && strings.HasPrefix(id, responsesImageIDPrefix)
}

// history 把 input 里的一个 image_generation_call，或引用它的 item_reference 变成对话里的第 content 条：带着图片的模型消息，已有一份的先留空（见 arrange）。
// 先看 result，没有或认不出时按 id 取本服务保存的；不是图片模型、不是图片或还原不到时 ok 为假
func (images *responsesImages) history(item responsesInputItem, content int) (message aistudio.Content, ok bool) {
	id, ok := item.picture()
	if !ok || !images.enabled() {
		return aistudio.Content{}, false
	}
	picture := responsesPicture{content: content, id: id, item: item}
	picture.saved, _ = images.states.chainImage(images.previous, id)
	message.Role = aistudio.RoleAssistant
	if !picture.held() {
		part := images.returned(picture)
		switch earlier, placed := images.restored[id]; {
		case part.InlineData != nil:
		case placed:
			picture.saved = earlier
		default:
			if part, ok = images.states.outputImage(id); !ok {
				images.missing++
				return aistudio.Content{}, false
			}
		}
		if !picture.held() {
			message.Parts = images.place(id, part)
		}
	}
	images.referenced = true
	images.items = append(images.items, picture)
	return message, true
}

// returned 返回客户端在 result 里带回的图片；没有或认不出时为空
func (images *responsesImages) returned(picture responsesPicture) (part aistudio.Part) {
	if result, _ := chatImageText(picture.item.Result); result != "" {
		if data, err := decodeBase64Flexible(result); err == nil {
			part = images.states.sharedImage(picture.id, responsesHistoryImage(data))
		}
	}
	return part
}

// place 记下还原出的一张图片，返回放它的那条消息的内容
func (images *responsesImages) place(id string, part aistudio.Part) []aistudio.Part {
	images.blobs[part.InlineData] = true
	if id != "" {
		images.restored[id] = part
	}
	return []aistudio.Part{part}
}

// arrange 让这次的要求（最后一条用户消息）排在紧挨着它的图片之后，并定下已有一份的图片要不要再放一次。
//
// 官方示例先写要求、再写要改的图片。图片之后没有别的内容时把要求挪到最后，不然对话以模型消息结尾，会被当成续写。
//
// 模型多半去改离要求最近的那张，客户端把要改的写在要求旁边。所以要求旁边最后的一张（已有一份的）没有排在最近时，把旁边的都再放一次。它前面最近的是哪一张，
// 先看这次 input，再看续接链（previous_response_id），不论来历：模型的输出、用户的照片、以前再放过的都算。不在要求旁边的（例如把整段历史又放回了 input）不
// 再放，不然早先的图片反而更近；这时离要求最近的不是客户端引用的图片，就写一行说明，免得看不出客户端指定过
func (images *responsesImages) arrange(contents []aistudio.Content) []aistudio.Content {
	if images == nil || len(images.items) == 0 {
		return contents
	}
	items := images.items
	images.items = nil
	pictures := make(map[int]bool, len(items))
	for _, picture := range items {
		pictures[picture.content] = true
	}
	request := len(contents) - 1
	for request >= 0 && contents[request].Role != aistudio.RoleUser {
		request--
	}
	// start、end 为要求与前后紧挨着它的图片的范围；没有要求时为空
	start, end := len(contents), len(contents)
	if request >= 0 {
		start, end = request, request+1
		for pictures[start-1] {
			start--
		}
		for pictures[end] {
			end++
		}
		if end == len(contents) {
			message := contents[request]
			contents = append(slices.Delete(contents, request, request+1), message)
			for index := range items {
				if items[index].content > request {
					items[index].content--
				}
			}
		}
	}
	// target 为要求旁边最后的一张已有一份的图片，last 为旁边各张最后一次写在哪里，pointed 为离要求最近的是客户端引用的图片
	var target responsesPicture
	last, pointed := make(map[string]int), false
	for _, picture := range items {
		if picture.content < start || picture.content >= end {
			continue
		}
		pointed = true
		if picture.held() {
			target, last[picture.id] = picture, picture.content
		}
	}
	front := contents[:start]
	if target.held() {
		front = contents[:target.content]
	}
	closest, ok := lastImage(front)
	if !ok {
		closest, _ = images.states.lastImage(images.previous)
	}
	again := target.held() && !sameBlob(target.saved.InlineData, closest.InlineData)
	pointed = pointed || images.blobs[closest.InlineData]

	arranged := make([]aistudio.Content, 0, len(contents))
	// skipped 为续接链里已有、没有再放的图片
	skipped := make(map[string]bool)
	for index, content := range contents {
		if len(items) > 0 && items[0].content == index {
			picture := items[0]
			items = items[1:]
			if picture.held() {
				pointed = pointed || sameBlob(picture.saved.InlineData, closest.InlineData)
				if at, beside := last[picture.id]; !again || !beside || at != index {
					if _, placed := images.restored[picture.id]; !placed {
						skipped[picture.id] = true
					}
					continue
				}
				part := picture.saved
				if returned := images.returned(picture); returned.InlineData != nil {
					part = returned
				}
				content.Parts = images.place(picture.id, part)
			}
		}
		arranged = append(arranged, content)
	}
	if !pointed {
		images.repeated = len(skipped)
	}
	return arranged
}

// lastImage 返回对话里最后的一张图片：内联的、已上传的文件与外部地址都算，不论谁给的；看不出类型的文件可能是图片，也算
func lastImage(contents []aistudio.Content) (aistudio.Part, bool) {
	for _, content := range slices.Backward(contents) {
		for _, part := range slices.Backward(content.Parts) {
			var mimeType string
			switch {
			case part.InlineData != nil:
				mimeType = part.InlineData.MIME
			case part.File != nil:
				mimeType = firstNonEmpty(part.File.MIME, mimeForFilename(part.File.Name, "image/*"))
			case part.ExternalMedia != nil:
				mimeType = part.ExternalMedia.MIME
			}
			if strings.HasPrefix(imageBaseMIME(mimeType), "image/") {
				return part, true
			}
		}
	}
	return aistudio.Part{}, false
}

// sameBlob 判断两份内联数据完全相同
func sameBlob(a, b *aistudio.Blob) bool {
	return a == b || a != nil && b != nil && a.MIME == b.MIME && bytes.Equal(a.Data, b.Data)
}

// replayed 返回 contents 里还原出的图片各在第几条消息（每张单独一条），保存续接状态时各节点共用它们
func (images *responsesImages) replayed(contents []aistudio.Content) []replayedPicture {
	var pictures []replayedPicture
	for index, content := range contents {
		if len(content.Parts) == 1 && images.blobs[content.Parts[0].InlineData] {
			pictures = append(pictures, replayedPicture{Content: index})
		}
	}
	return pictures
}

// responsesHistoryImage 按内容认出一张图片：SVG 照原样（之后改成源码文字，见 convertSVGHistory），其余同图片编辑的输入图片；认不出时为 nil
func responsesHistoryImage(data []byte) *aistudio.Blob {
	if svgRootElement(bytes.TrimPrefix(data, []byte("\uFEFF"))) {
		return &aistudio.Blob{MIME: imageMIMESVG, Data: data}
	}
	return openAIImageBlob(data)
}

// responsesImageIDPrefix 为图片输出项 id 的开头，后面是响应 ID 与序号（见 responseImageGenerationItem）
const responsesImageIDPrefix = "ig_"

// responsesImageID 从图片输出项的 id 解析出响应 ID 与它在这次回复里的序号
func responsesImageID(id string) (response string, index int, ok bool) {
	rest, ok := strings.CutPrefix(id, responsesImageIDPrefix)
	separator := strings.LastIndex(rest, "_")
	if !ok || separator < 0 {
		return "", 0, false
	}
	index, err := strconv.Atoi(rest[separator+1:])
	return rest[:separator], index, err == nil
}

// outputImage 按图片输出项的 id 从续接状态取出那张图片（模型原来的输出，带思考签名）；那次回复已经淘汰时从还接着它的节点里取。那次回复没有保存、已经淘汰而
// 没有节点接着它，或 id 不对时 ok 为假
func (store *responseStateStore) outputImage(id string) (aistudio.Part, bool) {
	response, index, ok := responsesImageID(id)
	if !ok {
		return aistudio.Part{}, false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if part, ok := store.states[response].output(response, response, index); ok {
		return part, true
	}
	for _, node := range store.order {
		if part, ok := store.states[node].output(node, response, index); ok {
			return part, true
		}
	}
	return aistudio.Part{}, false
}

// chainImage 从以 previous 为起点的续接链里按图片输出项的 id 取出那张图片；链里没有时 ok 为假
func (store *responseStateStore) chainImage(previous string, id string) (aistudio.Part, bool) {
	response, index, ok := responsesImageID(id)
	if !ok {
		return aistudio.Part{}, false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for ; previous != ""; previous = store.states[previous].ParentID {
		if part, ok := store.states[previous].output(previous, response, index); ok {
			return part, true
		}
	}
	return aistudio.Part{}, false
}

// lastImage 返回以 previous 为起点的续接链里最后的一张图片（见同名函数）
func (store *responseStateStore) lastImage(previous string) (aistudio.Part, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for ; previous != ""; previous = store.states[previous].ParentID {
		if part, ok := lastImage(store.states[previous].Contents); ok {
			return part, true
		}
	}
	return aistudio.Part{}, false
}

// output 返回响应 response 输出的第 index 张图片：它就是这个节点（ID 为 node）时看节点自己的回复，已经并入这个节点时看并入的那一条；都不是或序号不对时 ok 为假
func (state responseState) output(node string, response string, index int) (aistudio.Part, bool) {
	// 回复总是节点的最后一条（见 storeResponseState、evictOldest）
	content := len(state.Contents) - 1
	if node != response {
		merged := slices.IndexFunc(state.Merged, func(output mergedOutput) bool { return output.ID == response })
		if merged < 0 {
			return aistudio.Part{}, false
		}
		content = state.Merged[merged].Content
	}
	pictures := state.outputPictures(content)
	if index < 0 || index >= len(pictures) {
		return aistudio.Part{}, false
	}
	return pictures[index], true
}

// outputPictures 返回节点第 content 条消息这次回复里的各张图片；不是模型消息时为空
func (state responseState) outputPictures(content int) []aistudio.Part {
	if content < 0 || content >= len(state.Contents) || state.Contents[content].Role != aistudio.RoleAssistant {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(state.Contents[content].Parts), func(part aistudio.Part) bool { return part.InlineData == nil })
}

// sharedImage 在客户端带回的图片与本服务保存的那次回复里的完全相同时返回保存的那一份：不另占内存，思考签名也在（服务重启后登记已经没有）；blob 为 nil、
// 没有保存、或内容不同（在本机转换过格式、客户端改过）时返回客户端带回的，签名之后按内容还原
func (store *responseStateStore) sharedImage(id string, blob *aistudio.Blob) aistudio.Part {
	if saved, ok := store.outputImage(id); ok && blob != nil && sameBlob(saved.InlineData, blob) {
		return saved
	}
	return aistudio.Part{InlineData: blob}
}

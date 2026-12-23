package aistudio

import (
	"errors"
	"fmt"
	"mime"
	"path"
	"regexp"
	"slices"
	"strings"
)

// NB3 的放大（upscale）与分层 SVG（svg_layering）任务真的发送时，去掉官方说明这两种任务不收的内容，每去掉一样写一行请求说明。原先照发：Chat 的
// 请求总带着提示词，放大因此总是带着文字；在对话里做分层 SVG 总是带着多轮历史。
//
// 官方说明（公开 API；AI Studio 网页协议是否同样拒绝没有证实，这里按不收处理）：
//   - 放大：这一轮只能有 1～14 张图片，每张各出一张。这一轮的文字、不是图片的附件、宽高比、背景、系统指令、参考图角色，以及 2K、4K、8K 之外的
//     目标分辨率都返回 400。放大对话里的上一张图时，历史停在带图片的那条模型消息，不再带用户消息（只有空白文字的一轮也可以），前面的
//     用户消息与模型消息连同签名原样带上：放大会用上一轮生成时的提示词；
//   - 放大到 8K 至少要约 2K 的输入（面积大于约 210 万像素，或长边不小于 4096），更小的返回 400；
//   - 分层 SVG：只支持单轮对话，不能与参考图角色（底图、遮罩）一起用（都没有写违反时怎么报错），文字与宽高比可以带。
//
// 工具另由 prepareImageTools 整组去掉。Build 通道与目录行不在 NB3 范围的账户不发任务，内容一样不动。

// 参考图角色在图片之后的英文说明（原项目 v0.4.1 原文，由 api 层的 insertImageReferences 插入）：图片任务据此认出角色
const (
	ImageBaseReferenceText = "The previous image is the base image to edit."
	ImageMaskReferenceText = "The previous image is an edit mask for the base image: white pixels mark the area to edit and black pixels mark the area to keep. " +
		"Apply the following edit only inside the white area and keep everything else unchanged."
)

// imageTaskSVG 为分层 SVG 任务，另一种任务（见 imageTasks）为放大
const imageTaskSVG = "svg_layering"

// 去掉任务不收的内容之后没有东西可发（英文原样返回客户端，400）
var (
	// errUpscaleNoImage：要放大，对话里却一张图片都没有
	errUpscaleNoImage = errors.New("the upscale task needs an image to upscale, but the conversation contains no image")
	// errLayeringOnlyMask：要分层，最后一轮只有遮罩，前面也没有图片可带
	errLayeringOnlyMask = errors.New("the svg_layering task does not accept masks, and the last turn contains nothing else")
)

// upscaleCustomSize 为像素尺寸写法（如 768x512）
var upscaleCustomSize = regexp.MustCompile(`^(?i)\s*\d+\s*x\s*\d+\s*$`)

// 放大任务去掉图片设置与系统指令时的说明（docs/logging.md “API 请求”一节）
const (
	upscaleAspectNote     = "图片任务 upscale 保持输入图片的宽高比（官方说明不能指定），宽高比未发送"
	upscaleBackgroundNote = "图片任务 upscale 保持输入图片的背景（官方说明不能指定），background 未发送"
	upscaleSizeNote       = "图片任务 upscale 的目标分辨率只能是 2K、4K、8K（官方说明），请求的分辨率未发送，按没写处理"
	upscaleSystemNote     = "图片任务 upscale 不收系统指令（官方说明），系统指令未发送"
)

// upscaleSmallInputNote 为放大到 8K 而输入图片太小时的说明（sizes 为太小的图片的宽高）：尺寸照发，不替客户端换成别的
func upscaleSmallInputNote(sizes string) string {
	return "图片任务 upscale 放大到 8K 至少要约 2K 的输入图片（官方说明：面积大于约 210 万像素，或长边不小于 4096），太小的图片：" + sizes +
		"；照原样发送，上游可能拒绝，可以先放大到 2K 再放大到 8K"
}

// imageTaskContinuationNote 为历史以模型消息结尾、协议层补了“请接着写”的用户消息（见 AppendPrefillContinuation），任务不发它时的说明（INFO：不是
// 客户端写的内容）
func imageTaskContinuationNote(task string) string {
	return "历史以模型消息结尾，图片任务 " + task + " 不发送本服务在末尾补的“请接着写”用户消息"
}

// sentImageTask 返回这次尝试真的发送的 NB3 图片任务（upscale、svg_layering），不发送时为空串：Playground 通道、所选账户的目录行属于 NB3 范围，
// 与 prepareImageConfigForAccount 保留任务、encodeImageV3Config 发送任务的条件相同。build 为这次尝试走 Build 通道
func sentImageTask(request GenerateRequest, entry modelEntry, build bool) string {
	config := request.Config.ImageConfig
	if config == nil || build || !entry.defaults.ImageV3 {
		return ""
	}
	if _, ok := imageTasks[config.Task]; !ok {
		return ""
	}
	return config.Task
}

// prepareImageTask 在 prepareImageTools 之前（历史里的工具痕迹改为文本时只算真的发送的消息）、prepareImageConfigForAccount 之前（放大不发的背景与
// 512 不再由它另写一行）调用：图片任务真的发送时去掉这种任务不收的内容（见文件开头），返回要写进请求日志的说明（notes 为 WARN，info 为 INFO、没有时为空串）。
// 要放大而对话里没有图片、要分层而只有遮罩时返回参数错误。没有东西要去掉时请求原样不动。
//
// request 为这次尝试的副本：对话、图片设置都改在新的切片与副本上，不影响换号后的下一个账户
func prepareImageTask(request *GenerateRequest, entry modelEntry, build bool) (notes []string, info string, err error) {
	task := sentImageTask(*request, entry, build)
	if task == "" {
		return nil, "", nil
	}
	contents, continuation := trimPrefillContinuation(request.Contents)
	if continuation {
		info = imageTaskContinuationNote(task)
	}
	// 历史停在模型消息时也不按预填充处理：上游拒绝时不再补“请接着写”重发
	request.PrefillTail = false
	if task == imageTaskSVG {
		if request.Contents, notes = layeringContents(contents); len(request.Contents) == 0 {
			return nil, "", errLayeringOnlyMask
		}
		return notes, info, nil
	}
	turn := upscaleContents(contents)
	if len(turn.images) == 0 {
		return nil, "", errUpscaleNoImage
	}
	request.Contents = turn.contents
	notes = turn.notes()
	config := *request.Config.ImageConfig
	if config.AspectRatio != "" {
		config.AspectRatio = ""
		notes = append(notes, upscaleAspectNote)
	}
	if config.Background != "" {
		config.Background = ""
		notes = append(notes, upscaleBackgroundNote)
	}
	if size := strings.TrimSpace(config.ImageSize); imageSize512(size) || strings.EqualFold(size, "1K") || size == "IMAGE_SIZE_ONE_K" || upscaleCustomSize.MatchString(size) {
		config.ImageSize = ""
		notes = append(notes, upscaleSizeNote)
	}
	if config.ImageSize == "" && imageSizeRank(entry.defaults.DefaultImageSize) < imageSizeRank("2K") {
		// 目录没有给出 2K 及以上的默认分辨率时编码层会补 1K，放大不收：改为不发尺寸，官方说明省略时按 2K 放大
		config.ImageSize = "auto"
	}
	if config.UpscaleSmallInput != "" {
		notes = append(notes, upscaleSmallInputNote(config.UpscaleSmallInput))
	}
	request.Config.ImageConfig = &config
	system := request.System
	if request.toolHints != "" {
		// 本服务为工具追加的要求随整组工具撤回（见 prepareImageTools），不算客户端写的
		system = request.clientSystem
	}
	if system != "" {
		notes = append(notes, upscaleSystemNote)
	}
	request.System, request.clientSystem, request.toolHints = "", "", ""
	return notes, info, nil
}

// taskRoles 为从图片任务要发送的内容里去掉的参考图角色：roles 为角色的说明的个数，masks 为其中一并去掉的遮罩图片的张数
type taskRoles struct{ roles, masks int }

// strip 返回一条消息去掉角色说明与遮罩图片之后的部分（新切片），去掉的计入 removed。底图照样是图片，只去掉它后面的说明
func (removed *taskRoles) strip(parts []Part) []Part {
	kept := make([]Part, 0, len(parts))
	for index, part := range parts {
		switch {
		case taskMask(parts, index):
			removed.masks++
		case index > 0 && taskImage(parts[index-1]) && (part.Text == ImageBaseReferenceText || part.Text == ImageMaskReferenceText):
			removed.roles++
		default:
			kept = append(kept, part)
		}
	}
	return kept
}

// notes 返回 task 去掉参考图角色的说明，没有去掉时为空
func (removed taskRoles) notes(task string) []string {
	if removed.roles == 0 {
		return nil
	}
	note := fmt.Sprintf("图片任务 %s 不收参考图角色（官方说明），%d 个角色的说明未发送", task, removed.roles)
	if removed.masks > 0 {
		note += fmt.Sprintf("，其中 %d 张遮罩图片一并未发送", removed.masks)
	}
	return []string{note}
}

// upscaleTurn 为放大任务整理后的对话：contents 为要发送的（没有图片可放大时为空），images 为要放大的图片，其余为去掉的内容的个数
type upscaleTurn struct {
	contents []Content
	images   []Part
	// texts、others 为留下的一轮里去掉的文字与不是图片的内容，messages 为这张图片之后整条去掉的消息
	texts, others, messages int
	taskRoles
}

// UpscaleImages 返回放大任务会放大的图片（按发送的顺序），协议层据此量输入图片的大小；没有时为空
func UpscaleImages(contents []Content) []Part {
	contents, _ = trimPrefillContinuation(contents)
	return upscaleContents(contents).images
}

// upscaleContents 按放大任务的要求整理对话（contents 已去掉本服务补的续写提示）：从后往前找最近一条带图片的消息，对话停在那里，之后的消息都不发。
// 是模型消息时原样留下（官方写法，连同前面的历史与签名）；是用户消息时它就是要放大的这一轮，去掉其中图片之外的内容，紧挨在前面的用户消息属于
// 同一轮，同样处理。只有空白文字的部分照原样（官方说明可以带）。不改动传入的切片
func upscaleContents(contents []Content) upscaleTurn {
	var turn upscaleTurn
	last := len(contents) - 1
	for last >= 0 && len(taskImages(contents[last])) == 0 {
		last--
	}
	if last < 0 {
		return turn
	}
	turn.messages = len(contents) - 1 - last
	if contents[last].Role == RoleAssistant {
		turn.images = taskImages(contents[last])
		turn.contents = contents[: last+1 : last+1]
		if turn.messages == 1 && blankContent(contents[last+1]) {
			turn.contents, turn.messages = contents, 0
		}
		return turn
	}
	first := last
	for first > 0 && contents[first-1].Role != RoleAssistant {
		first--
	}
	turn.contents = append(turn.contents, contents[:first]...)
	for _, content := range contents[first : last+1] {
		parts := turn.strip(content.Parts)
		if len(parts) == 0 {
			continue
		}
		content.Parts = parts
		turn.images = append(turn.images, taskImages(content)...)
		turn.contents = append(turn.contents, content)
	}
	return turn
}

// strip 返回要放大的这一轮里一条消息留下的部分，去掉的计入 turn
func (turn *upscaleTurn) strip(parts []Part) []Part {
	return slices.DeleteFunc(turn.taskRoles.strip(parts), func(part Part) bool {
		switch {
		case taskImage(part), blankPart(part):
			return false
		case part.Text != "":
			turn.texts++
		default:
			turn.others++
		}
		return true
	})
}

// notes 返回去掉对话内容的说明，每样一行
func (turn *upscaleTurn) notes() []string {
	var notes []string
	if turn.messages > 0 {
		notes = append(notes, fmt.Sprintf("图片任务 upscale 放大最近一条带图片的消息里的 %d 张图片：最后一轮没有可放大的图片，它之后的 %d 条消息未发送（官方说明放大的这一轮不能有文字）",
			len(turn.images), turn.messages))
	}
	if turn.texts > 0 {
		notes = append(notes, fmt.Sprintf("图片任务 upscale 的这一轮只收图片（官方说明），%d 段文字未发送", turn.texts))
	}
	if turn.others > 0 {
		notes = append(notes, fmt.Sprintf("图片任务 upscale 的这一轮只收图片（官方说明），%d 个不是图片的附件或工具内容未发送", turn.others))
	}
	return append(notes, turn.taskRoles.notes("upscale")...)
}

// layeringContents 按分层 SVG 任务的要求把对话整理成一条用户消息（contents 已去掉本服务补的续写提示），返回说明（没有去掉东西时为空）：
//   - 留下最后一轮用户消息（末尾连着的几条用户消息合成一条），去掉参考图角色的说明与遮罩图片（遮罩会被当成另一张输入图片，说明是改图的要求）。
//     里面没有别的图片时带上前面最近一条消息里的图片（“把刚才那张图分层”），排在最前；
//   - 历史停在带图片的模型消息时只发它的图片：前一条用户消息是生成那张图的要求，再发一次会重新画，不是分层；
//   - 历史停在没有图片的模型消息时，按它前面的最后一轮用户消息处理。
//
// 图片从模型消息搬到用户消息，去掉它的思考签名（签名只属于模型消息）。只有一条用户消息、没有角色时内容不变；去掉遮罩之后什么都不剩时返回空的对话。
// 不改动传入的切片
func layeringContents(contents []Content) ([]Content, []string) {
	end := len(contents)
	var parts []Part
	var removed taskRoles
	for end > 0 && contents[end-1].Role == RoleAssistant && len(parts) == 0 {
		end--
		parts = movedImages(contents[end])
	}
	carried := len(parts)
	start := end
	if carried == 0 {
		for start > 0 && contents[start-1].Role != RoleAssistant {
			start--
		}
		for _, content := range contents[start:end] {
			parts = append(parts, removed.strip(content.Parts)...)
		}
		if len(taskImages(Content{Parts: parts})) == 0 {
			for index := start - 1; index >= 0 && carried == 0; index-- {
				images := movedImages(contents[index])
				carried = len(images)
				parts = append(images, parts...)
			}
		}
	}
	switch {
	case len(parts) > 0:
	case removed.masks > 0:
		return nil, nil
	default:
		return contents, nil
	}
	var notes []string
	if dropped := len(contents) - (end - start); dropped > 0 {
		note := fmt.Sprintf("图片任务 svg_layering 只支持单轮对话（官方说明），其余 %d 条消息未发送", dropped)
		if carried > 0 {
			note += fmt.Sprintf("，带上了其中最近一条带图片的消息里的 %d 张图片", carried)
		}
		notes = append(notes, note)
	}
	return []Content{{Role: RoleUser, Parts: parts}}, append(notes, removed.notes(imageTaskSVG)...)
}

// movedImages 返回一条消息里的图片，去掉思考签名（搬进别的用户消息用）
func movedImages(content Content) []Part {
	images := taskImages(content)
	for index := range images {
		images[index].ThoughtSignature = ""
	}
	return images
}

// taskImages 返回一条消息里能交给图片任务的图片（新切片）：思考里的图片与遮罩不算
func taskImages(content Content) []Part {
	var images []Part
	for index, part := range content.Parts {
		if taskImage(part) && !taskMask(content.Parts, index) {
			images = append(images, part)
		}
	}
	return images
}

// taskMask 判断 parts[index] 是遮罩：图片后面紧跟着遮罩的说明
func taskMask(parts []Part, index int) bool {
	return taskImage(parts[index]) && index+1 < len(parts) && parts[index+1].Text == ImageMaskReferenceText
}

// taskImage 判断一个 part 是图片（内联、文件或外部地址），思考里的不算。文件没有写类型时按文件名的扩展名看，仍看不出时按图片算
func taskImage(part Part) bool {
	if part.Thought {
		return false
	}
	mimeType := ""
	switch {
	case part.InlineData != nil:
		mimeType = part.InlineData.MIME
	case part.ExternalMedia != nil:
		mimeType = part.ExternalMedia.MIME
	case part.File != nil:
		if mimeType = part.File.MIME; mimeType == "" {
			mimeType = mime.TypeByExtension(strings.ToLower(path.Ext(part.File.Name)))
		}
		if mimeType == "" {
			return true
		}
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/")
}

// blankPart 判断一个 part 只有空白文字（含只带签名的 part）
func blankPart(part Part) bool {
	return strings.TrimSpace(part.Text) == "" && part.InlineData == nil && part.ExternalMedia == nil && part.File == nil && part.FunctionCall == nil &&
		part.FunctionResult == nil && part.ExecutableCode == nil && part.CodeExecutionResult == nil
}

// blankContent 判断一条用户消息只有空白文字
func blankContent(content Content) bool {
	return content.Role != RoleAssistant && !slices.ContainsFunc(content.Parts, func(part Part) bool { return !blankPart(part) })
}

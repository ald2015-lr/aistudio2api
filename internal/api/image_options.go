package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// Nano Banana 3 一代图片模型（NB3 范围，见 aistudio.ImageV3Model）的背景与任务、以及 Chat 的图片设置在各协议中的写法：
//
//	Gemini         generationConfig.imageConfig {background, task}
//	               generationConfig.responseFormat[].image {background}（与 imageConfig.background 按出现顺序合并，后写的优先；
//	               宽高比与尺寸照旧由 responseFormat.image 整个替换 imageConfig 的）
//	OpenAI Chat    顶层 image_config {aspect_ratio, image_size, background, task}（本服务的扩展字段，OpenAI SDK 的 extra_body 会合并到顶层）；
//	               output_format、output_compression 暂不支持（写一行说明，按模型原样返回）
//
// 取值：background 为 auto、opaque、transparent（不分大小写，可带 BACKGROUND_ 前缀，BACKGROUND_UNSPECIFIED 按没写）；task 为 upscale、
// svg_layering（不分大小写，TASK_UNSPECIFIED 按没写）；null 与省略为没写。Chat 的 image_size 去掉首尾空白，512、1k、2k、4k、8k 不分大小写
// 换成 512、1K、2K、4K、8K，auto 只对 NB3 范围有意义（由编码层省略尺寸），其他写法（如 768x512）原样发送。
//
// Gemini 的背景与任务只对合并目录判为 NB3 范围的模型解析与校验，写错时 400（文案不回显客户端的值）；其他模型不解析、不报错，写一行请求说明，
// 发出的请求与没写时相同。Chat 的 image_config 按合并目录分三种：不是图片模型（含目录取不到、查不到）时不解析、整个丢掉，发出的请求与没写时
// 相同（图片设置非 nil 会关掉自动工具、包裹、续写、额度用完改用与随机后缀，所以必须在这里丢掉）；不在 NB3 范围的图片模型只取宽高比与分辨率
// （类型不对的不取、auto 按没写），背景与任务丢掉，不报错；NB3 范围全部校验，写错时 400。收下的值写进 Config.ImageConfig，发送前再按所选账户的
// 目录与通道决定发不发（Build 不带背景与任务、账户没有能力码 102 不带背景、账户不在 NB3 范围不带任务与 Chat 的 image_size auto，见
// aistudio.prepareImageConfigForAccount）。countTokens 不看这些字段（计数不看 generationConfig）

// 报错与说明里的字段前缀
const (
	geminiImageConfigField         = "generationConfig.imageConfig"
	geminiImageResponseFormatField = "generationConfig.responseFormat.image"
	chatImageConfigField           = "image_config"
)

// imageOptionRaw 为一处图片参数的原文与它所在的字段（报错与说明用）
type imageOptionRaw struct {
	field string
	raw   json.RawMessage
}

// imageRequestOptions 为协议层收到、要按合并目录决定是否生效的图片参数原文。Gemini 的宽高比与尺寸照旧在 toGenerateRequest 写进
// Config.ImageConfig（与原先逐字节相同），这里只放新字段：一律按原文收下（类型不对的值对其他模型不报错），只在 NB3 范围才解析
type imageRequestOptions struct {
	// field 为任务所在的字段（报错用）：Gemini 为 "generationConfig.imageConfig"，Chat 为 "image_config"（这时只看 chat）
	field string
	// chat 为 Chat 顶层 image_config 原文
	chat json.RawMessage
	// background 为各处背景原文：imageConfig.background，再依次为各项 responseFormat.image.background（后写的优先）
	background []imageOptionRaw
	// task 为 imageConfig.task 原文
	task json.RawMessage
}

// imageOptionPresent 判断原文写了值：省略与 null 为没写
func imageOptionPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// writtenFields 返回写了值的字段（说明用，按 imageConfig.background、imageConfig.task、responseFormat.image.background 的先后，去重）；
// 都没写时为空
func (options imageRequestOptions) writtenFields() []string {
	var fields []string
	add := func(field string) {
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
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

// applyImageOptions 在 prepareGenerate 之后调用（模型名已解析），按合并目录决定 NB3 才生效的图片参数（Chat 的 image_config 见
// applyChatImageConfig）：没写任何新字段时直接返回（不查目录、不改请求）；NB3 范围内解析与校验，写错返回英文参数错误（调用方按 400 返回），
// 收下的值写进 Config.ImageConfig（先复制再改）；不在范围（含合并目录取不到、查不到这个模型）时不解析、不改请求，写一行请求说明
func (s *server) applyImageOptions(ctx context.Context, request *aistudio.GenerateRequest, options imageRequestOptions) error {
	if options.field == chatImageConfigField {
		return s.applyChatImageConfig(ctx, request, options.chat)
	}
	fields := options.writtenFields()
	if len(fields) == 0 {
		return nil
	}
	model, ok := s.requestCatalogModel(ctx, request.Model)
	if !ok || !aistudio.ImageV3Model(model) {
		name := strings.TrimSpace(request.Model)
		if ok {
			name = model.ID
		}
		request.Notes = append(request.Notes, imageOptionsIgnoredNote(fields, name))
		return nil
	}
	// 每一处都校验；合法的非空值后写的优先（responseFormat.image 只覆盖背景，没写背景时保留 imageConfig 的）
	background := ""
	for _, item := range options.background {
		value, valid := imageBackgroundValue(item.raw)
		if !valid {
			return fmt.Errorf("%s: background must be auto, opaque or transparent", item.field)
		}
		if value != "" {
			background = value
		}
	}
	task, valid := imageTaskValue(options.task)
	if !valid {
		return fmt.Errorf("%s: task must be upscale or svg_layering", options.field)
	}
	if background == "" && task == "" {
		return nil
	}
	// 先复制再改：不动协议层其他地方可能还持有的图片设置
	var image aistudio.ImageConfig
	if request.Config.ImageConfig != nil {
		image = *request.Config.ImageConfig
	}
	if background != "" {
		image.Background = background
	}
	if task != "" {
		image.Task = task
	}
	request.Config.ImageConfig = &image
	return nil
}

// chatImageConfig 为 Chat 顶层 image_config 的各项原文：一律按原文收下（类型不对的值对其他模型不报错），按合并目录判定之后才解析；其余键忽略
type chatImageConfig struct {
	AspectRatio json.RawMessage `json:"aspect_ratio"`
	ImageSize   json.RawMessage `json:"image_size"`
	Background  json.RawMessage `json:"background"`
	Task        json.RawMessage `json:"task"`
	// OutputFormat、OutputCompression 暂不支持：只用来写一行说明
	OutputFormat      json.RawMessage `json:"output_format"`
	OutputCompression json.RawMessage `json:"output_compression"`
}

// Chat image_config 按合并目录丢掉或暂不支持时写进请求日志的说明（docs/logging.md “API 请求”一节）
const (
	// chatImageOptionsIgnoredNote：不在 NB3 范围的图片模型写了背景或任务
	chatImageOptionsIgnoredNote = "image_config.background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效"
	// chatImageOutputUnsupportedNote：图片模型写了输出格式或压缩质量（本服务还不转换格式）
	chatImageOutputUnsupportedNote = "image_config.output_format、output_compression 暂不支持，按模型原样返回"
)

// chatImageConfigNotImageNote 为 Chat 的 image_config 发给不是图片模型（含合并目录里查不到、目录取不到）时的说明
func chatImageConfigNotImageNote(model string) string {
	return fmt.Sprintf("image_config 只对图片模型生效（%s 不是图片模型），已忽略，发出的请求与没写时相同", model)
}

// chatImageText 读取 image_config 里一项字符串原文（去掉首尾空白）：省略与 null 为空串；不是字符串时 ok 为假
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

// applyChatImageConfig 按合并目录整理 Chat 顶层 image_config（raw 为原文）：省略与 null 时直接返回（不查目录、不改请求）。
//   - 不是图片模型（没有 image_route、带 video_route，含合并目录取不到、查不到）：不解析、不改请求（图片设置保持 nil，自动工具、包裹、续写、
//     额度用完改用与随机后缀照旧），写一行说明；
//   - 不在 NB3 范围的图片模型：只取 aspect_ratio、image_size（不是字符串与空串不取，image_size 为 auto 时按没写），background、task 写了值时
//     写一行说明，不报错；原文不是对象时什么也不取；
//   - NB3 范围：原文须是对象，宽高比与分辨率须是字符串，背景与任务的取值同 Gemini，写错返回英文参数错误（调用方按 400 返回，文案不回显客户端的
//     值）；image_size 为 auto 时原样交给编码层并标上 ChatSizeAuto（所选账户不在 NB3 范围时不发送）。
//
// 图片模型写了 output_format、output_compression 时写一行“暂不支持”的说明。取到的值都为空时不建图片设置（NB3 由编码层补默认分辨率）；
// 写进的图片设置标上 FromChat（发送前清空后整个去掉）
func (s *server) applyChatImageConfig(ctx context.Context, request *aistudio.GenerateRequest, raw json.RawMessage) error {
	if !imageOptionPresent(raw) {
		return nil
	}
	model, ok := s.requestCatalogModel(ctx, request.Model)
	if !ok || !model.Capabilities["image_route"] || model.Capabilities["video_route"] {
		name := strings.TrimSpace(request.Model)
		if ok {
			name = model.ID
		}
		request.Notes = append(request.Notes, chatImageConfigNotImageNote(name))
		return nil
	}
	v3 := aistudio.ImageV3Model(model)
	var fields chatImageConfig
	if err := json.Unmarshal(raw, &fields); err != nil {
		// 各项都按原文收下，只有原文不是对象时出错
		if v3 {
			return fmt.Errorf("%s must be an object", chatImageConfigField)
		}
		return nil
	}
	aspect, aspectValid := chatImageText(fields.AspectRatio)
	size, sizeValid := chatImageText(fields.ImageSize)
	size = chatImageSize(size)
	var background, task string
	if v3 {
		if !aspectValid {
			return fmt.Errorf("%s.aspect_ratio must be a string", chatImageConfigField)
		}
		if !sizeValid {
			return fmt.Errorf("%s.image_size must be a string", chatImageConfigField)
		}
		var valid bool
		if background, valid = imageBackgroundValue(fields.Background); !valid {
			return fmt.Errorf("%s.background must be auto, opaque or transparent", chatImageConfigField)
		}
		if task, valid = imageTaskValue(fields.Task); !valid {
			return fmt.Errorf("%s.task must be upscale or svg_layering", chatImageConfigField)
		}
	} else {
		// 不在 NB3 范围：auto 字样不发给不认它的模型；背景与任务丢掉
		if strings.EqualFold(size, "auto") {
			size = ""
		}
		if imageOptionPresent(fields.Background) || imageOptionPresent(fields.Task) {
			request.Notes = append(request.Notes, chatImageOptionsIgnoredNote)
		}
	}
	if imageOptionPresent(fields.OutputFormat) || imageOptionPresent(fields.OutputCompression) {
		request.Notes = append(request.Notes, chatImageOutputUnsupportedNote)
	}
	if aspect == "" && size == "" && background == "" && task == "" {
		return nil
	}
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
	request.Config.ImageConfig = &image
	return nil
}

// requestCatalogModel 按合并目录（别名目录，见 aliasCatalogFor）解析请求模型，long-、full- 前缀与后缀写法同 resolveRequestPrefixes；
// 解析不到时再按目录别名（capability_options.aliases，见 catalogAliasModel）查：NB3 若有不含原名的目录别名，客户端用别名请求时生成服务按
// 别名换成正式 ID（aistudio.AccountPool.CanonicalModelIDIn）照常按 NB3 生成，这里也要认出来，背景与任务才生效、写错才报错。
// 目录取不到或都查不到时 ok 为假（按“不在 NB3 范围”处理）。aliasCatalogFor 在 applyModelAlias 里刚调过，这里命中同一份快照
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

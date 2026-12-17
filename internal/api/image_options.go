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

// Nano Banana 3 一代图片模型（NB3 范围，见 aistudio.ImageV3Model）的背景与任务在各协议中的写法：
//
//	Gemini         generationConfig.imageConfig {background, task}
//	               generationConfig.responseFormat[].image {background}（与 imageConfig.background 按出现顺序合并，后写的优先；
//	               宽高比与尺寸照旧由 responseFormat.image 整个替换 imageConfig 的）
//
// 取值：background 为 auto、opaque、transparent（不分大小写，可带 BACKGROUND_ 前缀，BACKGROUND_UNSPECIFIED 按没写）；task 为 upscale、
// svg_layering（不分大小写，TASK_UNSPECIFIED 按没写）；null 与省略为没写。
//
// 只对合并目录判为 NB3 范围的模型解析与校验，写错时 400（文案不回显客户端的值）；其他模型不解析、不报错，写一行请求说明，发出的请求与没写时
// 相同。收下的值写进 Config.ImageConfig，发送前再按所选账户的目录与通道决定发不发（Build 不带、账户没有能力码 102 不带背景、账户不在
// NB3 范围不带任务，见 aistudio.prepareImageConfigForAccount）。countTokens 不看这些字段（计数不看 generationConfig）

// 报错与说明里的字段前缀
const (
	geminiImageConfigField         = "generationConfig.imageConfig"
	geminiImageResponseFormatField = "generationConfig.responseFormat.image"
)

// imageOptionRaw 为一处图片参数的原文与它所在的字段（报错与说明用）
type imageOptionRaw struct {
	field string
	raw   json.RawMessage
}

// imageRequestOptions 为协议层收到、要按合并目录决定是否生效的图片参数原文。Gemini 的宽高比与尺寸照旧在 toGenerateRequest 写进
// Config.ImageConfig（与原先逐字节相同），这里只放新字段：一律按原文收下（类型不对的值对其他模型不报错），只在 NB3 范围才解析
type imageRequestOptions struct {
	// field 为任务所在的字段（报错用）："generationConfig.imageConfig"
	field string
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

// applyImageOptions 在 prepareGenerate 之后调用（模型名已解析），按合并目录决定 NB3 才生效的图片参数：没写任何新字段时直接返回（不查目录、
// 不改请求）；NB3 范围内解析与校验，写错返回英文参数错误（调用方按 400 返回），收下的值写进 Config.ImageConfig（先复制再改）；
// 不在范围（含合并目录取不到、查不到这个模型）时不解析、不改请求，写一行请求说明
func (s *server) applyImageOptions(ctx context.Context, request *aistudio.GenerateRequest, options imageRequestOptions) error {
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

package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

var capabilityNames = map[int64]string{
	1:  "chat_model",
	9:  "code_execution",
	10: "function_declarations",
	12: "google_search",
	13: "browse",
	20: "video_route",
	21: "image_route",
	25: "thinking",
	26: "live_route",
	35: "thinking_budget",
	37: "speech_route",
	43: "media_resolution",
	46: "speech_translation",
	47: "aspect_ratio",
	49: "output_resolution",
	52: "thinking_level",
	53: "music_route",
	54: "image_search",
	58: "google_maps",
	// 59 为思考摘要（官网 Deep Research 等的 Thinking summaries 开关，上游 Mag1cFall/AIStudio2API 591c81f 起称 thinking_summaries）：
	// 会思考的普通文本模型也会带，不表示经 Interaction 生成；是否经 Interaction 生成只看 field 79（interactions_api）
	59: "thinking_summaries",
	74: "transcription_word_timestamps",
	76: "transcription_language_codes",
	77: "transcription_output",
	80: "transcription_speaker_labels",
	81: "transcription_custom_vocabulary",
	84: "transcription_smart",
	85: "speech_metadata",
	// 91 为官网自动续写（Output length 上限到 inputTokenLimit，单轮 32768，超过时分多轮续写，如 gemini-4-argon）
	91: "output_continuation",
}

var secondaryCapabilityNames = map[int64]string{}

var aspectRatios = map[int64]string{
	1: "1:1", 2: "9:16", 3: "16:9", 4: "3:4", 5: "4:3",
	6: "3:2", 7: "2:3", 8: "5:4", 9: "4:5", 10: "21:9",
	11: "9:21", 12: "1:4", 13: "4:1", 14: "1:8", 15: "8:1",
}

var imageResolutions = map[int64]string{1: "1K", 2: "2K", 3: "4K", 4: "512"}
var videoDurations = map[int64]string{1: "5", 2: "6", 3: "7", 4: "8", 5: "4"}
var videoResolutions = map[int64]string{1: "720p", 2: "1080p", 3: "4k", 4: "368p", 5: "360p"}

// videoFrameRates 为视频能力 field 71 子索引 11 的帧率编号（Omni 只有 1，即官网灰色不可选的 24fps）
var videoFrameRates = map[int64]string{1: "24fps"}

// videoTasks 为模型目录 field 85 的视频任务编号（官网 Advanced 的 Video task），名称取 Interactions API video_config.task
var videoTasks = map[int64]string{1: "text_to_video", 2: "image_to_video", 3: "reference_to_video", 4: "edit", 5: "extend"}

// videoInputs 为视频能力 field 71 子索引 7 中的输入方式编号，4 为起始帧与尾帧，5 为参考图
var videoInputs = map[int64]string{4: "frames", 5: "reference_images"}

// videoDurationRangeNames 为视频能力 field 71 子索引 10（时长滑块）各项的名称，依次为下限、上限、步长与默认值
var videoDurationRangeNames = []string{"min", "max", "step", "default"}

// GenerationDefaults 保存 ListModels 返回的生成默认值
type GenerationDefaults struct {
	MaxOutputTokens      int64
	Temperature          *float64
	TopP                 *float64
	TopK                 *int
	Thinking             bool
	ThinkingBudget       bool
	ThinkingLevel        bool
	DefaultThinkingLevel int64
	ThinkingLevels       []int64
	// ImageRoute 表示图像生成模型（官网 GenerateContent 走扩展约束）
	ImageRoute bool
	// OutputResolution 表示支持输出分辨率（官网会带 imageConfig 与扩展槽位）
	OutputResolution bool
	// NoEnhancedCivicAnswers 表示 ListModels 主能力码（field 65）不含 18（EnhancedCivicAnswers）：GenerateContent 的 GenerationConfig
	// 第 14 项（config[13]）不发送（见 encodeGenerationConfig，原项目 v0.3.17 照官网对齐）。写成否定是为了零值照旧发送：
	// 目录解析出的默认值按能力码填写；手工构造、不带目录信息的默认值（Playground 生成总是先取到目录条目，只有测试与 Build 的参数校验
	// 会这样）与改前一样发送。不参与目录内容键（json:"-"）：它完全由能力码推出，能力码已在 Model.Capabilities 里，
	// 加这一项不改变 catalogContentKey，写盘缓存不会因此整体重写
	NoEnhancedCivicAnswers bool `json:"-"`
	// InteractionStream 表示官网经 CreateInteractionStream 生成的模型
	InteractionStream bool
	// VideoResolution 为视频输出分辨率选项（video_output_resolutions）的第一项，即官网 Omni 的默认分辨率；
	// Interaction 视频输出格式没有指定分辨率时使用
	VideoResolution string
	// ContinuedOutputTokens 为有官网自动续写能力（能力码 91）的模型的输出总上限（模型目录的 inputTokenLimit），其他模型为 0。
	// 用于模型名带 long-、full- 前缀的请求（见 continuation.go），以及经 Playground 发送、客户端给出的最大输出超过 32768 的不带前缀的请求
	// （照官网分段，见 legacy_long.go 的 plainOfficialRequest）；其余不带前缀的请求仍按 MaxOutputTokens 发送
	ContinuedOutputTokens int64
	// 以下 DefaultImageSize、EightK、ImageV3、NoMaxOutputTokens 四项只对 NB3 范围（见 ImageV3Model）的目录行写入，不在范围的行
	// 为零值，与原先相同：目录内容键（catalogContentKey）、共用目录与合并结果都不变。InteractionConfigIgnored、ImageBackground、
	// ImageMaxOutputOptional 不限 NB3 范围（不在范围的行也可能为真），各自的取值范围见字段注释；只想对 NB3 生效时还要看 ImageV3。
	// DefaultImageSize 为目录 field 91 换算后的默认分辨率（NB3 为 2K），编码时客户端没有指定尺寸就用它（见 encodeImageV3Config）；
	// EightK 为分辨率列表（field 77）含码 5（8K）。两项进内容键（omitempty），只差默认分辨率或 8K 的两份含 NB3 的目录不共用一份
	DefaultImageSize string `json:",omitempty"`
	EightK           bool   `json:",omitempty"`
	// InteractionConfigIgnored 表示这一行是图片模型（能力码 21、没有视频码 20）却带会让它算作 Interaction 模型的 field 79，
	// 按 GenerateContent 发送并写一行说明（见 interactionConfig.ignoredForImage）；不限 NB3 范围，任何这样的图片行都为真。
	// 只影响请求说明，放进内容键免得共用目录后说明写错
	InteractionConfigIgnored bool `json:",omitempty"`
	// ImageV3 表示这一行属于 NB3 范围（ImageV3Model），编码只看它；ImageBackground 为能力码 102（能指定背景），不限 NB3 范围：
	// 任何带码 102 的行都为真，包括不是图片模型的行。都由能力码与 field 91 推出（field 91 只有在 2K 及以上时才可能让 ImageV3 为真，
	// 那时 DefaultImageSize 已进内容键），不进内容键
	ImageV3         bool `json:"-"`
	ImageBackground bool `json:"-"`
	// NoMaxOutputTokens 表示 NB3 范围的模型目录没有能力码 64：GenerationConfig 第 4 项（最大输出）不发送，与官网相同。写成否定是为了零值
	// 照旧发送（同 NoEnhancedCivicAnswers）；只对 NB3 范围为真
	NoMaxOutputTokens bool `json:"-"`
	// ImageMaxOutputOptional 表示图片模型（能力码 21、没有视频码 20）没有能力码 64：不限 NB3 范围，没有码 64 的旧图片模型都为真，
	// 目录带输出上限（field 6）的也一样。只在编码时“本来会因目录没有输出上限而本地报错”的情形下看它（见 imageMaxOutputFallback），
	// 平时不影响发送。完全由能力码推出，不进内容键
	ImageMaxOutputOptional bool `json:"-"`
}

// imageDefaultResolutions 为模型目录 field 91（默认分辨率）的编号，与上游相同（5 为 8K）
var imageDefaultResolutions = map[int64]string{1: "1K", 2: "2K", 3: "4K", 4: "512", 5: "8K"}

type modelEntry struct {
	model    Model
	defaults GenerationDefaults
}

type modelCatalog struct {
	models  []Model
	entries map[string]modelEntry
	// raw 为 ListModels 经稀疏数组展开后的原文：模型目录写盘缓存保存它，恢复时用同一个解析器重新解析（解析器升级后自动按新逻辑）。
	// contentKey 为解析结果的内容键（见 catalogContentKey），相同内容的账户共用一份只读目录（见 Client.shareCatalogLocked）
	raw        []byte
	contentKey string
}

// ParseModels 解码 ListModels 的现场数组协议
func ParseModels(source io.Reader) ([]Model, error) {
	catalog, err := parseModelCatalog(source)
	if err != nil {
		return nil, err
	}
	return cloneModels(catalog.models), nil
}

func parseModelCatalog(source io.Reader) (modelCatalog, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return modelCatalog{}, fmt.Errorf("读取 ListModels: %w", err)
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return modelCatalog{}, withMethod(err, "ListModels")
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return modelCatalog{}, &ProtocolEvidenceError{Method: "ListModels", Path: "$[0]", Detail: "缺少模型列表", Raw: raw}
	}
	rows, err := rawArray(root[0], "$[0]", raw)
	if err != nil {
		return modelCatalog{}, withMethod(err, "ListModels")
	}
	catalog := modelCatalog{models: make([]Model, 0, len(rows)), entries: make(map[string]modelEntry, len(rows)), raw: raw}
	for index, rowRaw := range rows {
		entry, err := decodeModelRow(rowRaw, index)
		if err != nil {
			return modelCatalog{}, err
		}
		if _, exists := catalog.entries[entry.model.ID]; exists {
			return modelCatalog{}, &ProtocolEvidenceError{Method: "ListModels", Path: fmt.Sprintf("$[0][%d][0]", index), Detail: "模型 ID 重复", Raw: rowRaw}
		}
		catalog.models = append(catalog.models, entry.model)
		catalog.entries[entry.model.ID] = entry
	}
	return catalog, nil
}

// interactionConfig 为模型目录 field 79（下标 78）InteractionConfig：field 3 为后台任务（0、1 与 false、true 都认），
// field 4 类型 1 为 agent、2 为模型
type interactionConfig struct {
	present    bool
	kind       int64
	background bool
}

// decodeInteractionConfig 读模型目录行的 field 79；没有这项配置时 present 为假
func decodeInteractionConfig(row []json.RawMessage, path string, evidence json.RawMessage) (interactionConfig, error) {
	raw := rawAt(row, 78)
	if isJSONNull(raw) {
		return interactionConfig{}, nil
	}
	values, err := rawArray(raw, path+"[78]", evidence)
	if err != nil {
		return interactionConfig{}, withMethod(err, "ListModels")
	}
	kind, err := optionalIntField(values, 3, path+"[78]", evidence)
	if err != nil {
		return interactionConfig{}, err
	}
	config := interactionConfig{present: true, kind: kind}
	if value := rawAt(values, 2); !isJSONNull(value) {
		if config.background, err = rawBool(value, path+"[78][2]", evidence); err != nil {
			return interactionConfig{}, withMethod(err, "ListModels")
		}
	}
	return config, nil
}

// stream 判断模型经 CreateInteractionStream 生成：类型为模型且不是后台任务（如 gemini-omni-1.1-flash 的 [null,null,false,2]）
func (config interactionConfig) stream() bool {
	return config.present && config.kind == 2 && !config.background
}

// interactionOnly 判断模型只经 Interactions 生成（能力 interactions_api：不是普通文本对话模型、不接模型名后缀与 long- 续写、不走 Build、
// 不作为额度用完改用的目标、媒体按 Interaction 的方式上传）：带 field 79，且不是“类型为模型、field 3 为真”的配置。
// 2026-11 起 Google 逐个账户给 gemini-4-argon、gemini-4-neon 等普通文本模型加上 [null,null,1,2]：它们照常经 GenerateContent 生成
// （stream 为假），原先只要带 field 79 就标成 interactions_api，带后缀的名称（gemini-4-neon-medium）不再解析、原名转发后以模型不存在 404，
// 这些模型也被排出 Build 通道与改用目标。Omni（field 3 为 false）与 agent（类型 1）照旧
func (config interactionConfig) interactionOnly() bool {
	return config.present && !(config.kind == 2 && config.background)
}

// ignoredForImage 判断图片模型（能力码 21、没有视频码 20）的 field 79 不生效：按普通 GenerateContent 图片模型处理（不打 interactions_api、
// 不经 CreateInteractionStream），编码时写一行说明（见 nb3Notes）。官网图片模型照常经 GenerateContent 生成，按现有资料没有带 field 79 的
// 图片模型；万一 Google 给 NB3 一类模型加上 Omni 那样的 [null,null,false,2]，原先会被当成 Interaction 模型（去掉工具、按 Interaction
// 上传媒体、不走 Build、编码成 CreateInteractionStream），图片请求就发不对。只看已经让它生效的两种配置（interactionOnly、stream）；
// Omni（能力码 1、25、52、59，没有 21）与 [null,null,1,2] 的文本模型不受影响
func (config interactionConfig) ignoredForImage(capabilities map[string]bool) bool {
	return config.present && capabilities["image_route"] && !capabilities["video_route"] && (config.interactionOnly() || config.stream())
}

func decodeModelRow(raw json.RawMessage, rowIndex int) (modelEntry, error) {
	path := fmt.Sprintf("$[0][%d]", rowIndex)
	row, err := rawArray(raw, path, raw)
	if err != nil {
		return modelEntry{}, withMethod(err, "ListModels")
	}
	wireName, err := requiredStringField(row, 0, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	displayName, err := requiredStringField(row, 3, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	description, err := optionalStringField(row, 4, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	inputLimit, err := optionalIntField(row, 5, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	outputLimit, err := optionalIntField(row, 6, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	methods, err := stringSliceField(row, 7, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	capabilityCodes, err := intSliceField(row, 64, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	secondaryCodes, err := intSliceField(row, 74, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	capabilities := make(map[string]bool)
	for _, code := range capabilityCodes {
		name, known := capabilityNames[code]
		if known {
			capabilities[name] = true
		}
		capabilities["capability_code_"+strconv.FormatInt(code, 10)] = true
	}
	for _, code := range secondaryCodes {
		if name, known := secondaryCapabilityNames[code]; known {
			capabilities[name] = true
		}
		capabilities["secondary_capability_code_"+strconv.FormatInt(code, 10)] = true
	}
	interaction, err := decodeInteractionConfig(row, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	if interaction.interactionOnly() && !interaction.ignoredForImage(capabilities) {
		capabilities["interactions_api"] = true
	}
	accessModes, err := intSliceField(row, 82, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	paidCode, err := optionalIntField(row, 77, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	options, err := decodeCapabilityOptions(row, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	id := strings.TrimPrefix(wireName, "models/")
	if id == "" {
		return modelEntry{}, &ProtocolEvidenceError{Method: "ListModels", Path: path + "[0]", Detail: "模型 ID 为空", Raw: raw}
	}
	model := Model{
		ID:                id,
		Name:              displayName,
		Description:       description,
		Methods:           append([]string(nil), methods...),
		InputTokenLimit:   inputLimit,
		OutputTokenLimit:  outputLimit,
		Capabilities:      capabilities,
		CapabilityOptions: options,
		AccessModes:       append([]int64(nil), accessModes...),
		Paid:              paidCode == 2,
	}
	defaults, err := decodeGenerationDefaults(row, path, raw, capabilities)
	if err != nil {
		return modelEntry{}, err
	}
	if resolutions := options["video_output_resolutions"]; len(resolutions) > 0 {
		defaults.VideoResolution = resolutions[0]
	}
	if capabilities["output_continuation"] {
		defaults.ContinuedOutputTokens = inputLimit
	}
	model.ExtraHighThinking = extraHighThinkingSupported(defaults)
	decodeImageV3Fields(row, &model, &defaults)
	return modelEntry{model: model, defaults: defaults}, nil
}

// decodeImageV3Fields 按 NB3 范围（见 ImageV3Model）写目录行的新字段（ImageBackground、ImageMaxOutputOptional 不看范围，
// 见 GenerationDefaults 的字段注释）。field 91（默认分辨率）与分辨率列表（field 77）里的码 5（8K）
// 先只读进局部变量：判定本身要用 field 91，先按换算出的默认分辨率算一次 ImageV3Model，属于范围才写 Model.ImageEightK 与
// GenerationDefaults 的 DefaultImageSize、EightK，不属于范围时把 Model.ImageDefaultSize 清空，四项都是零值，与原先相同
// （带 field 91=1 或分辨率列表含码 5 的旧图片模型，目录内容键、共用目录与合并结果都不变）。
// field 91 容错读取：不是整数（字符串、对象、数组）或不在编号表里就当没有，不让整份目录失败；分辨率列表的形状不对时
// decodeCapabilityOptions 已经整份报错，这里不再重复
func decodeImageV3Fields(row []json.RawMessage, model *Model, defaults *GenerationDefaults) {
	defaultSize := ""
	if code, ok := lenientIntAt(row, 90); ok {
		defaultSize = imageDefaultResolutions[code]
	}
	eightK := len(lenientMappedCodes(rawAt(row, 76), map[int64]string{5: "8K"})) > 0
	model.ImageDefaultSize = defaultSize
	v3 := ImageV3Model(*model)
	if v3 {
		model.ImageEightK = eightK
		defaults.DefaultImageSize = defaultSize
		defaults.EightK = eightK
	} else {
		model.ImageDefaultSize = ""
	}
	caps := model.Capabilities
	defaults.ImageV3 = v3
	defaults.ImageBackground = caps["capability_code_102"]
	defaults.NoMaxOutputTokens = v3 && !caps["capability_code_64"]
	defaults.ImageMaxOutputOptional = caps["image_route"] && !caps["video_route"] && !caps["capability_code_64"]
}

// lenientIntAt 读目录行下标 index 的整数；缺位、null、不是 JSON 整数（带引号的字符串、对象、数组、小数）时 ok 为假，不报协议错误：
// 用于官网后来加的可选目录项，形状变化时只当没有这一项
func lenientIntAt(row []json.RawMessage, index int) (int64, bool) {
	raw := bytes.TrimSpace(rawAt(row, index))
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return 0, false
	}
	value, err := strconv.ParseInt(string(raw), 10, 64)
	return value, err == nil
}

func decodeCapabilityOptions(row []json.RawMessage, path string, evidence json.RawMessage) (map[string][]string, error) {
	options := make(map[string][]string)
	aliases, err := decodeAliases(rawAt(row, 56), path+"[56]", evidence)
	if err != nil {
		return nil, err
	}
	appendOption(options, "aliases", aliases)
	voices, err := decodeFirstStrings(rawAt(row, 66), path+"[66]", evidence)
	if err != nil {
		return nil, err
	}
	appendOption(options, "voices", voices)
	imageRatios, err := decodeMappedCodes(rawAt(row, 75), path+"[75]", evidence, aspectRatios)
	if err != nil {
		return nil, err
	}
	appendOption(options, "image_aspect_ratios", imageRatios)
	imageSizes, err := decodeMappedCodes(rawAt(row, 76), path+"[76]", evidence, imageResolutions)
	if err != nil {
		return nil, err
	}
	appendOption(options, "image_output_resolutions", imageSizes)
	videoRaw := rawAt(row, 70)
	if !isJSONNull(videoRaw) {
		video, err := rawArray(videoRaw, path+"[70]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		ratios, err := decodeMappedCodes(rawAt(video, 4), path+"[70][4]", evidence, aspectRatios)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_aspect_ratios", ratios)
		durations, err := decodeMappedCodes(rawAt(video, 5), path+"[70][5]", evidence, videoDurations)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_durations_seconds", durations)
		resolutions, err := decodeMappedCodes(rawAt(video, 9), path+"[70][9]", evidence, videoResolutions)
		if err != nil {
			return nil, err
		}
		// 子索引 7 含编号 3（分辨率可选）而子索引 9 没有列出分辨率时，官网提供 720p、1080p、4k（与上游 Mag1cFall/AIStudio2API 相同）
		if len(resolutions) == 0 && len(lenientMappedCodes(rawAt(video, 7), map[int64]string{3: "resolution"})) > 0 {
			resolutions = []string{"720p", "1080p", "4k"}
		}
		appendOption(options, "video_output_resolutions", resolutions)
		// 以下几项来自 Omni 的视频能力：取值不是预期的整数数组时只省略该项，不让整个模型目录解析失败
		appendOption(options, "video_inputs", lenientMappedCodes(rawAt(video, 7), videoInputs))
		// 子索引 10 为时长滑块的下限、上限、步长与默认值（秒），记为 min=、max=、step=、default=
		durationRange := lenientMappedCodes(rawAt(video, 10), nil)
		if len(durationRange) > len(videoDurationRangeNames) {
			durationRange = durationRange[:len(videoDurationRangeNames)]
		}
		for index := range durationRange {
			durationRange[index] = videoDurationRangeNames[index] + "=" + durationRange[index]
		}
		appendOption(options, "video_duration_range", durationRange)
		appendOption(options, "video_frame_rates", lenientMappedCodes(rawAt(video, 11), videoFrameRates))
	}
	appendOption(options, "video_tasks", lenientMappedCodes(rawAt(row, 84), videoTasks))
	if len(options) == 0 {
		return nil, nil
	}
	return options, nil
}

func decodeGenerationDefaults(row []json.RawMessage, path string, evidence json.RawMessage, capabilities map[string]bool) (GenerationDefaults, error) {
	defaults := GenerationDefaults{
		Thinking: capabilities["thinking"], ThinkingBudget: capabilities["thinking_budget"],
		ThinkingLevel: capabilities["thinking_level"], DefaultThinkingLevel: 2,
		ImageRoute: capabilities["image_route"], OutputResolution: capabilities["output_resolution"],
		NoEnhancedCivicAnswers: !capabilities["capability_code_18"],
	}
	maxOutput, err := optionalIntField(row, 6, path, evidence)
	if err != nil {
		return GenerationDefaults{}, err
	}
	defaults.MaxOutputTokens = maxOutput
	if raw := rawAt(row, 8); !isJSONNull(raw) {
		value, err := rawFloat64(raw, path+"[8]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		defaults.Temperature = &value
	}
	if raw := rawAt(row, 9); !isJSONNull(raw) {
		value, err := rawFloat64(raw, path+"[9]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		defaults.TopP = &value
	}
	if raw := rawAt(row, 10); !isJSONNull(raw) {
		value, err := rawInt64(raw, path+"[10]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		converted := int(value)
		defaults.TopK = &converted
	}
	interaction, err := decodeInteractionConfig(row, path, evidence)
	if err != nil {
		return GenerationDefaults{}, err
	}
	// 图片模型的 field 79 不生效（见 interactionConfig.ignoredForImage）：不经 CreateInteractionStream，编码时写一行说明
	ignored := interaction.ignoredForImage(capabilities)
	defaults.InteractionStream = interaction.stream() && !ignored
	defaults.InteractionConfigIgnored = ignored
	if raw := rawAt(row, 71); !isJSONNull(raw) {
		thinking, err := rawArray(raw, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		level, err := optionalIntField(thinking, 5, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, err
		}
		if level > 0 {
			defaults.DefaultThinkingLevel = level
		}
		levels, err := intSliceField(thinking, 6, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, err
		}
		defaults.ThinkingLevels = levels
	}
	return defaults, nil
}

func (c *Client) Models(ctx context.Context) ([]Model, error) {
	return c.ModelsForAccount(ctx, "")
}

// ModelsForAccount 读取指定账户的实时模型目录
func (c *Client) ModelsForAccount(ctx context.Context, accountID string) ([]Model, error) {
	catalog, err := c.loadModels(ctx, accountID)
	if err != nil {
		return nil, err
	}
	return cloneModels(catalog.models), nil
}

// loadModels 拉取账户的 ListModels 并替换 Client 侧的目录。上游返回空模型列表、而账户已有非空目录时不替换：
// 偶发的空结果覆盖目录后，Playground 生成会在请求路径上查不到模型、直接以 ErrModelNotFound 失败（不换号）。
// 是否接受空目录由 PooledService.modelsForLease 按“连续 3 次且跨 1 小时”决定，接受时显式调用 replaceAccountCatalog
func (c *Client) loadModels(ctx context.Context, accountID string) (modelCatalog, error) {
	response, err := c.do(ctx, "ListModels", accountID, "", []byte("[]"), false)
	if err != nil {
		return modelCatalog{}, err
	}
	defer response.Body.Close()
	catalog, err := parseModelCatalog(response.Body)
	if err != nil {
		return modelCatalog{}, err
	}
	catalog.contentKey = catalogContentKey(catalog)
	c.catalogMu.Lock()
	catalog = c.shareCatalogLocked(catalog)
	if existing, found := c.catalogs[accountID]; !found || len(existing.models) == 0 || len(catalog.models) > 0 {
		c.catalogs[accountID] = catalog
	}
	c.catalogMu.Unlock()
	return catalog, nil
}

// replaceAccountCatalog 无条件替换账户在 Client 侧的目录（接受空目录时使用）
func (c *Client) replaceAccountCatalog(accountID string, catalog modelCatalog) {
	c.catalogMu.Lock()
	c.catalogs[accountID] = c.shareCatalogLocked(catalog)
	c.catalogMu.Unlock()
}

// ReplaceAccountCatalog 无条件替换账户在 Client 侧的目录，空目录同样替换（loadModels 遇到空结果时保留原目录，见上）
func (c *Client) ReplaceAccountCatalog(accountID string, catalog ModelCatalogData) {
	c.replaceAccountCatalog(strings.TrimSpace(accountID), catalog.catalog)
}

// catalogShareMinLimit 为共用目录表的最小容量：超过时按各账户当前引用的目录重建，丢掉已经没有账户引用的旧目录
const catalogShareMinLimit = 32

// shareCatalogLocked 返回与 catalog 内容相同的共用目录：上万个账户通常只有几种目录，各账户共用一份只读的解析结果与原文，
// 不各自保存一份（原文每份几十 KB）。目录只读：lookup 不修改，ModelsForAccount 返回前已拷贝。调用方持有 c.catalogMu 写锁
func (c *Client) shareCatalogLocked(catalog modelCatalog) modelCatalog {
	if catalog.contentKey == "" {
		return catalog
	}
	if shared, exists := c.catalogShared[catalog.contentKey]; exists {
		return shared
	}
	if c.catalogShared == nil {
		c.catalogShared = make(map[string]modelCatalog)
	}
	if len(c.catalogShared) >= max(c.catalogShareLimit, catalogShareMinLimit) {
		rebuilt := make(map[string]modelCatalog, len(c.catalogShared))
		for _, current := range c.catalogs {
			if current.contentKey != "" {
				rebuilt[current.contentKey] = current
			}
		}
		c.catalogShared = rebuilt
		c.catalogShareLimit = 2 * len(rebuilt)
	}
	c.catalogShared[catalog.contentKey] = catalog
	return catalog
}

func (c *Client) modelEntry(ctx context.Context, accountID string, modelID string) (modelEntry, error) {
	normalized := strings.TrimPrefix(modelID, "models/")
	c.catalogMu.RLock()
	catalog, found := c.catalogs[accountID]
	entry, exists := catalog.lookup(normalized)
	c.catalogMu.RUnlock()
	if found && exists {
		return entry, nil
	}
	catalog, err := c.loadModels(ctx, accountID)
	if err != nil {
		return modelEntry{}, err
	}
	entry, exists = catalog.lookup(normalized)
	if !exists {
		return modelEntry{}, fmt.Errorf("%w: %s", ErrModelNotFound, normalized)
	}
	return entry, nil
}

func (catalog modelCatalog) lookup(modelID string) (modelEntry, bool) {
	if entry, exists := catalog.entries[modelID]; exists {
		return entry, true
	}
	for _, model := range catalog.models {
		if !modelMatchesID(model, modelID) {
			continue
		}
		entry, exists := catalog.entries[model.ID]
		return entry, exists
	}
	return modelEntry{}, false
}

func requiredStringField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (string, error) {
	value, err := optionalStringField(row, index, path, evidence)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", &ProtocolEvidenceError{Method: "ListModels", Path: fmt.Sprintf("%s[%d]", path, index), Detail: "必需字符串为空", Raw: evidence}
	}
	return value, nil
}

func optionalStringField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (string, error) {
	raw := rawAt(row, index)
	if isJSONNull(raw) {
		return "", nil
	}
	value, err := rawString(raw, fmt.Sprintf("%s[%d]", path, index), evidence)
	if err != nil {
		return "", withMethod(err, "ListModels")
	}
	return value, nil
}

func optionalIntField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (int64, error) {
	raw := rawAt(row, index)
	if isJSONNull(raw) {
		return 0, nil
	}
	value, err := rawInt64(raw, fmt.Sprintf("%s[%d]", path, index), evidence)
	if err != nil {
		return 0, withMethod(err, "ListModels")
	}
	return value, nil
}

func stringSliceField(row []json.RawMessage, index int, path string, evidence json.RawMessage) ([]string, error) {
	raw := rawAt(row, index)
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, fmt.Sprintf("%s[%d]", path, index), evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for itemIndex, item := range items {
		value, err := rawString(item, fmt.Sprintf("%s[%d][%d]", path, index, itemIndex), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, value)
	}
	return values, nil
}

func intSliceField(row []json.RawMessage, index int, path string, evidence json.RawMessage) ([]int64, error) {
	raw := rawAt(row, index)
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, fmt.Sprintf("%s[%d]", path, index), evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]int64, 0, len(items))
	for itemIndex, item := range items {
		value, err := rawInt64(item, fmt.Sprintf("%s[%d][%d]", path, index, itemIndex), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, value)
	}
	return values, nil
}

func decodeAliases(raw json.RawMessage, path string, evidence json.RawMessage) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	if len(items) > 0 && len(items[0]) > 0 && items[0][0] == '"' {
		name, err := rawString(items[0], path+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		return []string{strings.TrimPrefix(name, "models/")}, nil
	}
	aliases := make([]string, 0, len(items))
	for index, item := range items {
		pair, err := rawArray(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if len(pair) == 0 {
			continue
		}
		name, err := rawString(pair[0], fmt.Sprintf("%s[%d][0]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		aliases = append(aliases, strings.TrimPrefix(name, "models/"))
	}
	return aliases, nil
}

func decodeFirstStrings(raw json.RawMessage, path string, evidence json.RawMessage) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for index, item := range items {
		row, err := rawArray(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if len(row) == 0 || isJSONNull(row[0]) {
			continue
		}
		value, err := rawString(row[0], fmt.Sprintf("%s[%d][0]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, value)
	}
	return values, nil
}

func decodeMappedCodes(raw json.RawMessage, path string, evidence json.RawMessage, mapping map[int64]string) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for index, item := range items {
		code, err := rawInt64(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if mapping == nil {
			values = append(values, strconv.FormatInt(code, 10))
		} else if value, exists := mapping[code]; exists {
			values = append(values, value)
		}
	}
	return values, nil
}

// lenientMappedCodes 与 decodeMappedCodes 相同（mapping 为 nil 时原样记下数字），但取值不是整数数组时返回 nil，不报协议错误：
// 用于官网后来加的可选目录项，形状变化时只少显示一项
func lenientMappedCodes(raw json.RawMessage, mapping map[int64]string) []string {
	values, err := decodeMappedCodes(raw, "$", raw, mapping)
	if err != nil {
		return nil
	}
	return values
}

func appendOption(options map[string][]string, key string, values []string) {
	if len(values) > 0 {
		options[key] = append([]string(nil), values...)
	}
}

func cloneModels(models []Model) []Model {
	result := make([]Model, len(models))
	for index, model := range models {
		result[index] = model
		result[index].Methods = append([]string(nil), model.Methods...)
		result[index].AccessModes = append([]int64(nil), model.AccessModes...)
		if model.Channels != nil {
			// 保持 nil 与空切片的区别（JSON 与 reflect.DeepEqual 不变），不与原切片共用底层数组
			result[index].Channels = slices.Clone(model.Channels)
		}
		if model.Capabilities != nil {
			result[index].Capabilities = make(map[string]bool, len(model.Capabilities))
			for key, value := range model.Capabilities {
				result[index].Capabilities[key] = value
			}
		}
		if model.CapabilityOptions != nil {
			result[index].CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
			for key, value := range model.CapabilityOptions {
				result[index].CapabilityOptions[key] = append([]string(nil), value...)
			}
		}
	}
	return result
}

func withMethod(err error, method string) error {
	if evidence, ok := err.(*ProtocolEvidenceError); ok {
		copy := *evidence
		copy.Method = method
		return &copy
	}
	return err
}

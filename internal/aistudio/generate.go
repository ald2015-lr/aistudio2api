package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

var errStopSequenceMatched = errors.New("stop sequence matched")

// tokenCountResult 保存并发输入计数结果
type tokenCountResult struct {
	count TokenCount
	err   error
}

// EncodeGenerateContentRequest 编码当前成功基线的 GenerateContent 数组
func EncodeGenerateContentRequest(request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) ([]byte, error) {
	request.Config = applyOutputFloor(request.Config, request.MinOutputTokens, defaults.MaxOutputTokens)
	tools, explicitTools, err := encodeRequestedTools(request.Tools)
	if err != nil {
		return nil, err
	}
	contents, err := encodeContents(request.Contents)
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 {
		return nil, fmt.Errorf("%w: GenerateContent contents 不能为空", ErrInvalidArgument)
	}
	config, err := encodeGenerationConfig(request.Config, defaults)
	if err != nil {
		return nil, err
	}
	official := request.continuation
	if official != nil {
		// 官网自动续写（能力码 91；long- 请求见 continuation.go，不带前缀、最大输出超过 32768 的请求见 legacy_long.go）：与官网一致开启续写，
		// 输出上限按本轮的累计上限
		config = continueGenerationConfig(config, official.round, official.total)
	}
	serverSideTools := explicitTools && len(request.Tools.Functions) > 0 && (len(request.Tools.Google) > 0 || request.Tools.GoogleSearch != nil)
	// 与网页版一致：普通对话请求共 11 项、不带时区；只有同时使用内置工具与函数调用时才需要第 14 项工具配置；
	// 官网自动续写的续写轮带第 17 项续写 token。末尾没有值的项最后统一去掉（见 trimWireNil）
	length := 11
	if serverSideTools {
		length = 14
	}
	if official != nil && official.token != "" {
		length = 17
	}
	wire := make([]any, length)
	wire[0] = wireModelName(request.Model)
	wire[1] = contents
	// 安全设置：非图片模型默认官网四类 OFF，客户端阈值只覆盖对应类别；图片模型只发送客户端列出的类别
	if safety := encodeSafetySettings(resolveSafetySettings(request.SafetySettings, defaults.ImageRoute)); safety != nil {
		wire[2] = safety
	}
	wire[3] = config
	system := request.System
	if request.endMarker {
		// 抗截断的结束标记规则（只在范围内的请求有，见 end_marker.go；Build 编码同样拼接）：系统指令末尾另起一段，在工具说明之前
		system = joinEndMarker(system)
	}
	if request.toolHint != "" {
		// 抗截断的工具说明（只在范围内的重新生成与救援轮有，见 tool_unavailable_hint.go）：系统指令末尾另起一段
		system = joinToolHints(system, request.toolHint)
	}
	if system != "" {
		wire[5] = encodeSystemInstruction(system)
	}
	switch {
	case explicitTools:
		// tool_choice 为 none 时 tools 为空：这一项留空（与原先写入空切片一样编码为 null），末尾的 null 才去得掉（原项目 v0.3.18 同样只在有工具时写入）
		if len(tools) > 0 {
			wire[6] = tools
		}
	case defaults.OutputResolution:
		// 可设置分辨率模型的默认扩展工具字段
		wire[6] = []any{[]any{nil, nil, nil, []any{nil, []any{}}}}
	}
	if official == nil {
		// 官网对自动续写模型的续写请求省略这一项
		wire[10] = int64(1)
	}
	if serverSideTools {
		// 同时使用内置工具与函数调用时开启 include_server_side_tool_invocations
		wire[13] = []any{nil, nil, true}
	}
	if official != nil && official.token != "" {
		wire[16] = official.token
	}
	// 与官网一致，末尾没有值的项不发送（原项目 v0.3.18）：普通请求以 field 11 结尾，不受影响；官网自动续写的第一轮省略 field 11，
	// 原先末尾跟着一串 null。至少保留到 field 5：Worker 把 fresh WAA proof 写进这一项（ProofField 5，要求根数组至少有 5 项）
	return json.Marshal(trimWireNil(wire, generateContentProofFields))
}

// generateContentProofFields 为 GenerateContent 根数组去掉末尾 null 后至少保留的项数：fresh WAA proof 写在 field 5（JSON 索引 4）
const generateContentProofFields = 5

// trimWireNil 去掉数组末尾为 nil 的项、至少保留 keep 项，与官网 JSPB 序列化一致（原项目 v0.3.18 的 GenerateContent 根数组与 generation config）。
// 只认 nil：有意发送的空数组、0 与空串不是 null，照常发送
func trimWireNil(values []any, keep int) []any {
	for len(values) > keep && values[len(values)-1] == nil {
		values = values[:len(values)-1]
	}
	return values
}

func encodeGenerationConfig(config GenerationConfig, defaults GenerationDefaults) ([]any, error) {
	var responseSchema []any
	var err error
	if len(config.ResponseSchema) > 0 {
		responseSchema, err = encodeResponseSchema(config.ResponseSchema)
		if err != nil {
			return nil, fmt.Errorf("response schema: %w", err)
		}
	}
	thinkingLevel := defaults.DefaultThinkingLevel
	thinkingBudget := config.ThinkingBudget
	// 兼容各家客户端的思考强度写法：xhigh、extra_high、max 等为 Extra High（模型目录没有列出时按 HIGH，见 closestSupportedThinkingLevel），
	// auto、default 与未知写法按未设置处理
	effort := normalizeReasoningEffort(config.ReasoningEffort)
	hasReasoningEffort := effort != ""
	switch effort {
	case "low":
		thinkingLevel = 1
	case "medium":
		thinkingLevel = 2
	case "high":
		thinkingLevel = 3
	case "xhigh":
		thinkingLevel = extraHighThinkingLevel
	case "minimal":
		thinkingLevel = 4
	case "none":
		thinkingLevel = 4
		if !defaults.ThinkingLevel {
			hasReasoningEffort = false
			if defaults.ThinkingBudget && thinkingBudget == nil {
				zero := int64(0)
				thinkingBudget = &zero
			}
		}
	}
	if hasReasoningEffort && defaults.ThinkingLevel && (thinkingLevel != extraHighThinkingLevel || !extraHighThinkingSupported(defaults)) {
		// 支持 Extra High 的模型（目录默认等级就是 Extra High 而等级列表没有列出它时也算）收到 xhigh 时照发，其余等级取最接近的
		thinkingLevel = closestSupportedThinkingLevel(thinkingLevel, defaults.ThinkingLevels)
	}
	if hasReasoningEffort && !defaults.ThinkingLevel {
		// 模型只支持思考预算时按强度换算预算；模型不支持调节思考时忽略该参数，而不是整次请求失败
		if defaults.ThinkingBudget && thinkingBudget == nil {
			budget := thinkingBudgetForLevel(thinkingLevel)
			thinkingBudget = &budget
		}
		hasReasoningEffort = false
	}
	if thinkingBudget != nil && !defaults.ThinkingBudget {
		if defaults.ThinkingLevel && !hasReasoningEffort {
			thinkingLevel = closestSupportedThinkingLevel(thinkingLevelForBudget(*thinkingBudget), defaults.ThinkingLevels)
		}
		// 模型只支持思考等级时已换算为等级；两者都不支持时忽略客户端传来的预算
		thinkingBudget = nil
	}
	// NB3 范围的模型目录没有能力码 64 时不发最大输出（与官网相同，见 GenerationDefaults.NoMaxOutputTokens）；下面的报错与按上限截断都随之不做
	includeMaxOutput := (config.SpeechConfig == nil || config.MaxOutputTokens != nil) && !defaults.NoMaxOutputTokens
	maxOutput := defaults.MaxOutputTokens
	if config.MaxOutputTokens != nil && *config.MaxOutputTokens > 0 {
		maxOutput = *config.MaxOutputTokens
	}
	if imageMaxOutputFallback(config, defaults) {
		// 图片模型目录既没有输出上限（field 6）也没有能力码 64、客户端也没给正数上限：原先在这里报错（对外 500），改为不发最大输出。
		// 客户端给了上限时照旧发送客户端的值
		includeMaxOutput = false
	}
	if includeMaxOutput && maxOutput <= 0 {
		return nil, fmt.Errorf("模型目录缺少有效 output token limit")
	}
	// 客户端要求的输出上限超过模型上限时按模型上限发送：模型本来最多也只能输出到上限，
	// 没必要让整次请求失败（常见于把 max_tokens 写死成较大值的客户端）
	if includeMaxOutput && defaults.MaxOutputTokens > 0 && maxOutput > defaults.MaxOutputTokens {
		maxOutput = defaults.MaxOutputTokens
	}
	temperature := defaults.Temperature
	if config.Temperature != nil {
		temperature = config.Temperature
	}
	if temperature != nil && (*temperature < 0 || *temperature > 2) {
		return nil, fmt.Errorf("temperature 必须在 0 到 2 之间")
	}
	topP := defaults.TopP
	if config.TopP != nil {
		topP = config.TopP
	}
	if topP != nil && (*topP < 0 || *topP > 1) {
		return nil, fmt.Errorf("top_p 必须在 0 到 1 之间")
	}
	topK := defaults.TopK
	if config.TopK != nil {
		topK = config.TopK
	}
	if topK != nil && *topK < 0 {
		return nil, fmt.Errorf("top_k 不能为负数")
	}
	responseModalities, err := encodeResponseModalities(config.ResponseModalities)
	if err != nil {
		return nil, err
	}
	var imageConfig []any
	if defaults.ImageV3 {
		// NB3 范围：默认分辨率按目录（NB3 为 2K），auto 不发尺寸（见 encodeImageV3Config）
		imageConfig = encodeImageV3Config(config.ImageConfig, defaults)
	} else {
		imageConfig = encodeImageConfig(config.ImageConfig)
		if defaults.OutputResolution && imageConfig == nil {
			// 可设置分辨率模型的默认输出尺寸
			imageConfig = []any{nil, "1K"}
		}
	}
	speechConfig, err := encodeSpeechConfig(config.SpeechConfig)
	if err != nil {
		return nil, err
	}
	transcriptionConfig, err := encodeTranscriptionConfig(config.TranscriptionConfig)
	if err != nil {
		return nil, err
	}
	mediaResolution, err := encodeMediaResolution(config.MediaResolution)
	if err != nil {
		return nil, err
	}
	includeThinking := defaults.Thinking || defaults.ThinkingBudget || defaults.ThinkingLevel || thinkingBudget != nil || hasReasoningEffort
	length := 14
	if responseModalities != nil {
		length = 15
	}
	if speechConfig != nil {
		length = 16
	}
	if includeThinking {
		if length < 17 {
			length = 17
		}
	}
	if mediaResolution != 0 && length < 18 {
		length = 18
	}
	if config.Seed != nil {
		if length < 19 {
			length = 19
		}
	}
	if imageConfig != nil {
		length = 27
	}
	if transcriptionConfig != nil {
		length = 32
	}
	wire := make([]any, length)
	if len(config.StopSequences) > 0 {
		wire[1] = append([]string(nil), config.StopSequences...)
	}
	if includeMaxOutput {
		wire[3] = maxOutput
	}
	if temperature != nil {
		wire[4] = *temperature
	}
	if topP != nil {
		wire[5] = *topP
	}
	if topK != nil {
		wire[6] = *topK
	}
	if config.ResponseMIMEType != "" {
		wire[7] = config.ResponseMIMEType
	}
	if responseSchema != nil {
		wire[8] = responseSchema
	}
	// 第 14 项（EnhancedCivicAnswers）：官网只在模型目录的主能力码含 18、且输出模态不含音频（3）时写 1（原项目 v0.3.17 照官网对齐，
	// 原先一律发送）。目录明确不带能力码 18 或请求音频输出时留空（后面没有有值的项时连同之前的空项一起不发，见函数末尾）；不带目录信息的默认值照旧发送（见 NoEnhancedCivicAnswers）
	if !defaults.NoEnhancedCivicAnswers && !slices.Contains(responseModalities, int64(3)) {
		wire[13] = int64(1)
	}
	if responseModalities != nil {
		wire[14] = responseModalities
	}
	if speechConfig != nil {
		wire[15] = speechConfig
	}
	if includeThinking {
		thinking := []any{int64(1)}
		if defaults.ThinkingLevel {
			thinking = []any{int64(1), nil, nil, wireThinkingLevel(thinkingLevel)}
		}
		if thinkingBudget != nil {
			if len(thinking) < 2 {
				thinking = append(thinking, nil)
			}
			thinking[1] = *thinkingBudget
		}
		wire[16] = thinking
	}
	if mediaResolution != 0 {
		wire[17] = mediaResolution
	}
	if config.Seed != nil {
		wire[18] = *config.Seed
	}
	if imageConfig != nil {
		wire[26] = imageConfig
	}
	if transcriptionConfig != nil {
		wire[31] = transcriptionConfig
	}
	// 末尾没有值的项不发送（原项目 v0.3.18）：上面的长度规则让数组以有值的一项结尾，只有第 14 项留空（不带能力码 18、
	// 不思考、没有更靠后的项）时末尾是一串 null。官网自动续写之后再补到 46 项（continueGenerationConfig），Build 按下标取值前先判断长度
	return trimWireNil(wire, 0), nil
}

// extraHighThinkingLevel 为官网 Thinking level 的 Extra High 在 ListModels（field 72 的默认等级与等级列表）中的编号；
// GenerateContent 请求的 GenerationConfig 里写 extraHighThinkingWire（见 wireThinkingLevel）
const (
	extraHighThinkingLevel = int64(5)
	extraHighThinkingWire  = int64(6)
)

// thinkingLevelsByEffort 为按思考强度从低到高排列的等级（ListModels 编号）：Minimal、Low、Medium、High、Extra High
var thinkingLevelsByEffort = []int64{4, 1, 2, 3, extraHighThinkingLevel}

// extraHighThinkingSupported 判断模型支持 Extra High：可调思考等级，且目录的等级列表列出 5，或目录默认等级就是 5（不带思考参数时本来就按
// Extra High 发送）。模型列表据此列出 -xhigh（Model.ExtraHighThinking），encodeGenerationConfig 据此照发 xhigh，两处口径相同
func extraHighThinkingSupported(defaults GenerationDefaults) bool {
	return defaults.ThinkingLevel &&
		(slices.Contains(defaults.ThinkingLevels, extraHighThinkingLevel) || defaults.DefaultThinkingLevel == extraHighThinkingLevel)
}

// wireThinkingLevel 返回 ListModels 编号的思考等级写进 GenerationConfig（field 17 第 4 项）时的编号：官网 Extra High 在 ListModels 中为 5、
// 在 GenerateContent 与 Live 请求中为 6（上游 Mag1cFall/AIStudio2API a68acad 抓包），其余等级相同
func wireThinkingLevel(level int64) int64 {
	if level == extraHighThinkingLevel {
		return extraHighThinkingWire
	}
	return level
}

// normalizeReasoningEffort 统一各家客户端的思考强度写法，返回空串表示未设置（使用模型默认强度）。
// xhigh、extra_high（Gemini 枚举 EXTRA_HIGH）、max（Anthropic output_config.effort 的最高档）、maximum、highest 都归为 xhigh
func normalizeReasoningEffort(value string) string {
	switch effort := strings.ToLower(strings.TrimSpace(value)); effort {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return effort
	case "extra_high", "extra-high", "extrahigh", "max", "maximum", "highest":
		return "xhigh"
	case "off", "disabled":
		return "none"
	case "min":
		return "minimal"
	default:
		return ""
	}
}

// thinkingBudgetForLevel 把思考强度换算为思考预算，供只支持预算的模型使用，档位与 thinkingLevelForBudget 对应
func thinkingBudgetForLevel(level int64) int64 {
	switch level {
	case 4:
		return 128
	case 1:
		return 1024
	case 2:
		return 8192
	default:
		return 24576
	}
}

// thinkingLevelForBudget 按 Gemini OpenAI 兼容层的 1024、8192、24576 档位把思考预算换算为 thinking level
func thinkingLevelForBudget(budget int64) int64 {
	switch {
	case budget <= 0:
		return 4
	case budget <= 1024:
		return 1
	case budget <= 8192:
		return 2
	default:
		return 3
	}
}

// closestSupportedThinkingLevel 返回模型支持的等级中最接近 requested 的（距离相同时取较低的）；supported 为空（目录没有等级列表，
// 或 Build 独有模型）时原样返回。Extra High 例外：只有等级列表明确列出 5 才发送，没有列出（包括列表为空）时先换成 HIGH 再找最接近的，
// 不给不支持的模型发 Extra High（目录默认等级为 5 的模型由调用方先按 extraHighThinkingSupported 照发，不经这里）
func closestSupportedThinkingLevel(requested int64, supported []int64) int64 {
	if requested == extraHighThinkingLevel && !slices.Contains(supported, extraHighThinkingLevel) {
		requested = 3
	}
	requestedRank := slices.Index(thinkingLevelsByEffort, requested)
	if requestedRank < 0 || len(supported) == 0 || slices.Contains(supported, requested) {
		return requested
	}
	for distance := 1; distance < len(thinkingLevelsByEffort); distance++ {
		lower := requestedRank - distance
		if lower >= 0 && slices.Contains(supported, thinkingLevelsByEffort[lower]) {
			return thinkingLevelsByEffort[lower]
		}
		upper := requestedRank + distance
		if upper < len(thinkingLevelsByEffort) && slices.Contains(supported, thinkingLevelsByEffort[upper]) {
			return thinkingLevelsByEffort[upper]
		}
	}
	return requested
}

func encodeResponseModalities(modalities []ResponseModality) ([]int64, error) {
	if modalities == nil {
		return nil, nil
	}
	hasText := false
	hasImage := false
	hasAudio := false
	for _, modality := range modalities {
		switch ResponseModality(strings.ToUpper(strings.TrimSpace(string(modality)))) {
		case ResponseModalityText:
			hasText = true
		case ResponseModalityImage:
			hasImage = true
		case ResponseModalityAudio:
			hasAudio = true
		default:
			return nil, fmt.Errorf("response modality %q 不受支持", modality)
		}
	}
	if hasAudio && (hasText || hasImage) {
		return nil, fmt.Errorf("AUDIO 不能和其他 response modality 同时使用")
	}
	switch {
	case hasAudio:
		return []int64{3}, nil
	case hasImage && hasText:
		return []int64{2, 1}, nil
	case hasImage:
		return []int64{2}, nil
	case hasText:
		return []int64{1}, nil
	default:
		return []int64{}, nil
	}
}

// encodeImageConfig 编码不在 NB3 范围的模型的 GenerationConfig 第 27 项：只有宽高比与尺寸，不看 Background、Task（协议层只给 NB3 范围写入，
// 落到不在范围的账户时 prepareImageConfigForAccount 已清掉，这里再保一层）
func encodeImageConfig(config *ImageConfig) []any {
	if config == nil {
		return nil
	}
	aspectRatio := strings.TrimSpace(config.AspectRatio)
	imageSize := strings.TrimSpace(config.ImageSize)
	if aspectRatio == "" && imageSize == "" {
		return nil
	}
	if imageSize == "" {
		return []any{aspectRatio}
	}
	var aspect any
	if aspectRatio != "" {
		aspect = aspectRatio
	}
	return []any{aspect, imageSize}
}

// imageMaxOutputFallback 判断第 1 步的最大输出兜底生效：图片模型（能力码 21、没有视频码 20）目录既没有输出上限（field 6）也没有能力码 64，
// 客户端也没给正数上限，这次本来要发最大输出——原先编码时在这里报“模型目录缺少有效 output token limit”（对外 500），现在不发。
// 只改这一种本来会本地报错的请求：客户端给了上限时照旧发送客户端的值；NB3 范围本来就不发（NoMaxOutputTokens），不算兜底；
// 文本模型目录没有输出上限时照旧报错。config 为已按最大输出下限调整过的 GenerationConfig（编码与写请求说明用同一判断，见 nb3Notes）
func imageMaxOutputFallback(config GenerationConfig, defaults GenerationDefaults) bool {
	if !defaults.ImageMaxOutputOptional || defaults.NoMaxOutputTokens || defaults.MaxOutputTokens > 0 {
		return false
	}
	if config.SpeechConfig != nil && config.MaxOutputTokens == nil {
		// 语音输出且客户端没给最大输出时本来就不发
		return false
	}
	return config.MaxOutputTokens == nil || *config.MaxOutputTokens <= 0
}

// imageBackgrounds 为 ImageConfig 背景（GenerationConfig 第 27 项的第 3 个元素）的枚举值（原项目 v0.4.1）
var imageBackgrounds = map[string]int64{"auto": 1, "transparent": 2, "opaque": 3}

// imageTasks 为 ImageConfig 任务（GenerationConfig 第 27 项的第 4 个元素）的枚举值（原项目 v0.4.1）
var imageTasks = map[string]int64{"upscale": 1, "svg_layering": 2}

// encodeImageV3Config 编码 NB3 范围模型的 GenerationConfig 第 27 项（ImageConfig）`[aspect, size, background, task]`：客户端写 auto（不分大小写）
// 时不发尺寸，由模型决定；没有写尺寸时（只给宽高比或整个没给）补目录的默认分辨率（NB3 为 2K，目录没有给出时 1K），与官网一致。
// 背景只在所选账户的目录有能力码 102 时发送（协议层与 prepareImageConfigForAccount 已按账户整理过，这里再看一次）；末尾没有值的项不发，
// 四项都没有时不发这一项
func encodeImageV3Config(config *ImageConfig, defaults GenerationDefaults) []any {
	var aspect, size string
	var background, task any
	if config != nil {
		aspect, size = strings.TrimSpace(config.AspectRatio), strings.TrimSpace(config.ImageSize)
		if value, ok := imageBackgrounds[config.Background]; ok && defaults.ImageBackground {
			background = value
		}
		if value, ok := imageTasks[config.Task]; ok {
			task = value
		}
	}
	switch {
	case strings.EqualFold(size, "auto"):
		size = ""
	case size == "" && defaults.OutputResolution:
		size = defaults.DefaultImageSize
		if size == "" {
			size = "1K"
		}
	}
	wire := trimWireNil([]any{emptyAsNil(aspect), emptyAsNil(size), background, task}, 0)
	if len(wire) == 0 {
		return nil
	}
	return wire
}

// emptyAsNil 把空串换成 nil（编码为 JSON null），其余原样返回
func emptyAsNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func encodeSpeechConfig(config *SpeechConfig) ([]any, error) {
	if config == nil {
		return nil, nil
	}
	voiceName := strings.TrimSpace(config.VoiceName)
	if voiceName != "" && len(config.Speakers) > 0 {
		return nil, fmt.Errorf("speech config 不能同时设置 voice 和 multi-speaker")
	}
	var wire []any
	if voiceName != "" {
		wire = []any{[]any{[]any{voiceName}}}
	}
	if len(config.Speakers) > 0 {
		speakers := make([]any, 0, len(config.Speakers))
		for index, speaker := range config.Speakers {
			name := strings.TrimSpace(speaker.Speaker)
			voice := strings.TrimSpace(speaker.VoiceName)
			if name == "" || voice == "" {
				return nil, fmt.Errorf("speech config speakers[%d] 需要 speaker 和 voiceName", index)
			}
			speakers = append(speakers, []any{name, []any{[]any{voice}}})
		}
		if wire == nil {
			wire = make([]any, 3)
		} else {
			for len(wire) < 3 {
				wire = append(wire, nil)
			}
		}
		multi := []any{nil, speakers}
		switch strings.ToUpper(strings.TrimSpace(config.Mode)) {
		case "":
		case "VERBATIM":
			multi = append(multi, int64(1))
		case "CONVERSATIONAL":
			multi = append(multi, int64(2))
		default:
			return nil, fmt.Errorf("speech config mode 必须是 VERBATIM 或 CONVERSATIONAL")
		}
		wire[2] = multi
	} else if strings.TrimSpace(config.Mode) != "" {
		return nil, fmt.Errorf("speech config mode 只能用于 multi-speaker")
	}
	return wire, nil
}

// mediaResolutions 为 Gemini API 输入媒体分辨率名与 generation config 字段 18 的编号
var mediaResolutions = map[string]int64{"MEDIA_RESOLUTION_LOW": 1, "MEDIA_RESOLUTION_MEDIUM": 2, "MEDIA_RESOLUTION_HIGH": 3}

// encodeMediaResolution 校验输入媒体分辨率（不区分大小写）并返回 wire 编号；未设置或 MEDIA_RESOLUTION_UNSPECIFIED 时为 0，不发送
func encodeMediaResolution(value string) (int64, error) {
	name := strings.ToUpper(strings.TrimSpace(value))
	if name == "" || name == "MEDIA_RESOLUTION_UNSPECIFIED" {
		return 0, nil
	}
	code, ok := mediaResolutions[name]
	if !ok {
		return 0, fmt.Errorf("mediaResolution %q 不受支持，可用值为 MEDIA_RESOLUTION_LOW、MEDIA_RESOLUTION_MEDIUM、MEDIA_RESOLUTION_HIGH", value)
	}
	return code, nil
}

// ValidateMediaResolution 检查输入媒体分辨率是否为可用的 Gemini API 枚举名，供选号前校验
func ValidateMediaResolution(value string) error {
	_, err := encodeMediaResolution(value)
	return err
}

func applyModelMediaDefaults(config GenerationConfig, model Model) GenerationConfig {
	if model.Capabilities["image_route"] && imageModalityNeedsText(config.ResponseModalities) {
		// 图像输出同时请求文本模态
		config.ResponseModalities = []ResponseModality{ResponseModalityImage, ResponseModalityText}
		return config
	}
	if config.ResponseModalities != nil {
		return config
	}
	switch {
	case model.Capabilities["speech_route"], model.Capabilities["music_route"]:
		config.ResponseModalities = []ResponseModality{ResponseModalityAudio}
	case model.Capabilities["image_route"]:
		config.ResponseModalities = []ResponseModality{ResponseModalityImage, ResponseModalityText}
	}
	return config
}

// imageModalityNeedsText 判断图像模型请求是否缺 TEXT 模态
func imageModalityNeedsText(modalities []ResponseModality) bool {
	if modalities == nil {
		return true
	}
	hasImage := false
	hasText := false
	for _, modality := range modalities {
		switch ResponseModality(strings.ToUpper(strings.TrimSpace(string(modality)))) {
		case ResponseModalityImage:
			hasImage = true
		case ResponseModalityText:
			hasText = true
		default:
			return false
		}
	}
	return hasImage && !hasText
}

func applySpeechTranscript(contents []Content, model Model, config GenerationConfig) []Content {
	if !model.Capabilities["speech_route"] || config.SpeechConfig == nil {
		return contents
	}
	if model.Capabilities["speech_metadata"] {
		return splitSpeakerSegments(contents, config.SpeechConfig.Speakers)
	}
	result := foldSpeechMetadata(contents)
	for contentIndex, content := range result {
		parts := append([]Part(nil), content.Parts...)
		for partIndex, part := range parts {
			text := strings.TrimSpace(part.Text)
			if text == "" || strings.HasPrefix(text, "## Transcript:") {
				continue
			}
			parts[partIndex].Text = "## Transcript:\n" + text
			result[contentIndex].Parts = parts
			return result
		}
	}
	return result
}

// foldSpeechMetadata 把分段说话人与风格写回旧 TTS 模型的台词文本
func foldSpeechMetadata(contents []Content) []Content {
	result := append([]Content(nil), contents...)
	for contentIndex, content := range result {
		if !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.SpeechMetadata != nil }) {
			continue
		}
		parts := append([]Part(nil), content.Parts...)
		for index, part := range parts {
			if part.SpeechMetadata == nil {
				continue
			}
			if part.SpeechMetadata.Speaker != "" {
				part.Text = part.SpeechMetadata.Speaker + ": " + part.Text
			}
			if part.SpeechMetadata.Style != "" {
				part.Text = part.SpeechMetadata.Style + "\n\n" + part.Text
			}
			part.SpeechMetadata = nil
			parts[index] = part
		}
		result[contentIndex].Parts = parts
	}
	return result
}

// splitSpeakerSegments 把 "说话人: 台词" 文本按多说话人配置拆成带 SpeechMetadata 的分段
func splitSpeakerSegments(contents []Content, speakers []SpeakerVoiceConfig) []Content {
	if len(speakers) == 0 {
		return contents
	}
	names := make([]string, 0, len(speakers))
	for _, speaker := range speakers {
		names = append(names, regexp.QuoteMeta(strings.TrimSpace(speaker.Speaker)))
	}
	pattern := regexp.MustCompile(`^\s*(` + strings.Join(names, "|") + `)\s*:\s*(.*)$`)
	result := append([]Content(nil), contents...)
	for contentIndex, content := range result {
		parts := make([]Part, 0, len(content.Parts))
		changed := false
		for _, part := range content.Parts {
			if part.Text == "" || part.SpeechMetadata != nil && part.SpeechMetadata.Speaker != "" {
				parts = append(parts, part)
				continue
			}
			segments := speakerSegments(part, pattern)
			if len(segments) == 0 {
				parts = append(parts, part)
				continue
			}
			parts = append(parts, segments...)
			changed = true
		}
		if changed {
			result[contentIndex].Parts = parts
		}
	}
	return result
}

// speakerSegments 返回文本中以说话人开头的各段台词，首个说话人之前的文本不进入分段
func speakerSegments(part Part, pattern *regexp.Regexp) []Part {
	style := ""
	if part.SpeechMetadata != nil {
		style = part.SpeechMetadata.Style
	}
	var segments []Part
	for _, line := range strings.Split(part.Text, "\n") {
		line = strings.TrimRight(line, "\r")
		if match := pattern.FindStringSubmatch(line); match != nil {
			segments = append(segments, Part{Text: match[2], SpeechMetadata: &SpeechMetadata{Speaker: match[1], Style: style}})
			continue
		}
		if len(segments) > 0 {
			segments[len(segments)-1].Text += "\n" + line
		}
	}
	result := segments[:0]
	for _, segment := range segments {
		segment.Text = strings.TrimSpace(segment.Text)
		if segment.Text != "" {
			result = append(result, segment)
		}
	}
	return result
}

func (c *Client) Generate(ctx context.Context, request GenerateRequest) (<-chan Event, error) {
	// 解码容错同一种只写一行：app 层按请求挂（换号的各次尝试共用），没有挂时这次 Generate 内的重新生成与续写各轮共用一个
	ctx = ContextWithDecodeTolerance(ctx, request.ID)
	lease, leased := AccountLeaseFromContext(ctx)
	build := leased && lease.Channel() == ChannelBuild
	// resume 为救援换号交出的续写状态（第 7 步，见 resume.go）：这次在新账号上接着写。本期 Build 不读它（生成服务对带它的尝试限定 Playground，
	// docs/anti-truncation.md 3.12.2 full- 第 2 条）：落到 Build 等于从头重新生成，按错误交回
	resume := request.Resume
	if build && resume != nil {
		return nil, errResumeOnBuild
	}
	var entry modelEntry
	var err error
	if build {
		entry, err = c.buildModelEntry(ctx, request, lease)
	} else {
		entry, err = c.modelEntry(ctx, request.AccountID, request.Model)
	}
	if err != nil {
		return nil, err
	}
	// NB3 的 upscale、svg_layering 任务真的发送时（Playground、账户属于 NB3 范围）去掉对话、系统指令与图片设置里这种任务不收的内容（见
	// image_task.go），要放大而对话里没有图片时按参数错误返回。先于工具：下面的历史改写只算真的发送的那几条消息。说明与下面的一起写
	imageTaskNotes, imageTaskInfo, err := prepareImageTask(&request, entry, build)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	// 图片模型按这次选中账户的目录行去掉接不了的工具（见 image_tools.go）：原先在下面的校验里本地返回 400；tool_choice 随之整理，
	// 系统指令里为去掉的工具追加的要求一并撤回；NB3 的这两种任务真的发送时整组工具不发；
	// 目录行没有函数声明能力（码 10）时对话历史里的函数调用、结果与代码执行改为文本。说明在下面的本地校验都通过之后才写进该请求的管理日志
	// （换号时每个账户各记各的）。其他模型原样返回
	imageToolNotes, err := prepareImageTools(&request, entry, build)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := validateRequestedTools(request.Tools, entry.model); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := validateTranscriptionConfig(request.Config.TranscriptionConfig, entry.model); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := ValidateStopSequences(request.Config.StopSequences); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := ValidateMediaResolution(request.Config.MediaResolution); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	// prepareImageTools 与 prepareImageTask 的说明：本地返回 400 的请求（不认识的 Google 工具名、停止序列写错等）不发上游，不写“已忽略、照常发送”
	for _, note := range append(imageToolNotes, imageTaskNotes...) {
		ReportRequestNote(ctx, note)
	}
	if imageTaskInfo != "" {
		ReportRequestInfo(ctx, imageTaskInfo)
	}
	channel := ChannelPlayground
	if build {
		channel = ChannelBuild
	}
	// 按选中账户的目录行整理时偏离客户端要求的地方（NB3 范围不发最大输出、图片模型最大输出兜底、图片模型的 field 79 被忽略）写进
	// 该请求的管理日志；换号重试时每个账户各记各的
	for _, note := range nb3Notes(request, entry) {
		ReportRequestNote(ctx, note)
	}
	// 图片背景与任务按所选账户的目录与通道决定发不发（Build 不带、账户没有码 102 不带背景、账户不在 NB3 范围不带任务；Chat 的 image_size auto
	// 账户不在 NB3 范围时不发；NB3 范围的 512 改为 1K），丢掉与改写的写进管理日志
	for _, note := range prepareImageConfigForAccount(&request, entry, build) {
		ReportRequestNote(ctx, note)
	}
	// NB3 不支持结构化输出：JSON 模式与 Schema 不发给上游（各入口、Playground 与 Build 都在这里去掉，见 prepareImageStructuredOutput）
	if note, info := prepareImageStructuredOutput(&request, entry); note != "" {
		ReportRequestNote(ctx, note)
	} else if info != "" {
		ReportRequestInfo(ctx, info)
	}
	interaction := entry.defaults.InteractionStream && !build
	// 自动打开内置工具（AUTO_BUILTIN_TOOLS，见 auto_tools.go；docs/auto-tools.md 3.3）：按这次尝试的模型目录与通道判断，在截断、续写计划、包裹判断与
	// reportSentInput 之前加上，它们都看到带工具的请求；救援换号接着写时照续写状态原样加回。request.AutoTools 为 nil（off）时原样返回、autoPlan 为 nil。
	// autoPlan 为按客户端的请求算出的总条件、可开集合与 4.8 提示词表的结果，失败兜底的观察器（auto_tools_watch.go）按它武装
	request, autoPlan := c.applyInitial(ctx, request, entry, channel, interaction)
	// 协议层开启了视频模型忽略系统提示、但没有认出 Omni（启动期间别名目录取不到、别名目录缓存还没刷新等）：按所选账户的目录补做一次，
	// 说明写进该请求的管理日志（换号重试时每个账户各记各的）；在截断与报告实际输入之前，计数与发送的内容一致
	if note, ok := ignoreOmniSystemPromptBeforeSend(&request, entry.model); ok {
		ReportRequestNote(ctx, note)
	}
	if request.Truncate && entry.model.InputTokenLimit > 0 {
		if request, err = c.truncateRequest(ctx, request, entry.model.InputTokenLimit); err != nil {
			return nil, err
		}
	}
	// 降级判定按实际发送的输入校准"字数 → token"比例：此时工具约束已写进系统指令、函数已按指定筛选、对话已截断
	// 以模型轮原样发送（原生续写）：Interaction 模型与近期在该通道拒绝过的模型改回补用户消息
	request = applyPrefillMemory(ctx, request, channel, entry.model.ID, interaction)
	// sameCause 为请求的同因护栏状态（换号的各次尝试与改用其他模型共用，见 same_cause.go）：交出前的工具说明、交出前是否已因
	// MALFORMED_RESPONSE 重新生成过（判定表第 7a 行）、续写循环的同因计数、核对轮次数与每请求一行的日志都记在它上面
	sameCause := sameCauseGuardFrom(ctx)
	// plan 为 long-、full- 请求的续写计划（经 Playground 与 Build 发送时建，第 4 步起 Build 也建；按第一次发送的线格式请求算一次，重新生成与
	// 改回补用户消息的重发复用，见 newContinuationPlanFor）：建出计划即在抗截断范围内；建不出时与普通请求完全相同，并报告一次原因。在结束标记
	// 注入之前算：只有建出允许续写的计划（官网续写或模拟续写，续写循环里才有删标记的过滤器）时才加标记（docs/anti-truncation.md 3.5.1）。Build 不建
	// 官网续写计划
	var plan *longOutputPlan
	planSkip := ""
	// legacy 为抗截断关闭的 long- 请求（ANTI_TRUNCATION_ENABLED=false，见 legacy_long.go）：按抗截断之前的规则，不建续写计划、不包裹、不加结束标记，
	// 与普通请求一样经过这里；只在 Playground 发送时由 sendPlayground 按那时的规则续写（Build 照普通请求）
	legacy := resume == nil && legacyLongRequest(request)
	switch {
	case resume != nil:
		// 换号接着写：续写计划按状态（官网续写一律改成模拟续写，能否原样以模型轮结尾按这次的通道现算，见 ResumeState.planFor）
		plan = resume.planFor(channel, time.Now())
	case legacy:
	case !interaction && (request.LongOutput || request.FullOutput):
		_, planInput := playgroundWireRequest(request, entry)
		if plan, planSkip = newContinuationPlanFor(planInput, entry.defaults, entry.model.ID, channel); plan == nil {
			reportContinuation(ctx, ContinuationProgress{Stage: ContinuationSkipped, Stop: planSkip})
		}
	}
	// full- 的工具包裹（见 wrap.go）：通过适用条件后在这里加上 final 声明与交付规则（不进客户端工具契约、不经过 toolGuard），之后的 source 带着它，
	// 重新生成与改回补用户消息经 rebuild 照原样重建、不重复叠加；不能包裹的 full- 照常加结束标记。经 Playground 与 Build 发送都能包裹（第 4 步 at4b
	// 起；Build 编码另写 ANY + ["final"]，见 build.go）。本模型（按这次发送的通道）因连续 3 次“发一段就停”暂停包裹期间同样不包裹（进程内记忆，见
	// wrap_pause.go）
	if resume != nil {
		// 换号接着写：包裹与结束标记照原请求的注入（与之前各轮逐字节相同，不按新账号重新判断，见 ResumeState.restoreInjection）
		request = resume.restoreInjection(request)
	} else if !legacy {
		request = applyWrapDecision(ctx, request, entry, plan, planSkip, interaction, sameCause, c.wrapPausedUntil(request, entry.model.ID, channel))
		// 结束标记（第二层，见 end_marker.go）：在这里加，重新生成、改回补用户消息与续写各轮都带着同样的注入，reportSentInput 按注入后的内容校准
		request = applyEndMarker(ctx, request, plan, planSkip, interaction, sameCause)
	}
	reportSentInput(ctx, channel, request)
	if resume == nil {
		// 这次发送采用的最大输出（被下限提高到的值、截到单轮上限，见 output_limit.go）。换号接着写时总上限照续写状态，已在第一次 Generate 报告过
		reportOutputLimit(ctx, request, entry, channel, interaction, plan, sameCause)
	}
	// contract 为需要在事件流上核对的工具约束（见 prepareToolRequest）：Interaction 与 Build 通道照旧经 forward 核对；
	// Playground 通道在下面的解码循环里核对，必须调用时扣住事件，违约且还没交出事件时同账号重新生成（见 tool_guard.go）
	contract := request.toolContract
	if interaction {
		events, err := c.generateInteraction(ctx, request, entry)
		if err != nil {
			return nil, err
		}
		return contract.forward(ctx, events, nil), nil
	}
	// 超过 63 字节的函数名按截短名发往上游（Playground 与 Build 通道相同，见 wireFunctionName）：每次尝试（换号时每个账号各一行）写一行
	// 截短名与原名的对照（INFO），上游结束说明、重新生成说明与排查记录里引用的截短名据此对应到客户端的函数
	if info := wireFunctionNamesInfo(request.Tools.Functions); info != "" {
		ReportRequestInfo(ctx, info)
	}
	var guard *toolGuard
	if !build {
		guard = newToolGuard(contract)
	}
	// hold 为 full- 请求的扣住缓冲（一次性交付，见 full_output.go）：经 Playground 与 Build 发送时内容事件全部扣住，写完或救不回时连同用量与结束
	// 事件一次放出；与工具约束的扣住叠加时都放行才放出（先过 guard.admit，Build 没有 guard）。不是 full- 时为 nil
	hold := newFullHold(request)
	if resume != nil {
		// 换号接着写（full-）：之前各次 Generate 扣住、还没交给 app 的正文与来源先放进这次的扣住缓冲（扣住即暂停首事件计时），已有可见正文，扣住期间
		// 按上游静默阈值判断（第 5 步）
		// （状态本身不改：这次尝试在续写循环之前就失败时，换号循环把同一个状态挂到下一次尝试上）
		if hold.preload(ctx, resume.held) {
			hold.markContent(ctx, plan)
		}
	}
	// failureError 为救不回时按失败方式 error 丢掉已写内容、返回 *AntiTruncationFailedError（ANTI_TRUNCATION_NONSTREAM_FAILURE=error，默认 partial）
	failureError := request.AntiTruncation != nil && request.AntiTruncation.FailureError
	// breaks 暂存当前这次尝试里回答已经完整之后的读流中断（WARN，见 stream_break.go 的 streamBreakNotes）：重新生成时清空，
	// 请求按正常完成结束时写出，以错误结束时丢弃。发送与 long- 续写各轮的上下文都从 ctx 派生，settleStreamBreak 经它暂存
	breaks := &streamBreakNotes{}
	ctx = contextWithStreamBreakNotes(ctx, breaks)
	// source 为整理成线格式之前的请求：改回补用户消息与因结束原因换输入都在它上面改，再按第一次发送的步骤重建
	// （因工具约束重新生成时另把工具要求写得更明确，见 rebuild）
	source := request
	var wireRequest GenerateRequest
	request, wireRequest = playgroundWireRequest(source, entry)
	// reply 为非流式请求在过载功能开启时的交出前扣住（见 reply_hold.go）：这次发送以模型过载结束时整段丢弃、按还没交出处理；不符合条件时为 nil。
	// 按发往上游的请求判断会不会按官网分段（与 sendPlayground 同一个请求）
	reply := newReplyHold(ctx, wireRequest, build, resume != nil, entry.defaults)
	// toolHint 为这次发送加在系统指令末尾的工具说明（抗截断范围内的重新生成才有，第一次发送恒为空，见 tool_unavailable_hint.go）：
	// 每次因结束原因重新生成时按被放弃那次的结果重新决定（MALFORMED_RESPONSE 之后一定没有），流中断原样重发与改回补用户消息的重发保留当次的
	toolHint := ""
	// rebuild 按 source、工具要求的级别与工具说明重建发往上游的请求（级别与第一次发送相同、没有工具说明时与第一次发送的步骤相同）
	rebuild := func() {
		next := guard.apply(source)
		next.toolHint = toolHint
		request, wireRequest = playgroundWireRequest(next, entry)
	}
	// rounds 记录 long- 请求的续写是否已决定发第二轮（见 continuation.go）：之后不再重新生成、不再按原生续写被拒改回补用户消息。
	// 续写的后续轮次在原始上下文 ctx 上发送：重发的上下文（resendCtx）每次开始发送都重新起算首事件计时，续写各轮不能这样。
	// 必须调用工具时第一轮的事件先扣住，还没调用就结束的第一轮可能被重新生成放弃（见 longOutputRounds.mayRegenerate）
	// regenerations 为本请求的重新生成次数（换号重试的各次尝试共用，见 regenerate.go）
	regenerations := regenerationBudgetFrom(ctx)
	// stopSequences 为请求带停止序列（在本地匹配）：续写循环不尾部扣住（见 tailHoldWanted）。blockRegenerate 为交出前被上游内容拦截时降低思考
	// 重新生成（抗截断范围内，ANTI_TRUNCATION_BLOCK_RETRIES=0 时不做，见 regenerate.go）
	rounds := &longOutputRounds{
		holdsTools: guard.holds(), antiTruncation: plan != nil, same: sameCause, stopSequences: len(request.Config.StopSequences) > 0,
		blockRegenerate: plan != nil && (request.AntiTruncation == nil || !request.AntiTruncation.BlockLegacy),
	}
	// limited 判断要求必须调用、却没有调用就结束的回复就是被客户端给出的最大输出截断的：不算违约，写一行说明，照官网如实按 max_tokens 结束
	limitedRequest := request
	limited := func(finish *Event) bool {
		if !clientLimitReached(limitedRequest, entry, channel, plan, finish, rounds.finalSegment) {
			return false
		}
		ReportRequestInfo(ctx, toolLimitReachedInfo(contract, *limitedRequest.Config.MaxOutputTokens))
		return true
	}
	// askSearchPending 为“要求联网但没开工具”留到这次 Generate 结束时再决定写不写的那一行（见 noteAskSearchAtExit）
	var askSearchPending *GenerateRequest
	if plan != nil {
		// 没开任何工具、提示里却要求联网搜索：写一行说明（每请求最多一行，只记类别；3.14.3）。包裹的 full- 按客户端请求判断（final 是本服务加的）。
		// 搜索可能由自动打开内置工具接手（applyInitial 判断的总条件成立、google_search 在可开集合里；救援换号接着写时照第一次 Generate 的判断）时，
		// 留到这次 Generate 结束再看本请求是否真的自动打开了搜索（auto_search、regen_search），打开了才不写（提前打开了读网页或代码执行时 client 已带工具，
		// noteAskSearchWithoutTools 同样不写；管理页标签与 diag_truncation.sh 与此同一口径，见 docs/auto-tools.md 4.6）；客户端声明过工具、本请求已停用等自动工具不会接手搜索的请求当场决定：本请求之前的
		// 尝试已自动打开过搜索（提前打开后被上游拒绝、首事件超时而停用并换号，标志已有 auto_search）时同样不写，否则照原样写（off 时没有这些标志，与原先相同）
		client := unwrapRequest(source)
		if source.autoSearchHandled {
			askSearchPending = &client
		} else if !autoSearchOpened(ctx, source, autoPlan) {
			noteAskSearchWithoutTools(ctx, client, sameCause)
		}
	}
	// noteAskSearchAtExit 在这次 Generate 结束时（发送阶段就失败返回、解码 goroutine 退出之前）决定留下的那一行：本请求自动打开过搜索（提前开或兜底打开，
	// 标志 auto_search、regen_search，或这次发送、每请求状态里带着自动加的 google_search）时不写，否则照 off 的原文写
	noteAskSearchAtExit := func() {
		if askSearchPending == nil {
			return
		}
		client := *askSearchPending
		askSearchPending = nil
		if !autoSearchOpened(ctx, source, autoPlan) {
			noteAskSearchWithoutTools(ctx, client, sameCause)
		}
	}
	// trail 为本次 Generate 的中断记录登记（见 interrupt_record.go）：Playground 的每次发送与 long- 续写的每一轮在解码结束时记一段，
	// 下面决定重发或结束之后写下一步。发送与续写各轮的上下文都从 ctx 派生
	trail := newGenerationTrail(ctx, rounds)
	ctx = contextWithGenerationTrail(ctx, trail)
	sendRequest := func(sendCtx context.Context) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
		if autoPlan != nil && resume == nil {
			// 自动打开内置工具（docs/auto-tools.md 11.R8）：记下这次发送带不带自动工具，app 层判首事件超时时据此停用（DisableAutoToolsAfterFirstEventTimeout）
			autoPlan.state.noteSent(len(source.autoTools) > 0)
		}
		if build {
			return c.sendBuild(sendCtx, wireRequest, entry, ctx, rounds, plan)
		}
		return c.sendPlayground(sendCtx, wireRequest, entry, ctx, rounds, plan)
	}
	// 重发（续写回退、重新生成）不报告请求阶段，开始向上游发送时重新起算首事件计时（见 regenerate.go）
	resendCtx := resendContext(ctx)
	// prefillFallback 处理上游拒绝原生续写：记住该模型与通道（之后同模型同通道直接补用户消息）。重发与重新生成一样先经
	// AccountLease.ReserveRegeneration 占每分钟名额与出口令牌（不占重新生成次数）：准入时把请求改回补用户消息、写一行请求说明并返回空串；
	// 账号已冷却、名额已满或出口限速时不在本次尝试重发，写一行说明并返回不准入的原因，调用方交出 *PrefillRetryError 由 app 层换号再试
	prefillFallback := func(cause error) string {
		rememberPrefillRejected(channel, entry.model.ID, time.Now())
		if plan != nil {
			// 同一请求的续写各轮同样直接补用户消息（计划按第一次发送算出，原生预填充的判断要跟着改）
			plan.prefill = false
		}
		if lease, leased := AccountLeaseFromContext(ctx); leased {
			if denied := lease.ReserveRegeneration(entry.model.ID); denied != "" {
				ReportRequestNote(ctx, prefillFallbackDeniedNote(entry.model.ID, channel, denied, cause))
				return denied
			}
		}
		ReportRequestNote(ctx, prefillFallbackNote(entry.model.ID, channel, cause))
		source = withPrefillContinuation(source)
		rebuild()
		reportSentInput(ctx, channel, request)
		return ""
	}
	// autoRetried 为上游因自动工具报错（docs/auto-tools.md 5.8 情形一、二）后去掉自动工具、在同账号原样重发的那一次：那次发送解码结束、没有再报同类错误时
	// 记下“本模型在这个通道上暂不自动打开内置工具”（L8，见 settleAutoRetry）；没有时为 nil。只在发送与解码的同一条执行线上读写
	var autoRetried *autoErrorRetry
	// autoErrorFallback 处理带自动工具的发送遇到的上游错误（5.8；调用方保证这次发送还没交出任何内容、续写还没发第二轮）。这次发送不带自动工具（off、
	// 客户端自己声明了工具、本请求已停用等）或救援换号接着写时什么都不做：
	//   - 情形一（HTTP 400，不是原生续写被拒）与情形二（能认出是搜索额度的 429，这次发送带 google_search）：先停用本请求的自动工具，再去掉全部自动工具、
	//     重建请求、补 auto_off；本请求已用过这一次重发（400 与搜索额度 429 共用）时写 L7 的不重发写法、照原规则把错误交出；ReserveRegeneration 不准入
	//     （每分钟名额已满、出口限速、账号冷却）时写 L7 的换号写法，把错误包成 *AutoToolRetryError 交出（照 prefillFallback 的先例：app 层换号、指定账号的
	//     请求在原账号再试，不冷却、不计入额度失败与连续失败上限，之后的尝试已停用自动工具、按 off 发送）；否则写 L7、返回真，调用方在同账号原样重发一次
	//     （不占重新生成次数）。情形二的 429 因此不交给 app 层冷却：不冷却账号、不计入 IP 端口限流与坏号记忆
	//   - 情形三（分不清原因的 429 与过载策略认不出的 5xx）：停用本请求的自动工具、写 L10、补 auto_off，错误照原规则交给 app 层（冷却、换号不变）；本请求
	//     之后的尝试不再加自动工具，同一 Generate 里之后的发送前去掉自动工具
	//   - 与工具无关的错误（带额度指标的模型额度 429、过载、401、403 等）：照原规则，不停用
	//
	// 返回值：是否在同账号原样重发，以及调用方之后交出的错误（不准入时为包好的 *AutoToolRetryError，其余为 cause 原样）
	autoErrorFallback := func(cause error) (bool, error) {
		if autoPlan == nil || resume != nil || len(source.autoTools) == 0 || ctx.Err() != nil {
			return false, cause
		}
		kind, status := autoUpstreamError(cause, source.autoTools, source.PrefillTail)
		state := autoPlan.state
		switch kind {
		case autoErrorUnrelated:
			return false, cause
		case autoErrorUnclear:
			state.disable()
			if state.noteOnce("L10") {
				ReportRequestNote(ctx, autoUnclearErrorNote(status))
			}
			interruptRecordFrom(ctx).addFlag(flagAutoOff)
			return false, cause
		}
		// 先停用，再去掉自动工具与重发（docs/auto-tools.md 3.4）
		state.disable()
		tools := slices.Clone(source.autoTools)
		source = withoutAutoTools(source)
		rebuild()
		interruptRecordFrom(ctx).addFlag(flagAutoOff)
		label := "HTTP 400"
		var retryDelay time.Duration
		if kind == autoErrorSearchQuota {
			label = "搜索额度 HTTP 429"
			var rpcError *RPCError
			if errors.As(cause, &rpcError) {
				retryDelay = rpcError.RetryDelay
			}
		}
		denied, resentOnce := "", false
		if !state.takeFallback() {
			denied, resentOnce = autoReasonResentOnce, true
		} else if lease, leased := AccountLeaseFromContext(ctx); leased {
			denied = lease.ReserveRegeneration(entry.model.ID)
		}
		if state.noteOnce("L7") {
			ReportRequestNote(ctx, autoErrorFallbackNote(label, tools, denied, !resentOnce))
		}
		switch {
		case resentOnce:
			return false, cause
		case denied != "":
			return false, &AutoToolRetryError{Err: cause, Denied: denied}
		}
		autoRetried = &autoErrorRetry{kind: kind, tools: tools, retryDelay: retryDelay}
		return true, cause
	}
	// settleAutoRetry 在去掉自动工具重发的那一次解码结束时决定记不记忆（5.8 第 4 步）：没有再报同类错误（400 之后不是 400、搜索额度 429 之后不是搜索额度
	// 429）就记下本模型在这个通道上暂不自动打开内置工具（400 记 30 分钟，搜索额度 429 按重试时间），写 L8；再报同类错误时不记忆（说明错误与工具无关），
	// 请求已结束时不判断
	settleAutoRetry := func(decodeErr error) {
		retried := autoRetried
		autoRetried = nil
		if retried == nil || ctx.Err() != nil {
			return
		}
		if kind, _ := autoUpstreamError(decodeErr, retried.tools, false); kind == retried.kind {
			return
		}
		until := c.autoToolRejections.rememberAfter(entry.model.ID, channel, retried.kind == autoErrorSearchQuota, retried.retryDelay)
		ReportRequestInfo(ctx, autoRememberInfo(entry.model.ID, channel, until))
	}
	sendStarted := time.Now()
	response, decodeStream, err := sendRequest(ctx)
	if err != nil && request.PrefillTail && ctx.Err() == nil && prefillRejectedError(err) {
		if denied := prefillFallback(err); denied != "" {
			err = &PrefillRetryError{Err: err, Denied: denied}
		} else if !restartFirstEvent(ctx) {
			// 首事件计时恰好到期：这次尝试正被取消，app 层按首事件超时换号
			err = context.Canceled
		} else {
			response, decodeStream, err = sendRequest(resendCtx)
		}
	}
	if err != nil {
		// 自动打开内置工具（docs/auto-tools.md 5.8 情形一、二）：去掉自动工具后在同账号原样重发一次；重发仍失败时照原样返回这次的错误、不记忆；
		// 本账号不准入时交出 *AutoToolRetryError 由 app 层换号再试
		var resend bool
		if resend, err = autoErrorFallback(err); resend {
			if !restartFirstEvent(ctx) {
				err = context.Canceled
			} else {
				response, decodeStream, err = sendRequest(resendCtx)
			}
		}
	}
	if err != nil {
		noteAskSearchAtExit()
		return nil, err
	}
	matcher := newStopSequenceMatcher(request.Config.StopSequences)
	if resume != nil && resume.stopPending != "" {
		// 换号接着写：交出时停止序列匹配器暂存的正文（可能是跨在接缝上的停止序列的开头）接着匹配，与同账号续写时匹配器跨轮持续相同（判定表 3.4
		// 停止序列一行：在合并后的流上匹配）。状态本身不改（这次尝试在续写循环之前就失败时，换号循环把同一个状态挂到下一次尝试上）
		if matcher != nil {
			matcher.pending = resume.stopPending
		} else {
			hold.preload(ctx, []Event{{Kind: EventText, Text: resume.stopPending, ReceivedAt: time.Now()}})
		}
	}
	var stopTokenCount <-chan tokenCountResult
	cancelTokenCount := func() {}
	if matcher != nil {
		countContext, cancel := context.WithCancel(ctx)
		cancelTokenCount = cancel
		results := make(chan tokenCountResult, 1)
		stopTokenCount = results
		countRequest := TokenCountRequest{
			Model: request.Model, System: systemWithEndMarker(request), Contents: request.Contents, Tools: request.Tools,
		}
		// 账户 ID 先取出来：解码 goroutine 改回补用户消息时会整体改写 request
		accountID := request.AccountID
		go func() {
			count, countErr := c.CountTokensForAccount(countContext, accountID, countRequest)
			results <- tokenCountResult{count: count, err: countErr}
			close(results)
		}()
	}
	events := make(chan Event, 8)
	go func() {
		defer close(events)
		// 留到结束时决定的“要求联网但没开工具”：每个出口都经过这里（在关闭事件流之前）
		defer noteAskSearchAtExit()
		defer cancelTokenCount()
		// heldRound 为建不出续写计划的 full- 请求为第一轮登记的结束函数（见 full_output.go 的 fullHeldRound；建出计划时由 decodeRounds 登记）：
		// 扣住期间本服务的期限到期只结束这一轮，每次发送的响应体都接到它上面；每个出口报告一次最终结果，清除登记
		heldRound := newFullHeldRound(ctx, hold, plan)
		defer heldRound.end(ctx, false)
		response.Body = heldRound.attach(response.Body)
		// 重新生成后换成新的响应：panic 恢复关闭的是当前持有的那一个
		body := &currentBody{body: response.Body}
		defer recoverDecodePanic(ctx, events, body)
		// 每个响应各自登记取消时关闭（回调在另一个 goroutine 里运行，只读它自己的那个正文）
		closeOnCancel := func(closer io.Closer) func() bool {
			return context.AfterFunc(ctx, func() {
				_ = closer.Close()
			})
		}
		stopClose := closeOnCancel(response.Body)
		defer func() { stopClose() }()
		send := func(event Event) error {
			// Build 通道的事件已带有上游报告的实际模型，其余事件标为本次请求的模型
			if event.ProviderModel == "" {
				event.ProviderModel = entry.model.ID
			}
			select {
			case events <- event:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var usage *Usage
		// usageModel 为用量所在块标明的模型（Build 通道最后一块报告实际服务的模型），重发用量事件时保留
		usageModel := ""
		var finish *Event
		var output generatedOutputParts
		if resume != nil {
			// 换号接着写：之前各次 Generate 的输出接着记（命中停止序列时按合并后的输出补全用量，见 ResumeState.observed）
			output = resume.cloneObserved()
		}
		matchedStopSequence := ""
		// autoUsed 为这次发送交出的事件用上了自动加的工具（带查询或来源的来源事件、代码执行片段，见 auto_tools.go 的 autoToolUsed）：重新生成时清零
		// （放弃的那次没有交出），结束前补 auto_used 标志（docs/auto-tools.md 7.3）。换号接着写（full-）时从续写状态里扣住的内容起算：之前各次
		// Generate 扣住的来源经 preload 放进扣住缓冲、不经 emitEvent，交出时一并交给客户端（接手后 delivered 为真，不会重新生成清零）
		autoUsed := resume.heldAutoUsed()
		noteAutoUsed := func() {
			if autoUsed {
				interruptRecordFrom(ctx).addFlag(flagAutoUsed)
			}
		}
		// delivered 为已经向客户端交出过内容（正文、思考、工具调用、媒体等任何事件）：之后不再重新生成。full- 扣住时正文或客户端函数调用
		// 放进扣住缓冲即算（思考不算，判定表的 D，见 full_output.go）
		delivered := resume != nil
		// calledFunction 为已经向客户端交出过函数调用（工具约束扣住、没有放出的不算；full- 扣住时客户端函数调用事件放进扣住缓冲即算，
		// 正文不算）：之后上游以错误或内容策略类原因结束时按 stop 正常结束（见 trailing.go）。与 delivered 一样不随重新生成清零：
		// 交出函数调用即已交出内容，之后不会再重新生成
		calledFunction := hold.holdsToolCall()
		// attemptStarted 为本次发送的开始时刻：重新生成前按它估计再来一次要多久，剩余期限不够时不重新生成
		attemptStarted := sendStarted
		// watch 为自动打开内置工具的失败兜底观察器（见 auto_tools_watch.go；docs/auto-tools.md 5.3）：可能兜底时扣住思考、截住幽灵调用与代码执行片段，
		// 解码结束后求兜底信号、提交一次重新生成（建出续写计划的 long-/full- 的第一轮由续写循环的钩子在判定之前求，5.5）。AutoTools 为 nil（off）、
		// 救援换号接着写、客户端自己决定了工具等情形为 nil，emitEvent 走原路径
		var watch *autoToolWatch
		// firstEventElapsed 为判断首事件超时够不够再来一次时用的耗时：本次发送扣住过事件（工具约束、full- 或自动工具的观察器）时为到扣住第一个事件的耗时
		firstEventElapsed := func(elapsed time.Duration) time.Duration {
			return min(guard.firstEventElapsed(elapsed), hold.firstEventElapsed(elapsed), watch.firstEventElapsed(elapsed),
				reply.firstEventElapsed(elapsed))
		}
		// deliverOne 交出一个通过工具约束核对的事件：full- 放进扣住缓冲（写完或救不回时再一次放出），其余交给 app 层；置 delivered、calledFunction。
		// 观察器放出扣住与截住的事件也经它（与原来内容、顺序完全相同，只是更晚交出）
		deliverOne := func(next Event) error {
			if hold != nil {
				// full- 扣住（挂点甲）：放进缓冲即当作已交出，写完或救不回时再一次放出
				hold.admit(ctx, next, attemptStarted)
				if !delivered && fullHoldDelivers(next) {
					delivered = true
					rounds.markDelivered()
					// 第一个可见正文放进扣住缓冲：之后扣住期间按上游静默阈值判断（第 5 步，见 fullHold.markContent）
					hold.markContent(ctx, plan)
				}
				if next.Kind == EventToolCall && next.ToolCall != nil {
					calledFunction = true
				}
				return nil
			}
			if !delivered {
				delivered = true
				// long- 请求的第一轮据此判断这次结果还会不会被重新生成放弃（见 continuation.go 的 decodeRounds）
				rounds.markDelivered()
			}
			if reply.holding() {
				// 非流式、过载功能开启（见 reply_hold.go）：放进缓冲，这次发送解码结束后按结果丢弃或原样放出
				if err := reply.admit(ctx, next, attemptStarted, send); err != nil {
					return err
				}
			} else if err := send(next); err != nil {
				return err
			}
			if next.Kind == EventToolCall && next.ToolCall != nil {
				calledFunction = true
			}
			return nil
		}
		// forward 放行一个内容事件：工具约束必须调用时扣住到第一个通过核对的调用，违约时结束这次解码（见 tool_guard.go），通过的经 deliverOne 交出
		forward := func(event Event) error {
			pass, held, violation := guard.admit(event)
			if violation != nil {
				return violation
			}
			if held {
				guard.pauseOnHold(ctx, attemptStarted)
			}
			for _, next := range pass {
				if err := deliverOne(next); err != nil {
					return err
				}
			}
			return nil
		}
		emitEvent := func(event Event) error {
			switch event.Kind {
			case EventUsage:
				if event.Usage != nil {
					value := *event.Usage
					usage = &value
					usageModel = event.ProviderModel
				}
				return nil
			case EventFinish:
				value := event
				finish = &value
				return nil
			default:
				event = assignLocalCallID(event)
				if event.Kind == EventGrounding && autoSearchSent(request) {
					// 这次发送的 google_search 是自动加的：Anthropic 入口据此不输出搜索块、不报搜索次数（docs/auto-tools.md 7.1）
					event.AutoSearch = true
				}
				if event.Kind == EventGrounding && entry.defaults.ImageV3 {
					// NB3 的图片搜索：展示图片来源是官方的使用条件，协议层据此把每个图片来源都交给客户端（Playground 与 Build 都在这里标）
					event.ImageSources = true
				}
				autoUsed = autoUsed || autoToolUsed(request, event)
				output.observe(event)
				if request.Config.HideThinking && event.Kind == EventReasoning {
					if event.ThoughtSignature == "" {
						return nil
					}
					event = hiddenThought(event)
				}
				if watch != nil {
					// 自动打开内置工具的观察器（docs/auto-tools.md 5.3）：可能兜底时扣住思考、截住幽灵调用与代码执行片段，其余经 forward 放行
					return watch.admit(event)
				}
				// 工具约束：必须调用时扣住到第一个通过核对的调用，违约时结束这次解码（见 tool_guard.go）
				return forward(event)
			}
		}
		if autoPlan != nil {
			// commit 提交一次兜底的重新生成（docs/auto-tools.md 5.3 的 resolve 第 4 项）：5.4 里所有会让兜底放弃的判断都提前到这里——请求已结束、剩余期限
			// 与首事件超时（regenerationTimeShort 原文）、重新生成次数、账号准入（ReserveRegeneration 原文，拒绝时退还次数）。全部通过即已占用一次重新
			// 生成与一次重发名额，返回占用的序号；不能时返回原因原文。续写循环的第一轮钩子在同一个 goroutine 里同步调用它
			commit := func() (int, string) {
				if ctx.Err() != nil {
					return 0, autoReasonEnded
				}
				elapsed := time.Since(attemptStarted)
				if short := regenerationTimeShort(ctx, elapsed, firstEventElapsed(elapsed)); short != "" {
					return 0, short
				}
				sequence, ok := regenerations.take()
				if !ok {
					return 0, autoReasonBudget()
				}
				if lease, leased := AccountLeaseFromContext(ctx); leased {
					if denied := lease.ReserveRegeneration(entry.model.ID); denied != "" {
						regenerations.giveBack()
						return 0, denied
					}
				}
				return sequence, ""
			}
			watch = newAutoToolWatch(ctx, autoPlan, autoToolWatchOptions{
				stream: request.Stream, legacy: legacy, full: hold != nil, unguarded: guard == nil, rounds: rounds, budget: regenerations,
				forward: forward, commit: commit, delivered: func() bool { return delivered },
				// 停止序列匹配器暂存的正文（可能是停止序列的开头，还没经过观察器）也按已交出算：它之后跟着任何非正文事件（含结束事件）都会先被放出、交给客户端。
				// 普通请求的 resolve 在结束事件之后、暂存已放出；续写循环的第一轮钩子在本轮结束事件发出之前，这时暂存的正文在保留信号后仍会交出，不能再重新生成，
				// L4 的原因同样按“客户端已收到内容”写
				pendingText: func() bool { return matcher != nil && matcher.pending != "" },
			})
			// 中断记录、legacy 的轮末报告、Build 与续写循环的流尾判断在这次生成结束时读“已交出”：观察器还扣着、不兜底时随后原样放出的事件按已交出算；
			// 续写循环的第一轮钩子、判定后核对与每轮末观测经它
			rounds.auto = watch
		}
		emit := func(event Event) error {
			if matcher == nil {
				return emitEvent(event)
			}
			if pending := matcher.boundary(event.Kind); pending != "" {
				if err := emitEvent(Event{Kind: EventText, Text: pending, ProviderModel: event.ProviderModel}); err != nil {
					return err
				}
			}
			if event.Kind != EventText {
				return emitEvent(event)
			}
			text, matched := matcher.write(event.Text)
			if text != "" {
				event.Text = text
				if err := emitEvent(event); err != nil {
					return err
				}
			}
			if matched != "" {
				matchedStopSequence = matched
				return errStopSequenceMatched
			}
			return nil
		}
		var err error
		for {
			// 自动打开内置工具：每次发送开始解码之前重算这次能不能兜底、扣不扣思考（已带的工具、剩余次数随重发变化）
			watch.arm(source, attemptStarted)
			reader := &streamReadFailure{source: streamSource(ctx, response.Body)}
			err = heldRound.roundError(decodeStream(reader, emit))
			// 自动打开内置工具（docs/auto-tools.md 5.4 第 1 步）：解码结束后第一步按这次的结束求兜底信号（普通请求与 legacy 不判帧形态，excluded 恒为假）。
			// 能兜底时保留扣住的事件与已提交的信号，由下面的兜底分支打开工具重新生成；否则把扣住的事件按原顺序放出，随后的分支照原样处理
			if releaseErr := watch.resolve(finish, &output, rounds.wrapLast, err, false); releaseErr != nil && err == nil {
				// 放出时客户端已断开
				err = releaseErr
			}
			// 自动打开内置工具（5.8）：去掉自动工具重发的那一次没有再报同类错误时记下拒绝记忆
			settleAutoRetry(err)
			// 非流式、过载功能开启（见 reply_hold.go）：这次发送以模型过载结束时扣住的事件整段丢弃，按客户端还没收到内容走下面的原有分支（同账号重发或把错误作为
			// 首个事件交给 app 层换号）；其他结果把扣住的事件按原顺序放出，随后的分支与不扣住时相同
			if reply.discardable(ctx, err, calledFunction, rounds) {
				ReportRequestInfo(ctx, replyDiscardInfo(reply.discard(ctx), err, time.Since(attemptStarted)))
				delivered, autoUsed = false, false
				rounds.undeliver()
				trail.undeliverPending()
				// 停止序列匹配器暂存的正文属于丢弃的这次：清掉，出口前的 flush 不再交出
				matcher = newStopSequenceMatcher(request.Config.StopSequences)
				matchedStopSequence = ""
			} else if releaseErr := reply.release(send); releaseErr != nil && err == nil {
				// 放出时客户端已断开
				err = releaseErr
			}
			// resend 为决定在同一账号重发时这次发送的下一步（写进中断记录日志行，见 generationTrail.settle）
			resend := ""
			if err == nil && finish != nil && finish.ProviderReason == ProviderReasonPolicyFrame {
				// 抗截断判为策略提示帧嫌疑（判定表第 21 行）：不在同账号重发、不重新生成、不按工具约束重来，以这个结束事件收尾
				break
			}
			// autoRetry 为这次带自动工具的发送以上游错误结束（流尾 400、搜索额度 429 等，抗截断范围的第一轮经续写循环原样交回）、客户端还没收到内容：去掉自动
			// 工具后同账号原样重发一次（docs/auto-tools.md 5.8 情形一、二）；分不清原因的 429/5xx 只停用自动工具、照下面的原有分支处理（情形三）。上游先以
			// 5.1 先排除的那类结束（autoExcludedFinish：读不出的结束原因、策略提示帧、malformed_response、上游拦截类结束原因、判定表第 16a 行）收尾、
			// 之后流尾报错时不走退路也不停用，照 off 的原有分支处理（安全边界：交出前的拦截不重来）。只出现过读不出的结束原因、之后流尾报错的，DecodeGenerateStream 不放出待定的结束事件（finish 为 nil），
			// 另按 rounds.unreadableTailSeen 排除
			autoRetry := false
			if err != nil && !delivered && !rounds.started() && !errors.Is(err, errStopSequenceMatched) && !autoExcludedFinish(finish) &&
				!rounds.unreadableTailSeen() {
				// 本账号不准入时 err 换成 *AutoToolRetryError（照下面的原有分支交出，app 层换号再试）
				autoRetry, err = autoErrorFallback(err)
			}
			violation := guard.violation(err, finish)
			if violation != nil && err == nil && limited(finish) {
				// 扣住的内容交出、照上游的 max_tokens 结束
				for _, event := range guard.yield() {
					if err = deliverOne(event); err != nil {
						break
					}
				}
				if delivered {
					trail.deliverPending()
				}
				break
			}
			if violation != nil {
				// 工具约束未满足：还没交出事件时同账号重新生成（工具要求写得更明确），否则以 *ToolContractError 结束（扣住的事件不交出）
				err = violation
				if rounds.antiTruncation && violation.Kind == ToolContractMissingCall && violation.Blocked == "" && finish != nil &&
					finish.FinishUnreadable {
					// 抗截断范围内：结束原因读不出时如实结束，不在同一账号上重来。上游拦截类原因与普通请求相同：内容拦截类（contentBlockedFinish）
					// 由 guard.violation 记上、不重来，其余照常加强工具要求重新生成
					violation.Blocked = finish.FinishReason
				}
				if ctx.Err() != nil {
					break
				}
				elapsed := time.Since(attemptStarted)
				// 有随机后缀时换一个新的，工具要求还没到第 2 级时再加强一级；两样都不能变时（没有随机后缀、要求已是第 2 级）这次发送会与
				// 上一次逐字节相同，与批次 B 一样不再重新生成（见 toolRegeneration）。换后缀的函数有状态（记着换过的后缀），只调用这一次，
				// 结果留着重新生成时用
				varied, variedOK := regenerationVariant(ctx, source)
				sequence, ok := toolRegeneration(ctx, toolRegenerationInput{
					violation: violation, finish: finish, delivered: delivered, continued: rounds.started(),
					unchanged: !variedOK && !guard.canStrengthen(),
					elapsed:   elapsed, firstEventElapsed: firstEventElapsed(elapsed), budget: regenerations, model: entry.model.ID,
				})
				if !ok {
					break
				}
				var changed []string
				if variedOK {
					source, changed = varied, append(changed, "已换随机后缀")
				}
				if guard.strengthen() {
					changed = append(changed, "已加强工具要求")
				}
				rebuild()
				ReportRequestNote(ctx, toolRegenerationNote(violation, finish, elapsed, sequence, strings.Join(changed, "，")))
				resend = "同账号重新生成（" + strings.Join(changed, "，") + "）"
			} else if signal := watch.committed(); signal.tool != "" {
				// 自动打开内置工具的失败兜底（docs/auto-tools.md 5.4）：客户端还没收到内容、模型去调没开的内置工具，期限、次数、准入都已在 commit 里通过，
				// 这里只改请求与重发：同账号打开该工具（追加在已有自动工具之后），有随机后缀照样换（打开工具已改变输入，没有也重新生成），不加“没有可用
				// 工具”说明（与打开的工具矛盾）；之后的尝试（换号、改用其他模型）一开始就带上。兜底占用交出前重新生成的每请求 2 次，上限不变
				if ctx.Err() != nil {
					// 提交之后请求才被取消：放出扣住的事件、写 L4、补 want_*、退还次数
					if releaseErr := watch.giveUp(ctx, signal, autoReasonEnded); releaseErr != nil && err == nil {
						err = releaseErr
					}
					break
				}
				// 清除已提交的信号；扣住的事件留到下面收尾时的 watch.reset() 丢弃（属于被放弃的这次发送），中断记录的这一段改回未交出
				watch.consume()
				trail.undeliverPending()
				sequence, elapsed := signal.sequence, time.Since(attemptStarted)
				changed := []string{"已打开 " + signal.tool}
				if source.wrap != nil {
					// 工具包裹的 full-（5.5）：去掉包裹（系统提示与工具恢复成客户端原始的字节）、改用结束标记，再打开工具（final 的 ANY 模式与内置工具同开没有
					// 证据）；下一次发送的续写循环看到没有包裹，不再建包裹状态。请求标志里已有的 wrap 保留（本请求用过包裹）。ANTI_TRUNCATION_MAX_ROUNDS=0
					// 时包裹照常启用、applyEndMarker 却不加标记（核对轮发不出，已写“不加结束标记”的 INFO），输入只写去掉了包裹
					source = applyEndMarker(ctx, unwrapRequest(source), plan, planSkip, false, sameCause)
					if source.endMarker {
						changed = append(changed, "已去掉工具包裹（改用结束标记）")
					} else {
						changed = append(changed, "已去掉工具包裹")
					}
				}
				source.Tools.Google = append(slices.Clone(source.Tools.Google), signal.tool)
				// 兜底打开的工具同样是自动加的：来源事件照样置 AutoSearch，交出的输出用上它时补 auto_used（docs/auto-tools.md 7.1、7.3）
				source.autoTools = append(slices.Clone(source.autoTools), signal.tool)
				if varied, ok := regenerationVariant(ctx, source); ok {
					source, changed = varied, append(changed, "已换随机后缀")
				}
				toolHint = ""
				rebuild()
				autoPlan.state.noteFallback(signal.tool)
				interruptRecordFrom(ctx).addFlag(autoRegenFlag(signal.tool))
				if signal.toolClass {
					trail.markSameCauseTool()
				}
				input := strings.Join(changed, "，")
				ReportRequestNote(ctx, autoFallbackNote(signal, sequence, elapsed, input))
				resend = "同账号重新生成（输入=" + input + "）"
			} else if autoRetry {
				// 上游拒绝了带自动工具的请求（5.8 情形一、二）：自动工具已去掉、准入已通过，同账号原样重发一次（不占重新生成次数）
				resend = autoErrorResendNext
			} else if errors.Is(err, errStopSequenceMatched) || delivered || rounds.started() || ctx.Err() != nil {
				// 已交出内容、续写已发过第二轮（第二轮起的失败按续写规则体面结束，不重新生成）时照旧结束
				break
			} else if err != nil && request.PrefillTail && prefillRejectedError(err) {
				// 原生续写在流里被拒（流尾 400）：改回补用户消息重发一次，不占重新生成次数；本账号不能马上重发时交出 *PrefillRetryError，
				// 作为首个事件交给 app 层换号再试
				if denied := prefillFallback(err); denied != "" {
					err = &PrefillRetryError{Err: err, Denied: denied}
					break
				}
				resend = "改回补用户消息重发"
			} else {
				reason, kind := regenerationReason(err, reader.err, finish, regenerationScope{
					antiTruncation: rounds.antiTruncation, output: &output, blocked: rounds.blockRegenerate,
				})
				if reason == "" {
					break
				}
				elapsed := time.Since(attemptStarted)
				reason += " | " + regenerationDetail(err, finish, elapsed)
				// note 写这次的说明：读流中断时在行尾附上这次最后一个带内容的帧的形态（字段有无与字节数，不含内容，见 frame_shape.go）
				shape := trail.breakShape()
				note := func(line string) {
					if shape != "" {
						line += " | " + shape
					}
					ReportRequestNote(ctx, line)
				}
				// 抗截断范围内的工具说明（3.14.1、3.14.2）：被放弃的这次表现出想调工具（工具类结束原因、幽灵调用、没开工具又要求联网时的只有思考
				// 或空回复等）时，这次重新生成在系统指令末尾加说明（输入已经变了，不要求随机后缀）；这次本身已经加了说明、仍是工具类原因就不发
				// 第 2 次（同因重复）。工具类原因按结束原因判断（判定表第 6 行）：有想调工具的迹象，或结束原因为 unexpected_tool_call、
				// malformed_function_call（带了工具时调用声明过的函数却格式坏了，不加说明，但同样算）。流中断原样重发，不重新决定。交出前被上游
				// 内容拦截的重新生成只降低思考，不加说明（docs/anti-truncation.md 3.14.6 的第 0 轮）。普通请求不变
				hint, hintSign := "", ""
				toolClass := false
				if rounds.antiTruncation && err == nil && kind != regenerateStream && kind != regenerateBlocked {
					if source.wrap != nil {
						// 包裹的 full-：只加包裹专用说明，不加“本次没有可用工具”那三段（docs/anti-truncation.md 3.14.1、3.6.5 的 W11）；幽灵调用与
						// final 参数不符没有交给这里，按续写循环记下的本轮摘要判断
						hint, hintSign = wrapRegenerationHint(source, finish, &output, len(output.reasoning) > 0, rounds.wrapLast)
					} else {
						hint, hintSign = toolHintFor(source, finish, &output, len(output.reasoning) > 0, true)
					}
					toolClass = hint != "" || finish != nil && toolFinishReason(finish.FinishReason)
				}
				if toolClass {
					// 中断记录的“同因连续”按工具类计（结束原因不是工具类、但有想调工具的迹象时也算）
					trail.markSameCauseTool()
				}
				if toolClass && toolHint != "" {
					if hintSign == "" {
						hintSign = finish.FinishReason
					}
					note("客户端还没收到内容，已加工具说明重新生成后仍是 " + hintSign + "，同因重复，不再重新生成 | " + reason)
					trail.settle(ctx, "停止（同因重复，已加工具说明）")
					break
				}
				// 流尾为模型过载（协议错误码 14）、app 层挂了过载策略（OVERLOAD_RETRY、OVERLOAD_PAUSE 不全为 0，见 overload.go）：过载收紧中、
				// 刹车中或本请求是试探时不在同账号原样重发（不占重新生成次数），交出这次的错误按 app 层的换号规则处理；没挂策略时与原先相同
				overloadPolicy := OverloadPolicyFromContext(ctx)
				resendOverload := overloadPolicy != nil && ModelOverloadFailure(err)
				if resendOverload && !overloadPolicy.AllowSameAccountResend() {
					note("客户端还没收到内容，流尾为模型过载（协议错误码 14），过载收紧中不在同账号重发，交给换号规则 | " + reason)
					break
				}
				// 三次生成共用首事件前期限（REQUEST_TIMEOUT），首事件超时每次重发重新起算：剩余时间不够再来一次（按本次耗时的 1.2 倍估计）
				// 就按这次的结果结束，免得长思考模型把本可以交出的结果拖成 504、白白多烧一次额度。必须调用时扣住过事件的这次，
				// 首事件超时按到扣住第一个事件的耗时判断（见 toolGuard.firstEventElapsed）
				if short := regenerationTimeShort(ctx, elapsed, firstEventElapsed(elapsed)); short != "" {
					note("客户端还没收到内容，" + short + " | " + reason)
					break
				}
				// 因结束原因重新生成要换一个输入（重新加随机后缀）：原样重发多半还是同一个错误调用。只有思考（抗截断范围内）改为把思考降到
				// 最低，请求已经变了，不要求随机后缀；客户端本来就是最低思考时同样换随机后缀。交出前被上游内容拦截只降低思考：思考已是最低、
				// 或降低思考不改变发往上游的请求时不重新生成，一律不调用换输入函数（拦截之后不换随机后缀，docs/anti-truncation.md 3.14.6）
				varied, variedOK := source, false
				lowered := source.Config
				thinking := false
				switch kind {
				case regenerateThought:
					lowered = lowerContinuationThinking(source.Config)
					thinking = thinkingLowered(source.Config, lowered)
				case regenerateBlocked:
					lowered = lowerContinuationThinking(source.Config)
					thinking = thinkingLoweredOnWire(source.Config, lowered, entry.defaults)
				}
				if kind == regenerateBlocked && !thinking {
					note(blockedNoLowerNote + " | " + reason)
					break
				}
				if err == nil && !thinking {
					// 加工具说明时输入已经变了：有随机后缀照样换一个，没有也重新生成
					if varied, variedOK = regenerationVariant(ctx, source); !variedOK && hint == "" {
						note(regenerationNoVariantNote + " | " + reason)
						break
					}
				}
				sequence, ok := regenerations.take()
				if !ok {
					note(fmt.Sprintf("客户端还没收到内容，重新生成次数已用完（%d 次），按上游结果结束 | %s", regenerationLimit, reason))
					break
				}
				if lease, leased := AccountLeaseFromContext(ctx); leased {
					if denied := lease.ReserveRegeneration(entry.model.ID); denied != "" {
						regenerations.giveBack()
						note("客户端还没收到内容，但" + denied + "，不重新生成 | " + reason)
						break
					}
				}
				if resendOverload {
					// 被放弃的这次过载计入 app 层的过载判定（最后一次由 app 层的换号规则记，不在这里重复）
					var overloadErr *RPCError
					errors.As(err, &overloadErr)
					overloadPolicy.ObserveResend(overloadErr, elapsed)
				}
				var changed []string
				if variedOK {
					source, changed = varied, append(changed, "已换随机后缀")
				}
				if thinking {
					source.Config, changed = lowered, append(changed, "思考降到最低")
				}
				// 因结束原因重新生成时工具说明按这次重新决定（不加时去掉上一次的）；流中断原样重发与交出前被上游内容拦截的重新生成保留（后者只降低
				// 思考：同一请求里之前的重新生成加过的说明照样带着，系统指令不变，docs/anti-truncation.md 3.14.6 的第 0 轮）
				keepHint := kind == regenerateStream || kind == regenerateBlocked
				hintChanged := !keepHint && hint != toolHint
				if !keepHint {
					toolHint = hint
				}
				if hint != "" {
					changed = append(changed, "已加工具说明")
				}
				// 本请求已因上游报错停用自动工具（5.8 情形三，例如流尾 5xx 之后原样重发）：这次重发前去掉自动工具，说明与中断记录的“输入”照实写
				autoStripped := autoPlan != nil && len(source.autoTools) > 0 && autoPlan.state.isDisabled()
				if autoStripped {
					source = withoutAutoTools(source)
					changed = append(changed, "已去掉自动工具")
				}
				input := "原样重发"
				if len(changed) > 0 {
					input = strings.Join(changed, "，")
				}
				if variedOK || thinking || hintChanged || autoStripped {
					rebuild()
				}
				if err == nil && finish != nil && finish.FinishReason == "malformed_response" {
					// 交出前已因 MALFORMED_RESPONSE 重新生成过：交出后再出现视为“再次出现”，不续写（判定表第 7a 行）。记在请求级的
					// 同因护栏上：换号之后的尝试与额度用完改用其他模型同样算（重新生成次数每次 generateForModel 运行各建一份，不能记在那里）
					sameCause.noteMalformedRegeneration()
				}
				if kind == regenerateBlocked {
					// 交出前已被上游内容拦截过一次：之后的核对没问成时不能照核对前的 stop 结束（docs/anti-truncation.md 3.5.3）。同样记在请求级的同因护栏上
					sameCause.noteBlockRegeneration()
				}
				note(fmt.Sprintf("客户端还没收到内容，同账号重新生成 | 第 %d/%d 次 | %s | 输入=%s", sequence, regenerationLimit, reason, input))
				if hint != "" {
					sameCause.markHinted(false)
					ReportRequestInfo(ctx, toolHintInfo(hintSign, hint))
				}
				resend = "同账号重新生成（输入=" + input + "）"
			}
			trail.settle(ctx, resend)
			stopClose()
			_ = response.Body.Close()
			// 只交出最后一次的用量与结束事件；输出与停止序列从头计（停止序列暂存的正文属于丢弃的这次，没有交出过），
			// 工具约束的核对从头计（扣住的事件属于丢弃的这次）；丢弃的这次暂存的读流中断 WARN 不写
			usage, usageModel, finish = nil, "", nil
			breaks.reset()
			output = generatedOutputParts{}
			autoUsed = false
			guard.reset()
			hold.reset()
			reply.reset()
			watch.reset()
			matcher = newStopSequenceMatcher(request.Config.StopSequences)
			matchedStopSequence = ""
			attemptStarted = time.Now()
			// 首事件计时按每次发送重新起算；计时已到时这次尝试正被取消（app 层按首事件超时换号），被放弃的这次已经清空，不再交出
			if !restartFirstEvent(ctx) {
				err = context.Canceled
				break
			}
			if autoPlan != nil && len(source.autoTools) > 0 && autoPlan.state.isDisabled() {
				// 本请求已因上游报错停用自动工具、上面的分支没有去掉时（流尾 5xx 之后的原样重发已在重新生成分支里去掉、写进说明）：发送前去掉自动工具
				source = withoutAutoTools(source)
				rebuild()
			}
			next, nextDecode, sendErr := sendRequest(resendCtx)
			if sendErr != nil && !delivered {
				// 重发在发送阶段就被拒（5.8 情形一、二）：去掉自动工具后在同账号原样重发一次（本账号不准入时 sendErr 换成 *AutoToolRetryError）
				var resend bool
				if resend, sendErr = autoErrorFallback(sendErr); resend {
					if !restartFirstEvent(ctx) {
						err = context.Canceled
						break
					}
					next, nextDecode, sendErr = sendRequest(resendCtx)
				}
			}
			if sendErr != nil {
				// 重新发送失败：交出这次的错误（app 层按首事件错误冷却、换号）
				err = sendErr
				break
			}
			response, decodeStream = next, nextDecode
			response.Body = heldRound.attach(response.Body)
			body.body = response.Body
			stopClose = closeOnCancel(response.Body)
		}
		// 自动打开内置工具：重发循环结束后统一放出观察器还扣着的事件、退还未消费的已提交信号（按构造这时已没有，保留的信号由兜底分支消费；
		// docs/auto-tools.md 5.3 的 release 不变量），都在用量与结束事件之前
		if releaseErr := watch.release(); releaseErr != nil && err == nil {
			err = releaseErr
		}
		if errors.Is(err, errStopSequenceMatched) {
			noteAutoUsed()
			trail.settle(ctx, "结束（命中停止序列）")
			_ = response.Body.Close()
			// full- 扣住的内容（停止序列之前的正文）先放出，再发用量与结束事件
			heldRound.end(ctx, false)
			if err := hold.release(send); err != nil {
				return
			}
			// 非流式交出前扣住（见 reply_hold.go）：按构造每次发送解码结束时已放出或丢弃，这里只兜底（缓冲为空时不做任何事），保证扣住的事件一定在用量与结束事件之前
			if err := reply.release(send); err != nil {
				return
			}
			select {
			case result := <-stopTokenCount:
				if result.err == nil {
					usage = countedCompleteUsage(request, output, result.count)
					if err := send(Event{Kind: EventUsage, Usage: usage}); err != nil {
						return
					}
				}
			case <-ctx.Done():
				return
			}
			// 命中停止序列同样是正常完成：long- 续写前面各轮回答已经完整之后的读流中断照常写 WARN
			breaks.flush(ctx)
			_ = send(Event{Kind: EventFinish, FinishReason: "stop_sequence", StopSequence: matchedStopSequence})
			return
		}
		if build && plan == nil {
			// Build 通道没有续写计划的请求：完成 chunk stop 之后流尾报错、回答已经交出（判定表第 15 行，见 settleBuildStreamBreak）时按正常完成，
			// 流尾错误挂在结束事件上（生成服务写 WARN、照流内错误处理账号状态）
			var completed *CompletedTrailerError
			if errors.As(err, &completed) && finish != nil {
				finish.CompletedTrailer, err = completed, nil
			}
		}
		if closeErr := response.Body.Close(); err == nil {
			err = closeErr
		}
		// handed 为以救援换号交出的续写状态（第 7 步）：full- 扣住时见下面 fullExitResume 的出口；long- 已交出，原错误照常作为流内错误交给生成服务
		// （生成服务不转发它，另开一次续写运行接着写）
		var handed *ResumableError
		if calledFunction || !errors.As(err, &handed) || handed.State == nil {
			handed = nil
		}
		if handed != nil && hold == nil {
			// long-：之前各次 Generate 观察到的输出片段随状态交出（接手的 Generate 命中停止序列时按合并后的输出本地补全用量，与 full- 相同）
			handed.State.observed = output
		}
		if ctx.Err() == nil && matcher != nil {
			if handed != nil {
				// 救援换号：停止序列匹配器暂存的正文（可能是跨在接缝上的停止序列的开头）不当作正文放进扣住缓冲，随续写状态交给接手的 Generate
				// 接着匹配（判定表 3.4 停止序列一行：在合并后的流上匹配，见 ResumeState.stopPending）
				handed.State.stopPending = matcher.flush()
			} else if pending := matcher.flush(); pending != "" {
				if flushErr := emitEvent(Event{Kind: EventText, Text: pending}); err == nil {
					err = flushErr
				}
			}
		}
		// trailing 为上游在已交出的函数调用之后结束生成的错误：客户端已收到完整的函数调用，这一轮按 stop 正常结束，原错误挂在结束事件上
		// （见 trailing.go）；上游用量没有到达时下面按已交出的输出本地估算
		var trailing error
		if calledFunction && trailingAfterCall(ctx, err) {
			trailing, err = err, nil
			if finish == nil {
				finish = &Event{Kind: EventFinish}
			}
		}
		if err != nil && hold != nil && ctx.Err() == nil {
			// full- 扣住时的错误出口（见 full_output.go 的 fullHoldError）：已得到可见正文后的错误按失败方式收尾，其余（含工具约束违约）照旧交出原错误
			exit, exitErr := fullHoldError(err, delivered, failureError)
			var failed *AntiTruncationFailedError
			var resumable *ResumableError
			switch {
			case exit == fullExitResume && errors.As(err, &resumable) && resumable.State != nil:
				// 救援换号（第 7 步）：扣住的内容交给续写状态（不受失败方式影响），原错误作为首个事件交给生成服务的换号循环接着写
				resumable.State.held, resumable.State.observed = hold.take(), output
				heldRound.end(ctx, false)
				_ = send(Event{Kind: EventError, Err: err})
				return
			case exit == fullExitPartial:
				fullHoldFailure(ctx, plan, err, "partial", trail.breakShape())
				heldRound.end(ctx, true)
				trail.settle(ctx, "结束（按 max_tokens 返回已写内容）")
				finish = &Event{Kind: EventFinish, FinishReason: "max_tokens", ProviderReason: ProviderReasonInterrupted, ContinuationErr: err}
				err = nil
			case errors.As(exitErr, &failed) && !errors.As(err, &failed):
				// 按失败方式 error 结束（续写循环之外）：扣住的内容丢掉
				fullHoldFailure(ctx, plan, err, "failed", trail.breakShape())
				heldRound.end(ctx, true)
				trail.settle(ctx, "结束（按配置返回错误）")
				_ = send(Event{Kind: EventError, Err: exitErr})
				return
			}
		}
		// 建不出续写计划的 full- 请求：交出错误或放出扣住的内容之前清除第一轮登记的结束函数
		heldRound.end(ctx, false)
		if err != nil {
			if hold == nil {
				// 以错误结束：边写边发的请求已交出的输出里用上了自动工具时照样记（full- 扣住的内容这时不交出）
				noteAutoUsed()
			}
			trail.settle(ctx, "交出错误")
			if ctx.Err() == nil {
				// 非流式交出前扣住：兜底放出（同上，按构造为空）；以模型过载丢弃的那次已清空，这时错误就是交给 app 层的首个事件
				if err := reply.release(send); err != nil {
					return
				}
				_ = send(Event{Kind: EventError, Err: err})
			}
			return
		}
		noteAutoUsed()
		if delivered && plan == nil {
			// 自动打开内置工具：已交出之后模型仍去调没开的内置工具时只记不动（L4、want_*，docs/auto-tools.md 5.6）。抗截断范围由续写循环每轮末观测
			watch.noteAfterDelivery(finish, output, wrapRoundInfo{}, false)
		}
		trail.settle(ctx, "结束")
		// 请求按正常完成结束（交出的就是最后这次尝试）：写出这次尝试里回答已经完整之后的读流中断（WARN，见 stream_break.go）
		breaks.flush(ctx)
		if calledFunction && finish != nil {
			// 内容策略类结束原因、long- 续写后续轮次失败同样按 stop 结束，原因挂在结束事件上
			finishAfterCall(finish, trailing)
		}
		if usage == nil {
			usage = localCompleteUsage(request, output)
		} else if usage.OutputTokensMissing {
			outputTokens := usage.TotalTokens - usage.InputTokens - usage.ToolTokens - usage.ReasoningTokens
			if outputTokens < 0 {
				outputTokens = localPartsTokens(output.visible)
			}
			usage.OutputTokens = outputTokens
			usage.OutputTokensMissing = false
		}
		// full- 扣住的内容在用量与结束事件之前一次放出
		if err := hold.release(send); err != nil {
			return
		}
		// 非流式交出前扣住：兜底放出（同上，按构造为空）
		if err := reply.release(send); err != nil {
			return
		}
		if err := send(Event{Kind: EventUsage, Usage: usage, ProviderModel: usageModel}); err != nil {
			return
		}
		if finish != nil {
			_ = send(*finish)
		}
	}()
	if build {
		// Build 通道按 functionCallingConfig 原生执行，照旧在事件流上核对，不扣住、不重新生成
		return contract.forward(ctx, events, limited), nil
	}
	return events, nil
}

// playgroundWireRequest 按发送前的步骤整理请求：媒体默认值、图片路由、语音台词分段；返回整理后的请求与发往上游的副本
// （停止序列在本地匹配，不发送）。改回补用户消息与因结束原因换输入后同样经它重建，与第一次发送的步骤相同
func playgroundWireRequest(source GenerateRequest, entry modelEntry) (GenerateRequest, GenerateRequest) {
	request := source
	request.Config = applyModelMediaDefaults(request.Config, entry.model)
	request.ImageRoute = entry.defaults.ImageRoute
	request.Contents = applySpeechTranscript(request.Contents, entry.model, request.Config)
	wire := request
	wire.Config.StopSequences = nil
	return request, wire
}

// sendPlayground 编码并发送 Playground GenerateContent，返回响应与含完成帧校验的流解码。建出了续写计划（plan，Generate 按请求算一次、
// 每次发送复用，见 newContinuationPlan）的 long- 请求按自动续写与抗截断解码：longCtx 为续写的后续轮次发送用的上下文（Generate 的原始上下文，
// 不是重发的上下文），rounds 为本次 Generate 的续写记录（见 continuation.go）
func (c *Client) sendPlayground(
	ctx context.Context, request GenerateRequest, entry modelEntry, longCtx context.Context, rounds *longOutputRounds, plan *longOutputPlan,
) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	// sendStarted 为这次发送的开始时刻（中断记录的耗时从这里算，见 interrupt_record.go）
	sendStarted := time.Now()
	runtime := RequestContext{}
	if c.contextProvider != nil {
		var err error
		runtime, err = c.contextProvider.RequestContext(ctx, request.AccountID)
		if err != nil {
			return nil, nil, fmt.Errorf("读取 AI Studio 请求上下文: %w", err)
		}
	}
	// 模型名带 long- 前缀的请求按自动续写与抗截断生成（见 continuation.go）；建不出计划时 plan 为 nil，与普通请求完全相同
	if plan != nil {
		request = plan.firstRequest(request)
	}
	// 抗截断关闭的 long- 请求按抗截断之前的规则续写（见 legacy_long.go）：每次发送按这次的线格式请求生成计划，不续写时报告一次原因、除最大输出外与
	// 普通请求完全相同（见 legacySingleRequest）。不带前缀的请求在模型有官网续写能力、客户端给出的最大输出超过 32768 时复用同一个计划的官网分支（与官网 Output length 超过 32768 时
	// 相同），建不出计划时不报告原因、照普通请求发送
	var legacy *legacyLongPlan
	if plan == nil && (legacyLongRequest(request) || plainOfficialRequest(request, entry.defaults)) {
		var skip string
		if legacy, skip = newLegacyLongPlan(request, entry.defaults, entry.model.ID); legacy != nil {
			request = legacy.firstRequest(request)
		} else if legacyLongRequest(request) {
			reportContinuation(ctx, ContinuationProgress{Stage: ContinuationSkipped, Stop: skip})
			request = legacySingleRequest(request, entry.defaults)
		}
	}
	if plan != nil && request.Resume != nil {
		// 救援换号接着写（第 7 步，见 resume.go）：第 0 轮就是续写轮，由续写循环像第二轮起那样预占（新租约取得时的预占不重复）、等号池准入并发送，
		// 这里不发送；交给 Generate 的是一个空的响应体（续写循环发出第 0 轮时先关闭它）
		placeholder := newOnceCloseBody(io.NopCloser(strings.NewReader("")))
		functions := request.Tools.Functions
		return &RPCResponse{Body: placeholder}, func(source io.Reader, emit func(Event) error) error {
			wire := &playgroundRoundWire{client: c, defaults: entry.defaults, runtime: runtime}
			return c.decodeRounds(longCtx, plan, request, wire, source, placeholder, restoreFunctionNames(functions, emit), rounds, sendStarted)
		}, nil
	}
	body, err := EncodeGenerateContentRequest(request, entry.defaults, runtime)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	response, err := c.doProtected(ctx, request, body)
	if err != nil {
		return nil, nil, err
	}
	// 超过 63 字节的函数名按截短名发送（见 wireFunctionName）：上游返回的调用先换回原名再交给 Generate（续写各轮同样）
	functions := request.Tools.Functions
	if plan != nil {
		// 第一轮的响应体由 decodeRounds 在发送第二轮之前关闭，Generate 结束（或取消）时还会再关：换成只关一次的包装，几处关的是同一个
		// （WAA_BACKEND=go 的 HTTP/2 响应体重复关闭会对已结束的流多发一个 RST_STREAM，见 onceCloseBody）
		response.Body = newOnceCloseBody(response.Body)
		first := response.Body
		return response, func(source io.Reader, emit func(Event) error) error {
			wire := &playgroundRoundWire{client: c, defaults: entry.defaults, runtime: runtime}
			return c.decodeRounds(longCtx, plan, request, wire, source, first, restoreFunctionNames(functions, emit), rounds, sendStarted)
		}, nil
	}
	if legacy != nil {
		// 抗截断关闭的 long- 请求与按官网分段的普通请求：第一轮的响应体同样换成只关一次的包装（decodeLegacyLongRounds 在发送第二轮之前关闭）
		response.Body = newOnceCloseBody(response.Body)
		first := response.Body
		return response, func(source io.Reader, emit func(Event) error) error {
			return c.decodeLegacyLongRounds(
				longCtx, legacy, request, entry.defaults, runtime, source, first, restoreFunctionNames(functions, emit), rounds, sendStarted,
			)
		}, nil
	}
	decoder := NewFrameDecoder()
	decoder.tolerance = decodeToleranceFrom(ctx)
	return response, func(source io.Reader, emit func(Event) error) error {
		// 中断记录：这次发送的解码结束时记一段（见 interrupt_record.go）
		trail := generationTrailFrom(ctx)
		tap := trail.begin(request, sendStarted, 0)
		err := func() error {
			emit := tap.wrap(restoreFunctionNames(functions, emit))
			if err := DecodeGenerateStream(source, decoder, emit); err != nil {
				return err
			}
			if err := decoder.End(); err != nil {
				return err
			}
			// 回答已经完整之后读流中断、按正常完成处理的：记下一行 WARN，Generate 在请求按正常完成结束时写出（本服务自己结束了请求时
			// 交回原错误，见 stream_break.go）
			return settleStreamBreak(ctx, decoder.streamBreak, 0)
		}()
		// 自动打开内置工具（附录 A28）：只出现过读不出的结束原因、之后流尾报错时记下，5.8 的退路不走（流尾报错时待定的结束事件不放出，off 照旧）
		rounds.noteUnreadableTail(err, decoder)
		trail.end(ctx, tap, decoder, err, "")
		return err
	}, nil
}

// DecodeGenerateStream 按网络到达顺序解码 GenerateContent repeated 帧。流正常结束（流尾不是错误）时，只出现过读不出的结束原因的流在最后
// 按 unspecified 结束（见 FrameDecoder.flushPendingFinish）。回答已经完整之后才读流中断（完成帧已经收到，之后根数组已经闭合、或在两个值之间
// 读流出错或提前结束，见 stream_break.go）时同样按正常结束返回 nil，原错误记在 decoder.streamBreak，由调用方经 settleStreamBreak 写 WARN
func DecodeGenerateStream(source io.Reader, decoder *FrameDecoder, emit func(Event) error) error {
	place, err := decodeGenerateItems(source, func(raw json.RawMessage) error {
		finished := decoder.finished
		events, err := decoder.Decode(raw)
		if err != nil {
			return err
		}
		if finished && len(events) > 0 {
			decoder.outputAfterFinish = true
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		switch {
		case place == breakTrailer && decoder.completedTrailer():
			// 抗截断范围内：完成帧 stop 之后流尾报错，回答已经完整，按正常完成（判定表第 15 行，见 completed_trailer.go）
			decoder.trailerAfterStop = &CompletedTrailerError{Err: err}
			return nil
		case place == breakTrailer:
			return err
		case place == breakAfterRoot && (decoder.finished || decoder.pendingFinish):
			// 根数组已经闭合，流尾也已经读完、不是错误：与正常结束相同（只出现过读不出的结束原因的，与干净结束一样按 unspecified 结束）。
			// 没有完成帧时照旧交出原错误（协议位置 $: <原错误>，错误链上是原错误），不换成“流结束前没有完成帧”
			decoder.streamBreak = newStreamBreak(gcMethod, "根数组结束之后", err)
		case place == breakBetween && decoder.finished && !decoder.outputAfterFinish:
			decoder.streamBreak = newStreamBreak(gcMethod, "完成帧之后", err)
		default:
			return err
		}
	}
	for _, event := range decoder.flushPendingFinish() {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

// applyOutputFloor 客户端设置的最大输出低于下限时提高到下限，且不超过模型上限。
// Gemini 的思考也算在最大输出里：客户端设得太小（如 50、10）时，思考就把额度用完，正文被截断甚至为空。
// 客户端没有设置时沿用模型默认值（即模型上限），不做改动
func applyOutputFloor(config GenerationConfig, floor int64, modelLimit int64) GenerationConfig {
	if floor <= 0 || config.MaxOutputTokens == nil {
		return config
	}
	target := floor
	if modelLimit > 0 && target > modelLimit {
		target = modelLimit
	}
	if *config.MaxOutputTokens >= target {
		return config
	}
	value := target
	config.MaxOutputTokens = &value
	return config
}

// hiddenThought 把不返回正文的思考事件换成只带签名的事件，多轮工具调用需要的签名不丢失
func hiddenThought(event Event) Event {
	return Event{
		Kind: EventThoughtSignature, ThoughtSignature: event.ThoughtSignature,
		Usage: event.Usage, ProviderModel: event.ProviderModel,
	}
}

// truncateMaxCounts 为一次截断最多调用 CountTokens 的次数；用完后按当前内容发送，由上游判定是否超限
const truncateMaxCounts = 6

// truncateRequest 在输入超过模型上下文窗口时按权威计数删除最早的完整对话轮次（Responses truncation=auto）。
// 本地估算不到上限一半时不计数，避免每个请求都多一次 CountTokens；超出时按超出比例一次删除若干轮
func (c *Client) truncateRequest(ctx context.Context, request GenerateRequest, limit int64) (GenerateRequest, error) {
	if EstimatedInputTokens(request)*2 < limit {
		return request, nil
	}
	for attempt := 0; attempt < truncateMaxCounts; attempt++ {
		count, err := c.CountTokensForAccount(ctx, request.AccountID, TokenCountRequest{
			Model: request.Model, System: request.System, Contents: request.Contents, Tools: request.Tools,
		})
		if err != nil {
			return request, err
		}
		if count.InputTokens <= limit {
			return request, nil
		}
		estimate := EstimatedInputTokens(request)
		excess := max(estimate*(count.InputTokens-limit)/count.InputTokens, 1)
		// 本地估算会低估媒体等内容：删到只剩最新一轮时交给下一次权威计数判断，本轮没删掉任何内容才报错
		var removed int64
		dropped := false
		for removed < excess {
			start := nextConversationTurn(request.Contents)
			if start < 0 {
				if !dropped {
					return request, fmt.Errorf("%w: 最新一轮对话已超过模型上下文窗口 %d", ErrInvalidArgument, limit)
				}
				break
			}
			removed += localContentsTokens(request.Contents[:start])
			request.Contents = request.Contents[start:]
			dropped = true
		}
	}
	return request, nil
}

// nextConversationTurn 返回下一轮用户消息的位置（跳过工具结果，保持工具调用与结果的配对）；没有时返回 -1
func nextConversationTurn(contents []Content) int {
	for index := 1; index < len(contents); index++ {
		if contents[index].Role == RoleUser && !slices.ContainsFunc(contents[index].Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			return index
		}
	}
	return -1
}

// recoverDecodePanic 恢复解码上游事件流时的 panic：关闭上游响应体（正常路径在解码后显式关闭，panic 时跳过了那一步，而 ctx 取消时
// 关闭响应体的 AfterFunc 已先于这里被 defer 停掉），以错误事件结束这次尝试（带栈写进运行日志），不让进程退出。必须直接作为 defer 调用
func recoverDecodePanic(ctx context.Context, events chan<- Event, body io.Closer) {
	value := recover()
	if value == nil {
		return
	}
	if body != nil {
		_ = body.Close()
	}
	err := decodePanicError("解码 AI Studio 事件流", value)
	select {
	case events <- Event{Kind: EventError, Err: err}:
	case <-ctx.Done():
	}
}

// decodePanicError 把解码或转发事件的 goroutine 里恢复的 panic 写进运行日志（带栈）并转成错误。必须在 recover 所在的 defer 里调用
func decodePanicError(where string, value any) error {
	slog.Error(where+"时 panic，已恢复", "panic", fmt.Sprint(value), "stack", string(debug.Stack()))
	return fmt.Errorf("%s时发生 panic（已恢复）: %v", where, value)
}

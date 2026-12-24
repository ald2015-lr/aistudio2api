package api

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 模型名后缀（可以组合，顺序不限，例如 gemini-3.1-pro-preview-128-nothinking-online、gemini-4-argon-low-nothinking）：
//
//	不带后缀     思考强度设为 high，不是 Extra High（客户端显式传了思考参数时以客户端为准）
//	-128        最低思考：支持思考等级的模型用最低等级，只支持预算的模型用 128 token（与 -minimal 相同）
//	-minimal、-low、-medium、-high、-xhigh
//	            按名称指定思考等级，优先于客户端传入的思考参数；模型不支持该等级时取最接近的等级，
//	            只支持预算的模型换算为 128、1024、8192 token 与最大预算（-high、-xhigh 都是最大预算）。
//	            -xhigh 为官网的 Extra High（超高思考），模型目录没有列出 Extra High 时按 HIGH 发送；
//	            模型列表只给目录列出 Extra High（等级列表含或默认等级就是 Extra High）的模型列出 -xhigh 别名
//	-nothinking 模型照常思考，但不返回思维链
//	-online     开启 Google 搜索
//
// 目录里本身就以等级结尾的模型 ID（例如 xxx-low）不再强制 high，按 ID 里的等级设置。
// 能输出视频的 Omni 模型另有视频后缀（-16x9、-720p、-8s、-i2v 等，见 omni_video.go），可与思考等级、-nothinking 组合，
// 例如 gemini-omni-1.1-flash-9x16-720p-8s-low；Omni 不带等级后缀时沿用模型默认等级，不强制 high。
// Nano Banana 3 一代图片模型（NB3 范围，见 aistudio.ImageV3Model）另有图片后缀（见 stripImageSuffix）：分辨率 -512、-1k、-2k、-4k、-8k，
// 宽高比 -1x1、-16x9、-9x16、-21x9、-1x8 等（: 写成 x；只有模型目录给这个模型列出的才生效，没有列出的如 -9x21 忽略并记一行说明，见
// aistudio.ImageV3AspectRatio），可与思考等级、-nothinking、-online、-128 组合，
// 例如 gemini-nano-banana-3-16x9-2k-high。-4k、-16x9、-9x16 与 Omni 视频后缀同名：解析时按模型类型分开认，Omni 只认视频后缀、NB3 只认图片后缀，
// 旧图片模型两种都不认（名称原样转发）。图片后缀只在 Gemini 原生与 OpenAI Chat 入口、名称真的带了后缀时改写请求（generateEntry.imageAlias，
// 见 applyImageV3Alias）：不带等级后缀时不强制 high，不设 long-、full- 标记；Anthropic、Responses、Interactions 的生成请求带这类名称时
// 与原先一样原名转发。计数、思考签名作用域与单个模型查询共用同一套解析（见 resolveRequestModel），会把这类名称解析为 NB3；
// 带 Anthropic-Version 的单个模型查询与 Messages 一致，不认 NB3 的后缀（见 lookupPublicModelIn 的 imageV3）。
// RequestModelBases 不剥图片后缀（与不剥 Omni 视频后缀同理：不看目录分不出来）；模型列表不展开图片后缀组合。
//
// 模型名前缀 long-（不分大小写）表示自动续写与流式抗截断（见 aistudio/continuation.go）：与上面的全部后缀照常组合，例如 long-gemini-4-argon、
// long-gemini-4-argon-low、long-gemini-3.8-flash-nothinking。前缀 full-（不分大小写）表示非流抗截断：生成服务扣住整篇回复，写完（或确实救不回）
// 才一次性交出（见 aistudio/full_output.go），同样与全部后缀组合。两个前缀可以叠加（long-full-x 与 full-long-x 都接受）：交付按 full-，
// 总时长与账号排空按 long-；叠加写法不列进模型列表。整个名称本身能解析（目录 ID 以 long-、full- 开头）时按目录 ID，不当作前缀；解析不到时
// 去掉开头的一个前缀再试，剩下的名称能解析就停，还不行再去掉另一种前缀（每种前缀最多去一次，见 resolveRequestPrefixes）。
// 去掉前缀后的名称按不带前缀的请求原样处理，只对能经 Playground 调用的文本对话模型生效，其他模型（图片、语音、Omni 等）按普通请求处理并记一行说明
const (
	suffixMinThinking = "-128"
	suffixHideThought = "-nothinking"
	suffixOnline      = "-online"
	minThinkingBudget = 128
	// longOutputPrefix 为自动续写（流式抗截断）的模型名前缀
	longOutputPrefix = "long-"
	// fullOutputPrefix 为非流抗截断（一次性完整输出）的模型名前缀
	fullOutputPrefix = "full-"
)

// oneMillionContextSuffix 为 Claude Code 1M 上下文模式加在模型名末尾的标记（如 gemini-4-argon[1m]、gemini-4-argon-xhigh[1m]）。
// AI Studio 没有对应的模型或开关，按去掉它的模型处理（与上游 Mag1cFall/AIStudio2API 529043e 相同）；原先整个名称当作模型名，返回模型不存在
const oneMillionContextSuffix = "[1m]"

// trimOneMillionContext 去掉模型名末尾的 [1m]（不分大小写，先去掉首尾空白；之前的空白一并去掉），没有时原样返回。
// 在其他后缀与 long- 前缀之前处理：之后的后缀解析、改用其他模型、权益规则、号池选号与请求日志、用量账本都按去掉后的名称
func trimOneMillionContext(name string) string {
	trimmed := strings.TrimSpace(name)
	if len(trimmed) > len(oneMillionContextSuffix) && strings.EqualFold(trimmed[len(trimmed)-len(oneMillionContextSuffix):], oneMillionContextSuffix) {
		return strings.TrimSpace(trimmed[:len(trimmed)-len(oneMillionContextSuffix)])
	}
	return name
}

// prefixedName 为模型名按前缀规则去掉前缀后的一个候选：name 为去掉后的名称，long、full 为已去掉的前缀
type prefixedName struct {
	name       string
	long, full bool
}

// cutRequestPrefix 去掉名称开头的一个 long- 或 full-（不分大小写，先去掉首尾空白与 models/），返回去掉后的名称与去掉的是哪一种；
// 只有前缀时不算
func cutRequestPrefix(name string) (string, bool, bool) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "models/")
	for _, prefix := range []string{longOutputPrefix, fullOutputPrefix} {
		if len(name) > len(prefix) && strings.EqualFold(name[:len(prefix)], prefix) {
			return name[len(prefix):], prefix == longOutputPrefix, prefix == fullOutputPrefix
		}
	}
	return name, false, false
}

// cutRequestPrefixes 返回名称按前缀规则依次去掉前缀后的候选（不含原名，按尝试的先后）：先去掉开头的一个 long- 或 full-，再去掉剩下名称
// 开头的另一种前缀。每种前缀最多去一次：long-long-x、full-full-x 只去一次（剩下的 long-x、full-x 按目录 ID 解析），只有前缀时不算
func cutRequestPrefixes(name string) []prefixedName {
	var candidates []prefixedName
	current := prefixedName{name: name}
	for range 2 {
		rest, long, full := cutRequestPrefix(current.name)
		if !long && !full || long && current.long || full && current.full {
			break
		}
		current = prefixedName{name: rest, long: current.long || long, full: current.full || full}
		candidates = append(candidates, current)
	}
	return candidates
}

// resolveRequestPrefixes 与 resolveRequestModel 相同，另识别 long-、full- 前缀：整个名称能解析时按原样（目录 ID 以前缀开头时按目录 ID，
// 两个标记都为假）；不能解析时按 cutRequestPrefixes 的先后去掉前缀再试，第一个能解析的候选为结果（例如目录里有 long-context-model 时
// full-long-context-model 解析为 long-context-model、只带 full），rest 为去掉前缀后的名称，long、full 为去掉的前缀。都不能解析时 ok 为假
func resolveRequestPrefixes(models []aistudio.Model, name string) (model aistudio.Model, alias modelAlias, rest string, long, full, ok bool) {
	if model, alias, ok = resolveRequestModel(models, name); ok {
		return model, alias, name, false, false, true
	}
	for _, candidate := range cutRequestPrefixes(name) {
		var candidateAlias modelAlias
		if model, candidateAlias, ok = resolveRequestModel(models, candidate.name); ok {
			return model, candidateAlias, candidate.name, candidate.long, candidate.full, true
		}
	}
	return aistudio.Model{}, alias, name, false, false, false
}

// resolveLongRequestModel 与 resolveRequestPrefixes 相同，只返回 long 标记（只要知道名称能否解析、解析为哪个模型的调用方用它；
// full- 前缀同样识别）
func resolveLongRequestModel(models []aistudio.Model, name string) (model aistudio.Model, alias modelAlias, rest string, long bool, ok bool) {
	model, alias, rest, long, _, ok = resolveRequestPrefixes(models, name)
	return model, alias, rest, long, ok
}

// RequestModelBases 返回请求模型名按 resolveRequestPrefixes 的后缀规则可能对应的目录 ID：去掉首尾空白与 models/ 的原名在前，
// 其后依次为逐个剥离思考等级、-nothinking、-online、-128 后缀的名称，带 long-、full- 前缀时再按 cutRequestPrefixes 的先后对去掉前缀的名称
// 做同样的剥离；去重、保持顺序。不剥 Omni 视频后缀与 NB3 图片后缀（那两套写法只对能输出视频的 Omni 模型、NB3 范围的图片模型生效，不看目录
// 分不出来；多剥会改变缺模型时读目录的频率）：NB3 只在别的号池时，带图片后缀的名称得到普通的模型不存在、没有“在其他号池”的提示。
// 供请求号池的目录里没有这个名称时，在其他号池里按同一套写法找模型（见 app 的 otherPoolHint），只在错误路径上调用
func RequestModelBases(name string) []string {
	name = trimOneMillionContext(strings.TrimPrefix(strings.TrimSpace(name), "models/"))
	var bases []string
	collect := func(name string) {
		alias := modelAlias{base: name}
		for {
			if alias.base != "" && !slices.Contains(bases, alias.base) {
				bases = append(bases, alias.base)
			}
			if !stripModelSuffix(&alias, suffixText) || alias.base == "" {
				return
			}
		}
	}
	collect(name)
	for _, candidate := range cutRequestPrefixes(name) {
		collect(candidate.name)
	}
	return bases
}

// longOutputModel 判断 long-、full- 前缀对模型生效（自动续写与抗截断）：文本对话模型且能经 Playground 调用（续写只在 Playground GenerateContent 进行）
func longOutputModel(model aistudio.Model) bool {
	return isTextChatModel(model) && (len(model.Channels) == 0 || slices.Contains(model.Channels, string(aistudio.ChannelPlayground)))
}

// requestPrefixLabel 返回写进说明的前缀写法：long-、full-，两个都带时为“long- 与 full-”
func requestPrefixLabel(long, full bool) string {
	switch {
	case long && full:
		return longOutputPrefix + " 与 " + fullOutputPrefix
	case full:
		return fullOutputPrefix
	}
	return longOutputPrefix
}

// prefixNotApplicableNote 为模型名带 long-、full- 前缀而模型不是能经 Playground 调用的文本对话模型时的说明（两种前缀措辞相同）
func prefixNotApplicableNote(long, full bool, model string) string {
	return fmt.Sprintf("模型名带 %s 前缀，但 %s 不是能经 Playground 调用的文本对话模型，不自动续写，按普通请求处理", requestPrefixLabel(long, full), model)
}

// interactionFullStreamNote 为 Interactions 入口的 full- 流式请求退回边写边发时的说明（docs/anti-truncation.md 1.2 第 4 条）
const interactionFullStreamNote = "模型名带 full- 前缀，但 Interactions 入口的流式请求改为边写边发（按 long- 抗截断）：" +
	"这种格式等待期间的保活信号会被中转丢掉，整篇扣住容易被前面的代理按读超时断开"

// streamFullOutputAsLong 让 Interactions 入口的 full- 流式请求退回边写边发（docs/anti-truncation.md 1.2 第 4 条）：不扣住整篇回复，
// 按 long- 抗截断，写一行说明。名称带 full- 时一律记下 Alias.FullStreamed（源模型对 full- 不适用、标记已清掉时也记）：额度用完改用其他模型时
// 同样按 long-，不在目标模型上变回扣住整篇。非流式与其他四种入口照常一次性交付
func streamFullOutputAsLong(request *aistudio.GenerateRequest) {
	if request.Alias != nil && request.Alias.Full {
		alias := *request.Alias
		alias.FullStreamed = true
		request.Alias = &alias
	}
	if !request.FullOutput {
		return
	}
	request.FullOutput, request.LongOutput = false, true
	request.InfoNotes = append(request.InfoNotes, interactionFullStreamNote)
}

// thinkingLevelSuffixes 为按名称指定思考等级的后缀与对应的等级（reasoning_effort 写法）。按顺序匹配名称末尾：
// -xhigh 排在 -high 前（-xhigh 本身不以 -high 结尾，排在前面是为了以后加 -extra-high 这类以 -high 结尾的写法时不被 -high 先剥掉）
var thinkingLevelSuffixes = []struct {
	suffix string
	level  string
}{
	{"-minimal", "minimal"},
	{"-low", "low"},
	{"-medium", "medium"},
	{"-xhigh", "xhigh"},
	{"-high", "high"},
}

// modelAlias 表示从模型名解析出的后缀；level 为名称指定的思考等级（minimal、low、medium、high、xhigh），空串表示没有指定；
// video 为 Omni 视频后缀指定的视频设置，没有视频后缀时为零值；image 为 NB3 图片后缀指定的宽高比与分辨率（只用 AspectRatio、ImageSize），
// 没有图片后缀时为零值；suffixed 为解析时剥离过至少一个后缀（目录 ID 本身以等级结尾、按 ID 记下的等级不算）
type modelAlias struct {
	base        string
	level       string
	hideThought bool
	online      bool
	video       aistudio.VideoConfig
	image       aistudio.ImageConfig
	suffixed    bool
}

// imageSuffixed 判断名称带了 NB3 图片后缀（只有按图片后缀解析时才有）
func (alias modelAlias) imageSuffixed() bool {
	return alias.image != (aistudio.ImageConfig{})
}

// hasOptions 判断名称真的带了后缀（图片分辨率或宽高比、思考等级、-nothinking、-online、-128 中的至少一项）：不带后缀的名称（含只带 long-、
// full- 前缀）不进 NB3 的图片后缀分支，请求与原先逐字节相同（见 applyModelAlias）
func (alias modelAlias) hasOptions() bool {
	return alias.suffixed
}

// suffixKind 为剥离模型名后缀时认的后缀种类：文本后缀（思考等级、-nothinking、-online、-128）总是认，suffixVideo 另认 Omni 视频后缀
// （见 stripVideoSuffix），suffixImage 另认 NB3 图片后缀（见 stripImageSuffix）
type suffixKind int

const (
	suffixText suffixKind = iota
	suffixVideo
	suffixImage
)

// trailingThinkingLevel 返回名称末尾的思考等级后缀（-minimal、-low、-medium、-high、-xhigh）对应的等级，没有时返回空串
func trailingThinkingLevel(name string) (string, string) {
	lower := strings.ToLower(name)
	for _, entry := range thinkingLevelSuffixes {
		if strings.HasSuffix(lower, entry.suffix) {
			return entry.suffix, entry.level
		}
	}
	return "", ""
}

// aliasVariant 表示模型列表中展示的一个后缀组合
type aliasVariant struct {
	suffix string
	label  string
}

// stripModelSuffix 从 alias.base 末尾剥离一个已知后缀并记到 alias 上，没有可剥离的后缀时返回 false。
// 思考等级后缀出现多个时以最靠后的为准（先剥离的先记）；kind 为 suffixVideo 时也剥离 Omni 视频后缀，为 suffixImage 时也剥离 NB3 图片后缀
func stripModelSuffix(alias *modelAlias, kind suffixKind) bool {
	switch {
	case kind == suffixVideo && stripVideoSuffix(alias):
		return true
	case kind == suffixImage && stripImageSuffix(alias):
		return true
	}
	lower := strings.ToLower(alias.base)
	setLevel := func(level string) {
		if alias.level == "" {
			alias.level = level
		}
	}
	if suffix, level := trailingThinkingLevel(alias.base); suffix != "" {
		setLevel(level)
		alias.base = alias.base[:len(alias.base)-len(suffix)]
		return true
	}
	switch {
	case strings.HasSuffix(lower, suffixHideThought):
		alias.hideThought = true
		alias.base = alias.base[:len(alias.base)-len(suffixHideThought)]
	case strings.HasSuffix(lower, suffixOnline):
		alias.online = true
		alias.base = alias.base[:len(alias.base)-len(suffixOnline)]
	case strings.HasSuffix(lower, suffixMinThinking):
		setLevel("minimal")
		alias.base = alias.base[:len(alias.base)-len(suffixMinThinking)]
	default:
		return false
	}
	return true
}

// imageSizeSuffixes 为 NB3 图片模型名的分辨率后缀（不分大小写）与对应的分辨率
var imageSizeSuffixes = map[string]string{"512": "512", "1k": "1K", "2k": "2K", "4k": "4K", "8k": "8K"}

// stripImageSuffix 从 alias.base 末尾剥离一个 NB3 图片后缀（分辨率 -512、-1k、-2k、-4k、-8k，宽高比为模型目录宽高比表的全部取值把 : 写成 x，
// 如 -1x1、-16x9、-9x16、-21x9、-1x8，不分大小写）并记到 alias.image；同一项出现多次时以最靠后的为准（先剥离的先记，与 stripVideoSuffix 相同）。
// 没有可剥离的后缀时返回 false。这时还不知道是哪个模型，这个模型的目录没有列出的宽高比也剥离，到 applyImageV3Alias 才忽略
func stripImageSuffix(alias *modelAlias) bool {
	index := strings.LastIndex(alias.base, "-")
	if index <= 0 {
		return false
	}
	token := strings.ToLower(alias.base[index+1:])
	image := &alias.image
	if size := imageSizeSuffixes[token]; size != "" {
		if image.ImageSize == "" {
			image.ImageSize = size
		}
	} else if ratio := imageAspectSuffix(token); ratio != "" {
		if image.AspectRatio == "" {
			image.AspectRatio = ratio
		}
	} else {
		return false
	}
	alias.base = alias.base[:index]
	return true
}

// imageAspectSuffix 把 16x9 形式的宽高比后缀（已转小写）换成 16:9；不是模型目录宽高比表里的取值时返回空串
func imageAspectSuffix(token string) string {
	width, height, ok := strings.Cut(token, "x")
	if !ok || width == "" || height == "" {
		return ""
	}
	if ratio := width + ":" + height; aistudio.CatalogAspectRatio(ratio) {
		return ratio
	}
	return ""
}

// parseModelAlias 从名称末尾依次剥离全部已知后缀
func parseModelAlias(name string) modelAlias {
	alias := modelAlias{base: strings.TrimSpace(name)}
	for stripModelSuffix(&alias, suffixText) {
	}
	return alias
}

// resolveModelAlias 返回请求名称对应的目录模型：名称本身就是目录模型时不解析后缀；否则从末尾一个一个剥离后缀，
// 剥到第一个目录里有的名称为止（目录 ID 本身以 -low、-online 之类结尾时不会被多剥一层）。
// 目录 ID 以思考等级结尾（例如 xxx-low）且后缀没有另外指定等级时按 ID 里的等级设置，不强制 high
func resolveModelAlias(models []aistudio.Model, name string) (aistudio.Model, modelAlias, bool) {
	return resolveModelAliasWith(models, name, suffixText)
}

// resolveRequestModel 解析请求里的模型名：先按原有后缀解析（与原先完全相同）；解析不到时再连同 Omni 视频后缀解析，
// 结果只接受能输出视频的 Omni 模型，其他模型名带 -720p、-8s 之类的字样时与原先一样保持原名（由上游返回原有错误）；还解析不到时再连同
// NB3 图片后缀解析，结果只接受 NB3 范围的图片模型（aistudio.ImageV3Model），旧图片模型等带 -4k、-16x9 之类的字样时同样保持原名。
// 同一个名称不会两边都认：Omni 带 -4k 在视频一步就接受，NB3 带 -4k 视频一步不接受、到图片一步才接受。按图片后缀解析出的 alias.image 不为零值
// （imageSuffixed），只有 Gemini 原生与 OpenAI Chat 入口据此改写请求（见 applyModelAlias）
func resolveRequestModel(models []aistudio.Model, name string) (aistudio.Model, modelAlias, bool) {
	if model, alias, ok := resolveModelAlias(models, name); ok {
		return model, alias, true
	}
	model, alias, ok := resolveModelAliasWith(models, name, suffixVideo)
	if ok && aistudio.OmniVideoModel(model) {
		return model, alias, true
	}
	if model, imageAlias, ok := resolveModelAliasWith(models, name, suffixImage); ok && aistudio.ImageV3Model(model) {
		return model, imageAlias, true
	}
	return aistudio.Model{}, alias, false
}

// resolveModelAliasWith 与 resolveModelAlias 相同，kind 为 suffixVideo 时剥离后缀也包括 Omni 视频后缀，并且没有同名的目录 ID 时
// 也按能输出视频的 Omni 模型的目录别名（capability_options.aliases，如 veo-3.1-fast-generate-preview）查找，alias.base 为该别名；
// kind 为 suffixImage 时剥离后缀也包括 NB3 图片后缀（只按目录 ID 查找）
func resolveModelAliasWith(models []aistudio.Model, name string, kind suffixKind) (aistudio.Model, modelAlias, bool) {
	byID := func(id string) (aistudio.Model, bool) {
		for _, model := range models {
			if model.ID == id {
				return model, true
			}
		}
		if kind == suffixVideo {
			for _, model := range models {
				if aistudio.OmniVideoModel(model) && slices.Contains(model.CapabilityOptions["aliases"], id) {
					return model, true
				}
			}
		}
		return aistudio.Model{}, false
	}
	// 客户端配置里复制粘贴的模型名常带首尾空白：先去掉再解析，改写后的 request.Model 也是干净的目录 ID。
	// 去掉 models/ 前缀后再解析：Gemini 与 Interactions 入口已经去掉，OpenAI、Anthropic、Responses 原先带着前缀解析不到，
	// 后缀不生效、响应里的模型名也与其他协议不一致
	// 末尾的 [1m] 先去掉（见 trimOneMillionContext）
	name = trimOneMillionContext(strings.TrimPrefix(strings.TrimSpace(name), "models/"))
	alias := modelAlias{base: name}
	for {
		if model, ok := byID(alias.base); ok {
			if alias.level == "" {
				_, alias.level = trailingThinkingLevel(alias.base)
			}
			return model, alias, true
		}
		if !stripModelSuffix(&alias, kind) || alias.base == "" {
			return aistudio.Model{}, alias, false
		}
		alias.suffixed = true
	}
}

// isTextChatModel 判断模型是否为文本对话模型；图片、语音、音乐、视频、实时与经 Interaction 生成（目录 field 79，interactions_api，
// 如 Omni）的模型不适用后缀。能力码 59 是思考摘要（thinking_summaries），会思考的文本模型也会带，不据此排除
func isTextChatModel(model aistudio.Model) bool {
	capabilities := model.Capabilities
	if !capabilities["chat_model"] || capabilities["interactions_api"] {
		return false
	}
	for _, route := range []string{
		"image_route", "speech_route", "music_route", "video_route", "live_route",
	} {
		if capabilities[route] {
			return false
		}
	}
	return true
}

func thinkingControllable(model aistudio.Model) bool {
	return thinkingLevelControllable(model) || model.Capabilities["thinking_budget"]
}

// thinkingLevelControllable 判断模型能按思考等级调节：Playground 目录标明支持思考等级，或是只在 Build 通道可用的 Gemini 3 及以后的
// 思考模型（Build 目录只有“会思考”一个字段，没有思考等级与预算；Build 编码按思考等级发送，见 aistudio.buildModelDefaults）。
// 只在 Build 可用的 2.5 等旧模型只接受思考预算，不按等级处理，免得发出它们不认识的 thinkingLevel
func thinkingLevelControllable(model aistudio.Model) bool {
	return model.Capabilities["thinking_level"] || buildOnlyLevelModel(model)
}

// buildOnlyLevelModel 判断模型只在 Build 通道可用、会思考且为 Gemini 3 及以后（这些模型都支持 thinkingLevel 的 LOW 与 HIGH）
func buildOnlyLevelModel(model aistudio.Model) bool {
	if model.Capabilities["thinking_level"] || model.Capabilities["thinking_budget"] || !model.Capabilities["thinking"] {
		return false
	}
	if !buildOnlyModel(model) {
		return false
	}
	// Build 目录没有图片、语音、实时等路由字段，按 ID 排除这类模型，不给它们发思考等级
	lower := strings.ToLower(model.ID)
	for _, marker := range []string{"image", "tts", "audio", "live", "embedding", "veo", "lyria"} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return geminiMajorVersion(model.ID) >= 3
}

// buildOnlyModel 判断模型只在 Build 通道可用（目录里没有写通道的不算）
func buildOnlyModel(model aistudio.Model) bool {
	return len(model.Channels) > 0 && !slices.Contains(model.Channels, string(aistudio.ChannelPlayground))
}

// geminiMajorVersion 返回 gemini-<主版本>[.<次版本>]-... 形式模型 ID 的主版本号，不是这种形式时返回 0
func geminiMajorVersion(modelID string) int {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimPrefix(modelID, "models/")), "gemini-")
	if !ok {
		return 0
	}
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits > 3 {
		return 0
	}
	major, err := strconv.Atoi(rest[:digits])
	if err != nil {
		return 0
	}
	return major
}

func modelThinks(model aistudio.Model) bool {
	return model.Capabilities["thinking"] || thinkingControllable(model)
}

// maxThinkingBudget 只支持思考预算的模型（Gemini 2.5 系列）的最大预算
func maxThinkingBudget(modelID string) int64 {
	if strings.Contains(strings.ToLower(modelID), "pro") {
		return 32768
	}
	return 24576
}

// applyThinkingAlias 设置思考强度：requested 为名称指定的等级（minimal、low、medium、high、xhigh），优先于客户端传入的思考参数；
// 为空时设为 high（不是 Extra High：Extra High 只在名称带 -xhigh 或客户端要求时使用），客户端显式传了思考参数时以客户端为准。
// 支持思考等级的模型写 reasoning_effort（编码时按模型支持的等级取最接近的，目录没有列出 Extra High 时 xhigh 按 HIGH），
// 只支持思考预算的模型换算为预算
func applyThinkingAlias(config *aistudio.GenerationConfig, model aistudio.Model, requested string) {
	level := thinkingLevelControllable(model)
	if !level && !model.Capabilities["thinking_budget"] {
		return
	}
	explicit := strings.TrimSpace(config.ReasoningEffort) != "" || config.ThinkingBudget != nil
	if explicit && requested == "" {
		return
	}
	if requested == "" {
		requested = "high"
	}
	config.ReasoningEffort = ""
	config.ThinkingBudget = nil
	if level {
		// 只在 Build 可用的模型没有目录里的等级列表，编码时无法换成最接近的等级；Gemini 3 Pro、4 Argon 等不支持 MINIMAL，按 LOW 发送，
		// Build 目录也看不出是否支持 Extra High，-xhigh 按 HIGH 发送
		if buildOnlyLevelModel(model) {
			switch requested {
			case "minimal":
				requested = "low"
			case "xhigh":
				requested = "high"
			}
		}
		config.ReasoningEffort = requested
		return
	}
	value := thinkingBudgetForAlias(model.ID, requested)
	config.ThinkingBudget = &value
}

// thinkingBudgetForAlias 把名称指定的思考等级换算为只支持预算的模型的预算：最低 128、低 1024、中 8192、high 与 xhigh 为模型的最大预算
func thinkingBudgetForAlias(modelID string, level string) int64 {
	switch level {
	case "minimal":
		return minThinkingBudget
	case "low":
		return 1024
	case "medium":
		return 8192
	default:
		return maxThinkingBudget(modelID)
	}
}

// aliasModelCacheTTL 为后缀解析使用的模型目录缓存时长；目录变化最多延迟这么久被后缀解析看到
// aliasModelCacheTTL 为别名目录快照的有效期。计算一次要在账户池锁内检查全部账户的全部模型（账户多时几百毫秒），
// 模型目录很少变化，过期后先继续用旧快照，由后台刷新
const aliasModelCacheTTL = 30 * time.Second

// aliasMissRefreshAfter 为名称按快照解析不到时同步重算目录的门槛：快照建立超过这么久才重算（见 aliasCatalogFor）。
// 重算之后快照是新的，所以同一号池每这么久最多同步重算一次，客户端一直发目录里没有的名字也不会反复占账户池锁
const aliasMissRefreshAfter = 10 * time.Second

type aliasModelSnapshot struct {
	models  []aistudio.Model
	expires time.Time
	// builtAt 为开始计算这份目录的时刻：后台刷新与同步重算同时进行时，只留开始得晚的那份（见 storeAliasSnapshot）
	builtAt time.Time
	// ruleVersion 为开始计算这份目录前读到的号池规则版本（见 poolRuleVersion）：规则变化之后解析不到的名称当场重算（见 aliasCatalogFor）
	ruleVersion uint64
}

// newAliasSnapshot 为 started 时开始计算、计算前号池规则版本为 ruleVersion 的目录生成快照
func newAliasSnapshot(models []aistudio.Model, started time.Time, ruleVersion uint64) *aliasModelSnapshot {
	return &aliasModelSnapshot{models: models, expires: time.Now().Add(aliasModelCacheTTL), builtAt: started, ruleVersion: ruleVersion}
}

// poolRuleVersioner 由能报告号池规则版本的生成服务实现（app 的 runtimeManager，见 aistudio.AccountPool.PoolRuleVersion）
type poolRuleVersioner interface {
	PoolRuleVersion() uint64
}

// aliasModeler 由能给出别名解析目录的生成服务实现（app 的 runtimeManager：模型列表之外补上只因试用档记录不在列的模型，带前缀或后缀的写法
// 照样解析，见 app 的 AliasModels）
type aliasModeler interface {
	AliasModels(ctx context.Context) ([]aistudio.Model, error)
}

// planLimitedModeler 由能判断模型只因试用档记录不在模型列表里的生成服务实现（app 的 runtimeManager，见 PlanLimitedModelError）：
// 别名目录补上了这类模型，不调用生成的路径（Anthropic 预热）据此与正式请求给出同一个 404
type planLimitedModeler interface {
	PlanLimitedModelError(ctx context.Context, request aistudio.GenerateRequest) error
}

// aliasModels 返回计算别名目录用的模型：生成服务实现 aliasModeler 时用它，否则用模型列表（Models）
func (s *server) aliasModels(ctx context.Context) ([]aistudio.Model, error) {
	if aliased, ok := s.service.(aliasModeler); ok {
		return aliased.AliasModels(ctx)
	}
	return s.service.Models(ctx)
}

// poolRuleVersion 返回号池规则版本：PRO_POOL、ULTRA_INCLUDE_PRO 与权益规则（ULTRA_ONLY_MODELS、PAID_ONLY_MODELS）每次实际变化时加一，
// 号池的模型目录随之变化；生成服务不报告时为 0
func (s *server) poolRuleVersion() uint64 {
	if versioned, ok := s.service.(poolRuleVersioner); ok {
		return versioned.PoolRuleVersion()
	}
	return 0
}

// storeAliasSnapshot 写入快照，已有的快照开始计算得更晚时保留它（比如解析不到时的同步重算先完成、更早开始的后台刷新后完成，
// 后者不能把较新的目录换回去）；返回写入后生效的快照
func storeAliasSnapshot(cache *aliasCatalogCache, next *aliasModelSnapshot) *aliasModelSnapshot {
	for {
		current := cache.models.Load()
		if current != nil && current.builtAt.After(next.builtAt) {
			return current
		}
		if cache.models.CompareAndSwap(current, next) {
			return next
		}
	}
}

// aliasCatalogCache 为一个号池的别名目录快照：refreshMu 保证没有快照时只有一个请求计算目录，refreshing 保证后台同时只有一个刷新
type aliasCatalogCache struct {
	models     atomic.Pointer[aliasModelSnapshot]
	refreshMu  sync.Mutex
	refreshing atomic.Bool
}

// aliasCache 返回请求号池的别名目录缓存：各号池的模型目录不同，不能共用快照（/pro 只看 Pro 号池，不能落到不限号池的缓存）。
// 缓存按号池取值个数定长，不认识的取值（不会出现）每次给一个不保存的空缓存、按原号池计算，不借用其他号池的快照
func (s *server) aliasCache(ctx context.Context) (*aliasCatalogCache, aistudio.PoolScope) {
	scope := aistudio.PoolScopeFromContext(ctx)
	if int(scope) >= len(s.aliasCaches) {
		return &aliasCatalogCache{}, scope
	}
	return &s.aliasCaches[scope], scope
}

// aliasCatalog 返回后缀解析用的模型目录。Models 需要在账户池锁内按账户计算各模型可用通道，
// 账户多、请求多时逐请求计算会加剧锁竞争；后缀解析只需要模型 ID 与能力，短时缓存即可
// aliasCatalog 返回别名解析用的模型目录。每个生成请求都会调用：原先快照 3 秒就过期，且过期那一刻到达的每个请求
// 都各自在账户池锁内重算一遍全部账户的模型，高并发时把账户池锁占满（诊断中锁占用率超过 100%，状态接口卡死）。
// 现在已有快照时一律立即返回（过期的在后台只刷新一次），只有还没有快照时才同步计算，且同一时间只算一次。
// 快照按请求号池分别缓存（见 aliasCache）
func (s *server) aliasCatalog(ctx context.Context) ([]aistudio.Model, error) {
	cache, scope := s.aliasCache(ctx)
	if cached := cache.models.Load(); cached != nil {
		if time.Now().After(cached.expires) {
			s.refreshAliasCatalogAsync(cache, scope)
		}
		return cached.models, nil
	}
	cache.refreshMu.Lock()
	defer cache.refreshMu.Unlock()
	if cached := cache.models.Load(); cached != nil {
		return cached.models, nil
	}
	started, version := time.Now(), s.poolRuleVersion()
	models, err := s.aliasModels(ctx)
	if err != nil {
		return nil, err
	}
	return storeAliasSnapshot(cache, newAliasSnapshot(models, started, version)).models, nil
}

// aliasCatalogFor 返回解析 name 用的别名目录：快照里解析得到时就用快照（见 aliasCatalog）；解析不到、快照又已建立超过
// aliasMissRefreshAfter 或建立之后号池规则变过（PRO_POOL、ULTRA_INCLUDE_PRO、权益规则）时同步重算一次，返回新目录。快照可能是在账户的模型目录
// 还没载入完时建的（例如刚重启，只在 Build 通道提供的 gemini-4-argon 要等 Pro、Ultra 账户的 Build 目录恢复），也可能是号池规则变化之前的
// （切换 PRO_POOL、ULTRA_INCLUDE_PRO，清除或放宽权益规则后，号池才有的模型不在旧快照里）；原先这时带后缀的名称（gemini-4-argon-medium）
// 解析不到、原名转发后以模型不存在 404，要等快照过期且后台刷新完成才恢复，不带后缀的名称却照常可用。规则变化后只重算一次
// （新快照记下新版本），同一号池同一时间只算一次，等锁期间别人已经重算过就直接用新的；重算失败时返回原快照
func (s *server) aliasCatalogFor(ctx context.Context, name string) ([]aistudio.Model, error) {
	models, err := s.aliasCatalog(ctx)
	if err != nil {
		return nil, err
	}
	if _, _, _, _, ok := resolveLongRequestModel(models, name); ok {
		return models, nil
	}
	cache, _ := s.aliasCache(ctx)
	version := s.poolRuleVersion()
	current := func() *aliasModelSnapshot {
		snapshot := cache.models.Load()
		if snapshot != nil && snapshot.ruleVersion == version && time.Since(snapshot.builtAt) < aliasMissRefreshAfter {
			return snapshot
		}
		return nil
	}
	if snapshot := current(); snapshot != nil {
		return snapshot.models, nil
	}
	cache.refreshMu.Lock()
	defer cache.refreshMu.Unlock()
	if snapshot := current(); snapshot != nil {
		return snapshot.models, nil
	}
	started := time.Now()
	fresh, err := s.aliasModels(ctx)
	if err != nil {
		return models, nil
	}
	return storeAliasSnapshot(cache, newAliasSnapshot(fresh, started, version)).models, nil
}

// refreshAliasCatalogAsync 在后台刷新号池的别名目录，同一号池同一时间最多一个刷新；失败时保留旧快照，下次过期再试
func (s *server) refreshAliasCatalogAsync(cache *aliasCatalogCache, scope aistudio.PoolScope) {
	if !cache.refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer cache.refreshing.Store(false)
		// 后台刷新里 panic：记下后保留旧快照，不让进程退出
		defer func() {
			if value := recover(); value != nil {
				_ = recoveredPanic(context.Background(), "后台刷新别名模型目录", value)
			}
		}()
		ctx, cancel := context.WithTimeout(aistudio.ContextWithPoolScope(context.Background(), scope), 2*time.Minute)
		defer cancel()
		started, version := time.Now(), s.poolRuleVersion()
		models, err := s.aliasModels(ctx)
		if err != nil {
			return
		}
		storeAliasSnapshot(cache, newAliasSnapshot(models, started, version))
	}()
}

// applyModelAlias 解析模型后缀并改写请求：换成目录模型名，按后缀设置思考强度与联网搜索；能输出视频的 Omni 模型另按视频后缀与
// 模型目录整理视频设置（见 applyOmniVideoAlias），视频设置不成立时返回参数错误；entry.imageAlias 为真（Gemini 原生与 OpenAI Chat）时
// NB3 范围的图片模型名真的带了后缀才按后缀改写（见 applyImageV3Alias），不带后缀时与原先相同。
// 返回是否需要隐藏思维链。未知模型保持原样，由上游返回原有错误。
func (s *server) applyModelAlias(ctx context.Context, request *aistudio.GenerateRequest, entry generateEntry) (bool, error) {
	// 末尾的 [1m] 不论目录取不取得到、是不是文本对话模型都先去掉：生成服务的改用其他模型、权益规则、选号与请求日志都按去掉后的名称
	if trimmed := trimOneMillionContext(request.Model); trimmed != request.Model {
		request.InfoNotes = append(request.InfoNotes, fmt.Sprintf("模型名 %s 末尾的 [1m]（Claude Code 1M 上下文模式的标记）已去掉，按 %s 处理",
			strings.TrimSpace(request.Model), trimmed))
		request.Model = trimmed
	}
	models, err := s.aliasCatalogFor(ctx, request.Model)
	if err != nil {
		return false, nil
	}
	model, alias, rest, long, full, ok := resolveRequestPrefixes(models, request.Model)
	// 只按 NB3 图片后缀才解析得到的名称（gemini-nano-banana-3-4k 等）在不认图片后缀的入口（Anthropic、Responses、Interactions）与原先一样
	// 当作解析不到：名称原样转发，long-、full- 前缀也不去掉
	if !ok || alias.imageSuffixed() && !entry.imageAlias {
		return false, nil
	}
	if long || full {
		// 去掉 long-、full- 前缀后按不带前缀的请求原样处理（下面的逻辑与原先完全相同），只多续写与一次性交付的标记
		request.Model = rest
		if longOutputModel(model) {
			request.LongOutput, request.FullOutput = long, full
		} else {
			request.Notes = append(request.Notes, prefixNotApplicableNote(long, full, model.ID))
		}
	}
	if aistudio.OmniVideoModel(model) {
		return applyOmniVideoAlias(request, model, alias)
	}
	if entry.imageAlias && aistudio.ImageV3Model(model) && alias.hasOptions() {
		return applyImageV3Alias(request, model, alias), nil
	}
	if !isTextChatModel(model) {
		return false, nil
	}
	request.Model = model.ID
	// 记下按名称改写之前的客户端思考参数与名称里的选项：生成服务额度用完改用其他模型时按目标模型重新整理（见 RetargetGenerateRequest）
	plan := &aistudio.RequestAlias{
		ReasoningEffort: request.Config.ReasoningEffort, ThinkingBudget: cloneInt64(request.Config.ThinkingBudget),
		Level: alias.level, Online: alias.online, Long: long, Full: full,
	}
	applyThinkingAlias(&request.Config, model, alias.level)
	if alias.online && model.Capabilities["google_search"] && request.Tools.ToolConfig.Mode != "none" {
		plan.OnlineAppended = !slices.Contains(request.Tools.Google, "google_search")
		request.Tools.Google = appendUnique(request.Tools.Google, "google_search")
	}
	request.Alias = plan
	return alias.hideThought && modelThinks(model), nil
}

// imageThinkingSuffixIgnoredNote 为 NB3 图片模型名带思考等级后缀、模型目录却没有思考等级与思考预算时写进请求日志的说明
func imageThinkingSuffixIgnoredNote(modelID string, level string) string {
	return fmt.Sprintf("模型名后缀指定的思考等级 %s 对 %s 不生效：模型目录没有思考等级与思考预算，已忽略后缀", level, modelID)
}

// imageOnlineIgnoredNote 为 NB3 图片模型名带 -online、模型目录却没有列出联网能力时写进请求日志的说明
func imageOnlineIgnoredNote(modelID string) string {
	return fmt.Sprintf("模型目录没有给 %s 列出联网能力（能力码 12），-online 已忽略", modelID)
}

// imageAspectSuffixIgnoredNote 为 NB3 图片模型名后缀给的宽高比不在模型目录列出的里面时写进请求日志的说明
func imageAspectSuffixIgnoredNote(modelID string, ratio string) string {
	return fmt.Sprintf("模型目录没有给 %s 列出宽高比 %s，%s 已忽略", modelID, ratio, aistudio.ImageAspectSuffix(ratio))
}

// applyImageV3Alias 按名称后缀改写 NB3 范围图片模型的请求（只在 Gemini 原生与 OpenAI Chat 入口、名称真的带了后缀时调用，见 applyModelAlias）：
//   - 换成目录模型名（响应里的模型名随之去掉后缀）；
//   - 思考等级只在名称带等级后缀（含 -128）时设置，优先于客户端的思考参数（编码时按模型支持的等级就近换算，只支持预算的换算为预算），
//     不像文本模型那样不带后缀时强制 high；模型目录没有思考等级与思考预算时不改思考参数，写一行说明；
//   - 图片后缀的宽高比与分辨率覆盖请求里的（复制或新建 Config.ImageConfig；OpenAI Chat 的 image_config 之后也不覆盖它们，见 applyChatImageConfig）；
//     请求里写的宽高比留在 RequestAlias，所选账户没有列出后缀的宽高比时改发它；
//     目录没有给模型列出的宽高比（如 -9x21，见 aistudio.ImageV3AspectRatio）当作没带这个后缀，请求里写的宽高比照常生效，写一行说明；
//   - -online：模型目录列出联网能力（google_search）且客户端没有 tool_choice=none 时与文本模型一样追加 google_search，目录没有列出时写一行说明；
//   - -nothinking 与文本模型相同（模型会思考时隐藏思维链）。
//
// request.Alias 照文本模型记下客户端原来的思考参数与名称里的选项，另记图片后缀；long-、full- 前缀对图片模型不适用（applyModelAlias 已写说明），
// Long、Full 不设：请求形态标志不带 long、full，也不取抗截断设置。返回是否需要隐藏思维链
func applyImageV3Alias(request *aistudio.GenerateRequest, model aistudio.Model, alias modelAlias) bool {
	request.Model = model.ID
	if ratio := alias.image.AspectRatio; ratio != "" && !aistudio.ImageV3AspectRatio(model, ratio) {
		alias.image.AspectRatio = ""
		request.Notes = append(request.Notes, imageAspectSuffixIgnoredNote(model.ID, ratio))
	}
	plan := &aistudio.RequestAlias{
		ReasoningEffort: request.Config.ReasoningEffort, ThinkingBudget: cloneInt64(request.Config.ThinkingBudget),
		Level: alias.level, Online: alias.online,
		ImageAspectRatio: alias.image.AspectRatio, ImageSize: alias.image.ImageSize,
	}
	switch {
	case alias.level == "":
	case !thinkingControllable(model):
		request.Notes = append(request.Notes, imageThinkingSuffixIgnoredNote(model.ID, alias.level))
	default:
		applyThinkingAlias(&request.Config, model, alias.level)
	}
	if alias.imageSuffixed() {
		// 先复制再改：不动协议层其他地方可能还持有的图片设置
		var image aistudio.ImageConfig
		if request.Config.ImageConfig != nil {
			image = *request.Config.ImageConfig
		}
		if alias.image.AspectRatio != "" {
			plan.RequestAspectRatio = strings.TrimSpace(image.AspectRatio)
			image.AspectRatio = alias.image.AspectRatio
		}
		if alias.image.ImageSize != "" {
			image.ImageSize = alias.image.ImageSize
		}
		request.Config.ImageConfig = &image
	}
	switch {
	case !alias.online:
	case !model.Capabilities["google_search"]:
		request.Notes = append(request.Notes, imageOnlineIgnoredNote(model.ID))
	case request.Tools.ToolConfig.Mode != "none":
		plan.OnlineAppended = !slices.Contains(request.Tools.Google, "google_search")
		request.Tools.Google = appendUnique(request.Tools.Google, "google_search")
	}
	request.Alias = plan
	return alias.hideThought && modelThinks(model)
}

// cloneInt64 复制一个可空整数
func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// RetargetGenerateRequest 按目标模型重新整理协议层按模型名做过的设置（生成服务额度用完改用其他模型时调用，见 app/model_fallback.go），
// 结果与客户端带同样的后缀直接请求目标模型时相同：思考强度按名称后缀与客户端原来的思考参数重新映射（思考等级或预算按目标模型的能力，
// 见 applyThinkingAlias）；-online 的联网搜索按目标模型是否支持重新决定（协议层追加的 google_search 先去掉）；long-、full- 前缀按目标模型
// 是否能经 Playground 续写重新决定（换到不适用的模型时清掉标记并写说明）；按原生续写原样发送的预填充（PrefillTail）在目标模型不在原生续写名单里时改为补用户消息。
// 没有经协议层按模型名整理的请求（Alias 为 nil）只处理预填充。返回要写进请求日志的说明。target 为目标模型在请求号池目录里的条目
func RetargetGenerateRequest(request *aistudio.GenerateRequest, target aistudio.Model) []string {
	var notes []string
	request.Model = target.ID
	if plan := request.Alias; plan != nil {
		request.Config.ReasoningEffort, request.Config.ThinkingBudget = plan.ReasoningEffort, cloneInt64(plan.ThinkingBudget)
		applyThinkingAlias(&request.Config, target, plan.Level)
		next := *plan
		next.OnlineAppended = false
		if plan.OnlineAppended {
			google := slices.DeleteFunc(slices.Clone(request.Tools.Google), func(tool string) bool { return tool == "google_search" })
			if len(google) == 0 {
				google = nil
			}
			request.Tools.Google = google
		}
		if plan.Online && target.Capabilities["google_search"] && request.Tools.ToolConfig.Mode != "none" &&
			!slices.Contains(request.Tools.Google, "google_search") {
			request.Tools.Google = append(slices.Clone(request.Tools.Google), "google_search")
			next.OnlineAppended = true
		}
		request.Alias = &next
		request.LongOutput, request.FullOutput, request.LongOutputDefaultTokens = false, false, 0
		// Interactions 入口的 full- 流式请求已退回边写边发（Alias.FullStreamed）：目标模型同样按 long-
		long, full := plan.Long || plan.FullStreamed, plan.Full && !plan.FullStreamed
		if long || full {
			if longOutputModel(target) {
				request.LongOutput, request.FullOutput = long, full
			} else {
				notes = append(notes, prefixNotApplicableNote(long, full, target.ID))
			}
		}
	}
	if request.PrefillTail && !aistudio.NativePrefillModel(target.ID) {
		request.Contents = aistudio.AppendPrefillContinuation(request.Contents)
		request.PrefillTail = false
		notes = append(notes, fmt.Sprintf(
			"客户端最后一条是模型消息（预填充）：%s 不接受以模型轮结尾的请求，已在末尾补一条请模型从这里接着写的用户消息", target.ID))
	}
	return notes
}

// servedModel 返回响应里报告的模型：生成服务额度用完改用了其他模型（见 aistudio.ModelSwitch，公开 API 的每个请求都挂了一份）时为
// 实际使用的目标模型，否则原样返回 model。改用在交出首个事件之前决定：非流式读完结果后、流式收到首个事件后取到的一定是最终结果
func servedModel(ctx context.Context, model string) string {
	return aistudio.ModelSwitchFromContext(ctx).Model(model)
}

// responseModel 返回响应里报告的模型名（OpenAI、Anthropic、Responses 的 model，Gemini 的 modelVersion，Interactions 的 model），
// 取 prepareGenerate 解析后的请求模型：带后缀的别名（-128、-low、-medium、-high、-xhigh、-minimal、-nothinking、-online 及其组合）
// 报告为目录里的模型名，例如 gemini-3.1-pro-preview-low 报告为 gemini-3.1-pro-preview；不带后缀或无法解析的名称按请求原样报告
// （去掉首尾空白）。不报告上游返回的实际服务模型版本：中转与客户端按请求的模型名对账、计费，实际服务模型另见 provider_model
// 与管理日志的 served_model
func responseModel(request aistudio.GenerateRequest) string {
	return strings.TrimSpace(request.Model)
}

// resolveModelName 把带后缀的名称换成目录模型名，供计数等只需要模型名的接口使用（NB3 的图片后缀同样解析，Gemini countTokens 与生成按同一个
// 模型；Anthropic count_tokens 与思考签名作用域共用这里，同样解析为 NB3，只影响计数与作用域用的模型名）
func (s *server) resolveModelName(ctx context.Context, name string) string {
	// 末尾的 [1m] 在目录取不到时也去掉，与生成请求（见 applyModelAlias）按同一个模型
	name = trimOneMillionContext(name)
	models, err := s.aliasCatalogFor(ctx, name)
	if err != nil {
		return name
	}
	// long-、full- 前缀同样换成目录模型名（计数、思考签名缓存与生成请求按同一个模型）
	if model, _, _, _, ok := resolveLongRequestModel(models, name); ok {
		return model.ID
	}
	return name
}

// aliasVariants 返回模型列表中为该模型展示的后缀组合
func aliasVariants(model aistudio.Model) []aliasVariant {
	if !isTextChatModel(model) {
		return nil
	}
	var variants []aliasVariant
	// 目录 ID 本身以思考等级结尾时不再追加等级后缀（xxx-low-medium 没有意义）
	levelled, _ := trailingThinkingLevel(model.ID)
	if thinkingControllable(model) && levelled == "" {
		variants = append(variants,
			aliasVariant{suffix: suffixMinThinking, label: "最低思考"},
			aliasVariant{suffix: "-low", label: "低思考"},
			aliasVariant{suffix: "-medium", label: "中等思考"},
		)
		// -xhigh 只列给目录列出 Extra High 的模型（其他模型带 -xhigh 照样能用，只是按 HIGH 发送，与不带后缀相同）
		if model.ExtraHighThinking && model.Capabilities["thinking_level"] {
			variants = append(variants, aliasVariant{suffix: "-xhigh", label: "超高思考"})
		}
	}
	if modelThinks(model) {
		variants = append(variants, aliasVariant{suffix: suffixHideThought, label: "隐藏思维链"})
	}
	if thinkingControllable(model) && levelled == "" {
		variants = append(variants, aliasVariant{
			suffix: suffixMinThinking + suffixHideThought, label: "最低思考 · 隐藏思维链",
		})
	}
	if model.Capabilities["google_search"] {
		variants = append(variants, aliasVariant{suffix: suffixOnline, label: "联网搜索"})
	}
	return variants
}

// expandModelAliases 在公开模型列表中为文本对话模型追加后缀别名，客户端可直接选择。能经 Playground 调用的文本对话模型另列一个
// long-<模型> 的自动续写别名与一个 full-<模型> 的一次性完整输出别名；前缀与各后缀的组合（如 long-gemini-4-argon-low）、两个前缀叠加的写法
// （long-full-x、full-long-x）同样可用，但不逐个列出，免得列表成倍膨胀
func expandModelAliases(models []aistudio.Model) []aistudio.Model {
	return expandAliases(models, true)
}

// expandAliases 为 expandModelAliases 的实现：prefixed 为假时不列 long-<模型>、full-<模型>（单模型查询去掉前缀之后按它查，
// 每种前缀最多去一次，见 lookupLongPublicModel）
func expandAliases(models []aistudio.Model, prefixed bool) []aistudio.Model {
	expanded := make([]aistudio.Model, 0, len(models)*4)
	for _, model := range models {
		expanded = append(expanded, model)
		for _, variant := range aliasVariants(model) {
			alias := model
			alias.ID = model.ID + variant.suffix
			alias.Name = model.Name + " · " + variant.label
			expanded = append(expanded, alias)
		}
		if prefixed && longOutputModel(model) {
			alias := model
			alias.ID = longOutputPrefix + model.ID
			alias.Name = model.Name + " · 自动续写"
			expanded = append(expanded, alias)
			full := model
			full.ID = fullOutputPrefix + model.ID
			full.Name = model.Name + " · 一次性完整输出"
			expanded = append(expanded, full)
		}
	}
	return expanded
}

// lookupPublicModel 按单模型查询的名称查找模型：先匹配列表中的正式 ID 与后缀别名，再匹配目录别名，
// 最后解析列表里没有展开的后缀组合（如 -nothinking-online；文本对话模型、能输出视频的 Omni 与 NB3 范围的图片模型，NB3 含图片后缀，
// 与 Gemini、Chat 生成请求的解析一致）。目录别名返回对应的正式模型，后缀组合返回请求的名称
func lookupPublicModel(models []aistudio.Model, name string) (aistudio.Model, bool) {
	return lookupPublicModelIn(models, name, true, true)
}

// lookupPublicModelIn 为 lookupPublicModel 的实现：prefixed 为假时列表里的 long-<模型>、full-<模型> 不算（见 expandAliases）；
// imageV3 为假时后缀组合不认 NB3 范围的图片模型（带 Anthropic-Version 的单模型查询：Messages 不认 NB3 的后缀，查询与改动前一样查不到）
func lookupPublicModelIn(models []aistudio.Model, name string, prefixed, imageV3 bool) (aistudio.Model, bool) {
	for _, model := range expandAliases(models, prefixed) {
		if model.ID == name {
			return model, true
		}
	}
	for _, model := range models {
		for _, alias := range model.CapabilityOptions["aliases"] {
			if alias == name {
				return model, true
			}
		}
	}
	if model, alias, ok := resolveRequestModel(models, name); ok && alias.base != name &&
		(isTextChatModel(model) || aistudio.OmniVideoModel(model) || imageV3 && aistudio.ImageV3Model(model)) {
		model.ID = name
		return model, true
	}
	return aistudio.Model{}, false
}

// lookupLongPublicModel 与 lookupPublicModel 相同，另识别 long-、full- 前缀（与生成请求的解析一致，见 cutRequestPrefixes）：整个名称查不到时
// 按先后去掉前缀再查（去掉前缀之后不再按列表里的 long-<模型>、full-<模型> 查：每种前缀最多去一次，long-long-x、full-full-x 与生成请求一样
// 查不到），查到的模型以请求的名称返回（列表只列出 long-<模型>、full-<模型>，前缀与后缀的组合、两个前缀叠加的写法在这里查到）。
// imageV3 见 lookupPublicModelIn：Gemini 原生与 OpenAI 格式的查询为真，带 Anthropic-Version 的为假
func lookupLongPublicModel(models []aistudio.Model, name string, imageV3 bool) (aistudio.Model, bool) {
	if model, ok := lookupPublicModelIn(models, name, true, imageV3); ok {
		return model, true
	}
	for _, candidate := range cutRequestPrefixes(name) {
		if model, ok := lookupPublicModelIn(models, candidate.name, false, imageV3); ok {
			model.ID = name
			return model, true
		}
	}
	return aistudio.Model{}, false
}

// withHiddenReasoning 在 -nothinking 时丢弃思维链文本，保留思考签名与用量，
// 多轮工具调用所需的签名不会丢失
func withHiddenReasoning(ctx context.Context, events <-chan aistudio.Event, hide bool) <-chan aistudio.Event {
	if !hide {
		return events
	}
	out := make(chan aistudio.Event, 16)
	go func() {
		defer close(out)
		defer recoverEventFilter(ctx, out, events, "隐藏思维链")
		for event := range events {
			if event.Kind == aistudio.EventReasoning {
				switch {
				case event.ThoughtSignature != "":
					event = aistudio.Event{
						Kind: aistudio.EventThoughtSignature, ThoughtSignature: event.ThoughtSignature,
						Usage: event.Usage, ProviderModel: event.ProviderModel,
					}
				case event.Usage != nil:
					event = aistudio.Event{Kind: aistudio.EventUsage, Usage: event.Usage, ProviderModel: event.ProviderModel}
				default:
					continue
				}
			}
			select {
			case out <- event:
			case <-ctx.Done():
				// 客户端已断开：继续读完上游，让生产方正常结束
				for range events {
				}
				return
			}
		}
	}()
	return out
}

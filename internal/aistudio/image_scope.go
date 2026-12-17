package aistudio

// ImageV3Model 判断模型属于“NB3 范围”（gemini-nano-banana-3 这一代图片模型）：图片模型（能力码 21，且不带视频码 20），并且目录给出的
// 默认分辨率（field 91）在 2K 及以上，或能指定背景（能力码 102）。新的默认分辨率、auto 省略、背景、任务、本机格式转换、参考图角色、
// 图片模型名后缀、“不带能力码 64 时不发最大输出”只对这类模型生效。
// 默认 1K 的图片模型即使带了 field 91，默认分辨率与原先相同，不算在内（例如 nano-banana-2.1 带 field 91=1 也不受影响）；
// 判断只看目录：编码层按选中账户自己的目录行，协议层按各账户合并后的目录（能力码取或、默认分辨率取较大档）
func ImageV3Model(model Model) bool {
	caps := model.Capabilities
	return caps["image_route"] && !caps["video_route"] &&
		(imageSizeRank(model.ImageDefaultSize) >= imageSizeRank("2K") || caps["capability_code_102"])
}

// imageSizeRank 返回图片分辨率的档位（512 < 1K < 2K < 4K < 8K），空串与其他写法为 0
func imageSizeRank(size string) int {
	switch size {
	case "512":
		return 1
	case "1K":
		return 2
	case "2K":
		return 3
	case "4K":
		return 4
	case "8K":
		return 5
	}
	return 0
}

// largerImageSize 返回两个分辨率中较大的一档（合并多个账户的目录用）；档位相同时取字符串较大者，结果与先后顺序无关
func largerImageSize(left string, right string) string {
	leftRank, rightRank := imageSizeRank(left), imageSizeRank(right)
	if rightRank > leftRank || rightRank == leftRank && right > left {
		return right
	}
	return left
}

// 选中账户的目录行让本次发送偏离客户端要求时写进该请求管理日志的说明（docs/logging.md “API 请求”一节）
const (
	// nb3MaxOutputNotSentNote：NB3 范围的模型目录没有能力码 64，客户端给的最大输出不发送（与官网相同）
	nb3MaxOutputNotSentNote = "模型目录不设输出上限（没有能力码 64），客户端的最大输出未发送"
	// imageMaxOutputFallbackNote：不在 NB3 范围的图片模型目录既没有输出上限也没有能力码 64、客户端也没给最大输出，原先在本地报错，
	// 现在不发最大输出（见 imageMaxOutputFallback）
	imageMaxOutputFallbackNote = "模型目录没有输出上限也没有能力码 64，客户端也没给最大输出，最大输出未发送（原先在本地报错）"
	// imageInteractionConfigIgnoredNote：图片模型的目录行带 field 79（Interaction 配置），按 GenerateContent 发送（见 interactionConfig.ignoredForImage）
	imageInteractionConfigIgnoredNote = "模型目录给这个图片模型标了 Interaction 配置（field 79），本服务按 GenerateContent 发送"
)

// nb3Notes 返回按选中账户的目录行整理这次请求时要写进管理日志的说明（Client.Generate 在选中账户、确定通道之后逐条报告）：
// NB3 范围不发客户端的最大输出、图片模型最大输出兜底生效、图片模型的 field 79 被忽略。其他模型、其他情形返回空
func nb3Notes(request GenerateRequest, entry modelEntry) []string {
	defaults := entry.defaults
	var notes []string
	if defaults.NoMaxOutputTokens && request.Config.MaxOutputTokens != nil {
		notes = append(notes, nb3MaxOutputNotSentNote)
	}
	// 与编码时同一判断（编码前同样先按最大输出下限调整，见 EncodeGenerateContentRequest、EncodeBuildGenerateRequest）
	if imageMaxOutputFallback(applyOutputFloor(request.Config, request.MinOutputTokens, defaults.MaxOutputTokens), defaults) {
		notes = append(notes, imageMaxOutputFallbackNote)
	}
	if defaults.InteractionConfigIgnored {
		notes = append(notes, imageInteractionConfigIgnoredNote)
	}
	return notes
}

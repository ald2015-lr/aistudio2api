package api

import (
	"fmt"
	"mime"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 模型历史里上游不接受的内联媒体（参照原项目 Mag1cFall/AIStudio2API e4e958b 与 92c47fb，按本服务的情况改写）。
//
// 客户端或中转把媒体放进模型消息回传（Gemini 原生 model 轮的 inlineData，Chat、Messages 的 assistant 图片与文件块）时，上游不接受的
// 类型（application/octet-stream 的二进制、AVIF、7z、Matroska 视频等）原样发出会被拒绝（400）；客户端每一轮都回传同一段历史，整段会话
// 从此每轮 400，直到删掉那段历史。Playground 上每次尝试还先把它上传 Drive 再失败。整理分轮的第一步（normalizeTurnSplits：五个生成入口与
// 两个计数入口都经过它，计数与实际发送的内容一致；在恢复本服务媒体链接之后，在预填充判断、Drive 上传与 WAA binding 之前）按下面的规则
// 处理模型消息里的内联媒体（modelMediaActionOf）：
//   - 按文件头认得出的图片（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF，见 aistudio.InteractionInlineImageMIME）保留，MIME 改成标准写法
//     （image/jpg、application/octet-stream 等标错类型的图片原先每轮都被拒）。原项目的表不收 BMP、TIFF，本服务输出与从链接恢复的这两种
//     图片照常保留（Omni 按官网枚举内联发送）；
//   - GIF（按文件头）维持原来的处理：原样保留（Omni 在选号前转成 PNG，其他模型原样发送）；
//   - 其余按原项目的表（modelHistoryMediaMIME，text/* 全收，按去掉参数的基础类型判断，发出的 MIME 原样不改，如 audio/L16;rate=24000）：
//     在表里且数据不为空的保留，否则去掉。AVI、WMV 的常见写法 video/x-msvideo、video/x-ms-wmv 按表里的 video/avi、video/wmv 算
//     （modelHistoryMediaAliases）：本服务媒体目录提供 .avi、.wmv 时用这两种写法，Omni 回传自己生成的这类视频链接恢复出的就是它们。
//
// 去掉的 part 带思考签名时留一个只带签名的 part；是从本服务媒体链接恢复出来的（aistudio.Part.RestoredLink，带链接文本）时换回恢复前的
// 链接文本，与恢复时拆开的前后文本合并回一段（同 app 层 restoredMediaAsLinks）；去掉之后没有内容的模型消息整条不发（末尾只有媒体的模型消息
// 去掉后不再按预填充补续写提示，前后的模型消息照常合并）。用户消息与工具结果里的媒体不动。生成请求在请求日志写一行 WARN（个数与类型，
// 见 modelMediaDroppedNote）。原项目在 CountTokens 里还按原位置补零还原逐轮计数，本服务的计数只回总数，没有这一步。
//
// Gemini 原生与 OpenAI Chat 入口（含 Gemini countTokens）在此之前已把模型历史里的 SVG 改为源码文字（svg_history.go），这里看到的是文字 part；
// 规则本身不变，Messages、Responses、Interactions 入口的 SVG 照旧按上面的规则处理

// modelHistoryMediaMIME 为上游 GenerateContent（含 Drive 上传）直接接受的非 text/* 模型历史内联媒体类型，取自原项目 92c47fb 的表；
// 图片在这里只是兜底（按文件头认得出的图片与 GIF 不查这张表）
var modelHistoryMediaMIME = map[string]bool{
	"application/json":                                true,
	"application/x-ipynb+json":                        true,
	"application/pdf":                                 true,
	"application/zip":                                 true,
	"application/x-zip":                               true,
	"application/x-zip-compressed":                    true,
	"application/hwp":                                 true,
	"application/hwp+zip":                             true,
	"application/msword":                              true,
	"application/vnd.ms-excel":                        true,
	"application/vnd.ms-powerpoint":                   true,
	"application/vnd.oasis.opendocument.text":         true,
	"application/vnd.oasis.opendocument.spreadsheet":  true,
	"application/vnd.oasis.opendocument.presentation": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template":   true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"image/png":       true,
	"image/jpeg":      true,
	"image/webp":      true,
	"image/heic":      true,
	"image/heif":      true,
	"audio/aac":       true,
	"audio/aiff":      true,
	"audio/alaw":      true,
	"audio/flac":      true,
	"audio/l16":       true,
	"audio/m4a":       true,
	"audio/mp3":       true,
	"audio/mp4":       true,
	"audio/mpeg":      true,
	"audio/mulaw":     true,
	"audio/ogg":       true,
	"audio/opus":      true,
	"audio/pcm":       true,
	"audio/s16le":     true,
	"audio/wav":       true,
	"audio/wave":      true,
	"audio/x-wav":     true,
	"audio/webm":      true,
	"video/mp4":       true,
	"video/mpeg":      true,
	"video/mov":       true,
	"video/quicktime": true,
	"video/avi":       true,
	"video/x-flv":     true,
	"video/mpg":       true,
	"video/webm":      true,
	"video/wmv":       true,
	"video/3gpp":      true,
}

// modelHistoryMediaAliases 为 modelHistoryMediaMIME 里同一格式的另一种写法：AVI、WMV 的常见写法（本服务媒体目录提供 .avi、.wmv 时用它们，
// 见 mediastore；Omni 输出枚举 5、8 解码为 video/avi、video/wmv，保存后再从链接恢复就成了这两种写法）。只用来查表，发出的 MIME 原样不改，
// 与加这层整理之前相同（Omni 历史里的视频先上传 Drive、以不带 MIME 枚举的文件引用发送）。不换算的话，Omni 回传自己生成的 AVI、WMV 视频链接时
// 会被当成上游不接受、换回链接文本，Omni 看不到这段视频
var modelHistoryMediaAliases = map[string]string{
	"video/x-msvideo": "video/avi",
	"video/x-ms-wmv":  "video/wmv",
}

// modelHistoryMediaAccepted 判断声明的类型属于上游接受的模型历史内联媒体：去掉参数的基础类型（AVI、WMV 的另一种写法先换成表里的写法，
// 见 modelHistoryMediaAliases）为 text/* 或在 modelHistoryMediaMIME 里，写法不合规的不算（与原项目相同）
func modelHistoryMediaAccepted(mimeType string) bool {
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return false
	}
	if alias, ok := modelHistoryMediaAliases[mediaType]; ok {
		mediaType = alias
	}
	return strings.HasPrefix(mediaType, "text/") || modelHistoryMediaMIME[mediaType]
}

// modelMediaAction 为模型消息里一个 part 的处理
type modelMediaAction uint8

const (
	// modelMediaKeep 原样保留：不是内联媒体，或上游接受
	modelMediaKeep modelMediaAction = iota
	// modelMediaRetype 按文件头认得出的图片，MIME 改成标准写法
	modelMediaRetype
	// modelMediaDrop 上游不接受，去掉
	modelMediaDrop
)

// modelMediaActionOf 返回模型消息里一个 part 的处理（规则见文件开头）；modelMediaRetype 时第二个值为按文件头识别出的标准 MIME
func modelMediaActionOf(part aistudio.Part) (modelMediaAction, string) {
	blob := part.InlineData
	if blob == nil {
		return modelMediaKeep, ""
	}
	if standard, ok := aistudio.InteractionInlineImageMIME(part); ok {
		if standard != blob.MIME {
			return modelMediaRetype, standard
		}
		return modelMediaKeep, ""
	}
	if aistudio.InlineGIF(part) || len(blob.Data) > 0 && modelHistoryMediaAccepted(blob.MIME) {
		return modelMediaKeep, ""
	}
	return modelMediaDrop, ""
}

// modelMediaTouched 判断 part 要改成标准 MIME 或去掉
func modelMediaTouched(part aistudio.Part) bool {
	action, _ := modelMediaActionOf(part)
	return action != modelMediaKeep
}

// dropModelHistoryMedia 按文件开头的规则整理模型消息里的内联媒体，返回整理后的历史、改写的 part 数（去掉的与改成标准 MIME 的合计）
// 与去掉的媒体类型（每个一项，按出现顺序，见 modelMediaTypeLabel）。没有要整理的时原样返回传入的切片，不复制历史（判断模型消息里的每个
// 内联媒体时要解析它的 MIME，每个有几次小分配，没有媒体的历史不分配）；不改动传入的切片与 part
func dropModelHistoryMedia(contents []aistudio.Content) ([]aistudio.Content, int, []string) {
	var result []aistudio.Content
	changed := 0
	var dropped []string
	for index, content := range contents {
		if content.Role != aistudio.RoleAssistant || !slices.ContainsFunc(content.Parts, modelMediaTouched) {
			if result != nil {
				result = append(result, content)
			}
			continue
		}
		if result == nil {
			result = make([]aistudio.Content, index, len(contents))
			copy(result, contents[:index])
		}
		parts, retyped, removed := filterModelMediaParts(content.Parts)
		changed += retyped + len(removed)
		dropped = append(dropped, removed...)
		if len(parts) == 0 {
			// 只有被去掉的媒体（没有签名、链接文本）的模型消息整条不发
			continue
		}
		content.Parts = parts
		result = append(result, content)
	}
	if result == nil {
		return contents, 0, nil
	}
	return result, changed, dropped
}

// filterModelMediaParts 整理一条模型消息的 part：认得出的图片改成标准 MIME；去掉上游不接受的媒体，带签名的留一个只带签名的 part，
// 从本服务链接恢复的换回链接文本、与恢复时拆开的前后文本合并回一段（签名留在第一段上，写法同 app 层 restoredMediaAsLinks）。
// 返回新的 part 列表、改成标准 MIME 的个数与去掉的媒体类型
func filterModelMediaParts(source []aistudio.Part) ([]aistudio.Part, int, []string) {
	parts := make([]aistudio.Part, 0, len(source))
	retyped := 0
	var dropped []string
	// previousPlain 为上一个 part 是普通文本，previousLink 为它以换回的链接文本结尾（随后不带签名的普通文本接上去）
	previousPlain, previousLink := false, false
	for _, part := range source {
		action, standard := modelMediaActionOf(part)
		switch {
		case action == modelMediaRetype:
			blob := *part.InlineData
			blob.MIME = standard
			part.InlineData = &blob
			retyped++
			parts = append(parts, part)
			previousPlain, previousLink = false, false
		case action == modelMediaDrop:
			dropped = append(dropped, modelMediaTypeLabel(part.InlineData.MIME))
			restored := part.RestoredLink && part.RestoredText != ""
			switch {
			case restored && previousPlain && part.ThoughtSignature == "":
				parts[len(parts)-1].Text += part.RestoredText
				previousLink = true
			case restored:
				parts = append(parts, aistudio.Part{Text: part.RestoredText, ThoughtSignature: part.ThoughtSignature})
				previousPlain, previousLink = true, true
			case part.ThoughtSignature != "":
				parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
				previousPlain, previousLink = false, false
			}
		case previousLink && plainModelText(part) && part.ThoughtSignature == "":
			parts[len(parts)-1].Text += part.Text
			previousLink = false
		default:
			parts = append(parts, part)
			previousPlain, previousLink = plainModelText(part), false
		}
	}
	return parts, retyped, dropped
}

// plainModelText 判断 part 是普通文本：不是思考，不带说话人元数据，也没有媒体、文件、函数与代码执行（与 restoredMediaAsLinks 的判断相同）
func plainModelText(part aistudio.Part) bool {
	return part.Text != "" && !part.Thought && part.SpeechMetadata == nil && part.InlineData == nil && part.File == nil &&
		part.ExternalMedia == nil && part.FunctionCall == nil && part.FunctionResult == nil && part.ExecutableCode == nil &&
		part.CodeExecutionResult == nil
}

// modelMediaTypeLimit 为日志里一个媒体类型最多写的字节数（类型名经 mime.ParseMediaType 校验，只有 ASCII 记号字符）
const modelMediaTypeLimit = 64

// modelMediaTypeLabel 返回写进日志的媒体类型：去掉参数、转小写的基础类型；没有声明时为“未声明”，写法不合规时为“无法解析”，不写客户端原文
func modelMediaTypeLabel(mimeType string) string {
	if strings.TrimSpace(mimeType) == "" {
		return "未声明"
	}
	mediaType, _, _ := mime.ParseMediaType(mimeType)
	switch {
	case mediaType == "":
		return "无法解析"
	case len(mediaType) > modelMediaTypeLimit:
		return mediaType[:modelMediaTypeLimit] + "…"
	}
	return mediaType
}

// modelMediaNoteTypes 为日志里最多分别列出的媒体类型数，其余合计
const modelMediaNoteTypes = 6

// modelMediaDroppedNote 返回去掉模型历史里的内联媒体时写进该请求管理日志的一行（WARN）：去掉的个数与各类型的个数（按出现顺序），
// 不写媒体内容与客户端原文；没有去掉的时为空串
func modelMediaDroppedNote(dropped []string) string {
	if len(dropped) == 0 {
		return ""
	}
	var types []string
	counts := make(map[string]int)
	for _, label := range dropped {
		if counts[label] == 0 {
			types = append(types, label)
		}
		counts[label]++
	}
	shown := make([]string, 0, min(len(types), modelMediaNoteTypes)+1)
	for _, label := range types[:min(len(types), modelMediaNoteTypes)] {
		shown = append(shown, fmt.Sprintf("%s %d", label, counts[label]))
	}
	if rest := len(types) - modelMediaNoteTypes; rest > 0 {
		shown = append(shown, fmt.Sprintf("另 %d 种", rest))
	}
	return fmt.Sprintf("模型历史里有 %d 个上游不接受的内联媒体，已去掉、不发给上游（原样发送会被拒绝；带思考签名的留下签名，从本服务链接恢复的换回链接文本） | 类型=%s",
		len(dropped), strings.Join(shown, "、"))
}

package api

import (
	"bytes"
	"fmt"
	"mime"
	"slices"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 对话历史里模型生成过的 SVG（Nano Banana 3 的分层 SVG 等）改为 SVG 源码文字发回上游，模型能接着改（Gemini 原生与 OpenAI Chat 两个入口，以及
// Responses 里用了出图写法的请求，见 responses_image.go；Anthropic Messages、Interactions 与其他 Responses 请求照旧）。
//
// 客户端把上一轮的 SVG 带回来有三种写法：Gemini 原生 model 轮的 inlineData、Chat assistant 消息里结构化的 image_url data URI，以及
// assistant 正文（Gemini 原生为中转转成的 model 文本）里的 Markdown 图片 ![…](data:image/svg+xml;base64,…)。前两种解析时声明的类型
// 不是文本、内容却是文本，已按 text/plain 内联（attachmentMIME），原先在 Playground 上先上传 Drive 再引用；内容判不成文本的仍为
// image/svg+xml，由整理分轮的共用过滤去掉并写 WARN（model_media_filter.go）。Markdown 写法原先整段 Base64 当文字发回（assistantImageParts
// 不拆 SVG），输入 token 暴涨、模型也读不到源码。
//
// 现在两个入口在恢复本服务媒体链接之后（从链接恢复出的也算）、整理分轮之前（svgHistoryAsText），把模型轮内联数据形式的 SVG 换成一段
// ```svg 源码文字 part（带签名的保留签名），countTokens 同样换，计数与实际发送一致；Markdown 写法在解析时由 assistantImageParts 拆成同样的
// 文字 part（svgText 为真时）。换成文字 part 而不是上游原项目的 text/plain 内联块：内联块在 Playground 上要先上传 Drive，文字 part 不涉及上传。
// 是 SVG 的判断见 svgHistorySource：类型为 image/svg+xml 或 text/plain（attachmentMIME 改写出的就是它），内容是 SVG 源码（第一个元素
// 是 svg），且不超过 svgHistoryTextLimit。超过上限、不是 SVG（含声明为 SVG 而数据是 PNG 的、根元素不是 svg 的 XML 文档）一律不动，交给
// 之后的共用过滤照旧处理。用户消息与工具结果里的 SVG 不动。不改整理分轮的共用过滤（normalizeTurnSplits 五个生成入口与两个计数入口共用），
// 不改写的入口与请求发往上游的内容与原先相同

// svgHistoryTextLimit 为改成源码文字的 SVG 最多的字节数（约 6～8 万 token）；超过的不改，交给之后的共用过滤照旧处理
const svgHistoryTextLimit = 256 << 10

// svgHistorySource 判断内联数据是可以改成源码文字的 SVG：去掉参数的基础类型为 image/svg+xml 或 text/plain（声明为 SVG、内容是文本的
// 附件解析时已改成 text/plain，见 attachmentMIME），数据不超过 svgHistoryTextLimit、是合法的 UTF-8，去掉 BOM 与前后空白后以 <svg 或
// <?xml 开头且第一个元素是 svg（svgRootElement）。是时返回去掉 BOM 与前后空白的源码。attachmentMIME 已抹掉客户端声明的类型，只看开头
// 与正文含 <svg 的话，声明为 application/xml 等、根元素不是 svg 的 XML 文档（draw.io 的 mxfile、XHTML 等）也会被当成 SVG 改写
func svgHistorySource(mimeType string, data []byte) (string, bool) {
	if len(data) > svgHistoryTextLimit {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil || mediaType != "image/svg+xml" && mediaType != "text/plain" {
		return "", false
	}
	source := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\uFEFF")))
	if !bytes.HasPrefix(source, []byte("<svg")) && !bytes.HasPrefix(source, []byte("<?xml")) || !svgRootElement(source) ||
		!utf8.Valid(source) {
		return "", false
	}
	return string(source), true
}

// svgRootElement 判断源码的第一个元素是 svg：跳过开头的空白、XML 声明与处理指令（<?…?>）、注释（<!--…-->）与 DOCTYPE 后，开始标签为
// <svg 且后面紧跟空白、> 或 /。写不完整（声明、注释或 DOCTYPE 没有结束）的不算
func svgRootElement(source []byte) bool {
	rest := source
	for {
		rest = bytes.TrimLeft(rest, " \t\r\n")
		var end int
		switch {
		case bytes.HasPrefix(rest, []byte("<?")):
			end = bytes.Index(rest, []byte("?>"))
			if end >= 0 {
				end += len("?>")
			}
		case bytes.HasPrefix(rest, []byte("<!--")):
			end = bytes.Index(rest[len("<!--"):], []byte("-->"))
			if end >= 0 {
				end += len("<!--") + len("-->")
			}
		case len(rest) >= len("<!DOCTYPE") && bytes.EqualFold(rest[:len("<!DOCTYPE")], []byte("<!DOCTYPE")):
			end = svgDoctypeEnd(rest)
		default:
			after, ok := bytes.CutPrefix(rest, []byte("<svg"))
			return ok && len(after) > 0 && bytes.IndexByte([]byte(" \t\r\n>/"), after[0]) >= 0
		}
		if end < 0 {
			return false
		}
		rest = rest[end:]
	}
}

// svgDoctypeEnd 返回 DOCTYPE 声明（rest 以 <!DOCTYPE 开头）结束之后的位置：引号里的与内部子集 […] 里的 > 不算结束，内部子集里的
// 注释整段跳过；没有结束时返回 -1
func svgDoctypeEnd(rest []byte) int {
	subset := false
	for index := len("<!DOCTYPE"); index < len(rest); index++ {
		switch char := rest[index]; {
		case char == '"' || char == '\'':
			end := bytes.IndexByte(rest[index+1:], char)
			if end < 0 {
				return -1
			}
			index += end + 1
		case subset && bytes.HasPrefix(rest[index:], []byte("<!--")):
			end := bytes.Index(rest[index+len("<!--"):], []byte("-->"))
			if end < 0 {
				return -1
			}
			index += len("<!--") + end + len("-->") - 1
		case char == '[':
			subset = true
		case char == ']':
			subset = false
		case char == '>' && !subset:
			return index + 1
		}
	}
	return -1
}

// svgHistoryFence 为 SVG 源码改成的文字的开头
const svgHistoryFence = "```svg\n"

// svgHistoryText 返回 SVG 源码改成的文字：```svg 围栏代码块
func svgHistoryText(source string) string {
	return svgHistoryFence + source + "\n```"
}

// svgHistoryPartSource 判断模型消息里的一个 part 是可以改成源码文字的 SVG 内联数据（含从本服务链接恢复出来的），是时返回源码；
// 思考与工具结果里取出的媒体不算
func svgHistoryPartSource(part aistudio.Part) (string, bool) {
	if part.InlineData == nil || part.Thought || part.FromToolResult {
		return "", false
	}
	return svgHistorySource(part.InlineData.MIME, part.InlineData.Data)
}

// svgMarkdownSource 判断 assistant 正文里 Markdown data URI 解出的内联数据是可以改成源码文字的 SVG（svgHistorySource）；svgText 为假时
// （Anthropic Messages 入口）一律不是，SVG 照旧留在原文本里
func svgMarkdownSource(part aistudio.Part, svgText bool) (string, bool) {
	if !svgText || part.InlineData == nil {
		return "", false
	}
	return svgHistorySource(part.InlineData.MIME, part.InlineData.Data)
}

// svgHistoryAsText 把模型消息（RoleAssistant）里内联数据形式的 SVG 换成源码文字 part（svgHistoryText，带思考签名的保留签名），返回改写后的
// 历史与改写的个数。没有要改的时原样返回传入的切片；改到的消息先复制 Parts 再改，不改动传入的切片与 part。用户消息、工具结果与不符合
// svgHistorySource 的不动
func svgHistoryAsText(contents []aistudio.Content) ([]aistudio.Content, int) {
	var result []aistudio.Content
	converted := 0
	for index, content := range contents {
		var parts []aistudio.Part
		if content.Role == aistudio.RoleAssistant {
			for partIndex, part := range content.Parts {
				source, ok := svgHistoryPartSource(part)
				if !ok {
					continue
				}
				if parts == nil {
					parts = slices.Clone(content.Parts)
				}
				parts[partIndex] = aistudio.Part{Text: svgHistoryText(source), ThoughtSignature: part.ThoughtSignature}
				converted++
			}
		}
		if parts == nil {
			if result != nil {
				result = append(result, content)
			}
			continue
		}
		if result == nil {
			result = make([]aistudio.Content, index, len(contents))
			copy(result, contents[:index])
		}
		content.Parts = parts
		result = append(result, content)
	}
	if result == nil {
		return contents, 0
	}
	return result, converted
}

// svgHistoryNote 返回把模型历史里的 SVG 改为源码文字时写进该请求管理日志的一行（INFO）
func svgHistoryNote(count int) string {
	return fmt.Sprintf("模型历史里有 %d 个 SVG 改为源码文字发送", count)
}

// convertSVGHistory 把请求里模型历史的 SVG 改为源码文字（svgHistoryAsText，用在哪些入口见文件开头），改了时写一行 INFO 请求说明
// （计数请求不写请求日志）
func convertSVGHistory(request *aistudio.GenerateRequest) {
	contents, converted := svgHistoryAsText(request.Contents)
	if converted == 0 {
		return
	}
	request.Contents = contents
	request.InfoNotes = append(request.InfoNotes, svgHistoryNote(converted))
}

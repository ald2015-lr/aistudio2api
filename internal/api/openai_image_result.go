package api

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Images（/v1/images/generations 与 /v1/images/edits）的生成结果：没有图片时按原因返回错误，n 大于 1 时依次生成再合并。
//
// 没有图片：以内容拦截类的原因结束，或正常结束却只有文字的，返回 400 content_policy_violation 并附上游的说明或模型的原话：官方说明只有文字的安全
// 拒绝，结束原因可能是 STOP；而 new-api、AI SDK 把 5xx 当成可以重试，返回 502 会让被拦的提示词反复生成。其余（没有给图片也没有文字、写到上限、
// 上游异常等）再试一次可能成功，仍为 502。目录里不是图片模型的都仍为 502。以上官方说明出自公开 API，AI Studio 网页协议是否一样没有证实
//
// n：上游一次只给一个候选（官方说明 NB3 的 candidateCount 只能为 1），所以由本服务依次发 n 次同样的请求。不并发：一个请求同时占几个账户会挤掉别的
// 请求，额度用完、过载时也多发几次。每次照常选号、排队、换号，图片按生成的顺序合并，用量相加。有几次没成功时：
//
//	第一次就没成功      与 n 为 1 时一样返回错误，不再生成：被拦的提示词不会再发 n-1 次
//	之后某一次没有图片  跳过这一次，接着生成余下的：同样的提示词已经出过图，这一张被拦、被拒绝多半只是这一次的结果
//	之后某一次出错      不再继续（额度用完、过载、超时、整条提示词被拦等，接着发多半还是一样）
//
// 后两种把已经生成的图片照常返回（200，data 比 n 少），运行日志写一行。不返回错误：那会丢掉已经用掉额度的图片，中转还会从头再生成 n 张
//
// 各次的图片在全部生成完之前都留在内存里，写响应时边编码边写（见 openAIImagesBody）

const (
	// openAIImageMaxCount 为 n 的上限：各次依次生成，耗时与响应体随 n 增加，再多容易超过客户端与中转的超时
	openAIImageMaxCount = 4
	// imageRefusalTextLimit 为错误说明里附的模型原话、上游说明最多的字数
	imageRefusalTextLimit = 500
	// imagePartialErrorLimit 为 imagePartialNote 里一次失败的原因最多写的字数
	imagePartialErrorLimit = 300
	// openAIImageWriteBytes 为写响应时每次写给客户端的字节数
	openAIImageWriteBytes = 64 << 10
)

// 写进日志的说明（docs/logging.md “API 请求”一节）
const (
	// imageCountInfo 为 n 大于 1 时每次生成各写一行的请求说明（INFO），接 n 与第几次
	imageCountInfo = "图片 n=%d，依次生成后合并成一个响应：第 %d 次"
	// imagePartialNote 为 n 次生成没有全部成功时写进运行日志与排查记录的说明（WARN），后面接 n 与各次的原因
	imagePartialNote = "图片 n 次生成没有全部成功，已生成的照常返回（响应的 data 比 n 少）"
)

// openAIImage 为响应 data 里的一张图片，prompt 为同一次生成里模型写的文字（revised_prompt）
type openAIImage struct {
	aistudio.Media
	prompt string
}

// openAIImageResult 为各次生成合并的结果：usages 为各次的用量（没有图片的也算），missingSVG 为要求了 SVG、有一次的回复里却没有
type openAIImageResult struct {
	images     []openAIImage
	usages     []*aistudio.Usage
	missingSVG bool
}

// generateOpenAIImages 依次生成 count 次再合并（规则见文件开头），convert 为要在本机转换的输出格式（没有时为 nil），imageModel 为假表示目录里
// 这不是图片模型。一张图片都没有时返回错误
func (s *server) generateOpenAIImages(
	ctx context.Context, request aistudio.GenerateRequest, count int, convert *outputImageFormat, imageModel bool,
) (openAIImageResult, error) {
	var merged openAIImageResult
	var failures []string
	svg := openAIImageSVGRequested(request)
	for round := 1; round <= count; round++ {
		roundCtx, current := ctx, request
		var record *accessLogMetadata
		if round > 1 {
			// 协议层整理请求的说明第一次已经写过
			current.Notes, current.InfoNotes = nil, nil
			roundCtx, record = childAccessLog(ctx)
		}
		if count > 1 {
			current.InfoNotes = append(slices.Clone(current.InfoNotes), fmt.Sprintf(imageCountInfo, count, round))
		}
		images, usage, err := s.generateOpenAIImage(roundCtx, current, convert, imageModel)
		if record != nil {
			accessLogOf(ctx).absorb(record, err == nil)
		}
		if usage != nil {
			merged.usages = append(merged.usages, usage)
		}
		if err == nil {
			merged.missingSVG = merged.missingSVG || svg && !slices.ContainsFunc(images, openAIImage.svg)
			merged.images = append(merged.images, images...)
			continue
		}
		if round == 1 || ctx.Err() != nil {
			return openAIImageResult{}, err
		}
		var missing *openAIImageMissingError
		if !errors.As(err, &missing) {
			failures = append(failures, fmt.Sprintf("第 %d 次出错，不再继续: %s", round, clippedText(err.Error(), imagePartialErrorLimit)))
			break
		}
		failures = append(failures, fmt.Sprintf("第 %d 次%s", round, missing.Error()))
	}
	if len(failures) > 0 {
		reportImageNote(ctx, fmt.Sprintf("%s | n=%d | %s", imagePartialNote, count, strings.Join(failures, " | ")))
	}
	if svg {
		// 官方说明分层 SVG 的回复先 SVG、后 PNG 预览，网页协议的顺序没有证实；只读前几张图片的客户端据此拿到 SVG
		slices.SortStableFunc(merged.images, func(a, b openAIImage) int {
			switch {
			case a.svg() == b.svg():
				return 0
			case a.svg():
				return -1
			}
			return 1
		})
	}
	return merged, nil
}

// generateOpenAIImage 生成一次，返回其中的图片与上游的用量（没有时为 nil）；没有图片时返回 *openAIImageMissingError
func (s *server) generateOpenAIImage(
	ctx context.Context, request aistudio.GenerateRequest, convert *outputImageFormat, imageModel bool,
) ([]openAIImage, *aistudio.Usage, error) {
	events, err := s.service.Generate(ctx, request)
	if err != nil {
		return nil, nil, err
	}
	// 客户端要求了输出格式（NB3）时在本机转换图片（见 image_convert.go）；没要求时原样返回同一个 channel
	events = convertImageEvents(ctx, events, convert)
	// NB3 输出图片的思考签名在本进程登记，客户端之后在聊天接口里接着改这张图时还原（见 image_signature.go）；其他模型原样返回同一个 channel
	events = s.rememberImageSignatures(ctx, events, s.imageSignatureScope(ctx, request.Model))
	result, err := consumeEvents(ctx, events, nil)
	if err != nil {
		return nil, result.usage, err
	}
	var images []openAIImage
	for _, media := range result.media {
		if strings.HasPrefix(media.MIME, "image/") && len(media.Data) > 0 {
			images = append(images, openAIImage{Media: media, prompt: result.text.String()})
		}
	}
	if len(images) == 0 {
		return nil, result.usage, newOpenAIImageMissingError(&result, imageModel)
	}
	return images, result.usage, nil
}

// svg 判断这张图片是 SVG
func (picture openAIImage) svg() bool {
	return svgMedia(picture.Media)
}

// openAIImageMissingError 为上游结束了生成却没有给图片（规则见文件开头）
type openAIImageMissingError struct {
	// reason 为上游的结束原因（规范小写名）
	reason string
	// blocked 为以内容拦截类的原因结束，refused 为正常结束而只有文字；都为假时按 502 返回
	blocked, refused bool
	// explanation 为内容拦截时上游的结束说明，text 为模型写的文字，都已去掉中转的自动禁用关键词并截断（见 aistudio.RelaySafeText），只写进对外的
	// 说明；textRunes 为文字原来的字数，写进日志
	explanation, text string
	textRunes         int
}

func newOpenAIImageMissingError(result *generationResult, imageModel bool) *openAIImageMissingError {
	text := strings.TrimSpace(result.text.String())
	missing := &openAIImageMissingError{reason: strings.ToLower(strings.TrimSpace(result.finishReason)), textRunes: utf8.RuneCountInString(text)}
	if !imageModel {
		return missing
	}
	missing.text = aistudio.RelaySafeText(text, imageRefusalTextLimit)
	switch missing.blocked = finishFiltered(missing.reason); {
	case missing.blocked:
		missing.explanation = aistudio.RelaySafeText(cleanUpstreamMessage(upstreamFinishMessage(result.events)), imageRefusalTextLimit)
	case missing.reason == "", missing.reason == "stop", missing.reason == "no_image":
		// no_image 为上游自己标明没有出图（NO_IMAGE）：带着文字时才看得出是拒绝，没有时再试一次可能出图
		missing.refused = text != ""
	}
	return missing
}

// Error 返回写进日志的说明，模型写的文字只记字数
func (missing *openAIImageMissingError) Error() string {
	message := "上游没有给图片（结束原因 " + firstNonEmpty(missing.reason, "stop") + "）"
	if missing.textRunes > 0 {
		message += fmt.Sprintf("，模型写了 %d 字", missing.textRunes)
	}
	return message
}

// HTTPStatus 返回对外的状态码
func (missing *openAIImageMissingError) HTTPStatus() int {
	return missing.publicError().Status
}

// publicError 返回对客户端的错误：内容拦截写明结束原因并附上游的说明（没有时为模型的原话），只有文字时附模型的原话
func (missing *openAIImageMissingError) publicError() publicError {
	public := publicError{Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT", Kind: publicKindBlocked}
	switch {
	case missing.blocked:
		name := geminiFinishReason(missing.reason)
		public.Message = imageBlockedDescriptions[name] + " (finishReason: " + name + ")"
		switch {
		case missing.explanation != "":
			public.Message += " " + missing.explanation
		case missing.text != "":
			public.Message += " The model replied: " + missing.text
		}
	case missing.refused:
		public.Message = "The model replied with text instead of an image."
		if missing.text != "" {
			public.Message = "The model replied with text instead of an image: " + missing.text
		}
	default:
		public = publicError{Status: http.StatusBadGateway, RPC: "INTERNAL", Message: "The model did not return an image"}
		if missing.reason != "" && missing.reason != "stop" {
			public.Message += ": finish reason " + missing.reason
		}
	}
	return public
}

// imageBlockedDescriptions 为内容拦截类结束原因（见 finishFiltered）的说明，句式照 blockReasonDescriptions。官方对 FinishReason 的说明里有
// forbidden、violations 这些中转据以自动禁用渠道的单词，所以不照抄
var imageBlockedDescriptions = map[string]string{
	"SAFETY":                   "The response was blocked due to safety reasons.",
	"RECITATION":               "The response was blocked due to recitation reasons.",
	"BLOCKLIST":                "The response was blocked due to the terms which are included from the terminology blocklist.",
	"PROHIBITED_CONTENT":       "The response was blocked due to prohibited content.",
	"SPII":                     "The response was blocked because it may contain sensitive personally identifiable information.",
	"IMAGE_SAFETY":             "The generated image was blocked due to safety reasons.",
	"IMAGE_PROHIBITED_CONTENT": "The generated image was blocked due to prohibited content.",
	"IMAGE_RECITATION":         "The generated image was blocked due to recitation reasons.",
}

// openAIImagesModel 判断请求的模型能不能按图片模型处理：目录里列出、却不是图片模型的（见 imageReplyModel）为假；目录取不到或查不到时为真
func (s *server) openAIImagesModel(ctx context.Context, name string) bool {
	model, _, ok := s.openAICatalogModel(ctx, name)
	return !ok || imageReplyModel(model)
}

// openAIImagesBody 为 OpenAI Images 的响应：b64、url 为每张图片带哪种写法（至少一种），outputFormat 为空、usage 为 nil 时不带这一项
type openAIImagesBody struct {
	created      int64
	images       []openAIImage
	b64, url     bool
	outputFormat string
	usage        map[string]any
}

// write 边编码边写出响应，写完一张图就放掉它的内容；写出的字节与把整个响应交给 json.Encoder（见 writeJSON）相同：键按字母排列，末尾有换行。
// 不先拼好再写：每张图要编码两份（b64_json 与 url）、再整个编码成一块 JSON，要占图片大小约 8 倍的内存，n 张图又是 n 倍，而 4K、8K 的 PNG 一张就有
// 几十到一百多 MB。客户端断开时停下
func (body *openAIImagesBody) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	out := bufio.NewWriterSize(w, openAIImageWriteBytes)
	// 与 json.Encoder 一样转义（Base64 用到的字符都不用转义）；bufio 出错之后的写入都直接返回同一个错误，只在写图片内容时看
	text := func(value any) []byte {
		encoded, _ := json.Marshal(value)
		return encoded
	}
	content := func(data []byte) error {
		encoder := base64.NewEncoder(base64.StdEncoding, out)
		if _, err := encoder.Write(data); err != nil {
			return err
		}
		if err := encoder.Close(); err != nil {
			return err
		}
		return out.WriteByte('"')
	}
	fmt.Fprintf(out, `{"created":%d,"data":[`, body.created)
	for index := range body.images {
		picture, separator := &body.images[index], "{"
		if index > 0 {
			separator = ",{"
		}
		if body.b64 {
			fmt.Fprintf(out, `%s"b64_json":"`, separator)
			if content(picture.Data) != nil {
				return
			}
			separator = ","
		}
		if picture.prompt != "" {
			fmt.Fprintf(out, `%s"revised_prompt":%s`, separator, text(picture.prompt))
			separator = ","
		}
		if body.url {
			prefix := text("data:" + picture.MIME + ";base64,")
			fmt.Fprintf(out, `%s"url":%s`, separator, prefix[:len(prefix)-1])
			if content(picture.Data) != nil {
				return
			}
		}
		_ = out.WriteByte('}')
		picture.Data = nil
	}
	_ = out.WriteByte(']')
	if body.outputFormat != "" {
		fmt.Fprintf(out, `,"output_format":%s`, text(body.outputFormat))
	}
	if body.usage != nil {
		fmt.Fprintf(out, `,"usage":%s`, text(body.usage))
	}
	_, _ = out.WriteString("}\n")
	_ = out.Flush()
}

// reportImageNote 把事件读完之后才知道的说明写进排查记录与运行日志（WARN，带请求 ID）：这时不能再写请求说明；请求照常成功，不写请求日志的错误列
// （那会按失败记）
func reportImageNote(ctx context.Context, note string) {
	requestID := ""
	if metadata := accessLogOf(ctx); metadata != nil {
		requestID = metadata.id()
	}
	aistudio.TraceFromContext(ctx).Note(note)
	slog.Warn(note, "request_id", requestID)
}

// clippedText 把一段话截到最多 limit 个字
func clippedText(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}

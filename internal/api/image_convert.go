package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"log/slog"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 本机图片格式转换：只对 NB3 范围、客户端明确要求了输出格式（Gemini 的 outputMimeType、imageOutputOptions、responseFormat.image.mimeType，
// Interactions 的 response_format.mime_type，Chat 的 image_config.output_format、output_compression，OpenAI Images 与 Responses 的
// image_generation 工具的 output_format、output_compression，见 image_options.go、interaction_image.go、openai_images.go、responses_image.go）
// 的请求，把模型输出的图片转成要求的 PNG 或 JPEG。
// 只用 Go 标准库（image/png、image/jpeg、image/draw），不引入第三方库：不编码 webp（协议层已按不转换处理），解码用 image.Decode 认得的格式
// （PNG、JPEG，以及本进程里已注册的 GIF；webp 等解不出的按转码失败原样返回），不缩放、不裁切。SVG 与不是图片的媒体原样；转换失败或超过
// 像素上限时这一张原样返回，写进该请求的请求日志（error 列；客户端照常收到 200，这一行请求日志与用量账本按失败记）、排查记录与运行日志
// （事件已开始返回，不能再写请求说明，与媒体保存失败的先例相同，见 mediaOutput.link）

// imageConvertConcurrency 为整个进程同时转换的图片张数上限（不是配置项，图片编辑的遮罩转换也占用，见 editMaskPNG）：一张 4K（4096×4096）图 PNG 转 JPEG 约占 70 MB、约 1 秒，
// JPEG 转 PNG 约占 130 MB（解出的 YCbCr 再换成 RGBA，加上编码输出）、约 1.5 秒，两张同时最多约 260 MB（耗时为 4 核机器上的实测）
const imageConvertConcurrency = 2

var (
	// imageConvertMaxPixels 为本机转换的像素上限（宽×高）：超过的原样返回。测试里换成小值
	imageConvertMaxPixels int64 = 20_000_000
	// imageConvertSlots 为同时转换的名额（整个进程共用）。测试里换成气泡里建的 channel
	imageConvertSlots = make(chan struct{}, imageConvertConcurrency)
	// imageTranscode 解码并编码一张图片（见 transcodeImage）。测试里换成可以挂住的函数，核对并发上限
	imageTranscode = transcodeImage
)

// convertImageEvents 按客户端要求的输出格式转换事件流里的图片：format 为 nil（没要求格式、不在 NB3 范围或不转换，绝大多数请求）时原样返回
// 同一个 channel（零开销、逐字节不变）；否则起一个过滤 goroutine，只转换带内容的图片媒体事件（不含 SVG），其余事件原样按顺序转发。
// 转换在交付这张图片之前完成，会推迟这一个事件（流式入口因此按首个事件没到处理，见 handleGeminiGenerate）
func convertImageEvents(ctx context.Context, events <-chan aistudio.Event, format *outputImageFormat) <-chan aistudio.Event {
	return convertImageEventsKeeping(ctx, events, format, nil)
}

// convertedImages 按顺序记下一次回复里各张图片（convertibleImage 的事件）在转换格式之前的内容。续接状态由本服务保存的入口（Interactions、Responses）据此保存
// 模型原来的输出：PNG 往往比 JPEG 大几倍，存转换后的图更容易超过续接状态落盘的上限；转成 JPEG 的图再作为下一轮的底图则多一次有损压缩
type convertedImages struct {
	originals []*aistudio.Media
}

// restore 返回把各张图片换回转换之前内容的事件，不改传入的切片；没有记下图片（没有转换、为 nil）时原样返回。事件读完（channel 关闭）之后才能调用
func (images *convertedImages) restore(events []aistudio.Event) []aistudio.Event {
	if images == nil || len(images.originals) == 0 {
		return events
	}
	restored := slices.Clone(events)
	index := 0
	for position := range restored {
		if index < len(images.originals) && convertibleImage(restored[position]) {
			restored[position].Media = images.originals[index]
			index++
		}
	}
	return restored
}

// convertImageEventsKeeping 同 convertImageEvents，另把转换之前的图片记进 images（为 nil 时不记；format 为 nil 时没有转换，也不记）
func convertImageEventsKeeping(
	ctx context.Context, events <-chan aistudio.Event, format *outputImageFormat, images *convertedImages,
) <-chan aistudio.Event {
	if format == nil {
		return events
	}
	out := make(chan aistudio.Event, 16)
	go func() {
		defer close(out)
		defer recoverEventFilter(ctx, out, events, "转换图片格式")
		for event := range events {
			if ctx.Err() != nil {
				// 客户端已断开：不再转换、不再转发，继续读完上游，让生产方正常结束
				for range events {
				}
				return
			}
			if convertibleImage(event) {
				if images != nil {
					images.originals = append(images.originals, event.Media)
				}
				event = convertImageEvent(ctx, event, *format)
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

// convertibleImage 判断事件是带内容的图片媒体（image/*，不含 image/svg+xml）
func convertibleImage(event aistudio.Event) bool {
	if event.Kind != aistudio.EventMedia || event.Media == nil || len(event.Media.Data) == 0 {
		return false
	}
	mimeType := imageBaseMIME(event.Media.MIME)
	return strings.HasPrefix(mimeType, "image/") && mimeType != "image/svg+xml"
}

// imageBaseMIME 返回去掉参数、转小写的 MIME 类型
func imageBaseMIME(mimeType string) string {
	base, _, _ := strings.Cut(mimeType, ";")
	return strings.ToLower(strings.TrimSpace(base))
}

// convertImageEvent 按 format 转换一张图片：已是目标格式且（目标为 PNG、没给压缩质量，或 KeepFullQuality 时压缩质量为 100）时原样；只给了压缩
// 质量时只重新压缩 JPEG；宽×高超过 imageConvertMaxPixels 时原样并记下；客户端已断开（ctx 取消，开始前、等名额时或抢到名额时）原样、不记，不占用
// 转换；解码或编码失败原样并记下。转换后的事件换成新的 Media（不改上游给的那一份），MIME 为目标格式
func convertImageEvent(ctx context.Context, event aistudio.Event, format outputImageFormat) aistudio.Event {
	if ctx.Err() != nil {
		return event
	}
	media := event.Media
	source := imageBaseMIME(media.MIME)
	target := format.MIME
	if target == "" {
		// 只给了压缩质量：PNG 无损、webp 不编码，只有 JPEG 按它重新压缩
		if format.Compression == nil || source != "image/jpeg" {
			return event
		}
		target = "image/jpeg"
	}
	if source == target && (target == "image/png" || format.Compression == nil || format.KeepFullQuality && *format.Compression == 100) {
		return event
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(media.Data))
	if err != nil {
		reportImageConvert(ctx, "图片转码失败，本次按模型原样返回: "+fmt.Sprintf("读取 %s 的尺寸失败: %v", media.MIME, err))
		return event
	}
	if int64(config.Width)*int64(config.Height) > imageConvertMaxPixels {
		reportImageConvert(ctx, "图片超过本机转换像素上限，本次按模型原样返回")
		return event
	}
	select {
	case imageConvertSlots <- struct{}{}:
		// 名额空闲与 ctx 取消同时就绪时 select 随机选一路：抢到名额后再看一次，已断开就还回名额
		if ctx.Err() != nil {
			<-imageConvertSlots
			return event
		}
	case <-ctx.Done():
		return event
	}
	data, err := func() ([]byte, error) {
		defer func() { <-imageConvertSlots }()
		return imageTranscode(media.Data, target, format.Compression)
	}()
	if err != nil {
		reportImageConvert(ctx, "图片转码失败，本次按模型原样返回: "+err.Error())
		return event
	}
	converted := *media
	converted.MIME, converted.Data = target, data
	event.Media = &converted
	return event
}

// transcodeImage 把图片解码（image.Decode）后编码为 target（image/png 或 image/jpeg）。JPEG 的质量为 compression（0 按 1），没给时为
// jpeg.DefaultQuality；源图有不是完全不透明的像素时先画到白底再编 JPEG（JPEG 没有透明通道，直接编码透明处会变黑）。PNG 用标准库编码器的
// 最快压缩级别（png.BestSpeed）：4K 图编码约 1 秒，默认级别要约 5.7 秒；文件约大 40%，换来转换名额（整个进程只有 2 个）占用的时间短得多
func transcodeImage(data []byte, target string, compression *int) ([]byte, error) {
	decoded, kind, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("解码失败: %w", err)
	}
	var buffer bytes.Buffer
	switch target {
	case "image/jpeg":
		quality := jpeg.DefaultQuality
		if compression != nil {
			quality = max(*compression, 1)
		}
		err = jpeg.Encode(&buffer, opaqueImage(decoded), &jpeg.Options{Quality: quality})
	case "image/png":
		err = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buffer, rgbaImage(decoded))
	default:
		err = errors.New("不支持的目标格式")
	}
	if err != nil {
		return nil, fmt.Errorf("%s 编码为 %s 失败: %w", kind, target, err)
	}
	return buffer.Bytes(), nil
}

// opaqueImage 返回画到白底上的图片。带透明通道的 PNG 解出的 NRGBA（不论是否已经完全不透明，常见的是带透明通道而全不透明）就地画到白底
// （解出的这一份只在本次转换里用，完全不透明的像素不动），不再多占一份同样大的内存；画完每个像素都完全不透明，这时 NRGBA 与 RGBA 的字节相同，
// 按 RGBA 交给 JPEG 编码器（走它的快速路径，编码结果与按 NRGBA 编码相同）。其他类型已经完全不透明时原样返回，否则画到新的白底上
func opaqueImage(source image.Image) image.Image {
	if nrgba, ok := source.(*image.NRGBA); ok {
		flattenOnWhite(nrgba)
		return &image.RGBA{Pix: nrgba.Pix, Stride: nrgba.Stride, Rect: nrgba.Rect}
	}
	if opaque, ok := source.(interface{ Opaque() bool }); ok && opaque.Opaque() {
		return source
	}
	bounds := source.Bounds()
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, bounds, image.White, image.Point{}, draw.Src)
	draw.Draw(canvas, bounds, source, bounds.Min, draw.Over)
	return canvas
}

// flattenOnWhite 把 NRGBA 图片就地画到白底：每个像素按透明度与白色混合，透明度改为完全不透明
func flattenOnWhite(picture *image.NRGBA) {
	width := picture.Rect.Dx() * 4
	for y := 0; y < picture.Rect.Dy(); y++ {
		row := picture.Pix[y*picture.Stride : y*picture.Stride+width]
		for i := 0; i < len(row); i += 4 {
			alpha := uint32(row[i+3])
			if alpha == 0xff {
				continue
			}
			for c := range 3 {
				row[i+c] = uint8((uint32(row[i+c])*alpha + 0xff*(0xff-alpha) + 0x7f) / 0xff)
			}
			row[i+3] = 0xff
		}
	}
}

// rgbaImage 把 JPEG 解码出的 YCbCr、CMYK 图片换成 RGBA 再编 PNG（PNG 编码器逐像素处理这两种类型较慢）；其他类型原样
func rgbaImage(source image.Image) image.Image {
	switch source.(type) {
	case *image.YCbCr, *image.CMYK:
		bounds := source.Bounds()
		canvas := image.NewRGBA(bounds)
		draw.Draw(canvas, bounds, source, bounds.Min, draw.Src)
		return canvas
	}
	return source
}

// reportImageConvert 把一张图片没有转换的原因写进该请求的请求日志（error 列，已有错误时不覆盖）、排查记录与运行日志（WARN，带请求 ID）
func reportImageConvert(ctx context.Context, message string) {
	requestID := ""
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setErrorIfEmpty(message)
		requestID = metadata.id()
	}
	aistudio.TraceFromContext(ctx).Note(message)
	slog.Warn(message, "request_id", requestID)
}

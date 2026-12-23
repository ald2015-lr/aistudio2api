package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// Nano Banana 3（gemini-nano-banana-3，下称 NB3）适配之前、其他模型发往上游与返回客户端的内容的金样：文本模型 T、旧图片模型 I、默认 1K 的
// 图片模型 I1（field 91=1、分辨率列表含码 5）、没有输出上限的图片模型 I0、语音模型 S、Omni 模型 O 经 Gemini 原生（generateContent、
// streamGenerateContent、countTokens）与 OpenAI Chat（流式与非流式）× 各种图片参数写法 × 上游只回文字或回 PNG、JPEG、SVG 加 PNG 预览，
// 记下每次上游请求体、普通 RPC（CountTokens 等）的请求体、HTTP 状态码与客户端响应字节，与 testdata/image_v3_off_golden.json 逐字节比较。
// 不记请求日志：适配会给不在 NB3 范围的模型加“已忽略”之类的说明行，那是日志变化，不是发往上游的字节。
//
// 怎么做到“适配之前”：这个文件只用适配之前已有的接口；模型目录写成 ListModels 原文，编码层（PrimeAccountCatalog）与协议层（SetCatalog、
// replaceModelSnapshot）都用同一份原文的真实解析结果（不手写 Model），新旧代码各自按自己的解析器得到能力与选项。金样在适配之前的基线副本里用
// go test ./internal/app -run '^TestImageV3OffGolden$' -update 生成（同一组场景跑两遍、逐字节相同才写入），之后每一步原样比对，不再重新生成。
// -update 是包内共用的 flag，生成时必须用 -run 限定，否则会把包内其他金样一起重写。
//
// 有意不放进金样的（适配有意改变，各步单测覆盖）：I0 客户端没给最大输出的请求（适配之前本地报错，第 1 步改为不发最大输出）；Chat 顶层
// image_config 发给 I、I1（第 4 步生效）；对话历史里模型生成的 SVG（第 2 步）；grounding 带图片搜索的响应（第 8 步）

const imageV3OffGoldenFile = "image_v3_off_golden.json"

// 金样里的模型 ID（不用真实模型名）
const (
	imageV3GoldenText    = "golden-text"
	imageV3GoldenImage   = "golden-banana"
	imageV3GoldenImage1K = "golden-banana-one"
	imageV3GoldenNoLimit = "golden-banana-open"
	imageV3GoldenSpeech  = "golden-voice-tts"
	imageV3GoldenOmni    = "golden-omni"
)

// imageV3GoldenRow 返回金样的一行模型目录（补到 91 项，field 91 为下标 90）：codes 为能力码，limit 为输出上限（nil 为目录没有）；
// 不限访问模式、不是付费模型（免费账户能用）
func imageV3GoldenRow(id string, codes []int, limit any) []any {
	row := catalogTestRow(id, 0.7)
	row = append(row, make([]any, 91-len(row))...)
	row[6] = limit
	row[64] = codes
	row[77], row[82] = nil, nil
	return row
}

// imageV3GoldenCatalog 返回金样的 ListModels 原文：
//   - T：能力码 {1,9,10,12,13}，输出上限 8192；
//   - I：能力码 {21,47,49}，输出上限 32768，宽高比 [1,3]，分辨率 [1,2,3,4]（没有 field 91、码 102）；
//   - I1：同 I，另带 field 91=1，分辨率加上码 5；
//   - I0：能力码 {21,47,49}，没有输出上限、没有码 64、没有 field 91；
//   - S：能力码 {37}，输出上限 8192；
//   - O：能力码 {1,25,52,59}，field 79 为 [null,null,false,2]，带视频选项与思考等级
func imageV3GoldenCatalog(t testing.TB) string {
	t.Helper()
	text := imageV3GoldenRow(imageV3GoldenText, []int{1, 9, 10, 12, 13}, 8192)
	image := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	image[75], image[76] = []int{1, 3}, []int{1, 2, 3, 4}
	image1K := imageV3GoldenRow(imageV3GoldenImage1K, []int{21, 47, 49}, 32768)
	image1K[75], image1K[76], image1K[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 1
	noLimit := imageV3GoldenRow(imageV3GoldenNoLimit, []int{21, 47, 49}, nil)
	noLimit[75], noLimit[76] = []int{1, 3}, []int{1, 2, 3, 4}
	speech := imageV3GoldenRow(imageV3GoldenSpeech, []int{37}, 8192)
	omni := imageV3GoldenRow(imageV3GoldenOmni, []int{1, 25, 52, 59}, 65536)
	omni[70] = []any{nil, nil, nil, nil, []int{3, 2}, nil, nil, []int{3, 4, 5}, nil, []int{5, 1, 2, 3}, []int{4, 15, 1, 10}, []int{1}}
	omni[71] = []any{nil, nil, nil, nil, nil, 3, []int{1, 3}}
	omni[78] = []any{nil, nil, false, 2}
	omni[84] = []int{1, 2, 3, 4, 5}
	return catalogTestRaw(t, text, image, image1K, noLimit, speech, omni)
}

// imageV3GoldenTransport 为金样的普通 RPC 假上游：ListModels 返回金样目录，CountTokens 返回 7，其余返回 []；记下每次调用的方法与请求体
type imageV3GoldenTransport struct {
	catalog string
	mu      sync.Mutex
	calls   []string
}

func (transport *imageV3GoldenTransport) Do(_ context.Context, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	transport.mu.Lock()
	transport.calls = append(transport.calls, rpc.Method+" "+string(rpc.Body))
	transport.mu.Unlock()
	body := "[]"
	switch rpc.Method {
	case "ListModels":
		body = transport.catalog
	case "CountTokens":
		body = "[7]"
	}
	return &aistudio.RPCResponse{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}},
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

// sent 返回记下的调用（按内容排序：几个调用可能来自不同的协程）
func (transport *imageV3GoldenTransport) sent() []string {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	calls := append([]string(nil), transport.calls...)
	sort.Strings(calls)
	return calls
}

// imageV3GoldenClient 为金样的生成服务：Client 本身，另加“Drive 空间已满、附件改为内联发送”的内联附件上传（用户轮的参考图随生成请求
// 内联发送，与真实服务在没有 Drive 可用时相同；假上游不支持 Drive）
type imageV3GoldenClient struct {
	*aistudio.Client
}

func (imageV3GoldenClient) UploadInlineMediaToLease(
	_ context.Context, _ *aistudio.AccountLease, contents []aistudio.Content, _ *aistudio.TemporaryFileCopies,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	return contents, aistudio.NewDriveStorageFullCopiesForTest(), nil
}

// imageV3GoldenUpstream 为金样场景生成请求的假上游（autoToolsGoldenUpstream 等）
type imageV3GoldenUpstream interface {
	protected() aistudio.ProtectedTransport
}

// imageV3GoldenService 返回金样场景的生成服务：两个账号，编码层与协议层用同一份目录原文的解析结果
func imageV3GoldenService(t *testing.T, upstream imageV3GoldenUpstream, transport *imageV3GoldenTransport) *trackedService {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: transport, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := aistudio.ParseModelCatalogRaw([]byte(transport.catalog))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, imageV3GoldenClient{client}, 0, accounts...)
	service.setLongOutput(true, 300)
	// 与默认配置相同：给提示加随机后缀（REPEAT_PROMPT_NONCE，金样里归一为 <nonce>）
	service.repeatNonce.Store(true)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models, err := aistudio.ParseModels(strings.NewReader(transport.catalog))
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// imageV3GoldenPicture 返回测试里内存生成的 4×4 图片（PNG 或 JPEG）
func imageV3GoldenPicture(t testing.TB, format string) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 4 {
			picture.Set(x, y, color.RGBA{R: uint8(60 * x), G: uint8(60 * y), B: 128, A: 255})
		}
	}
	var buffer bytes.Buffer
	var err error
	if format == "jpeg" {
		err = jpeg.Encode(&buffer, picture, &jpeg.Options{Quality: 90})
	} else {
		err = png.Encode(&buffer, picture)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// imageV3GoldenSVG 为金样的一小段 SVG 源码
const imageV3GoldenSVG = `<svg width="4" height="4" viewBox="0 0 4 4"><rect width="4" height="4" fill="#33aa77"/></svg>`

// imageV3GoldenFrames 返回上游的帧：text 为只回文字，png、jpeg 为回一段图片，svg 为回 SVG 加 PNG 预览两段 inlineData
func imageV3GoldenFrames(t testing.TB) map[string]string {
	t.Helper()
	inline := func(mime string, data []byte) string {
		return `[null,null,["` + mime + `","` + base64.StdEncoding.EncodeToString(data) + `"]]`
	}
	frame := func(parts ...string) string {
		return `[[[[[` + strings.Join(parts, ",") + `],"model"]]]]`
	}
	pngData, jpegData := imageV3GoldenPicture(t, "png"), imageV3GoldenPicture(t, "jpeg")
	return map[string]string{
		"text": autoGoldenStream(autoGoldenText, autoGoldenStop),
		"png":  autoGoldenStream(frame(`[null,"这是图片"]`, inline("image/png", pngData)), autoGoldenStop),
		"jpeg": autoGoldenStream(frame(inline("image/jpeg", jpegData)), autoGoldenStop),
		"svg":  autoGoldenStream(frame(inline("image/svg+xml", []byte(imageV3GoldenSVG)), inline("image/png", pngData)), autoGoldenStop),
		// Omni 的 CreateInteractionStream：一段正文 delta 与最终 interaction（状态 3，带用量）
		"omni": `[[[null,null,null,null,null,null,null,null,null,null,[null,[["好的，这是回答。"]]]],` +
			`[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,` +
			`[[null,3,null,null,null,null,null,null,null,null,null,null,[4,null,null,null,6,null,null,null,null,10]]]]],[0]]`,
	}
}

// imageV3GoldenCase 为金样里的一次请求
type imageV3GoldenCase struct {
	key, path, body string
	streams         []string
}

// imageV3GoldenModel 为金样里的一个模型：images 为另跑三种图片帧场景，omni 为 Interaction 模型（只跑 Gemini 非流式与 Chat 非流式）
type imageV3GoldenModel struct {
	key, id      string
	images, omni bool
}

var imageV3GoldenModels = []imageV3GoldenModel{
	{key: "T", id: imageV3GoldenText, images: true},
	{key: "I", id: imageV3GoldenImage, images: true},
	{key: "I1", id: imageV3GoldenImage1K, images: true},
	{key: "I0", id: imageV3GoldenNoLimit},
	{key: "S", id: imageV3GoldenSpeech},
	{key: "O", id: imageV3GoldenOmni, omni: true},
}

// imageV3GoldenPrompt 为金样请求的提示
const imageV3GoldenPrompt = "画一只猫"

// imageV3GoldenGemini 返回 Gemini 原生请求体：extra 为 contents 之后的其余字段（含开头的逗号）
func imageV3GoldenGemini(extra string) string {
	return `{"contents":[{"role":"user","parts":[{"text":"` + imageV3GoldenPrompt + `"}]}]` + extra + `}`
}

// imageV3GoldenChat 返回 OpenAI Chat 请求体：extra 为 messages 之后的其余字段（含开头的逗号）
func imageV3GoldenChat(model string, stream bool, extra string) string {
	head := `{"model":"` + model + `",`
	if stream {
		head += `"stream":true,"stream_options":{"include_usage":true},`
	}
	return head + `"messages":[{"role":"user","content":"` + imageV3GoldenPrompt + `"}]` + extra + `}`
}

// imageV3GoldenVariant 为一种请求写法：gemini 为 Gemini 原生请求体（空为不跑 Gemini 入口），chat 为 Chat 请求体 messages 之后的字段
// （chatOn 为假时不跑 Chat 入口），images 为与三种图片帧组合，only 为只对这些模型跑（空为全部，I0 另见 imageV3GoldenCases）
type imageV3GoldenVariant struct {
	name   string
	gemini string
	chat   string
	chatOn bool
	images bool
	only   []string
}

func imageV3GoldenVariants(t testing.TB) []imageV3GoldenVariant {
	t.Helper()
	config := func(fields string) string { return imageV3GoldenGemini(`,"generationConfig":{` + fields + `}`) }
	reference := func(kind string) string {
		data := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
		return `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + data + `"},"imageMetadata":{"referenceType":"` +
			kind + `"}},{"text":"` + imageV3GoldenPrompt + `"}]}]}`
	}
	return []imageV3GoldenVariant{
		// 1：不带任何图片参数
		{name: "1 无图片参数", gemini: imageV3GoldenGemini(""), chatOn: true, images: true},
		// 2：Gemini imageConfig 的宽高比与尺寸
		{name: "2 imageConfig 16:9", gemini: config(`"imageConfig":{"aspectRatio":"16:9"}`)},
		{name: "2 imageConfig 4K", gemini: config(`"imageConfig":{"imageSize":"4K"}`)},
		{name: "2 imageConfig 1:1 2K", gemini: config(`"imageConfig":{"aspectRatio":"1:1","imageSize":"2K"}`)},
		{name: "2 imageConfig auto", gemini: config(`"imageConfig":{"imageSize":"auto"}`)},
		{name: "2 imageConfig auto 1:1", gemini: config(`"imageConfig":{"imageSize":"auto","aspectRatio":"1:1"}`)},
		{name: "2 imageConfig 8K", gemini: config(`"imageConfig":{"imageSize":"8K"}`)},
		{name: "2 imageConfig 空对象", gemini: config(`"imageConfig":{}`)},
		// 3：背景与任务（含非法值与非法类型）
		{name: "3 background TRANSPARENT", gemini: config(`"imageConfig":{"background":"TRANSPARENT"}`)},
		{name: "3 task UPSCALE", gemini: config(`"imageConfig":{"task":"UPSCALE"}`)},
		{name: "3 background PAINT task 7", gemini: config(`"imageConfig":{"background":"PAINT","task":7}`)},
		// 4：imageConfig 与 responseFormat.image 同时写（对象与数组两种写法）
		{name: "4 responseFormat 对象", gemini: config(`"imageConfig":{"aspectRatio":"16:9"},"responseFormat":{"image":{"aspectRatio":"1:1","background":"OPAQUE"}}`)},
		{name: "4 responseFormat 数组", gemini: config(`"imageConfig":{"aspectRatio":"16:9"},"responseFormat":[{"image":{"aspectRatio":"1:1","background":"OPAQUE"}}]`)},
		// 5：输出格式的各种写法（与图片帧组合）
		{name: "5 outputMimeType", images: true,
			gemini: config(`"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":300,"imageOutputOptions":{"mimeType":"IMAGE_WEBP"}}`)},
		{name: "5 responseFormat mimeType", images: true, gemini: config(`"responseFormat":{"image":{"mimeType":"IMAGE_GIF"}}`)},
		// 6：用户轮参考图带 imageMetadata.referenceType
		{name: "6 referenceType MASK", gemini: reference("MASK")},
		{name: "6 referenceType BOGUS", gemini: reference("BOGUS")},
		// 7：Chat 顶层 image_config（只对 T、S、O；I、I1 第 4 步起生效，属于预期变化）
		{name: "7 Chat image_config 全部字段", chatOn: true, only: []string{"T", "S", "O"},
			chat: `,"image_config":{"aspect_ratio":"16:9","image_size":"4K","background":"forbidden","task":"UPSCALE","output_format":"quota","output_compression":300}`},
		{name: "7 Chat image_config 类型错", chatOn: true, only: []string{"T", "S", "O"}, chat: `,"image_config":"x"`},
		// 10：snake_case 写法
		{name: "10 snake_case", gemini: imageV3GoldenGemini(`,"generation_config":{"image_config":{"aspect_ratio":"16:9","background":"TRANSPARENT","task":"UPSCALE"}}`)},
		// 11：客户端给了最大输出
		{name: "11 最大输出 1000", gemini: config(`"maxOutputTokens":1000`), chat: `,"max_tokens":1000`, chatOn: true},
	}
}

// imageV3GoldenCases 返回金样的全部请求：模型 × 入口 × 变体 × 上游返回，外加模型名带图片后缀与 countTokens 的几例。
// I0 只跑客户端给了最大输出的变体（其余在适配之前本地报错，适配有意改变）
func imageV3GoldenCases(t testing.TB) []imageV3GoldenCase {
	t.Helper()
	frames := imageV3GoldenFrames(t)
	var cases []imageV3GoldenCase
	add := func(key, path, body string, streams ...string) {
		cases = append(cases, imageV3GoldenCase{key: key, path: path, body: body, streams: streams})
	}
	geminiPath := func(model string, stream bool) string {
		if stream {
			return "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + model + ":generateContent"
	}
	for _, model := range imageV3GoldenModels {
		kinds := []string{"text"}
		if model.images {
			kinds = append(kinds, "png", "jpeg", "svg")
		}
		for _, variant := range imageV3GoldenVariants(t) {
			if model.key == "I0" && !strings.HasPrefix(variant.name, "11 ") {
				continue
			}
			if len(variant.only) > 0 && !slices.Contains(variant.only, model.key) {
				continue
			}
			variantKinds := []string{"text"}
			if variant.images {
				variantKinds = kinds
			}
			for _, kind := range variantKinds {
				stream := frames[kind]
				if model.omni {
					stream = frames["omni"]
				}
				prefix := model.key + "/" + variant.name + "/" + kind + "/"
				if variant.gemini != "" {
					add(prefix+"gemini", geminiPath(model.id, false), variant.gemini, stream)
					if !model.omni {
						add(prefix+"gemini-stream", geminiPath(model.id, true), variant.gemini, stream)
					}
				}
				if variant.chatOn {
					add(prefix+"chat", "/v1/chat/completions", imageV3GoldenChat(model.id, false, variant.chat), stream)
					if !model.omni {
						add(prefix+"chat-stream", "/v1/chat/completions", imageV3GoldenChat(model.id, true, variant.chat), stream)
					}
				}
			}
		}
		if model.key == "I0" {
			continue
		}
		// 9：Gemini countTokens 带变体 3 的写法（计数不编码 generationConfig）
		for _, fields := range []string{`{"background":"TRANSPARENT"}`, `{"task":"UPSCALE"}`, `{"background":"PAINT","task":7}`} {
			add(model.key+"/9 countTokens "+fields, "/v1beta/models/"+model.id+":countTokens",
				imageV3GoldenGemini(`,"generationConfig":{"imageConfig":`+fields+`}`))
		}
		add(model.key+"/9 countTokens generateContentRequest", "/v1beta/models/"+model.id+":countTokens",
			`{"generateContentRequest":{"model":"models/`+model.id+`","contents":[{"role":"user","parts":[{"text":"`+imageV3GoldenPrompt+
				`"}]}],"generationConfig":{"imageConfig":{"background":"TRANSPARENT","imageSize":"auto"}}}}`)
	}
	// 8：模型名带图片后缀
	for _, name := range []string{imageV3GoldenImage + "-4k", imageV3GoldenImage + "-16x9", imageV3GoldenText + "-2k"} {
		prefix := "8 后缀 " + name + "/"
		add(prefix+"gemini", geminiPath(name, false), imageV3GoldenGemini(""), frames["text"])
		add(prefix+"gemini-stream", geminiPath(name, true), imageV3GoldenGemini(""), frames["text"])
		add(prefix+"chat", "/v1/chat/completions", imageV3GoldenChat(name, false, ""), frames["text"])
		add(prefix+"chat-stream", "/v1/chat/completions", imageV3GoldenChat(name, true, ""), frames["text"])
	}
	return cases
}

// imageV3GoldenRecord 为一次请求记下的内容
type imageV3GoldenRecord struct {
	Upstream []string `json:"upstream"`
	RPC      []string `json:"rpc,omitempty"`
	Status   int      `json:"status"`
	Response string   `json:"response"`
}

// imageV3GoldenNormalize 把随运行变化的部分换成占位符（随机后缀、ID、时间戳、签名；与 auto_tools_off 相同的规则，不含日志用的时长与时刻）
func imageV3GoldenNormalize(text string) string {
	text = autoGoldenNoncePattern.ReplaceAllString(text, "<nonce>")
	text = autoGoldenIDPattern.ReplaceAllString(text, "<id>")
	text = autoGoldenTimePattern.ReplaceAllString(text, `"$1":"<time>"`)
	return autoGoldenSecretPattern.ReplaceAllString(text, `"$1":"<sealed>"`)
}

// imageV3GoldenRun 跑一次请求，返回记下的内容
func imageV3GoldenRun(t *testing.T, catalog string, test imageV3GoldenCase) imageV3GoldenRecord {
	t.Helper()
	upstream := &autoToolsGoldenUpstream{streams: test.streams}
	transport := &imageV3GoldenTransport{catalog: catalog}
	service := imageV3GoldenService(t, upstream, transport)
	admin := &accessLogCapture{}
	recorder, _ := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, test.path, test.body)
	// 等请求在服务里结束（流式响应写完后服务里的收尾可能稍晚）
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		service.requests.mu.Lock()
		finished := len(service.requests.active) == 0
		service.requests.mu.Unlock()
		if finished {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	record := imageV3GoldenRecord{Status: recorder.Code, Response: imageV3GoldenNormalize(recorder.Body.String())}
	for _, body := range upstream.sent() {
		record.Upstream = append(record.Upstream, imageV3GoldenNormalize(body))
	}
	for _, call := range transport.sent() {
		record.RPC = append(record.RPC, imageV3GoldenNormalize(call))
	}
	return record
}

// imageV3OffGoldenRecords 跑完金样的全部请求，返回按键排序的 JSON
func imageV3OffGoldenRecords(t *testing.T) []byte {
	t.Helper()
	catalog := imageV3GoldenCatalog(t)
	records := make(map[string]imageV3GoldenRecord)
	var keys []string
	for _, test := range imageV3GoldenCases(t) {
		if _, exists := records[test.key]; exists {
			t.Fatalf("金样的键重复：%s", test.key)
		}
		records[test.key] = imageV3GoldenRun(t, catalog, test)
		keys = append(keys, test.key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	builder.WriteString("{\n")
	for index, key := range keys {
		encodedKey, _ := json.Marshal(key)
		encoded, err := json.MarshalIndent(records[key], "  ", "  ")
		if err != nil {
			t.Fatal(err)
		}
		builder.WriteString("  " + string(encodedKey) + ": " + string(encoded))
		if index < len(keys)-1 {
			builder.WriteString(",")
		}
		builder.WriteString("\n")
	}
	builder.WriteString("}\n")
	return []byte(builder.String())
}

// TestImageV3OffGolden 见文件开头
func TestImageV3OffGolden(t *testing.T) {
	got := imageV3OffGoldenRecords(t)
	path := filepath.Join("testdata", imageV3OffGoldenFile)
	if *updateGolden {
		again := imageV3OffGoldenRecords(t)
		if diff := autoGoldenDiff(got, again); diff != "" || string(got) != string(again) {
			t.Fatalf("同一组场景跑两遍结果不同，不能写入金样：%s", diff)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("不在 NB3 范围的模型与适配之前不同：%s", autoGoldenDiff(want, got))
	}
}

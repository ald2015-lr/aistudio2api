package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type geminiRequest struct {
	Contents          []geminiContent `json:"contents"`
	SystemInstruction *geminiContent  `json:"systemInstruction"`
	// GenerationConfig 由 normalizeVariants 从 GenerationConfigRaw 解码：里面可以混用 snake_case 键名，见 gemini_config_keys.go
	GenerationConfig    geminiGenerationConfig `json:"-"`
	GenerationConfigRaw json.RawMessage        `json:"generationConfig"`
	Tools               []geminiToolGroup      `json:"tools"`
	ToolConfig          geminiToolConfig       `json:"toolConfig"`
	// SafetySettings 的名称原样交给协议核心，无法识别的类别或阈值在选号前跳过并记 WARN
	SafetySettings []aistudio.SafetySetting `json:"safetySettings"`
	// 兼容写法：snake_case 字段名（Gemini 官方文档的 curl 示例就用 system_instruction，官方接口两种写法都接受），
	// 以及 countTokens 的 generateContentRequest 包装
	SystemInstructionSnake *geminiContent           `json:"system_instruction"`
	GenerationConfigSnake  json.RawMessage          `json:"generation_config"`
	ToolConfigSnake        json.RawMessage          `json:"tool_config"`
	SafetySettingsSnake    []aistudio.SafetySetting `json:"safety_settings"`
	GenerateContentRequest *geminiRequest           `json:"generateContentRequest"`
	// requests 为批量写法（{"requests": [{...}]}），content 为单数写法；只支持一条请求
	Requests []geminiRequest `json:"requests"`
	Content  *geminiContent  `json:"content"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

type geminiBlobPart struct {
	MIMEType      string `json:"mimeType"`
	MIMETypeSnake string `json:"mime_type"`
	Data          string `json:"data"`
}

func (b *geminiBlobPart) MIME() string {
	if b == nil {
		return ""
	}
	if b.MIMEType != "" {
		return b.MIMEType
	}
	return b.MIMETypeSnake
}

type geminiFilePart struct {
	MIMEType      string `json:"mimeType"`
	MIMETypeSnake string `json:"mime_type"`
	FileURI       string `json:"fileUri"`
	FileURISnake  string `json:"file_uri"`
	DisplayName   string `json:"displayName"`
}

func (f *geminiFilePart) MIME() string {
	if f == nil {
		return ""
	}
	if f.MIMEType != "" {
		return f.MIMEType
	}
	return f.MIMETypeSnake
}

func (f *geminiFilePart) URI() string {
	if f == nil {
		return ""
	}
	if f.FileURI != "" {
		return f.FileURI
	}
	return f.FileURISnake
}

type geminiPart struct {
	Text             *string         `json:"text"`
	Thought          bool            `json:"thought"`
	ThoughtSignature string          `json:"thoughtSignature"`
	InlineData       *geminiBlobPart `json:"inlineData"`
	InlineDataSnake  *geminiBlobPart `json:"inline_data"`
	FileData         *geminiFilePart `json:"fileData"`
	FileDataSnake    *geminiFilePart `json:"file_data"`
	FunctionCall     *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response"`
		// Parts 为函数结果附带的媒体（官方 FunctionResponsePart：inlineData 或 fileData）
		Parts []geminiPart `json:"parts"`
	} `json:"functionResponse"`
	ExecutableCode *struct {
		Language string `json:"language"`
		Code     string `json:"code"`
	} `json:"executableCode"`
	CodeExecutionResult *struct {
		Outcome string `json:"outcome"`
		Output  string `json:"output"`
		Error   string `json:"error"`
	} `json:"codeExecutionResult"`
	SpeechMetadata      *aistudio.SpeechMetadata `json:"speechMetadata"`
	SpeechMetadataSnake *aistudio.SpeechMetadata `json:"speech_metadata"`
	// ImageMetadata 为图片的参考图角色 {referenceType}（Nano Banana 3，见 imageReferenceType 与 applyImageReferences）：按原文收下，
	// 写成任何值都不因类型报错（与没有这个字段时相同），只对 NB3 范围校验
	ImageMetadata      json.RawMessage `json:"imageMetadata"`
	ImageMetadataSnake json.RawMessage `json:"image_metadata"`
}

func (p geminiPart) speechMetadata() *aistudio.SpeechMetadata {
	metadata := p.SpeechMetadata
	if metadata == nil {
		metadata = p.SpeechMetadataSnake
	}
	if metadata == nil || strings.TrimSpace(metadata.Speaker) == "" && strings.TrimSpace(metadata.Style) == "" {
		return nil
	}
	return &aistudio.SpeechMetadata{Speaker: strings.TrimSpace(metadata.Speaker), Style: strings.TrimSpace(metadata.Style)}
}

func (p geminiPart) inline() *geminiBlobPart {
	if p.InlineData != nil {
		return p.InlineData
	}
	return p.InlineDataSnake
}

func (p geminiPart) file() *geminiFilePart {
	if p.FileData != nil {
		return p.FileData
	}
	return p.FileDataSnake
}

type geminiGenerationConfig struct {
	Temperature         *float64                   `json:"temperature"`
	TopP                *float64                   `json:"topP"`
	TopK                *int                       `json:"topK"`
	CandidateCount      *int64                     `json:"candidateCount"`
	MaxOutputTokens     *int64                     `json:"maxOutputTokens"`
	StopSequences       []string                   `json:"stopSequences"`
	ResponseMIMEType    string                     `json:"responseMimeType"`
	ResponseSchema      json.RawMessage            `json:"responseSchema"`
	ResponseJSONSchema  json.RawMessage            `json:"responseJsonSchema"`
	ResponseFormat      geminiResponseFormats      `json:"responseFormat"`
	ResponseModalities  []string                   `json:"responseModalities"`
	ImageConfig         *geminiImageConfig         `json:"imageConfig"`
	VideoConfig         *geminiVideoConfig         `json:"videoConfig"`
	SpeechConfig        *geminiSpeechConfig        `json:"speechConfig"`
	TranscriptionConfig *geminiTranscriptionConfig `json:"transcriptionConfig"`
	Seed                *int64                     `json:"seed"`
	MediaResolution     string                     `json:"mediaResolution"`
	ThinkingConfig      *struct {
		ThinkingBudget  *int64 `json:"thinkingBudget"`
		ThinkingLevel   string `json:"thinkingLevel"`
		IncludeThoughts *bool  `json:"includeThoughts"`
	} `json:"thinkingConfig"`
}

type geminiTranscriptionConfig struct {
	LanguageCodes      []string `json:"languageCodes"`
	CustomVocabulary   []string `json:"customVocabulary"`
	WordTimestamps     *bool    `json:"wordTimestamps"`
	SpeakerLabels      *bool    `json:"speakerLabels"`
	SmartTranscription bool     `json:"smartTranscription"`
}

// geminiImageConfig 为 generationConfig.imageConfig，也用于 generationConfig.responseFormat 的 image（宽高比与尺寸整个替换 imageConfig 的；
// 那里的 task、outputMimeType、outputCompressionQuality、imageOutputOptions 不读，imageConfig 里的 mimeType 也不读）。两处共用这一个类型：
// 写成非对象时解码报错的文案带类型名，换类型会让所有模型的 400 文案变样
type geminiImageConfig struct {
	AspectRatio string `json:"aspectRatio"`
	ImageSize   string `json:"imageSize"`
	// Background、Task 为 NB3 范围的背景与任务，OutputMIMEType、OutputCompressionQuality、ImageOutputOptions（imageConfig 里）与
	// MIMEType（responseFormat.image 里）为 NB3 范围在本机转换的输出格式（见 image_options.go）：按原文收下，只在合并目录判为 NB3 范围时
	// 解析与校验，其他模型写了类型不对的值也不报错（与原先忽略未知字段相同）
	Background               json.RawMessage `json:"background"`
	Task                     json.RawMessage `json:"task"`
	OutputMIMEType           json.RawMessage `json:"outputMimeType"`
	OutputCompressionQuality json.RawMessage `json:"outputCompressionQuality"`
	ImageOutputOptions       json.RawMessage `json:"imageOutputOptions"`
	MIMEType                 json.RawMessage `json:"mimeType"`
}

// geminiVideoConfig 为 generationConfig.videoConfig 扩展字段：task 取 Interactions API video_config.task 的取值，
// 其余几项与 responseFormat.video 相同，同时出现时以这里为准；帧率另接受官方 Gemini SDK 视频配置的字段名 fps
type geminiVideoConfig struct {
	Task            string         `json:"task"`
	AspectRatio     string         `json:"aspectRatio"`
	DurationSeconds videoSeconds   `json:"durationSeconds"`
	Duration        videoSeconds   `json:"duration"`
	Resolution      string         `json:"resolution"`
	FrameRate       videoFrameRate `json:"frameRate"`
	FPS             videoFrameRate `json:"fps"`
}

// videoConfig 返回规范视频设置，全部未设置时为 nil；durationSeconds 与 duration 同时出现时以 durationSeconds 为准，
// frameRate 与 fps 同时出现时以 frameRate 为准
func (config *geminiVideoConfig) videoConfig() *aistudio.VideoConfig {
	if config == nil {
		return nil
	}
	seconds := config.DurationSeconds
	if !seconds.set {
		seconds = config.Duration
	}
	return compactVideoConfig(aistudio.VideoConfig{
		AspectRatio: geminiResponseFormatValue(config.AspectRatio), DurationSeconds: seconds.seconds,
		Resolution: config.Resolution, FrameRate: firstFrameRate(config.FrameRate, config.FPS), Task: config.Task,
	})
}

// geminiResponseFormat 为 generationConfig.responseFormat 的一项输出格式
type geminiResponseFormat struct {
	Text *struct {
		MIMEType string          `json:"mimeType"`
		Schema   json.RawMessage `json:"schema"`
	} `json:"text"`
	Image *geminiImageConfig `json:"image"`
	Video *struct {
		AspectRatio string         `json:"aspectRatio"`
		Duration    videoSeconds   `json:"duration"`
		Resolution  string         `json:"resolution"`
		FrameRate   videoFrameRate `json:"frameRate"`
		FPS         videoFrameRate `json:"fps"`
	} `json:"video"`
}

// geminiResponseFormats 为 generationConfig.responseFormat：REST 写法为单个对象，SDK 写法为数组
type geminiResponseFormats []geminiResponseFormat

// UnmarshalJSON 按单个对象或数组读取 responseFormat，null 为未设置
func (formats *geminiResponseFormats) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	switch {
	case len(trimmed) == 0 || string(trimmed) == "null":
		*formats = nil
		return nil
	case trimmed[0] == '{':
		var format geminiResponseFormat
		if err := json.Unmarshal(trimmed, &format); err != nil {
			return err
		}
		*formats = geminiResponseFormats{format}
		return nil
	}
	return json.Unmarshal(trimmed, (*[]geminiResponseFormat)(formats))
}

// geminiResponseFormatValues 为 responseFormat 枚举名对应的上游取值
var geminiResponseFormatValues = map[string]string{
	"APPLICATION_JSON":                "application/json",
	"TEXT_PLAIN":                      "text/plain",
	"ASPECT_RATIO_ONE_BY_ONE":         "1:1",
	"ASPECT_RATIO_TWO_BY_THREE":       "2:3",
	"ASPECT_RATIO_THREE_BY_TWO":       "3:2",
	"ASPECT_RATIO_THREE_BY_FOUR":      "3:4",
	"ASPECT_RATIO_FOUR_BY_THREE":      "4:3",
	"ASPECT_RATIO_FOUR_BY_FIVE":       "4:5",
	"ASPECT_RATIO_FIVE_BY_FOUR":       "5:4",
	"ASPECT_RATIO_NINE_BY_SIXTEEN":    "9:16",
	"ASPECT_RATIO_SIXTEEN_BY_NINE":    "16:9",
	"ASPECT_RATIO_TWENTY_ONE_BY_NINE": "21:9",
	"ASPECT_RATIO_ONE_BY_EIGHT":       "1:8",
	"ASPECT_RATIO_EIGHT_BY_ONE":       "8:1",
	"ASPECT_RATIO_ONE_BY_FOUR":        "1:4",
	"ASPECT_RATIO_FOUR_BY_ONE":        "4:1",
	"IMAGE_SIZE_FIVE_TWELVE":          "512",
	"IMAGE_SIZE_ONE_K":                "1K",
	"IMAGE_SIZE_TWO_K":                "2K",
	"IMAGE_SIZE_FOUR_K":               "4K",
}

// geminiResponseFormatValue 把 responseFormat 枚举名换成上游取值，其他值原样返回
func geminiResponseFormatValue(value string) string {
	if mapped, ok := geminiResponseFormatValues[strings.TrimSpace(value)]; ok {
		return mapped
	}
	return value
}

type geminiVoiceConfig struct {
	PrebuiltVoiceConfig *struct {
		VoiceName string `json:"voiceName"`
	} `json:"prebuiltVoiceConfig"`
}

type geminiSpeakerVoiceConfig struct {
	Speaker     string            `json:"speaker"`
	VoiceConfig geminiVoiceConfig `json:"voiceConfig"`
}

type geminiSpeechConfig struct {
	VoiceConfig             *geminiVoiceConfig `json:"voiceConfig"`
	MultiSpeakerVoiceConfig *struct {
		Mode                string                     `json:"mode"`
		SpeakerVoiceConfigs []geminiSpeakerVoiceConfig `json:"speakerVoiceConfigs"`
	} `json:"multiSpeakerVoiceConfig"`
}

type geminiToolGroup struct {
	FunctionDeclarations []struct {
		Name                 string          `json:"name"`
		Description          string          `json:"description"`
		Parameters           json.RawMessage `json:"parameters"`
		ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
	} `json:"functionDeclarations"`
	GoogleSearch          json.RawMessage `json:"googleSearch"`
	GoogleSearchRetrieval json.RawMessage `json:"googleSearchRetrieval"`
	URLContext            json.RawMessage `json:"urlContext"`
	CodeExecution         json.RawMessage `json:"codeExecution"`
	GoogleMaps            json.RawMessage `json:"googleMaps"`
	ImageSearch           json.RawMessage `json:"imageSearch"`
	// 以下前 7 个为官方 REST 也接受的 snake_case 写法（proto3 JSON 同时接受原字段名与 lowerCamel；SillyTavern 的 Google 源、one-api 的 Gemini
	// 渠道就发 function_declarations 与 google_search），与上面的 camelCase 写法照同一规则映射（mapGeminiTools），同一工具组里两种写法都有时一并
	// 映射；原先只把映射结果标成“客户端声明过工具”、工具本身悄悄丢掉（联网不生效，文本模型上函数调用也失效）。函数声明与搜索选项按原始 JSON 收下、
	// 在 mapGeminiTools 里解码，不改上面 camelCase 字段的类型：解码出错时的错误文字（经访问日志与账本记录）照旧。
	// 其余字段（fileSearch 起）只为接住本服务不支持的工具（两种写法），有非 null 的值时把映射结果标成“客户端声明过工具”（Tools.Dropped，自动打开
	// 内置工具据此不动手，docs/auto-tools.md 3.1），工具本身不发。不用自定义 UnmarshalJSON：那样会改变解码出错时的错误文字，加字段的写法错误文字
	// 不变；拼错或不在这里的键仍认不出
	FunctionDeclarationsSnake  json.RawMessage `json:"function_declarations,omitempty"`
	GoogleSearchSnake          json.RawMessage `json:"google_search,omitempty"`
	GoogleSearchRetrievalSnake json.RawMessage `json:"google_search_retrieval,omitempty"`
	URLContextSnake            json.RawMessage `json:"url_context,omitempty"`
	CodeExecutionSnake         json.RawMessage `json:"code_execution,omitempty"`
	GoogleMapsSnake            json.RawMessage `json:"google_maps,omitempty"`
	ImageSearchSnake           json.RawMessage `json:"image_search,omitempty"`
	FileSearch                 json.RawMessage `json:"fileSearch,omitempty"`
	FileSearchSnake            json.RawMessage `json:"file_search,omitempty"`
	ComputerUse                json.RawMessage `json:"computerUse,omitempty"`
	ComputerUseSnake           json.RawMessage `json:"computer_use,omitempty"`
	MCPServers                 json.RawMessage `json:"mcpServers,omitempty"`
	MCPServersSnake            json.RawMessage `json:"mcp_servers,omitempty"`
	EnterpriseWebSearch        json.RawMessage `json:"enterpriseWebSearch,omitempty"`
	EnterpriseWebSearchSnake   json.RawMessage `json:"enterprise_web_search,omitempty"`
	Retrieval                  json.RawMessage `json:"retrieval,omitempty"`
}

// dropped 判断这个工具组里有协议层不映射的工具写法（docs/auto-tools.md 3.1）：本服务不支持的工具字段有非 null 的值。snake_case 的函数声明与
// 内置工具照常映射，不在这里
func (group geminiToolGroup) dropped() bool {
	for _, raw := range []json.RawMessage{
		group.FileSearch, group.FileSearchSnake, group.ComputerUse, group.ComputerUseSnake, group.MCPServers,
		group.MCPServersSnake, group.EnterpriseWebSearch, group.EnterpriseWebSearchSnake, group.Retrieval,
	} {
		if geminiRawObjectPresent(raw) {
			return true
		}
	}
	return false
}

type geminiToolConfig struct {
	FunctionCallingConfig struct {
		Mode                 string   `json:"mode"`
		AllowedFunctionNames []string `json:"allowedFunctionNames"`
	} `json:"functionCallingConfig"`
}

func (s *server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	models = expandModelAliases(models)
	data := make([]map[string]any, 0, len(models))
	for _, model := range models {
		data = append(data, geminiModelObject(model))
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": data})
}

func (s *server) handleGeminiModel(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimPrefix(r.PathValue("model"), "models/")
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	if model, ok := lookupLongPublicModel(models, modelID, true); ok {
		writeJSON(w, http.StatusOK, geminiModelObject(model))
		return
	}
	writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("model %q is unavailable", modelID))
}

// geminiServedMethods 为本服务提供的模型方法（见 router.go）：generateContent、streamGenerateContent、countTokens
// （POST /v1beta/models/{model}:方法）、bidiGenerateContent（Live，GET /v1/live）与 Veo 的 predictLongRunning（:predictLongRunning 与
// GET /v1beta/operations/{id}）。模型目录里本服务没有的方法（createCachedContent、embedContent、batchGenerateContent 等）不列出，
// 按方法筛选模型的客户端不会选到调用后才报 unknown method 的方法。
// bidiGenerateContent 只表示本服务自定义协议的 GET /v1/live（首帧 type=setup，见 live.go 的 bidiClientSetup），用来标出 Live 模型：
// 本服务没有官方 Gemini Live 的 WebSocket 端点（/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent），
// 官方 SDK 的 Live 连接（如 google-genai 的 client.aio.live.connect）按这个方法选中模型后连接会返回 404，与改动前相同
var geminiServedMethods = []string{"generateContent", "streamGenerateContent", "countTokens", "bidiGenerateContent", "predictLongRunning"}

// geminiModelMethods 返回模型目录方法中本服务提供的方法，保持目录的顺序
func geminiModelMethods(methods []string) []string {
	served := make([]string, 0, len(methods))
	for _, method := range methods {
		if slices.Contains(geminiServedMethods, method) {
			served = append(served, method)
		}
	}
	return served
}

// geminiModelObject 返回 Gemini 模型对象：baseModelId 与官方一样为不带 models/ 前缀的模型 ID，supportedGenerationMethods 只列本服务提供的方法
func geminiModelObject(model aistudio.Model) map[string]any {
	item := map[string]any{
		"name":                       "models/" + model.ID,
		"baseModelId":                model.ID,
		"displayName":                model.Name,
		"description":                model.Description,
		"supportedGenerationMethods": geminiModelMethods(model.Methods),
		"inputTokenLimit":            model.InputTokenLimit,
		"outputTokenLimit":           model.OutputTokenLimit,
	}
	if len(model.Capabilities) > 0 {
		item["capabilities"] = model.Capabilities
	}
	if len(model.CapabilityOptions) > 0 {
		item["capabilityOptions"] = model.CapabilityOptions
	}
	if len(model.AccessModes) > 0 {
		item["accessModes"] = model.AccessModes
	}
	if len(model.Channels) > 0 {
		item["channels"] = model.Channels
	}
	if model.Paid {
		item["paid"] = true
	}
	return item
}

func (s *server) handleGeminiAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	separator := strings.LastIndex(action, ":")
	if separator < 1 {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "expected models/{model}:{method}")
		return
	}
	model := strings.TrimPrefix(action[:separator], "models/")
	method := action[separator+1:]
	if method == "predictLongRunning" {
		s.handleGeminiVideoCreate(w, r, model)
		return
	}
	switch method {
	case "countTokens", "generateContent", "streamGenerateContent":
	default:
		// 先判断方法：embedContent 等不支持的方法直接说明，不再被误报成 contents is required
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unknown method: "+method)
		return
	}
	// 小请求体先读进内存：请求里没有内容时，能在管理日志里列出它的顶层字段，判断客户端发的是什么
	var smallBody []byte
	if r.ContentLength > 0 && r.ContentLength <= geminiSmallBodyLimit {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeGeminiInvalid(w, err)
			return
		}
		smallBody = body
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	var request geminiRequest
	if err := decodeJSON(r, &request); err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	if err := request.normalizeVariants(); err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// 只有 systemInstruction、没有 contents 的请求（中转把 OpenAI 格式里只有 system 的对话转过来时就是这样）交给
	// 生成服务，按系统提示作为用户消息处理；两者都没有才报错
	if len(request.Contents) == 0 && request.SystemInstruction == nil {
		// 管理日志里记下请求体大小与工具数（不含内容），客户端仍只收到官方措辞
		recordResponseError(w, fmt.Errorf("contents is required（方法 %s，请求体 %d 字节，没有 contents 与 systemInstruction；顶层字段：%s）",
			method, r.ContentLength, geminiTopLevelKeys(smallBody)), "")
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "contents is required")
		return
	}
	generateRequest, err := request.toGenerateRequest(newID("resp"), model)
	if err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// 转换之后不再读原始 contents 与系统指令（之后只用 generateRequest）：放掉它们，之后在这里再读 request 时也不会让原文常驻
	request.Contents, request.SystemInstruction, request.SystemInstructionSnake = nil, nil, nil
	// NB3 范围才生效的图片参数（背景、任务与输出格式）：生成时按合并目录决定是否生效、要不要在本机转换格式（见 applyImageOptions）；countTokens 只看有没有任务
	imageOptions := request.GenerationConfig.imageOptions()
	// 用户消息里图片的参考图角色（imageMetadata.referenceType）在恢复媒体链接、模型历史 SVG 改写与整理分轮之前按客户端写的原样决定（countTokens
	// 同样）：NB3 范围写错或张数不对时 400，其他模型与 model 消息里的写一行说明；写对的留到整理分轮之后在图片后插说明（见 insertImageReferences）
	if err := s.applyImageReferences(r.Context(), &generateRequest, imageOptions.imageTask()); err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// 历史函数调用的签名缺失或为占位值（new-api 回程丢掉真签名，下一轮写 context_engineering_is_the_way_to_go）时，
	// 按调用 ID（new-api 原样带回本服务输出的 call_local_*）补回本进程在同一模型、号池签发过的真实签名，Gemini 3 才能拿到前几步的思考上下文（见 thoughtSignatureStore）
	if restored := s.thoughtSignatures.Restore(s.thoughtSignatureScope(r.Context(), generateRequest.Model), generateRequest.Contents); restored > 0 {
		aistudio.TraceFromContext(r.Context()).Note(fmt.Sprintf("已为 %d 个历史函数调用还原本服务签发的思考签名（客户端带回的签名缺失或为占位值）", restored))
	}
	// 先整理客户端的系统提示：删除 Claude Code 的计费行、按 OMNI_IGNORE_SYSTEM_PROMPT 去掉发给 Omni 视频模型的系统提示（见 omni_system.go；
	// countTokens 同样，计数与实际发送的内容一致），之后恢复媒体与整理分轮都按整理后的对话进行
	s.prepareClientSystem(r.Context(), &generateRequest)
	// 回传历史里本服务的媒体链接与 fileData 恢复为媒体输入（见 restoreMediaLinks）
	s.restoreMediaLinks(r.Context(), &generateRequest)
	// 模型历史里的 SVG 改为源码文字（见 svg_history.go）：在恢复媒体链接之后（从链接恢复出的也算）、整理分轮之前，countTokens 同样，
	// 计数与实际发送的内容一致
	convertSVGHistory(&generateRequest)
	switch method {
	case "countTokens":
		s.handleGeminiCountTokens(w, r, generateRequest)
	case "generateContent":
		s.handleGeminiGenerate(w, r, generateRequest, imageOptions, false)
	case "streamGenerateContent":
		s.handleGeminiGenerate(w, r, generateRequest, imageOptions, true)
	default:
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unknown method: "+method)
	}
}

func (request geminiRequest) toGenerateRequest(id string, model string) (aistudio.GenerateRequest, error) {
	if err := request.GenerationConfig.validate(); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	var system string
	if request.SystemInstruction != nil {
		var err error
		if system, err = geminiSystemText(request.SystemInstruction.Parts, "systemInstruction"); err != nil {
			return aistudio.GenerateRequest{}, err
		}
	}
	contents := make([]aistudio.Content, 0, len(request.Contents))
	for contentIndex, content := range request.Contents {
		if content.Role == "system" || content.Role == "developer" {
			// contents 里 role 为 system、developer 的消息（中转与 Agent 框架按 OpenAI 写法转来的系统消息，原先按不支持的角色返回 400）：
			// 出现在任何对话消息之前的并入系统指令（另起一行接在 systemInstruction 之后）；对话中途的留在原位，与 Anthropic 的 system 角色消息
			// 一样以 <system-reminder> 包成单独一轮用户消息并标记 FromSystem（视频模型忽略系统提示时整轮去掉，与普通消息不合并），
			// 不像上游 Mag1cFall/AIStudio2API 529043e 那样并进相邻的用户消息
			text, err := geminiSystemText(content.Parts, content.Role+" content")
			if err != nil {
				return aistudio.GenerateRequest{}, err
			}
			switch {
			case strings.TrimSpace(text) == "":
			case len(contents) == 0 && system == "":
				system = text
			case len(contents) == 0:
				system += "\n" + text
			default:
				contents = append(contents, aistudio.Content{
					Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: aistudio.SystemReminderOpen + text + aistudio.SystemReminderClose}}, FromSystem: true,
				})
			}
			continue
		}
		parts, hasResult, err := mapGeminiParts(content.Parts)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if len(parts) == 0 {
			continue
		}
		// 参考图角色的位置补上客户端写的消息下标（在跳过系统消息与空消息之前就确定，报错时是客户端请求里的位置）
		for index := range parts {
			if parts[index].ImageReferenceType != "" {
				parts[index].ImageReferencePath = fmt.Sprintf("contents[%d].%s", contentIndex, parts[index].ImageReferencePath)
			}
		}
		role, err := geminiRole(content.Role)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if hasResult {
			role = aistudio.RoleTool
		}
		if role == aistudio.RoleAssistant {
			// 模型轮文本里内联的 Markdown 图片（中转把 inlineData 转成的 data URI）拆回图片，SVG 拆成源码文字，见 restoreAssistantInlineImages
			parts = restoreAssistantInlineImages(parts, true)
		}
		contents = append(contents, aistudio.Content{Role: role, Parts: parts})
	}
	tools, err := mapGeminiTools(request.Tools, request.ToolConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	config := aistudio.GenerationConfig{
		Temperature:      request.GenerationConfig.Temperature,
		TopP:             request.GenerationConfig.TopP,
		TopK:             request.GenerationConfig.TopK,
		MaxOutputTokens:  request.GenerationConfig.MaxOutputTokens,
		StopSequences:    normalizeStopSequences(request.GenerationConfig.StopSequences),
		ResponseMIMEType: request.GenerationConfig.ResponseMIMEType,
		Seed:             request.GenerationConfig.Seed,
		MediaResolution:  request.GenerationConfig.MediaResolution,
	}
	// 媒体分辨率只接受 Gemini API 枚举名，写错时在选号前返回 400
	if err := aistudio.ValidateMediaResolution(config.MediaResolution); err != nil {
		return aistudio.GenerateRequest{}, fmt.Errorf("unsupported generationConfig.mediaResolution %q; expected MEDIA_RESOLUTION_LOW, MEDIA_RESOLUTION_MEDIUM or MEDIA_RESOLUTION_HIGH", config.MediaResolution)
	}
	config.ResponseModalities, err = mapGeminiResponseModalities(request.GenerationConfig.ResponseModalities)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if image := request.GenerationConfig.ImageConfig; image != nil {
		config.ImageConfig = &aistudio.ImageConfig{AspectRatio: image.AspectRatio, ImageSize: image.ImageSize}
	}
	config.SpeechConfig, err = mapGeminiSpeechConfig(request.GenerationConfig.SpeechConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	config.TranscriptionConfig, err = mapGeminiTranscriptionConfig(request.GenerationConfig.TranscriptionConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	// responseSchema/responseJsonSchema 写成 null 时按未设置处理，只保留 JSON 模式
	if geminiRawObjectPresent(request.GenerationConfig.ResponseSchema) {
		config.ResponseSchema = request.GenerationConfig.ResponseSchema
	}
	if geminiRawObjectPresent(request.GenerationConfig.ResponseJSONSchema) {
		config.ResponseSchema = request.GenerationConfig.ResponseJSONSchema
	}
	// responseFormat 为新写法的输出格式：文本的 MIME 与 Schema、图片的宽高比与尺寸、Omni 视频的宽高比、时长与分辨率
	for _, format := range request.GenerationConfig.ResponseFormat {
		if text := format.Text; text != nil {
			if text.MIMEType != "" {
				config.ResponseMIMEType = geminiResponseFormatValue(text.MIMEType)
			}
			if geminiRawObjectPresent(text.Schema) {
				config.ResponseSchema = text.Schema
			}
		}
		if image := format.Image; image != nil {
			config.ImageConfig = &aistudio.ImageConfig{AspectRatio: geminiResponseFormatValue(image.AspectRatio), ImageSize: geminiResponseFormatValue(image.ImageSize)}
		}
		if video := format.Video; video != nil {
			config.VideoConfig = overlayVideoConfig(config.VideoConfig, &aistudio.VideoConfig{
				AspectRatio: geminiResponseFormatValue(video.AspectRatio), DurationSeconds: video.Duration.seconds,
				Resolution: video.Resolution, FrameRate: firstFrameRate(video.FrameRate, video.FPS),
			})
		}
	}
	config.VideoConfig = overlayVideoConfig(config.VideoConfig, request.GenerationConfig.VideoConfig.videoConfig())
	if request.GenerationConfig.ThinkingConfig != nil {
		thinking := request.GenerationConfig.ThinkingConfig
		// thinkingBudget=-1 是 Gemini API 的“动态思考”，按未设置处理，使用模型默认强度。
		// 原先原样传下去，-1 被当作明确的低预算，Gemini 3 上落到最低思考
		if budget := thinking.ThinkingBudget; budget == nil || *budget != -1 {
			config.ThinkingBudget = budget
		}
		config.ReasoningEffort = thinking.ThinkingLevel
		// includeThoughts=false：照常思考，但不返回思考正文（保留多轮调用需要的签名）；未设置时保持原行为返回思考
		if thinking.IncludeThoughts != nil && !*thinking.IncludeThoughts {
			config.HideThinking = true
		}
	}
	return aistudio.GenerateRequest{
		ID: id, Model: model, System: system, Contents: contents, Config: config, Tools: tools,
		SafetySettings: append([]aistudio.SafetySetting(nil), request.SafetySettings...),
	}, nil
}

// imageOptions 收集 NB3 范围才生效的图片参数原文（见 image_options.go）：背景依次为 imageConfig.background、各项 responseFormat.image.background
// （按出现顺序，后写的优先），任务为 imageConfig.task；输出格式依次为 imageConfig 的 outputMimeType 与 outputCompressionQuality、
// imageConfig.imageOutputOptions 的 mimeType 与 compressionQuality、各项 responseFormat.image.mimeType（后写的优先，与原项目 v0.4.1 相同）。
// 宽高比与尺寸照旧在 toGenerateRequest 里写进 Config.ImageConfig
func (config geminiGenerationConfig) imageOptions() imageRequestOptions {
	options := imageRequestOptions{field: geminiImageConfigField}
	if image := config.ImageConfig; image != nil {
		options.background = append(options.background, imageOptionRaw{field: geminiImageConfigField, raw: image.Background})
		options.task = image.Task
		key := func(name string) string { return geminiImageConfigField + "." + snakeToCamel(name) }
		options.output = imageConfigOutputs(key, image.OutputMIMEType, image.OutputCompressionQuality, image.ImageOutputOptions)
	}
	for _, format := range config.ResponseFormat {
		if image := format.Image; image != nil {
			options.background = append(options.background, imageOptionRaw{field: geminiImageResponseFormatField, raw: image.Background})
			options.output = append(options.output, imageOutputRaw{mimeField: geminiImageResponseFormatField + ".mimeType", mime: image.MIMEType})
		}
	}
	return options
}

// imageConfigOutputs 返回 Gemini 写法的 imageConfig 里两处输出格式，后一处优先：outputMimeType 与 outputCompressionQuality，imageOutputOptions
// {mimeType, compressionQuality}。key 按 snake_case 名给出字段全名（报错用）；Chat 的 imageConfig 等别名也认这种写法
func imageConfigOutputs(key func(name string) string, mime, compression, options json.RawMessage) []imageOutputRaw {
	return []imageOutputRaw{{
		mimeField: key("output_mime_type"), mime: mime, allowWebP: true,
		compressionField: key("output_compression_quality"), compression: compression,
	}, imageOutputOptions(key, options)}
}

// imageOutputOptions 读取 imageOutputOptions 原文：省略与 null 为没写；写了值但不是对象时记下（NB3 范围按写错 400，其他模型只写说明）
func imageOutputOptions(key func(name string) string, raw json.RawMessage) imageOutputRaw {
	item := imageOutputRaw{
		mimeField: key("image_output_options.mime_type"), compressionField: key("image_output_options.compression_quality"), allowWebP: true,
	}
	if !imageOptionPresent(raw) {
		return item
	}
	var nested struct {
		MIMEType           json.RawMessage `json:"mimeType"`
		CompressionQuality json.RawMessage `json:"compressionQuality"`
	}
	if json.Unmarshal(raw, &nested) != nil {
		item.notObject = key("image_output_options")
		return item
	}
	item.mime, item.compression = nested.MIMEType, nested.CompressionQuality
	return item
}

// validate 只拒绝无法遵守的多候选；frequencyPenalty、presencePenalty、responseLogprobs、logprobs
// 上游没有对应参数，忽略（与 OpenAI 协议一致，原先非 0 时整个请求返回 400）
func (config geminiGenerationConfig) validate() error {
	if config.CandidateCount != nil && *config.CandidateCount != 1 {
		return fmt.Errorf("generationConfig.candidateCount must be 1")
	}
	return nil
}

func mapGeminiTranscriptionConfig(input *geminiTranscriptionConfig) (*aistudio.TranscriptionConfig, error) {
	if input == nil {
		return nil, nil
	}
	config := &aistudio.TranscriptionConfig{
		SmartTranscription: input.SmartTranscription,
	}
	if input.WordTimestamps != nil {
		config.WordTimestamps = *input.WordTimestamps
	}
	if input.SpeakerLabels != nil {
		config.SpeakerLabels = *input.SpeakerLabels
	}
	for _, vocabulary := range input.CustomVocabulary {
		if vocabulary = strings.TrimSpace(vocabulary); vocabulary != "" {
			config.CustomVocabulary = append(config.CustomVocabulary, vocabulary)
		}
	}
	for _, language := range input.LanguageCodes {
		language = strings.TrimSpace(language)
		if language != "" && !strings.EqualFold(language, "detect") {
			config.LanguageCodes = append(config.LanguageCodes, language)
		}
	}
	if config.SmartTranscription {
		if input.WordTimestamps != nil && *input.WordTimestamps || input.SpeakerLabels != nil && *input.SpeakerLabels {
			return nil, fmt.Errorf("transcriptionConfig.smartTranscription cannot be combined with wordTimestamps or speakerLabels")
		}
		config.WordTimestamps = false
		config.SpeakerLabels = false
	}
	return config, nil
}

func mapGeminiResponseModalities(input []string) ([]aistudio.ResponseModality, error) {
	if input == nil {
		return nil, nil
	}
	modalities := make([]aistudio.ResponseModality, 0, len(input))
	for _, raw := range input {
		modality := aistudio.ResponseModality(strings.ToUpper(strings.TrimSpace(raw)))
		switch modality {
		case aistudio.ResponseModalityText, aistudio.ResponseModalityImage, aistudio.ResponseModalityAudio:
			modalities = append(modalities, modality)
		case "MODALITY_UNSPECIFIED":
			// 枚举默认值（SDK 序列化未赋值的枚举时会带上）按未设置处理
		default:
			return nil, fmt.Errorf("unsupported response modality %q", raw)
		}
	}
	// 只有 MODALITY_UNSPECIFIED 时与省略 responseModalities 相同，使用模型默认输出模态
	if len(modalities) == 0 && len(input) > 0 {
		return nil, nil
	}
	return modalities, nil
}

func mapGeminiSpeechConfig(input *geminiSpeechConfig) (*aistudio.SpeechConfig, error) {
	if input == nil {
		return nil, nil
	}
	if input.VoiceConfig != nil && input.MultiSpeakerVoiceConfig != nil {
		return nil, fmt.Errorf("speechConfig cannot contain both voiceConfig and multiSpeakerVoiceConfig")
	}
	config := &aistudio.SpeechConfig{}
	if input.VoiceConfig != nil {
		if input.VoiceConfig.PrebuiltVoiceConfig == nil || strings.TrimSpace(input.VoiceConfig.PrebuiltVoiceConfig.VoiceName) == "" {
			return nil, fmt.Errorf("speechConfig.voiceConfig requires prebuiltVoiceConfig.voiceName")
		}
		config.VoiceName = input.VoiceConfig.PrebuiltVoiceConfig.VoiceName
	}
	if input.MultiSpeakerVoiceConfig != nil {
		config.Mode = input.MultiSpeakerVoiceConfig.Mode
		for index, speaker := range input.MultiSpeakerVoiceConfig.SpeakerVoiceConfigs {
			if strings.TrimSpace(speaker.Speaker) == "" || speaker.VoiceConfig.PrebuiltVoiceConfig == nil || strings.TrimSpace(speaker.VoiceConfig.PrebuiltVoiceConfig.VoiceName) == "" {
				return nil, fmt.Errorf("speechConfig.multiSpeakerVoiceConfig.speakerVoiceConfigs[%d] requires speaker and voiceName", index)
			}
			config.Speakers = append(config.Speakers, aistudio.SpeakerVoiceConfig{
				Speaker: speaker.Speaker, VoiceName: speaker.VoiceConfig.PrebuiltVoiceConfig.VoiceName,
			})
		}
	}
	return config, nil
}

// geminiSystemText 拼接系统指令（systemInstruction，或 contents 里 role 为 system、developer 的消息）的文本：空分段忽略，只接受文本，
// 各分段按原样首尾相连；field 为出错时说明里的字段名
func geminiSystemText(input []geminiPart, field string) (string, error) {
	parts, _, err := mapGeminiParts(nonEmptyGeminiParts(input))
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	var text strings.Builder
	for _, part := range parts {
		if part.Text == "" && (part.InlineData != nil || part.File != nil || part.FunctionCall != nil || part.FunctionResult != nil) {
			return "", fmt.Errorf("%s must contain text", field)
		}
		text.WriteString(part.Text)
	}
	return text.String(), nil
}

func geminiRole(role string) (aistudio.Role, error) {
	switch role {
	case "", "user":
		return aistudio.RoleUser, nil
	case "model", "assistant":
		return aistudio.RoleAssistant, nil
	case "function", "tool":
		return aistudio.RoleTool, nil
	default:
		return "", fmt.Errorf("unsupported content role %q", role)
	}
}

func mapGeminiParts(input []geminiPart) ([]aistudio.Part, bool, error) {
	parts := make([]aistudio.Part, 0, len(input))
	hasResult := false
	for index, part := range input {
		variants := 0
		if part.Text != nil {
			variants++
		}
		inline := part.inline()
		if inline != nil {
			variants++
		}
		file := part.file()
		if file != nil {
			variants++
		}
		if part.FunctionCall != nil {
			variants++
		}
		if part.FunctionResponse != nil {
			variants++
		}
		if part.ExecutableCode != nil {
			variants++
		}
		if part.CodeExecutionResult != nil {
			variants++
		}
		if variants == 0 && part.ThoughtSignature != "" {
			parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
			continue
		}
		if variants != 1 {
			return nil, false, fmt.Errorf("parts[%d] must contain exactly one data field", index)
		}
		switch {
		case inline != nil:
			mime := inline.MIME()
			if mime == "" || inline.Data == "" {
				return nil, false, fmt.Errorf("inlineData requires mimeType and data")
			}
			data, err := decodeBase64Flexible(inline.Data)
			if err != nil {
				return nil, false, fmt.Errorf("inlineData.data: %w", err)
			}
			// 解码后放掉 base64 原文：转换其余分段期间不再同时持有原文与解码结果（之后没有地方再读 inlineData.data）
			inline.Data = ""
			parts = append(parts, imageReferencePart(aistudio.Part{
				// 声明的类型不是文本类、内容却是文本时按 text/plain 发送（见 attachmentMIME）
				InlineData:       normalizedImageBlob(attachmentMIME(mime, data), data),
				ThoughtSignature: part.ThoughtSignature,
			}, part, index))
		case file != nil:
			uri := file.URI()
			if uri == "" {
				return nil, false, fmt.Errorf("fileData requires fileUri")
			}
			// mimeType 可省略（官方 Files API 的 fileUri 自带类型）：按 displayName 或 fileUri 的扩展名推断，推断不出时留空，
			// 已上传文件按文件 ID 发送，不依赖这里的类型
			mime := file.MIME()
			if mime == "" {
				mime = mimeForFilename(file.DisplayName, mimeForFilename(geminiFileURIPath(uri), ""))
			}
			if media, ok := aistudio.ExternalMediaForURL(uri); ok {
				parts = append(parts, imageReferencePart(aistudio.Part{ExternalMedia: media, ThoughtSignature: part.ThoughtSignature}, part, index))
			} else {
				parts = append(parts, imageReferencePart(aistudio.Part{
					File: &aistudio.FileRef{
						ID: uri, Name: file.DisplayName, MIME: mime,
					},
					ThoughtSignature: part.ThoughtSignature,
				}, part, index))
			}
		case part.FunctionCall != nil:
			if part.FunctionCall.Name == "" {
				return nil, false, fmt.Errorf("functionCall requires name")
			}
			arguments, err := geminiJSONObject(part.FunctionCall.Args, "functionCall.args")
			if err != nil {
				return nil, false, err
			}
			parts = append(parts, aistudio.Part{
				FunctionCall: &aistudio.FunctionCall{
					ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Arguments: arguments, ThoughtSignature: part.ThoughtSignature,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
		case part.FunctionResponse != nil:
			// 名称可以为空：中转在客户端截掉了对应的 assistant 消息、tool 消息又没有 name 时会这样发，整理历史时按调用 ID、唯一待返回或同名的
			// 调用补名，历史中任何位置关联不到调用的结果改写成文字说明（见 normalizeTurns）；原先这里直接返回 400
			response, err := geminiJSONObject(part.FunctionResponse.Response, "functionResponse.response")
			if err != nil {
				return nil, false, err
			}
			// 结果里以 base64 内嵌的图片与文件（{"result":[…]}、{"content":[…]} 等包装，与 OpenAI 入口相同）和 functionResponse.parts
			// 里的媒体取出来作为真正的媒体发送，原位置换成文字说明，避免按 JSON 文本发送让输入 token 暴涨
			cleaned, media, err := splitFunctionResultMedia(response)
			if err != nil {
				return nil, false, fmt.Errorf("functionResponse.response: %w", err)
			}
			attached, err := geminiFunctionResponseMedia(part.FunctionResponse.Parts)
			if err != nil {
				return nil, false, err
			}
			parts = append(parts, aistudio.Part{
				FunctionResult: &aistudio.FunctionResult{
					ID: part.FunctionResponse.ID, Name: part.FunctionResponse.Name, Content: cleaned,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
			parts = append(parts, media...)
			parts = append(parts, attached...)
			hasResult = true
		case part.ExecutableCode != nil:
			parts = append(parts, aistudio.Part{
				ExecutableCode: &aistudio.ExecutableCode{
					Language: part.ExecutableCode.Language, Code: part.ExecutableCode.Code,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
		case part.CodeExecutionResult != nil:
			parts = append(parts, aistudio.Part{
				CodeExecutionResult: &aistudio.CodeExecutionResult{
					Outcome: part.CodeExecutionResult.Outcome,
					Output:  part.CodeExecutionResult.Output,
					Error:   part.CodeExecutionResult.Error,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
		default:
			if part.Thought || *part.Text == "" {
				if part.ThoughtSignature != "" {
					parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
				}
				continue
			}
			parts = append(parts, aistudio.Part{Text: *part.Text, ThoughtSignature: part.ThoughtSignature, SpeechMetadata: part.speechMetadata()})
		}
	}
	return parts, hasResult, nil
}

// geminiJSONObject 校验函数参数或结果是 JSON object；缺省与 null 按 {} 处理（new-api 把 OpenAI 的 "null" 参数转成 args:null，
// 原先返回 400，整段对话之后每一轮都失败）
func geminiJSONObject(raw json.RawMessage, field string) (json.RawMessage, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, fmt.Errorf("%s must be an object", field)
	}
	return raw, nil
}

// geminiFunctionResponseMedia 把 functionResponse.parts 里的媒体（inlineData、fileData）转成随工具结果附带的媒体 Part，
// 由 normalizeTurns 移到这组工具结果之后的用户消息里（与 OpenAI 入口取出的工具结果图片相同）
func geminiFunctionResponseMedia(input []geminiPart) ([]aistudio.Part, error) {
	media := make([]aistudio.Part, 0, len(input))
	for index, item := range input {
		inline, file := item.inline(), item.file()
		switch {
		case inline != nil && file == nil:
			mime := inline.MIME()
			if mime == "" || inline.Data == "" {
				return nil, fmt.Errorf("functionResponse.parts[%d].inlineData requires mimeType and data", index)
			}
			data, err := decodeBase64Flexible(inline.Data)
			if err != nil {
				return nil, fmt.Errorf("functionResponse.parts[%d].inlineData.data: %w", index, err)
			}
			// 与 mapGeminiParts 相同，解码后放掉 base64 原文
			inline.Data = ""
			media = append(media, aistudio.Part{InlineData: normalizedImageBlob(mime, data), FromToolResult: true})
		case file != nil && inline == nil:
			uri := file.URI()
			if uri == "" {
				return nil, fmt.Errorf("functionResponse.parts[%d].fileData requires fileUri", index)
			}
			mime := file.MIME()
			if mime == "" {
				mime = mimeForFilename(file.DisplayName, mimeForFilename(geminiFileURIPath(uri), ""))
			}
			if external, ok := aistudio.ExternalMediaForURL(uri); ok {
				media = append(media, aistudio.Part{ExternalMedia: external, FromToolResult: true})
			} else {
				media = append(media, aistudio.Part{File: &aistudio.FileRef{ID: uri, Name: file.DisplayName, MIME: mime}, FromToolResult: true})
			}
		default:
			return nil, fmt.Errorf("functionResponse.parts[%d] must contain exactly one of inlineData or fileData", index)
		}
	}
	return media, nil
}

// geminiSearchTypes 为 googleSearch 的 searchTypes：webSearch、imageSearch 两项，各自两种写法都认（有一种写了就算启用）
type geminiSearchTypes struct {
	WebSearch        json.RawMessage `json:"webSearch"`
	WebSearchSnake   json.RawMessage `json:"web_search"`
	ImageSearch      json.RawMessage `json:"imageSearch"`
	ImageSearchSnake json.RawMessage `json:"image_search"`
}

// geminiTimeRangeFilter 为 googleSearch 的 timeRangeFilter；同一项两种写法都写了时以 camelCase 为准
type geminiTimeRangeFilter struct {
	StartTime      string `json:"startTime"`
	StartTimeSnake string `json:"start_time"`
	EndTime        string `json:"endTime"`
	EndTimeSnake   string `json:"end_time"`
}

// mapGeminiGoogleSearch 映射工具组里的 googleSearch（field 为客户端写的键名 googleSearch 或 google_search，用在错误文字里）。里面的键
// camelCase 与 snake_case 两种写法都认（searchTypes 或 search_types、webSearch 或 web_search、timeRangeFilter 或 time_range_filter 等），
// 同一项两种写法都写了时以 camelCase 为准（与 normalizeVariants 相同）；全用 camelCase 时的结果与错误文字与原先相同
func mapGeminiGoogleSearch(raw json.RawMessage, field string) (*aistudio.GoogleSearchOptions, error) {
	if !geminiRawObjectPresent(raw) {
		return nil, nil
	}
	var config struct {
		SearchTypes          *geminiSearchTypes     `json:"searchTypes"`
		SearchTypesSnake     *geminiSearchTypes     `json:"search_types"`
		TimeRangeFilter      *geminiTimeRangeFilter `json:"timeRangeFilter"`
		TimeRangeFilterSnake *geminiTimeRangeFilter `json:"time_range_filter"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("%s must be an object", field)
	}
	options := &aistudio.GoogleSearchOptions{}
	searchTypes := config.SearchTypes
	if searchTypes == nil {
		searchTypes = config.SearchTypesSnake
	}
	if searchTypes == nil {
		options.WebSearch = true
	} else {
		options.WebSearch = geminiRawObjectPresent(searchTypes.WebSearch) || geminiRawObjectPresent(searchTypes.WebSearchSnake)
		options.ImageSearch = geminiRawObjectPresent(searchTypes.ImageSearch) || geminiRawObjectPresent(searchTypes.ImageSearchSnake)
		if !options.WebSearch && !options.ImageSearch {
			options.WebSearch = true
		}
	}
	filter, filterField := config.TimeRangeFilter, field+".timeRangeFilter"
	if filter == nil && config.TimeRangeFilterSnake != nil {
		filter, filterField = config.TimeRangeFilterSnake, field+".time_range_filter"
	}
	if filter != nil {
		timeRange := &aistudio.GoogleSearchTimeRange{}
		var err error
		if timeRange.StartTime, err = geminiSearchTime(filter.StartTime, filter.StartTimeSnake, filterField, "startTime", "start_time"); err != nil {
			return nil, err
		}
		if timeRange.EndTime, err = geminiSearchTime(filter.EndTime, filter.EndTimeSnake, filterField, "endTime", "end_time"); err != nil {
			return nil, err
		}
		options.TimeRange = timeRange
	}
	return options, nil
}

// geminiSearchTime 解析 timeRangeFilter 的一个时间（RFC 3339 Nano）：camelCase 写法为空时取 snake_case 写法，都没写时为零值；
// 错误文字带客户端写的键名
func geminiSearchTime(camel, snake, field, camelName, snakeName string) (time.Time, error) {
	value, name := camel, camelName
	if value == "" {
		value, name = snake, snakeName
	}
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s.%s: %w", field, name, err)
	}
	return parsed, nil
}

func geminiRawObjectPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && strings.TrimSpace(string(raw)) != "null"
}

// rawToolsDeclared 判断一个只用来接住工具声明的原始字段写了声明：有值、不是 null，也不是空数组（空数组照“空声明”不算，docs/auto-tools.md 3.1）
func rawToolsDeclared(raw json.RawMessage) bool {
	if !geminiRawObjectPresent(raw) {
		return false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) == nil && len(items) == 0 {
		return false
	}
	return true
}

// geminiFunctionDeclarationSnake 为 snake_case 写法 function_declarations 里的一项；参数 Schema 的键 parametersJsonSchema 两种写法都认
type geminiFunctionDeclarationSnake struct {
	Name                      string          `json:"name"`
	Description               string          `json:"description"`
	Parameters                json.RawMessage `json:"parameters"`
	ParametersJSONSchema      json.RawMessage `json:"parametersJsonSchema"`
	ParametersJSONSchemaSnake json.RawMessage `json:"parameters_json_schema"`
}

// geminiFunctionDeclaration 把一项函数声明转成共同请求的写法（两种写法共用）：schemas 依次为 parametersJsonSchema 的写法，第一个非 null 的
// 覆盖 parameters（为 null 时不能覆盖 parameters 里的真实参数），都没写时按没有参数的对象
func geminiFunctionDeclaration(name, description string, parameters json.RawMessage, schemas ...json.RawMessage) (aistudio.FunctionDeclaration, error) {
	if name == "" {
		return aistudio.FunctionDeclaration{}, fmt.Errorf("function declaration name is required")
	}
	for _, schema := range schemas {
		if geminiRawObjectPresent(schema) {
			parameters = schema
			break
		}
	}
	if len(parameters) == 0 {
		parameters = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return aistudio.FunctionDeclaration{Name: name, Description: description, Parameters: parameters}, nil
}

func mapGeminiTools(groups []geminiToolGroup, config geminiToolConfig) (aistudio.Tools, error) {
	var mapped aistudio.Tools
	for _, group := range groups {
		// 协议层不映射的工具写法：只记下“客户端声明过工具”，映射照旧（见 geminiToolGroup.dropped）
		mapped.Dropped = mapped.Dropped || group.dropped()
		for _, declaration := range group.FunctionDeclarations {
			function, err := geminiFunctionDeclaration(declaration.Name, declaration.Description, declaration.Parameters, declaration.ParametersJSONSchema)
			if err != nil {
				return aistudio.Tools{}, err
			}
			mapped.Functions = append(mapped.Functions, function)
		}
		// snake_case 写法（SillyTavern、one-api）：与 camelCase 照同一规则映射，排在同一工具组的 camelCase 声明之后；空数组照“空声明”
		if geminiRawObjectPresent(group.FunctionDeclarationsSnake) {
			var declarations []geminiFunctionDeclarationSnake
			if err := json.Unmarshal(group.FunctionDeclarationsSnake, &declarations); err != nil {
				return aistudio.Tools{}, fmt.Errorf("function_declarations must be an array of function declarations")
			}
			for _, declaration := range declarations {
				function, err := geminiFunctionDeclaration(declaration.Name, declaration.Description, declaration.Parameters,
					declaration.ParametersJSONSchema, declaration.ParametersJSONSchemaSnake)
				if err != nil {
					return aistudio.Tools{}, err
				}
				mapped.Functions = append(mapped.Functions, function)
			}
		}
		for _, field := range []struct {
			raw  json.RawMessage
			name string
		}{{group.GoogleSearch, "googleSearch"}, {group.GoogleSearchSnake, "google_search"}} {
			search, err := mapGeminiGoogleSearch(field.raw, field.name)
			if err != nil {
				return aistudio.Tools{}, err
			}
			if search == nil {
				continue
			}
			if mapped.GoogleSearch == nil {
				mapped.GoogleSearch = search
			} else {
				mapped.GoogleSearch.WebSearch = mapped.GoogleSearch.WebSearch || search.WebSearch
				mapped.GoogleSearch.ImageSearch = mapped.GoogleSearch.ImageSearch || search.ImageSearch
				if search.TimeRange != nil {
					mapped.GoogleSearch.TimeRange = search.TimeRange
				}
			}
		}
		retrieval, err := geminiObjectPresent(group.GoogleSearchRetrieval, "googleSearchRetrieval")
		if err != nil {
			return aistudio.Tools{}, err
		}
		retrievalSnake, err := geminiObjectPresent(group.GoogleSearchRetrievalSnake, "google_search_retrieval")
		if err != nil {
			return aistudio.Tools{}, err
		}
		if retrieval || retrievalSnake {
			mapped.Google = appendUnique(mapped.Google, "google_search")
		}
		for _, tool := range []struct {
			camel, snake json.RawMessage
			name         string
		}{
			{group.URLContext, group.URLContextSnake, "url_context"},
			{group.CodeExecution, group.CodeExecutionSnake, "code_execution"},
			{group.GoogleMaps, group.GoogleMapsSnake, "google_maps"},
			{group.ImageSearch, group.ImageSearchSnake, "image_search"},
		} {
			if geminiRawObjectPresent(tool.camel) || geminiRawObjectPresent(tool.snake) {
				mapped.Google = appendUnique(mapped.Google, tool.name)
			}
		}
	}
	toolConfig := aistudio.ToolConfig{AllowedFunctionNames: config.FunctionCallingConfig.AllowedFunctionNames}
	switch strings.ToUpper(config.FunctionCallingConfig.Mode) {
	case "", "AUTO", "MODE_UNSPECIFIED":
		// MODE_UNSPECIFIED 是枚举默认值，与省略相同
		toolConfig.Mode = "auto"
	case "ANY":
		toolConfig.Mode = "required"
	case "VALIDATED":
		toolConfig.Mode = "validated"
	case "NONE":
		toolConfig.Mode = "none"
	default:
		return aistudio.Tools{}, fmt.Errorf("unsupported functionCallingConfig mode %q", config.FunctionCallingConfig.Mode)
	}
	mapped.ToolConfig = toolConfig
	return mapped, nil
}

// geminiObjectPresent 判断字段是否为非 null 的 JSON 对象。googleSearchRetrieval 的 dynamicRetrievalConfig
// （旧版动态检索阈值）没有对应参数，照常映射为 Google Search（原先只接受空对象，带配置时返回 400）
func geminiObjectPresent(raw json.RawMessage, field string) (bool, error) {
	if !geminiRawObjectPresent(raw) {
		return false, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return false, fmt.Errorf("%s must be an object", field)
	}
	return true, nil
}

// geminiFileURIPath 返回 fileUri 中用于推断类型的路径部分：URL 取 path（不含查询参数），其他写法原样返回
func geminiFileURIPath(uri string) string {
	if parsed, err := url.Parse(uri); err == nil && parsed.Scheme != "" && parsed.Path != "" {
		return parsed.Path
	}
	return uri
}

func (s *server) handleGeminiCountTokens(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest) {
	contents, _ := normalizeTurns(request.Contents)
	// 参考图角色的说明与生成时经同一个函数插入（NB3 在图片后插同样的说明），计数与实际发送的内容一致
	contents = insertImageReferences(contents)
	count, err := s.service.CountTokens(r.Context(), aistudio.TokenCountRequest{
		Model: s.resolveModelName(r.Context(), request.Model), System: request.System, Contents: contents,
		Tools: request.Tools,
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"totalTokens": count.InputTokens})
}

func (s *server) handleGeminiGenerate(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, imageOptions imageRequestOptions, stream bool) {
	// 模型名的 NB3 图片后缀（-4k、-16x9 等）只在 Gemini 原生与 OpenAI Chat 入口改写请求（见 applyModelAlias）
	hideThought, err := s.prepareGenerate(r.Context(), &request, generateEntry{imageAlias: true})
	if err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// NB3 范围用户消息里写对的参考图角色（applyImageReferences 已决定）在整理分轮之后插说明：图片后紧跟一段英文说明（countTokens 同样）
	request.Contents = insertImageReferences(request.Contents)
	// 背景、任务与输出格式在模型名解析之后按合并目录决定：NB3 范围校验并写进图片设置（写错时 400），其他模型忽略并写一行说明；
	// format 为要在本机转换的输出格式（没要求或不转换时为 nil）
	format, err := s.applyImageOptions(r.Context(), &request, imageOptions)
	if err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	request.Stream = stream
	// 按官方形状输出：重新生成用完仍异常结束且没有输出时照旧以该结束原因结束，不按 ABNORMAL_FINISH_ERROR 返回 502
	request.KeepAbnormalFinish = true
	events, eventReady, err := s.generateStream(r.Context(), request)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	events = withHiddenReasoning(r.Context(), events, hideThought)
	// 客户端要求了输出格式（NB3）时在本机转换图片（见 image_convert.go）；没要求时原样返回同一个 channel
	events = convertImageEvents(r.Context(), events, format)
	// 签名随图片交给客户端，这里另在本进程登记（NB3）：经中转转成 Markdown 的回复丢了签名，下一轮带回同一张图时还原（见 image_signature.go）
	events = s.rememberImageSignatures(r.Context(), events, s.imageSignatureScope(r.Context(), request.Model))
	if stream {
		// 额度用完改用了其他模型时 modelVersion 报告实际使用的模型（流式收到首个事件后才确定，流内各块另按它更新，见 servedModel）
		request.Model = servedModel(r.Context(), request.Model)
		// 隐藏思维链时首个事件（思考）在过滤中被丢掉，提交响应头后要等下一个可见事件或一个心跳间隔才有数据：按首个事件没到处理，
		// 提交时照样写一块心跳（多一块对客户端没有副作用）。转换图片格式时同样（首个事件要经过转换的过滤才交出，是图片时还要等转换完）
		s.streamGemini(w, r, request, events, eventReady && !hideThought && format == nil)
		return
	}
	result, err := consumeEvents(r.Context(), events, nil)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	// 额度用完改用了其他模型时：modelVersion 报告实际使用的模型，函数调用的签名登记在目标模型的作用域下
	request.Model = servedModel(r.Context(), request.Model)
	// 登记输出的函数调用：客户端或中转下一轮没有原样带回签名时按调用还原（见 handleGeminiAction）
	s.thoughtSignatures.Remember(s.thoughtSignatureScope(r.Context(), request.Model), result.toolCalls)
	writeJSON(w, http.StatusOK, buildGeminiResponse(request, result, s.mediaOutputFor(r)))
}

func buildGeminiResponse(request aistudio.GenerateRequest, result generationResult, media mediaOutput) map[string]any {
	candidate := map[string]any{
		"content": map[string]any{"role": "model", "parts": geminiOutputParts(result, media)},
		"index":   0,
	}
	setGeminiFinish(candidate, &result)
	if result.grounding != nil {
		candidate["groundingMetadata"] = geminiGroundingMetadata(*result.grounding)
	} else if len(result.citations) > 0 {
		candidate["citationMetadata"] = geminiCitationMetadata(result.citations)
	}
	response := map[string]any{
		"candidates":   []any{candidate},
		"modelVersion": responseModel(request),
		"responseId":   request.ID,
	}
	if result.usage != nil {
		response["usageMetadata"] = geminiUsage(result.usage)
	}
	return response
}

// geminiOutputParts 生成非流式响应的 parts。
// 上游按流式返回，正文是许多小段增量；这里把连续的正文（以及连续的思考）合并为一个 part，
// 与 Gemini API 非流式响应一致。逐段各成一个 part 时，new-api、SillyTavern 等客户端会用换行或空行拼接多个 part，
// 导致句子中间断行、数字被拆开、出现多余空行。
// 合并不看签名：gemini-4 等模型给许多正文分片都带签名（可能每片不同，也可能重复同一个），按签名拆开时
// 一段连续正文会变成几十个 part。同一段里的多个签名只保留最后一个，不再拆段，
// 也不把多余签名另放成空思考 part：每片一个签名时会多出几十个空思考 part，客户端的思考内容会多出空行或被清空。
// 链接模式下媒体写成链接文本与 fileData 两个 part（见 mediaOutput.geminiParts）
func geminiOutputParts(result generationResult, media mediaOutput) []map[string]any {
	parts := make([]map[string]any, 0)
	// textOpen 记录前面的正文没有以换行结尾，随后的媒体链接先换行
	textOpen := false
	// merging 记录最后一个 part 可以继续追加的文本类型："text"、"thought" 或空（不可追加）
	merging := ""
	// leading 记录第一个 part 是否为输出开头单独到达的签名（如不返回正文的思考留下的签名），它属于随后的内容，
	// 全部合并完后再决定挂到哪里，见函数末尾
	leading := false
	// appendPart 追加不能续写的 part（工具调用、代码、媒体、转写文本），随后的文本另起一个 part
	appendPart := func(part map[string]any, signature string) {
		parts = append(parts, geminiSignedPart(part, signature))
		merging = ""
	}
	appendText := func(kind string, event aistudio.Event, build func() map[string]any) {
		if merging == kind && len(parts) > 0 {
			last := parts[len(parts)-1]
			if text, ok := last["text"].(string); ok {
				last["text"] = text + event.Text
				if event.ThoughtSignature != "" {
					last["thoughtSignature"] = event.ThoughtSignature
				}
				return
			}
		}
		parts = append(parts, geminiSignedPart(build(), event.ThoughtSignature))
		merging = kind
	}
	for _, event := range result.events {
		switch event.Kind {
		case aistudio.EventText:
			if event.Text != "" {
				textOpen = !strings.HasSuffix(event.Text, "\n")
			}
			if event.Transcript != nil {
				// 带说话人元数据的转写文本保持独立
				appendPart(geminiTextPart(event), event.ThoughtSignature)
				continue
			}
			appendText("text", event, func() map[string]any { return geminiTextPart(event) })
		case aistudio.EventReasoning:
			appendText("thought", event, func() map[string]any { return map[string]any{"text": event.Text, "thought": true} })
		case aistudio.EventThoughtSignature:
			if event.ThoughtSignature == "" {
				continue
			}
			// 正文或思考中途单独到达的签名挂到正在合并的文本 part 上，随后的增量继续并入，不另起 part：
			// 单独成 part 时随后的正文也会另起一个 part，客户端拼接时句子中间断行
			if merging != "" && len(parts) > 0 {
				parts[len(parts)-1]["thoughtSignature"] = event.ThoughtSignature
				continue
			}
			// 前面没有可续写的文本 part（输出开头、工具调用或媒体之后）时单独成 part，不挪到别的 part 上
			if len(parts) == 0 {
				leading = true
			}
			appendPart(geminiSignaturePart(event.ThoughtSignature), "")
		case aistudio.EventToolCall:
			if event.ToolCall != nil {
				appendPart(geminiFunctionCallPart(*event.ToolCall), event.ThoughtSignature)
			}
		case aistudio.EventExecutableCode:
			if event.ExecutableCode != nil {
				appendPart(map[string]any{"executableCode": map[string]any{
					"language": event.ExecutableCode.Language, "code": event.ExecutableCode.Code,
				}}, event.ThoughtSignature)
			}
		case aistudio.EventCodeExecutionResult:
			if event.CodeExecutionResult != nil {
				appendPart(map[string]any{
					"codeExecutionResult": geminiCodeExecutionResult(*event.CodeExecutionResult),
				}, event.ThoughtSignature)
			}
		case aistudio.EventMedia:
			if event.Media != nil {
				if linked := media.geminiParts(*event.Media, event.ThoughtSignature, textOpen); linked != nil {
					for _, part := range linked {
						appendPart(part, "")
					}
					textOpen = false
				} else if len(event.Media.Data) > 0 {
					appendPart(map[string]any{"inlineData": map[string]any{
						"mimeType": event.Media.MIME, "data": base64.StdEncoding.EncodeToString(event.Media.Data),
					}}, event.ThoughtSignature)
				} else if event.Media.URL != "" {
					appendPart(map[string]any{"fileData": map[string]any{
						"mimeType": event.Media.MIME, "fileUri": event.Media.URL, "displayName": event.Media.Name,
					}}, event.ThoughtSignature)
				}
			}
		}
		// 引用、搜索来源、用量、结束等事件不产生 part，也不打断正文合并：正文中途到达的引用原先会让随后的正文另起一个 part
	}
	// 前置签名挂到随后的第一个 part 上，前提是该 part 合并完仍没有签名。合并完再决定：新建 part 时就挂上的话，
	// 随后带签名的增量或单独到达的签名会覆盖它。
	// 该 part 已带签名时前置签名仍单独成 part，不覆盖已有签名；连续多个前置签名时随后的是签名 part，
	// 无法判断哪一个属于随后的内容，按原顺序各自单独成 part
	if leading && len(parts) > 1 {
		if _, signed := parts[1]["thoughtSignature"]; !signed {
			parts[1]["thoughtSignature"] = parts[0]["thoughtSignature"]
			parts = parts[1:]
		}
	}
	return parts
}

func geminiTextPart(event aistudio.Event) map[string]any {
	part := map[string]any{"text": event.Text}
	if event.Transcript == nil {
		return part
	}
	metadata := map[string]any{}
	if event.Transcript.Speaker != "" {
		metadata["speaker"] = event.Transcript.Speaker
	}
	if len(event.Transcript.Timestamps) > 0 {
		timestamps := make([]map[string]any, 0, len(event.Transcript.Timestamps))
		for _, timestamp := range event.Transcript.Timestamps {
			timestamps = append(timestamps, map[string]any{
				"start": geminiTranscriptDuration(timestamp.Start),
				"end":   geminiTranscriptDuration(timestamp.End),
			})
		}
		metadata["timestamps"] = timestamps
	}
	part["transcriptionMetadata"] = metadata
	return part
}

func geminiTranscriptDuration(duration aistudio.TranscriptDuration) map[string]int64 {
	return map[string]int64{"seconds": duration.Seconds, "nanos": duration.Nanos}
}

func geminiFunctionCallPart(call aistudio.FunctionCall) map[string]any {
	part := map[string]any{"functionCall": map[string]any{
		"id": call.ID, "name": call.Name, "args": call.Arguments,
	}}
	if call.ThoughtSignature != "" {
		part["thoughtSignature"] = call.ThoughtSignature
	}
	return part
}

func geminiSignedPart(part map[string]any, signature string) map[string]any {
	if signature != "" {
		part["thoughtSignature"] = signature
	}
	return part
}

// geminiSignaturePart 用空思考 part 承载没有内容可附着的独立签名。裸 {"thoughtSignature"} 没有任何数据字段，
// 客户端难以按普通 Part 处理；标为思考后归入思维链，回传时由 mapGeminiParts 还原为纯签名 Part
func geminiSignaturePart(signature string) map[string]any {
	return map[string]any{"text": "", "thought": true, "thoughtSignature": signature}
}

// geminiCodeExecutionResult 输出 codeExecutionResult。Gemini API 只有 outcome 与 output 两个字段：OUTCOME_OK 写 output，其余写 error
// （本服务一直这样输出）；Output 非空时（outcome 为 null 或不在表里，解码器把文本同时放进 Output 与 Error）也写 output，按标准字段读取的
// 客户端（new-api 的 Gemini 渠道、google-genai SDK）才读得到这段文本。表内 outcome 的输出不变
func geminiCodeExecutionResult(result aistudio.CodeExecutionResult) map[string]any {
	output := map[string]any{"outcome": result.Outcome}
	if result.Outcome == "OUTCOME_OK" || result.Output != "" {
		output["output"] = result.Output
	}
	if result.Outcome != "OUTCOME_OK" && (result.Error != "" || result.Output == "") {
		output["error"] = result.Error
	}
	return output
}

func geminiCitationMetadata(citations []aistudio.Citation) map[string]any {
	sources := make([]map[string]any, 0, len(citations))
	for _, citation := range citations {
		sources = append(sources, map[string]any{
			"uri": citation.URL, "title": citation.Title, "startIndex": citation.Start, "endIndex": citation.End,
		})
	}
	return map[string]any{"citationSources": sources}
}

func geminiGroundingMetadata(metadata aistudio.GroundingMetadata) map[string]any {
	output := map[string]any{}
	if metadata.SearchEntryPoint != nil {
		entry := map[string]any{}
		if metadata.SearchEntryPoint.RenderedContent != "" {
			entry["renderedContent"] = metadata.SearchEntryPoint.RenderedContent
		}
		if metadata.SearchEntryPoint.SDKBlob != "" {
			entry["sdkBlob"] = metadata.SearchEntryPoint.SDKBlob
		}
		output["searchEntryPoint"] = entry
	}
	if len(metadata.Chunks) > 0 {
		chunks := make([]map[string]any, 0, len(metadata.Chunks))
		for _, chunk := range metadata.Chunks {
			value := map[string]any{"uri": chunk.URI, "title": chunk.Title}
			switch chunk.Source {
			case "web":
				chunks = append(chunks, map[string]any{"web": value})
			case "retrieved_context":
				value["text"] = chunk.Text
				chunks = append(chunks, map[string]any{"retrievedContext": value})
			case "maps":
				value["text"] = chunk.Text
				value["placeId"] = chunk.PlaceID
				chunks = append(chunks, map[string]any{"maps": value})
			case "image":
				// 图片来源（Gemini API 的 GroundingChunk.Image）：sourceUri 为图片所在网页
				image := map[string]any{"sourceUri": chunk.URI}
				if chunk.Title != "" {
					image["title"] = chunk.Title
				}
				if chunk.Domain != "" {
					image["domain"] = chunk.Domain
				}
				// 图片自己的地址只在 Build 通道、NB3 范围有
				if chunk.ImageURI != "" {
					image["imageUri"] = chunk.ImageURI
				}
				chunks = append(chunks, map[string]any{"image": image})
			default:
				// 读不出来源的占位项（unknown）与没见过的来源：写空对象占住位置，groundingChunkIndices 照常对齐
				chunks = append(chunks, map[string]any{})
			}
		}
		output["groundingChunks"] = chunks
	}
	if len(metadata.Supports) > 0 {
		supports := make([]map[string]any, 0, len(metadata.Supports))
		for _, support := range metadata.Supports {
			value := map[string]any{
				"segment": map[string]any{
					"partIndex": support.Segment.PartIndex, "startIndex": support.Segment.StartIndex,
					"endIndex": support.Segment.EndIndex, "text": support.Segment.Text,
				},
			}
			// 没有来源下标（上游没给、给了空数组，或下标都读不出被跳过）时省略这一项，与官方 Gemini API 省略空的 repeated 字段一致
			// （原项目 v0.3.17）；原先照写，上游没给时输出 null、给了空数组时输出 []
			if len(support.ChunkIndices) > 0 {
				value["groundingChunkIndices"] = support.ChunkIndices
			}
			if len(support.ConfidenceScores) > 0 {
				value["confidenceScores"] = support.ConfidenceScores
			}
			supports = append(supports, value)
		}
		output["groundingSupports"] = supports
	}
	if metadata.DynamicRetrievalScore != nil {
		output["retrievalMetadata"] = map[string]any{
			"googleSearchDynamicRetrievalScore": *metadata.DynamicRetrievalScore,
		}
	}
	if len(metadata.WebSearchQueries) > 0 {
		output["webSearchQueries"] = metadata.WebSearchQueries
	}
	if len(metadata.ImageSearchQueries) > 0 {
		output["imageSearchQueries"] = metadata.ImageSearchQueries
	}
	if metadata.MapsWidgetContextToken != "" {
		output["googleMapsWidgetContextToken"] = metadata.MapsWidgetContextToken
	}
	return output
}

func geminiFinishReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "", "stop", "stop_sequence":
		return "STOP"
	case "unspecified":
		return "FINISH_REASON_UNSPECIFIED"
	case "max_tokens", "max_output_tokens", "length", "continuation":
		return "MAX_TOKENS"
	case "safety", "content_filter", "blocked":
		return "SAFETY"
	case "recitation":
		return "RECITATION"
	case "language":
		return "LANGUAGE"
	case "other":
		return "OTHER"
	case "blocklist":
		return "BLOCKLIST"
	case "prohibited_content":
		return "PROHIBITED_CONTENT"
	case "spii":
		return "SPII"
	case "malformed_function_call":
		return "MALFORMED_FUNCTION_CALL"
	case "image_safety":
		return "IMAGE_SAFETY"
	case "unexpected_tool_call":
		return "UNEXPECTED_TOOL_CALL"
	case "too_many_tool_calls":
		return "TOO_MANY_TOOL_CALLS"
	case "image_prohibited_content":
		return "IMAGE_PROHIBITED_CONTENT"
	case "image_other":
		return "IMAGE_OTHER"
	case "no_image":
		return "NO_IMAGE"
	case "image_recitation":
		return "IMAGE_RECITATION"
	case "missing_thought_signature":
		// Gemini API FinishReason 的官方枚举名（编号 18，与 AI Studio 的编号相同）；原先报成 OTHER，客户端分不出是缺少思考签名
		return "MISSING_THOUGHT_SIGNATURE"
	case "malformed_response":
		// Gemini API FinishReason 的官方枚举名（编号 19，与 AI Studio 的编号相同）；原先报成 OTHER（Playground 另以 finishMessage
		// 写出 AI Studio finish reason 19）
		return "MALFORMED_RESPONSE"
	default:
		return "OTHER"
	}
}

// 抗截断救不回、按 max_tokens 体面结束时写进 finishMessage 的说明（docs/anti-truncation.md 3.15）：按 provider_finish_reason 的原因各用一句，
// 优先于上游的 finishMessage。不对 malformed_response 也写 interrupted（免得说得不如实）；都不含 new-api 的自动禁用关键词
const (
	// geminiInterruptedFinishMessage 为断流类（断流、浏览器无回应、空闲期限、504、4xx、期限等，interrupted）
	geminiInterruptedFinishMessage = "Response was interrupted upstream; partial output returned."
	// geminiMalformedResponseFinishMessage 为 MALFORMED_RESPONSE 第二次出现（malformed_response）
	geminiMalformedResponseFinishMessage = "Response ended with a malformed upstream response; partial output returned."
	// geminiPolicyFrameFinishMessage 为策略提示帧嫌疑（policy_frame）
	geminiPolicyFrameFinishMessage = "Response stopped after a suspected upstream notice frame; partial output returned."
	// geminiEarlyFinishMessageFormat 为其余原因（other、unspecified、malformed_function_call、unexpected_tool_call、too_many_tool_calls、
	// missing_thought_signature），%s 为原因
	geminiEarlyFinishMessageFormat = "Response ended early upstream (%s); partial output returned."
)

// geminiProviderFinishMessage 返回抗截断救不回时按原因写进 finishMessage 的说明
func geminiProviderFinishMessage(reason string) string {
	switch reason {
	case aistudio.ProviderReasonInterrupted:
		return geminiInterruptedFinishMessage
	case aistudio.ProviderReasonMalformedResponse:
		return geminiMalformedResponseFinishMessage
	case aistudio.ProviderReasonPolicyFrame:
		return geminiPolicyFrameFinishMessage
	}
	return fmt.Sprintf(geminiEarlyFinishMessageFormat, reason)
}

// setGeminiFinish 写入终止原因；抗截断救不回时 finishMessage 按真实原因写一句说明（见 geminiProviderFinishMessage），否则上游给出
// finishMessage 时原样作为 finishMessage，没有时只为 missing_thought_signature 与无法映射的 provider_* 原因补一段说明
func setGeminiFinish(candidate map[string]any, result *generationResult) {
	reason := result.finishReason
	candidate["finishReason"] = geminiFinishReason(reason)
	normalized := strings.ToLower(strings.TrimSpace(reason))
	if provider := strings.ToLower(strings.TrimSpace(result.providerReason)); provider != "" {
		candidate["finishMessage"] = geminiProviderFinishMessage(provider)
	} else if message := upstreamFinishMessage(result.events); message != "" {
		candidate["finishMessage"] = message
	} else if normalized == "missing_thought_signature" {
		candidate["finishMessage"] = "Missing thought signature"
	} else if strings.HasPrefix(normalized, "provider_") {
		candidate["finishMessage"] = "AI Studio finish reason " + strings.TrimPrefix(normalized, "provider_")
	}
}

// upstreamFinishMessage 返回最后一个终止事件携带的上游 finishMessage，没有时为空
func upstreamFinishMessage(events []aistudio.Event) string {
	for index := len(events) - 1; index >= 0; index-- {
		if events[index].Kind == aistudio.EventFinish {
			return events[index].FinishMessage
		}
	}
	return ""
}

// geminiUsage 输出 usageMetadata。上游给了按模态的明细时（只有 Build 通道、NB3 范围，见 aistudio.Usage.Details）按官方的字段名原样带上，
// 没给的一项不写
func geminiUsage(usage *aistudio.Usage) map[string]any {
	output := map[string]any{
		"promptTokenCount":        usage.InputTokens,
		"candidatesTokenCount":    usage.OutputTokens,
		"thoughtsTokenCount":      usage.ReasoningTokens,
		"toolUsePromptTokenCount": usage.ToolTokens,
		"totalTokenCount":         usage.TotalTokens,
	}
	if usage.Details == nil {
		return output
	}
	for field, tokens := range map[string][]aistudio.ModalityTokens{
		"promptTokensDetails": usage.Details.Input, "candidatesTokensDetails": usage.Details.Output,
		"toolUsePromptTokensDetails": usage.Details.Tool,
	} {
		if len(tokens) == 0 {
			continue
		}
		details := make([]map[string]any, 0, len(tokens))
		for _, count := range tokens {
			details = append(details, map[string]any{"modality": count.Modality, "tokenCount": count.Tokens})
		}
		output[field] = details
	}
	return output
}

// geminiChunkWriter 输出 streamGenerateContent 的分块：带 alt=sse 时为 SSE；
// 不带时与官方一致，为逐块写出的 JSON 数组（原先一律返回 SSE，按官方默认格式解析的客户端读不出来）
type geminiChunkWriter struct {
	w     http.ResponseWriter
	sse   bool
	wrote bool
	// dataHeartbeat 为数据型心跳（STREAM_DATA_HEARTBEAT，见 streamDataHeartbeat；官方 SDK 直连时不用，见 officialGeminiSDK）：
	// SSE 下每次心跳都写一块空候选块（heartbeatChunk），首个事件还没到就提交响应头时提交时也写一块；JSON 数组模式不受影响，仍写换行
	dataHeartbeat bool
	// responseID、model 为本流各块的 responseId 与 modelVersion，心跳块与它们一致
	responseID string
	model      string
	// ctx 为请求的 context（streamGemini 设置）：提交响应头之后才决定改用其他模型（额度用完）时，之后的心跳块按实际使用的模型（见 servedModel）
	ctx context.Context
	// thought 记录本流上一块是不是思考（thought:true 的 part）：心跳块随之用空思考 part，中转转成的空增量与上一块同类，
	// 客户端的思考界面状态不变（正在思考时不会被当成开始正文）
	thought bool
}

// newGeminiChunkWriter 写出流式响应头。dataHeartbeat 为真、为 SSE 且首个事件还没到（eventReady 为假，等待到时先提交响应头）时随即写一块心跳，
// 中转收到第一条 data 就把响应头转给它的客户端；首个事件已到时真实数据紧随其后，不写这一块（快速返回的流里没有心跳块）
func newGeminiChunkWriter(
	w http.ResponseWriter, r *http.Request, responseID string, model string, dataHeartbeat bool, eventReady bool,
) (*geminiChunkWriter, error) {
	writer := &geminiChunkWriter{
		w: w, sse: strings.EqualFold(r.URL.Query().Get("alt"), "sse"), responseID: responseID, model: model,
	}
	if writer.sse {
		writer.dataHeartbeat = dataHeartbeat
		if err := streamHeaders(w); err != nil {
			return nil, err
		}
		if writer.dataHeartbeat && !eventReady {
			if err := writer.chunk(writer.heartbeatChunk()); err != nil {
				return nil, err
			}
		}
		return writer, nil
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, "["); err != nil {
		return nil, err
	}
	return writer, http.NewResponseController(w).Flush()
}

func (writer *geminiChunkWriter) chunk(payload any) error {
	if writer.sse {
		return writeSSE(writer.w, "", payload)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	separator := "\r\n"
	if writer.wrote {
		separator = ",\r\n"
	}
	writer.wrote = true
	if _, err := io.WriteString(writer.w, separator+string(data)); err != nil {
		return err
	}
	return http.NewResponseController(writer.w).Flush()
}

// heartbeat 保持连接。SSE 下开启数据型心跳时写一块空候选块（见 heartbeatChunk）；关闭时与 JSON 数组模式一样只写一个换行：
// JSON 数组元素之间的空白不影响解析；SSE 下空行不构成事件，官方 SDK 与 new-api 都直接跳过（所以传不到 new-api 后面的客户端）。
// SSE 注释 ": ping" 不能用：google-genai Python SDK 把不以 "data: " 开头的行当作分行的 JSON 错误体拼接解析，
// 注释行会被当成 JSON 解码失败，整个流报 UnknownApiResponseError
func (writer *geminiChunkWriter) heartbeat() error {
	if writer.sse && writer.dataHeartbeat {
		return writer.chunk(writer.heartbeatChunk())
	}
	if _, err := io.WriteString(writer.w, "\n"); err != nil {
		return err
	}
	return http.NewResponseController(writer.w).Flush()
}

// heartbeatChunk 返回数据型心跳块：responseId、modelVersion 与本流其他块一致，唯一的 part 为空文本（上一块是思考时为空思考），
// 不带 finishReason 与 usageMetadata。官方 SDK 把它当作没有内容的一块；new-api 把它转成 delta.content=""（空思考为
// delta.reasoning_content=""）的增量原样写给它的客户端，与它自己在流开头写的 role 块（content 同样为 ""）同形，
// 没有 finishReason 不会被当成回复结束，也不计入用量
func (writer *geminiChunkWriter) heartbeatChunk() map[string]any {
	if writer.ctx != nil {
		writer.model = servedModel(writer.ctx, writer.model)
	}
	part := map[string]any{"text": ""}
	if writer.thought {
		part["thought"] = true
	}
	return map[string]any{"responseId": writer.responseID, "modelVersion": writer.model, "candidates": []any{geminiStreamCandidate(part)}}
}

// observe 记下本流刚写出的一块是不是思考，供随后的心跳块沿用；不带 part 的块（搜索来源、引用）不改变记录
func (writer *geminiChunkWriter) observe(kind aistudio.EventKind) {
	switch kind {
	case aistudio.EventGrounding, aistudio.EventCitation:
	case aistudio.EventReasoning, aistudio.EventThoughtSignature:
		writer.thought = true
	default:
		writer.thought = false
	}
}

func (writer *geminiChunkWriter) close() {
	if !writer.sse {
		_, _ = io.WriteString(writer.w, "\r\n]")
		_ = http.NewResponseController(writer.w).Flush()
	}
}

// streamGemini 输出 Gemini 流式响应；eventReady 为写出响应头前已收到首个事件（见 generateStream）
func (s *server) streamGemini(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, events <-chan aistudio.Event, eventReady bool) {
	dataHeartbeat := s.config.streamDataHeartbeat() && !officialGeminiSDK(r)
	chunks, err := newGeminiChunkWriter(w, r, request.ID, responseModel(request), dataHeartbeat, eventReady)
	if err != nil {
		return
	}
	chunks.ctx = r.Context()
	signatureScope := s.thoughtSignatureScope(r.Context(), request.Model)
	defer chunks.close()
	media := s.mediaOutputFor(r)
	// textOpen 记录已输出的正文没有以换行结尾，随后的媒体链接先换行
	textOpen := false
	result, err := consumeStreamEvents(r.Context(), events, media.joinStreamAudio(func(event aistudio.Event) error {
		// 提交响应头之后才决定改用其他模型（额度用完）时，之后的块与签名登记按实际使用的模型
		if model := servedModel(r.Context(), request.Model); model != request.Model {
			request.Model = model
			signatureScope = s.thoughtSignatureScope(r.Context(), model)
		}
		response := map[string]any{"responseId": request.ID, "modelVersion": responseModel(request)}
		switch event.Kind {
		case aistudio.EventText:
			if event.Text != "" {
				textOpen = !strings.HasSuffix(event.Text, "\n")
			}
			response["candidates"] = []any{geminiStreamCandidate(geminiSignedPart(geminiTextPart(event), event.ThoughtSignature))}
		case aistudio.EventReasoning:
			response["candidates"] = []any{geminiStreamCandidate(geminiSignedPart(map[string]any{"text": event.Text, "thought": true}, event.ThoughtSignature))}
		case aistudio.EventToolCall:
			if event.ToolCall == nil {
				return nil
			}
			// 记下输出的函数调用：new-api 回程丢掉签名，下一轮按调用 ID 还原（见 handleGeminiAction）
			call := *event.ToolCall
			call.ThoughtSignature = firstNonEmpty(call.ThoughtSignature, event.ThoughtSignature)
			s.thoughtSignatures.Remember(signatureScope, []aistudio.FunctionCall{call})
			response["candidates"] = []any{geminiStreamCandidate(geminiSignedPart(geminiFunctionCallPart(*event.ToolCall), event.ThoughtSignature))}
		case aistudio.EventExecutableCode:
			if event.ExecutableCode == nil {
				return nil
			}
			part := map[string]any{"executableCode": map[string]any{
				"language": event.ExecutableCode.Language, "code": event.ExecutableCode.Code,
			}}
			response["candidates"] = []any{geminiStreamCandidate(geminiSignedPart(part, event.ThoughtSignature))}
		case aistudio.EventCodeExecutionResult:
			if event.CodeExecutionResult == nil {
				return nil
			}
			part := map[string]any{
				"codeExecutionResult": geminiCodeExecutionResult(*event.CodeExecutionResult),
			}
			response["candidates"] = []any{geminiStreamCandidate(geminiSignedPart(part, event.ThoughtSignature))}
		case aistudio.EventGrounding:
			if event.Grounding == nil {
				return nil
			}
			response["candidates"] = []any{map[string]any{
				"index": 0, "groundingMetadata": geminiGroundingMetadata(*event.Grounding),
			}}
		case aistudio.EventCitation:
			if event.Citation == nil {
				return nil
			}
			response["candidates"] = []any{map[string]any{
				"index": 0, "citationMetadata": geminiCitationMetadata([]aistudio.Citation{*event.Citation}),
			}}
		case aistudio.EventMedia:
			if event.Media == nil {
				return nil
			}
			// 链接文本与 fileData 放在同一块里，文本在前：只读每块第一个 part 文本的中转也能拿到链接
			if linked := media.geminiParts(*event.Media, event.ThoughtSignature, textOpen); linked != nil {
				textOpen = false
				response["candidates"] = []any{map[string]any{
					"index": 0, "content": map[string]any{"role": "model", "parts": []any{linked[0], linked[1]}},
				}}
				chunks.observe(event.Kind)
				return chunks.chunk(response)
			}
			var part map[string]any
			if len(event.Media.Data) > 0 {
				part = map[string]any{"inlineData": map[string]any{
					"mimeType": event.Media.MIME, "data": base64.StdEncoding.EncodeToString(event.Media.Data),
				}}
			} else if event.Media.URL != "" {
				part = map[string]any{"fileData": map[string]any{
					"mimeType": event.Media.MIME, "fileUri": event.Media.URL, "displayName": event.Media.Name,
				}}
			} else {
				return nil
			}
			response["candidates"] = []any{geminiStreamCandidate(geminiSignedPart(part, event.ThoughtSignature))}
		case aistudio.EventThoughtSignature:
			if event.ThoughtSignature == "" {
				return nil
			}
			response["candidates"] = []any{geminiStreamCandidate(geminiSignaturePart(event.ThoughtSignature))}
		default:
			return nil
		}
		chunks.observe(event.Kind)
		return chunks.chunk(response)
	}), chunks.heartbeat)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			_ = chunks.chunk(geminiStreamError(w, err))
		}
		return
	}
	// 最后一块同样报告请求的模型名（见 responseModel），不换成上游报告的实际服务模型版本
	model := responseModel(request)
	candidate := map[string]any{"index": 0}
	setGeminiFinish(candidate, &result)
	final := map[string]any{
		"responseId": request.ID, "modelVersion": model,
		"candidates": []any{candidate},
	}
	if result.usage != nil {
		final["usageMetadata"] = geminiUsage(result.usage)
	}
	_ = chunks.chunk(final)
}

func geminiStreamCandidate(part map[string]any) map[string]any {
	return map[string]any{"index": 0, "content": map[string]any{"role": "model", "parts": []any{part}}}
}

// nonEmptyGeminiParts 去掉不含任何数据的分段（如 {} 或 {"text": null}）。系统指令里出现这种空分段时原先整个请求
// 返回 400 "parts[0] must contain exactly one data field"，空分段本身没有内容，忽略即可
func nonEmptyGeminiParts(parts []geminiPart) []geminiPart {
	kept := make([]geminiPart, 0, len(parts))
	for _, part := range parts {
		if part.Text == nil && part.inline() == nil && part.file() == nil && part.FunctionCall == nil &&
			part.FunctionResponse == nil && part.ExecutableCode == nil && part.CodeExecutionResult == nil &&
			part.ThoughtSignature == "" {
			continue
		}
		kept = append(kept, part)
	}
	return kept
}

// geminiSmallBodyLimit 以内的请求体先读进内存，便于在出错时列出顶层字段
const geminiSmallBodyLimit = 64 << 10

// normalizeVariants 解码 generationConfig，并把兼容写法合并到标准字段：countTokens 的 generateContentRequest 包装、snake_case 字段名。
// 两种写法同时出现时以 camelCase 为准；generationConfig 与 generation_config 都写时逐个字段合并（见 mergeConfig）
func (request *geminiRequest) normalizeVariants() error {
	if err := request.decodeGenerationConfig(); err != nil {
		return err
	}
	// 包装写法可能嵌套（如 requests 里再包 generateContentRequest），最多解开几层
	for depth := 0; depth < 3 && len(request.Contents) == 0 && request.SystemInstruction == nil &&
		request.SystemInstructionSnake == nil; depth++ {
		switch {
		case request.GenerateContentRequest != nil:
			*request = *request.GenerateContentRequest
		case len(request.Requests) == 1:
			*request = request.Requests[0]
		case len(request.Requests) > 1:
			return fmt.Errorf("requests contains %d items; generateContent accepts one request per call", len(request.Requests))
		default:
			depth = 3
		}
	}
	request.GenerateContentRequest = nil
	request.Requests = nil
	if len(request.Contents) == 0 && request.Content != nil {
		request.Contents = []geminiContent{*request.Content}
	}
	request.Content = nil
	if request.SystemInstruction == nil && request.SystemInstructionSnake != nil {
		request.SystemInstruction = request.SystemInstructionSnake
	}
	if request.SafetySettings == nil && request.SafetySettingsSnake != nil {
		request.SafetySettings = request.SafetySettingsSnake
	}
	request.SafetySettingsSnake = nil
	if geminiRawObjectPresent(request.GenerationConfigSnake) {
		if !reflect.ValueOf(request.GenerationConfig).IsZero() {
			if err := request.mergeGenerationConfigSnake(); err != nil {
				return err
			}
		} else if err := decodeSnakeJSON(request.GenerationConfigSnake, &request.GenerationConfig); err != nil {
			return fmt.Errorf("generation_config: %w", err)
		}
	}
	request.GenerationConfigRaw, request.GenerationConfigSnake = nil, nil
	if geminiRawObjectPresent(request.ToolConfigSnake) && reflect.ValueOf(request.ToolConfig).IsZero() {
		if err := decodeSnakeJSON(request.ToolConfigSnake, &request.ToolConfig); err != nil {
			return fmt.Errorf("tool_config: %w", err)
		}
	}
	return nil
}

// decodeSnakeJSON 把对象里的 snake_case 键名转成 camelCase 后解码；只用于 generation_config 这类小对象。
// 结构化输出的 schema（response_schema 等）里是用户自己定义的属性名，原样保留；两种写法都有的字段先由 camelizeConfig 按同一规则合并
func decodeSnakeJSON(raw json.RawMessage, target any) error {
	raw, err := camelizeConfig(raw)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	converted, err := json.Marshal(camelizeKeys(value))
	if err != nil {
		return err
	}
	return json.Unmarshal(converted, target)
}

func camelizeKeys(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			name := snakeToCamel(key)
			// responseFormat.text.schema 同样是用户定义的 Schema，原样保留
			if userSchemaKey(name) {
				result[name] = item
				continue
			}
			result[name] = camelizeKeys(item)
		}
		return result
	case []any:
		for index, item := range typed {
			typed[index] = camelizeKeys(item)
		}
		return typed
	}
	return value
}

func snakeToCamel(key string) string {
	if !strings.Contains(key, "_") {
		return key
	}
	parts := strings.Split(key, "_")
	for index := 1; index < len(parts); index++ {
		if parts[index] != "" {
			parts[index] = strings.ToUpper(parts[index][:1]) + parts[index][1:]
		}
	}
	return strings.Join(parts, "")
}

// geminiTopLevelKeys 列出请求体的顶层字段名（不含内容）
func geminiTopLevelKeys(body []byte) string {
	if len(body) == 0 {
		return "请求体较大，未列出"
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return "不是 JSON 对象"
	}
	if len(fields) == 0 {
		return "空对象"
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

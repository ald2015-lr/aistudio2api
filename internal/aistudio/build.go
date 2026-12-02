package aistudio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// buildProxyStreamedMethod 表示 Build 应用流式代理 RPC
const buildProxyStreamedMethod = "ProxyStreamedCall"

// buildProxyUnaryMethod 表示 Build 应用单次代理 RPC
const buildProxyUnaryMethod = "ProxyUnaryCall"

// buildProofField 表示 ProxyRequest 中 WAA proof 的 protobuf field
const buildProofField = 3

// buildThinkingLevels 把 thinking level 枚举换算为 Gemini API 名称。Build 编码读的是 encodeGenerationConfig 已换算成请求编号的
// GenerationConfig（Extra High 为 6，见 wireThinkingLevel）；ListModels 编号 5 同样认作 EXTRA_HIGH，两种编号都能换算
var buildThinkingLevels = map[int64]string{
	1: "LOW", 2: "MEDIUM", 3: "HIGH", 4: "MINIMAL", extraHighThinkingLevel: "EXTRA_HIGH", extraHighThinkingWire: "EXTRA_HIGH",
}

// buildModelDefaults 返回 Build 独有模型按目录推导的生成默认值
func buildModelDefaults(model Model) GenerationDefaults {
	thinking := model.Capabilities["thinking"]
	return GenerationDefaults{MaxOutputTokens: model.OutputTokenLimit, Thinking: thinking, ThinkingLevel: thinking}
}

// EncodeBuildGenerateRequest 编码 Build 代理转发的 Gemini API 路径与 JSON 请求体，unary 使用 generateContent
func EncodeBuildGenerateRequest(request GenerateRequest, defaults GenerationDefaults, imageRoute bool, unary bool) (string, []byte, error) {
	request.Config = applyOutputFloor(request.Config, request.MinOutputTokens, defaults.MaxOutputTokens)
	model := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if model == "" {
		return "", nil, fmt.Errorf("Build 请求缺少模型")
	}
	contents, err := encodeBuildContents(request.Contents)
	if err != nil {
		return "", nil, err
	}
	if len(contents) == 0 {
		return "", nil, fmt.Errorf("%w: GenerateContent contents 不能为空", ErrInvalidArgument)
	}
	body := map[string]any{"contents": contents}
	if system := strings.TrimSpace(request.System); system != "" {
		body["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": request.System}}}
	}
	tools, serverSide, err := encodeBuildTools(request.Tools)
	if err != nil {
		return "", nil, err
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	toolConfig := map[string]any{}
	if serverSide {
		toolConfig["includeServerSideToolInvocations"] = true
	}
	if calling := buildFunctionCallingConfig(request.Tools); calling != nil {
		toolConfig["functionCallingConfig"] = calling
	}
	if len(toolConfig) > 0 {
		body["toolConfig"] = toolConfig
	}
	config, err := encodeBuildGenerationConfig(request.Config, defaults)
	if err != nil {
		return "", nil, err
	}
	if len(config) > 0 {
		body["generationConfig"] = config
	}
	// 与 Playground 相同的安全设置：非图片模型默认四类 OFF，客户端阈值只覆盖对应类别；图片路由只发送客户端列出的类别
	if settings := encodeBuildSafetySettings(resolveSafetySettings(request.SafetySettings, imageRoute)); settings != nil {
		body["safetySettings"] = settings
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", nil, fmt.Errorf("编码 Build 请求: %w", err)
	}
	if unary {
		return "/v1beta/models/" + model + ":generateContent", encoded, nil
	}
	return "/v1beta/models/" + model + ":streamGenerateContent", encoded, nil
}

// EncodeBuildProxyRequest 编码代理请求：ProxyStreamedCall 为 [路径, 请求体, WAA proof]，ProxyUnaryCall 追加 HTTP 方法
func EncodeBuildProxyRequest(path string, body []byte, unary bool) ([]byte, error) {
	if unary {
		return json.Marshal([]any{path, string(body), nil, http.MethodPost})
	}
	return json.Marshal([]any{path, string(body), nil})
}

// buildUsesUnary 判断模型是否需要订阅权益；权益头只随 ProxyUnaryCall 发送，这类模型经单次代理调用
func buildUsesUnary(model Model) bool {
	return len(model.AccessModes) > 0 && !modelAllowedByTier(model, BenefitTierFree)
}

// BuildUsesUnary 判断模型在 Build 通道是否只能经单次代理调用（整段回复生成完才一次返回，不能流式输出）
func BuildUsesUnary(model Model) bool {
	return buildUsesUnary(model)
}

// buildBindingPrompt 从 Build 代理请求体取出 WAA binding：路径与请求体以空格连接
func buildBindingPrompt(body []byte) (string, error) {
	var wire []any
	if err := json.Unmarshal(body, &wire); err != nil || len(wire) < 2 {
		return "", fmt.Errorf("Build 代理请求不是 [路径, 请求体] 数组")
	}
	path, pathOK := wire[0].(string)
	request, requestOK := wire[1].(string)
	if !pathOK || !requestOK {
		return "", fmt.Errorf("Build 代理请求路径或请求体不是字符串")
	}
	return path + " " + request, nil
}

func encodeBuildContents(contents []Content) ([]any, error) {
	wire := make([]any, 0, len(contents))
	var pendingCalls []FunctionCall
	for index, content := range contents {
		if len(content.Parts) == 0 {
			continue
		}
		if content.Role == RoleUser && !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			pendingCalls = nil
		}
		content = attachYouTubeMedia(content)
		role := "user"
		switch content.Role {
		case RoleUser, RoleTool:
		case RoleAssistant:
			role = "model"
		default:
			return nil, fmt.Errorf("未知 content role %q", content.Role)
		}
		parts := make([]any, 0, len(content.Parts))
		for partIndex, part := range content.Parts {
			if part.FunctionCall != nil {
				pendingCalls = append(pendingCalls, *part.FunctionCall)
			}
			// 与 Playground（encodeContent）相同：先按调用 ID、再按唯一待返回调用关联函数结果，缺少名称时补上调用的名称；
			// 关联上的调用从待返回列表删除。原先不删，同一轮有两个调用时，第一个结果按 ID 关联后第二个不带 ID 的结果
			// 仍面对两个待返回调用，无法关联而报错
			if result := part.FunctionResult; result != nil {
				matched := slices.IndexFunc(pendingCalls, func(call FunctionCall) bool { return result.ID != "" && call.ID == result.ID })
				if matched < 0 && len(pendingCalls) == 1 && (result.Name == "" || result.Name == pendingCalls[0].Name) {
					matched = 0
				}
				if matched >= 0 {
					if result.Name == "" {
						part.FunctionResult = cloneFunctionResult(result)
						part.FunctionResult.Name = pendingCalls[matched].Name
					}
					pendingCalls = slices.Delete(pendingCalls, matched, matched+1)
				}
			}
			encoded, err := encodeBuildPart(part)
			if err != nil {
				return nil, fmt.Errorf("编码 content %d part %d: %w", index, partIndex, err)
			}
			parts = append(parts, encoded)
		}
		wire = append(wire, map[string]any{"role": role, "parts": parts})
	}
	return wire, nil
}

func encodeBuildPart(part Part) (map[string]any, error) {
	wire := map[string]any{}
	signature := part.ThoughtSignature
	switch {
	case part.Text != "":
		wire["text"] = part.Text
		if metadata := part.SpeechMetadata; metadata != nil && (metadata.Speaker != "" || metadata.Style != "") {
			speech := map[string]any{}
			if metadata.Speaker != "" {
				speech["speaker"] = metadata.Speaker
			}
			if metadata.Style != "" {
				speech["style"] = metadata.Style
			}
			wire["speechMetadata"] = speech
		}
		if part.Thought {
			wire["thought"] = true
		}
	case part.InlineData != nil:
		if part.InlineData.MIME == "" || len(part.InlineData.Data) == 0 {
			return nil, fmt.Errorf("inline data 缺少 MIME 或数据")
		}
		wire["inlineData"] = map[string]any{"mimeType": part.InlineData.MIME, "data": base64.StdEncoding.EncodeToString(part.InlineData.Data)}
	case part.ExternalMedia != nil:
		if part.ExternalMedia.MIME == "" || part.ExternalMedia.URL == "" {
			return nil, fmt.Errorf("外部媒体缺少 MIME 或 URL")
		}
		wire["fileData"] = map[string]any{"mimeType": part.ExternalMedia.MIME, "fileUri": part.ExternalMedia.URL}
	case part.File != nil:
		return nil, fmt.Errorf("Build 通道不接受 Drive 文件引用")
	case part.FunctionCall != nil:
		if err := validateFunctionCall(part.FunctionCall); err != nil {
			return nil, err
		}
		arguments, err := buildJSONObject(part.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("function call arguments: %w", err)
		}
		// 函数名与声明一样截短（见 wireFunctionName）
		call := map[string]any{"name": wireFunctionName(part.FunctionCall.Name), "args": arguments}
		if id := upstreamCallID(part.FunctionCall.ID); id != "" {
			call["id"] = id
		}
		wire["functionCall"] = call
		if signature == "" {
			signature = part.FunctionCall.ThoughtSignature
		}
		if signature == "" {
			signature = "skip_thought_signature_validator"
		}
	case part.FunctionResult != nil:
		if part.FunctionResult.Name == "" {
			return nil, fmt.Errorf("function result 缺少名称且无法唯一关联调用")
		}
		response, err := buildJSONObject(part.FunctionResult.Content)
		if err != nil {
			return nil, fmt.Errorf("function result content: %w", err)
		}
		result := map[string]any{"name": wireFunctionName(part.FunctionResult.Name), "response": response}
		if id := upstreamCallID(part.FunctionResult.ID); id != "" {
			result["id"] = id
		}
		wire["functionResponse"] = result
	case part.ExecutableCode != nil:
		wire["executableCode"] = map[string]any{"language": part.ExecutableCode.Language, "code": part.ExecutableCode.Code}
	case part.CodeExecutionResult != nil:
		output := part.CodeExecutionResult.Output
		if part.CodeExecutionResult.Outcome != "OUTCOME_OK" {
			output = part.CodeExecutionResult.Error
		}
		result := map[string]any{"outcome": part.CodeExecutionResult.Outcome}
		if output != "" {
			result["output"] = output
		}
		wire["codeExecutionResult"] = result
	case signature != "":
		wire["text"] = ""
	default:
		return nil, fmt.Errorf("part 必须且只能设置一种内容")
	}
	if signature != "" {
		wire["thoughtSignature"] = signature
	}
	return wire, nil
}

// buildJSONObject 把 JSON 值转成 Gemini API Struct，非对象值放在 result 字段
func buildJSONObject(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	var value any
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return nil, err
	}
	if object, ok := value.(map[string]any); ok {
		return object, nil
	}
	return map[string]any{"result": value}, nil
}

func encodeBuildTools(tools Tools) ([]any, bool, error) {
	switch tools.ToolConfig.Mode {
	case "none":
		return nil, false, nil
	case "", "auto", "required", "validated":
	default:
		return nil, false, fmt.Errorf("未知 tool choice %q", tools.ToolConfig.Mode)
	}
	var wire []any
	if len(tools.Functions) > 0 {
		declarations := make([]any, 0, len(tools.Functions))
		for index, declaration := range tools.Functions {
			if declaration.Name == "" {
				return nil, false, fmt.Errorf("function declaration %d 缺少名称", index)
			}
			// 超过 63 字节的函数名与 Playground 一样截短后发送（Gemini API 的函数名同样有长度上限），回传的调用换回原名（见 wireFunctionName）
			encoded := map[string]any{"name": wireFunctionName(declaration.Name)}
			if declaration.Description != "" {
				encoded["description"] = declaration.Description
			}
			// required 列出的未定义属性补上 {}，上游不再以 property is not defined 拒绝（超过大小上限的 Schema 原样发送）；
			// Gemini 入口 parameters 的 OpenAPI 写法（类型大写、nullable）先转成 JSON Schema，见 openAPISchemaAsJSONSchema
			encoded["parametersJsonSchema"] = defineRequiredProperties(openAPISchemaAsJSONSchema(normalizeFunctionParameters(declaration.Parameters)))
			declarations = append(declarations, encoded)
		}
		wire = append(wire, map[string]any{"functionDeclarations": declarations})
	}
	search := GoogleSearchOptions{}
	searchRequested := tools.GoogleSearch != nil
	if tools.GoogleSearch != nil {
		search = *tools.GoogleSearch
	}
	serverSide := false
	for _, name := range tools.Google {
		switch name {
		case "google_search", "image_search":
			searchRequested = true
			search.WebSearch = search.WebSearch || name == "google_search"
			search.ImageSearch = search.ImageSearch || name == "image_search"
		case "code_execution":
			wire = append(wire, map[string]any{"codeExecution": map[string]any{}})
		case "url_context":
			wire = append(wire, map[string]any{"urlContext": map[string]any{}})
		case "google_maps":
			wire = append(wire, map[string]any{"googleMaps": map[string]any{}})
		default:
			return nil, false, fmt.Errorf("未知 Google tool %q", name)
		}
		serverSide = true
	}
	if searchRequested {
		serverSide = true
		options := map[string]any{}
		if search.ImageSearch {
			types := map[string]any{"imageSearch": map[string]any{}}
			if search.WebSearch {
				types["webSearch"] = map[string]any{}
			}
			options["searchTypes"] = types
		}
		if search.TimeRange != nil {
			timeRange := map[string]any{}
			if !search.TimeRange.StartTime.IsZero() {
				timeRange["startTime"] = search.TimeRange.StartTime.UTC().Format(time.RFC3339)
			}
			if !search.TimeRange.EndTime.IsZero() {
				timeRange["endTime"] = search.TimeRange.EndTime.UTC().Format(time.RFC3339)
			}
			options["timeRangeFilter"] = timeRange
		}
		wire = append(wire, map[string]any{"googleSearch": options})
	}
	return wire, serverSide && len(tools.Functions) > 0, nil
}

// encodeBuildGenerationConfig 复用 Playground 的参数校验与默认值，并转换为 Gemini API 字段
func encodeBuildGenerationConfig(config GenerationConfig, defaults GenerationDefaults) (map[string]any, error) {
	validationConfig := config
	validationConfig.ResponseSchema = nil
	wire, err := encodeGenerationConfig(validationConfig, defaults)
	if err != nil {
		return nil, err
	}
	encoded := map[string]any{}
	if len(config.StopSequences) > 0 {
		encoded["stopSequences"] = config.StopSequences
	}
	fields := []struct {
		index int
		name  string
	}{{3, "maxOutputTokens"}, {4, "temperature"}, {5, "topP"}, {6, "topK"}, {18, "seed"}}
	for _, field := range fields {
		if field.index < len(wire) && wire[field.index] != nil {
			encoded[field.name] = wire[field.index]
		}
	}
	if config.ResponseMIMEType != "" {
		encoded["responseMimeType"] = config.ResponseMIMEType
	}
	if len(wire) > 17 && wire[17] != nil {
		// 与 Playground 同一校验，Build 发送 Gemini API 枚举名
		encoded["mediaResolution"] = strings.ToUpper(strings.TrimSpace(config.MediaResolution))
	}
	if len(bytes.TrimSpace(config.ResponseSchema)) > 0 {
		encoded["responseJsonSchema"] = json.RawMessage(config.ResponseSchema)
	}
	if config.ResponseModalities != nil {
		modalities := make([]string, 0, len(config.ResponseModalities))
		for _, modality := range config.ResponseModalities {
			modalities = append(modalities, strings.ToUpper(strings.TrimSpace(string(modality))))
		}
		encoded["responseModalities"] = modalities
	}
	if len(wire) > 26 && wire[26] != nil {
		// 与 Playground 相同的图片配置，含可设置分辨率模型的默认 1K
		image := wire[26].([]any)
		imageConfig := map[string]any{}
		if aspect, ok := image[0].(string); ok && aspect != "" {
			imageConfig["aspectRatio"] = aspect
		}
		if len(image) > 1 {
			if size, ok := image[1].(string); ok && size != "" {
				imageConfig["imageSize"] = size
			}
		}
		encoded["imageConfig"] = imageConfig
	}
	if speech := config.SpeechConfig; speech != nil {
		voice := func(name string) map[string]any {
			return map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": name}}
		}
		speechConfig := map[string]any{}
		if name := strings.TrimSpace(speech.VoiceName); name != "" {
			speechConfig["voiceConfig"] = voice(name)
		}
		if len(speech.Speakers) > 0 {
			speakers := make([]any, 0, len(speech.Speakers))
			for _, speaker := range speech.Speakers {
				speakers = append(speakers, map[string]any{"speaker": speaker.Speaker, "voiceConfig": voice(speaker.VoiceName)})
			}
			speechConfig["multiSpeakerVoiceConfig"] = map[string]any{"speakerVoiceConfigs": speakers}
		}
		encoded["speechConfig"] = speechConfig
	}
	if len(wire) > 16 && wire[16] != nil {
		thinking := wire[16].([]any)
		thinkingConfig := map[string]any{"includeThoughts": !config.HideThinking}
		if len(thinking) > 1 && thinking[1] != nil {
			thinkingConfig["thinkingBudget"] = thinking[1]
		}
		if len(thinking) > 3 && thinking[3] != nil {
			if name, ok := buildThinkingLevels[thinking[3].(int64)]; ok {
				thinkingConfig["thinkingLevel"] = name
			}
		}
		encoded["thinkingConfig"] = thinkingConfig
	}
	return encoded, nil
}

// buildResponse 表示 Gemini API GenerateContentResponse 的已接入字段
type buildResponse struct {
	Candidates []struct {
		Content *struct {
			Parts []buildResponsePart `json:"parts"`
		} `json:"content"`
		FinishReason     string `json:"finishReason"`
		CitationMetadata *struct {
			CitationSources []struct {
				URI        string `json:"uri"`
				Title      string `json:"title"`
				StartIndex int    `json:"startIndex"`
				EndIndex   int    `json:"endIndex"`
			} `json:"citationSources"`
		} `json:"citationMetadata"`
		GroundingMetadata *buildGrounding `json:"groundingMetadata"`
		// FinishMessage 为上游对结束原因的说明
		FinishMessage string `json:"finishMessage"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
		// BlockReasonMessage 为上游对拦截原因的说明
		BlockReasonMessage string `json:"blockReasonMessage"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		PromptTokenCount        int64  `json:"promptTokenCount"`
		CandidatesTokenCount    *int64 `json:"candidatesTokenCount"`
		TotalTokenCount         int64  `json:"totalTokenCount"`
		ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
		ToolUsePromptTokenCount int64  `json:"toolUsePromptTokenCount"`
	} `json:"usageMetadata"`
	// ModelVersion 为上游报告的实际服务模型
	ModelVersion string `json:"modelVersion"`
}

type buildResponsePart struct {
	Text             *string `json:"text"`
	Thought          bool    `json:"thought"`
	ThoughtSignature string  `json:"thoughtSignature"`
	InlineData       *struct {
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"inlineData"`
	ExecutableCode      *ExecutableCode `json:"executableCode"`
	CodeExecutionResult *struct {
		Outcome string `json:"outcome"`
		Output  string `json:"output"`
	} `json:"codeExecutionResult"`
	FunctionCall *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
}

type buildGrounding struct {
	WebSearchQueries []string `json:"webSearchQueries"`
	SearchEntryPoint *struct {
		RenderedContent string `json:"renderedContent"`
		SDKBlob         string `json:"sdkBlob"`
	} `json:"searchEntryPoint"`
	GroundingChunks   []map[string]json.RawMessage `json:"groundingChunks"`
	GroundingSupports []struct {
		Segment struct {
			PartIndex  int    `json:"partIndex"`
			StartIndex int    `json:"startIndex"`
			EndIndex   int    `json:"endIndex"`
			Text       string `json:"text"`
		} `json:"segment"`
		GroundingChunkIndices []int     `json:"groundingChunkIndices"`
		ConfidenceScores      []float64 `json:"confidenceScores"`
	} `json:"groundingSupports"`
	GoogleMapsWidgetContextToken string `json:"googleMapsWidgetContextToken"`
}

// buildChunkSources 把 Gemini API grounding chunk 字段映射为规范来源
var buildChunkSources = map[string]string{"web": "web", "image": "image", "retrievedContext": "retrieved_context", "maps": "maps"}

// BuildStreamDecoder 把 Build 代理返回的 Gemini API 响应块转换为规范事件
type BuildStreamDecoder struct {
	usage    *Usage
	finished bool
	// modelVersion 为上游报告的实际服务模型
	modelVersion string
	// tolerance 为本请求的解码容错记录（见 decode_tolerance.go）；没有设置时第一次容错时新建
	tolerance *decodeTolerance
}

// tol 返回本解码器的容错记录
func (d *BuildStreamDecoder) tol() *decodeTolerance {
	if d.tolerance == nil {
		d.tolerance = newDecodeTolerance(nil, "")
	}
	return d.tolerance
}

// Decode 解码一个 Gemini API GenerateContentResponse JSON
func (d *BuildStreamDecoder) Decode(raw []byte) ([]Event, error) {
	events, err := d.decodeChunk(raw)
	if err != nil || d.modelVersion == "" {
		return events, err
	}
	// 用上游报告的 modelVersion 标注事件：管理日志里的模型即为实际服务的模型，可以核对请求有没有被换成别的模型
	for index := range events {
		if events[index].ProviderModel == "" {
			events[index].ProviderModel = d.modelVersion
		}
	}
	return events, nil
}

func (d *BuildStreamDecoder) decodeChunk(raw []byte) ([]Event, error) {
	var response buildResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$chunk", Detail: err.Error(), Err: err, Raw: cloneRaw(raw)}
	}
	if version := strings.TrimPrefix(strings.TrimSpace(response.ModelVersion), "models/"); version != "" {
		d.modelVersion = version
	}
	if response.UsageMetadata != nil && response.UsageMetadata.TotalTokenCount > 0 {
		metadata := response.UsageMetadata
		usage := Usage{
			InputTokens: metadata.PromptTokenCount, ReasoningTokens: metadata.ThoughtsTokenCount,
			ToolTokens: metadata.ToolUsePromptTokenCount, TotalTokens: metadata.TotalTokenCount,
		}
		if metadata.CandidatesTokenCount != nil {
			usage.OutputTokens = *metadata.CandidatesTokenCount
		} else {
			usage.OutputTokens = max(0, usage.TotalTokens-usage.InputTokens-usage.ReasoningTokens-usage.ToolTokens)
		}
		d.usage = &usage
	}
	if len(response.Candidates) == 0 {
		if response.PromptFeedback != nil && response.PromptFeedback.BlockReason != "" {
			return nil, &PromptFeedbackError{
				Reason:  buildEnumName(response.PromptFeedback.BlockReason, "BLOCK_REASON_"),
				Message: strings.TrimSpace(response.PromptFeedback.BlockReasonMessage), Raw: cloneRaw(raw),
			}
		}
		return nil, nil
	}
	if len(response.Candidates) > 1 {
		// 本服务只请求一个候选，客户端也只要一个：取第一个（原先按协议证据错误中止）
		d.tol().note(buildProxyStreamedMethod, "$chunk.candidates", "多个候选，只取第一个", toleranceText("候选数=%d", len(response.Candidates)))
	}
	candidate := response.Candidates[0]
	var events []Event
	if candidate.Content != nil {
		for index, part := range candidate.Content.Parts {
			partEvents, err := decodeBuildPart(part, index, raw, d.tol())
			if err != nil {
				return nil, err
			}
			events = append(events, partEvents...)
		}
	}
	if metadata := response.UsageMetadata; metadata != nil && len(events) > 0 {
		// 本块报告的输入数（第一块即有）与累计正文数挂到本块事件上，供降级判定校准比例、计算出字速度
		for index := range events {
			events[index].UpstreamPromptTokens = metadata.PromptTokenCount
			if metadata.CandidatesTokenCount != nil {
				events[index].UpstreamOutputTokens = *metadata.CandidatesTokenCount
			}
		}
	}
	if candidate.CitationMetadata != nil {
		for _, source := range candidate.CitationMetadata.CitationSources {
			if source.URI == "" {
				continue
			}
			citation := Citation{URL: source.URI, Title: source.Title, Start: source.StartIndex, End: source.EndIndex}
			events = append(events, Event{Kind: EventCitation, Citation: &citation})
		}
	}
	if grounding := candidate.GroundingMetadata; grounding != nil {
		events = append(events, Event{Kind: EventGrounding, Grounding: decodeBuildGrounding(*grounding, d.tol())})
	}
	if candidate.FinishReason != "" && !d.finished {
		if d.usage != nil {
			usage := *d.usage
			events = append(events, Event{Kind: EventUsage, Usage: &usage})
		}
		events = append(events, Event{
			Kind: EventFinish, FinishReason: buildEnumName(candidate.FinishReason, "FINISH_REASON_"),
			FinishMessage: strings.TrimSpace(candidate.FinishMessage),
		})
		d.finished = true
	}
	return events, nil
}

// End 校验流已经出现 finishReason
func (d *BuildStreamDecoder) End() error {
	if d.finished {
		return nil
	}
	return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: "流结束前没有 finishReason", Err: errMissingFinishFrame}
}

// buildEnumName 把 Gemini API 枚举名转换为规范小写名称
func buildEnumName(value string, prefix string) string {
	value = strings.TrimPrefix(value, prefix)
	if value == "UNSPECIFIED" {
		return "unspecified"
	}
	return strings.ToLower(value)
}

func decodeBuildPart(part buildResponsePart, index int, raw []byte, tolerance *decodeTolerance) ([]Event, error) {
	signature := part.ThoughtSignature
	var events []Event
	if part.Text != nil && *part.Text != "" {
		kind := EventText
		if part.Thought {
			kind = EventReasoning
		}
		events = append(events, Event{Kind: kind, Text: *part.Text, ThoughtSignature: signature})
	}
	if part.InlineData != nil && !part.Thought {
		// 标准与 URL 安全两种字母表、带或不带填充都接受（与 Playground 的 inline media 相同）
		data, ok := decodeLenientBase64(part.InlineData.Data)
		if !ok {
			return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: fmt.Sprintf("$chunk.parts[%d].inlineData", index), Detail: "inline data 不是 Base64", Raw: cloneRaw(raw)}
		}
		mime := part.InlineData.MIMEType
		if mime == "" && len(data) > 0 {
			mime = sniffMediaMIME(data)
			tolerance.note(buildProxyStreamedMethod, fmt.Sprintf("$chunk.parts[%d].inlineData.mimeType", index), "inline data 没有 MIME，按文件头判断为 "+mime, nil)
		}
		events = append(events, Event{Kind: EventMedia, Media: &Media{MIME: mime, Data: data}, ThoughtSignature: signature})
	}
	if part.ExecutableCode != nil {
		code := *part.ExecutableCode
		events = append(events, Event{Kind: EventExecutableCode, ExecutableCode: &code, ThoughtSignature: signature})
	}
	if part.CodeExecutionResult != nil {
		result := CodeExecutionResult{Outcome: part.CodeExecutionResult.Outcome}
		if result.Outcome == "OUTCOME_OK" {
			result.Output = part.CodeExecutionResult.Output
		} else {
			result.Error = part.CodeExecutionResult.Output
		}
		events = append(events, Event{Kind: EventCodeExecutionResult, CodeExecutionResult: &result, ThoughtSignature: signature})
	}
	if part.FunctionCall != nil {
		arguments := part.FunctionCall.Args
		if len(bytes.TrimSpace(arguments)) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		call := FunctionCall{ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Arguments: arguments, ThoughtSignature: signature}
		events = append(events, Event{Kind: EventToolCall, ToolCall: &call, ThoughtSignature: signature})
	}
	if len(events) == 0 && signature != "" {
		events = append(events, Event{Kind: EventThoughtSignature, ThoughtSignature: signature})
	}
	return events, nil
}

// decodeBuildGrounding 转换 Gemini API 的 groundingMetadata。每个 chunk 都留一个位置，support 的 chunk 索引照常对齐：取 web、image、
// retrievedContext、maps 里第一个能读的来源（同时设置多个时取第一个），一个都没有或读不出时换成 unknown 占位项（原先跳过，后面 chunk 的
// 索引整体错位）
func decodeBuildGrounding(value buildGrounding, tolerance *decodeTolerance) *GroundingMetadata {
	metadata := &GroundingMetadata{
		WebSearchQueries: value.WebSearchQueries, MapsWidgetContextToken: value.GoogleMapsWidgetContextToken,
	}
	if value.SearchEntryPoint != nil {
		metadata.SearchEntryPoint = &SearchEntryPoint{RenderedContent: value.SearchEntryPoint.RenderedContent, SDKBlob: value.SearchEntryPoint.SDKBlob}
	}
	for index, chunk := range value.GroundingChunks {
		decoded := GroundingChunk{Source: groundingChunkUnknown}
		found := 0
		for _, key := range []string{"web", "image", "retrievedContext", "maps"} {
			raw, exists := chunk[key]
			if !exists || isJSONNull(raw) {
				continue
			}
			var fields struct {
				URI       string `json:"uri"`
				SourceURI string `json:"sourceUri"`
				Title     string `json:"title"`
				Text      string `json:"text"`
				PlaceID   string `json:"placeId"`
				Domain    string `json:"domain"`
			}
			if json.Unmarshal(raw, &fields) != nil {
				continue
			}
			found++
			if found > 1 {
				continue
			}
			decoded = GroundingChunk{
				Source: buildChunkSources[key], URI: fields.URI, Title: fields.Title, Text: fields.Text, PlaceID: fields.PlaceID,
			}
			if key == "image" {
				// Gemini API 的 GroundingChunk.Image：sourceUri 为图片所在网页，与 Playground 的图片来源一致
				decoded.URI, decoded.Domain = fields.SourceURI, fields.Domain
			}
		}
		path := fmt.Sprintf("$chunk.groundingMetadata.groundingChunks[%d]", index)
		switch {
		case found == 0:
			encoded, _ := json.Marshal(chunk)
			tolerance.note(buildProxyStreamedMethod, path, "grounding chunk 没有能读的来源，换成占位项", encoded)
		case found > 1:
			tolerance.note(buildProxyStreamedMethod, path, "grounding chunk 同时设置多个来源，取第一个", nil)
		}
		metadata.Chunks = append(metadata.Chunks, decoded)
	}
	for _, support := range value.GroundingSupports {
		metadata.Supports = append(metadata.Supports, GroundingSupport{
			Segment: GroundingSegment{
				PartIndex: support.Segment.PartIndex, StartIndex: support.Segment.StartIndex,
				EndIndex: support.Segment.EndIndex, Text: support.Segment.Text,
			},
			ChunkIndices: support.GroundingChunkIndices, ConfidenceScores: support.ConfidenceScores,
		})
	}
	return metadata
}

// DecodeBuildStream 解码 ProxyStreamedCall 响应：field 1 为 [["<JSON>"]...]，其后可带 google.rpc 状态
func DecodeBuildStream(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error) error {
	stream := json.NewDecoder(newSparseJSONReader(source))
	stream.UseNumber()
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: "根值不是数组"}
	}
	if !stream.More() {
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: "根数组缺少响应列表"}
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$[0]", Detail: "响应列表不是数组"}
	}
	for index := 0; stream.More(); index++ {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: fmt.Sprintf("$[0][%d]", index), Detail: err.Error(), Err: err}
		}
		chunk, err := buildProxyResponseBody(raw, fmt.Sprintf("$[0][%d]", index))
		if err != nil {
			return err
		}
		events, err := decoder.Decode(chunk)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
	}
	if token, err := stream.Token(); err != nil || token != json.Delim(']') {
		// 两块之间读流出错时写原错误（见 unterminatedListError），干净结束照旧只写“响应列表没有正常结束”
		return unterminatedListError(buildProxyStreamedMethod, stream, err, "响应列表没有正常结束")
	}
	for stream.More() {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: err.Error(), Err: err}
		}
		if err := trailerError(buildProxyStreamedMethod, raw, decoder.tol()); err != nil {
			return err
		}
	}
	return decoder.End()
}

// DecodeBuildUnary 解码 ProxyUnaryCall 响应：field 1 为一个 Gemini API GenerateContentResponse JSON
func DecodeBuildUnary(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error) error {
	raw, err := io.ReadAll(source)
	if err != nil {
		return fmt.Errorf("读取 AI Studio %s: %w", buildProxyUnaryMethod, err)
	}
	decoded, err := decodeJSONValue(raw)
	if err != nil {
		return &ProtocolEvidenceError{Method: buildProxyUnaryMethod, Path: "$", Detail: err.Error(), Err: err, Raw: cloneRaw(raw)}
	}
	content, err := buildProxyResponseBody(decoded, "$")
	if err != nil {
		return err
	}
	events, err := decoder.Decode(content)
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return decoder.End()
}

// buildProxyResponseBody 读取 ProxyResponse oneof：field 1 为 JSON 字符串，field 3 为 Base64 字节
func buildProxyResponseBody(raw json.RawMessage, path string) ([]byte, error) {
	values, err := rawArray(raw, path, raw)
	if err != nil {
		return nil, withMethod(err, buildProxyStreamedMethod)
	}
	if text := rawAt(values, 0); !isJSONNull(text) {
		value, err := rawString(text, path+"[0]", raw)
		if err != nil {
			return nil, withMethod(err, buildProxyStreamedMethod)
		}
		return []byte(value), nil
	}
	if encoded := rawAt(values, 2); !isJSONNull(encoded) {
		value, err := rawString(encoded, path+"[2]", raw)
		if err != nil {
			return nil, withMethod(err, buildProxyStreamedMethod)
		}
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: path + "[2]", Detail: "响应字节不是 Base64", Raw: cloneRaw(raw)}
		}
		return data, nil
	}
	return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: path, Detail: "代理响应缺少正文", Raw: cloneRaw(raw)}
}

// buildFunctionCallingConfig 把工具选择写成 Gemini API 原生的 functionCallingConfig：必须调用为 ANY，
// 指定函数写入 allowedFunctionNames；validated 或任一函数要求 strict 时为 VALIDATED。默认 auto 时不发送
func buildFunctionCallingConfig(tools Tools) map[string]any {
	mode := tools.ToolConfig.Mode
	if len(tools.Functions) == 0 || mode == "none" {
		return nil
	}
	strict := slices.ContainsFunc(tools.Functions, func(declaration FunctionDeclaration) bool { return declaration.Strict })
	calling := map[string]any{}
	switch {
	case mode == "required":
		calling["mode"] = "ANY"
		if names := tools.ToolConfig.AllowedFunctionNames; len(names) > 0 {
			calling["allowedFunctionNames"] = wireFunctionNames(names)
		}
	case mode == "validated" || strict:
		calling["mode"] = "VALIDATED"
	default:
		return nil
	}
	return calling
}

// sendBuild 编码并发送 Build 代理请求，返回响应与含 finishReason 校验的解码
func (c *Client) sendBuild(ctx context.Context, request GenerateRequest, entry modelEntry) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	unary := buildUsesUnary(entry.model)
	path, body, err := EncodeBuildGenerateRequest(request, entry.defaults, request.ImageRoute, unary)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	proxy, err := EncodeBuildProxyRequest(path, body, unary)
	if err != nil {
		return nil, nil, fmt.Errorf("编码 Build 代理请求: %w", err)
	}
	method := buildProxyStreamedMethod
	if unary {
		method = buildProxyUnaryMethod
	}
	rpc := newRPCRequest(method, request.AccountID, request.ID, proxy, !unary)
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	trace := TraceFromContext(ctx)
	trace.RecordRequest(method, rpc.URL, proxy)
	response, err := c.protected.DoProtected(ctx, request, rpc)
	if err != nil {
		return nil, nil, fmt.Errorf("发送 AI Studio %s: %w", method, err)
	}
	response, err = validateRPCResponse(method, response)
	if err != nil {
		return nil, nil, err
	}
	response.Body = trace.TeeUpstream(response.Body)
	decoder := &BuildStreamDecoder{tolerance: decodeToleranceFrom(ctx)}
	// 超过 63 字节的函数名按截短名发送：上游返回的调用先换回原名再交给 Generate（见 restoreFunctionNames）
	functions := request.Tools.Functions
	if unary {
		return response, func(source io.Reader, emit func(Event) error) error {
			return DecodeBuildUnary(source, decoder, restoreFunctionNames(functions, emit))
		}, nil
	}
	return response, func(source io.Reader, emit func(Event) error) error {
		return DecodeBuildStream(source, decoder, restoreFunctionNames(functions, emit))
	}, nil
}

// buildModelEntry 返回 Build 请求使用的目录条目：Playground 目录模型复用官网默认值，Build 独有模型按 Build 目录推导
func (c *Client) buildModelEntry(ctx context.Context, request GenerateRequest, lease *AccountLease) (modelEntry, error) {
	// Build 独有模型（gemini-4-argon 等）直接按 Build 目录推导：原先每次 Build 请求都因账户的 Playground 目录里查不到
	// 而重新拉一次 ListModels，多一次往返，拉取失败还会让这次尝试失败。
	// Playground 目录缓存只在启动、账户同步与这里查不到时重新拉取，不定期刷新，所以只有本账户缓存非空、且号池里
	// 所有账户的 Playground 目录都没有该模型时才跳过拉取；缓存为空，或别的账户的 Playground 目录已列出该模型
	// （本账户缓存可能过期）时照常拉取，用 Playground 目录的默认值与一次性返回判断
	if c.cachedCatalogLacks(request.AccountID, request.Model) {
		if model, ok := lease.buildOnlyModel(request.Model); ok {
			return modelEntry{model: model, defaults: buildModelDefaults(model)}, nil
		}
	}
	entry, err := c.modelEntry(ctx, request.AccountID, request.Model)
	if err == nil || !errors.Is(err, ErrModelNotFound) {
		return entry, err
	}
	model, ok := lease.buildModel(request.Model)
	if !ok {
		return modelEntry{}, err
	}
	return modelEntry{model: model, defaults: buildModelDefaults(model)}, nil
}

// cachedCatalogLacks 判断账户的 Playground 目录已经缓存、不为空且其中没有该模型；没有缓存或缓存为空时返回 false，由调用方照常拉取
func (c *Client) cachedCatalogLacks(accountID string, modelID string) bool {
	normalized := strings.TrimPrefix(modelID, "models/")
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	catalog, found := c.catalogs[accountID]
	if !found || len(catalog.models) == 0 {
		return false
	}
	_, exists := catalog.lookup(normalized)
	return !exists
}

// buildModel 返回租约账户 Build 目录中的模型
func (l *AccountLease) buildModel(modelID string) (Model, bool) {
	return l.findBuildModel(modelID, false)
}

// buildOnlyModel 返回租约账户 Build 目录中的模型，前提是号池里所有账户的 Playground 目录都没有它
func (l *AccountLease) buildOnlyModel(modelID string) (Model, bool) {
	return l.findBuildModel(modelID, true)
}

func (l *AccountLease) findBuildModel(modelID string, buildOnly bool) (Model, bool) {
	if l == nil || l.pool == nil || l.account == nil {
		return Model{}, false
	}
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if buildOnly {
		if _, listed := l.pool.playgroundModelLocked(modelID); listed {
			return Model{}, false
		}
	}
	for _, model := range l.account.buildModels {
		if model.ID == modelID {
			return cloneAccountModels([]Model{model})[0], true
		}
	}
	return Model{}, false
}

// buildListedModel 表示 Gemini API models.list 的模型条目
type buildListedModel struct {
	Name                       string   `json:"name"`
	DisplayName                string   `json:"displayName"`
	Description                string   `json:"description"`
	InputTokenLimit            int64    `json:"inputTokenLimit"`
	OutputTokenLimit           int64    `json:"outputTokenLimit"`
	SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
	Thinking                   bool     `json:"thinking"`
}

// ParseBuildModels 解析 Gemini API models.list 响应
func ParseBuildModels(raw []byte) ([]Model, string, error) {
	var response struct {
		Models        []buildListedModel `json:"models"`
		NextPageToken string             `json:"nextPageToken"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, "", &ProtocolEvidenceError{Method: buildProxyUnaryMethod, Path: "$models", Detail: err.Error(), Err: err, Raw: cloneRaw(raw)}
	}
	models := make([]Model, 0, len(response.Models))
	for _, listed := range response.Models {
		id := strings.TrimPrefix(listed.Name, "models/")
		if id == "" {
			continue
		}
		capabilities := map[string]bool{}
		if slices.Contains(listed.SupportedGenerationMethods, "generateContent") {
			capabilities["chat_model"] = true
		}
		if listed.Thinking {
			capabilities["thinking"] = true
		}
		models = append(models, Model{
			ID: id, Name: listed.DisplayName, Description: listed.Description,
			Methods:         append([]string(nil), listed.SupportedGenerationMethods...),
			InputTokenLimit: listed.InputTokenLimit, OutputTokenLimit: listed.OutputTokenLimit,
			Capabilities: capabilities,
		})
	}
	return models, response.NextPageToken, nil
}

// BuildModelsForAccount 经 ProxyUnaryCall 读取账户 Build 代理的 Gemini API 模型目录
func (c *Client) BuildModelsForAccount(ctx context.Context, accountID string) ([]Model, error) {
	var models []Model
	pageToken := ""
	for page := 0; page < 10; page++ {
		query := map[string]string{"pageSize": "200"}
		if pageToken != "" {
			query["pageToken"] = pageToken
		}
		encodedQuery, err := json.Marshal(query)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal([]any{"/v1beta/models", string(encodedQuery), nil, "GET"})
		if err != nil {
			return nil, err
		}
		response, err := c.do(ctx, buildProxyUnaryMethod, accountID, "", body, false)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("读取 AI Studio %s: %w", buildProxyUnaryMethod, err)
		}
		decoded, err := decodeJSONValue(raw)
		if err != nil {
			return nil, &ProtocolEvidenceError{Method: buildProxyUnaryMethod, Path: "$", Detail: err.Error(), Err: err, Raw: cloneRaw(raw)}
		}
		content, err := buildProxyResponseBody(decoded, "$")
		if err != nil {
			return nil, err
		}
		listed, next, err := ParseBuildModels(content)
		if err != nil {
			return nil, err
		}
		models = append(models, listed...)
		if next == "" {
			return models, nil
		}
		pageToken = next
	}
	return nil, fmt.Errorf("Build 模型目录分页超过 10 页")
}

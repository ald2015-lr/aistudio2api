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
	system := request.System
	if request.endMarker {
		// 抗截断的结束标记规则（只在范围内的请求有，见 end_marker.go）：与 Playground 相同，系统指令末尾另起一段，在工具说明之前
		system = joinEndMarker(system)
	}
	if request.toolHint != "" {
		// 抗截断的工具说明（只在范围内的重新生成与救援轮有，见 tool_unavailable_hint.go）：系统指令末尾另起一段
		system = joinToolHints(system, request.toolHint)
	}
	if strings.TrimSpace(system) != "" {
		body["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": system}}}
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
	if calling := buildFunctionCallingConfig(request.Tools, request.wrap != nil); calling != nil {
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
		// 与 Playground 相同的图片配置，含可设置分辨率模型的默认分辨率（NB3 范围为目录给出的默认值，其他为 1K）；只取宽高比与尺寸，
		// NB3 的背景与任务不带（与原项目相同，Client.Generate 已按 Build 通道清掉并写说明，见 prepareImageConfigForAccount）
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
			// Role 为 content 的角色（只用于“本轮最后一个带内容的 chunk”的形态比较，见 frame_shape.go）
			Role  string              `json:"role"`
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
		buildUsageDetails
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

// buildUsageDetails 为 usageMetadata 里按模态的明细：留原文，只对 NB3 范围解码（见 decodeBuildUsageDetails），写得不对时不影响整块的解码
type buildUsageDetails struct {
	PromptTokensDetails        json.RawMessage `json:"promptTokensDetails"`
	CandidatesTokensDetails    json.RawMessage `json:"candidatesTokensDetails"`
	ToolUsePromptTokensDetails json.RawMessage `json:"toolUsePromptTokensDetails"`
}

type buildGrounding struct {
	WebSearchQueries []string `json:"webSearchQueries"`
	// ImageSearchQueries 为图片搜索词：留原文，只对 NB3 范围解码
	ImageSearchQueries json.RawMessage `json:"imageSearchQueries"`
	SearchEntryPoint   *struct {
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
	// imageV3 为所选账户的目录行属于 NB3 范围：另外解码图片搜索词、图片来源的图片地址与按模态的用量明细。其他模型上游就算给了也不解码，
	// 响应与原先相同
	imageV3 bool
	// modelVersion 为上游报告的实际服务模型
	modelVersion string
	// tolerance 为本请求的解码容错记录（见 decode_tolerance.go）；没有设置时第一次容错时新建
	tolerance *decodeTolerance
	// finishReason 为完成 chunk 的结束原因（规范小写名，见 buildEnumName）；finishUnreadable 为续写循环里 finishReason 读不出、按 unspecified 结束
	// （见 nonStringFinish）；finishCode 为续写循环里 finishReason 写成整数时的原编号（finishCoded 为真时有效，中断记录照写，见 finishState）
	finishReason     string
	finishUnreadable bool
	finishCode       int64
	finishCoded      bool
	// outputAfterFinish 为完成 chunk 之后的 chunk 又交出了事件（正文、工具调用、来源等）：回答在完成 chunk 时还没有完整，之后的断开不按完成处理
	outputAfterFinish bool
	// streamBreak 为完成 chunk stop 之后读流中断、按正常完成处理的那一次（续写循环里另有完成 chunk 不是 stop、之后在两个值之间断开的，见
	// buildRoundDecoder.decodeRound；处理见 stream_break.go 的 settleBuildStreamBreak 与续写循环）；trailerAfterStop 为
	// 完成 chunk stop 之后的流尾错误（判定表第 15 行，见 completed_trailer.go）。两者都由调用方按请求处理
	streamBreak      *streamBreak
	trailerAfterStop *CompletedTrailerError
	// shape 为本轮带内容（有正文）的 chunk 的形态（见 frame_shape.go；抗截断判定表第 21 行的策略提示帧嫌疑）
	shape frameShapeTracker
	// listEOF 为响应列表没有闭合、上游就干净结束了（没有读错，只是读到 EOF）：普通请求照旧报“响应列表没有正常结束”，续写循环据此按两块之间的
	// EOF 断点续写（见 buildRoundDecoder.decodeRound）
	listEOF bool
	// startBreak 为响应开头（根数组、响应列表的左括号）读流出错或提前结束（JSON 语法错误除外）时带原错误的协议证据错误：普通请求照旧报不带原错误的
	// “根值不是数组”“响应列表不是数组”，续写循环换成它（与 Playground 读根括号出错相同，按原错误分类，见 buildRoundDecoder.decodeRound）
	startBreak *ProtocolEvidenceError
	// betweenBreak 为读流出错或提前结束落在两个值之间（两块之间、响应列表结尾之前、流尾两个值之间）、完成 chunk 不是 stop 没有按完成处理时记下的
	// 那一次（返回的就是它的 err）：普通请求照旧报错，续写循环里完成 chunk 不论结束原因都按正常完成（与 Playground 两帧之间读流中断相同，见
	// buildRoundDecoder.decodeRound）
	betweenBreak *streamBreak
	// lenientFinish 为续写循环里的解码（见 buildRoundWire.newDecoder）：finishReason 不是字符串时不按协议错误中止（见 lenientFinishResponse）
	lenientFinish bool
	// wrapCalls 为这一轮发出的请求用了 full- 的工具包裹（见 wrap.go，续写循环按 roundSetup 设置）：带 final 调用的 chunk 也算带内容、记形态
	// （docs/anti-truncation.md 3.4 第 21 行，与 Playground 的 FrameDecoder.wrapCalls 相同），字节数按参数计
	wrapCalls bool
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
	// finishRaw 为续写循环里第一个候选不是字符串的 finishReason 原文（见 lenientFinishResponse），没有时为 nil
	var finishRaw json.RawMessage
	if err := json.Unmarshal(raw, &response); err != nil {
		lenient, value, ok := buildResponse{}, json.RawMessage(nil), false
		if d.lenientFinish {
			lenient, value, ok = lenientFinishResponse(raw, err)
		}
		if !ok {
			return nil, &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$chunk", Detail: err.Error(), Err: err, Raw: cloneRaw(raw)}
		}
		response, finishRaw = lenient, value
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
		if d.imageV3 {
			usage.Details = decodeBuildUsageDetails(metadata.buildUsageDetails, d.tol())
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
	hasFinish := candidate.FinishReason != "" || finishRaw != nil
	var events []Event
	role, parts := false, 0
	if candidate.Content != nil {
		role, parts = candidate.Content.Role == "model", len(candidate.Content.Parts)
		for index, part := range candidate.Content.Parts {
			partEvents, err := decodeBuildPart(part, index, raw, d.tol())
			if err != nil {
				return nil, err
			}
			events = append(events, partEvents...)
		}
	}
	plain := visibleTextBytes(events)
	textBytes := plain
	if d.wrapCalls {
		// 工具包裹的这一轮：带 final 调用的 chunk 也算带内容（ANY 模式下模型只输出函数调用，本轮带内容的 chunk 通常全是 final 调用），字节数按参数计
		textBytes += wrapCallBytes(events)
	}
	if textBytes > 0 {
		// 带正文的 chunk 记下形态（content.role、usageMetadata、finishReason 的有无，片段数与正文字节数，不含内容），抗截断范围内据此判断本轮最后一个
		// 带内容的 chunk 形态是否异常（判定表第 21 行，见 frame_shape.go）
		d.shape.chunks = true
		d.shape.observe(frameShape{
			role: role, usage: response.UsageMetadata != nil, finish: hasFinish, parts: parts, textBytes: textBytes, plain: plain,
		})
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
		events = append(events, Event{Kind: EventGrounding, Grounding: decodeBuildGrounding(*grounding, d.imageV3, d.tol())})
	}
	if hasFinish && !d.finished {
		if d.usage != nil {
			usage := *d.usage
			events = append(events, Event{Kind: EventUsage, Usage: &usage})
		}
		if finishRaw != nil {
			d.finishReason, d.finishUnreadable = d.nonStringFinish(finishRaw)
		} else {
			d.finishReason = buildEnumName(candidate.FinishReason, "FINISH_REASON_")
		}
		events = append(events, Event{
			Kind: EventFinish, FinishReason: d.finishReason, FinishMessage: strings.TrimSpace(candidate.FinishMessage), FinishUnreadable: d.finishUnreadable,
		})
		d.finished = true
	}
	return events, nil
}

// lenientFinishResponse 为续写循环里的解码（见 BuildStreamDecoder.lenientFinish）：json.Unmarshal 只因候选的 finishReason 不是字符串而失败时
// （proto3 JSON 对未知的枚举值写成整数，也可能是对象、数组），去掉这些 finishReason 重新解码，返回解码出的响应与第一个候选的 finishReason 原文
// （第一个候选的 finishReason 是字符串或缺位时为 nil）；还有别的解码错误时 ok 为假，照原来按协议错误中止。普通请求不经这里：照旧按协议错误中止。
// 原先续写循环里这种 chunk 整个解码失败、按读流出错断点续写，读不出的结束原因可能是本服务没读懂的拦截原因（判定表第 16 行）
func lenientFinishResponse(raw []byte, err error) (buildResponse, json.RawMessage, bool) {
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) || typeErr.Field != "candidates.finishReason" {
		return buildResponse{}, nil, false
	}
	var root map[string]json.RawMessage
	var candidates []map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || json.Unmarshal(root["candidates"], &candidates) != nil {
		return buildResponse{}, nil, false
	}
	var first json.RawMessage
	for index, candidate := range candidates {
		value, ok := candidate["finishReason"]
		var name string
		if !ok || json.Unmarshal(value, &name) == nil {
			continue
		}
		if index == 0 {
			first = value
		}
		delete(candidate, "finishReason")
	}
	cleaned, marshalErr := json.Marshal(candidates)
	if marshalErr != nil {
		return buildResponse{}, nil, false
	}
	root["candidates"] = cleaned
	if cleaned, marshalErr = json.Marshal(root); marshalErr != nil {
		return buildResponse{}, nil, false
	}
	var response buildResponse
	if json.Unmarshal(cleaned, &response) != nil {
		return buildResponse{}, nil, false
	}
	return response, first, true
}

// nonStringFinish 换算续写循环里不是字符串的 finishReason（见 lenientFinishResponse）：数字按编号换算（Gemini API 与 Playground 是同一个枚举，未知
// 编号为 provider_<n>，按上游拦截类原因断点续写，判定表第 16 行）；对象、数组、布尔等读不出时为 unspecified、unreadable 为真（可能是本服务没读懂的
// 拦截原因，如实结束，与 Playground 的 FinishUnreadable 相同）。每种写法写一次解码容错
func (d *BuildStreamDecoder) nonStringFinish(raw json.RawMessage) (string, bool) {
	const path = "$chunk.candidates[0].finishReason"
	if jsonKind(raw) == "number" {
		if code, ok := lenientInt64(raw); ok {
			d.tol().note(buildProxyStreamedMethod, path, "结束原因不是字符串，按编号换算", raw)
			// 原编号记下：未知编号换算成 provider_<n>，按名称反查不出编号，中断记录照 Playground 写 provider_<n>(<n>)
			d.finishCode, d.finishCoded = code, true
			return decodeFinishReason(code), false
		}
	}
	d.tol().note(buildProxyStreamedMethod, path, "结束原因无法识别，按 unspecified 结束", raw)
	return "unspecified", true
}

// stopCompleted 判断已经以 stop 完成：完成 chunk 的结束原因为 stop，之后的 chunk 没有再交出内容
func (d *BuildStreamDecoder) stopCompleted() bool {
	return d.finished && d.finishReason == "stop" && !d.outputAfterFinish
}

// breakAfterStop 处理解码 ProxyStreamedCall 时读流出错或提前结束（cause 为读出的原错误，evidence 为原本要返回的协议证据错误，between 为出错落在两个
// 值之间，见 betweenValues）：完成 chunk stop 已经收到、之后没有再交出内容时回答已经完整，记下这次读流中断（两块之间、响应列表结尾之前、流尾读到一半
// 都算），按正常完成返回 nil，由调用方经 settleBuildStreamBreak 或续写循环写 WARN；没有完成 chunk stop、JSON 语法错误、不是读流出错（cause 为 nil）
// 时照旧返回 evidence。落在两个值之间而完成 chunk 不是 stop 的，这次读流中断另记在 betweenBreak（续写循环里不论结束原因都按正常完成，见
// buildRoundDecoder.decodeRound；普通请求只认 stop，不读它）
func (d *BuildStreamDecoder) breakAfterStop(evidence *ProtocolEvidenceError, cause error, between bool) error {
	var syntax *json.SyntaxError
	if cause == nil || errors.As(cause, &syntax) {
		return evidence
	}
	brk := &streamBreak{method: buildProxyStreamedMethod, after: "完成帧之后", path: evidence.Path, cause: cause, err: evidence}
	if !d.stopCompleted() {
		if between {
			d.betweenBreak = brk
		}
		return evidence
	}
	d.streamBreak = brk
	return nil
}

// noteStartBreak 记下响应开头（path 为根数组 $、响应列表 $[0]）的左括号读流出错或提前结束（err 为 Token 的原错误；为 nil、JSON 语法错误时不记，
// 那是读到了别的值或格式不符）：见 startBreak
func (d *BuildStreamDecoder) noteStartBreak(path string, err error) {
	var syntax *json.SyntaxError
	if err == nil || errors.As(err, &syntax) {
		return
	}
	d.startBreak = &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: path, Detail: err.Error(), Err: err}
}

// buildUnaryReadError 为读 ProxyUnaryCall 响应体出错（写法与原来的“读取 AI Studio ProxyUnaryCall: <原错误>”相同）：错误链上是原错误，
// 中断记录与抗截断按原错误分类读流中断（见 generationCause）
type buildUnaryReadError struct {
	Err error
}

func (e *buildUnaryReadError) Error() string {
	return fmt.Sprintf("读取 AI Studio %s: %v", buildProxyUnaryMethod, e.Err)
}

func (e *buildUnaryReadError) Unwrap() error {
	return e.Err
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
// 索引整体错位）。imageV3 为 NB3 范围：另取图片搜索词（imageSearchQueries）与图片来源的图片地址（image 的 imageUri）
func decodeBuildGrounding(value buildGrounding, imageV3 bool, tolerance *decodeTolerance) *GroundingMetadata {
	metadata := &GroundingMetadata{
		WebSearchQueries: value.WebSearchQueries, MapsWidgetContextToken: value.GoogleMapsWidgetContextToken,
	}
	if imageV3 {
		metadata.ImageSearchQueries = decodeBuildImageQueries(value.ImageSearchQueries, tolerance)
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
				// ImageURI 留原文：不是字符串时只忽略这一项，不让整个来源读不出
				ImageURI json.RawMessage `json:"imageUri"`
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
				if imageV3 && !isJSONNull(fields.ImageURI) && json.Unmarshal(fields.ImageURI, &decoded.ImageURI) != nil {
					tolerance.note(buildProxyStreamedMethod, fmt.Sprintf("$chunk.groundingMetadata.groundingChunks[%d].image.imageUri", index),
						"图片来源的图片地址不是字符串，已忽略", toleranceText("类型=%s", jsonKind(fields.ImageURI)))
				}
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

// decodeBuildImageQueries 解码图片搜索词：不是数组时忽略，某一个不是字符串时只忽略这一个。搜索词由提示词得来，容错日志只写类型、不写原文
func decodeBuildImageQueries(raw json.RawMessage, tolerance *decodeTolerance) []string {
	const path = "$chunk.groundingMetadata.imageSearchQueries"
	if isJSONNull(raw) {
		return nil
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		tolerance.note(buildProxyStreamedMethod, path, "图片搜索词列表不是数组，已忽略", toleranceText("类型=%s", jsonKind(raw)))
		return nil
	}
	var queries []string
	for index, value := range values {
		var query string
		if isJSONNull(value) || json.Unmarshal(value, &query) != nil {
			tolerance.note(buildProxyStreamedMethod, fmt.Sprintf("%s[%d]", path, index), "图片搜索词不是字符串，已忽略", toleranceText("类型=%s", jsonKind(value)))
			continue
		}
		queries = append(queries, query)
	}
	return queries
}

// decodeBuildUsageDetails 解码 usageMetadata 里输入、输出与工具用量的按模态明细，上游都没给（或都读不出）时为 nil
func decodeBuildUsageDetails(value buildUsageDetails, tolerance *decodeTolerance) *UsageDetails {
	details := UsageDetails{
		Input:  decodeBuildModalityTokens(value.PromptTokensDetails, "promptTokensDetails", tolerance),
		Output: decodeBuildModalityTokens(value.CandidatesTokensDetails, "candidatesTokensDetails", tolerance),
		Tool:   decodeBuildModalityTokens(value.ToolUsePromptTokensDetails, "toolUsePromptTokensDetails", tolerance),
	}
	if len(details.Input)+len(details.Output)+len(details.Tool) == 0 {
		return nil
	}
	return &details
}

// decodeBuildModalityTokens 解码一组 [{modality, tokenCount}]。proto3 的 JSON 省略零值：没有 tokenCount 为 0，没有 modality 为
// MODALITY_UNSPECIFIED；不是数组时忽略这一组，某一项读不出时只忽略这一项
func decodeBuildModalityTokens(raw json.RawMessage, field string, tolerance *decodeTolerance) []ModalityTokens {
	path := "$chunk.usageMetadata." + field
	if isJSONNull(raw) {
		return nil
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		tolerance.note(buildProxyStreamedMethod, path, "按模态的用量明细不是数组，已忽略", raw)
		return nil
	}
	var tokens []ModalityTokens
	for index, value := range values {
		var fields struct {
			Modality   string          `json:"modality"`
			TokenCount json.RawMessage `json:"tokenCount"`
		}
		ok := !isJSONNull(value) && json.Unmarshal(value, &fields) == nil
		var count int64
		if ok && !isJSONNull(fields.TokenCount) {
			count, ok = lenientInt64(fields.TokenCount)
		}
		if !ok {
			tolerance.note(buildProxyStreamedMethod, fmt.Sprintf("%s[%d]", path, index), "按模态的用量明细有一项读不出，已忽略", value)
			continue
		}
		if fields.Modality == "" {
			fields.Modality = "MODALITY_UNSPECIFIED"
		}
		tokens = append(tokens, ModalityTokens{Modality: fields.Modality, Tokens: count})
	}
	return tokens
}

// DecodeBuildStream 解码 ProxyStreamedCall 响应：field 1 为 [["<JSON>"]...]，其后可带 google.rpc 状态
func DecodeBuildStream(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error) error {
	stream := json.NewDecoder(newSparseJSONReader(source))
	stream.UseNumber()
	// 开头的左括号读流出错或提前结束（零字节就连接重置、浏览器无回应、干净结束）：照旧报不带原错误的协议错误，原错误另记在 startBreak（续写循环据此
	// 按原错误分类，见 buildRoundDecoder.decodeRound）
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		decoder.noteStartBreak("$", err)
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: "根值不是数组"}
	}
	if !stream.More() {
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: "根数组缺少响应列表"}
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		decoder.noteStartBreak("$[0]", err)
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$[0]", Detail: "响应列表不是数组"}
	}
	for index := 0; stream.More(); index++ {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			// 完成 chunk stop 之后读流出错（两块之间或下一块读到一半）：回答已经完整，按正常完成（见 breakAfterStop）
			return decoder.breakAfterStop(&ProtocolEvidenceError{
				Method: buildProxyStreamedMethod, Path: fmt.Sprintf("$[0][%d]", index), Detail: err.Error(), Err: err,
			}, err, betweenValues(stream, err))
		}
		chunk, err := buildProxyResponseBody(raw, fmt.Sprintf("$[0][%d]", index))
		if err != nil {
			return err
		}
		finished := decoder.finished
		events, err := decoder.Decode(chunk)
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
	}
	if token, err := stream.Token(); err != nil || token != json.Delim(']') {
		// 两块之间读流出错时写原错误（见 unterminatedListError），干净结束照旧只写“响应列表没有正常结束”（记下 listEOF，续写循环据此按帧间 EOF
		// 断点续写）；完成 chunk stop 之后读流出错或提前结束按正常完成（见 breakAfterStop）
		listErr := unterminatedListError(buildProxyStreamedMethod, stream, err, "响应列表没有正常结束")
		if err != nil {
			decoder.listEOF = err == io.EOF
			return decoder.breakAfterStop(listErr, err, betweenValues(stream, err))
		}
		return listErr
	}
	for stream.More() {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			// 流尾读到一半出错：完成 chunk stop 之后按正常完成（见 breakAfterStop）
			return decoder.breakAfterStop(
				&ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$", Detail: err.Error(), Err: err}, err, betweenValues(stream, err),
			)
		}
		if err := trailerError(buildProxyStreamedMethod, raw, decoder.tol()); err != nil {
			var rpcError *RPCError
			if errors.As(err, &rpcError) && decoder.stopCompleted() {
				// 完成 chunk stop 之后流尾报错（判定表第 15 行）：回答已经完整，流尾错误记在 trailerAfterStop，由调用方按请求决定按正常完成还是
				// 照原来的错误处理（见 settleBuildStreamBreak 与续写循环）
				decoder.trailerAfterStop = &CompletedTrailerError{Err: err}
				return nil
			}
			return err
		}
	}
	return decoder.End()
}

// DecodeBuildUnary 解码 ProxyUnaryCall 响应：field 1 为一个 Gemini API GenerateContentResponse JSON。读响应体出错时，已经读到的部分是一个完整的
// 响应、带完成 chunk stop（回答已经完整之后才断开）时按正常完成：照常交出事件，读流中断记在 decoder.streamBreak，由调用方写 WARN（见 unaryReadFailure）
func DecodeBuildUnary(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error) error {
	return decodeBuildUnary(source, decoder, emit, false)
}

// decodeBuildUnary 为 DecodeBuildUnary 的实现；round 为续写循环里的一轮（见 buildRoundDecoder）：读响应体出错而已读到完整的响应时，不论结束原因都与
// 流式一样先交出解码出的事件，带完成 chunk 的按正常完成（见 unaryReadFailure）
func decodeBuildUnary(source io.Reader, decoder *BuildStreamDecoder, emit func(Event) error, round bool) error {
	raw, err := io.ReadAll(source)
	if err != nil {
		return decoder.unaryReadFailure(raw, err, emit, round)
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

// unaryReadFailure 处理读 ProxyUnaryCall 响应体出错（readErr 为原错误，raw 为出错前已经读到的部分）：
//   - raw 不完整（读到一半）或为空：交回 *buildUnaryReadError，解码器状态不变；
//   - raw 是一个完整的响应、带完成 chunk stop（回答已经完整之后才断开）：照常交出事件，读流中断记在 streamBreak（由调用方写 WARN），返回 nil；
//   - 续写循环里（round）raw 是一个完整的响应、带完成 chunk（不论结束原因）：与流式“完成 chunk 之后两个值之间断开”、Playground 两帧之间读流中断一样
//     按这一轮正常完成：照常交出事件，读流中断记在 streamBreak（续写循环写 WARN），返回 nil，续写循环再按完成 chunk 走判定表（上游拦截类原因按第 16 行
//     断点续写、同因计数，max_tokens 照常发延长轮、只有思考的发思考耗尽重发、异常结束计入同因）。原先只认 stop，其余情形把整段响应连同结束原因丢掉、
//     按读流中断处理：拦截之后被当成断流（同账号重发或按断流计数续写），写到单轮上限的不发延长轮、按断流续写；
//   - 续写循环里 raw 是一个完整的响应、没有完成 chunk 或结束原因读不出（判定表第 16 行，与 Playground 一样不算完成）：先交出解码出的事件，再交回读流
//     错误；解码出错时交回解码错误（promptFeedback 拦截按判定表第 17 行断点续写）；
//   - 普通请求（没有续写计划）结束原因不是 stop、没有完成 chunk 或解码出错时照旧交回读流错误、不交出事件，解码器状态不变（在副本上解码）
func (d *BuildStreamDecoder) unaryReadFailure(raw []byte, readErr error, emit func(Event) error, round bool) error {
	failure := &buildUnaryReadError{Err: readErr}
	if len(raw) == 0 {
		return failure
	}
	decoded, err := decodeJSONValue(raw)
	if err != nil {
		return failure
	}
	content, err := buildProxyResponseBody(decoded, "$")
	if err != nil {
		if round {
			return err
		}
		return failure
	}
	next := *d
	events, err := next.Decode(content)
	switch {
	case err != nil && round:
		// 与没有读错时相同：解码到出错为止的状态（用量等）留在解码器上
		*d = next
		return err
	case err != nil, !round && !next.stopCompleted():
		return failure
	}
	*d = next
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	if !d.stopCompleted() && (!round || !d.finished || d.finishUnreadable) {
		return failure
	}
	d.streamBreak = &streamBreak{method: buildProxyUnaryMethod, after: "完成帧之后", path: "$", cause: readErr, err: failure}
	return nil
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
// 指定函数写入 allowedFunctionNames；validated 或任一函数要求 strict 时为 VALIDATED。默认 auto 时不发送。
// wrapped 为这次发送用了 full- 的工具包裹（GenerateRequest.wrap，docs/anti-truncation.md 3.6.9）：一律写 {mode: ANY, allowedFunctionNames: ["final"]}，
// 模型只能输出 final 调用（适用条件保证这时客户端没有函数声明、tool_choice 不是 none、没有 Google 内置工具）；客户端的 ToolConfig 不改
func buildFunctionCallingConfig(tools Tools, wrapped bool) map[string]any {
	mode := tools.ToolConfig.Mode
	if len(tools.Functions) == 0 || mode == "none" {
		return nil
	}
	if wrapped {
		return map[string]any{"mode": "ANY", "allowedFunctionNames": []string{wrapFunctionName}}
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

// sendBuild 编码并发送 Build 代理请求，返回响应与含 finishReason 校验的解码。建出了续写计划（plan，Generate 按请求算一次、每次发送复用，见
// newContinuationPlanFor）的 long-、full- 请求与 Playground 一样按续写循环解码（见 continuation.go 的 decodeRounds）：longCtx 为续写的后续轮次发送
// 用的上下文（Generate 的原始上下文），rounds 为本次 Generate 的续写记录；各轮用 Gemini API 格式编码（buildRoundWire）。没有计划时与原来相同，
// 只是回答已经完整之后的断开按正常完成（见 settleBuildStreamBreak，对所有经 Build 的请求生效）
func (c *Client) sendBuild(
	ctx context.Context, request GenerateRequest, entry modelEntry, longCtx context.Context, rounds *longOutputRounds, plan *longOutputPlan,
) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	// sendStarted 为这次发送的开始时刻（中断记录的耗时从这里算，见 interrupt_record.go）
	sendStarted := time.Now()
	if plan != nil {
		request = plan.firstRequest(request)
	}
	response, err := c.sendBuildRequest(ctx, request, entry)
	if err != nil {
		return nil, nil, err
	}
	unary := buildUsesUnary(entry.model)
	// 超过 63 字节的函数名按截短名发送：上游返回的调用先换回原名再交给 Generate（见 restoreFunctionNames；续写各轮同样）
	functions := request.Tools.Functions
	if plan != nil {
		// 第一轮的响应体由 decodeRounds 在发送第二轮之前关闭，Generate 结束（或取消）时还会再关：换成只关一次的包装（见 onceCloseBody）
		response.Body = newOnceCloseBody(response.Body)
		first := response.Body
		wire := &buildRoundWire{client: c, entry: entry, unary: unary}
		return response, func(source io.Reader, emit func(Event) error) error {
			return c.decodeRounds(longCtx, plan, request, wire, source, first, restoreFunctionNames(functions, emit), rounds, sendStarted)
		}, nil
	}
	decoder := &BuildStreamDecoder{tolerance: decodeToleranceFrom(ctx), imageV3: entry.defaults.ImageV3}
	return response, func(source io.Reader, emit func(Event) error) error {
		// content 为这次发送交出过可见正文、函数调用或媒体（完成 chunk stop 之后流尾报错时据此判断回答是否已经交出，见 settleBuildStreamBreak）
		content := false
		restored := restoreFunctionNames(functions, emit)
		observed := func(event Event) error {
			content = content || event.Kind == EventText && event.Text != "" || event.Kind == EventToolCall || event.Kind == EventMedia
			return restored(event)
		}
		var err error
		if unary {
			err = DecodeBuildUnary(source, decoder, observed)
		} else {
			err = DecodeBuildStream(source, decoder, observed)
		}
		if err != nil {
			return err
		}
		return settleBuildStreamBreak(ctx, decoder, rounds.deliveredOrHeld() && content)
	}, nil
}

// sendBuildRequest 编码并发送一次 Build 代理请求（第一轮与续写的各轮，同一租约，经 DoProtected 照常取新的 WAA proof、计入每账号每分钟上限）：
// 只限付费权益的模型经单次代理调用（见 buildUsesUnary）
func (c *Client) sendBuildRequest(ctx context.Context, request GenerateRequest, entry modelEntry) (*RPCResponse, error) {
	unary := buildUsesUnary(entry.model)
	path, body, err := EncodeBuildGenerateRequest(request, entry.defaults, request.ImageRoute, unary)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	proxy, err := EncodeBuildProxyRequest(path, body, unary)
	if err != nil {
		return nil, fmt.Errorf("编码 Build 代理请求: %w", err)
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
		return nil, fmt.Errorf("发送 AI Studio %s: %w", method, err)
	}
	response, err = validateRPCResponse(method, response)
	if err != nil {
		return nil, err
	}
	response.Body = trace.TeeUpstream(response.Body)
	return response, nil
}

// buildRoundWire 为 Build 通道续写各轮的编码、发送与解码（见 continuation.go 的 roundWire）：救援轮与延长轮按 Gemini API 格式编码（contents 末尾
// 追加模型轮与续写提示，签名照 Build 现有规则；safetySettings、tools、toolConfig 由同一个请求编出，与第一轮逐字节相同），单次调用模型整段一次返回。
// 工具包裹的回执续接（见 wrap.go 的 wrapRun.roundRequest）同样经 EncodeBuildGenerateRequest：批次写成 role=model 的 functionCall 与 role=user 的
// functionResponse，toolConfig 照第一轮写 ANY + ["final"]；降级之后的各轮没有 wrap，tools 与 toolConfig 回到客户端原始请求的写法
type buildRoundWire struct {
	client *Client
	entry  modelEntry
	unary  bool
}

func (wire *buildRoundWire) channel() Channel {
	return ChannelBuild
}

func (wire *buildRoundWire) streamed() bool {
	return !wire.unary
}

func (wire *buildRoundWire) send(ctx context.Context, request GenerateRequest) (*RPCResponse, error) {
	return wire.client.sendBuildRequest(ctx, request, wire.entry)
}

func (wire *buildRoundWire) newDecoder(ctx context.Context, setup roundSetup) roundDecoder {
	// Build 没有官网续写（计划不建，见 newContinuationPlanFor）；完成 chunk stop 之后的流尾错误一律记下，由续写循环按判定表第 15 行处理。
	// 这一轮发出的请求用了工具包裹时带 final 调用的 chunk 也记形态（第 4 步 at4b，与 Playground 相同）
	decoder := &BuildStreamDecoder{tolerance: decodeToleranceFrom(ctx), lenientFinish: true, wrapCalls: setup.wrapCalls}
	return &buildRoundDecoder{BuildStreamDecoder: decoder, unary: wire.unary}
}

// buildRoundDecoder 为 Build 通道续写循环里一轮的解码（见 continuation.go 的 roundDecoder）：unary 为单次代理调用
type buildRoundDecoder struct {
	*BuildStreamDecoder
	unary bool
}

func (d *buildRoundDecoder) decodeRound(source io.Reader, emit func(Event) error) error {
	if d.unary {
		return decodeBuildUnary(source, d.BuildStreamDecoder, emit, true)
	}
	err := DecodeBuildStream(source, d.BuildStreamDecoder, emit)
	switch {
	case err == nil:
		return nil
	case d.startBreak != nil:
		// 响应开头的左括号就读流出错或提前结束（延长轮、救援轮发出后零字节就连接重置、浏览器无回应、干净结束）：普通请求照旧报不带原错误的协议错误，
		// 续写循环里与 Playground 读根括号出错一样带原错误（按原错误分类为连接重置、浏览器无回应、帧中 EOF 等，可断点续写，浏览器无回应每请求最多
		// 1 轮）。原先落到“协议解析错误”、不续写：延长轮不受“无进展”护栏约束，零字节断开就按 max_tokens + interrupted 交出半截
		return d.startBreak
	case d.betweenBreak != nil && d.finished && !d.finishUnreadable && !d.outputAfterFinish:
		// 完成 chunk 已经收到（不论结束原因）、之后没有再交出内容，读流出错或提前结束落在两个值之间：与 Playground 两帧之间读流中断一样按这一轮正常
		// 完成（续写循环写“回答已完整，之后读流中断”的 WARN，再按完成 chunk 走判定表：max_tokens 照常发延长轮、只有思考的发思考耗尽重发、拦截如实结束）。
		// 普通请求照旧只认 stop（见 breakAfterStop）。读不出的结束原因与 Playground 一样不算（判定表第 16 行，读流错误挂在结束事件上）
		d.streamBreak = d.betweenBreak
		return nil
	case d.listEOF:
		// 响应列表没有闭合、上游就干净结束了（流结束前没有完成帧最典型的断流形状；回答已经完整时上面已按正常完成返回 nil）：普通请求照旧只写“响应列表
		// 没有正常结束”（协议证据错误不带原错误），续写循环里与 Playground 两帧之间的 EOF 同一口径（帧间 EOF，可断点续写，见 generationCause）。原先
		// 落到协议错误、不续写，按 max_tokens + interrupted 体面结束
		return &ProtocolEvidenceError{Method: buildProxyStreamedMethod, Path: "$[0]", Detail: "响应列表没有正常结束", Err: io.EOF, betweenFrames: true}
	}
	return err
}

func (d *buildRoundDecoder) noteCompletedBreak(err error) {
	method := buildProxyStreamedMethod
	if d.unary {
		method = buildProxyUnaryMethod
	}
	d.streamBreak = newStreamBreak(method, "完成帧之后", err)
}

func (d *BuildStreamDecoder) pendingBreak() *streamBreak { return d.streamBreak }

func (d *BuildStreamDecoder) stopTrailer() *CompletedTrailerError { return d.trailerAfterStop }

func (d *BuildStreamDecoder) shapes() *frameShapeTracker { return &d.shape }

func (d *BuildStreamDecoder) retainedUsage() *Usage { return d.usage }

// finishState 返回完成 chunk 的结束状态：Gemini API 的结束原因与 Playground 是同一个枚举，编号按规范名换回（未知名称没有编号）；finishReason 写成
// 整数的用原编号（未知编号 99 换算成 provider_99，按名称反查不出编号，原先中断记录写成 provider_99、Playground 写 provider_99(99)）；Build 没有官网续写。
// 读不出的结束原因（见 nonStringFinish）当场按 unspecified 交出（结束事件带 FinishUnreadable），与 Playground 补出的 unspecified 一样记为 padded
// （中断记录不写编号）
func (d *BuildStreamDecoder) finishState() roundFinishState {
	code := finishReasonCode(d.finishReason)
	if d.finishCoded {
		code = d.finishCode
	}
	return roundFinishState{code: code, padded: d.finishUnreadable}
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

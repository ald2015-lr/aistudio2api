package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// handleInteraction 将公开 Interactions 请求接入规范生成链路：模型后缀与思考强度、降级判定的流式标记、
// 流式首事件前的错误返回 HTTP 状态，与其他四个生成入口一致；错误一律按 Gemini 官方格式脱敏返回
func (s *server) handleInteraction(w http.ResponseWriter, r *http.Request) {
	var request interactionRequest
	if err := decodeJSON(r, &request); err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// 请求写了 NB3 才认的图片参数时按合并目录看模型（见 interaction_image.go）：用到时才查，一个请求只查一次
	imageModel := imageModelLookup(sync.OnceValues(func() (aistudio.Model, bool) { return s.openAIImageModel(r.Context(), request.Model) }))
	generate, err := request.toGenerateRequest(newID("int"), imageModel)
	if err == nil {
		err = applyInteractionSearchTypes(&generate, request.Tools, imageModel)
	}
	if err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// 转换之后不再读原始输入（之后只用 generate）：放掉它，内联媒体的 base64 原文不再随 request 常驻到流结束
	// （request 按值传给 streamInteraction，结束时还要读其中的 store 与续接 ID）
	request.Input = nil
	contents := generate.Contents
	start := 0
	if id := request.PreviousID; id != "" {
		// Responses 与 Interactions 共用 responseStates：resp_ 开头的是 Responses 的响应 ID，
		// 它的系统指令另存在 Responses 的状态里，接到这里会丢失，明确拒绝而不是按找不到处理
		if strings.HasPrefix(id, "resp_") {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT",
				"previous_interaction_id must be an interaction ID (int_...); resp_... IDs belong to the Responses API, continue them with previous_response_id on /v1/responses")
			return
		}
		previous, _, ok := s.responseStates.Load(id)
		if !ok || !strings.HasPrefix(id, "int_") {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "previous_interaction_id was not found")
			return
		}
		start = len(previous)
		contents = append(previous, contents...)
	}
	// 既没有输入、续接历史也没有系统指令时在选号前返回 400；只有系统指令时按用户消息生成，与 Gemini 入口一致
	if len(contents) == 0 && strings.TrimSpace(generate.System) == "" {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "input is required")
		return
	}
	if err := resolveInteractionResults(contents); err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	generate.Contents = contents
	// NB3 用户消息里图片的参考图角色（annotations 的 image_metadata）：规则同 Gemini 原生（见 applyImageReferencesFor），这里直接插好说明。
	// 说明随这一轮存进续接状态，下一轮带 previous_interaction_id 时照样在图片后面；其他入口要等恢复媒体链接、整理分轮之后再插，这里没有
	// 恢复链接的一步，工具结果里取出的图片也不带角色，先插后插结果相同
	imageOptions := request.imageOptions()
	if err := applyImageReferencesFor(&generate, interactionImageReference, imageOptions.imageTask(), imageModel); err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	generate.Contents = insertImageReferences(generate.Contents)
	current := cloneResponseContents(generate.Contents[start:])
	// 整理客户端的系统提示：删除计费行、按 OMNI_IGNORE_SYSTEM_PROMPT 去掉发给 Omni 视频模型的系统提示（见 omni_system.go）
	s.prepareClientSystem(r.Context(), &generate)
	hideThought, err := s.prepareGenerate(r.Context(), &generate, generateEntry{})
	if err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// NB3 的背景、任务、image_config 的宽高比与分辨率、输出格式：校验并写进图片设置（写错时 400），其他模型忽略并写一行说明；format 为要在本机
	// 转换的输出格式（没要求或不转换时为 nil）
	format, err := applyImageOptionsFor(&generate, imageOptions, imageModel)
	if err != nil {
		writeGeminiInvalid(w, err)
		return
	}
	// 交互资源的 model 报告去掉后缀的目录模型名（见 responseModel）
	model := responseModel(generate)
	generate.Stream = request.Stream
	if request.Stream {
		// full- 流式请求退回边写边发（按 long- 抗截断）：这种格式等待期间只有 ": ping" 注释，中转会丢掉，整篇扣住时中转后面的连接一直
		// 没有数据，容易被代理按读超时断开（docs/anti-truncation.md 1.2 第 4 条）。非流式照样一次性返回
		streamFullOutputAsLong(&generate)
	}
	events, err := s.generate(r.Context(), generate)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	events = withHiddenReasoning(r.Context(), withLocalCallIDs(r.Context(), events), hideThought)
	// 客户端要求了输出格式（NB3）时在本机转换图片（见 image_convert.go）；续接状态保存转换之前的图片
	var converted *convertedImages
	stored := request.Store == nil || *request.Store
	if stored {
		converted = &convertedImages{}
	}
	events = convertImageEventsKeeping(r.Context(), events, format, converted)
	store := func(result generationResult) {
		if !stored {
			return
		}
		result.events = converted.restore(result.events)
		s.storeInteractionState(generate.ID, request.PreviousID, current, result)
	}
	// NB3 输出图片的思考签名：在本进程登记（见 image_signature.go），并在图片之前作为 thought 步骤交给客户端（见 interactionStepEvents）
	imageScope := s.imageSignatureScope(r.Context(), generate.Model)
	events = s.rememberImageSignatures(r.Context(), events, imageScope)
	created := time.Now().UTC().Format(time.RFC3339)
	if request.Stream {
		// 额度用完改用了其他模型时交互资源报告实际使用的模型（见 servedModel）
		model = servedModel(r.Context(), model)
		s.streamInteraction(w, r, request, generate, model, store, created, imageScope != "", events)
		return
	}
	result, err := consumeEvents(r.Context(), events, nil)
	model = servedModel(r.Context(), model)
	if err == nil {
		err = validateInteractionResult(generate, result)
	}
	var steps []map[string]any
	if err == nil {
		steps, err = interactionSteps(result, request.audioFormat(), request.Generation.ThinkingSummaries != "none", imageScope != "")
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	store(result)
	response := interactionObject(generate.ID, request.PreviousID, model, created, interactionStatus(result), result.usage)
	response["steps"] = steps
	writeJSON(w, http.StatusOK, response)
}

// withLocalCallIDs 为没有 ID 的函数调用补本地 ID（与 aistudio 事件层同一规则，已带 ID 的原样通过）：
// function_result 只能按 call_id 对应回调用，空 id 的调用无法续接
func withLocalCallIDs(ctx context.Context, events <-chan aistudio.Event) <-chan aistudio.Event {
	out := make(chan aistudio.Event, 16)
	go func() {
		defer close(out)
		defer recoverEventFilter(ctx, out, events, "补发函数调用 ID")
		for event := range events {
			select {
			case out <- aistudio.AssignLocalCallID(event):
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

// storeInteractionState 保存续接用的上下文。音频输出（TTS、音乐）不放进共用的 responseStates：
// 几十秒的 PCM 就有数 MB，256 个节点会常驻大量内存，下一轮也不会把音频当作模型输入；
// 音频分片带的签名改为纯签名 Part 保留
func (s *server) storeInteractionState(id string, parentID string, current []aistudio.Content, result generationResult) {
	events := make([]aistudio.Event, 0, len(result.events))
	for _, event := range result.events {
		if event.Kind == aistudio.EventMedia && event.Media != nil && strings.HasPrefix(event.Media.MIME, "audio/") {
			if event.ThoughtSignature == "" {
				continue
			}
			event = aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: event.ThoughtSignature}
		}
		events = append(events, event)
	}
	result.events = events
	s.storeResponseState(id, responseState{ParentID: parentID, Contents: current}, result)
}

// validateInteractionResult 确认请求音频时已收到可用音频内容
func validateInteractionResult(request aistudio.GenerateRequest, result generationResult) error {
	for _, modality := range request.Config.ResponseModalities {
		if modality == aistudio.ResponseModalityAudio {
			_, err := joinedAudio(result.media)
			return err
		}
	}
	return nil
}

// resolveInteractionResults 从完整调用历史补齐函数结果名称，并拒绝对不上任何调用的结果。
// 补名称时复制结果再替换：续接历史与已保存的状态共用同一个结果对象，不能原地修改
func resolveInteractionResults(contents []aistudio.Content) error {
	calls := make(map[string]string)
	for _, content := range contents {
		for index, part := range content.Parts {
			if part.FunctionCall != nil {
				calls[part.FunctionCall.ID] = part.FunctionCall.Name
			}
			result := part.FunctionResult
			if result == nil {
				continue
			}
			name := calls[result.ID]
			if name == "" || result.Name != "" && result.Name != name {
				return fmt.Errorf("function result %q must match a preceding function call", result.ID)
			}
			if result.Name == "" {
				resolved := *result
				resolved.Name = name
				content.Parts[index].FunctionResult = &resolved
			}
		}
	}
	return nil
}

// interactionObject 构造 SDK 使用的资源标识、状态与用量；model 为请求的模型名去掉后缀（见 responseModel）；previousID 为请求的
// previous_interaction_id，非空时与官方 Interaction 对象一样回显，不续接的请求不带这个字段
func interactionObject(id string, previousID string, model string, created string, status string, usage *aistudio.Usage) map[string]any {
	object := map[string]any{
		"id": id, "object": "interaction", "model": model,
		"created": created, "updated": time.Now().UTC().Format(time.RFC3339), "status": status,
	}
	if previousID != "" {
		object["previous_interaction_id"] = previousID
	}
	if usage != nil {
		object["usage"] = map[string]any{
			"total_input_tokens": usage.InputTokens, "total_output_tokens": usage.OutputTokens,
			"total_thought_tokens": usage.ReasoningTokens, "total_tool_use_tokens": usage.ToolTokens,
			"total_tokens": usage.TotalTokens,
		}
	}
	return object
}

// interactionStatus 将生成终态转换为交互资源状态：只有输出上限与内容拦截算提前终止，
// 停止序列、malformed_function_call 等其他原因与其他协议一样按正常结束
func interactionStatus(result generationResult) string {
	switch openAIFinishReason(result.finishReason, false) {
	case "length", "content_filter":
		return "incomplete"
	}
	if len(result.toolCalls) > 0 {
		return "requires_action"
	}
	return "completed"
}

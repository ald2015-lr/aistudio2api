package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type httpStatusError interface {
	HTTPStatus() int
}

type statusCodeError interface {
	StatusCode() int
}

type errorCodeProvider interface {
	ErrorCode() string
}

func decodeJSON(r *http.Request, target any) error {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("request body must contain one JSON value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// streamHeaders 写入并刷新流式响应头
// openAIPassthroughCode 返回需要原样放进 OpenAI 错误体的 code；invalid_request 等通用分类按官方保持为 null
func openAIPassthroughCode(code string) string {
	switch code {
	case "file_not_found", "file_too_large", "unsupported_feature", "video_not_ready":
		return code
	default:
		return ""
	}
}

func streamHeaders(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// 关闭 nginx 等反向代理对流式响应的缓冲，否则事件会攒到一定大小才发给客户端
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return http.NewResponseController(w).Flush()
}

// writeSSE 写入具名事件并传播缓冲刷新错误
func writeSSE(w http.ResponseWriter, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if event != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// writeSSEData 写入预先编码好的事件数据（管理事件流的集中推送：多个连接共用同一份字节）并刷新网络缓冲；
// data 为紧凑 JSON（json.Marshal 的输出不含换行），写出的内容与 writeSSE 逐字节相同，只是不再编码、不经 Fprintf 复制
func writeSSEData(w http.ResponseWriter, data []byte) error {
	if _, err := io.WriteString(w, "data: "); err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "\n\n"); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// writeSSEText 写入文本事件并刷新网络缓冲
func writeSSEText(w http.ResponseWriter, data string) error {
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// writeSSEHeartbeat 发送心跳并传播连接错误
func writeSSEHeartbeat(w http.ResponseWriter) error {
	if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func statusFromError(err error) int {
	if errors.Is(err, context.Canceled) {
		return http.StatusServiceUnavailable
	}
	// 抗截断救不回、按配置返回错误：与 publicErrorFor 一致按 502，不按里面最后一轮的错误（可能是期限到期或上游 5xx、429）
	var antiTruncation *aistudio.AntiTruncationFailedError
	if errors.As(err, &antiTruncation) {
		return http.StatusBadGateway
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	// 官网停用了 Build 通道的生成：只能经 Build 处理的请求按它自己的状态码（输入超过 Playground 上限 400，其余 503），
	// Build 的 PROXY_GENERATION_DISABLED 原样落到这里时按 503，不按请求本身的 400（与 publicErrorFor 一致）
	var buildUnavailable *aistudio.BuildGenerationUnavailableError
	if errors.As(err, &buildUnavailable) {
		return buildUnavailable.HTTPStatus()
	}
	if errors.Is(err, aistudio.ErrBuildGenerationDisabled) {
		return http.StatusServiceUnavailable
	}
	// Omni 带图请求被上游以 403 拒绝、不再换号：与 publicErrorFor 一致按 400，不按里面上游错误的 403
	var imageRejected *aistudio.InteractionImageRejectedError
	if errors.As(err, &imageRejected) {
		return imageRejected.HTTPStatus()
	}
	// 号池暂时不可调度（503）与全部冷却（429，经 HTTPStatus）都是服务端原因；
	// 其余 ErrNoEligibleAccount 表示没有账户能处理该请求，属于请求本身的原因
	var notReady *aistudio.AccountsNotReadyError
	if errors.As(err, &notReady) {
		return http.StatusServiceUnavailable
	}
	// 不固定账户的生成选号没有候选：与 publicErrorFor 一致，模型在列为 503，不在号池的模型列表里为 404
	var noServing *aistudio.NoServingAccountError
	if errors.As(err, &noServing) {
		return noServing.HTTPStatus()
	}
	if errors.Is(err, aistudio.ErrNoEligibleAccount) {
		return http.StatusBadRequest
	}
	if errors.Is(err, aistudio.ErrInvalidArgument) {
		return http.StatusBadRequest
	}
	if errors.Is(err, aistudio.ErrModelNotFound) {
		return http.StatusNotFound
	}
	// 候选全部只被需要验证账号的冷却挡住、或租约账号在发出前被需要验证账号的冷却拦下：按 503（与 publicErrorFor 一致，见 verifyParkedPool）
	if _, parked := verifyParkedPool(err); parked {
		return http.StatusServiceUnavailable
	}
	// 租约账号在请求发出前进入冷却（请求没有发到上游）：与全部冷却一样按限流 429 返回，覆盖测试替身的裸哨兵与 errors.Join 包装过的错误
	if errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return http.StatusTooManyRequests
	}
	var contract *aistudio.ToolContractError
	if errors.As(err, &contract) {
		return http.StatusBadGateway
	}
	if isUnverifiedProtocolError(err) {
		return http.StatusBadRequest
	}
	var rpcError *aistudio.RPCError
	if errors.As(err, &rpcError) && rpcError.StatusCode == http.StatusNotFound {
		return http.StatusBadGateway
	}
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		return validHTTPStatus(statusErr.HTTPStatus())
	}
	var codeErr statusCodeError
	if errors.As(err, &codeErr) {
		return validHTTPStatus(codeErr.StatusCode())
	}
	return http.StatusBadGateway
}

// shouldWriteRequestError 判断仍在线的客户端是否需要收到结构化错误
func shouldWriteRequestError(r *http.Request, err error) bool {
	return err != nil && (!errors.Is(err, context.Canceled) || r.Context().Err() == nil)
}

func isUnverifiedProtocolError(err error) bool {
	var unverified *aistudio.UnverifiedProtocolError
	return errors.As(err, &unverified)
}

func validHTTPStatus(status int) int {
	if status >= 400 && status <= 599 {
		return status
	}
	return http.StatusBadGateway
}

func codeFromError(err error, defaultCode string) string {
	var codeErr errorCodeProvider
	if errors.As(err, &codeErr) && codeErr.ErrorCode() != "" {
		return codeErr.ErrorCode()
	}
	return defaultCode
}

func writeAuthError(w http.ResponseWriter, r *http.Request) {
	switch protocolForRequest(r) {
	case "anthropic":
		writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "invalid x-api-key")
	case "gemini":
		writeGeminiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", officialInvalidKeyMessage)
	case "admin":
		writeAdminError(w, http.StatusUnauthorized, "invalid_api_key", "Invalid API Key")
	default:
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Incorrect API key provided.")
	}
}

// writeRouteNotFound 以请求路径所属协议（protocolForRequest）的错误体返回 404，消息含请求的方法与路径：
// "Invalid URL (POST /v1/foo)"，与 OpenAI 官方对未知路径与方法不对的写法一致。代替 Go 默认的纯文本 "404 page not found"，
// 客户端与中转能按协议解析出错误；方法不对（如 GET /v1/chat/completions）同样按 404 返回
func writeRouteNotFound(w http.ResponseWriter, r *http.Request) {
	message := fmt.Sprintf("Invalid URL (%s %s)", r.Method, r.URL.EscapedPath())
	switch protocolForRequest(r) {
	case "gemini":
		writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", message)
	case "anthropic":
		writeAnthropicError(w, http.StatusNotFound, "not_found_error", message)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", message)
	}
}

func protocolForRequest(r *http.Request) string {
	switch {
	// /v1/interactions 是 Gemini Interactions 的稳定版入口，与 /v1beta/interactions 一样返回 Gemini 格式错误
	case strings.HasPrefix(r.URL.Path, "/v1beta/"), r.URL.Path == "/v1/interactions":
		return "gemini"
	case strings.HasPrefix(r.URL.Path, "/v1/messages"), r.Header.Get("Anthropic-Version") != "":
		return "anthropic"
	case strings.HasPrefix(r.URL.Path, "/api/"):
		return "admin"
	default:
		return "openai"
	}
}

// writeOpenAIError 以 OpenAI 官方结构返回错误；消息含中文等内部说明时换成官方措辞，原文只写管理日志
func writeOpenAIError(w http.ResponseWriter, status int, code string, message string) {
	recordResponseError(w, nil, message)
	writeJSON(w, status, openAIErrorBody(publicError{
		Status: status, Message: publicText(status, message), Kind: kindForOpenAICode(code), Code: openAIPassthroughCode(code),
	}))
}

// openAIErrorType 为 OpenAI 官方错误类型：429 为 requests，5xx 为 server_error，其余为 invalid_request_error
func openAIErrorType(status int, _ string) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "requests"
	case status >= http.StatusInternalServerError:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

// writeAnthropicError 以 Anthropic 官方结构返回错误（含 request_id）
func writeAnthropicError(w http.ResponseWriter, status int, errorType string, message string) {
	recordResponseError(w, nil, message)
	body := map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errorType, "message": publicText(status, message)},
	}
	if requestID := accessLogRequestID(w); requestID != "" {
		body["request_id"] = requestID
	}
	writeJSON(w, status, body)
}

// writeGeminiError 以 Gemini API 官方结构返回错误
func writeGeminiError(w http.ResponseWriter, status int, statusName string, message string) {
	recordResponseError(w, nil, message)
	writeJSON(w, status, geminiErrorBody(publicError{Status: status, RPC: statusName, Message: publicText(status, message)}))
}

func writeAdminError(w http.ResponseWriter, status int, code string, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"code":    code,
		"message": message,
	}})
}

func openAIErrorCode(err error) string {
	if errors.Is(err, context.Canceled) {
		return "request_canceled"
	}
	if errors.Is(err, aistudio.ErrModelNotFound) {
		return "model_not_found"
	}
	var notReady *aistudio.AccountsNotReadyError
	if errors.As(err, &notReady) {
		return "account_unavailable"
	}
	var noServing *aistudio.NoServingAccountError
	if errors.As(err, &noServing) {
		if !noServing.Listed {
			return "model_not_found"
		}
		return "model_unavailable"
	}
	if errors.Is(err, aistudio.ErrNoEligibleAccount) {
		return "account_required"
	}
	if errors.Is(err, aistudio.ErrInvalidArgument) {
		return "invalid_request"
	}
	if isUnverifiedProtocolError(err) {
		return "invalid_request"
	}
	switch statusFromError(err) {
	case http.StatusNotFound:
		return codeFromError(err, "model_not_found")
	default:
		return codeFromError(err, "upstream_error")
	}
}

func anthropicErrorType(err error) string {
	if isUnverifiedProtocolError(err) {
		return "invalid_request_error"
	}
	switch statusFromError(err) {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func geminiErrorStatus(err error) string {
	switch statusFromError(err) {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	default:
		return "INTERNAL"
	}
}

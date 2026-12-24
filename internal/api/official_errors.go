package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 返回给客户端的错误统一用官方格式与官方措辞（Google Gemini API 原文）。
// 内部详细原因（中文、账号、上游协议细节）只写管理日志，不再原样返回给客户端。
const (
	officialInternalMessage    = "An internal error has occurred. Please retry or report in https://developers.generativeai.google/guide/troubleshooting"
	officialUnavailableMessage = "The service is currently unavailable."
	officialOverloadedMessage  = "The model is overloaded. Please try again later."
	officialExhaustedMessage   = "Resource has been exhausted (e.g. check quota)."
	officialDeadlineMessage    = "Deadline expired before operation could complete."
	officialInvalidMessage     = "Request contains an invalid argument."
	// officialContextLengthMessage 为输入超过模型上限、上游原文不可用时的措辞
	officialContextLengthMessage = "The input token count exceeds the maximum number of tokens allowed."
	officialNotFoundMessage      = "Requested entity was not found."
	officialInvalidKeyMessage    = "API key not valid. Please pass a valid API key."
	officialTooLargeMessage      = "Request payload size exceeds the limit."
	// officialUnnamedFunctionCallMessage 用于上游返回的函数调用没有函数名、客户端无法执行（没有官方原文，措辞与官方风格一致）
	officialUnnamedFunctionCallMessage = "The model returned a function call without a function name, so it cannot be executed. Please retry."
	// officialUltraUnavailableMessage 用于 /ultra 请求时 Ultra 号池没有可用账户（没有官方原文，措辞沿用服务不可用的官方说法）
	officialUltraUnavailableMessage = "The service is currently unavailable: no account in the Ultra pool is ready."
	// officialProUnavailableMessage 用于 /pro 请求时 Pro 号池没有可用账户（含请求进行中 PRO_POOL 被关闭），措辞与 Ultra 号池的相同
	officialProUnavailableMessage = "The service is currently unavailable: no account in the Pro pool is ready."
	// officialBuildDisabledMessage 用于官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED）、又没有其他通道接下请求的兜底（没有官方原文）
	officialBuildDisabledMessage = "The service is currently unavailable: AI Studio has disabled generation through the Build channel. Please try again later."
	// officialAntiTruncationFailedMessage 用于抗截断救不回、按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error，aistudio.AntiTruncationFailedError，
	// docs/anti-truncation.md 3.7.4）的断流类原因（interrupted：断流、浏览器无回应、期限、504、4xx 等）。没有官方原文，措辞与官方风格一致；
	// 不含 new-api 的自动禁用关键词
	officialAntiTruncationFailedMessage = "The response was interrupted upstream and could not be completed. Please retry."
	// officialAntiTruncationEndedMessageFormat 用于抗截断救不回、按配置返回错误的上游异常结束类原因（other、unspecified、malformed_function_call 等），
	// %s 为原因（与 provider_finish_reason 的取值相同）；不对它们也写 interrupted，免得说得不如实
	officialAntiTruncationEndedMessageFormat = "The response ended early upstream (%s) and could not be completed. Please retry."
)

// antiTruncationEndedReasons 为写进 officialAntiTruncationEndedMessageFormat 的原因（aistudio 体面结束时 ProviderReason 的固定取值，
// interrupted 之外）；不在这里的原因（含 interrupted）一律用 officialAntiTruncationFailedMessage，对外消息里不出现名单外的文字
var antiTruncationEndedReasons = map[string]bool{
	"other": true, "unspecified": true, "malformed_function_call": true, "unexpected_tool_call": true,
	"too_many_tool_calls": true, "missing_thought_signature": true, "malformed_response": true, "policy_frame": true,
}

// antiTruncationFailedMessage 返回抗截断救不回、按配置返回错误时的对外消息
func antiTruncationFailedMessage(reason string) string {
	reason = strings.ToLower(strings.TrimSpace(reason))
	if antiTruncationEndedReasons[reason] {
		return fmt.Sprintf(officialAntiTruncationEndedMessageFormat, reason)
	}
	return officialAntiTruncationFailedMessage
}

// 错误类别：决定 OpenAI 的 code/param 与 Anthropic 的错误类型、措辞
const (
	publicKindContextLength = "context_length"
	publicKindBlocked       = "blocked"
	publicKindRateLimit     = "rate_limit"
	publicKindModelNotFound = "model_not_found"
	publicKindAuth          = "auth"
	publicKindOverloaded    = "overloaded"
)

// publicError 为返回给客户端的错误：HTTP 状态码、Google RPC 状态名、官方措辞的英文消息与类别
type publicError struct {
	Status  int
	RPC     string
	Message string
	Kind    string
	// Code 为 OpenAI 错误体的 code（类别没有对应 code 时使用）
	Code string
}

var rpcStatusNames = map[int64]string{
	1: "CANCELLED", 2: "UNKNOWN", 3: "INVALID_ARGUMENT", 4: "DEADLINE_EXCEEDED", 5: "NOT_FOUND",
	6: "ALREADY_EXISTS", 7: "PERMISSION_DENIED", 8: "RESOURCE_EXHAUSTED", 9: "FAILED_PRECONDITION",
	10: "ABORTED", 11: "OUT_OF_RANGE", 12: "UNIMPLEMENTED", 13: "INTERNAL", 14: "UNAVAILABLE",
	15: "DATA_LOSS", 16: "UNAUTHENTICATED",
}

// blockReasonDescriptions 为 Gemini API BlockReason 枚举的官方说明
var blockReasonDescriptions = map[string]string{
	"SAFETY":             "Prompt was blocked due to safety reasons.",
	"OTHER":              "Prompt was blocked due to unknown reasons.",
	"BLOCKLIST":          "Prompt was blocked due to the terms which are included from the terminology blocklist.",
	"PROHIBITED_CONTENT": "Prompt was blocked due to prohibited content.",
	"IMAGE_SAFETY":       "Candidates blocked due to unsafe image generation content.",
}

// publicErrorFor 把内部错误映射为官方格式的客户端错误。
// 号池内部问题（账号认证、权限、目录、未就绪、重启中）一律按服务不可用返回：
// 401/403 透传给 new-api 等中转会让它自动禁用整个渠道，而这些问题与客户端的密钥无关
func publicErrorFor(err error, model string) publicError {
	if err == nil {
		return publicError{Status: http.StatusInternalServerError, RPC: "INTERNAL", Message: officialInternalMessage}
	}
	// 抗截断救不回、按配置返回错误（已写内容丢掉，docs/anti-truncation.md 3.7.4、3.16）：一律按网关错误 502 与固定英文文案返回，不按里面
	// 最后一轮的错误（上游 5xx、504、429、本服务期限等）映射，上游原文不对外；是否换渠道重试交给中转。最先认：它能 Unwrap 到那些错误
	var antiTruncation *aistudio.AntiTruncationFailedError
	if errors.As(err, &antiTruncation) {
		return publicError{Status: http.StatusBadGateway, RPC: "INTERNAL", Message: antiTruncationFailedMessage(antiTruncation.Reason)}
	}
	// 因降级拒绝：与上游输入被拦截（PROHIBITED_CONTENT）返回同样的 400 与错误类别（OpenAI code 为 content_policy_violation），
	// 措辞用 Google 内容策略拦截的官方说明
	var downgraded *aistudio.ModelDowngradedError
	if errors.As(err, &downgraded) {
		// 服务配置可改为 503：如实说明换了模型，客户端与中转按服务暂时不可用重试或切换渠道
		if downgraded.HTTPStatus() == http.StatusServiceUnavailable {
			return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: aistudio.DowngradeUnavailableMessage, Kind: publicKindOverloaded}
		}
		return publicError{Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT", Message: aistudio.DowngradePublicMessage, Kind: publicKindBlocked}
	}
	// 模型过载（上游 503、协议错误码 14）结束的请求（刹车拒绝、过载快速失败、换号用尽仍过载，见 aistudio.ModelOverloadedError）：一律按 503
	// UNAVAILABLE 与官方过载文案返回（Messages 格式为 overloaded_error，Gemini 为 UNAVAILABLE），Retry-After 与消息末尾的重试提示按它的 RetryAt。
	// 必须在 RPCError 之前认：刹车拒绝没有上游错误，落到后面会成为 “The service is currently unavailable.” 与 api_error
	var overloaded *aistudio.ModelOverloadedError
	if errors.As(err, &overloaded) {
		return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: officialOverloadedMessage, Kind: publicKindOverloaded}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return publicError{Status: http.StatusGatewayTimeout, RPC: "DEADLINE_EXCEEDED", Message: officialDeadlineMessage}
	}
	if errors.Is(err, context.Canceled) {
		return unavailablePublicError()
	}
	// 官网停用了 Build 通道的生成，而请求只能经 Build 处理：输入超过 Playground 上限按输入过长返回 400（写明上限，客户端可以压缩上下文），
	// 只能经 Build 调用的模型与 Playground 接不了的请求按 503 返回；PROXY_GENERATION_DISABLED 原文只写管理日志
	var buildUnavailable *aistudio.BuildGenerationUnavailableError
	if errors.As(err, &buildUnavailable) {
		if buildUnavailable.HTTPStatus() == http.StatusBadRequest {
			return publicError{
				Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT", Message: buildUnavailable.PublicMessage(), Kind: publicKindContextLength,
			}
		}
		return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: buildUnavailable.PublicMessage()}
	}
	// Interaction 模型（gemini-omni）的视频输入（及不能内联的图片）需要已授权 Google Drive 的账号：号池里没有可用账号、指定账号没有授权时为
	// 400 FAILED_PRECONDITION，换号次数用完为 503；英文说明原样返回，不换成通用的参数错误措辞
	var driveRequired *aistudio.DriveRequiredError
	if errors.As(err, &driveRequired) {
		return publicError{Status: driveRequired.HTTPStatus(), RPC: driveRequired.RPCStatus(), Message: driveRequired.PublicMessage()}
	}
	// Interaction 模型（gemini-omni）的带图请求被上游以 HTTP 403 / 协议错误码 7 拒绝、本请求不再换号（见 aistudio.InteractionImageRejectedError）：
	// 按 400 FAILED_PRECONDITION 返回英文说明（Omni 拒绝了带图请求，可以去掉图片重试）。不按上游的 403 映射成 503：401、403 与
	// “does not have permission” 一类原文会让 new-api 等中转自动禁用整个渠道，5xx 又会让中转立即换渠道重发同一个带图请求；
	// 400 不触发自动禁用，中转也不重发，客户端直接看到说明
	var imageRejected *aistudio.InteractionImageRejectedError
	if errors.As(err, &imageRejected) {
		return publicError{Status: imageRejected.HTTPStatus(), RPC: imageRejected.RPCStatus(), Message: imageRejected.PublicMessage()}
	}
	// 兜底：Build 的 PROXY_GENERATION_DISABLED（400）不按请求本身的参数错误透给客户端
	if errors.Is(err, aistudio.ErrBuildGenerationDisabled) {
		return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: officialBuildDisabledMessage}
	}
	// 上游回复违反了客户端要求的工具约束（同账号重新生成之后仍不满足）：按网关错误返回，客户端与中转可以重试；说明写明是哪种违约
	// （没有调用要求的函数、调用了没选的函数、参数不符合 strict Schema）与共生成了几次（没有官方原文，措辞与官方风格一致）
	var contract *aistudio.ToolContractError
	if errors.As(err, &contract) {
		return publicError{Status: http.StatusBadGateway, RPC: "INTERNAL", Message: contract.PublicMessage()}
	}
	// 重新生成用完仍以 MALFORMED_FUNCTION_CALL、UNEXPECTED_TOOL_CALL 或 MALFORMED_RESPONSE 结束、没有交出任何内容（ABNORMAL_FINISH_ERROR
	// 打开时，见 app/abnormal_finish.go）：按网关错误返回，客户端与中转可以重试；说明写明结束原因与共生成了几次，上游说明不对外
	var abnormal *aistudio.AbnormalFinishError
	if errors.As(err, &abnormal) {
		return publicError{Status: http.StatusBadGateway, RPC: "INTERNAL", Message: abnormal.PublicMessage()}
	}
	// 上游返回的函数调用没有函数名：无法交给客户端执行，按网关错误返回并写明原因（原先落到兜底的 500 通用措辞）
	if errors.Is(err, aistudio.ErrFunctionCallMissingName) {
		return publicError{Status: http.StatusBadGateway, RPC: "INTERNAL", Message: officialUnnamedFunctionCallMessage}
	}
	var blocked *aistudio.PromptFeedbackError
	if errors.As(err, &blocked) {
		return publicError{
			Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT",
			Message: blockedPromptMessage(blocked.Reason), Kind: publicKindBlocked,
		}
	}
	// OpenAI Images 没有得到图片：内容拦截与只回文字的按 400，其余按 502（见 openai_image_result.go）
	var missing *openAIImageMissingError
	if errors.As(err, &missing) {
		return missing.publicError()
	}
	// Ultra 主用模型额度不足立即结束：与全部冷却一样按 429 与固定的官方文案返回，Retry-After 按 RetryAt 写入。
	// 最后一次上游额度错误（Cause）的原文不放进对外消息：其中的 "You exceeded your current quota" 会触发 new-api 等中转自动禁用渠道
	var quota *aistudio.PrimaryQuotaError
	if errors.As(err, &quota) {
		return rateLimitPublicError()
	}
	var rpcError *aistudio.RPCError
	if errors.As(err, &rpcError) {
		return upstreamPublicError(rpcError)
	}
	// 候选全部只被需要验证账号的冷却挡住（整户暂停或单个模型需要验证，只能靠人工验证恢复，30 天只是兜底上限）：按 503 UNAVAILABLE 返回，
	// 不带 Retry-After 与 “Please try again in …”（原先按 429 返回、重试提示长达 2592000 秒）；/ultra、/pro 写明号池，其余按
	// “模型在列、暂时没有账户能接”（与 NoServingAccountError 同一措辞与 code）。不暴露上游原文
	if pool, parked := verifyParkedPool(err); parked {
		return verifyParkedPublicError(pool, model)
	}
	var cooling *aistudio.AllCoolingError
	if errors.As(err, &cooling) {
		return rateLimitPublicError()
	}
	// 租约账号在请求发出前进入冷却、又不能再换号：与全部冷却一样按 429 返回，带类型时 RetryAt 写进 Retry-After；原先落到兜底的 502/500
	if errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return rateLimitPublicError()
	}
	// 主用模型排队超过上限（号池繁忙）：与全部冷却一样按 429 返回，Retry-After 由 setRetryAfter 按 RetryAt 写入
	var busy *aistudio.CapacityBusyError
	if errors.As(err, &busy) {
		return rateLimitPublicError()
	}
	// 号池一侧的暂时性原因（账户需要重新登录、已停用、被占用，号池为空或目录尚未加载）：按服务暂时不可用返回
	var notReady *aistudio.AccountsNotReadyError
	if errors.As(err, &notReady) {
		switch notReady.Pool {
		case aistudio.PoolScopeUltra:
			// /ultra 请求：说明是 Ultra 号池暂时没有可用账户，调用方可以改走普通路径或稍后重试
			return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: officialUltraUnavailableMessage}
		case aistudio.PoolScopePro:
			// /pro 请求：Pro 号池暂时没有可用账户（不借用其他号池），或请求进行中 PRO_POOL 被关闭
			return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: officialProUnavailableMessage}
		}
		return unavailablePublicError()
	}
	if errors.Is(err, aistudio.ErrModelNotFound) {
		return withOtherPoolHint(err, modelNotFoundPublicError(model))
	}
	// 不固定账户的生成选号没有候选（见 aistudio.NoServingAccountError）：模型不在这个号池的模型列表里（权益、方法或启用的上游通道接不了）
	// 按 404 NOT_FOUND 与写明原因类别的英文说明（OpenAI code 为 model_not_found），模型在列、暂时没有账户能接按 503 UNAVAILABLE
	// （OpenAI code 为 model_unavailable，Retry-After 由 setRetryAfter 写入）；核对摘要只写管理日志
	var noServing *aistudio.NoServingAccountError
	if errors.As(err, &noServing) {
		public := publicError{Status: noServing.HTTPStatus(), RPC: noServing.RPCStatus(), Message: noServing.PublicMessage(), Code: "model_unavailable"}
		if !noServing.Listed {
			public.Kind, public.Code = publicKindModelNotFound, ""
			public = withOtherPoolHint(err, public)
		}
		return public
	}
	// 号池中没有任何账户能处理请求的模型、能力或通道组合：属于请求本身的原因，指明模型时按模型不存在返回 404
	if errors.Is(err, aistudio.ErrNoEligibleAccount) {
		if strings.TrimSpace(model) != "" {
			return modelNotFoundPublicError(model)
		}
		return invalidPublicError(err)
	}
	if errors.Is(err, aistudio.ErrInvalidArgument) || isUnverifiedProtocolError(err) {
		return invalidPublicError(err)
	}
	return statusPublicError(statusFromError(err), err)
}

// upstreamPublicError 映射 AI Studio 返回的上游错误：优先按 RPC 状态码判断，其次按 HTTP 状态码。
// 输入 token 超过上限（提示词过长）不看上游状态码：部分账号的 131072 输入上限由上游按 429 RESOURCE_EXHAUSTED 返回，
// 客户端按 429 重试或中转按限流处理都没有意义，一律按 400 返回。其中账号上限（131072 写法，见 aistudio.InputTokenCapError）
// 按与安全拦截相同的文案返回（"Prompt was blocked due to prohibited content. (blockReason: PROHIBITED_CONTENT)"，
// OpenAI code 为 content_policy_violation），不向客户端暴露账号的输入上限；带具体计数的模型本身上限仍返回谷歌原文，
// OpenAI 附 context_length_exceeded 以便 Codex 等客户端自动压缩上下文
func upstreamPublicError(rpcError *aistudio.RPCError) publicError {
	name := rpcStatusNames[rpcError.Code]
	status := rpcError.StatusCode
	if aistudio.InputTokenCapError(rpcError) {
		return publicError{
			Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT",
			Message: blockedPromptMessage("PROHIBITED_CONTENT"), Kind: publicKindBlocked,
		}
	}
	if aistudio.InputTokenLimitError(rpcError) {
		return publicError{
			Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT",
			Message: upstreamMessageOr(rpcError, officialContextLengthMessage), Kind: publicKindContextLength,
		}
	}
	switch {
	case name == "RESOURCE_EXHAUSTED" || name == "" && status == http.StatusTooManyRequests:
		return rateLimitPublicError()
	case name == "UNAUTHENTICATED" || name == "PERMISSION_DENIED" || name == "NOT_FOUND" ||
		name == "" && (status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound):
		return unavailablePublicError()
	case name == "UNAVAILABLE" || name == "" && status == http.StatusServiceUnavailable:
		return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: officialOverloadedMessage, Kind: publicKindOverloaded}
	case name == "DEADLINE_EXCEEDED" || name == "" && status == http.StatusGatewayTimeout:
		return publicError{Status: http.StatusGatewayTimeout, RPC: "DEADLINE_EXCEEDED", Message: officialDeadlineMessage}
	case name == "UNIMPLEMENTED":
		return publicError{Status: http.StatusNotImplemented, RPC: name, Message: upstreamMessageOr(rpcError, "Method not implemented.")}
	case name == "INVALID_ARGUMENT" || name == "FAILED_PRECONDITION" || name == "OUT_OF_RANGE" ||
		name == "" && status >= http.StatusBadRequest && status < http.StatusInternalServerError:
		// 客户端输入问题（如 token 超限、参数不合法）：返回谷歌原文，去掉内部标记
		rpc := name
		if rpc == "" {
			rpc = "INVALID_ARGUMENT"
		}
		httpStatus := status
		if httpStatus < http.StatusBadRequest || httpStatus >= http.StatusInternalServerError {
			// Build 通道的上游错误统一记为 502，这里按 RPC 状态码还原为 400
			httpStatus = http.StatusBadRequest
		}
		result := publicError{Status: httpStatus, RPC: rpc, Message: upstreamMessageOr(rpcError, officialInvalidMessage)}
		if isContextLengthMessage(result.Message) {
			result.Kind = publicKindContextLength
		}
		return result
	}
	return publicError{Status: http.StatusInternalServerError, RPC: "INTERNAL", Message: officialInternalMessage}
}

// statusPublicError 按内部错误的 HTTP 状态码给出官方措辞
func statusPublicError(status int, err error) publicError {
	switch {
	case status == http.StatusTooManyRequests:
		return rateLimitPublicError()
	case status == http.StatusServiceUnavailable:
		return unavailablePublicError()
	case status == http.StatusGatewayTimeout:
		return publicError{Status: status, RPC: "DEADLINE_EXCEEDED", Message: officialDeadlineMessage}
	case status >= http.StatusInternalServerError:
		return publicError{Status: http.StatusInternalServerError, RPC: "INTERNAL", Message: officialInternalMessage}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return unavailablePublicError()
	case status == http.StatusNotFound:
		return publicError{Status: status, RPC: "NOT_FOUND", Message: englishMessageOr(err, officialNotFoundMessage)}
	case status == http.StatusRequestEntityTooLarge:
		return publicError{Status: status, RPC: "INVALID_ARGUMENT", Message: englishMessageOr(err, officialTooLargeMessage)}
	case status >= http.StatusBadRequest:
		result := invalidPublicError(err)
		result.Status = status
		return result
	}
	return publicError{Status: http.StatusInternalServerError, RPC: "INTERNAL", Message: officialInternalMessage}
}

// verifyParkedPool 判断错误是否为候选全部只被需要验证账号的冷却挡住（Parked 的 AllCoolingError），或租约账号在发出前被需要验证账号的
// 冷却拦下（AccountCoolingDownError.VerifyParked），返回请求的号池（两种错误各自带的 Pool：后者由生成路径在请求以它结束时补上，
// /pro、/ultra 的说法与选号就判成 Parked 时相同）
func verifyParkedPool(err error) (aistudio.PoolScope, bool) {
	var cooling *aistudio.AllCoolingError
	if errors.As(err, &cooling) && cooling.Parked {
		return cooling.Pool, true
	}
	var blocked *aistudio.AccountCoolingDownError
	if errors.As(err, &blocked) && blocked.VerifyParked() {
		return blocked.Pool, true
	}
	return aistudio.PoolScopeAll, false
}

// verifyParkedPublicError 为 verifyParkedPool 成立时的对外错误：503 UNAVAILABLE、OpenAI code model_unavailable；/ultra、/pro 用号池的说法
func verifyParkedPublicError(pool aistudio.PoolScope, model string) publicError {
	public := publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Code: "model_unavailable"}
	switch pool {
	case aistudio.PoolScopeUltra:
		public.Message = officialUltraUnavailableMessage
	case aistudio.PoolScopePro:
		public.Message = officialProUnavailableMessage
	default:
		public.Message = (&aistudio.NoServingAccountError{Model: model, Listed: true}).PublicMessage()
	}
	return public
}

func unavailablePublicError() publicError {
	return publicError{Status: http.StatusServiceUnavailable, RPC: "UNAVAILABLE", Message: officialUnavailableMessage}
}

// rateLimitPublicError 号池限流：不能用谷歌新版配额文案 "You exceeded your current quota"，
// 它在 new-api 默认的自动禁用关键词里，会让中转把整个渠道禁掉
func rateLimitPublicError() publicError {
	return publicError{Status: http.StatusTooManyRequests, RPC: "RESOURCE_EXHAUSTED", Message: officialExhaustedMessage, Kind: publicKindRateLimit}
}

func invalidPublicError(err error) publicError {
	return publicError{Status: http.StatusBadRequest, RPC: "INVALID_ARGUMENT", Message: publicInvalidMessage(err)}
}

// withOtherPoolHint 在普通路径的模型不存在说明后追加改用入口的英文提示：请求号池里没有账户能服务、Pro 或 Ultra 号池里有
// （aistudio.ModelInOtherPoolError，只在 app 选号失败的错误路径上构造，见 missingModelError），
// 如 "... Call ListModels to see the list of available models. This model is available through the /pro or /ultra endpoints."；
// 状态码、错误代码（model_not_found）不变，其他错误原样返回
func withOtherPoolHint(err error, public publicError) publicError {
	var other *aistudio.ModelInOtherPoolError
	if !errors.As(err, &other) {
		return public
	}
	if hint := other.PublicHint(); hint != "" {
		public.Message = strings.TrimSpace(public.Message) + " " + hint
	}
	return public
}

func modelNotFoundPublicError(model string) publicError {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if model == "" {
		return publicError{Status: http.StatusNotFound, RPC: "NOT_FOUND", Message: officialNotFoundMessage, Kind: publicKindModelNotFound}
	}
	return publicError{
		Status: http.StatusNotFound, RPC: "NOT_FOUND", Kind: publicKindModelNotFound,
		Message: "models/" + model + " is not found for API version v1beta, or is not supported for generateContent. " +
			"Call ListModels to see the list of available models and their supported methods.",
	}
}

// blockedPromptMessage 输入被安全策略拦截：官方 API 返回 promptFeedback.blockReason，这里给出同样的枚举与官方说明
func blockedPromptMessage(reason string) string {
	name := strings.ToUpper(strings.TrimSpace(reason))
	name = strings.NewReplacer(" ", "_", "-", "_").Replace(name)
	name = strings.TrimPrefix(name, "BLOCK_REASON_")
	if name == "" {
		name = "BLOCK_REASON_UNSPECIFIED"
	}
	description, ok := blockReasonDescriptions[name]
	if !ok {
		description = "Prompt was blocked."
	}
	return description + " (blockReason: " + name + ")"
}

// publicInvalidMessage 请求参数错误：英文说明原样保留，中文等内部说明换成官方通用措辞
func publicInvalidMessage(err error) string {
	if err == nil {
		return officialInvalidMessage
	}
	message := strings.TrimSpace(err.Error())
	message = strings.TrimSpace(strings.TrimPrefix(message, aistudio.ErrInvalidArgument.Error()))
	message = strings.TrimSpace(strings.TrimPrefix(message, ":"))
	if message == "" || containsCJK(message) || strings.Contains(message, "AI Studio") {
		return officialInvalidMessage
	}
	return message
}

func englishMessageOr(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	message := strings.TrimSpace(err.Error())
	if message == "" || containsCJK(message) || strings.Contains(message, "AI Studio") {
		return fallback
	}
	return message
}

func upstreamMessageOr(rpcError *aistudio.RPCError, fallback string) string {
	message := cleanUpstreamMessage(rpcError.Message)
	if message == "" || containsCJK(message) || message == http.StatusText(rpcError.StatusCode) {
		return fallback
	}
	return message
}

// cleanUpstreamMessage 去掉上游消息里的内部标记，只保留谷歌官方原文（与 aistudio 包按文案开头识别错误时的清洗相同）
func cleanUpstreamMessage(message string) string {
	return aistudio.CleanUpstreamMessage(message)
}

func isContextLengthMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "input token count") || strings.Contains(lower, "maximum number of tokens") ||
		strings.Contains(lower, "context length") || strings.Contains(lower, "context window")
}

// containsCJK 判断消息是否含中日韩文字或全角符号（内部说明），这类消息不直接返回给客户端
func containsCJK(message string) bool {
	for _, r := range message {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
			r >= 0x3000 && r <= 0x303F || r >= 0xFF00 && r <= 0xFFEF {
			return true
		}
	}
	return false
}

// genericStatusMessage 为只有状态码、没有可用英文说明时的官方措辞
func genericStatusMessage(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return officialInvalidKeyMessage
	case status == http.StatusNotFound:
		return officialNotFoundMessage
	case status == http.StatusRequestEntityTooLarge:
		return officialTooLargeMessage
	case status == http.StatusTooManyRequests:
		return officialExhaustedMessage
	case status == http.StatusServiceUnavailable:
		return officialUnavailableMessage
	case status == http.StatusGatewayTimeout:
		return officialDeadlineMessage
	case status >= http.StatusInternalServerError:
		return officialInternalMessage
	default:
		return officialInvalidMessage
	}
}

// publicText 兜底：直接传入的消息含中文等内部说明时换成对应状态码的官方措辞
func publicText(status int, message string) string {
	message = strings.TrimSpace(message)
	if message == "" || containsCJK(message) {
		return genericStatusMessage(status)
	}
	return message
}

func kindForOpenAICode(code string) string {
	switch code {
	case "invalid_api_key":
		return publicKindAuth
	case "model_not_found":
		return publicKindModelNotFound
	case "rate_limit_exceeded":
		return publicKindRateLimit
	default:
		return ""
	}
}

// openAIErrorBody 为 OpenAI 官方错误结构：message、type、param、code
func openAIErrorBody(public publicError) map[string]any {
	var code, param any
	switch public.Kind {
	case publicKindContextLength:
		code, param = "context_length_exceeded", "messages"
	case publicKindRateLimit:
		code = "rate_limit_exceeded"
	case publicKindModelNotFound:
		code, param = "model_not_found", "model"
	case publicKindBlocked:
		code = "content_policy_violation"
	case publicKindAuth:
		code = "invalid_api_key"
	default:
		if public.Code != "" {
			code = public.Code
		}
	}
	return map[string]any{"error": map[string]any{
		"message": public.Message,
		"type":    openAIErrorType(public.Status, ""),
		"param":   param,
		"code":    code,
	}}
}

// geminiErrorBody 为 Gemini API 官方错误结构：code、message、status
func geminiErrorBody(public publicError) map[string]any {
	return map[string]any{"error": map[string]any{
		"code":    public.Status,
		"message": public.Message,
		"status":  public.RPC,
	}}
}

// anthropicErrorBody 为 Anthropic 官方错误结构；token 超限按官方措辞以 "prompt is too long" 开头，
// Claude Code 等客户端据此自动压缩上下文
func anthropicErrorBody(public publicError, requestID string) map[string]any {
	message := public.Message
	if public.Kind == publicKindContextLength && !strings.HasPrefix(strings.ToLower(message), "prompt is too long") {
		message = "prompt is too long: " + message
	}
	body := map[string]any{
		"type":  "error",
		"error": map[string]string{"type": anthropicTypeForStatus(public.Status, public.Kind), "message": message},
	}
	if requestID != "" {
		body["request_id"] = requestID
	}
	return body
}

func anthropicTypeForStatus(status int, kind string) string {
	switch {
	case status == http.StatusBadRequest:
		return "invalid_request_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case kind == publicKindOverloaded:
		return "overloaded_error"
	case status >= http.StatusInternalServerError:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

// retryAtProvider 由能给出最早恢复时间的错误实现（如全部候选账户冷却）
type retryAtProvider interface {
	RetryAt() time.Time
}

const (
	// Retry-After 在建议重试时间上随机往后加 0 到 min(建议间隔/5s, 3) 秒（不到 5 秒不加）：冷却一到期，
	// 拿到同一个恢复时间的请求不会在同一秒一起涌上来。只往后加，不早于真实恢复时间
	retryAfterJitterStep = 5 * time.Second
	retryAfterJitterMax  = 3
)

// retryAfterSeconds 返回写进 Retry-After 的整秒数：建议间隔向上取整、至少 1 秒，再按 retryAfterJitterStep 加随机抖动。
// 内部的恢复时间（RetryAt、进度里的“建议重试=”）不受影响
func retryAfterSeconds(until time.Time, now time.Time) int64 {
	wait := until.Sub(now)
	seconds := max(int64(math.Ceil(wait.Seconds())), 1)
	if spread := min(int64(wait/retryAfterJitterStep), retryAfterJitterMax); spread > 0 {
		// math/rand/v2 的顶层函数并发安全
		seconds += rand.Int64N(spread + 1)
	}
	return seconds
}

// retrySecondsFor 返回 429、503 且错误给出了最早恢复时间时建议重试的整秒数（向上取整，至少 1 秒，较长的间隔另加随机抖动，
// 见 retryAfterSeconds），否则为 0。同一个错误只算一次：Retry-After 与消息末尾的重试提示（retryHintMessage）写同一个值
func retrySecondsFor(err error, status int) int64 {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return 0
	}
	var provider retryAtProvider
	if !errors.As(err, &provider) {
		return 0
	}
	until := provider.RetryAt()
	if until.IsZero() {
		return 0
	}
	return retryAfterSeconds(until, time.Now())
}

// setRetryAfter 在 seconds 大于 0 时写入 Retry-After（见 retrySecondsFor），客户端与中转据此退避，不必盲目重试
func setRetryAfter(w http.ResponseWriter, seconds int64) {
	if seconds > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
}

// retryHintMessage 在 seconds 大于 0 时于消息末尾按 OpenAI 限流消息的写法另起一句 "Please try again in <seconds>s."（按上游
// Mag1cFall/AIStudio2API cd3d4ab 移植）：只读响应体、读不到 Retry-After 的客户端（流内错误事件没有响应头）也知道多久后重试。
// 这句不含 new-api 的自动禁用关键词（"You exceeded your current quota" 等），不会让中转禁用渠道
func retryHintMessage(message string, seconds int64) string {
	if seconds <= 0 {
		return message
	}
	message = strings.TrimSpace(message)
	if !strings.HasSuffix(message, ".") {
		message += "."
	}
	return message + " Please try again in " + strconv.FormatInt(seconds, 10) + "s."
}

// publicErrorWithRetry 返回 publicErrorFor 的结果与建议重试的整秒数（见 retrySecondsFor）：有秒数时消息末尾带重试提示
func publicErrorWithRetry(err error, model string) (publicError, int64) {
	public := publicErrorFor(err, model)
	seconds := retrySecondsFor(err, public.Status)
	public.Message = retryHintMessage(public.Message, seconds)
	return public, seconds
}

// LimitReasonHeader 为 429 响应与模型过载的 503 响应上区分原因的响应头（N5）：对外文案与状态码不变（兼容中转与客户端），
// 只多一个头，客户端、中转与排查时据此知道 429 是本地排队或冷却产生的，还是上游拒绝；503 只在模型过载时写（见 setLimitReason），
// 区分请求到过上游、因过载结束与刹车中本地拒绝
const LimitReasonHeader = "X-AIStudio2API-Reason"

// 原因响应头的取值：前四个只写在 429 上，模型过载的两个只写在 503 上
const (
	// LimitReasonLocalQueue 为本地排队超限（号池繁忙：没有空闲的账号或 Worker），请求多半没有发往上游
	LimitReasonLocalQueue = "local_queue"
	// LimitReasonLocalCooling 为本地冷却：候选账户全部冷却，或租约账户在发出前进入冷却
	LimitReasonLocalCooling = "local_cooling"
	// LimitReasonUpstreamQuota 为上游额度或限流 429（含换号重试已达上限；含额度试探暂停中：按上游每日额度证据在本地拒绝、
	// 没有为该请求冷启动，见 app/quota_probe.go）
	LimitReasonUpstreamQuota = "upstream_quota"
	// LimitReasonEgressLimited 为出口限流：出口限速排队超限，所在出口正在限流、换号已达上限，或要冷启动的 Worker 被出口闸门暂停
	LimitReasonEgressLimited = "egress_limited"
	// LimitReasonModelOverloaded 为模型过载（503）：请求到过上游、因上游过载（协议错误码 14）结束，含过载快速失败与换号用尽仍过载
	LimitReasonModelOverloaded = "model_overloaded"
	// LimitReasonOverloadPause 为模型过载刹车中（503）：请求被本地拒绝，没有发往上游
	LimitReasonOverloadPause = "model_overload_pause"
)

// limitReasonFor 返回 429 与模型过载 503 的原因（判断顺序与 publicErrorFor 一致），不认识的错误为空（不写响应头）。
// 模型过载的包装（aistudio.ModelOverloadedError）最先认：它能 Unwrap 到上游的 RPCError，放在后面会被当成 upstream_quota
func limitReasonFor(err error) string {
	var overloaded *aistudio.ModelOverloadedError
	if errors.As(err, &overloaded) {
		if overloaded.Kind == aistudio.ModelOverloadKindPaused {
			return LimitReasonOverloadPause
		}
		return LimitReasonModelOverloaded
	}
	var quota *aistudio.PrimaryQuotaError
	if errors.As(err, &quota) {
		// Ultra 主用模型在出口限流时达到换号上限：Kind 仍是 QuotaFailUltraPrimary（文案不变），按 Reason 认出口限流
		if quota.Kind == aistudio.QuotaFailEgress || quota.Reason == aistudio.QuotaReasonEgress {
			return LimitReasonEgressLimited
		}
		return LimitReasonUpstreamQuota
	}
	var rpcError *aistudio.RPCError
	if errors.As(err, &rpcError) {
		return LimitReasonUpstreamQuota
	}
	if _, parked := verifyParkedPool(err); parked {
		return ""
	}
	var cooling *aistudio.AllCoolingError
	if errors.As(err, &cooling) || errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return LimitReasonLocalCooling
	}
	var busy *aistudio.CapacityBusyError
	if errors.As(err, &busy) {
		if busy.Reason == aistudio.EgressBusyReason || busy.Reason == aistudio.EgressColdStartReason {
			return LimitReasonEgressLimited
		}
		return LimitReasonLocalQueue
	}
	return ""
}

// setLimitReason 在 429 响应与模型过载的 503 响应上写原因响应头（见 LimitReasonHeader）：503 只写模型过载的两个取值，上游原样的 503
// （功能关闭时的过载、其他 5xx）与其他 503 照旧不写
func setLimitReason(w http.ResponseWriter, err error, status int) {
	reason := ""
	switch status {
	case http.StatusTooManyRequests:
		reason = limitReasonFor(err)
	case http.StatusServiceUnavailable:
		if reason = limitReasonFor(err); reason != LimitReasonModelOverloaded && reason != LimitReasonOverloadPause {
			reason = ""
		}
	}
	if reason != "" {
		w.Header().Set(LimitReasonHeader, reason)
	}
}

// writeOpenAIRequestError 以 OpenAI 官方格式返回请求错误
func writeOpenAIRequestError(w http.ResponseWriter, err error) {
	public, seconds := publicErrorWithRetry(err, accessLogModel(w))
	recordResponseError(w, err, public.Message)
	setRetryAfter(w, seconds)
	setLimitReason(w, err, public.Status)
	writeJSON(w, public.Status, openAIErrorBody(public))
}

// writeOpenAIInvalid 以 OpenAI 官方格式返回请求体解析、校验错误（400）
func writeOpenAIInvalid(w http.ResponseWriter, err error) {
	public := invalidPublicError(err)
	recordResponseError(w, err, public.Message)
	writeJSON(w, public.Status, openAIErrorBody(public))
}

// writeGeminiRequestError 以 Gemini API 官方格式返回请求错误
func writeGeminiRequestError(w http.ResponseWriter, err error) {
	public, seconds := publicErrorWithRetry(err, accessLogModel(w))
	recordResponseError(w, err, public.Message)
	setRetryAfter(w, seconds)
	setLimitReason(w, err, public.Status)
	writeJSON(w, public.Status, geminiErrorBody(public))
}

// writeGeminiInvalid 以 Gemini API 官方格式返回请求体解析、校验错误（400）
func writeGeminiInvalid(w http.ResponseWriter, err error) {
	public := invalidPublicError(err)
	recordResponseError(w, err, public.Message)
	writeJSON(w, public.Status, geminiErrorBody(public))
}

// writeAnthropicRequestError 以 Anthropic 官方格式返回请求错误
func writeAnthropicRequestError(w http.ResponseWriter, err error) {
	public, seconds := publicErrorWithRetry(err, accessLogModel(w))
	recordResponseError(w, err, public.Message)
	setRetryAfter(w, seconds)
	setLimitReason(w, err, public.Status)
	writeJSON(w, public.Status, anthropicErrorBody(public, accessLogRequestID(w)))
}

// writeAnthropicInvalid 以 Anthropic 官方格式返回请求体解析、校验错误（400）
func writeAnthropicInvalid(w http.ResponseWriter, err error) {
	public := invalidPublicError(err)
	recordResponseError(w, err, public.Message)
	writeJSON(w, public.Status, anthropicErrorBody(public, accessLogRequestID(w)))
}

// 流内错误事件没有响应头（写不了 Retry-After）：429、503 且错误给出了最早恢复时间时消息末尾同样带重试提示（见 publicErrorWithRetry）

// openAIStreamError 为流式响应中途出错时写出的 OpenAI 官方错误结构
func openAIStreamError(w http.ResponseWriter, err error) map[string]any {
	public, _ := publicErrorWithRetry(err, accessLogModel(w))
	return openAIErrorBody(public)
}

// geminiStreamError 为流式响应中途出错时写出的 Gemini 官方错误结构
func geminiStreamError(w http.ResponseWriter, err error) map[string]any {
	public, _ := publicErrorWithRetry(err, accessLogModel(w))
	return geminiErrorBody(public)
}

// interactionStreamError 为 Interactions 流式响应中途出错时 error 事件的内容：与 geminiStreamError 同样按官方措辞脱敏，
// code 为 Google RPC 状态名
func interactionStreamError(w http.ResponseWriter, err error) map[string]any {
	public, _ := publicErrorWithRetry(err, accessLogModel(w))
	return map[string]any{"error": map[string]any{"code": public.RPC, "message": public.Message}}
}

// anthropicStreamError 为流式响应中途出错时写出的 Anthropic error 事件。5xx 的错误类型一律写 overloaded_error（与上游
// Mag1cFall/AIStudio2API 529043e 相同）：Claude Code 把流内的 overloaded_error 当作可重试、自动重发这一轮，api_error 则让这一轮
// 直接失败。只改流内事件的类型，消息仍是同一条官方措辞；HTTP 状态、提交响应头之前与非流式的错误体不变
func anthropicStreamError(w http.ResponseWriter, err error) map[string]any {
	public, _ := publicErrorWithRetry(err, accessLogModel(w))
	body := anthropicErrorBody(public, "")
	if public.Status >= http.StatusInternalServerError {
		body["error"].(map[string]string)["type"] = "overloaded_error"
	}
	return body
}

// responsesErrorObject 为 Responses API response.failed 事件中的 error 对象
func responsesErrorObject(w http.ResponseWriter, err error) map[string]any {
	public, _ := publicErrorWithRetry(err, accessLogModel(w))
	code := "server_error"
	switch {
	case public.Kind == publicKindContextLength:
		// Codex 等客户端看到 context_length_exceeded 才会自动压缩上下文，invalid_prompt 只会让本轮失败
		code = "context_length_exceeded"
	case public.Status == http.StatusTooManyRequests:
		code = "rate_limit_exceeded"
	case public.Status < http.StatusInternalServerError:
		code = "invalid_prompt"
	}
	return map[string]any{"code": code, "message": public.Message}
}

// accessLogWriterOf 沿响应写入器的包装链找到访问日志写入器
func accessLogWriterOf(w http.ResponseWriter) *accessLogResponseWriter {
	for depth := 0; w != nil && depth < 8; depth++ {
		if writer, ok := w.(*accessLogResponseWriter); ok {
			return writer
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = unwrapper.Unwrap()
	}
	return nil
}

func accessLogModel(w http.ResponseWriter) string {
	writer := accessLogWriterOf(w)
	if writer == nil {
		return ""
	}
	writer.metadata.mu.Lock()
	defer writer.metadata.mu.Unlock()
	return writer.metadata.model
}

func accessLogRequestID(w http.ResponseWriter) string {
	writer := accessLogWriterOf(w)
	if writer == nil {
		return ""
	}
	writer.metadata.mu.Lock()
	defer writer.metadata.mu.Unlock()
	return writer.metadata.requestID
}

// recordResponseError 把内部详细原因写入管理日志：运行时已写入完整错误链时不覆盖；客户端只收到官方措辞
func recordResponseError(w http.ResponseWriter, err error, message string) {
	writer := accessLogWriterOf(w)
	if writer == nil {
		return
	}
	detail := strings.TrimSpace(message)
	if err != nil {
		detail = strings.TrimSpace(err.Error())
	}
	writer.metadata.setErrorIfEmpty(detail)
}

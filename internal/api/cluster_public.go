package api

import (
	"errors"
	"net/http"
)

// ClusterRetryableHeader 为惰性节点的公开 API 503 带的响应头：取值为原因（unclaimed 为等主控认领，inert 为永久惰性），
// 主控转发时据此判断能否换一台重试
const ClusterRetryableHeader = "X-Cluster-Retryable"

// errNodeInert 为惰性节点拒绝公开 API 请求时写进管理日志的内部原因；客户端只收到官方措辞
var errNodeInert = errors.New("集群节点：惰性节点，不提供服务")

// clusterNodeGate 在节点保持惰性时拒绝公开 API 请求：unavailable 返回非空（unclaimed 或 inert）时按请求协议的错误体回 503
// （与 unavailablePublicError 的官方措辞相同）并带 X-Cluster-Retryable。放在密钥校验之后：没有密钥的请求照常 401，请求日志照常写。
// unavailable 为 nil（集群模式关闭与主控）时直接返回 next，处理链不多一层
func clusterNodeGate(unavailable func() string, next http.Handler) http.Handler {
	if unavailable == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reason := unavailable()
		if reason == "" {
			next.ServeHTTP(w, r)
			return
		}
		public := unavailablePublicError()
		recordResponseError(w, errNodeInert, public.Message)
		w.Header().Set(ClusterRetryableHeader, reason)
		switch protocolForRequest(r) {
		case "gemini":
			writeJSON(w, public.Status, geminiErrorBody(public))
		case "anthropic":
			writeJSON(w, public.Status, anthropicErrorBody(public, accessLogRequestID(w)))
		default:
			writeJSON(w, public.Status, openAIErrorBody(public))
		}
	})
}

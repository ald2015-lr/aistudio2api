package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// clusterSentinelHandler 为标识用的处理器
type clusterSentinelHandler struct{}

func (*clusterSentinelHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

// TestClusterNodeGateNilIsIdentity 没有惰性节点判定（集群模式关闭与主控）时 clusterNodeGate 直接返回 next 本身，处理链不多一层
func TestClusterNodeGateNilIsIdentity(t *testing.T) {
	sentinel := &clusterSentinelHandler{}
	if got := clusterNodeGate(nil, sentinel); got != http.Handler(sentinel) {
		t.Fatalf("clusterNodeGate(nil, next) = %#v，应为 next 本身", got)
	}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if got := clusterNodeGate(nil, next); reflect.ValueOf(got).Pointer() != reflect.ValueOf(next).Pointer() {
		t.Fatal("clusterNodeGate(nil, next) 应返回同一个处理函数")
	}
}

// TestClusterNodeGate503 惰性节点的公开 API 一律回 503：按请求协议的官方错误结构、官方英文措辞（不含中文），带 X-Cluster-Retryable
// （取值为判定返回的原因：unclaimed 或 inert），不调用生成服务；没有密钥的请求照常 401、不带这个头；判定返回空时照常服务
func TestClusterNodeGate503(t *testing.T) {
	for _, reason := range []string{"unclaimed", "inert"} {
		t.Run(reason, func(t *testing.T) {
			current := reason
			service := &poolRecordingService{}
			handler := NewHandler(service, Config{APIKey: "sk-test", TraceDir: t.TempDir(), ClusterUnavailable: func() string { return current }})
			for _, test := range []struct {
				method, path, body string
				header             map[string]string
				protocol           string
			}{
				{method: http.MethodPost, path: "/v1/chat/completions", body: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, protocol: "openai"},
				{method: http.MethodPost, path: "/v1/responses", body: `{"model":"m","input":"hi"}`, protocol: "openai"},
				{method: http.MethodPost, path: "/v1/messages", body: `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, protocol: "anthropic"},
				{method: http.MethodGet, path: "/v1/models", header: map[string]string{"Anthropic-Version": "2023-06-01"}, protocol: "anthropic"},
				{method: http.MethodPost, path: "/v1beta/models/x:generateContent", body: `{"contents":[{"parts":[{"text":"hi"}]}]}`, protocol: "gemini"},
				{method: http.MethodPost, path: "/v1/interactions", body: `{"model":"m","input":"hi"}`, protocol: "gemini"},
				{method: http.MethodGet, path: "/ultra/v1/models", protocol: "openai"},
				{method: http.MethodGet, path: "/pro/v1/models", protocol: "openai"},
				{method: http.MethodPost, path: "/pro/v1beta/models/x:generateContent", body: `{"contents":[{"parts":[{"text":"hi"}]}]}`, protocol: "gemini"},
				{method: http.MethodPost, path: "/trace/v1/chat/completions", body: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, protocol: "openai"},
			} {
				request := authorizedRequest(test.method, test.path, test.body)
				for name, value := range test.header {
					request.Header.Set(name, value)
				}
				recorder := serve(handler, request)
				if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get(ClusterRetryableHeader) != reason {
					t.Fatalf("%s %s：%d %s=%q %s", test.method, test.path, recorder.Code, ClusterRetryableHeader,
						recorder.Header().Get(ClusterRetryableHeader), recorder.Body.String())
				}
				if containsCJK(recorder.Body.String()) {
					t.Fatalf("%s %s：正文不能含中文：%s", test.method, test.path, recorder.Body.String())
				}
				var body map[string]any
				if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
					t.Fatalf("%s %s：正文不是 JSON：%s", test.method, test.path, recorder.Body.String())
				}
				inner, _ := body["error"].(map[string]any)
				if inner == nil || inner["message"] != officialUnavailableMessage {
					t.Fatalf("%s %s：错误结构不对：%s", test.method, test.path, recorder.Body.String())
				}
				switch test.protocol {
				case "openai":
					if inner["type"] != "server_error" || body["type"] != nil {
						t.Fatalf("%s %s：应为 OpenAI 错误结构：%s", test.method, test.path, recorder.Body.String())
					}
				case "anthropic":
					if body["type"] != "error" || inner["type"] == nil {
						t.Fatalf("%s %s：应为 Anthropic 错误结构：%s", test.method, test.path, recorder.Body.String())
					}
				case "gemini":
					if inner["code"] != float64(http.StatusServiceUnavailable) || inner["status"] != "UNAVAILABLE" {
						t.Fatalf("%s %s：应为 Gemini 错误结构：%s", test.method, test.path, recorder.Body.String())
					}
				}
			}
			service.mu.Lock()
			calls := len(service.scopes)
			service.mu.Unlock()
			if calls != 0 {
				t.Fatalf("惰性节点不应调用生成服务，实际 %d 次", calls)
			}

			unauthorized := serve(handler, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
			if unauthorized.Code != http.StatusUnauthorized || unauthorized.Header().Get(ClusterRetryableHeader) != "" {
				t.Fatalf("没有密钥：%d %s=%q", unauthorized.Code, ClusterRetryableHeader, unauthorized.Header().Get(ClusterRetryableHeader))
			}

			current = ""
			served := serve(handler, authorizedRequest(http.MethodGet, "/v1/models", ""))
			if served.Code != http.StatusOK || served.Header().Get(ClusterRetryableHeader) != "" {
				t.Fatalf("判定为空时应照常服务：%d %s", served.Code, served.Body.String())
			}
		})
	}
}

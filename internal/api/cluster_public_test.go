package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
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
				{method: http.MethodPost, path: "/v1/images/generations", body: `{"model":"m","prompt":"hi"}`, protocol: "openai"},
				{method: http.MethodPost, path: "/v1/images/edits", body: `{"model":"m","prompt":"hi","images":["https://example.com/a.png"]}`, protocol: "openai"},
				{method: http.MethodPost, path: "/v1/images/edits", header: map[string]string{"Content-Type": "multipart/form-data; boundary=b"},
					body: "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm\r\n--b--\r\n", protocol: "openai"},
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

// TestMissingStateByReference 单机上引用的内容已经不在时，两类引用的结果不同（docs/cluster.md §8.6 的归属规则照它定）：previous_response_id 与
// previous_interaction_id 返回 400、不调用生成服务；input 里只写 id 的图片照常 200，只跳过查不到的那几张、写一行说明，查得到的照样在。两者都写时按续接返回 400
func TestMissingStateByReference(t *testing.T) {
	service, handler := responsesImagesService(t)
	saved := responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, "")).ID
	picture := "assistant[inline:image/jpeg:" + mediaHash(service.events[0].Media.Data) + "+sig:sig-image]"
	const edit = `{"role":"user","content":"改"}`
	byID := func(response string) string { return `{"type":"image_generation_call","id":"ig_` + response + `_0"}` }
	reference := func(response string) string { return `{"type":"item_reference","id":"ig_` + response + `_0"}` }
	responses := func(fields string, items ...string) string {
		return `{"model":"` + imageOptionsNB3 + `","store":false` + fields + `,"input":[` + strings.Join(items, ",") + `]}`
	}
	missing := func(count string) []string { return []string{responsesImageMissingNote + "：" + count + " 张"} }
	for _, test := range []struct {
		name, path, body string
		refused          string // 400 的文案，空串为照常 200
		contents         string
		notes            []string
	}{
		{name: "previous_response_id", path: "/v1/responses", body: responses(`,"previous_response_id":"resp_gone"`, edit), refused: `previous response \"resp_gone\" was not found`},
		{name: "previous_interaction_id", path: "/v1/interactions", body: `{"model":"` + imageOptionsNB3 + `","previous_interaction_id":"int_gone","input":"改"}`,
			refused: "previous_interaction_id was not found"},
		{name: "image_generation_call", path: "/v1/responses", body: responses("", byID("resp_gone"), edit), contents: "user[text:改]", notes: missing("1")},
		{name: "item_reference", path: "/v1/responses", body: responses("", reference("resp_gone"), edit), contents: "user[text:改]", notes: missing("1")},
		{name: "只有一部分查得到", path: "/v1/responses", body: responses("", reference("resp_gone"), byID("resp_lost"), reference(saved), edit),
			contents: picture + " user[text:改]", notes: missing("2")},
		{name: "续接与图片都查不到", path: "/v1/responses", body: responses(`,"previous_response_id":"resp_gone"`, reference("resp_gone"), edit),
			refused: `previous response \"resp_gone\" was not found`},
	} {
		status, response, request := responsesImageSend(t, handler, service, test.path, test.body)
		if test.refused != "" {
			if status != http.StatusBadRequest || !strings.Contains(response, test.refused) || request != nil {
				t.Errorf("%s：应返回 400、不调用生成服务：%d %s", test.name, status, response)
			}
			continue
		}
		if status != http.StatusOK || request == nil {
			t.Errorf("%s：应照常服务：%d %s", test.name, status, response)
			continue
		}
		if got := describeContents(request.Contents); got != test.contents || !slices.Equal(request.Notes, test.notes) {
			t.Errorf("%s：\n%s %q\n期望\n%s %q", test.name, got, request.Notes, test.contents, test.notes)
		}
	}
}

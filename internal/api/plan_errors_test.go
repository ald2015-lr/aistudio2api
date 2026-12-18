package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 第 1b 步：模型在这个入口只剩试用档号（订阅不含此模型，见 aistudio/plan_limits.go）时的对外口径：三种协议都按 404 NOT_FOUND（OpenAI code
// model_not_found）与设计第五节第 3 小节那句英文说明返回，不带 Retry-After、不说稍后重试、不带核对摘要；新增文案不含中转的自动禁用关键词。
// 带图 Omni 遇到这句时按上游 403 的现有口径（503 通用说明），不按图片被拒的 400

// planNeonMessage 为 neon 只剩试用档号时的对外说明
const planNeonMessage = "models/gemini-4-neon is not available to the accounts in this pool: no account in this pool is on a Google AI plan " +
	"that includes this model. Call ListModels to see the list of available models."

// TestPlanLimitedProtocolShapes 只剩试用档（只有它，或它与权益不符）的没有候选：三种协议 404 与新说明；默认地址借用补充池时由 MarkPlanLimited
// 改成同一说明；改用入口的提示照常附在后面（不扩 otherPoolHint：只在 aistudio.ModelInOtherPoolError 已构造时）
func TestPlanLimitedProtocolShapes(t *testing.T) {
	now := time.Now()
	planOnly := aistudio.NewNoServingAccountError(aistudio.NoCandidateReport{Model: "gemini-4-neon", Listed: 3, Tier: 1, PlanLimited: 2}, now)
	marked := aistudio.NewNoServingAccountError(aistudio.NoCandidateReport{Model: "gemini-4-neon", Listed: 1, Tier: 1}, now)
	marked.MarkPlanLimited("补充池=只因试用档接不了")
	for name, err := range map[string]*aistudio.NoServingAccountError{"只剩试用档": planOnly, "补充池只剩试用档": marked} {
		if !err.PlanLimited {
			t.Fatalf("%s：应标为只因试用档", name)
		}
		for protocol, write := range map[string]func(http.ResponseWriter, error){
			"openai": writeOpenAIRequestError, "gemini": writeGeminiRequestError, "anthropic": writeAnthropicRequestError,
		} {
			recorder := httptest.NewRecorder()
			write(recorder, err)
			body := recorder.Body.String()
			if recorder.Code != http.StatusNotFound || !strings.Contains(body, planNeonMessage) || recorder.Header().Get("Retry-After") != "" ||
				strings.Contains(body, "try again") || strings.Contains(body, "目录列出") || strings.Contains(body, "补充池") {
				t.Fatalf("%s %s 响应 = %d %s", name, protocol, recorder.Code, body)
			}
			if protocol == "openai" && !strings.Contains(body, `"code":"model_not_found"`) {
				t.Fatalf("%s OpenAI code 应为 model_not_found：%s", name, body)
			}
			if protocol == "gemini" && !strings.Contains(body, `"status":"NOT_FOUND"`) {
				t.Fatalf("%s Gemini status 应为 NOT_FOUND：%s", name, body)
			}
		}
		if public := publicErrorFor(err, "gemini-4-neon"); public.Status != http.StatusNotFound || public.RPC != "NOT_FOUND" ||
			public.Kind != publicKindModelNotFound || public.Message != planNeonMessage {
			t.Fatalf("%s：publicErrorFor = %+v", name, public)
		}
		if openAIErrorCode(err) != "model_not_found" || statusFromError(err) != http.StatusNotFound || !errors.Is(err, aistudio.ErrNoEligibleAccount) {
			t.Fatalf("%s：OpenAI 错误码 %q、状态 %d", name, openAIErrorCode(err), statusFromError(err))
		}
	}
	hinted := &aistudio.ModelInOtherPoolError{Err: planOnly, Model: "gemini-4-neon", Pools: []aistudio.PoolScope{aistudio.PoolScopeUltra}}
	if public := publicErrorFor(hinted, "gemini-4-neon"); public.Status != http.StatusNotFound ||
		public.Message != planNeonMessage+" This model is available through the /ultra endpoints." {
		t.Fatalf("改用入口的提示照常附在后面：%+v", public)
	}
}

// TestPlanLimitedMessageNoRelayKeywords 新增的英文说明不含中转据以自动禁用渠道的关键词（overloadRelayKeywords，另加 api_key、not allowed）
func TestPlanLimitedMessageNoRelayKeywords(t *testing.T) {
	err := aistudio.NewNoServingAccountError(aistudio.NoCandidateReport{Model: "gemini-4-neon", Listed: 2, PlanLimited: 2}, time.Now())
	public := publicErrorFor(err, "gemini-4-neon")
	for _, text := range []string{public.Message, err.Reason} {
		lower := strings.ToLower(text)
		for _, keyword := range append(append([]string(nil), overloadRelayKeywords...), "api_key", "not allowed") {
			if strings.Contains(lower, keyword) {
				t.Fatalf("对外文字 %q 含中转禁用关键词 %q", text, keyword)
			}
		}
	}
}

// TestPlanOmniImageDeniedUpstreamShape 带图 Omni 遇到这句、按上游 403 结束（不包成图片被拒）：三种协议都是 503 与通用说明，不带上游原文
func TestPlanOmniImageDeniedUpstreamShape(t *testing.T) {
	err := &aistudio.RPCError{Method: "CreateInteractionStream", StatusCode: http.StatusForbidden, Code: 7,
		Message: "Your Google AI subscription does not include access to this model."}
	for protocol, write := range map[string]func(http.ResponseWriter, error){
		"openai": writeOpenAIRequestError, "gemini": writeGeminiRequestError, "anthropic": writeAnthropicRequestError,
	} {
		recorder := httptest.NewRecorder()
		write(recorder, err)
		body := recorder.Body.String()
		if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(body, officialUnavailableMessage) ||
			strings.Contains(strings.ToLower(body), "subscription") {
			t.Fatalf("%s 响应 = %d %s", protocol, recorder.Code, body)
		}
	}
}

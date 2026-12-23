package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 第 1b 步（见 plan_limits.go）：模型在这个入口只剩试用档号能接普通生成时不列出、请求立刻按 404 结束（不发给 Google、不排队、不说稍后重试）；
// 同一请求学到之后没有可派的号同样 404；还有付费号只是冷却时照旧 429 与真实恢复时间、都在忙时照旧排队；MODEL_FALLBACKS 对只剩试用档的源模型
// 改用、跳过只剩试用档的目标；默认地址借用补充池、Build 独有模型与指定账户的请求；带图 Omni 遇到这句按上游 403 的口径（503）；
// TRIAL_PLAN_MODE=off 时与改动前相同

const (
	planEntryNeon  = "gemini-4-neon"
	planEntryFlash = "gemini-flash-latest"
	// planEntryMessage 为 neon 只剩试用档号时的对外说明（设计第五节第 3 小节）
	planEntryMessage = "models/gemini-4-neon is not available to the accounts in this pool: no account in this pool is on a Google AI plan " +
		"that includes this model. Call ListModels to see the list of available models."
)

// planEntryNoGoogleWords 为对外文字里不能出现的中转自动禁用关键词（规则里点名的几个；完整的 overloadRelayKeywords 在 api 包的测试里核对）
var planEntryNoGoogleWords = []string{"quota", "balance", "credit", "billing", "permission", "denied", "insufficient", "forbidden", "api_key",
	"subscription", "restricted", "disabled", "authorized"}

// planEntryCatalog 为测试目录：neon 只对 Pro、Ultra 订阅开放（Free 按权益不符），flash 不限
func planEntryCatalog() []aistudio.Model {
	chat := func(id string, modes ...int64) aistudio.Model {
		return aistudio.Model{ID: id, Name: id, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}, AccessModes: modes}
	}
	return []aistudio.Model{chat(planEntryNeon, 3, 4), chat(planEntryFlash)}
}

// planEntryService 返回运行中的生成服务（PRO_POOL=true）：trials、paid 为 Pro 账户，free 为 Free 账户；known 时 trials 在 neon 的 Playground 上
// 已有长记录（已认出的试用档号）
func planEntryService(
	t *testing.T, upstream aistudio.Service, trials, paid, free []string, known bool,
) (*trackedService, *aistudio.AccountPool) {
	t.Helper()
	all := slices.Concat(trials, paid, free)
	service, pool := runningGenerateService(t, upstream, context.Background(), time.Minute, all...)
	for _, accountID := range all {
		tier := aistudio.BenefitTierPro
		if slices.Contains(free, accountID) {
			tier = aistudio.BenefitTierFree
		}
		if err := pool.SetCatalog(accountID, tier, planEntryCatalog()); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(planEntryCatalog())
	pool.SetPoolRules(false, true)
	if known {
		now := time.Now()
		for _, accountID := range trials {
			learned, err := pool.LearnPlanLimit(accountID, planEntryNeon, aistudio.ChannelPlayground, pool.ModelAccessGeneration(accountID), now, now)
			if err != nil || !learned.Written {
				t.Fatalf("写记录 %s：%+v %v", accountID, learned, err)
			}
		}
	}
	return service, pool
}

// planEntryHandler 返回开着 /pro 的公开 API 处理链
func planEntryHandler(service *trackedService) (http.Handler, *accessLogCapture) {
	admin := &accessLogCapture{}
	return api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin, ProPool: func() bool { return true }}), admin
}

// planEntryGet 经处理链发出 GET
func planEntryGet(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("X-Goog-Api-Key", "sk-test")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// planEntryGenerate 以号池 scope 经 Generate 发起一次请求并读完事件流，返回正文与错误
func planEntryGenerate(t *testing.T, service *trackedService, scope aistudio.PoolScope, id string, model string, accountID string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(aistudio.ContextWithPoolScope(service.lifecycle, scope), 20*time.Second)
	defer cancel()
	events, err := service.Generate(ctx, aistudio.GenerateRequest{
		ID: id, Model: model, AccountID: accountID,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	})
	if err != nil {
		return "", err
	}
	text := ""
	for event := range events {
		switch event.Kind {
		case aistudio.EventText:
			text += event.Text
		case aistudio.EventError:
			err = event.Err
		}
	}
	return text, err
}

// assertPlanEntry404 断言错误是只剩试用档的不在列 404（对外说明为 planEntryMessage）
func assertPlanEntry404(t *testing.T, err error, stage string) {
	t.Helper()
	var noServing *aistudio.NoServingAccountError
	if !errors.As(err, &noServing) || noServing.Listed || !noServing.PlanLimited || noServing.HTTPStatus() != http.StatusNotFound ||
		noServing.PublicMessage() != planEntryMessage || errors.Is(err, aistudio.ErrModelNotFound) {
		t.Fatalf("%s：err = %v，期望只剩试用档的 404", stage, err)
	}
}

// assertPlanEntryBody 断言公开 API 的响应是只剩试用档的 404：状态、说明、不带 Retry-After，不含中转的自动禁用关键词
func assertPlanEntryBody(t *testing.T, recorder *httptest.ResponseRecorder, stage string) {
	t.Helper()
	body := recorder.Body.String()
	if recorder.Code != http.StatusNotFound || !strings.Contains(body, planEntryMessage) || recorder.Header().Get("Retry-After") != "" ||
		strings.Contains(body, "try again") {
		t.Fatalf("%s：%d Retry-After=%q %s", stage, recorder.Code, recorder.Header().Get("Retry-After"), body)
	}
	lower := strings.ToLower(body)
	for _, word := range planEntryNoGoogleWords {
		if strings.Contains(lower, word) {
			t.Fatalf("%s：对外文字含 %q：%s", stage, word, body)
		}
	}
}

// TestPlanEntryOnlyTrialImmediate404 /pro 上 neon 只剩（已认出的）试用档号：/pro/v1/models 与 /pro/v1beta/models 不列 neon、照列 flash；
// OpenAI（流式与非流式）与 Gemini 请求立刻 404 与写明试用档的英文说明（model_not_found / NOT_FOUND，不带 Retry-After），不发给 Google；
// 请求进度写一行带“试用档不派”的核对摘要；CountTokens 不受影响。TRIAL_PLAN_MODE=off 时照常列出、照常发给上游（与改动前相同）
func TestPlanEntryOnlyTrialImmediate404(t *testing.T) {
	trials := []string{"a-entry-trial@example.com", "b-entry-trial@example.com"}
	upstream := &fallbackUpstream{}
	service, pool := planEntryService(t, upstream, trials, nil, []string{"c-entry-free@example.com"}, true)
	handler, admin := planEntryHandler(service)
	for _, path := range []string{"/pro/v1/models", "/pro/v1beta/models"} {
		body := planEntryGet(t, handler, path).Body.String()
		if strings.Contains(body, planEntryNeon) || !strings.Contains(body, planEntryFlash) {
			t.Fatalf("%s 不应列出 neon、应列出 flash：%.400s", path, body)
		}
	}
	for _, request := range []struct{ path, body string }{
		{"/pro/v1/chat/completions", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`},
		{"/pro/v1/chat/completions", `{"model":"gemini-4-neon","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"/pro/v1beta/models/gemini-4-neon:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{"/pro/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	} {
		recorder, _ := postFallbackTo(t, handler, admin, request.path, request.body)
		assertPlanEntryBody(t, recorder, request.path)
		if strings.HasPrefix(request.path, "/pro/v1/") && !strings.Contains(recorder.Body.String(), `"code":"model_not_found"`) {
			t.Fatalf("OpenAI code 应为 model_not_found：%s", recorder.Body.String())
		}
		if strings.HasPrefix(request.path, "/pro/v1beta/") && !strings.Contains(recorder.Body.String(), `"status":"NOT_FOUND"`) {
			t.Fatalf("Gemini status 应为 NOT_FOUND：%s", recorder.Body.String())
		}
	}
	if calls := upstream.models(); len(calls) != 0 {
		t.Fatalf("只剩试用档号时不应发给 Google：%v", calls)
	}
	if count := progressCountAll(service, "选号没有候选：模型不在这个号池的模型列表里，按 404 返回", "试用档不派=2"); count != 4 {
		t.Fatalf("每个请求都应写一行核对摘要：%d", count)
	}
	// CountTokens 的选号不看试用档记录，照常取到试用档号（只有普通生成受闸门约束）
	countCtx, countCancel := context.WithTimeout(aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopePro), 5*time.Second)
	defer countCancel()
	lease, err := pool.AcquireFor(countCtx, aistudio.AccountSelection{ModelID: planEntryNeon, Method: "countTokens", Pool: aistudio.PoolScopePro})
	if err != nil || !slices.Contains(trials, lease.Account().ID) {
		t.Fatalf("CountTokens 不应受试用档影响：%v", err)
	}
	_ = lease.Release()
	assertNoAccountCooldown(t, pool)

	// off：与改动前相同，照常列出、照常发给上游
	pool.SetPlanLimitMode(true)
	if body := planEntryGet(t, handler, "/pro/v1/models").Body.String(); !strings.Contains(body, planEntryNeon) {
		t.Fatalf("off 时应照常列出 neon：%.400s", body)
	}
	if text, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-entry-off", planEntryNeon, ""); err != nil ||
		text != "reply from "+planEntryNeon {
		t.Fatalf("off 时应照常发给上游：%q %v", text, err)
	}
	if calls := upstream.models(); !slices.Equal(calls, []string{planEntryNeon}) {
		t.Fatalf("off 时上游 = %v", calls)
	}
}

// TestPlanEntryPrefixedNames 带 long-、full- 前缀或 -online 后缀的写法与不带时口径相同：模型只因试用档不在列时别名目录（AliasModels）照样有它，
// 名称解析到 neon，没有改用规则时按只剩试用档的 404 返回（不是通用的模型不存在），有规则时改用 flash；都不把 neon 发给 Google。
// 模型列表照样不列 neon；TRIAL_PLAN_MODE=off 或没有记录时别名目录与模型列表相同
func TestPlanEntryPrefixedNames(t *testing.T) {
	trials := []string{"a-prefix-trial@example.com", "b-prefix-trial@example.com"}
	upstream := &fallbackUpstream{}
	service, pool := planEntryService(t, upstream, trials, nil, nil, true)
	// long- 按抗截断处理（自动续写开着），与线上默认相同
	service.setLongOutput(true, 356)
	proCtx := aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopePro)
	models, _ := service.Models(proCtx)
	aliased, err := service.AliasModels(proCtx)
	if err != nil || slices.ContainsFunc(models, func(model aistudio.Model) bool { return model.ID == planEntryNeon }) ||
		!slices.ContainsFunc(aliased, func(model aistudio.Model) bool {
			return model.ID == planEntryNeon && slices.Equal(model.Channels, []string{string(aistudio.ChannelPlayground)})
		}) {
		t.Fatalf("别名目录应补上 neon、模型列表不列：%v / %v %v", modelEntries(models), modelEntries(aliased), err)
	}
	names := []string{"long-gemini-4-neon", "full-gemini-4-neon", "gemini-4-neon-online"}
	handler, admin := planEntryHandler(service)
	for _, name := range names {
		recorder, _ := postFallbackTo(t, handler, admin, "/pro/v1/chat/completions", `{"model":"`+name+`","messages":[{"role":"user","content":"hi"}]}`)
		assertPlanEntryBody(t, recorder, name)
	}
	service.setModelFallbacks(planEntryNeon+"="+planEntryFlash, config.ModelFallbackScopeAll)
	handler, admin = planEntryHandler(service)
	for _, name := range names {
		recorder, _ := postFallbackTo(t, handler, admin, "/pro/v1/chat/completions", `{"model":"`+name+`","messages":[{"role":"user","content":"hi"}]}`)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "reply from "+planEntryFlash) {
			t.Fatalf("%s 应改用 flash：%d %s", name, recorder.Code, recorder.Body.String())
		}
	}
	if calls := upstream.models(); !slices.Equal(calls, []string{planEntryFlash, planEntryFlash, planEntryFlash}) {
		t.Fatalf("上游 = %v，不应发 neon", calls)
	}

	// off：别名目录与模型列表相同（neon 照常列出）
	pool.SetPlanLimitMode(true)
	models, _ = service.Models(proCtx)
	if aliased, err = service.AliasModels(proCtx); err != nil || !reflect.DeepEqual(aliased, models) {
		t.Fatalf("off 时别名目录应与模型列表相同：%v / %v %v", modelEntries(models), modelEntries(aliased), err)
	}
	// 清掉一个号的记录、neon 在列：同样相同
	pool.SetPlanLimitMode(false)
	if _, err := pool.ClearPlanLimits(trials[0], nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	models, _ = service.Models(proCtx)
	if aliased, err = service.AliasModels(proCtx); err != nil || !reflect.DeepEqual(aliased, models) {
		t.Fatalf("有号没有记录时别名目录应与模型列表相同：%v / %v %v", modelEntries(models), modelEntries(aliased), err)
	}
}

// TestPlanEntryAnthropicWarmup Anthropic max_tokens=0 的预热（不调用上游）：/pro 上 neon 只剩已认出的试用档号时与正式请求同一结局，立刻按试用档的
// 404 返回（流式、带 long- 前缀同样），不按预热返回 200；源模型有 MODEL_FALLBACKS 规则（正式请求会改用）与 TRIAL_PLAN_MODE=off（neon 在列）时
// 照旧按预热返回。都不发给 Google
func TestPlanEntryAnthropicWarmup(t *testing.T) {
	trials := []string{"a-warm-trial@example.com", "b-warm-trial@example.com"}
	upstream := &fallbackUpstream{}
	service, pool := planEntryService(t, upstream, trials, nil, nil, true)
	post := func(model string, tokens string, stream bool) *httptest.ResponseRecorder {
		t.Helper()
		handler, admin := planEntryHandler(service)
		recorder, _ := postFallbackTo(t, handler, admin, "/pro/v1/messages",
			fmt.Sprintf(`{"model":%q,"max_tokens":%s,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, model, tokens, stream))
		return recorder
	}
	// errorPart 取响应的 error 对象（request_id 每次不同，不比）
	errorPart := func(recorder *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var body struct {
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("响应不是 JSON：%v %s", err, recorder.Body.String())
		}
		return body.Error
	}
	formal := post(planEntryNeon, "16", false)
	if want := map[string]any{"type": "not_found_error", "message": planEntryMessage}; formal.Code != http.StatusNotFound ||
		!reflect.DeepEqual(errorPart(formal), want) {
		t.Fatalf("正式请求：%d %s", formal.Code, formal.Body.String())
	}
	for _, model := range []string{planEntryNeon, "long-" + planEntryNeon} {
		for _, stream := range []bool{false, true} {
			warmup := post(model, "0", stream)
			if warmup.Code != http.StatusNotFound || !reflect.DeepEqual(errorPart(warmup), errorPart(formal)) || warmup.Header().Get("Retry-After") != "" {
				t.Fatalf("%s stream=%t 预热应与正式请求同一个 404：%d %s", model, stream, warmup.Code, warmup.Body.String())
			}
		}
	}
	// 线上的公开 API 经 runtimeManager 转发（见 app.go 的 api.NewHandler(manager, …)）：同样按试用档的 404 返回
	manager := &runtimeManager{current: &runtimeGeneration{service: service}}
	admin := &accessLogCapture{}
	recorder, _ := postFallbackTo(t, api.NewHandler(manager, api.Config{APIKey: "sk-test", Admin: admin, ProPool: func() bool { return true }}), admin,
		"/pro/v1/messages", `{"model":"gemini-4-neon","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusNotFound || !reflect.DeepEqual(errorPart(recorder), errorPart(formal)) {
		t.Fatalf("经 runtimeManager 的预热应同样 404：%d %s", recorder.Code, recorder.Body.String())
	}
	warmed := func(stage string) {
		t.Helper()
		if warmup := post(planEntryNeon, "0", false); warmup.Code != http.StatusOK || !strings.Contains(warmup.Body.String(), `"stop_reason":"max_tokens"`) {
			t.Fatalf("%s：预热应照旧按预热返回：%d %s", stage, warmup.Code, warmup.Body.String())
		}
	}
	service.setModelFallbacks(planEntryNeon+"="+planEntryFlash, config.ModelFallbackScopeAll)
	warmed("有改用规则")
	service.setModelFallbacks("", config.ModelFallbackScopeAll)
	pool.SetPlanLimitMode(true)
	warmed("off")
	if calls := upstream.models(); len(calls) != 0 {
		t.Fatalf("不应发给 Google：%v", calls)
	}
}

// TestWithPlanLimitedModels 补进别名目录：按目录顺序插入，已在列表里的模型原样保留（不并入另一个号池不看记录时的通道），没有要补的时原样返回
func TestWithPlanLimitedModels(t *testing.T) {
	model := func(id string, channels ...string) aistudio.Model { return aistudio.Model{ID: id, Channels: channels} }
	catalog := []aistudio.Model{model("a"), model("b"), model("c")}
	listed := []aistudio.Model{model("a", "playground"), model("c", "playground")}
	got := withPlanLimitedModels(catalog, listed, []aistudio.Model{model("b", "build"), model("c", "build")})
	want := []aistudio.Model{model("a", "playground"), model("b", "build"), model("c", "playground")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("withPlanLimitedModels = %+v，期望 %+v", got, want)
	}
	if got := withPlanLimitedModels(catalog, listed, []aistudio.Model{model("c", "build")}); !reflect.DeepEqual(got, listed) {
		t.Fatalf("没有要补的时应原样返回：%+v", got)
	}
}

// planDeniedFor 让上游对这些账户的 model 请求返回“订阅不含此模型”的 403
func planDeniedFor(upstream *fallbackUpstream, model string, accounts ...string) {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if upstream.fail == nil {
		upstream.fail = make(map[string]func(string) error)
	}
	upstream.fail[model] = func(accountID string) error {
		if slices.Contains(accounts, accountID) {
			return planDeniedError()
		}
		return nil
	}
}

// TestPlanEntryLearnedEnds404 还没认出的试用档号：同一请求在这句 403 上学到之后入口里已没有可派的号，直接按只剩试用档的 404 结束，
// 不把最后一次 403 当结果（原先对外 503）；之后的请求一次都不发。两种结束方式都覆盖：号池里还有别的号（目录里没有 neon）时学完后的选号
// 没有候选，号池里只有这两个号时换号次数用完。还有一个号只是被排除（这次请求里已失败）时模型仍在列，照旧按那次 403 结束（同样两种结束方式）
func TestPlanEntryLearnedEnds404(t *testing.T) {
	trials := []string{"a-learn-trial@example.com", "b-learn-trial@example.com"}
	for _, other := range []bool{true, false} {
		t.Run(fmt.Sprintf("另有号=%t", other), func(t *testing.T) {
			upstream := &fallbackUpstream{}
			planDeniedFor(upstream, planEntryNeon, trials...)
			var paid []string
			if other {
				paid = []string{"c-learn-flash@example.com"}
			}
			service, pool := planEntryService(t, upstream, trials, paid, nil, false)
			for _, accountID := range paid {
				// 目录里没有 neon 的 Pro 号：占一次换号次数，学完之后的选号没有候选
				if err := pool.SetCatalog(accountID, aistudio.BenefitTierPro, planEntryCatalog()[1:]); err != nil {
					t.Fatal(err)
				}
			}
			_, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-learn-1", planEntryNeon, "")
			assertPlanEntry404(t, err, "学到之后")
			if calls := upstream.models(); len(calls) != 2 {
				t.Fatalf("两个试用档号各试一次：%v", calls)
			}
			for _, accountID := range trials {
				if _, ok := pool.PlanLimitsOf(accountID)[planEntryNeon]; !ok {
					t.Fatalf("%s 应记住", accountID)
				}
			}
			if progressCountAll(service, "选号没有候选：模型不在这个号池的模型列表里，按 404 返回", "试用档不派=2") != 1 {
				t.Fatalf("应写一行核对摘要：%v", serviceLogMessages(service.requests))
			}
			_, err = planEntryGenerate(t, service, aistudio.PoolScopePro, "req-learn-2", planEntryNeon, "")
			assertPlanEntry404(t, err, "下一个请求")
			if calls := upstream.models(); len(calls) != 2 {
				t.Fatalf("之后的请求不应再发：%v", calls)
			}
		})
	}

	// 付费号这次请求里先以别的原因失败（被排除），试用档号再学到：模型仍在列，照旧按那次 403 结束
	// 付费号先以 500 失败（被排除），试用档号再学到；另有一个目录里没有 neon 的号，学完之后还会再选一次号（没有候选，但模型仍在列）
	paid, trial, flash := "a-learn-paid@example.com", "b-learn-trial2@example.com", "c-learn-flash2@example.com"
	upstream := &fallbackUpstream{}
	upstream.fail = map[string]func(string) error{planEntryNeon: func(accountID string) error {
		if accountID == trial {
			return planDeniedError()
		}
		return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "Internal error encountered."}
	}}
	service, pool := planEntryService(t, upstream, []string{trial}, []string{paid, flash}, nil, false)
	if err := pool.SetCatalog(flash, aistudio.BenefitTierPro, planEntryCatalog()[1:]); err != nil {
		t.Fatal(err)
	}
	_, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-learn-3", planEntryNeon, "")
	assertPlanEntryKeeps403(t, err, upstream, trial, "选号没有候选")

	// 号池里只有付费号与试用档号：付费号先以 500 失败，试用档号再学到，换号次数随之用完（走换号次数用完处的核对，不经学完之后的选号）：
	// 模型仍在列，同样照旧按那次 403 结束，不包装成没有候选
	upstream = &fallbackUpstream{}
	upstream.fail = map[string]func(string) error{planEntryNeon: func(accountID string) error {
		if accountID == trial {
			return planDeniedError()
		}
		return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "Internal error encountered."}
	}}
	service, _ = planEntryService(t, upstream, []string{trial}, []string{paid}, nil, false)
	_, err = planEntryGenerate(t, service, aistudio.PoolScopePro, "req-learn-4", planEntryNeon, "")
	assertPlanEntryKeeps403(t, err, upstream, trial, "换号次数用完")
}

// assertPlanEntryKeeps403 断言请求照旧按试用档号那次 403 结束（对外 503 通用说明）：不是没有候选的 NoServingAccountError，上游两次都是 neon，
// 第二次是试用档号
func assertPlanEntryKeeps403(t *testing.T, err error, upstream *fallbackUpstream, trial string, stage string) {
	t.Helper()
	var noServing *aistudio.NoServingAccountError
	var rpc *aistudio.RPCError
	if errors.As(err, &noServing) || !errors.As(err, &rpc) || rpc.StatusCode != http.StatusForbidden ||
		!slices.Equal(upstream.models(), []string{planEntryNeon, planEntryNeon}) || upstream.calls[1].account != trial {
		t.Fatalf("%s：模型仍在列时应照旧按那次 403 结束：%v（上游 %+v）", stage, err, upstream.calls)
	}
}

// assertPlanEntryQuota429 断言请求按额度不足结束（429，原因“没有其他可换的账号”，带建议重试时间），不是试用档号那次 403，也不是没有候选的 404
func assertPlanEntryQuota429(t *testing.T, err error, stage string) {
	t.Helper()
	var primary *aistudio.PrimaryQuotaError
	var noServing *aistudio.NoServingAccountError
	if !errors.As(err, &primary) || primary.HTTPStatus() != http.StatusTooManyRequests || primary.Reason != primaryQuotaReasonNoOther ||
		primary.QuotaHits != 1 || primary.Accounts != 2 || !primary.Until.After(time.Now()) || errors.As(err, &noServing) || planLimitedDenied(err.Error()) {
		t.Fatalf("%s：err = %v，期望付费号额度失败的 429（不按试用档号那次 403 结束）", stage, err)
	}
}

// TestPlanEntryPaidQuotaThenTrial /pro 上付费号 P 在同一请求里先按模型的每日额度 429（冷却），还没认出的试用档号 T 再学到：模型仍在列（P 在），
// 结局与号池里有没有另一个接不了 neon 的号无关，都按额度不足 429 结束（换号次数用完处与学完之后选号没有候选处同口径），不被 T 的 403 盖成 503；
// 公开 API 返回 429 与 Retry-After。TRIAL_PLAN_MODE=off 时这句 403 照旧按阶梯冷却处理，最后一次是它时照旧按它结束（与改动前相同）
func TestPlanEntryPaidQuotaThenTrial(t *testing.T) {
	for _, other := range []bool{false, true} {
		for _, off := range []bool{false, true} {
			t.Run(fmt.Sprintf("另有号=%t_off=%t", other, off), func(t *testing.T) {
				paid, trial, flash := "a-pq-paid@example.com", "b-pq-trial@example.com", "c-pq-flash@example.com"
				upstream := &fallbackUpstream{}
				upstream.fail = map[string]func(string) error{planEntryNeon: func(accountID string) error {
					if accountID == trial {
						return planDeniedError()
					}
					return perModelDailyQuotaError()
				}}
				paidIDs := []string{paid}
				if other {
					paidIDs = append(paidIDs, flash)
				}
				service, pool := planEntryService(t, upstream, []string{trial}, paidIDs, nil, false)
				pool.SetPlanLimitMode(off)
				if other {
					// 目录里没有 neon 的 Pro 号：多占一次换号次数，学完之后还会再选一次号
					if err := pool.SetCatalog(flash, aistudio.BenefitTierPro, planEntryCatalog()[1:]); err != nil {
						t.Fatal(err)
					}
				}
				_, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-pq", planEntryNeon, "")
				if calls := upstream.models(); !slices.Equal(calls, []string{planEntryNeon, planEntryNeon}) || upstream.calls[0].account != paid ||
					upstream.calls[1].account != trial {
					t.Fatalf("上游 = %+v，期望先付费号、再试用档号", upstream.calls)
				}
				if off {
					var primary *aistudio.PrimaryQuotaError
					if other {
						// off：学不到记录，学完之后的选号照原来的规则按额度不足结束（与改动前相同）
						if !errors.As(err, &primary) || primary.HTTPStatus() != http.StatusTooManyRequests {
							t.Fatalf("off 另有号：err = %v，期望与改动前相同的 429", err)
						}
						return
					}
					var rpc *aistudio.RPCError
					if errors.As(err, &primary) || !errors.As(err, &rpc) || rpc.StatusCode != http.StatusForbidden || !planLimitedDenied(rpc.Message) {
						t.Fatalf("off：err = %v，期望与改动前相同、按那次 403 结束", err)
					}
					return
				}
				assertPlanEntryQuota429(t, err, "学到之后")
				if _, ok := pool.PlanLimitsOf(trial)[planEntryNeon]; !ok {
					t.Fatal("试用档号应记住")
				}
				models, listErr := service.Models(aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopePro))
				if listErr != nil || !slices.ContainsFunc(models, func(entry aistudio.Model) bool { return entry.ID == planEntryNeon }) {
					t.Fatalf("/pro 应仍列出 neon（付费号只是冷却）：%v %v", modelEntries(models), listErr)
				}
			})
		}
	}
}

// TestPlanEntryCeilingKeeps503 连着碰到 8 个还没认出的试用档号、到每请求换号硬上限：照现有方式按那次 403 结束，对外 503 通用说明
func TestPlanEntryCeilingKeeps503(t *testing.T) {
	var trials []string
	for index := range generateSwitchCeiling + 1 {
		trials = append(trials, fmt.Sprintf("a-ceil-%02d@example.com", index))
	}
	upstream := &fallbackUpstream{}
	planDeniedFor(upstream, planEntryNeon, trials...)
	service, _ := planEntryService(t, upstream, trials, nil, nil, false)
	handler, admin := planEntryHandler(service)
	recorder, _ := postFallbackTo(t, handler, admin, "/pro/v1/chat/completions", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "The service is currently unavailable.") {
		t.Fatalf("到换号硬上限应按 503 通用说明结束：%d %s", recorder.Code, recorder.Body.String())
	}
	if calls := upstream.models(); len(calls) != generateSwitchCeiling {
		t.Fatalf("尝试 = %d，期望 %d", len(calls), generateSwitchCeiling)
	}
}

// TestPlanEntryPaidCoolingAndBusy 还有付费号：只是冷却（额度用完）时照旧 429、Retry-After 为付费号的真实恢复时间（试用档号已认出时不发；还没认出时
// 试过它、学到之后同样按付费号的冷却结束）；付费号都在忙时照旧排队，空出后由付费号服务。都不把试用档号发给 Google
func TestPlanEntryPaidCoolingAndBusy(t *testing.T) {
	trial, paid := "a-cool-trial@example.com", "b-cool-paid@example.com"
	for _, known := range []bool{true, false} {
		t.Run(fmt.Sprintf("已认出=%t", known), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &fallbackUpstream{}
				planDeniedFor(upstream, planEntryNeon, trial)
				service, pool := planEntryService(t, upstream, []string{trial}, []string{paid}, nil, known)
				until := time.Now().Add(10 * time.Minute)
				if err := pool.MarkCooldownIfGeneration(paid, planEntryNeon, pool.ModelAccessGeneration(paid), time.Now(), until, "每日限额"); err != nil {
					t.Fatal(err)
				}
				_, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-cool", planEntryNeon, "")
				var cooling *aistudio.AllCoolingError
				if !errors.As(err, &cooling) || cooling.HTTPStatus() != http.StatusTooManyRequests || !cooling.RetryAt().Equal(until) {
					t.Fatalf("err = %v，期望 429 与付费号的恢复时间 %s", err, until)
				}
				want := []string{}
				if !known {
					want = []string{planEntryNeon}
				}
				if calls := upstream.models(); !slices.Equal(calls, want) {
					t.Fatalf("上游 = %v，期望 %v", calls, want)
				}
				handler, admin := planEntryHandler(service)
				recorder, _ := postFallbackTo(t, handler, admin, "/pro/v1/chat/completions", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`)
				// Retry-After 为付费号的真实恢复（向上取整，较长的间隔另加至多 3 秒的随机抖动，见 api 的 retryAfterSeconds）
				base := int(math.Ceil(time.Until(until).Seconds()))
				if seconds, _ := strconv.Atoi(recorder.Header().Get("Retry-After")); recorder.Code != http.StatusTooManyRequests ||
					seconds < base || seconds > base+3 || strings.Contains(recorder.Body.String(), "Google AI plan") {
					t.Fatalf("公开 API：%d Retry-After=%q %s", recorder.Code, recorder.Header().Get("Retry-After"), recorder.Body.String())
				}
			})
		})
	}
	t.Run("付费号都在忙", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			upstream := &fallbackUpstream{}
			service, pool := planEntryService(t, upstream, []string{trial}, []string{paid}, nil, true)
			release := occupy(t, pool, paid)
			type result struct {
				text string
				err  error
			}
			done := make(chan result, 1)
			go func() {
				text, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-busy", planEntryNeon, "")
				done <- result{text, err}
			}()
			time.Sleep(3 * time.Second)
			synctest.Wait()
			select {
			case got := <-done:
				t.Fatalf("付费号忙时应排队，却结束了：%q %v", got.text, got.err)
			default:
			}
			if calls := upstream.models(); len(calls) != 0 {
				t.Fatalf("排队期间不应发出：%v", calls)
			}
			release()
			got := <-done
			if got.err != nil || got.text != "reply from "+planEntryNeon || upstream.calls[0].account != paid {
				t.Fatalf("空出后应由付费号服务：%q %v %+v", got.text, got.err, upstream.calls)
			}
		})
	})
}

// TestPlanEntrySpecifiedAccount 指定试用档号的请求：同样不发给 Google，返回现有的“这个账户不能用这个模型”错误（与权益不符的指定账户相同，
// 不核对、不包装成 404 说明）；清除记录后照常发出
func TestPlanEntrySpecifiedAccount(t *testing.T) {
	trial, free := "a-pinned-trial@example.com", "b-pinned-free@example.com"
	upstream := &fallbackUpstream{}
	service, pool := planEntryService(t, upstream, []string{trial}, nil, []string{free}, true)
	_, trialErr := planEntryGenerate(t, service, aistudio.PoolScopeAll, "req-pinned-trial", planEntryNeon, trial)
	_, freeErr := planEntryGenerate(t, service, aistudio.PoolScopeAll, "req-pinned-free", planEntryNeon, free)
	var noServing *aistudio.NoServingAccountError
	if !aistudio.NoCandidateFailure(trialErr) || errors.As(trialErr, &noServing) || freeErr == nil || trialErr.Error() != freeErr.Error() {
		t.Fatalf("指定试用档号应与权益不符的指定账户同一错误：%v / %v", trialErr, freeErr)
	}
	if calls := upstream.models(); len(calls) != 0 {
		t.Fatalf("不应发给 Google：%v", calls)
	}
	if _, err := pool.ClearPlanLimits(trial, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if text, err := planEntryGenerate(t, service, aistudio.PoolScopeAll, "req-pinned-cleared", planEntryNeon, trial); err != nil || text == "" {
		t.Fatalf("清除后应照常发出：%q %v", text, err)
	}
}

// TestPlanEntryBuildOnlyModel 只在 Build 目录里的模型被试用档挡光：/pro 不列出，请求立刻按只剩试用档的 404 结束（不是模型不存在，
// 不读目录），不发给 Google
func TestPlanEntryBuildOnlyModel(t *testing.T) {
	const buildOnly = "gemini-build-only"
	trials := []string{"a-build-trial@example.com", "b-build-trial@example.com"}
	upstream := &fallbackUpstream{}
	service, pool := planEntryService(t, upstream, trials, nil, nil, false)
	pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
	now := time.Now()
	for _, accountID := range trials {
		if err := pool.SetBuildCatalog(accountID, []aistudio.Model{{ID: buildOnly, Methods: []string{"generateContent"}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.LearnPlanLimit(accountID, buildOnly, aistudio.ChannelBuild, pool.ModelAccessGeneration(accountID), now, now); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(append(planEntryCatalog(), aistudio.Model{ID: buildOnly, Name: buildOnly}))
	models, err := service.Models(aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopePro))
	if err != nil || slices.ContainsFunc(models, func(model aistudio.Model) bool { return model.ID == buildOnly }) {
		t.Fatalf("不应列出 Build 独有模型：%v %v", modelEntries(models), err)
	}
	_, err = planEntryGenerate(t, service, aistudio.PoolScopePro, "req-build-only", buildOnly, "")
	var noServing *aistudio.NoServingAccountError
	if !errors.As(err, &noServing) || !noServing.PlanLimited || noServing.Listed || errors.Is(err, aistudio.ErrModelNotFound) {
		t.Fatalf("err = %v，期望只剩试用档的 404", err)
	}
	if calls := upstream.models(); len(calls) != 0 {
		t.Fatalf("不应发给 Google：%v", calls)
	}
}

// TestPlanEntryModelFallback MODEL_FALLBACKS（用户第 3 问 A）：源模型在这个入口只剩试用档号时改用目标、不带恢复时间（已认出的不发源模型；
// 还没认出的试过、学到之后同样改用）；没有规则时 404；目标只剩试用档号时跳过、原因写“号池里没有订阅含此模型的账户”；目标也不可用时按源模型的
// 404 返回（不带 Retry-After）。TRIAL_PLAN_MODE=off 时照常发给源模型，不改用
func TestPlanEntryModelFallback(t *testing.T) {
	trials := []string{"a-fb-trial@example.com", "b-fb-trial@example.com"}
	for _, known := range []bool{true, false} {
		t.Run(fmt.Sprintf("已认出=%t", known), func(t *testing.T) {
			upstream := &fallbackUpstream{}
			planDeniedFor(upstream, planEntryNeon, trials...)
			service, _ := planEntryService(t, upstream, trials, nil, nil, known)
			service.setModelFallbacks(planEntryNeon+"="+planEntryFlash, config.ModelFallbackScopeAll)
			result := runFallbackRequest(t, service, aistudio.PoolScopePro, aistudio.GenerateRequest{ID: "req-fb", Model: planEntryNeon})
			if result.err != nil || result.text != "reply from "+planEntryFlash || result.served != planEntryFlash {
				t.Fatalf("应改用 flash：%+v", result)
			}
			want := []string{planEntryFlash}
			if !known {
				want = []string{planEntryNeon, planEntryNeon, planEntryFlash}
			}
			if calls := upstream.models(); !slices.Equal(calls, want) {
				t.Fatalf("上游 = %v，期望 %v", calls, want)
			}
			if progressCountAll(service, modelFallbackSwitchNote(planEntryNeon, planLimitedEndReason, planEntryFlash)) != 1 {
				t.Fatalf("应写一行改用日志（不带最早恢复）：%v", serviceLogMessages(service.requests))
			}
		})
	}

	upstream := &fallbackUpstream{}
	service, pool := planEntryService(t, upstream, trials, nil, nil, true)
	service.setModelFallbacks("", config.ModelFallbackScopeAll)
	_, err := planEntryGenerate(t, service, aistudio.PoolScopePro, "req-fb-none", planEntryNeon, "")
	assertPlanEntry404(t, err, "没有改用规则")

	// 目标只剩试用档号：跳过并写明原因，按源模型的错误（flash 全部冷却的 429）返回
	service.setModelFallbacks(planEntryFlash+"="+planEntryNeon, config.ModelFallbackScopeAll)
	coolAll(t, pool, planEntryFlash, 2*time.Hour, trials...)
	result := runFallbackRequest(t, service, aistudio.PoolScopePro, aistudio.GenerateRequest{ID: "req-fb-skip", Model: planEntryFlash})
	var cooling *aistudio.AllCoolingError
	if !errors.As(result.err, &cooling) {
		t.Fatalf("应按源模型的全部冷却返回：%v", result.err)
	}
	if progressCountAll(service, "MODEL_FALLBACKS 的目标 "+planEntryNeon+" "+planLimitedEndReason+"，跳过") != 1 {
		t.Fatalf("应写跳过的原因：%v", serviceLogMessages(service.requests))
	}

	// 源模型只剩试用档、目标也不可用（全部冷却）：按源模型的 404 返回，公开 API 不带 Retry-After
	service.setModelFallbacks(planEntryNeon+"="+planEntryFlash, config.ModelFallbackScopeAll)
	handler, admin := planEntryHandler(service)
	recorder, _ := postFallbackTo(t, handler, admin, "/pro/v1/chat/completions", `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`)
	assertPlanEntryBody(t, recorder, "目标也不可用")
	if calls := upstream.models(); len(calls) != 0 {
		t.Fatalf("不应发给 Google：%v", calls)
	}

	// off：照常发给源模型，不改用
	pool.SetPlanLimitMode(true)
	result = runFallbackRequest(t, service, aistudio.PoolScopePro, aistudio.GenerateRequest{ID: "req-fb-off", Model: planEntryNeon})
	if result.err != nil || result.served != planEntryNeon || !slices.Equal(upstream.models(), []string{planEntryNeon}) {
		t.Fatalf("off 时应照常发给源模型：%+v %v", result, upstream.models())
	}
}

// TestPlanEntryDefaultRouteExtraBorrow 默认地址借用补充池（EXTRA_POOL、EXTRA_POOL_DEFAULT_PAID）：付费模型只在 Pro 账户的目录里，补充池成员都是
// 它的试用档号时，合并后的模型列表不列它，请求立刻按只剩试用档的 404 结束（不是模型不存在、不读目录、不发给 Google）；还没认出时借到的号学到之后
// 同样 404，之后不再借。没有记录时照常列出（对照）
func TestPlanEntryDefaultRouteExtraBorrow(t *testing.T) {
	free := "a-borrow-free@example.com"
	trials := []string{"b-borrow-trial@example.com", "c-borrow-trial@example.com"}
	listed := func(env *borrowEnv) bool {
		t.Helper()
		models, err := env.service.Models(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal))
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(models, func(model aistudio.Model) bool { return model.ID == borrowPaidModel })
	}
	t.Run("已认出", func(t *testing.T) {
		env := newBorrowEnv(t, []string{free}, nil, trials, 2, 2)
		env.cool(t, trials...)
		env.lend(t, trials...)
		if !listed(env) {
			t.Fatal("没有记录时默认地址应列出补充池能服务的付费模型")
		}
		now := time.Now()
		for _, accountID := range trials {
			if _, err := env.pool.LearnPlanLimit(accountID, borrowPaidModel, aistudio.ChannelPlayground, env.pool.ModelAccessGeneration(accountID), now, now); err != nil {
				t.Fatal(err)
			}
		}
		if listed(env) {
			t.Fatal("补充池只剩试用档号时默认地址不应列出")
		}
		// 别名目录照样有它（补充池的同样补上），带前缀的写法与不带时口径相同
		if aliased, err := env.service.AliasModels(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal)); err != nil ||
			!slices.ContainsFunc(aliased, func(model aistudio.Model) bool { return model.ID == borrowPaidModel }) {
			t.Fatalf("默认地址的别名目录应补上补充池只因试用档不在列的模型：%v %v", modelEntries(aliased), err)
		}
		_, err := env.generate(t, aistudio.PoolScopeNormal, borrowPaidModel, 20*time.Second)
		var noServing *aistudio.NoServingAccountError
		if !errors.As(err, &noServing) || !noServing.PlanLimited || noServing.Listed || errors.Is(err, aistudio.ErrModelNotFound) ||
			!strings.Contains(noServing.PublicMessage(), "no account in this pool is on a Google AI plan that includes this model") ||
			!strings.Contains(noServing.Summary, "补充池=只因试用档接不了") {
			t.Fatalf("err = %v，期望只剩试用档的 404", err)
		}
		// 不调用生成的预热路径（PlanLimitedModelError）给出同一个 404
		planErr := env.service.PlanLimitedModelError(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal), aistudio.GenerateRequest{Model: borrowPaidModel})
		var warmNoServing *aistudio.NoServingAccountError
		if !errors.As(planErr, &warmNoServing) || !warmNoServing.PlanLimited || warmNoServing.PublicMessage() != noServing.PublicMessage() {
			t.Fatalf("预热核对 = %v，期望与正式请求同一个 404", planErr)
		}
		if calls := env.upstream.called(); len(calls) != 0 {
			t.Fatalf("不应发给 Google：%v", calls)
		}
	})
	t.Run("借到后学到", func(t *testing.T) {
		env := newBorrowEnv(t, []string{free}, nil, trials, 2, 2)
		env.cool(t, trials...)
		env.lend(t, trials...)
		for _, accountID := range trials {
			env.upstream.failAccount(accountID, planDeniedError())
		}
		_, err := env.generate(t, aistudio.PoolScopeNormal, borrowPaidModel, 20*time.Second)
		var noServing *aistudio.NoServingAccountError
		if !errors.As(err, &noServing) || !noServing.PlanLimited || noServing.Listed {
			t.Fatalf("err = %v，期望学到之后按只剩试用档的 404 结束", err)
		}
		if calls := env.upstream.called(); len(calls) != 2 {
			t.Fatalf("两个试用档号各借一次：%v", calls)
		}
		if _, err := env.generate(t, aistudio.PoolScopeNormal, borrowPaidModel, 20*time.Second); !errors.As(err, &noServing) || !noServing.PlanLimited {
			t.Fatalf("之后的请求：%v", err)
		}
		if calls := env.upstream.called(); len(calls) != 2 {
			t.Fatalf("之后不应再借：%v", calls)
		}
	})

	// 补充池里还有付费号能接（此刻已失败、冷却或忙）：默认地址的合并列表照样列出这个模型，学到之后不按 404 结束，照旧按那次 403 结束
	// （对外 503 通用说明；付费号在本请求里额度失败时按额度不足 429，见下面的子用例）。请求号池自己的核对说“不在列”也一样（本路由的号接不了
	// 付费模型，或都已有记录）
	internalError := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "Internal error encountered."}
	assertKeeps403 := func(t *testing.T, env *borrowEnv, model string, err error, calls int) {
		t.Helper()
		var noServing *aistudio.NoServingAccountError
		var rpc *aistudio.RPCError
		if errors.As(err, &noServing) || !errors.As(err, &rpc) || rpc.StatusCode != http.StatusForbidden || !planLimitedDenied(rpc.Message) {
			t.Fatalf("补充池里还有付费号时应照旧按那次 403 结束：%v", err)
		}
		if got := env.upstream.called(); len(got) != calls {
			t.Fatalf("上游调用 = %+v，期望 %d 次", got, calls)
		}
		models, listErr := env.service.Models(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal))
		if listErr != nil || !slices.ContainsFunc(models, func(entry aistudio.Model) bool { return entry.ID == model }) {
			t.Fatalf("默认地址应仍列出 %s：%v %v", model, modelEntries(models), listErr)
		}
	}
	t.Run("付费号先失败_学到后选号没有候选", func(t *testing.T) {
		// 本路由的 Free 号：F2 已有记录，F1 还没认出；补充池借出付费号 P（先以 500 失败）。F1 学到之后本路由已没有号能接，补充池的 P 仍在列
		f1, f2, paid := "a-borrow-f1@example.com", "b-borrow-f2@example.com", "c-borrow-paid@example.com"
		env := newBorrowEnv(t, []string{f1, f2}, nil, []string{paid}, 2, 2)
		env.cool(t, paid)
		env.lend(t, paid)
		now := time.Now()
		if learned, err := env.pool.LearnPlanLimit(f2, testRuntimeModel, aistudio.ChannelPlayground, env.pool.ModelAccessGeneration(f2), now, now); err != nil || !learned.Written {
			t.Fatalf("写 F2 记录：%+v %v", learned, err)
		}
		env.upstream.failAccount(paid, internalError)
		env.upstream.failAccount(f1, planDeniedError())
		_, err := env.generate(t, aistudio.PoolScopeNormal, testRuntimeModel, 20*time.Second)
		assertKeeps403(t, env, testRuntimeModel, err, 2)
	})
	for _, first := range []string{"500", "按模型的每日额度"} {
		t.Run("换号次数用完_付费号"+first, func(t *testing.T) {
			// 默认地址没有自己的号（换号次数 = 可借出的补充池 Worker 数 2）：补充池的付费号 P 先失败（500，或按模型的每日额度 429 冷却），试用档号 T 再学到。
			// 500 时照旧按那次 403 结束；额度失败时与学到之后选号没有候选相同，按额度不足 429 结束（不被试用档号的 403 盖成 503）
			paid, trial := "a-borrow-paid2@example.com", "b-borrow-trial2@example.com"
			env := newBorrowEnv(t, nil, nil, []string{paid, trial}, 2, 2)
			env.cool(t, paid, trial)
			env.lend(t, paid, trial)
			if first == "500" {
				env.upstream.failAccount(paid, internalError)
			} else {
				env.upstream.failAccount(paid, perModelDailyQuotaError())
			}
			env.upstream.failAccount(trial, planDeniedError())
			_, err := env.generate(t, aistudio.PoolScopeNormal, borrowPaidModel, 20*time.Second)
			if first == "500" {
				assertKeeps403(t, env, borrowPaidModel, err, 2)
				return
			}
			assertPlanEntryQuota429(t, err, "默认地址借补充池")
			if got := env.upstream.called(); len(got) != 2 {
				t.Fatalf("上游调用 = %+v，期望 2 次", got)
			}
			models, listErr := env.service.Models(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal))
			if listErr != nil || !slices.ContainsFunc(models, func(entry aistudio.Model) bool { return entry.ID == borrowPaidModel }) {
				t.Fatalf("默认地址应仍列出 %s：%v %v", borrowPaidModel, modelEntries(models), listErr)
			}
		})
	}
	t.Run("到换号上限_付费号在忙", func(t *testing.T) {
		// 本路由 1 个 Free 号（接不了付费模型），补充池借出 8 个还没认出的试用档号与 1 个付费号（占满在忙）：连着借到 8 个试用档号都被拒、
		// 换号次数（本路由加可借出数与硬上限取小，为 8）随之用完，付费号仍在列
		var pros []string
		for index := range generateSwitchCeiling {
			pros = append(pros, fmt.Sprintf("b-borrow-ceil-%02d@example.com", index))
		}
		paid := "z-borrow-ceil-paid@example.com"
		env := newBorrowEnv(t, []string{"a-borrow-ceil-free@example.com"}, nil, append(slices.Clone(pros), paid), len(pros)+1, len(pros)+1)
		env.cool(t, append(slices.Clone(pros), paid)...)
		env.lend(t, append(slices.Clone(pros), paid)...)
		for _, accountID := range pros {
			env.upstream.failAccount(accountID, planDeniedError())
		}
		release := occupy(t, env.pool, paid)
		defer release()
		_, err := env.generate(t, aistudio.PoolScopeNormal, borrowPaidModel, 20*time.Second)
		assertKeeps403(t, env, borrowPaidModel, err, generateSwitchCeiling)
	})
}

// TestPlanOmniImageDeniedPublic 带图 Omni 遇到这句：照带图规则最多试 2 个号、不写记录、不冷却，结局不再是图片被拒（400），按上游 403 的现有口径
// （503 通用说明）；TRIAL_PLAN_MODE=off 时照旧按图片被拒
func TestPlanOmniImageDeniedPublic(t *testing.T) {
	pngData, _, _ := omniTestImages(t)
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprintf("off=%t", off), func(t *testing.T) {
			accounts := []string{"a-omni-pub@example.com", "b-omni-pub@example.com", "c-omni-pub@example.com"}
			upstream := &omniDeniedUpstream{hook: func(_ int, request aistudio.GenerateRequest) error {
				if aistudio.InteractionInlineImageCount(request.Contents) == 0 {
					return nil
				}
				return &aistudio.RPCError{Method: "CreateInteractionStream", StatusCode: http.StatusForbidden, Code: 7, Message: planDeniedMessage}
			}}
			service, pool, _ := omniDeniedService(t, upstream, accounts...)
			pool.SetPlanLimitMode(off)
			_, err, _ := runOmniDriveRequest(t, service, omniImageRequest("req-omni-pub", pngData))
			if calls := upstream.snapshot(); len(calls) != 2 {
				t.Fatalf("带图请求最多试 2 个号：%+v", calls)
			}
			var rejected *aistudio.InteractionImageRejectedError
			var rpc *aistudio.RPCError
			notes := strings.Join(imageDeniedNotes(requestLogMessages(service.requests, "req-omni-pub")), "\n")
			if off {
				if !errors.As(err, &rejected) || rejected.HTTPStatus() != http.StatusBadRequest || !strings.Contains(notes, "按 400 返回") {
					t.Fatalf("off 时应照旧按图片被拒：%v\n%s", err, notes)
				}
				return
			}
			if !strings.Contains(notes, "不再换号，按上游 403 返回 503（订阅不含此模型）") || strings.Contains(notes, "按 400 返回") {
				t.Fatalf("日志应写按上游 403 返回 503：%s", notes)
			}
			if errors.As(err, &rejected) || !errors.As(err, &rpc) || rpc.StatusCode != http.StatusForbidden || !planLimitedDenied(rpc.Message) {
				t.Fatalf("应按上游 403 结束（对外 503 通用说明），不按图片被拒：%v", err)
			}
			for _, id := range accounts {
				if len(pool.PlanLimitsOf(id)) != 0 {
					t.Fatalf("带图的这句 403 不应写记录：%s", id)
				}
			}
			assertNoAccountCooldown(t, pool)
		})
	}
}

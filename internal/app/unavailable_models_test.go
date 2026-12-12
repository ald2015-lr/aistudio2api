package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 本服务调用不了的模型（只对付费 API key 开放、没有任何方法，见 aistudio 的 modelUnavailableReason）在 app 层的结果：各号池的模型列表
// （含默认地址合并补充池）不列出、管理目录标明原因、MODEL_FALLBACKS 的目标是它时跳过、直接请求它的 404 与改动前逐字节相同

const (
	unavailableNoMethods = "gemini-um-no-methods"
	unavailablePaidKey   = "genie-um-paid-key"
	unavailablePaidSub   = "gemini-um-paid-sub"
)

// unavailableCatalog 为账户目录：正常的 testRuntimeModel、没有方法的（带 chat_model 与思考等级，原先模型列表还会为它列出后缀写法）、
// 只对付费 API key 开放的（[1]）与付费 key 和订阅都能用的（[1,3]）
func unavailableCatalog() []aistudio.Model {
	chat := func() map[string]bool { return map[string]bool{"chat_model": true} }
	return []aistudio.Model{
		{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent", "countTokens"}, Capabilities: chat()},
		{
			ID: unavailableNoMethods, Name: "No Methods",
			Capabilities: map[string]bool{"chat_model": true, "thinking": true, "thinking_level": true},
		},
		{ID: unavailablePaidKey, Name: "Paid Key", Methods: []string{"generateContent"}, Capabilities: chat(), AccessModes: []int64{1}},
		{ID: unavailablePaidSub, Name: "Paid Sub", Methods: []string{"generateContent"}, Capabilities: chat(), AccessModes: []int64{1, 3}, Paid: true},
	}
}

// unavailableSnapshot 为生成服务的合并目录：与 CachedModels 合并各账户目录的结果一样，没有方法的模型 Methods 为空切片
func unavailableSnapshot() []aistudio.Model {
	snapshot := unavailableCatalog()
	snapshot[1].Methods = []string{}
	return snapshot
}

// TestUnavailableModelsLeavePoolLists 普通号池（默认地址，开启补充池与 EXTRA_POOL_DEFAULT_PAID 时合并补充池）、Pro 与 Ultra 号池的模型列表都不列
// 调用不了的模型，[1,3] 照常由 Pro、Ultra（默认地址经补充池）列出；管理目录照常列出它们、标明原因、没有通道、排在最后
func TestUnavailableModelsLeavePoolLists(t *testing.T) {
	env := newBorrowEnv(t, []string{"um-normal@example.com"}, []string{"um-ultra@example.com"}, []string{"um-pro@example.com"}, 1, 1)
	for accountID, tier := range map[string]aistudio.BenefitTier{
		"um-normal@example.com": aistudio.BenefitTierFree, "um-pro@example.com": aistudio.BenefitTierPro, "um-ultra@example.com": aistudio.BenefitTierUltra,
	} {
		if err := env.pool.SetCatalog(accountID, tier, unavailableCatalog()); err != nil {
			t.Fatal(err)
		}
	}
	env.pool.SetModelTierRules(nil, nil)
	env.service.replaceModelSnapshot(unavailableSnapshot())
	env.configure(config.ExtraPoolModeShare, true, true, 1, 1)
	list := func(scope aistudio.PoolScope) []string {
		models, err := env.service.Models(aistudio.ContextWithPoolScope(env.ctx, scope))
		if err != nil {
			t.Fatal(err)
		}
		return modelEntries(models)
	}
	want := []string{testRuntimeModel + " playground", unavailablePaidSub + " playground"}
	for _, scope := range []aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopePro, aistudio.PoolScopeUltra} {
		if got := list(scope); !slices.Equal(got, want) {
			t.Fatalf("%s的模型列表 = %v，期望 %v", scope.Label(), got, want)
		}
	}
	env.disable()
	if got := list(aistudio.PoolScopeNormal); !slices.Equal(got, []string{testRuntimeModel + " playground"}) {
		t.Fatalf("关闭补充池后默认地址的模型列表 = %v", got)
	}

	catalog := env.service.catalogModels()
	var entries []string
	for _, model := range catalog {
		entries = append(entries, fmt.Sprintf("%s|%s|%s", model.ID, model.Unavailable, strings.Join(model.Channels, ",")))
	}
	wantCatalog := []string{
		testRuntimeModel + "||playground", unavailablePaidSub + "||playground",
		unavailableNoMethods + "|" + aistudio.ModelUnavailableNoMethods + "|", unavailablePaidKey + "|" + aistudio.ModelUnavailablePaidKey + "|",
	}
	if !slices.Equal(entries, wantCatalog) {
		t.Fatalf("管理目录 = %v，期望 %v", entries, wantCatalog)
	}
	encoded, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"id":"`+unavailableNoMethods+`","name":"No Methods","methods":[],`) {
		t.Fatalf("管理目录里没有方法的模型 methods 应为 []：%s", encoded)
	}
}

// TestUnavailableModelsLeavePublicAPI 公开 API 的 OpenAI 与 Gemini 模型列表（含单模型查询）不再有调用不了的模型与它们的后缀写法，
// Gemini 列表里没有 supportedGenerationMethods 为空的条目；调用得了的模型照常列出
func TestUnavailableModelsLeavePublicAPI(t *testing.T) {
	accounts := []string{"um-public@example.com"}
	service, pool := runningGenerateService(t, &fallbackUpstream{}, context.Background(), time.Minute, accounts...)
	for _, accountID := range accounts {
		if err := pool.SetCatalog(accountID, aistudio.BenefitTierPro, unavailableCatalog()); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(unavailableSnapshot())
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test"})
	get := func(path string, gemini bool) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if gemini {
			request.Header.Set("X-Goog-Api-Key", "sk-test")
		} else {
			request.Header.Set("Authorization", "Bearer sk-test")
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	var openai struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	recorder := get("/v1/models", false)
	if err := json.Unmarshal(recorder.Body.Bytes(), &openai); recorder.Code != http.StatusOK || err != nil {
		t.Fatalf("/v1/models：%d %v %s", recorder.Code, err, recorder.Body.String())
	}
	// listed 返回列表里的目录模型（去掉 models/ 与 long-、full- 前缀写法后去重，按出现顺序），并确认没有调用不了的模型与它们的后缀写法
	listed := func(format string, names []string) []string {
		t.Helper()
		var bases []string
		for _, name := range names {
			if strings.Contains(name, unavailableNoMethods) || strings.Contains(name, unavailablePaidKey) {
				t.Fatalf("%s 模型列表不应有 %s：%v", format, name, names)
			}
			base := strings.TrimPrefix(name, "models/")
			for _, prefix := range []string{"long-", "full-"} {
				if rest, ok := strings.CutPrefix(base, prefix); ok {
					base = rest
					break
				}
			}
			if !slices.Contains(bases, base) {
				bases = append(bases, base)
			}
		}
		return bases
	}
	var ids []string
	for _, item := range openai.Data {
		ids = append(ids, item.ID)
	}
	if got := listed("OpenAI", ids); !slices.Equal(got, []string{testRuntimeModel, unavailablePaidSub}) {
		t.Fatalf("OpenAI 模型列表 = %v，期望只有调用得了的两个模型", ids)
	}
	var gemini struct {
		Models []struct {
			Name    string   `json:"name"`
			Methods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	recorder = get("/v1beta/models", true)
	if err := json.Unmarshal(recorder.Body.Bytes(), &gemini); recorder.Code != http.StatusOK || err != nil {
		t.Fatalf("/v1beta/models：%d %v %s", recorder.Code, err, recorder.Body.String())
	}
	ids = nil
	for _, model := range gemini.Models {
		ids = append(ids, model.Name)
		if len(model.Methods) == 0 {
			t.Fatalf("Gemini 模型列表里 %s 的 supportedGenerationMethods 为空", model.Name)
		}
	}
	if got := listed("Gemini", ids); !slices.Equal(got, []string{testRuntimeModel, unavailablePaidSub}) {
		t.Fatalf("Gemini 模型列表 = %v", ids)
	}
	for _, path := range []string{"/v1/models/" + unavailableNoMethods, "/v1/models/" + unavailablePaidKey} {
		if recorder := get(path, false); recorder.Code != http.StatusNotFound {
			t.Fatalf("%s = %d %s，期望 404", path, recorder.Code, recorder.Body.String())
		}
	}
	if recorder := get("/v1beta/models/"+unavailableNoMethods, true); recorder.Code != http.StatusNotFound {
		t.Fatalf("Gemini 单模型查询没有方法的模型 = %d %s，期望 404", recorder.Code, recorder.Body.String())
	}
}

// TestUnavailableModelDirectRequestUnchanged 直接请求调用不了的模型：OpenAI 与 Gemini 入口的状态码与响应体与改动前逐字节相同（期望值在改动前的
// 代码上取得：没有方法的按目录里没有这个方法 404，只限付费 key 的按号池里没有权益相符的账户 404），不向上游发送
func TestUnavailableModelDirectRequestUnchanged(t *testing.T) {
	accounts := []string{"um-free@example.com"}
	upstream := &fallbackUpstream{}
	service, pool := runningGenerateService(t, upstream, context.Background(), time.Minute, accounts...)
	for _, accountID := range accounts {
		if err := pool.SetCatalog(accountID, aistudio.BenefitTierFree, unavailableCatalog()[:3]); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(unavailableSnapshot()[:3])
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	noMethods := "models/" + unavailableNoMethods + " is not found for API version v1beta, or is not supported for generateContent. " +
		"Call ListModels to see the list of available models and their supported methods."
	paidKey := "models/" + unavailablePaidKey + " is not available to the accounts in this pool: no account in this pool has a subscription tier " +
		"that allows this model. Call ListModels to see the list of available models."
	for _, test := range []struct {
		model   string
		message string
	}{{unavailableNoMethods, noMethods}, {unavailablePaidKey, paidKey}} {
		for round := range 2 {
			recorder, _ := postFallbackTo(t, handler, admin, "/v1/chat/completions",
				fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, test.model))
			want := `{"error":{"code":"model_not_found","message":"` + test.message + `","param":"model","type":"invalid_request_error"}}` + "\n"
			if recorder.Code != http.StatusNotFound || recorder.Body.String() != want {
				t.Fatalf("第 %d 次 OpenAI 请求 %s = %d %q，期望 404 %q", round+1, test.model, recorder.Code, recorder.Body.String(), want)
			}
			recorder, _ = postFallbackTo(t, handler, admin, "/v1beta/models/"+test.model+":generateContent",
				`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
			want = `{"error":{"code":404,"message":"` + test.message + `","status":"NOT_FOUND"}}` + "\n"
			if recorder.Code != http.StatusNotFound || recorder.Body.String() != want {
				t.Fatalf("第 %d 次 Gemini 请求 %s = %d %q，期望 404 %q", round+1, test.model, recorder.Code, recorder.Body.String(), want)
			}
		}
	}
	// 带思考等级后缀或 long-、full- 前缀的写法：没有方法的模型不在模型列表里，不再按列表换成正式模型名，仍返回同样的 404，说明里原样写请求的名称
	// （改动前写去掉后缀的正式模型名，见 docs/protocol.md）；只对付费 API key 开放的模型改动前就不在模型列表里，这类写法与改动前逐字节相同
	for _, model := range []string{unavailableNoMethods + "-low", "long-" + unavailableNoMethods, "full-" + unavailableNoMethods, unavailablePaidKey + "-low"} {
		message := "models/" + model + " is not found for API version v1beta, or is not supported for generateContent. " +
			"Call ListModels to see the list of available models and their supported methods."
		recorder, _ := postFallbackTo(t, handler, admin, "/v1/chat/completions",
			fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model))
		want := `{"error":{"code":"model_not_found","message":"` + message + `","param":"model","type":"invalid_request_error"}}` + "\n"
		if recorder.Code != http.StatusNotFound || recorder.Body.String() != want {
			t.Fatalf("OpenAI 请求 %s = %d %q，期望 404 %q", model, recorder.Code, recorder.Body.String(), want)
		}
		recorder, _ = postFallbackTo(t, handler, admin, "/v1beta/models/"+model+":generateContent",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		want = `{"error":{"code":404,"message":"` + message + `","status":"NOT_FOUND"}}` + "\n"
		if recorder.Code != http.StatusNotFound || recorder.Body.String() != want {
			t.Fatalf("Gemini 请求 %s = %d %q，期望 404 %q", model, recorder.Code, recorder.Body.String(), want)
		}
	}
	if models := upstream.models(); len(models) != 0 {
		t.Fatalf("调用不了的模型不应发往上游：%v", models)
	}
}

// TestModelFallbackSkipsUnavailableTarget MODEL_FALLBACKS 的目标是没有方法的模型时跳过（写一行跳过，不再改用过去、在选号时以模型不存在失败），
// 按源模型原来的错误返回；上游没有收到请求
func TestModelFallbackSkipsUnavailableTarget(t *testing.T) {
	accounts := ultraTestIDs(2)
	upstream := &fallbackUpstream{}
	service, pool := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
	catalog := fallbackCatalog()
	catalog[1].Methods = nil
	for _, accountID := range accounts {
		if err := pool.SetCatalog(accountID, aistudio.BenefitTierUltra, catalog); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := fallbackCatalog()
	snapshot[1].Methods = []string{}
	service.replaceModelSnapshot(snapshot)
	coolAll(t, pool, fallbackSource, 3*time.Hour, accounts...)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, fallbackSource)
	recorder, _ := postFallback(t, service, "/ultra/v1/chat/completions", body)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("状态 %d，响应 %s，期望按源模型全部冷却返回 429", recorder.Code, recorder.Body.String())
	}
	if count := progressCountAll(service, "MODEL_FALLBACKS 的目标 "+fallbackTarget+" 不在这个号池的模型目录里，跳过"); count != 1 {
		t.Fatalf("跳过的日志 %d 行，期望 1 行", count)
	}
	if progressLogged(service, "按 MODEL_FALLBACKS 改用 "+fallbackTarget) {
		t.Fatal("目标是没有方法的模型时不应改用过去")
	}
	if models := upstream.models(); len(models) != 0 {
		t.Fatalf("上游收到 %v，期望没有请求", models)
	}
}

// TestExtraBorrowFollowsGenerationListing 默认地址合并补充池（EXTRA_POOL_DEFAULT_PAID）时，生成请求能否借用补充池与模型列表同口径，按生成请求
// （generateContent）判断（见 aistudio.ModelGenerationServableIn）：
//   - 本路由账户的目录列出、却没有账户能生成的模型（Playground 没有方法、只有补充池里 Pro 账户的 Build 能生成；或本路由账户的目录只有
//     countTokens），默认地址按补充池的通道列出它，请求借补充池的 Pro 服务；原先按不限方法判断算作本路由能服务、不借，以模型不存在 404 结束；
//   - count_tokens 不是生成请求，本路由账户的目录有 countTokens 时照常由本路由计数，不借补充池；
//   - 只有补充池账户的目录列出、谁都生成不了的模型不列出，请求按模型不存在（404）返回、不发往上游；原先按“模型在列、此刻借不到”返回 503；
//   - 关闭 EXTRA_POOL_DEFAULT_PAID 后默认地址不列它，请求按 404 加改用 /pro 的提示返回（与没有补充池时相同）
func TestExtraBorrowFollowsGenerationListing(t *testing.T) {
	const modelID = "gemini-um-extra-generate"
	free, pro := "um-extra-free@example.com", "um-extra-pro@example.com"
	chat := map[string]bool{"chat_model": true}
	entry := func(methods ...string) aistudio.Model {
		return aistudio.Model{ID: modelID, Name: modelID, Methods: methods, Capabilities: chat}
	}
	// setup 写入两个账户的目录（freeEntry 的 ID 为空时 Free 账户的目录里没有这个模型）、生成服务的合并目录（merged 为这个模型合并后的方法），
	// build 为 Pro 账户的 Build 目录声明 generateContent 并启用 Build 通道；随后让 Pro 成为补充池成员并借出
	setup := func(t *testing.T, freeEntry aistudio.Model, proEntry aistudio.Model, merged []string, build bool) *borrowEnv {
		t.Helper()
		env := newBorrowEnv(t, []string{free}, nil, []string{pro}, 1, 1)
		freeCatalog := []aistudio.Model{borrowChat(testRuntimeModel), borrowChat(extraCoolModel)}
		if freeEntry.ID != "" {
			freeCatalog = append(freeCatalog, freeEntry)
		}
		if err := env.pool.SetCatalog(free, aistudio.BenefitTierFree, freeCatalog); err != nil {
			t.Fatal(err)
		}
		if err := env.pool.SetCatalog(pro, aistudio.BenefitTierPro, []aistudio.Model{borrowChat(testRuntimeModel), borrowChat(extraCoolModel), proEntry}); err != nil {
			t.Fatal(err)
		}
		if build {
			if err := env.pool.SetBuildCatalog(pro, []aistudio.Model{{ID: modelID, Name: modelID, Methods: []string{"generateContent"}}}); err != nil {
				t.Fatal(err)
			}
			env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
		}
		env.service.replaceModelSnapshot([]aistudio.Model{borrowChat(testRuntimeModel), borrowChat(extraCoolModel), entry(merged...)})
		env.cool(t, pro)
		env.lend(t, pro)
		return env
	}
	listed := func(t *testing.T, env *borrowEnv) string {
		t.Helper()
		models, err := env.service.Models(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal))
		if err != nil {
			t.Fatal(err)
		}
		for _, model := range models {
			if model.ID == modelID {
				return strings.Join(model.Channels, ",")
			}
		}
		return ""
	}
	// served 请求一次默认地址，返回服务它的账户与通道
	served := func(t *testing.T, env *borrowEnv) (string, aistudio.Channel, error) {
		t.Helper()
		var mu sync.Mutex
		var channel aistudio.Channel
		env.upstream.beforeAccount(pro, func(ctx context.Context, _ aistudio.GenerateRequest) error {
			if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
				mu.Lock()
				channel = lease.Channel()
				mu.Unlock()
			}
			return nil
		})
		account, err := env.generate(t, aistudio.PoolScopeNormal, modelID, 10*time.Second)
		mu.Lock()
		defer mu.Unlock()
		return account, channel, err
	}

	t.Run("Playground 没有方法、补充池 Build 能生成", func(t *testing.T) {
		env := setup(t, entry(), entry(), []string{}, true)
		if !env.pool.ModelServableIn(aistudio.PoolScopeNormal, modelID) || env.pool.ModelGenerationServableIn(aistudio.PoolScopeNormal, modelID) {
			t.Fatal("测试前提：本路由不限方法算能服务、按生成请求不能")
		}
		if got := listed(t, env); got != string(aistudio.ChannelBuild) {
			t.Fatalf("默认地址的模型列表里通道 = %q，期望按补充池的 build 列出", got)
		}
		account, channel, err := served(t, env)
		if err != nil || account != pro || channel != aistudio.ChannelBuild {
			t.Fatalf("服务账户 %q、通道 %q、错误 %v，期望借补充池的 %s 经 Build 服务", account, channel, err, pro)
		}
		env.configure(config.ExtraPoolModeShare, false, false, 1, 1)
		if got := listed(t, env); got != "" {
			t.Fatalf("关闭 EXTRA_POOL_DEFAULT_PAID 后默认地址不应列出，得到通道 %q", got)
		}
		before := len(env.upstream.called())
		_, err = env.generate(t, aistudio.PoolScopeNormal, modelID, 10*time.Second)
		var hinted *aistudio.ModelInOtherPoolError
		if !errors.Is(err, aistudio.ErrModelNotFound) || !errors.As(err, &hinted) || !strings.Contains(hinted.PublicHint(), "/pro") {
			t.Fatalf("关闭 EXTRA_POOL_DEFAULT_PAID 后 err = %v，期望 404 并提示改用 /pro", err)
		}
		if calls := env.upstream.called()[before:]; len(calls) != 0 {
			t.Fatalf("关闭 EXTRA_POOL_DEFAULT_PAID 后不应借补充池：%v", calls)
		}
	})

	t.Run("本路由只有 countTokens", func(t *testing.T) {
		env := setup(t, entry("countTokens"), entry("generateContent", "countTokens"), []string{"countTokens", "generateContent"}, false)
		var mu sync.Mutex
		var counted []string
		env.upstream.count = func(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
			lease, err := env.pool.AcquireFor(ctx, aistudio.AccountSelection{
				ModelID: request.Model, Method: "countTokens", Pool: aistudio.PoolScopeFromContext(ctx),
			})
			if err != nil {
				return aistudio.TokenCount{}, err
			}
			mu.Lock()
			counted = append(counted, lease.Account().ID)
			mu.Unlock()
			_ = lease.Release()
			return aistudio.TokenCount{InputTokens: 1}, nil
		}
		if got := listed(t, env); got != string(aistudio.ChannelPlayground) {
			t.Fatalf("默认地址的模型列表里通道 = %q，期望按补充池的 playground 列出", got)
		}
		if account, _, err := served(t, env); err != nil || account != pro {
			t.Fatalf("服务账户 %q、错误 %v，期望借补充池的 %s", account, err, pro)
		}
		ctx, cancel := context.WithTimeout(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal), 5*time.Second)
		defer cancel()
		if _, err := env.service.CountTokens(ctx, aistudio.TokenCountRequest{Model: modelID}); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(counted, []string{free}) {
			t.Fatalf("count_tokens 的账户 = %v，期望照常由本路由的 %s 计数", counted, free)
		}
	})

	t.Run("只有补充池的目录列出、谁都生成不了", func(t *testing.T) {
		env := setup(t, aistudio.Model{}, entry(), []string{}, false)
		if !env.pool.ModelServableIn(aistudio.PoolScopeExtra, modelID) || env.pool.ModelGenerationServableIn(aistudio.PoolScopeExtra, modelID) {
			t.Fatal("测试前提：补充池不限方法算能服务、按生成请求不能")
		}
		if got := listed(t, env); got != "" {
			t.Fatalf("默认地址不应列出谁都生成不了的模型，得到通道 %q", got)
		}
		_, err := env.generate(t, aistudio.PoolScopeNormal, modelID, 10*time.Second)
		var noServing *aistudio.NoServingAccountError
		if !errors.Is(err, aistudio.ErrModelNotFound) || errors.As(err, &noServing) {
			t.Fatalf("err = %v，期望按模型不存在（404）返回，不按“模型在列、此刻借不到”的 503", err)
		}
		if calls := env.upstream.called(); len(calls) != 0 {
			t.Fatalf("不应发往上游：%v", calls)
		}
	})
}

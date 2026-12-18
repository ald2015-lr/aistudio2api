package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 试用档（订阅不含此模型，见 plan_limits.go）在请求路径、启动与管理页的测试：这句 403 按“号 × 模型 × 通道”记住、不走阶梯冷却、
// 不进号池级判定、不计整号暂停与连续失败上限（只受每请求 8 个号的硬上限）；off 时照旧走阶梯、记录照记；带图 Omni 与带文件的请求不写记录；
// 成功清；重新登录、换认证文件、验证都不清，管理页清除 403 记录与清除试用档记录的接口清；启动播种与迁入播种；两项设置热更新

const planDeniedMessage = "Your Google AI subscription does not include access to this model."

// planService 返回带 403 无权限账户登记表的生成服务（Worker 都已就绪，每个账号同时只接一个请求）
func planService(t *testing.T, upstream aistudio.Service, accountIDs ...string) (*trackedService, *aistudio.AccountPool, *permissionDeniedRegistry) {
	t.Helper()
	service, pool := primaryBusyService(t, upstream, accountIDs...)
	return service, pool, withPermissionDenied(t, service)
}

// TestPlanLimitedDeniedMatcher 原文匹配：不分大小写、带不带句号都认；别的 403 不认
func TestPlanLimitedDeniedMatcher(t *testing.T) {
	for _, message := range []string{
		planDeniedMessage, "your google ai subscription does not include access to this model",
		"PERMISSION_DENIED: Your Google AI Subscription Does Not Include Access To This Model.",
	} {
		if !planLimitedDenied(message) {
			t.Errorf("应认出：%q", message)
		}
	}
	for _, message := range []string{"The caller does not have permission", "Your account must be verified (verify-account)", ""} {
		if planLimitedDenied(message) {
			t.Errorf("不应认出：%q", message)
		}
	}
}

// TestPlanDeniedLearnedNotLadder 这句 403（大小写、句号不同都算）：记住这一格（有把握的长记录），不写阶梯冷却、不写“账号冷却”，照常登记 403
// 无权限账户；同一请求换到付费号成功，之后的请求不再派给它
func TestPlanDeniedLearnedNotLadder(t *testing.T) {
	for index, message := range []string{planDeniedMessage, "your google ai subscription does not include access to this model"} {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, message: message}
			service, pool, registry := planService(t, upstream, forbiddenBad, forbiddenGood)
			preverifyRuntimeModelAccess(t, pool, forbiddenGood)
			for request := range 3 {
				if text, err, _ := runAccountRequest(t, service, fmt.Sprintf("req-plan-%d", request), ""); err != nil || text != "hello" {
					t.Fatalf("请求 %d：text=%q err=%v", request, text, err)
				}
			}
			if calls := upstream.called(); !slices.Equal(calls, []string{forbiddenBad, forbiddenGood, forbiddenGood, forbiddenGood}) {
				t.Fatalf("尝试 = %v，期望试用档号只被尝试一次", calls)
			}
			limit, ok := pool.PlanLimitsOf(forbiddenBad)[testRuntimeModel]
			if !ok || limit.Short || limit.Count != 1 {
				t.Fatalf("应记下有把握的长记录：%+v（%t）", limit, ok)
			}
			if _, _, cooling := modelCooldownUntil(t, pool, forbiddenBad, testRuntimeModel); cooling {
				t.Fatal("这句 403 不应写阶梯冷却")
			}
			if hasLogContaining(service.requests, "账号冷却", "类型=无权限") {
				t.Fatal("不应写无权限冷却日志")
			}
			if !hasLogContaining(service.requests, "账号订阅不含此模型", "模型="+testRuntimeModel, "通道=playground", "依据=有把握") {
				t.Fatalf("应写一行学到的日志：%v", serviceLogMessages(service.requests))
			}
			if entry, ok := permissionDeniedEntryOf(registry, forbiddenBad); !ok || len(entry.models) != 1 {
				t.Fatal("应照常登记 403 无权限账户")
			}
			if count := forbiddenEventCount(service.forbidden); count != 0 {
				t.Fatalf("不应计入整号暂停与阶梯档位：%d", count)
			}
		})
	}
}

// TestPlanDeniedNotSystemicNorFailureLimit 号池里 6 个号都回这句（之前没有任何成功）：不判号池级 403、全部记住，同一请求不计连续失败上限，
// 换到第 7 个付费号成功；9 个试用档号时到每请求 8 个号的硬上限按现在的方式以 403 结束，下一个请求跳过已记住的号
func TestPlanDeniedNotSystemicNorFailureLimit(t *testing.T) {
	denied := make(map[string]bool)
	var ids []string
	for index := range 6 {
		id := fmt.Sprintf("a-trial-%d@example.com", index)
		ids = append(ids, id)
		denied[id] = true
	}
	ids = append(ids, forbiddenGood)
	upstream := &forbiddenUpstream{denied: denied, message: planDeniedMessage}
	service, pool, registry := planService(t, upstream, ids...)
	if text, err, _ := runAccountRequest(t, service, "req-plan-many", ""); err != nil || text != "hello" {
		t.Fatalf("应换到付费号成功：text=%q err=%v calls=%v", text, err, upstream.called())
	}
	if calls := upstream.called(); len(calls) != 7 || calls[6] != forbiddenGood {
		t.Fatalf("尝试 = %v", calls)
	}
	for _, id := range ids[:6] {
		if _, ok := pool.PlanLimitsOf(id)[testRuntimeModel]; !ok {
			t.Fatalf("%s 应记住", id)
		}
		if _, ok := permissionDeniedEntryOf(registry, id); !ok {
			t.Fatalf("%s 的 403 登记不应被号池级判定撤销", id)
		}
	}
	if hasLogContaining(service.requests, "按号池级 403 处理") {
		t.Fatal("这句 403 不应判号池级")
	}

	var many []string
	manyDenied := make(map[string]bool)
	for index := range 9 {
		id := fmt.Sprintf("a-ceiling-%d@example.com", index)
		many = append(many, id)
		manyDenied[id] = true
	}
	upstream = &forbiddenUpstream{denied: manyDenied, message: planDeniedMessage}
	service, pool, _ = planService(t, upstream, append(many, forbiddenGood)...)
	_, err, _ := runAccountRequest(t, service, "req-plan-ceiling", "")
	var rpc *aistudio.RPCError
	if !errors.As(err, &rpc) || rpc.StatusCode != http.StatusForbidden || len(upstream.called()) != generateSwitchCeiling {
		t.Fatalf("到换号硬上限应按 403 结束：err=%v calls=%v", err, upstream.called())
	}
	if text, err, _ := runAccountRequest(t, service, "req-plan-ceiling-2", ""); err != nil || text != "hello" {
		t.Fatalf("下一个请求应跳过已记住的号：text=%q err=%v", text, err)
	}
	if calls := upstream.called(); len(calls) != generateSwitchCeiling+2 || calls[len(calls)-1] != forbiddenGood {
		t.Fatalf("尝试 = %v", calls)
	}
	_ = pool
}

// TestPlanDeniedNoForbiddenPause 同一个号 10 分钟内在 3 个模型上回这句：不触发整号 30 分钟暂停（能用的模型照常接）
func TestPlanDeniedNoForbiddenPause(t *testing.T) {
	upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, message: planDeniedMessage}
	service, pool, _ := planService(t, upstream, forbiddenBad)
	models := []string{"model-one", "model-two", "model-three"}
	catalog := make([]aistudio.Model, 0, len(models))
	for _, modelID := range models {
		catalog = append(catalog, aistudio.Model{ID: modelID, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}})
	}
	if err := pool.SetCatalog(forbiddenBad, aistudio.BenefitTierPro, catalog); err != nil {
		t.Fatal(err)
	}
	for index, modelID := range models {
		if _, err, _ := runModelRequest(t, service, fmt.Sprintf("req-plan-pause-%d", index), forbiddenBad, modelID); err == nil {
			t.Fatalf("模型 %s 应失败", modelID)
		}
		if _, ok := pool.PlanLimitsOf(forbiddenBad)[modelID]; !ok {
			t.Fatalf("模型 %s 应记住", modelID)
		}
	}
	if pool.AccountCoolingDown(forbiddenBad, "") || hasLogContaining(service.requests, "账号自动暂停") {
		t.Fatal("这句 403 不应触发整号暂停")
	}
}

// TestPlanDeniedOffModeKeepsLadder TRIAL_PLAN_MODE=off：这句 403 照旧走阶梯冷却（30 分钟）、照常计入；记录照记，日志标“未生效”，不挡
func TestPlanDeniedOffModeKeepsLadder(t *testing.T) {
	upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, message: planDeniedMessage}
	service, pool, _ := planService(t, upstream, forbiddenBad, forbiddenGood)
	preverifyRuntimeModelAccess(t, pool, forbiddenGood)
	service.forbidden.modelSucceeded(aistudio.PoolScopeAll, testRuntimeModel, time.Now())
	pool.SetPlanLimitMode(true)
	if text, err, _ := runAccountRequest(t, service, "req-plan-off", ""); err != nil || text != "hello" {
		t.Fatalf("text=%q err=%v", text, err)
	}
	until, reason, cooling := modelCooldownUntil(t, pool, forbiddenBad, testRuntimeModel)
	if !cooling || !planLadderCooldown(testRuntimeModel, aistudio.CooldownState{Until: until, Reason: reason}) {
		t.Fatalf("off 时应照旧写阶梯冷却：%v %q", cooling, reason)
	}
	assertCooldownAround(t, until, forbiddenModelFirstCooldown, "off 时第一次")
	if _, ok := pool.PlanLimitsOf(forbiddenBad)[testRuntimeModel]; !ok {
		t.Fatal("off 时记录照记")
	}
	if !hasLogContaining(service.requests, "账号订阅不含此模型", "未生效（TRIAL_PLAN_MODE=off）") {
		t.Fatalf("日志应标未生效：%v", serviceLogMessages(service.requests))
	}
	// 切回 learn：删掉有记录的格上这句 403 的阶梯冷却，立即按记录挡
	pool.SetPlanLimitMode(false)
	if dropped := service.dropPlanLadders(); dropped != 1 {
		t.Fatalf("切回 learn 应删掉 1 条阶梯冷却：%d", dropped)
	}
	if _, _, cooling := modelCooldownUntil(t, pool, forbiddenBad, testRuntimeModel); cooling {
		t.Fatal("阶梯冷却应已删掉")
	}
	before := len(upstream.called())
	if text, err, _ := runAccountRequest(t, service, "req-plan-learn", ""); err != nil || text != "hello" || upstream.called()[before] != forbiddenGood {
		t.Fatalf("切回 learn 后不应再派给试用档号：%v %v", err, upstream.called())
	}
}

// TestPlanOmniImageDeniedNoRecord 带图 Omni 遇到这句：照带图规则最多试 2 个号，不写试用档记录、不冷却（对外口径见 TestPlanOmniImageDeniedPublic）
func TestPlanOmniImageDeniedNoRecord(t *testing.T) {
	pngData, _, _ := omniTestImages(t)
	accounts := []string{"a-omni-plan@example.com", "b-omni-plan@example.com", "c-omni-plan@example.com"}
	upstream := &omniDeniedUpstream{hook: func(_ int, request aistudio.GenerateRequest) error {
		if aistudio.InteractionInlineImageCount(request.Contents) == 0 {
			return nil
		}
		return &aistudio.RPCError{Method: "CreateInteractionStream", StatusCode: http.StatusForbidden, Code: 7, Message: planDeniedMessage}
	}}
	service, pool, registry := omniDeniedService(t, upstream, accounts...)
	if _, err, _ := runOmniDriveRequest(t, service, omniImageRequest("req-plan-omni", pngData)); err == nil {
		t.Fatal("应失败")
	}
	if calls := upstream.snapshot(); len(calls) != 2 {
		t.Fatalf("带图请求最多试 2 个号：%+v", calls)
	}
	for _, id := range accounts {
		if len(pool.PlanLimitsOf(id)) != 0 {
			t.Fatalf("带图的这句 403 不应写记录：%s", id)
		}
	}
	assertNoAccountCooldown(t, pool)
	if entries := registry.list(); len(entries) != 0 {
		t.Fatalf("不应登记：%+v", entries)
	}
}

// planFileUpstream 为能把文件引用原样交给租约账号的 forbiddenUpstream（绑定文件的请求要经它）
type planFileUpstream struct {
	*forbiddenUpstream
}

func (upstream planFileUpstream) CopyFileReferencesToLease(
	_ context.Context, _ *aistudio.AccountLease, contents []aistudio.Content,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	return contents, aistudio.NewTemporaryFileCopiesForTest(nil), nil
}

// TestPlanFileBoundRequestNotLearned 带文件绑定的请求（只能用存文件那个号）：选号不挡、照旧发出，遇到这句不进新分支（不写、不续期记录）
func TestPlanFileBoundRequestNotLearned(t *testing.T) {
	upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, message: planDeniedMessage}
	service, pool, _ := planService(t, planFileUpstream{upstream}, forbiddenBad, forbiddenGood)
	now := time.Now().Add(-time.Hour)
	if _, err := pool.LearnPlanLimit(forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground, pool.ModelAccessGeneration(forbiddenBad), now, now); err != nil {
		t.Fatal(err)
	}
	if err := pool.BindResource("files/plan-bound", forbiddenBad); err != nil {
		t.Fatal(err)
	}
	request := aistudio.GenerateRequest{
		ID: "req-plan-file", Model: testRuntimeModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(service.lifecycle, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	go service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, time.Now(), request, "files/plan-bound", events, newGenerationDiagnostics(request, "未发送"))
	var err error
	for event := range events {
		if event.Kind == aistudio.EventError {
			err = event.Err
		}
	}
	if calls := upstream.called(); len(calls) == 0 || calls[0] != forbiddenBad {
		t.Fatalf("绑定文件的请求应照旧发给存文件的号：%v（%v）", calls, err)
	}
	if limit := pool.PlanLimitsOf(forbiddenBad)[testRuntimeModel]; limit.Count != 1 || !limit.LastAt.Equal(now.UTC()) {
		t.Fatalf("带文件的请求不应续期记录：%+v", limit)
	}
}

// TestPlanSuccessHookClears 这一格成功（租约晚于最近一次被拒）即清记录，写一行 INFO；没有记录时什么都不做
func TestPlanSuccessHookClears(t *testing.T) {
	service, pool, _ := planService(t, &forbiddenUpstream{denied: map[string]bool{}}, forbiddenBad)
	deniedAt := time.Now().Add(-time.Minute)
	if _, err := pool.LearnPlanLimit(forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground, pool.ModelAccessGeneration(forbiddenBad), deniedAt, deniedAt); err != nil {
		t.Fatal(err)
	}
	service.permissionDeniedSucceeded(forbiddenBad, testRuntimeModel, aistudio.ChannelBuild, time.Now())
	if len(pool.PlanLimitsOf(forbiddenBad)) != 1 {
		t.Fatal("另一通道的成功不应清")
	}
	service.permissionDeniedSucceeded(forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground, time.Now())
	if len(pool.PlanLimitsOf(forbiddenBad)) != 0 || !hasLogContaining(service.requests, "请求成功，清除试用档记录") {
		t.Fatalf("成功应清：%v", pool.PlanLimitsOf(forbiddenBad))
	}
}

// TestPlanClearPaths 第 1 问 A：重新登录、换认证文件、管理页验证都不清试用档记录；管理页“清除 403 记录”对这类条目同时清，别的条目的模型不动；
// 清除试用档记录的接口单个与批量清记录并删对应的 403 登记，没有账户时 400
func TestPlanClearPaths(t *testing.T) {
	trial, other := "a-plan-clear@example.com", "b-plan-clear@example.com"
	service, pool, registry := planService(t, &forbiddenUpstream{denied: map[string]bool{}}, trial, other)
	admin := &runtimeAdmin{pool: pool, service: service, requests: service.requests}
	learn := func(accountID string, modelID string) {
		t.Helper()
		now := time.Now().Add(-time.Minute)
		if _, err := pool.LearnPlanLimit(accountID, modelID, aistudio.ChannelPlayground, pool.ModelAccessGeneration(accountID), now, now); err != nil {
			t.Fatal(err)
		}
		registry.record(accountID, modelID, aistudio.ChannelPlayground, planDeniedMessage, "", now)
	}
	learn(trial, testRuntimeModel)
	learn(other, testRuntimeModel)
	registry.record(trial, "model-generic", aistudio.ChannelPlayground, "The caller does not have permission", "", time.Now())
	service.forgetPermissionDenied(trial, "认证文件已更新")
	service.clearPermissionDeniedState(trial, "账户验证")
	if len(pool.PlanLimitsOf(trial)) != 1 {
		t.Fatal("重新登录、换认证文件、验证都不应清试用档记录")
	}
	learn(trial, testRuntimeModel)
	registry.record(trial, "model-generic", aistudio.ChannelPlayground, "The caller does not have permission", "", time.Now())
	if _, err := admin.ClearPermissionDenied(context.Background(), api.PermissionDeniedClearInput{AccountIDs: []string{trial}}); err != nil {
		t.Fatal(err)
	}
	if len(pool.PlanLimitsOf(trial)) != 0 || len(pool.PlanLimitsOf(other)) != 1 {
		t.Fatal("清除 403 记录应同时清这类条目的试用档记录，只清指定账户")
	}
	var operation *adminOperationError
	if _, err := admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{}); !errors.As(err, &operation) || operation.status != http.StatusBadRequest {
		t.Fatalf("没有账户时应 400：%v", err)
	}
	result, err := admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{AccountIDs: []string{" B-Plan-Clear@example.com "}})
	if err != nil || result.Cleared != 1 || result.Records != 1 || len(pool.PlanLimitsOf(other)) != 0 {
		t.Fatalf("单个清除 = %+v（%v）", result, err)
	}
	if _, ok := permissionDeniedEntryOf(registry, other); ok {
		t.Fatal("清除试用档记录应连同对应的 403 登记")
	}
	learn(trial, testRuntimeModel)
	learn(other, testRuntimeModel)
	result, err = admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{All: true})
	if err != nil || result.Cleared != 2 || len(pool.PlanLimitsOf(trial))+len(pool.PlanLimitsOf(other)) != 0 {
		t.Fatalf("批量清除 = %+v（%v）", result, err)
	}
}

// planRegistryFile 写 403 登记文件（启动播种的输入）
func planRegistryFile(t *testing.T, root string, accounts map[string]map[string]map[string]any) {
	t.Helper()
	file := map[string]any{"accounts": map[string]any{}}
	for accountID, models := range accounts {
		file["accounts"].(map[string]any)[accountID] = map[string]any{"models": models}
	}
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, permissionDeniedFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// planRegistryItem 返回 403 登记里一个模型的条目
func planRegistryItem(channels []string, first, last time.Time, count int, message string) map[string]any {
	return map[string]any{"channels": channels, "first_at": first.UTC(), "last_at": last.UTC(), "count": count, "message": message}
}

// planRuntimeFile 写账户的运行态（权益、冷却、成功记录、清除时间）
func planRuntimeFile(t *testing.T, directory string, value map[string]any) {
	t.Helper()
	value["benefit_tier"] = int(aistudio.BenefitTierPro)
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "runtime-state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestPlanSeedAtStartup 启动播种（D8 定案的形状）：3 个 Pro 号在 neon 上的登记写 7 天记录、删掉 Playground 上这句 403 的阶梯冷却（Build 没有登记的不动，
// 别的 403 原文的冷却不动）；3-pro-image 的登记写记录，只被拒 1 次、起点以后成功过的只挡 1 小时；清除时间晚于最近一次被拒的不补；
// 重启（再装配一次）记录还在、结果一样
func TestPlanSeedAtStartup(t *testing.T) {
	clearAppConfigEnv(t)
	now := time.Now()
	root := filepath.Join(t.TempDir(), "auth")
	neon, image := "gemini-4-neon", "gemini-3-pro-image"
	ids := []string{"p1-seed@example.com", "p2-seed@example.com", "p3-seed@example.com", "p4-seed@example.com", "p5-seed@example.com", "p6-seed@example.com", "p7-seed@example.com"}
	directories := make(map[string]string, len(ids))
	for _, id := range ids {
		directories[id] = writeEnableTestAccount(t, root, id, true)
	}
	ladder := forbiddenModelReasonPrefix + planDeniedMessage
	planRuntimeFile(t, directories[ids[0]], map[string]any{"cooldowns": map[string]any{
		neon: map[string]any{"until": now.Add(5 * time.Hour).UTC(), "reason": ladder}, "build:" + neon: map[string]any{"until": now.Add(5 * time.Hour).UTC(), "reason": ladder},
	}})
	planRuntimeFile(t, directories[ids[1]], map[string]any{"cooldowns": map[string]any{
		neon: map[string]any{"until": now.Add(5 * time.Hour).UTC(), "reason": forbiddenModelReasonPrefix + "The caller does not have permission"},
	}})
	planRuntimeFile(t, directories[ids[2]], map[string]any{"plan_cleared_at": now.Add(-30 * time.Minute).UTC()})
	planRuntimeFile(t, directories[ids[4]], map[string]any{"model_access": map[string]any{
		image: map[string]any{"state": "verified", "checked_at": now.Add(-3 * time.Hour).UTC()},
	}})
	entries := map[string]map[string]map[string]any{}
	for index, id := range ids[:3] {
		entries[id] = map[string]map[string]any{neon: planRegistryItem([]string{"playground"}, now.Add(-time.Duration(20+index)*time.Hour), now.Add(-time.Hour), 5, planDeniedMessage)}
	}
	for index, id := range []string{ids[3], ids[5], ids[6]} {
		entries[id] = map[string]map[string]any{image: planRegistryItem([]string{"playground"}, now.Add(-time.Duration(48+index)*time.Hour), now.Add(-2*time.Hour), 3, planDeniedMessage)}
	}
	entries[ids[4]] = map[string]map[string]any{image: planRegistryItem([]string{"playground"}, now.Add(-time.Hour), now.Add(-time.Hour), 1, planDeniedMessage)}
	planRegistryFile(t, root, entries)

	start := func() (*trackedService, *requestRegistry, func()) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		requests := newRequestRegistry(ctx)
		cfg := config.Default()
		cfg.AuthStates = root
		cfg.WAABackend = config.WAABackendGo
		lifecycle, stop := context.WithCancel(ctx)
		useTempCatalogCacheDir(t)
		service, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
		if err != nil {
			t.Fatal(err)
		}
		return service, requests, func() {
			admin.pool.WaitBackground()
			stop()
			if err := closeRuntime(); err != nil {
				t.Error(err)
			}
			cancel()
		}
	}
	service, requests, stop := start()
	pool := service.pool
	for _, id := range ids[:2] {
		limit, ok := pool.PlanLimitsOf(id)[neon]
		if !ok || limit.Short || limit.Recheck || limit.Source != aistudio.PlanSourceSeed {
			t.Fatalf("%s 的 neon 应写 7 天记录：%+v（%t）", id, limit, ok)
		}
	}
	if len(pool.PlanLimitsOf(ids[2])) != 0 {
		t.Fatal("清除时间晚于最近一次被拒的不应补")
	}
	status, _ := pool.StatusOf(ids[0])
	if _, kept := status.Cooldowns[neon]; kept {
		t.Fatal("登记里的通道上这句 403 的阶梯冷却应删")
	}
	if _, kept := status.Cooldowns["build:"+neon]; !kept {
		t.Fatal("登记里没有的 Build 通道的冷却不应动")
	}
	if status, _ := pool.StatusOf(ids[1]); status.Cooldowns[neon].Until.IsZero() {
		t.Fatal("别的 403 原文的冷却不应删")
	}
	if limit := pool.PlanLimitsOf(ids[3])[image]; limit.Short || limit.Count != 3 {
		t.Fatalf("3-pro-image 应写长记录：%+v", limit)
	}
	if limit := pool.PlanLimitsOf(ids[4])[image]; !limit.Short {
		t.Fatalf("只被拒 1 次、起点以后成功过的只挡 1 小时：%+v", limit)
	}
	if !hasLogContaining(requests, "启动时从 403 登记补种试用档记录", "新写=6", "删掉阶梯冷却=1") {
		t.Fatalf("应写一行汇总：%v", serviceLogMessages(requests))
	}
	before := make(map[string]map[string]aistudio.PlanLimit, len(ids))
	for _, id := range ids {
		before[id] = pool.PlanLimitsOf(id)
	}
	stop()

	service, requests, stop = start()
	defer stop()
	for _, id := range ids {
		if got := service.pool.PlanLimitsOf(id); !planLimitsSame(got, before[id]) {
			t.Fatalf("重启后 %s 的记录 = %v，期望 %v", id, got, before[id])
		}
	}
	if hasLogContaining(requests, "启动时从 403 登记补种试用档记录") {
		t.Fatal("第二次启动结果应一样，没有新写")
	}
	// 迁入播种只补指定的账户
	if _, err := service.pool.ClearPlanLimits(ids[0], nil, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := service.pool.ClearPlanLimits(ids[1], nil, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if counts := service.seedPlanLimits(time.Now(), ids[0]); counts.written != 1 || len(service.pool.PlanLimitsOf(ids[1])) != 0 {
		t.Fatalf("迁入播种 = %+v", counts)
	}
}

// planLimitsSame 按时间相等比较两份记录
func planLimitsSame(left, right map[string]aistudio.PlanLimit) bool {
	if len(left) != len(right) {
		return false
	}
	for key, limit := range left {
		other, ok := right[key]
		if !ok || !limit.LastAt.Equal(other.LastAt) || !limit.FirstAt.Equal(other.FirstAt) || !limit.Until.Equal(other.Until) ||
			limit.Short != other.Short || limit.Recheck != other.Recheck || limit.Count != other.Count {
			return false
		}
	}
	return true
}

// clearTrialPlanConfigEnv 清掉会覆盖 .env 的进程环境变量
func clearTrialPlanConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"TRIAL_PLAN_MODE", "TRIAL_PLAN_RECHECK_DAYS"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

// TestTrialPlanSettingsHotReload 两项设置保存后立即生效（不要求重启生成服务）：切 off 不按记录挡；切回 learn 删掉有记录的格上这句 403 的阶梯冷却；
// 改复查天数；各写一行设置日志，没变时不写；auto 与超出范围返回 400；读取总是返回两项
func TestTrialPlanSettingsHotReload(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	clearOverloadConfigEnv(t)
	clearQuotaProbeConfigEnv(t)
	clearTrialPlanConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := overloadEnvService(t, &overloadTransport{}, overloadIntegrationParams(), 0, 0, switchTestIDs(2)...)
	cfg := config.Default()
	cfg.OverloadRetry, cfg.OverloadPause = 0, 0
	manager := overloadHotManager(t, ctx, env, cfg)
	requests := env.service.requests
	pool := env.pool
	accountID := switchTestIDs(2)[0]
	now := time.Now().Add(-time.Minute)
	if _, err := pool.LearnPlanLimit(accountID, testRuntimeModel, aistudio.ChannelPlayground, pool.ModelAccessGeneration(accountID), now, now); err != nil {
		t.Fatal(err)
	}
	value := runtimeConfigDTO(cfg)
	if value.TrialPlanMode != nil || value.TrialPlanRecheckDays != nil {
		t.Fatalf("都是默认值时读取不返回这两项（与加入之前逐字节相同）：%v %v", value.TrialPlanMode, value.TrialPlanRecheckDays)
	}
	save := func(mode string, days int) {
		t.Helper()
		value.TrialPlanMode, value.TrialPlanRecheckDays = &mode, &days
		updated, err := manager.UpdateRuntimeConfig(ctx, value)
		if err != nil {
			t.Fatal(err)
		}
		if updated.ServiceRestartRequired {
			t.Fatal("试用档设置热更新后不应要求重启生成服务")
		}
	}
	save("off", 7)
	if pool.PlanLimitsActive() || !hasLogContaining(requests, "试用档设置已更新并立即生效 | TRIAL_PLAN_MODE=off | TRIAL_PLAN_RECHECK_DAYS=7") {
		t.Fatalf("切 off 应立即生效并写一行：%v", serviceLogMessages(requests))
	}
	if !pool.AccountChannelAvailable(accountID, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}) {
		t.Fatal("off 时不应按记录挡")
	}
	if err := pool.MarkCooldownIfGeneration(accountID, testRuntimeModel, pool.ModelAccessGeneration(accountID), time.Now(), time.Now().Add(time.Hour), forbiddenModelReasonPrefix+planDeniedMessage); err != nil {
		t.Fatal(err)
	}
	save("learn", 30)
	if !pool.PlanLimitsActive() || !hasLogContaining(requests, "TRIAL_PLAN_MODE=learn | TRIAL_PLAN_RECHECK_DAYS=30 | 删掉有试用档记录的阶梯冷却=1") {
		t.Fatalf("切回 learn 应删阶梯冷却并写一行：%v", serviceLogMessages(requests))
	}
	if pool.AccountChannelAvailable(accountID, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}) {
		t.Fatal("切回 learn 应立即按记录挡")
	}
	if manager.current.config.TrialPlanRecheckDays != 30 {
		t.Fatalf("生效配置 = %d", manager.current.config.TrialPlanRecheckDays)
	}
	before := countLogsContaining(requests, "试用档设置已更新")
	value.MinOutputTokens++
	if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
	if countLogsContaining(requests, "试用档设置已更新") != before {
		t.Fatal("试用档设置没变时不应写设置日志")
	}
	for _, bad := range []struct {
		mode string
		days int
	}{{"auto", 7}, {"paid", 7}, {"learn", 91}, {"learn", -1}} {
		mode, days := bad.mode, bad.days
		value.TrialPlanMode, value.TrialPlanRecheckDays = &mode, &days
		_, err := manager.UpdateRuntimeConfig(ctx, value)
		var invalid *adminOperationError
		if !errors.As(err, &invalid) || invalid.status != http.StatusBadRequest {
			t.Fatalf("%q、%d 应返回 400：%v", mode, days, err)
		}
	}
	saved, err := config.Load(manager.configPath)
	if err != nil || saved.TrialPlanMode != "learn" || saved.TrialPlanRecheckDays != 30 {
		t.Fatalf(".env = %q、%d（%v）", saved.TrialPlanMode, saved.TrialPlanRecheckDays, err)
	}
	if read := runtimeConfigDTO(saved); read.TrialPlanMode != nil || read.TrialPlanRecheckDays == nil || *read.TrialPlanRecheckDays != 30 {
		t.Fatalf("与默认值不同的一项应返回：%v %v", read.TrialPlanMode, read.TrialPlanRecheckDays)
	}
	if strings.Contains(strings.Join(serviceLogMessages(requests), "\n"), "@example.com") {
		t.Fatal("设置日志不应带账户")
	}
}

// planDeniedError 返回生成本身的“订阅不含此模型”403
func planDeniedError() error {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7, Message: planDeniedMessage}
}

// TestPlanLateDeniedNotReseeded 迟到的 403（租约取得之后清除过，或权益已变）：learn 时不写记录、也不登记，重启播种不会把这一格种回来；
// off 时登记照写（与改动前相同），清除时间推到登记时刻，播种同样不种回
func TestPlanLateDeniedNotReseeded(t *testing.T) {
	ultraCatalog := []aistudio.Model{{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
	for _, scenario := range []struct {
		name string
		off  bool
		// change 在租约取得之后清除记录或改权益
		change func(t *testing.T, admin *runtimeAdmin, pool *aistudio.AccountPool)
	}{
		{name: "清除", change: func(t *testing.T, admin *runtimeAdmin, _ *aistudio.AccountPool) {
			if result, err := admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{AccountIDs: []string{forbiddenBad}}); err != nil || result.Records != 1 {
				t.Fatalf("清除 = %+v %v", result, err)
			}
		}},
		{name: "权益变化", change: func(t *testing.T, _ *runtimeAdmin, pool *aistudio.AccountPool) {
			if err := pool.SetCatalog(forbiddenBad, aistudio.BenefitTierUltra, ultraCatalog); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "off 清除", off: true, change: func(t *testing.T, admin *runtimeAdmin, _ *aistudio.AccountPool) {
			if result, err := admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{AccountIDs: []string{forbiddenBad}}); err != nil || result.Records != 1 {
				t.Fatalf("清除 = %+v %v", result, err)
			}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			service, pool, registry := planService(t, &forbiddenUpstream{denied: map[string]bool{}}, forbiddenBad)
			admin := &runtimeAdmin{pool: pool, service: service, requests: service.requests}
			pool.SetPlanLimitMode(scenario.off)
			if scenario.name != "权益变化" {
				before := time.Now().Add(-time.Minute)
				if _, err := pool.LearnPlanLimit(forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground, pool.ModelAccessGeneration(forbiddenBad), before, before); err != nil {
					t.Fatal(err)
				}
				registry.record(forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground, planDeniedMessage, "", before)
			}
			// 在途租约（例如复查、暂挡到期后的重试）：清除或权益变化之前取得
			lease, err := pool.AcquireFor(context.Background(), aistudio.AccountSelection{ModelID: testRuntimeModel, AccountID: forbiddenBad})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
			scenario.change(t, admin, pool)
			time.Sleep(time.Millisecond)
			denied := func() *permissionDeniedRequest { return nil }
			if scenario.off {
				service.applyModelDenied(context.Background(), lease, "req-plan-late", forbiddenBad, forbiddenBad, testRuntimeModel,
					aistudio.PoolScopeAll, planDeniedError(), planDeniedError(), denied, nil)
			} else {
				service.applyPlanLimited(lease, forbiddenBad, forbiddenBad, testRuntimeModel, planDeniedError(), denied, nil)
			}
			_ = lease.Release()
			if len(pool.PlanLimitsOf(forbiddenBad)) != 0 || !hasLogContaining(service.requests, "账号订阅不含此模型，未写记录") {
				t.Fatalf("迟到的 403 不应写记录：%v", pool.PlanLimitsOf(forbiddenBad))
			}
			if _, listed := permissionDeniedEntryOf(registry, forbiddenBad); listed != scenario.off {
				t.Fatalf("登记 = %t，期望 learn 不登记、off 照旧登记", listed)
			}
			if counts := service.seedPlanLimits(time.Now()); counts.written != 0 || len(pool.PlanLimitsOf(forbiddenBad)) != 0 {
				t.Fatalf("重启播种不应把迟到的 403 种回：%+v %v", counts, pool.PlanLimitsOf(forbiddenBad))
			}
		})
	}
}

// TestPlanDropSystemicByMode 号池级 403 判定成立后撤销登记：learn 时订阅不含此模型的条目保留（它不参与判定），别的 403 照常撤销；
// TRIAL_PLAN_MODE=off 时这句照旧参与判定、与改动前一样撤销（6 个号都回这句时判定成立，登记全部撤销，与通用 403 相同）
func TestPlanDropSystemicByMode(t *testing.T) {
	for _, off := range []bool{false, true} {
		_, pool, registry := planService(t, &forbiddenUpstream{denied: map[string]bool{}}, forbiddenBad, forbiddenGood)
		pool.SetPlanLimitMode(off)
		since := time.Now().Add(-time.Minute)
		registry.record(forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground, planDeniedMessage, "", time.Now())
		registry.record(forbiddenGood, testRuntimeModel, aistudio.ChannelPlayground, "The caller does not have permission", "", time.Now())
		dropped := registry.dropSystemic(pool, aistudio.PoolScopeAll, testRuntimeModel, since)
		_, kept := permissionDeniedEntryOf(registry, forbiddenBad)
		if off && (dropped != 2 || kept) || !off && (dropped != 1 || !kept) {
			t.Fatalf("off=%t：撤销=%d、试用档条目保留=%t", off, dropped, kept)
		}
	}
	for _, message := range []string{planDeniedMessage, "The caller does not have permission"} {
		denied := make(map[string]bool)
		var ids []string
		for index := range 6 {
			id := fmt.Sprintf("a-plan-off-sys-%d@example.com", index)
			ids = append(ids, id)
			denied[id] = true
		}
		upstream := &forbiddenUpstream{denied: denied, message: message}
		service, pool, registry := planService(t, upstream, append(ids, forbiddenGood)...)
		pool.SetPlanLimitMode(true)
		_, _, _ = runAccountRequest(t, service, "req-plan-off-systemic", "")
		if !hasLogContaining(service.requests, "按号池级 403 处理") {
			t.Fatalf("%q：off 时应照旧判号池级", message)
		}
		for _, id := range ids {
			if _, ok := permissionDeniedEntryOf(registry, id); ok {
				t.Fatalf("%q：off 时号池级判定成立后 %s 的登记应与改动前一样撤销", message, id)
			}
		}
	}
}

// TestPlanStartupOffMode .env 里 TRIAL_PLAN_MODE=off、TRIAL_PLAN_RECHECK_DAYS=30 启动：账户池按 off（不按记录挡），启动播种照写记录、
// 不删阶梯冷却，长记录按 30 天写
func TestPlanStartupOffMode(t *testing.T) {
	clearAppConfigEnv(t)
	now := time.Now()
	root := filepath.Join(t.TempDir(), "auth")
	neon := "gemini-4-neon"
	ids := []string{"p1-off-start@example.com", "p2-off-start@example.com", "p3-off-start@example.com"}
	directories := make(map[string]string, len(ids))
	for _, id := range ids {
		directories[id] = writeEnableTestAccount(t, root, id, true)
	}
	planRuntimeFile(t, directories[ids[0]], map[string]any{"cooldowns": map[string]any{
		neon: map[string]any{"until": now.Add(5 * time.Hour).UTC(), "reason": forbiddenModelReasonPrefix + planDeniedMessage},
	}})
	entries := map[string]map[string]map[string]any{}
	for index, id := range ids {
		entries[id] = map[string]map[string]any{neon: planRegistryItem([]string{"playground"}, now.Add(-time.Duration(20+index)*time.Hour), now.Add(-time.Hour), 5, planDeniedMessage)}
	}
	planRegistryFile(t, root, entries)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	cfg.TrialPlanMode = config.TrialPlanModeOff
	cfg.TrialPlanRecheckDays = 30
	lifecycle, stop := context.WithCancel(ctx)
	useTempCatalogCacheDir(t)
	service, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		admin.pool.WaitBackground()
		stop()
		if err := closeRuntime(); err != nil {
			t.Error(err)
		}
	}()
	pool := service.pool
	if pool.PlanLimitsActive() {
		t.Fatal("off 启动后不应按记录挡")
	}
	if status, _ := pool.StatusOf(ids[0]); status.Cooldowns[neon].Until.IsZero() {
		t.Fatal("off 启动播种不应删阶梯冷却")
	}
	for _, id := range ids {
		limit, ok := pool.PlanLimitsOf(id)[neon]
		if want := now.Add(-time.Hour).Add(30 * 24 * time.Hour); !ok || limit.Short || limit.Until.Sub(want).Abs() > time.Second {
			t.Fatalf("%s 的记录应照写、按 30 天：%+v（%t），期望到 %v", id, limit, ok, want)
		}
	}
}

// TestPlanSeedOnClusterImport 集群迁入的号同样播种（applyImportedAccount）：迁入账户 403 登记里这句原文的条目写成试用档记录、登记通道上
// 这句 403 的阶梯冷却删掉；迁入方本来就有登记、不是这次迁入的账户不动（那是启动播种的事）
func TestPlanSeedOnClusterImport(t *testing.T) {
	moved, resident := "x-plan-import@example.com", "y-plan-import@example.com"
	source, _ := bundleTestAdmin(t, moved, resident)
	identity, ok := source.pool.LoginIdentity(moved)
	if !ok || identity == "" {
		t.Fatal("测试账户没有登录签名")
	}
	now := time.Now()
	source.service.permissionDenied.record(moved, bundleTestModel, bundleTestChannel, planDeniedMessage, identity, now.Add(-time.Hour))
	exported, err := source.exportAccountRegistries(moved, now)
	if err != nil {
		t.Fatal(err)
	}
	data, err := encodeAccountRegistries(exported)
	if err != nil {
		t.Fatal(err)
	}

	target, _ := bundleTestAdmin(t, moved, resident)
	ladder := forbiddenModelReasonPrefix + planDeniedMessage
	for _, id := range []string{moved, resident} {
		if err := target.pool.MarkCooldownIfGeneration(id, bundleTestModel, target.pool.ModelAccessGeneration(id), now, now.Add(5*time.Hour), ladder); err != nil {
			t.Fatal(err)
		}
	}
	target.service.permissionDenied.record(resident, bundleTestModel, bundleTestChannel, planDeniedMessage, identity, now.Add(-time.Hour))
	decoded, err := decodeAccountRegistries(data)
	if err != nil {
		t.Fatal(err)
	}
	imported, err := target.importAccountRegistries(moved, decoded, now)
	if err != nil {
		t.Fatal(err)
	}
	if applied := target.applyImportedAccount(moved, imported, now); applied.Relogin {
		t.Fatalf("不应按换了登录处理：%+v", applied)
	}
	if limit, ok := target.pool.PlanLimitsOf(moved)[bundleTestModel]; !ok || limit.Source != aistudio.PlanSourceSeed {
		t.Fatalf("迁入的号应补种试用档记录：%+v（%t）", limit, ok)
	}
	if _, cooling := testStatus(t, target.pool, moved).Cooldowns[bundleTestModel]; cooling {
		t.Fatal("迁入的号登记通道上这句 403 的阶梯冷却应删")
	}
	if len(target.pool.PlanLimitsOf(resident)) != 0 {
		t.Fatal("不是这次迁入的账户不应补种")
	}
	if _, cooling := testStatus(t, target.pool, resident).Cooldowns[bundleTestModel]; !cooling {
		t.Fatal("不是这次迁入的账户的冷却不应动")
	}
	if !hasLogContaining(target.requests, "迁入时从 403 登记补种试用档记录", "新写=1") {
		t.Fatalf("应写一行迁入播种的汇总：%v", serviceLogMessages(target.requests))
	}
}

// TestPlanContinuationNoForbiddenPause 续写换号后新账号一个字都没有就以这句 403 结束（首事件错误的规则）：同一个号在 3 个模型上都这样，
// 不计入整号暂停（不写“账号自动暂停”、不记多模型 403 计数），按号 × 模型写试用档记录
func TestPlanContinuationNoForbiddenPause(t *testing.T) {
	service, pool, _ := planService(t, &forbiddenUpstream{denied: map[string]bool{}}, forbiddenBad)
	models := []string{"model-one", "model-two", "model-three"}
	catalog := make([]aistudio.Model, 0, len(models))
	for _, modelID := range models {
		catalog = append(catalog, aistudio.Model{ID: modelID, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}})
	}
	if err := pool.SetCatalog(forbiddenBad, aistudio.BenefitTierPro, catalog); err != nil {
		t.Fatal(err)
	}
	for index, modelID := range models {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		lease, err := pool.AcquireFor(ctx, aistudio.AccountSelection{ModelID: modelID, Method: "generateContent", AccountID: forbiddenBad})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		service.continuationFailureState(continuationAttempt{
			requestID: fmt.Sprintf("req-plan-cont-%d", index), accountLabel: forbiddenBad, modelID: modelID, lease: lease,
			ctx: context.Background(), scope: aistudio.PoolScopeAll, deniedRequest: func() *permissionDeniedRequest { return nil },
		}, 2, planDeniedError(), true)
		_ = lease.Release()
		if _, ok := pool.PlanLimitsOf(forbiddenBad)[modelID]; !ok {
			t.Fatalf("模型 %s 应写试用档记录", modelID)
		}
	}
	if count := forbiddenEventCount(service.forbidden); count != 0 {
		t.Fatalf("不应计入整号暂停的多模型 403 计数：%d", count)
	}
	if pool.AccountCoolingDown(forbiddenBad, "") || hasLogContaining(service.requests, "账号自动暂停") {
		t.Fatal("这句 403 不应触发整号暂停")
	}
}

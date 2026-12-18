package aistudio

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// 第 1b 步：模型在这个入口只剩试用档号（订阅不含此模型，见 plan_limits.go）时的对外原因与判断：只有试用档、或只有它与权益不符时按
// 新原因 404；模型列表与选号闸门同口径（只看不带文件绑定的 generateContent，CountTokens 等不影响）；ModelPlanLimitedIn 供 MODEL_FALLBACKS
// 与默认地址借用补充池时用；TRIAL_PLAN_MODE=off 时与改动前相同

// planNeonPublicMessage 为 gemini-4-neon 只剩试用档号时的对外说明（设计第五节第 3 小节）
const planNeonPublicMessage = "models/gemini-4-neon is not available to the accounts in this pool: no account in this pool is on a Google AI plan " +
	"that includes this model. Call ListModels to see the list of available models."

// TestPlanUnlistedReason 原因与错误：只有试用档、或只有它与权益不符时写试用档（PlanOnly），与方法不符、通道不支持混在一起时为通用说法，
// 其余单一原因不变；只剩试用档的不在列错误按 404 NOT_FOUND、不带 Retry-After，PlanLimited 为真；在列时不算；MarkPlanLimited 只改不在列的
func TestPlanUnlistedReason(t *testing.T) {
	const generic = "no account in this pool can serve this model with its subscription tier and the enabled upstream channels"
	for _, test := range []struct {
		report NoCandidateReport
		want   string
		plan   bool
	}{
		{report: NoCandidateReport{Listed: 3, PlanLimited: 3}, want: planLimitedUnlistedReason, plan: true},
		{report: NoCandidateReport{Listed: 4, Tier: 1, PlanLimited: 3}, want: planLimitedUnlistedReason, plan: true},
		{report: NoCandidateReport{Listed: 5, Disabled: 1, NotReady: 1, PlanLimited: 3}, want: planLimitedUnlistedReason, plan: true},
		{report: NoCandidateReport{Listed: 4, Method: 1, PlanLimited: 3}, want: generic},
		{report: NoCandidateReport{Listed: 4, Unsupported: 1, PlanLimited: 3, EnabledChannels: []string{"playground"}}, want: generic},
		{report: NoCandidateReport{Listed: 5, Tier: 1, Method: 1, PlanLimited: 3}, want: generic},
		{report: NoCandidateReport{Listed: 3, Tier: 3}, want: "no account in this pool has a subscription tier that allows this model"},
		{report: NoCandidateReport{Listed: 2, Method: 2}, want: "no account in this pool supports generating content with this model"},
		{report: NoCandidateReport{Listed: 2, Unsupported: 2, EnabledChannels: []string{"build"}}, want: "the enabled upstream channels (build) cannot serve this model"},
		{report: NoCandidateReport{}, want: "no account in this pool lists this model in its catalog"},
	} {
		if got := test.report.UnlistedReason(); got != test.want || test.report.PlanOnly() != test.plan {
			t.Errorf("UnlistedReason(%+v) = %q（PlanOnly %t），期望 %q（%t）", test.report, got, test.report.PlanOnly(), test.want, test.plan)
		}
	}

	now := time.Now()
	report := NoCandidateReport{Model: "models/gemini-4-neon", Listed: 3, Tier: 1, PlanLimited: 2}
	plan := NewNoServingAccountError(report, now)
	if !plan.PlanLimited || plan.Listed || !errors.Is(plan, ErrNoEligibleAccount) || plan.HTTPStatus() != http.StatusNotFound ||
		plan.RPCStatus() != "NOT_FOUND" || !plan.RetryAt().IsZero() || plan.PublicMessage() != planNeonPublicMessage ||
		!strings.Contains(plan.Error(), "试用档") || strings.Contains(plan.PublicMessage(), "试用档") {
		t.Fatalf("只剩试用档：%+v %q %q", plan, plan.PublicMessage(), plan.Error())
	}
	if NoCandidateFailure(plan) {
		t.Fatal("整理过的错误不应再算没有候选")
	}
	listed := NewNoServingAccountError(NoCandidateReport{Model: "gemini-4-neon", Listed: 3, Servable: 1, PlanLimited: 2, ModelListed: true}, now)
	if listed.PlanLimited || !listed.Listed || listed.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("模型在列时不算只剩试用档：%+v", listed)
	}
	listed.MarkPlanLimited("补充池")
	if listed.PlanLimited || listed.Reason != "" || strings.Contains(listed.Summary, "补充池") {
		t.Fatalf("在列的错误不应被 MarkPlanLimited 改动：%+v", listed)
	}
	tier := NewNoServingAccountError(NoCandidateReport{Model: "gemini-4-neon", Listed: 3, Tier: 3}, now)
	if tier.PlanLimited || tier.Reason != "no account in this pool has a subscription tier that allows this model" {
		t.Fatalf("只有权益不符：%+v", tier)
	}
	tier.MarkPlanLimited("补充池=只因试用档接不了")
	if !tier.PlanLimited || tier.PublicMessage() != planNeonPublicMessage || !strings.HasSuffix(tier.Summary, " | 补充池=只因试用档接不了") {
		t.Fatalf("MarkPlanLimited：%+v %q", tier, tier.PublicMessage())
	}
}

// planNoServingPool 建一个开着 Pro 号池的账户池：trials 为 Pro 试用档号（neon 上有长记录），paid 为 Pro 付费号（没有记录），free 为 Free 号
// （neon 只限 Pro、Ultra 订阅 [3,4]）；ultras 为 Ultra 试用档号。目录：neon（generateContent 与 countTokens）与 flash（generateContent）
func planNoServingPool(t *testing.T, trials, paid, free, ultras []string) *AccountPool {
	t.Helper()
	tiers := make(map[string]BenefitTier)
	for _, id := range trials {
		tiers[id] = BenefitTierPro
	}
	for _, id := range paid {
		tiers[id] = BenefitTierPro
	}
	for _, id := range free {
		tiers[id] = BenefitTierFree
	}
	for _, id := range ultras {
		tiers[id] = BenefitTierUltra
	}
	neon := tierModel(planNeon, 3, 4)
	neon.Methods = []string{"generateContent", "countTokens"}
	pool := tierPool(t, tiers, func(BenefitTier) []Model { return []Model{neon, tierModel(planFlash)} })
	pool.SetPoolRules(false, true)
	now := time.Now()
	for _, id := range append(slices.Clone(trials), ultras...) {
		planLearn(t, pool, id, planNeon, ChannelPlayground, now)
	}
	return pool
}

// TestPlanNoCandidateReportPlanOnly /pro、/ultra 与不限号池：neon 只剩试用档号时不列出（flash 照列），核对按试用档（只有它，或它与 Free 的
// 权益不符）写原因；CountTokens 的核对不计试用档（模型列表只看 generateContent）；有一个付费号时照常列出；off 时与没有记录相同
func TestPlanNoCandidateReportPlanOnly(t *testing.T) {
	trials := []string{"plan-ns-t1@example.com", "plan-ns-t2@example.com"}
	ultra := "plan-ns-u1@example.com"
	free := "plan-ns-free@example.com"
	pool := planNoServingPool(t, trials, nil, []string{free}, []string{ultra})
	catalog := []Model{tierModel(planNeon, 3, 4), tierModel(planFlash)}
	for _, scope := range []PoolScope{PoolScopePro, PoolScopeUltra, PoolScopeAll} {
		if listed := tierListed(pool, scope, catalog...); slices.Contains(listed, planNeon) || !slices.Contains(listed, planFlash) {
			t.Fatalf("%s 的模型列表 = %v，期望不列 neon、照列 flash", scope, listed)
		}
		report := pool.NoCandidateReport(AccountSelection{ModelID: planNeon, Method: "generateContent", Pool: scope})
		if report.ModelListed || !report.PlanOnly() || report.UnlistedReason() != planLimitedUnlistedReason {
			t.Fatalf("%s 的核对 = %+v（%q）", scope, report, report.UnlistedReason())
		}
		if scope == PoolScopeAll && (report.Tier != 1 || report.PlanLimited != 3) {
			t.Fatalf("不限号池应有 Free 的权益不符与 3 个试用档：%+v", report)
		}
		if NewNoServingAccountError(report, time.Now()).PublicMessage() != planNeonPublicMessage {
			t.Fatalf("%s 的对外说明不对", scope)
		}
		if count := pool.NoCandidateReport(AccountSelection{ModelID: planNeon, Method: "countTokens", Pool: scope}); count.PlanLimited != 0 {
			t.Fatalf("CountTokens 的核对不应计试用档：%+v", count)
		}
	}
	// off：与没有记录相同，照常列出
	pool.SetPlanLimitMode(true)
	if listed := tierListed(pool, PoolScopePro, catalog...); !slices.Contains(listed, planNeon) {
		t.Fatalf("off 时应照常列出 neon：%v", listed)
	}
	if report := pool.NoCandidateReport(AccountSelection{ModelID: planNeon, Method: "generateContent", Pool: PoolScopePro}); report.PlanLimited != 0 ||
		report.PlanOnly() || !report.ModelListed {
		t.Fatalf("off 时核对不应计试用档：%+v", report)
	}

	// 有一个付费号：照常列出，不算只剩试用档
	mixed := planNoServingPool(t, trials, []string{"plan-ns-paid@example.com"}, nil, nil)
	if listed := tierListed(mixed, PoolScopePro, catalog...); !slices.Contains(listed, planNeon) {
		t.Fatalf("有付费号时应列出 neon：%v", listed)
	}
	if mixed.ModelPlanLimitedIn(PoolScopePro, planNeon) {
		t.Fatal("有付费号时不算只因试用档")
	}
}

// TestModelPlanLimitedIn 只因试用档记录没有账户能接普通生成时为真：有付费号、没有记录只是权益不符、模型不在目录、off 时都为假；
// Build 独有模型被挡光同样为真；判断不写按版本记忆的模型通道（之前之后的模型列表都不列）
func TestModelPlanLimitedIn(t *testing.T) {
	trials := []string{"plan-pl-t1@example.com", "plan-pl-t2@example.com"}
	free := "plan-pl-free@example.com"
	pool := planNoServingPool(t, trials, nil, []string{free}, nil)
	catalog := []Model{tierModel(planNeon, 3, 4)}
	if listed := tierListed(pool, PoolScopePro, catalog...); len(listed) != 0 {
		t.Fatalf("判断之前不应列出：%v", listed)
	}
	if !pool.ModelPlanLimitedIn(PoolScopePro, "models/"+planNeon) || !pool.ModelPlanLimitedIn(PoolScopeAll, planNeon) {
		t.Fatal("只剩试用档号时应为真")
	}
	if listed := tierListed(pool, PoolScopePro, catalog...); len(listed) != 0 {
		t.Fatalf("判断不应改写模型列表的记忆：%v", listed)
	}
	if pool.ModelPlanLimitedIn(PoolScopePro, planFlash) || pool.ModelPlanLimitedIn(PoolScopeNormal, planNeon) ||
		pool.ModelPlanLimitedIn(PoolScopePro, "gemini-missing") || pool.ModelPlanLimitedIn(PoolScopePro, "") {
		t.Fatal("能接的模型、只是权益不符（普通号池只有 Free）、目录里没有的模型都不算")
	}
	pool.SetPlanLimitMode(true)
	if pool.ModelPlanLimitedIn(PoolScopePro, planNeon) {
		t.Fatal("off 时总为假")
	}
	pool.SetPlanLimitMode(false)
	if !pool.ModelPlanLimitedIn(PoolScopePro, planNeon) {
		t.Fatal("切回 learn 应恢复")
	}

	// Build 独有模型：只在 Build 目录里，Build 通道上的记录挡光
	trial := "plan-pl-build@example.com"
	build := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planFlash))
	build.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	if err := build.SetBuildCatalog(trial, []Model{{ID: planArgon, Methods: []string{"generateContent"}}}); err != nil {
		t.Fatal(err)
	}
	if build.ModelPlanLimitedIn(PoolScopeAll, planArgon) {
		t.Fatal("没有记录时不算")
	}
	planLearn(t, build, trial, planArgon, ChannelBuild, time.Now())
	if !build.ModelPlanLimitedIn(PoolScopeAll, planArgon) {
		t.Fatal("Build 独有模型被试用档挡光时应为真")
	}
	report := build.NoCandidateReport(AccountSelection{ModelID: planArgon, Method: "generateContent"})
	if report.ModelListed || report.UnlistedReason() != planLimitedUnlistedReason {
		t.Fatalf("Build 独有模型的核对 = %+v（%q）", report, report.UnlistedReason())
	}
}

// TestPlanLimitedModelsIn 别名目录补上的模型：只因试用档不在列的模型按目录顺序返回、可用通道按不看记录时计算；在列的（有付费号）、只是权益不符的、
// 有方法却不支持 generateContent 的、目录里没有记录的都不返回；off 或没有记录时为空；不写按版本记忆的模型通道（之后的模型列表照样不列）
func TestPlanLimitedModelsIn(t *testing.T) {
	trials := []string{"plan-lm-t1@example.com", "plan-lm-t2@example.com"}
	pool := planNoServingPool(t, trials, nil, []string{"plan-lm-free@example.com"}, nil)
	neon := tierModel(planNeon, 3, 4)
	embed := Model{ID: "plan-lm-embed", Methods: []string{"embedContent"}}
	catalog := []Model{tierModel(planFlash), neon, embed}
	limited := pool.PlanLimitedModelsIn(PoolScopePro, catalog)
	if len(limited) != 1 || limited[0].ID != planNeon || !slices.Equal(limited[0].Channels, []string{string(ChannelPlayground)}) {
		t.Fatalf("/pro 应只补上 neon（通道 playground）：%+v", limited)
	}
	if listed := tierListed(pool, PoolScopePro, catalog...); slices.Contains(listed, planNeon) {
		t.Fatalf("不应改写模型列表的记忆：%v", listed)
	}
	if got := pool.PlanLimitedModelsIn(PoolScopeNormal, catalog); len(got) != 0 {
		t.Fatalf("普通号池只有 Free（权益不符）时不补：%+v", got)
	}
	pool.SetPlanLimitMode(true)
	if got := pool.PlanLimitedModelsIn(PoolScopePro, catalog); got != nil {
		t.Fatalf("off 时应为空：%+v", got)
	}
	pool.SetPlanLimitMode(false)

	if got := planNoServingPool(t, nil, []string{"plan-lm-paid@example.com"}, nil, nil).PlanLimitedModelsIn(PoolScopePro, catalog); got != nil {
		t.Fatalf("没有记录时应为空：%+v", got)
	}
	if got := planNoServingPool(t, trials, []string{"plan-lm-paid2@example.com"}, nil, nil).PlanLimitedModelsIn(PoolScopePro, catalog); len(got) != 0 {
		t.Fatalf("有付费号（neon 在列）时不补：%+v", got)
	}

	// Build 独有模型：Build 通道上的记录挡光，通道按 Build 补上
	trial := "plan-lm-build@example.com"
	build := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planFlash))
	build.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	if err := build.SetBuildCatalog(trial, []Model{{ID: planArgon, Methods: []string{"generateContent"}}}); err != nil {
		t.Fatal(err)
	}
	planLearn(t, build, trial, planArgon, ChannelBuild, time.Now())
	got := build.PlanLimitedModelsIn(PoolScopeAll, []Model{{ID: planArgon}})
	if len(got) != 1 || !slices.Equal(got[0].Channels, []string{string(ChannelBuild)}) {
		t.Fatalf("Build 独有模型应按 Build 补上：%+v", got)
	}
}

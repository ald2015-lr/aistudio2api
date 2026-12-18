package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 试用档的管理页分类（见 plan_status.go）的测试：Pro、Ultra 各自分成付费（已实测）/ 试用档 / 未确认，账户状态、单个账户状态、状态接口的计数与
// PlanTrialMeasured 同一判断；清除、成功、权益规则变化后立即重算；TRIAL_PLAN_MODE=off 时分类照算；管理页目录只给有记录的模型计数

// planClassPool 建一个混合账户池：Pro 5 个（p1～p5）、Ultra 4 个（u1～u4）、Free 1 个，目录都有 neon 与 argon
func planClassPool(t *testing.T) (*AccountPool, []string, []string, string) {
	t.Helper()
	pros := make([]string, 5)
	ultras := make([]string, 4)
	tiers := map[string]BenefitTier{}
	for index := range pros {
		pros[index] = fmt.Sprintf("plan-class-p%d@example.com", index+1)
		tiers[pros[index]] = BenefitTierPro
	}
	for index := range ultras {
		ultras[index] = fmt.Sprintf("plan-class-u%d@example.com", index+1)
		tiers[ultras[index]] = BenefitTierUltra
	}
	free := "plan-class-free@example.com"
	tiers[free] = BenefitTierFree
	pool := tierPool(t, tiers, func(BenefitTier) []Model { return []Model{tierModel(planNeon), tierModel(planArgon)} })
	pool.SetModelTierRules(nil, nil)
	return pool, pros, ultras, free
}

// planClassesOf 按账户状态列表返回各账户的分类
func planClassesOf(pool *AccountPool) map[string]PlanClass {
	classes := make(map[string]PlanClass)
	for _, status := range pool.Status() {
		classes[status.ID] = status.PlanClass
	}
	return classes
}

// planTestCounts 为按账户状态列表数出的各分类账户数
type planTestCounts struct {
	ProTrial, ProPaid, ProUnconfirmed       int
	UltraTrial, UltraPaid, UltraUnconfirmed int
	Limited                                 int
	Off                                     bool
}

// assertPlanCountsSameSource 断言状态接口的计数、账户状态列表、单个账户状态与 PlanTrialMeasured 四处同一来源，并返回按账户状态列表数出的计数
func assertPlanCountsSameSource(t *testing.T, pool *AccountPool) planTestCounts {
	t.Helper()
	counts := pool.PlanClassCounts()
	var fromStatus planTestCounts
	limited := 0
	for _, status := range pool.Status() {
		if len(status.PlanLimits) > 0 {
			limited++
		}
		single, ok := pool.StatusOf(status.ID)
		if !ok || single.PlanClass != status.PlanClass {
			t.Fatalf("单个账户状态的分类 %q 与列表 %q 不同（%s）", single.PlanClass, status.PlanClass, status.ID)
		}
		if pool.PlanTrialMeasured(status.ID) != (status.PlanClass == PlanClassTrial) {
			t.Fatalf("PlanTrialMeasured 与分类不同（%s：%q）", status.ID, status.PlanClass)
		}
		switch {
		case status.BenefitTier == "Pro" && status.PlanClass == PlanClassTrial:
			fromStatus.ProTrial++
		case status.BenefitTier == "Pro" && status.PlanClass == PlanClassPaid:
			fromStatus.ProPaid++
		case status.BenefitTier == "Pro":
			fromStatus.ProUnconfirmed++
		case status.BenefitTier == "Ultra" && status.PlanClass == PlanClassTrial:
			fromStatus.UltraTrial++
		case status.BenefitTier == "Ultra" && status.PlanClass == PlanClassPaid:
			fromStatus.UltraPaid++
		case status.BenefitTier == "Ultra":
			fromStatus.UltraUnconfirmed++
		default:
			if status.PlanClass != "" {
				t.Fatalf("%s 权益的账户不应分类：%q", status.BenefitTier, status.PlanClass)
			}
		}
	}
	fromStatus.Limited, fromStatus.Off = limited, counts.Off
	if counts.ProTrial != fromStatus.ProTrial || counts.UltraTrial != fromStatus.UltraTrial || counts.Limited != fromStatus.Limited {
		t.Fatalf("状态接口的计数 %+v 与账户状态列表 %+v 不同", counts, fromStatus)
	}
	return fromStatus
}

// TestPlanClassStatus Pro、Ultra 分开分类：同权益 3 个号在 neon 上有长记录、有号起点以后成功过且自己没被拒时，有长记录的为试用档（依据为最近一次
// 被拒的那一格）、成功过的为付费（已实测）（依据为成功的时间）、其余为未确认；Ultra 只有 1 个号被拒时 neon 不进 Ultra 的集合，它仍为未确认；
// Free 不分类、记录照列；没把握的 1 小时暂挡不算试用档。四处计数同一来源，清除后计数随之变化
func TestPlanClassStatus(t *testing.T) {
	pool, pros, ultras, free := planClassPool(t)
	base := time.Now().Add(-3 * time.Hour).UTC()
	for index, id := range pros[:4] {
		planLearn(t, pool, id, planNeon, ChannelPlayground, base.Add(time.Duration(index)*time.Minute))
	}
	// p1 又在 Build 上被拒，最近一次更晚：依据取这一格
	planLearn(t, pool, pros[0], planNeon, ChannelBuild, base.Add(time.Hour))
	planVerified(t, pool, pros[4], planNeon, base.Add(30*time.Minute))
	planLearn(t, pool, ultras[0], planNeon, ChannelPlayground, base)
	planVerified(t, pool, ultras[3], planNeon, base.Add(30*time.Minute))
	planLearn(t, pool, free, planArgon, ChannelPlayground, base)

	classes := planClassesOf(pool)
	for _, id := range pros[:4] {
		if classes[id] != PlanClassTrial {
			t.Fatalf("%s 应为试用档：%v", id, classes)
		}
	}
	if classes[pros[4]] != PlanClassPaid || classes[ultras[0]] != PlanClassUnconfirmed || classes[ultras[3]] != PlanClassUnconfirmed ||
		classes[free] != "" {
		t.Fatalf("分类不对：%v", classes)
	}
	counts := assertPlanCountsSameSource(t, pool)
	if counts.ProTrial != 4 || counts.ProPaid != 1 || counts.UltraTrial != 0 || counts.UltraUnconfirmed != 4 || counts.Limited != 6 || counts.Off {
		t.Fatalf("计数 = %+v", counts)
	}
	status, _ := pool.StatusOf(pros[0])
	if status.PlanEvidence == nil || *status.PlanEvidence != (PlanEvidence{
		Basis: PlanBasisDenied, Model: planNeon, Channel: ChannelBuild, At: base.Add(time.Hour), Count: 1,
	}) {
		t.Fatalf("试用档的依据 = %+v", status.PlanEvidence)
	}
	if len(status.PlanLimits) != 2 || status.PlanLimits[0].Channel != ChannelPlayground || status.PlanLimits[1].Channel != ChannelBuild ||
		!status.PlanLimits[0].Restricted || status.PlanLimits[0].Short || !status.PlanLimits[0].Until.Equal(base.Add(7*24*time.Hour)) {
		t.Fatalf("记录列表 = %+v", status.PlanLimits)
	}
	paid, _ := pool.StatusOf(pros[4])
	if paid.PlanEvidence == nil || paid.PlanEvidence.Basis != PlanBasisSucceeded || paid.PlanEvidence.Model != planNeon ||
		!paid.PlanEvidence.At.Equal(base.Add(30*time.Minute)) || len(paid.PlanLimits) != 0 {
		t.Fatalf("付费（已实测）的依据 = %+v，记录 %+v", paid.PlanEvidence, paid.PlanLimits)
	}
	freeStatus, _ := pool.StatusOf(free)
	if freeStatus.PlanEvidence != nil || len(freeStatus.PlanLimits) != 1 || freeStatus.PlanLimits[0].Restricted {
		t.Fatalf("Free 的记录照列、不进集合：%+v", freeStatus.PlanLimits)
	}

	// Ultra 再有 2 个号被拒：neon 进 Ultra 的集合（起点为第 3 早的首次被拒），u4 起点以后成功过 → 付费（已实测），Pro 的计数不受影响
	planLearn(t, pool, ultras[1], planNeon, ChannelPlayground, base.Add(time.Minute))
	planLearn(t, pool, ultras[2], planNeon, ChannelPlayground, base.Add(2*time.Minute))
	counts = assertPlanCountsSameSource(t, pool)
	if counts.UltraTrial != 3 || counts.UltraPaid != 1 || counts.ProTrial != 4 {
		t.Fatalf("Ultra 分开计：%+v", counts)
	}

	// 清除一个试用档号：它回到未确认（没有记录、没成功过），计数随之减一；四处仍同一来源
	if cleared, err := pool.ClearPlanLimits(pros[0], nil, time.Now()); err != nil || cleared != 2 {
		t.Fatalf("清除 = %d（%v）", cleared, err)
	}
	counts = assertPlanCountsSameSource(t, pool)
	if counts.ProTrial != 3 || planClassesOf(pool)[pros[0]] != PlanClassUnconfirmed {
		t.Fatalf("清除后的计数 = %+v", counts)
	}
	// 再清一个：Pro 只剩 2 个号被拒，neon 不再是渠道受限模型，Pro 不再有试用档与付费（已实测）
	if _, err := pool.ClearPlanLimits(pros[1], nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	counts = assertPlanCountsSameSource(t, pool)
	if counts.ProTrial != 0 || counts.ProPaid != 0 || counts.ProUnconfirmed != 5 || counts.UltraTrial != 3 {
		t.Fatalf("集合不足 3 个号后的计数 = %+v", counts)
	}
}

// TestPlanClassShortHoldNotTrial 没把握的 1 小时暂挡不算试用档；隔 30 分钟以上再被拒转长记录后才算
func TestPlanClassShortHoldNotTrial(t *testing.T) {
	pool, pros, _, _ := planClassPool(t)
	base := time.Now().Add(-5 * time.Hour).UTC()
	for index, id := range pros[:3] {
		planLearn(t, pool, id, planNeon, ChannelPlayground, base.Add(time.Duration(index)*time.Minute))
	}
	// p4 起点以后成功过，第一次被拒只挡 1 小时
	planVerified(t, pool, pros[3], planNeon, base.Add(10*time.Minute))
	planVerified(t, pool, pros[4], planNeon, base.Add(10*time.Minute))
	if learned := planLearn(t, pool, pros[3], planNeon, ChannelPlayground, base.Add(time.Hour)); !learned.Short {
		t.Fatalf("起点以后成功过的号第一次应只挡 1 小时：%+v", learned)
	}
	status, _ := pool.StatusOf(pros[3])
	if status.PlanClass != PlanClassUnconfirmed || len(status.PlanLimits) != 1 || !status.PlanLimits[0].Short ||
		!status.PlanLimits[0].Until.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("暂挡的号 = %q %+v", status.PlanClass, status.PlanLimits)
	}
	planLearn(t, pool, pros[3], planNeon, ChannelPlayground, base.Add(2*time.Hour))
	if status, _ := pool.StatusOf(pros[3]); status.PlanClass != PlanClassTrial {
		t.Fatalf("转长记录后应为试用档：%q %+v", status.PlanClass, status.PlanLimits)
	}
	assertPlanCountsSameSource(t, pool)
}

// TestPlanClassRecomputedOnChange 分类按版本缓存：成功记录、复查天数、权益规则、TRIAL_PLAN_MODE 变化后立即按新值给出（不等缓存过期）；
// off 时分类照算、计数标 Off
func TestPlanClassRecomputedOnChange(t *testing.T) {
	pool, pros, _, _ := planClassPool(t)
	base := time.Now().Add(-3 * time.Hour).UTC()
	for index, id := range pros[:3] {
		planLearn(t, pool, id, planNeon, ChannelPlayground, base.Add(time.Duration(index)*time.Minute))
	}
	if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 0 {
		t.Fatalf("同权益还没人成功时 neon 不进集合：%+v", counts)
	}
	// p5 成功一次（只改运行态的成功记录）：neon 进集合，p1～p3 立即为试用档、p5 为付费（已实测）
	planVerified(t, pool, pros[4], planNeon, base.Add(time.Hour))
	if classes := planClassesOf(pool); classes[pros[0]] != PlanClassTrial || classes[pros[4]] != PlanClassPaid || classes[pros[3]] != PlanClassUnconfirmed {
		t.Fatalf("成功记录变化后应立即重算：%v", classes)
	}
	pool.SetPlanRecheckDays(3)
	if status, _ := pool.StatusOf(pros[0]); !status.PlanLimits[0].Until.Equal(base.Add(3 * 24 * time.Hour)) {
		t.Fatalf("复查日按当前的复查天数算：%+v", status.PlanLimits[0])
	}
	pool.SetPlanRecheckDays(0)
	if status, _ := pool.StatusOf(pros[0]); !status.PlanLimits[0].Until.IsZero() {
		t.Fatalf("不复查时没有复查日：%+v", status.PlanLimits[0])
	}
	pool.SetPlanRecheckDays(DefaultPlanRecheckDays)
	if !pool.SetPlanLimitMode(true) {
		t.Fatal("切到 off 应返回已变化")
	}
	if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 3 || counts.ProPaid != 1 || !counts.Off {
		t.Fatalf("off 时分类照算并标 Off：%+v", counts)
	}
	pool.SetPlanLimitMode(false)
	// 写进 ULTRA_ONLY_MODELS：neon 不再是 Pro 的渠道受限模型
	pool.SetModelTierRules([]string{planNeon}, nil)
	if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 0 || counts.ProPaid != 0 {
		t.Fatalf("权益规则变化后应立即重算：%+v", counts)
	}
}

// TestPlanCatalogCounts 管理页目录：有试用档记录的模型给出“试用档实测不可用”的号数、可接与只因试用档不派的号数；没有记录的模型三项为 0、
// JSON 里没有这几个键；off 时不派为 0；到期的暂挡不算。试用档只对 Pro、Ultra 定义：Free 的记录照样挡它自己（不算可接），但不进“试用档实测
// 不可用”与“试用档不派”，只有 Free 有记录的模型（argon）不标
func TestPlanCatalogCounts(t *testing.T) {
	pool, pros, ultras, free := planClassPool(t)
	base := time.Now().Add(-3 * time.Hour).UTC()
	for index, id := range pros[:3] {
		planLearn(t, pool, id, planNeon, ChannelPlayground, base.Add(time.Duration(index)*time.Minute))
	}
	// u1 起点以后成功过的暂挡已过期：不计入
	planVerified(t, pool, pros[3], planNeon, base.Add(10*time.Minute))
	planVerified(t, pool, ultras[0], planNeon, base.Add(-time.Hour))
	if learned := planLearn(t, pool, ultras[0], planNeon, ChannelPlayground, base); !learned.Short {
		t.Fatalf("7 天内成功过的号第一次应只挡 1 小时：%+v", learned)
	}
	planLearn(t, pool, free, planArgon, ChannelPlayground, base)
	planLearn(t, pool, free, planNeon, ChannelPlayground, base)
	if limits := pool.PlanLimitsOf(free); len(limits) != 2 {
		t.Fatalf("Free 的记录照样记：%+v", limits)
	}
	catalog := func() map[string]Model {
		models := make(map[string]Model)
		for _, model := range pool.CatalogModels([]Model{tierModel(planNeon), tierModel(planArgon)}) {
			models[model.ID] = model
		}
		return models
	}
	models := catalog()
	neon, argon := models[planNeon], models[planArgon]
	// 启用账户 10 个：neon 上 p1～p3 有长记录（不派），Free 自己的记录挡它（不可接，也不算试用档不派），其余 6 个（含暂挡已过期的 u1）可接
	if neon.PlanLimitedAccounts != 3 || neon.PlanBlockedAccounts != 3 || neon.PlanServingAccounts != 6 {
		t.Fatalf("neon 计数 = %d / %d / %d", neon.PlanLimitedAccounts, neon.PlanServingAccounts, neon.PlanBlockedAccounts)
	}
	if argon.PlanLimitedAccounts+argon.PlanServingAccounts+argon.PlanBlockedAccounts != 0 {
		t.Fatalf("只有 Free 有记录的模型不应有试用档计数：%+v", argon)
	}
	encoded, err := json.Marshal(argon)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "plan_") {
		t.Fatalf("没有记录的模型 JSON 不应有试用档计数：%s", encoded)
	}
	pool.SetPlanLimitMode(true)
	if neon := catalog()[planNeon]; neon.PlanLimitedAccounts != 3 || neon.PlanBlockedAccounts != 0 || neon.PlanServingAccounts != 10 {
		t.Fatalf("off 时不挡：%d / %d / %d", neon.PlanLimitedAccounts, neon.PlanServingAccounts, neon.PlanBlockedAccounts)
	}
}

// TestPlanCatalogCountsKeepRecheckSingleFlight 管理页目录计数临时把选号闸门读取的 steady 置真（待复查的格按能接算），算完要恢复：复查在途
// 期间整理目录之后，同号同格的其余请求仍照挡。中间的 SetPlanRecheckDays 只加试用档版本，目录计数的缓存失效而模型通道的缓存仍命中（通道缓存
// 没命中时会顺手把 steady 写回 false，测不出漏恢复）
func TestPlanCatalogCountsKeepRecheckSingleFlight(t *testing.T) {
	trial := "plan-catalog-recheck@example.com"
	model := tierModel(planNeon)
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, model)
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now().Add(-8*24*time.Hour))
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{model}); err != nil {
		t.Fatal(err)
	}
	if !pool.PlanLimitsOf(trial)[planNeon].Recheck {
		t.Fatal("目录同步后到期的长记录应标为待复查")
	}
	selection := AccountSelection{ModelID: planNeon, Method: "generateContent"}
	probe, err := planAcquire(t, pool, selection)
	if err != nil {
		t.Fatalf("待复查时应放一个请求：%v", err)
	}
	defer probe.Release()
	if got := pool.CatalogModels([]Model{model}); len(got) != 1 || got[0].PlanLimitedAccounts != 1 {
		t.Fatalf("目录计数 = %+v", got)
	}
	pool.SetPlanRecheckDays(8)
	if got := pool.CatalogModels([]Model{model}); len(got) != 1 || got[0].PlanLimitedAccounts != 1 {
		t.Fatalf("目录计数 = %+v", got)
	}
	if _, ok, err := pool.TryAcquireFor(context.Background(), selection); ok {
		t.Fatalf("复查在途期间整理目录之后，其余请求应照挡：%t %v", ok, err)
	}
}

// TestPlanClassLargePoolTolerance 账户多于 statusCacheMinAccounts 的号池：只有运行态（成功记录）变化时，按权益汇总（渠道受限模型与起点）
// 沿用不到 statusCacheTTL 的旧汇总，过了 statusCacheTTL 按新值给出；试用档记录变化（学到、清除）立即重算。状态接口的计数、账户状态列表与
// 单个账户状态读同一份汇总，任何时候都一致
func TestPlanClassLargePoolTolerance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := []Model{tierModel(planNeon), tierModel(planArgon)}
		accounts := make([]*Account, 0, statusCacheMinAccounts+10)
		for index := range statusCacheMinAccounts + 10 {
			accounts = append(accounts, scaleAccount(fmt.Sprintf("plan-large-%03d@example.com", index), BenefitTierPro, catalog, time.Time{}))
		}
		pool := NewAccountPool(accounts, 2)
		t.Cleanup(pool.WaitBackground)
		ids := make([]string, 0, 4)
		for _, account := range accounts[:4] {
			ids = append(ids, account.ID)
		}
		base := time.Now().Add(-time.Hour)
		for index, id := range ids[:3] {
			planLearn(t, pool, id, planNeon, ChannelPlayground, base.Add(time.Duration(index)*time.Minute))
		}
		if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 0 || counts.Limited != 3 {
			t.Fatalf("同权益还没人成功时 neon 不进集合：%+v", counts)
		}
		// 只有成功记录变化：不到 statusCacheTTL 时沿用旧汇总（neon 还不是渠道受限模型），四处仍一致；过了按新值
		planVerified(t, pool, ids[3], planNeon, base.Add(30*time.Minute))
		if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 0 || counts.ProPaid != 0 {
			t.Fatalf("statusCacheTTL 内只有运行态变化时应沿用旧汇总：%+v", counts)
		}
		time.Sleep(statusCacheTTL)
		if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 3 || counts.ProPaid != 1 {
			t.Fatalf("过了 statusCacheTTL 应按新值：%+v", counts)
		}
		// 试用档记录变化立即重算（不等 statusCacheTTL）：再学到一个号计数立即加一，清除它立即减一
		latest := accounts[4].ID
		planLearn(t, pool, latest, planNeon, ChannelPlayground, time.Now())
		if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 4 || counts.Limited != 4 {
			t.Fatalf("学到后应立即重算：%+v", counts)
		}
		if _, err := pool.ClearPlanLimits(latest, nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 3 || counts.Limited != 3 {
			t.Fatalf("清除后应立即重算：%+v", counts)
		}
		// 清除 ids[0]：起点推后到 ids[3] 成功之后，neon 不再是渠道受限模型，别的账户的分类随之变化，缓存的状态列表同样立即作废
		if _, err := pool.ClearPlanLimits(ids[0], nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		if counts := assertPlanCountsSameSource(t, pool); counts.ProTrial != 0 || counts.ProPaid != 0 || counts.Limited != 2 {
			t.Fatalf("集合变化后应立即重算：%+v", counts)
		}
	})
}

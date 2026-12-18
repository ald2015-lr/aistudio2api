package app

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 试用档的管理页分类（第 2 步，见 aistudio/plan_status.go）在管理接口的测试：账户列表带 plan_class、plan_evidence、plan_limits，状态接口带
// trial_plan（Pro、Ultra 分开），三处同一来源；没有记录时状态与账户的 JSON 与加入它们之前相同；清除后计数随之变化；off 时分类照显示、
// 标 off；集中推送按逐字段比较发现分类变化

// planAdminEnv 建管理端：Pro 4 个（a～d）、Ultra 4 个（e～h）、Free 1 个，目录都有 testRuntimeModel；返回管理端与各组账户
func planAdminEnv(t *testing.T) (*runtimeAdmin, *aistudio.AccountPool, []string, []string, string) {
	t.Helper()
	pros := []string{"plan-admin-a@example.com", "plan-admin-b@example.com", "plan-admin-c@example.com", "plan-admin-d@example.com"}
	ultras := []string{"plan-admin-e@example.com", "plan-admin-f@example.com", "plan-admin-g@example.com", "plan-admin-h@example.com"}
	free := "plan-admin-free@example.com"
	ids := append(append(append([]string{}, pros...), ultras...), free)
	env := newEgressEnv(t, ids, nil, 2, 2, 0)
	models := []aistudio.Model{{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
	for _, id := range pros {
		if err := env.pool.SetCatalog(id, aistudio.BenefitTierPro, models); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ultras {
		if err := env.pool.SetCatalog(id, aistudio.BenefitTierUltra, models); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.pool.SetCatalog(free, aistudio.BenefitTierFree, models); err != nil {
		t.Fatal(err)
	}
	admin := &runtimeAdmin{pool: env.pool, service: env.service, requests: env.service.requests, workers: env.manager}
	return admin, env.pool, pros, ultras, free
}

// planAdminLearn 记下账户在 testRuntimeModel 上一次“订阅不含此模型”
func planAdminLearn(t *testing.T, pool *aistudio.AccountPool, accountID string, at time.Time) {
	t.Helper()
	if _, err := pool.LearnPlanLimit(accountID, testRuntimeModel, aistudio.ChannelPlayground, pool.ModelAccessGeneration(accountID), at, at); err != nil {
		t.Fatal(err)
	}
}

// planAdminVerified 记下账户在 testRuntimeModel 上一次成功
func planAdminVerified(t *testing.T, pool *aistudio.AccountPool, accountID string, at time.Time) {
	t.Helper()
	if _, err := pool.MarkModelAccessVerifiedIfGeneration(accountID, testRuntimeModel, pool.ModelAccessGeneration(accountID), at); err != nil {
		t.Fatal(err)
	}
}

// planAdminCounts 按账户列表数出 Pro、Ultra 的试用档账户数（管理页权益筛选与页头计数的来源），并断言与状态接口的 trial_plan 相同
func planAdminCounts(t *testing.T, admin *runtimeAdmin) (api.AdminStatus, map[string]int) {
	t.Helper()
	accounts, err := admin.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, account := range accounts {
		switch {
		case account.PlanClass == "unconfirmed":
			t.Fatalf("未确认应省略：%s", account.ID)
		case account.PlanClass != "":
			counts[account.BenefitTier+":"+account.PlanClass]++
		case account.BenefitTier == "Pro" || account.BenefitTier == "Ultra":
			// 管理页把没有分类的 Pro、Ultra 按未确认显示
			counts[account.BenefitTier+":unconfirmed"]++
		}
	}
	status, err := admin.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.TrialPlan != nil && (status.TrialPlan.Pro != counts["Pro:trial"] || status.TrialPlan.Ultra != counts["Ultra:trial"]) {
		t.Fatalf("状态接口的试用档计数 %+v 与账户列表 %v 不同", status.TrialPlan, counts)
	}
	return status, counts
}

// TestPlanAdminStatusAndAccounts 没有记录时状态接口没有 trial_plan、账户 JSON 没有 plan_ 字段；有记录后 Pro、Ultra 分开计数，状态接口与账户
// 列表同一来源，账户带分类、依据与记录；Free 的记录照列、不分类；清除试用档记录后两处一起变化；off 时分类照显示、标 off
func TestPlanAdminStatusAndAccounts(t *testing.T) {
	admin, pool, pros, ultras, free := planAdminEnv(t)
	status, counts := planAdminCounts(t, admin)
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if status.TrialPlan != nil || strings.Contains(string(encoded), "trial_plan") {
		t.Fatalf("没有记录时状态接口不应有 trial_plan：%s", encoded)
	}
	accounts, _ := admin.Accounts(context.Background())
	encoded, _ = json.Marshal(accounts)
	if strings.Contains(string(encoded), `"plan_`) {
		t.Fatalf("没有记录时账户 JSON 不应有试用档字段（与加入它们之前相同）：%s", encoded)
	}
	if counts["Pro:unconfirmed"] != 4 || counts["Ultra:unconfirmed"] != 4 {
		t.Fatalf("没有记录时 Pro、Ultra 都是未确认：%v", counts)
	}

	base := time.Now().Add(-2 * time.Hour).UTC()
	for index, id := range pros[:3] {
		planAdminLearn(t, pool, id, base.Add(time.Duration(index)*time.Minute))
	}
	planAdminVerified(t, pool, pros[3], base.Add(time.Hour))
	for index, id := range ultras[:2] {
		planAdminLearn(t, pool, id, base.Add(time.Duration(index)*time.Minute))
	}
	planAdminLearn(t, pool, free, base)
	status, counts = planAdminCounts(t, admin)
	if status.TrialPlan == nil || *status.TrialPlan != (api.AdminTrialPlan{Pro: 3, Ultra: 0, Limited: 6}) {
		t.Fatalf("状态接口的试用档计数 = %+v", status.TrialPlan)
	}
	if counts["Pro:trial"] != 3 || counts["Pro:paid"] != 1 || counts["Ultra:unconfirmed"] != 4 {
		t.Fatalf("账户列表的分类计数 = %v", counts)
	}
	trial, err := admin.account(pros[0])
	if err != nil {
		t.Fatal(err)
	}
	if trial.PlanClass != "trial" || trial.PlanEvidence == nil || trial.PlanEvidence.Basis != "denied" || trial.PlanEvidence.Model != testRuntimeModel ||
		trial.PlanEvidence.Count != 1 || !trial.PlanEvidence.At.Equal(base) {
		t.Fatalf("试用档账户 = %q %+v", trial.PlanClass, trial.PlanEvidence)
	}
	if len(trial.PlanLimits) != 1 || trial.PlanLimits[0] != (api.AdminPlanLimit{
		Model: testRuntimeModel, Channel: "playground", FirstAt: base, LastAt: base, Count: 1, Until: base.Add(7 * 24 * time.Hour),
		Restricted: true, Source: aistudio.PlanSourceDenied,
	}) {
		t.Fatalf("试用档记录 = %+v", trial.PlanLimits)
	}
	paid, _ := admin.account(pros[3])
	if paid.PlanClass != "paid" || paid.PlanEvidence == nil || paid.PlanEvidence.Basis != "succeeded" || len(paid.PlanLimits) != 0 {
		t.Fatalf("付费（已实测）账户 = %q %+v", paid.PlanClass, paid.PlanEvidence)
	}
	freeAccount, _ := admin.account(free)
	if freeAccount.PlanClass != "" || len(freeAccount.PlanLimits) != 1 || freeAccount.PlanLimits[0].Restricted {
		t.Fatalf("Free 账户 = %q %+v", freeAccount.PlanClass, freeAccount.PlanLimits)
	}
	encoded, _ = json.Marshal(trial)
	for _, field := range []string{`"plan_class":"trial"`, `"plan_evidence":{"basis":"denied"`, `"plan_limits":[{"model":`, `"restricted":true`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("账户 JSON 缺少 %s：%s", field, encoded)
		}
	}

	// 清除一个试用档号（管理页“清除试用档记录”）：状态接口与账户列表一起减一
	if result, err := admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{AccountIDs: []string{pros[0]}}); err != nil || result.Records != 1 {
		t.Fatalf("清除 = %+v（%v）", result, err)
	}
	// 只剩 2 个 Pro 被拒：不再是渠道受限模型，Pro 不再有试用档
	status, counts = planAdminCounts(t, admin)
	if status.TrialPlan == nil || status.TrialPlan.Pro != 0 || status.TrialPlan.Limited != 5 || counts["Pro:trial"] != 0 {
		t.Fatalf("清除后的计数 = %+v / %v", status.TrialPlan, counts)
	}
	// 清除之后再被拒（租约晚于清除时刻）：起点随之推后，d 在新起点以后再成功一次，neon 回到集合
	planAdminLearn(t, pool, pros[0], time.Now())
	planAdminVerified(t, pool, pros[3], time.Now().Add(time.Minute))
	if status, _ := planAdminCounts(t, admin); status.TrialPlan.Pro != 3 {
		t.Fatalf("再被拒后的计数 = %+v", status.TrialPlan)
	}
	// off：分类照显示，状态接口标 off
	pool.SetPlanLimitMode(true)
	status, counts = planAdminCounts(t, admin)
	if status.TrialPlan == nil || !status.TrialPlan.Off || status.TrialPlan.Pro != 3 || counts["Pro:trial"] != 3 {
		t.Fatalf("off 时分类照显示：%+v / %v", status.TrialPlan, counts)
	}
	// 全部清除：状态接口回到没有 trial_plan
	pool.SetPlanLimitMode(false)
	if _, err := admin.ClearPlanLimits(context.Background(), api.PermissionDeniedClearInput{All: true}); err != nil {
		t.Fatal(err)
	}
	if status, _ := planAdminCounts(t, admin); status.TrialPlan != nil {
		t.Fatalf("全部清除后不应有 trial_plan：%+v", status.TrialPlan)
	}
}

// TestPlanAdminFeedSeesClassChange 集中推送按逐字段比较发现分类与记录的变化（只有别的账户被拒、使这个账户的分类变化时同样发现）
func TestPlanAdminFeedSeesClassChange(t *testing.T) {
	admin, pool, pros, _, _ := planAdminEnv(t)
	before := admin.accountsFrom(pool.Status())
	base := time.Now().Add(-time.Hour).UTC()
	planAdminVerified(t, pool, pros[3], base.Add(30*time.Minute))
	middle := admin.accountsFrom(pool.Status())
	for index, id := range pros[:3] {
		planAdminLearn(t, pool, id, base.Add(time.Duration(index)*time.Minute))
	}
	after := admin.accountsFrom(pool.Status())
	if adminAccountsEqual(before, after) || adminAccountsEqual(middle, after) {
		t.Fatal("试用档分类与记录变化后账户列表应不相等")
	}
	index := -1
	for position, account := range after {
		if account.ID == pros[3] {
			index = position
		}
	}
	if index < 0 || middle[index].PlanClass != "" || after[index].PlanClass != "paid" || adminAccountEqual(&middle[index], &after[index]) {
		t.Fatalf("别的账户被拒使 %s 变为付费（已实测），推送应看到：%q → %q", pros[3], middle[index].PlanClass, after[index].PlanClass)
	}
}

// TestAdminPlanLimitEqualCoversFields AdminPlanLimit 的每个字段都参与比较；时间按时刻比较
func TestAdminPlanLimitEqualCoversFields(t *testing.T) {
	assertEqualCovers(t, reflect.TypeFor[api.AdminPlanLimit](), func(left, right reflect.Value) bool {
		return adminPlanLimitEqual(left.Addr().Interface().(*api.AdminPlanLimit), right.Addr().Interface().(*api.AdminPlanLimit))
	})
	at := time.Now()
	left := api.AdminAccount{ID: "a", PlanLimits: []api.AdminPlanLimit{{Model: "m", LastAt: at, Until: at}}}
	right := api.AdminAccount{ID: "a", PlanLimits: []api.AdminPlanLimit{{Model: "m", LastAt: at.UTC(), Until: at.UTC()}}}
	if !adminAccountEqual(&left, &right) {
		t.Fatal("同一时刻的记录应相等")
	}
	right.PlanLimits = append(right.PlanLimits, api.AdminPlanLimit{Model: "n"})
	if adminAccountEqual(&left, &right) {
		t.Fatal("记录条数不同时应不相等")
	}
	if adminPlanLimitsEqual(nil, []api.AdminPlanLimit{}) {
		t.Fatal("nil 与空列表的 JSON 不同，不算相等")
	}
}

// TestAdminPlanEvidenceEqualCoversFields AdminPlanEvidence 的每个字段都参与比较；时间按时刻比较
func TestAdminPlanEvidenceEqualCoversFields(t *testing.T) {
	assertEqualCovers(t, reflect.TypeFor[api.AdminPlanEvidence](), func(left, right reflect.Value) bool {
		return adminPlanEvidenceEqual(left.Addr().Interface().(*api.AdminPlanEvidence), right.Addr().Interface().(*api.AdminPlanEvidence))
	})
	at := time.Now()
	left := api.AdminAccount{ID: "a", PlanEvidence: &api.AdminPlanEvidence{Basis: "denied", At: at}}
	right := api.AdminAccount{ID: "a", PlanEvidence: &api.AdminPlanEvidence{Basis: "denied", At: at.UTC()}}
	if !adminAccountEqual(&left, &right) {
		t.Fatal("值相同（指针不同、同一时刻）的依据应相等")
	}
	right.PlanEvidence = nil
	if adminAccountEqual(&left, &right) {
		t.Fatal("一方没有依据时应不相等")
	}
}

// TestPlanAdminCatalogCounts 管理页目录：有记录的模型带试用档计数，没有记录的模型 JSON 与之前相同
func TestPlanAdminCatalogCounts(t *testing.T) {
	admin, pool, pros, _, _ := planAdminEnv(t)
	admin.service.models = []aistudio.Model{{ID: testRuntimeModel, Methods: []string{"generateContent"}}, {ID: "plan-admin-other", Methods: []string{"generateContent"}}}
	base := time.Now().Add(-time.Hour).UTC()
	planAdminLearn(t, pool, pros[0], base)
	models, err := admin.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]aistudio.Model{}
	for _, model := range models {
		byID[model.ID] = model
	}
	if got := byID[testRuntimeModel]; got.PlanLimitedAccounts != 1 || got.PlanBlockedAccounts != 1 || got.PlanServingAccounts != 8 {
		t.Fatalf("有记录的模型计数 = %d / %d / %d", got.PlanLimitedAccounts, got.PlanServingAccounts, got.PlanBlockedAccounts)
	}
	encoded, _ := json.Marshal(byID["plan-admin-other"])
	if strings.Contains(string(encoded), "plan_") {
		t.Fatalf("没有记录的模型不应有计数：%s", encoded)
	}
}

// TestPlanLearnPublishesModels 生成请求学到试用档记录时排一次模型目录推送：模型页的“试用档实测不可用”“可接 / 试用档不派”只随
// "models" 事件更新，原先学到不推送，要等别的事件或手动刷新（账户页走集中推送不受影响，两页数字对不上）。迟到的 403（租约取得之后清除过，
// 没写记录）不推送。在 synctest 气泡里按假时钟走，先让之前排下的合并推送走完
func TestPlanLearnPublishesModels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, pool, _ := planService(t, &forbiddenUpstream{denied: map[string]bool{}}, forbiddenBad)
		settle := func() {
			time.Sleep(2 * modelAccessPublishDelay)
			synctest.Wait()
			if service.modelAccessPublishPending.Load() {
				t.Fatal("合并推送窗口过后仍在等待")
			}
		}
		acquire := func() *aistudio.AccountLease {
			t.Helper()
			lease, err := pool.AcquireFor(service.lifecycle, aistudio.AccountSelection{AccountID: forbiddenBad, ModelID: testRuntimeModel, Method: "generateContent"})
			if err != nil {
				t.Fatal(err)
			}
			return lease
		}
		settle()
		late := acquire()
		if err := late.Release(); err != nil {
			t.Fatal(err)
		}
		lease := acquire()
		learned, err := service.learnPlanLimit(lease, forbiddenBad, forbiddenBad, testRuntimeModel)
		if releaseErr := lease.Release(); err != nil || releaseErr != nil || !learned.Written {
			t.Fatalf("learned=%+v err=%v release=%v", learned, err, releaseErr)
		}
		if !service.modelAccessPublishPending.Load() {
			t.Fatal("学到试用档记录后应排一次模型目录推送")
		}
		settle()

		time.Sleep(time.Second)
		if _, err := pool.ClearPlanLimits(forbiddenBad, nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		learned, err = service.learnPlanLimit(late, forbiddenBad, forbiddenBad, testRuntimeModel)
		if err != nil || learned.Written || learned.Skip == "" {
			t.Fatalf("迟到的 403 learned=%+v err=%v", learned, err)
		}
		if service.modelAccessPublishPending.Load() {
			t.Fatal("没写记录时不应推送")
		}
	})
}

package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 试用档记录（订阅不含此模型，见 plan_limits.go）的测试：金样 A（off 与改动前逐格相同，learn 恰好只少被挡的格、补充池成员按规则增加）、
// 闸门的位置与范围、两档规则、迟到的 403、复查单飞、权益变化、暂挡到期、上游异常保险、补充池、渠道受限模型的认定与播种

const (
	planNeon  = "gemini-4-neon"
	planImage = "gemini-3-pro-image"
	planFlash = "gemini-flash-latest"
	planArgon = "gemini-4-argon"
)

// loadPlanGolden 读金样 A
func loadPlanGolden(t *testing.T) planGoldenSnapshot {
	t.Helper()
	data, err := os.ReadFile(planGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	var golden planGoldenSnapshot
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	return golden
}

// planGoldenBlocked 返回场景里被试用档记录挡住的“账户 → 模型”：长记录（不是待复查）与还没到期的暂挡
func planGoldenBlocked() map[string]map[string]bool {
	blocked := make(map[string]map[string]bool)
	for _, account := range planGoldenAccounts() {
		for key, limit := range account.limits {
			if limit.recheck || limit.short && limit.hold <= 0 {
				continue
			}
			if blocked[account.id] == nil {
				blocked[account.id] = make(map[string]bool)
			}
			blocked[account.id][cooldownModelID(key)] = true
		}
	}
	return blocked
}

// TestPlanGoldenOffMatchesBefore TRIAL_PLAN_MODE=off：账户目录里写着试用档记录，选号逐格、模型列表、没有候选时的核对、补充池成员与账户状态
// 都与改动前的代码（金样 A）完全相同
func TestPlanGoldenOffMatchesBefore(t *testing.T) {
	golden := loadPlanGolden(t)
	now := time.Now()
	pool := planGoldenPool(t, now)
	if !pool.SetPlanLimitMode(true) {
		t.Fatal("切到 off 应返回已变化")
	}
	if got := takePlanGoldenSnapshot(t, pool, now); !reflect.DeepEqual(got, golden) {
		for key, cells := range golden.Cells {
			if got.Cells[key] != cells {
				t.Errorf("格 %s：%q，改动前 %q", key, got.Cells[key], cells)
			}
		}
		t.Fatalf("off 与改动前不同：模型列表 %v / %v，补充池 %v / %v", got.Models, golden.Models, got.Extra, golden.Extra)
	}
}

// TestPlanGoldenLearnOnlyBlockedCells TRIAL_PLAN_MODE=learn（默认）：与金样 A 相比，恰好只少“试用档号 × 被挡模型 × generateContent”的格
// （CountTokens、Live、视频、embedContent 不变，多一格少一格都失败）；只有被挡的号能接的模型从号池的模型列表消失，核对结果只有“可接”与
// “模型在列”随之变化、只因试用档接不了的计入 PlanLimited；补充池成员恰好多出有生效记录、还有初始化模型能用的账户；账户状态不变
func TestPlanGoldenLearnOnlyBlockedCells(t *testing.T) {
	golden := loadPlanGolden(t)
	now := time.Now()
	pool := planGoldenPool(t, now)
	got := takePlanGoldenSnapshot(t, pool, now)
	blocked := planGoldenBlocked()
	accounts := planGoldenAccounts()
	changedRows := make(map[string]int)
	for key, before := range golden.Cells {
		parts := strings.Split(key, "|")
		model, method, flag := parts[1], parts[2], parts[3]
		beforeCells, afterCells := strings.Split(before, " "), strings.Split(got.Cells[key], " ")
		if len(afterCells) != len(beforeCells) {
			t.Fatalf("格 %s 的账户数不同", key)
		}
		for index, cell := range beforeCells {
			want := cell
			if method == "generateContent" && blocked[accounts[index].id][model] && (cell == "E" || cell == "C") {
				want = "-"
				if flag == "" {
					changedRows[parts[0]+"|"+model]++
				}
			}
			if afterCells[index] != want {
				t.Errorf("格 %s 账户 %s：%q，期望 %q（改动前 %q）", key, accounts[index].id, afterCells[index], want, cell)
			}
		}
	}
	if len(changedRows) == 0 {
		t.Fatal("场景里应有被挡住的格")
	}
	for scope, before := range golden.Models {
		var want []string
		for _, model := range before {
			row := strings.Split(golden.Cells[scope+"|"+model+"|generateContent|"], " ")
			servers, gone := 0, 0
			for index, cell := range row {
				if cell == "E" || cell == "C" {
					servers++
					if blocked[accounts[index].id][model] {
						gone++
					}
				}
			}
			if servers > 0 && servers == gone {
				continue
			}
			want = append(want, model)
		}
		if want == nil {
			want = []string{}
		}
		if !slices.Equal(got.Models[scope], want) {
			t.Errorf("号池 %s 的模型列表 = %v，期望 %v", scope, got.Models[scope], want)
		}
	}
	for key, before := range golden.Reports {
		want := before
		if gone := changedRows[key]; gone > 0 {
			want.Servable -= gone
			scope, model, _ := strings.Cut(key, "|")
			want.ModelListed = slices.Contains(got.Models[scope], model)
			// 第 1b 步：只因试用档（或只因它与权益不符）接不了时原因写试用档；与方法不符、通道不支持混在一起时为通用说法（见 UnlistedReason）
			switch {
			case want.Method == 0 && want.Unsupported == 0:
				want.Reason = planLimitedUnlistedReason
			case want.Tier == 0 && (want.Method == 0) != (want.Unsupported == 0):
				want.Reason = "no account in this pool can serve this model with its subscription tier and the enabled upstream channels"
			}
		}
		if got.Reports[key] != want {
			t.Errorf("核对 %s = %+v，期望 %+v", key, got.Reports[key], want)
		}
	}
	report := pool.NoCandidateReport(AccountSelection{ModelID: planNeon, Method: "generateContent", Pool: PoolScopePro})
	if report.PlanLimited != 2 || !strings.Contains(report.Text(), "试用档不派=2") {
		t.Errorf("Pro 号池 neon 只因试用档接不了的账户 = %d（%s），期望 2", report.PlanLimited, report.Text())
	}
	if off := pool.NoCandidateReport(AccountSelection{ModelID: planFlash, Method: "generateContent", Pool: PoolScopePro}); strings.Contains(off.Text(), "试用档") {
		t.Errorf("没有试用档的核对摘要不应多出一项：%s", off.Text())
	}
	wantExtra := []string{"plan-free@example.com", "plan-pro-cool@example.com", "plan-pro-short@example.com", "plan-pro-trial@example.com", "plan-ultra-trial@example.com"}
	if !slices.Equal(got.Extra, wantExtra) {
		t.Errorf("补充池成员 = %v，期望 %v（改动前 %v）", got.Extra, wantExtra, golden.Extra)
	}
	for id, before := range golden.Stay {
		want := before
		if slices.Contains(wantExtra, id) {
			want = "0"
		}
		if got.Stay[id] != want {
			t.Errorf("补充池留存 %s = %s，期望 %s", id, got.Stay[id], want)
		}
	}
	if !reflect.DeepEqual(got.Status, golden.Status) {
		t.Errorf("账户状态与改动前不同：%v / %v", got.Status, golden.Status)
	}
}

// planTestPool 建一个 Playground 与 Build 都开、目录相同的账户池（tierPool 的目录加上 Build 目录）
func planTestPool(t *testing.T, tiers map[string]BenefitTier, models ...Model) *AccountPool {
	t.Helper()
	pool := tierPool(t, tiers, func(BenefitTier) []Model { return models })
	return pool
}

// planLearn 用账户当前的目录代际与 now 学到一次
func planLearn(t *testing.T, pool *AccountPool, accountID, modelID string, channel Channel, now time.Time) PlanLearn {
	t.Helper()
	learned, err := pool.LearnPlanLimit(accountID, modelID, channel, pool.ModelAccessGeneration(accountID), now, now)
	if err != nil {
		t.Fatal(err)
	}
	return learned
}

// planVerified 记下账户在模型上的一次成功（checkedAt）
func planVerified(t *testing.T, pool *AccountPool, accountID, scope string, checkedAt time.Time) {
	t.Helper()
	if _, err := pool.MarkModelAccessVerifiedIfGeneration(accountID, scope, pool.ModelAccessGeneration(accountID), checkedAt); err != nil {
		t.Fatal(err)
	}
}

// planAcquire 取一次租约，最多等 5 秒：复查单飞等回归时在这里给出明确的失败，不在选号循环里一直等到包超时
func planAcquire(t *testing.T, pool *AccountPool, selection AccountSelection) (*AccountLease, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pool.AcquireFor(ctx, selection)
}

// TestPlanGatePlainGenerateOnly 闸门只挡不带文件绑定的 generateContent 选号：同号的 CountTokens、Live 照常能选到；绑定文件的选号照常选到它
// （只能用存文件那个号，不挡）；指定账户的 generateContent 返回没有符合条件的账户（不发给 Google）；不限账户的选号不再取到它
func TestPlanGatePlainGenerateOnly(t *testing.T) {
	trial, paid := "plan-gate-trial@example.com", "plan-gate-paid@example.com"
	model := tierModel(planNeon)
	model.Methods = []string{"generateContent", "countTokens", "bidiGenerateContent"}
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, paid: BenefitTierPro}, model)
	now := time.Now()
	if learned := planLearn(t, pool, trial, planNeon, ChannelPlayground, now); !learned.Written || learned.Short || !learned.Confident {
		t.Fatalf("没成功过的号第一次被拒应写有把握的长记录：%+v", learned)
	}
	if seen, err := tierAcquired(t, pool, PoolScopeAll, planNeon, 6); err != nil || !slices.Equal(tierSorted(seen), []string{paid}) {
		t.Fatalf("generateContent 取到 %v（%v），期望只有付费号", tierSorted(seen), err)
	}
	for _, method := range []string{"countTokens", "bidiGenerateContent"} {
		lease, err := pool.AcquireFor(context.Background(), AccountSelection{ModelID: planNeon, Method: method, AccountID: trial})
		if err != nil {
			t.Fatalf("%s 指定试用档号应照常选到：%v", method, err)
		}
		_ = lease.Release()
	}
	if err := pool.BindResource("files/plan-gate", trial); err != nil {
		t.Fatal(err)
	}
	lease, err := pool.AcquireFor(context.Background(), AccountSelection{ModelID: planNeon, Method: "generateContent", ResourceID: "files/plan-gate"})
	if err != nil || lease.Account().ID != trial {
		t.Fatalf("绑定文件的选号应照常选到存文件的号：%v", err)
	}
	_ = lease.Release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if lease, err := pool.AcquireFor(ctx, AccountSelection{ModelID: planNeon, Method: "generateContent", AccountID: trial}); err == nil ||
		!errors.Is(err, ErrNoEligibleAccount) {
		_ = lease.Release()
		t.Fatalf("指定试用档号的 generateContent 应返回没有符合条件的账户：%v", err)
	}
	if !pool.AccountChannelAvailable(trial, AccountSelection{ModelID: planNeon, Method: "countTokens"}) ||
		pool.AccountChannelAvailable(trial, AccountSelection{ModelID: planNeon, Method: "generateContent"}) {
		t.Fatal("同号另一通道判断应只对 generateContent 挡")
	}
}

// TestPlanGateInFlightLease 某号学到试用档时，同号上已经取得的租约照常发出（发送前的校验不看记录），状态口径的冷却不变
func TestPlanGateInFlightLease(t *testing.T) {
	trial := "plan-flight@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon))
	selection := AccountSelection{ModelID: planNeon, Method: "generateContent"}
	lease, err := pool.AcquireFor(context.Background(), selection)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	planLearn(t, pool, trial, planNeon, lease.Channel(), time.Now())
	if err := validateLeaseSelection(lease, selection); err != nil {
		t.Fatalf("已取得的租约发送前不应因记录失败：%v", err)
	}
	if !lease.Account().SupportsModel(planNeon) {
		t.Fatal("SupportsModel 不应看记录")
	}
	if status, _ := pool.StatusOf(trial); status.State == AccountCooldown {
		t.Fatal("学到试用档不应让账户显示冷却")
	}
}

// TestPlanGateBuildOnlyModelStillExists 只在 Build 目录里的模型被试用档挡光时，号池仍认为有这个模型（选号返回没有符合条件的账户，
// 不是模型不存在，不会触发补读目录），模型列表不再列它，核对把它计入 PlanLimited
func TestPlanGateBuildOnlyModelStillExists(t *testing.T) {
	trial := "plan-build@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planFlash))
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	if err := pool.SetBuildCatalog(trial, []Model{{ID: planArgon, Methods: []string{"generateContent"}}}); err != nil {
		t.Fatal(err)
	}
	planLearn(t, pool, trial, planArgon, ChannelBuild, time.Now())
	_, ok, err := pool.TryAcquireFor(context.Background(), AccountSelection{ModelID: planArgon, Method: "generateContent"})
	if ok || errors.Is(err, ErrModelNotFound) {
		t.Fatalf("Build 独有模型被挡光时不应按模型不存在处理：%t %v", ok, err)
	}
	if listed := tierListed(pool, PoolScopeAll, Model{ID: planArgon, Methods: []string{"generateContent"}}); len(listed) != 0 {
		t.Fatalf("只剩试用档号的 Build 独有模型不应列出：%v", listed)
	}
	if report := pool.NoCandidateReport(AccountSelection{ModelID: planArgon, Method: "generateContent"}); report.PlanLimited != 1 || report.ModelListed {
		t.Fatalf("核对 = %+v，期望 PlanLimited 1、不在列", report)
	}
}

// TestPlanLearnGrades 两档：起点（同权益第 3 早的首次被拒）以后没成功过的号第一次被拒记长记录；起点以后成功过的先挡 1 小时，
// 30 分钟内再被拒仍是暂挡，隔 30 分钟以上再被拒转长记录；起点还没形成时看 7 天内成功过没有
func TestPlanLearnGrades(t *testing.T) {
	ids := []string{"plan-g1@example.com", "plan-g2@example.com", "plan-g3@example.com", "plan-g4@example.com", "plan-g5@example.com"}
	tiers := make(map[string]BenefitTier, len(ids))
	for _, id := range ids {
		tiers[id] = BenefitTierPro
	}
	pool := planTestPool(t, tiers, tierModel(planNeon))
	base := time.Now().Add(-4 * time.Hour)
	// 起点还没形成：g5 两天前成功过 → 没把握
	planVerified(t, pool, ids[4], planNeon, base.Add(-48*time.Hour))
	if learned := planLearn(t, pool, ids[4], planNeon, ChannelPlayground, base); !learned.Short || learned.Confident ||
		!learned.Until.Equal(base.Add(time.Hour).UTC()) {
		t.Fatalf("起点没形成、7 天内成功过的号应只挡 1 小时：%+v", learned)
	}
	for index, id := range ids[:3] {
		if learned := planLearn(t, pool, id, planNeon, ChannelPlayground, base.Add(time.Duration(index+1)*time.Minute)); learned.Short || !learned.Confident {
			t.Fatalf("%s 没成功过应记长记录：%+v", id, learned)
		}
	}
	// 起点为第 3 早的首次被拒（g5、g1、g2 → g2 的时刻）；g4 在起点以后成功过 → 没把握
	planVerified(t, pool, ids[3], planNeon, base.Add(10*time.Minute))
	first := base.Add(20 * time.Minute)
	if learned := planLearn(t, pool, ids[3], planNeon, ChannelPlayground, first); !learned.Short || learned.Confident {
		t.Fatalf("起点以后成功过的号第一次应只挡 1 小时：%+v", learned)
	}
	if learned := planLearn(t, pool, ids[3], planNeon, ChannelPlayground, first.Add(10*time.Minute)); !learned.Short || !learned.Renewed {
		t.Fatalf("30 分钟内再被拒应仍是暂挡：%+v", learned)
	}
	if learned := planLearn(t, pool, ids[3], planNeon, ChannelPlayground, first.Add(40*time.Minute)); learned.Short {
		t.Fatalf("隔 30 分钟以上再被拒应转长记录：%+v", learned)
	} else if want := first.Add(40*time.Minute + 7*24*time.Hour).UTC(); !learned.Until.Equal(want) {
		t.Fatalf("长记录复查日 = %s，期望 %s", learned.Until, want)
	}
	limits := pool.PlanLimitsOf(ids[3])
	if limit := limits[planNeon]; limit.Count != 3 || !limit.FirstAt.Equal(first.UTC()) || limit.Source != PlanSourceDenied {
		t.Fatalf("记录 = %+v", limit)
	}
	// Build 另记一格（按通道分开记）
	if learned := planLearn(t, pool, ids[0], planNeon, ChannelBuild, base.Add(time.Hour)); learned.Key != "build:"+planNeon {
		t.Fatalf("Build 的键 = %q", learned.Key)
	}
	if len(pool.PlanLimitsOf(ids[0])) != 2 {
		t.Fatalf("两个通道应各一格：%v", pool.PlanLimitsOf(ids[0]))
	}
}

// TestPlanLearnSkipsLateDenial 租约取得以后被清除过、或目录与权益变了，迟到的 403 不写记录（免得把刚清掉的写回去）
func TestPlanLearnSkipsLateDenial(t *testing.T) {
	trial := "plan-late@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon), tierModel(planFlash))
	leasedAt := time.Now().Add(-time.Minute)
	generation := pool.ModelAccessGeneration(trial)
	planLearn(t, pool, trial, planNeon, ChannelPlayground, leasedAt.Add(-time.Hour))
	if cleared, err := pool.ClearPlanLimits(trial, nil, time.Now()); err != nil || cleared != 1 {
		t.Fatalf("清除 = %d（%v）", cleared, err)
	}
	learned, err := pool.LearnPlanLimit(trial, planNeon, ChannelPlayground, generation, leasedAt, time.Now())
	if err != nil || learned.Written || learned.Skip == "" {
		t.Fatalf("清除之前取得的租约迟到的 403 不应写：%+v（%v）", learned, err)
	}
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{tierModel(planNeon)}); err != nil {
		t.Fatal(err)
	}
	learned, err = pool.LearnPlanLimit(trial, planNeon, ChannelPlayground, generation, time.Now(), time.Now())
	if err != nil || learned.Written {
		t.Fatalf("目录变了之后旧代际的 403 不应写：%+v（%v）", learned, err)
	}
	if len(pool.PlanLimitsOf(trial)) != 0 {
		t.Fatal("不应有记录")
	}
}

// TestPlanRecheckSingleFlight 长记录到期后等目录同步标为待复查，同号同格只放一个请求出去：它在途期间其余请求照挡；它以别的结局结束就收回，
// 下一个请求再放；以 403 结束续期（又挡住）；成功就清。复查天数为 0 时不复查
func TestPlanRecheckSingleFlight(t *testing.T) {
	trial := "plan-recheck@example.com"
	model := tierModel(planNeon)
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, model)
	old := time.Now().Add(-8 * 24 * time.Hour)
	planLearn(t, pool, trial, planNeon, ChannelPlayground, old)
	pool.SetPlanRecheckDays(0)
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{model}); err != nil {
		t.Fatal(err)
	}
	if pool.PlanLimitsOf(trial)[planNeon].Recheck {
		t.Fatal("复查天数为 0 时不应标为待复查")
	}
	pool.SetPlanRecheckDays(7)
	if _, err := tierAcquired(t, pool, PoolScopeAll, planNeon, 1); !errors.Is(err, ErrNoEligibleAccount) {
		t.Fatalf("到期但还没目录同步时应照挡：%v", err)
	}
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
	if _, ok, err := pool.TryAcquireFor(context.Background(), selection); ok {
		t.Fatalf("复查在途期间其余请求应照挡：%t %v", ok, err)
	}
	if err := probe.Release(); err != nil {
		t.Fatal(err)
	}
	probe, err = planAcquire(t, pool, selection)
	if err != nil {
		t.Fatalf("复查以别的结局结束后下一个请求应再放：%v", err)
	}
	if learned, err := pool.LearnPlanLimit(trial, planNeon, probe.Channel(), probe.ModelAccessGeneration(), probe.CheckedAt(), time.Now()); err != nil ||
		!learned.Written || learned.Short || !learned.Renewed {
		t.Fatalf("复查以 403 结束应续期：%+v（%v）", learned, err)
	}
	_ = probe.Release()
	if limit := pool.PlanLimitsOf(trial)[planNeon]; limit.Recheck {
		t.Fatal("续期后不应再是待复查")
	}
	if _, ok, _ := pool.TryAcquireFor(context.Background(), selection); ok {
		t.Fatal("续期后应照挡")
	}
	// 再到期、复查成功：清掉
	planLearn(t, pool, trial, planNeon, ChannelPlayground, old)
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{model}); err != nil {
		t.Fatal(err)
	}
	probe, err = planAcquire(t, pool, selection)
	if err != nil {
		t.Fatal(err)
	}
	if cleared, err := pool.PlanLimitSucceeded(trial, planNeon, probe.Channel(), probe.CheckedAt()); err != nil || !cleared {
		t.Fatalf("复查成功应清：%t %v", cleared, err)
	}
	_ = probe.Release()
	if len(pool.PlanLimitsOf(trial)) != 0 {
		t.Fatal("成功后不应有记录")
	}
}

// TestPlanSuccessClearsOnlyLaterLease 成功清记录只认租约晚于最近一次被拒的；没有记录的成功不写运行态
func TestPlanSuccessClearsOnlyLaterLease(t *testing.T) {
	trial := "plan-success@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon))
	if cleared, err := pool.PlanLimitSucceeded(trial, planNeon, ChannelPlayground, time.Now()); cleared || err != nil {
		t.Fatalf("没有记录时不应清：%t %v", cleared, err)
	}
	deniedAt := time.Now()
	planLearn(t, pool, trial, planNeon, ChannelPlayground, deniedAt)
	if cleared, _ := pool.PlanLimitSucceeded(trial, planNeon, ChannelPlayground, deniedAt.Add(-time.Second)); cleared {
		t.Fatal("租约早于最近一次被拒的成功不应清")
	}
	if cleared, _ := pool.PlanLimitSucceeded(trial, planNeon, ChannelBuild, deniedAt.Add(time.Second)); cleared {
		t.Fatal("另一通道的成功不应清这一格")
	}
	if cleared, _ := pool.PlanLimitSucceeded(trial, planNeon, ChannelPlayground, deniedAt.Add(time.Second)); !cleared {
		t.Fatal("租约晚于最近一次被拒的成功应清")
	}
}

// TestPlanTierChangeClears 权益档变了清这个号的全部记录并写下清除时间；同权益的目录同步不清
func TestPlanTierChangeClears(t *testing.T) {
	trial := "plan-tier@example.com"
	model := tierModel(planNeon)
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, model)
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now())
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{model}); err != nil || len(pool.PlanLimitsOf(trial)) != 1 {
		t.Fatalf("同权益的目录同步不应清：%v", err)
	}
	if err := pool.SetCatalog(trial, BenefitTierUltra, []Model{model}); err != nil {
		t.Fatal(err)
	}
	if len(pool.PlanLimitsOf(trial)) != 0 {
		t.Fatal("权益档变了应清全部记录")
	}
	account, _ := pool.Account(trial)
	pool.mu.Lock()
	clearedAt := account.runtime.PlanClearedAt
	pool.mu.Unlock()
	if clearedAt.IsZero() {
		t.Fatal("清除应写下最近一次清除时间")
	}
}

// TestPlanShortHoldExpires 暂挡到期没有别的事件：到期时账户重新成为候选，按版本缓存的模型列表随之恢复
func TestPlanShortHoldExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		trial, other := "plan-short@example.com", "plan-short-other@example.com"
		pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, other: BenefitTierPro}, tierModel(planFlash))
		if err := pool.SetCatalog(trial, BenefitTierPro, []Model{tierModel(planFlash), tierModel(planNeon)}); err != nil {
			t.Fatal(err)
		}
		planVerified(t, pool, trial, planNeon, time.Now().Add(-time.Hour))
		if learned := planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now()); !learned.Short {
			t.Fatalf("成功过的号应只挡 1 小时：%+v", learned)
		}
		neon := Model{ID: planNeon, Methods: []string{"generateContent"}}
		if listed := tierListed(pool, PoolScopeAll, neon); len(listed) != 0 {
			t.Fatalf("暂挡期间只剩它能接的模型不应列出：%v", listed)
		}
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		if listed := tierListed(pool, PoolScopeAll, neon); !slices.Equal(listed, []string{planNeon}) {
			t.Fatalf("暂挡到期后应重新列出：%v", listed)
		}
		if seen, err := tierAcquired(t, pool, PoolScopeAll, planNeon, 1); err != nil || !seen[trial] {
			t.Fatalf("暂挡到期后应重新可选：%v %v", seen, err)
		}
	})
}

// TestPlanShortExpiryWaitsForWake 暂挡过了 Until、计时器回调还没拿到账户池锁时（这里停掉计时器模拟回调在等锁），闸门仍按挡住算：
// 逐个账户核对与候选索引一致（没有候选、不作废候选索引、不当成可重试）；回调执行后这个号重新成为候选
func TestPlanShortExpiryWaitsForWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		trial := "plan-short-wake@example.com"
		pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon))
		planVerified(t, pool, trial, planNeon, time.Now().Add(-time.Hour))
		if learned := planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now()); !learned.Short {
			t.Fatalf("成功过的号应只挡 1 小时：%+v", learned)
		}
		selection := AccountSelection{ModelID: planNeon, Method: "generateContent"}
		if lease, ok, err := pool.TryAcquireFor(context.Background(), selection); ok || err != nil {
			t.Fatalf("暂挡期间应挡住：%v %v", lease, err)
		}
		pool.mu.Lock()
		if pool.plan.wake == nil || !pool.plan.wake.Stop() {
			pool.mu.Unlock()
			t.Fatal("暂挡应有到期计时器")
		}
		pool.mu.Unlock()
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		pool.mu.Lock()
		report := pool.noCandidateReportLocked(selection, time.Now())
		pool.mu.Unlock()
		if report.BruteCandidates != 0 || report.IndexCandidates != 0 || report.Rebuilt || report.Recheckable() {
			t.Fatalf("计时器处理之前逐个核对应与候选索引一致：%s", report.Text())
		}
		if report.PlanLimited != 1 {
			t.Fatalf("原因计数应仍算试用档：%s", report.Text())
		}
		if lease, ok, err := pool.TryAcquireFor(context.Background(), selection); ok || err != nil {
			t.Fatalf("计时器处理之前仍应挡住：%v %v", lease, err)
		}
		pool.planWakeFired()
		lease, ok, err := pool.TryAcquireFor(context.Background(), selection)
		if !ok || err != nil || lease.Account().ID != trial {
			t.Fatalf("计时器处理之后应重新可选：%v %v", ok, err)
		}
		_ = lease.Release()
		pool.mu.Lock()
		_, pending := pool.plan.short[pool.byID[trial]]
		pool.mu.Unlock()
		if pending {
			t.Fatal("计时器处理之后不应再留暂挡计时")
		}
	})
}

// TestPlanGuardRevertsBatch 上游异常保险：同一模型 10 分钟内 20 个号新学到、其中 5 个 24 小时内成功过：这一批全部撤回成 1 小时（已写盘的
// 也撤回），之后 1 小时内新学到的只挡 1 小时；24 小时内第二次触发时有把握的号照常记长记录，没把握的仍 1 小时；播种不计入
func TestPlanGuardRevertsBatch(t *testing.T) {
	tiers := make(map[string]BenefitTier)
	var ids []string
	for index := range 46 {
		id := "plan-guard-" + string(rune('a'+index/26)) + string(rune('a'+index%26)) + "@example.com"
		ids = append(ids, id)
		tiers[id] = BenefitTierPro
	}
	pool := planTestPool(t, tiers, tierModel(planNeon))
	now := time.Now()
	// 播种不计入保险
	for _, id := range ids[40:46] {
		if _, err := pool.SeedPlanLimits(id, []PlanSeed{{ModelID: planNeon, Channel: ChannelPlayground, FirstAt: now, LastAt: now, Count: 2}}, nil, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids[:5] {
		planVerified(t, pool, id, planNeon, now.Add(-time.Hour))
	}
	var trigger *PlanGuardTrigger
	for index, id := range ids[:20] {
		learned := planLearn(t, pool, id, planNeon, ChannelPlayground, now.Add(time.Duration(index)*time.Second))
		if learned.Guard != nil {
			trigger = learned.Guard
			if index != 19 {
				t.Fatalf("第 %d 个就触发了", index+1)
			}
		}
	}
	if trigger == nil || trigger.Accounts != 20 || trigger.Succeeded != 5 || trigger.Reverted != 20 || trigger.Second {
		t.Fatalf("保险 = %+v", trigger)
	}
	pool.WaitBackground()
	for _, id := range ids[:20] {
		if limit := pool.PlanLimitsOf(id)[planNeon]; !limit.Short {
			t.Fatalf("%s 应撤回成 1 小时暂挡：%+v", id, limit)
		}
	}
	if learned := planLearn(t, pool, ids[20], planNeon, ChannelPlayground, now.Add(time.Minute)); !learned.Short || !learned.Guarded {
		t.Fatalf("保险期间新学到的应只挡 1 小时：%+v", learned)
	}
	// 2 小时后（保险已过）第二次触发：有把握的照常记长记录
	later := now.Add(2 * time.Hour)
	for _, id := range ids[:5] {
		planVerified(t, pool, id, planNeon, later.Add(-time.Minute))
	}
	var second *PlanGuardTrigger
	for index, id := range ids[21:40] {
		learned := planLearn(t, pool, id, planNeon, ChannelPlayground, later.Add(time.Duration(index)*time.Second))
		if learned.Guard != nil {
			second = learned.Guard
		}
	}
	for index, id := range ids[:5] {
		if learned := planLearn(t, pool, id, planNeon, ChannelPlayground, later.Add(time.Duration(30+index)*time.Second)); learned.Guard != nil {
			second = learned.Guard
		}
	}
	if second == nil || !second.Second {
		t.Fatalf("第二次触发 = %+v", second)
	}
	pool.WaitBackground()
	if learned := planLearn(t, pool, ids[39], planNeon, ChannelPlayground, later.Add(time.Minute)); learned.Short || !learned.Guarded && !learned.Confident {
		t.Fatalf("第二次触发后有把握的号应照常记长记录：%+v", learned)
	}
}

// TestPlanExtraPoolMembership 补充池：试用档 Pro 只有 neon 记录、没有任何冷却时是补充池成员，借给默认地址跑别的模型，neon 永不派给它；
// 记录清除后按“冷却已结束”离开；EXTRA_POOL=false 与 TRIAL_PLAN_MODE=off 时不是成员
func TestPlanExtraPoolMembership(t *testing.T) {
	trial, free := "plan-extra-trial@example.com", "plan-extra-free@example.com"
	tiers := map[string]BenefitTier{trial: BenefitTierPro, free: BenefitTierFree}
	pool := tierPool(t, tiers, func(tier BenefitTier) []Model {
		if tier == BenefitTierPro {
			return []Model{tierModel(planFlash), tierModel(planNeon)}
		}
		return []Model{tierModel(planFlash)}
	})
	pool.SetPoolRules(false, true)
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, DefaultPaid: true})
	usable := []string{planFlash}
	now := time.Now()
	if members := pool.ExtraMembers(now, 15*time.Minute, usable); len(members) != 0 {
		t.Fatalf("没有记录时不应有成员：%v", members)
	}
	planLearn(t, pool, trial, planNeon, ChannelPlayground, now)
	members := pool.ExtraMembers(now, 15*time.Minute, usable)
	if len(members) != 1 || members[0].ID != trial || members[0].Home != PoolScopePro {
		t.Fatalf("试用档 Pro 应是补充池成员：%v", members)
	}
	for range 4 {
		lease, err := pool.AcquireFor(ContextWithPoolScope(context.Background(), PoolScopeExtra),
			AccountSelection{ModelID: planFlash, Method: "generateContent", Pool: PoolScopeExtra, AccountID: trial})
		if err != nil {
			t.Fatalf("应能借去跑别的模型：%v", err)
		}
		_ = lease.Release()
	}
	if _, ok, err := pool.TryAcquireFor(ContextWithPoolScope(context.Background(), PoolScopeExtra),
		AccountSelection{ModelID: planNeon, Method: "generateContent", Pool: PoolScopeExtra}); ok {
		t.Fatalf("借出时 neon 不应派给它：%t %v", ok, err)
	}
	pool.SetPlanLimitMode(true)
	if states := pool.ExtraMemberStates([]string{trial}, now, 0, usable); states[trial] != ExtraRecovered {
		t.Fatalf("off 时不应是成员：%v", states)
	}
	pool.SetPlanLimitMode(false)
	pool.SetExtraPoolRules(ExtraPoolRules{})
	if members := pool.ExtraMembers(now, 15*time.Minute, usable); members != nil {
		t.Fatalf("EXTRA_POOL=false 时不应有成员：%v", members)
	}
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, DefaultPaid: true})
	if _, err := pool.ClearPlanLimits(trial, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if states := pool.ExtraMemberStates([]string{trial}, time.Now(), 0, usable); states[trial] != ExtraRecovered {
		t.Fatalf("记录清除后应按冷却已结束离开：%v", states)
	}
}

// TestPlanRestrictedModels 认定口径：渠道受限模型按权益分开算，至少 3 个同权益的号被拒、同权益有号在起点以后成功过且自己没被拒、
// 权益规则与目录允许这个权益；Free、Plus 的记录只挡它自己那一格；付费 Pro 在只限 Ultra 的模型上被拒不认定试用档
func TestPlanRestrictedModels(t *testing.T) {
	pros := []string{"plan-r1@example.com", "plan-r2@example.com", "plan-r3@example.com", "plan-r4@example.com"}
	plus := []string{"plan-rp1@example.com", "plan-rp2@example.com", "plan-rp3@example.com", "plan-rp4@example.com"}
	tiers := map[string]BenefitTier{}
	for _, id := range pros {
		tiers[id] = BenefitTierPro
	}
	for _, id := range plus {
		tiers[id] = BenefitTierPlus
	}
	pool := tierPool(t, tiers, func(tier BenefitTier) []Model {
		if tier == BenefitTierPlus {
			return []Model{tierModel(planArgon)}
		}
		return []Model{tierModel(planNeon), tierModel(planArgon), tierModel("gemini-4-carbon")}
	})
	pool.SetModelTierRules(nil, nil)
	now := time.Now().Add(-time.Hour)
	// Plus 在 argon 上被拒（rp4 起点以后成功过、自己没被拒）：只挡它自己那一格，试用档 Pro 照样能派 argon；Plus 不参与渠道受限模型
	for _, id := range plus[:3] {
		planLearn(t, pool, id, planArgon, ChannelPlayground, now)
	}
	planVerified(t, pool, plus[3], planArgon, now.Add(time.Minute))
	planLearn(t, pool, pros[0], planNeon, ChannelPlayground, now)
	if seen, err := tierAcquired(t, pool, PoolScopeAll, planArgon, 8); err != nil || !seen[pros[0]] || seen[plus[0]] {
		t.Fatalf("argon 取到 %v（%v）", tierSorted(seen), err)
	}
	if len(pool.PlanRestrictedModels(BenefitTierPlus)) != 0 {
		t.Fatal("Plus 不参与渠道受限模型")
	}
	// 同权益只有 2 个号被拒：不进集合
	planLearn(t, pool, pros[1], planNeon, ChannelPlayground, now.Add(time.Minute))
	planVerified(t, pool, pros[3], planNeon, now.Add(30*time.Minute))
	if restricted := pool.PlanRestrictedModels(BenefitTierPro); len(restricted) != 0 {
		t.Fatalf("只有 2 个号被拒不应进集合：%v", restricted)
	}
	planLearn(t, pool, pros[2], planNeon, ChannelPlayground, now.Add(2*time.Minute))
	if restricted := pool.PlanRestrictedModels(BenefitTierPro); !slices.Equal(restricted, []string{planNeon}) {
		t.Fatalf("3 个号被拒、有号起点以后成功过应进集合：%v", restricted)
	}
	if !pool.PlanTrialMeasured(pros[0]) || pool.PlanTrialMeasured(pros[3]) || pool.PlanTrialMeasured(plus[0]) || len(pool.PlanRestrictedModels(BenefitTierPlus)) != 0 {
		t.Fatal("试用档（已实测）认定不对")
	}
	// 付费 Pro 在 carbon（只限 Ultra）上被拒：没人成功 → 不进集合，也不认定试用档；neon 照常派给 r4
	for _, id := range pros {
		planLearn(t, pool, id, "gemini-4-carbon", ChannelPlayground, now.Add(5*time.Minute))
	}
	if restricted := pool.PlanRestrictedModels(BenefitTierPro); slices.Contains(restricted, "gemini-4-carbon") {
		t.Fatalf("同权益没人成功的模型不应进集合：%v", restricted)
	}
	if pool.PlanTrialMeasured(pros[3]) {
		t.Fatal("只在 carbon 上被拒的付费 Pro 不应认定为试用档")
	}
	if seen, err := tierAcquired(t, pool, PoolScopeAll, planNeon, 4); err != nil || !slices.Equal(tierSorted(seen), []string{pros[3]}) {
		t.Fatalf("neon 应照常派给付费 Pro：%v（%v）", tierSorted(seen), err)
	}
	// 写进 ULTRA_ONLY_MODELS 的模型不进 Pro 的集合
	pool.SetModelTierRules([]string{planNeon}, nil)
	if restricted := pool.PlanRestrictedModels(BenefitTierPro); len(restricted) != 0 {
		t.Fatalf("ULTRA_ONLY_MODELS 里的模型不应进 Pro 的集合：%v", restricted)
	}
}

// TestPlanSeedLimits 播种：最近一次被拒在复查天数内的记长记录（挡到最近一次加复查天数），只被拒过 1 次且起点以后成功过的只挡 1 小时，
// 更早的记下并标成待复查；只补最近一次被拒晚于清除时间、还没有记录的格；ladder 只删有记录的格上它认出的阶梯冷却；跑两次结果一样
func TestPlanSeedLimits(t *testing.T) {
	trial, paid := "plan-seed@example.com", "plan-seed-paid@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, paid: BenefitTierPro}, tierModel(planNeon), tierModel(planImage), tierModel(planFlash))
	now := time.Now()
	origin := now.Add(-48 * time.Hour)
	planVerified(t, pool, paid, planNeon, origin.Add(time.Hour))
	ladder := func(_ string, cooldown CooldownState) bool { return strings.HasPrefix(cooldown.Reason, "ladder") }
	for _, item := range []struct {
		id, key string
	}{{trial, planNeon}, {trial, "build:" + planNeon}, {trial, planFlash}, {paid, planNeon}} {
		if err := pool.MarkCooldownIfGeneration(item.id, item.key, pool.ModelAccessGeneration(item.id), now.Add(-time.Minute), now.Add(6*time.Hour), "ladder"); err != nil {
			t.Fatal(err)
		}
	}
	seeds := []PlanSeed{
		{ModelID: planNeon, Channel: ChannelPlayground, FirstAt: now.Add(-30 * time.Hour), LastAt: now.Add(-2 * time.Hour), Count: 5, Origin: origin},
		{ModelID: planImage, Channel: ChannelPlayground, FirstAt: now.Add(-20 * 24 * time.Hour), LastAt: now.Add(-10 * 24 * time.Hour), Count: 3, Origin: origin},
	}
	result, err := pool.SeedPlanLimits(trial, seeds, ladder, now)
	if err != nil || result.Written != 2 || result.Recheck != 1 || result.Ladders != 1 {
		t.Fatalf("播种 = %+v（%v）", result, err)
	}
	limits := pool.PlanLimitsOf(trial)
	if limit := limits[planNeon]; limit.Short || limit.Recheck || !limit.Until.Equal(now.Add(-2*time.Hour+7*24*time.Hour).UTC()) || limit.Source != PlanSourceSeed {
		t.Fatalf("neon = %+v", limit)
	}
	if limit := limits[planImage]; !limit.Recheck {
		t.Fatalf("3-pro-image 应待复查：%+v", limit)
	}
	status, _ := pool.StatusOf(trial)
	if _, kept := status.Cooldowns["build:"+planNeon]; !kept {
		t.Fatal("登记里没有的通道（Build）的冷却不应删")
	}
	if _, kept := status.Cooldowns[planFlash]; !kept {
		t.Fatal("没有记录的格的冷却不应删")
	}
	if _, kept := status.Cooldowns[planNeon]; kept {
		t.Fatal("有记录的格上认出的阶梯冷却应删")
	}
	if again, err := pool.SeedPlanLimits(trial, seeds, ladder, now); err != nil || again.Written != 0 || again.Ladders != 0 || again.Existing != 2 {
		t.Fatalf("跑第二次 = %+v（%v）", again, err)
	}
	if !reflect.DeepEqual(pool.PlanLimitsOf(trial), limits) {
		t.Fatal("跑第二次结果应一样")
	}
	// 只被拒过 1 次、起点以后成功过：只挡 1 小时（从最近一次被拒起算）
	last := now.Add(-20 * time.Minute)
	result, err = pool.SeedPlanLimits(paid, []PlanSeed{{ModelID: planNeon, Channel: ChannelPlayground, FirstAt: last, LastAt: last, Count: 1, Origin: origin}}, nil, now)
	if err != nil || result.Short != 1 {
		t.Fatalf("没把握的播种 = %+v（%v）", result, err)
	}
	if limit := pool.PlanLimitsOf(paid)[planNeon]; !limit.Short || !limit.Until.Equal(last.Add(time.Hour).UTC()) {
		t.Fatalf("没把握的号只挡 1 小时：%+v", limit)
	}
	if status, _ := pool.StatusOf(paid); status.Cooldowns[planNeon].Until.IsZero() {
		t.Fatal("ladder 为空（off）时不删阶梯冷却")
	}
	// 清除之后不复活
	if _, err := pool.ClearPlanLimits(trial, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if again, err := pool.SeedPlanLimits(trial, seeds, ladder, time.Now()); err != nil || again.Written != 0 || again.Cleared != 2 {
		t.Fatalf("清除后再播种 = %+v（%v）", again, err)
	}
}

// TestPlanRuntimeSyncFromDisk 别的进程写了运行态里的试用档记录：本进程同步回来时闸门立即按它（候选与按版本缓存的模型列表重建）
func TestPlanRuntimeSyncFromDisk(t *testing.T) {
	trial := "plan-sync@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon))
	neon := Model{ID: planNeon, Methods: []string{"generateContent"}}
	if listed := tierListed(pool, PoolScopeAll, neon); len(listed) != 1 {
		t.Fatalf("开始时应列出：%v", listed)
	}
	account, _ := pool.Account(trial)
	data, err := os.ReadFile(account.RuntimePath)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	last := time.Now().UTC()
	state["plan_limits"] = map[string]any{planNeon: map[string]any{"first_at": last, "last_at": last, "count": 1}}
	data, _ = json.Marshal(state)
	if err := os.WriteFile(account.RuntimePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pool.refreshAccountRuntime(context.Background(), account); err != nil {
		t.Fatal(err)
	}
	if listed := tierListed(pool, PoolScopeAll, neon); len(listed) != 0 {
		t.Fatalf("同步回来后应按记录挡：%v", listed)
	}
}

// TestPlanGoldenBRequestsUnchanged 金样 B：权益请求与目录请求（方法、路径、请求头、请求体，含第二次同步带上的权益请求头）与改动前逐字节相同
func TestPlanGoldenBRequestsUnchanged(t *testing.T) {
	data, err := os.ReadFile(planGoldenBPath)
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string][]string
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	if got := takePlanGoldenB(t); !reflect.DeepEqual(got, golden) {
		t.Fatalf("请求与改动前不同：\n%v\n改动前：\n%v", got, golden)
	}
}

// TestPlanWarmWorkerUnservable 常驻 Worker 的替换：试用档记录挡住的模型算这个账户接不了（替换这个模型的 Worker 时优先换掉它），不算冷却；
// 能用的模型照常；TRIAL_PLAN_MODE=off 时与改动前相同
func TestPlanWarmWorkerUnservable(t *testing.T) {
	trial := "plan-warm@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon), tierModel(planFlash))
	if state := pool.WarmWorkerStates([]string{trial}, planNeon, 0)[trial]; state.Unservable || state.Cooling {
		t.Fatalf("没有记录时 = %+v", state)
	}
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now())
	if state := pool.WarmWorkerStates([]string{trial}, planNeon, 0)[trial]; !state.Unservable || state.Cooling || state.Dead {
		t.Fatalf("被挡的模型应算接不了、不算冷却：%+v", state)
	}
	if state := pool.WarmWorkerStates([]string{trial}, planFlash, 0)[trial]; state.Unservable {
		t.Fatalf("能用的模型照常：%+v", state)
	}
	pool.SetPlanLimitMode(true)
	if state := pool.WarmWorkerStates([]string{trial}, planNeon, 0)[trial]; state.Unservable {
		t.Fatalf("off 时与改动前相同：%+v", state)
	}
}

// TestPlanWarmCoverage 预热覆盖数（PreferWarmPool 的排序依据）不计试用档记录挡住的模型：同权益里能接的模型多的排前；off 时与改动前相同
func TestPlanWarmCoverage(t *testing.T) {
	trial, paid := "plan-cover-a@example.com", "plan-cover-b@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, paid: BenefitTierPro}, tierModel(planNeon), tierModel(planFlash))
	if order := pool.PreferWarmPool([]string{trial, paid}); !slices.Equal(order, []string{trial, paid}) {
		t.Fatalf("覆盖数相同时按原顺序：%v", order)
	}
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now())
	if order := pool.PreferWarmPool([]string{trial, paid}); !slices.Equal(order, []string{paid, trial}) {
		t.Fatalf("被挡的模型不计入覆盖数：%v", order)
	}
	pool.SetPlanLimitMode(true)
	if order := pool.PreferWarmPool([]string{trial, paid}); !slices.Equal(order, []string{trial, paid}) {
		t.Fatalf("off 时与改动前相同：%v", order)
	}
}

// TestPlanRecheckProbeKeepsListing 复查在途不改按版本缓存的模型列表通道：只有这个试用档号能接 neon，复查在途期间别的账户目录变化让版本加一、
// 缓存重算，模型照常列出、补充池借用照常算本路由能接，没有候选时的核对仍算在列（并发请求得到“在列、暂时没有账户”）；复查以别的结局
// 结束（只释放租约、不加版本）后同样照常，下一个请求再放一个复查
func TestPlanRecheckProbeKeepsListing(t *testing.T) {
	trial, other := "plan-probe-list@example.com", "plan-probe-other@example.com"
	neon := tierModel(planNeon)
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, other: BenefitTierPro}, tierModel(planFlash))
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{tierModel(planFlash), neon}); err != nil {
		t.Fatal(err)
	}
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now().Add(-8*24*time.Hour))
	if listed := tierListed(pool, PoolScopeAll, neon); len(listed) != 0 {
		t.Fatalf("长记录挡住、只剩它能接时不应列出：%v", listed)
	}
	if err := pool.SetCatalog(trial, BenefitTierPro, []Model{tierModel(planFlash), neon}); err != nil {
		t.Fatal(err)
	}
	if !pool.PlanLimitsOf(trial)[planNeon].Recheck {
		t.Fatal("目录同步后应为待复查")
	}
	selection := AccountSelection{ModelID: planNeon, Method: "generateContent"}
	probe, err := planAcquire(t, pool, selection)
	if err != nil {
		t.Fatalf("待复查时应放一个请求：%v", err)
	}
	if err := pool.SetCatalog(other, BenefitTierPro, []Model{tierModel(planFlash), tierModel(planArgon)}); err != nil {
		t.Fatal(err)
	}
	if listed := tierListed(pool, PoolScopeAll, neon); !slices.Equal(listed, []string{planNeon}) {
		t.Fatalf("复查在途期间模型应照常列出：%v", listed)
	}
	if !pool.ModelGenerationServableIn(PoolScopeAll, planNeon) {
		t.Fatal("复查在途期间应照常算号池能接")
	}
	if _, ok, _ := pool.TryAcquireFor(context.Background(), selection); ok {
		t.Fatal("复查在途期间其余请求应照挡")
	}
	if report := pool.NoCandidateReport(selection); !report.ModelListed {
		t.Fatalf("复查在途期间没有候选的核对应算在列：%+v", report)
	}
	if err := probe.Release(); err != nil {
		t.Fatal(err)
	}
	if !pool.ModelGenerationServableIn(PoolScopeAll, planNeon) || !slices.Equal(tierListed(pool, PoolScopeAll, neon), []string{planNeon}) {
		t.Fatal("复查以别的结局结束后应照常列出")
	}
	again, ok, _ := pool.TryAcquireFor(context.Background(), selection)
	if !ok {
		t.Fatal("复查以别的结局结束后下一个请求应再放")
	}
	_ = again.Release()
}

// TestPlanGuardNeedsSucceeded 上游异常保险的反例：10 分钟内 20 个号新学到、其中只有 4 个 24 小时内成功过（升级当天正常学到的样子）：
// 不触发，有把握的号照常记长记录
func TestPlanGuardNeedsSucceeded(t *testing.T) {
	tiers := make(map[string]BenefitTier)
	var ids []string
	for index := range 20 {
		id := "plan-guard-neg-" + string(rune('a'+index)) + "@example.com"
		ids = append(ids, id)
		tiers[id] = BenefitTierPro
	}
	pool := planTestPool(t, tiers, tierModel(planNeon))
	now := time.Now()
	for _, id := range ids[:4] {
		planVerified(t, pool, id, planNeon, now.Add(-time.Hour))
	}
	for index, id := range ids {
		if learned := planLearn(t, pool, id, planNeon, ChannelPlayground, now.Add(time.Duration(index)*time.Second)); learned.Guard != nil {
			t.Fatalf("只有 4 个成功过不应触发保险：%+v", learned.Guard)
		}
	}
	pool.WaitBackground()
	for _, id := range ids[4:] {
		if limit := pool.PlanLimitsOf(id)[planNeon]; limit.Short {
			t.Fatalf("%s 有把握，应记长记录：%+v", id, limit)
		}
	}
}

// TestPlanSuccessClearVoidsEarlierLease 成功清掉记录时写下清除时间：比成功的租约更早取得的租约迟到的 403 不把刚清掉的写回
func TestPlanSuccessClearVoidsEarlierLease(t *testing.T) {
	trial := "plan-success-late@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro}, tierModel(planNeon))
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now().Add(-time.Hour))
	generation := pool.ModelAccessGeneration(trial)
	earlier, later := time.Now().Add(-2*time.Second), time.Now().Add(-time.Second)
	if cleared, err := pool.PlanLimitSucceeded(trial, planNeon, ChannelPlayground, later); err != nil || !cleared {
		t.Fatalf("租约晚于最近一次被拒的成功应清：%t %v", cleared, err)
	}
	learned, err := pool.LearnPlanLimit(trial, planNeon, ChannelPlayground, generation, earlier, time.Now())
	if err != nil || learned.Written || learned.Skip == "" {
		t.Fatalf("成功清除之前取得的租约迟到的 403 不应写：%+v（%v）", learned, err)
	}
	if len(pool.PlanLimitsOf(trial)) != 0 {
		t.Fatalf("不应写回：%v", pool.PlanLimitsOf(trial))
	}
}

// TestPlanGateAlias 按别名选号：记录按正式模型 ID 记，别名的 generateContent 选号同样挡住它（指定它时没有符合条件的账户），另一个号照常接
func TestPlanGateAlias(t *testing.T) {
	trial, paid := "plan-alias-trial@example.com", "plan-alias-paid@example.com"
	const alias = "gemini-neon-latest"
	model := tierModel(planNeon)
	model.CapabilityOptions = map[string][]string{"aliases": {alias}}
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, paid: BenefitTierPro}, model)
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now())
	selection := AccountSelection{ModelID: alias, Method: "generateContent", AccountID: trial}
	if _, ok, _ := pool.TryAcquireFor(context.Background(), selection); ok {
		t.Fatal("按别名指定被挡的号不应取到")
	}
	if seen, err := tierAcquired(t, pool, PoolScopeAll, alias, 4); err != nil || seen[trial] || !seen[paid] {
		t.Fatalf("按别名选号应只取到另一个号：%v %v", tierSorted(seen), err)
	}
	selection.AccountID = paid
	lease, ok, _ := pool.TryAcquireFor(context.Background(), selection)
	if !ok {
		t.Fatal("另一个号按别名应照常取到")
	}
	_ = lease.Release()
}

// TestPlanExtraPoolPerChannel 补充池里试用档记录与模型冷却同一通道口径：Playground 与 Build 都开、两个号的 Build 都能接 neon 时，只在 Playground
// 有 neon 记录的号与只在 Playground 冷却的号一样不是成员（neon 照常经 Build 派给它）；Build 上也被拒后才是成员；Build 关闭后，两者一样
// 是成员，只剩 build: 记录的号不算
func TestPlanExtraPoolPerChannel(t *testing.T) {
	trial, coolOnly, buildOnly := "plan-ec-trial@example.com", "plan-ec-cool@example.com", "plan-ec-build@example.com"
	models := []Model{tierModel(planFlash), tierModel(planNeon)}
	ids := []string{trial, coolOnly, buildOnly}
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, coolOnly: BenefitTierPro, buildOnly: BenefitTierPro}, models...)
	pool.SetPoolRules(false, true)
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, DefaultPaid: true})
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	for _, id := range ids {
		if err := pool.SetBuildCatalog(id, models); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	usable := []string{planFlash}
	planLearn(t, pool, trial, planNeon, ChannelPlayground, now)
	planLearn(t, pool, buildOnly, planNeon, ChannelBuild, now)
	if err := pool.MarkCooldownIfGeneration(coolOnly, planNeon, pool.ModelAccessGeneration(coolOnly), now, now.Add(7*24*time.Hour), "测试"); err != nil {
		t.Fatal(err)
	}
	if members := pool.ExtraMembers(now, 15*time.Minute, usable); len(members) != 0 {
		t.Fatalf("另一通道还能接 neon 时都不应是成员：%v", members)
	}
	for id, state := range pool.ExtraMemberStates(ids, now, 0, usable) {
		if state != ExtraRecovered {
			t.Fatalf("%s 留存 = %v，期望冷却已结束", id, state)
		}
	}
	lease, ok, _ := pool.TryAcquireFor(context.Background(), AccountSelection{ModelID: planNeon, Method: "generateContent", AccountID: trial})
	if !ok || lease.Channel() != ChannelBuild {
		t.Fatalf("neon 应照常经 Build 派给它：%t", ok)
	}
	_ = lease.Release()
	planLearn(t, pool, trial, planNeon, ChannelBuild, now)
	if members := pool.ExtraMembers(now, 15*time.Minute, usable); len(members) != 1 || members[0].ID != trial {
		t.Fatalf("两个通道都被挡后应是成员：%v", members)
	}
	// Build 关闭：只在 Playground 冷却的号与有 Playground 记录的号是成员（Playground 是唯一可用通道），只剩 build: 记录的号不是
	pool.SetUpstreamChannels([]Channel{ChannelPlayground})
	var got []string
	for _, member := range pool.ExtraMembers(now, 15*time.Minute, usable) {
		got = append(got, member.ID)
	}
	if slices.Sort(got); !slices.Equal(got, []string{coolOnly, trial}) {
		t.Fatalf("Build 关闭后的成员 = %v，期望 %v", got, []string{coolOnly, trial})
	}
	if state := pool.ExtraMemberStates([]string{buildOnly}, now, 0, usable)[buildOnly]; state != ExtraRecovered {
		t.Fatalf("Build 关闭后只剩 build: 记录的号留存 = %v", state)
	}
}

// TestPlanWarmCoverageIgnoresProbe 预热覆盖数按试用档版本缓存：复查在途期间因别的账户的记录变化而重算时，待复查的格照样算作能接；复查以别的
// 结局结束（不加版本）后不留下少算的结果
func TestPlanWarmCoverageIgnoresProbe(t *testing.T) {
	trial, paid, other := "plan-cover-probe-a@example.com", "plan-cover-probe-b@example.com", "plan-cover-probe-c@example.com"
	models := []Model{tierModel(planNeon), tierModel(planFlash)}
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, paid: BenefitTierPro, other: BenefitTierPro}, models...)
	planLearn(t, pool, trial, planNeon, ChannelPlayground, time.Now().Add(-8*24*time.Hour))
	if err := pool.SetCatalog(trial, BenefitTierPro, models); err != nil {
		t.Fatal(err)
	}
	if order := pool.PreferWarmPool([]string{trial, paid}); !slices.Equal(order, []string{trial, paid}) {
		t.Fatalf("待复查的格算作能接，覆盖数相同时按原顺序：%v", order)
	}
	probe, err := planAcquire(t, pool, AccountSelection{ModelID: planNeon, Method: "generateContent", AccountID: trial})
	if err != nil {
		t.Fatalf("待复查时应放一个请求：%v", err)
	}
	planLearn(t, pool, other, planNeon, ChannelPlayground, time.Now())
	if order := pool.PreferWarmPool([]string{trial, paid}); !slices.Equal(order, []string{trial, paid}) {
		t.Fatalf("复查在途期间重算的覆盖数不应少算：%v", order)
	}
	if err := probe.Release(); err != nil {
		t.Fatal(err)
	}
	if order := pool.PreferWarmPool([]string{trial, paid}); !slices.Equal(order, []string{trial, paid}) {
		t.Fatalf("复查结束后覆盖数应照常：%v", order)
	}
}

// TestPlanExtraPoolFollowsBuildIndex 补充池的试用档期限与冷却一样随 Build 通道对别的账户 Playground 目录的依赖重算（refreshCoolingLocked）：
// 只有 Build 能接 neon 的号在 Build 上被拒是成员；别的账户的 Playground 目录把 neon 标成只限 Ultra 后，Build 对 Pro 号也接不了 neon，
// 这一格没有可用通道，它不再是成员
func TestPlanExtraPoolFollowsBuildIndex(t *testing.T) {
	trial, other := "plan-eb-trial@example.com", "plan-eb-other@example.com"
	pool := planTestPool(t, map[string]BenefitTier{trial: BenefitTierPro, other: BenefitTierPro}, tierModel(planFlash))
	pool.SetPoolRules(false, true)
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, DefaultPaid: true})
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	if err := pool.SetBuildCatalog(trial, []Model{tierModel(planFlash), tierModel(planNeon)}); err != nil {
		t.Fatal(err)
	}
	if err := pool.SetBuildCatalog(other, []Model{tierModel(planFlash)}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	usable := []string{planFlash}
	planLearn(t, pool, trial, planNeon, ChannelBuild, now)
	if members := pool.ExtraMembers(now, 15*time.Minute, usable); len(members) != 1 || members[0].ID != trial {
		t.Fatalf("只有 Build 能接 neon、Build 上被拒的号应是成员：%v", members)
	}
	if err := pool.SetCatalog(other, BenefitTierPro, []Model{tierModel(planFlash), tierModel(planNeon, 1, 4)}); err != nil {
		t.Fatal(err)
	}
	if members := pool.ExtraMembers(now.Add(2*schedulingBuildRebuildInterval), 15*time.Minute, usable); len(members) != 0 {
		t.Fatalf("Build 对它接不了 neon 之后不应再是成员：%v", members)
	}
}

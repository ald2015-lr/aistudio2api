package aistudio

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// 号池额度一览（quota_overview.go）与候选集冷却类别数组的测试

const (
	overviewModel = "overview-model"
	overviewOther = "overview-other"
)

func overviewCatalog() []Model {
	return []Model{{
		ID: overviewModel, Methods: []string{"generateContent", "countTokens", "bidiGenerateContent"},
		Capabilities: map[string]bool{"chat_model": true},
	}}
}

// overviewMark 写一条冷却，检查时间取 checkedAt（同一个键第二次写要更晚）
func overviewMark(t testing.TB, pool *AccountPool, accountID string, scope string, checkedAt time.Time, until time.Time, reason string) {
	t.Helper()
	write, err := pool.TryMarkCooldownIfGeneration(accountID, scope, pool.ModelAccessGeneration(accountID), checkedAt, until, reason)
	if err != nil || write != CooldownWritten {
		t.Fatalf("写入 %s 的冷却（%s）= %v, %v", accountID, reason, write, err)
	}
}

// overviewClass 返回账户在选择对应候选集里的期限与类别；候选集不存在时测试失败
func overviewClass(t testing.TB, pool *AccountPool, selection AccountSelection, accountID string) (int64, CooldownClass) {
	t.Helper()
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.sched == nil {
		t.Fatal("候选索引不存在")
	}
	set := pool.sched.sets[selectionKeyOf(selection)]
	account := pool.byID[accountID]
	if set == nil || account == nil {
		t.Fatalf("候选集 %+v 或账户 %s 不存在", selection, accountID)
	}
	return set.until[account.position], set.class[account.position]
}

func overviewVerify(t testing.TB, pool *AccountPool) {
	t.Helper()
	pool.mu.Lock()
	err := pool.verifySchedulingIndexLocked()
	pool.mu.Unlock()
	if err != nil {
		t.Fatalf("候选索引与账户状态不一致: %v", err)
	}
}

// overviewInvariants 检查一行的不变量：总数为五项之和，各最早时间只在对应类别有账户时出现且不早于总的最早恢复时间
func overviewInvariants(row QuotaOverviewRow) error {
	if row.Total != row.Available+row.Exhausted+row.Cooling+row.Forbidden+row.Other {
		return fmt.Errorf("行 %+v 的总数不等于五项之和", row)
	}
	coolingAny := row.Exhausted+row.Cooling+row.Forbidden+row.Other > 0
	if coolingAny == row.RecoverAt.IsZero() || (row.Exhausted > 0) == row.ExhaustedUntil.IsZero() ||
		(row.Cooling > 0) == row.CoolingUntil.IsZero() {
		return fmt.Errorf("行 %+v 的恢复时间与计数不符", row)
	}
	for _, at := range []time.Time{row.RecoverAt, row.ExhaustedUntil, row.CoolingUntil} {
		if !at.IsZero() && (at.Location() != time.UTC || at.Before(row.RecoverAt)) {
			return fmt.Errorf("行 %+v 的时间不是 UTC 或早于最早恢复时间", row)
		}
	}
	return nil
}

// TestCooldownClassOf 每个写冷却的地方写出的原因都归到对应类别：能用真实生产函数的用它（QuotaCooldownForError 解析伪造的 429），
// 其余按写入处的固定文字
func TestCooldownClassOf(t *testing.T) {
	if ForbiddenModelReasonPrefix != "无权限（模型）: " || ForbiddenPauseReasonSuffix != "次返回 403 无权限，自动暂停" {
		t.Fatal("403 冷却原因的固定部分变了：已持久化的冷却只能按原文字识别")
	}
	now := time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)
	quota := func(message string, metadata map[string]string) string {
		cooldown, ok := QuotaCooldownForError(&RPCError{
			Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Message: message, Metadata: metadata,
		}, now)
		if !ok {
			t.Fatalf("429 %q 没有解析出冷却", message)
		}
		return cooldown.Reason
	}
	for _, test := range []struct {
		name   string
		reason string
		want   CooldownClass
	}{
		{"每日限额（元数据）", quota("Quota exceeded", map[string]string{"quota_limit": "GenerateRequestsPerDayPerProjectPerModel"}), CooldownClassDaily},
		{"每日限额（通用文案）", quota("You exceeded your current quota, please check your plan and billing details.", nil), CooldownClassDaily},
		{"每日限额（Pro 文案）", quota("You've reached your usage limit. Retry with an alternative Gemini model.", nil), CooldownClassDaily},
		{"分钟限额", quota("Quota exceeded", map[string]string{"quota_limit": "GenerateRequestsPerMinutePerProjectPerModel"}), CooldownClassRate},
		{"没有额度信息的限流", quota("Resource has been exhausted", nil), CooldownClassRate},
		{"共用额度同步冷却", "每日限额（与另一通道共用额度，同步冷却）: AI Studio GenerateContent 返回 HTTP 429: x", CooldownClassDaily},
		{"裸每日限额", DailyQuotaKind, CooldownClassDaily},
		{"裸分钟限额", MinuteQuotaKind, CooldownClassRate},
		{"裸限流", RateLimitKind, CooldownClassRate},
		{"连续限流逐级", "限流: 连续限流第 3 档，AI Studio GenerateContent 返回 HTTP 429: x", CooldownClassRate},
		{"出口限流短冷却", "限流: 出口限流短冷却，AI Studio GenerateContent 返回 HTTP 429: x", CooldownClassRate},
		{"出口限流按账号冷却", "限流: 出口限流期间账号持续被拒（连续 3 次），AI Studio GenerateContent 返回 HTTP 429: x", CooldownClassRate},
		{"出口限流撤回", "限流: 出口限流撤回（原第 2 档），AI Studio GenerateContent 返回 HTTP 429: x", CooldownClassRate},
		{"单模型 403", ForbiddenModelReasonPrefix + "AI Studio GenerateContent 返回 HTTP 403: The caller does not have permission", CooldownClassForbidden},
		{"多模型连续 403 自动暂停", "10 分钟内 2 个模型连续 3 " + ForbiddenPauseReasonSuffix, CooldownClassForbidden},
		{"整户需要验证", VerifyRequiredPauseReason, CooldownClassForbidden},
		{"单个模型需要验证", ModelVerifyRequiredReason, CooldownClassForbidden},
		{"疑似登录失效", "疑似登录失效，等待复核：401", CooldownClassOther},
		{"暂时故障原文", "AI Studio GenerateContent 返回 HTTP 500: Internal error", CooldownClassOther},
		{"空原因", "", CooldownClassOther},
	} {
		if got := CooldownClassOf(test.reason); got != test.want {
			t.Errorf("%s：CooldownClassOf(%q) = %d，期望 %d", test.name, test.reason, got, test.want)
		}
	}
}

// TestCandidateClassBinding 类别跟着决定期限的那一条冷却：同一通道上作用域冷却严格更晚时用它，相同时用全局；
// 两个通道时取恢复最早的通道，相同时取通道顺序靠前的
func TestCandidateClassBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := NewAccountPool([]*Account{indexTestAccount("a@example.com", BenefitTierFree, overviewCatalog())}, 2)
		pool.SetUpstreamChannels([]Channel{ChannelPlayground})
		selection := AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: PoolScopeNormal}
		if _, err := pool.ClassifyCandidates(context.Background(), selection, nil); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		check := func(step string, wantUntil time.Time, want CooldownClass) {
			t.Helper()
			until, class := overviewClass(t, pool, selection, "a@example.com")
			if until != wantUntil.UnixNano() || class != want {
				t.Fatalf("%s：期限 %d 类别 %d，期望 %d 类别 %d", step, until, class, wantUntil.UnixNano(), want)
			}
			overviewVerify(t, pool)
		}
		// 全局每日限额，作用域分钟限额更晚：作用域决定
		overviewMark(t, pool, "a@example.com", "", now, now.Add(time.Hour), "每日限额: x")
		overviewMark(t, pool, "a@example.com", overviewModel, now, now.Add(2*time.Hour), "分钟限额: x")
		check("作用域更晚", now.Add(2*time.Hour), CooldownClassRate)
		// 全局更晚：全局决定
		overviewMark(t, pool, "a@example.com", "", now.Add(time.Second), now.Add(3*time.Hour), "每日限额: y")
		check("全局更晚", now.Add(3*time.Hour), CooldownClassDaily)
		// 相同：全局决定
		overviewMark(t, pool, "a@example.com", overviewModel, now.Add(time.Second), now.Add(3*time.Hour), ForbiddenModelReasonPrefix+"x")
		check("相同期限", now.Add(3*time.Hour), CooldownClassDaily)

		// 两个通道：Playground 与 Build 各自的作用域冷却，较早的决定；相同时取靠前的 Playground
		two := NewAccountPool([]*Account{indexTestAccount("b@example.com", BenefitTierFree, overviewCatalog())}, 2)
		two.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
		if err := two.SetBuildCatalog("b@example.com", overviewCatalog()); err != nil {
			t.Fatal(err)
		}
		if _, err := two.ClassifyCandidates(context.Background(), selection, nil); err != nil {
			t.Fatal(err)
		}
		two.mu.Lock()
		channels := slices.Clone(two.sched.sets[selectionKeyOf(selection)].channels)
		two.mu.Unlock()
		if !slices.Equal(channels, []Channel{ChannelPlayground, ChannelBuild}) {
			t.Fatalf("候选集通道 %v，期望 Playground 与 Build", channels)
		}
		buildScope := ChannelCooldownScope(ChannelBuild, overviewModel)
		overviewMark(t, two, "b@example.com", overviewModel, now, now.Add(2*time.Hour), "每日限额: x")
		overviewMark(t, two, "b@example.com", buildScope, now, now.Add(time.Hour), "限流: x")
		until, class := overviewClass(t, two, selection, "b@example.com")
		if until != now.Add(time.Hour).UnixNano() || class != CooldownClassRate {
			t.Fatalf("Build 较早：期限 %d 类别 %d，期望 Build 的限流", until, class)
		}
		overviewMark(t, two, "b@example.com", buildScope, now.Add(time.Second), now.Add(2*time.Hour), ForbiddenModelReasonPrefix+"x")
		until, class = overviewClass(t, two, selection, "b@example.com")
		if until != now.Add(2*time.Hour).UnixNano() || class != CooldownClassDaily {
			t.Fatalf("两个通道期限相同：期限 %d 类别 %d，期望靠前的 Playground 的每日限额", until, class)
		}
		overviewVerify(t, two)
	})
}

// TestCandidateClassReasonChangeSameUntil 期限不变、原因变了（每日限额换成同一时刻到期的 403，检查时间更晚）时类别随之更新：
// updateCandidateLocked 在期限相同提前返回之前写类别
func TestCandidateClassReasonChangeSameUntil(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := NewAccountPool([]*Account{indexTestAccount("a@example.com", BenefitTierFree, overviewCatalog())}, 2)
		selection := AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: PoolScopeNormal}
		if _, err := pool.ClassifyCandidates(context.Background(), selection, nil); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		reset := NextQuotaDay(now)
		overviewMark(t, pool, "a@example.com", overviewModel, now, reset, "每日限额: x")
		if until, class := overviewClass(t, pool, selection, "a@example.com"); until != reset.UnixNano() || class != CooldownClassDaily {
			t.Fatalf("每日限额：期限 %d 类别 %d", until, class)
		}
		overviewMark(t, pool, "a@example.com", overviewModel, now.Add(time.Second), reset, ForbiddenModelReasonPrefix+"x")
		if until, class := overviewClass(t, pool, selection, "a@example.com"); until != reset.UnixNano() || class != CooldownClassForbidden {
			t.Fatalf("换成同一时刻到期的 403：期限 %d 类别 %d，期望 403/验证", until, class)
		}
		overviewVerify(t, pool)
		overview, err := pool.QuotaOverview(now)
		if err != nil || len(overview.Rows) != 1 || overview.Rows[0].Forbidden != 1 || overview.Rows[0].Exhausted != 0 {
			t.Fatalf("一览 = %+v, %v，期望 1 个 403/验证", overview, err)
		}
	})
}

// overviewFixture 为计数测试的号池：普通号池 17 个账户（各种可用、用尽、冷却、403/验证、其他与不计入的情况）、Ultra 号池 2 个，
// 普通与 Ultra 的规范候选集先建立，之后的变化都走增量更新。返回号池、各时刻与持有的租约
type overviewFixture struct {
	pool                                                *AccountPool
	base                                                time.Time
	recoverAt, coolingUntil, exhaustedUntil, ultraUntil time.Time
	lease                                               *AccountLease
}

func newOverviewFixture(t *testing.T) overviewFixture {
	t.Helper()
	catalog := overviewCatalog()
	free := []string{
		"n01-idle", "n02-busy", "n03-expired", "n04-daily-scoped", "n05-daily-global", "n06-daily-shared", "n07-minute",
		"n08-strike", "n09-403-model", "n10-403-pause", "n11-verify-global", "n12-verify-model", "n13-auth-suspect",
		"n14-disabled", "n15-auth-required", "n16-org-disabled",
	}
	var accounts []*Account
	for _, name := range free {
		accounts = append(accounts, indexTestAccount(name+"@example.com", BenefitTierFree, catalog))
	}
	accounts = append(accounts,
		indexTestAccount("n17-no-model@example.com", BenefitTierFree, []Model{{ID: overviewOther, Methods: []string{"generateContent"}}}),
		indexTestAccount("u01-idle@example.com", BenefitTierUltra, catalog),
		indexTestAccount("u02-daily@example.com", BenefitTierUltra, catalog),
	)
	pool := NewAccountPool(accounts, 2)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground})
	ctx := context.Background()
	for _, scope := range []PoolScope{PoolScopeNormal, PoolScopeUltra} {
		if _, err := pool.ClassifyCandidates(ctx, AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: scope}, nil); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now()
	id := func(name string) string { return name + "@example.com" }
	daily, ok := QuotaCooldownForError(&RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Message: "Quota exceeded",
		Metadata: map[string]string{"quota_limit": "GenerateRequestsPerDayPerProjectPerModel"},
	}, base)
	if !ok {
		t.Fatal("每日限额 429 没有解析出冷却")
	}
	fixture := overviewFixture{
		pool: pool, base: base, recoverAt: base.Add(20 * time.Second), coolingUntil: base.Add(30 * time.Second),
		exhaustedUntil: base.Add(4 * time.Hour), ultraUntil: base.Add(7 * time.Hour),
	}
	lease, _, err := pool.TryAcquireFor(ctx, AccountSelection{ModelID: overviewModel, Method: "generateContent", AccountID: id("n02-busy")})
	if err != nil || lease == nil {
		t.Fatalf("取得 n02 的租约 = %v, %v", lease, err)
	}
	fixture.lease = lease
	overviewMark(t, pool, id("n03-expired"), overviewModel, base, base.Add(time.Second), "分钟限额: x")
	overviewMark(t, pool, id("n04-daily-scoped"), overviewModel, base, base.Add(5*time.Hour), daily.Reason)
	overviewMark(t, pool, id("n05-daily-global"), "", base, base.Add(6*time.Hour), "每日限额: x")
	overviewMark(t, pool, id("n06-daily-shared"), overviewModel, base, fixture.exhaustedUntil,
		"每日限额（与另一通道共用额度，同步冷却）: x")
	overviewMark(t, pool, id("n07-minute"), overviewModel, base, base.Add(50*time.Second), "分钟限额: x")
	if result, err := pool.MarkRateLimitCooldown(RateLimitMark{
		AccountID: id("n08-strike"), ModelID: overviewModel, Channel: ChannelPlayground,
		Generation: pool.ModelAccessGeneration(id("n08-strike")), CheckedAt: base,
		Cooldown: QuotaCooldown{Reason: "限流: x"}, Ladder: []time.Duration{30 * time.Second}, Escalate: true,
	}); err != nil || result.Write != CooldownWritten || !result.Until.Equal(fixture.coolingUntil) {
		t.Fatalf("连续限流冷却 = %+v, %v", result, err)
	}
	overviewMark(t, pool, id("n09-403-model"), overviewModel, base, base.Add(30*time.Minute), ForbiddenModelReasonPrefix+"x")
	overviewMark(t, pool, id("n10-403-pause"), "", base, base.Add(30*time.Minute), "10 分钟内 2 个模型连续 3 "+ForbiddenPauseReasonSuffix)
	overviewMark(t, pool, id("n11-verify-global"), "", base, base.Add(720*time.Hour), VerifyRequiredPauseReason)
	overviewMark(t, pool, id("n12-verify-model"), overviewModel, base, base.Add(720*time.Hour), ModelVerifyRequiredReason)
	overviewMark(t, pool, id("n13-auth-suspect"), "", base, fixture.recoverAt, "疑似登录失效，等待复核：401")
	pool.mu.Lock()
	disabled := pool.byID[id("n14-disabled")]
	disabled.Config.Enabled, disabled.State = false, AccountDisabled
	pool.eligibilityVersion++
	pool.accountChangedLocked(disabled)
	pool.mu.Unlock()
	if err := pool.MarkAuthRequired(id("n15-auth-required"), "测试需要登录"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.MarkOrgDisabled(id("n16-org-disabled"), ""); err != nil {
		t.Fatal(err)
	}
	overviewMark(t, pool, id("u02-daily"), "", base, fixture.ultraUntil, "每日限额: x")
	// n03 的冷却到期，但还没有分类把它移回可用列表
	time.Sleep(2 * time.Second)
	return fixture
}

func (fixture overviewFixture) want() []QuotaOverviewRow {
	return []QuotaOverviewRow{
		{
			Pool: PoolScopeNormal, ModelID: overviewModel, Total: 13, Available: 3, Exhausted: 3, Cooling: 2, Forbidden: 4, Other: 1,
			RecoverAt: fixture.recoverAt.UTC(), ExhaustedUntil: fixture.exhaustedUntil.UTC(), CoolingUntil: fixture.coolingUntil.UTC(),
		},
		{
			Pool: PoolScopeUltra, ModelID: overviewModel, Total: 2, Available: 1, Exhausted: 1,
			RecoverAt: fixture.ultraUntil.UTC(), ExhaustedUntil: fixture.ultraUntil.UTC(),
		},
	}
}

// TestQuotaOverviewCounts 各类账户分进对应的计数：空闲、忙碌与冷却已到期的算可用；作用域、全局与共用额度同步的每日限额算用尽；
// 分钟限额与连续限流算冷却；单模型 403、多模型 403 自动暂停、整户与单模型需要验证算 403/验证；疑似登录失效算其他；
// 停用、需要登录、组织停用与目录里没有该模型的不计入。三个时间都是 UTC，按普通、Ultra 排；候选集全量重建后结果不变
func TestQuotaOverviewCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newOverviewFixture(t)
		defer func() { _ = fixture.lease.Release() }()
		now := time.Now()
		overview, err := fixture.pool.QuotaOverview(now)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(overview.Rows, fixture.want()) {
			t.Fatalf("一览\n%+v\n期望\n%+v", overview.Rows, fixture.want())
		}
		if overview.Sets != 2 || !overview.At.Equal(now) || overview.At.Location() != time.UTC {
			t.Fatalf("扫描 %d 个候选集，时刻 %v，期望 2 个、UTC 的 %v", overview.Sets, overview.At, now)
		}
		for _, row := range overview.Rows {
			if err := overviewInvariants(row); err != nil {
				t.Fatal(err)
			}
		}
		overviewVerify(t, fixture.pool)
		fixture.pool.mu.Lock()
		for _, set := range fixture.pool.sched.sets {
			fixture.pool.rebuildCandidateSetLocked(set, now)
		}
		fixture.pool.mu.Unlock()
		rebuilt, err := fixture.pool.QuotaOverview(now)
		if err != nil || !reflect.DeepEqual(rebuilt.Rows, fixture.want()) {
			t.Fatalf("全量重建后的一览 = %+v, %v", rebuilt.Rows, err)
		}
	})
}

// TestQuotaOverviewMatchesClassify 一览的最早恢复时间与 ClassifyCandidates 的 EarliestCooldown 相同，可用数等于分类五组之和
// （先取一览再分类：分类会把到期的冷却移回可用列表）
func TestQuotaOverviewMatchesClassify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newOverviewFixture(t)
		defer func() { _ = fixture.lease.Release() }()
		overview, err := fixture.pool.QuotaOverview(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range overview.Rows {
			groups, err := fixture.pool.ClassifyCandidates(context.Background(),
				AccountSelection{ModelID: row.ModelID, Method: "generateContent", Pool: row.Pool}, nil)
			if err != nil {
				t.Fatal(err)
			}
			available := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) + len(groups.StandbyReady) + len(groups.StandbyBusy)
			if !row.RecoverAt.Equal(groups.EarliestCooldown) || row.Available != available {
				t.Fatalf("号池 %s：一览最早恢复 %v 可用 %d，分类 %v 与 %d", row.Pool, row.RecoverAt, row.Available, groups.EarliestCooldown, available)
			}
		}
	})
}

// overviewPoolState 为只读检查的快照：候选索引指针与集数，每个集的数组、堆、成员数与各时间、版本，账户池的轮询位置与热账户标记
type overviewPoolState struct {
	sched          *schedulingIndex
	sets           map[selectionKey]*candidateSet
	contents       map[selectionKey]candidateSet
	lastPicked     map[string]string
	warmGeneration uint32
	lastWarm       []string
}

func snapshotOverviewPool(pool *AccountPool) overviewPoolState {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	state := overviewPoolState{
		sched: pool.sched, sets: maps.Clone(pool.sched.sets), contents: make(map[selectionKey]candidateSet),
		lastPicked: maps.Clone(pool.lastPicked), warmGeneration: pool.sched.warmGeneration, lastWarm: slices.Clone(pool.sched.lastWarm),
	}
	for key, set := range pool.sched.sets {
		state.contents[key] = candidateSet{
			key: set.key, selection: set.selection, scope: set.scope, channels: slices.Clone(set.channels),
			until: slices.Clone(set.until), class: slices.Clone(set.class), available: slices.Clone(set.available),
			cooling: slices.Clone(set.cooling), members: set.members, builtAt: set.builtAt, lastUsed: set.lastUsed,
			eligibilityVersion: set.eligibilityVersion, playgroundStale: set.playgroundStale,
		}
	}
	return state
}

// TestQuotaOverviewReadOnly 一览不改任何状态：连调三次前后候选索引指针、集数，每个集的期限、类别、可用列表、冷却堆、成员数、
// 建立与使用时间、目录版本，账户池的轮询位置与热账户标记都不变，到期的冷却也不移回可用列表
func TestQuotaOverviewReadOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newOverviewFixture(t)
		defer func() { _ = fixture.lease.Release() }()
		if _, err := fixture.pool.ClassifyCandidates(context.Background(),
			AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: PoolScopeUltra}, []string{"u01-idle@example.com"}); err != nil {
			t.Fatal(err)
		}
		// 再写一个马上到期的冷却：一览时它已到期、仍在冷却堆里
		overviewMark(t, fixture.pool, "n07-minute@example.com", "", time.Now(), time.Now().Add(time.Second), "分钟限额: y")
		time.Sleep(2 * time.Second)
		before := snapshotOverviewPool(fixture.pool)
		for range 3 {
			time.Sleep(time.Minute)
			if _, err := fixture.pool.QuotaOverview(time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		after := snapshotOverviewPool(fixture.pool)
		if before.sched != after.sched || !reflect.DeepEqual(before.sets, after.sets) || !reflect.DeepEqual(before, after) {
			t.Fatal("一览改动了候选索引或账户池状态")
		}
	})
}

// TestQuotaOverviewNoIndex 候选索引不存在、账户版本不符或已作废时返回 ErrQuotaOverviewUnavailable，不为一览建立索引
func TestQuotaOverviewNoIndex(t *testing.T) {
	catalog := overviewCatalog()
	pool := NewAccountPool([]*Account{
		indexTestAccount("a@example.com", BenefitTierFree, catalog), indexTestAccount("b@example.com", BenefitTierFree, catalog),
	}, 2)
	unavailable := func(step string) {
		t.Helper()
		if _, err := pool.QuotaOverview(time.Now()); !errors.Is(err, ErrQuotaOverviewUnavailable) {
			t.Fatalf("%s：一览错误 %v，期望 ErrQuotaOverviewUnavailable", step, err)
		}
	}
	unavailable("新号池")
	pool.mu.Lock()
	created := pool.sched != nil
	pool.mu.Unlock()
	if created {
		t.Fatal("一览建立了候选索引")
	}
	selection := AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: PoolScopeNormal}
	if _, err := pool.ClassifyCandidates(context.Background(), selection, nil); err != nil {
		t.Fatal(err)
	}
	if overview, err := pool.QuotaOverview(time.Now()); err != nil || len(overview.Rows) != 1 {
		t.Fatalf("有索引时一览 = %+v, %v", overview, err)
	}
	pool.mu.Lock()
	pool.accountsVersion++
	pool.mu.Unlock()
	unavailable("账户版本不符")
	pool.mu.Lock()
	pool.accountsVersion--
	pool.invalidateSchedulingLocked()
	pool.mu.Unlock()
	unavailable("索引作废")
	if _, err := pool.ClassifyCandidates(context.Background(), selection, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Remove("b@example.com", func(*Account) error { return nil }); err != nil {
		t.Fatal(err)
	}
	unavailable("删除账户")
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.sched != nil {
		t.Fatal("一览重建了候选索引")
	}
}

// TestQuotaOverviewCanonicalOnly 只统计规范的生成候选集：优先 Playground、只用 Build、只用 Playground、Build 试探、带能力、
// 带资格范围、countTokens、bidi 与补充池的候选集都跳过
func TestQuotaOverviewCanonicalOnly(t *testing.T) {
	pool := NewAccountPool([]*Account{indexTestAccount("a@example.com", BenefitTierFree, overviewCatalog())}, 2)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	base := AccountSelection{ModelID: overviewModel, Method: "generateContent"}
	variants := []func(*AccountSelection){
		func(selection *AccountSelection) { selection.PlaygroundFirst = true },
		func(selection *AccountSelection) { selection.BuildOnly = true },
		func(selection *AccountSelection) { selection.PlaygroundOnly = true },
		func(selection *AccountSelection) { selection.BuildProbe = true },
		func(selection *AccountSelection) { selection.Capability = "chat_model" },
		func(selection *AccountSelection) { selection.ModelAccessScope = "transcription:" + overviewModel },
		func(selection *AccountSelection) { selection.Method = "countTokens" },
		func(selection *AccountSelection) { selection.Method = "bidiGenerateContent" },
		func(selection *AccountSelection) { selection.Pool = PoolScopeExtra },
	}
	pool.mu.Lock()
	for _, variant := range variants {
		selection := base
		variant(&selection)
		pool.candidateSetLocked(selection, time.Now())
	}
	sets := len(pool.sched.sets)
	pool.mu.Unlock()
	if sets != len(variants) {
		t.Fatalf("建立了 %d 个候选集，期望 %d", sets, len(variants))
	}
	overview, err := pool.QuotaOverview(time.Now())
	if err != nil || len(overview.Rows) != 0 || overview.Sets != 0 {
		t.Fatalf("只有非规范候选集时一览 = %+v, %v，期望没有行", overview, err)
	}
	pool.mu.Lock()
	pool.candidateSetLocked(base, time.Now())
	pool.mu.Unlock()
	overview, err = pool.QuotaOverview(time.Now())
	if err != nil || len(overview.Rows) != 2 || overview.Rows[0].Pool != PoolScopeNormal || overview.Rows[1].Pool != PoolScopeUltra ||
		overview.Sets != 1 {
		t.Fatalf("加上不限号池的规范候选集后一览 = %+v, %v，期望普通、Ultra 两行（默认 PRO_POOL=false，没有 Pro 号池）", overview, err)
	}
}

// overviewTierPool 为三个号池都有账户的号池（PRO_POOL=true）：普通 4 个、Pro 3 个、Ultra 2 个，各有用尽与冷却
func overviewTierPool(t *testing.T) *AccountPool {
	t.Helper()
	catalog := overviewCatalog()
	var accounts []*Account
	for index := range 4 {
		accounts = append(accounts, indexTestAccount(fmt.Sprintf("free-%d@example.com", index), BenefitTierFree, catalog))
	}
	for index := range 3 {
		accounts = append(accounts, indexTestAccount(fmt.Sprintf("pro-%d@example.com", index), BenefitTierPro, catalog))
	}
	for index := range 2 {
		accounts = append(accounts, indexTestAccount(fmt.Sprintf("ultra-%d@example.com", index), BenefitTierUltra, catalog))
	}
	pool := NewAccountPool(accounts, 2)
	pool.SetPoolRules(false, true)
	now := time.Now()
	overviewMark(t, pool, "free-0@example.com", overviewModel, now, now.Add(time.Hour), "每日限额: x")
	overviewMark(t, pool, "free-1@example.com", "", now, now.Add(time.Minute), "分钟限额: x")
	overviewMark(t, pool, "pro-0@example.com", overviewModel, now, now.Add(2*time.Hour), ForbiddenModelReasonPrefix+"x")
	overviewMark(t, pool, "ultra-1@example.com", overviewModel, now, now.Add(3*time.Hour), "每日限额: x")
	return pool
}

func overviewCreateSets(pool *AccountPool, scopes ...PoolScope) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, scope := range scopes {
		pool.candidateSetLocked(AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: scope}, time.Now())
	}
}

// TestQuotaOverviewCoveringScope 只有不限号池或“普通与 Ultra 号池”的候选集时按账户权益推导各分区的行；
// 之后有了精确集，行来自精确集，数字与推导的相同（在 synctest 气泡里，几个号池的冷却时刻相同）；PRO_POOL=false 时不推导、
// 不为 Pro 扫描；已到期还没移回可用列表的冷却在推导的行里同样算可用
func TestQuotaOverviewCoveringScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		all := overviewTierPool(t)
		overviewCreateSets(all, PoolScopeAll)
		derived, err := all.QuotaOverview(now)
		if err != nil {
			t.Fatal(err)
		}
		pools := func(rows []QuotaOverviewRow) []PoolScope {
			var scopes []PoolScope
			for _, row := range rows {
				scopes = append(scopes, row.Pool)
			}
			return scopes
		}
		if !slices.Equal(pools(derived.Rows), []PoolScope{PoolScopeNormal, PoolScopePro, PoolScopeUltra}) || derived.Sets != 1 {
			t.Fatalf("只有不限号池的候选集时一览 = %+v", derived)
		}
		if row := derived.Rows[0]; row.Total != 4 || row.Exhausted != 1 || row.Cooling != 1 || row.Available != 2 {
			t.Fatalf("普通号池推导行 = %+v", row)
		}
		if row := derived.Rows[1]; row.Total != 3 || row.Forbidden != 1 || row.Available != 2 {
			t.Fatalf("Pro 号池推导行 = %+v", row)
		}
		overviewCreateSets(all, PoolScopeNormal, PoolScopePro, PoolScopeUltra)
		exact, err := all.QuotaOverview(now)
		if err != nil || exact.Sets != 3 || !reflect.DeepEqual(exact.Rows, derived.Rows) {
			t.Fatalf("有精确集后一览 = %+v, %v，期望与推导的行相同", exact, err)
		}
		// 部分分区有精确集：其余分区仍从不限号池推导，不限号池的集照样扫描
		partial := overviewTierPool(t)
		overviewCreateSets(partial, PoolScopeAll, PoolScopePro)
		mixed, err := partial.QuotaOverview(now)
		if err != nil || mixed.Sets != 2 || !reflect.DeepEqual(mixed.Rows, derived.Rows) {
			t.Fatalf("Pro 精确、其余推导时一览 = %+v, %v", mixed, err)
		}
		normalUltra := overviewTierPool(t)
		overviewCreateSets(normalUltra, PoolScopeNormalUltra)
		covering, err := normalUltra.QuotaOverview(now)
		if err != nil || !slices.Equal(pools(covering.Rows), []PoolScope{PoolScopeNormal, PoolScopeUltra}) ||
			!reflect.DeepEqual(covering.Rows, []QuotaOverviewRow{derived.Rows[0], derived.Rows[2]}) {
			t.Fatalf("只有普通与 Ultra 号池的候选集时一览 = %+v, %v", covering, err)
		}
		// 不限号池优先于普通与 Ultra 号池
		overviewCreateSets(normalUltra, PoolScopeAll)
		if both, err := normalUltra.QuotaOverview(now); err != nil || both.Sets != 1 || !reflect.DeepEqual(both.Rows, derived.Rows) {
			t.Fatalf("两种覆盖集都有时一览 = %+v, %v，期望只扫不限号池", both, err)
		}
		// PRO_POOL=false 时没有 Pro 号池（Pro 账户按 ULTRA_INCLUDE_PRO 归普通或 Ultra）：不限号池的集不为 Pro 推导，
		// 不为一行总是 0 的统计扫描；普通与 Ultra 号池都有精确集时不限号池的集不扫描
		for _, includePro := range []bool{false, true} {
			noPro := overviewTierPool(t)
			noPro.SetPoolRules(includePro, false)
			overviewCreateSets(noPro, PoolScopeAll)
			derivedNoPro, err := noPro.QuotaOverview(now)
			normalTotal, ultraTotal := 7, 2
			if includePro {
				normalTotal, ultraTotal = 4, 5
			}
			if err != nil || derivedNoPro.Sets != 1 || !slices.Equal(pools(derivedNoPro.Rows), []PoolScope{PoolScopeNormal, PoolScopeUltra}) ||
				derivedNoPro.Rows[0].Total != normalTotal || derivedNoPro.Rows[1].Total != ultraTotal {
				t.Fatalf("PRO_POOL=false、ULTRA_INCLUDE_PRO=%t 只有不限号池的候选集时一览 = %+v, %v，期望普通 %d、Ultra %d 两行",
					includePro, derivedNoPro, err, normalTotal, ultraTotal)
			}
			overviewCreateSets(noPro, PoolScopeNormal, PoolScopeUltra)
			if exactNoPro, err := noPro.QuotaOverview(now); err != nil || exactNoPro.Sets != 2 ||
				!reflect.DeepEqual(exactNoPro.Rows, derivedNoPro.Rows) {
				t.Fatalf("PRO_POOL=false、ULTRA_INCLUDE_PRO=%t 有普通与 Ultra 精确集后一览 = %+v, %v，期望只扫两个精确集、行与推导的相同",
					includePro, exactNoPro, err)
			}
		}
		// 已到期、还在冷却堆里的冷却（建集之后到期，没有经过 expireLocked）在推导的行里也算可用，与之后精确集的行相同
		for _, covering := range []struct {
			name  string
			scope PoolScope
		}{{"不限号池", PoolScopeAll}, {"普通与 Ultra 号池", PoolScopeNormalUltra}} {
			scope := covering.scope
			expiring := overviewTierPool(t)
			start := time.Now()
			overviewMark(t, expiring, "free-2@example.com", "", start, start.Add(time.Second), "分钟限额: y")
			overviewCreateSets(expiring, scope)
			time.Sleep(2 * time.Second)
			at := time.Now()
			selection := AccountSelection{ModelID: overviewModel, Method: "generateContent", Pool: scope}
			if until, class := overviewClass(t, expiring, selection, "free-2@example.com"); until <= 0 || until > at.UnixNano() ||
				class != CooldownClassRate {
				t.Fatalf("%s：free-2 应已到期、仍在冷却堆里，期限 %d、类别 %d", covering.name, until, class)
			}
			covered, err := expiring.QuotaOverview(at)
			if err != nil || len(covered.Rows) == 0 || covered.Rows[0].Pool != PoolScopeNormal {
				t.Fatalf("%s：一览 = %+v, %v", covering.name, covered, err)
			}
			if row := covered.Rows[0]; row.Total != 4 || row.Available != 2 || row.Cooling != 1 || row.Exhausted != 1 {
				t.Fatalf("%s：已到期的冷却应算可用，普通号池推导行 = %+v", covering.name, row)
			}
			exactScopes := []PoolScope{PoolScopeNormal, PoolScopePro, PoolScopeUltra}
			if scope == PoolScopeNormalUltra {
				exactScopes = []PoolScope{PoolScopeNormal, PoolScopeUltra}
			}
			overviewCreateSets(expiring, exactScopes...)
			if exact, err := expiring.QuotaOverview(at); err != nil || !reflect.DeepEqual(exact.Rows, covered.Rows) {
				t.Fatalf("%s：有精确集后一览 = %+v, %v，期望与推导的行 %+v 相同", covering.name, exact, err, covered.Rows)
			}
		}
	})
}

// TestQuotaOverviewZeroRows 存在但没有候选的集给出总数为 0 的行；一览之后新加入的账户（索引不重建）不报错，下一次计入
func TestQuotaOverviewZeroRows(t *testing.T) {
	pool := NewAccountPool([]*Account{indexTestAccount("a@example.com", BenefitTierFree, overviewCatalog())}, 2)
	overviewCreateSets(pool, PoolScopeNormal, PoolScopeUltra)
	overview, err := pool.QuotaOverview(time.Now())
	if err != nil || len(overview.Rows) != 2 || overview.Rows[1].Pool != PoolScopeUltra || overview.Rows[1].Total != 0 {
		t.Fatalf("Ultra 号池没有账户时一览 = %+v, %v，期望总数为 0 的 Ultra 行", overview, err)
	}
	if err := pool.Add(indexTestAccount("u@example.com", BenefitTierUltra, overviewCatalog())); err != nil {
		t.Fatal(err)
	}
	overview, err = pool.QuotaOverview(time.Now())
	if err != nil || overview.Rows[0].Total != 1 || overview.Rows[1].Total != 1 || overview.Rows[1].Available != 1 {
		t.Fatalf("加入 Ultra 账户后一览 = %+v, %v", overview, err)
	}
	overviewVerify(t, pool)
}

// TestQuotaOverviewConcurrentRace 随机变更与一览并发（-race 下检查数据竞争）：每次结果都满足不变量，最后索引仍与逐个计算一致
func TestQuotaOverviewConcurrentRace(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("随机种子 %d", seed)
	random := rand.New(rand.NewSource(seed))
	fuzzer := &indexFuzzer{t: t, random: random, catalog: indexTestCatalog()}
	var initial []*Account
	for index := range 24 {
		id := fmt.Sprintf("race-%03d@example.com", index)
		initial = append(initial, indexTestAccount(id, fuzzer.randomTier(), fuzzer.randomModels()))
		fuzzer.ids = append(fuzzer.ids, id)
	}
	fuzzer.pool = NewAccountPool(initial, 2)
	fuzzer.pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	defer func() {
		for _, end := range fuzzer.ends {
			end()
		}
		for _, lease := range fuzzer.leases {
			_ = lease.Release()
		}
	}()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	calls, unavailable := 0, 0
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			overview, err := fuzzer.pool.QuotaOverview(time.Now())
			calls++
			if errors.Is(err, ErrQuotaOverviewUnavailable) {
				unavailable++
				continue
			}
			if err != nil {
				t.Errorf("一览: %v", err)
				return
			}
			for _, row := range overview.Rows {
				if err := overviewInvariants(row); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	rounds := 60
	if testing.Short() {
		rounds = 20
	}
	for round := 1; round <= rounds; round++ {
		for range 1 + random.Intn(6) {
			fuzzer.mutate()
		}
		fuzzer.check(round)
	}
	close(stop)
	wg.Wait()
	t.Logf("一览 %d 次，索引不可用 %d 次", calls, unavailable)
	overviewVerify(t, fuzzer.pool)
}

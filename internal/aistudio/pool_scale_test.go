package aistudio

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// 合成号池的规模，按用户服务器实测环境设置：14,856 Free + 77 Ultra，其中约 12,000 个账户处于全局（"*"）每日限额冷却，
// 140 个热 Worker 账户，每个账户目录都含 gemini-3.1-pro-preview
const (
	scaleFreeAccounts    = 14856
	scaleUltraAccounts   = 77
	scaleCoolingAccounts = 12000
	scaleWarmAccounts    = 140
	scaleModel           = "gemini-3.1-pro-preview"
	scaleAliasModel      = "gemini-flash-latest"
)

// scaleCatalog 返回合成账户的模型目录：主用模型、带别名的 flash 模型以及若干陪衬模型
func scaleCatalog() []Model {
	models := []Model{
		{
			ID: scaleModel, Methods: []string{"generateContent", "countTokens", "bidiGenerateContent"},
			Capabilities: map[string]bool{"chat_model": true, "thinking": true},
		},
		{
			ID: "gemini-2.5-flash", Methods: []string{"generateContent", "countTokens"},
			Capabilities:      map[string]bool{"chat_model": true},
			CapabilityOptions: map[string][]string{"aliases": {scaleAliasModel}},
		},
		{
			ID: "gemini-3.1-flash-lite-preview", Methods: []string{"generateContent", "countTokens"},
			Capabilities: map[string]bool{"chat_model": true},
		},
		{
			ID: "imagen-4.0", Methods: []string{"predict"},
			Capabilities: map[string]bool{"image_generation": true},
		},
	}
	for index := 0; index < 20; index++ {
		models = append(models, Model{
			ID: fmt.Sprintf("filler-model-%02d", index), Methods: []string{"generateContent", "countTokens"},
			Capabilities: map[string]bool{"chat_model": true},
		})
	}
	return models
}

// scaleAccount 构造一个只在内存中的账户（没有目录，不读写磁盘）；目录内容键按 SetCatalog 的方式用目录指纹预先写好
func scaleAccount(id string, tier BenefitTier, catalog []Model, coolingUntil time.Time) *Account {
	fingerprint, _ := accountCatalogFingerprint(tier, catalog)
	account := &Account{
		ID:          id,
		Config:      AccountConfig{Label: id, Enabled: true, Locale: "en-US", Timezone: "UTC"},
		State:       AccountReady,
		BenefitTier: tier,
		Models:      cloneAccountModels(catalog),
		runtime: accountRuntimeState{
			Cooldowns: make(map[string]CooldownState), Resources: make(map[string]ResourceBinding),
			ModelAccess: make(map[string]ModelAccess), BenefitTier: tier, CatalogFingerprint: "scale",
		},
		initializedAt: time.Now(),
	}
	setCatalogKeyLocked(account, fingerprint)
	if !coolingUntil.IsZero() {
		account.runtime.Cooldowns[globalCooldownKey] = CooldownState{Until: coolingUntil.UTC(), Reason: "每日限额"}
	}
	return account
}

// scalePool 构造合成号池，返回号池与 140 个热账户 ID（都取未冷却的 Free 账户）
func scalePool(t testing.TB) (*AccountPool, []string) {
	t.Helper()
	catalog := scaleCatalog()
	coolingUntil := time.Now().Add(20 * time.Hour)
	accounts := make([]*Account, 0, scaleFreeAccounts+scaleUltraAccounts)
	warm := make([]string, 0, scaleWarmAccounts)
	cooling := 0
	for index := 0; index < scaleFreeAccounts; index++ {
		id := fmt.Sprintf("free-%05d@example.com", index)
		until := time.Time{}
		// 前 140 个 Free 账户为热账户且未冷却；其余账户中冷却账户分散在整个序列里，避免可用账户集中在一端
		if index >= scaleWarmAccounts && index%6 != 0 && cooling < scaleCoolingAccounts {
			until = coolingUntil
			cooling++
		}
		if until.IsZero() && len(warm) < scaleWarmAccounts {
			warm = append(warm, id)
		}
		accounts = append(accounts, scaleAccount(id, BenefitTierFree, catalog, until))
	}
	for index := 0; index < scaleUltraAccounts; index++ {
		accounts = append(accounts, scaleAccount(fmt.Sprintf("ultra-%03d@example.com", index), BenefitTierUltra, catalog, time.Time{}))
	}
	pool := NewAccountPool(accounts, 4)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground})
	return pool, warm
}

// scaleHarnessDuration 返回压测时长：默认 2 秒保证单元测试快速结束，POOL_SCALE_SECONDS 可改为 10 秒复现报告数据
func scaleHarnessDuration() time.Duration {
	return time.Duration(scaleHarnessEnv("POOL_SCALE_SECONDS", 2)) * time.Second
}

// scaleHarnessGoroutines 返回压测并发数，默认 64，POOL_SCALE_GOROUTINES 可改
func scaleHarnessGoroutines() int {
	return scaleHarnessEnv("POOL_SCALE_GOROUTINES", 64)
}

func scaleHarnessEnv(name string, fallback int) int {
	if value := os.Getenv(name); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			return parsed
		}
	}
	return fallback
}

// latencySummary 为一组耗时的分位统计
type latencySummary struct {
	count          int
	p50, p99, max  time.Duration
	total          time.Duration
	throughputPerS float64
}

func summarizeLatencies(samples []time.Duration, elapsed time.Duration) latencySummary {
	sort.Slice(samples, func(left, right int) bool { return samples[left] < samples[right] })
	summary := latencySummary{count: len(samples)}
	if len(samples) == 0 {
		return summary
	}
	for _, sample := range samples {
		summary.total += sample
	}
	summary.p50 = samples[len(samples)/2]
	summary.p99 = samples[min(len(samples)-1, len(samples)*99/100)]
	summary.max = samples[len(samples)-1]
	summary.throughputPerS = float64(len(samples)) / elapsed.Seconds()
	return summary
}

// poolLockSnapshot 记录账户池锁统计的快照，用于计算区间内的持锁时间
type poolLockSnapshot struct {
	holdNanos, waitNanos, acquisitions, slowHolds int64
}

func snapshotPoolLock() poolLockSnapshot {
	return poolLockSnapshot{
		holdNanos: poolLockCounters.holdNanos.Load(), waitNanos: poolLockCounters.waitNanos.Load(),
		acquisitions: poolLockCounters.acquisitions.Load(), slowHolds: poolLockCounters.slowHolds.Load(),
	}
}

// measureClassify 用 workers 个 goroutine 循环调用 ClassifyCandidates，返回调用耗时分位与区间内的锁统计
func measureClassify(
	t testing.TB, pool *AccountPool, selection AccountSelection, warm []string, workers int, duration time.Duration,
) (latencySummary, time.Duration, time.Duration) {
	t.Helper()
	ctx := context.Background()
	before := snapshotPoolLock()
	maxHoldBefore := poolLockCounters.maxHoldNanos.Load()
	poolLockCounters.maxHoldNanos.Store(0)
	deadline := time.Now().Add(duration)
	perWorker := make([][]time.Duration, workers)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	started := time.Now()
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			samples := make([]time.Duration, 0, 4096)
			for time.Now().Before(deadline) {
				begin := time.Now()
				groups, err := pool.ClassifyCandidates(ctx, selection, warm)
				samples = append(samples, time.Since(begin))
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
				if len(groups.WarmReady)+len(groups.WarmAvailable)+len(groups.StandbyReady) == 0 {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("分类结果没有可用账户")
					}
					errMu.Unlock()
					return
				}
			}
			perWorker[worker] = samples
		}(worker)
	}
	wg.Wait()
	elapsed := time.Since(started)
	if firstErr != nil {
		t.Fatalf("ClassifyCandidates 压测失败: %v", firstErr)
	}
	var samples []time.Duration
	for _, part := range perWorker {
		samples = append(samples, part...)
	}
	after := snapshotPoolLock()
	maxHold := time.Duration(poolLockCounters.maxHoldNanos.Load())
	storeMaxInt64(&poolLockCounters.maxHoldNanos, maxHoldBefore)
	summary := summarizeLatencies(samples, elapsed)
	t.Logf("ClassifyCandidates 压测 | goroutine=%d 时长=%s 调用=%d 吞吐=%.0f/s | p50=%s p99=%s max=%s | 锁：持锁总计=%s 等锁总计=%s 加锁=%d 慢持锁=%d 最长持锁=%s",
		workers, elapsed.Round(time.Millisecond), summary.count, summary.throughputPerS,
		summary.p50, summary.p99, summary.max,
		time.Duration(after.holdNanos-before.holdNanos).Round(time.Millisecond),
		time.Duration(after.waitNanos-before.waitNanos).Round(time.Millisecond),
		after.acquisitions-before.acquisitions, after.slowHolds-before.slowHolds, maxHold,
	)
	return summary, time.Duration(after.holdNanos - before.holdNanos), maxHold
}

// TestClassifyCandidatesScale 在合成的 15k 账户号池上压测候选分类：64 个 goroutine 循环调用，记录分位耗时与账户池锁的持锁时间。
// 默认只跑 2 秒并只记录数据；POOL_SCALE_ASSERT=1 时按目标断言（p99 < 5ms，最长持锁 < 20ms）
func TestClassifyCandidatesScale(t *testing.T) {
	if testing.Short() {
		t.Skip("合成号池压测在 -short 下跳过")
	}
	pool, warm := scalePool(t)
	selection := AccountSelection{ModelID: scaleModel, Method: "generateContent", Pool: PoolScopeNormal}
	groups, err := pool.ClassifyCandidates(context.Background(), selection, warm)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("合成号池分类 | WarmReady=%d WarmAvailable=%d WarmBusy=%d StandbyReady=%d StandbyBusy=%d Eligible=%v 最早冷却=%v",
		len(groups.WarmReady), len(groups.WarmAvailable), len(groups.WarmBusy), len(groups.StandbyReady), len(groups.StandbyBusy),
		groups.Eligible, groups.EarliestCooldown)
	if len(groups.WarmReady) != scaleWarmAccounts {
		t.Fatalf("WarmReady = %d，期望 %d", len(groups.WarmReady), scaleWarmAccounts)
	}
	summary, _, maxHold := measureClassify(t, pool, selection, warm, scaleHarnessGoroutines(), scaleHarnessDuration())
	if os.Getenv("POOL_SCALE_ASSERT") == "1" {
		if summary.p99 >= 5*time.Millisecond {
			t.Fatalf("ClassifyCandidates p99 = %s，期望 < 5ms", summary.p99)
		}
		if maxHold >= 20*time.Millisecond {
			t.Fatalf("账户池锁最长持锁 = %s，期望 < 20ms", maxHold)
		}
	}
}

// TestPoolAdminCallsScale 记录管理页与预热路径上重活接口在 15k 账户下的单次耗时（即持锁时间上限）
func TestPoolAdminCallsScale(t *testing.T) {
	if testing.Short() {
		t.Skip("合成号池压测在 -short 下跳过")
	}
	pool, warm := scalePool(t)
	catalog := scaleCatalog()
	timeCall := func(name string, call func()) time.Duration {
		begin := time.Now()
		call()
		elapsed := time.Since(begin)
		t.Logf("%s 耗时 %s", name, elapsed)
		return elapsed
	}
	// 第一次调用包含各账户派生缓存与索引的首次构建，第二次为稳态耗时
	for _, round := range []string{"首次", "稳态"} {
		timeCall("Status("+round+")", func() { pool.Status() })
		timeCall("CatalogModels("+round+")", func() { pool.CatalogModels(catalog) })
		timeCall("EligibleModelsIn(normal, "+round+")", func() { pool.EligibleModelsIn(PoolScopeNormal, catalog) })
		timeCall("EligibleModelsIn(ultra, "+round+")", func() { pool.EligibleModelsIn(PoolScopeUltra, catalog) })
		timeCall("CanonicalModelIDIn(normal, 别名, "+round+")", func() { pool.CanonicalModelIDIn(PoolScopeNormal, scaleAliasModel) })
		timeCall("CanonicalModelIDIn(ultra, 未知模型, "+round+")", func() { pool.CanonicalModelIDIn(PoolScopeUltra, "no-such-model") })
		timeCall("BootstrapSummary("+round+")", func() { pool.BootstrapSummary() })
		timeCall("SpareAccounts(全量, "+round+")", func() {
			pool.SpareAccounts(PoolScopeNormal, map[string]struct{}{}, []string{scaleModel}, 5*time.Minute, 0)
		})
		timeCall("SpareAccounts(limit=8, "+round+")", func() {
			pool.SpareAccounts(PoolScopeNormal, map[string]struct{}{}, []string{scaleModel}, 5*time.Minute, 8)
		})
	}
	// 状态缓存过期后的重建耗时（缓存 1 秒）
	time.Sleep(statusCacheTTL + 100*time.Millisecond)
	timeCall("Status(缓存过期后重建)", func() { pool.Status() })
	standby := make([]string, 0, 3000)
	groups, err := pool.ClassifyCandidatesCached(AccountSelection{ModelID: scaleModel, Method: "generateContent", Pool: PoolScopeNormal}, warm)
	if err != nil {
		t.Fatal(err)
	}
	standby = append(standby, groups.StandbyReady...)
	timeCall(fmt.Sprintf("PreferWarmPool(%d, 首次)", len(standby)), func() { pool.PreferWarmPool(standby) })
	timeCall(fmt.Sprintf("PreferWarmPool(%d, 稳态)", len(standby)), func() { pool.PreferWarmPool(standby) })
	timeCall("PoolStateCounts", func() { pool.PoolStateCounts() })
	timeCall("UltraAccountIDs", func() { pool.UltraAccountIDs() })
	timeCall("EnabledAccountsIn(normal)", func() { pool.EnabledAccountsIn(PoolScopeNormal) })
	timeCall("attemptCandidatesIn(normal)", func() { pool.attemptCandidatesIn(PoolScopeNormal) })
	timeCall("TryAcquireFor(AllowedAccountIDs=热账户)", func() {
		lease, _, err := pool.TryAcquireFor(context.Background(), AccountSelection{
			ModelID: scaleModel, Method: "generateContent", Pool: PoolScopeNormal, AllowedAccountIDs: warm,
		})
		if err != nil {
			t.Fatal(err)
		}
		if lease != nil {
			_ = lease.Release()
		}
	})
	// 指定账户的选号（备用账户晋升为 Worker 时的路径）按账户表定位，耗时不随账户在列表中的位置增长
	for _, accountID := range []string{"free-00001@example.com", "free-14850@example.com", "ultra-076@example.com"} {
		timeCall("TryAcquireFor(AccountID="+accountID+")", func() {
			lease, _, err := pool.TryAcquireFor(context.Background(), AccountSelection{
				ModelID: scaleModel, Method: "generateContent", AccountID: accountID,
			})
			if err != nil {
				t.Fatal(err)
			}
			if lease == nil || lease.Account().ID != accountID {
				t.Fatalf("指定账户 %s 的租约 = %v", accountID, lease)
			}
			_ = lease.Release()
		})
	}
}

// 号池额度一览的压测（docs/upstream-port.md 第七节的目标：1.5 万个账户时一次持锁不超过 2 毫秒）。
// 号池与 scalePool 同规模：14,856 Free + 77 Ultra，140 个热账户；12,000 个账户冷却，其中三分之一是全局冷却，其余在每个模型上
// 各有作用域冷却（额度用完的账号通常每个模型都用完）；原因按 96% 每日限额、2.5% 分钟限额或限流、1% 403 或需要验证、其余为其他
const (
	scaleQuotaModels       = 20
	scaleQuotaHeavyModels  = 64
	scaleQuotaHoldBudget   = 2 * time.Millisecond
	scaleQuotaOverviewRuns = 200
)

// scaleQuotaReason 返回第 cooling 个冷却账户的冷却原因（按千分比分配类别）与是否为每日限额。按写入处的原文，不用加类别时新增的常量：
// BenchmarkCandidateSetRebuild 要能放回加类别之前的版本对比
func scaleQuotaReason(cooling int) (string, bool) {
	switch slot := cooling % 1000; {
	case slot < 960:
		return DailyQuotaKind + ": 合成", true
	case slot < 985 && slot%2 == 0:
		return MinuteQuotaKind + ": 合成", false
	case slot < 985:
		return RateLimitKind + ": 连续限流第 2 档，合成", false
	case slot < 995 && slot%2 == 0:
		return "无权限（模型）: 合成", false
	case slot < 995:
		return ModelVerifyRequiredReason, false
	default:
		return "疑似登录失效，等待复核：合成", false
	}
}

// scaleQuotaPool 构造额度一览的合成号池，返回号池、热账户与模型列表（models 个只支持 generateContent 的模型）
func scaleQuotaPool(t testing.TB, models int) (*AccountPool, []string, []string) {
	t.Helper()
	var catalog []Model
	var modelIDs []string
	for index := range models {
		id := fmt.Sprintf("quota-model-%02d", index)
		modelIDs = append(modelIDs, id)
		catalog = append(catalog, Model{ID: id, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}})
	}
	now := time.Now()
	accounts := make([]*Account, 0, scaleFreeAccounts+scaleUltraAccounts)
	warm := make([]string, 0, scaleWarmAccounts)
	cooling := 0
	for index := range scaleFreeAccounts {
		id := fmt.Sprintf("free-%05d@example.com", index)
		account := scaleAccount(id, BenefitTierFree, catalog, time.Time{})
		if index >= scaleWarmAccounts && index%6 != 0 && cooling < scaleCoolingAccounts {
			reason, daily := scaleQuotaReason(cooling)
			until := now.Add(20*time.Hour + time.Duration(cooling)*time.Millisecond)
			if !daily {
				until = now.Add(30*time.Minute + time.Duration(cooling)*time.Millisecond)
			}
			if cooling%3 == 0 {
				account.runtime.Cooldowns[globalCooldownKey] = CooldownState{Until: until.UTC(), Reason: reason}
			} else {
				for _, modelID := range modelIDs {
					account.runtime.Cooldowns[modelID] = CooldownState{Until: until.UTC(), Reason: reason}
				}
			}
			cooling++
		} else if len(warm) < scaleWarmAccounts {
			warm = append(warm, id)
		}
		accounts = append(accounts, account)
	}
	for index := range scaleUltraAccounts {
		accounts = append(accounts, scaleAccount(fmt.Sprintf("ultra-%03d@example.com", index), BenefitTierUltra, catalog, time.Time{}))
	}
	pool := NewAccountPool(accounts, 4)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground})
	return pool, warm, modelIDs
}

// scaleQuotaSets 建立候选集：每个模型按 scopes 各一个规范生成集，noise 为真时另加每个模型的 countTokens 集（不统计的陪衬）
func scaleQuotaSets(pool *AccountPool, modelIDs []string, scopes []PoolScope, noise bool) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	now := time.Now()
	for _, modelID := range modelIDs {
		for _, scope := range scopes {
			pool.candidateSetLocked(AccountSelection{ModelID: modelID, Method: "generateContent", Pool: scope}, now)
		}
		if noise {
			pool.candidateSetLocked(AccountSelection{ModelID: modelID, Method: "countTokens", Pool: PoolScopeNormal}, now)
		}
	}
}

// measureQuotaOverview 调用 runs 次一览，检查每次结果的不变量，返回持锁时长的分位统计。先做一次完整的垃圾回收并预热几次：
// 合成号池刚建好时后台回收还在进行，量的是扫描本身的持锁，不是建号池留下的回收
func measureQuotaOverview(t testing.TB, pool *AccountPool, runs int, check func(QuotaOverview) error) latencySummary {
	t.Helper()
	runtime.GC()
	for range 5 {
		if _, err := pool.QuotaOverview(time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	holds := make([]time.Duration, 0, runs)
	started := time.Now()
	for range runs {
		overview, err := pool.QuotaOverview(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := check(overview); err != nil {
			t.Fatal(err)
		}
		holds = append(holds, overview.Hold)
	}
	return summarizeLatencies(holds, time.Since(started))
}

// scaleQuotaRowCheck 检查一览的每一行：不变量成立，普通号池的行 14,856 个候选、12,000 个冷却按原因分配，Ultra 号池的行 77 个都可用
func scaleQuotaRowCheck(models int) func(QuotaOverview) error {
	return func(overview QuotaOverview) error {
		normal := 0
		for _, row := range overview.Rows {
			if err := overviewInvariants(row); err != nil {
				return err
			}
			switch row.Pool {
			case PoolScopeNormal:
				normal++
				if row.Total != scaleFreeAccounts || row.Available != scaleFreeAccounts-scaleCoolingAccounts || row.Exhausted != 11520 ||
					row.Cooling != 300 || row.Forbidden != 120 || row.Other != 60 {
					return fmt.Errorf("普通号池行 %+v 与合成号池不符", row)
				}
			case PoolScopeUltra:
				if row.Total != scaleUltraAccounts || row.Available != scaleUltraAccounts {
					return fmt.Errorf("Ultra 号池行 %+v 与合成号池不符", row)
				}
			default:
				return fmt.Errorf("意外的行 %+v", row)
			}
		}
		if normal != models {
			return fmt.Errorf("普通号池 %d 行，期望 %d", normal, models)
		}
		return nil
	}
}

// scaleQuotaAssert 为真时按 2 毫秒断言持锁：需要 POOL_SCALE_ASSERT=1，竞争检测下不断言（检测让扫描慢一个数量级）
func scaleQuotaAssert() bool {
	return os.Getenv("POOL_SCALE_ASSERT") == "1" && !raceEnabled
}

// TestQuotaOverviewScale 在合成号池上连调 200 次一览：20 个模型 × 普通、Ultra 号池的规范集，另有 20 个不统计的陪衬集。
// 总是检查只读（候选索引与各集前后不变）与每行的计数；POOL_SCALE_ASSERT=1 且不在竞争检测下时断言 p99 与最长持锁都不超过 2 毫秒
// （最长持锁是单次取样，一次系统调度或 GC 的抖动就能让它超过，失败时先复跑再当真）。
// 64 个重集（64 个模型的普通号池集，都有冷却成员：每个都要扫一遍长度为账户总数的数组）的变体只记录数据（规格 Q2 接受这个尾部时
// 的前提不对，正在重新确认，见 docs/development.md），另设 QUOTA_OVERVIEW_HEAVY_ASSERT=1 时才断言。并发变体在 64 个 goroutine 分类的同时每 10 毫秒取一次一览，
// POOL_SCALE_ASSERT=1 且不在竞争检测下时断言账户池最长持锁 < 20ms（含一览的持锁）；分类 p99 < 5ms 是分类压测原有的目标，
// 由 TestClassifyCandidatesScale 断言，4 核机器上 64 个 goroutine 排队，没有一览时也达不到，这里只记录，
// 另设 QUOTA_OVERVIEW_CLASSIFY_ASSERT=1 时才断言，免得 POOL_SCALE_ASSERT=1 的失败指不到一览
func TestQuotaOverviewScale(t *testing.T) {
	if testing.Short() {
		t.Skip("合成号池压测在 -short 下跳过")
	}
	pool, warm, modelIDs := scaleQuotaPool(t, scaleQuotaModels)
	scaleQuotaSets(pool, modelIDs, []PoolScope{PoolScopeNormal, PoolScopeUltra}, true)
	before := snapshotOverviewPool(pool)
	summary := measureQuotaOverview(t, pool, scaleQuotaOverviewRuns, scaleQuotaRowCheck(scaleQuotaModels))
	if after := snapshotOverviewPool(pool); before.sched != after.sched || !reflect.DeepEqual(before, after) {
		t.Fatal("一览改动了候选索引或账户池状态")
	}
	overview, err := pool.QuotaOverview(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("额度一览 | 候选集=%d（扫描 %d） 调用=%d | 持锁 p50=%s p99=%s max=%s",
		len(before.sets), overview.Sets, summary.count, summary.p50, summary.p99, summary.max)
	if scaleQuotaAssert() && (summary.p99 > scaleQuotaHoldBudget || summary.max > scaleQuotaHoldBudget) {
		t.Fatalf("额度一览持锁 p99=%s max=%s，期望都不超过 %s", summary.p99, summary.max, scaleQuotaHoldBudget)
	}

	t.Run("heavy", func(t *testing.T) {
		heavy, _, heavyModels := scaleQuotaPool(t, scaleQuotaHeavyModels)
		scaleQuotaSets(heavy, heavyModels, []PoolScope{PoolScopeNormal}, false)
		summary := measureQuotaOverview(t, heavy, scaleQuotaOverviewRuns, scaleQuotaRowCheck(scaleQuotaHeavyModels))
		t.Logf("额度一览（64 个重集） | 调用=%d | 持锁 p50=%s p99=%s max=%s", summary.count, summary.p50, summary.p99, summary.max)
		if scaleQuotaAssert() && os.Getenv("QUOTA_OVERVIEW_HEAVY_ASSERT") == "1" &&
			(summary.p99 > scaleQuotaHoldBudget || summary.max > scaleQuotaHoldBudget) {
			t.Fatalf("64 个重集时额度一览持锁 p99=%s max=%s，期望都不超过 %s", summary.p99, summary.max, scaleQuotaHoldBudget)
		}
	})

	t.Run("concurrent", func(t *testing.T) {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var overviewHolds []time.Duration
		var overviewErr error
		wg.Go(func() {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
				}
				overview, err := pool.QuotaOverview(time.Now())
				if err == nil {
					err = scaleQuotaRowCheck(scaleQuotaModels)(overview)
				}
				if err != nil {
					overviewErr = err
					return
				}
				overviewHolds = append(overviewHolds, overview.Hold)
			}
		})
		selection := AccountSelection{ModelID: modelIDs[0], Method: "generateContent", Pool: PoolScopeNormal}
		classify, _, maxHold := measureClassify(t, pool, selection, warm, scaleHarnessGoroutines(), scaleHarnessDuration())
		close(stop)
		wg.Wait()
		if overviewErr != nil {
			t.Fatal(overviewErr)
		}
		holds := summarizeLatencies(overviewHolds, time.Second)
		t.Logf("分类压测期间的额度一览 | 调用=%d | 持锁 p50=%s p99=%s max=%s", holds.count, holds.p50, holds.p99, holds.max)
		t.Logf("一览并发时的分类 | p50=%s p99=%s max=%s | 账户池最长持锁=%s", classify.p50, classify.p99, classify.max, maxHold)
		if scaleQuotaAssert() {
			if os.Getenv("QUOTA_OVERVIEW_CLASSIFY_ASSERT") == "1" && classify.p99 >= 5*time.Millisecond {
				t.Fatalf("一览并发时 ClassifyCandidates p99 = %s，期望 < 5ms", classify.p99)
			}
			if maxHold >= 20*time.Millisecond {
				t.Fatalf("一览并发时账户池锁最长持锁 = %s，期望 < 20ms", maxHold)
			}
		}
	})
}

// BenchmarkQuotaOverview 为 TestQuotaOverviewScale 的号池（20 个模型 × 普通、Ultra 号池，另有 20 个陪衬集）上一次一览的耗时，
// 另报平均持锁（hold-µs/op）
func BenchmarkQuotaOverview(b *testing.B) {
	pool, _, modelIDs := scaleQuotaPool(b, scaleQuotaModels)
	scaleQuotaSets(pool, modelIDs, []PoolScope{PoolScopeNormal, PoolScopeUltra}, true)
	var hold time.Duration
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		overview, err := pool.QuotaOverview(time.Now())
		if err != nil {
			b.Fatal(err)
		}
		hold += overview.Hold
	}
	b.ReportMetric(float64(hold.Microseconds())/float64(b.N), "hold-µs/op")
}

// BenchmarkCandidateSetRebuild 为合成号池（scaleQuotaPool，1.5 万个账户、1.2 万个冷却）上一个重集（普通号池、覆盖全部 Free 账户）
// 全量重建一次的耗时：候选集另存冷却类别后，重建要多读决定期限的那一条冷却的原因。只用重建前后都有的函数，可以与加类别之前的版本对比
func BenchmarkCandidateSetRebuild(b *testing.B) {
	pool, _, modelIDs := scaleQuotaPool(b, scaleQuotaModels)
	selection := AccountSelection{ModelID: modelIDs[0], Method: "generateContent", Pool: PoolScopeNormal}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	set := pool.candidateSetLocked(selection, time.Now())
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		pool.rebuildCandidateSetLocked(set, time.Now())
	}
}

// cachedModelsBenchPool 返回 1.24 万个账户的内存账户池，Build 启用：Playground 目录为形状接近解析结果的 internTestCatalog(60, 15)，
// Build 目录 35 个模型（20 个与 Playground 同 ID）。shared 为假时每个账户各一份拷贝（按内容共用之前），为真时全部共用一份
func cachedModelsBenchPool(b *testing.B, shared bool) *AccountPool {
	b.Helper()
	const accounts = 12400
	playground := internTestCatalog(60, 15)
	buildRaw := internTestBuildRaw(35, 20)
	build, _, err := ParseBuildModels(buildRaw)
	if err != nil {
		b.Fatal(err)
	}
	var interns catalogInterns
	sharedPlayground, _ := interns.intern(playground)
	sharedBuild, _ := interns.intern(build)
	list := make([]*Account, 0, accounts)
	for index := 0; index < accounts; index++ {
		account := indexTestAccount(fmt.Sprintf("bench-%05d@example.com", index), BenefitTierFree, nil)
		account.Models, account.buildModels = sharedPlayground, sharedBuild
		if !shared {
			fresh, _, err := ParseBuildModels(buildRaw)
			if err != nil {
				b.Fatal(err)
			}
			account.Models, account.buildModels = cloneAccountModels(playground), cloneAccountModels(fresh)
		}
		list = append(list, account)
	}
	pool := NewAccountPool(list, 2)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	return pool
}

// BenchmarkCachedModels 为 CachedModels 在 1.24 万个账户上的开销，分开报告账户池锁内（收集各账户目录与 buildOnlyModelsLocked）与
// 锁外合并（mergeModelSets）的时间：distinct 为每个账户各一份目录（按内容共用之前），shared 为全部共用一份；reference 为改前逐份处理
func BenchmarkCachedModels(b *testing.B) {
	for _, shared := range []bool{false, true} {
		name := "distinct"
		if shared {
			name = "shared"
		}
		b.Run(name, func(b *testing.B) {
			pool := cachedModelsBenchPool(b, shared)
			for _, variant := range []string{"reference", "dedupe"} {
				buildOnly, merge := (*AccountPool).buildOnlyModelsLocked, mergeModelSets
				if variant == "reference" {
					buildOnly, merge = referenceBuildOnlyModelsLocked, referenceMergeModelSets
				}
				b.Run(variant, func(b *testing.B) {
					var locked, merging time.Duration
					for b.Loop() {
						// 与 CachedModels 相同，只是分开计时
						start := time.Now()
						pool.mu.Lock()
						sets := make([][]Model, 0, len(pool.accounts)+1)
						for _, account := range pool.accounts {
							if account != nil && account.Config.Enabled && len(account.Models) > 0 {
								sets = append(sets, account.Models)
							}
						}
						sets = append(sets, buildOnly(pool))
						pool.mu.Unlock()
						middle := time.Now()
						merge(sets)
						locked += middle.Sub(start)
						merging += time.Since(middle)
					}
					b.ReportMetric(float64(locked.Nanoseconds())/float64(b.N), "lock-ns/op")
					b.ReportMetric(float64(merging.Nanoseconds())/float64(b.N), "merge-ns/op")
				})
			}
		})
	}
}

// BenchmarkBuildOnlyModels 为合成号池（scalePool，14,933 个账户）启用 Build、全部账户共用一份 Build 目录（35 或 50 个模型，其中 20 个与
// Playground 同 ID）时 buildOnlyModelsLocked 在账户池锁内的时间；reference 为改前逐个账户处理
func BenchmarkBuildOnlyModels(b *testing.B) {
	pool, _ := scalePool(b)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	catalog := scaleCatalog()
	for _, size := range []int{35, 50} {
		build := make([]Model, 0, size)
		for index := 0; index < size; index++ {
			id := fmt.Sprintf("bench-build-only-%02d", index)
			if index < 20 {
				id = catalog[index].ID
			}
			build = append(build, Model{ID: id, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}})
		}
		var interns catalogInterns
		shared, _ := interns.intern(build)
		pool.mu.Lock()
		for _, account := range pool.accounts {
			account.buildModels = shared
		}
		pool.eligibilityVersion++
		pool.mu.Unlock()
		for _, variant := range []string{"reference", "dedupe"} {
			buildOnly := (*AccountPool).buildOnlyModelsLocked
			if variant == "reference" {
				buildOnly = referenceBuildOnlyModelsLocked
			}
			b.Run(fmt.Sprintf("%d/%s", size, variant), func(b *testing.B) {
				for b.Loop() {
					pool.mu.Lock()
					buildOnly(pool)
					pool.mu.Unlock()
				}
			})
		}
	}
}

// BenchmarkInternCatalogHit 为目录同步时取得共用切片、内容已在共用表里（多数同步）的开销：拷贝、散列与 reflect.DeepEqual，在账户池锁外
func BenchmarkInternCatalogHit(b *testing.B) {
	pool := NewAccountPool(nil, 1)
	catalog := internTestCatalog(60, 15)
	pool.internCatalog(catalog)
	input := cloneModels(catalog)
	b.ReportAllocs()
	for b.Loop() {
		pool.internCatalog(input)
	}
}

// BenchmarkMergeModelSets12k 为锁外合并的开销：parse 为 1.24 万份 internTestCatalog(60, 15)，scale 为 scalePool 的 14,933 份
// 24 个模型的小目录（两种目录形状的数字不能混比）；shared 为全部是同一份切片，distinct 为各自一份；reference 为改前逐份合并
func BenchmarkMergeModelSets12k(b *testing.B) {
	sets := func(count int, catalog []Model, shared bool) [][]Model {
		result := make([][]Model, count)
		for index := range result {
			result[index] = catalog
			if !shared {
				result[index] = cloneAccountModels(catalog)
			}
		}
		return result
	}
	for _, shape := range []struct {
		name    string
		count   int
		catalog func() []Model
	}{
		{name: "parse", count: 12400, catalog: func() []Model { return internTestCatalog(60, 15) }},
		{name: "scale", count: scaleFreeAccounts + scaleUltraAccounts, catalog: scaleCatalog},
	} {
		for _, shared := range []bool{false, true} {
			name := shape.name + "/distinct"
			if shared {
				name = shape.name + "/shared"
			}
			input := sets(shape.count, cloneAccountModels(shape.catalog()), shared)
			for _, variant := range []string{"reference", "dedupe"} {
				merge := mergeModelSets
				if variant == "reference" {
					merge = referenceMergeModelSets
				}
				b.Run(name+"/"+variant, func(b *testing.B) {
					for b.Loop() {
						merge(input)
					}
				})
			}
		}
	}
}

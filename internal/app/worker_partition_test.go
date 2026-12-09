package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

const (
	partitionNormalA = "normal-a@example.com"
	partitionNormalB = "normal-b@example.com"
	partitionNormalC = "normal-c@example.com"
	partitionUltraA  = "ultra-a@example.com"
	partitionUltraB  = "ultra-b@example.com"
	partitionUltraC  = "ultra-c@example.com"
	// partitionUltraModel 只在 Ultra 账户 B 的目录中出现，用来让请求只能使用 Ultra 账户 B
	partitionUltraModel = "ultra-only-model"
)

// partitionTestManager 创建纯 Go 后端（启动立即返回 stub Worker）的管理器：ultraIDs 的权益为 Ultra；
// 普通分区与 Ultra 分区的常驻数、峰值数分别为 normalWarm/normalMax 与 ultraWarm/ultraMax
func partitionTestManager(
	t *testing.T, normalIDs []string, ultraIDs []string, normalWarm, normalMax, ultraWarm, ultraMax int,
) (*accountWorkerManager, *aistudio.AccountPool, *requestRegistry) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pool, accounts := testAccountPool(t, append(slices.Clone(normalIDs), ultraIDs...)...)
	for _, accountID := range ultraIDs {
		models := []aistudio.Model{{
			ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens", "bidiGenerateContent"},
			Capabilities: map[string]bool{"chat_model": true, "transcription_output": true},
		}}
		if accountID == partitionUltraB {
			models = append(models, aistudio.Model{
				ID: partitionUltraModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
			})
		}
		if err := pool.SetCatalog(accountID, aistudio.BenefitTierUltra, models); err != nil {
			t.Fatal(err)
		}
	}
	requests := newRequestRegistry(ctx)
	manager := newAccountWorkerManager(pool, accounts, requests, "", "", time.Minute, normalWarm, normalMax, 2, false)
	manager.setUltraCapacity(ultraWarm, ultraMax)
	manager.launch = func(_ context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager, pool, requests
}

func sortedWarm(manager *accountWorkerManager) []string {
	warm := manager.WarmAccountIDs()
	slices.Sort(warm)
	return warm
}

// holdLease 让账户处于忙碌状态（不能作为淘汰对象），返回释放函数
func holdLease(t *testing.T, pool *aistudio.AccountPool, accountID string) func() {
	t.Helper()
	lease, err := pool.AcquireFor(context.Background(), aistudio.AccountSelection{AccountID: accountID})
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = lease.Release() }
}

// TestWorkerPartitionCaps 两个分区的峰值数分别计算：普通分区满了不影响 Ultra 账户启动；分区已满时只淘汰同分区的空闲 Worker，
// 不会为普通账户淘汰 Ultra Worker，也不会为 Ultra 账户淘汰普通 Worker；调大峰值数后立即可以启动
func TestWorkerPartitionCaps(t *testing.T) {
	manager, pool, _ := partitionTestManager(t,
		[]string{partitionNormalA, partitionNormalB}, []string{partitionUltraA, partitionUltraB}, 1, 1, 1, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := manager.promote(ctx, partitionNormalA, testRuntimeModel); err != nil {
		t.Fatalf("普通账户启动失败: %v", err)
	}
	if _, err := manager.promote(ctx, partitionUltraA, testRuntimeModel); err != nil {
		t.Fatalf("普通分区已满时 Ultra 账户应能启动: %v", err)
	}
	if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionUltraA}) {
		t.Fatalf("驻留 Worker = %v", got)
	}

	// 普通分区已满且唯一的普通 Worker 正忙：普通账户不能启动，空闲的 Ultra Worker 不能被淘汰
	release := holdLease(t, pool, partitionNormalA)
	if _, err := manager.promote(ctx, partitionNormalB, testRuntimeModel); !errors.Is(err, errAccountWorkerCapacity) {
		t.Fatalf("普通分区已满：err = %v，期望 Worker 槽位已满", err)
	}
	if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionUltraA}) {
		t.Fatalf("普通账户启动不应淘汰 Ultra Worker，驻留 Worker = %v", got)
	}
	if victim := manager.idleWarmVictimFor(partitionNormalB, testRuntimeModel, false, aistudio.PoolScopeNormal); victim != "" {
		t.Fatalf("普通分区的淘汰对象 = %q，期望没有（普通 Worker 正忙，Ultra Worker 不属于该分区）", victim)
	}

	// Ultra 分区已满：淘汰同分区空闲的 Ultra Worker，普通 Worker 不受影响
	if _, err := manager.promote(ctx, partitionUltraB, testRuntimeModel); err != nil {
		t.Fatalf("Ultra 分区内替换失败: %v", err)
	}
	if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionUltraB}) {
		t.Fatalf("Ultra 账户启动只应淘汰 Ultra Worker，驻留 Worker = %v", got)
	}
	release()

	// 热更新调大普通分区峰值数后立即可以扩容，不影响 Ultra 分区
	cfg := config.Default()
	cfg.WarmWorkerLimit, cfg.MaxActiveWorkers, cfg.WarmStartupConcurrency = 1, 2, 1
	cfg.UltraWarmWorkerLimit, cfg.UltraMaxActiveWorkers = 1, 1
	manager.applyLiveSettings(cfg)
	release = holdLease(t, pool, partitionNormalA)
	defer release()
	if _, err := manager.promote(ctx, partitionNormalB, testRuntimeModel); err != nil {
		t.Fatalf("调大普通分区峰值数后应能扩容: %v", err)
	}
	if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionNormalB, partitionUltraB}) {
		t.Fatalf("扩容后驻留 Worker = %v", got)
	}
	if occupied := manager.occupiedWorkersIn(aistudio.PoolScopeUltra, pool.PartitionMembers()); occupied.slots != 1 {
		t.Fatalf("Ultra 分区占用 %d 个槽位，期望 1", occupied.slots)
	}
	if occupied := manager.occupiedWorkersIn(aistudio.PoolScopeNormal, pool.PartitionMembers()); occupied.slots != 2 {
		t.Fatalf("普通分区占用 %d 个槽位，期望 2", occupied.slots)
	}
}

// TestExpandableSkipsShortCoolingVictim 分区已满时后台扩容只替换冷却剩余不少于 ShortCooldownMax 的空闲 Worker：
// 驻留的 A 只是短冷却（分钟限额，一分钟内恢复）时不为备用账户 B 替换它，冷却 3 分钟时可以
func TestExpandableSkipsShortCoolingVictim(t *testing.T) {
	manager, pool, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, nil, 1, 1, 0, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := manager.promote(ctx, partitionNormalA, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkCooldownIfGeneration(partitionNormalA, "", pool.ModelAccessGeneration(partitionNormalA),
		time.Now(), time.Now().Add(30*time.Second), aistudio.MinuteQuotaKind+": 每分钟 12 次"); err != nil {
		t.Fatal(err)
	}
	capacity := manager.standbyCapacity(manager.WarmAccountIDs(), testRuntimeModel)
	if got := capacity.expandable([]string{partitionNormalB}); got != "" {
		t.Fatalf("A 只是短冷却时不应为 B 扩容替换它，实际 %q", got)
	}
	if err := pool.MarkCooldownIfGeneration(partitionNormalA, "", pool.ModelAccessGeneration(partitionNormalA),
		time.Now(), time.Now().Add(3*time.Minute), aistudio.MinuteQuotaKind+": 每分钟 12 次"); err != nil {
		t.Fatal(err)
	}
	capacity = manager.standbyCapacity(manager.WarmAccountIDs(), testRuntimeModel)
	if got := capacity.expandable([]string{partitionNormalB}); got != partitionNormalB {
		t.Fatalf("A 冷却 3 分钟时应可为 B 扩容替换它，实际 %q", got)
	}
}

// TestPrewarmTargetsPerPartition 预热把每个分区从自己的账户补齐到自己的常驻数；Ultra 常驻数为 0 时只按需启动
func TestPrewarmTargetsPerPartition(t *testing.T) {
	for _, test := range []struct {
		name               string
		ultraWarm          int
		wantNormal, wantUl int
	}{
		{name: "两个分区分别补齐", ultraWarm: 2, wantNormal: 1, wantUl: 2},
		{name: "Ultra 常驻数为 0", ultraWarm: 0, wantNormal: 1, wantUl: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, _, _ := partitionTestManager(t,
				[]string{partitionNormalA, partitionNormalB, partitionNormalC},
				[]string{partitionUltraA, partitionUltraB, partitionUltraC}, 1, 3, test.ultraWarm, 3)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := <-manager.StartPrewarm(ctx); err != nil {
				t.Fatalf("预热失败: %v", err)
			}
			manager.waitPrewarm()
			if got := len(manager.warmAccountIDsIn(aistudio.PoolScopeNormal)); got != test.wantNormal {
				t.Fatalf("普通分区驻留 %d 个，期望 %d", got, test.wantNormal)
			}
			if got := len(manager.warmAccountIDsIn(aistudio.PoolScopeUltra)); got != test.wantUl {
				t.Fatalf("Ultra 分区驻留 %d 个，期望 %d", got, test.wantUl)
			}
			if got := manager.PrewarmTarget(); got != test.wantNormal+test.wantUl {
				t.Fatalf("预热目标 = %d，期望 %d", got, test.wantNormal+test.wantUl)
			}
			if manager.prewarmNeeded() {
				t.Fatal("两个分区都已达标，不应再预热")
			}
		})
	}
}

// TestPrewarmWithoutUltraAccounts 没有 Ultra 账户时预热与原来一样只补齐普通分区，不为空的 Ultra 分区分类候选
func TestPrewarmWithoutUltraAccounts(t *testing.T) {
	manager, _, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB, partitionNormalC}, nil, 2, 5, 2, 5)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := <-manager.StartPrewarm(ctx); err != nil {
		t.Fatalf("预热失败: %v", err)
	}
	manager.waitPrewarm()
	if got := len(manager.WarmAccountIDs()); got != 2 {
		t.Fatalf("驻留 %d 个，期望 2", got)
	}
	if manager.PrewarmTarget() != 2 || manager.prewarmTargetFor(aistudio.PoolScopeUltra) != 0 || manager.prewarmNeeded() {
		t.Fatalf("没有 Ultra 账户时预热目标 = %d（Ultra %d），期望 2（Ultra 0）", manager.PrewarmTarget(), manager.prewarmTargetFor(aistudio.PoolScopeUltra))
	}
	if reason := manager.prewarmState().Reason; reason != "" {
		t.Fatalf("预热不应记录等待原因: %q", reason)
	}
}

// TestReapIdleWorkerPerPartition 空闲回收按分区各自的常驻数：普通分区多出的 Worker 被回收，Ultra Worker 不受影响；
// Ultra 常驻数调为 0 后回收 Ultra Worker
func TestReapIdleWorkerPerPartition(t *testing.T) {
	manager, _, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, []string{partitionUltraA}, 1, 3, 1, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, accountID := range []string{partitionNormalA, partitionNormalB, partitionUltraA} {
		if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
	}
	later := time.Now().Add(time.Hour)
	for manager.reapIdleWorker(later) {
	}
	if normal, ultra := len(manager.warmAccountIDsIn(aistudio.PoolScopeNormal)), len(manager.warmAccountIDsIn(aistudio.PoolScopeUltra)); normal != 1 || ultra != 1 {
		t.Fatalf("回收后普通 %d 个、Ultra %d 个，期望各 1 个", normal, ultra)
	}
	manager.setUltraCapacity(0, 3)
	for manager.reapIdleWorker(later) {
	}
	if normal, ultra := len(manager.warmAccountIDsIn(aistudio.PoolScopeNormal)), len(manager.warmAccountIDsIn(aistudio.PoolScopeUltra)); normal != 1 || ultra != 0 {
		t.Fatalf("Ultra 常驻数为 0 后普通 %d 个、Ultra %d 个，期望 1 与 0", normal, ultra)
	}
}

// TestReapIdleWorkerAfterLongLease 空闲回收按最近活动时间判断：长租约（开始输出后的长流）刚释放的 Worker 不算空闲超时，
// 回收真正空闲的那个；原先只按取得租约的时间判断，刚结束长流的 Worker 反而先被关闭
func TestReapIdleWorkerAfterLongLease(t *testing.T) {
	manager, pool, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, nil, 1, 3, 1, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, accountID := range []string{partitionNormalA, partitionNormalB} {
		if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
	}
	releaseLong := holdLease(t, pool, partitionNormalA)
	holdLease(t, pool, partitionNormalB)()
	time.Sleep(100 * time.Millisecond)
	releaseLong()
	if !manager.reapIdleWorker(time.Now().Add(-50 * time.Millisecond)) {
		t.Fatal("应回收空闲超时的 Worker")
	}
	if warm := sortedWarm(manager); !slices.Equal(warm, []string{partitionNormalA}) {
		t.Fatalf("回收后驻留 %v，期望留下刚结束长租约的 %s、回收空闲的 %s", warm, partitionNormalA, partitionNormalB)
	}
}

// TestStandbyCapacityPerPartition 请求调度按备用账户所在分区判断能否启动：普通分区已满时选同一批候选里的 Ultra 账户；
// 都满时只有允许淘汰且同分区有空闲 Worker 才选
func TestStandbyCapacityPerPartition(t *testing.T) {
	manager, _, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, []string{partitionUltraA, partitionUltraB}, 1, 1, 1, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := manager.promote(ctx, partitionNormalA, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	capacity := manager.standbyCapacity(manager.WarmAccountIDs(), testRuntimeModel)
	standby := []string{partitionNormalB, partitionUltraA}
	if got := capacity.promotable(standby, false); got != partitionUltraA {
		t.Fatalf("普通分区已满时应选 Ultra 账户，实际 %q", got)
	}
	if got := capacity.expandable(standby); got != partitionUltraA {
		t.Fatalf("普通分区已满时后台扩容应选 Ultra 账户，实际 %q", got)
	}
	if got := capacity.promotable([]string{partitionNormalB}, false); got != "" {
		t.Fatalf("普通分区已满且不允许淘汰时不应选普通账户，实际 %q", got)
	}
	if got := capacity.promotable([]string{partitionNormalB}, true); got != partitionNormalB {
		t.Fatalf("允许淘汰同分区空闲 Worker 时应选普通账户，实际 %q", got)
	}
	if _, err := manager.promote(ctx, partitionUltraA, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	capacity = manager.standbyCapacity(manager.WarmAccountIDs(), testRuntimeModel)
	if got := capacity.promotable([]string{partitionUltraB}, false); got != "" {
		t.Fatalf("Ultra 分区已满时不应选 Ultra 账户，实际 %q", got)
	}
}

// TestStandbyPreferredPrimaryBeforeHot 请求路径为其他模型挑备用账号（后台扩容与现场启动，见 preferred）与预热、替补同一口径：
// 先比能服务的主用模型个数、再比热门模型（不含主用模型）个数，冷却剩余不少于 coldRankMinRemaining（2 分钟）就算不能服务。
// A（ID 最小）对主用模型 403 冷却 6 小时、能服务热门模型，B 在热门模型上每日限额冷却 2 小时、能服务主用模型，C 对主用模型的 403 冷却
// 只剩 10 分钟；原先按主用与热门合计个数、15 分钟阈值计分，C 合计 2 个排第一，A、B 同为 1 个按 ID 先 A，启动的都是对主用模型冷却的账号
func TestStandbyPreferredPrimaryBeforeHot(t *testing.T) {
	const (
		forbidden = "prefer-a@example.com"
		hotCooled = "prefer-b@example.com"
		expiring  = "prefer-c@example.com"
		warm      = "prefer-w@example.com"
		requested = "prefer-other-model"
	)
	accounts := []string{forbidden, hotCooled, expiring, warm}
	env := newDrainEnv(t, accounts, 1, 4)
	catalog := []aistudio.Model{
		{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: drainProModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: requested, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	for _, accountID := range accounts {
		if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, catalog); err != nil {
			t.Fatal(err)
		}
	}
	env.manager.setHotModels([]string{testRuntimeModel})
	env.promote(t, warm)
	forbidPrimary(t, env, forbidden)
	coolBothChannels(t, env, hotCooled, testRuntimeModel, 2*time.Hour, "每日限额")
	coolBothChannels(t, env, expiring, drainProModel, 10*time.Minute, forbiddenModelReasonPrefix+"The caller does not have permission")
	selection := aistudio.AccountSelection{ModelID: requested, Method: "generateContent"}
	groups, err := env.pool.ClassifyCandidates(env.ctx, selection, env.manager.ReadyWarmAccountIDs())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(groups.StandbyReady, accounts[:3]) {
		t.Fatalf("备用账号应按 ID 排列: %v", groups.StandbyReady)
	}
	combined := env.pool.ServeableCounts(groups.StandbyReady, env.manager.deadSlotModelsFor(aistudio.PoolScopeNormal), rotationMinRemaining)
	if combined[forbidden] != 1 || combined[hotCooled] != 1 || combined[expiring] != 2 {
		t.Fatalf("主用与热门合计个数（15 分钟阈值）= %v，期望 A、B 同为 1、C 为 2（这个用例要覆盖合计同分与 15 分钟窗口）", combined)
	}
	want := []string{hotCooled, forbidden, expiring}
	capacity := env.manager.standbyCapacity(env.manager.WarmAccountIDs(), requested)
	if got := capacity.preferred(groups.StandbyReady)[0]; !slices.Equal(got, want) {
		t.Fatalf("备用账号排序 = %v，期望 %v：能服务主用模型的 B 在前，对主用模型冷却的 A、C 在后", got, want)
	}
	if got := env.manager.rankColdCandidates(aistudio.PoolScopeNormal, groups.StandbyReady); !slices.Equal(got, want) {
		t.Fatalf("预热与替补的排序 = %v，应与备用账号排序同为 %v", got, want)
	}
	if got := capacity.expandable(groups.StandbyReady); got != hotCooled {
		t.Fatalf("后台扩容应选能服务主用模型的 %s，实际 %q", hotCooled, got)
	}
	if got := capacity.promotable(groups.StandbyReady, false); got != hotCooled {
		t.Fatalf("现场启动应选能服务主用模型的 %s，实际 %q", hotCooled, got)
	}
	// 端到端：唯一的热 Worker 被占满，其他模型的请求启动的是 B
	releaseFirst := holdLease(t, env.pool, warm)
	defer releaseFirst()
	releaseSecond := holdLease(t, env.pool, warm)
	defer releaseSecond()
	lease, err := env.service.acquireWarmLease(env.ctx, selection)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if lease.Account().ID != hotCooled || slices.Contains(env.manager.WarmAccountIDs(), forbidden) || slices.Contains(env.manager.WarmAccountIDs(), expiring) {
		t.Fatalf("应启动 %s，实际租约 %s，驻留 Worker = %v", hotCooled, lease.Account().ID, sortedWarm(env.manager))
	}
}

// TestUltraRequestWaitsForUltraCapacity Ultra 请求在 Ultra 分区已满且没有空闲 Worker 时排队，不淘汰空闲的普通 Worker；
// 同分区的 Worker 空闲后被唤醒，在 Ultra 分区内替换完成调度。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：释放到替换完成之间没有计时等待，被唤醒时用时正好为 0
// （原先只要求不到 1s 的复查间隔 schedulingRecheck）。原先按墙钟计，释放之后、读到调度结果之前（唤醒、替换启动 Ultra B）一次 1s 的
// 调度或 GC 停顿就超限失败；唤醒失效、只靠从排队起算的 1s 复查时，复查又可能在释放后不到 1s 就到点而漏报（气泡里这时用时为 999ms）
func TestUltraRequestWaitsForUltraCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, pool, requests := partitionTestManager(t, []string{partitionNormalA}, []string{partitionUltraA, partitionUltraB}, 1, 3, 1, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, accountID := range []string{partitionNormalA, partitionUltraA} {
			if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
				t.Fatal(err)
			}
		}
		service := &trackedService{lifecycle: ctx, pool: pool, requests: requests, workers: manager}
		release := holdLease(t, pool, partitionUltraA)

		type acquired struct {
			lease *aistudio.AccountLease
			err   error
		}
		result := make(chan acquired, 1)
		ultraCtx := aistudio.ContextWithPoolScope(ctx, aistudio.PoolScopeUltra)
		go func() {
			lease, err := service.acquireWarmLease(ultraCtx, aistudio.AccountSelection{ModelID: partitionUltraModel, Method: "generateContent"})
			result <- acquired{lease: lease, err: err}
		}()
		deadline := time.Now().Add(5 * time.Second)
		for {
			manager.dispatch.mu.Lock()
			waiting := len(manager.dispatch.queues)
			manager.dispatch.mu.Unlock()
			if waiting > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("Ultra 请求没有进入等待队列")
			}
			time.Sleep(time.Millisecond)
		}
		if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionUltraA}) {
			t.Fatalf("等待期间不应淘汰普通 Worker，驻留 Worker = %v", got)
		}
		releasedAt := time.Now()
		release()
		select {
		case got := <-result:
			if got.err != nil {
				t.Fatalf("Ultra 请求调度失败: %v", got.err)
			}
			defer got.lease.Release()
			if got.lease.Account().ID != partitionUltraB {
				t.Fatalf("Ultra 请求用到了 %s", got.lease.Account().ID)
			}
			if waited := time.Since(releasedAt); waited != 0 {
				t.Fatalf("同分区 Worker 空闲后 %s 才完成调度，期望被立即唤醒（假时钟下用时为 0）", waited)
			}
		case <-ctx.Done():
			t.Fatal("Ultra 请求没有被唤醒")
		}
		if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionUltraB}) {
			t.Fatalf("Ultra 请求只应替换 Ultra Worker，驻留 Worker = %v", got)
		}
	})
}

// TestDispatchKeyIgnoresExclusions 换号重试的排除列表不进队列键：排除了已尝试账户的请求与同模型的请求同队先到先得，
// 限定账户集合的请求仍分开排队
func TestDispatchKeyIgnoresExclusions(t *testing.T) {
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", Pool: aistudio.PoolScopeNormal}
	retried := selection
	retried.ExcludedAccountIDs = []string{"b@example.com", "a@example.com"}
	if dispatchKey(retried) != dispatchKey(selection) {
		t.Fatal("带排除列表的请求应与同模型请求共用队列键")
	}
	allowed := selection
	allowed.AllowedAccountIDs = []string{"a@example.com"}
	if dispatchKey(allowed) == dispatchKey(selection) {
		t.Fatal("限定账户集合的请求应分开排队")
	}
}

// TestDispatchKeySeparatesPools 号池不同的请求分开排队：Ultra 请求等待 Ultra 分区时不会挡住普通请求的队首
func TestDispatchKeySeparatesPools(t *testing.T) {
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
	keys := map[string]aistudio.PoolScope{}
	for _, pool := range []aistudio.PoolScope{aistudio.PoolScopeAll, aistudio.PoolScopeNormal, aistudio.PoolScopeUltra} {
		selection.Pool = pool
		key := dispatchKey(selection)
		if other, exists := keys[key]; exists {
			t.Fatalf("号池 %q 与 %q 共用队列键", pool.String(), other.String())
		}
		keys[key] = pool
	}
	queue := newDispatchQueue()
	selection.Pool = aistudio.PoolScopeUltra
	ultra := queue.join(dispatchKey(selection))
	<-ultra.wake
	selection.Pool = aistudio.PoolScopeNormal
	normal := queue.join(dispatchKey(selection))
	<-normal.wake
	select {
	case <-ultra.wake:
		t.Fatal("普通请求排队不应唤醒 Ultra 队列")
	default:
	}
	queue.wakeHeads()
	for name, waiter := range map[string]*dispatchWaiter{"Ultra": ultra, "普通": normal} {
		select {
		case <-waiter.wake:
		default:
			t.Fatalf("%s 请求是自己队列的队首，应被唤醒", name)
		}
	}
	queue.leave(ultra)
	queue.leave(normal)
}

// TestStatusShowsWorkerPartitions 管理页状态分别显示普通分区与 Ultra 分区的 Worker 计数，以及 Ultra 账户计数
func TestStatusShowsWorkerPartitions(t *testing.T) {
	manager, pool, requests := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, []string{partitionUltraA}, 2, 4, 1, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, accountID := range []string{partitionNormalA, partitionUltraA} {
		if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
	}
	service := &trackedService{lifecycle: ctx, pool: pool, requests: requests, workers: manager}
	admin := &runtimeAdmin{lifecycle: ctx, pool: pool, service: service, requests: requests, workers: manager}
	status, err := admin.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Workers.Warm != 1 || status.Workers.Max != 4 || status.Workers.Target != 2 || status.Workers.Occupied != 1 {
		t.Fatalf("普通分区计数 = %+v", status.Workers)
	}
	if len(status.Workers.WarmIDs) != 2 {
		t.Fatalf("Worker 列表应包含两个分区: %v", status.Workers.WarmIDs)
	}
	ultra := status.UltraWorkers
	if ultra.Warm != 1 || ultra.Occupied != 1 || ultra.Target != 1 || ultra.WarmLimit != 1 || ultra.Max != 3 {
		t.Fatalf("Ultra 分区计数 = %+v", ultra)
	}
	if status.Accounts.Total != 3 || status.UltraAccounts.Total != 1 || status.UltraAccounts.Ready != 1 {
		t.Fatalf("账户计数 = %+v，Ultra 账户计数 = %+v", status.Accounts, status.UltraAccounts)
	}
}

// TestRotationStaysInPartition 冷却轮换按分区统计与淘汰：Ultra 分区有可接替的 Ultra 账户时只替换 Ultra Worker；
// 普通分区没有可接替的普通账户时，即使有空闲的 Ultra 账户也不淘汰普通 Worker
func TestRotationStaysInPartition(t *testing.T) {
	const ultraD = "ultra-d@example.com"
	normal := []string{partitionNormalA, partitionNormalB, partitionNormalC}
	ultra := []string{partitionUltraA, partitionUltraB, partitionUltraC}
	manager, pool, requests := partitionTestManager(t, normal, append(slices.Clone(ultra), ultraD), 3, 5, 2, 5)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	until := time.Now().Add(2 * time.Hour)
	for _, accountID := range append(slices.Clone(normal), ultra...) {
		if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
		manager.accounts[accountID].readyAt.Store(time.Now().Add(-time.Hour).UnixNano())
		if err := pool.MarkCooldownIfGeneration(accountID, testRuntimeModel, pool.ModelAccessGeneration(accountID), time.Now(), until, "每日限额"); err != nil {
			t.Fatal(err)
		}
	}
	service := &trackedService{lifecycle: ctx, pool: pool, requests: requests, workers: manager}
	service.rotateCooledWorkers(ctx)
	manager.waitPrewarm()
	if got := len(manager.warmAccountIDsIn(aistudio.PoolScopeNormal)); got != 3 {
		t.Fatalf("普通分区没有可接替的普通账户，不应淘汰普通 Worker，实际驻留 %d 个", got)
	}
	rotatedUltra := 0
	for _, accountID := range ultra {
		if !slices.Contains(manager.WarmAccountIDs(), accountID) {
			rotatedUltra++
		}
	}
	if rotatedUltra != 1 {
		t.Fatalf("Ultra 分区应替换 1 个长时间冷却的 Worker，实际 %d 个", rotatedUltra)
	}
	if countSourceLogs(requests, "", "WAA Worker 已停止 | PID=", "| 起因=冷却轮换") != 1 {
		t.Fatalf("冷却轮换换下的 Worker 应写起因=冷却轮换：%v", serviceLogMessages(requests))
	}
	if hot := manager.hotModelList(); !slices.Equal(hot, []string{testRuntimeModel}) {
		t.Fatalf("热门冷却模型 = %v", hot)
	}
}

// serviceLogMessages 返回已记录的运行日志
func serviceLogMessages(requests *requestRegistry) []string {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	messages := make([]string, 0, len(requests.logs))
	for _, entry := range requests.logs {
		messages = append(messages, entry.Message)
	}
	return messages
}

// TestPrewarmUltraOnlyDeployment 只有 Ultra 账户的部署：普通分区没有可预热的账户，不为空分区分类候选；
// Ultra 常驻数为 0 时首轮预热直接完成（Ultra Worker 按需启动），常驻数大于 0 时补齐 Ultra 分区后记录预热完成
func TestPrewarmUltraOnlyDeployment(t *testing.T) {
	for _, test := range []struct {
		name      string
		ultraWarm int
	}{
		{name: "Ultra 常驻数为 0", ultraWarm: 0},
		{name: "Ultra 常驻数为 2", ultraWarm: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager, _, requests := partitionTestManager(t, nil, []string{partitionUltraA, partitionUltraB}, 1, 3, test.ultraWarm, 3)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := <-manager.StartPrewarm(ctx); err != nil {
				t.Fatalf("只有 Ultra 账户时首轮预热失败: %v", err)
			}
			manager.waitPrewarm()
			if got := len(manager.warmAccountIDsIn(aistudio.PoolScopeUltra)); got != test.ultraWarm {
				t.Fatalf("Ultra 分区驻留 %d 个，期望 %d", got, test.ultraWarm)
			}
			if manager.prewarmNeeded() {
				t.Fatal("两个分区都已达标，不应再预热")
			}
			if reason := manager.prewarmState().Reason; reason != "" {
				t.Fatalf("预热不应记录等待原因: %q", reason)
			}
			for _, message := range serviceLogMessages(requests) {
				if strings.Contains(message, "预热暂停") {
					t.Fatalf("补齐全部分区后不应记录预热暂停: %q", message)
				}
			}
		})
	}
}

// gateLaunch 让账户的 Worker 停在启动中直到放行（其他账户照常立即启动），返回放行函数；需在管理器启动任何 Worker 之前调用
func gateLaunch(manager *accountWorkerManager, accountID string) func() {
	gate := make(chan struct{})
	launch := manager.launch
	manager.launch = func(ctx context.Context, id string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		if id == accountID {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return launch(ctx, id, options)
	}
	return func() { close(gate) }
}

// startOpening 在后台启动账户的 Worker 并等到它进入启动中，返回启动结束时关闭的通道
func startOpening(t *testing.T, ctx context.Context, manager *accountWorkerManager, accountID string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = manager.promote(ctx, accountID, testRuntimeModel)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(manager.OpeningAccountIDs(), accountID) {
		if time.Now().After(deadline) {
			t.Fatalf("%s 的 Worker 没有进入启动中", accountID)
		}
		time.Sleep(time.Millisecond)
	}
	return done
}

// TestOpeningOnlyGatesOwnPartition 只有同分区正在启动的 Worker 才影响淘汰选号与空闲回收：
// Ultra Worker 启动期间，普通分区照常替换空闲的普通 Worker、回收超出常驻数的空闲普通 Worker；
// 普通 Worker 启动期间，Ultra 请求照常在 Ultra 分区内替换空闲的 Ultra Worker，不必等普通 Worker 启动结束
func TestOpeningOnlyGatesOwnPartition(t *testing.T) {
	t.Run("替换空闲 Worker", func(t *testing.T) {
		manager, _, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, []string{partitionUltraA}, 1, 1, 1, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		release := gateLaunch(manager, partitionUltraA)
		if _, err := manager.promote(ctx, partitionNormalA, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
		opening := startOpening(t, ctx, manager, partitionUltraA)
		defer func() { release(); <-opening }()
		if _, err := manager.promote(ctx, partitionNormalB, testRuntimeModel); err != nil {
			t.Fatalf("Ultra Worker 启动期间，普通分区内替换空闲普通 Worker 失败: %v", err)
		}
		if got := manager.warmAccountIDsIn(aistudio.PoolScopeNormal); !slices.Equal(got, []string{partitionNormalB}) {
			t.Fatalf("普通分区驻留 Worker = %v，期望只有 %s", got, partitionNormalB)
		}
	})
	t.Run("空闲回收", func(t *testing.T) {
		manager, _, _ := partitionTestManager(t, []string{partitionNormalA, partitionNormalB}, []string{partitionUltraA}, 1, 3, 1, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		release := gateLaunch(manager, partitionUltraA)
		for _, accountID := range []string{partitionNormalA, partitionNormalB} {
			if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
				t.Fatal(err)
			}
		}
		opening := startOpening(t, ctx, manager, partitionUltraA)
		defer func() { release(); <-opening }()
		later := time.Now().Add(time.Hour)
		for manager.reapIdleWorker(later) {
		}
		if got := len(manager.warmAccountIDsIn(aistudio.PoolScopeNormal)); got != 1 {
			t.Fatalf("Ultra Worker 启动期间普通分区超出常驻数的空闲 Worker 没有回收，普通分区驻留 %d 个", got)
		}
		if !slices.Contains(manager.OpeningAccountIDs(), partitionUltraA) {
			t.Fatal("Ultra Worker 应仍在启动中")
		}
	})
	t.Run("Ultra 请求在普通 Worker 启动期间替换", func(t *testing.T) {
		manager, pool, requests := partitionTestManager(t,
			[]string{partitionNormalA, partitionNormalB}, []string{partitionUltraA, partitionUltraB}, 1, 3, 1, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		release := gateLaunch(manager, partitionNormalB)
		for _, accountID := range []string{partitionNormalA, partitionUltraA} {
			if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
				t.Fatal(err)
			}
		}
		opening := startOpening(t, ctx, manager, partitionNormalB)
		defer func() { release(); <-opening }()
		service := &trackedService{lifecycle: ctx, pool: pool, requests: requests, workers: manager}
		type acquired struct {
			lease *aistudio.AccountLease
			err   error
		}
		result := make(chan acquired, 1)
		go func() {
			lease, err := service.acquireWarmLease(aistudio.ContextWithPoolScope(ctx, aistudio.PoolScopeUltra),
				aistudio.AccountSelection{ModelID: partitionUltraModel, Method: "generateContent"})
			result <- acquired{lease: lease, err: err}
		}()
		select {
		case got := <-result:
			if got.err != nil {
				t.Fatalf("Ultra 请求调度失败: %v", got.err)
			}
			defer got.lease.Release()
			if got.lease.Account().ID != partitionUltraB {
				t.Fatalf("Ultra 请求用到了 %s", got.lease.Account().ID)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("普通 Worker 启动期间，Ultra 请求没有在 Ultra 分区内替换空闲的 Ultra Worker")
		}
		if !slices.Contains(manager.OpeningAccountIDs(), partitionNormalB) {
			t.Fatal("普通 Worker 应仍在启动中")
		}
	})
}

// TestPrewarmReasonForShortPartition 一个分区预热不上而另一个分区按需扩容超出常驻数时，总数达标也要记录等待原因，
// 日志写明是哪个分区
func TestPrewarmReasonForShortPartition(t *testing.T) {
	manager, _, requests := partitionTestManager(t,
		[]string{partitionNormalA, partitionNormalB, partitionNormalC}, []string{partitionUltraA, partitionUltraB}, 1, 3, 2, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, accountID := range []string{partitionNormalA, partitionNormalB, partitionNormalC} {
		if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
	}
	manager.noteWarmFailure(partitionUltraA)
	manager.noteWarmFailure(partitionUltraB)
	if err := <-manager.StartPrewarm(ctx); err != nil {
		t.Fatalf("预热失败: %v", err)
	}
	manager.waitPrewarm()
	if got := len(manager.warmAccountIDsIn(aistudio.PoolScopeUltra)); got != 0 {
		t.Fatalf("Ultra 账户都在预热失败冷却中，Ultra 分区驻留 %d 个，期望 0", got)
	}
	if reason := manager.prewarmState().Reason; reason == "" {
		t.Fatal("Ultra 分区预热不上，预热状态却没有记录原因")
	}
	for _, message := range serviceLogMessages(requests) {
		if strings.HasPrefix(message, "Ultra WAA Worker 预热等待 | Worker=0/2") {
			return
		}
	}
	t.Fatalf("没有记录 Ultra 分区的预热等待日志: %q", serviceLogMessages(requests))
}

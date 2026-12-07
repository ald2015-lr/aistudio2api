package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// restartForbiddenMessage 为单模型 403 无权限的上游原文
const restartForbiddenMessage = "AI Studio StreamGenerateContent HTTP 403 code=7 PERMISSION_DENIED: The caller does not have permission"

// markRestartForbidden 按生成路径的顺序登记一次单模型 403：登记（带登录签名）、递增档位（随登记保存）与冷却（at 较早、冷却已经到期的
// 不写冷却），返回冷却到期时间与档位
func markRestartForbidden(
	t *testing.T, service *trackedService, accountID string, modelID string, channel aistudio.Channel, at time.Time,
) (time.Time, int) {
	t.Helper()
	pool := service.pool
	service.recordPermissionDenied(accountID, modelID, channel, restartForbiddenMessage, at, nil)
	scope := aistudio.ChannelCooldownScope(channel, modelID)
	until, level := service.forbidden.recordModel(accountID, scope, at)
	service.permissionDenied.setLevel(accountID, modelID, channel, level, at, until)
	if !until.After(time.Now()) {
		return until, level
	}
	if err := pool.MarkCooldownIfGeneration(
		accountID, scope, pool.ModelAccessGeneration(accountID), at, until, forbiddenModelReasonPrefix+restartForbiddenMessage,
	); err != nil {
		t.Fatal(err)
	}
	return until, level
}

// forbiddenCooling 返回账户生效中的 403 无权限冷却条数
func forbiddenCooling(t *testing.T, pool *aistudio.AccountPool, accountID string) int {
	t.Helper()
	active := 0
	for _, cooldown := range testStatus(t, pool, accountID).Cooldowns {
		if cooldown.Active(time.Now()) && strings.HasPrefix(cooldown.Reason, forbiddenModelReasonPrefix) {
			active++
		}
	}
	return active
}

// trackerStrike 返回 forbiddenTracker 里账户在冷却作用域上的档位记录
func trackerStrike(tracker *forbiddenTracker, accountID string, scope string) (forbiddenModelStrike, bool) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	strike, exists := tracker.models[forbiddenModelKey{accountID: accountID, scope: scope}]
	return strike, exists
}

// registryLevel 返回 403 登记里账户在该模型该通道上保存的档位
func registryLevel(registry *permissionDeniedRegistry, accountID string, modelID string, channel aistudio.Channel) (permissionDeniedLevel, bool) {
	for _, entry := range registry.levelEntries() {
		if entry.accountID == accountID && entry.modelID == modelID && entry.channel == channel {
			return entry.level, true
		}
	}
	return permissionDeniedLevel{}, false
}

// startRebuildGen 与 startAuthRestartGen 相同，只是不忘掉进程级的登记表：模拟进程内重建生成服务（新一代先装配、旧一代后关闭，两代共用
// 同一份登记表；旧一代还没关闭，没有停服记录）
func startRebuildGen(t *testing.T, root string) *authRestartGen {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	lifecycle, stop := context.WithCancel(ctx)
	service, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	gen := &authRestartGen{stop: stop, service: service, admin: admin, close: closeRuntime}
	t.Cleanup(func() {
		gen.shutdown(t)
		admin.pool.WaitBackground()
		cancel()
	})
	return gen
}

// TestForbiddenLevelsSurviveRestart 单模型 403 的递增档位随登记写盘：生成路径每次写冷却档位时按通道一并记进 .permission-denied.json，
// 换一个进程（登记表从文件读出、新的 forbiddenTracker）种回之后，冷却到期再 403 接着升到第 3 档（原先从第 1 档 30 分钟重新计）；
// 这个通道成功一次即删掉保存的档位
func TestForbiddenLevelsSurviveRestart(t *testing.T) {
	directory := t.TempDir()
	upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}}
	first, _ := primaryBusyService(t, upstream, forbiddenBad, forbiddenGood)
	first.permissionDenied = newPermissionDeniedRegistry(directory, first.requests)
	t.Cleanup(first.permissionDenied.flush)
	var rpc *aistudio.RPCError
	for index := range 2 {
		if index > 0 {
			expireModelCooldown(t, first, forbiddenBad, testRuntimeModel)
		}
		if _, err, _ := runAccountRequest(t, first, fmt.Sprintf("req-level-%d", index), forbiddenBad); !errors.As(err, &rpc) || rpc.StatusCode != http.StatusForbidden {
			t.Fatalf("固定账号的 403 应原样返回，err=%v", err)
		}
	}
	level, saved := registryLevel(first.permissionDenied, forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground)
	strike, _ := trackerStrike(first.forbidden, forbiddenBad, testRuntimeModel)
	if !saved || level.Level != 2 || !level.Until.Equal(strike.until) || !level.At.Equal(strike.last) {
		t.Fatalf("第二次 403 后登记里应保存第 2 档（与内存一致）：%+v saved=%t，内存 %+v", level, saved, strike)
	}
	first.permissionDenied.flush()
	data, err := os.ReadFile(filepath.Join(directory, permissionDeniedFileName))
	if err != nil || !strings.Contains(string(data), `"levels"`) {
		t.Fatalf("档位应写进登记文件：err=%v", err)
	}

	// 换一个进程：登记表从文件读出，forbiddenTracker 是新的
	second, _ := primaryBusyService(t, upstream, forbiddenBad, forbiddenGood)
	second.permissionDenied = newPermissionDeniedRegistry(directory, second.requests)
	t.Cleanup(second.permissionDenied.flush)
	if counts := second.seedForbiddenLevels(time.Now()); counts != (forbiddenSeedCounts{scopes: 1, second: 1}) {
		t.Fatalf("应种回 1 个第 2 档的作用域，实际 %+v", counts)
	}
	if !hasLogContaining(second.requests, "启动时恢复 403 冷却档位 | 作用域=1 | 第 2 档=1 | 第 3 档及以上=0") {
		t.Fatalf("应写种回的汇总，日志 = %v", serviceLogMessages(second.requests))
	}
	// 冷却到期后再 403：接着升到第 3 档（到太平洋时间次日零点，至少 6 小时）
	expireModelCooldown(t, second, forbiddenBad, testRuntimeModel)
	if _, err, _ := runAccountRequest(t, second, "req-level-restart", forbiddenBad); !errors.As(err, &rpc) {
		t.Fatalf("重启后再 403 应原样返回，err=%v", err)
	}
	if !hasLogContaining(second.requests, "账号冷却 | 类型=无权限 | 范围="+testRuntimeModel, "| 档位=3") {
		t.Fatalf("重启后冷却到期再 403 应升到第 3 档，日志 = %v", serviceLogMessages(second.requests))
	}
	if level, _ := registryLevel(second.permissionDenied, forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground); level.Level != 3 {
		t.Fatalf("登记里应保存第 3 档，实际 %+v", level)
	}
	// 这个通道成功一次：内存与登记里的档位一并清零
	expireModelCooldown(t, second, forbiddenBad, testRuntimeModel)
	upstream.setDenied(forbiddenBad, false)
	if text, err, _ := runAccountRequest(t, second, "req-level-ok", forbiddenBad); err != nil || text != "hello" {
		t.Fatalf("恢复权限后应成功：text=%q err=%v", text, err)
	}
	if _, saved := registryLevel(second.permissionDenied, forbiddenBad, testRuntimeModel, aistudio.ChannelPlayground); saved {
		t.Fatal("成功后保存的档位应删掉")
	}
	if _, exists := trackerStrike(second.forbidden, forbiddenBad, testRuntimeModel); exists {
		t.Fatal("成功后内存里的档位应清零")
	}
}

// TestForbiddenLevelSuccessOnVerifyEntry 需要验证账号的登记条目不按通道清除，但这个通道成功时保存的档位照样删掉（与内存里每次成功都清零一致）；
// 没有登记的模型不记档位；登记表的快照与列表深拷贝档位
func TestForbiddenLevelSuccessOnVerifyEntry(t *testing.T) {
	registry := newPermissionDeniedRegistry("", nil)
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	verify := "AI Studio HTTP 403 PERMISSION_DENIED: Your account must be verified to use this model. Visit https://aistudio.google.com/verify-account"
	registry.record("v@example.com", "alpha", aistudio.ChannelPlayground, verify, "", at)
	registry.record("v@example.com", "beta", aistudio.ChannelPlayground, verify, "", at)
	registry.setLevel("v@example.com", "alpha", aistudio.ChannelPlayground, 2, at, at.Add(6*time.Hour))
	registry.setLevel("v@example.com", "gamma", aistudio.ChannelPlayground, 2, at, at.Add(6*time.Hour))
	if _, saved := registryLevel(registry, "v@example.com", "gamma", aistudio.ChannelPlayground); saved {
		t.Fatal("没有登记的模型不应记档位")
	}
	registry.mu.RLock()
	snapshot := registry.snapshotLocked()
	registry.mu.RUnlock()
	listed := registry.list()
	// 租约早于最近一次需要验证账号的 403：不算通过验证，条目保留，档位删掉
	if registry.succeededAt("v@example.com", "alpha", aistudio.ChannelPlayground, at.Add(-time.Minute)) {
		t.Fatal("租约早于 403 的成功不算通过验证")
	}
	if _, saved := registryLevel(registry, "v@example.com", "alpha", aistudio.ChannelPlayground); saved {
		t.Fatal("这个通道成功后保存的档位应删掉")
	}
	if models := registry.verifyModels("v@example.com"); len(models) != 2 {
		t.Fatalf("需要验证账号的条目应保留：%v", models)
	}
	if snapshot["v@example.com"].Models["alpha"].Levels["playground"].Level != 2 {
		t.Fatal("快照应深拷贝档位，不随之后的变化改变")
	}
	for _, model := range listed[0].models {
		if model.modelID == "alpha" && model.model.Levels["playground"].Level != 2 {
			t.Fatal("列表应深拷贝档位，不随之后的变化改变")
		}
	}
	// 普通 403 的两个通道：一个通道成功只删这个通道的条目与档位，另一个通道的保留
	registry.record("n@example.com", "alpha", aistudio.ChannelPlayground, restartForbiddenMessage, "", at)
	registry.record("n@example.com", "alpha", aistudio.ChannelBuild, restartForbiddenMessage, "", at)
	registry.setLevel("n@example.com", "alpha", aistudio.ChannelPlayground, 2, at, at.Add(6*time.Hour))
	registry.setLevel("n@example.com", "alpha", aistudio.ChannelBuild, 3, at, at.Add(12*time.Hour))
	registry.succeededAt("n@example.com", "alpha", aistudio.ChannelPlayground, at.Add(time.Minute))
	if _, saved := registryLevel(registry, "n@example.com", "alpha", aistudio.ChannelPlayground); saved {
		t.Fatal("成功的通道的档位应删掉")
	}
	if level, saved := registryLevel(registry, "n@example.com", "alpha", aistudio.ChannelBuild); !saved || level.Level != 3 {
		t.Fatalf("另一个通道的档位应保留：%+v saved=%t", level, saved)
	}
}

// TestForbiddenLevelsRestoredAtStartup 装配运行时时按 403 登记里保存的档位种回（换了进程也一样）：最近一次 403 在 24 小时内或冷却未到期的种回，
// 更早的与没有保存档位的（旧版本的登记）不种回、照旧从第 1 档起；写一行汇总（持久）。种回后冷却到期再 403 接着升档；
// 进程内重建（共用登记表）同样种回
func TestForbiddenLevelsRestoredAtStartup(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const (
		secondID = "f1-second@example.com"
		thirdID  = "f2-third@example.com"
		staleID  = "f3-stale@example.com"
		legacyID = "f4-legacy@example.com"
	)
	for _, accountID := range []string{secondID, thirdID, staleID, legacyID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	service := first.service
	now := time.Now()
	// 第 2 档：第一次 403 在 2 小时前（冷却已到期），这一次升到第 2 档
	markRestartForbidden(t, service, secondID, "alpha", aistudio.ChannelPlayground, now.Add(-2*time.Hour))
	secondUntil, level := markRestartForbidden(t, service, secondID, "alpha", aistudio.ChannelPlayground, now)
	if level != 2 {
		t.Fatalf("第二次 403 应为第 2 档，实际 %d", level)
	}
	// Build 通道第 3 档
	markRestartForbidden(t, service, thirdID, "alpha", aistudio.ChannelBuild, now.Add(-14*time.Hour))
	markRestartForbidden(t, service, thirdID, "alpha", aistudio.ChannelBuild, now.Add(-13*time.Hour))
	if _, level := markRestartForbidden(t, service, thirdID, "alpha", aistudio.ChannelBuild, now); level != 3 {
		t.Fatalf("第三次 403 应为第 3 档，实际 %d", level)
	}
	// 超过 24 小时、冷却也已到期的档位：不种回
	service.recordPermissionDenied(staleID, "alpha", aistudio.ChannelPlayground, restartForbiddenMessage, now.Add(-25*time.Hour), nil)
	service.permissionDenied.setLevel(staleID, "alpha", aistudio.ChannelPlayground, 2, now.Add(-25*time.Hour), now.Add(-19*time.Hour))
	// 旧版本的登记：没有档位
	service.recordPermissionDenied(legacyID, "alpha", aistudio.ChannelPlayground, restartForbiddenMessage, now, nil)
	first.shutdown(t)
	var stored permissionDeniedFile
	data, err := os.ReadFile(filepath.Join(root, permissionDeniedFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Accounts[secondID].Models["alpha"].Levels["playground"].Level != 2 ||
		stored.Accounts[thirdID].Models["alpha"].Levels["build"].Level != 3 || stored.Accounts[legacyID].Models["alpha"].Levels != nil {
		t.Fatalf("登记文件里的档位不对：%s", data)
	}

	second := startAuthRestartGen(t, root)
	tracker := second.service.forbidden
	if strike, exists := trackerStrike(tracker, secondID, "alpha"); !exists || strike.level != 2 || !strike.until.Equal(secondUntil) {
		t.Fatalf("%s 应种回第 2 档：%+v exists=%t", secondID, strike, exists)
	}
	if strike, exists := trackerStrike(tracker, thirdID, aistudio.ChannelCooldownScope(aistudio.ChannelBuild, "alpha")); !exists || strike.level != 3 {
		t.Fatalf("%s 的 Build 通道应种回第 3 档：%+v exists=%t", thirdID, strike, exists)
	}
	for _, accountID := range []string{staleID, legacyID} {
		if _, exists := trackerStrike(tracker, accountID, "alpha"); exists {
			t.Fatalf("%s 不应种回", accountID)
		}
	}
	if !hasLogContaining(second.service.requests, "启动时恢复 403 冷却档位 | 作用域=2 | 第 2 档=1 | 第 3 档及以上=1") {
		t.Fatalf("应写种回的汇总，日志 = %v", second.logs())
	}
	// 冷却到期再 403：接着升档；没种回的从第 1 档起
	if _, level := tracker.recordModel(secondID, "alpha", secondUntil.Add(time.Minute)); level != 3 {
		t.Fatalf("种回第 2 档后冷却到期再 403 应为第 3 档，实际 %d", level)
	}
	if _, level := tracker.recordModel(staleID, "alpha", time.Now()); level != 1 {
		t.Fatalf("没种回的档位应从第 1 档起，实际 %d", level)
	}
	// 进程内重建：新一代与这一代共用登记表（不从文件读），同样种回
	rebuilt := startRebuildGen(t, root)
	if strike, exists := trackerStrike(rebuilt.service.forbidden, thirdID, aistudio.ChannelCooldownScope(aistudio.ChannelBuild, "alpha")); !exists || strike.level != 3 {
		t.Fatalf("进程内重建后应种回第 3 档：%+v exists=%t", strike, exists)
	}
}

// TestStopServiceWritesRegistries 停止服务（finishStop）时立即写出需要登录记录、403 无权限与组织停用的登记，不等 2–3 秒的合并写盘：
// 停止之后进程被强杀也不丢，进程内重建时新一代读到的是最新的
func TestStopServiceWritesRegistries(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const loginID, deniedID, orgID = "s1-login@example.com", "s2-denied@example.com", "s3-org@example.com"
	for _, accountID := range []string{loginID, deniedID, orgID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	gen := startAuthRestartGen(t, root)
	pool, workers, service := gen.admin.pool, gen.admin.workers, gen.service
	if marked, err := workers.markStartupAuthRequired(loginID, pool.AuthGeneration(loginID), time.Now(), startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("marked=%t err=%v", marked, err)
	}
	markRestartForbidden(t, service, deniedID, "alpha", aistudio.ChannelPlayground, time.Now())
	service.enterOrgDisabled(orgID, orgID, aistudio.OrgDisabledFromStartup, serviceNotAllowedStartupError())
	modelRefreshDone := make(chan struct{})
	close(modelRefreshDone)
	service.finishStop(make(chan struct{}), modelRefreshDone)
	for name, accountID := range map[string]string{authRequiredFileName: loginID, permissionDeniedFileName: deniedID, orgDisabledFileName: orgID} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || !strings.Contains(string(data), accountID) {
			t.Fatalf("停止服务后 %s 应已写出 %s：err=%v", name, accountID, err)
		}
	}
}

// TestCloseRuntimeWritesBeforeWorkersClose 关闭运行时先写出需要登录记录、403 无权限（含档位）与组织停用的登记与模型目录缓存，再关闭 Worker
// （关停里最长、最可能被强杀的一段）：关闭 Worker 之前磁盘上已有关停前一刻的变化（登记平时 2–3 秒、目录缓存 30 秒后才合并写盘）；
// 认证文件写入在关闭 Worker 之后、写停服记录之前冻结
func TestCloseRuntimeWritesBeforeWorkersClose(t *testing.T) {
	isolateDisableNotes(t)
	cacheDir := useTempCatalogCacheDir(t)
	root := t.TempDir()
	const loginID, deniedID, orgID = "c1-login@example.com", "c2-denied@example.com", "c3-org@example.com"
	for _, accountID := range []string{loginID, deniedID, orgID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	gen := startAuthRestartGen(t, root)
	pool, workers, service := gen.admin.pool, gen.admin.workers, gen.service
	// 关停前一刻的变化
	if marked, err := workers.markStartupAuthRequired(loginID, pool.AuthGeneration(loginID), time.Now(), startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("marked=%t err=%v", marked, err)
	}
	markRestartForbidden(t, service, deniedID, "alpha", aistudio.ChannelPlayground, time.Now())
	service.enterOrgDisabled(orgID, orgID, aistudio.OrgDisabledFromStartup, serviceNotAllowedStartupError())
	checked := false
	hook := func() {
		checked = true
		if pool.StorageWritesFrozen() {
			t.Error("关闭 Worker 之前认证文件写入还不应冻结")
		}
		for name, accountID := range map[string]string{authRequiredFileName: loginID, permissionDeniedFileName: deniedID, orgDisabledFileName: orgID} {
			data, err := os.ReadFile(filepath.Join(root, name))
			if err != nil || !strings.Contains(string(data), accountID) {
				t.Errorf("关闭 Worker 之前 %s 应已写出 %s：err=%v", name, accountID, err)
			}
		}
		if data, err := os.ReadFile(filepath.Join(root, permissionDeniedFileName)); err != nil || !strings.Contains(string(data), `"levels"`) {
			t.Errorf("关闭 Worker 之前 403 登记应带档位：err=%v", err)
		}
		var index catalogIndex
		if data, err := os.ReadFile(filepath.Join(cacheDir, "index.json")); err != nil || json.Unmarshal(data, &index) != nil {
			t.Errorf("关闭 Worker 之前模型目录缓存应已写出：err=%v", err)
		} else if index.Accounts[loginID].AuthRequiredAt == 0 {
			t.Errorf("关闭 Worker 之前模型目录缓存应带最近的需要登录标记：%+v", index.Accounts[loginID])
		}
		if _, err := os.Stat(authFileStampsPath()); err == nil {
			t.Error("停服记录应在关闭 Worker、冻结认证文件写入之后才写")
		}
	}
	closeRuntimeHooks.beforeWorkersClose.Store(&hook)
	t.Cleanup(func() { closeRuntimeHooks.beforeWorkersClose.Store(nil) })
	gen.shutdown(t)
	closeRuntimeHooks.beforeWorkersClose.Store(nil)
	if !checked {
		t.Fatal("关闭运行时应在关闭 Worker 之前调用钩子")
	}
	if !pool.StorageWritesFrozen() {
		t.Fatal("关闭之后认证文件写入应已冻结")
	}
	if _, err := os.Stat(authFileStampsPath()); err != nil {
		t.Fatalf("正常关闭应写出停服记录：%v", err)
	}
}

// TestLateWriteBackAfterStopRecordIgnored 停服记录（auth-files.json）写出之后仍有在途请求写回认证文件（旧账户池对象还在内存里）：
// 写回一律丢弃，认证文件不变，下次启动 403 无权限（登记与冷却）与组织停用都保留，不当成服务停止期间的重新上传、不排队验证
// （原先这样的写回改掉了认证文件，下次启动清掉 403 与组织停用并加入验证，见 map-states 的 latewrite 复现）
func TestLateWriteBackAfterStopRecordIgnored(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const deniedID, orgID = "w1-denied@example.com", "w2-org@example.com"
	for _, accountID := range []string{deniedID, orgID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	if err := first.admin.onboard.updatePolicy(api.OnboardingPolicy{AutoVerify: false, AutoEnable: false, BatchSize: 10, Concurrency: 3}); err != nil {
		t.Fatal(err)
	}
	markRestartForbidden(t, first.service, deniedID, "alpha", aistudio.ChannelPlayground, time.Now())
	first.service.enterOrgDisabled(orgID, orgID, aistudio.OrgDisabledFromStartup, serviceNotAllowedStartupError())
	first.shutdown(t)
	if _, err := os.Stat(authFileStampsPath()); err != nil {
		t.Fatalf("正常关闭应写出停服记录：%v", err)
	}
	pool := first.admin.pool
	for _, accountID := range []string{deniedID, orgID} {
		path := aistudio.StorageStatePath(filepath.Join(root, accountID))
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		lease, err := pool.AcquireAccount(context.Background(), accountID)
		if err != nil {
			t.Fatal(err)
		}
		mergeErr := lease.MergeSetCookieHeaders([]string{"NID=late; Domain=.google.com; Path=/; Secure; HttpOnly"},
			"https://alkalimakersuite-pa.clients6.google.com/$rpc/CountTokens", time.Now())
		if err := errors.Join(mergeErr, lease.Release()); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
			t.Fatalf("%s 停服记录写出之后的写回不应落盘：修改时间 %s → %s", accountID, before.ModTime(), after.ModTime())
		}
	}

	second := startAuthRestartGen(t, root)
	newPool := second.admin.pool
	if _, listed := second.service.permissionDenied.identities()[deniedID]; !listed || forbiddenCooling(t, newPool, deniedID) == 0 {
		t.Fatalf("403 登记与冷却应保留，日志 = %v", second.logs())
	}
	if !newPool.OrgDisabled(orgID) || second.service.orgDisabled.count() != 1 {
		t.Fatalf("组织停用应保留，日志 = %v", second.logs())
	}
	if hasLogContaining(second.service.requests, "服务停止期间认证文件已重新上传") || hasLogContaining(second.service.requests, "清除 403 无权限记录与冷却") ||
		hasLogContaining(second.service.requests, "已清除组织停用标记") {
		t.Fatalf("不应按服务停止期间重新上传处理，日志 = %v", second.logs())
	}
	if !hasLogContaining(second.service.requests, "启动时恢复需要登录记录 |", "| 403 无权限保留=1 | 组织停用保留=1") {
		t.Fatalf("启动汇总应计入保留的 403 与组织停用，日志 = %v", second.logs())
	}
}

// noStopRecordAccounts 为“没有停服记录时只看登录签名”的账户：same 为本服务自己写回过非轮换 Cookie（内容变了、登录签名没变），
// relogin 为换了登录（登录签名变了）
type noStopRecordAccounts struct {
	deniedSame, deniedRelogin, orgSame, orgRelogin, authSame, authRelogin string
}

func (accounts noStopRecordAccounts) all() []string {
	return []string{accounts.deniedSame, accounts.deniedRelogin, accounts.orgSame, accounts.orgRelogin, accounts.authSame, accounts.authRelogin}
}

// markNoStopRecord 在 gen 里让各账户进入各自的状态（403 无权限、组织停用、需要重新登录），same 账户再由本服务写回一次非轮换 Cookie
func markNoStopRecord(t *testing.T, gen *authRestartGen, accounts noStopRecordAccounts) {
	t.Helper()
	pool, workers, service := gen.admin.pool, gen.admin.workers, gen.service
	if err := gen.admin.onboard.updatePolicy(api.OnboardingPolicy{AutoVerify: false, AutoEnable: false, BatchSize: 10, Concurrency: 3}); err != nil {
		t.Fatal(err)
	}
	for _, accountID := range []string{accounts.deniedSame, accounts.deniedRelogin} {
		markRestartForbidden(t, service, accountID, "alpha", aistudio.ChannelPlayground, time.Now())
	}
	for _, accountID := range []string{accounts.orgSame, accounts.orgRelogin} {
		service.enterOrgDisabled(accountID, accountID, aistudio.OrgDisabledFromStartup, serviceNotAllowedStartupError())
	}
	for _, accountID := range []string{accounts.authSame, accounts.authRelogin} {
		if marked, err := workers.markStartupAuthRequired(accountID, pool.AuthGeneration(accountID), time.Now(), startupPageError(authTestLoginPage, "")); err != nil || !marked {
			t.Fatalf("%s marked=%t err=%v", accountID, marked, err)
		}
	}
	for _, accountID := range []string{accounts.deniedSame, accounts.orgSame, accounts.authSame} {
		lease, err := pool.AcquireAccount(context.Background(), accountID)
		if err != nil {
			t.Fatal(err)
		}
		mergeErr := lease.MergeSetCookieHeaders([]string{"NID=self-" + accountID + "; Domain=.google.com; Path=/; Secure; HttpOnly"},
			"https://alkalimakersuite-pa.clients6.google.com/$rpc/GetAiStudioBenefitTier", time.Now())
		if err := errors.Join(mergeErr, lease.Release()); err != nil {
			t.Fatal(err)
		}
	}
}

// reloginOnDisk 把 relogin 账户的认证文件换成另一个登录（登录签名变了）
func reloginOnDisk(t *testing.T, root string, accounts noStopRecordAccounts) {
	t.Helper()
	for _, accountID := range []string{accounts.deniedRelogin, accounts.orgRelogin, accounts.authRelogin} {
		if err := aistudio.WriteStorageState(aistudio.StorageStatePath(filepath.Join(root, accountID)), authTestState(t, "NEW-LOGIN", false)); err != nil {
			t.Fatal(err)
		}
	}
}

// assertNoStopRecordOutcome 检查新一代：same 账户的 403（登记与冷却）、组织停用与需要重新登录都保留，不按重新上传处理；
// relogin 账户的 403 与组织停用按登录签名清除，需要登录记录只删除
func assertNoStopRecordOutcome(t *testing.T, gen *authRestartGen, accounts noStopRecordAccounts) {
	t.Helper()
	pool, service := gen.admin.pool, gen.service
	identities := service.permissionDenied.identities()
	if _, listed := identities[accounts.deniedSame]; !listed || forbiddenCooling(t, pool, accounts.deniedSame) == 0 {
		t.Fatalf("登录签名没变（只是内容变了）的 403 登记与冷却应保留，日志 = %v", gen.logs())
	}
	if _, listed := identities[accounts.deniedRelogin]; listed || forbiddenCooling(t, pool, accounts.deniedRelogin) != 0 {
		t.Fatalf("换了登录的 403 登记与冷却应清除，日志 = %v", gen.logs())
	}
	if !pool.OrgDisabled(accounts.orgSame) {
		t.Fatal("登录签名没变的组织停用应保留")
	}
	if pool.OrgDisabled(accounts.orgRelogin) {
		t.Fatal("换了登录的组织停用应清除")
	}
	if status := testStatus(t, pool, accounts.authSame); status.State != aistudio.AccountAuthRequired || !strings.Contains(status.Message, "重启前已判定") {
		t.Fatalf("登录签名没变的需要重新登录应保留：%+v", status)
	}
	if _, recorded := service.authRequired.entryOf(accounts.authRelogin); recorded || testStatus(t, pool, accounts.authRelogin).State != aistudio.AccountReady {
		t.Fatal("换了登录的需要登录记录应删除、账户就绪")
	}
	for _, accountID := range []string{accounts.deniedSame, accounts.orgSame, accounts.authSame} {
		if hasLogContaining(service.requests, "服务停止期间认证文件已重新上传", "账户="+accountID) {
			t.Fatalf("%s 没有停服记录时内容变了不应当成重新上传，日志 = %v", accountID, gen.logs())
		}
	}
	if !hasLogContaining(service.requests, "启动时恢复需要登录记录 | 需要重新登录=1（", "| 换了登录已清除=1 |", "| 403 无权限保留=1 | 组织停用保留=1") {
		t.Fatalf("启动汇总，日志 = %v", gen.logs())
	}
}

// TestNoStopRecordOnlyLoginIdentityClears 没有停服记录（进程内重建生成服务、强杀）时只看登录签名：本服务自己写回过非轮换 Cookie
// （内容摘要变了、登录签名没变）的账户的 403 无权限、组织停用与需要重新登录都保留，不当成重新上传；只有换了登录的才解除
// （403 与组织停用按各自登记的签名对账，需要登录记录只删除这一条）
func TestNoStopRecordOnlyLoginIdentityClears(t *testing.T) {
	accounts := noStopRecordAccounts{
		deniedSame: "n1-denied-same@example.com", deniedRelogin: "n2-denied-relogin@example.com",
		orgSame: "n3-org-same@example.com", orgRelogin: "n4-org-relogin@example.com",
		authSame: "n5-auth-same@example.com", authRelogin: "n6-auth-relogin@example.com",
	}
	t.Run("进程内重建", func(t *testing.T) {
		isolateDisableNotes(t)
		useTempCatalogCacheDir(t)
		root := t.TempDir()
		for _, accountID := range accounts.all() {
			writeEnableTestAccount(t, root, accountID, true)
		}
		old := startAuthRestartGen(t, root)
		markNoStopRecord(t, old, accounts)
		// 旧一代的账户目录扫描随生命周期结束（与 runtimeManager 重建时一样），不在运行中处理随后换上的认证文件
		old.stop()
		reloginOnDisk(t, root, accounts)
		// 新一代先装配（两代共用登记表，旧一代还没关闭、没有停服记录），旧一代后关闭
		rebuilt := startRebuildGen(t, root)
		old.shutdown(t)
		if _, err := os.Stat(authFileStampsPath()); err == nil {
			t.Fatal("旧一代关闭时不应写出停服记录（不是最新装配的实例）")
		}
		assertNoStopRecordOutcome(t, rebuilt, accounts)
	})
	t.Run("强杀", func(t *testing.T) {
		isolateDisableNotes(t)
		useTempCatalogCacheDir(t)
		root := t.TempDir()
		for _, accountID := range accounts.all() {
			writeEnableTestAccount(t, root, accountID, true)
		}
		first := startAuthRestartGen(t, root)
		markNoStopRecord(t, first, accounts)
		// 登记平时 2–3 秒内合并写盘：这里直接写出，相当于标记几秒之后被强杀
		first.service.authRequired.flush()
		first.service.permissionDenied.flush()
		first.service.orgDisabled.flush()
		killed := t.TempDir()
		copyAuthTree(t, root, killed)
		reloginOnDisk(t, killed, accounts)
		second := startAuthRestartGen(t, killed)
		assertNoStopRecordOutcome(t, second, accounts)
	})
}

// docLogTemplate 返回 docs/logging.md 表格里以 prefix 开头的日志模板（表格首列反引号里的文字，`\|` 还原为 `|`）
func docLogTemplate(t *testing.T, doc string, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(doc, "\n") {
		if !strings.HasPrefix(line, "| `"+prefix) {
			continue
		}
		rest := strings.TrimPrefix(line, "| `")
		end := strings.Index(rest, "`")
		if end < 0 {
			break
		}
		return strings.ReplaceAll(rest[:end], `\|`, "|")
	}
	t.Fatalf("docs/logging.md 里没有以 %q 开头的日志", prefix)
	return ""
}

// docLogPattern 把文档里的日志模板转成正则：<…> 为取值（不跨“|”，日志多出或少了字段时对不上），其余逐字相同
func docLogPattern(template string) *regexp.Regexp {
	quoted := regexp.QuoteMeta(template)
	return regexp.MustCompile("^" + regexp.MustCompile(`<[^<>]+>`).ReplaceAllString(quoted, "[^|]+?") + "$")
}

// TestRestartLogLinesDocumented 启动汇总（需要登录记录、403 冷却档位）与后台复核每轮汇总的日志与 docs/logging.md 里写的文案逐字一致
func TestRestartLogLinesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const loginID, deniedID = "d1-login@example.com", "d2-denied@example.com"
	for _, accountID := range []string{loginID, deniedID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	if marked, err := first.admin.workers.markStartupAuthRequired(loginID, first.admin.pool.AuthGeneration(loginID), time.Now(),
		startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("marked=%t err=%v", marked, err)
	}
	markRestartForbidden(t, first.service, deniedID, "alpha", aistudio.ChannelPlayground, time.Now().Add(-2*time.Hour))
	markRestartForbidden(t, first.service, deniedID, "alpha", aistudio.ChannelPlayground, time.Now())
	first.shutdown(t)
	second := startAuthRestartGen(t, root)
	// 后台复核每轮的汇总
	review := &authReview{service: second.service}
	review.mu.Lock()
	review.roundOpen = true
	review.round = authReviewCounts{recovered: 1, loginPage: 2, challenge: 3, unauthorized: 4, orgDisabled: 5, failed: 6, skipped: 7, noCatalog: 8}
	review.nextRound = time.Now().Add(10 * time.Minute)
	round := review.takeRoundLocked(time.Now())
	review.mu.Unlock()
	review.logRound(round)
	for _, prefix := range []string{"启动时恢复 403 冷却档位", "启动时恢复需要登录记录", "后台登录复核 \\| 恢复="} {
		template := docLogTemplate(t, doc, prefix)
		pattern := docLogPattern(template)
		head := strings.SplitN(template, " | ", 2)[0]
		matched := false
		for _, message := range second.logs() {
			if strings.HasPrefix(message, head+" |") && pattern.MatchString(message) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("日志与文档不一致：文档 %q，日志 = %v", template, second.logs())
		}
	}
}

// TestAuthHoldOrphanAcrossGenerations 进程内重建：新一代先装配（按共用登记表的记录给自己的账户池挂上保持），旧一代在取消生命周期之前清除记录
// （验证通过）或把记录改成停放的疑似（后台复核停在确认身份页），只放开旧一代自己的账户池。新一代留下的保持没有对应记录，原先后台复核与
// 一键解除都按登记表选、覆盖不到它，账户一直是需要登录（第 2 轮复查）。现在：
//   - 新一代的后台复核循环每分钟放开一次没有对应记录的保持（定期检查），需要登录的启用账户改回就绪，记录改成停放的随之进入停放集合；
//     仍有需要重新登录记录的保持不动；
//   - 新一代收到显式的恢复事件（重新上传等）时，没有记录的账户同样放开（不等定期检查）
func TestAuthHoldOrphanAcrossGenerations(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const (
		sweptID  = "o1-swept@example.com"
		eventID  = "o2-event@example.com"
		parkedID = "o3-parked@example.com"
		keptID   = "o4-kept@example.com"
	)
	for _, accountID := range []string{sweptID, eventID, parkedID, keptID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	old := startAuthRestartGen(t, root)
	for _, accountID := range []string{sweptID, eventID, parkedID, keptID} {
		markStartupLogin(t, old, accountID)
	}
	next := startRebuildGen(t, root)
	pool := next.admin.pool
	for _, accountID := range []string{sweptID, eventID, parkedID, keptID} {
		if status := testStatus(t, pool, accountID); status.State != aistudio.AccountAuthRequired || pool.AuthHold(accountID) == "" {
			t.Fatalf("%s 新一代装配后应挂着保持：%+v", accountID, status)
		}
	}
	// 旧一代：两个账户验证通过（MarkReady 后清除记录），一个后台复核停在确认身份页（改为停放的疑似）
	for _, accountID := range []string{sweptID, eventID} {
		if err := old.admin.pool.MarkReady(accountID); err != nil {
			t.Fatal(err)
		}
		old.service.noteLoginRestored(accountID, "管理验证通过")
	}
	if _, ok := old.service.noteReviewOutcome(parkedID, authReviewChallenge, authRecordInput{page: "accounts.google.com/signin/v2/challenge"}, time.Now()); !ok {
		t.Fatal("旧一代应改写记录")
	}
	for _, accountID := range []string{sweptID, eventID, parkedID} {
		if entry, recorded := next.service.authRequired.entryOf(accountID); recorded && entry.Kind == authKindLogin {
			t.Fatalf("%s 共用登记表里应已没有需要重新登录记录：%+v", accountID, entry)
		}
		if pool.AuthHold(accountID) == "" {
			t.Fatalf("%s 新一代的保持原先留下（复现前提）", accountID)
		}
	}
	// 显式的恢复事件：没有记录的账户同样放开
	next.service.noteLoginRestored(eventID, "认证文件更新")
	if status := testStatus(t, pool, eventID); status.State != aistudio.AccountReady || pool.AuthHold(eventID) != "" {
		t.Fatalf("恢复事件应放开没有记录的保持：%+v", status)
	}
	if !hasLogContaining(next.service.requests, "已放开没有记录的需要重新登录保持（另一代生成服务已清除或改了记录） | 恢复就绪=是 | 来源=认证文件更新") {
		t.Fatalf("应写放开的日志，日志 = %v", next.logs())
	}
	// 定期检查：在后台复核循环里，不等启动延迟与首轮预热
	review := newAuthReview(next.service)
	review.startDelay = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	review.startedAt = time.Now()
	review.dispatch(ctx)
	for _, accountID := range []string{sweptID, parkedID} {
		if status := testStatus(t, pool, accountID); status.State != aistudio.AccountReady || pool.AuthHold(accountID) != "" {
			t.Fatalf("%s 定期检查应放开没有记录的保持：%+v", accountID, status)
		}
		if !hasLogContaining(next.service.requests, "已放开没有记录的需要重新登录保持（另一代生成服务已清除或改了记录） | 恢复就绪=是 | 来源=定期检查") {
			t.Fatalf("应写放开的日志，日志 = %v", next.logs())
		}
	}
	if _, parked := next.admin.workers.parkedOf(parkedID); !parked {
		t.Fatal("另一代改成停放的记录应进入新一代的停放集合")
	}
	if status := testStatus(t, pool, keptID); status.State != aistudio.AccountAuthRequired || pool.AuthHold(keptID) == "" {
		t.Fatalf("仍有需要重新登录记录的保持不应放开：%+v", status)
	}
}

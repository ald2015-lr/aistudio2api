package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器归属内核的节点侧测试（同一进程里不能起两个实例：停用原因、模型目录缓存目录等是包级单例，N12）：每台“机器”是直接装配的管理端
// （真实的账户目录、账户池、Worker 管理器、各登记表与 IP 池），迁出与迁入在同一个测试里先后进行，切换机器时用 isolateDisableNotes 换一份
// 停用原因——即“导出 → 包 → 清空 → 导入”的往返。只用 example.com 与 127.0.0.1，不联网（模型目录用假目录、Worker 用 stub）

const (
	clusterTestPortStart = 20001
	clusterTestPortEnd   = 20004
	clusterTestChannel   = aistudio.ChannelPlayground
)

// clusterTestProxyPool 返回测试用的静态固定分配 IP 池设置（只用 127.0.0.1，测试里不会真的连接）
func clusterTestProxyPool() config.ProxyPool {
	return config.ProxyPool{
		Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20000", PortStart: clusterTestPortStart, PortEnd: clusterTestPortEnd, Fixed: true,
	}
}

// clusterTestNode 为测试里的一台机器
type clusterTestNode struct {
	t      *testing.T
	name   string
	dir    string
	root   string
	admin  *runtimeAdmin
	kernel *clusterKernel
	proxy  *proxyPool
	// proxyLogs 为 IP 池的日志（IP 池用自己的注册表）
	proxyLogs *requestRegistry
	// catalog 为假的模型目录（同步时记下账户、不联网）
	catalog *enableTestCatalog
}

// clusterTestState 返回测试账户的认证状态（登录签名 Cookie 都相同）；rotating 不为空时另带一个轮换 Cookie
func clusterTestState(rotating string) aistudio.StorageState {
	names := []string{"SAPISID", "__Secure-1PAPISID", "__Secure-3PAPISID"}
	cookies := make([]aistudio.StateCookie, 0, len(names)+1)
	for _, name := range names {
		cookies = append(cookies, aistudio.StateCookie{
			Name: name, Value: "test", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
		})
	}
	if rotating != "" {
		cookies = append(cookies, aistudio.StateCookie{
			Name: "SIDCC", Value: rotating, Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
		})
	}
	return aistudio.StorageState{Cookies: cookies, Origins: []aistudio.StorageOrigin{}}
}

// newClusterTestNode 建一台机器：账户目录 dir/auth 下新建 ids（带测试模型目录）；各登记表在账户目录，模型目录缓存、坏号、Drive 在 dir 下；
// owned 不为 nil 时建开启集群的静态固定分配 IP 池（owned 为本机拥有的端口，可以为空集合），为 nil 时没有 IP 池；Worker 用 stub
func newClusterTestNode(t *testing.T, name string, owned []int, ids ...string) *clusterTestNode {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	root := filepath.Join(dir, "auth")
	store := aistudio.NewAccountStore(root)
	pool := aistudio.NewAccountPool(nil, 2)
	t.Cleanup(pool.WaitBackground)
	accounts := make([]*aistudio.Account, 0, len(ids))
	for _, id := range ids {
		account, publish, err := store.Create(aistudio.DefaultAccountConfig(id), clusterTestState(""))
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.Add(account); err != nil {
			t.Fatal(err)
		}
		if err := publish.Release(); err != nil {
			t.Fatal(err)
		}
		if err := pool.SetCatalog(id, aistudio.BenefitTierFree, []aistudio.Model{{
			ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true},
		}}); err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, account)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	requests := newRequestRegistry(ctx)
	workers := newAccountWorkerManager(pool, accounts, requests, "", "", time.Minute, 1, 2, 1, false)
	workers.launch = func(_ context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	}
	t.Cleanup(func() { _ = workers.Close() })
	headers, err := newAccountHeaderProvider(accounts, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(headers.Close)
	catalog := &enableTestCatalog{pool: pool}
	service := &trackedService{
		lifecycle: ctx, catalog: catalog, pool: pool, requests: requests, workers: workers,
		forbidden: newForbiddenTracker(), quota: newQuotaSharing("", requests),
	}
	service.timeout.Store(int64(time.Minute))
	service.permissionDenied = newPermissionDeniedRegistry(root, requests)
	service.orgDisabled = newOrgDisabledRegistry(root, requests)
	service.authRequired = newAuthRequiredRegistry(root, requests)
	service.catalogSync = newCatalogSyncer(service)
	service.catalogSync.attach(openCatalogCache(filepath.Join(dir, "model-catalogs"), requests), catalogRestoreSummary{})
	service.driveStates = openDriveStateMemory(filepath.Join(dir, "drive-accounts.json"), requests)
	workers.badAccounts.Store(openBadAccountMemory(filepath.Join(dir, "bad-accounts.json"), requests))
	t.Cleanup(func() {
		_ = service.driveStates.close()
		_ = workers.badAccountMemory().close()
		_ = service.catalogSync.cache.close()
		service.permissionDenied.flush()
		service.orgDisabled.flush()
		service.authRequired.flush()
	})
	admin := &runtimeAdmin{
		lifecycle: ctx, pool: pool, store: store, service: service, requests: requests, workers: workers, headers: headers,
	}
	admin.onboard = &accountOnboarder{
		admin: admin, path: filepath.Join(root, onboardingFileName), policy: defaultOnboardingPolicy(),
		records: make(map[string]onboardRecord), pending: make(map[string]*onboardPending),
		processing: make(map[string]*onboardPending), wake: make(chan struct{}, 1),
	}
	t.Cleanup(admin.onboard.flush)
	node := &clusterTestNode{t: t, name: name, dir: dir, root: root, admin: admin, catalog: catalog}
	if owned != nil {
		runtimeDir := filepath.Join(dir, "runtime")
		if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		proxy, proxyLogs, _ := newFixedPool(t, runtimeDir, newProxyPoolTestClock(), nil)
		proxy.setClusterPorts(owned)
		proxy.configure(clusterTestProxyPool(), "", 8)
		proxy.prepareFixed(accounts)
		for _, account := range accounts {
			proxy.prime(account)
		}
		proxy.attach(pool)
		workers.proxyPool = proxy
		node.proxy, node.proxyLogs = proxy, proxyLogs
	}
	kernel, notes, err := newClusterKernel(filepath.Join(dir, "runtime", "cluster"), root, name)
	if err != nil || len(notes) != 0 {
		t.Fatalf("集群内核 %v %v", notes, err)
	}
	node.kernel = kernel
	return node
}

// fixedTable 返回 IP 池的固定表（账户 → 端口）
func (node *clusterTestNode) fixedTable() map[string]int {
	node.proxy.mu.Lock()
	defer node.proxy.mu.Unlock()
	table := make(map[string]int, len(node.proxy.fixed.entries))
	for accountID, entry := range node.proxy.fixed.entries {
		table[accountID] = entry.port
	}
	return table
}

// fixedSource 返回账户固定条目的来源代码
func (node *clusterTestNode) fixedSource(accountID string) string {
	node.proxy.mu.Lock()
	defer node.proxy.mu.Unlock()
	return node.proxy.fixed.entries[accountID].source
}

// inPool 判断账户在账户池里
func (node *clusterTestNode) inPool(accountID string) bool {
	_, ok := node.admin.pool.StatusOf(accountID)
	return ok
}

// identity 返回账户的登录签名
func (node *clusterTestNode) identity(accountID string) string {
	node.t.Helper()
	identity, ok := node.admin.pool.LoginIdentity(accountID)
	if !ok || identity == "" {
		node.t.Fatalf("%s 没有登录签名", accountID)
	}
	return identity
}

// setClusterTestHook 设置迁出迁入的测试钩子，测试结束时撤掉
func setClusterTestHook(t *testing.T, hook func(step string) error) {
	t.Helper()
	clusterTestHook.Store(&hook)
	t.Cleanup(func() { clusterTestHook.Store(nil) })
}

// bundleFile 解开账户包，返回包里的一个账户文件（account/ 之后的路径）的内容与 registries.json
func bundleFile(t *testing.T, detached detachedAccount, name string) ([]byte, accountRegistries) {
	t.Helper()
	extracted, err := cluster.ExtractBundle(detached.Bundle, cluster.Expect{AccountID: detached.ID, Epoch: detached.Epoch, SHA256: detached.SHA256},
		t.TempDir(), cluster.DefaultLimits(true))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(extracted.Dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := decodeAccountRegistries(extracted.Registries)
	if err != nil {
		t.Fatal(err)
	}
	return data, entries
}

// pathExists 判断路径存在
func pathExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// disableClusterTestAccount 把账户改为停用（写回 account.json，模型目录不动）
func disableClusterTestAccount(t *testing.T, pool *aistudio.AccountPool, accountID string) {
	t.Helper()
	lease, err := pool.AcquireAccount(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	accountConfig := lease.Account().Config
	accountConfig.Enabled = false
	if err := errors.Join(lease.SaveConfig(accountConfig), lease.Release()); err != nil {
		t.Fatal(err)
	}
}

// acquireModel 为测试模型取一个普通租约（timeout 内取不到返回 nil）
func acquireModel(pool *aistudio.AccountPool, accountID string, timeout time.Duration) *aistudio.AccountLease {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	lease, err := pool.AcquireFor(ctx, aistudio.AccountSelection{ModelID: testRuntimeModel, AccountID: accountID})
	if err != nil {
		return nil
	}
	return lease
}

// TestClusterMigrationRoundTrip 迁出 → 账户包 → 迁入的往返：源端各登记表记下 x（403 与档位、手动停用、处理记录、模型目录、今日发送数）、
// y（需要重新登录）、z（服务受限），整组端口迁出；目标端迁入后立即在账户池（不等目录扫描），403 档位种回、需要登录挂保持、受限按种类恢复、
// 手动停用保持停用、固定条目来源为 cluster；源端的账户、目录、登记与固定条目都清理干净；日志与 epoch 表正确；重放与 epoch 校验
func TestClusterMigrationRoundTrip(t *testing.T) {
	// 今日发送数按太平洋时间额度日计：在气泡里跑，额度日不随墙钟跨零点（见 requireBubbleQuotaDay）
	synctest.Test(t, func(t *testing.T) {
		notesA := isolateDisableNotes(t)
		const x, y, z = "cluster-x@example.com", "cluster-y@example.com", "cluster-z@example.com"
		a := newClusterTestNode(t, "n-a", []int{20001, 20002}, x, y, z, "cluster-keep@example.com")
		table := a.fixedTable()
		ports := []int{table[x], table[y], table[z]}
		slices.Sort(ports)
		ports = slices.Compact(ports)
		for _, accountID := range []string{x, y, z} {
			if port := table[accountID]; port != 20001 && port != 20002 {
				t.Fatalf("%s 的固定端口 %d", accountID, port)
			}
		}
		now := time.Now()
		identity := a.identity(x)
		a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "The caller does not have permission", identity, now)
		a.admin.service.permissionDenied.setLevel(x, testRuntimeModel, clusterTestChannel, 2, now, now.Add(time.Hour))
		disableClusterTestAccount(t, a.admin.pool, x)
		notesA.notes[x] = disableNote{Reason: "通过管理页或管理接口停用", At: now.Add(-time.Hour)}
		a.admin.onboard.records[x] = onboardRecord{Result: onboardVerified, At: now.Add(-time.Hour)}
		a.admin.catalogCache().put(x, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
		a.admin.catalogCache().put(y, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
		a.admin.catalogCache().put(z, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
		day := a.admin.pool.QuotaDayUsage().DayKey
		a.admin.pool.SeedQuotaDayUsage(day, map[string]uint32{x: 4})
		a.admin.service.authRequired.accounts[y] = &authRequiredEntry{
			Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Identity: identity,
			FirstAt: now, At: now, Count: 1, ReviewAt: now.Add(time.Hour),
		}
		a.admin.service.orgDisabled.record(z, "启动", "servicerestricted", identity, aistudio.RestrictionService, now)

		outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{
			MoveID: "m-1", Epoch: 2, IDs: []string{x, y, z, x}, ReleasePorts: ports, DrainTimeout: 5 * time.Second, Target: "n-b",
		})
		if err != nil || len(outcome.Detached) != 3 || len(outcome.Busy)+len(outcome.Missing)+len(outcome.Failed) != 0 {
			t.Fatalf("迁出 %+v %v", outcome, err)
		}
		for _, detached := range outcome.Detached {
			if detached.Epoch != 2 || !strings.HasSuffix(detached.Bundle, filepath.Join("detached", detached.ID+".2", clusterBundleFile)) {
				t.Fatalf("迁出结果 %+v", detached)
			}
			if a.inPool(detached.ID) || pathExists(t, filepath.Join(a.root, detached.ID)) {
				t.Fatalf("%s 应移出账户池、目录移走", detached.ID)
			}
			if !clusterAccountComplete(filepath.Join(filepath.Dir(detached.Bundle), clusterMovedDir)) {
				t.Fatalf("%s 的原目录应移进迁出目录", detached.ID)
			}
			entry, ok := a.kernel.epochs.Get(detached.ID)
			if !ok || entry.State != cluster.EpochDetached || entry.Epoch != 2 || entry.Target != "n-b" || entry.SHA256 != detached.SHA256 ||
				entry.Bundle != "detached/"+detached.ID+".2/"+clusterBundleFile {
				t.Fatalf("epoch 表 %+v", entry)
			}
			if logCount(a.admin.requests, "账户已迁出 | 账户="+detached.ID+" | 目标=n-b") != 1 {
				t.Fatalf("应写“账户已迁出”：%v", serviceLogMessages(a.admin.requests))
			}
		}
		if countSourceLogs(a.proxyLogs, x, "IP 池固定分配已释放", "原因=账户已迁出") != 1 || hasLogContaining(a.admin.requests, "账户已删除") {
			t.Fatalf("释放固定位置的原因应为“账户已迁出”：%v", serviceLogMessages(a.proxyLogs))
		}
		if _, listed := a.admin.service.permissionDenied.identityOf(x); listed || a.admin.service.authRequired.has(y) || notesA.manual(x) {
			t.Fatal("源端的 403、需要登录记录与停用原因应清除")
		}
		if _, listed := a.admin.service.orgDisabled.entryOf(z); listed {
			t.Fatal("源端的组织停用应清除")
		}
		if _, has := a.admin.catalogCache().entryOf(x); has || onboardRecorded(a.admin.onboard, x) {
			t.Fatal("源端的模型目录与处理记录应删掉（随包走了）")
		}
		if table := a.fixedTable(); table[x]+table[y]+table[z] != 0 || table["cluster-keep@example.com"] == 0 {
			t.Fatalf("源端的固定条目 %v", table)
		}
		if report := a.proxy.takeClusterPortReport(); !slices.Equal(report.Releasing, ports) {
			t.Fatalf("迁出的端口应转为迁出中：%+v", report)
		}
		// 包里有登记表、出口状态，没有 Cookie 原文
		_, registries := bundleFile(t, outcome.Detached[0], "account.json")
		if registries.PermissionDenied == nil || !strings.Contains(string(registries.PermissionDenied), `"levels"`) || registries.DisableNote == nil ||
			registries.Egress == nil || registries.Egress.Mode != bundleEgressFixed || registries.QuotaUsage == nil {
			t.Fatalf("x 的登记表 %+v", registries)
		}

		// 同一 epoch 重放：返回同一个包；更小的 epoch：冲突；号池里没有、也没有这个 epoch 的包：不存在
		replay, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-b"})
		if err != nil || len(replay.Detached) != 1 || replay.Detached[0].SHA256 != outcome.Detached[0].SHA256 {
			t.Fatalf("重放 %+v %v", replay, err)
		}
		if conflict, _ := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 1, IDs: []string{x}}); len(conflict.Failed) != 1 ||
			conflict.Failed[0].Reason != detachFailEpoch {
			t.Fatalf("更小的 epoch %+v", conflict)
		}
		if missing, _ := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 3, IDs: []string{x, "ghost@example.com"}}); len(missing.Missing) != 2 {
			t.Fatalf("不存在 %+v", missing)
		}

		// 目标端：换一份停用原因；先在认证文件状态记录里放一条 x 的旧条目（迁入前要删掉）
		notesB := isolateDisableNotes(t)
		b := newClusterTestNode(t, "n-b", []int{})
		// 目标端一小时前启动，y 的需要登录记录是之后在源端判定的：不按“重启前已判定”显示（与管理页的标记同一个判断）
		b.admin.service.authRestoreAt = now.Add(-time.Hour)
		stamps := authFileStampsFile{Version: authFileStampsVersion, Accounts: map[string]authFileStamp{x: {ModTime: 1, Size: 1}, "other@example.com": {ModTime: 1}}}
		data, _ := json.Marshal(stamps)
		if err := writeFileAtomic(authFileStampsPath(), data, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(authFileStampsPath()) })
		bundles := make(map[string]attachBundle)
		for _, detached := range outcome.Detached {
			bundles[detached.ID] = attachBundle{Path: detached.Bundle, SHA256: detached.SHA256}
		}
		attached, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{
			MoveID: "m-1", Epoch: 2, AcquirePorts: ports, Source: "n-a", Bundles: bundles,
		})
		if err != nil || !slices.Equal(attached.Attached, []string{x, y, z}) || len(attached.Rejected)+len(attached.Pending)+len(attached.Already) != 0 {
			t.Fatalf("迁入 %+v %v", attached, err)
		}
		if left := loadAuthFileStamps(authFileStampsPath(), nil); left == nil || len(left) != 1 {
			t.Fatalf("认证文件状态记录里只应删掉迁入的账户：%v", left)
		}
		for _, accountID := range []string{x, y, z} {
			if !b.inPool(accountID) || !clusterAccountComplete(filepath.Join(b.root, accountID)) {
				t.Fatalf("%s 应立即载入账户池", accountID)
			}
			if entry, ok := b.kernel.epochs.Get(accountID); !ok || entry.State != cluster.EpochActive || entry.Epoch != 2 {
				t.Fatalf("目标端 epoch 表 %+v", entry)
			}
			if b.fixedTable()[accountID] != table[accountID] || b.fixedSource(accountID) != fixedSourceCluster {
				t.Fatalf("%s 的固定条目 %v %q", accountID, b.fixedTable(), b.fixedSource(accountID))
			}
		}
		if entries, err := os.ReadDir(filepath.Join(b.root, clusterIncomingDir)); err != nil || len(entries) != 0 {
			t.Fatalf("迁入目录应清空：%v %v", entries, err)
		}
		if report := b.proxy.takeClusterPortReport(); !slices.Equal(report.Owned, ports) {
			t.Fatalf("目标端应拥有迁入的端口：%+v", report)
		}
		// x：手动停用保持停用、403 与档位、处理记录、今日发送数
		if status := testStatus(t, b.admin.pool, x); status.Enabled || !notesB.manual(x) {
			t.Fatalf("手动停用的应保持停用：%+v", status)
		}
		if _, listed := b.admin.service.permissionDenied.identityOf(x); !listed {
			t.Fatal("403 登记应随包迁入")
		}
		key := forbiddenModelKey{accountID: x, scope: aistudio.ChannelCooldownScope(clusterTestChannel, testRuntimeModel)}
		b.admin.service.forbidden.mu.Lock()
		level := b.admin.service.forbidden.models[key].level
		b.admin.service.forbidden.mu.Unlock()
		if level != 2 {
			t.Fatalf("403 档位应种回：%d", level)
		}
		if b.admin.onboard.records[x].Result != onboardVerified || len(b.admin.onboard.pending) != 0 {
			t.Fatal("处理记录应迁入、迁入不排队验证")
		}
		if count := b.admin.pool.QuotaDayUsage().Counts[x]; count != 4 {
			t.Fatalf("今日发送数应并回：%d", count)
		}
		if logCount(b.admin.requests, "账户已迁入 | 账户="+x+" | 来源=n-a | epoch=2 | 403 档位=1 | 账户是手动停用的，保持停用") != 1 {
			t.Fatalf("应写“账户已迁入”：%v", serviceLogMessages(b.admin.requests))
		}
		// y：需要重新登录挂保持（源端在目标端启动之后才判定：不写“重启前已判定”，管理页也不标为重启前已判定）；z：服务受限
		if status := testStatus(t, b.admin.pool, y); status.State != aistudio.AccountAuthRequired || strings.Contains(status.Message, "重启前已判定") ||
			!strings.Contains(status.Message, "需要重新登录（来源=启动") {
			t.Fatalf("需要重新登录应挂保持：%+v", status)
		}
		if entry, _ := b.admin.service.authRequired.entryOf(y); authRecordRestored(entry, b.admin.service.authRestoreAt) {
			t.Fatal("管理页的标记应与保持的原因一致")
		}
		if status := testStatus(t, b.admin.pool, z); status.State != aistudio.AccountOrgDisabled || status.Restriction != aistudio.RestrictionService {
			t.Fatalf("服务受限应按种类恢复：%+v", status)
		}
		if hasLogContaining(b.admin.requests, "重新导入") || hasLogContaining(b.admin.requests, "自动导入账户") {
			t.Fatalf("迁入不应走目录扫描的通用导入：%v", serviceLogMessages(b.admin.requests))
		}

		// 同一 epoch 重放：已在账户池的算成功；更旧的 epoch：拒绝；源端迁入自己迁出过的 epoch：冲突
		again, _ := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 2, Source: "n-a", Bundles: bundles})
		if !slices.Equal(again.Already, []string{x, y, z}) {
			t.Fatalf("重放 %+v", again)
		}
		older, _ := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 1, Bundles: map[string]attachBundle{x: bundles[x]}})
		if len(older.Rejected) != 1 || older.Rejected[0].Reason != attachEpochOlder {
			t.Fatalf("更旧的 epoch %+v", older)
		}
		isolateDisableNotes(t)
		conflict, _ := a.admin.attachAccounts(context.Background(), a.kernel, attachSpec{Epoch: 2, Bundles: map[string]attachBundle{x: bundles[x]}})
		if len(conflict.Rejected) != 1 || conflict.Rejected[0].Reason != attachEpochConflict {
			t.Fatalf("迁出过的 epoch %+v", conflict)
		}
	})
}

// detachForTest 从 node 迁出 ids（epoch、目标 n-b），返回给迁入用的账户包
func detachForTest(t *testing.T, node *clusterTestNode, epoch uint64, ports []int, ids ...string) map[string]attachBundle {
	t.Helper()
	outcome, err := node.admin.detachAccounts(context.Background(), node.kernel, detachSpec{
		Epoch: epoch, IDs: ids, ReleasePorts: ports, DrainTimeout: 5 * time.Second, Target: "n-b",
	})
	if err != nil || len(outcome.Detached) != len(ids) {
		t.Fatalf("迁出 %+v %v", outcome, err)
	}
	bundles := make(map[string]attachBundle, len(outcome.Detached))
	for _, detached := range outcome.Detached {
		bundles[detached.ID] = attachBundle{Path: detached.Bundle, SHA256: detached.SHA256}
	}
	return bundles
}

// TestClusterDetachDrain 迁出登记独占等待（N3）：进行中的请求照常结束，登记期间不再发出新租约（另一个账户照常），Worker 排空的标记与
// 服务停止的 ResetAll 不会解除登记；排空期间写下的 403 在请求结束后随包走（导出在独占之后，K2）
func TestClusterDetachDrain(t *testing.T) {
	isolateDisableNotes(t)
	const x, w = "drain-x@example.com", "drain-w@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001, 20002}, x, w)
	inflight := acquireModel(a.admin.pool, x, time.Second)
	if inflight == nil {
		t.Fatal("取不到进行中的租约")
	}
	reserved := make(chan struct{})
	var once sync.Once
	setClusterTestHook(t, func(step string) error {
		if step == "detach-reserved" {
			once.Do(func() { close(reserved) })
		}
		return nil
	})
	done := make(chan detachOutcome, 1)
	go func() {
		outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{
			Epoch: 1, IDs: []string{x}, DrainTimeout: 10 * time.Second, Target: "n-b",
		})
		if err != nil {
			t.Error(err)
		}
		done <- outcome
	}()
	// 登记之后不再发出新租约：x 取不到（单账户并发上限是 2，没有登记时还能再取一个）
	select {
	case <-reserved:
	case <-time.After(10 * time.Second):
		t.Fatal("等待登记独占超时")
	}
	if lease := acquireModel(a.admin.pool, x, 100*time.Millisecond); lease != nil {
		t.Fatal("登记期间不应发出新租约")
	}
	// Worker 排空结束、服务停止的 ResetAll 都不动登记
	a.admin.pool.SetDraining(x, true)
	a.admin.pool.SetDraining(x, false)
	if err := a.admin.workers.ResetAll(); err != nil {
		t.Fatal(err)
	}
	if lease := acquireModel(a.admin.pool, x, 100*time.Millisecond); lease != nil {
		t.Fatal("排空标记与 ResetAll 不应解除迁出的登记")
	}
	if lease := acquireModel(a.admin.pool, w, time.Second); lease == nil {
		t.Fatal("别的账户应照常发出租约")
	} else if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-done:
		t.Fatalf("进行中的请求还没结束就迁出了：%+v", outcome)
	default:
	}
	// 进行中的请求遇到 403、照常结束
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "late 403", a.identity(x), time.Now())
	if err := inflight.Release(); err != nil {
		t.Fatal(err)
	}
	outcome := <-done
	if len(outcome.Detached) != 1 {
		t.Fatalf("迁出 %+v", outcome)
	}
	if _, registries := bundleFile(t, outcome.Detached[0], "storage-state.json"); !strings.Contains(string(registries.PermissionDenied), "late 403") {
		t.Fatalf("排空期间写下的 403 应随包走：%s", registries.PermissionDenied)
	}
	if a.inPool(x) || !a.inPool(w) {
		t.Fatal("x 应迁出、w 留下")
	}
}

// TestClusterDetachBusyRestores 期限内等不到空闲：报告 busy，登记撤销、账户恢复原状（照常发租约、目录与登记都在、没有包也没有 epoch 记录），
// 被取消的停用收尾按原阶段重新开始
func TestClusterDetachBusyRestores(t *testing.T) {
	isolateDisableNotes(t)
	const x = "busy-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	inflight := acquireModel(a.admin.pool, x, time.Second)
	if inflight == nil {
		t.Fatal("取不到进行中的租约")
	}
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{
		Epoch: 1, IDs: []string{x}, ReleasePorts: []int{20001}, DrainTimeout: 200 * time.Millisecond, Target: "n-b",
	})
	if err != nil || !slices.Equal(outcome.Busy, []string{x}) || len(outcome.Detached)+len(outcome.Failed) != 0 {
		t.Fatalf("应报告 busy：%+v %v", outcome, err)
	}
	if err := inflight.Release(); err != nil {
		t.Fatal(err)
	}
	if lease := acquireModel(a.admin.pool, x, time.Second); lease == nil {
		t.Fatal("撤销登记后应照常发出租约")
	} else if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if !clusterAccountComplete(filepath.Join(a.root, x)) || pathExists(t, a.kernel.detachedSlot(x, 1)) {
		t.Fatal("目录应原样、不应有迁出目录")
	}
	if _, ok := a.kernel.epochs.Get(x); ok {
		t.Fatal("不应有 epoch 记录")
	}
	if _, listed := a.admin.service.permissionDenied.identityOf(x); !listed || a.fixedTable()[x] == 0 {
		t.Fatal("登记与固定条目应原样")
	}
	if report := a.proxy.takeClusterPortReport(); !slices.Equal(report.Releasing, []int{20001}) {
		t.Fatalf("端口仍为迁出中（由主控决定）：%+v", report)
	}
	// 换个 epoch 再迁就成功
	if bundles := detachForTest(t, a, 2, nil, x); len(bundles) != 1 {
		t.Fatal("空闲后应能迁出")
	}
}

// TestClusterDetachStopsWorkerAndFlushes 迁出关闭 Worker（停止日志的起因为“迁出”），暂存未写盘的轮换 Cookie 在打包之前写盘：包里是最新的
// 认证文件；没有 IP 池时也能迁出（出口状态为空）
func TestClusterDetachStopsWorkerAndFlushes(t *testing.T) {
	isolateDisableNotes(t)
	const x = "worker-x@example.com"
	a := newClusterTestNode(t, "n-a", nil, x)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.admin.workers.promote(ctx, x, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	lease := acquireModel(a.admin.pool, x, time.Second)
	if lease == nil {
		t.Fatal("取不到租约")
	}
	// 第一次带上轮换 Cookie 立即写，30 秒内再变只暂存
	if err := lease.ReplaceCookies(clusterTestState("rotated-1").Cookies); err != nil {
		t.Fatal(err)
	}
	if err := lease.ReplaceCookies(clusterTestState("rotated-2").Cookies); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(aistudio.StorageStatePath(filepath.Join(a.root, x))); err != nil || strings.Contains(string(data), "rotated-2") {
		t.Fatalf("测试前提：轮换 Cookie 应还没写盘：%v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	outcome, err := a.admin.detachAccounts(ctx, a.kernel, detachSpec{Epoch: 1, IDs: []string{x}, Target: "n-b"})
	if err != nil || len(outcome.Detached) != 1 {
		t.Fatalf("迁出 %+v %v", outcome, err)
	}
	for _, head := range []string{"WAA Worker 停止 | PID=", "WAA Worker 已停止 | PID="} {
		if countSourceLogs(a.admin.requests, x, head, "| 起因=迁出") != 1 {
			t.Fatalf("%q 应写起因=迁出：%v", head, serviceLogMessages(a.admin.requests))
		}
	}
	state, registries := bundleFile(t, outcome.Detached[0], "storage-state.json")
	if !strings.Contains(string(state), "rotated-2") {
		t.Fatal("包里应是写盘后的最新认证文件")
	}
	if registries.Egress != nil {
		t.Fatalf("没有 IP 池时不带出口状态：%+v", registries.Egress)
	}
}

// TestClusterDetachStepFailures 迁出各步失败时的恢复：导出或打包失败、移目录失败时账户留在号池（目录原样，包先落盘、移目录失败时留下的包
// 由下次同一 epoch 覆盖），写 epoch 表失败时报告 epochs、重放同一 epoch 按落盘的包补记；包已落盘、目录已移走、还没记 epoch 时崩溃的，
// 重放返回同一个包，登记条目都在包里
func TestClusterDetachStepFailures(t *testing.T) {
	isolateDisableNotes(t)
	const x = "step-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	injected := errors.New("注入的失败")
	for _, step := range []string{"detach-export", "detach-bundle", "detach-move"} {
		setClusterTestHook(t, func(current string) error {
			if current == step {
				return injected
			}
			return nil
		})
		outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 1, IDs: []string{x}, Target: "n-b"})
		want := detachFailBundle
		if step == "detach-move" {
			want = detachFailMove
		}
		if err != nil || len(outcome.Failed) != 1 || outcome.Failed[0].Reason != want {
			t.Fatalf("%s：%+v %v", step, outcome, err)
		}
		if !a.inPool(x) || !clusterAccountComplete(filepath.Join(a.root, x)) {
			t.Fatalf("%s 失败后账户应留在号池、目录原样", step)
		}
		if _, listed := a.admin.service.permissionDenied.identityOf(x); !listed {
			t.Fatalf("%s 失败后登记应原样", step)
		}
		slot := a.kernel.detachedSlot(x, 1)
		if bundled := pathExists(t, filepath.Join(slot, clusterBundleFile)); bundled != (step == "detach-move") {
			t.Fatalf("%s 失败后包是否落盘：%v（包先落盘、再移目录）", step, bundled)
		}
		if pathExists(t, filepath.Join(slot, clusterMovedDir)) {
			t.Fatalf("%s 失败后不应有移走的目录", step)
		}
		if !hasLogContaining(a.admin.requests, "账户迁出失败，账户留在本机 | 账户="+x) {
			t.Fatalf("应写迁出失败：%v", serviceLogMessages(a.admin.requests))
		}
	}

	// 写 epoch 表失败：已迁出，报告 epochs；重放同一 epoch 按落盘的包补记
	setClusterTestHook(t, func(current string) error {
		if current == "detach-epochs" {
			return injected
		}
		return nil
	})
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 1, IDs: []string{x}, Target: "n-b"})
	if err != nil || len(outcome.Failed) != 1 || outcome.Failed[0].Reason != detachFailEpochs || a.inPool(x) {
		t.Fatalf("写 epoch 表失败 %+v %v", outcome, err)
	}
	clusterTestHook.Store(nil)
	sum, _, err := cluster.FileSHA256(filepath.Join(a.kernel.detachedSlot(x, 1), clusterBundleFile))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 1, IDs: []string{x}, Target: "n-b"})
	if err != nil || len(replay.Detached) != 1 || replay.Detached[0].SHA256 != sum {
		t.Fatalf("重放应按落盘的包补记：%+v %v", replay, err)
	}
	if entry, ok := a.kernel.epochs.Get(x); !ok || entry.State != cluster.EpochDetached || entry.SHA256 != sum {
		t.Fatalf("补记的 epoch 记录 %+v", entry)
	}
	// 模拟“包已落盘、目录已移走、还没记 epoch”时崩溃：删掉 epoch 记录后重放，返回同一个包，403 登记在包里
	if err := a.kernel.epochs.Apply(map[string]*cluster.EpochEntry{x: nil}, time.Now()); err != nil {
		t.Fatal(err)
	}
	crashed, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 1, IDs: []string{x}, Target: "n-b"})
	if err != nil || len(crashed.Detached) != 1 || crashed.Detached[0].SHA256 != sum {
		t.Fatalf("崩溃后重放 %+v %v", crashed, err)
	}
	if _, registries := bundleFile(t, crashed.Detached[0], "account.json"); !strings.Contains(string(registries.PermissionDenied), "denied") {
		t.Fatal("登记条目应在落盘的包里")
	}
	// 迁出目录里的包被改坏：重放报告 bundle
	if err := a.kernel.epochs.Apply(map[string]*cluster.EpochEntry{x: nil}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.kernel.detachedSlot(x, 1), clusterBundleFile), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, _ := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 1, IDs: []string{x}})
	if len(broken.Failed) != 1 || broken.Failed[0].Reason != detachFailBundle {
		t.Fatalf("包坏了 %+v", broken)
	}
}

// ageAccountFiles 把账户目录与两个账户文件的修改时间改到 age 之前（目录扫描按“已经写完”处理）
func ageAccountFiles(t *testing.T, directory string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	for _, path := range []string{filepath.Join(directory, "account.json"), aistudio.StorageStatePath(directory), directory} {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// newTestWatcher 返回管理端的账户目录扫描（测试里手动调用 scan）
func newTestWatcher(admin *runtimeAdmin) *accountWatcher {
	return &accountWatcher{
		admin: admin, failures: make(map[string]string), missing: make(map[string]int),
		authFiles: make(map[string]authFileStat), loginPending: make(map[string]struct{}),
	}
}

// incomingEmpty 判断迁入目录里没有留下东西
func incomingEmpty(t *testing.T, node *clusterTestNode) bool {
	t.Helper()
	entries, err := os.ReadDir(node.kernel.incomingRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries) == 0
}

// TestClusterAttachRejections 迁入拒绝且不留副作用：坏包（校验和不符、包与账户不符）在解包时拒绝，端口不加、epoch 表与登记表不动、迁入目录
// 不留东西；出口状态与本机不符（端口没有下发）时登记回滚；同名路径是完整的账户或残留时在解包之前拒绝；改名之前同名路径被换成完整的账户
// （同名账户并发新建）时不覆盖它，登记、epoch 表、迁入目录与本次加进来的端口都撤回
func TestClusterAttachRejections(t *testing.T) {
	isolateDisableNotes(t)
	const x, y = "reject-x@example.com", "reject-y@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x, y)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	bundles := detachForTest(t, a, 1, []int{20001}, x, y)
	isolateDisableNotes(t)
	ctx := context.Background()

	assertUntouched := func(t *testing.T, node *clusterTestNode, accountIDs ...string) {
		t.Helper()
		for _, accountID := range accountIDs {
			if _, ok := node.kernel.epochs.Get(accountID); ok {
				t.Fatalf("%s 不应有 epoch 记录", accountID)
			}
			if _, listed := node.admin.service.permissionDenied.identityOf(accountID); listed || node.inPool(accountID) {
				t.Fatalf("%s 不应留下登记或进账户池", accountID)
			}
			if node.fixedTable()[accountID] != 0 {
				t.Fatalf("%s 不应留下固定条目", accountID)
			}
		}
		if !incomingEmpty(t, node) {
			t.Fatal("迁入目录不应留下东西")
		}
		if report := node.proxy.takeClusterPortReport(); len(report.Owned) != 0 {
			t.Fatalf("端口应撤回：%+v", report)
		}
	}

	b := newClusterTestNode(t, "n-b", []int{})
	outcome, err := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Source: "n-a", Bundles: map[string]attachBundle{
		x: {Path: bundles[x].Path, SHA256: strings.Repeat("0", 64)},
		y: {Path: bundles[x].Path},
	}})
	if err != nil || len(outcome.Rejected) != 2 || outcome.Rejected[0].Reason != attachBadBundle || outcome.Rejected[1].Reason != attachBadBundle {
		t.Fatalf("坏包 %+v %v", outcome, err)
	}
	assertUntouched(t, b, x, y)

	outcome, _ = b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 1, Source: "n-a", Bundles: map[string]attachBundle{x: bundles[x]}})
	if len(outcome.Rejected) != 1 || outcome.Rejected[0].Reason != attachEgress {
		t.Fatalf("端口不归本机 %+v", outcome)
	}
	assertUntouched(t, b, x)

	writeEnableTestAccount(t, b.root, x, true)
	leftover := filepath.Join(b.root, y)
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leftover, "account.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	outcome, _ = b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Bundles: bundles})
	if len(outcome.Rejected) != 2 || outcome.Rejected[0].Reason != attachExists || outcome.Rejected[1].Reason != attachLeftover {
		t.Fatalf("同名路径已在 %+v", outcome)
	}
	if b.inPool(x) || b.inPool(y) || !incomingEmpty(t, b) {
		t.Fatal("被拒时不应载入、不应留下迁入目录")
	}

	c := newClusterTestNode(t, "n-c", []int{})
	var raced []byte
	setClusterTestHook(t, func(step string) error {
		if step == "attach-move" {
			directory := writeEnableTestAccount(t, c.root, x, true)
			data, err := os.ReadFile(aistudio.StorageStatePath(directory))
			if err != nil {
				t.Error(err)
			}
			raced = data
		}
		return nil
	})
	outcome, _ = c.admin.attachAccounts(ctx, c.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Bundles: map[string]attachBundle{x: bundles[x]}})
	if len(outcome.Rejected) != 1 || outcome.Rejected[0].Reason != attachExists {
		t.Fatalf("改名之前同名账户出现 %+v", outcome)
	}
	if data, err := os.ReadFile(aistudio.StorageStatePath(filepath.Join(c.root, x))); err != nil || string(data) != string(raced) {
		t.Fatal("不应覆盖同名账户的目录")
	}
	if c.inPool(x) {
		t.Fatal("被拒时不应载入")
	}
	assertUntouched(t, c, x)
}

// TestClusterAttachIncomingAndPending 迁入改名之前解包在 .incoming（点开头，目录扫描与启动载入都跳过，入口守卫本轮跳过）；改名到位后载入
// 失败的报告 pending，入口守卫转为按迁入补完：下一轮目录扫描（文件写完之后）载入它，不按重新导入清除 403、不排队验证，写“账户已迁入”；
// 之后同一 epoch 重放算已在
func TestClusterAttachIncomingAndPending(t *testing.T) {
	isolateDisableNotes(t)
	const x = "pending-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	now := time.Now()
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), now)
	a.admin.service.permissionDenied.setLevel(x, testRuntimeModel, clusterTestChannel, 3, now, now.Add(time.Hour))
	a.admin.catalogCache().put(x, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
	bundles := detachForTest(t, a, 3, []int{20001}, x)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	b.admin.setClusterGate(b.kernel)
	incoming := b.kernel.incomingPath(x, 3)
	checked := false
	setClusterTestHook(t, func(step string) error {
		switch step {
		case "attach-move":
			checked = true
			if !clusterAccountComplete(incoming) || pathExists(t, filepath.Join(b.root, x)) {
				t.Error("改名之前应解包在 .incoming")
			}
			if directories, err := aistudio.NewAccountStore(b.root).DiscoverDirectories(); err != nil || len(directories) != 0 {
				t.Errorf("目录扫描不应看到 .incoming：%v %v", directories, err)
			}
			if entry, _ := b.kernel.epochs.Get(x); entry.State != cluster.EpochActive || entry.Epoch != 3 {
				t.Errorf("改名之前 epoch 表应已记 active：%+v", entry)
			}
			if decision := b.kernel.AdmitScan(x); decision != entrySkip {
				t.Errorf("正在迁入时扫描守卫应跳过：%v", decision)
			}
		case "attach-load":
			return errors.New("注入的载入失败")
		}
		return nil
	})
	ctx := context.Background()
	outcome, err := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 3, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	if err != nil || !slices.Equal(outcome.Pending, []string{x}) || !checked {
		t.Fatalf("载入失败应报告 pending：%+v %v", outcome, err)
	}
	clusterTestHook.Store(nil)
	if b.inPool(x) || !clusterAccountComplete(filepath.Join(b.root, x)) || b.kernel.AdmitScan(x) != entryAttach {
		t.Fatal("pending：目录已到位、不在账户池、扫描守卫按迁入补完")
	}
	if report := b.proxy.takeClusterPortReport(); !slices.Equal(report.Owned, []int{20001}) {
		t.Fatalf("pending 也算迁入了，端口保留：%+v", report)
	}
	watcher := newTestWatcher(b.admin)
	watcher.scan(ctx)
	if b.inPool(x) {
		t.Fatal("文件还没写完（5 秒内）时扫描不应载入")
	}
	ageAccountFiles(t, filepath.Join(b.root, x), 10*time.Second)
	watcher.scan(ctx)
	if !b.inPool(x) {
		t.Fatalf("扫描应按迁入补完载入：%v", serviceLogMessages(b.admin.requests))
	}
	if _, listed := b.admin.service.permissionDenied.identityOf(x); !listed || hasLogContaining(b.admin.requests, "自动导入账户") {
		t.Fatal("补完不按重新导入清除 403、不走通用导入")
	}
	if len(b.admin.onboard.pending) != 0 {
		t.Fatal("补完不排队验证")
	}
	if logCount(b.admin.requests, "账户已迁入 | 账户="+x+" | 来源=n-a | epoch=3 | 403 档位=1") != 1 {
		t.Fatalf("应写“账户已迁入”：%v", serviceLogMessages(b.admin.requests))
	}
	if _, attaching := b.kernel.attaching.Load(x); attaching {
		t.Fatal("补完后不再是迁入中")
	}
	again, _ := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 3, Source: "n-a", Bundles: bundles})
	if !slices.Equal(again.Already, []string{x}) {
		t.Fatalf("重放 %+v", again)
	}
}

// TestClusterAttachSurvivesRestart 随包带来的 403（含档位）、组织停用与需要登录记录在迁入方下次启动时保留：正常关闭写下认证文件状态记录后，
// 从磁盘重新装配账户池与登记表、按启动顺序对账，不会被当成服务停止期间重新上传而清除
func TestClusterAttachSurvivesRestart(t *testing.T) {
	isolateDisableNotes(t)
	const x, y, z = "restart-x@example.com", "restart-y@example.com", "restart-z@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x, y, z)
	now := time.Now()
	identity := a.identity(x)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", identity, now)
	a.admin.service.permissionDenied.setLevel(x, testRuntimeModel, clusterTestChannel, 2, now, now.Add(time.Hour))
	a.admin.service.authRequired.accounts[y] = &authRequiredEntry{
		Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Identity: identity,
		FirstAt: now, At: now, Count: 1, ReviewAt: now.Add(time.Hour),
	}
	a.admin.service.orgDisabled.record(z, "启动", "servicerestricted", identity, aistudio.RestrictionService, now)
	for _, accountID := range []string{x, y, z} {
		// 带上模型目录：迁入后不在后台同步（测试里不留后台协程）
		a.admin.catalogCache().put(accountID, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
	}
	bundles := detachForTest(t, a, 1, []int{20001}, x, y, z)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	ctx := context.Background()
	if outcome, err := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles}); err != nil ||
		len(outcome.Attached) != 3 {
		t.Fatalf("迁入 %+v %v", outcome, err)
	}
	// 正常关闭：登记表写盘，最新装配的实例写认证文件状态记录
	b.admin.service.permissionDenied.flush()
	b.admin.service.orgDisabled.flush()
	b.admin.service.authRequired.flush()
	t.Cleanup(func() { os.Remove(authFileStampsPath()) })
	saveAuthFileStamps(authFileStampsPath(), b.admin.pool, authFileStampsOwner.Add(1), b.admin.requests)

	// 重启：从磁盘重新装配，按 newRuntime 的顺序对账
	accounts, failures := aistudio.NewAccountStore(b.root).LoadTolerant()
	if len(failures) != 0 || len(accounts) != 3 {
		t.Fatalf("重新载入 %v %v", accounts, failures)
	}
	pool := aistudio.NewAccountPool(accounts, 2)
	t.Cleanup(pool.WaitBackground)
	lifecycle, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	requests := newRequestRegistry(lifecycle)
	service := &trackedService{lifecycle: lifecycle, pool: pool, requests: requests, forbidden: newForbiddenTracker(), quota: newQuotaSharing("", requests)}
	service.permissionDenied = newPermissionDeniedRegistry(b.root, requests)
	service.orgDisabled = newOrgDisabledRegistry(b.root, requests)
	service.authRequired = newAuthRequiredRegistry(b.root, requests)
	reconciled := append(service.reconcilePermissionDenied(), service.reconcileOrgDisabled()...)
	if len(reconciled) != 0 {
		t.Fatalf("登录签名与登记相同，不应按认证文件更新清除：%v", reconciled)
	}
	if seeds := service.seedForbiddenLevels(time.Now()); seeds.scopes != 1 {
		t.Fatalf("重启后应种回 403 档位：%+v", seeds)
	}
	service.restoreAuthRequired(nil, false)
	admin := &runtimeAdmin{lifecycle: lifecycle, pool: pool, service: service, requests: requests}
	admin.onboard = &accountOnboarder{
		admin: admin, path: filepath.Join(b.root, onboardingFileName), policy: defaultOnboardingPolicy(),
		records: make(map[string]onboardRecord), pending: make(map[string]*onboardPending),
		processing: make(map[string]*onboardPending), wake: make(chan struct{}, 1),
	}
	previous := loadAuthFileStamps(authFileStampsPath(), requests)
	if len(previous) != 3 {
		t.Fatalf("认证文件状态记录应有迁入的 3 个账户：%v", previous)
	}
	admin.reconcileAuthFiles(previous, reconciled)
	if hasLogContaining(requests, "服务停止期间认证文件已重新上传") || hasLogContaining(requests, "启动时对照认证文件") {
		t.Fatalf("迁入的认证文件不应被当成停服期间重新上传：%v", serviceLogMessages(requests))
	}
	if _, listed := service.permissionDenied.identityOf(x); !listed {
		t.Fatal("403 登记应保留")
	}
	if status := testStatus(t, pool, y); status.State != aistudio.AccountAuthRequired {
		t.Fatalf("需要重新登录应保留：%+v", status)
	}
	if status := testStatus(t, pool, z); status.State != aistudio.AccountOrgDisabled || status.Restriction != aistudio.RestrictionService {
		t.Fatalf("服务受限应保留：%+v", status)
	}
}

// newTestKernel 建一个只有目录的节点侧内核（账户目录 dir/auth，集群目录 dir/runtime/cluster）
func newTestKernel(t *testing.T) *clusterKernel {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "auth")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	kernel, _, err := newClusterKernel(filepath.Join(dir, "runtime", "cluster"), root, "n-1")
	if err != nil {
		t.Fatal(err)
	}
	return kernel
}

// setEpochs 直接写 epoch 表
func setEpochs(t *testing.T, kernel *clusterKernel, entries map[string]cluster.EpochEntry) {
	t.Helper()
	changes := make(map[string]*cluster.EpochEntry, len(entries))
	for accountID, entry := range entries {
		changes[accountID] = &entry
	}
	if err := kernel.epochs.Apply(changes, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// collectLogs 返回一个记日志的函数与取出日志的函数
func collectLogs() (func(level, message string), func() []string) {
	var lines []string
	return func(level, message string) { lines = append(lines, level+" "+message) }, func() []string { return lines }
}

// TestReconcileAssignment 认领对账（文件层面，不联系上游）：对上的保留；本机 epoch 更新的保留并报告；不归本机或本机 epoch 更小（含没有记录）
// 的移进 stale/<id>.<本地epoch>（修改时间为移走的时刻，重名加后缀）、写 WARN、删掉 active 记录，分配给本机的同时报告缺失；分配了却没有的
// 报告缺失；先补完已提交的迁入、丢弃没提交的；active 记录目录不在、也不再分配的删掉，detached 记录保留
func TestReconcileAssignment(t *testing.T) {
	kernel := newTestKernel(t)
	root := kernel.authRoot
	for _, accountID := range []string{"kept@example.com", "older@example.com", "foreign@example.com", "ahead@example.com"} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	writeEnableTestAccount(t, kernel.incomingRoot(), clusterSlotName("committed@example.com", 2), true)
	writeEnableTestAccount(t, kernel.incomingRoot(), clusterSlotName("uncommitted@example.com", 5), true)
	if err := os.MkdirAll(filepath.Join(kernel.incomingRoot(), ".tmp-half@example.com-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	// 之前认领移走过同一个 foreign（本地 epoch 0）：重名加后缀
	if err := os.MkdirAll(filepath.Join(kernel.dir, clusterStaleDir, clusterSlotName("foreign@example.com", 0)), 0o700); err != nil {
		t.Fatal(err)
	}
	setEpochs(t, kernel, map[string]cluster.EpochEntry{
		"kept@example.com":      {Epoch: 3, State: cluster.EpochActive},
		"older@example.com":     {Epoch: 2, State: cluster.EpochActive},
		"ahead@example.com":     {Epoch: 4, State: cluster.EpochActive},
		"committed@example.com": {Epoch: 2, State: cluster.EpochActive},
		"gone@example.com":      {Epoch: 6, State: cluster.EpochActive},
		"moved@example.com":     {Epoch: 7, State: cluster.EpochDetached, Bundle: "detached/moved@example.com.7/bundle.tar.gz"},
	})
	log, lines := collectLogs()
	now := time.Now()
	result, err := reconcileAssignment(kernel, nil, map[string]uint64{
		"kept@example.com": 3, "older@example.com": 5, "ahead@example.com": 3, "committed@example.com": 2, "absent@example.com": 1,
	}, now, log)
	if err != nil {
		t.Fatal(err)
	}
	expect := func(name string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s = %v，应为 %v", name, got, want)
		}
	}
	expect("保留", result.Kept, "committed@example.com", "kept@example.com")
	expect("移走", result.Staled, "foreign@example.com", "older@example.com")
	expect("本机更新", result.Ahead, "ahead@example.com")
	expect("缺失", result.Missing, "absent@example.com", "older@example.com")
	expect("补完", result.Recovered, "committed@example.com")
	expect("丢弃", result.Discarded, "uncommitted@example.com")
	for _, accountID := range []string{"foreign@example.com", "older@example.com"} {
		if pathExists(t, filepath.Join(root, accountID)) {
			t.Fatalf("%s 应移出账户目录", accountID)
		}
	}
	older := filepath.Join(kernel.dir, clusterStaleDir, clusterSlotName("older@example.com", 2))
	if info, err := os.Stat(older); err != nil || now.Sub(info.ModTime()) > time.Minute {
		t.Fatalf("移走的目录应以移走的时刻为修改时间：%v", err)
	}
	if !clusterAccountComplete(filepath.Join(kernel.dir, clusterStaleDir, clusterSlotName("foreign@example.com", 0)+"-2")) {
		t.Fatal("重名时应加后缀")
	}
	if !clusterAccountComplete(filepath.Join(root, "committed@example.com")) || !incomingEmptyDir(t, kernel.incomingRoot()) {
		t.Fatal("已提交的迁入应补完，没提交的与解包到一半的应删掉")
	}
	epochs := kernel.epochs.Snapshot()
	for _, accountID := range []string{"older@example.com", "gone@example.com"} {
		if _, ok := epochs[accountID]; ok {
			t.Fatalf("%s 的 active 记录应删掉", accountID)
		}
	}
	for _, accountID := range []string{"kept@example.com", "ahead@example.com", "committed@example.com", "moved@example.com"} {
		if _, ok := epochs[accountID]; !ok {
			t.Fatalf("%s 的记录应保留", accountID)
		}
	}
	text := strings.Join(lines(), "\n")
	if !strings.Contains(text, "WARN 集群：认领时移走不属于本机的账户 | 账户=older@example.com | 本地 epoch=2 | 移到=runtime/cluster/stale/older@example.com.2") ||
		!strings.Contains(text, "WARN 集群：丢弃上次没提交的迁入 | 账户=uncommitted@example.com | epoch=5") {
		t.Fatalf("日志：\n%s", text)
	}
}

// incomingEmptyDir 判断目录不存在或为空
func incomingEmptyDir(t *testing.T, directory string) bool {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries) == 0
}

// TestRecoverIncomingReleasesFixed 丢弃没提交的迁入时释放它在固定表里的条目（登记表在 rename 之前已写、epoch 表没写）；已提交的改名到位时
// 同名路径已是完整的账户则不覆盖，留在迁入目录并写 WARN
func TestRecoverIncomingReleasesFixed(t *testing.T) {
	isolateDisableNotes(t)
	const x = "recover-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	bundles := detachForTest(t, a, 1, []int{20001}, x)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	// 模拟解包改名到 .incoming、端口与登记表已写、epoch 表还没写时崩溃
	job, _, err := b.kernel.extractAttach(x, attachSpec{Epoch: 1, Bundles: bundles})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(job.extracted.Dir, b.kernel.incomingPath(x, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.proxy.acquireClusterPorts([]int{20001}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.admin.importAccountRegistries(x, job.entries, time.Now()); err != nil {
		t.Fatal(err)
	}
	if b.fixedTable()[x] != 20001 {
		t.Fatal("测试前提：固定条目已写")
	}
	log, lines := collectLogs()
	recovered, err := recoverIncoming(b.kernel, b.proxy, log)
	if err != nil || len(recovered) != 0 {
		t.Fatalf("没提交的不应补完：%v %v", recovered, err)
	}
	if b.fixedTable()[x] != 0 || !incomingEmptyDir(t, b.kernel.incomingRoot()) {
		t.Fatal("没提交的迁入应删掉、释放固定条目")
	}
	if !strings.Contains(strings.Join(lines(), "\n"), "丢弃上次没提交的迁入 | 账户="+x+" | epoch=1") {
		t.Fatalf("日志 %v", lines())
	}

	// 已提交，但同名路径已是完整的账户：不覆盖
	setEpochs(t, b.kernel, map[string]cluster.EpochEntry{x: {Epoch: 1, State: cluster.EpochActive}})
	writeEnableTestAccount(t, b.kernel.incomingRoot(), clusterSlotName(x, 1), true)
	writeEnableTestAccount(t, b.root, x, false)
	recovered, err = recoverIncoming(b.kernel, b.proxy, log)
	if err != nil || len(recovered) != 0 || !clusterAccountComplete(b.kernel.incomingPath(x, 1)) || diskEnabled(t, filepath.Join(b.root, x)) {
		t.Fatalf("同名路径已在时不应覆盖：%v %v", recovered, err)
	}
	if !strings.Contains(strings.Join(lines(), "\n"), "WARN 集群：补完上次没做完的迁入时改名失败，留在迁入目录 | 账户="+x) {
		t.Fatalf("日志 %v", lines())
	}
}

// TestReconcileAssignmentReleasesDiscarded 强杀落在迁入写了登记表与固定表之后、写 epoch 表（提交）之前：认领对账丢弃这次没提交的迁入时
// 释放它的固定条目并报告 Discarded（原先不释放、结果里也不报，固定表里一直留着不在本机的账户：端口计数多报给主控，端口收回时写出误导的
// WARN，端口在迁出中时也撤不回）
func TestReconcileAssignmentReleasesDiscarded(t *testing.T) {
	isolateDisableNotes(t)
	const x = "discarded-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	bundles := detachForTest(t, a, 1, []int{20001}, x)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	// 磁盘与内存状态同强杀在提交之前：解包改名进 .incoming、端口加进本机、登记表与固定表已写，epoch 表还没写
	job, _, err := b.kernel.extractAttach(x, attachSpec{Epoch: 1, Bundles: bundles})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(job.extracted.Dir, b.kernel.incomingPath(x, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.proxy.acquireClusterPorts([]int{20001}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.admin.importAccountRegistries(x, job.entries, time.Now()); err != nil {
		t.Fatal(err)
	}
	if b.fixedTable()[x] != 20001 || !pathExists(t, b.kernel.incomingPath(x, 1)) {
		t.Fatalf("前提：固定表已写、迁入目录还在：%v", b.fixedTable())
	}
	if _, ok := b.kernel.epochs.Get(x); ok {
		t.Fatal("前提：epoch 表没写")
	}
	log, lines := collectLogs()
	result, err := reconcileAssignment(b.kernel, b.proxy, map[string]uint64{}, time.Now(), log)
	if err != nil || !slices.Equal(result.Discarded, []string{x}) || len(result.Recovered)+len(result.Staled) != 0 {
		t.Fatalf("对账 %+v %v", result, err)
	}
	if b.fixedTable()[x] != 0 || countSourceLogs(b.proxyLogs, x, "IP 池固定分配已释放", "原因=迁入未完成") != 1 {
		t.Fatalf("丢弃没提交的迁入应释放固定条目：%v %v", b.fixedTable(), serviceLogMessages(b.proxyLogs))
	}
	if !strings.Contains(strings.Join(lines(), "\n"), "丢弃上次没提交的迁入 | 账户="+x) {
		t.Fatalf("日志 %v", lines())
	}
	if report := b.proxy.takeClusterPortReport(); report.Counts[20001] != 0 {
		t.Fatalf("端口计数不应再算它：%+v", report)
	}
	b.proxy.setClusterPorts([]int{})
	if hasLogContaining(b.proxyLogs, "本机不再拥有的端口上还有固定分配的账户") {
		t.Fatalf("端口收回时不应再有它的固定条目：%v", serviceLogMessages(b.proxyLogs))
	}
}

// TestPruneClusterDirs 清理保留期已过的迁出与认领移走的目录、校验留下的临时目录与过期的 detached 记录，没过期的保留；账户目录里跨设备
// 移动留下的隐藏目录不论时间都删掉
func TestPruneClusterDirs(t *testing.T) {
	kernel := newTestKernel(t)
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	paths := map[string]time.Time{
		filepath.Join(kernel.dir, clusterDetachedDir, "old@example.com.2"): old,
		filepath.Join(kernel.dir, clusterDetachedDir, "new@example.com.2"): now,
		filepath.Join(kernel.dir, clusterStaleDir, "old@example.com.1"):    old,
		filepath.Join(kernel.dir, clusterStaleDir, "new@example.com.0"):    now,
		filepath.Join(kernel.dir, ".tmp-old@example.com-1"):                old,
	}
	for path, at := range paths {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	setEpochs(t, kernel, map[string]cluster.EpochEntry{
		"old@example.com": {Epoch: 2, State: cluster.EpochDetached, At: old},
		"new@example.com": {Epoch: 2, State: cluster.EpochDetached, At: now},
		"run@example.com": {Epoch: 1, State: cluster.EpochActive, At: old},
	})
	// 账户目录里跨设备移动留下的隐藏目录（删除中途被打断的原目录）不论时间都删掉；别的点开头的目录不动
	movedAside := filepath.Join(kernel.authRoot, cluster.MovedAsidePrefix+"x@example.com-0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(movedAside, "camoufox-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(kernel.authRoot, clusterStagingDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := pruneClusterDirs(kernel, now, 0); err != nil {
		t.Fatal(err)
	}
	for path, at := range paths {
		if exists := pathExists(t, path); exists != at.Equal(now) {
			t.Fatalf("%s 存在=%v", filepath.Base(path), exists)
		}
	}
	if pathExists(t, movedAside) || !pathExists(t, filepath.Join(kernel.authRoot, clusterStagingDir)) {
		t.Fatal("跨设备移动留下的隐藏目录应删掉，暂存目录不动")
	}
	epochs := kernel.epochs.Snapshot()
	if _, ok := epochs["old@example.com"]; ok || len(epochs) != 2 {
		t.Fatalf("过期的 detached 记录应删掉，active 与没过期的保留：%v", epochs)
	}
}

// TestDropAuthFileStamp 迁入时删掉认证文件状态记录里同 ID 的条目：文件不存在时什么也不做；别的账户与保存时刻原样；读不出或版本不符时不动
func TestDropAuthFileStamp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, authFileStampsName)
	if err := dropAuthFileStamp(path, "a@example.com"); err != nil || pathExists(t, path) {
		t.Fatalf("文件不存在时不应建出来：%v", err)
	}
	savedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	data, _ := json.Marshal(authFileStampsFile{Version: authFileStampsVersion, SavedAt: savedAt, Accounts: map[string]authFileStamp{
		"a@example.com": {ModTime: 1, Size: 2, Digest: "d"}, "b@example.com": {ModTime: 3, Size: 4, Digest: "e"},
	}})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dropAuthFileStamp(path, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	var file authFileStampsFile
	if raw, err := os.ReadFile(path); err != nil || json.Unmarshal(raw, &file) != nil {
		t.Fatal(err)
	}
	if _, ok := file.Accounts["a@example.com"]; ok || file.Accounts["b@example.com"].Size != 4 || !file.SavedAt.Equal(savedAt) {
		t.Fatalf("记录 %+v", file)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("权限 %v %v", info.Mode().Perm(), err)
	}
	if err := os.WriteFile(path, []byte(`{"version":9,"accounts":{"b@example.com":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dropAuthFileStamp(path, "b@example.com"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), `"version":9`) {
		t.Fatal("版本不符的记录不应改")
	}
}

// TestParseClusterSlot 解析 <账户 ID>.<epoch>：账户 ID 里可以有点，epoch 为大于 0 的十进制数
func TestParseClusterSlot(t *testing.T) {
	if id, epoch, ok := parseClusterSlot("first.last@example.com.12"); !ok || id != "first.last@example.com" || epoch != 12 {
		t.Fatalf("%q %d %v", id, epoch, ok)
	}
	for _, name := range []string{"a@example.com", "a@example.com.", ".5", "a@example.com.0", "a@example.com.+1", "a@example.com.x", ".tmp-a.1"} {
		if _, _, ok := parseClusterSlot(name); ok {
			t.Fatalf("%q 不应解析成功", name)
		}
	}
}

// attachCatalogFake 为记下调用方式的假目录服务：管理操作的同步（RefreshAccountModels：不看调度状态、成功时清账户的全局冷却）与后台同步
// （TryRefreshAccountModels）分开记；都返回一个测试模型、写进账户池（不联网）
type attachCatalogFake struct {
	pool             *aistudio.AccountPool
	mu               sync.Mutex
	refreshed, tried []string
}

func (catalog *attachCatalogFake) models(accountID string) ([]aistudio.Model, error) {
	models := []aistudio.Model{{
		ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true},
	}}
	return models, catalog.pool.SetCatalog(accountID, aistudio.BenefitTierFree, models)
}

func (catalog *attachCatalogFake) RefreshAccountModels(_ context.Context, accountID string) ([]aistudio.Model, error) {
	catalog.mu.Lock()
	catalog.refreshed = append(catalog.refreshed, accountID)
	catalog.mu.Unlock()
	return catalog.models(accountID)
}

func (catalog *attachCatalogFake) TryRefreshAccountModels(_ context.Context, accountID string) ([]aistudio.Model, bool, error) {
	catalog.mu.Lock()
	catalog.tried = append(catalog.tried, accountID)
	catalog.mu.Unlock()
	models, err := catalog.models(accountID)
	return models, false, err
}

func (catalog *attachCatalogFake) CachedModels() []aistudio.Model { return nil }

func (catalog *attachCatalogFake) calls() (refreshed, tried []string) {
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	return slices.Clone(catalog.refreshed), slices.Clone(catalog.tried)
}

// TestClusterAttachCatalogFollowsStartupRules 迁入的账户的模型目录同步按启动的同一规则排进后台（迁入等于一次原地重启），不立即走管理操作的
// 同步：包里没有目录的健康账户按缺失排进后台、由后台同步（不清全局冷却）补上；带着目录的不按缺失排；需要重新登录（浏览器停在登录页）的
// 不排，记录与保持原样（原先迁入后立即同步，目录同步的 401 把它改写成接口证据的停放疑似、撤下保持）；组织停用的只排长间隔复查，迁入时不向
// 上游发请求
func TestClusterAttachCatalogFollowsStartupRules(t *testing.T) {
	isolateDisableNotes(t)
	const bare, cached, login, org = "bare@example.com", "cached@example.com", "login@example.com", "org@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, bare, cached, login, org)
	now := time.Now()
	a.admin.catalogCache().put(cached, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
	a.admin.service.authRequired.accounts[login] = &authRequiredEntry{
		Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Identity: a.identity(login),
		FirstAt: now, At: now, Count: 1, ReviewAt: now.Add(time.Hour),
	}
	a.admin.service.orgDisabled.record(org, "启动", "app is disabled", a.identity(org), aistudio.RestrictionOrgDisabled, now)
	bundles := detachForTest(t, a, 1, []int{20001}, bare, cached, login, org)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	fake := &attachCatalogFake{pool: b.admin.pool}
	b.admin.service.catalog = fake
	outcome, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	if err != nil || len(outcome.Attached) != 4 {
		t.Fatalf("迁入 %+v %v", outcome, err)
	}
	time.Sleep(100 * time.Millisecond)
	if refreshed, tried := fake.calls(); len(refreshed)+len(tried) != 0 {
		t.Fatalf("迁入时不应立即同步目录：管理操作 %v，后台 %v", refreshed, tried)
	}
	syncer := b.admin.service.catalogSync
	task := func(accountID string) (catalogTask, bool) {
		syncer.mu.Lock()
		defer syncer.mu.Unlock()
		if task := syncer.tasks[accountID]; task != nil {
			return *task, true
		}
		return catalogTask{}, false
	}
	if got, ok := task(bare); !ok || got.priority != catalogPriorityMissing || got.due.After(time.Now()) {
		t.Fatalf("没有目录的健康账户应按缺失排进后台、立即到期：%+v %v", got, ok)
	}
	if got, ok := task(cached); ok && got.priority == catalogPriorityMissing {
		t.Fatalf("带着目录迁入的不按缺失排：%+v", got)
	}
	if got, ok := task(login); ok {
		t.Fatalf("需要重新登录的不排同步：%+v", got)
	}
	if got, ok := task(org); !ok || got.priority != catalogPriorityOrgRecheck || !got.due.After(time.Now().Add(time.Hour)) {
		t.Fatalf("组织停用的只排长间隔复查：%+v %v", got, ok)
	}

	// 后台调度器照常运行：没有目录的健康账户由后台同步补上，需要重新登录的记录与保持原样
	syncer.tick = 5 * time.Millisecond
	syncer.interval, syncer.fillInterval = time.Nanosecond, time.Nanosecond
	syncer.random = func() float64 { return 0.5 }
	ctx, cancel := context.WithCancel(context.Background())
	_, _, done := syncer.start(ctx)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("调度器 5 秒内没有退出")
		}
	})
	waitFor(t, "没有目录的账户由后台同步补上", func() bool { return len(testStatus(t, b.admin.pool, bare).Models) > 0 })
	time.Sleep(100 * time.Millisecond)
	refreshed, tried := fake.calls()
	if len(refreshed) != 0 || !slices.Contains(tried, bare) || slices.Contains(tried, login) || slices.Contains(tried, org) {
		t.Fatalf("只应由后台同步没有目录的健康账户：管理操作 %v，后台 %v", refreshed, tried)
	}
	if entry, _ := b.admin.service.authRequired.entryOf(login); entry.Kind != authKindLogin || entry.Basis != authBasisLoginPage || entry.Count != 1 {
		t.Fatalf("需要重新登录的记录应原样：%+v", entry)
	}
	if status := testStatus(t, b.admin.pool, login); status.State != aistudio.AccountAuthRequired {
		t.Fatalf("需要重新登录应挂着保持：%+v", status)
	}
	if status := testStatus(t, b.admin.pool, org); status.State != aistudio.AccountOrgDisabled {
		t.Fatalf("组织停用应保持：%+v", status)
	}
}

// copyAccountFiles 把账户目录里的普通文件复制到 target（模拟跨设备迁出复制到位、原目录还没移开时被强杀留下的副本）
func copyAccountFiles(t *testing.T, source, target string) {
	t.Helper()
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(source, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestClusterDetachReplayAfterInterruptedCopy 跨设备迁出复制到位、原目录还没移开时被强杀：重启后账户照常载入（epoch 表仍是 active），
// 迁出目录里留着同一 epoch 的 dir 与复制用的临时目录。同一 epoch 重放时本机目录是权威副本：删掉留下的、重新移过去，不再每次都因
// 目标已存在失败；写一行警告
func TestClusterDetachReplayAfterInterruptedCopy(t *testing.T) {
	isolateDisableNotes(t)
	const x = "interrupted-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	setEpochs(t, a.kernel, map[string]cluster.EpochEntry{x: {Epoch: 1, State: cluster.EpochActive}})
	slot := a.kernel.detachedSlot(x, 2)
	copyAccountFiles(t, filepath.Join(a.root, x), filepath.Join(slot, clusterMovedDir))
	if err := os.WriteFile(filepath.Join(slot, clusterMovedDir, "stale-marker"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(slot, ".tmp-"+clusterMovedDir+"-123"), 0o700); err != nil {
		t.Fatal(err)
	}
	if a.kernel.AdmitStartup(x) != entryAllow || !a.inPool(x) {
		t.Fatal("强杀后重启：epoch 表仍是 active，账户照常载入")
	}
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-b"})
	if err != nil || len(outcome.Detached) != 1 || len(outcome.Failed) != 0 {
		t.Fatalf("同一 epoch 重放应成功：%+v %v", outcome, err)
	}
	if a.inPool(x) || pathExists(t, filepath.Join(a.root, x)) {
		t.Fatal("账户应移出号池、目录移走")
	}
	if pathExists(t, filepath.Join(slot, clusterMovedDir, "stale-marker")) || pathExists(t, filepath.Join(slot, ".tmp-"+clusterMovedDir+"-123")) ||
		!clusterAccountComplete(filepath.Join(slot, clusterMovedDir)) {
		t.Fatal("上次留下的应删掉，换成这次移过去的账户目录")
	}
	if entry, _ := a.kernel.epochs.Get(x); entry.State != cluster.EpochDetached || entry.Epoch != 2 {
		t.Fatalf("epoch 表 %+v", entry)
	}
	if !hasLogContaining(a.admin.requests, "账户迁出有警告 | 账户="+x, "上次中断留下的目录") {
		t.Fatalf("应写一行警告：%v", serviceLogMessages(a.admin.requests))
	}
}

// pendingClusterNode 建两台机器，把 x 从 n-a 迁到 n-b（epoch 3），在 n-b 上注入载入失败：x 留在 pending（目录已到位、不在账户池、epoch 表
// active/3）。n-b 设了入口守卫；x 在 n-a 上记过一次 403（随包迁入）
func pendingClusterNode(t *testing.T, x string) *clusterTestNode {
	t.Helper()
	isolateDisableNotes(t)
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	a.admin.catalogCache().put(x, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, time.Now())
	bundles := detachForTest(t, a, 3, []int{20001}, x)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	b.admin.setClusterGate(b.kernel)
	setClusterTestHook(t, func(step string) error {
		if step == "attach-load" {
			return errors.New("注入的载入失败")
		}
		return nil
	})
	outcome, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 3, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	clusterTestHook.Store(nil)
	if err != nil || !slices.Equal(outcome.Pending, []string{x}) {
		t.Fatalf("迁入应进入 pending：%+v %v", outcome, err)
	}
	return b
}

// TestClusterDetachUnloaded 号池里没有、本机却还拥有（epoch 表 active、账户目录还在）的账户迁出：迁入后载入失败、等目录扫描补完的按号池外
// 迁出（包里带着本机的登记，目录移进迁出目录、epoch 表记 detached、迁入中的记录与固定条目清掉，之后扫描不会再载入），不报不存在；目录不完整
// 的移进 stale、删掉 active 记录后报告不存在（文件补齐后扫描只会暂存）；目录也没有的报告不存在、删掉 active 记录
func TestClusterDetachUnloaded(t *testing.T) {
	const x = "unloaded-x@example.com"
	b := pendingClusterNode(t, x)
	ctx := context.Background()
	outcome, err := b.admin.detachAccounts(ctx, b.kernel, detachSpec{Epoch: 4, IDs: []string{x}, Target: "n-c"})
	if err != nil || len(outcome.Detached) != 1 || len(outcome.Missing)+len(outcome.Failed) != 0 {
		t.Fatalf("没有载入的账户应按号池外迁出：%+v %v", outcome, err)
	}
	if pathExists(t, filepath.Join(b.root, x)) || !clusterAccountComplete(filepath.Join(b.kernel.detachedSlot(x, 4), clusterMovedDir)) {
		t.Fatal("账户目录应移进迁出目录")
	}
	if entry, _ := b.kernel.epochs.Get(x); entry.State != cluster.EpochDetached || entry.Epoch != 4 || entry.SHA256 != outcome.Detached[0].SHA256 {
		t.Fatalf("epoch 表 %+v", entry)
	}
	if _, attaching := b.kernel.attaching.Load(x); attaching || b.fixedTable()[x] != 0 {
		t.Fatal("迁入中的记录与固定条目应清掉")
	}
	if _, listed := b.admin.service.permissionDenied.identityOf(x); listed {
		t.Fatal("随包走的登记应删掉")
	}
	if _, registries := bundleFile(t, outcome.Detached[0], "account.json"); !strings.Contains(string(registries.PermissionDenied), "denied") ||
		registries.Egress == nil {
		t.Fatalf("包里应带着本机的登记与出口状态：%+v", registries)
	}
	if logCount(b.admin.requests, "账户已迁出 | 账户="+x+" | 目标=n-c | 账户没有载入（号池外迁出）") != 1 {
		t.Fatalf("应写“账户已迁出”：%v", serviceLogMessages(b.admin.requests))
	}
	newTestWatcher(b.admin).scan(ctx)
	if b.inPool(x) {
		t.Fatal("迁出之后扫描不应再载入")
	}
	if replay, _ := b.admin.detachAccounts(ctx, b.kernel, detachSpec{Epoch: 4, IDs: []string{x}, Target: "n-c"}); len(replay.Detached) != 1 ||
		replay.Detached[0].SHA256 != outcome.Detached[0].SHA256 {
		t.Fatalf("同一 epoch 重放返回同一个包：%+v", replay)
	}

	// 目录不完整（缺认证文件）：移进 stale、删掉 active 记录，报告不存在；之后文件补齐也只会被暂存
	const y = "partial-y@example.com"
	writeEnableTestAccount(t, b.root, y, true)
	if err := os.Remove(aistudio.StorageStatePath(filepath.Join(b.root, y))); err != nil {
		t.Fatal(err)
	}
	setEpochs(t, b.kernel, map[string]cluster.EpochEntry{y: {Epoch: 2, State: cluster.EpochActive}, "gone@example.com": {Epoch: 2, State: cluster.EpochActive}})
	outcome, err = b.admin.detachAccounts(ctx, b.kernel, detachSpec{Epoch: 5, IDs: []string{y, "gone@example.com"}, Target: "n-c"})
	if err != nil || !slices.Equal(outcome.Missing, []string{"gone@example.com", y}) || len(outcome.Detached)+len(outcome.Failed) != 0 {
		t.Fatalf("不完整与不在的报告不存在：%+v %v", outcome, err)
	}
	if pathExists(t, filepath.Join(b.root, y)) || !pathExists(t, filepath.Join(b.kernel.dir, clusterStaleDir, y+".2")) {
		t.Fatal("不完整的目录应移进 stale")
	}
	for _, accountID := range []string{y, "gone@example.com"} {
		if _, ok := b.kernel.epochs.Get(accountID); ok {
			t.Fatalf("%s 的 active 记录应删掉", accountID)
		}
	}
	writeEnableTestAccount(t, b.root, y, true)
	ageAccountFiles(t, filepath.Join(b.root, y), 10*time.Second)
	newTestWatcher(b.admin).scan(ctx)
	if b.inPool(y) || pathExists(t, filepath.Join(b.root, y)) {
		t.Fatal("报告不存在之后同名目录再出现只会被暂存")
	}
}

// TestClusterDetachRecoverCleanup 强杀落在“目录已移进迁出目录、清理之前”：重启后同一 epoch 重放按落盘的包补记，并补做迁出的清理（固定条目
// 释放、手动停用原因与各登记表的条目删掉），写一行补记的日志
func TestClusterDetachRecoverCleanup(t *testing.T) {
	notes := isolateDisableNotes(t)
	const x = "recover-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	notes.notes[x] = disableNote{Reason: "通过管理页或管理接口停用", At: time.Now()}
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	account, err := a.admin.pool.Account(x)
	if err != nil {
		t.Fatal(err)
	}
	// 磁盘与内存状态同强杀在移走目录之后：包已落盘、目录已移走，登记、固定条目与停用原因都还在，账户不在号池
	if err := a.admin.packAccount(a.kernel, detachSpec{Epoch: 2, Target: "n-b"}, &detachJob{accountID: x}, account, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.admin.pool.Remove(x, func(*aistudio.Account) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if a.fixedTable()[x] == 0 || !notes.manual(x) {
		t.Fatal("前提：清理之前固定条目与停用原因都在")
	}
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-b"})
	if err != nil || len(outcome.Detached) != 1 {
		t.Fatalf("重放应按落盘的包补记：%+v %v", outcome, err)
	}
	if entry, _ := a.kernel.epochs.Get(x); entry.State != cluster.EpochDetached || entry.Epoch != 2 {
		t.Fatalf("epoch 表 %+v", entry)
	}
	if a.fixedTable()[x] != 0 || notes.manual(x) {
		t.Fatalf("应补做清理：固定表 %v 手动停用 %v", a.fixedTable(), notes.manual(x))
	}
	if _, listed := a.admin.service.permissionDenied.identityOf(x); listed {
		t.Fatal("登记应删掉")
	}
	if countSourceLogs(a.proxyLogs, x, "IP 池固定分配已释放", "原因=账户已迁出") != 1 ||
		!hasLogContaining(a.admin.requests, "账户已迁出（按迁出目录里落盘的包补记，补做清理） | 账户="+x) {
		t.Fatalf("应写释放与补记的日志：%v %v", serviceLogMessages(a.proxyLogs), serviceLogMessages(a.admin.requests))
	}
}

// TestClusterDetachRecoverReasons 补记迁出（强杀落在移走目录之后）失败时按原因报：落盘的包坏了报 bundle；写 epoch 表失败报 epochs（不是
// bundle：包完好，同一 epoch 再重放即可补记），之后照常补记
func TestClusterDetachRecoverReasons(t *testing.T) {
	isolateDisableNotes(t)
	const x = "recover-reason-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	account, err := a.admin.pool.Account(x)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.admin.packAccount(a.kernel, detachSpec{Epoch: 2, Target: "n-b"}, &detachJob{accountID: x}, account, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.admin.pool.Remove(x, func(*aistudio.Account) error { return nil }); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	replay := func() detachOutcome {
		t.Helper()
		outcome, err := a.admin.detachAccounts(ctx, a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-b"})
		if err != nil {
			t.Fatal(err)
		}
		return outcome
	}
	bundlePath := filepath.Join(a.kernel.detachedSlot(x, 2), clusterBundleFile)
	original, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundlePath, []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	if outcome := replay(); len(outcome.Failed) != 1 || outcome.Failed[0].Reason != detachFailBundle {
		t.Fatalf("包坏了应报 bundle：%+v", outcome)
	}
	if err := os.WriteFile(bundlePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	// epoch 表的位置被一个目录占着：原子写的改名必然失败
	epochsPath := filepath.Join(a.kernel.dir, clusterEpochsFile)
	if err := os.Remove(epochsPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(epochsPath, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	if outcome := replay(); len(outcome.Failed) != 1 || outcome.Failed[0].Reason != detachFailEpochs {
		t.Fatalf("写 epoch 表失败应报 epochs：%+v", outcome)
	}
	if err := os.RemoveAll(epochsPath); err != nil {
		t.Fatal(err)
	}
	if outcome := replay(); len(outcome.Detached) != 1 || len(outcome.Failed) != 0 {
		t.Fatalf("之后照常补记：%+v", outcome)
	}
	if entry, _ := a.kernel.epochs.Get(x); entry.State != cluster.EpochDetached || entry.Epoch != 2 {
		t.Fatalf("epoch 表 %+v", entry)
	}
}

// TestClusterStalePendingRecord 迁入后载入失败（pending）之后被认领对账移走：迁入中的记录随之删掉，同名目录再出现时扫描守卫按此刻的
// epoch 表移进暂存（原先一直判按迁入补完、补完又一直不载入，目录停在账户目录里）；epoch 表被直接改掉时补完也删掉过时的记录
func TestClusterStalePendingRecord(t *testing.T) {
	const x = "stale-pending-x@example.com"
	b := pendingClusterNode(t, x)
	ctx := context.Background()
	if b.fixedTable()[x] != 20001 {
		t.Fatal("前提：pending 的账户在固定表里")
	}
	result, err := reconcileAssignment(b.kernel, b.proxy, map[string]uint64{}, time.Now(), nil)
	if err != nil || !slices.Equal(result.Staled, []string{x}) {
		t.Fatalf("对账 %+v %v", result, err)
	}
	if b.fixedTable()[x] != 0 || countSourceLogs(b.proxyLogs, x, "IP 池固定分配已释放", "原因=认领时移走") != 1 {
		t.Fatalf("认领时移走的账户应释放固定条目：%v %v", b.fixedTable(), serviceLogMessages(b.proxyLogs))
	}
	if _, attaching := b.kernel.attaching.Load(x); attaching {
		t.Fatal("移走之后迁入中的记录应删掉")
	}
	entries, err := os.ReadDir(filepath.Join(b.kernel.dir, clusterStaleDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("stale %v %v", entries, err)
	}
	if err := os.Rename(filepath.Join(b.kernel.dir, clusterStaleDir, entries[0].Name()), filepath.Join(b.root, x)); err != nil {
		t.Fatal(err)
	}
	ageAccountFiles(t, filepath.Join(b.root, x), 10*time.Second)
	if decision := b.kernel.AdmitScan(x); decision != entryStage {
		t.Fatalf("扫描守卫应按此刻的 epoch 表判暂存：%v", decision)
	}
	newTestWatcher(b.admin).scan(ctx)
	if b.inPool(x) || pathExists(t, filepath.Join(b.root, x)) {
		t.Fatal("同名目录再出现应被暂存，不载入")
	}

	// epoch 表在判定之后被改掉：补完删掉过时的记录、不载入
	const y = "stale-pending-y@example.com"
	c := pendingClusterNode(t, y)
	if err := c.kernel.epochs.Apply(map[string]*cluster.EpochEntry{y: nil}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, attaching := c.kernel.attaching.Load(y); !attaching || c.kernel.AdmitScan(y) != entryStage {
		t.Fatal("迁入中的记录还在、epoch 表已不是 active：扫描守卫按此刻的 epoch 表判暂存")
	}
	if loaded, err := c.admin.completeAttach(ctx, c.kernel, y, filepath.Join(c.root, y)); loaded || err != nil {
		t.Fatalf("epoch 表不是 active 时不补完：%v %v", loaded, err)
	}
	if _, attaching := c.kernel.attaching.Load(y); attaching || c.kernel.AdmitScan(y) != entryStage {
		t.Fatal("过时的迁入中记录应删掉，之后按暂存判定")
	}
}

// TestClusterAttachSyncsBeforeCommit 迁入在提交（epoch 表记 active）之前同步迁入目录、账户目录与 IP 池记录所在的目录（原先只 fsync 了文件：
// 账户目录在单独的卷上时，掉电后 epoch 表已提交、迁入目录与登记表却可能回到迁入之前）；同步失败时不提交，整批按本机写入失败拒绝（磁盘满为
// disk_full），登记、迁入目录与端口都撤回
func TestClusterAttachSyncsBeforeCommit(t *testing.T) {
	isolateDisableNotes(t)
	const x, y = "sync-x@example.com", "sync-y@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x, y)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	bundles := detachForTest(t, a, 1, []int{20001}, x, y)
	var mu sync.Mutex
	var events []string
	var failSync error
	original := clusterSyncDir
	clusterSyncDir = func(path string) error {
		mu.Lock()
		events = append(events, "sync "+path)
		fail := failSync
		mu.Unlock()
		if fail != nil {
			return fail
		}
		return original(path)
	}
	t.Cleanup(func() { clusterSyncDir = original })
	setClusterTestHook(t, func(step string) error {
		if step == "attach-epochs" {
			mu.Lock()
			events = append(events, step)
			mu.Unlock()
		}
		return nil
	})

	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	outcome, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	if err != nil || len(outcome.Attached) != 2 {
		t.Fatalf("迁入 %+v %v", outcome, err)
	}
	mu.Lock()
	recorded := slices.Clone(events)
	mu.Unlock()
	commit := slices.Index(recorded, "attach-epochs")
	if commit < 0 || slices.Index(recorded[commit+1:], "attach-epochs") >= 0 {
		t.Fatalf("整批只提交一次：%v", recorded)
	}
	expected := append([]string{b.kernel.incomingRoot(), b.root}, b.proxy.storageDirs()...)
	if len(expected) != 3 {
		t.Fatalf("IP 池记录所在的目录：%v", b.proxy.storageDirs())
	}
	for _, directory := range expected {
		if index := slices.Index(recorded, "sync "+directory); index < 0 || index > commit {
			t.Fatalf("提交之前应同步 %s：%v", directory, recorded)
		}
	}

	// 同步失败（磁盘满）：不提交，整批拒绝、撤回
	isolateDisableNotes(t)
	c := newClusterTestNode(t, "n-c", []int{})
	mu.Lock()
	events, failSync = nil, fmt.Errorf("同步目录: %w", syscall.ENOSPC)
	mu.Unlock()
	outcome, err = c.admin.attachAccounts(context.Background(), c.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	mu.Lock()
	failSync = nil
	committed := slices.Contains(events, "attach-epochs")
	mu.Unlock()
	if err != nil || len(outcome.Rejected) != 2 || outcome.Rejected[0].Reason != attachDiskFull || outcome.Rejected[1].Reason != attachDiskFull || committed {
		t.Fatalf("同步失败应不提交、按磁盘满拒绝：%+v %v 提交=%v", outcome, err, committed)
	}
	for _, accountID := range []string{x, y} {
		if _, ok := c.kernel.epochs.Get(accountID); ok || c.inPool(accountID) || pathExists(t, filepath.Join(c.root, accountID)) || c.fixedTable()[accountID] != 0 {
			t.Fatalf("%s 不应提交、不应载入、不应留下固定条目", accountID)
		}
	}
	if _, listed := c.admin.service.permissionDenied.identityOf(x); listed || !incomingEmpty(t, c) {
		t.Fatal("登记与迁入目录应撤回")
	}
	if report := c.proxy.takeClusterPortReport(); len(report.Owned) != 0 {
		t.Fatalf("端口应撤回：%+v", report)
	}
}

// TestClusterPendingKeepsQueueState 迁入后载入失败（pending）的账户：在源端队列里的排队状态（这里是换了认证文件后待验证）立即写进处理记录
// 文件（重启后按它恢复进队列），今日发送数在导入时就并回账户池；之后号池外迁出的包里照样带着这两项（原先只在内存里等载入成功时才施加，
// 号池外迁出与重启都会丢）
func TestClusterPendingKeepsQueueState(t *testing.T) {
	// 今日发送数按太平洋时间额度日计：在气泡里跑，额度日不随墙钟跨零点（见 requireBubbleQuotaDay）
	synctest.Test(t, func(t *testing.T) {
		isolateDisableNotes(t)
		const x = "pending-queue-x@example.com"
		a := newClusterTestNode(t, "n-a", []int{20001}, x)
		reauthAt := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		a.admin.onboard.pending[x] = &onboardPending{queuedAt: time.Now(), reauthAt: reauthAt}
		day := a.admin.pool.QuotaDayUsage().DayKey
		a.admin.pool.SeedQuotaDayUsage(day, map[string]uint32{x: 7})
		bundles := detachForTest(t, a, 1, []int{20001}, x)
		isolateDisableNotes(t)
		b := newClusterTestNode(t, "n-b", []int{})
		setClusterTestHook(t, func(step string) error {
			if step == "attach-load" {
				return errors.New("注入的载入失败")
			}
			return nil
		})
		// 气泡结束前取消：重启后的处理记录器建的运行日志协程随之退出
		ctx := t.Context()
		outcome, err := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 1, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
		clusterTestHook.Store(nil)
		if err != nil || !slices.Equal(outcome.Pending, []string{x}) {
			t.Fatalf("迁入应进入 pending：%+v %v", outcome, err)
		}
		var saved onboardFile
		data, err := os.ReadFile(filepath.Join(b.root, onboardingFileName))
		if err == nil {
			err = json.Unmarshal(data, &saved)
		}
		if err != nil || !saved.Reauth[x].Equal(reauthAt) {
			t.Fatalf("排队状态应写进处理记录文件：%+v %v", saved.Reauth, err)
		}
		if len(b.admin.onboard.pending) != 0 {
			t.Fatal("还没进账户池，不放进队列")
		}
		if count := b.admin.pool.QuotaDayUsage().Counts[x]; count != 7 {
			t.Fatalf("今日发送数应在导入时并回：%d", count)
		}

		// 重启：账户这次载入成功，按文件里的排队状态恢复进队列（与源端一样是换了认证文件后待验证）
		accounts, failures := aistudio.NewAccountStore(b.root).LoadTolerant()
		if len(failures) != 0 || len(accounts) != 1 {
			t.Fatalf("重新载入 %v %v", accounts, failures)
		}
		restartedPool := aistudio.NewAccountPool(accounts, 2)
		t.Cleanup(restartedPool.WaitBackground)
		restarted := newAccountOnboarder(&runtimeAdmin{pool: restartedPool, requests: newRequestRegistry(ctx)}, b.root)
		if item := restarted.pending[x]; item == nil || !item.reauthAt.Equal(reauthAt) {
			t.Fatalf("重启后应按文件恢复进队列：%+v", item)
		}

		// 号池外迁出：包里带着排队状态与今日发送数
		detached, err := b.admin.detachAccounts(ctx, b.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-c"})
		if err != nil || len(detached.Detached) != 1 {
			t.Fatalf("号池外迁出 %+v %v", detached, err)
		}
		_, registries := bundleFile(t, detached.Detached[0], "account.json")
		var queued onboardBundleEntry
		if err := json.Unmarshal(registries.Onboarding, &queued); err != nil || !queued.Pending || !queued.ReauthAt.Equal(reauthAt) {
			t.Fatalf("包里应带着排队状态：%s %v", registries.Onboarding, err)
		}
		var quota quotaUsageBundleEntry
		if err := json.Unmarshal(registries.QuotaUsage, &quota); err != nil || quota.Count != 7 {
			t.Fatalf("包里应带着今日发送数：%s %v", registries.QuotaUsage, err)
		}
		if _, held := b.admin.onboard.imported[x]; held {
			t.Fatal("迁出之后排队状态应清掉")
		}
	})
}

// TestClusterAttachRequiredWriteFailure 迁入时必须落盘的登记（这里是 403 记录）写不进去：撤销已导入的、在写 epoch 表与改名之前按本机写入
// 失败拒绝（internal，不是 bad_bundle），账户目录不到位、迁入目录不留东西、端口撤回；错误文案不带服务器上的绝对路径
func TestClusterAttachRequiredWriteFailure(t *testing.T) {
	isolateDisableNotes(t)
	const x = "write-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), time.Now())
	bundles := detachForTest(t, a, 2, []int{20001}, x)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	// 403 记录文件的位置被一个目录占着：原子写的改名必然失败
	if err := os.MkdirAll(b.admin.service.permissionDenied.path, 0o700); err != nil {
		t.Fatal(err)
	}
	outcome, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 2, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	if err != nil || len(outcome.Rejected) != 1 || outcome.Rejected[0].Reason != attachInternal || len(outcome.Attached)+len(outcome.Pending) != 0 {
		t.Fatalf("应按本机写入失败拒绝：%+v %v", outcome, err)
	}
	if text := outcome.Rejected[0].Error; strings.Contains(text, b.dir) || !strings.Contains(text, "permission_denied") {
		t.Fatalf("错误文案不应带绝对路径：%s", text)
	}
	if _, ok := b.kernel.epochs.Get(x); ok || pathExists(t, filepath.Join(b.root, x)) || b.inPool(x) || !incomingEmpty(t, b) {
		t.Fatal("拒绝时不写 epoch 表、不改名、不载入、不留迁入目录")
	}
	if _, listed := b.admin.service.permissionDenied.identityOf(x); listed || b.fixedTable()[x] != 0 {
		t.Fatal("已导入的登记应撤销")
	}
	if report := b.proxy.takeClusterPortReport(); len(report.Owned) != 0 {
		t.Fatalf("端口应撤回：%+v", report)
	}
}

// TestClusterMoveNotDurable 改名已经完成、之后同步目录失败（*cluster.MovedError）：迁出按已迁出继续（账户移出号池、记 detached，写一行
// 警告）、迁入按已改名到位继续（载入、写一行 WARN），都不当成没有移动去回滚
func TestClusterMoveNotDurable(t *testing.T) {
	isolateDisableNotes(t)
	const x = "durable-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	a.admin.catalogCache().put(x, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, time.Now())
	notDurable := func(step string, err error) error {
		if err == nil && (step == "detach-move" || step == "attach-move") {
			return &cluster.MovedError{Err: fmt.Errorf("%w: 模拟的同步失败", cluster.ErrNotDurable)}
		}
		return err
	}
	clusterResultTestHook.Store(&notDurable)
	t.Cleanup(func() { clusterResultTestHook.Store(nil) })
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, ReleasePorts: []int{20001}, Target: "n-b"})
	if err != nil || len(outcome.Detached) != 1 || a.inPool(x) {
		t.Fatalf("迁出应按已迁出继续：%+v %v", outcome, err)
	}
	if !hasLogContaining(a.admin.requests, "账户迁出有警告 | 账户="+x, "收尾没有完成", "模拟的同步失败") {
		t.Fatalf("应写一行警告：%v", serviceLogMessages(a.admin.requests))
	}
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	attached, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{
		Epoch: 2, AcquirePorts: []int{20001}, Source: "n-a",
		Bundles: map[string]attachBundle{x: {Path: outcome.Detached[0].Bundle, SHA256: outcome.Detached[0].SHA256}},
	})
	if err != nil || !slices.Equal(attached.Attached, []string{x}) || !b.inPool(x) {
		t.Fatalf("迁入应按已改名到位继续：%+v %v", attached, err)
	}
	if entry, _ := b.kernel.epochs.Get(x); entry.State != cluster.EpochActive || entry.Epoch != 2 {
		t.Fatalf("epoch 表 %+v", entry)
	}
	if !hasLogContaining(b.admin.requests, "账户已迁入账户目录，收尾没有完成 | 账户="+x) {
		t.Fatalf("应写一行 WARN：%v", serviceLogMessages(b.admin.requests))
	}
}

// TestClusterForbiddenLevelsRoundTrip A→B→A 往返时 403 档位以包为准：A 迁出时清掉内存里的档位与连续 403 计数；B 上验证通过清掉了档位，
// 迁回 A 后从第 1 档重新计，不沿用迁出前的旧档位（原先 A 的 forbiddenTracker 留着第 3 档，迁回后第一次 403 直接升到第 4 档）
func TestClusterForbiddenLevelsRoundTrip(t *testing.T) {
	isolateDisableNotes(t)
	const x = "levels-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	now := time.Now()
	a.admin.catalogCache().put(x, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
	a.admin.service.permissionDenied.record(x, testRuntimeModel, clusterTestChannel, "denied", a.identity(x), now)
	a.admin.service.permissionDenied.setLevel(x, testRuntimeModel, clusterTestChannel, 3, now, now.Add(time.Hour))
	scope := aistudio.ChannelCooldownScope(clusterTestChannel, testRuntimeModel)
	a.admin.service.forbidden.seed(x, scope, 3, now, now.Add(time.Hour))
	a.admin.service.forbidden.record(x, testRuntimeModel, now)
	tracked := func(node *clusterTestNode) (int, bool) {
		node.admin.service.forbidden.mu.Lock()
		defer node.admin.service.forbidden.mu.Unlock()
		strike, has := node.admin.service.forbidden.models[forbiddenModelKey{accountID: x, scope: scope}]
		return strike.level, has || len(node.admin.service.forbidden.events[x]) > 0
	}
	bundles := detachForTest(t, a, 2, []int{20001}, x)
	if _, has := tracked(a); has {
		t.Fatal("迁出后源端内存里的档位与连续 403 计数应清掉")
	}
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	ctx := context.Background()
	if outcome, err := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 2, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles}); err != nil ||
		len(outcome.Attached) != 1 {
		t.Fatalf("迁入 B %+v %v", outcome, err)
	}
	if level, _ := tracked(b); level != 3 {
		t.Fatalf("B 应种回第 3 档：%d", level)
	}
	b.admin.service.clearPermissionDeniedState(x, "账户验证")
	back := detachForTest(t, b, 3, []int{20001}, x)
	// 迁回之前在 A 的内存里放一个旧档位（模拟没有清掉的旧驻留）：迁入以包为准
	a.admin.service.forbidden.seed(x, scope, 3, now, now.Add(time.Hour))
	isolateDisableNotes(t)
	if outcome, err := a.admin.attachAccounts(ctx, a.kernel, attachSpec{Epoch: 3, AcquirePorts: []int{20001}, Source: "n-b", Bundles: back}); err != nil ||
		len(outcome.Attached) != 1 {
		t.Fatalf("迁回 A %+v %v", outcome, err)
	}
	if _, has := tracked(a); has {
		t.Fatal("包里没有档位：迁回后不应留着旧档位")
	}
	if _, level := a.admin.service.forbidden.recordModel(x, scope, time.Now().Add(2*time.Hour)); level != 1 {
		t.Fatalf("迁回后第一次 403 应从第 1 档计：%d", level)
	}
}

// TestClusterAttachConcurrentCreate 迁入与同一邮箱的本机新建并发：迁入持有账户文件锁期间新建按正在使用失败、迁入照常完成；新建在迁入取锁之前
// 完成（已进账户池）时迁入按已存在拒绝，什么登记都没动——新账户的处理记录与固定条目都在，端口上已有它，不撤回、不暂停
func TestClusterAttachConcurrentCreate(t *testing.T) {
	isolateDisableNotes(t)
	const x = "create-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	a.admin.catalogCache().put(x, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, time.Now())
	bundles := detachForTest(t, a, 2, []int{20001}, x)
	ctx := context.Background()

	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	var createErr error
	setClusterTestHook(t, func(step string) error {
		if step == "attach-move" {
			var publish *aistudio.AccountPublishLease
			_, publish, createErr = b.admin.store.Create(aistudio.DefaultAccountConfig(x), clusterTestState(""))
			if createErr == nil {
				_ = publish.Release()
			}
		}
		return nil
	})
	outcome, err := b.admin.attachAccounts(ctx, b.kernel, attachSpec{Epoch: 2, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	clusterTestHook.Store(nil)
	if err != nil || !slices.Equal(outcome.Attached, []string{x}) || !errors.Is(createErr, aistudio.ErrAccountLeased) {
		t.Fatalf("迁入持锁期间新建应按正在使用失败、迁入照常完成：%+v %v 新建=%v", outcome, err, createErr)
	}

	isolateDisableNotes(t)
	c := newClusterTestNode(t, "n-c", []int{})
	setClusterTestHook(t, func(step string) error {
		if step != "attach-lease" {
			return nil
		}
		account, publish, err := c.admin.store.Create(aistudio.DefaultAccountConfig(x), clusterTestState(""))
		if err != nil {
			t.Error(err)
			return nil
		}
		if err := c.admin.registerExistingAccount(ctx, account); err != nil {
			t.Error(err)
		}
		if err := publish.Release(); err != nil {
			t.Error(err)
		}
		c.admin.onboard.mu.Lock()
		c.admin.onboard.records[x] = onboardRecord{Result: onboardVerified, At: time.Now()}
		c.admin.onboard.mu.Unlock()
		return nil
	})
	outcome, err = c.admin.attachAccounts(ctx, c.kernel, attachSpec{Epoch: 2, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	clusterTestHook.Store(nil)
	if err != nil || len(outcome.Rejected) != 1 || outcome.Rejected[0].Reason != attachExists {
		t.Fatalf("新建在取锁之前完成：应按已存在拒绝：%+v %v", outcome, err)
	}
	if !c.inPool(x) || !onboardRecorded(c.admin.onboard, x) || c.fixedTable()[x] != 20001 {
		t.Fatalf("新账户的登记不应被回滚删掉：在池=%v 处理记录=%v 固定表=%v", c.inPool(x), onboardRecorded(c.admin.onboard, x), c.fixedTable())
	}
	if _, ok := c.kernel.epochs.Get(x); ok || !incomingEmpty(t, c) {
		t.Fatal("拒绝时不写 epoch 表、不留迁入目录")
	}
	if report := c.proxy.takeClusterPortReport(); !slices.Equal(report.Owned, []int{20001}) {
		t.Fatalf("端口上已有新账户：不撤回 %+v", report)
	}
	c.proxy.mu.Lock()
	pause, _ := c.proxy.fixedPauseLocked(20001, c.proxy.now())
	c.proxy.mu.Unlock()
	if pause != "" {
		t.Fatalf("新账户的端口不应暂停：%q", pause)
	}
}

// TestClusterErrorsPathless 迁出、迁入的失败结果（C2 起回给主控、在页面显示）与 WARN 日志不带服务器上的绝对路径：账户目录与 runtime/cluster
// 下的写成相对它们的路径，errors.Is 判断原因不受影响
func TestClusterErrorsPathless(t *testing.T) {
	isolateDisableNotes(t)
	const x = "pathless-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	setClusterTestHook(t, func(step string) error {
		if step == "detach-move" {
			return &os.LinkError{Op: "rename", Old: filepath.Join(a.root, x), New: filepath.Join(a.kernel.detachedSlot(x, 2), clusterMovedDir), Err: syscall.EIO}
		}
		return nil
	})
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-b"})
	clusterTestHook.Store(nil)
	if err != nil || len(outcome.Failed) != 1 || outcome.Failed[0].Reason != detachFailMove {
		t.Fatalf("迁出应失败：%+v %v", outcome, err)
	}
	want := "rename auth/" + x + " runtime/cluster/detached/" + x + ".2/dir: input/output error"
	if text := outcome.Failed[0].Error; strings.Contains(text, a.dir) || !strings.Contains(text, want) {
		t.Fatalf("迁出失败的说明：%s", text)
	}
	for _, message := range serviceLogMessages(a.admin.requests) {
		if strings.Contains(message, a.dir) {
			t.Fatalf("日志不应带绝对路径：%s", message)
		}
	}
	bundles := detachForTest(t, a, 3, []int{20001}, x)
	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	setClusterTestHook(t, func(step string) error {
		if step == "attach-registries" {
			return &fs.PathError{Op: "open", Path: filepath.Join(b.root, ".permission-denied.json"), Err: syscall.ENOSPC}
		}
		return nil
	})
	attached, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{Epoch: 3, AcquirePorts: []int{20001}, Source: "n-a", Bundles: bundles})
	clusterTestHook.Store(nil)
	if err != nil || len(attached.Rejected) != 1 {
		t.Fatalf("迁入应被拒绝：%+v %v", attached, err)
	}
	if text := attached.Rejected[0].Error; strings.Contains(text, b.dir) || !strings.Contains(text, "open auth/.permission-denied.json: no space left on device") {
		t.Fatalf("迁入拒绝的说明：%s", text)
	}
	for _, message := range serviceLogMessages(b.admin.requests) {
		if strings.Contains(message, b.dir) {
			t.Fatalf("日志不应带绝对路径：%s", message)
		}
	}
}

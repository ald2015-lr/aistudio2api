package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 集群（多服务器）下 IP 池“本机拥有端口”的单元测试：挑端口的各条路径不越出 owned、owned 为空或只有一部分时不 panic、不写端口 0、
// 迁出中的端口照用不新分、不归本机的端口暂停与恢复、owned 为整段时与没有启用集群逐项相同（差分）、出口状态往返、上报与形态判定

// newClusterFixedEnv 建开启集群的固定分配环境：先设本机拥有的端口（owned 为 nil 时不启用集群），limit 不小于 0 时设坏 IP 自动换的上限，
// 再按生产顺序装配（configure → prepareFixed → prime → attach）
func newClusterFixedEnv(t *testing.T, cfg config.ProxyPool, owned []int, limit int, ids ...string) *fixedTestEnv {
	t.Helper()
	clock := newProxyPoolTestClock()
	locks := &proxyPoolGoldenLocks{held: make(map[int]bool), other: make(map[int]bool)}
	pool, registry, dir := newFixedPool(t, "", clock, locks)
	env := &fixedTestEnv{t: t, clock: clock, pool: pool, registry: registry, locks: locks, dir: dir, global: proxyPoolTestGlobal}
	env.owner = newFakeProxyOwner()
	accounts := make([]*aistudio.Account, 0, len(ids))
	for _, id := range ids {
		env.owner.add(id, "")
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.AccountConfig{Enabled: true}})
	}
	if owned != nil {
		pool.setClusterPorts(owned)
	}
	if limit >= 0 {
		pool.setFixedAutoReplace(limit)
	}
	pool.configure(cfg, env.global, 8)
	pool.prepareFixed(accounts)
	for _, account := range accounts {
		pool.prime(account)
	}
	pool.attach(env.owner)
	return env
}

// addAccount 新增一个账户（像目录扫描一样：先 prime 再进账户池，再刷新）
func (env *fixedTestEnv) addAccount(accountID string) {
	env.t.Helper()
	account := &aistudio.Account{ID: accountID, Config: aistudio.AccountConfig{Enabled: true}}
	env.pool.prime(account)
	env.owner.add(accountID, "")
	env.pool.refresh(env.owner, accountID)
}

// assertPortsWithin 断言固定表全部在 allowed 里（固定表里永远没有端口 0）
func assertPortsWithin(t *testing.T, label string, table map[string]int, allowed []int) {
	t.Helper()
	for accountID, port := range table {
		if port == 0 || !slices.Contains(allowed, port) {
			t.Fatalf("%s：%s 分到端口 %d，不在本机端口 %v 里；固定表 %v", label, accountID, port, allowed, table)
		}
	}
}

// adminErrorCode 返回管理接口错误的代码（不是 adminOperationError 时为空）
func adminErrorCode(err error) string {
	var operation *adminOperationError
	if errors.As(err, &operation) {
		return operation.code
	}
	return ""
}

// TestProxyPoolClusterOwnedPickPaths 集群模式下挑端口的各条路径只用本机拥有的端口：首次迁移、没有条目的账户惰性分配（新增、启动 Worker）、
// 新账户浏览器登录 adopt、Chrome 导入 adopt、重新平均分配、换 IP（目标与本身）、端口段变化后段外账户重分；登录期间端口转为迁出中时
// adopt 改分到本机的端口
func TestProxyPoolClusterOwnedPickPaths(t *testing.T) {
	owned := []int{10002, 10004, 10006}
	ids := proxyPoolTestIDs(6)
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10008), owned, -1, ids...)
	table := env.table()
	if len(table) != 6 {
		t.Fatalf("首次迁移应给 6 个账户分端口：%v", table)
	}
	assertPortsWithin(t, "首次迁移", table, owned)
	assertFixedTableBalanced(t, table, owned)
	checkFixedInvariants(t, env)

	// 新增账户：惰性分配到本机的端口；启动 Worker 走同一个固定端口
	env.addAccount("lazy@example.com")
	if port := env.port("lazy@example.com"); !slices.Contains(owned, port) {
		t.Fatalf("新增账户分到 %d", port)
	}
	lease, _ := env.worker("lazy@example.com")
	if lease.Refused() != nil || !slices.Contains(owned, lease.port) {
		t.Fatalf("Worker 申请 %v 端口 %d", lease.Refused(), lease.port)
	}
	lease.release()

	// 新账户浏览器登录与 adopt
	login := env.pool.acquire("login:a", "", proxyPoolKindLogin, "auth", env.global)
	if login.Refused() != nil || !slices.Contains(owned, login.port) {
		t.Fatalf("新账户登录 %v 端口 %d", login.Refused(), login.port)
	}
	env.owner.add("new@example.com", "")
	login.adopt("new@example.com")
	login.release()
	if port := env.port("new@example.com"); port != login.port {
		t.Fatalf("登录 adopt 应写登录用的端口 %d：%d", login.port, port)
	}

	// Chrome 导入 claim 与 adopt
	imported := env.pool.acquire("login:i", "", proxyPoolKindImport, "auth", env.global)
	claim := imported.releaseClaim()
	if claim == nil || !slices.Contains(owned, claim.port) {
		t.Fatalf("导入记录 %+v", claim)
	}
	env.owner.add("imp@example.com", "")
	claim.adopt("imp@example.com")
	if port := env.port("imp@example.com"); port != claim.port {
		t.Fatalf("导入 adopt 应写导入用的端口 %d：%d", claim.port, port)
	}

	// 登录期间端口转为迁出中：adopt 改分到本机可以新分配的端口
	moving := env.pool.acquire("login:m", "", proxyPoolKindLogin, "auth", env.global)
	if moving.Refused() != nil {
		t.Fatal(moving.Refused())
	}
	released, err := env.pool.releaseClusterPorts([]int{moving.port})
	if err != nil || !slices.Equal(released, []int{moving.port}) {
		t.Fatalf("转为迁出中 %v %v", released, err)
	}
	env.owner.add("moving@example.com", "")
	moving.adopt("moving@example.com")
	moving.release()
	if port := env.port("moving@example.com"); port == moving.port || !slices.Contains(owned, port) {
		t.Fatalf("登录用的端口已迁出，应改分到本机别的端口：%d", port)
	}
	if env.count(fmt.Sprintf("登录用的端口 %d 已不归本机（集群），改分到账户最少的端口", moving.port)) != 1 {
		t.Fatalf("应写明改分的原因：%v", env.newLogs())
	}
	onReleasing := env.usersOf(moving.port)

	// 重新平均分配：只在本机可以新分配的端口之间挪，迁出中的端口上的账户不动
	result, err := env.pool.fixedRebalance(map[string]struct{}{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Ports != 2 {
		t.Fatalf("参与重新平均的端口应为 2 个：%+v", result)
	}
	if got := env.usersOf(moving.port); !slices.Equal(got, onReleasing) {
		t.Fatalf("迁出中的端口上的账户不应被挪：%v → %v", onReleasing, got)
	}
	assertPortsWithin(t, "重新平均之后", env.table(), owned)

	// 换 IP：目标只在本机可以新分配的端口里；不归本机、迁出中的端口不能换
	candidates := slices.DeleteFunc(slices.Clone(owned), func(port int) bool { return port == moving.port })
	target := candidates[0]
	movers := env.usersOf(target)
	reassign, _, err := env.pool.fixedReassign(target, false)
	if err != nil || reassign.Moved != len(movers) {
		t.Fatalf("换 IP %+v %v", reassign, err)
	}
	for _, accountID := range movers {
		if port := env.port(accountID); port != candidates[1] {
			t.Fatalf("换 IP 应挪到本机唯一剩下的端口 %d：%s 在 %d", candidates[1], accountID, port)
		}
	}
	for _, port := range []int{10001, moving.port} {
		if _, _, err := env.pool.fixedReassign(port, true); adminErrorCode(err) != "proxy_pool_port_not_owned" {
			t.Fatalf("端口 %d 不归本机，换 IP 应拒绝：%v", port, err)
		}
	}
	if _, err := env.pool.fixedRestore(target); err != nil {
		t.Fatal(err)
	}

	// 端口段变化：段外的账户只挪进段内、本机可以新分配的端口
	env.pool.configure(fixedStaticPool(10003, 10008), env.global, 8)
	for accountID, port := range env.table() {
		if port < 10003 || !slices.Contains(owned, port) {
			t.Fatalf("端口段变化后 %s 在 %d", accountID, port)
		}
	}
	checkFixedInvariants(t, env)
}

// TestProxyPoolClusterAutoReplaceOwned 坏 IP 自动换的目标与半数门槛只看本机可以新分配的端口：别台的端口不是目标、不计入分母；迁出中的端口
// 冷却时不自动换（按原规则暂停），新停用的端口与搬动记进上报
func TestProxyPoolClusterAutoReplaceOwned(t *testing.T) {
	owned := []int{10001, 10002, 10003, 10004}
	ids := proxyPoolTestIDs(8)
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10008), owned, 10, ids...)
	env.pool.mu.Lock()
	targets := env.pool.fixedAutoTargetsLocked(10001, env.pool.now())
	usable, base, locked := env.pool.fixedAutoUsableLocked(10001, env.pool.now())
	env.pool.mu.Unlock()
	if !slices.Equal(targets, []int{10002, 10003, 10004}) || usable != 3 || base != 4 || locked != 0 {
		t.Fatalf("目标 %v，能用 %d/%d（另 %d），应只计本机的 4 个端口", targets, usable, base, locked)
	}
	movers := env.usersOf(10001)
	env.coolPort(10001)
	if !env.excluded(10001) {
		t.Fatalf("坏端口应自动换并停用：%v", env.newLogs())
	}
	for _, accountID := range movers {
		if port := env.port(accountID); !slices.Contains(owned[1:], port) {
			t.Fatalf("%s 被挪到 %d，不在本机的端口里", accountID, port)
		}
	}
	report := env.pool.takeClusterPortReport()
	if len(report.ExcludedNew) != 1 || report.ExcludedNew[0].Port != 10001 || !report.ExcludedNew[0].Auto ||
		len(report.AutoMoves) != len(movers) || report.AutoMoves[0].From != 10001 {
		t.Fatalf("上报 %+v", report)
	}
	if !slices.Equal(report.Owned, owned) || len(report.Releasing) != 0 || report.Counts[10001] != 0 {
		t.Fatalf("上报的端口 %+v", report)
	}
	if again := env.pool.takeClusterPortReport(); len(again.ExcludedNew) != 0 || len(again.AutoMoves) != 0 {
		t.Fatalf("取走之后应清空：%+v", again)
	}

	// 迁出中的端口冷却：不自动换、不停用，账户按冷却暂停
	if _, err := env.pool.releaseClusterPorts([]int{10004}); err != nil {
		t.Fatal(err)
	}
	staying := env.usersOf(10004)
	env.coolPort(10004)
	if env.excluded(10004) || !slices.Equal(env.usersOf(10004), staying) {
		t.Fatalf("迁出中的端口不应自动换：停用=%v 账户=%v", env.excluded(10004), env.usersOf(10004))
	}
	if env.count("IP 池固定端口不自动换 IP：端口正在迁出或不归本机（集群），按暂停处理 | 端口=10004") != 1 {
		t.Fatalf("应写一行不自动换的说明：%v", env.newLogs())
	}
	if entry := env.pausedEntry(10004); entry == nil || entry.Reason != fixedPauseCoolingUpstream {
		t.Fatalf("迁出中的端口冷却后应暂停：%+v", entry)
	}
	checkFixedInvariants(t, env)
}

// TestProxyPoolClusterNoOwnedPorts 本机一个端口都没有（owned 为空）：对齐不写端口 0、绑定只带暂停说明不取段内 URL、Worker 与新账户登录
// 按“没有本机可用的端口（集群）”拒绝、adopt 不写端口 0、重新平均与换 IP 拒绝、状态接口不 panic；之后分到端口时惰性分配并恢复
func TestProxyPoolClusterNoOwnedPorts(t *testing.T) {
	ids := proxyPoolTestIDs(3)
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), []int{}, 10, ids...)
	if table := env.table(); len(table) != 0 {
		t.Fatalf("没有本机端口时不应写固定表：%v", table)
	}
	const hold = "IP 池固定分配没有本机可用的端口（集群），暂停使用"
	for _, accountID := range ids {
		binding := env.owner.binding(accountID)
		if binding == nil || binding.URL != "" || binding.Slot != "" || binding.Hold != hold {
			t.Fatalf("%s 的绑定 %s", accountID, fixedBindingText(binding))
		}
		if err := env.pool.fixedPausedError(accountID); err != nil {
			t.Fatalf("没有条目的账户不预检：%v", err)
		}
	}
	lease, _ := env.worker(ids[0])
	refused := lease.Refused()
	var paused *proxyPoolPausedError
	if !errors.Is(refused, errProxyPoolPortPaused) || !errors.As(refused, &paused) || paused.Port != 0 || paused.Reason != fixedPauseNotOwned ||
		refused.Error() != "IP 池固定分配没有本机可用的端口（集群）" {
		t.Fatalf("Worker 申请应按没有本机端口拒绝：%v", refused)
	}
	login := env.pool.acquire("login:a", "", proxyPoolKindLogin, "auth", env.global)
	if err := login.Refused(); err == nil || err.Error() != "IP 池固定分配没有本机可用的端口（集群）" {
		t.Fatalf("新账户登录应拒绝：%v", err)
	}
	if env.count("IP 池固定分配没有本机可用的端口（集群），不分配 | 用途=") != 2 {
		t.Fatalf("拒绝日志：%v", env.newLogs())
	}
	if _, err := env.pool.fixedRebalance(nil, true); adminErrorCode(err) != "proxy_pool_no_target" {
		t.Fatalf("重新平均应没有目标：%v", err)
	}
	if _, _, err := env.pool.fixedReassign(10001, true); adminErrorCode(err) != "proxy_pool_port_not_owned" {
		t.Fatalf("换 IP 应拒绝：%v", err)
	}
	if status := env.pool.status(); status == nil || status.Fixed == nil || status.Fixed.Ports != 0 || status.Fixed.Unassigned != 3 {
		t.Fatalf("状态 %+v", status)
	}
	// adopt 没有本机端口时不写端口 0
	env.pool.mu.Lock()
	env.pool.fixedAdoptPortLocked("adopt@example.com", 10001, env.pool.now(), fixedSourceLogin, "登录")
	_, written := env.pool.fixed.entries["adopt@example.com"]
	logs := env.pool.takeFixedLogsLocked()
	env.pool.mu.Unlock()
	env.pool.emit(logs)
	if written || env.count("IP 池固定分配没有本机可用的端口（集群），暂不分配 | 来源=登录 | 登录用的端口 10001 不能用") != 1 {
		t.Fatalf("adopt 不应写端口 0：%v %v", written, env.newLogs())
	}
	if _, ok := env.pool.accountPreview(ids[0]); ok {
		t.Fatal("没有本机端口时不应给测试代理的出口")
	}

	// 主控分来两个端口：没有条目的账户按新端口惰性分配并恢复
	env.pool.setClusterPorts([]int{10002, 10003})
	table := env.table()
	if len(table) != 3 {
		t.Fatalf("分到端口后应惰性分配：%v", table)
	}
	assertPortsWithin(t, "分到端口后", table, []int{10002, 10003})
	for _, accountID := range ids {
		if binding := env.owner.binding(accountID); binding == nil || binding.URL == "" || binding.Hold != "" {
			t.Fatalf("%s 应恢复：%s", accountID, fixedBindingText(binding))
		}
	}
	checkFixedInvariants(t, env)
}

// TestProxyPoolClusterNotOwnedPause 主控收回端口：上面的固定账户暂停使用（not_owned，绑定 URL 仍是固定端口、带暂停说明，Worker 拒绝，
// 写一行汇总 WARN 与端口暂停的那一行），状态接口列出；端口回到本机时恢复。迁出中的端口照常使用，迁出完（上面没有账户）后再也分不到
func TestProxyPoolClusterNotOwnedPause(t *testing.T) {
	ids := proxyPoolTestIDs(6)
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), []int{10001, 10002, 10003}, -1, ids...)
	onFirst := env.usersOf(10001)
	if len(onFirst) != 2 {
		t.Fatalf("端口 10001 上的账户 %v", onFirst)
	}
	env.pool.setClusterPorts([]int{10002, 10003})
	if env.count("集群端口归属变化：本机不再拥有的端口上还有固定分配的账户，这些账户暂停使用、等主控迁移 | 端口=1 | 账户=2") != 1 ||
		env.count("IP 池固定端口暂停使用 | 端口=10001 | 原因=端口不归本机（集群） | 账户=2 | 等主控迁移") != 1 {
		t.Fatalf("收回端口的日志：%v", env.newLogs())
	}
	want := "IP 池固定端口 10001 不归本机（集群），暂停使用、等主控迁移；固定分配不换端口"
	for _, accountID := range onFirst {
		binding := env.owner.binding(accountID)
		if binding == nil || binding.Hold != want || binding.Slot != "10001" {
			t.Fatalf("%s 的绑定 %s", accountID, fixedBindingText(binding))
		}
		err := env.pool.fixedPausedError(accountID)
		var paused *proxyPoolPausedError
		if !errors.As(err, &paused) || paused.Port != 10001 || paused.Reason != fixedPauseNotOwned ||
			!strings.Contains(err.Error(), "端口不归本机（集群），等主控迁移") {
			t.Fatalf("预检 %v", err)
		}
		if lease, _ := env.worker(accountID); lease.Refused() == nil {
			t.Fatal("端口不归本机时 Worker 不应启动")
		}
	}
	if entry := env.pausedEntry(10001); entry == nil || entry.Reason != fixedPauseNotOwned || entry.Accounts != 2 || !entry.Until.IsZero() {
		t.Fatalf("状态接口 %+v", entry)
	}
	checkFixedInvariants(t, env)

	env.pool.setClusterPorts([]int{10001, 10002, 10003})
	if env.count("IP 池固定端口恢复使用 | 端口=10001 | 账户=2") != 1 {
		t.Fatalf("端口回到本机应恢复：%v", env.newLogs())
	}
	for _, accountID := range onFirst {
		if binding := env.owner.binding(accountID); binding == nil || binding.Hold != "" {
			t.Fatalf("%s 应恢复：%s", accountID, fixedBindingText(binding))
		}
	}

	// 迁出中：已有的照常用、不再新分配；账户迁走（释放条目）后再收回，端口不再出现
	if _, err := env.pool.releaseClusterPorts([]int{10003}); err != nil {
		t.Fatal(err)
	}
	staying := env.usersOf(10003)
	if lease, _ := env.worker(staying[0]); lease.Refused() != nil || lease.port != 10003 {
		t.Fatalf("迁出中的端口照常使用：%v %d", lease.Refused(), lease.port)
	} else {
		lease.release()
	}
	for index := range 4 {
		accountID := fmt.Sprintf("later%d@example.com", index)
		env.addAccount(accountID)
		if port := env.port(accountID); port == 10003 || port == 0 {
			t.Fatalf("迁出中的端口不应新分配：%s 在 %d", accountID, port)
		}
	}
	for _, accountID := range staying {
		env.owner.remove(accountID)
		env.pool.releaseFixed(accountID, "账户已迁出")
	}
	env.pool.setClusterPorts([]int{10001, 10002})
	report := env.pool.takeClusterPortReport()
	if !slices.Equal(report.Owned, []int{10001, 10002}) || len(report.Releasing) != 0 {
		t.Fatalf("迁出完的端口应去掉：%+v", report)
	}
	env.addAccount("after@example.com")
	if port := env.port("after@example.com"); port != 10001 && port != 10002 {
		t.Fatalf("迁出后不应再分到别的端口：%d", port)
	}
	checkFixedInvariants(t, env)
}

// clusterDiffStep 为差分测试的一步：对两个环境各做一次，返回要比较的结果文字
type clusterDiffStep struct {
	name string
	run  func(env *fixedTestEnv) string
}

// clusterSnapshot 返回固定表、绑定与停用端口的文字（比较用）
func clusterSnapshot(env *fixedTestEnv) string {
	var lines []string
	table := env.table()
	for _, accountID := range env.owner.AccountIDs() {
		lines = append(lines, fmt.Sprintf("%s port=%d %s", accountID, table[accountID], fixedBindingText(env.owner.binding(accountID))))
	}
	env.pool.mu.Lock()
	for port := env.pool.settings.portStart; port <= env.pool.settings.portEnd; port++ {
		if env.pool.fixedExcludedLocked(port) {
			lines = append(lines, fmt.Sprintf("excluded %d", port))
		}
	}
	env.pool.mu.Unlock()
	return strings.Join(lines, "\n")
}

// TestProxyPoolClusterFullOwnedMatchesOff 差分：owned 为整个端口段（没有迁出中的）时，首次迁移、Worker、新账户登录与导入、坏 IP 自动换、
// 重新平均、换 IP 与恢复、端口段变化、惰性分配的每一步，固定表、绑定、拒绝与新写的日志都与没有启用集群时逐项相同
func TestProxyPoolClusterFullOwnedMatchesOff(t *testing.T) {
	ids := proxyPoolTestIDs(12)
	all := []int{10001, 10002, 10003, 10004, 10005, 10006}
	off := newClusterFixedEnv(t, fixedStaticPool(10001, 10006), nil, 10, ids...)
	on := newClusterFixedEnv(t, fixedStaticPool(10001, 10006), all, 10, ids...)
	leases := map[*fixedTestEnv][]*proxyPoolLease{}
	steps := []clusterDiffStep{
		{"首次迁移", func(env *fixedTestEnv) string { return clusterSnapshot(env) }},
		{"Worker", func(env *fixedTestEnv) string {
			var out []string
			for _, accountID := range ids[:6] {
				lease, _ := env.worker(accountID)
				leases[env] = append(leases[env], lease)
				out = append(out, fmt.Sprintf("%s %d %v", accountID, lease.port, lease.Refused()))
			}
			return strings.Join(out, "\n") + "\n" + clusterSnapshot(env)
		}},
		{"新账户登录与导入", func(env *fixedTestEnv) string {
			login := env.pool.acquire("login:a", "", proxyPoolKindLogin, "auth", env.global)
			env.owner.add("new@example.com", "")
			login.adopt("new@example.com")
			login.release()
			imported := env.pool.acquire("login:i", "", proxyPoolKindImport, "auth", env.global)
			claim := imported.releaseClaim()
			env.owner.add("imp@example.com", "")
			claim.adopt("imp@example.com")
			env.pool.refresh(env.owner, "imp@example.com")
			return clusterSnapshot(env)
		}},
		{"坏 IP 自动换", func(env *fixedTestEnv) string {
			env.coolPort(10002)
			return clusterSnapshot(env)
		}},
		{"重新平均", func(env *fixedTestEnv) string {
			result, err := env.pool.fixedRebalance(map[string]struct{}{}, false)
			return fmt.Sprintf("%+v %v\n%s", result, err, clusterSnapshot(env))
		}},
		{"换 IP 与恢复", func(env *fixedTestEnv) string {
			result, serving, err := env.pool.fixedReassign(10005, false)
			restored, restoreErr := env.pool.fixedRestore(10005)
			return fmt.Sprintf("%+v %v %v %+v %v\n%s", result, serving, err, restored, restoreErr, clusterSnapshot(env))
		}},
		{"归还与惰性分配", func(env *fixedTestEnv) string {
			for _, lease := range leases[env] {
				lease.release()
			}
			env.addAccount("lazy@example.com")
			env.clock.Advance(3 * time.Hour)
			env.pool.refresh(env.owner, "lazy@example.com")
			return clusterSnapshot(env)
		}},
		{"端口段变化", func(env *fixedTestEnv) string {
			env.pool.configure(fixedStaticPool(10002, 10006), env.global, 8)
			return clusterSnapshot(env)
		}},
	}
	for _, step := range steps {
		left, right := step.run(off), step.run(on)
		if left != right {
			t.Fatalf("%s：结果不同\n没有集群：\n%s\n整段 owned：\n%s", step.name, left, right)
		}
		leftLogs, rightLogs := off.newLogs(), on.newLogs()
		if !slices.Equal(leftLogs, rightLogs) {
			t.Fatalf("%s：日志不同\n没有集群：%v\n整段 owned：%v", step.name, leftLogs, rightLogs)
		}
	}
	if report := on.pool.takeClusterPortReport(); len(report.ExcludedNew) != 2 || len(report.AutoMoves) == 0 {
		t.Fatalf("整段 owned 时的上报：%+v", report)
	}
	checkFixedInvariants(t, off)
	checkFixedInvariants(t, on)
}

// TestProxyPoolClusterEgressRoundTrip 出口状态随账户包往返：静态固定条目导出后导入到端口在本机的节点（来源 cluster、记“正在新增”、立即写盘），
// 端口不归本机或节点没有开启静态固定分配时拒绝、什么也不改；包里没有时删除旧驻留留下的条目与会话；动态会话整体替换、立即写盘
func TestProxyPoolClusterEgressRoundTrip(t *testing.T) {
	source := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), []int{10001, 10002}, -1, "a@example.com", "b@example.com")
	port := source.port("a@example.com")
	egress, ok := source.pool.exportAccountEgress("a@example.com")
	if !ok || egress.Mode != bundleEgressFixed || egress.Port != port || egress.Session != nil {
		t.Fatalf("导出 %+v %v", egress, ok)
	}
	if _, ok := source.pool.exportAccountEgress("nobody@example.com"); ok {
		t.Fatal("没有条目的账户不应导出")
	}

	target := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), []int{port}, -1, "other@example.com")
	otherBefore := fixedBindingText(target.owner.binding("other@example.com"))
	// 旧驻留留下的会话记录：导入固定条目时随包为准删掉
	target.pool.mu.Lock()
	target.pool.sessions["a@example.com"] = &proxyPoolSession{base: "old1", usedAt: target.clock.Now()}
	target.pool.mu.Unlock()
	now := target.clock.Now()
	if err := target.pool.importAccountEgress("a@example.com", &egress, now); err != nil {
		t.Fatal(err)
	}
	target.pool.mu.Lock()
	entry := target.pool.fixed.entries["a@example.com"]
	_, adding := target.pool.fixed.adding["a@example.com"]
	_, session := target.pool.sessions["a@example.com"]
	target.pool.mu.Unlock()
	if entry.port != port || entry.source != fixedSourceCluster || !entry.at.Equal(now) || !adding || session {
		t.Fatalf("导入后条目 %+v 正在新增 %v 会话 %v", entry, adding, session)
	}
	if record := target.fixedRecordText(); !strings.Contains(record, `"a@example.com"`) || !strings.Contains(record, `"source": "cluster"`) {
		t.Fatalf("固定表应立即写盘：%s", record)
	}
	if target.port("other@example.com") != port || fixedBindingText(target.owner.binding("other@example.com")) != otherBefore {
		t.Fatal("导入不应动别的账户的条目与绑定")
	}
	// 进账户池之后按条目推送绑定
	target.addAccount("a@example.com")
	if binding := target.owner.binding("a@example.com"); binding == nil || binding.Slot != fmt.Sprint(port) || binding.Hold != "" {
		t.Fatalf("迁入账户的绑定 %s", fixedBindingText(binding))
	}

	// 端口不归本机：拒绝，不改表
	other := bundleEgress{Mode: bundleEgressFixed, Port: 10004}
	if err := target.pool.importAccountEgress("c@example.com", &other, now); !errors.Is(err, errClusterPortNotOwned) {
		t.Fatalf("端口不归本机应拒绝：%v", err)
	}
	if _, has := target.table()["c@example.com"]; has {
		t.Fatal("被拒的导入不应写表")
	}
	if err := target.pool.importAccountEgress("c@example.com", &bundleEgress{Mode: "bogus"}, now); !errors.Is(err, errClusterEgressInvalid) {
		t.Fatalf("形态不认识应拒绝：%v", err)
	}
	// 包里没有出口状态：删掉旧驻留的条目
	if err := target.pool.importAccountEgress("a@example.com", nil, now); err != nil {
		t.Fatal(err)
	}
	if _, has := target.table()["a@example.com"]; has {
		t.Fatal("包里没有出口状态时应删除本地条目")
	}

	// 动态：会话整体替换（固定条目不能迁入动态的节点）
	dynamic := newClusterFixedEnv(t, dynamicProxyPool(), nil, -1, "d@example.com")
	if err := dynamic.pool.importAccountEgress("a@example.com", &egress, now); !errors.Is(err, errClusterEgressMismatch) {
		t.Fatalf("固定条目迁入动态节点应拒绝：%v", err)
	}
	if !rotateSessionForTest(dynamic.pool, "d@example.com", "测试") {
		t.Fatal("换会话失败")
	}
	sessionEgress, ok := dynamic.pool.exportAccountEgress("d@example.com")
	if !ok || sessionEgress.Mode != bundleEgressSession || sessionEgress.Session == nil || sessionEgress.Session.Generation != 1 {
		t.Fatalf("会话导出 %+v", sessionEgress)
	}
	peer := newClusterFixedEnv(t, dynamicProxyPool(), nil, -1, "p@example.com")
	if err := peer.pool.importAccountEgress("d@example.com", &sessionEgress, now); err != nil {
		t.Fatal(err)
	}
	dynamic.pool.mu.Lock()
	want := dynamic.pool.sessionLocked("d@example.com")
	dynamic.pool.mu.Unlock()
	peer.pool.mu.Lock()
	got := peer.pool.sessionLocked("d@example.com")
	peer.pool.mu.Unlock()
	if got != want {
		t.Fatalf("会话号应一致：%s ≠ %s", got, want)
	}
	data, err := os.ReadFile(filepath.Join(peer.dir, proxyPoolFileName))
	if err != nil || !strings.Contains(string(data), `"d@example.com"`) {
		t.Fatalf("会话应立即写盘：%s %v", data, err)
	}
	broken := bundleEgress{Mode: bundleEgressSession, Session: &proxyPoolSessionRecord{Base: "UPPER"}}
	if err := peer.pool.importAccountEgress("e@example.com", &broken, now); !errors.Is(err, errClusterEgressInvalid) {
		t.Fatalf("会话号不合法应拒绝：%v", err)
	}
}

// TestProxyPoolClusterPortsOff 没有启用集群时改归属的方法：端口非空报错、空时什么也不做；acquire 返回新加的，drop 不撤回上面已有本机
// 固定账户的端口（撤回的规则见 TestProxyPoolClusterDropKeepsUsedPorts）
func TestProxyPoolClusterPortsOff(t *testing.T) {
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), nil, -1, proxyPoolTestIDs(4)...)
	if _, err := env.pool.releaseClusterPorts([]int{10001}); !errors.Is(err, errClusterDisabled) {
		t.Fatalf("没有启用集群：%v", err)
	}
	if _, err := env.pool.acquireClusterPorts([]int{10001}); !errors.Is(err, errClusterDisabled) {
		t.Fatalf("没有启用集群：%v", err)
	}
	if ports, err := env.pool.releaseClusterPorts(nil); err != nil || ports != nil {
		t.Fatalf("空端口 %v %v", ports, err)
	}
	if report := env.pool.takeClusterPortReport(); report.Counts != nil || report.Owned != nil {
		t.Fatalf("没有启用集群时上报为零值：%+v", report)
	}
	before := env.table()
	env.pool.setClusterPorts([]int{10001, 10002})
	added, err := env.pool.acquireClusterPorts([]int{10002, 10003, 70000})
	if err != nil || !slices.Equal(added, []int{10003}) {
		t.Fatalf("新加的端口 %v %v", added, err)
	}
	if _, err := env.pool.releaseClusterPorts([]int{10002}); err != nil {
		t.Fatal(err)
	}
	if added, _ := env.pool.acquireClusterPorts([]int{10002}); len(added) != 0 {
		t.Fatalf("迁出中转回 owned 不算新加的：%v", added)
	}
	// 10003 上本来就有本机的固定账户：迁入一个都没成功也不撤回，否则它会按不归本机暂停
	env.pool.dropClusterPorts([]int{10003})
	report := env.pool.takeClusterPortReport()
	if !slices.Equal(report.Owned, []int{10001, 10002, 10003}) || report.Counts[10003] == 0 {
		t.Fatalf("上面有本机账户的端口不应撤回：%+v", report)
	}
	env.pool.setClusterPorts(nil)
	if env.pool.takeClusterPortReport().Counts != nil || !mapsEqualInt(before, env.table()) {
		t.Fatalf("关闭集群后回到原来：%v → %v", before, env.table())
	}
	checkFixedInvariants(t, env)
}

// TestProxyPoolClusterDropKeepsUsedPorts 撤回本次迁入新加的端口（迁入一个都没成功）：空着的撤回；迁入期间本机别的账户被分配上去的不撤回，
// 账户照常使用、不按不归本机暂停
func TestProxyPoolClusterDropKeepsUsedPorts(t *testing.T) {
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), []int{10001}, -1, "keep-a@example.com")
	added, err := env.pool.acquireClusterPorts([]int{10002, 10003})
	if err != nil || !slices.Equal(added, []int{10002, 10003}) {
		t.Fatalf("新加的端口 %v %v", added, err)
	}
	// 迁入期间本机新建的账户：按负载分到新加的空端口之一
	env.addAccount("keep-new@example.com")
	port := env.table()["keep-new@example.com"]
	if port != 10002 && port != 10003 {
		t.Fatalf("新账户应分到新加的端口：%v", env.table())
	}
	env.pool.dropClusterPorts(added)
	report := env.pool.takeClusterPortReport()
	if !slices.Equal(report.Owned, []int{10001, port}) {
		t.Fatalf("只撤回空着的端口：%+v（新账户在 %d）", report, port)
	}
	env.pool.mu.Lock()
	pause, _ := env.pool.fixedPauseLocked(port, env.clock.Now())
	env.pool.mu.Unlock()
	if pause != "" {
		t.Fatalf("新账户的端口不应暂停：%q", pause)
	}
	checkFixedInvariants(t, env)
}

// mapsEqualInt 比较两个固定表
func mapsEqualInt(left, right map[string]int) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

// TestProxyPoolClusterConcurrent 改归属与申请、归还、推送并发（-race 下检查锁）
func TestProxyPoolClusterConcurrent(t *testing.T) {
	ids := proxyPoolTestIDs(8)
	env := newClusterFixedEnv(t, fixedStaticPool(10001, 10006), []int{10001, 10002, 10003, 10004}, 10, ids...)
	var group sync.WaitGroup
	for index, accountID := range ids {
		group.Add(1)
		go func(index int, accountID string) {
			defer group.Done()
			for round := range 20 {
				lease := env.pool.acquire(accountID, accountID, proxyPoolKindWorker, accountID, env.global)
				if lease.Refused() == nil {
					lease.attach(&fakeProxyCloser{})
				}
				if round%5 == index%5 {
					env.pool.refresh(env.owner, accountID)
				}
				lease.release()
			}
		}(index, accountID)
	}
	group.Add(1)
	go func() {
		defer group.Done()
		for round := range 20 {
			switch round % 4 {
			case 0:
				env.pool.setClusterPorts([]int{10001, 10002, 10003})
			case 1:
				_, _ = env.pool.releaseClusterPorts([]int{10003})
			case 2:
				_, _ = env.pool.acquireClusterPorts([]int{10003, 10004})
			default:
				_ = env.pool.takeClusterPortReport()
			}
		}
	}()
	group.Wait()
	for accountID, port := range env.table() {
		if port == 0 {
			t.Fatalf("%s 写了端口 0", accountID)
		}
	}
	checkFixedInvariants(t, env)
}

// TestClusterEgressFormOf N13：静态没有开启固定分配时拒绝（集群不支持）；静态固定、动态、关闭各对应一种形态；设置无效时返回校验错误
func TestClusterEgressFormOf(t *testing.T) {
	cases := []struct {
		cfg  config.ProxyPool
		form clusterEgressForm
		err  error
	}{
		{config.DefaultProxyPool(), clusterEgressShared, nil},
		{fixedStaticPool(10001, 10004), clusterEgressFixedStatic, nil},
		{staticProxyPool(10001, 10004), clusterEgressShared, errClusterStaticUnfixed},
		{dynamicProxyPool(), clusterEgressDynamic, nil},
		{func() config.ProxyPool { cfg := dynamicProxyPool(); cfg.Fixed = true; return cfg }(), clusterEgressDynamic, nil},
	}
	for index, item := range cases {
		form, err := clusterEgressFormOf(item.cfg)
		if form != item.form || !errors.Is(err, item.err) {
			t.Fatalf("第 %d 项：形态 %d 错误 %v", index, form, err)
		}
	}
	invalid := config.ProxyPool{Mode: config.ProxyPoolStatic}
	if _, err := clusterEgressFormOf(invalid); err == nil || errors.Is(err, errClusterStaticUnfixed) {
		t.Fatalf("设置无效时应返回校验错误：%v", err)
	}
}

package app

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// 启动出口的预测（startEgress）与出口限流期间的端口挑选（pickFreeLocked、亲和端口）：见 proxy_pool.go

// startTestPool 返回静态端口段 start..end、登记了 ids 的 IP 池（limited 为出口限流判定的来源，可在测试中改）
func startTestPool(t *testing.T, start, end int, ids []string, limited map[string]struct{}) *proxyPool {
	t.Helper()
	pool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
	pool.configure(staticProxyPool(start, end), "", len(ids))
	pool.attach(newFakeProxyOwner(ids...))
	pool.setLimitedEgress(func() map[string]struct{} { return limited })
	return pool
}

// TestProxyPoolPickFreeAvoidsLimited 出口判定为限流的空闲端口排在最后：原来的首选受限时分到别的空闲端口，都受限时照原来的次序分；
// 亲和端口受限时不回去（记一次未命中），只剩它可分时照样回到它
func TestProxyPoolPickFreeAvoidsLimited(t *testing.T) {
	const x, y = "pick-x@example.com", "pick-y@example.com"
	limited := map[string]struct{}{}
	pool := startTestPool(t, 10001, 10003, []string{x, y}, limited)
	pick := func() int {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return pool.pickFreeLocked(pool.now())
	}
	key := func(port int) string {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return pool.portEgressKeyLocked(port)
	}
	first := pick()
	limited[key(first)] = struct{}{}
	if got := pick(); got == first || got == 0 {
		t.Fatalf("首选 %d 受限时挑到 %d，期望另一个空闲端口", first, got)
	}
	for port := 10001; port <= 10003; port++ {
		limited[key(port)] = struct{}{}
	}
	if got := pick(); got != first {
		t.Fatalf("空闲端口都受限时挑到 %d，期望照原来的次序 %d", got, first)
	}
	clear(limited)

	// 亲和端口受限：另有未受限的空闲端口时分到它
	lease := pool.acquire(x, x, proxyPoolKindWorker, "x", "")
	affinity := lease.port
	lease.release()
	limited[key(affinity)] = struct{}{}
	lease = pool.acquire(x, x, proxyPoolKindWorker, "x", "")
	if lease.port == affinity || lease.port == 0 {
		t.Fatalf("亲和端口 %d 受限时分到 %d，期望另一个未受限的空闲端口", affinity, lease.port)
	}
	lease.release()
	// 只剩亲和端口可分（别的端口被外部占用）：照样回到它
	pool.mu.Lock()
	for port := 10001; port <= 10003; port++ {
		if port != affinity {
			pool.external[port] = 1
		}
	}
	pool.mu.Unlock()
	lease = pool.acquire(x, x, proxyPoolKindWorker, "x", "")
	defer lease.release()
	if lease.port != affinity {
		t.Fatalf("只剩亲和端口 %d 可分时分到 %d", affinity, lease.port)
	}
}

// TestProxyPoolStartEgressAgreesWithAllocation 启动出口的预测与真正的分配一致：首选的空闲端口受限时预测与分配都是另一个未受限的空闲端口
func TestProxyPoolStartEgressAgreesWithAllocation(t *testing.T) {
	const x, y = "agree-x@example.com", "agree-y@example.com"
	limited := map[string]struct{}{}
	pool := startTestPool(t, 10001, 10002, []string{x, y}, limited)
	held := pool.acquire(x, x, proxyPoolKindWorker, "x", "")
	t.Cleanup(held.release)
	pool.mu.Lock()
	free := pool.pickFreeLocked(pool.now())
	pool.mu.Unlock()
	if free == 0 || free == held.port {
		t.Fatalf("空闲端口 = %d", free)
	}
	// 占着的端口受限、空闲的不受限：预测 y 不受限，真正启动在空闲端口上
	pool.mu.Lock()
	limited[pool.portEgressKeyLocked(held.port)] = struct{}{}
	pool.mu.Unlock()
	if starts := pool.startEgress([]string{y}, limited); len(starts) != 1 || starts[0] != proxyPoolStartOutside {
		t.Fatalf("预测 = %v，期望不受限", starts)
	}
	lease := pool.acquire(y, y, proxyPoolKindWorker, "y", "")
	defer lease.release()
	if lease.port != free {
		t.Fatalf("y 启动在 %d，期望预测的空闲端口 %d", lease.port, free)
	}
	// 没有登记到 IP 池的账户按现在的出口判断
	if starts := pool.startEgress([]string{"unknown@example.com"}, limited); starts != nil {
		t.Fatalf("没有登记的账户：预测 = %v，期望 nil", starts)
	}
}

// TestProxyPoolStartEgressCost 出口限流期间每一轮选号都对全部备用账户预测：出口键在 configure 时算好、没有租约的账户不找同账号的租约，
// 结果只有一次分配（原先每个账户解析一次 URL、建两份与账户数同样大的表，上万个账户时每次十几毫秒、持锁期间首个事件与裸 429 的记账排队）
func TestProxyPoolStartEgressCost(t *testing.T) {
	ids := make([]string, 3000)
	for index := range ids {
		ids[index] = fmt.Sprintf("cost%05d@example.com", index)
	}
	limited := map[string]struct{}{}
	pool := startTestPool(t, 10001, 10020, ids, limited)
	for _, accountID := range ids[:15] {
		lease := pool.acquire(accountID, accountID, proxyPoolKindWorker, "w", "")
		lease.attach(&fakeProxyCloser{})
		t.Cleanup(lease.release)
	}
	pool.mu.Lock()
	limited[pool.portEgressKeyLocked(10001)] = struct{}{}
	pool.mu.Unlock()
	standby := ids[15:]
	if allocs := testing.AllocsPerRun(20, func() { pool.startEgress(standby, limited) }); allocs > 1 {
		t.Fatalf("每次预测分配 %.0f 次，期望至多 1 次（结果切片）", allocs)
	}
}

// TestProxyPoolStartEgressProbesLockOncePerPort 预测时按端口检测别的进程的锁（只检测、不持有）：结果在 proxyPoolLockProbeFresh 内缓存，
// 检测次数按端口数而不是账户数算；锁住时与真正分配一样记下、不再预测到它
func TestProxyPoolStartEgressProbesLockOncePerPort(t *testing.T) {
	clock := newProxyPoolTestClock()
	locks := &proxyPoolForeignLock{held: map[int]bool{}}
	probes := 0
	pool := newProxyPool(proxyPoolOptions{
		lockDir: "locks", requests: newRequestRegistry(t.Context()), now: clock.Now, relayLimit: func() int { return 1 << 20 },
		tryLock: func(directory, key string, port int) (proxyPoolPortLock, bool, error) {
			probes++
			return locks.tryLock(directory, key, port)
		},
	})
	ids := make([]string, 200)
	for index := range ids {
		ids[index] = fmt.Sprintf("probe%03d@example.com", index)
	}
	pool.configure(staticProxyPool(10001, 10003), "", len(ids))
	pool.attach(newFakeProxyOwner(ids...))
	limited := map[string]struct{}{}
	pool.mu.Lock()
	free := pool.pickFreeLocked(pool.now())
	limited[pool.portEgressKeyLocked(free)] = struct{}{}
	pool.mu.Unlock()
	if starts := pool.startEgress(ids, limited); starts[0] != proxyPoolStartLimited || probes != 1 || len(locks.held) != 0 {
		t.Fatalf("预测 %v、检测 %d 次、仍持有 %v：期望预测到受限的空闲端口 %d、检测一次、不持有", starts[:1], probes, locks.held, free)
	}
	pool.startEgress(ids, limited)
	if probes != 1 {
		t.Fatalf("缓存期内又检测了 %d 次", probes-1)
	}
	// 缓存过期之后那个端口被别的进程锁住：记下、预测改到别的端口
	clock.Advance(proxyPoolLockProbeFresh + time.Second)
	locks.mu.Lock()
	locks.foreign = free
	locks.mu.Unlock()
	if starts := pool.startEgress(ids, limited); starts[0] != proxyPoolStartOutside {
		t.Fatalf("空闲端口 %d 被别的进程锁住之后预测 = %v，期望改到别的（不受限）端口", free, starts[0])
	}
	pool.mu.Lock()
	_, recorded := pool.lockedElsewhere[free]
	pool.mu.Unlock()
	if !recorded {
		t.Fatalf("检测到别的进程锁着 %d，应记下", free)
	}
}

// TestProxyPoolStartPicksRepickStale 预测分段持锁（两段之间别的请求可能正好分走缓存的空闲端口）：缓存的空闲端口已不可分配时重挑
func TestProxyPoolStartPicksRepickStale(t *testing.T) {
	const x, y, z = "stale-x@example.com", "stale-y@example.com", "stale-z@example.com"
	pool := startTestPool(t, 10001, 10002, []string{x, y, z}, nil)
	var picks proxyPoolStartPicks
	pool.mu.Lock()
	first := pool.staticStartPortLocked(y, pool.now(), &picks)
	pool.mu.Unlock()
	lease := pool.acquire(x, x, proxyPoolKindWorker, "x", "")
	defer lease.release()
	if lease.port != first {
		t.Fatalf("x 分到 %d，期望缓存的空闲端口 %d", lease.port, first)
	}
	pool.mu.Lock()
	second := pool.staticStartPortLocked(z, pool.now(), &picks)
	pool.mu.Unlock()
	if second == first || second == 0 {
		t.Fatalf("缓存的空闲端口 %d 已被分走之后预测 %d，期望重挑另一个空闲端口", first, second)
	}
}

// TestProxyPoolStartEgressReconfigureBetweenChunks 预测分段放锁时 IP 池被重新配置（端口段改了）：上一段缓存的共用端口已不在新段内，原先照样拿来
// 算出口键，越界 panic，而且 panic 时 pool.mu 没有放开，之后 IP 池的一切操作都卡住。现在每段重算、每段 defer 放锁
func TestProxyPoolStartEgressReconfigureBetweenChunks(t *testing.T) {
	ids := make([]string, proxyPoolStartChunk+10)
	for index := range ids {
		ids[index] = fmt.Sprintf("chunk%05d@example.com", index)
	}
	holders := []string{"chunk-h1@example.com", "chunk-h2@example.com"}
	all := append(append([]string(nil), ids...), holders...)
	pool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
	pool.configure(staticProxyPool(10001, 10002), "", len(all))
	pool.attach(newFakeProxyOwner(all...))
	for _, holder := range holders {
		if lease := pool.acquire(holder, holder, proxyPoolKindWorker, "w", ""); lease.port == 0 {
			t.Fatalf("%s 没有分到端口", holder)
		}
	}
	// 第一段算共用端口时（两个端口都被占着，没有空闲端口）改端口段：configure 排在 pool.mu 上，分段之间拿到锁
	var once sync.Once
	reconfigured := make(chan struct{})
	pool.setLimitedEgress(func() map[string]struct{} {
		once.Do(func() {
			go func() {
				defer close(reconfigured)
				pool.configure(staticProxyPool(20001, 20002), "", len(all))
			}()
			time.Sleep(20 * time.Millisecond)
		})
		return nil
	})
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		pool.startEgress(ids, map[string]struct{}{})
	}()
	<-reconfigured
	if panicked != nil {
		t.Fatalf("分段之间改了端口段，预测 panic：%v（pool.mu 仍锁着=%v）", panicked, !pool.mu.TryLock())
	}
	if !pool.mu.TryLock() {
		t.Fatal("预测之后 pool.mu 仍锁着")
	}
	pool.mu.Unlock()
}

// TestProxyPoolLockProbeClearsLockedElsewhere 预测检测到别的进程锁着账户的亲和端口时与真正分配一样记下、把默认出口换走；别的进程放开之后预测
// 检测到锁得到时同样删掉记录（原先不删，默认出口一直不回到这个端口，非固定分配时也没有定时复查）
func TestProxyPoolLockProbeClearsLockedElsewhere(t *testing.T) {
	clock := newProxyPoolTestClock()
	locks := &proxyPoolForeignLock{held: map[int]bool{}}
	pool := newProxyPool(proxyPoolOptions{
		lockDir: "locks", requests: newRequestRegistry(t.Context()), now: clock.Now, relayLimit: func() int { return 1 << 20 },
		tryLock: locks.tryLock,
	})
	ids := []string{"probe-a@example.com", "probe-b@example.com", "probe-c@example.com"}
	pool.configure(staticProxyPool(10001, 10003), "", len(ids))
	pool.attach(newFakeProxyOwner(ids...))
	lease := pool.acquire(ids[0], ids[0], proxyPoolKindWorker, "w", "")
	affinity := lease.port
	lease.release()
	marked := func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		_, ok := pool.lockedElsewhere[affinity]
		return ok
	}
	limited := map[string]struct{}{"socks5://nobody:1": {}}
	locks.mu.Lock()
	locks.foreign = affinity
	locks.mu.Unlock()
	pool.startEgress(ids[:1], limited)
	if !marked() {
		t.Fatal("预测没有记下别的进程的锁")
	}
	locks.mu.Lock()
	locks.foreign = 0
	locks.mu.Unlock()
	clock.Advance(2 * time.Minute)
	pool.startEgress(ids[:1], limited)
	pool.mu.Lock()
	usable := pool.defaultUsableLocked(affinity, pool.now())
	pool.mu.Unlock()
	if marked() || !usable {
		t.Fatalf("别的进程已放开、预测检测到锁得到：记录仍在=%v，能做默认出口=%v", marked(), usable)
	}
}

// TestProxyPoolLockProbeErrorCached 端口锁出错（打开文件数用满、锁目录不可写）时预测的检测结果同样缓存 proxyPoolLockProbeFresh，
// 不在每一轮选号对每个空闲亲和端口都再试一次
func TestProxyPoolLockProbeErrorCached(t *testing.T) {
	const ports = 8
	clock := newProxyPoolTestClock()
	failing, attempts := false, 0
	var mu sync.Mutex
	held := map[int]bool{}
	pool := newProxyPool(proxyPoolOptions{
		lockDir: "locks", requests: newRequestRegistry(t.Context()), now: clock.Now, relayLimit: func() int { return 1 << 20 },
		tryLock: func(_, _ string, port int) (proxyPoolPortLock, bool, error) {
			if failing {
				attempts++
				return nil, false, errors.New("too many open files")
			}
			return &fakeProxyPortLock{mu: &mu, held: held, port: port}, true, nil
		},
	})
	ids := make([]string, ports)
	for index := range ids {
		ids[index] = fmt.Sprintf("lockerr%d@example.com", index)
	}
	pool.configure(staticProxyPool(10001, 10000+ports), "", len(ids))
	pool.attach(newFakeProxyOwner(ids...))
	leases := make([]*proxyPoolLease, 0, ports)
	for _, accountID := range ids {
		leases = append(leases, pool.acquire(accountID, accountID, proxyPoolKindWorker, "w", ""))
	}
	for _, lease := range leases {
		lease.release()
	}
	failing = true
	limited := map[string]struct{}{"socks5://nobody:1": {}}
	pool.startEgress(ids, limited)
	first := attempts
	if first == 0 {
		t.Fatal("第一轮预测没有检测端口锁")
	}
	pool.startEgress(ids, limited)
	if attempts != first {
		t.Fatalf("出错的检测结果没有缓存：第二轮又试了 %d 次", attempts-first)
	}
	clock.Advance(proxyPoolLockProbeFresh)
	pool.startEgress(ids, limited)
	if attempts == first {
		t.Fatal("缓存过期之后没有再检测")
	}
}

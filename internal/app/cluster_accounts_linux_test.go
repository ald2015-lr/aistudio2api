//go:build linux

package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// TestClusterDetachRecoverLowSpace 强杀（或写 epoch 表失败）落在目录已移进迁出目录之后、本机可写的空间又不够时，重放同一 epoch 照样按落盘的
// 包补记为已迁出：补记只校验落盘的包、不解开写盘（原先解开到 runtime/cluster 校验，账户目录里有个 64 KiB 的文件就在同一处因空间不够失败，
// 完好的包被报成“校验不过”，账户不在任何号池里）。空间不够用 RLIMIT_FSIZE（单个文件 16 KiB）模拟，只作用于辅助子进程
func TestClusterDetachRecoverLowSpace(t *testing.T) {
	if os.Getenv("AISTUDIO2API_CLUSTER_FSIZE_HELPER") != "1" {
		helper := exec.Command(os.Args[0], "-test.run=^TestClusterDetachRecoverLowSpace$", "-test.count=1")
		helper.Env = append(os.Environ(), "AISTUDIO2API_CLUSTER_FSIZE_HELPER=1")
		if output, err := helper.CombinedOutput(); err != nil {
			t.Fatalf("辅助进程失败：%v\n%s", err, output)
		}
		return
	}
	isolateDisableNotes(t)
	const x = "low-space-x@example.com"
	a := newClusterTestNode(t, "n-a", []int{20001}, x)
	large := make([]byte, 64<<10)
	for index := range large {
		large[index] = byte('a' + index%26)
	}
	if err := os.WriteFile(filepath.Join(a.root, x, "camoufox-fingerprint.json"), large, 0o600); err != nil {
		t.Fatal(err)
	}
	account, err := a.admin.pool.Account(x)
	if err != nil {
		t.Fatal(err)
	}
	// 磁盘与内存状态同强杀在移走目录之后：包已落盘、目录已移走，账户不在号池、epoch 表没有记录
	if err := a.admin.packAccount(a.kernel, detachSpec{Epoch: 2, Target: "n-b"}, &detachJob{accountID: x}, account, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.admin.pool.Remove(x, func(*aistudio.Account) error { return nil }); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	var original syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &original); err != nil {
		t.Fatal(err)
	}
	limited := syscall.Rlimit{Cur: 16 << 10, Max: original.Max}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited); err != nil {
		t.Fatal(err)
	}
	outcome, err := a.admin.detachAccounts(context.Background(), a.kernel, detachSpec{Epoch: 2, IDs: []string{x}, Target: "n-b"})
	if restoreErr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &original); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err != nil || len(outcome.Detached) != 1 || len(outcome.Failed) != 0 {
		t.Fatalf("空间不够时重放也应按落盘的包补记：%+v %v", outcome, err)
	}
	if entry, _ := a.kernel.epochs.Get(x); entry.State != cluster.EpochDetached || entry.Epoch != 2 || entry.SHA256 != outcome.Detached[0].SHA256 {
		t.Fatalf("epoch 表 %+v", entry)
	}
	entries, err := os.ReadDir(a.kernel.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := entry.Name(); name != clusterEpochsFile && name != clusterDetachedDir {
			t.Fatalf("补记不应在集群目录里留下东西：%s", name)
		}
	}
}

// renameWatcher 用 inotify 数目录里改名进来的文件（原子写每整表写一次就有一次），只读事件、不碰文件
type renameWatcher struct {
	t  *testing.T
	fd int
}

// watchRenames 开始数 directories 里改名进来的文件
func watchRenames(t *testing.T, directories ...string) *renameWatcher {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	for _, directory := range directories {
		if _, err := syscall.InotifyAddWatch(fd, directory, syscall.IN_MOVED_TO); err != nil {
			t.Fatal(err)
		}
	}
	return &renameWatcher{t: t, fd: fd}
}

// counts 取出到此刻为止的事件：文件名 → 改名进来的次数
func (watcher *renameWatcher) counts() map[string]int {
	watcher.t.Helper()
	counts := make(map[string]int)
	buffer := make([]byte, 64<<10)
	for {
		count, err := syscall.Read(watcher.fd, buffer)
		if errors.Is(err, syscall.EAGAIN) || count == 0 {
			return counts
		}
		if err != nil {
			watcher.t.Fatal(err)
		}
		for offset := 0; offset+syscall.SizeofInotifyEvent <= count; {
			length := int(binary.NativeEndian.Uint32(buffer[offset+12 : offset+16]))
			name := buffer[offset+syscall.SizeofInotifyEvent : offset+syscall.SizeofInotifyEvent+length]
			counts[string(bytes.TrimRight(name, "\x00"))]++
			offset += syscall.SizeofInotifyEvent + length
		}
	}
}

// TestClusterBatchRegistryWrites 整批迁出与迁入时各登记表只整表写一次（原先每个账户各写一次：账户上千、登记表上千条时合计以分钟计，全程
// 持有内核的锁）。数的是账户目录里 403 记录、需要登录记录与新账户处理记录文件，和集群目录里 epoch 表改名进来的次数：epoch 表整批提交一次；
// 登记表合并保存的定时器（2～3 秒）在机器很慢时可能中途多写一两次，按不超过 3 次判断（原先接近账户数）
func TestClusterBatchRegistryWrites(t *testing.T) {
	isolateDisableNotes(t)
	const accounts = 12
	ids := make([]string, 0, accounts)
	for index := range accounts {
		ids = append(ids, fmt.Sprintf("batch-%02d@example.com", index))
	}
	a := newClusterTestNode(t, "n-a", []int{20001, 20002}, ids...)
	now := time.Now()
	for _, accountID := range ids {
		a.admin.service.permissionDenied.record(accountID, testRuntimeModel, clusterTestChannel, "denied", a.identity(accountID), now)
		a.admin.onboard.records[accountID] = onboardRecord{Result: onboardVerified, At: now.Add(-time.Hour)}
		a.admin.catalogCache().put(accountID, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
	}
	a.admin.service.permissionDenied.flush()
	a.admin.onboard.flush()
	detachWatch := watchRenames(t, a.root)
	bundles := detachForTest(t, a, 1, []int{20001, 20002}, ids...)
	detached := detachWatch.counts()
	for _, name := range []string{permissionDeniedFileName, onboardingFileName} {
		if detached[name] < 1 || detached[name] > 3 {
			t.Fatalf("迁出 %d 个账户，%s 应整批写一次：%d 次（%v）", accounts, name, detached[name], detached)
		}
	}

	isolateDisableNotes(t)
	b := newClusterTestNode(t, "n-b", []int{})
	attachWatch := watchRenames(t, b.root, b.kernel.dir)
	outcome, err := b.admin.attachAccounts(context.Background(), b.kernel, attachSpec{
		Epoch: 1, AcquirePorts: []int{20001, 20002}, Source: "n-a", Bundles: bundles,
	})
	if err != nil || len(outcome.Attached) != accounts {
		t.Fatalf("迁入 %+v %v", outcome, err)
	}
	attached := attachWatch.counts()
	if attached[clusterEpochsFile] != 1 {
		t.Fatalf("迁入 %d 个账户，epoch 表应整批提交一次：%d 次（%v）", accounts, attached[clusterEpochsFile], attached)
	}
	for _, name := range []string{permissionDeniedFileName, authRequiredFileName, onboardingFileName} {
		if attached[name] < 1 || attached[name] > 3 {
			t.Fatalf("迁入 %d 个账户，%s 应整批写一次：%d 次（%v）", accounts, name, attached[name], attached)
		}
	}
	for _, accountID := range ids {
		if _, listed := b.admin.service.permissionDenied.identityOf(accountID); !listed || !b.inPool(accountID) {
			t.Fatalf("%s 应带着 403 登记迁入", accountID)
		}
	}
}

package aistudio

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 多服务器迁出与迁入的账户目录移动（MoveOut、MoveIn、CheckMoveIn）：归属检查与删除相同、目标已存在时什么也不动、迁入的同名路径规则与
// 新建账户的竞态修复相同（不覆盖已有目录、残留报出、空目录删掉、改名前后被换掉时重判）、改名期间持有账户文件锁

// newMoveTestAccount 在 root 下新建一个账户（不进账户池）
func newMoveTestAccount(t *testing.T, store *AccountStore, id string) *Account {
	t.Helper()
	account, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("OLD"))
	if err != nil {
		t.Fatal(err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	return account
}

// writeIncomingAccount 在 parent 下写一个完整的账户目录（account.json 与认证文件），返回它的路径
func writeIncomingAccount(t *testing.T, parent string, name string, id string) string {
	t.Helper()
	directory := filepath.Join(parent, name)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeAccountConfig(filepath.Join(directory, accountConfigName), DefaultAccountConfig(id)); err != nil {
		t.Fatal(err)
	}
	if err := WriteStorageState(filepath.Join(directory, storageStateName), testStorageState("MOVED")); err != nil {
		t.Fatal(err)
	}
	return directory
}

// TestAccountStoreMoveOut 迁出移动：与删除相同的归属检查（目录名等于 ID、属于本存储、不是账户路径本身），目标在账户目录里面、目录不存在、
// 目标已存在时报错且什么也不动；账户文件锁被占用时按正在使用报错；正常时改名到位、原目录不在
func TestAccountStoreMoveOut(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	account := newMoveTestAccount(t, store, "move-out@example.com")
	outside := t.TempDir()

	mismatched := &Account{ID: "other@example.com", Directory: account.Directory, StoragePath: account.StoragePath}
	if err := store.MoveOut(mismatched, filepath.Join(outside, "x")); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("目录名与 ID 不同应报错：%v", err)
	}
	if err := NewAccountStore(t.TempDir()).MoveOut(account, filepath.Join(outside, "x")); err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("不属于本存储应报错、不带绝对路径：%v", err)
	}
	rootAccount := &Account{ID: filepath.Base(root), Directory: root, StoragePath: filepath.Join(root, storageStateName)}
	if err := store.MoveOut(rootAccount, filepath.Join(outside, "x")); err == nil {
		t.Fatal("账户路径本身不能迁出")
	}
	if err := store.MoveOut(account, filepath.Join(account.Directory, "inside")); err == nil {
		t.Fatal("目标在账户目录里面应报错")
	}
	occupied := filepath.Join(outside, "occupied")
	if err := os.Mkdir(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveOut(account, occupied); !errors.Is(err, cluster.ErrTargetExists) {
		t.Fatalf("目标已存在应返回 ErrTargetExists：%v", err)
	}
	if !accountDirectoryComplete(account.Directory) {
		t.Fatal("目标已存在时原目录不应动")
	}

	lease, _, err := acquireAccountFileLease(account.StoragePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MoveOut(account, filepath.Join(outside, "busy")); !errors.Is(err, ErrAccountLeased) {
		t.Fatalf("账户文件锁被占用应返回 ErrAccountLeased：%v", err)
	}
	if err := lease.Unlock(); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(outside, "moved")
	if err := store.MoveOut(account, target); err != nil {
		t.Fatal(err)
	}
	assertNoPath(t, account.Directory, "迁出")
	if !accountDirectoryComplete(target) {
		t.Fatal("迁出目录里应是完整的账户目录")
	}
	if err := store.MoveOut(account, filepath.Join(outside, "again")); err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("目录已不在应报错、不带绝对路径：%v", err)
	}
}

// TestAccountStoreMoveOutInRemoval 账户池删除路径的回调里迁出（AccountReservation.Remove，persistenceLocked）：不再取锁，移动成功后账户移出
// 号池；移动失败（目标已存在）时账户照常留在号池
func TestAccountStoreMoveOutInRemoval(t *testing.T) {
	root := t.TempDir()
	store, pool, account := newLeftoverTestPool(t, root, "move-pool@example.com")
	outside := t.TempDir()
	occupied := filepath.Join(outside, "occupied")
	if err := os.Mkdir(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	reservation, err := pool.ReserveAccount(account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reservation.Remove(context.Background(), func(account *Account) error {
		return store.MoveOut(account, occupied)
	}); !errors.Is(err, cluster.ErrTargetExists) {
		t.Fatalf("目标已存在：%v", err)
	}
	if _, err := pool.Account(account.ID); err != nil {
		t.Fatal("移动失败时账户应留在号池")
	}
	reservation, err = pool.ReserveAccount(account.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "moved")
	removed, err := reservation.Remove(context.Background(), func(account *Account) error {
		return store.MoveOut(account, target)
	})
	if err != nil || removed == nil {
		t.Fatalf("迁出 %v %v", removed, err)
	}
	if _, err := pool.Account(account.ID); !errors.Is(err, ErrAccountNotFound) {
		t.Fatal("迁出后账户应移出号池")
	}
	assertNoPath(t, account.Directory, "迁出")
	if !accountDirectoryComplete(target) {
		t.Fatal("迁出目录里应是完整的账户目录")
	}
}

// TestAccountStoreMoveIn 迁入改名：目标不存在时直接改名、空目录删掉后改名；完整的账户报 ErrAccountExists、残留（只有一个账户文件、同名的是
// 文件）报 AccountDirectoryLeftoverError，迁入目录原样不动；账户文件锁被占用时报 ErrAccountLeased；迁入目录不在账户根目录下、不完整、
// ID 不合规、多个账户路径时报错。CheckMoveIn 按同一规则预检、不删除空目录
func TestAccountStoreMoveIn(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	incomingRoot := filepath.Join(root, ".incoming")
	const id = "move-in@example.com"

	incoming := writeIncomingAccount(t, incomingRoot, id+".3", id)
	if err := store.CheckMoveIn(id); err != nil {
		t.Fatalf("目标不存在时预检应通过：%v", err)
	}
	if err := store.MoveIn(id, incoming); err != nil {
		t.Fatal(err)
	}
	assertNoPath(t, incoming, "迁入")
	directory := filepath.Join(root, id)
	if !accountDirectoryComplete(directory) {
		t.Fatal("迁入后应是完整的账户目录")
	}
	loaded, err := store.LoadDirectory(directory)
	if err != nil || loaded.ID != id {
		t.Fatalf("迁入的账户载入 %v %v", loaded, err)
	}

	// 完整的账户：不覆盖
	again := writeIncomingAccount(t, incomingRoot, id+".4", id)
	if err := store.CheckMoveIn(id); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("预检完整的账户 %v", err)
	}
	if err := store.MoveIn(id, again); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("完整的账户应报 ErrAccountExists：%v", err)
	}
	if !accountDirectoryComplete(again) {
		t.Fatal("被拒时迁入目录应原样不动")
	}

	// 空目录：删掉后改名（预检不删）
	const emptyID = "empty@example.com"
	if err := os.Mkdir(filepath.Join(root, emptyID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckMoveIn(emptyID); err != nil {
		t.Fatalf("空目录预检应通过：%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, emptyID)); err != nil {
		t.Fatal("预检不应删除空目录")
	}
	if err := store.MoveIn(emptyID, writeIncomingAccount(t, incomingRoot, emptyID+".1", emptyID)); err != nil {
		t.Fatal(err)
	}
	if !accountDirectoryComplete(filepath.Join(root, emptyID)) {
		t.Fatal("空目录应被换成迁入的账户")
	}

	// 残留：只有 account.json；同名的是文件
	const leftoverID = "leftover@example.com"
	leftoverDir := filepath.Join(root, leftoverID)
	if err := os.Mkdir(leftoverDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAccountConfig(filepath.Join(leftoverDir, accountConfigName), DefaultAccountConfig(leftoverID)); err != nil {
		t.Fatal(err)
	}
	leftoverIncoming := writeIncomingAccount(t, incomingRoot, leftoverID+".1", leftoverID)
	var leftover *AccountDirectoryLeftoverError
	if err := store.CheckMoveIn(leftoverID); !errors.As(err, &leftover) || leftover.Missing != storageStateName {
		t.Fatalf("预检残留 %v", err)
	}
	if err := store.MoveIn(leftoverID, leftoverIncoming); !errors.As(err, &leftover) {
		t.Fatalf("残留应报 AccountDirectoryLeftoverError：%v", err)
	}
	if !accountDirectoryComplete(leftoverIncoming) {
		t.Fatal("残留时迁入目录应原样不动")
	}
	const fileID = "file@example.com"
	if err := os.WriteFile(filepath.Join(root, fileID), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveIn(fileID, writeIncomingAccount(t, incomingRoot, fileID+".1", fileID)); !errors.As(err, &leftover) || !leftover.NotDirectory {
		t.Fatalf("同名的是文件应报残留：%v", err)
	}

	// 账户文件锁被占用（同名账户正在新建）
	const busyID = "busy@example.com"
	lease, _, err := acquireAccountFileLease(filepath.Join(root, busyID, storageStateName))
	if err != nil {
		t.Fatal(err)
	}
	busyIncoming := writeIncomingAccount(t, incomingRoot, busyID+".1", busyID)
	if err := store.MoveIn(busyID, busyIncoming); !errors.Is(err, ErrAccountLeased) {
		t.Fatalf("账户文件锁被占用应报 ErrAccountLeased：%v", err)
	}
	if err := lease.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveIn(busyID, busyIncoming); err != nil {
		t.Fatalf("锁归还后应能迁入：%v", err)
	}

	// 迁入目录不合规
	outside := writeIncomingAccount(t, t.TempDir(), "x.1", "outside@example.com")
	if err := store.MoveIn("outside@example.com", outside); err == nil {
		t.Fatal("迁入目录不在账户根目录下应报错")
	}
	partial := filepath.Join(incomingRoot, "partial@example.com.1")
	if err := os.MkdirAll(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveIn("partial@example.com", partial); err == nil {
		t.Fatal("不完整的迁入目录应报错")
	}
	for _, bad := range []string{"", ".hidden@example.com", "a/b@example.com", ".."} {
		if err := store.MoveIn(bad, again); err == nil {
			t.Fatalf("ID %q 应报错", bad)
		}
	}
	if err := NewAccountStore(root, t.TempDir()).MoveIn(id, again); err == nil {
		t.Fatal("多个账户路径应报错")
	}
}

// TestAccountStoreMoveInRace 改名之前同名路径被换掉（同一邮箱并发新建的另一方改名完成、外部同步写到一半）：按此刻的状态重判，永不覆盖——
// 完整的账户报 ErrAccountExists、残留报 AccountDirectoryLeftoverError，迁入目录原样不动；空目录被建回来时删掉后照常改名
func TestAccountStoreMoveInRace(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, directory string, id string)
		check func(t *testing.T, err error)
	}{
		{"完整的账户", func(t *testing.T, directory string, id string) {
			writeIncomingAccount(t, filepath.Dir(directory), filepath.Base(directory), id)
		}, func(t *testing.T, err error) {
			if !errors.Is(err, ErrAccountExists) {
				t.Fatalf("应报 ErrAccountExists：%v", err)
			}
		}},
		{"残留", func(t *testing.T, directory string, id string) {
			if err := os.Mkdir(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, "partial"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, err error) {
			var leftover *AccountDirectoryLeftoverError
			if !errors.As(err, &leftover) {
				t.Fatalf("应报残留：%v", err)
			}
		}},
		{"空目录", func(t *testing.T, directory string, id string) {
			if err := os.Mkdir(directory, 0o755); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, err error) {
			if err != nil {
				t.Fatalf("空目录应删掉后照常改名：%v", err)
			}
		}},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			root := t.TempDir()
			store := NewAccountStore(root)
			const id = "race@example.com"
			directory := filepath.Join(root, id)
			incoming := writeIncomingAccount(t, filepath.Join(root, ".incoming"), id+".2", id)
			fired := false
			accountDirectoryStepHook = func(step string) {
				if step == "rename" && !fired {
					fired = true
					item.setup(t, directory, id)
				}
			}
			t.Cleanup(func() { accountDirectoryStepHook = nil })
			err := store.MoveIn(id, incoming)
			item.check(t, err)
			if err != nil {
				if !accountDirectoryComplete(incoming) {
					t.Fatal("被拒时迁入目录应原样不动")
				}
				return
			}
			assertNoPath(t, incoming, "迁入")
			if !accountDirectoryComplete(directory) {
				t.Fatal("应改名到位")
			}
		})
	}
}

// TestAccountStoreMoveInHiddenSkipped 迁入目录与暂存目录（点开头）里的完整账户目录不会被目录扫描或启动载入（N8）
func TestAccountStoreMoveInHiddenSkipped(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	writeIncomingAccount(t, filepath.Join(root, ".incoming"), "hidden@example.com.1", "hidden@example.com")
	writeIncomingAccount(t, filepath.Join(root, ".staging"), "staged@example.com.20260101T000000Z", "staged@example.com")
	writeIncomingAccount(t, root, ".dot@example.com", "dot@example.com")
	writeIncomingAccount(t, root, "visible@example.com", "visible@example.com")
	directories, err := store.DiscoverDirectories()
	if err != nil {
		t.Fatal(err)
	}
	if len(directories) != 1 || filepath.Base(directories[0]) != "visible@example.com" {
		t.Fatalf("只应发现 visible：%v", directories)
	}
	accounts, failures := store.LoadTolerant()
	if len(failures) != 0 || len(accounts) != 1 || accounts[0].ID != "visible@example.com" {
		t.Fatalf("启动载入只应有 visible：%v %v", accounts, failures)
	}
	if _, err := os.Stat(filepath.Join(root, ".incoming")); errors.Is(err, fs.ErrNotExist) {
		t.Fatal("扫描不应动点开头的目录")
	}
}

// TestAccountStoreMoveInLease 迁入从写登记表之前起持有账户文件锁（AcquireMoveIn）：持有期间同一邮箱的新建与另一个迁入都按正在使用失败，
// Check 按同名路径的规则复查，MoveIn 在锁内改名到位；Release 可以重复调用，释放之后新建按已存在报错
func TestAccountStoreMoveInLease(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	const id = "lease@example.com"
	lease, err := store.AcquireMoveIn(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Create(DefaultAccountConfig(id), testStorageState("NEW")); !errors.Is(err, ErrAccountLeased) {
		t.Fatalf("持有迁入锁时新建应按正在使用失败：%v", err)
	}
	if _, err := store.AcquireMoveIn(id); !errors.Is(err, ErrAccountLeased) {
		t.Fatalf("另一个迁入应按正在使用失败：%v", err)
	}
	if err := lease.Check(); err != nil {
		t.Fatalf("同名路径不存在时复查应通过：%v", err)
	}
	incoming := writeIncomingAccount(t, filepath.Join(root, ".incoming"), id+".2", id)
	if err := lease.MoveIn(incoming); err != nil {
		t.Fatal(err)
	}
	if err := lease.Check(); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("改名到位后复查应报已存在：%v", err)
	}
	if err := errors.Join(lease.Release(), lease.Release()); err != nil {
		t.Fatalf("释放：%v", err)
	}
	if _, _, err := store.Create(DefaultAccountConfig(id), testStorageState("NEW")); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("释放之后新建应按已存在报错：%v", err)
	}
}

// TestAccountStoreMoveInNotDurable 改名已经完成、之后同步目录失败：返回 *cluster.MovedError（按移动成功），账户目录已到位
func TestAccountStoreMoveInNotDurable(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	const id = "durable@example.com"
	incoming := writeIncomingAccount(t, filepath.Join(root, ".incoming"), id+".2", id)
	failure := errors.New("模拟的同步失败")
	moveInSyncDir = func(string) error { return failure }
	t.Cleanup(func() { moveInSyncDir = cluster.SyncDir })
	err := store.MoveIn(id, incoming)
	if !cluster.Moved(err) || !errors.Is(err, cluster.ErrNotDurable) || !errors.Is(err, failure) {
		t.Fatalf("改名后同步失败应按移动成功：%v", err)
	}
	if !accountDirectoryComplete(filepath.Join(root, id)) {
		t.Fatal("账户目录应已到位")
	}
	assertNoPath(t, incoming, "迁入")
}

// TestAccountStoreMoveOutDirectory 号池外的账户目录迁出：改名到位、原目录不在；账户文件锁被占用时按正在使用报错；目录不存在、目标已存在
// 时报错且什么也不动；错误文案不带绝对路径
func TestAccountStoreMoveOutDirectory(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	const id = "unloaded@example.com"
	writeIncomingAccount(t, root, id, id)
	outside := t.TempDir()
	if err := store.MoveOutDirectory("missing@example.com", filepath.Join(outside, "x")); err == nil ||
		strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("目录不存在：%v", err)
	}
	occupied := filepath.Join(outside, "occupied")
	if err := os.Mkdir(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveOutDirectory(id, occupied); !errors.Is(err, cluster.ErrTargetExists) {
		t.Fatalf("目标已存在：%v", err)
	}
	lease, err := store.AcquireMoveIn(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MoveOutDirectory(id, filepath.Join(outside, "dir")); !errors.Is(err, ErrAccountLeased) {
		t.Fatalf("账户文件锁被占用：%v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if !accountDirectoryComplete(filepath.Join(root, id)) {
		t.Fatal("失败时目录应原样")
	}
	if err := store.MoveOutDirectory(id, filepath.Join(outside, "dir")); err != nil {
		t.Fatal(err)
	}
	assertNoPath(t, filepath.Join(root, id), "迁出")
	if !accountDirectoryComplete(filepath.Join(outside, "dir")) {
		t.Fatal("目录应移到目标")
	}
}

// TestAccountStoreMoveErrorsPathless 迁入、迁出的错误文案不带服务器上的绝对路径（残留的说明里的目录写成账户目录名开头），errors.As 照常
func TestAccountStoreMoveErrorsPathless(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	const id = "leftover@example.com"
	if err := os.MkdirAll(filepath.Join(root, id), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, id, "partial"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	incoming := writeIncomingAccount(t, filepath.Join(root, ".incoming"), id+".2", id)
	for name, err := range map[string]error{"预检": store.CheckMoveIn(id), "迁入": store.MoveIn(id, incoming)} {
		var leftover *AccountDirectoryLeftoverError
		if !errors.As(err, &leftover) || strings.Contains(err.Error(), root) ||
			!strings.Contains(err.Error(), filepath.Base(root)+"/"+id) {
			t.Fatalf("%s：残留的说明不应带绝对路径：%v", name, err)
		}
	}
	if err := store.MoveIn(id, filepath.Join(root, ".incoming", "missing.2")); err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("迁入目录不存在：%v", err)
	}
}

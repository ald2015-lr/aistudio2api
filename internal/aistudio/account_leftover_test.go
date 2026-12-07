package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// assertNoPath 确认 path 不存在（没有被写入重新建出来）
func assertNoPath(t *testing.T, path string, step string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s 之后 %s 不应存在（%v）", step, path, err)
	}
}

// assertNoTemporaryAccountDirs 确认账户根目录下没有留下新建账户的临时目录
func assertNoTemporaryAccountDirs(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if matched, _ := filepath.Match(".account-*.tmp", entry.Name()); matched {
			t.Fatalf("不应留下临时目录：%s", entry.Name())
		}
	}
}

// assertAccountFileFormat 确认账户文件的格式与原先相同：两个空格缩进的 JSON、末尾换行、权限 0600
func assertAccountFileFormat(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, bytes.TrimSuffix(data, []byte("\n")), "", "  "); err != nil || indented.String()+"\n" != string(data) {
		t.Fatalf("%s 不是两个空格缩进、末尾换行的 JSON（%v）：%q", filepath.Base(path), err, data[:min(len(data), 80)])
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s 权限不是 0600：%v %v", filepath.Base(path), info.Mode().Perm(), err)
	}
	return data
}

// newLeftoverTestPool 在 root 下新建一个账户并加入账户池
func newLeftoverTestPool(t *testing.T, root string, id string) (*AccountStore, *AccountPool, *Account) {
	t.Helper()
	store := NewAccountStore(root)
	pool := NewAccountPool(nil, 2)
	t.Cleanup(pool.WaitBackground)
	account, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("OLD"))
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Add(account); err != nil {
		t.Fatal(err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	return store, pool, account
}

// TestAtomicWriteExistingDirFile 写进已有目录：内容完整、权限 0600、不留临时文件，覆盖时整份替换；并发写入与读取时读到的始终是
// 某一次完整写入的内容；所在目录不存在时报错（no such file or directory），不把目录建出来；atomicWriteFile 照旧建目录
func TestAtomicWriteExistingDirFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, accountConfigName)
	for _, content := range []string{"{\n  \"a\": 1\n}\n", "{}\n"} {
		if err := atomicWriteExistingDirFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Fatalf("内容 %q（%v），期望 %q", data, err, content)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("权限 = %v（%v）", info.Mode().Perm(), err)
	}

	// 并发：4 个写入者各写 50 次 64 KiB 的整块，读取者一直读，读到的必须是某一块完整内容
	const size = 64 << 10
	var writers sync.WaitGroup
	var done atomic.Bool
	var partial atomic.Value
	reader := make(chan struct{})
	go func() {
		defer close(reader)
		for !done.Load() {
			data, err := os.ReadFile(path)
			if err != nil {
				partial.Store(err.Error())
				return
			}
			if len(data) == size && bytes.Count(data, data[:1]) == size {
				continue
			}
			if string(data) != "{}\n" {
				partial.Store(fmt.Sprintf("读到不完整的内容：%d 字节", len(data)))
				return
			}
		}
	}()
	for writer := range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for round := range 50 {
				if err := atomicWriteExistingDirFile(path, bytes.Repeat([]byte{byte('a' + writer*50%26 + round%26)}, size), 0o600); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	writers.Wait()
	done.Store(true)
	<-reader
	if message := partial.Load(); message != nil {
		t.Fatal(message)
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 {
		t.Fatalf("目录里应只剩目标文件，得到 %d 项（%v）", len(entries), err)
	}

	// 目标是一个目录（改名失败）：报错，原有的目录不变，不留临时文件
	blocked := filepath.Join(directory, "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteExistingDirFile(blocked, []byte("x"), 0o600); err == nil {
		t.Fatal("目标是目录时应报错")
	}
	if info, err := os.Stat(blocked); err != nil || !info.IsDir() {
		t.Fatalf("改名失败后原来的目录应保留：%v", err)
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 2 {
		t.Fatalf("改名失败后不应留下临时文件，目录里有 %d 项", len(entries))
	}

	gone := filepath.Join(directory, "deleted@example.com")
	if err := atomicWriteExistingDirFile(filepath.Join(gone, accountConfigName), []byte("{}\n"), 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("目录不存在时应报 no such file or directory，得到 %v", err)
	}
	assertNoPath(t, gone, "atomicWriteExistingDirFile")
	if err := atomicWriteFile(filepath.Join(gone, accountConfigName), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("atomicWriteFile 照旧建目录：%v", err)
	}
}

// TestAccountFilesNotRecreatedAfterExternalDelete 账户目录在程序外被删除（rsync 整体替换、手工删除）之后，租约内保存配置、
// Cookie 合并、运行态写盘与各写盘函数都报错，不把目录建回来（原先 SaveConfig 不核对就写，留下只有 account.json 的目录）；
// 删除之后同一邮箱重新添加成功
func TestAccountFilesNotRecreatedAfterExternalDelete(t *testing.T) {
	root := t.TempDir()
	const id = "alice@example.com"
	store, pool, account := newLeftoverTestPool(t, root, id)
	lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: id})
	if err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	generation := account.authGeneration
	pool.mu.Unlock()
	if err := os.RemoveAll(account.Directory); err != nil {
		t.Fatal(err)
	}

	config := account.Config
	config.Timezone = "UTC"
	if err := lease.SaveConfig(config); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("SaveConfig 应返回 ErrAccountNotFound，得到 %v", err)
	}
	assertNoPath(t, account.Directory, "SaveConfig")
	if account.Config.Timezone == "UTC" {
		t.Fatal("没有写成的配置不应进内存")
	}
	if err := lease.ReplaceCookies(testStorageState("NEW").Cookies); err == nil {
		t.Fatal("ReplaceCookies 应报错")
	}
	assertNoPath(t, account.Directory, "ReplaceCookies")
	if written, err := pool.MergeBrowserCookies(id, generation, testStorageState("NEW2").Cookies); written {
		t.Fatalf("MergeBrowserCookies 不应写入（%v）", err)
	}
	assertNoPath(t, account.Directory, "MergeBrowserCookies")
	if _, err := pool.updateRuntime(id, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		state.Cooldowns["probe"] = CooldownState{Until: time.Now().Add(time.Minute)}
		return true, nil, nil
	}); err == nil {
		t.Fatal("updateRuntime 应报错")
	}
	assertNoPath(t, account.Directory, "updateRuntime")

	// 核对之后、写盘之前目录才被删除（竞态）：写盘函数本身也不建目录
	account.storageMu.Lock()
	err = account.writeStorageLocked(testStorageState("RACE"))
	account.storageMu.Unlock()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("writeStorageLocked 应报 no such file or directory，得到 %v", err)
	}
	if err := writeAccountConfig(account.ConfigPath, config); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("writeAccountConfig 应报 no such file or directory，得到 %v", err)
	}
	if err := writeRuntime(account.RuntimePath, emptyRuntimeState()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("writeRuntime 应报 no such file or directory，得到 %v", err)
	}
	assertNoPath(t, account.Directory, "写盘函数")
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	assertNoPath(t, account.Directory, "归还租约")

	// 同一邮箱重新添加：账户池仍有旧账户（目录扫描还没移出）不影响新建目录
	created, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("AGAIN"))
	if err != nil {
		t.Fatalf("删除后同一邮箱重新添加应成功，得到 %v", err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	if value := diskSAPISID(t, created.StoragePath); value != "AGAIN" {
		t.Fatalf("新账户的认证文件 = %q", value)
	}
	assertNoTemporaryAccountDirs(t, root)
}

// TestRecreateAfterDeleteWithLateWrites 经账户池删除账户（与管理页删除相同）之后，旧账户对象上迟到的写盘（认证文件、配置、运行态）
// 都报错、不建回目录，同一邮箱重新添加成功，新账户可以载入
func TestRecreateAfterDeleteWithLateWrites(t *testing.T) {
	root := t.TempDir()
	const id = "bob@example.com"
	store, pool, account := newLeftoverTestPool(t, root, id)
	removed, err := pool.Remove(id, store.Delete)
	if err != nil || removed != account {
		t.Fatalf("删除账户失败：%v", err)
	}
	assertNoPath(t, account.Directory, "删除账户")
	account.storageMu.Lock()
	err = account.writeStorageLocked(testStorageState("LATE"))
	account.storageMu.Unlock()
	if err == nil {
		t.Fatal("删除后迟到的认证文件写盘应报错")
	}
	if err := writeAccountConfig(account.ConfigPath, account.Config); err == nil {
		t.Fatal("删除后迟到的 account.json 写盘应报错")
	}
	if err := writeRuntime(account.RuntimePath, emptyRuntimeState()); err == nil {
		t.Fatal("删除后迟到的运行态写盘应报错")
	}
	assertNoPath(t, account.Directory, "迟到的写盘")
	created, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("AGAIN"))
	if err != nil {
		t.Fatalf("删除后同一邮箱重新添加应成功，得到 %v", err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load()
	if err != nil || len(loaded) != 1 || loaded[0].ID != id || diskSAPISID(t, created.StoragePath) != "AGAIN" {
		t.Fatalf("重新添加的账户载入 = %d 个（%v）", len(loaded), err)
	}
}

// TestCreateRemovesEmptyAccountDirectory 同一邮箱的目录还在但是空的：删掉后照常新建（原先到改名时报 file exists），
// 新目录里只有 account.json 与认证文件，不留临时目录
func TestCreateRemovesEmptyAccountDirectory(t *testing.T) {
	root := t.TempDir()
	const id = "carol@example.com"
	if err := os.Mkdir(filepath.Join(root, id), 0o755); err != nil {
		t.Fatal(err)
	}
	store := NewAccountStore(root)
	account, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("NEW"))
	if err != nil {
		t.Fatalf("空目录时应新建成功，得到 %v", err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(account.Directory)
	if err != nil || len(entries) != 2 || entries[0].Name() != accountConfigName || entries[1].Name() != storageStateName {
		t.Fatalf("新账户目录内容 = %v（%v）", entries, err)
	}
	if value := diskSAPISID(t, account.StoragePath); value != "NEW" {
		t.Fatalf("认证文件 = %q", value)
	}
	assertNoTemporaryAccountDirs(t, root)
}

// TestCreateRejectsLeftoverAccountDirectory 同一邮箱的目录里有别的东西（只剩运行态、缓存子目录、Key 记录等）或同名的不是目录：
// 返回 AccountDirectoryLeftoverError（管理接口 409、列出残留项，不是 ErrAccountExists），不自动删除，不留临时目录；
// account.json 与认证文件都在的完整账户目录照旧返回 ErrAccountExists（只有其中一个的见 TestCreateRejectsIncompleteAccountDirectory）
func TestCreateRejectsLeftoverAccountDirectory(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)

	const id = "dave@example.com"
	directory := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(directory, "camoufox-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{runtimeStateName, "studio-key.json"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("NEW"))
	var leftover *AccountDirectoryLeftoverError
	if publish != nil || !errors.As(err, &leftover) || errors.Is(err, ErrAccountExists) {
		t.Fatalf("有残留的目录应返回 AccountDirectoryLeftoverError，得到 %v", err)
	}
	if leftover.ID != id || strings.Join(leftover.Entries, ",") != "camoufox-cache,runtime-state.json,studio-key.json" ||
		leftover.HTTPStatus() != http.StatusConflict || leftover.ErrorCode() != "account_directory_leftover" {
		t.Fatalf("残留说明 = %+v", leftover)
	}
	message := err.Error()
	for _, want := range []string{id, directory, "camoufox-cache、runtime-state.json、studio-key.json", "手工删除"} {
		if !strings.Contains(message, want) {
			t.Fatalf("说明里应有 %q：%s", want, message)
		}
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 3 {
		t.Fatalf("残留不应被删除：%v（%v）", entries, err)
	}

	// 残留项多于 5 个时只列前 5 个，另说总数
	const many = "erin@example.com"
	for index := range 7 {
		if err := os.MkdirAll(filepath.Join(root, many, fmt.Sprintf("leftover-%d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = store.Create(DefaultAccountConfig(many), testStorageState("NEW"))
	if !errors.As(err, &leftover) || !strings.Contains(err.Error(), "leftover-4 等 7 项") || strings.Contains(err.Error(), "leftover-5") {
		t.Fatalf("残留项多时的说明 = %v", err)
	}

	// 同名的是普通文件或符号链接：同样报残留，不删除
	const file = "frank@example.com"
	if err := os.WriteFile(filepath.Join(root, file), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const link = "grace@example.com"
	if err := os.Symlink(t.TempDir(), filepath.Join(root, link)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{file, link} {
		_, _, err = store.Create(DefaultAccountConfig(name), testStorageState("NEW"))
		if !errors.As(err, &leftover) || !leftover.NotDirectory || !strings.Contains(err.Error(), "不是目录") {
			t.Fatalf("%s：同名的不是目录时应报残留，得到 %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Fatalf("%s 不应被删除：%v", name, err)
		}
	}

	// account.json 与认证文件都在：已存在的账户（目录扫描能载入它）
	const existing = "heidi@example.com"
	if err := os.MkdirAll(filepath.Join(root, existing), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{accountConfigName, storageStateName} {
		if err := os.WriteFile(filepath.Join(root, existing, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.Create(DefaultAccountConfig(existing), testStorageState("NEW")); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("account.json 与认证文件都在时应返回 ErrAccountExists，得到 %v", err)
	}
	assertNoTemporaryAccountDirs(t, root)
}

// TestCreateRejectsIncompleteAccountDirectory 同一邮箱的目录里只有 account.json 或只有认证文件（旧版本删除账户后写回配置留下的
// 只有 account.json 的目录、外部同步只拷了一个文件）：目录扫描要两个文件都在才载入，它永远载入不了，所以不按已存在的账户报
// ErrAccountExists（管理端会提示“目录扫描会自动载入它”），返回 AccountDirectoryLeftoverError：Missing 为缺的那个文件，说明里写明有哪个、
// 缺哪个、列出目录内容、外部同步没完成时稍后再试，否则手工删除；不自动删除。检查之后两个文件都写好了（外部同步刚好完成）时按已存在的
// 账户报 ErrAccountExists
func TestCreateRejectsIncompleteAccountDirectory(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)
	for _, test := range []struct {
		id      string
		files   []string
		missing string
		wants   []string
	}{
		{
			id: "ivy@example.com", files: []string{accountConfigName}, missing: storageStateName,
			wants: []string{"账户目录不完整: ivy@example.com", "里有 account.json、没有 storage-state.json，目录扫描载入不了它；目录里有 account.json）",
				"旧版本在账户目录被删除后写回配置", "外部同步没完成时稍后再试", "手工删除这个目录"},
		},
		{
			id: "jack@example.com", files: []string{runtimeStateName, storageStateName}, missing: accountConfigName,
			wants: []string{"账户目录不完整: jack@example.com", "里有 storage-state.json、没有 account.json，目录扫描载入不了它；目录里有 runtime-state.json、storage-state.json）",
				"外部同步没完成时稍后再试", "手工删除这个目录"},
		},
	} {
		directory := filepath.Join(root, test.id)
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range test.files {
			if err := os.WriteFile(filepath.Join(directory, name), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, publish, err := store.Create(DefaultAccountConfig(test.id), testStorageState("NEW"))
		var leftover *AccountDirectoryLeftoverError
		if publish != nil || !errors.As(err, &leftover) || errors.Is(err, ErrAccountExists) {
			t.Fatalf("%s：不完整的账户目录应返回 AccountDirectoryLeftoverError、不是 ErrAccountExists，得到 %v", test.id, err)
		}
		if leftover.Missing != test.missing || leftover.NotDirectory || strings.Join(leftover.Entries, ",") != strings.Join(test.files, ",") ||
			leftover.HTTPStatus() != http.StatusConflict || leftover.ErrorCode() != "account_directory_leftover" {
			t.Fatalf("%s：残留说明 = %+v", test.id, leftover)
		}
		message := err.Error()
		for _, want := range append(test.wants, directory) {
			if !strings.Contains(message, want) {
				t.Fatalf("%s：说明里应有 %q：%s", test.id, want, message)
			}
		}
		if test.missing == accountConfigName && strings.Contains(message, "旧版本") {
			t.Fatalf("%s：只有认证文件时不应提旧版本留下的 account.json：%s", test.id, message)
		}
		if entries, err := os.ReadDir(directory); err != nil || len(entries) != len(test.files) {
			t.Fatalf("%s：不完整的目录不应被删除：%v（%v）", test.id, entries, err)
		}
	}
	assertNoTemporaryAccountDirs(t, root)

	// 检查之后外部同步补齐了另一个文件：按已存在的账户处理
	completed := filepath.Join(root, "ivy@example.com")
	if err := os.WriteFile(filepath.Join(completed, storageStateName), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := clearAccountDirectory("ivy@example.com", completed); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("两个文件都在时应返回 ErrAccountExists，得到 %v", err)
	}
	if _, _, err := store.Create(DefaultAccountConfig("ivy@example.com"), testStorageState("NEW")); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("补齐之后应按已存在的账户返回 ErrAccountExists，得到 %v", err)
	}
}

// TestConcurrentCreateSameEmail 同一邮箱并发新建（两个浏览器登录窗口、Chrome 导入与浏览器登录撞上），同名的空目录还在：每轮恰好一个
// 建成，其余只拿到 ErrAccountExists 或 ErrAccountLeased，不拿到带服务器绝对路径的底层错误，不留临时目录，建成的目录是完整的账户。
// 两种节奏都试：建成的一方一直持有发布租约（输家在发布租约上失败），或建成后立即归还（输家走到改名）。原先检查空目录时另一方刚好把它删掉，
// 报“读取账户目录: readdirent …: no such file or directory”；输家走到改名时报“保存账户目录: rename …: file exists”；输家看到空目录、
// 删除之前另一方已删掉空目录并改名到位时报“删除空的账户目录: remove …: directory not empty”（只在负载下偶发，确定的时序见
// TestCreateRechecksChangedAccountDirectory）
func TestConcurrentCreateSameEmail(t *testing.T) {
	const id = "race@example.com"
	for _, releaseAtOnce := range []bool{false, true} {
		for round := range 40 {
			root := t.TempDir()
			directory := filepath.Join(root, id)
			if err := os.Mkdir(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			store := NewAccountStore(root)
			var (
				wg       sync.WaitGroup
				mu       sync.Mutex
				leases   []*AccountPublishLease
				failures []error
			)
			start := make(chan struct{})
			for worker := range 6 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, lease, err := store.Create(DefaultAccountConfig(id), testStorageState(fmt.Sprintf("NEW-%d", worker)))
					if err == nil && releaseAtOnce {
						err = lease.Release()
					}
					mu.Lock()
					defer mu.Unlock()
					if lease != nil {
						leases = append(leases, lease)
					}
					if err != nil {
						failures = append(failures, err)
					}
				}()
			}
			close(start)
			wg.Wait()
			for _, lease := range leases {
				if err := lease.Release(); err != nil {
					t.Fatal(err)
				}
			}
			if len(leases) != 1 || len(failures) != 5 {
				t.Fatalf("立即归还=%v 第 %d 轮：建成 %d 个、失败 %d 个（%v），期望恰好建成一个", releaseAtOnce, round, len(leases), len(failures), failures)
			}
			for _, err := range failures {
				if !errors.Is(err, ErrAccountExists) && !errors.Is(err, ErrAccountLeased) {
					t.Fatalf("立即归还=%v 第 %d 轮：输家应拿到 ErrAccountExists 或 ErrAccountLeased，得到 %v", releaseAtOnce, round, err)
				}
			}
			if !accountDirectoryComplete(directory) {
				t.Fatalf("立即归还=%v 第 %d 轮：建成的目录不完整", releaseAtOnce, round)
			}
			if value := diskSAPISID(t, filepath.Join(directory, storageStateName)); !strings.HasPrefix(value, "NEW-") {
				t.Fatalf("立即归还=%v 第 %d 轮：认证文件 = %q", releaseAtOnce, round, value)
			}
			assertNoTemporaryAccountDirs(t, root)
		}
	}
}

// TestCreateRechecksChangedAccountDirectory 新建账户检查同名路径之后、读取目录／删除空目录／改名到位之前同名路径被换掉（同一邮箱并发新建的
// 另一方删掉空目录并把建好的账户改名到位、外部同步写进了文件或刚好完成、空的残留目录被建了回来、换成了文件）：按此刻的状态用检查的同一套
// 规则重新判断——完整的账户报 ErrAccountExists，残留报 AccountDirectoryLeftoverError、不删除，已经不在或是空目录时照常新建；不报带服务器
// 绝对路径的底层错误，不留临时目录，失败时归还发布租约；改名本身失败（临时目录不见了）时只再试一次，报“保存账户目录”。经
// accountDirectoryStepHook 在这几步之前换掉同名路径，不靠负载与运气。原先删除空目录之前另一方已改名到位时报“删除空的账户目录: remove …:
// directory not empty”（TestConcurrentCreateSameEmail 在负载下偶发失败），换成文件时把文件删掉后照常新建；读取之前换成文件时报“读取账户
// 目录: open …: not a directory”；改名之前换成残留、空目录或文件时报“保存账户目录: rename …”
func TestCreateRechecksChangedAccountDirectory(t *testing.T) {
	const id = "race@example.com"
	const (
		otherAccount  = "另一方建好的账户" // 另一方用 Create 删掉空目录、建好并改名到位，持有发布租约到本方返回
		synced        = "外部同步完成"   // account.json 与认证文件都在
		partial       = "外部同步写到一半" // 只有 account.json
		removed       = "目录被删掉"
		emptied       = "空目录被建了回来"
		replaced      = "换成了文件"
		temporaryGone = "临时目录不见了"
	)
	for _, test := range []struct {
		step   string
		change string
	}{
		{"readdir", otherAccount}, {"readdir", partial}, {"readdir", removed}, {"readdir", replaced},
		{"remove", otherAccount}, {"remove", partial}, {"remove", removed}, {"remove", replaced},
		{"rename", synced}, {"rename", partial}, {"rename", emptied}, {"rename", replaced}, {"rename", temporaryGone},
	} {
		t.Run(test.step+"之前"+test.change, func(t *testing.T) {
			root := t.TempDir()
			directory := filepath.Join(root, id)
			if err := os.Mkdir(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			store := NewAccountStore(root)
			var other *AccountPublishLease
			calls := make(map[string]int)
			t.Cleanup(func() { accountDirectoryStepHook = nil })
			accountDirectoryStepHook = func(step string) {
				calls[step]++
				if step != test.step || calls[step] != 1 {
					return
				}
				var err error
				switch test.change {
				case otherAccount:
					_, other, err = store.Create(DefaultAccountConfig(id), testStorageState("OTHER"))
				case synced, partial:
					files := []string{accountConfigName}
					if test.change == synced {
						files = append(files, storageStateName)
					}
					err = os.MkdirAll(directory, 0o700)
					for _, file := range files {
						err = errors.Join(err, os.WriteFile(filepath.Join(directory, file), []byte("{}\n"), 0o600))
					}
				case removed:
					err = os.Remove(directory)
				case emptied:
					err = os.Mkdir(directory, 0o700)
				case replaced:
					if err = os.Remove(directory); errors.Is(err, fs.ErrNotExist) {
						err = nil
					}
					err = errors.Join(err, os.WriteFile(directory, []byte("x"), 0o600))
				case temporaryGone:
					temporaries, _ := filepath.Glob(filepath.Join(root, ".account-*.tmp"))
					if len(temporaries) != 1 {
						t.Fatalf("应有一个临时目录，得到 %v", temporaries)
					}
					err = os.RemoveAll(temporaries[0])
				}
				if err != nil {
					t.Fatalf("换掉同名路径失败：%v", err)
				}
			}
			account, publish, err := store.Create(DefaultAccountConfig(id), testStorageState("NEW"))
			accountDirectoryStepHook = nil
			if calls[test.step] == 0 {
				t.Fatalf("没有走到 %s 这一步", test.step)
			}
			var leftover *AccountDirectoryLeftoverError
			switch test.change {
			case otherAccount, synced:
				if account != nil || publish != nil || !errors.Is(err, ErrAccountExists) {
					t.Fatalf("应返回 ErrAccountExists，得到 %v", err)
				}
				if !accountDirectoryComplete(directory) {
					t.Fatal("已存在的账户目录不应被改动")
				}
				if test.change == otherAccount {
					if value := diskSAPISID(t, filepath.Join(directory, storageStateName)); value != "OTHER" {
						t.Fatalf("另一方的认证文件 = %q", value)
					}
				}
			case partial:
				if account != nil || publish != nil || !errors.As(err, &leftover) || leftover.Missing != storageStateName ||
					strings.Join(leftover.Entries, ",") != accountConfigName {
					t.Fatalf("应返回缺认证文件的 AccountDirectoryLeftoverError，得到 %v", err)
				}
				if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 {
					t.Fatalf("残留不应被删除：%v（%v）", entries, err)
				}
			case replaced:
				if account != nil || publish != nil || !errors.As(err, &leftover) || !leftover.NotDirectory {
					t.Fatalf("应返回同名的不是目录的 AccountDirectoryLeftoverError，得到 %v", err)
				}
				if data, err := os.ReadFile(directory); err != nil || string(data) != "x" {
					t.Fatalf("同名的文件不应被删除：%q（%v）", data, err)
				}
			case removed, emptied:
				if err != nil || account == nil || publish == nil {
					t.Fatalf("应照常新建，得到 %v", err)
				}
				if err := publish.Release(); err != nil {
					t.Fatal(err)
				}
				if value := diskSAPISID(t, account.StoragePath); account.Directory != directory || value != "NEW" {
					t.Fatalf("新账户目录 %s、认证文件 %q", account.Directory, value)
				}
			case temporaryGone:
				if account != nil || publish != nil || errors.Is(err, ErrAccountExists) || errors.As(err, &leftover) ||
					!errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "保存账户目录: rename ") {
					t.Fatalf("改名本身失败时应报“保存账户目录”，得到 %v", err)
				}
				if calls["rename"] != 2 {
					t.Fatalf("改名本身失败时应只再试一次，改名了 %d 次", calls["rename"])
				}
			}
			if other != nil {
				if err := other.Release(); err != nil {
					t.Fatal(err)
				}
			}
			assertNoTemporaryAccountDirs(t, root)
			// 失败时也归还了发布租约：同一账户的租约可以再次取得
			lock, _, err := acquireAccountFileLease(filepath.Join(directory, storageStateName))
			if err != nil {
				t.Fatalf("发布租约没有归还：%v", err)
			}
			if err := lock.Unlock(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestSaveConfigValidatesBeforeWrite SaveConfig 写盘前核对账户文件：都在时照常写入（格式与原先相同）；认证文件被删除时返回
// ErrAccountNotFound，account.json 与内存里的配置都不变
func TestSaveConfigValidatesBeforeWrite(t *testing.T) {
	root := t.TempDir()
	const id = "ivan@example.com"
	_, pool, account := newLeftoverTestPool(t, root, id)
	lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: id})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	config := account.Config
	config.Timezone = "Asia/Shanghai"
	if err := lease.SaveConfig(config); err != nil {
		t.Fatal(err)
	}
	saved := assertAccountFileFormat(t, account.ConfigPath)
	want, _ := json.MarshalIndent(config, "", "  ")
	if string(saved) != string(want)+"\n" {
		t.Fatalf("account.json = %s，期望 %s", saved, want)
	}

	if err := os.Remove(account.StoragePath); err != nil {
		t.Fatal(err)
	}
	changed := config
	changed.Timezone = "UTC"
	if err := lease.SaveConfig(changed); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("认证文件不在时应返回 ErrAccountNotFound，得到 %v", err)
	}
	if data, err := os.ReadFile(account.ConfigPath); err != nil || !bytes.Equal(data, saved) {
		t.Fatalf("没有写成时 account.json 不应改变：%s（%v）", data, err)
	}
	if account.Config.Timezone != "Asia/Shanghai" {
		t.Fatalf("没有写成时内存里的配置不应改变：%q", account.Config.Timezone)
	}
}

// TestAccountFileFormatsUnchanged 改用不建目录的写法后账户目录里三种文件的格式不变：新建、保存配置、Cookie 合并与运行态写盘写出的
// account.json、storage-state.json、runtime-state.json 都是两个空格缩进、末尾换行的 JSON，权限 0600；认证文件与 encodeStorageState
// 逐字节相同
func TestAccountFileFormatsUnchanged(t *testing.T) {
	root := t.TempDir()
	const id = "judy@example.com"
	_, pool, account := newLeftoverTestPool(t, root, id)
	assertAccountFileFormat(t, account.ConfigPath)
	assertAccountFileFormat(t, account.StoragePath)
	lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: id})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err := lease.ReplaceCookies([]StateCookie{{Name: "NID", Value: "fresh", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"}}); err != nil {
		t.Fatal(err)
	}
	stored := assertAccountFileFormat(t, account.StoragePath)
	state, err := LoadStorageState(account.StoragePath)
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := encodeStorageState(state); err != nil || !bytes.Equal(encoded, stored) {
		t.Fatalf("认证文件与 encodeStorageState 不一致（%v）", err)
	}
	if value, ok := state.CookieValue("NID", aiStudioOrigin+"/", time.Now()); !ok || value != "fresh" {
		t.Fatalf("合并的 Cookie 没有写盘：%q", value)
	}
	if _, err := pool.updateRuntime(id, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		state.Cooldowns["format"] = CooldownState{Until: time.Now().Add(time.Minute)}
		return true, nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	runtime := assertAccountFileFormat(t, account.RuntimePath)
	if !strings.Contains(string(runtime), `"format"`) {
		t.Fatalf("运行态没有写盘：%s", runtime)
	}
}

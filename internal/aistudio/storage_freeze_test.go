package aistudio

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// TestFreezeStorageWrites 冻结认证文件写入之后（生成服务关闭、写停服记录之前，见 FreezeStorageWrites）：还在收尾的请求写回的 Cookie、
// 浏览器 Cookie 与 localStorage 都不写文件，也不改记下的文件状态（停服记录按它写出）；冻结前暂存的轮换 Cookie 不再由计时写出；
// 保存新登录与续签提交返回 ErrStorageWritesFrozen，不推进认证代际、不调用续签；冻结之后才加入账户池的账户同样冻结。
// 在 synctest 气泡里按假时钟走：ageStorage 按假时钟把修改时间改到 29 秒前，暂存的计时正好还剩 1 秒，到冻结之前假时钟不前进，
// 冻结之后的 1.2 秒 sleep 让假时钟越过计时到期。原先按墙钟计，ageStorage 到第二次 ReplaceCookies 之间停顿 1 秒以上时 30 秒已过、
// s2 立即写出；ReplaceCookies 之后到冻结之间停顿 1 秒以上时暂存在冻结之前就由计时写出，CI 上会偶发失败
func TestFreezeStorageWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const accountID = "alice@example.com"
		pool := testPoolWithAccount(t, accountID)
		lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: accountID})
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		path := lease.Account().StoragePath
		// 冻结之前：第一次带上轮换 Cookie 立即写，30 秒内只有轮换 Cookie 变化时暂存（计时约 1 秒后写出）
		if err := lease.ReplaceCookies(rotatingTestCookies("OLD", "s1")); err != nil {
			t.Fatal(err)
		}
		ageStorage(t, path, rotatingCookieWriteInterval-time.Second)
		if err := lease.ReplaceCookies(rotatingTestCookies("OLD", "s2")); err != nil {
			t.Fatal(err)
		}
		if diskCookie(t, path, "SIDCC") != "s1" {
			t.Fatal("30 秒内只有轮换 Cookie 变化时应暂存")
		}
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		stamp, synced := pool.StorageFileStampOf(accountID)
		if !synced {
			t.Fatal("写过认证文件后应记下文件状态")
		}
		generation := pool.AuthGeneration(accountID)
		if pool.StorageWritesFrozen() {
			t.Fatal("冻结之前不应报告已冻结")
		}

		pool.FreezeStorageWrites()
		if !pool.StorageWritesFrozen() {
			t.Fatal("冻结之后应报告已冻结")
		}
		// 在途请求的写回：Set-Cookie 里的非轮换 Cookie、浏览器 Cookie、localStorage、暂存写出，都不写文件
		if err := lease.MergeSetCookieHeaders([]string{"NID=late; Domain=.google.com; Path=/; Secure; HttpOnly"}, aiStudioOrigin+"/", time.Now()); err != nil {
			t.Fatalf("冻结后的写回应安静丢弃，err=%v", err)
		}
		if err := lease.ReplaceCookies(rotatingTestCookies("OLD", "s3")); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.MergeBrowserCookies(accountID, generation, []StateCookie{{
			Name: "NID", Value: "browser", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.MergeBrowserLocalStorage(accountID, generation, StorageOrigin{
			Origin: BrowserLocalStorageOrigin, LocalStorage: []StorageItem{{Name: "late", Value: "1"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := pool.FlushDeferredStorage(accountID); err != nil {
			t.Fatal(err)
		}
		if err := pool.FlushAllDeferredStorage(); err != nil {
			t.Fatal(err)
		}
		// 冻结前暂存的计时（约 1 秒）到期也不写出
		time.Sleep(1200 * time.Millisecond)
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
			t.Fatalf("冻结之后认证文件不应再被改动：修改时间 %s → %s，大小 %d → %d", before.ModTime(), after.ModTime(), before.Size(), after.Size())
		}
		if diskCookie(t, path, "SIDCC") != "s1" || diskCookie(t, path, "NID") != "" {
			t.Fatal("冻结之后的写回不应落盘")
		}
		if current, ok := pool.StorageFileStampOf(accountID); !ok || current != stamp {
			t.Fatalf("冻结之后记下的文件状态不应改变：%+v → %+v", stamp, current)
		}
		// 保存新登录与续签提交：返回 ErrStorageWritesFrozen，不只改内存
		if err := lease.SaveStorageState(testStorageState("NEW")); !errors.Is(err, ErrStorageWritesFrozen) {
			t.Fatalf("冻结之后保存新登录应返回 ErrStorageWritesFrozen，err=%v", err)
		}
		if err := lease.SaveLoadedStorageState(testStorageState("NEW"), StorageDigest{}); !errors.Is(err, ErrStorageWritesFrozen) {
			t.Fatalf("冻结之后载入新文件应返回 ErrStorageWritesFrozen，err=%v", err)
		}
		updated := false
		err = lease.RefreshStorageState(func(*StorageState) error {
			updated = true
			return nil
		}, func() (func(bool), error) { return func(bool) {}, nil })
		if !errors.Is(err, ErrStorageWritesFrozen) || updated {
			t.Fatalf("冻结之后续签应返回 ErrStorageWritesFrozen 且不续签：err=%v updated=%t", err, updated)
		}
		if pool.AuthGeneration(accountID) != generation || diskSAPISID(t, path) != "OLD" {
			t.Fatal("冻结之后不应推进认证代际，也不应写入新登录")
		}

		// 冻结之后才加入账户池的账户同样冻结
		store := NewAccountStore(t.TempDir())
		late, publish, err := store.Create(DefaultAccountConfig("bob@example.com"), testStorageState("BOB"))
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.Add(late); err != nil {
			t.Fatal(err)
		}
		if err := publish.Release(); err != nil {
			t.Fatal(err)
		}
		lateLease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "bob@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		defer lateLease.Release()
		if err := lateLease.SaveStorageState(testStorageState("BOB2")); !errors.Is(err, ErrStorageWritesFrozen) {
			t.Fatalf("冻结之后加入的账户同样不能保存新登录，err=%v", err)
		}
		if diskSAPISID(t, late.StoragePath) != "BOB" {
			t.Fatal("冻结之后加入的账户的认证文件不应改动")
		}
	})
}

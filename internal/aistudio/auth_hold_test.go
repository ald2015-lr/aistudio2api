package aistudio

import (
	"context"
	"errors"
	"testing"
)

// TestAuthHoldKeepsAuthRequired 需要登录保持（app 按持久记录认定重启前浏览器判定需要登录）：挂上后就绪账户改为需要登录、原因为保持的原因；
// 租约路径确认有效（MarkAuthenticationValid）不放开；只撤下保持不改状态；ReleaseAuthRequired 按认证状态改回就绪；管理员级的就绪操作
// （MarkReady）撤下保持
func TestAuthHoldKeepsAuthRequired(t *testing.T) {
	const accountID = "hold@example.com"
	const reason = "需要重新登录（重启前已判定 · 来源=启动）：隔离登录态失效"
	pool := testPoolWithAccount(t, accountID)
	changed, err := pool.SetAuthHold(accountID, reason)
	if err != nil || !changed {
		t.Fatalf("挂上保持应改为需要登录：changed=%t err=%v", changed, err)
	}
	status, _ := pool.StatusOf(accountID)
	if status.State != AccountAuthRequired || status.Message != reason || pool.AuthHold(accountID) != reason {
		t.Fatalf("挂上保持后 %+v，保持=%q", status, pool.AuthHold(accountID))
	}
	if reasons := pool.UnschedulableSet([]string{accountID}); reasons[accountID] != UnschedulableAuthRequired {
		t.Fatalf("挂着保持的账户应不可调度：%v", reasons)
	}
	// 租约路径确认有效不放开（复核、请求成功只能经 app 的显式事件放开）
	lease, err := pool.AcquireAccount(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.MarkAuthenticationValid(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountAuthRequired {
		t.Fatalf("租约确认有效不应放开保持，实际 %s", status.State)
	}
	// 再挂一次：原因是上一次保持写入的，换成新的原因（不算状态变化）
	const renewed = "需要重新登录（来源=后台复核）：隔离登录态失效"
	if changed, _ := pool.SetAuthHold(accountID, renewed); changed {
		t.Fatal("已是需要登录时再挂保持不应有状态变化")
	}
	if status, _ := pool.StatusOf(accountID); status.Message != renewed || pool.AuthHold(accountID) != renewed {
		t.Fatalf("原因是上一次保持写入的应换成新的原因，实际 %q 保持=%q", status.Message, pool.AuthHold(accountID))
	}
	released, err := pool.ReleaseAuthRequired(accountID)
	if err != nil || !released {
		t.Fatalf("放开应改回就绪：released=%t err=%v", released, err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountReady || status.Message != "" || pool.AuthHold(accountID) != "" {
		t.Fatalf("放开后 %+v", status)
	}
	if released, _ := pool.ReleaseAuthRequired(accountID); released {
		t.Fatal("已就绪的账户再放开不应算由需要登录变为就绪")
	}
	// 只撤下保持：状态不变，之后租约确认有效照常改回就绪
	if _, err := pool.SetAuthHold(accountID, reason); err != nil {
		t.Fatal(err)
	}
	if changed, err := pool.SetAuthHold(accountID, ""); err != nil || changed {
		t.Fatalf("撤下保持不改状态：changed=%t err=%v", changed, err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountAuthRequired {
		t.Fatalf("撤下保持后状态应保持需要登录，实际 %s", status.State)
	}
	lease, err = pool.AcquireAccount(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(lease.MarkAuthenticationValid(), lease.Release()); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountReady {
		t.Fatalf("没有保持时租约确认有效应改回就绪，实际 %s", status.State)
	}
	// MarkReady（管理验证通过、浏览器登录等）撤下保持
	if _, err := pool.SetAuthHold(accountID, reason); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkReady(accountID); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountReady || pool.AuthHold(accountID) != "" {
		t.Fatalf("MarkReady 后 %+v，保持=%q", status, pool.AuthHold(accountID))
	}
	if _, err := pool.SetAuthHold("missing@example.com", reason); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("账户不存在时应返回 ErrAccountNotFound，实际 %v", err)
	}
	if _, err := pool.ReleaseAuthRequired("missing@example.com"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("账户不存在时应返回 ErrAccountNotFound，实际 %v", err)
	}
}

// TestAuthHoldRefreshesOwnReason 挂保持时账户行的原因：重启恢复时保持写入的原因（“重启前已判定 · 来源=启动 · <旧时间>”），后台复核再次
// 确认登录页后换成新的来源与时间；本次运行内标记写下的原因（如 Worker 启动的原错误）不是保持写入的，不改；撤下保持后再挂也不改
func TestAuthHoldRefreshesOwnReason(t *testing.T) {
	const restoredID, markedID = "hold-restored@example.com", "hold-marked@example.com"
	const restored = "需要重新登录（重启前已判定 · 来源=启动 · 2026-12-05T18:00:00Z）：隔离登录态失效"
	const reviewed = "需要重新登录（来源=后台复核 · 2026-12-07T18:00:00Z）：隔离登录态失效"
	pool := testPoolWithAccount(t, restoredID)
	other := testPoolWithAccount(t, markedID)
	if changed, err := pool.SetAuthHold(restoredID, restored); err != nil || !changed {
		t.Fatalf("重启恢复挂保持应改为需要登录：changed=%t err=%v", changed, err)
	}
	if changed, err := pool.SetAuthHold(restoredID, reviewed); err != nil || changed {
		t.Fatalf("再挂保持不应有状态变化：changed=%t err=%v", changed, err)
	}
	if status, _ := pool.StatusOf(restoredID); status.State != AccountAuthRequired || status.Message != reviewed {
		t.Fatalf("恢复时写入的原因应换成复核的原因：%+v", status)
	}
	const raw = "隔离登录态失效 url=https://accounts.google.com/v3/signin/identifier"
	if err := other.MarkAuthRequired(markedID, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := other.SetAuthHold(markedID, reviewed); err != nil {
		t.Fatal(err)
	}
	if status, _ := other.StatusOf(markedID); status.Message != raw {
		t.Fatalf("本次运行内标记写下的原因不是保持写入的，不改：%q", status.Message)
	}
	if _, err := pool.SetAuthHold(restoredID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.SetAuthHold(restoredID, restored); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(restoredID); status.Message != reviewed {
		t.Fatalf("撤下保持后原因不再算保持写入的，再挂不改：%q", status.Message)
	}
}

// TestAuthHoldSurvivesEnable 停用账户挂上保持只记下、状态仍是停用；启用（SetEnabled、SaveConfig）时推导为需要登录、原因为保持的原因，
// 不按登录 Cookie 推导成就绪；停用期间 MarkReady（验证通过）撤下保持后启用为就绪
func TestAuthHoldSurvivesEnable(t *testing.T) {
	const accountID = "hold-disabled@example.com"
	const reason = "需要重新登录（重启前已判定 · 来源=管理验证）"
	pool := testPoolWithAccount(t, accountID)
	if _, _, err := pool.SetEnabled(accountID, false); err != nil {
		t.Fatal(err)
	}
	if changed, err := pool.SetAuthHold(accountID, reason); err != nil || changed {
		t.Fatalf("停用账户挂保持不改状态：changed=%t err=%v", changed, err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountDisabled {
		t.Fatalf("停用账户挂保持后应仍是停用，实际 %s", status.State)
	}
	if _, _, err := pool.SetEnabled(accountID, true); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountAuthRequired || status.Message != reason {
		t.Fatalf("启用挂着保持的账户应推导为需要登录：%+v", status)
	}
	// SaveConfig 同一推导
	lease, err := pool.AcquireAccount(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	value := lease.Account().Config
	value.Enabled = false
	if err := lease.SaveConfig(value); err != nil {
		t.Fatal(err)
	}
	value.Enabled = true
	if err := lease.SaveConfig(value); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountAuthRequired || status.Message != reason {
		t.Fatalf("SaveConfig 启用挂着保持的账户应推导为需要登录：%+v", status)
	}
	// 停用期间验证通过（MarkReady）：撤下保持，启用为就绪
	if _, _, err := pool.SetEnabled(accountID, false); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkReady(accountID); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountDisabled || pool.AuthHold(accountID) != "" {
		t.Fatalf("停用账户 MarkReady 后应仍停用、撤下保持：%+v 保持=%q", status, pool.AuthHold(accountID))
	}
	if _, _, err := pool.SetEnabled(accountID, true); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountReady {
		t.Fatalf("撤下保持后启用应为就绪，实际 %s", status.State)
	}
}

// TestAuthHoldMissingSignatureCookies 认证文件缺签名 Cookie（载入即需要登录、没有原因）的账户挂上保持时写入原因；放开后仍按认证状态推导
// 为需要登录（签名 Cookie 仍缺），不算变为就绪
func TestAuthHoldMissingSignatureCookies(t *testing.T) {
	const accountID = "hold-nosig@example.com"
	store := NewAccountStore(t.TempDir())
	pool := NewAccountPool(nil, 2)
	t.Cleanup(pool.WaitBackground)
	state := StorageState{Cookies: []StateCookie{{
		Name: "NID", Value: "x", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
	}}, Origins: []StorageOrigin{}}
	account, publish, err := store.Create(DefaultAccountConfig(accountID), state)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Add(account); err != nil {
		t.Fatal(err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountAuthRequired || status.Message != "" {
		t.Fatalf("缺签名 Cookie 的账户应载入即需要登录、没有原因：%+v", status)
	}
	const reason = "需要重新登录（重启前已判定）"
	if changed, err := pool.SetAuthHold(accountID, reason); err != nil || changed {
		t.Fatalf("已是需要登录时挂保持不改状态：changed=%t err=%v", changed, err)
	}
	if status, _ := pool.StatusOf(accountID); status.Message != reason {
		t.Fatalf("没有原因时应写入保持的原因，实际 %q", status.Message)
	}
	if released, err := pool.ReleaseAuthRequired(accountID); err != nil || released {
		t.Fatalf("签名 Cookie 仍缺时放开不应变为就绪：released=%t err=%v", released, err)
	}
	if status, _ := pool.StatusOf(accountID); status.State != AccountAuthRequired || pool.AuthHold(accountID) != "" {
		t.Fatalf("放开后应撤下保持、按认证状态仍为需要登录：%+v", status)
	}
}

// TestAuthHeldAccountIDs 挂着需要登录保持的账户（含停用账户）按账户 ID 排序列出，撤下或放开后不再列出（app 据此放开登记表里已没有
// 对应记录的保持）
func TestAuthHeldAccountIDs(t *testing.T) {
	const accountID = "held@example.com"
	pool := testPoolWithAccount(t, accountID)
	if held := pool.AuthHeldAccountIDs(); len(held) != 0 {
		t.Fatalf("没有保持时应为空：%v", held)
	}
	if _, _, err := pool.SetEnabled(accountID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.SetAuthHold(accountID, "需要重新登录（重启前已判定）"); err != nil {
		t.Fatal(err)
	}
	if held := pool.AuthHeldAccountIDs(); len(held) != 1 || held[0] != accountID {
		t.Fatalf("停用账户挂着保持也应列出：%v", held)
	}
	if _, err := pool.ReleaseAuthRequired(accountID); err != nil {
		t.Fatal(err)
	}
	if held := pool.AuthHeldAccountIDs(); len(held) != 0 {
		t.Fatalf("放开后不应再列出：%v", held)
	}
	var empty *AccountPool
	if held := empty.AuthHeldAccountIDs(); held != nil {
		t.Fatalf("nil 账户池应返回 nil：%v", held)
	}
}

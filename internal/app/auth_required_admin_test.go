package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// TestAuthRecordEventsClear 恢复事件清除需要登录记录，不论账户当时是否停用（评审第 3 条）：管理验证通过、浏览器重新登录、Chrome 重新导入、
// 运行中重新上传认证文件。清除按事件本身（验证通过会 ResetModelAccess，不看“标记后成功过”）：撤下保持，启用账户恢复就绪，停用账户之后启用为
// 就绪、不会被恢复成需要登录；停放的疑似（就绪）同样清除、移出停放集合。每次写一行“已清除需要重新登录记录”，来源为事件
func TestAuthRecordEventsClear(t *testing.T) {
	type event struct {
		name   string
		source string
		run    func(t *testing.T, gen *authRestartGen, root string, accountID string)
	}
	events := []event{
		{name: "管理验证通过", source: "管理验证通过", run: func(t *testing.T, gen *authRestartGen, _ string, accountID string) {
			gen.admin.login = &verifyTestLogin{verification: aistudio.LoginVerification{Authenticated: true}}
			gen.service.service = newProbeTestService(nil)
			account, err := gen.admin.VerifyAccount(context.Background(), accountID)
			if err != nil || account.Authenticated == nil || !*account.Authenticated {
				t.Fatalf("验证应通过：%+v err=%v", account, err)
			}
		}},
		{name: "浏览器重新登录", source: "浏览器登录", run: func(t *testing.T, gen *authRestartGen, _ string, accountID string) {
			gen.admin.login = &loginResultLogin{email: accountID, state: authTestState(t, "RELOGIN", false)}
			if _, err := gen.admin.LoginAccount(context.Background(), accountID); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "Chrome 重新导入", source: reauthSourceChrome, run: func(t *testing.T, gen *authRestartGen, _ string, accountID string) {
			if _, err := gen.admin.updateImportedAccount(context.Background(), accountID, authTestState(t, "CHROME", false), reauthSourceChrome); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "运行中重新上传", source: reauthSourceAuthFile, run: func(t *testing.T, gen *authRestartGen, root string, accountID string) {
			path := aistudio.StorageStatePath(filepath.Join(root, accountID))
			if err := aistudio.WriteStorageState(path, authTestState(t, "UPLOADED", false)); err != nil {
				t.Fatal(err)
			}
			stable := time.Now().Add(-time.Minute)
			if err := os.Chtimes(path, stable, stable); err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(gen.admin.pool.LoginSummaries(), func(summary aistudio.AccountLoginSummary) bool {
				return summary.ID == accountID
			})
			if index < 0 {
				t.Fatal("账户不在账户池")
			}
			if !gen.admin.applyLoginUpdate(context.Background(), gen.admin.pool.LoginSummaries()[index]) {
				t.Fatal("应载入新的认证文件")
			}
		}},
	}
	type kind struct {
		name     string
		original string
		setup    func(t *testing.T, gen *authRestartGen, accountID string)
		disabled bool
	}
	kinds := []kind{
		{name: "需要重新登录", original: "需要重新登录/浏览器登录页", setup: markStartupLogin},
		{name: "需要重新登录（停用）", original: "需要重新登录/浏览器登录页", disabled: true, setup: func(t *testing.T, gen *authRestartGen, accountID string) {
			markStartupLogin(t, gen, accountID)
			if _, _, err := gen.admin.pool.SetEnabled(accountID, false); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "停放的疑似", original: "停放的疑似/接口 401", setup: func(t *testing.T, gen *authRestartGen, accountID string) {
			gen.service.recordAuthMark(accountID, accountID, apiMark(authFromGeneration, authFailureError()), time.Now())
		}},
	}
	for _, item := range events {
		for _, state := range kinds {
			t.Run(item.name+"·"+state.name, func(t *testing.T) {
				isolateDisableNotes(t)
				useTempCatalogCacheDir(t)
				root := t.TempDir()
				const accountID = "ev1@example.com"
				writeEnableTestAccount(t, root, accountID, true)
				gen := startAuthRestartGen(t, root)
				if err := gen.admin.onboard.updatePolicy(api.OnboardingPolicy{AutoVerify: false, AutoEnable: false, BatchSize: 10, Concurrency: 3}); err != nil {
					t.Fatal(err)
				}
				state.setup(t, gen, accountID)
				if _, recorded := gen.service.authRequired.entryOf(accountID); !recorded {
					t.Fatal("应有需要登录记录")
				}
				item.run(t, gen, root, accountID)
				pool := gen.admin.pool
				if _, recorded := gen.service.authRequired.entryOf(accountID); recorded || pool.AuthHold(accountID) != "" {
					t.Fatalf("%s 应清除记录与保持", item.name)
				}
				if _, parked := gen.admin.workers.parkedOf(accountID); parked {
					t.Fatal("应移出停放集合")
				}
				if !hasLogContaining(gen.service.requests, "已清除需要重新登录记录 | 原记录="+state.original+" | 来源="+item.source) {
					t.Fatalf("应写清除记录的日志，日志 = %v", gen.logs())
				}
				if status := testStatus(t, pool, accountID); !status.Enabled {
					if _, _, err := pool.SetEnabled(accountID, true); err != nil {
						t.Fatal(err)
					}
				}
				if status := testStatus(t, pool, accountID); status.State != aistudio.AccountReady {
					t.Fatalf("事件之后（停用的启用之后）应为就绪：%+v", status)
				}
			})
		}
	}
}

// markStartupLogin 让账户像 Worker 启动停在 Google 登录页那样记为需要重新登录（浏览器证据，挂上保持）
func markStartupLogin(t *testing.T, gen *authRestartGen, accountID string) {
	t.Helper()
	pool := gen.admin.pool
	if marked, err := gen.admin.workers.markStartupAuthRequired(accountID, pool.AuthGeneration(accountID), time.Now(),
		startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("启动停在登录页应标记：marked=%t err=%v", marked, err)
	}
	if pool.AuthHold(accountID) == "" {
		t.Fatal("需要重新登录的账户应挂着保持")
	}
}

// authAdminTestGen 准备管理页测试：第一代记下几种记录后正常关停，第二代按记录恢复（重启前已判定），之后再记一条本次运行的；
// 返回第二代、账户目录与各账户
func authAdminTestGen(t *testing.T) (*authRestartGen, string, map[string]string) {
	t.Helper()
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	ids := map[string]string{
		"login":   "ad1-login@example.com",
		"parked":  "ad2-parked@example.com",
		"fresh":   "ad3-fresh@example.com",
		"normal":  "ad4-normal@example.com",
		"freshPk": "ad5-fresh-parked@example.com",
	}
	for _, accountID := range ids {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	markStartupLogin(t, first, ids["login"])
	// 目录同步 401 经复核仍失效：接口证据，重启后停放
	parked := ids["parked"]
	if marked, err := first.admin.pool.MarkAuthenticationRequiredIfGeneration(parked, first.admin.pool.AuthGeneration(parked), time.Now(),
		authFailureError().Error()); err != nil || !marked {
		t.Fatalf("标需要登录 marked=%t err=%v", marked, err)
	}
	first.service.noteAuthRequired(parked, parked, apiMark(authFromCatalog, authFailureError()))
	first.shutdown(t)
	// 第一代的记录要严格早于第二代按记录恢复的时刻（authRecordRestored）：在 synctest 气泡里（TestAuthRecordsAdminFeed）关停与启动
	// 不花假时间，不等的话两者是同一时刻、记录不算重启前已判定；按墙钟走的调用方只多等 5ms
	time.Sleep(5 * time.Millisecond)
	second := startAuthRestartGen(t, root)
	if err := second.admin.onboard.updatePolicy(api.OnboardingPolicy{AutoVerify: false, AutoEnable: false, BatchSize: 10, Concurrency: 3}); err != nil {
		t.Fatal(err)
	}
	// 本次运行内的新记录（不是重启前已判定的）：一条需要重新登录、一条停放的疑似
	time.Sleep(5 * time.Millisecond)
	markStartupLogin(t, second, ids["fresh"])
	second.service.recordAuthMark(ids["freshPk"], ids["freshPk"], apiMark(authFromGeneration, authFailureError()), time.Now())
	return second, root, ids
}

// TestAuthRecordsAdminViews 账户行的记录（auth_record：种类、依据、来源、页面、是否重启前已判定、下次复核）、状态接口的计数
// （auth_records：需要重新登录与停放的疑似，其中重启前已判定的，到期待复核的）与记录列表（按最近一次从新到旧）
func TestAuthRecordsAdminViews(t *testing.T) {
	gen, _, ids := authAdminTestGen(t)
	accounts, err := gen.admin.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]api.AdminAccount, len(accounts))
	for _, account := range accounts {
		byID[account.ID] = account
	}
	login := byID[ids["login"]].AuthRecord
	if login == nil || login.Kind != authKindLogin || login.Basis != authBasisLoginPage || login.Source != "启动" || !login.Restored ||
		login.Page != "accounts.google.com/v3/signin/identifier" || login.ReviewAt.IsZero() {
		t.Fatalf("重启前已判定的需要重新登录：%+v", login)
	}
	if parked := byID[ids["parked"]].AuthRecord; parked == nil || parked.Kind != authKindSuspect || parked.Basis != authBasisAPI ||
		parked.Source != "目录同步" || !parked.Restored || byID[ids["parked"]].State != string(aistudio.AccountReady) {
		t.Fatalf("重启前判定的停放的疑似：%+v %s", parked, byID[ids["parked"]].State)
	}
	if fresh := byID[ids["fresh"]].AuthRecord; fresh == nil || fresh.Restored || fresh.Kind != authKindLogin {
		t.Fatalf("本次运行的需要重新登录不算重启前已判定：%+v", fresh)
	}
	if byID[ids["normal"]].AuthRecord != nil {
		t.Fatal("没有记录的账户不带 auth_record")
	}
	single, err := gen.admin.account(ids["login"])
	if err != nil || single.AuthRecord == nil || !single.AuthRecord.Restored {
		t.Fatalf("单个账户的管理视图也应带记录：%+v err=%v", single.AuthRecord, err)
	}
	status, err := gen.admin.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	records := status.AuthRecords
	if records == nil || records.Login != 2 || records.Parked != 2 || records.RestoredLogin != 1 || records.RestoredParked != 1 {
		t.Fatalf("状态接口的计数：%+v", records)
	}
	list, err := gen.admin.AuthRecords(context.Background())
	if err != nil || len(list) != 4 {
		t.Fatalf("记录列表：%+v err=%v", list, err)
	}
	for index := 1; index < len(list); index++ {
		if list[index].At.After(list[index-1].At) {
			t.Fatalf("记录列表应按最近一次从新到旧：%+v", list)
		}
	}
	if !list[len(list)-1].Restored || list[0].Restored {
		t.Fatalf("最旧的应是重启前已判定的，最新的不是：%+v", list)
	}
}

// TestClearAuthRecordsAdmin 管理页一键解除：没有选择条件、种类不认识时 400；dry_run 只返回个数、不解除；按“重启前已判定”、按种类、
// 按时间范围（最近 N 小时）与全部解除；解除后需要重新登录的账户撤下保持、恢复就绪，停放的移出停放集合；写一行持久的汇总
func TestClearAuthRecordsAdmin(t *testing.T) {
	gen, root, ids := authAdminTestGen(t)
	admin := gen.admin
	ctx := context.Background()
	for _, input := range []api.AuthRecordsClearInput{{}, {Kind: authKindLogin}, {All: true, Kind: "other"}} {
		_, err := admin.ClearAuthRecords(ctx, input)
		var operation *adminOperationError
		if !errors.As(err, &operation) || operation.status != http.StatusBadRequest {
			t.Fatalf("%+v 应按无效请求返回 400，实际 %v", input, err)
		}
	}
	preview, err := admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{RestoredOnly: true, DryRun: true})
	if err != nil || preview.Cleared != 2 || preview.Restored != 2 || preview.Released != 1 {
		t.Fatalf("预览重启前已判定的：%+v err=%v", preview, err)
	}
	if stats := gen.service.authRequired.stats(time.Now(), gen.service.authRestoreAt); stats.login+stats.parked != 4 {
		t.Fatalf("预览不应解除：%+v", stats)
	}
	result, err := admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{RestoredOnly: true, Kind: authKindLogin})
	if err != nil || result.Cleared != 1 || result.Released != 1 {
		t.Fatalf("解除重启前已判定的需要重新登录：%+v err=%v", result, err)
	}
	if status := testStatus(t, admin.pool, ids["login"]); status.State != aistudio.AccountReady || admin.pool.AuthHold(ids["login"]) != "" {
		t.Fatalf("解除后应恢复就绪：%+v", status)
	}
	if _, recorded := gen.service.authRequired.entryOf(ids["parked"]); !recorded {
		t.Fatal("只解除需要重新登录时，停放的疑似不动")
	}
	if !hasLogContaining(gen.service.requests, "已解除需要重新登录记录 | 范围=重启前已判定 | 种类=需要重新登录 | 解除=1 | 其中重启前已判定=1 | 恢复就绪=1") {
		t.Fatalf("应写解除的汇总，日志 = %v", gen.logs())
	}
	// 时间范围与“只解除重启前已判定的”组合：最近 1 小时里只选重启前已判定的那条停放记录，本次运行的不动；确认框分列两部分
	preview, err = admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{
		Since: time.Now().Add(-time.Hour), RestoredOnly: true, Kind: authKindSuspect, DryRun: true,
	})
	if err != nil || preview.Cleared != 1 || preview.Restored != 1 {
		t.Fatalf("最近 1 小时、只要重启前已判定的预览：%+v err=%v", preview, err)
	}
	// 最近 1 小时、不限重启前：本次运行的那条（重启前的那条停放记录的时间也在 1 小时内，一并解除），确认框分列重启前与本次运行的个数
	preview, err = admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{Since: time.Now().Add(-time.Hour), Kind: authKindSuspect, DryRun: true})
	if err != nil || preview.Cleared != 2 || preview.Restored != 1 {
		t.Fatalf("最近 1 小时的预览应分列重启前已判定 1 条：%+v err=%v", preview, err)
	}
	result, err = admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{Since: time.Now().Add(-time.Hour), Kind: authKindSuspect})
	if err != nil || result.Cleared != 2 || result.Restored != 1 || result.Released != 0 {
		t.Fatalf("按时间范围解除停放的疑似：%+v err=%v", result, err)
	}
	if gen.admin.workers.parkedCount() != 0 {
		t.Fatal("停放的疑似解除后应移出停放集合")
	}
	// 时间范围之外的不解除
	result, err = admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{Until: time.Now().Add(-time.Hour)})
	if err != nil || result.Cleared != 0 {
		t.Fatalf("范围之外不应解除：%+v err=%v", result, err)
	}
	// 指定账户（不区分大小写）与全部
	result, err = admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{AccountIDs: []string{" " + strings.ToUpper(ids["fresh"]) + " "}, DryRun: true})
	if err != nil || result.Cleared != 1 || result.Released != 1 {
		t.Fatalf("指定账户的预览：%+v err=%v", result, err)
	}
	result, err = admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{All: true})
	if err != nil || result.Cleared != 1 || result.Released != 1 {
		t.Fatalf("全部解除：%+v err=%v", result, err)
	}
	if stats := gen.service.authRequired.stats(time.Now(), time.Time{}); stats.login+stats.parked != 0 {
		t.Fatalf("应全部解除：%+v", stats)
	}
	if status := testStatus(t, admin.pool, ids["fresh"]); status.State != aistudio.AccountReady {
		t.Fatalf("全部解除后应恢复就绪：%+v", status)
	}
	if !hasLogContaining(gen.service.requests, "已解除需要重新登录记录 | 范围=全部 | 种类=两种 | 解除=1 | 其中重启前已判定=0 | 恢复就绪=1") {
		t.Fatalf("应写解除的汇总，日志 = %v", gen.logs())
	}
	if hasLogContaining(gen.service.requests, "已清除需要重新登录记录 | 原记录=需要重新登录/浏览器登录页 | 来源=管理员解除") {
		t.Fatal("一键解除不应逐个写清除日志")
	}
	// 解除写盘：关停后重启不再恢复
	gen.shutdown(t)
	data, err := os.ReadFile(filepath.Join(root, authRequiredFileName))
	if err != nil || strings.Contains(string(data), "@example.com") {
		t.Fatalf("解除后的记录文件应为空表：%s err=%v", data, err)
	}
}

// TestAuthRecordsThroughRuntimeManager 管理接口经进程级的 runtimeManager 转给当前生成服务：列表与解除都能用（没有转发时接口 404）
func TestAuthRecordsThroughRuntimeManager(t *testing.T) {
	gen, _, ids := authAdminTestGen(t)
	var records api.AuthRecordsService = &runtimeManager{current: &runtimeGeneration{admin: gen.admin}}
	list, err := records.AuthRecords(context.Background())
	if err != nil || len(list) != 4 {
		t.Fatalf("经 runtimeManager 的记录列表：%d 条 err=%v", len(list), err)
	}
	result, err := records.ClearAuthRecords(context.Background(), api.AuthRecordsClearInput{AccountIDs: []string{ids["login"]}})
	if err != nil || result.Cleared != 1 || result.Released != 1 {
		t.Fatalf("经 runtimeManager 解除：%+v err=%v", result, err)
	}
	if _, err := records.ClearAuthRecords(context.Background(), api.AuthRecordsClearInput{}); err == nil {
		t.Fatal("没有选择条件时应报错（按无效请求返回 400）")
	}
}

// TestParkedSplitDisabled 停用账户带停放的疑似记录（管理员停用了接口 401 的账户、新账户自动处理验证后自动停用）：不参与调度、启用后才停放，
// 不算停放（第 2 轮复查：原先算作停放，管理页显示“停放”徽标与“状态仍是就绪”）；状态接口单列 parked_disabled，目录同步的“疑似失效=”
// 与 auth_suspects 不计入
func TestParkedSplitDisabled(t *testing.T) {
	const disabledID, parkedID = "pd1-disabled@example.com", "pd2-parked@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", disabledID, parkedID)
	if _, _, err := env.pool.SetEnabled(disabledID, false); err != nil {
		t.Fatal(err)
	}
	for _, accountID := range []string{disabledID, parkedID} {
		env.service.recordAuthMark(accountID, accountID, apiMark(authFromVerify, authFailureError()), time.Now())
	}
	if split := env.service.parkedSplit(); split.parked != 1 || split.authRequired != 0 || split.disabled != 1 {
		t.Fatalf("停用账户不应算停放：%+v", split)
	}
	if got := env.service.parkedTotal(); got != 1 {
		t.Fatalf("停放的疑似账户数应只算启用的，实际 %d", got)
	}
	status := env.service.authRecordsStatus()
	if status == nil || status.Parked != 2 || status.ParkedDisabled != 1 || status.ParkedAuthRequired != 0 {
		t.Fatalf("状态接口应单列停用的停放记录：%+v", status)
	}
	// 启用后停放
	if _, _, err := env.pool.SetEnabled(disabledID, true); err != nil {
		t.Fatal(err)
	}
	if split := env.service.parkedSplit(); split.parked != 2 || split.disabled != 0 {
		t.Fatalf("启用后应算停放：%+v", split)
	}
}

// authFeedPage 为测试里的一个增量管理页：按事件流收到的整份账户列表与增量（按账户整条替换，删除的去掉）维护账户，状态取最新的一份；
// deltaRecord 记下收到过带需要登录记录（编码里有 auth_record）的账户增量
type authFeedPage struct {
	accounts    map[string]api.AdminAccount
	status      *api.AdminStatus
	deltaRecord map[string]bool
}

// apply 处理事件流的一条事件
func (page *authFeedPage) apply(t *testing.T, event api.AdminEvent) {
	t.Helper()
	switch event.Type {
	case "accounts":
		list, ok := event.Data.(map[string]any)["accounts"].([]api.AdminAccount)
		if !ok {
			t.Fatalf("整份账户列表的形状不对：%T", event.Data)
		}
		page.accounts = make(map[string]api.AdminAccount, len(list))
		for _, account := range list {
			page.accounts[account.ID] = account
		}
	case "accounts_delta":
		delta, ok := event.Data.(api.AdminAccountsDelta)
		if !ok {
			t.Fatalf("账户增量的形状不对：%T", event.Data)
		}
		for _, accountID := range delta.Removed {
			delete(page.accounts, accountID)
		}
		for _, account := range delta.Accounts {
			page.accounts[account.ID] = account
			if account.AuthRecord != nil && strings.Contains(string(event.Encoded), `"auth_record":{`) {
				page.deltaRecord[account.ID] = true
			}
		}
	case "status":
		if status, ok := event.Data.(api.AdminStatus); ok {
			page.status = &status
		}
	}
}

// until 读事件直到 check 成立；timeout 内不成立时失败
func (page *authFeedPage) until(t *testing.T, events <-chan api.AdminEvent, timeout time.Duration, name string, check func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for !check() {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("事件流提前关闭")
			}
			page.apply(t, event)
		case <-deadline:
			t.Fatalf("%s 内没有等到%s", timeout, name)
		}
	}
}

// TestAuthRecordsAdminFeed 需要登录记录的变化经管理页集中推送的标记到页面（带 ?delta=1 的增量连接）：标记一条新的停放记录后，
// 账户增量整条带上 auth_record、状态的 auth_records 跟着变；一键解除全部之后约 1 秒（列表两次构建的最短间隔）推到页面，不等合并推送的 3 秒。
// 在 synctest 气泡里按假时钟走：标记与一键解除都在下一次按节拍的构建（上次构建之后 adminFeedStatusCacheWait）推到页面，构建不花假时间，
// 一键解除之后正好 1.05s，上限由 2s 收紧为这个值。原先按墙钟计，推送协程在推出标记的那次构建里停顿时，停顿计入构建耗时，两次构建的间隔
// 按 10 倍耗时加长（350ms 的停顿拉到 3.5s），一键解除 3 秒多后才推到页面；一键解除之后的那次构建里停顿 1s 时也超过 2s，CI 上会偶发失败
func TestAuthRecordsAdminFeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gen, _, ids := authAdminTestGen(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		events, err := openAdminEvents(api.WithAdminEventsDelta(ctx), ctx, gen.service.requests, gen.admin)
		if err != nil {
			t.Fatal(err)
		}
		page := &authFeedPage{deltaRecord: map[string]bool{}}
		page.until(t, events, 5*time.Second, "初始的账户列表与状态", func() bool { return page.accounts != nil && page.status != nil })
		if record := page.accounts[ids["login"]].AuthRecord; record == nil || !record.Restored {
			t.Fatalf("初始的账户列表应带重启前已判定的记录：%+v", record)
		}
		if records := page.status.AuthRecords; records == nil || records.Login != 2 || records.Parked != 2 {
			t.Fatalf("初始的状态应带需要登录记录的计数：%+v", records)
		}
		// 标记：没有记录的账户记一条停放的疑似（接口证据）；只变了一个账户，增量连接收到的是账户增量
		started := time.Now()
		gen.service.recordAuthMark(ids["normal"], ids["normal"], apiMark(authFromGeneration, authFailureError()), started)
		page.until(t, events, 5*time.Second, "新的停放记录", func() bool {
			record := page.accounts[ids["normal"]].AuthRecord
			return record != nil && record.Kind == authKindSuspect && page.status.AuthRecords != nil && page.status.AuthRecords.Parked == 3
		})
		t.Logf("标记后 %s 推到页面", time.Since(started).Round(time.Millisecond))
		if !page.deltaRecord[ids["normal"]] {
			t.Fatal("新的停放记录应经账户增量整条带到页面（编码里有 auth_record）")
		}
		// 一键解除全部：需要重新登录的恢复就绪，账户行不再带记录，状态里没有需要登录记录
		started = time.Now()
		result, err := gen.admin.ClearAuthRecords(ctx, api.AuthRecordsClearInput{All: true})
		if err != nil || result.Cleared != 5 || result.Released != 2 {
			t.Fatalf("全部解除：%+v err=%v", result, err)
		}
		page.until(t, events, 5*time.Second, "解除的结果", func() bool {
			for _, account := range page.accounts {
				if account.AuthRecord != nil {
					return false
				}
			}
			return page.accounts[ids["login"]].State == string(aistudio.AccountReady) &&
				page.accounts[ids["fresh"]].State == string(aistudio.AccountReady) && page.status.AuthRecords == nil
		})
		elapsed := time.Since(started)
		t.Logf("一键解除后 %s 推到页面", elapsed.Round(time.Millisecond))
		if elapsed != adminFeedStatusCacheWait {
			t.Fatalf("一键解除后 %s 推到页面，期望正好 %s（列表两次构建的最短间隔，不等合并推送的 3 秒）", elapsed, adminFeedStatusCacheWait)
		}
	})
}

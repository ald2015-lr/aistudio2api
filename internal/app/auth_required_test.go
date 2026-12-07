package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// startupPageError 返回与 Camoufox Worker 启动停在 Google 页面时相同形态的错误（经 accountWorkerInitError 带上这次启动的出口键）
func startupPageError(pageURL string, egress string) error {
	return &accountWorkerInitError{err: fmt.Errorf("%w url=%s", aistudio.ErrLoginPageRedirect, pageURL), egress: egress}
}

const (
	// authTestLoginPage 为 Google 登录页（照线上形态，查询参数里带邮箱，记录与原因里不能留下）
	authTestLoginPage = "https://accounts.google.com/v3/signin/identifier?continue=https%3A%2F%2Faistudio.google.com%2F&Email=someone%40example.com&flowName=GlifWebSignIn"
	// authTestChallengePage 为确认身份页
	authTestChallengePage = "https://accounts.google.com/v3/signin/confirmidentifier?continue=https://aistudio.google.com/prompts/new_chat&flowName=GlifWebSignIn"
)

// TestAuthPageKindOf 页面分类：host 不是 accounts.google.com 的按挑战页；路径先判挑战页标志（confirmidentifier 先命中 confirm），
// 再判登录页标志，其余按挑战页（认不出就当疑似）；可带 https:// 前缀与查询参数
func TestAuthPageKindOf(t *testing.T) {
	for page, want := range map[string]authPageKind{
		"accounts.google.com/ServiceLogin":                    authPageLogin,
		"https://accounts.google.com/ServiceLogin?continue=x": authPageLogin,
		"accounts.google.com/v3/signin/identifier":            authPageLogin,
		"accounts.google.com/signin/v2/identifier/":           authPageLogin,
		"accounts.google.com/AccountChooser":                  authPageLogin,
		"accounts.google.com/InteractiveLogin":                authPageLogin,
		"accounts.google.com/AddSession":                      authPageLogin,
		"accounts.google.com/v3/signin/confirmidentifier":     authPageChallenge,
		"accounts.google.com/v3/signin/challenge/pwd":         authPageChallenge,
		"accounts.google.com/signin/v2/challenge/selection":   authPageChallenge,
		"accounts.google.com/speedbump/idvreenable":           authPageChallenge,
		"accounts.google.com/signin/rejected":                 authPageChallenge,
		"accounts.google.com/CheckCookie":                     authPageChallenge,
		"https://accounts.google.com/":                        authPageChallenge,
		"accounts.google.com":                                 authPageChallenge,
		"aistudio.google.com/prompts/new_chat":                authPageChallenge,
		"https://accounts.youtube.com/accounts/SetSID?ssdc=1": authPageChallenge,
		"": authPageChallenge,
		"accounts.google.com/v3/signin/identifier?flowName=confirmed": authPageLogin,
	} {
		if got := authPageKindOf(page); got != want {
			t.Errorf("authPageKindOf(%q) = %d，期望 %d", page, got, want)
		}
	}
	if got := authPageOf(startupPageError(authTestLoginPage, "")); got != "accounts.google.com/v3/signin/identifier" {
		t.Fatalf("authPageOf 应只留 host+path，实际 %q", got)
	}
	relay := fmt.Errorf("%w；本机代理中转：上游代理拒绝了隧道", startupPageError(authTestChallengePage, ""))
	if got := authPageOf(relay); got != "accounts.google.com/v3/signin/confirmidentifier" {
		t.Fatalf("地址到“；”为止，实际 %q", got)
	}
	// 证据类型按错误推断：Camoufox 停在登录页为浏览器证据（带这次启动的出口），纯 Go 运行时的登录页跳转与上游 401 为接口证据
	browser := authMarkFromCause(authFromStartup, fmt.Errorf("启动失败: %w", startupPageError(authTestLoginPage, "http://gw.example.com:8000")))
	if browser.evidence != authEvidenceBrowser || browser.page != "accounts.google.com/v3/signin/identifier" || browser.egress != "http://gw.example.com:8000" {
		t.Fatalf("Camoufox 登录页应为浏览器证据：%+v", browser)
	}
	if mark := authMarkFromCause(authFromStartup, fmt.Errorf("%w url=https://accounts.google.com/ServiceLogin", aistudio.ErrAuthenticationRequired)); mark.evidence != authEvidenceAPI || mark.page != "" {
		t.Fatalf("纯 Go 运行时的登录页跳转应为接口证据：%+v", mark)
	}
	if mark := authMarkFromCause(authFromGeneration, authFailureError()); mark.evidence != authEvidenceAPI {
		t.Fatalf("上游 401 应为接口证据：%+v", mark)
	}
}

// TestAuthRequiredRecordKinds 记录的种类与依据：接口证据与挑战页只停放（重启后仍就绪），登录页为需要重新登录；首次复核时间按种类与依据，
// 复核来源按退避；原文打码、只留页面的 host+path
func TestAuthRequiredRecordKinds(t *testing.T) {
	registry := newAuthRequiredRegistry("", nil)
	registry.random = func() float64 { return 0.5 }
	now := time.Now()
	login := registry.record("login@example.com", authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromStartup.String(), page: "accounts.google.com/v3/signin/identifier",
		egress: "e1", identity: "id-1", message: authRecordMessage(startupPageError(authTestLoginPage, "")),
	}, now).entry
	if login.Kind != authKindLogin || login.Basis != authBasisLoginPage || login.Evidence != authEvidenceBrowserName ||
		!login.ReviewAt.Equal(now.Add(authLoginReviewFirst)) || login.Count != 1 || !login.FirstAt.Equal(now) {
		t.Fatalf("登录页应为需要重新登录、24 小时后复核：%+v", login)
	}
	if login.Message != "隔离登录态失效 url=accounts.google.com/v3/signin/identifier" || strings.Contains(login.Message, "someone") {
		t.Fatalf("原文应只留页面的 host+path、不留查询参数里的邮箱：%q", login.Message)
	}
	challenge := registry.record("challenge@example.com", authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageChallenge, source: authFromVerify.String(), egress: "e1",
	}, now).entry
	if challenge.Kind != authKindSuspect || challenge.Basis != authBasisChallenge || !challenge.ReviewAt.Equal(now.Add(authChallengeReviewFirst)) {
		t.Fatalf("确认身份页应只停放、1 小时后复核：%+v", challenge)
	}
	apiEntry := registry.record("api@example.com", authRecordInput{
		evidence: authEvidenceAPI, source: authFromGeneration.String(), egress: "e1",
		message: authRecordMessage(errors.New("401 for someone@example.com")),
	}, now).entry
	if apiEntry.Kind != authKindSuspect || apiEntry.Basis != authBasisAPI || apiEntry.Evidence != authEvidenceAPIName ||
		!apiEntry.ReviewAt.Equal(now.Add(authAPIReviewFirst)) || strings.Contains(apiEntry.Message, "someone@example.com") {
		t.Fatalf("接口证据应只停放、30 分钟后复核、邮箱打码：%+v", apiEntry)
	}
	// 最近一次证据为准：需要重新登录的账户之后按接口证据再被标记，改为停放，次数累加，第一次的时间不变
	later := now.Add(time.Minute)
	again := registry.record("login@example.com", authRecordInput{evidence: authEvidenceAPI, source: authFromCatalog.String(), egress: "e1"}, later).entry
	if again.Kind != authKindSuspect || again.Basis != authBasisAPI || again.Count != 2 || !again.FirstAt.Equal(now) || !again.At.Equal(later) ||
		again.Identity != "id-1" || again.Source != "目录同步" {
		t.Fatalf("最近一次证据为准：%+v", again)
	}
	// 复核来源改了种类（停放的疑似复核停在登录页）：记为需要重新登录，复核次数按新种类从头计、24 小时后复核（不按之前的次数翻倍）
	reviewed := registry.record("challenge@example.com", authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromReview.String(), egress: "e9", review: true,
	}, later).entry
	if reviewed.Kind != authKindLogin || reviewed.Reviews != 0 || !reviewed.ReviewAt.Equal(later.Add(authLoginReviewFirst)) {
		t.Fatalf("复核确认登录页应为需要重新登录、24 小时后复核：%+v", reviewed)
	}
	// 种类没变的复核来源：复核次数加一，按退避排下一次（需要重新登录 24h×2^n，停放 2h×2^(n-1)）
	again2 := later.Add(time.Minute)
	reviewed = registry.record("challenge@example.com", authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromReview.String(), egress: "e9", review: true,
	}, again2).entry
	if reviewed.Kind != authKindLogin || reviewed.Reviews != 1 || !reviewed.ReviewAt.Equal(again2.Add(2*authLoginReviewFirst)) {
		t.Fatalf("复核再次确认登录页应按退避排下一次：%+v", reviewed)
	}
	if got := registry.reviewDelay(authKindSuspect, 1); got != authSuspectReviewBase {
		t.Fatalf("停放的第一次复核后 %s，期望 %s", got, authSuspectReviewBase)
	}
	if got := registry.reviewDelay(authKindSuspect, 9); got != authSuspectReviewMax {
		t.Fatalf("停放的复核退避上限 %s，期望 %s", got, authSuspectReviewMax)
	}
	if got := registry.reviewDelay(authKindLogin, 9); got != authLoginReviewMax {
		t.Fatalf("需要重新登录的复核退避上限 %s，期望 %s", got, authLoginReviewMax)
	}
	if login, parked := registry.counts(); login != 1 || parked != 2 {
		t.Fatalf("计数 需要重新登录=%d 停放=%d", login, parked)
	}
}

// TestAuthRequiredBatchSuspect 同一出口 10 分钟内非复核来源的登录页标记不少于 5 次、且多于浏览器成功次数时按疑似处理：第 5 次记为成批停放，
// 窗口内同一出口之前记为需要重新登录的（复核来源的除外）回溯改为停放、撤下保持，写一行持久日志（从不成立变为成立时一次）；
// 浏览器成功多的出口不算成批；复核来源的登录页不计入次数
func TestAuthRequiredBatchSuspect(t *testing.T) {
	ids := []string{"batch-1@example.com", "batch-2@example.com", "batch-3@example.com", "batch-4@example.com", "batch-5@example.com",
		"batch-6@example.com", "ok-1@example.com", "review-1@example.com"}
	pool, _ := testAccountPool(t, ids...)
	requests, _ := newConsoleTestRegistry(consoleQueueSize, consoleDurableQueueSize)
	service := &trackedService{pool: pool, requests: requests, authRequired: newAuthRequiredRegistry("", requests)}
	const egress = "http://gw.example.com:8000"
	mark := func(accountID string, review bool) authRequiredEntry {
		t.Helper()
		if err := pool.MarkAuthRequired(accountID, "隔离登录态失效"); err != nil {
			t.Fatal(err)
		}
		next := browserMark(authFromStartup, authTestLoginPage, egress, startupPageError(authTestLoginPage, egress))
		if review {
			next.source, next.review = authFromReview, true
		}
		return service.recordAuthMark(accountID, accountID, next, time.Now())
	}
	// 复核来源的登录页（后台复核低速确认一批失效账号）不计入次数
	for range 6 {
		if entry := mark("review-1@example.com", true); entry.Kind != authKindLogin {
			t.Fatalf("复核来源的登录页不应被判成批：%+v", entry)
		}
	}
	for _, accountID := range ids[:4] {
		if entry := mark(accountID, false); entry.Kind != authKindLogin {
			t.Fatalf("前 4 次登录页应为需要重新登录：%+v", entry)
		}
		if pool.AuthHold(accountID) == "" {
			t.Fatalf("%s 应挂上保持", accountID)
		}
	}
	fifth := mark(ids[4], false)
	if fifth.Kind != authKindSuspect || fifth.Basis != authBasisBatch {
		t.Fatalf("第 5 次应判成批、只停放：%+v", fifth)
	}
	for _, accountID := range ids[:4] {
		entry, _ := service.authRequired.entryOf(accountID)
		if entry.Kind != authKindSuspect || entry.Basis != authBasisBatch || pool.AuthHold(accountID) != "" {
			t.Fatalf("%s 应回溯改为停放、撤下保持：%+v 保持=%q", accountID, entry, pool.AuthHold(accountID))
		}
	}
	if entry, _ := service.authRequired.entryOf("review-1@example.com"); entry.Kind != authKindLogin {
		t.Fatalf("复核来源的记录不回溯降级：%+v", entry)
	}
	if sixth := mark(ids[5], false); sixth.Basis != authBasisBatch {
		t.Fatalf("成批成立期间的登录页仍为停放：%+v", sixth)
	}
	logs := durableMessages(requests)
	batchLogs := 0
	for _, entry := range logs {
		if strings.HasPrefix(entry.Message, "同一出口短时间内多个账号停在 Google 登录页，按疑似处理") {
			batchLogs++
			if !strings.Contains(entry.Message, "| 出口=http://gw.example.com:8000 | 登录页=5 | 浏览器成功=0 | 窗口=10m0s | 回溯改为停放=4") {
				t.Fatalf("成批日志 %q", entry.Message)
			}
		}
	}
	if batchLogs != 1 {
		t.Fatalf("成批日志应只在从不成立变为成立时写一条，实际 %d 条：%v", batchLogs, logs)
	}
	if parked := service.workers.parkedCount(); parked != 0 {
		t.Fatalf("没有 Worker 管理器时停放集合不发布：%d", parked)
	}
	// 浏览器成功多的出口：不算成批
	const busy = "http://gw2.example.com:8000"
	for range 6 {
		service.noteBrowserLoggedIn(busy)
	}
	for _, accountID := range []string{"ok-1@example.com"} {
		if err := pool.MarkAuthRequired(accountID, "隔离登录态失效"); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if entry := service.recordAuthMark(accountID, accountID, browserMark(authFromStartup, authTestLoginPage, busy, nil), time.Now()); entry.Kind != authKindLogin {
				t.Fatalf("浏览器成功多的出口不应判成批：%+v", entry)
			}
		}
	}
}

// TestAuthRequiredFileAtomicAndCorrupt 记录文件原子写（同目录临时文件改名，不留临时文件），紧凑 JSON、版本 1、权限 0600；
// 读不出来或版本不符时写一行 WARN、从空表开始，不影响启动
func TestAuthRequiredFileAtomicAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	registry := newAuthRequiredRegistry(dir, requests)
	now := time.Now()
	registry.record("a@example.com", authRecordInput{evidence: authEvidenceBrowser, pageKind: authPageLogin, source: "启动", egress: "e"}, now)
	registry.flush()
	path := filepath.Join(dir, authRequiredFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored authRequiredFile
	if err := json.Unmarshal(data, &stored); err != nil || stored.Version != authRequiredVersion || stored.Accounts["a@example.com"] == nil ||
		stored.SavedAt.IsZero() || strings.Contains(strings.TrimSpace(string(data)), "\n") {
		t.Fatalf("记录文件 %s err=%v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("记录文件权限 %v err=%v", info.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != authRequiredFileName {
			t.Fatalf("原子写不应留下临时文件：%s", entry.Name())
		}
	}
	// 新进程读回：记录与已知的最晚时刻（文件的 saved_at）都恢复
	again := newAuthRequiredRegistry(dir, requests)
	if entry, ok := again.entryOf("a@example.com"); !ok || entry.Kind != authKindLogin {
		t.Fatalf("读回 %+v ok=%t", entry, ok)
	}
	if !again.horizon.Equal(stored.SavedAt) {
		t.Fatalf("已知的最晚时刻 %s，期望文件的 saved_at %s", again.horizon, stored.SavedAt)
	}
	for _, content := range []string{"{not json", `{"version":2,"accounts":{"a@example.com":{"kind":"login"}}}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		broken := newAuthRequiredRegistry(dir, requests)
		if login, parked := broken.counts(); login+parked != 0 || !broken.horizon.IsZero() {
			t.Fatalf("损坏的文件应从空表开始：%d/%d horizon=%s", login, parked, broken.horizon)
		}
	}
	if !hasLogContaining(requests, "需要重新登录记录读取失败，重新开始记录 | 错误=") {
		t.Fatalf("应写读取失败的 WARN，日志 = %v", serviceLogMessages(requests))
	}
}

// TestAuthRequiredLegacyMigration 旧版本目录缓存的 ar：晚于登记表已知的最晚时刻、账户在账户池、没有记录或记录更早的迁入为停放的疑似
// （第一次装上时全部迁入），10 分钟后复核；之后（已知时刻晚于 ar）不再重复迁入
func TestAuthRequiredLegacyMigration(t *testing.T) {
	registry := newAuthRequiredRegistry("", nil)
	now := time.Now()
	identities := map[string]string{"old@example.com": "id-old", "new@example.com": "id-new", "kept@example.com": "id-kept"}
	identity := func(accountID string) (string, bool) {
		value, ok := identities[accountID]
		return value, ok
	}
	legacy := map[string]int64{
		"old@example.com": now.Add(-2 * time.Hour).Unix(), "new@example.com": now.Add(-time.Hour).Unix(),
		"kept@example.com": now.Add(-time.Hour).Unix(), "gone@example.com": now.Unix(),
	}
	// 第一次装上（已知的最晚时刻为零）时已有一条比 ar 新的记录（例如回退之后又升级）
	registry.accounts["kept@example.com"] = &authRequiredEntry{
		Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动",
		FirstAt: now.Add(-time.Minute), At: now.Add(-time.Minute), Count: 1,
	}
	if migrated := registry.migrateLegacy(legacy, identity, now); migrated != 2 {
		t.Fatalf("第一次装上应迁入 2 个（已删除账户与记录更新的除外），实际 %d", migrated)
	}
	entry, ok := registry.entryOf("old@example.com")
	if !ok || entry.Kind != authKindSuspect || entry.Basis != authBasisLegacy || entry.Evidence != authEvidenceLegacyName ||
		entry.Source != authLegacySource || entry.Identity != "id-old" || !entry.At.Equal(time.Unix(legacy["old@example.com"], 0).UTC()) ||
		!entry.ReviewAt.Equal(now.Add(authRestoreReviewDelay)) {
		t.Fatalf("迁入的记录 %+v", entry)
	}
	if entry, _ := registry.entryOf("kept@example.com"); entry.Kind != authKindLogin {
		t.Fatalf("记录比 ar 新的不迁入：%+v", entry)
	}
	// 对照过之后已知的最晚时刻晚于这些 ar：不再迁入（进程内重建、记录清除之后都不会重新迁入）
	registry.forget("old@example.com")
	if migrated := registry.migrateLegacy(legacy, identity, now); migrated != 0 {
		t.Fatalf("不晚于已知时刻的 ar 不应再迁入，实际 %d", migrated)
	}
	// 回退旧版本期间的新标记（晚于已知时刻）照常迁入
	legacy["old@example.com"] = now.Add(time.Hour).Unix()
	if migrated := registry.migrateLegacy(legacy, identity, now); migrated != 1 {
		t.Fatalf("晚于已知时刻的 ar 应迁入，实际 %d", migrated)
	}
}

// authRestartGen 为一代生成服务：newRuntime 装配、不 Start（没有 Worker、目录同步与复核循环）；协议客户端的普通 RPC 接本地假上游 upstream，
// 不连外网。每一代开始前忘掉进程级的登记表，模拟换了一个新进程
type authRestartGen struct {
	stop    context.CancelFunc
	service *trackedService
	admin   *runtimeAdmin
	close   func() error
	closed  bool
	// upstream 为这一代的普通 RPC 假上游
	upstream *restartGenUpstream
}

// restartGenUpstream 为 authRestartGen 的普通 RPC 假上游，登录一律按有效应答：ListModels 与 GetAiStudioBenefitTier 同目录测试的
// catalogRPCTransport（testRuntimeModel 一个模型、权益 Free），Build 模型目录（ProxyUnaryCall）为空列表；各方法的请求次数见 count
type restartGenUpstream struct {
	catalogRPCTransport
}

func (upstream *restartGenUpstream) Do(ctx context.Context, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	response, err := upstream.catalogRPCTransport.Do(ctx, rpc)
	if err == nil && rpc.Method == "ProxyUnaryCall" {
		response.Body = io.NopCloser(strings.NewReader(`["{\"models\":[]}"]`))
	}
	return response, err
}

// forgetAuthRegistries 忘掉 root 对应的进程级登记表（需要登录、403 无权限、组织停用）
func forgetAuthRegistries(root string) {
	authRequiredRegistries.mu.Lock()
	delete(authRequiredRegistries.byPath, filepath.Join(root, authRequiredFileName))
	authRequiredRegistries.mu.Unlock()
	permissionDeniedRegistries.mu.Lock()
	delete(permissionDeniedRegistries.byPath, filepath.Join(root, permissionDeniedFileName))
	permissionDeniedRegistries.mu.Unlock()
	orgDisabledRegistries.mu.Lock()
	delete(orgDisabledRegistries.byPath, filepath.Join(root, orgDisabledFileName))
	orgDisabledRegistries.mu.Unlock()
}

func startAuthRestartGen(t *testing.T, root string) *authRestartGen {
	t.Helper()
	forgetAuthRegistries(root)
	ctx, cancel := context.WithCancel(context.Background())
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	lifecycle, stop := context.WithCancel(ctx)
	// 普通 RPC 接本地假上游：管理验证“浏览器已登录”之后的接口复核（ProbeLogin），验证通过、浏览器登录、Chrome 重新导入与重新上传之后的
	// 目录同步都经它。原先用 newRuntime 装配的 MakerSuite HTTP 传输直连 Google：没有外网时按网络错误放行，CI 拿到真实的 401
	// （测试 Cookie 是假的），接口复核判定失效、目录同步经续签重放把账户重新标成需要登录
	upstream := &restartGenUpstream{catalogRPCTransport{listModels: catalogTestRaw(t, catalogTestRow(testRuntimeModel, 0.7))}}
	var hooked aistudio.RPCTransport = upstream
	previous := newRuntimeHooks.rpcTransport.Swap(&hooked)
	service, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
	newRuntimeHooks.rpcTransport.Store(previous)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	gen := &authRestartGen{stop: stop, service: service, admin: admin, close: closeRuntime, upstream: upstream}
	t.Cleanup(func() {
		gen.shutdown(t)
		admin.pool.WaitBackground()
		cancel()
		forgetAuthRegistries(root)
	})
	return gen
}

// shutdown 正常关停（进程退出时的关停路径）
func (gen *authRestartGen) shutdown(t *testing.T) {
	t.Helper()
	if gen.closed {
		return
	}
	gen.closed = true
	gen.stop()
	if err := gen.close(); err != nil {
		t.Logf("closeRuntime: %v", err)
	}
}

func (gen *authRestartGen) logs() []string {
	return serviceLogMessages(gen.service.requests)
}

// leasable 返回账户能否取得不限模型的普通租约（能取得时立即释放）
func leasable(t *testing.T, pool *aistudio.AccountPool, accountID string) bool {
	t.Helper()
	lease, _, _ := pool.TryAcquireFor(context.Background(), aistudio.AccountSelection{AccountID: accountID})
	if lease == nil {
		return false
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	return true
}

// TestAuthRequiredSurvivesRestart 正常关停后重启（模拟新进程）：
//   - 浏览器证据的需要重新登录（Worker 启动停在登录页、管理验证判定未登录）重启后仍是需要登录、不可调度，原因写明“重启前已判定”与来源、页面，
//     接口定期复核不取它们；停用账户启用时推导为需要登录；
//   - 接口证据（生成 401 经复核确认）与确认身份页只停放：重启后就绪、能取得租约，冷启动与选号排在最后，没有别的候选时仍可用；
//   - 启动时写一行汇总；
//   - 再一次停服期间：原样重新上传（同签名、内容变了）的需要登录账户按重新上传清除记录、放开为就绪；换了登录的只删本记录
func TestAuthRequiredSurvivesRestart(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const (
		loginID     = "r1-login@example.com"
		verifyID    = "r2-verify@example.com"
		challengeID = "r3-challenge@example.com"
		apiID       = "r4-api@example.com"
		disabledID  = "r5-disabled@example.com"
		normalA     = "r6-normal@example.com"
		normalB     = "r7-normal@example.com"
	)
	ids := []string{loginID, verifyID, challengeID, apiID, disabledID, normalA, normalB}
	for _, accountID := range ids {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	if err := first.admin.onboard.updatePolicy(api.OnboardingPolicy{AutoVerify: false, AutoEnable: false, BatchSize: 10, Concurrency: 3}); err != nil {
		t.Fatal(err)
	}
	pool, workers := first.admin.pool, first.admin.workers
	// Worker 启动停在登录页（预热、没有租约）：浏览器证据
	if marked, err := workers.markStartupAuthRequired(loginID, pool.AuthGeneration(loginID), time.Now(), startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("启动停在登录页应标记：marked=%t err=%v", marked, err)
	}
	// Worker 启动停在确认身份页：浏览器证据，只按疑似处理
	if marked, err := workers.markStartupAuthRequired(challengeID, pool.AuthGeneration(challengeID), time.Now(), startupPageError(authTestChallengePage, "")); err != nil || !marked {
		t.Fatalf("启动停在确认身份页应标记：marked=%t err=%v", marked, err)
	}
	// 管理验证：浏览器停在登录页（走 verifyLogin 的真实路径）
	first.admin.login = &verifyTestLogin{verification: aistudio.LoginVerification{PageURL: "accounts.google.com/ServiceLogin", Reason: verifyLoginExpiredReason}}
	if account, err := first.admin.VerifyAccount(context.Background(), verifyID); err != nil || account.Authenticated == nil || *account.Authenticated {
		t.Fatalf("验证应判定登录失效：%+v err=%v", account, err)
	}
	// 生成 401 经复核仍是 401：接口证据
	if marked, err := pool.MarkAuthenticationRequiredIfGeneration(apiID, pool.AuthGeneration(apiID), time.Now(), authFailureError().Error()); err != nil || !marked {
		t.Fatalf("标需要登录 marked=%t err=%v", marked, err)
	}
	workers.confirmAuthRequiredWith(apiID, apiID, apiMark(authFromGeneration, authFailureError()), "复核=仍失效")
	// 手动停用的账户被验证判定未登录（停用账户同样记）
	accountDisableNotes.set(disabledID, "通过管理页或管理接口停用", false)
	if _, _, err := pool.SetEnabled(disabledID, false); err != nil {
		t.Fatal(err)
	}
	first.service.noteAuthRequired(disabledID, disabledID, browserMark(authFromVerify, "accounts.google.com/v3/signin/identifier", "", errors.New(verifyLoginExpiredReason)))
	if !slices.ContainsFunc(first.logs(), func(message string) bool {
		return strings.HasPrefix(message, "账号需要登录 | 来源=管理验证 | 证据=浏览器登录页 | 重启后=仍需要登录 | 出口=")
	}) {
		t.Fatalf("管理验证的需要登录日志应带证据与重启后的处理，日志 = %v", first.logs())
	}
	first.shutdown(t)
	data, err := os.ReadFile(filepath.Join(root, authRequiredFileName))
	if err != nil {
		t.Fatalf("关停时应写出需要登录记录：%v", err)
	}
	if strings.Contains(string(data), "someone") {
		t.Fatalf("记录里不能留下查询参数里的邮箱：%s", data)
	}

	second := startAuthRestartGen(t, root)
	pool, workers = second.admin.pool, second.admin.workers
	for _, accountID := range []string{loginID, verifyID} {
		status := testStatus(t, pool, accountID)
		if status.State != aistudio.AccountAuthRequired || !strings.HasPrefix(status.Message, "需要重新登录（重启前已判定 · 来源=") ||
			strings.Contains(status.Message, "someone") {
			t.Fatalf("%s 重启后应仍是需要登录、原因写明重启前已判定：%+v", accountID, status)
		}
		if leasable(t, pool, accountID) {
			t.Fatalf("%s 重启后不应能取得租约", accountID)
		}
		if reasons := pool.UnschedulableSet([]string{accountID}); reasons[accountID] != unschedulableAuthRequired {
			t.Fatalf("%s 应不可调度：%v", accountID, reasons)
		}
	}
	if message := testStatus(t, pool, loginID).Message; !strings.Contains(message, "来源=启动") || !strings.Contains(message, "页面=accounts.google.com/v3/signin/identifier") {
		t.Fatalf("原因应带来源与页面：%q", message)
	}
	if message := testStatus(t, pool, verifyID).Message; !strings.Contains(message, "来源=管理验证") || !strings.Contains(message, "页面=accounts.google.com/ServiceLogin") {
		t.Fatalf("原因应带来源与页面：%q", message)
	}
	for _, accountID := range []string{challengeID, apiID} {
		if status := testStatus(t, pool, accountID); status.State != aistudio.AccountReady || pool.AuthHold(accountID) != "" {
			t.Fatalf("%s 重启后应就绪（只停放）：%+v", accountID, status)
		}
		if !leasable(t, pool, accountID) {
			t.Fatalf("%s 停放的账户没有别的候选时仍应能取得租约", accountID)
		}
		if _, parked := workers.parkedOf(accountID); !parked {
			t.Fatalf("%s 应在停放集合里", accountID)
		}
	}
	if note, _ := workers.parkedOf(apiID); note.basis != authBasisAPI || note.source != "生成" {
		t.Fatalf("接口证据的停放原判定 %+v", note)
	}
	if note, _ := workers.parkedOf(challengeID); note.basis != authBasisChallenge || note.source != "启动" {
		t.Fatalf("确认身份页的停放原判定 %+v", note)
	}
	if _, parked := workers.parkedOf(normalA); parked || testStatus(t, pool, normalA).State != aistudio.AccountReady {
		t.Fatal("正常账户不受影响")
	}
	// 冷启动与选号：停放的排在最后，没有别的候选时仍可用
	order := workers.deferParked([]string{apiID, normalA, challengeID, normalB})
	if !slices.Equal(order, []string{normalA, normalB, apiID, challengeID}) {
		t.Fatalf("候选顺序 %v，停放的应排最后", order)
	}
	capacity := workers.standbyCapacity(nil, "")
	if got := capacity.expandable([]string{apiID, challengeID, normalA}); got != normalA {
		t.Fatalf("后台扩容应先选不停放的账户，实际 %q", got)
	}
	if got := capacity.promotable([]string{apiID, normalB}, true); got != normalB {
		t.Fatalf("请求现场冷启动应先选不停放的账户，实际 %q", got)
	}
	if got := capacity.promotable([]string{apiID}, false); got != apiID {
		t.Fatalf("没有别的候选时仍应选停放的账户，实际 %q", got)
	}
	if got := capacity.expandable([]string{challengeID}); got != challengeID {
		t.Fatalf("没有别的候选时仍应扩容停放的账户，实际 %q", got)
	}
	// 停用账户：仍停用，启用时推导为需要登录
	if status := testStatus(t, pool, disabledID); status.State != aistudio.AccountDisabled || pool.AuthHold(disabledID) == "" {
		t.Fatalf("停用账户应仍停用、挂着保持：%+v", status)
	}
	if _, _, err := pool.SetEnabled(disabledID, true); err != nil {
		t.Fatal(err)
	}
	if status := testStatus(t, pool, disabledID); status.State != aistudio.AccountAuthRequired || !strings.Contains(status.Message, "重启前已判定") {
		t.Fatalf("启用后应推导为需要登录：%+v", status)
	}
	if _, _, err := pool.SetEnabled(disabledID, false); err != nil {
		t.Fatal(err)
	}
	// 接口定期复核不取需要重新登录的账户（新进程内存里没有证据标记，按记录跳过）
	recheck := second.service.authRecheck
	recheck.mu.Lock()
	recheck.startRoundLocked(time.Now())
	queued, browser := slices.Clone(recheck.queue), recheck.round.browser
	recheck.mu.Unlock()
	if slices.Contains(queued, loginID) || slices.Contains(queued, verifyID) || browser < 2 {
		t.Fatalf("定期复核不应取浏览器证据的账户：队列=%v 浏览器判定失效不复核=%d", queued, browser)
	}
	if !slices.ContainsFunc(second.logs(), func(message string) bool {
		return strings.HasPrefix(message, "启动时恢复需要登录记录 | 需要重新登录=3（重启前浏览器停在登录页，不调度；其中停用 1） | "+
			"停放的疑似=2（接口 1、确认身份页 1、同一出口成批 0、旧版本记录 0；只在没有其他账户可用时才启动） | 旧版本记录迁入=0 | "+
			"期间运行过旧版本降为停放=0 | 换了登录已清除=0 | 停服期间重新上传已清除=0 | 已删除账户=0 | 403 无权限保留=0 | 组织停用保留=0")
	}) {
		t.Fatalf("应写启动汇总，日志 = %v", second.logs())
	}
	second.shutdown(t)

	// 停服期间：loginID 原样重新上传（同一登录会话重新导出：签名不变、多了一个非轮换 Cookie）；verifyID 换了登录
	loginPath := aistudio.StorageStatePath(filepath.Join(root, loginID))
	state, err := aistudio.LoadStorageState(loginPath)
	if err != nil {
		t.Fatal(err)
	}
	state.Cookies = append(state.Cookies, aistudio.StateCookie{
		Name: "NID", Value: "reexported", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
	})
	time.Sleep(20 * time.Millisecond)
	if err := aistudio.WriteStorageState(loginPath, state); err != nil {
		t.Fatal(err)
	}
	if err := aistudio.WriteStorageState(aistudio.StorageStatePath(filepath.Join(root, verifyID)), authTestState(t, "NEW", false)); err != nil {
		t.Fatal(err)
	}
	third := startAuthRestartGen(t, root)
	pool = third.admin.pool
	if status := testStatus(t, pool, loginID); status.State != aistudio.AccountReady || pool.AuthHold(loginID) != "" {
		t.Fatalf("停服期间重新上传的需要登录账户应按重新上传放开：%+v", status)
	}
	if status := testStatus(t, pool, verifyID); status.State != aistudio.AccountReady || pool.AuthHold(verifyID) != "" {
		t.Fatalf("换了登录的账户记录应删除、就绪：%+v", status)
	}
	for _, accountID := range []string{loginID, verifyID} {
		if _, recorded := third.service.authRequired.entryOf(accountID); recorded {
			t.Fatalf("%s 的记录应清除", accountID)
		}
	}
	if !hasLogContaining(third.service.requests, "服务停止期间认证文件已重新上传，已清除旧判定，加入验证 | 账户="+loginID+" | 状态=需要登录") {
		t.Fatalf("应按停服期间重新上传处理，日志 = %v", third.logs())
	}
	if !hasLogContaining(third.service.requests, "启动时恢复需要登录记录 | 需要重新登录=1（", "| 换了登录已清除=1 | 停服期间重新上传已清除=1 |") {
		t.Fatalf("启动汇总应计入换了登录与停服期间重新上传，日志 = %v", third.logs())
	}
}

// copyAuthTree 复制账户目录（保留修改时间），模拟被强杀时磁盘上的样子
func copyAuthTree(t *testing.T, src string, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		return os.Chtimes(target, info.ModTime(), info.ModTime())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestAuthRequiredSurvivesKill 被强杀（不走关停、没有停服记录）：标记后 2 秒内合并写盘，之后被杀时磁盘上已有记录，重启后照样恢复；
// 没有停服记录时内容摘要不同也不当成重新上传（只看登录签名）
func TestAuthRequiredSurvivesKill(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const loginID, apiID = "k1-login@example.com", "k2-api@example.com"
	for _, accountID := range []string{loginID, apiID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	pool, workers := first.admin.pool, first.admin.workers
	if marked, err := workers.markStartupAuthRequired(loginID, pool.AuthGeneration(loginID), time.Now(), startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("marked=%t err=%v", marked, err)
	}
	if marked, err := pool.MarkAuthenticationRequiredIfGeneration(apiID, pool.AuthGeneration(apiID), time.Now(), authFailureError().Error()); err != nil || !marked {
		t.Fatal(err)
	}
	workers.confirmAuthRequiredWith(apiID, apiID, apiMark(authFromGeneration, authFailureError()), "复核=仍失效")
	path := filepath.Join(root, authRequiredFileName)
	if !waitUntil(5*time.Second, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(data), apiID) && strings.Contains(string(data), loginID)
	}) {
		t.Fatal("标记后应在几秒内写盘")
	}
	// 被强杀：拷贝此刻的磁盘（第一代不关停）
	killed := t.TempDir()
	copyAuthTree(t, root, killed)
	// 本服务自己写回过非轮换 Cookie（内容摘要变了、登录签名没变）
	loginPath := aistudio.StorageStatePath(filepath.Join(killed, loginID))
	state, err := aistudio.LoadStorageState(loginPath)
	if err != nil {
		t.Fatal(err)
	}
	state.Cookies = append(state.Cookies, aistudio.StateCookie{Name: "NID", Value: "self", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"})
	if err := aistudio.WriteStorageState(loginPath, state); err != nil {
		t.Fatal(err)
	}
	second := startAuthRestartGen(t, killed)
	if status := testStatus(t, second.admin.pool, loginID); status.State != aistudio.AccountAuthRequired || !strings.Contains(status.Message, "重启前已判定") {
		t.Fatalf("强杀后重启应恢复需要登录（没有停服记录时内容变了不算重新上传）：%+v", status)
	}
	if _, parked := second.admin.workers.parkedOf(apiID); !parked || testStatus(t, second.admin.pool, apiID).State != aistudio.AccountReady {
		t.Fatal("接口证据的账户强杀后重启应停放、就绪")
	}
}

// TestAuthRequiredLegacyFirstStart 装上这个修复的第一次启动：只有旧版本目录缓存的 ar/am（不看 am），迁入为停放的疑似（就绪、选号排最后），
// 写启动汇总；之后冷启动成功清除记录，下一次启动 ar 不再迁入（不晚于记录文件的 saved_at），没清除的照旧停放、不重复迁入
func TestAuthRequiredLegacyFirstStart(t *testing.T) {
	isolateDisableNotes(t)
	cacheDir := useTempCatalogCacheDir(t)
	root := t.TempDir()
	const legacyA, legacyB, normal = "l1-legacy@example.com", "l2-legacy@example.com", "l3-normal@example.com"
	for _, accountID := range []string{legacyA, legacyB, normal} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	// 旧版本留下的目录缓存：两个账户记过需要登录（legacyB 的认证文件之后改过，am 对不上）
	cache := openCatalogCache(cacheDir, nil)
	markedAt := time.Now().Add(-time.Hour)
	modTime, _ := fileModTime(aistudio.StorageStatePath(filepath.Join(root, legacyA)))
	cache.noteAuthRequired(legacyA, markedAt, modTime)
	cache.noteAuthRequired(legacyB, markedAt.Add(time.Minute), time.Unix(1, 0))
	if err := cache.flush(); err != nil {
		t.Fatal(err)
	}
	first := startAuthRestartGen(t, root)
	for _, accountID := range []string{legacyA, legacyB} {
		if status := testStatus(t, first.admin.pool, accountID); status.State != aistudio.AccountReady {
			t.Fatalf("%s 旧版本记录只停放，应就绪：%+v", accountID, status)
		}
		if note, parked := first.admin.workers.parkedOf(accountID); !parked || note.basis != authBasisLegacy || note.source != authLegacySource {
			t.Fatalf("%s 应停放（旧版本记录）：%+v parked=%t", accountID, note, parked)
		}
	}
	if order := first.admin.workers.deferParked([]string{legacyA, normal, legacyB}); !slices.Equal(order, []string{normal, legacyA, legacyB}) {
		t.Fatalf("候选顺序 %v", order)
	}
	if !hasLogContaining(first.service.requests, "启动时恢复需要登录记录 | 需要重新登录=0（", "| 停放的疑似=2（接口 0、确认身份页 0、同一出口成批 0、旧版本记录 2；", "| 旧版本记录迁入=2 |") {
		t.Fatalf("应写启动汇总，日志 = %v", first.logs())
	}
	// legacyA 冷启动成功：清除记录、恢复正常排序
	first.service.noteWorkerBrowserReady(legacyA, "")
	if _, parked := first.admin.workers.parkedOf(legacyA); parked {
		t.Fatal("冷启动成功后应清除停放")
	}
	if !hasLogContaining(first.service.requests, "已清除需要重新登录记录 | 原记录=停放的疑似/旧版本记录 | 来源=Worker 启动成功") {
		t.Fatalf("应写清除记录的日志，日志 = %v", first.logs())
	}
	first.shutdown(t)
	if marks := openCatalogCache(cacheDir, nil).legacyAuthMarks(); len(marks) != 2 {
		t.Fatalf("目录缓存的 ar 留给回退旧版本用，不应清掉：%v", marks)
	}
	second := startAuthRestartGen(t, root)
	if _, parked := second.admin.workers.parkedOf(legacyA); parked {
		t.Fatal("已清除的旧版本记录不应再迁入（ar 不晚于记录文件的 saved_at）")
	}
	if _, parked := second.admin.workers.parkedOf(legacyB); !parked {
		t.Fatal("没清除的旧版本记录应照旧停放")
	}
	if !hasLogContaining(second.service.requests, "| 停放的疑似=1（接口 0、确认身份页 0、同一出口成批 0、旧版本记录 1；", "| 旧版本记录迁入=0 |") {
		t.Fatalf("第二次启动不重复迁入，日志 = %v", second.logs())
	}
}

// TestAuthRequiredIdentityChangeKeeps403 记录的登录签名与当前不同（服务停止期间换了登录）时只删需要登录记录：按当前登录签名登记的 403 与冷却
// 保留，不当成停服期间重新上传、不清 403（评审探针 B 的场景）
func TestAuthRequiredIdentityChangeKeeps403(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const accountID = "x2-relogin@example.com"
	writeEnableTestAccount(t, root, accountID, true)
	first := startAuthRestartGen(t, root)
	pool := first.admin.pool
	if err := pool.SetCatalog(accountID, aistudio.BenefitTierFree, []aistudio.Model{
		{ID: "alpha", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	message := "AI Studio StreamGenerateContent HTTP 403 code=7 PERMISSION_DENIED: The caller does not have permission"
	first.service.recordPermissionDenied(accountID, "alpha", aistudio.ChannelPlayground, message, now, nil)
	if err := pool.MarkCooldownIfGeneration(accountID, "alpha", pool.ModelAccessGeneration(accountID), now, now.Add(6*time.Hour), forbiddenModelReasonPrefix+message); err != nil {
		t.Fatal(err)
	}
	first.shutdown(t)
	// 过时的需要登录记录：记下的登录签名是更早那次登录的
	stale := authRequiredFile{Version: authRequiredVersion, SavedAt: time.Now().UTC(), Accounts: map[string]*authRequiredEntry{accountID: {
		Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Identity: "0000000000000000",
		FirstAt: now.Add(-time.Hour), At: now.Add(-time.Hour), Count: 1, ReviewAt: now.Add(time.Hour),
	}}}
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, authRequiredFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	second := startAuthRestartGen(t, root)
	pool = second.admin.pool
	if _, recorded := second.service.authRequired.entryOf(accountID); recorded || pool.AuthHold(accountID) != "" {
		t.Fatal("登录签名变了的需要登录记录应删除")
	}
	if _, listed := second.service.permissionDenied.identities()[accountID]; !listed {
		t.Fatal("按当前登录签名登记的 403 应保留")
	}
	active := 0
	for _, cooldown := range testStatus(t, pool, accountID).Cooldowns {
		if cooldown.Active(time.Now()) && strings.HasPrefix(cooldown.Reason, forbiddenModelReasonPrefix) {
			active++
		}
	}
	if active == 0 {
		t.Fatal("403 冷却应保留")
	}
	if hasLogContaining(second.service.requests, "服务停止期间认证文件已重新上传") || hasLogContaining(second.service.requests, "清除 403 无权限记录与冷却") {
		t.Fatalf("不应按重新上传清除 403，日志 = %v", second.logs())
	}
	if !hasLogContaining(second.service.requests, "启动时恢复需要登录记录 |", "| 换了登录已清除=1 |", "| 403 无权限保留=1 |") {
		t.Fatalf("启动汇总，日志 = %v", second.logs())
	}
}

// parkedTestEnv 为停放测试环境：newDrainEnv 加上需要登录登记表（内存）与生成服务回调，parked 为停放的疑似账户（接口证据，就绪）
func parkedTestEnv(t *testing.T, accounts []string, warmTarget int, maxActive int, parked ...string) *drainEnv {
	t.Helper()
	env := newDrainEnv(t, accounts, warmTarget, maxActive)
	env.service.authRequired = newAuthRequiredRegistry("", env.requests)
	note := authRequiredHook(env.service.noteAuthRequired)
	env.manager.authRequired.Store(&note)
	ready := env.service.noteWorkerBrowserReady
	env.manager.browserReady.Store(&ready)
	for _, accountID := range parked {
		env.service.recordAuthMark(accountID, accountID, apiMark(authFromGeneration, authFailureError()), time.Now())
		if testStatus(t, env.pool, accountID).State != aistudio.AccountReady {
			t.Fatalf("%s 停放后应仍就绪", accountID)
		}
	}
	return env
}

// TestParkedAccountsLastInColdStart 停放的疑似账户在冷启动与选号路径里排在最后：有别的候选时预热、替补、后台扩容、请求现场冷启动都不选它；
// 没有别的候选时照样用，启动前写一行“启动停放的疑似账户”，冷启动成功即清除记录；请求成功同样清除
func TestParkedAccountsLastInColdStart(t *testing.T) {
	const parkedID, normalID = "p1-parked@example.com", "p2-normal@example.com"
	accounts := []string{parkedID, normalID}
	t.Run("预热", func(t *testing.T) {
		env := parkedTestEnv(t, accounts, 1, 2, parkedID)
		if err := <-env.manager.StartPrewarm(env.ctx); err != nil {
			t.Fatal(err)
		}
		waitPrewarmDone(t, env.manager, 1)
		if warm := sortedWarm(env.manager); !slices.Equal(warm, []string{normalID}) {
			t.Fatalf("预热应先启动不停放的账户，驻留 Worker = %v", warm)
		}
	})
	t.Run("替补与扩容", func(t *testing.T) {
		env := parkedTestEnv(t, accounts, 1, 2, parkedID)
		models := []string{testRuntimeModel}
		if got := env.manager.pickReplacement(env.ctx, aistudio.PoolScopeNormal, models, env.manager.WarmAccountIDs()); got != normalID {
			t.Fatalf("替补应先选不停放的账户，实际 %q", got)
		}
		capacity := env.manager.standbyCapacity(env.manager.WarmAccountIDs(), testRuntimeModel)
		if got := capacity.expandable(accounts); got != normalID {
			t.Fatalf("后台扩容应先选不停放的账户，实际 %q", got)
		}
		if got := capacity.promotable(accounts, true); got != normalID {
			t.Fatalf("请求现场冷启动应先选不停放的账户，实际 %q", got)
		}
		// 不停放的账户被停用：只剩停放的账户时照样选
		if _, _, err := env.pool.SetEnabled(normalID, false); err != nil {
			t.Fatal(err)
		}
		if got := env.manager.pickReplacement(env.ctx, aistudio.PoolScopeNormal, models, env.manager.WarmAccountIDs()); got != parkedID {
			t.Fatalf("没有别的候选时替补应选停放的账户，实际 %q", got)
		}
	})
	t.Run("请求现场", func(t *testing.T) {
		env := parkedTestEnv(t, accounts, 0, 2, parkedID)
		ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
		defer cancel()
		lease, err := env.service.acquireWarmLease(ctx, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"})
		if err != nil {
			t.Fatal(err)
		}
		if lease.Account().ID != normalID {
			t.Fatalf("请求现场冷启动应先选不停放的账户，实际 %s", lease.Account().ID)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
		// 只剩停放的账户：照样冷启动它，启动前写一行，冷启动成功清除记录
		if _, _, err := env.pool.SetEnabled(normalID, false); err != nil {
			t.Fatal(err)
		}
		lease, err = env.service.acquireWarmLease(ctx, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"})
		if err != nil {
			t.Fatal(err)
		}
		if lease.Account().ID != parkedID {
			t.Fatalf("没有别的候选时应用停放的账户，实际 %s", lease.Account().ID)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
		if !hasLogContaining(env.requests, "启动停放的疑似账户（没有其他可用账户，或请求固定了这个账户） | 启动来源=按需 | 原判定=接口 401（来源=生成，于 ") {
			t.Fatalf("应写启动停放账户的日志，日志 = %v", serviceLogMessages(env.requests))
		}
		if _, recorded := env.service.authRequired.entryOf(parkedID); recorded || env.manager.parkedCount() != 0 {
			t.Fatal("冷启动成功后应清除记录与停放")
		}
		if !hasLogContaining(env.requests, "已清除需要重新登录记录 | 原记录=停放的疑似/接口 401 | 来源=Worker 启动成功") {
			t.Fatalf("应写清除记录的日志，日志 = %v", serviceLogMessages(env.requests))
		}
		// 已有 Worker 的账户再被停放（例如按接口证据记下后又恢复）：请求成功清除记录
		env.service.recordAuthMark(parkedID, parkedID, apiMark(authFromGeneration, authFailureError()), time.Now())
		env.service.service = newSwitchUpstream()
		env.service.timeout.Store(int64(time.Minute))
		if _, err, _ := runModelRequest(t, env.service, "req-parked-ok", parkedID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
		if _, recorded := env.service.authRequired.entryOf(parkedID); recorded {
			t.Fatal("请求成功后应清除记录")
		}
		if !hasLogContaining(env.requests, "已清除需要重新登录记录 | 原记录=停放的疑似/接口 401 | 来源=请求成功") {
			t.Fatalf("应写清除记录的日志，日志 = %v", serviceLogMessages(env.requests))
		}
	})
}

// TestAuthRecordClearedByVerifyEvenDisabled 管理验证通过清除需要登录记录，不论账户是否停用：验证通过会 ResetModelAccess，
// 清除按记录本身，不看“标记后成功过”；之后启用为就绪（评审第 3 条）
func TestAuthRecordClearedByVerifyEvenDisabled(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const accountID = "v1-disabled@example.com"
	writeEnableTestAccount(t, root, accountID, true)
	gen := startAuthRestartGen(t, root)
	pool := gen.admin.pool
	if marked, err := gen.admin.workers.markStartupAuthRequired(accountID, pool.AuthGeneration(accountID), time.Now(), startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("marked=%t err=%v", marked, err)
	}
	if _, _, err := pool.SetEnabled(accountID, false); err != nil {
		t.Fatal(err)
	}
	gen.admin.login = &verifyTestLogin{verification: aistudio.LoginVerification{Authenticated: true}}
	if account, err := gen.admin.VerifyAccount(context.Background(), accountID); err != nil || account.Authenticated == nil || !*account.Authenticated {
		t.Fatalf("验证应通过：%+v err=%v", account, err)
	}
	// 浏览器已登录之后的接口复核走真实的 ProbeLogin，经本地假上游（不连外网）按登录有效应答
	if gen.upstream.count("GetAiStudioBenefitTier") == 0 || !hasLogContaining(gen.service.requests, "账户验证完成 | 已认证=true", "接口复核=通过") {
		t.Fatalf("接口复核应经假上游并通过：GetAiStudioBenefitTier %d 次，日志 = %v", gen.upstream.count("GetAiStudioBenefitTier"), gen.logs())
	}
	if _, recorded := gen.service.authRequired.entryOf(accountID); recorded || pool.AuthHold(accountID) != "" {
		t.Fatal("停用账户验证通过也应清除记录与保持")
	}
	if !hasLogContaining(gen.service.requests, "已清除需要重新登录记录 | 原记录=需要重新登录/浏览器登录页 | 来源=管理验证通过") {
		t.Fatalf("应写清除记录的日志，日志 = %v", gen.logs())
	}
	if _, _, err := pool.SetEnabled(accountID, true); err != nil {
		t.Fatal(err)
	}
	if status := testStatus(t, pool, accountID); status.State != aistudio.AccountReady {
		t.Fatalf("验证通过后启用应为就绪：%+v", status)
	}
}

// TestAuthRequiredReviewEgressProof 后台复核停在登录页时看出口是否已恢复（reviewEgressUnprovenLocked）：
//   - 记录是同一出口的成批停放、出口在那之后没有浏览器成功：仍按成批停放；出口最近 1 小时内有过浏览器成功：记为需要重新登录；
//   - 记录是成批停放、复核换了出口（IP 池新会话）：记为需要重新登录；
//   - 这个出口 1 小时内非复核来源的成批判定成立过、之后没有浏览器成功：别的停放记录（接口证据）复核停在登录页同样按成批停放；
//   - 出口的浏览器成功早于 1 小时：不算已恢复
func TestAuthRequiredReviewEgressProof(t *testing.T) {
	registry := newAuthRequiredRegistry("", nil)
	registry.random = func() float64 { return 0.5 }
	now := time.Now()
	review := func(accountID string, egress string, at time.Time) authRequiredEntry {
		t.Helper()
		return registry.record(accountID, authRecordInput{
			evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromReview.String(), egress: egress, review: true,
		}, at).entry
	}
	// 成批停放的记录（出口 e1、e2），由非复核来源的成批判定写下：之后成批成立的时刻挪到 2 小时前（只剩记录本身的成批依据）
	registry.mu.Lock()
	for _, accountID := range []string{"b1@example.com", "b2@example.com", "b3@example.com"} {
		egress := "e1"
		if accountID == "b3@example.com" {
			egress = "e2"
		}
		registry.accounts[accountID] = &authRequiredEntry{
			Kind: authKindSuspect, Basis: authBasisBatch, Evidence: authEvidenceBrowserName, Egress: egress,
			FirstAt: now.Add(-40 * time.Minute), At: now.Add(-40 * time.Minute), Count: 1,
		}
	}
	registry.mu.Unlock()
	if entry := review("b1@example.com", "e1", now); entry.Kind != authKindSuspect || entry.Basis != authBasisBatch || entry.Reviews != 1 {
		t.Fatalf("同一出口没有浏览器成功，应仍按成批停放：%+v", entry)
	}
	// 复核换了出口：登录页记为需要重新登录
	if entry := review("b3@example.com", "e9", now); entry.Kind != authKindLogin || entry.Basis != authBasisLoginPage {
		t.Fatalf("换了出口复核仍停在登录页应记为需要重新登录：%+v", entry)
	}
	// e1 之后有过浏览器成功：b2 记为需要重新登录
	registry.noteBrowserOK("e1", now.Add(time.Second))
	if entry := review("b2@example.com", "e1", now.Add(2*time.Second)); entry.Kind != authKindLogin || entry.Reviews != 0 {
		t.Fatalf("出口有过浏览器成功之后应记为需要重新登录：%+v", entry)
	}
	// 出口 e3 20 分钟前非复核来源的成批判定成立过、之后没有浏览器成功：接口证据的停放记录复核停在登录页同样按成批停放
	registry.record("api@example.com", authRecordInput{evidence: authEvidenceAPI, source: authFromGeneration.String(), egress: "e3"}, now)
	registry.mu.Lock()
	registry.batchLocked("e3", now).batchAt = now.Add(-20 * time.Minute)
	registry.mu.Unlock()
	if entry := review("api@example.com", "e3", now.Add(time.Minute)); entry.Kind != authKindSuspect || entry.Basis != authBasisBatch {
		t.Fatalf("出口 1 小时内成批成立过、之后没有浏览器成功，复核停在登录页应按成批停放：%+v", entry)
	}
	// 出口 e1 的浏览器成功早于 1 小时：不算已恢复
	registry.mu.Lock()
	registry.accounts["b1@example.com"].At = now.Add(-3 * time.Hour)
	registry.batches["e1"].lastOK = now.Add(-2 * time.Hour)
	registry.mu.Unlock()
	if entry := review("b1@example.com", "e1", now); entry.Kind != authKindSuspect || entry.Basis != authBasisBatch {
		t.Fatalf("出口的浏览器成功早于 1 小时不算已恢复：%+v", entry)
	}
}

// TestAuthRequiredSaveRetriesAfterFailure 登记表写盘失败（磁盘满、目录权限、路径被占）时变化仍记为未保存：下一次 flush（停止服务、关闭）
// 照常写出。需要登录记录、403 无权限与组织停用三张登记表相同
func TestAuthRequiredSaveRetriesAfterFailure(t *testing.T) {
	dir := t.TempDir()
	block := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	authPath, deniedPath, orgPath := block(authRequiredFileName), block(permissionDeniedFileName), block(orgDisabledFileName)
	auth := newAuthRequiredRegistry(dir, nil)
	denied := newPermissionDeniedRegistry(dir, nil)
	org := newOrgDisabledRegistry(dir, nil)
	auth.record("save@example.com", authRecordInput{evidence: authEvidenceAPI, source: authFromGeneration.String()}, time.Now())
	denied.record("save@example.com", "alpha", aistudio.ChannelPlayground, "denied", "", time.Now())
	org.record("save@example.com", "启动", "组织停用", "", aistudio.RestrictionOrgDisabled, time.Now())
	auth.flush()
	denied.flush()
	org.flush()
	for _, path := range []string{authPath, deniedPath, orgPath} {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Fatalf("挡路的目录应还在：%s err=%v", path, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	auth.flush()
	denied.flush()
	org.flush()
	for _, path := range []string{authPath, deniedPath, orgPath} {
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "save@example.com") {
			t.Fatalf("写盘失败后再 flush 应写出：%s err=%v 内容=%s", path, err, data)
		}
	}
}

// TestAuthRequiredRollbackDemotes 回退旧版本运行一段时间后再升级：模型目录缓存最后是旧版本写的（index 没有 auth_records），旧版本不读写需要登录
// 记录、账户可能已经恢复，按记录恢复的需要重新登录降为停放的疑似（依据为旧版本记录，就绪、选号排最后，10 分钟后复核），启动汇总写
// “期间运行过旧版本降为停放”；本版本之后写 index 带上标记，再重启时新判定的需要重新登录照常恢复、不再降级
func TestAuthRequiredRollbackDemotes(t *testing.T) {
	isolateDisableNotes(t)
	cacheDir := useTempCatalogCacheDir(t)
	root := t.TempDir()
	const staleID, freshID = "rb1-stale@example.com", "rb2-fresh@example.com"
	for _, accountID := range []string{staleID, freshID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	first := startAuthRestartGen(t, root)
	markStartupLogin(t, first, staleID)
	first.shutdown(t)
	index := filepath.Join(cacheDir, "index.json")
	data, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	if err := json.Unmarshal(data, &written); err != nil || written["auth_records"] != float64(authRequiredVersion) {
		t.Fatalf("本版本写的 index 应带 auth_records：%s err=%v", data, err)
	}
	// 模拟回退到旧版本运行过一段时间：旧版本按自己的结构整份重写 index（没有 auth_records）
	delete(written, "auth_records")
	written["saved_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	if data, err = json.Marshal(written); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, data, 0o600); err != nil {
		t.Fatal(err)
	}
	second := startAuthRestartGen(t, root)
	pool := second.admin.pool
	entry, ok := second.service.authRequired.entryOf(staleID)
	if !ok || entry.Kind != authKindSuspect || entry.Basis != authBasisLegacy || pool.AuthHold(staleID) != "" {
		t.Fatalf("期间运行过旧版本，需要重新登录应降为停放的疑似：%+v 保持=%q", entry, pool.AuthHold(staleID))
	}
	if status := testStatus(t, pool, staleID); status.State != aistudio.AccountReady {
		t.Fatalf("降为停放后应就绪：%+v", status)
	}
	if note, parked := second.admin.workers.parkedOf(staleID); !parked || note.basis != authBasisLegacy {
		t.Fatalf("应进停放集合：%+v parked=%t", note, parked)
	}
	if delay := time.Until(entry.ReviewAt); delay <= 0 || delay > authRestoreReviewDelay {
		t.Fatalf("应 10 分钟内复核，实际 %s 后", delay)
	}
	if !hasLogContaining(second.service.requests, "启动时恢复需要登录记录 | 需要重新登录=0（", "、旧版本记录 1；", "| 期间运行过旧版本降为停放=1 |") {
		t.Fatalf("应写启动汇总，日志 = %v", second.logs())
	}
	// 本次运行新判定的需要重新登录：关停（index 带上标记）后再启动照常恢复，不再降级
	markStartupLogin(t, second, freshID)
	second.shutdown(t)
	third := startAuthRestartGen(t, root)
	if entry, _ := third.service.authRequired.entryOf(freshID); entry.Kind != authKindLogin || third.admin.pool.AuthHold(freshID) == "" {
		t.Fatalf("没有旧版本运行过，需要重新登录应照常恢复：%+v", entry)
	}
	if !hasLogContaining(third.service.requests, "启动时恢复需要登录记录 | 需要重新登录=1（", "| 期间运行过旧版本降为停放=0 |") {
		t.Fatalf("应写启动汇总，日志 = %v", third.logs())
	}
}

// TestParkedAccountsDataPaths 转写、Live、Veo 由账户池在候选里按账户 ID 轮转选号、不看候选顺序（第 2 轮复查：Veo 原先连候选都不限定，
// 停放的账户与正常账户同等被选中、请求现场冷启动；转写与 Live 把停放的账户排在候选最后同样不起作用）：还有别的可用候选时从备用账户里
// 去掉停放的疑似账户，按候选选号只选到正常账户；没有别的候选时照旧保留（Veo 不限定候选）。启动停放账户的日志按冷启动来源写原因
func TestParkedAccountsDataPaths(t *testing.T) {
	const parkedA, parkedB, normalID = "dp-a-parked@example.com", "dp-b-parked@example.com", "dp-z-normal@example.com"
	accounts := []string{parkedA, parkedB, normalID}
	env := parkedTestEnv(t, accounts, 0, 3, parkedA, parkedB)
	for _, accountID := range accounts {
		if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, []aistudio.Model{{
			ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens", "bidiGenerateContent", "predictLongRunning"},
			Capabilities: map[string]bool{"chat_model": true, "transcription_output": true},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	ctx := env.ctx
	pick := func(selection aistudio.AccountSelection) []string {
		t.Helper()
		picked := make([]string, 0, 4)
		for range 4 {
			lease, err := env.pool.AcquireFor(ctx, selection)
			if err != nil {
				t.Fatal(err)
			}
			picked = append(picked, lease.Account().ID)
			if err := lease.Release(); err != nil {
				t.Fatal(err)
			}
		}
		return picked
	}
	only := func(picked []string, accountID string) bool {
		return !slices.ContainsFunc(picked, func(id string) bool { return id != accountID })
	}
	video := env.service.videoCandidates(ctx, testRuntimeModel)
	if !slices.Equal(video, []string{normalID}) {
		t.Fatalf("Veo 候选 %v，期望只有不停放的账户", video)
	}
	if picked := pick(aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "predictLongRunning", AllowedAccountIDs: video}); !only(picked, normalID) {
		t.Fatalf("Veo 按候选选号 %v，期望只选不停放的账户", picked)
	}
	transcription, err := env.service.transcriptionCandidates(ctx, testRuntimeModel)
	if err != nil || !slices.Equal(transcription, []string{normalID}) {
		t.Fatalf("转写候选 %v err=%v，期望只有不停放的账户", transcription, err)
	}
	if picked := pick(aistudio.AccountSelection{
		ModelID: testRuntimeModel, ModelAccessScope: testRuntimeModel, Method: "generateContent",
		Capability: "transcription_output", AllowedAccountIDs: transcription,
	}); !only(picked, normalID) {
		t.Fatalf("转写按候选选号 %v，期望只选不停放的账户", picked)
	}
	bidi, err := env.service.bidiCandidates(ctx, testRuntimeModel, "")
	if err != nil || !slices.Equal(bidi, []string{normalID}) {
		t.Fatalf("Live 候选 %v err=%v，期望只有不停放的账户", bidi, err)
	}
	// 不停放的账户停用：没有别的候选时照旧保留停放的账户（Veo 不限定候选）
	if _, _, err := env.pool.SetEnabled(normalID, false); err != nil {
		t.Fatal(err)
	}
	if video := env.service.videoCandidates(ctx, testRuntimeModel); video != nil {
		t.Fatalf("没有别的候选时 Veo 不应限定候选，实际 %v", video)
	}
	if transcription, err := env.service.transcriptionCandidates(ctx, testRuntimeModel); err != nil ||
		!slices.Equal(slices.Sorted(slices.Values(transcription)), []string{parkedA, parkedB}) {
		t.Fatalf("没有别的候选时转写候选 %v err=%v，期望保留停放的账户", transcription, err)
	}
	// 数据路径经 Worker() 冷启动停放的账户（按需）：原因写“没有其他可用账户，或请求固定了这个账户”
	if _, err := env.manager.Worker(ctx, parkedA, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	if !hasLogContaining(env.requests, "启动停放的疑似账户（没有其他可用账户，或请求固定了这个账户） | 启动来源=按需 | 原判定=接口 401（来源=生成，于 ") {
		t.Fatalf("应按冷启动来源写启动停放账户的原因，日志 = %v", serviceLogMessages(env.requests))
	}
	for source, reason := range map[string]string{
		workerStartPrewarm: "没有其他可用账户", workerStartReplacement: "没有其他可用账户", workerStartExpand: "没有其他可用账户",
		workerStartCoverage: "没有其他可用账户", workerStartOnDemand: "没有其他可用账户，或请求固定了这个账户",
		workerStartReopen: "原 Worker 已不在，重新启动",
	} {
		if got := parkedStartReason(source); got != reason {
			t.Fatalf("来源 %s 的原因 %q，期望 %q", source, got, reason)
		}
	}
}

// TestAuthVerifyLoginReviewSooner 管理验证（含新账户与重新上传后的自动验证）停在登录页记为需要重新登录，首次复核在 1 小时后
// （第 2 轮复查：验证的结论不带本机代理中转记到的上游失败，出口异常时也会记下；复核走 Worker 启动路径、能排除它）；复核仍停在登录页时
// 照常按退避（48 小时）；Worker 启动停在登录页的仍是 24 小时左右
func TestAuthVerifyLoginReviewSooner(t *testing.T) {
	isolateDisableNotes(t)
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	const verifyID, startupID = "vs1-verify@example.com", "vs2-startup@example.com"
	for _, accountID := range []string{verifyID, startupID} {
		writeEnableTestAccount(t, root, accountID, true)
	}
	gen := startAuthRestartGen(t, root)
	gen.service.authRequired.random = func() float64 { return 0.5 }
	gen.admin.login = &verifyTestLogin{verification: aistudio.LoginVerification{
		Authenticated: false, Reason: "AI Studio 登录已失效", PageURL: "accounts.google.com/ServiceLogin",
	}}
	startedAt := time.Now()
	if _, err := gen.admin.VerifyAccount(context.Background(), verifyID); err != nil {
		t.Fatal(err)
	}
	entry, ok := gen.service.authRequired.entryOf(verifyID)
	if delay := entry.ReviewAt.Sub(startedAt); !ok || entry.Kind != authKindLogin || entry.Source != "管理验证" ||
		delay < 59*time.Minute || delay > 61*time.Minute {
		t.Fatalf("管理验证判定的需要重新登录应 1 小时后复核：%+v（%s）", entry, delay)
	}
	markStartupLogin(t, gen, startupID)
	if startup, _ := gen.service.authRequired.entryOf(startupID); startup.ReviewAt.Sub(startedAt) < 23*time.Hour {
		t.Fatalf("Worker 启动停在登录页的应 24 小时左右复核：%+v", startup)
	}
	// 复核仍停在登录页：照常按退避
	reviewed := gen.service.authRequired.record(verifyID, authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromReview.String(), egress: "e9", review: true,
	}, startedAt.Add(time.Hour)).entry
	if delay := reviewed.ReviewAt.Sub(startedAt.Add(time.Hour)); reviewed.Kind != authKindLogin || reviewed.Reviews != 1 ||
		delay < 47*time.Hour || delay > 49*time.Hour {
		t.Fatalf("复核仍停在登录页应按退避 48 小时后再复核：%+v（%s）", reviewed, delay)
	}
}

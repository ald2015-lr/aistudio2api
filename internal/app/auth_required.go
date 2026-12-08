package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 需要重新登录的持久记录（重启或更新后“需要重新登录”的账户被当成有效，正常调用要很久才恢复）。原先需要登录只在内存，重启后只要签名
// Cookie 还在就全部回到就绪，唯一的补偿（目录缓存里的 ar/am 疑似名单）只影响预热排序，又被目录同步用接口“证明有效”后清掉：
//   - 记录只由 noteAuthRequired 写（唯一入口，调用方显式带来源与证据，见 auth_evidence.go），存在账户目录下的 .auth-required.json
//     （与 .permission-denied.json、.org-disabled.json 同一目录；不写进各账户的 runtime-state.json：原项目严格解析它，回退时带新字段的账户
//     整目录被跳过）。变化 2 秒内合并原子写一次，关闭时写出；
//   - 两种记录：需要重新登录（kind=login）只来自浏览器证据：Worker 启动或管理验证时浏览器停在 Google 登录页，且不是同一出口短时间内成批
//     出现（见 authBatchWindow；后台复核在出口还没证明已恢复时同样按成批，见 reviewEgressUnprovenLocked）。重启后给账户池挂上保持
//     （aistudio.AccountPool.SetAuthHold），仍不可调度，账户页的原因写明“重启前已判定”；期间运行过旧版本时降为停放（见 restoreAuthRequired）；
//     停放的疑似（kind=suspect）：接口证据、确认身份或挑战页、同一出口成批的登录页、旧版本目录缓存的 ar 迁入。重启后仍就绪，但在冷启动与
//     选号路径（预热、请求现场冷启动、后台扩容、替补、补充池、补覆盖）里排在最后（见 deferParked），转写、Live 与不固定账户的 Veo 有别的可用
//     候选时不选它（账户池不看候选顺序，见 withoutParkedStandby），没有别的候选时才用；冷启动成功即清除记录（磁盘 Cookie 过期的账户浏览器常能自愈）；
//   - 清除只按显式事件（见 forgetAuthRecord）：登录签名变了、管理验证通过、浏览器重新登录、Chrome 重新导入、重新上传（运行中或停服期间，
//     不论是否停用）、Worker 启动成功、请求成功、接口定期复核通过、续签成功、账户删除。目录同步成功、本服务自写认证文件、重启都不清除，
//     恢复判定也不看模型资格的成功时间（验证通过会 ResetModelAccess）；
//   - 403 与组织停用不在这里：它们各自的登记按登录签名对账（reconcilePermissionDenied、reconcileOrgDisabled），登录签名变了这里只删本记录。
//
// 多个进程共用账户目录时，记录在启动时读取，各进程整份覆盖写（与 403、组织停用登记同一口径）。同一进程内同一路径共用一份登记表：
// 进程内重建生成服务时新旧两代读写同一个对象（见 authRequiredRegistries），保持却在各代自己的账户池里：另一代清除或改了记录后留下的保持
// 由 releaseOrphanHolds 放开（后台复核循环每分钟一次，显式的恢复事件遇到没有记录的账户时立即）

const (
	authRequiredFileName  = ".auth-required.json"
	authRequiredSaveDelay = 2 * time.Second
	authRequiredVersion   = 1
	// authRequiredMessageLimit 为记录的原文的最大字数
	authRequiredMessageLimit = 200
)

// 记录的种类（kind）
const (
	// authKindLogin 为需要重新登录：浏览器证据、登录页、不是成批。重启后仍不可调度
	authKindLogin = "login"
	// authKindSuspect 为停放的疑似：重启后仍就绪，冷启动与选号排在最后
	authKindSuspect = "suspect"
)

// 记录的依据（basis）
const (
	authBasisLoginPage = "login_page"
	authBasisChallenge = "challenge_page"
	authBasisBatch     = "batch"
	authBasisAPI       = "api"
	authBasisLegacy    = "legacy"
)

// 记录的证据（evidence，写进文件）
const (
	authEvidenceBrowserName = "browser"
	authEvidenceAPIName     = "api"
	authEvidenceLegacyName  = "legacy"
)

// authLegacySource 为旧版本目录缓存迁入的记录的来源
const authLegacySource = "旧版本目录缓存"

// 清除记录的来源（forgetAuthRecord）：请求成功与 Worker 启动成功只在原记录是停放的疑似时写日志
const (
	authClearRequestOK   = "请求成功"
	authClearWorkerReady = "Worker 启动成功"
	authClearRecheckOK   = "登录复核通过"
	authClearRenewed     = "续签成功"
	// authClearReviewOK、authClearReviewOrg 为后台浏览器复核（见 auth_review.go）确认浏览器能登录、页面停在组织停用页；
	// authClearAdmin 为管理页一键解除（见 auth_required_admin.go）
	authClearReviewOK  = "后台复核通过"
	authClearReviewOrg = "后台复核：组织停用"
	authClearAdmin     = "管理员解除"
	// authClearSweep 为后台复核循环定期放开没有对应记录的需要登录保持（见 releaseOrphanHolds）
	authClearSweep = "定期检查"
)

// authHoldSweepInterval 为放开没有对应记录的需要登录保持的检查间隔（见 releaseOrphanHolds；在后台复核循环里做，生成服务进入运行即开始）
const authHoldSweepInterval = time.Minute

const (
	// authBatchWindow 与 authBatchMinLogin 为同一出口成批判定：同一出口（EgressID）最近 10 分钟里非复核来源的浏览器登录页标记
	// 不少于 5 次、且多于同一出口的浏览器成功登录次数时成立，这次与窗口内同一出口的登录页记录都按疑似停放（出口被风控时成批跳登录页，
	// 不持久挡住）；动态 IP 池每个会话一个出口，基本不会成批
	authBatchWindow   = 10 * time.Minute
	authBatchMinLogin = 5
	// authBatchMemory 为后台复核看出口是否已恢复的时长：同一出口的成批停放记录（或这个出口 1 小时内成批判定成立过）复核时仍停在登录页，
	// 而这个出口在那之后、最近 1 小时内没有浏览器成功登录，按出口还没恢复处理，仍记为成批停放（见 reviewEgressUnprovenLocked）。
	// 换了出口（IP 池新会话）复核、或出口有过浏览器成功之后，登录页照常记为需要重新登录
	authBatchMemory = time.Hour
	// authBatchPrune 为成批判定的出口数达到这么多时清掉窗口外的
	authBatchPrune = 1024
)

// 记录的复核时间（后台浏览器复核按它取到期的记录）
const (
	// authLoginReviewFirst 与 authLoginReviewMax 为需要重新登录的到期复核：24 小时后，之后按 ×2 退避，最长 7 天（×U(0.9,1.1)）
	authLoginReviewFirst = 24 * time.Hour
	authLoginReviewMax   = 7 * 24 * time.Hour
	// authVerifyReviewFirst 为管理验证（含新账户与重新上传后的自动验证）判定的需要重新登录的首次复核：1 小时后（与确认身份页相同），之后照常
	// 按 ×2 退避（第二次起 48 小时、4 天、7 天）。验证路径的结论不带本机代理中转记到的上游失败（Worker 启动路径不把那种登录页当成需要登录，
	// 见 aistudio.loginPageRedirect），出口异常时停在登录页也会记下；复核走 Worker 启动路径、能排除它，误判在 1 小时内纠正
	authVerifyReviewFirst = time.Hour
	// authAPIReviewFirst、authChallengeReviewFirst、authBatchReviewFirst 为停放的疑似的首次复核：接口证据 30 分钟后（让接口定期复核先试一次）、
	// 挑战页 1 小时、成批 30 分钟
	authAPIReviewFirst       = 30 * time.Minute
	authChallengeReviewFirst = time.Hour
	authBatchReviewFirst     = 30 * time.Minute
	// authRestoreReviewDelay 为旧版本迁入与重启恢复时复核时间为零或已过的停放记录排的复核：启动后 10 分钟
	authRestoreReviewDelay = 10 * time.Minute
	// authSuspectReviewBase 与 authSuspectReviewMax 为停放的疑似复核后仍未恢复的退避：2、4、8、16 小时，最长 24 小时
	authSuspectReviewBase = 2 * time.Hour
	authSuspectReviewMax  = 24 * time.Hour
)

// authRequiredEntry 为一个账户的需要登录记录（字段与 .auth-required.json 一致）
type authRequiredEntry struct {
	// Kind 为种类（login、suspect），Basis 为依据（login_page、challenge_page、batch、api、legacy），Evidence 为证据（browser、api、legacy）
	Kind     string `json:"kind"`
	Basis    string `json:"basis"`
	Evidence string `json:"evidence"`
	// Source 为最近一次标记的来源（生成、流内、续签重放、启动、目录同步、管理验证、其他请求、后台复核、旧版本目录缓存）
	Source string `json:"source"`
	// Page 为浏览器证据的页面（host+path，不含查询参数）；Egress 为出口编号（aistudio.EgressID，不含代理原文）
	Page   string `json:"page,omitempty"`
	Egress string `json:"egress,omitempty"`
	// Identity 为标记时的登录签名（aistudio.LoginIdentity）：启动时与当前不同（服务停止期间换了登录）的记录直接删除
	Identity string    `json:"identity,omitempty"`
	FirstAt  time.Time `json:"first_at"`
	At       time.Time `json:"at"`
	Count    int       `json:"count"`
	// Message 为最近一次的原文：最多 200 字，邮箱打码，url=<地址> 只留 host+path
	Message string `json:"message,omitempty"`
	// ReviewAt 为下一次后台复核的时间，Reviews 为复核过的次数，ReviewFailures 为复核连续出错的次数
	ReviewAt       time.Time `json:"review_at"`
	Reviews        int       `json:"reviews"`
	ReviewFailures int       `json:"review_failures"`
}

// authRequiredFile 为 .auth-required.json
type authRequiredFile struct {
	Version  int                           `json:"version"`
	SavedAt  time.Time                     `json:"saved_at"`
	Accounts map[string]*authRequiredEntry `json:"accounts"`
}

// authBatchBucket 为一个出口一分钟内的计数：login 为非复核来源的浏览器登录页标记次数，success 为浏览器成功登录次数
type authBatchBucket struct {
	minute         int64
	login, success int
}

// authBatchState 为一个出口的成批判定状态：最近 10 个分钟桶与判定当前是否成立（从不成立变为成立时写一行日志）；batchAt 为非复核来源的
// 成批判定最近一次成立的时刻，lastOK 为最近一次浏览器成功登录的时刻（后台复核据此看出口是否已恢复，见 reviewEgressUnprovenLocked）
type authBatchState struct {
	buckets [10]authBatchBucket
	active  bool
	batchAt time.Time
	lastOK  time.Time
}

// add 在 now 所在的分钟桶里计数
func (state *authBatchState) add(now time.Time, login int, success int) {
	minute := now.Unix() / 60
	bucket := &state.buckets[minute%int64(len(state.buckets))]
	if bucket.minute != minute {
		*bucket = authBatchBucket{minute: minute}
	}
	bucket.login += login
	bucket.success += success
}

// counts 返回最近 authBatchWindow（10 个整分钟，含当前分钟）的登录页与成功次数
func (state *authBatchState) counts(now time.Time) (int, int) {
	minute := now.Unix() / 60
	login, success := 0, 0
	for _, bucket := range state.buckets {
		if age := minute - bucket.minute; age >= 0 && age < int64(len(state.buckets)) {
			login += bucket.login
			success += bucket.success
		}
	}
	return login, success
}

// latestMinute 返回最晚一个有计数的分钟
func (state *authBatchState) latestMinute() int64 {
	latest := int64(0)
	for _, bucket := range state.buckets {
		latest = max(latest, bucket.minute)
	}
	return latest
}

// batchEstablished 判断同一出口成批是否成立：登录页不少于 authBatchMinLogin 次、且多于浏览器成功次数
func batchEstablished(login int, success int) bool {
	return login >= authBatchMinLogin && login > success
}

// authRecordInput 为一次标记要写进记录的内容（recordAuthMark 在账户池锁外准备好）
type authRecordInput struct {
	evidence authEvidence
	pageKind authPageKind
	source   string
	page     string
	// egress 为出口编号（aistudio.EgressID）
	egress   string
	identity string
	message  string
	review   bool
}

// authRecordResult 为一次标记的结果：entry 为写入后的记录副本；downgraded 为成批判定成立时回溯改为停放的其他账户（调用方撤下它们的保持）；
// batchStarted 为这次让同一出口成批判定从不成立变为成立（调用方写一行日志），batchLogin、batchSuccess 为当时的计数
type authRecordResult struct {
	entry                    authRequiredEntry
	downgraded               []string
	batchStarted             bool
	batchLogin, batchSuccess int
}

// authRequiredRegistry 为需要登录记录的登记表。方法全部 nil 安全：nil 登记表（测试直接构造的服务）只按证据算出记录、不保存、不做成批判定。
// mu 是叶子锁：持有时不调用账户池、Worker 管理器与日志之外的任何东西（实际连日志也不写）
type authRequiredRegistry struct {
	mu       sync.RWMutex
	path     string
	requests *requestRegistry
	accounts map[string]*authRequiredEntry
	// horizon 为登记表已知的最晚时刻：读入时为文件的 saved_at，之后取每次写盘与每次标记中较晚的。旧版本目录缓存的 ar 晚于它才迁入
	// （第一次装上时为零，全部迁入；进程内重建时本进程自己写的 ar 都不晚于它，见 migrateLegacy）
	horizon time.Time
	// batches 为各出口的成批判定状态（只在内存）
	batches   map[string]*authBatchState
	dirty     bool
	saveTimer *time.Timer
	// saveMu 让写文件按快照的先后进行（同 orgDisabledRegistry）
	saveMu sync.Mutex
	// random 返回 [0,1) 的随机数，为空时用 math/rand（只给包内测试固定）
	random func() float64
}

// authRequiredRegistries 按文件路径共用登记表（原因同 permissionDeniedRegistries：进程内重建生成服务时新旧实例读写同一个文件）
var authRequiredRegistries = struct {
	mu     sync.Mutex
	byPath map[string]*authRequiredRegistry
}{byPath: make(map[string]*authRequiredRegistry)}

// openAuthRequiredRegistry 返回账户目录对应的登记表，同一进程内同一目录只读取一次文件；directory 为空时只保存在内存中
func openAuthRequiredRegistry(directory string, requests *requestRegistry) *authRequiredRegistry {
	if strings.TrimSpace(directory) == "" {
		return newAuthRequiredRegistry("", requests)
	}
	path := filepath.Join(directory, authRequiredFileName)
	authRequiredRegistries.mu.Lock()
	defer authRequiredRegistries.mu.Unlock()
	if registry := authRequiredRegistries.byPath[path]; registry != nil {
		return registry
	}
	registry := newAuthRequiredRegistry(directory, requests)
	authRequiredRegistries.byPath[path] = registry
	return registry
}

// newAuthRequiredRegistry 创建登记表并读取账户目录下保存的记录；读不出来或版本不符时写一行 WARN，从空表开始（与另两张登记表相同）
func newAuthRequiredRegistry(directory string, requests *requestRegistry) *authRequiredRegistry {
	registry := &authRequiredRegistry{
		requests: requests, accounts: make(map[string]*authRequiredEntry), batches: make(map[string]*authBatchState),
	}
	if strings.TrimSpace(directory) == "" {
		return registry
	}
	registry.path = filepath.Join(directory, authRequiredFileName)
	if err := registry.load(); err != nil && requests != nil {
		requests.log("service", "WARN", fmt.Sprintf("需要重新登录记录读取失败，重新开始记录 | 错误=%v", err))
	}
	return registry
}

func (registry *authRequiredRegistry) load() error {
	data, err := os.ReadFile(registry.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored authRequiredFile
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	if stored.Version != authRequiredVersion {
		return fmt.Errorf("记录版本 %d 不符，期望 %d", stored.Version, authRequiredVersion)
	}
	for accountID, entry := range stored.Accounts {
		if entry == nil || strings.TrimSpace(accountID) == "" {
			continue
		}
		if entry.Kind != authKindLogin && entry.Kind != authKindSuspect {
			continue
		}
		registry.accounts[accountID] = entry
	}
	registry.horizon = stored.SavedAt
	return nil
}

// randomValue 返回 [0,1) 的随机数
func (registry *authRequiredRegistry) randomValue() float64 {
	if registry != nil && registry.random != nil {
		return registry.random()
	}
	return rand.Float64()
}

// firstReviewDelay 返回非复核来源的标记之后到第一次后台复核的时间（见文件开头的常量）；source 为标记的来源，管理验证判定的需要重新登录
// 1 小时后复核（见 authVerifyReviewFirst）
func (registry *authRequiredRegistry) firstReviewDelay(kind string, basis string, source string) time.Duration {
	if kind == authKindLogin {
		if source == authFromVerify.String() {
			return authVerifyReviewFirst
		}
		return time.Duration(float64(authLoginReviewFirst) * (0.9 + 0.2*registry.randomValue()))
	}
	switch basis {
	case authBasisChallenge:
		return authChallengeReviewFirst
	case authBasisBatch:
		return authBatchReviewFirst
	case authBasisLegacy:
		return authRestoreReviewDelay
	default:
		return authAPIReviewFirst
	}
}

// reviewDelay 返回第 reviews 次后台复核之后仍未恢复时到下一次复核的时间：需要重新登录 24 小时×2^reviews（最长 7 天，×U(0.9,1.1)），
// 停放的疑似 2 小时×2^(reviews-1)（最长 24 小时）
func (registry *authRequiredRegistry) reviewDelay(kind string, reviews int) time.Duration {
	if kind == authKindLogin {
		delay := min(authLoginReviewFirst<<min(max(reviews, 0), 8), authLoginReviewMax)
		return time.Duration(float64(delay) * (0.9 + 0.2*registry.randomValue()))
	}
	return min(authSuspectReviewBase<<min(max(reviews-1, 0), 8), authSuspectReviewMax)
}

// record 按一次标记写记录：接口证据为停放的疑似（api），浏览器证据的挑战页为停放的疑似（challenge_page），浏览器证据的登录页先过
// 同一出口成批判定：成立时为停放的疑似（batch），否则为需要重新登录（login_page）。后台复核来源的登录页不计入成批判定的次数，但出口还没
// 证明已恢复时（见 reviewEgressUnprovenLocked）同样按成批停放。最近一次证据为准：种类、依据、来源、页面、出口、原文都取这一次的，
// 次数加一，第一次的时间只在新建时写。种类变了时复核次数清零、按新种类排第一次复核（需要重新登录 24 小时后、管理验证判定的 1 小时后，
// 不按之前的复核次数翻倍）；种类没变时非复核来源排第一次复核，复核来源复核次数加一、按退避排下一次。nil 登记表只算出记录、不保存
func (registry *authRequiredRegistry) record(accountID string, input authRecordInput, now time.Time) authRecordResult {
	var result authRecordResult
	kind, basis, evidence := authKindSuspect, authBasisAPI, authEvidenceAPIName
	if input.evidence == authEvidenceBrowser {
		evidence = authEvidenceBrowserName
		kind, basis = authKindSuspect, authBasisChallenge
		if input.pageKind == authPageLogin {
			kind, basis = authKindLogin, authBasisLoginPage
		}
	}
	if registry == nil {
		result.entry = authRequiredEntry{
			Kind: kind, Basis: basis, Evidence: evidence, Source: input.source, Page: input.page, Egress: input.egress,
			Identity: input.identity, FirstAt: now, At: now, Count: 1, Message: input.message,
		}
		return result
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.horizon = laterOf(registry.horizon, now)
	entry := registry.accounts[accountID]
	if kind == authKindLogin {
		state := registry.batchLocked(input.egress, now)
		if !input.review {
			state.add(now, 1, 0)
		}
		login, success := state.counts(now)
		established := batchEstablished(login, success)
		if established || input.review && registry.reviewEgressUnprovenLocked(state, entry, input.egress, now) {
			kind, basis = authKindSuspect, authBasisBatch
		}
		if !input.review {
			if established {
				result.downgraded = registry.downgradeBatchLocked(accountID, input.egress, now)
				if !state.active {
					result.batchStarted, result.batchLogin, result.batchSuccess = true, login, success
				}
				state.batchAt = now
			}
			state.active = established
		}
	}
	created := entry == nil
	if created {
		entry = &authRequiredEntry{FirstAt: now}
		registry.accounts[accountID] = entry
	}
	kindChanged := !created && entry.Kind != kind
	entry.Kind, entry.Basis, entry.Evidence = kind, basis, evidence
	entry.Source, entry.Page, entry.Egress = input.source, input.page, input.egress
	if input.identity != "" {
		entry.Identity = input.identity
	}
	entry.At = now
	entry.Count++
	entry.Message = input.message
	switch {
	case kindChanged:
		// 种类变了（如停放的疑似复核停在登录页、改记为需要重新登录）：复核次数按新种类从头计
		entry.Reviews = 0
		entry.ReviewFailures = 0
		entry.ReviewAt = now.Add(registry.firstReviewDelay(kind, basis, input.source))
	case input.review:
		entry.Reviews++
		entry.ReviewFailures = 0
		entry.ReviewAt = now.Add(registry.reviewDelay(kind, entry.Reviews))
	default:
		entry.ReviewAt = now.Add(registry.firstReviewDelay(kind, basis, input.source))
	}
	registry.scheduleSaveLocked()
	result.entry = *entry
	return result
}

// reviewEgressUnprovenLocked 判断后台复核停在登录页时，所在出口是否还没证明已恢复（是则仍按成批停放，见 record）：账户的记录是这个出口的
// 成批停放（since 为记录的时间），或这个出口最近 authBatchMemory 内非复核来源的成批判定成立过（since 为成立的时刻），而 since 之后、
// 最近 authBatchMemory 内这个出口没有浏览器成功登录。出口被风控时成批停放的账户在原出口上复核只会继续停在登录页，不能因此固化成需要
// 重新登录；换了出口（IP 池新会话）复核、或出口有过浏览器成功之后照常记下。重启后出口的成功次数从头计，成批停放的记录先保持停放。
// 调用方持有 mu
func (registry *authRequiredRegistry) reviewEgressUnprovenLocked(
	state *authBatchState, entry *authRequiredEntry, egress string, now time.Time,
) bool {
	var since time.Time
	if entry != nil && entry.Basis == authBasisBatch && entry.Egress == egress {
		since = entry.At
	}
	if !state.batchAt.IsZero() && now.Sub(state.batchAt) < authBatchMemory {
		since = laterOf(since, state.batchAt)
	}
	if since.IsZero() {
		return false
	}
	return !state.lastOK.After(since) || now.Sub(state.lastOK) >= authBatchMemory
}

// batchLocked 返回出口的成批判定状态，没有时新建；出口数达到 authBatchPrune 时先清掉窗口外、最近 authBatchMemory 内也没有成批成立
// 与浏览器成功的。调用方持有 mu
func (registry *authRequiredRegistry) batchLocked(egress string, now time.Time) *authBatchState {
	state := registry.batches[egress]
	if state != nil {
		return state
	}
	if len(registry.batches) >= authBatchPrune {
		minute := now.Unix() / 60
		for key, other := range registry.batches {
			if minute-other.latestMinute() >= int64(len(other.buckets)) &&
				now.Sub(other.batchAt) >= authBatchMemory && now.Sub(other.lastOK) >= authBatchMemory {
				delete(registry.batches, key)
			}
		}
	}
	state = &authBatchState{}
	registry.batches[egress] = state
	return state
}

// downgradeBatchLocked 把同一出口、窗口内、依据为登录页、来源不是后台复核的其他记录改为停放的疑似（batch），30 分钟后复核，
// 返回这些账户（调用方撤下它们的保持）。调用方持有 mu
func (registry *authRequiredRegistry) downgradeBatchLocked(except string, egress string, now time.Time) []string {
	var downgraded []string
	since := now.Add(-authBatchWindow)
	reviewSource := authFromReview.String()
	for accountID, entry := range registry.accounts {
		if accountID == except || entry.Basis != authBasisLoginPage || entry.Egress != egress ||
			entry.Source == reviewSource || !entry.At.After(since) {
			continue
		}
		entry.Kind, entry.Basis = authKindSuspect, authBasisBatch
		entry.ReviewAt = now.Add(authBatchReviewFirst)
		downgraded = append(downgraded, accountID)
	}
	if len(downgraded) > 0 {
		slices.Sort(downgraded)
		registry.scheduleSaveLocked()
	}
	return downgraded
}

// noteBrowserOK 记下出口上一次浏览器成功登录（Worker 启动成功、管理验证浏览器已到 AI Studio、后台复核浏览器已登录），计入成批判定
func (registry *authRequiredRegistry) noteBrowserOK(egress string, now time.Time) {
	if registry == nil {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	state := registry.batchLocked(egress, now)
	state.add(now, 0, 1)
	state.lastOK = laterOf(state.lastOK, now)
	if login, success := state.counts(now); !batchEstablished(login, success) {
		state.active = false
	}
}

// has 返回账户是否有记录（只取读锁：请求成功的路径上每次都要查）
func (registry *authRequiredRegistry) has(accountID string) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	_, exists := registry.accounts[accountID]
	return exists
}

// entryOf 返回账户的记录副本与是否有记录
func (registry *authRequiredRegistry) entryOf(accountID string) (authRequiredEntry, bool) {
	if registry == nil {
		return authRequiredEntry{}, false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	entry := registry.accounts[accountID]
	if entry == nil {
		return authRequiredEntry{}, false
	}
	return *entry, true
}

// forget 删除账户的记录，返回删除前的记录与是否删除了
func (registry *authRequiredRegistry) forget(accountID string) (authRequiredEntry, bool) {
	if registry == nil {
		return authRequiredEntry{}, false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil {
		return authRequiredEntry{}, false
	}
	delete(registry.accounts, accountID)
	registry.scheduleSaveLocked()
	return *entry, true
}

// setIdentity 更新账户记下的登录签名（本服务自己续签或写回换掉了登录签名 Cookie，不是重新上传）；没有记录或相同时不动
func (registry *authRequiredRegistry) setIdentity(accountID string, identity string) {
	if registry == nil || identity == "" {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil || entry.Identity == identity {
		return
	}
	entry.Identity = identity
	registry.scheduleSaveLocked()
}

// demoteToLegacy 把账户的需要重新登录记录降为停放的疑似（依据与证据为旧版本记录，来源、页面与原文不变），复核次数清零，
// 排到 at 复核（启动时认出期间运行过旧版本，见 restoreAuthRequired），返回是否改了
func (registry *authRequiredRegistry) demoteToLegacy(accountID string, at time.Time) bool {
	if registry == nil {
		return false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil || entry.Kind != authKindLogin {
		return false
	}
	entry.Kind, entry.Basis, entry.Evidence = authKindSuspect, authBasisLegacy, authEvidenceLegacyName
	entry.Reviews, entry.ReviewFailures = 0, 0
	entry.ReviewAt = at
	registry.scheduleSaveLocked()
	return true
}

// ensureReviewAt 把账户复核时间为零或早于 now 的记录排到 at（重启恢复的停放记录），返回是否改了
func (registry *authRequiredRegistry) ensureReviewAt(accountID string, now time.Time, at time.Time) bool {
	if registry == nil {
		return false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil || entry.ReviewAt.After(now) {
		return false
	}
	entry.ReviewAt = at
	registry.scheduleSaveLocked()
	return true
}

// entries 返回全部记录的副本
func (registry *authRequiredRegistry) entries() map[string]authRequiredEntry {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	result := make(map[string]authRequiredEntry, len(registry.accounts))
	for accountID, entry := range registry.accounts {
		result[accountID] = *entry
	}
	return result
}

// loginSet 返回种类为需要重新登录的账户（接口定期复核跳过它们）
func (registry *authRequiredRegistry) loginSet() map[string]struct{} {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	result := make(map[string]struct{})
	for accountID, entry := range registry.accounts {
		if entry.Kind == authKindLogin {
			result[accountID] = struct{}{}
		}
	}
	return result
}

// parkedSnapshot 返回停放集合（全部种类为停放的疑似的记录）与各自的原判定
func (registry *authRequiredRegistry) parkedSnapshot() map[string]parkedAccount {
	parked := make(map[string]parkedAccount)
	if registry == nil {
		return parked
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	for accountID, entry := range registry.accounts {
		if entry.Kind == authKindSuspect {
			parked[accountID] = parkedAccount{basis: entry.Basis, source: entry.Source, at: entry.At}
		}
	}
	return parked
}

// suspectIDs 返回种类为停放的疑似的账户
func (registry *authRequiredRegistry) suspectIDs() []string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	accountIDs := make([]string, 0)
	for accountID, entry := range registry.accounts {
		if entry.Kind == authKindSuspect {
			accountIDs = append(accountIDs, accountID)
		}
	}
	return accountIDs
}

// counts 返回需要重新登录与停放的疑似的记录数
func (registry *authRequiredRegistry) counts() (login int, parked int) {
	if registry == nil {
		return 0, 0
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	for _, entry := range registry.accounts {
		if entry.Kind == authKindLogin {
			login++
		} else {
			parked++
		}
	}
	return login, parked
}

// migrateLegacy 迁入旧版本目录缓存记下的需要登录（legacy 为账户 → ar，unix 秒）：ar 晚于登记表已知的最晚时刻（horizon，第一次装上时为零，
// 全部迁入；回退旧版本后再升级时只迁回退期间的新标记）、账户在账户池（identity 返回当前登录签名）、没有记录或记录早于 ar 的，
// 记为停放的疑似（legacy），启动后 10 分钟复核。不看 am：本服务自写认证文件会改掉修改时间。返回迁入的个数
func (registry *authRequiredRegistry) migrateLegacy(
	legacy map[string]int64, identity func(accountID string) (string, bool), now time.Time,
) int {
	if registry == nil || len(legacy) == 0 {
		return 0
	}
	accountIDs := make([]string, 0, len(legacy))
	for accountID := range legacy {
		accountIDs = append(accountIDs, accountID)
	}
	slices.Sort(accountIDs)
	// 当前登录签名在锁外取（会加账户池锁）
	identities := make(map[string]string, len(accountIDs))
	for _, accountID := range accountIDs {
		if current, ok := identity(accountID); ok {
			identities[accountID] = current
		}
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	horizon := registry.horizon.Unix()
	if registry.horizon.IsZero() {
		horizon = 0
	}
	// 不晚于 now 的 ar 都已在这一次对照过：进程内重建时（还没写盘）不再迁入一次
	registry.horizon = laterOf(registry.horizon, now)
	migrated := 0
	for _, accountID := range accountIDs {
		marked := legacy[accountID]
		current, known := identities[accountID]
		if marked <= horizon || !known {
			continue
		}
		at := time.Unix(marked, 0).UTC()
		entry := registry.accounts[accountID]
		if entry != nil && !entry.At.Before(at) {
			continue
		}
		count := 1
		if entry != nil {
			count = entry.Count + 1
		}
		registry.accounts[accountID] = &authRequiredEntry{
			Kind: authKindSuspect, Basis: authBasisLegacy, Evidence: authEvidenceLegacyName, Source: authLegacySource,
			Identity: current, FirstAt: at, At: at, Count: count,
			Message: "旧版本在模型目录缓存里记下的需要登录（没有证据类型）", ReviewAt: now.Add(authRestoreReviewDelay),
		}
		migrated++
	}
	if migrated > 0 {
		registry.scheduleSaveLocked()
	}
	return migrated
}

// authReviewParkedEvery 为后台复核排队时留给就绪的停放记录的名额：每 4 个名额里 1 个（见 dueForReview）
const authReviewParkedEvery = 4

// dueIDs 返回复核时间已到（不晚于 now）的账户，按复核时间、账户 ID 排序
func (registry *authRequiredRegistry) dueIDs(now time.Time) []string {
	if registry == nil {
		return nil
	}
	type due struct {
		accountID string
		at        time.Time
	}
	registry.mu.RLock()
	candidates := make([]due, 0)
	for accountID, entry := range registry.accounts {
		if !entry.ReviewAt.After(now) {
			candidates = append(candidates, due{accountID: accountID, at: entry.ReviewAt})
		}
	}
	registry.mu.RUnlock()
	slices.SortFunc(candidates, func(left, right due) int {
		if order := left.at.Compare(right.at); order != 0 {
			return order
		}
		return strings.Compare(left.accountID, right.accountID)
	})
	accountIDs := make([]string, len(candidates))
	for index, candidate := range candidates {
		accountIDs[index] = candidate.accountID
	}
	return accountIDs
}

// dueForReview 返回复核时间已到（不晚于 now）的账户，最多 limit 个；eligible 为假的账户（停用、组织停用、不在账户池）跳过：不出队，
// 复核时间不变。blocked 返回其中此刻不可调度的账户（需要登录：本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的，以及挂着保持的
// 需要重新登录），它们排在前面：每 authReviewParkedEvery 个名额里先给不可调度的 authReviewParkedEvery-1 个、就绪的停放记录 1 个
// （一类取完后另一类补上），两类各自按复核时间、账户 ID 排序。原先只按复核时间排：重启（尤其装上修复的第一次，旧版本迁入上千条）时
// 停放记录统一排到启动后 10 分钟，本次运行内被标记、完全不可调度的账户（标记后 30 分钟到 1 小时复核）要等它们全部复核完，
// 积压时要几个小时；停放的账户本来就是就绪的，没有别的候选时还能用。blocked 为 nil 时全部按就绪处理（只按复核时间）。
// eligible 与 blocked 在登记表锁外调用（调用方可以在里面查账户池）
func (registry *authRequiredRegistry) dueForReview(
	now time.Time, limit int, eligible func(accountID string) bool, blocked func(accountIDs []string) map[string]bool,
) []string {
	if registry == nil || limit <= 0 {
		return nil
	}
	accountIDs := registry.dueIDs(now)
	if eligible != nil {
		accountIDs = slices.DeleteFunc(accountIDs, func(accountID string) bool { return !eligible(accountID) })
	}
	var urgent map[string]bool
	if blocked != nil && len(accountIDs) > 0 {
		urgent = blocked(accountIDs)
	}
	first := make([]string, 0, len(urgent))
	rest := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		if urgent[accountID] {
			first = append(first, accountID)
		} else {
			rest = append(rest, accountID)
		}
	}
	result := make([]string, 0, min(limit, len(accountIDs)))
	for len(result) < limit && len(first)+len(rest) > 0 {
		if len(first) == 0 || len(rest) > 0 && (len(result)+1)%authReviewParkedEvery == 0 {
			result = append(result, rest[0])
			rest = rest[1:]
			continue
		}
		result = append(result, first[0])
		first = first[1:]
	}
	return result
}

// authReviewOutcome 为后台复核没能恢复、也不是新标记的结论（见 reviewed）
type authReviewOutcome uint8

const (
	// authReviewStillAPI 为浏览器已登录、写回浏览器 Cookie 后接口仍是 401：改为接口证据的停放
	authReviewStillAPI authReviewOutcome = iota
	// authReviewChallenge 为浏览器停在确认身份或挑战页（可能与出口有关）：改为确认身份页的停放
	authReviewChallenge
)

// reviewed 记下一次后台复核没能恢复的结论（接口仍 401、确认身份页）：种类改为停放的疑似（原来是需要重新登录的由调用方撤下保持，
// 本次运行内状态不变），依据与证据按结论，来源记为后台复核，时间、次数与原文按一次新的证据（input 只用页面、出口、登录签名与原文；
// 登录签名非空时同步）。复核次数加一（原来是需要重新登录的按新种类从头计，即为 1）、连续出错清零，按停放的退避排下一次。
// 返回写入后的记录、写入前的种类与是否有记录
func (registry *authRequiredRegistry) reviewed(
	accountID string, outcome authReviewOutcome, input authRecordInput, now time.Time,
) (authRequiredEntry, string, bool) {
	if registry == nil {
		return authRequiredEntry{}, "", false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil {
		return authRequiredEntry{}, "", false
	}
	previous := entry.Kind
	entry.Kind = authKindSuspect
	if outcome == authReviewChallenge {
		entry.Basis, entry.Evidence, entry.Page = authBasisChallenge, authEvidenceBrowserName, input.page
		if input.egress != "" {
			entry.Egress = input.egress
		}
	} else {
		entry.Basis, entry.Evidence, entry.Page = authBasisAPI, authEvidenceAPIName, ""
	}
	entry.Source = authFromReview.String()
	if input.identity != "" {
		entry.Identity = input.identity
	}
	if input.message != "" {
		entry.Message = input.message
	}
	entry.At = now
	entry.Count++
	if previous != authKindSuspect {
		entry.Reviews = 0
	}
	entry.Reviews++
	entry.ReviewFailures = 0
	entry.ReviewAt = now.Add(registry.reviewDelay(authKindSuspect, entry.Reviews))
	registry.horizon = laterOf(registry.horizon, now)
	registry.scheduleSaveLocked()
	return *entry, previous, true
}

// reviewFailed 记下一次后台复核出错（网络、代理、超时、页面没有就绪等，不说明登录状态）：连续出错次数加一，推后
// retry×min(连续出错次数, authReviewRetrySteps)，不计入复核次数。返回连续出错次数、下一次复核的时间与是否有记录
func (registry *authRequiredRegistry) reviewFailed(accountID string, now time.Time, retry time.Duration) (int, time.Time, bool) {
	if registry == nil {
		return 0, time.Time{}, false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil {
		return 0, time.Time{}, false
	}
	entry.ReviewFailures++
	entry.ReviewAt = now.Add(retry * time.Duration(min(entry.ReviewFailures, authReviewRetrySteps)))
	registry.scheduleSaveLocked()
	return entry.ReviewFailures, entry.ReviewAt, true
}

// postponeReview 把账户的复核推后到 at（出口限流、固定端口暂停、账户正在启动或忙、复核名额已满、没有模型目录），不计入复核次数与
// 连续出错次数；返回是否有记录
func (registry *authRequiredRegistry) postponeReview(accountID string, at time.Time) bool {
	if registry == nil {
		return false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry := registry.accounts[accountID]
	if entry == nil {
		return false
	}
	entry.ReviewAt = at
	registry.scheduleSaveLocked()
	return true
}

// authRecordStats 为状态接口的记录计数：login、parked 为需要重新登录与停放的疑似，restoredLogin、restoredParked 为其中重启前已判定的
// （记录时间早于本代生成服务按记录恢复的时刻），reviewDue 为复核时间已到、等后台复核的
type authRecordStats struct {
	login, parked                 int
	restoredLogin, restoredParked int
	reviewDue                     int
}

// stats 返回记录计数（见 authRecordStats）；restoreAt 为本代生成服务按记录恢复的时刻，为零时不算重启前已判定
func (registry *authRequiredRegistry) stats(now time.Time, restoreAt time.Time) authRecordStats {
	var stats authRecordStats
	if registry == nil {
		return stats
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	for _, entry := range registry.accounts {
		restored := authRecordRestored(*entry, restoreAt)
		if entry.Kind == authKindLogin {
			stats.login++
			if restored {
				stats.restoredLogin++
			}
		} else {
			stats.parked++
			if restored {
				stats.restoredParked++
			}
		}
		if !entry.ReviewAt.After(now) {
			stats.reviewDue++
		}
	}
	return stats
}

// authBlocked 返回这些账户里此刻不可调度、原因是需要登录的（本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的，以及挂着保持的
// 需要重新登录；停用、组织停用等其他原因不算）。一次加锁查账户池
func (service *trackedService) authBlocked(accountIDs []string) map[string]bool {
	blocked := make(map[string]bool)
	if service == nil || service.pool == nil || len(accountIDs) == 0 {
		return blocked
	}
	for accountID, reason := range service.pool.UnschedulableSet(accountIDs) {
		if reason == unschedulableAuthRequired {
			blocked[accountID] = true
		}
	}
	return blocked
}

// authReviewBacklog 返回复核时间已到的记录数与其中账户此刻不可调度（需要登录，见 authBlocked）的个数：状态接口与后台复核每轮汇总用
func (service *trackedService) authReviewBacklog(now time.Time) (due int, blocked int) {
	if service == nil {
		return 0, 0
	}
	accountIDs := service.authRequired.dueIDs(now)
	return len(accountIDs), len(service.authBlocked(accountIDs))
}

// authRecordRestored 返回记录是否为重启前已判定：记录时间早于本代生成服务按记录恢复的时刻（restoreAt 为零时为否）
func authRecordRestored(entry authRequiredEntry, restoreAt time.Time) bool {
	return !restoreAt.IsZero() && entry.At.Before(restoreAt)
}

// authClearFilter 为管理页解除需要登录记录的条件（见 ClearAuthRecords）：accountIDs 非空时只在这些账户里选（匹配不区分大小写），
// kind 为空时两种都选，since、until 按记录时间（含两端，零值不限），restoredOnly 只选重启前已判定的（早于 restoreAt）
type authClearFilter struct {
	accountIDs   []string
	kind         string
	since, until time.Time
	restoredOnly bool
	restoreAt    time.Time
}

// selectForClear 返回符合条件的账户（按账户 ID 排序），不删除
func (registry *authRequiredRegistry) selectForClear(filter authClearFilter) []string {
	if registry == nil {
		return nil
	}
	var wanted map[string]struct{}
	if len(filter.accountIDs) > 0 {
		wanted = make(map[string]struct{}, len(filter.accountIDs))
		for _, accountID := range filter.accountIDs {
			wanted[strings.ToLower(strings.TrimSpace(accountID))] = struct{}{}
		}
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	selected := make([]string, 0)
	for accountID, entry := range registry.accounts {
		if wanted != nil {
			if _, ok := wanted[strings.ToLower(accountID)]; !ok {
				continue
			}
		}
		if filter.kind != "" && entry.Kind != filter.kind {
			continue
		}
		if !filter.since.IsZero() && entry.At.Before(filter.since) || !filter.until.IsZero() && entry.At.After(filter.until) {
			continue
		}
		if filter.restoredOnly && !authRecordRestored(*entry, filter.restoreAt) {
			continue
		}
		selected = append(selected, accountID)
	}
	slices.Sort(selected)
	return selected
}

// restoredAmong 返回这些账户里记录为重启前已判定的个数（早于 restoreAt，管理页解除的确认框用）
func (registry *authRequiredRegistry) restoredAmong(accountIDs []string, restoreAt time.Time) int {
	if registry == nil {
		return 0
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	restored := 0
	for _, accountID := range accountIDs {
		if entry := registry.accounts[accountID]; entry != nil && authRecordRestored(*entry, restoreAt) {
			restored++
		}
	}
	return restored
}

// forgetMany 删除这些账户的记录（管理页批量解除），返回删除前的记录
func (registry *authRequiredRegistry) forgetMany(accountIDs []string) map[string]authRequiredEntry {
	removed := make(map[string]authRequiredEntry, len(accountIDs))
	if registry == nil || len(accountIDs) == 0 {
		return removed
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for _, accountID := range accountIDs {
		if entry := registry.accounts[accountID]; entry != nil {
			removed[accountID] = *entry
			delete(registry.accounts, accountID)
		}
	}
	if len(removed) > 0 {
		registry.scheduleSaveLocked()
	}
	return removed
}

func (registry *authRequiredRegistry) scheduleSaveLocked() {
	registry.dirty = true
	if registry.path == "" || registry.saveTimer != nil {
		return
	}
	registry.saveTimer = time.AfterFunc(authRequiredSaveDelay, registry.save)
}

// save 合并几秒内的多次变化后写一次文件：锁内只复制一份快照，编码（紧凑 JSON，4700 条约 1.5 MB）与写盘在锁外（同 orgDisabledRegistry.save）
func (registry *authRequiredRegistry) save() {
	_ = registry.saveErr()
}

// saveErr 为 save 的实现，另外返回写盘的错误（没有待写的变化时为 nil；失败时照样记 WARN、保留待写标记）
func (registry *authRequiredRegistry) saveErr() error {
	registry.saveMu.Lock()
	defer registry.saveMu.Unlock()
	registry.mu.Lock()
	registry.saveTimer = nil
	if !registry.dirty || registry.path == "" {
		registry.mu.Unlock()
		return nil
	}
	// 先清除标记再复制：两步之间的变化会被这份快照带上，并重新标记、稍后再写一次，不会丢失
	registry.dirty = false
	path := registry.path
	snapshot := make(map[string]*authRequiredEntry, len(registry.accounts))
	for accountID, entry := range registry.accounts {
		copied := *entry
		snapshot[accountID] = &copied
	}
	savedAt := time.Now().UTC()
	registry.horizon = laterOf(registry.horizon, savedAt)
	registry.mu.Unlock()
	data, err := json.Marshal(authRequiredFile{Version: authRequiredVersion, SavedAt: savedAt, Accounts: snapshot})
	if err == nil {
		err = writeFileAtomic(path, append(data, '\n'), 0o600)
	}
	if err == nil {
		return nil
	}
	// 没写成（磁盘满、目录权限、路径被占）：变化仍在内存，重新标记，下一次变化或停止服务、关闭时的 flush 再写
	registry.mu.Lock()
	registry.dirty = true
	registry.mu.Unlock()
	if registry.requests != nil {
		registry.requests.log("service", "WARN", fmt.Sprintf("需要重新登录记录保存失败 | 错误=%v", err))
	}
	return err
}

// flush 立即写入还没保存的变化（生成服务停止与关闭时调用）
func (registry *authRequiredRegistry) flush() {
	_ = registry.flushErr()
}

// flushErr 同 flush，另外返回写盘的错误（多服务器迁入时这份登记必须落盘，见 cluster_bundle.go）
func (registry *authRequiredRegistry) flushErr() error {
	if registry == nil {
		return nil
	}
	registry.mu.Lock()
	if registry.saveTimer != nil {
		registry.saveTimer.Stop()
		registry.saveTimer = nil
	}
	registry.mu.Unlock()
	return registry.saveErr()
}

// authRecordURLPattern 匹配原文里的 url=<地址>（到空白或“；”为止），记录与原因里只留 host+path
var authRecordURLPattern = regexp.MustCompile(`url=[^\s；]+`)

// authRecordMessage 返回写进记录的原文：压成一行、邮箱打码（同 orgDisabledCauseSummary）、url=<地址> 只留 host+path（不留查询参数），
// 最多 authRequiredMessageLimit 字；没有错误时为空
func authRecordMessage(cause error) string {
	if cause == nil {
		return ""
	}
	var noted *authNoteExtraError
	if errors.As(cause, &noted) {
		cause = noted.err
	}
	text := strings.Join(strings.Fields(cause.Error()), " ")
	text = authRecordURLPattern.ReplaceAllStringFunc(text, func(match string) string {
		if page := authPagePath(strings.TrimPrefix(match, "url=")); page != "" {
			return "url=" + page
		}
		return "url=-"
	})
	text = orgDisabledEmailPattern.ReplaceAllString(text, "${1}***@***")
	if runes := []rune(text); len(runes) > authRequiredMessageLimit {
		text = string(runes[:authRequiredMessageLimit]) + "…"
	}
	return text
}

// authBasisText 返回依据的写法（日志与原因）
func authBasisText(basis string) string {
	switch basis {
	case authBasisLoginPage:
		return "浏览器登录页"
	case authBasisChallenge:
		return "确认身份页"
	case authBasisBatch:
		return "同一出口成批"
	case authBasisAPI:
		return "接口 401"
	case authBasisLegacy:
		return "旧版本记录"
	default:
		return basis
	}
}

// authRecordText 返回记录的种类与依据（“已清除需要重新登录记录 | 原记录=”），如“需要重新登录/浏览器登录页”“停放的疑似/接口 401”
func authRecordText(entry authRequiredEntry) string {
	kind := "停放的疑似"
	if entry.Kind == authKindLogin {
		kind = "需要重新登录"
	}
	return kind + "/" + authBasisText(entry.Basis)
}

// authAfterRestartText 返回“账号需要登录”日志里的“重启后=”：仍需要登录、停放或停放（同一出口成批）
func authAfterRestartText(entry authRequiredEntry) string {
	switch {
	case entry.Kind == authKindLogin:
		return "仍需要登录"
	case entry.Basis == authBasisBatch:
		return "停放（同一出口成批）"
	default:
		return "停放"
	}
}

// authHoldReason 返回需要重新登录的账户挂保持时显示的原因：restored 为重启后按记录恢复（写明“重启前已判定”），如
// “需要重新登录（重启前已判定 · 来源=启动 · 2026-12-07T14:00:00Z · 页面=accounts.google.com/v3/signin/identifier）：<原文>”
func authHoldReason(entry authRequiredEntry, restored bool) string {
	parts := make([]string, 0, 4)
	if restored {
		parts = append(parts, "重启前已判定")
	}
	parts = append(parts, "来源="+orDash(entry.Source), entry.At.UTC().Format(time.RFC3339))
	if entry.Page != "" {
		parts = append(parts, "页面="+entry.Page)
	}
	reason := "需要重新登录（" + strings.Join(parts, " · ") + "）"
	if entry.Message != "" {
		reason += "：" + entry.Message
	}
	return reason
}

// parkedAccount 为停放的疑似账户的原判定（启动它时写进日志，见 startAuthenticatedWorker）
type parkedAccount struct {
	basis  string
	source string
	at     time.Time
}

// parkedOf 返回账户是否停放的疑似与原判定；manager 为 nil 或没有停放集合时为否
func (manager *accountWorkerManager) parkedOf(accountID string) (parkedAccount, bool) {
	if manager == nil {
		return parkedAccount{}, false
	}
	parked := manager.parked.Load()
	if parked == nil {
		return parkedAccount{}, false
	}
	note, exists := (*parked)[accountID]
	return note, exists
}

// parkedCount 返回停放的疑似账户数
func (manager *accountWorkerManager) parkedCount() int {
	if manager == nil {
		return 0
	}
	if parked := manager.parked.Load(); parked != nil {
		return len(*parked)
	}
	return 0
}

// splitParked 把候选分成不停放的与停放的（各自保持原顺序）；没有停放的候选时 normal 就是 accountIDs 本身（不复制，备用账户可能上万个）
func (manager *accountWorkerManager) splitParked(accountIDs []string) (normal []string, parked []string) {
	if manager == nil {
		return accountIDs, nil
	}
	set := manager.parked.Load()
	if set == nil || len(*set) == 0 || len(accountIDs) == 0 {
		return accountIDs, nil
	}
	first := slices.IndexFunc(accountIDs, func(accountID string) bool {
		_, exists := (*set)[accountID]
		return exists
	})
	if first < 0 {
		return accountIDs, nil
	}
	normal = make([]string, 0, len(accountIDs))
	normal = append(normal, accountIDs[:first]...)
	for _, accountID := range accountIDs[first:] {
		if _, exists := (*set)[accountID]; exists {
			parked = append(parked, accountID)
			continue
		}
		normal = append(normal, accountID)
	}
	return normal, parked
}

// deferParked 把停放的疑似账户移到候选最后（稳定排序，取代原来只用于预热的 deferAuthSuspects）：预热、请求现场冷启动、后台扩容、替补、
// 补充池、补覆盖都按候选顺序取第一个，先用别的账户，只有没有别的候选时才用它们。没有停放的候选时原样返回。转写、Live、Veo 由账户池
// 在候选里选号、不看候选顺序，用 withoutParkedStandby
func (manager *accountWorkerManager) deferParked(accountIDs []string) []string {
	normal, parked := manager.splitParked(accountIDs)
	if len(parked) == 0 {
		return accountIDs
	}
	return append(normal, parked...)
}

// withoutParkedStandby 在还有别的可用候选（热 Worker 的就绪或有空闲并发的账户，或不停放的就绪备用账户）时，从备用账户（就绪与忙碌）里
// 去掉停放的疑似账户，返回是否去掉了。转写、Live、Veo 由账户池在候选里按账户 ID 轮转选号，不看候选顺序：停放的账户排在候选最后也会与
// 正常账户同等被选中、现场冷启动（Veo 原先连候选都不限定），只能去掉；没有别的可用候选时照旧保留（只有没有别的候选时才用它们）
func (manager *accountWorkerManager) withoutParkedStandby(groups *aistudio.AccountCandidateGroups) bool {
	if groups == nil || manager.parkedCount() == 0 {
		return false
	}
	ready, parkedReady := manager.splitParked(groups.StandbyReady)
	busy, parkedBusy := manager.splitParked(groups.StandbyBusy)
	if len(parkedReady)+len(parkedBusy) == 0 || len(groups.WarmReady)+len(groups.WarmAvailable)+len(ready) == 0 {
		return false
	}
	groups.StandbyReady, groups.StandbyBusy = ready, busy
	return true
}

// workerLabel 返回账户 Worker 的显示名（日志用），账户不在 Worker 管理器里或没有名称时为账户 ID
func (manager *accountWorkerManager) workerLabel(accountID string) string {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return accountID
	}
	account.mu.Lock()
	label := account.label
	account.mu.Unlock()
	if strings.TrimSpace(label) == "" {
		return accountID
	}
	return label
}

// recordAuthMark 按一次标记写需要登录记录（noteAuthRequired 调用，唯一写入方），返回写入后的记录：
//  1. 取账户当前的登录签名与出口（浏览器证据且带着这次浏览器会话的出口时用它，否则用账户当前的出口）；
//  2. 写登记表（种类、依据、成批判定，见 authRequiredRegistry.record）；
//  3. 维护保持：需要重新登录挂上保持（本次运行内账户本来就是需要登录，停用账户启用时推导为需要登录），停放的疑似撤下保持（不改状态），
//     成批判定成立时回溯改为停放的其他账户同样撤下；
//  4. 给接口定期复核记下证据类型（浏览器证据不复核），重建停放集合，标记管理页集中推送的状态与账户列表（见 noteAuthRecordsChanged）；
//  5. 成批判定从不成立变为成立时写一行持久日志
func (service *trackedService) recordAuthMark(accountID string, label string, mark authMark, now time.Time) authRequiredEntry {
	input := authRecordInput{
		evidence: mark.evidence, source: mark.source.String(), message: authRecordMessage(mark.cause), review: mark.review,
	}
	key := ""
	if service.pool != nil {
		input.identity, _ = service.pool.LoginIdentity(accountID)
		key, _ = service.pool.EgressKeyOf(accountID)
	}
	if mark.evidence == authEvidenceBrowser {
		input.page = mark.page
		input.pageKind = authPageKindOf(mark.page)
		if mark.egress != "" {
			key = mark.egress
		}
	}
	input.egress = aistudio.EgressID(key)
	service.authRecordMu.Lock()
	result := service.authRequired.record(accountID, input, now)
	if service.authRequired != nil && service.pool != nil {
		hold := ""
		if result.entry.Kind == authKindLogin {
			hold = authHoldReason(result.entry, false)
		}
		_, _ = service.pool.SetAuthHold(accountID, hold)
		for _, other := range result.downgraded {
			_, _ = service.pool.SetAuthHold(other, "")
		}
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	service.noteAuthRecordsChanged()
	service.authRecheck.noteMarked(accountID, mark.evidence == authEvidenceBrowser)
	if result.batchStarted && service.requests != nil {
		// 持久行：同一出口成批的登录页判定很少出现，诊断要能看到
		service.requests.logDurable("service", "WARN", fmt.Sprintf(
			"同一出口短时间内多个账号停在 Google 登录页，按疑似处理（重启后停放，不持久挡住） | 出口=%s | 登录页=%d | 浏览器成功=%d | 窗口=%s | 回溯改为停放=%d",
			aistudio.EgressLabel(key), result.batchLogin, result.batchSuccess, authBatchWindow, len(result.downgraded),
		))
	}
	return result.entry
}

// publishParked 按登记表重建停放集合交给 Worker 管理器（冷启动与选号路径排在最后，见 deferParked）
func (service *trackedService) publishParked() {
	if service == nil || service.workers == nil {
		return
	}
	parked := service.authRequired.parkedSnapshot()
	service.workers.parked.Store(&parked)
}

// parkedTotal 返回停放的疑似账户数（目录同步的“疑似失效=”与状态接口的 auth_suspects 沿用原字段名）：种类为停放的疑似、启用、此刻不是
// 需要登录的账户（本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的账户照旧不可调度，重启后才停放；停用的账户不参与调度，
// 启用后才停放；都不算在内，见 parkedSplit）。要查账户池：调用方不要持有调度器等其他锁
func (service *trackedService) parkedTotal() int {
	split := service.parkedSplit()
	return split.parked
}

// parkedCounts 为种类为停放的疑似的记录按账户此刻的状态分成的三部分（见 parkedSplit）
type parkedCounts struct {
	// parked 为停放：启用、状态不是需要登录（就绪等），冷启动与选号排最后
	parked int
	// authRequired 为本次运行内仍是需要登录、重启后才停放的
	authRequired int
	// disabled 为停用的账户：不参与调度，启用后停放
	disabled int
}

// parkedSplit 返回种类为停放的疑似的记录按账户此刻的状态分成的三部分（见 parkedCounts）。一次加锁查账户池
func (service *trackedService) parkedSplit() parkedCounts {
	var counts parkedCounts
	if service == nil {
		return counts
	}
	accountIDs := service.authRequired.suspectIDs()
	if len(accountIDs) == 0 {
		return counts
	}
	if service.pool != nil {
		for _, reason := range service.pool.UnschedulableSet(accountIDs) {
			switch reason {
			case unschedulableAuthRequired:
				counts.authRequired++
			case unschedulableDisabled:
				counts.disabled++
			}
		}
	}
	counts.parked = len(accountIDs) - counts.authRequired - counts.disabled
	return counts
}

// forgetAuthRecord 按显式事件清除账户的需要登录记录（source 为事件，写进日志），返回是否清除了：
//   - 没有记录时只取读锁返回（请求成功的路径上每次都调用，不争用）；请求成功与 Worker 启动成功以外的事件另查账户是否仍挂着需要登录保持，
//     挂着就放开（进程内重建时另一代清除了共用登记表的记录，见 releaseOrphanHolds）；
//   - release 为真时放开账户（aistudio.AccountPool.ReleaseAuthRequired：撤下保持，需要登录的启用账户按认证状态改回就绪），
//     由需要登录变为就绪的账户放回目录同步队列；为假时只撤下保持；
//   - 写一行“已清除需要重新登录记录”（非持久），请求成功与 Worker 启动成功只在原记录是停放的疑似时写
func (service *trackedService) forgetAuthRecord(accountID string, source string, release bool) bool {
	return service.clearAuthRecord(accountID, source, release, true).removed
}

// releaseOrphanHolds 放开挂着需要登录保持、登记表里却没有需要重新登录记录的账户（accountIDs 为 nil 时查全部挂着保持的账户），返回放开了
// 保持的账户与其中由需要登录变为就绪的。同一进程内两代生成服务共用登记表（见 authRequiredRegistries），保持却在各代自己的账户池里：
// 进程内重建时新一代先装配（按记录挂上保持），旧一代之后才取消生命周期、关闭，这期间旧一代清除记录（目录扫描载入重新上传、新账户自动验证、
// 还在进行的管理验证或一键解除），或把记录改成停放的疑似（同一出口成批、后台复核），只放开旧一代自己的账户池；新一代的保持留下，账户一直是
// 需要登录，后台复核与一键解除都按登记表选、覆盖不到它。放开时撤下保持，需要登录的启用账户按认证状态改回就绪、放回目录同步队列，
// 每个账户写一行；查全部时另按登记表重建停放集合（另一代改过的记录随之生效）。后台复核循环每 authHoldSweepInterval 查一次全部
// （生成服务进入运行即开始），显式的恢复事件遇到没有记录的账户时只查这一个（见 clearAuthRecord）
func (service *trackedService) releaseOrphanHolds(accountIDs []string, source string) (orphans []string, released []string) {
	if service == nil || service.pool == nil || service.authRequired == nil {
		return nil, nil
	}
	sweep := accountIDs == nil
	service.authRecordMu.Lock()
	if sweep {
		accountIDs = service.pool.AuthHeldAccountIDs()
	}
	for _, accountID := range accountIDs {
		if entry, recorded := service.authRequired.entryOf(accountID); recorded && entry.Kind == authKindLogin {
			continue
		}
		if service.pool.AuthHold(accountID) == "" {
			continue
		}
		ok, err := service.pool.ReleaseAuthRequired(accountID)
		if err != nil {
			continue
		}
		orphans = append(orphans, accountID)
		if ok {
			released = append(released, accountID)
		}
	}
	if sweep || len(orphans) > 0 {
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	if len(orphans) == 0 {
		return nil, nil
	}
	service.noteAuthRecordsChanged()
	for _, accountID := range released {
		service.catalogSync.requeue(accountID)
	}
	service.publishModelAccess()
	service.workers.notifySchedulingIfAny()
	if service.requests != nil {
		for _, accountID := range orphans {
			service.requests.log(service.accountLabel(accountID), "INFO", fmt.Sprintf(
				"已放开没有记录的需要重新登录保持（另一代生成服务已清除或改了记录） | 恢复就绪=%s | 来源=%s",
				yesNo(slices.Contains(released, accountID)), source,
			))
		}
	}
	return orphans, released
}

// authClearResult 为清除一个账户的需要登录记录的结果：entry 为删除前的记录，removed 为删除了，released 为账户由需要登录变为就绪
type authClearResult struct {
	entry    authRequiredEntry
	removed  bool
	released bool
}

// clearAuthRecord 与 forgetAuthRecord 相同，返回删除前的记录与是否放开为就绪；logLine 为假时不写“已清除需要重新登录记录”
// （调用方自己写一行，如后台复核的结果）
func (service *trackedService) clearAuthRecord(accountID string, source string, release bool, logLine bool) authClearResult {
	var result authClearResult
	if service == nil {
		return result
	}
	if !service.authRequired.has(accountID) {
		if source != authClearRequestOK && source != authClearWorkerReady {
			// 没有记录却可能仍挂着保持（进程内重建时另一代清除了共用登记表的记录，见 releaseOrphanHolds）：按这次的恢复事件放开。
			// 请求成功与 Worker 启动成功不查：每次请求都调用，挂着保持的账户不可调度、不会有这两种事件
			_, released := service.releaseOrphanHolds([]string{accountID}, source)
			result.released = len(released) > 0
		}
		return result
	}
	service.authRecordMu.Lock()
	result.entry, result.removed = service.authRequired.forget(accountID)
	if !result.removed {
		service.authRecordMu.Unlock()
		return result
	}
	if service.pool != nil {
		if release {
			result.released, _ = service.pool.ReleaseAuthRequired(accountID)
		} else {
			_, _ = service.pool.SetAuthHold(accountID, "")
		}
	}
	if result.entry.Kind == authKindSuspect {
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	service.noteAuthRecordsChanged()
	if result.released {
		service.catalogSync.requeue(accountID)
		service.publishModelAccess()
		service.workers.notifySchedulingIfAny()
	}
	if logLine && service.requests != nil &&
		(result.entry.Kind == authKindSuspect || source != authClearRequestOK && source != authClearWorkerReady) {
		service.requests.log(service.accountLabel(accountID), "INFO", fmt.Sprintf(
			"已清除需要重新登录记录 | 原记录=%s | 来源=%s", authRecordText(result.entry), source,
		))
	}
	return result
}

// forgetAuthRecords 按管理页的一键解除批量清除需要登录记录：登记表一次删除，逐个放开账户（撤下保持，需要登录的启用账户按认证状态
// 改回就绪），停放集合与调度信号各只更新一次，管理页的状态与账户列表立即标记一次（见 noteAuthRecordsChanged：不等合并推送的 3 秒，
// 开着的管理页约 1 秒内看到解除的结果；模型目录仍随合并推送），不逐个写日志（调用方写一行汇总）。返回清除的记录数、其中重启前已判定的
// 个数与由需要登录变为就绪的账户数
func (service *trackedService) forgetAuthRecords(accountIDs []string) (cleared int, restored int, releasedCount int) {
	if service == nil || len(accountIDs) == 0 {
		return 0, 0, 0
	}
	service.authRecordMu.Lock()
	removed := service.authRequired.forgetMany(accountIDs)
	released := make([]string, 0)
	parked := false
	for accountID, entry := range removed {
		parked = parked || entry.Kind == authKindSuspect
		if authRecordRestored(entry, service.authRestoreAt) {
			restored++
		}
		if service.pool == nil {
			continue
		}
		if ok, _ := service.pool.ReleaseAuthRequired(accountID); ok {
			released = append(released, accountID)
		}
	}
	if parked {
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	for _, accountID := range released {
		service.catalogSync.requeue(accountID)
	}
	if len(removed) > 0 {
		service.noteAuthRecordsChanged()
		service.publishModelAccess()
		service.workers.notifySchedulingIfAny()
	}
	return len(removed), restored, len(released)
}

// dropAuthRecord 删除已移出账户池的账户的记录（目录被移走、删除账户），不动账户池
func (service *trackedService) dropAuthRecord(accountID string) {
	if service == nil {
		return
	}
	service.authRecordMu.Lock()
	entry, removed := service.authRequired.forget(accountID)
	if removed && entry.Kind == authKindSuspect {
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	if removed {
		service.noteAuthRecordsChanged()
	}
}

// noteBrowserLoggedIn 记下浏览器在出口 egress（出口键）上成功登录（Worker 启动成功、管理验证浏览器已到 AI Studio），计入同一出口成批判定
func (service *trackedService) noteBrowserLoggedIn(egress string) {
	if service == nil {
		return
	}
	service.authRequired.noteBrowserOK(aistudio.EgressID(egress), time.Now())
}

// noteWorkerBrowserReady 为 Worker 管理器的浏览器启动成功回调（见 accountWorkerManager.browserReady）：浏览器已登录，计入成批判定，
// 清除账户的需要登录记录（停放的疑似冷启动成功即恢复正常排序）
func (service *trackedService) noteWorkerBrowserReady(accountID string, egress string) {
	service.noteBrowserLoggedIn(egress)
	service.forgetAuthRecord(accountID, authClearWorkerReady, true)
}

// noteRenewed 为认证续签器的提交回调（authRuntimeRefresher.renewed）：先更新各登记表记下的登录签名（本服务自己续签，不是重新上传），
// 再按续签成功清除需要登录记录
func (service *trackedService) noteRenewed(accountID string, identity string) {
	service.noteLoginIdentity(accountID, identity)
	service.forgetAuthRecord(accountID, authClearRenewed, true)
}

// authRestoreSummary 为启动时恢复需要登录记录的结果（见 restoreAuthRequired、logAuthRestoreSummary）：migrated 为旧版本目录缓存迁入的记录数，
// demoted 为期间运行过旧版本、降为停放的需要重新登录记录数，relogin 为登录签名变了删除的记录数，removed 为账户已不在账户池删除的记录数，
// total 为恢复之后的记录数
type authRestoreSummary struct {
	migrated, demoted, relogin, removed, total int
}

// restoreAuthRequired 在启动时（账户池、403 与组织停用登记都已对账、模型目录缓存已恢复之后，首次预热之前）按记录恢复：
//  1. 迁入旧版本目录缓存的 ar（legacy，见 migrateLegacy），装上这个修复的那一次重启就生效；
//  2. 账户不在账户池的删除记录；记录的登录签名非空且与当前不同（服务停止期间换了登录）的只删除本记录：不并入 403 与组织停用的对账，
//     它们各自按签名对账，有停服记录时 reconcileAuthFiles 照旧对“状态正常、换了登录”的账户排验证；
//  3. 需要重新登录：挂上保持（启用账户为需要登录，原因写明“重启前已判定”；停用账户启用时推导为需要登录），接口定期复核不复核它。
//     olderVersionRan 为本版本上次运行之后旧版本运行过（模型目录缓存最后一次是旧版本写的，见 catalogCache.writtenByOlderVersion）：
//     这段时间账户可能已恢复（旧版本不读写这份记录），需要重新登录的记录降为停放的疑似（依据为旧版本记录），由后台复核在 10 分钟后确认，
//     不直接挡住调度；
//  4. 停放的疑似：不改状态，放进停放集合；复核时间为零或已过的排到 10 分钟后；
//  5. 标记管理页集中推送的状态与账户列表（见 noteAuthRecordsChanged）
func (service *trackedService) restoreAuthRequired(legacy map[string]int64, olderVersionRan bool) authRestoreSummary {
	var summary authRestoreSummary
	if service == nil || service.pool == nil || service.authRequired == nil {
		return summary
	}
	now := time.Now()
	registry := service.authRequired
	summary.migrated = registry.migrateLegacy(legacy, service.pool.LoginIdentity, now)
	entries := registry.entries()
	accountIDs := make([]string, 0, len(entries))
	for accountID := range entries {
		accountIDs = append(accountIDs, accountID)
	}
	slices.Sort(accountIDs)
	service.authRecordMu.Lock()
	for _, accountID := range accountIDs {
		entry := entries[accountID]
		current, exists := service.pool.LoginIdentity(accountID)
		switch {
		case !exists:
			registry.forget(accountID)
			summary.removed++
		case entry.Identity != "" && current != entry.Identity:
			registry.forget(accountID)
			summary.relogin++
		case entry.Kind == authKindLogin && olderVersionRan:
			registry.demoteToLegacy(accountID, now.Add(authRestoreReviewDelay))
			summary.demoted++
			summary.total++
		case entry.Kind == authKindLogin:
			_, _ = service.pool.SetAuthHold(accountID, authHoldReason(entry, true))
			summary.total++
		default:
			registry.ensureReviewAt(accountID, now, now.Add(authRestoreReviewDelay))
			summary.total++
		}
	}
	service.authRestoreAt = now
	service.publishParked()
	service.authRecordMu.Unlock()
	for _, accountID := range accountIDs {
		if entry, ok := registry.entryOf(accountID); ok && entry.Kind == authKindLogin {
			service.authRecheck.noteMarked(accountID, true)
		}
	}
	service.noteAuthRecordsChanged()
	return summary
}

// logAuthRestoreSummary 写启动时恢复需要登录记录的汇总（持久行，在对照服务停止期间重新上传的认证文件之后）：仍需要重新登录的（其中停用的）、
// 停放的疑似按依据分计、旧版本迁入、期间运行过旧版本降为停放的、换了登录与已删除账户清除的、停服期间重新上传清除的，以及 403 无权限与
// 组织停用登记保留的账户数。都为零时不写
func (service *trackedService) logAuthRestoreSummary(summary authRestoreSummary) {
	if service == nil || service.requests == nil || service.pool == nil {
		return
	}
	enabled := make(map[string]bool)
	for _, item := range service.pool.LoginSummaries() {
		enabled[item.ID] = item.Enabled
	}
	login, loginDisabled := 0, 0
	parked := make(map[string]int, 5)
	total := 0
	for accountID, entry := range service.authRequired.entries() {
		total++
		if entry.Kind == authKindLogin {
			login++
			if !enabled[accountID] {
				loginDisabled++
			}
			continue
		}
		parked[entry.Basis]++
	}
	parkedTotal := total - login
	reuploaded := max(summary.total-total, 0)
	denied := len(service.permissionDenied.identities())
	orgDisabled := service.orgDisabled.count()
	if total+summary.migrated+summary.demoted+summary.relogin+summary.removed+reuploaded+denied+orgDisabled == 0 {
		return
	}
	service.requests.logDurable("service", "INFO", fmt.Sprintf(
		"启动时恢复需要登录记录 | 需要重新登录=%d（重启前浏览器停在登录页，不调度；其中停用 %d） | "+
			"停放的疑似=%d（接口 %d、确认身份页 %d、同一出口成批 %d、旧版本记录 %d；只在没有其他账户可用时才启动） | "+
			"旧版本记录迁入=%d | 期间运行过旧版本降为停放=%d | 换了登录已清除=%d | 停服期间重新上传已清除=%d | 已删除账户=%d | "+
			"403 无权限保留=%d | 组织停用保留=%d",
		login, loginDisabled, parkedTotal, parked[authBasisAPI], parked[authBasisChallenge], parked[authBasisBatch], parked[authBasisLegacy],
		summary.migrated, summary.demoted, summary.relogin, reuploaded, summary.removed, denied, orgDisabled,
	))
}

// ---- 集群迁移：按账户导出与导入（见 cluster_bundle.go） ----

// exportAccount 返回账户的需要登录记录编码后的条目（原样：复核时间与次数都带上；Egress 是出口编号、Identity 是登录签名指纹，都不是原文）；
// 没有记录时为 nil。迁出回调里调用。只读
func (registry *authRequiredRegistry) exportAccount(accountID string) (json.RawMessage, error) {
	entry, exists := registry.entryOf(accountID)
	if !exists {
		return nil, nil
	}
	return json.Marshal(entry)
}

// importAccount 迁入账户的需要登录记录并立即写盘（stageAccount 之后 flushErr；写不进去时返回 registryWriteError）。返回写入的记录副本
// （没有时为 nil）
func (registry *authRequiredRegistry) importAccount(accountID string, raw json.RawMessage, now time.Time) (*authRequiredEntry, error) {
	copied, err := registry.stageAccount(accountID, raw, now)
	if err != nil {
		return nil, err
	}
	if err := registry.flushErr(); err != nil {
		return nil, &registryWriteError{err: err}
	}
	return copied, nil
}

// stageAccount 为 importAccount 的内存部分（rename 之前调用，包为准、整体替换）：raw 为空或种类不认识（与载入相同，丢掉）时删除本地同 ID
// 的记录，否则替换。不论有没有记录都把 horizon 推到 now 并标记待写（写盘后文件的 saved_at 不早于 now）：本地模型目录缓存里旧驻留留下的
// ar（迁出的包里已清零，见 catalogCache.exportAccount）不晚于它，下次启动不会被当成旧版本的标记迁入停放（K5；节点从没写过这份文件时
// horizon 为零，否则会全部迁入）。合并几秒后写盘，多服务器整批迁入时由调用方在提交之前整批写一次（见 persistImportedRegistries：整批
// 只写一次，horizon 一次推到 now）。返回写入的记录副本（没有时为 nil）
func (registry *authRequiredRegistry) stageAccount(accountID string, raw json.RawMessage, now time.Time) (*authRequiredEntry, error) {
	if registry == nil {
		return nil, nil
	}
	var entry *authRequiredEntry
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, fmt.Errorf("需要登录记录无法解析: %w", err)
		}
	}
	if entry != nil && entry.Kind != authKindLogin && entry.Kind != authKindSuspect {
		entry = nil
	}
	registry.mu.Lock()
	registry.horizon = laterOf(registry.horizon, now)
	if entry == nil {
		delete(registry.accounts, accountID)
	} else {
		stored := *entry
		registry.accounts[accountID] = &stored
	}
	registry.scheduleSaveLocked()
	registry.mu.Unlock()
	if entry == nil {
		return nil, nil
	}
	copied := *entry
	return &copied, nil
}

// restoreAuthRequiredOf 迁入的账户进账户池之后按需要登录记录恢复，规则同启动时的 restoreAuthRequired（迁入等于一次原地重启）：需要重新登录
// 挂上保持、接口定期复核跳过它，复核时间保持原值（已到期的由后台复核尽快处理）；停放的疑似复核时间为零或已过的排到 10 分钟后，重建停放
// 集合。最后只标记管理页集中推送（不在这里构建）。保持的原因是否写“重启前已判定”与管理页的标记、一键解除“重启前已判定”的范围用同一个
// 判断（authRecordRestored：记录时间早于本节点这一代生成服务的启动时刻）：源端在本节点启动之后才判定的记录按本次运行内判定显示，不写
// “重启前已判定”。没有记录时什么也不做，返回是否恢复了
func (service *trackedService) restoreAuthRequiredOf(accountID string, now time.Time) bool {
	if service == nil || service.pool == nil || service.authRequired == nil {
		return false
	}
	entry, exists := service.authRequired.entryOf(accountID)
	if !exists {
		return false
	}
	service.authRecordMu.Lock()
	if entry.Kind == authKindLogin {
		_, _ = service.pool.SetAuthHold(accountID, authHoldReason(entry, authRecordRestored(entry, service.authRestoreAt)))
	} else {
		service.authRequired.ensureReviewAt(accountID, now, now.Add(authRestoreReviewDelay))
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	if entry.Kind == authKindLogin {
		service.authRecheck.noteMarked(accountID, true)
	}
	service.noteAuthRecordsChanged()
	return true
}

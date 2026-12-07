package app

import (
	"errors"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 需要登录标记的证据（见 auth_required.go）：每个标记调用点显式给出来源与证据类型（authMark），记录只有一个写入方（noteAuthRequired）。
//   - 浏览器证据：Camoufox 页面停在 accounts.google.com。来源有三处：Worker 启动（aistudio.ErrLoginPageRedirect，错误为“隔离登录态失效 url=…”）、
//     管理验证（浏览器判定未登录，页面为 LoginVerification.PageURL）、后台复核。页面再分登录页与确认身份或挑战页（见 authPageKindOf）：
//     挑战页可能与出口 IP 有关，只按疑似处理；
//   - 接口证据：上游 401 经磁盘 Cookie 复核仍是 401（疑似确认、目录同步、生成、流内、续签重放、其他请求），管理验证“浏览器已登录、接口 401”，
//     以及纯 Go 运行时的登录页跳转与签名 Cookie 缺失（aistudio.ErrAuthenticationRequired）。磁盘 Cookie 过期的账户浏览器冷启动后常能自愈
//     （浏览器轮换 Cookie 并写回），接口证据重启后只停放、不挡调度

// authEvidence 为一次需要登录标记的证据类型
type authEvidence uint8

const (
	// authEvidenceAPI 为接口证据（见文件开头）
	authEvidenceAPI authEvidence = iota
	// authEvidenceBrowser 为浏览器证据：页面停在 accounts.google.com
	authEvidenceBrowser
)

// authPageKind 为浏览器证据的页面分类（见 authPageKindOf）
type authPageKind uint8

const (
	// authPageChallenge 为确认身份、安全验证、风控等挑战页，认不出的页面也按它处理（只按疑似）
	authPageChallenge authPageKind = iota
	// authPageLogin 为普通 Google 登录页（输入账号、选择账号、重新登录）
	authPageLogin
)

// authMark 为一次需要登录标记的来源与证据，标记调用点显式给出（见 apiMark、browserMark、authMarkFromCause）
type authMark struct {
	source   authRequiredSource
	evidence authEvidence
	// page 为浏览器证据的页面（host+path，不含查询参数与片段），接口证据为空
	page string
	// egress 为浏览器会话实际出口的出口键（aistudio.EgressKey 规范化，空为直连或不知道）：成批判定按它分组，为空时按账户当前的出口
	egress string
	cause  error
	// review 为来自后台复核：不计入同一出口成批判定的登录页次数（复核低速确认一批失效账号时不把自己判成成批）
	review bool
	// reconfirm 为账户在这次标记之前已是需要登录（后台复核再次确认仍停在登录页）：不计入状态接口的最近 10 分钟新增需要登录
	// （auth_required_10m），“账号需要登录”日志照写
	reconfirm bool
}

// apiMark 返回接口证据的标记
func apiMark(source authRequiredSource, cause error) authMark {
	return authMark{source: source, evidence: authEvidenceAPI, cause: cause}
}

// browserMark 返回浏览器证据的标记：page 为页面停的地址（可带 https:// 与查询参数，记录时只留 host+path），egress 为浏览器会话实际出口的出口键
func browserMark(source authRequiredSource, page string, egress string, cause error) authMark {
	return authMark{source: source, evidence: authEvidenceBrowser, page: authPagePath(page), egress: strings.TrimSpace(egress), cause: cause}
}

// authMarkFromCause 按错误推断标记的证据：错误链里有 aistudio.ErrLoginPageRedirect（Camoufox 页面停在 Google 登录或确认身份页）为浏览器证据，
// 页面取错误文本 "url=" 之后的地址（见 authPageOf），出口取 Worker 启动错误记下的这次启动的出口（见 accountWorkerInitError.egress）；
// 其余（上游 401、纯 Go 运行时的登录页跳转与签名 Cookie 缺失）为接口证据
func authMarkFromCause(source authRequiredSource, cause error) authMark {
	if cause == nil || !errors.Is(cause, aistudio.ErrLoginPageRedirect) {
		return apiMark(source, cause)
	}
	egress := ""
	var startup *accountWorkerInitError
	if errors.As(cause, &startup) {
		egress = startup.egress
	}
	return browserMark(source, authPageOf(cause), egress, cause)
}

// authPageOf 返回错误文本里 "url=" 之后的页面地址（到空白或“；”为止），只留 host+path；没有时为空
func authPageOf(cause error) string {
	if cause == nil {
		return ""
	}
	text := cause.Error()
	index := strings.Index(text, "url=")
	if index < 0 {
		return ""
	}
	address := text[index+len("url="):]
	if end := strings.IndexFunc(address, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '；' }); end >= 0 {
		address = address[:end]
	}
	return authPagePath(address)
}

// authPagePath 把页面地址规范成 host+path（host 小写，不含 scheme、查询参数与片段；路径为 / 时只留 host）；解析不了时为空
func authPagePath(page string) string {
	page = strings.TrimSpace(page)
	if page == "" {
		return ""
	}
	if !strings.Contains(page, "://") {
		page = "https://" + page
	}
	return aistudio.VerificationPagePath(page)
}

// authChallengeMarkers 与 authLoginMarkers 为页面路径（小写）里挑战页与登录页的标志，先判挑战页：
// /v3/signin/confirmidentifier 先命中 confirm，是确认身份页
var (
	authChallengeMarkers = []string{"challenge", "speedbump", "rejected", "confirm", "sorry", "recovery", "deniedsignin", "checkcookie"}
	authLoginMarkers     = []string{"identifier", "servicelogin", "accountchooser", "interactivelogin", "addsession"}
)

// authPageKindOf 返回浏览器证据的页面分类（page 为 host+path，可带 https:// 前缀与查询参数）：
//  1. host 不是 accounts.google.com 时按挑战页（认不出就当疑似）；
//  2. 路径（小写、去掉末尾 /）含 challenge、speedbump、rejected、confirm、sorry、recovery、deniedsignin、checkcookie 任一时为挑战页；
//  3. 含 identifier、servicelogin、accountchooser、interactivelogin、addsession 任一时为登录页；
//  4. 其余为挑战页
func authPageKindOf(page string) authPageKind {
	normalized := authPagePath(page)
	host, path, _ := strings.Cut(normalized, "/")
	if host != "accounts.google.com" {
		return authPageChallenge
	}
	path = strings.TrimSuffix(strings.ToLower(path), "/")
	for _, marker := range authChallengeMarkers {
		if strings.Contains(path, marker) {
			return authPageChallenge
		}
	}
	for _, marker := range authLoginMarkers {
		if strings.Contains(path, marker) {
			return authPageLogin
		}
	}
	return authPageChallenge
}

// authEvidenceText 返回“账号需要登录”日志里的“证据=”：浏览器登录页、浏览器确认身份页（挑战页与认不出的页面）或接口
func authEvidenceText(mark authMark) string {
	if mark.evidence != authEvidenceBrowser {
		return "接口"
	}
	if authPageKindOf(mark.page) == authPageLogin {
		return "浏览器登录页"
	}
	return "浏览器确认身份页"
}

package aistudio

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	// LoginMethodIsolatedBrowser 表示独立浏览器登录
	LoginMethodIsolatedBrowser = "isolated_browser"
)

// StateCookie 表示 Playwright storage state 中的 Cookie
type StateCookie struct {
	Name         string  `json:"name"`
	Value        string  `json:"value"`
	Domain       string  `json:"domain"`
	Path         string  `json:"path"`
	Expires      float64 `json:"expires"`
	HTTPOnly     bool    `json:"httpOnly"`
	Secure       bool    `json:"secure"`
	SameSite     string  `json:"sameSite"`
	PartitionKey string  `json:"partitionKey,omitempty"`
}

// StorageItem 表示浏览器本地存储项
type StorageItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// StorageOrigin 表示 Playwright storage state 中的站点数据
type StorageOrigin struct {
	Origin       string        `json:"origin"`
	LocalStorage []StorageItem `json:"localStorage"`
}

// StorageState 表示可原样写回的 Playwright storage state
type StorageState struct {
	Cookies []StateCookie   `json:"cookies"`
	Origins []StorageOrigin `json:"origins"`
	extra   map[string]json.RawMessage
}

// AuthSource 记录认证状态的来源
type AuthSource struct {
	Browser string `json:"browser"`
	Profile string `json:"profile,omitempty"`
	Email   string `json:"email,omitempty"`
}

// ChromeOAuthMaterial 保存 Chrome DBSC 续签材料
type ChromeOAuthMaterial struct {
	GaiaID            string `json:"gaia_id"`
	RefreshToken      string `json:"refresh_token"`
	WrappedBindingKey []byte `json:"wrapped_binding_key"`
}

// AuthExtension 保存 aistudio2api 认证扩展
type AuthExtension struct {
	Source AuthSource           `json:"source"`
	OAuth  *ChromeOAuthMaterial `json:"oauth,omitempty"`
}

const authExtensionKey = "aistudio2api"

// SetAuthExtension 写入 aistudio2api 认证扩展
func (s *StorageState) SetAuthExtension(extension AuthExtension) error {
	if s == nil {
		return fmt.Errorf("storage state 为空")
	}
	raw, err := json.Marshal(extension)
	if err != nil {
		return fmt.Errorf("编码认证扩展: %w", err)
	}
	if s.extra == nil {
		s.extra = make(map[string]json.RawMessage)
	}
	s.extra[authExtensionKey] = raw
	return nil
}

// DeviceBoundCookie 为设备绑定会话（DBSC）的 Cookie 名：在开了设备绑定的浏览器里登录的 Google 会话带它，会话要定期用浏览器设备里的
// 密钥证明自己才能续期，复制出来的认证文件约 2 小时后失效（见 app/device_bound.go）
const DeviceBoundCookie = "__Secure-1PSIDRTS"

// DeviceBoundSession 判断认证状态是否带设备绑定会话的 Cookie（只看名字，不读值）
func (s StorageState) DeviceBoundSession() bool {
	for _, cookie := range s.Cookies {
		if cookie.Name == DeviceBoundCookie {
			return true
		}
	}
	return false
}

// HasChromeRenewal 判断认证扩展里是否保存了 Chrome OAuth 续签材料（只看有没有，不读值）；认证扩展解析不了时按没有
func (s StorageState) HasChromeRenewal() bool {
	extension, _, err := s.AuthExtension()
	return err == nil && extension.OAuth != nil
}

// AuthExtension 返回 aistudio2api 认证扩展
func (s StorageState) AuthExtension() (AuthExtension, bool, error) {
	raw, exists := s.extra[authExtensionKey]
	if !exists {
		return AuthExtension{}, false, nil
	}
	var extension AuthExtension
	if err := json.Unmarshal(raw, &extension); err != nil {
		return AuthExtension{}, true, fmt.Errorf("解析认证扩展: %w", err)
	}
	return extension, true, nil
}

// LoginMethod 描述可发布的账户登录入口
type LoginMethod struct {
	ID          string `json:"id"`
	Interactive bool   `json:"interactive"`
}

// IsolatedLoginRequest 描述独立浏览器登录所需的稳定环境。OnboardingCompleted 不为空时，登录或验证中自动完成 AI Studio 首次使用页
// （勾选必选项、点继续，不涉及同意的步骤点跳过）之后调用它（见 camoufoxnative.LoginOptions.OnboardingCompleted），供调用方写日志
type IsolatedLoginRequest struct {
	AccountID           string
	Directory           string
	Proxy               string
	Locale              string
	Timezone            string
	OnboardingCompleted func(camoufoxnative.OnboardingResult)
}

// IsolatedLoginResult 返回独立浏览器导出的认证状态
type IsolatedLoginResult struct {
	StorageState StorageState
	Email        string
	VerifiedAt   time.Time
	DriveError   string
}

// LoginVerification 表示隔离运行时对登录态的验证结果
type LoginVerification struct {
	Authenticated bool      `json:"authenticated"`
	VerifiedAt    time.Time `json:"verified_at"`
	Reason        string    `json:"reason,omitempty"`
	// PageURL 为验证结束时隔离浏览器所在页面的 host+path（不含查询参数与片段，查询参数里有账号与回跳地址）：
	// 判定登录已失效时用来区分普通登录页（会话失效）与安全验证、风控页（challenge、speedbump、rejected 等）
	PageURL string `json:"page_url,omitempty"`
	// OrgDisabled 为页面被跳到组织停用页（access.workspace.google.com）：账号所属组织停用了 AI Studio，Authenticated 为假、
	// Reason 为 OrgDisabledReason，不是登录失效（见 org_disabled.go）。页面被跳到服务受限、年龄要求、Workspace 说明页时同样为真，
	// Restriction 为原因种类、Reason 为它的固定文案
	OrgDisabled bool        `json:"org_disabled,omitempty"`
	Restriction Restriction `json:"restriction,omitempty"`
}

// IsolatedLoginDriver 定义独立浏览器登录与验证合同
type IsolatedLoginDriver interface {
	Login(context.Context, IsolatedLoginRequest) (IsolatedLoginResult, error)
	Verify(context.Context, IsolatedLoginRequest, StorageState) (LoginVerification, error)
}

// SupportedLoginMethods 返回当前可发布的登录入口
func SupportedLoginMethods() []LoginMethod {
	return []LoginMethod{{ID: LoginMethodIsolatedBrowser, Interactive: true}}
}

// LoadStorageState 读取并校验 Playwright storage state
func LoadStorageState(filePath string) (StorageState, error) {
	state, _, err := LoadStorageStateDigest(filePath)
	return state, err
}

// StorageDigest 为认证文件原始内容（字节）的 SHA-256 指纹，用来判断磁盘上的文件是不是本服务最近一次读入或写入的那一份
// （见 AccountPool.StorageFileOwned）
type StorageDigest [sha256.Size]byte

// LoadStorageStateDigest 与 LoadStorageState 相同，另返回文件原始内容的指纹
func LoadStorageStateDigest(filePath string) (StorageState, StorageDigest, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return StorageState{}, StorageDigest{}, fmt.Errorf("读取 storage state: %w", err)
	}
	var state StorageState
	if err := json.Unmarshal(data, &state); err != nil {
		return StorageState{}, StorageDigest{}, fmt.Errorf("解析 storage state: %w", err)
	}
	if err := state.Validate(); err != nil {
		return StorageState{}, StorageDigest{}, err
	}
	return state, sha256.Sum256(data), nil
}

// WriteStorageState 原子写回 Playwright storage state，所在目录不存在时创建（新建账户写临时目录等）
func WriteStorageState(filePath string, state StorageState) error {
	_, err := writeStorageStateDigest(filePath, state, atomicWriteFile)
	return err
}

// writeStorageStateDigest 按 write 原子写入认证状态，另返回写入内容的指纹。写已有账户目录里的认证文件时 write 为
// atomicWriteExistingDirFile（见 writeStorageLocked）：账户目录已被删除时报错，不把目录建回来
func writeStorageStateDigest(filePath string, state StorageState, write func(string, []byte, os.FileMode) error) (StorageDigest, error) {
	data, err := encodeStorageState(state)
	if err != nil {
		return StorageDigest{}, err
	}
	if err := write(filePath, data, 0o600); err != nil {
		return StorageDigest{}, err
	}
	return sha256.Sum256(data), nil
}

// encodeStorageState 返回认证状态写进文件的内容（校验后缩进编码、末尾换行），与 WriteStorageState 写出的逐字节相同
func encodeStorageState(state StorageState) ([]byte, error) {
	if err := state.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("编码 storage state: %w", err)
	}
	return append(data, '\n'), nil
}

// Validate 校验 storage state 的浏览器字段
func (s StorageState) Validate() error {
	for index, cookie := range s.Cookies {
		if strings.TrimSpace(cookie.Name) == "" || strings.TrimSpace(cookie.Domain) == "" {
			return fmt.Errorf("storage state Cookie %d 缺少名称或域", index)
		}
		if cookie.Path == "" || cookie.Path[0] != '/' {
			return fmt.Errorf("storage state Cookie %s 的路径无效", cookie.Name)
		}
		switch cookie.SameSite {
		case "", "Lax", "Strict", "None":
		default:
			return fmt.Errorf("storage state Cookie %s 的 SameSite 无效", cookie.Name)
		}
	}
	for index, origin := range s.Origins {
		parsed, err := url.Parse(origin.Origin)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("storage state origin %d 无效", index)
		}
	}
	return nil
}

// CookieHeader 为目标 URL 构造当前有效的 Cookie 请求头
func (s StorageState) CookieHeader(targetURL string, now time.Time) (string, error) {
	target, err := url.Parse(targetURL)
	if err != nil || target.Scheme == "" || target.Hostname() == "" {
		return "", fmt.Errorf("目标 URL 无效")
	}
	type candidate struct {
		cookie StateCookie
		index  int
	}
	candidates := make([]candidate, 0, len(s.Cookies))
	for index, cookie := range s.Cookies {
		if cookie.Value == "" || cookie.Expires >= 0 && cookie.Expires <= float64(now.UnixNano())/1e9 {
			continue
		}
		if cookie.Secure && !strings.EqualFold(target.Scheme, "https") {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, target.Hostname()) || !cookiePathMatches(cookie.Path, target.EscapedPath()) {
			continue
		}
		candidates = append(candidates, candidate{cookie: cookie, index: index})
	}
	sort.SliceStable(candidates, func(left, right int) bool {
		if len(candidates[left].cookie.Path) == len(candidates[right].cookie.Path) {
			return candidates[left].index < candidates[right].index
		}
		return len(candidates[left].cookie.Path) > len(candidates[right].cookie.Path)
	})
	parts := make([]string, 0, len(candidates))
	for _, item := range candidates {
		parts = append(parts, item.cookie.Name+"="+item.cookie.Value)
	}
	return strings.Join(parts, "; "), nil
}

// CookieValue 返回目标 URL 下最具体的同名 Cookie
func (s StorageState) CookieValue(name string, targetURL string, now time.Time) (string, bool) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return "", false
	}
	selectedPath := -1
	selected := ""
	for _, cookie := range s.Cookies {
		if cookie.Name != name || cookie.Value == "" {
			continue
		}
		if cookie.Expires >= 0 && cookie.Expires <= float64(now.UnixNano())/1e9 {
			continue
		}
		if cookie.Secure && !strings.EqualFold(target.Scheme, "https") {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, target.Hostname()) || !cookiePathMatches(cookie.Path, target.EscapedPath()) {
			continue
		}
		if len(cookie.Path) > selectedPath {
			selected = cookie.Value
			selectedPath = len(cookie.Path)
		}
	}
	return selected, selectedPath >= 0
}

// MergeSetCookieHeaders 将响应轮换的 Cookie 合并到 storage state。替换已有 Cookie 时写回原下标：RFC 6265 5.3
// 要求替换时保留旧 Cookie 的创建时间，浏览器的 Cookie 请求头顺序因此不变（CookieHeader 同路径长度按下标排序）；
// 新 Cookie 追加到末尾，过期或 Max-Age<=0 时删除。
//
// 照原项目 v0.3.18（RFC 6265）：
//   - 先解析整批，任何一个头解析不出恰好一个 Cookie 就返回错误、状态不变（不半写）；之后按顺序合并，同一批里后写的生效；
//   - 带 Domain 属性的 Cookie 去掉首尾空白、转小写并补前导点（google.com 存为 .google.com），没有 Domain 的按来源主机名存（host-only）；
//   - Max-Age>0 时按它算过期时间、忽略已过的 Expires，只有没有 Max-Age 时已过的 Expires 才删除。
//
// 找要替换的条目（matchSetCookie）时先找域完全相同（不分大小写）的，没有时带 Domain 的 Cookie 再找去掉前导点后相同的第一条
// （旧合并追加的 google.com 条目）；原项目直接取第一条去点相同的，这里先找规范的 .google.com 条目，让浏览器那一条拿到更新。
// 删除时把找得到的条目都删掉：规范条目与旧合并留下的 google.com 重复条目一起删，只删一条时剩下的那条照样发给子域，
// 签名与 Cookie 头取到服务器刚删掉的值（浏览器里这个 Cookie 已经没有了）
func (s *StorageState) MergeSetCookieHeaders(headers []string, sourceURL string, now time.Time) error {
	source, err := url.Parse(sourceURL)
	if err != nil || source.Scheme == "" || source.Hostname() == "" {
		return fmt.Errorf("来源 URL 无效")
	}
	parsed := make([]*http.Cookie, 0, len(headers))
	for _, header := range headers {
		response := http.Response{Header: http.Header{"Set-Cookie": []string{header}}}
		cookies := response.Cookies()
		if len(cookies) != 1 {
			return fmt.Errorf("Set-Cookie 格式无效")
		}
		parsed = append(parsed, cookies[0])
	}
	host := strings.ToLower(source.Hostname())
	for _, incoming := range parsed {
		domain := strings.ToLower(strings.TrimSpace(incoming.Domain))
		domainCookie := domain != ""
		if !domainCookie {
			domain = host
		} else if !strings.HasPrefix(domain, ".") {
			domain = "." + domain
		}
		cookiePath := incoming.Path
		if cookiePath == "" {
			cookiePath = defaultCookiePath(source.EscapedPath())
		}
		index := matchSetCookie(s.Cookies, incoming.Name, domain, cookiePath, domainCookie, host)
		expired := incoming.MaxAge < 0 || incoming.MaxAge == 0 && !incoming.Expires.IsZero() && !incoming.Expires.After(now)
		if expired {
			for ; index >= 0; index = matchSetCookie(s.Cookies, incoming.Name, domain, cookiePath, domainCookie, host) {
				s.Cookies = append(s.Cookies[:index], s.Cookies[index+1:]...)
			}
			continue
		}
		expires := float64(-1)
		if incoming.MaxAge > 0 {
			expires = float64(now.Add(time.Duration(incoming.MaxAge)*time.Second).UnixNano()) / 1e9
		} else if !incoming.Expires.IsZero() {
			expires = float64(incoming.Expires.UnixNano()) / 1e9
		}
		cookie := StateCookie{
			Name:     incoming.Name,
			Value:    incoming.Value,
			Domain:   domain,
			Path:     cookiePath,
			Expires:  expires,
			HTTPOnly: incoming.HttpOnly,
			Secure:   incoming.Secure,
			SameSite: sameSiteText(incoming.SameSite),
		}
		if index >= 0 {
			s.Cookies[index] = cookie
		} else {
			s.Cookies = append(s.Cookies, cookie)
		}
	}
	return nil
}

// matchSetCookie 返回 Set-Cookie 要替换的条目下标，没有时为 -1。候选为同名、同路径、不带分区键的条目：
// 先找域与 domain（已规范化）完全相同（不分大小写）的；没有且 domainCookie（带 Domain 属性）时，再找去掉前导点后相同的第一条
// （原项目 sameCookieDomain）。分叉的 cookieDomainMatches 把不带点的 google.com 条目同样发给子域，它与 .google.com 同名同路径时是重复条目。
// 第二遍跳过域等于来源主机名 host 的条目：那是来源主机自己的 host-only Cookie（如 aistudio.google.com 响应不带 Domain 的），
// 与 Domain=.aistudio.google.com 的是两个 Cookie，浏览器两个都留、都发（原项目会把它改写成域 Cookie）
func matchSetCookie(cookies []StateCookie, name, domain, cookiePath string, domainCookie bool, host string) int {
	candidate := func(cookie StateCookie) bool {
		return cookie.Name == name && cookie.Path == cookiePath && cookie.PartitionKey == ""
	}
	for index, cookie := range cookies {
		if candidate(cookie) && strings.EqualFold(cookie.Domain, domain) {
			return index
		}
	}
	if !domainCookie {
		return -1
	}
	bare := strings.TrimPrefix(domain, ".")
	for index, cookie := range cookies {
		if candidate(cookie) && !strings.EqualFold(cookie.Domain, host) && strings.EqualFold(strings.TrimPrefix(cookie.Domain, "."), bare) {
			return index
		}
	}
	return -1
}

// MarshalJSON 保留 storage state 的扩展根字段
func (s StorageState) MarshalJSON() ([]byte, error) {
	value := make(map[string]json.RawMessage, len(s.extra)+2)
	for key, raw := range s.extra {
		value[key] = append(json.RawMessage(nil), raw...)
	}
	cookieValues := s.Cookies
	if cookieValues == nil {
		cookieValues = []StateCookie{}
	}
	cookies, err := json.Marshal(cookieValues)
	if err != nil {
		return nil, err
	}
	originValues := s.Origins
	if originValues == nil {
		originValues = []StorageOrigin{}
	}
	origins, err := json.Marshal(originValues)
	if err != nil {
		return nil, err
	}
	value["cookies"] = cookies
	value["origins"] = origins
	return json.Marshal(value)
}

// UnmarshalJSON 解析 storage state 并保存扩展根字段
func (s *StorageState) UnmarshalJSON(data []byte) error {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	var cookies []StateCookie
	if raw, ok := value["cookies"]; ok {
		if err := json.Unmarshal(raw, &cookies); err != nil {
			return err
		}
	}
	var origins []StorageOrigin
	if raw, ok := value["origins"]; ok {
		if err := json.Unmarshal(raw, &origins); err != nil {
			return err
		}
	}
	delete(value, "cookies")
	delete(value, "origins")
	s.Cookies = cookies
	s.Origins = origins
	s.extra = value
	return nil
}

func cookieDomainMatches(cookieDomain string, hostname string) bool {
	domain := strings.TrimPrefix(strings.ToLower(cookieDomain), ".")
	host := strings.ToLower(hostname)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func cookiePathMatches(cookiePath string, requestPath string) bool {
	if requestPath == "" {
		requestPath = "/"
	}
	if cookiePath == "/" {
		return true
	}
	if requestPath == cookiePath {
		return true
	}
	return strings.HasPrefix(requestPath, cookiePath) && (strings.HasSuffix(cookiePath, "/") || len(requestPath) > len(cookiePath) && requestPath[len(cookiePath)] == '/')
}

func defaultCookiePath(requestPath string) string {
	if requestPath == "" || requestPath[0] != '/' || requestPath == "/" {
		return "/"
	}
	directory := path.Dir(requestPath)
	if directory == "." {
		return "/"
	}
	return directory
}

func sameSiteText(value http.SameSite) string {
	switch value {
	case http.SameSiteStrictMode:
		return "Strict"
	case http.SameSiteNoneMode:
		return "None"
	default:
		return "Lax"
	}
}

// atomicWriteFile 以同目录唯一临时文件写入、同步到磁盘后改名替换目标文件；所在目录不存在时创建
func atomicWriteFile(filePath string, data []byte, mode os.FileMode) error {
	return atomicWrite(filePath, data, mode, true)
}

// atomicWriteExistingDirFile 与 atomicWriteFile 相同，只是所在目录不存在时报错（创建临时文件失败、no such file or directory），
// 不创建目录（原项目 v0.3.16）。账户目录里的认证文件、account.json 与 runtime-state.json 都用它写：账户被删除、或目录在程序外
// 被删除之后，迟到的写入不会把目录建回来、留下载入不了的残留目录（同一邮箱再添加时被它挡住）
func atomicWriteExistingDirFile(filePath string, data []byte, mode os.FileMode) error {
	return atomicWrite(filePath, data, mode, false)
}

func atomicWrite(filePath string, data []byte, mode os.FileMode, createDir bool) error {
	target, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("解析文件路径: %w", err)
	}
	directory := filepath.Dir(target)
	if createDir {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("创建文件目录: %w", err)
		}
	}
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(target)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return fmt.Errorf("设置文件权限: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("写入临时文件: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步临时文件: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("替换文件: %w", err)
	}
	return nil
}

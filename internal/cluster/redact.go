package cluster

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// RedactedMark 为 Redactor 替换秘密用的文字
const RedactedMark = "[已打码]"

// MaxOutputLineChars 为 LineWriter 交出的每一行的字符上限（打码之后再截断）
const MaxOutputLineChars = 1000

// redactHostPort 为号池写法与不写协议的 用户名:密码@host:port 里的 host:port：带点的域名或 IPv4、以字母开头的不带点主机名
// （localhost、docker 的服务名；以数字开头的不算，免得 12:30:45:99、2026-12-12T08:21:03+08:00 这类时刻被当成号池写法）、
// 方括号里的 IPv6
const redactHostPort = `(?:\[[0-9A-Fa-f.]*:[0-9A-Fa-f:.]*\]|\b(?:[A-Za-z0-9-]+\.)+[A-Za-z0-9-]+|\b[A-Za-z][A-Za-z0-9-]*):[0-9]{1,5}`

// 按模式打码的规则（§0.9 第 6 项：先逐字替换已知秘密，再按这些模式）。凭据到空白或没有转义的双引号（JSON 字符串的结尾）为止，
// 反斜杠转义的字符（JSON 里的 \"、\\）与单引号算在凭据里。号池写法排在 URL 的规则前面：带协议的冒号写法的密码里有 @ 时
// （http://host:port:用户名:p@ss），URL 的规则会在 @ 处拆开、留下密码的后半段
var (
	// redactPoolPattern 匹配号池写法 host:port:用户名:密码：保留 host:port，后面打码。用户名与 config 的冒号写法一样，除冒号外都可以
	// 有（含 @、/ 与单引号），密码可以有冒号与 @
	redactPoolPattern = regexp.MustCompile(`(` + redactHostPort + `):(?:\\.|[^\s:"\\])+:(?:\\.|[^\s"\\])+`)
	// redactUserinfoPattern 匹配 scheme://用户名:密码@ 的认证部分，到最后一个 @ 为止：config 的代理写法按最后一个 @ 拆分，密码里
	// 可以有 @、/、?、#（config 写成 %40、%2F……之前的原文）。所以 URL 后面（路径、查询参数）出现的 @ 也会从 :// 打码到它为止
	// （主机名与路径看不到，不漏秘密）
	redactUserinfoPattern = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)(?:\\.|[^\s"\\])*@`)
	// redactAtFormPattern 匹配不写协议的 用户名:密码@host:port（config 按 http 处理的写法，按最后一个 @ 拆分）：保留 @host:port，
	// 前面打码。用户名可以有 @，不含 /、冒号与 =（PROXY=用户名:密码@… 留下键名）；密码不能以 // 开头（那是上一条规则打过码的 scheme://）
	redactAtFormPattern = regexp.MustCompile(`(?:\\.|[^\s"\\:/=])+:(?:\\.|[^\s"\\/]|/[^\s"\\/])(?:\\.|[^\s"\\])*@(` + redactHostPort + `)\b`)
	// redactHeaderPattern 匹配带凭据的请求头（行与 JSON 两种写法）：保留头名，值打码到行尾或引号
	redactHeaderPattern = regexp.MustCompile(`(?i)\b(proxy-authorization|authorization|x-admin-token|x-cluster-token)("?\s*:\s*"?)[^\r\n"]+`)
	// redactAdminTokenPattern 匹配 admin_token=<十六进制>
	redactAdminTokenPattern = regexp.MustCompile(`(?i)(admin_token=)[0-9a-f]+`)
	// redactHex64Pattern 匹配单独的 64 位十六进制（令牌与密钥的写法；sha256 也会被打码，所以要读取的输出先解析再打码）
	redactHex64Pattern = regexp.MustCompile(`\b[0-9A-Fa-f]{64}\b`)
)

// Redactor 为写进步骤输出、错误、日志与界面之前的打码器（§0.9 第 6 项，D54）：先把每个已知秘密的各种写法逐字替换成 [已打码]
// （长的先换），再按模式打码：号池写法 host:port:用户名:密码、URL 里的 用户名:密码@、不写协议的 用户名:密码@host:port、
// Authorization 等请求头的值、admin_token=<十六进制>、单独的 64 位十六进制。已知秘密的写法：原文、url.QueryEscape、url.PathEscape、
// JSON 转义（转义与不转义 HTML 字符两种）、shell 单引号写法（秘密里的单引号按 shell 的规则拆成“结束引号、转义的单引号、再开引号”）、
// base64（标准与 URL，带与不带填充）。逐字替换优先：秘密恰好是主机名的一部分时主机名里的这一段也会被打码。对已经打过码的文字再打
// 一次结果不变。
// 按模式打码只是兜底（主控自己的代理账号密码、令牌与密码都按已知秘密逐字替换）。下面这些凭据的写法只靠逐字替换，模式认不出：
// 含空白或没有转义的双引号的凭据（冒号写法里引号之后的部分照常显示，URL 写法整个不打码）、以数字开头的不带点主机名的号池写法、
// 不写协议、没有密码的 用户名@host:port（只有用户名）。多打的（不漏秘密，只少了诊断文字）：URL 的路径或查询参数里有 @ 时从 :// 到
// 这个 @、以字母开头的 名称:数字:甲:乙（例如 line:42:col:7）。
// 零值可用，可以并发使用
type Redactor struct {
	mu      sync.RWMutex
	secrets []*SecretBytes
	texts   []string
}

// AddSecret 登记一个秘密（只记引用、不复制：Wipe 之后不再替换它）。秘密的主人（装机的那个 goroutine）负责不让 Wipe 与打码同时进行
func (r *Redactor) AddSecret(secret *SecretBytes) {
	if secret == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.secrets = append(r.secrets, secret)
}

// AddText 登记一个字符串秘密（令牌、密钥、代理的账号密码）；空串忽略
func (r *Redactor) AddText(text string) {
	if text == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.texts, text) {
		r.texts = append(r.texts, text)
	}
}

// Redact 返回打码之后的 data
func (r *Redactor) Redact(data []byte) string {
	return r.RedactString(string(data))
}

// RedactString 返回打码之后的 text
func (r *Redactor) RedactString(text string) string {
	if forms := r.forms(); len(forms) > 0 {
		pairs := make([]string, 0, 2*len(forms))
		for _, form := range forms {
			pairs = append(pairs, form, RedactedMark)
		}
		// strings.Replacer 在同一位置按参数顺序取第一个匹配：forms 已按长度从长到短排好
		text = strings.NewReplacer(pairs...).Replace(text)
	}
	text = redactPoolPattern.ReplaceAllString(text, "${1}:"+RedactedMark)
	text = redactUserinfoPattern.ReplaceAllString(text, "${1}"+RedactedMark+"@")
	text = redactAtFormPattern.ReplaceAllString(text, RedactedMark+"@${1}")
	text = redactHeaderPattern.ReplaceAllString(text, "${1}${2}"+RedactedMark)
	text = redactAdminTokenPattern.ReplaceAllString(text, "${1}"+RedactedMark)
	return redactHex64Pattern.ReplaceAllString(text, RedactedMark)
}

// forms 返回全部已知秘密的全部写法：去重，按长度从长到短（同样长按字典序）
func (r *Redactor) forms() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := make(map[string]struct{})
	var forms []string
	add := func(secret string) {
		for _, form := range secretForms(secret) {
			if _, duplicate := seen[form]; form != "" && !duplicate {
				seen[form] = struct{}{}
				forms = append(forms, form)
			}
		}
	}
	for _, secret := range r.secrets {
		if !secret.Empty() {
			_ = secret.withString(func(text string) error {
				add(text)
				return nil
			})
		}
	}
	for _, text := range r.texts {
		add(text)
	}
	slices.SortFunc(forms, func(left, right string) int {
		if len(left) != len(right) {
			return len(right) - len(left)
		}
		return strings.Compare(left, right)
	})
	return forms
}

// maxFormLen 返回已知秘密最长的写法的字节数（至少 64：单独的 64 位十六进制也要整段在一行里）
func (r *Redactor) maxFormLen() int {
	longest := 64
	for _, form := range r.forms() {
		longest = max(longest, len(form))
	}
	return longest
}

// secretForms 返回一个秘密在输出里可能出现的写法（D54）
func secretForms(secret string) []string {
	forms := []string{secret, url.QueryEscape(secret), url.PathEscape(secret)}
	if quoted, err := json.Marshal(secret); err == nil {
		forms = append(forms, string(quoted[1:len(quoted)-1]))
	}
	var plain strings.Builder
	encoder := json.NewEncoder(&plain)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(secret); err == nil {
		quoted := strings.TrimSuffix(plain.String(), "\n")
		forms = append(forms, quoted[1:len(quoted)-1])
	}
	forms = append(forms, strings.ReplaceAll(secret, "'", `'\''`))
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		forms = append(forms, encoding.EncodeToString([]byte(secret)))
	}
	return forms
}

// LineWriter 把写进来的字节拼成整行（行尾的 \n 不算在内），整行打码之后截到 MaxOutputLineChars 个字符，再交给 emit：一个秘密分在几次
// Write 里、或跨过截断的位置，都不会漏出来（先打码后截断）。没有换行的部分整个留到下一次 Write 再拼（留下的至少是最长秘密写法的
// 长度减 1）；一行攒到 64 KiB 还没有换行时，先把攒下的这些打码，去掉末尾“最长写法的长度减 1”个字节（跨过攒下的末尾、还没写完的秘密
// 只可能落在这里）再截断交出，这一行之后的内容丢弃到下一个换行（交出的行反正只留开头的 1000 个字符）。Close 交出最后没有换行的半行。
// 不能并发调用
type LineWriter struct {
	redactor *Redactor
	emit     func(line string)
	pending  []byte
	// discarding 为这一行已经交出过开头，丢弃到下一个换行
	discarding bool
}

// maxLineWriterPending 为 LineWriter 一行没有换行时最多攒的字节数
const maxLineWriterPending = 64 << 10

// NewLineWriter 返回用 redactor 打码、把每一行交给 emit 的 LineWriter
func NewLineWriter(redactor *Redactor, emit func(line string)) *LineWriter {
	return &LineWriter{redactor: redactor, emit: emit}
}

// Write 拼行、打码、交出完整的行；总是返回 len(data), nil
func (w *LineWriter) Write(data []byte) (int, error) {
	written := len(data)
	for len(data) > 0 {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			if !w.discarding {
				w.pending = append(w.pending, data...)
				if len(w.pending) > maxLineWriterPending {
					w.emitOverflow()
				}
			}
			break
		}
		if !w.discarding {
			w.pending = append(w.pending, data[:newline]...)
			w.emit(CutChars(w.redact(w.pending), MaxOutputLineChars))
		}
		w.pending, w.discarding = w.pending[:0], false
		data = data[newline+1:]
	}
	return written, nil
}

// Close 交出最后没有换行的半行（有内容时）
func (w *LineWriter) Close() error {
	if len(w.pending) > 0 && !w.discarding {
		w.emit(CutChars(w.redact(w.pending), MaxOutputLineChars))
	}
	w.pending, w.discarding = w.pending[:0], false
	return nil
}

// emitOverflow 交出攒满了还没有换行的这一行的开头：打码之后去掉末尾“最长写法的长度减 1”个字节再截断，之后丢弃到下一个换行
func (w *LineWriter) emitOverflow() {
	longest := 64
	if w.redactor != nil {
		longest = w.redactor.maxFormLen()
	}
	text := w.redact(w.pending)
	end := max(0, len(text)-(longest-1))
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	w.emit(CutChars(text[:end], MaxOutputLineChars))
	w.pending, w.discarding = w.pending[:0], true
}

// redact 用 w 的打码器打码（没有打码器时原样）
func (w *LineWriter) redact(line []byte) string {
	if w.redactor == nil {
		return string(line)
	}
	return w.redactor.Redact(line)
}

// CutChars 返回 text 的前 limit 个字符（按 UTF-8 解码计数，非法字节各算一个）
func CutChars(text string, limit int) string {
	count := 0
	for index := range text {
		if count == limit {
			return text[:index]
		}
		count++
	}
	return text
}

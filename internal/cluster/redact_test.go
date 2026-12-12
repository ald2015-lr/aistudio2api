package cluster

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

// testRedactor 返回登记了 secrets（字符串秘密）的打码器
func testRedactor(secrets ...string) *Redactor {
	var redactor Redactor
	for _, secret := range secrets {
		redactor.AddText(secret)
	}
	return &redactor
}

// TestRedactorRules 每条规则一行：已知秘密逐字替换（字符串与 SecretBytes 两种登记）、URL 的认证部分（密码里有 @、/、?、#、单引号
// 或 JSON 转义的双引号时到最后一个 @）、号池写法（用户名里有 @、/ 或单引号；不带点的主机名与 IPv6；带协议且密码里有 @）、不写协议的
// 用户名:密码@host:port、四个请求头（行与 JSON）、admin_token=、单独的 64 位十六进制；JSON 的一行里凭据到字符串结尾为止，后面的
// 字段原样；不该动的（指纹、12 位短摘要、不是 64 位的十六进制、时刻、没有秘密的文字）原样；有意多打的（URL 路径里的 @、
// 名称:数字:甲:乙）；每一行再打一次码结果不变
func TestRedactorRules(t *testing.T) {
	hex64 := strings.Repeat("0a", 32)
	hex32 := strings.Repeat("f1", 16)
	fingerprint := testFingerprint("fp")
	redactor := testRedactor("tok-abc-123")
	var password SecretBytes
	if err := password.UnmarshalJSON([]byte(`"root-PW-9"`)); err != nil {
		t.Fatal(err)
	}
	redactor.AddSecret(&password)
	redactor.AddSecret(nil)
	redactor.AddText("")
	redactor.AddText("tok-abc-123")
	for _, test := range []struct{ in, want string }{
		{"token tok-abc-123 used", "token [已打码] used"},
		{"login root-PW-9!", "login [已打码]!"},
		{"proxy http://alice:wonder@proxy.example.com:8080/x", "proxy http://[已打码]@proxy.example.com:8080/x"},
		{"socks5://bob@proxy.example.com:1080", "socks5://[已打码]@proxy.example.com:1080"},
		{"pool proxy.example.com:10000:user-1:p@ss:w0rd end", "pool proxy.example.com:10000:[已打码] end"},
		{"pool=127.0.0.1:10000:u:p", "pool=127.0.0.1:10000:[已打码]"},
		// config 接受的写法：URL 的密码里有 @（按最后一个 @ 拆分）、冒号写法的用户名里有 @ 或 /
		{"proxy http://user:p@ss@proxy.example.com:8080 ok", "proxy http://[已打码]@proxy.example.com:8080 ok"},
		{"socks5://u@x:p@ss:w@rd@proxy.example.com:1080/", "socks5://[已打码]@proxy.example.com:1080/"},
		{"pool proxy.example.com:10000:cust-1@zone:secretpw end", "pool proxy.example.com:10000:[已打码] end"},
		{"pool proxy.example.com:10000:a/b:secretpw end", "pool proxy.example.com:10000:[已打码] end"},
		{"pool 127.0.0.1:10000:cust-1@zone:secret:pw@x end", "pool 127.0.0.1:10000:[已打码] end"},
		// config 也接受的：URL 的密码里有 / ? # '（config 写成 %2F 等）、JSON 转义的双引号；冒号写法的用户名里有单引号、不带点的
		// 主机名与方括号里的 IPv6、带协议且密码里有 @（不在 @ 处拆开）；不写协议的 用户名:密码@host:port
		{"http://user:pa/ss@proxy.example.com:8080 x", "http://[已打码]@proxy.example.com:8080 x"},
		{"http://user:pa?ss@proxy.example.com:8080", "http://[已打码]@proxy.example.com:8080"},
		{"http://user:pa#ss@proxy.example.com:8080", "http://[已打码]@proxy.example.com:8080"},
		{"http://user:pa'ss@proxy.example.com:8080", "http://[已打码]@proxy.example.com:8080"},
		{`{"proxy":"http://user:pa\"ss@proxy.example.com:8080"}`, `{"proxy":"http://[已打码]@proxy.example.com:8080"}`},
		{"pool proxy.example.com:10000:us'er:secretpw end", "pool proxy.example.com:10000:[已打码] end"},
		{`{"pool":"proxy.example.com:10000:user:sec\"ret\\pw","n":1}`, `{"pool":"proxy.example.com:10000:[已打码]","n":1}`},
		{"localhost:10000:user:secretpw", "localhost:10000:[已打码]"},
		{"pool proxy:10000:user:secretpw", "pool proxy:10000:[已打码]"},
		{"pool [::1]:10000:user:secretpw end", "pool [::1]:10000:[已打码] end"},
		{"http://proxy.example.com:10000:user:p@ss", "http://proxy.example.com:10000:[已打码]"},
		{"proxy user:secretpw@proxy.example.com:8080 ok", "proxy [已打码]@proxy.example.com:8080 ok"},
		{"proxy=cust@zone:p@ss:w/d@localhost:8080/", "proxy=[已打码]@localhost:8080/"},
		{`{"proxy":"user:/pw@[::1]:8080"}`, `{"proxy":"[已打码]@[::1]:8080"}`},
		// JSON 的一行：凭据到字符串结尾为止，后面字段里的 @ 不连带
		{`{"proxy":"http://u:p@h.example.com:1","note":"a@b"}`, `{"proxy":"http://[已打码]@h.example.com:1","note":"a@b"}`},
		{`{"url":"https://node1.example.com:8443","mail":"ops@example.com"}`, `{"url":"https://node1.example.com:8443","mail":"ops@example.com"}`},
		// 有意多打的：URL 的密码里可以有 /、?，路径或查询参数里的 @ 分不出来，从 :// 打码到它；以字母开头的 名称:数字:甲:乙
		{"url https://node1.example.com:8443/a@b ok", "url https://[已打码]@b ok"},
		{"at line:42:col:7", "at line:42:[已打码]"},
		{"Authorization: Bearer abc.def", "Authorization: [已打码]"},
		{"proxy-authorization:Basic eHk=\nnext", "proxy-authorization:[已打码]\nnext"},
		{"X-Admin-Token: " + hex32, "X-Admin-Token: [已打码]"},
		{"x-cluster-token: abc", "x-cluster-token: [已打码]"},
		{`{"X-Admin-Token":"abc","b":1}`, `{"X-Admin-Token":"[已打码]","b":1}`},
		{"http://127.0.0.1:2048/?admin_token=" + hex32 + "&x=1", "http://127.0.0.1:2048/?admin_token=[已打码]&x=1"},
		{"sha " + hex64 + " end", "sha [已打码] end"},
		{"(" + strings.ToUpper(hex64) + ")", "([已打码])"},
		// 不该动的
		{"fingerprint " + fingerprint, "fingerprint " + fingerprint},
		{"digest " + hex64[:12] + " ok", "digest " + hex64[:12] + " ok"},
		{"hex63 " + hex64[:63] + " hex65 " + hex64 + "a", "hex63 " + hex64[:63] + " hex65 " + hex64 + "a"},
		{"time 2026-03-04T05:06:07Z at 12:30:45:99", "time 2026-03-04T05:06:07Z at 12:30:45:99"},
		{"time 2026-12-12T08:21:03+08:00 ok", "time 2026-12-12T08:21:03+08:00 ok"},
		{"listen localhost:8080: bind: address already in use", "listen localhost:8080: bind: address already in use"},
		{"git@git.example.com:owner/repo.git mailto:ops@example.com", "git@git.example.com:owner/repo.git mailto:ops@example.com"},
		{"listen 127.0.0.1:2048 ok", "listen 127.0.0.1:2048 ok"},
		{"https://node1.example.com/path?q=1", "https://node1.example.com/path?q=1"},
		{"普通的中文输出", "普通的中文输出"},
	} {
		got := redactor.RedactString(test.in)
		if got != test.want {
			t.Errorf("RedactString(%q) = %q，期望 %q", test.in, got, test.want)
		}
		if again := redactor.RedactString(got); again != got {
			t.Errorf("再打一次码应不变：%q → %q", got, again)
		}
		if bytesGot := redactor.Redact([]byte(test.in)); bytesGot != got {
			t.Errorf("Redact 与 RedactString 不同：%q / %q", bytesGot, got)
		}
	}
	password.Wipe()
	if got := redactor.RedactString("login root-PW-9"); got != "login root-PW-9" {
		t.Fatalf("Wipe 之后不再替换（只记引用）：%q", got)
	}
	var zero Redactor
	if got := zero.RedactString("plain " + hex64); got != "plain [已打码]" {
		t.Fatalf("零值的打码器照样按模式打码：%q", got)
	}
}

// TestRedactorPatternLimits Redactor 的注释里列出的、模式认不出的凭据写法（config 都接受）：只按模式打码时密码（的一部分）照常显示，
// 与注释一致（以后放宽规则时一起改注释与这里）；登记为已知秘密之后逐字替换，一点不剩
func TestRedactorPatternLimits(t *testing.T) {
	for _, test := range []struct{ in, user, password string }{
		{`proxy.example.com:10000:user:sec"retpw`, "user", `sec"retpw`},
		{`http://user:pa"ss@proxy.example.com:8080`, "user", `pa"ss`},
		{"http://user:pa ss@proxy.example.com:8080", "user", "pa ss"},
		{"proxy.example.com:10000:user:pa ss", "user", "pa ss"},
		{"1proxy:10000:user:secretpw", "user", "secretpw"},
	} {
		var patterns Redactor
		if got := patterns.RedactString("x " + test.in + " y"); !strings.Contains(got, test.password[len(test.password)-2:]) {
			t.Errorf("%q 只按模式打码 = %q：模式已经认得出，改 Redactor 的注释与这一行", test.in, got)
		}
		known := testRedactor(test.user, test.password)
		got := known.RedactString("x " + test.in + " y")
		for _, part := range []string{test.password, test.password[len(test.password)-3:], test.user} {
			if strings.Contains(got, part) {
				t.Errorf("%q 登记之后 = %q，还有 %q", test.in, got, part)
			}
		}
	}
}

// TestRedactorEncodedForms 已知秘密的 D54 写法（含空格、'、"、\、<&>、$、%、é 的秘密）都被替换：原文、QueryEscape、PathEscape、
// JSON 转义（转义与不转义 HTML）、shell 单引号写法、base64（标准与 URL，带与不带填充）；任何写法之后都不留秘密的原文
func TestRedactorEncodedForms(t *testing.T) {
	secret := `p w'"\<&>$%é-Z9`
	var stored SecretBytes
	quoted, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.UnmarshalJSON(quoted); err != nil {
		t.Fatal(err)
	}
	var plain strings.Builder
	encoder := json.NewEncoder(&plain)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(secret); err != nil {
		t.Fatal(err)
	}
	forms := map[string]string{
		"raw":            secret,
		"query":          url.QueryEscape(secret),
		"path":           url.PathEscape(secret),
		"json":           string(quoted[1 : len(quoted)-1]),
		"json-no-html":   strings.TrimSuffix(plain.String(), "\n")[1 : len(strings.TrimSuffix(plain.String(), "\n"))-1],
		"shell":          "'" + strings.ReplaceAll(secret, "'", `'\''`) + "'",
		"base64":         base64.StdEncoding.EncodeToString([]byte(secret)),
		"base64-url":     base64.URLEncoding.EncodeToString([]byte(secret)),
		"base64-raw":     base64.RawStdEncoding.EncodeToString([]byte(secret)),
		"base64-raw-url": base64.RawURLEncoding.EncodeToString([]byte(secret)),
	}
	for _, register := range []string{"text", "secret"} {
		var redactor Redactor
		if register == "text" {
			redactor.AddText(secret)
		} else {
			redactor.AddSecret(&stored)
		}
		for name, form := range forms {
			in := "before " + form + " after"
			got := redactor.RedactString(in)
			if got == in || strings.Contains(got, form) || strings.Contains(got, `p w`) || strings.Contains(got, "é-Z9") {
				t.Errorf("%s 登记的 %s 写法没有被替换：%q → %q", register, name, in, got)
			}
			if !strings.Contains(got, RedactedMark) || !strings.HasPrefix(got, "before ") || !strings.HasSuffix(got, " after") {
				t.Errorf("%s 写法替换之后 = %q", name, got)
			}
		}
		// URL 里的查询参数与路径
		for _, in := range []string{"GET /login?pw=" + url.QueryEscape(secret) + "&x=1", "GET /u/" + url.PathEscape(secret) + "/x"} {
			if got := redactor.RedactString(in); strings.Contains(got, url.QueryEscape(secret)) || strings.Contains(got, url.PathEscape(secret)) {
				t.Errorf("编码进 URL 的秘密没有被替换：%q", got)
			}
		}
	}
}

// TestRedactorOverlap 互相包含的秘密长的先换（不留下长秘密的后半截）；秘密恰好是主机名的一部分时照样替换（逐字替换优先）
func TestRedactorOverlap(t *testing.T) {
	redactor := testRedactor("pass", "password-long-1", "example")
	for _, test := range []struct{ in, want string }{
		{"x password-long-1 y", "x [已打码] y"},
		{"x pass y", "x [已打码] y"},
		{"password-long-1pass", "[已打码][已打码]"},
		{"ssh node1.example.com", "ssh node1.[已打码].com"},
	} {
		if got := redactor.RedactString(test.in); got != test.want {
			t.Errorf("RedactString(%q) = %q，期望 %q", test.in, got, test.want)
		}
	}
}

// TestLineWriterSplitWrites LineWriter 先拼整行再打码、再截断：秘密一个字节一个字节写进来、跨过 1000 个字符的截断处，都不会出现；
// 没有换行的半行由 Close 交出；超长的一行交出开头之后丢弃到换行，跨过攒下的末尾的秘密也不会漏出一部分
func TestLineWriterSplitWrites(t *testing.T) {
	const secret = "S3cr3t-Value-QWE"
	redactor := testRedactor(secret)
	var lines []string
	writer := NewLineWriter(redactor, func(line string) { lines = append(lines, line) })
	assertNoSecretPart := func(text string) {
		t.Helper()
		for size := 4; size <= len(secret); size++ {
			for start := 0; start+size <= len(secret); start++ {
				if strings.Contains(text, secret[start:start+size]) {
					t.Fatalf("输出里有秘密的一部分 %q：%q", secret[start:start+size], CutChars(text, 80))
				}
			}
		}
	}

	// 一个字节一个字节写
	input := "first " + secret + " line\nsecond " + secret + "\r\n\nlast " + secret[:5]
	for index := range len(input) {
		if _, err := writer.Write([]byte{input[index]}); err != nil {
			t.Fatal(err)
		}
	}
	if len(lines) != 3 {
		t.Fatalf("应交出 3 行（最后的半行等 Close）：%q", lines)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	want := []string{"first [已打码] line", "second [已打码]\r", "", "last " + secret[:5]}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("交出的行 = %q，期望 %q", lines, want)
	}

	// 跨过 1000 个字符的截断处：先打码后截断，截断处只剩 [已打码] 的开头
	lines = nil
	line := strings.Repeat("中", 997) + secret + strings.Repeat("x", 10) + "\n"
	for _, chunk := range []string{line[:2993], line[2993:2995], line[2995:]} {
		_, _ = writer.Write([]byte(chunk))
	}
	if len(lines) != 1 || utf8.RuneCountInString(lines[0]) != MaxOutputLineChars || lines[0] != strings.Repeat("中", 997)+"[已打" {
		t.Fatalf("截断处的行 = %d 行，结尾 %q", len(lines), lines[0][max(0, len(lines[0])-20):])
	}
	assertNoSecretPart(lines[0])

	// 超长的一行（没有换行）：秘密跨过攒下的末尾
	lines = nil
	head := strings.Repeat("y", 200) + secret + " "
	overflow := head + strings.Repeat("z", maxLineWriterPending-len(head)-5)
	_, _ = writer.Write([]byte(overflow + secret[:9]))
	if len(lines) != 1 {
		t.Fatalf("攒满之后应交出开头：%d 行", len(lines))
	}
	_, _ = writer.Write([]byte(secret[9:] + " tail without newline " + secret))
	_, _ = writer.Write([]byte(" more\nnext " + secret + "\n"))
	if len(lines) != 2 || lines[1] != "next [已打码]" {
		t.Fatalf("超长的一行之后 = %d 行：%q", len(lines), lines[len(lines)-1])
	}
	if !strings.HasPrefix(lines[0], strings.Repeat("y", 200)+"[已打码] zzz") || utf8.RuneCountInString(lines[0]) != MaxOutputLineChars {
		t.Fatalf("超长的一行的开头 = %q", CutChars(lines[0], 240))
	}
	for _, emitted := range lines {
		assertNoSecretPart(emitted)
	}

	// 超长的一行打码之后不到 1000 个字符（大量很长的已知秘密）时，攒下的末尾（可能是没写完的秘密）也不交出
	lines = nil
	long := strings.Repeat("Q", 400)
	redactor.AddText(long)
	_, _ = writer.Write([]byte(strings.Repeat(long, maxLineWriterPending/len(long)+1) + secret[:15]))
	_ = writer.Close()
	if len(lines) != 1 || strings.Contains(lines[0], "QQ") || utf8.RuneCountInString(lines[0]) >= MaxOutputLineChars {
		t.Fatalf("长秘密都应被打码、开头不到 1000 个字符：%d 行 %q", len(lines), CutChars(lines[0], 80))
	}
	assertNoSecretPart(lines[0])

	// 没有打码器时原样拼行
	lines = nil
	bare := NewLineWriter(nil, func(line string) { lines = append(lines, line) })
	_, _ = bare.Write([]byte("a\nb"))
	_ = bare.Close()
	_ = bare.Close()
	if strings.Join(lines, "|") != "a|b" {
		t.Fatalf("没有打码器时 = %q", lines)
	}
}

// TestCutChars 按字符截断（中文与非法字节各算一个字符）
func TestCutChars(t *testing.T) {
	for _, test := range []struct {
		in    string
		limit int
		want  string
	}{
		{"abc", 5, "abc"}, {"abcdef", 3, "abc"}, {"中文字符", 2, "中文"}, {"a\xffb", 2, "a\xff"}, {"", 3, ""}, {"abc", 0, ""},
	} {
		if got := CutChars(test.in, test.limit); got != test.want {
			t.Errorf("CutChars(%q, %d) = %q，期望 %q", test.in, test.limit, got, test.want)
		}
	}
}

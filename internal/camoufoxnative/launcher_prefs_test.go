package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// T3（用户 12-10 选 B 特批）：Camoufox 启动首选项只加下面 6 项，每项都在原项目用同一个 Camoufox 152.0.4-beta.29 时的启动首选项里
// （原项目那时还同时设了这里不加的 media.rdd-process.enabled=false 与 browser.opaqueResponseBlocking.javascriptValidator=false）。
// 金样 testdata/launch_before_t3.json 是加这 6 项之前（main 37975fb）的代码生成的：Worker、验证与可见登录几种启动
// （不带代理、http、https、socks4、socks5 代理，带账户磁盘缓存）实际写进临时 profile 的 user.js、启动参数与指纹环境变量
// CAMOU_CONFIG_*。测试从现在的 user.js 里逐条去掉这 6 行（每行必须恰好出现一次、值逐字相同），带代理的启动再去掉 HTTP/2 保活的
// 2 行（用户 01-02 特批，见 keepalivePreferences），剩下的必须与金样逐字节相同（不带代理时因此没有保活的两项），
// 启动参数与指纹环境变量也必须逐字节相同；不许出现的首选项一项都不能有。金样不要重新生成：以后要改启动首选项，连同这份测试一起改

// t3Preferences 为 T3 批准的首选项在 user.js 里的字面值
var t3Preferences = []struct{ key, literal string }{
	{"network.process.enabled", "false"},
	{"extensions.webextensions.remote", "false"},
	{"media.utility-process.enabled", "false"},
	{"javascript.options.mem.nursery.max_kb", "4096"},
	{"gfx.webrender.max-shared-surface-size", "512"},
	{"media.sanity-test.disabled", "true"},
}

// keepalivePreferences 为经代理时 HTTP/2 保活的两项（用户 01-02 特批）在 user.js 里的字面值：只有带代理的启动才写，不带代理时一项都没有
var keepalivePreferences = []struct{ key, literal string }{
	{"network.http.http2.ping-threshold", "40"},
	{"network.http.http2.ping-timeout", "26"},
}

// t3ForbiddenFragments 为不许写进 user.js 的首选项（按名字片段查，任何值都不行）：
// browser.opaqueResponseBlocking.javascriptValidator（原项目 v0.3.4 起设为 false，用户 12-10 选 B 明确去掉：页面看得到，
// 跨源 no-cors 载入的非 JS 内容由 ORB 挡下改为放行，与原版 Firefox 不同；片段覆盖 ORB 的全部首选项）、
// media.rdd-process.enabled（关掉会坏视频解码）、remote.prefs.recommended（疑与原项目升级后成批登录失效有关）、
// browser.cache.memory.enable、字节码缓存压缩（jsbc）、media.gmp-manager.updateEnabled（都没在 152 上跑过或不划算）
var t3ForbiddenFragments = []string{
	"browser.opaqueResponseBlocking",
	"media.rdd-process",
	"remote.prefs.recommended",
	"browser.cache.memory",
	"jsbc",
	"media.gmp-manager",
}

// launchCapture 为假 Camoufox 记下的一次启动：参数（profile 路径换成 <profile>）、CAMOU_CONFIG_* 环境变量（按名字排序）、
// user.js 的各行（账户目录换成 <account>）
type launchCapture struct {
	Name   string   `json:"name"`
	Args   []string `json:"args"`
	Env    []string `json:"camou_config_env"`
	UserJS []string `json:"user_js"`
}

// launchCaptureFile 为金样文件
const launchCaptureFile = "launch_before_t3.json"

// captureCamoufox 写一个假 Camoufox：把 -profile 目录里的 user.js、启动参数与 CAMOU_CONFIG_* 环境变量复制到 output 后以退出码 0 退出
func captureCamoufox(t *testing.T, output string) string {
	t.Helper()
	return fakeCamoufox(t, `out='`+output+`'
profile=
previous=
for argument in "$@"; do
	if [ "$previous" = "-profile" ]; then profile=$argument; fi
	printf '%s\n' "$argument" >> "$out/args"
	previous=$argument
done
cp "$profile/user.js" "$out/user.js"
env | grep '^CAMOU_CONFIG_' | LC_ALL=C sort > "$out/env"
exit 0
`)
}

// writeCaptureAccount 写一个账户目录：一条 example.com 的 Cookie 与固定的已保存指纹（种子、字体都给定，载入时的规范化结果固定）
func writeCaptureAccount(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	state := `{"cookies":[{"name":"SID","value":"capture","domain":".example.com","path":"/","expires":-1,"httpOnly":true,"secure":true,"sameSite":"Lax"}],"origins":[]}`
	if err := os.WriteFile(filepath.Join(directory, "storage-state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	userAgent := "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) Gecko/20100101 Firefox/152.0"
	saved := savedFingerprint{FirefoxVersion: camoufoxFirefoxMajor, Locale: "en-US", Timezone: "UTC", Config: map[string]any{
		"navigator.userAgent":           userAgent,
		"navigator.appVersion":          "5.0 (Windows)",
		"navigator.oscpu":               "Windows NT 10.0; Win64; x64",
		"navigator.platform":            "Win32",
		"navigator.hardwareConcurrency": 8,
		"navigator.language":            "en-US",
		"navigator.languages":           []string{"en-US", "en"},
		"screen.width":                  1920,
		"screen.height":                 1080,
		"screen.availWidth":             1920,
		"screen.availHeight":            1040,
		"screen.colorDepth":             24,
		"screen.pixelDepth":             24,
		"window.outerWidth":             1600,
		"window.outerHeight":            900,
		"window.innerWidth":             1600,
		"window.innerHeight":            820,
		"window.screenX":                40,
		"window.screenY":                30,
		"headers.User-Agent":            userAgent,
		"headers.Accept-Language":       "en-US,en;q=0.9",
		"headers.Accept-Encoding":       "gzip, deflate, br, zstd",
		"locale:language":               "en",
		"locale:region":                 "US",
		"locale:all":                    "en-US, en",
		"timezone":                      "UTC",
		"allowMainWorld":                true,
		"showcursor":                    false,
		"fonts":                         []string{"Arial", "Calibri", "Segoe UI", "Times New Roman"},
		"fonts:spacing_seed":            11,
		"audio:seed":                    22,
		"canvas:seed":                   33,
	}}
	if err := writeAccountCamoufoxConfig(filepath.Join(directory, "camoufox-fingerprint.json"), saved); err != nil {
		t.Fatal(err)
	}
	return directory
}

// readLaunchCapture 读回假 Camoufox 记下的内容，换掉每次不同的 profile 路径与账户目录
func readLaunchCapture(t *testing.T, name string, output string, account string) launchCapture {
	t.Helper()
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(output, file))
		if err != nil {
			t.Fatalf("%s: 假 Camoufox 没有记下 %s: %v", name, file, err)
		}
		return string(data)
	}
	capture := launchCapture{Name: name}
	args := strings.Split(strings.TrimSuffix(read("args"), "\n"), "\n")
	for index, argument := range args {
		if index > 0 && args[index-1] == "-profile" {
			if !strings.HasPrefix(filepath.Base(argument), profilePrefix) {
				t.Fatalf("%s: -profile 不是临时 profile: %q", name, argument)
			}
			argument = "<profile>"
		}
		capture.Args = append(capture.Args, argument)
	}
	capture.Env = strings.Split(strings.TrimSuffix(read("env"), "\n"), "\n")
	userJS := read("user.js")
	if !strings.HasSuffix(userJS, ");\n") {
		t.Fatalf("%s: user.js 应以换行结尾: %q", name, userJS)
	}
	if account != "" {
		userJS = strings.ReplaceAll(userJS, strconv.Quote(filepath.Join(account, accountCacheDirectoryName)), strconv.Quote("<account>/"+accountCacheDirectoryName))
	}
	capture.UserJS = strings.Split(strings.TrimSuffix(userJS, "\n"), "\n")
	return capture
}

// runLaunchCaptures 依次跑各种启动（Worker 走 Start、验证与可见登录走 startLoginSession），返回假 Camoufox 记下的内容
func runLaunchCaptures(t *testing.T) []launchCapture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	expectExit := func(name string, err error) {
		t.Helper()
		var exited *BrowserExitedError
		if !errors.As(err, &exited) || exited.Stage != browserExitBeforeEndpoint {
			t.Fatalf("%s: 假 Camoufox 应在报告端点前退出: %v", name, err)
		}
	}
	workers := []struct{ name, proxy, bypass string }{
		{"worker", "", ""},
		{"worker-http-proxy", "http://proxy.example.com:8080", "localhost, 127.0.0.1"},
		{"worker-socks4-proxy", "socks4://proxy.example.com:1080", ""},
	}
	logins := []struct {
		name, proxy, bypass string
		headless            bool
	}{
		{"verify-https-proxy", "https://proxy.example.com:8443", "localhost", true},
		{"login-visible-socks5-proxy", "socks5://proxy.example.com:1080", "", false},
	}
	var captures []launchCapture
	for _, scenario := range workers {
		account := writeCaptureAccount(t)
		output := t.TempDir()
		attached := false
		_, err := Start(ctx, Options{
			ExecutablePath:   captureCamoufox(t, output),
			StorageStatePath: filepath.Join(account, "storage-state.json"),
			Model:            "models/example-chat",
			BootstrapPrompt:  "example bootstrap",
			Locale:           "en-US",
			Timezone:         "UTC",
			Proxy:            scenario.proxy,
			ProxyBypass:      scenario.bypass,
			Headless:         true,
			ReadyTimeout:     20 * time.Second,
			CacheAttached:    func() { attached = true },
		})
		expectExit(scenario.name, err)
		if !attached {
			t.Fatalf("%s: Worker 应使用账户磁盘缓存", scenario.name)
		}
		captures = append(captures, readLaunchCapture(t, scenario.name, output, account))
	}
	for _, scenario := range logins {
		account := writeCaptureAccount(t)
		output := t.TempDir()
		_, err := startLoginSession(ctx, LoginOptions{
			ExecutablePath: captureCamoufox(t, output),
			Directory:      account,
			Locale:         "en-US",
			Timezone:       "UTC",
			Proxy:          scenario.proxy,
			ProxyBypass:    scenario.bypass,
			Timeout:        20 * time.Second,
		}, scenario.headless, storageState{})
		expectExit(scenario.name, err)
		captures = append(captures, readLaunchCapture(t, scenario.name, output, ""))
	}
	return captures
}

// TestLaunchPreferencesT3 各种启动的 user.js 恰好多出 T3 批准的 6 行，带代理的启动另外恰好多出 HTTP/2 保活的 2 行（值逐字相同），
// 其余首选项、启动参数与指纹环境变量与加这些之前逐字节相同，账户磁盘缓存仍是 256 MB，不许出现的首选项（含 JS 校验一项）一项都没有
func TestLaunchPreferencesT3(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", launchCaptureFile))
	if err != nil {
		t.Fatal(err)
	}
	var before []launchCapture
	if err := json.Unmarshal(data, &before); err != nil {
		t.Fatal(err)
	}
	captures := runLaunchCaptures(t)
	if len(captures) != len(before) {
		t.Fatalf("启动种类 %d 个，金样 %d 个", len(captures), len(before))
	}
	for index, capture := range captures {
		golden := before[index]
		if capture.Name != golden.Name {
			t.Fatalf("第 %d 种启动 = %s，金样 = %s", index, capture.Name, golden.Name)
		}
		if !slices.Equal(capture.Args, golden.Args) {
			t.Errorf("%s: 启动参数变了\n现在 %q\n之前 %q", capture.Name, capture.Args, golden.Args)
		}
		if !slices.Equal(capture.Env, golden.Env) {
			t.Errorf("%s: 指纹环境变量 CAMOU_CONFIG_* 变了", capture.Name)
		}
		for _, line := range capture.UserJS {
			for _, fragment := range t3ForbiddenFragments {
				if strings.Contains(line, fragment) {
					t.Errorf("%s: user.js 不许有 %s: %s", capture.Name, fragment, line)
				}
			}
		}
		rest := capture.UserJS
		approved := slices.Clone(t3Preferences)
		if strings.Contains(capture.Name, "proxy") {
			approved = append(approved, keepalivePreferences...)
		}
		for _, preference := range approved {
			want := "user_pref(" + strconv.Quote(preference.key) + ", " + preference.literal + ");"
			count := 0
			for _, line := range rest {
				if strings.Contains(line, strconv.Quote(preference.key)) {
					count++
					if line != want {
						t.Errorf("%s: %s 写成了 %s，应为 %s", capture.Name, preference.key, line, want)
					}
				}
			}
			if count != 1 {
				t.Errorf("%s: %s 出现 %d 次，应恰好 1 次", capture.Name, preference.key, count)
			}
			rest = slices.DeleteFunc(slices.Clone(rest), func(line string) bool { return line == want })
		}
		if !slices.Equal(rest, golden.UserJS) {
			t.Errorf("%s: 去掉批准的 %d 行后 user.js 与之前不同\n现在 %q\n之前 %q", capture.Name, len(approved), rest, golden.UserJS)
		}
		if strings.HasPrefix(capture.Name, "worker") && !slices.Contains(capture.UserJS, `user_pref("browser.cache.disk.capacity", 262144);`) {
			t.Errorf("%s: 账户磁盘缓存应仍是 256 MB（262144 KB）: %q", capture.Name, capture.UserJS)
		}
	}
}

// TestFirefoxPreferencesT3Values firefoxPreferences 在不带代理与各种代理下都带 T3 的 6 项，类型与值和原项目在 152 上用的相同，
// 不许出现的首选项（含 JS 校验一项）一项都没有，代理首选项不受影响
func TestFirefoxPreferencesT3Values(t *testing.T) {
	want := map[string]any{
		"network.process.enabled":               false,
		"extensions.webextensions.remote":       false,
		"media.utility-process.enabled":         false,
		"javascript.options.mem.nursery.max_kb": 4096,
		"gfx.webrender.max-shared-surface-size": 512,
		"media.sanity-test.disabled":            true,
	}
	if len(want) != len(t3Preferences) {
		t.Fatalf("批准的首选项 %d 项，t3Preferences %d 项", len(want), len(t3Preferences))
	}
	for _, proxy := range []string{"", "http://proxy.example.com:8080", "https://proxy.example.com:8443", "socks4://proxy.example.com:1080", "socks5://proxy.example.com:1080"} {
		prefs, err := firefoxPreferences(proxy, "localhost")
		if err != nil {
			t.Fatalf("%q: %v", proxy, err)
		}
		for key, value := range want {
			if got, ok := prefs[key]; !ok || !reflect.DeepEqual(got, value) {
				t.Errorf("%q: %s = %#v，应为 %#v", proxy, key, got, value)
			}
		}
		for key := range prefs {
			for _, fragment := range t3ForbiddenFragments {
				if strings.Contains(key, fragment) {
					t.Errorf("%q: 不许有 %s", proxy, key)
				}
			}
		}
		if proxy == "" {
			if _, ok := prefs["network.proxy.type"]; ok {
				t.Errorf("不带代理时不应设置 network.proxy.type")
			}
		} else if prefs["network.proxy.type"] != 1 || prefs["network.proxy.no_proxies_on"] != "localhost" {
			t.Errorf("%q: 代理首选项变了: %v", proxy, prefs)
		}
	}
}

// TestFirefoxPreferencesHTTP2Keepalive 经代理时写 HTTP/2 保活的两项，不带代理时不写。取值的三条约束：间隔短于代理约 50 秒的空闲断开；
// 谷歌前端嫌 PING 太密时在第 23 个断开连接（实测 28 秒以内才会），保守地按不论间隔都会，这一刻也要晚于 15 分钟（服务器上的
// REQUEST_TIMEOUT）；间隔与等回应之和保持
// Firefox 默认的 66 秒（58+8），更短会误断上行慢的大请求，更长则隧道已死时要多等
func TestFirefoxPreferencesHTTP2Keepalive(t *testing.T) {
	for _, proxy := range []string{"", "http://proxy.example.com:8080", "https://proxy.example.com:8443", "socks4://proxy.example.com:1080", "socks5://proxy.example.com:1080"} {
		prefs, err := firefoxPreferences(proxy, "")
		if err != nil {
			t.Fatalf("%q: %v", proxy, err)
		}
		for key := range prefs {
			if strings.HasPrefix(key, "network.http.") && key != "network.http.http2.ping-threshold" && key != "network.http.http2.ping-timeout" {
				t.Errorf("%q: 只批准了保活的两项，不许有 %s", proxy, key)
			}
		}
		threshold, hasThreshold := prefs["network.http.http2.ping-threshold"]
		timeout, hasTimeout := prefs["network.http.http2.ping-timeout"]
		if proxy == "" {
			if hasThreshold || hasTimeout {
				t.Errorf("不带代理时不应设置 HTTP/2 保活: %v %v", threshold, timeout)
			}
			continue
		}
		if threshold != 40 || timeout != 26 {
			t.Errorf("%q: HTTP/2 保活 = %#v、%#v，应为 40、26", proxy, threshold, timeout)
		}
	}
	if http2PingThresholdSeconds > 45 {
		t.Errorf("间隔 %d 秒离代理约 50 秒的空闲断开太近", http2PingThresholdSeconds)
	}
	if last := 23 * http2PingThresholdSeconds; last <= 15*60 {
		t.Errorf("第 23 个 PING 在 %d 秒，最坏情况下谷歌前端会在 15 分钟之内断开还在等的请求", last)
	}
	if total := http2PingThresholdSeconds + http2PingTimeoutSeconds; total != 58+8 {
		t.Errorf("间隔与等回应之和 = %d 秒，应保持 Firefox 默认的 66 秒", total)
	}
}

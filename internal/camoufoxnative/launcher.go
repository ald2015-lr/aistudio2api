package camoufoxnative

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

var bidiEndpointPattern = regexp.MustCompile(`ws://[^\s]+`)

const browserProcessCloseTimeout = 5 * time.Second

type browserProcessTerminator func(context.Context, *exec.Cmd) error

type browserProcess struct {
	command *exec.Cmd
	done    chan struct{}
	waitErr error
	profile string
	lock    *flock.Flock
	// output 为最近的输出（已去掉敏感内容，见 browser_exit.go），drained 在 stdout 与 stderr 都读完后关闭
	output  *browserOutput
	drained chan struct{}
	mu      sync.Mutex
	// stopping 表示服务已开始关闭这个进程（之后的退出不是自行退出，不报退出码）
	stopping bool
	closed   bool
}

// launchBrowser 启动 Camoufox 并返回原生 WebDriver BiDi 端点
func launchBrowser(ctx context.Context, options Options, config map[string]any) (*browserProcess, string, error) {
	if _, err := os.Stat(options.ExecutablePath); err != nil {
		return nil, "", fmt.Errorf("Camoufox 不可用: %w", err)
	}
	environment, err := camoufoxEnvironment(config)
	if err != nil {
		return nil, "", err
	}
	profile, profileLock, err := createProfile()
	if err != nil {
		return nil, "", err
	}
	prefs, err := firefoxPreferences(options.Proxy, options.ProxyBypass)
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	if options.Headless {
		prefs["layout.frame_rate"] = headlessFrameRate
	}
	if options.CacheDirectory != "" {
		for key, value := range cachePreferences(options.CacheDirectory) {
			prefs[key] = value
		}
	}
	if err := writeUserJS(profile, prefs); err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}

	arguments := []string{"--remote-debugging-port=0"}
	if options.Headless {
		arguments = append(arguments, "-no-remote", "-headless")
	} else {
		arguments = append(arguments, "-wait-for-browser")
	}
	arguments = append(arguments, "-profile", profile)
	command := exec.Command(options.ExecutablePath, arguments...)
	command.Env = environment
	configureBrowserProcess(command, options.Headless)
	// stdout 与 stderr 用 os.Pipe（不用 StdoutPipe）：Wait 不关读端，进程退出前最后的输出读得完（写进退出错误，见 browser_exit.go）
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		_ = stdoutWriter.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	command.Stdout, command.Stderr = stdoutWriter, stderrWriter
	err = command.Start()
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	if err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", fmt.Errorf("启动 Camoufox: %w", err)
	}
	process := &browserProcess{
		command: command,
		done:    make(chan struct{}),
		profile: profile,
		lock:    profileLock,
		output:  &browserOutput{},
		drained: make(chan struct{}),
	}
	endpoints := make(chan string, 2)
	var scanned sync.WaitGroup
	for _, reader := range []*os.File{stdout, stderr} {
		scanned.Add(1)
		go func() {
			defer scanned.Done()
			scanBrowserOutput(reader, options.Log, endpoints, process.output)
			_ = reader.Close()
		}()
	}
	go func() {
		scanned.Wait()
		close(process.drained)
	}()
	if err := attachBrowserProcess(command); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		_ = removeProfile(profile, profileLock)
		return nil, "", fmt.Errorf("绑定 Camoufox 进程: %w", err)
	}
	go func() {
		waitErr := command.Wait()
		process.mu.Lock()
		process.waitErr = waitErr
		process.mu.Unlock()
		close(process.done)
	}()
	timeout := options.ReadyTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case endpoint := <-endpoints:
		return process, normalizeBiDiEndpoint(endpoint), nil
	case <-process.done:
		process.mu.Lock()
		process.closed = true
		process.mu.Unlock()
		_ = removeProfile(profile, profileLock)
		// 写明退出码与最近的输出（等输出读完有上限，见 exitedError）
		return nil, "", process.exitedError(browserExitBeforeEndpoint, browserExitWait)
	case <-timer.C:
		return nil, "", process.abortLaunch(fmt.Errorf("等待 Camoufox BiDi 端点超时: %s", timeout))
	case <-ctx.Done():
		return nil, "", process.abortLaunch(ctx.Err())
	}
}

// browserExitUnconfirmedError 为启动失败、关闭浏览器时没能确认进程退出的错误，文案与原错误相同：
// 浏览器可能还在用账户缓存目录，调用方据 exited 保留缓存锁直到进程退出（见 retainAccountCacheUntilExit）
type browserExitUnconfirmedError struct {
	err    error
	exited <-chan struct{}
}

func (unconfirmed *browserExitUnconfirmedError) Error() string { return unconfirmed.err.Error() }

func (unconfirmed *browserExitUnconfirmedError) Unwrap() error { return unconfirmed.err }

// abortLaunch 关闭报告 BiDi 端点之前就失败的浏览器并返回 cause；没能确认进程退出时包装成 browserExitUnconfirmedError
func (process *browserProcess) abortLaunch(cause error) error {
	if process.Close() == nil {
		return cause
	}
	return &browserExitUnconfirmedError{err: cause, exited: process.exited()}
}

// exited 返回浏览器进程退出时关闭的通道
func (process *browserProcess) exited() <-chan struct{} {
	if process == nil {
		return nil
	}
	return process.done
}

// Close 关闭 Camoufox 并删除隔离 profile
func (process *browserProcess) Close() error {
	return process.close(browserProcessCloseTimeout, terminateBrowserProcess)
}

func (process *browserProcess) close(timeout time.Duration, terminate browserProcessTerminator) error {
	if process == nil {
		return nil
	}
	process.mu.Lock()
	if process.closed {
		process.mu.Unlock()
		return nil
	}
	process.stopping = true
	process.mu.Unlock()
	if timeout <= 0 {
		timeout = browserProcessCloseTimeout
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var closeErr error
	select {
	case <-process.done:
	default:
		closeErr = terminate(closeCtx, process.command)
		select {
		case <-process.done:
		case <-closeCtx.Done():
			closeErr = errors.Join(closeErr, fmt.Errorf("等待 Camoufox 进程退出: %w", closeCtx.Err()))
		}
	}
	closeErr = errors.Join(closeErr, removeProfile(process.profile, process.lock))
	if closeErr != nil {
		return closeErr
	}
	process.mu.Lock()
	process.closed = true
	process.mu.Unlock()
	return nil
}

// scanBrowserOutput 逐行读取浏览器输出：照常转写到 mirror、找 BiDi 端点，另把最近几行记进 output（退出时写进错误，见 browser_exit.go）
func scanBrowserOutput(reader io.Reader, mirror io.Writer, endpoints chan<- string, output *browserOutput) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if mirror != nil {
			_, _ = fmt.Fprintln(mirror, line)
		}
		output.add(line)
		if endpoint := bidiEndpointPattern.FindString(line); endpoint != "" {
			select {
			case endpoints <- endpoint:
			default:
			}
		}
	}
}

func normalizeBiDiEndpoint(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		parsed.Path = "/session"
		return parsed.String()
	}
	return endpoint
}

// headlessFrameRate 为无头 Worker 的页面刷新帧率
const headlessFrameRate = 1

// 经代理时浏览器 HTTP/2 连接的保活（用户 01-02 特批，是不动 TLS/HTTP2 这条规定的例外，只批这两项，只在有代理时设置）。
//
// http2PingThresholdSeconds 为连接多久没有读到字节就发一个 PING 帧（network.http.http2.ping-threshold，Firefox 默认 58 秒）。思考久的模型在
// 首个字节之前或中途常静默几十秒，有的代理把两个方向都没有字节约 50 秒的隧道断开，请求以 “NetworkError when attempting to fetch resource”
// 失败、换号重来；在那之前发一个 PING（对端按协议回 ACK），隧道两个方向就都有字节。不能太短：谷歌前端嫌 PING 太密时以
// ENHANCE_YOUR_CALM（too_many_pings）断开整条连接，实测没有新请求时每 2～28 秒一个都断在第 23 个，30、40 秒一个没有断。取 40 秒离两头
// 都有余量：即使不论间隔都只许 22 个，第 23 个也在 920 秒，晚于服务器上一个请求最多连续静默的时间（REQUEST_TIMEOUT=15m）。
//
// http2PingTimeoutSeconds 为 PING 发出后多久读不到任何字节就断开连接（network.http.http2.ping-timeout，默认 8 秒）：两项之和保持默认的
// 58+8=66 秒，即最后一次读到字节之后最多等多久不变。只改前一项会误断上行慢的大请求：PING 排在还没传完的请求体后面，8 秒内等不到 ACK
// （真 Camoufox 实测慢速上传 1 MB 请求体：默认值 62 秒成功，只把间隔改成 30 秒时 39 秒断开，两项之和保持 66 秒时照旧 62 秒成功）。
// 说明与实测见 docs/development.md“Camoufox 启动首选项”
const (
	http2PingThresholdSeconds = 40
	http2PingTimeoutSeconds   = 26
)

func firefoxPreferences(proxyValue, bypass string) (map[string]any, error) {
	prefs := map[string]any{
		"remote.active-protocols":           1,
		"devtools.chrome.enabled":           true,
		"devtools.debugger.remote-enabled":  true,
		"browser.shell.checkDefaultBrowser": false,

		// 下面 6 项让每个 Camoufox 少开辅助进程、少占内存（T3，用户 12-10 选 B 特批，只批这 6 项）。每项都在原项目用同一个
		// Camoufox 152.0.4-beta.29 时（v0.2.15～v0.3.6）的启动首选项里：网络、扩展、媒体 utility、nursery、共享渲染目标 5 项自
		// v0.2.17 起，图形自检自 v0.3.4 起，到 v0.3.19 仍保留。原项目在 152 上同时设了 media.rdd-process.enabled=false，这里不加；
		// RDD 开着、媒体 utility 关掉的组合原项目到 v0.3.19（Camoufox 159）才这样跑，沙箱在 152 上核对过音视频解码改前改后相同（见文档）。
		// 据我们所知 6 项页面都看不到：只改辅助进程的归属与内存上限，不碰 CAMOU_CONFIG_*、启动参数、TLS/HTTP2 与代理处理（网络并入
		// 主进程用的是同一个 NSS 与同一套代理首选项）。效果是不再单独开 socket 进程与扩展进程；utility 进程照旧（ORB 的 JS 校验开着时
		// 浏览器启动后几秒就起，音频解码也用它），rdd、forkserver 照旧。
		// 不要加：browser.opaqueResponseBlocking.javascriptValidator=false（原项目 v0.3.4 起设了，用户 12-10 选 B 明确去掉：页面看得到，
		// 不透明响应拦截（ORB）不再做 JS 校验后，跨源 no-cors 载入的非 JS 内容（如 <script src> 指向 text/plain 的 JSON）由挡下、触发
		// error 变成放行、触发 load 与 window.onerror，与原版 Firefox 不同）；media.rdd-process.enabled=false（会坏视频解码，原项目
		// v0.3.19 已撤回）；remote.prefs.recommended=false（疑与原项目升级后成批登录失效有关）；browser.cache.memory.enable=false、
		// 字节码缓存压缩、media.gmp-manager.updateEnabled（都没在 152 上跑过，或省磁盘多花 CPU）；磁盘缓存保持 256 MB（见 cache.go）。
		// 说明、测试与实测见 docs/development.md“Camoufox 启动首选项”，launcher_prefs_test.go 按改前的金样核对其余首选项、启动参数
		// 与指纹环境变量逐字节不变，并核对不加的几项一项都没有。

		// network.process.enabled 为 false 时网络在主进程运行，不单独启动 socket 进程
		"network.process.enabled": false,
		// extensions.webextensions.remote 为 false 时内置扩展在主进程运行，不单独启动扩展进程
		"extensions.webextensions.remote": false,
		// media.utility-process.enabled 设为 false 原意是音频改在 RDD 进程解码；在这个 152 上实测不起作用：
		// 音频仍在 utility 进程解码（RDD 不接音频），视频仍在 RDD。原项目一直设着、无害，照原项目保留
		"media.utility-process.enabled": false,
		// javascript.options.mem.nursery.max_kb 为 SpiderMonkey 新生代的上限（KB）：更小省内存，代价是小 GC 更频繁、多花一点 CPU
		"javascript.options.mem.nursery.max_kb": 4096,
		// gfx.webrender.max-shared-surface-size 为 WebRender 共享渲染目标的边长上限
		"gfx.webrender.max-shared-surface-size": 512,
		// media.sanity-test.disabled 为 true 时全新 profile 启动跳过图形自检（这里每次启动都是全新的临时 profile）
		"media.sanity-test.disabled": true,
	}
	proxyValue = strings.TrimSpace(proxyValue)
	if proxyValue == "" {
		return prefs, nil
	}
	parsed, err := url.Parse(proxyValue)
	if err != nil || parsed.Hostname() == "" {
		return nil, fmt.Errorf("Camoufox 代理 URL 无效")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("Camoufox 原生代理暂不接受账号密码")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port <= 0 {
		return nil, fmt.Errorf("Camoufox 代理缺少有效端口")
	}
	prefs["network.http.http2.ping-threshold"] = http2PingThresholdSeconds
	prefs["network.http.http2.ping-timeout"] = http2PingTimeoutSeconds
	prefs["network.proxy.type"] = 1
	prefs["network.proxy.no_proxies_on"] = bypass
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		prefs["network.proxy.http"] = parsed.Hostname()
		prefs["network.proxy.http_port"] = port
		prefs["network.proxy.ssl"] = parsed.Hostname()
		prefs["network.proxy.ssl_port"] = port
		prefs["network.proxy.share_proxy_settings"] = true
	case "socks4", "socks5":
		prefs["network.proxy.socks"] = parsed.Hostname()
		prefs["network.proxy.socks_port"] = port
		if strings.EqualFold(parsed.Scheme, "socks5") {
			prefs["network.proxy.socks_version"] = 5
			prefs["network.proxy.socks_remote_dns"] = true
		} else {
			prefs["network.proxy.socks_version"] = 4
		}
	default:
		return nil, fmt.Errorf("Camoufox 代理协议必须是 http、https、socks4 或 socks5")
	}
	return prefs, nil
}

func writeUserJS(profile string, prefs map[string]any) error {
	keys := make([]string, 0, len(prefs))
	for key := range prefs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		value, err := firefoxPrefLiteral(prefs[key])
		if err != nil {
			return fmt.Errorf("Firefox pref %s: %w", key, err)
		}
		builder.WriteString("user_pref(")
		builder.WriteString(strconv.Quote(key))
		builder.WriteString(", ")
		builder.WriteString(value)
		builder.WriteString(");\n")
	}
	if err := os.WriteFile(filepath.Join(profile, "user.js"), []byte(builder.String()), 0o600); err != nil {
		return fmt.Errorf("写入 Camoufox profile: %w", err)
	}
	return nil
}

func firefoxPrefLiteral(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return strconv.Quote(typed), nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed), nil
	default:
		return "", fmt.Errorf("不支持 %T", value)
	}
}

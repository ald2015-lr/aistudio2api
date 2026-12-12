package app

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 把测试二进制当作程序本身（Run → runCommand → runServer）在子进程里运行的测试（见 main_test.go 的 runAppMode）：子进程的工作目录为
// 临时目录，配置、账户与 runtime/ 都在里面；等待一律是“等到某一行输出或某个 HTTP 条件，期限 60 秒”，不用固定的 sleep 当断言

// appChildDeadline 为等子进程输出某一行、退出或某个 HTTP 条件的期限
const appChildDeadline = 60 * time.Second

// appChild 为当作程序运行的测试二进制子进程：合并收集 stdout 与 stderr 的行
type appChild struct {
	t   *testing.T
	dir string
	cmd *exec.Cmd

	mu    sync.Mutex
	lines []string
	// notify 在每来一行时关闭并换新，等待方据此醒来重新检查
	notify chan struct{}
	// exited 在进程退出、输出读完之后关闭；waitErr 为 Wait 的结果
	exited  chan struct{}
	waitErr error

	// signalled 为已经发过 SIGTERM；discarded 为这个子进程只是重试前的一次（监听端口被占），不检查退出状态
	signalled bool
	discarded bool
	stopOnce  sync.Once
}

// appChildOutput 把子进程的一路输出按行收进 appChild
type appChildOutput struct {
	child   *appChild
	partial []byte
}

func (output *appChildOutput) Write(data []byte) (int, error) {
	child := output.child
	child.mu.Lock()
	defer child.mu.Unlock()
	output.partial = append(output.partial, data...)
	for {
		end := bytes.IndexByte(output.partial, '\n')
		if end < 0 {
			break
		}
		child.lines = append(child.lines, string(output.partial[:end]))
		output.partial = output.partial[end+1:]
	}
	close(child.notify)
	child.notify = make(chan struct{})
	return len(data), nil
}

// flush 把最后不带换行的半行收进来（进程退出之后）
func (output *appChildOutput) flush() {
	child := output.child
	child.mu.Lock()
	defer child.mu.Unlock()
	if len(output.partial) > 0 {
		child.lines = append(child.lines, string(output.partial))
		output.partial = nil
	}
}

// appChildEnv 返回子进程的环境：去掉配置键（进程环境变量优先于 .env）与子进程开关、竞态检测、退出等待的已有设置，再加上 extra
func appChildEnv(nonce string, extra []string) []string {
	drop := map[string]bool{appChildRunEnv: true, appChildNonceEnv: true, "GORACE": true, "SHUTDOWN_GRACE": true}
	for _, key := range clusterOffConfigKeys {
		drop[key] = true
	}
	var env []string
	for _, entry := range os.Environ() {
		if key, _, _ := strings.Cut(entry, "="); !drop[key] {
			env = append(env, entry)
		}
	}
	env = append(env, appChildRunEnv+"="+nonce, appChildNonceEnv+"="+nonce, "GORACE=halt_on_error=1", "SHUTDOWN_GRACE=2s")
	return append(env, extra...)
}

// startAppChild 在 dir 里把测试二进制当作程序启动（-open-ui=false），env 为另加的环境变量。每次一个新的随机 nonce；测试结束时发 SIGTERM、
// 有期限地等它退出（超时强制结束），输出里有 DATA RACE 或收到 SIGTERM 后非 0 退出（66 为竞态检测）时测试失败
func startAppChild(t *testing.T, dir string, env []string) *appChild {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, appChildNonceLength/2)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	child := &appChild{t: t, dir: dir, notify: make(chan struct{}), exited: make(chan struct{})}
	stdout, stderr := &appChildOutput{child: child}, &appChildOutput{child: child}
	child.cmd = exec.Command(executable, "-open-ui=false")
	child.cmd.Dir = dir
	child.cmd.Env = appChildEnv(hex.EncodeToString(raw), env)
	child.cmd.Stdout, child.cmd.Stderr = stdout, stderr
	if err := child.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		err := child.cmd.Wait()
		stdout.flush()
		stderr.flush()
		child.mu.Lock()
		child.waitErr = err
		child.mu.Unlock()
		close(child.exited)
	}()
	t.Cleanup(func() { child.stop() })
	return child
}

// output 返回到目前为止的全部输出行
func (child *appChild) output() []string {
	child.mu.Lock()
	defer child.mu.Unlock()
	return slices.Clone(child.lines)
}

// waitFor 等到输出满足 condition（每来一行检查一次），期限 appChildDeadline；进程退出后再检查一次就返回
func (child *appChild) waitFor(condition func(lines []string) bool) bool {
	deadline := time.NewTimer(appChildDeadline)
	defer deadline.Stop()
	for {
		child.mu.Lock()
		met := condition(child.lines)
		notify := child.notify
		child.mu.Unlock()
		if met {
			return true
		}
		select {
		case <-notify:
		case <-child.exited:
			child.mu.Lock()
			defer child.mu.Unlock()
			return condition(child.lines)
		case <-deadline.C:
			return false
		}
	}
}

// waitLine 等到输出里出现包含 fragment 的一行
func (child *appChild) waitLine(fragment string) bool {
	return child.waitFor(func(lines []string) bool { return appChildLineIndex(lines, fragment) >= 0 })
}

// appChildLineIndex 返回第一行包含 fragment 的下标，没有时为 -1
func appChildLineIndex(lines []string, fragment string) int {
	return slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, fragment) })
}

// stop 结束子进程（只做一次）：还在运行时发 SIGTERM，期限内没有退出时强制结束；之后检查输出与退出状态
func (child *appChild) stop() {
	child.stopOnce.Do(func() {
		t := child.t
		select {
		case <-child.exited:
		default:
			child.mu.Lock()
			child.signalled = true
			child.mu.Unlock()
			_ = child.cmd.Process.Signal(syscall.SIGTERM)
			timer := time.NewTimer(appChildDeadline)
			defer timer.Stop()
			select {
			case <-child.exited:
			case <-timer.C:
				_ = child.cmd.Process.Kill()
				<-child.exited
				t.Errorf("子进程收到 SIGTERM 后 %s 内没有退出，已强制结束", appChildDeadline)
			}
		}
		child.mu.Lock()
		defer child.mu.Unlock()
		if appChildLineIndex(child.lines, "DATA RACE") >= 0 {
			t.Errorf("子进程检测到数据竞争：\n%s", strings.Join(child.lines, "\n"))
		}
		if child.discarded {
			return
		}
		if !child.signalled {
			t.Errorf("子进程没等 SIGTERM 就退出了（%v）：\n%s", child.waitErr, strings.Join(child.lines, "\n"))
		} else if child.waitErr != nil {
			t.Errorf("子进程收到 SIGTERM 后非 0 退出（%v；66 为竞态检测）：\n%s", child.waitErr, strings.Join(child.lines, "\n"))
		}
	})
}

// freeLoopbackPort 返回此刻空闲的本机端口（绑定 127.0.0.1:0 后立即关闭）
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// appChildResponse 为一次 HTTP 请求的状态码、响应头（去掉 Date）与正文
type appChildResponse struct {
	status int
	header http.Header
	body   string
}

// appChildRequest 向子进程的管理监听发一次请求；token 不为空时带管理令牌
func appChildRequest(t *testing.T, client *http.Client, base, method, path, token, body string) appChildResponse {
	t.Helper()
	request, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("X-Admin-Token", token)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	header := response.Header.Clone()
	header.Del("Date")
	return appChildResponse{status: response.StatusCode, header: header, body: string(data)}
}

// writeOffChildFixture 在当前工作目录写集群模式关闭的 .env（没有 CLUSTER_MODE、AUTO_START=true、Go 后端、监听 127.0.0.1:port；
// invalidBodyLog 为真时 REQUEST_BODY_LOG 写成无效值）与两个手动停用的账户
func writeOffChildFixture(t *testing.T, port int, invalidBodyLog bool) {
	t.Helper()
	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = "child-api-key"
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = true
	cfg.ListenAddr = "127.0.0.1:" + strconv.Itoa(port)
	if err := cfg.Save(".env"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(".env")
	if err != nil || bytes.Contains(data, []byte("CLUSTER_")) || !bytes.Contains(data, []byte("\nREQUEST_BODY_LOG=false\n")) {
		t.Fatalf("测试前提：.env 里没有 CLUSTER_MODE、有 REQUEST_BODY_LOG=false（%v）", err)
	}
	if invalidBodyLog {
		data = bytes.Replace(data, []byte("\nREQUEST_BODY_LOG=false\n"), []byte("\nREQUEST_BODY_LOG=maybe\n"), 1)
		if err := os.WriteFile(".env", data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ids := []string{"a@example.com", "b@example.com"}
	for _, id := range ids {
		if _, err := os.Stat(filepath.Join("auth", id)); errors.Is(err, os.ErrNotExist) {
			writeClusterOffAccount(t, id)
		}
	}
	writeBootDisableNotes(t, ids)
}

// startOffChild 在 dir（当前工作目录）写 writeOffChildFixture 的配置并启动子进程，等到管理服务就绪；端口在关闭与子进程监听之间被别的
// 程序占了时换一个端口重试一次。返回子进程与它监听的端口
func startOffChild(t *testing.T, dir string, invalidBodyLog bool) (*appChild, int) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		port := freeLoopbackPort(t)
		writeOffChildFixture(t, port, invalidBodyLog)
		child := startAppChild(t, dir, nil)
		if child.waitLine(fmt.Sprintf("管理服务就绪 | 地址=http://127.0.0.1:%d", port)) {
			return child, port
		}
		if appChildLineIndex(child.output(), fmt.Sprintf("监听 127.0.0.1:%d", port)) >= 0 && attempt == 1 {
			child.discarded = true
			child.stop()
			continue
		}
		t.Fatalf("子进程 %s 内没有就绪：\n%s", appChildDeadline, strings.Join(child.output(), "\n"))
	}
}

// TestOffModeChildProcess 集群模式关闭时真实的 Run → runCommand → runServer（子进程，AUTO_START=true、两个停用的账户）：
// 第一次“自动启动未成功 | 没有可用账户”之前只装配一次（运行时装配 | 1/3），自动启动直接启动这个初始实例；整个输出没有“集群”、
// 没有联系上游、没有数据竞争；没有 runtime/cluster；多服务器的管理接口与没有注册的 /api/ 路径、节点内部接口与没有注册的页面路径逐字节相同；
// 登录地址那一行恰有一行、与 C2 相同（带 .admin-token 里的令牌，不是节点模式的 L54；C3 规格 §0.10 第 5 项）
func TestOffModeChildProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：跳过子进程测试")
	}
	clearBootConfigEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	child, port := startOffChild(t, dir, false)
	const autoStartFailed = "自动启动未成功 | 没有可用账户"
	if !child.waitLine(autoStartFailed) {
		t.Fatalf("子进程 %s 内没有写“%s”：\n%s", appChildDeadline, autoStartFailed, strings.Join(child.output(), "\n"))
	}

	token, err := os.ReadFile(filepath.Join(dir, adminTokenFileName))
	if err != nil {
		t.Fatal(err)
	}
	adminToken := strings.TrimSpace(string(token))
	client := &http.Client{Timeout: 10 * time.Second}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	unregistered := appChildRequest(t, client, base, http.MethodGet, "/api/cluster-unregistered", adminToken, "")
	if unregistered.status != http.StatusNotFound {
		t.Fatalf("测试前提：没有注册的 /api/ 路径应为 404，实际 %d %q", unregistered.status, unregistered.body)
	}
	for _, request := range [][2]string{{http.MethodGet, "/api/cluster/summary"}, {http.MethodPut, "/api/cluster/settings"}} {
		body := ""
		if request[0] == http.MethodPut {
			body = `{"mode":"controller"}`
		}
		got := appChildRequest(t, client, base, request[0], request[1], adminToken, body)
		if got.status != unregistered.status || !reflect.DeepEqual(got.header, unregistered.header) || got.body != unregistered.body {
			t.Fatalf("%s %s 应与没有注册的路径相同：%d %v %q，期望 %d %v %q", request[0], request[1], got.status, got.header, got.body,
				unregistered.status, unregistered.header, unregistered.body)
		}
	}
	page := appChildRequest(t, client, base, http.MethodGet, "/internal/unregistered", "", "")
	if page.status != http.StatusUnauthorized {
		t.Fatalf("测试前提：没有令牌的页面路径应为管理页的 401，实际 %d", page.status)
	}
	if internal := appChildRequest(t, client, base, http.MethodGet, "/internal/cluster/v1/status", "", ""); internal.status != page.status ||
		!reflect.DeepEqual(internal.header, page.header) || internal.body != page.body {
		t.Fatalf("节点内部接口应与没有注册的页面路径相同：%d %v", internal.status, internal.header)
	}
	client.CloseIdleConnections()

	child.stop()
	lines := child.output()
	login := "管理页面登录地址（打开一次后浏览器记住登录；令牌保存在 .admin-token）| " + base + "/?admin_token=" + adminToken
	if logins := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return !strings.Contains(line, "管理页面登录地址") }); len(logins) != 1 ||
		!strings.Contains(logins[0], login) {
		t.Fatalf("应恰有一行 C2 的登录地址（带令牌）：%q", logins)
	}
	failedAt := appChildLineIndex(lines, autoStartFailed)
	before := lines[:failedAt]
	assemblies := 0
	for _, line := range before {
		if strings.Contains(line, "运行时装配 | 1/3") {
			assemblies++
		}
	}
	if assemblies != 1 || appChildLineIndex(before, "自动启动生成服务 | AUTO_START=true") < 0 ||
		!strings.Contains(lines[failedAt], "自动启动未成功 | 没有可用账户 | 稍后自动重试") {
		t.Fatalf("自动启动应直接启动初始实例（装配 %d 次）：\n%s", assemblies, strings.Join(lines, "\n"))
	}
	for _, fragment := range []string{"集群", appChildUpstreamMarker, "DATA RACE"} {
		if index := appChildLineIndex(lines, fragment); index >= 0 {
			t.Fatalf("输出里不应有 %q：%s", fragment, lines[index])
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "runtime", "cluster")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("集群模式关闭时不应有 runtime/cluster：%v", err)
	}
}

// TestOffModeChildProcessFormerController 集群模式关闭、runtime/cluster/state.json 还在而主控开着（权限 0644）：真实的 runCommand
// 在无效配置项的 WARN 之后、管理监听启动之前写一行 L25（输出里只有这一行带“集群”），state.json 的内容、权限与修改时刻不变，
// runtime/cluster 里不多任何文件
func TestOffModeChildProcessFormerController(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：跳过子进程测试")
	}
	clearBootConfigEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	clusterDir := filepath.Join(dir, "runtime", "cluster")
	writeClusterModeStateFile(t, clusterDir, "null")
	state := filepath.Join(clusterDir, "state.json")
	if err := os.Chmod(state, 0o644); err != nil {
		t.Fatal(err)
	}
	old := clusterModeTestTime.Add(-24 * time.Hour)
	for _, path := range []string{state, clusterDir} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	content, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	before := clusterModeTree(t, clusterDir)
	child, _ := startOffChild(t, dir, true)
	child.stop()
	lines := child.output()
	invalidAt := appChildLineIndex(lines, "配置项取值无效，已按默认值启动 | 键=REQUEST_BODY_LOG")
	formerAt := appChildLineIndex(lines, "集群：这台曾以主控模式运行，现按单机运行 | 主控="+clusterModeTestControllerID)
	listenAt := appChildLineIndex(lines, "管理监听启动")
	if invalidAt < 0 || formerAt < invalidAt || listenAt < formerAt || !strings.Contains(lines[formerAt], `"level":"WARN"`) {
		t.Fatalf("L25 应在无效配置项之后、管理监听启动之前写一行 WARN（%d/%d/%d）：\n%s", invalidAt, formerAt, listenAt, strings.Join(lines, "\n"))
	}
	clusterLines := 0
	for _, line := range lines {
		if strings.Contains(line, "集群") {
			clusterLines++
		}
	}
	if clusterLines != 1 {
		t.Fatalf("输出里应只有一行带“集群”，实际 %d 行：\n%s", clusterLines, strings.Join(lines, "\n"))
	}
	if after := clusterModeTree(t, clusterDir); !slices.Equal(before, after) {
		t.Fatalf("集群模式关闭时不应改动 runtime/cluster：\n之前 %v\n之后 %v", before, after)
	}
	if data, err := os.ReadFile(state); err != nil || !bytes.Equal(data, content) {
		t.Fatalf("state.json 的内容不应改变（%v）", err)
	}
}

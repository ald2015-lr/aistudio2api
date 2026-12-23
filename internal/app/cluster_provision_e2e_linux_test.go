package app

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控装一台真的节点的端到端测试（C3 规格第 10 节）：主控为测试进程里的管理器，经 127.0.0.1 的 HTTP 调它的管理接口；节点为装机流程自己
// 装上、起来的子进程，程序是测试二进制本身（见 main_test.go 的 runAppMode）。中间都是生产代码：装机的后 11 步、程序包、SSH 连接、真的
// 分发器（ctlscript/cluster-ctl.sh 的副本加临时的 cluster-ctl.conf）、节点内部接口、设置同步、查看节点、重启与删除。换掉的只有：
//   - sshd 换成进程内的 sshtest（127.0.0.1，aistudio 用户只认主控密钥，转发只放行节点端口）；
//   - start.sh 换成桩（e2eStartStub）：不碰 crontab，起的节点带着当作程序运行的环境变量；
//   - 装机的前 5 步（要 root）不跑：预先登记成已经完成，主控停在第 6 步时退出（cluster_provision_linux_test.go 测那 5 步）。
//
// 只连 127.0.0.1，不联网；所有文件都在测试的临时目录里（两边的 HOME 与 TMPDIR 也换成临时目录），不碰本机的 ~/.ssh、crontab 与 /etc。等待都是
// 有期限的轮询，不断言墙钟时长，用时只写进测试日志

const (
	// e2eNodeID 为端到端测试的节点 ID
	e2eNodeID = "n-0a1b2c3d"
	// e2eInstallDeadline 为等装机、重启与删除结束的期限：要写几份一百多 MiB 的程序，机器忙时比起一个子进程慢得多
	e2eInstallDeadline = 5 * time.Minute
	// e2eCapacity 为节点的容量覆盖值：按公式算的随测试机器变，太小时节点行会有 capacity_too_small 告警。减 4 之后与主控自己的峰值之和
	// （默认 10+5+5=20）不同，节点的 .env 没有按容量缩放时看得出来
	e2eCapacity = 30
	// e2eSecretPiece 为找秘密时另外找的每一段的长度（见 secretForms）
	e2eSecretPiece = 16
)

// e2eStartStub 为程序包里的 start.sh 桩（装到节点的安装目录，分发器以 cron 那样的环境在自己的会话里跑它）：
//   - start：LANG、LC_ALL、TZ 自己的环境里没有的从 run/watchdog.conf 补（start.sh 的 launch_env_plan 的规则：分发器的环境漏进来时，
//     子进程里就能看出来），再以当作程序运行的环境变量在新的会话里起 ./aistudio2api -open-ui=false，输出追加到 logs/child.log；进程号
//     写进 run/aistudio2api.pid 与安装目录外的 child.pids，等到进程换成节点程序再返回。TMPDIR 指到安装目录外的 tmp/，写进系统临时目录的也
//     找得到。与真的 start.sh 不同，从不印登录地址（那一行带着节点的管理令牌，分发器把它原样留在 run/ctl-<命令>.log，见 development.md）；
//   - stop：发 TERM，等它退出（60 秒还在时强杀并失败），之后把 logs/child.log 复制到安装目录外（wipe 会删掉 logs/）；
//   - restart 为 stop 加 start；enable、disable 只记下命令。
//
// 每次调用都把命令追加到 start.calls
const e2eStartStub = `#!/bin/bash
set -u
keep='@KEEP@'
nonce='@NONCE@'
printf '%s\n' "${1-}" >>"$keep/start.calls"

# 进程还在、不是僵尸（节点的父进程已经退出，由 1 号进程回收，回收之前是僵尸）
running() {
	local state
	state="$(ps -p "$1" -o stat= 2>/dev/null)" || return 1
	[[ -n "$state" && "${state# }" != Z* ]]
}

start_node() {
	local key value pid i
	mkdir -p run logs
	for key in LANG LC_ALL TZ; do
		if [[ -n "${!key-}" || ! -f run/watchdog.conf ]]; then continue; fi
		value="$(sed -n "s/^$key=//p" run/watchdog.conf | tail -n 1)"
		if [[ -n "$value" ]]; then export "$key=$value"; fi
	done
	export AISTUDIO2API_TEST_RUN_APP="$nonce" AISTUDIO2API_TEST_RUN_APP_NONCE="$nonce" SHUTDOWN_GRACE=2s
	export TMPDIR="$keep/tmp" AISTUDIO2API_TEST_PARENT_PIPE="$keep/parent.pipe" GORACE="halt_on_error=1 log_path=$keep/race"
	setsid ./aistudio2api -open-ui=false >>logs/child.log 2>&1 </dev/null &
	pid=$!
	printf '%s\n' "$pid" >>"$keep/child.pids"
	printf '%s\n' "$pid" >run/aistudio2api.pid
	for ((i = 0; i < 1200; i++)); do
		if [[ "$(readlink "/proc/$pid/exe" 2>/dev/null)" == "$(pwd -P)/aistudio2api" ]]; then return 0; fi
		running "$pid" || break
		sleep 0.05
	done
	echo '节点程序没有起来（测试的桩）'
	return 1
}

stop_node() {
	local pid i code=0
	[[ -f run/aistudio2api.pid ]] || return 0
	pid="$(<run/aistudio2api.pid)"
	kill -TERM "$pid" 2>/dev/null || true
	for ((i = 0; i < 1200; i++)); do
		running "$pid" || break
		sleep 0.05
	done
	if running "$pid"; then
		kill -KILL "$pid"
		echo '节点程序收到 TERM 之后 60 秒没有退出（测试的桩）'
		code=1
	fi
	rm -f run/aistudio2api.pid
	cp logs/child.log "$keep/child.log"
	return "$code"
}

case "${1-}" in
start) start_node ;;
stop) stop_node ;;
restart) stop_node && start_node ;;
enable | disable) ;;
*) exit 2 ;;
esac
`

// stubNode 为经分发器与 start.sh 桩起的节点（见 startNodeViaStub）
type stubNode struct {
	t *testing.T
	// install 为安装目录（分发器 conf 的 INSTALL_DIR）；keep 为安装目录外的临时目录：start.calls、child.pids、child.log 的副本、竞态检测的
	// 输出 race.<pid>、管道 parent.pipe 与节点一侧的 TMPDIR（tmp/）；ctl 为分发器的副本；bundle 为程序包的来源目录（start.sh 桩与 .env.example）
	install, keep, ctl, bundle string
	port                       int
	nonce                      string

	mu sync.Mutex
	// verbs 为分发器收到的命令（按顺序，整条命令行）；gate 不为 nil 时 restart 命令开始之前等它关闭
	verbs []string
	gate  chan struct{}
	// running 数还在跑的分发器
	running sync.WaitGroup
}

// startNodeViaStub 准备一台由 start.sh 桩起停的节点（还没有启动：装机的 start 一步经分发器启动它）。子进程自成一个会话，不是测试进程的
// 子进程，startAppChild 的那一套（读管道、等退出状态）用不上，它的生命周期为：
//   - start.sh 桩起停它，进程号记在 child.pids；
//   - 测试结束时（失败、中途退出也一样）强杀 child.pids 里每个进程的进程组，以及环境里带着这次随机串或工作目录在安装目录里的进程，断言
//     都没了、竞态检测没有输出；
//   - 测试进程没有机会清理就没了时（强杀、go test 超时），子进程从 parent.pipe 读到文件末尾、自己退出。
func startNodeViaStub(t *testing.T) *stubNode {
	t.Helper()
	sshtest.RequireBash(t, false)
	for _, tool := range []string{"python3", "curl", "setsid", "sha256sum", "ps", "pgrep", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("没有 %s（分发器与 start.sh 桩要用），跳过", tool)
		}
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !provisionPathPattern.MatchString(base) {
		t.Skip("临时目录的路径含分发器 INSTALL_DIR 不允许的字符，跳过")
	}
	node := &stubNode{t: t, install: filepath.Join(base, "node"), keep: filepath.Join(base, "keep"), bundle: filepath.Join(base, "bundle"),
		ctl: filepath.Join(base, "ctl", "cluster-ctl"), port: freeLoopbackPort(t), nonce: randomHexForTest(t, appChildNonceLength/2)}
	for dir, mode := range map[string]os.FileMode{node.install: 0o750, filepath.Join(node.keep, "tmp"): 0o700, node.bundle: 0o755} {
		if err := os.MkdirAll(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	writeProvisionFile(t, node.ctl, string(fleet.DispatcherScript), 0o755)
	writeProvisionFile(t, filepath.Join(node.bundle, "start.sh"),
		strings.NewReplacer("@KEEP@", node.keep, "@NONCE@", node.nonce).Replace(e2eStartStub), 0o755)
	writeProvisionFile(t, filepath.Join(node.bundle, ".env.example"), "# 示例\n", 0o644)
	path := filepath.Join(node.keep, "parent.pipe")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// 读写方式打开命名管道不会等另一端；这一份写端开到测试进程结束
	pipe, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		node.kill()
		_ = pipe.Close()
	})
	return node
}

// writeConf 写分发器副本的 cluster-ctl.conf（主控 ID 在写好 state.json 之后才知道）：节点用户为当前用户，与真的节点一样没有
// TEST_PATH_PREFIX
func (node *stubNode) writeConf(controllerID string) {
	node.t.Helper()
	me, err := user.Current()
	if err != nil {
		node.t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`).MatchString(me.Username) {
		node.t.Skip("当前用户名不合分发器 NODE_USER 的规则，跳过")
	}
	writeProvisionFile(node.t, filepath.Join(filepath.Dir(node.ctl), "cluster-ctl.conf"),
		fmt.Sprintf("CTL_VERSION=1\nINSTALL_DIR=%s\nNODE_PORT=%d\nCONTROLLER_ID=%s\nNODE_USER=%s\nAUTHORIZED_KEYS=%s\n",
			node.install, node.port, controllerID, me.Username, node.authorizedKeys()), 0o644)
}

// authorizedKeys 返回节点用户的 authorized_keys
func (node *stubNode) authorizedKeys() string {
	return filepath.Join(node.install, ".ssh", "authorized_keys")
}

// dispatch 为主控密钥的强制命令：记下命令后跑分发器的副本。会话的环境与真的 sshd 给的一样带着客户端与 PAM 可以设的语言变量（LANG、LC_ALL
// 都是与主控不同的值）：漏进 start.sh 时节点的语言就不对了
func (node *stubNode) dispatch(session *sshtest.Session, original string) int {
	node.running.Add(1)
	defer node.running.Done()
	node.mu.Lock()
	node.verbs = append(node.verbs, original)
	gate := node.gate
	node.mu.Unlock()
	if gate != nil && original == string(fleet.VerbRestart) {
		<-gate
	}
	ctx, cancel := context.WithTimeout(context.Background(), e2eInstallDeadline)
	defer cancel()
	return runDispatcherCopy(ctx, session, node.ctl, node.install, original, "PATH=/usr/bin:/bin", "HOME="+node.install,
		"TMPDIR="+filepath.Join(node.keep, "tmp"), "LANG=en_US.UTF-8", "LC_ALL=C")
}

// holdRestart 让 restart 命令开始之前等着，返回放行的函数（可以重复调用；测试结束时一定放行）
func (node *stubNode) holdRestart() func() {
	gate := make(chan struct{})
	node.mu.Lock()
	node.gate = gate
	node.mu.Unlock()
	release := sync.OnceFunc(func() {
		node.mu.Lock()
		node.gate = nil
		node.mu.Unlock()
		close(gate)
	})
	node.t.Cleanup(release)
	return release
}

// commands 返回从第 from 条起分发器收到的命令（连续的 status 合成一条：start 之后查几次不定）
func (node *stubNode) commands(from int) []string {
	node.mu.Lock()
	defer node.mu.Unlock()
	return collapseStatus(slices.Clone(node.verbs[from:]))
}

// commandCount 返回分发器到此刻收到的命令数
func (node *stubNode) commandCount() int {
	node.mu.Lock()
	defer node.mu.Unlock()
	return len(node.verbs)
}

// pid 返回节点进程的进程号（run/aistudio2api.pid）
func (node *stubNode) pid() int {
	node.t.Helper()
	data, err := os.ReadFile(filepath.Join(node.install, "run", "aistudio2api.pid"))
	if err != nil {
		node.t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		node.t.Fatalf("节点的 pid 文件不对：%q", data)
	}
	return pid
}

// environ 返回进程 pid 启动时的环境变量
func (node *stubNode) environ(pid int) map[string]string {
	node.t.Helper()
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		node.t.Fatal(err)
	}
	values := make(map[string]string)
	for entry := range strings.SplitSeq(string(data), "\x00") {
		if key, value, ok := strings.Cut(entry, "="); ok {
			values[key] = value
		}
	}
	return values
}

// output 返回节点到此刻为止的输出（两次启动的都在里面）；安装目录里的已经被 wipe 删掉时读 stop 时留下的副本
func (node *stubNode) output() string {
	for _, path := range []string{filepath.Join(node.install, "logs", "child.log"), filepath.Join(node.keep, "child.log")} {
		if data, err := os.ReadFile(path); err == nil {
			return string(data)
		}
	}
	return ""
}

// processes 返回属于这台节点的进程：环境里带着这次的随机串，或工作目录在安装目录里（分发器、start.sh 桩与它们的子进程）；不含僵尸
// （读不出环境与工作目录）
func (node *stubNode) processes() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		node.t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		environ, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
		cwd, _ := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd"))
		if bytes.Contains(environ, []byte(node.nonce)) || cwd == node.install || strings.HasPrefix(cwd, node.install+"/") {
			pids = append(pids, pid)
		}
	}
	return pids
}

// kill 为测试结束时的清理：强杀 child.pids 里每个进程的进程组（子进程自成一个会话，进程组号就是进程号；已经不属于这台节点的进程号不动）
// 与其余属于这台节点的进程，直到一个也没有；再断言竞态检测没有输出
func (node *stubNode) kill() {
	t := node.t
	data, _ := os.ReadFile(filepath.Join(node.keep, "child.pids"))
	recorded := strings.Fields(string(data))
	var left []int
	gone := waitUntil(appChildDeadline, func() bool {
		left = node.processes()
		for _, pid := range left {
			if slices.Contains(recorded, strconv.Itoa(pid)) {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		return len(left) == 0
	})
	if !gone {
		t.Errorf("强杀之后节点的进程还在：%v", left)
	}
	node.running.Wait()
	reports, _ := filepath.Glob(filepath.Join(node.keep, "race.*"))
	for _, path := range reports {
		report, _ := os.ReadFile(path)
		t.Errorf("节点检测到数据竞争：\n%s", report)
	}
}

// eventLog 为一条管理事件流读到的内容（逐行）
type eventLog struct {
	mu    sync.Mutex
	lines []string
	// done 在事件流结束时关闭
	done chan struct{}
}

// text 返回读到的全部内容
func (log *eventLog) text() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return strings.Join(log.lines, "\n")
}

// provisionE2E 为端到端测试的主控一侧：进程内的管理器、它的 HTTP 服务与到节点的 SSH 服务器
type provisionE2E struct {
	*controllerTestEnv
	t      *testing.T
	f      *clusterFleet
	node   *stubNode
	ssh    *sshtest.Server
	base   string
	client *http.Client
	// home、tmp 为主控的 HOME 与 TMPDIR（tmp 里的 console.log 为主控写到控制台的，见 captureConsole）
	home, tmp string
	// otherKey 为 authorized_keys 里另一把密钥的那一行（删除节点时要留着）
	otherKey string

	mu sync.Mutex
	// answers 为管理接口回答过的响应头与正文；streams 为读过的事件流
	answers []string
	streams []*eventLog
}

// newProvisionE2E 准备节点，写主控停在第 6 步（bundle）时退出的样子（要 root 的 5 步已经做完：主控密钥在节点的 authorized_keys 里、主机
// 密钥钉在 known_hosts、节点的令牌与 API Key 已经生成），再启动主控
func newProvisionE2E(t *testing.T) *provisionE2E {
	t.Helper()
	// t.TempDir 的上级目录在第一次调用时就定了，之后换 TMPDIR 不影响它
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	captureConsole(t, filepath.Join(tmp, "console.log"))
	t.Setenv("LANG", "zh_CN.UTF-8")
	t.Setenv("TZ", "Asia/Shanghai")
	t.Setenv("LC_ALL", "")
	os.Unsetenv("LC_ALL")
	node := startNodeViaStub(t)
	e := &provisionE2E{t: t, node: node, client: &http.Client{Timeout: 2 * appChildDeadline}, home: home, tmp: tmp}
	e.ssh = sshtest.Start(t, sshtest.Options{Users: map[string]sshtest.User{fleet.DefaultNodeUser: {}}, Forced: node.dispatch,
		ForwardTarget: "127.0.0.1:" + strconv.Itoa(node.port)})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e.controllerTestEnv = newControllerTestEnv(t, controllerTestOptions{
		pool:   &config.ProxyPool{},
		before: e.seed,
		fleet: func(f *clusterFleet) {
			e.f = f
			f.allowLocalTargets = true
			f.bundleSource = &fleet.BundleSource{Dir: node.bundle, Binary: executable}
			f.bundleOptions = &fleet.BundleOptions{GzipLevel: gzip.NoCompression}
			f.pollInterval = 200 * time.Millisecond
		},
	})
	server := httptest.NewServer(e.handler)
	t.Cleanup(server.Close)
	t.Cleanup(e.client.CloseIdleConnections)
	e.base = server.URL
	return e
}

// captureConsole 把测试进程写到控制台的（log 与 slog 的默认输出、os.Stdout、os.Stderr）写进 path（0600），测试结束时换回来；测试失败时把它写进
// 测试日志。主控是测试进程里的管理器，这样它写到控制台的也按文件查秘密（secretFiles）。testing 自己的输出（启动时就拿着原来的 os.Stdout）与
// 崩溃、竞态检测的报告（直接写 2 号描述符）不受影响
func captureConsole(t *testing.T, path string) {
	t.Helper()
	console, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, logger, logged, flags := os.Stdout, os.Stderr, slog.Default(), log.Writer(), log.Flags()
	os.Stdout, os.Stderr = console, console
	// 换 slog 的默认输出时 log 的跟着换；换回来时不会，要另外换
	slog.SetDefault(slog.New(slog.NewTextHandler(console, nil)))
	t.Cleanup(func() {
		os.Stdout, os.Stderr = stdout, stderr
		slog.SetDefault(logger)
		log.SetOutput(logged)
		log.SetFlags(flags)
		_ = console.Close()
		if t.Failed() {
			data, _ := os.ReadFile(path)
			t.Logf("主控写到控制台的：\n%s", data)
		}
	})
}

// TestCaptureConsole 换走控制台期间，直接写的、经 log 与 slog 写的都进文件（0600）；测试结束时全部换回来
func TestCaptureConsole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	stdout, stderr, logger, logged, flags := os.Stdout, os.Stderr, slog.Default(), log.Writer(), log.Flags()
	t.Run("换走", func(t *testing.T) {
		captureConsole(t, path)
		fmt.Println("经 os.Stdout")
		fmt.Fprintln(os.Stderr, "经 os.Stderr")
		log.Print("经 log")
		slog.Info("经 slog")
	})
	if os.Stdout != stdout || os.Stderr != stderr || slog.Default() != logger || log.Writer() != logged || log.Flags() != flags {
		t.Fatal("测试结束之后控制台没有全部换回来")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"经 os.Stdout", "经 os.Stderr", "经 log", "经 slog"} {
		if !strings.Contains(string(data), text) {
			t.Fatalf("文件里没有%s写的：%q", text, data)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("文件权限应为 0600：%v %v", info, err)
	}
}

// seed 写主控启动之前的文件（见 newProvisionE2E；dir 为 runtime/cluster）
func (e *provisionE2E) seed(t *testing.T, dir string) {
	t.Helper()
	state := fleetTestState(t, dir)
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	key, _, _, err := fleet.LoadControllerKey(filepath.Join(dir, clusterSecretsDir), state.ControllerID, true)
	if err != nil {
		t.Fatal(err)
	}
	e.node.writeConf(state.ControllerID)
	e.ssh.SetUser(fleet.DefaultNodeUser, sshtest.User{AuthorizedKey: key.Signer.PublicKey()})
	other := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshtest.NewSigner(t, ssh.KeyAlgoED25519).PublicKey())))
	e.otherKey = other + " ops@example.com"
	writeProvisionFile(t, e.node.authorizedKeys(), fleet.RestrictedKeyLine(key, e.node.port, "127.0.0.1")+"\n"+e.otherKey+"\n", 0o600)
	if err := os.Chmod(filepath.Dir(e.node.authorizedKeys()), 0o700); err != nil {
		t.Fatal(err)
	}

	hostKey := e.ssh.HostKeys()[0]
	if err := fleet.OpenKnownHosts(filepath.Join(dir, clusterKnownHostsFile)).Pin(e.ssh.Addr, hostKey); err != nil {
		t.Fatal(err)
	}
	secrets, err := cluster.NewNodeSecrets(randomHexForTest(t, 32), randomHexForTest(t, 32), "").EncodeFile()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{clusterSecretsDir, filepath.Join(clusterSecretsDir, clusterNodeSecretsDir)} {
		if _, err := cluster.EnsureDir(filepath.Join(dir, path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := cluster.WriteFileAtomic(filepath.Join(dir, clusterSecretsDir, clusterNodeSecretsDir, e2eNodeID+".json"), secrets); err != nil {
		t.Fatal(err)
	}
	_, port, _ := strings.Cut(e.ssh.Addr, ":")
	sshPort, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	record := cluster.NodeRecord{
		Name: "n1", Host: "127.0.0.1", SSHPort: sshPort, LoginUser: "root", InstallDir: clusterDefaultInstallDir, NodePort: e.node.port,
		KeyType: hostKey.Type(), Fingerprint: ssh.FingerprintSHA256(hostKey), FingerprintVerified: true, State: cluster.NodeRecordProvisioning,
		AddedAt: time.Now(), CapacityOverride: e2eCapacity, RestrictFrom: true, ControllerIP: "127.0.0.1", OS: "ubuntu 22.04", CPUs: 8,
		MemTotalMB: 32 << 10, AuthorizedKeys: ".ssh/authorized_keys", InstallDirState: "absent", RootSetupDone: true, KeyInstalled: true,
	}
	if err := state.SetNodeRecord(e2eNodeID, record); err != nil {
		t.Fatal(err)
	}
	writeFleetTestState(t, dir, state)
	progress := fleet.NewProgress()
	for index := range progress.Steps {
		if progress.Steps[index].NeedRoot {
			progress.Steps[index].State, progress.Steps[index].Started, progress.Steps[index].Finished = fleet.StepDone, time.Now(), time.Now()
		}
	}
	progress.Steps[provisionStepIndex(fleet.StepBundle)].State = fleet.StepRunning
	writeTestProgress(t, filepath.Join(dir, clusterNodesDir, e2eNodeID, clusterProvisionFile), progress)
}

// request 向主控的管理监听发一次请求（带主控的管理令牌，header 为另加的请求头），记下回答的响应头与正文
func (e *provisionE2E) request(method, path, body string, header map[string]string) appChildResponse {
	e.t.Helper()
	response := e.requestTo(e.base, clusterOffToken, method, path, body, header)
	e.record(response.header, response.body)
	return response
}

// record 记下一次回答的响应头与正文（expectSecrets 在里面找节点的秘密）
func (e *provisionE2E) record(header http.Header, body string) {
	var text strings.Builder
	_ = header.Write(&text)
	text.WriteString(body)
	e.mu.Lock()
	e.answers = append(e.answers, text.String())
	e.mu.Unlock()
}

// requestTo 向 base 发一次带管理令牌 token 的请求
func (e *provisionE2E) requestTo(base, token, method, path, body string, header map[string]string) appChildResponse {
	e.t.Helper()
	request, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	request.Header.Set("X-Admin-Token", token)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := e.client.Do(request)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return appChildResponse{status: response.StatusCode, header: response.Header.Clone(), body: string(data)}
}

// events 打开 base 的管理事件流 path 并一直读到它结束或测试结束
func (e *provisionE2E) events(base, token, path string) *eventLog {
	t := e.t
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	request.Header.Set("X-Admin-Token", token)
	response, err := (&http.Client{}).Do(request)
	if err != nil || response.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("事件流 %s：%v %v", path, response, err)
	}
	e.record(response.Header, "")
	log := &eventLog{done: make(chan struct{})}
	go func() {
		defer close(log.done)
		defer response.Body.Close()
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(nil, 64<<20)
		for scanner.Scan() {
			log.mu.Lock()
			log.lines = append(log.lines, scanner.Text())
			log.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-log.done
	})
	e.mu.Lock()
	e.streams = append(e.streams, log)
	e.mu.Unlock()
	return log
}

// detail 返回节点的详情（GET /api/cluster/nodes/{id}）；节点不在了时 ok 为假
func (e *provisionE2E) detail() (detail api.ClusterNodeDetail, ok bool) {
	e.t.Helper()
	response := e.request(http.MethodGet, "/api/cluster/nodes/"+e2eNodeID, "", nil)
	if response.status == http.StatusNotFound {
		return detail, false
	}
	if err := json.Unmarshal([]byte(response.body), &detail); err != nil || response.status != http.StatusOK {
		e.t.Fatalf("节点详情：%d %s", response.status, response.body)
	}
	return detail, true
}

// waitDetail 等节点的详情满足 condition，返回满足时的详情；等不到时测试失败，写出最后的详情与节点的输出
func (e *provisionE2E) waitDetail(what string, deadline time.Duration, condition func(api.ClusterNodeDetail) bool) api.ClusterNodeDetail {
	e.t.Helper()
	var detail api.ClusterNodeDetail
	if !waitUntil(deadline, func() bool {
		var ok bool
		detail, ok = e.detail()
		return ok && condition(detail)
	}) {
		last, _ := json.MarshalIndent(detail, "", "  ")
		e.t.Fatalf("%s：%s 内没有等到\n%s\n分发器收到的命令 %q\n节点的输出：\n%s", what, deadline, last, e.node.commands(0), e.node.output())
	}
	return detail
}

// expectLines 断言主控以 prefix 开头的运行日志恰好是 want。先等它写出来：节点详情里的结果（最近一次同步、操作结束）先记下，那一行日志由后台
// 随后才写
func (e *provisionE2E) expectLines(prefix string, want ...string) {
	e.t.Helper()
	var lines []string
	if !waitUntil(appChildDeadline, func() bool {
		lines = logsWithPrefix(e.manager.requests, prefix)
		return len(lines) >= len(want)
	}) || !slices.Equal(lines, want) {
		e.t.Fatalf("以“%s”开头的日志 %q，期望 %q", prefix, lines, want)
	}
}

// status 返回节点最近一次成功的状态查询（没有时测试失败）
func (e *provisionE2E) status() *cluster.NodeStatus {
	e.t.Helper()
	status := lookupNode(e.t, e.f, e2eNodeID).live.snapshot().Status
	if status == nil {
		e.t.Fatal("还没有节点的状态")
	}
	return status
}

// nodeEnv 返回节点 .env 的内容
func (e *provisionE2E) nodeEnv() string {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.node.install, ".env"))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(data)
}

// envLines 返回节点 .env 里这些键的值
func (e *provisionE2E) envLines(keys ...string) []string {
	e.t.Helper()
	text := e.nodeEnv()
	values := make([]string, len(keys))
	for index, key := range keys {
		_, values[index], _ = strings.Cut(envLine(text, key), "=")
	}
	return values
}

// secretFiles 在主控的工作目录、HOME、TMPDIR（含主控写到控制台的）与节点一侧的临时目录（安装目录，也就是节点的 HOME，与 TMPDIR 都在里面）里找
// 每个秘密（名称 → 写法，见 secretForms），返回含有它的文件（相对路径，前面写是哪一处，排好序），并要求这些文件都是 0600。写到别处（写死的路径）
// 的看不到。全部秘密只走一遍：里面有几份一百多 MiB 的程序与程序包
func (e *provisionE2E) secretFiles(forms map[string][]string) map[string][]string {
	t := e.t
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string][]string)
	for side, root := range map[string]string{"主控": cwd, "主控的 HOME": e.home, "主控的 TMPDIR": e.tmp, "节点": filepath.Dir(e.node.install)} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			// 主控与节点都在运行：遍历与读之间可能有临时文件改名、删除
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			for name, written := range forms {
				if !slices.ContainsFunc(written, func(form string) bool { return bytes.Contains(data, []byte(form)) }) {
					continue
				}
				found[name] = append(found[name], side+"/"+filepath.ToSlash(relative))
				if info, err := entry.Info(); err == nil && info.Mode().Perm() != 0o600 {
					t.Errorf("含%s的 %s/%s 权限为 %#o，应为 0600", name, side, filepath.ToSlash(relative), info.Mode().Perm())
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, files := range found {
		slices.Sort(files)
	}
	return found
}

// secretForms 返回要找的写法：秘密的各种写法（sentinelForms，D54）与原文从头起每 16 个字符的一段。找分段是因为只露出一部分也算泄露（密钥至多
// 显示末 4 位）：前 16 个字符、任意连续 31 个字符以上都含有其中一段。含有另一种写法的不必另找（令牌都是十六进制，几种转义写出来都与原文相同，
// 原文含有分段，带等号的 base64 含有不带的）：要在几份一百多 MiB 的文件里找，每多一种多几百毫秒
func secretForms(secret string) []string {
	all := sentinelForms(secret)
	for piece := range slices.Chunk([]byte(secret), e2eSecretPiece) {
		if len(piece) == e2eSecretPiece {
			all = append(all, string(piece))
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	var forms []string
	for _, form := range all {
		if !slices.ContainsFunc(all, func(other string) bool { return other != form && strings.Contains(form, other) }) {
			forms = append(forms, form)
		}
	}
	return forms
}

// expectSecrets 断言节点的每个秘密恰好只在 want 列出的文件里（少一处也算错：免得找法不对时什么都找不到、测试照样通过），日志、管理接口的
// 回答（响应头与正文）、事件流、审计与分发器的命令行里都没有。先问一遍服务器页一直在问的几个接口，它们的回答一起查
func (e *provisionE2E) expectSecrets(when string, secrets map[string]string, want map[string][]string) {
	t := e.t
	t.Helper()
	for _, path := range []string{"/api/cluster/nodes", "/api/cluster/settings", "/api/cluster/summary"} {
		response := e.request(http.MethodGet, path, "", nil)
		if response.status != http.StatusOK {
			t.Fatalf("%s：GET %s：%d %s", when, path, response.status, response.body)
		}
		if listed := strings.Contains(response.body, e2eNodeID); path == "/api/cluster/nodes" && listed != (want != nil) {
			t.Fatalf("%s：服务器列表里有没有这台节点：%v", when, listed)
		}
	}
	e.mu.Lock()
	seen := map[string]string{"管理接口的回答": strings.Join(e.answers, "\n")}
	for index, stream := range e.streams {
		seen["事件流 "+strconv.Itoa(index+1)] = stream.text()
	}
	e.mu.Unlock()
	seen["主控的日志"] = strings.Join(serviceLogMessages(e.manager.requests), "\n")
	seen["sshtest 收到的命令"] = strings.Join(append(e.ssh.Commands(), e.ssh.Requests()...), "\n")
	forms := make(map[string][]string, len(secrets))
	for name, secret := range secrets {
		forms[name] = secretForms(secret)
	}
	found := e.secretFiles(forms)
	for name := range secrets {
		if !slices.Equal(found[name], want[name]) {
			t.Fatalf("%s：%s在这些文件里：%q，应恰好只在：%q", when, name, found[name], want[name])
		}
		for where, text := range seen {
			if slices.ContainsFunc(forms[name], func(form string) bool { return strings.Contains(text, form) }) {
				t.Fatalf("%s：%s里有%s", when, where, name)
			}
		}
	}
	for where, text := range seen {
		if strings.Contains(text, "admin_token=") {
			t.Fatalf("%s：%s里有 admin_token=", when, where)
		}
	}
}

// expectAccountsLocal 断言主控的归属表与 want 相同、全部归主控本机（want 为空时只断言后一半），返回归属表里的账户
func (e *provisionE2E) expectAccountsLocal(want map[string]cluster.AccountRecord) map[string]cluster.AccountRecord {
	t := e.t
	t.Helper()
	records := make(map[string]cluster.AccountRecord)
	for id, record := range openControllerTables(t, e.dir).Accounts() {
		if record.Owner != cluster.OwnerLocal {
			t.Fatalf("账户 %s 归 %s，应都归主控本机", id, record.Owner)
		}
		records[id] = record
	}
	for id, record := range want {
		if got, ok := records[id]; !ok || got.Epoch != record.Epoch || got.State != record.State || !got.Updated.Equal(record.Updated) {
			t.Fatalf("账户 %s 的归属记录变了：%+v → %+v", id, record, got)
		}
	}
	if len(records) == 0 || want != nil && len(records) != len(want) {
		t.Fatalf("归属表里有 %d 个账户，原来 %d 个", len(records), len(want))
	}
	return records
}

// localAccounts 返回摘要里主控本机的账户数
func (e *provisionE2E) localAccounts() int {
	e.t.Helper()
	response := e.request(http.MethodGet, "/api/cluster/summary", "", nil)
	var summary struct {
		Mode          string `json:"mode"`
		LocalAccounts int    `json:"local_accounts"`
	}
	if err := json.Unmarshal([]byte(response.body), &summary); err != nil || summary.Mode != "controller" {
		e.t.Fatalf("摘要：%d %s", response.status, response.body)
	}
	return summary.LocalAccounts
}

// TestClusterProvisionTwoProcess 主控装一台真的节点，从重试装机到就绪、同步设置、查看节点、重启、删除（见本文件开头）：
//   - 主控启动时把停下的第 6 步标为中断；不带密码重试，第 6 到 16 步都由生产代码跑完（check-deps、proxy-check 按 WAA_BACKEND=go 与没有代理
//     跳过），没有警告，记录与派生状态都是就绪、没有告警（节点运行的程序就是下发的）；
//   - 节点：惰性、0 个账户、只监听回环地址、nice 5；启动环境的语言与时区来自主控（没有分发器会话里的 LANG 与 LC_ALL）；输出里有等待认领、
//     不带令牌的登录提示与优先级已更新，没有自动启动、没有联系上游；
//   - 主控的账户都还归本机；主控保存 REQUEST_TIMEOUT 之后节点的 .env 跟着改；查看节点的状态、设置（打码）、事件流来自节点，资料库仍是本机的；
//   - 重启：状态为重启中，进程换了、启动时刻前移，回到就绪、又下发了 nice，期间没有疑似失联；
//   - 节点的三个秘密只在各自该在的文件里；
//   - 删除：依次 stop、disable、wipe、revoke-self，节点上只剩程序文件与别的密钥，主控上的记录与秘密没了，三个秘密哪里都不再有。
//
// 装的是测试二进制本身（带竞态检测时一百多 MiB，不压缩），要跑十几秒：-short 时跳过，负载下的重复运行单独一项（load-e2e-5）
func TestClusterProvisionTwoProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：跳过两进程的装机测试")
	}
	began := time.Now()
	e := newProvisionE2E(t)
	node := e.node
	target := "/api/cluster/nodes/" + e2eNodeID
	accounts := e.expectAccountsLocal(nil)
	local := e.localAccounts()
	controllerEvents := e.events(e.base, clusterOffToken, "/api/events")

	// 第一阶段：装机
	detail, _ := e.detail()
	if detail.State != cluster.NodeStateProvisionFailed || detail.Provision.FailedStep != fleet.StepBundle || detail.Provision.NeedRoot {
		t.Fatalf("主控启动之后应停在第 6 步、重试不要密码：%s %+v", detail.State, detail.Provision.ClusterProvisionSummary)
	}
	if response := e.request(http.MethodPost, target+"/provision/retry", "{}", nil); response.status != http.StatusAccepted {
		t.Fatalf("重试装机：%d %s", response.status, response.body)
	}
	detail = e.waitDetail("装机结束", e2eInstallDeadline, func(detail api.ClusterNodeDetail) bool {
		return detail.Op != nil && detail.Op.Name == clusterOpProvision && detail.Op.State != clusterOpRunning
	})
	installed := time.Since(began)
	for index, step := range detail.Provision.Steps {
		want := fleet.StepDone
		if step.Name == fleet.StepCheckDeps || step.Name == fleet.StepProxyCheck {
			want = fleet.StepSkipped
		}
		if step.State != want || len(step.Warnings) != 0 {
			t.Fatalf("第 %d 步 %s 为 %s（%s），警告 %q，输出 %q；节点的输出：\n%s", index+1, step.Name, step.State, step.Error, step.Warnings,
				step.Output, node.output())
		}
	}
	connect := detail.Provision.Steps[provisionStepIndex(fleet.StepConnect)].Output
	if !slices.Contains(connect, "已下发浏览器优先级：nice=5") || !slices.Contains(connect, "设置与主控一致，不用同步") {
		t.Fatalf("connect 一步应下发 nice、装完的同步不用改：%q", connect)
	}
	bundles, err := filepath.Glob(filepath.Join(e.dir, clusterBundlesDir, "*.tar.gz"))
	if err != nil || len(bundles) != 1 {
		t.Fatalf("应生成一个程序包：%q %v", bundles, err)
	}
	sha := strings.TrimSuffix(filepath.Base(bundles[0]), ".tar.gz")
	if got, want := node.commands(0), []string{"install-bundle " + sha, "write-env", "write-node-json", "write-launch-env", "enable", "start",
		"status", "read-admin-token", "check-deps"}; !slices.Equal(got, want) {
		t.Fatalf("分发器收到的命令 %q，期望 %q", got, want)
	}
	record, _ := e.controller.nodeRecord(e2eNodeID)
	if record.State != cluster.NodeRecordReady || record.BinarySHA256 == "" {
		t.Fatalf("节点记录应为就绪：%+v", record)
	}

	// 第二阶段：就绪的节点
	detail = e.waitDetail("节点就绪", appChildDeadline, func(detail api.ClusterNodeDetail) bool {
		return detail.State == cluster.NodeStateReady && detail.BrowserNice != nil && *detail.BrowserNice == 5
	})
	if len(detail.Alerts) != 0 || detail.Version == nil || !detail.Version.Match || detail.Version.ControllerNewer ||
		detail.Version.SHA256 != record.BinarySHA256 || detail.LastError != "" || detail.RestartRequired || detail.Capacity != e2eCapacity {
		t.Fatalf("就绪的节点不应有告警，运行的程序应就是下发的：%+v（版本 %+v）", detail.ClusterNodeRow, detail.Version)
	}
	status := e.status()
	if status.NodeID != e2eNodeID || status.State != cluster.NodeStateInert || status.InertReason != cluster.InertUnclaimed ||
		status.Host == nil || status.Accounts == nil || status.Accounts.Total != 0 || status.BrowserNice == nil || *status.BrowserNice != 5 ||
		status.ListenLoopback == nil || !*status.ListenLoopback {
		t.Fatalf("节点的状态：%+v", status)
	}
	pid := node.pid()
	environ := node.environ(pid)
	if _, leaked := environ["LC_ALL"]; environ["LANG"] != "zh_CN.UTF-8" || environ["TZ"] != "Asia/Shanghai" || leaked ||
		environ["HOME"] != node.install {
		t.Fatalf("节点的启动环境应来自主控的 LANG、TZ：LANG=%q TZ=%q LC_ALL=%q HOME=%q", environ["LANG"], environ["TZ"], environ["LC_ALL"],
			environ["HOME"])
	}
	peaks := 0
	for _, value := range e.envLines("MAX_ACTIVE_WORKERS", "ULTRA_MAX_ACTIVE_WORKERS", "PRO_MAX_ACTIVE_WORKERS") {
		count, err := strconv.Atoi(value)
		if err != nil {
			t.Fatal(err)
		}
		peaks += count
	}
	if peaks != e2eCapacity-4 {
		t.Fatalf("节点 .env 的各号池峰值之和为 %d，应为容量 − 4 = %d", peaks, e2eCapacity-4)
	}
	e.expectAccountsLocal(accounts)
	if count := e.localAccounts(); count != local {
		t.Fatalf("主控本机的账户数 %d，装机之前 %d", count, local)
	}

	// 第三阶段：设置同步与查看节点。先等按“重新连上”同步的那一次做完：它在装机结束之后的第一次状态查询时才开始，不等的话会抢先带上下面
	// 保存的设置，保存自己的那一次（2 秒之后）就落到之后的阶段里
	e.waitDetail("装完之后的第一次自动同步", appChildDeadline, func(detail api.ClusterNodeDetail) bool {
		return detail.LastSync != nil && detail.LastSync.Reason == clusterSyncReasonReconnect && detail.LastSync.OK
	})
	installedEnv := e.nodeEnv()
	saveConfig(t, e.handler, func(value map[string]any) { value["request_timeout"] = "7m" })
	detail = e.waitDetail("主控保存之后的同步", appChildDeadline, func(detail api.ClusterNodeDetail) bool {
		return detail.LastSync.Reason == clusterSyncReasonSave
	})
	if last := detail.LastSync; !last.OK || !slices.Equal(last.Changed, []string{"request_timeout"}) || last.RestartRequired {
		t.Fatalf("应只同步 REQUEST_TIMEOUT、不用重启：%+v", last)
	}
	if want := strings.Replace(installedEnv, "\nREQUEST_TIMEOUT=5m0s\n", "\nREQUEST_TIMEOUT=7m0s\n", 1); want == installedEnv || e.nodeEnv() != want {
		t.Fatalf("节点的 .env 应只改 REQUEST_TIMEOUT 一行，改成 7m0s：%q", e.envLines("REQUEST_TIMEOUT"))
	}
	// 恰好一行 L43：没有要改的自动同步不写
	e.expectLines("集群：设置已同步到节点", clusterLogSettingsSynced(1, 0, 0))
	view := map[string]string{api.ClusterNodeHeader: e2eNodeID}
	const sandbox = "sandbox; default-src 'none'"
	var viewed, own api.AdminStatus
	if response := e.request(http.MethodGet, "/api/status", "", view); json.Unmarshal([]byte(response.body), &viewed) != nil ||
		response.status != http.StatusOK || response.header.Get("Content-Security-Policy") != sandbox || viewed.Accounts.Total != 0 {
		t.Fatalf("查看节点的状态：%d %v %s", response.status, response.header, response.body)
	}
	if response := e.request(http.MethodGet, "/api/status", "", nil); json.Unmarshal([]byte(response.body), &own) != nil ||
		own.Accounts.Total != len(clusterOffAccounts) {
		t.Fatalf("主控自己的状态：%d %s", response.status, response.body)
	}
	apiKey := e.envLines("PROXY_API_KEY")[0]
	var viewedConfig api.RuntimeConfig
	if response := e.request(http.MethodGet, "/api/config", "", view); json.Unmarshal([]byte(response.body), &viewedConfig) != nil ||
		response.status != http.StatusOK || len(apiKey) != 64 || viewedConfig.APIKey != "****"+apiKey[60:] ||
		viewedConfig.ListenAddr != "127.0.0.1:"+strconv.Itoa(node.port) || viewedConfig.RequestTimeout != "7m0s" {
		t.Fatalf("查看节点的设置：%d %s", response.status, response.body)
	}
	vault, viewedVault := e.request(http.MethodGet, "/api/vault", "", nil), e.request(http.MethodGet, "/api/vault", "", view)
	if vault.status != http.StatusOK || viewedVault.status != vault.status || viewedVault.body != vault.body ||
		viewedVault.header.Get("Content-Security-Policy") == sandbox {
		t.Fatalf("资料库应仍由主控自己处理：%d %d", vault.status, viewedVault.status)
	}
	secrets := lookupNode(t, e.f, e2eNodeID).secrets.Load()
	// 事件流：经主控的与直接连节点的（查看节点时主控会把 admin_token= 后面的令牌打码，这个写法本身就不该出现）
	nodeBase := "http://127.0.0.1:" + strconv.Itoa(node.port)
	for name, stream := range map[string]*eventLog{
		"查看节点的事件流": e.events(e.base, clusterOffToken, "/api/events?delta=1&cluster_node="+e2eNodeID),
		"节点自己的事件流": e.events(nodeBase, secrets.AdminToken(), "/api/events"),
	} {
		if !waitUntil(appChildDeadline, func() bool {
			return strings.Contains(stream.text(), clusterLogNodeLoginHint(adminTokenFileName)) &&
				strings.Contains(stream.text(), clusterLogNodeNiceUpdated(5))
		}) {
			t.Fatalf("%s里应有节点的日志：\n%s", name, stream.text())
		}
	}

	// 第四阶段：重启。restart 命令先拦着，看得到重启中
	release := node.holdRestart()
	boot := cluster.BootInstant(e.status())
	if response := e.request(http.MethodPost, target+"/restart", "", nil); response.status != http.StatusAccepted {
		t.Fatalf("重启：%d %s", response.status, response.body)
	}
	e.waitDetail("重启中", appChildDeadline, func(detail api.ClusterNodeDetail) bool {
		return detail.State == cluster.NodeStateRestarting && detail.Op != nil && detail.Op.Name == clusterOpRestart
	})
	release()
	detail = e.waitDetail("重启结束", e2eInstallDeadline, func(detail api.ClusterNodeDetail) bool {
		return detail.Op != nil && detail.Op.State != clusterOpRunning && detail.State == cluster.NodeStateReady &&
			detail.BrowserNice != nil && *detail.BrowserNice == 5
	})
	if detail.Op.State != clusterOpDone || len(detail.Alerts) != 0 {
		t.Fatalf("重启应完成、没有告警：%+v %+v", detail.Op, detail.Alerts)
	}
	restarted := node.pid()
	if again := cluster.BootInstant(e.status()); restarted == pid || !cluster.Restarted(boot, again) {
		t.Fatalf("应是新的进程、启动时刻前移：PID %d → %d，%v → %v", pid, restarted, boot, again)
	}
	e.expectLines("集群：已重启节点进程", clusterLogNodeRestarted("n1"))
	if environ = node.environ(restarted); environ["LANG"] != "zh_CN.UTF-8" || environ["TZ"] != "Asia/Shanghai" || environ["LC_ALL"] != "" {
		t.Fatalf("重启之后的启动环境：LANG=%q TZ=%q LC_ALL=%q", environ["LANG"], environ["TZ"], environ["LC_ALL"])
	}

	if lines := logsWithPrefix(e.manager.requests, "集群：节点 n1 "); len(lines) != 0 {
		t.Fatalf("到此刻为止不应有疑似失联、失联、版本不同、设置同步失败等：%q", lines)
	}

	// 第五阶段：秘密只在各自该在的文件里
	hidden := map[string]string{"节点令牌": secrets.NodeToken(), "节点的 API Key": secrets.APIKey(), "节点的管理令牌": secrets.AdminToken()}
	secretsFile := "主控/runtime/cluster/secrets/nodes/" + e2eNodeID + ".json"
	e.expectSecrets("装好的节点", hidden, map[string][]string{
		"节点令牌":        {secretsFile, "节点/node/runtime/cluster/node.json"},
		"节点的 API Key": {secretsFile, "节点/node/.env"},
		"节点的管理令牌":     {secretsFile, "节点/node/.admin-token"},
	})

	// 第六阶段：删除
	before := node.commandCount()
	registered := lookupNode(t, e.f, e2eNodeID)
	if response := e.request(http.MethodDelete, target, "", nil); response.status != http.StatusAccepted {
		t.Fatalf("删除：%d %s", response.status, response.body)
	}
	// 等操作本身结束：记录先没了，L45 与审计随后才写
	var deleted *clusterNodeOp
	if !waitUntil(e2eInstallDeadline, func() bool {
		deleted = registered.opState.Load()
		return deleted != nil && deleted.name == clusterOpDelete && deleted.state != clusterOpRunning
	}) || deleted.state != clusterOpDone {
		t.Fatalf("删除没有做完：%+v，分发器收到的命令 %q", deleted, node.commands(before))
	}
	if _, ok := e.detail(); ok {
		t.Fatal("删除之后节点详情应为 404")
	}
	if got, want := node.commands(before), []string{"stop", "disable", "wipe", "revoke-self " + e.controller.controllerID()}; !slices.Equal(got, want) {
		t.Fatalf("分发器收到的命令 %q，期望 %q", got, want)
	}
	if left := node.processes(); len(left) != 0 {
		t.Fatalf("删除之后节点的进程还在：%v", left)
	}
	entries, err := os.ReadDir(node.install)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{".env.example", ".ssh", "aistudio2api", "start.sh"}; !slices.Equal(names, want) {
		t.Fatalf("删除之后安装目录里应只剩程序文件与 .ssh：%q，期望 %q", names, want)
	}
	if keys, err := os.ReadFile(node.authorizedKeys()); err != nil || string(keys) != e.otherKey+"\n" {
		t.Fatalf("authorized_keys 应只剩别的密钥：%q（%v）", keys, err)
	}
	if _, ok := e.controller.nodeRecord(e2eNodeID); ok {
		t.Fatal("节点记录应删掉")
	}
	for _, path := range []string{e.f.secretsPath(e2eNodeID), filepath.Dir(e.f.provisionPath(e2eNodeID))} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s 应删掉：%v", filepath.Base(path), err)
		}
	}
	if known, _, _ := e.f.knownHosts.Lookup(e.ssh.Addr, e.ssh.HostKeys()[0]); known {
		t.Fatal("known_hosts 里不应再有这台节点")
	}
	e.expectLines("集群：已删除节点", clusterLogNodeDeleted("n1", e2eNodeID, clusterDeleteCleaned))
	e.expectSecrets("删除之后", hidden, nil)
	e.expectAccountsLocal(accounts)

	// 节点两次启动的全部输出、主控的日志与事件
	lines := strings.Split(node.output(), "\n")
	for fragment, want := range map[string]int{
		clusterLogNodeWaiting(e2eNodeID):            2,
		clusterLogNodeLoginHint(adminTokenFileName): 2,
		clusterLogNodeNiceUpdated(5):                2,
		"运行时装配 | 1/3":                               2,
		"admin_token=":                              0,
		"自动启动":                                      0,
		"没有可用账户":                                    0,
		"DATA RACE":                                 0,
		appChildUpstreamMarker:                      0,
	} {
		if got := countLines(lines, fragment); got != want {
			t.Fatalf("节点的输出里 %q 有 %d 行，应为 %d 行：\n%s", fragment, got, want, strings.Join(lines, "\n"))
		}
	}
	for _, kind := range []string{"provision", "state", "op", "removed"} {
		event, _ := json.Marshal(api.AdminEvent{Type: "cluster", Data: clusterEventData{NodeID: e2eNodeID, Kind: kind}})
		if !waitUntil(appChildDeadline, func() bool { return strings.Contains(controllerEvents.text(), string(event)) }) {
			t.Fatalf("主控的事件流里应有 %s", event)
		}
	}
	info, err := os.Stat(bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("程序包 %.1f MiB（不压缩），装机 %s，整个测试 %s", float64(info.Size())/(1<<20), installed.Round(100*time.Millisecond),
		time.Since(began).Round(100*time.Millisecond))
}

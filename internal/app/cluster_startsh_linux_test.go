package app

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// start.sh 认得惰性节点（wait_ready 与 status）：在临时目录里放 start.sh 与当作程序运行的测试二进制（aistudio2api，见 main_test.go 的
// runAppMode），用真实的 start.sh 启动、查看状态、停止。不调 enable/disable（不写 crontab；status 只读 crontab -l），kill_orphan_camoufox
// 只认本目录 runtime/camoufox/ 下的进程。等待都是 start.sh 自己的就绪检查（START_WAIT=30），不用固定的 sleep 当断言

// startShSource 为测试用的 start.sh（仓库根目录的）
var startShSource = filepath.Join("..", "..", "start.sh")

// startShRun 为一次 start.sh 的结果：退出码与合并的输出
type startShRun struct {
	code   int
	output string
}

// startShEnv 为一个变体的临时部署目录
type startShEnv struct {
	t     *testing.T
	dir   string
	env   []string
	nonce string
}

// runStartSh 在部署目录里执行 bash start.sh <command>（期限 120 秒）
func (env *startShEnv) run(command string) startShRun {
	env.t.Helper()
	cmd := exec.Command("bash", "start.sh", command)
	cmd.Dir = env.dir
	cmd.Env = env.env
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		env.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(2 * appChildDeadline)
	defer timer.Stop()
	var err error
	select {
	case err = <-done:
	case <-timer.C:
		_ = cmd.Process.Kill()
		err = <-done
		env.t.Errorf("start.sh %s 在 %s 内没有结束", command, 2*appChildDeadline)
	}
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		env.t.Fatal(err)
	}
	return startShRun{code: code, output: output.String()}
}

// appLog 返回程序的主日志（start.sh 的 $LOG_FILE）
func (env *startShEnv) appLog() string {
	env.t.Helper()
	data, err := os.ReadFile(filepath.Join(env.dir, "logs", "aistudio2api.log"))
	if err != nil {
		env.t.Fatal(err)
	}
	return string(data)
}

// startShVariant 为一个变体：.env 里的 CLUSTER_MODE（空为不写）、AUTO_START、是否写 node.json，与进程环境变量里的 CLUSTER_MODE（空为
// 不设）；rawMode 不空时原样在 .env 末尾加一行 CLUSTER_MODE=<rawMode>（Config.Save 写不出的写法，如引号里带空白）
type startShVariant struct {
	mode        string
	autoStart   bool
	identity    bool
	processMode string
	rawMode     string
}

// newStartShEnv 建部署目录：start.sh（startShSource）、测试二进制（硬链接，跨文件系统时复制，0755）、.env（Go 后端、监听 127.0.0.1:port）、
// 一个手动停用的账户与按需的 node.json
func newStartShEnv(t *testing.T, variant startShVariant, port int) *startShEnv {
	t.Helper()
	dir := t.TempDir()
	script, err := os.ReadFile(startShSource)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "start.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "aistudio2api")
	if err := os.Link(executable, binary); err != nil {
		copyStartShBinary(t, executable, binary)
	}
	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = "startsh-api-key"
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = variant.autoStart
	cfg.Cluster.Mode = variant.mode
	cfg.ListenAddr = "127.0.0.1:" + strconv.Itoa(port)
	if err := cfg.Save(filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	if variant.rawMode != "" {
		appendStartShEnvLine(t, filepath.Join(dir, ".env"), "CLUSTER_MODE="+variant.rawMode)
	}
	writeStartShAccount(t, filepath.Join(dir, "auth"), "a@example.com")
	if variant.identity {
		identity := clusterModeTestIdentity()
		token, err := cluster.NewNodeToken()
		if err != nil {
			t.Fatal(err)
		}
		identity.NodeToken = token
		if err := cluster.WriteNodeIdentity(filepath.Join(dir, "runtime", "cluster", cluster.NodeIdentityFile), identity); err != nil {
			t.Fatal(err)
		}
	}
	raw := make([]byte, appChildNonceLength/2)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	nonce := hex.EncodeToString(raw)
	extra := []string{"START_WAIT=30", "STOP_TIMEOUT=60", "HOME=" + dir}
	if variant.processMode != "" {
		extra = append(extra, "CLUSTER_MODE="+variant.processMode)
	}
	env := &startShEnv{t: t, dir: dir, nonce: nonce, env: appChildEnv(nonce, extra)}
	t.Cleanup(env.cleanup)
	return env
}

// cleanup 测试中途失败时停掉还在运行的程序：start.sh stop，之后 PID 文件里的进程还在时强制结束
func (env *startShEnv) cleanup() {
	data, err := os.ReadFile(filepath.Join(env.dir, "run", "aistudio2api.pid"))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || syscall.Kill(pid, 0) != nil {
		return
	}
	env.run("stop")
	if syscall.Kill(pid, 0) == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// appendStartShEnvLine 在 .env 末尾原样加一行（文件末尾没有换行时先补上）
func appendStartShEnvLine(t *testing.T, path, line string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	if err := os.WriteFile(path, append(data, line+"\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
}

// copyStartShBinary 把测试二进制复制成 aistudio2api（0755）
func copyStartShBinary(t *testing.T, source, target string) {
	t.Helper()
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close()
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
}

// writeStartShAccount 在 root 下写一个手动停用的账户目录与它的停用记录（不验证、不同步模型目录，不发上游请求）
func writeStartShAccount(t *testing.T, root, id string) {
	t.Helper()
	directory := filepath.Join(root, id)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	content, err := json.MarshalIndent(aistudio.AccountConfig{Label: id, Enabled: false, Locale: "en-US", Timezone: "UTC"}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "account.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	state := aistudio.StorageState{Cookies: []aistudio.StateCookie{{
		Name: "SAPISID", Value: "startsh", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
	}}, Origins: []aistudio.StorageOrigin{}}
	if err := aistudio.WriteStorageState(aistudio.StorageStatePath(directory), state); err != nil {
		t.Fatal(err)
	}
	notes, err := json.MarshalIndent(map[string]disableNote{id: {Reason: "测试：手动停用", At: clusterOffFileTime}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, disableNotesFileName), notes, 0o600); err != nil {
		t.Fatal(err)
	}
}

// startShStart 建部署目录并执行 start.sh start；端口在选好与程序监听之间被别的程序占了时（日志里有“监听 127.0.0.1:端口”的失败）换一个
// 端口重试一次
func startShStart(t *testing.T, variant startShVariant) (*startShEnv, startShRun) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		port := freeLoopbackPort(t)
		env := newStartShEnv(t, variant, port)
		result := env.run("start")
		if result.code != 0 && attempt == 1 && strings.Contains(env.appLog(), fmt.Sprintf("监听 127.0.0.1:%d", port)) {
			continue
		}
		return env, result
	}
}

// assertNotContains 断言 text 里没有任何一个 fragment
func assertNotContains(t *testing.T, label, text string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if strings.Contains(text, fragment) {
			t.Fatalf("%s 里不应有 %q：\n%s", label, fragment, text)
		}
	}
}

// TestStartShInertNode 用真实的 start.sh 启动：可认领的节点（AUTO_START=true 或 false）在就绪检查里写“集群节点：等待主控分配”并按成功返回，
// 不按 AUTO_START=false 或“没有可用账户”提示，status 显示节点状态，程序的日志里没有任何“自动启动”；身份存在而模式不是 node 的提示保持惰性
// （mode_mismatch）；没有 node.json 而 CLUSTER_MODE=node（.env 里；.env 里加引号、引号里带首尾空白；或进程环境变量里带首尾空白：程序
// 去掉空白后同样是 node）的提示保持惰性（identity_missing），不等到超时、不按 AUTO_START=false 提示；集群模式关闭时（没有 node.json、
// 没有 CLUSTER_MODE）与原来相同：AUTO_START=false 的提示，或“没有可用账户”加账户排查，输出里没有“集群”、不建 runtime/cluster。
// 各变体的程序都没有联系上游、没有数据竞争
func TestStartShInertNode(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：跳过 start.sh 测试")
	}
	for _, tool := range []string{"bash", "curl", "setsid", "pgrep"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("没有 %s：跳过 start.sh 测试", tool)
		}
	}
	const (
		waiting   = "集群节点：等待主控分配（认领之后按 AUTO_START 启动生成服务）"
		autoFalse = "AUTO_START=false，生成服务保持 STOPPED，需在管理页面手动启动"
		noAccount = "没有可用账户：账户未载入、全部停用或凭据全部失效"
		missing   = "集群节点：节点保持惰性（identity_missing），不会启动生成服务；用 ./start.sh log 查看原因"
		timedOut  = "等待超时"
	)
	// 子测试名不带“=”与“集群”：部署目录（t.TempDir）以测试名开头，start.sh 经 env 拉起程序时路径里有“=”会被 env 当成变量赋值，
	// 单机的输出（含日志路径）里不应有“集群”
	for _, row := range []struct {
		name    string
		variant startShVariant
		// want 为 start 的输出里应有的几段（按顺序），absent 为不应有的
		want, absent []string
		status       string
		offMode      bool
	}{
		{"可认领的节点", startShVariant{mode: config.ClusterModeNode, autoStart: true, identity: true},
			[]string{waiting}, []string{noAccount, "AUTO_START=false"}, "集群节点：等待主控分配", false},
		{"可认领的节点不自动启动", startShVariant{mode: config.ClusterModeNode, identity: true},
			[]string{waiting}, []string{autoFalse, noAccount}, "集群节点：等待主控分配", false},
		{"模式不是 node", startShVariant{mode: config.ClusterModeOff, autoStart: true, identity: true},
			[]string{"集群节点：节点保持惰性（mode_mismatch），不会启动生成服务；用 ./start.sh log 查看原因"},
			[]string{waiting, noAccount}, "集群节点：保持惰性（mode_mismatch）", false},
		{"缺少节点身份", startShVariant{mode: config.ClusterModeNode, autoStart: true},
			[]string{missing}, []string{waiting, noAccount, "AUTO_START=false", timedOut}, "集群节点：保持惰性（identity_missing）", false},
		{"进程环境变量里的 node 带空白", startShVariant{processMode: " Node "},
			[]string{missing}, []string{waiting, autoFalse, noAccount, timedOut}, "集群节点：保持惰性（identity_missing）", false},
		{"env 文件引号里的 node 带空白", startShVariant{rawMode: `" Node "`},
			[]string{missing}, []string{waiting, autoFalse, noAccount, timedOut}, "集群节点：保持惰性（identity_missing）", false},
		{"单机不自动启动", startShVariant{}, []string{autoFalse}, []string{"集群", noAccount}, "", true},
		{"单机自动启动", startShVariant{autoStart: true},
			[]string{noAccount, "程序载入的账户数：1（账户目录：auth）", "auth/ 下共有 1 个账户目录"}, []string{"集群", "AUTO_START=false"}, "", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			env, start := startShStart(t, row.variant)
			if start.code != 0 {
				t.Fatalf("start 退出码 %d：\n%s\n程序日志：\n%s", start.code, start.output, env.appLog())
			}
			at := 0
			for _, fragment := range row.want {
				index := strings.Index(start.output[at:], fragment)
				if index < 0 {
					t.Fatalf("start 的输出里应（按顺序）有 %q：\n%s", fragment, start.output)
				}
				at += index + len(fragment)
			}
			assertNotContains(t, "start 的输出", start.output, row.absent...)
			status := env.run("status")
			if status.code != 0 {
				t.Fatalf("status 退出码 %d：\n%s", status.code, status.output)
			}
			if row.offMode {
				assertNotContains(t, "status 的输出", status.output, "集群")
			} else if !strings.Contains(status.output, row.status) {
				t.Fatalf("status 应显示 %q：\n%s", row.status, status.output)
			}
			if stop := env.run("stop"); stop.code != 0 {
				t.Fatalf("stop 退出码 %d：\n%s", stop.code, stop.output)
			}
			log := env.appLog()
			assertNotContains(t, "程序日志", log, appChildUpstreamMarker, "DATA RACE")
			if !row.offMode {
				assertNotContains(t, "节点的程序日志", log, "自动启动")
				return
			}
			assertNotContains(t, "集群模式关闭时的程序日志", log, "集群")
			if _, err := os.Lstat(filepath.Join(env.dir, "runtime", "cluster")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("集群模式关闭时不应有 runtime/cluster：%v", err)
			}
		})
	}
}

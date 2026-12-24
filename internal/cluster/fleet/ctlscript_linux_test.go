package fleet

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
)

// 分发器的测试（规格测试 17–28）：真实的 ctlscript/cluster-ctl.sh 在 bash 下跑，以当前用户（conf 的 NODE_USER）运行，只碰
// 临时目录里的安装目录。conf 的 TEST_PATH_PREFIX 指向放桩命令（ldd、dpkg-query、fc-list、locale）的目录；安装目录里的 start.sh
// 为记录参数、环境（env -0）、umask 与会话号的桩

// ctlEnv 为一套分发器的测试环境
type ctlEnv struct {
	t          *testing.T
	root       string            // 临时根目录（已解析符号链接）
	install    string            // 安装目录
	script     string            // 分发器的副本（同目录有 cluster-ctl.conf）
	stubs      string            // TEST_PATH_PREFIX：桩命令
	records    string            // 桩命令的记录（被调用才会写）
	control    string            // 给桩命令的控制文件（令牌、退出码、等待与放行）
	hostile    string            // 进程环境里的 PATH：放着冒充的 id，分发器不能用它
	user       string            // 当前用户
	controller string            // conf 的 CONTROLLER_ID
	token      string            // start.sh 桩输出的管理令牌
	conf       map[string]string // conf 的内容（写出时按 confOrder 的顺序）
}

var confOrder = []string{"CTL_VERSION", "INSTALL_DIR", "NODE_PORT", "CONTROLLER_ID", "NODE_USER", "AUTHORIZED_KEYS",
	"MAX_BUNDLE_BYTES", "TEST_PATH_PREFIX"}

// ctlResult 为分发器的一次运行结果
type ctlResult struct {
	stdout, stderr string
	exit           int
}

// randomHex 返回 n 字节的随机数的十六进制（运行时生成）
func randomHex(t testing.TB, n int) string {
	t.Helper()
	buffer := make([]byte, n)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buffer)
}

// sha256Hex 返回 data 的 sha256（十六进制）
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// writeTestFile 写一个文件（上级目录不存在时建好）
func writeTestFile(t testing.TB, path string, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// readTestFile 读一个文件；不存在时返回 ""、false
func readTestFile(t testing.TB, path string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data), true
}

// startStub 为安装目录里的 start.sh 桩：记录参数、工作目录、环境、umask 与会话号，输出一行带管理令牌的登录地址；控制目录里有
// start-<命令>.wait 时等 start-<命令>.release 出现再写 start-<命令>.done；退出码取 start-<命令>.exit（默认 0）
const startStub = `#!/bin/bash
rec='@RECORDS@'
ctl='@CONTROL@'
verb="$1"
printf '%s\n' "$verb" >>"$rec/start.calls"
pwd -P >"$rec/start-$verb.pwd"
env -0 >"$rec/start-$verb.env"
umask >"$rec/start-$verb.umask"
read -r -a stat </proc/$$/stat
printf '%s %s\n' "${stat[5]}" "$$" >"$rec/start-$verb.sid"
ls /proc/$$/fd >"$rec/start-$verb.fds"
if [[ -f "$ctl/start-$verb.wait" ]]; then
	while [[ ! -f "$ctl/start-$verb.release" ]]; do sleep 0.05; done
	: >"$rec/start-$verb.done"
fi
printf '已执行 %s\n管理页面：http://127.0.0.1:2048/?admin_token=%s（打开一次后浏览器记住登录）\n' "$verb" "$(cat "$ctl/token")"
code=0
if [[ -f "$ctl/start-$verb.exit" ]]; then code="$(cat "$ctl/start-$verb.exit")"; fi
exit "$code"
`

// lddStub 为 ldd 的桩：记录 LD_LIBRARY_PATH 与参数；camoufox-bin 缺 libfoo.so（另有一行带引号的怪库名，分发器要滤掉），libxul.so
// 缺 GLIBC_2.38 与 libfoo.so
var lddStub = "#!/bin/bash\n" +
	"rec='@RECORDS@'\n" +
	"printf '%s|%s\\n' \"${LD_LIBRARY_PATH-}\" \"$*\" >>\"$rec/ldd.calls\"\n" +
	"for last; do :; done\n" +
	"case \"$last\" in\n" +
	"*/camoufox-bin) printf '\\tlibfoo.so => not found\\n\\tlib\"x.so => not found\\n\\tlibc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x00007f0000000000)\\n' ;;\n" +
	"*/libxul.so) printf '%s: /lib/x86_64-linux-gnu/libc.so.6: version `GLIBC_2.38'\"'\"' not found (required by %s)\\n\\tlibfoo.so => not found\\n' \"$last\" \"$last\" ;;\n" +
	"esac\n"

// dpkgStub 为 dpkg-query 的桩（与 dpkg-query -W -f='${db:Status-Abbrev} ${Package}=${Version}\n' 的输出同样的写法）
const dpkgStub = `#!/bin/bash
rec='@RECORDS@'
printf '%s\n' "$*" >>"$rec/dpkg-query.calls"
printf '%s\n' 'ii  fonts-liberation=1:1.07.4-11' 'ii  vim=2:8.2.3995-1ubuntu2' 'rc  fonts-removed=1.0-1' \
	'ii  mesa-vulkan-drivers=23.2.1-1ubuntu3.1~22.04.2' 'ii  fonts-dejavu-core=2.37-2build1' 'ii  libegl1=1.4.0-1' \
	'ii  libgl1-mesa-dri=23.2.1-1ubuntu3.1~22.04.2' 'ii  libgbm1=23.2.1-1ubuntu3.1~22.04.2'
`

// fcListOutput 为 fc-list 桩的输出（没排序）
const fcListOutput = "/usr/share/fonts/truetype/b.ttf: B:style=Regular\n/usr/share/fonts/truetype/a.ttf: A:style=Regular\n"

const fcListStub = `#!/bin/bash
rec='@RECORDS@'
printf '%s\n' "$*" >>"$rec/fc-list.calls"
printf '%s' '@FCLIST@'
`

// localeStub 为 locale 的桩：locale -a 的输出（没排序，另有一个不合规则的名字）
const localeStub = `#!/bin/bash
rec='@RECORDS@'
printf '%s\n' "$*" >>"$rec/locale.calls"
printf '%s\n' en_US.utf8 C 'bad locale/x' C.utf8 POSIX
`

// hostileID 为进程环境的 PATH 里冒充的 id：分发器若用了进程环境的 PATH，用户核对就会失败
const hostileID = `#!/bin/bash
echo intruder
`

// newCtlEnv 建一套分发器的测试环境（conf 的 NODE_PORT 为一个空闲端口，上面没有服务）
func newCtlEnv(t *testing.T) *ctlEnv {
	t.Helper()
	sshtest.RequireBash(t, false)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`).MatchString(me.Username) {
		t.Skipf("当前用户名不合分发器 NODE_USER 的规则，跳过")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &ctlEnv{
		t:          t,
		root:       root,
		install:    filepath.Join(root, "install"),
		script:     filepath.Join(root, "lib", "cluster-ctl"),
		stubs:      filepath.Join(root, "stubs"),
		records:    filepath.Join(root, "records"),
		control:    filepath.Join(root, "control"),
		hostile:    filepath.Join(root, "hostile"),
		user:       me.Username,
		controller: testControllerID(t),
		token:      randomHex(t, 32),
	}
	for _, dir := range []string{e.install, e.stubs, e.records, e.control, e.hostile, filepath.Dir(e.script)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, e.script, string(DispatcherScript), 0o755)
	fill := strings.NewReplacer("@RECORDS@", e.records, "@CONTROL@", e.control, "@FCLIST@", fcListOutput)
	writeTestFile(t, filepath.Join(e.install, "start.sh"), fill.Replace(startStub), 0o755)
	writeTestFile(t, filepath.Join(e.stubs, "ldd"), fill.Replace(lddStub), 0o755)
	writeTestFile(t, filepath.Join(e.stubs, "dpkg-query"), fill.Replace(dpkgStub), 0o755)
	writeTestFile(t, filepath.Join(e.stubs, "fc-list"), fill.Replace(fcListStub), 0o755)
	writeTestFile(t, filepath.Join(e.stubs, "locale"), fill.Replace(localeStub), 0o755)
	writeTestFile(t, filepath.Join(e.hostile, "id"), hostileID, 0o755)
	writeTestFile(t, filepath.Join(e.control, "token"), e.token, 0o644)
	e.conf = map[string]string{
		"CTL_VERSION":      "1",
		"INSTALL_DIR":      e.install,
		"NODE_PORT":        strconv.Itoa(freePort(t)),
		"CONTROLLER_ID":    e.controller,
		"NODE_USER":        e.user,
		"AUTHORIZED_KEYS":  filepath.Join(e.install, ".ssh", "authorized_keys"),
		"TEST_PATH_PREFIX": e.stubs,
	}
	e.writeConf()
	return e
}

// writeConf 按 e.conf 写 cluster-ctl.conf（值为空的键不写）
func (e *ctlEnv) writeConf() {
	e.t.Helper()
	var text strings.Builder
	text.WriteString("# 测试用的 cluster-ctl.conf\n")
	for _, key := range confOrder {
		if value := e.conf[key]; value != "" {
			text.WriteString(key + "=" + value + "\n")
		}
	}
	e.writeConfText(text.String())
}

// writeConfText 原样写 cluster-ctl.conf
func (e *ctlEnv) writeConfText(text string) {
	e.t.Helper()
	writeTestFile(e.t, filepath.Join(filepath.Dir(e.script), "cluster-ctl.conf"), text, 0o644)
}

// run 以 SSH_ORIGINAL_COMMAND=command 跑分发器（stdin 为 stdin），extraEnv 追加到进程环境
func (e *ctlEnv) run(command string, stdin []byte, extraEnv ...string) ctlResult {
	e.t.Helper()
	return e.runEnv(append([]string{"SSH_ORIGINAL_COMMAND=" + command}, extraEnv...), stdin)
}

// runEnv 以给定的进程环境跑分发器（另加冒充 id 的 PATH）；有期限，超过时测试失败
func (e *ctlEnv) runEnv(env []string, stdin []byte) ctlResult {
	e.t.Helper()
	return e.runArgv([]string{e.script}, env, stdin)
}

// runArgv 与 runEnv 相同，只是运行的是 argv（argv[0] 为可执行文件，用来在分发器外面套一层外壳）
func (e *ctlEnv) runArgv(argv []string, env []string, stdin []byte) ctlResult {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.Env = append([]string{"PATH=" + e.hostile}, env...)
	command.Dir = e.root
	command.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	var exitErr *exec.ExitError
	exit := 0
	switch {
	case err == nil:
	case errors.As(err, &exitErr) && exitErr.ExitCode() >= 0:
		exit = exitErr.ExitCode()
	default:
		e.t.Fatalf("运行分发器：%v（stderr %q）", err, stderr.String())
	}
	return ctlResult{stdout: stdout.String(), stderr: stderr.String(), exit: exit}
}

// path 返回安装目录里的路径
func (e *ctlEnv) path(name string) string { return filepath.Join(e.install, name) }

// records 返回已有的记录文件名（排序）
func (e *ctlEnv) recordNames() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.records)
	if err != nil {
		e.t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// fileState 为快照里的一项
type fileState struct {
	Mode fs.FileMode
	Sum  string // 普通文件的 sha256，符号链接的目标
}

// snapshot 返回 root 下每一项（相对路径）的类型、权限与内容摘要
func snapshot(t testing.TB, root string) map[string]fileState {
	t.Helper()
	states := make(map[string]fileState)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(root, path)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state := fileState{Mode: info.Mode()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			state.Sum = "-> " + target
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			state.Sum = sha256Hex(data)
		}
		states[relative] = state
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return states
}

// diffSnapshots 返回两个快照不同的路径（排序）
func diffSnapshots(before, after map[string]fileState) []string {
	var changed []string
	for path, state := range before {
		if other, ok := after[path]; !ok || other != state {
			changed = append(changed, path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			changed = append(changed, path)
		}
	}
	sort.Strings(changed)
	return changed
}

// outsideInstall 返回快照里安装目录以外的部分（分发器只写安装目录，D25 与测试 28）
func (e *ctlEnv) outsideInstall() map[string]fileState {
	e.t.Helper()
	states := snapshot(e.t, e.root)
	for path := range states {
		if path == "install" || strings.HasPrefix(path, "install"+string(filepath.Separator)) {
			delete(states, path)
		}
	}
	return states
}

// expectOneLine 断言 stderr 恰好一行、以 cluster-ctl: 开头
func expectOneLine(t testing.TB, name string, result ctlResult) {
	t.Helper()
	if strings.Count(result.stderr, "\n") != 1 || !strings.HasPrefix(result.stderr, "cluster-ctl: ") ||
		!strings.HasSuffix(result.stderr, "\n") {
		t.Fatalf("%s：stderr 应恰好一行：%q", name, result.stderr)
	}
}

func TestDispatcherRejects(t *testing.T) {
	e := newCtlEnv(t)
	sha := sha256Hex([]byte("bundle"))
	commands := map[string]string{
		"不认识的命令":              "bogus",
		"空命令":                 "",
		"多余的参数":               "status extra",
		"两个参数":                "install-bundle " + sha + " " + sha,
		"缺参数":                 "install-bundle",
		"sha 63 位":            "install-bundle " + sha[:63],
		"sha 65 位":            "install-bundle " + sha + "0",
		"sha 大写":              "install-bundle " + strings.ToUpper(sha),
		"换行":                  "status\nid",
		"末尾换行":                "status\n",
		"参数后换行":               "install-bundle " + sha + "\nid",
		"install-bundle 命令替换": "install-bundle $(id)",
		"revoke-self 分号":      "revoke-self c-0123;id",
		"revoke-self 15 位":    "revoke-self " + e.controller[:17],
		"revoke-self 大写":      "revoke-self " + strings.ToUpper(e.controller),
		"分号":                  "status;id",
		"与":                   "status && id",
		"制表符":                 "status\tx",
		"反引号":                 "`id`",
		"引号":                  "'status'",
		"bash -c id":          "bash -c id",
		"pull-account":        "pull-account",
		"internal-sftp":       "internal-sftp",
		"sftp-server":         "/usr/lib/openssh/sftp-server",
		"scp":                 "scp -t x",
		"写环境带参数":              "write-env x",
		"wipe 带参数":            "wipe all",
		// 下面三行只有整条命令的整体匹配拦得住：按 ${CMD%% *} 与 ${CMD#* } 拆开后参数为空，逐命令的参数校验会放行
		"末尾空格":          "status ",
		"rollback 末尾空格": "rollback ",
		"wipe 末尾空格":     "wipe ",
	}
	before := snapshot(t, e.root)
	check := func(name string, result ctlResult, want int) {
		t.Helper()
		if result.exit != want {
			t.Fatalf("%s：退出码 %d（应为 %d），stderr %q", name, result.exit, want, result.stderr)
		}
		expectOneLine(t, name, result)
		if result.stdout != "" {
			t.Fatalf("%s：stdout 应为空：%q", name, result.stdout)
		}
		if records := e.recordNames(); len(records) != 0 {
			t.Fatalf("%s：调用了桩命令：%v", name, records)
		}
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 {
			t.Fatalf("%s：文件有变化：%v", name, changed)
		}
	}
	for name, command := range commands {
		check(name, e.run(command, []byte("x\n")), ExitUsage)
	}
	// 没有 SSH_ORIGINAL_COMMAND（不经强制命令的直接运行）
	check("没有 SSH_ORIGINAL_COMMAND", e.runEnv(nil, nil), ExitUsage)
	// 每个命令带上不合规则的参数都是 64（与 ValidateArgs 同一套规则）
	for verb := range verbArgPatterns {
		check(string(verb)+" 带错的参数", e.run(string(verb)+" zz", nil), ExitUsage)
	}

	// conf 的 NODE_USER 不是当前用户 → 77（也不看进程环境 PATH 里冒充的 id）
	e.conf["NODE_USER"] = "somebody-else"
	e.writeConf()
	before = snapshot(t, e.root)
	check("NODE_USER 不符", e.run("status", nil), ExitWrongUser)
	if !strings.Contains(e.run("status", nil).stderr, "只能以 somebody-else 身份运行") {
		t.Fatal("77 的说明不对")
	}
}

func TestDispatcherConf(t *testing.T) {
	e := newCtlEnv(t)
	good := e.conf
	confText := func(change func(map[string]string)) string {
		conf := make(map[string]string, len(good))
		for key, value := range good {
			conf[key] = value
		}
		change(conf)
		var text strings.Builder
		for _, key := range confOrder {
			if value, ok := conf[key]; ok {
				text.WriteString(key + "=" + value + "\n")
			}
		}
		return text.String()
	}
	cases := map[string]string{
		"不认识的键":                confText(func(c map[string]string) { c["MAX_BUNDLE_BYTES"] = "1" }) + "EVIL=1\n",
		"重复的键":                 confText(func(map[string]string) {}) + "NODE_PORT=1\n",
		"写法不对":                 confText(func(map[string]string) {}) + "not a line\n",
		"小写键":                  confText(func(map[string]string) {}) + "node_port=1\n",
		"版本 2":                 confText(func(c map[string]string) { c["CTL_VERSION"] = "2" }),
		"安装目录带 ..":             confText(func(c map[string]string) { c["INSTALL_DIR"] = e.install + "/../x" }),
		"安装目录相对":               confText(func(c map[string]string) { c["INSTALL_DIR"] = "install" }),
		"安装目录为 /":              confText(func(c map[string]string) { c["INSTALL_DIR"] = "/" }),
		"安装目录带空格":              confText(func(c map[string]string) { c["INSTALL_DIR"] = e.install + " x" }),
		"端口不是数字":               confText(func(c map[string]string) { c["NODE_PORT"] = "80a" }),
		"端口为 0":                confText(func(c map[string]string) { c["NODE_PORT"] = "0" }),
		"端口过大":                 confText(func(c map[string]string) { c["NODE_PORT"] = "65536" }),
		"主控 ID 不对":             confText(func(c map[string]string) { c["CONTROLLER_ID"] = "c-xyz" }),
		"用户名不对":                confText(func(c map[string]string) { c["NODE_USER"] = "Root" }),
		"authorized_keys 在外面":  confText(func(c map[string]string) { c["AUTHORIZED_KEYS"] = filepath.Join(e.root, "ak") }),
		"authorized_keys 带 ..": confText(func(c map[string]string) { c["AUTHORIZED_KEYS"] = e.install + "/../ak" }),
		"上限不是数字":               confText(func(c map[string]string) { c["MAX_BUNDLE_BYTES"] = "1k" }),
		"PATH 前缀相对":            confText(func(c map[string]string) { c["TEST_PATH_PREFIX"] = "stubs" }),
		"PATH 前缀带冒号":           confText(func(c map[string]string) { c["TEST_PATH_PREFIX"] = e.stubs + ":/tmp" }),
		"缺 CONTROLLER_ID":      confText(func(c map[string]string) { delete(c, "CONTROLLER_ID") }),
		"缺 AUTHORIZED_KEYS":    confText(func(c map[string]string) { delete(c, "AUTHORIZED_KEYS") }),
		"值里有命令替换":              confText(func(c map[string]string) { c["NODE_USER"] = "$(id)" }),
	}
	for name, text := range cases {
		e.writeConfText(text)
		before := snapshot(t, e.root)
		result := e.run("status", nil)
		if result.exit != ExitInternal {
			t.Fatalf("%s：退出码 %d（应为 70），stderr %q", name, result.exit, result.stderr)
		}
		expectOneLine(t, name, result)
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 || len(e.recordNames()) != 0 {
			t.Fatalf("%s：有变化：%v %v", name, changed, e.recordNames())
		}
	}
	// 用 . 或 // 写成的路径（/. 就是根目录）：只错这一项（AUTHORIZED_KEYS 照样在 INSTALL_DIR 下），stderr 点名这一项。不修时
	// 这几种都能通过写法检查，cd 进去照常执行
	rootLink := filepath.Join(e.root, "rootlink")
	if err := os.Symlink("/", rootLink); err != nil {
		t.Fatal(err)
	}
	dirs := func(install, keys string) string {
		return confText(func(c map[string]string) { c["INSTALL_DIR"] = install; c["AUTHORIZED_KEYS"] = keys })
	}
	dotted := map[string]struct{ text, key string }{
		"安装目录为 /.":              {dirs("/.", "/./ak"), "INSTALL_DIR"},
		"安装目录为 /./.":            {dirs("/./.", "/./ak"), "INSTALL_DIR"},
		"安装目录为 /.//.":           {dirs("/.//.", "/./ak"), "INSTALL_DIR"},
		"安装目录以 /. 结尾":           {dirs(e.install+"/.", e.install+"/./.ssh/authorized_keys"), "INSTALL_DIR"},
		"安装目录带 /./":             {dirs(e.root+"/./install", e.root+"/./install/.ssh/authorized_keys"), "INSTALL_DIR"},
		"安装目录带 //":              {dirs("/"+e.install, "/"+e.install+"/.ssh/authorized_keys"), "INSTALL_DIR"},
		"authorized_keys 带 /./": {dirs(e.install, e.install+"/./.ssh/authorized_keys"), "AUTHORIZED_KEYS"},
		"authorized_keys 带 //":  {dirs(e.install, e.install+"//.ssh/authorized_keys"), "AUTHORIZED_KEYS"},
		// 写法合规则、实际是根目录：安装目录是指向 / 的符号链接
		"安装目录指向 /": {dirs(rootLink, rootLink+"/.ssh/authorized_keys"), "INSTALL_DIR"},
	}
	for name, item := range dotted {
		e.writeConfText(item.text)
		before := snapshot(t, e.root)
		result := e.run("status", nil)
		if result.exit != ExitInternal || result.stdout != "" {
			t.Fatalf("%s：退出码 %d（应为 70），stdout %q，stderr %q", name, result.exit, result.stdout, result.stderr)
		}
		expectOneLine(t, name, result)
		if !strings.Contains(result.stderr, "配置文件里 "+item.key+" 的值不对") {
			t.Fatalf("%s：stderr 应点名 %s：%q", name, item.key, result.stderr)
		}
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 || len(e.recordNames()) != 0 {
			t.Fatalf("%s：有变化：%v %v", name, changed, e.recordNames())
		}
	}
	// 没有 conf → 70
	if err := os.Remove(filepath.Join(filepath.Dir(e.script), "cluster-ctl.conf")); err != nil {
		t.Fatal(err)
	}
	if result := e.run("status", nil); result.exit != ExitInternal {
		t.Fatalf("没有 conf：%+v", result)
	}
	// 经符号链接运行时读脚本实际所在目录的 conf（不看链接所在的目录，也不接受环境变量）
	e.writeConf()
	link := filepath.Join(e.root, "elsewhere", "cluster-ctl")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.script, link); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(filepath.Dir(link), "cluster-ctl.conf"), "EVIL=1\n", 0o644)
	command := exec.Command(link)
	command.Env = []string{"SSH_ORIGINAL_COMMAND=status", "PATH=" + e.hostile, "CONF=" + filepath.Join(filepath.Dir(link), "cluster-ctl.conf")}
	if out, err := command.Output(); err != nil || !strings.HasPrefix(string(out), `{"ctl_version":1,`) {
		t.Fatalf("经符号链接运行：%q %v", out, err)
	}
	// 安装目录不存在 → 66
	if err := os.RemoveAll(e.install); err != nil {
		t.Fatal(err)
	}
	result := e.run("status", nil)
	if result.exit != ExitPrecondition {
		t.Fatalf("安装目录不存在：%+v", result)
	}
	expectOneLine(t, "安装目录不存在", result)
}

// parseEnv0 解析 env -0 的输出
func parseEnv0(data string) map[string]string {
	env := make(map[string]string)
	for _, item := range strings.Split(data, "\x00") {
		if key, value, ok := strings.Cut(item, "="); ok {
			env[key] = value
		}
	}
	return env
}

// ownSessionID 返回测试进程的会话号（/proc/self/stat 第 6 项）
func ownSessionID(t testing.TB) string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	return fields[3]
}

// inheritedFDs 返回测试进程从启动它的程序那里继承来、又会照样传给子进程的 fd（没有 close-on-exec 标志的，标准的三个除外）：
// GitHub Actions 的执行器会留几个这样的 fd（例如 142、145），与分发器无关。Go 自己打开的文件都带 close-on-exec
func inheritedFDs(t testing.TB) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	inherited := map[string]bool{}
	for _, entry := range entries {
		// 读目录用的 fd 这时已经关闭，读不到 fdinfo 的跳过
		info, err := os.ReadFile("/proc/self/fdinfo/" + entry.Name())
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(info), "\n") {
			value, ok := strings.CutPrefix(line, "flags:")
			if !ok {
				continue
			}
			flags, err := strconv.ParseInt(strings.TrimSpace(value), 8, 64)
			if err != nil {
				t.Fatalf("fd %s 的 flags %q：%v", entry.Name(), value, err)
			}
			if flags&syscall.O_CLOEXEC == 0 {
				inherited[entry.Name()] = true
			}
		}
	}
	return inherited
}

func TestDispatcherStartPassThrough(t *testing.T) {
	e := newCtlEnv(t)
	inherited := inheritedFDs(t)
	verbs := []Verb{VerbStart, VerbStop, VerbRestart, VerbEnable, VerbDisable, VerbDisk, VerbCleanCache}
	if len(verbs) != len(startFamily) {
		t.Fatalf("start 一族有 %d 个", len(startFamily))
	}
	writeTestFile(t, filepath.Join(e.control, "start-disk.exit"), "3", 0o644)
	ownSession := ownSessionID(t)
	allowedEnv := map[string]bool{"HOME": true, "LOGNAME": true, "USER": true, "SHELL": true, "PATH": true, "PWD": true,
		"SHLVL": true, "_": true, "OLDPWD": true}
	outside := e.outsideInstall()
	for index, verb := range verbs {
		name := string(verb)
		result := e.run(name, nil, "LANG=C.UTF-8", "LC_ALL=C", "LC_MESSAGES=C", "TZ=UTC", "HOME="+e.root)
		wantExit := 0
		if verb == VerbDisk {
			wantExit = 3
		}
		if result.exit != wantExit || result.stderr != "" {
			t.Fatalf("%s：%+v", name, result)
		}
		calls, _ := readTestFile(t, filepath.Join(e.records, "start.calls"))
		lines := strings.Split(strings.TrimSuffix(calls, "\n"), "\n")
		if len(lines) != index+1 || lines[index] != name {
			t.Fatalf("%s：start.sh 的调用记录 %q", name, calls)
		}
		if pwd, _ := readTestFile(t, filepath.Join(e.records, "start-"+name+".pwd")); pwd != e.install+"\n" {
			t.Fatalf("%s：start.sh 的工作目录 %q", name, pwd)
		}
		// 输出为打过码的 start.sh 输出
		if !strings.Contains(result.stdout, "已执行 "+name) || !strings.Contains(result.stdout, "admin_token=[已打码]") ||
			strings.Contains(result.stdout, e.token) {
			t.Fatalf("%s：输出 %q", name, result.stdout)
		}
		// 环境与 cron 相同：没有 LANG、LC_*、TZ、SSH_*，只有 env -i 给的几项（加 bash 自己的 PWD、SHLVL、_）
		envText, _ := readTestFile(t, filepath.Join(e.records, "start-"+name+".env"))
		env := parseEnv0(envText)
		for key := range env {
			if key == "LANG" || key == "TZ" || strings.HasPrefix(key, "LC_") || strings.HasPrefix(key, "SSH_") ||
				!allowedEnv[key] {
				t.Fatalf("%s：start.sh 的环境里有 %s（%v）", name, key, env)
			}
		}
		if env["HOME"] != e.install || env["USER"] != e.user || env["LOGNAME"] != e.user || env["SHELL"] != "/bin/bash" ||
			env["PATH"] != "/usr/bin:/bin" {
			t.Fatalf("%s：start.sh 的环境 %v", name, env)
		}
		if umask, _ := readTestFile(t, filepath.Join(e.records, "start-"+name+".umask")); umask != "0022\n" {
			t.Fatalf("%s：start.sh 的 umask %q", name, umask)
		}
		// 自己的会话：会话号为自己的进程号，与测试进程（也就是分发器）的不同
		sid, _ := readTestFile(t, filepath.Join(e.records, "start-"+name+".sid"))
		fields := strings.Fields(sid)
		if len(fields) != 2 || fields[0] != fields[1] || fields[0] == ownSession {
			t.Fatalf("%s：start.sh 的会话 %q（测试进程的会话 %s）", name, sid, ownSession)
		}
		// 只有 stdin、stdout、stderr（与 bash 读脚本的 fd 255）：分发器的 fd 3（SSH 会话的 stderr）没有带进来。测试进程自己继承来的不算，
		// fd 3 除外：分发器会先占用它，start.sh 那里必须已经关掉
		fds, _ := readTestFile(t, filepath.Join(e.records, "start-"+name+".fds"))
		for _, fd := range strings.Fields(fds) {
			if fd != "0" && fd != "1" && fd != "2" && fd != "255" && (fd == "3" || !inherited[fd]) {
				t.Fatalf("%s：start.sh 打开的 fd %q（测试进程继承来的 %v）", name, fds, inherited)
			}
		}
		if mode := fileMode(t, e.path("run/ctl-"+name+".log")); mode != 0o600 {
			t.Fatalf("%s：日志的权限 %o", name, mode)
		}
		if log, _ := readTestFile(t, e.path("run/ctl-"+name+".log")); !strings.Contains(log, "已执行 "+name) {
			t.Fatalf("%s：日志 %q", name, log)
		}
	}
	if mode := fileMode(t, e.path("run")); mode != 0o700 {
		t.Fatalf("run 的权限 %o", mode)
	}
	// 安装目录外只有桩命令的记录有变化
	for _, path := range diffSnapshots(outside, e.outsideInstall()) {
		if !strings.HasPrefix(path, "records") {
			t.Fatalf("安装目录外有变化：%s", path)
		}
	}
}

func TestDispatcherRestartSurvivesHangup(t *testing.T) {
	e := newCtlEnv(t)
	writeTestFile(t, filepath.Join(e.control, "start-restart.wait"), "", 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, e.script)
	command.Env = []string{"SSH_ORIGINAL_COMMAND=restart", "PATH=" + e.hostile}
	command.Dir = e.root
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stdout
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor := func(what, path string) {
		t.Helper()
		for attempt := 0; ; attempt++ {
			if _, err := os.Stat(path); err == nil {
				return
			}
			if attempt == 1200 {
				t.Fatalf("等不到%s", what)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	waitFor(" start.sh 起来", filepath.Join(e.records, "start-restart.sid"))
	// SSH 会话断了：分发器的进程组收到 HUP，分发器自己也被杀掉；start.sh 在自己的会话里，照样跑完
	if err := syscall.Kill(-command.Process.Pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(e.control, "start-restart.release"), "", 0o644)
	command.Wait()
	waitFor(" start.sh 跑完", filepath.Join(e.records, "start-restart.done"))
	if log, _ := readTestFile(t, e.path("run/ctl-restart.log")); !strings.Contains(log, "已执行 restart") {
		// start.sh 的输出写进日志文件，不经已经断开的会话
		for attempt := 0; !strings.Contains(log, "已执行 restart"); attempt++ {
			if attempt == 1200 {
				t.Fatalf("日志 %q", log)
			}
			time.Sleep(25 * time.Millisecond)
			log, _ = readTestFile(t, e.path("run/ctl-restart.log"))
		}
	}
}

func TestDispatcherInternalError(t *testing.T) {
	e := newCtlEnv(t)
	internal := regexp.MustCompile(`^cluster-ctl: 内部错误（第 [0-9]+ 行）\n$`)
	// run 是普通文件：start 一族建不了 run/，按内部错误 70 退出，stderr 只有自己的一行（install 自己的报错丢掉），不调 start.sh
	writeTestFile(t, e.path("run"), "x", 0o644)
	result := e.run("start", nil)
	if result.exit != ExitInternal || !internal.MatchString(result.stderr) || result.stdout != "" {
		t.Fatalf("run 是文件：%+v", result)
	}
	if records := e.recordNames(); len(records) != 0 {
		t.Fatalf("调用了 start.sh：%v", records)
	}
	// .env 是目录：write-env 换不上（mv -T 报错，不把文件挪进目录），70
	if err := os.Mkdir(e.path(".env"), 0o700); err != nil {
		t.Fatal(err)
	}
	result = e.run("write-env", []byte("CLUSTER_MODE=node\nLISTEN_ADDR=127.0.0.1:2048\n"))
	if result.exit != ExitInternal || !internal.MatchString(result.stderr) {
		t.Fatalf(".env 是目录：%+v", result)
	}
	if entries, err := os.ReadDir(e.path(".env")); err != nil || len(entries) != 0 {
		t.Fatalf(".env 目录里多了东西：%v %v", entries, err)
	}
	if matches, _ := filepath.Glob(e.path(".env.tmp*")); len(matches) != 0 {
		t.Fatalf("临时文件没删：%v", matches)
	}
}

// bundleEntry 为测试程序包里的一个条目
type bundleEntry struct {
	name     string
	typeflag byte
	body     string
	link     string
}

// makeBundle 生成 tar.gz
func makeBundle(t testing.TB, entries []bundleEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	zipper := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(zipper)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Typeflag: entry.typeflag, Mode: 0o644, Linkname: entry.link,
			ModTime: time.Unix(1700000000, 0)}
		if entry.typeflag == tar.TypeReg {
			header.Size = int64(len(entry.body))
		}
		if entry.typeflag == tar.TypeDir {
			header.Mode = 0o755
		}
		if err := archive.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.typeflag == tar.TypeReg {
			if _, err := archive.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestDispatcherInstallBundle(t *testing.T) {
	e := newCtlEnv(t)
	// 装好的旧版与不能碰的数据
	writeTestFile(t, e.path("aistudio2api"), "old binary", 0o755)
	writeTestFile(t, e.path("start.sh"), "#!/bin/bash\necho old\n", 0o755)
	writeTestFile(t, e.path("tools/old.sh"), "old tool", 0o755)
	writeTestFile(t, e.path(".env"), "CLUSTER_MODE=node\n", 0o600)
	writeTestFile(t, e.path("auth/a.json"), "{}", 0o600)
	writeTestFile(t, e.path("runtime/cluster/node.json"), "{}", 0o600)
	writeTestFile(t, e.path(".ssh/authorized_keys"), "key\n", 0o600)
	writeTestFile(t, e.path(".admin-token"), e.token, 0o600)
	keep := []string{".env", "auth", "auth/a.json", "runtime", "runtime/cluster", "runtime/cluster/node.json", ".ssh",
		".ssh/authorized_keys", ".admin-token"}
	kept := func() map[string]fileState {
		all := snapshot(t, e.install)
		states := make(map[string]fileState)
		for _, path := range keep {
			states[path] = all[path]
		}
		return states
	}
	keptBefore := kept()
	outside := e.outsideInstall()

	good := makeBundle(t, []bundleEntry{
		{name: "aistudio2api", typeflag: tar.TypeReg, body: "new binary"},
		{name: "start.sh", typeflag: tar.TypeReg, body: "#!/bin/bash\necho new\n"},
		{name: ".env.example", typeflag: tar.TypeReg, body: "PROXY=\n"},
		{name: "tools/", typeflag: tar.TypeDir},
		{name: "tools/report.sh", typeflag: tar.TypeReg, body: "report"},
		{name: "tools/check.py", typeflag: tar.TypeReg, body: "print(1)"},
	})
	result := e.run("install-bundle "+sha256Hex(good), good)
	if result.exit != 0 || result.stderr != "" {
		t.Fatalf("装程序包：%+v", result)
	}
	contents := map[string]string{"aistudio2api": "new binary", "aistudio2api.prev": "old binary", "start.sh": "#!/bin/bash\necho new\n",
		"start.sh.prev": "#!/bin/bash\necho old\n", ".env.example": "PROXY=\n", "tools/report.sh": "report",
		"tools/check.py": "print(1)", "tools.prev/old.sh": "old tool"}
	for name, want := range contents {
		if got, _ := readTestFile(t, e.path(name)); got != want {
			t.Fatalf("%s 的内容 %q（应为 %q）", name, got, want)
		}
	}
	modes := map[string]os.FileMode{"aistudio2api": 0o755, "start.sh": 0o755, ".env.example": 0o644, "tools": 0o755,
		"tools/report.sh": 0o755, "tools/check.py": 0o644}
	for name, want := range modes {
		if mode := fileMode(t, e.path(name)); mode != want {
			t.Fatalf("%s 的权限 %o（应为 %o）", name, mode, want)
		}
	}
	if _, err := os.Stat(e.path("tools/old.sh")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("tools 应整个换成新的")
	}
	if changed := diffSnapshots(keptBefore, kept()); len(changed) != 0 {
		t.Fatalf("动了不该动的：%v", changed)
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("安装目录外有变化：%v", changed)
	}
	noTemp := func(name string) {
		t.Helper()
		matches, _ := filepath.Glob(e.path(".bundle*"))
		if len(matches) != 0 {
			t.Fatalf("%s：临时文件没删：%v", name, matches)
		}
	}
	noTemp("装好之后")

	// 再装一版（节点上第二次起的每次升级）：已有的 <条目>.prev 先删掉再把当前的改名过去。tools.prev 是非空目录，不先删时
	// mv -T 换不上（70，留下一半新一半旧）；挪进 tools.prev 里而不是换掉它时会混进更早一版的文件。不带 .env.example：
	// 程序包里没有的条目原样不动、也不生成 .prev
	toolsBefore := snapshot(t, e.path("tools"))
	third := makeBundle(t, []bundleEntry{
		{name: "aistudio2api", typeflag: tar.TypeReg, body: "third binary"},
		{name: "start.sh", typeflag: tar.TypeReg, body: "#!/bin/bash\necho third\n"},
		{name: "tools/", typeflag: tar.TypeDir},
		{name: "tools/report.sh", typeflag: tar.TypeReg, body: "report v3"},
		{name: "tools/extra.py", typeflag: tar.TypeReg, body: "print(3)"},
	})
	result = e.run("install-bundle "+sha256Hex(third), third)
	if result.exit != 0 || result.stderr != "" {
		t.Fatalf("再装一版：%+v", result)
	}
	for name, want := range map[string]string{"aistudio2api": "third binary", "aistudio2api.prev": "new binary",
		"start.sh": "#!/bin/bash\necho third\n", "start.sh.prev": "#!/bin/bash\necho new\n", ".env.example": "PROXY=\n",
		"tools/report.sh": "report v3", "tools/extra.py": "print(3)"} {
		if got, _ := readTestFile(t, e.path(name)); got != want {
			t.Fatalf("再装一版后 %s 的内容 %q（应为 %q）", name, got, want)
		}
	}
	var toolNames []string
	for name := range snapshot(t, e.path("tools")) {
		toolNames = append(toolNames, name)
	}
	sort.Strings(toolNames)
	if !reflect.DeepEqual(toolNames, []string{".", "extra.py", "report.sh"}) {
		t.Fatalf("再装一版后 tools 里是 %v", toolNames)
	}
	// tools.prev 正好是上一版的 tools（内容、权限都一样），第一次留下的 tools.prev（old.sh）已经不在
	if changed := diffSnapshots(toolsBefore, snapshot(t, e.path("tools.prev"))); len(changed) != 0 {
		t.Fatalf("再装一版后 tools.prev 与上一版的 tools 不同：%v", changed)
	}
	if _, ok := readTestFile(t, e.path(".env.example.prev")); ok {
		t.Fatal("程序包里没有 .env.example 时不该生成 .env.example.prev")
	}
	if changed := diffSnapshots(keptBefore, kept()); len(changed) != 0 {
		t.Fatalf("再装一版：动了不该动的：%v", changed)
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("再装一版：安装目录外有变化：%v", changed)
	}
	noTemp("再装一版之后")

	// 不合规则的程序包：65，什么也不换
	large := make([]byte, 4096)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	notGzip := []byte("not a gzip stream")
	// 符号链接指向测试根目录里的文件（不指向任何系统文件）：清单检查失效时（如变异 M22）chmod 会跟着链接改到它，下面的快照比对
	// 能看到；测试以 root 运行时也碰不到临时目录以外的东西
	linkTarget := filepath.Join(e.root, "outside", "target")
	writeTestFile(t, linkTarget, "outside", 0o644)
	bad := map[string][]byte{
		"../x":           makeBundle(t, []bundleEntry{{name: "../x", typeflag: tar.TypeReg, body: "x"}}),
		"/abs":           makeBundle(t, []bundleEntry{{name: "/aistudio2api", typeflag: tar.TypeReg, body: "x"}}),
		"./ 开头":          makeBundle(t, []bundleEntry{{name: "./aistudio2api", typeflag: tar.TypeReg, body: "x"}}),
		"符号链接":           makeBundle(t, []bundleEntry{{name: "aistudio2api", typeflag: tar.TypeSymlink, link: linkTarget}}),
		"tools 下的符号链接":   makeBundle(t, []bundleEntry{{name: "tools/x.sh", typeflag: tar.TypeSymlink, link: "../.env"}}),
		"硬链接":            makeBundle(t, []bundleEntry{{name: "aistudio2api", typeflag: tar.TypeReg, body: "x"}, {name: "start.sh", typeflag: tar.TypeLink, link: "aistudio2api"}}),
		"顶层 evil.sh":     makeBundle(t, []bundleEntry{{name: "evil.sh", typeflag: tar.TypeReg, body: "x"}}),
		"VERSION":        makeBundle(t, []bundleEntry{{name: "VERSION", typeflag: tar.TypeReg, body: "1"}}),
		"tools/sub/x.sh": makeBundle(t, []bundleEntry{{name: "tools/sub/x.sh", typeflag: tar.TypeReg, body: "x"}}),
		"tools/x.txt":    makeBundle(t, []bundleEntry{{name: "tools/x.txt", typeflag: tar.TypeReg, body: "x"}}),
		"tools 是文件":      makeBundle(t, []bundleEntry{{name: "tools", typeflag: tar.TypeReg, body: "x"}}),
		"目录 auth/":       makeBundle(t, []bundleEntry{{name: "auth/", typeflag: tar.TypeDir}}),
		".env":           makeBundle(t, []bundleEntry{{name: ".env", typeflag: tar.TypeReg, body: "CLUSTER_MODE=off\n"}}),
		"名字前有空格":         makeBundle(t, []bundleEntry{{name: " aistudio2api", typeflag: tar.TypeReg, body: "x"}}),
		"名字带换行":          makeBundle(t, []bundleEntry{{name: "start.sh\naistudio2api", typeflag: tar.TypeReg, body: "x"}}),
		"FIFO":           makeBundle(t, []bundleEntry{{name: "start.sh", typeflag: tar.TypeFifo}}),
		"空的":             makeBundle(t, nil),
		"不是 gzip":        notGzip,
	}
	before := snapshot(t, e.root)
	expectRejected := func(name string, result ctlResult) {
		t.Helper()
		if result.exit != ExitData {
			t.Fatalf("%s：退出码 %d（应为 65），stderr %q", name, result.exit, result.stderr)
		}
		expectOneLine(t, name, result)
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 {
			t.Fatalf("%s：有变化：%v", name, changed)
		}
		noTemp(name)
	}
	for name, bundle := range bad {
		expectRejected(name, e.run("install-bundle "+sha256Hex(bundle), bundle))
	}
	expectRejected("sha 不符", e.run("install-bundle "+sha256Hex([]byte("other")), good))
	// 超过 conf 的 MAX_BUNDLE_BYTES
	big := makeBundle(t, []bundleEntry{{name: "aistudio2api", typeflag: tar.TypeReg, body: hex.EncodeToString(large)}})
	if len(big) <= 1024 {
		t.Fatalf("测试程序包只有 %d 字节", len(big))
	}
	e.conf["MAX_BUNDLE_BYTES"] = "1024"
	e.writeConf()
	before = snapshot(t, e.root)
	// 原因要对：截断到上限 + 1 字节后 sha256 必然不符，只看退出码分不出是不是大小检查拦下的
	result = e.run("install-bundle "+sha256Hex(big), big)
	expectRejected("超过上限", result)
	if !strings.Contains(result.stderr, "程序包超过大小上限") {
		t.Fatalf("超过上限：stderr 应说超过大小上限：%q", result.stderr)
	}
	e.conf["MAX_BUNDLE_BYTES"] = ""
	e.writeConf()

	// rollback 换回上一版（与 .prev 互换），再回退一次又换回来
	if result := e.run("rollback", nil); result.exit != 0 || result.stderr != "" {
		t.Fatalf("rollback：%+v", result)
	}
	for name, want := range map[string]string{"aistudio2api": "new binary", "aistudio2api.prev": "third binary",
		"start.sh": "#!/bin/bash\necho new\n", "start.sh.prev": "#!/bin/bash\necho third\n", "tools/report.sh": "report",
		"tools/check.py": "print(1)", "tools.prev/report.sh": "report v3", "tools.prev/extra.py": "print(3)"} {
		if got, _ := readTestFile(t, e.path(name)); got != want {
			t.Fatalf("回退后 %s 的内容 %q（应为 %q）", name, got, want)
		}
	}
	// .env.example 没有 .prev，回退不动它
	if got, _ := readTestFile(t, e.path(".env.example")); got != "PROXY=\n" {
		t.Fatalf("回退后 .env.example 的内容 %q", got)
	}
	if result := e.run("rollback", nil); result.exit != 0 {
		t.Fatalf("再回退：%+v", result)
	}
	if got, _ := readTestFile(t, e.path("aistudio2api")); got != "third binary" {
		t.Fatalf("再回退后 aistudio2api 的内容 %q", got)
	}
	if matches, _ := filepath.Glob(e.path("*.rollback.*")); len(matches) != 0 {
		t.Fatalf("回退的临时文件没删：%v", matches)
	}

	// 没有 .prev 时 rollback 为 66
	fresh := newCtlEnv(t)
	result = fresh.run("rollback", nil)
	if result.exit != ExitPrecondition {
		t.Fatalf("没有 .prev 的 rollback：%+v", result)
	}
	expectOneLine(t, "没有 .prev", result)
	// 上限的边界：比程序包少 1 字节时为超过上限（65）；正好等于程序包的字节数时照常装上（没有旧版时不留 .prev）
	small := makeBundle(t, []bundleEntry{{name: "aistudio2api", typeflag: tar.TypeReg, body: "tiny"}})
	fresh.conf["MAX_BUNDLE_BYTES"] = strconv.Itoa(len(small) - 1)
	fresh.writeConf()
	freshBefore := snapshot(t, fresh.root)
	result = fresh.run("install-bundle "+sha256Hex(small), small)
	if result.exit != ExitData || !strings.Contains(result.stderr, "程序包超过大小上限") {
		t.Fatalf("比上限多 1 字节的程序包：%+v", result)
	}
	expectOneLine(t, "比上限多 1 字节", result)
	if changed := diffSnapshots(freshBefore, snapshot(t, fresh.root)); len(changed) != 0 {
		t.Fatalf("比上限多 1 字节：有变化：%v", changed)
	}
	fresh.conf["MAX_BUNDLE_BYTES"] = strconv.Itoa(len(small))
	fresh.writeConf()
	if result := fresh.run("install-bundle "+sha256Hex(small), small); result.exit != 0 {
		t.Fatalf("正好等于上限的程序包：%+v", result)
	}
	if got, _ := readTestFile(t, fresh.path("aistudio2api")); got != "tiny" {
		t.Fatalf("aistudio2api 的内容 %q", got)
	}
	if _, ok := readTestFile(t, fresh.path("aistudio2api.prev")); ok {
		t.Fatal("没有旧版时不该有 .prev")
	}
}

// inode 返回文件的 inode 号
func inode(t testing.TB, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func TestDispatcherWriteEnv(t *testing.T) {
	e := newCtlEnv(t)
	secret := "sk-" + randomHex(t, 12)
	password := "pw" + randomHex(t, 6)
	values := []string{secret, password}
	writeTestFile(t, e.path(".env"), "OLD=1\n", 0o644)
	oldInode := inode(t, e.path(".env"))
	outside := e.outsideInstall()
	good := "CLUSTER_MODE=node\nLISTEN_ADDR=127.0.0.1:2048\nPROXY_API_KEY=" + secret + "\n\nPROXY=http://user:" + password +
		"@example.com:8080\nAUTO_START=true"
	result := e.run("write-env", []byte(good))
	if result.exit != 0 || result.stderr != "" || result.stdout != "" {
		t.Fatalf("write-env：%+v", result)
	}
	if got, _ := readTestFile(t, e.path(".env")); got != good {
		t.Fatalf(".env 的内容 %q", got)
	}
	if mode := fileMode(t, e.path(".env")); mode != 0o600 {
		t.Fatalf(".env 的权限 %o", mode)
	}
	if inode(t, e.path(".env")) == oldInode {
		t.Fatal(".env 应是改名换上的新文件（inode 不同），不是原地写")
	}
	if matches, _ := filepath.Glob(e.path(".env.tmp*")); len(matches) != 0 {
		t.Fatalf("临时文件没删：%v", matches)
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("安装目录外有变化：%v", changed)
	}

	big := "CLUSTER_MODE=node\nLISTEN_ADDR=127.0.0.1:2048\nPAD=" + strings.Repeat("a", 256*1024) + "\n"
	bad := map[string]string{
		"回车":                strings.Replace(good, "PROXY_API_KEY="+secret, "PROXY_API_KEY="+secret+"\r", 1),
		"空字符":               strings.Replace(good, "PROXY_API_KEY="+secret, "PROXY_API_KEY="+secret+"\x00x", 1),
		"缺 CLUSTER_MODE":    strings.Replace(good, "CLUSTER_MODE=node\n", "", 1),
		"CLUSTER_MODE 不是节点": strings.Replace(good, "CLUSTER_MODE=node", "CLUSTER_MODE=controller", 1),
		"监听公网":              strings.Replace(good, "LISTEN_ADDR=127.0.0.1:2048", "LISTEN_ADDR=0.0.0.0:2048", 1),
		"监听带密钥":             strings.Replace(good, "LISTEN_ADDR=127.0.0.1:2048", "LISTEN_ADDR=127.0.0.1:2048"+secret, 1),
		"缺 LISTEN_ADDR":     strings.Replace(good, "LISTEN_ADDR=127.0.0.1:2048\n", "", 1),
		"第二个 LISTEN_ADDR":   good + "\nLISTEN_ADDR=0.0.0.0:1",
		"小写键":               good + "\nproxy=" + password,
		"注释行":               good + "\n# " + password,
		"export":            good + "\nexport PROXY=" + password,
		"前导空格":              good + "\n PROXY=" + password,
		"超过 256 KiB":        big,
	}
	lineOrKey := regexp.MustCompile(`第 [0-9]+ 行|CLUSTER_MODE|LISTEN_ADDR|256 KiB`)
	before := snapshot(t, e.root)
	for name, input := range bad {
		result := e.run("write-env", []byte(input))
		if result.exit != ExitData {
			t.Fatalf("%s：退出码 %d（应为 65），stderr %q", name, result.exit, result.stderr)
		}
		expectOneLine(t, name, result)
		if !lineOrKey.MatchString(result.stderr) {
			t.Fatalf("%s：stderr 应写行号或键名：%q", name, result.stderr)
		}
		for _, value := range values {
			if strings.Contains(result.stderr, value) {
				t.Fatalf("%s：stderr 回显了取值：%q", name, result.stderr)
			}
		}
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 {
			t.Fatalf("%s：有变化：%v", name, changed)
		}
	}
}

// requirePython3 让分发器的固定 PATH 里能找到 python3：/usr/bin 或 /bin 没有时在桩目录里放一个指向 PATH 里 python3 的链接；
// 都没有时跳过
func requirePython3(t *testing.T, e *ctlEnv) {
	t.Helper()
	for _, dir := range []string{"/usr/bin", "/bin"} {
		if _, err := os.Stat(filepath.Join(dir, "python3")); err == nil {
			return
		}
	}
	found, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("没有 python3（write-node-json 用它校验），跳过")
	}
	if err := os.Symlink(found, filepath.Join(e.stubs, "python3")); err != nil {
		t.Fatal(err)
	}
}

func TestDispatcherWriteNodeJSON(t *testing.T) {
	e := newCtlEnv(t)
	requirePython3(t, e)
	token := randomHex(t, 32)
	object := func(change func(string) string) string {
		text := fmt.Sprintf(`{"version":1,"node_id":"n-0a1b2c3d","controller_id":%q,"node_token":%q,"created_at":"2026-12-14T00:00:00Z"}`,
			e.controller, token)
		return change(text)
	}
	same := func(text string) string { return text }
	outside := e.outsideInstall()
	good := object(same) + "\n"
	result := e.run("write-node-json", []byte(good))
	if result.exit != 0 || result.stderr != "" {
		t.Fatalf("write-node-json：%+v", result)
	}
	if got, _ := readTestFile(t, e.path("runtime/cluster/node.json")); got != good {
		t.Fatalf("node.json 的内容 %q", got)
	}
	if mode := fileMode(t, e.path("runtime/cluster/node.json")); mode != 0o600 {
		t.Fatalf("node.json 的权限 %o", mode)
	}
	if mode := fileMode(t, e.path("runtime/cluster")); mode != 0o700 {
		t.Fatalf("runtime/cluster 的权限 %o", mode)
	}
	for _, pattern := range []string{".node-json*", "runtime/cluster/.node.json*"} {
		if matches, _ := filepath.Glob(e.path(pattern)); len(matches) != 0 {
			t.Fatalf("临时文件没删：%v", matches)
		}
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("安装目录外有变化：%v", changed)
	}

	replace := func(old, new string) func(string) string {
		return func(text string) string { return strings.Replace(text, old, new, 1) }
	}
	bad := map[string]string{
		"version 2":       object(replace(`"version":1`, `"version":2`)),
		"version true":    object(replace(`"version":1`, `"version":true`)),
		"version 字符串":     object(replace(`"version":1`, `"version":"1"`)),
		"version 1.0":     object(replace(`"version":1`, `"version":1.5`)),
		"node_id 大写":      object(replace(`n-0a1b2c3d`, `n-0A1B2C3D`)),
		"node_id 3 位":     object(replace(`n-0a1b2c3d`, `n-0a1`)),
		"node_id 末尾换行":    object(replace(`n-0a1b2c3d`, `n-0a1b2c3d\n`)),
		"别的主控":            object(replace(e.controller, testControllerID(t))),
		"node_token 63 位": object(replace(token, token[:63])),
		"node_token 大写":   object(replace(token, strings.ToUpper(token))),
		"node_token 数字":   object(replace(`"`+token+`"`, `12345`)),
		"created_at 数字":   object(replace(`"2026-12-14T00:00:00Z"`, `5`)),
		"多一个字段":           object(replace(`{`, `{"extra":1,`)),
		"缺字段":             object(replace(`,"created_at":"2026-12-14T00:00:00Z"`, ``)),
		"重复的键":            object(replace(`{`, `{"node_token":"x",`)),
		"不是对象":            `["` + token + `"]`,
		"不是 JSON":         `node_token=` + token,
		"两个对象":            object(same) + object(same),
		"超过 64 KiB":       object(replace(`"2026-12-14T00:00:00Z"`, `"`+strings.Repeat("x", 64*1024)+`"`)),
		"不是 UTF-8":        object(replace(`2026-12-14`, "\xff\xfe")),
	}
	before := snapshot(t, e.root)
	for name, input := range bad {
		result := e.run("write-node-json", []byte(input))
		if result.exit != ExitData {
			t.Fatalf("%s：退出码 %d（应为 65），stderr %q", name, result.exit, result.stderr)
		}
		expectOneLine(t, name, result)
		if strings.Contains(result.stderr, token) || strings.Contains(result.stderr, token[:16]) ||
			strings.Contains(result.stderr, "Traceback") {
			t.Fatalf("%s：stderr 不能带令牌或 Python 的异常原文：%q", name, result.stderr)
		}
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 {
			t.Fatalf("%s：有变化：%v", name, changed)
		}
	}
}

func TestDispatcherWriteLaunchEnv(t *testing.T) {
	e := newCtlEnv(t)
	// 没有 watchdog.conf：新建（run 0700，文件 0600）
	result := e.run("write-launch-env", []byte("LANG=zh_CN.UTF-8\nTZ=Asia/Shanghai\n"))
	if result.exit != 0 || result.stderr != "" {
		t.Fatalf("write-launch-env：%+v", result)
	}
	if got, _ := readTestFile(t, e.path("run/watchdog.conf")); got != "LANG=zh_CN.UTF-8\nTZ=Asia/Shanghai\n" {
		t.Fatalf("watchdog.conf：%q", got)
	}
	if fileMode(t, e.path("run")) != 0o700 || fileMode(t, e.path("run/watchdog.conf")) != 0o600 {
		t.Fatal("run 与 watchdog.conf 的权限不对")
	}
	// 已有 watchdog.conf：WATCHDOG_* 等别的行原样保留，三项整组换掉（stdin 没有的那项也去掉）
	writeTestFile(t, e.path("run/watchdog.conf"), "WATCHDOG_INTERVAL=60\nLANG=en_US.UTF-8\n  export TZ=Asia/Tokyo\n# 注释\n"+
		"LC_ALL = C\nWATCHDOG_HEALTH=1\nCAMOUFOX_PATH=/opt/camoufox", 0o644)
	outside := e.outsideInstall()
	result = e.run("write-launch-env", []byte("LANG=zh_CN.UTF-8\n\nLC_ALL=zh_CN.UTF-8"))
	if result.exit != 0 || result.stderr != "" {
		t.Fatalf("write-launch-env：%+v", result)
	}
	want := "WATCHDOG_INTERVAL=60\n# 注释\nWATCHDOG_HEALTH=1\nCAMOUFOX_PATH=/opt/camoufox\nLANG=zh_CN.UTF-8\nLC_ALL=zh_CN.UTF-8\n"
	if got, _ := readTestFile(t, e.path("run/watchdog.conf")); got != want {
		t.Fatalf("合并后的 watchdog.conf：%q（应为 %q）", got, want)
	}
	if mode := fileMode(t, e.path("run/watchdog.conf")); mode != 0o600 {
		t.Fatalf("watchdog.conf 的权限 %o", mode)
	}
	if matches, _ := filepath.Glob(e.path("run/.watchdog.conf.tmp*")); len(matches) != 0 {
		t.Fatalf("临时文件没删：%v", matches)
	}
	if matches, _ := filepath.Glob(e.path(".launch-env*")); len(matches) != 0 {
		t.Fatalf("临时文件没删：%v", matches)
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("安装目录外有变化：%v", changed)
	}

	bad := map[string]string{
		"别的键":         "FOO=bar\n",
		"WATCHDOG 键":  "WATCHDOG_INTERVAL=1\n",
		"值带空格":        "LANG=zh CN\n",
		"值带引号":        "LANG=\"C\"\n",
		"值带命令替换":      "TZ=$(id)\n",
		"空值":          "TZ=\n",
		"值 65 个字符":    "LANG=" + strings.Repeat("a", 65) + "\n",
		"回车":          "LANG=C\r\n",
		"空字符":         "LANG=C\x00\n",
		"重复":          "LANG=C\nLANG=C.UTF-8\n",
		"export":      "export LANG=C\n",
		"超过 4 KiB":    strings.Repeat("\n", 4097),
		"小写 lang":     "lang=C\n",
		"LC_MESSAGES": "LC_MESSAGES=C\n",
	}
	before := snapshot(t, e.root)
	for name, input := range bad {
		result := e.run("write-launch-env", []byte(input))
		if result.exit != ExitData {
			t.Fatalf("%s：退出码 %d（应为 65），stderr %q", name, result.exit, result.stderr)
		}
		expectOneLine(t, name, result)
		if changed := diffSnapshots(before, snapshot(t, e.root)); len(changed) != 0 {
			t.Fatalf("%s：有变化：%v", name, changed)
		}
	}
}

// statStub 为 stat 的桩：先记下最后一个参数（分发器的 file_size 量的文件，也就是刚写完 stdin 的临时文件）此刻的权限与名字，再交给
// 真正的 stat
const statStub = `#!/bin/bash
rec='@RECORDS@'
for last; do :; done
printf '%s %s\n' "$('@STAT@' -c %a -- "$last")" "${last##*/}" >>"$rec/stat.calls"
exec '@STAT@' "$@"
`

// 临时文件从建出来那一刻起就只有节点用户能读（附录 A 启动第 1 步的 umask 077，§0.4 机密文件 0600）：调用方的 umask 为 0 时，
// write-env、write-launch-env、write-node-json、install-bundle 刚把 stdin 写进临时文件、量大小的那一刻（stat 桩记下权限），临时
// 文件也是 0600。各命令最后都会 chmod 600，只看最终的权限分不出来
func TestDispatcherTempFilesPrivate(t *testing.T) {
	e := newCtlEnv(t)
	realStat, err := exec.LookPath("stat")
	if err != nil {
		t.Skip("没有 stat，跳过")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("没有 bash，跳过")
	}
	fill := strings.NewReplacer("@RECORDS@", e.records, "@STAT@", realStat)
	writeTestFile(t, filepath.Join(e.stubs, "stat"), fill.Replace(statStub), 0o755)
	// 外壳把 umask 改成 0 再 exec 分发器：没有 umask 077 时临时文件就是 0666
	run := func(command string, stdin []byte) ctlResult {
		t.Helper()
		return e.runArgv([]string{bash, "-c", `umask 0000 && exec "$0"`, e.script},
			[]string{"SSH_ORIGINAL_COMMAND=" + command}, stdin)
	}
	secret := "sk-" + randomHex(t, 12)
	type step struct {
		command string
		stdin   []byte
		temp    *regexp.Regexp // stat 桩应当量到的临时文件
	}
	steps := []step{
		{"write-env", []byte("CLUSTER_MODE=node\nLISTEN_ADDR=127.0.0.1:2048\nPROXY=http://u:" + secret + "@example.com:1\n"),
			regexp.MustCompile(`^\.env\.tmp\.[0-9]+$`)},
		{"write-launch-env", []byte("LANG=C.UTF-8\n"), regexp.MustCompile(`^\.launch-env\.in\.[0-9]+$`)},
	}
	if _, err := exec.LookPath("python3"); err == nil {
		requirePython3(t, e)
		node := fmt.Sprintf(`{"version":1,"node_id":"n-0a1b2c3d","controller_id":%q,"node_token":%q,"created_at":"2026-12-14T00:00:00Z"}`,
			e.controller, randomHex(t, 32))
		steps = append(steps, step{"write-node-json", []byte(node), regexp.MustCompile(`^\.node-json\.in\.[0-9]+$`)})
	} else {
		t.Log("没有 python3，不核对 write-node-json 的临时文件")
	}
	bundle := makeBundle(t, []bundleEntry{{name: "aistudio2api", typeflag: tar.TypeReg, body: "binary"}})
	steps = append(steps, step{"install-bundle " + sha256Hex(bundle), bundle, regexp.MustCompile(`^\.bundle\.[0-9]+\.tgz$`)})
	calls := filepath.Join(e.records, "stat.calls")
	for _, item := range steps {
		if err := os.Remove(calls); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		result := run(item.command, item.stdin)
		if result.exit != 0 || result.stderr != "" {
			t.Fatalf("%s：%+v", item.command, result)
		}
		recorded, _ := readTestFile(t, calls)
		fields := strings.Fields(recorded)
		if len(fields) != 2 || !item.temp.MatchString(fields[1]) {
			t.Fatalf("%s：stat 桩的记录 %q（应恰好量到一个临时文件）", item.command, recorded)
		}
		if fields[0] != "600" {
			t.Fatalf("%s：临时文件 %s 写入时的权限为 %s（应为 600）", item.command, fields[1], fields[0])
		}
	}
	// 最终的文件照样是 0600、目录 0700
	for name, want := range map[string]os.FileMode{".env": 0o600, "run": 0o700, "run/watchdog.conf": 0o600} {
		if mode := fileMode(t, e.path(name)); mode != want {
			t.Fatalf("%s 的权限 %o（应为 %o）", name, mode, want)
		}
	}
}

func TestDispatcherReadAdminToken(t *testing.T) {
	e := newCtlEnv(t)
	token := randomHex(t, 32)
	cases := []struct {
		name    string
		content string
		exit    int
		stdout  string
	}{
		{"64 位", token + "\n", 0, token + "\n"},
		{"首尾空白", "  \t" + token + "\r\n\n", 0, token + "\n"},
		{"大写", strings.ToUpper(token), 0, strings.ToUpper(token) + "\n"},
		{"32 位", token[:32], 0, token[:32] + "\n"},
		{"128 位", token + token, 0, token + token + "\n"},
		{"不是十六进制", "zz" + token[2:], ExitData, ""},
		{"130 位", token + token + "ab", ExitData, ""},
		{"31 位", token[:31], ExitData, ""},
		{"中间有空格", token[:32] + " " + token[32:], ExitData, ""},
		{"空字符", token + "\x00", ExitData, ""},
		{"空文件", "", ExitData, ""},
		{"很大", strings.Repeat("a", 2048), ExitData, ""},
	}
	for _, c := range cases {
		writeTestFile(t, e.path(".admin-token"), c.content, 0o600)
		result := e.run("read-admin-token", nil)
		if result.exit != c.exit || result.stdout != c.stdout {
			t.Fatalf("%s：%+v", c.name, result)
		}
		if c.exit != 0 {
			expectOneLine(t, c.name, result)
			if strings.Contains(result.stderr, token[:16]) {
				t.Fatalf("%s：stderr 带了令牌：%q", c.name, result.stderr)
			}
		} else if result.stderr != "" {
			t.Fatalf("%s：stderr %q", c.name, result.stderr)
		}
	}
	if err := os.Remove(e.path(".admin-token")); err != nil {
		t.Fatal(err)
	}
	result := e.run("read-admin-token", nil)
	if result.exit != ExitPrecondition || result.stdout != "" {
		t.Fatalf("没有 .admin-token：%+v", result)
	}
	expectOneLine(t, "没有 .admin-token", result)
}

func TestDispatcherCheckDeps(t *testing.T) {
	e := newCtlEnv(t)
	bin, xul := "camoufox-bin "+randomHex(t, 8), "libxul "+randomHex(t, 8)
	writeTestFile(t, e.path("runtime/camoufox/camoufox-bin"), bin, 0o755)
	writeTestFile(t, e.path("runtime/camoufox/libxul.so"), xul, 0o644)
	outside := e.outsideInstall()
	result := e.run("check-deps", nil, "LD_LIBRARY_PATH=/nonexistent")
	if result.exit != 0 || result.stderr != "" || strings.Count(result.stdout, "\n") != 1 {
		t.Fatalf("check-deps：%+v", result)
	}
	deps, err := ParseCheckDeps([]byte(result.stdout))
	if err != nil {
		t.Fatalf("解析 check-deps 的输出：%v\n%s", err, result.stdout)
	}
	lines := strings.SplitAfter(fcListOutput, "\n")
	sort.Strings(lines)
	want := CheckDeps{
		Missing:         []string{"libfoo.so"},
		VersionsMissing: []string{"GLIBC_2.38"},
		Camoufox:        map[string]string{"camoufox-bin": sha256Hex([]byte(bin)), "libxul.so": sha256Hex([]byte(xul))},
		FontsHash:       sha256Hex([]byte(strings.Join(lines, ""))),
		FontPackages:    []string{"fonts-dejavu-core=2.37-2build1", "fonts-liberation=1:1.07.4-11"},
		GLPackages: []string{"libgbm1=23.2.1-1ubuntu3.1~22.04.2", "libgl1-mesa-dri=23.2.1-1ubuntu3.1~22.04.2",
			"mesa-vulkan-drivers=23.2.1-1ubuntu3.1~22.04.2"},
		Locales: []string{"C", "C.utf8", "POSIX", "en_US.utf8"},
	}
	if !reflect.DeepEqual(deps, want) {
		t.Fatalf("check-deps\n%+v\n应为\n%+v", deps, want)
	}
	// ldd 与 start.sh 一样把 runtime/camoufox 加进库搜索路径（只有它，不带进程环境里的 LD_LIBRARY_PATH）
	calls, _ := readTestFile(t, filepath.Join(e.records, "ldd.calls"))
	dir := e.path("runtime/camoufox")
	if calls != dir+"|-- "+dir+"/camoufox-bin\n"+dir+"|-- "+dir+"/libxul.so\n" {
		t.Fatalf("ldd 的调用：%q", calls)
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		for _, path := range changed {
			if !strings.HasPrefix(path, "records") {
				t.Fatalf("安装目录外有变化：%v", changed)
			}
		}
	}
	// 没有 Camoufox：库与摘要为空，比对的事实照样有
	if err := os.RemoveAll(e.path("runtime/camoufox")); err != nil {
		t.Fatal(err)
	}
	result = e.run("check-deps", nil)
	deps, err = ParseCheckDeps([]byte(result.stdout))
	if result.exit != 0 || err != nil || len(deps.Missing) != 0 || len(deps.VersionsMissing) != 0 || len(deps.Camoufox) != 0 ||
		deps.FontsHash != want.FontsHash || !reflect.DeepEqual(deps.GLPackages, want.GLPackages) || len(deps.Locales) != 4 {
		t.Fatalf("没有 Camoufox：%+v %v %+v", result, err, deps)
	}
	for _, key := range []string{`"missing":[]`, `"versions_missing":[]`, `"camoufox":{}`, `"fonts_hash":"`, `"font_packages":[`,
		`"gl_packages":[`, `"locales":[`} {
		if !strings.Contains(result.stdout, key) {
			t.Fatalf("输出缺 %s：%s", key, result.stdout)
		}
	}
}

func TestDispatcherWipe(t *testing.T) {
	e := newCtlEnv(t)
	outsideDir := filepath.Join(e.root, "outside")
	writeTestFile(t, filepath.Join(outsideDir, "keep.txt"), "keep", 0o644)
	for name, content := range map[string]string{"auth/a.json": "{}", "runtime/cluster/node.json": "{}", "run/aistudio2api.pid": "1",
		".env": "X=1\n", ".admin-token": e.token, ".ssh/authorized_keys": "key\n", "aistudio2api": "bin", "aistudio2api.prev": "old",
		"tools/x.sh": "x", ".env.example": "X=\n"} {
		writeTestFile(t, e.path(name), content, 0o600)
	}
	// logs 是指向安装目录外的符号链接：只删链接本身
	if err := os.Symlink(outsideDir, e.path("logs")); err != nil {
		t.Fatal(err)
	}
	outside := e.outsideInstall()
	result := e.run("wipe", nil)
	if result.exit != 0 || result.stderr != "" || result.stdout != "" {
		t.Fatalf("wipe：%+v", result)
	}
	for _, name := range []string{"auth", "runtime", "logs", "run", ".env", ".admin-token"} {
		if _, err := os.Lstat(e.path(name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s 没删", name)
		}
	}
	for _, name := range []string{".ssh/authorized_keys", "aistudio2api", "aistudio2api.prev", "start.sh", "tools/x.sh", ".env.example"} {
		if _, err := os.Stat(e.path(name)); err != nil {
			t.Fatalf("%s 不该删：%v", name, err)
		}
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("安装目录外有变化：%v", changed)
	}
	// 再 wipe 一次也成功
	if result := e.run("wipe", nil); result.exit != 0 {
		t.Fatalf("再 wipe：%+v", result)
	}
}

func TestDispatcherRevokeSelf(t *testing.T) {
	e := newCtlEnv(t)
	other := testControllerID(t)
	keyText := func() string {
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(newTestKey(t).Signer.PublicKey())))
	}
	mine := "aistudio2api-controller-" + e.controller
	lines := []string{
		`command="` + DispatcherPath + `",restrict,port-forwarding ` + keyText() + " " + mine, // 这个主控：删
		"# 注释",
		keyText() + " " + mine + " \t", // 这个主控，末尾有空白：删
		keyText() + " aistudio2api-controller-" + other, // 别的主控：留
		keyText() + " user@example.com",                 // 用户自己的密钥：留
		keyText() + " " + mine + " backup-of-user",      // 注释中间有这个主控 ID：留
		keyText() + " " + mine + "-old",                 // 最后一个字段只是以它开头：留
		"",
		keyText(), // 没有注释：留
	}
	path := e.path(".ssh/authorized_keys")
	writeTestFile(t, path, strings.Join(lines, "\n")+"\n", 0o600)
	outside := e.outsideInstall()
	result := e.run("revoke-self "+e.controller, nil)
	if result.exit != 0 || result.stderr != "" || result.stdout != "" {
		t.Fatalf("revoke-self：%+v", result)
	}
	want := strings.Join([]string{lines[1], lines[3], lines[4], lines[5], lines[6], lines[7], lines[8]}, "\n") + "\n"
	if got, _ := readTestFile(t, path); got != want {
		t.Fatalf("revoke-self 之后：\n%s\n应为\n%s", got, want)
	}
	if mode := fileMode(t, path); mode != 0o600 {
		t.Fatalf("authorized_keys 的权限 %o", mode)
	}
	if matches, _ := filepath.Glob(e.path(".ssh/.authorized_keys*")); len(matches) != 0 {
		t.Fatalf("临时文件没删：%v", matches)
	}
	if changed := diffSnapshots(outside, e.outsideInstall()); len(changed) != 0 {
		t.Fatalf("安装目录外有变化：%v", changed)
	}
	// 再来一次：没有可删的，文件不动
	before := snapshot(t, e.install)
	if result := e.run("revoke-self "+e.controller, nil); result.exit != 0 {
		t.Fatalf("再 revoke-self：%+v", result)
	}
	if changed := diffSnapshots(before, snapshot(t, e.install)); len(changed) != 0 {
		t.Fatalf("没有可删的行时有变化：%v", changed)
	}
	// 没有 authorized_keys：什么也不做
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if result := e.run("revoke-self "+e.controller, nil); result.exit != 0 {
		t.Fatalf("没有 authorized_keys：%+v", result)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("不该建出 authorized_keys")
	}
}

// startProgram 把 /bin/sleep 复制到 path 并启动（命令行与 /proc/<pid>/exe 都在安装目录下）；测试结束时杀掉
func startProgram(t *testing.T, path string) *exec.Cmd {
	t.Helper()
	sleep, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Skipf("没有 /bin/sleep：%v", err)
	}
	writeTestFile(t, path, string(sleep), 0o755)
	command := exec.Command(path, "600")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		command.Process.Kill()
		command.Wait()
	})
	return command
}

// parseStatus 解析分发器 status 的输出
func parseStatus(t *testing.T, result ctlResult) CtlStatus {
	t.Helper()
	if result.exit != 0 || result.stderr != "" || strings.Count(result.stdout, "\n") != 1 {
		t.Fatalf("status：%+v", result)
	}
	status, err := ParseCtlStatus([]byte(result.stdout))
	if err != nil {
		t.Fatalf("解析 status：%v（%q）", err, result.stdout)
	}
	return status
}

func TestDispatcherStatus(t *testing.T) {
	e := newCtlEnv(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("没有 curl（status 用它查 /health），跳过")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	health := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	health.Listener = listener
	health.Start()
	defer health.Close()
	e.conf["NODE_PORT"] = strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	e.writeConf()

	program := startProgram(t, e.path("aistudio2api"))
	startProgram(t, e.path("runtime/camoufox/camoufox-bin"))
	writeTestFile(t, e.path("run/aistudio2api.pid"), strconv.Itoa(program.Process.Pid)+"\n", 0o644)
	writeTestFile(t, e.path("runtime/cluster/node.json"), "{}", 0o600)
	binary, _ := readTestFile(t, e.path("aistudio2api"))

	// 活着、/health 正常
	status := parseStatus(t, e.run("status", nil, "http_proxy=http://127.0.0.1:9", "HOME="+e.root))
	if !status.Alive || !status.Health || status.Starting || status.PID == nil || *status.PID != program.Process.Pid ||
		!status.NodeJSON || status.BinarySHA256 != sha256Hex([]byte(binary)) || status.CamoufoxProcs != 1 {
		t.Fatalf("活着且正常：%+v", status)
	}
	// 活着但 /health 没有回应 → starting
	health.Close()
	status = parseStatus(t, e.run("status", nil))
	if !status.Alive || status.Health || !status.Starting || status.PID == nil {
		t.Fatalf("活着但没有回应：%+v", status)
	}
	// pid 文件里的进程不是安装目录下的程序（测试进程自己）、不是数字、不存在的进程 → 没活着
	for name, content := range map[string]string{
		"别的程序":  strconv.Itoa(os.Getpid()),
		"不是数字":  "12a",
		"命令替换":  "$(id)",
		"0":     "0",
		"空文件":   "",
		"不存在的号": "999999999",
	} {
		writeTestFile(t, e.path("run/aistudio2api.pid"), content, 0o644)
		status = parseStatus(t, e.run("status", nil))
		if status.Alive || status.PID != nil || status.Starting {
			t.Fatalf("%s：%+v", name, status)
		}
	}
	// 没有 pid 文件 → 没活着；进程退出后同样
	if err := os.Remove(e.path("run/aistudio2api.pid")); err != nil {
		t.Fatal(err)
	}
	status = parseStatus(t, e.run("status", nil))
	if status.Alive || status.PID != nil || status.Starting || status.Health {
		t.Fatalf("没有 pid 文件：%+v", status)
	}
	writeTestFile(t, e.path("run/aistudio2api.pid"), strconv.Itoa(program.Process.Pid), 0o644)
	program.Process.Kill()
	program.Wait()
	status = parseStatus(t, e.run("status", nil))
	if status.Alive || status.PID != nil {
		t.Fatalf("进程已退出：%+v", status)
	}
	// 没有程序与 node.json
	if err := os.Remove(e.path("aistudio2api")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.path("runtime/cluster/node.json")); err != nil {
		t.Fatal(err)
	}
	status = parseStatus(t, e.run("status", nil))
	if status.BinarySHA256 != "" || status.NodeJSON {
		t.Fatalf("没有程序与 node.json：%+v", status)
	}
}

// shellCode 去掉脚本的注释与单引号（含 $'…'）里的内容，留下 bash 会展开的部分（双引号里的照留，只把其中的 < > 换成 _；
// 双引号里的 $( … ) 按引号外的规则处理，其中的单引号同样去掉）
func shellCode(script string) string {
	const (
		normal = iota
		single
		ansi
		double
		comment
	)
	type frame struct {
		state int
		depth int // 双引号里的 $( … ) 中未配对的 (
	}
	var out strings.Builder
	stack := []frame{{state: normal}}
	previous := byte('\n')
	for i := 0; i < len(script); i++ {
		c := script[i]
		top := &stack[len(stack)-1]
		switch top.state {
		case normal:
			switch {
			case c == '\\' && i+1 < len(script):
				out.WriteByte(c)
				i++
				c = script[i]
				out.WriteByte(c)
			case c == '#' && (previous == '\n' || previous == ' ' || previous == '\t' || previous == ';'):
				stack = append(stack, frame{state: comment})
				continue
			case c == '$' && i+1 < len(script) && script[i+1] == '\'':
				out.WriteString("$'")
				i++
				c = '\''
				stack = append(stack, frame{state: ansi})
			case c == '\'':
				out.WriteByte(c)
				stack = append(stack, frame{state: single})
			case c == '"':
				out.WriteByte(c)
				stack = append(stack, frame{state: double})
			case c == '(' && len(stack) > 1:
				out.WriteByte(c)
				top.depth++
			case c == ')' && len(stack) > 1:
				out.WriteByte(c)
				if top.depth == 0 {
					stack = stack[:len(stack)-1]
				} else {
					top.depth--
				}
			default:
				out.WriteByte(c)
			}
		case single:
			if c == '\'' {
				out.WriteByte(c)
				stack = stack[:len(stack)-1]
			} else if c == '\n' {
				out.WriteByte(c)
			}
		case ansi:
			if c == '\\' && i+1 < len(script) {
				i++
				continue
			}
			if c == '\'' {
				out.WriteByte(c)
				stack = stack[:len(stack)-1]
			}
		case double:
			// 双引号里的 < 与 > 不是重定向：换成 _，免得后面的检查当成重定向
			if c == '<' || c == '>' {
				out.WriteByte('_')
			} else {
				out.WriteByte(c)
			}
			switch {
			case c == '\\' && i+1 < len(script):
				i++
				c = script[i]
				out.WriteByte(c)
			case c == '$' && i+1 < len(script) && script[i+1] == '(':
				i++
				c = '('
				out.WriteByte(c)
				stack = append(stack, frame{state: normal})
			case c == '"':
				stack = stack[:len(stack)-1]
			}
		case comment:
			if c != '\n' {
				continue
			}
			out.WriteByte(c)
			stack = stack[:len(stack)-1]
		}
		previous = c
	}
	return out.String()
}

func TestDispatcherStatic(t *testing.T) {
	sshtest.RequireBash(t, false)
	script := string(DispatcherScript)
	lines := strings.Split(script, "\n")
	if lines[0] != "#!/bin/bash" {
		t.Fatalf("第一行 %q", lines[0])
	}
	// 第一条命令是 set -euo pipefail
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if trimmed != "set -euo pipefail" {
			t.Fatalf("第一条命令是 %q", trimmed)
		}
		break
	}
	// 紧接着是 umask 077（附录 A 启动第 1 步）：各命令最后都会 chmod 600，但 stdin 写进临时文件的那段时间（其中有代理凭据、
	// PROXY_API_KEY 与节点令牌）只靠它；TestDispatcherTempFilesPrivate 另从行为上核对
	if !regexp.MustCompile("(?m)^set -euo pipefail\numask 077\n").MatchString(script) {
		t.Fatal("set -euo pipefail 之后应紧接 umask 077")
	}
	// bash -n
	path := filepath.Join(t.TempDir(), "cluster-ctl.sh")
	writeTestFile(t, path, script, 0o644)
	if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("bash -n：%v\n%s", err, out)
	}

	code := shellCode(script)
	codeLines := strings.Split(code, "\n")
	// 不用 eval、不 source（也不用 . 读文件）、不 export。. 与 source 可以出现在命令开头的任何位置：行首、; && || 之后、命令
	// 替换或子 shell 的 ( 之后、花括号组的 { 之后、! 之后、关键字与 builtin、command 之后（不认单独的 |：wipe 的 case 标签
	// "" | . | .. 里有）；导出也可以不写 export：declare、typeset、local、readonly 带 -x（可与别的选项连写、可在别的选项之后），
	// 或者 set -a、set -o allexport 把之后赋值的变量全部导出
	statement := `(^|;|&&|\|\||\$?\(|\{|!|\bthen|\bdo|\belse|\bif|\belif|\bwhile|\buntil|\bbuiltin|\bcommand)\s*`
	for pattern, what := range map[string]string{
		`(^|[^A-Za-z0-9_-])eval([^A-Za-z0-9_-]|$)`:                                         "eval",
		statement + `(source|\.)\s`:                                                        "source 或 .",
		`(^|[^A-Za-z0-9_-])export([^A-Za-z0-9_-]|$)`:                                       "export",
		`(^|[^A-Za-z0-9_-])(declare|typeset|local|readonly)(\s+-[A-Za-z]+)*\s+-[A-Za-z]*x`: "declare -x 一类",
		`(^|[^A-Za-z0-9_-])set(\s+[-+][A-Za-z]+)*\s+(-[A-Za-z]*a|-o\s+allexport)`:          "set -a 或 set -o allexport",
		`(^|[^A-Za-z0-9_])BASH_ENV`:                                                        "BASH_ENV",
	} {
		re := regexp.MustCompile(pattern)
		for number, line := range codeLines {
			if re.MatchString(line) {
				t.Fatalf("第 %d 行用了 %s：%q", number+1, what, lines[number])
			}
		}
	}
	// shellCode 去掉了单引号里的内容，可有的单引号字符串之后会被当成代码执行，上面的检查看不到：trap 的动作、sh -c 的参数、
	// python3 -c 的程序与 sed 的脚本。这几处对原始的行查（只跳过整行注释）：trap 只能是固定的四行；不用 sh -c 一类；
	// python3 只跑 NODE_JSON_CHECK，它只导入 json、re、sys，不读文件、不执行字符串；sed 只用 s/…/…/ 加 g 或 p（没有
	// e、w 等会执行命令或写文件的写法）
	allowedTrap := map[string]bool{`trap 'on_error "$LINENO"' ERR`: true, `trap cleanup EXIT`: true, `trap '' HUP PIPE`: true,
		`trap - HUP PIPE`: true}
	trapCall := regexp.MustCompile(`(^|[^A-Za-z0-9_])trap(\s|$)`)
	shellC := regexp.MustCompile(`(^|[^A-Za-z0-9_-])(ba|da|k|z)?sh(\s+([-+]o\s+[a-z]+|--[a-z-]+|[-+][A-Za-z]+))*\s+-[A-Za-z]*c`)
	allowedPython := make(map[string]bool)
	for _, line := range []string{
		`if ! command -v python3 >/dev/null 2>&1; then`,
		`fail 70 "节点上没有 python3，校验不了 node.json"`,
		`field="$(python3 -I -c "$NODE_JSON_CHECK" "$CONTROLLER_ID" <"$in" 2>/dev/null)" || rc=$?`,
	} {
		allowedPython[line] = true
	}
	sedCall := regexp.MustCompile(`(^|[^A-Za-z0-9_-])sed(\s|$)`)
	sedScript := regexp.MustCompile(`(^|[^A-Za-z0-9_-])sed -n?E 's/[^/']*/[^/']*/[gp]*'([^|)]*)`)
	traps, pythons := 0, 0
	for number, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if trapCall.MatchString(line) {
			traps++
			if !allowedTrap[trimmed] {
				t.Fatalf("第 %d 行的 trap 不是固定的四种之一：%q", number+1, line)
			}
		}
		if shellC.MatchString(line) {
			t.Fatalf("第 %d 行用了 sh -c 一类：%q", number+1, line)
		}
		if strings.Contains(line, "python") {
			pythons++
			if !allowedPython[trimmed] {
				t.Fatalf("第 %d 行调用了 python：%q", number+1, line)
			}
		}
		// 每处 sed 只有一段脚本：紧跟在 sed -E 或 sed -nE 之后的单引号里，之后到 | 或 ) 为止不再有选项（免得 -e、-f 再带一段）
		calls, scripts := sedCall.FindAllString(line, -1), sedScript.FindAllStringSubmatch(line, -1)
		if len(calls) != len(scripts) {
			t.Fatalf("第 %d 行的 sed 不是 sed -E 's/…/…/[gp]' 的写法：%q", number+1, line)
		}
		for _, match := range scripts {
			if regexp.MustCompile(`\s-`).MatchString(match[2]) {
				t.Fatalf("第 %d 行的 sed 在脚本之后还有选项：%q", number+1, line)
			}
		}
	}
	if traps != len(allowedTrap) || pythons != len(allowedPython) {
		t.Fatalf("trap 有 %d 处（应为 %d），提到 python 的有 %d 行（应为 %d）", traps, len(allowedTrap), pythons, len(allowedPython))
	}
	nodeJSONStart := strings.Index(script, "\nNODE_JSON_CHECK='\n")
	if nodeJSONStart < 0 || strings.Count(script, "NODE_JSON_CHECK=") != 1 {
		t.Fatal("找不到 NODE_JSON_CHECK 的赋值")
	}
	nodeJSONCheck, _, found := strings.Cut(script[nodeJSONStart+len("\nNODE_JSON_CHECK='\n"):], "\n'\n")
	if !found || strings.Contains(nodeJSONCheck, "'") {
		t.Fatal("找不到 NODE_JSON_CHECK 的结尾")
	}
	if imports := regexp.MustCompile(`\b(import|from)\b`).FindAllString(nodeJSONCheck, -1); len(imports) != 1 ||
		!strings.Contains("\n"+nodeJSONCheck, "\nimport json, re, sys\n") {
		t.Fatalf("NODE_JSON_CHECK 应只有一处导入 import json, re, sys：%q", imports)
	}
	if word := regexp.MustCompile(`\b(exec|eval|compile|open|__import__|importlib|__builtins__|builtins|getattr|globals|` +
		`locals|vars|modules|os|subprocess|system|popen|breakpoint|input)\b`).FindString(nodeJSONCheck); word != "" {
		t.Fatalf("NODE_JSON_CHECK 用了 %s", word)
	}
	// PATH 只有两处赋值：固定的，与 conf 的前缀加固定的；另有交给 start.sh 的 env -i … PATH=/usr/bin:/bin
	pathAssign := regexp.MustCompile(`(^|[^A-Za-z0-9_])PATH=`)
	allowedPath := map[string]bool{
		`PATH=/usr/bin:/bin:/usr/sbin:/sbin`:                                                                          true,
		`PATH="$TEST_PATH_PREFIX:/usr/bin:/bin:/usr/sbin:/sbin"`:                                                      true,
		`exec env -i HOME="$INSTALL_DIR" LOGNAME="$NODE_USER" USER="$NODE_USER" SHELL=/bin/bash PATH=/usr/bin:/bin \`: true,
	}
	pathLines := 0
	for number, line := range codeLines {
		if !pathAssign.MatchString(line) {
			continue
		}
		pathLines++
		if !allowedPath[strings.TrimSpace(line)] {
			t.Fatalf("第 %d 行给 PATH 赋值：%q", number+1, lines[number])
		}
	}
	if pathLines != len(allowedPath) {
		t.Fatalf("PATH 赋值有 %d 处", pathLines)
	}
	// 变量引用：除 SSH_ORIGINAL_COMMAND 与 bash 自己的 BASHPID、LINENO、BASH_REMATCH 外，只引用脚本自己赋值或声明的变量；
	// 环境里常见的变量一个也不引用
	assigned := map[string]bool{}
	for _, match := range regexp.MustCompile(`(?m)(?:^|[\s;(])([A-Za-z_][A-Za-z0-9_]*)\+?=`).FindAllStringSubmatch(code, -1) {
		assigned[match[1]] = true
	}
	for _, match := range regexp.MustCompile(`(?m)^\s*local\s+(.*)$`).FindAllStringSubmatch(code, -1) {
		for _, word := range strings.Fields(match[1]) {
			if name, _, _ := strings.Cut(word, "="); regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(name) {
				assigned[name] = true
			}
		}
	}
	for _, match := range regexp.MustCompile(`\b(?:for|read\s+(?:-[a-z]+\s+)*)\s*([A-Za-z_][A-Za-z0-9_]*)`).FindAllStringSubmatch(code, -1) {
		assigned[match[1]] = true
	}
	environment := []string{"HOME", "USER", "LOGNAME", "SHELL", "PATH", "PWD", "OLDPWD", "TMPDIR", "IFS", "LANG", "LANGUAGE",
		"LC_ALL", "LC_CTYPE", "TZ", "LD_LIBRARY_PATH", "LD_PRELOAD", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "TERM",
		"MAIL", "CONF_PATH", "BASH_ENV", "ENV", "CDPATH", "http_proxy", "https_proxy"}
	for _, name := range environment {
		delete(assigned, name)
	}
	allowed := map[string]bool{"SSH_ORIGINAL_COMMAND": true, "BASHPID": true, "LINENO": true, "BASH_REMATCH": true}
	reference := regexp.MustCompile(`\$\{?[#!]?([A-Za-z_][A-Za-z0-9_]*)`)
	for number, line := range codeLines {
		for _, match := range reference.FindAllStringSubmatch(line, -1) {
			if !assigned[match[1]] && !allowed[match[1]] {
				t.Fatalf("第 %d 行引用了不是脚本自己的变量 %s：%q", number+1, match[1], lines[number])
			}
		}
	}
	if !strings.Contains(code, `CMD="${SSH_ORIGINAL_COMMAND-}"`) || strings.Count(code, "SSH_ORIGINAL_COMMAND") != 1 {
		t.Fatal("SSH_ORIGINAL_COMMAND 应只在一处读取")
	}
	// 写到的路径只在安装目录里（相对路径，或 conf 给的 AUTHORIZED_KEYS）：只有一处 cd，到 INSTALL_DIR；绝对路径的字面量只有
	// 固定的几个，且都不是写的目标；重定向的目标只有 /dev/null、相对路径与脚本自己的临时文件变量
	if cds := regexp.MustCompile(`(^|[\s;!])cd\s`).FindAllString(code, -1); len(cds) != 1 ||
		!strings.Contains(code, `if ! cd "$INSTALL_DIR" 2>/dev/null; then`) {
		t.Fatalf("cd 应只有一处、到 INSTALL_DIR：%v", cds)
	}
	if strings.Index(code, `cd "$INSTALL_DIR"`) > strings.Index(code, "cmd_status() {") {
		t.Fatal("cd 应在各命令之前")
	}
	absolute := regexp.MustCompile(`(^|[\s=:"(<>])(/[A-Za-z0-9._/-]*)`)
	allowedAbsolute := map[string]bool{"/usr/bin": true, "/bin": true, "/usr/sbin": true, "/sbin": true, "/bin/bash": true,
		"/dev/null": true, "/proc/": true, "/health": true, "/cluster-ctl.conf": true, "//127.0.0.1": true}
	// 紧跟在 "$变量" 之后的 / 是相对那个变量的路径（如 "$staging"/tools/*），不算绝对路径
	quotedVariable := regexp.MustCompile(`"\$\{?[A-Za-z_][A-Za-z0-9_]*\}?"$`)
	for number, line := range codeLines {
		for _, match := range absolute.FindAllStringSubmatchIndex(line, -1) {
			path := line[match[4]:match[5]]
			if quotedVariable.MatchString(line[:match[4]]) || allowedAbsolute[path] {
				continue
			}
			t.Fatalf("第 %d 行有绝对路径 %s：%q", number+1, path, lines[number])
		}
	}
	redirect := regexp.MustCompile(`(?:^|[^0-9&<>])[0-9]?>>?\s*("[^"]*"|[^\s;&|)]+)`)
	writeVars := regexp.MustCompile(`^"\$(log|archive|tmp|in)"$`)
	for number, line := range codeLines {
		for _, match := range redirect.FindAllStringSubmatch(line, -1) {
			target := match[1]
			if strings.HasPrefix(target, "&") || strings.HasPrefix(target, "=") || target == "/dev/null" ||
				writeVars.MatchString(target) {
				continue
			}
			if !regexp.MustCompile(`^[A-Za-z0-9._-][A-Za-z0-9._/-]*$`).MatchString(target) {
				t.Fatalf("第 %d 行重定向到 %s：%q", number+1, target, lines[number])
			}
		}
	}
	// 分发器认的命令与 ValidateArgs 的一致（CTL4）
	start := strings.Index(code, "case \"$VERB\" in")
	end := strings.Index(code[start:], "esac")
	block := strings.ReplaceAll(code[start:start+end], "\\\n", " ")
	labels := regexp.MustCompile(`(?m)^\s*([a-z-]+(?:\s*\|\s*\\?\s*[a-z-]+)*)\)`).FindAllStringSubmatch(block, -1)
	var verbs []string
	for _, label := range labels {
		for _, verb := range strings.Split(label[1], "|") {
			verb = strings.TrimSpace(strings.Trim(strings.TrimSpace(verb), "\\"))
			if verb != "" {
				verbs = append(verbs, verb)
			}
		}
	}
	var want []string
	for verb := range verbArgPatterns {
		want = append(want, string(verb))
	}
	sort.Strings(verbs)
	sort.Strings(want)
	if !reflect.DeepEqual(verbs, want) {
		t.Fatalf("分发器认的命令 %v，ValidateArgs 认的 %v", verbs, want)
	}
}

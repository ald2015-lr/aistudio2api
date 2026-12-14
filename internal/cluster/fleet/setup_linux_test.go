package fleet

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
)

// root 装机脚本在桩命令下的运行（规格测试 5.6–5.8a）：渲染时 Test.PathPrefix 指向桩命令的目录（rootScriptStubs 里的每个命令都
// 有桩，系统里真的有的 sshd 等从不会被调用），Test.Root 指向临时目录里的假根。脚本经 sshtest.Bash 降权运行：测试进程是 root
// 时整个临时目录交给 65534、以 65534 跑，从不以 root 跑（§0.4）

// rootSetupStub 为所有桩命令共用的脚本（按自己的文件名区分）：每次调用都记下参数（参数个数加各参数，NUL 分隔）与 stdin 的指向；
// install 只做文件效果（建目录、复制、改权限，不改属主），chown、useradd、usermod、locale-gen、ufw allow、sudo 只记录，systemctl
// 只记录（有控制文件时 reload 失败）；apt-cache policy、locale -a、id、stat -c %U、sshd -T、ufw status 按控制文件回答（stat -c %a
// 执行真的 stat），要读的输出都以 exec 交给 cat 或 sed（管道的读端提前退出时 SIGPIPE 照样传到管道里）；装了中文语言包的机器上
// apt-cache（GNU gettext）与 ufw（Python gettext）按各自的规则从 LANGUAGE、LC_ALL、LC_MESSAGES、LANG 选语言，选到中文时输出
// 译文；ls 记下最后一个参数（目录）当时的权限再执行真的 ls；runuser -u <用户> -- <命令…> 以当前用户执行命令，执行前后各记一次
// 最后一个参数（目录）下的清单
const rootSetupStub = `#!/bin/bash
set -u
name="${0##*/}"
rec='@RECORDS@'
ctl='@CONTROL@'
{ printf '%d\0' "$(($# + 1))"; printf '%s\0' "$name" "$@"; } >>"$rec/calls"
printf '%s %s\n' "$name" "$(readlink "/proc/$$/fd/0" 2>/dev/null || echo unknown)" >>"$rec/stdin"
listing() { find "$1" -mindepth 1 -printf '%P %y %m %s %i %T@\n' | LC_ALL=C sort; }
# GNU gettext：LC_ALL、LC_MESSAGES、LANG 里第一个非空的为 C 或 POSIX 时不翻译，否则先看 LANGUAGE
gnu_lang() {
	local locale="${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}"
	case "$locale" in "" | C | POSIX) echo C ;; *) echo "${LANGUAGE:-$locale}" ;; esac
}
# Python gettext：LANGUAGE、LC_ALL、LC_MESSAGES、LANG 里第一个非空的
python_lang() { echo "${LANGUAGE:-${LC_ALL:-${LC_MESSAGES:-${LANG:-C}}}}"; }
case "$name" in
apt-get)
	if [[ -f "$ctl/apt-get.cat" ]]; then cat >/dev/null; fi
	;;
apt-cache)
	if [[ "$(gnu_lang)" == zh* ]]; then
		exec sed -e 's/Installed:/已安装：/' -e 's/Candidate:/候选：/' -e 's/Version table:/版本列表：/' "$ctl/apt-cache.out"
	fi
	exec cat "$ctl/apt-cache.out"
	;;
locale)
	files=("$ctl/locale.out")
	if [[ -f "$rec/locale-generated" ]]; then files+=("$rec/locale-generated"); fi
	exec cat -- "${files[@]}"
	;;
systemctl)
	if [[ "${1-}" == reload && -f "$ctl/systemctl-reload.exit" ]]; then
		echo "Failed to reload ${2-}.service: Unit ${2-}.service not loaded." >&2
		exit "$(cat "$ctl/systemctl-reload.exit")"
	fi
	;;
ls)
	find "${*: -1}" -maxdepth 0 -printf '%m\n' >>"$rec/ls-mode"
	# 有控制文件 ls-plant 时，目录已收成 700 之后的那次 ls 之前往里放一个文件（模拟两次检查之间被放进了东西）
	if [[ -f "$ctl/ls-plant" && "$(find "${*: -1}" -maxdepth 0 -printf '%m')" == 700 ]]; then : >"${*: -1}/planted"; fi
	PATH=/usr/bin:/bin
	exec ls "$@"
	;;
locale-gen)
	printf '%s\n' "${1-}" | sed 's/UTF-8/utf8/' >>"$rec/locale-generated"
	;;
id)
	if [[ -f "$ctl/id.exists" ]]; then echo 999; else echo "id: '${2-}': no such user" >&2; exit 1; fi
	;;
install)
	directory=0 mode="" args=()
	while (($#)); do
		case "$1" in
		-d) directory=1 ;;
		-o | -g) shift ;;
		-m) mode="$2"; shift ;;
		*) args+=("$1") ;;
		esac
		shift
	done
	if ((directory)); then
		for target in "${args[@]}"; do mkdir -p -- "$target"; [[ -z "$mode" ]] || chmod "$mode" -- "$target"; done
	else
		cp -- "${args[0]}" "${args[1]}"; [[ -z "$mode" ]] || chmod "$mode" -- "${args[1]}"
	fi
	;;
stat)
	if [[ "${2-}" == %a ]]; then
		PATH=/usr/bin:/bin
		exec stat "$@"
	fi
	path="${3-}" owner=root
	if [[ -f "$ctl/stat-owner" ]]; then
		while IFS=$'\t' read -r entry value; do if [[ "$entry" == "$path" ]]; then owner="$value"; fi; done <"$ctl/stat-owner"
	fi
	echo "$owner"
	;;
sshd)
	case "${1-}" in
	-t) if [[ -f "$ctl/sshd-t.exit" ]]; then exit "$(cat "$ctl/sshd-t.exit")"; fi ;;
	-T) exec cat "$ctl/sshd-T.out" ;;
	esac
	;;
ufw)
	if [[ "${1-}" == status ]]; then
		if [[ "$(python_lang)" == zh* ]]; then
			exec sed -e 's/^Status: active/状态：激活/' -e 's/^Status: inactive/状态：不活动/' "$ctl/ufw-status.out"
		fi
		exec cat "$ctl/ufw-status.out"
	fi
	;;
runuser)
	if [[ "${1-}" != -u || "${3-}" != -- ]]; then echo "runuser 桩：参数不对" >&2; exit 2; fi
	shift 3
	target="${*: -1}"
	n=0
	while [[ -e "$rec/runuser-before.$n" ]]; do n=$((n + 1)); done
	listing "$target" >"$rec/runuser-before.$n"
	rc=0
	"$@" || rc=$?
	listing "$target" >"$rec/runuser-after.$n"
	exit "$rc"
	;;
esac
exit 0
`

// rootSetupPackages 为附录 B 的软件包（额外字体之前）
var rootSetupPackages = []string{"ca-certificates", "curl", "tar", "gzip", "cron", "util-linux", "procps", "iproute2", "locales",
	"fontconfig", "python3", "sqlite3", "earlyoom", "sysstat", "libgtk-3-0", "libasound2", "libnss3", "libdbus-glib-1-2",
	"libxtst6", "libxrandr2", "libgbm1", "libxkbcommon0", "libpango-1.0-0", "libcairo2", "libxcomposite1", "libxdamage1",
	"libxfixes3", "fonts-liberation"}

// aptCommand 为 apt-get 的固定参数
var aptCommand = []string{"apt-get", "-y", "-q", "-o", "DPkg::Lock::Timeout=600", "-o", "Dpkg::Options::=--force-confdef",
	"-o", "Dpkg::Options::=--force-confold"}

// runuserBodyPrefix 为 authorized-key 子步骤里交给 runuser 的脚本的开头
const runuserBodyPrefix = "\n  set -euo pipefail; umask 077; cd -- \"$1\"\n"

// rootSetupEnv 为一套 root 装机脚本的测试环境（整个在 base 下，运行时交给 sshtest.Bash）
type rootSetupEnv struct {
	t       *testing.T
	base    string // 临时目录（脚本的工作目录）
	root    string // Test.Root：假根
	stubs   string // Test.PathPrefix：桩命令
	records string // 桩命令的记录
	control string // 给桩命令的控制文件
	params  RootSetupParams
	env     []string // 脚本进程另外的环境变量（如节点会话带来的 LANG）
}

// rootSetupResult 为一次运行的结果
type rootSetupResult struct {
	stdout, stderr string
	exit           int
	report         RootSetupReport
	calls          [][]string          // 桩命令的调用（runuser 的脚本换成 BODY）
	stdin          map[string][]string // 命令 → 每次调用时 stdin 的指向
}

// newRootSetupEnv 建一套环境：桩命令、控制文件的默认回答（earlyoom 有候选版本、没有生成过语言环境、sshd -T 认可关闭 root
// 密码登录、ufw 没有启用）、假根里的 etc/default/sysstat 与 etc/ssh/sshd_config.d；参数为目录不存在、两个可选项都不勾
func newRootSetupEnv(t *testing.T) *rootSetupEnv {
	t.Helper()
	sshtest.RequireBash(t, true)
	base, err := os.MkdirTemp("", "aistudio2api-rootsetup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if base, err = filepath.EvalSymlinks(base); err != nil {
		t.Fatal(err)
	}
	if !validScriptPath(base) {
		t.Skip("临时目录的路径含脚本路径不允许的字符，跳过")
	}
	e := &rootSetupEnv{t: t, base: base, root: filepath.Join(base, "root"), stubs: filepath.Join(base, "stubs"),
		records: filepath.Join(base, "records"), control: filepath.Join(base, "control")}
	for _, dir := range []string{e.root, e.stubs, e.records, e.control, filepath.Join(e.root, "etc", "ssh", "sshd_config.d")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := strings.NewReplacer("@RECORDS@", e.records, "@CONTROL@", e.control).Replace(rootSetupStub)
	for _, name := range rootScriptStubs {
		writeTestFile(t, filepath.Join(e.stubs, name), stub, 0o755)
	}
	e.control1("apt-cache.out", "earlyoom:\n  Installed: (none)\n  Candidate: 1.6.2-1\n  Version table:\n     1.6.2-1 500\n")
	e.control1("locale.out", "C\nC.utf8\nPOSIX\n")
	e.control1("sshd-T.out", "port 22\npermitrootlogin without-password\npubkeyauthentication yes\n")
	e.control1("ufw-status.out", "Status: inactive\n")
	writeTestFile(t, filepath.Join(e.root, "etc", "default", "sysstat"), "# sysstat 的设置\nENABLED=\"false\"\nHISTORY=7\n", 0o644)
	e.params = testRootSetupParams(t)
	e.params.Test = TestHooks{Root: e.root, PathPrefix: e.stubs}
	return e
}

// control1 写一个控制文件
func (e *rootSetupEnv) control1(name, content string) {
	e.t.Helper()
	writeTestFile(e.t, filepath.Join(e.control, name), content, 0o644)
}

// dir 返回假根里的安装目录；lib 返回假根里分发器的目录
func (e *rootSetupEnv) dir() string { return e.root + e.params.InstallDir }
func (e *rootSetupEnv) lib() string {
	return filepath.Join(e.root, "usr", "local", "lib", "aistudio2api")
}

// ak 返回假根里的 authorized_keys
func (e *rootSetupEnv) ak() string { return filepath.Join(e.dir(), ".ssh", "authorized_keys") }

// seedOurs 把安装目录建成节点用户已有的（stat 桩回答节点用户），节点用户也已存在
func (e *rootSetupEnv) seedOurs() {
	e.t.Helper()
	if err := os.MkdirAll(e.dir(), 0o750); err != nil {
		e.t.Fatal(err)
	}
	e.control1("stat-owner", e.dir()+"\t"+e.params.NodeUser+"\n")
	e.control1("id.exists", "")
	e.params.InstallDirState = InstallDirOurs
}

// run 渲染并运行脚本（降权），返回结果；上一次的调用记录先清掉（生成过的语言环境留着）
func (e *rootSetupEnv) run() rootSetupResult {
	e.t.Helper()
	script, err := RenderRootSetup(e.params)
	if err != nil {
		e.t.Fatalf("RenderRootSetup：%v", err)
	}
	entries, err := os.ReadDir(e.records)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "locale-generated" {
			if err := os.Remove(filepath.Join(e.records, entry.Name())); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	env := append([]string{"PATH=/usr/bin:/bin", "HOME=" + e.base}, e.env...)
	stdout, stderr, exit := sshtest.Bash(e.t, script, env, e.base, true)
	result := rootSetupResult{stdout: string(stdout), stderr: string(stderr), exit: exit,
		report: ParseRootSetupOutput(stdout), stdin: map[string][]string{}}
	result.calls = e.readCalls()
	text, _ := readTestFile(e.t, filepath.Join(e.records, "stdin"))
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		if name, target, ok := strings.Cut(line, " "); ok {
			result.stdin[name] = append(result.stdin[name], target)
		}
	}
	return result
}

// readCalls 读桩命令的调用记录（每条：参数个数，NUL，各参数各以 NUL 结尾）；runuser 的脚本核对开头后换成 BODY
func (e *rootSetupEnv) readCalls() [][]string {
	e.t.Helper()
	data, _ := readTestFile(e.t, filepath.Join(e.records, "calls"))
	var calls [][]string
	fields := strings.Split(data, "\x00")
	for index := 0; index < len(fields)-1; {
		count, err := strconv.Atoi(fields[index])
		if err != nil || index+1+count > len(fields)-1 {
			e.t.Fatalf("调用记录的格式不对：%q", data)
		}
		call := slices.Clone(fields[index+1 : index+1+count])
		if call[0] == "runuser" && len(call) > 6 {
			if !strings.HasPrefix(call[6], runuserBodyPrefix) {
				e.t.Fatalf("交给 runuser 的脚本不对：%q", call[6])
			}
			call[6] = "BODY"
		}
		calls = append(calls, call)
		index += 1 + count
	}
	return calls
}

// listing 返回 dir 下的清单（与 runuser 桩同样的写法）
func listing(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("find", dir, "-mindepth", "1", "-printf", "%P %y %m %s %i %T@\n").Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(out), "\n")
	sort.Strings(lines)
	return strings.Join(lines, "")
}

// treeFiles 返回 root 下每个文件与目录的内容（目录为空）与权限（与修改时间、inode 无关：比较两次运行写出的结果）
func treeFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += " " + string(data)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			value += " -> " + target
		}
		files[strings.TrimPrefix(path, root)] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// expectFile 核对文件的内容与权限
func expectFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("%s：%v", filepath.Base(path), err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != mode || string(data) != content {
		t.Fatalf("%s 为 %v %q，要 %v %q", filepath.Base(path), info.Mode(), data, mode, content)
	}
}

// expectAbsent 核对文件不存在
func expectAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s 不应存在（%v）", filepath.Base(path), err)
	}
}

// expectStdinIsolated 核对 runuser 之外的每个桩命令的 stdin 都是 /dev/null（脚本以 main </dev/null 执行，D57）
func expectStdinIsolated(t *testing.T, result rootSetupResult) {
	t.Helper()
	if len(result.stdin) == 0 {
		t.Fatal("没有 stdin 的记录")
	}
	for name, targets := range result.stdin {
		for _, target := range targets {
			if name != "runuser" && target != "/dev/null" {
				t.Fatalf("%s 的 stdin 是 %s，不是 /dev/null", name, target)
			}
		}
	}
}

// installCalls 返回 apt-get update 到 sysstat 的调用（locale -a 之后是否调用 locale-gen 由 generate 决定）
func (e *rootSetupEnv) installCalls(generate bool) [][]string {
	install := append(slices.Clone(aptCommand), "install", "--no-install-recommends")
	install = append(append(install, rootSetupPackages...), e.params.ExtraFonts...)
	calls := [][]string{
		append(slices.Clone(aptCommand), "update"),
		{"apt-cache", "policy", "earlyoom"},
		install,
		{"systemctl", "enable", "--now", "cron"},
		{"locale", "-a"},
	}
	if generate {
		calls = append(calls, []string{"locale-gen", e.params.WantLocale})
	}
	return append(calls,
		[]string{"install", "-d", "-m", "0755", filepath.Join(e.root, "etc", "default")},
		[]string{"systemctl", "enable", "earlyoom"},
		[]string{"systemctl", "restart", "earlyoom"},
		[]string{"systemctl", "enable", "--now", "sysstat"},
		[]string{"id", "-u", e.params.NodeUser},
	)
}

// keyCalls 返回 dispatcher 与 authorized-key 子步骤的调用
func (e *rootSetupEnv) keyCalls() [][]string {
	lib := e.lib()
	return [][]string{
		{"install", "-d", "-o", "root", "-g", "root", "-m", "0755", lib},
		{"install", "-o", "root", "-g", "root", "-m", "0755", lib + "/cluster-ctl.new", lib + "/cluster-ctl"},
		{"chown", "root:root", lib + "/cluster-ctl.conf.new"},
		{"runuser", "-u", e.params.NodeUser, "--", "bash", "-c", "BODY", "aistudio2api-ak", e.dir()},
	}
}

// expectCalls 核对调用的顺序与参数
func expectCalls(t *testing.T, got, want [][]string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		var text strings.Builder
		for index := range max(len(got), len(want)) {
			var g, w []string
			if index < len(got) {
				g = got[index]
			}
			if index < len(want) {
				w = want[index]
			}
			mark := "  "
			if !slices.Equal(g, w) {
				mark = "≠ "
			}
			text.WriteString(mark + strings.Join(g, " ") + "\n   要 " + strings.Join(w, " ") + "\n")
		}
		t.Fatalf("调用不对：\n%s", text.String())
	}
}

// expectSteps 核对 @@STEP 的顺序
func expectSteps(t *testing.T, result rootSetupResult, want ...string) {
	t.Helper()
	if !slices.Equal(result.report.Steps, want) {
		t.Fatalf("子步骤为 %q，要 %q（退出码 %d，stderr %q）", result.report.Steps, want, result.exit, result.stderr)
	}
}

// baseSteps 为两个可选项都不勾时到 key-installed 为止的子步骤
var baseSteps = []string{"apt-update", "earlyoom-candidate", "apt-install", "locale", "earlyoom", "sysstat", "user", "dispatcher",
	"authorized-key", "key-installed"}

// randomKeyLine 返回一行看起来真实的 authorized_keys（运行时生成的 ed25519 公钥），options 与 comment 照写
func randomKeyLine(t *testing.T, options, comment string) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	line := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(key.Marshal()) + " " + comment
	if options != "" {
		line = options + " " + line
	}
	return line
}

// TestRootSetupStubRun 附录 B 的命令顺序（apt 的参数与软件包清单）、写出的文件（earlyoom 逐字节相同、sysstat 打开、分发器与
// 嵌入的逐字节相同、conf 没有 TEST_PATH_PREFIX、authorized_keys 只有一行受限密钥且 0600）、@@STEP 的顺序、可选步骤只在勾选时
// 执行；安装目录下的一切都经 runuser 桩写；再跑一次是幂等的（id 成功时不 useradd，ours 时不 install -d 安装目录，文件相同）；
// 预检之后目录状态变了时退出 22
func TestRootSetupStubRun(t *testing.T) {
	e := newRootSetupEnv(t)
	dir, lib := e.dir(), e.lib()

	// 第一次：目录不存在、用户不存在、两个可选项都不勾
	result := e.run()
	if result.exit != 0 {
		t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectSteps(t, result, append(slices.Clone(baseSteps), "done")...)
	want := e.installCalls(true)
	want = append(want,
		[]string{"useradd", "--system", "--user-group", "--home-dir", e.params.InstallDir, "--no-create-home", "--shell", "/bin/bash",
			e.params.NodeUser},
		[]string{"usermod", "-p", "*", "-s", "/bin/bash", e.params.NodeUser},
		[]string{"install", "-d", "-o", e.params.NodeUser, "-g", e.params.NodeUser, "-m", "0750", dir},
	)
	expectCalls(t, result.calls, append(want, e.keyCalls()...))
	if len(result.report.Notes) != 0 {
		t.Fatalf("不应有说明：%q", result.report.Notes)
	}
	expectStdinIsolated(t, result)
	expectFile(t, filepath.Join(e.root, "etc", "default", "earlyoom"), earlyoomLine+"\n", 0o644)
	expectFile(t, filepath.Join(e.root, "etc", "default", "sysstat"), "# sysstat 的设置\nENABLED=\"true\"\nHISTORY=7\n", 0o644)
	expectFile(t, filepath.Join(lib, "cluster-ctl"), string(DispatcherScript), 0o755)
	expectAbsent(t, filepath.Join(lib, "cluster-ctl.new"))
	expectAbsent(t, filepath.Join(lib, "cluster-ctl.conf.new"))
	conf := "CTL_VERSION=1\nINSTALL_DIR=" + e.params.InstallDir + "\nNODE_PORT=2048\nCONTROLLER_ID=" + e.params.ControllerID +
		"\nNODE_USER=" + e.params.NodeUser + "\nAUTHORIZED_KEYS=" + e.params.InstallDir + "/.ssh/authorized_keys\n"
	expectFile(t, filepath.Join(lib, "cluster-ctl.conf"), conf, 0o644)
	expectFile(t, e.ak(), e.params.KeyLine+"\n", 0o600)
	if mode := fileMode(t, filepath.Join(dir, ".ssh")); mode != 0o700 {
		t.Fatalf(".ssh 的权限为 %v", mode)
	}
	if mode := fileMode(t, dir); mode != 0o750 {
		t.Fatalf("安装目录的权限为 %v", mode)
	}
	expectAbsent(t, filepath.Join(e.root, "etc", "ssh", "sshd_config.d", "00-aistudio2api.conf"))
	// 安装目录下的一切都是 runuser 桩执行的命令写的：桩开始时目录是空的，桩结束之后再没有变化
	before, _ := readTestFile(t, filepath.Join(e.records, "runuser-before.0"))
	after, _ := readTestFile(t, filepath.Join(e.records, "runuser-after.0"))
	if before != "" || after != listing(t, dir) || !strings.Contains(after, ".ssh/authorized_keys f 600 ") {
		t.Fatalf("安装目录下有不经 runuser 的写入：之前 %q，之后 %q，现在 %q", before, after, listing(t, dir))
	}

	// 第二次：目录与用户都已有（ours），authorized_keys 里有用户自己的一行、本主控的旧行、另一个主控的行；两个可选项都勾上
	e.seedOurs()
	e.params.DisableRootPassword, e.params.UFWControllerOnly = true, true
	// 其他主控的行（D51）：注释前是空格或制表符、行尾有空格或 CR（sshd 都接受）的都要删掉；本主控的旧行（CRLF 的也算）换成新行；
	// 注释里只是含有这个写法的行留着
	others := []string{testControllerID(t), testControllerID(t), testControllerID(t), testControllerID(t)}
	userLine := randomKeyLine(t, "", "admin-laptop")
	oddLine := randomKeyLine(t, "", "note-aistudio2api-controller-"+others[0]+"-x")
	options := `command="` + DispatcherPath + `",restrict`
	tabbed := strings.Replace(randomKeyLine(t, options, KeyComment(others[2])), " "+KeyComment(others[2]), "\t"+KeyComment(others[2]), 1)
	writeTestFile(t, e.ak(), userLine+"\n"+randomKeyLine(t, options, KeyComment(e.params.ControllerID))+"\n"+oddLine+"\n"+
		randomKeyLine(t, options, KeyComment(others[0]))+"\n"+randomKeyLine(t, options, KeyComment(others[1]))+" \t\n"+tabbed+"\n"+
		randomKeyLine(t, options, KeyComment(others[3]))+"\r\n"+randomKeyLine(t, options, KeyComment(e.params.ControllerID))+"\r\n", 0o600)
	sort.Strings(others)
	seeded := listing(t, dir)
	result = e.run()
	if result.exit != 0 {
		t.Fatalf("第二次：退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectSteps(t, result, append(slices.Clone(baseSteps), "disable-root-password", "ufw-controller-only", "done")...)
	want = e.installCalls(false)
	want = append(want,
		[]string{"usermod", "-p", "*", "-s", "/bin/bash", e.params.NodeUser},
		[]string{"stat", "-c", "%U", dir},
	)
	want = append(want, e.keyCalls()...)
	want = append(want,
		[]string{"sshd", "-t"},
		[]string{"systemctl", "reload", "ssh"},
		[]string{"sshd", "-T", "-C", "user=root,host=localhost,addr=127.0.0.1"},
		[]string{"ufw", "allow", "from", e.params.ControllerIP, "to", "any", "port", "22", "proto", "tcp"},
		[]string{"ufw", "status"},
	)
	expectCalls(t, result.calls, want)
	wantNotes := []string{"已删除其他主控的密钥 " + strings.Join(others, " "), "ufw 没有启用：只添加了规则，没有启用防火墙"}
	if !slices.Equal(result.report.Notes, wantNotes) {
		t.Fatalf("说明为 %q，要 %q", result.report.Notes, wantNotes)
	}
	expectStdinIsolated(t, result)
	expectFile(t, e.ak(), userLine+"\n"+oddLine+"\n"+e.params.KeyLine+"\n", 0o600)
	expectFile(t, filepath.Join(e.root, "etc", "ssh", "sshd_config.d", "00-aistudio2api.conf"), "PermitRootLogin prohibit-password\n",
		0o644)
	before, _ = readTestFile(t, filepath.Join(e.records, "runuser-before.0"))
	after, _ = readTestFile(t, filepath.Join(e.records, "runuser-after.0"))
	if before != seeded || after != listing(t, dir) {
		t.Fatalf("安装目录下有不经 runuser 的写入：\n预先 %q\n桩开始 %q\n桩结束 %q\n现在 %q", seeded, before, after, listing(t, dir))
	}

	// 第三次：与第二次相同的参数，结果相同（命令一样，文件一样；没有其他主控可删了）
	files := treeFiles(t, e.root)
	calls := result.calls
	result = e.run()
	if result.exit != 0 {
		t.Fatalf("第三次：退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectCalls(t, result.calls, calls)
	if !slices.Equal(result.report.Notes, wantNotes[1:]) {
		t.Fatalf("第三次的说明为 %q", result.report.Notes)
	}
	if again := treeFiles(t, e.root); !maps.Equal(files, again) {
		t.Fatalf("再跑一次文件变了：\n%q\n%q", files, again)
	}

	// empty：root 所有的空目录，别人也能写（0777）。先按附录 B 核对是空的，再收成 0700 复查一次（第二次 ls 执行时已经是 700），
	// 之后才交给节点用户
	t.Run("empty", func(t *testing.T) {
		e := newRootSetupEnv(t)
		e.params.InstallDirState = InstallDirEmpty
		if err := os.MkdirAll(e.dir(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(e.dir(), 0o777); err != nil {
			t.Fatal(err)
		}
		result := e.run()
		if result.exit != 0 {
			t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
		}
		want := e.installCalls(true)
		want = append(want,
			[]string{"useradd", "--system", "--user-group", "--home-dir", e.params.InstallDir, "--no-create-home", "--shell",
				"/bin/bash", e.params.NodeUser},
			[]string{"usermod", "-p", "*", "-s", "/bin/bash", e.params.NodeUser},
			[]string{"stat", "-c", "%U", e.dir()},
			[]string{"ls", "-A", "--", e.dir()},
			[]string{"stat", "-c", "%a", e.dir()},
			[]string{"ls", "-A", "--", e.dir()},
			[]string{"chown", e.params.NodeUser + ":" + e.params.NodeUser, e.dir()},
		)
		expectCalls(t, result.calls, append(want, e.keyCalls()...))
		if modes, _ := readTestFile(t, filepath.Join(e.records, "ls-mode")); modes != "777\n700\n" {
			t.Fatalf("两次看安装目录是不是空的时它的权限为 %q，要先是原样、复查时已收成 700", modes)
		}
		if mode := fileMode(t, e.dir()); mode != 0o750 {
			t.Fatalf("安装目录的权限为 %v", mode)
		}
		expectFile(t, e.ak(), e.params.KeyLine+"\n", 0o600)
	})

	// empty，附录 B 的核对之后、收成 0700 之后被放进了东西（ls 桩在复查前放一个文件）：退出 22，权限改回原来的（含粘滞位），
	// 不交给节点用户
	t.Run("empty 复查时不是空的", func(t *testing.T) {
		e := newRootSetupEnv(t)
		e.params.InstallDirState = InstallDirEmpty
		if err := os.MkdirAll(e.dir(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(e.dir(), fs.ModeSticky|0o777); err != nil {
			t.Fatal(err)
		}
		e.control1("ls-plant", "")
		result := e.run()
		if result.exit != 22 || !strings.Contains(result.stderr, "安装目录在预检之后变了，请重试") || result.report.LastStep() != "user" {
			t.Fatalf("退出码 %d，最后的子步骤 %q，stderr %q", result.exit, result.report.LastStep(), result.stderr)
		}
		if modes, _ := readTestFile(t, filepath.Join(e.records, "ls-mode")); modes != "1777\n700\n" {
			t.Fatalf("两次看安装目录是不是空的时它的权限为 %q", modes)
		}
		info, err := os.Lstat(e.dir())
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode() & (fs.ModePerm | fs.ModeSticky); got != fs.ModeSticky|0o777 {
			t.Fatalf("失败退出之后安装目录的权限为 %v，要改回原来的 %v", got, fs.ModeSticky|0o777)
		}
		for _, call := range result.calls {
			if call[0] == "chown" || call[0] == "runuser" {
				t.Fatalf("复查不是空的之后还执行了 %q", call)
			}
		}
	})

	// 密钥文件直接在安装目录里（AuthorizedKeysFile 为 %h/authorized_keys）：写进去，安装目录由节点用户改成 0700
	t.Run("密钥直接在安装目录里", func(t *testing.T) {
		e := newRootSetupEnv(t)
		e.params.AuthorizedKeysPath = e.params.InstallDir + "/authorized_keys"
		result := e.run()
		if result.exit != 0 {
			t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
		}
		expectSteps(t, result, append(slices.Clone(baseSteps), "done")...)
		expectFile(t, filepath.Join(e.dir(), "authorized_keys"), e.params.KeyLine+"\n", 0o600)
		expectAbsent(t, filepath.Join(e.dir(), ".ssh"))
		if mode := fileMode(t, e.dir()); mode != 0o700 {
			t.Fatalf("安装目录的权限为 %v", mode)
		}
		conf, _ := readTestFile(t, filepath.Join(e.lib(), "cluster-ctl.conf"))
		if !strings.Contains(conf, "\nAUTHORIZED_KEYS="+e.params.AuthorizedKeysPath+"\n") {
			t.Fatalf("conf 为 %q", conf)
		}
	})

	// 预检之后目录变了：退出 22，停在 user，之后什么也没做；mode 不为零时目录的权限仍是原来的（不是本程序的目录，失败时不改）
	changed := []struct {
		name, state, message string
		prepare              func(e *rootSetupEnv)
		mode                 os.FileMode
	}{
		{"absent 但已存在", InstallDirAbsent, "安装目录在预检之后被别人建了，请重试", func(e *rootSetupEnv) {
			if err := os.MkdirAll(e.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"absent 但是悬空的符号链接", InstallDirAbsent, "安装目录在预检之后被别人建了，请重试", func(e *rootSetupEnv) {
			if err := os.MkdirAll(filepath.Dir(e.dir()), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(e.base, "nowhere"), e.dir()); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"empty 但不是空的", InstallDirEmpty, "安装目录在预检之后变了，请重试", func(e *rootSetupEnv) {
			writeTestFile(t, filepath.Join(e.dir(), "index.html"), "x", 0o644)
			if err := os.Chmod(e.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
		}, 0o755},
		{"empty 但属主不是 root", InstallDirEmpty, "安装目录在预检之后变了，请重试", func(e *rootSetupEnv) {
			if err := os.MkdirAll(e.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(e.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
			e.control1("stat-owner", e.dir()+"\tnobody\n")
		}, 0o755},
		{"ours 但属主是 root", InstallDirOurs, "安装目录的属主不对，请重试", func(e *rootSetupEnv) {
			if err := os.MkdirAll(e.dir(), 0o755); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"ours 但是符号链接", InstallDirOurs, "安装目录的属主不对，请重试", func(e *rootSetupEnv) {
			target := filepath.Join(e.base, "elsewhere")
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(e.dir()), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, e.dir()); err != nil {
				t.Fatal(err)
			}
			e.control1("stat-owner", e.dir()+"\t"+e.params.NodeUser+"\n")
		}, 0},
	}
	for _, tc := range changed {
		e := newRootSetupEnv(t)
		e.params.InstallDirState = tc.state
		tc.prepare(e)
		result := e.run()
		if result.exit != 22 || !strings.Contains(result.stderr, tc.message) || result.report.LastStep() != "user" {
			t.Errorf("%s：退出码 %d，最后的子步骤 %q，stderr %q", tc.name, result.exit, result.report.LastStep(), result.stderr)
		}
		for _, call := range result.calls {
			if call[0] == "runuser" || (call[0] == "install" && slices.Contains(call, e.lib())) {
				t.Errorf("%s：目录不对之后还执行了 %q", tc.name, call)
			}
		}
		if tc.mode != 0 {
			if mode := fileMode(t, e.dir()); mode != tc.mode {
				t.Errorf("%s：失败退出之后安装目录的权限从 %v 变成了 %v", tc.name, tc.mode, mode)
			}
			// 附录 B 的核对没过就退出，中途也没有收成 0700 过（ls 执行时的权限都是原来的）
			if modes, _ := readTestFile(t, filepath.Join(e.records, "ls-mode")); strings.Contains(modes, "700") {
				t.Errorf("%s：核对没过之前就把安装目录收成了 700（ls 执行时的权限 %q）", tc.name, modes)
			}
		}
	}
}

// TestRootSetupSymlinkSafe 节点用户在安装目录里放的符号链接不会让写密钥的子步骤写到外面：.ssh/authorized_keys.new 指向外面的
// 哨兵文件（脚本不用这个名字，照常完成）、.ssh 指向外面的目录、authorized_keys 指向哨兵文件（这两种拒绝写入、退出 23，类别
// root_script）。每种情况下哨兵的内容、属主与权限都不变，写密钥都是经 runuser 以节点用户执行的
func TestRootSetupSymlinkSafe(t *testing.T) {
	cases := []struct {
		name    string
		plant   func(e *rootSetupEnv, sentinel string)
		exit    int
		message string
	}{
		{"authorized_keys.new", func(e *rootSetupEnv, sentinel string) {
			if err := os.MkdirAll(filepath.Join(e.dir(), ".ssh"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(sentinel, filepath.Join(e.dir(), ".ssh", "authorized_keys.new")); err != nil {
				t.Fatal(err)
			}
		}, 0, ""},
		{".ssh", func(e *rootSetupEnv, sentinel string) {
			if err := os.Symlink(filepath.Dir(sentinel), filepath.Join(e.dir(), ".ssh")); err != nil {
				t.Fatal(err)
			}
		}, 23, "密钥目录是符号链接，拒绝写入"},
		{"authorized_keys", func(e *rootSetupEnv, sentinel string) {
			if err := os.MkdirAll(filepath.Join(e.dir(), ".ssh"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(sentinel, e.ak()); err != nil {
				t.Fatal(err)
			}
		}, 23, "密钥文件不是普通文件，拒绝写入"},
	}
	// 脚本以这个用户运行（root 时降权为 65534）：哨兵在运行前就交给它，它有权限改却不能改
	runAs := os.Geteuid()
	if runAs == 0 {
		runAs = 65534
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRootSetupEnv(t)
			e.seedOurs()
			// 哨兵在安装目录之外，名字就是 authorized_keys（.ssh 指向它所在的目录时正好是写入的目标）
			sentinel := filepath.Join(e.base, "outside", "authorized_keys")
			content := "sentinel " + randomHex(t, 8) + "\n"
			writeTestFile(t, sentinel, content, 0o640)
			tc.plant(e, sentinel)
			result := e.run()
			if result.exit != tc.exit || (tc.message != "" && !strings.Contains(result.stderr, tc.message)) {
				t.Fatalf("退出码 %d，要 %d；stderr %q", result.exit, tc.exit, result.stderr)
			}
			info, err := os.Lstat(sentinel)
			if err != nil {
				t.Fatal(err)
			}
			data, _ := readTestFile(t, sentinel)
			if data != content || info.Mode() != 0o640 || int(info.Sys().(*syscall.Stat_t).Uid) != runAs {
				t.Fatalf("哨兵变了：%v uid %d %q", info.Mode(), info.Sys().(*syscall.Stat_t).Uid, data)
			}
			var runuser [][]string
			for _, call := range result.calls {
				if call[0] == "runuser" {
					runuser = append(runuser, call)
				}
			}
			if !reflect.DeepEqual(runuser, e.keyCalls()[3:]) {
				t.Fatalf("写密钥不是经 runuser 以节点用户执行的：%q", runuser)
			}
			if tc.exit == 0 {
				expectSteps(t, result, append(slices.Clone(baseSteps), "done")...)
				expectFile(t, e.ak(), e.params.KeyLine+"\n", 0o600)
				if target, err := os.Readlink(filepath.Join(e.dir(), ".ssh", "authorized_keys.new")); err != nil || target != sentinel {
					t.Fatalf("放的符号链接变了：%q %v", target, err)
				}
				return
			}
			expectSteps(t, result, baseSteps[:len(baseSteps)-1]...)
			failure := result.report.Failure(result.exit)
			if result.report.KeyInstalled() || failure == nil || failure.Category != CategoryRootScript ||
				failure.Text != "root 装机脚本在“authorized-key”失败（退出码 23）" {
				t.Fatalf("失败为 %+v，密钥已装好 %v", failure, result.report.KeyInstalled())
			}
		})
	}
}

// TestRootSetupStdinIsolated apt-get 桩读掉自己的 stdin（cat >/dev/null）：之后的子步骤照样都执行；桩的 stdin 都是 /dev/null
func TestRootSetupStdinIsolated(t *testing.T) {
	e := newRootSetupEnv(t)
	e.params.DisableRootPassword, e.params.UFWControllerOnly = true, true
	e.control1("apt-get.cat", "")
	result := e.run()
	if result.exit != 0 {
		t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectSteps(t, result, append(slices.Clone(baseSteps), "disable-root-password", "ufw-controller-only", "done")...)
	if got := result.stdin["apt-get"]; !slices.Equal(got, []string{"/dev/null", "/dev/null"}) {
		t.Fatalf("apt-get 的 stdin 为 %q", got)
	}
	expectStdinIsolated(t, result)
}

// TestRootSetupEarlyoomNoCandidate apt-cache 说 earlyoom 没有候选版本（或根本不认识它）：在 earlyoom-candidate 退出 20，之后什么
// 也没执行
func TestRootSetupEarlyoomNoCandidate(t *testing.T) {
	for name, output := range map[string]string{
		"(none)": "earlyoom:\n  Installed: (none)\n  Candidate: (none)\n  Version table:\n",
		"没有输出":   "",
	} {
		t.Run(name, func(t *testing.T) {
			e := newRootSetupEnv(t)
			e.params.DisableRootPassword, e.params.UFWControllerOnly = true, true
			e.control1("apt-cache.out", output)
			result := e.run()
			if result.exit != 20 || !strings.Contains(result.stderr, "earlyoom 没有可安装的版本：请启用 universe 仓库") {
				t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
			}
			expectSteps(t, result, "apt-update", "earlyoom-candidate")
			expectCalls(t, result.calls, [][]string{append(slices.Clone(aptCommand), "update"), {"apt-cache", "policy", "earlyoom"}})
			expectAbsent(t, filepath.Join(e.root, "etc", "default", "earlyoom"))
			if failure := result.report.Failure(20); failure == nil || failure.Text != "root 装机脚本在“earlyoom-candidate”失败（退出码 20）" {
				t.Fatalf("失败为 %+v", failure)
			}
		})
	}
}

// bigOutput 为 1 MiB 以上的填充行：管道的读端读到第一个匹配就退出时，写端（exec 的 cat）一定会收到 SIGPIPE
var bigOutput = strings.Repeat("acceptenv LANG LC_ALL\n", 64*1024)

// TestRootSetupRootPasswordRevert 写了关闭 root 密码登录的配置，sshd -T 却说没生效（有更早的配置覆盖）：删掉配置、再重载一次、
// 记一条说明，脚本照常完成；生效时（两种写法）配置留着、只重载一次。匹配的一行后面还有大量输出时照样算生效（grep 不能用 -q：
// 它提前退出，sshd -T 收到 SIGPIPE，pipefail 下整条管道失败，已经生效的配置会被误撤回）
func TestRootSetupRootPasswordRevert(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		kept         bool
	}{
		{"yes", "port 22\npermitrootlogin yes\n", false},
		{"without-password", "permitrootlogin without-password\n", true},
		{"prohibit-password", "PermitRootLogin prohibit-password\n", true},
		{"相似的取值", "permitrootlogin prohibit-password-x\n", false},
		{"匹配之后还有 1 MiB 输出", "permitrootlogin without-password\n" + bigOutput, true},
	} {
		e := newRootSetupEnv(t)
		e.params.DisableRootPassword = true
		e.control1("sshd-T.out", tc.output)
		result := e.run()
		if result.exit != 0 {
			t.Fatalf("%s：退出码 %d，stderr %q", tc.name, result.exit, result.stderr)
		}
		expectSteps(t, result, append(slices.Clone(baseSteps), "disable-root-password", "done")...)
		reloads := 0
		for _, call := range result.calls {
			if slices.Equal(call, []string{"systemctl", "reload", "ssh"}) {
				reloads++
			}
		}
		dropin := filepath.Join(e.root, "etc", "ssh", "sshd_config.d", "00-aistudio2api.conf")
		if tc.kept {
			expectFile(t, dropin, "PermitRootLogin prohibit-password\n", 0o644)
			if reloads != 1 || len(result.report.Notes) != 0 {
				t.Fatalf("%s：重载 %d 次，说明 %q", tc.name, reloads, result.report.Notes)
			}
			continue
		}
		expectAbsent(t, dropin)
		if reloads != 2 || !slices.Equal(result.report.Notes, []string{"关闭 root 密码登录没有生效（有更早的配置覆盖），已撤回"}) {
			t.Fatalf("%s：重载 %d 次，说明 %q", tc.name, reloads, result.report.Notes)
		}
	}
}

// TestRootSetupKeyInstalledMarker 勾了关闭 root 密码登录、sshd -t 失败：配置撤回、退出 21，而在这之前已经输出了表示密钥装好的
// @@STEP（删除节点时仍要撤销密钥，D26）；之后的子步骤（ufw）没有执行
func TestRootSetupKeyInstalledMarker(t *testing.T) {
	e := newRootSetupEnv(t)
	e.params.DisableRootPassword, e.params.UFWControllerOnly = true, true
	e.control1("sshd-t.exit", "1")
	result := e.run()
	if result.exit != 21 || !strings.Contains(result.stderr, "sshd 配置校验失败，已撤回") {
		t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectSteps(t, result, append(slices.Clone(baseSteps), "disable-root-password")...)
	if !result.report.KeyInstalled() {
		t.Fatal("没有认出密钥已经装好")
	}
	failure := result.report.Failure(result.exit)
	if failure == nil || failure.Category != CategoryRootScript || failure.Text != "root 装机脚本在“disable-root-password”失败（退出码 21）" {
		t.Fatalf("失败为 %+v", failure)
	}
	expectAbsent(t, filepath.Join(e.root, "etc", "ssh", "sshd_config.d", "00-aistudio2api.conf"))
	last := result.calls[len(result.calls)-1]
	if !slices.Equal(last, []string{"sshd", "-t"}) {
		t.Fatalf("sshd -t 之后还执行了 %q", last)
	}
	expectFile(t, e.ak(), e.params.KeyLine+"\n", 0o600)
}

// TestRootSetupReloadFailRevert 勾了关闭 root 密码登录、sshd -t 通过但重载 sshd 失败（如 sshd 按连接经 ssh.socket 启动，
// ssh.service 不在运行）：配置撤回、退出 21，停在 disable-root-password，密钥已装好；之后的子步骤（ufw）没有执行。取消勾选再跑
// 一次也不会留下配置（规格 8b，偏离附录 B：附录 B 的 reload 失败时配置留着，新连接立刻读到它）
func TestRootSetupReloadFailRevert(t *testing.T) {
	e := newRootSetupEnv(t)
	e.params.DisableRootPassword, e.params.UFWControllerOnly = true, true
	e.control1("systemctl-reload.exit", "5")
	result := e.run()
	if result.exit != 21 || !strings.Contains(result.stderr, "重载 sshd 失败，已撤回") {
		t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectSteps(t, result, append(slices.Clone(baseSteps), "disable-root-password")...)
	failure := result.report.Failure(result.exit)
	if !result.report.KeyInstalled() || failure == nil || failure.Category != CategoryRootScript ||
		failure.Text != "root 装机脚本在“disable-root-password”失败（退出码 21）" {
		t.Fatalf("失败为 %+v，密钥已装好 %v", failure, result.report.KeyInstalled())
	}
	dropin := filepath.Join(e.root, "etc", "ssh", "sshd_config.d", "00-aistudio2api.conf")
	expectAbsent(t, dropin)
	if last := result.calls[len(result.calls)-1]; !slices.Equal(last, []string{"systemctl", "reload", "ssh"}) {
		t.Fatalf("重载失败之后还执行了 %q", last)
	}
	e.seedOurs()
	e.params.DisableRootPassword = false
	if result := e.run(); result.exit != 0 {
		t.Fatalf("取消勾选再跑：退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectAbsent(t, dropin)
}

// TestRootSetupLocaleIndependent 节点会话带来中文的语言环境（pam_env 从 /etc/default/locale 读入 LANG、LANGUAGE；sshd 的 AcceptEnv
// 还能送来 LC_*），apt-cache 与 ufw 都装了译文：脚本照样认出 earlyoom 的候选版本与 ufw 已启用，走到 done、没有说明
func TestRootSetupLocaleIndependent(t *testing.T) {
	for name, env := range map[string][]string{
		"LANG 与 LANGUAGE": {"LANG=zh_CN.UTF-8", "LANGUAGE=zh_CN:zh"},
		"全部":              {"LANG=zh_CN.UTF-8", "LANGUAGE=zh_CN:zh", "LC_ALL=zh_CN.UTF-8", "LC_MESSAGES=zh_CN.UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRootSetupEnv(t)
			e.params.UFWControllerOnly = true
			e.env = env
			e.control1("ufw-status.out", "Status: active\n\nTo                         Action      From\n")
			// 桩确实会输出译文（不然这个测试什么也没测）
			out, stderr, exit := sshtest.Bash(t, []byte("apt-cache policy earlyoom; ufw status\n"),
				append([]string{"PATH=" + e.stubs + ":/usr/bin:/bin"}, env...), e.base, true)
			if exit != 0 || !strings.Contains(string(out), "候选： 1.6.2-1") || !strings.Contains(string(out), "状态：激活") {
				t.Fatalf("桩在中文环境下的输出为 %q（退出码 %d，stderr %q）", out, exit, stderr)
			}
			result := e.run()
			if result.exit != 0 {
				t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
			}
			expectSteps(t, result, append(slices.Clone(baseSteps), "ufw-controller-only", "done")...)
			if len(result.report.Notes) != 0 {
				t.Fatalf("不应有说明：%q", result.report.Notes)
			}
		})
	}
}

// TestRootSetupPipelinesNoSIGPIPE 管道里的 grep 不用 -q：locale -a 与 ufw status 在匹配的一行之后还有 1 MiB 输出时，照样认出已有
// 这个语言环境（不再 locale-gen）、ufw 已启用（没有说明）
func TestRootSetupPipelinesNoSIGPIPE(t *testing.T) {
	e := newRootSetupEnv(t)
	e.params.UFWControllerOnly = true
	e.control1("locale.out", "C\nen_US.utf8\n"+bigOutput)
	e.control1("ufw-status.out", "Status: active\n"+bigOutput)
	result := e.run()
	if result.exit != 0 {
		t.Fatalf("退出码 %d，stderr %q", result.exit, result.stderr)
	}
	expectSteps(t, result, append(slices.Clone(baseSteps), "ufw-controller-only", "done")...)
	for _, call := range result.calls {
		if call[0] == "locale-gen" {
			t.Fatalf("已有的语言环境又生成了一次：%q", call)
		}
	}
	if len(result.report.Notes) != 0 {
		t.Fatalf("不应有说明：%q", result.report.Notes)
	}
}

// TestParityScriptMatchesCheckDeps 同样的机器上，主控本机的 parity.sh 与节点分发器 check-deps 输出的比对事实相同（Camoufox
// 文件的摘要、字体摘要、字体与 GL 包、语言环境）；进程环境里的语言设置不影响结果；parity.sh 只读
func TestParityScriptMatchesCheckDeps(t *testing.T) {
	e := newCtlEnv(t)
	writeTestFile(t, e.path("runtime/camoufox/camoufox-bin"), "camoufox-bin "+randomHex(t, 8), 0o755)
	writeTestFile(t, e.path("runtime/camoufox/libxul.so"), "libxul "+randomHex(t, 8), 0o644)
	result := e.run("check-deps", nil)
	node, err := ParseCheckDeps([]byte(result.stdout))
	if result.exit != 0 || err != nil {
		t.Fatalf("check-deps：%+v %v", result, err)
	}
	before := snapshot(t, e.root)
	// parity.sh 在主控上以运行程序的用户跑，只读：不是模拟 root 工作的脚本
	command := exec.Command("bash", "-s", e.install)
	command.Stdin = bytes.NewReader(ParityScript())
	command.Env = []string{"PATH=" + e.stubs + ":/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}
	command.Dir = e.root
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	// 没装这个语言环境的机器上 bash 自己会警告一行，不算
	warnings := regexp.MustCompile(`(?m)^bash: warning: setlocale: .*\n`).ReplaceAllString(stderr.String(), "")
	if err != nil || warnings != "" || strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("parity.sh：%v，stderr %q，stdout %q", err, stderr.String(), stdout.String())
	}
	local, err := ParseCheckDeps(stdout.Bytes())
	if err != nil {
		t.Fatalf("解析 parity.sh 的输出：%v\n%s", err, stdout.String())
	}
	if len(local.Camoufox) != 2 || local.FontsHash == "" || len(local.FontPackages) == 0 || len(local.GLPackages) == 0 ||
		len(local.Locales) == 0 || local.Missing != nil || local.VersionsMissing != nil {
		t.Fatalf("parity.sh 的输出缺东西：%+v", local)
	}
	if !maps.Equal(local.Camoufox, node.Camoufox) || local.FontsHash != node.FontsHash ||
		!slices.Equal(local.FontPackages, node.FontPackages) || !slices.Equal(local.GLPackages, node.GLPackages) ||
		!slices.Equal(local.Locales, node.Locales) {
		t.Fatalf("parity.sh 与 check-deps 不一致：\n%+v\n%+v", local, node)
	}
	for _, changed := range diffSnapshots(before, snapshot(t, e.root)) {
		if !strings.HasPrefix(changed, "records") {
			t.Fatalf("parity.sh 改了文件：%s", changed)
		}
	}
	// 没有程序目录参数时用当前目录；没有 Camoufox 时摘要为空
	command = exec.Command("bash", "-s")
	command.Stdin = bytes.NewReader(ParityScript())
	command.Env = []string{"PATH=" + e.stubs + ":/usr/bin:/bin"}
	command.Dir = e.root
	out, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	if empty, err := ParseCheckDeps(out); err != nil || len(empty.Camoufox) != 0 || empty.FontsHash != node.FontsHash {
		t.Fatalf("当前目录：%+v %v", empty, err)
	}
}

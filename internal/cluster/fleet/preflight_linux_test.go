package fleet

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
)

// 预检脚本在桩命令下的运行（规格测试 5.11）：渲染时 Test.PathPrefix 指向桩命令的目录，Test.Root 指向临时目录里的假根；脚本经
// sshtest.Bash 降权运行（测试进程是 root 时以 65534 跑，从不以 root 跑，§0.4）。uname、nproc、awk、sed、sort、ls 等只读的
// 命令用真的；回答要受控的（ldd、df、locale、fc-list、dpkg-query、ss、sshd、apt-cache、systemctl、getent、id、sudo、stat、
// timedatectl）与会改系统状态的（runuser）用桩；会写文件的（fileWriteCommands）换成记下调用就失败的桩（preflightTrap）

// preflightStub 为预检所有桩命令共用的脚本（按自己的文件名区分）：每次调用都记下参数（参数个数加各参数，NUL 分隔）与 stdin 的
// 指向；回答取自控制文件。apt-cache 与 sudo 按 GNU gettext 的规则（LC_ALL、LC_MESSAGES、LANG 里第一个非空的不是 C 时先看
// LANGUAGE）选到中文时输出译文；stat 执行真的 stat，只把 %U 换成控制文件 stat-owner 里给这个路径的属主（默认 root）；runuser
// 以当前用户执行命令；timedatectl 在有控制文件 timedatectl.missing 时像没装一样（退出 127）
const preflightStub = `#!/bin/bash
set -u
name="${0##*/}"
rec='@RECORDS@'
ctl='@CONTROL@'
{ printf '%d\0' "$(($# + 1))"; printf '%s\0' "$name" "$@"; } >>"$rec/calls"
printf '%s %s\n' "$name" "$(readlink "/proc/$$/fd/0" 2>/dev/null || echo unknown)" >>"$rec/stdin"
gnu_lang() {
	local locale="${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}"
	case "$locale" in "" | C | POSIX) echo C ;; *) echo "${LANGUAGE:-$locale}" ;; esac
}
case "$name" in
timedatectl)
	if [[ -f "$ctl/timedatectl.missing" ]]; then echo "bash: timedatectl: command not found" >&2; exit 127; fi
	echo yes
	;;
ldd)
	printf '%s\n' 'ldd (Ubuntu GLIBC 2.35-0ubuntu3.8) 2.35' 'Copyright (C) 2022 Free Software Foundation, Inc.'
	;;
df)
	printf '%s\n' 'Filesystem     1024-blocks     Used Available Capacity Mounted on' \
		"/dev/vda1         103081248 20000000  $(cat "$ctl/df-available") 21% /"
	;;
locale | fc-list | dpkg-query | ss)
	exec cat "$ctl/$name.out"
	;;
sshd)
	if [[ -f "$ctl/sshd.fail" ]]; then echo 'sshd: no hostkeys available -- exiting.' >&2; exit 1; fi
	exec cat "$ctl/sshd-T.out"
	;;
apt-cache)
	if [[ "$(gnu_lang)" == zh* ]]; then exec sed -e 's/Candidate:/候选：/' "$ctl/apt-cache.out"; fi
	exec cat "$ctl/apt-cache.out"
	;;
systemctl)
	echo active
	;;
getent)
	if [[ -f "$ctl/passwd.out" ]]; then exec cat "$ctl/passwd.out"; fi
	exit 2
	;;
id)
	case "${1-}" in
	-u) echo 998 ;;
	-nG) exec cat "$ctl/groups.out" ;;
	esac
	;;
sudo)
	if [[ "$(gnu_lang)" == zh* ]]; then echo '用户 aistudio 无权在 node1 上运行 sudo。'; exit 0; fi
	echo 'User aistudio is not allowed to run sudo on node1.'
	;;
runuser)
	if [[ "${1-}" != -u || "${3-}" != -- ]]; then echo "runuser 桩：参数不对" >&2; exit 2; fi
	shift 3
	exec "$@"
	;;
stat)
	format="${2-}" path="${*: -1}" owner=root token='%U'
	if [[ -f "$ctl/stat-owner" ]]; then
		while IFS=$'\t' read -r entry value; do if [[ "$entry" == "$path" ]]; then owner="$value"; fi; done <"$ctl/stat-owner"
	fi
	PATH=/usr/bin:/bin
	exec stat -c "${format//"$token"/$owner}" -- "$path"
	;;
esac
exit 0
`

// preflightTrap 为会写文件的命令（fileWriteCommands）的桩：记下调用（与 preflightStub 同样的格式）后失败，什么也不写。预检只读，
// 一次也不该调用它们；目标在假根里不存在时真命令也只是悄悄失败（2>/dev/null），只看假根变没变认不出来
const preflightTrap = `#!/bin/bash
{ printf '%d\0' "$(($# + 1))"; printf '%s\0' "${0##*/}" "$@"; } >>'@RECORDS@/calls'
exit 1
`

// preflightEnv 为一套预检脚本的测试环境（整个在 base 下，运行时交给 sshtest.Bash）
type preflightEnv struct {
	t       *testing.T
	base    string // 临时目录（脚本的工作目录）
	root    string // Test.Root：假根
	stubs   string // Test.PathPrefix：桩命令
	records string // 桩命令的记录
	control string // 给桩命令的控制文件
	params  PreflightParams
	env     []string // 脚本进程另外的环境变量（如节点会话带来的 LANG）
}

// preflightRun 为一次运行的结果
type preflightRun struct {
	stdout, stderr string
	exit           int
	preflight      Preflight
	calls          [][]string
	stdin          map[string][]string // 命令 → 每次调用时 stdin 的指向
}

// testFontList 为 fc-list 桩的输出（故意不按顺序：预检按字节排序后再算 sha256）
const testFontList = "/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf: Liberation Sans:style=Regular\n" +
	"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf: DejaVu Sans:style=Book\n"

// newPreflightEnv 建一套环境：假根里有 22.04 的 os-release、meminfo、带 universe 的 sources.list 与 /opt；桩的默认回答为一台新
// 节点（没有节点用户、端口空闲、sshd 为默认配置、磁盘剩 40 GiB）
func newPreflightEnv(t *testing.T) *preflightEnv {
	t.Helper()
	sshtest.RequireBash(t, true)
	base, err := os.MkdirTemp("", "aistudio2api-preflight-")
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
	e := &preflightEnv{t: t, base: base, root: filepath.Join(base, "root"), stubs: filepath.Join(base, "stubs"),
		records: filepath.Join(base, "records"), control: filepath.Join(base, "control")}
	for _, dir := range []string{e.root, e.stubs, e.records, e.control, filepath.Join(e.root, "opt")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	replacer := strings.NewReplacer("@RECORDS@", e.records, "@CONTROL@", e.control)
	stub, trap := replacer.Replace(preflightStub), replacer.Replace(preflightTrap)
	for _, name := range preflightStubNames {
		writeTestFile(t, filepath.Join(e.stubs, name), stub, 0o755)
	}
	for _, name := range fileWriteCommands {
		if slices.Contains(preflightStubNames, name) {
			t.Fatalf("%s 既是预检的桩又是会写文件的命令", name)
		}
		writeTestFile(t, filepath.Join(e.stubs, name), trap, 0o755)
	}
	writeTestFile(t, filepath.Join(e.root, "etc", "os-release"), "PRETTY_NAME=\"Ubuntu 22.04.5 LTS\"\nNAME=\"Ubuntu\"\n"+
		"VERSION_ID=\"22.04\"\nVERSION=\"22.04.5 LTS (Jammy Jellyfish)\"\nVERSION_CODENAME=jammy\nID=ubuntu\nID_LIKE=debian\n", 0o644)
	writeTestFile(t, filepath.Join(e.root, "proc", "meminfo"), "MemTotal:        8131476 kB\nMemFree:         6123456 kB\n", 0o644)
	writeTestFile(t, filepath.Join(e.root, "etc", "apt", "sources.list"), "# deb http://mirror.example.com/ubuntu jammy universe\n"+
		"deb http://mirror.example.com/ubuntu jammy main restricted\n"+
		"deb [arch=amd64] http://mirror.example.com/ubuntu jammy-updates main universe\n", 0o644)
	writeTestFile(t, filepath.Join(e.root, "etc", "apt", "sources.list.d", "extra.sources"),
		"Types: deb\nURIs: http://mirror.example.com/x\nSuites: jammy\nComponents: main\n", 0o644)
	e.control1("df-available", strconv.Itoa(40<<20))
	e.control1("locale.out", "C\nC.utf8\nPOSIX\nen_US.utf8\n")
	e.control1("fc-list.out", testFontList)
	e.control1("dpkg-query.out", "ii  fonts-dejavu-core=2.37-2build1\nii  libgbm1=23.2.1-1ubuntu3.1~22.04.3\n"+
		"rc  fonts-old=1.0\nii  bash=5.1-6ubuntu1.1\nii  mesa-vulkan-drivers=23.2.1-1ubuntu3.1~22.04.3\n")
	e.control1("ss.out", "LISTEN 0      4096         0.0.0.0:22        0.0.0.0:*\nLISTEN 0      4096            [::]:22           [::]:*\n")
	e.control1("sshd-T.out", testSSHDEffective)
	e.control1("apt-cache.out", "earlyoom:\n  Installed: (none)\n  Candidate: 1.6.2-1\n  Version table:\n     1.6.2-1 500\n")
	e.control1("groups.out", testNodeUser+"\n")
	e.params = PreflightParams{InstallDir: "/opt/aistudio2api", NodeUser: testNodeUser, WantPort: DefaultNodePort,
		ClientIP: "127.0.0.1", Test: TestHooks{Root: e.root, PathPrefix: e.stubs}}
	return e
}

// mkdirTest 建一个目录（上级目录不存在时一起建）
func mkdirTest(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// control1 写一个控制文件
func (e *preflightEnv) control1(name, content string) {
	e.t.Helper()
	writeTestFile(e.t, filepath.Join(e.control, name), content, 0o644)
}

// dir 返回假根里的安装目录
func (e *preflightEnv) dir() string { return e.root + e.params.InstallDir }

// seedOurs 把节点建成装过的：节点用户存在（家目录为安装目录），安装目录有 start.sh、属主为节点用户（stat 桩回答），
// authorized_keys 里有一行用户自己的密钥、本主控的受限密钥与另一个主控的密钥（制表符分隔、CRLF 结尾）
func (e *preflightEnv) seedOurs(controllerID, otherID string) {
	e.t.Helper()
	writeTestFile(e.t, filepath.Join(e.dir(), "start.sh"), "#!/bin/bash\n", 0o755)
	keys := randomKeyLine(e.t, "", "someone@laptop") + "\n" +
		randomKeyLine(e.t, `command="`+DispatcherPath+`",restrict`, KeyComment(controllerID)) + "\n" +
		strings.Replace(randomKeyLine(e.t, "", KeyComment(otherID)), " aistudio2api-", "\taistudio2api-", 1) + "\r\n"
	writeTestFile(e.t, filepath.Join(e.dir(), ".ssh", "authorized_keys"), keys, 0o600)
	e.control1("passwd.out", testNodeUser+":x:998:998::"+e.params.InstallDir+":/bin/bash\n")
	e.control1("stat-owner", e.dir()+"\t"+testNodeUser+"\n")
}

// treeState 为目录 root 下（skip 这个子目录除外）每个文件与目录的类型、权限、大小与修改时间（只读的核对：读不改 mtime；atime
// 不算）
func treeState(t *testing.T, root, skip string) map[string]string {
	t.Helper()
	states := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == skip {
			return fs.SkipDir
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		states[strings.TrimPrefix(path, root)] = fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return states
}

// run 渲染并运行脚本（降权），返回结果；整个临时目录（假根、桩、控制文件，也是脚本的工作目录与 HOME；桩的调用记录除外）在
// 运行前后逐项相同（只读），上一次的调用记录先清掉
func (e *preflightEnv) run() preflightRun {
	e.t.Helper()
	script, err := RenderPreflight(e.params)
	if err != nil {
		e.t.Fatalf("RenderPreflight：%v", err)
	}
	entries, err := os.ReadDir(e.records)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(e.records, entry.Name())); err != nil {
			e.t.Fatal(err)
		}
	}
	before := treeState(e.t, e.base, e.records)
	env := append([]string{"PATH=/usr/bin:/bin", "HOME=" + e.base}, e.env...)
	stdout, stderr, exit := sshtest.Bash(e.t, script, env, e.base, true)
	if after := treeState(e.t, e.base, e.records); !maps.Equal(before, after) {
		e.t.Fatalf("预检改动了临时目录（假根、桩、控制文件或工作目录）：\n前 %q\n后 %q", before, after)
	}
	result := preflightRun{stdout: string(stdout), stderr: string(stderr), exit: exit, stdin: map[string][]string{}}
	if exit != 0 || len(stderr) != 0 {
		e.t.Fatalf("预检退出码 %d，标准错误 %q", exit, stderr)
	}
	if result.preflight, err = ParsePreflight(stdout); err != nil {
		e.t.Fatalf("ParsePreflight：%v\n%s", err, stdout)
	}
	defer e.expectReadOnlyCalls(&result)
	data, _ := readTestFile(e.t, filepath.Join(e.records, "calls"))
	fields := strings.Split(data, "\x00")
	for index := 0; index < len(fields)-1; {
		count, err := strconv.Atoi(fields[index])
		if err != nil || index+1+count > len(fields)-1 {
			e.t.Fatalf("调用记录的格式不对：%q", data)
		}
		result.calls = append(result.calls, slices.Clone(fields[index+1:index+1+count]))
		index += 1 + count
	}
	text, _ := readTestFile(e.t, filepath.Join(e.records, "stdin"))
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		if name, target, ok := strings.Cut(line, " "); ok {
			result.stdin[name] = append(result.stdin[name], target)
		}
	}
	return result
}

// expectReadOnlyCalls 核对桩记下的调用里没有会写文件的命令（fileWriteCommands），每一次会改动系统状态的命令（systemStateCommands
// 里的）都是 preflightStatefulCalls 的一种写法代入这次的取值："$spec" 为 user=<用户>,host=<地址>,addr=<地址>，"$NODE_USER" 为
// 节点用户，"$ROOT$ak" 为假根里安装目录下的路径（静态测试只看脚本的写法，这里看实际执行到的参数）
func (e *preflightEnv) expectReadOnlyCalls(r *preflightRun) {
	e.t.Helper()
	spec := fmt.Sprintf("user=%s,host=%s,addr=%s", e.params.NodeUser, e.params.ClientIP, e.params.ClientIP)
	matches := func(allowed, call []string) bool {
		if len(allowed) != len(call) {
			return false
		}
		for index, word := range allowed {
			var ok bool
			switch word {
			case `"$spec"`:
				ok = call[index] == spec
			case `"$NODE_USER"`:
				ok = call[index] == e.params.NodeUser
			case `"$ROOT$ak"`:
				ok = strings.HasPrefix(call[index], e.dir()+"/") && !strings.Contains(call[index], "..")
			default:
				ok = call[index] == word
			}
			if !ok {
				return false
			}
		}
		return true
	}
	for _, call := range r.calls {
		switch {
		case slices.Contains(fileWriteCommands, call[0]):
			e.t.Errorf("预检调用了会写文件的命令 %q", call)
		case !slices.Contains(preflightStubNames, call[0]):
			e.t.Errorf("调用了没有桩的命令 %q", call)
		case slices.Contains(systemStateCommands, call[0]) &&
			!slices.ContainsFunc(preflightStatefulCalls, func(allowed []string) bool { return matches(allowed, call) }):
			e.t.Errorf("预检以不是只读的写法调用了 %q", call)
		}
	}
}

// callsOf 返回名为 name 的全部桩调用
func (r preflightRun) callsOf(name string) [][]string {
	var calls [][]string
	for _, call := range r.calls {
		if call[0] == name {
			calls = append(calls, call)
		}
	}
	return calls
}

// called 返回第一个名为 name 的桩调用（没有时为 nil）
func (r preflightRun) called(name string) []string {
	for _, call := range r.calls {
		if call[0] == name {
			return call
		}
	}
	return nil
}

// expectEveryKey 核对附录 C 的每个键都恰好输出一次、有上级目录的行，每个桩的 stdin 都是 /dev/null（main </dev/null，D57）
func expectEveryKey(t *testing.T, r preflightRun) {
	t.Helper()
	counts := map[string]int{}
	for line := range strings.SplitSeq(r.stdout, "\n") {
		if key, _, ok := strings.Cut(line, "="); ok {
			counts[key]++
		}
	}
	for _, key := range preflightKeys {
		if counts[key] != 1 {
			t.Errorf("键 %s 输出了 %d 次", key, counts[key])
		}
	}
	if counts["ancestor"] != 2 || len(counts) != len(preflightKeys)+1 {
		t.Errorf("上级目录 %d 行，键共 %d 个：%v", counts["ancestor"], len(counts), counts)
	}
	for name, targets := range r.stdin {
		for _, target := range targets {
			if target != "/dev/null" {
				t.Errorf("%s 的 stdin 是 %s，不是 /dev/null", name, target)
			}
		}
	}
}

// TestPreflightScriptStubRun 预检脚本在桩命令下（降权运行）：每个键都输出、解析后没有读不出的项；新节点通过全部检查；缺
// timedatectl 时 ntp=unknown（只警告）；装过的节点报出另一个主控的密钥（以节点用户读，本主控的由 Check 去掉）、改用空闲端口；
// 不查端口时不调用 ss；sshd -T 失败时报出它的第一行；节点会话的语言是中文时照样按英文解析；假根在每次运行前后都没有变（只读）
func TestPreflightScriptStubRun(t *testing.T) {
	id, other := testControllerID(t), testControllerID(t)
	policy := testPreflightPolicy(id)
	policy.ControllerArch = UnameArch(runtime.GOARCH)

	t.Run("新节点", func(t *testing.T) {
		e := newPreflightEnv(t)
		r := e.run()
		expectEveryKey(t, r)
		p := r.preflight
		if len(p.Unknown) != 0 {
			t.Fatalf("有读不出的项：%q\n%s", p.Unknown, r.stdout)
		}
		lines := strings.SplitAfter(testFontList, "\n")
		sort.Strings(lines)
		fonts := testSHA256(strings.Join(lines, ""))
		ok := p.Arch == policy.ControllerArch && p.OSID == "ubuntu" && p.OSVersion == "22.04" && p.NProc > 0 &&
			p.MemTotalKB == 8131476 && p.DiskFreeKB == 40<<20 && p.GLIBC == "2.35" && p.NTP == "yes" &&
			slices.Equal(p.Locales, []string{"C", "C.utf8", "POSIX", "en_US.utf8"}) && p.FontsHash == fonts &&
			slices.Equal(p.FontPackages, []string{"fonts-dejavu-core=2.37-2build1"}) &&
			slices.Equal(p.GLPackages, []string{"libgbm1=23.2.1-1ubuntu3.1~22.04.3", "mesa-vulkan-drivers=23.2.1-1ubuntu3.1~22.04.3"}) &&
			p.PortBusy == "no" && p.FreePort == 0 && p.SSHClientIP == "127.0.0.1" && p.SSHDError == "" &&
			p.SSHD.AllowUsers == "root aistudio@127.0.0.0/8,!127.0.0.9" && p.Universe == "yes" && p.EarlyoomCandidate == "1.6.2-1" &&
			p.Crontab == "yes" && p.CronActive == "active" && p.UserExists == "no" && p.UserUID == -1 && p.UserSudo == "" &&
			p.InstallDirState == InstallDirAbsent && p.InstallDirLink == "no" && len(p.OtherControllerKeys) == 0 &&
			slices.Equal(p.Ancestors, []PreflightAncestor{{"/", "root", "755", "directory"}, {"/opt", "root", "755", "directory"}})
		if !ok {
			t.Fatalf("解析结果不对：%+v\n%s", p, r.stdout)
		}
		if fatal, warnings := p.Check(policy); len(fatal) != 0 || len(warnings) != 0 {
			t.Fatalf("新节点的检查：致命 %q，警告 %q", fatal, warnings)
		}
		// 磁盘看的是安装目录往上第一个存在的目录；sshd -T 用节点用户与主控的地址；apt-cache 只在内存里建软件包缓存（不写
		// /var/cache/apt）；fc-list 以 nobody 跑（写不了字体缓存）；用户不存在时不问 id、sudo，不读密钥（runuser 只跑 fc-list）
		if call := r.called("df"); !slices.Equal(call, []string{"df", "-Pk", "--", e.root + "/opt"}) {
			t.Fatalf("df 的调用为 %q", call)
		}
		if call := r.called("sshd"); !slices.Equal(call, []string{"sshd", "-T", "-C", "user=aistudio,host=127.0.0.1,addr=127.0.0.1"}) {
			t.Fatalf("sshd 的调用为 %q", call)
		}
		if call := r.called("apt-cache"); !slices.Equal(call, []string{"apt-cache", "-o", "Dir::Cache::pkgcache=", "-o",
			"Dir::Cache::srcpkgcache=", "policy", "earlyoom"}) {
			t.Fatalf("apt-cache 的调用为 %q", call)
		}
		if !slices.EqualFunc(r.callsOf("runuser"), [][]string{{"runuser", "-u", "nobody", "--", "fc-list"}}, slices.Equal) ||
			len(r.callsOf("fc-list")) != 1 {
			t.Fatalf("runuser 的调用为 %q，fc-list 的为 %q", r.callsOf("runuser"), r.callsOf("fc-list"))
		}
		for _, name := range []string{"id", "sudo"} {
			if call := r.called(name); call != nil {
				t.Fatalf("用户不存在时调用了 %q", call)
			}
		}
	})

	t.Run("缺 timedatectl", func(t *testing.T) {
		e := newPreflightEnv(t)
		e.control1("timedatectl.missing", "")
		r := e.run()
		expectEveryKey(t, r)
		if p := r.preflight; p.NTP != PreflightUnknown || !slices.Equal(p.Unknown, []string{"ntp"}) {
			t.Fatalf("ntp 为 %q，读不出的项 %q", p.NTP, p.Unknown)
		}
		if fatal, warnings := r.preflight.Check(policy); len(fatal) != 0 || !slices.Equal(warnings, []string{textNTP}) {
			t.Fatalf("缺 timedatectl 的检查：致命 %q，警告 %q", fatal, warnings)
		}
	})

	t.Run("装过的节点", func(t *testing.T) {
		e := newPreflightEnv(t)
		e.seedOurs(id, other)
		e.control1("ss.out", "LISTEN 0 4096 0.0.0.0:22 0.0.0.0:*\nLISTEN 0 4096 127.0.0.1:2048 0.0.0.0:*\n"+
			"LISTEN 0 4096 127.0.0.1:2049 0.0.0.0:*\nLISTEN 0 4096 [::1]:2050 [::]:*\n")
		r := e.run()
		expectEveryKey(t, r)
		p := r.preflight
		ids := []string{id, other}
		slices.Sort(ids)
		if len(p.Unknown) != 0 || p.UserExists != "yes" || p.UserHome != "/opt/aistudio2api" || p.UserShell != "/bin/bash" ||
			p.UserUID != 998 || len(p.UserGroups) != 0 || p.UserSudo != "User aistudio is not allowed to run sudo on node1." ||
			p.InstallDirState != InstallDirOurs || p.InstallDirOwner != testNodeUser || p.PortBusy != "yes" || p.FreePort != 2051 ||
			!slices.Equal(p.OtherControllerKeys, ids) {
			t.Fatalf("解析结果不对：%+v\n%s", p, r.stdout)
		}
		fatal, warnings := p.Check(policy)
		want := []string{"端口 2048 已被占用，节点改用 2051", "这台服务器之前由主控 " + other + " 管理，继续会删掉它的密钥"}
		if len(fatal) != 0 || !slices.Equal(warnings, want) || p.NodePort(policy) != 2051 {
			t.Fatalf("装过的节点的检查：致命 %q，警告 %q", fatal, warnings)
		}
		// 密钥文件只以节点用户读（runuser），路径按 sshd 的 AuthorizedKeysFile 第一项
		keys := e.dir() + "/.ssh/authorized_keys"
		if call := r.callsOf("runuser"); len(call) != 2 || !slices.Equal(call[1], []string{"runuser", "-u", testNodeUser, "--", "cat", "--", keys}) {
			t.Fatalf("runuser 的调用为 %q", call)
		}
		if strings.Contains(r.stdout, "ssh-ed25519") || strings.Contains(r.stdout, "laptop") {
			t.Fatal("预检输出了密钥行的内容")
		}
		for _, call := range [][]string{
			{"id", "-u", "--", testNodeUser}, {"id", "-nG", "--", testNodeUser}, {"sudo", "-l", "-U", testNodeUser},
		} {
			if !slices.ContainsFunc(r.calls, func(got []string) bool { return slices.Equal(got, call) }) {
				t.Fatalf("没有调用 %q：%q", call, r.calls)
			}
		}

		// 节点用户在别的组里、AuthorizedKeysFile 改成 %h/.ssh/%u：组照实报出，密钥从对应的文件读
		e.control1("groups.out", testNodeUser+" sudo docker\n")
		e.control1("sshd-T.out", strings.Replace(testSSHDEffective, "authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2",
			"authorizedkeysfile %h/.ssh/%u", 1))
		writeTestFile(t, filepath.Join(e.dir(), ".ssh", testNodeUser), randomKeyLine(t, "", KeyComment(other))+"\n", 0o600)
		r = e.run()
		if p := r.preflight; !slices.Equal(p.UserGroups, []string{"sudo", "docker"}) || !slices.Equal(p.OtherControllerKeys, []string{other}) {
			t.Fatalf("组为 %q，主控为 %q", p.UserGroups, p.OtherControllerKeys)
		}
		if fatal, _ := r.preflight.Check(policy); !slices.Equal(fatal, []string{textUserRights}) {
			t.Fatalf("节点用户在别的组里：致命 %q", fatal)
		}
	})

	t.Run("AuthorizedKeysFile 以 none 结尾", func(t *testing.T) {
		// 只有整项是 none 才是没有密钥文件；以 none 结尾的文件名照常读（与 Preflight.AuthorizedKeysPath、root 装机脚本一致）
		for _, entry := range []string{"%h/.ssh/authorized_keys_none", ".ssh/none", "%h/.ssh/keys.none"} {
			e := newPreflightEnv(t)
			e.seedOurs(id, other)
			e.control1("sshd-T.out", strings.Replace(testSSHDEffective,
				"authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2", "authorizedkeysfile "+entry+" .ssh/authorized_keys", 1))
			resolved, ok := Preflight{SSHD: SSHDSettings{AuthorizedKeysFile: entry}}.AuthorizedKeysPath(e.params.InstallDir, testNodeUser)
			if !ok || !strings.HasSuffix(resolved, "none") {
				t.Fatalf("%s：AuthorizedKeysPath 为 %q、%v", entry, resolved, ok)
			}
			writeTestFile(t, e.root+resolved, randomKeyLine(t, "", KeyComment(other))+"\n", 0o600)
			r := e.run()
			expectEveryKey(t, r)
			if p := r.preflight; len(p.Unknown) != 0 || !slices.Equal(p.OtherControllerKeys, []string{other}) ||
				p.InstallDirState != InstallDirOurs {
				t.Fatalf("%s：主控为 %q，安装目录 %q，读不出 %q", entry, p.OtherControllerKeys, p.InstallDirState, p.Unknown)
			}
			want := []string{"runuser", "-u", testNodeUser, "--", "cat", "--", e.root + resolved}
			if !slices.ContainsFunc(r.callsOf("runuser"), func(call []string) bool { return slices.Equal(call, want) }) {
				t.Fatalf("%s：runuser 的调用为 %q", entry, r.callsOf("runuser"))
			}
		}
		// 整项是 none：没有密钥文件，不读
		e := newPreflightEnv(t)
		e.seedOurs(id, other)
		e.control1("sshd-T.out", strings.Replace(testSSHDEffective,
			"authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2", "authorizedkeysfile none", 1))
		r := e.run()
		if p := r.preflight; len(p.OtherControllerKeys) != 0 || len(r.callsOf("runuser")) != 1 {
			t.Fatalf("none：主控为 %q，runuser 的调用为 %q", p.OtherControllerKeys, r.callsOf("runuser"))
		}
	})

	t.Run("root 装机做到一半后重试", func(t *testing.T) {
		// root 装机脚本在 user 子步骤以节点用户为属主建了安装目录、在 authorized-key 子步骤写了 .ssh/authorized_keys，之后的
		// 子步骤失败时按 D18 带密码从 login 重来：预检要认出这是本程序留下的（ours），不能判成别人的目录
		keysLine := randomKeyLine(t, `command="`+DispatcherPath+`",restrict`, KeyComment(id)) + "\n"
		for _, c := range []struct {
			name   string
			seed   func(e *preflightEnv)
			owner  string
			state  string
			fatal  []string
			sshdAK string
		}{
			{name: "空目录", seed: func(e *preflightEnv) { mkdirTest(t, e.dir()) }, owner: testNodeUser, state: InstallDirOurs},
			{name: "只有 .ssh", seed: func(e *preflightEnv) {
				writeTestFile(t, filepath.Join(e.dir(), ".ssh", "authorized_keys"), keysLine, 0o600)
			}, owner: testNodeUser, state: InstallDirOurs},
			{name: "只有 .ssh、密钥文件按 %h/.ssh/%u", seed: func(e *preflightEnv) {
				writeTestFile(t, filepath.Join(e.dir(), ".ssh", testNodeUser), keysLine, 0o600)
			}, owner: testNodeUser, state: InstallDirOurs, sshdAK: "%h/.ssh/%u"},
			// 本程序不会留下的样子：仍是别人的目录
			{name: ".ssh 之外还有别的", seed: func(e *preflightEnv) {
				writeTestFile(t, filepath.Join(e.dir(), ".ssh", "authorized_keys"), keysLine, 0o600)
				writeTestFile(t, filepath.Join(e.dir(), "notes.txt"), "x\n", 0o644)
			}, owner: testNodeUser, state: "foreign", fatal: []string{"安装目录已存在且不是空的"}},
			{name: "只有 .ssh 但属主是 root", seed: func(e *preflightEnv) {
				writeTestFile(t, filepath.Join(e.dir(), ".ssh", "authorized_keys"), keysLine, 0o600)
			}, owner: "root", state: "foreign", fatal: []string{"安装目录已存在且不是空的"}},
			{name: "只有 .ssh 但密钥文件在别的目录", seed: func(e *preflightEnv) {
				writeTestFile(t, filepath.Join(e.dir(), ".ssh", "authorized_keys"), keysLine, 0o600)
			}, owner: testNodeUser, state: "foreign", fatal: []string{"安装目录已存在且不是空的"}, sshdAK: "%h/keys/%u"},
			{name: ".ssh 是符号链接", seed: func(e *preflightEnv) {
				mkdirTest(t, e.dir())
				if err := os.Symlink(e.root+"/etc", filepath.Join(e.dir(), ".ssh")); err != nil {
					t.Fatal(err)
				}
			}, owner: testNodeUser, state: "foreign", fatal: []string{"安装目录已存在且不是空的"}},
			{name: "别人的空目录", seed: func(e *preflightEnv) { mkdirTest(t, e.dir()) }, owner: "ubuntu", state: InstallDirEmpty,
				fatal: []string{textOwner}},
		} {
			t.Run(c.name, func(t *testing.T) {
				e := newPreflightEnv(t)
				c.seed(e)
				e.control1("passwd.out", testNodeUser+":x:998:998::"+e.params.InstallDir+":/bin/bash\n")
				e.control1("stat-owner", e.dir()+"\t"+c.owner+"\n")
				if c.sshdAK != "" {
					e.control1("sshd-T.out", strings.Replace(testSSHDEffective,
						"authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2", "authorizedkeysfile "+c.sshdAK, 1))
				}
				r := e.run()
				expectEveryKey(t, r)
				p := r.preflight
				if len(p.Unknown) != 0 || p.InstallDirState != c.state || p.InstallDirOwner != c.owner {
					t.Fatalf("安装目录：状态 %q，属主 %q，读不出 %q", p.InstallDirState, p.InstallDirOwner, p.Unknown)
				}
				if fatal, warnings := p.Check(policy); !slices.Equal(fatal, c.fatal) || len(warnings) != 0 {
					t.Fatalf("检查：致命 %q，警告 %q", fatal, warnings)
				}
			})
		}
	})

	t.Run("不查端口", func(t *testing.T) {
		e := newPreflightEnv(t)
		e.params.SkipPortCheck = true
		e.control1("ss.out", "LISTEN 0 4096 127.0.0.1:2048 0.0.0.0:*\n")
		r := e.run()
		expectEveryKey(t, r)
		if p := r.preflight; p.PortBusy != "skipped" || p.FreePort != 0 || r.called("ss") != nil {
			t.Fatalf("不查端口时 port_busy=%q free_port=%d，ss 的调用 %q", p.PortBusy, p.FreePort, r.called("ss"))
		}
		skip := policy
		skip.SkipPortCheck = true
		if fatal, warnings := r.preflight.Check(skip); len(fatal) != 0 || len(warnings) != 0 {
			t.Fatalf("不查端口的检查：致命 %q，警告 %q", fatal, warnings)
		}
	})

	t.Run("sshd -T 失败", func(t *testing.T) {
		e := newPreflightEnv(t)
		e.control1("sshd.fail", "")
		r := e.run()
		expectEveryKey(t, r)
		p := r.preflight
		if p.SSHDError != "sshd: no hostkeys available -- exiting." || p.SSHD != (SSHDSettings{}) || len(p.Unknown) != 0 {
			t.Fatalf("sshd_error=%q，sshd=%+v，读不出 %q", p.SSHDError, p.SSHD, p.Unknown)
		}
		if fatal, _ := p.Check(policy); !slices.Equal(fatal, []string{"读不出 sshd 的生效配置：sshd: no hostkeys available -- exiting."}) {
			t.Fatalf("sshd -T 失败的检查：致命 %q", fatal)
		}
	})

	t.Run("节点会话的语言是中文", func(t *testing.T) {
		e := newPreflightEnv(t)
		e.seedOurs(id, other)
		e.env = []string{"LANG=zh_CN.UTF-8", "LANGUAGE=zh_CN:zh", "LC_MESSAGES=zh_CN.UTF-8"}
		// 桩确实会输出译文（不然这个测试什么也没测）
		out, stderr, exit := sshtest.Bash(t, []byte("apt-cache policy earlyoom; sudo -l -U aistudio\n"),
			append([]string{"PATH=" + e.stubs + ":/usr/bin:/bin"}, e.env...), e.base, true)
		if exit != 0 || !strings.Contains(string(out), "候选： 1.6.2-1") || !strings.Contains(string(out), "无权") {
			t.Fatalf("桩在中文环境下的输出为 %q（退出码 %d，stderr %q）", out, exit, stderr)
		}
		r := e.run()
		if p := r.preflight; p.EarlyoomCandidate != "1.6.2-1" || p.UserSudo != "User aistudio is not allowed to run sudo on node1." ||
			len(p.Unknown) != 0 {
			t.Fatalf("中文环境：候选 %q，sudo %q，读不出 %q", p.EarlyoomCandidate, p.UserSudo, p.Unknown)
		}
	})
}

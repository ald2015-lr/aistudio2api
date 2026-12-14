package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template/parse"
)

// 预检的解析与检查（规格测试 5.9、5.10）与预检脚本的渲染；桩命令下的实际运行（5.11）在 preflight_linux_test.go

// preflightKeys 为预检脚本输出的键（附录 C；ancestor 另算，可以有多行）
var preflightKeys = []string{"arch", "os_id", "os_version", "nproc", "mem_total_kb", "disk_free_kb", "glibc", "ntp", "locales",
	"fonts_hash", "font_packages", "gl_packages", "port_busy", "free_port", "ssh_client_ip", "sshd_allowtcpforwarding",
	"sshd_disableforwarding", "sshd_permitopen", "sshd_authorizedkeysfile", "sshd_pubkeyauthentication", "sshd_allowusers",
	"sshd_allowgroups", "sshd_denyusers", "sshd_denygroups", "sshd_strictmodes", "sshd_error", "universe", "earlyoom_candidate",
	"crontab", "cron_active", "user_exists", "user_home", "user_shell", "user_uid", "user_groups", "user_sudo",
	"install_dir_state", "install_dir_owner", "install_dir_link", "other_controller_keys"}

// preflightStubNames 为预检的桩命令（preflight_linux_test.go 的桩运行经 Test.PathPrefix 放在 PATH 最前面；crontab 只用来让
// command -v crontab 找到）。静态测试（setup_test.go 的 TestScriptsRootPrefixed）按它核对预检里会改动系统状态的命令都有桩
var preflightStubNames = []string{"timedatectl", "ldd", "df", "locale", "fc-list", "dpkg-query", "ss", "sshd", "apt-cache",
	"systemctl", "getent", "id", "sudo", "runuser", "stat", "crontab"}

// preflightStatefulCalls 为预检脚本里会改动系统状态的命令（systemStateCommands）唯一允许的写法（脚本里的单词原样，去掉重定向）：
// 都是只读的（fc-list 以 nobody 跑，写不了字体缓存）。静态测试按它核对脚本，桩运行（expectReadOnlyCalls）按它核对每一次实际的调用
var preflightStatefulCalls = [][]string{
	{"timedatectl", "show", "-p", "NTPSynchronized", "--value"},
	{"sshd", "-T", "-C", `"$spec"`},
	{"systemctl", "is-active", "cron"},
	{"sudo", "-l", "-U", `"$NODE_USER"`},
	{"runuser", "-u", "nobody", "--", "fc-list"},
	{"runuser", "-u", `"$NODE_USER"`, "--", "cat", "--", `"$ROOT$ak"`},
}

// preflightSSHDKeys 为预检从 sshd -T 取的十项
var preflightSSHDKeys = []string{"allowtcpforwarding", "disableforwarding", "permitopen", "authorizedkeysfile",
	"pubkeyauthentication", "allowusers", "allowgroups", "denyusers", "denygroups", "strictmodes"}

// testSSHDEffective 为 Ubuntu 22.04（OpenSSH 8.9）上 sshd -T -C user=aistudio,host=…,addr=… 输出的一部分（默认配置；
// allowusers 两行，sshd -T 对每一项各输出一行）
const testSSHDEffective = `port 22
addressfamily any
listenaddress [::]:22
listenaddress 0.0.0.0:22
usepam yes
logingracetime 120
x11displayoffset 10
maxauthtries 6
maxsessions 10
clientaliveinterval 0
clientalivecountmax 3
permitrootlogin yes
pubkeyauthentication yes
passwordauthentication yes
kbdinteractiveauthentication no
x11forwarding yes
strictmodes yes
allowusers root
allowusers aistudio@127.0.0.0/8,!127.0.0.9
allowtcpforwarding yes
allowstreamlocalforwarding yes
allowagentforwarding yes
disableforwarding no
authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2
permitopen any
permitlisten any
subsystem sftp /usr/lib/openssh/sftp-server
`

// sshdPreflightLines 按预检脚本的写法把 sshd -T 的输出换成 sshd_<键>=<值> 各行（同一个键的多行以空格连接，没有的为空）
func sshdPreflightLines(effective string) []string {
	var lines []string
	for _, key := range preflightSSHDKeys {
		var values []string
		for line := range strings.SplitSeq(effective, "\n") {
			if value, ok := strings.CutPrefix(line, key+" "); ok {
				values = append(values, value)
			}
		}
		lines = append(lines, "sshd_"+key+"="+strings.Join(values, " "))
	}
	return lines
}

// testSHA256 返回 data 的 sha256（十六进制，运行时计算）
func testSHA256(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// testPreflightValues 返回一台新的 Ubuntu 22.04 节点的预检输出（键 → 值；sshd_* 取自 testSSHDEffective）：用户与安装目录都
// 不存在，端口空闲，没有别的主控
func testPreflightValues() map[string]string {
	values := map[string]string{
		"arch": "x86_64", "os_id": "ubuntu", "os_version": "22.04", "nproc": "8", "mem_total_kb": "16303812",
		"disk_free_kb": strconv.Itoa(80 << 20), "glibc": "2.35", "ntp": "yes", "locales": "C,C.utf8,POSIX,en_US.utf8",
		"fonts_hash":    testSHA256("DejaVuSans.ttf: DejaVu Sans:style=Book\n"),
		"font_packages": "fonts-dejavu-core=2.37-2build1,fonts-liberation=1:1.07.4-11",
		"gl_packages":   "libgbm1=23.2.1-1ubuntu3.1~22.04.3,libgl1-mesa-dri=23.2.1-1ubuntu3.1~22.04.3",
		"port_busy":     "no", "free_port": "", "ssh_client_ip": "127.0.0.1", "sshd_error": "", "universe": "yes",
		"earlyoom_candidate": "1.6.2-1", "crontab": "yes", "cron_active": "active", "user_exists": "no", "user_home": "",
		"user_shell": "", "user_uid": "", "user_groups": "", "user_sudo": "", "install_dir_state": "absent",
		"install_dir_owner": "", "install_dir_link": "no", "other_controller_keys": "",
	}
	for _, line := range sshdPreflightLines(testSSHDEffective) {
		key, value, _ := strings.Cut(line, "=")
		values[key] = value
	}
	return values
}

// renderPreflightOutput 按预检脚本的格式写出 values（键按 preflightKeys 的顺序；values 里没有的键不写）与上级目录
func renderPreflightOutput(values map[string]string, ancestors ...string) string {
	var out strings.Builder
	out.WriteString("@@PREFLIGHT 1\n")
	for _, key := range preflightKeys {
		if value, ok := values[key]; ok {
			fmt.Fprintf(&out, "%s=%s\n", key, value)
		}
	}
	for _, ancestor := range ancestors {
		fmt.Fprintf(&out, "ancestor=%s\n", ancestor)
	}
	out.WriteString("@@END\n")
	return out.String()
}

// testAncestors 为 /opt/aistudio2api 的上级目录（都是 root 所有的 0755 目录）
var testAncestors = []string{"/|root|755|directory", "/opt|root|755|directory"}

// TestParsePreflight 解析一台 22.04 节点的输出（含真实格式的 sshd -T 片段）；每个值按正则校验，不合格、缺少或为 unknown 的记为
// 未知；同一个键用第一次的值；没有开头或结尾的标记时报错
func TestParsePreflight(t *testing.T) {
	id, other := testControllerID(t), testControllerID(t)
	values := testPreflightValues()
	values["other_controller_keys"] = other + "," + id
	out := "Welcome to Ubuntu 22.04.5 LTS\narch=evil\n" + renderPreflightOutput(values, testAncestors...) + "arch=after\n"
	p, err := ParsePreflight([]byte(strings.ReplaceAll(out, "\n", "\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Unknown) != 0 {
		t.Fatalf("有读不出的项：%q", p.Unknown)
	}
	want := Preflight{
		Arch: "x86_64", OSID: "ubuntu", OSVersion: "22.04", NProc: 8, MemTotalKB: 16303812, DiskFreeKB: 80 << 20, GLIBC: "2.35",
		NTP: "yes", Locales: []string{"C", "C.utf8", "POSIX", "en_US.utf8"}, FontsHash: values["fonts_hash"],
		FontPackages: []string{"fonts-dejavu-core=2.37-2build1", "fonts-liberation=1:1.07.4-11"},
		GLPackages:   []string{"libgbm1=23.2.1-1ubuntu3.1~22.04.3", "libgl1-mesa-dri=23.2.1-1ubuntu3.1~22.04.3"},
		PortBusy:     "no", SSHClientIP: "127.0.0.1",
		SSHD: SSHDSettings{AllowTCPForwarding: "yes", DisableForwarding: "no", PermitOpen: "any",
			AuthorizedKeysFile: ".ssh/authorized_keys .ssh/authorized_keys2", PubkeyAuthentication: "yes",
			AllowUsers: "root aistudio@127.0.0.0/8,!127.0.0.9", StrictModes: "yes"},
		Universe: "yes", EarlyoomCandidate: "1.6.2-1", Crontab: "yes", CronActive: "active", UserExists: "no", UserUID: -1,
		UserGroups: []string{}, InstallDirState: InstallDirAbsent, InstallDirLink: "no",
		Ancestors:           []PreflightAncestor{{"/", "root", "755", "directory"}, {"/opt", "root", "755", "directory"}},
		OtherControllerKeys: []string{other, id},
	}
	if fmt.Sprintf("%#v", p) != fmt.Sprintf("%#v", want) {
		t.Fatalf("解析结果\n%#v\n要\n%#v", p, want)
	}
	if keys, ok := p.AuthorizedKeysPath("/opt/aistudio2api", testNodeUser); !ok || keys != "/opt/aistudio2api/.ssh/authorized_keys" {
		t.Fatalf("authorized_keys 为 %q %v", keys, ok)
	}

	// 每个键的非法取值：记为未知，字符串为 unknown、数值为 -1、列表为 nil
	invalid := map[string]string{
		"arch": "x86 64", "os_id": "Ubuntu", "os_version": "22.04|x", "nproc": "0", "mem_total_kb": "-1", "disk_free_kb": "1e9",
		"glibc": "2.35-0ubuntu3", "ntp": "maybe", "locales": "C,bad locale", "fonts_hash": strings.Repeat("A", 64),
		"font_packages": "fonts-x", "gl_packages": "libgbm1=1|x", "port_busy": "busy", "free_port": "22", "ssh_client_ip": "example.com",
		"sshd_permitopen": "any\x01", "sshd_error": "line 1 | x", "universe": "unknown", "earlyoom_candidate": "1.6 2",
		"crontab": "1", "cron_active": "Active", "user_exists": "", "user_home": "home", "user_shell": "/bin/ba sh",
		"user_uid": "-5", "user_groups": "sudo,,x", "user_sudo": "allowed\x7f", "install_dir_state": "mine",
		"install_dir_owner": "a b", "install_dir_link": "maybe", "other_controller_keys": "c-123",
	}
	for key, value := range invalid {
		broken := testPreflightValues()
		broken[key] = value
		p, err := ParsePreflight([]byte(renderPreflightOutput(broken, testAncestors...)))
		if err != nil {
			t.Fatalf("%s：%v", key, err)
		}
		if !slices.Equal(p.Unknown, []string{key}) {
			t.Errorf("%s=%q：读不出的项为 %q", key, value, p.Unknown)
		}
	}
	// sshd -T 的值最长 maxSSHDValueLen 字节（很长的 DenyUsers 清单照样读得出），再长记为未知
	long := testPreflightValues()
	long["sshd_denyusers"], long["sshd_denygroups"] = strings.Repeat("x", maxSSHDValueLen), strings.Repeat("y", maxSSHDValueLen+1)
	if p, err := ParsePreflight([]byte(renderPreflightOutput(long, testAncestors...))); err != nil ||
		!slices.Equal(p.Unknown, []string{"sshd_denygroups"}) || len(p.SSHD.DenyUsers) != maxSSHDValueLen ||
		p.SSHD.DenyGroups != PreflightUnknown {
		t.Fatalf("很长的 sshd 值：%v，读不出 %q", err, p.Unknown)
	}
	// 缺少的键与取值为 unknown 的键同样记为未知
	missing := testPreflightValues()
	delete(missing, "nproc")
	missing["glibc"] = PreflightUnknown
	p, err = ParsePreflight([]byte(renderPreflightOutput(missing)))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Unknown, []string{"nproc", "glibc", "ancestor"}) || p.NProc != -1 || p.GLIBC != PreflightUnknown ||
		p.Ancestors != nil {
		t.Fatalf("缺少与 unknown：%q %d %q", p.Unknown, p.NProc, p.GLIBC)
	}
	// 上级目录：格式不对的行记为未知、不收；不存在的为 absent
	p, err = ParsePreflight([]byte(renderPreflightOutput(testPreflightValues(), "/|root|755|directory", "/data|||absent",
		"/x|root|888|directory", "relative|root|755|directory")))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Unknown, []string{"ancestor"}) || len(p.Ancestors) != 2 || p.Ancestors[1] != (PreflightAncestor{Path: "/data", Type: "absent"}) {
		t.Fatalf("上级目录：%q %+v", p.Unknown, p.Ancestors)
	}
	// 空值合法的项
	empty := testPreflightValues()
	empty["fonts_hash"], empty["locales"] = "", ""
	if p, err = ParsePreflight([]byte(renderPreflightOutput(empty, testAncestors...))); err != nil || len(p.Unknown) != 0 ||
		p.FontsHash != "" || p.Locales == nil || len(p.Locales) != 0 {
		t.Fatalf("空值：%v %q %#v", err, p.Unknown, p.Locales)
	}
	// 没有这一段
	for name, text := range map[string]string{
		"没有开头": "arch=x86_64\n@@END\n",
		"没有结尾": "@@PREFLIGHT 1\narch=x86_64\n",
		"版本不对": "@@PREFLIGHT 2\narch=x86_64\n@@END\n",
		"空":    "",
	} {
		if _, err := ParsePreflight([]byte(text)); !errors.Is(err, ErrPreflightOutput) || ErrorCategory(err) != CategoryPreflight {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// testPreflightPolicy 返回主控的要求：x86_64、动态链接需要 GLIBC_2.34、/opt/aistudio2api、端口 2048
func testPreflightPolicy(controllerID string) PreflightPolicy {
	return PreflightPolicy{ControllerArch: "x86_64", RequiredGLIBC: "2.34", MinDiskGB: 10, InstallDir: "/opt/aistudio2api",
		NodeUser: testNodeUser, ControllerID: controllerID, WantPort: DefaultNodePort}
}

// 附录 C 的文案（测试里逐字核对）
const (
	textForwarding = "sshd 不允许端口转发（AllowTcpForwarding/DisableForwarding），主控连不上节点；请先改 sshd 配置"
	textUsers      = "sshd 的 AllowUsers/DenyUsers 不允许 aistudio 登录"
	textOwner      = "安装目录的属主不对或是符号链接"
	textUserRights = "这台服务器上的 aistudio 用户在其他组里或能用 sudo：主控的密钥会等于 root，请先处理"
	textNTP        = "节点没有开启时间同步（NTP），时钟偏差会被告警"
	textAncestor   = "安装目录的上级目录 %s 不是 root 所有或别人可写：sshd 会拒绝密钥，root 也不能安全地建目录；请换目录（/opt 下）"
	textKeysFile   = "sshd 的 AuthorizedKeysFile 不在用户家目录里，C3 不支持"
	textKeysInHome = "sshd 的 AuthorizedKeysFile 直接在用户家目录里，C3 不支持（要在家目录下的子目录里，如 .ssh/authorized_keys）"
)

// TestPreflightChecks 逐条核对附录 C 的检查：每一行改一两项，致命问题与警告逐字相同；端口的选择（NodePort）
func TestPreflightChecks(t *testing.T) {
	id, other := testControllerID(t), testControllerID(t)
	existing := func(v map[string]string) {
		v["user_exists"], v["user_home"], v["user_shell"], v["user_uid"] = "yes", "/opt/aistudio2api", "/bin/bash", "998"
		v["user_sudo"] = "User aistudio is not allowed to run sudo on node1."
	}
	cases := []struct {
		name     string
		change   func(v map[string]string)
		policy   func(p *PreflightPolicy)
		ancestor []string
		fatal    []string
		warnings []string
		port     int
	}{
		{name: "全部满足"},
		{name: "架构不同", change: func(v map[string]string) { v["arch"] = "aarch64" },
			fatal: []string{"节点的架构是 aarch64，主控是 x86_64：C3 只支持相同架构"}},
		{name: "24.04", change: func(v map[string]string) { v["os_version"] = "24.04" },
			fatal: []string{"C3 只支持 Ubuntu 22.04（这台是 ubuntu 24.04）"}},
		{name: "Debian", change: func(v map[string]string) { v["os_id"], v["os_version"] = "debian", "12" },
			fatal: []string{"C3 只支持 Ubuntu 22.04（这台是 debian 12）"}},
		{name: "只剩 9 GB", change: func(v map[string]string) { v["disk_free_kb"] = strconv.Itoa(9 << 20) },
			fatal: []string{"安装目录所在磁盘只剩 9.0 GB，至少要 10 GB"}},
		{name: "差一点 10 GB", change: func(v map[string]string) { v["disk_free_kb"] = strconv.Itoa(10<<20 - 1) },
			fatal: []string{"安装目录所在磁盘只剩 9.9 GB，至少要 10 GB"}},
		{name: "正好 10 GB", change: func(v map[string]string) { v["disk_free_kb"] = strconv.Itoa(10 << 20) }},
		{name: "磁盘读不出", change: func(v map[string]string) { v["disk_free_kb"] = PreflightUnknown },
			fatal: []string{"读不出安装目录所在磁盘的剩余空间"}},
		{name: "glibc 较旧", change: func(v map[string]string) { v["glibc"] = "2.31" },
			fatal: []string{"主控的程序需要 GLIBC_2.34，节点只有 2.31：请在主控程序目录执行 CGO_ENABLED=0 go build -trimpath -o " +
				"aistudio2api-node ./cmd/aistudio2api，再点重试"}},
		{name: "glibc 读不出", change: func(v map[string]string) { v["glibc"] = PreflightUnknown },
			fatal: []string{"主控的程序需要 GLIBC_2.34，节点只有 （读不出版本）：请在主控程序目录执行 CGO_ENABLED=0 go build " +
				"-trimpath -o aistudio2api-node ./cmd/aistudio2api，再点重试"}},
		{name: "glibc 较旧但主控是静态的", change: func(v map[string]string) { v["glibc"] = "2.31" },
			policy: func(p *PreflightPolicy) { p.Static, p.RequiredGLIBC = true, "" }},
		{name: "glibc 相同", change: func(v map[string]string) { v["glibc"] = "2.34" }},
		{name: "没有时间同步", change: func(v map[string]string) { v["ntp"] = "no" }, warnings: []string{textNTP}},
		{name: "时间同步读不出", change: func(v map[string]string) { v["ntp"] = PreflightUnknown }, warnings: []string{textNTP}},
		{name: "2048 被占用，改用空闲端口", change: func(v map[string]string) { v["port_busy"], v["free_port"] = "yes", "2051" },
			warnings: []string{"端口 2048 已被占用，节点改用 2051"}, port: 2051},
		{name: "2048 被占用但不查端口", change: func(v map[string]string) { v["port_busy"], v["free_port"] = "yes", "2051" },
			policy: func(p *PreflightPolicy) { p.SkipPortCheck = true }},
		{name: "不查端口时脚本没查", change: func(v map[string]string) { v["port_busy"] = "skipped" },
			policy: func(p *PreflightPolicy) { p.SkipPortCheck = true }},
		{name: "没有空闲端口", change: func(v map[string]string) { v["port_busy"], v["free_port"] = "yes", "" },
			fatal: []string{"端口 2048–2099 都被占用"}},
		{name: "别的端口与 2049–2099 都被占用", change: func(v map[string]string) { v["port_busy"], v["free_port"] = "yes", "" },
			policy: func(p *PreflightPolicy) { p.WantPort = 3000 }, fatal: []string{"端口 3000 与 2049–2099 都被占用"}, port: 3000},
		// 被占用而空闲端口读不出（输出坏了或被篡改）：停下，不拿被占用的端口往下装
		{name: "被占用而空闲端口读不出", change: func(v map[string]string) { v["port_busy"], v["free_port"] = "yes", PreflightUnknown },
			fatal: []string{"端口 2048 已被占用，读不出 2049–2099 里空闲的端口"}},
		{name: "被占用而空闲端口超出范围", change: func(v map[string]string) { v["port_busy"], v["free_port"] = "yes", "2100" },
			fatal: []string{"端口 2048 已被占用，读不出 2049–2099 里空闲的端口"}},
		{name: "端口读不出", change: func(v map[string]string) { v["port_busy"] = PreflightUnknown },
			warnings: []string{"读不出端口 2048 有没有被占用"}},
		{name: "allowtcpforwarding no", change: func(v map[string]string) { v["sshd_allowtcpforwarding"] = "no" },
			fatal: []string{textForwarding}},
		{name: "allowtcpforwarding remote", change: func(v map[string]string) { v["sshd_allowtcpforwarding"] = "remote" },
			fatal: []string{textForwarding}},
		{name: "allowtcpforwarding local", change: func(v map[string]string) { v["sshd_allowtcpforwarding"] = "local" }},
		{name: "disableforwarding yes", change: func(v map[string]string) { v["sshd_disableforwarding"] = "yes" },
			fatal: []string{textForwarding}},
		{name: "permitopen 不含这个端口", change: func(v map[string]string) { v["sshd_permitopen"] = "127.0.0.1:3000 localhost:2048" },
			fatal: []string{"sshd 的 PermitOpen 不允许转发到 127.0.0.1:2048"}},
		{name: "permitopen none", change: func(v map[string]string) { v["sshd_permitopen"] = "none" },
			fatal: []string{"sshd 的 PermitOpen 不允许转发到 127.0.0.1:2048"}},
		{name: "permitopen 含这个端口", change: func(v map[string]string) { v["sshd_permitopen"] = "127.0.0.1:3000 127.0.0.1:2048" }},
		{name: "permitopen 通配端口", change: func(v map[string]string) { v["sshd_permitopen"] = "127.0.0.1:*" }},
		{name: "permitopen 只含原来的端口、改用了空闲端口", change: func(v map[string]string) {
			v["sshd_permitopen"], v["port_busy"], v["free_port"] = "127.0.0.1:2048", "yes", "2049"
		}, fatal: []string{"sshd 的 PermitOpen 不允许转发到 127.0.0.1:2049"}, warnings: []string{"端口 2048 已被占用，节点改用 2049"},
			port: 2049},
		{name: "allowusers 没有 aistudio", change: func(v map[string]string) { v["sshd_allowusers"] = "root admin" },
			fatal: []string{textUsers}},
		{name: "allowusers 的来源不是主控", change: func(v map[string]string) { v["sshd_allowusers"] = "aistudio@127.0.0.2/32" },
			fatal: []string{textUsers}},
		{name: "allowusers 排除主控的地址", change: func(v map[string]string) { v["sshd_allowusers"] = "aistudio@127.*,!127.0.0.1" },
			fatal: []string{textUsers}},
		{name: "allowusers 通配", change: func(v map[string]string) { v["sshd_allowusers"] = "root ai*@127.0.0.?" }},
		{name: "denyusers aistudio", change: func(v map[string]string) { v["sshd_denyusers"] = "guest aistudio" },
			fatal: []string{textUsers}},
		{name: "denyusers 只限别的来源", change: func(v map[string]string) { v["sshd_denyusers"] = "aistudio@127.0.0.9" }},
		{name: "allowgroups 没有 aistudio", change: func(v map[string]string) { v["sshd_allowgroups"] = "admins" },
			fatal: []string{textUsers}},
		{name: "denygroups 通配", change: func(v map[string]string) { v["sshd_denygroups"] = "ai*" }, fatal: []string{textUsers}},
		// 读不出的 sshd 项按不满足处理（DenyUsers、DenyGroups 读不出时当成没设就会放行）
		{name: "denyusers 读不出", change: func(v map[string]string) { v["sshd_denyusers"] = "aistudio " + strings.Repeat("x", maxSSHDValueLen) },
			fatal: []string{"读不出 sshd 的生效配置：DenyUsers 的值不合格式"}},
		{name: "denygroups 读不出", change: func(v map[string]string) { v["sshd_denygroups"] = "bad\x01value" },
			fatal: []string{"读不出 sshd 的生效配置：DenyGroups 的值不合格式"}},
		{name: "allowusers 读不出", change: func(v map[string]string) { v["sshd_allowusers"] = PreflightUnknown },
			fatal: []string{"读不出 sshd 的生效配置：AllowUsers 的值不合格式"}},
		{name: "几项读不出", change: func(v map[string]string) { v["sshd_allowgroups"], v["sshd_strictmodes"] = "a\x7f", PreflightUnknown },
			fatal: []string{"读不出 sshd 的生效配置：AllowGroups、StrictModes 的值不合格式"}},
		// 节点给的模式里一长串 *（D53：不能让主控长时间占着 CPU；回退成递归回溯时这几行算不完，由 go test 的超时抓住）
		{name: "denyusers 一长串 * 不匹配", change: func(v map[string]string) {
			v["sshd_denyusers"] = strings.Repeat("*", maxSSHDValueLen-1) + "x"
		}},
		{name: "denygroups 一长串 * 不匹配", change: func(v map[string]string) {
			v["sshd_denygroups"] = strings.Repeat("*?", maxSSHDValueLen/2-1) + "x"
		}},
		{name: "allowusers 的来源一长串 *", change: func(v map[string]string) {
			v["sshd_allowusers"] = "aistudio@" + strings.Repeat("*", 1000)
		}},
		{name: "allowusers 的来源一长串 * 不匹配", change: func(v map[string]string) {
			v["sshd_allowusers"] = "aistudio@" + strings.Repeat("*", maxSSHDValueLen-20) + "x"
		}, fatal: []string{textUsers}},
		{name: "pubkeyauthentication no", change: func(v map[string]string) { v["sshd_pubkeyauthentication"] = "no" },
			fatal: []string{"sshd 关闭了公钥登录"}},
		{name: "authorized_keys 不在家目录里", change: func(v map[string]string) {
			v["sshd_authorizedkeysfile"] = "/etc/ssh/authorized_keys/%u"
		}, fatal: []string{textKeysFile}},
		{name: "authorized_keys 用了不支持的 %U", change: func(v map[string]string) { v["sshd_authorizedkeysfile"] = "%h/.ssh/keys-%U" },
			fatal: []string{textKeysFile}},
		{name: "authorized_keys 为 none", change: func(v map[string]string) { v["sshd_authorizedkeysfile"] = "none" },
			fatal: []string{textKeysFile}},
		{name: "authorized_keys 跑出家目录", change: func(v map[string]string) { v["sshd_authorizedkeysfile"] = "../x/keys" },
			fatal: []string{textKeysFile}},
		{name: "authorized_keys 直接在家目录里", change: func(v map[string]string) { v["sshd_authorizedkeysfile"] = "%h/authorized_keys" },
			fatal: []string{textKeysInHome}},
		{name: "authorized_keys 在 %h 的子目录里", change: func(v map[string]string) {
			v["sshd_authorizedkeysfile"] = "%h/.ssh/%u_keys"
		}},
		{name: "sshd -T 失败", change: func(v map[string]string) {
			for _, key := range preflightSSHDKeys {
				v["sshd_"+key] = ""
			}
			v["sshd_error"] = "/etc/ssh/sshd_config line 12: Bad configuration option: Foo"
		}, fatal: []string{"读不出 sshd 的生效配置：/etc/ssh/sshd_config line 12: Bad configuration option: Foo"}},
		{name: "sshd -T 失败、原因读不出", change: func(v map[string]string) { v["sshd_error"] = "a | b" },
			fatal: []string{"读不出 sshd 的生效配置：（原因不明）"}},
		{name: "没有 universe", change: func(v map[string]string) { v["universe"] = "no" },
			fatal: []string{"earlyoom 在 universe 仓库：请先执行 add-apt-repository universe 再重试"}},
		{name: "universe 读不出", change: func(v map[string]string) { v["universe"] = PreflightUnknown },
			fatal: []string{"读不出 apt 的软件源里有没有 universe 组件"}},
		{name: "安装目录是别人的非空目录", change: func(v map[string]string) { v["install_dir_state"], v["install_dir_owner"] = "foreign", "root" },
			fatal: []string{"安装目录已存在且不是空的"}},
		{name: "安装目录读不出", change: func(v map[string]string) { v["install_dir_state"] = PreflightUnknown },
			fatal: []string{"读不出安装目录的状态"}},
		{name: "aistudio 已存在、家目录不同", change: func(v map[string]string) { existing(v); v["user_home"] = "/" + "home/" + testNodeUser },
			fatal: []string{"aistudio 用户已存在，家目录不是安装目录"}},
		{name: "aistudio 已存在且干净", change: existing},
		{name: "用户读不出", change: func(v map[string]string) { v["user_exists"] = PreflightUnknown },
			fatal: []string{"读不出节点上 aistudio 用户的信息"}},
		{name: "上级目录属于别的用户", ancestor: []string{"/|root|755|directory", "/opt|www|755|directory"},
			fatal: []string{fmt.Sprintf(textAncestor, "/opt")}},
		{name: "上级目录组可写", ancestor: []string{"/|root|755|directory", "/opt|root|775|directory"},
			fatal: []string{fmt.Sprintf(textAncestor, "/opt")}},
		{name: "上级目录其他人可写（sticky 也不行）", ancestor: []string{"/|root|1777|directory", "/opt|root|755|directory"},
			fatal: []string{fmt.Sprintf(textAncestor, "/")}},
		{name: "上级目录是符号链接", ancestor: []string{"/|root|755|directory", "/opt|root|777|symbolic link"},
			fatal: []string{fmt.Sprintf(textAncestor, "/opt")}},
		{name: "上级目录不存在", ancestor: []string{"/|root|755|directory", "/opt|||absent"}},
		{name: "上级目录读不出", ancestor: []string{"/|root|755|directory", "/opt|||unknown"}, fatal: []string{fmt.Sprintf(textAncestor, "/opt")}},
		{name: "少报了上级目录", ancestor: []string{"/|root|755|directory"}, fatal: []string{fmt.Sprintf(textAncestor, "/opt")}},
		{name: "宝塔的 /www/wwwroot", policy: func(p *PreflightPolicy) { p.InstallDir = "/www/wwwroot/aistudio2api" },
			change: func(v map[string]string) {
				v["sshd_authorizedkeysfile"] = "%h/.ssh/authorized_keys"
			}, ancestor: []string{"/|root|755|directory", "/www|root|755|directory", "/www/wwwroot|www|755|directory"},
			fatal: []string{fmt.Sprintf(textAncestor, "/www/wwwroot")}},
		{name: "empty 但不是 root 的", change: func(v map[string]string) { v["install_dir_state"], v["install_dir_owner"] = "empty", "ubuntu" },
			fatal: []string{textOwner}},
		{name: "empty 且是 root 的", change: func(v map[string]string) { v["install_dir_state"], v["install_dir_owner"] = "empty", "root" }},
		{name: "ours 但不是 aistudio 的", change: func(v map[string]string) {
			existing(v)
			v["install_dir_state"], v["install_dir_owner"] = "ours", "root"
		}, fatal: []string{textOwner}},
		{name: "ours 且是 aistudio 的", change: func(v map[string]string) {
			existing(v)
			v["install_dir_state"], v["install_dir_owner"] = "ours", "aistudio"
		}},
		{name: "安装目录是符号链接", change: func(v map[string]string) {
			v["install_dir_state"], v["install_dir_owner"], v["install_dir_link"] = "empty", "root", "yes"
		}, fatal: []string{textOwner}},
		{name: "aistudio 的 uid 为 0", change: func(v map[string]string) { existing(v); v["user_uid"] = "0" }, fatal: []string{textUserRights}},
		{name: "aistudio 的 uid 读不出", change: func(v map[string]string) { existing(v); v["user_uid"] = PreflightUnknown },
			fatal: []string{textUserRights}},
		{name: "aistudio 在 sudo 组", change: func(v map[string]string) { existing(v); v["user_groups"] = "sudo" }, fatal: []string{textUserRights}},
		{name: "aistudio 在别的组", change: func(v map[string]string) { existing(v); v["user_groups"] = "docker,www-data" },
			fatal: []string{textUserRights}},
		{name: "aistudio 的组读不出", change: func(v map[string]string) { existing(v); v["user_groups"] = PreflightUnknown },
			fatal: []string{textUserRights}},
		{name: "aistudio 能用 sudo", change: func(v map[string]string) {
			existing(v)
			v["user_sudo"] = "Matching Defaults entries for aistudio on node1:"
		}, fatal: []string{textUserRights}},
		{name: "已有别的主控的密钥", change: func(v map[string]string) { v["other_controller_keys"] = other + "," + id },
			warnings: []string{"这台服务器之前由主控 " + other + " 管理，继续会删掉它的密钥"}},
		{name: "只有本主控的密钥", change: func(v map[string]string) { v["other_controller_keys"] = id }},
		// 地址读不出时 AllowUsers 里带来源的项也对不上
		{name: "主控的地址为空", change: func(v map[string]string) { v["ssh_client_ip"] = "" },
			fatal: []string{textUsers, "读不出主控在节点看到的地址"}},
		{name: "主控的地址不是 IP", change: func(v map[string]string) { v["ssh_client_ip"] = "node1.example.com" },
			fatal: []string{textUsers, "读不出主控在节点看到的地址"}},
		{name: "主控的地址为空、AllowUsers 没设", change: func(v map[string]string) { v["ssh_client_ip"], v["sshd_allowusers"] = "", "" },
			fatal: []string{"读不出主控在节点看到的地址"}},
	}
	for _, c := range cases {
		values := testPreflightValues()
		if c.change != nil {
			c.change(values)
		}
		ancestors := testAncestors
		if c.ancestor != nil {
			ancestors = c.ancestor
		}
		p, err := ParsePreflight([]byte(renderPreflightOutput(values, ancestors...)))
		if err != nil {
			t.Fatalf("%s：%v", c.name, err)
		}
		policy := testPreflightPolicy(id)
		if c.policy != nil {
			c.policy(&policy)
		}
		fatal, warnings := p.Check(policy)
		if !slices.Equal(fatal, c.fatal) || !slices.Equal(warnings, c.warnings) {
			t.Errorf("%s：致命 %q，警告 %q；要 %q、%q", c.name, fatal, warnings, c.fatal, c.warnings)
		}
		wantPort := c.port
		if wantPort == 0 {
			wantPort = DefaultNodePort
		}
		if got := p.NodePort(policy); got != wantPort {
			t.Errorf("%s：端口为 %d，要 %d", c.name, got, wantPort)
		}
		for _, text := range append(fatal, warnings...) {
			if strings.ContainsAny(text, "|\n") {
				t.Errorf("%s：文案含 | 或换行：%q", c.name, text)
			}
		}
	}
	// 什么也读不出（只有开头与结尾）：每一项都按不满足处理，不会被当成满足
	p, err := ParsePreflight([]byte("@@PREFLIGHT 1\n@@END\n"))
	if err != nil {
		t.Fatal(err)
	}
	fatal, _ := p.Check(testPreflightPolicy(id))
	if len(fatal) < 10 || len(p.Unknown) != len(preflightKeys)+1 {
		t.Fatalf("什么也读不出时只有 %d 个致命问题（%q），读不出 %d 项", len(fatal), fatal, len(p.Unknown))
	}
	if !slices.Contains(fatal, "读不出 sshd 的生效配置：（原因不明）") || !slices.Contains(fatal, fmt.Sprintf(textAncestor, "/")) {
		t.Fatalf("什么也读不出时的致命问题：%q", fatal)
	}
	if UnameArch("amd64") != "x86_64" || UnameArch("arm64") != "aarch64" || UnameArch("riscv64") != "riscv64" {
		t.Fatal("UnameArch 不对")
	}
}

// wildcardReference 为 OpenSSH 模式匹配的参考实现（动态规划，只给测试对照）
func wildcardReference(pattern, text string) bool {
	// match[j] 为 pattern[:i] 是否匹配 text[:j]
	match := make([]bool, len(text)+1)
	match[0] = true
	for i := 0; i < len(pattern); i++ {
		next := make([]bool, len(text)+1)
		for j := 0; j <= len(text); j++ {
			switch pattern[i] {
			case '*':
				next[j] = match[j] || (j > 0 && next[j-1])
			case '?':
				next[j] = j > 0 && match[j-1]
			default:
				next[j] = j > 0 && match[j-1] && text[j-1] == pattern[i]
			}
		}
		match = next
	}
	return match[len(text)]
}

// TestWildcardMatch OpenSSH 的 * 与 ?：典型的写法逐个核对；短的随机模式与文本（字母表 a、b、*、?）与参考实现逐一对照
func TestWildcardMatch(t *testing.T) {
	for _, c := range []struct {
		pattern, text string
		want          bool
	}{
		{"", "", true}, {"", "a", false}, {"*", "", true}, {"*", "aistudio", true}, {"ai*", "aistudio", true},
		{"*dio", "aistudio", true}, {"a*s*o", "aistudio", true}, {"a?studio", "aistudio", true}, {"a?studio", "astudio", false},
		{"aistudio?", "aistudio", false}, {"*x", "aistudio", false}, {"127.0.0.?", "127.0.0.1", true}, {"127.*", "127.0.0.1", true},
		{"**a**", "a", true}, {"a*b*c", "abbbc", true}, {"a*b*c", "acb", false}, {"*a*a*a*a*b", "aaaaaaaaaaaaaaaaaaaa", false},
	} {
		if got := wildcardMatch(c.pattern, c.text); got != c.want {
			t.Errorf("%q 匹配 %q：%v，要 %v", c.pattern, c.text, got, c.want)
		}
	}
	const alphabet = "ab*?"
	var words []string
	var build func(prefix string, n int)
	build = func(prefix string, n int) {
		words = append(words, prefix)
		if n == 0 {
			return
		}
		for i := range len(alphabet) {
			build(prefix+alphabet[i:i+1], n-1)
		}
	}
	build("", 5)
	for _, pattern := range words {
		for _, text := range words {
			if strings.ContainsAny(text, "*?") {
				continue
			}
			if got, want := wildcardMatch(pattern, text), wildcardReference(pattern, text); got != want {
				t.Fatalf("%q 匹配 %q：%v，参考实现为 %v", pattern, text, got, want)
			}
		}
	}
}

// TestAuthorizedKeysPath %h、%u、%% 的替换，相对路径在家目录下；跑出家目录、不支持的记号、写不进脚本的字符都不行
func TestAuthorizedKeysPath(t *testing.T) {
	const dir = "/opt/aistudio2api"
	for entry, want := range map[string]string{
		".ssh/authorized_keys .ssh/authorized_keys2": dir + "/.ssh/authorized_keys",
		"%h/.ssh/authorized_keys":                    dir + "/.ssh/authorized_keys",
		"%h/.ssh/%u":                                 dir + "/.ssh/aistudio",
		"keys/%u.pub":                                dir + "/keys/aistudio.pub",
		"%h/authorized_keys":                         dir + "/authorized_keys",
		"/etc/ssh/keys/%u":                           "",
		"%h/.ssh/100%%":                              "",
		"%h/../keys":                                 "",
		"%h/.ssh/./keys":                             "",
		"%h/.ssh/":                                   "",
		"%h":                                         "",
		"none":                                       "",
		"":                                           "",
		"%h/.ssh/keys%":                              "",
		"%h/.ssh/a b":                                dir + "/.ssh/a",
		PreflightUnknown:                             "",
	} {
		p := Preflight{SSHD: SSHDSettings{AuthorizedKeysFile: entry}}
		got, ok := p.AuthorizedKeysPath(dir, testNodeUser)
		if got != want || ok != (want != "") {
			t.Errorf("%q → %q %v，要 %q", entry, got, ok, want)
		}
	}
}

// preflightAssignments 返回预检模板里 NAME={{q .Field}} 形式的行：变量名 → 渲染视图的字段名
func preflightAssignments(t *testing.T) map[string]string {
	t.Helper()
	pattern := regexp.MustCompile(`^([A-Z_]+)=\{\{q \.([A-Za-z]+)\}\}$`)
	assignments := map[string]string{}
	for line := range strings.SplitSeq(preflightTemplateText, "\n") {
		if match := pattern.FindStringSubmatch(line); match != nil {
			assignments[match[1]] = match[2]
		}
	}
	return assignments
}

// TestRenderPreflightQuoting 预检模板的解析树里只有纯文本与 {{q .字段}}（字段都是渲染视图的字段，每个都出现在 NAME=… 赋值行里）；
// 渲染后每个赋值行都是单引号字符串、解开后等于参数；每个参数都校验，恶意取值被拒绝，错误写出参数名、不回显取值
func TestRenderPreflightQuoting(t *testing.T) {
	assignments := preflightAssignments(t)
	fields := slices.Sorted(maps.Values(assignments))
	if want := []string{"ClientIP", "InstallDir", "NodeUser", "SkipPortCheck", "TestPathPrefix", "TestRoot", "WantPort"}; !slices.Equal(fields, want) {
		t.Fatalf("赋值行的字段为 %q，要 %q", fields, want)
	}
	tree := preflightTemplate.Tree
	for _, node := range tree.Root.Nodes {
		switch node := node.(type) {
		case *parse.TextNode:
		case *parse.ActionNode:
			commands := node.Pipe.Cmds
			if len(commands) != 1 || len(commands[0].Args) != 2 || commands[0].Args[0].String() != "q" {
				t.Fatalf("模板动作不是 {{q .字段}}：%s", node)
			}
			field, ok := commands[0].Args[1].(*parse.FieldNode)
			if !ok || len(field.Ident) != 1 || !slices.Contains(fields, field.Ident[0]) {
				t.Fatalf("模板动作的字段不对：%s", node)
			}
		default:
			t.Fatalf("模板里有不允许的节点：%s", node)
		}
	}
	p := PreflightParams{InstallDir: "/opt/aistudio2api", NodeUser: testNodeUser, WantPort: 2048, ClientIP: "::1",
		SkipPortCheck: true}
	script, err := RenderPreflight(p)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"INSTALL_DIR": p.InstallDir, "NODE_USER": p.NodeUser, "WANT_PORT": "2048", "CLIENT_IP": "::1",
		"SKIP_PORT_CHECK": "1", "ROOT": "", "TESTPATH": ""}
	got := map[string]string{}
	for line := range strings.SplitSeq(string(script), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if _, assigned := assignments[name]; !ok || !assigned {
			continue
		}
		unquoted, ok := unquoteSingle(value)
		if !ok {
			t.Fatalf("%s 的取值不是单引号字符串：%s", name, value)
		}
		got[name] = unquoted
	}
	if !maps.Equal(got, want) {
		t.Fatalf("渲染出的取值为 %q，要 %q", got, want)
	}
	p.SkipPortCheck = false
	if script, err := RenderPreflight(p); err != nil || !strings.Contains(string(script), "\nSKIP_PORT_CHECK='0'\n") {
		t.Fatalf("不勾 SkipPortCheck：%v", err)
	}
	hostile := `/opt/a'b;$(touch x)`
	bad := []struct {
		field  string
		change func(p *PreflightParams)
	}{
		{"InstallDir", func(p *PreflightParams) { p.InstallDir = hostile }},
		{"InstallDir", func(p *PreflightParams) { p.InstallDir = "/usr/local/sbin" }},
		{"InstallDir", func(p *PreflightParams) { p.InstallDir = "/opt/a..b" }},
		{"NodeUser", func(p *PreflightParams) { p.NodeUser = "aistudio';x" }},
		{"NodeUser", func(p *PreflightParams) { p.NodeUser = "Root" }},
		{"WantPort", func(p *PreflightParams) { p.WantPort = 0 }},
		{"WantPort", func(p *PreflightParams) { p.WantPort = 65536 }},
		{"ClientIP", func(p *PreflightParams) { p.ClientIP = "" }},
		{"ClientIP", func(p *PreflightParams) { p.ClientIP = "example.com" }},
		{"ClientIP", func(p *PreflightParams) { p.ClientIP = "127.0.0.1;x" }},
		{"ClientIP", func(p *PreflightParams) { p.ClientIP = "[::1]" }},
		{"Test.Root", func(p *PreflightParams) { p.Test.Root = "relative" }},
		{"Test.PathPrefix", func(p *PreflightParams) { p.Test.PathPrefix = "/tmp/a b" }},
	}
	for _, c := range bad {
		params := PreflightParams{InstallDir: "/opt/aistudio2api", NodeUser: testNodeUser, WantPort: 2048, ClientIP: "127.0.0.1"}
		c.change(&params)
		script, err := RenderPreflight(params)
		if err == nil || script != nil {
			t.Errorf("%s：没有拒绝", c.field)
			continue
		}
		if !strings.Contains(err.Error(), c.field) || strings.Contains(err.Error(), "touch") || strings.Contains(err.Error(), "';") {
			t.Errorf("%s：错误为 %q", c.field, err)
		}
	}
}

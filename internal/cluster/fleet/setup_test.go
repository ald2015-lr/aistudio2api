package fleet

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template/parse"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
)

// root 装机脚本的模板与渲染（规格测试 5.1–5.5b）。在节点上以 root 跑的脚本（root-setup.sh.tmpl 与 preflight.sh）的静态规则在
// 这里检查；桩命令下的实际运行在 setup_linux_test.go 与 preflight_linux_test.go

// rootScriptNames 为以 root 在节点上跑的脚本（ctlscript/ 下）：静态测试逐个检查（以后新加的文件写进来即纳入；还没有的跳过）
var rootScriptNames = []string{"root-setup.sh.tmpl", "preflight.sh"}

// rootScriptStubs 为 root 装机脚本的桩命令（setup_linux_test.go 经 Test.PathPrefix 放在 PATH 最前面）：脚本里会改动系统状态的
// 命令都必须在这里。ls 的桩执行真的 ls，只多记下当时目录的权限（empty 目录先收成 0700 再看是不是空的）
var rootScriptStubs = []string{"apt-get", "apt-cache", "systemctl", "locale-gen", "locale", "useradd", "usermod", "id", "install",
	"chown", "sshd", "ufw", "runuser", "stat", "sudo", "ls"}

// rootScriptRules 为一个以 root 跑的脚本的命令规则：stubs 为它的桩运行放在 PATH 最前面的桩命令（脚本在命令位置上用到的、会改动
// 系统状态的命令都必须在里面，不然桩运行时执行的是真的命令）；calls 不为空时，会改动系统状态的命令只能是其中的写法（各单词原样、
// 去掉重定向之后逐个相等；预检只读，只许这几条只读的写法）；readOnly 为脚本只读（预检）：命令位置上（包括包装命令之后）不许有
// 会写文件的命令（fileWriteCommands），命令名要写死，不许有 sed -i、sort -o、find -delete 这类写文件的选项，awk 只许 -F、-v
// 选项、程序里不许有 >、| 与 system；输出重定向（>、>>、>|、&>、>&、<>）的目标只能是 /dev/null 或 &N
type rootScriptRules struct {
	stubs    []string
	calls    [][]string
	readOnly bool
}

// rootScriptRulesFor 为各个以 root 跑的脚本的规则（rootScriptNames 里的每个都要有）：root 装机脚本的桩在 setup_linux_test.go，
// 预检的桩与只读写法在 preflight_test.go
var rootScriptRulesFor = map[string]rootScriptRules{
	"root-setup.sh.tmpl": {stubs: rootScriptStubs},
	"preflight.sh":       {stubs: preflightStubNames, calls: preflightStatefulCalls, readOnly: true},
}

// fileWriteCommands 为会写文件（建、删、改名、改内容、属主或权限，下载、解包、压缩）的命令：只读的脚本（预检）在命令位置上
// 一个也不许用；预检的桩运行把它们都换成记下调用就失败的桩
var fileWriteCommands = []string{"rm", "rmdir", "unlink", "mv", "cp", "ln", "link", "mkdir", "chmod", "chown", "chgrp", "touch",
	"tee", "truncate", "dd", "install", "mktemp", "mkfifo", "mknod", "shred", "rsync", "tar", "cpio", "patch", "split", "csplit",
	"sponge", "gzip", "gunzip", "bzip2", "bunzip2", "xz", "unxz", "zstd", "unzip", "wget", "curl", "ed"}

// systemStateCommands 为会改动系统状态（软件包、服务、用户与组、属主与权限、防火墙、身份切换、定时任务、挂载、进程等）的命令：
// root 脚本里出现的每一个都必须有桩。只读的 apt-cache、locale、id、stat 不在这里（它们有桩是为了控制回答）
var systemStateCommands = []string{"apt-get", "apt", "aptitude", "dpkg", "snap", "systemctl", "service", "locale-gen",
	"update-locale", "localectl", "useradd", "usermod", "userdel", "adduser", "deluser", "addgroup", "groupadd", "groupmod",
	"gpasswd", "passwd", "chpasswd", "chage", "install", "chown", "chgrp", "setfacl", "chattr", "sshd", "ufw", "iptables", "nft",
	"runuser", "su", "sudo", "visudo", "crontab", "add-apt-repository", "timedatectl", "hostnamectl", "mount", "umount", "reboot",
	"shutdown", "kill", "pkill", "killall", "ssh-keygen", "needrestart", "debconf-set-selections", "update-alternatives"}

// testRootSetupParams 返回一组合法的参数（主控密钥在运行时生成；目录不存在、两个可选项都不勾）
func testRootSetupParams(t testing.TB) RootSetupParams {
	t.Helper()
	id := testControllerID(t)
	key, _, _, err := LoadControllerKey(t.TempDir(), id, true)
	if err != nil {
		t.Fatal(err)
	}
	const ip = "127.0.0.1"
	line := RestrictedKeyLine(key, 2048, ip)
	if line == "" {
		t.Fatal("RestrictedKeyLine 返回空串")
	}
	return RootSetupParams{
		InstallDir: "/opt/aistudio2api", NodeUser: testNodeUser, InstallDirState: InstallDirAbsent, NodePort: 2048, SSHPort: 22,
		ControllerID: id, KeyLine: line, WantLocale: "en_US.UTF-8", ExtraFonts: []string{"fonts-noto-cjk", "fonts-wqy-zenhei"},
		ControllerIP: ip,
	}
}

// renderForTest 渲染 p，出错时测试失败
func renderForTest(t testing.TB, p RootSetupParams) string {
	t.Helper()
	script, err := RenderRootSetup(p)
	if err != nil {
		t.Fatalf("RenderRootSetup：%v", err)
	}
	return string(script)
}

// unquoteSingle 按 shell 的规则解开 shellQuote 写法的字符串（一段或多段 '…'，段之间为 \'）；不是这种写法时 ok 为假
func unquoteSingle(s string) (string, bool) {
	var out strings.Builder
	for s != "" {
		switch {
		case strings.HasPrefix(s, `\'`):
			out.WriteByte('\'')
			s = s[2:]
		case s[0] == '\'':
			end := strings.IndexByte(s[1:], '\'')
			if end < 0 {
				return "", false
			}
			out.WriteString(s[1 : 1+end])
			s = s[2+end:]
		default:
			return "", false
		}
	}
	return out.String(), true
}

// templateAssignments 返回模板里 NAME={{q .Field}} 形式的行：变量名 → 渲染视图的字段名
func templateAssignments(t testing.TB) map[string]string {
	t.Helper()
	pattern := regexp.MustCompile(`^([A-Z_]+)=\{\{q \.([A-Za-z]+)\}\}$`)
	assignments := map[string]string{}
	for line := range strings.SplitSeq(rootSetupTemplateText, "\n") {
		if match := pattern.FindStringSubmatch(line); match != nil {
			if _, dup := assignments[match[1]]; dup {
				t.Fatalf("模板里 %s 赋值了两次", match[1])
			}
			assignments[match[1]] = match[2]
		}
	}
	return assignments
}

// TestRenderRootSetupQuoting 模板的解析树里只有纯文本、{{q .字段}}（字段都是渲染视图的字符串字段，每个都出现在 NAME=… 赋值
// 行里）与 heredoc 里唯一一个 {{.Dispatcher}}；渲染后每个赋值行都是单引号字符串、解开后等于参数；每个参数都校验，恶意取值被
// 拒绝，错误写出参数名、不回显取值
func TestRenderRootSetupQuoting(t *testing.T) {
	t.Run("解析树", func(t *testing.T) {
		viewType := reflect.TypeFor[rootSetupView]()
		stringFields := map[string]bool{}
		for index := range viewType.NumField() {
			field := viewType.Field(index)
			if field.Type.Kind() != reflect.String {
				t.Fatalf("渲染视图的字段 %s 不是字符串", field.Name)
			}
			stringFields[field.Name] = true
		}
		nodes := rootSetupTemplate.Tree.Root.Nodes
		used := map[string]int{}
		dispatchers := 0
		for index, node := range nodes {
			switch node := node.(type) {
			case *parse.TextNode:
				continue
			case *parse.ActionNode:
				if len(node.Pipe.Decl) != 0 || node.Pipe.IsAssign || len(node.Pipe.Cmds) != 1 {
					t.Fatalf("模板动作 %s 不是 {{q .字段}} 或 {{.Dispatcher}}", node)
				}
				args := node.Pipe.Cmds[0].Args
				if len(args) == 1 {
					field, ok := args[0].(*parse.FieldNode)
					if !ok || len(field.Ident) != 1 || field.Ident[0] != "Dispatcher" {
						t.Fatalf("模板动作 %s 不是 {{q .字段}} 或 {{.Dispatcher}}", node)
					}
					dispatchers++
					before, beforeOK := nodes[index-1].(*parse.TextNode)
					after, afterOK := nodes[index+1].(*parse.TextNode)
					if !beforeOK || !afterOK || !strings.HasSuffix(string(before.Text), "<<'"+rootSetupDispatcherDelimiter+"'\n") ||
						!strings.HasPrefix(string(after.Text), "\n"+rootSetupDispatcherDelimiter+"\n") {
						t.Fatalf("{{.Dispatcher}} 不在引号 heredoc 里单独占一行")
					}
					continue
				}
				function, isIdentifier := args[0].(*parse.IdentifierNode)
				field, isField := args[1].(*parse.FieldNode)
				if len(args) != 2 || !isIdentifier || function.Ident != "q" || !isField || len(field.Ident) != 1 ||
					!stringFields[field.Ident[0]] || field.Ident[0] == "Dispatcher" {
					t.Fatalf("模板动作 %s 不是 {{q .字段}} 或 {{.Dispatcher}}", node)
				}
				used[field.Ident[0]]++
			default:
				t.Fatalf("模板里有不允许的节点 %T：%s", node, node)
			}
		}
		if dispatchers != 1 {
			t.Fatalf("{{.Dispatcher}} 出现了 %d 次，要恰好 1 次", dispatchers)
		}
		assigned := map[string]bool{}
		for _, field := range templateAssignments(t) {
			assigned[field] = true
		}
		for name := range stringFields {
			if name == "Dispatcher" {
				continue
			}
			if used[name] != 1 || !assigned[name] {
				t.Errorf("渲染视图的字段 %s 要在 NAME={{q .%s}} 赋值行里恰好用一次（用了 %d 次）", name, name, used[name])
			}
		}
	})

	t.Run("赋值行", func(t *testing.T) {
		p := testRootSetupParams(t)
		p.DisableRootPassword = true
		p.Test = TestHooks{Root: "/tmp/x", PathPrefix: "/tmp/stubs"}
		want := map[string]string{
			"TestRoot": "/tmp/x", "TestPathPrefix": "/tmp/stubs", "InstallDir": "/opt/aistudio2api", "InstallDirState": "absent",
			"NodeUser": testNodeUser, "NodePort": "2048", "SSHPort": "22", "ControllerID": p.ControllerID, "KeyLine": p.KeyLine,
			"AuthorizedKeysPath": "/opt/aistudio2api/.ssh/authorized_keys", "WantLocale": "en_US.UTF-8",
			"ExtraFonts": "fonts-noto-cjk fonts-wqy-zenhei", "DisableRootPassword": "1", "UFWControllerOnly": "0",
			"ControllerIP": "127.0.0.1",
		}
		// heredoc 的正文（分发器里也有 CONTROLLER_ID= 之类的行）不算
		lines := strings.Split(shellSkeleton(renderForTest(t, p), true), "\n")
		for name, field := range templateAssignments(t) {
			var found []string
			for _, line := range lines {
				if value, ok := strings.CutPrefix(line, name+"="); ok {
					found = append(found, value)
				}
			}
			if len(found) != 1 {
				t.Fatalf("渲染结果里 %s= 出现了 %d 次", name, len(found))
			}
			value, ok := unquoteSingle(found[0])
			if !ok || found[0] != shellQuote(value) {
				t.Errorf("%s 的值不是单引号字符串：%q", name, found[0])
			}
			if value != want[field] {
				t.Errorf("%s 的值为 %q，要 %q", name, value, want[field])
			}
		}
	})

	t.Run("单引号转义", func(t *testing.T) {
		// 与 shellQuote 文档注释里的例子相同
		if got := shellQuote("it's"); got != `'it'\''s'` {
			t.Fatalf("shellQuote(\"it's\") = %s", got)
		}
		sshtest.RequireBash(t, true)
		values := []string{"", "plain", "it's", "''", `a\'b`, "$(touch x) `id` ${HOME} \"q\" ; | & < >", "line1\nline2", " lead"}
		for _, value := range values {
			quoted := shellQuote(value)
			if got, ok := unquoteSingle(quoted); !ok || got != value {
				t.Errorf("shellQuote(%q) = %s 解不回来", value, quoted)
			}
			// 只是 printf；照样降权跑（shellQuote 写错时 $(…) 不会以 root 执行）
			out, stderr, exit := sshtest.Bash(t, []byte("printf '%s' "+quoted+"\n"), []string{"PATH=/usr/bin:/bin"}, t.TempDir(), true)
			if exit != 0 || string(out) != value {
				t.Errorf("bash 解开 %s 得到 %q（退出码 %d，stderr %q），要 %q", quoted, out, exit, stderr, value)
			}
		}
	})

	t.Run("合法的边界取值", func(t *testing.T) {
		base := testRootSetupParams(t)
		key, _, _, err := LoadControllerKey(t.TempDir(), base.ControllerID, true)
		if err != nil {
			t.Fatal(err)
		}
		cases := map[string]func(*RootSetupParams){
			"不写 from=": func(p *RootSetupParams) { p.KeyLine = RestrictedKeyLine(key, p.NodePort, "") },
			"IPv6": func(p *RootSetupParams) {
				p.ControllerIP = "::1"
				p.KeyLine = RestrictedKeyLine(key, p.NodePort, "::1")
			},
			"语言环境为空":     func(p *RootSetupParams) { p.WantLocale = "" },
			"C.UTF-8":    func(p *RootSetupParams) { p.WantLocale = "C.UTF-8" },
			"zh_CN.utf8": func(p *RootSetupParams) { p.WantLocale = "zh_CN.utf8" },
			"没有额外字体":     func(p *RootSetupParams) { p.ExtraFonts = nil },
			"50 个字体":     func(p *RootSetupParams) { p.ExtraFonts = fontList(50) },
			"empty":      func(p *RootSetupParams) { p.InstallDirState = InstallDirEmpty },
			"ours":       func(p *RootSetupParams) { p.InstallDirState = InstallDirOurs },
			"其他的密钥路径":    func(p *RootSetupParams) { p.AuthorizedKeysPath = "/opt/aistudio2api/.config/ssh/keys" },
			"密钥直接在安装目录里": func(p *RootSetupParams) { p.AuthorizedKeysPath = "/opt/aistudio2api/authorized_keys" },
			"名字里有单个点":    func(p *RootSetupParams) { p.InstallDir = "/opt/a.b"; p.AuthorizedKeysPath = "/opt/a.b/.ssh/a.b" },
			"宝塔目录":       func(p *RootSetupParams) { p.InstallDir = "/www/wwwroot/a2a"; p.AuthorizedKeysPath = "" },
			"端口 65535":   func(p *RootSetupParams) { p.SSHPort = 65535 },
			"node 端口 1":  func(p *RootSetupParams) { p.NodePort = 1; p.KeyLine = RestrictedKeyLine(key, 1, p.ControllerIP) },
			"测试钩子":       func(p *RootSetupParams) { p.Test = TestHooks{Root: "/tmp/a-b_c.d", PathPrefix: "/tmp/s"} },
			"两个可选项都勾上":   func(p *RootSetupParams) { p.DisableRootPassword, p.UFWControllerOnly = true, true },
			"from= 写法不同的同一地址": func(p *RootSetupParams) {
				p.ControllerIP = "0:0:0:0:0:0:0:1"
				p.KeyLine = RestrictedKeyLine(key, p.NodePort, "::1")
			},
		}
		for name, mutate := range cases {
			p := base
			p.KeyLine = RestrictedKeyLine(key, p.NodePort, p.ControllerIP)
			mutate(&p)
			if _, err := RenderRootSetup(p); err != nil {
				t.Errorf("%s：%v", name, err)
			}
		}
	})

	t.Run("恶意取值", func(t *testing.T) {
		base := testRootSetupParams(t)
		key, _, _, err := LoadControllerKey(t.TempDir(), base.ControllerID, true)
		if err != nil {
			t.Fatal(err)
		}
		other, _, _, err := LoadControllerKey(t.TempDir(), testControllerID(t), true)
		if err != nil {
			t.Fatal(err)
		}
		good := RestrictedKeyLine(key, base.NodePort, base.ControllerIP)
		rsa := strings.Replace(good, " ssh-ed25519 ", " ssh-rsa ", 1)
		cases := []struct {
			field, value string
			mutate       func(*RootSetupParams)
		}{
			{"InstallDir", "/opt/x'; rm -rf /", nil},
			{"InstallDir", "/opt/a/../b", nil},
			{"InstallDir", "/opt/a..b", nil},
			{"InstallDir", "/usr/local/sbin", nil},
			{"InstallDir", "/opt/$(id)", nil},
			{"InstallDir", "/opt/x\ny", nil},
			{"InstallDir", "", nil},
			{"InstallDirState", "foreign", nil},
			{"InstallDirState", "absent; id", nil},
			{"InstallDirState", "", nil},
			{"NodeUser", "root;id", nil},
			{"NodeUser", "Aistudio", nil},
			{"NodeUser", "aistudio'", nil},
			{"NodeUser", "", nil},
			{"NodePort", "", func(p *RootSetupParams) { p.NodePort = 0 }},
			{"NodePort", "", func(p *RootSetupParams) { p.NodePort = 65536 }},
			{"SSHPort", "", func(p *RootSetupParams) { p.SSHPort = 0 }},
			{"SSHPort", "", func(p *RootSetupParams) { p.SSHPort = -22 }},
			{"ControllerID", "c-xyz", nil},
			{"ControllerID", "c-0123456789ABCDEF", nil},
			{"ControllerIP", "", nil},
			{"ControllerIP", "127.0.0.1; id", nil},
			{"ControllerIP", "node1.example.com", nil},
			{"ControllerIP", "[::1]", nil},
			{"ControllerIP", "2001:db8::1%eth0", nil},
			{"KeyLine", "", nil},
			{"KeyLine", good + "\nssh-ed25519 AAAAC3NzaC1lZDI1NTE5 evil", nil},
			{"KeyLine", strings.Replace(good, "restrict,", "restrict,agent-forwarding,", 1), nil},
			{"KeyLine", strings.Replace(good, "restrict,", "'restrict,", 1), nil},
			{"KeyLine", "", func(p *RootSetupParams) { p.KeyLine = RestrictedKeyLine(key, 2049, p.ControllerIP) }},
			{"KeyLine", "", func(p *RootSetupParams) { p.KeyLine = RestrictedKeyLine(key, p.NodePort, "127.0.0.2") }},
			{"KeyLine", "", func(p *RootSetupParams) { p.KeyLine = RestrictedKeyLine(other, p.NodePort, p.ControllerIP) }},
			{"KeyLine", rsa, nil},
			{"KeyLine", good[:strings.LastIndex(good, " ssh-ed25519 ")] + " ssh-ed25519 AAAA " + KeyComment(base.ControllerID), nil},
			{"AuthorizedKeysPath", "/opt/other/.ssh/authorized_keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2apix/.ssh/authorized_keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/../x/.ssh/authorized_keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/./.ssh/authorized_keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api//.ssh/authorized_keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/.ssh/", nil},
			{"AuthorizedKeysPath", ".ssh/authorized_keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/.ssh/$(id)", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/.ssh/a b", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/.ssh/auth..keys", nil},
			{"AuthorizedKeysPath", "/opt/aistudio2api/..ssh/authorized_keys", nil},
			{"WantLocale", "en_US.UTF-8;id", nil},
			{"WantLocale", "de_DE", nil},
			{"WantLocale", "en_US.ISO-8859-1", nil},
			{"WantLocale", "en_us.UTF-8", nil},
			{"ExtraFonts", "fonts-x y", nil},
			{"ExtraFonts", "vim", nil},
			{"ExtraFonts", "fonts-$(id)", nil},
			{"ExtraFonts", "fonts-X", nil},
			{"ExtraFonts", "fonts-" + strings.Repeat("a", 100), nil},
			{"ExtraFonts", "", func(p *RootSetupParams) { p.ExtraFonts = fontList(51) }},
			{"Test.Root", "relative", nil},
			{"Test.Root", "/tmp/a b", nil},
			{"Test.Root", "/tmp/../x", nil},
			{"Test.Root", "/tmp/x/", nil},
			{"Test.Root", "/", nil},
			{"Test.Root", "/tmp/$(id)", nil},
			{"Test.PathPrefix", "/a:/b", nil},
			{"Test.PathPrefix", "stubs", nil},
		}
		for _, tc := range cases {
			p := base
			p.KeyLine = good
			if tc.mutate != nil {
				tc.mutate(&p)
			} else {
				setField(&p, tc.field, tc.value)
			}
			script, err := RenderRootSetup(p)
			if err == nil {
				t.Errorf("%s=%q 没有被拒绝", tc.field, tc.value)
				continue
			}
			if script != nil {
				t.Errorf("%s=%q 被拒绝时仍返回了脚本", tc.field, tc.value)
			}
			if !strings.Contains(err.Error(), "参数 "+tc.field+" 不对") {
				t.Errorf("%s=%q 的错误没有写出参数名：%v", tc.field, tc.value, err)
			}
			if len(tc.value) >= 4 && strings.Contains(err.Error(), tc.value) {
				t.Errorf("%s 的错误回显了取值：%v", tc.field, err)
			}
		}
	})
}

// fontList 返回 n 个合法的字体包名
func fontList(n int) []string {
	fonts := make([]string, n)
	for index := range fonts {
		fonts[index] = "fonts-test" + strconv.Itoa(index)
	}
	return fonts
}

// setField 把 p 里名为 field 的字符串参数设为 value（ExtraFonts 设为只有 value 的一项；Test.X 为测试钩子）
func setField(p *RootSetupParams, field, value string) {
	switch field {
	case "ExtraFonts":
		p.ExtraFonts = []string{value}
	case "Test.Root":
		p.Test.Root = value
	case "Test.PathPrefix":
		p.Test.PathPrefix = value
	default:
		reflect.ValueOf(p).Elem().FieldByName(field).SetString(value)
	}
}

// bashSyntax 用 bash -n 检查 script 的语法（不执行）
func bashSyntax(t *testing.T, script []byte) {
	t.Helper()
	command := exec.Command("bash", "-n")
	command.Stdin = bytes.NewReader(script)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("bash -n：%v（%s）", err, stderr.String())
	}
}

// TestRenderRootSetupBashSyntax 两个可选项的四种组合（以及三种目录状态、测试钩子）渲染出的脚本都能过 bash -n；parity.sh 也是
func TestRenderRootSetupBashSyntax(t *testing.T) {
	sshtest.RequireBash(t, false)
	for _, disable := range []bool{false, true} {
		for _, ufw := range []bool{false, true} {
			for _, state := range []string{InstallDirAbsent, InstallDirEmpty, InstallDirOurs} {
				p := testRootSetupParams(t)
				p.DisableRootPassword, p.UFWControllerOnly, p.InstallDirState = disable, ufw, state
				bashSyntax(t, []byte(renderForTest(t, p)))
				p.Test = TestHooks{Root: "/tmp/root", PathPrefix: "/tmp/stubs"}
				p.ExtraFonts, p.WantLocale = nil, ""
				bashSyntax(t, []byte(renderForTest(t, p)))
			}
		}
	}
	bashSyntax(t, ParityScript())
}

// earlyoomLine 为 /etc/default/earlyoom 的内容（docs/cluster.md 的写法：正则两侧不加引号，空格写成 .）
const earlyoomLine = `EARLYOOM_ARGS="-m 8 -s 50 -r 3600 --prefer ^(Web.Content|camoufox-bin|Isolated.Web.Co)$ --avoid ^(aistudio2api|sshd|systemd|systemd-journal|nginx)$"`

// TestRootSetupEarlyoomLine 渲染出的脚本里恰好有一行 earlyoom 的参数，与 docs/cluster.md 的那一行逐字节相同，且在写
// "$ROOT/etc/default/earlyoom" 的引号 heredoc 里
func TestRootSetupEarlyoomLine(t *testing.T) {
	script := renderForTest(t, testRootSetupParams(t))
	lines := strings.Split(script, "\n")
	count, at := 0, -1
	for index, line := range lines {
		if strings.Contains(line, "EARLYOOM_ARGS") {
			count++
			at = index
		}
	}
	if count != 1 || lines[at] != earlyoomLine {
		t.Fatalf("earlyoom 的参数行不对（出现 %d 次）：%q", count, lines[max(at, 0)])
	}
	if lines[at-1] != `cat >"$ROOT/etc/default/earlyoom" <<'AISTUDIO2API_EARLYOOM_EOF'` || lines[at+1] != "AISTUDIO2API_EARLYOOM_EOF" {
		t.Fatalf("earlyoom 的参数行不在写 /etc/default/earlyoom 的引号 heredoc 里：%q %q", lines[at-1], lines[at+1])
	}
	docs, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "cluster.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Split(string(docs), "\n"), earlyoomLine) {
		t.Fatal("docs/cluster.md 里没有与脚本相同的 earlyoom 参数行")
	}
}

// TestDispatcherHeredocSafe 分发器没有与 heredoc 结束标记相同的一行、以换行结尾；渲染出的 heredoc 正文加上换行与分发器逐字节
// 相同；分发器里有结束标记或不以换行结尾时 RenderRootSetup 报错
func TestDispatcherHeredocSafe(t *testing.T) {
	for line := range strings.SplitSeq(string(DispatcherScript), "\n") {
		if line == rootSetupDispatcherDelimiter || line == "AISTUDIO2API_EARLYOOM_EOF" {
			t.Fatalf("分发器里有一行与 heredoc 的结束标记相同：%q", line)
		}
	}
	if !bytes.HasSuffix(DispatcherScript, []byte("\n")) {
		t.Fatal("分发器不以换行结尾")
	}
	script := renderForTest(t, testRootSetupParams(t))
	start := "<<'" + rootSetupDispatcherDelimiter + "'\n"
	_, rest, ok := strings.Cut(script, start)
	if !ok {
		t.Fatal("渲染结果里没有装分发器的 heredoc")
	}
	body, _, ok := strings.Cut(rest, "\n"+rootSetupDispatcherDelimiter+"\n")
	if !ok || body+"\n" != string(DispatcherScript) {
		t.Fatal("heredoc 写出的分发器与嵌入的不同")
	}
	p := testRootSetupParams(t)
	for name, dispatcher := range map[string]string{
		"有结束标记":   "#!/bin/bash\necho a\n" + rootSetupDispatcherDelimiter + "\necho b\n",
		"不以换行结尾":  "#!/bin/bash\necho a",
		"含 NUL":   "#!/bin/bash\necho \x00\n",
		"结束标记在末尾": "#!/bin/bash\n" + rootSetupDispatcherDelimiter + "\n",
	} {
		if script, err := renderRootSetup(p, []byte(dispatcher)); err == nil || script != nil {
			t.Errorf("%s：没有报错", name)
		}
	}
	// 以多个换行结尾、含与结束标记相似的行（前后有空白）都照样逐字节写出
	similar := "#!/bin/bash\n " + rootSetupDispatcherDelimiter + "\n" + rootSetupDispatcherDelimiter + " \n\n"
	rendered, err := renderRootSetup(p, []byte(similar))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), start+similar+rootSetupDispatcherDelimiter+"\n") {
		t.Fatal("相似的行没有原样写出")
	}
}

// readRootScripts 返回以 root 跑的脚本（原样的模板）：root-setup 与预检取嵌入程序的那份（检查的就是发出去的），其余的从
// ctlscript/ 读，还没有的跳过
func readRootScripts(t *testing.T) map[string]string {
	t.Helper()
	scripts := map[string]string{"root-setup.sh.tmpl": rootSetupTemplateText, "preflight.sh": preflightTemplateText}
	for _, name := range rootScriptNames {
		if _, embedded := scripts[name]; embedded {
			continue
		}
		data, err := os.ReadFile(filepath.Join("ctlscript", name))
		if errors.Is(err, fs.ErrNotExist) {
			t.Logf("ctlscript/%s 还没有，跳过", name)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		scripts[name] = string(data)
	}
	return scripts
}

// templateActionPattern 为模板动作（静态检查时换成空的单引号字符串）
var templateActionPattern = regexp.MustCompile(`\{\{[^}]*\}\}`)

// shellSkeleton 返回脚本的骨架：去掉注释与 heredoc 的正文（连同结束标记行），保留行数。keepQuotes 为假时引号连同里面的内容换成
// 一个 Q（跨行的引号只留换行）。只认本仓库脚本用到的写法：单引号、双引号（\ 转义）、引号外的 \、<<[-]['"]标记['"]（<<< 不是
// heredoc）、在行首或空白、; & | ( 之后的 #
func shellSkeleton(script string, keepQuotes bool) string {
	const (
		normal = iota
		single
		double
	)
	var out strings.Builder
	lines := strings.SplitAfter(script, "\n")
	state := normal
	var pending []string
	heredoc := regexp.MustCompile(`^<<-?\s*(?:'([^']+)'|"([^"]+)"|([A-Za-z0-9_]+))`)
	for index := 0; index < len(lines); index++ {
		line := lines[index]
		for at := 0; at < len(line); at++ {
			c := line[at]
			switch state {
			case single, double:
				closing := byte('\'')
				if state == double {
					closing = '"'
					if c == '\\' && at+1 < len(line) {
						if keepQuotes {
							out.WriteString(line[at : at+2])
						}
						at++
						continue
					}
				}
				if c == closing {
					state = normal
					if keepQuotes {
						out.WriteByte(c)
					}
					continue
				}
				if keepQuotes || c == '\n' {
					out.WriteByte(c)
				}
				continue
			}
			switch {
			case c == '\\' && at+1 < len(line):
				out.WriteString(line[at : at+2])
				at++
			case c == '\'' || c == '"':
				state = single
				if c == '"' {
					state = double
				}
				if keepQuotes {
					out.WriteByte(c)
				} else {
					out.WriteByte('Q')
				}
			case c == '#' && (at == 0 || strings.IndexByte(" \t;&|(", line[at-1]) >= 0):
				if strings.HasSuffix(line, "\n") {
					out.WriteByte('\n')
				}
				at = len(line)
			case strings.HasPrefix(line[at:], "<<<"):
				out.WriteString("<<<")
				at += 2
			case strings.HasPrefix(line[at:], "<<"):
				match := heredoc.FindStringSubmatch(line[at:])
				if match == nil {
					out.WriteByte(c)
					continue
				}
				pending = append(pending, match[1]+match[2]+match[3])
				out.WriteString(match[0])
				at += len(match[0]) - 1
			default:
				out.WriteByte(c)
			}
		}
		if state == normal && len(pending) > 0 {
			for _, delimiter := range pending {
				for index+1 < len(lines) && strings.TrimSuffix(lines[index+1], "\n") != delimiter {
					index++
				}
				index++
			}
			pending = nil
		}
	}
	return out.String()
}

// TestShellSkeleton 骨架去掉注释、heredoc 正文与引号内容
func TestShellSkeleton(t *testing.T) {
	script := "a=1 # 注释\necho \"x # y\" '多\n行' ${#a} $# \\# z\ncat <<'EOF' >f\nbody # x\nEOF\nread -r v <<<\"$a\"\n# 整行注释\nb\n"
	want := "a=1 \necho Q Q\n ${#a} $# \\# z\ncat <<'EOF' >f\nread -r v <<<Q\n\nb\n"
	if got := shellSkeleton(script, false); got != want {
		t.Fatalf("骨架为 %q，要 %q", got, want)
	}
	if got := shellSkeleton(script, true); !strings.Contains(got, `"x # y"`) || strings.Contains(got, "body") {
		t.Fatalf("保留引号的骨架不对：%q", got)
	}
}

var (
	// sedExpression 为引号里 sed 的简单替换（里面的 / 不是路径）：只认 s/…/…/ 加 g、p、I 与数字标志，带 w、e 等会写文件或执行
	// 命令的标志的不在此列，照常检查里面的路径
	sedExpression = regexp.MustCompile(`'s/[^'/]*/[^'/]*/[gpI0-9]*'|"s/[^"/]*/[^"/]*/[gpI0-9]*"`)
	// simpleSed 为 sed 的脚本只允许的写法（去掉引号之后）：同上的简单替换
	simpleSed = regexp.MustCompile(`^s/[^/]*/[^/]*/[gpI0-9]*$`)
	// sedOption 为 sed 允许的选项（-e 之后的单词是脚本）；-f、--expression 等读不出脚本的不允许
	sedOption = regexp.MustCompile(`^(?:-[nEirszu]*e?|-i[A-Za-z0-9._-]*|--)$`)
	// userCommand 为 useradd/usermod 开头的行：只有这种行里的 shell 参数 /bin/bash 是写进用户表的值，不是要动的文件
	userCommand = regexp.MustCompile(`^\s*(?:useradd|usermod)\s`)
	userShell   = regexp.MustCompile(`(?:--shell|-s) /bin/bash\b`)
	// absolutePath 为前面不是变量、路径或单词的绝对路径；loneSlash 为单独的 /（根目录本身）
	absolutePath = regexp.MustCompile(`(?:^|[^A-Za-z0-9_$}./-])(/[A-Za-z0-9._][A-Za-z0-9._/-]*)`)
	loneSlash    = regexp.MustCompile(`(?:^|[\s;&|(=<>])/(?:[\s;&|)]|$)`)
	// rootPrefixed 为写成 "$ROOT/…" 的路径
	rootPrefixed = regexp.MustCompile(`"\$ROOT/[A-Za-z0-9._/-]+"`)
	// shellAssignment 为命令前面的变量赋值；shellRedirect 为重定向（只有运算符的，下一个单词是它的目标）
	shellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\[[^]]*\])?\+?=`)
	shellRedirect   = regexp.MustCompile(`^[0-9]*(?:[<>]|&>)`)
	shellRedirectOp = regexp.MustCompile(`^[0-9]*(?:<<<|<<-?|<>|>>|>\||[<>]&?|&>>?)$`)
	// shellKeywords 为命令位置上的保留字（之后的单词才是命令）；shellNoCommand 为后面不是命令的保留字（for、case 的单词是取值，
	// 其中的命令替换另算）
	shellKeywords  = []string{"if", "then", "else", "elif", "do", "while", "until", "!", "{", "}", "time", "fi", "done", "esac"}
	shellNoCommand = []string{"for", "case", "select", "function", "in"}
	// shellWrappers 为执行别的命令的命令：后面每个不以 - 开头、能读出原文的单词都当作命令名检查（command -v、command -V 只是
	// 看有没有这个命令）
	shellWrappers = []string{"exec", "env", "nice", "nohup", "timeout", "xargs", "stdbuf", "setsid", "ionice", "builtin",
		"command", "chroot", "flock", "nsenter", "unshare", "setpriv", "watch", "find", "sudo", "runuser", "su", "doas", "eval"}
)

// shellCommand 为脚本里的一个简单命令：各单词的原文（引号原样；命令替换换成 $(…) 这样的占位）与各单词所在的行（从 1 起）
type shellCommand struct {
	words []string
	lines []int
}

// shellLexer 把保留引号的骨架（shellSkeleton(text, true)：没有注释与 heredoc 正文）拆成简单命令：换行与 ; & | ( ) 分隔命令（紧挨
// < > 的 & 是重定向的一部分；[[ … ]] 里的 &&、||、( ) 是条件表达式的一部分，不分隔），\ 换行是续行；命令替换 $(…)、`…` 与进程
// 替换 <(…)、>(…) 里的命令（包括双引号与 ${…} 里的）另算，$((…)) 与 ((…)) 是算术。只认本仓库脚本用到的写法（case 的模式会被
// 当成命令，只会多报）
type shellLexer struct{ commands []shellCommand }

// shellCommands 返回保留引号的骨架里的简单命令；line 为第一行的行号
func shellCommands(skeleton string, line int) []shellCommand {
	lexer := &shellLexer{}
	lexer.code(skeleton, line)
	return lexer.commands
}

// shellClosing 返回 text[open] 这个开括号（( 或 {）配对的闭括号的下标：跳过引号与 \ 转义，双引号里的 $(…) 照样配对；没有时为
// len(text)
func shellClosing(text string, open int) int {
	opening, closer := text[open], byte(')')
	if opening == '{' {
		closer = '}'
	}
	depth := 0
	for at := open; at < len(text); at++ {
		switch c := text[at]; {
		case c == '\\':
			at++
		case c == '\'':
			end := strings.IndexByte(text[at+1:], '\'')
			if end < 0 {
				return len(text)
			}
			at += end + 1
		case c == '"':
			at = shellClosingQuote(text, at)
		case c == opening:
			depth++
		case c == closer:
			if depth--; depth == 0 {
				return at
			}
		}
	}
	return len(text)
}

// shellClosingQuote 返回 text[open] 这个双引号配对的双引号的下标（\ 转义，里面的 $(…) 与 `…` 整段跳过）；没有时为 len(text)
func shellClosingQuote(text string, open int) int {
	for at := open + 1; at < len(text); at++ {
		switch {
		case text[at] == '\\':
			at++
		case text[at] == '"':
			return at
		case strings.HasPrefix(text[at:], "$("):
			at = shellClosing(text, at+1)
		case text[at] == '`':
			at = shellBacktick(text, at)
		}
	}
	return len(text)
}

// shellBacktick 返回 text[open] 这个反引号配对的反引号的下标；没有时为 len(text)
func shellBacktick(text string, open int) int {
	if end := strings.IndexByte(text[open+1:], '`'); end >= 0 {
		return open + 1 + end
	}
	return len(text)
}

// inner 返回 text[from:to]（to 可能等于 len(text)，即没有配对）
func inner(text string, from, to int) string {
	return text[min(from, len(text)):min(to, len(text))]
}

// code 拆一段代码；line 为它第一行的行号
func (l *shellLexer) code(text string, line int) {
	var words []string
	var lines []int
	var word strings.Builder
	// test 为在 [[ … ]] 里（从命令位置上的单词 [[ 到单词 ]]；换行与 ; 也结束它）
	inWord, wordLine, test := false, line, false
	start := func() {
		if !inWord {
			inWord, wordLine = true, line
		}
	}
	flush := func() {
		if inWord {
			switch word.String() {
			case "[[":
				test = !slices.ContainsFunc(words, func(previous string) bool { return !slices.Contains(shellKeywords, previous) })
			case "]]":
				test = false
			}
			words, lines = append(words, word.String()), append(lines, wordLine)
			word.Reset()
			inWord = false
		}
	}
	end := func() {
		flush()
		if len(words) > 0 {
			l.commands = append(l.commands, shellCommand{words: words, lines: lines})
		}
		words, lines, test = nil, nil, false
	}
	for at := 0; at < len(text); at++ {
		c := text[at]
		switch {
		case c == '\\' && at+1 < len(text) && text[at+1] == '\n':
			at++
			line++
		case c == '\\' && at+1 < len(text):
			start()
			word.WriteString(text[at : at+2])
			at++
		case c == '\n':
			end()
			line++
		case c == ' ' || c == '\t':
			flush()
		case c == '\'':
			stop := strings.IndexByte(text[at+1:], '\'')
			if stop < 0 {
				stop = len(text) - at - 1
			}
			body := inner(text, at, at+stop+2)
			start()
			word.WriteString(body)
			line += strings.Count(body, "\n")
			at += len(body) - 1
		case c == '"':
			stop := shellClosingQuote(text, at)
			body := inner(text, at, stop+1)
			start()
			l.substitutions(body, line)
			word.WriteString(body)
			line += strings.Count(body, "\n")
			at += len(body) - 1
		case c == '`':
			stop := shellBacktick(text, at)
			start()
			l.code(inner(text, at+1, stop), line)
			word.WriteString("`…`")
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		case strings.HasPrefix(text[at:], "$(("):
			stop := shellClosing(text, at+1)
			start()
			word.WriteString("$((…))")
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		case strings.HasPrefix(text[at:], "$(") || strings.HasPrefix(text[at:], "<(") || strings.HasPrefix(text[at:], ">("):
			stop := shellClosing(text, at+1)
			start()
			l.code(inner(text, at+2, stop), line)
			word.WriteString(text[at:at+1] + "(…)")
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		case strings.HasPrefix(text[at:], "${"):
			stop := shellClosing(text, at+1)
			body := inner(text, at, stop+1)
			start()
			l.substitutions(body, line)
			word.WriteString(body)
			line += strings.Count(body, "\n")
			at += len(body) - 1
		case strings.HasPrefix(text[at:], "((") && !inWord && len(words) == 0:
			stop := shellClosing(text, at)
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		case c == '&' && ((at > 0 && (text[at-1] == '>' || text[at-1] == '<')) || strings.HasPrefix(text[at:], "&>")):
			start()
			word.WriteByte(c)
		case test && (c == '&' || c == '|' || c == '(' || c == ')') && !(inWord && word.String() == "]]"):
			start()
			word.WriteByte(c)
		case c == ';' || c == '&' || c == '|' || c == '(' || c == ')':
			end()
		default:
			start()
			word.WriteByte(c)
		}
	}
	end()
}

// substitutions 拆双引号或 ${…} 里的命令替换 $(…) 与 `…`；line 为 text 第一行的行号
func (l *shellLexer) substitutions(text string, line int) {
	for at := 0; at < len(text); at++ {
		switch {
		case text[at] == '\n':
			line++
		case text[at] == '\\' && at+1 < len(text):
			if text[at+1] == '\n' {
				line++
			}
			at++
		case strings.HasPrefix(text[at:], "$(("):
			stop := shellClosing(text, at+1)
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		case strings.HasPrefix(text[at:], "$("):
			stop := shellClosing(text, at+1)
			l.code(inner(text, at+2, stop), line)
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		case text[at] == '`':
			stop := shellBacktick(text, at)
			l.code(inner(text, at+1, stop), line)
			line += strings.Count(inner(text, at, stop), "\n")
			at = stop
		}
	}
}

// literalWord 返回单词去掉引号与转义之后的原文；含 $ 或命令替换（取值要到运行时才知道）时 ok 为假
func literalWord(word string) (string, bool) {
	var out strings.Builder
	for at := 0; at < len(word); at++ {
		switch c := word[at]; c {
		case '\\':
			if at+1 < len(word) {
				at++
				out.WriteByte(word[at])
			}
		case '\'':
			end := strings.IndexByte(word[at+1:], '\'')
			if end < 0 {
				return "", false
			}
			out.WriteString(word[at+1 : at+1+end])
			at += end + 1
		case '"':
			for at++; at < len(word) && word[at] != '"'; at++ {
				char := word[at]
				if char == '\\' && at+1 < len(word) && strings.IndexByte("$`\"\\\n", word[at+1]) >= 0 {
					at++
					char = word[at]
				} else if char == '$' || char == '`' {
					return "", false
				}
				out.WriteByte(char)
			}
		case '$', '`':
			return "", false
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), true
}

// commandBase 返回单词作为命令名时的名字（去掉引号，路径取最后一段）；读不出原文时为空
func commandBase(word string) string {
	literal, ok := literalWord(word)
	if !ok {
		return ""
	}
	return literal[strings.LastIndexByte(literal, '/')+1:]
}

// commandViolations 返回一个简单命令违反 5.5a 规则的地方：命令名（跳过保留字、赋值与重定向；包装命令之后的单词也算）是会改动
// 系统状态的命令却不在 rules 的桩清单里，或者 rules 限定了写法而这一条不是其中之一；sed 的选项不认识或脚本不是简单的替换；
// rules 只读时另查 rules.readOnly 说的几条；bash -c、sh -c 与 eval 的脚本照样逐个命令检查
func commandViolations(name string, command shellCommand, rules rootScriptRules) []string {
	var violations []string
	words, lines := command.words, command.lines
	if rules.readOnly {
		violations = append(violations, writeRedirects(name, command)...)
	}
	at := 0
	for at < len(words) {
		if word := words[at]; slices.Contains(shellKeywords, word) || shellAssignment.MatchString(word) {
			at++
		} else if shellRedirectOp.MatchString(word) {
			at += 2
		} else if shellRedirect.MatchString(word) {
			at++
		} else {
			break
		}
	}
	if at >= len(words) || slices.Contains(shellNoCommand, words[at]) {
		return violations
	}
	if _, ok := literalWord(words[at]); rules.readOnly && !ok {
		violations = append(violations, fmt.Sprintf("%s 第 %d 行的命令名读不出原文（只读的脚本里命令名要写死）", name, lines[at]))
	}
	// seen 为这个简单命令里到当前单词为止出现过的命令名（命令本身与包装命令之后的）：只读的检查按它们看后面的选项
	var seen []string
	check := func(index int) {
		base := commandBase(words[index])
		seen = append(seen, base)
		if rules.readOnly && slices.Contains(fileWriteCommands, base) {
			violations = append(violations, fmt.Sprintf("%s 第 %d 行用了会写文件的命令 %s（脚本只读）", name, lines[index], base))
		}
		if !slices.Contains(systemStateCommands, base) {
			return
		}
		if !slices.Contains(rules.stubs, base) {
			violations = append(violations, fmt.Sprintf("%s 第 %d 行用了会改动系统状态的命令 %s，但桩的清单里没有它", name,
				lines[index], base))
		}
		if rules.calls != nil {
			call := append([]string{base}, withoutRedirects(words[index+1:])...)
			if !slices.ContainsFunc(rules.calls, func(allowed []string) bool { return slices.Equal(allowed, call) }) {
				violations = append(violations, fmt.Sprintf("%s 第 %d 行的 %s 不是允许的写法：%q", name, lines[index], base, call))
			}
		}
	}
	nested := func(index int) {
		literal, ok := literalWord(words[index])
		if !ok {
			violations = append(violations, fmt.Sprintf("%s 第 %d 行交给 bash -c 或 eval 的脚本读不出原文", name, lines[index]))
			return
		}
		for _, command := range shellCommands(literal, lines[index]) {
			violations = append(violations, commandViolations(name, command, rules)...)
		}
	}
	check(at)
	commandName := commandBase(words[at])
	wrapped := slices.Contains(shellWrappers, commandName) &&
		(commandName != "command" || at+1 >= len(words) || (words[at+1] != "-v" && words[at+1] != "-V"))
	shell := slices.Contains([]string{"bash", "sh", "dash"}, commandName)
	for index := at + 1; index < len(words); index++ {
		word := words[index]
		literal, ok := literalWord(word)
		if rules.readOnly && !shellRedirect.MatchString(word) {
			if problem := writeOption(seen, word); problem != "" {
				violations = append(violations, fmt.Sprintf("%s 第 %d 行%s（脚本只读）", name, lines[index], problem))
			}
		}
		switch {
		case shellRedirectOp.MatchString(word):
			index++
		case shellRedirect.MatchString(word):
		case shell && word == "-c" && index+1 < len(words):
			index++
			nested(index)
		case commandName == "eval":
			nested(index)
		case commandName == "sed" && strings.HasPrefix(word, "-"):
			if !sedOption.MatchString(word) {
				violations = append(violations, fmt.Sprintf("%s 第 %d 行的 sed 用了不认识的选项", name, lines[index]))
			}
		case commandName == "sed":
			if ok && !simpleSed.MatchString(literal) {
				violations = append(violations, fmt.Sprintf("%s 第 %d 行的 sed 脚本不是简单的替换（不能带 w、e 等会写文件或执行"+
					"命令的标志）", name, lines[index]))
			}
		case wrapped && ok && !strings.HasPrefix(literal, "-"):
			check(index)
			if base := commandBase(word); base == "bash" || base == "sh" || base == "dash" {
				shell = true
			}
		}
	}
	return violations
}

// findWriteActions 为 find 会写文件的动作
var findWriteActions = []string{"-delete", "-fprint", "-fprint0", "-fprintf", "-fls"}

// writeOption 返回只读的脚本里一个参数会让前面的命令（seen）写文件的说明，没有时为空：sed 的 -i（含合写的短选项）与
// --in-place、sort 的 -o 与 --output、find 的 -delete 与 -fprint 等；awk 只许 -F、-v 与 --，程序（不以 - 开头的单词）里不许有
// >、| 与 system（输出重定向、管道与执行命令）。读不出原文的单词按去掉开头引号的原文看
func writeOption(seen []string, word string) string {
	text, ok := literalWord(word)
	if !ok {
		text = strings.TrimLeft(word, `"'`)
	}
	short := strings.HasPrefix(text, "-") && !strings.HasPrefix(text, "--")
	for _, command := range seen {
		switch command {
		case "sed":
			if strings.HasPrefix(text, "--in-place") || (short && strings.Contains(text, "i")) {
				return " sed 带了就地修改的选项 " + text
			}
		case "sort":
			if strings.HasPrefix(text, "--output") || (short && strings.Contains(text, "o")) {
				return " sort 带了写文件的选项 " + text
			}
		case "find":
			if slices.Contains(findWriteActions, text) {
				return " find 带了写文件的动作 " + text
			}
		case "awk", "gawk", "mawk", "nawk":
			switch {
			case strings.HasPrefix(text, "-"):
				if text != "--" && !strings.HasPrefix(text, "-F") && !strings.HasPrefix(text, "-v") {
					return " awk 带了不认识的选项 " + text
				}
			case strings.ContainsAny(text, ">|") || strings.Contains(text, "system"):
				return " awk 的程序里有输出重定向、管道或 system"
			}
		}
	}
	return ""
}

// redirectParts 为一个重定向：文件描述符、运算符、紧跟的目标（为空时目标是下一个单词）
var redirectParts = regexp.MustCompile(`^([0-9]*)(<<<|<<-?|<>|>>|>\||<&|>&|&>>|&>|<|>)(.*)$`)

// fdTarget 为 >& 的目标里的文件描述符（&N、&N-、&-）
var fdTarget = regexp.MustCompile(`^(?:[0-9]+-?|-)$`)

// writeRedirects 返回一个简单命令里目标不是 /dev/null 或 &N 的输出重定向（>、>>、>|、&>、&>>、>&、<>；输入重定向不算）。单词
// 中间引号外的 < 或 > 也算（bash 在那里断开单词）；[[ … ]] 里的 < 与 > 是比较，进程替换 <(…)、>(…) 里的命令另算
func writeRedirects(name string, command shellCommand) []string {
	var violations []string
	words, lines := command.words, command.lines
	test := false
	for index := 0; index < len(words); index++ {
		word := words[index]
		switch {
		case word == "[[":
			test = true
			continue
		case word == "]]":
			test = false
			continue
		case test:
			continue
		}
		at := unquotedRedirect(word)
		if at < 0 {
			continue
		}
		start := at
		for start > 0 && word[start-1] >= '0' && word[start-1] <= '9' {
			start--
		}
		if start == at && start > 0 && word[start-1] == '&' {
			start--
		}
		match := redirectParts.FindStringSubmatch(word[start:])
		if match == nil {
			continue
		}
		line, op, target := lines[index], match[2], match[3]
		if target == "" && index+1 < len(words) {
			index++
			target = words[index]
		}
		if slices.Contains([]string{"<", "<<", "<<-", "<<<", "<&"}, op) {
			continue
		}
		literal, ok := literalWord(target)
		if ok && (literal == "/dev/null" || (op == ">&" && fdTarget.MatchString(literal))) {
			continue
		}
		violations = append(violations, fmt.Sprintf("%s 第 %d 行的重定向 %s 写到 %s，只读的脚本只许写到 /dev/null 或 &N", name, line,
			op, target))
	}
	return violations
}

// unquotedRedirect 返回单词里第一个引号外、不是进程替换的 < 或 > 的下标，没有时为 -1（跳过 '…'、"…"、\ 转义与 ${…}）
func unquotedRedirect(word string) int {
	for at := 0; at < len(word); at++ {
		switch c := word[at]; {
		case c == '\\':
			at++
		case c == '\'':
			end := strings.IndexByte(word[at+1:], '\'')
			if end < 0 {
				return -1
			}
			at += end + 1
		case c == '"':
			at = shellClosingQuote(word, at)
		case strings.HasPrefix(word[at:], "${"):
			at = shellClosing(word, at+1)
		case (c == '<' || c == '>') && !strings.HasPrefix(word[at+1:], "("):
			return at
		}
	}
	return -1
}

// withoutRedirects 返回去掉重定向（运算符与它的目标）之后的单词
func withoutRedirects(words []string) []string {
	var out []string
	for index := 0; index < len(words); index++ {
		switch word := words[index]; {
		case shellRedirectOp.MatchString(word):
			index++
		case shellRedirect.MatchString(word):
		default:
			out = append(out, word)
		}
	}
	return out
}

// rootPrefixViolations 返回脚本 text（原样的模板）违反 5.5a 规则的地方：PATH= 那一行、注释、heredoc 正文与允许的路径之外的绝对
// 路径（包括单独的 /）没有写成 "$ROOT/…"；在命令位置上用了不在 rules 桩清单里的、或者不是 rules 允许的写法的会改动系统状态的
// 命令；sed 的脚本不是简单的替换；一个 "$ROOT/…" 也没有（检查没有生效）
func rootPrefixViolations(name, text string, rules rootScriptRules) []string {
	var violations []string
	skeleton := shellSkeleton(templateActionPattern.ReplaceAllString(text, "''"), true)
	prefixed := 0
	for number, line := range strings.Split(skeleton, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "PATH=") {
			continue
		}
		line = strings.ReplaceAll(sedExpression.ReplaceAllString(line, "''"), "/dev/null", "")
		if userCommand.MatchString(line) {
			line = userShell.ReplaceAllString(line, "")
		}
		prefixed += len(rootPrefixed.FindAllString(line, -1))
		for _, match := range absolutePath.FindAllStringSubmatch(line, -1) {
			violations = append(violations, fmt.Sprintf("%s 第 %d 行的绝对路径 %s 没有写成 \"$ROOT/…\"", name, number+1, match[1]))
		}
		if loneSlash.MatchString(line) {
			violations = append(violations, fmt.Sprintf("%s 第 %d 行的绝对路径 / 没有写成 \"$ROOT/…\"", name, number+1))
		}
	}
	for _, command := range shellCommands(skeleton, 1) {
		violations = append(violations, commandViolations(name, command, rules)...)
	}
	if prefixed == 0 {
		violations = append(violations, name+" 里没有一个 \"$ROOT/…\" 路径：检查没有生效")
	}
	return violations
}

// TestScriptsRootPrefixed 静态：以 root 跑的脚本里，PATH= 那一行、heredoc 正文与 /dev/null 之外的绝对路径一律写成 "$ROOT/…"
// （useradd/usermod 那一行的 shell 参数 /bin/bash 是写进用户表的值，不是要动的文件；sed 只用简单的替换）；在命令位置上用到的、
// 会改动系统状态的命令都在这个脚本自己的桩清单里（路径里、参数里、引号里的同名单词不算），预检里的这些命令还只能是几条只读的
// 写法，预检另查只读规则（rootScriptRules.readOnly：不写文件的命令、选项与重定向）。检查 root-setup.sh.tmpl 与 preflight.sh
func TestScriptsRootPrefixed(t *testing.T) {
	for _, name := range rootScriptNames {
		if _, ok := rootScriptRulesFor[name]; !ok {
			t.Errorf("%s 没有命令规则", name)
		}
	}
	for name, text := range readRootScripts(t) {
		for _, violation := range rootPrefixViolations(name, text, rootScriptRulesFor[name]) {
			t.Error(violation)
		}
	}
	// 检查本身：违反规则的写法都要认出来，允许的写法不报
	samples := []struct {
		text       string
		violations int
	}{
		{"main() {\ncat \"$ROOT/etc/os-release\" 2>/dev/null\ncommand -v crontab >/dev/null\nuseradd --shell /bin/bash x\n}\n", 0},
		{"main() {\nPATH=/usr/sbin:/usr/bin\ncat <<'E' >\"$ROOT/x\"\n/etc/y\nE\nsed -i 's/^a=.*/b/' \"$ROOT/z\" # /etc/z\n}\n", 0},
		{"main() {\ncat /etc/os-release \"$ROOT/x\"\n}\n", 1},
		{"main() {\nrm -f \"/etc/x\" \"$ROOT\"/etc/z\n}\n", 3},
		{"main() {\ncat >/etc/default/earlyoom <<'E'\nx\nE\n}\n", 2},
		{"main() {\ntimedatectl set-ntp true; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nx={{q .InstallDir}}; ls \"$ROOT$x\" \"$ROOT/etc/x\"\n}\n", 0},
		// 不在命令位置上的同名单词不算（5c 的预检要读 sources.list、用 getent passwd）
		{"main() {\ncat \"$ROOT/etc/apt/sources.list\" \"$ROOT/etc/apt/sources.list.d\"/*.list\n}\n", 0},
		{"main() {\ngetent passwd \"$U\" >/dev/null; cut -d: -f1 \"$ROOT/etc/passwd\"\n}\n", 0},
		{"main() {\necho 'service ok' \"$ROOT/x\"; printf '%s\\n' \"install $(id -u)\"\n}\n", 0},
		{"main() {\nif command -v timedatectl >/dev/null; then :; fi; x=\"$(sudo -l -U \"$U\")\"; cat \"$ROOT/x\"\n}\n", 0},
		{"main() {\nrunuser -u x -- bash -c '\n  sed -E -e \"s/^ a//\" -e \"s/b\\$//\" \"$1\"\n' a \"$ROOT/x\"\n}\n", 0},
		// 命令位置：赋值、保留字、重定向之后，命令替换（包括双引号里的）、bash -c 的脚本、包装命令之后
		{"main() {\nLC_ALL=C crontab -r; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nif ! passwd -l root; then :; fi; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\n>/dev/null 2>&1 crontab -r; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nx=\"$(timedatectl set-ntp true)\"; y=`apt install z`; cat \"$ROOT/x\"\n}\n", 2},
		{"main() {\ncat <(service cron stop) \"$ROOT/x\"\n}\n", 1},
		{"main() {\nrunuser -u x -- bash -c '\n  crontab -r\n' a \"$ROOT/x\"\n}\n", 1},
		{"main() {\nnice -n 5 timedatectl set-ntp true; exec /usr/bin/env crontab -r; cat \"$ROOT/x\"\n}\n", 3},
		// 允许的绝对路径收窄：shell 参数只在 useradd/usermod 那一行；sed 带 w、e 标志；单独的 /
		{"main() {\nchmod -s /bin/bash; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nsed -i 's/a/b/w /etc/cron.d/x' \"$ROOT/y\"\n}\n", 2},
		{"main() {\nsed -n 's/a/b/e' \"$ROOT/y\"; sed -f x \"$ROOT/y\"\n}\n", 3},
		{"main() {\ncd / && rm -f etc/x; cat \"$ROOT/x\"\n}\n", 1},
	}
	for _, sample := range samples {
		if got := rootPrefixViolations("sample", sample.text, rootScriptRulesFor["root-setup.sh.tmpl"]); len(got) != sample.violations {
			t.Errorf("%q 认出了 %d 处（%q），要 %d 处", sample.text, len(got), got, sample.violations)
		}
	}
	// 预检的规则：桩清单是预检自己的（root 装机脚本有桩的 ufw、usermod 在这里没有）；有桩的命令也只能是几条只读的写法；只读规则
	readOnly := []struct {
		text       string
		violations int
	}{
		{"main() {\nx=\"$(timedatectl show -p NTPSynchronized --value 2>/dev/null)\"; systemctl is-active cron >/dev/null; cat \"$ROOT/x\"\n}\n", 0},
		{"main() {\nsudo -l -U \"$NODE_USER\" 2>/dev/null | awk 1; runuser -u \"$NODE_USER\" -- cat -- \"$ROOT$ak\" 2>/dev/null\n" +
			"cat \"$ROOT/x\"\n}\n", 0},
		{"main() {\nsshd -T -C \"$spec\" 2>&1 >/dev/null; command -v crontab >/dev/null; cat \"$ROOT/x\"\n}\n", 0},
		{"main() {\nufw status >/dev/null 2>&1; cat \"$ROOT/x\"\n}\n", 2},
		{"main() {\nusermod -s /bin/bash nobody >/dev/null 2>&1; cat \"$ROOT/x\"\n}\n", 2},
		{"main() {\nsystemctl restart ssh >/dev/null 2>&1; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nx=\"$(timedatectl set-ntp false 2>/dev/null)\"; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nsudo -l -U \"$NODE_USER\" systemctl stop ssh; cat \"$ROOT/x\"\n}\n", 2},
		{"main() {\nrunuser -u \"$NODE_USER\" -- rm -f -- \"$ROOT$ak\"; cat \"$ROOT/x\"\n}\n", 2},
		{"main() {\nsshd -t; cat \"$ROOT/x\"\n}\n", 1},
		{"main() {\nx=\"$({ runuser -u nobody -- fc-list 2>/dev/null || true; } | LC_ALL=C sort | sha256sum)\"; cat \"$ROOT/x\"\n}\n", 0},
		// 只读：会写文件的命令（复查时插进预检、原来的检查与桩运行都没认出的两组）
		{"main() {\nchmod 0666 \"$ROOT/etc/shadow\" 2>/dev/null; rm -f \"$ROOT/etc/sudoers.d/90-cloud-init-users\" 2>/dev/null\n" +
			"ln -sf \"$ROOT/bin/bash\" \"$ROOT/usr/local/sbin/x\" 2>/dev/null\n}\n", 3},
		{"main() {\nprintf 'x\\n' >>.preflight-trace 2>/dev/null; mv -f \"$ROOT/etc/ssh/sshd_config.d/50-cloud-init.conf\" " +
			"\"$ROOT/etc/ssh/x\" 2>/dev/null\n}\n", 2},
		{"main() {\ncat \"$ROOT/x\" | tee \"$ROOT/y\" >/dev/null; \"$ROOT/bin/rm\" -f \"$ROOT/z\"\n}\n", 2},
		// 只读：写文件的选项
		{"main() {\nsed -Ei 's/a/b/' \"$ROOT/x\"; LC_ALL=C sort -u -o \"$ROOT/y\" \"$ROOT/x\"\n}\n", 2},
		{"main() {\nfind \"$ROOT/tmp\" -name x -delete; runuser -u x -- sed 's/a/b/' --in-place=.b \"$ROOT/y\"\n}\n", 3},
		{"main() {\nawk '{ print > \"f\" }' \"$ROOT/x\"; awk -i inplace 1 \"$ROOT/x\"; awk 'BEGIN { system(\"id\") }'\n}\n", 3},
		// 只读：输出重定向只许到 /dev/null 或 &N（输入重定向、[[ ]] 里的比较不算）
		{"main() {\nexec 3>\"$ROOT/x\"; echo x>\"$ROOT/y\"; while read -r l; do :; done >\"$ROOT/z\"\n" +
			"cat <<'E' >>\"$ROOT/w\"\nbody\nE\nprintf x >&\"$f\" 2<>\"$ROOT/v\"\n}\n", 6},
		// [[ … ]] 里的 &&、||、( ) 不分隔命令（不然后半截的 "$b" 会被当成读不出原文的命令名）；]] 之后的 && 照样分隔
		{"main() {\nif [[ -n \"$a\" && \"$b\" != /* ]] && [[ ( \"$a\" == x || \"$b\" == y ) ]]; then cat \"$ROOT/x\"; fi\n}\n", 0},
		{"main() {\n[[ -n \"$a\" && \"$b\" != y ]] && rm -f \"$ROOT/x\"; [[ -d \"$ROOT/y\" ]]||chmod 0 \"$ROOT/y\"\n}\n", 2},
		{"main() {\necho [[ && rm -f \"$ROOT/x\"\n}\n", 1},
		{"main() {\nx=\"$(sshd -T -C \"$spec\" 2>&1 >/dev/null)\"; read -r -a n < <(printf '%s\\n' \"$x\")\n" +
			"cat \"$ROOT/x\" 2>/dev/null >&2 &>/dev/null 1>&2- <<<\"$x\"; [[ \"$a\" > \"$b\" ]] && echo x >&-\n}\n", 0},
	}
	for _, sample := range readOnly {
		if got := rootPrefixViolations("sample", sample.text, rootScriptRulesFor["preflight.sh"]); len(got) != sample.violations {
			t.Errorf("预检规则：%q 认出了 %d 处（%q），要 %d 处", sample.text, len(got), got, sample.violations)
		}
	}
}

// isolatedScripts 返回要检查隔离写法的脚本：渲染好的 root-setup，以及模板动作换成空字符串的 preflight.sh
func isolatedScripts(t *testing.T) map[string]string {
	t.Helper()
	p := testRootSetupParams(t)
	p.DisableRootPassword, p.UFWControllerOnly = true, true
	scripts := map[string]string{"root-setup.sh.tmpl": renderForTest(t, p)}
	for name, text := range readRootScripts(t) {
		if name != "root-setup.sh.tmpl" {
			scripts[name] = templateActionPattern.ReplaceAllString(text, "''")
		}
	}
	return scripts
}

var (
	// outsideMain 为 main 之前允许的行（在保留引号的骨架上看）：set 选项，以及取值为常量的赋值（只用字母、数字与 _./:+=,@%-，或者
	// 是一个单引号字符串）。命令替换（含双引号里的）在 main </dev/null 之前执行，会读走脚本剩下的部分（D57）
	outsideMain = regexp.MustCompile(`^(?:set(?: [-+][A-Za-z]+| -o [a-z]+| pipefail)+|[A-Za-z_][A-Za-z0-9_]*=(?:[A-Za-z0-9_./:+=,@%-]*|'[^']*'))$`)
	// braceOpen、braceClose 为作为单词的 { 与 }（不是 ${…} 里的）
	braceOpen  = regexp.MustCompile(`(?:^|[\s;&|()])\{(?:\s|$)`)
	braceClose = regexp.MustCompile(`(?:^|[\s;])\}(?:[\s;)|&]|$)`)
)

// isolationViolations 返回渲染好的脚本违反 D57 的地方：没有 main() {；main 之前有 set 与常量赋值以外的命令；main 之后不是只有
// 一行 main </dev/null；main 里没有 export DEBIAN_FRONTEND=noninteractive、NEEDRESTART_MODE=l、UCF_FORCE_CONFFOLD=1
func isolationViolations(name, script string) []string {
	// 两种骨架的行一一对应：引号换成 Q 的用来找 main 与配对的花括号，保留引号的用来看 main 之前的赋值
	folded := strings.Split(shellSkeleton(script, false), "\n")
	quoted := strings.Split(shellSkeleton(script, true), "\n")
	if len(folded) != len(quoted) {
		return []string{name + " 的两种骨架行数不同：检查没有生效"}
	}
	var lines, raw []string
	for index, line := range folded {
		if line = strings.TrimSpace(line); line != "" {
			lines, raw = append(lines, line), append(raw, strings.TrimSpace(quoted[index]))
		}
	}
	start := slices.Index(lines, "main() {")
	if start < 0 {
		return []string{name + " 里没有 main() {"}
	}
	var violations []string
	for _, line := range raw[:start] {
		if !outsideMain.MatchString(line) {
			violations = append(violations, fmt.Sprintf("%s 在 main 之前有命令：%q", name, line))
		}
	}
	depth, end := 0, -1
	for index := start; index < len(lines) && end < 0; index++ {
		depth += len(braceOpen.FindAllString(lines[index], -1)) - len(braceClose.FindAllString(lines[index], -1))
		if depth == 0 {
			end = index
		}
	}
	if end < 0 || !slices.Equal(lines[end+1:], []string{"main </dev/null"}) {
		return append(violations, fmt.Sprintf("%s 的 main 之后不是只有一行 main </dev/null：%q", name, lines[max(end+1, start):]))
	}
	exports := map[string]bool{}
	for _, line := range lines[start:end] {
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			for _, word := range strings.Fields(rest) {
				exports[word] = true
			}
		}
	}
	for _, want := range []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=l", "UCF_FORCE_CONFFOLD=1"} {
		if !exports[want] {
			violations = append(violations, fmt.Sprintf("%s 的 main 里没有 export %s", name, want))
		}
	}
	return violations
}

// TestScriptsIsolated 渲染出的脚本（D57）：整个正文在 main() { … } 里，最后一行是 main </dev/null，函数外只有 set 与常量赋值
// （没有命令替换）；main 里 export 了 NEEDRESTART_MODE=l、UCF_FORCE_CONFFOLD=1 与 DEBIAN_FRONTEND=noninteractive。检查
// root-setup 与 preflight.sh
func TestScriptsIsolated(t *testing.T) {
	for name, script := range isolatedScripts(t) {
		for _, violation := range isolationViolations(name, script) {
			t.Error(violation)
		}
	}
	// 检查本身：违反规则的写法都要认出来，允许的写法不报
	const exports = "export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l UCF_FORCE_CONFFOLD=1\n"
	samples := []struct {
		script     string
		violations int
	}{
		{"#!/bin/bash\n# 说明\nset -uo pipefail\nA=1\nmain() {\n" + exports + "f() { echo '}'; }\nif x; then { y; }; fi\n}\nmain </dev/null\n", 0},
		{"set -u\necho hi\nmain() {\n" + exports + "}\nmain </dev/null\n", 1},
		{"main() {\n" + exports + "}\necho after\nmain </dev/null\n", 1},
		{"main() {\n" + exports + "}\nmain\n", 1},
		{"main() {\nexport DEBIAN_FRONTEND=noninteractive\n}\nmain </dev/null\n", 2},
		{"echo no main\n", 1},
		{"set -euo pipefail\nA=/usr/bin:/bin\nB='x $(y) z'\nC=\nmain() {\n" + exports + "}\nmain </dev/null\n", 0},
		// main 之前的命令替换读走脚本剩下的部分：取值里有 $(、反引号、进程替换或别的展开都不行
		{"set -euo pipefail\nX=$(cat)\nmain() {\n" + exports + "}\nmain </dev/null\n", 1},
		{"set -euo pipefail\nX=\"$(cat)\"\nmain() {\n" + exports + "}\nmain </dev/null\n", 1},
		{"set -euo pipefail\nX=`id`\nmain() {\n" + exports + "}\nmain </dev/null\n", 1},
		{"X=$(<\"$f\")\nY=<(cat)\nZ=\"$HOME\"\nmain() {\n" + exports + "}\nmain </dev/null\n", 3},
	}
	for _, sample := range samples {
		if got := isolationViolations("sample", sample.script); len(got) != sample.violations {
			t.Errorf("%q 认出了 %d 处（%q），要 %d 处", sample.script, len(got), got, sample.violations)
		}
	}
}

// TestParseRootSetupOutput 取出 @@STEP 与 @@NOTE；密钥装好的标记；失败的类别与原因
func TestParseRootSetupOutput(t *testing.T) {
	out := "Reading package lists...\n@@STEP apt-update\n@@STEP authorized-key\n@@NOTE 已删除其他主控的密钥 c-0123456789abcdef \r\n" +
		"@@STEP key-installed\n@@STEP Bad\n @@STEP x\n@@NOTE \n@@NOTE " + strings.Repeat("长", 1200) + "\n@@NOTE \xff\n" +
		"@@STEP disable-root-password"
	report := ParseRootSetupOutput([]byte(out))
	if !slices.Equal(report.Steps, []string{"apt-update", "authorized-key", "key-installed", "disable-root-password"}) {
		t.Fatalf("子步骤为 %q", report.Steps)
	}
	if len(report.Notes) != 2 || report.Notes[0] != "已删除其他主控的密钥 c-0123456789abcdef" ||
		report.Notes[1] != strings.Repeat("长", maxRootSetupNoteRunes) {
		t.Fatalf("说明为 %q", report.Notes)
	}
	if !report.KeyInstalled() || report.LastStep() != "disable-root-password" {
		t.Fatal("密钥装好的标记或最后一个子步骤不对")
	}
	failure := report.Failure(21)
	if failure == nil || failure.Category != CategoryRootScript || failure.Text != "root 装机脚本在“disable-root-password”失败（退出码 21）" {
		t.Fatalf("失败为 %+v", failure)
	}
	if failure := report.Failure(0); failure == nil || failure.Text != "root 装机脚本没有执行完（停在“disable-root-password”）" {
		t.Fatalf("没走到 done 时为 %+v", failure)
	}
	if failure := ParseRootSetupOutput(nil).Failure(255); failure == nil || failure.Text != "root 装机脚本在“开头”失败（退出码 255）" {
		t.Fatalf("没有子步骤时为 %+v", failure)
	}
	done := ParseRootSetupOutput([]byte("@@STEP apt-update\n@@STEP done\n"))
	if done.Failure(0) != nil || done.KeyInstalled() {
		t.Fatal("执行完的输出被当成失败，或误报密钥已装好")
	}
	var many strings.Builder
	for range maxRootSetupNotes + 10 {
		many.WriteString("@@NOTE x\n")
	}
	if got := len(ParseRootSetupOutput([]byte(many.String())).Notes); got != maxRootSetupNotes {
		t.Fatalf("说明留了 %d 条", got)
	}
}

// TestParityScript ParityScript 返回嵌入的 parity.sh 的副本
func TestParityScript(t *testing.T) {
	script := ParityScript()
	if !bytes.Equal(script, parityScript) || !bytes.HasSuffix(script, []byte("main \"$@\" </dev/null\n")) {
		t.Fatal("ParityScript 不是嵌入的 parity.sh")
	}
	script[0] = 'x'
	if parityScript[0] == 'x' {
		t.Fatal("ParityScript 返回的不是副本")
	}
}

// testHooksViolations 返回 Go 源文件 src（name 为从仓库根算起、以 / 分隔的路径，如 internal/app/x.go）里违反测试钩子规则的地方，
// 不论文件是否导入 fleet（持有 *clusterFleet 或靠类型推断拿到 RootSetupParams 的文件不必导入它）：
//   - clusterFleet 的 testHooks 字段：不能给 X.testHooks 或 X.testHooks.Y 赋值（含 ++/--），不能取它的地址，不能在复合字面量里
//     写 testHooks:；
//   - fleet 的 TestHooks 与 Test 字段：不能构造 TestHooks、声明 TestHooks 变量、给 X.Test 或 X.Test.Y 赋值（含 ++/--）、取它的
//     地址；复合字面量里的 Test: 键（不论字面量的类型是写出来的、别名还是省略的）只允许 cluster_provision.go 写成 <x>.testHooks；
//     RootSetupParams 与 PreflightParams 的字面量不能不带键。internal/waa/ 下（vendored goja，§0.4 不许改）有自己的同名 Test
//     字段，不做这一类检查
func testHooksViolations(name, src string) ([]string, error) {
	checkTest := !strings.HasPrefix(name, "internal/waa/")
	if !strings.Contains(src, "testHooks") && !(checkTest && strings.Contains(src, "Test")) {
		return nil, nil
	}
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	typeName := func(expression ast.Expr) string {
		switch expression := expression.(type) {
		case *ast.Ident:
			return expression.Name
		case *ast.SelectorExpr:
			return expression.Sel.Name
		case *ast.StarExpr:
			if inner, ok := expression.X.(*ast.Ident); ok {
				return inner.Name
			}
			if inner, ok := expression.X.(*ast.SelectorExpr); ok {
				return inner.Sel.Name
			}
		}
		return ""
	}
	// target 判断 expression 是不是 X.<field> 或 X.<field>.Y
	target := func(expression ast.Expr, field string) bool {
		selector, ok := expression.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if selector.Sel.Name == field {
			return true
		}
		inner, ok := selector.X.(*ast.SelectorExpr)
		return ok && inner.Sel.Name == field
	}
	isHooksTarget := func(expression ast.Expr) bool {
		return target(expression, "testHooks") || (checkTest && target(expression, "Test"))
	}
	var violations []string
	report := func(node ast.Node, what string) {
		violations = append(violations, fileSet.Position(node.Pos()).String()+"："+what)
	}
	base := filepath.Base(name)
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CompositeLit:
			kind := typeName(node.Type)
			if checkTest && kind == "TestHooks" {
				report(node, "构造了 TestHooks")
			}
			if checkTest && (kind == "RootSetupParams" || kind == "PreflightParams") && len(node.Elts) > 0 {
				if _, keyed := node.Elts[0].(*ast.KeyValueExpr); !keyed {
					report(node, kind+" 的字面量不带键")
				}
			}
			for _, element := range node.Elts {
				pair, ok := element.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := pair.Key.(*ast.Ident)
				if !ok {
					continue
				}
				switch {
				case key.Name == "testHooks":
					report(pair, "在字面量里设置了 testHooks")
				case checkTest && key.Name == "Test":
					value, ok := pair.Value.(*ast.SelectorExpr)
					if base != "cluster_provision.go" || !ok || value.Sel.Name != "testHooks" {
						report(pair, "Test: 只能在 cluster_provision.go 里写成 <x>.testHooks")
					}
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				if isHooksTarget(lhs) {
					report(lhs, "给测试钩子赋值")
				}
			}
		case *ast.IncDecStmt:
			if isHooksTarget(node.X) {
				report(node, "给测试钩子赋值")
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND && isHooksTarget(node.X) {
				report(node, "取了测试钩子的地址")
			}
		case *ast.ValueSpec:
			if checkTest && node.Type != nil && typeName(node.Type) == "TestHooks" {
				report(node, "声明了 TestHooks 变量")
			}
		}
		return true
	})
	return violations, nil
}

// TestTestHooksOnlyFromTests 扫描 internal/ 下的非测试 Go 文件（不论是否导入 fleet；internal/waa/ 下只查 testHooks 字段）：
// TestHooks 的值或字段只在 setup.go 里声明，非测试代码里唯一的赋值是 cluster_provision.go（提交 6 起）的 Test: fleet.testHooks；
// clusterFleet 的 testHooks 字段只在 _test.go 里设置。目前还没有 cluster_provision.go，应当没有任何赋值
func TestTestHooksOnlyFromTests(t *testing.T) {
	internal := filepath.Join("..", "..")
	files := 0
	err := filepath.WalkDir(internal, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(internal, path)
		if err != nil {
			return err
		}
		files++
		violations, err := testHooksViolations("internal/"+filepath.ToSlash(rel), string(data))
		if err != nil {
			return err
		}
		for _, violation := range violations {
			t.Error(violation)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("只扫描了 %d 个文件：internal/ 没找对", files)
	}
	// 检查本身：违反规则的写法都要认出来，允许的写法不报
	const header = "package app\n\nimport \"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet\"\n\n"
	samples := []struct {
		name, body string
		violations int
	}{
		{"cluster_provision.go", "func f(c *clusterFleet) { _ = fleet.RootSetupParams{NodePort: 1, Test: c.testHooks} }\n", 0},
		{"cluster_provision.go", "func f(c *clusterFleet) { _ = fleet.PreflightParams{Test: c.testHooks} }\n", 0},
		{"cluster_fleet.go", "type clusterFleet struct{ testHooks fleet.TestHooks }\n", 0},
		{"cluster_fleet.go", "func f(c *clusterFleet) { _ = fleet.RootSetupParams{Test: c.testHooks} }\n", 1},
		{"cluster_provision.go", "func f() { _ = fleet.RootSetupParams{Test: fleet.TestHooks{Root: \"/x\"}} }\n", 2},
		{"cluster_provision.go", "func f(p *fleet.RootSetupParams) { p.Test = fleet.TestHooks{} }\n", 2},
		{"cluster_provision.go", "func f(p *fleet.RootSetupParams) { p.Test.Root = \"/x\" }\n", 1},
		{"cluster_fleet.go", "func f(c *clusterFleet) { c.testHooks = c.testHooks }\n", 1},
		{"cluster_fleet.go", "func f(c *clusterFleet) { c.testHooks.PathPrefix = \"/x\" }\n", 1},
		{"cluster_fleet.go", "func f() *clusterFleet { return &clusterFleet{testHooks: fleet.TestHooks{}} }\n", 2},
		{"cluster_fleet.go", "var hooks fleet.TestHooks\n", 1},
		{"cluster_fleet.go", "func f(p fleet.RootSetupParams) string { return p.Test.Root }\n", 0},
		{"cluster_fleet.go", "func f(p *fleet.RootSetupParams) { h := &p.Test; h.Root = \"/x\" }\n", 1},
		{"cluster_fleet.go", "type params = fleet.RootSetupParams\n\nfunc f(c *clusterFleet) params { return params{Test: c.testHooks} }\n", 1},
		{"cluster_provision.go", "func f(h fleet.TestHooks) { _ = fleet.PreflightParams{\"a\", h} }\n", 1},
	}
	for _, sample := range samples {
		violations, err := testHooksViolations("internal/app/"+sample.name, header+sample.body)
		if err != nil {
			t.Fatal(err)
		}
		if len(violations) != sample.violations {
			t.Errorf("%s：%q 认出了 %d 处（%q），要 %d 处", sample.name, sample.body, len(violations), violations, sample.violations)
		}
	}
	// 不导入 fleet 的文件：testHooks 字段与 Test 字段照样检查（持有 *clusterFleet 或靠类型推断拿到 RootSetupParams 的文件不必
	// 导入 fleet）；只有 internal/waa/ 下（goja 自己的同名 Test 字段）不查 Test
	const goja = "package parser\n\nfunc f(n *node) { n.Test = nil; n.Test.X++; _ = &n.Test; _ = node{Test: nil} }\n"
	others := []struct {
		name, src  string
		violations int
	}{
		{"internal/waa/goja/parser/x.go", goja, 0},
		{"internal/waa/goja/parser/x.go", "package parser\n\nfunc f(c *clusterFleet) { c.testHooks.Root = \"/x\" }\n", 1},
		{"internal/app/x.go", goja, 4},
		{"internal/app/waa.go", goja, 4},
		{"internal/app/cluster.go", "package app\n\nimport \"os\"\n\nfunc f(c *clusterFleet) { c.testHooks.Root = os.Getenv(\"X\") }\n", 1},
		{"internal/app/server.go", "package app\n\nfunc f(c *clusterFleet, s *Server) { c.testHooks = s.hooks }\n", 1},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(s *Server) { s.fleet.testHooks.PathPrefix = \"/x\" }\n", 1},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(h hooks) *clusterFleet { return &clusterFleet{testHooks: h} }\n", 1},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(c *clusterFleet) *hooks { return &c.testHooks }\n", 1},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(c *clusterFleet) string { return c.testHooks.Root }\n", 0},
		{"internal/app/cluster_controller.go", "package app\n\nimport \"os\"\n\nfunc f(c *clusterFleet) { p := c.rootParams(); " +
			"p.Test.PathPrefix = os.Getenv(\"X\"); c.run(p) }\n", 1},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(c *clusterFleet, s *Server) { p := c.rootParams(); " +
			"p.Test = s.hooks(); c.run(p) }\n", 1},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(c *clusterFleet) string { return c.rootParams().Test.Root }\n", 0},
		{"internal/app/cluster_controller.go", "package app\n\nfunc f(h hooks) []params { return []params{{Test: h}} }\n", 1},
		{"internal/app/cluster_provision.go", "package app\n\nfunc f(c *clusterFleet) []params { return []params{{Test: c.testHooks}} }\n", 0},
		{"internal/app/cluster_controller.go", "package app\n\nvar hooks TestHooks\n", 1},
	}
	for _, other := range others {
		violations, err := testHooksViolations(other.name, other.src)
		if err != nil {
			t.Fatal(err)
		}
		if len(violations) != other.violations {
			t.Errorf("%s：%q 认出了 %d 处（%q），要 %d 处", other.name, other.src, len(violations), violations, other.violations)
		}
	}
}

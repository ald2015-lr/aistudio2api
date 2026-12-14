package fleet

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"golang.org/x/crypto/ssh"
)

// 装机时在节点上以 root 执行的脚本（root 装机脚本，规格附录 B；只读的预检脚本，附录 C）与主控本机的环境事实脚本。脚本都嵌在
// 程序里（ctlscript/），经 stdin 交给 bash -s，从不拼进远程命令行；模板的每个取值先按白名单校验，再经 shellQuote 写成单引号
// 字符串（§0.9 第 5 项）

// 安装目录在预检时的状态（D50）：不存在、root 所有的空目录、已经是节点用户的（含 start.sh，或者是 root 装机做到一半留下的：
// 空的或只有密钥目录）。别人的非空目录在预检就拦下，root 装机脚本只接受这三种
const (
	InstallDirAbsent = "absent"
	InstallDirEmpty  = "empty"
	InstallDirOurs   = "ours"
)

// RootSetupKeyInstalled 为 root 装机脚本里表示主控密钥已经装好的子步骤（紧跟在 authorized-key 之后的 @@STEP，D26）：主控读到
// 这一行就记下 key_installed，之后的子步骤失败时删除节点仍要到节点上撤销密钥
const RootSetupKeyInstalled = "key-installed"

// RootSetupDone 为 root 装机脚本的最后一个子步骤：没有它就不算执行完（即使退出码为 0）
const RootSetupDone = "done"

// rootSetupDispatcherDelimiter 为 root 装机脚本里装分发器的引号 heredoc 的结束标记：分发器里不能有与它相同的一行
const rootSetupDispatcherDelimiter = "AISTUDIO2API_CTL_EOF"

// root 装机脚本参数的上限
const (
	// maxExtraFonts 为额外字体包的个数上限
	maxExtraFonts = 50
	// maxExtraFontBytes 为一个字体包名的字节上限
	maxExtraFontBytes = 100
	// maxScriptPathBytes 为 authorized_keys 与测试钩子路径的字节上限
	maxScriptPathBytes = 1024
	// maxRootSetupNotes 与 maxRootSetupNoteRunes 为解析 @@NOTE 时保留的条数与每条的字符上限
	maxRootSetupNotes     = 64
	maxRootSetupNoteRunes = 1000
)

var (
	// nodeUserPattern 为节点用户名（与分发器 conf 的 NODE_USER 同一条规则）
	nodeUserPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	// restrictedKeyLinePattern 为 RestrictedKeyLine 生成的一行：端口、可选的 from= 与主控 ID 分组取出再逐项核对
	restrictedKeyLinePattern = regexp.MustCompile(`^command="` + regexp.QuoteMeta(DispatcherPath) +
		`",restrict,port-forwarding,permitopen="127\.0\.0\.1:([0-9]+)",permitlisten="127\.0\.0\.1:1"(?:,from="([0-9a-fA-F.:]+)")?` +
		` ssh-ed25519 [A-Za-z0-9+/=]+ aistudio2api-controller-(c-[0-9a-f]{16})$`)
	// wantLocalePattern 为要生成的语言环境（如 en_US.UTF-8、C.UTF-8）
	wantLocalePattern = regexp.MustCompile(`^(?:[A-Za-z]{2,3}_[A-Z]{2}|C)\.(?:UTF-8|utf8)$`)
	// extraFontPattern 为额外安装的字体包名
	extraFontPattern = regexp.MustCompile(`^fonts-[a-z0-9][a-z0-9.+-]*$`)
	// scriptPathPattern 为写进脚本的绝对路径（再要求 path.Clean 不变：没有 .、.. 与空段，不以 / 结尾）
	scriptPathPattern = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
	// ipLiteralPattern 为 IP 字面量的字符（再由 net.ParseIP 核对；不带方括号与区域）
	ipLiteralPattern = regexp.MustCompile(`^[0-9a-fA-F.:]+$`)
	// rootSetupStepPattern 为 root 装机脚本输出里的子步骤标记
	rootSetupStepPattern = regexp.MustCompile(`^@@STEP ([a-z][a-z-]{0,63})$`)
)

// rootSetupTemplate 为解析好的 root 装机脚本模板：只有 q（shellQuote）一个函数
var rootSetupTemplate = template.Must(template.New("root-setup.sh").Option("missingkey=error").
	Funcs(template.FuncMap{"q": shellQuote}).Parse(rootSetupTemplateText))

// RootSetupParams 为 root 装机脚本的参数（RenderRootSetup 逐项校验）
type RootSetupParams struct {
	InstallDir, NodeUser string // cluster.ValidateInstallDir（D50 白名单）；aistudio
	InstallDirState      string // [rev] 预检结果：absent | empty | ours（D50；foreign 已在预检拦下）
	NodePort, SSHPort    int
	ControllerID         string // ^c-[0-9a-f]{16}$
	// KeyLine 为 RestrictedKeyLine 生成的一行：^command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,
	// permitopen="127\.0\.0\.1:[0-9]+",permitlisten="127\.0\.0\.1:1"(,from="[0-9a-fA-F.:]+")? ssh-ed25519 [A-Za-z0-9+/=]+
	// aistudio2api-controller-c-[0-9a-f]{16}$；另核对端口为 NodePort、注释里的主控 ID 为 ControllerID、from= 为 ControllerIP
	KeyLine                                string
	AuthorizedKeysPath                     string   // 预检的 sshd -T 结果（%h、%u 已替换），在安装目录下；默认 <安装目录>/.ssh/authorized_keys
	WantLocale                             string   // ^([A-Za-z]{2,3}_[A-Z]{2}|C)\.(UTF-8|utf8)$ 或空
	ExtraFonts                             []string // ^fonts-[a-z0-9][a-z0-9.+-]*$，最多 50 个
	DisableRootPassword, UFWControllerOnly bool
	ControllerIP                           string    // [rev] login 时以登录用户捕获的 SSH 客户端 IP（D58）：防火墙规则用
	Test                                   TestHooks // [rev] 只给测试（见下）；生产恒为零值
}

// TestHooks 为渲染脚本的测试钩子：Root 为文件操作的前缀，PathPrefix 加在脚本固定 PATH 之前（放桩命令）。
// 规则（测试 5.4）：非测试代码里只有 cluster_provision.go 从 clusterFleet.testHooks 原样赋值；testHooks 只在 _test.go 里设置
type TestHooks struct{ Root, PathPrefix string }

// rootSetupView 为模板看到的渲染视图：全是校验过的字符串，模板只用 {{q .X}}，外加唯一一个 {{.Dispatcher}}（引号 heredoc 里，
// 程序里的常量）
type rootSetupView struct {
	TestRoot, TestPathPrefix               string
	InstallDir, InstallDirState, NodeUser  string
	NodePort, SSHPort                      string
	ControllerID, KeyLine                  string
	AuthorizedKeysPath                     string
	WantLocale, ExtraFonts                 string
	DisableRootPassword, UFWControllerOnly string
	ControllerIP                           string
	Dispatcher                             string
}

// RenderRootSetup 逐项校验后生成全是字符串的渲染视图 rootSetupView（NodePort、SSHPort 用 strconv.Itoa，ExtraFonts 用空格连接，
// 两个开关为 "1"/"0"），模板只用 {{q .X}}，外加唯一一个 {{.Dispatcher}}（引号 heredoc 里，常量），见附录 B。
// 参数不对时返回的错误只写参数名与规则，不回显取值
func RenderRootSetup(p RootSetupParams) ([]byte, error) {
	return renderRootSetup(p, DispatcherScript)
}

// renderRootSetup 为 RenderRootSetup，分发器由调用方给出（测试用）
func renderRootSetup(p RootSetupParams, dispatcher []byte) ([]byte, error) {
	view, err := newRootSetupView(p, dispatcher)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := rootSetupTemplate.Execute(&out, view); err != nil {
		return nil, fmt.Errorf("渲染 root 装机脚本: %w", err)
	}
	return out.Bytes(), nil
}

// setupParamError 返回 root 装机脚本参数不对的错误（只写参数名与规则）
func setupParamError(field, rule string) error {
	return fmt.Errorf("root 装机脚本的参数 %s 不对：%s", field, rule)
}

// newRootSetupView 逐项校验 p，生成渲染视图
func newRootSetupView(p RootSetupParams, dispatcher []byte) (rootSetupView, error) {
	if err := validateTestHooks(p.Test); err != nil {
		return rootSetupView{}, err
	}
	if err := cluster.ValidateInstallDir(p.InstallDir); err != nil {
		return rootSetupView{}, fmt.Errorf("root 装机脚本的参数 InstallDir 不对：%w", err)
	}
	// 分发器读 cluster-ctl.conf 时 INSTALL_DIR、AUTHORIZED_KEYS 里有 .. 就拒收（不只是 .. 段）：这里照同一条规则拦下
	if strings.Contains(p.InstallDir, "..") {
		return rootSetupView{}, setupParamError("InstallDir", "不能含 ..（节点上的分发器不接受）")
	}
	switch p.InstallDirState {
	case InstallDirAbsent, InstallDirEmpty, InstallDirOurs:
	default:
		return rootSetupView{}, setupParamError("InstallDirState", "只能是 absent、empty 或 ours")
	}
	if !nodeUserPattern.MatchString(p.NodeUser) {
		return rootSetupView{}, setupParamError("NodeUser", "只能用小写字母、数字、_ 与 -（小写字母或 _ 开头，至多 32 个字符）")
	}
	if p.NodePort < 1 || p.NodePort > 65535 {
		return rootSetupView{}, setupParamError("NodePort", "必须是 1 到 65535")
	}
	if p.SSHPort < 1 || p.SSHPort > 65535 {
		return rootSetupView{}, setupParamError("SSHPort", "必须是 1 到 65535")
	}
	if cluster.ValidControllerID(p.ControllerID) != nil {
		return rootSetupView{}, setupParamError("ControllerID", "必须是 c- 加 16 位小写十六进制")
	}
	controllerIP := net.ParseIP(p.ControllerIP)
	if !ipLiteralPattern.MatchString(p.ControllerIP) || controllerIP == nil {
		return rootSetupView{}, setupParamError("ControllerIP", "必须是 IP 地址")
	}
	if err := validateKeyLine(p.KeyLine, p.NodePort, p.ControllerID, controllerIP); err != nil {
		return rootSetupView{}, err
	}
	authorizedKeys := p.AuthorizedKeysPath
	if authorizedKeys == "" {
		authorizedKeys = p.InstallDir + "/.ssh/authorized_keys"
	}
	if !validScriptPath(authorizedKeys) || strings.Contains(authorizedKeys, "..") {
		return rootSetupView{}, setupParamError("AuthorizedKeysPath", "必须是绝对路径，只能用字母、数字与 ._/-，不能含 ..")
	}
	// 在安装目录下（附录 B）：脚本以节点用户建它所在的目录并改成 0700（直接在安装目录里时就是安装目录本身）
	if !strings.HasPrefix(authorizedKeys, p.InstallDir+"/") {
		return rootSetupView{}, setupParamError("AuthorizedKeysPath", "必须在安装目录下")
	}
	if p.WantLocale != "" && !wantLocalePattern.MatchString(p.WantLocale) {
		return rootSetupView{}, setupParamError("WantLocale", "必须形如 en_US.UTF-8 或 C.UTF-8，或者为空")
	}
	if len(p.ExtraFonts) > maxExtraFonts {
		return rootSetupView{}, setupParamError("ExtraFonts", fmt.Sprintf("至多 %d 个", maxExtraFonts))
	}
	for _, font := range p.ExtraFonts {
		if len(font) > maxExtraFontBytes || !extraFontPattern.MatchString(font) {
			return rootSetupView{}, setupParamError("ExtraFonts", "每一项必须是 fonts- 开头的包名（小写字母、数字与 .+-）")
		}
	}
	body, err := heredocBody(dispatcher, rootSetupDispatcherDelimiter)
	if err != nil {
		return rootSetupView{}, err
	}
	return rootSetupView{
		TestRoot:            p.Test.Root,
		TestPathPrefix:      p.Test.PathPrefix,
		InstallDir:          p.InstallDir,
		InstallDirState:     p.InstallDirState,
		NodeUser:            p.NodeUser,
		NodePort:            strconv.Itoa(p.NodePort),
		SSHPort:             strconv.Itoa(p.SSHPort),
		ControllerID:        p.ControllerID,
		KeyLine:             p.KeyLine,
		AuthorizedKeysPath:  authorizedKeys,
		WantLocale:          p.WantLocale,
		ExtraFonts:          strings.Join(p.ExtraFonts, " "),
		DisableRootPassword: flag(p.DisableRootPassword),
		UFWControllerOnly:   flag(p.UFWControllerOnly),
		ControllerIP:        p.ControllerIP,
		Dispatcher:          body,
	}, nil
}

// validateTestHooks 校验测试钩子：为空，或是干净的绝对路径
func validateTestHooks(hooks TestHooks) error {
	if hooks.Root != "" && !validScriptPath(hooks.Root) {
		return setupParamError("Test.Root", "必须为空或干净的绝对路径（字母、数字与 ._/-）")
	}
	if hooks.PathPrefix != "" && !validScriptPath(hooks.PathPrefix) {
		return setupParamError("Test.PathPrefix", "必须为空或干净的绝对路径（字母、数字与 ._/-）")
	}
	return nil
}

// validScriptPath 判断 s 是否为能原样写进脚本的绝对路径：只用字母、数字与 ._/-，没有 .、.. 与空段，不以 / 结尾，不是 /
func validScriptPath(s string) bool {
	return len(s) <= maxScriptPathBytes && scriptPathPattern.MatchString(s) && path.Clean(s) == s
}

// validateKeyLine 校验装进 authorized_keys 的一行：RestrictedKeyLine 的格式，端口为 nodePort，注释为本主控的，from= 若有必须
// 是 controllerIP，公钥是 ed25519
func validateKeyLine(line string, nodePort int, controllerID string, controllerIP net.IP) error {
	match := restrictedKeyLinePattern.FindStringSubmatch(line)
	if match == nil {
		return setupParamError("KeyLine", "不是主控受限密钥行的格式")
	}
	if match[1] != strconv.Itoa(nodePort) {
		return setupParamError("KeyLine", "permitopen 的端口与节点端口不同")
	}
	if match[2] != "" && !controllerIP.Equal(net.ParseIP(match[2])) {
		return setupParamError("KeyLine", "from= 与主控的 IP 不同")
	}
	if match[3] != controllerID {
		return setupParamError("KeyLine", "注释里的主控 ID 与 ControllerID 不同")
	}
	public, comment, _, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(rest) != 0 || public.Type() != ssh.KeyAlgoED25519 || comment != KeyComment(controllerID) {
		return setupParamError("KeyLine", "公钥不是 ed25519 或解析不了")
	}
	return nil
}

// heredocBody 返回放进引号 heredoc 的正文：script 去掉末尾的一个换行（heredoc 再补上，写出的文件与 script 逐字节相同）。
// script 要以换行结尾、不含 NUL，且没有与结束标记相同的一行
func heredocBody(script []byte, delimiter string) (string, error) {
	text := string(script)
	if !strings.HasSuffix(text, "\n") || strings.IndexByte(text, 0) >= 0 {
		return "", errors.New("分发器脚本要以换行结尾、不能含 NUL")
	}
	body := strings.TrimSuffix(text, "\n")
	for line := range strings.SplitSeq(body, "\n") {
		if line == delimiter {
			return "", errors.New("分发器脚本里有一行与 heredoc 的结束标记相同")
		}
	}
	return body, nil
}

// flag 把开关写成脚本里比较的 "1"/"0"
func flag(on bool) string {
	if on {
		return "1"
	}
	return "0"
}

// preflightTemplate 为解析好的预检脚本模板：与 root 装机脚本一样只有 q（shellQuote）一个函数
var preflightTemplate = template.Must(template.New("preflight.sh").Option("missingkey=error").
	Funcs(template.FuncMap{"q": shellQuote}).Parse(preflightTemplateText))

// PreflightParams 为预检脚本的参数（RenderPreflight 逐项校验）
type PreflightParams struct {
	InstallDir, NodeUser string    // cluster.ValidateInstallDir（D50 白名单）；aistudio
	WantPort             int       // 节点要用的端口（被占用时脚本另找 2049–2099 里空闲的）
	ClientIP             string    // [rev] login 时以登录用户捕获的 SSH 客户端 IP（D58）：sshd -T 的 host、addr，并原样回显
	SkipPortCheck        bool      // [rev] 重新授权时不查端口（沿用记录里的节点端口，D63）
	Test                 TestHooks // 只给测试；生产恒为零值（规则同 RootSetupParams.Test）
}

// preflightView 为预检脚本模板看到的渲染视图：全是校验过的字符串，模板只用 {{q .X}}
type preflightView struct {
	TestRoot, TestPathPrefix string
	InstallDir, NodeUser     string
	WantPort, ClientIP       string
	SkipPortCheck            string
}

// RenderPreflight 逐项校验后生成全是字符串的渲染视图（WantPort 用 strconv.Itoa，SkipPortCheck 为 "1"/"0"），渲染附录 C 的预检
// 脚本（只读，D57 的 main </dev/null）。参数不对时返回的错误只写参数名与规则，不回显取值
func RenderPreflight(p PreflightParams) ([]byte, error) {
	if p.Test.Root != "" && !validScriptPath(p.Test.Root) {
		return nil, preflightParamError("Test.Root", "必须为空或干净的绝对路径（字母、数字与 ._/-）")
	}
	if p.Test.PathPrefix != "" && !validScriptPath(p.Test.PathPrefix) {
		return nil, preflightParamError("Test.PathPrefix", "必须为空或干净的绝对路径（字母、数字与 ._/-）")
	}
	if err := cluster.ValidateInstallDir(p.InstallDir); err != nil {
		return nil, fmt.Errorf("预检脚本的参数 InstallDir 不对：%w", err)
	}
	// 与 root 装机脚本相同：含 .. 的安装目录在节点上的分发器不接受
	if strings.Contains(p.InstallDir, "..") {
		return nil, preflightParamError("InstallDir", "不能含 ..（节点上的分发器不接受）")
	}
	if !nodeUserPattern.MatchString(p.NodeUser) {
		return nil, preflightParamError("NodeUser", "只能用小写字母、数字、_ 与 -（小写字母或 _ 开头，至多 32 个字符）")
	}
	if p.WantPort < 1 || p.WantPort > 65535 {
		return nil, preflightParamError("WantPort", "必须是 1 到 65535")
	}
	if !ipLiteralPattern.MatchString(p.ClientIP) || net.ParseIP(p.ClientIP) == nil {
		return nil, preflightParamError("ClientIP", "必须是 IP 地址")
	}
	view := preflightView{
		TestRoot:       p.Test.Root,
		TestPathPrefix: p.Test.PathPrefix,
		InstallDir:     p.InstallDir,
		NodeUser:       p.NodeUser,
		WantPort:       strconv.Itoa(p.WantPort),
		ClientIP:       p.ClientIP,
		SkipPortCheck:  flag(p.SkipPortCheck),
	}
	var out bytes.Buffer
	if err := preflightTemplate.Execute(&out, view); err != nil {
		return nil, fmt.Errorf("渲染预检脚本: %w", err)
	}
	return out.Bytes(), nil
}

// preflightParamError 返回预检脚本参数不对的错误（只写参数名与规则）
func preflightParamError(field, rule string) error {
	return fmt.Errorf("预检脚本的参数 %s 不对：%s", field, rule)
}

// ParityScript 返回 ctlscript/parity.sh：主控本机用 bash -s 跑（第一个参数为程序目录），输出与 check-deps 的一致部分相同
// （camoufox、fonts_hash、font_packages、gl_packages、locales；一行 JSON，可以用 ParseCheckDeps 解析）
func ParityScript() []byte { return bytes.Clone(parityScript) }

// shellQuote 写成 shell 的单引号字符串：整个值放在一对单引号里，值里的每个单引号换成四个字符（单引号、反斜杠、单引号、单引号：
// 先结束引号，写一个转义的单引号，再重新开始引号），例如
//
//	it's → 'it'\''s'
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RootSetupReport 为 root 装机脚本输出（stdout）里的标记：@@STEP 的子步骤（按出现的顺序）与 @@NOTE 的说明（主控把说明记为
// 警告）。说明来自节点的输出，交给 Runner 之前照常打码
type RootSetupReport struct {
	Steps []string
	Notes []string
}

// ParseRootSetupOutput 从 root 装机脚本的 stdout 取出 @@STEP 与 @@NOTE 行（其余行不管）。@@STEP 只认 [a-z-] 的名字；@@NOTE
// 只留合法 UTF-8 的前 64 条，每条至多 1000 个字符
func ParseRootSetupOutput(stdout []byte) RootSetupReport {
	var report RootSetupReport
	for line := range strings.SplitSeq(string(stdout), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if match := rootSetupStepPattern.FindStringSubmatch(line); match != nil {
			report.Steps = append(report.Steps, match[1])
			continue
		}
		note, ok := strings.CutPrefix(line, "@@NOTE ")
		note = strings.TrimSpace(note)
		if !ok || note == "" || !utf8.ValidString(note) || len(report.Notes) >= maxRootSetupNotes {
			continue
		}
		if runes := []rune(note); len(runes) > maxRootSetupNoteRunes {
			note = string(runes[:maxRootSetupNoteRunes])
		}
		report.Notes = append(report.Notes, note)
	}
	return report
}

// KeyInstalled 报告主控密钥是否已经装好（输出里有 key-installed 子步骤，D26）
func (r RootSetupReport) KeyInstalled() bool { return slices.Contains(r.Steps, RootSetupKeyInstalled) }

// LastStep 返回最后一个子步骤（没有时为空）
func (r RootSetupReport) LastStep() string {
	if len(r.Steps) == 0 {
		return ""
	}
	return r.Steps[len(r.Steps)-1]
}

// Failure 返回 root 装机脚本以 exit 退出时这一步的失败（类别 root_script）：退出码不为 0 时为
// “root 装机脚本在“<子步骤>”失败（退出码 N）”；退出码为 0 但没有走到 done 时为“root 装机脚本没有执行完（停在“<子步骤>”）”；
// 正常执行完时为 nil
func (r RootSetupReport) Failure(exit int) *StepError {
	last := r.LastStep()
	if last == "" {
		last = "开头"
	}
	switch {
	case exit != 0:
		return &StepError{Category: CategoryRootScript, Text: fmt.Sprintf("root 装机脚本在“%s”失败（退出码 %d）", last, exit)}
	case r.LastStep() != RootSetupDone:
		return &StepError{Category: CategoryRootScript, Text: fmt.Sprintf("root 装机脚本没有执行完（停在“%s”）", last)}
	}
	return nil
}

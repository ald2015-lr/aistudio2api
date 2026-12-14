package fleet

import (
	"errors"
	"fmt"
	"math"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// 预检（装机第 3 步，规格附录 C）：RenderPreflight 渲染的只读脚本以 root 在节点上跑，ParsePreflight 解析它的输出（节点的输出
// 不可信：每个值按正则校验，不合格的记为 unknown），Check 按主控的要求给出致命问题与警告（中文，显示在这一步的错误与警告里）

// PreflightUnknown 为预检里读不出或不合格式的值（字符串字段的取值；数值字段为 -1，见 Preflight）
const PreflightUnknown = "unknown"

// 预检的默认值与范围
const (
	// DefaultMinDiskGB 为安装目录所在磁盘至少要剩的空间（GiB；PreflightPolicy.MinDiskGB 为 0 时取它）
	DefaultMinDiskGB = 10
	// DefaultNodePort 为节点默认的端口；被占用时预检另找 FreePortFirst 到 FreePortLast 里第一个空闲的
	DefaultNodePort = 2048
	FreePortFirst   = 2049
	FreePortLast    = 2099
	// maxPreflightAncestors 为解析时保留的上级目录行数
	maxPreflightAncestors = 64
	// maxSSHDValueLen 为 sshd -T 一项的值（多行以空格连接，如很长的 DenyUsers 清单）最长的字节数（sshdValuePattern 只管
	// 可打印的 ASCII：正则的重复次数最多 1000，长度另查）；整段输出另有 DefaultCaptureLimit 的上限
	maxSSHDValueLen = 4096
)

// ErrPreflightOutput 为预检脚本的输出不合格式（没有 @@PREFLIGHT 1 与 @@END 包着的一段）；装机错误类别 preflight
var ErrPreflightOutput = errors.New("预检脚本的输出不对")

var (
	// 预检输出里各个值的格式（D53：节点给的字符串先校验再用）
	preflightArchPattern     = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
	osIDPattern              = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)
	osVersionPattern         = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,64}$`)
	decimalPattern           = regexp.MustCompile(`^[0-9]{1,15}$`)
	optionalDecimalPattern   = regexp.MustCompile(`^[0-9]{0,15}$`)
	fontsHashPattern         = regexp.MustCompile(`^(?:[0-9a-f]{64})?$`)
	sshdValuePattern         = regexp.MustCompile(`^[\x20-\x7e]*$`)
	sshdErrorPattern         = regexp.MustCompile(`^[\x20-\x7b\x7d\x7e]{0,300}$`)
	earlyoomCandidatePattern = regexp.MustCompile(`^[A-Za-z0-9.+:~_()-]{0,100}$`)
	cronActivePattern        = regexp.MustCompile(`^[a-z-]{1,32}$`)
	userPathPattern          = regexp.MustCompile(`^(?:/[A-Za-z0-9._/-]{0,255})?$`)
	groupNamePattern         = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}\$?$`)
	userSudoPattern          = regexp.MustCompile(`^[\x20-\x7e]{0,300}$`)
	ownerPattern             = regexp.MustCompile(`^(?:[A-Za-z0-9._-]{1,32})?$`)
	// ancestorPattern 为一个上级目录：<路径>|<属主>|<八进制权限>|<类型>（不存在时属主与权限为空、类型为 absent）
	ancestorPattern = regexp.MustCompile(`^(/[A-Za-z0-9._/-]{0,255})\|([A-Za-z0-9._-]{0,32})\|([0-7]{0,4})\|([a-z ]{1,32})$`)
)

// PreflightAncestor 为安装目录的一个上级目录（从 / 到上一级）
type PreflightAncestor struct {
	// Path 为节点上的路径
	Path string
	// Owner 为属主（stat %U）；不存在时为空
	Owner string
	// Mode 为八进制权限（stat %a，如 755、1777）；不存在时为空
	Mode string
	// Type 为类型（stat %F：directory、symbolic link 等）；不存在时为 absent，读不出时为 unknown
	Type string
}

// SSHDSettings 为 sshd -T 对节点用户、来自主控地址的连接的生效配置（附录 C 的十项，原样的值，多行的以空格连接）
type SSHDSettings struct {
	AllowTCPForwarding, DisableForwarding, PermitOpen, AuthorizedKeysFile, PubkeyAuthentication string
	AllowUsers, AllowGroups, DenyUsers, DenyGroups, StrictModes                                 string
}

// Preflight 为预检脚本的结果（附录 C 的各项）。读不出或不合格式的项：字符串为 PreflightUnknown，数值为 -1，列表为 nil，
// 并把键名记进 Unknown
type Preflight struct {
	Arch, OSID, OSVersion string
	// NProc 为核数；MemTotalKB 为内存（KiB）；DiskFreeKB 为安装目录所在磁盘的可用空间（KiB）
	NProc                  int
	MemTotalKB, DiskFreeKB int64
	// GLIBC 为节点 glibc 的版本（x.y）
	GLIBC string
	// NTP 为时间同步：yes、no 或 unknown
	NTP                      string
	Locales                  []string
	FontsHash                string
	FontPackages, GLPackages []string
	// PortBusy 为节点要用的端口是否被占用：yes、no、skipped（重新授权不查，D63）或 unknown；FreePort 为被占用时 2049–2099 里
	// 第一个空闲的（没有时为 0，读不出或不合格式时为 -1）
	PortBusy string
	FreePort int
	// SSHClientIP 为主控在节点上看到的地址（login 时捕获、渲染进脚本后回显，D58）
	SSHClientIP string
	SSHD        SSHDSettings
	// SSHDError 为 sshd -T 失败时标准错误的第一行（成功时为空）
	SSHDError string
	// Universe 为是否配置了 universe 组件（yes、no）；EarlyoomCandidate 为 apt-cache policy earlyoom 的候选版本（可能为空）
	Universe          string
	EarlyoomCandidate string
	// Crontab 为有没有 crontab 命令（yes、no）；CronActive 为 systemctl is-active cron
	Crontab, CronActive string
	// UserExists 为节点用户是否已存在（yes、no）；UserHome、UserShell 为它的家目录与 shell
	UserExists, UserHome, UserShell string
	// UserUID 为节点用户的 uid（不存在时为 -1）；UserGroups 为除了与用户同名的组以外的组；UserSudo 为 sudo -l -U 的第一行（D55）
	UserUID    int
	UserGroups []string
	UserSudo   string
	// InstallDirState 为安装目录的状态：absent、empty、ours、foreign（见预检脚本：ours 为有 start.sh，或者属主是节点用户、
	// 是空的或只有密钥目录，即 root 装机做到一半、按 D18 从 login 重来的）；InstallDirOwner 为属主；InstallDirLink 为是不是
	// 符号链接（yes、no）
	InstallDirState, InstallDirOwner, InstallDirLink string
	// Ancestors 为安装目录的各级上级目录（从 / 起，D50）
	Ancestors []PreflightAncestor
	// OtherControllerKeys 为节点用户的 authorized_keys 里已有的主控 ID（可能含本主控的，Check 去掉它，D51）
	OtherControllerKeys []string
	// Unknown 为读不出或不合格式的键名（按出现的顺序）
	Unknown []string
}

// PreflightPolicy 为主控对节点的要求（Check 用）
type PreflightPolicy struct {
	// ControllerArch 为主控的架构（uname -m 的写法，UnameArch(runtime.GOARCH)）
	ControllerArch string
	// RequiredGLIBC 为主控程序需要的最高 glibc 版本（RequiredGLIBC 的结果）；Static 为主控程序是静态编译的（不查 glibc）
	RequiredGLIBC string
	Static        bool
	// MinDiskGB 为安装目录所在磁盘至少要剩的空间（GiB；0 为 DefaultMinDiskGB）
	MinDiskGB int
	// InstallDir、NodeUser 为安装目录与节点用户（与渲染脚本时的相同）
	InstallDir, NodeUser string
	// ControllerID 为本主控的 ID：已有的主控密钥里去掉它再警告（D51）
	ControllerID string
	// WantPort 为节点要用的端口；SkipPortCheck 为不查端口（重新授权，沿用记录里的端口，D63）
	WantPort      int
	SkipPortCheck bool
}

// UnameArch 把 Go 的架构名换成 uname -m 的写法（amd64 → x86_64，arm64 → aarch64，其余原样），给 PreflightPolicy.ControllerArch
func UnameArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return goarch
}

// ParsePreflight 解析预检脚本的输出：取 @@PREFLIGHT 1 与 @@END 之间的 键=值 行（其余行不管；同一个键出现多次时用第一次的，
// ancestor 可以有多行），每个值按正则校验，不合格或缺少的记为未知（见 Preflight）。没有这一段时返回 ErrPreflightOutput
func ParsePreflight(out []byte) (Preflight, error) {
	values, ancestors, err := scanPreflight(out)
	if err != nil {
		return Preflight{}, err
	}
	parser := preflightParser{values: values}
	p := &parser.result
	p.Arch = parser.text("arch", preflightArchPattern)
	p.OSID = parser.text("os_id", osIDPattern)
	p.OSVersion = parser.text("os_version", osVersionPattern)
	p.NProc = int(parser.number("nproc", decimalPattern, 1, 1<<20, -1))
	p.MemTotalKB = parser.number("mem_total_kb", decimalPattern, 0, math.MaxInt64, -1)
	p.DiskFreeKB = parser.number("disk_free_kb", decimalPattern, 0, math.MaxInt64, -1)
	p.GLIBC = parser.text("glibc", lddVersionPattern)
	p.NTP = parser.choice("ntp", "yes", "no")
	p.Locales = parser.list("locales", localePattern)
	p.FontsHash = parser.text("fonts_hash", fontsHashPattern)
	p.FontPackages = parser.list("font_packages", packagePattern)
	p.GLPackages = parser.list("gl_packages", packagePattern)
	p.PortBusy = parser.choice("port_busy", "yes", "no", "skipped")
	p.FreePort = int(parser.number("free_port", optionalDecimalPattern, FreePortFirst, FreePortLast, 0))
	p.SSHClientIP = parser.text("ssh_client_ip", ipLiteralPattern)
	if p.SSHClientIP != PreflightUnknown && net.ParseIP(p.SSHClientIP) == nil {
		parser.markUnknown("ssh_client_ip")
		p.SSHClientIP = PreflightUnknown
	}
	p.SSHD = SSHDSettings{
		AllowTCPForwarding:   parser.sshdValue("sshd_allowtcpforwarding"),
		DisableForwarding:    parser.sshdValue("sshd_disableforwarding"),
		PermitOpen:           parser.sshdValue("sshd_permitopen"),
		AuthorizedKeysFile:   parser.sshdValue("sshd_authorizedkeysfile"),
		PubkeyAuthentication: parser.sshdValue("sshd_pubkeyauthentication"),
		AllowUsers:           parser.sshdValue("sshd_allowusers"),
		AllowGroups:          parser.sshdValue("sshd_allowgroups"),
		DenyUsers:            parser.sshdValue("sshd_denyusers"),
		DenyGroups:           parser.sshdValue("sshd_denygroups"),
		StrictModes:          parser.sshdValue("sshd_strictmodes"),
	}
	p.SSHDError = parser.text("sshd_error", sshdErrorPattern)
	p.Universe = parser.choice("universe", "yes", "no")
	p.EarlyoomCandidate = parser.text("earlyoom_candidate", earlyoomCandidatePattern)
	p.Crontab = parser.choice("crontab", "yes", "no")
	p.CronActive = parser.text("cron_active", cronActivePattern)
	p.UserExists = parser.choice("user_exists", "yes", "no")
	p.UserHome = parser.text("user_home", userPathPattern)
	p.UserShell = parser.text("user_shell", userPathPattern)
	p.UserUID = int(parser.number("user_uid", optionalDecimalPattern, 0, math.MaxUint32, -1))
	p.UserGroups = parser.list("user_groups", groupNamePattern)
	p.UserSudo = parser.text("user_sudo", userSudoPattern)
	p.InstallDirState = parser.choice("install_dir_state", InstallDirAbsent, InstallDirEmpty, InstallDirOurs, "foreign")
	p.InstallDirOwner = parser.text("install_dir_owner", ownerPattern)
	p.InstallDirLink = parser.choice("install_dir_link", "yes", "no")
	p.OtherControllerKeys = parser.list("other_controller_keys", controllerArgPattern)
	for _, line := range ancestors {
		match := ancestorPattern.FindStringSubmatch(line)
		if match == nil || len(p.Ancestors) >= maxPreflightAncestors {
			parser.markUnknown("ancestor")
			continue
		}
		p.Ancestors = append(p.Ancestors, PreflightAncestor{Path: match[1], Owner: match[2], Mode: match[3], Type: match[4]})
	}
	if len(ancestors) == 0 {
		parser.markUnknown("ancestor")
	}
	return parser.result, nil
}

// scanPreflight 取出 @@PREFLIGHT 1 与 @@END 之间的 键=值（每个键第一次出现的值）与 ancestor 的各行
func scanPreflight(out []byte) (map[string]string, []string, error) {
	start := -1
	lines := strings.Split(string(out), "\n")
	for index, line := range lines {
		if strings.TrimSuffix(line, "\r") == "@@PREFLIGHT 1" {
			start = index
			break
		}
	}
	if start < 0 {
		return nil, nil, fmt.Errorf("%w（没有开头的 @@PREFLIGHT 1）", ErrPreflightOutput)
	}
	values := map[string]string{}
	var ancestors []string
	for _, line := range lines[start+1:] {
		line = strings.TrimSuffix(line, "\r")
		if line == "@@END" {
			return values, ancestors, nil
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if key == "ancestor" {
			ancestors = append(ancestors, value)
			continue
		}
		if _, seen := values[key]; !seen {
			values[key] = value
		}
	}
	return nil, nil, fmt.Errorf("%w（没有结尾的 @@END）", ErrPreflightOutput)
}

// preflightParser 逐项取值并校验
type preflightParser struct {
	values map[string]string
	result Preflight
}

// markUnknown 记下读不出的键（同一个键只记一次）
func (parser *preflightParser) markUnknown(key string) {
	if !slices.Contains(parser.result.Unknown, key) {
		parser.result.Unknown = append(parser.result.Unknown, key)
	}
}

// raw 返回键的值；没有这个键或值为 unknown 时 ok 为假并记下
func (parser *preflightParser) raw(key string) (string, bool) {
	value, ok := parser.values[key]
	if !ok || value == PreflightUnknown {
		parser.markUnknown(key)
		return "", false
	}
	return value, true
}

// text 返回符合 pattern 的值，否则为 PreflightUnknown
func (parser *preflightParser) text(key string, pattern *regexp.Regexp) string {
	value, ok := parser.raw(key)
	if !ok {
		return PreflightUnknown
	}
	if !pattern.MatchString(value) {
		parser.markUnknown(key)
		return PreflightUnknown
	}
	return value
}

// choice 返回在 options 里的值，否则为 PreflightUnknown
func (parser *preflightParser) choice(key string, options ...string) string {
	value, ok := parser.raw(key)
	if !ok {
		return PreflightUnknown
	}
	if !slices.Contains(options, value) {
		parser.markUnknown(key)
		return PreflightUnknown
	}
	return value
}

// sshdValue 返回 sshd -T 的一项：可打印的 ASCII，最长 maxSSHDValueLen 字节；否则记下并返回 PreflightUnknown
func (parser *preflightParser) sshdValue(key string) string {
	value := parser.text(key, sshdValuePattern)
	if value != PreflightUnknown && len(value) > maxSSHDValueLen {
		parser.markUnknown(key)
		return PreflightUnknown
	}
	return value
}

// number 返回符合 pattern、在 [low, high] 里的十进制数；值为空（pattern 允许时）返回 empty；否则记下并返回 -1
func (parser *preflightParser) number(key string, pattern *regexp.Regexp, low, high, empty int64) int64 {
	value, ok := parser.raw(key)
	if !ok {
		return -1
	}
	if value == "" && pattern.MatchString(value) {
		return empty
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if !pattern.MatchString(value) || err != nil || number < low || number > high {
		parser.markUnknown(key)
		return -1
	}
	return number
}

// list 返回逗号分隔、每一项都符合 pattern 的列表（空值为空列表）；有一项不合格或项数过多时记下并返回 nil
func (parser *preflightParser) list(key string, pattern *regexp.Regexp) []string {
	value, ok := parser.raw(key)
	if !ok {
		return nil
	}
	if value == "" {
		return []string{}
	}
	items := strings.Split(value, ",")
	if len(items) > maxListEntries {
		parser.markUnknown(key)
		return nil
	}
	for _, item := range items {
		if !pattern.MatchString(item) {
			parser.markUnknown(key)
			return nil
		}
	}
	return items
}

// NodePort 返回节点要用的端口：要的端口被占用、预检找到了空闲端口时为那个空闲端口，否则（包括不查端口时）为 policy.WantPort
func (p Preflight) NodePort(policy PreflightPolicy) int {
	if !policy.SkipPortCheck && p.PortBusy == "yes" && p.FreePort > 0 {
		return p.FreePort
	}
	return policy.WantPort
}

// AuthorizedKeysPath 返回 sshd 的 AuthorizedKeysFile 第一项在节点上的路径（%h 为家目录即安装目录、%u 为节点用户、%% 为 %，
// 相对路径在家目录下）：要是干净的绝对路径（root 装机脚本的规则：字母、数字与 ._/-，不含 ..）并在家目录下，否则 ok 为假。
// 结果给 RootSetupParams.AuthorizedKeysPath
func (p Preflight) AuthorizedKeysPath(installDir, nodeUser string) (string, bool) {
	fields := strings.Fields(p.SSHD.AuthorizedKeysFile)
	if p.SSHD.AuthorizedKeysFile == PreflightUnknown || len(fields) == 0 || fields[0] == "none" {
		return "", false
	}
	var resolved strings.Builder
	entry := fields[0]
	for index := 0; index < len(entry); index++ {
		if entry[index] != '%' {
			resolved.WriteByte(entry[index])
			continue
		}
		index++
		if index >= len(entry) {
			return "", false
		}
		switch entry[index] {
		case 'h':
			resolved.WriteString(installDir)
		case 'u':
			resolved.WriteString(nodeUser)
		case '%':
			resolved.WriteByte('%')
		default:
			return "", false
		}
	}
	keys := resolved.String()
	if !strings.HasPrefix(keys, "/") {
		keys = installDir + "/" + keys
	}
	if !validScriptPath(keys) || strings.Contains(keys, "..") || !strings.HasPrefix(keys, installDir+"/") {
		return "", false
	}
	return keys, true
}

// Check 按 policy 检查预检的结果（附录 C）：fatal 为不能继续装机的问题，warnings 为警告（都是中文一句，显示时以“；”连接）。
// 读不出的项按不满足要求处理（时间同步与端口只警告）。容量与往返时间的两条警告由应用算出（附录 C 表的最后两行）
func (p Preflight) Check(policy PreflightPolicy) (fatal, warnings []string) {
	user := policy.NodeUser
	if p.Arch != policy.ControllerArch {
		fatal = append(fatal, fmt.Sprintf("节点的架构是 %s，主控是 %s：C3 只支持相同架构", p.Arch, policy.ControllerArch))
	}
	if p.OSID != "ubuntu" || p.OSVersion != "22.04" {
		fatal = append(fatal, fmt.Sprintf("C3 只支持 Ubuntu 22.04（这台是 %s %s）", p.OSID, p.OSVersion))
	}
	minDiskGB := policy.MinDiskGB
	if minDiskGB <= 0 {
		minDiskGB = DefaultMinDiskGB
	}
	switch {
	case p.DiskFreeKB < 0:
		fatal = append(fatal, "读不出安装目录所在磁盘的剩余空间")
	case p.DiskFreeKB < int64(minDiskGB)<<20:
		free := math.Floor(float64(p.DiskFreeKB)/(1<<20)*10) / 10
		fatal = append(fatal, fmt.Sprintf("安装目录所在磁盘只剩 %.1f GB，至少要 %d GB", free, minDiskGB))
	}
	if !policy.Static && policy.RequiredGLIBC != "" &&
		(p.GLIBC == PreflightUnknown || CompareGLIBC(p.GLIBC, policy.RequiredGLIBC) < 0) {
		have := p.GLIBC
		if have == PreflightUnknown {
			have = "（读不出版本）"
		}
		fatal = append(fatal, fmt.Sprintf("主控的程序需要 GLIBC_%s，节点只有 %s：请在主控程序目录执行 CGO_ENABLED=0 go build "+
			"-trimpath -o aistudio2api-node ./cmd/aistudio2api，再点重试", policy.RequiredGLIBC, have))
	}
	if p.NTP != "yes" {
		warnings = append(warnings, "节点没有开启时间同步（NTP），时钟偏差会被告警")
	}
	port := p.NodePort(policy)
	if !policy.SkipPortCheck {
		switch p.PortBusy {
		case "no":
		case "yes":
			// FreePort 为 -1（free_port 读不出）时同样停下：要的端口确实被占用，不能拿它往下装
			switch {
			case p.FreePort == 0:
				fatal = append(fatal, busyPortsText(policy.WantPort))
			case p.FreePort < 0:
				fatal = append(fatal, fmt.Sprintf("端口 %d 已被占用，读不出 %d–%d 里空闲的端口", policy.WantPort, FreePortFirst,
					FreePortLast))
			default:
				warnings = append(warnings, fmt.Sprintf("端口 %d 已被占用，节点改用 %d", policy.WantPort, p.FreePort))
			}
		default:
			warnings = append(warnings, fmt.Sprintf("读不出端口 %d 有没有被占用", policy.WantPort))
		}
	}
	fatal = append(fatal, p.checkSSHD(policy, port)...)
	switch p.Universe {
	case "yes":
	case "no":
		fatal = append(fatal, "earlyoom 在 universe 仓库：请先执行 add-apt-repository universe 再重试")
	default:
		fatal = append(fatal, "读不出 apt 的软件源里有没有 universe 组件")
	}
	switch p.InstallDirState {
	case "foreign":
		fatal = append(fatal, "安装目录已存在且不是空的")
	case PreflightUnknown:
		fatal = append(fatal, "读不出安装目录的状态")
	}
	switch p.UserExists {
	case "yes":
		if p.UserHome != policy.InstallDir {
			fatal = append(fatal, fmt.Sprintf("%s 用户已存在，家目录不是安装目录", user))
		}
	case PreflightUnknown:
		fatal = append(fatal, fmt.Sprintf("读不出节点上 %s 用户的信息", user))
	}
	for _, bad := range p.badAncestors(policy.InstallDir) {
		fatal = append(fatal, fmt.Sprintf("安装目录的上级目录 %s 不是 root 所有或别人可写：sshd 会拒绝密钥，root 也不能安全地建目录；"+
			"请换目录（/opt 下）", bad))
	}
	if p.InstallDirLink != "no" || (p.InstallDirState == InstallDirEmpty && p.InstallDirOwner != "root") ||
		(p.InstallDirState == InstallDirOurs && p.InstallDirOwner != user) {
		fatal = append(fatal, "安装目录的属主不对或是符号链接")
	}
	if p.UserExists == "yes" && (p.UserUID <= 0 || p.UserGroups == nil || len(p.UserGroups) > 0 ||
		!strings.Contains(p.UserSudo, " is not allowed to run sudo ")) {
		fatal = append(fatal, fmt.Sprintf("这台服务器上的 %s 用户在其他组里或能用 sudo：主控的密钥会等于 root，请先处理", user))
	}
	var others []string
	for _, id := range p.OtherControllerKeys {
		if id != policy.ControllerID {
			others = append(others, id)
		}
	}
	if len(others) > 0 {
		warnings = append(warnings, fmt.Sprintf("这台服务器之前由主控 %s 管理，继续会删掉它的密钥", strings.Join(others, "、")))
	}
	if ip := net.ParseIP(p.SSHClientIP); ip == nil || !ipLiteralPattern.MatchString(p.SSHClientIP) {
		fatal = append(fatal, "读不出主控在节点看到的地址")
	}
	return fatal, warnings
}

// busyPortsText 为要的端口与 2049–2099 都被占用
func busyPortsText(want int) string {
	if want == DefaultNodePort {
		return fmt.Sprintf("端口 %d–%d 都被占用", DefaultNodePort, FreePortLast)
	}
	return fmt.Sprintf("端口 %d 与 %d–%d 都被占用", want, FreePortFirst, FreePortLast)
}

// checkSSHD 检查 sshd 的生效配置：读得出（十项都合格式）、允许本地端口转发到 127.0.0.1:<port>、开着公钥登录、AllowUsers 等
// 放行节点用户、AuthorizedKeysFile 在家目录的子目录里
func (p Preflight) checkSSHD(policy PreflightPolicy, port int) []string {
	if p.SSHDError != "" {
		reason := p.SSHDError
		if reason == PreflightUnknown {
			reason = "（原因不明）"
		}
		return []string{"读不出 sshd 的生效配置：" + reason}
	}
	sshd := p.SSHD
	// 读不出的项按不满足处理：DenyUsers 读不出时当成没设就会放行，所以十项里有一项读不出就停下
	var unreadable []string
	for _, field := range []struct{ name, value string }{
		{"AllowTcpForwarding", sshd.AllowTCPForwarding}, {"DisableForwarding", sshd.DisableForwarding},
		{"PermitOpen", sshd.PermitOpen}, {"AuthorizedKeysFile", sshd.AuthorizedKeysFile},
		{"PubkeyAuthentication", sshd.PubkeyAuthentication}, {"AllowUsers", sshd.AllowUsers}, {"AllowGroups", sshd.AllowGroups},
		{"DenyUsers", sshd.DenyUsers}, {"DenyGroups", sshd.DenyGroups}, {"StrictModes", sshd.StrictModes},
	} {
		if field.value == PreflightUnknown {
			unreadable = append(unreadable, field.name)
		}
	}
	if len(unreadable) > 0 {
		return []string{"读不出 sshd 的生效配置：" + strings.Join(unreadable, "、") + " 的值不合格式"}
	}
	var fatal []string
	if !slices.Contains([]string{"yes", "all", "local"}, sshd.AllowTCPForwarding) || sshd.DisableForwarding != "no" {
		fatal = append(fatal, "sshd 不允许端口转发（AllowTcpForwarding/DisableForwarding），主控连不上节点；请先改 sshd 配置")
	}
	if !permitOpenAllows(sshd.PermitOpen, port) {
		fatal = append(fatal, fmt.Sprintf("sshd 的 PermitOpen 不允许转发到 127.0.0.1:%d", port))
	}
	if sshd.PubkeyAuthentication != "yes" {
		fatal = append(fatal, "sshd 关闭了公钥登录")
	}
	groups := []string{policy.NodeUser}
	if p.UserExists == "yes" {
		groups = append(groups, p.UserGroups...)
	}
	if !sshdAllowsUser(sshd, policy.NodeUser, groups, p.SSHClientIP) {
		fatal = append(fatal, fmt.Sprintf("sshd 的 AllowUsers/DenyUsers 不允许 %s 登录", policy.NodeUser))
	}
	keys, ok := p.AuthorizedKeysPath(policy.InstallDir, policy.NodeUser)
	switch {
	case !ok:
		fatal = append(fatal, "sshd 的 AuthorizedKeysFile 不在用户家目录里，C3 不支持")
	case path.Dir(keys) == policy.InstallDir:
		// root 装机脚本以节点用户把密钥文件所在的目录改成 0700：直接放在家目录（安装目录）里时会改动安装目录本身
		fatal = append(fatal, "sshd 的 AuthorizedKeysFile 直接在用户家目录里，C3 不支持（要在家目录下的子目录里，如 .ssh/authorized_keys）")
	}
	return fatal
}

// permitOpenAllows 判断 sshd 的 PermitOpen（sshd -T 的值：any、none 或空格分隔的 host:port，host 与 port 可以是 *）是否允许
// 转发到 127.0.0.1:<port>
func permitOpenAllows(value string, port int) bool {
	for _, entry := range strings.Fields(value) {
		if entry == "any" {
			return true
		}
		colon := strings.LastIndexByte(entry, ':')
		if colon < 0 {
			continue
		}
		host, target := entry[:colon], entry[colon+1:]
		if (host == "127.0.0.1" || host == "*") && (target == "*" || target == strconv.Itoa(port)) {
			return true
		}
	}
	return false
}

// sshdAllowsUser 按 OpenSSH 的规则判断 DenyUsers、AllowUsers、DenyGroups、AllowGroups（sshd -T 的值，空格分隔）是否放行 user
// （组为 groups，来源地址为 ip）：用户与组的模式只有 * 与 ?；用户模式带 @ 时 @ 后面是逗号分隔的主机模式或 CIDR（! 开头为排除）
func sshdAllowsUser(sshd SSHDSettings, user string, groups []string, ip string) bool {
	userMatches := func(pattern string) bool { return sshdUserMatches(pattern, user, ip) }
	groupMatches := func(pattern string) bool {
		return slices.ContainsFunc(groups, func(group string) bool { return wildcardMatch(pattern, group) })
	}
	if slices.ContainsFunc(strings.Fields(sshd.DenyUsers), userMatches) {
		return false
	}
	if allow := strings.Fields(sshd.AllowUsers); len(allow) > 0 && !slices.ContainsFunc(allow, userMatches) {
		return false
	}
	if slices.ContainsFunc(strings.Fields(sshd.DenyGroups), groupMatches) {
		return false
	}
	if allow := strings.Fields(sshd.AllowGroups); len(allow) > 0 && !slices.ContainsFunc(allow, groupMatches) {
		return false
	}
	return true
}

// sshdUserMatches 判断 AllowUsers/DenyUsers 的一项 USER[@HOST] 是否匹配 user（来源地址 ip）
func sshdUserMatches(pattern, user, ip string) bool {
	userPattern, hostPatterns, withHost := strings.Cut(pattern, "@")
	if !wildcardMatch(userPattern, user) {
		return false
	}
	if !withHost {
		return true
	}
	address := net.ParseIP(ip)
	matched := false
	for host := range strings.SplitSeq(hostPatterns, ",") {
		negated := strings.HasPrefix(host, "!")
		host = strings.TrimPrefix(host, "!")
		hit := wildcardMatch(strings.ToLower(host), strings.ToLower(ip))
		if _, network, err := net.ParseCIDR(host); err == nil && address != nil && network.Contains(address) {
			hit = true
		}
		if hit && negated {
			return false
		}
		matched = matched || hit
	}
	return matched
}

// wildcardMatch 判断 text 是否匹配 OpenSSH 的模式 pattern（* 为任意多个字符，? 为一个字符，其余按字节比较）。模式来自节点
// （D53），用迭代的双指针匹配：失配时回到上一个 *、让它多吞一个字节，最坏 O(len(pattern)·len(text))（递归回溯遇到一串 * 是
// 指数时间）
func wildcardMatch(pattern, text string) bool {
	p, t := 0, 0
	// star 为上一个 * 在模式里的位置（没有时为 -1），mark 为它当时对上的文本位置
	star, mark := -1, 0
	for t < len(text) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, t
			p++
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == text[t]):
			p++
			t++
		case star >= 0:
			p = star + 1
			mark++
			t = mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// badAncestors 返回安装目录不合 D50 的上级目录（从 / 到上一级）：不是 root 所有的目录、是符号链接、组或其他人可写，或者预检
// 没有报这一级。不存在的上级目录可以（root 装机脚本以 root、0755 建它）
func (p Preflight) badAncestors(installDir string) []string {
	var bad []string
	for _, want := range ancestorsOf(installDir) {
		index := slices.IndexFunc(p.Ancestors, func(ancestor PreflightAncestor) bool { return ancestor.Path == want })
		if index < 0 {
			bad = append(bad, want)
			continue
		}
		ancestor := p.Ancestors[index]
		if ancestor.Type == "absent" {
			continue
		}
		mode, err := strconv.ParseUint(ancestor.Mode, 8, 32)
		if ancestor.Type != "directory" || ancestor.Owner != "root" || err != nil || mode&0o022 != 0 {
			bad = append(bad, want)
		}
	}
	return bad
}

// ancestorsOf 返回 dir 的各级上级目录：/、/opt 等（不含 dir 本身）
func ancestorsOf(dir string) []string {
	ancestors := []string{"/"}
	parent := path.Dir(dir)
	if parent == "/" || parent == "." {
		return ancestors
	}
	current := ""
	for segment := range strings.SplitSeq(strings.TrimPrefix(parent, "/"), "/") {
		current += "/" + segment
		ancestors = append(ancestors, current)
	}
	return ancestors
}

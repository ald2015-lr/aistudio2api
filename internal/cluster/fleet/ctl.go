package fleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Verb 为分发器 cluster-ctl 的命令（SSH_ORIGINAL_COMMAND 的第一个词）
type Verb string

// 分发器的命令（附录 A）。pull-account 不在 C3（C5）
const (
	VerbStatus         Verb = "status"
	VerbStart          Verb = "start"
	VerbStop           Verb = "stop"
	VerbRestart        Verb = "restart"
	VerbEnable         Verb = "enable"
	VerbDisable        Verb = "disable"
	VerbDisk           Verb = "disk"
	VerbCleanCache     Verb = "clean-cache"
	VerbInstallBundle  Verb = "install-bundle"
	VerbRollback       Verb = "rollback"
	VerbWriteEnv       Verb = "write-env"
	VerbWriteNodeJSON  Verb = "write-node-json"
	VerbWriteLaunchEnv Verb = "write-launch-env"
	VerbReadAdminToken Verb = "read-admin-token"
	VerbCheckDeps      Verb = "check-deps"
	VerbWipe           Verb = "wipe"
	VerbRevokeSelf     Verb = "revoke-self"
)

// 分发器的退出码（附录 A）；start 一族为 start.sh 自己的退出码
const (
	// ExitUsage 为命令或参数不对（什么也没执行）
	ExitUsage = 64
	// ExitData 为 stdin 的内容不对（程序包、.env、node.json、启动环境）或 .admin-token 的内容不对
	ExitData = 65
	// ExitPrecondition 为前提不满足（没有 .prev、还没有 .admin-token、安装目录不存在）
	ExitPrecondition = 66
	// ExitInternal 为分发器自己的错误或 cluster-ctl.conf 不对
	ExitInternal = 70
	// ExitWrongUser 为不是以节点用户运行
	ExitWrongUser = 77
)

// CtlVersion 为分发器输出格式的版本（status 与 check-deps 的 ctl_version）
const CtlVersion = 1

// ErrDispatcherOutput 为分发器的输出不合格式（不是一个 JSON 对象、版本不对、字段不合规则）；装机错误类别 dispatcher
var ErrDispatcherOutput = errors.New("分发器的输出不对")

var (
	// commandLinePattern 为分发器对整条命令的校验（先整体匹配再拆分：换行、引号、$、; 等一律不通过）
	commandLinePattern = regexp.MustCompile(`^[a-z-]+( [a-z0-9-]+)?$`)
	// bundleSHAPattern 为 install-bundle 的参数：程序包的 sha256（64 位小写十六进制）
	bundleSHAPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// controllerArgPattern 为 revoke-self 的参数：主控 ID
	controllerArgPattern = regexp.MustCompile(`^c-[0-9a-f]{16}$`)
	// 以下为分发器输出里各字段的格式（节点的输出不可信，D53；分发器输出前按同样的正则过滤）
	sha256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	libraryPattern = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,200}$`)
	packagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{0,99}=[A-Za-z0-9.+:~_-]{1,100}$`)
	localePattern  = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,100}$`)
)

// verbArgPatterns 为每个命令允许的参数：nil 为不带参数
var verbArgPatterns = map[Verb]*regexp.Regexp{
	VerbStatus: nil, VerbStart: nil, VerbStop: nil, VerbRestart: nil, VerbEnable: nil, VerbDisable: nil, VerbDisk: nil,
	VerbCleanCache: nil, VerbInstallBundle: bundleSHAPattern, VerbRollback: nil, VerbWriteEnv: nil, VerbWriteNodeJSON: nil,
	VerbWriteLaunchEnv: nil, VerbReadAdminToken: nil, VerbCheckDeps: nil, VerbWipe: nil, VerbRevokeSelf: controllerArgPattern,
}

// startFamily 为分发器经 start.sh 执行的命令：在节点上另起会话跑完（D25），取消时只关会话、不发 KILL（D27）
var startFamily = map[Verb]bool{
	VerbStart: true, VerbStop: true, VerbRestart: true, VerbEnable: true, VerbDisable: true, VerbDisk: true, VerbCleanCache: true,
}

// ValidateArgs 按分发器的同一套规则（附录 A）校验命令与参数：install-bundle 一个参数 ^[0-9a-f]{64}$，revoke-self 一个参数
// ^c-[0-9a-f]{16}$，其余不带参数。错误不回显命令与参数
func ValidateArgs(verb Verb, args []string) error {
	pattern, known := verbArgPatterns[verb]
	if !known {
		return errors.New("分发器没有这个命令")
	}
	if pattern == nil {
		if len(args) != 0 {
			return fmt.Errorf("分发器命令 %s 不带参数", verb)
		}
		return nil
	}
	if len(args) != 1 || !pattern.MatchString(args[0]) {
		return fmt.Errorf("分发器命令 %s 的参数不对", verb)
	}
	return nil
}

// CommandLine 返回发给分发器的命令行（校验过的命令与参数，空格分隔；整条再按分发器的整体规则核对一次）
func CommandLine(verb Verb, args []string) (string, error) {
	if err := ValidateArgs(verb, args); err != nil {
		return "", err
	}
	line := strings.Join(append([]string{string(verb)}, args...), " ")
	if !commandLinePattern.MatchString(line) {
		return "", fmt.Errorf("分发器命令 %s 的写法不对", verb)
	}
	return line, nil
}

// CtlStatus 为 cluster-ctl status 的输出（一行 JSON）
type CtlStatus struct {
	CtlVersion int `json:"ctl_version"`
	// PID 为在跑的进程号（run/aistudio2api.pid 里的、活着、不是僵尸、程序在安装目录下）；不在跑时为 nil
	PID *int `json:"pid"`
	// Alive 为进程活着；Health 为 127.0.0.1:<端口>/health 回应正常；Starting 为活着但还没有正常回应（装配期间下载 Camoufox 时）
	Alive    bool `json:"alive"`
	Starting bool `json:"starting"`
	Health   bool `json:"health"`
	// NodeJSON 为 runtime/cluster/node.json 存在
	NodeJSON bool `json:"node_json"`
	// BinarySHA256 为安装目录里 aistudio2api 的 sha256（没有时为空）
	BinarySHA256 string `json:"binary_sha256"`
	// CamoufoxProcs 为命令行在本安装目录 runtime/camoufox/ 下的进程数
	CamoufoxProcs int `json:"camoufox_procs"`
}

// CheckDeps 为 cluster-ctl check-deps 的输出（一行 JSON）：Camoufox 缺的系统库，以及与主控比对的环境事实
type CheckDeps struct {
	// Missing 为 ldd 报 not found 的库；VersionsMissing 为缺的符号版本（如 GLIBC_2.38）
	Missing         []string `json:"missing"`
	VersionsMissing []string `json:"versions_missing"`
	// Camoufox 为 runtime/camoufox 下 camoufox-bin 与 libxul.so 的 sha256（没有的文件不列）
	Camoufox map[string]string `json:"camoufox"`
	// FontsHash 为 fc-list 按字节排序后的 sha256（没有 fontconfig 时为空）
	FontsHash string `json:"fonts_hash"`
	// FontPackages、GLPackages 为装好的 fonts-* 与 Mesa/GL 包（包名=版本，排序）；Locales 为 locale -a（排序）
	FontPackages []string `json:"font_packages"`
	GLPackages   []string `json:"gl_packages"`
	Locales      []string `json:"locales"`
}

// maxListEntries 为 check-deps 每个列表的条目上限（节点的输出不可信，D53）
const maxListEntries = 4096

// dispatcherOutputError 返回包着 ErrDispatcherOutput 的错误（说明只写字段名，不回显节点给的取值）
func dispatcherOutputError(format string, args ...any) error {
	return fmt.Errorf("%w：%s", ErrDispatcherOutput, fmt.Sprintf(format, args...))
}

// decodeCtlJSON 解析分发器的一行 JSON 输出：去掉首尾空白后必须恰好是一个 JSON 对象（后面不能再有别的内容），ctl_version 必须
// 是 CtlVersion；未知字段忽略
func decodeCtlJSON(out []byte, value any) error {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return dispatcherOutputError("不是 JSON 对象")
	}
	var version struct {
		CtlVersion *int `json:"ctl_version"`
	}
	if err := json.Unmarshal(trimmed, &version); err != nil {
		return dispatcherOutputError("不是 JSON 对象")
	}
	if version.CtlVersion == nil {
		return dispatcherOutputError("缺少 ctl_version")
	}
	if *version.CtlVersion != CtlVersion {
		return dispatcherOutputError("格式版本是 %d，主控只认 %d", *version.CtlVersion, CtlVersion)
	}
	if err := json.Unmarshal(trimmed, value); err != nil {
		return dispatcherOutputError("字段的类型不对")
	}
	return nil
}

// ParseCtlStatus 解析 cluster-ctl status 的输出。binary_sha256 不是空或 64 位小写十六进制、pid 不是正数、pid 与 alive 不一致
// （活着才有 pid）、camoufox_procs 为负时报错（错误包着 ErrDispatcherOutput）
func ParseCtlStatus(out []byte) (CtlStatus, error) {
	var status CtlStatus
	if err := decodeCtlJSON(out, &status); err != nil {
		return CtlStatus{}, err
	}
	if status.BinarySHA256 != "" && !sha256Pattern.MatchString(status.BinarySHA256) {
		return CtlStatus{}, dispatcherOutputError("binary_sha256 不对")
	}
	if status.PID != nil && *status.PID <= 0 {
		return CtlStatus{}, dispatcherOutputError("pid 不对")
	}
	if (status.PID != nil) != status.Alive {
		return CtlStatus{}, dispatcherOutputError("pid 与 alive 不一致")
	}
	if status.CamoufoxProcs < 0 {
		return CtlStatus{}, dispatcherOutputError("camoufox_procs 不对")
	}
	return status, nil
}

// ParseCheckDeps 解析 cluster-ctl check-deps 的输出。节点的输出不可信：每个字段按格式校验（库名、包名=版本、语言环境名、
// sha256），不符时报错并只写字段名（错误包着 ErrDispatcherOutput）
func ParseCheckDeps(out []byte) (CheckDeps, error) {
	var deps CheckDeps
	if err := decodeCtlJSON(out, &deps); err != nil {
		return CheckDeps{}, err
	}
	lists := []struct {
		name    string
		values  []string
		pattern *regexp.Regexp
	}{
		{"missing", deps.Missing, libraryPattern},
		{"versions_missing", deps.VersionsMissing, libraryPattern},
		{"font_packages", deps.FontPackages, packagePattern},
		{"gl_packages", deps.GLPackages, packagePattern},
		{"locales", deps.Locales, localePattern},
	}
	for _, list := range lists {
		if len(list.values) > maxListEntries {
			return CheckDeps{}, dispatcherOutputError("%s 的条目过多", list.name)
		}
		for _, value := range list.values {
			if !list.pattern.MatchString(value) {
				return CheckDeps{}, dispatcherOutputError("%s 有格式不对的条目", list.name)
			}
		}
	}
	for name, sum := range deps.Camoufox {
		if (name != "camoufox-bin" && name != "libxul.so") || !sha256Pattern.MatchString(sum) {
			return CheckDeps{}, dispatcherOutputError("camoufox 不对")
		}
	}
	if deps.FontsHash != "" && !sha256Pattern.MatchString(deps.FontsHash) {
		return CheckDeps{}, dispatcherOutputError("fonts_hash 不对")
	}
	return deps, nil
}

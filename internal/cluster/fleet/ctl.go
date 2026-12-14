package fleet

import (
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

var (
	// commandLinePattern 为分发器对整条命令的校验（先整体匹配再拆分：换行、引号、$、; 等一律不通过）
	commandLinePattern = regexp.MustCompile(`^[a-z-]+( [a-z0-9-]+)?$`)
	// bundleSHAPattern 为 install-bundle 的参数：程序包的 sha256（64 位小写十六进制）
	bundleSHAPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// controllerArgPattern 为 revoke-self 的参数：主控 ID
	controllerArgPattern = regexp.MustCompile(`^c-[0-9a-f]{16}$`)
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

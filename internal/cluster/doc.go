// Package cluster 为多服务器（主控 + 节点）的归属内核：账户包（tar.gz：manifest、账户文件与各登记表按账户的条目）、节点的 epoch 表、
// 主控的归属表与迁移日志、原子写与跨设备移动；C2 起加身份文件与内部接口的格式，C3 起加节点状态的指标字段、主控的节点记录与输入校验、
// 容量公式与 Worker 上限的缩放、节点派生状态、/proc 的机器指标与进程扫描、只在内存里的秘密（SecretBytes）与输出打码（Redactor）。
//
// 只依赖标准库（Linux 的 statfs 用 syscall），不依赖 app、api、config 与 aistudio：主控与节点两边共用同一份格式与校验。主控这边的
// SSH 连接、分发器客户端、装机脚本、程序包、装机步骤与审计日志在 internal/cluster/fleet（可以用 golang.org/x/crypto/ssh），
// 不在这里。目录一律 0700、文件一律 0600（见 files.go），写入一律“同目录临时文件 → fsync → 改名 → fsync 目录”。
// 进程启动判定模式时先用 ReadNodeIdentity 读 runtime/cluster/node.json：没有这个文件时只是一次 Lstat；有时不论 CLUSTER_MODE
// 是什么都按节点（不会是关闭），权限宽于 0600 的先改为 0600。集群模式关闭（没有 node.json）时另外最多用 ReadControllerState
// 只读地读一次 state.json（不改权限，不存在时只是一次 Lstat），不建目录、不改权限、不写任何文件，其余代码都不会运行
package cluster

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 集群协议版本与账户包格式版本：主版本不同的两端不对接（次版本只增加对端可以忽略的字段）；账户包格式不同的拒绝解包
const (
	ProtoMajor   = 1
	ProtoMinor   = 0
	BundleFormat = 1
)

// maxAccountIDBytes 为账户 ID 的字节上限：账户 ID 同时是账户目录名，留出 .<epoch> 后缀与临时目录前后缀的余量（文件名上限 255 字节）
const maxAccountIDBytes = 200

// ProtoVersion 返回本机的集群协议版本（如 "1.0"）
func ProtoVersion() string {
	return strconv.Itoa(ProtoMajor) + "." + strconv.Itoa(ProtoMinor)
}

// ProtoCompatible 判断对端的协议版本能否对接：写法为“主版本.次版本”（都是十进制数字）且主版本与本机相同；写法不对时为假
func ProtoCompatible(version string) bool {
	majorText, minorText, ok := strings.Cut(version, ".")
	if !ok || !decimalDigits(majorText) || !decimalDigits(minorText) {
		return false
	}
	major, err := strconv.ParseUint(majorText, 10, 32)
	if err != nil {
		return false
	}
	if _, err := strconv.ParseUint(minorText, 10, 32); err != nil {
		return false
	}
	return major == ProtoMajor
}

// decimalDigits 判断 text 非空且只有 ASCII 十进制数字
func decimalDigits(text string) bool {
	if text == "" {
		return false
	}
	for index := 0; index < len(text); index++ {
		if text[index] < '0' || text[index] > '9' {
			return false
		}
	}
	return true
}

// ValidAccountID 校验账户 ID 能否直接用作账户目录名与包内路径：非空、不超过 200 字节、是合法 UTF-8、不以 . 开头（同时排除 . 与 ..，
// 点开头的目录是暂存与迁入用的，目录扫描本来就跳过）、不含 /、\、NUL 与控制字符。错误文案不回显 ID 本身
func ValidAccountID(id string) error {
	switch {
	case id == "":
		return errors.New("账户 ID 为空")
	case len(id) > maxAccountIDBytes:
		return fmt.Errorf("账户 ID 超过 %d 字节", maxAccountIDBytes)
	case !utf8.ValidString(id):
		return errors.New("账户 ID 不是合法的 UTF-8")
	case strings.HasPrefix(id, "."):
		return errors.New("账户 ID 不能以 . 开头")
	}
	for _, r := range id {
		if r == '/' || r == '\\' || r == 0 || unicode.IsControl(r) {
			return errors.New("账户 ID 含路径分隔符或控制字符")
		}
	}
	return nil
}

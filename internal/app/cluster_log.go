package app

import "fmt"

// 多服务器（集群）运行日志的文案：每种日志一个函数，代码与 cluster_docs_test.go（对照 docs/logging.md）都用它，文案只在这里写一次。
// 编号（L2 等）与 C2 实施说明的日志表相同；取值里的错误与原因一律不带服务器上的绝对路径（cluster.Pathless）

// clusterEmptyValue 为日志里没有设置的取值（CLUSTER_MODE 没有写）
const clusterEmptyValue = "<空>"

// clusterLogNodeModeMismatch 为 L2：有节点身份，但 CLUSTER_MODE 不是 node（value 为原值，没有设置时为 <空>），节点保持惰性
func clusterLogNodeModeMismatch(value string) string {
	return "集群节点：节点身份存在但模式不是 node，已保持惰性 | CLUSTER_MODE=" + value
}

// clusterLogNodeIdentityMissing 为 L3：CLUSTER_MODE=node 却没有节点身份（node.json），节点保持惰性
func clusterLogNodeIdentityMissing() string {
	return "集群节点：缺少节点身份，已保持惰性 | 请在主控重新装机或完成脱离集群"
}

// clusterLogNodeIdentityInvalid 为 L4：节点身份文件读不出来或校验不过（reason 不含令牌与绝对路径），节点保持惰性
func clusterLogNodeIdentityInvalid(reason string) string {
	return "集群节点：节点身份文件无效，已保持惰性 | 原因=" + reason
}

// clusterLogFormerController 为 L25：集群模式关闭时启动，主控身份（state.json）还在、没有记下关闭主控模式的时刻，或读不出来
// （controllerID 为空，写“未知”）
func clusterLogFormerController(controllerID string) string {
	if controllerID == "" {
		controllerID = "未知"
	}
	return "集群：这台曾以主控模式运行，现按单机运行 | 主控=" + controllerID
}

// clusterLogInvalidModeController 为 L26：CLUSTER_MODE 取值无效（value 为原值），主控身份读得出来且主控模式没有关闭，按主控启动
func clusterLogInvalidModeController(value string) string {
	return "集群：CLUSTER_MODE 取值无效，按主控身份文件以主控模式启动 | 原值=" + value
}

// clusterLogFileModeRepaired 为 C1 的权限修正提示：runtime/cluster 下的文件（name 为文件名）权限宽于 0600，已改为 0600。与
// cluster.OpenTables、ReadNodeIdentity 返回的提示文案相同（主控自己检查 state.json 与归属表文件时用它）
func clusterLogFileModeRepaired(name string) string {
	return "集群文件权限过宽，已改为 0600 | 文件=" + name
}

// clusterLogDirModeRepaired 为 C1 的权限修正提示：目录（name 为目录名）权限宽于 0700，已改为 0700。与 cluster.OpenTables 返回的相同
func clusterLogDirModeRepaired(name string) string {
	return "集群目录权限过宽，已改为 0700 | 目录=" + name
}

// clusterLogControllerAdopted 为 L15：主控收编了本机账户与端口段（第一次开启主控模式，或关闭之后重新开启）。accounts、ports 为归属表里
// 属于本机的账户数与端口数
func clusterLogControllerAdopted(controllerID string, accounts, ports int) string {
	return fmt.Sprintf("集群主控：已收编本机账户 | 主控=%s | 账户=%d | 端口=%d", controllerID, accounts, ports)
}

// clusterLogControllerMode 为 L16：主控启动（不是收编）。accounts 为归属表里属于本机的账户数，nodes 为节点数
func clusterLogControllerMode(controllerID string, accounts, nodes int) string {
	return fmt.Sprintf("集群主控：主控模式 | 主控=%s | 本机账户=%d | 节点=%d", controllerID, accounts, nodes)
}

// clusterLogControllerSelfHeal 为 L17：主控启动时归属表补登记了 added 个账户目录在、记录却没有的本机账户
func clusterLogControllerSelfHeal(added int) string {
	return fmt.Sprintf("集群主控：归属表已补登记本机账户 | 账户=%d", added)
}

// clusterLogTablesCommitFailed 为 L18：归属表写入失败（reason 不带绝对路径），待登记的改动留到下一次重试；同一个错误在成功之前只写一次
func clusterLogTablesCommitFailed(reason string) string {
	return "集群主控：归属表写入失败，稍后重试 | 错误=" + reason
}

// clusterLogTablesTornHealed 为 L19：归属表的两个文件上次没有写完（分配版本不同），这次提交已按本机账户重新写成同一版本
func clusterLogTablesTornHealed() string {
	return "集群主控：归属表上次没有写完，已按本机账户重新写好"
}

// clusterLogStaticUnfixed 为 L22：主控的 IP 池为静态、没有开启固定分配（集群模式不支持这种出口形态，见 clusterEgressFormOf）
func clusterLogStaticUnfixed() string {
	return "集群主控：IP 池为静态、没有开启固定分配，加入节点之前请先开启固定分配（PROXY_POOL_FIXED=true）"
}

// clusterLogInvalidAccountID 为 L31：账户目录名不能用作归属表的账户 ID（reason 为 cluster.ValidAccountID 的错误，不回显目录名），
// 这个账户不登记；每个进程只写一次
func clusterLogInvalidAccountID(reason string) string {
	return "集群主控：账户目录名不能登记进归属表，已跳过 | 原因=" + reason
}

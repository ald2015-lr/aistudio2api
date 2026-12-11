package app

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

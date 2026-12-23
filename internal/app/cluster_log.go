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

// clusterLogControllerDisabled 为 L20：主控模式已关闭（多服务器设置接口或手动改 .env 后保存设置），按单机运行；归属表与 state.json 留着，
// state.json 记下关闭的时刻
func clusterLogControllerDisabled(controllerID string) string {
	return "集群主控：已关闭主控模式，按单机运行 | 主控=" + controllerID
}

// clusterLogNodesHoldAccounts 为 L21：手动把 .env 改为关闭、保存设置时还有节点持有账户，主控模式保持开着（C2 还没有节点，走不到）
func clusterLogNodesHoldAccounts() string {
	return "集群主控：还有节点持有账户，不能改回 off，已保持主控模式"
}

// clusterLogNodeModeRequested 为 L23：单机或主控在保存设置时发现 .env 里写了 CLUSTER_MODE=node（mode 为保持的当前模式）：不切换；
// 下次重启时会按节点判定（没有节点身份时为永久惰性的节点）
func clusterLogNodeModeRequested(mode clusterMode) string {
	return "集群：CLUSTER_MODE=node 只能由主控装机写入，本机保持" + mode.label() +
		"模式 | CLUSTER_MODE=node | 重启后会以惰性节点启动、不提供服务，请改回原来的值"
}

// clusterLogEnableRefused 为 L24：保存设置时要开启主控模式，但不能开启（reason 不带“|”与绝对路径），保持单机
func clusterLogEnableRefused(reason string) string {
	return "集群：不能开启主控模式 | 原因=" + reason
}

// clusterLogSettingsSaved 为 L27：多服务器设置接口（PUT /api/cluster/settings）写好了 .env 里的 CLUSTER_MODE（L49 的一种）
func clusterLogSettingsSaved(value string) string {
	return clusterLogSettingsKeySaved("CLUSTER_MODE", value)
}

// clusterLogSettingsKeySaved 为 L49：多服务器设置接口写好了 .env 里的一个多服务器键（value 为写进去的规范原文；每个改了的键一行）
func clusterLogSettingsKeySaved(key, value string) string {
	return "多服务器设置已保存 | " + key + "=" + value
}

// clusterLogStateWriteFailed 为 L28：主控身份文件（state.json）写入失败（reason 不带绝对路径），比如关闭主控模式时记不下关闭的时刻
func clusterLogStateWriteFailed(reason string) string {
	return "集群主控：主控身份文件写入失败 | 错误=" + reason
}

// clusterLogGateMissing 为 L30：生成服务实例在另一个模式下装配、换上时已是主控，却建不出主控的入口守卫（reason 为账户目录的问题，
// 不带“|”与绝对路径）：这个实例没有入口守卫
func clusterLogGateMissing(reason string) string {
	return "集群主控：新装配的生成服务没有接上入口守卫 | 原因=" + reason
}

// clusterLogNodeWaiting 为 L1：可认领的节点装配好惰性实例（空账户目录），等主控认领；nodeID 为节点 ID
func clusterLogNodeWaiting(nodeID string) string {
	return "集群节点：等待主控分配 | 节点=" + nodeID
}

// clusterLogNodeClaimed 为 L6：节点第一次被认领（对账、设好本机端口、换上真实账户目录的实例）。accounts 为保留的账户数（epoch 对上的与
// 本机 epoch 更新的），ports 为认领里已分配与备用端口的并集的个数，version 为认领的分配版本
func clusterLogNodeClaimed(accounts, ports int, version uint64) string {
	return fmt.Sprintf("集群节点：已认领 | 账户=%d | 端口=%d | 分配版本=%d", accounts, ports, version)
}

// clusterLogNodeReclaimed 为 L7：已认领的节点（运行中）收到分配版本变了的认领：只重设本机端口、对照差异（不移动文件、不重新装配）；
// 取值同 L6
func clusterLogNodeReclaimed(accounts, ports int, version uint64) string {
	return fmt.Sprintf("集群节点：已重新认领 | 账户=%d | 端口=%d | 分配版本=%d", accounts, ports, version)
}

// clusterLogNodeUnowned 为 L8：运行中重新认领时本机有不再分配给本机（或主控的 epoch 更新）的账户，照常运行、留待主控迁出（D5）；
// accounts 为这些账户的个数。分配版本与这些账户都和上一次这一行相同时不再写
func clusterLogNodeUnowned(accounts int, version uint64) string {
	return fmt.Sprintf("集群节点：运行中有不再分配给本机的账户，留待主控迁出 | 账户=%d | 分配版本=%d", accounts, version)
}

// clusterLogNodeClaimFailed 为 L9：第一次认领失败（对账或装配真实实例失败，reason 不带绝对路径），节点保持惰性，主控可以再发认领
func clusterLogNodeClaimFailed(reason string) string {
	return "集群节点：认领失败，保持惰性 | 错误=" + reason
}

// clusterLogNodeEpochsInvalid 为 L5：节点的 epoch 表（runtime/cluster/epochs.json）读不出来（reason 不带绝对路径），节点永久保持惰性
func clusterLogNodeEpochsInvalid(reason string) string {
	return "集群节点：epoch 表读不出来，已保持惰性 | 错误=" + reason
}

// clusterLogNodeListenNotLoopback 为 L10：节点的管理监听（LISTEN_ADDR）不在回环地址（主控经 SSH 隧道访问节点，节点应只监听本机）
func clusterLogNodeListenNotLoopback(address string) string {
	return "集群节点：管理监听不在回环地址，节点应只监听 127.0.0.1 | 地址=" + address
}

// clusterLogNodeModeIgnored 为 L11：节点上保存设置时 .env 里的 CLUSTER_MODE 改成了别的值（不是 node、也不是进程启动时的值；value 为
// 原值，没有设置时为 <空>）：节点的模式不随 .env 改变；每个进程按取值只写一次
func clusterLogNodeModeIgnored(value string) string {
	if value == "" {
		value = clusterEmptyValue
	}
	return "集群节点：节点上修改 CLUSTER_MODE 不生效，保持节点模式 | CLUSTER_MODE=" + value
}

// clusterLogNodeSwept 为 L12：节点启动时惰性实例的账户目录（runtime/cluster/empty-auth）里有账户目录（name 为目录名），已移进
// runtime/cluster/stale（惰性实例只装配空账户目录）
func clusterLogNodeSwept(name string) string {
	return "集群节点：惰性账户目录里有账户目录，已移到 stale | 目录=" + name
}

// clusterLogNodeSweepFailed 为 L12 移不走的情形：惰性账户目录里的账户目录（name）没能移进 stale（reason 不带绝对路径），惰性实例会载入它
// （生成服务照样不启动）；下次启动再试
func clusterLogNodeSweepFailed(name, reason string) string {
	return "集群节点：惰性账户目录里的账户目录移不走 | 目录=" + name + " | 错误=" + reason
}

// clusterLogNodeDirFailed 为节点启动时建不出 runtime/cluster 或 empty-auth（name 为目录名：cluster 或 empty-auth；reason 不带绝对路径，
// 比如同名的普通文件占着位置）：这次启动不清扫惰性账户目录；进程照常运行，生成服务照样不启动
func clusterLogNodeDirFailed(name, reason string) string {
	return "集群节点：节点目录建不出来，这次启动不清扫惰性账户目录 | 目录=" + name + " | 错误=" + reason
}

// clusterLogNodePruneFailed 为 L13：清理保留期已过的迁出与认领移走的目录失败（启动时与之后每天一次；reason 不带绝对路径）
func clusterLogNodePruneFailed(reason string) string {
	return "集群节点：清理过期的迁出与认领目录失败 | 错误=" + reason
}

// clusterLogNodeTokenRejected 为 L14：节点内部接口收到令牌不符的请求（remote 为来源 IP，不写令牌）；每分钟至多一行
func clusterLogNodeTokenRejected(remote string) string {
	return "集群节点：内部接口令牌不符，已拒绝 | 来源=" + remote
}

// clusterLogAuthFileHoldFailed 为 L29：节点暂存认证文件状态记录（auth-files.json 改名为 .cluster-hold）失败（reason 不带绝对路径）：
// 惰性实例会读掉这份记录，这次启动不对照服务停止期间重新上传的认证文件
func clusterLogAuthFileHoldFailed(reason string) string {
	return "集群节点：认证文件状态记录暂存失败，这次启动不对照停服期间重新上传的认证文件 | 错误=" + reason
}

// clusterLogNodeNiceUpdated 为 L50：节点内部接口 node-settings 改了浏览器的 nice（nice 为新值，0 到 19；与原来相同时不写）
func clusterLogNodeNiceUpdated(nice int) string {
	return fmt.Sprintf("集群节点：浏览器优先级已更新 | nice=%d", nice)
}

// clusterLogNodeReniceFailed 为 L51：一轮调整浏览器优先级有线程没调成。processes 为其中有线程没调成的 Camoufox 进程数（读不出进程列表时
// 为 0），reason 为第一个错误（不带进程号、线程号与绝对路径）；同一个错误每个进程只写一次
func clusterLogNodeReniceFailed(processes int, reason string) string {
	return fmt.Sprintf("集群节点：调整浏览器优先级失败 | 进程=%d | 错误=%s", processes, reason)
}

// clusterLogNodeLoginHint 为 L54：节点模式下管理监听就绪时的登录提示，替代带令牌的登录地址那一行（令牌只在主控的服务器页显示，D60）；
// tokenPath 为 .admin-token 的位置（与集群模式关闭时那一行写的相同）
func clusterLogNodeLoginHint(tokenPath string) string {
	return "管理页面登录地址：在主控的服务器页用“显示直连管理地址”获取（令牌保存在 " + tokenPath + "）"
}

// clusterLogProvisionFailed 为 L34：装机的一步失败（含被中断：主控重启或关闭了主控模式时停在装机中的节点）。name 为节点名称，step 为
// 步骤名（fleet.Step*），reason 为打过码、不带绝对路径与“|”的原因
func clusterLogProvisionFailed(name, step, reason string) string {
	return "集群主控：装机失败 | 节点=" + name + " | 步骤=" + step + " | 原因=" + reason
}

// 节点进入疑似失联的原因（L36）
const (
	clusterSuspectKeepalive = "保活连续 3 次失败"
	clusterSuspectStatus    = "状态查询连续 3 次失败"
	clusterSuspectClosed    = "连接断开"
)

// clusterLogNodeSuspect 为 L36：节点进入疑似失联（reason 为 clusterSuspect* 之一；重启节点进程期间不写）
func clusterLogNodeSuspect(name, reason string) string {
	return "集群：节点 " + name + " 疑似失联 | " + reason
}

// clusterLogNodeLost 为 L37：节点进入失联（seconds 为最近一次成功的状态查询以来的秒数）
func clusterLogNodeLost(name string, seconds int) string {
	return fmt.Sprintf("集群：节点 %s 失联 | 已 %d 秒没有回应", name, seconds)
}

// clusterLogNodeRecovered 为 L38：节点从疑似失联或失联恢复（连续 2 次状态查询成功）
func clusterLogNodeRecovered(name string) string {
	return "集群：节点 " + name + " 恢复连接"
}

// clusterLogNodeHostKeyChanged 为 L39：连接节点时主机密钥与登记的不同，已拒绝连接（每次进入这个状态写一次）
func clusterLogNodeHostKeyChanged(name string) string {
	return "集群：节点 " + name + " 的主机密钥与登记的不同，已拒绝连接 | 要在服务器页重新确认指纹"
}

// clusterLogNodeIncompatible 为 L40：节点的协议主版本与主控不同（nodeVersion 为节点报的版本，写法不对时为“未知”）
func clusterLogNodeIncompatible(name, nodeVersion, controllerVersion string) string {
	return "集群：节点 " + name + " 协议主版本不同，不再对接 | 节点=" + nodeVersion + " | 主控=" + controllerVersion
}

// clusterLogNodeClockSkew 为 L41：节点时钟与主控的偏差超过 2 秒（seconds 为偏差的整秒数，绝对值向上取整，节点快为正；每次越过 2 秒写
// 一次，越过之后降到 1.5 秒及以内才算回来）
func clusterLogNodeClockSkew(name string, seconds int) string {
	return fmt.Sprintf("集群：节点 %s 时钟偏差 %d 秒", name, seconds)
}

// clusterLogNodeVersionMismatch 为 L42：节点运行的程序与装机时下发的不同（两个 sha256 各取前 12 位）
func clusterLogNodeVersionMismatch(name, nodeSHA, shippedSHA string) string {
	return "集群：节点 " + name + " 运行的程序与下发的不同 | 节点=" + nodeSHA + " | 下发=" + shippedSHA
}

// clusterLogNodeInert 为 L52：节点进入惰性、不能接管账户（reason 为中文原因，节点报了不认识的原因时为“未知”）
func clusterLogNodeInert(name, reason string) string {
	return "集群：节点 " + name + " 处于惰性，不能接管账户 | 原因=" + reason
}

// clusterLogNodeKeyRefused 为 L55：节点拒绝了主控密钥（每次进入这个状态写一次）
func clusterLogNodeKeyRefused(name string) string {
	return "集群：节点 " + name + " 拒绝了主控密钥 | 主控的 IP 变了或密钥被删，请在服务器页重新授权"
}

// clusterLogControllerKeyCreated 为 L32：第一次添加节点时生成了主控密钥（fingerprint 为公钥的 SHA256 指纹，公开的）
func clusterLogControllerKeyCreated(fingerprint string) string {
	return "集群主控：已生成主控密钥 | 指纹=" + fingerprint
}

// clusterLogProvisionStarted 为 L33：添加服务器（或重试、重新授权）开始装机
func clusterLogProvisionStarted(name, id string) string {
	return "集群主控：开始装机 | 节点=" + name + "（" + id + "）"
}

// clusterLogProvisionDone 为 L35：装机的最后一步完成，节点就绪（seconds 为这一次装机的用时，capacity 为节点的容量）
func clusterLogProvisionDone(name string, seconds, capacity int) string {
	return fmt.Sprintf("集群主控：装机完成，节点就绪 | 节点=%s | 用时=%ds | 容量=%d", name, seconds, capacity)
}

// clusterLogAuditFailed 为 L48：审计日志（runtime/cluster/audit.jsonl）写不进去（reason 不带绝对路径；同一个错误只写一次），操作照常进行
func clusterLogAuditFailed(reason string) string {
	return "集群：审计日志写入失败 | 错误=" + reason
}

// clusterLogNodeRepinned 为 L53：重新确认了节点的主机密钥（D63；两个指纹都是公开的）
func clusterLogNodeRepinned(name, oldFingerprint, newFingerprint string) string {
	return "集群：节点 " + name + " 的主机密钥已重新确认 | 旧=" + oldFingerprint + " | 新=" + newFingerprint
}

// 删除节点时节点上清理的情形（L45 的“节点上清理”）
const (
	clusterDeleteCleaned     = "已清理"
	clusterDeleteKeptData    = "已停用并撤销密钥，保留了数据"
	clusterDeleteRevokedOnly = "已撤销密钥，保留了数据"
	clusterDeleteNoKey       = "装机没有装上密钥，未清理"
)

// clusterLogNodeDeleted 为 L45：删除节点完成（cleanup 为 clusterDelete* 之一：在节点上停止、停用、删掉数据并撤销主控密钥；?wipe=0 时
// 保留了数据，程序包还没装上的节点只撤销了密钥；主控密钥没有装进节点时只删本机的记录）
func clusterLogNodeDeleted(name, id, cleanup string) string {
	return "集群：已删除节点 | 节点=" + name + "（" + id + "） | 节点上清理=" + cleanup
}

// clusterLogNodeForceDeleted 为 L46：强制删除（?force=1）了装过主控密钥的节点，没有在节点上清理
func clusterLogNodeForceDeleted(name, id string) string {
	return "集群：强制删除了连不上的节点，节点上可能仍有主控公钥与账户数据 | 节点=" + name + "（" + id + "）"
}

// clusterLogNodeRestarted 为 L47：重启节点进程的操作完成（分发器的 restart 成功，状态查询看到节点进程重启了）
func clusterLogNodeRestarted(name string) string {
	return "集群：已重启节点进程 | 节点=" + name
}

// clusterLogSettingsSynced 为 L43：一次设置同步（管理页保存之后、容量变了、节点重启或重新连上、手动同步）结束：ok 为同步成功的节点数（含
// 不用改的），failed 为失败的，restart 为成功而要重启节点进程才生效的。改了至少一台、失败了至少一台或手动同步时才写（只读、没有要改的
// 不写）；不写键名与取值
func clusterLogSettingsSynced(ok, failed, restart int) string {
	return fmt.Sprintf("集群：设置已同步到节点 | 成功=%d | 失败=%d | 需要重启=%d", ok, failed, restart)
}

// clusterLogNodeSyncFailed 为 L44：一台节点的设置同步失败（reason 由主控写，不带节点回答的原文、取值、地址与令牌）
func clusterLogNodeSyncFailed(name, reason string) string {
	return "集群：节点 " + name + " 设置同步失败 | 原因=" + reason
}

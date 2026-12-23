package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// assertClusterLogPathless 断言多服务器的日志行不带服务器上的绝对路径：按“|”分开的每一段（key=value 取 value）都不是绝对路径，
// 整行不含 roots 里的任何目录（测试的临时目录）
func assertClusterLogPathless(t *testing.T, line string, roots ...string) {
	t.Helper()
	for _, part := range strings.Split(line, "|") {
		value := strings.TrimSpace(part)
		if _, after, ok := strings.Cut(value, "="); ok {
			value = strings.TrimSpace(after)
		}
		if filepath.IsAbs(value) {
			t.Fatalf("日志带了绝对路径：%q", line)
		}
	}
	for _, root := range roots {
		if root != "" && strings.Contains(line, root) {
			t.Fatalf("日志带了目录 %s：%q", root, line)
		}
	}
}

// TestClusterLogLinesDocumented 多服务器的日志与 docs/logging.md 里写的文案逐字一致（cluster_log.go 的每个文案函数都对照文档的模板），
// 且不带绝对路径。只列已经会写出来的日志：集群模式关闭时启动的 L25；主控的 L15～L19、L22、L26、L31 与 C1 的权限修正提示；单机与主控之间
// 热切换与多服务器设置接口的 L20、L21、L23、L24、L27、L28、L30，与 C3 设置接口逐项修改的 L49（L27 是它的一种，文档里同一行模板）；节点的 L1～L5、L10～L14（含 L12 移不走的那一行）、L29 与节点目录建不出来
// 的那一行；认领的 L6～L9 与认领时写的 C1 日志（对账、补完与丢弃迁入、暂存、端口归属变化与不归本机的暂停：C1 的文案没有提成函数，取自
// 真实的场景；几种失败的收尾在测试里造不出来，按源文件里的格式串填值对照，见 c1SourceLine）；C3 节点的 L50（node-settings 改了 nice）、
// L51（调整浏览器优先级失败）与 L54（节点模式的登录提示，替代带令牌的登录地址）；C3 主控的节点管理与状态查询的 L34（装机的一步失败，
// 含启动时把停下的装机标为中断）、L36～L42、L52、L55；装机的 L32（生成主控密钥）、L33（开始装机）、L35（装机完成）、
// L48（审计日志写入失败）与 L53（重新确认了主机密钥）；节点接口的 L45（删除节点，四种清理的情形）、L46（强制删除）与 L47（重启节点进程）；
// 设置同步的 L43（一次同步结束）与 L44（一台节点同步失败）。
//
// 最后对照“## 多服务器”一节的模板行：这一节的每一行都要是这里对照过的模板（文案函数的与 clusterDocCapturedPrefixes 列的 C1 日志），
// 行数与这些模板去重之后的个数相同：文档多出一行没有对照的模板、或留着已经不写的日志的模板时失败（handoff §4 第 6 项）
func TestClusterLogLinesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	formatters := []struct {
		prefix string
		lines  []string
	}{
		{"集群：这台曾以主控模式运行", []string{clusterLogFormerController(clusterModeTestControllerID), clusterLogFormerController("")}},
		{"集群：CLUSTER_MODE 取值无效", []string{clusterLogInvalidModeController("bogus")}},
		{"集群文件权限过宽", []string{clusterLogFileModeRepaired(cluster.ControllerStateFile), clusterLogFileModeRepaired("accounts.json")}},
		{"集群目录权限过宽", []string{clusterLogDirModeRepaired("cluster")}},
		{"集群主控：已收编本机账户", []string{clusterLogControllerAdopted(clusterModeTestControllerID, 4, 3)}},
		{"集群主控：主控模式", []string{clusterLogControllerMode(clusterModeTestControllerID, 4, 0)}},
		{"集群主控：归属表已补登记本机账户", []string{clusterLogControllerSelfHeal(1)}},
		{"集群主控：归属表写入失败", []string{clusterLogTablesCommitFailed("写入 cluster/accounts.json: no space left on device")}},
		{"集群主控：归属表上次没有写完", []string{clusterLogTablesTornHealed()}},
		{"集群主控：IP 池为静态", []string{clusterLogStaticUnfixed()}},
		{"集群主控：账户目录名不能登记进归属表", []string{clusterLogInvalidAccountID("账户 ID 超过 200 字节")}},
		{"集群主控：已关闭主控模式", []string{clusterLogControllerDisabled(clusterModeTestControllerID)}},
		{"集群主控：还有节点持有账户", []string{clusterLogNodesHoldAccounts()}},
		{"集群：CLUSTER_MODE=node 只能由主控装机写入", []string{clusterLogNodeModeRequested(clusterOff), clusterLogNodeModeRequested(clusterController)}},
		{"集群：不能开启主控模式", []string{
			clusterLogEnableRefused(clusterEnableUnsupported),
			clusterLogEnableRefused("主控身份文件读不出来（runtime/cluster/state.json）：解析 state.json: invalid character 'o' in literal null (expecting 'u')"),
		}},
		{"多服务器设置已保存", []string{
			clusterLogSettingsSaved("off"), clusterLogSettingsSaved("controller"), clusterLogSettingsKeySaved("CLUSTER_BROWSER_NICE", "7"),
			clusterLogSettingsKeySaved("CLUSTER_BROWSER_MEM_GB", "0.9"),
		}},
		{"集群主控：主控身份文件写入失败", []string{clusterLogStateWriteFailed("替换 state.json: rename runtime/cluster/.state.json.tmp-1 runtime/cluster/state.json: no space left on device")}},
		{"集群主控：新装配的生成服务没有接上入口守卫", []string{
			clusterLogGateMissing("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径"),
		}},
		{"集群主控：已生成主控密钥", []string{clusterLogControllerKeyCreated("SHA256:" + strings.Repeat("A", 43))}},
		{"集群主控：开始装机", []string{clusterLogProvisionStarted("n1", "n-0a1b2c3d"), clusterLogProvisionStarted("香港-1", "n-0a1b2c3d")}},
		{"集群主控：装机失败", []string{
			clusterLogProvisionFailed("n1", "root-setup", clusterInterruptedReason), clusterLogProvisionFailed("香港-1", "probe", "认证失败"),
			clusterLogProvisionFailed("n1", "root-setup", "root 装机脚本在“apt-update”失败（退出码 100）"),
		}},
		{"集群主控：装机完成", []string{clusterLogProvisionDone("n1", 412, 12), clusterLogProvisionDone("香港-1", 0, 1)}},
		{"集群：审计日志写入失败", []string{clusterLogAuditFailed("打开审计日志: open cluster/audit.jsonl: permission denied")}},
		{"集群：节点 <名称> 的主机密钥已重新确认", []string{
			clusterLogNodeRepinned("n1", "SHA256:"+strings.Repeat("A", 43), "SHA256:"+strings.Repeat("B", 43)),
		}},
		{"集群：已删除节点", []string{
			clusterLogNodeDeleted("n1", "n-0a1b2c3d", clusterDeleteCleaned), clusterLogNodeDeleted("香港-1", "n-0a1b2c3d", clusterDeleteKeptData),
			clusterLogNodeDeleted("n1", "n-0a1b2c3d", clusterDeleteRevokedOnly), clusterLogNodeDeleted("n1", "n-0a1b2c3d", clusterDeleteNoKey),
		}},
		{"集群：强制删除了连不上的节点", []string{clusterLogNodeForceDeleted("n1", "n-0a1b2c3d")}},
		{"集群：已重启节点进程", []string{clusterLogNodeRestarted("n1"), clusterLogNodeRestarted("香港-1")}},
		{"集群：设置已同步到节点", []string{clusterLogSettingsSynced(1, 1, 0), clusterLogSettingsSynced(12, 0, 3)}},
		{"集群：节点 <名称> 设置同步失败", []string{
			clusterLogNodeSyncFailed("n2", "现在连不上"), clusterLogNodeSyncFailed("香港-1", "改节点的设置失败：节点回答 HTTP 400（invalid_config）"),
			clusterLogNodeSyncFailed("n1", clusterSyncNoAdminTokenText),
		}},
		{"集群：节点 <名称> 疑似失联", []string{
			clusterLogNodeSuspect("n1", clusterSuspectKeepalive), clusterLogNodeSuspect("n1", clusterSuspectStatus),
			clusterLogNodeSuspect("香港-1", clusterSuspectClosed),
		}},
		{"集群：节点 <名称> 失联", []string{clusterLogNodeLost("n1", 90)}},
		{"集群：节点 <名称> 恢复连接", []string{clusterLogNodeRecovered("n1")}},
		{"集群：节点 <名称> 的主机密钥与登记的不同", []string{clusterLogNodeHostKeyChanged("n1")}},
		{"集群：节点 <名称> 协议主版本不同", []string{
			clusterLogNodeIncompatible("n1", "2.0", cluster.ProtoVersion()), clusterLogNodeIncompatible("n1", clusterUnknownValue, "1.0"),
		}},
		{"集群：节点 <名称> 时钟偏差", []string{clusterLogNodeClockSkew("n1", 5), clusterLogNodeClockSkew("n1", -40)}},
		{"集群：节点 <名称> 运行的程序与下发的不同", []string{clusterLogNodeVersionMismatch("n1", "0123456789ab", "ba9876543210")}},
		{"集群：节点 <名称> 处于惰性", []string{
			clusterLogNodeInert("n1", clusterInertLabels[clusterInertModeMismatch]), clusterLogNodeInert("n1", clusterUnknownValue),
		}},
		{"集群：节点 <名称> 拒绝了主控密钥", []string{clusterLogNodeKeyRefused("n1")}},
		{"集群节点：等待主控分配", []string{clusterLogNodeWaiting("n-0a1b")}},
		{"集群节点：节点身份存在但模式不是 node", []string{clusterLogNodeModeMismatch("off"), clusterLogNodeModeMismatch(clusterEmptyValue)}},
		{"集群节点：缺少节点身份", []string{clusterLogNodeIdentityMissing()}},
		{"集群节点：节点身份文件无效", []string{clusterLogNodeIdentityInvalid("解析 node.json: unexpected end of JSON input")}},
		{"集群节点：epoch 表读不出来", []string{clusterLogNodeEpochsInvalid("解析 epochs.json: unexpected end of JSON input")}},
		{"集群节点：管理监听不在回环地址", []string{clusterLogNodeListenNotLoopback("0.0.0.0:2048")}},
		{"集群节点：节点上修改 CLUSTER_MODE 不生效", []string{clusterLogNodeModeIgnored("off"), clusterLogNodeModeIgnored("")}},
		{"集群节点：惰性账户目录里有账户目录", []string{clusterLogNodeSwept("x@example.com")}},
		{"集群节点：惰性账户目录里的账户目录移不走", []string{clusterLogNodeSweepFailed("x@example.com", "移动目录: permission denied")}},
		{"集群节点：节点目录建不出来", []string{
			clusterLogNodeDirFailed("empty-auth", "empty-auth 不是目录"), clusterLogNodeDirFailed("cluster", "cluster 不是目录"),
		}},
		{"集群节点：清理过期的迁出与认领目录失败", []string{clusterLogNodePruneFailed("删除 runtime/cluster/stale/x@example.com.0: permission denied")}},
		{"集群节点：内部接口令牌不符", []string{clusterLogNodeTokenRejected("127.0.0.1")}},
		{"集群节点：认证文件状态记录暂存失败", []string{clusterLogAuthFileHoldFailed(
			"rename model-catalogs/auth-files.json model-catalogs/auth-files.json.cluster-hold: file exists")}},
		{"集群节点：已认领", []string{clusterLogNodeClaimed(2, 0, 1), clusterLogNodeClaimed(1500, 24, 7)}},
		{"集群节点：已重新认领", []string{clusterLogNodeReclaimed(3, 3, 2)}},
		{"集群节点：运行中有不再分配给本机的账户", []string{clusterLogNodeUnowned(1, 2)}},
		{"集群节点：认领失败", []string{
			clusterLogNodeClaimFailed("集群：账户目录与入口守卫管辖的目录不一致"), clusterLogNodeClaimFailed(errClusterShuttingDown.Error()),
		}},
		{"集群节点：浏览器优先级已更新", []string{clusterLogNodeNiceUpdated(0), clusterLogNodeNiceUpdated(19)}},
		{"集群节点：调整浏览器优先级失败", []string{
			clusterLogNodeReniceFailed(1, "设置线程的 nice：operation not permitted"), clusterLogNodeReniceFailed(0, "读不出进程列表：no such file or directory"),
		}},
		{"管理页面登录地址：", []string{clusterLogNodeLoginHint(adminTokenPath(".env"))}},
	}
	// L45 的模板里“节点上清理”是 <情形>，上面的对照认不出情形的文案改了：这一行的说明要逐字写出每一种（`已清理` 等）
	l45Row := ""
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "| `集群：已删除节点") {
			l45Row = line
			break
		}
	}
	for _, cleanup := range []string{clusterDeleteCleaned, clusterDeleteKeptData, clusterDeleteRevokedOnly, clusterDeleteNoKey} {
		if !strings.Contains(l45Row, "`"+cleanup+"`") {
			t.Fatalf("docs/logging.md 的 L45 说明里没有情形 `%s`：%q", cleanup, l45Row)
		}
	}
	covered := make(map[string]bool)
	for _, test := range formatters {
		covered[docLogTemplate(t, doc, test.prefix)] = true
		pattern := docLogPattern(docLogTemplate(t, doc, test.prefix))
		for _, line := range test.lines {
			if !pattern.MatchString(line) {
				t.Fatalf("日志 %q 与文档的模板 %s 不一致", line, pattern)
			}
			assertClusterLogPathless(t, line)
		}
	}
	// 模板行的个数：文案函数的模板加上 C1 日志的模板（clusterDocCapturedPrefixes，由下面的端到端场景对照），去重之后与“## 多服务器”一节的
	// 模板行一一对应
	for _, prefix := range clusterDocCapturedPrefixes {
		covered[docLogTemplate(t, doc, prefix)] = true
	}
	rows := docSectionLogTemplates(doc, "## 多服务器")
	for _, row := range rows {
		if !covered[row] {
			t.Fatalf("“多服务器”一节的模板 %q 没有对照（测试里加上它，或删掉已经不写的日志的这一行）", row)
		}
	}
	if len(rows) != len(covered) {
		t.Fatalf("“多服务器”一节有 %d 行模板，测试对照了 %d 种（有重复的行，或对照的模板不在这一节）", len(rows), len(covered))
	}

	// 端到端：集群模式关闭、state.json 在而主控开着或读不出来时，启动判定留下的提示经 startCluster 写出，与文档的模板一致
	useClusterGOOS(t, "linux")
	template := docLogPattern(docLogTemplate(t, doc, "集群：这台曾以主控模式运行"))
	for _, state := range []string{"null", "corrupt"} {
		root := t.TempDir()
		writeClusterModeStateFile(t, filepath.Join(root, "runtime", "cluster"), state)
		startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, "unset", "auth"), time.Now)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager := &runtimeManager{requests: newRequestRegistry(ctx), cluster: startup.runtime()}
		manager.startCluster(ctx)
		messages := serviceLogMessages(manager.requests)
		cancel()
		if len(messages) != 1 || !template.MatchString(messages[0]) {
			t.Fatalf("state.json %s：日志 = %q，应为一行与文档一致的 L25", state, messages)
		}
		assertClusterLogPathless(t, messages[0], root)
	}

	// 端到端：以主控启动，state.json 与 runtime/cluster 的权限过宽、归属表写到一半、少一条记录、有一个目录名不能当账户 ID、IP 池为静态
	// 不固定：写出的每一行多服务器日志都与文档里的某个模板一致，预期的几种都写了
	t.Run("主控启动", func(t *testing.T) {
		long := strings.Repeat("x", 190) + "@example.com"
		env := newControllerTestEnv(t, controllerTestOptions{
			accounts: append(slices.Clone(clusterOffAccounts), long),
			pool:     &config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20003},
			before: func(t *testing.T, dir string) {
				commitControllerTables(t, dir, cluster.TablesChange{Accounts: localAccountRecords(clusterOffAccounts[:3]...)})
				accounts, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
				if err != nil {
					t.Fatal(err)
				}
				commitControllerTables(t, dir, cluster.TablesChange{})
				writeClusterModeRaw(t, filepath.Join(dir, "accounts.json"), accounts)
				writeClusterModeStateFile(t, dir, "null")
				if err := os.Chmod(filepath.Join(dir, cluster.ControllerStateFile), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		})
		root, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		templates := []string{
			"集群文件权限过宽", "集群目录权限过宽", "集群主控：归属表上次没有写完", "集群主控：账户目录名不能登记进归属表",
			"集群主控：归属表已补登记本机账户", "集群主控：主控模式", "集群主控：IP 池为静态",
		}
		patterns := make([]*regexp.Regexp, len(templates))
		for index, prefix := range templates {
			patterns[index] = docLogPattern(docLogTemplate(t, doc, prefix))
		}
		hit := make([]bool, len(templates))
		for _, message := range serviceLogMessages(env.manager.requests) {
			if !strings.HasPrefix(message, "集群") {
				continue
			}
			matched := slices.IndexFunc(patterns, func(pattern *regexp.Regexp) bool { return pattern.MatchString(message) })
			if matched < 0 {
				t.Fatalf("日志 %q 与文档里的模板都不一致", message)
			}
			hit[matched] = true
			assertClusterLogPathless(t, message, root)
		}
		for index, prefix := range templates {
			if !hit[index] {
				t.Fatalf("主控启动应写出“%s”那一行：%q", prefix, serviceLogMessages(env.manager.requests))
			}
		}
	})

	// 端到端：单机运行时 runtime/cluster 的权限过宽、state.json 读不出来，保存设置时要开启主控模式（L24）；移走 state.json 再保存（收编 L15、
	// 权限修正提示）；.env 改为 node 再保存（L23）；改回 controller，用设置接口改一个容量键（L49），再关闭（L27、L20）：写出的每一行多服务器
	// 日志都与文档里的某个模板一致、不带绝对路径，预期的几种都写了
	t.Run("热切换", func(t *testing.T) {
		useClusterGOOS(t, "linux")
		loaded := clusterOffFixture(t, false)
		dir := filepath.Join("runtime", "cluster")
		writeClusterModeStateFile(t, dir, "corrupt")
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		env := startClusterOffEnv(t, loaded, false)
		quietEnable(env.manager, nil)
		writeEnvClusterMode(t, "controller")
		saveConfig(t, env.handler, nil)
		if err := os.Remove(filepath.Join(dir, cluster.ControllerStateFile)); err != nil {
			t.Fatal(err)
		}
		saveConfig(t, env.handler, nil)
		writeEnvClusterMode(t, "node")
		saveConfig(t, env.handler, nil)
		writeEnvClusterMode(t, "controller")
		saveConfig(t, env.handler, nil)
		if recorder := putClusterSettings(t, env.handler, `{"browser_mem_gb":1.25}`); recorder.Code != http.StatusOK {
			t.Fatalf("改容量键：%d %s", recorder.Code, recorder.Body.String())
		}
		if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
			t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
		}
		if lines := logsWithPrefix(env.manager.requests, "多服务器设置已保存"); !slices.Equal(lines, []string{
			clusterLogSettingsKeySaved("CLUSTER_BROWSER_MEM_GB", "1.25"), clusterLogSettingsSaved("off"),
		}) {
			t.Fatalf("设置接口应写 L49 与 L27：%q", lines)
		}
		root, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		templates := []string{
			"集群：这台曾以主控模式运行", "集群：不能开启主控模式", "集群目录权限过宽", "集群主控：已收编本机账户",
			"集群：CLUSTER_MODE=node 只能由主控装机写入", "多服务器设置已保存", "集群主控：已关闭主控模式",
		}
		patterns := make([]*regexp.Regexp, len(templates))
		for index, prefix := range templates {
			patterns[index] = docLogPattern(docLogTemplate(t, doc, prefix))
		}
		hit := make([]bool, len(templates))
		for _, message := range serviceLogMessages(env.manager.requests) {
			if !strings.HasPrefix(message, "集群") && !strings.HasPrefix(message, "多服务器") {
				continue
			}
			matched := slices.IndexFunc(patterns, func(pattern *regexp.Regexp) bool { return pattern.MatchString(message) })
			if matched < 0 {
				t.Fatalf("日志 %q 与文档里的模板都不一致", message)
			}
			hit[matched] = true
			assertClusterLogPathless(t, message, root)
		}
		for index, prefix := range templates {
			if !hit[index] {
				t.Fatalf("热切换应写出“%s”那一行：%q", prefix, serviceLogMessages(env.manager.requests))
			}
		}
	})

	// 端到端：可认领的节点启动，runtime/cluster 的权限过宽、惰性账户目录里有账户目录、暂存认证文件状态记录的位置是目录、监听不在回环地址：
	// 写出的每一行多服务器日志都与文档里的某个模板一致、不带绝对路径，预期的几种都写了；之后手动改 .env 的 CLUSTER_MODE 再保存（L11）
	t.Run("节点启动", func(t *testing.T) {
		env := newNodeTestEnv(t, nodeTestOptions{
			mode: config.ClusterModeNode, identity: true, listen: "0.0.0.0:2048",
			before: func(t *testing.T, dir, cacheDir string) {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(dir, clusterEmptyAuthDir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join("auth", "c@example.com"), filepath.Join(dir, clusterEmptyAuthDir, "x@example.com")); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(cacheDir, authFileStampsName+authFileStampsHoldSuffix, "x"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeClusterModeRaw(t, filepath.Join(cacheDir, authFileStampsName), []byte("{}"))
			},
		})
		writeEnvClusterMode(t, "off")
		saveConfig(t, env.handler, nil)
		templates := []string{
			"集群目录权限过宽", "集群节点：惰性账户目录里有账户目录", "集群节点：认证文件状态记录暂存失败", "集群节点：等待主控分配",
			"集群节点：管理监听不在回环地址", "集群节点：节点上修改 CLUSTER_MODE 不生效",
		}
		assertClusterLinesDocumented(t, doc, serviceLogMessages(env.manager.requests), templates, env.root, env.cacheDir)
	})

	// 端到端：可认领的节点启动，empty-auth 的位置是普通文件（建不出惰性账户目录）：那一行与 L1 都与文档的模板一致、不带绝对路径
	t.Run("节点目录建不出来", func(t *testing.T) {
		env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, before: func(t *testing.T, dir, _ string) {
			writeClusterModeRaw(t, filepath.Join(dir, clusterEmptyAuthDir), []byte("file"))
		}})
		templates := []string{"集群节点：节点目录建不出来", "集群节点：等待主控分配"}
		assertClusterLinesDocumented(t, doc, serviceLogMessages(env.manager.requests), templates, env.root, env.cacheDir)
	})

	// 端到端：永久惰性的节点（身份存在而模式不是 node、缺少身份、身份文件无效、epoch 表读不出来）的判定提示与文档的模板一致
	t.Run("永久惰性的节点", func(t *testing.T) {
		useClusterGOOS(t, "linux")
		useTempCatalogCacheDir(t)
		for _, row := range []struct {
			node, mode, template string
			epochs               bool
		}{
			{"valid", "unset", "集群节点：节点身份存在但模式不是 node", false},
			{"absent", "node", "集群节点：缺少节点身份", false},
			{"json", "node", "集群节点：节点身份文件无效", false},
			{"valid", "node", "集群节点：epoch 表读不出来", true},
		} {
			root := t.TempDir()
			dir := filepath.Join(root, "runtime", "cluster")
			if err := os.Mkdir(filepath.Join(root, "auth"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeClusterModeNodeFile(t, dir, row.node)
			if row.epochs {
				writeClusterModeRaw(t, filepath.Join(dir, clusterEpochsFile), []byte("{"))
			}
			startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, row.mode, filepath.Join(root, "auth")), time.Now)
			if err != nil {
				t.Fatal(err)
			}
			assertClusterLinesDocumented(t, doc, startup.warnings, []string{row.template}, root)
		}
	})

	// 端到端：可认领的节点（静态固定分配，固定表 a、b、c 在 20001/20002/20004，x 没有 epoch 记录）。.env 的账户目录手动改成别的目录时
	// 认领对账移走 x、装配失败（L9）；改回之后认领（L6）；再认领去掉 20004 与 c（L7、L8、端口归属变化与 20004 的暂停）。写出的每一行多服务器
	// 日志都与文档里的某个模板一致、不带绝对路径，预期的几种都写了
	t.Run("认领", func(t *testing.T) {
		env := newNodeTestEnv(t, nodeTestOptions{
			mode: config.ClusterModeNode, identity: true, pool: claimFixedPool(20004),
			accounts: []string{"a@example.com", "b@example.com", "c@example.com", "x@example.com"},
			before: func(t *testing.T, dir, _ string) {
				seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 1, "b@example.com": 1, "c@example.com": 1})
				writeNodeFixedTable(t, claimFixedTable(20004, map[string]int{"a@example.com": 20001, "b@example.com": 20002, "c@example.com": 20004}))
			},
		})
		if err := os.Mkdir("other", 0o700); err != nil {
			t.Fatal(err)
		}
		replaceEnvLine(t, "AISTUDIO_AUTH_STATES", "other")
		all := map[string]uint64{"a@example.com": 1, "b@example.com": 1, "c@example.com": 1}
		if recorder := nodeInternalRequest(t, env.handler, http.MethodPost, "/internal/cluster/v1/claim",
			testClaim(1, all, []int{20001, 20002, 20004}, nil)); recorder.Code != http.StatusInternalServerError {
			t.Fatalf("账户目录改成别的目录时认领应失败：%d %s", recorder.Code, recorder.Body.String())
		}
		replaceEnvLine(t, "AISTUDIO_AUTH_STATES", "auth")
		claimHTTP(t, env.handler, testClaim(1, all, []int{20001, 20002, 20004}, nil))
		claimHTTP(t, env.handler, testClaim(2, map[string]uint64{"a@example.com": 1, "b@example.com": 1}, []int{20001, 20002}, nil))
		drainPoolLogs(env.manager.proxyPool)
		messages := serviceLogMessages(env.manager.requests)
		templates := []string{
			"集群节点：等待主控分配", "集群：认领时移走不属于本机的账户", "集群节点：认领失败", "集群节点：已认领", "集群节点：已重新认领",
			"集群节点：运行中有不再分配给本机的账户", "集群端口归属变化",
		}
		assertClusterLinesDocumented(t, doc, messages, templates, env.root, env.cacheDir)
		pause := docLogPattern(docLogTemplate(t, doc, `IP 池固定端口暂停使用 \| 端口=<端口> \| 原因=端口不归本机`))
		paused := slices.IndexFunc(messages, func(message string) bool { return strings.Contains(message, "原因=端口不归本机（集群）") })
		if paused < 0 || !pause.MatchString(messages[paused]) {
			t.Fatalf("应写一行与文档一致的不归本机的暂停：%q", messages)
		}
	})

	// C1：认领对账（移走、补完与改名失败、丢弃、不认识的条目）、装配前的暂存与本机没有端口时拒绝申请，取自真实的场景；几种失败的收尾
	// 按源文件里的格式串填值对照
	t.Run("认领时的 C1 日志", func(t *testing.T) {
		kernel := newTestKernel(t)
		root := kernel.authRoot
		writeEnableTestAccount(t, root, "foreign@example.com", false)
		writeEnableTestAccount(t, root, "blocked@example.com", false)
		setEpochs(t, kernel, map[string]cluster.EpochEntry{
			"committed@example.com": {Epoch: 2, State: cluster.EpochActive}, "blocked@example.com": {Epoch: 1, State: cluster.EpochActive},
		})
		writeEnableTestAccount(t, kernel.incomingRoot(), clusterSlotName("committed@example.com", 2), false)
		writeEnableTestAccount(t, kernel.incomingRoot(), clusterSlotName("blocked@example.com", 1), false)
		writeEnableTestAccount(t, kernel.incomingRoot(), clusterSlotName("uncommitted@example.com", 5), false)
		writeClusterModeRaw(t, filepath.Join(kernel.incomingRoot(), "notes.txt"), []byte("x"))
		log, lines := collectLogs()
		if _, err := reconcileAssignment(kernel, nil, map[string]uint64{"committed@example.com": 2, "blocked@example.com": 1}, time.Now(), log); err != nil {
			t.Fatal(err)
		}
		writeEnableTestAccount(t, root, "late@example.com", false)
		if err := prepareAuthRoot(root, kernel, log); err != nil {
			t.Fatal(err)
		}
		messages := make([]string, 0, len(lines()))
		for _, line := range lines() {
			_, message, _ := strings.Cut(line, " ")
			messages = append(messages, message)
		}
		assertClusterLinesDocumented(t, doc, messages, []string{
			"集群：认领时移走不属于本机的账户", "集群：补完上次没做完的迁入 \\| 账户", "集群：补完上次没做完的迁入时改名失败",
			"集群：丢弃上次没提交的迁入 \\| 账户", "集群：迁入目录里有不认识的条目", "集群：账户目录未分配给本机",
		}, filepath.Dir(kernel.dir))

		pool := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), []int{}, 10, "a@example.com")
		pool.worker("a@example.com")
		refused := docLogPattern(docLogTemplate(t, doc, "IP 池固定分配没有本机可用的端口（集群），不分配"))
		if !slices.ContainsFunc(serviceLogMessages(pool.registry), refused.MatchString) {
			t.Fatalf("本机没有端口时拒绝申请的那一行应与文档一致：%q", serviceLogMessages(pool.registry))
		}

		for _, test := range []struct {
			file, prefix string
			values       []any
		}{
			{"cluster_accounts.go", "集群：认领时移走的账户目录收尾没有完成", []any{"x@example.com", "同步目录: input/output error"}},
			{"cluster_accounts.go", "集群：补完上次没做完的迁入，收尾没有完成", []any{"x@example.com", 3, "同步目录: input/output error"}},
			{"cluster_accounts.go", "集群：丢弃上次没提交的迁入失败", []any{"x@example.com", 3, "unlinkat auth/.incoming/x@example.com.3: read-only file system"}},
			{"cluster_entry_guard.go", "集群：暂存不归本机的账户目录失败", []any{"x@example.com", ".staging 不是目录"}},
			{"cluster_entry_guard.go", "集群：账户目录已暂存，收尾没有完成", []any{"x@example.com", "同步目录: input/output error"}},
		} {
			line := c1SourceLine(t, test.file, test.prefix, test.values...)
			pattern := docLogPattern(docLogTemplate(t, doc, test.prefix))
			if !pattern.MatchString(line) {
				t.Fatalf("%s 的 %q 与文档的模板 %s 不一致", test.file, line, pattern)
			}
		}
	})
}

// clusterDocCapturedPrefixes 为 docs/logging.md“多服务器”一节里没有文案函数的日志（C1 的认领对账、迁入、暂存与 IP 池端口归属的几行）：
// TestClusterLogLinesDocumented 的端到端场景（“认领”与“认领时的 C1 日志”）取真实写出的行或源文件里的格式串对照它们的模板
var clusterDocCapturedPrefixes = []string{
	"集群：认领时移走不属于本机的账户", "集群：认领时移走的账户目录收尾没有完成", "集群：补完上次没做完的迁入 \\| 账户",
	"集群：补完上次没做完的迁入时改名失败", "集群：补完上次没做完的迁入，收尾没有完成", "集群：丢弃上次没提交的迁入 \\| 账户",
	"集群：丢弃上次没提交的迁入失败", "集群：迁入目录里有不认识的条目", "集群：账户目录未分配给本机", "集群：暂存不归本机的账户目录失败",
	"集群：账户目录已暂存，收尾没有完成", "集群端口归属变化", `IP 池固定端口暂停使用 \| 端口=<端口> \| 原因=端口不归本机`,
	"IP 池固定分配没有本机可用的端口（集群），不分配",
}

// docSectionLogTemplates 返回 doc 里标题为 heading 的一节（到下一个同级标题为止）每一行日志表格的模板（与 docLogTemplate 取法相同）
func docSectionLogTemplates(doc, heading string) []string {
	var templates []string
	inside := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "## ") {
			inside = line == heading
			continue
		}
		if !inside || !strings.HasPrefix(line, "| `") {
			continue
		}
		rest := strings.TrimPrefix(line, "| `")
		if end := strings.Index(rest, "`"); end >= 0 {
			templates = append(templates, strings.ReplaceAll(rest[:end], `\|`, "|"))
		}
	}
	return templates
}

// c1SourceLine 从 C1 的源文件（internal/app 下）取出以 prefix 开头的日志格式串（Go 字符串字面量，带 | 分隔的字段），按 values 填值
func c1SourceLine(t *testing.T, file, prefix string, values ...any) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	literal := regexp.MustCompile(`"` + regexp.QuoteMeta(prefix) + ` \| [^"]*"`).Find(data)
	if literal == nil {
		t.Fatalf("%s 里没有以 %q 开头的日志格式串", file, prefix)
	}
	format, err := strconv.Unquote(string(literal))
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(format, values...)
	if strings.Contains(line, "%!") {
		t.Fatalf("格式串 %q 与取值 %v 对不上：%q", format, values, line)
	}
	return line
}

// assertClusterLinesDocumented 断言 messages 里以“集群”或“多服务器”开头的每一行都与文档里 templates 之一的模板一致、不带 roots 里的目录与
// 绝对路径，templates 每一种都至少有一行
func assertClusterLinesDocumented(t *testing.T, doc string, messages, templates []string, roots ...string) {
	t.Helper()
	patterns := make([]*regexp.Regexp, len(templates))
	for index, prefix := range templates {
		patterns[index] = docLogPattern(docLogTemplate(t, doc, prefix))
	}
	hit := make([]bool, len(templates))
	for _, message := range messages {
		if !strings.HasPrefix(message, "集群") && !strings.HasPrefix(message, "多服务器") {
			continue
		}
		matched := slices.IndexFunc(patterns, func(pattern *regexp.Regexp) bool { return pattern.MatchString(message) })
		if matched < 0 {
			t.Fatalf("日志 %q 与文档里的模板都不一致", message)
		}
		hit[matched] = true
		assertClusterLogPathless(t, message, roots...)
	}
	for index, prefix := range templates {
		if !hit[index] {
			t.Fatalf("应写出“%s”那一行：%q", prefix, messages)
		}
	}
}

package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
// 热切换与多服务器设置接口的 L20、L21、L23、L24、L27、L28、L30；节点的 L1～L5、L10～L14（含 L12 移不走的那一行）、L29 与节点目录建不出来
// 的那一行（认领接入时追加）
func TestClusterLogLinesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	for _, test := range []struct {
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
		{"多服务器设置已保存", []string{clusterLogSettingsSaved("off")}},
		{"集群主控：主控身份文件写入失败", []string{clusterLogStateWriteFailed("替换 state.json: rename runtime/cluster/.state.json.tmp-1 runtime/cluster/state.json: no space left on device")}},
		{"集群主控：新装配的生成服务没有接上入口守卫", []string{
			clusterLogGateMissing("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径"),
		}},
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
	} {
		pattern := docLogPattern(docLogTemplate(t, doc, test.prefix))
		for _, line := range test.lines {
			if !pattern.MatchString(line) {
				t.Fatalf("日志 %q 与文档的模板 %s 不一致", line, pattern)
			}
			assertClusterLogPathless(t, line)
		}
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
	// 权限修正提示）；.env 改为 node 再保存（L23）；改回 controller，用设置接口关闭（L27、L20）：写出的每一行多服务器日志都与文档里的
	// 某个模板一致、不带绝对路径，预期的几种都写了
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
		if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
			t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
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

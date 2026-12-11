package app

import (
	"context"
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
// 且不带绝对路径。只列已经会写出来的日志：集群模式关闭时启动的 L25；主控的 L15～L19、L22、L26、L31 与 C1 的权限修正提示（节点接入时追加）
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
}

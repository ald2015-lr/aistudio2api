package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
// 且不带绝对路径。只列已经会写出来的日志：集群模式关闭时启动的 L25（主控与节点接入时各自追加）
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
}

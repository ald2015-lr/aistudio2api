package app

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 节点（有 node.json 或 CLUSTER_MODE=node）：惰性启动（空账户目录、IP 池一个端口都没有、认证文件状态记录暂存）、启动闸门、公开 API 的 503、
// 节点上的限制（账户与由主控管理的配置）、清理与 L14 的限频。真实的管理器按金样的接线装配（prepareClusterStartup → newRuntimeManagerWith →
// startCluster，处理器为 serverHandler；Go 后端、账户全部手动停用，惰性实例本来也载入 0 个账户，不发上游请求）

// nodeTestAccounts 为节点测试的真实账户目录（auth 下，手动停用）
var nodeTestAccounts = []string{"a@example.com", "b@example.com", "c@example.com"}

// nodeTestOptions 为节点测试环境的设置
type nodeTestOptions struct {
	// mode 为 .env 的 CLUSTER_MODE（空为不写）；identity 为写有效的 node.json
	mode     string
	identity bool
	// autoStart 为 AUTO_START；listen 为 LISTEN_ADDR（空为默认）；pool 为 IP 池设置（nil 为默认的直连）
	autoStart bool
	listen    string
	pool      *config.ProxyPool
	// accounts 为 auth 下的账户（默认 nodeTestAccounts）
	accounts []string
	// authOverride 不为空时模拟命令行 --auth（本次启动的账户目录，.env 里仍为 auth）
	authOverride string
	// before 在写好 .env、账户与 node.json 之后、启动判定之前调用（dir 为 runtime/cluster，相对工作目录；cacheDir 为模型目录缓存）
	before func(t *testing.T, dir, cacheDir string)
	// envFile 不为 nil 时原样写成 .env（主控装机写的节点 .env），不按上面几项生成
	envFile []byte
}

// nodeTestEnv 为节点测试的运行环境
type nodeTestEnv struct {
	*clusterOffEnv
	node *clusterNodeRuntime
	// dir 为 runtime/cluster（相对工作目录），cacheDir 为模型目录缓存（绝对路径），root 为工作目录
	dir, cacheDir, root string
	loaded              config.Config
}

// newNodeTestEnv 切换到临时目录，写 .env、账户、手动停用记录与 node.json，经与 runCommand 相同的接线装配
func newNodeTestEnv(t *testing.T, options nodeTestOptions) *nodeTestEnv {
	t.Helper()
	for _, key := range clusterOffConfigKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	// 开发者 shell 里的 CAMOUFOX_PATH 不进节点认 Camoufox 进程的目录（clusterCamoufoxDirs）：调整优先级的协程只扫临时目录下的 runtime/camoufox
	t.Setenv("CAMOUFOX_PATH", "")
	root := t.TempDir()
	t.Chdir(root)
	useClusterGOOS(t, "linux")
	cacheDir := useTempCatalogCacheDir(t)
	isolateDisableNotes(t)
	accounts := options.accounts
	if accounts == nil {
		accounts = nodeTestAccounts
	}
	if err := os.MkdirAll("auth", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range accounts {
		writeClusterOffAccount(t, id)
	}
	writeBootDisableNotes(t, accounts)

	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = clusterOffAPIKey
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = options.autoStart
	cfg.Cluster.Mode = options.mode
	if options.listen != "" {
		cfg.ListenAddr = options.listen
	}
	if options.pool != nil {
		cfg.ProxyPool = *options.pool
	}
	if options.envFile != nil {
		if err := os.WriteFile(".env", options.envFile, 0o600); err != nil {
			t.Fatal(err)
		}
	} else if err := cfg.Save(".env"); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("runtime", "cluster")
	if options.identity {
		if err := cluster.WriteNodeIdentity(filepath.Join(dir, cluster.NodeIdentityFile), clusterModeTestIdentity()); err != nil {
			t.Fatal(err)
		}
	}
	if options.before != nil {
		options.before(t, dir, cacheDir)
	}
	var overrides dataConfigOverrides
	if options.authOverride != "" {
		override := options.authOverride
		overrides.authStates = &override
		loaded.AuthStates = override
	}

	startup, err := prepareClusterStartup(".env", loaded, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if startup.mode != clusterNode || startup.node == nil {
		t.Fatalf("应判定为节点：%+v", startup)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lifecycle, stop := context.WithCancel(ctx)
	manager, err := newRuntimeManagerWith(ctx, lifecycle, ".env", loaded, overrides, startup)
	if err != nil {
		stop()
		cancel()
		t.Fatal(err)
	}
	env := &nodeTestEnv{
		clusterOffEnv: &clusterOffEnv{t: t, manager: manager, stopping: make(chan struct{}), stop: stop},
		node:          startup.node, dir: dir, cacheDir: cacheDir, root: root, loaded: loaded,
	}
	manager.startCluster(lifecycle)
	env.handler = serverHandler(manager, loaded, clusterOffToken, env.stopping)
	t.Cleanup(func() {
		env.close()
		cancel()
	})
	return env
}

// countLogContaining 返回包含 fragment 的运行日志行数
func countLogContaining(requests *requestRegistry, fragment string) int {
	count := 0
	for _, message := range serviceLogMessages(requests) {
		if strings.Contains(message, fragment) {
			count++
		}
	}
	return count
}

// nodeTreeEntry 为文件树里的一项：相对路径、权限、内容与修改时刻（目录没有内容）
type nodeTreeEntry struct {
	path    string
	mode    fs.FileMode
	content string
	mtime   time.Time
}

// nodeTree 返回 root 下的文件树（skip 为真的相对路径跳过；不存在时为空）
func nodeTree(t *testing.T, root string, skip func(rel string) bool) []nodeTreeEntry {
	t.Helper()
	var entries []nodeTreeEntry
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if skip != nil && skip(rel) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		item := nodeTreeEntry{path: rel, mode: info.Mode(), mtime: info.ModTime()}
		if !entry.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			item.content = string(data)
		}
		entries = append(entries, item)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// catalogRecordFiles 只留模型目录缓存里的记录文件：跳过认证文件状态记录（auth-files.json 与暂存的 .cluster-hold）与打开缓存时建的
// 跨进程锁文件；目录（含 blobs/）只看其中的文件
func catalogRecordFiles(t *testing.T, cacheDir string) []nodeTreeEntry {
	t.Helper()
	var files []nodeTreeEntry
	for _, entry := range nodeTree(t, cacheDir, func(rel string) bool { return strings.HasPrefix(rel, authFileStampsName) || rel == ".lock" }) {
		if entry.mode.IsRegular() {
			files = append(files, entry)
		}
	}
	return files
}

// writeNodeCatalogFiles 在模型目录缓存里写几份进程级的记录：目录索引（本版本写的，带一个早于清理期限、不在惰性实例里的账户）、坏号记忆、
// Drive 状态与今日发送数。惰性实例（空账户池）不应改动其中任何一份
func writeNodeCatalogFiles(t *testing.T, cacheDir string) {
	t.Helper()
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := clusterOffFileTime.Add(-30 * 24 * time.Hour)
	files := map[string]any{
		"index.json": catalogIndex{
			Version: catalogCacheVersion, SavedAt: clusterOffFileTime, AuthRecords: authRequiredVersion,
			Accounts: map[string]catalogEntry{"a@example.com": {Tier: 1, At: old.Unix()}},
		},
		badAccountFileName: badAccountFile{
			Version: 1, SavedAt: clusterOffFileTime,
			Accounts: map[string]badAccountEntry{"b@example.com": {Success: clusterOffFileTime.Unix()}},
		},
		driveStateFileName: driveStateFile{
			Version: driveStateFileVersion, SavedAt: clusterOffFileTime,
			Accounts: map[string]driveStateEntry{"c@example.com": {State: "u", At: clusterOffFileTime.Unix(), Identity: "x"}},
		},
		quotaUsageFileName: quotaUsageFile{Version: quotaUsageFileVersion, DayKey: 1, Day: "2026-01-02", Accounts: map[string]uint32{"a@example.com": 3}},
	}
	for name, value := range files {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// nodeTestFixedTable 为 TestNodeInertBoot 预先写的固定分配表：a、b、c 在端口段 20001-20004 里的 20001-20003，d 在段外的 20009，
// 20004 停用（“换 IP”）
func nodeTestFixedTable() proxyPoolFixedRecord {
	at := clusterOffFileTime
	return proxyPoolFixedRecord{
		Version: proxyPoolFixedVersion, SavedAt: at, Since: at, PortStart: 20001, PortEnd: 20004,
		Accounts: map[string]proxyPoolFixedEntryRecord{
			"a@example.com": {Port: 20001, At: at, Source: fixedSourceBalance},
			"b@example.com": {Port: 20002, At: at, Source: fixedSourceBalance},
			"c@example.com": {Port: 20003, At: at, Source: fixedSourceBalance},
			"d@example.com": {Port: 20009, At: at, Source: fixedSourceBalance},
		},
		Excluded: map[string]time.Time{"20004": at},
	}
}

// writeNodeFixedTable 写 runtime/proxy-pool-fixed.json
func writeNodeFixedTable(t *testing.T, record proxyPoolFixedRecord) {
	t.Helper()
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("runtime", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("runtime", proxyPoolFixedFileName), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readNodeFixedTable 读回固定分配表（saved_at 去掉：prepareFixed 遇到段外的条目时每次都重写一遍表，只有写入时刻不同）
func readNodeFixedTable(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("runtime", proxyPoolFixedFileName))
	if err != nil {
		t.Fatal(err)
	}
	return clusterOffSavedAt.ReplaceAllString(string(data), "")
}

// drainPoolLogs 让 IP 池写盘，并把还排着的固定分配日志写出
func drainPoolLogs(pool *proxyPool) {
	pool.flush()
	pool.mu.Lock()
	logs := pool.takeFixedLogsLocked()
	pool.mu.Unlock()
	pool.emit(logs)
}

// nodePauseLines 匹配固定端口暂停、恢复与集群端口归属变化的日志
var nodePauseLines = regexp.MustCompile(`暂停使用|恢复使用|集群端口归属变化`)

// TestNodeInertBoot 可认领的节点（有效的 node.json、CLUSTER_MODE=node、AUTO_START=true，auth 下 4 个真实账户，静态固定分配 20001-20004 的
// 固定表里 a、b、c 在 20001-20003、d 在段外的 20009、20004 停用，模型目录缓存里有几份进程级记录）：惰性实例只装配空账户目录——
// “运行时装配 | 1/3”一次、“2/3 | WAA 后端=go | 账户=0”，之后 L1；没有自动启动、没有“没有可用账户”，初始实例不记下；IP 池开着集群约束、
// 一个端口都没有；固定表除写入时刻外不变（d 没有挪进段内）；没有暂停、恢复与归属变化的日志；模型目录缓存里除认证文件状态记录外的文件
// （名字、内容、修改时刻）与真实的账户目录都不变。关闭惰性实例之后同样
func TestNodeInertBoot(t *testing.T) {
	var fixedBefore string
	var cacheBefore, authBefore []nodeTreeEntry
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, autoStart: true,
		accounts: append(slices.Clone(nodeTestAccounts), "d@example.com"),
		pool:     &config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20004, Fixed: true},
		before: func(t *testing.T, dir, cacheDir string) {
			writeNodeFixedTable(t, nodeTestFixedTable())
			fixedBefore = readNodeFixedTable(t)
			writeNodeCatalogFiles(t, cacheDir)
			cacheBefore = catalogRecordFiles(t, cacheDir)
			authBefore = nodeTree(t, "auth", nil)
		},
	})
	check := func(stage string) {
		t.Helper()
		drainPoolLogs(env.manager.proxyPool)
		messages := serviceLogMessages(env.manager.requests)
		if got := countLogContaining(env.manager.requests, "运行时装配 | 1/3"); got != 1 {
			t.Fatalf("%s：应只装配一次，实际 %d 次：%q", stage, got, messages)
		}
		inertAt := slices.Index(messages, "运行时装配 | 2/3 | WAA 后端=go | 账户=0")
		waitingAt := slices.Index(messages, clusterLogNodeWaiting("n-0a1b"))
		if inertAt < 0 || waitingAt < inertAt {
			t.Fatalf("%s：应先装配空账户目录、再写 L1（%d/%d）：%q", stage, inertAt, waitingAt, messages)
		}
		for _, fragment := range []string{"自动启动", "没有可用账户"} {
			if countLogContaining(env.manager.requests, fragment) != 0 {
				t.Fatalf("%s：不应有“%s”：%q", stage, fragment, messages)
			}
		}
		for _, message := range messages {
			if nodePauseLines.MatchString(message) {
				t.Fatalf("%s：惰性实例不应写暂停、恢复或归属变化：%q", stage, message)
			}
		}
		if got := readNodeFixedTable(t); got != fixedBefore {
			t.Fatalf("%s：固定表不应改变（d 不挪进段内）：\n%s\n期望\n%s", stage, got, fixedBefore)
		}
		if got := catalogRecordFiles(t, env.cacheDir); !slices.Equal(got, cacheBefore) {
			t.Fatalf("%s：模型目录缓存里的进程级记录不应改变：\n%+v\n期望\n%+v", stage, got, cacheBefore)
		}
		if got := nodeTree(t, "auth", nil); !slices.Equal(got, authBefore) {
			t.Fatalf("%s：真实的账户目录不应改变", stage)
		}
	}
	check("装配之后")
	env.manager.mu.Lock()
	boot := env.manager.boot
	env.manager.mu.Unlock()
	if boot != nil || autoStartAtBoot(env.loaded, env.manager) {
		t.Fatalf("节点不记下初始实例、进程启动时不自动启动：boot=%v", boot)
	}
	env.manager.proxyPool.mu.Lock()
	clusterOn := env.manager.proxyPool.cluster != nil && len(env.manager.proxyPool.cluster.owned) == 0
	env.manager.proxyPool.mu.Unlock()
	if !clusterOn {
		t.Fatal("IP 池应开着集群约束、本机一个端口都没有")
	}
	if got := env.manager.generation().config.AuthStates; got != env.node.emptyAuth || env.manager.activeManagement.AuthStates != "auth" {
		t.Fatalf("惰性实例的账户目录 = %q，管理配置 = %q", got, env.manager.activeManagement.AuthStates)
	}
	env.close()
	check("关闭之后")
}

// TestNodeInertBootEmptyFixedTable 没有固定表的节点（新节点）：惰性实例的 prepareFixed 走首次迁移、参与 0 个账户——写一行 F1（账户=0），
// 记下开启时刻，写出没有条目的固定表；没有暂停与恢复的日志（D8：保持现在的行为）
func TestNodeInertBootEmptyFixedTable(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true,
		pool: &config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20004, Fixed: true},
	})
	drainPoolLogs(env.manager.proxyPool)
	pattern := regexp.MustCompile(`^IP 池固定分配已开启 \| 端口=20001-20004（参与 0 个） \| 账户=0 \| `)
	matched := 0
	for _, message := range serviceLogMessages(env.manager.requests) {
		if pattern.MatchString(message) {
			matched++
		}
		if nodePauseLines.MatchString(message) {
			t.Fatalf("不应有暂停或恢复：%q", message)
		}
	}
	if matched != 1 {
		t.Fatalf("应有一行 F1（账户=0）：%q", serviceLogMessages(env.manager.requests))
	}
	env.manager.proxyPool.mu.Lock()
	since := env.manager.proxyPool.fixed.since
	env.manager.proxyPool.mu.Unlock()
	var record proxyPoolFixedRecord
	data, err := os.ReadFile(filepath.Join("runtime", proxyPoolFixedFileName))
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err != nil || since.IsZero() || record.Since.IsZero() || len(record.Accounts) != 0 {
		t.Fatalf("应记下开启时刻、写出没有条目的固定表：since=%v %+v %v", since, record, err)
	}
}

// writeNodeProxyPoolRecord 写 runtime/proxy-pool.json：endpoint_key 为 key，a@example.com 的端口偏好（20002）与 b@example.com 的动态
// 会话（abc1，第 2 代）都是 40 天前用过的（超过修剪期限）
func writeNodeProxyPoolRecord(t *testing.T, key string) {
	t.Helper()
	old := time.Now().Add(-40 * 24 * time.Hour).UTC()
	record := proxyPoolRecord{
		Version: proxyPoolFileVersion, SavedAt: old,
		Static: proxyPoolStaticRecord{
			EndpointKey: key, Accounts: map[string]proxyPoolAffinityRecord{"a@example.com": {Port: 20002, At: old}},
		},
		Dynamic: proxyPoolDynamicRecord{Accounts: map[string]proxyPoolSessionRecord{
			"b@example.com": {Base: "abc1", Generation: 2, UsedAt: old},
		}},
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("runtime", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("runtime", proxyPoolFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestNodeInertBootKeepsProxyPoolRecords 节点的惰性实例（空账户池）不按账户池修剪 IP 池记录：停服期间换了代理商（endpoint_key 不同，
// 启动时清掉端口记录、记录要重写）时，真实账户目录里 30 天以上没用过的账户的端口偏好（a@example.com）与动态会话（b@example.com）在内存
// 与 runtime/proxy-pool.json 里都留着（认领之后的真实实例还要用）；关闭惰性实例之后同样
func TestNodeInertBootKeepsProxyPoolRecords(t *testing.T) {
	pool := config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20004}
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, pool: &pool,
		before: func(t *testing.T, _, _ string) { writeNodeProxyPoolRecord(t, "old-provider-key") },
	})
	check := func(stage string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("runtime", proxyPoolFileName))
		var record proxyPoolRecord
		if err == nil {
			err = json.Unmarshal(data, &record)
		}
		if err != nil {
			t.Fatal(err)
		}
		if record.Static.EndpointKey == "old-provider-key" {
			t.Fatalf("%s：测试前提：记录应已按新的代理商重写：%s", stage, data)
		}
		if record.Static.Accounts["a@example.com"].Port != 20002 || record.Dynamic.Accounts["b@example.com"].Base != "abc1" {
			t.Fatalf("%s：真实账户的端口偏好与会话不应被修剪：%s", stage, data)
		}
	}
	env.manager.proxyPool.flush()
	env.manager.proxyPool.mu.Lock()
	_, affinity := env.manager.proxyPool.affinity["a@example.com"]
	_, session := env.manager.proxyPool.sessions["b@example.com"]
	env.manager.proxyPool.mu.Unlock()
	if !affinity || !session {
		t.Fatalf("内存里的端口偏好与会话不应被修剪：%t %t", affinity, session)
	}
	check("写盘之后")
	env.close()
	check("关闭之后")
}

// TestProxyPoolSaveClusterEmptyPool 写 IP 池记录时的修剪（不在账户池里、30 天没用过的账户记录）：集群约束开着、账户池是空的（节点的
// 惰性实例）时不修剪；集群约束开着而账户池有账户（认领之后）时照常修剪；集群模式关闭（pool.cluster 为 nil）时空账户池同样修剪（与原来相同）
func TestProxyPoolSaveClusterEmptyPool(t *testing.T) {
	for _, row := range []struct {
		name    string
		cluster []int // nil 为集群模式关闭
		owner   []string
		kept    bool
	}{
		{"集群模式关闭、空账户池", nil, nil, false},
		{"节点惰性实例（空账户池）", []int{}, nil, true},
		{"节点有账户", []int{10001}, []string{"kept@example.com"}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			clock := newProxyPoolTestClock()
			path := filepath.Join(t.TempDir(), proxyPoolFileName)
			pool, _ := newTestProxyPool(t, clock, path, "")
			if row.cluster != nil {
				pool.setClusterPorts(row.cluster)
			}
			pool.configure(staticProxyPool(10001, 10010), "", 5)
			pool.attach(newFakeProxyOwner(row.owner...))
			old := clock.Now().Add(-40 * 24 * time.Hour)
			pool.mu.Lock()
			pool.affinity["old@example.com"] = proxyPoolAffinity{port: 10003, at: old}
			pool.sessions["old@example.com"] = &proxyPoolSession{base: "abc1", generation: 2, usedAt: old}
			pool.markDirtyLocked()
			pool.mu.Unlock()
			pool.flush()
			pool.mu.Lock()
			_, affinity := pool.affinity["old@example.com"]
			_, session := pool.sessions["old@example.com"]
			pool.mu.Unlock()
			var record proxyPoolRecord
			data, err := os.ReadFile(path)
			if err == nil {
				err = json.Unmarshal(data, &record)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, diskAffinity := record.Static.Accounts["old@example.com"]
			_, diskSession := record.Dynamic.Accounts["old@example.com"]
			if affinity != row.kept || session != row.kept || diskAffinity != row.kept || diskSession != row.kept {
				t.Fatalf("留着 = 内存 %t/%t、文件 %t/%t，应为 %t", affinity, session, diskAffinity, diskSession, row.kept)
			}
		})
	}
}

// TestNodeStartGate 可认领的节点认领之前：管理页启动（StartService）与 AUTO_START 的自动启动（autoStartService）都回 409 cluster_unclaimed，
// 不设置“期望运行”（监督器只看它，不会每隔几秒重试）；管理接口同样 409，生成服务保持 STOPPED
func TestNodeStartGate(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, autoStart: true})
	ctx := context.Background()
	for name, start := range map[string]func() error{
		"StartService":     func() error { _, err := env.manager.StartService(ctx); return err },
		"autoStartService": func() error { _, err := env.manager.autoStartService(ctx); return err },
	} {
		err := start()
		var operation *adminOperationError
		if !errors.As(err, &operation) || operation.status != http.StatusConflict || operation.code != "cluster_unclaimed" ||
			operation.message != "集群节点：等待主控分配，认领之后按 AUTO_START 启动" {
			t.Fatalf("%s：%v", name, err)
		}
		if env.manager.intent.running.Load() {
			t.Fatalf("%s：被拒绝的启动不应设置“期望运行”", name)
		}
	}
	recorder := switchDo(t, env.handler, http.MethodPost, "/api/control/start", "")
	assertClusterAdminError(t, recorder, http.StatusConflict, "cluster_unclaimed", "集群节点：等待主控分配，认领之后按 AUTO_START 启动")
	if env.manager.intent.running.Load() || env.manager.serviceState() != "STOPPED" {
		t.Fatalf("生成服务应保持 STOPPED、不期望运行：%s", env.manager.serviceState())
	}
}

// TestNodeStartGatePermanent 永久惰性的节点（身份存在而模式不是 node、缺少身份、身份文件无效、epoch 表读不出来）：启动回 409
// cluster_node_inert，文案带原因的中文名；公开 API 的判定为 inert
func TestNodeStartGatePermanent(t *testing.T) {
	useClusterGOOS(t, "linux")
	useTempCatalogCacheDir(t)
	for _, row := range []struct {
		name, node, mode, inert, label string
		before                         func(t *testing.T, dir string)
	}{
		{"身份存在而模式不是 node", "valid", "off", clusterInertModeMismatch, "节点身份存在但模式不是 node", nil},
		{"缺少身份", "absent", "node", clusterInertIdentityMissing, "缺少节点身份", nil},
		{"身份文件无效", "json", "node", clusterInertIdentityInvalid, "节点身份文件无效", nil},
		{"epoch 表读不出来", "valid", "node", clusterInertEpochsInvalid, "epoch 表读不出来", func(t *testing.T, dir string) {
			writeClusterModeRaw(t, filepath.Join(dir, clusterEpochsFile), []byte("{"))
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "runtime", "cluster")
			authRoot := filepath.Join(root, "auth")
			if err := os.Mkdir(authRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			writeClusterModeNodeFile(t, dir, row.node)
			if row.before != nil {
				row.before(t, dir)
			}
			startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, row.mode, authRoot), time.Now)
			if err != nil || startup.node == nil || startup.node.inert != row.inert {
				t.Fatalf("startup = %+v, %v", startup, err)
			}
			manager := &runtimeManager{cluster: startup.runtime(), intent: &serviceIntent{}}
			_, err = manager.StartService(context.Background())
			var operation *adminOperationError
			if !errors.As(err, &operation) || operation.status != http.StatusConflict || operation.code != "cluster_node_inert" ||
				operation.message != "集群节点：节点保持惰性，不会启动生成服务 | 原因="+row.label {
				t.Fatalf("启动：%v", err)
			}
			if manager.intent.running.Load() {
				t.Fatal("被拒绝的启动不应设置“期望运行”")
			}
			if unavailable := manager.clusterPublicUnavailable(); unavailable == nil || unavailable() != clusterRetryableInert {
				t.Fatal("永久惰性的节点：公开 API 的判定应为 inert")
			}
			if row.inert == clusterInertEpochsInvalid {
				want := clusterLogNodeEpochsInvalid("解析 epochs.json: unexpected end of JSON input")
				if !slices.Contains(startup.warnings, want) {
					t.Fatalf("应有 L5：%q", startup.warnings)
				}
			}
		})
	}
}

// TestInertNodeConfigNotRestartRequired 惰性实例按 empty-auth 装配：管理页读设置（GET /api/config）显示 .env 里的账户目录（auth），
// 不提示需要重启生成服务（账户目录的比较叠加了惰性实例的覆盖）
func TestInertNodeConfigNotRestartRequired(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	recorder := switchDo(t, env.handler, http.MethodGet, "/api/config", "")
	var value api.RuntimeConfig
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("%d %s %v", recorder.Code, recorder.Body.String(), err)
	}
	if value.ServiceRestartRequired || value.AuthStates != "auth" {
		t.Fatalf("service_restart_required=%t auth_states=%q", value.ServiceRestartRequired, value.AuthStates)
	}
}

// TestInertNodeHotConfigApplies 节点上保存其他设置照常热更新（常驻 Worker 数改了：一行“配置已热更新”，惰性实例的配置跟着改），.env 里的
// CLUSTER_MODE=node 保留
func TestInertNodeHotConfigApplies(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	want := env.manager.generation().config.WarmWorkerLimit + 1
	saveConfig(t, env.handler, func(value map[string]any) {
		value["warm_worker_limit"] = want
		value["max_active_workers"] = want + 5
	})
	if got := countLogContaining(env.manager.requests, "配置已热更新"); got != 1 {
		t.Fatalf("应有一行“配置已热更新”，实际 %d：%q", got, serviceLogMessages(env.manager.requests))
	}
	if got := env.manager.generation().config.WarmWorkerLimit; got != want {
		t.Fatalf("惰性实例的常驻 Worker 数 = %d，应为 %d", got, want)
	}
	if !strings.Contains(readEnvText(t), "\nCLUSTER_MODE=node\n") || env.manager.cluster.currentMode() != clusterNode {
		t.Fatalf(".env 应保留 CLUSTER_MODE=node：\n%s", readEnvText(t))
	}
}

// TestNodeRejectsManagedKeys 节点上的管理页保存不能改监听地址、公开 API 密钥与账户目录（409 cluster_node_key_managed，.env 不变）；这三项
// 不变、改了其他设置时照常保存。比较按 .env 读出的值（GET /api/config 显示的），命令行 --auth 覆盖了账户目录时同样按 .env 比较
func TestNodeRejectsManagedKeys(t *testing.T) {
	const message = "集群节点：监听地址、公开 API 密钥与账户目录由主控管理，不能在节点上修改"
	for _, override := range []string{"", "other-auth"} {
		t.Run("--auth="+override, func(t *testing.T) {
			env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, authOverride: override})
			before := readEnvText(t)
			rows := map[string]func(map[string]any){
				"监听地址":      func(value map[string]any) { value["listen_addr"] = "127.0.0.1:2049" },
				"公开 API 密钥": func(value map[string]any) { value["proxy_api_key"] = "another-key" },
				"账户目录":      func(value map[string]any) { value["auth_states"] = "auth-other" },
			}
			if override != "" {
				rows["账户目录改成 --auth 的值"] = func(value map[string]any) { value["auth_states"] = override }
			}
			for name, mutate := range rows {
				recorder := switchDo(t, env.handler, http.MethodPut, "/api/config", currentConfigBody(t, env.handler, mutate))
				assertClusterAdminError(t, recorder, http.StatusConflict, "cluster_node_key_managed", message)
				if readEnvText(t) != before {
					t.Fatalf("%s：拒绝时 .env 不应改变", name)
				}
			}
			saveConfig(t, env.handler, func(value map[string]any) { value["request_timeout"] = "7m" })
			if after := readEnvText(t); after == before || !strings.Contains(after, "\nREQUEST_TIMEOUT=7m0s\n") ||
				!slices.Contains(strings.Split(after, "\n"), "AISTUDIO_AUTH_STATES=auth") {
				t.Fatalf("由主控管理的三项不变时应照常保存：\n%s", after)
			}
		})
	}
}

// TestNodeRejectsAccountChanges 节点上添加、Chrome 导入、删除与批量删除账户都回 409 cluster_node_managed（账户由主控分配）；修改账户不受
// 这条限制（惰性实例里没有这个账户，按原来的错误返回）
func TestNodeRejectsAccountChanges(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"添加":   func() error { _, err := env.manager.CreateAccount(ctx, api.AccountCreateInput{}); return err },
		"导入":   func() error { _, err := env.manager.ImportChromeAccounts(ctx, api.ChromeImportInput{}); return err },
		"删除":   func() error { return env.manager.DeleteAccount(ctx, "a@example.com") },
		"批量删除": func() error { _, err := env.manager.DeleteAccounts(ctx, api.BulkDeleteInput{}); return err },
	} {
		if code := adminErrorCode(call()); code != "cluster_node_managed" {
			t.Fatalf("%s：错误代码 = %q", name, code)
		}
	}
	recorder := switchDo(t, env.handler, http.MethodDelete, "/api/accounts/a@example.com", "")
	assertClusterAdminError(t, recorder, http.StatusConflict, "cluster_node_managed", "集群节点：账户由主控管理，不能在节点上添加、导入或删除")
	if _, err := env.manager.UpdateAccount(ctx, "a@example.com", api.AccountInput{}); err == nil || adminErrorCode(err) == "cluster_node_managed" {
		t.Fatalf("修改账户不应按节点拒绝：%v", err)
	}
	if _, err := os.Stat(filepath.Join("auth", "a@example.com", "account.json")); err != nil {
		t.Fatalf("真实的账户目录不应改变：%v", err)
	}
}

// TestAuthFileHold 节点启动时暂存认证文件状态记录（D7）：auth-files.json 与 auth-files.json.cluster-hold 两个都在时暂存换成 auth-files.json
// 的内容（它比暂存的新）、auth-files.json 不再在；只有前者时改名为暂存；只有暂存时保留；都没有时什么也不做；改名失败（暂存的位置是目录）时
// 返回 L29，进程照常。真实的节点启动之后惰性实例关闭时不写 auth-files.json（编号已过时，只删除），暂存原样留着
func TestAuthFileHold(t *testing.T) {
	const liveContent, holdContent = `{"version":1,"accounts":{"live":{}}}`, `{"version":1,"accounts":{"hold":{}}}`
	for _, row := range []struct {
		name       string
		live, hold bool
		wantHold   string // 之后暂存的内容（空为没有）
	}{
		{"两个都在", true, true, liveContent},
		{"只有记录", true, false, liveContent},
		{"只有暂存", false, true, holdContent},
		{"都没有", false, false, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			cacheDir := useTempCatalogCacheDir(t)
			if err := os.MkdirAll(cacheDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if row.live {
				writeClusterModeRaw(t, authFileStampsPath(), []byte(liveContent))
			}
			if row.hold {
				writeClusterModeRaw(t, authFileStampsHoldPath(), []byte(holdContent))
			}
			if warning := holdAuthFileStamps(); warning != "" {
				t.Fatalf("不应有提示：%q", warning)
			}
			if _, err := os.Lstat(authFileStampsPath()); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("auth-files.json 应不在：%v", err)
			}
			data, err := os.ReadFile(authFileStampsHoldPath())
			if row.wantHold == "" {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("不应有暂存：%v", err)
				}
				return
			}
			if err != nil || string(data) != row.wantHold {
				t.Fatalf("暂存 = %q（%v），应为 %q", data, err, row.wantHold)
			}
		})
	}
	t.Run("改名失败", func(t *testing.T) {
		cacheDir := useTempCatalogCacheDir(t)
		if err := os.MkdirAll(filepath.Join(authFileStampsHoldPath(), "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeClusterModeRaw(t, authFileStampsPath(), []byte(liveContent))
		warning := holdAuthFileStamps()
		pattern := regexp.MustCompile(`^集群节点：认证文件状态记录暂存失败，这次启动不对照停服期间重新上传的认证文件 \| 错误=rename model-catalogs/auth-files\.json model-catalogs/auth-files\.json\.cluster-hold: .+$`)
		if !pattern.MatchString(warning) {
			t.Fatalf("应返回 L29：%q", warning)
		}
		assertClusterLogPathless(t, warning, cacheDir)
		if data, err := os.ReadFile(authFileStampsPath()); err != nil || string(data) != liveContent {
			t.Fatalf("改名失败时 auth-files.json 原样留着：%q %v", data, err)
		}
	})
	t.Run("惰性实例关闭不写记录", func(t *testing.T) {
		env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, before: func(t *testing.T, _, cacheDir string) {
			if err := os.MkdirAll(cacheDir, 0o700); err != nil {
				t.Fatal(err)
			}
			writeClusterModeRaw(t, authFileStampsPath(), []byte(liveContent))
		}})
		if _, err := os.Lstat(authFileStampsPath()); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("惰性实例运行时 auth-files.json 应已暂存：%v", err)
		}
		env.close()
		if _, err := os.Lstat(authFileStampsPath()); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("惰性实例关闭时不应写 auth-files.json：%v", err)
		}
		if data, err := os.ReadFile(authFileStampsHoldPath()); err != nil || string(data) != liveContent {
			t.Fatalf("暂存应原样留着：%q %v", data, err)
		}
	})
}

// TestSweepEmptyAuth 惰性账户目录（runtime/cluster/empty-auth）里有账户目录时启动移进 runtime/cluster/stale/<名字>.0（L12），点开头的
// 条目不动，惰性实例载入 0 个账户
func TestSweepEmptyAuth(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, before: func(t *testing.T, dir, _ string) {
		emptyAuth := filepath.Join(dir, clusterEmptyAuthDir)
		if err := os.MkdirAll(emptyAuth, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join("auth", "c@example.com"), filepath.Join(emptyAuth, "x@example.com")); err != nil {
			t.Fatal(err)
		}
		writeClusterModeRaw(t, filepath.Join(emptyAuth, ".keep"), []byte("dot"))
	}})
	if got := serviceLogMessages(env.manager.requests); !slices.Contains(got, clusterLogNodeSwept("x@example.com")) ||
		!slices.Contains(got, "运行时装配 | 2/3 | WAA 后端=go | 账户=0") {
		t.Fatalf("应写 L12、惰性实例载入 0 个账户：%q", got)
	}
	if _, err := os.Stat(filepath.Join(env.dir, clusterStaleDir, "x@example.com.0", "account.json")); err != nil {
		t.Fatalf("账户目录应移到 stale/x@example.com.0：%v", err)
	}
	if _, err := os.Stat(filepath.Join(env.node.emptyAuth, "x@example.com")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("惰性账户目录里不应再有账户目录：%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(env.node.emptyAuth, ".keep")); err != nil || string(data) != "dot" {
		t.Fatalf("点开头的条目不动：%q %v", data, err)
	}
}

// TestPermanentInertNodeHoldsAndSweeps 永久惰性的节点（模式不是 node、缺少身份）启动时同样暂存认证文件状态记录、清扫惰性账户目录（§5 的
// 第 2、3 步对所有节点状态都做）：auth-files.json 改名为暂存（改好 CLUSTER_MODE、之后认领时还要用这份记录），empty-auth 里的账户目录移进
// stale/<名字>.0（L12），惰性实例载入 0 个账户；关闭惰性实例之后暂存原样、不写 auth-files.json
func TestPermanentInertNodeHoldsAndSweeps(t *testing.T) {
	const liveContent = `{"version":1,"accounts":{"live":{}}}`
	for _, row := range []struct {
		name  string
		mode  string
		ident bool
		inert string
	}{
		{"模式不是 node", config.ClusterModeOff, true, clusterInertModeMismatch},
		{"缺少身份", config.ClusterModeNode, false, clusterInertIdentityMissing},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := newNodeTestEnv(t, nodeTestOptions{mode: row.mode, identity: row.ident, before: func(t *testing.T, dir, cacheDir string) {
				if err := os.MkdirAll(cacheDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeClusterModeRaw(t, authFileStampsPath(), []byte(liveContent))
				emptyAuth := filepath.Join(dir, clusterEmptyAuthDir)
				if err := os.MkdirAll(emptyAuth, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join("auth", "c@example.com"), filepath.Join(emptyAuth, "x@example.com")); err != nil {
					t.Fatal(err)
				}
			}})
			if env.node.inert != row.inert || env.node.kernel != nil {
				t.Fatalf("测试前提：永久惰性（%s），实际 %s，kernel=%v", row.inert, env.node.inert, env.node.kernel)
			}
			if got := serviceLogMessages(env.manager.requests); !slices.Contains(got, clusterLogNodeSwept("x@example.com")) ||
				!slices.Contains(got, "运行时装配 | 2/3 | WAA 后端=go | 账户=0") {
				t.Fatalf("应写 L12、惰性实例载入 0 个账户：%q", got)
			}
			if _, err := os.Stat(filepath.Join(env.dir, clusterStaleDir, "x@example.com.0", "account.json")); err != nil {
				t.Fatalf("账户目录应移到 stale/x@example.com.0：%v", err)
			}
			check := func(stage string) {
				t.Helper()
				if _, err := os.Lstat(authFileStampsPath()); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s：auth-files.json 应已暂存：%v", stage, err)
				}
				if data, err := os.ReadFile(authFileStampsHoldPath()); err != nil || string(data) != liveContent {
					t.Fatalf("%s：暂存应为原来的记录：%q %v", stage, data, err)
				}
			}
			check("启动之后")
			env.close()
			check("关闭之后")
		})
	}
}

// TestNodeEmptyAuthUncreatable empty-auth 的位置是一个普通文件（建不出惰性账户目录，runtime/cluster 照常）：启动时写一行“节点目录建不出来”
// （不带绝对路径），不清扫、不动那个文件，照常以可认领的节点启动（打开内核、写 L1）
func TestNodeEmptyAuthUncreatable(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, before: func(t *testing.T, dir, _ string) {
		writeClusterModeRaw(t, filepath.Join(dir, clusterEmptyAuthDir), []byte("file"))
	}})
	messages := serviceLogMessages(env.manager.requests)
	want := "集群节点：节点目录建不出来，这次启动不清扫惰性账户目录 | 目录=empty-auth | 错误=empty-auth 不是目录"
	if !slices.Contains(messages, want) || !slices.Contains(messages, clusterLogNodeWaiting("n-0a1b")) {
		t.Fatalf("应写“节点目录建不出来”与 L1：%q", messages)
	}
	for _, message := range messages {
		assertClusterLogPathless(t, message, env.root)
	}
	if env.node.inert != clusterInertUnclaimed || env.node.kernel == nil {
		t.Fatalf("仍是可认领的节点：%s kernel=%v", env.node.inert, env.node.kernel)
	}
	if data, err := os.ReadFile(filepath.Join(env.dir, clusterEmptyAuthDir)); err != nil || string(data) != "file" {
		t.Fatalf("占着位置的文件不动：%q %v", data, err)
	}
}

// TestNodePruneLoop 节点的清理（synctest，节点、计数与协程的 ctx 都在气泡里建）：启动时清理一次；过 24 小时再一次（失败时写 L13）；
// ctx 结束后协程退出，不再清理
func TestNodePruneLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		var logged []string
		node := &clusterNodeRuntime{
			now: time.Now,
			prune: func(time.Time) error {
				mu.Lock()
				defer mu.Unlock()
				calls++
				if calls == 2 {
					return errors.New("删除 runtime/cluster/stale/x@example.com.0: permission denied")
				}
				return nil
			},
			log: func(level, message string) {
				mu.Lock()
				defer mu.Unlock()
				logged = append(logged, level+" "+message)
			},
		}
		count := func() int {
			mu.Lock()
			defer mu.Unlock()
			return calls
		}
		ctx, cancel := context.WithCancel(context.Background())
		node.startPruning(ctx)
		if count() != 1 {
			t.Fatalf("启动时应清理一次，实际 %d", count())
		}
		time.Sleep(clusterPruneInterval - time.Second)
		synctest.Wait()
		if count() != 1 {
			t.Fatalf("不到 24 小时不应再清理，实际 %d", count())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		mu.Lock()
		gotLogs := slices.Clone(logged)
		mu.Unlock()
		if count() != 2 || !slices.Equal(gotLogs, []string{"WARN " + clusterLogNodePruneFailed("删除 runtime/cluster/stale/x@example.com.0: permission denied")}) {
			t.Fatalf("24 小时后应再清理一次（失败写 L13）：%d %q", count(), gotLogs)
		}
		cancel()
		synctest.Wait()
		time.Sleep(3 * clusterPruneInterval)
		synctest.Wait()
		if count() != 2 {
			t.Fatalf("ctx 结束后不应再清理，实际 %d", count())
		}
	})
}

// TestNodeNonLoopbackWarn 节点启动（只调 startCluster，不监听）：管理监听不在回环地址时写 L10，回环地址（含 localhost 与 IPv6）不写
func TestNodeNonLoopbackWarn(t *testing.T) {
	for address, want := range map[string]bool{
		"0.0.0.0:2048": true, "[::]:2048": true, "127.0.0.1:2048": false, "localhost:2048": false, "[::1]:2048": false,
	} {
		ctx, cancel := context.WithCancel(context.Background())
		node := &clusterNodeRuntime{inert: clusterInertModeMismatch, now: time.Now}
		manager := &runtimeManager{
			requests: newRequestRegistry(ctx), activeManagement: config.Config{ListenAddr: address},
			cluster: clusterStartup{mode: clusterNode, node: node}.runtime(),
		}
		manager.cluster.attachManager(manager)
		manager.startCluster(ctx)
		messages := serviceLogMessages(manager.requests)
		cancel()
		if got := slices.Contains(messages, clusterLogNodeListenNotLoopback(address)); got != want || len(messages) != map[bool]int{true: 1}[want] {
			t.Fatalf("%s：日志 = %q", address, messages)
		}
	}
}

// TestNodeSummary 节点的服务器页摘要（GET /api/cluster/summary）：可认领、模式不是 node、缺少身份三种的 JSON（身份缺失时节点 ID 与主控 ID
// 为空）；不带令牌；节点没有多服务器设置接口（404，与没有注册的路径相同）
func TestNodeSummary(t *testing.T) {
	identity := clusterModeTestIdentity()
	for _, row := range []struct {
		name     string
		options  nodeTestOptions
		expected string
	}{
		{"可认领", nodeTestOptions{mode: config.ClusterModeNode, identity: true},
			`{"mode":"node","node_id":"n-0a1b","controller_id":"` + identity.ControllerID + `","claimed":false,"inert_reason":"unclaimed"}`},
		{"模式不是 node", nodeTestOptions{mode: config.ClusterModeOff, identity: true},
			`{"mode":"node","node_id":"n-0a1b","controller_id":"` + identity.ControllerID + `","claimed":false,"inert_reason":"mode_mismatch"}`},
		{"缺少身份", nodeTestOptions{mode: config.ClusterModeNode},
			`{"mode":"node","node_id":"","controller_id":"","claimed":false,"inert_reason":"identity_missing"}`},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := newNodeTestEnv(t, row.options)
			recorder := switchDo(t, env.handler, http.MethodGet, "/api/cluster/summary", "")
			if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != row.expected {
				t.Fatalf("%d %s\n期望 %s", recorder.Code, recorder.Body.String(), row.expected)
			}
			if strings.Contains(recorder.Body.String(), identity.NodeToken) {
				t.Fatal("摘要带了节点令牌")
			}
			unregistered := switchDo(t, env.handler, http.MethodGet, "/api/cluster-unregistered", "")
			settings := switchDo(t, env.handler, http.MethodGet, "/api/cluster/settings", "")
			if settings.Code != http.StatusNotFound || settings.Body.String() != unregistered.Body.String() {
				t.Fatalf("节点没有设置接口：%d %s", settings.Code, settings.Body.String())
			}
		})
	}
}

// TestNodePublic503Wired 节点的公开 API 经生产的处理器（publicAPIConfig 接上节点的判定）：可认领的回 503、X-Cluster-Retryable: unclaimed，
// 模式不是 node 的为 inert；/health 照常 200
func TestNodePublic503Wired(t *testing.T) {
	for _, row := range []struct {
		name, mode, reason string
	}{
		{"可认领", config.ClusterModeNode, clusterRetryableUnclaimed},
		{"模式不是 node", config.ClusterModeOff, clusterRetryableInert},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := newNodeTestEnv(t, nodeTestOptions{mode: row.mode, identity: true})
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"gemini-x","messages":[{"role":"user","content":"hi"}]}`))
			request.Header.Set("Authorization", "Bearer "+clusterOffAPIKey)
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			env.handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get(api.ClusterRetryableHeader) != row.reason ||
				!strings.Contains(recorder.Body.String(), "The service is currently unavailable.") {
				t.Fatalf("%d %v %s", recorder.Code, recorder.Header(), recorder.Body.String())
			}
			health := httptest.NewRecorder()
			env.handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/health", nil))
			if health.Code != http.StatusOK {
				t.Fatalf("/health = %d", health.Code)
			}
		})
	}
}

// TestNodeModeChangeIgnored 节点上手动把 .env 改成 CLUSTER_MODE=off 再保存设置：写一行 L11，模式仍是节点；同样的值再保存不再写；
// 删掉这一行（<空>）再保存时另写一行。模式不是 node 的永久惰性节点（node.json 加 off 或没有设置）：.env 没有改时保存不写 L11（启动时的值
// 不算修改，启动时已写 L2），改成 controller 再保存写一行。进程启动时的取值记为已提示：取值无效（启动时按没有设置）时不记
func TestNodeModeChangeIgnored(t *testing.T) {
	t.Run("可认领的节点", func(t *testing.T) {
		env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
		writeEnvClusterMode(t, "off")
		saveConfig(t, env.handler, nil)
		saveConfig(t, env.handler, nil)
		if got := countLog(env.manager.requests, clusterLogNodeModeIgnored("off")); got != 1 || env.manager.cluster.currentMode() != clusterNode {
			t.Fatalf("L11 = %d 行，模式 %s", got, env.manager.cluster.currentMode())
		}
		writeEnvClusterMode(t, "")
		saveConfig(t, env.handler, nil)
		if got := countLog(env.manager.requests, clusterLogNodeModeIgnored("")); got != 1 ||
			!strings.HasSuffix(clusterLogNodeModeIgnored(""), "CLUSTER_MODE=<空>") {
			t.Fatalf("删掉这一行应另写一行 L11（<空>）：%d", got)
		}
		if env.manager.cluster.currentMode() != clusterNode {
			t.Fatal("模式应仍是节点")
		}
	})
	for name, start := range map[string]string{"模式不是 node（off）": config.ClusterModeOff, "模式不是 node（没有设置）": ""} {
		t.Run(name, func(t *testing.T) {
			env := newNodeTestEnv(t, nodeTestOptions{mode: start, identity: true})
			if env.node.inert != clusterInertModeMismatch {
				t.Fatalf("测试前提：模式不是 node 的节点，实际 %s", env.node.inert)
			}
			saveConfig(t, env.handler, func(value map[string]any) { value["request_timeout"] = "7m" })
			if got := countLogContaining(env.manager.requests, "节点上修改 CLUSTER_MODE 不生效"); got != 0 {
				t.Fatalf(".env 没有改 CLUSTER_MODE 时不应写 L11：%q", serviceLogMessages(env.manager.requests))
			}
			writeEnvClusterMode(t, config.ClusterModeController)
			saveConfig(t, env.handler, nil)
			saveConfig(t, env.handler, nil)
			if got := countLogContaining(env.manager.requests, "节点上修改 CLUSTER_MODE 不生效"); got != 1 ||
				countLog(env.manager.requests, clusterLogNodeModeIgnored(config.ClusterModeController)) != 1 {
				t.Fatalf("改成 controller 应写一行 L11：%q", serviceLogMessages(env.manager.requests))
			}
			if env.manager.cluster.currentMode() != clusterNode {
				t.Fatal("模式应仍是节点")
			}
		})
	}
	t.Run("启动时的取值", func(t *testing.T) {
		useClusterGOOS(t, "linux")
		useTempCatalogCacheDir(t)
		for mode, want := range map[string][]string{"unset": {""}, "off": {"off"}, "node": {"node"}, "bogus": nil} {
			root := t.TempDir()
			authRoot := filepath.Join(root, "auth")
			if err := os.Mkdir(authRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			writeClusterModeNodeFile(t, filepath.Join(root, "runtime", "cluster"), "valid")
			startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, mode, authRoot), time.Now)
			if err != nil {
				t.Fatal(err)
			}
			var noted []string
			for value := range startup.runtime().nodeModeNoted {
				noted = append(noted, value)
			}
			if !slices.Equal(noted, want) {
				t.Fatalf("CLUSTER_MODE=%s：已提示的取值 = %q，应为 %q", mode, noted, want)
			}
		}
	})
}

// TestNodeTokenRejectWarnRateLimit 节点内部接口令牌不符的 L14 每分钟至多一行（时钟注入）：相隔 59 秒的两次只写一行，61 秒时再写一行；
// 只写来源 IP
func TestNodeTokenRejectWarnRateLimit(t *testing.T) {
	now := clusterModeTestTime
	var logged []string
	node := &clusterNodeRuntime{
		now: func() time.Time { return now },
		log: func(level, message string) { logged = append(logged, level+" "+message) },
	}
	node.warnTokenRejected("127.0.0.1")
	now = now.Add(59 * time.Second)
	node.warnTokenRejected("127.0.0.1")
	if len(logged) != 1 {
		t.Fatalf("59 秒内只写一行：%q", logged)
	}
	now = clusterModeTestTime.Add(61 * time.Second)
	node.warnTokenRejected("127.0.0.1")
	want := []string{"WARN 集群节点：内部接口令牌不符，已拒绝 | 来源=127.0.0.1", "WARN 集群节点：内部接口令牌不符，已拒绝 | 来源=127.0.0.1"}
	if !slices.Equal(logged, want) {
		t.Fatalf("日志 = %q", logged)
	}
}

// TestInertFixedPauseDeferred 节点惰性实例与认领的 IP 池（按 newClusterFixedEnv 的生产顺序）：已有 4 个账户在 10001-10004 的固定表；本机一个
// 端口都没有时装配惰性实例（configure → prepareFixed(空) → attach(空)）不写暂停；认领分到 10001、10002 时不写恢复；之后装配真实实例
// （configure → prepareFixed(账户) → prime → attach）只写 10003、10004 两行“端口不归本机（集群）”的暂停（D8：全量扫描推迟到分到端口之后）
func TestInertFixedPauseDeferred(t *testing.T) {
	ids := proxyPoolTestIDs(4)
	first := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), nil, -1, ids...)
	first.pool.flush()
	if table := first.table(); len(table) != 4 {
		t.Fatalf("测试前提：4 个账户各在一个端口：%v", table)
	}

	pool, registry, _ := newFixedPool(t, first.dir, newProxyPoolTestClock(), nil)
	pool.setClusterPorts([]int{})
	pool.configure(fixedStaticPool(10001, 10004), proxyPoolTestGlobal, 8)
	pool.prepareFixed(nil)
	pool.attach(newFakeProxyOwner())
	assertNoPause := func(stage string, lines []string) {
		t.Helper()
		for _, line := range lines {
			if nodePauseLines.MatchString(line) {
				t.Fatalf("%s：不应有暂停、恢复或归属变化：%s", stage, line)
			}
		}
	}
	assertNoPause("惰性实例", proxyPoolLogLines(registry))
	seen := len(proxyPoolLogLines(registry))
	pool.setClusterPorts([]int{10001, 10002})
	assertNoPause("认领", proxyPoolLogLines(registry)[seen:])
	seen = len(proxyPoolLogLines(registry))

	owner := newFakeProxyOwner()
	accounts := make([]*aistudio.Account, 0, len(ids))
	for _, id := range ids {
		owner.add(id, "")
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.AccountConfig{Enabled: true}})
	}
	pool.configure(fixedStaticPool(10001, 10004), proxyPoolTestGlobal, 8)
	pool.prepareFixed(accounts)
	for _, account := range accounts {
		pool.prime(account)
	}
	pool.attach(owner)
	var pauses []string
	for _, line := range proxyPoolLogLines(registry)[seen:] {
		if nodePauseLines.MatchString(line) {
			pauses = append(pauses, line)
		}
	}
	want := []string{
		"WARN service IP 池固定端口暂停使用 | 端口=10003 | 原因=端口不归本机（集群） | 账户=1 | 等主控迁移，固定分配不换端口",
		"WARN service IP 池固定端口暂停使用 | 端口=10004 | 原因=端口不归本机（集群） | 账户=1 | 等主控迁移，固定分配不换端口",
	}
	if !slices.Equal(pauses, want) {
		t.Fatalf("真实实例的暂停：\n%s", strings.Join(pauses, "\n"))
	}
}

// TestInertFixedPauseDeferredReleasing 推迟全量暂停扫描只在本机一个端口都没有（owned 与 releasing 都空）时：本机拥有的端口都在迁出中
// （owned 空、releasing 有 10001）时装配真实实例照常全量扫描，写 10002、10003、10004 三行“端口不归本机（集群）”的暂停（10001 在迁出中，
// 上面的账户照常使用）
func TestInertFixedPauseDeferredReleasing(t *testing.T) {
	ids := proxyPoolTestIDs(4)
	first := newClusterFixedEnv(t, fixedStaticPool(10001, 10004), nil, -1, ids...)
	first.pool.flush()
	pool, registry, _ := newFixedPool(t, first.dir, newProxyPoolTestClock(), nil)
	pool.setClusterPorts([]int{10001})
	if moved, err := pool.releaseClusterPorts([]int{10001}); err != nil || !slices.Equal(moved, []int{10001}) {
		t.Fatalf("迁出 10001：%v %v", moved, err)
	}
	pool.mu.Lock()
	owned, releasing := len(pool.cluster.owned), len(pool.cluster.releasing)
	pool.mu.Unlock()
	if owned != 0 || releasing != 1 {
		t.Fatalf("测试前提：owned 空、releasing 有一个端口：%d %d", owned, releasing)
	}
	seen := len(proxyPoolLogLines(registry))
	owner := newFakeProxyOwner()
	accounts := make([]*aistudio.Account, 0, len(ids))
	for _, id := range ids {
		owner.add(id, "")
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.AccountConfig{Enabled: true}})
	}
	pool.configure(fixedStaticPool(10001, 10004), proxyPoolTestGlobal, 8)
	pool.prepareFixed(accounts)
	for _, account := range accounts {
		pool.prime(account)
	}
	pool.attach(owner)
	var pauses []string
	for _, line := range proxyPoolLogLines(registry)[seen:] {
		if nodePauseLines.MatchString(line) {
			pauses = append(pauses, line)
		}
	}
	var want []string
	for _, port := range []string{"10002", "10003", "10004"} {
		want = append(want, "WARN service IP 池固定端口暂停使用 | 端口="+port+" | 原因=端口不归本机（集群） | 账户=1 | 等主控迁移，固定分配不换端口")
	}
	if !slices.Equal(pauses, want) {
		t.Fatalf("迁出中的端口不推迟扫描，暂停：\n%s", strings.Join(pauses, "\n"))
	}
}

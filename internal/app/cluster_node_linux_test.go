package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 节点的真实进程（Run → runCommand → runServer，子进程，见 main_test.go 的 runAppMode）：惰性启动、经节点内部接口认领、强杀与正常退出后
// 再启动。子进程的工作目录为临时目录（配置、账户、runtime/ 与模型目录缓存都在里面）；等待一律是“等到某一行输出或某个 HTTP 条件，期限
// 60 秒”

// nodeChildAccounts 为两进程测试的账户：a、b 手动停用、epoch 表里 active 3；x 启用（认证文件与其他账户相同的写法，载入或验证它会
// 启动 Worker、联系上游）、没有 epoch 记录，认领时要先于载入移走
var nodeChildAccounts = []string{"a@example.com", "b@example.com", "x@example.com"}

// nodeChild 为节点子进程的测试环境：工作目录、监听端口与节点身份
type nodeChild struct {
	t        *testing.T
	dir      string
	port     int
	identity cluster.NodeIdentity
	client   *http.Client
	// children 为启动过的子进程（输出合起来检查令牌与上游调用）
	children []*appChild
}

// writeNodeChildFixture 在当前工作目录写节点的 .env（CLUSTER_MODE=node、AUTO_START=true、Go 后端、监听 127.0.0.1:port）、node.json、
// 账户与 epoch 表
func writeNodeChildFixture(t *testing.T, port int) cluster.NodeIdentity {
	t.Helper()
	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = "child-api-key"
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = true
	cfg.Cluster.Mode = config.ClusterModeNode
	cfg.ListenAddr = "127.0.0.1:" + strconv.Itoa(port)
	if err := cfg.Save(".env"); err != nil {
		t.Fatal(err)
	}
	token, err := cluster.NewNodeToken()
	if err != nil {
		t.Fatal(err)
	}
	identity := clusterModeTestIdentity()
	identity.NodeToken = token
	dir := filepath.Join("runtime", "cluster")
	if err := cluster.WriteNodeIdentity(filepath.Join(dir, cluster.NodeIdentityFile), identity); err != nil {
		t.Fatal(err)
	}
	for _, id := range nodeChildAccounts {
		writeClusterOffAccount(t, id)
	}
	writeBootDisableNotes(t, nodeChildAccounts[:2])
	enabled, err := json.MarshalIndent(aistudio.AccountConfig{Label: "x@example.com", Enabled: true, Locale: "en-US", Timezone: "UTC"}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("auth", "x@example.com", "account.json"), enabled, 0o600); err != nil {
		t.Fatal(err)
	}
	seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 3, "b@example.com": 3})
	return identity
}

// start 启动一个节点子进程并等到管理服务就绪；端口在关闭与监听之间被别的程序占了时换一个端口重试一次
func (node *nodeChild) start() *appChild {
	t := node.t
	t.Helper()
	for attempt := 1; ; attempt++ {
		child := startAppChild(t, node.dir, nil)
		if child.waitLine(fmt.Sprintf("管理服务就绪 | 地址=http://127.0.0.1:%d", node.port)) {
			node.children = append(node.children, child)
			return child
		}
		if appChildLineIndex(child.output(), fmt.Sprintf("监听 127.0.0.1:%d", node.port)) >= 0 && attempt == 1 {
			child.discarded = true
			child.stop()
			node.port = freeLoopbackPort(t)
			replaceEnvLine(t, "LISTEN_ADDR", "127.0.0.1:"+strconv.Itoa(node.port))
			continue
		}
		t.Fatalf("节点子进程 %s 内没有就绪：\n%s", appChildDeadline, strings.Join(child.output(), "\n"))
	}
}

// kill 强杀子进程（SIGKILL）并等它退出；不检查退出状态（输出里的数据竞争照常检查）
func (node *nodeChild) kill(child *appChild) {
	child.mu.Lock()
	child.discarded = true
	child.mu.Unlock()
	_ = child.cmd.Process.Kill()
	<-child.exited
	child.stop()
}

// request 向子进程发一次请求：header 为另加的请求头
func (node *nodeChild) request(method, path string, header map[string]string, body any) appChildResponse {
	t := node.t
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", node.port, path), reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := node.client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return appChildResponse{status: response.StatusCode, header: response.Header.Clone(), body: string(data)}
}

// internal 调节点内部接口：token 为 X-Cluster-Token（空时不带）
func (node *nodeChild) internal(method, path, token string, body any) appChildResponse {
	header := map[string]string{}
	if token != "" {
		header[api.ClusterTokenHeader] = token
	}
	return node.request(method, "/internal/cluster/v1/"+path, header, body)
}

// claim 带正确的令牌认领，要求 200，返回回答
func (node *nodeChild) claim(claim cluster.Claim) cluster.ClaimResult {
	t := node.t
	t.Helper()
	response := node.internal(http.MethodPost, "claim", node.identity.NodeToken, claim)
	if response.status != http.StatusOK {
		t.Fatalf("认领：%d %s", response.status, response.body)
	}
	var result cluster.ClaimResult
	if err := json.Unmarshal([]byte(response.body), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// status 带正确的令牌查询状态，要求 200
func (node *nodeChild) status() cluster.NodeStatus {
	t := node.t
	t.Helper()
	response := node.internal(http.MethodGet, "status", node.identity.NodeToken, nil)
	if response.status != http.StatusOK {
		t.Fatalf("状态：%d %s", response.status, response.body)
	}
	var status cluster.NodeStatus
	if err := json.Unmarshal([]byte(response.body), &status); err != nil {
		t.Fatal(err)
	}
	return status
}

// countLines 返回 lines 里包含 fragment 的行数
func countLines(lines []string, fragment string) int {
	count := 0
	for _, line := range lines {
		if strings.Contains(line, fragment) {
			count++
		}
	}
	return count
}

// assertInertBoot 断言子进程到目前为止是一次惰性启动：“运行时装配 | 1/3”一次、L1 一行，没有自动启动、没有“没有可用账户”
func (node *nodeChild) assertInertBoot(child *appChild) {
	t := node.t
	t.Helper()
	if !child.waitLine("集群节点：等待主控分配 | 节点=" + node.identity.NodeID) {
		t.Fatalf("应写 L1：\n%s", strings.Join(child.output(), "\n"))
	}
	lines := child.output()
	if countLines(lines, "运行时装配 | 1/3") != 1 || countLines(lines, "集群节点：等待主控分配 | 节点=") != 1 ||
		countLines(lines, "自动启动") != 0 || countLines(lines, "没有可用账户") != 0 {
		t.Fatalf("惰性启动应只装配一次、不自动启动：\n%s", strings.Join(lines, "\n"))
	}
}

// TestClusterNodeTwoProcess 节点的真实进程：
//   - 惰性：/health 200，公开 API 503 + X-Cluster-Retryable: unclaimed，管理页启动 409 cluster_unclaimed；内部接口没有或令牌不符 401
//     （写 L14）、对了为 inert；主控 ID、协议不对的认领 409；只装配一次、不自动启动；
//   - 认领 {a:3, b:3}：保留 a、b，x（没有记录）移进 stale/x@example.com.0 而且没有被载入（不联系上游）；L6，之后按 AUTO_START 启动
//     （账户都停用：没有可用账户）；第一次“没有可用账户”之前共装配两次，第二次载入 2 个账户；状态为 claimed、摘要对上；再认领不写 L6；
//   - 强杀后重启：又是惰性；认领保留 a、b，没有移走的；
//   - 正常退出写下认证文件状态记录；重启后惰性期间它被暂存（auth-files.json 不在、.cluster-hold 在），惰性时强杀再启动仍是暂存，
//     认领之后两个都不在（真实实例读走），整个过程没有“认证文件状态记录损坏”；
//   - 所有输出：没有联系上游、没有节点令牌、没有数据竞争
func TestClusterNodeTwoProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：跳过子进程测试")
	}
	clearBootConfigEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	node := &nodeChild{t: t, dir: dir, port: freeLoopbackPort(t), client: &http.Client{Timeout: 2 * appChildDeadline}}
	t.Cleanup(node.client.CloseIdleConnections)
	node.identity = writeNodeChildFixture(t, node.port)
	assigned := map[string]uint64{"a@example.com": 3, "b@example.com": 3}

	// 第一阶段：惰性
	child := node.start()
	node.assertInertBoot(child)
	token, err := os.ReadFile(filepath.Join(dir, adminTokenFileName))
	if err != nil {
		t.Fatal(err)
	}
	admin := map[string]string{"X-Admin-Token": strings.TrimSpace(string(token))}
	if response := node.request(http.MethodGet, "/health", nil, nil); response.status != http.StatusOK {
		t.Fatalf("/health：%d", response.status)
	}
	chat := node.request(http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": "Bearer child-api-key"},
		map[string]any{"model": "m", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if chat.status != http.StatusServiceUnavailable || chat.header.Get(api.ClusterRetryableHeader) != clusterRetryableUnclaimed {
		t.Fatalf("公开 API 应 503 + unclaimed：%d %v", chat.status, chat.header)
	}
	if start := node.request(http.MethodPost, "/api/control/start", admin, nil); start.status != http.StatusConflict ||
		!strings.Contains(start.body, `"code":"cluster_unclaimed"`) {
		t.Fatalf("管理页启动应 409 cluster_unclaimed：%d %s", start.status, start.body)
	}
	for _, wrong := range []string{"", strings.Repeat("0", len(node.identity.NodeToken))} {
		if response := node.internal(http.MethodGet, "status", wrong, nil); response.status != http.StatusUnauthorized {
			t.Fatalf("令牌不对应 401：%d %s", response.status, response.body)
		}
	}
	// 令牌不对写 L14（来源 IP；每分钟至多一行，这里不数行数：两次请求之间隔多久取决于机器的负载）
	if !child.waitFor(func(lines []string) bool { return countLines(lines, clusterLogNodeTokenRejected("127.0.0.1")) > 0 }) {
		t.Fatalf("令牌不对应写 L14：\n%s", strings.Join(child.output(), "\n"))
	}
	if status := node.status(); status.State != cluster.NodeStateInert || status.InertReason != clusterInertUnclaimed {
		t.Fatalf("惰性时的状态 %+v", status)
	}
	for _, edit := range []func(*cluster.Claim){
		func(claim *cluster.Claim) { claim.ControllerID = "c-ffffffffffffffff" },
		func(claim *cluster.Claim) { claim.ClusterProto = "2.0" },
	} {
		claim := testClaim(1, assigned, nil, nil)
		edit(&claim)
		if response := node.internal(http.MethodPost, "claim", node.identity.NodeToken, claim); response.status != http.StatusConflict {
			t.Fatalf("主控 ID 或协议不对的认领应 409：%d %s", response.status, response.body)
		}
	}
	node.assertInertBoot(child)

	// 第二阶段：认领
	result := node.claim(testClaim(1, assigned, nil, nil))
	if !slices.Equal(result.Kept, []string{"a@example.com", "b@example.com"}) ||
		!reflect.DeepEqual(result.Staled, []cluster.EpochRef{{ID: "x@example.com", LocalEpoch: 0}}) {
		t.Fatalf("认领回答 %+v", result)
	}
	if _, err := os.Stat(filepath.Join("runtime", "cluster", clusterStaleDir, "x@example.com.0")); err != nil {
		t.Fatalf("x 应移进 stale：%v", err)
	}
	const autoStartFailed = "自动启动未成功 | 没有可用账户"
	if !child.waitFor(func(lines []string) bool {
		claimed := appChildLineIndex(lines, clusterLogNodeClaimed(2, 0, 1))
		return claimed >= 0 && appChildLineIndex(lines[claimed:], autoStartFailed) >= 0
	}) {
		t.Fatalf("认领之后应写 L6、按 AUTO_START 启动（没有可用账户）：\n%s", strings.Join(child.output(), "\n"))
	}
	lines := child.output()
	failedAt := appChildLineIndex(lines, autoStartFailed)
	before := lines[:failedAt]
	staledAt := appChildLineIndex(before, "集群：认领时移走不属于本机的账户 | 账户=x@example.com | 本地 epoch=0 | 移到=runtime/cluster/stale/x@example.com.0")
	claimedAt := appChildLineIndex(before, clusterLogNodeClaimed(2, 0, 1))
	autoAt := appChildLineIndex(before, "自动启动生成服务 | AUTO_START=true")
	if countLines(before, "运行时装配 | 1/3") != 2 || countLines(before, "运行时装配 | 2/3 | WAA 后端=go | 账户=2") != 1 ||
		staledAt < 0 || claimedAt < staledAt || autoAt < claimedAt {
		t.Fatalf("认领：移走 x、装配真实实例（2 个账户）、L6、自动启动依次出现（%d/%d/%d）：\n%s", staledAt, claimedAt, autoAt,
			strings.Join(lines, "\n"))
	}
	status := node.status()
	if status.State != cluster.NodeStateClaimed || status.AssignDigest != cluster.AssignmentDigest(assigned, nil) || status.AssignVersion != 1 {
		t.Fatalf("认领之后的状态 %+v", status)
	}
	node.claim(testClaim(1, assigned, nil, nil))
	if countLines(child.output(), "集群节点：已认领") != 1 || countLines(child.output(), "集群节点：已重新认领") != 0 {
		t.Fatal("同一个认领再发一次不应再写 L6、L7")
	}

	// 第三阶段：强杀后重启
	node.kill(child)
	child = node.start()
	node.assertInertBoot(child)
	result = node.claim(testClaim(1, assigned, nil, nil))
	if !slices.Equal(result.Kept, []string{"a@example.com", "b@example.com"}) || len(result.Staled) != 0 {
		t.Fatalf("强杀后重启再认领：%+v", result)
	}

	// 第四阶段：正常退出写下记录，重启后暂存，惰性时强杀仍是暂存，认领之后读走
	live := filepath.Join(catalogCacheRelative(), authFileStampsName)
	hold := live + authFileStampsHoldSuffix
	child.stop()
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("正常退出应写下认证文件状态记录：%v", err)
	}
	child = node.start()
	node.assertInertBoot(child)
	assertNodeChildRecord(t, live, false, hold, true)
	node.kill(child)
	child = node.start()
	node.assertInertBoot(child)
	assertNodeChildRecord(t, live, false, hold, true)
	node.claim(testClaim(1, assigned, nil, nil))
	assertNodeChildRecord(t, live, false, hold, false)
	child.stop()

	for _, started := range node.children {
		output := started.output()
		for _, fragment := range []string{appChildUpstreamMarker, node.identity.NodeToken, "认证文件状态记录损坏"} {
			if index := appChildLineIndex(output, fragment); index >= 0 {
				t.Fatalf("输出里不应有 %q：%s", fragment[:min(len(fragment), 16)], output[index])
			}
		}
	}
}

// catalogCacheRelative 为子进程的模型目录缓存（生产的相对路径，子进程不改 catalogCacheDir）
func catalogCacheRelative() string {
	return filepath.Join("runtime", "model-catalogs")
}

// assertNodeChildRecord 断言认证文件状态记录（live）与暂存（hold）在不在
func assertNodeChildRecord(t *testing.T, live string, liveExists bool, hold string, holdExists bool) {
	t.Helper()
	for _, check := range []struct {
		path   string
		exists bool
	}{{live, liveExists}, {hold, holdExists}} {
		_, err := os.Stat(check.path)
		if exists := err == nil; exists != check.exists || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			t.Fatalf("%s 应%s：%v", filepath.Base(check.path), map[bool]string{true: "在", false: "不在"}[check.exists], err)
		}
	}
}

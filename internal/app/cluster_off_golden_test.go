package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器（主控 + 节点）关闭时与加入多服务器之前逐字节一致的金样：经与 runCommand 相同的接线（prepareClusterStartup → newRuntimeManagerWith
// → startCluster；Go 后端、不启动生成服务、IP 池静态固定分配 3 个端口、4 个账户，全部手动停用：整个场景不发任何上游请求）与生产的处理器
// serverHandler（runServer 用的同一个）跑一遍固定场景——
//   - 公开与管理接口：/health；多服务器的管理接口 /api/cluster/*（关闭时与没有注册的路由相同）；节点内部接口 /internal/cluster/v1/*
//     （带与不带 X-Cluster-Token，关闭时落到管理页的登录页）；/v1/models 带与不带 X-Cluster-Hop、X-Cluster-Token，/api/accounts 带与不带
//     X-Cluster-Node（关闭时两边逐字节相同）；/api/events?cluster_node=n1 的第一条事件
//   - 管理页用当前值保存一次设置（记下 .env 的全部字节）、往账户目录放一个新账户（目录扫描导入）、删除一个账户、停止再启动生成服务、关闭
//
// 把各步的状态码、响应头（去掉 Date）与正文、各阶段规范化后的运行日志、固定分配表文件（时刻规范化）与工作目录下的文件树（路径与权限）
// 写成 JSON，与 testdata/cluster_off_golden.json 逐字节比较，并断言没有 runtime/cluster、auth/.staging、auth/.incoming。
// 金样在加入多服务器之前的代码（67b4f3c）上用 -update 生成，之后每一个子批次都必须让它原样通过。
// 生产上配置文件与运行目录都相对工作目录（runtimeAdmin.configPath 为 ".env"），所以场景先切换到临时目录，账户目录用相对路径 auth

const (
	clusterOffGoldenFile = "cluster_off_golden.json"
	clusterOffToken      = "golden-admin-token"
	clusterOffAPIKey     = "golden-api-key"
	// clusterOffImported 为场景中途放进账户目录、由目录扫描导入的账户；clusterOffDeleted 为场景中删除的账户
	clusterOffImported = "golden-cluster-e@example.com"
	clusterOffDeleted  = "golden-cluster-b@example.com"
)

// clusterOffAccounts 为启动时已有的账户
var clusterOffAccounts = []string{
	"golden-cluster-a@example.com", "golden-cluster-b@example.com", "golden-cluster-c@example.com", "golden-cluster-d@example.com",
}

// clusterOffFileTime 为测试写入的账户文件与停用记录的固定时刻：早于扫描的“写完”判定，管理接口里由它得出的内容也不随运行变化
var clusterOffFileTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// clusterOffConfigKeys 为加入多服务器之前的全部配置键（含不在 configKeys 里的试用档两项）与多服务器的键（CLUSTER_MODE 与 C3 的四个容量键；
// 多服务器自己的键也要清掉：进程环境变量里设了 CLUSTER_MODE 时，保存设置后的热切换会开启主控模式）：进程环境变量优先于 .env，场景开始前
// 全部清掉，结果与运行环境无关
var clusterOffConfigKeys = []string{
	"AISTUDIO_AUTH_STATES", "LISTEN_ADDR", "PROXY_API_KEY", "PROXY", "PROXY_POOL_MODE", "PROXY_POOL_URL", "PROXY_POOL_PORT_START",
	"PROXY_POOL_PORT_END", "PROXY_POOL_FIXED", "PROXY_POOL_FIXED_AUTO_REPLACE", "INIT_TIMEOUT", "REQUEST_TIMEOUT", "FIRST_EVENT_TIMEOUT",
	"STREAM_DATA_HEARTBEAT", "WARM_WORKER_LIMIT", "MAX_ACTIVE_WORKERS", "ULTRA_EXCLUSIVE", "ULTRA_INCLUDE_PRO", "PRO_POOL",
	"ULTRA_ONLY_MODELS", "PAID_ONLY_MODELS", "TRIAL_PLAN_MODE", "TRIAL_PLAN_RECHECK_DAYS", "ULTRA_WARM_WORKER_LIMIT", "ULTRA_MAX_ACTIVE_WORKERS",
	"PRO_WARM_WORKER_LIMIT", "PRO_MAX_ACTIVE_WORKERS", "EXTRA_POOL", "EXTRA_POOL_MODE", "EXTRA_POOL_DEFAULT_PAID", "EXTRA_POOL_INCLUDE_ULTRA",
	"EXTRA_WARM_WORKER_LIMIT", "EXTRA_MAX_ACTIVE_WORKERS", "WARM_STARTUP_CONCURRENCY", "PER_ACCOUNT_CONCURRENCY", "ACCOUNT_RPM_LIMIT",
	"STUDIO_KEY_DELAY", "ROUTING_STRATEGY", "UPSTREAM_CHANNELS", "STREAM_PLAYGROUND_MODELS", "PRIMARY_MODELS", "PRIMARY_QUEUE_WAIT",
	"ULTRA_PRIMARY_MODELS", "ULTRA_PRIMARY_QUEUE_WAIT", "OTHER_QUEUE_WAIT", "OVERLOAD_RETRY", "OVERLOAD_PAUSE", "QUOTA_PROBE_LIMIT",
	"MODEL_FALLBACKS", "MODEL_FALLBACK_SCOPE", "TEMPORARY_CHAT", "IGNORE_CLIENT_SEED", "REPEAT_PROMPT_NONCE", "ABNORMAL_FINISH_ERROR", "MIN_OUTPUT_TOKENS",
	"LONG_OUTPUT_ENABLED", "LONG_OUTPUT_MAX_TOKENS", "ANTI_TRUNCATION_ENABLED", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_NONSTREAM_FAILURE",
	"ANTI_TRUNCATION_BLOCK_RETRIES", "ANTI_TRUNCATION_BLOCK_SWITCH", "ANTI_TRUNCATION_TAIL_CHECK", "FULL_OUTPUT_WRAP", "AUTO_BUILTIN_TOOLS", "DOWNGRADE_GUARD",
	"DOWNGRADE_GUARD_MODELS", "DOWNGRADE_SPEED_THRESHOLD",
	"DOWNGRADE_MIN_TOKENS", "DOWNGRADE_MIN_WINDOW_MS", "DOWNGRADE_FUZZY_LOW", "DOWNGRADE_FUZZY_HIGH", "DOWNGRADE_COUNT_TIMEOUT_MS",
	"DOWNGRADE_FAST_MODE", "DOWNGRADE_MAX_HOLD_MS", "DOWNGRADE_MEMORY_MINUTES", "DOWNGRADE_REJECT_STATUS", "WAA_BACKEND",
	"MEDIA_OUTPUT", "MEDIA_BASE_URL", "MEDIA_RETENTION", "MEDIA_MAX_SIZE", "OMNI_IGNORE_SYSTEM_PROMPT", "OMNI_IMAGE_BINDING",
	"AUTO_START", "REQUEST_BODY_LOG", "ADMIN_PASSWORD", "CLUSTER_MODE",
	"CLUSTER_BROWSERS_PER_CORE", "CLUSTER_BROWSER_MEM_GB", "CLUSTER_MEM_RESERVE_GB", "CLUSTER_BROWSER_NICE",
}

// clusterOffExchange 为一次 HTTP 请求与它的响应
type clusterOffExchange struct {
	Request string   `json:"request"`
	Status  int      `json:"status"`
	Header  []string `json:"header"`
	Body    string   `json:"body"`
}

// clusterOffPhase 为一个阶段：期间的接口调用、新写的运行日志（规范化后）与阶段结束时的固定分配表文件
type clusterOffPhase struct {
	Name  string               `json:"name"`
	HTTP  []clusterOffExchange `json:"http,omitempty"`
	Logs  []string             `json:"logs"`
	Fixed string               `json:"fixed"`
}

// clusterOffRecord 为金样文件的内容
type clusterOffRecord struct {
	Phases []clusterOffPhase `json:"phases"`
	// Env 为管理页用当前值保存一次设置之后 .env 的全部内容
	Env string `json:"env"`
	// Files 为场景结束（关闭之后）工作目录下的文件树：相对路径与权限
	Files []string `json:"files"`
}

// clusterOffEnv 为金样场景的运行环境
type clusterOffEnv struct {
	t       *testing.T
	manager *runtimeManager
	handler http.Handler
	// stopping 与 stop 为管理事件流的退出信号与运行时生命周期（与 runCommand 相同，关闭时先取消生命周期再关闭管理器）
	stopping chan struct{}
	stop     context.CancelFunc
	closed   bool
	logged   int
}

var (
	clusterOffClock    = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?( [A-Z]{2,5})?`)
	clusterOffTimeOnly = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}\b`)
	clusterOffPID      = regexp.MustCompile(`PID=\d+`)
	clusterOffDuration = regexp.MustCompile(`\b\d+(\.\d+)?(ns|µs|us|ms|s|m|h)(\d+(\.\d+)?(ns|µs|us|ms|s|m|h))*\b`)
	clusterOffSavedAt  = regexp.MustCompile(`\s*"saved_at":\s*"[^"]*",?`)
	// clusterOffShortClock 为按本机时区显示的“月-日 时:分”（停用原因等），随机器时区变化
	clusterOffShortClock = regexp.MustCompile(`\b\d{2}-\d{2} \d{2}:\d{2}\b`)
	// clusterOffRequestID 为请求编号（纳秒时刻加进程内序号），clusterOffMillis 为请求日志里以毫秒计的耗时
	clusterOffRequestID = regexp.MustCompile(`\breq_\d+_\d+\b`)
	clusterOffMillis    = regexp.MustCompile(`"(duration_ms|first_event_ms|queue_ms|proof_ms)":[0-9.eE+-]+`)
	// clusterOffVersion 为状态接口里的程序版本；clusterOffRelayLimit 为本机代理中转的连接上限（按本机的文件描述符上限计算）
	clusterOffVersion    = regexp.MustCompile(`"version":"[^"]*"`)
	clusterOffRelayLimit = regexp.MustCompile(`"relay_limit":\d+`)
)

// clusterOffNormalize 去掉随运行与机器变化的部分：时刻（含按本机时区显示的）、PID、请求编号、耗时、程序版本与按本机资源算的上限
func clusterOffNormalize(text string) string {
	text = clusterOffClock.ReplaceAllString(text, "<时刻>")
	text = clusterOffShortClock.ReplaceAllString(text, "<时刻>")
	text = clusterOffTimeOnly.ReplaceAllString(text, "<时刻>")
	text = clusterOffVersion.ReplaceAllString(text, `"version":"<版本>"`)
	text = clusterOffRelayLimit.ReplaceAllString(text, `"relay_limit":"<上限>"`)
	text = clusterOffPID.ReplaceAllString(text, "PID=<pid>")
	text = clusterOffRequestID.ReplaceAllString(text, "<请求>")
	text = clusterOffMillis.ReplaceAllString(text, `"$1":"<时长>"`)
	return clusterOffDuration.ReplaceAllString(text, "<时长>")
}

// writeClusterOffAccount 在 auth 下写一个手动停用的账户目录（account.json 显式写语言与时区，不随机器变化），文件时刻改为 clusterOffFileTime
func writeClusterOffAccount(t *testing.T, id string) {
	t.Helper()
	directory := filepath.Join("auth", id)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	content, err := json.MarshalIndent(aistudio.AccountConfig{Label: id, Enabled: false, Locale: "en-US", Timezone: "UTC"}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "account.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	cookies := make([]aistudio.StateCookie, 0, 3)
	for _, name := range []string{"SAPISID", "__Secure-1PAPISID", "__Secure-3PAPISID"} {
		cookies = append(cookies, aistudio.StateCookie{
			Name: name, Value: "golden", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
		})
	}
	state := aistudio.StorageState{Cookies: cookies, Origins: []aistudio.StorageOrigin{}}
	if err := aistudio.WriteStorageState(aistudio.StorageStatePath(directory), state); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"account.json", "storage-state.json", ""} {
		if err := os.Chtimes(filepath.Join(directory, name), clusterOffFileTime, clusterOffFileTime); err != nil {
			t.Fatal(err)
		}
	}
}

// newClusterOffEnv 切换到临时目录，写 .env、账户与手动停用记录，经与 runCommand 相同的接线装配（相同的配置路径），处理器为 serverHandler
func newClusterOffEnv(t *testing.T) *clusterOffEnv {
	t.Helper()
	return startClusterOffEnv(t, clusterOffFixture(t, false), false)
}

// clusterOffFixture 切换到临时目录，写金样场景的 .env（autoStart 为其中的 AUTO_START）、账户与手动停用记录，返回读回的配置
func clusterOffFixture(t *testing.T, autoStart bool) config.Config {
	t.Helper()
	for _, key := range clusterOffConfigKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	t.Chdir(t.TempDir())
	// 模型目录缓存（含坏号记忆、Drive 状态与停服记录）按生产的相对路径 runtime/model-catalogs 放进临时工作目录
	previousCacheDir := catalogCacheDir
	catalogCacheDir = filepath.Join("runtime", "model-catalogs")
	t.Cleanup(func() { catalogCacheDir = previousCacheDir })
	previousNotes := accountDisableNotes
	accountDisableNotes = &disableNotes{notes: make(map[string]disableNote)}
	t.Cleanup(func() { accountDisableNotes = previousNotes })

	for _, id := range clusterOffAccounts {
		writeClusterOffAccount(t, id)
	}
	// 全部账户（含之后放进来的）都有手动停用记录：启动与导入时保持停用，不验证、不同步模型目录，整个场景不发上游请求
	notes := make(map[string]disableNote)
	for _, id := range append(slices.Clone(clusterOffAccounts), clusterOffImported) {
		notes[id] = disableNote{Reason: "金样：手动停用", At: clusterOffFileTime}
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("auth", disableNotesFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = clusterOffAPIKey
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = autoStart
	cfg.ProxyPool = config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20003, Fixed: true}
	if err := cfg.Save(".env"); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

// startClusterOffEnv 在当前工作目录按 loaded 装配管理器与处理器。legacy 为假时与 runCommand、runServer 相同：prepareClusterStartup 判定
// 集群模式 → newRuntimeManagerWith → startCluster（写判定留下的提示），处理器为 serverHandler；为真时为不经 prepareClusterStartup、
// startCluster 的旧入口（newRuntimeManager 与 rootHandler + api.NewHandler；newRuntimeManager 同样经 newRuntimeManagerWith 与 gateFor，
// 处理器同样带多服务器的钩子，不是加入多服务器之前的接线），只给对照测试用
func startClusterOffEnv(t *testing.T, loaded config.Config, legacy bool) *clusterOffEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	lifecycle, stop := context.WithCancel(ctx)
	var manager *runtimeManager
	var err error
	if legacy {
		manager, err = newRuntimeManager(ctx, lifecycle, ".env", loaded, dataConfigOverrides{})
	} else {
		var startup clusterStartup
		if startup, err = prepareClusterStartup(".env", loaded, time.Now); err == nil {
			manager, err = newRuntimeManagerWith(ctx, lifecycle, ".env", loaded, dataConfigOverrides{}, startup)
		}
	}
	if err != nil {
		stop()
		cancel()
		t.Fatal(err)
	}
	env := &clusterOffEnv{t: t, manager: manager, stopping: make(chan struct{}), stop: stop}
	if legacy {
		env.handler = rootHandler(api.NewHandler(manager, publicAPIConfig(manager, loaded, clusterOffToken, env.stopping)),
			loaded.AdminPassword, clusterOffToken)
	} else {
		manager.startCluster(lifecycle)
		env.handler = serverHandler(manager, loaded, clusterOffToken, env.stopping)
	}
	t.Cleanup(func() {
		env.close()
		cancel()
	})
	return env
}

// close 按进程退出的顺序关闭（与 runServer、runCommand 相同：不再启动生成服务、结束管理事件流、取消运行时生命周期、关闭管理器），
// 再等账户池的后台任务与运行日志的写入协程结束；只关一次
func (env *clusterOffEnv) close() {
	if env.closed {
		return
	}
	env.closed = true
	env.manager.beginShutdown()
	close(env.stopping)
	env.stop()
	admin := env.admin()
	if err := env.manager.Close(); err != nil {
		env.t.Error(err)
	}
	admin.pool.WaitBackground()
	env.manager.requests.waitConsole(consoleFlushWait)
}

// admin 返回当前生成服务实例的管理端
func (env *clusterOffEnv) admin() *runtimeAdmin {
	return env.manager.generation().admin.(*runtimeAdmin)
}

// request 经管理监听的处理器发一次请求；admin 为真时带管理令牌，key 为真时带 API Key
func (env *clusterOffEnv) request(method, target string, admin, key bool, header map[string]string, body string) clusterOffExchange {
	env.t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if admin {
		request.Header.Set("X-Admin-Token", clusterOffToken)
	}
	if key {
		request.Header.Set("Authorization", "Bearer "+clusterOffAPIKey)
	}
	names := make([]string, 0, len(header))
	for name, value := range header {
		request.Header.Set(name, value)
		names = append(names, name)
	}
	sort.Strings(names)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	line := method + " " + target
	if admin {
		line += " [管理令牌]"
	}
	if key {
		line += " [API Key]"
	}
	for _, name := range names {
		line += " [" + name + ": " + header[name] + "]"
	}
	return clusterOffExchange{
		Request: line, Status: recorder.Code, Header: clusterOffHeader(recorder.Header()), Body: clusterOffNormalize(recorder.Body.String()),
	}
}

// clusterOffHeader 返回排序后的响应头（去掉 Date）
func clusterOffHeader(header http.Header) []string {
	lines := make([]string, 0, len(header))
	for name, values := range header {
		if name == "Date" {
			continue
		}
		lines = append(lines, name+": "+strings.Join(values, ", "))
	}
	sort.Strings(lines)
	return lines
}

// clusterOffStream 为事件流的响应：并发安全，第一次写入时记下响应头
type clusterOffStream struct {
	mu     sync.Mutex
	header http.Header
	status int
	sent   []string
	body   bytes.Buffer
}

func (stream *clusterOffStream) Header() http.Header { return stream.header }

func (stream *clusterOffStream) WriteHeader(status int) {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.status == 0 {
		stream.status = status
		stream.sent = clusterOffHeader(stream.header)
	}
}

func (stream *clusterOffStream) Write(data []byte) (int, error) {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.status == 0 {
		stream.status = http.StatusOK
		stream.sent = clusterOffHeader(stream.header)
	}
	return stream.body.Write(data)
}

func (stream *clusterOffStream) Flush() {}

// firstEvent 打开管理事件流，取第一条事件后断开：正文为这条事件的 JSON（去掉推送版本号、服务端时刻与程序版本等随运行变化的字段）
func (env *clusterOffEnv) firstEvent(target string) clusterOffExchange {
	env.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	request.Header.Set("X-Admin-Token", clusterOffToken)
	stream := &clusterOffStream{header: make(http.Header)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.handler.ServeHTTP(stream, request)
	}()
	var event string
	if !waitUntil(10*time.Second, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		text := stream.body.String()
		if end := strings.Index(text, "\n\n"); end >= 0 {
			event = text[:end]
			return true
		}
		return false
	}) {
		cancel()
		<-done
		env.t.Fatal("管理事件流 10 秒内没有第一条事件")
	}
	cancel()
	<-done
	stream.mu.Lock()
	status, header := stream.status, stream.sent
	stream.mu.Unlock()
	data, ok := strings.CutPrefix(event, "data: ")
	if !ok {
		env.t.Fatalf("事件格式不对：%q", event)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(data), &value); err != nil {
		env.t.Fatal(err)
	}
	// seq 为集中推送的版本号（起点为进程里第一次推送时的 Unix 微秒数）；第一条状态是连接时现建的（不带 seq）还是集中推送最新构建的
	// （带 seq）取决于时序，两者内容相同
	delete(value, "seq")
	if payload, ok := value["data"].(map[string]any); ok {
		for _, key := range []string{"time", "version", "transition_since"} {
			delete(payload, key)
		}
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		env.t.Fatal(err)
	}
	return clusterOffExchange{
		Request: "GET " + target + " [管理令牌] 第一条事件", Status: status, Header: header, Body: clusterOffNormalize(string(normalized)),
	}
}

// phase 收集上一个阶段之后新写的运行日志（规范化后；“管理页推送”的统计行与时序有关，去掉）与此刻的固定分配表文件
func (env *clusterOffEnv) phase(name string, exchanges ...clusterOffExchange) clusterOffPhase {
	env.t.Helper()
	requests := env.manager.requests
	requests.mu.Lock()
	entries := slices.Clone(requests.logs[env.logged:])
	env.logged = len(requests.logs)
	requests.mu.Unlock()
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Message, "管理页推送 |") {
			continue
		}
		line := entry.Level + " " + entry.Source + " " + entry.Message
		if entry.Event != "" {
			line += " [" + entry.Event + "]"
		}
		if entry.Request != nil {
			data, _ := json.Marshal(entry.Request)
			line += " " + string(data)
		}
		lines = append(lines, clusterOffNormalize(line))
	}
	// 固定分配表变化后合并 1 秒才写盘：先写出，记下的总是这一刻内存里的表（没有变化时什么也不写）
	env.manager.proxyPool.fixedFlush()
	fixed := ""
	if data, err := os.ReadFile(filepath.Join("runtime", proxyPoolFixedFileName)); err == nil {
		fixed = clusterOffNormalize(clusterOffSavedAt.ReplaceAllString(string(data), ""))
	} else if !os.IsNotExist(err) {
		env.t.Fatal(err)
	}
	return clusterOffPhase{Name: name, HTTP: exchanges, Logs: lines, Fixed: fixed}
}

// waitLog 等运行日志里出现包含 fragment 的一行
func (env *clusterOffEnv) waitLog(fragment string, timeout time.Duration) bool {
	return waitUntil(timeout, func() bool {
		env.manager.requests.mu.Lock()
		defer env.manager.requests.mu.Unlock()
		for _, entry := range env.manager.requests.logs[env.logged:] {
			if strings.Contains(entry.Message, fragment) {
				return true
			}
		}
		return false
	})
}

// settleLogs 等运行日志在 quiet 内不再增加（目录扫描在导入之后还有收尾）
func (env *clusterOffEnv) settleLogs(quiet time.Duration) {
	count := -1
	stableSince := time.Now()
	for {
		env.manager.requests.mu.Lock()
		current := len(env.manager.requests.logs)
		env.manager.requests.mu.Unlock()
		if current != count {
			count, stableSince = current, time.Now()
		} else if time.Since(stableSince) >= quiet {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// clusterOffFiles 返回工作目录下的文件树：相对路径与权限（目录以 / 结尾）
func clusterOffFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		name := filepath.ToSlash(path)
		if entry.IsDir() {
			name += "/"
		}
		files = append(files, fmt.Sprintf("%s %04o", name, info.Mode().Perm()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// runClusterOffScenario 跑一遍金样场景，返回编码后的 JSON
func runClusterOffScenario(t *testing.T) []byte {
	t.Helper()
	env := newClusterOffEnv(t)
	var record clusterOffRecord
	record.Phases = append(record.Phases, env.phase("装配"))

	// 1. 接口：多服务器的管理接口与节点内部接口关闭时都不存在
	var exchanges []clusterOffExchange
	exchanges = append(exchanges,
		env.request(http.MethodGet, "/health", false, false, nil, ""),
		env.request(http.MethodGet, "/api/cluster/summary", false, false, nil, ""),
		env.request(http.MethodGet, "/api/cluster/summary", true, false, nil, ""),
		env.request(http.MethodPut, "/api/cluster/settings", true, false, map[string]string{"Content-Type": "application/json"}, `{"mode":"controller"}`),
		env.request(http.MethodPost, "/api/cluster/nodes", true, false, map[string]string{"Content-Type": "application/json"}, `{"name":"n1"}`),
		env.request(http.MethodGet, "/internal/cluster/v1/status", false, false, nil, ""),
		env.request(http.MethodGet, "/internal/cluster/v1/status", false, false, map[string]string{"X-Cluster-Token": "golden-cluster-token"}, ""),
		env.request(http.MethodPost, "/internal/cluster/v1/claim", false, false, map[string]string{"Content-Type": "application/json"}, `{}`),
		env.request(http.MethodPost, "/internal/cluster/v1/claim", false, false,
			map[string]string{"Content-Type": "application/json", "X-Cluster-Token": "golden-cluster-token"}, `{}`),
	)
	// 转发与节点标记的请求头关闭时不起作用：带与不带逐字节相同
	plainModels := env.request(http.MethodGet, "/v1/models", false, true, nil, "")
	hopModels := env.request(http.MethodGet, "/v1/models", false, true, map[string]string{"X-Cluster-Hop": "1", "X-Cluster-Token": "golden-cluster-token"}, "")
	plainAccounts := env.request(http.MethodGet, "/api/accounts", true, false, nil, "")
	nodeAccounts := env.request(http.MethodGet, "/api/accounts", true, false, map[string]string{"X-Cluster-Node": "n1"}, "")
	for _, pair := range [][2]clusterOffExchange{{plainModels, hopModels}, {plainAccounts, nodeAccounts}} {
		if pair[0].Status != pair[1].Status || pair[0].Body != pair[1].Body || !slices.Equal(pair[0].Header, pair[1].Header) {
			t.Fatalf("多服务器的请求头不应改变结果：\n%s → %d %s\n%s → %d %s", pair[0].Request, pair[0].Status, pair[0].Body,
				pair[1].Request, pair[1].Status, pair[1].Body)
		}
	}
	exchanges = append(exchanges, plainModels, hopModels, plainAccounts, nodeAccounts, env.firstEvent("/api/events?cluster_node=n1"))
	record.Phases = append(record.Phases, env.phase("接口", exchanges...))

	// 2. 管理页用当前值保存一次设置（读到的设置原样提交）
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	request.Header.Set("X-Admin-Token", clusterOffToken)
	env.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("读取设置失败：%d %s", recorder.Code, recorder.Body.String())
	}
	current := clusterOffExchange{
		Request: "GET /api/config [管理令牌]", Status: recorder.Code, Header: clusterOffHeader(recorder.Header()),
		Body: clusterOffNormalize(recorder.Body.String()),
	}
	saved := env.request(http.MethodPut, "/api/config", true, false, map[string]string{"Content-Type": "application/json"}, recorder.Body.String())
	envData, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	record.Env = string(envData)
	record.Phases = append(record.Phases, env.phase("保存设置", current, saved))

	// 3. 往账户目录放一个新账户（手动停用）：等目录扫描导入、扫描收尾
	writeClusterOffAccount(t, clusterOffImported)
	if !env.waitLog("自动导入账户 | 账户="+clusterOffImported, time.Minute) {
		t.Fatal("目录扫描 1 分钟内没有导入新账户")
	}
	if _, ok := env.admin().pool.StatusOf(clusterOffImported); !ok {
		t.Fatal("导入的账户不在账户池里")
	}
	env.settleLogs(500 * time.Millisecond)
	record.Phases = append(record.Phases, env.phase("导入新账户", env.request(http.MethodGet, "/api/accounts", true, false, nil, "")))

	// 4. 删除一个账户
	deleted := env.request(http.MethodDelete, "/api/accounts/"+clusterOffDeleted, true, false, nil, "")
	record.Phases = append(record.Phases, env.phase("删除账户", deleted, env.request(http.MethodGet, "/api/accounts", true, false, nil, "")))

	// 5. 停止再启动生成服务（全部账户停用：重新装配后启动按没有可用账户结束）
	stopped := env.request(http.MethodPost, "/api/control/stop", true, false, nil, "")
	started := env.request(http.MethodPost, "/api/control/start", true, false, nil, "")
	record.Phases = append(record.Phases, env.phase("停止再启动", stopped, started, env.request(http.MethodGet, "/api/accounts", true, false, nil, "")))

	// 6. 关闭（与进程退出相同）
	env.close()
	record.Phases = append(record.Phases, env.phase("关闭"))
	record.Files = clusterOffFiles(t)
	for _, path := range []string{filepath.Join("runtime", "cluster"), filepath.Join("auth", ".staging"), filepath.Join("auth", ".incoming")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("集群模式关闭时不应有 %s：%v", path, err)
		}
	}
	// 不转义 <、>、&：规范化的占位（<时刻> 等）与正文里的 HTML 在金样文件里保持原样，便于阅读与比对
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(record); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// TestClusterOffGolden 多服务器关闭（默认）时，场景的全部可观察输出与加入多服务器之前的代码逐字节相同
func TestClusterOffGolden(t *testing.T) {
	path, err := filepath.Abs(filepath.Join("testdata", clusterOffGoldenFile))
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	t.Run("场景", func(t *testing.T) { got = runClusterOffScenario(t) })
	if t.Failed() {
		return
	}
	if *updateGolden {
		// 生成时再跑一遍，两遍逐字节相同才写入（金样本身不能带随运行变化的内容）
		var again []byte
		t.Run("再跑一遍", func(t *testing.T) { again = runClusterOffScenario(t) })
		if t.Failed() {
			return
		}
		if !bytes.Equal(again, got) {
			t.Fatalf("同一场景跑两遍结果不同：%s", goldenDiff(got, again))
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取金样失败（先用 -update 生成）: %v", err)
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("与金样不同：%s", goldenDiff(want, got))
	}
}

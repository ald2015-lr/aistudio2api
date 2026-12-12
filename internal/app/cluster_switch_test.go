package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器模式的热切换（保存设置时单机 ↔ 主控）与多服务器设置接口（PUT /api/cluster/settings）：真实的管理器按金样的接线装配（单机的
// 金样场景或主控测试环境，账户全部手动停用，不发上游请求）。热开启的主控把登记协程的合并窗口与兜底周期改为 1 小时（enableHook），
// 测试不等它；要等合并窗口的放进 synctest 气泡

// newSwitchOffEnv 为单机（集群模式关闭）的金样场景：autoStart 为 AUTO_START；热开启的主控的登记协程闲着（合并窗口与兜底周期 1 小时）
func newSwitchOffEnv(t *testing.T, autoStart bool) *clusterOffEnv {
	t.Helper()
	useClusterGOOS(t, "linux")
	env := startClusterOffEnv(t, clusterOffFixture(t, autoStart), false)
	if mode := env.manager.cluster.currentMode(); mode != clusterOff {
		t.Fatalf("应以单机启动：%s", mode)
	}
	quietEnable(env.manager, nil)
	return env
}

// quietEnable 让热开启的主控的登记协程闲着（合并窗口与兜底周期 1 小时）；also 不为 nil 时另在同一个钩子里调用
func quietEnable(manager *runtimeManager, also func(controller *clusterControllerRuntime)) {
	manager.cluster.enableHook = func(controller *clusterControllerRuntime) {
		controller.debounce, controller.tick = time.Hour, time.Hour
		if also != nil {
			also(controller)
		}
	}
}

// writeEnvClusterMode 手动改 .env 里的 CLUSTER_MODE：去掉原来的那一行，value 不为空时在末尾写上 CLUSTER_MODE=value
func writeEnvClusterMode(t *testing.T, value string) {
	t.Helper()
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if line != "" && !strings.HasPrefix(line, "CLUSTER_MODE=") {
			lines = append(lines, line)
		}
	}
	text := strings.Join(lines, "")
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if value != "" {
		text += "CLUSTER_MODE=" + value + "\n"
	}
	if err := os.WriteFile(".env", []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// switchDo 经处理器发一次带管理令牌的请求，返回原样的响应
func switchDo(t *testing.T, handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Header.Set("X-Admin-Token", clusterOffToken)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// currentConfigBody 读管理页的设置（GET /api/config），mutate 不为 nil 时改动后返回 PUT 的请求体
func currentConfigBody(t *testing.T, handler http.Handler, mutate func(map[string]any)) string {
	t.Helper()
	recorder := switchDo(t, handler, http.MethodGet, "/api/config", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("读取设置：%d %s", recorder.Code, recorder.Body.String())
	}
	var value map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(value)
	}
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// saveConfig 管理页保存一次设置（PUT /api/config），mutate 为 nil 时原样保存当前值；要求 200
func saveConfig(t *testing.T, handler http.Handler, mutate func(map[string]any)) {
	t.Helper()
	if recorder := switchDo(t, handler, http.MethodPut, "/api/config", currentConfigBody(t, handler, mutate)); recorder.Code != http.StatusOK {
		t.Fatalf("保存设置：%d %s", recorder.Code, recorder.Body.String())
	}
}

// putClusterSettings 调多服务器设置接口（PUT /api/cluster/settings）
func putClusterSettings(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	return switchDo(t, handler, http.MethodPut, "/api/cluster/settings", body)
}

// assertClusterAdminError 断言管理接口的错误：状态码、错误代码与文案
func assertClusterAdminError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("错误正文 %q：%v", recorder.Body.String(), err)
	}
	if recorder.Code != status || payload.Error.Code != code || (message != "" && payload.Error.Message != message) {
		t.Fatalf("应为 %d %s %q：%d %s", status, code, message, recorder.Code, recorder.Body.String())
	}
}

// countLog 返回运行日志里与 line 完全相同的行数
func countLog(requests *requestRegistry, line string) int {
	count := 0
	for _, message := range serviceLogMessages(requests) {
		if message == line {
			count++
		}
	}
	return count
}

// readEnvText 返回 .env 的全部内容
func readEnvText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// assertControllerGate 断言 admin 的入口守卫是当前主控的 controllerEntryGate（账户目录为 auth 的绝对路径）
func assertControllerGate(t *testing.T, manager *runtimeManager, admin *runtimeAdmin) {
	t.Helper()
	snapshot := manager.cluster.snapshot()
	gate, ok := admin.clusterGate().(controllerEntryGate)
	root, err := filepath.Abs("auth")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.mode != clusterController || snapshot.controller == nil || !ok || gate.controller != snapshot.controller || gate.root != root {
		t.Fatalf("入口守卫应为当前主控的 controllerEntryGate：模式 %s，守卫 %#v", snapshot.mode, admin.clusterGate())
	}
}

// TestControllerHotEnable 单机运行时手动在 .env 写 CLUSTER_MODE=controller，管理页原样保存一次设置：热开启主控模式——收编（L15 一行、
// 账户=4 | 端口=3，归属表提交一次），当前实例接上这个主控的入口守卫，.env 保留这一行，服务器页摘要 200；再保存一次只唤醒登记协程，
// 不再收编、也不写 L16
func TestControllerHotEnable(t *testing.T) {
	env := newSwitchOffEnv(t, false)
	manager := env.manager
	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)

	snapshot := manager.cluster.snapshot()
	if snapshot.mode != clusterController || snapshot.controller == nil {
		t.Fatalf("保存设置后应为主控：%+v", snapshot)
	}
	assertControllerGate(t, manager, env.admin())
	controllerID := snapshot.controller.controllerID()
	if !controllerIDPattern.MatchString(controllerID) {
		t.Fatalf("主控 ID = %q", controllerID)
	}
	adopted := clusterLogControllerAdopted(controllerID, 4, 3)
	if got := logsWithPrefix(manager.requests, "集群主控："); !slices.Equal(got, []string{adopted}) {
		t.Fatalf("主控日志 = %q，期望只有 %q", got, adopted)
	}
	if !strings.HasSuffix(readEnvText(t), "CLUSTER_MODE=controller\n") {
		t.Fatalf(".env 应保留 CLUSTER_MODE=controller：%q", readEnvText(t))
	}
	dir := filepath.Join("runtime", "cluster")
	tables := openControllerTables(t, dir)
	if len(tables.Accounts()) != 4 || tables.AssignVersion() != 1 {
		t.Fatalf("收编应登记 4 个账户、提交一次：%v 版本 %d", tables.Accounts(), tables.AssignVersion())
	}
	state, exists, err := cluster.ReadControllerState(filepath.Join(dir, cluster.ControllerStateFile))
	if err != nil || !exists || state.ControllerID != controllerID || state.DisabledAt != nil {
		t.Fatalf("state.json = %+v %t %v", state, exists, err)
	}
	recorder := switchDo(t, env.handler, http.MethodGet, "/api/cluster/summary", "")
	want := `{"mode":"controller","controller_id":"` + controllerID + `","nodes":0,"local_accounts":4,"warnings":[]}` + "\n"
	if recorder.Code != http.StatusOK || recorder.Body.String() != want {
		t.Fatalf("摘要 = %d %q，期望 %q", recorder.Code, recorder.Body.String(), want)
	}
	assertPoolClusterNil(t, manager)

	saveConfig(t, env.handler, nil)
	if got := logsWithPrefix(manager.requests, "集群主控："); !slices.Equal(got, []string{adopted}) {
		t.Fatalf("再保存一次不应再收编或写 L16：%q", got)
	}
	if manager.cluster.snapshot().controller != snapshot.controller {
		t.Fatal("再保存一次不应换主控")
	}
	if got := openControllerTables(t, dir).AssignVersion(); got != 1 {
		t.Fatalf("再保存一次不应提交：版本 %d", got)
	}
}

// TestControllerHotSwitchBoot 热切换清掉启动时记下的初始实例（D3：模式变了，AUTO_START 的那一次启动要重新装配，新实例按新模式选守卫）：
// 单机 AUTO_START=true 记下了初始实例，热开启之后 boot 为空，自动启动重新装配（第二行“运行时装配 | 1/3”），新实例的守卫为主控的；
// 主控 AUTO_START=true 同样记下，用设置接口关闭之后 boot 为空，自动启动重新装配，新实例没有守卫
func TestControllerHotSwitchBoot(t *testing.T) {
	bootRecorded := func(manager *runtimeManager) bool {
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		return manager.boot != nil
	}
	autoStartRebuilds := func(t *testing.T, manager *runtimeManager) *runtimeGeneration {
		t.Helper()
		initial := manager.generation()
		built := countFactory(manager)
		ctx := context.Background()
		_, _ = manager.autoStartService(ctx)
		count := countBootLogs(manager.requests, "运行时装配 | 1/3")
		if _, err := manager.StopService(ctx); err != nil {
			t.Fatal(err)
		}
		if built.Load() != 1 || manager.generation() == initial || count != 2 {
			t.Fatalf("自动启动应重新装配：装配 %d 次，换了实例=%t，“运行时装配 | 1/3” %d 行", built.Load(), manager.generation() != initial, count)
		}
		return manager.generation()
	}

	t.Run("开启", func(t *testing.T) {
		env := newSwitchOffEnv(t, true)
		manager := env.manager
		if !bootRecorded(manager) {
			t.Fatal("单机 AUTO_START=true 应记下初始实例")
		}
		writeEnvClusterMode(t, "controller")
		saveConfig(t, env.handler, nil)
		if manager.cluster.currentMode() != clusterController {
			t.Fatal("应已开启主控模式")
		}
		if bootRecorded(manager) {
			t.Fatal("开启主控模式应清掉初始实例")
		}
		next := autoStartRebuilds(t, manager)
		assertControllerGate(t, manager, next.admin.(*runtimeAdmin))
	})

	t.Run("关闭", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{autoStart: true})
		manager := env.manager
		if !bootRecorded(manager) {
			t.Fatal("主控 AUTO_START=true 应记下初始实例")
		}
		if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
			t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
		}
		if bootRecorded(manager) {
			t.Fatal("关闭主控模式应清掉初始实例")
		}
		next := autoStartRebuilds(t, manager)
		if gate := next.admin.(*runtimeAdmin).clusterGate(); gate != nil {
			t.Fatalf("关闭之后装配的实例不应有守卫：%#v", gate)
		}
	})
}

// TestControllerHotDisable 主控用设置接口关闭主控模式：.env 的最后一行改为 CLUSTER_MODE=off，先 L27 再 L20，当前实例的守卫去掉，登记协程
// 停止，state.json 记下关闭的时刻，服务器页摘要 404；之后手动改回 controller 并保存设置：重新收编（第二行 L15），主控 ID 与原有记录不变
func TestControllerHotDisable(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	manager := env.manager
	quietEnable(manager, nil)
	controllerID := env.controller.controllerID()
	recordsBefore := openControllerTables(t, env.dir).Accounts()

	recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`)
	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"mode":"off"}`+"\n" {
		t.Fatalf("关闭主控模式：%d %q", recorder.Code, recorder.Body.String())
	}
	if !strings.HasSuffix(readEnvText(t), "\nCLUSTER_MODE=off\n") {
		t.Fatalf(".env 应以 CLUSTER_MODE=off 结尾：%q", readEnvText(t))
	}
	messages := serviceLogMessages(manager.requests)
	saved := slices.Index(messages, clusterLogSettingsSaved("off"))
	disabled := slices.Index(messages, clusterLogControllerDisabled(controllerID))
	if saved < 0 || disabled < 0 || saved > disabled {
		t.Fatalf("应先 L27 再 L20：%q", messages)
	}
	if manager.cluster.currentMode() != clusterOff {
		t.Fatal("应已关闭主控模式")
	}
	if gate := env.admin().clusterGate(); gate != nil {
		t.Fatalf("关闭之后当前实例不应有守卫：%#v", gate)
	}
	select {
	case <-env.controller.done:
	default:
		t.Fatal("关闭之后登记协程应已停止")
	}
	state, _, err := cluster.ReadControllerState(filepath.Join(env.dir, cluster.ControllerStateFile))
	if err != nil || state.DisabledAt == nil || state.ControllerID != controllerID {
		t.Fatalf("state.json 应记下关闭的时刻：%+v %v", state, err)
	}
	if recorder := switchDo(t, env.handler, http.MethodGet, "/api/cluster/summary", ""); recorder.Code != http.StatusNotFound {
		t.Fatalf("关闭之后摘要应 404：%d %s", recorder.Code, recorder.Body.String())
	}

	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	snapshot := manager.cluster.snapshot()
	if snapshot.mode != clusterController || snapshot.controller == env.controller {
		t.Fatalf("应重新开启（新的主控运行状态）：%+v", snapshot)
	}
	adopted := clusterLogControllerAdopted(controllerID, 4, 3)
	if got := countLog(manager.requests, adopted); got != 2 {
		t.Fatalf("重新开启应再收编一次（共 2 行 L15）：%d 行，%q", got, logsWithPrefix(manager.requests, "集群主控："))
	}
	assertControllerGate(t, manager, env.admin())
	tables := openControllerTables(t, env.dir)
	if after := tables.Accounts(); len(after) != len(recordsBefore) || tables.AssignVersion() != 1 {
		t.Fatalf("原有记录应保留、不再提交：%v 版本 %d", after, tables.AssignVersion())
	}
	state, _, err = cluster.ReadControllerState(filepath.Join(env.dir, cluster.ControllerStateFile))
	if err != nil || state.DisabledAt != nil || state.ControllerID != controllerID {
		t.Fatalf("重新收编后 state.json = %+v %v", state, err)
	}
}

// TestControllerDisableStateWriteFails 关闭主控模式时 state.json 写不进去（这里换成同名目录）：L28（不带绝对路径），照样关闭并写 L20
func TestControllerDisableStateWriteFails(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	path := filepath.Join(env.dir, cluster.ControllerStateFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	lines := logsWithPrefix(env.manager.requests, "集群主控：主控身份文件写入失败 | 错误=")
	if len(lines) != 1 {
		t.Fatalf("应有一行 L28：%q", serviceLogMessages(env.manager.requests))
	}
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	assertClusterLogPathless(t, lines[0], root)
	if env.manager.cluster.currentMode() != clusterOff ||
		countLog(env.manager.requests, clusterLogControllerDisabled(env.controller.controllerID())) != 1 {
		t.Fatalf("写不进 state.json 也应关闭并写 L20：%q", serviceLogMessages(env.manager.requests))
	}
}

// TestControllerSettingsErrors 多服务器设置接口的错误：node 409 cluster_node_mode_managed；写错或为空 400 invalid_config（与 config 校验
// 同一文案）；controller 原样返回、不写文件；CLUSTER_MODE 来自进程环境变量 409 cluster_mode_from_environment；有属于节点的账户 409
// cluster_nodes_hold_accounts（这时手动改 .env 为 off 再保存设置：L21，保持主控）；.env 读不出来 409 config_unreadable。这些情形 .env 都不改
func TestControllerSettingsErrors(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	manager := env.manager
	quietEnable(manager, nil)
	before := readEnvText(t)
	unchanged := func(name string) {
		t.Helper()
		if after := readEnvText(t); after != before {
			t.Fatalf("%s：.env 不应改动", name)
		}
		if manager.cluster.currentMode() != clusterController {
			t.Fatalf("%s：应保持主控", name)
		}
	}

	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"mode":"node"}`), http.StatusConflict, "cluster_node_mode_managed", "节点模式只能由主控装机写入")
	unchanged("node")
	if _, err := config.NormalizeClusterMode("x"); err == nil || err.Error() != clusterModeInvalidMessage {
		t.Fatalf("设置接口的文案应与 config 的校验相同：%v", err)
	}
	for _, body := range []string{`{"mode":"x"}`, `{"mode":""}`, `{}`} {
		assertClusterAdminError(t, putClusterSettings(t, env.handler, body), http.StatusBadRequest, "invalid_config", clusterModeInvalidMessage)
		unchanged(body)
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":" Controller "}`); recorder.Code != http.StatusOK ||
		recorder.Body.String() != clusterSettingsFullBody(t, nil, nil, false) {
		t.Fatalf("controller 应原样返回（C3 起为全部设置）：%d %q", recorder.Code, recorder.Body.String())
	}
	unchanged("controller")

	t.Setenv("CLUSTER_MODE", "controller")
	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"mode":"off"}`), http.StatusConflict, "cluster_mode_from_environment",
		"CLUSTER_MODE 由进程环境变量设置，要在启动环境里修改")
	unchanged("进程环境变量")
	os.Unsetenv("CLUSTER_MODE")

	if _, err := env.controller.tables.Commit(cluster.TablesChange{Accounts: map[string]*cluster.AccountRecord{
		"node-owned@example.com": {Owner: "n-0a1b", Epoch: 3, State: cluster.AccountActive},
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"mode":"off"}`), http.StatusConflict, "cluster_nodes_hold_accounts",
		"还有节点持有账户，不能关闭主控模式")
	unchanged("节点持有账户")
	writeEnvClusterMode(t, "off")
	saveConfig(t, env.handler, nil)
	if manager.cluster.currentMode() != clusterController || countLog(manager.requests, clusterLogNodesHoldAccounts()) != 1 {
		t.Fatalf("手动改为 off 时还有节点持有账户：应写 L21、保持主控：%q", logsWithPrefix(manager.requests, "集群主控："))
	}
	writeEnvClusterMode(t, "controller")
	if _, err := env.controller.tables.Commit(cluster.TablesChange{Accounts: map[string]*cluster.AccountRecord{
		"node-owned@example.com": nil,
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(".env", []byte(readEnvText(t)+"AUTO_START=maybe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before = readEnvText(t)
	recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`)
	assertClusterAdminError(t, recorder, http.StatusConflict, "config_unreadable", "")
	if !strings.Contains(recorder.Body.String(), "现有配置文件读取失败，未保存（请先修正 .env）: ") {
		t.Fatalf("config_unreadable 的文案：%s", recorder.Body.String())
	}
	unchanged(".env 读不出来")
}

// TestControllerSettingsKeepsOtherLines 设置接口关闭主控模式只改 .env 里的 CLUSTER_MODE：取值无效的 REQUEST_BODY_LOG=maybe 原样保留，
// 没有写的 PRO_POOL 不补，进程环境变量 WARM_WORKER_LIMIT=7 不写进文件（Load 之后再 Save 会三样都改）
func TestControllerSettingsKeepsOtherLines(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		var lines []string
		for _, line := range strings.SplitAfter(readEnvText(t), "\n") {
			switch {
			case strings.HasPrefix(line, "PRO_POOL="):
			case strings.HasPrefix(line, "REQUEST_BODY_LOG="):
				lines = append(lines, "REQUEST_BODY_LOG=maybe\n")
			default:
				lines = append(lines, line)
			}
		}
		if err := os.WriteFile(".env", []byte(strings.Join(lines, "")), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WARM_WORKER_LIMIT", "7")
	}})
	before := readEnvText(t)
	if !strings.Contains(before, "REQUEST_BODY_LOG=maybe\n") || strings.Contains(before, "PRO_POOL=") ||
		strings.Contains(before, "WARM_WORKER_LIMIT=7\n") || !strings.HasSuffix(before, "\nCLUSTER_MODE=controller\n") {
		t.Fatalf("测试的 .env 不对：%q", before)
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	want := strings.TrimSuffix(before, "CLUSTER_MODE=controller\n") + "CLUSTER_MODE=off\n"
	if after := readEnvText(t); after != want {
		t.Fatalf("只应改 CLUSTER_MODE 一行：\n%s\n期望\n%s", after, want)
	}
}

// TestEnvSaveSerialised 写 .env 的两处（管理页保存设置、多服务器设置接口）都在 envSaveMu 内写（钩子里 TryLock 失败：写的时候锁被持有），
// 各经过一次 withEnvSave；之后重新开启、10 对并发的保存设置与关闭主控模式（-race 下运行）之后 .env 以 CLUSTER_MODE=off 结尾、读得出来
func TestEnvSaveSerialised(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	manager := env.manager
	quietEnable(manager, nil)
	var calls, unheld atomic.Int32
	manager.envSaveHook = func() {
		calls.Add(1)
		if manager.envSaveMu.TryLock() {
			unheld.Add(1)
			manager.envSaveMu.Unlock()
		}
	}
	saveConfig(t, env.handler, nil)
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	if calls.Load() != 2 || unheld.Load() != 0 {
		t.Fatalf("两处写 .env 都应在 envSaveMu 内：经过 %d 次，没持锁 %d 次", calls.Load(), unheld.Load())
	}

	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	if manager.cluster.currentMode() != clusterController {
		t.Fatal("应已重新开启")
	}
	body := currentConfigBody(t, env.handler, nil)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			switchDo(t, env.handler, http.MethodPut, "/api/config", body)
		}()
		go func() {
			defer wg.Done()
			putClusterSettings(t, env.handler, `{"mode":"off"}`)
		}()
	}
	wg.Wait()
	if unheld.Load() != 0 {
		t.Fatalf("并发写 .env 时有 %d 次没持锁", unheld.Load())
	}
	if text := readEnvText(t); !strings.HasSuffix(text, "\nCLUSTER_MODE=off\n") {
		t.Fatalf(".env 应以 CLUSTER_MODE=off 结尾：%q", text)
	}
	if loaded, err := config.Load(".env"); err != nil || loaded.Cluster.Mode != config.ClusterModeOff {
		t.Fatalf("并发保存之后 .env 应读得出来：%v %q", err, loaded.Cluster.Mode)
	}
	if manager.cluster.currentMode() != clusterOff {
		t.Fatal("应已关闭主控模式")
	}
}

// TestApplyClusterConfigSerialised 热切换全程持有 clusterSwitchMu。手动改为 controller 之后，8 个并发的热切换（applyClusterConfig，管理页
// 保存设置与设置接口写好 .env 之后都调用它；-race 下运行）只开启一次：开启时的钩子里 TryLock 失败（这时没有保存设置在跑，锁只可能被
// 热切换自己持有，结果不取决于调度），一个主控、一行 L15、一个登记协程，归属表只提交一次。之后 8 个并发的保存设置只唤醒登记协程，
// 不再开启
func TestApplyClusterConfigSerialised(t *testing.T) {
	env := newSwitchOffEnv(t, false)
	manager := env.manager
	var enables, unheld atomic.Int32
	quietEnable(manager, func(*clusterControllerRuntime) {
		enables.Add(1)
		if manager.clusterSwitchMu.TryLock() {
			unheld.Add(1)
			manager.clusterSwitchMu.Unlock()
		}
	})
	writeEnvClusterMode(t, "controller")
	starts := clusterRegistrarStarts.Load()
	concurrently := func(call func()) {
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				call()
			}()
		}
		wg.Wait()
	}
	assertOnce := func(t *testing.T, stage string) {
		t.Helper()
		if enables.Load() != 1 || unheld.Load() != 0 {
			t.Fatalf("%s：应只开启一次、开启时持有 clusterSwitchMu：开启 %d 次，没持锁 %d 次", stage, enables.Load(), unheld.Load())
		}
		if got := len(logsWithPrefix(manager.requests, "集群主控：已收编本机账户")); got != 1 {
			t.Fatalf("%s：应只有一行 L15：%d", stage, got)
		}
		if got := clusterRegistrarStarts.Load() - starts; got != 1 {
			t.Fatalf("%s：应只启动一个登记协程：%d", stage, got)
		}
		if got := openControllerTables(t, filepath.Join("runtime", "cluster")).AssignVersion(); got != 1 {
			t.Fatalf("%s：归属表应只提交一次：版本 %d", stage, got)
		}
		assertControllerGate(t, manager, env.admin())
	}

	concurrently(manager.applyClusterConfig)
	assertOnce(t, "并发热切换")

	body := currentConfigBody(t, env.handler, nil)
	concurrently(func() {
		if recorder := switchDo(t, env.handler, http.MethodPut, "/api/config", body); recorder.Code != http.StatusOK {
			t.Errorf("保存设置：%d %s", recorder.Code, recorder.Body.String())
		}
	})
	assertOnce(t, "并发保存设置")
}

// TestControllerAuthCheckSerialisedWithEnable 主控对账户目录的检查（多个账户目录 400）与写 .env 在 clusterSwitchMu 内一起做完，另一次保存
// 的热开启不会落在两者之间（否则单机时检查放行了多个账户目录、主控随后开启、再把多个账户目录写进 .env，主控开着而下一次装配与重启都会
// 因账户目录失败）。单机、手动改为 controller（保存 A 已经写好单个目录）之后，保存 B 把账户目录改为 auth,other：
//   - 保存 A 的热切换到来时保存 B 正在写 .env：B 持有 clusterSwitchMu（钩子里 TryLock 失败），热切换等 B 写完再读 .env，看到多个账户
//     目录写 L24、保持单机——与一次只有一个保存时相同，不会出现主控开着、.env 里是多个账户目录（钩子等热切换停在取锁上、或热切换
//     不取锁而已经做完，再让 B 写：结果不取决于调度）；
//   - 保存 A 的热切换在 B 等 clusterSwitchMu 时开启了主控：B 拿到锁之后才检查，按主控回 400 invalid_config，.env 保留单个目录
func TestControllerAuthCheckSerialisedWithEnable(t *testing.T) {
	multi := func(value map[string]any) { value["auth_states"] = "auth,other" }
	assertNotBroken := func(t *testing.T, manager *runtimeManager) {
		t.Helper()
		loaded, err := config.Load(".env")
		if err != nil {
			t.Fatal(err)
		}
		if manager.cluster.currentMode() == clusterController && loaded.AuthStates != "auth" {
			t.Fatalf("主控开着，.env 里的账户目录却是 %q", loaded.AuthStates)
		}
	}

	t.Run("热开启落在写 .env 时", func(t *testing.T) {
		env := newSwitchOffEnv(t, false)
		manager := env.manager
		writeEnvClusterMode(t, "controller")
		body := currentConfigBody(t, env.handler, multi)
		var calls, unheld atomic.Int32
		applied := make(chan struct{})
		manager.envSaveHook = func() {
			if calls.Add(1) != 1 {
				return
			}
			// 保存 A 写好 .env 之后的热切换此刻到来；检查与写入之间没有持有 clusterSwitchMu 时（修正之前）它先开启主控，等它做完
			held := !manager.clusterSwitchMu.TryLock()
			if !held {
				manager.clusterSwitchMu.Unlock()
				unheld.Add(1)
			}
			go func() {
				manager.applyClusterConfig()
				close(applied)
			}()
			if !held {
				<-applied
				return
			}
			// B 持有锁：等热切换停在 clusterSwitchMu 的取锁上（热切换不取锁时等它做完）再让 B 写，热切换读到的 .env 不取决于调度
			waitMutexLockIn(t, "(*runtimeManager).applyClusterConfig(", applied)
		}
		recorder := switchDo(t, env.handler, http.MethodPut, "/api/config", body)
		<-applied
		if unheld.Load() != 0 {
			t.Fatal("写 .env 时应持有 clusterSwitchMu（检查与写入之间不能热开启）")
		}
		if recorder.Code != http.StatusOK {
			t.Fatalf("单机时检查放行，保存应成功：%d %s", recorder.Code, recorder.Body.String())
		}
		assertNotBroken(t, manager)
		if manager.cluster.currentMode() != clusterOff || len(logsWithPrefix(manager.requests, "集群主控：已收编本机账户")) != 0 {
			t.Fatal("热切换看到多个账户目录时应保持单机、不收编")
		}
		refused := clusterLogEnableRefused("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径")
		if lines := logsWithPrefix(manager.requests, "集群："); len(lines) == 0 || slices.ContainsFunc(lines, func(line string) bool {
			return line != refused
		}) {
			t.Fatalf("应只有 L24（账户目录不是单个目录）：%q", lines)
		}
		if text := readEnvText(t); !slices.Contains(strings.Split(text, "\n"), "AISTUDIO_AUTH_STATES=auth,other") ||
			!strings.HasSuffix(text, "\nCLUSTER_MODE=controller\n") {
			t.Fatalf(".env 应为保存 B 写的多个账户目录、保留 CLUSTER_MODE 原行：%q", text)
		}
	})

	t.Run("热开启在检查之前", func(t *testing.T) {
		env := newSwitchOffEnv(t, false)
		manager := env.manager
		writeEnvClusterMode(t, "controller")
		body := currentConfigBody(t, env.handler, multi)
		before := readEnvText(t)
		// 保存 A 的热切换正持有 clusterSwitchMu；保存 B 到来，等它停在取锁上，再让 A 开启主控
		manager.clusterSwitchMu.Lock()
		done := make(chan *httptest.ResponseRecorder)
		go func() { done <- switchDo(t, env.handler, http.MethodPut, "/api/config", body) }()
		waitMutexLockIn(t, "(*runtimeManager).UpdateRuntimeConfig", nil)
		manager.applyClusterConfigLocked()
		manager.clusterSwitchMu.Unlock()
		recorder := <-done
		assertClusterAdminError(t, recorder, http.StatusBadRequest, "invalid_config",
			"集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径")
		if manager.cluster.currentMode() != clusterController || len(logsWithPrefix(manager.requests, "集群主控：已收编本机账户")) != 1 {
			t.Fatal("保存 A 应已开启主控、收编一次")
		}
		if text := readEnvText(t); text != before {
			t.Fatalf("主控模式下多个账户目录的保存不应改 .env：\n之前 %q\n之后 %q", before, text)
		}
		assertNotBroken(t, manager)
	})
}

// TestRuntimeConfigSavePanicReleasesLocks 管理页保存设置在 clusterSwitchMu 内写 .env 时 panic（管理接口没有 api 层的恢复，由 net/http
// 恢复、进程照常运行；这里同样恢复）：clusterSwitchMu 与 envSaveMu 都已放开（clusterSwitchMu 不经 defer 放开时一直被持有，之后的保存设置
// 与热切换都会卡住），.env 没改；之后再保存一次照常 200，手动改为 controller 再保存照常热开启主控
func TestRuntimeConfigSavePanicReleasesLocks(t *testing.T) {
	env := newSwitchOffEnv(t, false)
	manager := env.manager
	const probe = "写 .env 时 panic"
	var fired atomic.Bool
	manager.envSaveHook = func() {
		if fired.CompareAndSwap(false, true) {
			panic(probe)
		}
	}
	before := readEnvText(t)
	body := currentConfigBody(t, env.handler, nil)
	recovered := func() (value any) {
		defer func() { value = recover() }()
		switchDo(t, env.handler, http.MethodPut, "/api/config", body)
		return nil
	}()
	if recovered != probe {
		t.Fatalf("保存设置应在写 .env 时 panic：%v", recovered)
	}
	for _, held := range []struct {
		name string
		mu   *sync.Mutex
	}{{"clusterSwitchMu", &manager.clusterSwitchMu}, {"envSaveMu", &manager.envSaveMu}} {
		if !held.mu.TryLock() {
			t.Fatalf("panic 之后 %s 仍被持有：之后的保存设置与热切换都会卡住", held.name)
		}
		held.mu.Unlock()
	}
	if after := readEnvText(t); after != before {
		t.Fatalf("panic 在写 .env 之前，.env 不应改：\n之前 %q\n之后 %q", before, after)
	}
	saveConfig(t, env.handler, nil)
	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	assertControllerGate(t, manager, env.admin())
}

// waitMutexLockIn 等到有一个协程停在 sync.Mutex.Lock 上、调用栈里有 frame，或 done 已关闭（done 可以为 nil；就绪轮询，最多 10 秒）
func waitMutexLockIn(t *testing.T, frame string, done <-chan struct{}) {
	t.Helper()
	buf := make([]byte, 1<<20)
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-done:
			return
		default:
		}
		n := runtime.Stack(buf, true)
		for _, goroutine := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(goroutine, "[sync.Mutex.Lock") && strings.Contains(goroutine, frame) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("10 秒内没有协程停在 %s 的取锁上", frame)
		}
		time.Sleep(time.Millisecond)
	}
}

// blockFactory 让下一次装配在建好生成服务实例之后停住（入口守卫已按装配开始时的模式选好），entered 在停住时关闭，关闭 release 之后放行
func blockFactory(manager *runtimeManager) (entered <-chan struct{}, release chan<- struct{}) {
	in, out := make(chan struct{}), make(chan struct{})
	original := manager.factory
	var once sync.Once
	manager.factory = func(launchCtx, parent context.Context, cfg config.Config, requests *requestRegistry) (*runtimeGeneration, error) {
		generation, err := original(launchCtx, parent, cfg, requests)
		once.Do(func() { close(in) })
		<-out
		return generation, err
	}
	return in, out
}

// startBlocked 在后台启动生成服务，等装配停住之后调用 during，再放行并等启动结束（没有可用账户，启动会失败），返回换上的实例
func startBlocked(t *testing.T, manager *runtimeManager, during func()) *runtimeGeneration {
	t.Helper()
	initial := manager.generation()
	entered, release := blockFactory(manager)
	done := make(chan struct{})
	ctx := context.Background()
	go func() {
		defer close(done)
		_, _ = manager.StartService(ctx)
	}()
	select {
	case <-entered:
	case <-time.After(60 * time.Second):
		t.Fatal("装配没有开始")
	}
	during()
	close(release)
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("启动没有结束")
	}
	if _, err := manager.StopService(ctx); err != nil {
		t.Fatal(err)
	}
	next := manager.generation()
	if next == initial {
		t.Fatal("启动应换上新装配的实例")
	}
	return next
}

// TestInstallRefreshesGate 装配在热切换之前开始、之后才换上（installGeneration 在 manager.mu 内按换上这一刻的模式重新接守卫）：按单机
// 装配、期间开启主控模式 → 换上的实例接上当前主控的守卫，没有 L30；按主控装配、期间关闭 → 换上的实例没有守卫
func TestInstallRefreshesGate(t *testing.T) {
	t.Run("装配期间开启", func(t *testing.T) {
		env := newSwitchOffEnv(t, false)
		next := startBlocked(t, env.manager, func() {
			writeEnvClusterMode(t, "controller")
			saveConfig(t, env.handler, nil)
			if env.manager.cluster.currentMode() != clusterController {
				t.Fatal("应已开启主控模式")
			}
		})
		assertControllerGate(t, env.manager, next.admin.(*runtimeAdmin))
		if got := logsWithPrefix(env.manager.requests, "集群主控：新装配的生成服务没有接上入口守卫"); len(got) != 0 {
			t.Fatalf("不应有 L30：%q", got)
		}
	})
	t.Run("装配期间关闭", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{})
		next := startBlocked(t, env.manager, func() {
			if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
				t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
			}
		})
		if gate := next.admin.(*runtimeAdmin).clusterGate(); gate != nil {
			t.Fatalf("关闭之后换上的实例不应有守卫：%#v", gate)
		}
	})
}

// TestRefreshGateLocked refreshGateLocked 的各种情形：主控给没有守卫或守卫属于别的主控的实例接上当前主控的守卫（已是当前主控的不动）；账户目录
// 不是单个目录时去掉守卫、返回不带绝对路径的 L30；单机去掉主控的守卫；集群模式关闭、守卫为空时什么也不做；nil 接收者、nil 实例与
// 不是 runtimeAdmin 的实例（测试替身）什么也不做
func TestRefreshGateLocked(t *testing.T) {
	t.Chdir(t.TempDir())
	root, err := filepath.Abs("auth")
	if err != nil {
		t.Fatal(err)
	}
	current := &clusterControllerRuntime{}
	other := &clusterControllerRuntime{}
	controllerState := clusterStartup{mode: clusterController, controller: current}.runtime()
	offState := clusterStartup{mode: clusterOff}.runtime()
	generation := func(authStates string, gate clusterEntryGate) (*runtimeGeneration, *runtimeAdmin) {
		admin := &runtimeAdmin{}
		admin.setClusterGate(gate)
		return &runtimeGeneration{admin: admin, config: config.Config{AuthStates: authStates}}, admin
	}

	for _, test := range []struct {
		name    string
		state   *clusterRuntime
		auth    string
		gate    clusterEntryGate
		want    clusterEntryGate
		warning string
	}{
		{"主控、没有守卫", controllerState, "auth", nil, controllerEntryGate{controller: current, root: root}, ""},
		{"主控、别的主控的守卫", controllerState, "auth", controllerEntryGate{controller: other, root: "x"},
			controllerEntryGate{controller: current, root: root}, ""},
		{"主控、已是当前主控", controllerState, "auth,other", controllerEntryGate{controller: current, root: "kept"},
			controllerEntryGate{controller: current, root: "kept"}, ""},
		{"主控、账户目录不是单个目录", controllerState, "auth,other", controllerEntryGate{controller: other, root: "x"}, nil,
			clusterLogGateMissing("集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径")},
		{"单机、主控的守卫", offState, "auth", controllerEntryGate{controller: current, root: root}, nil, ""},
		{"单机、没有守卫", offState, "auth", nil, nil, ""},
		{"nil 接收者", nil, "auth", controllerEntryGate{controller: current, root: root}, controllerEntryGate{controller: current, root: root}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			next, admin := generation(test.auth, test.gate)
			if warning := test.state.refreshGateLocked(next); warning != test.warning {
				t.Fatalf("warning = %q，期望 %q", warning, test.warning)
			}
			if gate := admin.clusterGate(); gate != test.want {
				t.Fatalf("守卫 = %#v，期望 %#v", gate, test.want)
			}
			if test.warning != "" {
				assertClusterLogPathless(t, test.warning, root)
			}
		})
	}
	if warning := controllerState.refreshGateLocked(nil); warning != "" {
		t.Fatal("nil 实例应什么也不做")
	}
	if warning := controllerState.refreshGateLocked(&runtimeGeneration{admin: &controllerCreateAdmin{}}); warning != "" {
		t.Fatal("不是 runtimeAdmin 的实例应什么也不做")
	}
}

// TestGateForSnapshotRace gateFor 与反复的开启、关闭并发（-race 下运行）：读一次快照，不会返回主控为空的 controllerEntryGate，也不出错；
// 最后开启时返回当前主控的守卫
func TestGateForSnapshotRace(t *testing.T) {
	env := newSwitchOffEnv(t, false)
	manager := env.manager
	cfg := manager.generation().config
	stop := make(chan struct{})
	var bad atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			gate, err := manager.cluster.gateFor(cfg)
			if err != nil {
				bad.Add(1)
			}
			if typed, ok := gate.(controllerEntryGate); ok && typed.controller == nil {
				bad.Add(1)
			}
		}
	}()
	for range 10 {
		writeEnvClusterMode(t, "controller")
		manager.applyClusterConfig()
		writeEnvClusterMode(t, "off")
		manager.applyClusterConfig()
	}
	close(stop)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("gateFor 返回了 %d 次错误或主控为空的守卫", bad.Load())
	}
	writeEnvClusterMode(t, "controller")
	manager.applyClusterConfig()
	gate, err := manager.cluster.gateFor(cfg)
	if typed, ok := gate.(controllerEntryGate); err != nil || !ok || typed.controller != manager.cluster.snapshot().controller {
		t.Fatalf("开启之后 gateFor = %#v %v", gate, err)
	}
	if got := len(logsWithPrefix(manager.requests, "集群主控：已收编本机账户")); got != 11 {
		t.Fatalf("每次开启都应收编一次：%d 行 L15", got)
	}
}

// TestControllerPortsResyncKick 主控在管理页改端口段：保存设置本身唤醒登记协程，一个合并窗口（1 秒）之后 ports.json 跟着改，不用调 flush
// （synctest：整个主控测试环境——管理器、主控、唤醒通道、ctx 与登记协程——都在气泡里建，登记协程的合并窗口恢复为 1 秒）
func TestControllerPortsResyncKick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{})
		// 合并窗口在每次唤醒时读取：这里写、之后保存设置的唤醒（同一个协程发送）才让登记协程读到
		env.controller.debounce = clusterRegistrarDebounce
		version := env.controller.tables.AssignVersion()
		saveConfig(t, env.handler, func(value map[string]any) {
			value["proxy_pool"].(map[string]any)["port_end"] = 20005
		})
		synctest.Wait()
		if got := env.controller.tables.AssignVersion(); got != version {
			t.Fatalf("合并窗口之内不应提交：版本 %d", got)
		}
		time.Sleep(clusterRegistrarDebounce)
		synctest.Wait()
		segment, ports := openControllerTables(t, env.dir).Ports()
		if segment != (cluster.PortSegment{Start: 20001, End: 20005}) || len(ports) != 5 || env.controller.tables.AssignVersion() != version+1 {
			t.Fatalf("保存设置之后一个合并窗口内应提交一次：端口段 %+v，端口 %v，版本 %d", segment, ports, env.controller.tables.AssignVersion())
		}
		assertPoolClusterNil(t, env.manager)
		env.close()
	})
}

// TestClusterModeNodeRequestLogged 手动把 .env 改为 CLUSTER_MODE=node 再保存设置两次：单机与主控都不切换，各只写一行 L23（带重启后的后果），
// 单机不建 runtime/cluster
func TestClusterModeNodeRequestLogged(t *testing.T) {
	t.Run("单机", func(t *testing.T) {
		env := newSwitchOffEnv(t, false)
		writeEnvClusterMode(t, "node")
		saveConfig(t, env.handler, nil)
		saveConfig(t, env.handler, nil)
		want := clusterLogNodeModeRequested(clusterOff)
		if !strings.Contains(want, "本机保持单机模式") || !strings.Contains(want, "重启后会以惰性节点启动") {
			t.Fatalf("L23 = %q", want)
		}
		if got := logsWithPrefix(env.manager.requests, "集群"); !slices.Equal(got, []string{want}) {
			t.Fatalf("应只有一行 L23：%q", got)
		}
		if env.manager.cluster.currentMode() != clusterOff {
			t.Fatal("应保持单机")
		}
		if _, err := os.Stat(filepath.Join("runtime", "cluster")); !os.IsNotExist(err) {
			t.Fatalf("单机不应建 runtime/cluster：%v", err)
		}
	})
	t.Run("主控", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{})
		writeEnvClusterMode(t, "node")
		saveConfig(t, env.handler, nil)
		saveConfig(t, env.handler, nil)
		if got := countLog(env.manager.requests, clusterLogNodeModeRequested(clusterController)); got != 1 {
			t.Fatalf("应只有一行 L23：%d", got)
		}
		if env.manager.cluster.snapshot().controller != env.controller {
			t.Fatal("应保持原来的主控")
		}
	})
}

// TestControllerEnableRefused 不能开启主控模式时写 L24（原因不带绝对路径、不带“|”）、保持单机，当前实例没有入口守卫，也不写别的多服务器
// 日志（如 L30）：不是 Linux、保存的账户目录是逗号分隔的多个路径、当前实例按多个账户目录装配而保存设置改为单个目录（改账户目录要重新
// 装配才生效，当前实例的配置不变；这三种不建 runtime/cluster）；state.json 读不出来、accounts.json 读不出来（文件内容原样留着，不新建
// state.json）。读之前已经把过宽的权限（文件 0644、目录 0755）改为 0600/0700 的，L24 之前写权限修正提示（state.json 坏了时还没到目录
// 那一步，目录不动）
func TestControllerEnableRefused(t *testing.T) {
	for _, test := range []struct {
		name    string
		goos    string
		prepare func(t *testing.T, dir string)
		active  string // 不为空时当前实例按这个账户目录装配（之后保存设置按 mutate 改）
		mutate  func(map[string]any)
		reason  string // L24 的原因（为空时按 prefix 核对开头）
		prefix  string
		corrupt string            // 读不出来的文件（内容原样留着）
		notes   []string          // L24 之前的权限修正提示
		modes   map[string]uint32 // 之后的权限（"" 为 runtime/cluster）
	}{
		{name: "不是 Linux", goos: "windows", reason: clusterEnableUnsupported},
		{name: "多个账户目录", goos: "linux", mutate: func(value map[string]any) { value["auth_states"] = "auth,other" },
			reason: "集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径"},
		{name: "当前实例是多个账户目录", goos: "linux", active: "auth,other",
			mutate: func(value map[string]any) { value["auth_states"] = "auth" },
			reason: "集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径"},
		{
			name: "state.json 读不出来", goos: "linux",
			prepare: func(t *testing.T, dir string) {
				writeClusterModeStateFile(t, dir, "corrupt")
				chmodClusterTest(t, filepath.Join(dir, cluster.ControllerStateFile), 0o644)
				chmodClusterTest(t, dir, 0o755)
			},
			prefix: "主控身份文件读不出来（runtime/cluster/state.json）：", corrupt: cluster.ControllerStateFile,
			notes: []string{clusterLogFileModeRepaired(cluster.ControllerStateFile)},
			modes: map[string]uint32{"": 0o755, cluster.ControllerStateFile: 0o600},
		},
		{
			name: "accounts.json 读不出来", goos: "linux",
			prepare: func(t *testing.T, dir string) {
				writeClusterModeRaw(t, filepath.Join(dir, "accounts.json"), []byte("not json"))
				chmodClusterTest(t, filepath.Join(dir, "accounts.json"), 0o644)
				chmodClusterTest(t, dir, 0o755)
			},
			prefix: "归属表读不出来（runtime/cluster）：", corrupt: "accounts.json",
			notes: []string{clusterLogDirModeRepaired("cluster"), clusterLogFileModeRepaired("accounts.json")},
			modes: map[string]uint32{"": 0o700, "accounts.json": 0o600},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			useClusterGOOS(t, "linux")
			loaded := clusterOffFixture(t, false)
			if test.active != "" {
				if err := os.Mkdir("other", 0o700); err != nil {
					t.Fatal(err)
				}
				loaded.AuthStates = test.active
				if err := loaded.Save(".env"); err != nil {
					t.Fatal(err)
				}
				var err error
				if loaded, err = config.Load(".env"); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join("runtime", "cluster")
			var before []byte
			if test.prepare != nil {
				test.prepare(t, dir)
				data, err := os.ReadFile(filepath.Join(dir, test.corrupt))
				if err != nil {
					t.Fatal(err)
				}
				before = data
			}
			env := startClusterOffEnv(t, loaded, false)
			useClusterGOOS(t, test.goos)
			writeEnvClusterMode(t, "controller")
			logged := len(serviceLogMessages(env.manager.requests))
			saveConfig(t, env.handler, test.mutate)
			if env.manager.cluster.currentMode() != clusterOff {
				t.Fatal("应保持单机")
			}
			if gate := env.admin().clusterGate(); gate != nil {
				t.Fatalf("当前实例不应接上入口守卫：%#v", gate)
			}
			if test.active != "" {
				saved, err := config.Load(".env")
				if err != nil {
					t.Fatal(err)
				}
				env.manager.mu.RLock()
				active := env.manager.current.config.AuthStates
				env.manager.mu.RUnlock()
				if active != test.active || saved.AuthStates != "auth" || saved.Cluster.Mode != config.ClusterModeController {
					t.Fatalf("应为当前实例 %q、保存的单个目录与 controller：当前实例 %q，保存的 %q %q", test.active, active,
						saved.AuthStates, saved.Cluster.Mode)
				}
			}
			var lines []string
			for _, message := range serviceLogMessages(env.manager.requests)[logged:] {
				if strings.HasPrefix(message, "集群") {
					lines = append(lines, message)
				}
			}
			if len(lines) != len(test.notes)+1 || !slices.Equal(lines[:len(test.notes)], test.notes) ||
				!strings.HasPrefix(lines[len(test.notes)], "集群：不能开启主控模式 | 原因=") {
				t.Fatalf("保存设置之后的多服务器日志 = %q，期望权限修正提示 %q 之后一行 L24", lines, test.notes)
			}
			root, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			last := lines[len(lines)-1]
			assertClusterLogPathless(t, last, root)
			reason := strings.TrimPrefix(last, "集群：不能开启主控模式 | 原因=")
			if strings.Contains(reason, "|") || (test.reason != "" && reason != test.reason) || !strings.HasPrefix(reason, test.prefix) {
				t.Fatalf("L24 的原因 = %q，期望 %q（开头 %q）", reason, test.reason, test.prefix)
			}
			if test.prepare == nil {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("不应建 runtime/cluster：%v", err)
				}
				return
			}
			if data, err := os.ReadFile(filepath.Join(dir, test.corrupt)); err != nil || string(data) != string(before) {
				t.Fatalf("%s 应原样留着：%q %v", test.corrupt, data, err)
			}
			if test.corrupt != cluster.ControllerStateFile {
				if _, err := os.Stat(filepath.Join(dir, cluster.ControllerStateFile)); !os.IsNotExist(err) {
					t.Fatalf("不能开启时不应新建 state.json：%v", err)
				}
			}
			for name, want := range test.modes {
				if info, err := os.Stat(filepath.Join(dir, name)); err != nil || uint32(info.Mode().Perm()) != want {
					t.Fatalf("%q 的权限应为 %o：%v %v", name, want, info, err)
				}
			}
		})
	}
}

// TestControllerInvalidIDOncePerProcess L31（账户目录名不能登记进归属表）每个进程只写一次：以主控启动时写过，用设置接口关闭、再热开启
// （重新收编，新的主控）时不再写
func TestControllerInvalidIDOncePerProcess(t *testing.T) {
	long := strings.Repeat("x", 190) + "@example.com"
	env := newControllerTestEnv(t, controllerTestOptions{accounts: append(slices.Clone(clusterOffAccounts), long)})
	manager := env.manager
	quietEnable(manager, nil)
	invalid := clusterLogInvalidAccountID("账户 ID 超过 200 字节")
	if got := countLog(manager.requests, invalid); got != 1 {
		t.Fatalf("以主控启动时应写一行 L31：%d", got)
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	snapshot := manager.cluster.snapshot()
	if snapshot.mode != clusterController || snapshot.controller == env.controller {
		t.Fatal("应已热开启、换了新的主控")
	}
	if got := len(logsWithPrefix(manager.requests, "集群主控：已收编本机账户")); got != 2 {
		t.Fatalf("以主控启动与重新开启各应收编一次：%d", got)
	}
	if got := countLog(manager.requests, invalid); got != 1 {
		t.Fatalf("重新开启之后不应再写 L31：%d 行", got)
	}
}

// 编译期检查：测试替身满足 api.AdminService（TestRefreshGateLocked 用它当“不是 runtimeAdmin 的实例”）
var _ api.AdminService = (*controllerCreateAdmin)(nil)

// TestClusterModeInvalidHotReloadNoop 保存设置时 CLUSTER_MODE 取值无效（管理页顶部的无效配置提示列出）：不热切换——主控保持主控（不按
// 默认值 off 关闭），单机保持单机、不建 runtime/cluster；都不写多服务器的日志
func TestClusterModeInvalidHotReloadNoop(t *testing.T) {
	t.Run("主控", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{})
		logged := len(logsWithPrefix(env.manager.requests, "集群"))
		writeEnvClusterMode(t, "bogus")
		saveConfig(t, env.handler, nil)
		if env.manager.cluster.snapshot().controller != env.controller || len(logsWithPrefix(env.manager.requests, "集群")) != logged {
			t.Fatalf("取值无效时不应切换：%q", logsWithPrefix(env.manager.requests, "集群"))
		}
		if !strings.HasSuffix(readEnvText(t), "\nCLUSTER_MODE=bogus\n") {
			t.Fatalf("保存设置应保留原行：%q", readEnvText(t))
		}
	})
	t.Run("单机", func(t *testing.T) {
		env := newSwitchOffEnv(t, false)
		writeEnvClusterMode(t, "Controller!")
		saveConfig(t, env.handler, nil)
		if env.manager.cluster.currentMode() != clusterOff || len(logsWithPrefix(env.manager.requests, "集群")) != 0 {
			t.Fatalf("取值无效时不应切换：%q", logsWithPrefix(env.manager.requests, "集群"))
		}
		if _, err := os.Stat(filepath.Join("runtime", "cluster")); !os.IsNotExist(err) {
			t.Fatalf("不应建 runtime/cluster：%v", err)
		}
	})
}

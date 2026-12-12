package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器设置接口（GET/PUT /api/cluster/settings）的 C3 部分：主控的四个容量键逐项修改（没写的字段不改），GET 与 PUT 回答全部设置；
// 进程环境变量里设了的键不能在线改；C2 的请求（只有 mode）照旧是 C2 的回答。真实的管理器按主控测试环境装配（cluster_controller_test.go）

// clusterSettingsFullBody 为 GET/PUT /api/cluster/settings 在主控的回答：四个容量键为 values（没有时按默认值），fromEnvironment 为
// 进程环境变量里设了的键；主控公钥与指纹为空（还没有添加节点）
func clusterSettingsFullBody(t *testing.T, values map[string]any, fromEnvironment []string, modeInvalidInFile bool) string {
	t.Helper()
	full := api.ClusterSettingsFull{
		Mode: config.ClusterModeController, BrowsersPerCore: config.DefaultClusterBrowsersPerCore, BrowserMemGB: config.DefaultClusterBrowserMemGB,
		MemReserveGB: config.DefaultClusterMemReserveGB, BrowserNice: config.DefaultClusterBrowserNice,
		FromEnvironment: append([]string{}, fromEnvironment...), ModeInvalidInFile: modeInvalidInFile,
	}
	for key, value := range values {
		switch key {
		case "browsers_per_core":
			full.BrowsersPerCore = value.(int)
		case "browser_mem_gb":
			full.BrowserMemGB = value.(float64)
		case "mem_reserve_gb":
			full.MemReserveGB = value.(float64)
		case "browser_nice":
			full.BrowserNice = value.(int)
		default:
			t.Fatalf("不认识的字段 %s", key)
		}
	}
	data, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

// TestClusterSettingsGetFull 主控的 GET /api/cluster/settings 为全部设置：模式、四个容量键的默认值、from_environment 为 []、主控公钥与
// 指纹为空、mode_invalid_in_file 为 false（逐字节）
func TestClusterSettingsGetFull(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	recorder := env.do(http.MethodGet, "/api/cluster/settings", "")
	want := `{"mode":"controller","browsers_per_core":3,"browser_mem_gb":0.9,"mem_reserve_gb":6,"browser_nice":5,"from_environment":[],` +
		`"public_key":"","fingerprint":"","mode_invalid_in_file":false}` + "\n"
	if recorder.Code != http.StatusOK || recorder.Body.String() != want || recorder.Body.String() != clusterSettingsFullBody(t, nil, nil, false) {
		t.Fatalf("设置 = %d %q，期望 %q", recorder.Code, recorder.Body.String(), want)
	}
	// .env 里写了的有效值按生效值回答，写错的按默认值
	if err := os.WriteFile(".env", []byte(readEnvText(t)+"CLUSTER_BROWSER_MEM_GB=1.25\nCLUSTER_BROWSER_NICE=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder = env.do(http.MethodGet, "/api/cluster/settings", "")
	if recorder.Code != http.StatusOK || recorder.Body.String() != clusterSettingsFullBody(t, map[string]any{"browser_mem_gb": 1.25}, nil, false) {
		t.Fatalf("设置 = %d %q", recorder.Code, recorder.Body.String())
	}
}

// TestClusterSettingsPartialUpdate 只改一个容量键：200 回答全部设置；.env 为原来的内容按键的顺序多一行（其余行不变）；写一行 L49，
// 不写 L27；再提交同一个值不写文件、不再写日志；一次改几个键时按键的顺序各写一行 L49，小数按规范的写法写进 .env（JSON 的 -0 写成 0）
func TestClusterSettingsPartialUpdate(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	quietEnable(env.manager, nil)
	before := readEnvText(t)
	var saves atomic.Int32
	env.manager.envSaveHook = func() { saves.Add(1) }
	recorder := putClusterSettings(t, env.handler, `{"browser_nice":7}`)
	if recorder.Code != http.StatusOK || recorder.Body.String() != clusterSettingsFullBody(t, map[string]any{"browser_nice": 7}, nil, false) {
		t.Fatalf("改设置：%d %q", recorder.Code, recorder.Body.String())
	}
	if after := readEnvText(t); after != before+"CLUSTER_BROWSER_NICE=7\n" {
		t.Fatalf(".env 应只多一行 CLUSTER_BROWSER_NICE=7：\n%s", after)
	}
	if lines := logsWithPrefix(env.manager.requests, "多服务器设置已保存"); !slices.Equal(lines, []string{"多服务器设置已保存 | CLUSTER_BROWSER_NICE=7"}) {
		t.Fatalf("应只写一行 L49、不写 L27：%q", lines)
	}
	if env.manager.cluster.currentMode() != clusterController {
		t.Fatal("应保持主控")
	}

	written := readEnvText(t)
	if recorder := putClusterSettings(t, env.handler, `{"browser_nice":7}`); recorder.Code != http.StatusOK {
		t.Fatalf("同一个值：%d %s", recorder.Code, recorder.Body.String())
	}
	if readEnvText(t) != written || len(logsWithPrefix(env.manager.requests, "多服务器设置已保存")) != 1 {
		t.Fatalf("同一个值不应写文件、不再写日志：%q", logsWithPrefix(env.manager.requests, "多服务器设置已保存"))
	}

	recorder = putClusterSettings(t, env.handler, `{"browser_nice":9,"mem_reserve_gb":4.50,"browsers_per_core":4,"browser_mem_gb":1}`)
	want := clusterSettingsFullBody(t, map[string]any{"browser_nice": 9, "mem_reserve_gb": 4.5, "browsers_per_core": 4, "browser_mem_gb": 1.0}, nil, false)
	if recorder.Code != http.StatusOK || recorder.Body.String() != want {
		t.Fatalf("一次改几个键：%d %q", recorder.Code, recorder.Body.String())
	}
	wantEnv := strings.TrimSuffix(written, "CLUSTER_BROWSER_NICE=7\n") +
		"CLUSTER_BROWSERS_PER_CORE=4\nCLUSTER_BROWSER_MEM_GB=1\nCLUSTER_MEM_RESERVE_GB=4.5\nCLUSTER_BROWSER_NICE=9\n"
	if after := readEnvText(t); after != wantEnv {
		t.Fatalf(".env = \n%s\n期望\n%s", after, wantEnv)
	}
	wantLines := []string{
		"多服务器设置已保存 | CLUSTER_BROWSER_NICE=7", "多服务器设置已保存 | CLUSTER_BROWSERS_PER_CORE=4", "多服务器设置已保存 | CLUSTER_BROWSER_MEM_GB=1",
		"多服务器设置已保存 | CLUSTER_MEM_RESERVE_GB=4.5", "多服务器设置已保存 | CLUSTER_BROWSER_NICE=9",
	}
	if lines := logsWithPrefix(env.manager.requests, "多服务器设置已保存"); !slices.Equal(lines, wantLines) {
		t.Fatalf("L49 = %q，期望 %q", lines, wantLines)
	}
	if saves.Load() != 3 {
		t.Fatalf("三次提交都应经 withEnvSave（逐次写 .env）：%d", saves.Load())
	}
	if recorder := env.do(http.MethodGet, "/api/cluster/settings", ""); recorder.Body.String() != want {
		t.Fatalf("GET 应读到改过的值：%q", recorder.Body.String())
	}

	// JSON 的 -0 按 0：.env、L49 与回答里都是 0，不是 -0
	recorder = putClusterSettings(t, env.handler, `{"mem_reserve_gb":-0}`)
	want = clusterSettingsFullBody(t, map[string]any{"browser_nice": 9, "mem_reserve_gb": 0.0, "browsers_per_core": 4, "browser_mem_gb": 1.0}, nil, false)
	if recorder.Code != http.StatusOK || recorder.Body.String() != want || !strings.Contains(recorder.Body.String(), `"mem_reserve_gb":0,`) {
		t.Fatalf("-0：%d %q", recorder.Code, recorder.Body.String())
	}
	if after := readEnvText(t); after != strings.Replace(wantEnv, "CLUSTER_MEM_RESERVE_GB=4.5\n", "CLUSTER_MEM_RESERVE_GB=0\n", 1) {
		t.Fatalf("-0 应写成 CLUSTER_MEM_RESERVE_GB=0：\n%s", after)
	}
	wantLines = append(wantLines, "多服务器设置已保存 | CLUSTER_MEM_RESERVE_GB=0")
	if lines := logsWithPrefix(env.manager.requests, "多服务器设置已保存"); !slices.Equal(lines, wantLines) {
		t.Fatalf("-0 的 L49 = %q，期望 %q", lines, wantLines)
	}
}

// TestClusterSettingsInvalidValues 取值超出范围时 400 invalid_config，文案写明键与范围、不写原值；JSON 类型不对（整数键给小数或字符串）
// 时 400 invalid_request；有一个无效就都不写，.env 逐字节不变、不写日志
func TestClusterSettingsInvalidValues(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	before := readEnvText(t)
	for _, test := range []struct {
		body, code, message string
	}{
		{`{"browsers_per_core":0}`, "invalid_config", "CLUSTER_BROWSERS_PER_CORE 必须是 1 到 16 的整数"},
		{`{"browsers_per_core":17}`, "invalid_config", "CLUSTER_BROWSERS_PER_CORE 必须是 1 到 16 的整数"},
		{`{"browser_mem_gb":0.19}`, "invalid_config", "CLUSTER_BROWSER_MEM_GB 必须是 0.2 到 8 之间的数（GB）"},
		{`{"browser_mem_gb":8.01}`, "invalid_config", "CLUSTER_BROWSER_MEM_GB 必须是 0.2 到 8 之间的数（GB）"},
		{`{"browser_mem_gb":1e3}`, "invalid_config", "CLUSTER_BROWSER_MEM_GB 必须是 0.2 到 8 之间的数（GB）"},
		{`{"mem_reserve_gb":-1}`, "invalid_config", "CLUSTER_MEM_RESERVE_GB 必须是 0 到 64 之间的数（GB）"},
		{`{"mem_reserve_gb":64.5}`, "invalid_config", "CLUSTER_MEM_RESERVE_GB 必须是 0 到 64 之间的数（GB）"},
		{`{"browser_nice":-1}`, "invalid_config", "CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数"},
		{`{"browser_nice":20}`, "invalid_config", "CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数"},
		{`{"browser_nice":7,"browsers_per_core":99}`, "invalid_config", "CLUSTER_BROWSERS_PER_CORE 必须是 1 到 16 的整数"},
		{`{"mode":"off","browser_nice":20}`, "invalid_config", "CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数"},
		{`{"browser_nice":5.5}`, "invalid_request", ""},
		{`{"browser_nice":"7"}`, "invalid_request", ""},
		{`{"browser_mem_gb":1e999}`, "invalid_request", ""},
	} {
		recorder := putClusterSettings(t, env.handler, test.body)
		assertClusterAdminError(t, recorder, http.StatusBadRequest, test.code, test.message)
		if test.code == "invalid_config" && (strings.Contains(recorder.Body.String(), "99") || strings.Contains(recorder.Body.String(), "8.01")) {
			t.Fatalf("%s：文案不应写原值：%s", test.body, recorder.Body.String())
		}
		if after := readEnvText(t); after != before {
			t.Fatalf("%s：.env 不应改动：\n%s", test.body, after)
		}
	}
	if lines := logsWithPrefix(env.manager.requests, "多服务器设置已保存"); len(lines) != 0 || env.manager.cluster.currentMode() != clusterController {
		t.Fatalf("取值无效时不写日志、保持主控：%q", lines)
	}
}

// TestClusterSettingsFromEnvironment 进程环境变量里设了的键：PUT 改它时 409 cluster_setting_from_environment（.env 不变），GET 的
// from_environment 列出它（按名字排序）、取值为环境变量里的值；没有设的键照常能改
func TestClusterSettingsFromEnvironment(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	quietEnable(env.manager, nil)
	before := readEnvText(t)
	t.Setenv("CLUSTER_BROWSER_NICE", "3")
	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"browser_nice":7}`), http.StatusConflict,
		"cluster_setting_from_environment", "CLUSTER_BROWSER_NICE 由进程环境变量设置，要在启动环境里修改")
	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"browsers_per_core":4,"browser_nice":7}`), http.StatusConflict,
		"cluster_setting_from_environment", "")
	if after := readEnvText(t); after != before {
		t.Fatalf(".env 不应改动：\n%s", after)
	}
	recorder := env.do(http.MethodGet, "/api/cluster/settings", "")
	if recorder.Code != http.StatusOK || recorder.Body.String() != clusterSettingsFullBody(t, map[string]any{"browser_nice": 3},
		[]string{"CLUSTER_BROWSER_NICE"}, false) {
		t.Fatalf("GET 应列出环境变量里的键：%d %q", recorder.Code, recorder.Body.String())
	}
	t.Setenv("CLUSTER_MODE", "controller")
	recorder = putClusterSettings(t, env.handler, `{"browsers_per_core":4}`)
	if recorder.Code != http.StatusOK || recorder.Body.String() != clusterSettingsFullBody(t,
		map[string]any{"browser_nice": 3, "browsers_per_core": 4}, []string{"CLUSTER_BROWSER_NICE", "CLUSTER_MODE"}, false) {
		t.Fatalf("没有设的键照常能改：%d %q", recorder.Code, recorder.Body.String())
	}
	if after := readEnvText(t); after != before+"CLUSTER_BROWSERS_PER_CORE=4\n" {
		t.Fatalf(".env 应只多一行 CLUSTER_BROWSERS_PER_CORE=4：\n%s", after)
	}
}

// TestClusterSettingsC2Shapes C2 的请求照旧是 C2 的回答：{}、{"mode":""}、{"mode":"x"} 400 invalid_config（C2 的文案）；node 409；
// off 关闭主控模式，回答 {"mode":"off"}（逐字节）、写 L27 与 L20；controller 不写文件，回答全部设置
func TestClusterSettingsC2Shapes(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	quietEnable(env.manager, nil)
	before := readEnvText(t)
	for _, body := range []string{`{}`, `{"mode":""}`, `{"mode":"x"}`, `{"mode":null}`} {
		assertClusterAdminError(t, putClusterSettings(t, env.handler, body), http.StatusBadRequest, "invalid_config", clusterModeInvalidMessage)
	}
	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"mode":"node"}`), http.StatusConflict, "cluster_node_mode_managed",
		"节点模式只能由主控装机写入")
	if recorder := putClusterSettings(t, env.handler, `{"mode":"controller"}`); recorder.Code != http.StatusOK ||
		recorder.Body.String() != clusterSettingsFullBody(t, nil, nil, false) {
		t.Fatalf("controller：%d %q", recorder.Code, recorder.Body.String())
	}
	if after := readEnvText(t); after != before || len(logsWithPrefix(env.manager.requests, "多服务器设置已保存")) != 0 {
		t.Fatalf("以上请求都不应写 .env 与日志：\n%s", after)
	}
	controllerID := env.controller.controllerID()
	recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`)
	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"mode":"off"}`+"\n" {
		t.Fatalf("关闭主控模式：%d %q", recorder.Code, recorder.Body.String())
	}
	if env.manager.cluster.currentMode() != clusterOff || countLog(env.manager.requests, clusterLogSettingsSaved("off")) != 1 ||
		countLog(env.manager.requests, clusterLogControllerDisabled(controllerID)) != 1 {
		t.Fatalf("应关闭主控模式并写 L27、L20：%q", serviceLogMessages(env.manager.requests))
	}
	if after := readEnvText(t); after != strings.Replace(before, "CLUSTER_MODE=controller\n", "CLUSTER_MODE=off\n", 1) {
		t.Fatalf(".env 应只把 CLUSTER_MODE 改为 off：\n%s", after)
	}
}

// TestClusterSettingsModeOffKeepsKeys 关闭主控模式只改 CLUSTER_MODE：.env 里的容量键（有效的与写错的）原样留着
func TestClusterSettingsModeOffKeepsKeys(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	quietEnable(env.manager, nil)
	if err := os.WriteFile(".env", []byte(readEnvText(t)+"CLUSTER_BROWSER_NICE=7\nCLUSTER_MEM_RESERVE_GB=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := readEnvText(t)
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	want := strings.Replace(before, "CLUSTER_MODE=controller\nCLUSTER_BROWSER_NICE=7\nCLUSTER_MEM_RESERVE_GB=abc\n",
		"CLUSTER_MODE=off\nCLUSTER_MEM_RESERVE_GB=abc\nCLUSTER_BROWSER_NICE=7\n", 1)
	if after := readEnvText(t); after != want || !strings.Contains(after, "CLUSTER_MODE=off\n") || !strings.Contains(after, "CLUSTER_BROWSER_NICE=7\n") {
		t.Fatalf(".env = \n%s\n期望\n%s", after, want)
	}
	if env.manager.cluster.currentMode() != clusterOff {
		t.Fatal("应关闭主控模式")
	}
}

// TestClusterSettingsCombined 一次请求关闭主控模式并改容量键：只写一次 .env，日志依次为 L49、L27、L20
func TestClusterSettingsCombined(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	quietEnable(env.manager, nil)
	before := readEnvText(t)
	var saves atomic.Int32
	env.manager.envSaveHook = func() { saves.Add(1) }
	controllerID := env.controller.controllerID()
	recorder := putClusterSettings(t, env.handler, `{"mode":"off","browser_nice":7}`)
	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"mode":"off"}`+"\n" {
		t.Fatalf("关闭主控模式：%d %q", recorder.Code, recorder.Body.String())
	}
	if saves.Load() != 1 {
		t.Fatalf("应只写一次 .env：%d", saves.Load())
	}
	if after := readEnvText(t); after != strings.Replace(before, "CLUSTER_MODE=controller\n", "CLUSTER_MODE=off\nCLUSTER_BROWSER_NICE=7\n", 1) {
		t.Fatalf(".env = \n%s", after)
	}
	var lines []string
	for _, message := range serviceLogMessages(env.manager.requests) {
		if strings.HasPrefix(message, "多服务器设置已保存") || strings.HasPrefix(message, "集群主控：已关闭主控模式") {
			lines = append(lines, message)
		}
	}
	want := []string{clusterLogSettingsKeySaved("CLUSTER_BROWSER_NICE", "7"), clusterLogSettingsSaved("off"), clusterLogControllerDisabled(controllerID)}
	if !slices.Equal(lines, want) {
		t.Fatalf("日志 = %q，期望 %q", lines, want)
	}
}

// TestUpdateRuntimeConfigKeepsClusterSettingsKeys 管理页保存设置沿用 .env 里四个容量键的原行（有效、写错与空值都原样、按键的顺序写在
// 最后）；只在进程环境变量里设的容量键不写进 .env
func TestUpdateRuntimeConfigKeepsClusterSettingsKeys(t *testing.T) {
	clearBootConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), ".env")
	if err := config.Default().Save(path); err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := "CLUSTER_BROWSERS_PER_CORE=4\nCLUSTER_BROWSER_MEM_GB=abc\nCLUSTER_MEM_RESERVE_GB=\nCLUSTER_BROWSER_NICE=7\n"
	if err := os.WriteFile(path, append(append([]byte{}, base...), "CLUSTER_BROWSER_NICE=7\nCLUSTER_MEM_RESERVE_GB=\nCLUSTER_BROWSER_MEM_GB=abc\nCLUSTER_BROWSERS_PER_CORE=4\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(ctx)}
	invalid := saveRuntimeConfigUnchanged(t, admin)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(base)+lines {
		t.Fatalf("保存后的 .env 应在最后按键的顺序原样写这四行：\n%s", data)
	}
	if len(invalid) != 1 || invalid[0].Key != "CLUSTER_BROWSER_MEM_GB" || invalid[0].Value != "abc" || invalid[0].Environment {
		t.Fatalf("保存后的无效项应只有 CLUSTER_BROWSER_MEM_GB：%+v", invalid)
	}

	if err := os.WriteFile(path, base, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"CLUSTER_BROWSERS_PER_CORE", "CLUSTER_BROWSER_MEM_GB", "CLUSTER_MEM_RESERVE_GB", "CLUSTER_BROWSER_NICE"} {
		t.Setenv(key, "2")
	}
	if loaded, err := config.Load(path); err != nil || loaded.Cluster.BrowserNice != "2" || loaded.Cluster.MemReserveGB != "2" {
		t.Fatalf("测试前提：环境变量里的值应生效：%+v err=%v", loaded.Cluster, err)
	}
	saveRuntimeConfigUnchanged(t, admin)
	if data, err := os.ReadFile(path); err != nil || string(data) != string(base) {
		t.Fatalf("保存后的 .env 不应写进程环境变量里的容量键（err=%v）：\n%s", err, data)
	}
}

// TestClusterSettingsInvalidModeInFile 主控照常运行而 .env 里的 CLUSTER_MODE 写错了：GET 的 mode_invalid_in_file 为 true；只改容量键时
// 409 cluster_mode_invalid_in_file、.env 不变；连同 mode=controller 一起提交时两行都写进去，写 L49 与 L27，之后 mode_invalid_in_file 为 false
func TestClusterSettingsInvalidModeInFile(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	quietEnable(env.manager, nil)
	writeEnvClusterMode(t, "bogus")
	before := readEnvText(t)
	recorder := env.do(http.MethodGet, "/api/cluster/settings", "")
	if recorder.Code != http.StatusOK || recorder.Body.String() != clusterSettingsFullBody(t, nil, nil, true) {
		t.Fatalf("GET 应标出 .env 里的模式写错了：%d %q", recorder.Code, recorder.Body.String())
	}
	assertClusterAdminError(t, putClusterSettings(t, env.handler, `{"browser_nice":7}`), http.StatusConflict, "cluster_mode_invalid_in_file",
		".env 里的 CLUSTER_MODE 写错了：请同时选择模式一起保存，或先改正 .env")
	if after := readEnvText(t); after != before || len(logsWithPrefix(env.manager.requests, "多服务器设置已保存")) != 0 {
		t.Fatalf(".env 不应改动、不写日志：\n%s", after)
	}
	recorder = putClusterSettings(t, env.handler, `{"mode":"controller","browser_nice":7}`)
	if recorder.Code != http.StatusOK || recorder.Body.String() != clusterSettingsFullBody(t, map[string]any{"browser_nice": 7}, nil, false) {
		t.Fatalf("连同模式一起提交：%d %q", recorder.Code, recorder.Body.String())
	}
	if after := readEnvText(t); after != strings.Replace(before, "CLUSTER_MODE=bogus\n", "CLUSTER_MODE=controller\nCLUSTER_BROWSER_NICE=7\n", 1) {
		t.Fatalf(".env = \n%s", after)
	}
	want := []string{clusterLogSettingsKeySaved("CLUSTER_BROWSER_NICE", "7"), clusterLogSettingsSaved("controller")}
	if lines := logsWithPrefix(env.manager.requests, "多服务器设置已保存"); !slices.Equal(lines, want) {
		t.Fatalf("日志 = %q，期望 %q", lines, want)
	}
	if env.manager.cluster.currentMode() != clusterController {
		t.Fatal("应保持主控")
	}
	// 只写 mode=controller（文件里的模式写错时）同样写进文件
	writeEnvClusterMode(t, "bogus")
	if recorder := putClusterSettings(t, env.handler, `{"mode":"controller"}`); recorder.Code != http.StatusOK ||
		!strings.Contains(readEnvText(t), "CLUSTER_MODE=controller\n") {
		t.Fatalf("只写 mode=controller：%d %s\n%s", recorder.Code, recorder.Body.String(), readEnvText(t))
	}
}

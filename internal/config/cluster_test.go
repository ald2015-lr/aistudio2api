package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// 多服务器模式（CLUSTER_MODE）：off、controller、node，没有设置时按 off；写错时按没有设置启动并记入无效项；管理页不编辑，
// 保存设置时沿用 .env 里的原行，文件里没有就不写（集群模式关闭时 .env 与加入多服务器之前逐字节相同）

// TestClusterModeKeyPosition CLUSTER_MODE 紧跟 ADMIN_PASSWORD，是多服务器的第一个键（C3 起其后是四个容量键，没有设置时都不写，
// 只设了模式时 CLUSTER_MODE 仍在 .env 的最后一行；整段的位置见 TestClusterSettingsKeysPosition）
func TestClusterModeKeyPosition(t *testing.T) {
	index := slices.Index(configKeys[:], "CLUSTER_MODE")
	if index < 1 || configKeys[index-1] != "ADMIN_PASSWORD" || ClusterConfigKeys[0] != "CLUSTER_MODE" {
		t.Fatalf("CLUSTER_MODE 应紧跟 ADMIN_PASSWORD、是多服务器的第一个键：configKeys 第 %d 项，ClusterConfigKeys %q", index, ClusterConfigKeys)
	}
	for _, key := range ClusterConfigKeys {
		if !slices.Contains(configKeys[:], key) {
			t.Fatalf("configKeys 缺少多服务器的键 %s：读取时会被丢掉", key)
		}
	}
}

// TestClusterModeDefault 默认没有设置（空值），生效的模式为 off
func TestClusterModeDefault(t *testing.T) {
	cfg := Default()
	if cfg.Cluster != (ClusterSettings{}) || cfg.Cluster != DefaultClusterSettings() {
		t.Fatalf("默认多服务器设置 = %+v，期望没有设置", cfg.Cluster)
	}
	if mode := cfg.Cluster.EffectiveMode(); mode != ClusterModeOff {
		t.Fatalf("没有设置时生效的模式 = %q，期望 off", mode)
	}
	for _, mode := range []string{ClusterModeOff, ClusterModeController, ClusterModeNode} {
		if got := (ClusterSettings{Mode: mode}).EffectiveMode(); got != mode {
			t.Fatalf("Mode=%q 时生效的模式 = %q", mode, got)
		}
	}
	if !DefaultClusterSettings().Equal(ClusterSettings{}) || DefaultClusterSettings().Equal(ClusterSettings{Mode: ClusterModeOff}) {
		t.Fatal("Equal 应只在取值相同时为真（空值与 off 是不同的写法）")
	}
}

// TestClusterModeLoad 读取时去掉首尾空白、不区分大小写，写回小写；空值按没有设置，不算无效
func TestClusterModeLoad(t *testing.T) {
	clearConfigEnv(t)
	for _, test := range []struct {
		content string
		mode    string
	}{
		{content: "", mode: ""},
		{content: "CLUSTER_MODE=\n", mode: ""},
		{content: "CLUSTER_MODE=  \n", mode: ""},
		{content: "CLUSTER_MODE=off\n", mode: ClusterModeOff},
		{content: "CLUSTER_MODE=\" Controller \"\n", mode: ClusterModeController},
		{content: "CLUSTER_MODE=NODE\n", mode: ClusterModeNode},
	} {
		cfg, err := loadEnvContent(t, test.content)
		if err != nil || cfg.Cluster.Mode != test.mode || len(cfg.Invalid) != 0 {
			t.Fatalf("%q：Mode=%q，无效项 %+v，err=%v，期望 %q", test.content, cfg.Cluster.Mode, cfg.Invalid, err, test.mode)
		}
	}
}

// TestClusterModeInvalidFallsBack 写错时照常加载（不阻止启动），按没有设置并记入无效项（原值照记，不是凭据键）
func TestClusterModeInvalidFallsBack(t *testing.T) {
	clearConfigEnv(t)
	for _, content := range []string{"CLUSTER_MODE=bogus\n", "CLUSTER_MODE=bogus\nADMIN_PASSWORD=secret\n"} {
		cfg, err := loadEnvContent(t, content)
		item := requireInvalidKey(t, content, cfg, err, "CLUSTER_MODE")
		if cfg.Cluster.Mode != "" || item.Value != "bogus" || item.Environment {
			t.Fatalf("%q：Mode=%q，无效项 %+v", content, cfg.Cluster.Mode, item)
		}
		if !strings.HasPrefix(item.Summary(), "配置项取值无效，已按默认值启动 | 键=CLUSTER_MODE | 原值=bogus | 来源=.env") {
			t.Fatalf("%q：启动日志的告警 = %q", content, item.Summary())
		}
		if len(cfg.Invalid) != 1 {
			t.Fatalf("%q：只应有 CLUSTER_MODE 一项无效：%+v", content, cfg.Invalid)
		}
	}
}

// TestClusterModeEnvironmentOverrides 进程环境变量优先于 .env；环境变量里的无效值标明来自环境变量，原因只写短的文案
// （不叫人改 .env：环境变量优先，改 .env 不起作用；管理页提示与启动日志另外写明来自环境变量）
func TestClusterModeEnvironmentOverrides(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("CLUSTER_MODE=off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLUSTER_MODE", "controller")
	cfg, err := Load(path)
	if err != nil || cfg.Cluster.Mode != ClusterModeController {
		t.Fatalf("环境变量 controller 应覆盖 .env 的 off：%q err=%v", cfg.Cluster.Mode, err)
	}
	// .env 里写错、环境变量有效：按环境变量，不算无效
	if err := os.WriteFile(path, []byte("CLUSTER_MODE=bogus\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil || cfg.Cluster.Mode != ClusterModeController || len(cfg.Invalid) != 0 {
		t.Fatalf("环境变量 controller 应覆盖 .env 的 bogus：%q 无效项 %+v err=%v", cfg.Cluster.Mode, cfg.Invalid, err)
	}

	t.Setenv("CLUSTER_MODE", "primary")
	for name, content := range map[string]string{".env 写 off": "CLUSTER_MODE=off\n", ".env 没有这一项": "INIT_TIMEOUT=1m\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err = Load(path)
		item := requireInvalidKey(t, name+"，环境变量 CLUSTER_MODE=primary", cfg, err, "CLUSTER_MODE")
		if cfg.Cluster.Mode != "" || !item.Environment || item.Value != "primary" {
			t.Fatalf("%s：环境变量里的无效值应按没有设置并标明来自环境变量：%q %+v", name, cfg.Cluster.Mode, item)
		}
		if item.Reason != errInvalidClusterMode.Error() || strings.Contains(item.Reason, ".env") {
			t.Fatalf("%s：来自环境变量时原因应只写短的文案、不叫人改 .env：%q", name, item.Reason)
		}
		if want := "配置项取值无效，已按默认值启动 | 键=CLUSTER_MODE | 原值=primary | 来源=环境变量 | 原因=CLUSTER_MODE 必须是 off、controller 或 node"; item.Summary() != want {
			t.Fatalf("%s：启动日志的告警 = %q，期望 %q", name, item.Summary(), want)
		}
	}
}

// TestClusterModeValidate Validate（管理页保存、设置接口）拒绝无效值，报短的错误文案；resetKey 改回没有设置后校验通过
func TestClusterModeValidate(t *testing.T) {
	cfg := Default()
	for _, mode := range []string{"", ClusterModeOff, ClusterModeController, ClusterModeNode} {
		cfg.Cluster.Mode = mode
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Mode=%q 校验失败: %v", mode, err)
		}
	}
	cfg.Cluster.Mode = "x"
	if err := cfg.Validate(); err == nil || err.Error() != errInvalidClusterMode.Error() {
		t.Fatalf("Mode=x 应校验失败并报 %q，实际 err=%v", errInvalidClusterMode, err)
	}
	cfg.resetKey("CLUSTER_MODE")
	if err := cfg.Validate(); err != nil || cfg.Cluster != DefaultClusterSettings() {
		t.Fatalf("resetKey 之后应改回没有设置并校验通过：%+v err=%v", cfg.Cluster, err)
	}
}

// TestClusterModeSaveOmitsEmpty 没有设置时保存的 .env 不写 CLUSTER_ 行；设置了时写在最后一行，读回相同
func TestClusterModeSaveOmitsEmpty(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	if err := Default().Save(path); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "CLUSTER_") {
		t.Fatalf("没有设置时不应写 CLUSTER_ 行：\n%s", content)
	}
	if !strings.HasSuffix(string(content), "\nADMIN_PASSWORD=\n") {
		t.Fatalf("没有设置时最后一行应仍是 ADMIN_PASSWORD：\n%s", content)
	}
	for _, mode := range []string{ClusterModeOff, ClusterModeController, ClusterModeNode} {
		cfg := Default()
		cfg.Cluster.Mode = mode
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(content), "\nADMIN_PASSWORD=\nCLUSTER_MODE="+mode+"\n") {
			t.Fatalf("Mode=%s：最后一行应为 CLUSTER_MODE=%s：\n%s", mode, mode, content)
		}
		loaded, err := Load(path)
		if err != nil || loaded.Cluster.Mode != mode || len(loaded.Invalid) != 0 {
			t.Fatalf("Mode=%s：读回 %q，无效项 %+v，err=%v", mode, loaded.Cluster.Mode, loaded.Invalid, err)
		}
	}
	invalid := Default()
	invalid.Cluster.Mode = "bogus"
	if err := invalid.Save(path); err == nil || err.Error() != errInvalidClusterMode.Error() {
		t.Fatalf("无效值保存应失败：%v", err)
	}
}

// TestClusterModeSaveKeepsLine 沿用文件里的原行（管理页保存的做法）：取值原样写回（引号按 formatEnvValue 规范），空值与无效值也照旧，
// 写在最后一行
func TestClusterModeSaveKeepsLine(t *testing.T) {
	clearConfigEnv(t)
	for _, test := range []struct {
		line string
		want string
	}{
		{line: "CLUSTER_MODE=controller", want: "CLUSTER_MODE=controller"},
		{line: "CLUSTER_MODE=", want: "CLUSTER_MODE="},
		{line: "CLUSTER_MODE=bogus", want: "CLUSTER_MODE=bogus"},
		{line: "export CLUSTER_MODE=node", want: "CLUSTER_MODE=node"},
		{line: `CLUSTER_MODE="controller"`, want: "CLUSTER_MODE=controller"},
	} {
		path := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(path, []byte("ADMIN_PASSWORD=secret\n"+test.line+"\nINIT_TIMEOUT=1m\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := Default()
		cfg.AdminPassword = "secret"
		if err := cfg.SaveKeepingUnset(path, ClusterConfigKeys, nil); err != nil {
			t.Fatalf("%q：%v", test.line, err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(content), "\nADMIN_PASSWORD=secret\n"+test.want+"\n") {
			t.Fatalf("%q：应在最后一行写 %q：\n%s", test.line, test.want, content)
		}
		if strings.Count(string(content), "CLUSTER_MODE=") != 1 {
			t.Fatalf("%q：CLUSTER_MODE 只应写一行：\n%s", test.line, content)
		}
	}
}

// TestClusterModeSaveIdenticalWithoutKey 文件里没有 CLUSTER_* 时，Save 与沿用多服务器键的 SaveKeepingUnset 写出的内容
// 与不含多服务器键的键表、同一份取值逐字节相同（同一段渲染代码算出两边；与加入多服务器之前代码的比对见 app 的集群关闭金样）
func TestClusterModeSaveIdenticalWithoutKey(t *testing.T) {
	clearConfigEnv(t)
	keysWithout := slices.DeleteFunc(slices.Clone(configKeys[:]), func(key string) bool {
		return slices.Contains(ClusterConfigKeys, key)
	})
	if len(keysWithout) != len(configKeys)-len(ClusterConfigKeys) {
		t.Fatalf("测试前提：键表应去掉 %d 个多服务器的键", len(ClusterConfigKeys))
	}

	for name, cfg := range clusterSaveSampleConfigs() {
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s：测试前提：配置应有效：%v", name, err)
		}
		want := renderEnv(keysWithout, cfg.saveValues(nil), nil)
		if strings.Contains(string(want), "CLUSTER_") {
			t.Fatalf("%s：不含多服务器键的渲染里有 CLUSTER_：\n%s", name, want)
		}
		path := filepath.Join(t.TempDir(), ".env")
		if err := cfg.Save(path); err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(saved) != string(want) {
			t.Fatalf("%s：Save 写出的内容与不含多服务器键的渲染不同：\n%s\n---\n%s", name, saved, want)
		}
		// 文件里没有 CLUSTER_*（只有其他键）时沿用多服务器键：与 Save 相同
		if err := os.WriteFile(path, []byte("ADMIN_PASSWORD=other\nINIT_TIMEOUT=1m\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveKeepingUnset(path, ClusterConfigKeys, nil); err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		kept, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(kept) != string(want) {
			t.Fatalf("%s：SaveKeepingUnset 写出的内容与不含多服务器键的渲染不同：\n%s\n---\n%s", name, kept, want)
		}
	}
}

// clusterSaveSampleConfigs 为比对保存内容用的三份配置：默认、静态固定分配、管理页的每个字段都改成非默认值（多服务器的键都没有设置）
func clusterSaveSampleConfigs() map[string]Config {
	fixed := Default()
	fixed.AuthStates = "auth"
	fixed.WAABackend = WAABackendGo
	fixed.AutoStart = false
	fixed.ProxyPool = ProxyPool{Mode: ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20003, Fixed: true}

	changed := Default()
	changed.AuthStates = `D:\auth dir\#1`
	changed.ListenAddr = "127.0.0.1:18080"
	changed.ProxyAPIKey = "sk-test-key"
	changed.Proxy = "http://127.0.0.1:8080"
	changed.InitTimeout = 3 * time.Minute
	changed.RequestTimeout = 20 * time.Minute
	changed.FirstEventTimeout = 90 * time.Second
	changed.StreamDataHeartbeat = !changed.StreamDataHeartbeat
	changed.WarmWorkerLimit = 3
	changed.MaxActiveWorkers = 9
	changed.UltraExclusive = !changed.UltraExclusive
	changed.UltraIncludePro = !changed.UltraIncludePro
	changed.ProPool = !changed.ProPool
	changed.UltraOnlyModels = []string{"gemini-u"}
	changed.PaidOnlyModels = []string{}
	changed.UltraWarmWorkerLimit = 0
	changed.UltraMaxActiveWorkers = 7
	changed.ProWarmWorkerLimit = 0
	changed.ProMaxActiveWorkers = 6
	changed.ExtraPool = true
	changed.ExtraPoolMode = ExtraPoolModeOverflow
	changed.ExtraPoolDefaultPaid = !changed.ExtraPoolDefaultPaid
	changed.ExtraPoolIncludeUltra = !changed.ExtraPoolIncludeUltra
	changed.ExtraWarmWorkerLimit = 4
	changed.ExtraMaxActiveWorkers = 8
	changed.WarmStartupConcurrency = 2
	changed.PerAccountConcurrency = 2
	changed.AccountRPMLimit = 30
	changed.StudioKeyDelaySeconds = 5
	changed.RoutingStrategy = "balanced"
	changed.UpstreamChannels = []string{"playground"}
	changed.StreamPlaygroundModels = []string{"gemini-s"}
	changed.PrimaryModels = []string{"gemini-a", "gemini-b"}
	changed.PrimaryQueueWait = time.Minute
	changed.UltraPrimaryModels = []string{"gemini-c"}
	changed.UltraPrimaryQueueWait = 2 * time.Minute
	changed.OtherQueueWait = 0
	changed.OverloadRetry = 0
	changed.OverloadPause = 0
	changed.QuotaProbeLimit = 0
	changed.TemporaryChat = !changed.TemporaryChat
	changed.IgnoreClientSeed = !changed.IgnoreClientSeed
	changed.RepeatPromptNonce = !changed.RepeatPromptNonce
	changed.AbnormalFinishError = !changed.AbnormalFinishError
	changed.MinOutputTokens = 1024
	changed.OmniIgnoreSystemPrompt = !changed.OmniIgnoreSystemPrompt
	changed.OmniImageBinding = !changed.OmniImageBinding
	changed.LongOutputEnabled = !changed.LongOutputEnabled
	changed.LongOutputMaxTokens = 0
	changed.AntiTruncationEnabled = !changed.AntiTruncationEnabled
	changed.AntiTruncationMaxRounds = 0
	changed.AntiTruncationNonstreamFailure = AntiTruncationFailureError
	changed.AntiTruncationBlockRetries = 0
	changed.AntiTruncationBlockSwitch = !changed.AntiTruncationBlockSwitch
	changed.AntiTruncationTailCheck = AntiTruncationTailCheckOff
	changed.FullOutputWrap = !changed.FullOutputWrap
	changed.AutoBuiltinTools = AutoBuiltinToolsOff
	changed.DowngradeGuard.Enabled = !changed.DowngradeGuard.Enabled
	changed.DowngradeGuard.Models = []string{"gemini-d"}
	changed.WAABackend = WAABackendGo
	changed.Media.Retention = 48 * time.Hour
	changed.AutoStart = !changed.AutoStart
	changed.RequestBodyLog = !changed.RequestBodyLog
	changed.AdminPassword = `p a s s '#'`
	changed.ProxyPoolFixedAutoReplace = 0

	return map[string]Config{"默认": Default(), "固定分配": fixed, "页面字段都改过": changed}
}

// TestClusterModeJSONRoundTrip JSON 字段 cluster_mode 往返保留；没有设置时不写这一项，旧数据没有这一项时为没有设置
func TestClusterModeJSONRoundTrip(t *testing.T) {
	for _, mode := range []string{ClusterModeOff, ClusterModeController, ClusterModeNode} {
		cfg := Default()
		cfg.Cluster.Mode = mode
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil || fields["cluster_mode"] != mode {
			t.Fatalf("JSON 字段 cluster_mode = %v err=%v，期望 %q", fields["cluster_mode"], err, mode)
		}
		var decoded Config
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.Cluster.Mode != mode {
			t.Fatalf("JSON 往返 = %q err=%v，期望 %q", decoded.Cluster.Mode, err, mode)
		}
	}
	data, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["cluster_mode"]; ok {
		t.Fatalf("没有设置时不应写 cluster_mode：%v", fields["cluster_mode"])
	}
	var legacy Config
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.Cluster.Mode != "" {
		t.Fatalf("旧数据（没有这一项）：%q err=%v，期望没有设置", legacy.Cluster.Mode, err)
	}
	fields["cluster_mode"] = "bogus"
	invalidData, _ := json.Marshal(fields)
	if err := json.Unmarshal(invalidData, &legacy); err == nil || err.Error() != errInvalidClusterMode.Error() {
		t.Fatalf("无效的 cluster_mode 应报错：%v", err)
	}
}

// TestSaveClusterSettingsFileOnly 设置接口只改文件里的多服务器键：其余键按文件里的原值写回（无效值照旧），不并入进程环境变量、
// 不补写文件里没有的键；文件权限 0600；空值去掉这一行；无效值报错、不动文件
func TestSaveClusterSettingsFileOnly(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("WARM_WORKER_LIMIT", "7")
	path := filepath.Join(t.TempDir(), ".env")
	original := "# 注释\nREQUEST_BODY_LOG=maybe\nADMIN_PASSWORD=\"p a s s\"\nWATCHDOG_INTERVAL=60\nINIT_TIMEOUT=1m\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveClusterSettings(path, ClusterSettings{Mode: ClusterModeOff}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "INIT_TIMEOUT=1m\nREQUEST_BODY_LOG=maybe\nADMIN_PASSWORD=\"p a s s\"\nCLUSTER_MODE=off\n"; string(content) != want {
		t.Fatalf("设置接口写出的 .env = \n%s\n期望\n%s", content, want)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("文件权限 = %v err=%v，期望 0600", info.Mode().Perm(), err)
	}

	if err := SaveClusterSettings(path, ClusterSettings{}); err != nil {
		t.Fatal(err)
	}
	content, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "INIT_TIMEOUT=1m\nREQUEST_BODY_LOG=maybe\nADMIN_PASSWORD=\"p a s s\"\n"; string(content) != want {
		t.Fatalf("空值应去掉 CLUSTER_MODE 行：\n%s", content)
	}

	err = SaveClusterSettings(path, ClusterSettings{Mode: "x"})
	if !errors.Is(err, errInvalidClusterMode) {
		t.Fatalf("无效值应报 %q：%v", errInvalidClusterMode, err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(content) {
		t.Fatalf("无效值不应改动文件：\n%s", after)
	}
}

// TestClusterModeInvalidReason .env 里写错时无效项的原因写明管理页不编辑、要在 .env 里改正（管理页顶部的无效配置提示原样显示它；
// 来自环境变量时的原因见 TestClusterModeEnvironmentOverrides）；NormalizeClusterMode 与 Validate 报短的错误文案
func TestClusterModeInvalidReason(t *testing.T) {
	clearConfigEnv(t)
	cfg, err := loadEnvContent(t, "CLUSTER_MODE=bogus\n")
	item := requireInvalidKey(t, "CLUSTER_MODE=bogus", cfg, err, "CLUSTER_MODE")
	if item.Reason != errInvalidClusterModeFile.Error() ||
		item.Reason != "CLUSTER_MODE 必须是 off、controller 或 node（管理页不编辑这一项，保存其他设置时保留 .env 里的原行，要在 .env 里改正）" {
		t.Fatalf("无效项的原因 = %q", item.Reason)
	}
	if _, err := NormalizeClusterMode("bogus"); !errors.Is(err, errInvalidClusterMode) || err.Error() != "CLUSTER_MODE 必须是 off、controller 或 node" {
		t.Fatalf("NormalizeClusterMode 的错误 = %v", err)
	}
	for value, want := range map[string]string{"": "", " Off ": ClusterModeOff, "CONTROLLER": ClusterModeController, "node": ClusterModeNode} {
		if got, err := NormalizeClusterMode(value); err != nil || got != want {
			t.Fatalf("NormalizeClusterMode(%q) = %q err=%v，期望 %q", value, got, err, want)
		}
	}
}

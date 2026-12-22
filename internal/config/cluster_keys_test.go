package config

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 多服务器的容量参数与浏览器优先级（CLUSTER_BROWSERS_PER_CORE、CLUSTER_BROWSER_MEM_GB、CLUSTER_MEM_RESERVE_GB、CLUSTER_BROWSER_NICE）：
// 保存去掉首尾空白的规范原文，没有设置时为空（按默认值 3、0.9、6、5）且不写进 .env；写错时按没有设置并记入无效项（不阻止启动）；
// 管理页保存设置时沿用文件里的原行（与 CLUSTER_MODE 相同）

// clusterSettingKeys 为四个容量键（ClusterConfigKeys 里 CLUSTER_MODE 之后的部分）
var clusterSettingKeys = []string{"CLUSTER_BROWSERS_PER_CORE", "CLUSTER_BROWSER_MEM_GB", "CLUSTER_MEM_RESERVE_GB", "CLUSTER_BROWSER_NICE"}

// clusterSettingOf 返回 settings 里 key 对应的字段值
func clusterSettingOf(t *testing.T, settings ClusterSettings, key string) string {
	t.Helper()
	switch key {
	case "CLUSTER_BROWSERS_PER_CORE":
		return settings.BrowsersPerCore
	case "CLUSTER_BROWSER_MEM_GB":
		return settings.BrowserMemGB
	case "CLUSTER_MEM_RESERVE_GB":
		return settings.MemReserveGB
	case "CLUSTER_BROWSER_NICE":
		return settings.BrowserNice
	}
	t.Fatalf("不认识的键 %s", key)
	return ""
}

// clusterSettingShortReason 为 key 取值无效的短文案（设置接口、Validate 与进程环境变量里写错时的原因）
var clusterSettingShortReason = map[string]string{
	"CLUSTER_BROWSERS_PER_CORE": "CLUSTER_BROWSERS_PER_CORE 必须是 1 到 16 的整数",
	"CLUSTER_BROWSER_MEM_GB":    "CLUSTER_BROWSER_MEM_GB 必须是 0.2 到 8 之间的数（GB）",
	"CLUSTER_MEM_RESERVE_GB":    "CLUSTER_MEM_RESERVE_GB 必须是 0 到 64 之间的数（GB）",
	"CLUSTER_BROWSER_NICE":      "CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数",
}

// TestClusterSettingsKeysPosition configKeys 的最后五项是 ClusterConfigKeys（顺序相同，即 .env 里的顺序），CLUSTER_MODE 紧跟 ADMIN_PASSWORD
func TestClusterSettingsKeysPosition(t *testing.T) {
	want := append([]string{"CLUSTER_MODE"}, clusterSettingKeys...)
	if !slices.Equal(ClusterConfigKeys, want) {
		t.Fatalf("ClusterConfigKeys = %q，期望 %q", ClusterConfigKeys, want)
	}
	tail := configKeys[len(configKeys)-len(ClusterConfigKeys):]
	if !slices.Equal(tail, ClusterConfigKeys) {
		t.Fatalf("configKeys 的最后 %d 项 = %q，期望 %q", len(ClusterConfigKeys), tail, ClusterConfigKeys)
	}
	if before := configKeys[len(configKeys)-len(ClusterConfigKeys)-1]; before != "ADMIN_PASSWORD" {
		t.Fatalf("CLUSTER_MODE 之前应是 ADMIN_PASSWORD：%q", before)
	}
}

// TestClusterSettingsKeysDefaults 默认都没有设置（空值），生效值为 3、0.9、6、5
func TestClusterSettingsKeysDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Cluster != (ClusterSettings{}) {
		t.Fatalf("默认多服务器设置 = %+v，期望没有设置", cfg.Cluster)
	}
	if cfg.Cluster.BrowsersPerCoreValue() != 3 || cfg.Cluster.BrowserMemGBValue() != 0.9 || cfg.Cluster.MemReserveGBValue() != 6 ||
		cfg.Cluster.BrowserNiceValue() != 5 {
		t.Fatalf("默认生效值 = %d/%v/%v/%d，期望 3/0.9/6/5", cfg.Cluster.BrowsersPerCoreValue(), cfg.Cluster.BrowserMemGBValue(),
			cfg.Cluster.MemReserveGBValue(), cfg.Cluster.BrowserNiceValue())
	}
	set := ClusterSettings{BrowsersPerCore: "4", BrowserMemGB: "1.5", MemReserveGB: "0", BrowserNice: "19"}
	if set.BrowsersPerCoreValue() != 4 || set.BrowserMemGBValue() != 1.5 || set.MemReserveGBValue() != 0 || set.BrowserNiceValue() != 19 {
		t.Fatalf("设置后的生效值 = %d/%v/%v/%d", set.BrowsersPerCoreValue(), set.BrowserMemGBValue(), set.MemReserveGBValue(), set.BrowserNiceValue())
	}
	// 字段里的原文取值无效（直接构造，不经 Load）时按默认值
	bad := ClusterSettings{BrowsersPerCore: "x", BrowserMemGB: "NaN", MemReserveGB: "-1", BrowserNice: "20"}
	if bad.BrowsersPerCoreValue() != 3 || bad.BrowserMemGBValue() != 0.9 || bad.MemReserveGBValue() != 6 || bad.BrowserNiceValue() != 5 {
		t.Fatal("取值无效的原文应按默认值")
	}
}

// TestClusterSettingsKeysLoad 读取时去掉首尾空白、写成规范的原文（-0 写成 0）；取值范围的两端都收，超出范围、整数键的小数、NaN、Inf 记为无效项
// （原值照记，原因写明在哪里改），字段保持没有设置；空值按没有设置，不算无效
func TestClusterSettingsKeysLoad(t *testing.T) {
	clearConfigEnv(t)
	for _, test := range []struct {
		key, value, want string
		invalid          bool
	}{
		{key: "CLUSTER_BROWSERS_PER_CORE", value: "1", want: "1"},
		{key: "CLUSTER_BROWSERS_PER_CORE", value: "16", want: "16"},
		{key: "CLUSTER_BROWSERS_PER_CORE", value: " 4 ", want: "4"},
		{key: "CLUSTER_BROWSERS_PER_CORE", value: "0", invalid: true},
		{key: "CLUSTER_BROWSERS_PER_CORE", value: "17", invalid: true},
		{key: "CLUSTER_BROWSERS_PER_CORE", value: "3.0", invalid: true},
		{key: "CLUSTER_BROWSERS_PER_CORE", value: "abc", invalid: true},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "0.2", want: "0.2"},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "8", want: "8"},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "0.90", want: "0.9"},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "0.19", invalid: true},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "8.01", invalid: true},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "NaN", invalid: true},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "Inf", invalid: true},
		{key: "CLUSTER_BROWSER_MEM_GB", value: "1e3", invalid: true},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "0", want: "0"},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "64", want: "64"},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "-0", want: "0"},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "-0.0", want: "0"},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "-1", invalid: true},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "64.5", invalid: true},
		{key: "CLUSTER_BROWSER_NICE", value: "0", want: "0"},
		{key: "CLUSTER_BROWSER_NICE", value: "19", want: "19"},
		{key: "CLUSTER_BROWSER_NICE", value: "-0", want: "0"},
		{key: "CLUSTER_BROWSER_NICE", value: "-1", invalid: true},
		{key: "CLUSTER_BROWSER_NICE", value: "20", invalid: true},
		{key: "CLUSTER_BROWSER_NICE", value: "5.5", invalid: true},
		{key: "CLUSTER_BROWSER_NICE", value: "", want: ""},
		{key: "CLUSTER_MEM_RESERVE_GB", value: "  ", want: ""},
	} {
		content := test.key + "=\"" + test.value + "\"\n"
		cfg, err := loadEnvContent(t, content)
		if !test.invalid {
			if err != nil || len(cfg.Invalid) != 0 || clusterSettingOf(t, cfg.Cluster, test.key) != test.want {
				t.Fatalf("%q：取值 %q，无效项 %+v，err=%v，期望 %q", content, clusterSettingOf(t, cfg.Cluster, test.key), cfg.Invalid, err, test.want)
			}
			continue
		}
		item := requireInvalidKey(t, content, cfg, err, test.key)
		wantReason := clusterSettingShortReason[test.key] + "（在服务器页的“多服务器设置”里改正，或改 .env）"
		if item.Value != strings.TrimSpace(test.value) || item.Reason != wantReason || item.Environment {
			t.Fatalf("%q：无效项 %+v，期望原值 %q、原因 %q", content, item, test.value, wantReason)
		}
		if got := clusterSettingOf(t, cfg.Cluster, test.key); got != "" || len(cfg.Invalid) != 1 {
			t.Fatalf("%q：取值无效时应保持没有设置（%q），只有这一项无效：%+v", content, got, cfg.Invalid)
		}
	}
}

// TestClusterSettingsKeysEnvironment 进程环境变量优先于 .env；环境变量里写错时标明来自环境变量，原因只写短的文案（不叫人改 .env 或页面）
func TestClusterSettingsKeysEnvironment(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("CLUSTER_BROWSER_NICE=7\nCLUSTER_BROWSER_MEM_GB=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLUSTER_BROWSER_NICE", "9")
	t.Setenv("CLUSTER_BROWSER_MEM_GB", " 1.50 ")
	cfg, err := Load(path)
	if err != nil || cfg.Cluster.BrowserNice != "9" || cfg.Cluster.BrowserMemGB != "1.5" || len(cfg.Invalid) != 0 {
		t.Fatalf("环境变量应覆盖 .env：%+v 无效项 %+v err=%v", cfg.Cluster, cfg.Invalid, err)
	}
	for _, key := range clusterSettingKeys {
		t.Setenv(key, "999")
		cfg, err := Load(path)
		item := requireInvalidKey(t, "环境变量 "+key+"=999", cfg, err, key)
		if !item.Environment || item.Value != "999" || item.Reason != clusterSettingShortReason[key] || strings.Contains(item.Reason, ".env") {
			t.Fatalf("%s：环境变量里的无效值应标明来源、只写短的文案：%+v", key, item)
		}
		if got := clusterSettingOf(t, cfg.Cluster, key); got != "" {
			t.Fatalf("%s：环境变量里的无效值应按没有设置（不退回 .env 的值）：%q", key, got)
		}
		os.Unsetenv(key)
	}
}

// TestClusterSettingsKeysOmittedWhenUnset 没有设置时保存的 .env 不写 CLUSTER_ 行（集群模式关闭的用户的 .env 不多出这几行）；只设了
// CLUSTER_BROWSER_NICE 时写在最后一行，读回的多服务器设置只有这一项
func TestClusterSettingsKeysOmittedWhenUnset(t *testing.T) {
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
	loaded, err := Load(path)
	if err != nil || loaded.Cluster != (ClusterSettings{}) {
		t.Fatalf("读回的多服务器设置应全部没有设置：%+v err=%v", loaded.Cluster, err)
	}
	cfg := Default()
	cfg.Cluster.BrowserNice = "7"
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	content, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(content), "\nADMIN_PASSWORD=\nCLUSTER_BROWSER_NICE=7\n") || strings.Count(string(content), "CLUSTER_") != 1 {
		t.Fatalf("只设了 CLUSTER_BROWSER_NICE 时应只在最后一行写它：\n%s", content)
	}
	loaded, err = Load(path)
	if err != nil || loaded.Cluster != (ClusterSettings{BrowserNice: "7"}) || len(loaded.Invalid) != 0 {
		t.Fatalf("读回 = %+v，无效项 %+v，err=%v", loaded.Cluster, loaded.Invalid, err)
	}
}

// TestClusterSettingsKeysKeptOnPageSave 管理页保存（沿用 ClusterConfigKeys 的原行）：有效、无效与空值的原行都按 configKeys 的顺序原样写回
func TestClusterSettingsKeysKeptOnPageSave(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	original := "CLUSTER_BROWSER_NICE=7\nADMIN_PASSWORD=secret\nCLUSTER_MEM_RESERVE_GB=abc\nCLUSTER_BROWSERS_PER_CORE=\nINIT_TIMEOUT=1m\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	cfg.AdminPassword = "secret"
	if err := cfg.SaveKeepingUnset(path, ClusterConfigKeys, nil); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "\nADMIN_PASSWORD=secret\nCLUSTER_BROWSERS_PER_CORE=\nCLUSTER_MEM_RESERVE_GB=abc\nCLUSTER_BROWSER_NICE=7\n"
	if !strings.HasSuffix(string(content), want) || strings.Count(string(content), "CLUSTER_") != 3 {
		t.Fatalf("应原样写回三行（configKeys 的顺序）：\n%s", content)
	}
	loaded, err := Load(path)
	if err != nil || loaded.Cluster.BrowserNice != "7" || loaded.Cluster.MemReserveGB != "" {
		t.Fatalf("读回 = %+v err=%v", loaded.Cluster, err)
	}
	requireInvalidKey(t, "CLUSTER_MEM_RESERVE_GB=abc", loaded, err, "CLUSTER_MEM_RESERVE_GB")
}

// TestClusterSettingsKeysSaveIdenticalWithoutKeys 文件里没有 CLUSTER_* 时，Save 与沿用多服务器键的 SaveKeepingUnset 写出的内容与
// 不含五个多服务器键的键表、同一份取值逐字节相同；从这样的文件读回的配置（Load）保存也相同（读取不会把默认值填进容量键）；
// 只在进程环境变量里设的容量键不写进文件
func TestClusterSettingsKeysSaveIdenticalWithoutKeys(t *testing.T) {
	clearConfigEnv(t)
	keysWithout := slices.DeleteFunc(slices.Clone(configKeys[:]), func(key string) bool {
		return slices.Contains(ClusterConfigKeys, key)
	})
	if len(keysWithout) != len(configKeys)-5 || len(ClusterConfigKeys) != 5 {
		t.Fatalf("测试前提：键表应去掉 5 个多服务器的键：%d/%d", len(keysWithout), len(configKeys))
	}
	configs := clusterSaveSampleConfigs()
	// 读回的配置：没有 CLUSTER_* 的 .env 经 Load（固定分配的那份写出再读回）
	source := filepath.Join(t.TempDir(), ".env")
	if err := configs["固定分配"].Save(source); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(source)
	if err != nil {
		t.Fatal(err)
	}
	configs["读回"] = loaded
	for _, key := range clusterSettingKeys {
		t.Setenv(key, map[string]string{
			"CLUSTER_BROWSERS_PER_CORE": "4", "CLUSTER_BROWSER_MEM_GB": "1", "CLUSTER_MEM_RESERVE_GB": "2", "CLUSTER_BROWSER_NICE": "9",
		}[key])
	}
	for name, cfg := range configs {
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%s：测试前提：配置应有效：%v", name, err)
		}
		want := renderEnv(keysWithout, cfg.saveValues(nil), nil)
		path := filepath.Join(t.TempDir(), ".env")
		if err := cfg.Save(path); err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		if saved, err := os.ReadFile(path); err != nil || string(saved) != string(want) {
			t.Fatalf("%s：Save 写出的内容与不含多服务器键的渲染不同（err=%v）：\n%s\n---\n%s", name, err, saved, want)
		}
		if err := os.WriteFile(path, []byte("ADMIN_PASSWORD=other\nINIT_TIMEOUT=1m\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveKeepingUnset(path, ClusterConfigKeys, nil); err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		if kept, err := os.ReadFile(path); err != nil || string(kept) != string(want) {
			t.Fatalf("%s：SaveKeepingUnset 写出的内容与不含多服务器键的渲染不同（err=%v）：\n%s\n---\n%s", name, err, kept, want)
		}
	}
}

// TestClusterSettingsKeysReadFileRaw ReadClusterSettingsFile 只读文件：取值为去空白的原文（无效值照旧），Mode 转小写，不并入进程环境变量；
// 文件不存在时为没有设置
func TestClusterSettingsKeysReadFileRaw(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	content := "CLUSTER_MODE= Controller \nCLUSTER_BROWSERS_PER_CORE=abc\nCLUSTER_BROWSER_MEM_GB=\" 0.90 \"\nCLUSTER_BROWSER_NICE=7\nWARM_WORKER_LIMIT=x\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLUSTER_BROWSER_NICE", "3")
	t.Setenv("CLUSTER_MEM_RESERVE_GB", "9")
	settings, err := ReadClusterSettingsFile(path)
	want := ClusterSettings{Mode: "controller", BrowsersPerCore: "abc", BrowserMemGB: "0.90", BrowserNice: "7"}
	if err != nil || settings != want {
		t.Fatalf("ReadClusterSettingsFile = %+v err=%v，期望 %+v", settings, err, want)
	}
	if settings, err := ReadClusterSettingsFile(filepath.Join(t.TempDir(), "missing.env")); err != nil || settings != (ClusterSettings{}) {
		t.Fatalf("文件不存在时应为没有设置：%+v err=%v", settings, err)
	}
	if err := os.WriteFile(path, []byte("CLUSTER_MODE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadClusterSettingsFile(path); err == nil {
		t.Fatal("读不出来的 .env 应报错")
	}
}

// TestSaveClusterSettingsKeepsOtherClusterLines 设置接口关闭主控模式（读文件里的多服务器设置、只改 Mode、整体写回）：CLUSTER_MODE 改为 off，
// 其他多服务器的行（有效的与取值无效的）逐字节不变
func TestSaveClusterSettingsKeepsOtherClusterLines(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	original := "INIT_TIMEOUT=1m\nCLUSTER_MODE=controller\nCLUSTER_MEM_RESERVE_GB=abc\nCLUSTER_BROWSER_NICE=7\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := ReadClusterSettingsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settings.Mode = ClusterModeOff
	if err := SaveClusterSettings(path, settings); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "INIT_TIMEOUT=1m\nCLUSTER_MODE=off\nCLUSTER_MEM_RESERVE_GB=abc\nCLUSTER_BROWSER_NICE=7\n"; string(content) != want {
		t.Fatalf("写出的 .env = \n%s\n期望\n%s", content, want)
	}
}

// TestRenderEnvStrict 节点 .env 的严格渲染：与 Save 写出的内容相同；任何值含换行、回车或 NUL 时报错（只写键名，不写原值），
// 而 Save 照旧去掉换行；没有设置的多服务器键不写，设了的照写；试用档的两项与 Save 一样取默认值时不写
func TestRenderEnvStrict(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	for name, cfg := range clusterSaveSampleConfigs() {
		rendered, err := cfg.RenderEnv()
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(rendered) != string(saved) || strings.Contains(string(rendered), "CLUSTER_") {
			t.Fatalf("%s：RenderEnv 与 Save 写出的内容不同，或写了没有设置的多服务器键：\n%s\n---\n%s", name, rendered, saved)
		}
	}
	for _, bad := range []string{"\n", "\r", "\x00"} {
		cfg := Default()
		cfg.ProxyAPIKey = "sk-left" + bad + "right"
		_, err := cfg.RenderEnv()
		if err == nil || !strings.Contains(err.Error(), "PROXY_API_KEY") || strings.Contains(err.Error(), "left") ||
			strings.Contains(err.Error(), "right") {
			t.Fatalf("值含 %q 时应报错、只写键名：%v", bad, err)
		}
		if bad != "\x00" {
			if err := cfg.Save(path); err != nil {
				t.Fatalf("Save 照旧去掉换行：%v", err)
			}
		}
	}
	// 试用档的两项（不在 configKeys 里，见 envKeys）：改过的与 Save 一样写在 PAID_ONLY_MODELS 之后，取默认值的一项不写
	trial := Default()
	trial.PaidOnlyModels = []string{}
	trial.TrialPlanMode, trial.TrialPlanRecheckDays = TrialPlanModeOff, 0
	for _, want := range []string{"\nPAID_ONLY_MODELS=\nTRIAL_PLAN_MODE=off\nTRIAL_PLAN_RECHECK_DAYS=0\nULTRA_WARM_WORKER_LIMIT=",
		"\nPAID_ONLY_MODELS=\nTRIAL_PLAN_RECHECK_DAYS=0\nULTRA_WARM_WORKER_LIMIT="} {
		rendered, err := trial.RenderEnv()
		if err := trial.Save(path); err != nil {
			t.Fatal(err)
		}
		saved, readErr := os.ReadFile(path)
		if err != nil || readErr != nil || string(rendered) != string(saved) || !strings.Contains(string(rendered), want) {
			t.Fatalf("试用档的两项应与 Save 写法相同、含 %q（err=%v）：\n%s\n---\n%s", want, err, rendered, saved)
		}
		trial.TrialPlanMode = TrialPlanModeLearn
	}
	cfg := Default()
	cfg.Cluster = ClusterSettings{Mode: ClusterModeNode, BrowserNice: "7"}
	rendered, err := cfg.RenderEnv()
	if err != nil || !strings.HasSuffix(string(rendered), "\nADMIN_PASSWORD=\nCLUSTER_MODE=node\nCLUSTER_BROWSER_NICE=7\n") ||
		strings.Count(string(rendered), "CLUSTER_") != 2 {
		t.Fatalf("Mode=node 与 CLUSTER_BROWSER_NICE 应照写、其余多服务器键不写（err=%v）：\n%s", err, rendered)
	}
	cfg.Cluster.BrowserNice = "20"
	if _, err := cfg.RenderEnv(); err == nil || err.Error() != clusterSettingShortReason["CLUSTER_BROWSER_NICE"] {
		t.Fatalf("取值无效时应先按 Validate 报错：%v", err)
	}
}

// TestClusterSettingsKeysJSONRoundTrip JSON 字段 cluster_browsers_per_core 等往返保留原文；没有设置时不写这几项，旧数据没有时为没有设置；
// 取值无效时报错
func TestClusterSettingsKeysJSONRoundTrip(t *testing.T) {
	cfg := Default()
	cfg.Cluster = ClusterSettings{BrowsersPerCore: "4", BrowserMemGB: "1.5", MemReserveGB: "0", BrowserNice: "7"}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{
		"cluster_browsers_per_core": "4", "cluster_browser_mem_gb": "1.5", "cluster_mem_reserve_gb": "0", "cluster_browser_nice": "7",
	} {
		if fields[field] != want {
			t.Fatalf("JSON 字段 %s = %v，期望 %q", field, fields[field], want)
		}
	}
	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Cluster != cfg.Cluster {
		t.Fatalf("JSON 往返 = %+v err=%v，期望 %+v", decoded.Cluster, err, cfg.Cluster)
	}
	data, err = json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for field := range fields {
		if strings.HasPrefix(field, "cluster_") {
			t.Fatalf("没有设置时不应写 %s", field)
		}
	}
	var legacy Config
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.Cluster != (ClusterSettings{}) {
		t.Fatalf("旧数据（没有这几项）：%+v err=%v", legacy.Cluster, err)
	}
	fields["cluster_browser_nice"] = "20"
	invalidData, _ := json.Marshal(fields)
	if err := json.Unmarshal(invalidData, &legacy); err == nil || err.Error() != clusterSettingShortReason["CLUSTER_BROWSER_NICE"] {
		t.Fatalf("无效的 cluster_browser_nice 应报错：%v", err)
	}
}

// TestClusterSettingsKeysValidateReset Validate 对每个容量键的无效值报短的文案；resetKey 只改回这一项（不动模式与其他容量键），
// CLUSTER_MODE 的 resetKey 也只改模式
func TestClusterSettingsKeysValidateReset(t *testing.T) {
	full := ClusterSettings{Mode: ClusterModeController, BrowsersPerCore: "4", BrowserMemGB: "1.5", MemReserveGB: "0", BrowserNice: "7"}
	for _, key := range clusterSettingKeys {
		cfg := Default()
		cfg.Cluster = full
		switch key {
		case "CLUSTER_BROWSERS_PER_CORE":
			cfg.Cluster.BrowsersPerCore = "17"
		case "CLUSTER_BROWSER_MEM_GB":
			cfg.Cluster.BrowserMemGB = "Inf"
		case "CLUSTER_MEM_RESERVE_GB":
			cfg.Cluster.MemReserveGB = "64.5"
		case "CLUSTER_BROWSER_NICE":
			cfg.Cluster.BrowserNice = "5.5"
		}
		if err := cfg.Validate(); err == nil || err.Error() != clusterSettingShortReason[key] {
			t.Fatalf("%s：Validate 应报 %q：%v", key, clusterSettingShortReason[key], err)
		}
		cfg.resetKey(key)
		if err := cfg.Validate(); err != nil || clusterSettingOf(t, cfg.Cluster, key) != "" {
			t.Fatalf("%s：resetKey 之后应改回没有设置并校验通过：%+v err=%v", key, cfg.Cluster, err)
		}
		expected := full
		switch key {
		case "CLUSTER_BROWSERS_PER_CORE":
			expected.BrowsersPerCore = ""
		case "CLUSTER_BROWSER_MEM_GB":
			expected.BrowserMemGB = ""
		case "CLUSTER_MEM_RESERVE_GB":
			expected.MemReserveGB = ""
		case "CLUSTER_BROWSER_NICE":
			expected.BrowserNice = ""
		}
		if cfg.Cluster != expected {
			t.Fatalf("%s：resetKey 只应改这一项：%+v", key, cfg.Cluster)
		}
	}
	cfg := Default()
	cfg.Cluster = full
	cfg.Cluster.Mode = "x"
	cfg.resetKey("CLUSTER_MODE")
	if want := (ClusterSettings{BrowsersPerCore: "4", BrowserMemGB: "1.5", MemReserveGB: "0", BrowserNice: "7"}); cfg.Cluster != want {
		t.Fatalf("CLUSTER_MODE 的 resetKey 只应改模式：%+v", cfg.Cluster)
	}
	for key, value := range map[string]string{"CLUSTER_MODE": "off", "OTHER": "1"} {
		if _, err := NormalizeClusterSetting(key, value); err == nil {
			t.Fatalf("NormalizeClusterSetting(%s) 只收四个容量键", key)
		}
	}
	for _, test := range []struct{ key, value, want string }{
		{"CLUSTER_BROWSERS_PER_CORE", " +4 ", "4"}, {"CLUSTER_BROWSER_MEM_GB", "1.50", "1.5"}, {"CLUSTER_BROWSER_MEM_GB", "2", "2"},
		{"CLUSTER_MEM_RESERVE_GB", "0.0", "0"}, {"CLUSTER_MEM_RESERVE_GB", "-0", "0"}, {"CLUSTER_MEM_RESERVE_GB", " -0.0 ", "0"},
		{"CLUSTER_BROWSER_NICE", "", ""},
	} {
		if got, err := NormalizeClusterSetting(test.key, test.value); err != nil || got != test.want {
			t.Fatalf("NormalizeClusterSetting(%s, %q) = %q err=%v，期望 %q", test.key, test.value, got, err, test.want)
		}
	}
	// 直接构造的 “-0” 原文的生效值也是 +0（JSON 里不写成 -0）
	if value := (ClusterSettings{MemReserveGB: "-0"}).MemReserveGBValue(); value != 0 || math.Signbit(value) {
		t.Fatalf("“-0” 的生效值 = %v，期望 0", value)
	}
	if _, err := NormalizeClusterSetting("CLUSTER_BROWSER_NICE", "secret-99"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("错误只写键与范围，不写原值：%v", err)
	}
}

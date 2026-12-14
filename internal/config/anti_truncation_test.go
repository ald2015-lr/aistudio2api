package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 抗截断的 4 个配置（docs/anti-truncation.md 3.2.3，第 8 步）：ANTI_TRUNCATION_ENABLED（true/false，默认 true）、ANTI_TRUNCATION_MAX_ROUNDS（0 到 8，
// 默认 5）、ANTI_TRUNCATION_NONSTREAM_FAILURE（partial/error，默认 partial）、FULL_OUTPUT_WRAP（true/false，默认 true）

// antiTruncationKeys 为 4 个键，按 configKeys 里的顺序
var antiTruncationKeys = []string{"ANTI_TRUNCATION_ENABLED", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_NONSTREAM_FAILURE", "FULL_OUTPUT_WRAP"}

// TestAntiTruncationConfigDefaults 默认值：开启、5 轮、partial、包裹；4 个键在 configKeys 里、紧跟 LONG_OUTPUT_MAX_TOKENS（Save 不会丢、进程环境变量
// 能覆盖）；空值与没写都按默认值、不记无效项
func TestAntiTruncationConfigDefaults(t *testing.T) {
	clearOtherQueueEnv(t)
	index := slices.Index(configKeys[:], "LONG_OUTPUT_MAX_TOKENS")
	if index < 0 || !slices.Equal(configKeys[index+1:index+1+len(antiTruncationKeys)], antiTruncationKeys) {
		t.Fatalf("configKeys 应在 LONG_OUTPUT_MAX_TOKENS 之后依次有 %v：%v", antiTruncationKeys, configKeys[index:index+1+len(antiTruncationKeys)])
	}
	defaults := Default()
	if !defaults.AntiTruncationEnabled || defaults.AntiTruncationMaxRounds != 5 || defaults.AntiTruncationNonstreamFailure != "partial" ||
		!defaults.FullOutputWrap {
		t.Fatalf("默认值 = %t %d %q %t", defaults.AntiTruncationEnabled, defaults.AntiTruncationMaxRounds, defaults.AntiTruncationNonstreamFailure,
			defaults.FullOutputWrap)
	}
	for _, content := range []string{"", "ANTI_TRUNCATION_ENABLED=\nANTI_TRUNCATION_MAX_ROUNDS=\nANTI_TRUNCATION_NONSTREAM_FAILURE=\nFULL_OUTPUT_WRAP=\n"} {
		cfg, err := loadEnvContent(t, content)
		if err != nil || len(cfg.Invalid) != 0 || !cfg.AntiTruncationEnabled || cfg.AntiTruncationMaxRounds != 5 ||
			cfg.AntiTruncationNonstreamFailure != "partial" || !cfg.FullOutputWrap {
			t.Fatalf("%q：%+v 无效项 %+v err=%v，期望默认值", content, cfg, cfg.Invalid, err)
		}
	}
	// 没有写这一项的 Config{} 字面量：写出方式按默认 partial（校验通过、保存写 partial）
	literal := Default()
	literal.AntiTruncationNonstreamFailure = ""
	if err := literal.Validate(); err != nil || AntiTruncationFailureOrDefault(literal.AntiTruncationNonstreamFailure) != "partial" {
		t.Fatalf("空的写出方式应按默认 partial：%v", err)
	}
}

// TestAntiTruncationConfigLoad 有效值照写的读入（写出方式不区分大小写、去首尾空白）；写法无效或超出范围时这一项按默认值启动并记入无效项，原因写明
// 键名与取值范围（供启动日志与管理页顶部提示），不阻止启动；进程环境变量优先于 .env，环境变量里的无效值标明来源
func TestAntiTruncationConfigLoad(t *testing.T) {
	clearOtherQueueEnv(t)
	cfg, err := loadEnvContent(t,
		"ANTI_TRUNCATION_ENABLED=false\nANTI_TRUNCATION_MAX_ROUNDS=0\nANTI_TRUNCATION_NONSTREAM_FAILURE= Error \nFULL_OUTPUT_WRAP=false\n")
	if err != nil || len(cfg.Invalid) != 0 || cfg.AntiTruncationEnabled || cfg.AntiTruncationMaxRounds != 0 ||
		cfg.AntiTruncationNonstreamFailure != "error" || cfg.FullOutputWrap {
		t.Fatalf("有效值：%t %d %q %t 无效项 %+v err=%v", cfg.AntiTruncationEnabled, cfg.AntiTruncationMaxRounds, cfg.AntiTruncationNonstreamFailure,
			cfg.FullOutputWrap, cfg.Invalid, err)
	}
	if cfg, err := loadEnvContent(t, "ANTI_TRUNCATION_MAX_ROUNDS=8\n"); err != nil || cfg.AntiTruncationMaxRounds != 8 || len(cfg.Invalid) != 0 {
		t.Fatalf("上限 8 应有效：%d %+v err=%v", cfg.AntiTruncationMaxRounds, cfg.Invalid, err)
	}
	for _, test := range []struct {
		content, key, reason string
		check                func(Config) bool
	}{
		{"ANTI_TRUNCATION_MAX_ROUNDS=9\n", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_MAX_ROUNDS 必须是 0 到 8 的整数（0 表示不发救援轮）",
			func(cfg Config) bool { return cfg.AntiTruncationMaxRounds == 5 }},
		{"ANTI_TRUNCATION_MAX_ROUNDS=-1\n", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_MAX_ROUNDS",
			func(cfg Config) bool { return cfg.AntiTruncationMaxRounds == 5 }},
		{"ANTI_TRUNCATION_MAX_ROUNDS=five\n", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_MAX_ROUNDS",
			func(cfg Config) bool { return cfg.AntiTruncationMaxRounds == 5 }},
		{"ANTI_TRUNCATION_NONSTREAM_FAILURE=retry\n", "ANTI_TRUNCATION_NONSTREAM_FAILURE", "ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error",
			func(cfg Config) bool { return cfg.AntiTruncationNonstreamFailure == "partial" }},
		{"ANTI_TRUNCATION_ENABLED=maybe\n", "ANTI_TRUNCATION_ENABLED", "ANTI_TRUNCATION_ENABLED 必须是 true 或 false",
			func(cfg Config) bool { return cfg.AntiTruncationEnabled }},
		{"FULL_OUTPUT_WRAP=nope\n", "FULL_OUTPUT_WRAP", "FULL_OUTPUT_WRAP 必须是 true 或 false", func(cfg Config) bool { return cfg.FullOutputWrap }},
	} {
		cfg, err := loadEnvContent(t, test.content)
		item := requireInvalidKey(t, test.content, cfg, err, test.key)
		if !test.check(cfg) || !strings.Contains(item.Reason, test.reason) || item.Environment {
			t.Fatalf("%q：应按默认值启动、原因含 %q，得到 %+v（%+v）", test.content, test.reason, item, cfg)
		}
		if !strings.HasPrefix(item.Summary(), "配置项取值无效，已按默认值启动 | 键="+test.key+" | 原值=") {
			t.Fatalf("%q：启动日志的告警 = %q", test.content, item.Summary())
		}
	}

	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("ANTI_TRUNCATION_MAX_ROUNDS=3\nFULL_OUTPUT_WRAP=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTI_TRUNCATION_MAX_ROUNDS", "1")
	t.Setenv("FULL_OUTPUT_WRAP", "false")
	if cfg, err := Load(path); err != nil || cfg.AntiTruncationMaxRounds != 1 || cfg.FullOutputWrap {
		t.Fatalf("环境变量应覆盖 .env：%d %t err=%v", cfg.AntiTruncationMaxRounds, cfg.FullOutputWrap, err)
	}
	t.Setenv("ANTI_TRUNCATION_MAX_ROUNDS", "12")
	cfg, err = Load(path)
	if err != nil || cfg.AntiTruncationMaxRounds != 5 || len(cfg.Invalid) != 1 || !cfg.Invalid[0].Environment || cfg.Invalid[0].Value != "12" {
		t.Fatalf("环境变量里的无效值应按默认值并标明来自环境变量：%d %+v err=%v", cfg.AntiTruncationMaxRounds, cfg.Invalid, err)
	}
}

// TestAntiTruncationConfigValidate 管理页保存按 Validate 拒绝：轮数超出 0 到 8、写出方式不是 partial 或 error；两端（0、8）有效，写出方式的大小写不同也有效
func TestAntiTruncationConfigValidate(t *testing.T) {
	cfg := Default()
	for _, rounds := range []int{0, 1, 5, 8} {
		cfg.AntiTruncationMaxRounds = rounds
		if err := cfg.Validate(); err != nil {
			t.Fatalf("ANTI_TRUNCATION_MAX_ROUNDS=%d 校验失败: %v", rounds, err)
		}
	}
	for _, rounds := range []int{-1, 9, 64} {
		cfg.AntiTruncationMaxRounds = rounds
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_MAX_ROUNDS 必须是 0 到 8 的整数") {
			t.Fatalf("ANTI_TRUNCATION_MAX_ROUNDS=%d 应校验失败，实际 err=%v", rounds, err)
		}
	}
	cfg = Default()
	for _, mode := range []string{"partial", "error", "ERROR", " Partial "} {
		cfg.AntiTruncationNonstreamFailure = mode
		if err := cfg.Validate(); err != nil {
			t.Fatalf("ANTI_TRUNCATION_NONSTREAM_FAILURE=%q 校验失败: %v", mode, err)
		}
	}
	for _, mode := range []string{"retry", "502", "partial,error"} {
		cfg.AntiTruncationNonstreamFailure = mode
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error") {
			t.Fatalf("ANTI_TRUNCATION_NONSTREAM_FAILURE=%q 应校验失败，实际 err=%v", mode, err)
		}
	}
	invalid := Default()
	invalid.AntiTruncationMaxRounds = 9
	if err := invalid.Save(filepath.Join(t.TempDir(), ".env")); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_MAX_ROUNDS") {
		t.Fatalf("超出范围的值保存应失败，实际 err=%v", err)
	}
}

// TestAntiTruncationConfigRoundTrip .env 往返：读入、保存、再读入，第二次保存与第一次逐字节相同；保存的 .env 在 LONG_OUTPUT_MAX_TOKENS 之后依次写明
// 4 行（按现有约定，没有设置时写默认值，写出方式按规范写法小写）；JSON 往返保留（含关闭与 0），旧版 JSON 没有这些字段时按默认值
func TestAntiTruncationConfigRoundTrip(t *testing.T) {
	clearOtherQueueEnv(t)
	dir := t.TempDir()
	for _, test := range []struct {
		name, content, lines string
	}{
		{name: "没有设置", content: "",
			lines: "\nLONG_OUTPUT_MAX_TOKENS=262144\nANTI_TRUNCATION_ENABLED=true\nANTI_TRUNCATION_MAX_ROUNDS=5\nANTI_TRUNCATION_NONSTREAM_FAILURE=partial\nFULL_OUTPUT_WRAP=true\nAUTO_BUILTIN_TOOLS=early\nDOWNGRADE_GUARD="},
		{name: "全部改过", content: "ANTI_TRUNCATION_ENABLED=false\nANTI_TRUNCATION_MAX_ROUNDS=0\nANTI_TRUNCATION_NONSTREAM_FAILURE=ERROR\nFULL_OUTPUT_WRAP=false\n",
			lines: "\nLONG_OUTPUT_MAX_TOKENS=262144\nANTI_TRUNCATION_ENABLED=false\nANTI_TRUNCATION_MAX_ROUNDS=0\nANTI_TRUNCATION_NONSTREAM_FAILURE=error\nFULL_OUTPUT_WRAP=false\nAUTO_BUILTIN_TOOLS=early\nDOWNGRADE_GUARD="},
		{name: "上限", content: "ANTI_TRUNCATION_MAX_ROUNDS=8\n",
			lines: "\nANTI_TRUNCATION_MAX_ROUNDS=8\nANTI_TRUNCATION_NONSTREAM_FAILURE=partial\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(dir, test.name+".env")
			if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			first, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := first.Save(path); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(saved), test.lines) {
				t.Fatalf("保存的 .env 应含 %q：\n%s", test.lines, saved)
			}
			second, err := Load(path)
			if err != nil || !antiTruncationEqual(first, second) || len(second.Invalid) != 0 {
				t.Fatalf("再读入不同：%+v / %+v err=%v", first, second, err)
			}
			if err := second.Save(path); err != nil {
				t.Fatal(err)
			}
			again, err := os.ReadFile(path)
			if err != nil || string(again) != string(saved) {
				t.Fatalf("第二次保存应与第一次逐字节相同：\n%s\n---\n%s", saved, again)
			}
			data, err := json.Marshal(second)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Config
			if err := json.Unmarshal(data, &decoded); err != nil || !antiTruncationEqual(second, decoded) {
				t.Fatalf("JSON 往返不同：%s err=%v", data, err)
			}
		})
	}
	data, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["anti_truncation_enabled"] != true || fields["anti_truncation_max_rounds"] != float64(5) ||
		fields["anti_truncation_nonstream_failure"] != "partial" || fields["full_output_wrap"] != true {
		t.Fatalf("JSON 字段 = %v %v %v %v", fields["anti_truncation_enabled"], fields["anti_truncation_max_rounds"],
			fields["anti_truncation_nonstream_failure"], fields["full_output_wrap"])
	}
	for _, key := range []string{"anti_truncation_enabled", "anti_truncation_max_rounds", "anti_truncation_nonstream_failure", "full_output_wrap"} {
		delete(fields, key)
	}
	legacyData, _ := json.Marshal(fields)
	var legacy Config
	if err := json.Unmarshal(legacyData, &legacy); err != nil || !antiTruncationEqual(legacy, Default()) {
		t.Fatalf("旧版 JSON（没有这些字段）应按默认值：%+v err=%v", legacy, err)
	}
	fields["anti_truncation_max_rounds"], fields["anti_truncation_enabled"], fields["full_output_wrap"] = 0, false, false
	offData, _ := json.Marshal(fields)
	var off Config
	if err := json.Unmarshal(offData, &off); err != nil || off.AntiTruncationMaxRounds != 0 || off.AntiTruncationEnabled || off.FullOutputWrap {
		t.Fatalf("显式的 0 与关闭应保留：%+v err=%v", off, err)
	}
	fields["anti_truncation_max_rounds"] = 9
	badData, _ := json.Marshal(fields)
	var bad Config
	if err := json.Unmarshal(badData, &bad); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_MAX_ROUNDS") {
		t.Fatalf("JSON 里超出范围的轮数应报错，实际 err=%v", err)
	}
}

// TestTierRuleModelsRejectFullPrefix 权益规则不能写 full- 开头的名称（与 long- 相同，前缀在到达账户池之前就去掉了）：.env 里写了按默认列表启动并记入
// 无效项，管理页保存时 Validate 拒绝并指明配置键
func TestTierRuleModelsRejectFullPrefix(t *testing.T) {
	clearOtherQueueEnv(t)
	for _, key := range []string{"ULTRA_ONLY_MODELS", "PAID_ONLY_MODELS"} {
		content := key + "=gemini-4-carbon,FULL-gemini-4-argon\n"
		cfg, err := loadEnvContent(t, content)
		item := requireInvalidKey(t, content, cfg, err, key)
		if !strings.Contains(item.Reason, "不能写 full- 开头的名称") {
			t.Fatalf("%s：原因 = %q", key, item.Reason)
		}
	}
	cfg := Default()
	cfg.PaidOnlyModels = []string{"full-gemini-3.1-pro-preview"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "PAID_ONLY_MODELS 的模型 full-gemini-3.1-pro-preview 无效：不能写 full- 开头的名称") {
		t.Fatalf("保存 full- 开头的名称应失败：%v", err)
	}
	cfg.PaidOnlyModels = []string{"fullscreen-model"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("不以 full- 开头的名称应有效：%v", err)
	}
}

// antiTruncationEqual 比较两份配置的 4 项抗截断设置（写出方式按规范写法）
func antiTruncationEqual(a, b Config) bool {
	return a.AntiTruncationEnabled == b.AntiTruncationEnabled && a.AntiTruncationMaxRounds == b.AntiTruncationMaxRounds &&
		AntiTruncationFailureOrDefault(a.AntiTruncationNonstreamFailure) == AntiTruncationFailureOrDefault(b.AntiTruncationNonstreamFailure) &&
		a.FullOutputWrap == b.FullOutputWrap
}

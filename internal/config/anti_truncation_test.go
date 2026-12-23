package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// 抗截断的 7 个配置（docs/anti-truncation.md 3.2.3，第 8 步、拦截救援阶梯 3.14.6 与结尾核对 3.5.5）：ANTI_TRUNCATION_ENABLED（true/false，默认 true）、
// ANTI_TRUNCATION_MAX_ROUNDS（0 到 8，默认 5）、ANTI_TRUNCATION_NONSTREAM_FAILURE（partial/error，默认 partial）、ANTI_TRUNCATION_BLOCK_RETRIES
// （0 到 3，默认 3，0 按原规则）、ANTI_TRUNCATION_BLOCK_SWITCH（true/false，默认 false）、ANTI_TRUNCATION_TAIL_CHECK（off，或 fence、tag 的组合，
// 默认 fence,tag）、FULL_OUTPUT_WRAP（true/false，默认 true）

// antiTruncationKeys 为 7 个键，按 configKeys 里的顺序
var antiTruncationKeys = []string{
	"ANTI_TRUNCATION_ENABLED", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_NONSTREAM_FAILURE", "ANTI_TRUNCATION_BLOCK_RETRIES",
	"ANTI_TRUNCATION_BLOCK_SWITCH", "ANTI_TRUNCATION_TAIL_CHECK", "FULL_OUTPUT_WRAP",
}

// TestAntiTruncationConfigDefaults 默认值：开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、包裹；7 个键在 configKeys 里、紧跟
// LONG_OUTPUT_MAX_TOKENS（Save 不会丢、进程环境变量能覆盖）；空值与没写都按默认值、不记无效项
func TestAntiTruncationConfigDefaults(t *testing.T) {
	clearOtherQueueEnv(t)
	index := slices.Index(configKeys[:], "LONG_OUTPUT_MAX_TOKENS")
	if index < 0 || !slices.Equal(configKeys[index+1:index+1+len(antiTruncationKeys)], antiTruncationKeys) {
		t.Fatalf("configKeys 应在 LONG_OUTPUT_MAX_TOKENS 之后依次有 %v：%v", antiTruncationKeys, configKeys[index:index+1+len(antiTruncationKeys)])
	}
	defaults := Default()
	if !defaults.AntiTruncationEnabled || defaults.AntiTruncationMaxRounds != 5 || defaults.AntiTruncationNonstreamFailure != "partial" ||
		defaults.AntiTruncationBlockRetries != 3 || defaults.AntiTruncationBlockSwitch || defaults.AntiTruncationTailCheck != "fence,tag" ||
		!defaults.FullOutputWrap || (Config{}).AntiTruncationBlockSwitch {
		t.Fatalf("默认值 = %t %d %q %d %t %q %t", defaults.AntiTruncationEnabled, defaults.AntiTruncationMaxRounds, defaults.AntiTruncationNonstreamFailure,
			defaults.AntiTruncationBlockRetries, defaults.AntiTruncationBlockSwitch, defaults.AntiTruncationTailCheck, defaults.FullOutputWrap)
	}
	for _, content := range []string{
		"", "ANTI_TRUNCATION_ENABLED=\nANTI_TRUNCATION_MAX_ROUNDS=\nANTI_TRUNCATION_NONSTREAM_FAILURE=\nANTI_TRUNCATION_BLOCK_RETRIES=\n" +
			"ANTI_TRUNCATION_BLOCK_SWITCH=\nANTI_TRUNCATION_TAIL_CHECK=  \nFULL_OUTPUT_WRAP=\n",
	} {
		cfg, err := loadEnvContent(t, content)
		if err != nil || len(cfg.Invalid) != 0 || !cfg.AntiTruncationEnabled || cfg.AntiTruncationMaxRounds != 5 ||
			cfg.AntiTruncationNonstreamFailure != "partial" || cfg.AntiTruncationBlockRetries != 3 || cfg.AntiTruncationBlockSwitch ||
			cfg.AntiTruncationTailCheck != "fence,tag" || !cfg.FullOutputWrap {
			t.Fatalf("%q：%+v 无效项 %+v err=%v，期望默认值", content, cfg, cfg.Invalid, err)
		}
	}
	// 没有写这一项的 Config{} 字面量：写出方式按默认 partial、结尾核对按默认 fence,tag（校验通过、保存写默认值）
	literal := Default()
	literal.AntiTruncationNonstreamFailure, literal.AntiTruncationTailCheck = "", ""
	if err := literal.Validate(); err != nil || AntiTruncationFailureOrDefault(literal.AntiTruncationNonstreamFailure) != "partial" ||
		AntiTruncationTailCheckOrDefault(literal.AntiTruncationTailCheck) != "fence,tag" ||
		literal.saveValues(nil)["ANTI_TRUNCATION_TAIL_CHECK"] != "fence,tag" {
		t.Fatalf("空的写出方式与结尾核对应按默认 partial、fence,tag：%v", err)
	}
}

// TestAntiTruncationTailCheckNormalize ANTI_TRUNCATION_TAIL_CHECK 的写法（与 replytail.ParseClasses 同一规则，app 的测试另核对两者一致）：
// 不分大小写，各项去空白、去重、顺序不限，空项跳过，规范写法按 fence,tag 的顺序；off 与类别同时出现、不认识的名称（open 的子类在试点之前也不认）、
// 只有空项无效。无效写法原样返回去空白的小写写法，由校验报错
func TestAntiTruncationTailCheckNormalize(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{"", ""}, {"  ", ""}, {"fence,tag", "fence,tag"}, {"tag,fence", "fence,tag"}, {"TAG , fence", "fence,tag"}, {"fence,fence", "fence"},
		{" Fence ", "fence"}, {"tag", "tag"}, {"fence,", "fence"}, {",tag,,", "tag"}, {"off", "off"}, {"OFF", "off"}, {"off,off", "off"},
	} {
		if got := NormalizeAntiTruncationTailCheck(test.value); got != test.want {
			t.Errorf("NormalizeAntiTruncationTailCheck(%q) = %q，期望 %q", test.value, got, test.want)
		}
		if test.want != "" {
			if err := validateAntiTruncationTailCheck(NormalizeAntiTruncationTailCheck(test.value)); err != nil {
				t.Errorf("%q 应有效：%v", test.value, err)
			}
		}
	}
	for _, value := range []string{",", " , ", "off,fence", "Tag,OFF", "colon", "fence,colon", "fences", "true", "fence;tag"} {
		got := NormalizeAntiTruncationTailCheck(value)
		if got != strings.ToLower(strings.TrimSpace(value)) {
			t.Errorf("无效写法 %q 应原样返回去空白的小写写法，得到 %q", value, got)
		}
		if err := validateAntiTruncationTailCheck(got); err == nil || err.Error() != AntiTruncationTailCheckInvalidMessage {
			t.Errorf("%q 应校验失败、报 %q，实际 err=%v", value, AntiTruncationTailCheckInvalidMessage, err)
		}
	}
	if AntiTruncationTailCheckOrDefault("") != AntiTruncationTailCheckDefault || AntiTruncationTailCheckOrDefault(" TAG ") != "tag" {
		t.Fatal("AntiTruncationTailCheckOrDefault 应把空值换成默认 fence,tag、其余按规范写法")
	}
	if AntiTruncationTailCheckInvalidMessage != "ANTI_TRUNCATION_TAIL_CHECK 必须是 off，或 fence、tag 中的一个或两个（逗号分隔）" {
		t.Fatalf("无效值的报错 = %q", AntiTruncationTailCheckInvalidMessage)
	}
}

// TestAntiTruncationConfigLoad 有效值照写的读入（写出方式不区分大小写、去首尾空白）；写法无效或超出范围时这一项按默认值启动并记入无效项，原因写明
// 键名与取值范围（供启动日志与管理页顶部提示），不阻止启动；进程环境变量优先于 .env，环境变量里的无效值标明来源
func TestAntiTruncationConfigLoad(t *testing.T) {
	clearOtherQueueEnv(t)
	cfg, err := loadEnvContent(t, "ANTI_TRUNCATION_ENABLED=false\nANTI_TRUNCATION_MAX_ROUNDS=0\nANTI_TRUNCATION_NONSTREAM_FAILURE= Error \n"+
		"ANTI_TRUNCATION_BLOCK_RETRIES=0\nANTI_TRUNCATION_BLOCK_SWITCH=true\nANTI_TRUNCATION_TAIL_CHECK= OFF \nFULL_OUTPUT_WRAP=false\n")
	if err != nil || len(cfg.Invalid) != 0 || cfg.AntiTruncationEnabled || cfg.AntiTruncationMaxRounds != 0 ||
		cfg.AntiTruncationNonstreamFailure != "error" || cfg.AntiTruncationBlockRetries != 0 || !cfg.AntiTruncationBlockSwitch ||
		cfg.AntiTruncationTailCheck != "off" || cfg.FullOutputWrap {
		t.Fatalf("有效值：%t %d %q %d %t %q %t 无效项 %+v err=%v", cfg.AntiTruncationEnabled, cfg.AntiTruncationMaxRounds, cfg.AntiTruncationNonstreamFailure,
			cfg.AntiTruncationBlockRetries, cfg.AntiTruncationBlockSwitch, cfg.AntiTruncationTailCheck, cfg.FullOutputWrap, cfg.Invalid, err)
	}
	for value, want := range map[string]string{"tag , FENCE": "fence,tag", "fence": "fence", "tag,tag": "tag"} {
		content := "ANTI_TRUNCATION_TAIL_CHECK=" + value + "\n"
		if cfg, err := loadEnvContent(t, content); err != nil || cfg.AntiTruncationTailCheck != want || len(cfg.Invalid) != 0 {
			t.Fatalf("%q 应有效、规范写法为 %q：%q %+v err=%v", content, want, cfg.AntiTruncationTailCheck, cfg.Invalid, err)
		}
	}
	if cfg, err := loadEnvContent(t, "ANTI_TRUNCATION_MAX_ROUNDS=8\n"); err != nil || cfg.AntiTruncationMaxRounds != 8 || len(cfg.Invalid) != 0 {
		t.Fatalf("上限 8 应有效：%d %+v err=%v", cfg.AntiTruncationMaxRounds, cfg.Invalid, err)
	}
	for _, retries := range []int{1, 2, 3} {
		content := "ANTI_TRUNCATION_BLOCK_RETRIES=" + strconv.Itoa(retries) + "\n"
		if cfg, err := loadEnvContent(t, content); err != nil || cfg.AntiTruncationBlockRetries != retries || len(cfg.Invalid) != 0 {
			t.Fatalf("%q 应有效：%d %+v err=%v", content, cfg.AntiTruncationBlockRetries, cfg.Invalid, err)
		}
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
		{"ANTI_TRUNCATION_BLOCK_RETRIES=4\n", "ANTI_TRUNCATION_BLOCK_RETRIES",
			"ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数（0 表示按原规则：同一拦截原因连续 2 次就停）",
			func(cfg Config) bool { return cfg.AntiTruncationBlockRetries == 3 }},
		{"ANTI_TRUNCATION_BLOCK_RETRIES=-1\n", "ANTI_TRUNCATION_BLOCK_RETRIES",
			"ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数（0 表示按原规则：同一拦截原因连续 2 次就停）",
			func(cfg Config) bool { return cfg.AntiTruncationBlockRetries == 3 }},
		{"ANTI_TRUNCATION_BLOCK_RETRIES=three\n", "ANTI_TRUNCATION_BLOCK_RETRIES",
			"ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数（0 表示按原规则：同一拦截原因连续 2 次就停）",
			func(cfg Config) bool { return cfg.AntiTruncationBlockRetries == 3 }},
		{"ANTI_TRUNCATION_ENABLED=maybe\n", "ANTI_TRUNCATION_ENABLED", "ANTI_TRUNCATION_ENABLED 必须是 true 或 false",
			func(cfg Config) bool { return cfg.AntiTruncationEnabled }},
		{"FULL_OUTPUT_WRAP=nope\n", "FULL_OUTPUT_WRAP", "FULL_OUTPUT_WRAP 必须是 true 或 false", func(cfg Config) bool { return cfg.FullOutputWrap }},
		{"ANTI_TRUNCATION_BLOCK_SWITCH=on\n", "ANTI_TRUNCATION_BLOCK_SWITCH", "ANTI_TRUNCATION_BLOCK_SWITCH 必须是 true 或 false",
			func(cfg Config) bool { return !cfg.AntiTruncationBlockSwitch }},
		{"ANTI_TRUNCATION_TAIL_CHECK=off,fence\n", "ANTI_TRUNCATION_TAIL_CHECK", AntiTruncationTailCheckInvalidMessage,
			func(cfg Config) bool { return cfg.AntiTruncationTailCheck == "fence,tag" }},
		{"ANTI_TRUNCATION_TAIL_CHECK=colon\n", "ANTI_TRUNCATION_TAIL_CHECK", AntiTruncationTailCheckInvalidMessage,
			func(cfg Config) bool { return cfg.AntiTruncationTailCheck == "fence,tag" }},
		{"ANTI_TRUNCATION_TAIL_CHECK=,\n", "ANTI_TRUNCATION_TAIL_CHECK", AntiTruncationTailCheckInvalidMessage,
			func(cfg Config) bool { return cfg.AntiTruncationTailCheck == "fence,tag" }},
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
	t.Setenv("ANTI_TRUNCATION_MAX_ROUNDS", "1")
	t.Setenv("ANTI_TRUNCATION_BLOCK_RETRIES", "1")
	t.Setenv("ANTI_TRUNCATION_BLOCK_SWITCH", "true")
	t.Setenv("ANTI_TRUNCATION_TAIL_CHECK", "tag")
	if cfg, err := Load(path); err != nil || cfg.AntiTruncationBlockRetries != 1 || !cfg.AntiTruncationBlockSwitch || cfg.AntiTruncationTailCheck != "tag" ||
		len(cfg.Invalid) != 0 {
		t.Fatalf("环境变量应能设置换写法种数、拦截换号与结尾核对：%d %t %q %+v err=%v", cfg.AntiTruncationBlockRetries, cfg.AntiTruncationBlockSwitch,
			cfg.AntiTruncationTailCheck, cfg.Invalid, err)
	}
	t.Setenv("ANTI_TRUNCATION_TAIL_CHECK", "fence,off")
	cfg, err = Load(path)
	if err != nil || cfg.AntiTruncationTailCheck != "fence,tag" || len(cfg.Invalid) != 1 || !cfg.Invalid[0].Environment ||
		cfg.Invalid[0].Key != "ANTI_TRUNCATION_TAIL_CHECK" {
		t.Fatalf("环境变量里无效的结尾核对应按默认值并标明来自环境变量：%q %+v err=%v", cfg.AntiTruncationTailCheck, cfg.Invalid, err)
	}
}

// TestAntiTruncationConfigValidate 管理页保存按 Validate 拒绝：轮数超出 0 到 8、写出方式不是 partial 或 error、换写法超出 0 到 3、结尾核对不是 off 或
// fence、tag 的组合；两端（0、8 与 0、3）有效，写出方式与结尾核对的大小写、先后不同也有效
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
	cfg = Default()
	for _, retries := range []int{0, 1, 2, 3} {
		cfg.AntiTruncationBlockRetries = retries
		if err := cfg.Validate(); err != nil {
			t.Fatalf("ANTI_TRUNCATION_BLOCK_RETRIES=%d 校验失败: %v", retries, err)
		}
	}
	for _, retries := range []int{-1, 4, 16} {
		cfg.AntiTruncationBlockRetries = retries
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数") {
			t.Fatalf("ANTI_TRUNCATION_BLOCK_RETRIES=%d 应校验失败，实际 err=%v", retries, err)
		}
	}
	cfg = Default()
	for _, mode := range []string{"fence,tag", "off", "fence", "tag", "Tag,Fence", "", " fence , "} {
		cfg.AntiTruncationTailCheck = mode
		if err := cfg.Validate(); err != nil {
			t.Fatalf("ANTI_TRUNCATION_TAIL_CHECK=%q 校验失败: %v", mode, err)
		}
	}
	for _, mode := range []string{"off,tag", "colon", ",", "fence tag"} {
		cfg.AntiTruncationTailCheck = mode
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), AntiTruncationTailCheckInvalidMessage) {
			t.Fatalf("ANTI_TRUNCATION_TAIL_CHECK=%q 应校验失败，实际 err=%v", mode, err)
		}
	}
	invalid := Default()
	invalid.AntiTruncationMaxRounds = 9
	if err := invalid.Save(filepath.Join(t.TempDir(), ".env")); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_MAX_ROUNDS") {
		t.Fatalf("超出范围的值保存应失败，实际 err=%v", err)
	}
}

// TestAntiTruncationConfigRoundTrip .env 往返：读入、保存、再读入，第二次保存与第一次逐字节相同；保存的 .env 在 LONG_OUTPUT_MAX_TOKENS 之后依次写明
// 7 行（按现有约定，没有设置时写默认值，写出方式与结尾核对按规范写法小写）；JSON 往返保留（含关闭与 0），旧版 JSON 没有这些字段时按默认值
func TestAntiTruncationConfigRoundTrip(t *testing.T) {
	clearOtherQueueEnv(t)
	dir := t.TempDir()
	for _, test := range []struct {
		name, content, lines string
	}{
		{name: "没有设置", content: "",
			lines: "\nLONG_OUTPUT_MAX_TOKENS=262144\nANTI_TRUNCATION_ENABLED=true\nANTI_TRUNCATION_MAX_ROUNDS=5\nANTI_TRUNCATION_NONSTREAM_FAILURE=partial\n" +
				"ANTI_TRUNCATION_BLOCK_RETRIES=3\nANTI_TRUNCATION_BLOCK_SWITCH=false\nANTI_TRUNCATION_TAIL_CHECK=fence,tag\nFULL_OUTPUT_WRAP=true\n" +
				"AUTO_BUILTIN_TOOLS=early\nDOWNGRADE_GUARD="},
		{name: "全部改过", content: "ANTI_TRUNCATION_ENABLED=false\nANTI_TRUNCATION_MAX_ROUNDS=0\nANTI_TRUNCATION_NONSTREAM_FAILURE=ERROR\n" +
			"ANTI_TRUNCATION_BLOCK_RETRIES=0\nANTI_TRUNCATION_BLOCK_SWITCH=TRUE\nANTI_TRUNCATION_TAIL_CHECK=Off\nFULL_OUTPUT_WRAP=false\n",
			lines: "\nLONG_OUTPUT_MAX_TOKENS=262144\nANTI_TRUNCATION_ENABLED=false\nANTI_TRUNCATION_MAX_ROUNDS=0\nANTI_TRUNCATION_NONSTREAM_FAILURE=error\n" +
				"ANTI_TRUNCATION_BLOCK_RETRIES=0\nANTI_TRUNCATION_BLOCK_SWITCH=true\nANTI_TRUNCATION_TAIL_CHECK=off\nFULL_OUTPUT_WRAP=false\n" +
				"AUTO_BUILTIN_TOOLS=early\nDOWNGRADE_GUARD="},
		{name: "上限", content: "ANTI_TRUNCATION_MAX_ROUNDS=8\nANTI_TRUNCATION_BLOCK_RETRIES=2\n",
			lines: "\nANTI_TRUNCATION_MAX_ROUNDS=8\nANTI_TRUNCATION_NONSTREAM_FAILURE=partial\nANTI_TRUNCATION_BLOCK_RETRIES=2\n"},
		{name: "只核对标签", content: "ANTI_TRUNCATION_TAIL_CHECK= tag , tag \n",
			lines: "\nANTI_TRUNCATION_BLOCK_SWITCH=false\nANTI_TRUNCATION_TAIL_CHECK=tag\nFULL_OUTPUT_WRAP=true\n"},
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
		fields["anti_truncation_nonstream_failure"] != "partial" || fields["anti_truncation_block_retries"] != float64(3) ||
		fields["anti_truncation_block_switch"] != false || fields["anti_truncation_tail_check"] != "fence,tag" || fields["full_output_wrap"] != true {
		t.Fatalf("JSON 字段 = %v %v %v %v %v %v %v", fields["anti_truncation_enabled"], fields["anti_truncation_max_rounds"],
			fields["anti_truncation_nonstream_failure"], fields["anti_truncation_block_retries"], fields["anti_truncation_block_switch"],
			fields["anti_truncation_tail_check"], fields["full_output_wrap"])
	}
	// 结尾核对按规范写法输出：没有写这一项的 Config{} 字面量（空串）写默认 fence,tag，直接赋的大小写、先后不同的写法写规范写法
	for value, want := range map[string]string{"": "fence,tag", " TAG ,fence": "fence,tag", "Off": "off"} {
		literal := Default()
		literal.AntiTruncationTailCheck = value
		data, err := json.Marshal(literal)
		var got map[string]any
		if err != nil || json.Unmarshal(data, &got) != nil || got["anti_truncation_tail_check"] != want {
			t.Fatalf("结尾核对 %q 的 JSON 应为规范写法 %q：%v err=%v", value, want, got["anti_truncation_tail_check"], err)
		}
	}
	for _, key := range []string{
		"anti_truncation_enabled", "anti_truncation_max_rounds", "anti_truncation_nonstream_failure", "anti_truncation_block_retries",
		"anti_truncation_block_switch", "anti_truncation_tail_check", "full_output_wrap",
	} {
		delete(fields, key)
	}
	legacyData, _ := json.Marshal(fields)
	var legacy Config
	if err := json.Unmarshal(legacyData, &legacy); err != nil || !antiTruncationEqual(legacy, Default()) {
		t.Fatalf("旧版 JSON（没有这些字段）应按默认值：%+v err=%v", legacy, err)
	}
	fields["anti_truncation_max_rounds"], fields["anti_truncation_enabled"], fields["full_output_wrap"] = 0, false, false
	fields["anti_truncation_block_retries"], fields["anti_truncation_block_switch"] = 0, true
	fields["anti_truncation_tail_check"] = "OFF"
	offData, _ := json.Marshal(fields)
	var off Config
	if err := json.Unmarshal(offData, &off); err != nil || off.AntiTruncationMaxRounds != 0 || off.AntiTruncationEnabled || off.FullOutputWrap ||
		off.AntiTruncationBlockRetries != 0 || !off.AntiTruncationBlockSwitch || off.AntiTruncationTailCheck != "off" {
		t.Fatalf("显式的 0、关闭、打开拦截换号与关闭结尾核对应保留（结尾核对按规范写法）：%+v err=%v", off, err)
	}
	fields["anti_truncation_tail_check"] = "off,tag"
	badData, _ := json.Marshal(fields)
	var badTail Config
	if err := json.Unmarshal(badData, &badTail); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_TAIL_CHECK") {
		t.Fatalf("JSON 里无效的结尾核对应报错，实际 err=%v", err)
	}
	fields["anti_truncation_tail_check"] = "off"
	fields["anti_truncation_max_rounds"] = 9
	badData, _ = json.Marshal(fields)
	var bad Config
	if err := json.Unmarshal(badData, &bad); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_MAX_ROUNDS") {
		t.Fatalf("JSON 里超出范围的轮数应报错，实际 err=%v", err)
	}
	fields["anti_truncation_max_rounds"], fields["anti_truncation_block_retries"] = 5, 4
	badData, _ = json.Marshal(fields)
	var badRetries Config
	if err := json.Unmarshal(badData, &badRetries); err == nil || !strings.Contains(err.Error(), "ANTI_TRUNCATION_BLOCK_RETRIES") {
		t.Fatalf("JSON 里超出范围的换写法种数应报错，实际 err=%v", err)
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

// antiTruncationEqual 比较两份配置的 7 项抗截断设置（写出方式与结尾核对按规范写法）
func antiTruncationEqual(a, b Config) bool {
	return a.AntiTruncationEnabled == b.AntiTruncationEnabled && a.AntiTruncationMaxRounds == b.AntiTruncationMaxRounds &&
		AntiTruncationFailureOrDefault(a.AntiTruncationNonstreamFailure) == AntiTruncationFailureOrDefault(b.AntiTruncationNonstreamFailure) &&
		a.AntiTruncationBlockRetries == b.AntiTruncationBlockRetries && a.AntiTruncationBlockSwitch == b.AntiTruncationBlockSwitch &&
		AntiTruncationTailCheckOrDefault(a.AntiTruncationTailCheck) == AntiTruncationTailCheckOrDefault(b.AntiTruncationTailCheck) &&
		a.FullOutputWrap == b.FullOutputWrap
}

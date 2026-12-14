package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 自动打开内置工具（docs/auto-tools.md 2.1）：AUTO_BUILTIN_TOOLS 取 off、fallback 或 early，默认 early，不分大小写、去首尾空白，空值按默认

// TestAutoBuiltinToolsConfig 见 docs/auto-tools.md 10.A1：默认 early；.env 写 " Early " 读成 early、空值读成 early；写法无效时按默认值启动并进无效项列表，
// 管理页保存（Validate）报 “AUTO_BUILTIN_TOOLS 必须是 off、fallback 或 early”；保存写出 AUTO_BUILTIN_TOOLS=early 且紧跟 FULL_OUTPUT_WRAP= 那一行；
// JSON 往返；Config{} 字面量（没有写这一项）按默认
func TestAutoBuiltinToolsConfig(t *testing.T) {
	clearOtherQueueEnv(t)
	index := slices.Index(configKeys[:], "FULL_OUTPUT_WRAP")
	if index < 0 || configKeys[index+1] != "AUTO_BUILTIN_TOOLS" {
		t.Fatalf("configKeys 里 AUTO_BUILTIN_TOOLS 应紧跟 FULL_OUTPUT_WRAP：%v", configKeys[index:index+2])
	}
	if Default().AutoBuiltinTools != AutoBuiltinToolsEarly || AutoBuiltinToolsEarly != "early" || AutoBuiltinToolsFallback != "fallback" ||
		AutoBuiltinToolsOff != "off" {
		t.Fatalf("默认值 = %q", Default().AutoBuiltinTools)
	}
	for _, test := range []struct{ content, want string }{
		{"", "early"},
		{"AUTO_BUILTIN_TOOLS=\n", "early"},
		{"AUTO_BUILTIN_TOOLS= Early \n", "early"},
		{"AUTO_BUILTIN_TOOLS=FALLBACK\n", "fallback"},
		{"AUTO_BUILTIN_TOOLS=off\n", "off"},
	} {
		cfg, err := loadEnvContent(t, test.content)
		if err != nil || len(cfg.Invalid) != 0 || AutoBuiltinToolsOrDefault(cfg.AutoBuiltinTools) != test.want {
			t.Fatalf("%q：读成 %q 无效项 %+v err=%v，期望 %q", test.content, cfg.AutoBuiltinTools, cfg.Invalid, err, test.want)
		}
	}
	for _, content := range []string{"AUTO_BUILTIN_TOOLS=maybe\n", "AUTO_BUILTIN_TOOLS=on\n", "AUTO_BUILTIN_TOOLS=early,fallback\n"} {
		cfg, err := loadEnvContent(t, content)
		item := requireInvalidKey(t, content, cfg, err, "AUTO_BUILTIN_TOOLS")
		if cfg.AutoBuiltinTools != "early" || item.Reason != "AUTO_BUILTIN_TOOLS 必须是 off、fallback 或 early" || item.Environment {
			t.Fatalf("%q：应按默认 early 启动并记入无效项，得到 %q %+v", content, cfg.AutoBuiltinTools, item)
		}
		if !strings.HasPrefix(item.Summary(), "配置项取值无效，已按默认值启动 | 键=AUTO_BUILTIN_TOOLS | 原值=") {
			t.Fatalf("%q：启动日志的告警 = %q", content, item.Summary())
		}
	}
	// 进程环境变量优先于 .env，环境变量里的无效值标明来源
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("AUTO_BUILTIN_TOOLS=off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUTO_BUILTIN_TOOLS", "fallback")
	if cfg, err := Load(path); err != nil || cfg.AutoBuiltinTools != "fallback" {
		t.Fatalf("环境变量应覆盖 .env：%q err=%v", cfg.AutoBuiltinTools, err)
	}
	t.Setenv("AUTO_BUILTIN_TOOLS", "sometimes")
	if cfg, err := Load(path); err != nil || cfg.AutoBuiltinTools != "early" || len(cfg.Invalid) != 1 || !cfg.Invalid[0].Environment {
		t.Fatalf("环境变量里的无效值应按默认值并标明来自环境变量：%q %+v err=%v", cfg.AutoBuiltinTools, cfg.Invalid, err)
	}
	clearOtherQueueEnv(t)

	// 管理页保存按 Validate 拒绝无效值；大小写不同、空值（Config{} 字面量没有写这一项）有效
	cfg := Default()
	for _, mode := range []string{"off", "fallback", "early", "EARLY", " Fallback ", ""} {
		cfg.AutoBuiltinTools = mode
		if err := cfg.Validate(); err != nil {
			t.Fatalf("AUTO_BUILTIN_TOOLS=%q 校验失败: %v", mode, err)
		}
	}
	for _, mode := range []string{"maybe", "true", "early fallback"} {
		cfg.AutoBuiltinTools = mode
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "AUTO_BUILTIN_TOOLS 必须是 off、fallback 或 early") {
			t.Fatalf("AUTO_BUILTIN_TOOLS=%q 应校验失败，实际 err=%v", mode, err)
		}
	}
	if AutoBuiltinToolsOrDefault("") != "early" || AutoBuiltinToolsOrDefault(" OFF ") != "off" || NormalizeAutoBuiltinTools(" Early ") != "early" {
		t.Fatal("规范写法不对")
	}
	if err := (Config{}).Validate(); err != nil && strings.Contains(err.Error(), "AUTO_BUILTIN_TOOLS") {
		t.Fatalf("Config{} 字面量的空值应按默认 early：%v", err)
	}

	// .env 往返：保存写出 AUTO_BUILTIN_TOOLS=early（没有设置时写默认值）且紧跟 FULL_OUTPUT_WRAP= 那一行；改过的值按规范写法写出；第二次保存逐字节相同
	dir := t.TempDir()
	for _, test := range []struct{ name, content, line string }{
		{"没有设置", "", "\nFULL_OUTPUT_WRAP=true\nAUTO_BUILTIN_TOOLS=early\n"},
		{"改过", "AUTO_BUILTIN_TOOLS= Off \n", "\nFULL_OUTPUT_WRAP=true\nAUTO_BUILTIN_TOOLS=off\n"},
		{"fallback", "AUTO_BUILTIN_TOOLS=fallback\nFULL_OUTPUT_WRAP=false\n", "\nFULL_OUTPUT_WRAP=false\nAUTO_BUILTIN_TOOLS=fallback\n"},
	} {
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
		if err != nil || !strings.Contains(string(saved), test.line) {
			t.Fatalf("%s：保存的 .env 应含 %q：\n%s", test.name, test.line, saved)
		}
		second, err := Load(path)
		if err != nil || second.AutoBuiltinTools != first.AutoBuiltinTools || len(second.Invalid) != 0 {
			t.Fatalf("%s：再读入不同：%q / %q err=%v", test.name, first.AutoBuiltinTools, second.AutoBuiltinTools, err)
		}
		if err := second.Save(path); err != nil {
			t.Fatal(err)
		}
		if again, err := os.ReadFile(path); err != nil || string(again) != string(saved) {
			t.Fatalf("%s：第二次保存应与第一次逐字节相同", test.name)
		}
	}
	literal := Default()
	literal.AutoBuiltinTools = ""
	literalPath := filepath.Join(dir, "literal.env")
	if err := literal.Save(literalPath); err != nil {
		t.Fatal(err)
	}
	if saved, err := os.ReadFile(literalPath); err != nil || !strings.Contains(string(saved), "\nAUTO_BUILTIN_TOOLS=early\n") {
		t.Fatalf("空值保存应写默认 early：\n%s", saved)
	}

	// JSON 往返；旧版 JSON 没有这一项时为默认 early；JSON 里的无效值报错
	for _, mode := range []string{"off", "fallback", "early"} {
		value := Default()
		value.AutoBuiltinTools = mode
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil || fields["auto_builtin_tools"] != mode {
			t.Fatalf("JSON 字段 = %v err=%v", fields["auto_builtin_tools"], err)
		}
		var decoded Config
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.AutoBuiltinTools != mode {
			t.Fatalf("JSON 往返不同：%q err=%v", decoded.AutoBuiltinTools, err)
		}
		delete(fields, "auto_builtin_tools")
		legacyData, _ := json.Marshal(fields)
		var legacy Config
		if err := json.Unmarshal(legacyData, &legacy); err != nil || legacy.AutoBuiltinTools != "early" {
			t.Fatalf("旧版 JSON（没有这一项）应按默认 early：%q err=%v", legacy.AutoBuiltinTools, err)
		}
		fields["auto_builtin_tools"] = "sometimes"
		badData, _ := json.Marshal(fields)
		var bad Config
		if err := json.Unmarshal(badData, &bad); err == nil || !strings.Contains(err.Error(), "AUTO_BUILTIN_TOOLS") {
			t.Fatalf("JSON 里的无效值应报错，实际 err=%v", err)
		}
	}
	data, err := json.Marshal(Config{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil || fields["auto_builtin_tools"] != "early" {
		t.Fatalf("Config{} 字面量的 JSON 应按默认 early：%v err=%v", fields["auto_builtin_tools"], err)
	}
}

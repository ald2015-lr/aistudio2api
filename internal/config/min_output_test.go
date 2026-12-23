package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestMinOutputTokensConfig 最大输出 token 下限（MIN_OUTPUT_TOKENS）：默认 0（客户端的值原样生效，与官网相同），没写与空值都按默认；.env 里明确写着的值（含原来的
// 默认值 60000）照旧生效；写错按默认值启动并记入无效项，保存时拒绝负数；进程环境变量优先；.env 与管理接口 JSON 往返
func TestMinOutputTokensConfig(t *testing.T) {
	clearConfigEnv(t)
	if got := Default().MinOutputTokens; got != 0 {
		t.Fatalf("默认值 = %d，期望 0", got)
	}
	for _, test := range []struct {
		content string
		tokens  int
		invalid bool
	}{
		{content: "PROXY_API_KEY=sk-test\n"}, {content: "MIN_OUTPUT_TOKENS=\n"}, {content: "MIN_OUTPUT_TOKENS=0\n"},
		{content: "MIN_OUTPUT_TOKENS=60000\n", tokens: 60000}, {content: "MIN_OUTPUT_TOKENS=1\n", tokens: 1},
		{content: "MIN_OUTPUT_TOKENS=abc\n", invalid: true}, {content: "MIN_OUTPUT_TOKENS=-1\n", invalid: true},
	} {
		cfg, err := Load(writeEnv(t, test.content))
		if test.invalid {
			requireInvalidKey(t, test.content, cfg, err, "MIN_OUTPUT_TOKENS")
		} else if err != nil || len(cfg.Invalid) != 0 {
			t.Fatalf("%q：无效项 %+v，错误 %v", test.content, cfg.Invalid, err)
		}
		if cfg.MinOutputTokens != test.tokens {
			t.Fatalf("%q：得到 %d，期望 %d", test.content, cfg.MinOutputTokens, test.tokens)
		}
	}
	negative := Default()
	negative.MinOutputTokens = -1
	if err := negative.Validate(); err == nil || !strings.Contains(err.Error(), "MIN_OUTPUT_TOKENS") {
		t.Fatalf("负数保存时应被拒绝：%v", err)
	}
	t.Setenv("MIN_OUTPUT_TOKENS", "2048")
	if cfg, err := Load(writeEnv(t, "MIN_OUTPUT_TOKENS=60000\n")); err != nil || cfg.MinOutputTokens != 2048 {
		t.Fatalf("进程环境变量应优先：%d err=%v", cfg.MinOutputTokens, err)
	}
	os.Unsetenv("MIN_OUTPUT_TOKENS")
	for _, tokens := range []int{0, 60000} {
		saved := Default()
		saved.MinOutputTokens = tokens
		path := filepath.Join(t.TempDir(), ".env")
		if err := saved.Save(path); err != nil {
			t.Fatal(err)
		}
		if loaded, err := Load(path); err != nil || loaded.MinOutputTokens != tokens {
			t.Fatalf("保存 %d 后读回 %d err=%v", tokens, loaded.MinOutputTokens, err)
		}
		encoded, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Config
		if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.MinOutputTokens != tokens {
			t.Fatalf("JSON 往返 %d：得到 %d err=%v", tokens, decoded.MinOutputTokens, err)
		}
		var legacy map[string]any
		_ = json.Unmarshal(encoded, &legacy)
		delete(legacy, "min_output_tokens")
		legacyJSON, _ := json.Marshal(legacy)
		if err := json.Unmarshal(legacyJSON, &decoded); err != nil || decoded.MinOutputTokens != 0 {
			t.Fatalf("旧版 JSON 没有这个字段时应按默认值：%d err=%v", decoded.MinOutputTokens, err)
		}
	}
}

// TestMinOutputTokensDocumented .env.example、两份 README 的配置表与管理页表单的默认值都与代码一致；.env.example 的位置在 LONG_OUTPUT_ENABLED 之前（与 configKeys 的
// 先后相同）
func TestMinOutputTokensDocumented(t *testing.T) {
	value := Default().saveValues(nil)["MIN_OUTPUT_TOKENS"]
	example := repoFile(t, ".env.example")
	lines := regexp.MustCompile(`(?m)^MIN_OUTPUT_TOKENS=(.*)$`).FindAllStringSubmatch(example, -1)
	if len(lines) != 1 || lines[0][1] != value || strings.Index(example, "\nMIN_OUTPUT_TOKENS=") > strings.Index(example, "\nLONG_OUTPUT_ENABLED=") ||
		slices.Index(configKeys[:], "MIN_OUTPUT_TOKENS") > slices.Index(configKeys[:], "LONG_OUTPUT_ENABLED") {
		t.Errorf(".env.example 的 MIN_OUTPUT_TOKENS = %q，期望只有一行、值为 %q、在 LONG_OUTPUT_ENABLED 之前", lines, value)
	}
	for _, name := range []string{"README.md", "README_en.md"} {
		if row := "| `MIN_OUTPUT_TOKENS` | `" + value + "` |"; strings.Count(repoFile(t, name), row) != 1 {
			t.Errorf("%s 的配置表应只有一行以 %q 开头", name, row)
		}
	}
	if form := repoFile(t, "web/src/components/SettingsPanel.vue"); !strings.Contains(form, "\n  min_output_tokens: "+value+",\n") {
		t.Errorf("管理页表单的默认值应为 %s", value)
	}
}

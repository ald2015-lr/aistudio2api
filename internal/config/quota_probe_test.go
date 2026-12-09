package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 额度试探（冷启动学习期，QUOTA_PROBE_LIMIT，见 app/quota_probe.go）的配置：默认 1，0 到 4，0 为关闭

// TestQuotaProbeConfig 默认 1；空值沿用默认；0 为关闭；写法无效或超出 0 到 4 时按默认值启动并记入无效项（不阻止启动）；进程环境变量优先于 .env；
// 键在 configKeys 里、紧跟 OVERLOAD_PAUSE（Save 不会丢、环境变量能覆盖）
func TestQuotaProbeConfig(t *testing.T) {
	clearOtherQueueEnv(t)
	index := slices.Index(configKeys[:], "QUOTA_PROBE_LIMIT")
	if index < 0 || configKeys[index-1] != "OVERLOAD_PAUSE" {
		t.Fatalf("configKeys 应在 OVERLOAD_PAUSE 之后有 QUOTA_PROBE_LIMIT（第 %d 个）", index)
	}
	if cfg := Default(); cfg.QuotaProbeLimit != 1 {
		t.Fatalf("默认值 = %d，期望 1", cfg.QuotaProbeLimit)
	}
	for _, test := range []struct {
		content string
		limit   int
	}{
		{content: "", limit: 1},
		{content: "QUOTA_PROBE_LIMIT=\n", limit: 1},
		{content: "QUOTA_PROBE_LIMIT=0\n", limit: 0},
		{content: "QUOTA_PROBE_LIMIT=4\n", limit: 4},
		{content: "QUOTA_PROBE_LIMIT= 2 \n", limit: 2},
	} {
		cfg, err := loadEnvContent(t, test.content)
		if err != nil || cfg.QuotaProbeLimit != test.limit || len(cfg.Invalid) != 0 {
			t.Fatalf("%q：QuotaProbeLimit=%d，无效项 %+v，err=%v，期望 %d", test.content, cfg.QuotaProbeLimit, cfg.Invalid, err, test.limit)
		}
	}
	for _, content := range []string{"QUOTA_PROBE_LIMIT=5\n", "QUOTA_PROBE_LIMIT=-1\n", "QUOTA_PROBE_LIMIT=x\n", "QUOTA_PROBE_LIMIT=1.5\n"} {
		cfg, err := loadEnvContent(t, content)
		item := requireInvalidKey(t, content, cfg, err, "QUOTA_PROBE_LIMIT")
		if cfg.QuotaProbeLimit != 1 || !strings.Contains(item.Reason, "QUOTA_PROBE_LIMIT") {
			t.Fatalf("%q：无效时应取默认 1，得到 %d（原因 %q）", content, cfg.QuotaProbeLimit, item.Reason)
		}
		if !strings.HasPrefix(item.Summary(), "配置项取值无效，已按默认值启动 | 键=QUOTA_PROBE_LIMIT") {
			t.Fatalf("%q：启动日志的告警 = %q", content, item.Summary())
		}
	}

	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("QUOTA_PROBE_LIMIT=3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUOTA_PROBE_LIMIT", "0")
	cfg, err := Load(path)
	if err != nil || cfg.QuotaProbeLimit != 0 {
		t.Fatalf("环境变量 0 应覆盖 .env 的 3：%d err=%v", cfg.QuotaProbeLimit, err)
	}
	t.Setenv("QUOTA_PROBE_LIMIT", "9")
	cfg, err = Load(path)
	if err != nil || cfg.QuotaProbeLimit != 1 || len(cfg.Invalid) != 1 || !cfg.Invalid[0].Environment {
		t.Fatalf("环境变量里的无效值应按默认值并标明来自环境变量：%d %+v err=%v", cfg.QuotaProbeLimit, cfg.Invalid, err)
	}
}

// TestQuotaProbeValidate 取值范围 0 到 4（两端都有效）；超出范围时 Validate（管理页保存）报错，错误写明键名
func TestQuotaProbeValidate(t *testing.T) {
	cfg := Default()
	for _, limit := range []int{0, 1, 4} {
		cfg.QuotaProbeLimit = limit
		if err := cfg.Validate(); err != nil {
			t.Fatalf("QUOTA_PROBE_LIMIT=%d 校验失败: %v", limit, err)
		}
	}
	for _, limit := range []int{-1, 5, 100} {
		cfg.QuotaProbeLimit = limit
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "QUOTA_PROBE_LIMIT 必须是 0 到 4 的整数（0 表示关闭额度试探）") {
			t.Fatalf("QUOTA_PROBE_LIMIT=%d 应校验失败，实际 err=%v", limit, err)
		}
	}
}

// TestQuotaProbeRoundTrip 保存后再读取、JSON 往返都保留（含 0）；保存的 .env 在 OVERLOAD_PAUSE 之后写明这一行；旧版 JSON 没有这个字段时
// 按默认值，显式的 0 保留；超出范围的值不能保存
func TestQuotaProbeRoundTrip(t *testing.T) {
	clearOtherQueueEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	for _, limit := range []int{0, 1, 4} {
		cfg := Default()
		cfg.QuotaProbeLimit = limit
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if line := "\nOVERLOAD_PAUSE=15s\nQUOTA_PROBE_LIMIT=" + string(rune('0'+limit)) + "\nMODEL_FALLBACKS="; !strings.Contains(string(content), line) {
			t.Fatalf("保存的 .env 应在 OVERLOAD_PAUSE 之后写明 QUOTA_PROBE_LIMIT=%d：\n%s", limit, content)
		}
		loaded, err := Load(path)
		if err != nil || loaded.QuotaProbeLimit != limit {
			t.Fatalf(".env 往返 = %d err=%v，期望 %d", loaded.QuotaProbeLimit, err, limit)
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Config
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.QuotaProbeLimit != limit {
			t.Fatalf("JSON 往返 = %d err=%v，期望 %d", decoded.QuotaProbeLimit, err, limit)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil || fields["quota_probe_limit"] != float64(limit) {
			t.Fatalf("JSON 字段 = %v err=%v", fields["quota_probe_limit"], err)
		}
	}
	invalid := Default()
	invalid.QuotaProbeLimit = 5
	if err := invalid.Save(path); err == nil || !strings.Contains(err.Error(), "QUOTA_PROBE_LIMIT") {
		t.Fatalf("超出范围的值保存应失败，实际 err=%v", err)
	}

	data, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "quota_probe_limit")
	legacyData, _ := json.Marshal(fields)
	var legacy Config
	if err := json.Unmarshal(legacyData, &legacy); err != nil || legacy.QuotaProbeLimit != 1 {
		t.Fatalf("旧版 JSON（没有这个字段）：%d err=%v，期望 1", legacy.QuotaProbeLimit, err)
	}
	fields["quota_probe_limit"] = 0
	offData, _ := json.Marshal(fields)
	var off Config
	if err := json.Unmarshal(offData, &off); err != nil || off.QuotaProbeLimit != 0 {
		t.Fatalf("显式的 0：%d err=%v，期望关闭", off.QuotaProbeLimit, err)
	}
}

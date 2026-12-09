package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestOverloadConfig 模型过载快速失败的两项设置：默认 OVERLOAD_RETRY=1、OVERLOAD_PAUSE=15s；空值沿用默认；0 为关闭对应的一项；
// 写法无效或超出范围（重试 0 到 4，暂停 0 或 5s 到 5m）时按默认值启动并记入无效项（不阻止启动）；进程环境变量优先于 .env；
// 两个键都在 configKeys 里（Save 不会丢、环境变量能覆盖）
func TestOverloadConfig(t *testing.T) {
	clearOtherQueueEnv(t)
	for _, key := range []string{"OVERLOAD_RETRY", "OVERLOAD_PAUSE"} {
		if !slices.Contains(configKeys[:], key) {
			t.Fatalf("configKeys 缺少 %s：Save 会丢掉这个键，进程环境变量也覆盖不了它", key)
		}
	}
	if cfg := Default(); cfg.OverloadRetry != 1 || cfg.OverloadPause != 15*time.Second {
		t.Fatalf("默认值 = %d、%s，期望 1、15s", cfg.OverloadRetry, cfg.OverloadPause)
	}
	for _, test := range []struct {
		content string
		retry   int
		pause   time.Duration
	}{
		{content: "", retry: 1, pause: 15 * time.Second},
		{content: "OVERLOAD_RETRY=\nOVERLOAD_PAUSE=\n", retry: 1, pause: 15 * time.Second},
		{content: "OVERLOAD_RETRY=0\nOVERLOAD_PAUSE=0\n", retry: 0, pause: 0},
		{content: "OVERLOAD_RETRY=0\nOVERLOAD_PAUSE=0s\n", retry: 0, pause: 0},
		{content: "OVERLOAD_RETRY=4\nOVERLOAD_PAUSE=5s\n", retry: 4, pause: 5 * time.Second},
		{content: "OVERLOAD_RETRY= 2 \nOVERLOAD_PAUSE=5m\n", retry: 2, pause: 5 * time.Minute},
		{content: "OVERLOAD_PAUSE=1m30s\n", retry: 1, pause: 90 * time.Second},
	} {
		cfg, err := loadEnvContent(t, test.content)
		if err != nil || cfg.OverloadRetry != test.retry || cfg.OverloadPause != test.pause || len(cfg.Invalid) != 0 {
			t.Fatalf("%q：OverloadRetry=%d OverloadPause=%s，无效项 %+v，err=%v，期望 %d、%s",
				test.content, cfg.OverloadRetry, cfg.OverloadPause, cfg.Invalid, err, test.retry, test.pause)
		}
	}
	for _, test := range []struct {
		content string
		key     string
	}{
		{content: "OVERLOAD_RETRY=-1\n", key: "OVERLOAD_RETRY"},
		{content: "OVERLOAD_RETRY=5\n", key: "OVERLOAD_RETRY"},
		{content: "OVERLOAD_RETRY=abc\n", key: "OVERLOAD_RETRY"},
		{content: "OVERLOAD_RETRY=1.5\n", key: "OVERLOAD_RETRY"},
		{content: "OVERLOAD_PAUSE=-1s\n", key: "OVERLOAD_PAUSE"},
		{content: "OVERLOAD_PAUSE=abc\n", key: "OVERLOAD_PAUSE"},
		// 没有单位：不按秒猜
		{content: "OVERLOAD_PAUSE=15\n", key: "OVERLOAD_PAUSE"},
		// 不为 0 时不能短于 5s（暂停一到期就试探，等于没有刹车）、不能长于 5m
		{content: "OVERLOAD_PAUSE=300ms\n", key: "OVERLOAD_PAUSE"},
		{content: "OVERLOAD_PAUSE=4s\n", key: "OVERLOAD_PAUSE"},
		{content: "OVERLOAD_PAUSE=6m\n", key: "OVERLOAD_PAUSE"},
	} {
		cfg, err := loadEnvContent(t, test.content)
		item := requireInvalidKey(t, test.content, cfg, err, test.key)
		if cfg.OverloadRetry != 1 || cfg.OverloadPause != 15*time.Second || !strings.Contains(item.Reason, test.key) {
			t.Fatalf("%q：无效时应取默认 1、15s，得到 %d、%s（原因 %q）", test.content, cfg.OverloadRetry, cfg.OverloadPause, item.Reason)
		}
		if !strings.HasPrefix(item.Summary(), "配置项取值无效，已按默认值启动 | 键="+test.key) {
			t.Fatalf("%q：启动日志的告警 = %q", test.content, item.Summary())
		}
	}
	// 一项无效只改回这一项：另一项照写的值
	if cfg, err := loadEnvContent(t, "OVERLOAD_RETRY=9\nOVERLOAD_PAUSE=0\n"); err != nil || cfg.OverloadRetry != 1 || cfg.OverloadPause != 0 {
		t.Fatalf("只有 OVERLOAD_RETRY 无效：得到 %d、%s err=%v，期望 1、0s", cfg.OverloadRetry, cfg.OverloadPause, err)
	}

	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("OVERLOAD_RETRY=2\nOVERLOAD_PAUSE=30s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OVERLOAD_RETRY", "0")
	t.Setenv("OVERLOAD_PAUSE", "0")
	cfg, err := Load(path)
	if err != nil || cfg.OverloadRetry != 0 || cfg.OverloadPause != 0 {
		t.Fatalf("环境变量 0 应覆盖 .env 的 2、30s：%d、%s err=%v", cfg.OverloadRetry, cfg.OverloadPause, err)
	}
	t.Setenv("OVERLOAD_PAUSE", "9m")
	cfg, err = Load(path)
	if err != nil || cfg.OverloadPause != 15*time.Second || len(cfg.Invalid) != 1 || !cfg.Invalid[0].Environment {
		t.Fatalf("环境变量里的无效值应按默认值并标明来自环境变量：%s %+v err=%v", cfg.OverloadPause, cfg.Invalid, err)
	}
}

// TestOverloadValidate 取值范围：OVERLOAD_RETRY 0 到 4；OVERLOAD_PAUSE 0 或 5s 到 5m（两端都有效）；超出范围时 Validate（管理页保存）报错，
// 错误写明键名
func TestOverloadValidate(t *testing.T) {
	cfg := Default()
	for _, retry := range []int{0, 1, 4} {
		cfg.OverloadRetry = retry
		if err := cfg.Validate(); err != nil {
			t.Fatalf("OVERLOAD_RETRY=%d 校验失败: %v", retry, err)
		}
	}
	for _, retry := range []int{-1, 5, 100} {
		cfg.OverloadRetry = retry
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "OVERLOAD_RETRY 必须是 0 到 4 的整数") {
			t.Fatalf("OVERLOAD_RETRY=%d 应校验失败，实际 err=%v", retry, err)
		}
	}
	cfg.OverloadRetry = 1
	for _, pause := range []time.Duration{0, 5 * time.Second, 15 * time.Second, 5 * time.Minute} {
		cfg.OverloadPause = pause
		if err := cfg.Validate(); err != nil {
			t.Fatalf("OVERLOAD_PAUSE=%s 校验失败: %v", pause, err)
		}
	}
	for _, pause := range []time.Duration{-time.Second, time.Millisecond, 4999 * time.Millisecond, 5*time.Minute + time.Second} {
		cfg.OverloadPause = pause
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "OVERLOAD_PAUSE 必须是 0（不刹车）或 5s 到 5m 的时长") {
			t.Fatalf("OVERLOAD_PAUSE=%s 应校验失败，实际 err=%v", pause, err)
		}
	}
}

// TestOverloadRoundTrip 保存后再读取、JSON 往返都保留两项（含 0）；保存的 .env 写明这两行；旧版 JSON 没有这两个字段时按默认值，
// 超出范围的值不能保存
func TestOverloadRoundTrip(t *testing.T) {
	clearOtherQueueEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	for _, test := range []struct {
		retry int
		pause time.Duration
	}{{retry: 0, pause: 0}, {retry: 1, pause: 15 * time.Second}, {retry: 4, pause: 2 * time.Minute}, {retry: 2, pause: 0}} {
		cfg := Default()
		cfg.OverloadRetry, cfg.OverloadPause = test.retry, test.pause
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// 之后是额度试探（QUOTA_PROBE_LIMIT，默认 1）
		lines := "\nOTHER_QUEUE_WAIT=30s\nOVERLOAD_RETRY=" + strconv.Itoa(test.retry) + "\nOVERLOAD_PAUSE=" + test.pause.String() + "\nQUOTA_PROBE_LIMIT=1\nMODEL_FALLBACKS="
		if !strings.Contains(string(content), lines) {
			t.Fatalf("保存的 .env 应在 OTHER_QUEUE_WAIT 之后写明两行（%d、%s）：\n%s", test.retry, test.pause, content)
		}
		loaded, err := Load(path)
		if err != nil || loaded.OverloadRetry != test.retry || loaded.OverloadPause != test.pause {
			t.Fatalf(".env 往返 = %d、%s err=%v，期望 %d、%s", loaded.OverloadRetry, loaded.OverloadPause, err, test.retry, test.pause)
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Config
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.OverloadRetry != test.retry || decoded.OverloadPause != test.pause {
			t.Fatalf("JSON 往返 = %d、%s err=%v，期望 %d、%s", decoded.OverloadRetry, decoded.OverloadPause, err, test.retry, test.pause)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil || fields["overload_retry"] != float64(test.retry) ||
			fields["overload_pause"] != test.pause.String() {
			t.Fatalf("JSON 字段 = %v、%v err=%v", fields["overload_retry"], fields["overload_pause"], err)
		}
	}
	for _, mutate := range []func(*Config){
		func(cfg *Config) { cfg.OverloadRetry = 5 },
		func(cfg *Config) { cfg.OverloadPause = time.Second },
	} {
		invalid := Default()
		mutate(&invalid)
		if err := invalid.Save(path); err == nil || !strings.Contains(err.Error(), "OVERLOAD_") {
			t.Fatalf("超出范围的值保存应失败，实际 err=%v", err)
		}
	}

	// 旧版 JSON：没有这两个字段时按默认值；显式的 0 与 0s 为关闭
	data, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "overload_retry")
	delete(fields, "overload_pause")
	legacyData, _ := json.Marshal(fields)
	var legacy Config
	if err := json.Unmarshal(legacyData, &legacy); err != nil || legacy.OverloadRetry != 1 || legacy.OverloadPause != 15*time.Second {
		t.Fatalf("旧版 JSON（没有两个字段）：%d、%s err=%v，期望 1、15s", legacy.OverloadRetry, legacy.OverloadPause, err)
	}
	fields["overload_retry"], fields["overload_pause"] = 0, "0s"
	offData, _ := json.Marshal(fields)
	var off Config
	if err := json.Unmarshal(offData, &off); err != nil || off.OverloadRetry != 0 || off.OverloadPause != 0 {
		t.Fatalf("显式的 0 与 0s：%d、%s err=%v，期望关闭", off.OverloadRetry, off.OverloadPause, err)
	}
	fields["overload_pause"] = "1s"
	badData, _ := json.Marshal(fields)
	var bad Config
	if err := json.Unmarshal(badData, &bad); err == nil || !strings.Contains(err.Error(), "OVERLOAD_PAUSE") {
		t.Fatalf("JSON 里超出范围的暂停应报错，实际 err=%v", err)
	}
}

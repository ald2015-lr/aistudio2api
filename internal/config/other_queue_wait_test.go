package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// clearOtherQueueEnv 清掉会覆盖 .env 的进程环境变量（OTHER_QUEUE_WAIT、它依赖的 REQUEST_TIMEOUT 与其余配置键）
func clearOtherQueueEnv(t *testing.T) {
	t.Helper()
	for _, key := range configKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

// loadEnvContent 把 content 写成 .env 后加载
func loadEnvContent(t *testing.T, content string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

// TestOtherQueueWaitConfig 其他模型的排队上限默认 30s，未配置时不超过请求超时；0 为关闭；写法无效、为负或超过请求超时时按默认值启动
// 并记入无效项；进程环境变量优先于 .env；键在 configKeys 里（Save 不会丢、环境变量能覆盖）
func TestOtherQueueWaitConfig(t *testing.T) {
	clearOtherQueueEnv(t)
	if !slices.Contains(configKeys[:], "OTHER_QUEUE_WAIT") {
		t.Fatal("configKeys 缺少 OTHER_QUEUE_WAIT：Save 会丢掉这个键，进程环境变量也覆盖不了它")
	}
	if cfg := Default(); cfg.OtherQueueWait != 30*time.Second {
		t.Fatalf("默认值 = %s，期望 30s", cfg.OtherQueueWait)
	}
	for _, test := range []struct {
		content string
		wait    time.Duration
	}{
		{content: "", wait: 30 * time.Second},
		{content: "OTHER_QUEUE_WAIT=\n", wait: 30 * time.Second},
		{content: "OTHER_QUEUE_WAIT=0\n", wait: 0},
		{content: "OTHER_QUEUE_WAIT=0s\n", wait: 0},
		{content: "OTHER_QUEUE_WAIT=45s\n", wait: 45 * time.Second},
		{content: "OTHER_QUEUE_WAIT=2m\nREQUEST_TIMEOUT=15m\n", wait: 2 * time.Minute},
		// 旧配置的请求超时短于 30s、没有这一项：按请求超时封顶，照常载入
		{content: "REQUEST_TIMEOUT=20s\n", wait: 20 * time.Second},
		{content: "REQUEST_TIMEOUT=20s\nOTHER_QUEUE_WAIT=\n", wait: 20 * time.Second},
		{content: "REQUEST_TIMEOUT=20s\nOTHER_QUEUE_WAIT=20s\n", wait: 20 * time.Second},
	} {
		cfg, err := loadEnvContent(t, test.content)
		if err != nil || cfg.OtherQueueWait != test.wait || len(cfg.Invalid) != 0 {
			t.Fatalf("%q：OtherQueueWait = %s，无效项 %+v，err=%v，期望 %s", test.content, cfg.OtherQueueWait, cfg.Invalid, err, test.wait)
		}
	}
	for _, test := range []struct {
		content string
		wait    time.Duration
	}{
		{content: "OTHER_QUEUE_WAIT=-1s\n", wait: 30 * time.Second},
		{content: "OTHER_QUEUE_WAIT=abc\n", wait: 30 * time.Second},
		{content: "OTHER_QUEUE_WAIT=30\n", wait: 30 * time.Second},
		{content: "OTHER_QUEUE_WAIT=6m\nREQUEST_TIMEOUT=5m\n", wait: 30 * time.Second},
		// 超过请求超时：改回不超过请求超时的默认值
		{content: "OTHER_QUEUE_WAIT=25s\nREQUEST_TIMEOUT=20s\n", wait: 20 * time.Second},
	} {
		cfg, err := loadEnvContent(t, test.content)
		item := requireInvalidKey(t, test.content, cfg, err, "OTHER_QUEUE_WAIT")
		if cfg.OtherQueueWait != test.wait || !strings.Contains(item.Reason, "OTHER_QUEUE_WAIT") {
			t.Fatalf("%q：无效时应取默认 %s，得到 %s（原因 %q）", test.content, test.wait, cfg.OtherQueueWait, item.Reason)
		}
	}
	if _, err := loadEnvContent(t, "OTHER_QUEUE_WAIT=abc\n"); err != nil {
		t.Fatalf("写法无效不应阻止启动：%v", err)
	}

	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("OTHER_QUEUE_WAIT=40s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OTHER_QUEUE_WAIT", "0")
	if cfg, err := Load(path); err != nil || cfg.OtherQueueWait != 0 {
		t.Fatalf("环境变量 0 应覆盖 .env 的 40s：%s err=%v", cfg.OtherQueueWait, err)
	}
	// 进程环境变量给出的短请求超时同样封顶默认值
	t.Setenv("OTHER_QUEUE_WAIT", "")
	os.Unsetenv("OTHER_QUEUE_WAIT")
	t.Setenv("REQUEST_TIMEOUT", "12s")
	if cfg, err := Load(path + ".missing"); err != nil || cfg.OtherQueueWait != 12*time.Second {
		t.Fatalf("环境变量 REQUEST_TIMEOUT=12s：OtherQueueWait = %s err=%v，期望 12s", cfg.OtherQueueWait, err)
	}
}

// TestOtherQueueWaitValidate 排队上限不能为负、不能超过请求超时；0 与等于请求超时都有效
func TestOtherQueueWaitValidate(t *testing.T) {
	cfg := Default()
	for _, wait := range []time.Duration{0, time.Second, 30 * time.Second, cfg.RequestTimeout} {
		cfg.OtherQueueWait = wait
		if err := cfg.Validate(); err != nil {
			t.Fatalf("排队上限 %s 校验失败: %v", wait, err)
		}
	}
	cfg.OtherQueueWait = -time.Second
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "OTHER_QUEUE_WAIT") {
		t.Fatalf("负数排队上限应校验失败，实际 err=%v", err)
	}
	cfg.OtherQueueWait = cfg.RequestTimeout + time.Second
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "OTHER_QUEUE_WAIT 不能超过 REQUEST_TIMEOUT") {
		t.Fatalf("超过请求超时的排队上限应校验失败，实际 err=%v", err)
	}
}

// TestOtherQueueWaitRoundTrip 保存后再读取、JSON 往返都保留排队上限（含 0）；保存的 .env 写明这一行；
// 旧版 JSON 没有这个字段时按默认 30s 与请求超时中较小者
func TestOtherQueueWaitRoundTrip(t *testing.T) {
	for _, key := range configKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	path := filepath.Join(t.TempDir(), ".env")
	for _, wait := range []time.Duration{0, 45 * time.Second, 30 * time.Second} {
		cfg := Default()
		cfg.OtherQueueWait = wait
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), "\nOTHER_QUEUE_WAIT="+wait.String()+"\n") {
			t.Fatalf("保存的 .env 应写明 OTHER_QUEUE_WAIT=%s：\n%s", wait, content)
		}
		loaded, err := Load(path)
		if err != nil || loaded.OtherQueueWait != wait {
			t.Fatalf(".env 往返 = %s err=%v，期望 %s", loaded.OtherQueueWait, err, wait)
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Config
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.OtherQueueWait != wait {
			t.Fatalf("JSON 往返 = %s err=%v，期望 %s", decoded.OtherQueueWait, err, wait)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil || fields["other_queue_wait"] != wait.String() {
			t.Fatalf("JSON 字段 other_queue_wait = %v err=%v，期望 %q", fields["other_queue_wait"], err, wait.String())
		}
	}
	// 超过请求超时的排队上限不能保存
	invalid := Default()
	invalid.OtherQueueWait = invalid.RequestTimeout + time.Second
	if err := invalid.Save(path); err == nil || !strings.Contains(err.Error(), "OTHER_QUEUE_WAIT") {
		t.Fatalf("超过请求超时的排队上限保存应失败，实际 err=%v", err)
	}

	for _, test := range []struct {
		timeout time.Duration
		wait    time.Duration
	}{
		{timeout: 5 * time.Minute, wait: 30 * time.Second},
		{timeout: 10 * time.Second, wait: 10 * time.Second},
	} {
		legacy := Default()
		legacy.RequestTimeout = test.timeout
		legacy.PrimaryQueueWait = min(legacy.PrimaryQueueWait, test.timeout)
		legacy.UltraPrimaryQueueWait = min(legacy.UltraPrimaryQueueWait, test.timeout)
		data, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		delete(fields, "other_queue_wait")
		legacyData, _ := json.Marshal(fields)
		var decoded Config
		if err := json.Unmarshal(legacyData, &decoded); err != nil || decoded.OtherQueueWait != test.wait {
			t.Fatalf("旧版 JSON（request_timeout=%s，没有 other_queue_wait）：OtherQueueWait = %s err=%v，期望 %s", test.timeout, decoded.OtherQueueWait, err, test.wait)
		}
	}
}

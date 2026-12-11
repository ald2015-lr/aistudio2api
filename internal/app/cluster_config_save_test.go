package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 管理页保存设置与多服务器的键（CLUSTER_MODE）：管理页不编辑，保存时沿用 .env 里的原行（取值无效也照旧），文件里没有就不写，
// 不把进程环境变量里的值写进 .env

// saveRuntimeConfigUnchanged 读出设置后原样提交（管理页什么都不改、点保存）
func saveRuntimeConfigUnchanged(t *testing.T, admin *runtimeAdmin) []config.InvalidValue {
	t.Helper()
	current, err := admin.RuntimeConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := admin.UpdateRuntimeConfig(context.Background(), current)
	if err != nil {
		t.Fatal(err)
	}
	invalid := make([]config.InvalidValue, 0, len(saved.InvalidConfig))
	for _, item := range saved.InvalidConfig {
		invalid = append(invalid, config.InvalidValue{Key: item.Key, Value: item.Value, Environment: item.Environment})
	}
	return invalid
}

// TestUpdateRuntimeConfigKeepsClusterMode .env 里写了 CLUSTER_MODE 时，管理页保存设置沿用原行（写在最后一行）；
// 取值无效时原行照旧，保存后管理页仍列出这一项
func TestUpdateRuntimeConfigKeepsClusterMode(t *testing.T) {
	clearBootConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, value := range []string{"controller", "bogus"} {
		path := filepath.Join(t.TempDir(), ".env")
		if err := config.Default().Save(path); err != nil {
			t.Fatal(err)
		}
		base, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		line := "CLUSTER_MODE=" + value + "\n"
		if err := os.WriteFile(path, append(base, line...), 0o600); err != nil {
			t.Fatal(err)
		}
		admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(ctx)}
		invalid := saveRuntimeConfigUnchanged(t, admin)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != string(base)+line {
			t.Fatalf("CLUSTER_MODE=%s：保存后的 .env 应只在最后多一行原值：\n%s", value, data)
		}
		listed := slices.ContainsFunc(invalid, func(item config.InvalidValue) bool {
			return item.Key == "CLUSTER_MODE" && item.Value == "bogus" && !item.Environment
		})
		wantInvalid := 0
		if value == "bogus" {
			wantInvalid = 1
		}
		if listed != (wantInvalid == 1) || len(invalid) != wantInvalid {
			t.Fatalf("CLUSTER_MODE=%s：保存后的无效项 = %+v", value, invalid)
		}
		reloaded, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if value == "controller" && reloaded.Cluster.Mode != config.ClusterModeController {
			t.Fatalf("保存后读回的模式 = %q", reloaded.Cluster.Mode)
		}
	}
}

// TestUpdateRuntimeConfigDoesNotPersistEnvClusterMode CLUSTER_MODE 只在进程环境变量里时，管理页保存不把它写进 .env
func TestUpdateRuntimeConfigDoesNotPersistEnvClusterMode(t *testing.T) {
	clearBootConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), ".env")
	if err := config.Default().Save(path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLUSTER_MODE", "controller")
	if loaded, err := config.Load(path); err != nil || loaded.Cluster.Mode != config.ClusterModeController {
		t.Fatalf("测试前提：环境变量里的模式应生效：%q err=%v", loaded.Cluster.Mode, err)
	}
	admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(ctx)}
	saveRuntimeConfigUnchanged(t, admin)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "CLUSTER_") {
		t.Fatalf("保存后的 .env 不应写进程环境变量里的 CLUSTER_MODE：\n%s", data)
	}
}

// TestUpdateRuntimeConfigOffEnvUnchanged 集群模式关闭（没有设置）时管理页用当前值保存，.env 与加入多服务器之前的代码写出的
// 逐字节相同：从集群关闭金样里记下的 .env（由加入多服务器之前的代码写出）开始，在同样的工作目录（相对路径 .env 与账户目录 auth）
// 原样保存一次
func TestUpdateRuntimeConfigOffEnvUnchanged(t *testing.T) {
	clearBootConfigEnv(t)
	data, err := os.ReadFile(filepath.Join("testdata", clusterOffGoldenFile))
	if err != nil {
		t.Fatal(err)
	}
	var record clusterOffRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.Env == "" || strings.Contains(record.Env, "CLUSTER_") {
		t.Fatalf("测试前提：金样里记下的 .env 应有内容、没有 CLUSTER_ 行：\n%s", record.Env)
	}
	t.Chdir(t.TempDir())
	for _, id := range clusterOffAccounts {
		writeClusterOffAccount(t, id)
	}
	if err := os.WriteFile(".env", []byte(record.Env), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admin := &runtimeAdmin{configPath: ".env", requests: newRequestRegistry(ctx)}
	for range 2 {
		if invalid := saveRuntimeConfigUnchanged(t, admin); len(invalid) != 0 {
			t.Fatalf("保存后不应有无效项：%+v", invalid)
		}
		saved, err := os.ReadFile(".env")
		if err != nil {
			t.Fatal(err)
		}
		if string(saved) != record.Env {
			t.Fatalf("保存后的 .env 与金样记下的不同：%s", goldenDiff([]byte(record.Env), saved))
		}
		info, err := os.Stat(".env")
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf(".env 的权限 = %v err=%v", info.Mode().Perm(), err)
		}
	}
}

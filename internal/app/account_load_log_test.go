package app

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// TestNewRuntimeLogsAccountLoad 装配运行时载入账户之后写一行“账户载入完成 | 账户=<N> | 跳过=<M> | 耗时=<d>”：跳过数与
// “跳过无法载入的账户目录”的 WARN 行数相同，写在这些 WARN 行之后，在“运行时装配 | 1/3”与“运行时装配 | 2/3”之间；
// 不以“运行时装配”开头（tools/diag_build.sh 把“运行时装配 | 1/3”开头的行记为一次服务启动）
func TestNewRuntimeLogsAccountLoad(t *testing.T) {
	isolateDisableNotes(t)
	root := filepath.Join(t.TempDir(), "auth")
	writeEnableTestAccount(t, root, "load-a@example.com", true)
	writeEnableTestAccount(t, root, "load-b@example.com", true)
	broken := filepath.Join(root, "load-broken@example.com")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "account.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	lifecycle, stop := context.WithCancel(ctx)
	useTempCatalogCacheDir(t)
	_, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.pool.WaitBackground)
	defer func() {
		stop()
		if err := closeRuntime(); err != nil {
			t.Error(err)
		}
	}()

	messages := serviceLogMessages(requests)
	index := func(prefix string) []int {
		var found []int
		for position, message := range messages {
			if strings.HasPrefix(message, prefix) {
				found = append(found, position)
			}
		}
		return found
	}
	loaded, assembly1, assembly2, skipped := index("账户载入完成"), index("运行时装配 | 1/3"), index("运行时装配 | 2/3"), index("跳过无法载入的账户目录")
	if len(loaded) != 1 || len(assembly1) != 1 || len(assembly2) != 1 || len(skipped) != 1 {
		t.Fatalf("载入完成 %d 行、1/3 %d 行、2/3 %d 行、跳过 %d 行，期望各 1 行：%q", len(loaded), len(assembly1), len(assembly2), len(skipped), messages)
	}
	if !(assembly1[0] < skipped[0] && skipped[0] < loaded[0] && loaded[0] < assembly2[0]) {
		t.Fatalf("顺序应为 1/3、跳过、载入完成、2/3：%q", messages)
	}
	line := messages[loaded[0]]
	match := regexp.MustCompile(`^账户载入完成 \| 账户=2 \| 跳过=1 \| 耗时=(\S+)$`).FindStringSubmatch(line)
	if match == nil {
		t.Fatalf("载入完成行 = %q", line)
	}
	if elapsed, err := time.ParseDuration(match[1]); err != nil || elapsed < 0 || elapsed != elapsed.Round(time.Millisecond) {
		t.Fatalf("耗时 = %q（%v），应为按毫秒取整的时长", match[1], err)
	}
	if strings.HasPrefix(line, "运行时装配") {
		t.Fatalf("载入完成行不应以“运行时装配”开头：%q", line)
	}
}

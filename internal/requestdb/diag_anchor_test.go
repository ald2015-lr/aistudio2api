package requestdb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// diagFilterAnchor 为 tools/diag_truncation.sh 里只看带 long-/full- 请求的 sed 锚点（docs/anti-truncation.md 7.1）：这一行逐字不动、只出现一次，
// 新增的统计都写在它之后
const diagFilterAnchor = `rows = [r for r in rows if not any(k in (r["model"] or "").lower() for k in NON_TEXT)]`

// diagPrefixFilter 为照 7.1 的写法插在锚点之后的一行：只留 req_flags 带 long 或 full 的请求
const diagPrefixFilter = `rows = [r for r in rows if {"long", "full"} & set((r.get("req_flags") or "").split(","))]`

// TestDiagTruncationScriptFilterAnchor 照 docs/anti-truncation.md 7.1 的做法，在 sed 锚点那一行之后插一行按 req_flags 过滤的语句：锚点在脚本里
// 恰好一行，插进去之后的脚本照常运行，之后的各项统计只剩带 long-/full- 的请求（无前缀的那一组与“无前缀”的分桶都不见了）；不插时照旧都统计
func TestDiagTruncationScriptFilterAnchor(t *testing.T) {
	script := diagScript(t)
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	anchors := 0
	var filtered []string
	for _, line := range lines {
		filtered = append(filtered, line)
		if line == diagFilterAnchor {
			anchors++
			filtered = append(filtered, diagPrefixFilter)
		}
	}
	if anchors != 1 {
		t.Fatalf("tools/diag_truncation.sh 里与 sed 锚点逐字相同的行有 %d 行，期望恰好 1 行：%s", anchors, diagFilterAnchor)
	}
	copied := filepath.Join(t.TempDir(), "diag_truncation.sh")
	if err := os.WriteFile(copied, []byte(strings.Join(filtered, "\n")), 0o755); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	store := openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	yes := true
	at := time.Now().Add(-time.Hour)
	for index, item := range []struct{ id, model, flags string }{
		{"long-open", "chat-test-model", "long,no_tools"},
		{"full-open", "chat-test-model", "full,no_tools"},
		{"plain-open", "chat-test-model", "no_tools"},
		{"plain-only", "plain-model", "no_tools"},
	} {
		store.Record(Row{ID: "req-anchor-" + item.id, Time: at.Add(time.Duration(index) * time.Second), Protocol: "openai-chat",
			Path: "/v1/chat/completions", Model: item.model, Account: "anchor-owner@example.com", Channel: "playground", Status: 200,
			State: "completed", Duration: time.Second, FirstEvent: 300 * time.Millisecond, ReplyTokens: 50, Stream: &yes, Delivered: &yes,
			FinishReason: "stop", Tail: "open", ReqFlags: item.flags})
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	output := runDiag(t, script, dir)
	if !strings.Contains(output, "\nchat-test-model [playground]  请求=3 ") || !strings.Contains(output, "\nplain-model [playground]  请求=1 ") ||
		!strings.Contains(output, "无前缀/open 1") {
		t.Fatalf("不插过滤时应统计全部请求：\n%s", output)
	}
	output = runDiag(t, copied, dir)
	if !strings.Contains(output, "\nchat-test-model [playground]  请求=2 ") || strings.Contains(output, "plain-model") ||
		strings.Contains(output, "无前缀") || !strings.Contains(output, "  结尾不完整（按前缀/形态）：full/open 1，long/open 1\n") ||
		!strings.Contains(output, "\n合计（带 long-/full- 的请求）：请求=2 ") {
		t.Fatalf("在锚点之后插按 req_flags 过滤的一行，之后的统计应只剩带 long-/full- 的请求：\n%s", output)
	}
	if strings.Contains(output, "anchor-owner@example.com") || strings.Contains(output, "req-anchor-") {
		t.Fatalf("诊断输出里不应出现账号或请求 ID：\n%s", output)
	}
}

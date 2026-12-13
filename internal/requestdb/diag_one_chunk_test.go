package requestdb

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDiagTruncationOneChunkFlag 诊断脚本遇到 recovery 的新标志 one_chunk（full- 的工具包裹因“发一段就停”降级，docs/anti-truncation.md 3.6.5、
// 3.17，at3c）不报错：标志不计入统计，结果与触发码照常（结果=recovered、原因=more），请求形态里有 wrap；输出里没有请求 ID 与账号
func TestDiagTruncationOneChunkFlag(t *testing.T) {
	script := diagScript(t)
	dir := t.TempDir()
	store := openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	yes := true
	store.Record(Row{ID: "req-one-chunk", Time: time.Now().Add(-time.Hour), Protocol: "openai-chat", Path: "/v1/chat/completions",
		Model: "chat-test-model", Account: "one-chunk-owner@example.com", Channel: "playground", Status: 200, State: "completed",
		Duration: time.Second, FirstEvent: 300 * time.Millisecond, ReplyTokens: 50, Stream: &yes, Delivered: &yes,
		FinishReason: "stop", Rounds: 2, Recovery: "recovered:more;wrap_degraded,one_chunk", Tail: "end", ReqFlags: "full,wrap,no_tools"})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output := runDiag(t, script, dir)
	for _, want := range []string{"正常 1", "结果=recovered 1", "原因=more 1", "wrap 1", "其中带 long-/full- 的请求：请求=1"} {
		if !strings.Contains(output, want) {
			t.Fatalf("统计缺少 %q：\n%s", want, output)
		}
	}
	for _, unwanted := range []string{"one_chunk", "wrap_degraded", "req-one-chunk", "one-chunk-owner@example.com", "Traceback"} {
		if strings.Contains(output, unwanted) {
			t.Fatalf("输出里不应出现 %q：\n%s", unwanted, output)
		}
	}
}

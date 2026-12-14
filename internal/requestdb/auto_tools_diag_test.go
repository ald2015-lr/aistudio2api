package requestdb

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDiagTruncationAutoTools 诊断脚本统计自动打开内置工具（docs/auto-tools.md 7.3）：按“模型 × 通道”另写一行“自动打开内置工具：提前打开 N（其中用上 M），
// 兜底打开 K（即兜底额外发送 K 次），想调没打开 J，因上游报错停用 E”，K 为 regen_* 标志个数之和（每个兜底打开的工具对应一次额外发送）；
// “要求联网但没开工具”一项不计带 auto_*、regen_* 的记录（网关已替请求打开过内置工具）；没有这些标志的库不写这一行；输出只有聚合数字
func TestDiagTruncationAutoTools(t *testing.T) {
	script := diagScript(t)
	at := time.Now().Add(-time.Hour)
	yes := true
	record := func(store *Store, id string, flags string, interrupts string) {
		store.Record(Row{ID: "req-auto-" + id, Time: at, Protocol: "openai-chat", Path: "/v1/chat/completions",
			Model: "chat-test-model", Account: "auto-owner@example.com", Channel: "playground", Status: 200, State: "completed",
			Duration: time.Second, FirstEvent: 300 * time.Millisecond, ReplyTokens: 50, Stream: &yes, Delivered: &yes,
			FinishReason: "stop", Tail: "end", ReqFlags: flags, Interrupts: interrupts})
	}
	checkPrivate := func(output string) {
		t.Helper()
		for _, secret := range []string{"req-auto-", "auto-owner@example.com"} {
			if strings.Contains(output, secret) {
				t.Fatalf("诊断输出里不应出现 %q：\n%s", secret, output)
			}
		}
	}

	dir := t.TempDir()
	store := openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	// 提前打开并用上；提前打开两种工具、都没用上
	record(store, "early-used", "no_tools,ask_search,auto_search,auto_used", "")
	record(store, "early-unused", "no_tools,auto_search,auto_code", "")
	// 兜底打开两种工具（即多发 2 次），打开的工具用上了
	record(store, "regen", "no_tools,ask_search,regen_search,regen_code,auto_used",
		"1.f=malformed_function_call,v0,t812;2.g=malformed_function_call,call:code_execution,v0,t640;3.g=stop,v120,t0")
	// 只有 regen_*、没有 auto_*（fallback 模式下兜底打开了工具、这次没用上）：同样不计“要求联网但没开工具”，单独测 regen_ 这一半排除条件
	record(store, "regen-only", "no_tools,ask_search,regen_search", "1.f=malformed_function_call,v0,t812;2.g=stop,v80,t0")
	// 模型想调但没打开（客户端已收到内容等）：仍算“要求联网但没开工具”
	record(store, "want", "no_tools,ask_search,want_search", "1.f=malformed_function_call,d,v40,t812")
	// 提前打开后上游报错，本请求停用
	record(store, "off", "no_tools,ask_search,auto_search,auto_off", "1.f=unexpected_tool_call,v0,t0")
	// 没有任何自动工具标志的普通记录
	record(store, "plain", "no_tools,ask_search", "1.f=unexpected_tool_call,v0,t812;2.g=stop,v80,t0")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output := runDiag(t, script, dir)
	checkPrivate(output)
	for _, want := range []string{
		"自动打开内置工具：提前打开 3（其中用上 1），兜底打开 3（即兜底额外发送 3 次），想调没打开 1，因上游报错停用 1",
		// 带 auto_*、regen_* 的 early-used、regen、regen-only、off 不计；want、plain 计入，两者都出现工具类中断
		"要求联网但没开工具 2（其中出现工具类中断 2）",
		"auto_search 3", "regen_search 2", "want_search 1", "auto_used 2", "auto_off 1",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("自动打开内置工具的统计缺少 %q：\n%s", want, output)
		}
	}

	// 没有自动工具标志的库（AUTO_BUILTIN_TOOLS=off 或旧记录）不写这一行，“要求联网但没开工具”照旧计数
	dir = t.TempDir()
	store = openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	record(store, "plain", "no_tools,ask_search", "1.f=unexpected_tool_call,v0,t812;2.g=stop,v80,t0")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output = runDiag(t, script, dir)
	checkPrivate(output)
	if strings.Contains(output, "自动打开内置工具") || !strings.Contains(output, "要求联网但没开工具 1（其中出现工具类中断 1）") {
		t.Fatalf("没有自动工具标志时不应写自动打开内置工具的统计：\n%s", output)
	}
}

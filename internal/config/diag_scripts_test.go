package config

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 诊断脚本（tools/*.sh）读运行日志与用量账本里的写法：写法改了而脚本没跟上时，脚本照样跑完、结论却是错的。这里拿合成的日志跑脚本本身核对

// diagScriptPath 返回诊断脚本的路径；没有 bash 或 python3 时跳过
func diagScriptPath(t *testing.T, name string) string {
	t.Helper()
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("没有 %s，跳过诊断脚本的测试", tool)
		}
	}
	path, err := filepath.Abs(filepath.Join("..", "..", "tools", name))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// TestDiagRegenSameInput tools/diag_regen.sh 按输入指纹认出“断开后用相同输入新发的请求”：最大输出一栏的“，已提高到 <N>”“，已封顶到 <N>”要到发送时才写、N 随账号的模型
// 上限变，不算输入变了；客户端给的值不同时仍是不同的输入
func TestDiagRegenSameInput(t *testing.T) {
	script := diagScriptPath(t, "diag_regen.sh")
	now := time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name          string
		first, second string
		same          bool
	}{
		{name: "没发送就断开，重发时提高", first: "8192", second: "8192，已提高到 60000", same: true},
		{name: "两次提高到的值不同", first: "8192，已提高到 32768", second: "8192，已提高到 60000", same: true},
		{name: "没发送就断开，重发时封顶", first: "100000", second: "100000，已封顶到 65536", same: true},
		{name: "都没给", first: "默认", second: "默认", same: true},
		{name: "客户端的值不同", first: "8192，已提高到 60000", second: "4096，已提高到 60000"},
		{name: "客户端的值不同，都封顶", first: "100000，已封顶到 65536", second: "200000，已封顶到 65536"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lines []string
			finished := func(at time.Time, id, state string, status int, duration time.Duration, maxOutput string) {
				request, err := json.Marshal(map[string]any{
					"id": id, "state": state, "model": "chat-test-model", "method": "POST", "path": "/v1/chat/completions", "status": status,
					"duration_ms": duration.Milliseconds(), "input_messages": 3, "input_text_chars": 1200,
					"parameters": map[string]string{"temperature": "默认", "seed": "默认", "max_output_tokens": maxOutput},
				})
				if err != nil {
					t.Fatal(err)
				}
				// 与正式日志的字段顺序相同：脚本先按行首的 time 判断这一行在不在窗口里
				lines = append(lines, fmt.Sprintf(`{"time":%q,"level":"INFO","msg":"请求结束","event":"request.finished","source":"alice@example.com","request":%s}`,
					at.Format(time.RFC3339), request))
			}
			finished(now.Add(-10*time.Minute), "req-1", "canceled", 499, 30*time.Second, test.first)
			finished(now.Add(-9*time.Minute), "req-2", "completed", 200, 40*time.Second, test.second)
			dir := t.TempDir()
			logFile := filepath.Join(dir, "run.log")
			if err := os.WriteFile(logFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("bash", script)
			command.Env = append(os.Environ(), "APP_DIR="+dir, "LOG_FILE="+logFile, "LEDGER_DB="+filepath.Join(dir, "none.db"),
				"DIAG_NOW="+now.Format(time.RFC3339), "OFFLINE=1", "MODEL=all", "NGINX_DIRS="+dir)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("诊断脚本失败：%v\n%s", err, output)
			}
			pair := strings.Contains(string(output), "相同输入的相邻请求对：1") && strings.Contains(string(output), "用相同输入新发请求")
			if pair != test.same || strings.Contains(string(output), "没有找到相同输入的相邻请求") == test.same {
				t.Fatalf("认出相同输入 = %v，期望 %v：\n%s", pair, test.same, output)
			}
		})
	}
}

// TestDiagTruncationLimit tools/diag_truncation.sh 从运行日志的最大输出一栏取实际采用的值（据此算“顶到上限”）：提高与封顶都取后面的值，客户端没给时无法判断
func TestDiagTruncationLimit(t *testing.T) {
	// 只取脚本里的 limit_of 来跑，不读日志与账本
	const program = `
import re, sys
source = open(sys.argv[1], encoding="utf-8").read()
exec(source[source.index("def limit_of("):source.index('for path in (LOG + ".1", LOG)')])
for line in sys.stdin:
    print(limit_of(line.rstrip("\n")))
`
	tests := []struct{ text, want string }{
		{"65536", "65536"}, {"300，已提高到 60000", "60000"}, {"100000，已封顶到 65536", "65536"}, {"0，已提高到 8192", "8192"}, {"默认", "0"}, {"", "0"},
	}
	var input, want strings.Builder
	for _, test := range tests {
		input.WriteString(test.text + "\n")
		want.WriteString(test.want + "\n")
	}
	command := exec.Command("python3", "-I", "-c", program, diagScriptPath(t, "diag_truncation.sh"))
	command.Stdin = strings.NewReader(input.String())
	output, err := command.CombinedOutput()
	if err != nil || string(output) != want.String() {
		t.Fatalf("取出的上限 = %q（%v），期望 %q", output, err, want.String())
	}
}

// diagTruncationRow 为合成账本里的一条记录；maxOutput 为运行日志里最大输出一栏的写法，空为日志里查不到这个请求（已轮转掉）
type diagTruncationRow struct {
	// note 为这个请求在运行日志里的一行进度（request.progress），写在结束那一行之前
	name, state, finish, flags, recovery, maxOutput, note string
	reply, reasoning, tools                               int
}

// runDiagTruncation 用 rows 写一份合成的账本与运行日志，运行 tools/diag_truncation.sh，返回输出
func runDiagTruncation(t *testing.T, rows []diagTruncationRow) string {
	t.Helper()
	script := diagScriptPath(t, "diag_truncation.sh")
	if err := exec.Command("python3", "-I", "-c", "import sqlite3").Run(); err != nil {
		t.Skip("python3 没有 sqlite3 模块，跳过诊断脚本的测试")
	}
	const schema = `
import json, sqlite3, sys
con = sqlite3.connect("runtime/requests.db")
con.execute("CREATE TABLE requests (id TEXT, time INTEGER, model TEXT, channel TEXT, protocol TEXT, path TEXT, status INTEGER, state TEXT,"
            " first_event_ms INTEGER, reply_tokens INTEGER, reasoning_tokens INTEGER, tool_calls INTEGER, error TEXT, finish_reason TEXT, rounds INTEGER,"
            " recovery TEXT, tail TEXT, stream INTEGER, delivered INTEGER, out_bytes INTEGER, req_flags TEXT, interrupts TEXT, tail_kind TEXT)")
for r in json.load(sys.stdin):
    con.execute("INSERT INTO requests VALUES (?, ?, 'chat-test-model', 'playground', 'openai-chat', '/v1/chat/completions', 200, ?, 1000, ?, ?, ?, '',"
                " ?, 1, ?, 'end', 1, 1, 0, ?, '', 'end')",
                (r["id"], r["time"], r["state"], r["reply"], r["reasoning"], r["tools"], r["finish"], r["recovery"], r["flags"]))
con.commit()
`
	dir := t.TempDir()
	for _, name := range []string{"runtime", "logs"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	var records []map[string]any
	var lines []string
	for index, row := range rows {
		id := fmt.Sprintf("req-%d", index)
		records = append(records, map[string]any{
			"id": id, "time": now.Add(-time.Hour).UnixMilli(), "state": row.state, "reply": row.reply, "reasoning": row.reasoning, "tools": row.tools,
			"finish": row.finish, "recovery": row.recovery, "flags": row.flags,
		})
		if row.note != "" {
			line, err := json.Marshal(map[string]any{"event": "request.progress", "msg": row.note, "request": map[string]any{"id": id}})
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(line))
		}
		if row.maxOutput != "" {
			line, err := json.Marshal(map[string]any{"event": "request.finished", "request": map[string]any{
				"id": id, "finish_reason": row.finish, "parameters": map[string]string{"max_output_tokens": row.maxOutput},
			}})
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(line))
		}
	}
	input, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "aistudio2api.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	create := exec.Command("python3", "-I", "-c", schema)
	create.Dir, create.Stdin = dir, strings.NewReader(string(input))
	if output, err := create.CombinedOutput(); err != nil {
		t.Fatalf("写合成账本：%v\n%s", err, output)
	}
	command := exec.Command("bash", script)
	command.Env = append(os.Environ(), "APP_DIR="+dir, "HOURS=24", "DIAG_NOW="+now.Format(time.RFC3339))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("运行 diag_truncation.sh：%v\n%s", err, output)
	}
	return string(output)
}

// TestDiagTruncationClientLimit tools/diag_truncation.sh 不把写满客户端上限、没有正文的回复算成疑似没写完：不带前缀的请求思考把客户端给的最大输出用完是
// 按设计如实返回；带 long-、full- 的，以及上限不是客户端给的（没给、被 MIN_OUTPUT_TOKENS 提高、被封顶）照旧算疑似；交出过函数调用的不叫“只有思考”
func TestDiagTruncationClientLimit(t *testing.T) {
	const (
		client  = "上限:写到客户端给的上限(没有正文,按设计如实length)"
		calls   = "上限:写到长度上限(只有函数调用,按设计如实length)"
		suspect = "疑似:达到上限(只有思考)"
		partial = "疑似:救援未救回(保留内容按length)"
	)
	limited := diagTruncationRow{state: "limited", finish: "max_tokens", maxOutput: "16", reasoning: 13}
	with := func(name string, change func(*diagTruncationRow)) diagTruncationRow {
		row := limited
		row.name = name
		change(&row)
		return row
	}
	for _, test := range []struct {
		row  diagTruncationRow
		want string
	}{
		{with("只有思考", func(*diagTruncationRow) {}), client},
		{with("什么都没有", func(row *diagTruncationRow) { row.reasoning = 0 }), client},
		{with("带其他形态标志", func(row *diagTruncationRow) { row.flags = "functions,no_tools" }), client},
		{with("日志已轮转", func(row *diagTruncationRow) { row.maxOutput = "" }), client},
		{with("有函数调用", func(row *diagTruncationRow) { row.tools = 1 }), calls},
		{with("long-有函数调用", func(row *diagTruncationRow) { row.tools, row.flags = 1, "long,functions" }), calls},
		{with("没给上限", func(row *diagTruncationRow) { row.maxOutput = "默认" }), suspect},
		{with("给0等于没给", func(row *diagTruncationRow) { row.maxOutput = "0" }), suspect},
		{with("被下限提高", func(row *diagTruncationRow) { row.maxOutput = "16，已提高到 60000" }), suspect},
		{with("被封顶", func(row *diagTruncationRow) { row.maxOutput = "100000，已封顶到 65536" }), suspect},
		{with("截到模型单轮上限", func(row *diagTruncationRow) {
			row.maxOutput, row.reasoning = "100000", 65536
			row.note = "客户端最大输出 100000 超过模型单轮上限 65536，按 65536 发送（官网分段只在 Playground、能力码 91 的模型上进行）"
		}), suspect},
		{with("截断的一行不是这次的值", func(row *diagTruncationRow) {
			row.note = "客户端最大输出 100000 超过模型单轮上限 65536，按 65536 发送（官网分段只在 Playground、能力码 91 的模型上进行）"
		}), client},
		{with("long-", func(row *diagTruncationRow) { row.flags = "long,no_tools" }), suspect},
		{with("full-", func(row *diagTruncationRow) { row.flags = "no_tools,full" }), suspect},
		{with("long-没救回", func(row *diagTruncationRow) { row.flags, row.recovery = "long", "partial:interrupted" }), partial},
	} {
		t.Run(test.row.name, func(t *testing.T) {
			output := runDiagTruncation(t, []diagTruncationRow{test.row})
			rate := "请求=1  疑似没写完=0（0.0%）"
			if strings.HasPrefix(test.want, "疑似") {
				rate = "请求=1  疑似没写完=1（100.0%）"
			}
			if !strings.Contains(output, rate+"\n  "+test.want+" 1\n") {
				t.Fatalf("输出里没有 %q 与 %q：\n%s", rate, test.want, output)
			}
		})
	}
}

// TestDiagTruncationCapped tools/diag_truncation.sh 的“顶到上限 95% 以上”：不带前缀的按正文加思考与上限比；带 long-、full- 的用量含不计入总上限的白耗部分，
// 只在确实以写到长度上限结束时才算
func TestDiagTruncationCapped(t *testing.T) {
	const raised = "16，已提高到 65536"
	for _, test := range []struct {
		row  diagTruncationRow
		want int
	}{
		{diagTruncationRow{name: "long-白耗之后正常写完", state: "completed", finish: "stop", flags: "long", recovery: "rescued:stream", maxOutput: raised, reply: 1000, reasoning: 64000}, 0},
		{diagTruncationRow{name: "full-白耗之后正常写完", state: "completed", finish: "stop", flags: "full,wrap", maxOutput: raised, reply: 9000, reasoning: 70000}, 0},
		{diagTruncationRow{name: "long-没救回", state: "limited", finish: "max_tokens", flags: "long", recovery: "partial:interrupted", maxOutput: raised, reply: 1000, reasoning: 64000}, 0},
		{diagTruncationRow{name: "long-写满", state: "limited", finish: "max_tokens", flags: "long", recovery: "extended:extend", maxOutput: raised, reply: 65000, reasoning: 536}, 1},
		{diagTruncationRow{name: "full-救回之后写满", state: "limited", finish: "max_tokens", flags: "functions,full", recovery: "recovered:interrupted", maxOutput: "65536", reply: 65536}, 1},
		{diagTruncationRow{name: "long-以长度结束而用量不到", state: "limited", finish: "max_tokens", flags: "long", maxOutput: raised, reply: 32768}, 0},
		{diagTruncationRow{name: "不带前缀接近上限时写完", state: "completed", finish: "stop", maxOutput: "1000", reply: 960}, 1},
		{diagTruncationRow{name: "截到模型单轮上限后写满", state: "limited", finish: "max_tokens", maxOutput: "100000", reply: 60000, reasoning: 5536,
			note: "客户端最大输出 100000 超过模型单轮上限 65536，按 65536 发送（官网分段只在 Playground、能力码 91 的模型上进行）"}, 1},
		{diagTruncationRow{name: "不带前缀离上限还远", state: "completed", finish: "stop", maxOutput: "1000", reply: 940}, 0},
	} {
		t.Run(test.row.name, func(t *testing.T) {
			if output, want := runDiagTruncation(t, []diagTruncationRow{test.row}), fmt.Sprintf("顶到上限 95%% 以上=%d（上限无法判断的 0 个）", test.want); !strings.Contains(output, want) {
				t.Fatalf("输出里没有 %q：\n%s", want, output)
			}
		})
	}
}

// TestDiagSlowLimit tools/diag_slow.sh 的截断分析不把 long-、full- 请求写满总上限归到客户端：最大输出一栏只有一个数的才是客户端给的上限，“默认”“已提高到”“已封顶到”的
// 由模型或本服务的设置决定；一栏是一个数、另有一行说明截到了模型单轮上限的，是模型的上限
func TestDiagSlowLimit(t *testing.T) {
	// 只取脚本里分析日志的一段 Python 来跑，不看系统状态
	source, err := os.ReadFile(diagScriptPath(t, "diag_slow.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, program, found := strings.Cut(string(source), "analyze.py\" <<'PY'\n")
	program, _, closed := strings.Cut(program, "\nPY\n")
	if !found || !closed {
		t.Fatal("diag_slow.sh 里没有找到 analyze.py 一段")
	}
	type row struct{ maxOutput, note string }
	const cut = "客户端最大输出 100000 超过模型单轮上限 65536，按 65536 发送（官网分段只在 Playground、能力码 91 的模型上进行）"
	for _, test := range []struct {
		name string
		rows []row
		want []string
	}{
		{name: "都是客户端的值", rows: []row{{maxOutput: "16"}, {maxOutput: "16"}}, want: []string{
			"客户端 2 个，模型或本服务的上限 0 个：写到长度上限：常见设置 16（2 次）；", "合计：官方 0%，客户端 100%，本服务/网络 0%\n"}},
		{name: "带前缀与没给", rows: []row{{maxOutput: "16"}, {maxOutput: "16，已提高到 65536"}, {maxOutput: "100000，已封顶到 65536"}, {maxOutput: "默认"}}, want: []string{
			"客户端 1 个，模型或本服务的上限 3 个：", "16，已提高到 65536（1 次）", "固定为 LONG_OUTPUT_MAX_TOKENS，客户端调大不起作用",
			"合计：官方 0%，客户端 25%，本服务/网络 0%，模型或本服务的输出上限 75%\n",
		}},
		{name: "截到模型单轮上限", rows: []row{{maxOutput: "16"}, {maxOutput: "100000", note: cut}}, want: []string{
			"客户端 1 个，模型或本服务的上限 1 个：", "合计：官方 0%，客户端 50%，本服务/网络 0%，模型或本服务的输出上限 50%\n",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var log strings.Builder
			encoder := json.NewEncoder(&log)
			write := func(event, message, id string, request map[string]any) {
				request["id"] = id
				if err := encoder.Encode(map[string]any{"time": "2026-12-20T08:00:00Z", "level": "INFO", "msg": message, "event": event, "request": request}); err != nil {
					t.Fatal(err)
				}
			}
			for index, row := range test.rows {
				id := fmt.Sprintf("req-%d", index)
				write("request.started", "", id, map[string]any{"model": "chat-test-model"})
				if row.note != "" {
					write("request.progress", row.note, id, map[string]any{})
				}
				write("request.finished", "", id, map[string]any{
					"model": "chat-test-model", "state": "limited", "finish_reason": "max_tokens", "first_event_ms": 1000, "duration_ms": 2000,
					"parameters": map[string]string{"max_output_tokens": row.maxOutput}, "usage": map[string]int{"reasoning_tokens": 13},
				})
			}
			command := exec.Command("python3", "-I", "-c", program)
			command.Stdin = strings.NewReader(log.String())
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("运行日志分析：%v\n%s", err, output)
			}
			for _, want := range test.want {
				if !strings.Contains(string(output), want) {
					t.Fatalf("输出里没有 %q：\n%s", want, output)
				}
			}
			if strings.Contains(string(output), "客户端设置的最大输出长度不够") {
				t.Fatalf("不应断言客户端的设置不够：\n%s", output)
			}
		})
	}
}

// TestDiag403GeminiMaxOutput tools/diag_403.sh 从账本正文读出的最大输出与服务写进运行日志的相同：generationConfig 里 camelCase 与 snake_case 键名都认（camelCase
// 为准，null 算没写），再看 generation_config；读成“默认”会把一条很短的真实请求判成渠道测试
func TestDiag403GeminiMaxOutput(t *testing.T) {
	// 只取脚本里解析正文的那一段函数来跑，不读日志与账本
	const program = `
import json, re, sys
source = open(sys.argv[1], encoding="utf-8").read()
exec(source[source.index("SYSTEM_REMINDER_CHARS = "):source.index("def shape_counts(")])
for line in sys.stdin:
    print(body_shape("gemini", json.loads(line))["tokens"])
`
	script := diagScriptPath(t, "diag_403.sh")
	tests := []struct{ config, want string }{
		{`"generationConfig":{"maxOutputTokens":4096}`, "4096"},
		{`"generationConfig":{"max_output_tokens":4096}`, "4096"},
		{`"generationConfig":{"maxOutputTokens":4096,"max_output_tokens":1}`, "4096"},
		{`"generationConfig":{"maxOutputTokens":null,"max_output_tokens":4096}`, "4096"},
		{`"generation_config":{"max_output_tokens":4096}`, "4096"},
		{`"generation_config":{"maxOutputTokens":4096,"max_output_tokens":1}`, "4096"},
		{`"generationConfig":{"max_output_tokens":4096},"generation_config":{"maxOutputTokens":1}`, "4096"},
		{`"generationConfig":{"topP":0.5},"generation_config":{"max_output_tokens":4096}`, "4096"},
		{`"generationConfig":{"topP":0.5}`, "默认"},
		{`"temperature":1`, "默认"},
	}
	var input, want strings.Builder
	for _, test := range tests {
		input.WriteString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],` + test.config + "}\n")
		want.WriteString(test.want + "\n")
	}
	command := exec.Command("python3", "-I", "-c", program, script)
	command.Stdin = strings.NewReader(input.String())
	output, err := command.CombinedOutput()
	if err != nil || string(output) != want.String() {
		t.Fatalf("最大输出 = %q（%v），期望 %q", output, err, want.String())
	}
}

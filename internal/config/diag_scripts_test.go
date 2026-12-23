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

// TestDiagRegenSameInput tools/diag_regen.sh 按输入指纹认出“断开后用相同输入新发的请求”：最大输出一栏的“，已提高到 <N>”要到发送时才写、N 随账号的模型上限变，
// 不算输入变了；客户端给的值不同时仍是不同的输入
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
		{name: "都没给", first: "默认", second: "默认", same: true},
		{name: "客户端的值不同", first: "8192，已提高到 60000", second: "4096，已提高到 60000"},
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

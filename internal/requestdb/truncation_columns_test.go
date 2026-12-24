package requestdb

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 抗截断观测的 10 列（docs/anti-truncation.md 3.17）：迁移、写入与 tools/diag_truncation.sh 在旧库、新库、混合库上的统计

// preTruncationSchema 是加入抗截断观测列之前（有号池列）的账本结构
func preTruncationSchema() string {
	return strings.Replace(schema, truncationColumnsDDL(), "", 1)
}

// writePreTruncationLedger 按加列之前的结构写一个账本，rows 为 (id, 状态, 首事件毫秒, 错误) 的旧记录，时间都在 at
func writePreTruncationLedger(t *testing.T, path string, at time.Time, rows [][4]any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(preTruncationSchema()); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO requests (id, time, protocol, path, model, account, channel, status, state, duration_ms,
 first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens, tool_calls, error, attempts, served_model,
 downgrade, reply_hash, duplicate, pool) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			row[0], at.UnixMilli(), "openai-chat", "/v1/chat/completions", "chat-test-model", "legacy-owner@example.com", "playground",
			500, row[1], 1000, row[2], 0, 10, 0, 0, 10, 0, row[3], "[]", "", "", "", false, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// truncationValues 读一条记录的 10 列
func truncationValues(t *testing.T, db *sql.DB, id string) []any {
	t.Helper()
	values := make([]any, len(truncationColumns))
	pointers := make([]any, len(values))
	names := make([]string, len(truncationColumns))
	for index, column := range truncationColumns {
		pointers[index], names[index] = &values[index], column.name
	}
	if err := db.QueryRow(`SELECT `+strings.Join(names, ", ")+` FROM requests WHERE id = ?`, id).Scan(pointers...); err != nil {
		t.Fatal(err)
	}
	for index, value := range values {
		if raw, ok := value.([]byte); ok {
			values[index] = string(raw)
		}
	}
	return values
}

// TestLedgerTruncationColumns 旧账本打开后自动追加 10 列（旧记录 stream、delivered 为 -1，rounds 为 1，其余为空或 0），再次打开不再迁移；
// 新记录按 Row 写入，Stream、Delivered 为 nil 时写 -1，Rounds 小于 1 时写 1；新建的账本与迁移后的账本默认值相同
func TestLedgerTruncationColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.db")
	at := time.Now().Add(-2 * time.Hour)
	writePreTruncationLedger(t, path, at, [][4]any{{"legacy", "completed", 100, ""}})
	logs := &loggedStore{}
	store := logs.open(t, path)
	if !logs.contains("请求账本已加入抗截断观测列 | 列=finish_reason,rounds,recovery,tail,stream,delivered,out_bytes,req_flags,interrupts,tail_kind") {
		t.Fatalf("旧账本打开时应加列并记录日志：%v", logs.messages)
	}
	yes, no := true, false
	store.Record(Row{ID: "full", Time: at.Add(time.Minute), Protocol: "openai-chat", Model: "chat-test-model", State: "limited",
		FinishReason: "max_tokens", Rounds: 3, Recovery: "extended:extend,extend", Tail: "open", Stream: &yes, Delivered: &no,
		OutBytes: 2310, ReqFlags: "long,no_tools", Interrupts: "1.f=max_tokens,d,v12,t0;2.e=conn_reset,d,v9,t0", TailKind: "colon"})
	store.Record(Row{ID: "plain", Time: at.Add(2 * time.Minute), Protocol: "images", Model: "image-model", State: "completed"})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	logs = &loggedStore{}
	store = logs.open(t, path)
	if logs.contains("抗截断观测列") {
		t.Fatal("再次打开不应再迁移")
	}
	for id, want := range map[string][]any{
		"legacy": {"", int64(1), "", "", int64(-1), int64(-1), int64(0), "", "", ""},
		"full": {"max_tokens", int64(3), "extended:extend,extend", "open", int64(1), int64(0), int64(2310), "long,no_tools",
			"1.f=max_tokens,d,v12,t0;2.e=conn_reset,d,v9,t0", "colon"},
		"plain": {"", int64(1), "", "", int64(-1), int64(-1), int64(0), "", "", ""},
	} {
		if got := truncationValues(t, store.db, id); !equalValues(got, want) {
			t.Errorf("%s：10 列 = %#v，期望 %#v", id, got, want)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// 新建账本的列定义与迁移追加的相同（默认值一致）
	fresh := openTestStore(t, filepath.Join(t.TempDir(), "fresh.db"))
	defer fresh.Close()
	migrated := openTestStore(t, path)
	defer migrated.Close()
	if got, want := columnDefaults(t, fresh.db), columnDefaults(t, migrated.db); got != want {
		t.Fatalf("新建账本的列 %s，迁移后的列 %s，期望相同", got, want)
	}
}

// nineColumnFields 是加 tail_kind 之前（抗截断观测 9 列）的程序写入原始记录时写明的列，按那时的 requestFields
const nineColumnFields = `id, time, protocol, path, model, account, channel, status, state,
 duration_ms, first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens, tool_calls,
 error, attempts, served_model, downgrade, reply_hash, duplicate, pool,
 finish_reason, rounds, recovery, tail, stream, delivered, out_bytes, req_flags, interrupts`

// TestLedgerTailKindColumn 已有 9 列（加 tail_kind 之前）的账本打开时只补 tail_kind 一列（日志 列=tail_kind），旧记录为空串；新程序按 Row
// 写入 TailKind；回滚到旧程序时它的 INSERT 写明了 33 列，在加过列的账本上照常写入、tail_kind 取默认的空串（迁移只加列，回滚安全）；
// 新建账本的列定义与迁移追加的相同
func TestLedgerTailKindColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.db")
	at := time.Now().Add(-2 * time.Hour)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	nine := strings.Replace(schema, ", tail_kind TEXT NOT NULL DEFAULT ''", "", 1)
	if nine == schema {
		t.Fatal("建表语句里没有 tail_kind 列")
	}
	if _, err := db.Exec(nine); err != nil {
		t.Fatal(err)
	}
	insertOld := func(db *sql.DB, id string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO requests (`+nineColumnFields+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, at.UnixMilli(), "openai-chat", "/v1/chat/completions", "chat-test-model", "owner@example.com", "playground", 200, "completed",
			1000, 100, 0, 10, 0, 5, 15, 0, "", "[]", "", "", "", false, "", "stop", 1, "", "open", 1, 1, 12, "long", ""); err != nil {
			t.Fatal(err)
		}
	}
	insertOld(db, "before")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	logs := &loggedStore{}
	store := logs.open(t, path)
	if !logs.contains("请求账本已加入抗截断观测列 | 列=tail_kind") || logs.contains("列=finish_reason") {
		t.Fatalf("只有 9 列的账本应只补 tail_kind：%v", logs.messages)
	}
	store.Record(Row{ID: "after", Time: at.Add(time.Minute), Protocol: "openai-chat", Model: "chat-test-model", State: "completed",
		FinishReason: "stop", Tail: "open", TailKind: "list"})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// 回滚：旧程序的 INSERT 写明列名，加过列的账本照常写入
	db, err = sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	insertOld(db, "rollback")
	for id, want := range map[string]string{"before": "", "after": "list", "rollback": ""} {
		var kind, tail string
		if err := db.QueryRow(`SELECT tail_kind, tail FROM requests WHERE id = ?`, id).Scan(&kind, &tail); err != nil {
			t.Fatal(err)
		}
		if kind != want || tail != "open" {
			t.Errorf("%s：tail_kind = %q、tail = %q，期望 %q、open", id, kind, tail, want)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fresh := openTestStore(t, filepath.Join(t.TempDir(), "fresh.db"))
	defer fresh.Close()
	migrated := openTestStore(t, path)
	defer migrated.Close()
	if got, want := columnDefaults(t, fresh.db), columnDefaults(t, migrated.db); got != want || !strings.Contains(got, "tail_kind TEXT ''") {
		t.Fatalf("新建账本的列 %s，迁移后的列 %s，期望相同且有 tail_kind TEXT ''", got, want)
	}
}

func equalValues(got []any, want []any) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

// columnDefaults 返回 10 列的类型、非空与默认值
func columnDefaults(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT name, type, "notnull", dflt_value FROM pragma_table_info('requests')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	wanted := map[string]bool{}
	for _, column := range truncationColumns {
		wanted[column.name] = true
	}
	var parts []string
	for rows.Next() {
		var name, kind string
		var notNull int
		var value sql.NullString
		if err := rows.Scan(&name, &kind, &notNull, &value); err != nil {
			t.Fatal(err)
		}
		if wanted[name] {
			parts = append(parts, name+" "+kind+" "+value.String)
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// diagScript 返回 tools/diag_truncation.sh 的路径；没有 bash 或 python3（含 sqlite3 模块）时跳过
func diagScript(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("没有 %s，跳过诊断脚本的测试", name)
		}
	}
	if err := exec.Command("python3", "-I", "-c", "import sqlite3").Run(); err != nil {
		t.Skip("python3 没有 sqlite3 模块，跳过诊断脚本的测试")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "tools", "diag_truncation.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return script
}

// runDiag 在程序目录 dir 上运行诊断脚本，返回输出；env 为另加的环境变量（如 DIAG_NOW，同名时后者为准）；运行前后程序目录的文件清单与校验和
// 必须相同（-shm 除外）
func runDiag(t *testing.T, script string, dir string, env ...string) string {
	t.Helper()
	before := treeDigest(t, dir)
	command := exec.Command("bash", script)
	command.Env = append(append(os.Environ(), "APP_DIR="+dir, "HOURS=72", "DIAG_NOW="), env...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("诊断脚本失败：%v\n%s", err, output)
	}
	if after := treeDigest(t, dir); after != before {
		t.Fatalf("诊断脚本改动了程序目录：\n运行前 %s\n运行后 %s", before, after)
	}
	return string(output)
}

// treeDigest 返回目录下文件（-shm 除外）的路径与校验和
func treeDigest(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || strings.HasSuffix(path, "-shm") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		lines = append(lines, strings.TrimPrefix(path, dir)+" "+hex.EncodeToString(sum[:8]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, ", ")
}

// TestDiagTruncationScript 诊断脚本在没有新列的旧库、加列前后记录混在窗口里的库、只有新记录的库、只有 9 列（加 tail_kind 之前）的库上各跑一次：
// 不报错；旧库按旧口径统计；9 列的库照旧统计、不出 tail_kind 的两行；
// 混合库里旧记录（stream、delivered 为 -1）仍按旧口径、不算进“反复中断”；上游拦截已有正文时算疑似、还没输出时算如实；recovery 带 policy_frame 的与第 16a 行的各归自己的类别、
// 不算进“救援未救回”与结果=partial；输出里没有请求 ID、账号与错误原文。另用一个合成账本核对结尾不完整的交叉统计（docs/anti-truncation.md 7.1）：
// 每组的“结尾不完整（按前缀/形态）”“结尾不完整与救援记录”“其中 tail=open”三行、有 tail_kind 列时的“其中 tail=open 的细分”（加列之前
// 写入的记为“未记”）与“结尾形态 v1→v2”（只算 tail 或 tail_kind 是结构类的记录）两行，以及末尾的“合计（带 long-/full- 的请求）”一段逐项相符，
// DIAG_NOW 设在两批记录之间时窗口为 [DIAG_NOW - HOURS, DIAG_NOW)（起点含、终点不含，带时差的写法按 UTC 换算），不给时照旧统计到现在；
// DIAG_NOW 写错时退出并提示；没有新列的旧库不出这些行。最后用一个合成账本核对结尾核对（docs/anti-truncation.md 3.5.5）的几行：每组与合计的
// “结尾核对”（按触发码 tail_fence、tail_tag 数分号后的 tail_* 标志）、合计的比率、“范围内而没核对”（带前缀、按完成帧正常结束、tail_kind 是 fence、
// tag、tag_head 而 recovery 没有 tail_ 触发码；fence_tilde、无前缀，以及写到上限、救援未救回、失败、被拦截、取消的不算）与救援记录的 tail 一桶
func TestDiagTruncationScript(t *testing.T) {
	script := diagScript(t)
	at := time.Now().Add(-time.Hour)
	legacyRows := [][4]any{
		{"req-legacy-ok", "completed", 100, ""},
		{"req-legacy-cut", "failed", 300, "AI Studio GenerateContent 协议位置 $[0]: secret-error-text"},
	}
	secrets := []string{"req-legacy-ok", "req-legacy-cut", "req-new-", "legacy-owner@example.com", "new-owner@example.com",
		"secret-error-text", "lookup_secret"}
	checkPrivate := func(output string) {
		t.Helper()
		for _, secret := range secrets {
			if strings.Contains(output, secret) {
				t.Fatalf("诊断输出里不应出现 %q：\n%s", secret, output)
			}
		}
	}

	// 旧库：没有新列，按旧口径
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runtime", "requests.db")
	writePreTruncationLedger(t, path, at, legacyRows)
	output := runDiag(t, script, dir)
	checkPrivate(output)
	if !strings.Contains(output, "账本已有抗截断观测列：没有") || !strings.Contains(output, "疑似:首事件后失败(流式与否未知)") ||
		strings.Contains(output, "反复中断") || strings.Contains(output, "结尾不完整（") || strings.Contains(output, "合计（") ||
		strings.Contains(output, "的细分") || strings.Contains(output, "v1→v2") || !strings.Contains(output, "统计窗口：最近 72 小时") {
		t.Fatalf("旧库应按旧口径统计：\n%s", output)
	}

	// 混合库：打开时加列（旧记录为 -1），再写几条新记录
	store := openTestStore(t, path)
	yes, no := true, false
	newRow := func(id string, state string, delivered bool, extra func(*Row)) {
		row := Row{ID: "req-new-" + id, Time: at.Add(time.Minute), Protocol: "openai-chat", Path: "/v1/chat/completions",
			Model: "chat-test-model", Account: "new-owner@example.com", Channel: "playground", Status: 200, State: state,
			Duration: time.Second, FirstEvent: 300 * time.Millisecond, ReplyTokens: 50, Stream: &yes, Delivered: &no}
		if delivered {
			row.Delivered = &yes
		}
		if extra != nil {
			extra(&row)
		}
		store.Record(row)
	}
	newRow("cut", "failed", true, func(row *Row) {
		row.Status, row.Error, row.ReplyTokens = 500, "secret-error-text", 0
		row.Interrupts, row.ReqFlags = "1.f=unexpected_tool_call,v0,t812;2.g=malformed_function_call,call:lookup_secret,v0,t640", "no_tools,ask_search"
	})
	newRow("policy", "limited", true, func(row *Row) { row.FinishReason, row.Recovery = "max_tokens", "partial:policy_frame" })
	newRow("tmtc", "limited", true, func(row *Row) { row.FinishReason, row.Recovery = "max_tokens", "partial:too_many_tool_calls" })
	newRow("open", "completed", true, func(row *Row) { row.FinishReason, row.Tail, row.ReqFlags = "stop", "open", "long,no_tools" })
	// 上游拦截：已有正文时算抗截断能接着写的截断（疑似），还没输出时如实
	newRow("blocked-after", "blocked", true, func(row *Row) { row.FinishReason = "safety" })
	newRow("blocked-before", "blocked", false, func(row *Row) { row.FinishReason, row.ReplyTokens = "prohibited_content", 0 })
	// “要求联网但没开工具”与日志那一行、管理页标签同一口径（docs/auto-tools.md 4.6）：提前打开过工具（这里是 auto_url，含随后 auto_off）、
	// 兜底打开过搜索（regen_search）的不计；只兜底打开了代码执行（regen_code）、只有 auto_off 的照计
	for id, flags := range map[string]string{
		"auto-url-off": "no_tools,ask_search,auto_url,auto_off", "regen-search": "no_tools,ask_search,regen_search",
		"regen-code": "no_tools,ask_search,regen_code", "off-only": "no_tools,ask_search,auto_off",
	} {
		newRow(id, "completed", true, func(row *Row) {
			row.FinishReason, row.Tail = "stop", "end"
			row.Interrupts, row.ReqFlags = "1.f=unexpected_tool_call,v0,t0", flags
		})
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output = runDiag(t, script, dir)
	checkPrivate(output)
	for _, want := range []string{
		"账本已有抗截断观测列：finish_reason, rounds, recovery, tail, stream, delivered, out_bytes, req_flags, interrupts",
		"疑似:首事件后失败(流式与否未知) 1", "疑似:交出内容后失败(流式) 1", "如实:策略提示帧嫌疑(不救) 1",
		"疑似:不续写的未完成(too_many_tool_calls) 1", "疑似:正常结束但结尾不完整(tail=open) 1",
		"疑似:交出后被上游拦截(safety) 1", "如实:硬性拦截 1",
		"结果=如实(policy_frame) 1", "结果=不续写(too_many_tool_calls) 1",
		"反复中断（第 1 步之后的记录 10 个）", "要求联网但没开工具 3（其中出现工具类中断 3）",
		"自动打开内置工具：提前打开 1（其中用上 0），兜底打开 2（即兜底额外发送 2 次），想调没打开 0，因上游报错停用 2",
		"最常见的中断序列：unexpected_tool_call>malformed_function_call 1", "其中带 long-/full- 的请求：请求=1",
		"  结尾不完整（按前缀/形态）：long/open 1\n", "  结尾不完整与救援记录：open/无 1\n", "  其中 tail=open：有函数调用 0，没有 1\n",
		"  其中 tail=open 的细分：未记 1\n",
		"\n合计（带 long-/full- 的请求）：请求=1 疑似没写完=1（100.0%） 结尾不完整=1\n  long：请求=1 疑似没写完=1（100.0%） 结尾不完整=1\n",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("混合库的统计缺少 %q：\n%s", want, output)
		}
	}
	if strings.Contains(output, "救援未救回") || strings.Contains(output, "结果=partial") {
		t.Fatalf("policy_frame 与第 16a 行不应算进救援未救回：\n%s", output)
	}

	// 只有新记录的库
	dir = t.TempDir()
	store = openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	newRow("only", "completed", true, func(row *Row) { row.FinishReason, row.Tail = "stop", "end" })
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output = runDiag(t, script, dir)
	checkPrivate(output)
	if !strings.Contains(output, "正常 1") || !strings.Contains(output, "反复中断（第 1 步之后的记录 1 个）：中断 0 次 1") ||
		strings.Contains(output, "结尾不完整（") || strings.Contains(output, "合计（") {
		t.Fatalf("新库应按新口径统计：\n%s", output)
	}

	// 只有 9 列（加 tail_kind 之前）的账本：照旧统计，不出 tail_kind 的两行
	dir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	nine, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "runtime", "requests.db")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nine.Exec(strings.Replace(schema, ", tail_kind TEXT NOT NULL DEFAULT ''", "", 1)); err != nil {
		t.Fatal(err)
	}
	for index, tail := range []string{"open", "fence"} {
		if _, err := nine.Exec(`INSERT INTO requests (`+nineColumnFields+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"req-new-nine-"+tail, at.UnixMilli(), "openai-chat", "/v1/chat/completions", "chat-test-model", "new-owner@example.com",
			"playground", 200, "completed", 1000, 100, 0, 10, 0, 5, 15, 0, "", "[]", "", "", "", false, "", "stop", 1, "", tail, 1, 1,
			12+index, "long,no_tools", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := nine.Close(); err != nil {
		t.Fatal(err)
	}
	output = runDiag(t, script, dir)
	checkPrivate(output)
	if !strings.Contains(output, "账本已有抗截断观测列：finish_reason, rounds, recovery, tail, stream, delivered, out_bytes, req_flags, interrupts\n") ||
		!strings.Contains(output, "  结尾不完整（按前缀/形态）：long/fence 1，long/open 1\n") ||
		!strings.Contains(output, "  其中 tail=open：有函数调用 0，没有 1\n") || strings.Contains(output, "的细分") || strings.Contains(output, "v1→v2") ||
		strings.Contains(output, "范围内而没核对") || strings.Contains(output, "结尾核对") {
		t.Fatalf("只有 9 列的账本应照旧统计、不出 tail_kind 的两行：\n%s", output)
	}

	// 合成账本：结尾不完整按前缀（用了包裹记 full+wrap，否则 full、long，都没有记无前缀）、救援记录（含 marker 记 marker，否则含 more 记 more，
	// 有别的触发码记其他，没有记无）与有无函数调用交叉统计；第一批在 DIAG_NOW 之前 1 小时，第二批在之后 1 小时，另有两条正好落在窗口起点与终点上
	dir = t.TempDir()
	store = openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	end := time.Now().Add(-5 * time.Hour).Truncate(time.Second).UTC()
	shaped := func(id, flags, tail, recovery string, tools int, extra func(*Row)) {
		newRow(id, "completed", true, func(row *Row) {
			row.Time, row.FinishReason, row.ReqFlags, row.Tail, row.Recovery, row.ToolCalls = end.Add(-time.Hour), "stop", flags, tail, recovery, tools
			if extra != nil {
				extra(row)
			}
		})
	}
	// tail_kind（新口径）：tail=open 的按它细分（没有的记“未记”，见上面的混合库）；v1→v2 只算 tail 或 tail_kind 是结构类的，tail 为空写“空”
	kind := func(value string) func(*Row) { return func(row *Row) { row.TailKind = value } }
	shaped("long-open", "long,no_tools", "open", "", 0, kind("colon"))
	shaped("long-open-call", "functions,long", "open", "", 2, kind("call"))
	shaped("wrap-fence", "full,wrap,no_tools", "fence", "", 0, kind("fence"))
	shaped("full-fence-marker", "full,no_tools", "fence", "recovered:marker", 0, kind("end"))
	shaped("wrap-tag-more", "full,wrap,no_tools", "tag", "recovered:more;wrap_degraded", 0, kind("tag"))
	shaped("long-tag-both", "long,no_tools", "tag", "recovered:marker,more", 0, kind("list"))
	shaped("full-open-other", "full,no_tools", "open", "recovered:interrupted;seam_space", 0, kind("list"))
	shaped("plain-open", "no_tools", "open", "", 0, kind("fence")) // 无前缀：每组照计，不进合计
	shaped("long-end", "long,no_tools", "end", "", 0, kind("fence_tilde"))
	shaped("full-cut", "full,no_tools", "", "", 0, func(row *Row) {
		row.State, row.Status, row.ReplyTokens, row.FinishReason, row.TailKind = "failed", 500, 0, "", "tag"
	})
	shaped("build-wrap-fence", "full,wrap,no_tools", "fence", "", 0, func(row *Row) { row.Channel, row.TailKind = "build", "fence" })
	// tail 与 tail_kind 都不是结构类：不进 v1→v2
	shaped("edge-start", "long,no_tools", "end", "", 0, func(row *Row) { row.Model, row.Time, row.TailKind = "edge-model", end.Add(-72*time.Hour), "end" })
	shaped("edge-end", "no_tools", "end", "", 0, func(row *Row) { row.Model, row.Time = "late-model", end })
	shaped("late", "full,wrap,no_tools", "fence", "", 0, func(row *Row) { row.Model, row.Time = "late-model", end.Add(time.Hour) })
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// DIAG_NOW 用 +08:00 的写法：按 UTC 换算错了时，窗口起点与终点上的两条记录会落到错的一边
	output = runDiag(t, script, dir, "DIAG_NOW="+end.In(time.FixedZone("", 8*3600)).Format(time.RFC3339))
	checkPrivate(output)
	if want := "统计窗口：截至 " + end.Format("2006-01-02T15:04:05Z") + "（不含）的 72 小时；"; !strings.Contains(output, want) ||
		!strings.Contains(output, "\nedge-model [playground]  请求=1 ") || strings.Contains(output, "late-model") {
		t.Fatalf("DIAG_NOW 之前 72 小时（含起点、不含终点）之外的记录不应统计，窗口应写 %q：\n%s", want, output)
	}
	playground := diagSection(t, output, "chat-test-model [playground]  ")
	build := diagSection(t, output, "chat-test-model [build]  ")
	total := diagSection(t, output, "合计（带 long-/full- 的请求）：")
	edge := diagSection(t, output, "edge-model [playground]  ")
	for _, check := range []struct {
		name, section, label string
		want                 map[string]int
	}{
		{"每组", playground, "结尾不完整（按前缀/形态）", map[string]int{"long/open": 2, "full+wrap/fence": 1, "full/fence": 1, "full+wrap/tag": 1,
			"long/tag": 1, "full/open": 1, "无前缀/open": 1}},
		{"每组", playground, "结尾不完整与救援记录", map[string]int{"open/无": 3, "fence/无": 1, "fence/marker": 1, "tag/more": 1, "tag/marker": 1,
			"open/其他": 1}},
		{"每组", playground, "其中 tail=open", map[string]int{"有函数调用": 1, "没有": 3}},
		{"每组", playground, "其中 tail=open 的细分", map[string]int{"colon": 1, "call": 1, "list": 1, "fence": 1}},
		{"每组", playground, "结尾形态 v1→v2", map[string]int{"fence→fence": 1, "fence→end": 1, "tag→tag": 1, "tag→open:list": 1,
			"end→fence_tilde": 1, "open→fence": 1, "空→tag": 1}},
		{"另一个通道", build, "结尾不完整（按前缀/形态）", map[string]int{"full+wrap/fence": 1}},
		{"另一个通道", build, "结尾不完整与救援记录", map[string]int{"fence/无": 1}},
		{"另一个通道", build, "其中 tail=open", nil},
		{"另一个通道", build, "其中 tail=open 的细分", nil},
		{"另一个通道", build, "结尾形态 v1→v2", map[string]int{"fence→fence": 1}},
		{"窗口起点上的一组", edge, "结尾形态 v1→v2", nil},
		{"合计", total, "结尾不完整（按前缀/形态）", map[string]int{"long/open": 2, "full+wrap/fence": 2, "full/fence": 1, "full+wrap/tag": 1,
			"long/tag": 1, "full/open": 1}},
		{"合计", total, "结尾不完整与救援记录", map[string]int{"open/无": 2, "fence/无": 2, "fence/marker": 1, "tag/more": 1, "tag/marker": 1,
			"open/其他": 1}},
		{"合计", total, "其中 tail=open", map[string]int{"有函数调用": 1, "没有": 2}},
		{"合计", total, "其中 tail=open 的细分", map[string]int{"colon": 1, "call": 1, "list": 1}},
		{"合计", total, "结尾形态 v1→v2", map[string]int{"fence→fence": 2, "fence→end": 1, "tag→tag": 1, "tag→open:list": 1,
			"end→fence_tilde": 1, "空→tag": 1}},
		{"合计", total, "结尾不完整（按前缀/形态/救援记录）", map[string]int{"long/open/无": 2, "full+wrap/fence/无": 2, "full/fence/marker": 1,
			"full+wrap/tag/more": 1, "long/tag/marker": 1, "full/open/其他": 1}},
	} {
		if got := diagCounts(check.section, check.label); !maps.Equal(got, check.want) || (got == nil) != (check.want == nil) {
			t.Errorf("%s的“%s”一行 = %v，期望 %v：\n%s", check.name, check.label, got, check.want, check.section)
		}
	}
	for _, want := range []string{
		"合计（带 long-/full- 的请求）：请求=11 疑似没写完=9（81.8%） 结尾不完整=8\n",
		"  full+wrap：请求=3 疑似没写完=3（100.0%） 结尾不完整=3\n  full：请求=3 疑似没写完=3（100.0%） 结尾不完整=2\n" +
			"  long：请求=5 疑似没写完=3（60.0%） 结尾不完整=3\n",
	} {
		if !strings.Contains(total+"\n", want) {
			t.Errorf("合计一段缺少 %q：\n%s", want, total)
		}
	}
	if !strings.Contains(playground, "\n  结尾不完整（按前缀/形态）：long/open 2，") {
		t.Errorf("每组的结尾不完整应按个数从多到少排列：\n%s", playground)
	}

	// 不给 DIAG_NOW：照旧统计最近 72 小时（窗口起点上的那条已在 72 小时之外，终点上的与第二批都在窗口里）
	output = runDiag(t, script, dir)
	checkPrivate(output)
	total = diagSection(t, output, "合计（带 long-/full- 的请求）：")
	if !strings.Contains(output, "统计窗口：最近 72 小时；") || strings.Contains(output, "edge-model") ||
		!strings.Contains(output, "\nlate-model [playground]  请求=2 ") ||
		!strings.Contains(total, "合计（带 long-/full- 的请求）：请求=11 疑似没写完=10（90.9%） 结尾不完整=9\n  full+wrap：请求=4 疑似没写完=4（100.0%） 结尾不完整=4\n") {
		t.Fatalf("不给 DIAG_NOW 时应统计到现在：\n%s", output)
	}

	// DIAG_NOW 写错（没有时差、日期不存在）：退出码非零并提示写法，不出统计
	for _, wrong := range []string{"2026-12-20T00:00:00", "2026-02-30T00:00:00Z", "yesterday"} {
		command := exec.Command("bash", script)
		command.Env = append(os.Environ(), "APP_DIR="+dir, "HOURS=72", "DIAG_NOW="+wrong)
		raw, err := command.CombinedOutput()
		if err == nil || !strings.Contains(string(raw), "DIAG_NOW 必须是带 Z 或时差的 RFC 3339 时间") || strings.Contains(string(raw), "统计窗口") {
			t.Errorf("DIAG_NOW=%s 应退出并提示写法（%v）：\n%s", wrong, err, raw)
		}
	}

	// 结尾核对：带前缀的 12 次核对（tail_fence、tail_tag 各 6 次，结局标志的各种组合）、一次无前缀的核对（每组照计，不进合计），以及范围内而没核对的
	// 几种（带前缀、按完成帧正常结束而 tail_kind 是 fence、tag_head、tag 且 recovery 没有 tail_ 触发码的算；fence_tilde、无前缀与没有表示写完的不算）
	dir = t.TempDir()
	store = openTestStore(t, filepath.Join(dir, "runtime", "requests.db"))
	checked := func(id, flags, tail, tailKind, recovery string) {
		newRow(id, "completed", true, func(row *Row) {
			row.FinishReason, row.ReqFlags, row.Tail, row.TailKind, row.Recovery = "stop", flags, tail, tailKind, recovery
		})
	}
	checked("tc-a", "long,no_tools", "end", "end", "recovered:tail_fence;tail_closed")
	checked("tc-b", "long,no_tools", "end", "end", "recovered:tail_fence;tail_closed")
	checked("tc-c", "long,no_tools", "end", "end", "recovered:tail_tag;tail_closed,tail_failed")
	checked("tc-d", "full,wrap,no_tools", "fence", "fence", "recovered:tail_fence;tail_more,tail_short,tail_unclosed")
	checked("tc-e", "full,no_tools", "end", "end", "recovered:interrupted,tail_tag;seam_space,tail_more")
	checked("tc-f", "full,no_tools", "fence", "fence", "recovered:tail_fence;tail_merged,tail_kept,tail_failed,tail_unclosed")
	checked("tc-g", "long,no_tools", "end", "end", "recovered:tail_tag;tail_kept")
	checked("tc-h", "long,no_tools", "fence", "fence", "recovered:tail_fence;tail_dropped,tail_failed,tail_unclosed")
	checked("tc-i", "long,no_tools", "tag", "tag", "recovered:marker,tail_tag;tail_dropped,tail_failed,tail_unclosed")
	checked("tc-j", "full,wrap,no_tools", "fence", "fence", "recovered:tail_fence;tail_dropped,tail_failed,tail_unclosed")
	// 能力码 91 的模型：核对被拦截而按没写完结束时没有 tail_failed，同样算核对轮失败；补上闭合之后才被拦的算结构修好
	newRow("tc-k", "limited", true, func(row *Row) {
		row.FinishReason, row.ReqFlags, row.Tail, row.TailKind = "max_tokens", "long,no_tools", "tag", "tag"
		row.Recovery = "partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_kept,tail_unclosed"
	})
	checked("tc-l", "full,no_tools", "end", "end", "recovered:prohibited_content,tail_tag;tail_merged,tail_closed,check_failed")
	checked("tc-plain", "no_tools", "end", "end", "recovered:tail_fence;tail_closed")
	checked("tc-u1", "long,no_tools", "fence", "fence", "")
	checked("tc-u2", "full,wrap,no_tools", "tag", "tag_head", "")
	checked("tc-u3", "long,no_tools", "end", "fence_tilde", "")
	checked("tc-u4", "no_tools", "fence", "fence", "")
	checked("tc-u5", "long,no_tools", "tag", "tag", "recovered:interrupted")
	checked("tc-u6", "long,no_tools", "end", "fence", "") // v1 判 end、新口径判 fence：分类为“正常”，照样算
	// 没有表示写完的请求不在核对范围里：写到上限、救援未救回（partial:、failed:）、失败、交出后被拦截、取消，tail_kind 是结构类也不算
	unfinished := func(id, flags, state, tailKind, finish, recovery string) {
		newRow(id, state, true, func(row *Row) {
			row.FinishReason, row.ReqFlags, row.Tail, row.TailKind, row.Recovery = finish, flags, "fence", tailKind, recovery
			if state == "failed" {
				row.Status, row.Error = 500, "secret-error-text"
			}
		})
	}
	unfinished("tc-x1", "long,no_tools", "limited", "fence", "max_tokens", "")
	unfinished("tc-x2", "long,no_tools", "completed", "fence", "stop", "partial:more")
	unfinished("tc-x3", "full,no_tools", "failed", "tag", "", "")
	unfinished("tc-x4", "long,no_tools", "blocked", "fence", "safety", "")
	unfinished("tc-x5", "long,no_tools", "cancelled", "tag_head", "", "")
	unfinished("tc-x6", "full,wrap,no_tools", "completed", "fence", "stop", "failed:interrupted")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	output = runDiag(t, script, dir)
	checkPrivate(output)
	playground = diagSection(t, output, "chat-test-model [playground]  ")
	total = diagSection(t, output, "合计（带 long-/full- 的请求）：")
	for _, check := range []struct{ name, section, want string }{
		{"每组", playground, "\n  结尾核对：tail_fence 7（kept 1，closed 3，more 1，dropped 2；failed 3，unclosed 4，short 1，merged 1），" +
			"tail_tag 6（kept 2，closed 2，more 1，dropped 1；failed 2，unclosed 2，short 0，merged 1）\n"},
		{"每组", playground, "\n  范围内而没核对：long 3，full+wrap 1\n"},
		{"合计", total, "\n  结尾核对：tail_fence 6（kept 1，closed 2，more 1，dropped 2；failed 3，unclosed 4，short 1，merged 1），" +
			"tail_tag 6（kept 2，closed 2，more 1，dropped 1；failed 2，unclosed 2，short 0，merged 1）\n"},
		{"合计", total, "\n  范围内而没核对：long 3，full+wrap 1\n"},
		// 结构修好 =（closed 4 + more 2 − 同时 unclosed 的 more 1）= 5；核对轮失败为带 failed 的 5 次加上 kept 而结果为 partial 的一次（tc-k），模型确认原样
		// 完整只算其余的 kept（tc-g）
		{"合计", total, "\n  结尾核对的比率（12 次）：结构修好 5（41.7%），内容确实没写完 2（16.7%），模型确认原样完整 1（8.3%），" +
			"回复不合要求 3（25.0%），核对轮失败 6（50.0%）"},
	} {
		if !strings.Contains(check.section+"\n", check.want) {
			t.Errorf("%s缺少 %q：\n%s", check.name, check.want, check.section)
		}
	}
	if strings.Contains(playground, "结尾核对的比率") {
		t.Errorf("比率只在合计里打：\n%s", playground)
	}
	if got, want := diagCounts(playground, "结尾不完整与救援记录"), map[string]int{"fence/tail": 4, "fence/无": 2, "tag/marker": 1, "tag/无": 1,
		"tag/其他": 1}; !maps.Equal(got, want) {
		t.Errorf("救援记录含 tail_fence、tail_tag（没有 marker、more）的记 tail：%v，期望 %v\n%s", got, want, playground)
	}
}

// diagSection 返回诊断输出里以 header 开头的一行及其后缩进两格的各行
func diagSection(t *testing.T, output, header string) string {
	t.Helper()
	lines := strings.Split(output, "\n")
	for index, line := range lines {
		if !strings.HasPrefix(line, header) {
			continue
		}
		end := index + 1
		for end < len(lines) && strings.HasPrefix(lines[end], "  ") {
			end++
		}
		return strings.Join(lines[index:end], "\n")
	}
	t.Fatalf("诊断输出里没有以 %q 开头的一段：\n%s", header, output)
	return ""
}

// diagCounts 把 section 里“  label：项 个数，项 个数，…”一行拆成 项 → 个数；没有这一行时返回 nil
func diagCounts(section, label string) map[string]int {
	for _, line := range strings.Split(section, "\n") {
		rest, ok := strings.CutPrefix(line, "  "+label+"：")
		if !ok {
			continue
		}
		counts := map[string]int{}
		for _, item := range strings.Split(rest, "，") {
			space := strings.LastIndex(item, " ")
			if space < 0 {
				return map[string]int{"无法解析：" + item: -1}
			}
			value, err := strconv.Atoi(item[space+1:])
			if err != nil {
				return map[string]int{"无法解析：" + item: -1}
			}
			counts[item[:space]] += value
		}
		return counts
	}
	return nil
}

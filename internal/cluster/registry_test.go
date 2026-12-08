package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var tablesTestNow = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

// readTable 读出表文件的原文结构
func readTable[T any](t *testing.T, path string) T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

// sampleChange 返回一次典型的提交：两个账户（本机与节点）、两个端口与端口段
func sampleChange() TablesChange {
	return TablesChange{
		Accounts: map[string]*AccountRecord{
			"a@example.com": {Owner: OwnerLocal, Epoch: 1, State: AccountActive},
			"b@example.com": {Owner: "n1", Epoch: 4, State: AccountMoving, Group: "p10023", Updated: tablesTestNow.Add(-time.Minute)},
		},
		Ports: map[int]*PortRecord{
			10023: {Owner: "n1", Role: PortAssigned},
			10024: {Owner: OwnerLocal, Role: PortSpare, Excluded: tablesTestNow},
		},
		Segment: &PortSegment{Start: 10000, End: 10499},
	}
}

// TestTablesCommitAndReopen 空目录为空表；提交后分配版本加一、两个文件各带同一个版本（0600），Updated 为零时记为提交时刻；
// 重新打开读回同样的表；值为 nil 的删除
func TestTablesCommitAndReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "cluster")
	tables, notes, err := OpenTables(dir)
	if err != nil || len(notes) != 0 || tables.AssignVersion() != 0 || tables.Torn() || len(tables.Accounts()) != 0 {
		t.Fatalf("空表：%v %v", notes, err)
	}
	assertPerm(t, dir, 0o700)
	version, err := tables.Commit(sampleChange(), tablesTestNow)
	if err != nil || version != 1 || tables.AssignVersion() != 1 {
		t.Fatalf("提交：%d %v", version, err)
	}
	for _, name := range []string{"accounts.json", "ports.json"} {
		assertPerm(t, filepath.Join(dir, name), 0o600)
	}
	accounts := readTable[accountsTable](t, filepath.Join(dir, "accounts.json"))
	ports := readTable[portsTable](t, filepath.Join(dir, "ports.json"))
	if accounts.Version != 1 || accounts.AssignVersion != 1 || ports.Version != 1 || ports.AssignVersion != 1 ||
		ports.Segment == nil || *ports.Segment != (PortSegment{Start: 10000, End: 10499}) || len(ports.Ports) != 2 {
		t.Fatalf("文件：%+v %+v", accounts, ports)
	}
	if record, ok := tables.Account("a@example.com"); !ok || !record.Updated.Equal(tablesTestNow) {
		t.Fatalf("Updated 应记为提交时刻：%+v", record)
	}
	if record, _ := tables.Account("b@example.com"); !record.Updated.Equal(tablesTestNow.Add(-time.Minute)) || record.Group != "p10023" {
		t.Fatalf("Updated 已给出时照用：%+v", record)
	}

	reopened, _, err := OpenTables(dir)
	if err != nil || reopened.AssignVersion() != 1 || reopened.Torn() {
		t.Fatalf("重新打开：%v", err)
	}
	segment, portRecords := reopened.Ports()
	if segment != (PortSegment{Start: 10000, End: 10499}) || portRecords[10023].Owner != "n1" || !portRecords[10024].Excluded.Equal(tablesTestNow) {
		t.Fatalf("端口：%+v %+v", segment, portRecords)
	}
	if record, ok := reopened.Account("b@example.com"); !ok || record.Epoch != 4 || record.State != AccountMoving {
		t.Fatalf("账户：%+v", record)
	}

	version, err = reopened.Commit(TablesChange{
		Accounts: map[string]*AccountRecord{"b@example.com": nil},
		Ports:    map[int]*PortRecord{10024: nil},
		Segment:  &PortSegment{},
	}, tablesTestNow)
	if err != nil || version != 2 {
		t.Fatalf("删除：%d %v", version, err)
	}
	segment, portRecords = reopened.Ports()
	if _, ok := reopened.Account("b@example.com"); ok || len(portRecords) != 1 || segment != (PortSegment{}) {
		t.Fatalf("删除后：%+v %+v", segment, portRecords)
	}
	if ports := readTable[portsTable](t, filepath.Join(dir, "ports.json")); ports.Segment != nil || ports.AssignVersion != 2 {
		t.Fatalf("清空端口段后文件里不再有 segment：%+v", ports)
	}
	// 读出的是副本
	copied := reopened.Accounts()
	copied["z@example.com"] = AccountRecord{}
	if _, ok := reopened.Account("z@example.com"); ok {
		t.Fatal("改副本不应影响表")
	}
}

// TestTablesCommitRejects 改动里有不合规的记录时报错，分配版本、内存与文件都不变
func TestTablesCommitRejects(t *testing.T) {
	dir := t.TempDir()
	tables, _, err := OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tables.Commit(sampleChange(), tablesTestNow); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]TablesChange{
		"账户状态未知":    {Accounts: map[string]*AccountRecord{"c@example.com": {Owner: OwnerLocal, Epoch: 1, State: "running"}}},
		"epoch 为 0": {Accounts: map[string]*AccountRecord{"c@example.com": {Owner: OwnerLocal, Epoch: 0, State: AccountActive}}},
		"归属为空":      {Accounts: map[string]*AccountRecord{"c@example.com": {Epoch: 1, State: AccountActive}}},
		"账户 ID 不合规": {Accounts: map[string]*AccountRecord{"c/d": {Owner: OwnerLocal, Epoch: 1, State: AccountActive}}},
		"端口越界":      {Ports: map[int]*PortRecord{70000: {Owner: OwnerLocal, Role: PortAssigned}}},
		"端口角色未知":    {Ports: map[int]*PortRecord{10025: {Owner: OwnerLocal, Role: "reserved"}}},
		"端口段倒置":     {Segment: &PortSegment{Start: 10499, End: 10000}},
		"归属名过长":     {Ports: map[int]*PortRecord{10025: {Owner: strings.Repeat("n", 129), Role: PortSpare}}},
	} {
		if _, err := tables.Commit(change, tablesTestNow); err == nil {
			t.Fatalf("%s：应报错", name)
		}
		if tables.AssignVersion() != 1 || len(tables.Accounts()) != 2 {
			t.Fatalf("%s：内存不应变", name)
		}
	}
	after, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("文件不应变：%v", err)
	}
}

// TestTablesTorn 两个文件的分配版本不同（写到一半崩溃）时 Torn 为真、分配版本取较大的；下一次提交两个文件写成同一版本
func TestTablesTorn(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "accounts.json"),
		`{"version":1,"assign_version":3,"accounts":{"a@example.com":{"owner":"local","epoch":1,"state":"active","updated":"2026-12-07T00:00:00Z"}}}`, 0o600)
	writeTestFile(t, filepath.Join(dir, "ports.json"), `{"version":1,"assign_version":4,"ports":{}}`, 0o600)
	tables, _, err := OpenTables(dir)
	if err != nil || !tables.Torn() || tables.AssignVersion() != 4 {
		t.Fatalf("撕裂：torn=%v version=%d err=%v", tables.Torn(), tables.AssignVersion(), err)
	}
	version, err := tables.Commit(TablesChange{}, tablesTestNow)
	if err != nil || version != 5 || tables.Torn() {
		t.Fatalf("提交后：%d torn=%v %v", version, tables.Torn(), err)
	}
	if accounts := readTable[accountsTable](t, filepath.Join(dir, "accounts.json")); accounts.AssignVersion != 5 || len(accounts.Accounts) != 1 {
		t.Fatalf("accounts.json：%+v", accounts)
	}
	// 只有 ports.json（第一次提交只写成了一半）同样算撕裂
	half := t.TempDir()
	writeTestFile(t, filepath.Join(half, "ports.json"), `{"version":1,"assign_version":1,"ports":{}}`, 0o600)
	if tables, _, err := OpenTables(half); err != nil || !tables.Torn() || tables.AssignVersion() != 1 {
		t.Fatalf("只有 ports.json：%v", err)
	}
}

// TestTablesCommitPartialFailure ports.json 写成、accounts.json 写失败：返回错误、内存不变、Torn 为真；之后的提交把两个文件写成同一版本
func TestTablesCommitPartialFailure(t *testing.T) {
	dir := t.TempDir()
	tables, _, err := OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tables.Commit(sampleChange(), tablesTestNow); err != nil {
		t.Fatal(err)
	}
	accountsPath := filepath.Join(dir, "accounts.json")
	if err := os.Remove(accountsPath); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(accountsPath, "inside"), "x", 0o600)
	change := TablesChange{Accounts: map[string]*AccountRecord{"c@example.com": {Owner: OwnerLocal, Epoch: 1, State: AccountStaged}}}
	if _, err := tables.Commit(change, tablesTestNow); err == nil {
		t.Fatal("accounts.json 写失败时应报错")
	}
	if _, ok := tables.Account("c@example.com"); ok || tables.AssignVersion() != 1 || !tables.Torn() {
		t.Fatalf("内存不应变、Torn 应为真：version=%d torn=%v", tables.AssignVersion(), tables.Torn())
	}
	if ports := readTable[portsTable](t, filepath.Join(dir, "ports.json")); ports.AssignVersion != 2 {
		t.Fatalf("ports.json 已写成新版本：%d", ports.AssignVersion)
	}
	if err := os.RemoveAll(accountsPath); err != nil {
		t.Fatal(err)
	}
	version, err := tables.Commit(change, tablesTestNow)
	if err != nil || version != 2 || tables.Torn() {
		t.Fatalf("重试：%d torn=%v %v", version, tables.Torn(), err)
	}
	reopened, _, err := OpenTables(dir)
	if err != nil || reopened.Torn() || reopened.AssignVersion() != 2 {
		t.Fatalf("重新打开：%v", err)
	}
}

// TestTablesOpenCorrupt 文件损坏、格式版本不对或记录不合规时打开报错，不改写文件
func TestTablesOpenCorrupt(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"accounts.json 损坏": {"accounts.json": `{"version":1,`},
		"ports.json 损坏":    {"ports.json": `[`},
		"格式版本不对":           {"accounts.json": `{"version":9,"assign_version":1,"accounts":{}}`},
		"账户状态未知":           {"accounts.json": `{"version":1,"assign_version":1,"accounts":{"a@example.com":{"owner":"local","epoch":1,"state":"x"}}}`},
		"端口段不合规":           {"ports.json": `{"version":1,"assign_version":1,"segment":{"start":0,"end":10},"ports":{}}`},
		"端口键不是数字":          {"ports.json": `{"version":1,"assign_version":1,"ports":{"abc":{"owner":"local","role":"spare"}}}`},
		"端口角色未知":           {"ports.json": `{"version":1,"assign_version":1,"ports":{"10001":{"owner":"local","role":"?"}}}`},
	} {
		dir := t.TempDir()
		for file, content := range files {
			writeTestFile(t, filepath.Join(dir, file), content, 0o600)
		}
		if _, _, err := OpenTables(dir); err == nil {
			t.Fatalf("%s：应报错", name)
		}
		for file, content := range files {
			if data, _ := os.ReadFile(filepath.Join(dir, file)); string(data) != content {
				t.Fatalf("%s：不应改写 %s", name, file)
			}
		}
	}
}

// TestTablesPermissionRepair 目录与两个文件权限过宽时打开会修正，各返回一条提示
func TestTablesPermissionRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上权限位没有意义")
	}
	dir := filepath.Join(t.TempDir(), "cluster")
	writeTestFile(t, filepath.Join(dir, "accounts.json"), `{"version":1,"assign_version":1,"accounts":{}}`, 0o644)
	writeTestFile(t, filepath.Join(dir, "ports.json"), `{"version":1,"assign_version":1,"ports":{}}`, 0o640)
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	_, notes, err := OpenTables(dir)
	if err != nil || len(notes) != 3 {
		t.Fatalf("应有三条修正提示：%v %v", notes, err)
	}
	assertPerm(t, dir, 0o700)
	assertPerm(t, filepath.Join(dir, "accounts.json"), 0o600)
	assertPerm(t, filepath.Join(dir, "ports.json"), 0o600)
}

// TestTablesDigest 摘要只计归属 owner、状态 active 的账户与没有停用的端口（已分配与备用都算），与插入顺序无关，与节点用 AssignmentDigest
// 按同样的集合算出的相同；epoch 变了摘要就变
func TestTablesDigest(t *testing.T) {
	tables, _, err := OpenTables(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tables.Commit(TablesChange{
		Accounts: map[string]*AccountRecord{
			"b@example.com": {Owner: "n1", Epoch: 4, State: AccountActive},
			"a@example.com": {Owner: "n1", Epoch: 2, State: AccountActive},
			"c@example.com": {Owner: "n1", Epoch: 1, State: AccountMoving},
			"d@example.com": {Owner: OwnerLocal, Epoch: 1, State: AccountActive},
		},
		Ports: map[int]*PortRecord{
			10024: {Owner: "n1", Role: PortSpare},
			10023: {Owner: "n1", Role: PortAssigned},
			10025: {Owner: "n1", Role: PortAssigned, Excluded: tablesTestNow},
			10026: {Owner: OwnerLocal, Role: PortAssigned},
		},
	}, tablesTestNow); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("a a@example.com 2\na b@example.com 4\np 10023\np 10024\n"))
	want := "sha256:" + hex.EncodeToString(sum[:])
	if got := tables.Digest("n1"); got != want {
		t.Fatalf("Digest = %s，期望 %s", got, want)
	}
	if got := AssignmentDigest(map[string]uint64{"b@example.com": 4, "a@example.com": 2}, []int{10024, 10023, 10023}); got != want {
		t.Fatalf("节点按同样的集合算出的摘要应相同（重复端口只算一次）：%s", got)
	}
	if AssignmentDigest(map[string]uint64{"b@example.com": 5, "a@example.com": 2}, []int{10023, 10024}) == want {
		t.Fatal("epoch 变了摘要应变")
	}
	if tables.Digest("n2") != AssignmentDigest(nil, nil) {
		t.Fatal("没有分配的归属应得到空集合的摘要")
	}
}

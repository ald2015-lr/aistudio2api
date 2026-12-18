package vault

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 回退兼容（设计第五节、第九节）：families.json 加到期日之前的程序只认版本 1。下面是那时 decodeFamilies 的固定副本
// （e98a953 的 internal/vault/families.go，只改了名字、把 fileVersion 写成字面量 1、组换成当时没有 expires_on 的结构），
// 以后改动 decodeFamilies 时不要跟着改它：它代表已经发出去的旧版本

// legacyV1FamilyGroup 为旧版的 FamilyGroup（没有 expires_on）
type legacyV1FamilyGroup struct {
	ID        string    `json:"id"`
	Seq       int64     `json:"seq"`
	Rev       int64     `json:"rev"`
	Name      string    `json:"name,omitempty"`
	Color     int       `json:"color"`
	Primary   string    `json:"primary"`
	Members   []string  `json:"members"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type legacyV1FamiliesFile struct {
	Version int                   `json:"version"`
	SavedAt time.Time             `json:"saved_at"`
	WriteID string                `json:"write_id"`
	Groups  []legacyV1FamilyGroup `json:"groups"`
}

// legacyV1DecodeFamilies 为旧版的 decodeFamilies：版本不是 1 一律 versionProblem
func legacyV1DecodeFamilies(data []byte) (*familyDoc, *loadProblem) {
	if problem := checkJSON(data); problem != nil {
		return nil, problem
	}
	var file legacyV1FamiliesFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, jsonProblem(err)
	}
	if file.Version != 1 {
		return nil, versionProblem(file.Version)
	}
	ids := map[string]bool{}
	emails := map[string]bool{}
	for index := range file.Groups {
		group := &file.Groups[index]
		if !familyIDPattern.MatchString(group.ID) {
			return nil, invalidProblem(index, "家庭组编号不合法")
		}
		if ids[group.ID] {
			return nil, invalidProblem(index, "家庭组编号重复")
		}
		ids[group.ID] = true
		if group.Color < 0 || group.Color >= PaletteSize {
			return nil, invalidProblem(index, "颜色编号不在 0–11")
		}
		if group.Seq < 0 || group.Rev < 0 {
			return nil, invalidProblem(index, "seq 或 rev 为负数")
		}
		primary, ok := NormalizeEmail(group.Primary)
		if !ok {
			return nil, invalidProblem(index, "主邮箱不合法")
		}
		group.Primary = primary
		if emails[primary] {
			return nil, invalidProblem(index, "同一邮箱出现在多个家庭组里")
		}
		emails[primary] = true
		for position, member := range group.Members {
			normalized, ok := NormalizeEmail(member)
			if !ok {
				return nil, invalidProblem(index, "成员邮箱不合法")
			}
			if emails[normalized] {
				return nil, invalidProblem(index, "同一邮箱出现在多个家庭组里")
			}
			emails[normalized] = true
			group.Members[position] = normalized
		}
	}
	groups := make([]FamilyGroup, 0, len(file.Groups))
	for _, group := range file.Groups {
		groups = append(groups, FamilyGroup{ID: group.ID, Seq: group.Seq, Rev: group.Rev, Name: group.Name, Color: group.Color,
			Primary: group.Primary, Members: group.Members, CreatedAt: group.CreatedAt, UpdatedAt: group.UpdatedAt})
	}
	doc := newFamilyDoc(groups)
	doc.writeID = file.WriteID
	return doc, nil
}

// openLegacyV1 为“旧版程序”：同一套 Store 流程（错误状态、锁、写盘规则都没变），只把家庭组的读取换成旧版副本
func openLegacyV1(dir string, logs *testLogs) *Store {
	store := openAgain(dir, logs)
	store.families.decode = legacyV1DecodeFamilies
	return store
}

// legacyV1Input 为旧版写出格式的 families.json（版本 1）；legacyV1AfterRename 为旧版程序读它 → 给第 1 组改名 → 新建一组之后写出的
// 原样字节（在改动前的代码上用同样的固定时间与随机数生成，见 TestFamiliesV1UnusedStaysV1）
const legacyV1Input = `{
  "version": 1,
  "saved_at": "2026-12-01T08:00:00Z",
  "write_id": "000000000001",
  "groups": [
    {
      "id": "fam-aaaaaaaaaaaa",
      "seq": 1,
      "rev": 3,
      "name": "李家",
      "color": 4,
      "primary": "main@example.com",
      "members": ["m1@example.com", "m2@example.com"],
      "created_at": "2026-11-25T15:00:00Z",
      "updated_at": "2026-11-26T15:00:00Z"
    },
    {
      "id": "fam-bbbbbbbbbbbb",
      "seq": 2,
      "rev": 1,
      "color": 1,
      "primary": "x@example.com",
      "members": ["y@example.com"],
      "created_at": "2026-11-25T15:00:00Z",
      "updated_at": "2026-11-25T15:00:00Z"
    }
  ]
}
`

const legacyV1AfterRename = `{
  "version": 1,
  "saved_at": "2026-12-18T10:00:00Z",
  "write_id": "5a5a5a5a5a5a",
  "groups": [
    {
      "id": "fam-aaaaaaaaaaaa",
      "seq": 1,
      "rev": 4,
      "name": "张家",
      "color": 4,
      "primary": "main@example.com",
      "members": [
        "m1@example.com",
        "m2@example.com"
      ],
      "created_at": "2026-11-25T15:00:00Z",
      "updated_at": "2026-12-18T10:00:00Z"
    },
    {
      "id": "fam-bbbbbbbbbbbb",
      "seq": 2,
      "rev": 1,
      "color": 1,
      "primary": "x@example.com",
      "members": [
        "y@example.com"
      ],
      "created_at": "2026-11-25T15:00:00Z",
      "updated_at": "2026-11-25T15:00:00Z"
    },
    {
      "id": "fam-5a5a5a5a5a5a",
      "seq": 3,
      "rev": 1,
      "color": 2,
      "primary": "n@example.com",
      "members": [
        "n1@example.com"
      ],
      "created_at": "2026-12-18T10:00:00Z",
      "updated_at": "2026-12-18T10:00:00Z"
    }
  ]
}
`

// fixedStore 为固定时间与随机数的 Store（写出的 saved_at、write_id、新组编号都确定）
func fixedStore(dir string) *Store {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	return Open(dir, Options{Now: func() time.Time { return now }, Rand: bytes.NewReader(bytes.Repeat([]byte{0x5a}, 64))})
}

func writeFamiliesFile(t *testing.T, dir string, data string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "families.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fileVersionOf 为 families.json 里写的版本号
func fileVersionOf(t *testing.T, data []byte) int {
	t.Helper()
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		t.Fatalf("不是 JSON: %v", err)
	}
	return head.Version
}

// TestFamiliesV1UnusedStaysV1 不用就不升：读版本 1 → 改名 → 新建一组，写出仍是版本 1，与改动前的程序写出的逐字节相同
func TestFamiliesV1UnusedStaysV1(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vault")
	path := writeFamiliesFile(t, dir, legacyV1Input)
	store := fixedStore(dir)
	if _, err := store.UpdateFamily(bg, groupA, FamilyUpdate{Rev: int64Ptr(3), Name: strPtr("张家")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateFamily(bg, FamilyCreate{Primary: "n@example.com", Members: []string{"n1@example.com"}}); err != nil {
		t.Fatal(err)
	}
	// 新建时带空串的到期日等于没填，也不升
	if _, err := store.CreateFamily(bg, FamilyCreate{DryRun: true, Primary: "q@example.com", Members: []string{"q1@example.com"}, ExpiresOn: strPtr("")}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); string(got) != legacyV1AfterRename {
		t.Fatalf("不用到期日时写出的文件应与改动前逐字节相同:\n%s", got)
	}
	// 旧版副本读这份文件与新版读到的组一致（副本是忠实的）
	legacy, problem := legacyV1DecodeFamilies([]byte(legacyV1AfterRename))
	current, problem2 := decodeFamilies([]byte(legacyV1AfterRename))
	if problem != nil || problem2 != nil || len(legacy.groups) != 3 {
		t.Fatalf("读取 = %+v %+v", problem, problem2)
	}
	for index := range legacy.groups {
		if !sameGroup(legacy.groups[index], current.groups[index]) {
			t.Fatalf("第 %d 组不一致: %+v / %+v", index, legacy.groups[index], current.groups[index])
		}
	}
}

func sameGroup(left, right FamilyGroup) bool {
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}

// TestFamiliesV2RollbackToV1 回退兼容：旧版程序读到新版写出的版本 2 → 家庭组只读错误状态（原因为版本）、资料照常、
// 家庭组的写操作 409、主文件与 .bak 字节不变；按 README 把 version 改回 1 后旧版照常读（到期日随之放弃）
func TestFamiliesV2RollbackToV1(t *testing.T) {
	store, dir, logs := newTestStore(t)
	importLines(t, store, "a@example.com----Fake-Pass-1")
	if _, err := store.ImportFamilies(bg, FamilyImportInput{Text: "main@example.com\nm1@example.com\n\nx@example.com\ny@example.com"}); err != nil {
		t.Fatal(err)
	}
	view, _ := store.View(bg, "")
	if _, err := store.UpdateFamily(bg, view.Families[0].ID, FamilyUpdate{ExpiresOn: strPtr("2027-01-15")}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "families.json")
	data := readFile(t, path)
	bak := readFile(t, path+".bak")
	if fileVersionOf(t, data) != 2 || fileVersionOf(t, bak) != 1 {
		t.Fatalf("填了到期日应写版本 2，.bak 是上一版（版本 1）: %s", data)
	}
	old := openLegacyV1(dir, logs)
	for range 2 {
		oldView, err := old.View(bg, "")
		if err != nil || len(oldView.Errors) != 1 || oldView.Errors[0].File != fileFamilies || oldView.Errors[0].Reason != problemVersion ||
			!strings.Contains(oldView.Errors[0].Message, "版本 2 不认识") {
			t.Fatalf("旧版读版本 2 = %+v %v", oldView.Errors, err)
		}
		if len(oldView.Families) != 0 || len(oldView.Profiles) != 1 {
			t.Fatalf("旧版里家庭组整块看不到、资料照常: %+v", oldView)
		}
	}
	for _, err := range []error{
		func() error {
			_, err := old.ImportFamilies(bg, FamilyImportInput{Text: "n@example.com\nn1@example.com"})
			return err
		}(),
		func() error {
			_, err := old.CreateFamily(bg, FamilyCreate{Primary: "n@example.com", Members: []string{"n1@example.com"}})
			return err
		}(),
		func() error {
			_, err := old.UpdateFamily(bg, view.Families[1].ID, FamilyUpdate{Name: strPtr("x")})
			return err
		}(),
		func() error { _, err := old.DissolveFamily(bg, view.Families[1].ID, nil); return err }(),
	} {
		assertCode(t, err, 409, CodeUnreadable)
	}
	// 资料照常能改
	importLines(t, old, "b@example.com----Fake-Pass-2")
	if !bytes.Equal(readFile(t, path), data) || !bytes.Equal(readFile(t, path+".bak"), bak) {
		t.Fatal("旧版不应改动版本 2 的家庭组文件与它的 .bak")
	}
	// 新版照常读出到期日
	if again, _ := openAgain(dir, logs).View(bg, ""); len(again.Errors) != 0 || again.Families[0].ExpiresOn != "2027-01-15" {
		t.Fatalf("新版应照常读出: %+v", again)
	}
	// 恢复第 ③ 条：把 "version": 2 改成 1 → 旧版照常读；新版读它时到期日一律视为没填
	edited := bytes.Replace(data, []byte(`"version": 2`), []byte(`"version": 1`), 1)
	if bytes.Equal(edited, data) {
		t.Fatal("没找到版本号")
	}
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	oldView, err := old.View(bg, "")
	if err != nil || len(oldView.Errors) != 0 || len(oldView.Families) != 2 || oldView.Families[0].Primary != "main@example.com" {
		t.Fatalf("改回版本 1 后旧版应能读: %+v %v", oldView, err)
	}
	newView, _ := openAgain(dir, logs).View(bg, "")
	if len(newView.Errors) != 0 || newView.Families[0].ExpiresOn != "" {
		t.Fatalf("版本 1 里的到期日应视为没填: %+v", newView.Families)
	}
}

// TestFamiliesSavedAtStillChecked 读文件时 saved_at 与以前一样参与校验：写坏（不是时间）时新旧版都整份读不出（JSON 问题），
// 不会在新版里照常载入、下次写盘时被悄悄改写
func TestFamiliesSavedAtStillChecked(t *testing.T) {
	for _, value := range []string{`"not-a-time"`, `5`, `"2026-13-01T00:00:00Z"`} {
		data := []byte(strings.Replace(legacyV1Input, `"saved_at": "2026-12-01T08:00:00Z"`, `"saved_at": `+value, 1))
		if !bytes.Contains(data, []byte(`"saved_at": `+value)) {
			t.Fatal("没找到 saved_at")
		}
		for _, version := range []string{`"version": 1`, `"version": 2`} {
			input := bytes.Replace(data, []byte(`"version": 1`), []byte(version), 1)
			_, current := decodeFamilies(input)
			if current == nil || current.reason != problemJSON {
				t.Fatalf("新版 %s saved_at=%s = %+v", version, value, current)
			}
			if version == `"version": 1` {
				if _, legacy := legacyV1DecodeFamilies(input); legacy == nil || legacy.reason != current.reason || legacy.text != current.text {
					t.Fatalf("旧版 saved_at=%s = %+v，新版 = %+v", value, legacy, current)
				}
			}
		}
	}
	// 合法的 saved_at 照常读
	if _, problem := decodeFamilies([]byte(legacyV1Input)); problem != nil {
		t.Fatalf("合法文件 = %+v", problem)
	}
}

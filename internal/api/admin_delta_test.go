package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// deltaEventsAdmin 记下管理事件流连接是否要增量事件，返回一个立即关闭的事件流
type deltaEventsAdmin struct {
	AdminService
	delta []bool
}

func (admin *deltaEventsAdmin) Events(ctx context.Context) (<-chan AdminEvent, error) {
	admin.delta = append(admin.delta, AdminEventsDelta(ctx))
	events := make(chan AdminEvent)
	close(events)
	return events, nil
}

// TestHandleAdminEventsDeltaParameter 只有 ?delta=1 的连接要增量事件，不带参数（旧页面）或取其他值的照常收整份列表
func TestHandleAdminEventsDeltaParameter(t *testing.T) {
	admin := &deltaEventsAdmin{}
	handler := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: admin})
	for _, target := range []string{"/api/events", "/api/events?delta=1", "/api/events?delta=0", "/api/events?delta=true"} {
		if recorder := adminRequest(handler, http.MethodGet, target, ""); recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", target, recorder.Code, recorder.Body.String())
		}
	}
	want := []bool{false, true, false, false}
	if len(admin.delta) != len(want) {
		t.Fatalf("delta = %v，期望 %v", admin.delta, want)
	}
	for index := range want {
		if admin.delta[index] != want[index] {
			t.Fatalf("delta = %v，期望 %v", admin.delta, want)
		}
	}
}

// plainListsAdmin 只实现原有的账户列表与冷却列表（测试替身、旧的管理服务）
type plainListsAdmin struct {
	AdminService
	accounts  []AdminAccount
	cooldowns []AdminCooldown
}

func (admin *plainListsAdmin) Accounts(context.Context) ([]AdminAccount, error) {
	return admin.accounts, nil
}

func (admin *plainListsAdmin) Cooldowns(context.Context) ([]AdminCooldown, error) {
	return admin.cooldowns, nil
}

// versionedListsAdmin 另实现带版本号的列表（AdminListVersions）
type versionedListsAdmin struct {
	plainListsAdmin
	seq uint64
}

func (admin *versionedListsAdmin) AccountsVersioned(context.Context) ([]AdminAccount, uint64, error) {
	return admin.accounts, admin.seq, nil
}

func (admin *versionedListsAdmin) CooldownsVersioned(context.Context) ([]AdminCooldown, uint64, error) {
	return admin.cooldowns, admin.seq, nil
}

// TestHandleListsSeq GET /api/accounts、/api/cooldowns：实现了 AdminListVersions 时另带 seq（为 0 时不带），没有实现或 seq 为 0 时
// 与原先的 {"accounts":[...]}、{"cooldowns":[...]} 逐字节相同
func TestHandleListsSeq(t *testing.T) {
	plain := plainListsAdmin{
		accounts: []AdminAccount{{ID: "a@example.com", Label: "a@example.com", Enabled: true, State: "ready", Models: []string{"m"}}},
		cooldowns: []AdminCooldown{{
			AccountID: "a@example.com", AccountLabel: "a@example.com", Channel: "playground", ModelID: "m",
			Until: time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), Reason: "每日限额",
		}},
	}
	accountsJSON, err := json.Marshal(map[string][]AdminAccount{"accounts": plain.accounts})
	if err != nil {
		t.Fatal(err)
	}
	cooldownsJSON, err := json.Marshal(map[string][]AdminCooldown{"cooldowns": plain.cooldowns})
	if err != nil {
		t.Fatal(err)
	}
	body := func(admin AdminService, target string) string {
		t.Helper()
		handler := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: admin})
		recorder := adminRequest(handler, http.MethodGet, target, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", target, recorder.Code, recorder.Body.String())
		}
		return recorder.Body.String()
	}
	for _, admin := range []AdminService{&plain, &versionedListsAdmin{plainListsAdmin: plain}} {
		if got := body(admin, "/api/accounts"); got != string(accountsJSON)+"\n" {
			t.Fatalf("没有版本号时账户列表应与原先逐字节相同：%s", got)
		}
		if got := body(admin, "/api/cooldowns"); got != string(cooldownsJSON)+"\n" {
			t.Fatalf("没有版本号时冷却列表应与原先逐字节相同：%s", got)
		}
	}
	versioned := &versionedListsAdmin{plainListsAdmin: plain, seq: 1_700_000_000_000_042}
	var accounts struct {
		Accounts []AdminAccount `json:"accounts"`
		Seq      uint64         `json:"seq"`
	}
	if err := json.Unmarshal([]byte(body(versioned, "/api/accounts")), &accounts); err != nil {
		t.Fatal(err)
	}
	if accounts.Seq != versioned.seq || len(accounts.Accounts) != 1 || accounts.Accounts[0].ID != "a@example.com" {
		t.Fatalf("带版本号的账户列表 = %+v", accounts)
	}
	var cooldowns struct {
		Cooldowns []AdminCooldown `json:"cooldowns"`
		Seq       uint64          `json:"seq"`
	}
	if err := json.Unmarshal([]byte(body(versioned, "/api/cooldowns")), &cooldowns); err != nil {
		t.Fatal(err)
	}
	if cooldowns.Seq != versioned.seq || len(cooldowns.Cooldowns) != 1 || cooldowns.Cooldowns[0].ModelID != "m" {
		t.Fatalf("带版本号的冷却列表 = %+v", cooldowns)
	}
}

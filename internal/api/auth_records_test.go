package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// authRecordsAdmin 在 403 无权限账户列表之外另实现需要登录记录能力（AuthRecordsService）
type authRecordsAdmin struct {
	permissionDeniedAdmin
	records []AdminAuthRecordEntry
	clears  []AuthRecordsClearInput
}

func (admin *authRecordsAdmin) AuthRecords(context.Context) ([]AdminAuthRecordEntry, error) {
	return admin.records, nil
}

func (admin *authRecordsAdmin) ClearAuthRecords(_ context.Context, input AuthRecordsClearInput) (AuthRecordsClearResult, error) {
	admin.clears = append(admin.clears, input)
	return AuthRecordsClearResult{Cleared: 3, Restored: 1, Released: 2}, nil
}

// TestAuthRecordsRoutes 需要登录记录：GET /api/accounts/auth-records 返回 {"accounts":[...]}（字段平铺，没有时为空数组）；
// POST /api/accounts/auth-records/clear 把条件原样交给管理服务（时间按 RFC3339），没有选择条件、种类不认识、请求体无效时 400；
// 管理服务没有实现时两个接口都 404
func TestAuthRecordsRoutes(t *testing.T) {
	at := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	admin := &authRecordsAdmin{records: []AdminAuthRecordEntry{{
		ID: "r@example.com", Label: "R@example.com",
		AdminAuthRecord: AdminAuthRecord{
			Kind: "login", Basis: "login_page", Evidence: "browser", Source: "启动", Page: "accounts.google.com/v3/signin/identifier",
			At: at, FirstAt: at, Count: 1, Restored: true, ReviewAt: at.Add(24 * time.Hour),
		},
	}}}
	handler := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: admin})
	recorder := adminGet(handler, "/api/accounts/auth-records")
	if recorder.Code != http.StatusOK {
		t.Fatalf("列表 status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || len(body.Accounts) != 1 {
		t.Fatalf("列表 body = %s err=%v", recorder.Body.String(), err)
	}
	entry := body.Accounts[0]
	for _, field := range []string{"id", "label", "kind", "basis", "evidence", "source", "page", "at", "first_at", "count", "restored", "review_at"} {
		if _, ok := entry[field]; !ok {
			t.Fatalf("条目缺少 %s：%v", field, entry)
		}
	}
	if entry["kind"] != "login" || entry["review_at"] != "2026-12-08T14:00:00Z" {
		t.Fatalf("条目内容 = %v", entry)
	}
	admin.records = nil
	if recorder := adminGet(handler, "/api/accounts/auth-records"); !strings.Contains(recorder.Body.String(), `"accounts":[]`) {
		t.Fatalf("没有记录时应为空数组: %s", recorder.Body.String())
	}
	recorder = postAdminJSON(handler, "/api/accounts/auth-records/clear",
		`{"since":"2026-12-07T13:00:00Z","kind":"login","restored_only":true,"dry_run":true}`)
	if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != `{"cleared":3,"restored":1,"released":2}` {
		t.Fatalf("解除 status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if len(admin.clears) != 1 || !admin.clears[0].Since.Equal(at.Add(-time.Hour)) || admin.clears[0].Kind != "login" ||
		!admin.clears[0].RestoredOnly || !admin.clears[0].DryRun || admin.clears[0].All {
		t.Fatalf("解除条件 = %+v", admin.clears)
	}
	for _, invalid := range []string{`{}`, `{"kind":"login"}`, `{"all":true,"kind":"other"}`, `{"all":`} {
		if recorder := postAdminJSON(handler, "/api/accounts/auth-records/clear", invalid); recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d，期望 400", invalid, recorder.Code)
		}
	}
	if len(admin.clears) != 1 {
		t.Fatalf("无效请求不应交给管理服务：%+v", admin.clears)
	}
	legacy := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: &permissionDeniedAdmin{}})
	if recorder := adminGet(legacy, "/api/accounts/auth-records"); recorder.Code != http.StatusNotFound {
		t.Fatalf("没有实现时列表 status = %d，期望 404", recorder.Code)
	}
	if recorder := postAdminJSON(legacy, "/api/accounts/auth-records/clear", `{"all":true}`); recorder.Code != http.StatusNotFound {
		t.Fatalf("没有实现时解除 status = %d，期望 404", recorder.Code)
	}
}

// TestAdminAccountAuthRecordJSON 账户的 auth_record 只在有记录时出现；状态接口的 auth_records 没有时省略，next_round 为零时省略
func TestAdminAccountAuthRecordJSON(t *testing.T) {
	data, err := json.Marshal(AdminAccount{ID: "ok@example.com", State: "ready"})
	if err != nil || strings.Contains(string(data), "auth_record") {
		t.Fatalf("没有记录时应省略 auth_record: %s err=%v", data, err)
	}
	data, err = json.Marshal(AdminAccount{ID: "p@example.com", State: "ready", AuthRecord: &AdminAuthRecord{Kind: "suspect", Basis: "api"}})
	if err != nil || !strings.Contains(string(data), `"auth_record":{"kind":"suspect","basis":"api"`) || strings.Contains(string(data), "review_at") {
		t.Fatalf("停放的疑似: %s err=%v", data, err)
	}
	data, err = json.Marshal(AdminStatus{AuthRecords: &AdminAuthRecords{Parked: 2, ParkedAuthRequired: 1, PauseReason: "等首轮预热"}})
	if err != nil || !strings.Contains(string(data), `"auth_records":{"login":0,"parked":2,"parked_auth_required":1`) || strings.Contains(string(data), "next_round") {
		t.Fatalf("状态接口: %s err=%v", data, err)
	}
	data, err = json.Marshal(AdminStatus{})
	if err != nil || strings.Contains(string(data), "auth_records") {
		t.Fatalf("没有记录时应省略 auth_records: %s err=%v", data, err)
	}
}

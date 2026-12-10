package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestAdminStatusQuotaProbeJSON 状态的 quota_probe：字段名（含 scope）与省略规则（没有时整个省略，until 为零值时省略）
func TestAdminStatusQuotaProbeJSON(t *testing.T) {
	at := time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)
	encoded, err := json.Marshal(AdminStatus{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "quota_probe") {
		t.Fatalf("没有额度试探的键时不应有 quota_probe：%s", encoded)
	}
	encoded, err = json.Marshal(AdminQuotaProbe{Limit: 1, Keys: []AdminQuotaProbeKey{
		{Pool: "normal", Scope: "all", Model: "m", State: "paused", Since: at, Until: at.Add(2 * time.Minute), Streak: 3, Blocked: 4},
		{Pool: "pro", Scope: "pro", Model: "m", State: "learning", Since: at, Level: 1, Inflight: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"limit":1,"keys":[` +
		`{"pool":"normal","scope":"all","model":"m","state":"paused","since":"2026-12-10T07:00:00Z","until":"2026-12-10T07:02:00Z","level":0,"streak":3,"inflight":0,"blocked":4},` +
		`{"pool":"pro","scope":"pro","model":"m","state":"learning","since":"2026-12-10T07:00:00Z","level":1,"streak":0,"inflight":1,"blocked":0}]}`
	if string(encoded) != want {
		t.Fatalf("quota_probe =\n%s\n期望\n%s", encoded, want)
	}
	status := AdminStatus{QuotaProbe: &AdminQuotaProbe{Limit: 2, Keys: []AdminQuotaProbeKey{}}}
	encoded, _ = json.Marshal(status)
	if !strings.Contains(string(encoded), `"quota_probe":{"limit":2,"keys":[]}`) {
		t.Fatalf("状态里的 quota_probe = %s", encoded)
	}
}

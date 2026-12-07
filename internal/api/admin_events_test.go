package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// eventsAdmin 返回固定的管理事件流
type eventsAdmin struct {
	AdminService
	events []AdminEvent
}

func (admin *eventsAdmin) Events(context.Context) (<-chan AdminEvent, error) {
	events := make(chan AdminEvent, len(admin.events))
	for _, event := range admin.events {
		events <- event
	}
	close(events)
	return events, nil
}

// TestHandleAdminEventsEncoded 管理事件流：带预先编码字节的事件（集中推送，所有连接共用一份）原样写出，与编码同一事件写出的内容逐字节相同；
// 其他事件照旧编码，不带 seq 时与原先的 {"type","data"} 逐字节相同
func TestHandleAdminEventsEncoded(t *testing.T) {
	accounts := AdminEvent{Type: "accounts", Seq: 1_700_000_000_000_001, Data: map[string]any{
		"accounts": []AdminAccount{{ID: "a@example.com", Label: "a@example.com", Enabled: true, State: "ready", Models: []string{"m"}}},
	}}
	encoded, err := json.Marshal(accounts)
	if err != nil {
		t.Fatal(err)
	}
	shared := accounts
	shared.Encoded = encoded
	logEvent := AdminEvent{Type: "log", Data: AdminLog{Source: "service", Level: "INFO", Message: "x"}}
	handler := NewHandler(modelListService{}, Config{
		APIKey: "sk-test", AdminToken: testAdminToken, Admin: &eventsAdmin{events: []AdminEvent{shared, accounts, logEvent}},
	})
	recorder := adminRequest(handler, http.MethodGet, "/api/events", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	frames := strings.Split(strings.TrimSuffix(recorder.Body.String(), "\n\n"), "\n\n")
	if len(frames) != 3 {
		t.Fatalf("应写出 3 条事件，实际 %q", recorder.Body.String())
	}
	if frames[0] != "data: "+string(encoded) || frames[0] != frames[1] {
		t.Fatalf("预先编码的事件与编码同一事件写出的内容不同：\n%s\n%s", frames[0], frames[1])
	}
	if !strings.Contains(frames[0], `{"type":"accounts","seq":1700000000000001,"data":{"accounts":[`) {
		t.Fatalf("集中推送的事件应带 seq：%s", frames[0])
	}
	logJSON, err := json.Marshal(struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}{logEvent.Type, logEvent.Data})
	if err != nil {
		t.Fatal(err)
	}
	if frames[2] != "data: "+string(logJSON) {
		t.Fatalf("不带 seq 的事件应与原先的 {\"type\",\"data\"} 逐字节相同：%s", frames[2])
	}
}

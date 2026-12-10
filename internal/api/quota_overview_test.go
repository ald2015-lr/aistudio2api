package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// quotaOverviewAdmin 返回固定的号池额度一览
type quotaOverviewAdmin struct {
	capturingAdmin
	overview AdminQuotaOverview
	calls    int
}

func (admin *quotaOverviewAdmin) QuotaOverview(context.Context) (AdminQuotaOverview, error) {
	admin.calls++
	return admin.overview, nil
}

// TestQuotaOverviewRoute GET /api/quota/overview 原样返回管理端的一览（时间为 UTC，没有的时间省略，pools 不为 null）；
// 管理端不支持时 404；没有管理令牌时 401；POST 不进入（405）
func TestQuotaOverviewRoute(t *testing.T) {
	at := time.Date(2026, 12, 10, 7, 0, 5, 0, time.UTC)
	admin := &quotaOverviewAdmin{overview: AdminQuotaOverview{
		Running: true, GeneratedAt: at, DailyReset: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
		Pools: []AdminQuotaOverviewPool{{Pool: "normal", Models: []AdminQuotaOverviewModel{{
			Model: "gemini-3.1-pro-preview", Total: 14856, Available: 2856, Cooling: 324, Exhausted: 11489, Forbidden: 187,
			RecoverAt: at.Add(26 * time.Second), CoolingUntil: at.Add(26 * time.Second), ExhaustedUntil: at.Add(time.Hour - 5*time.Second),
		}}}},
	}}
	handler := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: admin})
	recorder := adminGet(handler, "/api/quota/overview")
	want := `{"running":true,"generated_at":"2026-12-10T07:00:05Z","daily_reset":"2026-12-10T08:00:00Z","pools":[{"pool":"normal","models":[` +
		`{"model":"gemini-3.1-pro-preview","total":14856,"available":2856,"cooling":324,"exhausted":11489,"forbidden":187,"other":0,` +
		`"recover_at":"2026-12-10T07:00:31Z","cooling_until":"2026-12-10T07:00:31Z","exhausted_until":"2026-12-10T08:00:00Z"}]}]}` + "\n"
	if recorder.Code != http.StatusOK || recorder.Body.String() != want {
		t.Fatalf("status = %d body =\n%s\n期望\n%s", recorder.Code, recorder.Body.String(), want)
	}
	admin.overview = AdminQuotaOverview{}
	if recorder := adminGet(handler, "/api/quota/overview"); recorder.Body.String() != `{"running":false,"pools":[]}`+"\n" {
		t.Fatalf("没有运行时 body = %s", recorder.Body.String())
	}
	calls := admin.calls
	if recorder := adminRequest(handler, http.MethodPost, "/api/quota/overview", ""); recorder.Code != http.StatusMethodNotAllowed || admin.calls != calls {
		t.Fatalf("POST status = %d，期望 405 且不调用管理端", recorder.Code)
	}
	anonymous := httptest.NewRecorder()
	handler.ServeHTTP(anonymous, localRequest("/api/quota/overview"))
	if anonymous.Code != http.StatusUnauthorized || admin.calls != calls {
		t.Fatalf("没有管理令牌 status = %d，期望 401 且不调用管理端", anonymous.Code)
	}
	unsupported := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: &capturingAdmin{}})
	if recorder := adminGet(unsupported, "/api/quota/overview"); recorder.Code != http.StatusNotFound {
		t.Fatalf("不支持号池额度一览 status = %d，期望 404", recorder.Code)
	}
}

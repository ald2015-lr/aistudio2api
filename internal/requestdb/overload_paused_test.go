package requestdb

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// TestLedgerOverloadPaused 模型过载刹车拒绝（state=overload_paused，没有发往上游的 503）与到过上游的过载失败（state=failed）在汇总里可区分：
// 刹车拒绝计入失败、另单独计数，小时汇总与原始记录一致，按状态分组时单列一组；汇总键本来就含状态，不需要迁移
func TestLedgerOverloadPaused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.db")
	store := openTestStore(t, path)
	hour := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	rows := []Row{
		{ID: "ok", State: "completed", Status: 200},
		{ID: "paused-1", State: "overload_paused", Status: 503, Error: "模型过载刹车中，未发往上游 | 号池=/pro"},
		{ID: "paused-2", State: "overload_paused", Status: 503, Error: "模型过载刹车中，未发往上游 | 号池=/pro"},
		{ID: "fast", State: "failed", Status: 503, Error: "模型过载快速失败 | 号池=/pro：…协议错误码 14…"},
		{ID: "exhausted", State: "failed", Status: 503, Error: "换号用尽仍过载 | 号池=/pro：…协议错误码 14…"},
	}
	for index, row := range rows {
		row.Time, row.Model, row.Pool = hour.Add(time.Duration(index)*time.Minute), "gemini-test-neon", "pro"
		store.Record(row)
	}
	store = reopen(t, store, path)
	defer store.Close()
	whole, err := store.Usage(context.Background(), api.UsageQuery{From: hour, To: hour.Add(time.Hour), Bucket: time.Hour, Location: time.UTC, Stack: "state"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := store.Usage(context.Background(), api.UsageQuery{From: hour, To: hour.Add(59 * time.Minute), Bucket: time.Hour, Location: time.UTC, Stack: "state"})
	if err != nil {
		t.Fatal(err)
	}
	for name, report := range map[string]api.UsageReport{"小时汇总": whole, "原始记录": raw} {
		totals := report.Totals
		if totals.Requests != 5 || totals.Succeeded != 1 || totals.Failed != 4 || totals.OverloadPaused != 2 || totals.Canceled != 0 {
			t.Fatalf("%s：%+v，期望 5 个请求、成功 1、失败 4（其中刹车拒绝 2）", name, totals)
		}
		states := map[string]api.UsageGroup{}
		for _, group := range report.Groups["state"] {
			states[group.Key] = group
		}
		if paused := states["overload_paused"]; paused.Requests != 2 || paused.Failed != 2 || paused.OverloadPaused != 2 {
			t.Fatalf("%s：刹车拒绝应单列一组：%+v", name, states)
		}
		if failed := states["failed"]; failed.Requests != 2 || failed.OverloadPaused != 0 {
			t.Fatalf("%s：到过上游的过载失败仍为 failed：%+v", name, states)
		}
	}
}

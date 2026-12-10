package app

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 号池额度一览的缓存（quota_overview.go）：与主用模型供给同一周期统计、沿用扫不到的行、接口只读缓存

// countQuotaOverview 把统计换成计数的包装：compute 为空时用账户池，返回调用次数的读取函数
func countQuotaOverview(manager *accountWorkerManager, compute func(time.Time) (aistudio.QuotaOverview, error)) func() int {
	calls := 0
	if compute == nil {
		compute = manager.pool.QuotaOverview
	}
	manager.quotaOverviewCompute = func(now time.Time) (aistudio.QuotaOverview, error) {
		calls++
		return compute(now)
	}
	return func() int { return calls }
}

// quotaOverviewRows 返回缓存的结果里（号池，模型）→ 行
func quotaOverviewRows(overview api.AdminQuotaOverview) map[string]api.AdminQuotaOverviewModel {
	rows := make(map[string]api.AdminQuotaOverviewModel)
	for _, pool := range overview.Pools {
		for _, model := range pool.Models {
			rows[pool.Pool+"/"+model.Model] = model
		}
	}
	return rows
}

// TestQuotaOverviewCache 第一次 keepWarm 周期统计，30 秒内不再统计，满 30 秒重新统计；主用模型供给刚重新统计或号池规则版本变化时
// 立即统计；索引不可用时保留上一次的缓存，号池规则版本没变、不满 30 秒、供给也没有重新统计时下一个周期照样再试（重试标记），
// 成功后恢复 30 秒一次；停止服务（ResetAll）清空；接口只读缓存，不调用统计
func TestQuotaOverviewCache(t *testing.T) {
	accounts := []string{"drain-a@example.com", "drain-b@example.com", "drain-c@example.com"}
	env := newDrainEnv(t, accounts, 1, 2)
	env.coolPro(t, accounts[0])
	// unavailable 模拟候选索引不可用而号池规则版本不变（例如删除账户作废了索引）：这时只有重试标记让下一个周期再统计
	unavailable := false
	calls := countQuotaOverview(env.manager, func(now time.Time) (aistudio.QuotaOverview, error) {
		if unavailable {
			return aistudio.QuotaOverview{}, aistudio.ErrQuotaOverviewUnavailable
		}
		return env.pool.QuotaOverview(now)
	})
	start := time.Now()
	// 主用模型供给的统计建立候选索引与主用模型的候选集
	if !env.manager.refreshPrimarySupply(start) || !env.manager.refreshQuotaOverview(start, true) || calls() != 1 {
		t.Fatalf("第一次应统计，统计 %d 次", calls())
	}
	first := env.manager.quotaOverview.Load()
	row, ok := quotaOverviewRows(first.overview)["normal/"+drainProModel]
	if !ok || row.Total != 3 || row.Exhausted != 1 || row.Available != 2 || row.AsOf != (time.Time{}) {
		t.Fatalf("一览 = %+v", first.overview)
	}
	if env.manager.refreshQuotaOverview(start.Add(primarySupplyInterval-time.Second), false) || calls() != 1 {
		t.Fatalf("30 秒内不应重新统计，统计 %d 次", calls())
	}
	if !env.manager.refreshQuotaOverview(start.Add(primarySupplyInterval), false) || calls() != 2 {
		t.Fatalf("满 30 秒应重新统计，统计 %d 次", calls())
	}
	at := start.Add(primarySupplyInterval)
	if !env.manager.refreshQuotaOverview(at.Add(time.Second), true) || calls() != 3 {
		t.Fatalf("主用模型供给重新统计后应一并统计，统计 %d 次", calls())
	}
	at = at.Add(time.Second)
	// 索引不可用、号池规则版本不变：保留缓存；下一个周期（5 秒后，供给没有重新统计、距上次成功不满 30 秒）照样再试，
	// 仍不可用时继续每个周期再试；成功后不再每个周期统计
	kept := env.manager.quotaOverview.Load()
	unavailable = true
	if env.manager.refreshQuotaOverview(at.Add(10*time.Second), true) || calls() != 4 || env.manager.quotaOverview.Load() != kept {
		t.Fatalf("索引不可用时应保留上一次的缓存，统计 %d 次", calls())
	}
	if env.manager.refreshQuotaOverview(at.Add(15*time.Second), false) || calls() != 5 || env.manager.quotaOverview.Load() != kept {
		t.Fatalf("索引不可用后的下一个周期应再试，统计 %d 次", calls())
	}
	unavailable = false
	if !env.manager.refreshQuotaOverview(at.Add(20*time.Second), false) || calls() != 6 || env.manager.quotaOverview.Load() == kept {
		t.Fatalf("再试成功应得到新的一览，统计 %d 次", calls())
	}
	if env.manager.refreshQuotaOverview(at.Add(25*time.Second), false) || calls() != 6 {
		t.Fatalf("再试成功之后不再每个周期统计，统计 %d 次", calls())
	}
	at = at.Add(25 * time.Second)
	kept = env.manager.quotaOverview.Load()
	// 号池规则变化：版本变了立即统计；规则变化作废了索引，统计不可用，保留上一次的缓存。缓存里的仍是旧的规则版本，
	// 索引重建之前每个周期都会再统计（与重试标记无关）
	if !env.pool.SetUltraIncludePro(true) {
		t.Fatal("ULTRA_INCLUDE_PRO 切换应改变号池成员")
	}
	if env.manager.refreshQuotaOverview(at.Add(time.Second), false) || calls() != 7 || env.manager.quotaOverview.Load() != kept {
		t.Fatalf("规则变化后应统计一次、索引不可用时保留缓存，统计 %d 次", calls())
	}
	if env.manager.refreshQuotaOverview(at.Add(2*time.Second), false) || calls() != 8 || env.manager.quotaOverview.Load() != kept {
		t.Fatalf("缓存的规则版本仍是旧的，下一个周期应再统计，统计 %d 次", calls())
	}
	if !env.manager.refreshPrimarySupply(at.Add(3*time.Second)) || !env.manager.refreshQuotaOverview(at.Add(3*time.Second), true) ||
		calls() != 9 || env.manager.quotaOverview.Load() == kept {
		t.Fatalf("索引重建后应得到新的一览，统计 %d 次", calls())
	}
	if env.manager.refreshQuotaOverview(at.Add(4*time.Second), false) || calls() != 9 {
		t.Fatalf("成功之后不再每个周期统计，统计 %d 次", calls())
	}
	// 接口只读缓存：不调用统计
	admin := env.runningAdmin()
	before := calls()
	overview, err := admin.QuotaOverview(env.ctx)
	if err != nil || calls() != before || !overview.Running || len(overview.Pools) == 0 {
		t.Fatalf("接口结果 = %+v, %v，统计 %d 次（之前 %d 次）", overview, err, calls(), before)
	}
	if err := env.manager.ResetAll(); err != nil {
		t.Fatal(err)
	}
	if env.manager.quotaOverview.Load() != nil || env.manager.quotaOverviewRetry.Load() {
		t.Fatal("ResetAll 后应清空号池额度一览的缓存")
	}
}

// TestKeepWarmRefreshesQuotaOverview keepWarm 的周期里在主用模型供给之后统计号池额度一览，接口随后能读到主用模型；不满 30 秒的
// 下一个周期不再统计；主用模型列表变化后，供给在下一个周期立即重新统计，一览在同一个周期跟着统计（keepWarmPass 把供给是否重新统计
// 交给 refreshQuotaOverview），新主用模型的行随即出现，不等一览自己的 30 秒。同一次统计里还有没被请求过、也不是主用模型的目录对话模型：
// 第一个周期发起的预热按规范选择为每个目录对话模型分类一次，建立了它的候选集（docs/protocol.md 的 AdminQuotaOverview 写明）。
// keepWarmPass 按 time.Now 取时刻，放在 synctest 气泡里按假时钟走
func TestKeepWarmRefreshesQuotaOverview(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accounts := []string{"drain-a@example.com", "drain-b@example.com"}
		env := newDrainEnv(t, accounts, 1, 2)
		// plainModel 不是对话模型：预热不按它分类，只有主用模型供给会为它建立候选集
		const plainModel = "drain-plain-model"
		for _, accountID := range accounts {
			if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, []aistudio.Model{
				{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
				{ID: drainProModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
				{ID: plainModel, Methods: []string{"generateContent"}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		admin := env.runningAdmin()
		calls := countQuotaOverview(env.manager, nil)
		rowKeys := func(overview api.AdminQuotaOverview) []string {
			keys := make([]string, 0)
			for key, row := range quotaOverviewRows(overview) {
				if row.Total != 2 || row.Available != 2 {
					t.Fatalf("%s 的行 = %+v，期望 2 个账号都可用", key, row)
				}
				keys = append(keys, key)
			}
			slices.Sort(keys)
			return keys
		}
		// 第一个周期：供给为主用模型建立候选集，一览随后统计（在这个周期发起的预热之前）
		env.service.keepWarmPass(env.ctx, time.Now())
		overview, err := admin.QuotaOverview(env.ctx)
		if err != nil || calls() != 1 {
			t.Fatalf("keepWarm 一个周期后 = %+v, %v，统计 %d 次", overview, err, calls())
		}
		if got, want := rowKeys(overview), []string{"normal/" + drainProModel}; !slices.Equal(got, want) {
			t.Fatalf("keepWarm 一个周期后的一览 = %v，期望 %v", got, want)
		}
		// 等第一个周期发起的预热结束，再过 29 秒：下一个周期供给与一览都不重新统计
		env.manager.waitPrewarm()
		time.Sleep(primarySupplyInterval - time.Second)
		env.service.keepWarmPass(env.ctx, time.Now())
		if calls() != 1 {
			t.Fatalf("不满 30 秒的下一个周期不应重新统计一览，统计 %d 次", calls())
		}
		// 主用模型列表变化：供给在这个周期立即重新统计（为 plainModel 建立候选集），一览同一个周期跟着统计
		env.service.setPrimaryModels([]string{drainProModel, plainModel}, 10*time.Second)
		env.service.keepWarmPass(env.ctx, time.Now())
		overview, err = admin.QuotaOverview(env.ctx)
		if err != nil || calls() != 2 {
			t.Fatalf("主用模型列表变化后供给重新统计，一览应在同一个周期跟着统计：统计 %d 次，%v", calls(), err)
		}
		want := []string{"normal/" + drainProModel, "normal/" + plainModel, "normal/" + testRuntimeModel}
		slices.Sort(want)
		if got := rowKeys(overview); !slices.Equal(got, want) {
			t.Fatalf("主用模型列表变化后的一览 = %v，期望 %v（新主用模型与预热分类过的目录对话模型）", got, want)
		}
		env.manager.waitPrewarm()
	})
}

// overviewSeam 为按步给出统计结果的假统计
type overviewSeam struct {
	rows []aistudio.QuotaOverviewRow
	err  error
}

func (seam *overviewSeam) compute(now time.Time) (aistudio.QuotaOverview, error) {
	if seam.err != nil {
		return aistudio.QuotaOverview{}, seam.err
	}
	return aistudio.QuotaOverview{At: now.UTC(), Rows: append([]aistudio.QuotaOverviewRow(nil), seam.rows...)}, nil
}

// TestQuotaOverviewCarryForward 这次扫不到的（号池，模型）沿用上一次的行并带 as_of，统计时刻满 10 分钟后不再沿用；扫到但总数为 0 的
// 不显示也不沿用；号池规则版本变化时不沿用；候选集重新出现时用新数字、不再带 as_of
func TestQuotaOverviewCarryForward(t *testing.T) {
	env := newDrainEnv(t, []string{"drain-a@example.com"}, 1, 1)
	seam := &overviewSeam{}
	countQuotaOverview(env.manager, seam.compute)
	start := time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)
	modelA := aistudio.QuotaOverviewRow{Pool: aistudio.PoolScopeNormal, ModelID: "model-a", Total: 5, Available: 5}
	modelB := aistudio.QuotaOverviewRow{Pool: aistudio.PoolScopeNormal, ModelID: "model-b", Total: 3, Available: 1, Exhausted: 2,
		RecoverAt: start.Add(time.Hour), ExhaustedUntil: start.Add(time.Hour)}
	refresh := func(at time.Time, rows ...aistudio.QuotaOverviewRow) map[string]api.AdminQuotaOverviewModel {
		t.Helper()
		seam.rows = rows
		if !env.manager.refreshQuotaOverview(at, true) {
			t.Fatalf("%s 应统计", at)
		}
		return quotaOverviewRows(env.manager.quotaOverview.Load().overview)
	}
	rows := refresh(start, modelA, modelB)
	if len(rows) != 2 || rows["normal/model-b"].AsOf != (time.Time{}) {
		t.Fatalf("第一次 = %+v", rows)
	}
	rows = refresh(start.Add(30*time.Second), modelA)
	if got := rows["normal/model-b"]; got.Total != 3 || got.Exhausted != 2 || !got.AsOf.Equal(start) {
		t.Fatalf("扫不到的 model-b 应沿用并带 as_of，实际 %+v", rows)
	}
	rows = refresh(start.Add(quotaOverviewCarryMax-time.Second), modelA)
	if got := rows["normal/model-b"]; !got.AsOf.Equal(start) {
		t.Fatalf("不满 10 分钟仍应沿用，实际 %+v", rows)
	}
	rows = refresh(start.Add(quotaOverviewCarryMax), modelA)
	if _, ok := rows["normal/model-b"]; ok || len(rows) != 1 {
		t.Fatalf("满 10 分钟后不应再沿用，实际 %+v", rows)
	}
	// 重新出现时用新数字；之后扫到总数为 0（集还在但没有候选）时不显示，也不沿用
	at := start.Add(quotaOverviewCarryMax + time.Minute)
	fresh := modelB
	fresh.Available, fresh.Exhausted = 3, 0
	fresh.RecoverAt, fresh.ExhaustedUntil = time.Time{}, time.Time{}
	rows = refresh(at, modelA, fresh)
	if got := rows["normal/model-b"]; got.Available != 3 || got.AsOf != (time.Time{}) {
		t.Fatalf("重新出现的 model-b 应用新数字，实际 %+v", rows)
	}
	empty := aistudio.QuotaOverviewRow{Pool: aistudio.PoolScopeNormal, ModelID: "model-b"}
	rows = refresh(at.Add(time.Second), modelA, empty)
	if _, ok := rows["normal/model-b"]; ok {
		t.Fatalf("总数为 0 的行不应显示，实际 %+v", rows)
	}
	rows = refresh(at.Add(2*time.Second), modelA)
	if _, ok := rows["normal/model-b"]; ok {
		t.Fatalf("总数为 0 之后不应沿用旧数字，实际 %+v", rows)
	}
	// 候选集重新出现后被淘汰：沿用；号池规则版本变化后不沿用
	refresh(at.Add(3*time.Second), modelA, modelB)
	rows = refresh(at.Add(4 * time.Second))
	if len(rows) != 2 {
		t.Fatalf("两个模型都扫不到时应都沿用，实际 %+v", rows)
	}
	if !env.pool.SetUltraIncludePro(true) {
		t.Fatal("ULTRA_INCLUDE_PRO 切换应改变号池成员")
	}
	rows = refresh(at.Add(5*time.Second), modelA)
	if len(rows) != 1 || rows["normal/model-a"].AsOf != (time.Time{}) {
		t.Fatalf("号池规则变化后不应沿用，实际 %+v", rows)
	}
	// 索引不可用：保留上一次的缓存
	kept := env.manager.quotaOverview.Load()
	seam.err = aistudio.ErrQuotaOverviewUnavailable
	if env.manager.refreshQuotaOverview(at.Add(time.Hour), true) || env.manager.quotaOverview.Load() != kept {
		t.Fatal("索引不可用时应保留上一次的缓存")
	}
}

// TestQuotaOverviewAdminConversion 转换为接口结果：总数为 0 的行不出现，号池按普通、Pro、Ultra，模型按名称；没有的时间与新统计的
// as_of 省略；时间都是 UTC（Z 结尾），daily_reset 为太平洋时间次日零点的 UTC
func TestQuotaOverviewAdminConversion(t *testing.T) {
	pacific, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 23, 0, 5, 0, pacific)
	recover := now.Add(26 * time.Second)
	overview := aistudio.QuotaOverview{At: now.UTC(), Rows: []aistudio.QuotaOverviewRow{
		{Pool: aistudio.PoolScopeNormal, ModelID: "model-z", Total: 2, Available: 2},
		{Pool: aistudio.PoolScopeNormal, ModelID: "model-a", Total: 4, Available: 1, Cooling: 1, Exhausted: 1, Forbidden: 1,
			RecoverAt: recover, CoolingUntil: recover, ExhaustedUntil: aistudio.NextQuotaDay(now)},
		{Pool: aistudio.PoolScopeNormal, ModelID: "model-empty"},
		{Pool: aistudio.PoolScopeUltra, ModelID: "model-a", Total: 1, Available: 1},
		{Pool: aistudio.PoolScopePro, ModelID: "model-a", Total: 1, Other: 1, RecoverAt: recover},
	}}
	snapshot := newQuotaOverviewSnapshot(nil, overview, now, 0)
	encoded, err := json.Marshal(snapshot.overview)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"running":true,"generated_at":"2026-12-10T07:00:05Z","daily_reset":"2026-12-10T08:00:00Z","pools":[` +
		`{"pool":"normal","models":[` +
		`{"model":"model-a","total":4,"available":1,"cooling":1,"exhausted":1,"forbidden":1,"other":0,` +
		`"recover_at":"2026-12-10T07:00:31Z","cooling_until":"2026-12-10T07:00:31Z","exhausted_until":"2026-12-10T08:00:00Z"},` +
		`{"model":"model-z","total":2,"available":2,"cooling":0,"exhausted":0,"forbidden":0,"other":0}]},` +
		`{"pool":"pro","models":[{"model":"model-a","total":1,"available":0,"cooling":0,"exhausted":0,"forbidden":0,"other":1,` +
		`"recover_at":"2026-12-10T07:00:31Z"}]},` +
		`{"pool":"ultra","models":[{"model":"model-a","total":1,"available":1,"cooling":0,"exhausted":0,"forbidden":0,"other":0}]}]}`
	if string(encoded) != want {
		t.Fatalf("接口结果\n%s\n期望\n%s", encoded, want)
	}
	// 沿用的行带 as_of（UTC）
	carried := newQuotaOverviewSnapshot(snapshot, aistudio.QuotaOverview{At: now.Add(time.Minute).UTC()}, now.Add(time.Minute), 0)
	encoded, _ = json.Marshal(carried.overview)
	if !strings.Contains(string(encoded), `"as_of":"2026-12-10T07:00:05Z"`) || strings.Count(string(encoded), `"as_of"`) != 4 {
		t.Fatalf("沿用的行 = %s", encoded)
	}
}

// TestQuotaOverviewNotRunning 服务没有运行时为 {"running":false,"pools":[]}（pools 不为 null）；运行中还没有统计结果时 pools 为空数组；
// 进程级的管理端在生成服务的管理端不支持时同样按没有运行返回
func TestQuotaOverviewNotRunning(t *testing.T) {
	env := newDrainEnv(t, []string{"drain-a@example.com"}, 1, 1)
	admin := &runtimeAdmin{lifecycle: env.ctx, pool: env.pool, service: env.service, requests: env.requests, workers: env.manager}
	encode := func() string {
		t.Helper()
		overview, err := admin.QuotaOverview(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(overview)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	if got := encode(); got != `{"running":false,"pools":[]}` {
		t.Fatalf("服务没有运行时 = %s", got)
	}
	env.service.state.Store(serviceRunning)
	if got := encode(); got != `{"running":true,"pools":[]}` {
		t.Fatalf("还没有统计结果时 = %s", got)
	}
	seam := &overviewSeam{err: errors.New("不应调用")}
	countQuotaOverview(env.manager, seam.compute)
	env.service.state.Store(serviceStopped)
	if got := encode(); got != `{"running":false,"pools":[]}` {
		t.Fatalf("停止后 = %s", got)
	}
}

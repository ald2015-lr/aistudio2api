package app

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 号池额度一览（GET /api/quota/overview，见 aistudio.AccountPool.QuotaOverview）：keepWarm 与主用模型供给同一周期（约 30 秒）统计一次并缓存，
// 接口只读缓存，不在请求里扫描账户。
//
// 统计只读候选索引里已有的候选集（主用模型供给、请求的选号与预热的分类建立的规范集；预热把启用账户目录里的每个对话模型分类一次）：
// 索引作废（删除账户、通道或号池规则变化、Build 自动暂停与恢复、权益规则、目录恢复、补充池、没有候选的复查）或候选集被淘汰后，
// 还没有再被请求、也还没有再预热分类的模型扫不到。这些模型的上一次统计沿用最多 quotaOverviewCarryMax（带统计时刻
// as_of），免得一重建就从一览里消失、要等下一个请求或下一次预热才回来；号池规则变化时不沿用（账户换了号池，旧数字不再成立），集还在但已经没有
// 候选的也不沿用。索引不存在或已作废时（ErrQuotaOverviewUnavailable）保留上一次的缓存，下一个 keepWarm 周期（5 秒）再试

// quotaOverviewCarryMax 为扫不到的（号池，模型）沿用上一次统计的最长时间
const quotaOverviewCarryMax = 10 * time.Minute

// quotaOverviewKey 为一行的键：账户所在号池（分区）与模型
type quotaOverviewKey struct {
	pool  aistudio.PoolScope
	model string
}

// quotaOverviewRow 为缓存的一行：asOf 为这一行数字的统计时刻（沿用的行早于快照时刻）
type quotaOverviewRow struct {
	row  aistudio.QuotaOverviewRow
	asOf time.Time
}

// quotaOverviewSnapshot 为一次统计后的缓存：at 为统计时刻，ruleVersion 为统计前读到的号池规则版本，rows 只存总数大于 0 的行，
// overview 为转换好的接口结果
type quotaOverviewSnapshot struct {
	at          time.Time
	ruleVersion uint64
	rows        map[quotaOverviewKey]quotaOverviewRow
	overview    api.AdminQuotaOverview
}

// refreshQuotaOverview 在没有缓存、主用模型供给刚重新统计（supplyRefreshed）、距上次统计满 primarySupplyInterval、号池规则版本变化
// 或上一次索引不可用时重新统计（keepWarm 每个周期调用），返回这次是否得到新的结果。主用模型供给的统计会按需重建候选索引与主用模型的
// 候选集，放在它之后，索引作废后的第一次统计就能扫到主用模型
func (manager *accountWorkerManager) refreshQuotaOverview(now time.Time, supplyRefreshed bool) bool {
	version := manager.pool.PoolRuleVersion()
	previous := manager.quotaOverview.Load()
	if previous != nil && !supplyRefreshed && !manager.quotaOverviewRetry.Load() && now.Sub(previous.at) < primarySupplyInterval &&
		previous.ruleVersion == version {
		return false
	}
	compute := manager.quotaOverviewCompute
	if compute == nil {
		compute = manager.pool.QuotaOverview
	}
	overview, err := compute(now)
	if err != nil {
		// 索引还没有建立或已作废：保留上一次的缓存，下一个周期再试
		manager.quotaOverviewRetry.Store(true)
		return false
	}
	manager.quotaOverviewRetry.Store(false)
	manager.quotaOverview.Store(newQuotaOverviewSnapshot(previous, overview, now, version))
	return true
}

// newQuotaOverviewSnapshot 合并这次的统计与上一次的缓存：这次扫到的（号池，模型）用新数字（总数为 0 的不显示、不保存）；
// 没扫到的沿用上一次的行，前提是号池规则版本没变、那一行的统计时刻距现在不满 quotaOverviewCarryMax
func newQuotaOverviewSnapshot(
	previous *quotaOverviewSnapshot, overview aistudio.QuotaOverview, now time.Time, version uint64,
) *quotaOverviewSnapshot {
	snapshot := &quotaOverviewSnapshot{at: now, ruleVersion: version, rows: make(map[quotaOverviewKey]quotaOverviewRow, len(overview.Rows))}
	scanned := make(map[quotaOverviewKey]struct{}, len(overview.Rows))
	for _, row := range overview.Rows {
		key := quotaOverviewKey{pool: row.Pool, model: row.ModelID}
		scanned[key] = struct{}{}
		if row.Total > 0 {
			snapshot.rows[key] = quotaOverviewRow{row: row, asOf: now}
		}
	}
	if previous != nil && previous.ruleVersion == version {
		for key, row := range previous.rows {
			if _, fresh := scanned[key]; fresh || now.Sub(row.asOf) >= quotaOverviewCarryMax {
				continue
			}
			snapshot.rows[key] = row
		}
	}
	snapshot.overview = adminQuotaOverview(snapshot.at, snapshot.rows)
	return snapshot
}

// adminQuotaOverview 把缓存的行转换为接口结果：号池按普通、Pro、Ultra，模型按名称；时间都是 UTC，as_of 只在沿用的行上
func adminQuotaOverview(at time.Time, rows map[quotaOverviewKey]quotaOverviewRow) api.AdminQuotaOverview {
	result := api.AdminQuotaOverview{
		Running: true, GeneratedAt: at.UTC(), DailyReset: aistudio.NextQuotaDay(at).UTC(), Pools: []api.AdminQuotaOverviewPool{},
	}
	for _, pool := range []aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopePro, aistudio.PoolScopeUltra} {
		var models []api.AdminQuotaOverviewModel
		for key, cached := range rows {
			if key.pool != pool {
				continue
			}
			row := cached.row
			model := api.AdminQuotaOverviewModel{
				Model: row.ModelID, Total: row.Total, Available: row.Available, Cooling: row.Cooling, Exhausted: row.Exhausted,
				Forbidden: row.Forbidden, Other: row.Other,
				RecoverAt: quotaOverviewUTC(row.RecoverAt), CoolingUntil: quotaOverviewUTC(row.CoolingUntil),
				ExhaustedUntil: quotaOverviewUTC(row.ExhaustedUntil),
			}
			if cached.asOf.Before(at) {
				model.AsOf = cached.asOf.UTC()
			}
			models = append(models, model)
		}
		if len(models) == 0 {
			continue
		}
		slices.SortFunc(models, func(left, right api.AdminQuotaOverviewModel) int { return strings.Compare(left.Model, right.Model) })
		result.Pools = append(result.Pools, api.AdminQuotaOverviewPool{Pool: pool.String(), Models: models})
	}
	return result
}

// quotaOverviewUTC 返回 UTC 时间，零值保持零值（JSON 省略）
func quotaOverviewUTC(at time.Time) time.Time {
	if at.IsZero() {
		return time.Time{}
	}
	return at.UTC()
}

// clearQuotaOverview 清空缓存（生成服务停止时：统计的是运行中的候选索引，停止后不再成立）
func (manager *accountWorkerManager) clearQuotaOverview() {
	manager.quotaOverview.Store(nil)
	manager.quotaOverviewRetry.Store(false)
}

// QuotaOverview 返回号池额度一览（GET /api/quota/overview）：服务没有运行时 running 为 false，运行中还没有统计结果时 pools 为空；
// 只读缓存（原子读取），不碰账户池
func (admin *runtimeAdmin) QuotaOverview(context.Context) (api.AdminQuotaOverview, error) {
	if !admin.service.Running() {
		return api.AdminQuotaOverview{Pools: []api.AdminQuotaOverviewPool{}}, nil
	}
	snapshot := admin.workers.quotaOverview.Load()
	if snapshot == nil {
		return api.AdminQuotaOverview{Running: true, Pools: []api.AdminQuotaOverviewPool{}}, nil
	}
	return snapshot.overview, nil
}

// QuotaOverview 转给当前生成服务的管理端（见 runtimeAdmin.QuotaOverview）；管理端不支持时按服务没有运行返回
func (manager *runtimeManager) QuotaOverview(ctx context.Context) (api.AdminQuotaOverview, error) {
	if admin, ok := manager.generation().admin.(api.QuotaOverviewService); ok {
		return admin.QuotaOverview(ctx)
	}
	return api.AdminQuotaOverview{Pools: []api.AdminQuotaOverviewPool{}}, nil
}

// 管理接口经进程级的 runtimeManager 转给当前生成服务：号池额度一览靠它实现 api.QuotaOverviewService（否则 404）
var (
	_ api.QuotaOverviewService = (*runtimeManager)(nil)
	_ api.QuotaOverviewService = (*runtimeAdmin)(nil)
)

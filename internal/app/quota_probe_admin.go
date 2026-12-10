package app

import (
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 额度试探的管理页状态（状态接口的 quota_probe，见 api.AdminQuotaProbe）。与模型过载相同，只放状态变化时才改变的字段：剩余时间由页面
// 按 until 与服务端时钟换算；进入学习期、退出学习期、暂停与解除时观察方标记一次状态推送（quota_probe_watch.go），按内容去重

// quotaProbeAdminKeyLimit 为状态里最多列出的键数
const quotaProbeAdminKeyLimit = 20

// quotaProbeAdminStatus 返回状态接口的额度试探部分：服务没有运行、功能关闭（QUOTA_PROBE_LIMIT=0）或没有学习期与暂停中的键时为 nil
func (service *trackedService) quotaProbeAdminStatus(running bool) *api.AdminQuotaProbe {
	guard := service.quotaProbe
	if !running || guard == nil {
		return nil
	}
	limit := guard.limitValue()
	if limit <= 0 {
		return nil
	}
	statuses := guard.snapshot()
	if len(statuses) == 0 {
		return nil
	}
	if len(statuses) > quotaProbeAdminKeyLimit {
		statuses = statuses[:quotaProbeAdminKeyLimit]
	}
	result := &api.AdminQuotaProbe{Limit: limit, Keys: make([]api.AdminQuotaProbeKey, 0, len(statuses))}
	for _, status := range statuses {
		state := status.state
		if state == "expired" {
			// 暂停已到期、等下一个请求试探：页面按 until 与服务端时钟判断
			state = "paused"
		}
		scope := status.key.partition.String()
		if scope == "" {
			scope = "all"
		}
		result.Keys = append(result.Keys, api.AdminQuotaProbeKey{
			Pool: quotaProbePoolOf(status.key.partition), Scope: scope, Model: status.key.model, State: state,
			Since: status.since, Until: status.until, Level: status.level, Streak: status.streak, Inflight: status.inflight,
			Blocked: service.quotaWatch.segmentBlocked(status.key),
		})
	}
	return result
}

// quotaProbePoolOf 返回请求范围对应的入口：/pro、/ultra，其余（不限号池、普通号池、普通与 Ultra 号池）为默认地址 normal，与日志的号池标签相同
func quotaProbePoolOf(scope aistudio.PoolScope) string {
	switch scope {
	case aistudio.PoolScopePro:
		return "pro"
	case aistudio.PoolScopeUltra:
		return "ultra"
	default:
		return "normal"
	}
}

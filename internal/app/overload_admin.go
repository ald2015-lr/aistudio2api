package app

import (
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 模型过载快速失败与刹车的管理页状态（状态接口的 model_overload，见 api.AdminModelOverload）。
//
// 只放状态变化时才改变的字段：键的开始与恢复时刻、级别、本段拒绝数与试探数、最近一小时的计数；剩余时间由页面按恢复时刻与服务端时钟换算，
// 不放进状态。管理页的集中推送（admin_feed.go）按去掉生成时刻后的 JSON 比较，状态没有变化时不重发；刹车成立、延长、解除与设置变化时
// 守卫标记一次状态（overloadGuard.finishLines），被拒绝、快速失败的请求随请求事件一起标记，不另开每个连接的推送

// overloadAdminStatus 返回状态接口的模型过载部分：功能关闭（两项设置都为 0）或服务没有运行时为 nil（状态接口省略）
func (service *trackedService) overloadAdminStatus(running bool) *api.AdminModelOverload {
	if !running {
		return nil
	}
	return service.overloadGuard().adminStatus()
}

// adminStatus 把守卫的状态快照（overloadGuard.snapshot）映射为状态接口的结构；功能关闭时为 nil
func (guard *overloadGuard) adminStatus() *api.AdminModelOverload {
	status, ok := guard.snapshot()
	if !ok {
		return nil
	}
	result := &api.AdminModelOverload{
		Retry: status.retry, Pause: status.pause.String(),
		Hour: api.AdminModelOverloadHour{
			Trips: status.hour.trips, Rejected: status.hour.rejected, FastFailed: status.hour.fastFailed, Exhausted: status.hour.exhausted,
		},
	}
	if status.maxPause > 0 {
		result.MaxPause = status.maxPause.String()
	}
	for _, key := range status.keys {
		result.Keys = append(result.Keys, api.AdminModelOverloadKey{
			Partition: overloadPartitionOf(key.partition).String(), Model: key.model, State: key.state,
			Since: key.since, Until: key.until, Level: key.level, Rejected: key.rejected, Probes: key.probes,
		})
	}
	return result
}

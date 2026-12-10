package api

import (
	"context"
	"net/http"
	"time"
)

// QuotaOverviewService 由支持号池额度一览的管理端实现（GET /api/quota/overview）；没有实现时接口返回 404
type QuotaOverviewService interface {
	QuotaOverview(context.Context) (AdminQuotaOverview, error)
}

// AdminQuotaOverview 为号池额度一览：按账户所在号池与模型统计候选账号此刻的额度状态，keepWarm 约每 30 秒统计一次（与主用模型供给同一周期），
// 接口只读缓存。Running 为生成服务是否在运行（没有运行时 Pools 为空）；GeneratedAt 为统计时刻，DailyReset 为下一次每日限额恢复
// （太平洋时间零点），还没有统计结果时都省略。时间都是 UTC
type AdminQuotaOverview struct {
	Running     bool                     `json:"running"`
	GeneratedAt time.Time                `json:"generated_at,omitzero"`
	DailyReset  time.Time                `json:"daily_reset,omitzero"`
	Pools       []AdminQuotaOverviewPool `json:"pools"` // 从不为 null
}

// AdminQuotaOverviewPool 为一个号池的各模型。Pool 为账户所在号池（分区）：normal、pro、ultra；不是请求入口（ULTRA_EXCLUSIVE=false 时
// 默认地址的请求同时用普通与 Ultra 号池的账户）
type AdminQuotaOverviewPool struct {
	Pool   string                    `json:"pool"`
	Models []AdminQuotaOverviewModel `json:"models"`
}

// AdminQuotaOverviewModel 为一个（号池，模型）的候选账号（启用、就绪、在号池里、有启用的通道支持该模型）：Total 为其余五项之和；
// Available 为没有冷却的（含正在忙的）；Cooling 为分钟限额与限流冷却；Exhausted 为当天的每日限额用完；Forbidden 为 403 无权限或需要
// 验证账号的暂停；Other 为其他短暂冷却（疑似登录失效等待复核、暂时故障）。类别按决定账户恢复时间的那一条冷却。RecoverAt 为冷却中的
// 候选最早的恢复时间，CoolingUntil、ExhaustedUntil 为冷却、用尽两类各自最早的恢复时间，没有时省略
type AdminQuotaOverviewModel struct {
	Model          string    `json:"model"`
	Total          int       `json:"total"`
	Available      int       `json:"available"`
	Cooling        int       `json:"cooling"`
	Exhausted      int       `json:"exhausted"`
	Forbidden      int       `json:"forbidden"`
	Other          int       `json:"other"`
	RecoverAt      time.Time `json:"recover_at,omitzero"`
	CoolingUntil   time.Time `json:"cooling_until,omitzero"`
	ExhaustedUntil time.Time `json:"exhausted_until,omitzero"`
	// AsOf 只有沿用上一次统计的行（候选集已不在索引里，最多 10 分钟）才有：这一行数字的统计时刻
	AsOf time.Time `json:"as_of,omitzero"`
}

// registerQuotaOverview 注册号池额度一览的路由（在 /api/ 的管理认证之后）
func (s *server) registerQuotaOverview(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/quota/overview", s.handleQuotaOverview)
}

// handleQuotaOverview 返回号池额度一览；管理端没有实现 QuotaOverviewService 时返回 404
func (s *server) handleQuotaOverview(w http.ResponseWriter, r *http.Request) {
	service, ok := s.config.Admin.(QuotaOverviewService)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "not_found", "Quota overview is not supported")
		return
	}
	overview, err := service.QuotaOverview(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	if overview.Pools == nil {
		overview.Pools = []AdminQuotaOverviewPool{}
	}
	writeJSON(w, http.StatusOK, overview)
}

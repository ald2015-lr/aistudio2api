package app

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 管理页与状态接口里的需要登录记录（见 auth_required.go）：账户行的记录（AdminAccount.auth_record）、状态接口的计数与后台复核
// （AdminStatus.auth_records）、记录列表与一键解除（GET /api/accounts/auth-records、POST /api/accounts/auth-records/clear）

// adminAuthRecord 投影一条记录；restoreAt 为本代生成服务按记录恢复的时刻（早于它的为重启前已判定）
func adminAuthRecord(entry authRequiredEntry, restoreAt time.Time) api.AdminAuthRecord {
	return api.AdminAuthRecord{
		Kind: entry.Kind, Basis: entry.Basis, Evidence: entry.Evidence, Source: entry.Source, Page: entry.Page,
		At: entry.At, FirstAt: entry.FirstAt, Count: entry.Count, Restored: authRecordRestored(entry, restoreAt),
		ReviewAt: entry.ReviewAt, Reviews: entry.Reviews, Message: entry.Message,
	}
}

// noteAuthRecordsChanged 在需要登录记录或账户的需要登录保持变了之后调用（标记、清除、后台复核的结论、一键解除、启动恢复）：标记管理页
// 集中推送的状态（auth_records）与账户列表（auth_record，以及挂上、撤下保持带来的状态变化）有变化（见 admin_feed.go），由推送协程
// 按节拍构建、有变化才推送。只置标记、非阻塞唤醒，不在调用方的协程与锁里整理全部账户，持有 authRecordMu 等锁时也可以调用；没有管理页
// 连接时不构建。账户列表两次构建至少隔约 1 秒，一键解除之后开着的管理页约 1 秒内看到变化（发起解除的页面另外重读一次）
func (service *trackedService) noteAuthRecordsChanged() {
	if service == nil {
		return
	}
	service.requests.noteAdminFeed(feedStatus | feedAccounts)
}

// markAuthRecords 给账户列表填上需要登录记录（AdminAccount.AuthRecord）；没有记录的账户不动。账户少时逐个查（单个账户的管理视图），
// 否则取一次全部记录
func (service *trackedService) markAuthRecords(accounts []api.AdminAccount) {
	if service == nil || service.authRequired == nil || len(accounts) == 0 {
		return
	}
	if len(accounts) <= 4 {
		for index := range accounts {
			if entry, ok := service.authRequired.entryOf(accounts[index].ID); ok {
				record := adminAuthRecord(entry, service.authRestoreAt)
				accounts[index].AuthRecord = &record
			}
		}
		return
	}
	entries := service.authRequired.entries()
	if len(entries) == 0 {
		return
	}
	for index := range accounts {
		if entry, ok := entries[accounts[index].ID]; ok {
			record := adminAuthRecord(entry, service.authRestoreAt)
			accounts[index].AuthRecord = &record
		}
	}
}

// authRecordsStatus 返回状态接口的需要登录记录与后台复核（见 api.AdminAuthRecords）；没有记录、最近一小时也没有复核结论且没有进行中的
// 复核时为空
func (service *trackedService) authRecordsStatus() *api.AdminAuthRecords {
	if service == nil || service.authRequired == nil {
		return nil
	}
	now := time.Now()
	stats := service.authRequired.stats(now, service.authRestoreAt)
	review := service.authReview.snapshot()
	if stats.login+stats.parked == 0 && review.recent.empty() && review.running == 0 {
		return nil
	}
	// 停放的疑似里本次运行内仍是需要登录的（接口证据等，重启后才停放）与停用的（启用后才停放）：按停放的记录一次加锁查账户池；
	// 到期待复核里此刻不可调度的（复核排在前面）：按到期的记录一次加锁查账户池
	split := service.parkedSplit()
	_, blocked := service.authReviewBacklog(now)
	return &api.AdminAuthRecords{
		Login: stats.login, Parked: stats.parked, ParkedAuthRequired: min(split.authRequired, stats.parked),
		ParkedDisabled: min(split.disabled, stats.parked), RestoredLogin: stats.restoredLogin, RestoredParked: stats.restoredParked,
		ReviewDue: stats.reviewDue, ReviewDueBlocked: min(blocked, stats.reviewDue), ReviewRunning: review.running,
		NextRound: review.nextRound, PauseReason: review.pauseReason,
		Recovered1h: review.recent.recovered, LoginPage1h: review.recent.loginPage, Challenge1h: review.recent.challenge,
		StillAPI1h: review.recent.unauthorized, OrgDisabled1h: review.recent.orgDisabled, Failed1h: review.recent.failed,
		Skipped1h: review.recent.skipped,
	}
}

// AuthRecords 返回需要登录记录列表，按最近一次从新到旧（同一时刻按账户 ID）
func (admin *runtimeAdmin) AuthRecords(context.Context) ([]api.AdminAuthRecordEntry, error) {
	result := make([]api.AdminAuthRecordEntry, 0)
	if admin.service == nil {
		return result, nil
	}
	entries := admin.service.authRequired.entries()
	if len(entries) == 0 {
		return result, nil
	}
	accountIDs := make([]string, 0, len(entries))
	for accountID := range entries {
		accountIDs = append(accountIDs, accountID)
	}
	labels := admin.pool.Labels(accountIDs)
	for _, accountID := range accountIDs {
		label := labels[accountID]
		if label == "" {
			label = accountID
		}
		result = append(result, api.AdminAuthRecordEntry{
			ID: accountID, Label: label, AdminAuthRecord: adminAuthRecord(entries[accountID], admin.service.authRestoreAt),
		})
	}
	sortAuthRecordEntries(result)
	return result, nil
}

// sortAuthRecordEntries 按最近一次从新到旧排列，同一时刻按账户 ID
func sortAuthRecordEntries(entries []api.AdminAuthRecordEntry) {
	slices.SortFunc(entries, func(left, right api.AdminAuthRecordEntry) int {
		if order := right.At.Compare(left.At); order != 0 {
			return order
		}
		return strings.Compare(left.ID, right.ID)
	})
}

// ClearAuthRecords 按管理页的一键解除清除需要登录记录：按指定账户（只去掉首尾空白，匹配不区分大小写）、全部、记录时间范围、种类与是否
// 重启前已判定筛选（可组合，如最近 6 小时标记的、只要重启前已判定的）；解除后需要重新登录的账户撤下保持、需要登录的启用账户按认证状态
// 恢复就绪，停放的恢复正常排序（仍然失效的下次使用时重新判定）。dry_run 只返回将解除的记录数、其中重启前已判定的个数与此刻需要登录、
// 将恢复的启用账户数。选择条件都没有、种类不认识时按无效请求返回 400。解除后写一行持久日志
func (admin *runtimeAdmin) ClearAuthRecords(_ context.Context, input api.AuthRecordsClearInput) (api.AuthRecordsClearResult, error) {
	accountIDs := make([]string, 0, len(input.AccountIDs))
	for _, accountID := range input.AccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			accountIDs = append(accountIDs, accountID)
		}
	}
	input.AccountIDs = accountIDs
	if !input.Selective() {
		return api.AuthRecordsClearResult{}, &adminOperationError{
			status: http.StatusBadRequest, code: "invalid_request", message: "需要 account_ids、all、since、until 或 restored_only",
		}
	}
	if input.Kind != "" && input.Kind != authKindLogin && input.Kind != authKindSuspect {
		return api.AuthRecordsClearResult{}, &adminOperationError{
			status: http.StatusBadRequest, code: "invalid_request", message: "kind 只能是 login、suspect 或省略",
		}
	}
	service := admin.service
	if service == nil {
		return api.AuthRecordsClearResult{}, nil
	}
	filter := authClearFilter{
		kind: input.Kind, since: input.Since, until: input.Until, restoredOnly: input.RestoredOnly, restoreAt: service.authRestoreAt,
	}
	if !input.All {
		filter.accountIDs = accountIDs
	}
	selected := service.authRequired.selectForClear(filter)
	if input.DryRun {
		released := 0
		if len(selected) > 0 && admin.pool != nil {
			for _, reason := range admin.pool.UnschedulableSet(selected) {
				if reason == unschedulableAuthRequired {
					released++
				}
			}
		}
		restored := service.authRequired.restoredAmong(selected, service.authRestoreAt)
		return api.AuthRecordsClearResult{Cleared: len(selected), Restored: restored, Released: released}, nil
	}
	cleared, restored, released := service.forgetAuthRecords(selected)
	if cleared > 0 && admin.requests != nil {
		admin.requests.logDurable("auth", "INFO", fmt.Sprintf(
			"已解除需要重新登录记录 | 范围=%s | 种类=%s | 解除=%d | 其中重启前已判定=%d | 恢复就绪=%d",
			authClearScopeText(input), authClearKindText(input.Kind), cleared, restored, released,
		))
	}
	return api.AuthRecordsClearResult{Cleared: cleared, Restored: restored, Released: released}, nil
}

// authClearScopeText 返回解除日志里的“范围=”：全部、指定账户 N 个、重启前已判定、自 <RFC3339>、至 <RFC3339>（可组合，以“、”连接）
func authClearScopeText(input api.AuthRecordsClearInput) string {
	parts := make([]string, 0, 4)
	if input.All {
		parts = append(parts, "全部")
	} else if len(input.AccountIDs) > 0 {
		parts = append(parts, fmt.Sprintf("指定账户 %d 个", len(input.AccountIDs)))
	}
	if input.RestoredOnly {
		parts = append(parts, "重启前已判定")
	}
	if !input.Since.IsZero() {
		parts = append(parts, "自 "+input.Since.UTC().Format(time.RFC3339))
	}
	if !input.Until.IsZero() {
		parts = append(parts, "至 "+input.Until.UTC().Format(time.RFC3339))
	}
	return strings.Join(parts, "、")
}

// authClearKindText 返回解除日志里的“种类=”
func authClearKindText(kind string) string {
	switch kind {
	case authKindLogin:
		return "需要重新登录"
	case authKindSuspect:
		return "停放的疑似"
	default:
		return "两种"
	}
}

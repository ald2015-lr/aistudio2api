package app

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 试用档记录（订阅不含此模型，见 aistudio/plan_limits.go）在请求路径、启动与管理页的接入
//
// 生成请求遇到 403 “Your Google AI subscription does not include access to this model.”（planLimitedDenied）时，TRIAL_PLAN_MODE 不是 off：
// 按“号 × 模型 × 通道”写试用档记录（有把握 7 天，没把握先挡 1 小时），照常登记 403 无权限账户（管理页列表；迟到、记录没写的不登记），
// 不进号池级 403 判定、不计多模型连续 403 的整户暂停、不走单模型 403 的阶梯冷却；本请求按已冷却换号（不计连续失败上限、不退避，只受
// 每请求换号硬上限约束），同号另一通道可用时照现有规则在那里再试一次。TRIAL_PLAN_MODE=off 时这句 403 照旧走阶梯冷却与号池级判定，
// 记录照记、不挡。
// 带图 Interaction 请求的这句 403 照带图规则处理（不写记录、不冷却，结局按上游 403 的口径 503，不按图片被拒的 400），带文件绑定的请求
// 不进这个分支。模型在这个入口只剩试用档号能接时请求立刻按 404 结束（不发给 Google），同一请求学到之后没有可派的号同样 404（见
// generateForModel 的 planEnd，在不在列与模型列表同口径，见 planEntryListed）；MODEL_FALLBACKS 对它照常改用、跳过只剩试用档的目标（见
// model_fallback.go 与 planLimitedEndReason）；公开 API 的别名目录补上这类模型（AliasModels），带 long-、full- 前缀或后缀的写法口径相同。
// 启动时（以及集群迁入时）从 403 登记播种（seedPlanLimits），清除见 ClearPlanLimits 与 ClearPermissionDenied；重新登录、换认证文件、
// 管理页验证都不清试用档记录

// planLimitedActive 判断这次 403 按试用档处理：原文是“订阅不含此模型”，TRIAL_PLAN_MODE 不是 off
func (service *trackedService) planLimitedActive(err error) bool {
	return err != nil && service != nil && service.pool.PlanLimitsActive() && planLimitedDenied(err.Error())
}

// planLimitedEndReason 为模型在这个入口只因试用档记录没有账户能接（见 aistudio.NoServingAccountError 的 PlanLimited 与
// aistudio.AccountPool.ModelPlanLimitedIn）时 MODEL_FALLBACKS 写进日志的原因：源模型触发改用（用户第 3 问 A）与目标被跳过都用它
const planLimitedEndReason = "号池里没有订阅含此模型的账户"

// extraPlanLimited 判断默认地址借用补充池服务付费模型（EXTRA_POOL、EXTRA_POOL_DEFAULT_PAID）时，补充池里能接这个模型普通生成的账户都只因
// 试用档记录接不了（TRIAL_PLAN_MODE=off 时总为假）。请求号池自己的核对（aistudio.NoCandidateReport）只看本路由的账户，默认地址的模型列表
// 却合并了补充池：这时没有候选按试用档说明（MarkPlanLimited），MODEL_FALLBACKS 照样改用。只在错误路径上调用
func (service *trackedService) extraPlanLimited(ctx context.Context, modelID string) bool {
	return service.extraDefaultPaidFor(ctx) && service.pool.ModelPlanLimitedIn(aistudio.PoolScopeExtra, modelID)
}

// planEntryListed 判断同一请求学到试用档记录之后，模型是否仍在这个入口的模型列表里（与 Models 同口径）：请求号池自己的核对（report）列出，
// 或者默认地址借用补充池服务付费模型（EXTRA_POOL_DEFAULT_PAID，这个请求可以借用）时补充池的号池仍能接这个模型的普通生成（默认地址的列表
// 合并了补充池，见 mergeEligibleModels；补充池里还有付费号，此刻忙、冷却或这次请求里已失败都算）。仍在列时不按 404 结束（照旧按那次 403，
// 本请求有过额度失败时按额度不足的 429），不在列（入口里已没有可派的号）才按 404 结束，见 generateForModel 的 planEnd 与换号次数用完处。
// 只在错误路径上调用
func (service *trackedService) planEntryListed(ctx context.Context, report aistudio.NoCandidateReport, modelID string, borrow *extraPlan) bool {
	return report.ModelListed || borrow != nil && borrow.eligible && service.extraDefaultPaidFor(ctx) &&
		service.pool.ModelGenerationServableIn(aistudio.PoolScopeExtra, modelID)
}

// AliasModels 返回公开 API 解析模型名（后缀、long-、full- 前缀，见 api 的 aliasCatalog）用的目录：模型列表（Models）之外，按目录顺序补上在这个
// 入口只因试用档记录不在列的模型（可用通道按不看记录时计算，见 aistudio.AccountPool.PlanLimitedModelsIn；默认地址借用补充池服务付费模型时
// 补充池的同样补上），已在列表里的模型不变。带前缀或后缀的写法因此照样解析到目录模型，进入选号按试用档的 404 返回、照常触发 MODEL_FALLBACKS，
// 与不带前缀的写法相同（原先解析不到、原样转发，得到通用的模型不存在 404，也不改用）。TRIAL_PLAN_MODE=off 或没有记录时与 Models 相同
func (service *trackedService) AliasModels(ctx context.Context) ([]aistudio.Model, error) {
	models, err := service.Models(ctx)
	if err != nil {
		return nil, err
	}
	snapshot := service.modelSnapshot()
	limited := service.pool.PlanLimitedModelsIn(aistudio.PoolScopeFromContext(ctx), snapshot)
	if service.extraDefaultPaidFor(ctx) {
		limited = mergeEligibleModels(snapshot, limited, service.pool.PlanLimitedModelsIn(aistudio.PoolScopeExtra, snapshot))
	}
	return withPlanLimitedModels(snapshot, models, limited), nil
}

// PlanLimitedModelError 返回模型（request.Model，目录模型 ID）在这个入口只因试用档记录不在模型列表里时，普通生成请求会得到的 404
// （aistudio.NoServingAccountError，PlanLimited，对外为试用档的说明，与 generateForModel 选号没有候选时同口径；默认地址借用补充池时补充池里
// 能接的号都只因试用档接不了也算）。模型在列、不在别名目录（不存在，调用方照模型不存在处理）、TRIAL_PLAN_MODE=off、没有记录，或这个请求会交给
// MODEL_FALLBACKS 改用（正式请求会改用到目标，见 modelFallbackPending）时为 nil。只读：不选号、不写模型通道记忆、不发上游、不写日志。
// 公开 API 的 Anthropic 预热（max_tokens 为 0，见 api 的 writeAnthropicWarmup）用它与正式请求给出同一结局：别名目录补上了这类模型
// （AliasModels），只看别名目录时预热按 200 返回，同一模型的正式请求却立刻 404
func (service *trackedService) PlanLimitedModelError(ctx context.Context, request aistudio.GenerateRequest) error {
	if !service.pool.PlanLimitsActive() {
		return nil
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	request.Model = modelID
	listed := func(models []aistudio.Model) bool {
		return slices.ContainsFunc(models, func(model aistudio.Model) bool { return model.ID == modelID })
	}
	if models, err := service.Models(ctx); err != nil || listed(models) {
		return nil
	}
	if aliased, err := service.AliasModels(ctx); err != nil || !listed(aliased) {
		return nil
	}
	if service.modelFallbackPending(ctx, request, "", nil) {
		return nil
	}
	scope := aistudio.PoolScopeFromContext(ctx)
	noServing := aistudio.NewNoServingAccountError(
		service.pool.NoCandidateReport(aistudio.AccountSelection{ModelID: modelID, Method: "generateContent", Pool: scope}), time.Now())
	if !noServing.Listed && !noServing.PlanLimited && service.extraPlanLimited(ctx, modelID) {
		noServing.MarkPlanLimited("补充池=只因试用档接不了")
	}
	if noServing.Listed || !noServing.PlanLimited {
		return nil
	}
	return noServing
}

// withPlanLimitedModels 把只因试用档记录不在列的模型（limited）按目录顺序补进模型列表（models）：已在列表里的模型原样保留（默认地址上一个号池
// 只因试用档不在列、另一个号池列出它时，不把前者不看记录时的通道并进来）；没有要补的时原样返回 models（见 mergeEligibleModels）
func withPlanLimitedModels(catalog []aistudio.Model, models []aistudio.Model, limited []aistudio.Model) []aistudio.Model {
	limited = slices.DeleteFunc(slices.Clone(limited), func(model aistudio.Model) bool {
		return slices.ContainsFunc(models, func(listed aistudio.Model) bool { return listed.ID == model.ID })
	})
	return mergeEligibleModels(catalog, models, limited)
}

// planLadderCooldown 判断冷却是这句 403 写下的单模型阶梯冷却（原因以 forbiddenModelReasonPrefix 开头、含订阅不含此模型的原文）：
// 启动播种与从 off 切回 learn 时只删这一种
func planLadderCooldown(_ string, cooldown aistudio.CooldownState) bool {
	return strings.HasPrefix(cooldown.Reason, forbiddenModelReasonPrefix) && planLimitedDenied(cooldown.Reason)
}

// applyPlanLimited 处理生成本身返回的“订阅不含此模型”（applyModelDenied 在号池级 403 判定之前分流，调用方已判断 planLimitedActive）：
// 写试用档记录、登记 403 无权限账户；本请求按已冷却换号（outcome 设 cooled 与 exclude，不设 modelForbidden：不计连续失败上限），
// 同号另一通道可用时放回候选在那里再试一次（默认按通道分开记）。迟到的 403（租约取得之后清除过、目录或权益已变，记录没写）不登记：
// 登记的最近一次被拒晚于清除时间，启动播种会把刚清掉（或旧权益下）的这一格又种回来。写了记录时设 planLearned：之后的选号没有候选、
// 入口里已没有可派的号时按 404 结束（见 generateForModel 的 planEnd），不把这次 403 当结果
func (service *trackedService) applyPlanLimited(
	lease *aistudio.AccountLease, accountID string, accountLabel string, modelID string, message error,
	deniedRequest func() *permissionDeniedRequest, otherChannel func() bool,
) modelDeniedOutcome {
	var outcome modelDeniedOutcome
	learned, err := service.learnPlanLimit(lease, accountID, accountLabel, modelID)
	if learned.Skip == "" {
		service.recordPermissionDenied(accountID, modelID, lease.Channel(), message.Error(), time.Now(), deniedRequest())
	}
	if err != nil {
		outcome.stateErrs = append(outcome.stateErrs, err)
		return outcome
	}
	outcome.cooled = true
	outcome.planLearned = learned.Written
	if otherChannel != nil && otherChannel() {
		outcome.otherChannel = true
	} else {
		outcome.exclude = true
	}
	return outcome
}

// learnPlanLimit 按租约写一次试用档记录并写日志（TRIAL_PLAN_MODE=off 时同样调用：记录照记、不挡）：写入时一行 WARN“账号订阅不含此模型”，
// 迟到的 403（租约取得之后目录或权益变了、清除过）一行 INFO；上游异常保险触发时另写一行 WARN（只写计数与模型）。写入时排一次模型目录推送
// （见 TestPlanLearnPublishesModels）
func (service *trackedService) learnPlanLimit(
	lease *aistudio.AccountLease, accountID string, accountLabel string, modelID string,
) (aistudio.PlanLearn, error) {
	learned, err := service.pool.LearnPlanLimit(accountID, modelID, lease.Channel(), lease.ModelAccessGeneration(), lease.CheckedAt(), time.Now())
	if err != nil || service.requests == nil {
		return learned, err
	}
	if !learned.Written {
		service.requests.log(accountLabel, "INFO", fmt.Sprintf(
			"账号订阅不含此模型，未写记录 | 模型=%s | 通道=%s | 原因=%s", modelID, lease.Channel(), learned.Skip,
		))
		return learned, nil
	}
	until := "复查关闭"
	if !learned.Until.IsZero() {
		until = learned.Until.Format(time.RFC3339)
	}
	basis := "没把握"
	if learned.Confident {
		basis = "有把握"
	}
	if learned.Guarded {
		basis += "（上游异常保险期间只挡 1 小时）"
	}
	suffix := ""
	if !service.pool.PlanLimitsActive() {
		suffix = " | 未生效（TRIAL_PLAN_MODE=off）"
	}
	service.requests.log(accountLabel, "WARN", fmt.Sprintf(
		"账号订阅不含此模型 | 模型=%s | 通道=%s | 挡到=%s | 依据=%s%s", modelID, lease.Channel(), until, basis, suffix,
	))
	if guard := learned.Guard; guard != nil {
		kind := "撤回窗口内新写的记录"
		if guard.Second {
			kind = "24 小时内第二次触发，有把握的号照常记，只撤回没把握的"
		}
		service.requests.log("service", "WARN", fmt.Sprintf(
			"试用档上游异常保险触发 | 模型=%s | 10 分钟内学到=%d 个账号 | 其中 24 小时内成功过=%d | %s=%d 条改为 1 小时暂挡 | 之后到 %s 只挡 1 小时",
			guard.Model, guard.Accounts, guard.Succeeded, kind, guard.Reverted, guard.Until.Format(time.RFC3339),
		))
	}
	// 模型页的“试用档实测不可用”“可接 / 试用档不派”只随模型目录推送更新：写了记录就排一次合并推送（只推给管理页，不发出站请求）
	service.publishModelAccess()
	return learned, nil
}

// learnPlanLimitOff 为 TRIAL_PLAN_MODE=off 时这句 403 的试用档记录（照记、不挡；403 登记与阶梯冷却照旧，见 applyModelDenied）：迟到的 403
// 不写记录，登记却已照写（与改动前相同），这时把账户的最近一次清除时间推到登记时刻 recordedAt，免得启动播种把它种回（见 aistudio 的
// VoidPlanDenial）
func (service *trackedService) learnPlanLimitOff(
	lease *aistudio.AccountLease, accountID string, accountLabel string, modelID string, recordedAt time.Time,
) {
	learned, err := service.learnPlanLimit(lease, accountID, accountLabel, modelID)
	if err != nil || learned.Skip == "" {
		return
	}
	_, _ = service.pool.VoidPlanDenial(accountID, recordedAt)
}

// planLimitSucceeded 账户在模型这个通道上请求成功（checkedAt 为租约取得时刻）：清掉这一格的试用档记录（租约早于最近一次被拒的不清），
// 清掉时写一行 INFO。没有记录时只取一次账户池锁
func (service *trackedService) planLimitSucceeded(accountID string, modelID string, channel aistudio.Channel, checkedAt time.Time) {
	if service == nil || service.pool == nil {
		return
	}
	cleared, err := service.pool.PlanLimitSucceeded(accountID, modelID, channel, checkedAt)
	if err != nil || !cleared || service.requests == nil {
		return
	}
	service.requests.log(accountID, "INFO", fmt.Sprintf("请求成功，清除试用档记录 | 模型=%s | 通道=%s", modelID, channel))
	service.publishModelAccess()
}

// planSeedCounts 为启动播种（seedPlanLimits）的汇总计数
type planSeedCounts struct {
	accounts, written, short, recheck, existing, cleared, ladders, failed int
}

// seedPlanLimits 按 403 登记给账户补种试用档记录（启动时 accountIDs 为空即全部账户，集群迁入时为迁入的账户）：登记里原文是“订阅不含此模型”的
// 条目按登记的通道写成记录（规则见 aistudio.SeedPlanLimits；起点为同权益同模型第 3 早的首次被拒，按全部账户的登记算），只补最近一次被拒
// 晚于账户最近一次清除、而且这一格还没有记录的；TRIAL_PLAN_MODE 不是 off 时同时删掉这几格上这句 403 的阶梯冷却（没有登记的通道不动）。
// 不计入上游异常保险，跑多少次结果一样。有变化时写一行汇总（持久，只写计数）
func (service *trackedService) seedPlanLimits(now time.Time, accountIDs ...string) planSeedCounts {
	var counts planSeedCounts
	if service == nil || service.pool == nil || service.permissionDenied == nil {
		return counts
	}
	entries := service.permissionDenied.planEntries()
	if len(entries) == 0 {
		return counts
	}
	all := make([]string, 0, len(entries))
	for accountID := range entries {
		all = append(all, accountID)
	}
	sort.Strings(all)
	tiers := service.pool.BenefitTiers(all)
	type tierModel struct {
		tier  aistudio.BenefitTier
		model string
	}
	firsts := make(map[tierModel][]time.Time)
	for accountID, list := range entries {
		tier, ok := tiers[accountID]
		if !ok {
			continue
		}
		for _, entry := range list {
			firsts[tierModel{tier, entry.modelID}] = append(firsts[tierModel{tier, entry.modelID}], entry.firstAt)
		}
	}
	origins := make(map[tierModel]time.Time, len(firsts))
	for key, times := range firsts {
		if len(times) >= aistudio.PlanOriginRank {
			slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
			origins[key] = times[aistudio.PlanOriginRank-1]
		}
	}
	var ladder func(string, aistudio.CooldownState) bool
	if service.pool.PlanLimitsActive() {
		ladder = planLadderCooldown
	}
	targets := all
	if len(accountIDs) > 0 {
		targets = accountIDs
	}
	for _, accountID := range targets {
		tier, ok := tiers[accountID]
		list := entries[accountID]
		if !ok || len(list) == 0 {
			continue
		}
		var seeds []aistudio.PlanSeed
		for _, entry := range list {
			for _, channel := range entry.channels {
				seeds = append(seeds, aistudio.PlanSeed{
					ModelID: entry.modelID, Channel: aistudio.Channel(channel), FirstAt: entry.firstAt, LastAt: entry.lastAt,
					Count: entry.count, Origin: origins[tierModel{tier, entry.modelID}],
				})
			}
		}
		result, err := service.pool.SeedPlanLimits(accountID, seeds, ladder, now)
		if err != nil {
			counts.failed++
			continue
		}
		if result.Written > 0 || result.Ladders > 0 {
			counts.accounts++
		}
		counts.written += result.Written
		counts.short += result.Short
		counts.recheck += result.Recheck
		counts.existing += result.Existing
		counts.cleared += result.Cleared
		counts.ladders += result.Ladders
	}
	if counts.written+counts.ladders+counts.failed > 0 && service.requests != nil {
		source := "启动时"
		if len(accountIDs) > 0 {
			source = "迁入时"
		}
		// 持久行：启动时控制台队列可能还没有消费者
		service.requests.logDurable("service", "INFO", fmt.Sprintf(
			"%s从 403 登记补种试用档记录 | 账户=%d | 新写=%d（1 小时暂挡=%d、已到期待复查=%d） | 已有记录=%d | 清除后不补=%d | 删掉阶梯冷却=%d | 失败=%d",
			source, counts.accounts, counts.written, counts.short, counts.recheck, counts.existing, counts.cleared, counts.ladders, counts.failed,
		))
		service.publishModelAccess()
	}
	return counts
}

// dropPlanLadders 从 TRIAL_PLAN_MODE=off 切回 learn 时删掉有试用档记录的格上这句 403 的阶梯冷却（off 期间照常记录，不用再补种），
// 返回删掉的条数
func (service *trackedService) dropPlanLadders() int {
	if service == nil || service.pool == nil {
		return 0
	}
	dropped := 0
	for accountID, keys := range service.pool.PlanLimitKeys() {
		cleared, err := service.pool.ClearCooldownsMatching(accountID, func(key string, cooldown aistudio.CooldownState) bool {
			return slices.Contains(keys, key) && planLadderCooldown(key, cooldown)
		})
		if err == nil {
			dropped += cleared
		}
	}
	if dropped > 0 {
		service.publishModelAccess()
	}
	return dropped
}

// clearPlanLimitsOf 清除账户的试用档记录（models 为空时全部），写一行 INFO；返回清除的格数
func (service *trackedService) clearPlanLimitsOf(accountID string, models []string, source string) int {
	if service == nil || service.pool == nil {
		return 0
	}
	cleared, err := service.pool.ClearPlanLimits(accountID, models, time.Now())
	if err != nil || cleared == 0 {
		return 0
	}
	if service.requests != nil {
		service.requests.log(accountID, "INFO", fmt.Sprintf("已清除试用档记录 | 来源=%s | 记录=%d", source, cleared))
	}
	return cleared
}

// trialPlanSettingsLine 为试用档设置热更新的日志行
func trialPlanSettingsLine(mode string, days int, dropped int) string {
	line := fmt.Sprintf("试用档设置已更新并立即生效 | TRIAL_PLAN_MODE=%s | TRIAL_PLAN_RECHECK_DAYS=%d", config.NormalizeTrialPlanMode(mode), days)
	if dropped > 0 {
		line += fmt.Sprintf(" | 删掉有试用档记录的阶梯冷却=%d", dropped)
	}
	return line
}

// trialPlanFieldsEqual 判断两份配置的试用档设置相同（模式按规范写法比较）
func trialPlanFieldsEqual(saved config.Config, active config.Config) bool {
	return config.NormalizeTrialPlanMode(saved.TrialPlanMode) == config.NormalizeTrialPlanMode(active.TrialPlanMode) &&
		saved.TrialPlanRecheckDays == active.TrialPlanRecheckDays
}

// ClearPlanLimits 按管理页的操作清除试用档记录（单个或批量，all 为全部账户），同时删掉这些账户 403 登记里订阅不含此模型的条目；
// 账户 ID 只去掉首尾空白，按号池的账户 ID 不区分大小写匹配。返回清除了记录的账户数与格数
func (admin *runtimeAdmin) ClearPlanLimits(_ context.Context, input api.PermissionDeniedClearInput) (api.PlanLimitsClearResult, error) {
	accountIDs := make([]string, 0, len(input.AccountIDs))
	for _, accountID := range input.AccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			accountIDs = append(accountIDs, accountID)
		}
	}
	if !input.All && len(accountIDs) == 0 {
		return api.PlanLimitsClearResult{}, &adminOperationError{status: http.StatusBadRequest, code: "invalid_request", message: "需要 account_ids 或 all"}
	}
	var result api.PlanLimitsClearResult
	if admin.service == nil || admin.pool == nil {
		return result, nil
	}
	targets := admin.pool.AccountIDs()
	if !input.All {
		targets = matchPoolAccountIDs(targets, accountIDs)
	}
	for _, accountID := range targets {
		cleared := admin.service.clearPlanLimitsOf(accountID, nil, "管理页清除试用档记录")
		dropped := admin.service.permissionDenied.dropPlanEntries(accountID)
		if cleared > 0 || dropped > 0 {
			result.Cleared++
			result.Records += cleared
		}
	}
	if result.Cleared > 0 {
		admin.service.publishModelAccess()
		admin.service.publishCooldownsNow()
	}
	return result, nil
}

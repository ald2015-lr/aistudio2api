package config

import (
	"fmt"
	"strconv"
	"strings"
)

// 试用档（订阅不含此模型，TRIAL_PLAN_MODE 与 TRIAL_PLAN_RECHECK_DAYS，保存后立即生效，见 aistudio/plan_limits.go）
//
// 试用、捆绑、免费学生等渠道的 Pro / Ultra 会员（AI Studio 用量页标 PRO TRIAL）调 gemini-4-neon 等模型时上游返回 403
// “Your Google AI subscription does not include access to this model.”：learn（默认）按“号 × 模型 × 通道”记住、选号时跳过；
// off 不按记录挡，这句 403 照旧按单模型 403 的阶梯冷却处理（记录照记，切回 learn 立即恢复）。auto（再按官网的试用标记提前挡）还没有开放，
// 写 auto 时按 learn 处理并记入无效项。与权益规则（ULTRA_ONLY_MODELS、PAID_ONLY_MODELS）是两回事：权益规则按权益档挡，试用档按实测被拒挡

const (
	// TrialPlanModeLearn 为按被拒记录挡（默认）
	TrialPlanModeLearn = "learn"
	// TrialPlanModeOff 为不按记录挡，这句 403 照旧走阶梯冷却
	TrialPlanModeOff = "off"
	// trialPlanModeAuto 为按官网试用标记提前挡：还没有开放，写它时按 learn 处理并记入无效项
	trialPlanModeAuto = "auto"
	// DefaultTrialPlanRecheckDays 为长记录放行一次复查的默认天数，maxTrialPlanRecheckDays 为上限；0 表示不复查
	DefaultTrialPlanRecheckDays = 7
	maxTrialPlanRecheckDays     = 90
)

// trialPlanConfigKeys 为试用档的两个配置键：不放进 configKeys（那张表的每个键保存时都写一行），取默认值时保存不写这一行，没改过时 .env 与
// 加入它们之前逐字节相同（见 save）；改过时写在 PAID_ONLY_MODELS 之后（见 envKeys）。读取、进程环境变量与 .env 里的原行照常认
var trialPlanConfigKeys = []string{"TRIAL_PLAN_MODE", "TRIAL_PLAN_RECHECK_DAYS"}

// envKeys 返回全部配置键的顺序：configKeys，试用档的两项紧跟 PAID_ONLY_MODELS
func envKeys() []string {
	keys := make([]string, 0, len(configKeys)+len(trialPlanConfigKeys))
	for _, key := range configKeys {
		keys = append(keys, key)
		if key == "PAID_ONLY_MODELS" {
			keys = append(keys, trialPlanConfigKeys...)
		}
	}
	return keys
}

// trialPlanDefaults 返回两项的默认值写法（保存时取默认值就不写）
func trialPlanDefaults() map[string]string {
	return map[string]string{"TRIAL_PLAN_MODE": TrialPlanModeLearn, "TRIAL_PLAN_RECHECK_DAYS": strconv.Itoa(DefaultTrialPlanRecheckDays)}
}

// TrialPlanModeInvalidMessage 为 TRIAL_PLAN_MODE 写法无效时的说明（启动时的无效项与管理页保存共用）
const TrialPlanModeInvalidMessage = "TRIAL_PLAN_MODE 必须是 learn 或 off"

// trialPlanAutoMessage 为写 auto 时记入无效项的说明
const trialPlanAutoMessage = "TRIAL_PLAN_MODE=auto（按官网试用标记提前挡）还没有开放，暂按 learn 处理"

// NormalizeTrialPlanMode 整理 TRIAL_PLAN_MODE：去空白、转小写；空值按默认 learn
func NormalizeTrialPlanMode(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return TrialPlanModeLearn
	}
	return value
}

// TrialPlanOff 判断 TRIAL_PLAN_MODE 为 off（不按试用档记录挡）；其余（含按 learn 处理的 auto 与空值）都按 learn
func TrialPlanOff(mode string) bool {
	return NormalizeTrialPlanMode(mode) == TrialPlanModeOff
}

// validateTrialPlanMode 校验 TRIAL_PLAN_MODE（已规范写法）：learn 或 off
func validateTrialPlanMode(mode string) error {
	if mode != TrialPlanModeLearn && mode != TrialPlanModeOff {
		return fmt.Errorf("%s", TrialPlanModeInvalidMessage)
	}
	return nil
}

// parseTrialPlanMode 读取 .env 里的 TRIAL_PLAN_MODE：auto 按 learn 处理并返回错误（记入无效项）；其他不认识的写法保持默认值并返回错误
func parseTrialPlanMode(value string, target *string) error {
	mode := NormalizeTrialPlanMode(value)
	if mode == trialPlanModeAuto {
		*target = TrialPlanModeLearn
		return fmt.Errorf("%s", trialPlanAutoMessage)
	}
	if err := validateTrialPlanMode(mode); err != nil {
		return err
	}
	*target = mode
	return nil
}

// validateTrialPlanRecheckDays 校验 TRIAL_PLAN_RECHECK_DAYS：0 到 maxTrialPlanRecheckDays 的整数，0 表示不复查
func validateTrialPlanRecheckDays(days int) error {
	if days < 0 || days > maxTrialPlanRecheckDays {
		return fmt.Errorf("TRIAL_PLAN_RECHECK_DAYS 必须是 0 到 %d 的整数（0 表示不复查）", maxTrialPlanRecheckDays)
	}
	return nil
}

import type { ServiceConfig, TrialPlanMode } from '@/types'

// 试用档（订阅不含此模型，TRIAL_PLAN_MODE 与 TRIAL_PLAN_RECHECK_DAYS，见服务端 aistudio/plan_limits.go）在服务配置页的取值规则，与服务端校验一致：
// 模式为 learn（默认，按被拒记录挡）或 off（不按记录挡，这句 403 照旧走阶梯冷却；记录照记）；复查天数为 0（不复查）到 90 的整数，默认 7

// trialPlanModeDefault 为 TRIAL_PLAN_MODE 的默认值
export const trialPlanModeDefault: TrialPlanMode = 'learn'

// trialPlanRecheckDaysDefault 与 trialPlanRecheckDaysMax 为 TRIAL_PLAN_RECHECK_DAYS 的默认值与上限
export const trialPlanRecheckDaysDefault = 7
export const trialPlanRecheckDaysMax = 90

// isTrialPlanMode 判断是可以保存的模式
export function isTrialPlanMode(value: unknown): value is TrialPlanMode {
  return value === 'learn' || value === 'off'
}

// trialPlanModeValid 判断模式可以保存；旧版服务端不返回这一项时（undefined）不校验
export function trialPlanModeValid(value: unknown): boolean {
  return value === undefined || isTrialPlanMode(value)
}

// trialPlanRecheckDaysValid 判断复查天数可以保存：0（不复查）到 trialPlanRecheckDaysMax 的整数；旧版服务端不返回这一项时（undefined）不校验
export function trialPlanRecheckDaysValid(value: unknown): boolean {
  if (value === undefined) return true
  return (
    typeof value === 'number' &&
    Number.isInteger(value) &&
    value >= 0 &&
    value <= trialPlanRecheckDaysMax
  )
}

// trialPlanFormFields 返回表单里这两项的值：服务端只在与默认值不同时返回，没收到时按默认值显示（保存时旧版服务端忽略它们）
export function trialPlanFormFields(
  config: Pick<ServiceConfig, 'trial_plan_mode' | 'trial_plan_recheck_days'>,
): Required<Pick<ServiceConfig, 'trial_plan_mode' | 'trial_plan_recheck_days'>> {
  return {
    trial_plan_mode: isTrialPlanMode(config.trial_plan_mode)
      ? config.trial_plan_mode
      : trialPlanModeDefault,
    trial_plan_recheck_days: config.trial_plan_recheck_days ?? trialPlanRecheckDaysDefault,
  }
}

// TrialPlanKey 为试用档的两项设置在服务配置里的键
export type TrialPlanKey = 'trial_plan_mode' | 'trial_plan_recheck_days'

// isTrialPlanKey 判断键是试用档的两项设置之一
export function isTrialPlanKey(key: string): key is TrialPlanKey {
  return key === 'trial_plan_mode' || key === 'trial_plan_recheck_days'
}

// trialPlanSnapshotValue 返回设置页判断“有未保存的修改”时这一项的取值：服务端只在与默认值不同时返回，没收到时按默认值算（与表单显示一致），
// 免得默认配置下表单（learn、7）与已保存的配置（没有这两项）永远不同、一直显示有未保存的修改
export function trialPlanSnapshotValue(
  source: Pick<ServiceConfig, TrialPlanKey>,
  key: TrialPlanKey,
): TrialPlanMode | number {
  return trialPlanFormFields(source)[key]
}

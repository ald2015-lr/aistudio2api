import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import {
  isTrialPlanKey,
  isTrialPlanMode,
  trialPlanFormFields,
  trialPlanModeDefault,
  trialPlanModeValid,
  trialPlanRecheckDaysDefault,
  trialPlanRecheckDaysMax,
  trialPlanRecheckDaysValid,
  trialPlanSnapshotValue,
  type TrialPlanKey,
} from './trialPlan.ts'

// 试用档两项设置的页面规则（npm test）：模式只认 learn 与 off（auto 还没有开放，与服务端校验一致），复查天数为 0（不复查）到 90 的整数；
// 旧版服务端不返回时按默认值显示、不校验

describe('trialPlanModeValid', () => {
  test('learn 与 off 可以保存，旧版服务端不返回时不校验', () => {
    assert.equal(trialPlanModeValid('learn'), true)
    assert.equal(trialPlanModeValid('off'), true)
    assert.equal(trialPlanModeValid(undefined), true)
    assert.equal(trialPlanModeDefault, 'learn')
  })
  test('auto、空值与其他写法不能保存', () => {
    for (const value of ['auto', '', 'LEARN', 'on', null, 1]) {
      assert.equal(trialPlanModeValid(value), false, String(value))
      assert.equal(isTrialPlanMode(value), false, String(value))
    }
  })
})

describe('trialPlanRecheckDaysValid', () => {
  test('0 到 90 的整数可以保存', () => {
    for (const value of [0, 1, 7, 90])
      assert.equal(trialPlanRecheckDaysValid(value), true, String(value))
    assert.equal(trialPlanRecheckDaysMax, 90)
    assert.equal(trialPlanRecheckDaysValid(undefined), true)
  })
  test('负数、小数、超过上限与非数字不能保存', () => {
    for (const value of [-1, 1.5, 91, Number.NaN, '7', null]) {
      assert.equal(trialPlanRecheckDaysValid(value), false, String(value))
    }
  })
})

describe('trialPlanFormFields', () => {
  test('旧版服务端不返回时按默认值显示', () => {
    assert.deepEqual(trialPlanFormFields({}), {
      trial_plan_mode: 'learn',
      trial_plan_recheck_days: trialPlanRecheckDaysDefault,
    })
    assert.equal(trialPlanRecheckDaysDefault, 7)
  })
  test('新版服务端返回的值照用（0 天为不复查）', () => {
    assert.deepEqual(trialPlanFormFields({ trial_plan_mode: 'off', trial_plan_recheck_days: 0 }), {
      trial_plan_mode: 'off',
      trial_plan_recheck_days: 0,
    })
  })
})

describe('trialPlanSnapshotValue', () => {
  const keys: TrialPlanKey[] = ['trial_plan_mode', 'trial_plan_recheck_days']
  test('服务端省略这两项（默认值）与显式返回 learn、7 的快照相同，默认配置不显示“有未保存的修改”', () => {
    const omitted = keys.map((key) => trialPlanSnapshotValue({}, key))
    const explicit = keys.map((key) =>
      trialPlanSnapshotValue({ trial_plan_mode: 'learn', trial_plan_recheck_days: 7 }, key),
    )
    assert.deepEqual(omitted, explicit)
    // 表单读入服务配置后的值（trialPlanFormFields）与已保存配置的快照相同
    const form = trialPlanFormFields({})
    assert.deepEqual(
      keys.map((key) => trialPlanSnapshotValue(form, key)),
      omitted,
    )
  })
  test('改过的值照用：off、0 天与默认值不同', () => {
    const changed = { trial_plan_mode: 'off', trial_plan_recheck_days: 0 } as const
    assert.equal(trialPlanSnapshotValue(changed, 'trial_plan_mode'), 'off')
    assert.equal(trialPlanSnapshotValue(changed, 'trial_plan_recheck_days'), 0)
    assert.notEqual(
      trialPlanSnapshotValue(changed, 'trial_plan_mode'),
      trialPlanSnapshotValue({}, 'trial_plan_mode'),
    )
  })
  test('只认这两个键', () => {
    assert.equal(isTrialPlanKey('trial_plan_mode'), true)
    assert.equal(isTrialPlanKey('trial_plan_recheck_days'), true)
    assert.equal(isTrialPlanKey('paid_only_models'), false)
  })
  test('设置页的 snapshot 对这两项经 trialPlanSnapshotValue 取值（.vue 不能在 node 里直接导入，读原文核对）', () => {
    const panel = readFileSync(new URL('./components/SettingsPanel.vue', import.meta.url), 'utf8')
    const start = panel.indexOf('function snapshot(')
    assert.ok(start >= 0, '找不到 snapshot')
    const body = panel.slice(start, panel.indexOf('\n}\n', start))
    assert.ok(
      body.includes('if (isTrialPlanKey(key)) return trialPlanSnapshotValue(source, key)'),
      'snapshot 没有按默认值比较试用档的两项',
    )
  })
})

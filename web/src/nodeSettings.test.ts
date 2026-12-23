import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import type { ServiceConfig } from '@/types'
import { nodeSettingGroups, type NodeSettingRow } from './nodeSettings.ts'

// 查看节点时设置页的分组（npm test）

function rows(config: object): Map<string, NodeSettingRow> {
  const list = nodeSettingGroups(config as ServiceConfig).flatMap((group) => group.rows)
  assert.equal(new Set(list.map((row) => row.key)).size, list.length)
  return new Map(list.map((row) => [row.key, row]))
}

describe('nodeSettingGroups', () => {
  test('按取值的种类显示，节点没有返回的不列', () => {
    const got = rows({
      proxy_api_key: '****abcd',
      pro_pool: true,
      routing_strategy: 'balanced',
      ultra_only_models: ['a', 'b'],
      proxy_pool: { mode: 'static', url: '', port_start: 1, port_end: 9 },
      warm_worker_limit: 0,
    })
    assert.deepEqual(got.get('proxy_api_key')?.value, { kind: 'text', text: '****abcd' })
    assert.deepEqual(got.get('pro_pool')?.value, { kind: 'bool', on: true })
    assert.deepEqual(got.get('routing_strategy')?.value, {
      kind: 'option',
      label: 'settings.routingBalanced',
    })
    assert.deepEqual(got.get('ultra_only_models')?.value, { kind: 'list', items: ['a', 'b'] })
    assert.deepEqual(got.get('proxy_pool.mode')?.value, {
      kind: 'option',
      label: 'settings.proxyPoolModeStatic',
    })
    assert.deepEqual(got.get('proxy_pool.port_end')?.value, { kind: 'text', text: '9' })
    assert.deepEqual(got.get('warm_worker_limit')?.value, { kind: 'text', text: '0' })
    assert.equal(got.has('request_timeout'), false)
  })
  test('试用档的两项：节点不返回时按默认值显示', () => {
    const got = rows({})
    assert.deepEqual(got.get('trial_plan_mode')?.value, {
      kind: 'option',
      label: 'settings.trialPlanModeLearn',
    })
    assert.deepEqual(got.get('trial_plan_recheck_days')?.value, { kind: 'text', text: '7' })
    const off = rows({ trial_plan_mode: 'off', trial_plan_recheck_days: 0 })
    assert.deepEqual(off.get('trial_plan_recheck_days')?.value, { kind: 'text', text: '0' })
  })
  test('抗截断的内容拦截与结尾核对：有标签，按数字、开关与原文显示，排在一起', () => {
    const got = rows({
      anti_truncation_block_retries: 0,
      anti_truncation_block_switch: false,
      anti_truncation_tail_check: 'fence,tag',
      full_output_wrap: true,
    })
    assert.deepEqual(
      [...got.values()].slice(-4).map((row) => [row.key, row.label, row.value]),
      [
        [
          'anti_truncation_block_retries',
          'settings.antiTruncationBlockRetries',
          { kind: 'text', text: '0' },
        ],
        [
          'anti_truncation_block_switch',
          'settings.antiTruncationBlockSwitch',
          { kind: 'bool', on: false },
        ],
        [
          'anti_truncation_tail_check',
          'settings.antiTruncationTailCheck',
          { kind: 'text', text: 'fence,tag' },
        ],
        ['full_output_wrap', 'settings.fullOutputWrap', { kind: 'bool', on: true }],
      ],
    )
  })
  test('不认识的设置列在“其他”里，不是设置的只读字段不列', () => {
    const groups = nodeSettingGroups({
      brand_new: 'x',
      routing_strategy: 'later',
      active_proxy_api_key: '****abcd',
      invalid_config: [],
      service_restart_required: true,
    } as unknown as ServiceConfig)
    assert.deepEqual(groups.at(-1), {
      title: 'nodeView.groupOther',
      rows: [{ key: 'brand_new', label: null, value: { kind: 'text', text: 'x' } }],
    })
    const all = groups.flatMap((group) => group.rows)
    assert.deepEqual(all.find((row) => row.key === 'routing_strategy')?.value, {
      kind: 'text',
      text: 'later',
    })
    assert.ok(!all.some((row) => /active_|invalid_|restart_required/.test(row.key)))
  })
  test('types.ts 里的设置都有标签', () => {
    const source = readFileSync(new URL('./types.ts', import.meta.url), 'utf8')
    const block = source.slice(source.indexOf('export interface ServiceConfig {'))
    const names = [...block.slice(0, block.indexOf('\n}')).matchAll(/^ {2}(\w+)\??:/gm)].map(
      (match) => match[1]!,
    )
    assert.ok(names.length > 60, String(names.length))
    const table = readFileSync(new URL('./nodeSettings.ts', import.meta.url), 'utf8')
    const missing = names.filter(
      (name) =>
        !table.includes(`path: '${name}'`) &&
        !table.includes(`path: '${name}.`) &&
        !table.includes(`  '${name}',`),
    )
    assert.deepEqual(missing, [])
  })
})

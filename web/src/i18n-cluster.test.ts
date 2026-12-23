import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import { clusterEn, clusterZhCN, type ClusterKey } from './i18n-cluster.ts'

// 多服务器页面文字的测试：两种语言的键与占位符一致，不盖掉 i18n.ts 里原有的键，服务端的告警代码与错误码都有文字

const keys = Object.keys(clusterZhCN) as ClusterKey[]
const placeholders = (text: string) =>
  [...text.matchAll(/\{(\w+)\}/g)].map((match) => match[1]).sort()

describe('clusterZhCN 与 clusterEn', () => {
  test('键相同，占位符相同，没有空的', () => {
    assert.deepEqual(Object.keys(clusterEn).sort(), [...keys].sort())
    for (const key of keys) {
      assert.notEqual(clusterZhCN[key].trim(), '', key)
      assert.notEqual(clusterEn[key].trim(), '', key)
      assert.deepEqual(placeholders(clusterEn[key]), placeholders(clusterZhCN[key]), key)
    }
  })
  test('英文里没有中文', () => {
    for (const key of keys) assert.doesNotMatch(clusterEn[key], /\p{Script=Han}/u, key)
  })
  test('前缀固定，与 i18n.ts 原有的键不重复', () => {
    const source = readFileSync(new URL('./i18n.ts', import.meta.url), 'utf8')
    for (const key of keys) {
      assert.match(key, /^(cluster|servers|nodeView)\.|^nav\.servers$/)
      assert.ok(!source.includes(`'${key}':`), key)
    }
    assert.ok(source.includes('...clusterZhCN,') && source.includes('...clusterEn,'))
  })
  test('服务端的告警代码与多服务器错误码都有文字', () => {
    const read = (path: string) =>
      readFileSync(new URL(`../../internal/${path}`, import.meta.url), 'utf8')
    const app = [
      'cluster_poll.go',
      'cluster_sync.go',
      'cluster_nodes_api.go',
      'cluster_switch.go',
      'cluster_mode.go',
    ]
      .map((file) => read(`app/${file}`))
      .join('\n')
    const alerts = [...app.matchAll(/^\tclusterAlert\w+\s*=\s*"(\w+)"/gm)].map((match) => match[1])
    assert.ok(alerts.length >= 17, String(alerts.length))
    for (const code of alerts) {
      assert.ok(Object.hasOwn(clusterZhCN, `cluster.alert.${code}`), code)
    }
    const codes = [...(app + read('api/cluster_nodeview.go')).matchAll(/"(cluster_[a-z_]+)"/g)].map(
      (match) => match[1]!,
    )
    // cluster_node 是查询参数的名字，cluster_sync_failed 只写进审计日志
    const skipped = new Set(['cluster_node', 'cluster_sync_failed'])
    for (const code of new Set(codes)) {
      if (skipped.has(code)) continue
      assert.ok(Object.hasOwn(clusterZhCN, `cluster.err.${code}`), code)
    }
  })
})

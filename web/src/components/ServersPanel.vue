<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef } from 'vue'
import {
  clusterApi,
  type ClusterNodeDetail,
  type ClusterNodeRow,
  type ClusterNodesDTO,
  type ClusterSettings,
} from '@/cluster'
import { alertText, clusterErrorText, nodeStateText, TONE_DOT, TONE_TEXT } from '@/clusterStore'
import {
  alertTone,
  formatAccounts,
  formatCapacity,
  formatHostStats,
  formatMillis,
  nodeActions,
  stateTone,
} from '@/clusterView'
import { confirmAction } from '@/confirm'
import { useI18n, type TranslationKey } from '@/i18n'
import AddServerWizard from './AddServerWizard.vue'
import ClusterSettingsCard from './ClusterSettingsCard.vue'
import NodeActionDialog, { type NodeDialogKind } from './NodeActionDialog.vue'
import NodeDetail from './NodeDetail.vue'
import UiIcon from './UiIcon.vue'

// ServersPanel 是主控的服务器页（C3 提交 9）：本机与各节点的表格、告警、每行的操作、添加服务器向导与多服务器设置。
// 节点列表由 App.vue 持有（顶栏的节点选择也用它），这里打开期间每 REFRESH_MS 要求刷新一次（窗口可见时），操作之后立即刷新
const props = defineProps<{
  data: ClusterNodesDTO | null
  error: string
  // ready 为已经知道这台是不是主控：记着的页签是服务器页时，摘要回答之前先显示载入中
  ready: boolean
  // current 为正在查看的节点，viewBusy 为正在切换
  current: string
  viewBusy: boolean
}>()
const emit = defineEmits<{
  refresh: []
  view: [id: string]
  modeOff: []
  notice: [message: string, tone: 'success' | 'error']
}>()

const REFRESH_MS = 5000
const { t, tf } = useI18n()

let timer: number | undefined
onMounted(() => {
  emit('refresh')
  timer = window.setInterval(() => {
    if (document.visibilityState === 'visible') emit('refresh')
  }, REFRESH_MS)
})
onBeforeUnmount(() => window.clearInterval(timer))

const local = computed(() => props.data?.controller ?? null)
const nodes = computed(() => props.data?.nodes ?? [])
const names = computed(() => nodes.value.map((node) => node.name))
const nameOf = computed(() => new Map(nodes.value.map((node) => [node.id, node.name])))
const settings = shallowRef<ClusterSettings | null>(null)

// 表格的一行：各列的文字先算好，模板里只排版
const rows = computed(() =>
  nodes.value.map((node) => ({
    node,
    stats: formatHostStats(node.host_stats),
    actions: nodeActions(node),
    problem: errorText(node),
    incomplete:
      node.state !== 'provision_failed' &&
      node.alerts.some((alert) => alert.code === 'provision_incomplete'),
  })),
)
const localStats = computed(() => formatHostStats(local.value?.host_stats ?? null))

const OPS: Record<string, TranslationKey> = {
  provision: 'servers.opProvision',
  restart: 'servers.opRestart',
  delete: 'servers.opDelete',
}

// opText 为最近一次长操作失败的原因；进行中的状态徽标已经写着，不重复
function opText(node: ClusterNodeRow): string {
  const op = node.op
  if (op === null || op.state !== 'failed') return ''
  const key = OPS[op.name]
  return tf('servers.opFailed', { op: key === undefined ? op.name : t(key), error: op.error })
}

// errorText 为一行的“最近的错误”：操作失败的原因在前，之后是查询状态最近的错误
function errorText(node: ClusterNodeRow): string {
  return [opText(node), node.last_error].filter((text) => text !== '').join(t('common.clauseSep'))
}

function shortRevision(revision: string): string {
  return revision === '' ? '—' : revision.slice(0, 8)
}

const alerts = computed(() => props.data?.alerts ?? [])

// ---------- 展开的详情 ----------

const opened = ref('')
function toggle(id: string): void {
  opened.value = opened.value === id ? '' : id
}

// ---------- 操作 ----------

const wizardOpen = ref(false)
const wizardTarget = shallowRef<ClusterNodeRow | null>(null)
const wizardDetail = shallowRef<ClusterNodeDetail | null>(null)
const dialog = shallowRef<{ kind: NodeDialogKind; id: string } | null>(null)
const dialogRow = computed(() => nodes.value.find((node) => node.id === dialog.value?.id) ?? null)

function openAdd(): void {
  wizardTarget.value = null
  wizardDetail.value = null
  wizardOpen.value = true
}

// openRetry 打开重试或重新授权：先读详情，失败的那一步的类别决定是哪一种
async function openRetry(node: ClusterNodeRow): Promise<void> {
  try {
    wizardDetail.value = await clusterApi.node(node.id)
  } catch (reason) {
    emit('notice', clusterErrorText(reason), 'error')
    return
  }
  wizardTarget.value = node
  wizardOpen.value = true
}

async function restart(node: ClusterNodeRow): Promise<void> {
  const confirmed = await confirmAction(
    tf('servers.restartConfirm', { name: node.name }),
    t('servers.restart'),
  )
  if (!confirmed) return
  try {
    await clusterApi.restart(node.id)
    emit('notice', tf('servers.restartStarted', { name: node.name }), 'success')
  } catch (reason) {
    emit('notice', clusterErrorText(reason), 'error')
  }
  emit('refresh')
}
</script>

<template>
  <section class="min-h-0 flex-1 overflow-auto" data-testid="servers-panel">
    <div class="page space-y-4">
      <div class="flex flex-wrap items-center gap-3">
        <div class="min-w-0">
          <h2 class="page-title">{{ t('servers.title') }}</h2>
          <p v-if="local" class="font-mono text-xs break-all text-gray-500">
            {{ tf('servers.subtitle', { id: local.controller_id, count: nodes.length }) }}
          </p>
        </div>
        <div class="ml-auto flex gap-2">
          <button class="btn" type="button" @click="emit('refresh')">
            <UiIcon name="refresh" :size="14" />{{ t('app.refresh') }}
          </button>
          <button
            class="btn btn-primary"
            type="button"
            :disabled="data === null"
            data-testid="servers-add"
            @click="openAdd"
          >
            <UiIcon name="plusLine" :size="14" />{{ t('servers.add') }}
          </button>
        </div>
      </div>

      <p v-if="error" class="text-sm break-words text-red-300" role="alert">{{ error }}</p>
      <p v-if="data === null && !error" class="text-sm text-gray-500" role="status">
        {{ t('common.loading') }}
      </p>

      <template v-if="ready && data && local">
        <section v-if="alerts.length > 0" class="panel px-4 py-3" data-testid="servers-alerts">
          <h3 class="mb-2 text-sm font-bold text-gray-100">
            {{ tf('servers.alerts', { count: alerts.length }) }}
          </h3>
          <ul class="max-h-60 space-y-1 overflow-y-auto text-xs">
            <li
              v-for="(alert, index) in alerts"
              :key="`${alert.node}:${alert.code}:${index}`"
              class="flex items-baseline gap-2"
              :data-code="alert.code"
            >
              <span class="dot shrink-0" :class="TONE_DOT[alertTone(alert.code)]"></span>
              <span class="shrink-0 text-gray-400">
                {{
                  alert.node === '' ? t('servers.local') : (nameOf.get(alert.node) ?? alert.node)
                }}
              </span>
              <span class="min-w-0 break-words" :class="TONE_TEXT[alertTone(alert.code)]">
                {{ alertText(alert) }}
              </span>
            </li>
          </ul>
        </section>

        <div class="panel @container overflow-x-auto!">
          <table class="data-table min-w-[1140px]" data-testid="servers-table">
            <thead>
              <tr>
                <th class="w-[13%]">{{ t('servers.colName') }}</th>
                <th class="w-[15%]">{{ t('servers.colState') }}</th>
                <th class="w-[9%]">{{ t('servers.colVersion') }}</th>
                <th class="w-[11%]">{{ t('servers.colCPU') }}</th>
                <th class="w-[12%]">{{ t('servers.colMemory') }}</th>
                <th class="w-[11%]">{{ t('servers.colBrowsers') }}</th>
                <th class="w-[13%]">{{ t('servers.colAccounts') }}</th>
                <th class="w-[4%]">{{ t('servers.colPorts') }}</th>
                <th class="w-[12%]">{{ t('servers.colLatency') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr data-testid="servers-local">
                <td>
                  <span v-tooltip="t('servers.localHelp')" class="font-bold text-gray-100">
                    {{ t('servers.local') }}
                  </span>
                </td>
                <td class="text-gray-500">—</td>
                <td class="font-mono text-xs">{{ shortRevision(local.version.revision) }}</td>
                <td class="font-mono text-xs">{{ localStats.cpu }} / {{ localStats.load }}</td>
                <td class="font-mono text-xs">
                  {{ localStats.memory }}<br />{{ localStats.disk }}
                </td>
                <td class="font-mono text-xs">
                  {{ formatCapacity(local.host_stats, local.capacity) }}
                </td>
                <td class="font-mono text-xs">{{ formatAccounts(local.accounts) }}</td>
                <td class="text-gray-500">—</td>
                <td class="text-gray-500">—</td>
              </tr>
              <template
                v-for="{ node, stats, actions, problem, incomplete } in rows"
                :key="node.id"
              >
                <tr :data-node="node.id" :class="{ 'is-selected': node.id === current }">
                  <td class="border-b-0!">
                    <div class="cell-truncate font-bold text-gray-100" :title="node.name">
                      {{ node.name }}
                    </div>
                    <div class="cell-truncate font-mono text-[11px] text-gray-500" :title="node.id">
                      {{ node.id }}
                    </div>
                  </td>
                  <td class="border-b-0!">
                    <span
                      class="flex items-center gap-1.5"
                      :class="TONE_TEXT[stateTone(node.state)]"
                    >
                      <span class="dot shrink-0" :class="TONE_DOT[stateTone(node.state)]"></span>
                      <span class="min-w-0 break-words" data-testid="node-state">
                        {{ nodeStateText(node) }}
                      </span>
                    </span>
                    <span v-if="incomplete" class="tag mt-1 text-yellow-300">
                      {{ t('servers.incomplete') }}
                    </span>
                    <span
                      v-if="node.restart_required"
                      v-tooltip="t('servers.restartRequiredHelp')"
                      class="tag mt-1 text-yellow-300"
                    >
                      {{ t('servers.restartRequired') }}
                    </span>
                  </td>
                  <td class="border-b-0! font-mono text-xs">
                    <template v-if="node.version">
                      <span
                        v-tooltip="
                          node.version.match
                            ? t('servers.versionMatch')
                            : t('servers.versionMismatch')
                        "
                        :class="node.version.match ? '' : 'text-red-400'"
                        data-testid="node-version"
                      >
                        {{ shortRevision(node.version.revision) }}
                      </span>
                      <span
                        v-if="node.version.controller_newer"
                        v-tooltip="t('servers.controllerNewer')"
                        class="tag mt-1 font-sans"
                      >
                        {{ t('servers.controllerNewerTag') }}
                      </span>
                    </template>
                    <template v-else>—</template>
                  </td>
                  <td class="border-b-0! font-mono text-xs">{{ stats.cpu }} / {{ stats.load }}</td>
                  <td class="border-b-0! font-mono text-xs">
                    {{ stats.memory }}<br />{{ stats.disk }}
                  </td>
                  <td class="border-b-0! font-mono text-xs">
                    {{ formatCapacity(node.host_stats, node.capacity) }}
                    <span
                      v-if="node.capacity_override > 0"
                      v-tooltip="t('servers.overrideHelp')"
                      class="tag font-sans"
                    >
                      {{ t('servers.override') }}
                    </span>
                  </td>
                  <td class="border-b-0! font-mono text-xs">{{ formatAccounts(node.accounts) }}</td>
                  <td class="border-b-0! font-mono text-xs">
                    <span v-tooltip="t('servers.portsHelp')">0</span>
                  </td>
                  <td class="border-b-0! font-mono text-xs">
                    {{ formatMillis(node.rtt_ms) }} / {{ formatMillis(node.clock_skew_ms) }}
                  </td>
                </tr>
                <tr>
                  <td colspan="9" class="pt-0!">
                    <!-- 表格比窗口宽时要横向滚动，这一行的按钮、错误与详情按看得见的宽度（100cqw，减去单元格左右的内边距）排，
                         停在左边不跟着滚 -->
                    <div class="sticky left-3 w-[calc(100cqw-1.5rem)]" data-testid="node-extra">
                      <div class="flex flex-wrap gap-1.5 pb-1" :data-actions="node.id">
                        <button
                          class="btn btn-sm"
                          type="button"
                          :disabled="!actions.view || viewBusy || node.id === current"
                          @click="emit('view', node.id)"
                        >
                          {{ t('servers.view') }}
                        </button>
                        <button
                          class="btn btn-sm"
                          type="button"
                          :aria-expanded="opened === node.id"
                          @click="toggle(node.id)"
                        >
                          {{ opened === node.id ? t('servers.collapse') : t('servers.detail') }}
                        </button>
                        <button
                          v-if="actions.retry"
                          class="btn btn-sm btn-primary"
                          type="button"
                          @click="openRetry(node)"
                        >
                          {{ t('servers.retry') }}
                        </button>
                        <button
                          v-if="actions.reauthorize"
                          class="btn btn-sm btn-primary"
                          type="button"
                          @click="openRetry(node)"
                        >
                          {{ t('servers.reauthorize') }}
                        </button>
                        <button
                          class="btn btn-sm"
                          type="button"
                          :disabled="!actions.restart"
                          @click="restart(node)"
                        >
                          {{ t('servers.restart') }}
                        </button>
                        <button
                          class="btn btn-sm"
                          type="button"
                          :disabled="!actions.capacity"
                          @click="dialog = { kind: 'capacity', id: node.id }"
                        >
                          {{ t('servers.capacity') }}
                        </button>
                        <button
                          class="btn btn-sm"
                          type="button"
                          :disabled="!actions.reveal"
                          @click="dialog = { kind: 'reveal', id: node.id }"
                        >
                          {{ t('servers.reveal') }}
                        </button>
                        <button
                          class="btn btn-sm btn-danger"
                          type="button"
                          :disabled="!actions.remove"
                          @click="dialog = { kind: 'remove', id: node.id }"
                        >
                          {{ t('servers.remove') }}
                        </button>
                      </div>
                      <p
                        v-if="problem !== ''"
                        class="pb-1 text-xs break-words text-red-300"
                        data-testid="node-error"
                      >
                        {{ t('servers.lastError') }}{{ t('common.colon') }}{{ problem }}
                      </p>
                      <NodeDetail
                        v-if="opened === node.id"
                        :row="node"
                        :nice-wanted="settings?.browser_nice ?? null"
                        @restart="restart(node)"
                      />
                    </div>
                  </td>
                </tr>
              </template>
            </tbody>
          </table>
          <p v-if="nodes.length === 0" class="px-4 py-6 text-center text-sm text-gray-500">
            {{ t('servers.empty') }}
          </p>
        </div>

        <ClusterSettingsCard
          :list="data"
          @loaded="settings = $event"
          @refresh="emit('refresh')"
          @mode-off="emit('modeOff')"
          @notice="(message, tone) => emit('notice', message, tone)"
        />
      </template>
    </div>

    <AddServerWizard
      v-if="wizardOpen"
      :names="names"
      :target="wizardTarget"
      :detail="wizardDetail"
      @close="wizardOpen = false"
      @refresh="emit('refresh')"
    />
    <NodeActionDialog
      v-if="dialog && dialogRow"
      :key="`${dialog.kind}:${dialog.id}`"
      :kind="dialog.kind"
      :row="dialogRow"
      @close="dialog = null"
      @refresh="emit('refresh')"
      @notice="(message, tone) => emit('notice', message, tone)"
    />
  </section>
</template>

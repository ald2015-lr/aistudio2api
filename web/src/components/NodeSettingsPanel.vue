<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { clusterApi, type ClusterNodeRow } from '@/cluster'
import { clusterErrorText } from '@/clusterStore'
import { MAX_CAPACITY, parseInteger } from '@/clusterView'
import { useI18n } from '@/i18n'
import { nodeSettingGroups, type NodeSettingValue } from '@/nodeSettings'
import type { ServiceConfig } from '@/types'

// NodeSettingsPanel 是查看节点时的设置页（C3 提交 9，D31）：节点的设置只读（密钥只有后 4 位、代理没有账号密码，由主控打码），
// 能改的只有这台节点的容量覆盖值；全局设置在本机改，由主控同步过来。节点的设置由 App.vue 持有，reload 为要求重新读一次
const props = defineProps<{
  config: ServiceConfig | null
  loading: boolean
  error: string
  // node 为节点列表里这一台（列表还没读到时为 null），name 为它的名称
  node: ClusterNodeRow | null
  name: string
}>()
const emit = defineEmits<{
  refresh: []
  reload: []
  notice: [message: string, tone: 'success' | 'error']
}>()

const { t, tf } = useI18n()
const groups = computed(() => (props.config === null ? [] : nodeSettingGroups(props.config)))

function valueText(value: NodeSettingValue): string {
  switch (value.kind) {
    case 'bool':
      return value.on ? t('nodeView.on') : t('nodeView.off')
    case 'option':
      return t(value.label)
    case 'list':
      return value.items.length === 0 ? t('nodeView.none') : value.items.join(t('common.listSep'))
    default:
      return value.text === '' ? t('nodeView.none') : value.text
  }
}

const capacityText = ref('')
const capacityError = ref('')
const saving = ref(false)
const capacity = computed(() => parseInteger(capacityText.value, 0, MAX_CAPACITY))
watch(
  () => props.node?.capacity_override,
  (value) => {
    if (value !== undefined) capacityText.value = String(value)
  },
  { immediate: true },
)

// 打开这一页时设置已经读过的话重新读一次：在别的页签的时候主控可能又同步过
onMounted(() => {
  if (props.config !== null) emit('reload')
})

// 改了容量之后，主控在后台把按新容量缩放的上限同步到节点（一次至多 30 秒）：每 SYNC_POLL_MS 看一次节点详情里最近一次同步的时刻，
// 变了（或看满 SYNC_POLLS 次）就重新读节点的设置
const SYNC_POLL_MS = 1000
const SYNC_POLLS = 35
let syncWait = 0

// lastSync 返回节点最近一次设置同步的时刻，没有同步过为空，读不到为 null
async function lastSync(id: string): Promise<string | null> {
  try {
    return (await clusterApi.node(id)).last_sync?.time ?? ''
  } catch {
    return null
  }
}

async function reloadAfterSync(id: string, before: string | null): Promise<void> {
  const wait = ++syncWait
  for (let poll = 0; poll < SYNC_POLLS; poll += 1) {
    await new Promise((resolve) => window.setTimeout(resolve, SYNC_POLL_MS))
    if (wait !== syncWait) return
    const last = await lastSync(id)
    if (before === null) before = last
    else if (last !== null && last !== before) break
  }
  if (wait === syncWait) emit('reload')
}
onBeforeUnmount(() => {
  syncWait += 1
})

async function saveCapacity(): Promise<void> {
  if (props.node === null || capacity.value === null || saving.value) return
  const id = props.node.id
  saving.value = true
  capacityError.value = ''
  try {
    const before = await lastSync(id)
    const row = await clusterApi.setCapacity(id, capacity.value)
    void reloadAfterSync(id, before)
    const values = { name: row.name, capacity: row.capacity }
    emit('notice', tf('servers.capacitySaved', values), 'success')
    emit('refresh')
  } catch (reason) {
    capacityError.value = clusterErrorText(reason)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <section
    class="mx-auto w-full max-w-3xl flex-1 overflow-auto p-4 md:p-8"
    data-testid="node-settings"
  >
    <h2 class="mb-2 border-b border-line pb-2 text-2xl font-bold break-words text-white">
      {{ tf('nodeView.settingsTitle', { name }) }}
    </h2>
    <p class="mb-4 text-sm text-gray-400">{{ t('nodeView.settingsHint') }}</p>

    <div v-if="node" class="panel mb-4 px-4 py-3 text-sm">
      <p class="mb-1 font-medium text-gray-200">{{ t('servers.capacity') }}</p>
      <p class="mb-2 text-xs leading-5 text-gray-500">{{ t('servers.capacityHelp') }}</p>
      <div class="flex flex-wrap items-center gap-3">
        <input
          v-model="capacityText"
          class="input w-28"
          inputmode="numeric"
          :aria-label="t('servers.capacity')"
          :aria-invalid="capacity === null"
          data-testid="node-capacity"
          @keydown.enter="saveCapacity"
        />
        <button
          class="btn btn-primary"
          type="button"
          :disabled="saving || capacity === null || capacity === node.capacity_override"
          @click="saveCapacity"
        >
          {{ t('common.save') }}
        </button>
        <span class="text-xs text-gray-400">
          {{ tf('servers.capacityCurrent', { capacity: node.capacity }) }}
        </span>
      </div>
      <p v-if="capacity === null" class="mt-1 text-xs text-red-300">
        {{ t('cluster.block.capacity') }}
      </p>
      <p v-if="capacityError" class="mt-1 text-xs break-words text-red-300" role="alert">
        {{ capacityError }}
      </p>
    </div>

    <p v-if="error" class="mb-4 text-sm break-words text-red-300" role="alert">{{ error }}</p>
    <p v-else-if="loading" class="text-sm text-gray-500" role="status">{{ t('common.loading') }}</p>
    <template v-if="config">
      <p
        v-if="config.service_restart_required || config.management_restart_required"
        class="mb-4 rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-200"
      >
        {{ t('nodeView.settingsRestart') }}
      </p>
      <div
        v-if="config.invalid_config && config.invalid_config.length > 0"
        class="mb-4 rounded border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-200"
      >
        <p>{{ t('nodeView.settingsInvalid') }}</p>
        <ul class="mt-1 list-disc space-y-0.5 pl-5">
          <li v-for="item in config.invalid_config" :key="item.key" class="break-words">
            <span class="font-mono">{{ item.key }}</span
            >{{ t('common.colon') }}{{ item.reason }}
          </li>
        </ul>
      </div>
      <div v-for="group in groups" :key="group.title" class="panel mb-4 px-4 py-3">
        <h3 class="mb-2 text-sm font-medium text-gray-300">{{ t(group.title) }}</h3>
        <dl class="divide-y divide-gray-800 text-xs">
          <div
            v-for="row in group.rows"
            :key="row.key"
            class="grid gap-x-4 py-1.5 sm:grid-cols-2"
            :data-key="row.key"
          >
            <dt class="text-gray-400" :class="{ 'font-mono': row.label === null }">
              {{ row.label === null ? row.key : t(row.label) }}
            </dt>
            <dd class="font-mono break-all text-gray-200">{{ valueText(row.value) }}</dd>
          </div>
        </dl>
      </div>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref, shallowRef, watch } from 'vue'
import {
  clusterApi,
  type ClusterNodesDTO,
  type ClusterSettings,
  type ClusterSyncNode,
} from '@/cluster'
import { clusterErrorText, codeText } from '@/clusterStore'
import {
  CLUSTER_SETTINGS,
  settingInvalid,
  settingsPatch,
  type ClusterSettingField,
} from '@/clusterView'
import { confirmAction } from '@/confirm'
import { useI18n } from '@/i18n'
import { copyOrManual } from '@/vault'
import UiIcon from './UiIcon.vue'

// ClusterSettingsCard 是服务器页里的多服务器设置（C3 提交 9，D31：不在服务配置页）：四个容量与优先级的键（只提交改了的）、主控公钥、
// 把设置同步到全部节点、关闭主控模式。list 为最近一次读到的节点列表：主控公钥以它的为准（第一次添加服务器时才生成，而设置只在打开时
// 读一次）
const props = defineProps<{ list: ClusterNodesDTO }>()
const emit = defineEmits<{
  loaded: [settings: ClusterSettings]
  refresh: []
  modeOff: []
  notice: [message: string, tone: 'success' | 'error']
}>()

const { t, tf } = useI18n()
const saved = shallowRef<ClusterSettings | null>(null)
const form = reactive<Record<ClusterSettingField, string>>({
  browsers_per_core: '',
  browser_mem_gb: '',
  mem_reserve_gb: '',
  browser_nice: '',
})
const busy = ref<'' | 'save' | 'sync' | 'off'>('')
const error = ref('')
const synced = shallowRef<ClusterSyncNode[] | null>(null)

function apply(settings: ClusterSettings): void {
  saved.value = settings
  for (const { field } of CLUSTER_SETTINGS) form[field] = String(settings[field])
  emit('loaded', settings)
}

let loading = false
async function load(): Promise<void> {
  if (loading) return
  loading = true
  try {
    apply(await clusterApi.settings())
    error.value = ''
  } catch (reason) {
    error.value = clusterErrorText(reason)
  } finally {
    loading = false
  }
}
onMounted(() => void load())
// 打开时没有读到设置的，节点列表每刷新一次就再读一次；读到之后不再读，不盖掉正在改的
watch(
  () => props.list,
  () => {
    if (saved.value === null) void load()
  },
)

const publicKey = computed(() => props.list.public_key || (saved.value?.public_key ?? ''))
const fingerprint = computed(() => props.list.fingerprint || (saved.value?.fingerprint ?? ''))

const rows = computed(() =>
  CLUSTER_SETTINGS.map((spec) => ({
    ...spec,
    locked: saved.value?.from_environment.includes(spec.env) ?? false,
    invalid: saved.value !== null && settingInvalid(spec.field, form[spec.field], saved.value),
    range: tf(spec.integer ? 'cluster.settings.rangeInteger' : 'cluster.settings.range', {
      min: spec.min,
      max: spec.max,
    }),
  })),
)
const patch = computed(() => (saved.value === null ? null : settingsPatch(form, saved.value)))
const changed = computed(() => patch.value !== null && Object.keys(patch.value).length > 0)

async function run(kind: 'save' | 'sync' | 'off', action: () => Promise<void>): Promise<void> {
  if (busy.value !== '') return
  busy.value = kind
  error.value = ''
  try {
    await action()
  } catch (reason) {
    error.value = clusterErrorText(reason)
  } finally {
    busy.value = ''
  }
}

const save = () =>
  run('save', async () => {
    if (patch.value === null || !changed.value) return
    const result = await clusterApi.saveSettings(patch.value)
    if (!('public_key' in result)) return
    apply(result)
    emit('notice', t('cluster.settings.saved'), 'success')
    emit('refresh')
  })

const sync = () =>
  run('sync', async () => {
    synced.value = null
    synced.value = (await clusterApi.sync()).nodes
    emit('refresh')
  })

async function turnOff(): Promise<void> {
  const confirmed = await confirmAction(
    t('cluster.settings.disableConfirm'),
    t('cluster.settings.disable'),
  )
  if (!confirmed) return
  await run('off', async () => {
    await clusterApi.saveSettings({ mode: 'off' })
    emit('notice', t('cluster.settings.disabled'), 'success')
    emit('modeOff')
  })
}

async function copyKey(): Promise<void> {
  if ((await copyOrManual(publicKey.value)) === 'copied') {
    emit('notice', t('common.copied'), 'success')
  }
}

function syncText(node: ClusterSyncNode): string {
  if (!node.ok) return tf('servers.syncFailed', { error: codeText(node.code, node.error) })
  return node.changed.length === 0
    ? t('servers.syncUnchanged')
    : tf('servers.syncChanged', { keys: node.changed.join(t('common.listSep')) })
}
</script>

<template>
  <section class="panel space-y-3 px-4 py-3" data-testid="cluster-settings">
    <h3 class="font-bold text-gray-100">{{ t('cluster.settings.title') }}</h3>
    <p class="text-xs leading-5 text-gray-500">{{ t('cluster.settings.formula') }}</p>
    <p
      v-if="saved?.mode_invalid_in_file"
      class="rounded border border-amber-500/40 bg-amber-500/10 px-2 py-1.5 text-xs text-amber-200"
      role="alert"
    >
      {{ t('cluster.settings.modeInvalid') }}
    </p>
    <template v-if="saved">
      <div class="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <label v-for="row in rows" :key="row.field" class="block text-xs">
          <span class="mb-1 block text-gray-400">
            {{ t(`cluster.settings.${row.field}`) }}
          </span>
          <input
            v-model="form[row.field]"
            class="input w-full"
            inputmode="decimal"
            autocomplete="off"
            :disabled="row.locked || busy !== ''"
            :aria-invalid="row.invalid"
            :class="{ 'border-red-500!': row.invalid && !row.locked }"
            :data-testid="`cluster-${row.field}`"
            @keydown.enter="save"
          />
          <span class="mt-1 block text-gray-500">
            {{ row.locked ? tf('cluster.settings.locked', { key: row.env }) : row.range }}
          </span>
        </label>
      </div>
      <p class="text-xs text-gray-500">{{ t('cluster.settings.niceHelp') }}</p>
      <div class="flex flex-wrap items-center gap-2">
        <button
          class="btn btn-primary"
          type="button"
          :disabled="busy !== '' || !changed"
          data-testid="cluster-save"
          @click="save"
        >
          <UiIcon v-if="busy === 'save'" name="spinner" :size="14" />{{ t('common.save') }}
        </button>
        <button
          class="btn"
          type="button"
          :disabled="busy !== ''"
          data-testid="cluster-sync"
          @click="sync"
        >
          <UiIcon v-if="busy === 'sync'" name="spinner" :size="14" />{{
            t('cluster.settings.sync')
          }}
        </button>
        <span v-if="patch === null" class="text-xs text-red-300">
          {{ t('cluster.settings.invalid') }}
        </span>
        <button
          class="btn btn-danger ml-auto"
          type="button"
          :disabled="busy !== ''"
          data-testid="cluster-off"
          @click="turnOff"
        >
          {{ t('cluster.settings.disable') }}
        </button>
      </div>
      <div v-if="synced" class="text-xs" data-testid="cluster-sync-result">
        <p v-if="synced.length === 0" class="text-gray-500">{{ t('cluster.settings.syncNone') }}</p>
        <ul v-else class="space-y-0.5">
          <li v-for="node in synced" :key="node.id" class="flex flex-wrap items-baseline gap-x-2">
            <span class="dot" :class="node.ok ? 'bg-green-500' : 'bg-red-500'"></span>
            <span class="font-bold text-gray-200">{{ node.name }}</span>
            <span class="min-w-0 break-words" :class="node.ok ? 'text-gray-400' : 'text-red-300'">
              {{ syncText(node) }}
            </span>
            <span v-if="node.restart_required" class="text-yellow-300">
              {{ t('servers.restartRequired') }}
            </span>
          </li>
        </ul>
      </div>
      <div class="border-t border-gray-800 pt-3 text-xs">
        <p class="mb-1 text-gray-400">{{ t('cluster.settings.publicKey') }}</p>
        <p v-if="publicKey === ''" class="text-gray-500">
          {{ t('cluster.settings.publicKeyNone') }}
        </p>
        <template v-else>
          <p class="font-mono break-all text-gray-300" data-testid="cluster-public-key">
            {{ publicKey }}
          </p>
          <p class="mt-1 font-mono break-all text-gray-500">{{ fingerprint }}</p>
          <p class="mt-1 text-gray-500">{{ t('cluster.settings.publicKeyHelp') }}</p>
          <button class="btn btn-sm mt-2" type="button" @click="copyKey">
            {{ t('cluster.settings.copyKey') }}
          </button>
        </template>
      </div>
    </template>
    <p v-if="error" class="text-xs break-words text-red-300" role="alert">{{ error }}</p>
  </section>
</template>

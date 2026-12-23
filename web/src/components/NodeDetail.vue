<script setup lang="ts">
import { computed, onMounted, ref, shallowRef, watch } from 'vue'
import { clusterApi, type ClusterNodeDetail, type ClusterNodeRow } from '@/cluster'
import { clusterErrorText, codeText } from '@/clusterStore'
import { hostKeyInfo, hostPort } from '@/clusterView'
import { useI18n } from '@/i18n'
import ProvisionSteps from './ProvisionSteps.vue'

// NodeDetail 是服务器页里展开的一台节点：地址与主机密钥、预检、装机进度、环境比对的不同、最近一次设置同步、浏览器优先级与端口变化。
// 节点列表每刷新一次就重新读一次详情（row 换了对象）
const props = defineProps<{
  row: ClusterNodeRow
  // niceWanted 为主控设置的 nice（设置还没读到时为 null）
  niceWanted: number | null
}>()
const emit = defineEmits<{ restart: [] }>()

const { locale, t, tf } = useI18n()
const detail = shallowRef<ClusterNodeDetail | null>(null)
const error = ref('')
let loading = false

async function load(): Promise<void> {
  if (loading) return
  loading = true
  try {
    detail.value = await clusterApi.node(props.row.id)
    error.value = ''
  } catch (reason) {
    error.value = clusterErrorText(reason)
  } finally {
    loading = false
  }
}
onMounted(() => void load())
watch(
  () => props.row,
  () => void load(),
)

const hostKey = computed(() => `${hostKeyInfo(props.row.key_type).name} ${props.row.fingerprint}`)
const preflight = computed(() => {
  const value = detail.value?.preflight
  if (!value) return ''
  return tf('servers.preflightText', {
    os: value.os,
    arch: value.arch,
    glibc: value.glibc,
    cpus: value.cpus,
    memory: (value.mem_total_mb / 1024).toFixed(1),
  })
})
const syncText = computed(() => {
  const last = detail.value?.last_sync
  if (!last) return t('servers.lastSyncNever')
  const time = new Date(last.time).toLocaleString(locale.value, { hour12: false })
  if (!last.ok) {
    return `${time} · ${tf('servers.syncFailed', { error: codeText(last.code, last.error) })}`
  }
  const changed =
    last.changed.length === 0
      ? t('servers.syncUnchanged')
      : tf('servers.syncChanged', { keys: last.changed.join(t('common.listSep')) })
  return `${time} · ${changed}`
})
const niceText = computed(() =>
  props.niceWanted === null
    ? '—'
    : tf('servers.niceText', {
        want: props.niceWanted,
        got: props.row.browser_nice ?? t('servers.niceNone'),
      }),
)
</script>

<template>
  <div class="space-y-3 px-1 py-2 text-xs" data-testid="node-detail">
    <p v-if="error" class="text-red-300" role="alert">{{ error }}</p>
    <dl
      class="grid grid-cols-1 gap-x-6 gap-y-1.5 sm:grid-cols-[auto_1fr] lg:grid-cols-[auto_1fr_auto_1fr]"
    >
      <dt class="text-gray-500">{{ t('servers.address') }}</dt>
      <dd class="font-mono break-all">{{ hostPort(row.host, row.ssh_port) }}</dd>
      <dt class="text-gray-500">{{ t('servers.installDir') }}</dt>
      <dd class="font-mono break-all">{{ row.install_dir }}</dd>
      <dt class="text-gray-500">{{ t('servers.nodePort') }}</dt>
      <dd class="font-mono">{{ row.node_port > 0 ? `127.0.0.1:${row.node_port}` : '—' }}</dd>
      <dt class="text-gray-500">{{ t('servers.hostKey') }}</dt>
      <dd class="font-mono break-all">
        {{ hostKey }}
        <span v-if="detail" class="font-sans text-gray-500">
          （{{
            detail.fingerprint_verified
              ? t('servers.fingerprintVerified')
              : t('servers.fingerprintUnverified')
          }}）
        </span>
      </dd>
      <template v-if="detail">
        <dt class="text-gray-500">{{ t('servers.addedAt') }}</dt>
        <dd>{{ new Date(detail.added_at).toLocaleString(locale, { hour12: false }) }}</dd>
        <dt class="text-gray-500">{{ t('servers.restrictFrom') }}</dt>
        <dd>{{ detail.restrict_from ? t('nodeView.on') : t('nodeView.off') }}</dd>
        <template v-if="preflight">
          <dt class="text-gray-500">{{ t('servers.preflight') }}</dt>
          <dd>
            {{ preflight }}
            <span class="block text-gray-500">{{ t('servers.preflightNote') }}</span>
          </dd>
        </template>
        <dt class="text-gray-500">{{ t('servers.lastSync') }}</dt>
        <dd class="break-words" :class="detail.last_sync?.ok === false ? 'text-red-300' : ''">
          {{ syncText }}
        </dd>
      </template>
      <dt class="text-gray-500">{{ t('servers.nice') }}</dt>
      <dd>{{ niceText }}</dd>
      <dt class="text-gray-500">{{ t('servers.portReports') }}</dt>
      <dd>{{ row.port_reports }}</dd>
    </dl>
    <p v-if="row.restart_required" class="flex flex-wrap items-center gap-2 text-yellow-300">
      {{ t('servers.restartRequiredHelp') }}
      <button class="btn btn-sm" type="button" @click="emit('restart')">
        {{ t('servers.restartNode') }}
      </button>
    </p>
    <div v-if="detail && detail.parity.length > 0">
      <p class="mb-1 text-gray-500">{{ t('servers.parity') }}</p>
      <ul class="list-disc space-y-0.5 pl-5 text-yellow-300">
        <li v-for="(line, index) in detail.parity" :key="index" class="break-words">{{ line }}</li>
      </ul>
    </div>
    <div v-if="detail">
      <p class="mb-1 text-gray-500">{{ t('servers.progress') }}</p>
      <ProvisionSteps :steps="detail.provision.steps" />
    </div>
  </div>
</template>

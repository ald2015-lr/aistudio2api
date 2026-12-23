<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import {
  ClusterApiError,
  clusterApi,
  type ClusterNodeRow,
  type ClusterRevealResult,
} from '@/cluster'
import { clusterErrorText } from '@/clusterStore'
import { MAX_CAPACITY, nodeActions, parseInteger } from '@/clusterView'
import { useI18n } from '@/i18n'
import { copyOrManual, SECRET_INPUT_ATTRS } from '@/vault'
import UiIcon from './UiIcon.vue'

// NodeActionDialog 是一行节点的三个对话框（C3 提交 9）：删除（可选清数据，删除失败过的另给强制删除）、显示直连管理地址（先确认，
// 地址与令牌只在这个对话框开着时留在内存里，D22）、容量覆盖值（D33）
export type NodeDialogKind = 'remove' | 'reveal' | 'capacity'

const props = defineProps<{ kind: NodeDialogKind; row: ClusterNodeRow }>()
const emit = defineEmits<{
  close: []
  refresh: []
  notice: [message: string, tone: 'success' | 'error']
}>()

const { t, tf } = useI18n()
const busy = ref(false)
const error = ref('')

// accountsUnknown 为刚才因为查不到节点上的账户数被拒：可以保留数据，或强制删除
const accountsUnknown = ref(false)
// forceOffered 为提供强制删除：上次删除失败、记录停在删除中，或上面这种
const forceOffered = computed(() => accountsUnknown.value || nodeActions(props.row).force)
const wipe = ref(true)
const force = ref(false)

const revealed = ref<ClusterRevealResult | null>(null)
const revealHost = computed(() => `${props.row.id}.localhost`)

const capacityText = ref(String(props.row.capacity_override))
const capacityValue = computed(() => parseInteger(capacityText.value, 0, MAX_CAPACITY))

const title = computed(() => {
  const values = { name: props.row.name }
  if (props.kind === 'remove') return tf('servers.removeTitle', values)
  if (props.kind === 'reveal') return tf('servers.revealTitle', values)
  return tf('servers.capacityTitle', values)
})

async function run(action: () => Promise<void>): Promise<void> {
  if (busy.value) return
  busy.value = true
  error.value = ''
  try {
    await action()
  } catch (reason) {
    error.value = clusterErrorText(reason)
    accountsUnknown.value =
      reason instanceof ClusterApiError && reason.code === 'cluster_node_accounts_unknown'
  } finally {
    busy.value = false
  }
}

const remove = () =>
  run(async () => {
    await clusterApi.remove(props.row.id, { wipe: wipe.value, force: force.value })
    emit('notice', tf('servers.removeStarted', { name: props.row.name }), 'success')
    emit('refresh')
    emit('close')
  })

const reveal = () =>
  run(async () => {
    revealed.value = await clusterApi.reveal(props.row.id)
  })

const saveCapacity = () =>
  run(async () => {
    if (capacityValue.value === null) return
    const row = await clusterApi.setCapacity(props.row.id, capacityValue.value)
    emit(
      'notice',
      tf('servers.capacitySaved', { name: row.name, capacity: row.capacity }),
      'success',
    )
    emit('refresh')
    emit('close')
  })

async function copy(text: string): Promise<void> {
  if ((await copyOrManual(text)) === 'copied') emit('notice', t('common.copied'), 'success')
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key === 'Escape') emit('close')
}
onMounted(() => document.addEventListener('keydown', onKeydown))
onBeforeUnmount(() => document.removeEventListener('keydown', onKeydown))
</script>

<template>
  <Teleport to="body">
    <div class="modal-overlay" :data-testid="`node-${kind}`">
      <div
        class="mx-4 max-h-[90vh] w-full max-w-lg overflow-y-auto rounded-lg border border-line bg-panel p-5 shadow-xl"
        role="dialog"
        aria-modal="true"
        :aria-label="title"
      >
        <div class="mb-3 flex items-start justify-between gap-3">
          <h3 class="min-w-0 text-base font-bold break-words text-white">{{ title }}</h3>
          <button
            class="rounded p-1 text-gray-500 hover:bg-raised hover:text-white"
            type="button"
            :aria-label="t('common.close')"
            @click="emit('close')"
          >
            <UiIcon name="close" :size="16" />
          </button>
        </div>

        <div v-if="kind === 'remove'" class="space-y-3 text-sm text-gray-300">
          <p>{{ t('servers.removeIntro') }}</p>
          <label class="flex items-start gap-2">
            <input v-model="wipe" type="checkbox" class="mt-1" :disabled="force" />
            <span>
              {{ t('servers.removeWipe') }}
              <span class="block text-xs text-gray-500">{{ t('servers.removeKeep') }}</span>
            </span>
          </label>
          <div class="text-xs text-gray-400">
            <p>{{ t('servers.removeLeftover') }}</p>
            <ul class="mt-1 list-disc space-y-0.5 pl-5">
              <li>{{ t('servers.removeLeftoverSystem') }}</li>
              <li>{{ t('servers.removeLeftoverFiles') }}</li>
              <li>{{ tf('servers.removeLeftoverDir', { dir: row.install_dir }) }}</li>
            </ul>
          </div>
          <label
            v-if="forceOffered"
            class="flex items-start gap-2 rounded border border-red-500/40 bg-red-500/10 px-2 py-1.5"
          >
            <input v-model="force" type="checkbox" class="mt-1" data-testid="node-remove-force" />
            <span class="text-red-200">
              {{ t('servers.removeForce') }}
              <span class="block text-xs text-red-200/80">{{ t('servers.removeForceHelp') }}</span>
            </span>
          </label>
        </div>

        <div v-else-if="kind === 'reveal'" class="space-y-3 text-sm text-gray-300">
          <template v-if="revealed === null">
            <p>{{ t('servers.revealIntro') }}</p>
          </template>
          <template v-else>
            <div>
              <p class="mb-1 text-xs text-gray-400">{{ t('servers.revealStepSSH') }}</p>
              <div class="flex gap-2">
                <input
                  class="input min-w-0 flex-1 font-mono text-xs"
                  :value="revealed.ssh_hint"
                  v-bind="SECRET_INPUT_ATTRS"
                  readonly
                />
                <button class="btn" type="button" @click="copy(revealed.ssh_hint)">
                  {{ t('common.copy') }}
                </button>
              </div>
            </div>
            <div>
              <p class="mb-1 text-xs text-gray-400">{{ t('servers.revealStepOpen') }}</p>
              <div class="flex gap-2">
                <input
                  class="input min-w-0 flex-1 font-mono text-xs"
                  :value="revealed.local_url"
                  v-bind="SECRET_INPUT_ATTRS"
                  readonly
                  data-testid="node-reveal-url"
                />
                <button class="btn" type="button" @click="copy(revealed.local_url)">
                  {{ t('common.copy') }}
                </button>
              </div>
            </div>
            <ul class="list-disc space-y-1 pl-5 text-xs text-gray-400">
              <li class="text-yellow-300">{{ t('servers.revealOnlyHere') }}</li>
              <li>{{ tf('servers.revealSafari', { host: revealHost }) }}</li>
              <li>{{ t('servers.revealClipboard') }}</li>
            </ul>
          </template>
        </div>

        <div v-else class="space-y-3 text-sm text-gray-300">
          <p class="text-xs text-gray-400">{{ t('servers.capacityHelp') }}</p>
          <div class="flex items-center gap-3">
            <input
              v-model="capacityText"
              class="input w-28"
              inputmode="numeric"
              :aria-label="title"
              :aria-invalid="capacityValue === null"
              @keydown.enter="saveCapacity"
            />
            <span class="text-xs text-gray-400">
              {{ tf('servers.capacityCurrent', { capacity: row.capacity }) }}
            </span>
          </div>
          <p v-if="capacityValue === null" class="text-xs text-red-300">
            {{ t('cluster.block.capacity') }}
          </p>
        </div>

        <p
          v-if="error"
          class="mt-3 rounded border border-red-500/40 bg-red-500/10 px-2 py-1.5 text-xs break-words text-red-300"
          role="alert"
        >
          {{ error }}
          <span v-if="accountsUnknown" class="mt-1 block text-red-200">
            {{ t('servers.removeUnknownHint') }}
          </span>
        </p>
        <div class="mt-5 flex justify-end gap-2">
          <button class="btn" type="button" @click="emit('close')">
            {{ revealed === null ? t('common.cancel') : t('common.close') }}
          </button>
          <button
            v-if="kind === 'remove'"
            class="btn btn-danger"
            type="button"
            :disabled="busy"
            data-testid="node-remove-submit"
            @click="remove"
          >
            {{ t('servers.remove') }}
          </button>
          <button
            v-else-if="kind === 'reveal' && revealed === null"
            class="btn btn-primary"
            type="button"
            :disabled="busy"
            data-testid="node-reveal-submit"
            @click="reveal"
          >
            {{ t('servers.revealShow') }}
          </button>
          <button
            v-else-if="kind === 'capacity'"
            class="btn btn-primary"
            type="button"
            :disabled="busy || capacityValue === null"
            @click="saveCapacity"
          >
            {{ t('common.save') }}
          </button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { useUnsavedGuard } from '@/assetRecovery'
import { ClusterApiError, clusterApi, type ClusterNodeDetail, type ClusterNodeRow } from '@/cluster'
import { clusterErrorText, codeText, nodeStateText } from '@/clusterStore'
import {
  addBody,
  confirmBlock,
  expectedState,
  hostKeyInfo,
  needsPlaintextAck,
  newWizard,
  parseInteger,
  probeBlock,
  PROVISION_STEPS,
  retryBody,
  retryMode,
  retryWizard,
  stepLabelKey,
  submitBlock,
  wizardReducer,
  type WizardBlock,
  type WizardEvent,
  type WizardFields,
  type WizardState,
  type WizardStep,
} from '@/clusterView'
import { useI18n, type TranslationKey } from '@/i18n'
import { SECRET_INPUT_ATTRS } from '@/vault'
import ProvisionSteps from './ProvisionSteps.vue'
import UiIcon from './UiIcon.vue'

// AddServerWizard 是添加服务器的向导，也用来重试失败的装机与重新授权（C3 提交 9，规则都在 clusterView.ts 的 wizardReducer）：
// 填地址获取指纹 → 核对指纹 → 填登录与安装 → 看装机进度。target 不为 null 时对这台已有的节点重试或重新授权，detail 为它的详情
// （按失败的那一步的类别判断是哪一种）。
// 密码（§0.9 第 1 项）：只在这个输入框里，提交时直接读出来拼进请求正文，不放进任何响应式状态；每次回答（成功或失败）之后清空。
// 输入框不在 <form> 里，不会触发浏览器的保存密码
const props = defineProps<{
  names: string[]
  target: ClusterNodeRow | null
  detail: ClusterNodeDetail | null
}>()
const emit = defineEmits<{ close: []; refresh: [] }>()

const { t, tf } = useI18n()
const plaintext = needsPlaintextAck(window.location.protocol, window.location.hostname)

// failedCategory 为失败的那一步的类别（详情里才有）
function failedCategory(detail: ClusterNodeDetail | null): string {
  return detail?.provision.steps.find((step) => step.state === 'failed')?.category ?? ''
}

function initialState(): WizardState {
  if (props.target === null) return newWizard(plaintext, props.names)
  const mode = retryMode(props.target.state, failedCategory(props.detail))
  return retryWizard(props.target, mode, props.target.provision.need_root, plaintext)
}

const state = ref<WizardState>(initialState())
// 向导开着时节点列表照常刷新：别处添加的节点占了名称，提交之前就拦下（服务端先取走探测结果再查名称，被拒之后要从头获取指纹）
watch(
  () => props.names,
  (names) => dispatch({ type: 'names', names }),
)
const passwordInput = ref<HTMLInputElement | null>(null)

function dispatch(event: WizardEvent): void {
  state.value = wizardReducer(state.value, event)
}

// field 为一个输入框的 v-model
function field<K extends keyof WizardFields>(key: K) {
  return computed<WizardFields[K]>({
    get: () => state.value[key],
    set: (value) => dispatch({ type: 'edit', fields: { [key]: value } }),
  })
}
const host = field('host')
const sshPort = field('sshPort')
const expected = field('expected')
const unverified = field('unverified')
const user = field('user')
const installDir = field('installDir')
const name = field('name')
const capacity = field('capacity')
const disableRootPassword = field('disableRootPassword')
const ufw = field('ufw')
const controllerIPChanges = field('controllerIPChanges')
const plaintextAck = field('plaintextAck')

function onPasswordInput(): void {
  dispatch({ type: 'edit', fields: { hasPassword: passwordInput.value?.value !== '' } })
}

function failed(reason: unknown): WizardEvent {
  return reason instanceof ClusterApiError
    ? { type: 'failed', code: reason.code, message: reason.message }
    : { type: 'failed', code: '', message: clusterErrorText(reason) }
}

async function probe(): Promise<void> {
  dispatch({ type: 'probe-start' })
  if (state.value.busy !== 'probe') return
  try {
    const result = await clusterApi.probe({
      host: state.value.host.trim(),
      ssh_port: parseInteger(state.value.sshPort, 1, 65535) ?? 0,
    })
    dispatch({ type: 'probe-done', result })
  } catch (reason) {
    dispatch(failed(reason))
  }
}

async function submit(): Promise<void> {
  dispatch({ type: 'submit-start' })
  if (state.value.busy !== 'submit') return
  const current = state.value
  const input = passwordInput.value
  try {
    const result =
      current.mode === 'add'
        ? await clusterApi.add(addBody(current, input?.value ?? ''))
        : await clusterApi.retry(current.nodeID, retryBody(current, input?.value ?? ''))
    dispatch({ type: 'submit-done', nodeID: result.node_id })
    emit('refresh')
  } catch (reason) {
    dispatch(failed(reason))
  } finally {
    if (input !== null) input.value = ''
  }
}

// ---------- 装机进度 ----------

// PROGRESS_MS 为看进度时读节点详情的间隔
const PROGRESS_MS = 2000
const progress = shallowRef<ClusterNodeDetail | null>(null)
const progressError = ref('')
let progressTimer: number | undefined
let loading = false

const finished = computed(
  () => progress.value?.provision.state === 'done' || progress.value?.provision.state === 'failed',
)

async function loadProgress(): Promise<void> {
  if (loading || state.value.step !== 'progress') return
  loading = true
  try {
    progress.value = await clusterApi.node(state.value.nodeID)
    progressError.value = ''
    if (finished.value) {
      stopProgress()
      emit('refresh')
    }
  } catch (reason) {
    progressError.value = clusterErrorText(reason)
  } finally {
    loading = false
  }
}

function stopProgress(): void {
  window.clearInterval(progressTimer)
  progressTimer = undefined
}

watch(
  () => state.value.step,
  (step) => {
    stopProgress()
    progress.value = null
    if (step !== 'progress') return
    void loadProgress()
    progressTimer = window.setInterval(() => {
      if (document.visibilityState === 'visible') void loadProgress()
    }, PROGRESS_MS)
  },
)

const failedStep = computed(() => {
  const failedName = progress.value?.provision.failed_step ?? ''
  const index = (PROVISION_STEPS as readonly string[]).indexOf(failedName)
  if (progress.value?.provision.state !== 'failed') return ''
  const key = stepLabelKey(failedName)
  return tf('cluster.wizard.failed', {
    step: index + 1,
    name: key === undefined ? failedName : t(key),
  })
})
const warnings = computed(
  () =>
    progress.value?.provision.steps.reduce((count, step) => count + step.warnings.length, 0) ?? 0,
)

// retry 从进度页重试失败的装机：不要密码的直接再提交
async function retry(): Promise<void> {
  const detail = progress.value
  if (detail === null) return
  const mode = retryMode(detail.state, failedCategory(detail))
  dispatch({ type: 'reopen', mode, needRoot: detail.provision.need_root })
  if (submitBlock(state.value) === null) await submit()
}

// ---------- 显示 ----------

const STEPS: { step: WizardStep; label: TranslationKey }[] = [
  { step: 'probe', label: 'cluster.wizard.stepProbe' },
  { step: 'confirm', label: 'cluster.wizard.stepConfirm' },
  { step: 'form', label: 'cluster.wizard.stepForm' },
  { step: 'progress', label: 'cluster.wizard.stepProgress' },
]
const stepIndex = computed(() => STEPS.findIndex((item) => item.step === state.value.step))
// fromProbe 为这次要走获取与核对指纹两步（添加与重新确认主机密钥）；只重试或只要密码的不显示步骤条
const fromProbe = computed(() => state.value.mode === 'add' || state.value.mode === 'repin')

const nodeName = computed(
  () => progress.value?.name ?? props.target?.name ?? (state.value.name.trim() || state.value.host),
)
const title = computed(() => {
  const values = { name: nodeName.value }
  if (state.value.step === 'progress') return tf('cluster.wizard.progressTitle', values)
  if (state.value.mode === 'add') return t('cluster.wizard.addTitle')
  if (state.value.mode === 'retry') return tf('cluster.wizard.retryTitle', values)
  return tf('cluster.wizard.reauthorizeTitle', values)
})
const submitLabel = computed<TranslationKey>(() => {
  if (state.value.mode === 'add') return 'cluster.wizard.submit'
  return state.value.mode === 'retry'
    ? 'cluster.wizard.submitRetry'
    : 'cluster.wizard.submitReauthorize'
})

const hostKey = computed(() => hostKeyInfo(state.value.probe?.key_type ?? 'ssh-ed25519'))
const command = computed(() => `ssh-keygen -lf ${hostKey.value.file}`)
const expectedCheck = computed(() => expectedState(state.value))

const probeReason = computed(() => probeBlock(state.value))
const confirmReason = computed(() => confirmBlock(state.value))
const submitReason = computed(() => submitBlock(state.value))
// QUIET 为还没填时不显示的原因：刚打开就满眼红字没有意义，按钮照样点不了
const QUIET: readonly WizardBlock[] = ['host', 'password', 'unverified', 'expectedRequired']
function blockText(block: WizardBlock | null): string {
  if (block === null) return ''
  if (block === 'host' && state.value.host === '') return ''
  if (block !== 'host' && QUIET.includes(block)) return ''
  return t(`cluster.block.${block}`)
}

const errorText = computed(() =>
  state.value.error === null ? '' : codeText(state.value.error.code, state.value.error.message),
)

// 填到一半时登记为未保存的输入：页面文件更新后不自动刷新
useUnsavedGuard(() => state.value.step !== 'progress' && state.value.host !== '')

// 填到一半时 Esc 同样不关（见模板里遮罩的说明）
function onKeydown(event: KeyboardEvent): void {
  if (event.key !== 'Escape' || state.value.busy !== '') return
  if (state.value.step === 'progress' || state.value.host === '' || props.target !== null) {
    emit('close')
  }
}
onMounted(() => document.addEventListener('keydown', onKeydown))
onBeforeUnmount(() => {
  document.removeEventListener('keydown', onKeydown)
  stopProgress()
})
</script>

<template>
  <Teleport to="body">
    <!-- 点遮罩不关：填了一半的内容会丢 -->
    <div class="modal-overlay" data-testid="add-server">
      <div
        class="mx-4 flex max-h-[92vh] w-full max-w-2xl flex-col rounded-lg border border-line bg-panel shadow-xl"
        role="dialog"
        aria-modal="true"
        :aria-label="title"
      >
        <div class="flex items-start justify-between gap-3 border-b border-line px-5 py-4">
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

        <div class="min-h-0 flex-1 space-y-4 overflow-y-auto px-5 py-4 text-sm text-gray-300">
          <ol v-if="fromProbe" class="flex flex-wrap gap-x-4 gap-y-1 text-xs">
            <li
              v-for="(item, index) in STEPS"
              :key="item.step"
              :class="
                index === stepIndex
                  ? 'font-bold text-blue-300'
                  : index < stepIndex
                    ? 'text-gray-300'
                    : 'text-gray-600'
              "
              :aria-current="index === stepIndex ? 'step' : undefined"
            >
              {{ index + 1 }}. {{ t(item.label) }}
            </li>
          </ol>

          <p
            v-if="state.mode === 'repin' && state.step !== 'progress'"
            class="rounded border border-red-500/40 bg-red-500/10 px-3 py-2 text-xs leading-5 text-red-200"
            role="alert"
          >
            {{ t('cluster.wizard.repinHelp') }}
          </p>

          <!-- 1. 地址 -->
          <template v-if="state.step === 'probe'">
            <p v-if="state.mode === 'add'" class="text-xs leading-5 text-gray-400">
              {{ t('cluster.wizard.requirements') }}
            </p>
            <div class="grid gap-3 sm:grid-cols-[1fr_8rem]">
              <label class="block">
                <span class="mb-1 block text-xs text-gray-400">{{ t('cluster.wizard.host') }}</span>
                <input
                  v-model="host"
                  class="input w-full font-mono"
                  autocomplete="off"
                  spellcheck="false"
                  :readonly="state.mode !== 'add'"
                  :disabled="state.busy !== ''"
                  data-testid="wizard-host"
                  @keydown.enter="probe"
                />
              </label>
              <label class="block">
                <span class="mb-1 block text-xs text-gray-400">{{ t('cluster.wizard.port') }}</span>
                <input
                  v-model="sshPort"
                  class="input w-full font-mono"
                  inputmode="numeric"
                  autocomplete="off"
                  :readonly="state.mode !== 'add'"
                  :disabled="state.busy !== ''"
                  data-testid="wizard-port"
                  @keydown.enter="probe"
                />
              </label>
            </div>
            <p class="text-xs text-gray-500">{{ t('cluster.wizard.probeHelp') }}</p>
          </template>

          <!-- 2. 核对指纹 -->
          <template v-else-if="state.step === 'confirm' && state.probe">
            <div>
              <p class="mb-1 text-xs text-gray-400">
                {{ t('cluster.wizard.fingerprint') }} · {{ state.probe.addr }}
              </p>
              <p
                class="rounded border border-line bg-canvas px-3 py-2 font-mono text-xs break-all text-white"
                data-testid="wizard-fingerprint"
              >
                {{ hostKey.name }} {{ state.probe.fingerprint }}
              </p>
              <p class="mt-1 text-xs text-gray-500">
                {{
                  tf('cluster.wizard.expires', { minutes: Math.floor(state.probe.expires_in / 60) })
                }}
              </p>
            </div>
            <p
              v-if="state.mode === 'add' && state.probe.known_node !== ''"
              class="text-xs text-red-300"
            >
              {{ tf('cluster.wizard.knownNode', { name: state.probe.known_node }) }}
            </p>
            <p v-else-if="state.probe.changed" class="text-xs text-yellow-300">
              {{ t('cluster.wizard.changed') }}
            </p>
            <p v-else-if="state.probe.known" class="text-xs text-green-400">
              {{ t('cluster.wizard.known') }}
            </p>
            <p v-if="state.probe.same_key_as !== ''" class="text-xs text-yellow-300" role="alert">
              {{ tf('cluster.wizard.sameKey', { name: state.probe.same_key_as }) }}
            </p>
            <div>
              <label class="mb-1 block text-xs text-gray-400" for="wizard-expected">
                {{ t('cluster.wizard.expected') }}
              </label>
              <p class="mb-1 text-xs text-gray-500">{{ t('cluster.wizard.expectedHelp') }}</p>
              <code
                class="mb-2 block rounded bg-canvas px-2 py-1 font-mono text-xs break-all text-gray-300 select-all"
                >{{ command }}</code
              >
              <input
                id="wizard-expected"
                v-model="expected"
                class="input w-full font-mono text-xs"
                placeholder="SHA256:"
                autocomplete="off"
                spellcheck="false"
                data-testid="wizard-expected"
              />
              <p
                v-if="expectedCheck !== 'empty'"
                class="mt-1 text-xs"
                :class="expectedCheck === 'match' ? 'text-green-400' : 'text-red-300'"
                role="status"
                data-testid="wizard-expected-check"
              >
                {{
                  expectedCheck === 'match'
                    ? t('cluster.wizard.expectedMatch')
                    : t(
                        expectedCheck === 'format'
                          ? 'cluster.block.expectedFormat'
                          : 'cluster.block.expectedMismatch',
                      )
                }}
              </p>
            </div>
            <label
              v-if="state.mode === 'add' && expectedCheck === 'empty'"
              class="flex items-start gap-2"
            >
              <input
                v-model="unverified"
                type="checkbox"
                class="mt-1"
                data-testid="wizard-unverified"
              />
              <span>
                {{ t('cluster.wizard.unverified') }}
                <span class="block text-xs text-gray-500">
                  {{ t('cluster.wizard.unverifiedHelp') }}
                </span>
              </span>
            </label>
          </template>

          <!-- 3. 登录与安装（重试与重新授权只要密码） -->
          <template v-else-if="state.step === 'form'">
            <p v-if="state.mode === 'retry'" class="text-xs leading-5 text-gray-400">
              {{
                state.needRoot
                  ? t('cluster.wizard.retryPassword')
                  : t('cluster.wizard.retryNoPassword')
              }}
            </p>
            <p v-else-if="state.mode === 'reauthorize'" class="text-xs leading-5 text-gray-400">
              {{ t('cluster.wizard.reauthorizeHelp') }}
            </p>
            <div class="grid gap-3 sm:grid-cols-2">
              <label v-if="state.mode === 'add'" class="block">
                <span class="mb-1 block text-xs text-gray-400">{{ t('cluster.wizard.user') }}</span>
                <input
                  v-model="user"
                  class="input w-full font-mono"
                  autocomplete="off"
                  spellcheck="false"
                  data-testid="wizard-user"
                />
                <span class="mt-1 block text-xs text-gray-500">
                  {{ t('cluster.wizard.userHelp') }}
                </span>
              </label>
              <label v-if="state.needRoot" class="block">
                <span class="mb-1 block text-xs text-gray-400">
                  {{ t('cluster.wizard.password') }}
                </span>
                <input
                  ref="passwordInput"
                  class="input w-full font-mono"
                  type="password"
                  v-bind="SECRET_INPUT_ATTRS"
                  autocomplete="new-password"
                  :disabled="state.busy !== ''"
                  data-testid="wizard-password"
                  @input="onPasswordInput"
                  @keydown.enter="submit"
                />
                <span class="mt-1 block text-xs text-gray-500">
                  {{ t('cluster.wizard.passwordHelp') }}
                </span>
              </label>
            </div>
            <template v-if="state.mode === 'add'">
              <div class="grid gap-3 sm:grid-cols-2">
                <label class="block sm:col-span-2">
                  <span class="mb-1 block text-xs text-gray-400">
                    {{ t('cluster.wizard.installDir') }}
                  </span>
                  <input
                    v-model="installDir"
                    class="input w-full font-mono"
                    autocomplete="off"
                    spellcheck="false"
                    data-testid="wizard-install-dir"
                  />
                  <span class="mt-1 block text-xs text-gray-500">
                    {{ t('cluster.wizard.installDirHelp') }}
                  </span>
                </label>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">
                    {{ t('cluster.wizard.name') }}
                  </span>
                  <input
                    v-model="name"
                    class="input w-full"
                    autocomplete="off"
                    :placeholder="t('cluster.wizard.namePlaceholder')"
                    data-testid="wizard-name"
                  />
                </label>
                <label class="block">
                  <span class="mb-1 block text-xs text-gray-400">
                    {{ t('cluster.wizard.capacity') }}
                  </span>
                  <input
                    v-model="capacity"
                    class="input w-full"
                    inputmode="numeric"
                    autocomplete="off"
                    data-testid="wizard-capacity"
                  />
                  <span class="mt-1 block text-xs text-gray-500">
                    {{ t('cluster.wizard.capacityHelp') }}
                  </span>
                </label>
              </div>
              <div class="space-y-2">
                <label class="flex items-start gap-2 opacity-60">
                  <input type="checkbox" class="mt-1" disabled data-testid="wizard-auto-assign" />
                  <span>{{ t('cluster.wizard.autoAssign') }}</span>
                </label>
                <label class="flex items-start gap-2">
                  <input v-model="disableRootPassword" type="checkbox" class="mt-1" />
                  <span>
                    {{ t('cluster.wizard.disableRoot') }}
                    <span class="block text-xs text-gray-500">
                      {{ t('cluster.wizard.disableRootHelp') }}
                    </span>
                  </span>
                </label>
                <label class="flex items-start gap-2">
                  <input v-model="ufw" type="checkbox" class="mt-1" />
                  <span>
                    {{ t('cluster.wizard.ufw') }}
                    <span class="block text-xs text-gray-500">{{
                      t('cluster.wizard.ufwHelp')
                    }}</span>
                  </span>
                </label>
                <label class="flex items-start gap-2">
                  <input v-model="controllerIPChanges" type="checkbox" class="mt-1" />
                  <span>
                    {{ t('cluster.wizard.ipChanges') }}
                    <span class="block text-xs text-gray-500">
                      {{ t('cluster.wizard.ipChangesHelp') }}
                    </span>
                  </span>
                </label>
              </div>
            </template>
            <div
              v-if="state.needRoot && state.plaintext"
              class="rounded border border-red-500/40 bg-red-500/10 px-3 py-2"
              role="alert"
              data-testid="wizard-plaintext"
            >
              <p class="text-red-300">{{ t('cluster.wizard.plaintext') }}</p>
              <label class="mt-1 flex items-start gap-2 text-red-200">
                <input
                  v-model="plaintextAck"
                  type="checkbox"
                  class="mt-1"
                  data-testid="wizard-plaintext-ack"
                />
                <span>{{ t('cluster.wizard.plaintextAck') }}</span>
              </label>
            </div>
          </template>

          <!-- 4. 装机进度 -->
          <template v-else-if="state.step === 'progress'">
            <p v-if="progress === null && progressError === ''" class="text-xs text-gray-500">
              {{ t('common.loading') }}
            </p>
            <template v-if="progress">
              <p
                v-if="progress.provision.state === 'done'"
                class="text-green-400"
                role="status"
                data-testid="wizard-done"
              >
                {{ t('cluster.wizard.done') }}
                <span v-if="warnings > 0" class="text-yellow-300">
                  {{ tf('cluster.wizard.doneWarnings', { count: warnings }) }}
                </span>
              </p>
              <p v-else-if="failedStep !== ''" class="text-red-300" role="alert">
                {{ failedStep }}
              </p>
              <p v-else class="text-xs text-gray-400" role="status">
                {{ nodeStateText(progress) }} · {{ t('cluster.wizard.running') }}
              </p>
              <ProvisionSteps :steps="progress.provision.steps" />
            </template>
            <p v-if="progressError" class="text-xs text-red-300" role="alert">
              {{ progressError }}
            </p>
          </template>

          <p
            v-if="errorText"
            class="rounded border border-red-500/40 bg-red-500/10 px-3 py-2 text-xs break-words text-red-300"
            role="alert"
            data-testid="wizard-error"
          >
            {{ errorText }}
          </p>
        </div>

        <div class="flex flex-wrap items-center gap-2 border-t border-line px-5 py-3">
          <button
            v-if="state.step === 'confirm' || (state.step === 'form' && state.probe !== null)"
            class="btn"
            type="button"
            :disabled="state.busy !== ''"
            @click="dispatch({ type: 'back' })"
          >
            {{ t('cluster.wizard.back') }}
          </button>
          <template v-if="state.step === 'probe'">
            <span class="ml-auto text-xs text-red-300">{{ blockText(probeReason) }}</span>
            <button
              class="btn btn-primary"
              type="button"
              :disabled="state.busy !== '' || probeReason !== null"
              data-testid="wizard-probe"
              @click="probe"
            >
              <UiIcon v-if="state.busy === 'probe'" name="spinner" :size="14" />
              {{ t('cluster.wizard.probe') }}
            </button>
          </template>
          <template v-else-if="state.step === 'confirm'">
            <button class="btn ml-auto" type="button" :disabled="state.busy !== ''" @click="probe">
              {{ t('cluster.wizard.probeAgain') }}
            </button>
            <button
              class="btn btn-primary"
              type="button"
              :disabled="confirmReason !== null || state.busy !== ''"
              data-testid="wizard-confirm"
              @click="dispatch({ type: 'confirm' })"
            >
              {{ t('cluster.wizard.confirm') }}
            </button>
          </template>
          <template v-else-if="state.step === 'form'">
            <span class="ml-auto min-w-0 text-right text-xs break-words text-red-300">
              {{ blockText(submitReason) }}
            </span>
            <button
              class="btn btn-primary"
              type="button"
              :disabled="state.busy !== '' || submitReason !== null"
              data-testid="wizard-submit"
              @click="submit"
            >
              <UiIcon v-if="state.busy === 'submit'" name="spinner" :size="14" />
              {{ t(submitLabel) }}
            </button>
          </template>
          <template v-else>
            <button
              v-if="progress?.provision.state === 'failed'"
              class="btn btn-primary ml-auto"
              type="button"
              data-testid="wizard-retry"
              @click="retry"
            >
              {{ t('servers.retry') }}
            </button>
            <button
              class="btn"
              :class="progress?.provision.state === 'failed' ? '' : 'ml-auto'"
              type="button"
              @click="emit('close')"
            >
              {{ t('common.close') }}
            </button>
          </template>
        </div>
      </div>
    </div>
  </Teleport>
</template>

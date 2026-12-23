<script setup lang="ts">
import type { ClusterProvisionStep } from '@/cluster'
import { formatSeconds, stepLabelKey, type Tone } from '@/clusterView'
import { TONE_DOT, TONE_TEXT } from '@/clusterStore'
import { useI18n } from '@/i18n'
import { controllerClock, elapsedSecondsSince, useSecondClock } from '@/serverClock'

// ProvisionSteps 列出装机的 16 步（向导的最后一步与节点详情共用）：状态、用时、警告、失败的原因，输出按需展开（服务端已打码）
const props = defineProps<{ steps: ClusterProvisionStep[] }>()

const { t, tf } = useI18n()
const now = useSecondClock(() => props.steps.some((step) => step.state === 'running'))

const TONES: Record<ClusterProvisionStep['state'], Tone> = {
  pending: 'neutral',
  running: 'busy',
  done: 'ok',
  failed: 'bad',
  skipped: 'neutral',
}

function stepName(step: ClusterProvisionStep): string {
  const key = stepLabelKey(step.name)
  return key === undefined ? step.name : t(key)
}

// duration 为这一步的用时：进行中的按主控的时钟走表（查看节点时 serverClock 默认的是节点的时钟，装机的时刻总是主控的）
function duration(step: ClusterProvisionStep): string {
  if (step.started === undefined) return ''
  if (step.finished !== undefined) {
    return formatSeconds((Date.parse(step.finished) - Date.parse(step.started)) / 1000)
  }
  if (step.state !== 'running') return ''
  return formatSeconds(elapsedSecondsSince(step.started, now.value, controllerClock))
}
</script>

<template>
  <p v-if="steps.length === 0" class="text-xs text-gray-500">{{ t('cluster.steps.empty') }}</p>
  <ol v-else class="space-y-1 text-xs" data-testid="provision-steps">
    <li
      v-for="(step, index) in steps"
      :key="step.name"
      class="rounded border border-line px-2 py-1.5"
      :data-step="step.name"
      :data-state="step.state"
    >
      <div class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
        <span class="dot shrink-0" :class="TONE_DOT[TONES[step.state]]"></span>
        <span class="w-5 shrink-0 text-right font-mono text-gray-500">{{ index + 1 }}</span>
        <span class="min-w-0 text-gray-200">{{ stepName(step) }}</span>
        <span v-if="step.need_root" class="tag">{{ t('cluster.steps.needRoot') }}</span>
        <span class="ml-auto font-mono text-gray-500 tabular-nums">{{ duration(step) }}</span>
        <span class="w-16 text-right" :class="TONE_TEXT[TONES[step.state]]">
          {{ t(`cluster.stepState.${step.state}`) }}
        </span>
      </div>
      <p v-if="step.error" class="mt-1 pl-9 break-words text-red-300" role="alert">
        {{ step.error }}
      </p>
      <p v-if="step.note" class="mt-1 pl-9 break-words text-gray-500">{{ step.note }}</p>
      <ul v-if="step.warnings.length > 0" class="mt-1 list-disc space-y-0.5 pl-13 text-yellow-300">
        <li v-for="(warning, line) in step.warnings" :key="line" class="break-words">
          {{ warning }}
        </li>
      </ul>
      <details v-if="step.output.length > 0" class="mt-1 pl-9">
        <summary class="cursor-pointer text-blue-400/90 hover:text-blue-300">
          {{ tf('cluster.steps.output', { count: step.output.length }) }}
        </summary>
        <pre
          class="mt-1 max-h-60 overflow-auto rounded bg-canvas p-2 text-[11px] leading-4 whitespace-pre-wrap text-gray-400"
          >{{ step.output.join('\n') }}</pre>
      </details>
    </li>
  </ol>
</template>

<template>
  <BaseDialog
    :show="show"
    :title="t('usage.openrouter.detailTitle')"
    width="extra-wide"
    @close="emit('close')"
  >
    <div v-if="loading" class="flex justify-center py-12">
      <svg class="h-8 w-8 animate-spin text-primary-500" fill="none" viewBox="0 0 24 24">
        <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4" />
        <path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z" />
      </svg>
    </div>

    <div v-else-if="detail" class="space-y-5 text-sm">
      <!-- Top Summary Header & Single Export -->
      <div class="flex flex-wrap items-start justify-between gap-3 rounded-xl bg-gray-50 p-4 dark:bg-dark-700/70">
        <div class="space-y-1.5">
          <div class="flex flex-wrap items-center gap-2">
            <span class="font-mono text-base font-semibold text-gray-900 dark:text-white">{{ detail.requested_model }}</span>
            <span :class="['badge text-xs', statusBadgeClass(detail.http_status, detail.terminal_type)]">
              {{ detail.http_status }} · {{ terminalTypeLabel(detail.terminal_type) }}
            </span>
            <span v-if="detail.stream" class="badge badge-info text-xs">{{ t('usage.stream') }}</span>
            <span v-if="detail.structured_output" class="badge badge-primary text-xs">
              {{ detail.response_format_type || t('usage.openrouter.structuredOutput') }}
            </span>
            <span v-if="detail.debug_logged && !detail.debug_expired" class="badge badge-warning text-xs">
              {{ t('usage.openrouter.debugLogged') }}
            </span>
            <span v-else-if="detail.debug_expired" class="badge text-xs bg-gray-200 text-gray-600 dark:bg-dark-600 dark:text-dark-300">
              {{ t('usage.openrouter.debugExpiredBadge') }}
            </span>
          </div>
          <div class="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-gray-500 dark:text-dark-400">
            <span>{{ t('usage.time') }}: {{ formatDateTime(detail.created_at) }}</span>
            <span>{{ t('usage.apiKeyFilter') }}: {{ detail.api_key_name || `#${detail.api_key_id}` }}</span>
            <span v-if="detail.group_name">{{ t('admin.usage.group') }}: {{ detail.group_name }}</span>
            <span v-if="role === 'admin' && detail.user_email">{{ t('admin.usage.user') }}: {{ detail.user_email }}</span>
            <span class="font-mono text-[11px]">UID: {{ detail.request_uid }}</span>
          </div>
        </div>
        <button
          type="button"
          data-test="or-detail-export-btn"
          class="btn btn-secondary btn-sm"
          @click="exportSingleJSON"
        >
          {{ t('usage.openrouter.exportSingleJson') }}
        </button>
      </div>

      <!-- Key Metrics Grid -->
      <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
          <div class="text-xs text-gray-500 dark:text-dark-400">{{ t('usage.openrouter.rounds') }}</div>
          <div class="mt-1 text-base font-semibold text-gray-900 dark:text-white">{{ detail.round_count }}</div>
        </div>
        <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
          <div class="text-xs text-gray-500 dark:text-dark-400">{{ t('usage.tokens') }}</div>
          <div class="mt-1 text-base font-semibold text-gray-900 dark:text-white">{{ detail.total_tokens.toLocaleString() }}</div>
          <div class="text-[11px] text-gray-500 dark:text-dark-400">
            In {{ detail.total_input_tokens.toLocaleString() }} / Out {{ detail.total_output_tokens.toLocaleString() }}
            <span v-if="detail.total_cache_read_tokens || detail.total_cache_creation_tokens">
              · Cache {{ detail.total_cache_read_tokens.toLocaleString() }}/{{ detail.total_cache_creation_tokens.toLocaleString() }}
            </span>
          </div>
        </div>
        <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
          <div class="text-xs text-gray-500 dark:text-dark-400">{{ t('usage.cost') }}</div>
          <div class="mt-1 text-base font-semibold text-emerald-600 dark:text-emerald-400">
            ${{ formatCost(detail.total_actual_cost) }}
          </div>
          <div v-if="role === 'admin'" data-test="or-detail-admin-costs" class="text-[11px] text-gray-500 dark:text-dark-400">
            {{ t('admin.usage.openrouterStandardCost') }}: ${{ formatCost(detail.total_standard_cost ?? 0) }}
            · {{ t('admin.usage.openrouterAccountCost') }}: ${{ formatCost(detail.total_account_cost ?? 0) }}
          </div>
        </div>
        <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
          <div class="text-xs text-gray-500 dark:text-dark-400">{{ t('usage.latency') }}</div>
          <div class="mt-1 text-base font-semibold text-gray-900 dark:text-white">{{ formatDuration(detail.total_duration_ms) }}</div>
          <div v-if="detail.first_token_ms != null" class="text-[11px] text-gray-500 dark:text-dark-400">
            TTFT {{ detail.first_token_ms }} ms
          </div>
        </div>
      </div>

      <!-- Status Notice Banners -->
      <div
        v-if="detail.terminal_type === 'recovered_after_crash'"
        data-test="or-detail-recovered-banner"
        class="rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 text-xs text-amber-800 dark:border-amber-800/50 dark:bg-amber-900/20 dark:text-amber-300"
      >
        {{ t('usage.openrouter.recoveredBanner') }}
      </div>
      <div
        v-else-if="detail.debug_expired"
        data-test="or-detail-expired-banner"
        class="rounded-lg border border-blue-200 bg-blue-50 px-4 py-3 text-xs text-blue-800 dark:border-blue-800/50 dark:bg-blue-900/20 dark:text-blue-300"
      >
        {{ t('usage.openrouter.expiredBanner', { time: detail.debug_cleaned_at ? formatDateTime(detail.debug_cleaned_at) : '-' }) }}
      </div>
      <div
        v-else-if="!detail.debug_logged"
        class="rounded-lg border border-gray-200 bg-gray-50 px-4 py-2.5 text-xs text-gray-600 dark:border-dark-600 dark:bg-dark-700/40 dark:text-dark-300"
      >
        {{ t('usage.openrouter.debugNotEnabledBanner') }}
      </div>

      <div
        v-if="detail.error_summary"
        class="rounded-lg border border-red-200 bg-red-50 px-4 py-2.5 text-xs text-red-700 dark:border-red-900/50 dark:bg-red-900/20 dark:text-red-300"
      >
        <span class="font-medium">{{ t('usage.openrouter.errorSummary') }}:</span> {{ detail.error_summary }}
      </div>

      <!-- Stage ① Client Original Request -->
      <div v-if="detail.debug_logged && !detail.debug_expired" class="rounded-xl border border-gray-200 dark:border-dark-600">
        <div
          class="flex cursor-pointer items-center justify-between px-4 py-2.5 bg-gray-50 dark:bg-dark-700/60 rounded-t-xl"
          @click="togglePanel('stage1')"
        >
          <div class="flex items-center gap-2 font-medium text-gray-900 dark:text-white">
            <span>① {{ t('usage.openrouter.stageClientRequest') }}</span>
            <span v-if="detail.client_request_truncated" class="badge badge-warning text-[11px]">
              {{ t('usage.openrouter.truncated') }}
            </span>
          </div>
          <div class="flex items-center gap-2" @click.stop>
            <button type="button" class="text-xs text-primary-600 hover:underline dark:text-primary-400" @click="togglePretty('stage1')">
              {{ prettyState.stage1 ? t('usage.openrouter.viewRaw') : t('usage.openrouter.formatJson') }}
            </button>
            <button
              v-if="detail.client_request_body"
              type="button"
              class="text-xs text-gray-600 hover:text-gray-900 dark:text-dark-300 dark:hover:text-white"
              @click="copyPayload(detail.client_request_body)"
            >
              {{ t('common.copy') }}
            </button>
          </div>
        </div>
        <div v-if="expandedPanels.stage1" class="p-3">
          <pre
            v-if="detail.client_request_body"
            class="max-h-72 overflow-auto rounded-lg bg-gray-900 p-3 font-mono text-xs text-gray-100 whitespace-pre-wrap break-all"
          >{{ formatPayload(detail.client_request_body, prettyState.stage1) }}</pre>
          <p v-else class="text-xs text-gray-400 italic">{{ t('usage.openrouter.payloadUnavailable') }}</p>
        </div>
      </div>

      <!-- Logical Rounds Detail (Stages ② & ③) -->
      <div class="space-y-3">
        <h4 class="font-semibold text-gray-900 dark:text-white">
          {{ t('usage.openrouter.logicalRoundsTitle') }} ({{ detail.rounds?.length || 0 }})
        </h4>
        <div
          v-for="rd in detail.rounds"
          :key="rd.round_index"
          class="rounded-xl border border-gray-200 bg-white dark:border-dark-600 dark:bg-dark-800"
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 px-4 py-3 dark:border-dark-700">
            <div class="flex flex-wrap items-center gap-2">
              <span class="font-semibold text-gray-900 dark:text-white">
                {{ t('usage.openrouter.roundLabel', { index: rd.round_index }) }}
              </span>
              <span class="badge text-xs bg-gray-100 text-gray-700 dark:bg-dark-700 dark:text-dark-200">
                {{ rd.round_kind }}
              </span>
              <span :class="['badge text-xs', rd.status === 'completed' ? 'badge-success' : rd.status === 'validation_failed' ? 'badge-warning' : 'badge-danger']">
                {{ rd.http_status }} · {{ rd.status }}
              </span>
            </div>
            <div class="flex flex-wrap items-center gap-3 text-xs text-gray-600 dark:text-dark-300">
              <span>{{ rd.total_tokens.toLocaleString() }} tok ({{ rd.input_tokens }}/{{ rd.output_tokens }})</span>
              <span>{{ formatDuration(rd.duration_ms) }}</span>
              <span class="font-medium text-emerald-600 dark:text-emerald-400">${{ formatCost(rd.actual_cost) }}</span>
            </div>
          </div>

          <!-- Admin-only upstream & billing row -->
          <div
            v-if="role === 'admin'"
            :data-test="`or-round-admin-meta-${rd.round_index}`"
            class="flex flex-wrap gap-x-4 gap-y-1 border-b border-gray-100 bg-gray-50/70 px-4 py-2 text-xs text-gray-600 dark:border-dark-700 dark:bg-dark-700/30 dark:text-dark-300"
          >
            <span v-if="rd.account_name || rd.account_id">
              {{ t('admin.usage.account') }}: {{ rd.account_name || `#${rd.account_id}` }}
              <span v-if="rd.platform">({{ rd.platform }})</span>
            </span>
            <span v-if="rd.upstream_model">{{ t('admin.usage.openrouterUpstreamModel') }}: <code class="font-mono">{{ rd.upstream_model }}</code></span>
            <span v-if="rd.upstream_endpoint" class="break-all">{{ t('admin.usage.openrouterUpstreamEndpoint') }}: <code class="font-mono">{{ rd.upstream_endpoint }}</code></span>
            <span>{{ t('admin.usage.openrouterStandardCost') }}: ${{ formatCost(rd.standard_cost ?? 0) }}</span>
            <span>
              {{ t('admin.usage.openrouterAccountCost') }}: ${{ formatCost(rd.account_cost ?? 0) }}
              <span v-if="rd.account_rate_multiplier != null"> (×{{ rd.account_rate_multiplier }})</span>
            </span>
          </div>

          <!-- Validation / repair summary -->
          <div v-if="rd.validation_summary" class="border-b border-gray-100 bg-amber-50/60 px-4 py-2 text-xs text-amber-800 dark:border-dark-700 dark:bg-amber-900/15 dark:text-amber-300">
            <span class="font-medium">{{ t('usage.openrouter.validationSummary') }}:</span> {{ rd.validation_summary }}
          </div>

          <!-- Stages ② & ③ Payloads for this round -->
          <div v-if="detail.debug_logged && !detail.debug_expired" class="grid grid-cols-1 gap-3 p-3 lg:grid-cols-2">
            <!-- Stage ② Upstream Request -->
            <div class="rounded-lg border border-gray-200 dark:border-dark-600">
              <div
                class="flex cursor-pointer items-center justify-between bg-gray-50 px-3 py-2 text-xs dark:bg-dark-700/60 rounded-t-lg"
                @click="togglePanel(`r${rd.round_index}_req`)"
              >
                <div class="flex items-center gap-1.5 font-medium text-gray-800 dark:text-gray-200">
                  <span>② {{ t('usage.openrouter.stageUpstreamRequest') }}</span>
                  <span v-if="rd.upstream_request_truncated" class="badge badge-warning text-[10px]">{{ t('usage.openrouter.truncated') }}</span>
                </div>
                <div class="flex items-center gap-2" @click.stop>
                  <button type="button" class="text-primary-600 hover:underline dark:text-primary-400" @click="togglePretty(`r${rd.round_index}_req`)">
                    {{ prettyState[`r${rd.round_index}_req`] ? t('usage.openrouter.viewRaw') : t('usage.openrouter.formatJson') }}
                  </button>
                  <button v-if="rd.upstream_request_body" type="button" class="text-gray-500 hover:text-gray-800 dark:text-dark-300" @click="copyPayload(rd.upstream_request_body)">
                    {{ t('common.copy') }}
                  </button>
                </div>
              </div>
              <div v-if="expandedPanels[`r${rd.round_index}_req`]" class="p-2">
                <pre
                  v-if="rd.upstream_request_body"
                  class="max-h-64 overflow-auto rounded bg-gray-900 p-2.5 font-mono text-[11px] text-gray-100 whitespace-pre-wrap break-all"
                >{{ formatPayload(rd.upstream_request_body, prettyState[`r${rd.round_index}_req`]) }}</pre>
                <p v-else class="text-xs text-gray-400 italic">{{ t('usage.openrouter.payloadUnavailable') }}</p>
              </div>
            </div>

            <!-- Stage ③ Upstream Response -->
            <div class="rounded-lg border border-gray-200 dark:border-dark-600">
              <div
                class="flex cursor-pointer items-center justify-between bg-gray-50 px-3 py-2 text-xs dark:bg-dark-700/60 rounded-t-lg"
                @click="togglePanel(`r${rd.round_index}_resp`)"
              >
                <div class="flex items-center gap-1.5 font-medium text-gray-800 dark:text-gray-200">
                  <span>③ {{ t('usage.openrouter.stageUpstreamResponse') }}</span>
                  <span v-if="rd.upstream_response_truncated" class="badge badge-warning text-[10px]">{{ t('usage.openrouter.truncated') }}</span>
                </div>
                <div class="flex items-center gap-2" @click.stop>
                  <button type="button" class="text-primary-600 hover:underline dark:text-primary-400" @click="togglePretty(`r${rd.round_index}_resp`)">
                    {{ prettyState[`r${rd.round_index}_resp`] ? t('usage.openrouter.viewRaw') : t('usage.openrouter.formatJson') }}
                  </button>
                  <button v-if="rd.upstream_response_body" type="button" class="text-gray-500 hover:text-gray-800 dark:text-dark-300" @click="copyPayload(rd.upstream_response_body)">
                    {{ t('common.copy') }}
                  </button>
                </div>
              </div>
              <div v-if="expandedPanels[`r${rd.round_index}_resp`]" class="p-2">
                <pre
                  v-if="rd.upstream_response_body"
                  class="max-h-64 overflow-auto rounded bg-gray-900 p-2.5 font-mono text-[11px] text-gray-100 whitespace-pre-wrap break-all"
                >{{ formatPayload(rd.upstream_response_body, prettyState[`r${rd.round_index}_resp`]) }}</pre>
                <p v-else class="text-xs text-gray-400 italic">{{ t('usage.openrouter.payloadUnavailable') }}</p>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Stage ④ Final Client Response -->
      <div v-if="detail.debug_logged && !detail.debug_expired" class="rounded-xl border border-gray-200 dark:border-dark-600">
        <div
          class="flex cursor-pointer items-center justify-between px-4 py-2.5 bg-gray-50 dark:bg-dark-700/60 rounded-t-xl"
          @click="togglePanel('stage4')"
        >
          <div class="flex items-center gap-2 font-medium text-gray-900 dark:text-white">
            <span>④ {{ t('usage.openrouter.stageClientResponse') }}</span>
            <span v-if="detail.client_response_truncated" class="badge badge-warning text-[11px]">
              {{ t('usage.openrouter.truncated') }}
            </span>
          </div>
          <div class="flex items-center gap-2" @click.stop>
            <button type="button" class="text-xs text-primary-600 hover:underline dark:text-primary-400" @click="togglePretty('stage4')">
              {{ prettyState.stage4 ? t('usage.openrouter.viewRaw') : t('usage.openrouter.formatJson') }}
            </button>
            <button
              v-if="detail.client_response_body"
              type="button"
              class="text-xs text-gray-600 hover:text-gray-900 dark:text-dark-300 dark:hover:text-white"
              @click="copyPayload(detail.client_response_body)"
            >
              {{ t('common.copy') }}
            </button>
          </div>
        </div>
        <div v-if="expandedPanels.stage4" class="p-3">
          <pre
            v-if="detail.client_response_body"
            class="max-h-72 overflow-auto rounded-lg bg-gray-900 p-3 font-mono text-xs text-gray-100 whitespace-pre-wrap break-all"
          >{{ formatPayload(detail.client_response_body, prettyState.stage4) }}</pre>
          <p v-else class="text-xs text-gray-400 italic">{{ t('usage.openrouter.payloadUnavailable') }}</p>
        </div>
      </div>
    </div>
  </BaseDialog>
</template>

<script setup lang="ts">
import { reactive, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { formatDateTime } from '@/utils/format'
import BaseDialog from '@/components/common/BaseDialog.vue'
import type { OpenRouterRequestDetail } from '@/types'

const props = defineProps<{
  show: boolean
  role: 'user' | 'admin'
  detail: OpenRouterRequestDetail | null
  loading: boolean
}>()

const emit = defineEmits<{ close: [] }>()
const { t } = useI18n()
const appStore = useAppStore()

const expandedPanels = reactive<Record<string, boolean>>({
  stage1: true,
  stage4: true
})
const prettyState = reactive<Record<string, boolean>>({
  stage1: true,
  stage4: true
})

watch(
  () => props.detail,
  (val) => {
    expandedPanels.stage1 = true
    expandedPanels.stage4 = true
    prettyState.stage1 = true
    prettyState.stage4 = true
    if (val?.rounds) {
      for (const rd of val.rounds) {
        expandedPanels[`r${rd.round_index}_req`] = rd.round_index === 0
        expandedPanels[`r${rd.round_index}_resp`] = rd.round_index === 0
        prettyState[`r${rd.round_index}_req`] = true
        prettyState[`r${rd.round_index}_resp`] = true
      }
    }
  }
)

const togglePanel = (key: string) => {
  expandedPanels[key] = !expandedPanels[key]
}

const togglePretty = (key: string) => {
  prettyState[key] = !prettyState[key]
}

const formatPayload = (raw: string, pretty?: boolean): string => {
  if (!pretty) return raw
  try {
    return JSON.stringify(JSON.parse(raw), null, 2)
  } catch {
    return raw
  }
}

const formatCost = (v: number): string => (Number.isFinite(v) ? v.toFixed(6) : '0.000000')
const formatDuration = (ms: number): string => (ms >= 1000 ? `${(ms / 1000).toFixed(2)}s` : `${ms}ms`)

const statusBadgeClass = (httpStatus: number, terminalType: string): string => {
  if (terminalType === 'recovered_after_crash') return 'badge-warning'
  if (httpStatus >= 200 && httpStatus < 300 && terminalType === 'completed') return 'badge-success'
  if (httpStatus === 422 || terminalType === 'schema_exhausted') return 'badge-warning'
  return 'badge-danger'
}

const terminalTypeLabel = (terminalType: string): string => {
  const key = `usage.openrouter.terminalTypes.${terminalType}`
  const translated = t(key)
  return translated === key ? terminalType : translated
}

const copyPayload = async (text: string) => {
  try {
    await navigator.clipboard.writeText(text)
    appStore.showSuccess(t('common.copied'))
  } catch {
    appStore.showError(t('common.copyFailed'))
  }
}

const exportSingleJSON = () => {
  if (!props.detail) return
  const blob = new Blob([JSON.stringify(props.detail, null, 2)], { type: 'application/json;charset=utf-8' })
  const url = window.URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = `openrouter-request-${props.detail.id}.json`
  link.click()
  window.URL.revokeObjectURL(url)
  appStore.showSuccess(t('usage.openrouter.exportSuccess'))
}
</script>

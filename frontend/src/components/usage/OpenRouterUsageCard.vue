<template>
  <div class="card p-6 space-y-4" data-test="openrouter-usage-card">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <div class="flex items-center gap-2">
          <h3 class="text-base font-semibold text-gray-900 dark:text-white">
            {{ t('usage.openrouter.cardTitle') }}
          </h3>
          <span class="inline-flex items-center rounded-md bg-indigo-50 px-2 py-0.5 text-xs font-medium text-indigo-700 ring-1 ring-inset ring-indigo-600/20 dark:bg-indigo-900/30 dark:text-indigo-300 dark:ring-indigo-500/30">
            OpenRouter
          </span>
        </div>
        <p class="mt-0.5 text-xs text-gray-500 dark:text-dark-400">
          {{ t('usage.openrouter.cardSubtitle') }}
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button
          type="button"
          class="btn btn-secondary btn-sm"
          :disabled="loading"
          @click="loadItems"
        >
          {{ t('common.refresh') }}
        </button>
        <button
          type="button"
          data-test="or-card-batch-export-btn"
          class="btn btn-primary btn-sm"
          :disabled="exporting || pagination.total === 0"
          @click="handleBatchExport"
        >
          {{ exporting ? t('usage.exporting') : t('usage.openrouter.exportBatchJson') }}
        </button>
      </div>
    </div>

    <!-- Filter Bar -->
    <div class="flex flex-wrap items-end gap-3">
      <div class="w-full sm:w-48">
        <label class="input-label">{{ t('usage.model') }}</label>
        <input
          v-model.trim="localFilters.model"
          type="text"
          :placeholder="t('usage.openrouter.modelPlaceholder')"
          class="input w-full text-sm"
          @keyup.enter="applyLocalFilters"
          @change="applyLocalFilters"
        />
      </div>
      <div class="w-full sm:w-44">
        <label class="input-label">{{ t('usage.openrouter.terminalStatus') }}</label>
        <select v-model="localFilters.terminal_type" class="input w-full text-sm" @change="applyLocalFilters">
          <option value="">{{ t('usage.openrouter.allStatuses') }}</option>
          <option value="completed">{{ t('usage.openrouter.terminalTypes.completed') }}</option>
          <option value="schema_exhausted">{{ t('usage.openrouter.terminalTypes.schema_exhausted') }}</option>
          <option value="upstream_error">{{ t('usage.openrouter.terminalTypes.upstream_error') }}</option>
          <option value="stream_error">{{ t('usage.openrouter.terminalTypes.stream_error') }}</option>
          <option value="client_canceled">{{ t('usage.openrouter.terminalTypes.client_canceled') }}</option>
          <option value="recovered_after_crash">{{ t('usage.openrouter.terminalTypes.recovered_after_crash') }}</option>
        </select>
      </div>
      <div class="w-full sm:w-40">
        <label class="input-label">{{ t('usage.openrouter.structuredOutput') }}</label>
        <select v-model="localFilters.structured_output" class="input w-full text-sm" @change="applyLocalFilters">
          <option value="">{{ t('common.all') }}</option>
          <option value="true">{{ t('common.yes') }}</option>
          <option value="false">{{ t('common.no') }}</option>
        </select>
      </div>
      <div class="w-full sm:w-40">
        <label class="input-label">{{ t('usage.openrouter.debugCaptureFilter') }}</label>
        <select v-model="localFilters.debug_logged" class="input w-full text-sm" @change="applyLocalFilters">
          <option value="">{{ t('common.all') }}</option>
          <option value="true">{{ t('usage.openrouter.debugLogged') }}</option>
          <option value="false">{{ t('usage.openrouter.billingOnly') }}</option>
        </select>
      </div>
    </div>

    <!-- Table -->
    <div class="overflow-x-auto rounded-xl border border-gray-200 dark:border-dark-700">
      <table class="min-w-full divide-y divide-gray-200 text-sm dark:divide-dark-700">
        <thead class="bg-gray-50 text-xs font-medium text-gray-500 dark:bg-dark-800 dark:text-dark-400">
          <tr>
            <th class="px-3 py-2.5 text-left">{{ t('usage.time') }}</th>
            <th v-if="role === 'admin'" class="px-3 py-2.5 text-left">{{ t('admin.usage.user') }}</th>
            <th class="px-3 py-2.5 text-left">{{ t('usage.apiKeyFilter') }}</th>
            <th class="px-3 py-2.5 text-left">{{ t('usage.model') }}</th>
            <th class="px-3 py-2.5 text-center">{{ t('usage.openrouter.rounds') }}</th>
            <th class="px-3 py-2.5 text-left">{{ t('usage.openrouter.terminalStatus') }}</th>
            <th class="px-3 py-2.5 text-right">{{ t('usage.tokens') }}</th>
            <th class="px-3 py-2.5 text-right">{{ t('usage.cost') }}</th>
            <th v-if="role === 'admin'" class="px-3 py-2.5 text-right">{{ t('admin.usage.openrouterAccountCost') }}</th>
            <th class="px-3 py-2.5 text-right">{{ t('usage.latency') }}</th>
            <th class="px-3 py-2.5 text-right">{{ t('common.actions') }}</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-gray-100 bg-white dark:divide-dark-700/70 dark:bg-dark-900/40">
          <tr v-if="loading">
            <td :colspan="role === 'admin' ? 11 : 9" class="px-4 py-8 text-center text-xs text-gray-500">
              {{ t('common.loading') }}
            </td>
          </tr>
          <tr v-else-if="items.length === 0">
            <td :colspan="role === 'admin' ? 11 : 9" class="px-4 py-8 text-center text-xs text-gray-500 dark:text-dark-400">
              {{ t('usage.openrouter.empty') }}
            </td>
          </tr>
          <tr
            v-for="item in items"
            v-else
            :key="item.id"
            :data-test="`or-row-${item.id}`"
            class="cursor-pointer transition-colors hover:bg-gray-50 dark:hover:bg-dark-800/70"
            @click="openDetail(item.id)"
          >
            <td class="whitespace-nowrap px-3 py-2.5 text-xs text-gray-600 dark:text-dark-300">
              {{ formatDateTime(item.created_at) }}
            </td>
            <td v-if="role === 'admin'" class="whitespace-nowrap px-3 py-2.5 text-xs text-gray-700 dark:text-dark-200">
              {{ item.user_email || `#${item.user_id}` }}
            </td>
            <td class="whitespace-nowrap px-3 py-2.5 text-xs text-gray-700 dark:text-dark-200">
              {{ item.api_key_name || `#${item.api_key_id}` }}
            </td>
            <td class="px-3 py-2.5">
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="font-mono text-xs font-medium text-gray-900 dark:text-white">{{ item.requested_model }}</span>
                <span v-if="item.stream" class="badge badge-info text-[10px]">{{ t('usage.stream') }}</span>
                <span v-if="item.structured_output" class="badge badge-primary text-[10px]">
                  {{ item.response_format_type || 'schema' }}
                </span>
                <span v-if="item.debug_logged && !item.debug_expired" class="badge badge-warning text-[10px]">
                  {{ t('usage.openrouter.debugShort') }}
                </span>
                <span v-else-if="item.debug_expired" class="badge text-[10px] bg-gray-100 text-gray-500 dark:bg-dark-700 dark:text-dark-400">
                  {{ t('usage.openrouter.expiredShort') }}
                </span>
              </div>
            </td>
            <td class="whitespace-nowrap px-3 py-2.5 text-center text-xs font-medium text-gray-700 dark:text-dark-200">
              {{ item.round_count }}
            </td>
            <td class="whitespace-nowrap px-3 py-2.5">
              <span :class="['badge text-[11px]', statusBadgeClass(item.http_status, item.terminal_type)]">
                {{ item.http_status }} · {{ terminalTypeLabel(item.terminal_type) }}
              </span>
            </td>
            <td class="whitespace-nowrap px-3 py-2.5 text-right text-xs text-gray-700 dark:text-dark-200">
              <div>{{ item.total_tokens.toLocaleString() }}</div>
              <div class="text-[10px] text-gray-400">{{ item.total_input_tokens }}/{{ item.total_output_tokens }}</div>
            </td>
            <td class="whitespace-nowrap px-3 py-2.5 text-right text-xs">
              <div class="font-medium text-emerald-600 dark:text-emerald-400">${{ formatCost(item.total_actual_cost) }}</div>
              <div v-if="role === 'admin'" class="text-[10px] text-gray-400">
                Std ${{ formatCost(item.total_standard_cost ?? 0) }}
              </div>
            </td>
            <td v-if="role === 'admin'" class="whitespace-nowrap px-3 py-2.5 text-right text-xs text-gray-700 dark:text-dark-200">
              ${{ formatCost(item.total_account_cost ?? 0) }}
            </td>
            <td class="whitespace-nowrap px-3 py-2.5 text-right text-xs text-gray-600 dark:text-dark-300">
              {{ formatDuration(item.total_duration_ms) }}
            </td>
            <td class="whitespace-nowrap px-3 py-2.5 text-right" @click.stop>
              <button
                type="button"
                :data-test="`or-view-btn-${item.id}`"
                class="text-xs font-medium text-primary-600 hover:underline dark:text-primary-400"
                @click="openDetail(item.id)"
              >
                {{ t('usage.openrouter.viewDetail') }}
              </button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <Pagination
      v-if="pagination.total > 0"
      :page="pagination.page"
      :total="pagination.total"
      :page-size="pagination.page_size"
      @update:page="handlePageChange"
      @update:pageSize="handlePageSizeChange"
    />

    <OpenRouterUsageDetailModal
      :show="detailModalOpen"
      :role="role"
      :detail="activeDetail"
      :loading="detailLoading"
      @close="detailModalOpen = false"
    />
  </div>
</template>

<script setup lang="ts">
import { onMounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { usageAPI } from '@/api/usage'
import { adminUsageAPI } from '@/api/admin/usage'
import { formatDateTime } from '@/utils/format'
import Pagination from '@/components/common/Pagination.vue'
import OpenRouterUsageDetailModal from './OpenRouterUsageDetailModal.vue'
import type {
  OpenRouterRequestDetail,
  OpenRouterRequestQueryParams,
  OpenRouterRequestSummary
} from '@/types'

const props = defineProps<{
  role: 'user' | 'admin'
  startDate?: string
  endDate?: string
  userId?: number
  apiKeyId?: number
  groupId?: number
}>()

const { t } = useI18n()
const appStore = useAppStore()

const items = ref<OpenRouterRequestSummary[]>([])
const loading = ref(false)
const exporting = ref(false)
const detailModalOpen = ref(false)
const detailLoading = ref(false)
const activeDetail = ref<OpenRouterRequestDetail | null>(null)

const pagination = reactive({
  page: 1,
  page_size: 10,
  total: 0
})

const localFilters = reactive({
  model: '',
  terminal_type: '',
  structured_output: '',
  debug_logged: ''
})

let abortController: AbortController | null = null

const buildQueryParams = (includePagination: boolean): OpenRouterRequestQueryParams => {
  const params: OpenRouterRequestQueryParams = {
    timezone: Intl.DateTimeFormat().resolvedOptions().timeZone
  }
  if (includePagination) {
    params.page = pagination.page
    params.page_size = pagination.page_size
  }
  if (props.startDate) params.start_date = props.startDate
  if (props.endDate) params.end_date = props.endDate
  if (props.role === 'admin' && props.userId) params.user_id = props.userId
  if (props.apiKeyId) params.api_key_id = props.apiKeyId
  if (props.groupId) params.group_id = props.groupId
  if (localFilters.model) params.model = localFilters.model
  if (localFilters.terminal_type) params.terminal_type = localFilters.terminal_type
  if (localFilters.structured_output === 'true') params.structured_output = true
  else if (localFilters.structured_output === 'false') params.structured_output = false
  if (localFilters.debug_logged === 'true') params.debug_logged = true
  else if (localFilters.debug_logged === 'false') params.debug_logged = false
  return params
}

const loadItems = async () => {
  abortController?.abort()
  const controller = new AbortController()
  abortController = controller
  loading.value = true
  try {
    const params = buildQueryParams(true)
    const res = props.role === 'admin'
      ? await adminUsageAPI.listOpenRouter(params, { signal: controller.signal })
      : await usageAPI.listOpenRouter(params, { signal: controller.signal })
    if (!controller.signal.aborted) {
      items.value = res.items || []
      pagination.total = res.total || 0
    }
  } catch (error: any) {
    if (error?.name !== 'AbortError' && error?.code !== 'ERR_CANCELED') {
      appStore.showError(t('usage.openrouter.loadFailed'))
    }
  } finally {
    if (abortController === controller) {
      loading.value = false
    }
  }
}

const applyLocalFilters = () => {
  pagination.page = 1
  void loadItems()
}

const handlePageChange = (page: number) => {
  pagination.page = page
  void loadItems()
}

const handlePageSizeChange = (size: number) => {
  pagination.page_size = size
  pagination.page = 1
  void loadItems()
}

const openDetail = async (id: number) => {
  detailModalOpen.value = true
  detailLoading.value = true
  activeDetail.value = null
  try {
    activeDetail.value = props.role === 'admin'
      ? await adminUsageAPI.getOpenRouterById(id)
      : await usageAPI.getOpenRouterById(id)
  } catch {
    appStore.showError(t('usage.openrouter.detailLoadFailed'))
    detailModalOpen.value = false
  } finally {
    detailLoading.value = false
  }
}

const handleBatchExport = async () => {
  if (exporting.value) return
  exporting.value = true
  try {
    const params = buildQueryParams(false)
    const payload = props.role === 'admin'
      ? await adminUsageAPI.exportOpenRouter(params)
      : await usageAPI.exportOpenRouter(params)

    const blob = new Blob([JSON.stringify(payload, null, 2)], { type: 'application/json;charset=utf-8' })
    const url = window.URL.createObjectURL(blob)
    const link = document.createElement('a')
    link.href = url
    link.download = `openrouter-usage-${props.startDate || 'all'}_to_${props.endDate || 'now'}.json`
    link.click()
    window.URL.revokeObjectURL(url)

    if (payload.truncated) {
      appStore.showWarning(t('usage.openrouter.exportTruncated', { limit: payload.limit, count: payload.count }))
    } else {
      appStore.showSuccess(t('usage.openrouter.exportSuccess'))
    }
  } catch {
    appStore.showError(t('usage.openrouter.exportFailed'))
  } finally {
    exporting.value = false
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

watch(
  () => [props.startDate, props.endDate, props.userId, props.apiKeyId, props.groupId],
  () => {
    pagination.page = 1
    void loadItems()
  }
)

onMounted(() => {
  void loadItems()
})

defineExpose({ reload: loadItems })
</script>

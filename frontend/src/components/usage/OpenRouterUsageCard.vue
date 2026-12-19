<template>
  <div class="card p-6 space-y-4" data-test="openrouter-usage-card">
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

    <!-- Toolbar: left filters (multi-line) + right actions -->
    <div class="flex flex-wrap items-end justify-between gap-4">
      <!-- Left: filters (allowed to wrap to multiple rows) -->
      <div class="flex flex-1 flex-wrap items-end gap-4">
        <!-- Admin: User Search -->
        <div
          v-if="role === 'admin'"
          ref="userSearchRef"
          class="usage-filter-dropdown relative w-full sm:w-auto sm:min-w-[240px]"
        >
          <label class="input-label">{{ t('admin.usage.userFilter') }}</label>
          <input
            v-model="userKeyword"
            type="text"
            data-test="or-filter-user-input"
            class="input pr-8"
            :placeholder="t('admin.usage.searchUserPlaceholder')"
            @input="debounceUserSearch"
            @focus="showUserDropdown = true"
          />
          <button
            v-if="localFilters.user_id"
            type="button"
            data-test="or-filter-user-clear"
            class="absolute right-2 top-9 text-gray-400 hover:text-gray-600 dark:hover:text-gray-200"
            aria-label="Clear user filter"
            @click="clearUser"
          >
            ✕
          </button>
          <div
            v-if="showUserDropdown && (userResults.length > 0 || userKeyword)"
            data-test="or-filter-user-dropdown"
            class="absolute z-50 mt-1 max-h-60 w-full overflow-auto rounded-lg border border-gray-200 bg-white shadow-lg dark:border-dark-600 dark:bg-dark-800"
          >
            <button
              v-for="u in userResults"
              :key="u.id"
              type="button"
              :data-test="`or-filter-user-option-${u.id}`"
              class="w-full px-4 py-2 text-left text-sm text-gray-700 hover:bg-gray-100 dark:text-gray-200 dark:hover:bg-dark-700"
              @click="selectUser(u)"
            >
              <span>{{ u.email }}<span v-if="u.deleted" class="ml-1 text-xs text-gray-400">（{{ t('admin.usage.userDeletedBadge') }}）</span></span>
              <span class="ml-2 text-xs text-gray-400">#{{ u.id }}</span>
            </button>
          </div>
        </div>

        <!-- Admin: API Key Search -->
        <div
          v-if="role === 'admin'"
          ref="apiKeySearchRef"
          class="usage-filter-dropdown relative w-full sm:w-auto sm:min-w-[240px]"
        >
          <label class="input-label">{{ t('usage.apiKeyFilter') }}</label>
          <input
            v-model="apiKeyKeyword"
            type="text"
            data-test="or-filter-api-key-input"
            class="input pr-8"
            :placeholder="t('admin.usage.searchApiKeyPlaceholder')"
            @input="debounceApiKeySearch"
            @focus="onApiKeyFocus"
          />
          <button
            v-if="localFilters.api_key_id"
            type="button"
            data-test="or-filter-api-key-clear"
            class="absolute right-2 top-9 text-gray-400 hover:text-gray-600 dark:hover:text-gray-200"
            aria-label="Clear API key filter"
            @click="onClearApiKey"
          >
            ✕
          </button>
          <div
            v-if="showApiKeyDropdown && apiKeyResults.length > 0"
            data-test="or-filter-api-key-dropdown"
            class="absolute z-50 mt-1 max-h-60 w-full overflow-auto rounded-lg border border-gray-200 bg-white shadow-lg dark:border-dark-600 dark:bg-dark-800"
          >
            <button
              v-for="k in apiKeyResults"
              :key="k.id"
              type="button"
              :data-test="`or-filter-api-key-option-${k.id}`"
              class="w-full px-4 py-2 text-left text-sm text-gray-700 hover:bg-gray-100 dark:text-gray-200 dark:hover:bg-dark-700"
              @click="selectApiKey(k)"
            >
              <span class="truncate">{{ k.name || `#${k.id}` }}</span>
              <span class="ml-2 text-xs text-gray-400">#{{ k.id }}</span>
            </button>
          </div>
        </div>

        <!-- User: API Key Select -->
        <div v-else class="w-full sm:w-auto sm:min-w-[220px]">
          <label class="input-label">{{ t('usage.apiKeyFilter') }}</label>
          <Select
            v-model="localFilters.api_key_id"
            data-test="or-filter-api-key"
            :options="resolvedApiKeyOptions"
            @change="applyLocalFilters"
          />
        </div>

        <!-- Model Filter -->
        <div class="w-full sm:w-auto sm:min-w-[220px]">
          <label class="input-label">{{ t('usage.model') }}</label>
          <Select
            v-model="localFilters.model"
            data-test="or-filter-model"
            :options="resolvedModelOptions"
            searchable
            creatable
            clearable
            :placeholder="t('admin.usage.allModels')"
            @change="applyLocalFilters"
          />
        </div>

        <!-- Admin: Account Search -->
        <div
          v-if="role === 'admin'"
          ref="accountSearchRef"
          class="usage-filter-dropdown relative w-full sm:w-auto sm:min-w-[220px]"
        >
          <label class="input-label">{{ t('admin.usage.account') }}</label>
          <input
            v-model="accountKeyword"
            type="text"
            data-test="or-filter-account-input"
            class="input pr-8"
            :placeholder="t('admin.usage.searchAccountPlaceholder')"
            @input="debounceAccountSearch"
            @focus="showAccountDropdown = true"
          />
          <button
            v-if="localFilters.account_id"
            type="button"
            data-test="or-filter-account-clear"
            class="absolute right-2 top-9 text-gray-400 hover:text-gray-600 dark:hover:text-gray-200"
            aria-label="Clear account filter"
            @click="clearAccount"
          >
            ✕
          </button>
          <div
            v-if="showAccountDropdown && (accountResults.length > 0 || accountKeyword)"
            data-test="or-filter-account-dropdown"
            class="absolute z-50 mt-1 max-h-60 w-full overflow-auto rounded-lg border border-gray-200 bg-white shadow-lg dark:border-dark-600 dark:bg-dark-800"
          >
            <button
              v-for="a in accountResults"
              :key="a.id"
              type="button"
              :data-test="`or-filter-account-option-${a.id}`"
              class="w-full px-4 py-2 text-left text-sm text-gray-700 hover:bg-gray-100 dark:text-gray-200 dark:hover:bg-dark-700"
              @click="selectAccount(a)"
            >
              <span class="truncate">{{ a.name }}</span>
              <span class="ml-2 text-xs text-gray-400">#{{ a.id }}</span>
            </button>
          </div>
        </div>

        <!-- Group Filter -->
        <div class="w-full sm:w-auto sm:min-w-[200px]">
          <label class="input-label">{{ t('admin.usage.group') }}</label>
          <Select
            v-model="localFilters.group_id"
            data-test="or-filter-group"
            :options="resolvedGroupOptions"
            searchable
            @change="applyLocalFilters"
          />
        </div>

        <!-- Request Type / Stream Filter -->
        <div class="w-full sm:w-auto sm:min-w-[180px]">
          <label class="input-label">{{ t('usage.type') }}</label>
          <Select
            v-model="localFilters.stream"
            data-test="or-filter-stream"
            :options="streamOptions"
            @change="applyLocalFilters"
          />
        </div>

        <!-- Terminal Status Filter -->
        <div class="w-full sm:w-auto sm:min-w-[200px]">
          <label class="input-label">{{ t('usage.openrouter.terminalStatus') }}</label>
          <Select
            v-model="localFilters.terminal_type"
            data-test="or-filter-terminal-status"
            :options="terminalStatusOptions"
            @change="applyLocalFilters"
          />
        </div>

        <!-- Structured Output Filter -->
        <div class="w-full sm:w-auto sm:min-w-[180px]">
          <label class="input-label">{{ t('usage.openrouter.structuredOutput') }}</label>
          <Select
            v-model="localFilters.structured_output"
            data-test="or-filter-structured-output"
            :options="structuredOutputOptions"
            @change="applyLocalFilters"
          />
        </div>

        <!-- Debug Capture Filter -->
        <div class="w-full sm:w-auto sm:min-w-[180px]">
          <label class="input-label">{{ t('usage.openrouter.debugCaptureFilter') }}</label>
          <Select
            v-model="localFilters.debug_logged"
            data-test="or-filter-debug-capture"
            :options="debugCaptureOptions"
            @change="applyLocalFilters"
          />
        </div>
      </div>

      <!-- Right: actions -->
      <div class="flex w-full flex-wrap items-center justify-end gap-3 sm:w-auto">
        <button
          type="button"
          data-test="or-card-refresh-btn"
          class="btn btn-secondary"
          :disabled="loading"
          @click="loadItems"
        >
          {{ t('common.refresh') }}
        </button>
        <button
          type="button"
          data-test="or-card-reset-btn"
          class="btn btn-secondary"
          @click="resetLocalFilters"
        >
          {{ t('common.reset') }}
        </button>
        <button
          type="button"
          data-test="or-card-batch-export-btn"
          class="btn btn-primary"
          :disabled="exporting || pagination.total === 0"
          @click="handleBatchExport"
        >
          {{ exporting ? t('usage.exporting') : t('usage.openrouter.exportBatchJson') }}
        </button>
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
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { usageAPI } from '@/api/usage'
import { keysAPI } from '@/api/keys'
import { userGroupsAPI } from '@/api/groups'
import { adminAPI } from '@/api/admin'
import { adminUsageAPI, type SimpleApiKey, type SimpleUser } from '@/api/admin/usage'
import { formatDateTime } from '@/utils/format'
import Pagination from '@/components/common/Pagination.vue'
import Select, { type SelectOption } from '@/components/common/Select.vue'
import OpenRouterUsageDetailModal from './OpenRouterUsageDetailModal.vue'
import type {
  OpenRouterRequestDetail,
  OpenRouterRequestQueryParams,
  OpenRouterRequestSummary
} from '@/types'

interface SimpleAccount {
  id: number
  name: string
}

const props = defineProps<{
  role: 'user' | 'admin'
  startDate?: string
  endDate?: string
  userId?: number | null
  apiKeyId?: number | null
  accountId?: number | null
  groupId?: number | null
  modelOptions?: string[]
  apiKeyOptions?: SelectOption[]
  groupOptions?: SelectOption[]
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

const localFilters = reactive<{
  user_id: number | undefined
  api_key_id: number | null
  account_id: number | undefined
  group_id: number | null
  model: string | null
  stream: boolean | null
  terminal_type: string | null
  structured_output: boolean | null
  debug_logged: boolean | null
}>({
  user_id: props.role === 'admin' ? (props.userId ?? undefined) : undefined,
  api_key_id: props.apiKeyId ?? null,
  account_id: props.role === 'admin' ? (props.accountId ?? undefined) : undefined,
  group_id: props.groupId ?? null,
  model: null,
  stream: null,
  terminal_type: null,
  structured_output: null,
  debug_logged: null
})

// Admin autocomplete state (matching UsageFilters.vue)
const userSearchRef = ref<HTMLElement | null>(null)
const apiKeySearchRef = ref<HTMLElement | null>(null)
const accountSearchRef = ref<HTMLElement | null>(null)

const userKeyword = ref(props.role === 'admin' && props.userId ? `#${props.userId}` : '')
const userResults = ref<SimpleUser[]>([])
const showUserDropdown = ref(false)
let userSearchTimeout: ReturnType<typeof setTimeout> | null = null
let userSearchSequence = 0

const apiKeyKeyword = ref(props.role === 'admin' && props.apiKeyId ? `#${props.apiKeyId}` : '')
const apiKeyResults = ref<SimpleApiKey[]>([])
const showApiKeyDropdown = ref(false)
let apiKeySearchTimeout: ReturnType<typeof setTimeout> | null = null
let apiKeySearchSequence = 0

const accountKeyword = ref(props.role === 'admin' && props.accountId ? `#${props.accountId}` : '')
const accountResults = ref<SimpleAccount[]>([])
const showAccountDropdown = ref(false)
let accountSearchTimeout: ReturnType<typeof setTimeout> | null = null
let accountSearchSequence = 0

// Option lists & fallbacks
const seenModels = ref<string[]>([])
const fallbackApiKeys = ref<SelectOption[]>([])
const fallbackGroups = ref<SelectOption[]>([])

const resolvedModelOptions = computed<SelectOption[]>(() => {
  const set = new Set<string>()
  for (const m of props.modelOptions ?? []) {
    if (m) set.add(m)
  }
  for (const m of seenModels.value) {
    if (m) set.add(m)
  }
  if (localFilters.model) {
    set.add(localFilters.model)
  }
  return [
    { value: null, label: t('admin.usage.allModels') },
    ...Array.from(set).sort().map((m) => ({ value: m, label: m }))
  ]
})

const resolvedApiKeyOptions = computed<SelectOption[]>(() => {
  const source = props.apiKeyOptions !== undefined ? props.apiKeyOptions : fallbackApiKeys.value
  if (source.some((opt) => opt.value === null)) {
    return source
  }
  return [{ value: null, label: t('usage.allApiKeys') }, ...source]
})

const resolvedGroupOptions = computed<SelectOption[]>(() => {
  const source = props.groupOptions !== undefined ? props.groupOptions : fallbackGroups.value
  if (source.some((opt) => opt.value === null)) {
    return source
  }
  return [{ value: null, label: t('admin.usage.allGroups') }, ...source]
})

const streamOptions = computed<SelectOption[]>(() => [
  { value: null, label: t('admin.usage.allTypes') },
  { value: true, label: t('usage.stream') },
  { value: false, label: t('usage.sync') }
])

const terminalStatusOptions = computed<SelectOption[]>(() => [
  { value: null, label: t('usage.openrouter.allStatuses') },
  { value: 'completed', label: t('usage.openrouter.terminalTypes.completed') },
  { value: 'schema_exhausted', label: t('usage.openrouter.terminalTypes.schema_exhausted') },
  { value: 'upstream_error', label: t('usage.openrouter.terminalTypes.upstream_error') },
  { value: 'stream_error', label: t('usage.openrouter.terminalTypes.stream_error') },
  { value: 'client_canceled', label: t('usage.openrouter.terminalTypes.client_canceled') },
  { value: 'recovered_after_crash', label: t('usage.openrouter.terminalTypes.recovered_after_crash') }
])

const structuredOutputOptions = computed<SelectOption[]>(() => [
  { value: null, label: t('common.all') },
  { value: true, label: t('common.yes') },
  { value: false, label: t('common.no') }
])

const debugCaptureOptions = computed<SelectOption[]>(() => [
  { value: null, label: t('common.all') },
  { value: true, label: t('usage.openrouter.debugLogged') },
  { value: false, label: t('usage.openrouter.billingOnly') }
])

let abortController: AbortController | null = null

const mergeSeenModels = (rows: OpenRouterRequestSummary[]) => {
  if (!rows.length) return
  const next = new Set(seenModels.value)
  let changed = false
  for (const row of rows) {
    if (row.requested_model && !next.has(row.requested_model)) {
      next.add(row.requested_model)
      changed = true
    }
  }
  if (changed) {
    seenModels.value = Array.from(next).sort()
  }
}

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
  if (props.role === 'admin' && localFilters.user_id) params.user_id = localFilters.user_id
  if (localFilters.api_key_id) params.api_key_id = localFilters.api_key_id
  if (props.role === 'admin' && localFilters.account_id) params.account_id = localFilters.account_id
  if (localFilters.group_id) params.group_id = localFilters.group_id
  const model = (localFilters.model ?? '').trim()
  if (model) params.model = model
  if (localFilters.stream !== null) params.stream = localFilters.stream
  if (localFilters.terminal_type) params.terminal_type = localFilters.terminal_type
  if (localFilters.structured_output !== null) params.structured_output = localFilters.structured_output
  if (localFilters.debug_logged !== null) params.debug_logged = localFilters.debug_logged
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
      mergeSeenModels(items.value)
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

// Admin autocomplete helpers
const clearPendingUserSearch = () => {
  if (userSearchTimeout) {
    clearTimeout(userSearchTimeout)
    userSearchTimeout = null
  }
  userSearchSequence += 1
}

const clearPendingApiKeySearch = () => {
  if (apiKeySearchTimeout) {
    clearTimeout(apiKeySearchTimeout)
    apiKeySearchTimeout = null
  }
  apiKeySearchSequence += 1
}

const clearPendingAccountSearch = () => {
  if (accountSearchTimeout) {
    clearTimeout(accountSearchTimeout)
    accountSearchTimeout = null
  }
  accountSearchSequence += 1
}

const debounceUserSearch = () => {
  clearPendingUserSearch()
  const query = userKeyword.value.trim()
  if (!query) {
    userResults.value = []
    return
  }
  const sequence = userSearchSequence
  userSearchTimeout = setTimeout(async () => {
    userSearchTimeout = null
    try {
      const results = await adminUsageAPI.searchUsers(query)
      if (sequence === userSearchSequence) {
        userResults.value = (results || []).sort((a, b) => Number(a.deleted) - Number(b.deleted))
      }
    } catch {
      if (sequence === userSearchSequence) {
        userResults.value = []
      }
    }
  }, 300)
}

const debounceApiKeySearch = () => {
  clearPendingApiKeySearch()
  const sequence = apiKeySearchSequence
  apiKeySearchTimeout = setTimeout(async () => {
    apiKeySearchTimeout = null
    try {
      const results = await adminUsageAPI.searchApiKeys(
        localFilters.user_id,
        apiKeyKeyword.value || ''
      )
      if (sequence === apiKeySearchSequence) {
        apiKeyResults.value = results || []
      }
    } catch {
      if (sequence === apiKeySearchSequence) {
        apiKeyResults.value = []
      }
    }
  }, 300)
}

const debounceAccountSearch = () => {
  clearPendingAccountSearch()
  const query = accountKeyword.value.trim()
  if (!query) {
    accountResults.value = []
    return
  }
  const sequence = accountSearchSequence
  accountSearchTimeout = setTimeout(async () => {
    accountSearchTimeout = null
    try {
      const res = await adminAPI.accounts.list(1, 20, { search: query })
      if (sequence === accountSearchSequence) {
        accountResults.value = (res?.items || []).map((a) => ({ id: a.id, name: a.name }))
      }
    } catch {
      if (sequence === accountSearchSequence) {
        accountResults.value = []
      }
    }
  }, 300)
}

const clearApiKeyState = () => {
  clearPendingApiKeySearch()
  apiKeyKeyword.value = ''
  apiKeyResults.value = []
  showApiKeyDropdown.value = false
  localFilters.api_key_id = null
}

const selectUser = async (u: SimpleUser) => {
  clearPendingUserSearch()
  userKeyword.value = u.email
  showUserDropdown.value = false
  localFilters.user_id = u.id
  clearApiKeyState()
  applyLocalFilters()

  const sequence = apiKeySearchSequence
  try {
    const results = await adminUsageAPI.searchApiKeys(u.id, '')
    if (sequence === apiKeySearchSequence) {
      apiKeyResults.value = results || []
    }
  } catch {
    if (sequence === apiKeySearchSequence) {
      apiKeyResults.value = []
    }
  }
}

const clearUser = () => {
  clearPendingUserSearch()
  userKeyword.value = ''
  userResults.value = []
  showUserDropdown.value = false
  localFilters.user_id = undefined
  clearApiKeyState()
  applyLocalFilters()
}

const selectApiKey = (k: SimpleApiKey) => {
  clearPendingApiKeySearch()
  apiKeyKeyword.value = k.name || String(k.id)
  showApiKeyDropdown.value = false
  localFilters.api_key_id = k.id
  applyLocalFilters()
}

const onClearApiKey = () => {
  clearApiKeyState()
  applyLocalFilters()
}

const onApiKeyFocus = () => {
  showApiKeyDropdown.value = true
  if (apiKeyResults.value.length === 0) {
    debounceApiKeySearch()
  }
}

const selectAccount = (a: SimpleAccount) => {
  clearPendingAccountSearch()
  accountKeyword.value = a.name
  showAccountDropdown.value = false
  localFilters.account_id = a.id
  applyLocalFilters()
}

const clearAccount = () => {
  clearPendingAccountSearch()
  accountKeyword.value = ''
  accountResults.value = []
  showAccountDropdown.value = false
  localFilters.account_id = undefined
  applyLocalFilters()
}

const resetLocalFilters = () => {
  clearPendingUserSearch()
  clearPendingApiKeySearch()
  clearPendingAccountSearch()
  userKeyword.value = ''
  userResults.value = []
  showUserDropdown.value = false
  apiKeyKeyword.value = ''
  apiKeyResults.value = []
  showApiKeyDropdown.value = false
  accountKeyword.value = ''
  accountResults.value = []
  showAccountDropdown.value = false

  localFilters.user_id = undefined
  localFilters.api_key_id = null
  localFilters.account_id = undefined
  localFilters.group_id = null
  localFilters.model = null
  localFilters.stream = null
  localFilters.terminal_type = null
  localFilters.structured_output = null
  localFilters.debug_logged = null

  pagination.page = 1
  void loadItems()
}

const onDocumentClick = (e: MouseEvent) => {
  const target = e.target as Node | null
  if (!target) return

  const clickedInsideUser = userSearchRef.value?.contains(target) ?? false
  const clickedInsideApiKey = apiKeySearchRef.value?.contains(target) ?? false
  const clickedInsideAccount = accountSearchRef.value?.contains(target) ?? false

  if (!clickedInsideUser) showUserDropdown.value = false
  if (!clickedInsideApiKey) showApiKeyDropdown.value = false
  if (!clickedInsideAccount) showAccountDropdown.value = false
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

const loadFallbackFilterOptions = async () => {
  if (props.role === 'admin') {
    if (props.groupOptions === undefined && typeof adminAPI?.groups?.list === 'function') {
      try {
        const gs = await adminAPI.groups.list(1, 1000)
        fallbackGroups.value = (gs?.items || []).map((g) => ({ value: g.id, label: g.name }))
      } catch {
        // Ignore option loading errors (card remains usable)
      }
    }
    return
  }

  const tasks: Promise<void>[] = []
  if (props.apiKeyOptions === undefined && typeof keysAPI?.list === 'function') {
    tasks.push(
      (async () => {
        try {
          const firstPage = await keysAPI.list(1, 100)
          const keys = [...(firstPage?.items || [])]
          for (let page = 2; page <= (firstPage?.pages || 1) && keys.length > 0; page++) {
            const response = await keysAPI.list(page, 100)
            if (!response?.items?.length) break
            keys.push(...response.items)
          }
          fallbackApiKeys.value = keys.map((k) => ({ value: k.id, label: k.name }))
        } catch {
          // Ignore option loading errors
        }
      })()
    )
  }
  if (props.groupOptions === undefined && typeof userGroupsAPI?.getAvailable === 'function') {
    tasks.push(
      (async () => {
        try {
          const available = await userGroupsAPI.getAvailable()
          fallbackGroups.value = (available || []).map((g) => ({ value: g.id, label: g.name }))
        } catch {
          // Ignore option loading errors
        }
      })()
    )
  }
  if (tasks.length > 0) {
    await Promise.all(tasks)
  }
}

watch(
  () => [props.startDate, props.endDate, props.userId, props.apiKeyId, props.accountId, props.groupId] as const,
  ([, , nextUserId, nextApiKeyId, nextAccountId, nextGroupId], [, , prevUserId, prevApiKeyId, prevAccountId, prevGroupId]) => {
    if (props.role === 'admin' && nextUserId !== prevUserId) {
      clearPendingUserSearch()
      localFilters.user_id = nextUserId ?? undefined
      userKeyword.value = nextUserId ? `#${nextUserId}` : ''
      userResults.value = []
      showUserDropdown.value = false
    }
    if (nextApiKeyId !== prevApiKeyId) {
      localFilters.api_key_id = nextApiKeyId ?? null
      if (props.role === 'admin') {
        clearPendingApiKeySearch()
        apiKeyKeyword.value = nextApiKeyId ? `#${nextApiKeyId}` : ''
        apiKeyResults.value = []
        showApiKeyDropdown.value = false
      }
    }
    if (props.role === 'admin' && nextAccountId !== prevAccountId) {
      clearPendingAccountSearch()
      localFilters.account_id = nextAccountId ?? undefined
      accountKeyword.value = nextAccountId ? `#${nextAccountId}` : ''
      accountResults.value = []
      showAccountDropdown.value = false
    }
    if (nextGroupId !== prevGroupId) {
      localFilters.group_id = nextGroupId ?? null
    }
    pagination.page = 1
    void loadItems()
  }
)

onMounted(() => {
  if (props.role === 'admin') {
    document.addEventListener('click', onDocumentClick)
  }
  void loadFallbackFilterOptions()
  void loadItems()
})

onUnmounted(() => {
  abortController?.abort()
  clearPendingUserSearch()
  clearPendingApiKeySearch()
  clearPendingAccountSearch()
  if (props.role === 'admin') {
    document.removeEventListener('click', onDocumentClick)
  }
})

defineExpose({ reload: loadItems })
</script>

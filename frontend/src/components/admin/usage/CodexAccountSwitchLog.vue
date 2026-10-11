<template>
  <div class="overflow-hidden">
    <div class="flex items-center justify-between border-b border-gray-100 px-4 py-3 dark:border-dark-700">
      <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('usage.accountSwitchesHint') }}</p>
      <button type="button" class="btn btn-secondary px-2.5 py-1.5 text-xs" :disabled="loading" @click="load">
        <Icon name="refresh" size="sm" />
        {{ t('common.refresh') }}
      </button>
    </div>
    <div v-if="loading" class="flex h-40 items-center justify-center text-sm text-gray-500 dark:text-gray-400">
      <LoadingSpinner />
    </div>
    <div v-else-if="rows.length === 0" class="flex h-40 items-center justify-center text-sm text-gray-500 dark:text-gray-400">
      {{ t('usage.noAccountSwitches') }}
    </div>
    <div v-else class="overflow-x-auto">
      <table class="min-w-full text-xs">
        <thead>
          <tr class="border-b border-gray-100 text-left text-gray-500 dark:border-dark-700 dark:text-gray-400">
            <th class="px-4 py-2 font-medium">{{ t('usage.time') }}</th>
            <th class="px-4 py-2 font-medium">{{ t('usage.previousAccount') }}</th>
            <th class="px-4 py-2 text-right font-medium">{{ t('usage.previousScore') }}</th>
            <th class="px-4 py-2 font-medium">{{ t('usage.selectedAccount') }}</th>
            <th class="px-4 py-2 text-right font-medium">{{ t('usage.selectedScore') }}</th>
            <th class="px-4 py-2 font-medium">{{ t('usage.switchReason') }}</th>
            <th class="px-4 py-2 font-medium">{{ t('usage.model') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in rows" :key="row.id" class="border-b border-gray-50 dark:border-dark-800">
            <td class="whitespace-nowrap px-4 py-2 text-gray-600 dark:text-gray-400">{{ formatTime(row.created_at) }}</td>
            <td class="px-4 py-2 font-medium text-gray-900 dark:text-white">{{ getExtra(row, 'previous_account_name') || `#${getExtra(row, 'previous_account_id')}` }}</td>
            <td class="px-4 py-2 text-right tabular-nums text-gray-600 dark:text-gray-400">{{ formatScore(getExtra(row, 'previous_score'), getExtra(row, 'previous_score_known')) }}</td>
            <td class="px-4 py-2 font-medium text-gray-900 dark:text-white">{{ getExtra(row, 'selected_account_name') || `#${getExtra(row, 'selected_account_id')}` }}</td>
            <td class="px-4 py-2 text-right tabular-nums text-gray-600 dark:text-gray-400">{{ formatScore(getExtra(row, 'selected_score'), getExtra(row, 'selected_score_known')) }}</td>
            <td class="px-4 py-2 text-amber-600 dark:text-amber-400">{{ formatReason(getExtra(row, 'reason')) }}</td>
            <td class="max-w-[160px] truncate px-4 py-2 text-gray-600 dark:text-gray-400" :title="row.model || getExtra(row, 'model')">{{ row.model || getExtra(row, 'model') || '-' }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <Pagination v-if="total > pageSize" :page="page" :total="total" :page-size="pageSize" @update:page="onPage" @update:page-size="onPageSize" />
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { opsAPI, type OpsSystemLog } from '@/api/admin/ops'
import Pagination from '@/components/common/Pagination.vue'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import Icon from '@/components/icons/Icon.vue'

const { t } = useI18n()
const props = withDefaults(defineProps<{ startDate?: string; endDate?: string; groupId?: number | null }>(), { startDate: '', endDate: '', groupId: null })
const rows = ref<OpsSystemLog[]>([])
const total = ref(0)
const loading = ref(false)
const page = ref(1)
const pageSize = ref(20)

const toRFC3339 = (date: string, end = false) => {
  if (!date) return undefined
  const parsed = new Date(`${date}T${end ? '23:59:59.999' : '00:00:00'}`)
  return Number.isNaN(parsed.getTime()) ? undefined : parsed.toISOString()
}
const load = async () => {
  loading.value = true
  try {
    const response = await opsAPI.listSystemLogs({
      page: page.value,
      page_size: pageSize.value,
      start_time: toRFC3339(props.startDate),
      end_time: toRFC3339(props.endDate, true),
      component: 'openai.codex.account_switch',
      group_id: props.groupId,
    })
    rows.value = response.items || []
    total.value = response.total || 0
  } finally {
    loading.value = false
  }
}
const getExtra = (row: OpsSystemLog, key: string) => {
  const value = row.extra?.[key]
  return value == null ? '' : String(value)
}
const formatTime = (value: string) => new Date(value).toLocaleString()
const formatScore = (value: string, known: string) => known === 'false' ? '-' : (Number.isFinite(Number(value)) ? Number(value).toFixed(3) : '-')
const formatReason = (value: string) => value === 'upstream_failover' ? t('usage.switchReasonUpstreamFailover') : (value || '-')
const onPage = (value: number) => { page.value = value; void load() }
const onPageSize = (value: number) => { pageSize.value = value; page.value = 1; void load() }
watch(() => [props.startDate, props.endDate, props.groupId], () => { page.value = 1; void load() })
onMounted(() => { void load() })
</script>

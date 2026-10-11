<template>
  <div class="card p-4">
    <div class="mb-4 flex items-center justify-between gap-3">
      <h3 class="text-sm font-semibold text-gray-900 dark:text-white">
        {{ t('usage.accountCostDistribution') }}
      </h3>
      <span v-if="groupName" class="max-w-[11rem] truncate text-xs text-gray-500 dark:text-gray-400" :title="groupName">
        {{ groupName }}
      </span>
    </div>
    <div v-if="loading" class="flex h-48 items-center justify-center">
      <LoadingSpinner />
    </div>
    <div v-else-if="!groupId" class="flex h-48 items-center justify-center text-sm text-gray-500 dark:text-gray-400">
      {{ t('usage.selectGroupForAccountCost') }}
    </div>
    <div v-else-if="displayStats.length > 0 && chartData" class="flex flex-col items-center gap-4 sm:flex-row sm:gap-6">
      <div class="h-48 w-48 shrink-0">
        <Doughnut :data="chartData" :options="doughnutOptions" />
      </div>
      <div class="max-h-48 w-full min-w-0 flex-1 overflow-auto">
        <table class="w-full text-xs">
          <thead>
            <tr class="text-gray-500 dark:text-gray-400">
              <th class="pb-2 text-left">{{ t('usage.upstreamAccount') }}</th>
              <th class="pb-2 text-right">{{ t('admin.dashboard.requests') }}</th>
              <th class="pb-2 text-right">{{ t('admin.dashboard.accountCost') }}</th>
              <th class="pb-2 text-right">{{ t('usage.share') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in displayStats" :key="row.account_id" class="border-t border-gray-100 dark:border-dark-700">
              <td class="max-w-[150px] truncate py-1.5 font-medium text-gray-900 dark:text-white" :title="accountLabel(row)">
                {{ accountLabel(row) }}
              </td>
              <td class="py-1.5 text-right text-gray-600 dark:text-gray-400">{{ formatNumber(row.requests) }}</td>
              <td class="py-1.5 text-right text-orange-500 dark:text-orange-400">${{ formatCost(row.account_cost) }}</td>
              <td class="py-1.5 text-right text-gray-600 dark:text-gray-400">{{ formatShare(row.share) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
    <div v-else class="flex h-48 items-center justify-center text-sm text-gray-500 dark:text-gray-400">
      {{ t('admin.dashboard.noDataAvailable') }}
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { Chart as ChartJS, ArcElement, Tooltip, Legend } from 'chart.js'
import { Doughnut } from 'vue-chartjs'
import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import type { AccountCostStat } from '@/types'

ChartJS.register(ArcElement, Tooltip, Legend)

const { t } = useI18n()
const props = withDefaults(defineProps<{
  stats: AccountCostStat[]
  loading?: boolean
  groupId?: number | null
  groupName?: string
}>(), { loading: false, groupId: null, groupName: '' })

const colors = ['#f97316', '#3b82f6', '#10b981', '#ef4444', '#8b5cf6', '#ec4899', '#14b8a6', '#f59e0b', '#6366f1', '#84cc16']
const toNumber = (value: unknown) => Number.isFinite(Number(value)) ? Number(value) : 0
const displayStats = computed(() => [...(props.stats || [])].sort((a, b) => toNumber(b.account_cost) - toNumber(a.account_cost)))
const chartData = computed(() => ({
  labels: displayStats.value.map(accountLabel),
  datasets: [{ data: displayStats.value.map((row) => toNumber(row.account_cost)), backgroundColor: colors.slice(0, displayStats.value.length), borderWidth: 0 }]
}))
const doughnutOptions = computed(() => ({
  responsive: true,
  maintainAspectRatio: false,
  plugins: {
    legend: { display: false },
    tooltip: { callbacks: { label: (context: any) => `${context.label}: $${formatCost(context.raw)} (${formatShare(context.raw / displayStats.value.reduce((sum, row) => sum + toNumber(row.account_cost), 0))})` } }
  }
}))
const accountLabel = (row: AccountCostStat) => row.account_name || `#${row.account_id}`
const formatNumber = (value: number) => toNumber(value).toLocaleString()
const formatCost = (value: number) => toNumber(value).toFixed(6)
const formatShare = (value: number) => `${(toNumber(value) * 100).toFixed(1)}%`
</script>

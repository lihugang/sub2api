import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import OpenRouterUsageCard from '../OpenRouterUsageCard.vue'
import type { OpenRouterRequestDetail, OpenRouterRequestExportPayload, OpenRouterRequestSummary } from '@/types'

const {
  userListOpenRouter,
  userGetOpenRouterById,
  userExportOpenRouter,
  adminListOpenRouter,
  adminGetOpenRouterById,
  adminExportOpenRouter,
  showSuccess,
  showWarning,
  showError,
} = vi.hoisted(() => ({
  userListOpenRouter: vi.fn(),
  userGetOpenRouterById: vi.fn(),
  userExportOpenRouter: vi.fn(),
  adminListOpenRouter: vi.fn(),
  adminGetOpenRouterById: vi.fn(),
  adminExportOpenRouter: vi.fn(),
  showSuccess: vi.fn(),
  showWarning: vi.fn(),
  showError: vi.fn(),
}))

vi.mock('@/api/usage', () => ({
  usageAPI: {
    listOpenRouter: userListOpenRouter,
    getOpenRouterById: userGetOpenRouterById,
    exportOpenRouter: userExportOpenRouter,
  },
}))
vi.mock('@/api/admin/usage', () => ({
  adminUsageAPI: {
    listOpenRouter: adminListOpenRouter,
    getOpenRouterById: adminGetOpenRouterById,
    exportOpenRouter: adminExportOpenRouter,
  },
}))
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess, showWarning, showError }),
}))
vi.mock('@/utils/format', () => ({
  formatDateTime: (v: string) => v,
}))
vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key }),
}))

enableAutoUnmount(afterEach)

const baseSummary: OpenRouterRequestSummary = {
  id: 101,
  request_uid: 'req-uid-101',
  user_id: 7,
  user_email: 'alice@example.com',
  api_key_id: 11,
  api_key_name: 'or-prod-key',
  group_id: 2,
  group_name: 'openai',
  requested_model: 'openai/gpt-4o',
  stream: false,
  structured_output: true,
  response_format_type: 'json_schema',
  http_status: 200,
  terminal_type: 'completed',
  round_count: 2,
  total_input_tokens: 120,
  total_output_tokens: 45,
  total_cache_creation_tokens: 0,
  total_cache_read_tokens: 10,
  total_tokens: 175,
  total_actual_cost: 0.012345,
  total_duration_ms: 850,
  debug_logged: true,
  debug_expired: false,
  created_at: '2026-12-18T10:00:00Z',
}

const adminSummary: OpenRouterRequestSummary = {
  ...baseSummary,
  total_standard_cost: 0.01,
  total_account_cost: 0.008,
}

const userDetail: OpenRouterRequestDetail = {
  ...baseSummary,
  client_request_body: '{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}',
  client_response_body: '{"choices":[{"message":{"content":"{\\"ok\\":true}"}}]}',
  rounds: [
    {
      round_index: 0,
      round_kind: 'initial',
      http_status: 200,
      status: 'validation_failed',
      validation_summary: 'missing ok field',
      input_tokens: 60,
      output_tokens: 20,
      cache_creation_tokens: 0,
      cache_read_tokens: 0,
      total_tokens: 80,
      actual_cost: 0.005,
      duration_ms: 400,
      upstream_request_body: '{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}',
      upstream_response_body: '{"model":"openai/gpt-4o","choices":[{"message":{"content":"bad"}}]}',
    },
  ],
}

const adminDetail: OpenRouterRequestDetail = {
  ...adminSummary,
  client_request_body: userDetail.client_request_body,
  client_response_body: userDetail.client_response_body,
  rounds: [
    {
      ...userDetail.rounds[0],
      account_id: 99,
      account_name: 'secret-upstream-acct',
      platform: 'openai',
      upstream_model: 'gpt-4o-2024-11-20',
      upstream_endpoint: 'https://internal-upstream.example/v1/responses',
      standard_cost: 0.004,
      account_rate_multiplier: 0.8,
      account_cost: 0.0032,
    },
  ],
}

function mountCard(role: 'user' | 'admin') {
  return mount(OpenRouterUsageCard, {
    props: {
      role,
      startDate: '2026-12-17',
      endDate: '2026-12-18',
    },
    global: {
      stubs: {
        BaseDialog: { props: ['show', 'title'], template: '<div v-if="show" data-test="stub-dialog"><slot /></div>' },
        Pagination: true,
      },
    },
  })
}

beforeEach(() => {
  vi.clearAllMocks()
  Object.defineProperty(window.URL, 'createObjectURL', {
    value: vi.fn().mockReturnValue('blob:mock-url'),
    writable: true,
    configurable: true,
  })
  Object.defineProperty(window.URL, 'revokeObjectURL', {
    value: vi.fn(),
    writable: true,
    configurable: true,
  })
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
})

afterEach(() => {
  vi.restoreAllMocks()
})

describe('OpenRouterUsageCard', () => {
  it('hides admin costs and upstream account metadata in user role and supports single + batch JSON export', async () => {
    userListOpenRouter.mockResolvedValueOnce({ items: [baseSummary], total: 1, page: 1, page_size: 10, pages: 1 })
    userGetOpenRouterById.mockResolvedValueOnce(userDetail)
    const exportResp: OpenRouterRequestExportPayload = {
      exported_at: '2026-12-18T10:05:00Z',
      role: 'user',
      limit: 200,
      count: 1,
      truncated: false,
      items: [userDetail],
    }
    userExportOpenRouter.mockResolvedValueOnce(exportResp)

    const wrapper = mountCard('user')
    await flushPromises()

    expect(userListOpenRouter).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain('openai/gpt-4o')
    expect(wrapper.text()).toContain('$0.012345')
    expect(wrapper.text()).not.toContain('admin.usage.openrouterAccountCost')
    expect(wrapper.text()).not.toContain('Std $')

    // Open detail modal
    await wrapper.get('[data-test="or-view-btn-101"]').trigger('click')
    await flushPromises()
    expect(userGetOpenRouterById).toHaveBeenCalledWith(101)
    expect(wrapper.find('[data-test="or-detail-admin-costs"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="or-round-admin-meta-0"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('missing ok field')

    // Single JSON export inside modal
    await wrapper.get('[data-test="or-detail-export-btn"]').trigger('click')
    expect(showSuccess).toHaveBeenCalledWith('usage.openrouter.exportSuccess')

    // Batch JSON export on card
    await wrapper.get('[data-test="or-card-batch-export-btn"]').trigger('click')
    await flushPromises()
    expect(userExportOpenRouter).toHaveBeenCalledTimes(1)
    expect(showSuccess).toHaveBeenCalledTimes(2)
  })

  it('shows admin costs, upstream account/model/endpoint in admin role and warns on truncated batch export', async () => {
    adminListOpenRouter.mockResolvedValueOnce({ items: [adminSummary], total: 1, page: 1, page_size: 10, pages: 1 })
    adminGetOpenRouterById.mockResolvedValueOnce(adminDetail)
    adminExportOpenRouter.mockResolvedValueOnce({
      exported_at: '2026-12-18T10:05:00Z',
      role: 'admin',
      limit: 200,
      count: 200,
      truncated: true,
      items: [adminDetail],
    })

    const wrapper = mountCard('admin')
    await flushPromises()

    expect(adminListOpenRouter).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain('admin.usage.openrouterAccountCost')
    expect(wrapper.text()).toContain('Std $0.010000')
    expect(wrapper.text()).toContain('$0.008000')

    await wrapper.get('[data-test="or-view-btn-101"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="or-detail-admin-costs"]').exists()).toBe(true)
    const roundAdminMeta = wrapper.get('[data-test="or-round-admin-meta-0"]')
    expect(roundAdminMeta.text()).toContain('secret-upstream-acct')
    expect(roundAdminMeta.text()).toContain('gpt-4o-2024-11-20')
    expect(roundAdminMeta.text()).toContain('https://internal-upstream.example/v1/responses')

    await wrapper.get('[data-test="or-card-batch-export-btn"]').trigger('click')
    await flushPromises()
    expect(showWarning).toHaveBeenCalledWith('usage.openrouter.exportTruncated')
  })

  it('renders expired payload banner and recovered_after_crash banner properly in detail modal', async () => {
    const expiredDetail: OpenRouterRequestDetail = {
      ...userDetail,
      debug_logged: true,
      debug_expired: true,
      debug_cleaned_at: '2026-12-25T00:00:00Z',
      client_request_body: undefined,
      client_response_body: undefined,
    }
    const recoveredDetail: OpenRouterRequestDetail = {
      ...userDetail,
      terminal_type: 'recovered_after_crash',
      debug_logged: false,
      debug_expired: false,
    }

    userListOpenRouter.mockResolvedValueOnce({ items: [baseSummary], total: 1, page: 1, page_size: 10, pages: 1 })
    userGetOpenRouterById.mockResolvedValueOnce(expiredDetail).mockResolvedValueOnce(recoveredDetail)

    const wrapper = mountCard('user')
    await flushPromises()

    await wrapper.get('[data-test="or-view-btn-101"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="or-detail-expired-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="or-detail-recovered-banner"]').exists()).toBe(false)

    await wrapper.get('[data-test="or-view-btn-101"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="or-detail-recovered-banner"]').exists()).toBe(true)
  })
})

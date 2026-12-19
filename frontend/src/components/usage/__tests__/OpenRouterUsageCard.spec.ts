import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import OpenRouterUsageCard from '../OpenRouterUsageCard.vue'
import Select, { type SelectOption } from '@/components/common/Select.vue'
import type { OpenRouterRequestDetail, OpenRouterRequestExportPayload, OpenRouterRequestSummary } from '@/types'

const {
  userListOpenRouter,
  userGetOpenRouterById,
  userExportOpenRouter,
  userKeysList,
  userGroupsGetAvailable,
  adminListOpenRouter,
  adminGetOpenRouterById,
  adminExportOpenRouter,
  adminSearchUsers,
  adminSearchApiKeys,
  adminAccountsList,
  adminGroupsList,
  showSuccess,
  showWarning,
  showError,
} = vi.hoisted(() => ({
  userListOpenRouter: vi.fn(),
  userGetOpenRouterById: vi.fn(),
  userExportOpenRouter: vi.fn(),
  userKeysList: vi.fn(),
  userGroupsGetAvailable: vi.fn(),
  adminListOpenRouter: vi.fn(),
  adminGetOpenRouterById: vi.fn(),
  adminExportOpenRouter: vi.fn(),
  adminSearchUsers: vi.fn(),
  adminSearchApiKeys: vi.fn(),
  adminAccountsList: vi.fn(),
  adminGroupsList: vi.fn(),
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
vi.mock('@/api/keys', () => ({
  keysAPI: {
    list: userKeysList,
  },
}))
vi.mock('@/api/groups', () => ({
  userGroupsAPI: {
    getAvailable: userGroupsGetAvailable,
  },
}))
vi.mock('@/api/admin/usage', () => ({
  adminUsageAPI: {
    listOpenRouter: adminListOpenRouter,
    getOpenRouterById: adminGetOpenRouterById,
    exportOpenRouter: adminExportOpenRouter,
    searchUsers: adminSearchUsers,
    searchApiKeys: adminSearchApiKeys,
  },
}))
vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      list: adminAccountsList,
    },
    groups: {
      list: adminGroupsList,
    },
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

interface MountOptions {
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
}

function mountCard(opts: MountOptions | 'user' | 'admin') {
  const props: MountOptions = typeof opts === 'string'
    ? { role: opts, startDate: '2026-12-17', endDate: '2026-12-18' }
    : { startDate: '2026-12-17', endDate: '2026-12-18', ...opts }

  return mount(OpenRouterUsageCard, {
    props,
    global: {
      stubs: {
        BaseDialog: { props: ['show', 'title'], template: '<div v-if="show" data-test="stub-dialog"><slot /></div>' },
        Pagination: true,
        Select: true,
      },
    },
  })
}

function emitSelectChange(wrapper: ReturnType<typeof mountCard>, testId: string, value: string | number | boolean | null) {
  const target = wrapper.findAllComponents(Select).find((s) => s.attributes('data-test') === testId)
  expect(target, `Select with data-test="${testId}" should exist`).toBeDefined()
  target!.vm.$emit('update:modelValue', value)
  target!.vm.$emit('change', value, null)
}

beforeEach(() => {
  vi.clearAllMocks()
  userKeysList.mockResolvedValue({ items: [{ id: 11, name: 'or-prod-key' }], total: 1, page: 1, page_size: 100, pages: 1 })
  userGroupsGetAvailable.mockResolvedValue([{ id: 2, name: 'openai' }])
  adminGroupsList.mockResolvedValue({ items: [{ id: 2, name: 'openai' }, { id: 5, name: 'anthropic' }], total: 2, page: 1, page_size: 1000, pages: 1 })
  adminSearchUsers.mockResolvedValue([])
  adminSearchApiKeys.mockResolvedValue([])
  adminAccountsList.mockResolvedValue({ items: [], total: 0, page: 1, page_size: 20, pages: 0 })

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
  vi.useRealTimers()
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

    // Uses standard Select components with no raw HTML <select> elements
    expect(wrapper.findAll('select')).toHaveLength(0)
    // User role must not render admin-only User / Account search inputs
    expect(wrapper.find('[data-test="or-filter-user-input"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="or-filter-account-input"]').exists()).toBe(false)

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
    expect(wrapper.findAll('select')).toHaveLength(0)
    expect(wrapper.find('[data-test="or-filter-user-input"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="or-filter-api-key-input"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="or-filter-account-input"]').exists()).toBe(true)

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

  it('supports user Select filters, skips fallback fetches when parent passes options, exports with active filters, and resets cleanly', async () => {
    userListOpenRouter.mockResolvedValue({ items: [baseSummary], total: 1, page: 1, page_size: 10, pages: 1 })
    userExportOpenRouter.mockResolvedValue({
      exported_at: '2026-12-18T10:05:00Z',
      role: 'user',
      limit: 200,
      count: 1,
      truncated: false,
      items: [userDetail],
    })

    const wrapper = mountCard({
      role: 'user',
      modelOptions: ['anthropic/claude-sonnet-4.6'],
      apiKeyOptions: [
        { value: null, label: 'All Keys' },
        { value: 11, label: 'or-prod-key' },
      ],
      groupOptions: [
        { value: null, label: 'All Groups' },
        { value: 2, label: 'openai' },
      ],
    })
    await flushPromises()

    // Should not call fallback APIs when parent provides options
    expect(userKeysList).not.toHaveBeenCalled()
    expect(userGroupsGetAvailable).not.toHaveBeenCalled()

    // Model dropdown merges parent modelOptions with seen OpenRouter models
    const modelSelect = wrapper.findAllComponents(Select).find((s) => s.attributes('data-test') === 'or-filter-model')
    expect(modelSelect?.props('options')).toEqual([
      { value: null, label: 'admin.usage.allModels' },
      { value: 'anthropic/claude-sonnet-4.6', label: 'anthropic/claude-sonnet-4.6' },
      { value: 'openai/gpt-4o', label: 'openai/gpt-4o' },
    ])

    // Apply all user filters
    emitSelectChange(wrapper, 'or-filter-api-key', 11)
    emitSelectChange(wrapper, 'or-filter-model', 'openai/gpt-4o')
    emitSelectChange(wrapper, 'or-filter-group', 2)
    emitSelectChange(wrapper, 'or-filter-stream', true)
    emitSelectChange(wrapper, 'or-filter-terminal-status', 'completed')
    emitSelectChange(wrapper, 'or-filter-structured-output', true)
    emitSelectChange(wrapper, 'or-filter-debug-capture', false)
    await flushPromises()

    const lastListCall = userListOpenRouter.mock.calls.at(-1)?.[0]
    expect(lastListCall).toMatchObject({
      page: 1,
      page_size: 10,
      start_date: '2026-12-17',
      end_date: '2026-12-18',
      api_key_id: 11,
      model: 'openai/gpt-4o',
      group_id: 2,
      stream: true,
      terminal_type: 'completed',
      structured_output: true,
      debug_logged: false,
    })
    expect(lastListCall).not.toHaveProperty('user_id')
    expect(lastListCall).not.toHaveProperty('account_id')

    // Batch export passes exact same active filters without pagination
    await wrapper.get('[data-test="or-card-batch-export-btn"]').trigger('click')
    await flushPromises()
    const exportCall = userExportOpenRouter.mock.calls[0][0]
    expect(exportCall).toMatchObject({
      start_date: '2026-12-17',
      end_date: '2026-12-18',
      api_key_id: 11,
      model: 'openai/gpt-4o',
      group_id: 2,
      stream: true,
      terminal_type: 'completed',
      structured_output: true,
      debug_logged: false,
    })
    expect(exportCall).not.toHaveProperty('page')
    expect(exportCall).not.toHaveProperty('account_id')

    // Reset clears all local filters and reloads page 1
    await wrapper.get('[data-test="or-card-reset-btn"]').trigger('click')
    await flushPromises()
    const afterResetCall = userListOpenRouter.mock.calls.at(-1)?.[0]
    expect(afterResetCall).toMatchObject({
      page: 1,
      start_date: '2026-12-17',
      end_date: '2026-12-18',
    })
    expect(afterResetCall).not.toHaveProperty('api_key_id')
    expect(afterResetCall).not.toHaveProperty('model')
    expect(afterResetCall).not.toHaveProperty('group_id')
    expect(afterResetCall).not.toHaveProperty('stream')
    expect(afterResetCall).not.toHaveProperty('terminal_type')
    expect(afterResetCall).not.toHaveProperty('structured_output')
    expect(afterResetCall).not.toHaveProperty('debug_logged')
  })

  it('supports admin user/api-key/account autocomplete filters, Select filters, batch export, and reset', async () => {
    vi.useFakeTimers()
    adminListOpenRouter.mockResolvedValue({ items: [adminSummary], total: 1, page: 1, page_size: 10, pages: 1 })
    adminExportOpenRouter.mockResolvedValue({
      exported_at: '2026-12-18T10:05:00Z',
      role: 'admin',
      limit: 200,
      count: 1,
      truncated: false,
      items: [adminDetail],
    })
    adminSearchUsers.mockResolvedValue([
      { id: 7, email: 'alice@example.com', deleted: false },
      { id: 8, email: 'deleted@example.com', deleted: true },
    ])
    adminSearchApiKeys.mockResolvedValue([{ id: 11, name: 'or-prod-key', user_id: 7 }])
    adminAccountsList.mockResolvedValue({
      items: [{ id: 99, name: 'prod-openai-acct' }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })

    const wrapper = mountCard({
      role: 'admin',
      modelOptions: ['openai/gpt-4o'],
    })
    await flushPromises()
    expect(adminGroupsList).toHaveBeenCalledWith(1, 1000)

    // User autocomplete search & select
    const userInput = wrapper.get('[data-test="or-filter-user-input"]')
    await userInput.trigger('focus')
    await userInput.setValue('alice')
    vi.advanceTimersByTime(300)
    await flushPromises()
    expect(adminSearchUsers).toHaveBeenCalledWith('alice')
    expect(wrapper.get('[data-test="or-filter-user-dropdown"]').text()).toContain('admin.usage.userDeletedBadge')

    await wrapper.get('[data-test="or-filter-user-option-7"]').trigger('click')
    await flushPromises()
    expect(adminSearchApiKeys).toHaveBeenCalledWith(7, '')

    // API Key autocomplete select
    const apiKeyInput = wrapper.get('[data-test="or-filter-api-key-input"]')
    await apiKeyInput.trigger('focus')
    await flushPromises()
    await wrapper.get('[data-test="or-filter-api-key-option-11"]').trigger('click')
    await flushPromises()

    // Account autocomplete search & select
    const accountInput = wrapper.get('[data-test="or-filter-account-input"]')
    await accountInput.trigger('focus')
    await accountInput.setValue('prod-openai')
    vi.advanceTimersByTime(300)
    await flushPromises()
    expect(adminAccountsList).toHaveBeenCalledWith(1, 20, { search: 'prod-openai' })
    await wrapper.get('[data-test="or-filter-account-option-99"]').trigger('click')
    await flushPromises()

    // Group + Stream + Terminal status + Structured output + Debug capture
    emitSelectChange(wrapper, 'or-filter-group', 5)
    emitSelectChange(wrapper, 'or-filter-stream', false)
    emitSelectChange(wrapper, 'or-filter-terminal-status', 'schema_exhausted')
    emitSelectChange(wrapper, 'or-filter-structured-output', true)
    emitSelectChange(wrapper, 'or-filter-debug-capture', true)
    await flushPromises()

    expect(adminListOpenRouter.mock.calls.at(-1)?.[0]).toMatchObject({
      user_id: 7,
      api_key_id: 11,
      account_id: 99,
      group_id: 5,
      stream: false,
      terminal_type: 'schema_exhausted',
      structured_output: true,
      debug_logged: true,
    })

    // Batch export matches active admin filters
    await wrapper.get('[data-test="or-card-batch-export-btn"]').trigger('click')
    await flushPromises()
    expect(adminExportOpenRouter).toHaveBeenCalledWith(expect.objectContaining({
      user_id: 7,
      api_key_id: 11,
      account_id: 99,
      group_id: 5,
      stream: false,
      terminal_type: 'schema_exhausted',
      structured_output: true,
      debug_logged: true,
    }))

    // Clear account via ✕ button
    await wrapper.get('[data-test="or-filter-account-clear"]').trigger('click')
    await flushPromises()
    expect(adminListOpenRouter.mock.calls.at(-1)?.[0]).not.toHaveProperty('account_id')

    // Reset button clears remaining filters & inputs
    await wrapper.get('[data-test="or-card-reset-btn"]').trigger('click')
    await flushPromises()
    const resetCall = adminListOpenRouter.mock.calls.at(-1)?.[0]
    expect(resetCall).not.toHaveProperty('user_id')
    expect(resetCall).not.toHaveProperty('api_key_id')
    expect(resetCall).not.toHaveProperty('group_id')
    expect(resetCall).not.toHaveProperty('stream')
    expect((wrapper.get('[data-test="or-filter-user-input"]').element as HTMLInputElement).value).toBe('')
  })

  it('syncs changed parent props while keeping local selections independent on date-only updates', async () => {
    adminListOpenRouter.mockResolvedValue({ items: [adminSummary], total: 1, page: 1, page_size: 10, pages: 1 })

    const wrapper = mountCard({
      role: 'admin',
      startDate: '2026-12-17',
      endDate: '2026-12-18',
      userId: 7,
      groupId: 2,
    })
    await flushPromises()
    expect(adminListOpenRouter.mock.calls[0][0]).toMatchObject({
      user_id: 7,
      group_id: 2,
      start_date: '2026-12-17',
      end_date: '2026-12-18',
    })

    // User locally changes group & stream
    emitSelectChange(wrapper, 'or-filter-group', 5)
    emitSelectChange(wrapper, 'or-filter-stream', true)
    await flushPromises()
    expect(adminListOpenRouter.mock.calls.at(-1)?.[0]).toMatchObject({
      user_id: 7,
      group_id: 5,
      stream: true,
    })

    // Parent updates only startDate -> local group_id=5 and stream=true stay intact
    await wrapper.setProps({ startDate: '2026-12-16' })
    await flushPromises()
    expect(adminListOpenRouter.mock.calls.at(-1)?.[0]).toMatchObject({
      start_date: '2026-12-16',
      user_id: 7,
      group_id: 5,
      stream: true,
    })

    // Parent updates groupId & accountId -> syncs those changed props into local state
    await wrapper.setProps({ groupId: 9, accountId: 42 })
    await flushPromises()
    expect(adminListOpenRouter.mock.calls.at(-1)?.[0]).toMatchObject({
      user_id: 7,
      group_id: 9,
      account_id: 42,
      stream: true,
    })
  })
})

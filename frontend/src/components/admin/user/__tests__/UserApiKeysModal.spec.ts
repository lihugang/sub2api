import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import UserApiKeysModal from '../UserApiKeysModal.vue'
import type { AdminUser } from '@/types'

const { getKeys, updateApiKeyOpenRouterConfig, showSuccess, showError } = vi.hoisted(() => ({
  getKeys: vi.fn(),
  updateApiKeyOpenRouterConfig: vi.fn(),
  showSuccess: vi.fn(),
  showError: vi.fn(),
}))
vi.mock('@/api/admin', () => ({ adminAPI: {
  users: { getUserApiKeys: getKeys },
  groups: { getAll: vi.fn().mockResolvedValue([]) },
  apiKeys: {
    updateApiKeyGroup: vi.fn(),
    updateApiKeyOpenRouterConfig,
  },
} }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError, showSuccess }) }))
vi.mock('@/utils/format', () => ({ formatDateTime: (value: string) => value }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
enableAutoUnmount(afterEach)
beforeEach(() => {
  getKeys.mockReset()
  updateApiKeyOpenRouterConfig.mockReset()
  showSuccess.mockReset()
  showError.mockReset()
  vi.spyOn(console, 'error').mockImplementation(() => {})
})
afterEach(() => vi.restoreAllMocks())
function deferred() {
  let resolve!: (value: unknown) => void
  let reject!: (error: Error) => void
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}
const user = (id: number) => ({ id, email: `user${id}@example.com`, username: `user${id}` }) as AdminUser
const keys = (id: number, name: string) => ({
  items: [{
    id,
    name,
    key: 'sk-example-key-value-for-tests',
    status: 'active',
    created_at: '2026-09-20',
    group_id: null,
    openrouter_compat: false,
    openrouter_schema_max_retries: 2,
  }],
})
async function open() {
  const wrapper = mount(UserApiKeysModal, {
    props: { show: false, user: user(1) },
    global: { stubs: {
      BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /></div>' },
      GroupBadge: true, GroupOptionItem: true,
    } },
  })
  await wrapper.setProps({ show: true })
  return wrapper
}
async function switchUser(wrapper: Awaited<ReturnType<typeof open>>) {
  await wrapper.setProps({ show: false })
  await wrapper.setProps({ show: true, user: user(2) })
}

describe('user API key loading', () => {
  it('does not display the previous user keys when the next load fails', async () => {
    getKeys.mockResolvedValueOnce(keys(1, 'first-user-key')).mockRejectedValueOnce(new Error('unavailable'))
    const wrapper = await open(); await flushPromises()
    expect(wrapper.text()).toContain('first-user-key')
    await switchUser(wrapper); await flushPromises()
    expect(wrapper.text()).toContain('user2@example.com')
    expect(wrapper.text()).not.toContain('first-user-key')
  })

  it('does not replace current keys with a late previous response', async () => {
    const old = deferred()
    getKeys.mockReturnValueOnce(old.promise).mockResolvedValueOnce(keys(2, 'current-user-key'))
    const wrapper = await open()
    await switchUser(wrapper); await flushPromises()
    old.resolve(keys(1, 'old-user-key')); await flushPromises()
    expect(wrapper.text()).toContain('current-user-key')
    expect(wrapper.text()).not.toContain('old-user-key')
  })

  it('keeps the current request loading when an obsolete request fails', async () => {
    const old = deferred(); const current = deferred()
    getKeys.mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise)
    const wrapper = await open()
    await switchUser(wrapper)
    old.reject(new Error('obsolete')); await flushPromises()
    expect(wrapper.find('.animate-spin').exists()).toBe(true)
    current.resolve(keys(2, 'current-user-key')); await flushPromises()
    expect(wrapper.text()).toContain('current-user-key')
    expect(wrapper.find('.animate-spin').exists()).toBe(false)
  })

  it('loads keys when the selected user changes while the dialog is open', async () => {
    getKeys.mockResolvedValueOnce(keys(1, 'first-user-key')).mockResolvedValueOnce(keys(2, 'second-user-key'))
    const wrapper = await open(); await flushPromises()
    await wrapper.setProps({ user: user(2) }); await flushPromises()
    expect(getKeys).toHaveBeenLastCalledWith(2)
    expect(wrapper.text()).toContain('second-user-key')
    expect(wrapper.text()).not.toContain('first-user-key')
  })

  it('toggles OpenRouter compat mode and updates schema max retries inline', async () => {
    const baseKey = keys(42, 'admin-or-key').items[0]
    getKeys.mockResolvedValueOnce({ items: [{ ...baseKey }] })
    updateApiKeyOpenRouterConfig
      .mockResolvedValueOnce({
        api_key: { ...baseKey, openrouter_compat: true, openrouter_schema_max_retries: 2 },
        auto_granted_group_access: false,
      })
      .mockResolvedValueOnce({
        api_key: { ...baseKey, openrouter_compat: true, openrouter_schema_max_retries: 5 },
        auto_granted_group_access: false,
      })

    const wrapper = await open()
    await flushPromises()
    await nextTick()

    expect(wrapper.find('[data-test="admin-openrouter-badge"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="admin-openrouter-retries-42"]').exists()).toBe(false)

    await wrapper.get('[data-test="admin-openrouter-toggle-42"]').trigger('click')
    await flushPromises()

    expect(updateApiKeyOpenRouterConfig).toHaveBeenNthCalledWith(1, 42, {
      openrouter_compat: true,
    })
    expect(wrapper.find('[data-test="admin-openrouter-badge"]').exists()).toBe(true)

    await wrapper.get('[data-test="admin-openrouter-retries-42"]').setValue('5')
    await flushPromises()

    expect(updateApiKeyOpenRouterConfig).toHaveBeenNthCalledWith(2, 42, {
      openrouter_schema_max_retries: 5,
    })
    expect(showSuccess).toHaveBeenCalledTimes(2)

    // Failed retry count update must restore the select DOM value back to saved value (5)
    updateApiKeyOpenRouterConfig.mockRejectedValueOnce(new Error('server error'))
    const selectWrapper = wrapper.get('[data-test="admin-openrouter-retries-42"]')
    await selectWrapper.setValue('1')
    await flushPromises()
    expect((selectWrapper.element as HTMLSelectElement).value).toBe('5')
  })

  it('shows debug logging switch and retention days only for openrouter_compat keys with 1..90 validation', async () => {
    const baseKey = keys(77, 'debug-or-key').items[0]
    getKeys.mockResolvedValueOnce({
      items: [{
        ...baseKey,
        openrouter_compat: false,
        openrouter_debug_logging: false,
        openrouter_debug_retention_days: 7,
      }],
    })
    updateApiKeyOpenRouterConfig
      .mockResolvedValueOnce({
        api_key: {
          ...baseKey,
          openrouter_compat: true,
          openrouter_debug_logging: false,
          openrouter_debug_retention_days: 7,
        },
        auto_granted_group_access: false,
      })
      .mockResolvedValueOnce({
        api_key: {
          ...baseKey,
          openrouter_compat: true,
          openrouter_debug_logging: true,
          openrouter_debug_retention_days: 7,
        },
        auto_granted_group_access: false,
      })
      .mockResolvedValueOnce({
        api_key: {
          ...baseKey,
          openrouter_compat: true,
          openrouter_debug_logging: true,
          openrouter_debug_retention_days: 30,
        },
        auto_granted_group_access: false,
      })

    const wrapper = await open()
    await flushPromises()
    await nextTick()

    // Hidden when openrouter_compat is false
    expect(wrapper.find('[data-test="admin-openrouter-debug-toggle-77"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="admin-openrouter-retention-77"]').exists()).toBe(false)

    // Enable openrouter_compat -> debug controls appear
    await wrapper.get('[data-test="admin-openrouter-toggle-77"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="admin-openrouter-debug-toggle-77"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="admin-openrouter-retention-77"]').exists()).toBe(true)

    // Toggle debug logging ON
    await wrapper.get('[data-test="admin-openrouter-debug-toggle-77"]').trigger('click')
    await flushPromises()
    expect(updateApiKeyOpenRouterConfig).toHaveBeenNthCalledWith(2, 77, {
      openrouter_debug_logging: true,
    })

    // Out-of-range retention days (0 and 91) are rejected without API call and reset DOM
    const retentionInput = wrapper.get('[data-test="admin-openrouter-retention-77"]')
    await retentionInput.setValue('91')
    await retentionInput.trigger('change')
    await flushPromises()
    expect(updateApiKeyOpenRouterConfig).toHaveBeenCalledTimes(2)
    expect((retentionInput.element as HTMLInputElement).value).toBe('7')
    expect(showError).toHaveBeenCalledWith('admin.users.openrouterDebugRetentionInvalid')

    // Valid retention days (30) updates cleanly
    await retentionInput.setValue('30')
    await retentionInput.trigger('change')
    await flushPromises()
    expect(updateApiKeyOpenRouterConfig).toHaveBeenNthCalledWith(3, 77, {
      openrouter_debug_retention_days: 30,
    })

    // Failed API update restores DOM value to saved 30
    updateApiKeyOpenRouterConfig.mockRejectedValueOnce(new Error('network error'))
    await retentionInput.setValue('14')
    await retentionInput.trigger('change')
    await flushPromises()
    expect((retentionInput.element as HTMLInputElement).value).toBe('30')
  })
})

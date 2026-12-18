/**
 * Admin API Keys API endpoints
 * Handles API key management for administrators
 */

import { apiClient } from '../client'
import type { ApiKey } from '@/types'

export interface UpdateApiKeyGroupResult {
  api_key: ApiKey
  auto_granted_group_access: boolean
  granted_group_id?: number
  granted_group_name?: string
}

export interface AdminUpdateApiKeyPayload {
  group_id?: number | null
  reset_rate_limit_usage?: boolean
  openrouter_compat?: boolean
  openrouter_schema_max_retries?: number
  openrouter_debug_logging?: boolean
  openrouter_debug_retention_days?: number
}

/**
 * Atomically update admin-managed API key settings
 */
export async function updateApiKey(id: number, payload: AdminUpdateApiKeyPayload): Promise<UpdateApiKeyGroupResult> {
  const { data } = await apiClient.put<UpdateApiKeyGroupResult>(`/admin/api-keys/${id}`, payload)
  return data
}

/**
 * Update an API key's group binding
 * @param id - API Key ID
 * @param groupId - Group ID (0 to unbind, positive to bind, null/undefined to skip)
 * @returns Updated API key with auto-grant info
 */
export async function updateApiKeyGroup(id: number, groupId: number | null): Promise<UpdateApiKeyGroupResult> {
  return updateApiKey(id, {
    group_id: groupId === null ? 0 : groupId
  })
}

/**
 * Update an API key's OpenRouter compatibility mode, structured output retry cap, and debug logging config
 */
export async function updateApiKeyOpenRouterConfig(
  id: number,
  config: {
    openrouter_compat?: boolean
    openrouter_schema_max_retries?: number
    openrouter_debug_logging?: boolean
    openrouter_debug_retention_days?: number
  }
): Promise<UpdateApiKeyGroupResult> {
  return updateApiKey(id, config)
}

export const apiKeysAPI = {
  updateApiKey,
  updateApiKeyGroup,
  updateApiKeyOpenRouterConfig
}

export default apiKeysAPI

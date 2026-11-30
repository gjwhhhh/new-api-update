/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import type { ApiResponse } from '@/features/profile/types'
import { api } from '@/lib/api'
import { requireServerSuccess } from '@/lib/server-error-message'

export type CyberPolicy = {
  whitelist?: { user_ids: number[] | null }
  mode: 'off' | 'shadow' | 'enforce'
  scope: 'all' | 'token' | 'channel'
  token_ids: number[] | null
  channel_ids: number[] | null
  ttl_seconds: number
  capture_full_payload?: boolean
  match_message: boolean
  blocked_action?: 'block' | 'reroute'
  fallback_channel_id?: number
  notify_webhook_url?: string
  notify_webhook_secret?: string
  notify_webhook_secret_configured?: boolean
}

export type CyberWhitelistUser = { id: number; username: string }

export async function getCyberWhitelistUsers(
  lookup: string | number[],
  signal: AbortSignal
): Promise<CyberWhitelistUser[]> {
  // Keep batch lookup URLs below proxy request-line limits for large lists.
  if (Array.isArray(lookup) && lookup.length > 200) {
    const batches: Promise<CyberWhitelistUser[]>[] = []
    for (let index = 0; index < lookup.length; index += 200) {
      batches.push(
        getCyberWhitelistUsers(lookup.slice(index, index + 200), signal)
      )
    }
    return (await Promise.all(batches)).flat()
  }
  if (Array.isArray(lookup) && lookup.length === 0) return []
  const params = new URLSearchParams()
  if (typeof lookup === 'string') {
    if (lookup) params.set('q', lookup)
  } else {
    for (const id of lookup) params.append('id', String(id))
  }
  const response = await api.get<ApiResponse<CyberWhitelistUser[]>>(
    '/api/cyber/whitelist/users',
    { params, signal, disableDuplicate: true }
  )
  const users = requireServerSuccess(response.data).data
  if (!users) throw new Error('Missing Cyber whitelist users')
  return users
}

export type CyberFallbackRoute = {
  batch_id: string
  source_channel_id: number
  target_channel_id: number
  actual_channel_id: number
  group: string
  outcome: string
  reason: string
}

export type CyberEvent = {
  created_at: number
  request_id: string
  channel_id: number
  token_id: number
  token_name: string
  error_code: string
  protocol: string
  source: string
  action: string
  reason?: string
  fingerprint?: string
  fallback?: CyberFallbackRoute
}

export type CyberBan = {
  token_id: number
  channel_id: number
  fingerprint: string
  generation: string
  request_id: string
  created_at: number
  expires_at?: number
  permanent: boolean
}

type CyberReads = {
  policy: CyberPolicy
  events: { items: CyberEvent[]; total: number }
  bans: { items: CyberBan[]; cursor: string }
}

export async function fetchCyber<K extends keyof CyberReads>(
  path: K,
  params?: Record<string, string | number>,
  signal?: AbortSignal
): Promise<CyberReads[K]> {
  const response = await api.get<ApiResponse<CyberReads[K]>>(
    `/api/cyber/${path}`,
    // React Query owns cancellation and deduplication; a remount must not
    // reuse the HTTP client's promise from an aborted request.
    { params, signal, disableDuplicate: true }
  )
  const result = requireServerSuccess(response.data).data
  if (!result) throw new Error('Missing Cyber API response')
  return result
}

export async function saveCyberPolicy(
  policy: CyberPolicy
): Promise<CyberPolicy> {
  const response = await api.put<ApiResponse<CyberPolicy>>(
    '/api/cyber/policy',
    policy
  )
  const result = requireServerSuccess(response.data).data
  if (!result) throw new Error('Missing Cyber API response')
  return result
}

export async function revokeCyberBan(
  ban: CyberBan,
  reason: string
): Promise<void> {
  const { token_id, channel_id, fingerprint, generation } = ban
  const response = await api.post<ApiResponse<null>>('/api/cyber/bans/revoke', {
    token_id,
    channel_id,
    fingerprint,
    generation,
    reason,
  })
  requireServerSuccess(response.data)
}

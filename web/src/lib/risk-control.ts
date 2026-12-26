// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { toRFC3339 } from '../components/fmt.ts'
import type { components } from './api/schema.d.ts'

type RiskFilter = components['schemas']['RiskFilter']
type RiskMode = components['schemas']['RiskMode']
type RiskPolicy = components['schemas']['RiskPolicy']
type RiskPage = components['schemas']['RiskPage']
export type RiskDraft = Partial<Record<Exclude<keyof RiskFilter, 'limit' | 'cursor'>, string>>

export const riskSources: Record<components['schemas']['RiskSource'], string> = {
  'session-id': 'Session-Id', 'x-session-id': 'X-Session-Id', 'thread-id': 'Thread-Id',
  prompt_cache_key: 'prompt_cache_key', conversation_id: 'conversation_id', session_id: 'session_id',
}

const isMode = (value: string): value is RiskMode => value === 'off' || value === 'observe' || value === 'enforce'
const isInteger = (value: string, min: number, max = Number.MAX_SAFE_INTEGER) =>
  /^\d+$/.test(value) && Number(value) >= min && Number(value) <= max

export function buildRiskPolicy(mode: string, hours: string, capacity: string): RiskPolicy | null {
  if (!isMode(mode) || !isInteger(hours, 1, 168) || !isInteger(capacity, 1, 100000)) return null
  return { mode, ttl_hours: Number(hours), capacity: Number(capacity) }
}

// A cached GET cannot prove enforcement is still active. Only the dialog's
// approval of this exact PUT can authorize a save targeting Enforce.
export function confirmEnforce(next: RiskPolicy, approved?: RiskPolicy) {
  return next.mode === 'enforce' && (approved?.mode !== next.mode || approved.ttl_hours !== next.ttl_hours || approved.capacity !== next.capacity)
}

export function buildRiskFilter(draft: RiskDraft, limit = 20): RiskFilter | null {
  if (!Number.isInteger(limit) || limit < 1 || limit > 100) return null
  const filter: RiskFilter = { limit }
  for (const key of ['user_id', 'key_id', 'group_id', 'account_id', 'min_count', 'max_count', 'min_remaining_seconds', 'max_remaining_seconds'] as const) {
    const value = draft[key]
    if (!value) continue
    if (!isInteger(value, key.endsWith('_seconds') ? 0 : 1)) return null
    filter[key] = Number(value)
  }
  if (filter.min_count != null && filter.max_count != null && filter.min_count > filter.max_count) return null
  if (filter.min_remaining_seconds != null && filter.max_remaining_seconds != null && filter.min_remaining_seconds > filter.max_remaining_seconds) return null
  for (const key of ['first', 'last', 'expires'] as const) {
    const from = draft[`${key}_from`], to = draft[`${key}_to`]
    const start = toRFC3339(from ?? ''), end = toRFC3339(to ?? '')
    if ((from && !start) || (to && !end) || (start && end && start > end)) return null
    if (start) filter[`${key}_from`] = start
    if (end) filter[`${key}_to`] = end
  }
  for (const key of ['session_id', 'model'] as const) {
    const value = draft[key]
    if (!value) continue
    if (new TextEncoder().encode(value).length > 256 || !value.trim() || /\p{Cc}/u.test(value)) return null
    filter[key] = value
  }
  if (draft.mode) {
    if (!isMode(draft.mode)) return null
    filter.mode = draft.mode
  }
  if (draft.source) {
    if (!Object.hasOwn(riskSources, draft.source)) return null
    filter.source = draft.source as keyof typeof riskSources
  }
  if (draft.type) {
    if (draft.type !== 'cyber_policy') return null
    filter.type = draft.type
  }
  return filter
}

export function remainingSeconds(expires: string, now: string) {
  return Math.max(0, Math.floor((Date.parse(expires) - Date.parse(now)) / 1000))
}

export async function loadRiskPage(
  filter: RiskFilter, cursors: readonly string[], signal: AbortSignal,
  search: (filter: RiskFilter, signal: AbortSignal) => Promise<RiskPage>,
): Promise<RiskPage> {
  // A server window can contain zero matches. Keep only this page of rows;
  // ask for the remaining slots so the next cursor never skips a match.
  const limit = filter.limit ?? 20
  const rows: RiskPage['rows'] = []
  const seen = new Set(cursors)
  let cursor = cursors.at(-1)
  for (;;) {
    signal.throwIfAborted()
    const page = await search({ ...filter, limit: limit - rows.length, ...(cursor && { cursor }) }, signal)
    signal.throwIfAborted()
    const next = page.next_cursor
    if (next !== null && (!next || seen.has(next))) throw new Error('Invalid risk cursor')
    rows.push(...page.rows)
    if (rows.length >= limit || next === null) return { ...page, rows }
    seen.add(next)
    cursor = next
  }
}

import type { QueryState } from '@tanstack/react-query'
import { parseMultiplierInput } from '../components/fmt.ts'
import type { components } from './api/schema.d.ts'
import { isCurrentSubscriptionRead as isCurrentRead } from './subscription.ts'

type UserGroups = components['schemas']['UserGroupsResponse']
export const MAX_USER_GROUPS = 100
// Empty text keeps the server value; an explicit null clears the override.
export type GrantDraft = Record<number, { checked: boolean; mult: string | null }>

// Compare the full GET, not the edited PUT. A missing override means null, never zero.
export function grantReadState(entry: QueryState | undefined, shown?: UserGroups, initial?: UserGroups) {
  if (!shown || !isCurrentRead(entry, shown)) return 'blocked'
  if (!initial || initial === shown) return 'ready'
  const ids = new Set(shown.group_ids)
  return ids.size === initial.group_ids.length && initial.group_ids.every(id =>
    ids.has(id) && (initial.multipliers?.[id] ?? null) === (shown.multipliers?.[id] ?? null),
  ) ? 'ready' : 'changed'
}

export function grantDraft(echo: UserGroups): GrantDraft {
  const draft: GrantDraft = {}
  for (const id of echo.group_ids) {
    const value = echo.multipliers?.[id]
    draft[id] = { checked: true, mult: value === null ? null : String(value ?? '') }
  }
  return draft
}

// Public groups are implicit unless already assigned or given an override.
export function changeGrant(draft: GrantDraft, id: number, value: boolean | string | null, implicitPublic = false): GrantDraft {
  const row = typeof value === 'boolean'
    ? { checked: value, mult: draft[id] ? draft[id].mult : '' }
    : { checked: !implicitPublic || !!value?.trim(), mult: value }
  return { ...draft, [id]: row }
}

export function groupReplacement(draft: GrantDraft): components['schemas']['UserGroupsBody'] | null {
  const group_ids: number[] = []
  const multipliers: Record<string, number | null> = {}
  for (const [id, { checked, mult }] of Object.entries(draft)) {
    if (!checked) continue
    group_ids.push(Number(id))
    if (group_ids.length > MAX_USER_GROUPS) return null
    if (mult === null) multipliers[id] = null
    else if (mult.trim()) {
      const parsed = parseMultiplierInput(mult)
      if (parsed === null) return null
      multipliers[id] = parsed
    }
  }
  return Object.keys(multipliers).length ? { group_ids, multipliers } : { group_ids }
}

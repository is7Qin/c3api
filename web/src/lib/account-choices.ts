import { useDeferredValue } from 'react'
import { isSIWCCredentialType } from './siwc-login.ts'
import { canFetchUpstreamModels } from './template-extensions.ts'

export const isCodexExtCt = (ct?: string | null) => ct === 'codex-oauth' || ct === 'codex-pat'
export const isBpsCt = (ct?: string | null) => ct === 'bps'

// SameUpstreamFace is narrower than the endpoint/credential-form distinction.
function templateFace(ct?: string) {
  if (canFetchUpstreamModels(ct)) return 'static'
  if (isCodexExtCt(ct)) return 'codex'
  if (isBpsCt(ct)) return 'bps'
  if (isSIWCCredentialType(ct)) return 'siwc'
}

export function matchesTemplateFace(sources: (string | undefined)[], candidate?: string) {
  const face = templateFace(candidate)
  if (!sources.length) return face === 'static' || face === 'codex'
  return face !== undefined && sources.every(ct => templateFace(ct) === face)
}

export function nameChoice(row: { ID?: number; Name?: string }): [string, string] {
  return [String(row.ID), row.Name ?? `#${row.ID}`]
}

// Base UI needs a registered item, not just a label, for the controlled value.
export function choiceItems(options: [string, string][], value: string | null, pickedLabel?: string) {
  const items = Object.fromEntries(options)
  const offPage = value && !Object.hasOwn(items, value) ? value : undefined
  if (offPage) items[offPage] = pickedLabel ?? `#${offPage}`
  return { items, offPage }
}

type RegisteredChoice = { items: Record<string, string>; offPage?: string }

export function retainOffPage(current: RegisteredChoice, previous?: string, label?: string): RegisteredChoice {
  if (current.offPage || !previous || label === undefined || Object.hasOwn(current.items, previous)) return current
  return { items: { ...current.items, [previous]: label }, offPage: previous }
}

// Base UI checks the previous controlled value when an item unmounts. Defer only
// removal of the disabled registration, never the value or eligible candidates.
export function useRegisteredChoice(current: RegisteredChoice) {
  const { offPage, items } = current
  return retainOffPage(current, useDeferredValue(offPage), useDeferredValue(offPage && items[offPage]))
}

// GET account groups returns explicit null for ungrouped accounts despite the array schema.
export function accountGroupEcho(echo: { group_ids: number[] | null }) {
  const ids = echo?.group_ids
  if (ids === null) return { group_ids: [] }
  if (!Array.isArray(ids) || !ids.every(id => Number.isSafeInteger(id) && id > 0)) throw new Error('Invalid account groups')
  return { group_ids: ids }
}

// The last successful data can still be present during a refetch or after a 503.
export function readyGroupEcho(q: { isSuccess: boolean; isFetchedAfterMount: boolean; fetchStatus: string; data?: { group_ids: number[] } }) {
  return q.isFetchedAfterMount && q.isSuccess && q.fetchStatus === 'idle' && Array.isArray(q.data?.group_ids)
}

import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useAccountSurface, type SurfaceKind } from './api/scope'

// Each picker navigates independently. Only concurrent readers of the same
// surface/window share data; a selection is not a request to retain old pages.
function useChoiceWindow<T extends { ID?: number }>(
  resource: 'templates' | 'groups', kind: SurfaceKind,
  list: (params: { limit: number; offset: number }) => Promise<{ rows: T[]; total: number }>,
  active: boolean, value?: string,
) {
  const [offset, setOffset] = useState(0)
  if (!active && offset) setOffset(0)
  const params = { limit: 50, offset }
  const q = useQuery({
    queryKey: [resource, 'choices', kind, params],
    queryFn: () => list(params),
    enabled: active,
    staleTime: 30_000,
    gcTime: 0,
  })
  const rows = active && q.isSuccess ? q.data.rows ?? [] : []
  const complete = q.isSuccess && offset === 0 && rows.length === q.data.total
  const [pin, setPin] = useState<{ kind: SurfaceKind; row: T }>()
  const current = value ? rows.find(r => String(r.ID) === value) : undefined
  const picked = current ?? (pin?.kind === kind && String(pin.row.ID) === value ? pin.row : undefined)
  if (picked !== pin?.row || (pin && pin.kind !== kind)) setPin(picked ? { kind, row: picked } : undefined)
  return { q, rows, picked, complete, ...params, setOffset }
}

export function useTemplateWindow(active: boolean, value?: string) {
  const { api, kind } = useAccountSurface()
  return useChoiceWindow('templates', kind, api.listTemplates, active, value)
}

export function useGroupWindow(active: boolean, value?: string) {
  const { api, kind } = useAccountSurface()
  return useChoiceWindow('groups', kind, api.listGroups, active, value)
}

export type ChoiceWindow = ReturnType<typeof useTemplateWindow | typeof useGroupWindow>

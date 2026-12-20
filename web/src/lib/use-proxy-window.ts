import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useAccountSurface } from './api/scope'
import { proxyPageOffset } from './proxy-form'
import { useDebounced } from './use-debounced'

export function useProxyWindow() {
  const { kind, api } = useAccountSurface()
  const [limit, setLimit] = useState(20)
  const [offset, setOffset] = useState(0)
  const [term, setTerm] = useState('')
  const search = useDebounced(term.trim(), 300)
  const params = { limit, offset, search }
  const queryKey = ['proxies', kind, params] as const
  const searching = term.trim() !== search
  const q = useQuery({
    queryKey,
    queryFn: ({ signal }) => api.listProxies(params, signal),
    enabled: !searching,
    gcTime: 0,
  })
  const changeSearch = (value: string) => { setTerm(value); setOffset(0) }
  const changeLimit = (value: number) => { setLimit(value); setOffset(0) }
  const total = q.data?.total ?? 0
  const corrected = q.isSuccess ? proxyPageOffset(total, limit, offset) : offset
  if (q.fetchStatus === 'idle' && corrected !== offset) setOffset(corrected)
  const pending = searching || q.isPending || corrected !== offset
  const rows = pending ? [] : q.data?.rows ?? []
  return { q, queryKey, kind, api, rows, total, pending, limit, offset, search, term, setOffset, changeSearch, changeLimit }
}

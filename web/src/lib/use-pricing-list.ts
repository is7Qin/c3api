// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 价格列表（分页/筛选/排序）状态机：自 web/src/pages/pricing.tsx 下沉，pricing 页
// 与分组价格覆盖弹窗（全量价表主视图）共用，行为不变。查询键 ['prices', …] 与
// 定价写面失效保持一致。
//
// 搜索词 300ms 防抖后才进入查询键（`model` 唯一索引服务不了前导通配的 ILIKE，逐键查询
// 等于每按一键扫一遍表）；列头排序与搜索词互斥（列头优先）——「发哪个排序」的唯一判据
// 在 lib/pricing-sort.ts，这里只消费它的返回值。
import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api } from '@/App'
import type { SortOrder } from '@/components/sortable-header'
import type { components } from '@/lib/api/schema'
import { pricingSortParams } from './pricing-sort'
import { useDebounced } from './use-debounced'

export type PriceEntry = components['schemas']['PriceEntry']
export type PricingMode = 'token' | 'image' | 'call'

export type PricingListState = {
  mode: PricingMode
  page: number
  pageSize: number
  // model = 搜索框输入原值（回显与 hasFilters 都读它）；modelQuery = 防抖后真正进入
  // 查询键与请求参数的值。
  model: string
  modelQuery: string
  source: string
  provider: string
  activeSort: string | null
  order: SortOrder
  data: { total: number; rows: PriceEntry[] } | undefined
  rows: PriceEntry[]
  isLoading: boolean
  isError: boolean
  error: unknown
  hasFilters: boolean
  setPage: (n: number) => void
  setPageSize: (n: number) => void
  setModel: (v: string) => void
  setSource: (v: string) => void
  setProvider: (v: string) => void
  toggleSort: (col: string) => void
  clearFilters: () => void
}

export function usePricingList(mode: PricingMode, enabled = true): PricingListState {
  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(20)
  const [model, setModel] = useState('')
  const [source, setSource] = useState('all')
  const [provider, setProvider] = useState('all')
  const [activeSort, setActiveSort] = useState<string | null>(null)
  const [order, setOrder] = useState<SortOrder>('desc')
  const modelQuery = useDebounced(model, 300)
  const { sort, order: ord } = pricingSortParams(activeSort, order, modelQuery)
  const { data, isLoading, isError, error } = useQuery({
    queryKey: ['prices', { mode, page, page_size: pageSize, source, provider, model: modelQuery, sort, order: ord }],
    queryFn: () =>
      api.listPriceEntries({
        page,
        page_size: pageSize,
        mode,
        source: source === 'all' ? undefined : source,
        provider: provider === 'all' ? undefined : provider,
        model: modelQuery || undefined,
        sort,
        order: ord,
      }),
    enabled,
  })
  const rows = data?.rows ?? []
  useEffect(() => {
    if (!isLoading && !isError && rows.length === 0 && page > 1) setPage(1)
  }, [isLoading, isError, rows.length, page])
  const setPageSizeWrapped = (s: number) => { setPageSize(s); setPage(1) }
  const setModelWrapped = (v: string) => { setModel(v); setPage(1) }
  const setSourceWrapped = (v: string) => { setSource(v); setPage(1) }
  const setProviderWrapped = (v: string) => { setProvider(v); setPage(1) }
  const toggleSort = (col: string) => {
    setPage(1)
    if (activeSort !== col) { setActiveSort(col); setOrder('desc') }
    else if (order === 'desc') setOrder('asc')
    else { setActiveSort(null); setOrder('desc') }
  }
  const hasFilters = model !== '' || source !== 'all' || provider !== 'all'
  const clearFilters = () => { setModel(''); setSource('all'); setProvider('all'); setPage(1) }
  return {
    mode,
    page,
    pageSize,
    model,
    modelQuery,
    source,
    provider,
    activeSort,
    order,
    data,
    rows,
    isLoading,
    isError,
    error,
    hasFilters,
    setPage,
    setPageSize: setPageSizeWrapped,
    setModel: setModelWrapped,
    setSource: setSourceWrapped,
    setProvider: setProviderWrapped,
    toggleSort,
    clearFilters,
  }
}

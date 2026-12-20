// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 页码按钮组计算（标准滑动窗口）：totalPages ≤ 7 全显；否则首尾页 + 当前页前后各 2 页，
// 缺口以 'ellipsis' 占位（渲染为「…」）。current 靠近首尾时窗口自然收敛。
// 供 Pagination（offset/limit）与 PagePagination（page/page_size）共用。
export function pageNumbers(current: number, totalPages: number): (number | 'ellipsis')[] {
  if (totalPages <= 7) return Array.from({ length: totalPages }, (_, i) => i + 1)
  const pages = new Set<number>([1, totalPages])
  for (let p = current - 2; p <= current + 2; p++) {
    if (p >= 1 && p <= totalPages) pages.add(p)
  }
  const out: (number | 'ellipsis')[] = []
  let prev = 0
  for (const p of [...pages].sort((a, b) => a - b)) {
    if (p - prev > 1) out.push('ellipsis')
    out.push(p)
    prev = p
  }
  return out
}

export const FIRST_DETAIL_PAGE = { limit: 20, offset: 0 }

// 当前列表独占的窗口。只根据本页成功且已结束的请求纠正越界，不能用刷新中的缓存或错误态归零。
export function detailPager(
  { limit, offset }: typeof FIRST_DETAIL_PAGE,
  setPage: (page: typeof FIRST_DETAIL_PAGE) => void,
  query: { isSuccess: boolean; fetchStatus: string; data?: { total: number } },
) {
  const total = query.data?.total ?? 0
  const onOffsetChange = (offset: number) => setPage({ limit, offset })
  if (query.isSuccess && query.fetchStatus === 'idle' && offset > 0 && offset >= total) {
    onOffsetChange(Math.max(0, Math.ceil(total / limit) - 1) * limit)
  }
  return {
    limit, offset, total, pageSizes: [10, 20, 50, 100], onOffsetChange,
    onLimitChange: (limit: number) => setPage({ limit, offset: 0 }),
  }
}

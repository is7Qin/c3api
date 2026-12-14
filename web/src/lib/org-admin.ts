// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 管理台组织页（/app/organizations）的**纯逻辑**：列表工具栏的参数装配 + 候选搜索常量。
//
// 为什么抽成 lib（而不是留在页面里）：这里是「查询参数形状」的唯一事实源——
//   - `search` 必 trim 且空串**不发送**（服务端对空串按「不过滤」处理，但发空串会让
//     缓存键与「没搜过」分裂成两个 query）；
//   - `status` 是 base-ui Select 的**空值哨兵**映射（`__all__` → 不发 status）。base-ui
//     不接受空串值，sentinel 必须同时存在于 `items` 与 `SelectItem value`（web/AGENTS.md
//     的 Select label 契约）——映射判据只有这一份；
//   - `limit/offset` 是**服务端权威钳制**的镜像（orgs/roster/audit 的上限都是 200；
//     超上限时服务端裁剪、而本地页码计算仍按未钳制值 ⇒ 页码与总数对不上）。
//
// 页面只做渲染与交互；参数装配、哨兵映射、裁剪判据全部在这里，用例见
// `org-admin.test.ts`（`node --test` 进 CI 门禁）。

// 组织状态筛选的「全部」哨兵（base-ui Select 不接受空串值）。
export const ORG_STATUS_ALL = '__all__'

// 组织状态筛选的三个档位：'' = 全部（不发 status）。
export type OrgStatusFilter = '' | 'active' | 'disabled'

// orgStatusFromSelect Select 值 → 筛选态；哨兵与未知值都归一成「全部」。
// 服务端对**非法** status 是 400（不是静默忽略），所以这里绝不能把未知值直接透传。
export const orgStatusFromSelect = (v: string): OrgStatusFilter =>
  v === 'active' || v === 'disabled' ? v : ''

// orgStatusToSelect 筛选态 → Select 值（哨兵），`Select value` 与 `items` 键同源。
export const orgStatusToSelect = (v: OrgStatusFilter): string => v || ORG_STATUS_ALL

// 服务端分页上限（orgs / roster / audit / ledger 四处的 `limit` 上限都是 200）。
// 页码组件的 `pageSizes` 必须全部 ≤ 它，否则选中值被服务端裁剪后页码算错。
export const PAGE_LIMIT_MAX = 200

// `clampPageWindow` 的缺省 limit 回落值（= 服务端 openapi 缺省 50）：只在 limit
// 非整数/非有限时生效（见 orgListParams 的 `defaultLimit`）。
// 注意：它**不是**组织页的初始每页条数——`pages/organizations.tsx` 的初值是
// `useState(20)`（与 `pages/users.tsx` 一致）；别把本常量当页面初值。
export const ORG_LIMIT_DEFAULT = 50

// 分页条可选每页条数（全部 ≤ PAGE_LIMIT_MAX）。
export const ORG_PAGE_SIZES = [10, 20, 50, 100] as const

// 搜索即添加的防抖毫秒数（spec S5：「useDebounced(300) 服务端搜索」）。
export const ORG_SEARCH_DEBOUNCE_MS = 300

// 候选条数上限（spec S5：「候选 GET /api/admin/users?email=&limit=20」）。
export const ORG_CANDIDATE_LIMIT = 20

// clampPageWindow 分页窗口的**唯一**裁剪判据：limit ∈ [1, PAGE_LIMIT_MAX]（非法/缺省 →
// defaultLimit），offset 取非负整数（非法 → 0）。非整数输入一律落到缺省，不做四舍五入
// ——`limit=2.5` 这类值来自外部状态而非用户输入，猜一个方向不如回缺省。
export function clampPageWindow(input: {
  limit: number
  offset: number
  defaultLimit: number
}): { limit: number; offset: number } {
  const limit = Number.isFinite(input.limit) && Number.isInteger(input.limit)
    ? Math.min(Math.max(input.limit, 1), PAGE_LIMIT_MAX)
    : Math.min(Math.max(input.defaultLimit, 1), PAGE_LIMIT_MAX)
  const offset = Number.isFinite(input.offset) && input.offset > 0 ? Math.trunc(input.offset) : 0
  return { limit, offset }
}

// OrgListQuery 管理面组织列表的线上参数（与 openapi 的四个 query 参数同形）。
export interface OrgListQuery {
  search?: string
  status?: 'active' | 'disabled'
  limit: number
  offset: number
}

// orgListParams 工具栏态 → 线上参数。三个判据：
//   ① `search` trim 后非空才生效（服务端也 trim，但缓存键必须与「没搜过」区分开）；
//   ② `status` 空 = 全部 ⇒ **省略键**（发 `status=` 会让服务端 `status` 非空校验走空串分支；
//      openapi 的 enum 也只有 active/disabled 两个值）；
//   ③ limit/offset 走 clampPageWindow（服务端权威钳制的本地镜像）。
export function orgListParams(input: {
  search: string
  status: OrgStatusFilter
  limit: number
  offset: number
}): OrgListQuery {
  const { limit, offset } = clampPageWindow({ limit: input.limit, offset: input.offset, defaultLimit: ORG_LIMIT_DEFAULT })
  const search = input.search.trim()
  const out: OrgListQuery = { limit, offset }
  if (search !== '') out.search = search
  if (input.status !== '') out.status = input.status
  return out
}

// orgListHasFilters 空态文案的分档判据：有筛选 ⇒ 「没有匹配的组织」+ 重置按钮；
// 无筛选 ⇒ 「还没有组织」+ 创建按钮（与 users 页 `hasFilters` 同构）。
export const orgListHasFilters = (input: { search: string; status: OrgStatusFilter }): boolean =>
  input.search.trim() !== '' || input.status !== ''

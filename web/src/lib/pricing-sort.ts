// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 价格列表「发哪个排序给服务端」的唯一判据。前端**只选 sort，不重排**：
// 「精确匹配排前面」这件事在服务端一条 ORDER BY 里算完，跨页才有意义（第 2 页的精确
// 匹配不可能靠客户端提前到第 1 页）；前端若自己打分，就等于有了第二套口径。
//
// 三条规则，**顺序不可换**：
//   1. 用户点过列头（activeSort != null）⇒ 完全按列排序，带用户选的方向。
//      列头是显式意图，搜索词与匹配度都不参与。
//   2. 默认视图（未点列头）且搜索词非纯空白 ⇒ 按匹配度排序，**不带 order 键**：
//      匹配度自带方向（最优在前），服务端对该值忽略 order；把 order 一起发出去只会
//      让调用方误以为它有效。
//   3. 其余（默认视图 + 空词 / 纯空白词）⇒ 既有缺省 model asc。
//
// `'relevance'` 这个字面量**只在本文件出现**：调用方（use-pricing-list.ts）只消费本函数
// 的返回值，不得自己写排序值——判据分叉就是两套口径。
export type PricingSortOrder = 'asc' | 'desc'
export type PricingSortParams = { sort: string; order?: PricingSortOrder }

export function pricingSortParams(
  activeSort: string | null,
  order: PricingSortOrder,
  modelQuery: string,
): PricingSortParams {
  if (activeSort !== null) return { sort: activeSort, order }
  if (modelQuery.trim() !== '') return { sort: 'relevance' }
  return { sort: 'model', order: 'asc' }
}

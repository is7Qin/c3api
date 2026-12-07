// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 日志明细「缓存写」展示口径的纯逻辑——admin pages/logs.tsx 与 pages/user/logs.tsx 共用，
// 两页只保留同形 JSX（渲染分支不许复制，复制块 = 口径分叉）。
//
// 背景（spec 2026-12-07 logs-cache-write-display）：CacheCreationTokens 与
// CacheCreation1hTokens 是「合计 vs 其中」的关系，不是两笔计费。旧 tooltip 各渲染一行，
// 全 1h 的行出现两行同数字同单价（`缓存写 441 $8/M` + `缓存写 1h 441 $8/M`），
// 读起来像重复扣费。裁决：单行分组 + 子集拆分 + 一行说明。
//
// 字段语义（后端契约，前端只做展示，**不据此重算 cost——Cost 才是权威**）：
// - CacheCreationTokens = 缓存写合计（5m + 1h）
// - CacheCreation1hTokens = 其中 1h TTL 子集（历史行 0；契约 ≤ 合计，仍按钳制兜底脏值）
// - PriceCacheCreationMillis = 生效均价（混合行按 5m/1h 加权；纯 5m = 5m 价；纯 1h = 1h 价）
//   —— 审计快照，逐分量复算不出 cost
// - PriceCacheCreation1hMillis = 1h 单价快照；NULL = 价表未发布 1h 价（成本已回退 5m 价），
//   0 = 显式免费（与 NULL 语义不同，必须照常显示）

/** 缓存写合计与其中 1h 子集的展示口径（已钳制，页面直接消费）。 */
export interface CacheWriteDisplay {
  /** 缓存写合计 token（5m + 1h） */
  total: number
  /** 其中 1h TTL 子集，钳制到 [0, total] */
  oneHour: number
  /** 5m 子集 = total - oneHour */
  fiveMin: number
  /** 有 1h 分量 ⇒ 渲染子集拆分 + 提示行 */
  hasOneHour: boolean
  /** 全 1h（oneHour === total > 0） */
  isAllOneHour: boolean
  /** 混合（0 < oneHour < total） */
  isMixed: boolean
}

/**
 * 把后端两个缓存写字段收敛成一组展示判定。
 *
 * 不变量：`total <= 0` / 非有限 → `null`（无缓存写，整块不渲染，与旧实现的 0 门一致）；
 * 否则 `0 <= oneHour <= total` 恒成立（负数/NaN → 0，超出合计 → 合计）。
 */
export function cacheWriteDisplay(cc?: number | null, cc1h?: number | null): CacheWriteDisplay | null {
  const total = cc ?? 0
  // 合计为 0/负数/NaN 时没有可展示的整体，拆分与提示都无意义。
  if (!Number.isFinite(total) || total <= 0) return null
  const rawOneHour = cc1h ?? 0
  // 钳制而不是信任：历史行 / 上游脏数据可能给出负值或 > 合计；不钳制会让 5m 变负数。
  // NaN 视为 0（无法判定子集），±Infinity 由下面的比较/clamp 收进 [0, total]。
  const oneHour = Number.isNaN(rawOneHour) || rawOneHour < 0 ? 0 : Math.min(rawOneHour, total)
  return {
    total,
    oneHour,
    fiveMin: total - oneHour,
    hasOneHour: oneHour > 0,
    isAllOneHour: oneHour === total,
    isMixed: oneHour > 0 && oneHour < total,
  }
}

/** 价区片段种类：`bare` = 裸价（无标签，保持纯 5m 现状/cache-ttl 回退）；`avg` = 均价；`oneHour` = 1h 单价。 */
export type CacheWritePriceKind = 'bare' | 'avg' | 'oneHour'

/** 价区的一个片段；`millis` 是后端快照原值（每 M token 毫分），由页面用 fmtPricePerM 渲染。 */
export interface CacheWritePriceSegment {
  kind: CacheWritePriceKind
  millis: number
}

/**
 * 价区渲染口径（spec §2），返回按顺序显示的片段：
 *
 * - 无 1h：保持现状，只显示生效均价且**不带标签**（这行没有混合口径，叫「均价」反而生造概念）；
 * - 全 1h：只显示 1h 单价（此时合计均价 === 1h 单价，并列就是本单要消除的重复数字）；
 *   1h 价未发布（NULL = 已按 5m 回退）时退回裸价显示生效均价，回退由提示行解释；
 * - 混合：均价 + 1h 单价并列；各自 NULL 时只显示有值项（**0 是合法价**，只挡 null 不挡 0）。
 */
export function cacheWritePriceSegments(
  display: CacheWriteDisplay | null,
  avgMillis?: number | null,
  oneHourMillis?: number | null,
): CacheWritePriceSegment[] {
  if (!display) return []
  const avg = avgMillis ?? null
  const oneHour = oneHourMillis ?? null
  if (!display.hasOneHour) {
    return avg == null ? [] : [{ kind: 'bare', millis: avg }]
  }
  if (display.isAllOneHour) {
    if (oneHour != null) return [{ kind: 'oneHour', millis: oneHour }]
    return avg == null ? [] : [{ kind: 'bare', millis: avg }]
  }
  const segments: CacheWritePriceSegment[] = []
  if (avg != null) segments.push({ kind: 'avg', millis: avg })
  if (oneHour != null) segments.push({ kind: 'oneHour', millis: oneHour })
  return segments
}

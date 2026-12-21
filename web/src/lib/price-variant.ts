// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 价格条件变体的展示纯逻辑（自 web/src/pages/pricing.tsx 下沉，管理面与用户面
// 「模型 / 定价」页共用——避免两份条件摘要/倍率格式漂移）。i18n 复用
// `pricing.variants.*`（含 dowSun..Sat）。
//
// 另含编辑器行的 API ↔ 本地映射（pricing 页与分组价格覆盖弹窗共用的
// price-variant-editor-dialog 适配器使用），见文件末尾。
import type { TFunction } from 'i18next'
import type { components } from '@/lib/api/schema'
// 相对路径 + 显式 .ts：本文件被 `node --test src/lib/price-variant.test.ts` 直接跑（Node 的
// TS 类型剥离不认 `@/` 别名）。同款先例见 lib/routing-plan.ts 的 fmt 导入。
import { fmtMultiplier } from '../components/fmt.ts'

// 服务端条件变体行（GET /prices/variants 或 GET /groups/{id}/prices/entry 的
// Rules；PascalCase）与写面行（snake_case）。
export type PriceVariant = components['schemas']['PriceVariant']
export type PriceVariantUpsert = components['schemas']['PriceVariantUpsert']

// 星期掩码位序：bit i = 星期 i（Sun=0..Sat=6，与后端 DowMask 一致）。
export const DOW_KEYS = ['dowSun', 'dowMon', 'dowTue', 'dowWed', 'dowThu', 'dowFri', 'dowSat'] as const

// DowMask（位掩码）→ 7 元素布尔数组（Sun..Sat）；null/undefined → 全 false。
export const dowMaskToBools = (mask: number | null | undefined): boolean[] =>
  Array.from({ length: 7 }, (_, i) => mask != null && (mask & (1 << i)) !== 0)

// 7 元素布尔数组 → DowMask；全 false → undefined（无该条件）。
export const boolsToDowMask = (bools: boolean[]): number | undefined => {
  const m = bools.reduce((acc, v, i) => (v ? acc | (1 << i) : acc), 0)
  return m === 0 ? undefined : m
}

// 倍率展示：唯一实现在 fmt.ts 的 `fmtMultiplier`（`×1`/`×1.5`/`×0.04`，最多 4 位小数
// 去尾零）。这里保留旧名 `fmtMult` 只为不动本文件与 pricing 页的 20+ 处调用点——
// 它是别名，不是第二份实现；改口径请改 fmt.ts。
export const fmtMult = fmtMultiplier

// 变体条件字段（snake_case，与管理面 PriceVariantUpsert 同形；用户面
// CatalogVariant 经 adapter 归一后同用）。
export interface VariantCondition {
  service_tier?: string | null
  ctx_min?: number | null
  ctx_max?: number | null
  time_start?: string | null
  time_end?: string | null
  dow_mask?: number | null
}

// 变体效果字段（snake_case；set_cache_creation_per_m = 覆盖**缓存写**价）。
export interface VariantEffect {
  multiplier?: number | null
  set_input_per_m?: number | null
  set_output_per_m?: number | null
  set_cache_read_per_m?: number | null
  set_cache_creation_per_m?: number | null
  set_price_per_call?: number | null
  set_img_in_tok_per_m?: number | null
  set_img_out_tok_per_m?: number | null
  set_price_per_image?: number | null
}

// 条件摘要（tier · ctx 区间 · 时间窗 · 星期名，` · ` 分隔）；无条件 → '—'。
// 星期名经 t 解析（pricing.variants.dowSun..Sat），与部署语言一致。
export function condSummary(t: TFunction, r: VariantCondition): string {
  const parts: string[] = []
  if (r.service_tier) parts.push(r.service_tier)
  if (r.ctx_min != null || r.ctx_max != null) {
    if (r.ctx_min != null && r.ctx_max != null) parts.push(`[${r.ctx_min}, ${r.ctx_max})`)
    else if (r.ctx_min != null) parts.push(`≥${r.ctx_min}`)
    else parts.push(`<${r.ctx_max}`)
  }
  if (r.time_start || r.time_end) {
    if (r.time_start && r.time_end) parts.push(`${r.time_start}–${r.time_end}`)
    else {
      const single = r.time_start ?? r.time_end
      if (single) parts.push(single)
    }
  }
  if (r.dow_mask != null) {
    const bools = dowMaskToBools(r.dow_mask)
    const labels = bools.flatMap((v, i) => (v ? [t(`pricing.variants.${DOW_KEYS[i]}`)] : []))
    if (labels.length) parts.push(labels.join(','))
  }
  return parts.length ? parts.join(' · ') : '—'
}

// 效果摘要（倍率 · set_* 覆盖价），` · ` 分隔；无效果 → '—'。覆盖价挂正确列
// （set_cache_creation_per_m → cacheWrite）。
export function effectSummary(r: VariantEffect): string {
  const parts: string[] = []
  if (r.multiplier != null) parts.push(fmtMult(r.multiplier))
  if (r.set_input_per_m != null) parts.push(`in $${r.set_input_per_m}/M`)
  if (r.set_output_per_m != null) parts.push(`out $${r.set_output_per_m}/M`)
  if (r.set_cache_read_per_m != null) parts.push(`cacheRead $${r.set_cache_read_per_m}/M`)
  if (r.set_cache_creation_per_m != null) parts.push(`cacheWrite $${r.set_cache_creation_per_m}/M`)
  if (r.set_price_per_call != null) parts.push(`call $${r.set_price_per_call}`)
  if (r.set_img_in_tok_per_m != null) parts.push(`imgIn $${r.set_img_in_tok_per_m}/M`)
  if (r.set_img_out_tok_per_m != null) parts.push(`imgOut $${r.set_img_out_tok_per_m}/M`)
  if (r.set_price_per_image != null) parts.push(`perImg $${r.set_price_per_image}`)
  return parts.length ? parts.join(' · ') : '—'
}

// ── 编辑器行映射（服务端 PascalCase ↔ 写面 snake_case） ──

// variantRowFromAPI 服务端条件变体 → 编辑器行：null → undefined（编辑器用
// 「缺席」表达无条件/无效果，写面 undefined 即省略键）。
export function variantRowFromAPI(v: PriceVariant): PriceVariantUpsert {
  return {
    seq: v.Seq,
    service_tier: v.ServiceTier ?? undefined,
    ctx_min: v.CtxMin ?? undefined,
    ctx_max: v.CtxMax ?? undefined,
    time_start: v.TimeStart ?? undefined,
    time_end: v.TimeEnd ?? undefined,
    dow_mask: v.DowMask ?? undefined,
    multiplier: v.multiplier ?? undefined,
    set_input_per_m: v.SetInputPerM ?? undefined,
    set_output_per_m: v.SetOutputPerM ?? undefined,
    set_cache_read_per_m: v.SetCacheReadPerM ?? undefined,
    set_cache_creation_per_m: v.SetCacheCreationPerM ?? undefined,
    set_price_per_call: v.SetPricePerCall ?? undefined,
    set_img_in_tok_per_m: v.SetImgInTokPerM ?? undefined,
    set_img_out_tok_per_m: v.SetImgOutTokPerM ?? undefined,
    set_price_per_image: v.SetPricePerImage ?? undefined,
  }
}

const finiteOrUndef = (v: number | null | undefined): number | undefined =>
  typeof v === 'number' && Number.isFinite(v) ? v : undefined

// upsertFromRow 编辑器行 → 写面行（保存前统一归一）：空串/非有限数字/空条件一律
// 省略键（服务端把缺席视为无条件/无该效果），只保留编辑器实际填写的值。
export function upsertFromRow(row: PriceVariantUpsert): PriceVariantUpsert {
  const out: PriceVariantUpsert = {}
  out.seq = finiteOrUndef(row.seq) ?? 0
  if (typeof row.service_tier === 'string' && row.service_tier !== '') out.service_tier = row.service_tier
  const ctxMin = finiteOrUndef(row.ctx_min)
  if (ctxMin != null) out.ctx_min = ctxMin
  const ctxMax = finiteOrUndef(row.ctx_max)
  if (ctxMax != null) out.ctx_max = ctxMax
  if (typeof row.time_start === 'string' && row.time_start !== '') out.time_start = row.time_start
  if (typeof row.time_end === 'string' && row.time_end !== '') out.time_end = row.time_end
  const dow = finiteOrUndef(row.dow_mask)
  if (dow != null && dow !== 0) out.dow_mask = dow
  const mult = finiteOrUndef(row.multiplier)
  if (mult != null) out.multiplier = mult
  const sets = [
    'set_input_per_m',
    'set_output_per_m',
    'set_cache_read_per_m',
    'set_cache_creation_per_m',
    'set_price_per_call',
    'set_img_in_tok_per_m',
    'set_img_out_tok_per_m',
    'set_price_per_image',
  ] as const
  for (const key of sets) {
    const v = finiteOrUndef(row[key])
    if (v != null) out[key] = v
  }
  return out
}

// isUnconditionalRow 编辑器行是否「条件全空」（= 无条件规则/通配）。与后端
// domain.IsUnconditionalRule 同一条件字段清单（6 条件字段全空）。
export function isUnconditionalRow(r: VariantCondition): boolean {
  return (
    (r.service_tier ?? '') === '' &&
    r.ctx_min == null &&
    r.ctx_max == null &&
    (r.time_start ?? '') === '' &&
    (r.time_end ?? '') === '' &&
    r.dow_mask == null
  )
}

// pinUnconditionalLast 自立价覆盖（全局基底缺失）的保存前归一：把唯一那条无条件
// 规则自动排为**最后一条 seq**（spec §9.2「自动把它排为最后一条 seq」）——已是最
// 后一条则保持原 seq，否则改为「其余规则最大 seq + 1」。非「恰一条无条件规则」的
// 输入原样返回（由调用方校验报错，不静默改数据）。
export function pinUnconditionalLast(rows: PriceVariantUpsert[]): PriceVariantUpsert[] {
  const out = rows.map(r => ({ ...r }))
  const uncond = out.filter(r => isUnconditionalRow(r))
  if (uncond.length !== 1) return out
  const u = uncond[0]
  const maxOther = out.reduce((m, r) => (r === u ? m : Math.max(m, Number(r.seq) || 0)), 0)
  const current = Number(u.seq) || 0
  if (current <= maxOther) u.seq = maxOther + 1
  return out.sort((a, b) => (Number(a.seq) || 0) - (Number(b.seq) || 0))
}

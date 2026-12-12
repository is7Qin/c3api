// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 成员额度进度条的**纯逻辑**（P5：spec §9.3 + 用户裁决 E）。
//
// 从页面组件抽出来（本仓页面级测试不是习惯；纯逻辑放 src/lib/*.test.ts 才进 CI）：
// 三态判定、百分比、剩余额都是一次性可穷举的纯函数，穷举用例在
// org-budget.test.ts。页面只消费这里的结果渲染，不自己再算一遍。
//
// 语义（K8 两态，改前先读 spec §8）：
//   - `limit <= 0` ⇒ 不限（`unlimited`；进度条没有意义，显示 "unlimited" i18n）；
//   - `0 < used < limit` ⇒ 正常（百分比 = used/limit，clamp 到 0..100）；
//   - `used >= limit` ⇒ 超额（百分比仍是 100；UI 用危险色 + 超额文案）。
// 金额一律毫分（int64 在 JS 里安全区间足够：本仓金额上限 1e12 毫分 < 2^53）。
// **不泄露 org id**：本模块只处理额度数字。

export type OrgBudgetState = 'unlimited' | 'normal' | 'over'

export interface OrgBudget {
  limitMillis: number
  usedMillis: number
}

// orgBudgetState 三态判定（limit==0 是不限，不是「0 额度」）。
export function orgBudgetState(b: OrgBudget): OrgBudgetState {
  if (!(b.limitMillis > 0)) return 'unlimited'
  if (b.usedMillis >= b.limitMillis) return 'over'
  return 'normal'
}

// orgBudgetPercent 进度条 value（0..100）。不限 ⇒ null（进度条不应渲染百分比）。
export function orgBudgetPercent(b: OrgBudget): number | null {
  if (orgBudgetState(b) === 'unlimited') return null
  const pct = (b.usedMillis / b.limitMillis) * 100
  if (!Number.isFinite(pct)) return 100
  return Math.min(100, Math.max(0, pct))
}

// orgBudgetRemaining 剩余额度（毫分；不限 ⇒ null）。超额 ⇒ 0（不出现负数剩余）。
export function orgBudgetRemaining(b: OrgBudget): number | null {
  if (orgBudgetState(b) === 'unlimited') return null
  return Math.max(0, b.limitMillis - b.usedMillis)
}

// orgBudgetOverspent 超额量（毫分；未超额/不限 ⇒ 0）。页面用它显示「已超 X」。
export function orgBudgetOverspent(b: OrgBudget): number {
  if (orgBudgetState(b) !== 'over') return 0
  return b.usedMillis - b.limitMillis
}

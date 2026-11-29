// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// probe-rule-grid.ts —— 探测规则状态格的**纯投影**（无 React、无网络）。
//
// 为什么单独成模块：格子的颜色判定是本页唯一有语义的地方，也是唯一值得被测试
// 钉住的地方。放进组件里就只能测组件，而这里要钉的是「哪种 fail 亮红灯」这条
// 口径——它与后端 domain.Judge 的计数规则必须一致，否则前端会自己发明第二套阈值。
//
// 三条口径（来自 spec §2.2c / §6）：
//
//	pass                              → 绿（健康）
//	fail + reason == ""               → **红**（模型答了但答错；唯一驱动降智）
//	fail + reason == 'preview truncated' → 灰（我们主动丢数据，不是账号的错）
//	fail + reason != ""（其余）        → 琥珀（凭据/限流/超时：模型质量未知）
//
// 关键点：**红灯只看 degraded**，不自己比较计数。degraded 由后端派生（阈值 3 是
// 代码常量），前端复制这个数字就是在制造第二真值源。

import type { components } from '@/lib/api/schema'

export type ProbeRuleState = components['schemas']['ProbeRuleState']
export type ProbeRule = components['schemas']['ProbeRule']

/** 状态格的视觉档位（与 i18n 的 probeRules.grid.* 一一对应）。 */
export type CellTone = 'pass' | 'answer-fail' | 'truncated' | 'no-answer'

/** reason 里表示「我们主动截断了 preview」的固定文案（与后端 domain 同值）。 */
export const REASON_PREVIEW_TRUNCATED = 'preview truncated'

/**
 * cellTone 决定一个格子该显示成哪一档。
 *
 * 判据顺序是**契约**：degraded 优先（它是后端派生的降智标记），其次是 reason 的
 * 三类分歧。把 degraded 放后面会让「连续答错 3 次」看起来和「答错 1 次」一样。
 */
export function cellTone(state: Pick<ProbeRuleState, 'outcome' | 'reason' | 'degraded'>): CellTone {
  if (state.outcome === 'pass') return 'pass'
  // outcome === 'fail'
  if (state.degraded) return 'answer-fail'
  const reason = state.reason ?? ''
  if (reason === '') return 'answer-fail'
  if (reason === REASON_PREVIEW_TRUNCATED) return 'truncated'
  return 'no-answer'
}

/** cellTone 对应的 CSS 类（Tailwind；红色档带边框以强调「需要人处理」）。 */
export function cellToneClass(tone: CellTone): string {
  switch (tone) {
    case 'pass':
      return 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400 border border-emerald-500/30'
    case 'answer-fail':
      return 'bg-rose-500/20 text-rose-700 dark:text-rose-400 border-2 border-rose-500 font-medium'
    case 'truncated':
      return 'bg-muted text-muted-foreground border border-border'
    case 'no-answer':
      return 'bg-amber-500/15 text-amber-700 dark:text-amber-400 border border-amber-500/30'
  }
}

/** cellTone 的 i18n key 后缀（probeRules.grid.<tone>）。 */
export function cellToneLabelKey(tone: CellTone): string {
  switch (tone) {
    case 'pass':
      return 'grid.pass'
    case 'answer-fail':
      return 'grid.answerFail'
    case 'truncated':
      return 'grid.truncated'
    case 'no-answer':
      return 'grid.noAnswer'
  }
}

/**
 * countDegraded 统计降智格数量（页头摘要）。
 *
 * 只看 degraded 布尔，不看 outcome/计数——理由同上。
 */
export function countDegraded(states: readonly Pick<ProbeRuleState, 'degraded'>[]): number {
  let n = 0
  for (const s of states) {
    if (s.degraded) n++
  }
  return n
}

/**
 * truncationShare 是「preview 被截断」的占比（0..1）。
 *
 * 它是**规则健康度**指标，不是账号健康度：占比持续偏高说明该规则的 prompt 让模型
 * 输出过长，运维应改 prompt 而不是怀疑账号（spec §6 的明确口径）。
 */
export function truncationShare(states: readonly Pick<ProbeRuleState, 'reason'>[]): number {
  if (states.length === 0) return 0
  let n = 0
  for (const s of states) {
    if (s.reason === REASON_PREVIEW_TRUNCATED) n++
  }
  return n / states.length
}

/**
 * groupStatesByAccount 把扁平的状态格按账号聚成「一行一个账号」的矩阵行。
 *
 * 行内按 ruleId 排序，保证同一账号在不同刷新之间列序稳定（否则颜色会跳）。
 */
export function groupStatesByAccount(states: readonly ProbeRuleState[]): Map<number, ProbeRuleState[]> {
  const out = new Map<number, ProbeRuleState[]>()
  for (const s of states) {
    const bucket = out.get(s.account_id)
    if (bucket) {
      bucket.push(s)
    } else {
      out.set(s.account_id, [s])
    }
  }
  for (const bucket of out.values()) {
    bucket.sort((a, b) => a.rule_id - b.rule_id)
  }
  return out
}

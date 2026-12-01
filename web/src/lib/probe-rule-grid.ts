// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// probe-rule-grid.ts —— 探测规则状态格的**纯投影**（无 React、无网络）。
//
// 为什么单独成模块：格子的颜色判定是本页唯一有语义的地方，也是唯一值得被测试
// 钉住的地方。放进组件里就只能测组件，而这里要钉的是「哪种失败亮红灯」这条
// 口径——它与后端 domain.Observe 的计数规则必须一致，否则前端会自己发明第二套阈值。
//
// 判据只看**观测事实**（spec probe-facts-only §4.3）：契约里已经没有 `outcome`/
// `reason` 这两个写入期结论列，格子的颜色由 `assertion_status` + `preview_truncated`
// 表达，`degraded` 是后端按「该行所属规则的阈值」派生的旁注：
//
//	assertion_status == true                              → 绿（健康）
//	degraded == true（且非 pass）                          → **红**（服务端派生的降智标记）
//	preview_truncated == true                             → 灰（我们主动丢数据，不是账号的错）
//	assertion_status == false                             → **红**（模型答了但答错；唯一驱动降智）
//	assertion_status == unknown（未截断）                  → 琥珀（凭据/限流/超时：模型质量未知）
//
// 关键点：**红灯的「降智」只看 degraded**，不自己比较计数。阈值随规则配置（同一账号
// 在两条 answer 规则下可以有两个结论），前端复制这个数字就是在制造第二真值源。
//
// 与已退役的 outcome/reason 的口径差异，逐条写清（**不要**再说「逐格等价」——那句
// 自述是错的，P6 评审 B-2 已纠正）：
//
//	(a) **有意变更（否证该红）**：`assertion_status == 'false'` 且 `error_class != ""`
//	    的格子——即 `kind=reachability` 规则的确定性失败（断言就是可用性，所以两个事实列
//	    都是 false，而 error_class 装的是凭据/端点事实）——在 0008..0010 的旧判据里是
//	    **琥珀**：旧 reason 是「error_class 优先」，把可用性面上的确定性否证折进了
//	    「模型质量未知」那一档。现在它是**红**（`answer-fail`）。这是有意变更，不是等价
//	    改写：确定性失败是可处理的账号/端点事实，不该与「这次没测出来」共享琥珀档。
//	    行为断言见 `probe-rule-grid.test.ts`（「reachability 的确定性失败由琥珀变红」）。
//
//	(b) **记录项（现实现不可达）**：旧注释曾申报「既截断又带 error_class」的格子由琥珀
//	    变灰。这一形态**不可达**：`OutputPreview` 只在成功路径赋值、`ErrorClass` 只在
//	    `!res.Success` 时写（`domain.Observe`），两者互斥；而且截断让 assertion 变
//	    unknown，截断格本来就走灰档。留着这句只会让后来者以为存在一条已验证的迁移语义。

import type { components } from '@/lib/api/schema'

export type ProbeRuleState = components['schemas']['ProbeRuleState']
export type ProbeRule = components['schemas']['ProbeRule']

/** 状态格的视觉档位（与 i18n 的 probeRules.grid.* 一一对应）。 */
export type CellTone = 'pass' | 'answer-fail' | 'truncated' | 'no-answer'

/**
 * cellTone 决定一个格子该显示成哪一档。
 *
 * 判据顺序是**契约**：pass 先判（健康格不会因为任何残留标记变色），其次 degraded
 * （后端派生的降智标记，在任何非 pass 的分歧里都必须保持红灯），再按事实分流。
 * 把 degraded 放后面会让「连续答错到阈值」看起来和「答错 1 次」一样。
 *
 * 依赖的字段只有三个：`assertion_status`（这次断言成不成立）、`preview_truncated`
 * （答案是否可能被我们截掉）、`degraded`（后端派生，不落库）。
 */
export function cellTone(
  state: Pick<ProbeRuleState, 'assertion_status' | 'preview_truncated' | 'degraded'>,
): CellTone {
  if (state.assertion_status === 'true') return 'pass'
  if (state.degraded) return 'answer-fail'
  if (state.preview_truncated) return 'truncated'
  if (state.assertion_status === 'false') return 'answer-fail'
  // assertion_status === 'unknown' 且没有截断：没拿到答案（凭据/限流/超时），
  // 模型质量未知——不是答错。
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
 * 只看 degraded 布尔，不看计数——理由同上（阈值随规则配置，前端不复制它）。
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
 * 分子 = `preview_truncated` 为真的格子数；分母 = **本次载入的全部格子**（含
 * `probed_at` 为空的历史行）。定义写进 i18n 的 `probeRules.summary.truncatedHint`：
 * 它是**规则健康度**指标，不是账号健康度——占比持续偏高说明该规则的 prompt 让模型
 * 输出过长，运维应改 prompt 而不是怀疑账号（spec §6 的明确口径）。
 */
export function truncationShare(states: readonly Pick<ProbeRuleState, 'preview_truncated'>[]): number {
  if (states.length === 0) return 0
  let n = 0
  for (const s of states) {
    if (s.preview_truncated) n++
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

// ============================================================================
// 选择器三维 / 观测事实 / 条件投影的**纯投影**（spec probe-conditions §4.2–§4.3）
// ============================================================================
//
// 这一节的口径都来自契约，前端只做**形状投影**，不做第二套判据：
//
//   ① 选择器三维（groups/templates/accounts）：维度内 OR、维度间 AND、三维皆空 =
//      「该 owner 名下全部账号」。空维度在 wire 上是**省略键**（不是 null）——
//      `{"groups":null}` 会被 DB 的 shape CHECK 判 false，落库是 500 而不是 400。
//   ② `unmatched` = 「该 id 在本维度内命中 0 个账号」（与三维合取结果无关）。它是
//      选择器**真的探不到**的引用，UI 必须显眼——fail-closed 语义下这些引用不会
//      退化成「全部账号」（spec §5.1/U2），静默不显示等于把「规则实际少探了」藏起来。
//   ③ 事实列（availability/assertion/latency/status_code/error_class/preview_truncated/
//      probed_at）是条件投影的**唯一输入**；0011_probe_legacy_contract 之后契约里
//      **没有** `outcome`/`reason` 镜像列。`degraded` 仍是服务端派生值（按该行所属
//      规则的 `degraded_threshold` 算，从不落库）：前端读它，但绝不自己算。

export type ProbeTargets = components['schemas']['ProbeTargets']
export type ProbeTargetSummary = components['schemas']['ProbeTargetSummary']
export type ProbeRuleFormat = components['schemas']['ProbeRuleFormat']
export type ProbeRuleKind = components['schemas']['ProbeRuleKind']
export type ProbeConditionStatus = components['schemas']['ProbeConditionStatus']
export type AccountCondition = components['schemas']['AccountCondition']

/** 三维键序 = 契约 `ProbeTargets` 的键序（渲染/拼装共用，避免各处自排）。 */
export const TARGET_DIMENSIONS = ['groups', 'templates', 'accounts'] as const
export type TargetDimension = (typeof TARGET_DIMENSIONS)[number]

/**
 * 规则面允许的四种**文本**格式。
 *
 * `openai-images` / `openai-search` 刻意不在表里：它们不进规则面（spec §2 非目标、
 * §11 U7）。这不是「还没加」——图片/搜索目标没有可断言的 output_preview 语义。
 */
export const PROBE_RULE_FORMATS = [
  'openai-chat',
  'openai-responses',
  'openai-responses-ws',
  'anthropic',
] as const

/** 断言形态（kind）三值：answer / reachability / latency。 */
export const PROBE_RULE_KINDS = ['answer', 'reachability', 'latency'] as const

/** 三维 → i18n key（`t()` 的 key 是字面量联合，不能拼接）。 */
export const TARGET_DIMENSION_LABEL_KEY = {
  groups: 'probeRules.targets.groups',
  templates: 'probeRules.targets.templates',
  accounts: 'probeRules.targets.accounts',
} as const

/** 三态 → i18n key（`true`/`false`/`unknown`；`false` 是确定性否证，`unknown` 是没测出来）。 */
export const CONDITION_STATUS_LABEL_KEY = {
  true: 'probeConditions.status.true',
  false: 'probeConditions.status.false',
  unknown: 'probeConditions.status.unknown',
} as const

/** condition type → i18n key（词表唯一来源是 domain.ProbeConditionType*）。 */
export const CONDITION_TYPE_LABEL_KEY = {
  'probe.availability': 'probeConditions.type.availability',
  'probe.assertion': 'probeConditions.type.assertion',
} as const

/** attached-age 单位 → i18n key（`t(key, { count })`）。 */
export const RELATIVE_AGE_LABEL_KEY = {
  now: 'common.relative.now',
  minutes: 'common.relative.minutes',
  hours: 'common.relative.hours',
  days: 'common.relative.days',
} as const

/** 派生 label 里表示「降智」的那一条（`probe.quality=degraded`；阈值只在后端）。 */
export const PROBE_LABEL_QUALITY = 'probe.quality'
export const PROBE_LABEL_DEGRADED = 'degraded'

/** id 规范化：只留正整数、去重、升序（与后端 `domain.CanonicalTargets` 同形）。 */
function canonicalIDs(ids: readonly number[]): number[] {
  const seen = new Set<number>()
  for (const id of ids) {
    if (!Number.isInteger(id) || id <= 0) continue
    seen.add(id)
  }
  return [...seen].sort((a, b) => a - b)
}

/**
 * normalizeTargets 把可能缺维度的选择器展开成三维数组（缺省/null → 空数组）。
 *
 * 只做形状归一：不解析、不校验引用存活（存活是后端 `unmatched` 的事，前端拿不到
 * 「他人的/已软删的」分组，自行推断就是第二份真相）。
 */
export function normalizeTargets(targets?: ProbeTargets | null): Record<TargetDimension, number[]> {
  const out: Record<TargetDimension, number[]> = { groups: [], templates: [], accounts: [] }
  if (!targets) return out
  for (const dim of TARGET_DIMENSIONS) {
    const raw = targets[dim]
    if (Array.isArray(raw)) out[dim] = canonicalIDs(raw)
  }
  return out
}

/**
 * targetsToBody 生成写面的 `targets`：**空维度省略键**，非空维度去重升序。
 *
 * 规范形是契约硬要求（spec §5.1）：`{"groups":null}` 会被 DB 的
 * `probe_rules_targets_shape_chk` 判 false ⇒ 500。空的表达只有「键缺席」一种。
 */
export function targetsToBody(targets?: ProbeTargets | null): ProbeTargets {
  const norm = normalizeTargets(targets)
  const body: ProbeTargets = {}
  for (const dim of TARGET_DIMENSIONS) {
    if (norm[dim].length > 0) body[dim] = norm[dim]
  }
  return body
}

/**
 * targetsAreEmpty = 三维皆空 = 「该 owner 名下全部账号」。
 *
 * 这个语义必须由 UI **显式说明**：空选择器探的是全部账号，不是「什么都不探」。
 * 反过来，`targets_corrupt` 的行也返回 `targets: {}`，所以「空」必须先判
 * `targets_corrupt`，否则脏值会显示成「全部账号」（fail-open 的展示版）。
 */
export function targetsAreEmpty(targets?: ProbeTargets | null): boolean {
  const norm = normalizeTargets(targets)
  return TARGET_DIMENSIONS.every((dim) => norm[dim].length === 0)
}

/** 某维度里**命中 ≥1 个账号**的引用 id（读面摘要；缺失按空处理）。 */
export function matchedRefs(
  summary: ProbeTargetSummary | null | undefined,
  dim: TargetDimension,
): number[] {
  const list = summary?.[dim]
  return Array.isArray(list) ? list : []
}

/** 某维度里**命中 0 个账号**的引用 id（读面摘要；缺失按空处理）。 */
export function unmatchedRefs(
  summary: ProbeTargetSummary | null | undefined,
  dim: TargetDimension,
): number[] {
  const list = summary?.unmatched?.[dim]
  return Array.isArray(list) ? list : []
}

/** 三维 unmatched 的合计条数（列表行「是否有警示」的判据）。 */
export function unmatchedTotal(summary: ProbeTargetSummary | null | undefined): number {
  let n = 0
  for (const dim of TARGET_DIMENSIONS) n += unmatchedRefs(summary, dim).length
  return n
}

/**
 * latencyBudgetRequired = `kind=latency` 时 budget 必填且 ≥1；其余 kind 必须为 0。
 *
 * 后端 DB CHECK 是**双向等价**（`(kind='latency') = (latency_budget_ms > 0)`），
 * 所以「其余 kind 禁填」不是 UI 洁癖——发一个非零 budget 就是 400。
 */
export function latencyBudgetRequired(kind: ProbeRuleKind): boolean {
  return kind === 'latency'
}

/** `expect_regex` 只在 `kind=answer` 时有意义；其余 kind 后端直接 400。 */
export function expectRegexAllowed(kind: ProbeRuleKind): boolean {
  return kind === 'answer'
}

// 降智阈值的契约边界（0010 的双向 CHECK + `domain.ProbeDefaultDegradedThreshold` /
// `domain.ProbeMaxDegradedThreshold` 同值）。这三个数字只用于**表单**：真正的判定
// 永远在服务端（`degraded` 是派生值），前端不许拿它们跟计数比较。
export const DEFAULT_DEGRADED_THRESHOLD = 3
export const MIN_DEGRADED_THRESHOLD = 1
export const MAX_DEGRADED_THRESHOLD = 100

/**
 * degradedThresholdRequired = 只有 `kind=answer` 的规则有阈值；其余 kind 必须提交 0。
 *
 * 与 `latencyBudgetRequired` 同款三态交互：非 answer 形态输入框禁用、写面恒发 0。
 * DB CHECK 是双向等价（answer 1..100、其余必须 0），发一个非零值就是 400。
 */
export function degradedThresholdRequired(kind: ProbeRuleKind): boolean {
  return kind === 'answer'
}

/**
 * degradedThresholdInvalid = answer 形态下输入不是 1..100 的整数。
 *
 * 判据只镜像后端的**值域**（1..100）；「非 answer 必须为 0」由 `degradedThresholdRequired`
 * 表达——那时输入框已禁用、写面恒发 0，不存在可校验的输入。空串算非法：留空保存会
 * 让「我配了阈值」变成静默缺省，比拦住用户更糟。
 */
export function degradedThresholdInvalid(kind: ProbeRuleKind, raw: string): boolean {
  if (!degradedThresholdRequired(kind)) return false
  const text = raw.trim()
  if (!/^\d+$/.test(text)) return true
  const n = Number.parseInt(text, 10)
  return n < MIN_DEGRADED_THRESHOLD || n > MAX_DEGRADED_THRESHOLD
}

export type RelativeAgeUnit = 'now' | 'minutes' | 'hours' | 'days'
export interface RelativeAge {
  unit: RelativeAgeUnit
  count: number
}

/**
 * relativeAge 把时间戳压成「多久以前」的分档（渲染交给 i18n）。
 *
 * 空/非法 → null（调用方自己决定措辞：`probed_at` 的 null 语义是「从未真探过」，
 * 与「解析不出来」不是同一件事，因此不在这里合并成一个字符串）。
 * 未来时刻（时钟偏差）按 `now` 档，不显示「-3 分钟前」。
 */
export function relativeAge(iso: string | null | undefined, nowMs: number = Date.now()): RelativeAge | null {
  if (!iso) return null
  const at = Date.parse(iso)
  if (Number.isNaN(at)) return null
  const diff = nowMs - at
  if (diff < 60_000) return { unit: 'now', count: 0 }
  if (diff < 3_600_000) return { unit: 'minutes', count: Math.floor(diff / 60_000) }
  if (diff < 86_400_000) return { unit: 'hours', count: Math.floor(diff / 3_600_000) }
  return { unit: 'days', count: Math.floor(diff / 86_400_000) }
}

/** 三态 → CSS 类（绿 = 成立、红 = 确定性否证、琥珀 = 没测出来）。 */
export function conditionStatusClass(status: ProbeConditionStatus): string {
  switch (status) {
    case 'true':
      return 'rounded bg-emerald-500/15 px-1.5 py-0.5 text-emerald-700 dark:text-emerald-400'
    case 'false':
      return 'rounded bg-rose-500/20 px-1.5 py-0.5 text-rose-700 dark:text-rose-400'
    case 'unknown':
      return 'rounded bg-amber-500/15 px-1.5 py-0.5 text-amber-700 dark:text-amber-400'
  }
}

export interface ConditionLabel {
  key: string
  value: string
  /** `probe.quality=degraded`：唯一的警示 label，用警示色渲染。 */
  degraded: boolean
}

/**
 * labelEntries 把 `labels` 展开成可渲染列表（键序稳定，便于跨刷新比较）。
 *
 * 词表是开集：未知 label 原样 `key=value` 展示而不是丢掉——丢掉等于让后端新增的
 * 派生标签在 UI 上静默消失。
 */
export function labelEntries(labels?: Record<string, string> | null): ConditionLabel[] {
  if (!labels) return []
  return Object.keys(labels)
    .sort()
    .map((key) => ({
      key,
      value: labels[key],
      degraded: key === PROBE_LABEL_QUALITY && labels[key] === PROBE_LABEL_DEGRADED,
    }))
}

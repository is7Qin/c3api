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
// 表达，`labels` 是服务端按「该行所属规则**声明的** label」派生的旁注：
//
//	assertion_status == true                              → 绿（健康）
//	labels[probe.quality] == degraded（且非 pass）          → **红**（服务端派生的降智标记）
//	preview_truncated == true                             → 灰（我们主动丢数据，不是账号的错）
//	assertion_status == false                             → **红**（模型答了但答错；唯一驱动降智）
//	assertion_status == unknown（未截断）                  → 琥珀（凭据/限流/超时：模型质量未知）
//
// 关键点：**红灯的「降智」只看种子 label**（`probe.quality=degraded`），不自己比较计数。
// 阈值随规则声明（同一账号在两条 answer 规则下可以有两个结论），前端复制这个数字就是
// 在制造第二真值源。判据的读法与徽标渲染**同源**：`cellTone` 与 `labelEntries` 都只认
// `PROBE_LABEL_QUALITY` / `PROBE_LABEL_DEGRADED` 这一对常量，页面不再有影子字段。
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
 * 判据顺序是**契约**：pass 先判（健康格不会因为任何残留标记变色），其次种子 label
 * （`probe.quality=degraded`，服务端按该行所属规则**声明的** label 派生，在任何非 pass
 * 的分歧里都必须保持红灯），再按事实分流。把种子 label 放后面会让「连续答错到阈值」
 * 看起来和「答错 1 次」一样。
 *
 * 依赖的字段只有三个：`assertion_status`（这次断言成不成立）、`preview_truncated`
 * （答案是否可能被我们截掉）、`labels`（服务端派生，不落库）。**第二个字段在 0012 之后
 * 是 `labels` 而不是已删除的 `degraded` 布尔**——`cellTone` 与 `labelEntries()` 必须
 * 同源同判据（都走 `PROBE_LABEL_QUALITY`/`PROBE_LABEL_DEGRADED`），否则徽标说降智、
 * 色调说健康。
 */
export function cellTone(
  state: Pick<ProbeRuleState, 'assertion_status' | 'preview_truncated' | 'labels'>,
): CellTone {
  if (state.assertion_status === 'true') return 'pass'
  const labels = state.labels
  if (labels && labels[PROBE_LABEL_QUALITY] === PROBE_LABEL_DEGRADED) return 'answer-fail'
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
 * countLabel 统计「命中某个 label」的格子数（页头摘要）。
 *
 * 泛化自上一单的 `countDegraded`：**不再认识 degraded 这个字面量**，计数口径 = 「该行
 * 的派生 labels 里 `key === value`」。页面仍然只展示种子 label 的计数（产品口径不变），
 * 但走的是同一个通用函数——将来有别的 label 要计数，不需要再改这个文件。
 *
 * 只看派生 labels 的取值，不看任何计数——理由同上（阈值随规则声明，前端不复制它）。
 */
export function countLabel(
  states: readonly Pick<ProbeRuleState, 'labels'>[],
  key: string,
  value: string,
): number {
  let n = 0
  for (const s of states) {
    if (s.labels && s.labels[key] === value) n++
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
//      **没有** `outcome`/`reason` 镜像列。`labels` 是服务端派生值（按该行所属规则
//      **声明的** label 与这一行的事实现算，从不落库）：前端读它，但绝不自己算。
//   ④ 选择器是「**搜索即添加**」：候选来自服务端 `name=` 模糊搜索（`limit: 20`），
//      已选项以 chips 展示。名字回显走 `id → name` 缓存，命中不了就回退 `#id`——**不写**
//      「已删除/不存在」：`target_summary` 明确不区分「不存在/属于他人/已软删」，前端
//      自行断言成因就是第二份真相。这个模块里的选择器纯函数只做形状投影（解析裸 id、
//      合并去重、精确优先排序、`#id` 回退），不发请求、不认识 i18n。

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

// ============================================================================
// label 面：**规则声明的数据**（spec probe-labels-picker §4.2 / §4.5）
// ============================================================================
//
// label 从上一单的「硬编码单个 probe.quality=degraded + 专用阈值列」变成**每条规则
// 声明的数据**：`key → { value, when }`，`when` 是 1..3 条封闭事实的 AND。
//
// 这一节只做**表单装配**（增删改一行 → 校验 → 序列化成 `ProbeRuleInput['labels']`
// → 从读面回填）。三条纪律：
//
//   ① 判定永远在服务端（`domain.ProbeLabels.Match` + `domain.ParseLabels`）。这里不
//      比较任何计数、不算任何 label 是否成立——那是第二真值源。
//   ② 事实词表是**封闭的**（§4.2 表格三条），所以前端可以写死三项；但 label 的
//      key/value 是**开集**，前端只做文法引导（与服务端同名正则），不当白名单。
//   ③ `min_consecutive_answer_failures` 在非 answer kind 下**合法但永不命中**（判据带
//      `kind='answer'` 前置项，服务端不禁止）。UI 只把它置灰并提示——**仅 UI 引导**，
//      不禁用保存，也不悄悄删掉用户的行。

export type ProbeLabels = components['schemas']['ProbeLabels']
export type ProbeLabelSpec = components['schemas']['ProbeLabelSpec']
export type ProbeLabelWhen = components['schemas']['ProbeLabelWhen']
export type ProbeLabelsView = components['schemas']['ProbeLabelsView']

/** 判据事实词表（§4.2 表格三条，封闭；顺序即下拉顺序）。 */
export const PROBE_LABEL_FACTS = [
  'min_consecutive_failures',
  'min_consecutive_answer_failures',
  'min_latency_ms',
] as const
export type ProbeLabelFact = (typeof PROBE_LABEL_FACTS)[number]

/** 事实 → i18n key（`t()` 的 key 是字面量联合，不能拼接）。 */
export const PROBE_LABEL_FACT_LABEL_KEY = {
  min_consecutive_failures: 'probeRules.labels.factFailures',
  min_consecutive_answer_failures: 'probeRules.labels.factAnswerFailures',
  min_latency_ms: 'probeRules.labels.factLatency',
} as const satisfies Record<ProbeLabelFact, string>

/** 事实 → 一句语义说明（下拉项的第二行；口径直接抄 §4.2 的判据列）。 */
export const PROBE_LABEL_FACT_HINT_KEY = {
  min_consecutive_failures: 'probeRules.labels.factFailuresHint',
  min_consecutive_answer_failures: 'probeRules.labels.factAnswerFailuresHint',
  min_latency_ms: 'probeRules.labels.factLatencyHint',
} as const satisfies Record<ProbeLabelFact, string>

/**
 * label key 文法（§4.2：至少一段命名空间，如 `probe.quality`）与 value 文法
 * （小写开头，`[a-z0-9_-]`，≤32 字节）。
 *
 * 这是**表单引导**、不是第二份校验：同一文法在 `domain.ParseLabels` 里是权威，
 * 这里拦下来只是为了让用户当场看到哪个字段不合文法，而不是保存后读 400。
 */
export const PROBE_LABEL_KEY_PATTERN = /^[a-z][a-z0-9]*(\.[a-z0-9]+)+$/
export const PROBE_LABEL_VALUE_PATTERN = /^[a-z][a-z0-9_-]{0,31}$/

/**
 * 编辑器的一行 = 一个 key 的**一条事实**。
 *
 * 一行一个事实（而不是一行拼 1..3 条）是刻意的：下拉 + 数字是用户唯一需要填的东西。
 * 多条事实靠「同一个 key 的多行」表达，序列化时按 key 合并 `when`；反序列化时把
 * `when` 拆成多行 ⇒ **往返无损**（服务端允许 1..3 条事实）。
 */
export interface ProbeLabelRow {
  key: string
  value: string
  fact: ProbeLabelFact
  /** 阈值存字符串（输入框原值）：判据在 `labelRowInvalid` 里，页面不做数字转换。 */
  threshold: string
}

/** 新建一行：事实缺省取**任何 kind 都自增**的那条（answer 专属的要用户自己选）。 */
export function emptyLabelRow(): ProbeLabelRow {
  return { key: '', value: '', fact: 'min_consecutive_failures', threshold: '' }
}

/**
 * seedLabelRows 是**表单初值**（不是服务端种子）。
 *
 * 新建 `kind=answer` 规则时预填种子 `probe.quality=degraded` + 3 次连续答错，
 * 用户不必知道 label 的存在；其它 kind 初值 `{}`（spec §4.5；§4.4 明确服务端不种子）。
 * 这里的 `3` 只是 UX 缺省，**不是**跨语言契约——服务端把缺省当 `{}`，判定完全按
 * 规则声明的 `when` 走。
 */
export function seedLabelRows(kind: ProbeRuleKind): ProbeLabelRow[] {
  if (kind !== 'answer') return []
  return [{ key: PROBE_LABEL_QUALITY, value: PROBE_LABEL_DEGRADED, fact: 'min_consecutive_answer_failures', threshold: '3' }]
}

/** 追加一行（返回新数组：表单状态是不可变更新）。 */
export function addLabelRow(rows: readonly ProbeLabelRow[]): ProbeLabelRow[] {
  return [...rows, emptyLabelRow()]
}

/** 删除第 index 行（越界 = 原样返回，便于直接接在 UI 回调里）。 */
export function removeLabelRow(rows: readonly ProbeLabelRow[], index: number): ProbeLabelRow[] {
  return rows.filter((_, i) => i !== index)
}

/** 局部修改第 index 行（越界 = 原样返回）。 */
export function updateLabelRow(
  rows: readonly ProbeLabelRow[],
  index: number,
  patch: Partial<ProbeLabelRow>,
): ProbeLabelRow[] {
  return rows.map((row, i) => (i === index ? { ...row, ...patch } : row))
}

/**
 * 编辑器校验失败时的 i18n key（字面量联合：`t()` 的 key 参数容不下 `string`）。
 */
export const PROBE_LABEL_ROW_INVALID_KEY = {
  keyRequired: 'probeRules.labels.keyRequired',
  keyInvalid: 'probeRules.labels.keyInvalid',
  valueRequired: 'probeRules.labels.valueRequired',
  valueInvalid: 'probeRules.labels.valueInvalid',
  thresholdInvalid: 'probeRules.labels.thresholdInvalid',
  valueConflict: 'probeRules.labels.valueConflict',
} as const
export type ProbeLabelRowInvalidKey = (typeof PROBE_LABEL_ROW_INVALID_KEY)[keyof typeof PROBE_LABEL_ROW_INVALID_KEY]

/**
 * labelRowsInvalid 返回**第一条**不合法行的 i18n key（合法 = null）。
 *
 * 页面据此禁用保存并显示该文案。判据只镜像 §4.2 的文法/值域（threshold ≥ 1 的整数是
 * §4.2「值都是 ≥1 的整数」的直接投影），不做语义求值。**不**在前端复制「最多 8 条」
 * 这类上限：那是服务端的词表约束，前端再写一遍就成了跨语言的数字契约（保存时 400 的
 * 文案会点名哪条 label，比这里拦更准）。
 *
 * 「同 key 不同 value」必须在这里拦：wire 形状是 `key → spec`（对象天然唯一），两个
 * 值只能留一个，静默丢一半比报错更糟。
 */
export function labelRowsInvalid(rows: readonly ProbeLabelRow[]): ProbeLabelRowInvalidKey | null {
  const valueByKey = new Map<string, string>()
  for (const row of rows) {
    const key = row.key.trim()
    const value = row.value.trim()
    if (key === '') return PROBE_LABEL_ROW_INVALID_KEY.keyRequired
    if (!PROBE_LABEL_KEY_PATTERN.test(key)) return PROBE_LABEL_ROW_INVALID_KEY.keyInvalid
    if (value === '') return PROBE_LABEL_ROW_INVALID_KEY.valueRequired
    if (!PROBE_LABEL_VALUE_PATTERN.test(value)) return PROBE_LABEL_ROW_INVALID_KEY.valueInvalid
    const threshold = row.threshold.trim()
    if (!/^\d+$/.test(threshold) || Number.parseInt(threshold, 10) < 1) {
      return PROBE_LABEL_ROW_INVALID_KEY.thresholdInvalid
    }
    const seen = valueByKey.get(key)
    if (seen !== undefined && seen !== value) return PROBE_LABEL_ROW_INVALID_KEY.valueConflict
    valueByKey.set(key, value)
  }
  return null
}

/**
 * labelsToBody 把编辑器行序列化成写面的 `labels`（同一个 key 的多行合并成一条 spec）。
 *
 * 只在 `labelRowsInvalid` 为 null 时调用（保存按钮受它门控），所以这里不做校验分支；
 * 空数组 = `{}`——**合法状态**（该规则不声明任何 label），不是「未设置」。
 */
export function labelsToBody(rows: readonly ProbeLabelRow[]): ProbeLabels {
  const body: ProbeLabels = {}
  for (const row of rows) {
    const key = row.key.trim()
    const value = row.value.trim()
    const threshold = Number.parseInt(row.threshold.trim(), 10)
    const existing = body[key]
    if (existing) {
      existing.when[row.fact] = threshold
    } else {
      body[key] = { value, when: { [row.fact]: threshold } }
    }
  }
  return body
}

/**
 * labelsToRows 从读面回填编辑器（`when` 的每条事实各占一行）。
 *
 * 键序与事实序都稳定（key 升序、事实按词表序），否则每次打开对话框行序都会跳。
 * 库内无法解析时服务端返回 `{}` + `labels_corrupt`（那是**展示面**的另一件事，
 * 不在这里猜）。
 */
export function labelsToRows(labels?: ProbeLabels | null): ProbeLabelRow[] {
  if (!labels) return []
  const rows: ProbeLabelRow[] = []
  for (const key of Object.keys(labels).sort()) {
    const spec = labels[key]
    const when: ProbeLabelWhen = spec?.when ?? {}
    const facts = PROBE_LABEL_FACTS.filter((fact) => typeof when[fact] === 'number')
    for (const fact of facts) {
      rows.push({ key, value: spec.value, fact, threshold: String(when[fact]) })
    }
  }
  return rows
}

/**
 * labelFactsInert = 这条事实在当前 kind 下**合法但永不命中**（仅 UI 引导）。
 *
 * 只有 `min_consecutive_answer_failures` 带 `kind='answer'` 前置项（§4.2）。服务端
 * **不禁止**把它写在非 answer 规则上（合法配置、恒 false），所以这里只用于置灰下拉项
 * 与行内提示，不参与保存校验。
 */
export function labelFactInert(kind: ProbeRuleKind, fact: ProbeLabelFact): boolean {
  return fact === 'min_consecutive_answer_failures' && kind !== 'answer'
}

// ============================================================================
// 目标选择器：**搜索即添加**（spec probe-labels-picker §4.5 第二段）
// ============================================================================
//
// 选择器不再是「全量勾选列表」：候选来自服务端 `name=` 模糊搜索（`limit: 20`），
// 已选项是 chips，点按即移除。这一节的四个纯函数各自只做一件事：
//
//   ① `parseTargetId` —— 输入框里的裸 id（`logs.tsx` 的同款判据：trim 后仅 1..n）；
//   ② `mergeTargetId` / `removeTargetId` —— 已选项的增删（去重、保序）；
//   ③ `rankTargetCandidates` —— 候选去重 + **精确名优先**排序（搜索 "acct-1" 时
//      `acct-1` 必须排第一，否则「名字即 id」的候选要翻页才看得到）；
//   ④ `targetPickerItems` —— 合成「直接使用 id」的候选项（裸 id 回车即添加）；
//   ⑤ `targetDisplayName` —— 名字缓存未命中回退 `#id`。
//
// 这里**没有**「不在候选列表里 = 已删除」这条判据：搜索结果不是存在性白名单
// （规则可以引用超出 `limit` 范围、属于他人或已软删的 id），删掉它以后 chips 只
// 显示「名字（或 #id）」，成因交给后端的 `unmatched`。

/** 候选（服务端搜索/单查结果的形状投影：只为名字与 id）。 */
export interface TargetCandidate {
  id: number
  name: string
}

/**
 * parseTargetId = 输入框里的裸 id（`trim` 后仅 1..n 的十进制）。
 *
 * 与 `logs.tsx` 的 `parseLogFilterId` 同形：`0`/前导零/负数/含其它字符都不是 id。
 * 返回 `number`（选择器状态是 `number[]`），非法返回 `null`。
 */
export function parseTargetId(term: string): number | null {
  const trimmed = term.trim()
  return /^[1-9]\d*$/.test(trimmed) ? Number.parseInt(trimmed, 10) : null
}

/** 追加一个 id（已选则原样返回：选择器的语义是集合，不是多重集）。 */
export function mergeTargetId(selected: readonly number[], id: number): number[] {
  return selected.includes(id) ? [...selected] : [...selected, id]
}

/** 移除一个 id。 */
export function removeTargetId(selected: readonly number[], id: number): number[] {
  return selected.filter((x) => x !== id)
}

/**
 * rankTargetCandidates = 候选去重（按 id）并按「精确名优先」稳定排序。
 *
 * 精确匹配是**大小写不敏感**的等值（服务端 `ILIKE '%x%'` 同样不敏感）：搜索词大小写
 * 不同不该改变排序。空搜索词 = 保持服务端顺序。
 */
export function rankTargetCandidates(
  candidates: readonly TargetCandidate[],
  term: string,
): TargetCandidate[] {
  const seen = new Set<number>()
  const unique: TargetCandidate[] = []
  for (const c of candidates) {
    if (seen.has(c.id)) continue
    seen.add(c.id)
    unique.push(c)
  }
  const needle = term.trim().toLowerCase()
  if (needle === '') return unique
  const exact: TargetCandidate[] = []
  const rest: TargetCandidate[] = []
  for (const c of unique) {
    ;(c.name.trim().toLowerCase() === needle ? exact : rest).push(c)
  }
  return [...exact, ...rest]
}

/** 选择器下拉的一项：`value` 是 base-ui 的 item 值（id 的字符串形）。 */
export interface TargetPickerItem {
  value: string
  /** true = 「直接使用 id」的合成项（服务端没返回它，回车即添加）。 */
  synthetic: boolean
  /** 候选的展示名；合成项没有（展示走 `useId` 文案）。 */
  name?: string
}

/**
 * targetPickerItems 生成下拉列表：**合成项置顶** + 已选过滤后的候选。
 *
 * 合成项只在「输入的是合法裸 id 且它既不在候选中、也不在已选里」时出现——否则会
 * 出现两个 `#7`（一个来自服务端、一个合成），用户无法判断点哪个。
 * 合成项必须置顶：`autoHighlight` 下回车选中的是第一项，这正是「输入 id 回车添加」。
 */
export function targetPickerItems(
  term: string,
  candidates: readonly TargetCandidate[],
  selected: readonly number[],
): TargetPickerItem[] {
  const picked = new Set(selected)
  const known = new Set(candidates.map((c) => c.id))
  const items: TargetPickerItem[] = []
  const rawId = parseTargetId(term)
  if (rawId !== null && !picked.has(rawId) && !known.has(rawId)) {
    items.push({ value: String(rawId), synthetic: true })
  }
  for (const c of rankTargetCandidates(candidates, term)) {
    if (picked.has(c.id)) continue
    items.push({ value: String(c.id), synthetic: false, name: c.name })
  }
  return items
}

/**
 * targetDisplayName = chip 的文案（名字命中就显示名字，否则 `#id`）。
 *
 * **未知名字不是错误**：`target_summary` 不区分「不存在/属于他人/已软删」，单查 404
 * 也只说明「这个名字拿不到」。所以这里只回退 `#id`，不产生任何「已删除」措辞。
 */
export function targetDisplayName(name: string | null | undefined, id: number): string {
  const text = name?.trim() ?? ''
  return text === '' ? `#${id}` : text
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
  /** 种子 label（`probe.quality=degraded`）：唯一的警示档，用警示色渲染。 */
  degraded: boolean
}

/**
 * labelEntries 把**派生面**的 `labels`（`key → value`）展开成可渲染列表（键序稳定）。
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

/**
 * ruleLabelEntries 把**规则声明面**的 `labels`（`key → { value, when }`）展开成
 * 与 `labelEntries` 同形的列表。
 *
 * 两个面形状不同（声明是 spec 对象、派生是纯 value），所以不能共用一个函数；
 * 但**警示档判据必须同源**：都只认 `PROBE_LABEL_QUALITY`/`PROBE_LABEL_DEGRADED`
 * 这一对常量。键序按 key 升序，跨刷新稳定。
 */
export function ruleLabelEntries(labels?: ProbeLabels | null): ConditionLabel[] {
  if (!labels) return []
  return Object.keys(labels)
    .sort()
    .map((key) => ({
      key,
      value: labels[key]?.value ?? '',
      degraded: key === PROBE_LABEL_QUALITY && labels[key]?.value === PROBE_LABEL_DEGRADED,
    }))
}

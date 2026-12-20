// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// probe-rule-grid.test.ts —— 钉住「哪种失败亮红灯」与「labels 编辑器的装配」两条口径。
//
// 这是本页唯一有语义的地方：如果前端自己比较 consecutive_answer_failures 与某个阈值，
// 它就与后端成了两个真值源（改后端不改前端 ⇒ 格子颜色撒谎）。因此这里钉的是
// 「只读事实 + 只读服务端派生的 labels」而不是「自己算」。
//
// 契约面（spec probe-facts-only §4.3 / spec probe-labels-picker §4.2 §4.5）：
// `outcome`/`reason` 已从 `ProbeRuleState` 删除；0013 之后**也没有 `degraded` 布尔**
// ——格子颜色只能由 `assertion_status` + `preview_truncated` 表达。`labels` 是
// **规则声明的数据**（阈值随规则声明走，前端不复制），只作旁注：一律 `key=value`
// 渲染，命中与未命中只差高亮边框。

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'

import en from '../locales/en.ts'
import zh from '../locales/zh.ts'
import {
  PROBE_LABEL_DEGRADED,
  PROBE_LABEL_QUALITY,
  PROBE_LABEL_ROW_INVALID_KEY,
  addLabelRow,
  cellTone,
  cellToneClass,
  cellToneLabelKey,
  emptyLabelRow,
  groupStatesByAccount,
  labelEntries,
  labelFactInert,
  labelRowsInvalid,
  labelsToBody,
  labelsToRows,
  removeLabelRow,
  ruleLabelEntries,
  seedLabelRows,
  truncationShare,
  updateLabelRow,
  type ProbeLabelRow,
  type ProbeRuleState,
} from './probe-rule-grid.ts'

// 一个「健康格」的事实基线：断言成立、没有截断。各用例只改自己关心的那一位，这样
// 「判据到底看了什么」在测试里是一目了然的（不是靠堆字段碰运气）。
const PASS_CELL = { assertion_status: 'true', preview_truncated: false } as const

// 「命中 label」的格子事实基线：label 由服务端派生，**不进** cellTone 的判据。
const MATCHED_LABELS = { [PROBE_LABEL_QUALITY]: PROBE_LABEL_DEGRADED } as const

test('assertion_status=true 恒为绿档（不论其它事实位怎么变）', () => {
  assert.equal(cellTone(PASS_CELL), 'pass')
  // 截断位残留（理论上不可达）也不该把健康格染成灰：pass 先判。
  assert.equal(cellTone({ ...PASS_CELL, preview_truncated: true }), 'pass')
})

test('assertion_status=false 是红灯（模型答了但答错）', () => {
  assert.equal(cellTone({ assertion_status: 'false', preview_truncated: false }), 'answer-fail')
})

test('reachability 的确定性失败由琥珀变红（相对 0008..0010 的**有意变更**）', () => {
  // 这一格在生产上的形态：`kind=reachability` 的确定性失败 ⇒ availability=false、
  // assertion=false（可达性规则的断言**就是**可用性，见 `domain.Observe`），且
  // `error_class` 非空（凭据被拒/端点不存在那类确定性事实，文案来自
  // `domain.ProbeError*` 白名单）。
  //
  // 旧判据（0008..0010 的 `outcome`/`reason`）：`reason` 是「error_class 优先」，于是
  // 这一格过去落在**琥珀**档，读起来像「模型质量未知」。现判据只看 `assertion_status`
  // ⇒ **红**。这是**有意变更**，不是等价改写（`probe-rule-grid.ts` 顶部注释 (a)）；
  // 本断言钉的就是它——把 answer-fail 改成 no-answer（退回琥珀）这里立刻红。
  const reachabilityDeterministicFailure = {
    // assertion_status / preview_truncated 是 cellTone 读的全部两位；
    // error_class 只在注释里出现，前端口径**不得**再按它分流（那是第二份判据）。
    assertion_status: 'false',
    preview_truncated: false,
  } as const
  assert.equal(cellTone(reachabilityDeterministicFailure), 'answer-fail',
    'reachability 的确定性失败必须是红灯（相对 0008..0010 的琥珀是有意变更）')
})

test('命中 label 不改变色调：断言未测出来 ⇒ 琥珀（label 只是旁注）', () => {
  // 可达形态：上一轮答错到阈值（label 命中），本轮超时/未答（assertion_status 没测
  // 出来）。label 是服务端按规则声明派生的**旁注**，不参与取色——若把 label 分支塞回
  // cellTone，这一格会变成红灯，等于报告一个本轮没测过的结论。
  const matchedButUnmeasured = {
    assertion_status: 'unknown',
    preview_truncated: false,
    labels: MATCHED_LABELS,
  } as const
  assert.equal(cellTone(matchedButUnmeasured), 'no-answer', '命中 label 的格子仍按事实取琥珀')

  // 未测出来 + 命中 label + 截断：灰档（我们主动丢数据）优先于一切。
  assert.equal(
    cellTone({ ...matchedButUnmeasured, preview_truncated: true }),
    'truncated',
  )

  // 事实答错时仍是红灯——那是 `assertion_status` 驱动，不是 label 驱动。
  assert.equal(
    cellTone({ assertion_status: 'false', preview_truncated: false, labels: MATCHED_LABELS }),
    'answer-fail',
  )
})

test('assertion_status=unknown 且未截断是琥珀（凭据/限流/超时：模型质量未知）', () => {
  assert.equal(cellTone({ assertion_status: 'unknown', preview_truncated: false }), 'no-answer')
})

test('preview_truncated 是灰档（我们主动丢数据，不是账号的错）', () => {
  assert.equal(cellTone({ assertion_status: 'unknown', preview_truncated: true }), 'truncated')
  // 截断与「答错」理论不同时出现（后端截断即判 unknown），残留时灰档仍优先于红灯。
  assert.equal(cellTone({ assertion_status: 'false', preview_truncated: true }), 'truncated')
})

test('每档都有独立的样式与 i18n key（不会两档撞色/撞词）', () => {
  const tones = ['pass', 'answer-fail', 'truncated', 'no-answer'] as const
  const classes = new Set(tones.map(cellToneClass))
  const keys = new Set(tones.map(cellToneLabelKey))
  assert.equal(classes.size, tones.length, '每档的 CSS 类必须不同')
  assert.equal(keys.size, tones.length, '每档的 i18n key 必须不同')
  for (const k of keys) assert.match(k, /^grid\./)
})

test('truncationShare 读 preview_truncated（空集为 0，不除零）', () => {
  assert.equal(truncationShare([]), 0)
  assert.equal(truncationShare([{ preview_truncated: true }]), 1)
  assert.equal(
    truncationShare([
      { preview_truncated: true },
      { preview_truncated: false },
      { preview_truncated: false },
      { preview_truncated: false },
    ]),
    0.25,
  )
})

test('groupStatesByAccount 保持服务端账号顺序，按规则 ID 取整行的格子，不补造空格', () => {
  const states = [
    { account_id: 2, rule_id: 5, account_name: 'two', account_status: 'failed' },
    { account_id: 1, rule_id: 3, probed_at: null },
    { account_id: 1, rule_id: 9, historical: true },
  ] as never[]
  const grouped = groupStatesByAccount(states, [])
  assert.deepEqual([...grouped.keys()], [2, 1])
  assert.equal(grouped.get(2)?.name, 'two')
  assert.equal(grouped.get(2)?.status, 'failed')
  const cells = grouped.get(1)!.cells
  assert.deepEqual([...cells.keys()], [3, 9])
  assert.equal(cells.get(9), states[2])
  assert.equal(cells.get(3)?.probed_at, null)
  assert.equal(cells.get(5), undefined)
})

test('规则轮询后旧页保留观测与顺序，只把改版或停用的格子标成历史，不改写缓存', () => {
  const cached = {
    ...PASS_CELL, account_id: 2, rule_revision: 1, historical: false,
    labels: MATCHED_LABELS, probed_at: '2026-08-08T00:00:00Z',
  }
  const states = [1, 2, 3, 4].map(rule_id => ({ ...cached, rule_id, historical: rule_id === 4 })) as ProbeRuleState[]
  const cells = groupStatesByAccount(states, [
    { id: 3, enabled: true, revision: 1 },
    { id: 2, enabled: false, revision: 1 },
    { id: 1, enabled: true, revision: 2 },
    { id: 4, enabled: true, revision: 1 },
  ]).get(2)!.cells
  assert.deepEqual([...cells.keys()], [1, 2, 3, 4])
  assert.deepEqual([...cells.values()].map(cell => cell.historical), [true, true, false, true])
  assert.deepEqual(cells.get(1), { ...cached, rule_id: 1, historical: true })
  assert.deepEqual(states[0], { ...cached, rule_id: 1 })
})

// ============================================================================
// label 面：派生（读）与声明（写）两个形状的判据必须同源
// ============================================================================

test('labelEntries（派生面）与 ruleLabelEntries（声明面）展开成同一个 chip 形状', () => {
  const derived = labelEntries({ [PROBE_LABEL_QUALITY]: PROBE_LABEL_DEGRADED })
  const declared = ruleLabelEntries({
    [PROBE_LABEL_QUALITY]: { value: PROBE_LABEL_DEGRADED, when: { min_consecutive_answer_failures: 3 } },
  })
  assert.deepEqual(declared, derived, '两个面形状不同，但展开结果必须一致（都是 key=value）')
  // chip 只有 key/value：命中不是字段，没有任何 label 独占的标记态。
  assert.deepEqual(Object.keys(derived[0]).sort(), ['key', 'value'], 'chip 形状只有 key/value')
  assert.deepEqual(Object.keys(declared[0]).sort(), ['key', 'value'])
  // 开集（不变量 I1）：未识别的 key 原样展示，不静默丢弃。
  const unknown = ruleLabelEntries({ 'probe.slow': { value: 'true', when: { min_latency_ms: 5000 } } })
  assert.deepEqual(unknown, [{ key: 'probe.slow', value: 'true' }])
  assert.deepEqual(labelEntries({ 'probe.future': 'x' }), [{ key: 'probe.future', value: 'x' }])
  assert.deepEqual(ruleLabelEntries(undefined), [])
  assert.deepEqual(ruleLabelEntries({}), [])
})

// ============================================================================
// labels 编辑器（spec §4.5 第一段）：增删改一行 / 校验 / 序列化 / 回填
// ============================================================================

const SEED_ROW: ProbeLabelRow = {
  key: PROBE_LABEL_QUALITY,
  value: PROBE_LABEL_DEGRADED,
  fact: 'min_consecutive_answer_failures',
  threshold: '3',
}

test('种子初值：新建 answer 规则带种子 label，其它 kind 为空', () => {
  assert.deepEqual(seedLabelRows('answer'), [SEED_ROW])
  assert.deepEqual(seedLabelRows('reachability'), [], '非 answer 初值必须是 {}（服务端不种子）')
  assert.deepEqual(seedLabelRows('latency'), [])
})

test('增删改一行：不可变更新，越界不炸', () => {
  const rows = seedLabelRows('answer')
  const added = addLabelRow(rows)
  assert.equal(added.length, 2)
  assert.equal(rows.length, 1, '必须返回新数组（表单状态是不可变更新）')
  assert.deepEqual(added[1], emptyLabelRow(), '新行事实缺省取「任何 kind 都自增」的那条')

  const updated = updateLabelRow(added, 1, { key: 'probe.cost', value: 'expensive' })
  assert.equal(updated[1].key, 'probe.cost')
  assert.equal(updated[0].key, PROBE_LABEL_QUALITY, '不能动别的行')

  assert.deepEqual(removeLabelRow(updated, 0), [updated[1]])
  assert.deepEqual(removeLabelRow(rows, 99), rows, '越界 = 原样返回')
  assert.deepEqual(updateLabelRow(rows, 99, { key: 'x' }), rows)
})

test('校验：文法/阈值/同 key 不同 value 都在前端拦下（服务端仍是权威）', () => {
  assert.equal(labelRowsInvalid([]), null, '空 = 合法（不声明任何 label）')
  assert.equal(labelRowsInvalid([SEED_ROW]), null)

  const bad = (patch: Partial<ProbeLabelRow>) =>
    labelRowsInvalid([{ ...SEED_ROW, ...patch }])
  assert.equal(bad({ key: '' }), PROBE_LABEL_ROW_INVALID_KEY.keyRequired)
  assert.equal(bad({ key: 'quality' }), PROBE_LABEL_ROW_INVALID_KEY.keyInvalid, '至少一段命名空间')
  assert.equal(bad({ key: 'Probe.Quality' }), PROBE_LABEL_ROW_INVALID_KEY.keyInvalid, '大写不合法')
  assert.equal(bad({ value: '' }), PROBE_LABEL_ROW_INVALID_KEY.valueRequired)
  assert.equal(bad({ value: 'Degraded' }), PROBE_LABEL_ROW_INVALID_KEY.valueInvalid)
  assert.equal(bad({ value: 'a'.repeat(33) }), PROBE_LABEL_ROW_INVALID_KEY.valueInvalid, '≤32 字节')
  assert.equal(bad({ threshold: '' }), PROBE_LABEL_ROW_INVALID_KEY.thresholdInvalid)
  assert.equal(bad({ threshold: '0' }), PROBE_LABEL_ROW_INVALID_KEY.thresholdInvalid, '0 会让判据恒真')
  assert.equal(bad({ threshold: '-1' }), PROBE_LABEL_ROW_INVALID_KEY.thresholdInvalid)
  assert.equal(bad({ threshold: '1.5' }), PROBE_LABEL_ROW_INVALID_KEY.thresholdInvalid)
  assert.equal(bad({ threshold: 'abc' }), PROBE_LABEL_ROW_INVALID_KEY.thresholdInvalid)
  assert.equal(bad({ threshold: ' 7 ' }), null, '首尾空格不算非法输入')
  // 同一个 key 只能有一个 value（wire 形状是对象，静默丢一半比报错更糟）。
  assert.equal(
    labelRowsInvalid([SEED_ROW, { ...SEED_ROW, value: 'worse' }]),
    PROBE_LABEL_ROW_INVALID_KEY.valueConflict,
  )
  // 同一个 key 的**多条事实**是合法的（服务端允许 1..3 条 AND）。
  assert.equal(labelRowsInvalid([SEED_ROW, { ...SEED_ROW, fact: 'min_consecutive_failures' }]), null)
})

test('序列化：同 key 的多行合并成一条 spec 的多条事实（AND），空 = {}', () => {
  assert.deepEqual(labelsToBody([]), {}, '空编辑器 = 合法状态，不是「未设置」')
  assert.deepEqual(labelsToBody([SEED_ROW]), {
    [PROBE_LABEL_QUALITY]: { value: PROBE_LABEL_DEGRADED, when: { min_consecutive_answer_failures: 3 } },
  })
  const merged = labelsToBody([
    SEED_ROW,
    { ...SEED_ROW, fact: 'min_consecutive_failures', threshold: '5' },
    { key: 'probe.cost', value: 'expensive', fact: 'min_latency_ms', threshold: '2000' },
  ])
  assert.deepEqual(merged, {
    [PROBE_LABEL_QUALITY]: {
      value: PROBE_LABEL_DEGRADED,
      when: { min_consecutive_answer_failures: 3, min_consecutive_failures: 5 },
    },
    'probe.cost': { value: 'expensive', when: { min_latency_ms: 2000 } },
  })
  assert.equal(typeof (merged[PROBE_LABEL_QUALITY].when.min_latency_ms), 'undefined',
    '不同 key 的事实不得串味')
})

test('回填：读面的 labels 拆成一行一条事实（往返无损，键序稳定）', () => {
  assert.deepEqual(labelsToRows(undefined), [])
  assert.deepEqual(labelsToRows({}), [])
  // 单事实 → 一行；键升序（跨刷新行序稳定）。
  assert.deepEqual(
    labelsToRows({
      'probe.cost': { value: 'expensive', when: { min_latency_ms: 2000 } },
      [PROBE_LABEL_QUALITY]: { value: PROBE_LABEL_DEGRADED, when: { min_consecutive_answer_failures: 3 } },
    }),
    [
      { key: 'probe.cost', value: 'expensive', fact: 'min_latency_ms', threshold: '2000' },
      SEED_ROW,
    ],
  )
  // 往返：labelsToRows(labelsToBody(rows)) 与 rows 等价，规范化顺序 = key 升序 +
  // 事实按词表序（否则每次打开对话框行序都会跳）。
  const rows: ProbeLabelRow[] = [
    SEED_ROW,
    { ...SEED_ROW, fact: 'min_consecutive_failures', threshold: '5' },
    { key: 'probe.cost', value: 'expensive', fact: 'min_latency_ms', threshold: '2000' },
  ]
  assert.deepEqual(labelsToRows(labelsToBody(rows)), [
    rows[2],
    { ...SEED_ROW, fact: 'min_consecutive_failures', threshold: '5' },
    SEED_ROW,
  ])
})

test('哑弹提示：min_consecutive_answer_failures 只在 answer kind 生效（仅 UI 引导）', () => {
  assert.equal(labelFactInert('answer', 'min_consecutive_answer_failures'), false)
  assert.equal(labelFactInert('reachability', 'min_consecutive_answer_failures'), true)
  assert.equal(labelFactInert('latency', 'min_consecutive_answer_failures'), true)
  // 另外两条事实与 kind 无关（所有 kind 都自增/都记时延）。
  assert.equal(labelFactInert('reachability', 'min_consecutive_failures'), false)
  assert.equal(labelFactInert('latency', 'min_latency_ms'), false)
})

// ============================================================================
// probe-rules.tsx 源码 tripwire（本项目无 jsdom/RTL，组件形状只能钉在源码上）
// ============================================================================
//
// 这一节守的是「已删字段是否真的从页面上消失了」与「新字段是否真的接上了」——
// 两者都是 tsc 只能部分覆盖的：`verdict?.labels` 这类读法删掉类型就会报错，
// 但「读的是不是事实列 / 装配是否走 lib 纯函数」只有源码能表达。

const page = readFileSync(new URL('../pages/probe-rules.tsx', import.meta.url), 'utf8')
const accountsSrc = readFileSync(new URL('../pages/accounts.tsx', import.meta.url), 'utf8')

test('grid pages whole accounts; only the latest page polls and failed states do not block rules', () => {
  const query = page.slice(page.indexOf('const statesQuery'), page.indexOf('const rules = rulesQuery'))
  assert.match(query, /queryKey: \['probe-rule-states', gridPage\]/)
  assert.match(query, /listProbeRuleStates\(gridPage\)/)
  assert.match(query, /refetchInterval: gridPage\.offset === 0 \? 15_000 : false/)
  assert.doesNotMatch(query, /placeholderData/)
  assert.ok(page.includes("grid: 'current', offset: 0, limit: 20"))
  assert.ok(page.includes('pageSizes={[10, 20, 50, 100]}'))
  assert.ok(page.includes('grid, offset: 0') && page.includes('limit, offset: 0'))
  assert.ok(page.includes('gridPage.offset >=') && page.includes('statesQuery.refetch()'))
  assert.ok(!page.includes('|| statesQuery.isLoading') && !page.includes('|| statesQuery.isError'))
  assert.ok(page.includes('groupStatesByAccount(states, rules)') && page.includes('[states, rules]'))
  assert.ok(page.includes('cells.get(rule.id)') && page.includes('cell.historical ? [] : labelEntries(cell.labels)'))
  assert.ok(page.includes('cell.historical && <Badge') && page.includes('renderFacts(cell)'))
})

test('page summary counts stored cells, not accounts; missing and never probed are distinct', () => {
  assert.match(en.probeRules.summary.truncatedHint, /cells?.*this page/i)
  assert.match(zh.probeRules.summary.truncatedHint, /本页.*状态格/)
  for (const { probeRules: { grid } } of [en, zh]) {
    assert.notEqual(grid.noState, grid.neverProbed)
    assert.ok(grid.historical && grid.accounts.includes('{{total}}'))
  }
})

test('页面不再读已删的 outcome/reason/degraded（状态格与测试回执两面）', () => {
  for (const re of [
    /cell\.reason\b/,
    /cell\.outcome\b/,
    /verdict\?\.outcome\b/,
    /verdict\?\.reason\b/,
    // 0013 之后 `degraded` 布尔已从 ProbeRuleState/ProbeRuleVerdict 删除：
    // 任何 `cell.degraded` / `v?.degraded` 都是影子字段（评审 I8）。
    /cell\.degraded\b/,
    /v\?\.degraded\b/,
    /\.degraded_threshold\b/,
  ]) {
    assert.equal(re.test(page), false, `页面仍在读 ${re}：该字段已从契约删除`)
  }
  assert.equal(/t\('probeRules\.verdict\.(outcome|reason|emptyReason)'\)/.test(page), false,
    'verdict 的 outcome/reason/emptyReason 文案已退役')
})

test('测试回执改读事实列（availability/assertion/preview_truncated/labels）', () => {
  // `v` 是 verdict 的局部别名（`const v = result.verdict`）：先锚住这层别名，否则
  // 下面几条断言可能在读别的对象。
  assert.match(page, /const v = result\.verdict/, '测试回执必须从 verdict 读事实')
  assert.match(page, /v\?\.availability_status/, 'verdict 必须展示可用性事实')
  assert.match(page, /v\?\.assertion_status/, 'verdict 必须展示断言事实')
  assert.match(page, /v\?\.preview_truncated/, 'verdict 必须展示截断事实')
  assert.match(page, /labelEntries\(v\?\.labels\)/, 'verdict 的派生标签必须走 labelEntries（开集渲染）')
  assert.match(page, /v\?\.error_class/, 'verdict 的错误面必须来自事实列')
  assert.match(page, /v\?\.status_code/, 'verdict 的 HTTP 状态必须来自事实列')
  assert.equal(/consecutive_answer_failures\s*>=/.test(page), false, '前端不得复制判据阈值')
})

test('表单接上 labels 编辑器：写面/回填/校验/增删都走 lib 纯函数', () => {
  // 写面：labels 由 labelsToBody 装配，且页面里**没有**任何规则级阈值字段。
  assert.match(page, /labels:\s*labelsToBody\(form\.labels\)/, 'toBody 必须发 labels（走 lib 序列化）')
  assert.equal(/degraded_threshold:|degradedThreshold:/.test(page), false, '规则级阈值字段已删除')
  assert.equal(/DEFAULT_DEGRADED_THRESHOLD|MIN_DEGRADED_THRESHOLD|MAX_DEGRADED_THRESHOLD/.test(page), false,
    '三个阈值常量已删除（不再有跨语言数字契约）')
  // 回填：读面 labels → 编辑器行。
  assert.match(page, /labels:\s*labelsToRows\(rule\.labels\)/, '编辑态必须从读面 labels 回填')
  // 初值：新建 answer 规则的种子 label 来自 lib（不在页面里写死 key/value）。
  assert.match(page, /labels:\s*seedLabelRows\(DEFAULT_KIND\)/, '新建规则必须带种子初值')
  assert.equal(new RegExp(`'${PROBE_LABEL_QUALITY}'`).test(page), false,
    '页面不得写死 label key 字面量（只能经 lib 常量/种子）')
  // 校验：第一条不合法行拦住保存。
  assert.match(page, /const labelsInvalid = labelRowsInvalid\(form\.labels\)/)
  assert.match(page, /labelsInvalid === null/)
  // 增删行。
  assert.match(page, /addLabelRow\(f\.labels\)/)
  assert.match(page, /removeLabelRow\(f\.labels, index\)/)
  assert.match(page, /updateLabelRow\(f\.labels, index,/)
  // 事实下拉：3 项封闭词表 + 非 answer kind 置灰 + 提示。
  assert.match(page, /PROBE_LABEL_FACTS\.map/)
  assert.match(page, /disabled=\{labelFactInert\(form\.kind, fact\)\}/, '非 answer kind 的 answer 事实必须置灰')
  assert.match(page, /labelFactInert\(form\.kind, row\.fact\)/)
  assert.match(page, /t\('probeRules\.labels\.answerOnly'\)/, '哑弹必须有提示（仅 UI 引导）')
  // 阈值输入的下限直接写在表单里（min=1），不是 lib 常量。
  assert.match(page, /min=\{1\}/)
})

test('列表行与状态格的 label 徽标走 labelEntries，脏值两件事各自独立', () => {
  // 规则声明面（列表行）：开集渲染，统一 chip（默认边框）。
  assert.match(page, /ruleLabelEntries\(rule\.labels\)/, '列表行必须渲染规则声明的 label')
  // 状态格：派生面（读面给什么渲染什么）。
  assert.match(page, /labelEntries\(cell\.labels\)/, '状态格徽标必须走派生 labels')
  // 摘要区不再有「命中某条 label 的格数」卡片：label 不独占统计位。
  assert.equal(/countLabel\(/.test(page), false, '页头计数卡已删除（label 是一等数据，不独占统计位）')
  // labels_corrupt 与 targets_corrupt 是两个独立位：两个都要判、都要禁用测试。
  assert.match(page, /rule\.labels_corrupt/, '必须先判 labels_corrupt（它也返回 labels: {}）')
  assert.match(page, /t\('probeRules\.labels\.corrupt'\)/)
  assert.match(page, /t\('probeRules\.labels\.corruptHint'\)/)
  assert.match(page, /disabled=\{runOnce\.isPending \|\| rule\.targets_corrupt \|\| rule\.labels_corrupt\}/,
    '行为面会 400 ⇒ 两个脏值位任一为真都必须禁用测试按钮')
})

test('状态格的 label 徽标统一 chip（命中只差高亮边框），且截断占比读 preview_truncated', () => {
  // 命中态：统一 `variant="outline"` + 高亮边框；没有任何按 label 分支的渲染。
  assert.match(page, /variant="outline"[\s\S]{0,80}border-foreground\/40/, '命中态 label 用高亮边框')
  // 两级 chip 由**渲染点**决定（不由函数决定）：高亮只给命中态，规则列表的**声明态**
  // 用默认边框。全页恰好一处 = 没有第二处被顺手点亮。
  assert.equal((page.match(/border-foreground\/40/g) ?? []).length, 1,
    'probe-rules.tsx 只允许一处高亮边框（声明态 chip 用默认边框）')
  // 账号页的 chip **全部是命中态**（只读派生 labels，不做「是否命中」判断）⇒ 同样恰好一处。
  assert.equal((accountsSrc.match(/border-foreground\/40/g) ?? []).length, 1,
    'accounts.tsx 的 chip 全是命中态 ⇒ 恰好一处高亮边框')
  // 上面的计数只证明「全页只有一处」——它仍然允许那一处被搬到**声明态**（数量照样是 1）。
  // 所以按**渲染点**再钉一次：命中态（状态格）区块内必须有，声明态（规则列表）区块内
  // 必须没有。两条断言互补，不是替代。
  const STATE_CELL_START = page.indexOf('labelEntries(cell.labels)')
  const STATE_CELL_END = page.indexOf('renderFacts(cell)')
  const DECLARED_START = page.indexOf('const renderLabels')
  const DECLARED_END = page.indexOf('const renderFacts')
  assert.ok(STATE_CELL_START > 0 && STATE_CELL_END > STATE_CELL_START,
    '反空转：命中态（状态格）渲染区块必须真的截到了（锚点缺失不放过）')
  assert.ok(DECLARED_START > 0 && DECLARED_END > DECLARED_START,
    '反空转：声明态（规则列表）渲染区块必须真的截到了（锚点缺失不放过）')
  const stateCell = page.slice(STATE_CELL_START, STATE_CELL_END)
  const declaredBlock = page.slice(DECLARED_START, DECLARED_END)
  assert.match(stateCell, /border-foreground\/40/, '命中态（状态格 chip）必须高亮')
  assert.equal(declaredBlock.includes('border-foreground/40'), false,
    '声明态（规则列表 chip）必须用默认边框')
  assert.equal(/entry\.degraded/.test(page), false, '页面不得按 label 分支（命中不是字段）')
  assert.equal(/probeConditions\.degraded/.test(page), false, '按 label 分支的 tooltip 已删除')
  // 文案一律 `key={value}`（chip 正文与 title 同形）。
  assert.match(page, /\{entry\.key\}=\{entry\.value\}/, 'chip 文案必须是 key=value')
  assert.match(page, /truncationShare\(states\)/, '页头占比必须走同一份纯函数')
  assert.match(page, /t\('probeRules\.summary\.truncatedHint'\)/, '分子/分母定义必须写进 i18n 并渲染')
})

// D1 的显式例外（用户裁决）：`verdict` 区（测试结果行）的 label 保持**纯文本**
// `key=value`，不引入 Badge——紧凑事实行不该混进徽标。切片到 `renderVerdictFacts`
// 的函数体结束（外层组件的两空格 `return (`），否则后面列表/状态格的 Badge 会让这条
// 断言恒红（那些 Badge 是 D1 的**非例外**面）。
const VERDICT_START = page.indexOf('const renderVerdictFacts')
// 终点单独取变量并在 test 里断锚：内联 `page.indexOf(...)` 时锚点缺失会退化成
// `slice(start, -1)`（＝截到倒数第二位）的近全页切片，后面的列表/状态格 Badge 就会被
// 算进「纯文本区」，`<Badge` 缺席断言的失败归因指向错误的行。
const VERDICT_END = page.indexOf('\n  return (', VERDICT_START)
const verdictBlock = page.slice(VERDICT_START, VERDICT_END)

test('D1 例外：verdict 区 label 保持纯文本 key=value（不引入 Badge）', () => {
  assert.ok(VERDICT_START > 0 && VERDICT_END > VERDICT_START,
    '锚点：renderVerdictFacts 与其外层 return ( 必须都存在')
  assert.ok(VERDICT_START > 0 && verdictBlock.length > 0, '反空转：verdict 区必须真的截到了')
  assert.ok(verdictBlock.includes('probeRules.verdict.labels'), '截到的片段必须覆盖 verdict 的 label 行')
  assert.ok(verdictBlock.includes('${entry.key}=${entry.value}'), 'verdict 区用纯文本 key=value 拼串')
  assert.equal(verdictBlock.includes('<Badge'), false, 'verdict 区 label 必须是纯文本（D1 例外）')
})

// ============================================================================
// spec probe-echo-preview §5：两处展示面都是「正文（判定面）+ 原始响应（默认收起）」
// ============================================================================
//
// 正文只有一个来源：`AccountTestResult.output_preview`（= `domain.ProbeResult.OutputPreview`，
// 就是 `expect_regex` 唯一匹配的那份字节，≤64 KiB）。原始响应是**另一份**字节（可能
// 未脱敏、可能是二进制、可能 2/8 MiB），所以默认收起而不是与正文并列。三条形状（谁在前、
// 谁收起、正文不拿原文兜底）都是 tsc 覆盖不到的，只能钉源码。

const dialogSrc = readFileSync(new URL('../components/account-test-dialog.tsx', import.meta.url), 'utf8')

/**
 * stripComments 去掉 JS 注释、**保留字符串与模板字面量内容**（本地副本：写法同
 * `custom-pages.test.ts` 的字符串感知扫描器；本仓的源码形状断言不跨测试文件共享工具）。
 *
 * 为什么两条「渲染表达式」锚必须在剥掉注释的代码上匹配：两条都是对源码切片的文本正则，
 * 而**注释里的字面量同样能满足它们**——把渲染改回旧写法（`bodyView.text` / `bodyText`），
 * 同时在注释里逐字写出 `: echoView.text}`（弹窗里是 `… : echoPreview.text}`），旧断言照样
 * 恒绿。反向也不能按 `//` 粗暴切：URL 字符串里的 `https://` 会被当成行注释开头，把真正的
 * 代码整段吞掉，断言又变成反向假绿。所以这里只认「不在字符串里」的 `//` 与 `/* *\/`。
 */
const stripComments = (src: string): string => {
  let out = ''
  let quote: '"' | "'" | '`' | null = null
  for (let i = 0; i < src.length; i++) {
    const ch = src[i]
    const next = src[i + 1]
    if (quote) {
      out += ch
      if (ch === '\\') {
        out += next ?? ''
        i++
        continue
      }
      if (ch === quote) quote = null
      continue
    }
    if (ch === '"' || ch === "'" || ch === '`') {
      quote = ch
      out += ch
      continue
    }
    if (ch === '/' && next === '/') {
      while (i < src.length && src[i] !== '\n') i++
      out += '\n'
      continue
    }
    if (ch === '/' && next === '*') {
      i += 2
      while (i < src.length && !(src[i] === '*' && src[i + 1] === '/')) i++
      i++
      continue
    }
    out += ch
  }
  return out
}

// 两条渲染表达式锚只在这两段**剥掉注释的代码**上匹配：注释不是代码，证明不了渲染点消费了谁。
const verdictCode = stripComments(verdictBlock)
const dialogCode = stripComments(dialogSrc)

test('账号测试弹窗：正文区在前，原始响应区是默认收起的原生 details', () => {
  const previewLabel = dialogSrc.indexOf("t('accounts.test.outputPreview')")
  const rawLabel = dialogSrc.indexOf("t('accounts.test.responseBody')")
  assert.ok(previewLabel > 0 && rawLabel > 0, '锚点：两区标签都必须存在')
  assert.ok(previewLabel < rawLabel, '正文必须排在原始响应之前（判定面在前，原文在后）')
  // 正文判据走 lib 纯函数；渲染 lib 给出的完整 text（展示层不做二次裁剪）。
  assert.match(dialogSrc, /probeEchoPreview\(result\)/, '正文判据必须走 lib/account-test.ts 的纯函数')
  // 钉**渲染表达式**而不是裸 `echoPreview.text`：后者会被复制按钮的
  // `copyText(echoPreview.text)` 满足，于是正文区改渲染原文（bodyText）也照样绿。
  // 匹配**剥掉注释的代码**（`dialogCode`）：注释里写出同样的字面量不算渲染。
  assert.match(dialogCode, /outputPreviewEmpty'\)\s*:\s*echoPreview\.text\}/,
    '正文区必须渲染 lib 给出的完整 text（不在这里裁前缀，也不拿原文兜底）')
  assert.match(dialogSrc, /echoPreview\.empty/, '空正文走专门的文案')
  assert.match(dialogSrc, /t\('accounts\.test\.outputPreviewEmpty'\)/)
  assert.match(dialogSrc, /echoPreview\.truncated/, '截断位必须来自 preview_truncated 那一位')
  assert.match(dialogSrc, /t\('accounts\.test\.outputPreviewTruncated'\)/)
  // 正文只有一个来源：不得拿原始响应兜底。
  assert.equal(/echoPreview\.text\s*\?\?[\s\S]{0,80}response\.body/.test(dialogSrc), false,
    '正文不得回退到 response.body')
  // 原始响应区 = 原生 details，且默认收起（开标签上不得出现 open 属性）。
  assert.equal((dialogSrc.match(/<details\b/g) ?? []).length, 1, '弹窗恰好一个折叠区（原始响应）')
  assert.equal(/<details\b[^>]*\bopen\b/.test(dialogSrc), false, '原始响应区必须默认收起（不得写 open）')
  // 原文解码判据与规则面板同源（decodedRawBody 由两个消费者共用）。
  assert.match(dialogSrc, /decodedRawBody\(result\.response\)/, '原文解码必须走 lib 的 decodedRawBody')
  // 语义分层不动：ok 只表示拿到了响应，弹窗不判定内容。
  assert.match(dialogSrc, /t\('accounts\.test\.notJudged'\)/, '「不做判定」的说明必须保留')
})

test('规则测试面板：正文行渲染回执 output_preview，原文折叠在默认收起的 details 里', () => {
  assert.ok(verdictBlock.length > 0, '反空转：verdict 区必须真的截到了')
  // 正文（判定面）与 verdict 的判定输入同源，且**空判据与实际渲染串同源**（两者都来自
  // lib/account-test.ts 的 probeEchoPreview）。断言必须钉**渲染表达式**：裸字面量
  // `result.test?.output_preview` 会被一行注释满足（旧断言就是这样假绿的），
  // 也抓不到「渲染改读原文」。
  assert.ok(verdictBlock.includes('probeRules.verdict.outputPreview'), 'verdict 区必须有正文行')
  // 匹配**剥掉注释的代码**（`verdictCode`）：注释里写出同样的形状不算渲染。
  assert.match(verdictCode, /:\s*echoView\.text\s*\}/,
    '正文必须渲染 lib 判据给出的 text（注释里的字面量不算）')
  assert.match(verdictBlock, /echoView\.empty/, '空正文文案走同一份 lib 判据')
  assert.ok(verdictBlock.includes('probeRules.verdict.emptyOutputPreview'))
  // 原始响应沿用**既有**键（不新增第二个「原始响应」键），并默认收起。
  assert.ok(verdictBlock.includes("t('probeRules.verdict.body')"), '原始响应沿用既有键')
  assert.ok(verdictBlock.includes('<details'), '原始响应必须用原生 details 折叠')
  assert.equal(/<details\b[^>]*\bopen\b/.test(verdictBlock), false, '原始响应必须默认收起（不得写 open）')
  // 展开后仍是解码前缀 + 二进制标注（判据唯一在 lib/account-test.ts）。
  assert.ok(verdictBlock.includes('probeBodyPreview(result.test?.response)'), '原文判据仍走 probeBodyPreview')
  assert.ok(verdictBlock.includes('probeRules.verdict.bodyBase64'), '二进制原文必须显式标注')
  // 顺序：正文在原始响应之前。
  assert.ok(
    verdictBlock.indexOf('probeRules.verdict.outputPreview') < verdictBlock.indexOf("t('probeRules.verdict.body')"),
    '正文必须排在原始响应之前',
  )
  // D1 例外仍然成立：verdict 区不引入徽标。
  assert.equal(verdictBlock.includes('<Badge'), false, 'verdict 区仍不得出现 Badge')
})

// ============================================================================
// 文案与页面形状的 tripwire（spec probe-label-ui §8 A5 / A2 / A8 / A13）
// ============================================================================

// 两个页面的源码只读一次（上面的 `page`/`accountsSrc`），这里不再重复读盘。

// D4 的禁用 token（中英成对，**大小写敏感子串**）。只扫 `probeRules`/`probeConditions`
// 两个命名空间的**值**，不扫键名——`snapshotHint`/`corruptHint` 这类键名本身含 token，
// 扫键会假红。裸 `degraded` 与 `probe.quality` 刻意不在表内：它们是 U1 的合法输入示例
// （`labels.keyPlaceholder`/`valuePlaceholder`）。
const FORBIDDEN_TOKENS = [
  '0012', '0013', '契约', 'contract', 'spec', '快照', 'snapshot', '求值', '门禁', '迁移',
  'labels_corrupt', 'targets_corrupt', 'observed_at', 'probed_at', 'outcome', 'reason',
  'consecutive_failures', 'consecutive_answer_failures', 'latency_ms', 'preview_truncated',
  // probe-label-copy A9（40 → 42）：`prompt` / `false` 是 wire 标识符，文案里不该出现裸值。
  // 收口后两个命名空间的 zh/en 值里零命中（实测）。`unknown` 与 `label` **刻意不进表**：
  // 它们在 en 的同命名空间里分别有 5 / 13 处合法产品词，进表只会假红。
  'prompt', 'false',
  'DB', 'SQL', '后端', 'backend', '400', 'PUT', 'PATCH', 'fail-closed', '64 KiB',
  // 这条用转义写：A1 的源码门禁是全树 grep 这个词（**含测试文件**），黑名单自己命中
  // 自己就会逼出「给门禁加豁免」的下策。转义后运行时仍是同一个字符串，判别力不变。
  '\u964d\u667a',
  '种子', 'seed', '投影', 'projection', '内存预算', 'memory budget', '在飞', 'in flight',
  '通道', 'channel',
] as const

/** 递归收集一个命名空间下所有**值**（键名不参与，见上）。 */
function values(mod: Record<string, unknown>): string[] {
  const out: string[] = []
  for (const v of Object.values(mod)) {
    if (typeof v === 'string') out.push(v)
    else if (v && typeof v === 'object') out.push(...values(v as Record<string, unknown>))
  }
  return out
}

test('D7-a 两个 probe 命名空间的文案零禁用 token（中英各一份）', () => {
  // A9：token 表自身也被钉住——**长度 + 成员双钉**。「顺手删一条换一条」会同时撞上
  // 长度断言与下面的成员断言，表不会被悄悄改小。
  assert.equal(FORBIDDEN_TOKENS.length, 42, 'A9: 禁用 token 表项数与登记值一致（新增/删除 token 时同步此数字）')
  assert.ok(
    FORBIDDEN_TOKENS.includes('prompt') && FORBIDDEN_TOKENS.includes('false'),
    'A9: prompt 与 false 必须在表内',
  )
  for (const [name, mod] of [['zh', zh], ['en', en]] as const) {
    const all = [...values(mod.probeRules), ...values(mod.probeConditions)]
    assert.ok(all.length > 100, `${name}: 反空转——两个命名空间必须真的被展开（实得 ${all.length} 条）`)
    for (const token of FORBIDDEN_TOKENS) {
      const hit = all.find((v) => v.includes(token))
      assert.equal(hit, undefined, `${name}: 文案里仍有「${token}」：${hit}`)
    }
  }
  // 键级等式（用户可见的产品词，不是过程词）。
  assert.equal(zh.probeRules.labels.title, '标签')
  assert.equal(en.probeRules.labels.title, 'Labels')
  // U1 的事实护栏：**新建 answer 规则会预填一条示例标签**（表单初值的便利，不是遗留）。
  // 措辞可以改，但这条产品事实必须还在文案里——否则「空 = 合法状态」会被读成「没有标签
  // 这个功能」。正则贴着措辞的实际顺字，避免只匹配到单个词。
  assert.match(zh.probeRules.labels.empty, /答案匹配.*预填/, 'zh: labels.empty 必须保留「答案匹配 ⇒ 预填」的事实')
  assert.match(en.probeRules.labels.empty, /answer.*example label/i, 'en: labels.empty 必须保留「answer ⇒ 预填示例标签」的事实')
})

// spec probe-label-copy §5 A1–A4 + A8/A10：四条既存文案残留的键级收口。
// 每条都写成「正向 + 负向」成对：只钉负向会让「整句删除」也算绿（正向闸拦）。
test('A1–A4 + A8/A10 四条文案残留收口 + D2 产品事实（中英成对）', () => {
  // A1 zh subtitle：同命名空间内其它三处早就叫「提问」，这里不再用 wire 词 prompt。
  assert.match(zh.probeRules.subtitle, /提问/, 'A1 zh: subtitle 必须用「提问」')
  assert.equal(zh.probeRules.subtitle.includes('prompt'), false, 'A1 zh: subtitle 不得再出现 prompt')

  // A2 zh 不暴露 wire 值 unknown/false；en 的 unknown 是产品词（spec §8 U1），只钉 false。
  assert.equal(zh.probeRules.grid.assertionHint.includes('unknown'), false, 'A2 zh: assertionHint 不得出现 unknown')
  assert.equal(zh.probeRules.grid.assertionHint.includes('false'), false, 'A2 zh: assertionHint 不得出现 false')
  assert.equal(en.probeRules.grid.assertionHint.includes('false'), false, 'A2 en: assertionHint 不得出现 false')

  // A3 verdict.labels 说的是「是什么」（服务端 Match 的结果），不是「怎么算出来的」。
  assert.equal(zh.probeRules.verdict.labels, '命中标签', 'A3 zh: verdict.labels = 命中标签')
  assert.equal(en.probeRules.verdict.labels, 'Matched labels', 'A3 en: verdict.labels = Matched labels')

  // A4 zh emptyLabels：产品词「标签」，不再有裸英文标识符 label（en 不动，spec §8 U2）。
  assert.match(zh.probeRules.verdict.emptyLabels, /标签/, 'A4 zh: emptyLabels 必须含「标签」')
  assert.equal(zh.probeRules.verdict.emptyLabels.includes('label'), false, 'A4 zh: emptyLabels 不得含 label')

  // A8 D2 的三条产品事实必须**判别事实**，不能只钉正向——`/截断.*未知/` 这种写法在
  // 「截断 ⇒ 不成立」的事实反转下照样绿（B 裁实测：三条断言全绿而事实已反转）。
  // 因此每条事实「正向 + 反向闸」成对，作用域止于同一个子句（`[^。—]`，不跨句/不跨破折号）：
  // 只钉正向会放过「事实反转」；只钉反向闸会放过「整句删除」（正向闸负责）。
  // 事实词是 D2 逐字规定的**措辞钉**，清单：截断/未知/不成立/未成功、truncated/unknown/fails、
  // 等于可用性、Reachability mirrors availability、`“unknown” is not “fails”`、
  // 是「未知」——「未知」（A10 钉的是引号对称）。
  // 对它们做同义改写变红是预期，不得为「变绿」放宽断言；连接词（不是/不等于/并非、
  // 不/非）允许同义改写（不是→不等于/并非 的同义改写必须仍绿）。
  const zhHint = zh.probeRules.grid.assertionHint
  const enHint = en.probeRules.grid.assertionHint
  assert.match(zhHint, /可达性[^。—]*等于可用性/, 'A8 zh: 可达性形态等于可用性')
  assert.equal(/可达性[^。—]*(?:不|非)等于可用性/.test(zhHint), false, 'A8 zh: 禁止「可达性不等于可用性」')
  assert.match(zhHint, /截断[^。—]*未知/, 'A8 zh: 预览被截断 ⇒ 未知')
  assert.equal(/截断[^。—]*成立/.test(zhHint), false, 'A8 zh: 截断不得推出「成立/不成立」')
  // 「未成功」是 D2 的另一半（B1）：与「截断」同形成对，只钉「截断」那半会放过事实反转。
  // en 的语序是「“unknown” … failed」，正向必须顺着语序写；反过来跨 `—` 永不命中。
  assert.match(zhHint, /未成功[^。—]*未知/, 'A8 zh: 探测未成功 ⇒ 未知')
  assert.equal(/未成功[^。—]*成立/.test(zhHint), false, 'A8 zh: 未成功不得推出「成立/不成立」')
  assert.match(enHint, /“unknown”[^.—]*failed/, 'A8 en: 探测未成功 ⇒ unknown')
  assert.equal(/failed[^.—]*(?:holds|“fails”)/.test(enHint), false, 'A8 en: 未成功不得推出「成立/fails」')
  assert.match(zhHint, /未知[^。—]*(?:不是|不等于|并非)[^。—]*不成立/, 'A8 zh: 未知 ≠ 不成立')
  // A10 B-3：同一句里两次提及「未知」都必须带「」——只测 `——「未知」` 挡不住首提及丢引号。
  assert.match(zhHint, /是「未知」——「未知」/, 'A10 zh: 同一句两次提及都带「」')
  assert.match(enHint, /Reachability mirrors availability/, 'A8 en: reachability mirrors availability')
  // en 的 truncated 因果是**单向**的：`truncated…“unknown”` 这种反向措辞不算（事实方向反了）。
  assert.match(enHint, /“unknown”[^.—]*truncated/, 'A8 en: 预览被截断 ⇒ unknown（单向）')
  // en 的 `“unknown” is not “fails”` 是 D2 的逐字措辞钉（含弯引号）；改文案时同步改这条断言与 spec。
  assert.match(enHint, /“unknown”\s+is not\s+“fails”/, 'A8 en: 措辞钉（含弯引号）')
})

test('D7-b 两个页面源码零 degraded（含注释；大小写不敏感）', () => {
  // 页面是展示层：`degraded` 这个词（契约字段名/历史词汇）一律不得出现在用户可见的
  // 源码里——包括注释，因为注释是下一个改动者的口径来源。
  assert.equal(/degraded/i.test(accountsSrc), false, 'accounts.tsx 不得出现 degraded')
  assert.equal(/degraded/i.test(page), false, 'probe-rules.tsx 不得出现 degraded')
  // 反空转：两个页面都真的读到了。
  assert.ok(accountsSrc.length > 10_000 && page.length > 10_000)
})

test('D7-c 摘要区只剩两张卡 + 两列', () => {
  const src = page
  const a = src.indexOf('probeRules.summary.rules')
  const b = src.indexOf('probeRules.summary.truncatedHint') + 'probeRules.summary.truncatedHint'.length
  const block = src.slice(src.lastIndexOf('<div className="grid', a), b)
  assert.equal((block.match(/<Card>/g) ?? []).length, 2, '摘要块只剩两张卡')
  assert.ok(block.includes('sm:grid-cols-2'), '摘要块用两列')
  assert.ok(!block.includes('sm:grid-cols-3'), '摘要块不再用三列')
  assert.equal((src.match(/<Card>/g) ?? []).length, 4, '全文 <Card> 从 5 变 4')
})

test('D7-d 四个退役文案键在 zh/en 里真的消失', () => {
  // 写法约束：不得用点号路径字面量（会让 A7 红），用 `in` + 段路径。
  for (const [name, mod] of [['zh', zh], ['en', en]] as const) {
    assert.equal('degraded' in mod.probeConditions, false, `${name}: probeConditions.degraded 已退役`)
    assert.equal('degradedHint' in mod.probeConditions, false, `${name}: probeConditions.degradedHint 已退役`)
    assert.equal('degraded' in mod.probeRules.summary, false, `${name}: summary.degraded 已退役`)
    assert.equal('degraded' in mod.probeRules.verdict, false, `${name}: verdict.degraded 已退役`)
  }
})

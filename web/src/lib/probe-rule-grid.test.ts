// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// probe-rule-grid.test.ts —— 钉住「哪种失败亮红灯」的口径。
//
// 这是本页唯一有语义的地方：如果前端自己比较 consecutive_answer_failures 与某个阈值，
// 它就与后端成了两个真值源（改后端不改前端 ⇒ 格子颜色撒谎）。因此这里钉的是
// 「只读事实 + 只读后端派生的 degraded」而不是「自己算」。
//
// 契约面（spec probe-facts-only §4.3 / §8.3 #7）：`outcome`/`reason` 已从
// `ProbeRuleState` 删除，格子颜色只能由 `assertion_status` + `preview_truncated`
// 表达；阈值是**规则级**输入（1..100，缺省 3，非 answer 恒 0）。

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'

import {
  DEFAULT_DEGRADED_THRESHOLD,
  MAX_DEGRADED_THRESHOLD,
  MIN_DEGRADED_THRESHOLD,
  cellTone,
  cellToneClass,
  cellToneLabelKey,
  countDegraded,
  degradedThresholdInvalid,
  degradedThresholdRequired,
  groupStatesByAccount,
  truncationShare,
} from './probe-rule-grid.ts'

// 一个「健康格」的事实基线：断言成立、没有截断、不降智。各用例只改自己关心的那一位，
// 这样「判据到底看了什么」在测试里是一目了然的（不是靠堆字段碰运气）。
const PASS_CELL = { assertion_status: 'true', preview_truncated: false, degraded: false } as const

test('assertion_status=true 恒为绿档（不论其它事实位怎么变）', () => {
  assert.equal(cellTone(PASS_CELL), 'pass')
  // 截断位残留（理论上不可达）也不该把健康格染成灰：pass 先判。
  assert.equal(cellTone({ ...PASS_CELL, preview_truncated: true }), 'pass')
})

test('assertion_status=false 是红灯（模型答了但答错，唯一驱动降智）', () => {
  assert.equal(cellTone({ assertion_status: 'false', preview_truncated: false, degraded: false }), 'answer-fail')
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
    // assertion_status / preview_truncated / degraded 是 cellTone 读的全部三位；
    // error_class 只在注释里出现，前端口径**不得**再按它分流（那是第二份判据）。
    assertion_status: 'false',
    preview_truncated: false,
    degraded: false,
  } as const
  assert.equal(cellTone(reachabilityDeterministicFailure), 'answer-fail',
    'reachability 的确定性失败必须是红灯（相对 0008..0010 的琥珀是有意变更）')
})

test('degraded 是红灯（后端按行所属规则的阈值派生，前端不自己算）', () => {
  assert.equal(cellTone({ assertion_status: 'false', preview_truncated: false, degraded: true }), 'answer-fail')
})

test('assertion_status=unknown 且未截断是琥珀（凭据/限流/超时：模型质量未知）', () => {
  assert.equal(cellTone({ assertion_status: 'unknown', preview_truncated: false, degraded: false }), 'no-answer')
})

test('preview_truncated 是灰档（我们主动丢数据，不是账号的错）', () => {
  assert.equal(cellTone({ assertion_status: 'unknown', preview_truncated: true, degraded: false }), 'truncated')
  // 截断与「答错」理论不同时出现（后端截断即判 unknown），残留时灰档仍优先于红灯。
  assert.equal(cellTone({ assertion_status: 'false', preview_truncated: true, degraded: false }), 'truncated')
})

test('degraded 优先于事实分歧：降智格永远是红灯', () => {
  // 可达形态：上一轮答错到阈值（degraded=true），本轮超时（assertion_status=unknown）。
  // 若先判事实，这一格会退回琥珀，把「已降智」这个唯一结论藏起来。
  assert.equal(cellTone({ assertion_status: 'unknown', preview_truncated: false, degraded: true }), 'answer-fail')
  assert.equal(cellTone({ assertion_status: 'unknown', preview_truncated: true, degraded: true }), 'answer-fail')
})

test('每档都有独立的样式与 i18n key（不会两档撞色/撞词）', () => {
  const tones = ['pass', 'answer-fail', 'truncated', 'no-answer'] as const
  const classes = new Set(tones.map(cellToneClass))
  const keys = new Set(tones.map(cellToneLabelKey))
  assert.equal(classes.size, tones.length, '每档的 CSS 类必须不同')
  assert.equal(keys.size, tones.length, '每档的 i18n key 必须不同')
  for (const k of keys) assert.match(k, /^grid\./)
})

test('countDegraded 只看 degraded 布尔', () => {
  assert.equal(
    countDegraded([{ degraded: true }, { degraded: false }, { degraded: true }]),
    2,
  )
  assert.equal(countDegraded([]), 0)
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

test('degraded 阈值：只有 answer 形态需要（其余 kind 恒发 0）', () => {
  assert.equal(degradedThresholdRequired('answer'), true)
  assert.equal(degradedThresholdRequired('reachability'), false)
  assert.equal(degradedThresholdRequired('latency'), false)
  // 契约常量与后端 domain 同值（0010 的 DEFAULT 3 / CHECK 1..100）。
  assert.equal(DEFAULT_DEGRADED_THRESHOLD, 3)
  assert.equal(MIN_DEGRADED_THRESHOLD, 1)
  assert.equal(MAX_DEGRADED_THRESHOLD, 100)
})

test('degraded 阈值值域：answer 形态 1..100 的整数，越界/空/非整数都拦', () => {
  assert.equal(degradedThresholdInvalid('answer', '1'), false)
  assert.equal(degradedThresholdInvalid('answer', '3'), false)
  assert.equal(degradedThresholdInvalid('answer', '100'), false)
  assert.equal(degradedThresholdInvalid('answer', ' 7 '), false, '首尾空格不算非法输入')
  assert.equal(degradedThresholdInvalid('answer', '0'), true, '0 = 非 answer 的取值，answer 上越界')
  assert.equal(degradedThresholdInvalid('answer', '101'), true)
  assert.equal(degradedThresholdInvalid('answer', '-1'), true)
  assert.equal(degradedThresholdInvalid('answer', ''), true, '留空不得静默变成缺省 3')
  assert.equal(degradedThresholdInvalid('answer', '3.5'), true)
  assert.equal(degradedThresholdInvalid('answer', 'abc'), true)
  // 非 answer 形态输入框被禁用、写面恒发 0 ⇒ 不存在可校验的输入。
  assert.equal(degradedThresholdInvalid('latency', ''), false)
  assert.equal(degradedThresholdInvalid('reachability', '999'), false)
})

test('groupStatesByAccount 按账号聚行并按 ruleId 稳定排序', () => {
  const states = [
    { account_id: 2, rule_id: 5 },
    { account_id: 1, rule_id: 9 },
    { account_id: 1, rule_id: 3 },
  ] as never[]
  const grouped = groupStatesByAccount(states)
  assert.deepEqual([...grouped.keys()].sort((a, b) => a - b), [1, 2])
  assert.deepEqual(
    grouped.get(1)!.map((s) => s.rule_id),
    [3, 9],
    '列序必须稳定，否则同一账号的格子颜色会随刷新跳动',
  )
})

// ============================================================================
// probe-rules.tsx 源码 tripwire（本项目无 jsdom/RTL，组件形状只能钉在源码上）
// ============================================================================
//
// 这一节守的是「已删字段是否真的从页面上消失了」与「新字段是否真的接上了」——
// 两者都是 tsc 只能部分覆盖的：`verdict?.outcome ?? '-'` 这类读法删掉类型就会报错，
// 但「读的是不是事实列」只有源码能表达。

const page = readFileSync(new URL('../pages/probe-rules.tsx', import.meta.url), 'utf8')

test('页面不再读已删的 outcome/reason（状态格与测试弹窗两面）', () => {
  for (const re of [/cell\.reason\b/, /cell\.outcome\b/, /verdict\?\.outcome\b/, /verdict\?\.reason\b/]) {
    assert.equal(re.test(page), false, `页面仍在读 ${re}：outcome/reason 已从 ProbeRuleState 删除`)
  }
  assert.equal(/t\('probeRules\.verdict\.(outcome|reason|emptyReason)'\)/.test(page), false,
    'verdict 的 outcome/reason/emptyReason 文案已退役')
})

test('测试弹窗改读事实列（availability/assertion/preview_truncated/degraded）', () => {
  // `v` 是 verdict 的局部别名（`const v = result.verdict`）：先锚住这层别名，否则
  // 下面四条断言可能在读别的对象。
  assert.match(page, /const v = result\.verdict/, '测试回执必须从 verdict 读事实')
  assert.match(page, /v\?\.availability_status/, 'verdict 必须展示可用性事实')
  assert.match(page, /v\?\.assertion_status/, 'verdict 必须展示断言事实')
  assert.match(page, /v\?\.preview_truncated/, 'verdict 必须展示截断事实')
  assert.match(page, /v\?\.degraded/, 'verdict 的降智标记读服务端派生值')
  assert.match(page, /v\?\.error_class/, 'verdict 的错误面必须来自事实列')
  assert.match(page, /v\?\.status_code/, 'verdict 的 HTTP 状态必须来自事实列')
  assert.equal(/consecutive_answer_failures\s*>=/.test(page), false, '前端不得复制降智阈值')
})

test('表单接上 degraded_threshold：answer 启用、其余 kind 禁用并恒发 0', () => {
  assert.match(page, /degraded_threshold:/, 'toBody 必须发 degraded_threshold')
  assert.match(page, /disabled=\{!degradedThresholdRequired\(form\.kind\)\}/, '非 answer 形态必须禁用输入')
  assert.match(page, /degradedThresholdInvalid\(form\.kind,/, '阈值非法时必须拦住保存')
  assert.match(page, /t\('probeRules\.fields\.degradedThreshold'\)/, '阈值需要有文案')
  assert.match(page, /t\('probeRules\.fields\.degradedThresholdInvalid'\)/, '校验失败文案必须走 i18n')
  assert.match(page, /DEFAULT_DEGRADED_THRESHOLD/, '缺省值必须来自契约常量（= 3），不在页面里写死')
})

test('状态格的降智徽标读 degraded（服务端派生值），且截断占比读 preview_truncated', () => {
  assert.match(page, /cell\.degraded/, '降智徽标必须读服务端派生的 degraded')
  assert.match(page, /truncationShare\(states\)/, '页头占比必须走同一份纯函数')
  assert.match(page, /t\('probeRules\.summary\.truncatedHint'\)/, '分子/分母定义必须写进 i18n 并渲染')
})

// ============================================================================
// 阈值常量 ↔ 迁移 0010 的跨语言锚（P6 评审 A-M4）
// ============================================================================

test('阈值常量与迁移 0010 的列定义同源（DEFAULT 3 / BETWEEN 1 AND 100）', () => {
  // 1 / 3 / 100 在仓库里是**三份**数字：`domain.ProbeDefault/MaxDegradedThreshold`、
  // 0010 的列 DEFAULT + 双向 CHECK、本文件的表单常量。前两份有 `TestProbeThresholdDefaults`
  // 互锚，前端这一份此前只靠「常量等于字面量」自证——把 0010 改成 `DEFAULT 5` 或
  // `BETWEEN 2 AND 50`，前端会静默沿用旧边界（表单放行 1、服务端 400），全仓不红。
  // 因此这里直接读 SQL（本项目 `node --test` 已有读源码做 tripwire 的先例）。
  const sql = readFileSync(
    new URL('../../../internal/db/migrate/migrations/0010_probe_rule_threshold.up.sql', import.meta.url),
    'utf8',
  )
  // 注释里有同款措辞（③ 的解释把上下界写成了「1..100」），先剔注释再匹配：
  // 门禁只看真实 DDL，一句注释不该让边界漂移静默通过。
  const ddl = sql.replace(/--[^\n]*/g, '')
  const addColumn = /ADD COLUMN degraded_threshold integer NOT NULL DEFAULT (\d+);/.exec(ddl)
  const check = /CHECK \(\(kind = 'answer' AND degraded_threshold BETWEEN (\d+) AND (\d+)\)/.exec(ddl)
  assert.ok(addColumn, '0010 必须仍以单行 `ADD COLUMN degraded_threshold integer NOT NULL DEFAULT n` 加列')
  assert.ok(check, "0010 必须仍带 `kind = 'answer' AND degraded_threshold BETWEEN a AND b` 的双向 CHECK")
  assert.equal(Number(addColumn[1]), DEFAULT_DEGRADED_THRESHOLD,
    '表单缺省值必须等于列 DEFAULT（0010 是唯一的库侧事实）')
  assert.equal(Number(check[1]), MIN_DEGRADED_THRESHOLD, '表单下界必须等于 CHECK 下界')
  assert.equal(Number(check[2]), MAX_DEGRADED_THRESHOLD, '表单上界必须等于 CHECK 上界')
})

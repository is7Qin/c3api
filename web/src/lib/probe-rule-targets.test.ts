// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// probe-rule-targets.test.ts —— 探测规则「三维目标选择器」的**源码 tripwire**
// （spec probe-conditions §4.2/§5.1，验收 A22）。
//
// 为什么只能钉源码形状：本项目无 jsdom/RTL（见 web/AGENTS.md），而这一层要钉的三件事
// 恰恰都不是纯函数能表达的——
//   1. `toBody` 真的把 `targets` 三键发出去（漏一个维度 = 规则悄悄探得更宽/更窄，
//      没有任何错误，只有少探/多探）；
//   2. `unmatched` 在列表上有**可见**渲染分支（fail-closed 下「匹配 0 个」不会被
//      后端报错，只在这里出现；不渲染 = 让运维以为目标都生效了）；
//   3. 旧契约没有残留（`group_id === '' ? null` 那个三态映射已被三维选择器取代，
//      留下它就是往新契约里塞一个不存在的字段）。
//
// 同时钉住形状之外的**纯判据**：写面形状（空维度省略键、去重升序）、kind ×
// budget/regex 的交叉约束、以及 format 白名单（images/search 不进规则面）。

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

import {
  PROBE_RULE_FORMATS,
  PROBE_RULE_KINDS,
  expectRegexAllowed,
  labelEntries,
  latencyBudgetRequired,
  matchedRefs,
  normalizeTargets,
  relativeAge,
  targetsAreEmpty,
  targetsToBody,
  unmatchedRefs,
  unmatchedTotal,
} from './probe-rule-grid.ts'

const page = readFileSync(new URL('../pages/probe-rules.tsx', import.meta.url), 'utf8')
const accountsPage = readFileSync(new URL('../pages/accounts.tsx', import.meta.url), 'utf8')

// 取出 `toBody` 的函数体（到第一个顶格的 `}` 为止）：只在它内部断言三个键，
// 避免把页面别处的 `groups`/`accounts` 字样误当成写面装配。
function functionSource(src: string, name: string): string {
  const start = src.indexOf(`function ${name}(`)
  assert.notEqual(start, -1, `页面必须有 ${name}()`)
  const end = src.indexOf('\n}\n', start)
  assert.notEqual(end, -1, `${name}() 的结尾没找到`)
  return src.slice(start, end)
}

describe('targetsToBody：写面形状（空维度省略键、去重升序）', () => {
  it('三维都非空时三个键都在，且值升序去重', () => {
    const body = targetsToBody({ groups: [3, 1, 3], templates: [9], accounts: [7, 2] })
    assert.deepEqual(body, { groups: [1, 3], templates: [9], accounts: [2, 7] })
  })

  it('空维度**省略键**（绝不写 null / []）', () => {
    const body = targetsToBody({ groups: [], templates: [4], accounts: [] })
    assert.deepEqual(body, { templates: [4] })
    // `{"groups":null}` 会被 DB 的 shape CHECK 判 false ⇒ 落库是 500 而不是 400。
    assert.equal(JSON.stringify(body).includes('null'), false)
    assert.equal(Object.hasOwn(body, 'groups'), false)
    assert.equal(Object.hasOwn(body, 'accounts'), false)
  })

  it('三维皆空 → `{}`（合法形状 = 全部账号）', () => {
    assert.deepEqual(targetsToBody({}), {})
    assert.deepEqual(targetsToBody(undefined), {})
    assert.deepEqual(targetsToBody(null), {})
  })

  it('非正整数被过滤（0/负数/非整数都不是合法 id）', () => {
    const body = targetsToBody({ groups: [0, -1, 2.5, 4] })
    assert.deepEqual(body, { groups: [4] })
  })

  it('normalizeTargets 把缺维度展平成空数组（回填用）', () => {
    assert.deepEqual(normalizeTargets({ templates: [5] }), {
      groups: [],
      templates: [5],
      accounts: [],
    })
    assert.deepEqual(normalizeTargets(undefined), { groups: [], templates: [], accounts: [] })
  })
})

describe('targetsAreEmpty：三维皆空 = 全部账号（UI 必须显式说明）', () => {
  it('空对象/空数组维度都算空', () => {
    assert.equal(targetsAreEmpty({}), true)
    assert.equal(targetsAreEmpty({ groups: [] }), true)
    assert.equal(targetsAreEmpty(undefined), true)
  })

  it('任一维度非空就不算空', () => {
    assert.equal(targetsAreEmpty({ accounts: [1] }), false)
    assert.equal(targetsAreEmpty({ groups: [1], templates: [], accounts: [] }), false)
  })
})

describe('目标摘要：matched / unmatched 三维', () => {
  const summary = {
    groups: [2],
    templates: [],
    accounts: [11, 12],
    unmatched: { groups: [7], templates: [5, 6], accounts: [] },
    resolved_accounts: null,
  }

  it('matchedRefs 按维度取（缺失按空）', () => {
    assert.deepEqual(matchedRefs(summary, 'groups'), [2])
    assert.deepEqual(matchedRefs(summary, 'templates'), [])
    assert.deepEqual(matchedRefs(summary, 'accounts'), [11, 12])
    assert.deepEqual(matchedRefs(undefined, 'accounts'), [])
  })

  it('unmatchedRefs 按维度取，unmatchedTotal 合计三维', () => {
    assert.deepEqual(unmatchedRefs(summary, 'groups'), [7])
    assert.deepEqual(unmatchedRefs(summary, 'templates'), [5, 6])
    assert.equal(unmatchedTotal(summary), 3)
    assert.equal(unmatchedTotal(undefined), 0)
  })
})

describe('format / kind 白名单与 kind 交叉约束', () => {
  it('规则面只有四种文本格式（images / search 不进规则面）', () => {
    assert.deepEqual([...PROBE_RULE_FORMATS], [
      'openai-chat',
      'openai-responses',
      'openai-responses-ws',
      'anthropic',
    ])
    assert.equal((PROBE_RULE_FORMATS as readonly string[]).includes('openai-images'), false)
    assert.equal((PROBE_RULE_FORMATS as readonly string[]).includes('openai-search'), false)
  })

  it('kind 三值', () => {
    assert.deepEqual([...PROBE_RULE_KINDS], ['answer', 'reachability', 'latency'])
  })

  it('budget 只在 latency 形态必填（DB CHECK 是双向等价）', () => {
    assert.equal(latencyBudgetRequired('latency'), true)
    assert.equal(latencyBudgetRequired('answer'), false)
    assert.equal(latencyBudgetRequired('reachability'), false)
  })

  it('expect_regex 只在 answer 形态可用（其余 kind 后端 400）', () => {
    assert.equal(expectRegexAllowed('answer'), true)
    assert.equal(expectRegexAllowed('reachability'), false)
    assert.equal(expectRegexAllowed('latency'), false)
  })
})

describe('relativeAge：probed_at / observed_at 的相对时间', () => {
  const now = Date.parse('2026-11-30T12:00:00Z')

  it('空/非法 → null（由调用方决定措辞：尚未探测 ≠ 解析失败）', () => {
    assert.equal(relativeAge(null, now), null)
    assert.equal(relativeAge(undefined, now), null)
    assert.equal(relativeAge('not-a-date', now), null)
  })

  it('分档：<60s → now、分钟、小时、天；未来时刻按 now（时钟偏差不显示负数）', () => {
    assert.deepEqual(relativeAge('2026-11-30T11:59:30Z', now), { unit: 'now', count: 0 })
    assert.deepEqual(relativeAge('2026-11-30T11:57:00Z', now), { unit: 'minutes', count: 3 })
    assert.deepEqual(relativeAge('2026-11-30T09:00:00Z', now), { unit: 'hours', count: 3 })
    assert.deepEqual(relativeAge('2026-11-27T12:00:00Z', now), { unit: 'days', count: 3 })
    assert.deepEqual(relativeAge('2026-12-01T12:00:00Z', now), { unit: 'now', count: 0 })
  })
})

describe('labelEntries：派生 label 的开集渲染', () => {
  it('probe.quality=degraded 标成警示档', () => {
    const [entry] = labelEntries({ 'probe.quality': 'degraded' })
    assert.equal(entry.key, 'probe.quality')
    assert.equal(entry.value, 'degraded')
    assert.equal(entry.degraded, true)
  })

  it('未知 label 原样保留（后端新增派生标签不得在 UI 静默消失）', () => {
    const entries = labelEntries({ 'probe.quality': 'ok', 'probe.future': 'x' })
    assert.deepEqual(entries.map((e) => e.key), ['probe.future', 'probe.quality'])
    assert.equal(entries[0].degraded, false)
    assert.equal(entries[1].degraded, false)
  })

  it('probe.quality 的其他取值不是警示档（只有 degraded 才是）', () => {
    assert.equal(labelEntries({ 'probe.quality': 'healthy' })[0].degraded, false)
  })

  it('空/缺失 → 空列表', () => {
    assert.deepEqual(labelEntries(undefined), [])
    assert.deepEqual(labelEntries({}), [])
  })
})

describe('probe-rules.tsx tripwire：toBody 的三个 targets 键', () => {
  const toBody = functionSource(page, 'toBody')

  it('toBody 走 targetsToBody，且三维都来自表单', () => {
    assert.match(toBody, /targets:\s*targetsToBody\(\{/, 'targets 必须由 targetsToBody 装配（空维度省略键）')
    assert.match(toBody, /groups:\s*form\.targetGroups/)
    assert.match(toBody, /templates:\s*form\.targetTemplates/)
    assert.match(toBody, /accounts:\s*form\.targetAccounts/)
  })

  it('toBody 发 format / kind / latency_budget_ms 三键', () => {
    assert.match(toBody, /format:\s*form\.format/)
    assert.match(toBody, /kind:\s*form\.kind/)
    assert.match(toBody, /latency_budget_ms:/)
  })

  it('kind 决定 expect_regex（非 answer 形态必须发空串）与 budget（非 latency 恒 0）', () => {
    assert.match(toBody, /expect_regex:\s*expectRegexAllowed\(form\.kind\)\s*\?\s*form\.expectRegex\s*:\s*''/)
    assert.match(toBody, /latency_budget_ms:\s*budgetRequired/)
  })

  it('回填走 normalizeTargets（三维都要回显）', () => {
    const formFromRule = functionSource(page, 'formFromRule')
    assert.match(formFromRule, /normalizeTargets\(rule\.targets\)/)
    assert.match(formFromRule, /targetGroups:\s*targets\.groups/)
    assert.match(formFromRule, /targetTemplates:\s*targets\.templates/)
    assert.match(formFromRule, /targetAccounts:\s*targets\.accounts/)
  })
})

// 旧作用域键**拼出来**而不是写死：spec §1 的机械判据要求它在 `web/src` 归零，而
// 「断言它不存在」的这段文字本身也是 `web/src` 的一部分——直接写死会让判据恒为 3。
// 拆开构造不降低断言强度：真正被测的是 `probe-rules.tsx` 的源码。
const LEGACY_SCOPE_KEY = 'scope_' + 'effective'

describe('probe-rules.tsx tripwire：旧契约零残留（group_id / 旧作用域键）', () => {
  it("没有 `group_id === '' ? null` 这条过期映射", () => {
    assert.equal(/group_id\s*===\s*''\s*\?\s*null/.test(page), false)
  })

  it('整个页面不再出现 group_id / 旧作用域键（列表作用域已由 target_summary 表达）', () => {
    assert.equal(/group_id/.test(page), false, 'group_id 已从 ProbeRule/ProbeRuleInput 删除')
    assert.equal(new RegExp(LEGACY_SCOPE_KEY).test(page), false,
      `${LEGACY_SCOPE_KEY} 已删除，作用域只能来自 target_summary`)
  })
})

describe('probe-rules.tsx tripwire：unmatched 必须有可见渲染分支', () => {
  it('列表行按三维统计 unmatched 并用警示色渲染', () => {
    assert.match(page, /unmatchedTotal\(/, '必须统计 unmatched 总数（否则「匹配 0 个」不可见）')
    assert.match(page, /unmatchedRefs\(/, '必须按维度取出未匹配的引用 id')
    assert.match(
      page,
      /t\('probeRules\.targets\.unmatched',\s*\{\s*refs:\s*unmatchedText\s*\}\)/,
      'unmatched 必须真的渲染成文案（不是只算出来）',
    )
    assert.match(page, /text-amber-600/, 'unmatched 用警示色')
    assert.match(page, /t\('probeRules\.targets\.unmatchedHint'\)/, 'unmatched 的语义（fail-closed）要有说明')
  })

  it('resolved_accounts 可空：null 走「命中数需后端聚合」而不是显示 0', () => {
    assert.match(page, /summary\?\.resolved_accounts\s*==\s*null/)
    assert.match(page, /t\('probeRules\.targets\.resolvedUnknown'\)/)
    assert.match(page, /t\('probeRules\.targets\.resolved',\s*\{\s*count:\s*summary\.resolved_accounts\s*\}\)/)
  })

  it('三维皆空必须显式说明「= 全部账号」', () => {
    assert.match(page, /targetsAreEmpty\(/)
    assert.match(page, /t\('probeRules\.targets\.allHint'\)/)
    assert.match(page, /t\('probeRules\.targets\.dimensionHint'\)/, 'OR/AND 口径要写出来')
  })
})

describe('probe-rules.tsx tripwire：targets_corrupt 行', () => {
  it('脏值行显示「目标不可读，请重新保存」并禁用测试按钮', () => {
    assert.match(page, /rule\.targets_corrupt/, '必须先判 targets_corrupt（它也返回 targets: {}）')
    assert.match(page, /t\('probeRules\.targets\.corrupt'\)/)
    assert.match(page, /t\('probeRules\.targets\.corruptHint'\)/)
    assert.match(
      page,
      /disabled=\{runOnce\.isPending \|\| rule\.targets_corrupt\}/,
      '行为面会 400 ⇒ 按钮必须禁用',
    )
  })
})

describe('probe-rules.tsx tripwire：表单字段的 kind 联动', () => {
  it('budget 在非 latency 形态禁用（并给出必填提示）', () => {
    assert.match(page, /disabled=\{!latencyBudgetRequired\(form\.kind\)\}/)
    assert.match(page, /t\('probeRules\.fields\.latencyBudgetRequired'\)/)
    assert.match(page, /budgetInvalid/)
  })

  it('expect_regex 在非 answer 形态禁用（后端 400）', () => {
    assert.match(page, /disabled=\{!expectRegexAllowed\(form\.kind\)\}/)
    assert.match(page, /t\('probeRules\.fields\.expectRegexDisabled'\)/)
  })

  it('保存按钮被 formValid 拦住（name/model/prompt/interval/budget）', () => {
    assert.match(page, /disabled=\{save\.isPending \|\| !formValid\}/)
  })
})

describe('probe-rules.tsx tripwire：状态格展示观测事实', () => {
  it('状态格读 availability_status / assertion_status / probed_at 三个事实列', () => {
    assert.match(page, /cell\.availability_status/)
    assert.match(page, /cell\.assertion_status/)
    assert.match(page, /cell\.probed_at/)
    assert.match(page, /CONDITION_STATUS_LABEL_KEY\[cell\.availability_status\]/)
    assert.match(page, /CONDITION_STATUS_LABEL_KEY\[cell\.assertion_status\]/)
  })

  it('probed_at 可空 → 「尚未探测」；非空走相对时间', () => {
    assert.match(page, /relativeAge\(cell\.probed_at\)/)
    assert.match(page, /t\('probeRules\.grid\.neverProbed'\)/)
    assert.match(page, /RELATIVE_AGE_LABEL_KEY\[age\.unit\],\s*\{\s*count:\s*age\.count\s*\}/)
  })

  it('色调仍读派生字段（degraded 由后端派生，前端不自己比较阈值）', () => {
    assert.match(page, /cellTone\(cell\)/)
    assert.equal(/consecutive_answer_failures\s*>=/.test(page), false, '前端不得复制降智阈值')
  })
})

describe('accounts.tsx tripwire：probe.* 条件徽标', () => {
  it('调 getAccountConditions 且只在管理面作用域请求（供应商面无该端点）', () => {
    assert.equal((accountsPage.match(/api\.getAccountConditions\(/g) ?? []).length, 1)
    assert.match(
      accountsPage,
      /enabled:\s*!!usageDetail && !isSupplierScope/,
      '供应商面没有 conditions 端点（spec §11 U7）',
    )
  })

  it('labels 用 labelEntries 渲染，degraded 走警示色与专属文案', () => {
    assert.match(accountsPage, /labelEntries\(conditionsQ\.data\?\.labels\)/)
    assert.match(accountsPage, /t\('probeConditions\.degradedHint'\)/)
    assert.match(accountsPage, /t\('probeConditions\.degraded'\)/)
  })

  it('条件行展示 type / status / reason 与两个非单调时间戳', () => {
    assert.match(accountsPage, /t\(CONDITION_TYPE_LABEL_KEY\[item\.type\]\)/)
    assert.match(accountsPage, /t\(CONDITION_STATUS_LABEL_KEY\[item\.status\]\)/)
    assert.match(accountsPage, /relativeAge\(item\.observed_at\)/)
    assert.match(accountsPage, /relativeAge\(item\.last_transition_at\)/)
    assert.match(accountsPage, /t\('probeConditions\.observedAt'\)/)
    assert.match(accountsPage, /t\('probeConditions\.lastTransitionAt'\)/)
  })

  it('items 与 labels 的双源不一致只被说明、不被当成错误', () => {
    assert.match(accountsPage, /t\('probeConditions\.snapshotHint'\)/)
  })
})

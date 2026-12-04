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
  mergeTargetId,
  normalizeTargets,
  parseTargetId,
  rankTargetCandidates,
  relativeAge,
  removeTargetId,
  targetDisplayName,
  targetPickerItems,
  targetsAreEmpty,
  targetsToBody,
  unmatchedRefs,
  unmatchedTotal,
} from './probe-rule-grid.ts'

const page = readFileSync(new URL('../pages/probe-rules.tsx', import.meta.url), 'utf8')
const accountsPage = readFileSync(new URL('../pages/accounts.tsx', import.meta.url), 'utf8')
const clientTs = readFileSync(new URL('./api/client.ts', import.meta.url), 'utf8')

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
  it('任何 label 都展开成同一个 chip 形状（key/value，无命中标记）', () => {
    const [entry] = labelEntries({ 'probe.quality': 'degraded' })
    assert.deepEqual(entry, { key: 'probe.quality', value: 'degraded' })
  })

  it('未知 label 原样保留（服务端新增派生标签不得在 UI 静默消失）', () => {
    const entries = labelEntries({ 'probe.quality': 'ok', 'probe.future': 'x' })
    assert.deepEqual(entries.map((e) => e.key), ['probe.future', 'probe.quality'])
    assert.deepEqual(entries.map((e) => e.value), ['x', 'ok'])
  })

  it('chip 只有 key/value 两个字段（命中不是字段，只是渲染点的边框）', () => {
    assert.deepEqual(Object.keys(labelEntries({ 'probe.quality': 'healthy' })[0]).sort(), ['key', 'value'])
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
      /disabled=\{runOnce\.isPending \|\| rule\.targets_corrupt \|\| rule\.labels_corrupt\}/,
      '行为面会 400 ⇒ 按钮必须禁用（targets/labels 是两个独立脏值位，任一不可读都不能跑）',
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

  it('色调仍读服务端派生值（labels 由后端派生，前端不自己比较阈值）', () => {
    assert.match(page, /cellTone\(cell\)/)
    assert.equal(/consecutive_answer_failures\s*>=/.test(page), false, '前端不得复制判据阈值')
    assert.equal(/cell\.degraded\b/.test(page), false, 'degraded 布尔已从契约删除（色调只看事实，label 是旁注）')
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

  it('labels 用 labelEntries 渲染成统一 chip（命中态高亮，无专属文案）', () => {
    assert.match(accountsPage, /labelEntries\(conditionsQ\.data\?\.labels\)/)
    // 账号页的 label 全部是命中态：统一 outline + 高亮边框，文案 `key=value`。
    assert.match(accountsPage, /variant="outline"[\s\S]{0,80}border-foreground\/40/)
    assert.match(accountsPage, /\{entry\.key\}=\{entry\.value\}/)
    // 按 label 分支的 tooltip / 专属措辞已退役（它们是「某个 label 比别的 label 特殊」
    // 的唯一实现，删掉才叫统一 chip）。
    assert.equal(/probeConditions\.degraded/.test(accountsPage), false, '按 label 分支的文案已删除')
    assert.equal(/entry\.degraded/.test(accountsPage), false, '页面不得按 label 分支')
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

// ============================================================================
// 选择器：**搜索即添加**（spec probe-labels-picker §4.5 第二段，验收 A13）
// ============================================================================
//
// 这一节的纯函数测试钉住四件事：裸 id 解析、合并去重、精确名优先、`#id` 回退；
// 后面的 tripwire 钉住组件形状：搜索参数（`name` + `limit: 20`）、防抖、chips、
// 删掉的「stale = 不在候选里」判据，以及「不写已删除」的用词纪律。

describe('parseTargetId：输入框里的裸 id（同 logs.tsx 的 parseLogFilterId 形态）', () => {
  it('纯数字 1..n 才合法（0/前导零/负数/带字/空都返回 null）', () => {
    assert.equal(parseTargetId('7'), 7)
    assert.equal(parseTargetId('  12  '), 12, '首尾空格不算非法输入')
    assert.equal(parseTargetId('0'), null)
    assert.equal(parseTargetId('007'), null, '前导零不是规范 id')
    assert.equal(parseTargetId('-3'), null)
    assert.equal(parseTargetId('3.5'), null)
    assert.equal(parseTargetId('abc'), null)
    assert.equal(parseTargetId(''), null)
  })
})

describe('已选集合的增删（选择器语义是集合，不是多重集）', () => {
  it('mergeTargetId 追加并去重、保序；removeTargetId 移除', () => {
    assert.deepEqual(mergeTargetId([], 3), [3])
    assert.deepEqual(mergeTargetId([3], 5), [3, 5], '新增的排在后面（chips 顺序 = 添加顺序）')
    assert.deepEqual(mergeTargetId([3, 5], 3), [3, 5], '重复添加不得变成多重集')
    assert.deepEqual(removeTargetId([3, 5], 3), [5])
    assert.deepEqual(removeTargetId([3], 9), [3])
    // 不可变：入参不得被就地改（表单状态是 immutability 语义）。
    const input = [1, 2]
    assert.notEqual(mergeTargetId(input, 3), input)
    assert.deepEqual(input, [1, 2])
  })
})

describe('rankTargetCandidates：候选去重 + 精确名优先（大小写不敏感）', () => {
  const candidates = [
    { id: 1, name: 'acct-10' },
    { id: 2, name: 'acct-1' },
    { id: 3, name: 'other' },
    { id: 2, name: 'acct-1' },
  ]

  it('按 id 去重（保留首次出现的顺序）', () => {
    assert.deepEqual(rankTargetCandidates(candidates, '').map((c) => c.id), [1, 2, 3])
  })

  it('精确名排第一（否则「名字即 id」的候选要翻页才看得到）', () => {
    assert.deepEqual(rankTargetCandidates(candidates, 'acct-1').map((c) => c.id), [2, 1, 3])
    assert.deepEqual(rankTargetCandidates(candidates, '  ACCT-1 ').map((c) => c.id), [2, 1, 3],
      '服务端 ILIKE 不敏感，排序也不该敏感')
  })
})

describe('targetPickerItems：合成「直接使用 id」项并过滤已选', () => {
  const candidates = [
    { id: 2, name: 'acct-1' },
    { id: 9, name: 'acct-9' },
  ]

  it('裸 id 不在候选/已选里 → 合成项置顶（回车即添加）', () => {
    const items = targetPickerItems('5', candidates, [])
    assert.deepEqual(items[0], { value: '5', synthetic: true },
      '合成项必须置顶：autoHighlight 下回车选中的是第一项')
    assert.deepEqual(items.slice(1).map((i) => i.value), ['2', '9'])
  })

  it('已选的不再出现在列表里（无论是候选还是合成项）', () => {
    assert.deepEqual(targetPickerItems('5', candidates, [5]).map((i) => i.value), ['2', '9'])
    assert.deepEqual(targetPickerItems('', candidates, [2]).map((i) => i.value), ['9'])
  })

  it('裸 id 命中候选时不合成（否则会出现两个 #id）', () => {
    const items = targetPickerItems('9', candidates, [])
    assert.equal(items.filter((i) => i.synthetic).length, 0, '候选里已有该 id ⇒ 不再合成一项')
    assert.deepEqual(items.map((i) => i.value), ['2', '9'], '候选本身照旧（服务端搜索负责收窄）')
  })

  it('空搜索词不合成（没有可解析的 id）', () => {
    assert.deepEqual(targetPickerItems('', [], []), [])
  })
})

describe('targetDisplayName：名字未命中回退 #id（不是「已删除」）', () => {
  it('有名字显示名字，没有就 #id（含空串/空白）', () => {
    assert.equal(targetDisplayName('acct-1', 7), 'acct-1')
    assert.equal(targetDisplayName(undefined, 7), '#7')
    assert.equal(targetDisplayName(null, 7), '#7')
    assert.equal(targetDisplayName('   ', 7), '#7')
  })
})

describe('probe-rules.tsx tripwire：选择器是「搜索即添加」', () => {
  it('每维一个 300ms 防抖搜索框，空词不发请求', () => {
    assert.match(page, /const debounced = useDebounced\(term, 300\)/, '搜索词必须防抖 300ms')
    assert.match(page, /const canSearch = dialogOpen && searchTerm !== ''/, '空搜索词不发请求')
    assert.match(page, /enabled: canSearch/)
  })

  it('候选用服务端 name 搜索 + limit 20 + keepPreviousData + staleTime 60s', () => {
    assert.match(page, /name: term \|\| undefined, limit: TARGET_SEARCH_LIMIT/,
      '候选必须走既有 name 参数（不新增契约）')
    assert.match(page, /const TARGET_SEARCH_LIMIT = 20/)
    assert.match(page, /placeholderData: keepPreviousData/)
    assert.match(page, /staleTime: 60_000/)
    assert.match(page, /enabled: dialogOpen/, '单查/候选都只在对话框打开时跑')
  })

  it('三维全量列表查询已删除（不再 limit 100/200 拉全量）', () => {
    assert.equal(/limit: 100/.test(page), false, '分组/模板的全量 100 条查询已删除')
    assert.equal(/limit: 200/.test(page), false, '账号的全量 200 条查询已删除')
    assert.equal(/queryKey: \['groups'\]/.test(page), false)
    assert.equal(/api\.listGroups\(\{ limit/.test(page), false)
  })

  it('名字回显：候选 + 单查都写 id→name 缓存，chip 走 #id 回退', () => {
    assert.match(page, /names\.set\(c\.id, c\.name\)/, '候选结果必须写缓存')
    assert.match(page, /names\.set\(q\.data\.id, q\.data\.name\)/, '单查结果必须写缓存')
    assert.match(page, /names\.get\(id\)/, 'chip 渲染先查缓存')
    assert.match(page, /targetDisplayName\(name, id\)/, '未命中回退 #id')
    assert.match(page, /useQueries\(/, '已选未命中缓存的 id 走 useQueries 单查')
    assert.match(page, /const TARGET_LOOKUP_LIMIT = 20/, '每维单查上限 20（评审 M6）')
    assert.match(page, /slice\(0, TARGET_LOOKUP_LIMIT\)/)
  })

  it('chips 行用 Badge outline + 点按移除；回车可添加裸 id', () => {
    assert.match(page, /variant="outline"/)
    assert.match(page, /onClick=\{\(\) => onChange\(removeTargetId\(value, id\)\)\}/, 'chip 点按移除')
    assert.match(page, /targetPickerItems\(term, candidates, value\)/, '下拉项由纯函数生成（含合成项）')
    assert.match(page, /autoHighlight/, '回车选中的是高亮项 ⇒ 合成项置顶时回车即添加')
    assert.match(page, /onInputValueChange=\{\(next\) => setTerm\(next\)\}/,
      '输入文本以 base-ui 的 onInputValueChange 为唯一事实源（内部会自己清空）')
  })

  it('「不在候选里 = 已删除」的判据与文案已删除（404 只回退 #id）', () => {
    assert.equal(/staleSelected/.test(page), false, 'stale 判据已删除（搜索结果不是存在性白名单）')
    assert.equal(/not in the list|不在列表里/.test(page), false)
    // 只判**代码面**（注释里有「不写已删除/不存在」这条纪律的说明，注释不是文案）。
    const code = page
      .replace(/\/\*[\s\S]*?\*\//g, '') // JSX/块注释
      .replace(/^\s*\/\/.*$/gm, '') // 行注释

    // 大小写敏感：`deleteDescription`（删除确认文案的 key）不是「deleted」的断言对象。
    assert.equal(/已删除|不存在|deleted|Deleted|missing/.test(code), false,
      '禁止自行断言成因：target_summary 不区分不存在/他人/已软删')
    assert.match(page, /t\('probeRules\.targets\.nameUnknown'\)/, '名字未知只给中性 tooltip')
  })

  it('选择器复用单选 combobox（不新增 ui/ 组件、不直接 import base-ui）', () => {
    assert.match(page, /from '@\/components\/ui\/combobox'/)
    assert.equal(/@base-ui\/react/.test(page), false, '页面不得直接 import @base-ui/react（结构边界）')
    assert.equal(/multiple/.test(page), false, '不引入多选形态（spec 禁止第三种实现）')
  })
})

describe('client.ts：三个单查薄方法（名字回显的唯一数据源）', () => {
  it('状态格筛选参数是契约的 `label`（`degraded` 布尔已随 0013 删除）', () => {
    assert.match(clientTs, /listProbeRuleStates = \(p: \{ rule_id\?: number; account_id\?: number; label\?: string/)
    assert.equal(/listProbeRuleStates[^\n]*degraded/.test(clientTs), false,
      '契约里没有 degraded 查询参数了（替换为 label=key=value）')
  })

  it('getAccount / getGroup / getTemplate 各一条，路径与既有列表端点同源', () => {
    assert.match(clientTs, /getAccount = \(id: number\) => this\.request<components\['schemas'\]\['Account'\]>\(`\/accounts\/\$\{id\}`\)/)
    assert.match(clientTs, /getGroup = \(id: number\) => this\.request<components\['schemas'\]\['Group'\]>\(`\/groups\/\$\{id\}`\)/)
    assert.match(clientTs, /getTemplate = \(id: number\) => this\.request<components\['schemas'\]\['Template'\]>\(`\/templates\/\$\{id\}`\)/)
  })
})

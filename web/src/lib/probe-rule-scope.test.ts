// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 探测规则页「账号范围」三态（spec-probe-rules §1.1 / §3.7）：页面源码 tripwire。
//
// 为什么只能钉源码形状：规则一旦被限定到某分组，重探只覆盖该分组内的账号；而
// 「全部账号」与「未分组」在 wire 上曾经同形（都是 null / 0），表单发什么都不报错——
// 没有渲染测试能接住（本项目无 jsdom/RTL），只能钉住三件事：
//   1. 分组下拉复用**同一次** groups 查询（不新增请求、不与账号页的缓存分家）；
//   2. 三态映射是 `'' → null / id 串 → Number(...)`，没被改回 `? null : 0`；
//   3. 列表里没有 `group_id === 0` 那条死分支（外键保证只有 NULL / >0）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

const page = readFileSync(new URL('../pages/probe-rules.tsx', import.meta.url), 'utf8')

describe('probe-rules.tsx tripwire：分组选择器复用既有 groups 查询', () => {
  it('api.listGroups( 恰好出现一次（复用 groupsQ，不另开分组查询）', () => {
    const calls = page.match(/api\.listGroups\(/g) ?? []
    assert.equal(calls.length, 1, '分组下拉不得新增独立的分组查询')
  })

  it('该查询的 query key 与账号页同源（["groups"] + limit 100）', () => {
    // queryKey 一旦写成别的名字，两份缓存就分家：账号页改了分组，本页下拉还是旧的。
    assert.match(page, /queryKey:\s*\['groups'\][^\n]*api\.listGroups\(\{\s*limit:\s*100\s*\}\)/)
  })
})

describe('probe-rules.tsx tripwire：group_id 三态映射', () => {
  it("toBody 的空串分支映射成 null（不是 0）", () => {
    assert.match(
      page,
      /group_id:\s*form\.groupID === '' \? null : Number\(form\.groupID\)/,
      '全部账号必须是 null；发 0 会变成「未分组」语义',
    )
  })

  it("回显把 null 收成空串（'' = 全部账号）", () => {
    assert.match(page, /groupID:\s*rule\.group_id == null \? SCOPE_ALL : String\(rule\.group_id\)/)
  })

  it('表单契约用 groupID 而不是旧的 allAccounts 布尔', () => {
    assert.equal(/allAccounts/.test(page), false, 'allAccounts 只能表达两态，无法选中某个分组')
    assert.match(page, /groupID:\s*string/)
  })
})

describe('probe-rules.tsx tripwire：没有 group_id === 0 死分支', () => {
  it('列表渲染不再判 === 0（外键 + service 归一保证不可达）', () => {
    // `== 0` / `=== 0` 都算：写哪种都是判一个永远不成立的值。
    assert.equal(/group_id\s*[!=]==\s*0/.test(page), false, 'group_id 只可能是 NULL 或 >0')
    assert.equal(/scope\.ungrouped/.test(page), false, '对应的死 i18n key 也已删除')
  })

  it('列表作用域渲染是两态', () => {
    assert.match(page, /rule\.group_id == null\s*\?\s*t\('probeRules\.scope\.all'\)/)
    assert.match(page, /t\('probeRules\.scope\.group',\s*\{\s*id:\s*rule\.group_id\s*\}\)/)
  })
})

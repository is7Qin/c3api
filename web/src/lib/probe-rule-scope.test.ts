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

  it('列表作用域渲染是**三态**（C1）：group / all 且无组 / all 且组已删', () => {
    assert.match(page, /t\('probeRules\.scope\.group',\s*\{\s*id:\s*rule\.group_id\s*\}\)/)
    assert.match(page, /t\('probeRules\.scope\.all'\)/)
    assert.match(
      page,
      /t\('probeRules\.scope\.groupDeletedNowAll',\s*\{\s*id:\s*rule\.group_id\s*\}\)/,
      '「分组已删除 → 当前探全部账号」这一态必须存在：只说「分组 #N」就是 C1 的缺陷',
    )
  })
})

describe('probe-rules.tsx tripwire：作用域判据只在后端（C1）', () => {
  // C1 的整个要点是「列表作用域与巡检同源」。判据一旦在前端重算，就必然与
  // worker 的分组解析分叉——那正是缺陷本身，所以这里把它机械地钉死。
  it('渲染必须以 scope_effective 为首要判据', () => {
    assert.match(
      page,
      /rule\.scope_effective === 'group'/,
      '必须按后端算好的 scope_effective 分支，不能只看 group_id',
    )
  })

  it('不得自行推断分组存活（不查 groups 是否含该 id、不读 deleted_at 字段）', () => {
    // 前端拿不到 deleted_at：groups 响应只有存活分组。任何想「查一下这个 id 在不在
    // groups 里」的写法都是在用「列表缺项」冒充「已删除」，与 worker 的
    // GetGroup+DeletedAt 判据不是同一件事（分页/权限都能让它缺项）。
    assert.equal(
      /groups\.(some|find|filter)\([^)]*group_id/.test(page),
      false,
      '前端不得用「groups 里有没有这个 id」推断存活——那是第二份真相',
    )
    // 判**字段访问**而不是裸词：注释里提到 deleted_at（解释为什么不许读它）是合法的。
    assert.equal(
      /\.deleted_at\b/.test(page),
      false,
      '前端不得访问 deleted_at 字段（它根本不在 Group 契约里）',
    )
  })
})

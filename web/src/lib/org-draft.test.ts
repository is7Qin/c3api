// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织编辑器纯逻辑的回归（X7 / O5-F1 + org-admin-completeness S5 的搜索即添加）：
// P0 数据丢失修复此前只活在页面组件里，node --test 完全测不到。五条判据各一组用例：
//   - 读失败不得产出可保存草稿（空数组兜底 = 保存一次清空组织）；
//   - nil 倍率（授予但不改价）↔ 空文本往返不丢；
//   - 非法/重复授予行在提交前丢弃（权威校验仍在服务端）；
//   - 三连写顺序执行、失败即中止，错误带「停在哪一步」（后端无跨端点事务）；
//   - 已选集合（成员 chips / 授予 chips）的增删去重保序（S5 的搜索即添加）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  addOrgAssignment,
  addOrgMemberId,
  bodyFromAssignments,
  draftFromAssignments,
  draftFromDetail,
  isOrgDraftReady,
  orgDraftProblem,
  removeOrgAssignment,
  removeOrgMemberId,
  runOrgSaveSequence,
  runOrgSaveStep,
  setOrgAssignmentMultiplier,
} from './org-draft.ts'

// detail 造一份最小 GET /organizations/{id} 回执：owner active + 普通 active +
// removed 各一，授予两行（一行 nil 倍率 = 不改价）。
const detail = () => ({
  organization: { ID: 7, Name: ' acme ', Status: 'active' as const },
  members: [
    { org_id: 7, user_id: 11, role: 'owner' as const, status: 'active' as const },
    { org_id: 7, user_id: 12, role: 'member' as const, status: 'active' as const },
    { org_id: 7, user_id: 13, role: 'member' as const, status: 'removed' as const },
  ],
  group_assignments: [
    { group_id: 3, price_multiplier: null },
    { group_id: 4, price_multiplier: 1.5 },
  ],
})

describe('X7：读失败不得产出可保存草稿', () => {
  it('详情缺失 ⇒ 草稿为 null（不得用空草稿兜底）', () => {
    assert.equal(draftFromDetail(undefined), null)
    assert.equal(draftFromDetail(null), null)
  })

  it('草稿存在但详情加载失败 ⇒ 禁止保存', () => {
    const draft = draftFromDetail(detail())
    assert.notEqual(draft, null)
    assert.equal(isOrgDraftReady(draft, true), false, 'isError 后必须禁保存')
  })

  it('未就绪与就绪的唯一判据', () => {
    assert.equal(isOrgDraftReady(null, false), false)
    assert.equal(isOrgDraftReady(null, true), false)
    assert.equal(isOrgDraftReady(draftFromDetail(detail()), false), true)
  })

  it('读失败路径不会产生可保存的成员/授予列表（回归：空数组兜底）', () => {
    const draft = draftFromDetail(undefined)
    assert.equal(isOrgDraftReady(draft, false), false)
    // 即便强行把 null 当草稿传，bodyFromAssignments 也只可能是空数组——保存判据
    // 必须由 isOrgDraftReady 挡住（页面 button disabled + fieldset disabled）。
    assert.deepEqual(bodyFromAssignments([]), [])
  })
})

describe('预填：owner/active 成员/nil 倍率投影', () => {
  it('removed 成员不回显，owner 取 active 的那一行', () => {
    const draft = draftFromDetail(detail())
    assert.equal(draft!.name, ' acme ')
    assert.equal(draft!.status, 'active')
    assert.equal(draft!.ownerText, '11')
    assert.deepEqual(draft!.memberIds, [11, 12], 'removed 成员不进已选集合')
    assert.deepEqual(draft!.assignments, [
      { groupId: '3', multiplier: '' },
      { groupId: '4', multiplier: '1.5' },
    ])
  })

  it('没有 active owner ⇒ ownerText 空（不猜第一个成员）', () => {
    const d = detail()
    d.members = [{ org_id: 7, user_id: 12, role: 'member', status: 'active' }]
    const draft = draftFromDetail(d)
    assert.equal(draft!.ownerText, '')
  })
})

describe('nil 倍率与空文本往返', () => {
  it('null → 空文本 → null', () => {
    const draft = draftFromAssignments([{ group_id: 3, price_multiplier: null }])
    assert.deepEqual(draft, [{ groupId: '3', multiplier: '' }])
    assert.deepEqual(bodyFromAssignments(draft), [{ group_id: 3, price_multiplier: null }])
  })

  it('0（免费）与 1.5 原样往返，且不把 0 压成空文本', () => {
    const rows = [
      { group_id: 3, price_multiplier: 0 },
      { group_id: 4, price_multiplier: 1.5 },
    ]
    const draft = draftFromAssignments(rows)
    assert.deepEqual(draft, [
      { groupId: '3', multiplier: '0' },
      { groupId: '4', multiplier: '1.5' },
    ])
    assert.deepEqual(bodyFromAssignments(draft), rows)
  })

  it('倍率文本两端空白被 trim（空白 = 不改价）', () => {
    assert.deepEqual(bodyFromAssignments([{ groupId: '3', multiplier: '  ' }]), [
      { group_id: 3, price_multiplier: null },
    ])
  })

  it('整份回写：detail → draft → body 不丢授予行', () => {
    const draft = draftFromDetail(detail())!
    assert.deepEqual(bodyFromAssignments(draft.assignments), [
      { group_id: 3, price_multiplier: null },
      { group_id: 4, price_multiplier: 1.5 },
    ])
  })
})

describe('非法行丢弃（权威校验在服务端）', () => {
  it('bodyFromAssignments 丢弃空/非数字/非正 group_id，重复 group_id 去重', () => {
    assert.deepEqual(
      bodyFromAssignments([
        { groupId: '', multiplier: '' },
        { groupId: 'abc', multiplier: '1' },
        { groupId: '0', multiplier: '1' },
        { groupId: '-1', multiplier: '1' },
        { groupId: '5', multiplier: '2' },
        { groupId: '5', multiplier: '3' },
      ]),
      [{ group_id: 5, price_multiplier: 2 }],
    )
  })

  it('非整数 group_id 有意透传给服务端 400（静默丢一行 = 静默撤销，更危险）', () => {
    assert.deepEqual(bodyFromAssignments([{ groupId: '2.5', multiplier: '1' }]), [
      { group_id: 2.5, price_multiplier: 1 },
    ])
  })
})

describe('搜索即添加：已选集合的增删（S5 / A11）', () => {
  it('成员：追加去重且保序；重复点选逐字节返回原数组（不触发无意义重渲染）', () => {
    const ids = [11, 12]
    assert.deepEqual(addOrgMemberId(ids, 13), [11, 12, 13])
    assert.equal(addOrgMemberId(ids, 12), ids, '已存在必须返回原引用')
    // 非法 id（0/负数/非整数）不进去——服务端会 400，前端不制造脏值
    for (const bad of [0, -1, 1.5, Number.NaN]) {
      assert.equal(addOrgMemberId(ids, bad), ids, `非法 id 必须被挡：${bad}`)
    }
  })

  it('成员：移除只删命中的一条；未命中逐字节返回原数组', () => {
    assert.deepEqual(removeOrgMemberId([11, 12, 13], 12), [11, 13])
    const ids = [11]
    assert.equal(removeOrgMemberId(ids, 99), ids)
  })

  it('授予：加一条（倍率空 = 授予但不改价），同组重复添加不产生第二行', () => {
    const rows = addOrgAssignment([], 3)
    assert.deepEqual(rows, [{ groupId: '3', multiplier: '' }])
    assert.equal(addOrgAssignment(rows, 3), rows, '重复 group_id 必须返回原引用')
    assert.deepEqual(addOrgAssignment(rows, 4), [
      { groupId: '3', multiplier: '' },
      { groupId: '4', multiplier: '' },
    ])
    // 非法组 id 不得凭空造出不存在的授予行
    for (const bad of [0, -2, 2.5]) assert.equal(addOrgAssignment(rows, bad), rows)
  })

  it('授予：改倍率只动命中的那行；行不存在则不改（chip 先移除再改不会复活授予）', () => {
    const rows = [
      { groupId: '3', multiplier: '' },
      { groupId: '4', multiplier: '1.5' },
    ]
    assert.deepEqual(setOrgAssignmentMultiplier(rows, 3, '0.5'), [
      { groupId: '3', multiplier: '0.5' },
      { groupId: '4', multiplier: '1.5' },
    ])
    assert.equal(setOrgAssignmentMultiplier(rows, 9, '1'), rows)
    assert.deepEqual(bodyFromAssignments(setOrgAssignmentMultiplier(rows, 3, '0.5')), [
      { group_id: 3, price_multiplier: 0.5 },
      { group_id: 4, price_multiplier: 1.5 },
    ])
  })

  it('授予：撤销一条；未命中逐字节返回原数组', () => {
    const rows = [
      { groupId: '3', multiplier: '' },
      { groupId: '4', multiplier: '1.5' },
    ]
    assert.deepEqual(removeOrgAssignment(rows, 3), [{ groupId: '4', multiplier: '1.5' }])
    assert.equal(removeOrgAssignment(rows, 9), rows)
  })
})

describe('保存阻断判据（orgDraftProblem）', () => {
  const base = () => draftFromDetail(detail())!

  it('就绪草稿没有阻断原因', () => {
    assert.equal(orgDraftProblem(base()), null)
  })

  it('空名 / 只有空白的名字 ⇒ name', () => {
    for (const name of ['', '   ']) {
      assert.deepEqual(orgDraftProblem({ ...base(), name }), { code: 'name' })
    }
  })

  it('没有 owner ⇒ owner（不猜第一个成员）', () => {
    assert.deepEqual(orgDraftProblem({ ...base(), ownerText: '' }), { code: 'owner' })
  })

  it('倍率非法 ⇒ multiplier + 命中的 group id；留空合法（授予但不改价）', () => {
    const rows = [{ groupId: '3', multiplier: '0.00004' }, { groupId: '4', multiplier: '' }]
    assert.deepEqual(orgDraftProblem({ ...base(), assignments: rows }), { code: 'multiplier', groupId: 3 })
    // 0 与 [0.0001, 10] 都合法（0 = 免费，不是「未设置」）
    assert.equal(orgDraftProblem({ ...base(), assignments: [{ groupId: '3', multiplier: '0' }] }), null)
    assert.equal(orgDraftProblem({ ...base(), assignments: [{ groupId: '3', multiplier: '10' }] }), null)
    assert.equal(orgDraftProblem({ ...base(), assignments: [{ groupId: '3', multiplier: '0.0001' }] }), null)
  })
})

describe('三连写：顺序执行、失败即中止、错误带步骤名', () => {
  it('全部成功时按给定顺序各执行一次', async () => {
    const calls: string[] = []
    await runOrgSaveSequence([
      { label: '组织', run: async () => calls.push('patch') },
      { label: '成员', run: async () => calls.push('members') },
      { label: '授予', run: async () => calls.push('grants') },
    ])
    assert.deepEqual(calls, ['patch', 'members', 'grants'])
  })

  it('第 N 步失败后不再执行第 N+1 步，错误带步骤名', async () => {
    const calls: string[] = []
    await assert.rejects(
      runOrgSaveSequence([
        { label: '组织', run: async () => calls.push('patch') },
        {
          label: '成员',
          run: async () => {
            calls.push('members')
            throw new Error('owner 不存在')
          },
        },
        { label: '授予', run: async () => calls.push('grants') },
      ]),
      (err: Error) => {
        assert.equal(err.message, '成员: owner 不存在')
        return true
      },
    )
    assert.deepEqual(calls, ['patch', 'members'], '失败后不得继续写（不产生新的半保存步骤）')
  })

  it('第一步就失败 ⇒ 一次写入都没有', async () => {
    const calls: string[] = []
    await assert.rejects(
      runOrgSaveSequence([
        {
          label: '组织',
          run: async () => {
            calls.push('patch')
            throw new Error('boom')
          },
        },
        { label: '成员', run: async () => calls.push('members') },
      ]),
      /^Error: 组织: boom$/,
    )
    assert.deepEqual(calls, ['patch'])
  })

  it('runOrgSaveStep 保留非 Error 抛出的原文', async () => {
    await assert.rejects(runOrgSaveStep('授予', async () => Promise.reject('raw-failure')), {
      message: '授予: raw-failure',
    })
  })
})

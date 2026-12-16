// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织编辑器纯逻辑的回归（X7 / O5-F1 + org-admin-completeness S5 的搜索即添加）：
// P0 数据丢失修复此前只活在页面组件里，node --test 完全测不到。五条判据各一组用例：
//   - 读失败不得产出可保存草稿（空数组兜底 = 保存一次清空组织）；
//   - nil 倍率（授予但不改价）↔ 空文本往返不丢；
//   - 非法/重复授予行阻止整份提交，未变资源不写；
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
  pendingOrgEdits,
  planOrgSave,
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

describe('替换式授权：非法行阻止整份提交，只有显式移除才撤销', () => {
  it('不丢行、不截断、不覆盖重复 id', () => {
    for (const groupId of ['', 'abc', '0', '-1', '2.5', '20x', '1e2', '9007199254740993', '5']) {
      assert.deepEqual(bodyFromAssignments([
        { groupId: '5', multiplier: '2' },
        { groupId, multiplier: '3' },
      ]), { code: 'assignments' }, groupId)
    }
  })

  it('非法倍率不能序列化成 null 或 0', () => {
    for (const multiplier of ['0.7x', '0.00001', '-1', '11', 'NaN', 'Infinity']) {
      assert.deepEqual(bodyFromAssignments([{ groupId: '3', multiplier }]),
        { code: 'multiplier', groupId: 3 }, multiplier)
    }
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

describe('保存前一次性校验整稿并生成最小写集', () => {
  const base = () => draftFromDetail(detail())!
  const prepare = (draft: ReturnType<typeof base>, initial = base()) => planOrgSave(draft, initial)

  it('不变、仅重排、等值倍率写法不发任何请求', () => {
    assert.deepEqual(prepare(base()), {})
    assert.deepEqual(prepare({ ...base(), name: 'acme', memberIds: [12, 11], assignments: [
      { groupId: '4', multiplier: '1.50' }, { groupId: '3', multiplier: '  ' },
    ] }), {})
  })

  it('授予按持久化 bp 比较，真正变化时仍提交原倍率，重试跳过已成功的步骤', () => {
    const initial = { ...base(), assignments: [{ groupId: '10', multiplier: '0.5' }] }
    const edit = (multiplier: string) => ({ ...initial, name: 'New', assignments: [{ groupId: '10', multiplier }] })
    const patch = { name: 'New' }
    assert.deepEqual(prepare(edit('0.50001'), initial), { patch })
    assert.deepEqual(prepare(edit('0.50005'), initial), {
      patch, assignments: { group_assignments: [{ group_id: 10, price_multiplier: 0.50005 }] },
    })
    assert.deepEqual(prepare(edit('0.50005'), edit('0.5001')), {})
    assert.deepEqual(prepare(edit('0.12345'), edit('0.1235')), {})
    assert.deepEqual(prepare(edit('0.00009'), edit('0.0001')), { code: 'multiplier', groupId: 10 })
    assert.deepEqual(prepare({ ...edit('0.50001'), memberIds: [11] }, { ...initial, name: 'New' }), {
      members: { owner_user_id: 11, user_ids: [11] },
    })
  })

  it('免费、无覆盖、不同组的空倍率不能视作相同授权', () => {
    const initial = { ...base(), assignments: [{ groupId: '10', multiplier: '' }] }
    for (const [group_id, price_multiplier] of [[10, 0], [12, null]] as const) {
      const rows = [{ group_id, price_multiplier }]
      const draft = { ...initial, assignments: draftFromAssignments(rows) }
      assert.deepEqual(prepare(draft, initial), { assignments: { group_assignments: rows } })
      assert.deepEqual(prepare(initial, draft), { assignments: { group_assignments: [{ group_id: 10, price_multiplier: null }] } })
    }
  })

  it('改名未完成时重读：等值的五位倍率不能覆盖新倍率或撤销新组', () => {
    const initial = { ...base(), assignments: [{ groupId: '10', multiplier: '0.5' }] }
    const edits = { name: '', assignments: setOrgAssignmentMultiplier(initial.assignments, 10, '0.50001') }
    const refreshed = { ...initial, assignments: [{ groupId: '10', multiplier: '0.8' }, { groupId: '12', multiplier: '' }] }
    const draft = { ...refreshed, ...pendingOrgEdits(edits, initial, refreshed) }
    assert.deepEqual(draft.assignments, refreshed.assignments)
    assert.deepEqual(prepare(draft, refreshed), { code: 'name' })
    assert.deepEqual(prepare({ ...draft, name: 'New' }, refreshed), { patch: { name: 'New' } })
  })

  it('组织 PATCH 只带变化字段；不改成员时不强求补选 owner', () => {
    assert.deepEqual(prepare({ ...base(), name: ' new ' }), { patch: { name: 'new' } })
    assert.deepEqual(prepare({ ...base(), status: 'disabled' }), { patch: { status: 'disabled' } })
    const empty = { ...base(), ownerText: '', memberIds: [] }
    assert.deepEqual(prepare({ ...empty, name: 'new' }, empty), { patch: { name: 'new' } })
    assert.deepEqual(prepare({ ...empty, assignments: [] }, empty), { assignments: { group_assignments: [] } })
    assert.deepEqual(prepare({ ...empty, memberIds: [11] }, empty), { code: 'owner' })
  })

  it('角色或成员变更只发整份成员，授权行变更只发整份授权', () => {
    assert.deepEqual(prepare({ ...base(), ownerText: '12' }), { members: { owner_user_id: 12, user_ids: [11, 12] } })
    assert.deepEqual(prepare({ ...base(), memberIds: [11, 12, 13] }), { members: { owner_user_id: 11, user_ids: [11, 12, 13] } })
    for (const multiplier of ['0', '10', '0.0001']) {
      assert.deepEqual(prepare({ ...base(), assignments: [{ groupId: '3', multiplier }] }), {
        assignments: { group_assignments: [{ group_id: 3, price_multiplier: Number(multiplier) }] },
      })
    }
    assert.deepEqual(prepare({ ...base(), assignments: [] }), { assignments: { group_assignments: [] } })
  })

  it('非法字段阻断整个计划，不能先改名后失败', () => {
    const d = { ...base(), name: 'new' }
    for (const name of ['', '   ', '名'.repeat(65)]) assert.deepEqual(prepare({ ...d, name }), { code: 'name' })
    assert.deepEqual(prepare({ ...d, status: 'unknown' as never }), { code: 'status' })
    for (const ownerText of ['', '0', '-1', '11.5', '11x', '11e0', '13']) {
      assert.deepEqual(prepare({ ...d, ownerText }), { code: 'owner' }, ownerText)
    }
    for (const bad of [0, -1, 2.5, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1, 12]) {
      assert.deepEqual(prepare({ ...d, memberIds: [...d.memberIds, bad] }), { code: 'members' })
    }
    assert.deepEqual(prepare({ ...d, assignments: [{ groupId: '20x', multiplier: '' }] }), { code: 'assignments' })
    for (const multiplier of ['0.00001', '0.00004', '0.7x']) {
      assert.deepEqual(prepare({ ...d, assignments: [{ groupId: '3', multiplier }] }), { code: 'multiplier', groupId: 3 })
    }
  })

  it('数字框未输入完整时 value 也是空串；只能显式清空才发 null', () => {
    const d = { ...base(), name: 'new' }
    const incomplete = setOrgAssignmentMultiplier(d.assignments, 4, '', true)
    assert.deepEqual(prepare({ ...d, assignments: incomplete }), { code: 'multiplier', groupId: 4 })
    assert.deepEqual(prepare({ ...d, assignments: setOrgAssignmentMultiplier(incomplete, 4, '') }), {
      patch: { name: 'new' },
      assignments: { group_assignments: [{ group_id: 3, price_multiplier: null }, { group_id: 4, price_multiplier: null }] },
    })
  })

  it('成员和分组 PUT 均有 100 项上限，超限不能先改名', () => {
    const d = { ...base(), name: 'new' }
    const ids = Array.from({ length: 101 }, (_, i) => i + 1)
    assert.deepEqual(prepare({ ...d, memberIds: ids }), { code: 'members' })
    const assignments = ids.map(id => ({ groupId: String(id), multiplier: '' }))
    assert.deepEqual(prepare({ ...d, assignments }), { code: 'assignments' })
  })

  it('首次保存前重读详情：0.5000 等值于旧倍率 0.5，采用新倍率 0.8，只提交改名', () => {
    const initial = { ...base(), assignments: [{ groupId: '10', multiplier: '0.5' }] }
    const edits = { name: 'Renamed', assignments: setOrgAssignmentMultiplier(initial.assignments, 10, '0.5000') }
    const refreshed = { ...initial, assignments: setOrgAssignmentMultiplier(initial.assignments, 10, '0.8') }
    const draft = { ...refreshed, ...pendingOrgEdits(edits, initial, refreshed) }
    assert.equal(draft.assignments[0].multiplier, '0.8')
    assert.deepEqual(prepare(draft, refreshed), { patch: { name: 'Renamed' } })
  })

  it('改名途中留空不应干扰等值倍率的刷新，补全名称后只提交改名', () => {
    const initial = base()
    const edits = { name: '', assignments: setOrgAssignmentMultiplier(initial.assignments, 4, '1.5000') }
    const refreshed = { ...initial, name: 'server', assignments: setOrgAssignmentMultiplier(initial.assignments, 4, '0.8') }
    const draft = { ...refreshed, ...pendingOrgEdits(edits, initial, refreshed) }
    assert.deepEqual(prepare(draft, refreshed), { code: 'name' })
    assert.deepEqual(prepare({ ...draft, name: 'fixed' }, refreshed), { patch: { name: 'fixed' } })
  })

  it('每次重读都按上次成功读取的基准判断，等值编辑不覆盖新事实', () => {
    const initial = base()
    const edits = { memberIds: [11], assignments: setOrgAssignmentMultiplier(initial.assignments, 4, '1.5000') }
    const members = { owner_user_id: 11, user_ids: [11] }
    assert.deepEqual(prepare({ ...initial, ...edits }, initial), { members })
    const refreshed = { ...initial, assignments: setOrgAssignmentMultiplier(initial.assignments, 4, '0.8') }
    const pending = pendingOrgEdits(edits, initial, refreshed)
    assert.deepEqual(prepare({ ...refreshed, ...pending }, refreshed), { members })
    const synced = { ...refreshed, memberIds: [11] }
    const next = pendingOrgEdits(pending, refreshed, synced)
    assert.deepEqual(pendingOrgEdits(next, synced, initial), {})
  })

  it('刷新无关字段不改输入格式；倍率真改动或未完成时仍能清除其它字段的等值编辑', () => {
    const initial = base()
    const formatted = { name: 'acme ', assignments: setOrgAssignmentMultiplier(initial.assignments, 4, '1.5000') }
    const disabled = { ...base(), status: 'disabled' as const }
    assert.deepEqual(pendingOrgEdits(formatted, initial, disabled), formatted)
    const refreshed = { ...disabled, name: 'server', ownerText: '12', memberIds: [12], assignments: [] }
    for (const multiplier of ['0.7500', '0.00001', '']) {
      const assignments = setOrgAssignmentMultiplier(initial.assignments, 4, multiplier, multiplier === '')
      const edits = { name: 'acme', status: initial.status, ownerText: '11', memberIds: [12, 11], assignments }
      const pending = pendingOrgEdits(edits, initial, refreshed)
      assert.deepEqual(pending, { assignments })
      if (multiplier !== '0.7500') {
        assert.deepEqual(prepare({ ...refreshed, ...pending }, refreshed), { code: 'multiplier', groupId: 4 })
      }
    }
  })

  it('刷新后只重试未成功的成员和授权；成功的资源不重复写', () => {
    const d = { ...base(), name: 'new', memberIds: [11], assignments: [{ groupId: '4', multiplier: '' }] }
    const members = { owner_user_id: 11, user_ids: [11] }
    const assignments = { group_assignments: [{ group_id: 4, price_multiplier: null }] }
    assert.deepEqual(prepare(d), { patch: { name: 'new' }, members, assignments })
    const renamed = { ...base(), name: 'new' }
    assert.deepEqual(prepare(d, renamed), { members, assignments })
    assert.deepEqual(prepare(d, { ...renamed, memberIds: [11] }), { assignments })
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

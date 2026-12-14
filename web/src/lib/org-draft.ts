// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织编辑器（/app/organizations）的**纯逻辑**：草稿投影 + 预填 + 三连写编排 +
// 「搜索即添加」的已选集合增量（org-admin-completeness S5 起成员/分组改为搜索添加）。
//
// 从 pages/organizations.tsx 抽出（X7 的 P0 数据丢失修复只在页面组件里，node --test
// 测不到；本仓页面级测试不是习惯，纯逻辑放 src/lib/*.test.ts 才进 CI）。
//
// 数据安全判据（X7 / O5-F1），每一条都有 org-draft.test.ts 的对应用例：
//   - **读失败不得产出可保存草稿**：draftFromDetail(undefined/null) = null，且
//     isOrgDraftReady(draft, loadFailed=true) 恒 false——绝不用空数组兜底，否则
//     保存一次就会清空该组织的全部授予/成员；
//   - nil 倍率（授予但不改价）↔ 空文本往返不丢失：'' → null → ''；
//   - 非法授予行（group_id 非正整数）在提交前丢弃，重复 group_id 去重（权威校验仍在
//     服务端：组必须存在且未软删、倍率 0..10）；
//   - 三连写**顺序执行、失败即中止**：后端无跨端点事务，第 N 步失败后不得再执行
//     第 N+1 步，且错误里带「停在哪一步」，UI 侧由 onError toast + 内联错误渲染。
//   - 已选集合的增删是**纯函数**（去重、保序）：成员/分组 chip 的每一次点按都走它们，
//     页面不自己拼数组（拼错一次就是静默丢成员/丢授予）。

import type { components } from '@/lib/api/schema'
import { parseMultiplierInput } from '../components/fmt.ts'

export type Organization = components['schemas']['Organization']
export type OrganizationDetail = components['schemas']['OrganizationDetail']
export type OrganizationGroupAssignment = components['schemas']['OrganizationGroupAssignment']

// AssignmentDraft 授予行草稿：group_id 与倍率都按文本编辑（前端只做拆分/拼接，
// 业务校验在 service：组必须存在且未软删、倍率 0..10）。分组由搜索选出来（id 已知），
// 但草稿仍存文本——与倍率输入的文本形态同构，提交体由 bodyFromAssignments 产出。
export type AssignmentDraft = { groupId: string; multiplier: string }

// OrganizationDetailDraft 编辑器状态：组织字段 + 成员/授予的**集合草稿**。
// 只有详情加载成功后才存在（null = 未就绪 ⇒ 禁止编辑/保存）。
//   - `ownerText`：owner 的 user id（搜索即添加的单选，恒来自候选或 `#id` 回退）；
//   - `memberIds`：成员集合（chips；owner 必须包含在内——服务端校验）；
//   - `assignments`：分组授予行（chips 的组 + 每行倍率）。
export type OrganizationDetailDraft = {
  name: string
  status: Organization['Status']
  ownerText: string
  memberIds: number[]
  assignments: AssignmentDraft[]
}

// draftFromAssignments 已持久化的授予 → 草稿（null 倍率 = 授予但不改价 → 空文本）。
export const draftFromAssignments = (rows: OrganizationGroupAssignment[]): AssignmentDraft[] =>
  rows.map(row => ({
    groupId: String(row.group_id),
    multiplier: row.price_multiplier === null || row.price_multiplier === undefined ? '' : String(row.price_multiplier),
  }))

// bodyFromAssignments 草稿 → 提交体：明显手误（空/非数字/≤0）的行直接丢弃（与后端
// 「非法 group_id ⇒ 400」相比这里只是避免明显的手误）。**非整数值（如 "2.5"）有意
// 透传给服务端**而不是前端丢弃：替换式语义下「静默丢一行」= 撤销该组对组织的授予，
// 让服务端 400 把选择还给用户比静默撤销安全；权威校验仍在服务端。
export const bodyFromAssignments = (drafts: AssignmentDraft[]): OrganizationGroupAssignment[] => {
  const out: OrganizationGroupAssignment[] = []
  const seen = new Set<number>()
  for (const d of drafts) {
    const id = Number(d.groupId)
    if (!Number.isFinite(id) || id <= 0 || seen.has(id)) continue
    seen.add(id)
    const trimmed = d.multiplier.trim()
    out.push({ group_id: id, price_multiplier: trimmed === '' ? null : Number(trimmed) })
  }
  return out
}

// addOrgMemberId 成员集合加一条（已存在则**逐字节返回原数组**：重复点选不产生新数组，
// 也就不会触发无意义的重渲染/失效）。顺序 = 用户添加顺序（chips 顺序可预期）。
export const addOrgMemberId = (ids: number[], id: number): number[] =>
  !Number.isInteger(id) || id <= 0 || ids.includes(id) ? ids : [...ids, id]

// removeOrgMemberId 成员集合删一条（不存在则逐字节返回原数组）。
export const removeOrgMemberId = (ids: number[], id: number): number[] =>
  ids.includes(id) ? ids.filter(x => x !== id) : ids

// addOrgAssignment 已授予分组加一条（倍率缺省空 = 授予但不改价）。
// 已存在该 group_id ⇒ 原数组：替换式语义下重复行只有一个能生效，让用户去改那一行。
export const addOrgAssignment = (rows: AssignmentDraft[], groupId: number): AssignmentDraft[] => {
  if (!Number.isInteger(groupId) || groupId <= 0) return rows
  const key = String(groupId)
  if (rows.some(r => r.groupId === key)) return rows
  return [...rows, { groupId: key, multiplier: '' }]
}

// removeOrgAssignment 撤销某组的授予行（不存在则逐字节返回原数组）。
export const removeOrgAssignment = (rows: AssignmentDraft[], groupId: number): AssignmentDraft[] => {
  const key = String(groupId)
  return rows.some(r => r.groupId === key) ? rows.filter(r => r.groupId !== key) : rows
}

// setOrgAssignmentMultiplier 改某行的倍率文本（行不存在则原数组——chip 先移除再改的
// 竞态不会凭空新增一行授予）。
export const setOrgAssignmentMultiplier = (
  rows: AssignmentDraft[],
  groupId: number,
  multiplier: string,
): AssignmentDraft[] => {
  const key = String(groupId)
  if (!rows.some(r => r.groupId === key)) return rows
  return rows.map(r => (r.groupId === key ? { ...r, multiplier } : r))
}

// draftFromDetail 详情 → 草稿；**没有详情就没有草稿**（null）。
// 这是 X7 的第一道闸：调用方必须把 null 当「未就绪」，不得用空草稿兜底（那会在
// 保存时把成员/授予整体清空）。removed 成员不回显，owner 取 active 的那一个。
export const draftFromDetail = (detail: OrganizationDetail | undefined | null): OrganizationDetailDraft | null => {
  if (!detail) return null
  const owner = detail.members.find(m => m.role === 'owner' && m.status === 'active')
  const members = detail.members.filter(m => m.status === 'active').map(m => m.user_id)
  return {
    name: detail.organization.Name,
    status: detail.organization.Status,
    ownerText: owner ? String(owner.user_id) : '',
    memberIds: members,
    assignments: draftFromAssignments(detail.group_assignments),
  }
}

// isOrgDraftReady 编辑/保存的唯一就绪判据：草稿存在**且**详情加载没失败。
// 详情失败后即使已预填过草稿，也禁止保存（保存 = 用可能过期的草稿覆盖服务端；更
// 要紧的是「读失败 → 空数组兜底」永远不允许）。
export const isOrgDraftReady = (draft: OrganizationDetailDraft | null, detailFailed: boolean): boolean =>
  draft !== null && !detailFailed

// OrgDraftProblem 保存前的阻断原因（页面据此禁用保存按钮 + 行内显示原因；
// **不得 alert**，也不许把非法值发给服务端换一个 400）。
//   - `name`：trim 后为空（服务端 name 1..64，空名必然 400）；
//   - `owner`：没有选 owner（org_members 的 owner 是必填且必须出现在 user_ids 里）；
//   - `multiplier`：某行倍率文本非法（`parseMultiplierInput` 判据：0 / [0.0001, 10]，
//     `0 < v < 0.0001` 拦下——与后端 `NormalToMultBPChecked` 同口径，不许舍入成 0）。
export type OrgDraftProblem = { code: 'name' | 'owner' | 'multiplier'; groupId?: number } | null

export const orgDraftProblem = (draft: OrganizationDetailDraft): OrgDraftProblem => {
  if (draft.name.trim() === '') return { code: 'name' }
  if (draft.ownerText.trim() === '') return { code: 'owner' }
  for (const row of draft.assignments) {
    if (row.multiplier.trim() === '') continue // 留空 = 授予但不改价（合法）
    if (parseMultiplierInput(row.multiplier) === null) {
      return { code: 'multiplier', groupId: Number(row.groupId) }
    }
  }
  return null
}


// OrgSaveStep 三连写的一步：label 是渲染给用户的步骤名（i18n 后的文本）。
export type OrgSaveStep = { label: string; run: () => Promise<unknown> }

// runOrgSaveStep 给每一步加步骤名：失败抛 `"<步骤名>: <原因>"`。
export async function runOrgSaveStep<T>(label: string, fn: () => Promise<T>): Promise<T> {
  try {
    return await fn()
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err)
    throw new Error(`${label}: ${message}`)
  }
}

// runOrgSaveSequence 顺序执行、失败即中止（后端没有跨端点事务：第一步已落库时
// 后续步骤的失败必须让用户看见「停在哪一步」，绝不允许「尽力而为」地继续）。
export async function runOrgSaveSequence(steps: readonly OrgSaveStep[]): Promise<void> {
  for (const step of steps) {
    await runOrgSaveStep(step.label, step.run)
  }
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织编辑器（/app/organizations）的**纯逻辑**：草稿投影 + 预填 + 分步保存 +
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
//   - 先校验全部草稿，非法 ID 或倍率阻止所有写入；未变资源不提交；
//   - 有变化的资源**顺序执行、失败即中止**：后端无跨端点事务，第 N 步失败后不得再执行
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
// 数字输入框的未完成值（如 1e）和主动清空都读到 ''，只有前者带 badInput。
export type AssignmentDraft = { groupId: string; multiplier: string; badInput?: boolean }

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

// 两个替换式 PUT 的上限分别由服务端 orgMaxMembers 和 OrgMaxGroups 校验。
const ORG_REPLACEMENT_LIMIT = 100

export type OrgDraftProblem = {
  code: 'name' | 'status' | 'owner' | 'members' | 'assignments' | 'multiplier'
  groupId?: number
}

export type OrgSavePlan = {
  patch?: components['schemas']['OrganizationPatch']
  members?: components['schemas']['OrganizationMembersBody']
  assignments?: components['schemas']['OrganizationGroupAssignmentsBody']
}

const validId = (id: number) => Number.isSafeInteger(id) && id > 0
const parseId = (text: string) => {
  const id = Number(text)
  return validId(id) && String(id) === text.trim() ? id : null
}

// PUT 替换整个集合。非法值不能静默丢行（撤销授予）或写入 NaN（JSON null）。
export const bodyFromAssignments = (drafts: AssignmentDraft[]): OrganizationGroupAssignment[] | OrgDraftProblem => {
  const out: OrganizationGroupAssignment[] = []
  const seen = new Set<number>()
  for (const d of drafts) {
    const id = parseId(d.groupId)
    if (id === null || seen.has(id)) return { code: 'assignments' }
    seen.add(id)
    const multiplier = parseMultiplierInput(d.multiplier)
    if (d.badInput || (multiplier === null && d.multiplier.trim() !== '')) return { code: 'multiplier', groupId: id }
    out.push({ group_id: id, price_multiplier: multiplier })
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
  badInput = false,
): AssignmentDraft[] => {
  const key = String(groupId)
  if (!rows.some(r => r.groupId === key)) return rows
  const updated: AssignmentDraft = { groupId: key, multiplier }
  if (badInput) updated.badInput = true
  return rows.map(r => (r.groupId === key ? updated : r))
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

// 整份草稿先校验，再产生最多三个请求体。PUT 比集合而非行序；仅成员 PUT 要求 owner。
export function planOrgSave(draft: OrganizationDetailDraft, initial: OrganizationDetailDraft): OrgSavePlan | OrgDraftProblem {
  const plan: OrgSavePlan = {}
  const name = draft.name.trim()
  if (!name || [...name].length > 64) return { code: 'name' }
  if (draft.status !== 'active' && draft.status !== 'disabled') return { code: 'status' }
  const patch: components['schemas']['OrganizationPatch'] = {}
  if (name !== initial.name.trim()) patch.name = name
  if (draft.status !== initial.status) patch.status = draft.status
  if (patch.name || patch.status) plan.patch = patch

  const ids = new Set(draft.memberIds)
  if (ids.size !== draft.memberIds.length || !draft.memberIds.every(validId)) return { code: 'members' }
  if (draft.ownerText !== initial.ownerText || ids.size !== initial.memberIds.length || initial.memberIds.some(id => !ids.has(id))) {
    if (ids.size > ORG_REPLACEMENT_LIMIT) return { code: 'members' }
    const owner = parseId(draft.ownerText)
    if (owner === null || !ids.has(owner)) return { code: 'owner' }
    plan.members = { owner_user_id: owner, user_ids: draft.memberIds }
  }

  const rows = bodyFromAssignments(draft.assignments)
  if (!Array.isArray(rows)) return rows
  // 只在比较时按 NormalToMultBPChecked 舍入，提交仍用原值。缺组对应 undefined，区别于 null 和免费 0。
  const bp = (value: number | null) => value === null ? null : Math.round(value * 10000)
  const before = new Map(initial.assignments.map(row => [row.groupId, bp(parseMultiplierInput(row.multiplier))]))
  if (rows.length !== before.size || rows.some(row => before.get(String(row.group_id)) !== bp(row.price_multiplier ?? null))) {
    if (rows.length > ORG_REPLACEMENT_LIMIT) return { code: 'assignments' }
    plan.assignments = { group_assignments: rows }
  }
  return plan
}

// 只在详情换基准时按旧值逐字段判断，避免一处非法输入掩盖其它字段的等值编辑。
// 只有空计划才是等值；有写入或校验错误都保留原始输入。基准未变的字段不打断打字。
export function pendingOrgEdits(
  edits: Partial<OrganizationDetailDraft>,
  initial: OrganizationDetailDraft,
  refreshed: OrganizationDetailDraft,
): Partial<OrganizationDetailDraft> {
  const pending = { ...edits }
  for (const key of Object.keys(edits) as (keyof OrganizationDetailDraft)[]) {
    if (initial[key] === refreshed[key]) continue
    const matches = (base: OrganizationDetailDraft) =>
      Object.keys(planOrgSave({ ...base, [key]: edits[key] }, base)).length === 0
    if (matches(initial) && !matches(refreshed)) delete pending[key]
  }
  return pending
}

// OrgSaveStep 分步保存的一步：label 是渲染给用户的步骤名（i18n 后的文本）。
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

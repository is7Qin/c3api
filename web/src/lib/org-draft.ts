// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织编辑器（/app/organizations）的**纯逻辑**：草稿投影 + 预填 + 三连写编排。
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

import type { components } from '@/lib/api/schema'

export type Organization = components['schemas']['Organization']
export type OrganizationDetail = components['schemas']['OrganizationDetail']
export type OrganizationGroupAssignment = components['schemas']['OrganizationGroupAssignment']

// AssignmentDraft 授予行草稿：group_id 与倍率都按文本编辑（前端只做拆分/拼接，
// 业务校验在 service：组必须存在且未软删、倍率 0..10）。
export type AssignmentDraft = { groupId: string; multiplier: string }

// OrganizationDetailDraft 编辑器状态：组织字段 + 成员/授予的**文本草稿**。
// 只有详情加载成功后才存在（null = 未就绪 ⇒ 禁止编辑/保存）。
export type OrganizationDetailDraft = {
  name: string
  status: Organization['Status']
  ownerText: string
  memberText: string
  assignments: AssignmentDraft[]
}

// parseIDList 逗号/空白分隔的 id 文本 → 去重后的 id 数组（空文本 = 空数组）。
// 明显手误（空/非数字/≤0）丢弃；非整数值透传给服务端 400（同 bodyFromAssignments：
// 替换式语义下静默丢成员 = 静默移除，选择权交还用户）。
export const parseIDList = (text: string): number[] => {
  const out: number[] = []
  const seen = new Set<number>()
  for (const part of text.split(/[\s,]+/)) {
    if (!part) continue
    const id = Number(part)
    if (!Number.isFinite(id) || id <= 0 || seen.has(id)) continue
    seen.add(id)
    out.push(id)
  }
  return out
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
    memberText: members.join(', '),
    assignments: draftFromAssignments(detail.group_assignments),
  }
}

// isOrgDraftReady 编辑/保存的唯一就绪判据：草稿存在**且**详情加载没失败。
// 详情失败后即使已预填过草稿，也禁止保存（保存 = 用可能过期的草稿覆盖服务端；更
// 要紧的是「读失败 → 空数组兜底」永远不允许）。
export const isOrgDraftReady = (draft: OrganizationDetailDraft | null, detailFailed: boolean): boolean =>
  draft !== null && !detailFailed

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

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 用户台组织页（/user/organization）owner 面的**纯逻辑**（spec org-admin-completeness S6）：
//
//   ① **转账幂等键的换代规则**（A12 的唯一断言面）——服务端对重复 `request_key` 是
//      「忽略载荷、返回原结果」（`internal/service/org_transfer.go` 的重放语义），所以：
//        - 同一份载荷的重试**必须复用**同一个 key（否则网络抖动重试 = 双记账）；
//        - 方向/金额/目标（以及 memo，见下）任一变更**必须换新 key**——沿用旧 key 会
//          「显示成功但未动账」。
//      换代判据是**载荷指纹**（`transferFingerprint`），不是「点了几次按钮」：页面把
//      `nextTransferKeyState` 的结果存进 state，成功后才重置基线（成功后同一载荷再提交
//      是**新**转账，不是重试）。
//   ② 转账提交体装配（金额走 `parseQuotaUSD`：单位 int64 精确整数，非法值前端**不发**）；
//   ③ 成员资金面提交体装配（`quotaMillisToInput`/`parseQuotaUSD` 的输入域，额度两态：
//      0 = 不限、> 0 = 上限；写 0 时服务端同时清零已用额）；
//   ④ 分页窗口（roster/audit 与 ledger/transfers 都是 limit + offset 真分页；后两者响应
//      不带 total ⇒ 「本页不满 limit」即末页，装配与末页判据在 ④ 统一）；
//   ⑤ 审计动作词表 → i18n 键（词表收敛在 Go 的 `domain.OrgAuditAction*`，前端只做展示映射）；
//   ⑥ owner 面查询的 **404 瞬态重试**判据（成员资格变更后 auth 快照经 invalidate 去抖
//      ~200ms 才重载，窗口期内 `/api/user/org*` 返回 404；只重试 owner 面的 404）。
//
// 页面只做渲染与交互；`node --test`（`org-owner.test.ts`）钉住 ①②③④⑤⑥。

import { parseQuotaUSD } from '../components/fmt.ts'
import { clampPageWindow } from './org-admin.ts'

// —— ① 转账：方向 / 载荷 / 幂等键 ——

export type OrgTransferDirection = 'in' | 'out'

// 方向选择器的两档（`in` = 个人→组织，`out` = 组织→成员）。顺序即下拉顺序。
export const ORG_TRANSFER_DIRECTIONS: OrgTransferDirection[] = ['in', 'out']

// out 的收款成员「缺省 = 调用者自己」由服务端定义；前端不猜，显式要求选人。
export interface TransferDraft {
  direction: OrgTransferDirection
  amountText: string
  /** out = 收款成员 id；in 忽略（服务端只允许缺省/调用者自己） */
  targetUserId: number | null
  memo: string
}

// 转账被阻断的原因（页面行内显示并把提交按钮置灰；**不发**一个必然 400 的请求）。
export type TransferProblem = { code: 'amount' | 'target' } | null

// transferAmountUnits 金额文本 → 单位（int64）；空/非法/0 → null。
// 0 不算合法转账（服务端 `amount_millis > 0`），所以这里就把 0 判成 null。
export const transferAmountUnits = (text: string): number | null => {
  const units = parseQuotaUSD(text)
  return units === null || units <= 0 ? null : units
}

export const transferProblem = (draft: TransferDraft): TransferProblem => {
  if (transferAmountUnits(draft.amountText) === null) return { code: 'amount' }
  if (draft.direction === 'out') {
    const target = draft.targetUserId
    if (target === null || !Number.isInteger(target) || target <= 0) return { code: 'target' }
  }
  return null
}

// transferFingerprint 载荷指纹：方向 + 金额（单位）+ 目标 + memo（trim）。
//
// 为什么 memo 也进指纹（spec 只点名「方向/金额/目标」）：服务端重放是**整份载荷忽略**，
// 只认 key。若 memo 变了却复用旧 key，用户看到「成功」但备注没变、账也没动——与
// 「金额变了复用旧 key」是同一种静默失败。指纹是载荷的**超集**，只会更安全。
export const transferFingerprint = (draft: TransferDraft): string => {
  const units = transferAmountUnits(draft.amountText)
  const target = draft.direction === 'out' ? String(draft.targetUserId ?? '') : ''
  return [draft.direction, units ?? '', target, draft.memo.trim()].join('|')
}

// TransferKeyState 幂等键基线：`null` = 没有在途载荷（下次提交必换新 key）。
export type TransferKeyState = { fingerprint: string; key: string } | null

// nextTransferKeyState **唯一**的换代判据（A12）：
//   - 指纹相同 ⇒ **原样返回**（同一引用）：重试复用同一 key，服务端重放不双记；
//   - 指纹不同 ⇒ 用 `gen()` 生成新 key（页面传 `crypto.randomUUID`）。
// 成功后调用方必须把基线重置为 `null`（`resetTransferKeyState`），否则「同样的金额再转
// 一次」会被当成重试而静默不动账。
export const nextTransferKeyState = (
  prev: TransferKeyState,
  draft: TransferDraft,
  gen: () => string,
): TransferKeyState => {
  const fingerprint = transferFingerprint(draft)
  if (prev !== null && prev.fingerprint === fingerprint) return prev
  return { fingerprint, key: gen() }
}

// resetTransferKeyState 提交成功后的基线复位（下一次同载荷 = 新转账，不是重试）。
export const resetTransferKeyState = (): TransferKeyState => null

// OrgTransferBody 线上提交体（与 `OrgTransferRequest` 同形；`request_key` 必填）。
export interface OrgTransferBody {
  direction: OrgTransferDirection
  amount_millis: number
  request_key: string
  target_user_id?: number | null
  memo?: string | null
}

// transferBody 草稿 + key → 提交体。**调用方必须先用 `transferProblem`**：这里对非法
// 金额抛错而不是返回半成品（静默发 0 金额= 无效请求，发错的金额更糟）。
export function transferBody(draft: TransferDraft, requestKey: string): OrgTransferBody {
  const units = transferAmountUnits(draft.amountText)
  if (units === null) throw new Error('transfer: invalid amount')
  if (requestKey.trim() === '') throw new Error('transfer: missing request_key')
  const body: OrgTransferBody = { direction: draft.direction, amount_millis: units, request_key: requestKey }
  // in 不带 target（服务端只允许缺省/调用者自己）；out 必带（已由 transferProblem 保证）。
  if (draft.direction === 'out') body.target_user_id = draft.targetUserId
  const memo = draft.memo.trim()
  body.memo = memo === '' ? null : memo
  return body
}

// —— ③ 成员资金面（owner 编辑 Dialog）——

// MemberFundsForm 成员资金面表单态（额度按 USD 文本编辑，开关是布尔）。
export interface MemberFundsForm {
  useOrgBalance: boolean
  fallbackPersonal: boolean
  limitText: string
}

// MemberFundsProblem `limit` = 额度输入非法（空串也非法：预填恒有值，空串意味着用户
// 清空了输入框——静默当成 0（= 不限）会意外放开额度上限）。
export type MemberFundsProblem = { code: 'limit' } | null

export const memberFundsProblem = (form: MemberFundsForm): MemberFundsProblem =>
  parseQuotaUSD(form.limitText) === null ? { code: 'limit' } : null

// OrgMemberFundsBody 线上提交体（三态缺省不改；这里总是三键齐发：开关与额度都在表单里）。
export interface OrgMemberFundsBody {
  use_org_balance: boolean
  fallback_personal: boolean
  spend_limit_millis: number
}

export function memberFundsBody(form: MemberFundsForm): OrgMemberFundsBody {
  const limit = parseQuotaUSD(form.limitText)
  if (limit === null) throw new Error('member funds: invalid spend limit')
  return {
    use_org_balance: form.useOrgBalance,
    fallback_personal: form.fallbackPersonal,
    spend_limit_millis: limit,
  }
}

// —— ④ 窗口参数 ——

// roster 与 audit 是**真分页**（服务端 limit≤200 + offset）；分页条候选 ≤ 200。
export const ORG_ROSTER_PAGE_SIZES = [10, 20, 50, 100] as const
export const ORG_ROSTER_LIMIT_DEFAULT = 20
export const ORG_AUDIT_LIMIT_DEFAULT = 20
// 搜索即添加/收款人候选的条数（spec S5 的 20 条同口径）。
export const ORG_OWNER_CANDIDATE_LIMIT = 20

// ledger / transfers 是**真分页**（S3.1 起端点支持 `limit` + `offset`）；响应仍是数组、
// **不带 total** ⇒ 与 audit 同口径「本页不满 limit 即末页」，前端不得伪造页码或按 total
// 算页数（`offset` 装配与末页判定由本文件的 orgLedgerWindow/orgLedgerLastPage 统一）。
export const ORG_LEDGER_LIMIT_OPTIONS = [20, 50, 100, 200] as const
export const ORG_LEDGER_LIMIT_DEFAULT = 20
export const ORG_LEDGER_LIMIT_MAX = 200

// OrgLedgerWindow ledger/transfers 的线上窗口（limit 裁剪 + offset 非负；服务端权威钳制的
// 本地镜像——limit ∈ [1,200]、非法/缺省回落 ORG_LEDGER_LIMIT_DEFAULT、offset 非法归零）。
export interface OrgLedgerWindow {
  limit: number
  offset: number
}

export function orgLedgerWindow(input: { limit: number; offset: number }): OrgLedgerWindow {
  const { limit, offset } = clampPageWindow({
    limit: input.limit,
    offset: input.offset,
    defaultLimit: ORG_LEDGER_LIMIT_DEFAULT,
  })
  return { limit, offset }
}

// orgLedgerLastPage 末页判据：响应不带 total ⇒ 本页行数 < limit 即末页（与 audit 同口径；
// 本页不满就是最后一页，下一页按钮据此禁用）。
export const orgLedgerLastPage = (rowCount: number, limit: number): boolean => rowCount < limit

// orgLedgerNextOffset / orgLedgerPrevOffset 翻页目标（上一页不得为负）。
export const orgLedgerNextOffset = (offset: number, limit: number): number => offset + limit
export const orgLedgerPrevOffset = (offset: number, limit: number): number => Math.max(0, offset - limit)

// —— ⑤ 审计动作词表 → i18n 键 ——

// 词表与 Go 的 `domain.OrgAuditAction*` 同集合（DB 只兜形状 CHECK，词表在 Go 常量里）。
// 未知动作**不是错误**（未来新增动作的旧前端不该崩）：渲染 `other` + 原文兜底。
// 返回类型是**字面量联合**（不是 string）：`t()` 的类型增广只接受已知 key 或模板字面量
// 联合，返回 `string` 会让调用点 tsc 报错——这也顺带钉住「词表外的动作只能落到 other」。
export type OrgAuditActionLabelKey =
  | 'user.organization.audit.action.transferIn'
  | 'user.organization.audit.action.transferOut'
  | 'user.organization.audit.action.memberRemove'
  | 'user.organization.audit.action.memberFunds'
  | 'user.organization.audit.action.budgetReset'
  | 'user.organization.audit.action.inviteCreate'
  | 'user.organization.audit.action.inviteRevoke'
  | 'user.organization.audit.action.inviteAccept'
  | 'user.organization.audit.action.orgPatch'
  | 'user.organization.audit.action.orgCreate'
  | 'user.organization.audit.action.other'

const ORG_AUDIT_ACTION_LABELS: Record<string, OrgAuditActionLabelKey> = {
  transfer_in: 'user.organization.audit.action.transferIn',
  transfer_out: 'user.organization.audit.action.transferOut',
  member_remove: 'user.organization.audit.action.memberRemove',
  member_funds: 'user.organization.audit.action.memberFunds',
  budget_reset: 'user.organization.audit.action.budgetReset',
  invite_create: 'user.organization.audit.action.inviteCreate',
  invite_revoke: 'user.organization.audit.action.inviteRevoke',
  invite_accept: 'user.organization.audit.action.inviteAccept',
  org_patch: 'user.organization.audit.action.orgPatch',
  org_create: 'user.organization.audit.action.orgCreate',
}

// orgAuditActionLabelKey 审计动作 → i18n 键（`user.organization.audit.action.*`）。
export const orgAuditActionLabelKey = (action: string): OrgAuditActionLabelKey =>
  ORG_AUDIT_ACTION_LABELS[action] ?? 'user.organization.audit.action.other'

// orgAuditActionKnown 只有测试与「未知动作」标记用：判断词表是否收录该动作。
export const orgAuditActionKnown = (action: string): boolean =>
  Object.prototype.hasOwnProperty.call(ORG_AUDIT_ACTION_LABELS, action)

// —— ⑥ owner 面查询的 404 瞬态重试（spec org-member-selfservice S6 / A13）——

// 成员资格变更（建组织 / 接受邀请等）后，后端 auth 快照经 invalidate 去抖（约 200ms，
// `internal/invalidate` 的 `DefaultWindow`）才重载；前端 mutation 成功后**立刻**失效并重取
// owner 面查询 ⇒ 窗口期内 `GET /api/user/org*` 是 404，react-query 缺省 `retry: 0` 会把
// 404 缓存成错误态直到手动刷新。只给 **owner 面**（路径 `/org*` 的 7 个主查询 +
// TransferDialog 成员候选 `targetQ`）挂这个重试：`/me/org` 的 404 是「无组织」空态
// （必须立刻渲染，不得被重试拖延），`/stats/capabilities` 不是 org 面；全局 QueryClient
// 的 `retry: 0` 与 `/app` 面都不动。
export const OWNER_ORG_RETRY_DELAY = 250

// ownerOrgRetry 判据：仅错误状态为 **404** 且失败次数未达上限（< 4）时重试——
// 4 次 × 250ms ≈ 1s，覆盖 ~200ms 的去抖窗口；其它 4xx 重试无意义，5xx 留给用户手动重试。
// **鸭子类型**读 `status`，不 import `ApiError`：`lib/*.ts` 零 `@/` 导入（`node --test`
// 解析不了路径别名），任何 `{ status }` 形状的对象都成立。
export function ownerOrgRetry(failureCount: number, error: unknown): boolean {
  return failureCount < 4 && (error as { status?: unknown } | null)?.status === 404
}

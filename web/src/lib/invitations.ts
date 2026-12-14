// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 邀请提示条的**纯逻辑**（spec org-member-selfservice S4 / A10）：渲染面判据（仅 /user*）、
// pending 过滤、过期判断、≤3 截断与「还有 N 条」计数、接受/拒绝的请求体与失效键清单。
//
// 组件 `components/invite-banner.tsx` 只做渲染与 react-query 接线；本文件不 import 任何
// 浏览器/生成物模块（`node --test` 可直接跑，用例见 `invitations.test.ts`）。
// 授权判据不在这里也不在组件里：服务端按登录邮箱匹配（歧义 409），前端只发 `{id}` 做定位。

// isInviteBannerPath 提示条只在用户台渲染：`/user` 精确或 `/user/` 前缀（管理台 /app 不渲染，
// 供应商子页在 /user/ 下按同一前缀规则一并覆盖）。
export const isInviteBannerPath = (pathname: string): boolean =>
  pathname === '/user' || pathname.startsWith('/user/')

// 单条展示上限：>3 条时只列 3 条并显示「还有 N 条」。
export const INVITE_BANNER_LIMIT = 3

// 本人邀请列表的 query key（**单点定义**：组件只 import，不本地另写字面量——与
// `lib/custom-pages.ts` 的 CUSTOM_PAGES_QUERY_KEY 同款约束）。
export const MY_INVITATIONS_QUERY_KEY = ['user', 'me', 'invitations'] as const

// 接受成功后的失效前缀键（spec S4）：成员资格（/me/org）、本人邀请列表、owner 面（/org*）
// 三块一起重取。`['user', 'org']` 同时覆盖 summary/members/invites/ledger/audit 等前缀键。
// 边界：不得升级成 `['user']` 整前缀——会命中 features/custom-pages 等开关缓存（web/AGENTS 明令禁止）。
export const INVITATION_ACCEPT_INVALIDATE_KEYS = [
  ['user', 'me', 'org'],
  ['user', 'me', 'invitations'],
  ['user', 'org'],
] as const

// InvitationView 提示条渲染所需的最小字段（与生成的 `MyInvitation` 结构兼容）。
export interface InvitationView {
  id: number
  org_name: string
  status: string
  expires_at: string
}

// isInvitationExpired 过期判据：`expires_at` 可解析且 ≤ now ⇒ 过期。不可解析**不算**过期
// （交给服务端判，不凭空隐藏一条真实邀请）。nowMs 由调用方传入（纯函数，用例可钉死时间）。
export const isInvitationExpired = (inv: { expires_at: string }, nowMs: number): boolean => {
  const at = Date.parse(inv.expires_at)
  return Number.isFinite(at) && at <= nowMs
}

// pendingInvitations 可操作的待接受邀请：status='pending' **且未过期**。
// 列表端点只回 pending，但过期的行在服务端状态机里仍是 pending（直到某次 accept 尝试才落
// expired 终态）⇒ 这里不把必然 400 的死操作摆给用户。
export function pendingInvitations<T extends InvitationView>(items: readonly T[], nowMs: number): T[] {
  return items.filter(inv => inv.status === 'pending' && !isInvitationExpired(inv, nowMs))
}

// inviteBannerView 截断：最多 `limit` 条可见 + 剩余条数（`more > 0` 时显示「还有 N 条」）。
export function inviteBannerView<T extends InvitationView>(
  items: readonly T[],
  nowMs: number,
  limit: number = INVITE_BANNER_LIMIT,
): { shown: T[]; more: number } {
  const pending = pendingInvitations(items, nowMs)
  const shown = pending.slice(0, Math.max(0, limit))
  return { shown, more: Math.max(0, pending.length - shown.length) }
}

// invitationActionBody accept/decline 的请求体（**只发 id**）：服务端要求 id 与 token 恰一
// （都给 ⇒ 400），token 只属于邮件链接/外部脚本；提示条永远走 id 定位。
export const invitationActionBody = (id: number): { id: number } => ({ id })

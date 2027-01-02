// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import type { components } from './api/schema.d.ts'

type Schema = components['schemas']
type Adjustment = Pick<Schema['BalanceLog'], 'ID' | 'UserID' | 'Source' | 'CreatedAt' | 'Amount'>
type Original = Pick<Schema['OrderDetail'],
  'id' | 'order_no' | 'user_id' | 'status' | 'kind' | 'exact_amount_usd' | 'pay_amount' | 'currency'>
export type OrderIntent =
  | { action: 'manual'; email: string; log?: Pick<Adjustment, 'ID' | 'CreatedAt' | 'Amount'>; body: Omit<Schema['ManualOrderRequest'], 'password'> }
  | { action: 'force_pay'; order: Required<Original>; body: Omit<Schema['ForcePayOrderRequest'], 'password'> }
  | { action: 'close'; order: Required<Original>; body: Omit<Schema['OrderCloseRequest'], 'password'> }

type Draft = {
  action: OrderIntent['action']
  order?: Original & Pick<Schema['OrderDetail'], 'can_force_pay'>
  force?: boolean
  user?: Schema['User']
  mode?: Schema['ManualOrderRequest']['mode']
  log?: Adjustment
  amount?: string
  receiptRef: string
  reason: string
}

export function validId(id?: number): id is number {
  return id != null && Number.isSafeInteger(id) && id > 0
}

export function isAdjustment(row: Adjustment, userId?: number) {
  return validId(userId) && validId(row.ID) && row.UserID === userId && row.Source === 'admin_adjust' && row.Amount > 0
}

// 只投影参与核对的标量。body 是无口令命令，重试不能拿新详情重建它。
export function orderIntent(draft: Draft): OrderIntent | null {
  const { action, force, mode, user, log } = draft
  const reason = draft.reason.trim()
  const ref = draft.receiptRef.trim()
  if ((action !== 'close' || force) && (!reason || [...reason].length > 256 || /\p{Cc}/u.test(reason))) return null
  if (action !== 'close' && !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,15}:[a-zA-Z0-9][a-zA-Z0-9._/-]{0,79}$/.test(ref)) return null
  const receipt_ref = ref.toUpperCase()
  if (action === 'manual') {
    const amount_usd = draft.amount?.trim()
    if (!validId(user?.ID) || user.Status !== 'active' || !user.Email || !mode) return null
    if (!amount_usd || !/^\d{1,7}(\.\d{1,2})?$/.test(amount_usd) || !/[1-9]/.test(amount_usd)) return null
    const body = { mode, user_id: user.ID, amount_usd, receipt_ref, reason }
    if (mode === 'credit') return { action, email: user.Email, body }
    if (!log || !isAdjustment(log, user.ID)) return null
    const { ID, CreatedAt, Amount } = log
    return { action, email: user.Email, log: { ID, CreatedAt, Amount }, body: { ...body, balance_log_id: ID } }
  }
  if (!draft.order) return null
  const { id, order_no, user_id, status, kind, exact_amount_usd, pay_amount, currency, can_force_pay } = draft.order
  if (!validId(id) || !validId(user_id) || !order_no || !kind || !exact_amount_usd || !pay_amount || !currency) return null
  const order = { id, order_no, user_id, status, kind, exact_amount_usd, pay_amount, currency }
  if (action === 'close') {
    return status === 'pending' ? { action, order, body: force ? { force, reason } : {} } : null
  }
  if (!can_force_pay || (status !== 'pending' && status !== 'closed')) return null
  return { action, order, body: { order_no, expected_status: status, receipt_ref, reason } }
}

// 两边都来自上面同一份定序投影，不比较整条 API 响应（例如无关的失败次数）。
export function sameIntent(a: OrderIntent | null, b: OrderIntent | null) {
  return !!a && !!b && JSON.stringify(a) === JSON.stringify(b)
}

export function currentRead(
  state: { status: string; fetchStatus: string; isInvalidated: boolean; data: unknown } | undefined,
  data: unknown,
) {
  return state?.status === 'success' && state.fetchStatus === 'idle' && !state.isInvalidated && state.data === data
}

// credited 只标记本次网关处理，不代表订阅已发放；并发补收后它也可能为 false。
export function gatewayReceiptKey(action: 'sync' | 'close', order: Pick<Original, 'status' | 'kind'>, credited: boolean) {
  if (order.status !== 'paid') return action === 'close' ? 'orders.closed' : 'orders.syncDone'
  if (order.kind === 'subscription') return action === 'close' ? 'orders.closeSubscriptionPaid' : 'orders.syncSubscriptionPaid'
  if (order.kind === 'topup' && credited) return action === 'close' ? 'orders.closeCredited' : 'orders.syncCredited'
  return action === 'close' ? 'orders.closePaid' : 'orders.syncPaid'
}

export function receiptKey(result: Pick<Schema['OrderReceipt'], 'effect' | 'replayed'>) {
  if (result.replayed) return 'orders.manual.replayed'
  if (result.effect === 'existing_credit_linked') return 'orders.manual.linked'
  if (result.effect === 'subscription_issued') return 'orders.manual.issued'
  return 'orders.manual.credited'
}

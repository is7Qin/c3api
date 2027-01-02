// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { it } from 'node:test'
import assert from 'node:assert/strict'
import { paymentLink } from './wallet-mode.ts'
import {
  isAdjustment, currentRead, gatewayReceiptKey, orderIntent, receiptKey, sameIntent,
} from './order-confirmation.ts'

const user = { ID: 3, Email: 'credit@example.invalid', Status: 'active' } as const
const log = { ID: 11, UserID: 3, Source: 'admin_adjust', Amount: 1.03, CreatedAt: '2026-08-02T00:00:00Z' } as const
const receipt = { receiptRef: ' bank:Tx-1 ', reason: ' settled ' }
const manual = { action: 'manual', mode: 'link_adjustment', user, log, amount: '1.03', ...receipt } as const
const order = { id: 7, order_no: 'P7', user_id: 3, status: 'pending', kind: 'subscription',
  exact_amount_usd: '9007199.254740993', pay_amount: '12.34', currency: 'CNY', can_force_pay: true } as const
const pay = { action: 'force_pay', order, ...receipt } as const

it('新增必须选择有效用户和模式；换人不能沿用旧流水，直接加款不携带流水 ID', () => {
  assert.equal(orderIntent({ ...manual, mode: undefined }), null)
  assert.equal(orderIntent({ ...manual, user: { ...user, Status: 'disabled' } }), null)
  assert.equal(orderIntent({ ...manual, user: { ...user, ID: 5 } }), null)
  assert.equal(orderIntent({ ...manual, log: undefined }), null)
  const credit = { user_id: 3, amount_usd: '1.03', receipt_ref: 'BANK:TX-1', reason: 'settled' }
  assert.deepEqual(orderIntent({ ...manual, mode: 'credit' })?.body, { ...credit, mode: 'credit' })
  assert.deepEqual(orderIntent(manual)?.body, { ...credit, mode: 'link_adjustment', balance_log_id: 11 })
})

it('只列本人的正向人工调账，不用浮点展示金额判断相等', () => {
  assert.ok(isAdjustment(log, 3))
  for (const patch of [{ Amount: -1 }, { Amount: 0 }, { Source: 'redemption' }, { UserID: 5 }] as const) {
    assert.equal(isAdjustment({ ...log, ...patch }, 3), false)
    assert.equal(orderIntent({ ...manual, log: { ...log, ...patch } }), null)
  }
  const amount = '9007199.25'
  assert.equal(orderIntent({ ...manual, amount, log: { ...log, Amount: Number('9007199.250000001') } })?.body.amount_usd, amount)
})

it('所有操作拒绝非正数与不安全的用户、订单和流水 ID', () => {
  for (const id of [-1, 0, 1.1, NaN, Number.MAX_SAFE_INTEGER + 1]) {
    assert.equal(orderIntent({ ...manual, mode: 'credit', user: { ...user, ID: id } }), null)
    assert.equal(orderIntent({ ...manual, log: { ...log, ID: id } }), null)
    assert.equal(orderIntent({ ...pay, order: { ...order, id } }), null)
    assert.equal(orderIntent({ ...pay, order: { ...order, user_id: id } }), null)
    assert.equal(orderIntent({ ...pay, action: 'close', order: { ...order, id } }), null)
  }
})

it('金额、原因与凭证号按线缆边界拒绝，不截断或先把非 ASCII 转大写', () => {
  for (const amount of ['', '0.00', '-1', '1e3', '1.234', '10000000']) assert.equal(orderIntent({ ...manual, amount }), null)
  for (const receiptRef of [' ', 'abc', 'ß:x', 'A:-x', `B:${'1'.repeat(81)}`]) assert.equal(orderIntent({ ...pay, receiptRef }), null)
  for (const reason of ['  ', 'abc\u0000d', '字'.repeat(257)]) assert.equal(orderIntent({ ...manual, reason }), null)
  assert.ok(orderIntent({ ...manual, amount: '9999999.99', reason: '字'.repeat(256) }))
})

it('补收和新增的凭证号均按来源 1–16 位、编号 1–80 位分别校验首字符和分隔符', () => {
  const max = `a_-${'1'.repeat(13)}:0./_-${'x'.repeat(75)}`
  for (const draft of [pay, manual]) {
    assert.equal(orderIntent({ ...draft, receiptRef: ` ${max} ` })?.body.receipt_ref, max.toUpperCase())
    assert.ok(orderIntent({ ...draft, receiptRef: '0:a' }))
    for (const receiptRef of [`z${max}`, `${max}z`, '-A:0', 'A:_0', 'A.B:0', 'A/B:0', 'A:B:0']) {
      assert.equal(orderIntent({ ...draft, receiptRef }), null)
    }
  }
})

it('仅用已确认时的原单事实生成补收命令，同 ID 的新状态不能悄悄替换旧状态', () => {
  const intent = orderIntent(pay)
  assert.equal(intent?.order.exact_amount_usd, '9007199.254740993')
  assert.deepEqual(intent?.body, { order_no: 'P7', expected_status: 'pending', receipt_ref: 'BANK:TX-1', reason: 'settled' })
  assert.ok(sameIntent(intent, orderIntent({ ...pay, order: { ...order } })))
  for (const patch of [
    { id: 8 }, { user_id: 4 }, { order_no: 'P8' }, { status: 'closed', kind: 'topup' }, { kind: 'topup' },
    { exact_amount_usd: '9007199.254740994' }, { pay_amount: '12.35' }, { currency: 'USD' }, { can_force_pay: false },
  ] as const) assert.ok(!sameIntent(intent, orderIntent({ ...pay, order: { ...order, ...patch } })))
  assert.equal(orderIntent({ ...pay, order: { ...order, status: 'paid' } }), null)
  assert.equal(orderIntent({ ...pay, order: { ...order, exact_amount_usd: undefined } }), null)
  assert.equal(orderIntent({ ...pay, order: { ...order, can_force_pay: false } }), null)
  assert.equal(orderIntent({ ...pay, order: { ...order, kind: 'topup', status: 'closed' } })?.body.expected_status, 'closed')
})

it('普通关单没有口令和原因，强关仅冻结原因及强制标志', () => {
  const close = { ...pay, action: 'close' } as const
  assert.deepEqual(orderIntent(close)?.body, {})
  assert.equal(orderIntent({ ...close, force: true, reason: ' ' }), null)
  assert.deepEqual(orderIntent({ ...close, force: true })?.body, { force: true, reason: 'settled' })
  assert.equal(orderIntent({ ...close, order: { ...order, status: 'closed' } }), null)
})

it('当前查询必须成功、空闲、未失效且仍为渲染的快照', () => {
  const q = { status: 'success', fetchStatus: 'idle', isInvalidated: false, data: order }
  assert.ok(currentRead(q, order))
  for (const patch of [{ status: 'error' }, { fetchStatus: 'fetching' }, { fetchStatus: 'paused' }, { isInvalidated: true }, { data: { ...order } }]) {
    assert.equal(currentRead({ ...q, ...patch }, order), false)
  }
})

it('订阅查单和关单的 paid 只确认付款，不能凭 credited 推断已发放', () => {
  const paid = { kind: 'subscription', status: 'paid' } as const
  for (const credited of [true, false]) {
    assert.equal(gatewayReceiptKey('sync', paid, credited), 'orders.syncSubscriptionPaid')
    assert.equal(gatewayReceiptKey('close', paid, credited), 'orders.closeSubscriptionPaid')
  }
  assert.equal(receiptKey({ effect: 'subscription_issued', replayed: false }), 'orders.manual.issued')
})

it('查单未新增时仍按回执区分并发已付与待付，仅实际充值提示余额入账', () => {
  const paid = { kind: 'topup', status: 'paid' } as const
  assert.equal(gatewayReceiptKey('sync', paid, false), 'orders.syncPaid')
  assert.equal(gatewayReceiptKey('close', paid, false), 'orders.closePaid')
  assert.equal(gatewayReceiptKey('sync', paid, true), 'orders.syncCredited')
  assert.equal(gatewayReceiptKey('close', paid, true), 'orders.closeCredited')
  assert.equal(gatewayReceiptKey('sync', order, false), 'orders.syncDone')
  assert.equal(gatewayReceiptKey('close', { ...order, status: 'closed' }, false), 'orders.closed')
})

it('三种回执重放均不提示再次到账', () => {
  for (const effect of ['balance_credited', 'subscription_issued', 'existing_credit_linked'] as const) {
    assert.equal(receiptKey({ effect, replayed: true }), 'orders.manual.replayed')
    assert.notEqual(receiptKey({ effect, replayed: false }), 'orders.manual.replayed')
  }
})

it('钱包已付人工充值单不能继续支付', () => {
  const paid = { id: 7, status: 'paid', pay_type: 'manual', order_no: 'P7', amount_usd: '1.03',
    pay_amount: '1.03', currency: 'USD', paid_at: '2026-08-02T00:00:00Z',
    created_at: '2026-08-02T00:00:00Z', expires_at: '2026-08-02T00:00:00Z' } as const
  assert.equal(paymentLink(paid, 0), null)
})

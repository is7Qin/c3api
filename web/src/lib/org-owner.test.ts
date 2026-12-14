// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 用户台 owner 面纯逻辑的回归（spec org-admin-completeness §9 A12）：
//
// 最要紧的一组是**转账 `request_key` 换代规则**（A12 的断言）：
//   - 同一载荷重试 ⇒ 复用同一 key（否则重试 = 双记账）；
//   - 方向 / 金额 / 目标 / memo 任一变更 ⇒ 换新 key（否则显示成功但未动账）；
//   - 成功后基线复位 ⇒ 同一载荷再提交是新转账（新 key）。
// 其余：金额/额度转换的拒绝面（前端不发必然 400 的请求）、窗口上限镜像、审计词表映射。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'

import {
  ORG_LEDGER_LIMIT_DEFAULT,
  ORG_LEDGER_LIMIT_MAX,
  ORG_LEDGER_LIMIT_OPTIONS,
  ORG_ROSTER_PAGE_SIZES,
  ORG_TRANSFER_DIRECTIONS,
  memberFundsBody,
  memberFundsProblem,
  nextTransferKeyState,
  orgAuditActionKnown,
  orgAuditActionLabelKey,
  orgWindowLimit,
  resetTransferKeyState,
  transferAmountUnits,
  transferBody,
  transferFingerprint,
  transferProblem,
  type TransferDraft,
} from './org-owner.ts'
import { PAGE_LIMIT_MAX } from './org-admin.ts'

// seqGen 确定性 key 生成器（生产传 crypto.randomUUID；测试要可断言）。
const seqGen = () => {
  let n = 0
  return () => `k${++n}`
}

const draft = (patch: Partial<TransferDraft> = {}): TransferDraft => ({
  direction: 'in',
  amountText: '1.25',
  targetUserId: null,
  memo: '',
  ...patch,
})

describe('转账幂等键换代（A12）', () => {
  it('同一载荷重试 ⇒ 复用同一个 key（对象引用也不变）', () => {
    const gen = seqGen()
    const first = nextTransferKeyState(null, draft(), gen)
    assert.deepEqual(first, { fingerprint: transferFingerprint(draft()), key: 'k1' })
    const retry = nextTransferKeyState(first, draft(), gen)
    assert.equal(retry, first, '同载荷必须返回同一基线（含同一 key）')
    assert.equal((retry as { key: string }).key, 'k1')
  })

  it('方向变更 ⇒ 换新 key', () => {
    const gen = seqGen()
    const first = nextTransferKeyState(null, draft(), gen)
    const next = nextTransferKeyState(first, draft({ direction: 'out', targetUserId: 7 }), gen)
    assert.equal((first as { key: string }).key, 'k1')
    assert.equal((next as { key: string }).key, 'k2')
  })

  it('金额变更 ⇒ 换新 key（含大小写不同但等值的写法视为同一载荷）', () => {
    const gen = seqGen()
    const first = nextTransferKeyState(null, draft({ amountText: '1.25' }), gen)
    assert.equal((nextTransferKeyState(first, draft({ amountText: '2' }), gen) as { key: string }).key, 'k2')
    // 1.25 与 1.250000000 是同一份金额（都是 1250000000 单位）⇒ 同 key
    const same = nextTransferKeyState(first, draft({ amountText: '1.250000000' }), gen)
    assert.equal(same, first)
  })

  it('目标变更 ⇒ 换新 key（out 的收款人换了还复用旧 key = 钱进错人却显示成功）', () => {
    const gen = seqGen()
    const inDraft = draft({ direction: 'out', targetUserId: 7 })
    const first = nextTransferKeyState(null, inDraft, gen)
    const next = nextTransferKeyState(first, draft({ direction: 'out', targetUserId: 8 }), gen)
    assert.equal((next as { key: string }).key, 'k2')
  })

  it('in 的 target 不参与指纹（in 忽略收款人，服务端只允许缺省/自己）', () => {
    const a = transferFingerprint(draft({ direction: 'in', targetUserId: null }))
    const b = transferFingerprint(draft({ direction: 'in', targetUserId: 7 }))
    assert.equal(a, b)
  })

  it('memo 变更 ⇒ 换新 key（重放语义忽略整份载荷，memo 变了复用旧 key 同样静默失败）', () => {
    const gen = seqGen()
    const first = nextTransferKeyState(null, draft({ memo: 'first' }), gen)
    const next = nextTransferKeyState(first, draft({ memo: 'second' }), gen)
    assert.equal((next as { key: string }).key, 'k2')
    // memo 两端空白不算变更
    assert.equal(nextTransferKeyState(first, draft({ memo: '  first  ' }), gen), first)
  })

  it('成功后基线复位 ⇒ 同一载荷再提交是**新转账**（新 key）', () => {
    const gen = seqGen()
    const first = nextTransferKeyState(null, draft(), gen)
    const afterSuccess = resetTransferKeyState()
    assert.equal(afterSuccess, null)
    const next = nextTransferKeyState(afterSuccess, draft(), gen)
    assert.equal((next as { key: string }).key, 'k2', '成功后再转同样金额必须换新 key，否则服务端重放不动账')
  })
})

describe('转账金额与提交体', () => {
  it('金额走 parseQuotaUSD：非法/空/0/负数一律不发（前端挡，不换一个 400）', () => {
    assert.equal(transferAmountUnits('1.25'), 1_250_000_000)
    assert.equal(transferAmountUnits('0.000000001'), 1)
    for (const bad of ['', '   ', '0', 'abc', '-1', '1e3', '1.2.3', '0.0000000001']) {
      assert.equal(transferAmountUnits(bad), null, `非法金额必须挡下：${JSON.stringify(bad)}`)
      assert.deepEqual(transferProblem(draft({ amountText: bad })), { code: 'amount' })
    }
  })

  it('out 必须选 active 成员（未选 ⇒ target 阻断；in 不要求）', () => {
    assert.deepEqual(transferProblem(draft({ direction: 'out' })), { code: 'target' })
    assert.equal(transferProblem(draft({ direction: 'out', targetUserId: 7 })), null)
    assert.equal(transferProblem(draft({ direction: 'in', targetUserId: null })), null)
  })

  it('提交体：单位是整数、memo 空 ⇒ null、in 不带 target、request_key 必填', () => {
    assert.deepEqual(transferBody(draft({ amountText: '1.25' }), 'key-1'), {
      direction: 'in',
      amount_millis: 1_250_000_000,
      request_key: 'key-1',
      memo: null,
    })
    assert.deepEqual(transferBody(draft({ direction: 'out', targetUserId: 7, memo: ' rent ' }), 'key-2'), {
      direction: 'out',
      amount_millis: 1_250_000_000,
      request_key: 'key-2',
      target_user_id: 7,
      memo: 'rent',
    })
    assert.throws(() => transferBody(draft({ amountText: '0' }), 'key-3'), /invalid amount/)
    assert.throws(() => transferBody(draft(), '  '), /missing request_key/)
    assert.deepEqual(ORG_TRANSFER_DIRECTIONS, ['in', 'out'])
  })
})

describe('成员资金面提交体（额度两态）', () => {
  it('额度用 parseQuotaUSD 精确缩放；开关原样提交', () => {
    assert.deepEqual(
      memberFundsBody({ useOrgBalance: true, fallbackPersonal: false, limitText: '12.5' }),
      { use_org_balance: true, fallback_personal: false, spend_limit_millis: 12_500_000_000 },
    )
    // 0 = 不限（服务端同时清零已用额）——合法，不阻断
    assert.equal(memberFundsProblem({ useOrgBalance: false, fallbackPersonal: true, limitText: '0' }), null)
    assert.deepEqual(
      memberFundsBody({ useOrgBalance: false, fallbackPersonal: true, limitText: '0' }),
      { use_org_balance: false, fallback_personal: true, spend_limit_millis: 0 },
    )
  })

  it('空/非法额度阻断（空串不得被当成 0 = 不限：那会静默放开上限）', () => {
    for (const bad of ['', '  ', 'abc', '-1', '1e3', '0.0000000001']) {
      assert.deepEqual(memberFundsProblem({ useOrgBalance: true, fallbackPersonal: true, limitText: bad }), { code: 'limit' })
      assert.throws(() => memberFundsBody({ useOrgBalance: true, fallbackPersonal: true, limitText: bad }), /invalid spend limit/)
    }
  })
})

describe('窗口参数与审计词表', () => {
  it('roster 页大小与 ledger 窗口都不超过服务端上限 200', () => {
    for (const n of ORG_ROSTER_PAGE_SIZES) assert.ok(n >= 1 && n <= PAGE_LIMIT_MAX)
    for (const n of ORG_LEDGER_LIMIT_OPTIONS) assert.ok(n >= 1 && n <= ORG_LEDGER_LIMIT_MAX)
    assert.equal(ORG_LEDGER_LIMIT_MAX, PAGE_LIMIT_MAX)
    assert.equal(orgWindowLimit(500, ORG_LEDGER_LIMIT_DEFAULT), 200)
    assert.equal(orgWindowLimit(0, ORG_LEDGER_LIMIT_DEFAULT), 1)
    assert.equal(orgWindowLimit(Number.NaN, ORG_LEDGER_LIMIT_DEFAULT), ORG_LEDGER_LIMIT_DEFAULT)
  })

  it('审计动作词表覆盖 Go 侧十个常量，未知动作回退 other（旧前端不崩）', () => {
    const known = [
      'transfer_in', 'transfer_out', 'member_remove', 'member_funds',
      'budget_reset', 'invite_create', 'invite_revoke', 'invite_accept',
      'org_patch', 'org_create',
    ]
    for (const action of known) {
      assert.equal(orgAuditActionKnown(action), true, `词表漏了 ${action}`)
      assert.match(orgAuditActionLabelKey(action), /^user\.organization\.audit\.action\.[a-zA-Z]+$/)
    }
    assert.equal(orgAuditActionKnown('future_action'), false)
    assert.equal(orgAuditActionLabelKey('future_action'), 'user.organization.audit.action.other')
    // 原型链上的名字不得被当成词表命中
    assert.equal(orgAuditActionKnown('toString'), false)
  })
})

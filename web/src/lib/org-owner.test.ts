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
import { readFileSync } from 'node:fs'

import {
  ORG_LEDGER_LIMIT_DEFAULT,
  ORG_LEDGER_LIMIT_MAX,
  ORG_LEDGER_LIMIT_OPTIONS,
  ORG_ROSTER_PAGE_SIZES,
  ORG_TRANSFER_DIRECTIONS,
  OWNER_ORG_RETRY_DELAY,
  memberFundsBody,
  memberFundsProblem,
  nextTransferKeyState,
  orgAuditActionKnown,
  orgAuditActionLabelKey,
  orgLedgerLastPage,
  orgLedgerNextOffset,
  orgLedgerPrevOffset,
  orgLedgerWindow,
  ownerOrgRetry,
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
  })

  // A5（org-member-selfservice S3.1 / S4）：ledger/transfers 的 offset 真分页是**前端装配 +
  // 末页判定**两半——响应不带 total，「本页不满 limit」是服务端契约给出的唯一末页信号。
  it('A5 ledger offset 装配：limit 夹到 [1,200]、offset 非负整数（非法归零）', () => {
    assert.deepEqual(orgLedgerWindow({ limit: 50, offset: 0 }), { limit: 50, offset: 0 })
    assert.deepEqual(orgLedgerWindow({ limit: 50, offset: 100 }), { limit: 50, offset: 100 }, '第 2 页 offset = 上一页 limit')
    assert.deepEqual(orgLedgerWindow({ limit: 500, offset: 0 }), { limit: 200, offset: 0 }, 'limit 越上限夹到 200（服务端权威钳制镜像）')
    assert.deepEqual(orgLedgerWindow({ limit: 0, offset: 0 }), { limit: 1, offset: 0 }, 'limit 下限 1')
    assert.deepEqual(
      orgLedgerWindow({ limit: Number.NaN, offset: Number.NaN }),
      { limit: ORG_LEDGER_LIMIT_DEFAULT, offset: 0 },
      '非法 limit/offset 回落缺省（offset 负数归零）',
    )
    assert.deepEqual(orgLedgerWindow({ limit: 20, offset: -5 }), { limit: 20, offset: 0 })
    assert.deepEqual(orgLedgerWindow({ limit: 20, offset: 40.9 }), { limit: 20, offset: 40 }, 'offset 取整不四舍五入')
  })

  it('A5 末页判定：本页不满 limit 即末页（无 total）；满页才允许翻下一页', () => {
    assert.equal(orgLedgerLastPage(0, 20), true, '空页 = 末页')
    assert.equal(orgLedgerLastPage(19, 20), true, '不满 limit = 末页')
    assert.equal(orgLedgerLastPage(20, 20), false, '满页 = 还有下一页')
    assert.equal(orgLedgerLastPage(25, 20), false, '多于 limit（服务端裁剪到 limit）仍按满页看待')
    // 翻页目标：上一页不得为负；下一页 = 本页 offset + limit（与 limit 无关地累加）
    assert.equal(orgLedgerNextOffset(0, 20), 20)
    assert.equal(orgLedgerNextOffset(40, 20), 60)
    assert.equal(orgLedgerPrevOffset(40, 20), 20)
    assert.equal(orgLedgerPrevOffset(0, 20), 0)
    assert.equal(orgLedgerPrevOffset(10, 20), 0, '不足一页的 offset 也收敛到 0')
  })

  it('A5 流水真分页接线：页面走 orgLedgerWindow/翻页助手，client 带 offset，不再有「最新 N 行」窗口文案', () => {
    const page = readFileSync(new URL('../pages/user/organization.tsx', import.meta.url), 'utf8')
    const client = readFileSync(new URL('./api/client.ts', import.meta.url), 'utf8')
    assert.match(page, /orgLedgerWindow\(\{ limit, offset \}\)/, '页面必须经 orgLedgerWindow 装配窗口')
    assert.match(page, /queryKey: \['user', 'org', 'ledger', window\]/, 'query key 必须随窗口变化（翻页即新查询）')
    assert.match(page, /userApi\.getUserOrgLedger\(window\)/, '窗口（含 offset）必须透传给 client')
    assert.match(page, /orgLedgerLastPage\(rows\.length, window\.limit\)/, '末页判据必须走共享实现')
    assert.match(page, /orgLedgerNextOffset\(window\.offset, window\.limit\)/)
    assert.match(page, /orgLedgerPrevOffset\(window\.offset, window\.limit\)/)
    assert.match(page, /t\('list\.prev'\)/, '流水表必须有「上一页」')
    assert.match(page, /t\('list\.next'\)/, '流水表必须有「下一页」')
    assert.match(client, /getUserOrgLedger = \(p\?: \{ limit\?: number; offset\?: number \}\)/)
    for (const [name, src] of [['page', page], ['client', client]] as const) {
      assert.ok(!src.includes('windowOption'), `${name} 残留「最新 N 行」窗口文案键（应为分页页大小）`)
    }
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

// A13（spec org-member-selfservice S6）：owner 面查询的 404 瞬态重试判据。
// 页面形状（哪些 useQuery 挂 retry/retryDelay）在 `lib/org-pages.test.ts` 的 A13 形状门；
// 这里钉住纯函数本身：只重试 404 且失败次数未达上限，其它错误/形状一律不重试。
describe('owner 面 404 瞬态重试（A13）', () => {
  it('status=404 且 failureCount<4 ⇒ true；failureCount 达 4 ⇒ false', () => {
    const notFound = { status: 404 }
    for (const n of [0, 1, 2, 3]) {
      assert.equal(ownerOrgRetry(n, notFound), true, `404 + failureCount=${n} 必须重试（invalidate 去抖窗口内的瞬态 404）`)
    }
    assert.equal(ownerOrgRetry(4, notFound), false, '失败 4 次后必须停止重试（不无限重试）')
    assert.equal(ownerOrgRetry(5, notFound), false)
  })

  it('非 404 / 空 / 非对象 / 非数字状态一律不重试', () => {
    const errors: unknown[] = [
      { status: 500 },
      { status: 401 },
      { status: 403 },
      { status: 409 },
      { status: '404' },
      {},
      null,
      undefined,
      '404',
      404,
      new Error('boom'),
    ]
    for (const err of errors) {
      assert.equal(ownerOrgRetry(0, err), false, `非 404 错误不得重试：${String(err)}`)
    }
    // 鸭子类型：不要求是 ApiError 实例（lib 层不 import @/），任何 { status } 对象都成立
    assert.equal(ownerOrgRetry(0, new (class { status = 404 })()), true)
    assert.equal(OWNER_ORG_RETRY_DELAY, 250, '重试间隔 250ms 必须覆盖 invalidate 去抖 ~200ms 的窗口')
  })
})

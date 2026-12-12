// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 成员额度进度条的纯逻辑回归（P5 spec §9.3 + 用户裁决 E）：**三态**必须各有独立用例，
// 且边界（limit==0 不限 / used==limit 超额起点）必须逐值锁定。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  orgBudgetOverspent,
  orgBudgetPercent,
  orgBudgetRemaining,
  orgBudgetState,
} from './org-budget.ts'

describe('额度三态：不限 / 正常 / 超额', () => {
  it('limit == 0 ⇒ unlimited（0 = 不限，不是 0 额度）', () => {
    const b = { limitMillis: 0, usedMillis: 12_345 }
    assert.equal(orgBudgetState(b), 'unlimited')
    assert.equal(orgBudgetPercent(b), null, '不限时不渲染百分比进度')
    assert.equal(orgBudgetRemaining(b), null, '不限时没有剩余额概念')
    assert.equal(orgBudgetOverspent(b), 0)
  })

  it('limit < 0（脏值）也按不限处理（fail-open 到「不限制」，不渲染 0%）', () => {
    assert.equal(orgBudgetState({ limitMillis: -1, usedMillis: 10 }), 'unlimited')
  })

  it('0 < used < limit ⇒ normal，百分比 = used/limit', () => {
    const b = { limitMillis: 1_000, usedMillis: 250 }
    assert.equal(orgBudgetState(b), 'normal')
    assert.equal(orgBudgetPercent(b), 25)
    assert.equal(orgBudgetRemaining(b), 750)
    assert.equal(orgBudgetOverspent(b), 0)
  })

  it('used == limit ⇒ over（超额起点，不是「刚好用完」的正常态）', () => {
    const b = { limitMillis: 1_000, usedMillis: 1_000 }
    assert.equal(orgBudgetState(b), 'over')
    assert.equal(orgBudgetPercent(b), 100)
    assert.equal(orgBudgetRemaining(b), 0)
    assert.equal(orgBudgetOverspent(b), 0)
  })

  it('used > limit ⇒ over，百分比 clamp 到 100、超额量 = used − limit', () => {
    const b = { limitMillis: 1_000, usedMillis: 1_750 }
    assert.equal(orgBudgetState(b), 'over')
    assert.equal(orgBudgetPercent(b), 100)
    assert.equal(orgBudgetRemaining(b), 0, '超额时剩余不出现负数')
    assert.equal(orgBudgetOverspent(b), 750)
  })

  it('used == 0 ⇒ normal、0%', () => {
    const b = { limitMillis: 1_000, usedMillis: 0 }
    assert.equal(orgBudgetState(b), 'normal')
    assert.equal(orgBudgetPercent(b), 0)
    assert.equal(orgBudgetRemaining(b), 1_000)
  })

  it('毫分精度不被取整丢掉（25.5% 保留小数）', () => {
    assert.equal(orgBudgetPercent({ limitMillis: 1_000, usedMillis: 255 }), 25.5)
  })
})

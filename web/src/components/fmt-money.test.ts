// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 金额/倍率 formatter 的行为门禁（spec money-unit-scale §S3，验收 A8）。
//
// 两件事必须钉死，因为它们都是「静默算错」而不是「报错」：
// ① **金额的刻度**：后端单位从毫分（1e-5 USD）改成 1e-9 USD，前端的 `100_000` 若漏改，
//    余额 $1 会显示成 $0.0001；5 位定点若漏改，`$6e-7`（100 token × $0.0060/M 的真值）
//    会被抹成 $0.00000——这正是用户看到的「小额归零」的前端一半。
// ② **倍率与单位解耦**：倍率是万分数 bp 的业务语义，最多 4 位小数；`toFixed(1)` 会把
//    0.04 显示成 `×0.0`（用户实测反馈②）。输入侧 `0 < v < 0.0001` 必须被拦（后端 400，
//    前端同判据），且**不得**四舍五入成 0（那会把用户的 0.00004 静默变成免费）。
//
// 运行：`node --test`（Node 内置运行器原生跑 TS，零新依赖；本仓无 jsdom，渲染层不测）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  MIN_MULTIPLIER_STEP,
  fmtMultiplier,
  fmtUSD,
  formatCost,
  formatPerMillionPriceUSD,
  formatPricePerMillion,
  formatQuotaMillis,
  formatUSD,
  formatUnitPriceUSD,
  parseMultiplierInput,
  parseQuotaUSD,
  quotaMillisToInput,
} from './fmt.ts'

describe('金额：单位 = 1e-9 USD', () => {
  it('★ formatCost 不把小额抹成 0（$6e-7 = 100 token × $0.0060/M 的真值）', () => {
    // 600 单位 = $0.0000006：旧 5 位定点会渲染成 "$0.00000"（与 0 无法区分）。
    assert.equal(formatCost(600), '$0.0000006')
    // 24 单位（0.04×）与 6 单位（0.01×）：spec §1 的两个档位，都必须是可读的非零金额。
    assert.equal(formatCost(24), '$0.000000024')
    assert.equal(formatCost(6), '$0.000000006')
    // 整数金额去尾零（不是 $3.250000000）。
    assert.equal(formatCost(3_250_000_000), '$3.25')
    assert.equal(formatCost(1_000_000_000), '$1')
    // 0/空 = 未计费（—），与真实的 $0 区分。
    assert.equal(formatCost(0), '—')
    assert.equal(formatCost(null), '—')
    assert.equal(formatCost(undefined), '—')
  })

  it('★ formatUSD（统计面 USD 浮点）同样是 9 位去尾零', () => {
    assert.equal(formatUSD(0.0000006), '$0.0000006')
    assert.equal(formatUSD(3.25), '$3.25')
    assert.equal(formatUSD(0), '—')
    assert.equal(formatUSD(null), '—')
  })

  it('★ formatPricePerMillion 同样是 9 位去尾零（$6e-7/M 不抹成 $0.0000/M）', () => {
    assert.equal(formatPricePerMillion(3.5), '$3.5/M')
    assert.equal(formatPricePerMillion(0.006), '$0.006/M')
    // 旧实现 `toFixed(4)` 在这里渲染 "$0.0000/M"：小额价与「免费」不可区分。
    assert.equal(formatPricePerMillion(0.0000006), '$0.0000006/M')
    assert.equal(formatPricePerMillion(0), '$0/M')
    assert.equal(formatPricePerMillion(null), '—')
    assert.equal(formatPricePerMillion(undefined), '—')
  })

  it('fmtUSD 是无省略的核心（余额变动额的 +$/-$ 前缀在调用方拼）', () => {
    assert.equal(fmtUSD(0), '$0')
    assert.equal(fmtUSD(0.000000024), '$0.000000024')
    assert.equal(fmtUSD(1.234567891), '$1.234567891')
  })

  it('单价：按 M 与按单元两种口径都从单位换算（不再自己除 1e5）', () => {
    // 6,000,000 单位 / 1M token = $0.0060/M（spec 的参考价）。
    assert.equal(formatPerMillionPriceUSD(6_000_000), '$0.006/M')
    // 770,000 单位/次 = $0.00077（< $0.01 ⇒ 六位小数）。
    assert.equal(formatUnitPriceUSD(770_000), '$0.00077')
    // 0 = 免费价照常展示（与 formatCost 的 — 语义不同）。
    assert.equal(formatUnitPriceUSD(0), '$0')
  })

  it('额度：整数单位 ↔ USD 字符串无损往返（9 位小数）', () => {
    assert.equal(formatQuotaMillis(1_250_000_000), '$1.250000000')
    assert.equal(formatQuotaMillis(0), '$0.000000000')
    assert.equal(quotaMillisToInput(1_250_000_000), '1.25')
    assert.equal(quotaMillisToInput(1_000_000_000), '1')
    assert.equal(quotaMillisToInput(0), '0')
    // 最小可见额度：1 单位 = $0.000000001（输入框里也必须能表达）。
    assert.equal(quotaMillisToInput(1), '0.000000001')
    assert.equal(parseQuotaUSD('0.000000001'), 1)
    assert.equal(parseQuotaUSD('1.25'), 1_250_000_000)
    assert.equal(parseQuotaUSD('1'), 1_000_000_000)
  })

  it('额度输入：9 位以上/负数/指数记法/空串一律拒绝（不猜）', () => {
    for (const bad of ['', ' ', '-1', '1e9', 'Infinity', 'NaN', '1.0000000001', '1.', '.5', '1,5']) {
      assert.equal(parseQuotaUSD(bad), null, `${JSON.stringify(bad)} 必须拒绝`)
    }
  })
})

describe('倍率：显示 ≤4 位小数，与金额单位解耦', () => {
  it('★ 0.04 渲染 ×0.04（旧 toFixed(1) 会渲染成 ×0.0）', () => {
    assert.equal(fmtMultiplier(0.04), '×0.04')
    assert.equal(fmtMultiplier(0.0004), '×0.0004')
    assert.equal(fmtMultiplier(0.0001), '×0.0001')
    assert.equal(fmtMultiplier(1), '×1')
    assert.equal(fmtMultiplier(1.5), '×1.5')
    assert.equal(fmtMultiplier(0), '×0')
    assert.equal(fmtMultiplier(10), '×10')
    // null/undefined = 未设置（调用方决定显示 — 还是省略）。
    assert.equal(fmtMultiplier(null), '')
    assert.equal(fmtMultiplier(undefined), '')
  })

  it('倍率输入判据与后端一致：允许 0 与 [0.0001,10]，拒绝 0<v<0.0001', () => {
    assert.equal(parseMultiplierInput('0.04'), 0.04)
    assert.equal(parseMultiplierInput('1'), 1)
    assert.equal(parseMultiplierInput('0'), 0)
    assert.equal(parseMultiplierInput('0.0001'), 0.0001)
    assert.equal(parseMultiplierInput('10'), 10)
    // 「正但无法用 bp 表示」必须拦（后端 NormalToMultBPChecked 返回 400，前端同判据）。
    assert.equal(parseMultiplierInput('0.00004'), null)
    assert.equal(parseMultiplierInput('0.00009'), null)
    // 边界与非法：空串 = 未填（null），越界/非数字 = 非法（null 同值，调用方区分空串）。
    assert.equal(parseMultiplierInput(''), null)
    assert.equal(parseMultiplierInput('10.0001'), null)
    assert.equal(parseMultiplierInput('-1'), null)
    assert.equal(parseMultiplierInput('abc'), null)
  })

  it('步长常量 = 1bp（表单 step 与后端 bp 网格对齐）', () => {
    assert.equal(MIN_MULTIPLIER_STEP, 0.0001)
    // 0.04 必须是步长的整数倍（表单上下箭头能停在 ×0.04 上）。
    assert.equal(Math.round(0.04 / MIN_MULTIPLIER_STEP), 400)
  })
})

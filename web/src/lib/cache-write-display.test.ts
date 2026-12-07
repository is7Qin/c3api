// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// spec 2026-12-07 logs-cache-write-display：缓存写「合计 vs 其中 1h」的展示判定
// 是两页 tooltip 的唯一口径来源（无组件测试设施，纯函数走 node --test）。
// 矩阵覆盖 spec §2/§4.4 的三种形态 + 脏字段钳制；价区断言的是「显示哪些片段」，
// 具体金额格式化在页面（fmtPricePerM）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  cacheWriteDisplay,
  cacheWritePriceSegments,
  type CacheWriteDisplay,
} from './cache-write-display.ts'

const absent: Omit<CacheWriteDisplay, 'total' | 'oneHour' | 'fiveMin'> = {
  hasOneHour: false,
  isAllOneHour: false,
  isMixed: false,
}

describe('cacheWriteDisplay：合计 / 其中 1h 子集', () => {
  it('undefined / null / 0 / 负数合计 ⇒ null（无缓存写整块不渲染）', () => {
    assert.equal(cacheWriteDisplay(), null)
    assert.equal(cacheWriteDisplay(undefined), null)
    assert.equal(cacheWriteDisplay(null), null)
    assert.equal(cacheWriteDisplay(undefined, 5), null)
    assert.equal(cacheWriteDisplay(null, 5), null)
    assert.equal(cacheWriteDisplay(0), null)
    assert.equal(cacheWriteDisplay(0, 0), null)
    assert.equal(cacheWriteDisplay(0, 500), null)
    assert.equal(cacheWriteDisplay(-1), null)
    assert.equal(cacheWriteDisplay(-100, 10), null)
    assert.equal(cacheWriteDisplay(Number.NaN), null)
  })

  it('纯 5m（1h 缺省 / 0 / null）⇒ 全量计入 5m，无 1h', () => {
    for (const cc1h of [undefined, 0, null]) {
      assert.deepEqual(cacheWriteDisplay(441, cc1h), { total: 441, oneHour: 0, fiveMin: 441, ...absent })
    }
  })

  it('纯 1h（1h === 合计）⇒ isAllOneHour，5m 为 0', () => {
    assert.deepEqual(cacheWriteDisplay(441, 441), {
      total: 441,
      oneHour: 441,
      fiveMin: 0,
      hasOneHour: true,
      isAllOneHour: true,
      isMixed: false,
    })
  })

  it('混合（0 < 1h < 合计）⇒ 拆出 5m，isMixed', () => {
    assert.deepEqual(cacheWriteDisplay(500, 300), {
      total: 500,
      oneHour: 300,
      fiveMin: 200,
      hasOneHour: true,
      isAllOneHour: false,
      isMixed: true,
    })
    // 边界：1h = 1 也是混合（不是全 5m）
    assert.deepEqual(cacheWriteDisplay(500, 1), {
      total: 500,
      oneHour: 1,
      fiveMin: 499,
      hasOneHour: true,
      isAllOneHour: false,
      isMixed: true,
    })
  })

  it('1h > 合计 ⇒ 钳制到合计，5m 不得为负（含 Infinity）', () => {
    for (const cc1h of [150, 1e9, Number.POSITIVE_INFINITY]) {
      assert.deepEqual(cacheWriteDisplay(100, cc1h), {
        total: 100,
        oneHour: 100,
        fiveMin: 0,
        hasOneHour: true,
        isAllOneHour: true,
        isMixed: false,
      })
    }
  })

  it('负 1h ⇒ 钳制到 0（含 -Infinity），不产生 hasOneHour', () => {
    for (const cc1h of [-5, -1e9, Number.NEGATIVE_INFINITY]) {
      assert.deepEqual(cacheWriteDisplay(100, cc1h), { total: 100, oneHour: 0, fiveMin: 100, ...absent })
    }
  })

  it('NaN 1h ⇒ 按 0 处理（无法判定子集时不展示拆分）', () => {
    assert.deepEqual(cacheWriteDisplay(100, Number.NaN), { total: 100, oneHour: 0, fiveMin: 100, ...absent })
  })
})

describe('cacheWritePriceSegments：价区显示哪些片段', () => {
  const pure5m = cacheWriteDisplay(441, 0)!
  const all1h = cacheWriteDisplay(441, 441)!
  const mixed = cacheWriteDisplay(500, 300)!

  it('display 为 null ⇒ 空（整块不渲染）', () => {
    assert.deepEqual(cacheWritePriceSegments(null, 500_000, 800_000), [])
  })

  it('纯 5m ⇒ 只显示裸均价（1h 单价即便有值也不显示）', () => {
    assert.deepEqual(cacheWritePriceSegments(pure5m, 500_000, 800_000), [{ kind: 'bare', millis: 500_000 }])
  })

  it('纯 5m 无均价 ⇒ 空（旧实现同样不显示）', () => {
    assert.deepEqual(cacheWritePriceSegments(pure5m, null, 800_000), [])
    assert.deepEqual(cacheWritePriceSegments(pure5m, undefined, undefined), [])
  })

  it('0 是合法价（显式免费）⇒ 照常显示，不按缺失处理', () => {
    assert.deepEqual(cacheWritePriceSegments(pure5m, 0, null), [{ kind: 'bare', millis: 0 }])
  })

  it('全 1h ⇒ 只显示 1h 单价（不再并列同值的均价）', () => {
    assert.deepEqual(cacheWritePriceSegments(all1h, 800_000, 800_000), [{ kind: 'oneHour', millis: 800_000 }])
  })

  it('全 1h 且 1h 价未发布（NULL）⇒ fallback 说明片段（不是 1h 单价，也不是裸均价）', () => {
    assert.deepEqual(cacheWritePriceSegments(all1h, 500_000, null), [{ kind: 'fallback', millis: 500_000 }])
    assert.deepEqual(cacheWritePriceSegments(all1h, null, null), [])
  })

  it('混合 ⇒ 均价在前、1h 单价在后', () => {
    assert.deepEqual(cacheWritePriceSegments(mixed, 600_000, 800_000), [
      { kind: 'avg', millis: 600_000 },
      { kind: 'oneHour', millis: 800_000 },
    ])
  })

  it('混合的 NULL 项按有值项显示（1h 价 NULL 时追加回退说明）', () => {
    assert.deepEqual(cacheWritePriceSegments(mixed, null, 800_000), [{ kind: 'oneHour', millis: 800_000 }])
    assert.deepEqual(cacheWritePriceSegments(mixed, 600_000, null), [
      { kind: 'avg', millis: 600_000 },
      { kind: 'fallback', millis: 600_000 },
    ])
    assert.deepEqual(cacheWritePriceSegments(mixed, null, null), [])
  })

  it('0 vs NULL：0 = 显式免费（oneHour 0），NULL = 未发布（fallback）', () => {
    // 0 是价表显式免费，必须按 1h 单价显示；只有 NULL 才走回退说明。
    assert.deepEqual(cacheWritePriceSegments(all1h, 800_000, 0), [{ kind: 'oneHour', millis: 0 }])
    assert.deepEqual(cacheWritePriceSegments(mixed, 600_000, 0), [
      { kind: 'avg', millis: 600_000 },
      { kind: 'oneHour', millis: 0 },
    ])
    assert.deepEqual(cacheWritePriceSegments(all1h, 800_000, null), [{ kind: 'fallback', millis: 800_000 }])
    assert.deepEqual(cacheWritePriceSegments(mixed, 600_000, null), [
      { kind: 'avg', millis: 600_000 },
      { kind: 'fallback', millis: 600_000 },
    ])
  })
})

describe('spec §4.4 三种渲染形态（数据级静态核对）', () => {
  it('全 1h：441 ⇒ 拆分 5m 0 · 1h 441，价区只有一个 1h 单价', () => {
    const d = cacheWriteDisplay(441, 441)!
    assert.equal(d.hasOneHour, true)
    assert.equal(d.fiveMin, 0)
    assert.equal(d.oneHour, 441)
    assert.deepEqual(cacheWritePriceSegments(d, 800_000, 800_000), [{ kind: 'oneHour', millis: 800_000 }])
  })

  it('混合：500/300 ⇒ 拆分 5m 200 · 1h 300，价区均价 + 1h 单价', () => {
    const d = cacheWriteDisplay(500, 300)!
    assert.equal(d.hasOneHour, true)
    assert.equal(d.fiveMin, 200)
    assert.equal(d.oneHour, 300)
    assert.deepEqual(cacheWritePriceSegments(d, 600_000, 800_000), [
      { kind: 'avg', millis: 600_000 },
      { kind: 'oneHour', millis: 800_000 },
    ])
  })

  it('纯 5m：441 ⇒ 无拆分、无提示，价区只有现状裸价', () => {
    const d = cacheWriteDisplay(441)!
    assert.equal(d.hasOneHour, false)
    assert.equal(d.isAllOneHour, false)
    assert.equal(d.isMixed, false)
    assert.deepEqual(cacheWritePriceSegments(d, 500_000, 800_000), [{ kind: 'bare', millis: 500_000 }])
  })

  it('全 1h 且 1h 价未发布：441 ⇒ 价格位只有 fallback 说明（不显示价格、不标 1h 单价）', () => {
    const d = cacheWriteDisplay(441, 441)!
    assert.equal(d.oneHour, 441)
    assert.deepEqual(cacheWritePriceSegments(d, 500_000, null), [{ kind: 'fallback', millis: 500_000 }])
  })

  it('混合且 1h 价未发布：500/300 ⇒ 均价 + fallback 说明', () => {
    const d = cacheWriteDisplay(500, 300)!
    assert.deepEqual(cacheWritePriceSegments(d, 600_000, null), [
      { kind: 'avg', millis: 600_000 },
      { kind: 'fallback', millis: 600_000 },
    ])
  })
})

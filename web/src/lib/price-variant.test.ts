// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 条件变体展示纯逻辑用例（零依赖，注入假 t）。运行：`node --test`。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import type { TFunction } from 'i18next'
import {
  boolsToDowMask,
  condSummary,
  dowMaskToBools,
  effectSummary,
  fmtMult,
  isUnconditionalRow,
  pinUnconditionalLast,
  upsertFromRow,
  variantRowFromAPI,
} from './price-variant.ts'
import type { PriceVariant, PriceVariantUpsert } from './price-variant.ts'

// 假翻译：返回 key 末段（dowSun..Sat），验证星期解码走 i18n 键。
const t = ((key: string) => key.split('.').pop() ?? key) as unknown as TFunction

describe('dowMaskToBools / boolsToDowMask', () => {
  it('按位解码 bit i = 星期 i（Sun=0..Sat=6）', () => {
    assert.deepEqual(dowMaskToBools(0b0000001), [true, false, false, false, false, false, false])
    assert.deepEqual(dowMaskToBools(1 << 6), [false, false, false, false, false, false, true])
    assert.deepEqual(dowMaskToBools(null), Array(7).fill(false))
    assert.deepEqual(dowMaskToBools(undefined), Array(7).fill(false))
  })

  it('编码往返：全 false → undefined（无该条件）', () => {
    assert.equal(boolsToDowMask(Array(7).fill(false)), undefined)
    assert.equal(boolsToDowMask(dowMaskToBools(0b0110110)), 0b0110110)
  })
})

describe('fmtMult', () => {
  it('整数省略小数、非整数去尾零；null/undefined → 空串', () => {
    assert.equal(fmtMult(1), '×1')
    assert.equal(fmtMult(0), '×0')
    assert.equal(fmtMult(1.5), '×1.5')
    assert.equal(fmtMult(1.25), '×1.25')
    assert.equal(fmtMult(null), '')
    assert.equal(fmtMult(undefined), '')
  })
})

describe('condSummary', () => {
  it('组合 tier · 区间 · 星期名（经 t 解析），` · ` 分隔', () => {
    assert.equal(
      condSummary(t, { service_tier: 'priority', ctx_min: 100, ctx_max: 200, dow_mask: 0b0000010 }),
      'priority · [100, 200) · dowMon'
    )
  })

  it('输入区间含下限、不含上限', () => {
    assert.equal(condSummary(t, { ctx_min: 128000 }), '≥128000')
    assert.equal(condSummary(t, { ctx_max: 272000 }), '<272000')
    assert.equal(condSummary(t, { ctx_min: 100, ctx_max: 200 }), '[100, 200)')
  })

  it('时间窗 / 无条件', () => {
    assert.equal(condSummary(t, { time_start: '09:00', time_end: '18:00' }), '09:00–18:00')
    assert.equal(condSummary(t, {}), '—')
  })
})

describe('effectSummary', () => {
  it('倍率 + set_* 覆盖价（注意 set_cache_creation_per_m 挂 cacheWrite）', () => {
    assert.equal(
      effectSummary({ multiplier: 1.5, set_input_per_m: 1, set_cache_creation_per_m: 2, set_price_per_image: 0.05 }),
      '×1.5 · in $1/M · cacheWrite $2/M · perImg $0.05'
    )
    assert.equal(effectSummary({}), '—')
  })
})

describe('variantRowFromAPI', () => {
  it('服务端 PascalCase → 编辑器行 snake_case；null → undefined（缺席语义）', () => {
    const apiRow: PriceVariant = {
      Model: 'm',
      Seq: 3,
      ServiceTier: 'priority',
      CtxMin: null,
      CtxMax: 2000,
      TimeStart: null,
      TimeEnd: '18:00',
      DowMask: 0b10,
      multiplier: 0.8,
      SetInputPerM: 1.5,
      SetOutputPerM: null,
      SetCacheReadPerM: 0.25,
      SetCacheCreationPerM: 2,
      SetPricePerCall: null,
      SetImgInTokPerM: 3,
      SetImgOutTokPerM: null,
      SetPricePerImage: 0.05,
    }
    assert.deepEqual(variantRowFromAPI(apiRow), {
      seq: 3,
      service_tier: 'priority',
      ctx_min: undefined,
      ctx_max: 2000,
      time_start: undefined,
      time_end: '18:00',
      dow_mask: 0b10,
      multiplier: 0.8,
      set_input_per_m: 1.5,
      set_output_per_m: undefined,
      set_cache_read_per_m: 0.25,
      set_cache_creation_per_m: 2,
      set_price_per_call: undefined,
      set_img_in_tok_per_m: 3,
      set_img_out_tok_per_m: undefined,
      set_price_per_image: 0.05,
    })
  })
})

describe('upsertFromRow', () => {
  it('空串/非有限数字/空条件一律省略键；seq 恒保留', () => {
    const row: PriceVariantUpsert = {
      seq: 2,
      service_tier: '',
      ctx_min: 100,
      ctx_max: Number.NaN,
      time_start: '',
      time_end: '09:00',
      dow_mask: 0,
      multiplier: 1.5,
      set_input_per_m: 0,
      set_output_per_m: Number.POSITIVE_INFINITY,
      set_price_per_image: 0.1,
    }
    assert.deepEqual(upsertFromRow(row), {
      seq: 2,
      ctx_min: 100,
      time_end: '09:00',
      multiplier: 1.5,
      set_input_per_m: 0,
      set_price_per_image: 0.1,
    })
  })
})

describe('isUnconditionalRow', () => {
  it('6 条件字段全空 = 无条件（与 domain.IsUnconditionalRule 同清单）', () => {
    assert.equal(isUnconditionalRow({}), true)
    assert.equal(isUnconditionalRow({ service_tier: '', dow_mask: null }), true)
    assert.equal(isUnconditionalRow({ service_tier: 'priority' }), false)
    assert.equal(isUnconditionalRow({ ctx_min: 0 }), false)
    assert.equal(isUnconditionalRow({ ctx_max: 1 }), false)
    assert.equal(isUnconditionalRow({ time_start: '09:00' }), false)
    assert.equal(isUnconditionalRow({ time_end: '10:00' }), false)
    assert.equal(isUnconditionalRow({ dow_mask: 1 }), false)
  })
})

describe('pinUnconditionalLast', () => {
  it('自立价：无条件规则 seq 落后时自动排到最后（条件规则 seq 不变）', () => {
    const pinned = pinUnconditionalLast([
      { seq: 1, set_input_per_m: 1, set_output_per_m: 2 },
      { seq: 5, service_tier: 'priority', set_input_per_m: 3 },
    ])
    assert.deepEqual(pinned.map(r => r.seq), [5, 6])
    assert.deepEqual(pinned[1], { seq: 6, set_input_per_m: 1, set_output_per_m: 2 })
  })

  it('无条件规则已是最后一条 → 保持原 seq（不无故重编号）', () => {
    const pinned = pinUnconditionalLast([
      { seq: 2, set_input_per_m: 1, set_output_per_m: 2 },
      { seq: 1, service_tier: 'priority', set_input_per_m: 3 },
    ])
    assert.deepEqual(pinned.map(r => r.seq), [1, 2])
  })

  it('无条件规则已是最大 seq → 不变；非恰一条无条件规则 → 原样返回（由调用方报错）', () => {
    const unchanged = pinUnconditionalLast([
      { seq: 1, service_tier: 'flex', multiplier: 0.5 },
      { seq: 5, set_price_per_call: 1 },
    ])
    assert.deepEqual(unchanged.map(r => r.seq), [1, 5])
    const none = pinUnconditionalLast([{ seq: 7, service_tier: 'flex', multiplier: 0.5 }])
    assert.deepEqual(none.map(r => r.seq), [7])
    const two = pinUnconditionalLast([
      { seq: 1, set_input_per_m: 1 },
      { seq: 2, set_output_per_m: 2 },
    ])
    assert.deepEqual(two.map(r => r.seq), [1, 2])
  })
})

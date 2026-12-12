// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 报表天数选择器（P5，K17）的纯逻辑用例：选项恒由 capabilities.max_days 派生，
// **任何选项都不得超过 max_days**；max_days 变化时默认/收敛值跟随。
//
// 为什么这能当 K17 的前端门：如果有人把天数写死（不读 max_days，或忽略上限），
// 下面的 max_days=7 / 400 两格立刻红——这正是后端配置门（service 层 days 上限
// 跟随）在前端的同一判据。

import assert from 'node:assert/strict'
import test from 'node:test'

import { clampStatsDays, defaultStatsDays, maxDaysFromError, statsDaysOptions } from './stats-days.ts'

test('options are derived from runtime max_days and never exceed it', () => {
  for (const maxDays of [7, 30, 180, 400]) {
    const opts = statsDaysOptions(maxDays)
    assert.ok(opts.length > 0)
    assert.equal(opts[opts.length - 1], maxDays, `max_days=${maxDays} 必须本身可选（最大窗口）`)
    for (const d of opts) assert.ok(d <= maxDays, `选项 ${d} 不得超过 max_days=${maxDays}`)
  }
})

test('non-default deployment values change the option set (no hardcoded 30/180)', () => {
  assert.deepEqual(statsDaysOptions(7), [1, 7], '保留期 7 天 ⇒ 只有 ≤7 的档位')
  assert.deepEqual(statsDaysOptions(400), [1, 7, 30, 90, 180, 400], '保留期 400 天 ⇒ 档位跟随且含 400')
  assert.deepEqual(statsDaysOptions(30), [1, 7, 30], '默认 30 天 ⇒ 不出 90/180')
})

test('retention disabled (max_days=0) offers presets and never rejects by day count', () => {
  const opts = statsDaysOptions(0)
  assert.ok(opts.length > 0)
  assert.equal(defaultStatsDays(0), 30)
  assert.equal(clampStatsDays(3650, 0), 3650, '无上限时不得把用户选择裁回预设档')
})

test('default window is <= max_days and follows a small retention', () => {
  assert.equal(defaultStatsDays(180), 30)
  assert.equal(defaultStatsDays(7), 7, '上限比缺省小时缺省跟着缩小（缺省请求不该 400）')
  assert.equal(defaultStatsDays(1), 1)
})

test('clamp converges after max_days shrinks', () => {
  assert.equal(clampStatsDays(180, 30), 30, '上限调小后旧选择被收敛到上限')
  assert.equal(clampStatsDays(90, 400), 90, '合法档位原样保留')
})

test('max_days from a 400 error body closes the K17 loop (error path, too)', () => {
  // ApiError 从 ErrorResponse.max_days 解析出的字段（client.ts）；结构判据不依赖
  // 类身份（lib 可在 node --test 裸跑）。
  assert.equal(maxDaysFromError({ status: 400, maxDays: 30 }), 30)
  assert.equal(maxDaysFromError({ maxDays: 7 }), 7)
  // 缺失 / 无上限 / 非法值 ⇒ undefined（错误照常展示，选择器不动，不猜上限）。
  assert.equal(maxDaysFromError(new Error('boom')), undefined)
  assert.equal(maxDaysFromError(undefined), undefined)
  assert.equal(maxDaysFromError(null), undefined)
  assert.equal(maxDaysFromError({ maxDays: 0 }), undefined, 'max_days=0 = 保留期关闭，不是上限')
  assert.equal(maxDaysFromError({ maxDays: -1 }), undefined)
  assert.equal(maxDaysFromError({ maxDays: Number.NaN }), undefined)
  assert.equal(maxDaysFromError({ maxDays: '30' }), undefined, '只认 number，不做字符串嗅探')
})

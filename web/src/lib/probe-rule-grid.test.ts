// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// probe-rule-grid.test.ts —— 钉住「哪种 fail 亮红灯」的口径。
//
// 这是本页唯一有语义的地方：如果前端自己比较 consecutive_answer_failures >= 3，
// 它就与后端阈值成了两个真值源（改后端不改前端 ⇒ 格子颜色撒谎）。因此这里钉的是
// 「只看 degraded」而不是「自己算」。

import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  REASON_PREVIEW_TRUNCATED,
  cellTone,
  cellToneClass,
  cellToneLabelKey,
  countDegraded,
  groupStatesByAccount,
  truncationShare,
} from './probe-rule-grid.ts'

test('pass 恒为绿档', () => {
  assert.equal(cellTone({ outcome: 'pass', reason: '', degraded: false }), 'pass')
  // 即使 reason 残留（旧数据），pass 也不该因为 reason 变色。
  assert.equal(cellTone({ outcome: 'pass', reason: 'whatever', degraded: false }), 'pass')
})

test('fail + 空 reason 是红灯（模型答了但答错）', () => {
  assert.equal(cellTone({ outcome: 'fail', reason: '', degraded: false }), 'answer-fail')
})

test('fail + degraded 是红灯（后端派生的降智标记）', () => {
  assert.equal(cellTone({ outcome: 'fail', reason: '', degraded: true }), 'answer-fail')
})

test('fail + 其他 reason 是琥珀（模型质量未知）', () => {
  assert.equal(cellTone({ outcome: 'fail', reason: 'upstream rate limited', degraded: false }), 'no-answer')
  assert.equal(
    cellTone({ outcome: 'fail', reason: 'codex access token expired; re-run device login', degraded: false }),
    'no-answer',
  )
})

test('fail + preview truncated 是灰档（我们主动丢数据）', () => {
  assert.equal(cellTone({ outcome: 'fail', reason: REASON_PREVIEW_TRUNCATED, degraded: false }), 'truncated')
})

test('degraded 优先于 reason 分歧：降智格永远是红灯', () => {
  // 理论上 degraded 只在 reason=='' 时成立（后端保证），但判据不该依赖那个保证。
  assert.equal(cellTone({ outcome: 'fail', reason: 'upstream rate limited', degraded: true }), 'answer-fail')
})

test('每档都有独立的样式与 i18n key（不会两档撞色/撞词）', () => {
  const tones = ['pass', 'answer-fail', 'truncated', 'no-answer'] as const
  const classes = new Set(tones.map(cellToneClass))
  const keys = new Set(tones.map(cellToneLabelKey))
  assert.equal(classes.size, tones.length, '每档的 CSS 类必须不同')
  assert.equal(keys.size, tones.length, '每档的 i18n key 必须不同')
  for (const k of keys) assert.match(k, /^grid\./)
})

test('countDegraded 只看 degraded 布尔', () => {
  assert.equal(
    countDegraded([{ degraded: true }, { degraded: false }, { degraded: true }]),
    2,
  )
  assert.equal(countDegraded([]), 0)
})

test('truncationShare 是占比（空集为 0，不除零）', () => {
  assert.equal(truncationShare([]), 0)
  assert.equal(truncationShare([{ reason: REASON_PREVIEW_TRUNCATED }]), 1)
  assert.equal(
    truncationShare([
      { reason: REASON_PREVIEW_TRUNCATED },
      { reason: '' },
      { reason: '' },
      { reason: '' },
    ]),
    0.25,
  )
})

test('groupStatesByAccount 按账号聚行并按 ruleId 稳定排序', () => {
  const states = [
    { account_id: 2, rule_id: 5 },
    { account_id: 1, rule_id: 9 },
    { account_id: 1, rule_id: 3 },
  ] as never[]
  const grouped = groupStatesByAccount(states)
  assert.deepEqual([...grouped.keys()].sort((a, b) => a - b), [1, 2])
  assert.deepEqual(
    grouped.get(1)!.map((s) => s.rule_id),
    [3, 9],
    '列序必须稳定，否则同一账号的格子颜色会随刷新跳动',
  )
})

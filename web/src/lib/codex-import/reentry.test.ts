// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import en from '../../locales/en.ts'
import zh from '../../locales/zh.ts'
import { importSequential } from './chunk.ts'

test('serial batches preserve zero-based input indices even for unsorted failures', async () => {
  const items = Array.from({ length: 201 }, (_, i) => ({ codex_email: `${i}@example.com`, codex_account_id: 'a', codex_pat_key: 'fixture' }))
  const sizes: number[] = []
  const failures = [[], [3, 0], [0]]
  let pending = false
  const result = await importSequential(items, 11, undefined, async ({ items: batch }) => {
    assert.equal(pending, false)
    pending = true
    await Promise.resolve()
    pending = false
    const i = sizes.length
    assert.deepEqual(batch, items.slice(i * 100, (i + 1) * 100))
    sizes.push(batch.length)
    const failed = failures[i].map(index => ({ index, error: batch[index].codex_email }))
    return { imported: i === 0 ? 100 : 0, updated: i === 1 ? 98 : 0, failed }
  })
  assert.deepEqual(sizes, [100, 100, 1])
  assert.deepEqual([result.imported, result.updated], [100, 98])
  assert.deepEqual(result.failed.map(f => f.index).sort((a, b) => a - b), [100, 103, 200])
  for (const f of result.failed) assert.equal(f.error, items[f.index].codex_email)
})

for (const [lang, accounts] of Object.entries({ en: en.accounts, zh: zh.accounts })) {
  test(`${lang}: explain the new identity, manual activation and connection handoff`, () => {
    const { reentryNotice, deleteReentryNotice } = accounts
    for (const fact of [/new (?:account )?ID|新(?:账号)?\s*ID/i, /settings|configuration|配置/i, /rules|规则/i, /disabled|停用/i, /enable|启用/i]) {
      assert.match(reentryNotice ?? '', fact)
    }
    for (const fact of [/rounds?|turns?|轮/i, /reconnect|重连/i, /slot|capacity|名额|占位/i]) {
      assert.match(deleteReentryNotice ?? '', fact)
    }
  })
}

const source = (name: string) => readFileSync(new URL(`../../${name}.tsx`, import.meta.url), 'utf8')
const notice = "t('accounts.reentryNotice')"

test('both deletion confirmations keep the target and warn before deleting', () => {
  const page = source('pages/accounts')
  const batch = page.split('<BatchBar')[1].split('/>')[0]
  const single = page.split("t('accounts.deleteTitle')")[1].split('</DialogDescription>')[0]
  assert.ok(batch.includes('confirmDesc=') && batch.includes("t('batch.confirmDelete', { count: selected.length })"))
  assert.ok(single.includes("t('accounts.deleteDesc', { name: deleting?.Name"))
  for (const section of [batch, single]) {
    assert.ok(section.includes(notice))
    assert.ok(section.includes("t('accounts.deleteReentryNotice')"))
  }
})

test('import and both successful sign-in modes show the notice next to the result', () => {
  assert.ok(source('components/codex-import/result-view').split('</Alert>')[0].includes(notice))
  const login = source('components/codex-import/login-dialog')
  for (const key of ['siwc.done', 'login.done']) {
    const result = login.split(`t('accounts.${key}')`)[1].split('</Alert>')[0]
    assert.ok(result.includes(notice), key)
  }
})

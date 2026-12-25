// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { formatSharePercent } from '../components/fmt.ts'
import { buildSupplierBalancePatch } from './supplier-balance.ts'

const initial = {
  supplier_user_id: 7, available: 0, lifetime_credited: 0, lifetime_paid: 0, bucket_rows: 0,
  share_percent: 90, freeze_hours: 12,
}

test('only changed overrides are sent; clearing a set value, including zero, inherits', () => {
  const inherited = { ...initial, share_percent: null, freeze_hours: null }
  const zero = { ...initial, share_percent: 0, freeze_hours: 0 }
  assert.deepEqual(buildSupplierBalancePatch(initial, '  ', '12'), { share_percent: null })
  assert.deepEqual(buildSupplierBalancePatch(initial, '90.00', ''), { freeze_hours: null })
  assert.deepEqual(buildSupplierBalancePatch(initial, '0', '0'), { share_percent: 0, freeze_hours: 0 })
  assert.deepEqual(buildSupplierBalancePatch(initial, '', ''), { share_percent: null, freeze_hours: null })
  assert.deepEqual(buildSupplierBalancePatch(zero, '', '0'), { share_percent: null })
  assert.deepEqual(buildSupplierBalancePatch(zero, '0', ''), { freeze_hours: null })
  assert.deepEqual(buildSupplierBalancePatch(initial, ' 90.00 ', ' 012 '), {})
  assert.deepEqual(buildSupplierBalancePatch(inherited, '', '  '), {})
  assert.deepEqual(buildSupplierBalancePatch(inherited, ' ', ' 0 '), { freeze_hours: 0 })
})

test('percentage points round-trip as JSON numbers and display with two decimals', () => {
  const inherited = { ...initial, share_percent: null }
  for (const [value, display] of [
    [0, '0.00%'], [0.01, '0.01%'], [0.29, '0.29%'], [12.34, '12.34%'], [90, '90.00%'], [100, '100.00%'],
  ] as const) {
    const body = buildSupplierBalancePatch(inherited, ` ${value} `, '12')
    assert.equal(JSON.stringify(body), `{"share_percent":${value}}`)
    assert.equal(formatSharePercent(value), display)
  }
})

test('invalid text cannot clear an override or silently round to a valid value', () => {
  const junk = ['-1', 'text', 'NaN', 'Infinity', '0x10', '1e-400', '+1', '1 2', '9'.repeat(400)]
  for (const share of [...junk, '100.01', '0.001', '12.345', '12.3400000000000001', '90%', '12,34']) {
    assert.equal(buildSupplierBalancePatch(initial, share, ''), 'share', share)
  }
  for (const freeze of [...junk, '12.0', '0.5', '9007199254740992']) {
    assert.equal(buildSupplierBalancePatch(initial, '', freeze), 'freeze', freeze)
  }
})

const admin = readFileSync(new URL('../pages/supplier-admin.tsx', import.meta.url), 'utf8')
const supplier = readFileSync(new URL('../pages/supplier/console.tsx', import.meta.url), 'utf8')

test('supplier balance edits use percentage points and refresh only balances and the effective overview', () => {
  assert.ok(admin.includes('buildSupplierBalancePatch('))
  assert.ok(admin.includes('id="bal-share" inputMode="decimal"'))
  assert.ok(admin.includes('formatSharePercent(b.share_percent)'))
  assert.ok(supplier.includes('formatSharePercent(ov.share_percent)'))
  assert.doesNotMatch(admin + supplier, /share_bp|shareBp/)
  assert.ok(admin.includes("invalidateQueries({ queryKey: ['admin-supplier-balances']"))
  assert.ok(admin.includes("invalidateQueries({ queryKey: ['supplier', 'overview']"))
})

test('Configure cannot reopen a stale balance while a refresh is fetching or paused', () => {
  const edit = admin.match(/<Button\b[^<]*openBal\(b\)[^<]*<\/Button>/)?.[0] ?? ''
  assert.match(edit, /disabled=\{balancesQ\.fetchStatus !== 'idle'\}/)
})

for (const tab of ['settlements', 'balances']) {
  test(`${tab}: one horizontal scroll surface with the users table spacing and an external pager`, () => {
    const panel = admin.split(`<TabsContent value="${tab}"`)[1].split('</TabsContent>')[0]
    assert.doesNotMatch(panel, /<Card/)
    assert.equal(panel.match(/<ScrollArea\b/g)?.length, 1)
    assert.match(panel, /<ScrollArea\b[^>]*showHorizontal[^>]*>\s*<Table\b[^>]*containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none"/)
    assert.ok(panel.includes('<TableBody className="[&_td]:py-3">'))
    assert.match(panel, /<\/Table>\s*<\/ScrollArea>\s*<Pagination /)
    assert.ok(panel.includes(`${tab}Q.refetch()`))
    assert.ok(panel.includes(`supplierAdmin.${tab}.empty`))
    assert.ok(panel.includes('<Skeleton '))
  })
}

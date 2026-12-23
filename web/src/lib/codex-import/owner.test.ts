// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { creationOwnerFields } from './owner.ts'

test('a hidden picker never emits a stale ID, even as null', () => {
  for (const id of ['', '77']) {
    assert.equal(creationOwnerFields('supplier', true, id), undefined)
    assert.equal(creationOwnerFields('admin', false, id), undefined)
  }
  assert.deepEqual(creationOwnerFields('admin', true, ''), {})
  assert.deepEqual(creationOwnerFields('admin', true, '77'), { supplier_user_id: 77 })
})

const schema = readFileSync(new URL('../api/schema.d.ts', import.meta.url), 'utf8')
const dialog = (name: string) => readFileSync(new URL(`../../components/codex-import/${name}-dialog.tsx`, import.meta.url), 'utf8')

test('login freezes the owner with the template, clears it on exit and never sends it on device start', () => {
  const login = dialog('login')
  assert.ok(/<CreationOwnerPicker[^>]*disabled=\{!templateEditable\}/.test(login))
  assert.ok(login.slice(login.indexOf('const reset ='), login.indexOf('const close =')).includes("setOwnerId('')"))
  assert.ok(/if \(!showPickers\) setOwnerId\(''\)/.test(login))
  for (const call of ['completeCodexDeviceLogin', 'startCodexSIWCLogin', 'completeCodexSIWCLogin']) {
    const request = login.split(`await api.${call}({`)[1]?.split('})')[0]
    assert.ok(request?.includes('...ownerFields'), call)
  }
  assert.ok(!login.split('await api.startCodexDeviceLogin(')[1].split('\n')[0].includes('ownerFields'))
})

test('terminal errors release the owner and offer a fresh device or SIWC sign-in', () => {
  const login = dialog('login')
  const pickers = login.split('const showPickers =')[1].split('useEffect(')[0]
  assert.doesNotMatch(pickers, /'error'/)
  assert.match(pickers, /siwc\.phase === 'await'/)
  assert.match(pickers, /phase === 'code'/)
  assert.ok(/siwc\.phase === 'error'\) && \([\s\S]*?onClick=\{restartSiwc\}/.test(login))
  assert.ok(/phase === 'expired' \|\| phase === 'denied' \|\| phase === 'error'\) && \([\s\S]*?onClick=\{reset\}/.test(login))
  assert.ok(/const restartSiwc = [^}]*setSiwc\(initialSiwcState\(\)\)[^}]*setTarget\(null\)/.test(login))
})

test('both dialogs gate the owner picker and request on the same scope and feature', () => {
  for (const name of ['import', 'login']) {
    const view = dialog(name)
    assert.ok(view.includes('creationOwnerFields(useAccountSurface().kind, useFeatures().supplier, ownerId)'), name)
    assert.ok(/ownerFields && [\s(]*<CreationOwnerPicker/.test(view), name)
    assert.ok(view.includes('...ownerFields'), name)
  }
})

test('creation owner is optional and nullable, never part of the device challenge or SIWC pending', () => {
  const body = (name: string) => {
    const fields = schema.match(new RegExp(`\\n        ${name}: \\{([\\s\\S]*?)\\n        \\};`))?.[1]
    assert.ok(fields, name)
    return fields
  }
  assert.match(body('CodexCreationOwner'), /supplier_user_id\?: number \| null;/)
  for (const name of ['CodexOAuthImportBody', 'CodexPATImportBody', 'CodexDeviceLoginCompleteBody', 'SIWCLoginStart', 'SIWCLoginCompleteBody']) {
    assert.ok(schema.includes(`${name}: components["schemas"]["Supplier${name}"] & components["schemas"]["CodexCreationOwner"]`), name)
    assert.doesNotMatch(body(`Supplier${name}`), /supplier_user_id/)
  }
  for (const name of ['DeviceLoginStartBody', 'SIWCLoginPending']) assert.doesNotMatch(body(name), /supplier_user_id/)
})

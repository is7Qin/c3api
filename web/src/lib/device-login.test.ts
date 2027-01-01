// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import en from '../locales/en.ts'
import zh from '../locales/zh.ts'
import { deviceLoginProvider } from './device-login.ts'
import { loginSaveErrorKey } from './siwc-login.ts'

test('device login is enabled only for a BPS or Codex OAuth template', () => {
  assert.equal(deviceLoginProvider('bps'), 'bps')
  assert.equal(deviceLoginProvider('codex-oauth'), 'codex')
  for (const credentialType of [undefined, 'codex-pat', 'api_key', 'responses-special', 'custom']) {
    assert.equal(deviceLoginProvider(credentialType), null)
  }
})

test('BPS login uses the same completion shape; profile is server-generated', () => {
  assert.equal(deviceLoginProvider('bps'), 'bps')
})

const dialog = readFileSync(new URL('../components/codex-import/login-dialog.tsx', import.meta.url), 'utf8')

test('only a write conflict or an unconfirmed save ends device completion', () => {
  assert.equal(loginSaveErrorKey(409), 'accounts.login.errorConflict')
  assert.equal(loginSaveErrorKey(500), 'accounts.login.errorSaveUnconfirmed')
  for (const status of [400, 404, 501, 502, 503, 504, undefined]) {
    assert.equal(loginSaveErrorKey(status), null, `status=${status}`)
  }
})

test('unconfirmed saves tell users to check the account list and not resubmit the authorization', () => {
  assert.equal(en.accounts.login.errorSaveUnconfirmed, "We couldn't confirm whether the account was saved. Refresh the account list to check. Do not resubmit this authorization.")
  assert.equal(zh.accounts.login.errorSaveUnconfirmed, '账号保存结果未确认。请先刷新账号列表核实，不要再次提交本次授权。')
})

test('Codex and BPS discard the device grant on complete 409/500 without showing the response or retrying', () => {
  const start = dialog.split('const start = async')[1].split('} finally')[0]
  assert.doesNotMatch(start, /loginSaveErrorKey/)
  const complete = dialog.split('const complete = async')[1].split('} finally')[0]
  assert.match(complete, /provider: target\.provider/)
  assert.match(complete, /res\.status === 'pending'[\s\S]*?setPhase\('code'\)/)
  const failure = complete.split('catch (e)')[1]
  assert.match(failure, /const saveError = e instanceof ApiError \? loginSaveErrorKey\(e\.status\) : null/)
  const terminal = failure.match(/if \(saveError\) \{([^}]*)\}/)?.[1]
  assert.ok(terminal, 'missing terminal 409/500 transition')
  assert.match(terminal, /setChallenge\(null\)/)
  assert.match(terminal, /setDeadline\(null\)/)
  assert.match(terminal, /setPhase\('error'\)/)
  assert.match(terminal, /setError\(t\(saveError\)\)\s+return/)
  const end = failure.indexOf(terminal) + terminal.length
  assert.doesNotMatch(failure.slice(0, end), /message|onDone\(|setPhase\('code'\)/)
  assert.match(failure.slice(end), /setPhase\('code'\)/)
})

test('login uses one scoped start and complete call, both clicked, without browser storage', () => {
  assert.match(dialog, /const api = useScopedApi\(\)/)
  assert.match(dialog, /const start = async \(\) => \{[\s\S]*?setTarget\(selectedTarget\)[\s\S]*?await api\.startCodexDeviceLogin\(/)
  assert.match(dialog, /const complete = async \(\) => \{[\s\S]*?await api\.completeCodexDeviceLogin\(\{[\s\S]*?template_id: target\.templateId/)
  assert.doesNotMatch(dialog, /bps_profile|profileText|Textarea/)
  for (const name of ['start', 'complete']) {
    assert.equal(dialog.match(new RegExp(`onClick=\\{${name}\\}`, 'g'))?.length, 1)
  }
  assert.equal(dialog.match(/api\.(?:start|complete)CodexDeviceLogin\(/g)?.length, 2)
  assert.doesNotMatch(dialog, /\b(?:setInterval|localStorage|sessionStorage|indexedDB)\b/)
})

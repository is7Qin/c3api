// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createServer } from 'vite'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MutationObserver, QueryClient, QueryClientProvider, QueryObserver } from '@tanstack/react-query'
import type { components } from './api/schema.d.ts'
import en from '../locales/en.ts'
import zh from '../locales/zh.ts'
import { buildRiskFilter, buildRiskPolicy, confirmEnforce, loadRiskPage, remainingSeconds } from './risk-control.ts'

test('combined search preserves the explicit ID and sends every selected bound as an inclusive server filter', () => {
  const query = buildRiskFilter({
    user_id: '1', key_id: '2', group_id: '3', account_id: '4', session_id: 'Client-A',
    source: 'thread-id', model: 'MoDel', type: 'cyber_policy', mode: 'observe',
    min_count: '1', max_count: '3', min_remaining_seconds: '0', max_remaining_seconds: '7200',
    first_from: '2026-08-01T08:00+08:00', first_to: '2026-08-01T09:00+08:00',
    last_from: '2026-08-02T00:00Z', last_to: '2026-08-02T00:00Z',
    expires_from: '2026-08-03T00:00Z', expires_to: '2026-08-04T00:00Z',
  }, 100)
  assert.ok(query)
  assert.equal(query.session_id, 'Client-A')
  assert.equal(query.key_id, 2)
  assert.equal(query.user_id, 1)
  assert.deepEqual(query, {
    user_id: 1, key_id: 2, group_id: 3, account_id: 4, session_id: 'Client-A',
    source: 'thread-id', model: 'MoDel', type: 'cyber_policy', mode: 'observe', limit: 100,
    min_count: 1, max_count: 3, min_remaining_seconds: 0, max_remaining_seconds: 7200,
    first_from: '2026-08-01T00:00:00.000Z', first_to: '2026-08-01T01:00:00.000Z',
    last_from: '2026-08-02T00:00:00.000Z', last_to: '2026-08-02T00:00:00.000Z',
    expires_from: '2026-08-03T00:00:00.000Z', expires_to: '2026-08-04T00:00:00.000Z',
  })
  assert.deepEqual(buildRiskFilter({ key_id: '', source: '', mode: '', session_id: '', first_from: '', model: '' }), { limit: 20 })
  assert.deepEqual(buildRiskFilter({ session_id: ' Client-A ', expires_to: '2026-08-01T00:00Z' }, 1),
    { session_id: ' Client-A ', expires_to: '2026-08-01T00:00:00.000Z', limit: 1 })
  for (const source of ['session-id', 'x-session-id', 'thread-id', 'prompt_cache_key', 'conversation_id', 'session_id']) {
    assert.equal(buildRiskFilter({ source })?.source, source)
  }
})

test('invalid filters never silently widen a search or round a numeric ID', () => {
  for (const field of ['user_id', 'key_id', 'group_id', 'account_id', 'min_count', 'max_count']) {
    for (const value of ['0', '-1', '1.5', '9007199254740993']) assert.equal(buildRiskFilter({ [field]: value }), null)
  }
  for (const field of ['first', 'last', 'expires']) {
    assert.equal(buildRiskFilter({ [`${field}_from`]: 'invalid' }), null)
    assert.equal(buildRiskFilter({ [`${field}_from`]: '2026-08-02T00:00', [`${field}_to`]: '2026-08-01T23:59' }), null)
  }
  for (const invalid of [
    { mode: 'other' }, { source: 'other' }, { type: 'other' }, { min_count: '5', max_count: '4' },
    { min_remaining_seconds: '-1' }, { min_remaining_seconds: '1', max_remaining_seconds: '0' },
    { session_id: '   ' }, { session_id: 'Client\tA' }, { session_id: 'é'.repeat(129) }, { model: 'é'.repeat(129) },
  ]) assert.equal(buildRiskFilter(invalid), null)
  assert.equal(buildRiskFilter({ session_id: 'é'.repeat(128) })?.session_id, 'é'.repeat(128))
  for (const limit of [0, 1.5, 101]) assert.equal(buildRiskFilter({}, limit), null)
})

test('policy accepts whole hours and capacity within bounds; every save targeting enforce needs confirmation', () => {
  assert.deepEqual(buildRiskPolicy('off', '1', '1'), { mode: 'off', ttl_hours: 1, capacity: 1 })
  assert.deepEqual(buildRiskPolicy('observe', '168', '100000'), { mode: 'observe', ttl_hours: 168, capacity: 100000 })
  assert.deepEqual(buildRiskPolicy('enforce', '24', '100000'), { mode: 'enforce', ttl_hours: 24, capacity: 100000 })
  for (const v of ['', '0', '1.4', '169']) assert.equal(buildRiskPolicy('off', v, '100'), null)
  for (const v of ['', '0', '2e3', '100001']) assert.equal(buildRiskPolicy('observe', '24', v), null)
  assert.equal(buildRiskPolicy('other', '24', '100'), null)
  assert.equal(confirmEnforce(buildRiskPolicy('enforce', '24', '100')!), true)
  assert.equal(confirmEnforce(buildRiskPolicy('off', '24', '100')!), false)
  assert.equal(confirmEnforce(buildRiskPolicy('observe', '24', '100')!), false)
})

test('a second editor disabling enforcement makes a stale hours-only PUT a potential activation', () => {
  const tabA = new QueryClient(), tabB = new QueryClient()
  const key = ['risk-policy', 0]
  const initial = buildRiskPolicy('enforce', '24', '100')!
  for (const tab of [tabA, tabB]) tab.setQueryData(key, initial)
  tabB.setQueryData(key, { ...initial, mode: 'off' })
  const stale = tabA.getQueryData<typeof initial>(key)!
  const edited = buildRiskPolicy(stale.mode, '48', String(stale.capacity))!
  assert.equal(tabB.getQueryData<typeof initial>(key)?.mode, 'off')
  assert.equal(confirmEnforce(edited), true)
  assert.equal(confirmEnforce(edited, initial), true, 'an approval for different hours cannot be reused')
  assert.equal(confirmEnforce(edited, { ...edited, capacity: 50 }), true)
  assert.equal(confirmEnforce(edited, { ...edited, mode: 'off' }), true)
  assert.equal(confirmEnforce(edited, { ...edited }), false)
  tabA.clear(); tabB.clear()
})

const row: components['schemas']['RiskSession'] = {
  id: 'A'.repeat(43), session_id: 'Client-A', user_id: 1, key_id: 2, group_id: 3, account_id: 4,
  source: 'session-id', model: 'Model', type: 'cyber_policy', mode: 'observe', count: 2,
  first_at: '2026-08-01T08:00:00Z', last_at: '2026-08-01T09:00:00Z', expires_at: '2026-08-02T09:00:00Z',
}
const page: components['schemas']['RiskPage'] = {
  now: '2026-08-02T08:00:00.500Z', total: 80, capacity: 100, warning: true, rows: [], next_cursor: null,
}

test('empty windows and partial matches advance until a full page, using only the remaining limit', async () => {
  const signal = new AbortController().signal
  const calls: unknown[] = []
  const result = await loadRiskPage({ user_id: 1, limit: 2 }, ['prev'], signal, async (filter, active) => {
    assert.equal(active, signal)
    calls.push(filter)
    switch (filter.cursor) {
      case 'prev': return { ...page, next_cursor: 'one' }
      case 'one': return { ...page, rows: [row], next_cursor: 'two' }
      case 'two': return { ...page, next_cursor: 'three' }
      case 'three': return { ...page, next_cursor: 'four', rows: [{ ...row, id: 'E'.repeat(43) }] }
      default: throw new Error('unexpected cursor')
    }
  })
  assert.deepEqual(calls, ['prev', 'one', 'two', 'three'].map((cursor, i) => ({ user_id: 1, cursor, limit: i < 2 ? 2 : 1 })))
  assert.equal(result.rows.length, 2)
  assert.equal(result.next_cursor, 'four')
  assert.equal(result.total, 80)
  assert.equal(result.warning, true)
  assert.equal(remainingSeconds(row.expires_at, result.now), 3599)
  assert.equal(remainingSeconds(row.first_at, result.now), 0)
  assert.deepEqual(await loadRiskPage({ limit: 20 }, [], signal, async ({ cursor }) => cursor ? page : { ...page, next_cursor: 'one' }), page)
})

test('cancelled reads, looping cursors and failed windows never publish stale, partial or empty results', async () => {
  const abort = new AbortController()
  const signal = abort.signal
  const loop = ['one', 'two', 'one']
  await assert.rejects(loadRiskPage({}, [], signal, async () => ({ ...page, next_cursor: loop.shift() ?? null })), /cursor/)
  const prev = ['prev']
  await assert.rejects(loadRiskPage({}, ['prev'], signal, async () => ({ ...page, next_cursor: prev.shift() ?? null })), /cursor/)
  await assert.rejects(loadRiskPage({}, [], signal, async ({ cursor }) => {
    if (cursor) throw new Error('unavailable')
    return { ...page, next_cursor: 'more', rows: [row] }
  }), /unavailable/)
  await assert.rejects(loadRiskPage({}, [], signal, async () => {
    abort.abort()
    return { ...page, rows: [row] }
  }), { name: 'AbortError' })
})

const read = (path: string) => readFileSync(new URL(path, import.meta.url), 'utf8')

test('Risk Control is in the existing admin branch and follows Probe rules only in admin navigation', () => {
  const app = read('../App.tsx')
  const shell = read('../components/app-shell.tsx')
  const admin = app.match(/path: 'app',\s*element: <RequireAdmin \/>,\s*children: \[([\s\S]*?)\],/)?.[1]
  assert.ok(admin?.includes("path: 'risk-control', element: <RiskControl />"))
  assert.equal(app.match(/<RiskControl \/>/g)?.length, 1)
  assert.ok(shell.slice(shell.indexOf('const adminNav:'), shell.indexOf('const supplierNav:'))
    .match(/to: '\/app\/probe-rules'.*\n\s*\{ to: '\/app\/risk-control', key: 'nav.riskControl'/))
  assert.equal(shell.match(/to: '.*risk-control'/g)?.length, 1)
  assert.equal(en.nav.riskControl, 'Risk Control')
  assert.equal(zh.nav.riskControl, '风控中心')
})

test('search data stays out of URLs, query keys and errors; both mutations refresh, including a release conflict', () => {
  const src = read('../pages/risk-control.tsx')
  assert.doesNotMatch(src, /localStorage|sessionStorage|console\.|searchParams|URLSearchParams|\.message\b|dangerouslySetInnerHTML|UpstreamKey|\.Token\b/)
  assert.doesNotMatch(src, /queryKey:.*(?:filter|draft|session_id|row\.)/i)
  assert.match(src, /useDebounced\(filters, 300\)/)
  assert.match(src, /confirmEnforce\([^)]+\).*setConfirm/)
  assert.match(src, /release\.mutate\(\w+\.id\)/)
  assert.match(src, /\.status === 409[\s\S]{0,120}risk\.conflict/)
  assert.doesNotMatch(src, /setQueryData\(\['risk-policy'/)
  assert.match(src, /if \(page\.epoch !== epoch\) go\(\)/)
  assert.match(src, /const go = \(cursors: string\[\] = \[\]\) => \{\s*setDialog\(null\)/)
})

async function testServer(t: import('node:test').TestContext) {
  const vite = await createServer({
    root: fileURLToPath(new URL('../..', import.meta.url)), configFile: false,
    resolve: { alias: { '@': fileURLToPath(new URL('..', import.meta.url)) } },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null }, optimizeDeps: { noDiscovery: true },
  })
  t.after(() => vite.close())
  return vite
}

test('SSR shows global capacity warning and escaped ID, and distinguishes no matches from a safe retry', async t => {
  const vite = await testServer(t)
  Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => 'en' }, configurable: true })
  const { default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts')
  const { default: RiskControl } = await vite.ssrLoadModule('/src/pages/risk-control.tsx')
  const client = new QueryClient({ defaultOptions: { queries: { refetchOnMount: false } } })
  t.after(() => client.clear())
  const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(RiskControl)))
  client.setQueryData(['risk-policy', 0], { mode: 'observe', ttl_hours: 24, capacity: 100 })
  render()
  const search = client.getQueryCache().find({ queryKey: ['risk-sessions'], exact: false })
  assert.ok(search)
  client.setQueryData(search.queryKey, { ...page, rows: [{ ...row, session_id: '<Client-A>' }] })
  const html = render()
  assert.ok(html.includes('80 / 100') && html.includes('80%'))
  assert.equal((html.match(/type="datetime-local"/g) ?? []).length, 6)
  assert.ok(html.includes('autocomplete="off"') || html.includes('autoComplete="off"'))
  assert.ok(html.includes('type="number"') && html.includes('max="168"') && html.includes('max="100000"'))
  assert.ok(html.includes('&lt;Client-A&gt;') && !html.includes('<Client-A>'))
  assert.ok(html.includes('#2') && html.includes('3599'))
  client.setQueryData(search.queryKey, { ...page, warning: false, total: 1 })
  assert.ok(render().includes(i18n.t('risk.empty')))
  search.setState({ status: 'error', error: new Error('not-for-display') })
  const failure = render()
  assert.ok(failure.includes(i18n.t('common.retry')) && !failure.includes(i18n.t('risk.empty')))
  assert.ok(!failure.includes('not-for-display'))
  assert.match(html, /<h1[^>]*>Risk Control<\/h1>/)
  await i18n.changeLanguage('zh-CN')
  assert.match(render().match(/<h1[^>]*>.*?<\/h1>/)?.[0] ?? '', /<h1[^>]*>风控中心<\/h1>/)
})

test('a failed candidate query shows a local safe retry and leaves the numeric ID picker available', async t => {
  const vite = await testServer(t)
  Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => 'en' }, configurable: true })
  const { default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts')
  const { default: RiskControl } = await vite.ssrLoadModule('/src/pages/risk-control.tsx')
  const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false, refetchOnMount: false } } })
  t.after(() => client.clear())
  const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(RiskControl)))
  render()
  const key = ['risk-candidates', 'key_id', '']
  const candidates = client.getQueryCache().find({ queryKey: key })!
  candidates.setState({ status: 'error', error: new Error('backend detail') })
  const html = render()
  const picker = html.slice(html.indexOf('id="risk-key_id"'), html.indexOf('id="risk-group_id"'))
  assert.ok(picker.includes(i18n.t('risk.candidatesFailed')) && picker.includes(i18n.t('common.retry')))
  assert.ok(!html.includes('backend detail'))
  client.setQueryData(key, [])
  assert.ok(!render().includes(i18n.t('risk.candidatesFailed')))
})

test('the policy editor survives a failed policy refresh and keeps its save lifecycle during epoch reloads', async t => {
  const vite = await testServer(t)
  Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => 'en' }, configurable: true })
  const { default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts')
  const { default: RiskControl } = await vite.ssrLoadModule('/src/pages/risk-control.tsx')
  const { adminApi: api } = await vite.ssrLoadModule('/src/lib/api/client.ts')
  const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false, refetchOnMount: false } } })
  t.after(() => client.clear())
  const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(RiskControl)))
  const key = ['risk-policy', 0]
  client.setQueryData(key, { mode: 'observe', ttl_hours: 24, capacity: 100 })
  client.getQueryCache().find({ queryKey: key })!.setState({ status: 'error', error: new Error('not-for-display') })
  const error = render()
  assert.ok(error.includes(i18n.t('risk.policyFailed')) && !error.includes('not-for-display'))
  assert.match(error.match(/<input[^>]*id="risk-hours"[^>]*>/)?.[0] ?? '', /disabled/)
  client.setQueryData(['risk-epoch'], 1)
  const options = t.mock.method(client, 'defaultMutationOptions')
  render()
  assert.ok(options.mock.calls.some(c => c.result?.mutationFn === api.updateRiskPolicy), 'refresh must not unmount the draft owner')
})

test('a delayed save or release after remount refreshes both reads; a late PUT result never supersedes a newer save', async t => {
  const vite = await testServer(t)
  Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => 'en' }, configurable: true })
  await vite.ssrLoadModule('/src/lib/i18n.ts')
  const { default: RiskControl } = await vite.ssrLoadModule('/src/pages/risk-control.tsx')
  const { adminApi: api, ApiError } = await vite.ssrLoadModule('/src/lib/api/client.ts')
  const { toast } = await vite.ssrLoadModule('/src/components/ui/toast.tsx')
  t.mock.method(toast, 'add', () => {})
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, refetchOnMount: false } } })
  t.after(() => client.clear())
  const policy = { mode: 'enforce', ttl_hours: 24, capacity: 100 }
  let current = policy
  let released = false
  let oldSave = Promise.withResolvers<typeof policy>()
  const oldRelease = Promise.withResolvers<void>()
  t.mock.method(api, 'getRiskPolicy', async () => current)
  t.mock.method(api, 'searchRiskSessions', async () => ({ ...page, rows: released ? [] : [{ ...row, mode: current.mode }] }))
  t.mock.method(api, 'updateRiskPolicy', async (value: typeof policy) => value.mode === 'off' ? oldSave.promise : (current = value))
  t.mock.method(api, 'releaseRiskSession', async () => oldRelease.promise)

  // SSR gives each render a fresh component instance. Drive the page's actual query and
  // mutation options with real observers; detach the first editor while its writes wait.
  const options = t.mock.method(client, 'defaultMutationOptions')
  const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(RiskControl)))
  const latest = (key: string) => client.getQueryCache().findAll({ queryKey: [key] }).at(-1)!
  const renderLoaded = async () => {
    render()
    for (const name of ['risk-policy', 'risk-sessions']) {
      const query = latest(name)
      if (query.state.data === undefined) await client.fetchQuery({ ...query.options, queryKey: query.queryKey })
    }
    return render()
  }
  const open = async () => {
    await renderLoaded()
    const read = (name: string) => {
      const query = latest(name)
      const observer = new QueryObserver(client, { ...query.options, queryKey: query.queryKey })
      return observer.subscribe(() => {})
    }
    const stopEpoch = read('risk-epoch'), stopPolicy = read('risk-policy'), stopSessions = read('risk-sessions')
    const mutation = (fn: unknown) => new MutationObserver(client,
      options.mock.calls.map(c => c.result).findLast(o => o?.mutationFn === fn)!)
    return { save: mutation(api.updateRiskPolicy), release: mutation(api.releaseRiskSession), close: () => { stopEpoch(); stopPolicy(); stopSessions() } }
  }
  const check = async (mode: string, count: number) => {
    await renderLoaded()
    assert.equal(latest('risk-policy').state.data.mode, mode)
    assert.deepEqual(latest('risk-sessions').state.data.rows.map((r: typeof row) => r.mode), Array(count).fill(mode))
  }
  const first = await open()
  const off = { ...policy, mode: 'off' }
  const saving = first.save.mutate(off)
  const releasing = first.release.mutate(row.id)
  first.save.reset(); first.release.reset(); first.close()
  const second = await open()
  current = off
  oldSave.resolve(off)
  await saving
  await check('off', 1)

  oldSave = Promise.withResolvers<typeof policy>()
  const pending = second.save.mutate({ ...off, ttl_hours: 48 })
  second.save.reset(); second.close()
  const newer = await open()
  await newer.save.mutate({ ...policy, mode: 'observe' })
  await check('observe', 1)
  oldSave.resolve({ ...off, ttl_hours: 48 })
  await pending
  await check('observe', 1)
  released = true
  oldRelease.resolve()
  await releasing
  await check('observe', 0)
  released = false
  current = policy
  t.mock.method(api, 'releaseRiskSession', async () => { throw new ApiError(409, 'conflict') })
  const third = await open()
  await assert.rejects(third.release.mutate(row.id), { status: 409 })
  await check('enforce', 1)
  third.close(); newer.close()
})

test('admin client keeps the exact ID in no-store POST JSON; DELETE addresses only the opaque mark', async t => {
  const vite = await testServer(t)
  const { ApiClient } = await vite.ssrLoadModule('/src/lib/api/client.ts')
  const api = new ApiClient(() => null)
  const calls: [string, RequestInit][] = []
  const policy = { mode: 'observe', ttl_hours: 24, capacity: 100000 }
  const signal = new AbortController().signal
  const id = row.id
  const filter = { session_id: 'Client-A', key_id: 2, user_id: 1 }
  t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
    calls.push([url, init])
    return init.method === 'DELETE' ? new Response(null, { status: 204 }) : Response.json(init.method === 'POST' ? page : policy)
  })
  assert.equal(typeof api.getRiskPolicy, 'function')
  await api.getRiskPolicy(signal)
  assert.equal(calls[0][1].signal, signal)
  await api.updateRiskPolicy(policy)
  await api.searchRiskSessions(filter, signal)
  await api.releaseRiskSession(id)
  assert.deepEqual(calls.map(([url, { method, body }]) => [url, method ?? 'GET', body]), [
    ['/api/admin/risk/policy', 'GET', undefined],
    ['/api/admin/risk/policy', 'PUT', JSON.stringify(policy)],
    ['/api/admin/risk/sessions/search', 'POST', JSON.stringify(filter)],
    [`/api/admin/risk/sessions/${id}`, 'DELETE', undefined],
  ])
  assert.equal(calls[2][1].cache, 'no-store')
  assert.equal(calls[2][1].signal, signal)
})

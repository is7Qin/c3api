// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createElement, type ReactElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { createServer } from 'vite'

test('only complete samples establish zero; old, missing and failed readings are unknown', async () => {
  const { inflightStatus, accountConcurrency } = await import('./inflight.ts')
  const ready = { isError: false, isPaused: false }
  assert.equal(accountConcurrency(inflightStatus('complete', ready), 0), 0)
  assert.equal(accountConcurrency('complete', undefined), '—')
  assert.equal(accountConcurrency(inflightStatus('partial', ready), 9), 9)
  assert.equal(accountConcurrency('partial', undefined), '—')
  assert.equal(accountConcurrency('partial', 0), '—')
  assert.equal(inflightStatus('unavailable', ready), 'unavailable')
  assert.equal(inflightStatus(undefined, ready), 'unavailable')
  for (const query of [{ ...ready, isError: true }, { ...ready, isPaused: true }]) {
    assert.equal(inflightStatus('complete', query), 'unavailable')
    assert.equal(inflightStatus('partial', query), 'unavailable')
  }
  assert.equal(accountConcurrency('unavailable', 9), '—')
})

async function setup(t: TestContext) {
  const storage = new Map([['c3api_lang', 'zh-CN']])
  Object.defineProperty(globalThis, 'localStorage', { value: { getItem: (key: string) => storage.get(key) ?? null }, configurable: true })
  const vite = await createServer({
    root: fileURLToPath(new URL('../..', import.meta.url)), configFile: false,
    resolve: { alias: { '@': fileURLToPath(new URL('..', import.meta.url)) } },
    server: { middlewareMode: true, hmr: false, ws: false, watch: null }, optimizeDeps: { noDiscovery: true },
    // App also creates a browser router; SSR only needs its API re-export.
    plugins: [{ name: 'app-api', load(id) {
      if (id.endsWith('/src/App.tsx')) return "export { adminApi as api } from '@/lib/api/client'"
    } }],
  })
  t.after(() => vite.close())
  await vite.ssrLoadModule('/src/lib/i18n.ts')
  const client = new QueryClient({ defaultOptions: { queries: { refetchOnMount: false } } })
  t.after(() => client.clear())
  const render = (page: ReactElement) => renderToStaticMarkup(createElement(QueryClientProvider, { client }, page))
  const query = (key: string) => client.getQueryCache().find({ queryKey: [key], exact: false })!
  return { vite, client, storage, render, query }
}

const text = (html: string) => html.replace(/<[^>]*>/g, ' ')

test('dashboard separates the 30s water level from the 10s ranking, including stale responses', async t => {
  const { vite, client, render, query } = await setup(t)
  const { default: Dashboard } = await vite.ssrLoadModule('/src/pages/dashboard.tsx')
  const html = () => render(createElement(Dashboard))
  html()
  const overview = query('overview'), top = query('users-top')
  assert.equal(overview.options.refetchInterval, 30_000)
  assert.equal(top.options.refetchInterval, 10_000)
  const water = (inflight_status?: string, concurrency = 9) => client.setQueryData(overview.queryKey, {
    summary: {}, resources: {}, accounts: { inflight_status, concurrency, max_concurrency: 10 },
  })
  const rank = (inflight_status?: string, empty = false) => client.setQueryData(top.queryKey, {
    inflight_status, users: empty ? [] : [{ user_id: 3, email: 'ranked-user', concurrency: 9 }], other_concurrency: empty ? 0 : 2,
  })
  const bar = 'h-3 w-full overflow-hidden rounded-full'
  water('complete', 0)
  rank('complete', true)
  const idle = html()
  assert.ok(idle.includes('暂无在途请求') && idle.includes('0.0%') && idle.includes(bar))
  water('complete', 15)
  const over = html()
  assert.ok(over.includes('15 /') && over.includes('100.0%') && over.includes('接近上限'))

  water('partial', 1)
  rank('partial', true)
  const partial = html()
  assert.equal(partial.match(/数据不完整/g)?.length, 2)
  assert.match(text(partial), /已观测并发 1/)
  assert.doesNotMatch(text(partial), /暂无在途请求|%|接近上限/)
  assert.ok(!partial.includes(bar))
  rank('partial')
  const ranked = html()
  assert.equal(ranked.match(/数据不完整/g)?.length, 2)
  assert.ok(ranked.includes('ranked-user') && ranked.includes('其他用户'))

  water('complete')
  rank('complete')
  top.setState({ fetchStatus: 'fetching' })
  overview.setState({ fetchStatus: 'fetching' })
  const refreshing = html()
  assert.ok(refreshing.includes('ranked-user') && refreshing.includes('90.0%'))
  top.setState({ fetchStatus: 'paused' })
  assert.equal(top.state.status, 'success')
  const topPaused = html()
  overview.setState({ fetchStatus: 'paused' })
  assert.equal(overview.state.status, 'success')
  const paused = html()
  top.setState({ fetchStatus: 'idle' })
  const waterPaused = html()
  assert.deepEqual([topPaused, paused, waterPaused].map(view => view.match(/集群并发暂不可用/g)?.length ?? 0), [1, 2, 1])
  assert.ok(topPaused.includes('90.0%') && waterPaused.includes('ranked-user'))
  assert.doesNotMatch(text(topPaused), /ranked-user|其他用户|暂无在途请求/)
  assert.ok(!paused.includes(bar))
  assert.doesNotMatch(text(paused), /9 \/|%/)
  overview.setState({ fetchStatus: 'idle' })
  const resumed = html()
  assert.ok(resumed.includes('ranked-user') && resumed.includes('90.0%'))
  assert.doesNotMatch(resumed, /集群并发暂不可用/)

  for (const status of ['unavailable', undefined, 'complete']) {
    water(status)
    rank(status)
    if (status === 'complete') {
      top.setState({ status: 'error', error: new Error('offline') })
      assert.ok(!html().includes('ranked-user') && html().includes('90.0%'))
      overview.setState({ status: 'error', error: new Error('offline') })
    }
    const unavailable = html()
    assert.equal(unavailable.match(/集群并发暂不可用/g)?.length, 2)
    assert.ok(!unavailable.includes(bar))
    assert.doesNotMatch(text(unavailable), /ranked-user|其他用户|暂无在途请求|9 \/|%/)
  }
})

for (const kind of ['admin', 'supplier']) {
  test(`${kind} accounts: visible counts on 200, no cached rows or actions on a failed refresh`, async t => {
    const { vite, client, storage, render, query } = await setup(t)
    const { default: Accounts } = await vite.ssrLoadModule('/src/pages/accounts.tsx')
    const { ApiScopeProvider } = await vite.ssrLoadModule('/src/lib/api/scope.tsx')
    const { adminApi, supplierApi } = await vite.ssrLoadModule('/src/lib/api/client.ts')
    const value = { kind, api: kind === 'admin' ? adminApi : supplierApi }
    const html = () => render(createElement(ApiScopeProvider, { value }, createElement(Accounts)))
    html()
    const list = query('accounts')
    assert.equal(list.options.refetchInterval, 10_000)
    // Distinct limits identify the adjacent current-count cells in each rendered row.
    const rows = [{ ID: 1, Name: 'sample', MaxConcurrency: 71, concurrency: 37 }, { ID: 2, Name: 'other', MaxConcurrency: 72 }]
    client.setQueryData(list.queryKey, { inflight_status: 'partial', rows, total: 2 })
    const partial = text(html())
    assert.equal(partial.match(/数据不完整/g)?.length, 1)
    assert.match(partial, /71\s+37\s/)
    assert.match(partial, /72\s+—\s/)
    storage.set('accounts-hidden-columns', '["curConcurrency"]')
    assert.doesNotMatch(text(html()), /数据不完整|71\s+37\s/)
    storage.delete('accounts-hidden-columns')
    client.setQueryData(list.queryKey, { rows, total: 2 })
    const legacy = text(html())
    assert.ok(legacy.includes('集群并发暂不可用'))
    assert.match(legacy, /71\s+—\s/)
    client.setQueryData(list.queryKey, { inflight_status: 'complete', rows: [rows[0], { ...rows[1], concurrency: 0 }], total: 2 })
    const complete = text(html())
    assert.match(complete, /72\s+0\s/)
    assert.doesNotMatch(complete, /数据不完整|集群并发暂不可用/)

    list.setState({ fetchStatus: 'fetching' })
    assert.match(text(html()), /71\s+37\s/)
    list.setState({ fetchStatus: 'paused' })
    assert.equal(list.state.status, 'success')
    const paused = text(html())
    assert.ok(paused.includes('集群并发暂不可用') && paused.includes('sample'))
    assert.match(paused, /71\s+—\s/)
    assert.match(paused, /72\s+—\s/)
    list.setState({ fetchStatus: 'idle' })
    const resumed = text(html())
    assert.match(resumed, /71\s+37\s/)
    assert.doesNotMatch(resumed, /集群并发暂不可用/)

    // Run the actual page query and HTTP client, replacing only the network response.
    let response = Response.json({ inflight_status: 'unavailable', rows, total: 2 })
    t.mock.method(globalThis, 'fetch', async (url: string) => {
      assert.equal(url.split('?')[0], kind === 'admin' ? '/api/admin/accounts' : '/api/user/supplier/accounts')
      return response
    })
    const refresh = () => client.fetchQuery({ ...list.options, queryKey: list.queryKey, retry: false })
    await refresh()
    const unavailable = html()
    assert.ok(unavailable.includes('集群并发暂不可用') && unavailable.includes('sample'))
    assert.ok(unavailable.includes('title="编辑"') && unavailable.includes('title="删除"'))
    assert.match(text(unavailable), /71\s+—\s/)

    response = Response.json({ error: 'forbidden' }, { status: 403 })
    await assert.rejects(refresh(), { name: 'ApiError', status: 403 })
    assert.ok(list.state.data, 'the previous response is still cached')
    const denied = html()
    assert.equal(denied.includes('sample'), false, '403 must not expose a cached account')
    assert.ok(!denied.includes('title="编辑"') && !denied.includes('title="删除"'))
    assert.ok(denied.includes('加载失败：forbidden') && !denied.includes('集群并发暂不可用'))

    list.setState({ status: 'error', error: new Error('offline') })
    const offline = html()
    assert.ok(offline.includes('加载失败：offline') && !offline.includes('sample') && !offline.includes('集群并发暂不可用'))
  })
}

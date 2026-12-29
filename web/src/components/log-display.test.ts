// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import path from 'node:path'
import { after, before, test } from 'node:test'
import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'
import { renderToStaticMarkup } from 'react-dom/server'
import { createServer, type ViteDevServer } from 'vite'
import { useCursorLogs } from './use-cursor-logs.ts'

Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => null } })
const root = path.resolve(import.meta.dirname, '../..')
let vite: ViteDevServer
let display: typeof import('./log-display.tsx')
let client: typeof import('../lib/api/client.ts')
let i18n: typeof import('../lib/i18n.ts').default
before(async () => {
  vite = await createServer({
    root, configFile: false, logLevel: 'error', appType: 'custom',
    resolve: { alias: { '@': path.resolve(root, 'src') } },
    server: { middlewareMode: true, hmr: false, ws: false },
  })
  i18n = (await vite.ssrLoadModule('/src/lib/i18n.ts')).default
  await i18n.changeLanguage('zh-CN')
  display = await vite.ssrLoadModule('/src/components/log-display.tsx')
  client = await vite.ssrLoadModule('/src/lib/api/client.ts')
})
after(() => vite.close())

test('中止使用中性标记，不影响错误或成功', () => {
  const badge = (type: string) => renderToStaticMarkup(createElement(display.ErrorTypeBadge, { type }))
  assert.doesNotMatch(badge('abort'), /(?:red|emerald)-\d/)
  assert.match(badge('abort'), />中止</)
  assert.match(badge('5xx'), />5xx 错误</)
  assert.match(badge('none'), />正常</)
})

test('异常默认排除中止，切换清冲突；全部和用量独立精筛', () => {
  const { logView, LogViews } = display
  assert.ok(logView && LogViews, '两页缺少共享视图')
  assert.deepEqual(logView().params, { exclude_aborts: true })
  assert.deepEqual(logView('errors', 'abort').params, { exclude_aborts: true })
  assert.deepEqual(logView('errors', 'timeout').params, { exclude_aborts: true, error_type: 'timeout' })
  assert.deepEqual(logView('aborts', '5xx').params, { error_type: 'abort' })
  assert.deepEqual(logView('all').params, {})
  assert.deepEqual(logView('all', 'abort').params, { error_type: 'abort' })
  assert.deepEqual(logView('usage', 'none').params, { error_type: 'none' })
  assert.deepEqual(logView('usage').params, {})
  assert.deepEqual([...logView().types].sort(), ['429', '4xx', '5xx', 'auth', 'billing', 'network', 'no_account', 'timeout'])
  const html = renderToStaticMarkup(createElement(LogViews, { view: logView(), onChange: () => {} }))
  assert.match(html, /aria-pressed="true"[^>]*>错误（不含中止）</)
  assert.match(html, /aria-pressed="false"[^>]*>中止</)
  assert.match(html, /aria-pressed="false"[^>]*>全部异常</)
})

const query = { from: '2026-12-01T00:00:00Z', to: '2026-12-02T00:00:00Z', group_id: 8, model: 'model', key_id: 9 }
for (const audience of ['admin', 'user'] as const) {
  test(`${audience}：两页查询与缓存按有效视图隔离，异常列不直接显示原文`, () => {
    const src = readFileSync(path.resolve(root, 'src/pages', audience === 'admin' ? 'logs.tsx' : 'user/logs.tsx'), 'utf8')
    assert.equal(src.includes('l.ErrorMessage'), false, '不能对中止行直接展示 / 复制历史诊断')
    assert.ok(src.includes(`<LogDetails audience="${audience}" row={l}`))
    for (const part of ['<LogViews ', '<LogTypeSelect ', '<LogLoadError ']) assert.ok(src.includes(part), part)
    assert.ok(src.includes("[view.kind, tab === 'errors' ? errParams : usageParams]"))
    assert.ok(src.includes('...filters.errors.params'))
    assert.ok(src.includes('error_type: filters.usage.params.error_type'))
    assert.ok(src.includes('!isError && !isLoading && rows.length > 0'), '本页辅助筛选为空时分页不能消失')
  })

  test(`${audience}：首页、翻页都必须收到 true；旧节点拒绝参数时提供重置`, async t => {
    const load = audience === 'admin' ? client.adminApi.getErrLogs : client.userApi.getMyErrLogs
    const urls: string[] = []
    const result = { rows: [{ ID: 18, RequestID: 'test' }], next_cursor: 18 }
    let body: unknown = result
    let status = 200
    t.mock.method(globalThis, 'fetch', async (url: string) => {
      urls.push(url)
      return Response.json(body, { status })
    })
    const params = { ...query, exclude_aborts: true }
    for (const aborts_excluded of [undefined, false, 'true']) {
      body = { ...result, aborts_excluded }
      await assert.rejects(load(params), e => e instanceof client.AbortFilterUnavailable)
      await assert.rejects(load({ ...params, cursor: 21 }), e => e instanceof client.AbortFilterUnavailable)
    }
    body = { ...result, aborts_excluded: true }
    assert.deepEqual(await load({ ...params, cursor: 21 }), body)
    assert.ok(urls.at(-1)?.startsWith(`/api/${audience}/err_logs?`))
    assert.match(urls.at(-1)!, /exclude_aborts=true&cursor=21/)
    body = result
    assert.deepEqual(await load({ ...query, error_type: 'abort' }), result)
    assert.match(urls.at(-1)!, /error_type=abort/)
    assert.doesNotMatch(urls.at(-1)!, /exclude_aborts/)
    assert.deepEqual(await load(query), result)
    const errors = [new client.AbortFilterUnavailable()]
    for (const [code, reason] of [[400, undefined], [422, undefined], [400, 'RAW_REASON']] as const) {
      status = code
      body = { error: 'RAW_REJECTION', reason }
      errors.push(await load(params).catch(e => e))
    }
    for (const error of errors) {
      const html = renderToStaticMarkup(createElement(display.LogLoadError, { error, view: display.logView(), onChange: () => {} }))
      assert.match(html, /role="alert"/)
      assert.match(html, /不支持排除中止/)
      assert.match(html, /<button[^>]*>[^<]*全部异常/)
      assert.doesNotMatch(html, /RAW_/)
    }
  })
}

for (const [detail, expected] of [
  [{ reason: 'raw_horizon', retention_days: 13 }, /原始日志保留截止.*13 天/],
  [{ reason: 'window_invalid' }, /窗口本身非法/],
  [{ reason: 'raw_horizon', retention_days: 'RAW_DAYS' }, /原始日志保留截止/],
] as const) {
  test(`日志窗口拒绝 ${JSON.stringify(detail)}：不误报旧节点，不回显原文`, async t => {
    t.mock.method(globalThis, 'fetch', async () => Response.json({ error: 'RAW_WINDOW', ...detail }, { status: 400 }))
    for (const load of [client.adminApi.getErrLogs, client.userApi.getMyErrLogs]) {
      for (const view of [display.logView(), display.logView('all')]) {
        const error = await load({ ...query, ...view.params }).catch(e => e)
        const html = renderToStaticMarkup(createElement(display.LogLoadError, { error, view, onChange: () => {} }))
        assert.match(html, /role="alert"/)
        assert.match(html, expected)
        assert.doesNotMatch(html, /RAW_|不支持排除中止|<button/)
      }
    }
  })
}

test('中止证据：旧行、未知枚举和空数组均不泄露旧文案；已知并列、真假与零不混用', async () => {
  const { LogDetails } = display
  assert.ok(LogDetails, '缺少统一的安全展示和复制入口')
  const row = { ErrorType: 'abort', ErrorMessage: 'RAW_SECRET', StatusCode: 499 }
  const render = (stream?: unknown, audience = 'admin', overrides = {}) =>
    renderToStaticMarkup(createElement(LogDetails, { audience, row: { ...row, ...overrides, stream } }))
  const unknown = { business_bytes: null, source_terminal_seen: null }
  for (const stream of [undefined, { ...unknown, signals: [] }, { ...unknown, signals: ['RAW_FUTURE', 'constructor'] }]) {
    const html = render(stream)
    assert.match(html, /请求中止，原因未确认/)
    assert.doesNotMatch(html, /RAW_|constructor|已取消|\b0 B|源终态未见/)
    assert.match(html, /未测量.*源终态未知/)
  }
  const malformed = render({ signals: null, business_bytes: 'RAW_BYTES', source_terminal_seen: 'false' })
  assert.doesNotMatch(malformed, /RAW_|源终态已见/)
  assert.match(malformed, /未测量.*源终态未知/)
  const both = { signals: ['request_canceled', 'sdk_read_canceled'], business_bytes: 83912, source_terminal_seen: false }
  const html = render(both)
  const text = '入口请求已取消 · SDK 读取返回取消'
  assert.ok(html.includes(`title="${text}`))
  assert.ok(html.includes(`>${text}`))
  assert.match(html, /aria-label="[^"]*判定时已写出 83,912 B[^"]*源终态未见/)
  assert.match(html, /whitespace-pre-line/)
  assert.doesNotMatch(html, /RAW_|主动|成功/)
  const write = { signals: ['downstream_io_error', 'write_budget_claimed'], business_bytes: 0, source_terminal_seen: true }
  assert.match(render(write), /下游写入失败 · 下游写预算已触发[\s\S]*判定时已写出 0 B.*源终态已见/)
  assert.match(render(write, 'admin', { ErrorType: '5xx', ErrorMessage: 'Existing message' }), /Existing message[\s\S]*下游写入失败/)
  assert.match(render(undefined, 'user', { ErrorType: 'network', ErrorMessage: 'Safe message' }), /title="Safe message"/)
  const personal = { ...both, signals: ['sdk_read_canceled', 'read_canceled', 'RAW_FUTURE'] }
  assert.match(render(personal, 'user'), /读取返回取消/)
  assert.doesNotMatch(render(personal, 'user'), /RAW_|SDK|入口请求已取消|客户端/)
  await i18n.changeLanguage('en')
  try {
    assert.match(render(both), /Incoming request canceled · SDK read returned cancellation/)
    assert.match(render(undefined, 'user'), /Request aborted, cause unconfirmed/)
    assert.doesNotMatch(render(personal, 'user'), /RAW_|SDK|client|logs\./)
  } finally {
    await i18n.changeLanguage('zh-CN')
  }
})

test('补链缺确认停在已验页；切键首帧不串页，旧请求晚到不补新链', async t => {
  // 只挂载 hook（返回 null）；无需模拟 HTML 渲染，也不替换 React 的状态、effect 或游标实现。
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true, window: { HTMLIFrameElement: class {} } })
  const container = Object.assign(new EventTarget(), { nodeType: 1, tagName: 'DIV', ownerDocument: new EventTarget() })
  const mount = createRoot(container)
  t.after(async () => {
    await act(async () => mount.unmount())
    delete globalThis.window
    delete globalThis.IS_REACT_ACT_ENVIRONMENT
  })
  const pending = Promise.withResolvers<Response>()
  const requests: string[] = []
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    requests.push(url)
    if (url.includes('cursor=20')) return pending.promise
    if (url.includes('cursor=10')) return Response.json({ rows: [{ ID: 9 }], next_cursor: 9 })
    if (url.includes('error_type=abort')) return Response.json({ rows: [{ ID: 20 }], next_cursor: 20 })
    return Response.json({ aborts_excluded: true, rows: [{ ID: 10 }], next_cursor: 10 })
  })
  let page: ReturnType<typeof useCursorLogs>
  const frames: number[][] = []
  function Probe({ params }) {
    page = useCursorLogs([params], cursor => client.adminApi.getErrLogs({ ...query, ...params, cursor: cursor ?? undefined }))
    frames.push(page.rows.map(r => r.ID))
    return null
  }
  await act(async () => mount.render(createElement(Probe, { params: { error_type: 'abort' } })))
  await act(async () => page.goToPage(4))
  assert.equal(page.isFetching, true)
  frames.length = 0
  await act(async () => mount.render(createElement(Probe, { params: { exclude_aborts: true } })))
  assert.deepEqual(frames[0], [], '切换首帧绝不能把前一视图缓存当成新页')
  assert.deepEqual(page.rows, [{ ID: 10 }])
  await act(async () => pending.resolve(Response.json({ rows: [{ ID: 19 }], next_cursor: 19 })))
  assert.equal(requests.length, 3)
  assert.deepEqual(page.rows, [{ ID: 10 }])
  await act(async () => page.goToPage(4))
  assert.equal(requests.length, 4)
  assert.equal(page.loadedPages, 1)
  assert.equal(page.page, 1)
  assert.ok(page.error instanceof client.AbortFilterUnavailable)
})

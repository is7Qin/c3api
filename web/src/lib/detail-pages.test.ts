// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { registerHooks } from 'node:module'
import { after, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router-dom'
import { createServer } from 'vite'

// 直接跑 client/i18n；测试进程只需解析 @/ 下的 .ts 模块。
const hooks = registerHooks({
  resolve(id, ctx, next) {
    return next(id.startsWith('@/') ? new URL(`../${id.slice(2)}.ts`, import.meta.url).href : id, ctx)
  },
})
after(() => hooks.deregister())
Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => null }, configurable: true })

test('jump labels preserve empty English suffix and fall back only for missing translations', async () => {
  const { default: i18n } = await import('./i18n.ts')
  const jump = (lng: string) => `${i18n.t('list.jumpTo', { lng })} 2${i18n.t('list.jumpPage', { lng })}`
  assert.equal(jump('en'), 'Go to page 2')
  assert.equal(jump('zh-CN'), '跳至第 2页')
  assert.equal(jump('fr'), '跳至第 2页')
})

test('uses and owner invite clients send the requested window, not just the default first page', async t => {
  const { adminApi, userApi } = await import('./api/client.ts')
  const urls: string[] = []
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    urls.push(url)
    return Response.json({ total: 0, rows: [], invites: [] })
  })
  await adminApi.getRedemptionCodeUses(7, { limit: 20, offset: 40 })
  await adminApi.getRedemptionCodeUses(9, { limit: 20, offset: 0 })
  await userApi.listUserOrgInvites({ limit: 20, offset: 200 })
  await userApi.listUserOrgInvites()
  assert.deepEqual(urls, [
    '/api/admin/redemption-codes/7/uses?limit=20&offset=40',
    '/api/admin/redemption-codes/9/uses?limit=20&offset=0',
    '/api/user/org/invites?limit=20&offset=200',
    '/api/user/org/invites',
  ])
})

test('supplier balance client sends an explicit clear without rewriting unchanged hours', async t => {
  const { adminApi } = await import('./api/client.ts')
  const { buildSupplierBalancePatch } = await import('./supplier-balance.ts')
  const initial = {
    supplier_user_id: 7, available: 0, lifetime_credited: 0, lifetime_paid: 0, bucket_rows: 0,
    share_percent: 90, freeze_hours: 12,
  }
  const requests: unknown[] = []
  t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
    requests.push([url, init.method, init.body])
    return Response.json({ ...initial, share_percent: null })
  })
  const patch = buildSupplierBalancePatch(initial, ' ', '12')
  assert.ok(typeof patch !== 'string')
  await adminApi.patchSupplierBalance(initial.supplier_user_id, patch)
  assert.deepEqual(requests, [['/api/admin/supplier/balances/7', 'PATCH', '{"share_percent":null}']])
})

test('page resize starts over; only a settled success can correct a shrinking tail', async () => {
  const { detailPager, FIRST_DETAIL_PAGE } = await import('./page-numbers.ts')
  assert.deepEqual(FIRST_DETAIL_PAGE, { limit: 20, offset: 0 })
  let page = FIRST_DETAIL_PAGE
  const set = (next: typeof page) => { page = next }
  const query = { isSuccess: true, fetchStatus: 'idle', data: { total: 205 } }
  const pager = detailPager(page, set, query)
  assert.deepEqual(pager.pageSizes, [10, 20, 50, 100])
  assert.equal(pager.total, 205)
  pager.onOffsetChange(200)
  assert.deepEqual(page, { limit: 20, offset: 200 })
  detailPager(page, set, query).onLimitChange(100)
  assert.deepEqual(page, { limit: 100, offset: 0 })
  page = { limit: 100, offset: 200 }
  const tail = { ...query, data: { total: 200 } }
  detailPager(page, set, { ...tail, isSuccess: false })
  detailPager(page, set, { ...tail, fetchStatus: 'fetching' })
  assert.equal(page.offset, 200)
  detailPager(page, set, tail)
  assert.deepEqual(page, { limit: 100, offset: 100 })
  detailPager(page, set, { ...query, data: { total: 0 } })
  assert.deepEqual(page, { limit: 100, offset: 0 })
})

const source = (name: string) => readFileSync(new URL(`../pages/${name}.tsx`, import.meta.url), 'utf8')
for (const [file, name, call, key] of [
  ['redemption-codes', 'uses', 'getRedemptionCodeUses(usesFor!.ID, usesPage)', "'redemption-uses', usesFor?.ID, usesPage"],
  ['supplier-admin', 'settlements', 'listAdminSupplierSettlements({', "'admin-supplier-settlements', status, kind, settlementsPage"],
  ['supplier-admin', 'balances', 'listSupplierBalances(balancesPage)', "'admin-supplier-balances', balancesPage"],
  ['user/organization', 'invites', 'listUserOrgInvites(invitesPage)', "'user', 'org', 'invites'"],
  ['user/plans', 'plans', 'listUserSubscriptionPlans(plansParams)', '...USER_PLANS_QUERY_KEY, plansParams'],
]) {
  test(`${name}: separate window in request, cache and pager, with retry on the same query`, () => {
    const page = source(file)
    assert.ok(page.includes(call), call)
    assert.ok(page.includes(`queryKey: [${key}`))
    assert.ok(page.includes(`const ${name}Pager = detailPager(${name}Page, `))
    assert.ok(page.includes(`<Pagination {...${name}Pager}`))
    assert.ok(page.includes(`${name}Q.refetch()`))
  })
}

test('reopening uses resets its offset without resetting codes; settlements keep their own filters', () => {
  const uses = source('redemption-codes')
  assert.ok(uses.includes('enabled: !!usesFor'))
  assert.match(uses.match(/onClick=\{[^\n]*setUsesFor\(c\)[^\n]*/)?.[0] ?? '', /setUsesPage\(/)
  const supplier = source('supplier-admin')
  const request = supplier.split('listAdminSupplierSettlements({')[1].split('})')[0]
  assert.ok(request.includes('...settlementsPage'))
  for (const filter of ['status', 'kind']) {
    assert.ok(request.includes(`${filter}: ${filter} === 'all' ? undefined : ${filter}`))
    const change = supplier.split(`value={${filter}} onValueChange=`)[1].split('\n')[0]
    assert.ok(change.includes('settlementsPager.onOffsetChange(0)'))
  }
  assert.ok(supplier.includes('refetchInterval: 15_000'))
  assert.ok(source('user/plans').includes('page: plansPage.offset / plansPage.limit + 1, page_size: plansPage.limit'))
})

const detailServer = () => createServer({
  root: fileURLToPath(new URL('../..', import.meta.url)), configFile: false,
  resolve: { alias: { '@': fileURLToPath(new URL('..', import.meta.url)) } },
  server: { middlewareMode: true, hmr: false, watch: null }, optimizeDeps: { noDiscovery: true },
})

test('temporary credit clients send pages without adding an owner to the personal route', async t => {
  const { adminApi, userApi } = await import('./api/client.ts')
  const urls: string[] = []
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    urls.push(url)
    return Response.json({ total: 0, total_usd: 0, rows: [] })
  })
  await adminApi.getAdminTempBalances({ user_id: 7, page: 2, page_size: 20 })
  await userApi.getTempBalances({ page: 2, page_size: 20 })
  await userApi.getTempBalances()
  assert.deepEqual(urls, [
    '/api/admin/temp-balances?user_id=7&page=2&page_size=20',
    '/api/user/temp-balances?page=2&page_size=20',
    '/api/user/temp-balances',
  ])
})

test('admin credit dialog uses the full filtered amount and reopens on page one', () => {
  const users = source('users')
  assert.ok(users.includes("queryKey: ['admin', 'temp-balances', tempUser?.ID, tempPage]"))
  assert.match(users, /getAdminTempBalances\(\{\s*user_id: tempUser!.ID!,\s*page: tempPage.offset \/ tempPage.limit \+ 1,\s*page_size: tempPage.limit/)
  assert.ok(users.includes('setTempPage(FIRST_DETAIL_PAGE); setTempUser(u)'))
  assert.ok(users.includes('fmtUSD(tempBalancesQ.data.total_usd)'))
  assert.ok(users.includes('<Pagination {...tempPager}'))
  assert.ok(users.includes('tempBalancesQ.refetch()'))
})

test('profile last page and wallet show the full precise credit; only wallet uses the first FEFO expiry', async t => {
  const vite = await detailServer()
  t.after(() => vite.close())
  const { default: i18n } = await import('./i18n.ts')
  const { formatDateTime } = await import('../components/fmt.ts')
  const { default: Wallet } = await vite.ssrLoadModule('/src/pages/user/wallet.tsx')
  const { default: Profile } = await vite.ssrLoadModule('/src/pages/user/profile.tsx')
  const client = new QueryClient()
  client.setQueryData(['user', 'me'], { ID: 7 })
  const render = (page: typeof Wallet, path = '/') => renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(MemoryRouter, { initialEntries: [path] }, createElement(page))))
  const first = ['user', 'temp-balances', 7, { page: 1, page_size: 1 }]
  const expires = '2026-08-01T00:00:00Z'
  const row = { id: 1, amount_usd: 1, expires_at: expires, note: null }
  client.setQueryData(first, { total: 21, total_usd: 25.001, rows: [row] })
  // SSR 无点击事件；只给本次 Vite 实例的个人中心注入第二页初始窗口。
  const { FIRST_DETAIL_PAGE } = await vite.ssrLoadModule('/src/lib/page-numbers.ts')
  FIRST_DETAIL_PAGE.offset = 20
  const last = ['user', 'temp-balances', 7, { page: 2, page_size: 20 }]
  client.setQueryData(last, { total: 21, total_usd: 25.001, rows: [{ ...row, id: 21, expires_at: null, note: 'last grant' }] })
  const profile = render(Profile)
  assert.ok(profile.includes('last grant'))
  assert.ok(profile.includes('$25.001'))
  assert.ok(profile.includes('aria-current="page"'))
  const wallet = render(Wallet)
  assert.ok(wallet.includes('$25.001'))
  assert.ok(wallet.includes(formatDateTime(expires)))
  client.setQueryData(first, { total: 1, total_usd: 1, rows: [{ ...row, expires_at: null }] })
  assert.ok(render(Wallet).includes(i18n.t('user.profile.tempPermanent')))
  client.setQueryData(first, { total: 0, total_usd: 0, rows: [] })
  assert.ok(!render(Wallet).includes(i18n.t('user.profile.tempPermanent')))

  await t.test('wallet shows the payment without assuming a top-up and hides expired links in both views', t => {
    t.mock.method(Date, 'now', () => Date.parse('2026-08-01T00:01:00Z'))
    client.setQueryData(['user', 'features'], { payment: true })
    client.setQueryData(['user', 'payment-methods'], [{ pay_type: 'test', currency: 'CNY' }])
    const renderOrder = (status: string, expires_at: string) => {
      const order = {
        id: 8, order_no: 'P8', status, expires_at, created_at: '2026-08-01T00:00:00Z',
        pay_url: 'https://pay.example.com/old', amount_usd: '5.00', pay_amount: '36.00', currency: 'CNY',
      }
      const page = { total: 1, rows: [order] }
      client.setQueryData(['user', 'orders', 'locate', 'P8'], page)
      client.setQueryData(['user', 'orders', { page: 1, page_size: 20, status: 'all' }], page)
      client.setQueryData(['user', 'order', 8], order)
      return render(Wallet, '/user/wallet?order=P8')
    }
    const future = '2026-08-01T00:02:00Z'
    const paid = renderOrder('paid', future)
    assert.ok(paid.includes(i18n.t('user.wallet.paidDesc', { amount: '36.00 CNY' })))
    assert.doesNotMatch(paid, /余额已更新|balance is updated|credited/i)
    const label = i18n.t('user.wallet.continuePay')
    assert.equal(renderOrder('pending', future).split(label).length - 1, 2)
    const expired = renderOrder('pending', '2026-08-01T00:01:00Z')
    assert.ok(!expired.includes(label))
    assert.ok(expired.includes(i18n.t('user.wallet.paymentUnavailable')))
    assert.ok(expired.includes(i18n.t('user.wallet.polling')))
  })
})

test('owner invites wait for identity on first failure but remain available on a failed refresh', async t => {
  const vite = await detailServer()
  t.after(() => vite.close())
  const { default: i18n } = await import('./i18n.ts')
  const { default: Page } = await vite.ssrLoadModule('/src/pages/user/organization.tsx')
  const client = new QueryClient({ defaultOptions: { queries: { retryOnMount: false } } })
  client.setQueryData(['user', 'me', 'org'], { role: 'owner' })
  const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(Page)))
  const queryKey = ['user', 'org', 'summary']
  const fail = () => client.prefetchQuery({ queryKey, queryFn: () => Promise.reject(new Error('503')) })
  await fail()
  const initial = render()
  assert.ok(!initial.includes('type="email"'))
  assert.equal(client.getQueryCache().findAll({ queryKey: ['user', 'org', 'invites'] }).length, 0)
  assert.ok(initial.includes(i18n.t('common.retry')))

  client.setQueryData(queryKey, { organization: { ID: 7, Name: 'Sample' }, wallet: { balance: 0, receivables: 0 } })
  await fail()
  assert.ok(render().includes('type="email"'))
  assert.ok(client.getQueryCache().find({ queryKey: ['user', 'org', 'invites', 7, { limit: 20, offset: 0 }] }))
})

test('owner history keeps org invalidation, resets only on create and acts only on pending rows', () => {
  const owner = source('user/organization')
  const invites = owner.split('function InvitesSection(')[1].split('function TransferDialog(')[0]
  assert.ok(owner.includes('<InvitesSection key={orgID} orgID={orgID}'))
  assert.ok(invites.includes("queryKey: ['user', 'org', 'invites', orgID, invitesPage]"))
  assert.match(invites, /setEmail\(''\)\s+setInvitesPage\([^\n]+\)\s+void qc.invalidateQueries/)
  assert.equal(invites.match(/invalidateQueries\(\{ queryKey: \['user', 'org'\]/g)?.length, 3)
  assert.ok(invites.includes("const pending = inv.status === 'pending'"))
  assert.ok(invites.includes('disabled={!pending || resendMut.isPending}'))
  assert.ok(invites.includes('disabled={!pending || revokeMut.isPending}'))
})

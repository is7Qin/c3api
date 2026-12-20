// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅制四页的**源码形状**门禁（spec subscription-console W1–W5）。
//
// 本仓没有 jsdom / 渲染测试（不引入）：页面级判据只能读源码断言形状。这里钉住的是
// 「最容易静默回归」的那几处，而不是全部实现细节：
//
//   W1 路由/闸门/菜单：`SubscriptionFeatureGate` 恰一次、四条路由各一次、管理两页在
//      RequireAdmin 支内而用户两页不在；菜单过滤在最外层（subscription 包住 payment）；
//      面包屑保持 3 参 + **路径域**守卫（不得写成全局 `subscription ? … : null`）。
//   W2 套餐页：D6 三点文案齐备、`shouldConfirmRenewPrice` 恰一处、上下架走整行投影
//      `planInputFromRow`、软删行禁用开关、删除是二次确认。
//   W3 订阅页：`/cancel` 零命中（只暴露 `/revoke`）、吊销二次确认、补发结局三态、
//      `created_from/to` 过 `toRFC3339`、分页用 `PagePagination`。
//   W4 升级：`canUpgrade` 恰一处且 current 来自**订阅快照**（`termsOfSubscription`）、
//      D3 两态提示走 `downgradeHintFor`、**没有**强制降级入口；用户面零 `/change`。
//   W5 用户面：checkout 依赖 `listPaymentMethods` + 支付开关、`pay_url` 跳转恰一处、
//      已有活跃订阅禁用；我的订阅走 `userSubscriptionListParams` + `item.subscription.status`。
//
// ⚠ web 的测试不得读 web/ 之外的文件（Dockerfile 的 web stage 只 COPY web/）。
import { describe, it, type TestContext } from 'node:test'
import assert from 'node:assert/strict'
import { existsSync, readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { QueryClient, QueryClientProvider, QueryObserver } from '@tanstack/react-query'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router-dom'
import { createServer } from 'vite'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf8')
// 剥注释后再做「不得出现/恰一处」类断言：注释里解释「不暴露 /cancel」是合法的，
// 违规的是真调用。JSX 的 `{/* … */}` 也走 `/* */` 分支。
const stripComments = (src: string): string =>
  src.replace(/\/\*[\s\S]*?\*\//g, '').replace(/(^|[^:])\/\/.*$/gm, '$1')

const count = (src: string, needle: string) => src.split(needle).length - 1
const countRe = (src: string, re: RegExp) => (src.match(re) ?? []).length

const PLANS = stripComments(read('../pages/subscription-plans.tsx'))
const SUBS = stripComments(read('../pages/subscriptions.tsx'))
const USER_PLANS = stripComments(read('../pages/user/plans.tsx'))
const USER_SUB = stripComments(read('../pages/user/subscription.tsx'))
const APP = read('../App.tsx')
const APP_FLAT = APP.replace(/\s+/g, ' ')
const SHELL = read('../components/app-shell.tsx')
const SETTINGS = read('../pages/settings.tsx')
const FEATURES = read('./use-features.ts')
const CLIENT = read('./api/client.ts')
const { SUBSCRIPTION_PATHS } = await import('./subscription-visibility.ts')

// 从 marker 所在位置向前找它所在块的 '{'，再按花括号配平取出整块（与
// payment-visibility.test.ts 同款；只用于本仓手写路由，不做通用解析）。
function blockOf(src: string, marker: string): string {
  const at = src.indexOf(marker)
  assert.notEqual(at, -1, `找不到标记：${marker}`)
  const open = src.lastIndexOf('{', at)
  assert.notEqual(open, -1, `标记之前没有 '{'：${marker}`)
  let depth = 0
  for (let i = open; i < src.length; i++) {
    const c = src[i]
    if (c === '{') depth++
    else if (c === '}') {
      depth--
      if (depth === 0) return src.slice(open, i + 1)
    }
  }
  return assert.fail(`花括号不平衡：${marker}`)
}

describe('W1 路由与闸门（App.tsx）', () => {
  it('四条订阅路由各挂一次，且全在订阅闸门内', () => {
    const gate = blockOf(APP, 'element: <SubscriptionFeatureGate />')
    for (const p of SUBSCRIPTION_PATHS) {
      // 路由字面量 = 路径去掉开头的 '/'
      const seg = p.replace(/^\//, '')
      assert.equal(count(gate, `path: '${seg}'`), 1, `闸门内缺少或重复路由 ${p}`)
      assert.equal(count(APP_FLAT, `path: '${seg}'`), 1, `路由 ${p} 必须恰一处`)
    }
  })

  it('管理两页在 RequireAdmin 支内，用户两页**不在**角色门控内', () => {
    const gate = blockOf(APP, 'element: <SubscriptionFeatureGate />')
    const admin = blockOf(gate, 'element: <RequireAdmin />')
    assert.equal(count(admin, "path: 'app/subscription-plans'"), 1)
    assert.equal(count(admin, "path: 'app/subscriptions'"), 1)
    // 用户面两页必须在闸门内、但**不在** RequireAdmin 块内（普通用户就是买方）。
    assert.equal(count(admin, "path: 'user/plans'"), 0, '用户套餐页不得落进 RequireAdmin')
    assert.equal(count(admin, "path: 'user/subscription'"), 0, '我的订阅不得落进 RequireAdmin')
    assert.equal(count(gate, "path: 'user/plans'"), 1)
    assert.equal(count(gate, "path: 'user/subscription'"), 1)
  })

  it('闸门恰一次，分支顺序：未登录 → 加载中 → 关闭 404 → 放行', () => {
    assert.equal(countRe(APP_FLAT, /element: <SubscriptionFeatureGate \/>/g), 1)
    const i = APP.indexOf('function SubscriptionFeatureGate')
    assert.notEqual(i, -1, '找不到 SubscriptionFeatureGate')
    const j = APP.indexOf('\nfunction ', i + 1)
    const body = APP.slice(i, j === -1 ? undefined : j)
    assert.ok(body.includes('const { subscription, resolved } = useFeatures()'), '闸门必须从 useFeatures() 取开关与 resolved')
    const branches = body.slice(body.indexOf('useFeatures()'))
    const tokens = ['getToken', 'resolved', '<NotFound />', '<Outlet />']
    const pos = tokens.map((tk) => branches.indexOf(tk))
    pos.forEach((p, k) => assert.notEqual(p, -1, `闸门缺少 ${tokens[k]}`))
    for (let k = 1; k < pos.length; k++) assert.ok(pos[k] > pos[k - 1], `${tokens[k - 1]} 必须先于 ${tokens[k]}`)
  })

  it('开关 fail-closed：加载中/失败一律按关闭', () => {
    assert.ok(FEATURES.includes('subscription: q.data?.subscription === true'), 'subscription 必须 fail-closed')
    assert.ok(FEATURES.includes('resolved: q.isSuccess || q.isError'))
  })
})

describe('W1 菜单与面包屑（app-shell.tsx）', () => {
  it('过滤嵌套最外层是 subscriptionNavFor（payment/supplier 子串形态不变）', () => {
    assert.ok(SHELL.includes('const { supplier, payment } = useFeatures()'), '既有解构行不得改写')
    assert.ok(SHELL.includes('const subscription = useFeatures().subscription'), '订阅开关走第二次调用（同 query key 去重）')
    assert.ok(
      SHELL.includes('subscriptionNavFor(paymentNavFor(adminNavFor(adminNav, supplier), payment), subscription)'),
      '管理组过滤必须 subscription(payment(adminNavFor(...)))',
    )
    assert.ok(SHELL.includes('subscriptionNavFor(paymentNavFor(userNav, payment), subscription)'), '用户组过滤必须在最外层')
  })

  it('四个菜单项各一次，路径与 SUBSCRIPTION_PATHS 同一组字面量', () => {
    for (const p of SUBSCRIPTION_PATHS) assert.equal(count(SHELL, `to: '${p}'`), 1, p)
  })

  it('面包屑保持 3 参，且订阅守卫只作用于**路径域**内', () => {
    assert.equal(count(SHELL, 'breadcrumbFor(location.pathname, supplier, payment)'), 1, 'breadcrumbFor 必须是 3 参调用')
    assert.equal(count(SHELL, 'breadcrumbFor(location.pathname, supplier, payment,'), 0, 'breadcrumbFor 不得变成 4 参')
    // 全局 `subscription ? … : null` 会让所有页面的面包屑在开关未解析期/关闭期消失。
    assert.ok(
      SHELL.includes('((!subscription && isSubscriptionPath(location.pathname)) ? null : breadcrumbFor(location.pathname, supplier, payment))'),
      '订阅路径域守卫必须与 isSubscriptionPath 同时出现',
    )
    assert.ok(SHELL.includes("import { isSubscriptionPath, subscriptionNavFor } from '@/lib/subscription-visibility'"))
  })
})

describe('W2 套餐页（管理面）', () => {
  it('D6：shouldConfirmRenewPrice 恰一处，三点文案齐备，确认后才提交', () => {
    assert.equal(count(PLANS, 'shouldConfirmRenewPrice('), 1)
    // 新建 / 非 true → true 才弹：`prev` 必须来自编辑前的行（新建 = undefined）。
    assert.ok(PLANS.includes("const prev = editing === 'new' || editing === null ? undefined : editing.renew_at_current_price"))
    assert.ok(PLANS.includes('if (shouldConfirmRenewPrice(prev, built.input.renew_at_current_price))'))
    for (const k of [
      'subscriptions.plans.renewConfirm.title',
      'subscriptions.plans.renewConfirm.p1',
      'subscriptions.plans.renewConfirm.p2',
      'subscriptions.plans.renewConfirm.p3',
    ]) {
      assert.equal(count(PLANS, k), 1, `D6 文案缺 ${k}`)
    }
    // 确认框里的按钮才真正提交（提交路径经过 pendingInput）。
    assert.ok(PLANS.includes('setPendingInput(built.input)'), '未确认前必须停在确认框')
    // D6 双重提交守卫：`commit(` 恰两处（submit 的直通分支 + 确认框的确认分支）；
    // 多一处就是「没确认也提交」的第三条路径，少一处就是一端失效。
    assert.equal(count(PLANS, 'commit('), 2, 'D6 提交路径只允许两条（直通 + 确认框）')
  })

  it('上下架开关走**整行投影**（10 required 键），软删行禁用', () => {
    assert.equal(count(PLANS, 'planInputFromRow('), 1, '整行投影只允许一处（上下架开关）')
    assert.ok(PLANS.includes('api.updateSubscriptionPlan(v.plan.id, { ...planInputFromRow(v.plan), enabled: v.enabled })'))
    assert.ok(PLANS.includes('disabled={softDeleted || toggleMut.isPending}'), '软删行必须禁用开关')
    assert.ok(PLANS.includes('const softDeleted = plan.deleted_at != null'))
  })

  it('删除是软删 + 二次确认；不含 /cancel；金额走 parseUSDInput', () => {
    assert.equal(count(PLANS, 'deleteSubscriptionPlan('), 1)
    assert.ok(PLANS.includes('subscriptions.plans.deleteConfirm'))
    assert.equal(count(PLANS, '/cancel'), 0, '套餐页不得出现 /cancel')
    assert.ok(count(PLANS, 'parseUSDInput(') >= 2, '价格与授信都要过 parseUSDInput')
    assert.ok(PLANS.includes('periodCountMax('), '周期上限必须取契约值')
    assert.equal(count(PLANS, 'periodLabel('), 1, '周期文案必须走 periodLabel（不写死「月」）')
    assert.ok(PLANS.includes('include_deleted: includeDeleted'))
  })
})

describe('W3 订阅页（管理面）', () => {
  it('/cancel 零命中，立即终止只走 /revoke 且二次确认', () => {
    assert.equal(count(SUBS, '/cancel'), 0, '`/cancel` 与 `/revoke` 是同一动作的别名，UI 只暴露一个')
    assert.equal(count(SUBS, 'cancelSubscription'), 0)
    assert.equal(count(SUBS, 'revokeSubscription('), 1)
    assert.ok(SUBS.includes('subscriptions.revoke.title'))
    assert.ok(SUBS.includes('subscriptions.revoke.confirm'))
    // 文案必须交代「未用完授信作废、不退款、不追缴」（i18n 叶子由 locales 门禁守）。
  })

  it('补发是幂等命令，结局三态各有文案', () => {
    assert.equal(count(SUBS, 'grantSubscriptionCycle('), 1)
    for (const k of ['subscriptions.grant.outcomeIssued', 'subscriptions.grant.outcomeAlready', 'subscriptions.grant.outcomeSkipped']) {
      assert.equal(count(SUBS, k), 1, `补发结局缺 ${k}`)
    }
  })

  it('改条款与改本期是两条命令（七字段全量 / 单字段）', () => {
    assert.equal(count(SUBS, 'patchSubscription('), 1)
    assert.equal(count(SUBS, 'patchSubscriptionCycle('), 1)
    const terms = blockOf(SUBS, 'body: {')
    assert.ok(SUBS.includes(`termsMut.mutate(${terms})`), '校验实际提交的 body，而不是相邻的表单初值')
    for (const field of ['period_kind', 'period_count', 'price_usd', 'allowance_usd', 'group_id', 'concurrency_floor', 'grace_days']) {
      assert.ok(terms.includes(`${field}:`), `改条款缺字段 ${field}`)
    }
    assert.ok(SUBS.includes('granted_amount_usd: v.grantedUsd'), '改本期只发 granted_amount_usd')
  })

  it('created_from/to 过 toRFC3339（裸日期会被服务端 400）', () => {
    assert.ok(SUBS.includes('const from = toRFC3339(createdFrom)'))
    assert.ok(SUBS.includes('const to = toRFC3339(createdTo)'))
    assert.ok(SUBS.includes('created_from: from'))
    assert.ok(SUBS.includes('created_to: to'))
    assert.ok(SUBS.includes('<DateTimePicker'), '时间窗必须用 datetime-local 形态的挑选器')
    assert.equal(countRe(SUBS, /<PagePagination/g), 1, '管理面分页用既有 page/page_size 组件')
  })

  it('详情面：plan 可空、无未收口周期时 grant 可空', () => {
    assert.ok(SUBS.includes('subscriptions.detail.planMissing'))
    assert.ok(SUBS.includes('detail.plan ?'), 'plan 为 null 必须走「套餐不可读」分支')
    assert.ok(SUBS.includes('subscriptions.detail.grantNone'))
    assert.ok(SUBS.includes('detail.grant ?'), 'grant 为 null 必须走「无未收口周期」分支')
    assert.ok(SUBS.includes('subscriptions.detail.eventsEmpty'))
    assert.ok(SUBS.includes('subscriptions.detail.cyclesEmpty'))
  })
})

describe('订阅历史分页', () => {
  it('详情缓存刷新中不允许开框；改条款开框和保存时都同步核对详情', () => {
    assert.ok(SUBS.includes("const detail = detailQ.isSuccess && detailQ.fetchStatus === 'idle' ? detailQ.data : undefined"))
    assert.ok(SUBS.includes('const sub = detail?.subscription'))
    assert.ok(SUBS.includes('onClick={openTerms} disabled={!sub}'))
    assert.ok(SUBS.includes('isCurrentSubscriptionRead(qc.getQueryState(detailQuery.queryKey), detail)'))
    for (const [name, action] of [['openTerms', 'setTermsForm(subscriptionTermsForm(sub))'], ['openCycleEditor', 'setEditingCycle(openCycle)'],
      ['submitTerms', 'termsMut.mutate('], ['submitCycle', 'cycleMut.mutate(']]) {
      const start = SUBS.indexOf(`const ${name} = () => {`)
      const end = SUBS.indexOf(action)
      assert.ok(start >= 0 && end > start && SUBS.slice(start, end).includes('!detailIsCurrent()'), action)
    }
  })

  it('两个编辑框内均可重试详情，保存按钮和提交守卫共用编辑基线判据', () => {
    assert.ok(SUBS.includes('const detailFailure = detailQ.isError && <LoadFailed onRetry={() => detailQ.refetch()} />'))
    for (const kind of ['Terms', 'Cycle']) {
      const start = SUBS.indexOf(`t('subscriptions.patch${kind}.title')`)
      const end = SUBS.indexOf('</Dialog>', start)
      assert.ok(start >= 0 && end > start)
      const dialog = SUBS.slice(start, end)
      assert.ok(dialog.includes('{detailFailure}'), kind)
      assert.ok(dialog.includes(`onClick={submit${kind}} disabled={!canSave${kind}}`), kind)
      const submit = SUBS.slice(SUBS.indexOf(`const submit${kind} = () => {`), SUBS.indexOf(`${kind.toLowerCase()}Mut.mutate(`))
      assert.ok(submit.includes(`!canSave${kind}`), kind)
    }
    assert.ok(SUBS.includes('setTermsFor(sub)') && SUBS.includes('sameSubscriptionTerms(termsFor, sub)'))
    assert.doesNotMatch(SUBS, /termsFor [!=]== sub/)
  })

  it('认购要等活跃检查结束，并在点击时重新核对同一查询，不能沿用空缓存', () => {
    assert.ok(USER_PLANS.includes("const mineLoaded = mineQ.isSuccess && mineQ.fetchStatus === 'idle'"))
    const buy = blockOf(USER_PLANS, 'checkout.mutate(plan.id)')
    assert.ok(buy.slice(0, buy.indexOf('checkout.mutate(')).includes('!isCurrentSubscriptionRead(qc.getQueryState(mineQuery.queryKey), mineQ.data)'))
  })

  it('点击早于重渲染时拒绝刷新中、失败、换代和失效的订阅缓存', async () => {
    const { isCurrentSubscriptionRead } = await import('./subscription.ts')
    const client = new QueryClient()
    const queryKey = ['user', 'subscriptions', 8, { active_only: true }]
    const empty = client.setQueryData(queryKey, { total: 0, items: [] })
    const current = () => isCurrentSubscriptionRead(client.getQueryState(queryKey), empty)
    assert.equal(current(), true)
    const next = Promise.withResolvers<{ total: number; items: number[] }>()
    const request = client.fetchQuery({ queryKey, queryFn: () => next.promise })
    assert.equal(current(), false)
    next.resolve({ total: 1, items: [7] })
    await request
    assert.equal(current(), false)
    const active = client.getQueryData(queryKey)
    await client.invalidateQueries({ queryKey })
    assert.equal(isCurrentSubscriptionRead(client.getQueryState(queryKey), active), false)
    await assert.rejects(client.fetchQuery({ queryKey, queryFn: async () => { throw new Error() } }))
    assert.equal(isCurrentSubscriptionRead(client.getQueryState(queryKey), active), false)
  })

  it('详情两套窗口同请求、同缓存键，换订阅重置；改本期只认服务器当前段', () => {
    const query = blockOf(SUBS, 'api.getSubscription(')
    assert.ok(query.includes("queryKey: [...SUBSCRIPTION_QUERY_KEY, 'detail', detailId, detailParams]"))
    assert.ok(query.includes('api.getSubscription(detailId as number, detailParams)'))
    assert.ok(query.includes('enabled: detailId != null'))
    for (const name of ['cycles', 'events']) {
      assert.ok(SUBS.includes(`${name}_limit: ${name}Page.limit`))
      assert.ok(SUBS.includes(`${name}_offset: ${name}Page.offset`))
      assert.ok(SUBS.includes(`total: detail?.${name}_total`))
      assert.ok(SUBS.includes(`<Pagination {...${name}Pager}`))
    }
    const reset = blockOf(SUBS, 'setDetailId(id)')
    assert.ok(reset.includes('setCyclesPage(FIRST_DETAIL_PAGE)') && reset.includes('setEventsPage(FIRST_DETAIL_PAGE)'))
    assert.ok(SUBS.includes('openDetail(row.id)') && SUBS.includes('openDetail(created.id)'))
    assert.ok(SUBS.includes('const openCycle = detail?.open_cycle'))
    assert.doesNotMatch(SUBS, /cycles\.find\(/)
    assert.ok(SUBS.includes('index: openCycle.cycle_index'))
    assert.ok(SUBS.includes('setEditingCycle(openCycle)'))
    assert.ok(SUBS.includes('sameSubscriptionCycle(editingCycle, openCycle)'), '刷新换段或同段改额后，旧表单不得覆盖新值')
    assert.ok(SUBS.includes('qc.invalidateQueries({ queryKey: SUBSCRIPTION_QUERY_KEY })'))
    assert.ok(USER_SUB.includes('qc.invalidateQueries({ queryKey: [...MY_SUBSCRIPTIONS_KEY, userID] })'))
  })

  it('目录只查最新一份活跃订阅，个人卡片只在换窗口后单查，两个链接都不是原生按钮', () => {
    assert.ok(USER_PLANS.includes('...userSubscriptionListParams(1, 1), active_only: true, cycles_limit: 1'))
    assert.ok(USER_PLANS.includes("queryKey: ['user', 'subscriptions', userID, mineParams]"))
    assert.ok(USER_SUB.includes('queryKey: [...MY_SUBSCRIPTIONS_KEY, userID, params]'))
    assert.ok(USER_SUB.includes('queryKey: [...MY_SUBSCRIPTIONS_KEY, sub.user_id, cyclesParams]'))
    assert.ok(USER_SUB.includes('enabled: !embedded'))
    assert.ok(USER_SUB.includes('if (listFailed && !embedded) void qc.cancelQueries({ queryKey: cyclesQuery.queryKey, exact: true })'),
      '主列表失败时取消还在途的单卡查询，避免重试复用旧请求')
    assert.ok(USER_SUB.includes('subscription_id: sub.id'))
    assert.ok(USER_SUB.includes('cycles_offset: cyclesPage.offset'))
    assert.ok(USER_SUB.includes('cyclesQ.refetch()'))
    assert.equal(count(USER_SUB, 'nativeButton={false} render={<Link to="/user/plans" />}'), 2)
  })

  it('个人卡片只在初次显示用批读，回第一页也要单查；续费只用当前卡片', async () => {
    const { detailPager, FIRST_DETAIL_PAGE } = await import('./page-numbers.ts')
    assert.ok(USER_SUB.includes('const embedded = cyclesPage === FIRST_DETAIL_PAGE && cyclesPage.offset === 0'))
    const query = { isSuccess: true, fetchStatus: 'idle', data: { total: 21 } }
    let page = FIRST_DETAIL_PAGE
    const pager = () => detailPager(page, next => { page = next }, query)
    pager().onOffsetChange(20)
    pager().onOffsetChange(0)
    assert.deepEqual(page, FIRST_DETAIL_PAGE)
    assert.notEqual(page, FIRST_DETAIL_PAGE, '返回第一页不能再使用首次批读标记')
    assert.ok(USER_SUB.includes('isCurrentSubscriptionRead(qc.getQueryState(cyclesQuery.queryKey), cyclesQ.data)'))
    assert.ok(USER_SUB.includes('if (!item.isCurrent()) return'))
    assert.ok(USER_SUB.includes('renewOffFor?.isCurrent()'))
  })

  async function subscriptionServer(t: TestContext) {
    const vite = await createServer({
      root: fileURLToPath(new URL('../..', import.meta.url)), configFile: false,
      resolve: { alias: { '@': fileURLToPath(new URL('..', import.meta.url)) } },
      server: { middlewareMode: true, hmr: false, ws: false, watch: null }, optimizeDeps: { noDiscovery: true },
    })
    t.after(() => vite.close())
    Object.defineProperty(globalThis, 'localStorage', { value: { getItem: () => null }, configurable: true })
    return vite
  }

  it('套餐页重读期间不可按缓存价格认购；点击时还要核对当前窗口和展示的数据', async t => {
    const vite = await subscriptionServer(t)
    const { default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts')
    const { default: Plans } = await vite.ssrLoadModule('/src/pages/user/plans.tsx')
    const client = new QueryClient({ defaultOptions: { queries: { refetchOnMount: false } } })
    client.setQueryData(['user', 'features'], { payment: true, subscription: true })
    client.setQueryData(['user', 'me'], { ID: 8 })
    client.setQueryData(['user', 'payment-methods'], [{ pay_type: 'test', currency: 'USD' }])
    client.setQueryData(['user', 'subscriptions', 8, { page: 1, page_size: 1, active_only: true, cycles_limit: 1 }], { total: 0, items: [] })
    const queryKey = ['user', 'subscription-plans', { page: 1, page_size: 20 }]
    const page = (price_usd: number) => ({ total: 1, items: [{ id: 7, name: 'Plan', price_usd, period_kind: 'days', period_count: 30, allowance_usd: 2 }] })
    const canBuy = () => {
      const html = renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(MemoryRouter, null, createElement(Plans))))
      const buy = html.match(/<button\b.*?<\/button>/gs)?.find(b => b.includes(i18n.t('subscriptions.user.plans.subscribe')))
      assert.ok(buy)
      return !buy.includes(' disabled=')
    }
    client.setQueryData(queryKey, page(5))
    assert.equal(canBuy(), true)
    const gate = Promise.withResolvers<ReturnType<typeof page>>()
    const refresh = client.fetchQuery({ queryKey, queryFn: () => gate.promise })
    assert.equal(canBuy(), false, 'cached price during refetch')
    gate.resolve(page(17))
    await refresh
    assert.equal(canBuy(), true)
    const catalog = client.getQueryCache().find({ queryKey })!
    catalog.setState({ fetchStatus: 'paused' })
    assert.equal(canBuy(), false, 'paused catalog')
    catalog.setState({ fetchStatus: 'idle' })
    await client.invalidateQueries({ queryKey })
    assert.equal(canBuy(), false, 'invalidated catalog')
    const buy = blockOf(USER_PLANS, 'checkout.mutate(plan.id)')
    assert.ok(USER_PLANS.includes('isCurrentSubscriptionRead(qc.getQueryState(plansQuery.queryKey), plansQ.data)'))
    assert.ok(buy.slice(0, buy.indexOf('checkout.mutate(')).includes('!plansAreCurrent()'))
  })

  it('真实 client 保留无参数访问并发送两个独立窗口；个人卡片整行采用单查结果', async t => {
    const vite = await subscriptionServer(t)
    const { adminApi, userApi } = await vite.ssrLoadModule('/src/lib/api/client.ts')
    const urls: string[] = []
    t.mock.method(globalThis, 'fetch', async (url: string) => {
      urls.push(url)
      return Response.json({})
    })
    await adminApi.getSubscription(7)
    await adminApi.getSubscription(7, { cycles_limit: 10, cycles_offset: 20, events_limit: 50, events_offset: 100 })
    await userApi.listUserSubscriptions({ subscription_id: 7, cycles_limit: 20, cycles_offset: 40 })
    await userApi.listUserSubscriptions({ page: 1, page_size: 1, active_only: true, cycles_limit: 1 })
    assert.deepEqual(urls, [
      '/api/admin/subscriptions/7',
      '/api/admin/subscriptions/7?cycles_limit=10&cycles_offset=20&events_limit=50&events_offset=100',
      '/api/user/subscriptions?subscription_id=7&cycles_limit=20&cycles_offset=40',
      '/api/user/subscriptions?page=1&page_size=1&active_only=true&cycles_limit=1',
    ])
    const { default: i18n } = await vite.ssrLoadModule('/src/lib/i18n.ts')
    const { default: Page } = await vite.ssrLoadModule('/src/pages/user/subscription.tsx')
    // SSR 每次渲染都会重挂；避免自动重查覆盖预置的成功/错误态，另用真实请求覆盖刷新中分支。
    const client = new QueryClient({ defaultOptions: { queries: { refetchOnMount: false } } })
    client.setQueryData(['user', 'me'], { ID: 8 })
    const prefix = ['user', 'subscriptions', 8]
    const sub = { id: 7, user_id: 8, status: 'active', period_kind: 'days', period_count: 30, price_usd: 1,
      period_start: '2026-08-01T00:00:00Z', period_end: '2026-08-31T00:00:00Z' }
    const cycle = { ...sub, cycle_index: 8, granted_amount_usd: 123.45, charged_amount_usd: 0 }
    const item = { subscription: sub, grant: { amount_usd: 9.87 }, cycles_total: 21, cycles: [cycle] }
    const listKey = [...prefix, { page: 1, page_size: 20, cycles_limit: 20, cycles_offset: 0 }]
    client.setQueryData(listKey, { total: 1, items: [item] })
    const render = () => renderToStaticMarkup(createElement(QueryClientProvider, { client },
      createElement(MemoryRouter, null, createElement(Page))))
    const first = render()
    assert.ok(first.includes('$123.45') && first.includes('$9.87'))
    assert.ok(first.includes(i18n.t('list.pageInfo', { page: 1, totalPages: 2, total: 21 })))
    // SSR 仅改变本实例的嵌套窗口初值，模拟第二页；主列表缓存键不变。
    const { FIRST_DETAIL_PAGE } = await vite.ssrLoadModule('/src/lib/page-numbers.ts')
    FIRST_DETAIL_PAGE.offset = 20
    const params = { page: 1, page_size: 1, subscription_id: 7, cycles_limit: 20, cycles_offset: 20 }
    client.setQueryData([...prefix, params], { total: 1, items: [{ ...item, cycles: [{ ...cycle, granted_amount_usd: 67.89 }] }] })
    const last = render()
    assert.ok(last.includes('$67.89') && last.includes('$9.87') && !last.includes('$123.45'))
    assert.ok(last.includes(i18n.t('list.pageInfo', { page: 2, totalPages: 2, total: 21 })))
    const queryKey = [...prefix, params]
    const canceled = { ...item, subscription: { ...sub, status: 'canceled', price_usd: 17, auto_renew: true }, grant: null }
    client.setQueryData(queryKey, { total: 1, items: [canceled] })
    const revoked = render()
    assert.ok(revoked.includes(i18n.t('subscriptions.status.canceled')) && revoked.includes('$17'))
    assert.ok(!revoked.includes('$9.87'))
    const toggle = revoked.match(/<[^>]*role="switch"[^>]*>/)?.[0] ?? ''
    assert.match(toggle, /disabled/)
    assert.match(toggle, /aria-checked="true"/)
    const gate = Promise.withResolvers<never>()
    const loading = client.fetchQuery({ queryKey, staleTime: 0, queryFn: () => gate.promise })
    assert.ok(!render().includes('role="switch"'), '刷新中不能用旧卡片操作')
    gate.reject(new Error('unavailable'))
    await assert.rejects(loading)
    const unavailable = () => {
      const markup = render()
      assert.ok(markup.includes(i18n.t('subscriptions.errors.retry')))
      assert.ok(!markup.includes('role="switch"') && !markup.includes('$9.87'))
    }
    unavailable()
    client.setQueryData(queryKey, { total: 0, items: [] })
    unavailable()
    // 主列表刷新失败不能露出旧开关，也不能跳过卡片（否则重试成功会丢掉各卡片独立的窗口）。
    client.setQueryData(queryKey, { total: 1, items: [item] })
    await assert.rejects(client.fetchQuery({ queryKey: listKey, queryFn: async () => { throw new Error('unavailable') } }))
    unavailable()
    assert.ok(!render().includes(i18n.t('subscriptions.user.subscription.empty')))
    // SSR 没有持久组件实例；移除单卡缓存后，只有仍在渲染的卡片才会重新注册自己的查询。
    client.removeQueries({ queryKey })
    unavailable()
    assert.ok(client.getQueryState(queryKey), '主列表读失败时卡片仍须挂载')
    // 用同一个 observer 消费 SSR 两次渲染的真实选项：主列表失败，但第二页成功；重试前订阅已吊销。
    client.setQueryData(queryKey, { total: 1, items: [item] })
    const history = client.getQueryCache().find({ queryKey })!
    const options = () => ({ ...history.options, queryKey })
    const observer = new QueryObserver(client, options())
    t.after(observer.subscribe(() => {}))
    const recovered = { total: 1, items: [canceled] }
    const retry = Promise.withResolvers<typeof recovered>()
    const requests: unknown[] = []
    t.mock.method(userApi, 'listUserSubscriptions', (p: unknown) => { requests.push(p); return retry.promise })
    client.setQueryData(listKey, recovered)
    render()
    assert.equal(observer.getOptimisticResult(client.defaultQueryOptions(options())).fetchStatus, 'fetching')
    observer.setOptions(options())
    assert.deepEqual(requests, [params], '主列表恢复后只重查一次原历史窗口')
    const refreshing = render()
    assert.ok(!refreshing.includes('$9.87') && !refreshing.includes('role="switch"'))
    retry.resolve(recovered)
    await history.promise
    assert.ok(render().includes(i18n.t('subscriptions.status.canceled')))
    // 一个未收口的零额度周期也可能没有授信，不能说没有未收口周期。
    assert.match(i18n.t('subscriptions.detail.grantNone', { lng: 'en' }), /credit/i)
    assert.match(i18n.t('subscriptions.detail.grantNone', { lng: 'zh-CN' }), /授信/)
  })
})

describe('W4 升级（仅 canUpgrade 目标 + D3 两态提示，无强制降级）', () => {
  it('canUpgrade 恰一处，current 用**订阅快照**而不是套餐现值', () => {
    assert.equal(count(SUBS, 'canUpgrade('), 1)
    assert.ok(SUBS.includes('canUpgrade(termsOfSubscription(sub), termsOfPlan(p))'), 'current 必须来自 subscriptions 快照')
    assert.ok(SUBS.includes('const upgradeTargets = sub'), '候选列表按订阅快照过滤')
    assert.ok(SUBS.includes('upgradeTargets.length === 0'), '无候选时必须显示说明而不是空下拉')
    assert.ok(SUBS.includes('subscriptions.change.noTargets'))
  })

  it('D3 提示走冻结哨兵，两态文案齐备，且没有强制降级入口', () => {
    assert.equal(count(SUBS, 'downgradeHintFor('), 1)
    assert.equal(count(SUBS, 'subscriptions.downgradeHint'), 1)
    assert.equal(count(SUBS, 'subscriptions.insufficientBalance'), 1)
    // 降级路径只有「关自动续费、到期重订」——页面不得出现任何强制提交。
    assert.equal(countRe(SUBS, /force/gi), 0, '不得有强制降级入口')
  })

  it('用户面两页零 admin 面痕迹（无 adminApi、无 /change）', () => {
    for (const [name, src] of [['user/plans.tsx', USER_PLANS], ['user/subscription.tsx', USER_SUB]] as const) {
      assert.equal(count(src, 'adminApi'), 0, `${name} 不得引用 adminApi`)
      assert.equal(count(src, '/change'), 0, `${name} 不得出现 /change（普通用户 403）`)
      assert.equal(count(src, 'changeSubscription'), 0, `${name} 不得有升级调用`)
      assert.ok(src.includes('userApi.'), `${name} 必须只走用户面 client`)
    }
  })
})

describe('W5 用户面（checkout / 我的订阅）', () => {
  it('checkout：渠道来自 listPaymentMethods，支付关闭禁用，pending 防重复点击', () => {
    assert.equal(count(USER_PLANS, 'userApi.listPaymentMethods('), 1)
    assert.ok(USER_PLANS.includes('enabled: payment'), '支付关闭时不得请求渠道列表')
    assert.ok(USER_PLANS.includes('subscriptions.user.plans.paymentDisabled'))
    assert.ok(USER_PLANS.includes('subscriptions.user.plans.noPayTypes'), '零渠道必须有说明')
    assert.equal(count(USER_PLANS, 'checkoutSubscription('), 1)
    assert.ok(USER_PLANS.includes('disabled={!canBuy || checkout.isPending}'), 'pending 必须禁用（防重复下单）')
  })

  it('pay_url 跳转恰一处，缺失不跳转', () => {
    assert.equal(count(USER_PLANS, 'window.location.assign('), 1)
    assert.ok(USER_PLANS.includes('if (res.pay_url) window.location.assign(res.pay_url)'), 'pay_url 为空时不得跳转')
    assert.ok(USER_PLANS.includes('subscriptions.user.plans.noPayUrl'))
  })

  it('已有活跃订阅禁用（pending/active/grace）', () => {
    assert.equal(count(USER_PLANS, 'isSubscriptionActiveStatus('), 1)
    assert.ok(USER_PLANS.includes('subscriptions.user.plans.alreadySubscribed'))
    assert.ok(USER_PLANS.includes('.some((item) => isSubscriptionActiveStatus(item.subscription.status))'))
  })

  it('我的订阅：参数装配走 userSubscriptionListParams，状态读 item.subscription.status', () => {
    assert.equal(count(USER_SUB, 'userSubscriptionListParams('), 1)
    assert.ok(USER_SUB.includes('page_size'))
    assert.ok(USER_SUB.includes('item.subscription.status'), '状态必须读行内 subscription.status')
    assert.ok(USER_SUB.includes('USER_SUBSCRIPTION_PAGE_SIZES'), '页面只给 10/20 两档')
    // 服务端 page_size 上限 20：PagePagination 的档位含 50/100/1000 ⇒ 不得使用。
    assert.equal(countRe(USER_SUB, /PagePagination/), 0, '用户面不得用含非法档位的分页组件')
  })

  it('自动续费：开=即生效，关=二次确认（未用完授信作废）', () => {
    assert.equal(count(USER_SUB, 'userApi.setSubscriptionAutoRenew('), 1)
    assert.ok(USER_SUB.includes("if (next) renewMut.mutate({ id: item.subscription.id, enabled: true })"))
    assert.ok(USER_SUB.includes('else setRenewOffFor(item)'), '关自动续费必须先弹确认')
    assert.ok(USER_SUB.includes('subscriptions.user.subscription.renewOffTitle'))
    assert.equal(count(USER_SUB, 'periodLabel('), 1, '周期文案必须走 periodLabel')
  })
})

describe('错误面：不渲染服务端原文（spec §6/§10）', () => {
  it('四页都不把 error.message 贴到 UI 上（只按状态码映射固定文案）', () => {
    for (const [name, src] of [
      ['subscription-plans.tsx', PLANS],
      ['subscriptions.tsx', SUBS],
      ['user/plans.tsx', USER_PLANS],
      ['user/subscription.tsx', USER_SUB],
    ] as const) {
      assert.equal(count(src, 'errMsg'), 0, `${name} 不得使用 errMsg（服务端原文直出）`)
      assert.equal(count(src, 'Error)?.message'), 0, `${name} 不得渲染 error.message`)
      assert.equal(count(src, '.message}'), 0, `${name} 不得渲染 error.message`)
    }
    // 管理面：通用状态码映射 + 两条特殊文案（套餐名冲突 / 改本期被拒）。
    assert.ok(PLANS.includes('planMutateErrorKey('))
    assert.ok(PLANS.includes("errorStatus(e) === 409 ? 'subscriptions.plans.nameConflict'"))
    assert.ok(SUBS.includes('subscriptionErrorKey(errorStatus('))
    assert.ok(SUBS.includes("errorStatus(cycleMut.error) === 409 ? 'subscriptions.patchCycle.rejected'"))
    // 用户面：下单走 checkoutErrorKey（409/404/503 各有明确说法）。
    assert.ok(USER_PLANS.includes('checkoutErrorKey(errorStatus('))
    assert.ok(USER_SUB.includes('subscriptionErrorKey(errorStatus('))
  })

  it('加载失败给固定文案 + 重试按钮（不插值服务端消息）', () => {
    for (const [name, src] of [
      ['subscription-plans.tsx', PLANS],
      ['subscriptions.tsx', SUBS],
      ['user/plans.tsx', USER_PLANS],
      ['user/subscription.tsx', USER_SUB],
    ] as const) {
      assert.ok(src.includes('subscriptions.errors.loadFailed'), `${name} 缺少加载失败文案`)
      assert.ok(src.includes('subscriptions.errors.retry'), `${name} 缺少重试按钮文案`)
      assert.ok(src.includes('.refetch()'), `${name} 的加载失败必须可重试`)
    }
  })

  it('用户面不出现运维字段（events/actor/detail）', () => {
    for (const [name, src] of [['user/plans.tsx', USER_PLANS], ['user/subscription.tsx', USER_SUB]] as const) {
      assert.equal(count(src, 'events'), 0, `${name} 不得展示事件时间线`)
      assert.equal(count(src, 'actor'), 0, `${name} 不得展示操作者字段`)
    }
  })
})

describe('W1/W7 设置页与 client 面', () => {
  it('保存 subscription.enabled 后定向失效开关缓存（只这一个精确键）', () => {
    assert.ok(SETTINGS.includes("const SUBSCRIPTION_SWITCH_KEY = 'subscription.enabled'"))
    assert.ok(SETTINGS.includes('if (key === SUBSCRIPTION_SWITCH_KEY) qc.invalidateQueries({ queryKey: FEATURES_QUERY_KEY })'))
    assert.equal(countRe(SETTINGS, /FEATURES_QUERY_KEY/g), 3, '一处 import + 两处定向失效')
    // 3 个纯数值键只出现在分组里；总开关还会在 SUBSCRIPTION_SWITCH_KEY 常量出现一次。
    for (const k of ['subscription.sweep_interval_seconds', 'subscription.events_retention_days', 'subscription.report_max_days']) {
      assert.equal(count(SETTINGS, `'${k}'`), 1, `设置分组缺 ${k}`)
    }
    assert.equal(count(SETTINGS, "'subscription.enabled'"), 2, '总开关：分组一处 + 失效键常量一处')
    // 不得整前缀失效（会命中 ['user'] 下的所有缓存）。
    assert.doesNotMatch(SETTINGS, /invalidateQueries\(\{\s*queryKey:\s*\[\s*'user'\s*\]\s*[,}]/)
  })

  it('client：17 个订阅方法（无 cancel），删除走 request<void>', () => {
    for (const m of [
      'listSubscriptionPlans',
      'createSubscriptionPlan',
      'getSubscriptionPlan',
      'updateSubscriptionPlan',
      'deleteSubscriptionPlan',
      'listSubscriptions',
      'createSubscription',
      'getSubscription',
      'patchSubscription',
      'patchSubscriptionCycle',
      'grantSubscriptionCycle',
      'revokeSubscription',
      'changeSubscription',
      'listUserSubscriptionPlans',
      'listUserSubscriptions',
      'checkoutSubscription',
      'setSubscriptionAutoRenew',
    ]) {
      assert.equal(count(CLIENT, `${m} = (`), 1, `client 缺方法 ${m}`)
    }
    assert.equal(count(CLIENT, 'cancelSubscription'), 0, '`/cancel` 不进 UI：不得有 cancel 方法')
    assert.ok(CLIENT.includes('this.request<void>(`/subscription-plans/${id}`, { method: \'DELETE\' })'), '删除是 204 ⇒ request<void>')
    assert.ok(CLIENT.includes('`/subscriptions/${id}/revoke`'))
    assert.ok(CLIENT.includes('`/subscriptions/${id}/auto-renew`'))
  })

  it('四页文件都存在（改名/搬迁即红）', () => {
    for (const rel of [
      '../pages/subscription-plans.tsx',
      '../pages/subscriptions.tsx',
      '../pages/user/plans.tsx',
      '../pages/user/subscription.tsx',
    ]) {
      assert.equal(existsSync(new URL(rel, import.meta.url)), true, `缺少页面 ${rel}`)
    }
  })
})

describe('D3 评审轮修复（读失败三态 / 开框 reset / 页面级错误出口）', () => {
  it('M1：开自动续费失败在页面级可见（关的失败才留在确认框里）', () => {
    assert.ok(USER_SUB.includes('renewMut.error && renewOffFor == null'), '开失败必须落到页面级错误条')
    assert.ok(USER_SUB.includes('t(subscriptionErrorKey(errorStatus(renewMut.error)))'), '页面级错误条走状态码映射')
    assert.ok(USER_SUB.includes('items.length === 0 && page > 1'), '末页被清空必须回第 1 页')
    // 两个入口共用一个 mutation：开框/发起前 reset，否则上一次「开」的失败会被当成
    // 这一次「关」的结果显示在确认框里。
    assert.equal(count(USER_SUB, 'renewMut.reset()'), 1, '自动续费动作前必须 reset')
  })

  it('M2：我的订阅读失败有说明 + 重试（否则认购按钮静默全灰）', () => {
    assert.equal(count(USER_PLANS, 'mineQ.refetch()'), 1, '读失败必须可重试')
    assert.ok(USER_PLANS.includes('{mineQ.isError && ('), '读失败必须在页面上说明')
    assert.ok(USER_PLANS.includes('const mineLoaded = mineQ.isSuccess'), 'canBuy 仍以读成功为前提')
  })

  it('m7：只有渠道查询成功且为空才判 noPayTypes；失败单独重试，关闭支付时不显示', () => {
    const flat = USER_PLANS.replace(/\s+/g, ' ')
    assert.ok(flat.includes("methodsQ.isSuccess && methods.length === 0 ? 'subscriptions.user.plans.noPayTypes'"))
    assert.equal(count(USER_PLANS, 'subscriptions.user.plans.noPayTypes'), 1)
    assert.ok(flat.includes('{payment && methodsQ.isError && ( <LoadFailed onRetry={() => methodsQ.refetch()} /> )}'))
    assert.equal(count(USER_PLANS, 'methodsQ.refetch()'), 1)
    assert.ok(flat.includes('nativeButton={false} render={<Link to="/user/subscription" />}'))
  })

  it('渠道刷新失败时隐藏旧选项，认购仍须通过支付、我的订阅和渠道检查', () => {
    assert.match(USER_PLANS, /const methodsReady = payment && methodsQ\.isSuccess\s*$/m)
    assert.ok(USER_PLANS.includes('const methods = methodsReady ? methodsQ.data ?? [] : []'))
    assert.match(USER_PLANS, /const canBuy = methodsReady && blockedKey == null && mineLoaded && effectivePayType !== ''\s*&& plansQ\.fetchStatus === 'idle' && plansAreCurrent\(\)\s*$/m)
  })

  it('认购点击时同步核对同一渠道快照：失败或换代拦截，成功且数据未变的后台刷新不拦', () => {
    assert.ok(USER_PLANS.includes("const PAYMENT_METHODS_QUERY_KEY = ['user', 'payment-methods']"))
    const query = blockOf(USER_PLANS, 'userApi.listPaymentMethods()')
    assert.ok(query.includes('queryKey: PAYMENT_METHODS_QUERY_KEY') && query.includes('enabled: payment'))
    assert.equal(count(USER_PLANS, 'checkout.mutate('), 1)
    const buy = blockOf(USER_PLANS, 'checkout.mutate(plan.id)')
    assert.ok(USER_PLANS.includes(`onBuy={() => ${buy}}`))
    const gate = buy.slice(0, buy.indexOf('checkout.mutate('))
    assert.ok(gate.includes('if (!canBuy || checkout.isPending) return'))
    assert.ok(gate.includes('const entry = qc.getQueryState(PAYMENT_METHODS_QUERY_KEY)'))
    assert.ok(gate.includes("if (entry?.status !== 'success' || entry.data !== methods) return"))
    assert.doesNotMatch(gate, /fetchStatus/)
  })

  it('m1：管理面套餐候选三态（读取失败 ≠ 空列表）', () => {
    assert.equal(count(SUBS, 'plansQ.isError ? ('), 2, '两处消费者（开通下拉 / 升级候选）都要错误态')
    assert.equal(count(SUBS, 'plansQ.isPending ? ('), 2, '两处消费者都要加载态')
    assert.equal(count(SUBS, 'subscriptions.change.noTargets'), 1, '「没有可升级套餐」只在成功分支')
    assert.equal(count(SUBS, 'subscriptions.create.noPlans'), 1, '「没有上架套餐」只在成功分支')
    assert.ok(SUBS.includes('!plansQ.isError && !plansQ.isPending && plans.length === 0'), '空列表措辞必须在错误/加载之外')
  })

  it('开通和升级只在开框时共享完整候选；每次开框都清空上次选择', () => {
    assert.equal(count(SUBS, 'fetchPlanChoices(api.listSubscriptionPlans)'), 1)
    assert.ok(SUBS.includes('enabled: createOpen || changeOpen'))
    assert.equal(count(SUBS, 'plansQ.refetch()'), 2, '两个对话框都能重试整份候选')
    assert.ok(SUBS.includes("setCreatePlanId(''); setCreateOpen(true)"))
    assert.ok(SUBS.includes("setTargetPlanId(''); setChangeOpen(true)"))
  })

  it('按钮和提交共用各自的候选资格，升级不能只判断目标列表非空', () => {
    assert.ok(SUBS.includes('const canCreate = !createMut.isPending && canSelectPlan(plansQ, plans, createPlanId)'))
    assert.ok(SUBS.includes('if (!canCreate || !choicesAreCurrent()) return'))
    assert.ok(SUBS.includes('onClick={submitCreate} disabled={!canCreate}'))
    assert.ok(SUBS.includes('const canChange = !changeMut.isPending && canSelectPlan(plansQ, upgradeTargets, targetPlanId)'))
    assert.ok(SUBS.includes('sub && canChange && choicesAreCurrent() && changeMut.mutate('))
    assert.ok(SUBS.includes('disabled={!canChange}'))
  })

  it('候选刷新或换代可能先于重渲染，提交时须同步核对同一查询的状态和数据引用', () => {
    assert.ok(SUBS.includes("const choicesKey = [...PLANS_QUERY_KEY, 'upgrade-candidates']"))
    assert.ok(blockOf(SUBS, 'fetchPlanChoices(api.listSubscriptionPlans)').includes('queryKey: choicesKey'))
    const flat = SUBS.replace(/\s+/g, ' ')
    assert.ok(flat.includes('const choicesAreCurrent = () => { const entry = qc.getQueryState(choicesKey)'))
    assert.ok(flat.includes("return entry?.status === 'success' && entry.fetchStatus === 'idle' && entry.data === plansQ.data"))
  })

  it('m3：九个开框入口先 reset（重开不带上一次的失败）', () => {
    // 每个入口恰一次：多一处是「同一入口清两遍」，少一处就是某个入口会把上一次的失败带进来。
    for (const needle of ['createMut.reset()', 'grantMut.reset()', 'revokeMut.reset()', 'termsMut.reset()', 'cycleMut.reset()']) {
      assert.equal(count(SUBS, needle), 1, `订阅页缺 ${needle}`)
    }
    assert.equal(count(PLANS, 'deleteMut.reset()'), 1, '删除确认框重开前必须 reset')
    // 套餐编辑器两个入口（编辑 / 新建）各清一次**两个**保存 mutation：框内错误条是
    // `createMut.error ?? updateMut.error` 的无条件渲染，漏一处就会把上一轮的 409 直接显示出来。
    assert.equal(count(PLANS, 'createMut.reset()'), 2, '编辑与新建两个入口各清一次 createMut')
    assert.equal(count(PLANS, 'updateMut.reset()'), 2, '编辑与新建两个入口各清一次 updateMut')
    // 改套餐对话框：开框 / 关框 / 换目标 / 取消，四处都要清（error 跨次保留）。
    assert.equal(count(SUBS, 'changeMut.reset()'), 4, '改套餐：开框/关框/换目标/取消各清一次')
  })

  it('m2：getSubscriptionPlan 有真消费者（打开编辑器取最新一行，失败退回列表行并提示）', () => {
    assert.equal(count(PLANS, 'api.getSubscriptionPlan('), 1)
    assert.ok(PLANS.includes('onError: (_err, plan) => openEditor(plan, true)'), '读失败必须退回列表行')
    assert.equal(count(PLANS, 'subscriptions.plans.staleRow'), 1, '退回列表行必须在框内可见')
  })
})

// —— 切片 F：订阅运营报表页（spec subscription-reports §4.5 / F6）——
//
// 本页是**管理面第三个订阅页**，与 D3 四页共用同一个订阅开关闸门，但**不**加进
// `SUBSCRIPTION_PATHS`（那个数组是 D3 的冻结契约，恰四页）：路由挂进既有
// `RequireAdmin` 支，路径域判定由 `SUBSCRIPTION_REPORT_PATHS` 覆盖。
const REPORTS = stripComments(read('../pages/subscription-reports.tsx'))
const OPS = stripComments(read('../pages/ops.tsx'))
// 报表窗口口径的**唯一定义处**（页面只调用，不重算）。
const REPORT_LIB = stripComments(read('./subscription-reports.ts'))

describe('F 运营报表页（管理面第三页）', () => {
  it('路由在既有 RequireAdmin 支内，且不新增角色门控实例（仍恰 4 个）', () => {
    const gate = blockOf(APP, 'element: <SubscriptionFeatureGate />')
    const admin = blockOf(gate, 'element: <RequireAdmin />')
    assert.equal(count(admin, "path: 'app/subscription-reports'"), 1, '报表路由必须在订阅闸门的 RequireAdmin 支内')
    assert.equal(count(APP_FLAT, "path: 'app/subscription-reports'"), 1, '路由恰一处')
    assert.equal(countRe(APP_FLAT, /element: <RequireAdmin \/>/g), 4, '不得新增角色门控实例（复用既有块）')
  })

  it('菜单项恰一处，且开关关闭时由 subscriptionNavFor 去掉（路径域含报表页）', () => {
    assert.equal(count(SHELL, "to: '/app/subscription-reports'"), 1)
    const vis = read('./subscription-visibility.ts')
    assert.ok(vis.includes("export const SUBSCRIPTION_REPORT_PATHS = ['/app/subscription-reports'] as const"))
    assert.ok(
      vis.includes('[...SUBSCRIPTION_PATHS, ...SUBSCRIPTION_REPORT_PATHS]'),
      'isSubscriptionPath 必须同时覆盖 D3 四页与报表页（否则关掉开关后菜单仍露出 404 入口）',
    )
    // D3 的冻结数组不得被改动（它自己的用例逐项断言「恰四页」）。
    assert.equal((vis.match(/SUBSCRIPTION_PATHS = \[/g) ?? []).length, 1)
  })

  it('窗口选择器来自 lib，上限取服务端回执（不写死天数）', () => {
    assert.equal(count(REPORTS, 'reportWindowOptions('), 1, '候选值只来自 lib')
    assert.ok(REPORTS.includes('window.max_days'), '上限必须取服务端窗口回执')
    assert.equal(count(REPORTS, 'defaultReportDays('), 1, '缺省窗口来自 lib（min(30, max_days)）')
    assert.equal(countRe(REPORTS, /\[\s*7\s*,\s*30\s*,\s*90\s*,\s*365\s*\]/), 0, '页面不得写死候选天数')
    // 缺省天数常量只在 lib 里定义一次（页面不复制第二份天数知识）。
    assert.equal(count(REPORT_LIB, 'REPORT_DEFAULT_DAYS = 30'), 1)
    assert.equal(count(REPORTS, 'REPORT_DEFAULT_DAYS'), 0, '页面不得直接引用天数常量')
  })

  it('窗口：单一锚点 + 同时下发 from/to（否则选 max_days 必 400）', () => {
    assert.equal(count(REPORTS, 'reportWindowAnchor('), 1, '窗口两端只能由单一锚点算出')
    assert.equal(count(REPORTS, 'new Date()'), 1, '锚点只取一次时钟：两个读数会让跨度多出往返时间')
    // 请求必须**同时**带 from 与 to：只发 from 时服务端用它的 now 补 to。
    // 取调用点到闭合 `})` 的切片（blockOf 会命中它前面的 if 块，不适合这里）。
    const callAt = REPORTS.indexOf('api.getSubscriptionReport(')
    assert.notEqual(callAt, -1, '找不到报表请求调用点')
    const call = REPORTS.slice(callAt, REPORTS.indexOf('})', callAt))
    assert.equal(count(call, 'from:'), 1, '缺省请求必须带 from')
    assert.equal(count(call, 'to:'), 1, '必须同时带 to（否则跨度多出请求在路上的时间）')
    assert.ok(call.includes('window.from.toISOString()'), 'from 来自锚点窗口')
    assert.ok(call.includes('window.to.toISOString()'), 'to 来自同一个锚点窗口')
    // 天数统一收敛：请求与选择器用同一个值（不允许「UI 显示 7 天、请求发 30 天」）。
    assert.equal(count(REPORTS, 'clampReportDays('), 1, '天数统一经 clampReportDays 收敛')
    assert.ok(REPORTS.includes('const days = clampReportDays('), '请求与选择器共用同一个 days')
    assert.equal(count(REPORTS, 'validateReportWindow('), 1, '提交前预检必须真实调用（lib 是唯一口径）')
    assert.ok(REPORTS.includes('Promise.reject(new Error(REPORT_WINDOW_REJECTED))'), '预检不过就不发请求')
  })

  it('400 体回带的 max_days 被解析并收敛选择器（错误路径闭环）', () => {
    assert.equal(count(REPORTS, 'reportErrorMaxDays('), 1, '400 体解析只允许一处')
    assert.ok(REPORTS.includes('setErrorMaxDays('), '回带的上限必须记住（换查键后 error 会被清掉）')
    assert.ok(REPORTS.includes('setServerMaxDays(q.data.window.max_days)'), '成功回执的上限是权威值')
    assert.ok(REPORTS.includes('setErrorMaxDays(null)'), '成功回执必须清掉旧的错误上限（否则调大后无法放开）')
    assert.ok(
      REPORTS.includes('const maxDays = tighterReportCap(serverMaxDays, errorMaxDays) ?? REPORT_MAX_DAYS_FALLBACK'),
      '只有两个来源都未知才用兜底，不能把 730 天截成 365 天',
    )
    assert.ok(REPORTS.includes('setErrorMaxDays(prev => tighterReportCap(prev, fromError))'), '连续 400 只能收紧上限')
  })

  it('切换窗口不采纳缓存的成功或错误；同一数据重试成功也要清掉旧上限', () => {
    const effect = blockOf(REPORTS, 'if (!q.isFetchedAfterMount || q.isFetching) return')
    assert.ok(REPORTS.includes(`useEffect(() => ${effect}, [q.isFetchedAfterMount, q.isFetching, q.status, q.data, q.error])`))
    const flat = effect.replace(/\s+/g, ' ')
    assert.ok(flat.startsWith("{ if (!q.isFetchedAfterMount || q.isFetching) return if (q.status === 'success' && q.data) {"))
    assert.ok(flat.includes("setServerMaxDays(q.data.window.max_days) setErrorMaxDays(null) } else if (q.status === 'error') {"))
    assert.ok(flat.includes('const fromError = reportErrorMaxDays(q.error) if (fromError !== undefined) setErrorMaxDays('))
    assert.equal(count(REPORTS, 'setServerMaxDays('), 1)
    assert.equal(count(REPORTS, 'setErrorMaxDays('), 2)
  })

  it('六组口径各一个卡片 + 现金流用既有 chart + disclaimer 原样渲染', () => {
    for (const fn of ['CashFlowCard', 'MRRCard', 'PlanDistributionCard', 'CreditUsageCard', 'CloseReasonsCard', 'LifecycleCard']) {
      assert.equal(count(REPORTS, `function ${fn}(`), 1, `缺少卡片 ${fn}`)
    }
    assert.ok(REPORTS.includes("from '@/components/ui/chart'"), '现金流必须用既有 chart 组件（零新依赖）')
    assert.equal(countRe(REPORTS, /<ChartContainer/g), 1, '只有现金流一段用图表（其余是表格）')
    assert.ok(REPORTS.includes('report.disclaimer.map('), 'disclaimer 由服务端下发，原样渲染')
    assert.ok(REPORTS.includes('bpText('), '比例展示走 lib（分母 0 ⇒ 0）')
    assert.ok(REPORTS.includes('fmtUSD('), '金额展示走 components/fmt（API 已是 USD）')
    // 升级组 granted 与 charged 必须分列（两列都在表头里）。
    for (const k of ['closeReasons.charged', 'closeReasons.granted', 'closeReasons.discount']) {
      assert.ok(REPORTS.includes(k), `缺少分列字段 ${k}`)
    }
  })

  it('空态/错误/加载三态齐备，且不渲染服务端原文', () => {
    assert.ok(REPORTS.includes('<Skeleton'), '加载态')
    assert.ok(REPORTS.includes('subscriptions.reports.loadFailed'), '错误态固定文案')
    assert.ok(REPORTS.includes('subscriptions.reports.retry'), '错误态可重试')
    assert.ok(REPORTS.includes('subscriptions.reports.cashFlow.empty'), '空态文案')
    assert.ok(REPORTS.includes('.refetch()'), '错误态必须能重新拉取')
    assert.equal(count(REPORTS, 'errMsg'), 0, '不得使用服务端原文')
    assert.equal(count(REPORTS, 'Error)?.message'), 0, '不得渲染 error.message')
    assert.equal(count(REPORTS, '.message}'), 0, '不得渲染 error.message')
  })

  it('ops 告警条：阈值与判据来自 lib，sweep 间隔从 getSettings 读', () => {
    assert.equal(count(OPS, 'subscriptionSweepAlerts('), 1, '告警判据只允许一处')
    assert.equal(count(OPS, 'sweepIntervalFromSettings('), 1)
    assert.equal(count(OPS, 'api.getSettings()'), 1, '间隔必须来自运行时设置')
    assert.ok(OPS.includes('ops.subscriptionAlerts.reclaim'))
    assert.ok(OPS.includes('ops.subscriptionAlerts.issueLag'))
    assert.equal(countRe(OPS, /RECLAIM_BACKLOG_ALERT_ROWS/g), 2, 'import + 渲染各一处')
    assert.equal(countRe(OPS, /ISSUE_LAG_ALERT_FACTOR/g), 2, 'import + 渲染各一处')
  })

  it('client 新增 getSubscriptionReport 一个方法，页面文件存在', () => {
    assert.equal(count(CLIENT, 'getSubscriptionReport = ('), 1)
    assert.ok(CLIENT.includes("'/subscription-reports'"))
    assert.equal(existsSync(new URL('../pages/subscription-reports.tsx', import.meta.url)), true)
  })
})

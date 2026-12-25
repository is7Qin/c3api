// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { Link, Outlet, useLocation } from 'react-router-dom'
import { motion } from 'framer-motion'
import { LayoutDashboard, Boxes, Users, UserCog, FolderOpen, FileText, BarChart3, ScrollText, Ticket, Coins, Settings, KeyRound, Cpu, Menu, Wallet, HandCoins, Network, CreditCard, Receipt, Landmark, Target, Shield, Building2, Package, CalendarClock, Repeat, TrendingUp } from 'lucide-react'
import { useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { userApi } from '@/lib/api/client'
import { userAuth } from '@/lib/auth'
import { setLang, type AppLang, type PlainKey } from '@/lib/i18n'
import { adminNavFor, isSupplierPath, showSupplierNav } from '@/lib/supplier-visibility'
import { isPaymentPath, paymentNavFor } from '@/lib/payment-visibility'
import { isSubscriptionPath, subscriptionNavFor } from '@/lib/subscription-visibility'
import { CUSTOM_PAGES_QUERY_KEY, iconForCustomPage, pagesForConsole } from '@/lib/custom-pages'
import { useFeatures } from '@/lib/use-features'
import type { components } from '@/lib/api/schema'
import { Button } from '@/components/ui/button'
import { ModeToggle } from '@/components/mode-toggle'
import { cn } from '@/lib/utils'
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from '@/components/ui/breadcrumb'
import AppSidebar, { navLabel, type NavItem, type NavGroup } from '@/components/app-sidebar'
import { AccountMenuItems } from '@/components/account-menu-items'
import { InviteBanner } from '@/components/invite-banner'
import { ScrollArea } from '@/components/ui/scroll-area'
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'

// /app 与 /user 共用单一 AppShell：路由切换只换 Outlet 内容，
// 侧边栏/顶栏不重挂（消除闪烁）。导航由 me().Role 决定：
// platform_admin 同时看到管理组（/app）与用户组（/user），普通用户仅用户组。

// 静态菜单表只放内置项（联合的左分支）：显式把 key 收窄成必填，`breadcrumbFor` 才能
// 直接读 `item.key` 而不用在每个拐点处理 `undefined`（自定义项只会在 AppShell 运行时
// 追加，从不进这三张表）。
type StaticNavItem = NavItem & { key: PlainKey }

// 用户中心菜单组（个人中心入口在底部用户卡内，不放导航）
const userNav: readonly StaticNavItem[] = [
  { to: '/user', key: 'user.nav.overview', icon: LayoutDashboard, end: true },
  { to: '/user/keys', key: 'user.nav.keys', icon: KeyRound, end: false },
  // 组织（P5）：成员额度进度条 + owner 组织卡/对账/30d 用量（只在有组织成员资格时有内容，
  // 非成员如实显示空态——不隐藏入口，否则成员无从发现组织额度）。
  { to: '/user/organization', key: 'user.nav.organization', icon: Building2, end: false },
  { to: '/user/models', key: 'user.nav.models', icon: Boxes, end: false },
  { to: '/user/logs', key: 'user.nav.logs', icon: FileText, end: false },
  { to: '/user/stats', key: 'user.nav.stats', icon: BarChart3, end: false },
  // 订阅制（spec subscription-console）：可售套餐 → 我的订阅，紧邻钱包（同属「花钱/权益」
  // 域）。两项在订阅总开关关闭时由 subscriptionNavFor 去掉（路由同时 404）。
  { to: '/user/plans', key: 'user.nav.plans', icon: Package, end: false },
  { to: '/user/subscription', key: 'user.nav.subscription', icon: Repeat, end: false },
  // 钱包（wallet-topup-redeem）：余额 + 充值/兑换 + 两类记录的唯一用户入口。它**不在**
  // PAYMENT_PATHS 里——支付关闭时仍要可达（默认落在兑换），所以不会被 paymentNavFor 过滤。
  { to: '/user/wallet', key: 'user.nav.wallet', icon: CreditCard, end: false },
]

// platform_admin 专属的管理端菜单组（排序 = 功能边界）：
// 概览独立首位 → 代理配置域（模板/账户/规则——上游资源与转发策略）→ 客户域
// （用户/分组——下游消费方，与账户不直接相邻）→ 观测域（日志/统计）→ 商业域
// （兑换码/计费）→ 系统域（设置/运维）。平铺不拆子分组标题。
const adminNav: readonly StaticNavItem[] = [
  { to: '/app/dashboard', key: 'nav.overview', icon: LayoutDashboard },
  { to: '/app/templates', key: 'nav.templates', icon: Boxes },
  { to: '/app/accounts', key: 'nav.accounts', icon: Users },
  // 出口代理池（spec proxy-pool §7）：与账号同域（上游资源的第三维：出口），
  // 紧跟账号而非跟模板——代理是账号级绑定。
  { to: '/app/proxies', key: 'nav.proxies', icon: Network },
  { to: '/app/rules', key: 'nav.rules', icon: ScrollText },
  // 探测规则（spec-probe-rules）：紧邻规则——同为「自动化巡检」域，但语义不同
  // （规则处置故障、探测规则看内容质量）。
  { to: '/app/probe-rules', key: 'nav.probeRules', icon: Target },
  { to: '/app/risk-control', key: 'nav.riskControl', icon: Shield },
  { to: '/app/users', key: 'nav.users', icon: UserCog },
  { to: '/app/groups', key: 'nav.groups', icon: FolderOpen },
  { to: '/app/organizations', key: 'nav.organizations', icon: Building2 },
  { to: '/app/logs', key: 'nav.logs', icon: FileText },
  { to: '/app/stats', key: 'nav.stats', icon: BarChart3 },
  { to: '/app/redemption-codes', key: 'nav.redemptions', icon: Ticket },
  // 订阅制（spec subscription-console）：套餐目录在订阅之上（先有商品、再有订阅行），
  // 两项同属「商业域」且在支付订单之前；订阅总开关关闭时由 subscriptionNavFor 去掉。
  { to: '/app/subscription-plans', key: 'nav.subscriptionPlans', icon: Package },
  { to: '/app/subscriptions', key: 'nav.subscriptions', icon: CalendarClock },
  // 运营报表（spec subscription-reports 切片 F）：订阅域的商业视图——放在订阅行之后、
  // 支付订单之前（同属「卖出了什么/收了多少」域）。开关关闭时与四页一起被
  // `subscriptionNavFor` 去掉（`isSubscriptionPath` 已含该路径）。
  { to: '/app/subscription-reports', key: 'nav.subscriptionReports', icon: TrendingUp },
  // 支付订单运维面（spec 支付网关 §7-3）：紧跟兑换码（同属「钱的入口/出口」域）
  { to: '/app/orders', key: 'nav.orders', icon: Receipt },
  // 支付账户/渠道配置面（spec v2 §5-1b/§10-3）：订单的上游——账户行决定「钱落到哪」。
  // 这两项在支付网关关闭时由 paymentNavFor 去掉。
  { to: '/app/payment-accounts', key: 'nav.paymentAccounts', icon: Landmark },
  { to: '/app/pricing', key: 'nav.pricing', icon: Coins },
  { to: '/app/supplier', key: 'nav.supplierWorkbench', icon: HandCoins },
  { to: '/app/settings', key: 'nav.settings', icon: Settings },
  { to: '/app/ops', key: 'nav.ops', icon: Cpu },
]

// 供应商控制台菜单组（spec 2026-10-09 §6.1）：仅 supplier / platform_admin 可见，
// 且供应商功能已开启（showSupplierNav）。
// 账号管理页复用同一 /app/accounts 组件（作用域参数化），此处只提供入口路径。
const supplierNav: readonly StaticNavItem[] = [
  { to: '/user/supplier', key: 'supplier.nav.console', icon: Wallet, end: true },
  { to: '/user/supplier/accounts', key: 'supplier.nav.accounts', icon: Users, end: false },
  // 供应商面出口代理池（spec §3.6：只能看/写自己名下的条目）
  { to: '/user/supplier/proxies', key: 'supplier.nav.proxies', icon: Network, end: false },
]

const LANGS: { code: AppLang; label: string }[] = [
  { code: 'zh-CN', label: '中' },
  { code: 'en', label: 'EN' },
]

// 面包屑是判别联合（spec 2026-11-16 §7.4）：静态页的页名是 i18n key，自定义内嵌页的
// 页名是用户输入的 label。两者不能混进同一个字段——把 label 当 key 传给 `t()` 会渲染成
// key 本身（甚至空白），而类型系统在这里就能挡住：`pageKey` 与 `pageText` 互斥。
type Breadcrumb =
  | { root: string; section: PlainKey; pageKey: PlainKey } // 静态页：i18n key
  | { root: string; section: PlainKey; pageText: string } // 自定义页：用户 label

// 自定义内嵌页路径（与 App.tsx 的 `custom/:id` 子路由同形）。
const CUSTOM_PAGE_PATH = /^\/(app|user)\/custom\/([^/]+)$/

// 自定义内嵌页的面包屑：命中 `^/(app|user)/custom/([^/]+)$` 且该 id 在**当前控制台
// 可见列表**里才出面包屑（越权 URL 与内容区同样不渲染，§8-S5）。
// 单独成函数是因为既有接线测试钉住了 `breadcrumbFor(pathname, supplier, payment)` 的
// 三参调用形态；pages 是运行期数据，由调用方传进来。
function customPageCrumbFor(
  pathname: string,
  pages: readonly components['schemas']['CustomPage'][],
): Breadcrumb | null {
  const custom = CUSTOM_PAGE_PATH.exec(pathname)
  if (!custom) return null
  const isAdminScope = custom[1] === 'app'
  const page = pagesForConsole(pages, isAdminScope ? 'admin' : 'user').find(p => p.ID === custom[2])
  if (!page) return null
  return {
    root: isAdminScope ? '/app' : '/user',
    section: isAdminScope ? 'user.nav.adminSection' : 'user.nav.userSection',
    pageText: page.Label,
  }
}

// 静态页 → 面包屑两级（分组根 + 当前页）；未知路径返回 null（顶栏不渲染面包屑）。
// 映射直接复用 adminNav/userNav（同一来源，避免漂移）：
// /app/* → 管理台 + 对应页名；/user/* → 用户中心 + 对应页名。
// 供应商功能未确定开启时，供应商路径不渲染面包屑；支付网关同理（闸门在内容区渲染 404）。
function breadcrumbFor(pathname: string, supplier: boolean, payment: boolean): Breadcrumb | null {
  if (!supplier && isSupplierPath(pathname)) return null
  if (!payment && isPaymentPath(pathname)) return null
  if (pathname.startsWith('/app')) {
    if (pathname === '/app') return { root: '/app', section: 'user.nav.adminSection', pageKey: 'nav.overview' }
    const item = adminNav.find((n) => n.to === pathname)
    return item ? { root: '/app', section: 'user.nav.adminSection', pageKey: item.key } : null
  }
  if (pathname.startsWith('/user')) {
    if (pathname === '/user/profile') return { root: '/user', section: 'user.nav.userSection', pageKey: 'user.nav.profile' }
    // 管理 API key 页面已从 userNav 移除（入口改在账户菜单），面包屑需特判保留视觉。
    if (pathname === '/user/management-keys') return { root: '/user', section: 'user.nav.userSection', pageKey: 'user.nav.managementKeys' }
    const supplierItem = supplierNav.find((n) => n.to === pathname)
    if (supplierItem) return { root: '/user', section: 'user.nav.supplierSection', pageKey: supplierItem.key }
    const item = userNav.find((n) => n.to === pathname)
    return item ? { root: '/user', section: 'user.nav.userSection', pageKey: item.key } : null
  }
  return null
}

// me 未加载（undefined）时先按普通用户渲染用户组，避免侧边栏闪动；
// me 返回后 platform_admin 自动补上管理组。401 由 App.tsx 全局 handleAuthError 统一处理。
export default function AppShell() {
  const location = useLocation()
  const { t, i18n } = useTranslation()
  const lang: AppLang = i18n.resolvedLanguage?.startsWith('zh') ? 'zh-CN' : 'en'
  // 全局 qc 共享（与各页面同键缓存）；staleTime 60s 内路由切换不重复请求
  const { data: me } = useQuery({
    queryKey: ['user', 'me'],
    queryFn: () => userApi.me(),
    staleTime: 60_000,
  })
  const isAdmin = me?.Role === 'platform_admin'
  // 功能开关（加载中 / 失败按关闭）：管理组的结算工作台、供应商组与面包屑读 supplier；
  // 管理组的支付订单/支付账户读 payment（用户组的钱包不在支付管理面集合里，故支付关闭
  // 时仍留在菜单中——它是兑换的唯一入口）。
  const { supplier, payment } = useFeatures()
  // 订阅开关走**第二次调用**（同一 query key，react-query 去重，不引入新查询）：既有
  // 接线门钉住了上面那行 `const { supplier, payment } = useFeatures()` 的子串形态。
  const subscription = useFeatures().subscription
  // 内嵌页条目（spec §7.2/§7.3）：与设置页保存后失效的是同一个 key（单点定义在
  // lib/custom-pages.ts），两个控制台共享缓存。
  const { data: pagesData } = useQuery({
    queryKey: CUSTOM_PAGES_QUERY_KEY,
    queryFn: () => userApi.customPages(),
    staleTime: 60_000,
    // 无 token 时（登出竞态）不发请求：§7.2 原文要求，且 401 会触发全局跳登录。
    enabled: Boolean(userAuth.getToken()),
  })
  const pages = pagesData?.Pages ?? []
  // 自定义侧栏项：label 是用户数据（走 `text` 分支，不进 i18n），图标未知时回退 link。
  const customNavFor = (scope: 'admin' | 'user'): NavItem[] =>
    pagesForConsole(pages, scope).map(page => ({
      to: `${scope === 'admin' ? '/app' : '/user'}/custom/${page.ID}`,
      text: page.Label,
      icon: iconForCustomPage(page.Icon),
    }))
  // 菜单组顺序：管理域（仅 admin）→ 供应商域（supplier | admin）→ 用户中心（全员）。
  // 自定义项**必须追加在** paymentNavFor(...) 之后（§7.3）：它们不参与支付/供应商闸门
  // （isPaymentPath/isSupplierPath 只认静态路径集合），插在过滤前会被误判。
  const navs: NavGroup[] = [
    ...(isAdmin ? [{ titleKey: 'user.nav.adminSection' as const, items: [...subscriptionNavFor(paymentNavFor(adminNavFor(adminNav, supplier), payment), subscription), ...customNavFor('admin')] }] : []),
    ...(showSupplierNav(me?.Role, supplier) ? [{ titleKey: 'user.nav.supplierSection' as const, items: supplierNav }] : []),
    { titleKey: 'user.nav.userSection' as const, items: [...subscriptionNavFor(paymentNavFor(userNav, payment), subscription), ...customNavFor('user')] },
  ]
  // 顶栏面包屑（两级）：自定义页优先（静态表里没有这些路径），其余回落到静态映射；
  // 未知路径返回 null 不渲染。
  // 面包屑：自定义页优先 → **订阅路径域守卫**（照 breadcrumbFor 里 payment/supplier 的
  // 先例，但留在调用点以保持 `breadcrumbFor(pathname, supplier, payment)` 三参形态）→
  // 静态映射。守卫只在订阅路径域内生效，不得写成全局 `subscription ? … : null`
  // （那会在开关未解析期与关闭期丢光所有页面的面包屑）。
  const crumb =
    customPageCrumbFor(location.pathname, pages) ??
    ((!subscription && isSubscriptionPath(location.pathname)) ? null : breadcrumbFor(location.pathname, supplier, payment))
  return (
    <div data-od-id="app-shell" className="relative z-10 flex h-screen overflow-hidden bg-transparent text-[#1d1d1f] dark:text-[#f5f5f7]">
      {/* h-screen 锁定视口高度：侧边栏 nav 与 main 各自 ScrollArea 独立滚动（自绘
          滚动条，深色模式统一观感）；底部用户卡固定左下角 */}
      <AppSidebar navs={navs} userEmail={me?.Email} />
      {/* 主内容滚动区：自定义滚动条（scroll-area 自绘 thumb，深色模式统一观感）——
          header sticky 依赖滚动容器在其内部 */}
      <main data-od-id="app-shell-main" className="flex min-w-0 flex-1 flex-col">
        <ScrollArea className="flex-1">
          <header
            data-od-id="app-shell-header"
            className="sticky top-3 z-10 mx-3 flex h-14 shrink-0 items-center gap-3 rounded-[20px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] px-4 shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:border-[rgba(148,180,220,0.32)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] lg:mx-5 lg:px-5"
          >
            {crumb && (
              <Breadcrumb data-od-id="app-shell-breadcrumb" className="min-w-0 flex-1">
                <BreadcrumbList>
                  <BreadcrumbItem className="hidden md:block">
                    <Link to={crumb.root} className="text-sm text-muted-foreground transition-colors hover:text-foreground">
                      {t(crumb.section)}
                    </Link>
                  </BreadcrumbItem>
                  <BreadcrumbSeparator className="hidden md:block" />
                  <BreadcrumbItem>
                    {/* 判别联合的分支必须在这里同步：`pageText` 是用户 label，**不能**进 t()。 */}
                    <BreadcrumbPage className="font-semibold text-foreground">
                      {'pageKey' in crumb ? t(crumb.pageKey) : crumb.pageText}
                    </BreadcrumbPage>
                  </BreadcrumbItem>
                </BreadcrumbList>
              </Breadcrumb>
            )}
            <div className="flex shrink-0 items-center justify-end gap-2 lg:gap-3">
              <DropdownMenu>
                <DropdownMenuTrigger
                  render={<Button data-od-id="app-shell-mobile-navigation" variant="ghost" size="icon" className="rounded-[10px] md:hidden" />}
                >
                  <Menu />
                  <span className="sr-only">{t('common.appTitle')}</span>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-60 rounded-[14px] border-[rgba(19,45,83,0.18)] bg-[color:var(--glass-card-light)] p-2 shadow-lg backdrop-blur-xl dark:border-[rgba(148,180,220,0.32)] dark:bg-[color:var(--glass-card-dark)] dark:backdrop-blur-[var(--glass-blur)]">
                  {navs.map((group, groupIndex) => (
                    <DropdownMenuGroup key={group.titleKey ?? group.items[0]?.to}>
                      {groupIndex > 0 && <DropdownMenuSeparator />}
                      {group.titleKey && <DropdownMenuLabel className="px-2 py-1.5 text-[11px] font-semibold tracking-wide text-[#6e6e73] dark:text-[#b8b8c0]">{t(group.titleKey)}</DropdownMenuLabel>}
                      {group.items.map(item => {
                        // 移动端下拉与桌面侧栏渲染同一份 navs（§9-U8），标签同样走 navLabel。
                        const { to, icon: Icon } = item
                        return (
                          <DropdownMenuItem key={to} render={<Link to={to} />} className="min-h-10 rounded-[9px] text-[#1d1d1f] focus:bg-[#e8e8ed] focus:text-[#1d1d1f] dark:text-[#f5f5f7] dark:focus:bg-white/12 dark:focus:text-white">
                            <Icon className="size-4" />
                            {navLabel(item, t)}
                          </DropdownMenuItem>
                        )
                      })}
                    </DropdownMenuGroup>
                  ))}
                  {/* 账户条目（个人中心 / 管理 API key / 登出）——移动端（< md）亦可达。 */}
                  <DropdownMenuSeparator />
                  <AccountMenuItems />
                </DropdownMenuContent>
              </DropdownMenu>
              <span className="hidden max-w-48 truncate text-sm text-muted-foreground xl:block">{me?.Email ?? ''}</span>
              <ModeToggle />
              <div data-od-id="app-shell-language" className="inline-flex items-center gap-0.5 rounded-[10px] border border-[rgba(19,45,83,0.18)] bg-white/55 p-0.5 dark:border-white/15 dark:bg-white/5">
                {LANGS.map(({ code, label }) => (
                  <Button
                    key={code}
                    size="sm"
                    variant="ghost"
                    className={cn('h-8 min-w-9 rounded-[8px] px-2 text-xs', lang === code && 'bg-[#e8e8ed] text-[#1d1d1f] shadow-sm dark:bg-white/12 dark:text-white dark:shadow-none')}
                    onClick={() => setLang(code)}
                  >
                    {label}
                  </Button>
                ))}
              </div>
            </div>
          </header>
          {/* 邀请提示条（spec org-member-selfservice S4/U2）：顶部胶囊下方**一条**（组件内部
              只在 /user 面 + 已登录 + 有可操作 pending 时渲染，否则返回 null 不占位）。 */}
          <InviteBanner />
          <div data-od-id="app-shell-content" className="@container/main flex flex-col bg-transparent px-3 pb-6 pt-7 lg:px-5 lg:pb-8 lg:pt-9">
            <div className="flex w-full flex-col gap-4 md:gap-6">
              <motion.div key={location.pathname} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.2 }}>
                <Outlet />
              </motion.div>
            </div>
          </div>
        </ScrollArea>
      </main>
    </div>
  )
}

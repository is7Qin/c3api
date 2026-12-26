// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { MutationCache, QueryCache, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createBrowserRouter, Navigate } from 'react-router-dom'
import { ApiUnauthorized, adminApi, supplierApi } from '@/lib/api/client'
import { ApiScopeProvider } from '@/lib/api/scope'
import { ThemeProvider } from '@/components/theme-provider'
import { userAuth } from '@/lib/auth'
import { useFeatures } from '@/lib/use-features'
import { Toaster } from '@/components/ui/toast'
import { FluidCanvas } from '@/components/fluid-canvas'
import Home from '@/pages/home'
import AppShell from '@/components/app-shell'
import UserLogin from '@/pages/user/login'
import UserRegister from '@/pages/user/register'
import ForgotPassword from '@/pages/user/forgot-password'
import UserOverview from '@/pages/user/overview'
import UserKeys from '@/pages/user/keys'
import UserModels from '@/pages/user/models'
import UserManagementKeys from '@/pages/user/management-keys'
import UserLogs from '@/pages/user/logs'
import UserStats from '@/pages/user/stats'
import UserWallet from '@/pages/user/wallet'
import UserProfile from '@/pages/user/profile'
import UserOrganization from '@/pages/user/organization'
import Forbidden from '@/pages/forbidden'
import NotFound from '@/pages/not-found'
import Dashboard from '@/pages/dashboard'
import Templates from '@/pages/templates'
import Accounts from '@/pages/accounts'
import Users from '@/pages/users'
import Groups from '@/pages/groups'
import Organizations from '@/pages/organizations'
import Logs from '@/pages/logs'
import Stats from '@/pages/stats'
import Rules from '@/pages/rules'
import ProbeRules from '@/pages/probe-rules'
import RiskControl from '@/pages/risk-control'
import RedemptionCodes from '@/pages/redemption-codes'
import Orders from '@/pages/orders'
import PaymentAccounts from '@/pages/payment-accounts'
import PricingPage from '@/pages/pricing'
import SettingsPage from '@/pages/settings'
// 内嵌页路由页（spec 2026-11-16 §7-9）：/app 与 /user 共用同一组件，scope 区分控制台。
import CustomPage from '@/pages/custom-page'
import Ops from '@/pages/ops'
import SupplierConsole from '@/pages/supplier/console'
import SupplierProxies from '@/pages/supplier/proxies'
import Proxies from '@/pages/proxies'
import SupplierAdmin from '@/pages/supplier-admin'
// 订阅制四页（spec subscription-console D3）：管理面两页 + 用户面两页，同一开关闸门内。
// 切片 F（spec subscription-reports）追加管理面第三页：运营报表（同一闸门、同一
// RequireAdmin 支；端点本身不因开关关闭而 404，只隐藏入口）。
import SubscriptionPlans from '@/pages/subscription-plans'
import Subscriptions from '@/pages/subscriptions'
import SubscriptionReports from '@/pages/subscription-reports'
import UserPlans from '@/pages/user/plans'
import UserSubscriptionPage from '@/pages/user/subscription'

// 唯一登录态 userAuth：管理端 api 与用户端 userApi 同源取 token，
// platform_admin 的 JWT 同样通过 /admin 后端鉴权（middleware 已支持）。
// api = 管理端实例（/api/admin），实例定义下沉到 client.ts（adminApi），
// 以便供应商面（supplierApi）与作用域上下文共享同一批方法而不产生循环依赖。
export const api = adminApi

const router = createBrowserRouter([
  { path: '/', element: <Home /> },
  // 游客页（仅未登录可达）：已登录（token 存在）时直接回应用落地页 /user，
  // 与登录成功后的统一落地页一致，避免已登录用户停在表单上重复登录。
  {
    element: <GuestOnly />,
    children: [
      { path: '/user/login', element: <UserLogin /> },
      { path: '/user/register', element: <UserRegister /> },
      { path: '/user/forgot-password', element: <ForgotPassword /> },
    ],
  },
  // /app 与 /user 共用单一 AppShell：路由切换只换 Outlet，侧边栏/顶栏不重挂
  {
    path: '/',
    element: <AppShell />,
    children: [
      {
        path: 'app',
        element: <RequireAdmin />,
        children: [
          { index: true, element: <Navigate to="/app/dashboard" replace /> },
          { path: 'dashboard', element: <Dashboard /> },
          { path: 'templates', element: <Templates /> },
          { path: 'accounts', element: <Accounts /> },
          { path: 'proxies', element: <Proxies /> },
          { path: 'users', element: <Users /> },
          { path: 'groups', element: <Groups /> },
          // 组织政策轴（spec 2026-12-12-org-shared-balance P1）：组织身份/成员/
          // 组织级分组授予；付款与额度（P2-P4）不在本页。
          { path: 'organizations', element: <Organizations /> },
          { path: 'logs', element: <Logs /> },
          { path: 'stats', element: <Stats /> },
          { path: 'rules', element: <Rules /> },
          // 探测规则（spec-probe-rules）：观测面——不影响路由/调度，故与「规则」并列
          // 而非并入：两者语义无关（一条是故障处置，一条是内容质量）。
          { path: 'probe-rules', element: <ProbeRules /> },
          { path: 'risk-control', element: <RiskControl /> },
          { path: 'redemption-codes', element: <RedemptionCodes /> },
          { path: 'pricing', element: <PricingPage /> },
          { path: 'settings', element: <SettingsPage /> },
          // 管理台内嵌页（spec 2026-11-16 §7-9）：条目按 :id 查当前控制台可见列表。
          { path: 'custom/:id', element: <CustomPage scope="admin" /> },
          { path: 'ops', element: <Ops /> },
        ],
      },
      // 管理面结算工作台：不在 app 支内，先过供应商开关闸门（关闭 = 404，与角色无关），
      // 开启后再过 RequireAdmin（非 admin 仍是 403）。路径更具体，优先于 app 支匹配。
      {
        path: 'app/supplier',
        element: <SupplierFeatureGate />,
        children: [
          { element: <RequireAdmin />, children: [
            { index: true, element: <SupplierAdmin /> },
          ] },
        ],
      },
      // 支付管理面两张页面：不在 app 支内，先过支付开关闸门（关闭 = 404，与角色无关），
      // 开启后再过 RequireAdmin（非 admin 仍是 403）。
      // 用户面钱包**不在**闸门内（wallet-topup-redeem）：支付关闭时它仍必须可达且默认落在
      // 兑换，充值区块由页面自己读同一个开关；这也让 PAYMENT_PATHS 只描述管理面。
      {
        element: <PaymentFeatureGate />,
        children: [
          { element: <RequireAdmin />, children: [
            // 支付订单运维面（spec 支付网关 §7-3/§9）：全量订单 + sync/close/resolve。
            { path: 'app/orders', element: <Orders /> },
            // 支付账户/渠道配置面（spec v2 §11）：key/协议/优先级/启停/渠道子表/config_error。
            { path: 'app/payment-accounts', element: <PaymentAccounts /> },
          ] },
        ],
      },
      // 订阅制控制台四页（spec subscription-console §4.1）：先过订阅开关闸门（关闭 = 404，
      // 与角色无关），管理面两页再过 RequireAdmin（非 admin 仍是 403），用户面两页**不**过
      // 角色门控（普通用户就是订阅的买方）。路径更具体，优先于 app/user 支匹配。
      {
        element: <SubscriptionFeatureGate />,
        children: [
          { element: <RequireAdmin />, children: [
            // 套餐目录（管理面）：CRUD + 上下架 + D6 续费定价确认。
            { path: 'app/subscription-plans', element: <SubscriptionPlans /> },
            // 订阅运维面（管理面）：列表/详情/开通/补发/改条款/改本期/终止/升级。
            { path: 'app/subscriptions', element: <Subscriptions /> },
            // 运营报表（管理面，切片 F）：现金流/MRR/套餐分布/授信使用率/收口/活跃终止。
            // **在既有 RequireAdmin 块内**（不新增角色门控实例）。
            { path: 'app/subscription-reports', element: <SubscriptionReports /> },
          ] },
          // 用户面：可售套餐（下单）与我的订阅。**没有升级入口**——`/change` 只在
          // /api/admin 前缀下，普通用户 403（设计 §13 用户面只有 4 op）。
          { path: 'user/plans', element: <UserPlans /> },
          { path: 'user/subscription', element: <UserSubscriptionPage /> },
        ],
      },
      {
        path: 'user',
        children: [
          { index: true, element: <UserOverview /> },
          { path: 'profile', element: <UserProfile /> },
          // 组织（P5 展示收敛）：成员看自己的额度进度条；owner 额外看组织卡/对账/30d 用量。
          { path: 'organization', element: <UserOrganization /> },
          { path: 'keys', element: <UserKeys /> },
          { path: 'models', element: <UserModels /> },
          { path: 'management-keys', element: <UserManagementKeys /> },
          { path: 'logs', element: <UserLogs /> },
          { path: 'stats', element: <UserStats /> },
          // 钱包（wallet-topup-redeem）：余额 + 充值/兑换 + 两类记录的唯一入口。
          // 不在 PaymentFeatureGate 内——支付关闭时仍可达，页面自身按开关只隐藏充值区块。
          { path: 'wallet', element: <UserWallet /> },
          // 用户台内嵌页（spec 2026-11-16 §7-9）：与 /app/custom/:id 同一组件，scope 不同。
          { path: 'custom/:id', element: <CustomPage scope="user" /> },
          // 兼容路由：旧兑换页已并入钱包，书签/外链在此立即重定向到兑换 Tab（不渲染旧页）。
          { path: 'redemptions', element: <Navigate to="/user/wallet?tab=redeem" replace /> },
          // 供应商控制台（spec 2026-10-09 §6.1）：先过供应商开关闸门（关闭 = 404），
          // 再过门控 RequireSupplier（supplier | platform_admin）。
          {
            path: 'supplier',
            element: <SupplierFeatureGate />,
            children: [
              { element: <RequireSupplier />, children: [
                // 整个供应商域注入 supplierApi（base /api/user/supplier）作用域。
                { element: <SupplierScope />, children: [
                  { index: true, element: <SupplierConsole /> },
                  // 账号管理页**复用同一 Accounts 组件**（作用域由 Provider 单一对象决定，
                  // 不再传 scope prop）。
                  { path: 'accounts', element: <Accounts /> },
                  // 供应商面出口代理池（spec proxy-pool §7）：同一个代理页组件，作用域由
                  // SupplierScope 注入（base /api/user/supplier ⇒ /api/user/supplier/proxies）。
                  { path: 'proxies', element: <SupplierProxies /> },
                ] },
              ] },
            ],
          },
        ],
      },
    ],
  },
  // 无匹配路径兜底：必须置于最后，避免吞掉 /user 与 /app 子路由
  { path: '*', element: <NotFound /> },
])

// 供应商功能闸门（管理面结算工作台与供应商控制台共用，位于角色门控之外）。
// 四个分支按序判定，顺序是契约：未登录跳登录页（与其余受保护路由一致）→ 开关尚无
// 结论时渲染空（不闪 404）→ 已确定关闭或请求失败渲染 404（任何角色都一样，不暴露
// 「有这个页但你无权」）→ 开启则交给内层角色门控。404 渲染在 AppShell 内，与 403 同容器。
function SupplierFeatureGate() {
  const { supplier, resolved } = useFeatures()
  if (!userAuth.getToken()) return <Navigate to="/user/login" replace />
  if (!resolved) return null
  if (!supplier) return <NotFound />
  return <Outlet />
}

// 支付网关闸门（管理面支付订单/支付账户与用户面钱包共用，位于角色门控之外）。
// 开关是运行时设置 payment.enabled；分支顺序与 SupplierFeatureGate 相同且同为契约：
// 未登录跳登录页 → 开关尚无结论时渲染空（不闪 404）→ 已确定关闭或请求失败渲染
// 404（任何角色都一样）→ 开启则交给内层（管理面两页再过 RequireAdmin）。
function PaymentFeatureGate() {
  const { payment, resolved } = useFeatures()
  if (!userAuth.getToken()) return <Navigate to="/user/login" replace />
  if (!resolved) return null
  if (!payment) return <NotFound />
  return <Outlet />
}

// 订阅制闸门（管理面订阅套餐/订阅两页 + 用户面套餐/我的订阅两页共用，位于角色门控之外）。
// 开关是运行时设置 subscription.enabled；分支顺序与 Supplier/PaymentFeatureGate 相同且
// 同为契约：未登录跳登录页 → 开关尚无结论时渲染空（不闪 404）→ 已确定关闭或请求失败
// 渲染 404（任何角色都一样，不暴露「有这个页但你无权」）→ 开启则交给内层（管理面两页
// 再过 RequireAdmin；用户面两页不过角色门控）。
function SubscriptionFeatureGate() {
  const { subscription, resolved } = useFeatures()
  if (!userAuth.getToken()) return <Navigate to="/user/login" replace />
  if (!resolved) return null
  if (!subscription) return <NotFound />
  return <Outlet />
}

// 游客页守卫：已登录（token 存在）时登录/注册/找回密码页直接回到应用落地页，
// 与登录成功后的统一落地页一致（/user），避免已登录用户停在表单上重复登录。
function GuestOnly() {
  if (userAuth.getToken()) return <Navigate to="/user" replace />
  return <Outlet />
}

// 管理端路由守卫：未登录一律跳登录页；已登录但角色不足渲染 403 界面。
// 安全默认：token 存在但 role 缺失（旧会话残留、localStorage 被手动清理）一律视为无权限。
// 后端鉴权仍在（非 platform_admin JWT → 401 → handleAuthError 清 token 跳 /user/login），此守卫只是前端第一层拦截。
function RequireAdmin() {
  if (!userAuth.getToken()) return <Navigate to="/user/login" replace />
  if (userAuth.getRole() !== 'platform_admin') return <Forbidden />
  return <Outlet />
}

// 供应商面门控（spec 2026-10-09 §2.6 可达集 = {supplier, platform_admin}）：
// 后端 RequireRole 仍兜底（非可达角色 → 401/403），此处仅前端第一层拦截。
// platform_admin 亦可进入（查看/管理自己名下账号与收益；非供应商管理员看到空态，无害）。
function RequireSupplier() {
  if (!userAuth.getToken()) return <Navigate to="/user/login" replace />
  const role = userAuth.getRole()
  if (role !== 'supplier' && role !== 'platform_admin') return <Forbidden />
  return <Outlet />
}

// 供应商作用域注入：整个供应商域（控制台 + 账号页）的作用域对象为
// { kind: 'supplier', api: supplierApi }（base /api/user/supplier）。账号页管理面/
// supplier 复用同一组件，kind 与客户端同取自**一个对象**。
function SupplierScope() {
  return (
    <ApiScopeProvider value={{ kind: 'supplier', api: supplierApi }}>
      <Outlet />
    </ApiScopeProvider>
  )
}

// 401 全局拦截：任何 query/mutation 收到
// ApiUnauthorized（client.ts 对 401 响应的归一化）→ 清 token + 跳 /user/login。
// 页面无需各自 onError 兜底；QueryCache/MutationCache 的 onError 在 React Query
// v5 中对所有活跃观测者/变更统一触发（queries.retry: 0 保证每个请求只报一次）。
const handleAuthError = (err: unknown) => {
  if (err instanceof ApiUnauthorized) {
    userAuth.clear()
    router.navigate('/user/login')
  }
}

const qc = new QueryClient({
  queryCache: new QueryCache({ onError: handleAuthError }),
  mutationCache: new MutationCache({ onError: handleAuthError }),
  defaultOptions: {
    queries: { retry: 0, refetchOnWindowFocus: false },
    mutations: { retry: 0 },
  },
})

export default function App() {
  return (
    <ThemeProvider defaultTheme="system" storageKey="vite-ui-theme">
      <div data-glass-ambient aria-hidden="true">
        <FluidCanvas />
      </div>
      <QueryClientProvider client={qc}>
        <RouterProvider router={router} />
      </QueryClientProvider>
      <Toaster />
    </ThemeProvider>
  )
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅制路径集合——菜单与面包屑的唯一来源。
// 开关取自 useFeatures()（GET /api/user/features 的 `subscription`，即运行时设置
// subscription.enabled）；调用方传入的 subscriptionEnabled 已是 fail-closed 结论
// （加载中 / 请求失败 = false），本文件不再区分三态。开启时结果与开关引入前逐项一致
// （同引用）。
//
// 语义边界：本集合只描述**控制台订阅面**的四条路由（管理两页 + 用户两页）。
// 用户面 `/user/wallet` 的充值/兑换**不属于**订阅面（支付与订阅是两个独立开关）；
// 管理面订阅端点不受 subscription.enabled 约束，但入口仍然只在开关开启时可见
// （与管理面支付页同款：运营保留能力不等于无条件暴露入口）。
//
// 纯函数（无 React、无请求）：node --test 直接跑，见 subscription-visibility.test.ts。

// 四条路由（管理面两页 + 用户面两页），与 App.tsx 的路由字面量、菜单项共用同一组值。
//
// ⚠ 这个数组是 D3（spec subscription-console）的**冻结契约**：`subscription-visibility.test.ts`
// 逐项断言「恰四页」。切片 F 的运营报表页**不并进来**（见下一段），否则那个用例会红。
export const SUBSCRIPTION_PATHS = [
  '/app/subscription-plans',
  '/app/subscriptions',
  '/user/plans',
  '/user/subscription',
] as const

// 切片 F 追加的**订阅面管理页**（运营报表，spec subscription-reports §4.5）。
//
// 它和上面四条路由在**同一个订阅开关闸门内**（路由挂进 `SubscriptionFeatureGate` 的
// `RequireAdmin` 支，开关关闭 ⇒ 404；菜单项同样由 `subscriptionNavFor` 去掉），
// 所以它必须参与 `isSubscriptionPath` 的路径域判定——但它不是 D3 的「四页」，
// 因此单独成表（不动冻结数组）。
export const SUBSCRIPTION_REPORT_PATHS = ['/app/subscription-reports'] as const

// 订阅面路径（D3 四页 ∪ 切片 F 的报表页）：按段匹配，
// `/app/subscriptions-x`、`/user/plans2` 这类前缀相同的路径不算。
export function isSubscriptionPath(pathname: string): boolean {
  return [...SUBSCRIPTION_PATHS, ...SUBSCRIPTION_REPORT_PATHS].some(
    (p) => pathname === p || pathname.startsWith(`${p}/`),
  )
}

// 菜单（管理组与用户组共用）：关闭时去掉订阅面四页，其余保序；开启时原样返回同一数组。
export function subscriptionNavFor<T extends { to: string }>(
  items: readonly T[],
  subscriptionEnabled: boolean,
): readonly T[] {
  if (subscriptionEnabled) return items
  return items.filter((n) => !isSubscriptionPath(n.to))
}

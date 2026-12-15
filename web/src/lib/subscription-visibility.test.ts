// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅制开关（运行时设置 subscription.enabled）的前端判定（spec subscription-console W1）。
// 纯函数两态精确断言：路径集合恰为四页、开/关两态逐项相等、开启态引用不变。
// 接线形状（App.tsx 闸门 / app-shell 过滤与面包屑 / 设置页失效）在
// subscription-pages.test.ts——那里是本切片 4 页的源码形状门。
// 运行：`node --test`。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { SUBSCRIPTION_PATHS, isSubscriptionPath, subscriptionNavFor } from './subscription-visibility.ts'

describe('isSubscriptionPath', () => {
  it('订阅面四页为真（管理两页 + 用户两页）', () => {
    assert.equal(isSubscriptionPath('/app/subscription-plans'), true)
    assert.equal(isSubscriptionPath('/app/subscriptions'), true)
    assert.equal(isSubscriptionPath('/user/plans'), true)
    assert.equal(isSubscriptionPath('/user/subscription'), true)
  })

  it('段前缀（子路径）仍为真', () => {
    assert.equal(isSubscriptionPath('/app/subscription-plans/12'), true)
    assert.equal(isSubscriptionPath('/app/subscriptions/9'), true)
    assert.equal(isSubscriptionPath('/user/subscription/cycles'), true)
  })

  it('前缀相同但不是同一段的路径为假', () => {
    assert.equal(isSubscriptionPath('/app/subscription-plansx'), false)
    assert.equal(isSubscriptionPath('/app/subscriptions-x'), false)
    assert.equal(isSubscriptionPath('/user/plans2'), false)
    assert.equal(isSubscriptionPath('/user/subscription-history'), false)
    // `/user/subscriptions` 不是本切片的用户面路径（单数才是「我的订阅」）
    assert.equal(isSubscriptionPath('/user/subscriptions'), false)
  })

  it('两台根路径、钱包与支付/其它页面为假', () => {
    assert.equal(isSubscriptionPath('/app'), false)
    assert.equal(isSubscriptionPath('/user'), false)
    // 用户面钱包（余额/充值/兑换）与订阅是两个独立开关：钱包不是订阅路径。
    assert.equal(isSubscriptionPath('/user/wallet'), false)
    assert.equal(isSubscriptionPath('/app/orders'), false)
    assert.equal(isSubscriptionPath('/app/settings'), false)
    assert.equal(isSubscriptionPath('/app/redemption-codes'), false)
  })

  it('路径集合与 spec 一致：恰四页，无多余项', () => {
    assert.deepEqual(
      [...SUBSCRIPTION_PATHS],
      ['/app/subscription-plans', '/app/subscriptions', '/user/plans', '/user/subscription'],
    )
    assert.equal(SUBSCRIPTION_PATHS.length, 4)
  })
})

describe('subscriptionNavFor', () => {
  // 管理组与用户组各取两项：关闭时两组里的订阅项都必须消失，其余保序。
  const nav = [
    { to: '/app/dashboard', key: 'a' },
    { to: '/app/subscription-plans', key: 'b' },
    { to: '/app/subscriptions', key: 'c' },
    { to: '/app/settings', key: 'd' },
    { to: '/user/plans', key: 'e' },
    { to: '/user/subscription', key: 'f' },
    { to: '/user/wallet', key: 'g' },
  ] as const

  it('开启 ⇒ 原样返回同一引用（不复制、不改序）', () => {
    assert.equal(subscriptionNavFor(nav, true), nav)
  })

  it('关闭 ⇒ 只去掉订阅面四页，其余保序，且不改入参', () => {
    assert.deepEqual(subscriptionNavFor(nav, false), [
      { to: '/app/dashboard', key: 'a' },
      { to: '/app/settings', key: 'd' },
      { to: '/user/wallet', key: 'g' },
    ])
    assert.equal(nav.length, 7, '入参不得被就地修改')
  })

  it('管理组与用户组可各自独立过滤（调用方嵌套在最外层）', () => {
    assert.deepEqual(
      subscriptionNavFor([{ to: '/app/subscriptions' }], false),
      [],
    )
    assert.deepEqual(
      subscriptionNavFor([{ to: '/user/plans' }, { to: '/user/wallet' }], false),
      [{ to: '/user/wallet' }],
    )
  })

  it('过滤后不含任何订阅路径（开关关闭 = 入口全隐藏）', () => {
    for (const item of subscriptionNavFor(nav, false)) {
      assert.equal(isSubscriptionPath(item.to), false, `残留订阅入口 ${item.to}`)
    }
  })
})

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅制纯判据（spec subscription-console W2/W4/W6）。本文件只看**值**：
//   - 周期文案是 `(kind, count)` 二维，不写死「月」；名义天数与后端 `domain.NominalDayCount`
//     同口径（months → count × 30，名义值只用于比较贵贱）。
//   - D6 确认框的三态（新建 / false→true 弹；true→true / true→false 不弹）。
//   - D3 两串**带 detail 尾巴的真实线缆文本**必须被识别（只匹配裸哨兵会让真实错误
//     静默落回通用提示）；409 与非业务文案一律 null。
//   - 金额输入：空/空白等价于「未填」而不是 0；负/超上界/非有限一律拒绝。
// 运行：`node --test`。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  DOWNGRADE_SENTINEL,
  INSUFFICIENT_SENTINEL,
  MAX_GRACE_DAYS,
  MAX_USD_INPUT,
  SUBSCRIPTION_STATUSES,
  USER_SUBSCRIPTION_MAX_PAGE_SIZE,
  USER_SUBSCRIPTION_PAGE_SIZES,
  canSelectPlan,
  canUpgrade,
  checkoutErrorKey,
  downgradeHintFor,
  errorStatus,
  fetchPlanChoices,
  isSubscriptionActiveStatus,
  nominalDays,
  parseUSDInput,
  periodCountMax,
  periodLabel,
  planInputFromRow,
  shouldConfirmRenewPrice,
  statusTone,
  subscriptionErrorKey,
  termsOfPlan,
  termsOfSubscription,
  userSubscriptionListParams,
  type PlanTerms,
} from './subscription.ts'

describe('periodLabel', () => {
  it('days / months 各自映射到字面量 key，count 原样透传', () => {
    assert.deepEqual(periodLabel('days', 30), { key: 'subscriptions.period.days', count: 30 })
    assert.deepEqual(periodLabel('months', 1), { key: 'subscriptions.period.months', count: 1 })
    assert.deepEqual(periodLabel('months', 12), { key: 'subscriptions.period.months', count: 12 })
  })
})

describe('nominalDays（与后端 domain.NominalDayCount 同口径）', () => {
  it('days ⇒ count；months ⇒ count × 30（名义天数，不是日历天数）', () => {
    assert.equal(nominalDays('days', 1), 1)
    assert.equal(nominalDays('days', 30), 30)
    assert.equal(nominalDays('days', 365), 365)
    assert.equal(nominalDays('months', 1), 30)
    assert.equal(nominalDays('months', 12), 360)
    assert.equal(nominalDays('months', 36), 1080)
  })

  it('非法周期（0 / 负 / 非有限）⇒ 0（调用方必须据此禁用，不得当成免费）', () => {
    assert.equal(nominalDays('days', 0), 0)
    assert.equal(nominalDays('months', 0), 0)
    assert.equal(nominalDays('days', -5), 0)
    assert.equal(nominalDays('months', -1), 0)
    assert.equal(nominalDays('days', Number.NaN), 0)
    assert.equal(nominalDays('months', Number.POSITIVE_INFINITY), 0)
  })
})

describe('shouldConfirmRenewPrice（D6）', () => {
  it('新建 / false→true / null→true ⇒ 弹确认', () => {
    assert.equal(shouldConfirmRenewPrice(undefined, true), true)
    assert.equal(shouldConfirmRenewPrice(null, true), true)
    assert.equal(shouldConfirmRenewPrice(false, true), true)
  })

  it('true→true（无变化）与 true→false（收紧）⇒ 不弹', () => {
    assert.equal(shouldConfirmRenewPrice(true, true), false)
    assert.equal(shouldConfirmRenewPrice(true, false), false)
  })

  it('关闭方向从不弹（含新建下架套餐）', () => {
    assert.equal(shouldConfirmRenewPrice(undefined, false), false)
    assert.equal(shouldConfirmRenewPrice(false, false), false)
    assert.equal(shouldConfirmRenewPrice(null, false), false)
  })
})

describe('canUpgrade（交叉相乘、订阅快照为 current）', () => {
  const terms = (priceUsd: number, periodKind: 'days' | 'months', periodCount: number): PlanTerms => ({
    priceUsd,
    periodKind,
    periodCount,
  })

  it('目标日价严格更高 ⇒ 升级', () => {
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(11, 'days', 30)), true)
    // $20/月（≈0.667/天）> $10/月
    assert.equal(canUpgrade(terms(10, 'months', 1), terms(20, 'months', 1)), true)
  })

  it('目标日价更低 ⇒ 降级（禁止）', () => {
    assert.equal(canUpgrade(terms(20, 'days', 30), terms(10, 'days', 30)), false)
    assert.equal(canUpgrade(terms(30, 'months', 1), terms(25, 'months', 2)), false)
  })

  it('日价相等 ⇒ 不算升级（服务端「相等即降级」）', () => {
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(20, 'days', 60)), false)
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(10, 'months', 1)), false)
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(120, 'days', 360)), false)
  })

  it('跨 kind 的交叉相乘（不能直接比 price，也不能比 count）', () => {
    // $30/月 vs $35/30天：30/30=1.0  vs 35/30≈1.167 ⇒ 升级
    assert.equal(canUpgrade(terms(30, 'months', 1), terms(35, 'days', 30)), true)
    // $35/30天 vs $30/月：反向 ⇒ 降级
    assert.equal(canUpgrade(terms(35, 'days', 30), terms(30, 'months', 1)), false)
    // 比的永远是每单位时间，不是总价：$25/月（≈0.833/天）vs $300/365天（≈0.822/天）
    // ⇒ 目标日价更低 = 降级；换成 $320/365天（≈0.877/天）才是升级。
    assert.equal(canUpgrade(terms(25, 'months', 1), terms(300, 'days', 365)), false)
    assert.equal(canUpgrade(terms(25, 'months', 1), terms(320, 'days', 365)), true)
  })

  it('非法输入一律 false（禁用入口，权威判据在服务端）', () => {
    assert.equal(canUpgrade(terms(10, 'days', 0), terms(20, 'days', 30)), false)
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(20, 'months', 0)), false)
    assert.equal(canUpgrade(terms(Number.NaN, 'days', 30), terms(20, 'days', 30)), false)
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(Number.POSITIVE_INFINITY, 'days', 30)), false)
    assert.equal(canUpgrade(terms(-1, 'days', 30), terms(20, 'days', 30)), false)
    assert.equal(canUpgrade(terms(10, 'days', 30), terms(-1, 'days', 30)), false)
  })

  it('0 元套餐之间不构成升级（0 > 0 为假）', () => {
    assert.equal(canUpgrade(terms(0, 'days', 30), terms(0, 'days', 30)), false)
    assert.equal(canUpgrade(terms(0, 'days', 30), terms(0.01, 'days', 30)), true)
  })
})

describe('termsOfSubscription / termsOfPlan', () => {
  it('订阅行用成交锁定价，套餐行用现值——两处投影字段名不同、语义同构', () => {
    assert.deepEqual(
      termsOfSubscription({ price_usd: 12.5, period_kind: 'months', period_count: 3 }),
      { priceUsd: 12.5, periodKind: 'months', periodCount: 3 },
    )
    assert.deepEqual(
      termsOfPlan({ price_usd: 99, period_kind: 'days', period_count: 7 }),
      { priceUsd: 99, periodKind: 'days', periodCount: 7 },
    )
  })
})

describe('编辑期间刷新订阅详情', () => {
  it('历史纠偏后订阅换引用不等于条款变化；只比较目标和七个全量替换字段', async () => {
    const { subscriptionTermsForm, sameSubscriptionTerms } = await import('./subscription.ts')
    const original = { id: 7, period_kind: 'months' as const, period_count: 1, price_usd: 5, allowance_usd: 60,
      group_id: null, concurrency_floor: 1, grace_days: 0, auto_renew: false }
    const draft = subscriptionTermsForm(original)
    assert.deepEqual(draft, { period_kind: 'months', period_count: '1', price_usd: '5', allowance_usd: '60',
      group_id: '', concurrency_floor: '1', grace_days: '0' })
    draft.price_usd = '46'
    const refreshed = { ...original, auto_renew: true }
    assert.equal(sameSubscriptionTerms(original, refreshed), true)
    for (const [field, value] of Object.entries({ id: 8, period_kind: 'days', period_count: 2, price_usd: 46,
      allowance_usd: 61, group_id: 3, concurrency_floor: 0, grace_days: 1 })) {
      assert.equal(sameSubscriptionTerms(original, { ...refreshed, [field]: value }), false, field)
    }
  })

  it('改本期拒绝换段和同段改额，不因换窗口或无关字段变化误报', async () => {
    const { sameSubscriptionCycle } = await import('./subscription.ts')
    const original = { subscription_id: 7, id: 19, cycle_index: 3, segment: 1, granted_amount_usd: 60.5, charged_amount_usd: 5 }
    const refreshed = { ...original, charged_amount_usd: 6 }
    assert.equal(sameSubscriptionCycle(original, refreshed), true)
    for (const [field, value] of Object.entries({ subscription_id: 8, id: 20, cycle_index: 4, granted_amount_usd: 77 })) {
      assert.equal(sameSubscriptionCycle(original, { ...refreshed, [field]: value }), false, field)
    }
  })
})

describe('parseUSDInput', () => {
  it('常规金额（含 0 与小数）', () => {
    assert.equal(parseUSDInput('0'), 0)
    assert.equal(parseUSDInput('1'), 1)
    assert.equal(parseUSDInput('12.5'), 12.5)
    assert.equal(parseUSDInput('0.000001'), 0.000001)
  })

  it('空串与全空白 ⇒ null（不是 0）', () => {
    assert.equal(parseUSDInput(''), null)
    assert.equal(parseUSDInput('   '), null)
    assert.equal(parseUSDInput('\t\n'), null)
  })

  it('非数字/非有限 ⇒ null', () => {
    assert.equal(parseUSDInput('abc'), null)
    assert.equal(parseUSDInput('1,5'), null)
    assert.equal(parseUSDInput('NaN'), null)
    assert.equal(parseUSDInput('Infinity'), null)
    assert.equal(parseUSDInput('1e400'), null)
  })

  it('负数 ⇒ null', () => {
    assert.equal(parseUSDInput('-1'), null)
    assert.equal(parseUSDInput('-0.0001'), null)
  })

  it('策略上界：1e7 可提交，超出即 null', () => {
    assert.equal(parseUSDInput(String(MAX_USD_INPUT)), MAX_USD_INPUT)
    assert.equal(parseUSDInput('1e7'), MAX_USD_INPUT)
    assert.equal(parseUSDInput('10000001'), null)
    assert.equal(parseUSDInput('1e8'), null)
  })

  it('两端空白被 trim 后照常解析', () => {
    assert.equal(parseUSDInput('  3.25  '), 3.25)
  })
})

describe('downgradeHintFor（D3，冻结哨兵 + includes）', () => {
  // 真实线缆文本：httpface 写 `{"error": "<哨兵>: <detail>"}`，ApiError.message 就是它。
  const downgradeWire =
    'subscription downgrade is not allowed: daily rate of plan 12 does not exceed plan 11'
  const insufficientWire = 'insufficient balance for subscription upgrade: user 7 needs 123 units'

  it('带 detail 尾巴的真实串（400）⇒ 各自识别', () => {
    assert.equal(downgradeHintFor(400, downgradeWire), 'downgrade')
    assert.equal(downgradeHintFor(400, insufficientWire), 'insufficient')
  })

  it('裸哨兵（无尾巴）同样识别', () => {
    assert.equal(downgradeHintFor(400, DOWNGRADE_SENTINEL), 'downgrade')
    assert.equal(downgradeHintFor(400, INSUFFICIENT_SENTINEL), 'insufficient')
  })

  it('Error / ApiError 形态（取 message）同样识别', () => {
    assert.equal(downgradeHintFor(400, new Error(downgradeWire)), 'downgrade')
    assert.equal(downgradeHintFor(400, { message: insufficientWire, status: 400 }), 'insufficient')
  })

  it('非 400 一律 null（409 = 非 active / 不在期内，与降级无关）', () => {
    assert.equal(downgradeHintFor(409, downgradeWire), null)
    assert.equal(downgradeHintFor(500, insufficientWire), null)
    assert.equal(downgradeHintFor(200, downgradeWire), null)
  })

  it('其它 400 文案 / 缺失文案 ⇒ null（不解析任意服务端文本）', () => {
    assert.equal(downgradeHintFor(400, 'plan not found'), null)
    assert.equal(downgradeHintFor(400, 'subscription is not active'), null)
    assert.equal(downgradeHintFor(400, ''), null)
    assert.equal(downgradeHintFor(400, undefined), null)
    assert.equal(downgradeHintFor(400, null), null)
    assert.equal(downgradeHintFor(400, 42), null)
  })

  it('两串同时出现时以降级优先（同一响应不会同时出现，顺序即契约）', () => {
    assert.equal(downgradeHintFor(400, `${DOWNGRADE_SENTINEL} / ${INSUFFICIENT_SENTINEL}`), 'downgrade')
  })
})

describe('userSubscriptionListParams（用户面 page/page_size，上限 20）', () => {
  it('常规页与两档页大小原样通过', () => {
    assert.deepEqual(userSubscriptionListParams(1, 10), { page: 1, page_size: 10 })
    assert.deepEqual(userSubscriptionListParams(3, 20), { page: 3, page_size: 20 })
  })

  it('超过服务端上限 ⇒ 按 20 传（不得发出会被 400 的 page_size）', () => {
    assert.deepEqual(userSubscriptionListParams(1, 21), { page: 1, page_size: 20 })
    assert.deepEqual(userSubscriptionListParams(1, 1000), { page: 1, page_size: 20 })
    assert.equal(USER_SUBSCRIPTION_MAX_PAGE_SIZE, 20)
  })

  it('下界与非法值：page <= 0 ⇒ 1，size <= 0 ⇒ 1，非有限/非数字 ⇒ 缺省值', () => {
    assert.deepEqual(userSubscriptionListParams(0, 0), { page: 1, page_size: 1 })
    assert.deepEqual(userSubscriptionListParams(-3, -1), { page: 1, page_size: 1 })
    assert.deepEqual(userSubscriptionListParams(Number.NaN, Number.NaN), { page: 1, page_size: 20 })
    assert.deepEqual(userSubscriptionListParams(Number.POSITIVE_INFINITY, 5), { page: 1, page_size: 5 })
  })

  it('小数被向下取整（不发出小数页码）', () => {
    assert.deepEqual(userSubscriptionListParams(1.9, 10.7), { page: 1, page_size: 10 })
    assert.deepEqual(userSubscriptionListParams(2.1, 19.99), { page: 2, page_size: 19 })
  })

  it('页面只给 10/20 两档', () => {
    assert.deepEqual([...USER_SUBSCRIPTION_PAGE_SIZES], [10, 20])
  })
})

describe('管理面套餐候选与 planInputFromRow（整行投影，10 个 required 键）', () => {
  // 一份最小的 SubscriptionPlan 行（其余字段是只读面：id/deleted_at/created_at/updated_at）。
  const row = {
    id: 7,
    name: 'pro',
    description: 'Pro plan',
    period_kind: 'months' as const,
    period_count: 1,
    price_usd: 19.9,
    allowance_usd: 100,
    renew_at_current_price: false,
    group_id: 3,
    concurrency_floor: 5,
    grace_days: 2,
    enabled: true,
    sort: 10,
    deleted_at: null,
    created_at: '2026-12-16T00:00:00Z',
    updated_at: '2026-12-16T00:00:00Z',
  }

  const first = Array.from({ length: 1000 }, (_, i) => ({ ...row, id: i + 1 }))
  const last = { ...row, id: 1001 }

  it('空目录和整页只取一次，上架未删的候选按页序取全', async () => {
    for (const plans of [[], first, [...first, last]]) {
      const calls: unknown[] = []
      const got = await fetchPlanChoices(async (q) => {
        calls.push(q)
        return { items: q?.page === 1 ? plans.slice(0, 1000) : [last], total: plans.length }
      })
      assert.deepEqual(got, plans)
      const pages = plans.length > 1000 ? [1, 2] : [1]
      assert.deepEqual(calls, pages.map((page) => ({ page, page_size: 1000, enabled: true, include_deleted: false })))
    }
  })

  it('短页、重复 ID 或页间总数漂移都不得返回部分候选', async () => {
    for (const bad of [{ items: [], total: 1001 }, { items: [row], total: 1001 }, { items: [last], total: 1002 }]) {
      const pages = [{ items: first, total: 1001 }, bad]
      let calls = 0
      await assert.rejects(fetchPlanChoices(async () => pages[calls++]))
      assert.equal(calls, 2, '不得在空页、重复页或 total 增大后继续取页')
    }
    await assert.rejects(fetchPlanChoices(async () => ({ items: [row, row], total: 2 })))
    await assert.rejects(fetchPlanChoices(async () => ({ items: [row], total: 2 })))
  })

  it('暂停刷新时 isFetching 为 false，但不能提交缓存的成功结果', () => {
    const paused = { isSuccess: true, isFetching: false, fetchStatus: 'paused' } as const
    assert.equal(canSelectPlan(paused, [last], '1001'), false)
  })

  it('次页失败后可从第一页重试，缓存旧选择、刷新中和已移除的目标都不能提交', async () => {
    const pages: number[] = []
    let fail = true
    const load = () => fetchPlanChoices(async (q) => {
      const page = q?.page ?? 0
      pages.push(page)
      if (page === 2 && fail) throw new Error('page failed')
      return { items: page === 1 ? first : [last], total: 1001 }
    })
    await assert.rejects(load(), /page failed/)
    const ready = { isSuccess: true, fetchStatus: 'idle' } as const
    assert.equal(canSelectPlan({ ...ready, isSuccess: false }, [last], '1001'), false)
    assert.equal(canSelectPlan({ ...ready, fetchStatus: 'fetching' }, [last], '1001'), false)
    assert.equal(canSelectPlan(ready, [row], '1001'), false)
    fail = false
    assert.equal(canSelectPlan(ready, await load(), '1001'), true)
    assert.deepEqual(pages, [1, 2, 1, 2])
  })

  it('10 个 required 键（D2b 要求「在场且非 null」）全部带上', () => {
    const input = planInputFromRow(row)
    for (const key of [
      'name',
      'period_kind',
      'period_count',
      'price_usd',
      'allowance_usd',
      'renew_at_current_price',
      'concurrency_floor',
      'grace_days',
      'enabled',
      'sort',
    ] as const) {
      assert.ok(key in input, `缺少 required 键 ${key}`)
      assert.notEqual(input[key], undefined, `${key} 不得缺席`)
      assert.notEqual(input[key], null, `${key} 不得为 null`)
    }
  })

  it('可选键（description / group_id）也随行带上：PUT 是整体替换，缺席会清空', () => {
    const input = planInputFromRow(row)
    assert.equal(input.description, 'Pro plan')
    assert.equal(input.group_id, 3)
  })

  it('只改 enabled 时其余键逐字保留（上下架开关不得改掉别的列）', () => {
    const input = { ...planInputFromRow(row), enabled: !row.enabled }
    assert.deepEqual(input, {
      name: 'pro',
      description: 'Pro plan',
      period_kind: 'months',
      period_count: 1,
      price_usd: 19.9,
      allowance_usd: 100,
      renew_at_current_price: false,
      group_id: 3,
      concurrency_floor: 5,
      grace_days: 2,
      enabled: false,
      sort: 10,
    })
  })

  it('只读面（id / deleted_at / created_at / updated_at）不进写模型', () => {
    const input = planInputFromRow(row) as Record<string, unknown>
    for (const key of ['id', 'deleted_at', 'created_at', 'updated_at']) {
      assert.equal(key in input, false, `写模型不得携带只读字段 ${key}`)
    }
  })
})

describe('错误面映射（不渲染服务端原文）', () => {
  it('errorStatus 只认数字 status（ApiError 形态），其余 ⇒ 0', () => {
    assert.equal(errorStatus({ status: 409 }), 409)
    assert.equal(errorStatus({ status: 0 }), 0)
    assert.equal(errorStatus({ status: '409' }), 0)
    assert.equal(errorStatus(new Error('boom')), 0)
    assert.equal(errorStatus(undefined), 0)
    assert.equal(errorStatus(null), 0)
  })

  it('通用映射：400/403/404/409/503 各自有专属文案，其余落到 failed', () => {
    assert.equal(subscriptionErrorKey(400), 'subscriptions.errors.invalid')
    assert.equal(subscriptionErrorKey(403), 'subscriptions.errors.forbidden')
    assert.equal(subscriptionErrorKey(404), 'subscriptions.errors.notFound')
    assert.equal(subscriptionErrorKey(409), 'subscriptions.errors.conflict')
    assert.equal(subscriptionErrorKey(503), 'subscriptions.errors.disabled')
    assert.equal(subscriptionErrorKey(500), 'subscriptions.errors.failed')
    assert.equal(subscriptionErrorKey(0), 'subscriptions.errors.failed')
  })

  it('下单映射：409/404/503 比通用文案更具体（用户能据此行动）', () => {
    assert.equal(checkoutErrorKey(409), 'subscriptions.user.plans.alreadySubscribed')
    assert.equal(checkoutErrorKey(404), 'subscriptions.user.plans.planUnavailable')
    assert.equal(checkoutErrorKey(503), 'subscriptions.user.plans.paymentDisabled')
    assert.equal(checkoutErrorKey(400), 'subscriptions.errors.invalid')
    assert.equal(checkoutErrorKey(500), 'subscriptions.errors.failed')
  })
})

describe('状态值域与色调', () => {
  it('五值齐全且顺序 = 生命周期顺序', () => {
    assert.deepEqual([...SUBSCRIPTION_STATUSES], ['pending', 'active', 'grace', 'expired', 'canceled'])
  })

  it('活跃判据：pending/active/grace 算活跃（用户面禁用重复订阅），终态不算', () => {
    assert.equal(isSubscriptionActiveStatus('pending'), true)
    assert.equal(isSubscriptionActiveStatus('active'), true)
    assert.equal(isSubscriptionActiveStatus('grace'), true)
    assert.equal(isSubscriptionActiveStatus('expired'), false)
    assert.equal(isSubscriptionActiveStatus('canceled'), false)
  })

  it('色调：active 绿；pending/grace 警示；expired/canceled 中性', () => {
    assert.equal(statusTone('active'), 'ok')
    assert.equal(statusTone('pending'), 'warn')
    assert.equal(statusTone('grace'), 'warn')
    assert.equal(statusTone('expired'), 'muted')
    assert.equal(statusTone('canceled'), 'muted')
  })
})

describe('周期/宽限上限（契约镜像）', () => {
  it('days 1..365，months 1..36', () => {
    assert.equal(periodCountMax('days'), 365)
    assert.equal(periodCountMax('months'), 36)
  })

  it('宽限 0..30', () => {
    assert.equal(MAX_GRACE_DAYS, 30)
  })
})

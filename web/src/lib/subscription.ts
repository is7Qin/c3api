// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅制前端判据（spec subscription-console D3）——无 React 依赖，候选读页由调用方注入，
// `node --test` 直接跑（见 subscription.test.ts）。页面只消费这里的判据，不复制。
//
// 事实源：
//   - 周期归一化：后端 `domain.NominalDayCount`（`days → count`；`months → count × 30`，
//     名义天数只用于比较两个套餐的贵贱，**不用于折算金额**——别在这里改成日历天数）。
//   - 升级判据：设计 §7.5「每日名义价」「相等即降级」；服务端 128 位整数是权威，
//     这里只是**前端禁用提示**（边界舍入不一致时以服务端 400 为准，不加第二判据）。
//   - D3 错误标识：错误体是 `{"error": "<哨兵>: <detail>"}`（httpface 的 errBody；
//     `ErrorResponse` 只有 `error` 字符串，**没有 code**）⇒ 只匹配冻结哨兵子串，
//     绝不渲染/解析任意服务端文案。
//   - 金额：API 边界已是 USD number（内部 1e-9 USD 单位只在 handler 换算）⇒ 页面用
//     `fmtUSD` 展示、`parseUSDInput` 校验输入，前端**不做** USD→单位换算。
import type { ApiClient } from './api/client'
import type { components } from '@/lib/api/schema'

type SubscriptionPlan = components['schemas']['SubscriptionPlan']
type SubscriptionPlanInput = components['schemas']['SubscriptionPlanInput']
type SubscriptionStatus = components['schemas']['Subscription']['status']
export type PeriodKind = SubscriptionPlan['period_kind']

// 套餐目录与订阅列表共用的状态值域（顺序 = 生命周期顺序，页面下拉直接复用）。
export const SUBSCRIPTION_STATUSES: readonly SubscriptionStatus[] = [
  'pending',
  'active',
  'grace',
  'expired',
  'canceled',
]

// 「已有活跃订阅」的判据（用户面禁用订阅按钮）：pending = 待支付/排期未到，
// active = 在期内，grace = 续费失败宽限。expired/canceled 是终态，允许重新订阅。
export function isSubscriptionActiveStatus(status: SubscriptionStatus): boolean {
  return status === 'pending' || status === 'active' || status === 'grace'
}

// 状态色调（页面把语义映射到 class；判据只在这里一处，避免两页各写一份三元）。
export function statusTone(status: SubscriptionStatus): 'ok' | 'warn' | 'muted' {
  if (status === 'active') return 'ok'
  if (status === 'pending' || status === 'grace') return 'warn'
  return 'muted'
}

// 周期文案 key：**完整字面量联合**（typed i18next 要求），页面 `t(key, { count })`。
// 不写死「月」——周期是 `(kind, count)` 两维，1 个月与 30 天在文案上是两件事。
export function periodLabel(
  kind: PeriodKind,
  count: number,
): { key: 'subscriptions.period.days' | 'subscriptions.period.months'; count: number } {
  return { key: kind === 'months' ? 'subscriptions.period.months' : 'subscriptions.period.days', count }
}

// 名义周期天数（与后端 `domain.NominalDayCount` 同口径）。非法（count <= 0）⇒ 0：
// 调用方必须据此拒绝升级判定，**不得**把非法周期当成"免费"。
export function nominalDays(kind: PeriodKind, count: number): number {
  if (!Number.isFinite(count) || count <= 0) return 0
  return kind === 'months' ? count * 30 : count
}

// D6 确认框的触发条件（设计 §13:737）：**开启** `renew_at_current_price` 时必须弹
// 三点确认。`prev` 是编辑前该套餐的值（新建 = undefined）。
//   true → true / true → false：不弹（前者无变化，后者是收紧、无需警告）
//   false/undefined → true：弹（新建、或从锁定价改成现价）
export function shouldConfirmRenewPrice(prev: boolean | null | undefined, next: boolean): boolean {
  return next === true && prev !== true
}

// 开通和升级共享候选。首屏 total 限定请求次数；短页、重叠或总数变化都要整次重试。
export async function fetchPlanChoices(list: ApiClient['listSubscriptionPlans']): Promise<SubscriptionPlan[]> {
  const pageSize = 1000
  const plans: SubscriptionPlan[] = []
  const ids = new Set<number>()
  let total = 0
  for (let page = 1, last = 1; page <= last; page++) {
    const result = await list({ page, page_size: pageSize, enabled: true, include_deleted: false })
    if (page === 1) {
      total = result.total
      last = Math.ceil(total / pageSize)
    }
    if (!Number.isSafeInteger(total) || result.total !== total || result.items.length !== Math.min(pageSize, total - plans.length)) {
      throw new Error('Incomplete subscription plan page')
    }
    for (const plan of result.items) {
      if (ids.has(plan.id)) throw new Error('Duplicate subscription plan')
      ids.add(plan.id)
      plans.push(plan)
    }
  }
  return plans
}

// 点击可能早于重渲染。只采纳已完成、未失效且与画面同一份的查询结果。
export function isCurrentSubscriptionRead(
  entry: { status: string; fetchStatus: string; isInvalidated: boolean; data: unknown } | undefined,
  shown: unknown,
): boolean {
  return entry?.status === 'success' && entry.fetchStatus === 'idle' && !entry.isInvalidated && shown != null && entry.data === shown
}

type SubscriptionTerms = components['schemas']['PatchSubscriptionRequest'] & { id: number }

// 草稿初值与全量替换的比较字段同源。换历史窗口会换查询对象，不一定换条款。
export function subscriptionTermsForm(sub?: SubscriptionTerms) {
  return {
    period_kind: sub?.period_kind ?? 'days',
    period_count: String(sub?.period_count ?? 30),
    price_usd: String(sub?.price_usd ?? 0),
    allowance_usd: String(sub?.allowance_usd ?? 0),
    group_id: sub?.group_id == null ? '' : String(sub.group_id),
    concurrency_floor: String(sub?.concurrency_floor ?? 0),
    grace_days: String(sub?.grace_days ?? 0),
  }
}

const termFields = Object.keys(subscriptionTermsForm()) as (keyof SubscriptionTerms)[]
export function sameSubscriptionTerms(initial: SubscriptionTerms, latest: SubscriptionTerms): boolean {
  return initial.id === latest.id && termFields.every(key => initial[key] === latest[key])
}

type CycleTarget = Pick<components['schemas']['SubscriptionCycle'], 'subscription_id' | 'cycle_index' | 'id' | 'granted_amount_usd'>

// 同一槽号可升级换段，同一段也可被另一次改本期写入新额度。
export function sameSubscriptionCycle(initial: CycleTarget, latest: CycleTarget): boolean {
  return initial.subscription_id === latest.subscription_id && initial.cycle_index === latest.cycle_index &&
    initial.id === latest.id && initial.granted_amount_usd === latest.granted_amount_usd
}

// 刷新中、暂停或失败时 React Query 仍可能保留旧 data，不能据此开通或升级。
export function canSelectPlan(
  query: { isSuccess: boolean; fetchStatus: 'idle' | 'fetching' | 'paused' },
  choices: readonly SubscriptionPlan[],
  selected: string,
): boolean {
  const id = Number(selected)
  return query.isSuccess && query.fetchStatus === 'idle' && id > 0 && choices.some((p) => p.id === id)
}

// 套餐条款的归一化投影（升级判据的输入）。**订阅侧必须用订阅快照**
// （`subscriptions.{price_usd,period_kind,period_count}`），不是套餐现值。
export interface PlanTerms {
  priceUsd: number
  periodKind: PeriodKind
  periodCount: number
}

// 订阅行 → 条款投影（成交锁定价）。
export function termsOfSubscription(sub: {
  price_usd: number
  period_kind: PeriodKind
  period_count: number
}): PlanTerms {
  return { priceUsd: sub.price_usd, periodKind: sub.period_kind, periodCount: sub.period_count }
}

// 套餐行 → 条款投影（目标值）。
export function termsOfPlan(plan: {
  price_usd: number
  period_kind: PeriodKind
  period_count: number
}): PlanTerms {
  return { priceUsd: plan.price_usd, periodKind: plan.period_kind, periodCount: plan.period_count }
}

// 升级判定：`target.priceUsd / nominalDays(target) > current.priceUsd / nominalDays(current)`
// 交叉相乘避免除法浮点误差 ⇒ 目标日价**严格高于**当前日价才算升级（相等 = 降级，服务端 400）。
// 非有限/负价/非法周期一律 false（禁用入口，交服务端裁决）。
export function canUpgrade(current: PlanTerms, target: PlanTerms): boolean {
  const curDays = nominalDays(current.periodKind, current.periodCount)
  const tgtDays = nominalDays(target.periodKind, target.periodCount)
  if (curDays <= 0 || tgtDays <= 0) return false
  if (!Number.isFinite(current.priceUsd) || !Number.isFinite(target.priceUsd)) return false
  if (current.priceUsd < 0 || target.priceUsd < 0) return false
  return target.priceUsd * curDays > current.priceUsd * tgtDays
}

// 前端策略上界：`price_usd` 契约上界是 1e16 单位（= $1e7）；`allowance_usd` 契约只
// 声明 `minimum: 0`，这里沿用同一个策略上限（把一个手滑多打几个 0 的输入挡在提交前，
// 真正的权威校验仍是服务端）。
export const MAX_USD_INPUT = 1e7

// USD 输入（表单文本）→ 数字；空/非有限/负/超策略上界 ⇒ null（不提交）。
// 先 `trim()`：全空格必须等价于空串，`Number('  ')` 是 0——那是"免费"，不是"未填"。
export function parseUSDInput(raw: string): number | null {
  const s = raw.trim()
  if (s === '') return null
  const n = Number(s)
  if (!Number.isFinite(n)) return null
  if (n < 0 || n > MAX_USD_INPUT) return null
  return n
}

// D3 冻结哨兵（`internal/service/errors/errors.go` 的 ErrDowngradeNotAllowed /
// ErrInsufficientBalance；Go 侧 `subscriptions_test.go` 用完整串断言钉住）。
// ⚠ 线缆文本是 `<哨兵>: <detail>`（如 `subscription downgrade is not allowed: daily rate
// of plan 12 does not exceed plan 11`）⇒ **必须**用 includes 匹配前缀哨兵。
export const DOWNGRADE_SENTINEL = 'subscription downgrade is not allowed'
export const INSUFFICIENT_SENTINEL = 'insufficient balance for subscription upgrade'

export type ChangeHint = 'downgrade' | 'insufficient' | null

// 从抛出物取服务端 `error` 文本（`ApiError.message` 就是它，`ErrorResponse` 无 code）。
// 兼容三种形态：字符串 / Error（含 ApiError）/ 任何带 message 的对象；其余 ⇒ ''。
function errorText(error: unknown): string {
  if (typeof error === 'string') return error
  const message = (error as { message?: unknown } | null | undefined)?.message
  return typeof message === 'string' ? message : ''
}

// D3 提示判定：只有 400 才有意义（升级的两个业务拒绝都是 400；409 是"非 active /
// 不在期内"，与降级无关）。其余状态码一律 null（页面回落到通用错误展示）。
export function downgradeHintFor(status: number, error: unknown): ChangeHint {
  if (status !== 400) return null
  const text = errorText(error)
  if (text.includes(DOWNGRADE_SENTINEL)) return 'downgrade'
  if (text.includes(INSUFFICIENT_SENTINEL)) return 'insufficient'
  return null
}

// —— 错误面：**不渲染服务端任意错误原文**（spec §6/§10）——
// 服务端 `error` 文本是给运维看的英文句子（可能带内部 id / 余额数字），UI 一律按
// **状态码**映射到字面量 i18n key；唯一的例外是 D3 的两个冻结哨兵（`downgradeHintFor`），
// 它们也是映射到固定文案，而不是把原文贴到屏幕上。
export function errorStatus(error: unknown): number {
  const status = (error as { status?: unknown } | null | undefined)?.status
  return typeof status === 'number' ? status : 0
}

// 通用映射：400 输入被拒 / 403 无权限 / 404 不存在 / 409 状态冲突 / 503 面未启用。
export type SubscriptionErrorKey =
  | 'subscriptions.errors.invalid'
  | 'subscriptions.errors.forbidden'
  | 'subscriptions.errors.notFound'
  | 'subscriptions.errors.conflict'
  | 'subscriptions.errors.disabled'
  | 'subscriptions.errors.failed'

export function subscriptionErrorKey(status: number): SubscriptionErrorKey {
  if (status === 400) return 'subscriptions.errors.invalid'
  if (status === 403) return 'subscriptions.errors.forbidden'
  if (status === 404) return 'subscriptions.errors.notFound'
  if (status === 409) return 'subscriptions.errors.conflict'
  if (status === 503) return 'subscriptions.errors.disabled'
  return 'subscriptions.errors.failed'
}

// 用户面下单的三个业务拒绝各自有更具体的说法（比「状态冲突」有用得多）：
// 已有活跃订阅 409 / 套餐不可用 404 / 订阅或支付未启用 503。
export type CheckoutErrorKey =
  | 'subscriptions.user.plans.alreadySubscribed'
  | 'subscriptions.user.plans.planUnavailable'
  | 'subscriptions.user.plans.paymentDisabled'
  | SubscriptionErrorKey

export function checkoutErrorKey(status: number): CheckoutErrorKey {
  if (status === 409) return 'subscriptions.user.plans.alreadySubscribed'
  if (status === 404) return 'subscriptions.user.plans.planUnavailable'
  if (status === 503) return 'subscriptions.user.plans.paymentDisabled'
  return subscriptionErrorKey(status)
}

// 用户面「我的订阅」每页条数上限（D2b 契约 `page_size maximum: 20`）：每行要读周期
// 历史与授信行，N+1 有界于 20。页面只给 10/20 两档，参数装配只在这里一处。
export const USER_SUBSCRIPTION_MAX_PAGE_SIZE = 20
export const USER_SUBSCRIPTION_PAGE_SIZES: readonly number[] = [10, 20]

// 用户面列表参数：page 非有限/<=0 ⇒ 1；size 夹到 [1, 20]（>20 一律按 20 传）。
export function userSubscriptionListParams(page: number, size: number): { page: number; page_size: number } {
  const p = Number.isFinite(page) ? Math.max(1, Math.floor(page)) : 1
  const raw = Number.isFinite(size) ? Math.floor(size) : USER_SUBSCRIPTION_MAX_PAGE_SIZE
  const clamped = Math.min(USER_SUBSCRIPTION_MAX_PAGE_SIZE, Math.max(1, raw))
  return { page: p, page_size: clamped }
}

// `SubscriptionPlan`（读模型）→ `SubscriptionPlanInput`（写模型，**整体替换**）。
// D2b 对每个 required 键「在场且非 null」强制：只发 `{enabled}` 必 400 ⇒ 上下架开关
// 必须把整行投影后只改一个键再 PUT。10 个 required 键 + description/group_id（可选，
// 但整体替换语义下同样要带上，否则 PUT 会把描述/分组清空）。
export function planInputFromRow(plan: SubscriptionPlan): SubscriptionPlanInput {
  return {
    name: plan.name,
    description: plan.description,
    period_kind: plan.period_kind,
    period_count: plan.period_count,
    price_usd: plan.price_usd,
    allowance_usd: plan.allowance_usd,
    renew_at_current_price: plan.renew_at_current_price,
    group_id: plan.group_id,
    concurrency_floor: plan.concurrency_floor,
    grace_days: plan.grace_days,
    enabled: plan.enabled,
    sort: plan.sort,
  }
}

// 套餐周期计数上限（契约：days 1..365 / months 1..36）——表单校验的唯一来源。
export function periodCountMax(kind: PeriodKind): number {
  return kind === 'months' ? 36 : 365
}

// 宽限天数上限（契约：0..30）。
export const MAX_GRACE_DAYS = 30

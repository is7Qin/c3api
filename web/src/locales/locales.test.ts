// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 翻译资源哨兵：动态拼接 / 运行时 key（静态抽取器不可见）无法被 `check:i18n` 漂移门禁保护。
// 本用例守住两类回归：① en/zh 叶子键集必须一致；② 关键动态 key 必须存在（防误删）。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import en from './en.ts'
import zh from './zh.ts'

type Dict = Record<string, unknown>

function leafKeys(obj: Dict, onlyEmpty = false, prefix = '', out: string[] = []): string[] {
  for (const [k, v] of Object.entries(obj)) {
    const path = prefix ? `${prefix}.${k}` : k
    if (v !== null && typeof v === 'object') leafKeys(v as Dict, onlyEmpty, path, out)
    else if (!onlyEmpty || v === '') out.push(path)
  }
  return out
}

// 代表性子集：这些 key 由运行时代码拼接 / 传入，抽取器不可见。
const DYNAMIC_SENTINELS = [
  'orders.failReason.trade_no',
  'orders.failReason.account',
  'errorType.abort',
  'logs.view.errors',
  'logs.view.aborts',
  'logs.view.all',
  'logs.signals.request_canceled',
  'logs.signals.request_deadline',
  'logs.signals.downstream_io_error',
  'logs.signals.write_budget_claimed',
  'logs.signals.sdk_read_canceled',
  'logs.signals.source_read_canceled',
  'logs.signals.gateway_budget_expired',
  'logs.signals.write_interrupted',
  'logs.signals.read_canceled',
  'logs.signals.time_budget_expired',
  'nav.overview',
  'nav.ops',
  'nav.riskControl',
  'ops.workers.risk',
  'ops.stats.risk_queue_dropped',
  'ops.stats.risk_capacity_dropped',
  'ops.stats.risk_stale_dropped',
  'ops.stats.risk_write_lost',
  'ops.stats.risk_sync_errors',
  'ops.stats.risk_policy_errors',
  'user.nav.adminSection',
  'user.nav.userSection',
  'ops.stats.dirty',
  'ops.stats.route_first_pinned_total',
  'ops.stats.route_first_primary_affinity_total',
  'ops.stats.route_first_primary_rank_total',
  'ops.stats.route_first_primary_spill_total',
  'ops.stats.route_first_explore_trial_total',
  'ops.stats.route_first_explore_cold_affinity_total',
  'ops.stats.route_first_explore_cold_prefix_total',
  'ops.stats.route_first_explore_cold_total',
  'ops.stats.route_first_explore_spill_total',
  'ops.stats.route_first_degraded_total',
  'ops.workers.admission',
  'ops.stats.admission_waiting',
  'ops.stats.admission_wait_bytes',
  'ops.stats.admission_wait_admitted_total',
  'ops.stats.admission_wait_timeout_total',
  'ops.stats.admission_queue_full_total',
  'ops.stats.admission_wait_cancelled_total',
  'ops.stats.admission_wait_duration_ms_total',
  'ops.stats.affinity_wait_hit_total',
  'ops.stats.affinity_spill_total',
  'ops.stats.user_wait_total',
  'ops.stats.key_wait_total',
  'ops.stats.account_wait_total',
  'ops.stats.no_account_empty_total',
  'ops.stats.no_account_stale_total',
  'ops.stats.no_account_health_total',
  'ops.stats.no_account_supplier_total',
  'ops.stats.no_account_busy_total',
  'ops.stats.no_account_mixed_total',
  'ops.stats.ws_first_message_timeout_total',
  'ops.stats.ws_first_message_context_done_total',
  'ops.stats.ws_first_message_read_error_total',
  'supplierAdmin.act.confirmFailed',
  'status.failed',
  'dashboard.statusCards.failed',
  // dateRange.preset.* 由组件里的模板字符串 `dateRange.preset.${key}` 拼出，静态抽取器
  // 只看见字面前缀，5 个叶子无人守——全量列出（键集与顺序的权威在 lib/date-presets.ts
  // 的 DATE_PRESET_KEYS）。
  'dateRange.preset.today',
  'dateRange.preset.last7d',
  'dateRange.preset.thisWeek',
  'dateRange.preset.last30d',
  'dateRange.preset.thisMonth',
  // 钱包页（wallet-topup-redeem）的动态 key：订单状态徽章 / 筛选与兑换记录的类型列都由
  // 运行时值拼出（`user.wallet.status.${status}` 与 `redemptions.type.${CodeType}`）。
  'user.wallet.status.pending',
  'user.wallet.status.paid',
  'user.wallet.status.closed',
  'redemptions.type.balance',
  'redemptions.type.concurrency',
  'redemptions.type.temp_balance',
  // settings 页的 labels/descs 由 setting key 动态拼接（`settings.labels.${key}` /
  // `settings.descs.${key}`），service_tier 策略键的叶子必须显式哨兵——
  // check:i18n/tsc 都看不见它们（两语言同时缺也会全绿）。
  'settings.labels.service_tier_policy_ultrafast',
  'settings.descs.service_tier_policy_ultrafast',
  // 余额变动来源由运行时值拼出（`users.balanceLogs.source.${r.Source}`，页面在
  // pages/users.tsx）。P4 的 `org_transfer` 来源曾漏登记 → 页面上直接显示 key 原文；
  // 这里显式钉住（新增 domain.BalanceLogSource 值必须同步两个语言的叶子 + 本清单）。
  'users.balanceLogs.source.org_transfer',
  'users.balanceLogs.source.subscription_charge',
  // ops 页 worker stats 的动态 key：新增 worker 计数字段必须同步 ops.stats 叶子，
  // 否则页面显示英文蛇形字段名。P5 新增的 retention 计数（usage_org_group_hourly
  // 分区 DROP）曾漏登记——这里显式钉住（与 P4 org_transfer 同型先例）。
  'ops.stats.last_dropped_org_group_partitions',
  'ops.stats.shape_siwc_tool_drops',
  'ops.stats.shape_siwc_harness_conversions',
  'ops.stats.shape_siwc_choice_rejects',
  'ops.stats.shape_siwc_search_rejects',
  'ops.stats.shape_siwc_agent_history_losses',
  'ops.stats.shape_siwc_shell_history_losses',
  'ops.stats.ws_fallback_local_oversize',
  'ops.stats.ws_fallback_peer_1009',
  'ops.stats.ws_fallback_upgrade_426',
  'ops.stats.ws_fallback_cooldown_bypass',
  'ops.workers.siwc-eligibility',
  'ops.stats.eligibility_admitted',
  'ops.stats.eligibility_suppressed',
  'ops.stats.eligibility_inflight',
  'ops.stats.eligibility_stale',
  'ops.stats.eligibility_confirmed',
  'ops.stats.eligibility_unconfirmed',
  // 切片 C（spec temp-grant-reclaim）的孤儿授信回收 worker：worker 显示名按
  // `ops.workers.<name>` 动态查表（web/src/pages/ops.tsx），新计数字段 `ops.stats.<键>`
  // 同理——漏登记时页面显示原始蛇形名（`temp-reclaim` / `last_reclaimed`），
  // locale 门与 tsc 都看不见。
  // 注：`ops.stats.attempts` 被 `supplier.ViewLoadStats` 与 temp-reclaim **共用** ⇒
  // 叶子保持中性措辞（en "Attempts" / zh "尝试次数"），不得写回 supplier 专用文案。
  'ops.workers.temp-reclaim',
  'ops.stats.succeeded',
  'ops.stats.consecutive_failures',
  'ops.stats.last_reclaimed',
  'ops.stats.total_reclaimed',
  'ops.stats.last_run_unix_ms',
  'ops.stats.last_success_unix_ms',
  // 切片 E2（spec subscription-sweep）的订阅 sweep worker：worker 显示名与 11 个新计数
  // 键都由运行期值拼出（`ops.workers.<name>` / `ops.stats.<键>`），抽取器与 tsc 都看不见。
  // 注：`ops.stats.failures`/`last_error`/`last_success_unix_ms` 与既有 worker 共用，不在此重复。
  // `ops.stats.renewed` 同样被 slot-session-touch 共用（标签按 key 全局解析）⇒ 只在这里
  // 登记一次，别在两个 worker 下面各写一行（重复 sentinel 会让「恰好覆盖」类断言失真）。
  'ops.workers.subscription-sweep',
  'ops.stats.runs',
  'ops.stats.renewed',
  'ops.stats.expired',
  'ops.stats.activated',
  'ops.stats.insufficient',
  'ops.stats.abandoned',
  'ops.stats.issue_lag_seconds',
  'ops.stats.reclaim_backlog_rows',
  'ops.stats.renewal_pending_orders',
  'ops.stats.wallet_credit_age_seconds',
  // 切片 F（spec subscription-reports §4.3）新增的订阅 sweep 计数键：`events_pruned`
  // 由 `/ops/workers` 的 stats 运行时值拼出（`ops.stats.<键>`），抽取器看不见。
  'ops.stats.events_pruned',
  // 槽位会话续期 worker（spec platform-session-sticky-slots §2.2）：同一套动态查表
  // （`ops.workers.slot-session-touch` 是 `SlotSessionWorker.Name()` 的返回值，
  // `ops.stats.tracked_keys/renewed/missing` 是 `slotSessionTouchStats` 的字段名）。
  // 漏登记的后果与 temp-reclaim 完全相同：页面直接显示 `slot-session-touch` /
  // `tracked_keys` 原文。`renewed` 已在上一条登记（跨 worker 共用）。
  'ops.workers.slot-session-touch',
  'ops.stats.tracked_keys',
  'ops.stats.missing',
  // 订阅制（spec subscription-console）：状态徽章、周期文案、来源/操作者/收口原因都由
  // 运行时值拼出（`subscriptions.status.${status}` 等），静态抽取器看不见；周期文案由
  // `lib/subscription.ts` 的 `periodLabel` 返回**变量 key**（页面 `t(label.key, {count})`），
  // 抽取器同样看不见。settings 的两组由 setting key 动态拼接（同 payment 先例）。
  'subscriptions.status.pending',
  'subscriptions.status.active',
  'subscriptions.status.grace',
  'subscriptions.status.expired',
  'subscriptions.status.canceled',
  'subscriptions.period.days',
  'subscriptions.period.months',
  'subscriptions.source.purchase',
  'subscriptions.source.admin',
  'subscriptions.actor.user',
  'subscriptions.actor.admin',
  'subscriptions.actor.worker',
  'subscriptions.closeReason.expire',
  'subscriptions.closeReason.revoke',
  'subscriptions.closeReason.upgrade',
  'settings.labels.subscription.enabled',
  'settings.labels.subscription.sweep_interval_seconds',
  'settings.labels.subscription.events_retention_days',
  'settings.labels.subscription.report_max_days',
  'settings.descs.subscription.enabled',
  'settings.descs.subscription.sweep_interval_seconds',
  'settings.descs.subscription.events_retention_days',
  'settings.descs.subscription.report_max_days',
  // 错误面文案经 `lib/subscription.ts` 的状态码映射返回**变量 key**（页面 `t(key)`），
  // 抽取器看不见；这两条特殊 409/404 文案同理（由套餐保存 / 下单路径单独选取）。
  'subscriptions.errors.invalid',
  'subscriptions.errors.forbidden',
  'subscriptions.errors.notFound',
  'subscriptions.errors.conflict',
  'subscriptions.errors.disabled',
  'subscriptions.errors.failed',
  'subscriptions.plans.nameConflict',
  'subscriptions.patchCycle.rejected',
  'subscriptions.user.plans.planUnavailable',
  // 邮件模板卡片的标题由 purpose 动态拼接（`settings.mailTemplate.${purpose}`，
  // pages/settings.tsx 的 `MailTemplateCard`）：register/reset/balance 三张卡在
  // extract 之前就存在，但**新增的** `subscription_renewal_failed`（切片 E3 的续费
  // 失败/宽限提醒）静态抽取器看不见——漏登记时页面直接显示
  // `subscription_renewal_failed` 原文。占位符提示 `hint*` 同理（由变量传给
  // `asPlainKey`），一并钉住。
  'settings.mailTemplate.subscription_renewal_failed',
  'settings.mailTemplate.hintSubscriptionRenewalFailed',
]

describe('locales 资源完整性', () => {
  const enKeys = new Set(leafKeys(en))
  const zhKeys = new Set(leafKeys(zh))

  it('en/zh 叶子键集一致（无单侧漂移）', () => {
    const missingInZh = [...enKeys].filter(k => !zhKeys.has(k))
    const missingInEn = [...zhKeys].filter(k => !enKeys.has(k))
    assert.deepEqual(missingInZh, [], `zh 缺失: ${missingInZh.join(', ')}`)
    assert.deepEqual(missingInEn, [], `en 缺失: ${missingInEn.join(', ')}`)
  })

  it('只允许英文跳页后缀为空，不让其它空译文静默消失', () => {
    assert.deepEqual(leafKeys(en, true), ['list.jumpPage'])
    assert.deepEqual(leafKeys(zh, true), [])
  })

  it('关键动态 key 存在（防误删）', () => {
    for (const k of DYNAMIC_SENTINELS) {
      assert.ok(enKeys.has(k), `en 缺少动态 key: ${k}`)
      assert.ok(zhKeys.has(k), `zh 缺少动态 key: ${k}`)
    }
  })

  it('日志区分异常、中止和本页辅助；三处 ErrorCount 同口径包含中止', () => {
    for (const [locale, count, pageFilter] of [
      [zh, '非成功（含中止）', '本页：有交付标记的非成功记录'],
      [en, 'Unsuccessful (including aborts)', 'This page: unsuccessful requests with delivery markers'],
    ] as const) {
      for (const scope of [locale, locale.user]) {
        assert.equal(scope.stats.table.errors, count)
        assert.equal(scope.logs.filter.streamBroken, pageFilter)
        assert.equal(scope.logs.tab.errors, locale.logs.tab.errors)
      }
      assert.equal(locale.accounts.usageDetail.col.errors, count)
    }
    assert.equal(zh.logs.tab.errors, '异常明细')
    assert.equal(zh.errorType.abort, '中止')
  })

  it('dashboard 三桶命名空间无已删 key 残留', () => {
    const dead = ['status.unhealthy', 'status.429', 'dashboard.statusCards.unhealthy', 'dashboard.statusCards.429']
    for (const k of dead) {
      assert.ok(!enKeys.has(k), `en 残留 key: ${k}`)
      assert.ok(!zhKeys.has(k), `zh 残留 key: ${k}`)
    }
  })
})

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 订阅运营报表纯函数的边界用例（spec subscription-reports §4.5 / F6）。
//
// 钉住四类「错了会静默」的判据：窗口候选的截断（上限比最小候选还小）、窗口校验的
// 严格递增、分母 0 的 bp（不许是 100%/NaN）、以及两条**固定**告警阈值（1000 行 /
// 2×sweep 间隔）——阈值散落回页面就再也守不住。
import { describe, it } from 'node:test'
import assert from 'node:assert/strict'

import {
  ISSUE_LAG_ALERT_FACTOR,
  RECLAIM_BACKLOG_ALERT_ROWS,
  REPORT_DEFAULT_DAYS,
  REPORT_MAX_DAYS_FALLBACK,
  REPORT_SWEEP_INTERVAL_FALLBACK,
  alertIssueLag,
  alertReclaimBacklog,
  bpText,
  cashFlowTotal,
  churnBP,
  reportWindowOptions,
  subscriptionSweepAlerts,
  sweepIntervalFromSettings,
  usageRatioBP,
  usdText,
  validateReportWindow,
} from './subscription-reports.ts'

describe('窗口候选（report_window_options）', () => {
  it('上限 365 ⇒ 全四个候选', () => {
    assert.deepEqual(reportWindowOptions(365), [7, 30, 90, 365])
    assert.deepEqual(reportWindowOptions(REPORT_MAX_DAYS_FALLBACK), [7, 30, 90, 365])
  })

  it('按 max_days 截断（上限来自运行时设置，不写死天数）', () => {
    assert.deepEqual(reportWindowOptions(90), [7, 30, 90])
    assert.deepEqual(reportWindowOptions(30), [7, 30])
    // 上限本身不是候选值时**追加**它（否则用户永远无法用满允许的窗口）。
    assert.deepEqual(reportWindowOptions(10), [7, 10])
  })

  it('上限比最小候选还小 ⇒ 返回上限本身（否则下拉为空）', () => {
    assert.deepEqual(reportWindowOptions(1), [1])
    assert.deepEqual(reportWindowOptions(5), [5])
  })

  it('非候选上限追加到末尾（升序、去重）', () => {
    assert.deepEqual(reportWindowOptions(100), [7, 30, 90, 100])
    assert.deepEqual(reportWindowOptions(400), [7, 30, 90, 365], '上限大于最大候选时不再追加')
  })

  it('非法上限回落 365', () => {
    assert.deepEqual(reportWindowOptions(Number.NaN), [7, 30, 90, 365])
    assert.deepEqual(reportWindowOptions(0), [7, 30, 90, 365])
    assert.deepEqual(reportWindowOptions(-1), [7, 30, 90, 365])
  })

  it('缺省窗口 30 天（与后端同源）', () => {
    assert.equal(REPORT_DEFAULT_DAYS, 30)
  })
})

describe('窗口校验（validate_report_window）', () => {
  const from = new Date('2026-11-01T00:00:00Z')
  const to = new Date('2026-12-01T00:00:00Z') // 30 天

  it('合法窗口返回 null', () => {
    assert.equal(validateReportWindow(from, to, 365), null)
    assert.equal(validateReportWindow(from, to, 30), null)
  })

  it('to <= from ⇒ order（相等也拒：空窗口没有口径意义）', () => {
    assert.equal(validateReportWindow(to, from, 365), 'order')
    assert.equal(validateReportWindow(from, from, 365), 'order')
  })

  it('跨度 > max_days ⇒ max_days', () => {
    assert.equal(validateReportWindow(from, to, 29), 'max_days')
    assert.equal(validateReportWindow(from, new Date('2026-11-08T00:00:00Z'), 6), 'max_days')
  })

  it('非法日期 ⇒ order（不把 NaN 当合法窗口）', () => {
    assert.equal(validateReportWindow(new Date('not-a-date'), to, 365), 'order')
  })
})

describe('金额与比例（分母 0 ⇒ 0，不是 100%/NaN）', () => {
  it('现金流合计 = Σ 日桶，非有限值按 0', () => {
    assert.equal(cashFlowTotal([]), 0)
    assert.equal(cashFlowTotal([{ amount_usd: 10 }, { amount_usd: 5 }]), 15)
    assert.equal(cashFlowTotal([{ amount_usd: 10 }, { amount_usd: null }]), 10)
    assert.equal(cashFlowTotal([{ amount_usd: Number.NaN }]), 0)
  })

  it('使用率 bp：800/1000 = 8000；分母 0 ⇒ 0', () => {
    assert.equal(usageRatioBP(1000, 800), 8000)
    assert.equal(usageRatioBP(0, 0), 0)
    assert.equal(usageRatioBP(0, 5), 0)
    assert.equal(usageRatioBP(1000, 0), 0, '未用 = 0 ⇒ ratio 0（不是"全部用掉"）')
    assert.equal(usageRatioBP(1000, 1000), 10000)
  })

  it('终止率 bp：2/8 = 2500；期初分母 0 ⇒ 0', () => {
    assert.equal(churnBP(2, 8), 2500)
    assert.equal(churnBP(5, 0), 0)
    assert.equal(churnBP(0, 8), 0)
  })

  it('bp 展示：8000 ⇒ 80.0%，非法 ⇒ —', () => {
    assert.equal(bpText(8000), '80.0%')
    assert.equal(bpText(0), '0.0%')
    assert.equal(bpText(null), '—')
    assert.equal(bpText(undefined), '—')
  })

  it('USD 展示：0 ⇒ $0（零收入是事实），缺失 ⇒ —，9 位去尾零', () => {
    assert.equal(usdText(0), '$0')
    assert.equal(usdText(15), '$15')
    assert.equal(usdText(1.25), '$1.25')
    assert.equal(usdText(0.0000006), '$0.0000006')
    assert.equal(usdText(null), '—')
    assert.equal(usdText(undefined), '—')
    assert.equal(usdText(Number.NaN), '—')
  })
})

describe('运维告警阈值（固定常量，不是新 settings 键）', () => {
  it('孤儿积压：>= 1000 行告警', () => {
    assert.equal(RECLAIM_BACKLOG_ALERT_ROWS, 1000)
    assert.equal(alertReclaimBacklog(999), false)
    assert.equal(alertReclaimBacklog(1000), true)
    assert.equal(alertReclaimBacklog(5000), true)
    assert.equal(alertReclaimBacklog(Number.NaN), false)
  })

  it('续费积压：> 2 × sweep 间隔', () => {
    assert.equal(ISSUE_LAG_ALERT_FACTOR, 2)
    assert.equal(alertIssueLag(120, 60), false, '等于阈值不告警（严格大于）')
    assert.equal(alertIssueLag(121, 60), true)
    assert.equal(alertIssueLag(200, 10), true)
    assert.equal(alertIssueLag(0, 60), false)
    assert.equal(alertIssueLag(-5, 60), false)
  })

  it('间隔缺失/非法 ⇒ 用 60 兜底（当成 0 会让告警恒真）', () => {
    assert.equal(REPORT_SWEEP_INTERVAL_FALLBACK, 60)
    assert.equal(alertIssueLag(121, 0), true)
    assert.equal(alertIssueLag(121, Number.NaN), true)
    assert.equal(alertIssueLag(121, -1), true)
  })

  it('sweep 间隔从 settings 读（缺行/非法 ⇒ 60）', () => {
    assert.equal(
      sweepIntervalFromSettings([{ Key: 'subscription.sweep_interval_seconds', Value: '120' }]),
      120,
    )
    assert.equal(sweepIntervalFromSettings([]), 60)
    assert.equal(sweepIntervalFromSettings([{ Key: 'other', Value: '5' }]), 60)
    assert.equal(sweepIntervalFromSettings([{ Key: 'subscription.sweep_interval_seconds', Value: 'abc' }]), 60)
    assert.equal(sweepIntervalFromSettings([{ Key: 'subscription.sweep_interval_seconds', Value: '0' }]), 60)
  })

  it('subscriptionSweepAlerts：只认 subscription-sweep 行，stats 类型收窄', () => {
    const alert = subscriptionSweepAlerts(
      [
        { name: 'billing', stats: { reclaim_backlog_rows: 99999 } },
        {
          name: 'subscription-sweep',
          stats: { reclaim_backlog_rows: 1200, issue_lag_seconds: 200 },
        },
      ],
      60,
    )
    assert.deepEqual(alert, {
      reclaimBacklog: true,
      issueLag: true,
      reclaimRows: 1200,
      issueLagSeconds: 200,
      intervalSeconds: 60,
    })
  })

  it('subscriptionSweepAlerts：缺行/脏 stats ⇒ 全零（未装配不误报）', () => {
    assert.deepEqual(subscriptionSweepAlerts([], 60), {
      reclaimBacklog: false,
      issueLag: false,
      reclaimRows: 0,
      issueLagSeconds: 0,
      intervalSeconds: 60,
    })
    const dirty = subscriptionSweepAlerts(
      [{ name: 'subscription-sweep', stats: { reclaim_backlog_rows: 'many', issue_lag_seconds: null } }],
      60,
    )
    assert.equal(dirty.reclaimBacklog, false)
    assert.equal(dirty.issueLag, false)
    assert.equal(dirty.reclaimRows, 0)
    assert.equal(dirty.issueLagSeconds, 0)
    // stats 不是对象（例如 null）时同样安全。
    const noStats = subscriptionSweepAlerts([{ name: 'subscription-sweep', stats: null }], 60)
    assert.equal(noStats.reclaimBacklog, false)
  })

  it('subscriptionSweepAlerts：间隔缺失 ⇒ 60（告警阈值随之放宽到 121s）', () => {
    const alert = subscriptionSweepAlerts(
      [{ name: 'subscription-sweep', stats: { issue_lag_seconds: 121 } }],
      0,
    )
    assert.equal(alert.intervalSeconds, 60)
    assert.equal(alert.issueLag, true)
  })
})

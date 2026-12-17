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
  MS_PER_DAY,
  RECLAIM_BACKLOG_ALERT_ROWS,
  REPORT_DEFAULT_DAYS,
  REPORT_MAX_DAYS_FALLBACK,
  REPORT_SWEEP_INTERVAL_FALLBACK,
  alertIssueLag,
  alertReclaimBacklog,
  bpText,
  cashFlowTotal,
  churnBP,
  clampReportDays,
  defaultReportDays,
  reportErrorMaxDays,
  reportWindowAnchor,
  reportWindowOptions,
  subscriptionSweepAlerts,
  sweepIntervalFromSettings,
  tighterReportCap,
  usageRatioBP,
  usdText,
  validateReportWindow,
} from './subscription-reports.ts'

describe('窗口候选（report_window_options）', () => {
  it('仅在上限都未知时兜底，成功和错误回带的上限不受最大候选限制', () => {
    assert.equal(tighterReportCap(null, null), null)
    assert.equal(tighterReportCap(null, 730), 730)
    assert.equal(tighterReportCap(730, null), 730)
    assert.equal(tighterReportCap(730, 500), 500)
    assert.equal(tighterReportCap(7, 730), 7)
    const cap = tighterReportCap(730, 7) ?? REPORT_MAX_DAYS_FALLBACK
    assert.equal(defaultReportDays(cap), 7)
    assert.deepEqual(reportWindowOptions(cap), [7])
    assert.deepEqual(reportWindowOptions(730), [7, 30, 90, 365])
  })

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

describe('窗口锚点与天数收敛（单一锚点 ⇒ 选 max_days 不 400）', () => {
  const anchor = new Date('2026-12-16T12:00:00.000Z')

  it('from 与 to 来自**同一锚点**：跨度恰为 days 天（不多出往返时间）', () => {
    const w = reportWindowAnchor(anchor, 30)
    assert.equal(w.to.getTime(), anchor.getTime(), 'to 就是锚点本身')
    assert.equal(w.to.getTime() - w.from.getTime(), 30 * MS_PER_DAY)
    assert.equal(w.from.toISOString(), '2026-11-16T12:00:00.000Z')
  })

  it('缺省/最大窗口都同时给出两端（页面据此同时下发 from+to）', () => {
    const w = reportWindowAnchor(anchor, defaultReportDays(365))
    assert.equal(w.from.toISOString(), '2026-11-16T12:00:00.000Z')
    assert.equal(w.to.toISOString(), '2026-12-16T12:00:00.000Z')
  })

  it('选满 max_days ⇒ 窗口合法（预检不拒，服务端不会 400）', () => {
    for (const cap of [1, 7, 30, 90, 365, 36500]) {
      const w = reportWindowAnchor(anchor, cap)
      assert.equal(validateReportWindow(w.from, w.to, cap), null, `max_days=${cap} 正好用满是合法窗口`)
    }
  })

  it('两个时钟读数会多出往返时间——正是旧实现「选最大窗口必 400」的根因', () => {
    // 旧实现：from = Date.now() − days，to 缺省由服务端用它的 now 补 ⇒ 实际跨度 =
    // days + 请求在路上的时间。
    const from = new Date(anchor.getTime() - 365 * MS_PER_DAY)
    const serverTo = new Date(anchor.getTime() + 500) // 请求在路上 500ms
    assert.equal(validateReportWindow(from, serverTo, 365), 'max_days', '多出的 500ms 恰好越限')
    // 单一锚点不会越限（两端同一次时钟读数）。
    const w = reportWindowAnchor(anchor, 365)
    assert.equal(validateReportWindow(w.from, w.to, 365), null)
  })

  it('非法 days 回落缺省天数（不产生 NaN 日期 / 空窗口）', () => {
    for (const bad of [Number.NaN, -5, 0]) {
      const w = reportWindowAnchor(anchor, bad)
      assert.equal(w.to.getTime() - w.from.getTime(), REPORT_DEFAULT_DAYS * MS_PER_DAY)
      assert.equal(validateReportWindow(w.from, w.to, REPORT_MAX_DAYS_FALLBACK), null)
    }
  })

  it('clampReportDays：上限内原样、超限收敛、脏值回落缺省', () => {
    assert.equal(clampReportDays(30, 365), 30)
    assert.equal(clampReportDays(365, 365), 365)
    assert.equal(clampReportDays(90, 7), 7, '上限被调小后旧选择必须收敛')
    assert.equal(clampReportDays(30, Number.NaN), 30, '脏上限回落 365')
    assert.equal(clampReportDays(30, 0), 30)
    assert.equal(clampReportDays(Number.NaN, 90), 30, 'NaN 选择按缺省')
    assert.equal(clampReportDays(0, 90), 30, '非法选择不猜意图')
    assert.equal(clampReportDays(90.7, 365), 90, '天数取整')
  })

  it('defaultReportDays = min(30, max_days)（缺省请求绝不 400）', () => {
    assert.equal(defaultReportDays(365), 30)
    assert.equal(defaultReportDays(30), 30)
    assert.equal(defaultReportDays(7), 7, '上限小于 30 时缺省跟着缩小')
    assert.equal(defaultReportDays(1), 1)
    assert.equal(defaultReportDays(0), 30, '脏值回落 365 后仍是 30')
    const w = reportWindowAnchor(anchor, defaultReportDays(7))
    assert.equal(validateReportWindow(w.from, w.to, 7), null, '缺省窗口（上限 7）合法')
  })

  it('reportErrorMaxDays：400 体只认正整数 max_days', () => {
    assert.equal(reportErrorMaxDays({ status: 400, maxDays: 7 }), 7)
    assert.equal(reportErrorMaxDays({ maxDays: 36500 }), 36500)
    assert.equal(reportErrorMaxDays(new Error('boom')), undefined)
    assert.equal(reportErrorMaxDays(undefined), undefined)
    assert.equal(reportErrorMaxDays(null), undefined)
    assert.equal(reportErrorMaxDays({ maxDays: 0 }), undefined, 'max_days=0 不是上限')
    assert.equal(reportErrorMaxDays({ maxDays: -1 }), undefined)
    assert.equal(reportErrorMaxDays({ maxDays: Number.NaN }), undefined)
    assert.equal(reportErrorMaxDays({ maxDays: '7' }), undefined, '不做字符串嗅探')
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

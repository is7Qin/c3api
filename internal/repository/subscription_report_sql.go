// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// subscription_report_sql.go 是订阅**运营报表**的 SQL 唯一文本（任务 spec
// `subscription-reports` §4.1/§4.2；设计 `subscription-plans` v14 §12）。
//
// # 硬约束（来自 spec，不是风格）
//
//  1. **只读运营表**：`orders` / `subscriptions` / `subscription_cycles` /
//     `subscription_plans`（仅取名称）。**不读用量明细、不读任何聚合桶**——报表口径
//     是「订阅卖出了什么、收了多少、用了多少」，与请求级用量账本没有归因关系
//     （设计 §12 的口径诚实声明 ①）。K15 的 AST 门把这条变成机械判据
//     （`pg_stats_org_buckets_internal_test.go` 的 `TestStatsSurfacesIgnoreUsageLogs`
//     已把本文件与 `subscription_report_repo.go` 登记进扫描面）。
//  2. **不复用 `stat_*` 命名面**（设计 §16 的报表行）：命名面混用会让「桶读」与
//     「运营表读」的边界在文件名上消失，K15 的豁免/门禁也随之失焦。
//  3. **不新增索引/迁移**：0023 的 `orders (kind,status,created_at)` 最多可用于
//     `kind,status` 等值前缀，不能按 `paid_at` 定位窗口。`subscription_cycles` 有
//     `(plan_id,period_end)`，无 `period_end` 单列索引（规模门见 TestSubscriptionReportScalePerf）。
//  4. **每段 ≤1 条语句**：七段（现金流 / MRR / 套餐分布 / 授信使用率 / 收口原因 /
//     状态计数 / 终止+期初分母）各自一条，无逐行查询、无 N+1。
//
// # 窗口与金额
//
// 窗口一律半开 `[from, to)`，`from/to` 由 service 传入（repo 不取 now——与
// `subscription_repo.go` 的同一条纪律：业务判据用 service 的时钟）。金额列
// （`orders.credit_milli`、`cycles.granted_amount/charged_amount/credit_discount/
// unused_amount`、`price`）都是内部**单位**（1e-9 USD），原样以 int64 上抛，
// 换算只在 handler 边界（`httpface.UnitsToUSD`）。

// 现金流（设计 §12：按**付款时点**求和——年付会在付款月形成尖峰，那是现金流的定义）。
//
// `kind='subscription' AND status='paid'`：升级单同样是一张 paid 订单（§7.5），
// 因此不需要第二套口径；免单直开（D7）没有订单，因此不进现金流（正确：没收到钱）。
// 窗口和 UTC 日桶都按 `paid_at`，缺失时不回退到下单时间。`to_char` 直接出
// `YYYY-MM-DD`，避免 timestamptz→date 在不同会话时区下的漂移。
const subscriptionReportCashFlowSQL = `SELECT to_char((o.paid_at AT TIME ZONE 'UTC')::date, 'YYYY-MM-DD'),
       COALESCE(SUM(o.credit_milli), 0)::bigint
  FROM public.orders o
 WHERE o.kind = 'subscription'
   AND o.status = 'paid'
   AND o.paid_at >= $1
   AND o.paid_at < $2
 GROUP BY 1
 ORDER BY 1`

// MRR（设计 §12：逐订阅取**当前周期条款**；时点量、无窗口）。
//
// 价格、周期种类和数量取同一未收口周期（均为 NOT NULL）。没有未收口周期时才整组
// 回退 `subscriptions`，避免把将来生效的周期条款套在本期价格上。「未收口」判据是
// `settled_at IS NULL`——与 `closeCycleTx` 的幂等谓词同一份语义。
// 每订阅最多一行未收口周期（D2 的收口不变式），`ORDER BY cycle_index DESC, segment
// DESC LIMIT 1` 只是对脏数据的确定性兜底（不制造第二套判据）。
// `active` = 该 (套餐, 周期条款, 价) 分组内的订阅数；MRR 的整数换算在 service
// （`mrrX10000` + `math/big.Int`，spec §1.62 要求，SQL 里不做乘除）。
// 套餐名 LEFT JOIN：软删仍可读（`deleted_at` 不过滤），缺失时 service 显示 `#<id>`。
const subscriptionReportMRRSQL = `SELECT s.plan_id,
       COALESCE(p.name, ''),
       COALESCE(c.period_kind, s.period_kind) AS period_kind,
       COALESCE(c.period_count, s.period_count) AS period_count,
       COALESCE(c.price, s.price) AS price,
       count(*)::bigint AS active
  FROM public.subscriptions s
  LEFT JOIN LATERAL (
        SELECT cy.price, cy.period_kind, cy.period_count
          FROM public.subscription_cycles cy
         WHERE cy.subscription_id = s.id
           AND cy.settled_at IS NULL
         ORDER BY cy.cycle_index DESC, cy.segment DESC
         LIMIT 1) c ON TRUE
  LEFT JOIN public.subscription_plans p ON p.id = s.plan_id
 WHERE s.status IN ('active', 'grace')
 GROUP BY 1, 2, 3, 4, 5
 ORDER BY s.plan_id, period_kind, period_count, price`

// 套餐分布（设计 §12：`subscription_cycles` 按 plan_id + period_end 窗口计数/求和；
// **不用 orders.plan_id**——该列不存在）。窗口内**所有**周期行（含未收口）：分布问的是
// 「这一窗卖出了哪些套餐」，不是「结清了多少」。
const subscriptionReportPlanDistributionSQL = `SELECT c.plan_id,
       COALESCE(p.name, ''),
       count(*)::bigint,
       COALESCE(SUM(c.granted_amount), 0)::bigint
  FROM public.subscription_cycles c
  LEFT JOIN public.subscription_plans p ON p.id = c.plan_id
 WHERE c.period_end >= $1
   AND c.period_end < $2
 GROUP BY c.plan_id, p.name
 ORDER BY c.plan_id`

// 授信使用率（设计 §12：分母 = Σ granted_amount，**已含 proration 折算**；分子 =
// 分母 − Σ unused_amount（收口快照），不是实时读授信行——回收器会把过期行零化）。
//
// `settled_at IS NOT NULL` 是 spec §5 的硬口径「**进行中周期不计入使用率**」：
// 未收口周期的 `unused_amount` 恒为 0（收口才写快照），计入会把使用率假报成 100%。
const subscriptionReportCreditUsageSQL = `SELECT c.plan_id,
       COALESCE(p.name, ''),
       COALESCE(SUM(c.granted_amount), 0)::bigint,
       COALESCE(SUM(c.unused_amount), 0)::bigint
  FROM public.subscription_cycles c
  LEFT JOIN public.subscription_plans p ON p.id = c.plan_id
 WHERE c.period_end >= $1
   AND c.period_end < $2
   AND c.settled_at IS NOT NULL
 GROUP BY c.plan_id, p.name
 ORDER BY c.plan_id`

// 未用 / 吊销收回 / 升级折抵（设计 §12：`subscription_cycles` 按 `close_reason` 分组）。
//
// 四个求和一起取回：`expire`/`revoke` 只展示 `unused`，`upgrade` 另外展示
// `credit_discount`（旧授信抵扣）与 `charged_amount`（实收），并**分列** `granted`
// （设计 §12 口径诚实声明 ③：升级周期 granted 与 charged 不等是正常的折算结果）。
// ChangeSubscription 在旧段 c 收口，把升级金额写在同槽下一段 n（之后也可能已收口）。
// 缺后继只保留 c 的未用额，不能把原购金额当升级款；段号先拓宽再加一，避免 int4 溢出。
const subscriptionReportCloseReasonsSQL = `SELECT c.close_reason,
       COALESCE(SUM(c.unused_amount), 0)::bigint,
       COALESCE(SUM(CASE WHEN c.close_reason = 'upgrade' THEN n.credit_discount ELSE c.credit_discount END), 0)::bigint,
       COALESCE(SUM(CASE WHEN c.close_reason = 'upgrade' THEN n.charged_amount ELSE c.charged_amount END), 0)::bigint,
       COALESCE(SUM(CASE WHEN c.close_reason = 'upgrade' THEN n.granted_amount ELSE c.granted_amount END), 0)::bigint
  FROM public.subscription_cycles c
  LEFT JOIN public.subscription_cycles n ON c.close_reason = 'upgrade'
       AND n.subscription_id = c.subscription_id
       AND n.cycle_index = c.cycle_index
       AND n.segment = c.segment::bigint + 1
 WHERE c.period_end >= $1
   AND c.period_end < $2
   AND c.close_reason IS NOT NULL
 GROUP BY c.close_reason
 ORDER BY c.close_reason`

// 活跃 / 终止率（设计 §12 的「`subscriptions` + `subscription_events`」行；spec §1.62
// 的裁定把它落到**不依赖事件词表**的近似口径）。
//
// `status` 是当前派生载体（唯一写点是 sweep 的 `recomputeStatus`）⇒ 这里是**当前
// 时点**的计数，与窗口无关（`as_of = now`，响应里单独回带）。
// 词表不写 enum：状态词表在 `domain.SubscriptionStatus`，SQL 只做分组。
const subscriptionReportStatusCountsSQL = `SELECT s.status, count(*)::bigint
  FROM public.subscriptions s
 GROUP BY s.status
 ORDER BY s.status`

// 终止数（近似）与期初分母（近似）——一条语句、两个标量：
//
//	终止数   = 窗口内 `canceled_at ∈ [from,to)` 的订阅
//	         + 窗口内 `status='expired' AND period_end ∈ [from,to)` 的订阅
//	期初分母 = `subscription_cycles` 中 `period_start <= from < period_end` 的
//	           distinct subscription 数（「from 那一刻在期内的订阅」）
//
// 为什么是近似（disclaimer 第 4 条，spec §1.62）：状态是**当前**派生载体，历史只能
// 按周期行与取消时间重建；`expired` 行只看得到「最后落下的终态」，跨多个窗口的
// 多次终止不会各算一次，保留期外的事件也无法审计。两条计数口径不保证互斥
// （一条行可能既在窗口内被取消、又以 expired 终态落在窗口内）——这是**近似**的
// 显式代价，不是重复计数 bug。
const subscriptionReportLifecycleSQL = `SELECT
       ((SELECT count(*) FROM public.subscriptions s
          WHERE s.canceled_at >= $1 AND s.canceled_at < $2)
        + (SELECT count(*) FROM public.subscriptions s
             WHERE s.status = 'expired' AND s.period_end >= $1 AND s.period_end < $2))::bigint,
       (SELECT count(DISTINCT cy.subscription_id) FROM public.subscription_cycles cy
         WHERE cy.period_start <= $1 AND $1 < cy.period_end)::bigint`

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// subscription_report_repo.go 是订阅**运营报表**的持久面（任务 spec
// `subscription-reports` §1.1/§4.1/§4.2；设计 `subscription-plans` v14 §12/§16）。
//
// # 一段方法、七条只读语句
//
// `SubscriptionReportFacts` 一次装配七段事实（现金流 / MRR / 套餐分布 / 授信使用率 /
// 收口原因 / 状态计数 / 终止+期初分母），SQL 文本全在 `subscription_report_sql.go`
// （唯一文本）。**没有逐行查询、没有 N+1**：每段都是一条 GROUP BY 聚合。
//
// # 只读与边界
//
//   - 只读运营表（`orders` / `subscriptions` / `subscription_cycles` /
//     `subscription_plans` 的 name）；**不读用量明细、不读聚合桶、不写任何表**
//     （K15 / A15 的机械判据见 `pg_stats_org_buckets_internal_test.go`）。
//   - 报表是**单请求级**只读快照：七条语句不共享事务（跨语句的瞬时不一致只会让两个
//     卡片差一行，而开一个 REPEATABLE READ 事务会长期占池）。deadline 是查询级的
//     （复用 `orgReportQueryTimeout`：报表的单请求上界，超时即取消并让端点 500——
//     绝不静默返回半份报表）。
//   - 金额一律内部**单位**（int64，1e-9 USD）原样上抛；比例（bp）与 USD 换算只在
//     service/handler 边界。
//
// # 窗口
//
// `from/to` 由 service 唯一裁定（`[from, to)` 半开）；repo 不取 now、不夹窗口——
// 「窗口上限」是服务层的契约（`subscription.report_max_days`），仓储再判一次就是
// 第二份判据。

import (
	"context"
	"time"
)

// SubscriptionReportFacts 订阅报表七段原始事实（金额 = 内部单位 int64）。
//
// 各切片按 `plan_id` 升序/`status` 升序返回（仓储层排序确定，服务层不再排序）；
// 空数据 = 空切片（不是 nil 也不是错误）。
type SubscriptionReportFacts struct {
	// CashFlow 现金流日桶（UTC 日历日，升序）。
	CashFlow []SubscriptionReportCashFlowDay
	// MRR 当前在期订阅的条款分组（`status ∈ {active,grace}`）。
	MRR []SubscriptionReportMRRRow
	// PlanDistribution 窗口内周期行按套餐分组（含未收口周期）。
	PlanDistribution []SubscriptionReportPlanRow
	// CreditUsage 窗口内**已收口**周期按套餐分组的授信行（使用率的分母/分子来源）。
	CreditUsage []SubscriptionReportCreditRow
	// CloseReasons 窗口内已收口周期按 `close_reason` 分组。
	CloseReasons []SubscriptionReportCloseReasonRow
	// StatusCounts 当前时点的状态分布（`as_of = now`，与窗口无关）。
	StatusCounts []SubscriptionReportStatusRow
	// Terminated 窗口内的终止数（近似：取消时间 ∪ expired 终态的期末）。
	Terminated int64
	// OpeningBase 期初分母（近似：`from` 时刻在期内的 distinct 订阅数）。
	OpeningBase int64
}

// SubscriptionReportCashFlowDay 现金流的一个 UTC 日桶。
type SubscriptionReportCashFlowDay struct {
	// Day `YYYY-MM-DD`（UTC 日历日）。
	Day string
	// Amount 当日 paid 订阅订单的授信额之和（内部单位）。
	Amount int64
}

// SubscriptionReportMRRRow 一组「同套餐 × 同周期条款 × 同价」的在期订阅。
//
// MRR 的整数换算（`mrrX10000`）在 service：SQL 只给条款与计数。
type SubscriptionReportMRRRow struct {
	PlanID int64
	// Name 套餐名（软删仍可读）；空串 = 行缺失，由 service 显示 `#<id>`。
	Name string
	// PeriodKind `days` / `months`（周期条款快照）。
	PeriodKind string
	// PeriodCount 周期数量（> 0）。
	PeriodCount int
	// Price 本周期实收价（内部单位；未收口周期价，缺失回退订阅锁定价）。
	Price int64
	// Active 该分组内的订阅数。
	Active int64
}

// SubscriptionReportPlanRow 套餐分布的一段（窗口内周期行的聚合）。
type SubscriptionReportPlanRow struct {
	PlanID  int64
	Name    string
	Cycles  int64
	Granted int64
}

// SubscriptionReportCreditRow 授信使用率的一段（窗口内**已收口**周期的聚合）。
type SubscriptionReportCreditRow struct {
	PlanID  int64
	Name    string
	Granted int64
	Unused  int64
}

// SubscriptionReportCloseReasonRow 一个收口原因分组的聚合。
type SubscriptionReportCloseReasonRow struct {
	// Reason `domain.SubscriptionCloseReason` 的字符串值。
	Reason string
	Unused int64
	// CreditDiscount/ChargedGranted 只在 `upgrade` 组展示（其余组也有值，
	// 但契约只对 upgrade 分列——见 spec §1.62）。
	CreditDiscount int64
	Charged        int64
	Granted        int64
}

// SubscriptionReportStatusRow 一个状态的当前计数。
type SubscriptionReportStatusRow struct {
	// Status `domain.SubscriptionStatus` 的字符串值。
	Status string
	Count  int64
}

// SubscriptionReportFacts 装配七段只读事实（窗口 = `[from, to)`）。
//
// 每段一条语句；任一语句失败即整份失败（返回错误、不交半份报表）。查询级 deadline
// 取 `orgReportQueryTimeout`（报表请求的单条查询上界，与组织报表同源）。
func (r *Repository) SubscriptionReportFacts(ctx context.Context, from, to time.Time) (*SubscriptionReportFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, orgReportQueryTimeout)
	defer cancel()

	out := &SubscriptionReportFacts{}
	var err error
	if out.CashFlow, err = r.subReportCashFlow(ctx, from, to); err != nil {
		return nil, err
	}
	if out.MRR, err = r.subReportMRR(ctx); err != nil {
		return nil, err
	}
	if out.PlanDistribution, err = r.subReportPlanDistribution(ctx, from, to); err != nil {
		return nil, err
	}
	if out.CreditUsage, err = r.subReportCreditUsage(ctx, from, to); err != nil {
		return nil, err
	}
	if out.CloseReasons, err = r.subReportCloseReasons(ctx, from, to); err != nil {
		return nil, err
	}
	if out.StatusCounts, err = r.subReportStatusCounts(ctx); err != nil {
		return nil, err
	}
	if out.Terminated, out.OpeningBase, err = r.subReportLifecycle(ctx, from, to); err != nil {
		return nil, err
	}
	return out, nil
}

// subReportCashFlow 现金流日桶（UTC 日；升序）。
func (r *Repository) subReportCashFlow(ctx context.Context, from, to time.Time) ([]SubscriptionReportCashFlowDay, error) {
	rows, err := r.subQuery(ctx, subscriptionReportCashFlowSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubscriptionReportCashFlowDay, 0, 16)
	for rows.Next() {
		var row SubscriptionReportCashFlowDay
		if err := rows.Scan(&row.Day, &row.Amount); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// subReportMRR 在期订阅的条款分组（无窗口：时点量）。
func (r *Repository) subReportMRR(ctx context.Context) ([]SubscriptionReportMRRRow, error) {
	rows, err := r.subQuery(ctx, subscriptionReportMRRSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubscriptionReportMRRRow, 0, 16)
	for rows.Next() {
		var row SubscriptionReportMRRRow
		if err := rows.Scan(&row.PlanID, &row.Name, &row.PeriodKind, &row.PeriodCount, &row.Price, &row.Active); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// subReportPlanDistribution 套餐分布（窗口内全部周期行）。
func (r *Repository) subReportPlanDistribution(ctx context.Context, from, to time.Time) ([]SubscriptionReportPlanRow, error) {
	rows, err := r.subQuery(ctx, subscriptionReportPlanDistributionSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubscriptionReportPlanRow, 0, 16)
	for rows.Next() {
		var row SubscriptionReportPlanRow
		if err := rows.Scan(&row.PlanID, &row.Name, &row.Cycles, &row.Granted); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// subReportCreditUsage 授信使用率（窗口内已收口周期）。
func (r *Repository) subReportCreditUsage(ctx context.Context, from, to time.Time) ([]SubscriptionReportCreditRow, error) {
	rows, err := r.subQuery(ctx, subscriptionReportCreditUsageSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubscriptionReportCreditRow, 0, 16)
	for rows.Next() {
		var row SubscriptionReportCreditRow
		if err := rows.Scan(&row.PlanID, &row.Name, &row.Granted, &row.Unused); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// subReportCloseReasons 收口原因分组（窗口内已收口周期）。
func (r *Repository) subReportCloseReasons(ctx context.Context, from, to time.Time) ([]SubscriptionReportCloseReasonRow, error) {
	rows, err := r.subQuery(ctx, subscriptionReportCloseReasonsSQL, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubscriptionReportCloseReasonRow, 0, 4)
	for rows.Next() {
		var row SubscriptionReportCloseReasonRow
		if err := rows.Scan(&row.Reason, &row.Unused, &row.CreditDiscount, &row.Charged, &row.Granted); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// subReportStatusCounts 当前时点的状态分布。
func (r *Repository) subReportStatusCounts(ctx context.Context) ([]SubscriptionReportStatusRow, error) {
	rows, err := r.subQuery(ctx, subscriptionReportStatusCountsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SubscriptionReportStatusRow, 0, 8)
	for rows.Next() {
		var row SubscriptionReportStatusRow
		if err := rows.Scan(&row.Status, &row.Count); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// subReportLifecycle 终止数（近似）与期初分母（近似）。
func (r *Repository) subReportLifecycle(ctx context.Context, from, to time.Time) (terminated, openingBase int64, err error) {
	rows, err := r.subQuery(ctx, subscriptionReportLifecycleSQL, from, to)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		err := rows.Err()
		_ = rows.Close()
		return 0, 0, err
	}
	if scanErr := rows.Scan(&terminated, &openingBase); scanErr != nil {
		return 0, 0, scanErr
	}
	return terminated, openingBase, rows.Err()
}

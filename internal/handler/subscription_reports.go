// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// subscription_reports.go 是订阅**运营报表**的管理面端点（任务 spec
// `subscription-reports` §4.1/§4.2；设计 `subscription-plans` v14 §12）。
//
// 契约唯一来源是 `openapi/openapi.yaml` 的 tag `subscriptions`（路径**不带**
// `/api/admin` 前缀，由 `AdminAPI.Router` 的 BaseURL 拼接；鉴权由 `internal/server`
// 的 adminAuth 组覆盖，本层零鉴权代码）。**管理端点不因 `subscription.enabled=false`
// 返回 404**（运营保留能力；前端隐藏入口）。
//
// # 本层的三条边界
//
//  1. **窗口判定全在 service**：本层把生成的 `*time.Time` 原样下沉（nil = 未提供），
//     不复制 `to > from` / 跨度上限 / 缺省 clamp 中的任何一条。
//  2. **金额只在边界换算**：service 返回内部单位（1e-9 USD），这里经
//     `httpface.UnitsToUSD` 转成契约的 USD `number`；比例（bp）是整数原样搬运。
//  3. **唯一的例外是 `max_days`**：窗口跨度超限时契约要求错误体带 `max_days`
//     （前端据此收敛窗口选择器；契约里它落在通用 `ErrorResponse.max_days` 上，**可选**
//     ——同一个 400 还要承载没有该字段的 `to <= from` / 非法 RFC3339 体）。`httpface`
//     是叶子包、**不能 import service**（会成环），因此本 op 手写这一个 400——spec §4.2
//     明确批准的**唯一**手写 400，形状由 `subscription_reports_test.go` 逐字节钉住。
//     其余错误一律走 `httpface.WriteServiceErr`（唯一一份状态码映射）。
//
// 数组字段恒输出数组（nil → 空数组）：required 数组不得是 null（前端直接 `.length`）。

import (
	"errors"
	"net/http"

	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// subscriptionReportWindowErrBody 窗口跨度超限的 400 体（本层唯一手写 400 的形状）。
//
// 契约把这个 op 的 400 声明为**通用 `ErrorResponse`**（全仓既有 400 信封），其中
// `max_days` 是**可选**字段：同一个 400 还要承载 `to <= from` / 非法 RFC3339 的
// `{error}` 体（`httpface` / 生成路由的绑定层写出，没有 `max_days`），所以契约不得把
// `max_days` 标成必填。本类型是「跨度超限」那一分支的形状：`error` 是固定文案
// （`ReportWindowError.Error()`，服务端冻结串），`max_days` 是运行时上限（本分支恒下发）。
// 不在这里 import openapi 生成的类型：生成的类型只是契约文档的镜像，手写 400 的字节
// 形状必须由本层的类型决定（否则生成物改名会静默改线缆）。
type subscriptionReportWindowErrBody struct {
	Error   string `json:"error"`
	MaxDays int    `json:"max_days"`
}

// GetSubscriptionReports 订阅运营报表（`GET /api/admin/subscription-reports?from=&to=`）。
//
// `from`/`to` 缺省 = service 的缺省窗口；非法 RFC3339 在生成路由的绑定层就已 400
// （`ErrorHandlerFunc` → 契约 ErrorResponse）。本函数只分辨两类错误：
// 窗口越限（手写 400 + max_days）与其余（`httpface.WriteServiceErr`）。
func (h *AdminAPI) GetSubscriptionReports(w http.ResponseWriter, r *http.Request, params GetSubscriptionReportsParams) {
	rep, err := h.svc.GetSubscriptionReport(r.Context(), params.From, params.To)
	if err != nil {
		var windowErr *service.ReportWindowError
		if errors.As(err, &windowErr) {
			// 手写 400（唯一例外，理由见文件头）：契约要求回带 max_days，而
			// httpface 不认识 service 的类型（叶子包不能 import service）。
			httpface.WriteJSON(w, http.StatusBadRequest, subscriptionReportWindowErrBody{
				Error:   windowErr.Error(),
				MaxDays: windowErr.MaxDays,
			})
			return
		}
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPISubscriptionReport(rep))
}

// toAPISubscriptionReport service 结果 → 契约（单位 → USD 只在这里发生）。
func toAPISubscriptionReport(rep *service.SubscriptionReport) SubscriptionReport {
	cashFlow := SubscriptionReportCashFlow{
		TotalUsd: httpface.UnitsToUSD(rep.CashFlow.Total),
		Buckets:  make([]SubscriptionReportCashFlowBucket, 0, len(rep.CashFlow.Buckets)),
	}
	for _, b := range rep.CashFlow.Buckets {
		cashFlow.Buckets = append(cashFlow.Buckets, SubscriptionReportCashFlowBucket{
			Date:      b.Date,
			AmountUsd: httpface.UnitsToUSD(b.Amount),
		})
	}

	mrr := SubscriptionReportMRR{
		TotalUsd: httpface.UnitsToUSD(rep.MRR.Total),
		Plans:    make([]SubscriptionReportMRRPlan, 0, len(rep.MRR.Plans)),
	}
	for _, p := range rep.MRR.Plans {
		mrr.Plans = append(mrr.Plans, SubscriptionReportMRRPlan{
			PlanId: p.PlanID,
			Name:   p.Name,
			MrrUsd: httpface.UnitsToUSD(p.MRR),
			Active: p.Active,
		})
	}

	distribution := make([]SubscriptionReportPlanShare, 0, len(rep.PlanDistribution))
	for _, p := range rep.PlanDistribution {
		distribution = append(distribution, SubscriptionReportPlanShare{
			PlanId:     p.PlanID,
			Name:       p.Name,
			Cycles:     p.Cycles,
			GrantedUsd: httpface.UnitsToUSD(p.Granted),
		})
	}

	credit := SubscriptionReportCreditUsage{
		GrantedUsd: httpface.UnitsToUSD(rep.CreditUsage.Granted),
		UsedUsd:    httpface.UnitsToUSD(rep.CreditUsage.Used),
		RatioBp:    rep.CreditUsage.RatioBP,
		Plans:      make([]SubscriptionReportCreditPlan, 0, len(rep.CreditUsage.Plans)),
	}
	for _, p := range rep.CreditUsage.Plans {
		credit.Plans = append(credit.Plans, SubscriptionReportCreditPlan{
			PlanId:     p.PlanID,
			Name:       p.Name,
			GrantedUsd: httpface.UnitsToUSD(p.Granted),
			UsedUsd:    httpface.UnitsToUSD(p.Used),
			RatioBp:    p.RatioBP,
		})
	}

	closeReasons := SubscriptionReportCloseReasons{
		Expire: SubscriptionReportCloseGroup{UnusedUsd: httpface.UnitsToUSD(rep.CloseReasons.Expire.Unused)},
		Revoke: SubscriptionReportCloseGroup{UnusedUsd: httpface.UnitsToUSD(rep.CloseReasons.Revoke.Unused)},
		Upgrade: SubscriptionReportUpgradeGroup{
			UnusedUsd:         httpface.UnitsToUSD(rep.CloseReasons.Upgrade.Unused),
			CreditDiscountUsd: httpface.UnitsToUSD(rep.CloseReasons.Upgrade.CreditDiscount),
			ChargedUsd:        httpface.UnitsToUSD(rep.CloseReasons.Upgrade.Charged),
			GrantedUsd:        httpface.UnitsToUSD(rep.CloseReasons.Upgrade.Granted),
		},
	}

	lifecycle := SubscriptionReportLifecycle{
		Active:      rep.Lifecycle.Active,
		Grace:       rep.Lifecycle.Grace,
		Pending:     rep.Lifecycle.Pending,
		Canceled:    rep.Lifecycle.Canceled,
		Terminated:  rep.Lifecycle.Terminated,
		OpeningBase: rep.Lifecycle.OpeningBase,
		ChurnBp:     rep.Lifecycle.ChurnBP,
		Approximate: rep.Lifecycle.Approximate,
	}

	disclaimer := make([]string, 0, len(rep.Disclaimer))
	disclaimer = append(disclaimer, rep.Disclaimer...)

	return SubscriptionReport{
		Window: SubscriptionReportWindow{
			From:    rep.Window.From,
			To:      rep.Window.To,
			MaxDays: rep.Window.MaxDays,
		},
		AsOf:             rep.AsOf,
		CashFlow:         cashFlow,
		Mrr:              mrr,
		PlanDistribution: distribution,
		CreditUsage:      credit,
		CloseReasons:     closeReasons,
		Lifecycle:        lifecycle,
		Disclaimer:       disclaimer,
	}
}

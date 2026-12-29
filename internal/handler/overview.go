// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"fmt"
	"net/http"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// GET /api/admin/overview 管理端总览（spec 2026-08-14）：一站式聚合端点——
// summary（今日请求浏览器时区日界，cost 单位 /1e9 → USD）+ trend（近 N 天日
// 桶，SQL 侧按请求时区分组）+ accounts（调度器健康分布/上限、集群在途数）+
// resources（三表冷面 count）+ err_top（账号维度 EWMA Top5）+ alerts（billing
// 游标积压 lag 族注入面）。全冷面（聚合查询 + 快照遍历）；内部 TTL 30s 缓存，
// 键含 days/group_id + 请求时区规范名 + 该时区日界（summary"今日"跨午夜滚转
// 且不同浏览器时区结果各异——两分量都进键，无进程级时区）；无 singleflight
// （dashboard 单消费者，声明接受）。
func (h *AdminAPI) GetAdminOverview(w http.ResponseWriter, r *http.Request, params GetAdminOverviewParams) {
	zone, err := resolveStatsZone(params.Timezone)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	days := httpface.Deref(params.Days)
	if days < 1 {
		days = 7 // 缺省 7（契约 default；nil/非法回落缺省）
	}
	if days > 30 {
		days = 30
	}
	groupID := httpface.Deref(params.GroupId)
	day := dayStart(h.now(), zone) // 缓存键与聚合区间同一日界源（请求时区）
	key := fmt.Sprintf("o:%d:%d:%s:%s", days, groupID, zone.String(), day.Format("2006-01-02"))
	v, _ := h.overviewCache.get(key)
	resp, ok := v.(OverviewResponse)
	if !ok {
		data, err := h.svc.Overview(r.Context(), day, days, groupID, zone)
		if err != nil {
			httpface.WriteServiceErr(w, err)
			return
		}
		resp = overviewResponse(data, h.ops.BillingAlerts)
		h.overviewCache.set(key, resp)
	}
	// 慢聚合按值缓存；每次只更新响应副本，不把 2s 观测延长到 30s。
	snap := h.inflight(r.Context())
	resp.Accounts.Concurrency = snap.AccountTotal()
	resp.Accounts.InflightStatus = InflightStatus(snap.Status())
	httpface.WriteJSON(w, http.StatusOK, resp)
}

// overviewResponse 服务端聚合结果 → 契约类型（cost 单位 /1e9 → USD——API
// 边界换算，内部单位不动；err_rate = errors/requests，无请求 = 0；TTFT 指标 =
// 查询侧 Go 除/直方图插值——SQL 只 sum/count/max，spec 2026-08-14 §4）。
func overviewResponse(d *service.OverviewData, alerts func() BillingAlerts) OverviewResponse {
	summary := OverviewSummary{
		Requests:        d.Summary.Requests,
		Errors:          d.Summary.Errors,
		ErrRate:         errRateOf(d.Summary.Requests, d.Summary.Errors),
		CostUsd:         millisToUSD(d.Summary.Cost),
		RawCostUsd:      millisToUSD(d.Summary.RawCost),
		InputTokens:     d.Summary.InputTokens,
		OutputTokens:    d.Summary.OutputTokens,
		TotalTokens:     d.Summary.TotalTokens,
		CacheReadTokens: d.Summary.CacheReadTokens,
		CallCount:       d.Summary.CallCount,
		TtftAvgMs:       d.Summary.TTFTAvgMS(),
		TtftMaxMs:       d.Summary.TTFTMaxMS,
		TtftP50Ms:       d.Summary.TTFTPercentileMS(0.50),
		TtftP90Ms:       d.Summary.TTFTPercentileMS(0.90),
		TtftP95Ms:       d.Summary.TTFTPercentileMS(0.95),
		TtftP99Ms:       d.Summary.TTFTPercentileMS(0.99),
	}
	trend := make([]OverviewTrend, 0, len(d.Trend))
	for _, t := range d.Trend {
		trend = append(trend, OverviewTrend{
			Date:       openapiDate(t.Date),
			Requests:   t.Requests,
			Errors:     t.Errors,
			CostUsd:    millisToUSD(t.Cost),
			RawCostUsd: millisToUSD(t.RawCost),
			Tokens:     t.Tokens,
			CallCount:  t.CallCount,
			TtftAvgMs:  t.TTFTAvgMS(),
			TtftMaxMs:  t.TTFTMaxMS,
			TtftP50Ms:  t.TTFTPercentileMS(0.50),
			TtftP90Ms:  t.TTFTPercentileMS(0.90),
			TtftP95Ms:  t.TTFTPercentileMS(0.95),
			TtftP99Ms:  t.TTFTPercentileMS(0.99),
		})
	}
	errTop := make([]OverviewErrTop, 0, len(d.ErrTop))
	for _, e := range d.ErrTop {
		errTop = append(errTop, OverviewErrTop{Name: e.Name, ErrRate: e.ErrRate, ErrCount: e.ErrCount})
	}
	var a BillingAlerts
	if alerts != nil {
		a = alerts()
	}
	return OverviewResponse{
		Summary: summary,
		Trend:   trend,
		Accounts: OverviewAccounts{
			Active:         d.Accounts.Active,
			Failed:         d.Accounts.Failed,
			Disabled:       d.Accounts.Disabled,
			MaxConcurrency: int(d.Accounts.MaxConcurrency),
		},
		Resources: OverviewResources{
			Templates: d.Resources.Templates,
			Groups:    d.Resources.Groups,
			Users:     d.Resources.Users,
		},
		ErrTop: errTop,
		Alerts: OverviewAlerts{
			BillingLagMs:           a.LagMs,
			BillingUnbilledRows:    a.UnbilledRows,
			BillingQuarantinedRows: a.QuarantinedRows,
		},
	}
}

// errRateOf 错误率（errors / requests；无请求 = 0）。
func errRateOf(requests, errors int64) float64 {
	if requests <= 0 {
		return 0
	}
	return float64(errors) / float64(requests)
}

// openapiDate time.Time → 契约 Date（日桶按其自身时区序列化为 YYYY-MM-DD——
// 读取面已 .In(请求时区)，故墙钟分量 = 浏览器时区日界）。
func openapiDate(t time.Time) openapi_types.Date {
	return openapi_types.Date{Time: t}
}

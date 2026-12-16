// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织**只读报表**的服务层（spec 2026-12-12-org-shared-balance §7.3 / §7.3 / §9.2 /
// §12-P5，P5）：对账（R4 恒等式）+ 用量（读聚合桶，K15）。
//
// # 为什么对账不依赖明细日志
//
// `usage_logs` 是日分区表，超过保留期的分区会被 retention worker DROP ⇒
// `Σcost` 从结构上就不可能等于结算累计（不是数据质量问题）。对账的权威事实是
// 钱包行的封账累加器 `settled_cost_total` 与 `org_balance_logs` 的三面求和：
//
//	expected = I − O − balance + receivables + write_offs
//	delta    = settled_cost_total − expected
//
// 这是**只读派生**：本文件没有任何写库路径，也不改钱包/流水。
//
// # 用量只读聚合桶（K15）
//
// 组织总量/按模型读 `usage_entity_stats` 的 `entity_type='org'` 桶（读时折 UTC 日），
// 组织×分组读 `usage_org_group_hourly`（小时桶，读时合成日，K16-③）。**任何用量查询都不触达 `usage_logs`**
// ——现聚合在单组织独占 300 万行时实测 0.88–1.08s/请求（spec K15 的裁决依据）。
//
// # 窗口上限来自运行时配置（K17，禁写死天数）
//
// `days` 缺省 30（缺省值本身也被钳到上限内——缺省请求不该 400），上限 = 运行时
// `usage.stats_retention_days`（`s.retention.Stats`，默认 180，env 可覆盖；与
// retention worker 的 DROP cutoff **同源**）。超限 ⇒ 400 且错误体回带 `max_days`
// （`serviceerr.StatsDaysError` → httpface 的 `max_days` 字段）。保留期被显式关闭
// （`<= 0` = 不按天数裁桶）时没有天数口径可依，只留一个**溢出安全**上界
// （不是保留期上限）。

import (
	"context"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	// orgReportDefaultDays 报表默认窗口（端点未给 days 时）。**不是上限**：上限恒
	// 来自运行时配置（K17）；保留期比 30 小时缺省值跟着 retention 缩小。
	orgReportDefaultDays = 30
	// orgReportDaysOverflowCap 保留期关闭（stats_retention_days <= 0 = 不裁桶）时的
	// 窗口**溢出安全**上界。不是保留期口径：只保证 now − N 天在 time/timestamptz
	// 里可表示（100 年），避免把不可表示的窗口打成 500。
	orgReportDaysOverflowCap = 36500
)

// GetOrgReconciliation 对账报表（管理面 GET /organizations/{id}/reconciliation）：
// 组织必须存在（缺失 → 404），事实层钱包行缺失按 404（钱包行恒存在 ⇒ 只剩数据损坏）。
func (s *Service) GetOrgReconciliation(ctx context.Context, orgID int64) (*domain.OrgReconciliation, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	return s.orgReconciliation(ctx, orgID)
}

// GetMyOrgReconciliation 对账报表（owner 面 GET /api/user/org/reconciliation）：
// 组织身份由 `auth.OrgScope` 中间件给出（非 owner 已被 404 拦下），本层不再查组织行。
func (s *Service) GetMyOrgReconciliation(ctx context.Context, orgID int64) (*domain.OrgReconciliation, error) {
	if orgID <= 0 {
		return nil, ErrNotFound
	}
	return s.orgReconciliation(ctx, orgID)
}

// orgReconciliation 对账共用实现：读事实 → 纯函数恒等式（domain.ReconcileOrgWallet）。
func (s *Service) orgReconciliation(ctx context.Context, orgID int64) (*domain.OrgReconciliation, error) {
	facts, err := s.store.GetOrgWalletFacts(ctx, orgID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	out := domain.ReconcileOrgWallet(*facts)
	return &out, nil
}

// GetOrgUsageReport 组织用量报表（管理面 GET /organizations/{id}/usage?days=&model=）：
// 组织必须存在（缺失 → 404）；读聚合桶（K15）。model 非空 = 只统计该模型。
// days == nil = 端点上未提供（service 取缺省窗口）；显式 days <= 0 ⇒ 400（与
// openapi `minimum: 1` 一致，见 orgReportWindow）。
func (s *Service) GetOrgUsageReport(ctx context.Context, orgID int64, days *int, model string) (*domain.OrgUsageReport, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	return s.orgUsageReport(ctx, orgID, days, model, false)
}

// GetMyOrgUsageReport 组织用量报表（owner 面 GET /api/user/org/usage?days=）：
// 组织 id 来自 OrgScope（越域已 404）；owner 面同时带上「按分组」维度
// （spec §9.2「同上两张」——组织×模型走 entity 桶、组织×分组走小时桶（读时合成日））。
func (s *Service) GetMyOrgUsageReport(ctx context.Context, orgID int64, days *int) (*domain.OrgUsageReport, error) {
	if orgID <= 0 {
		return nil, ErrNotFound
	}
	return s.orgUsageReport(ctx, orgID, days, "", true)
}

// GetOrgUsageByGroupReport 组织×分组用量（管理面 GET /organizations/{id}/usage/by-group）
// ——**有界读面（F2）**：组织必须存在（缺失 → 404），其余语义见 orgUsageByGroupReport。
// `groupID == nil` = 查询参数未提供（默认按组聚合）；**显式 0/负数 ⇒ 400**（与
// openapi `minimum: 1` 一致；0 只是响应里的「未指定」哨兵，不是合法请求值）。
func (s *Service) GetOrgUsageByGroupReport(ctx context.Context, orgID int64, days *int, groupID *int64) (*domain.OrgUsageGroupReport, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	return s.orgUsageByGroupReport(ctx, orgID, days, groupID)
}

// GetMyOrgUsageByGroupReport 组织×分组用量（owner 面 GET /api/user/org/usage/by-group，
// spec §9.2 owner 行）：**与 admin 端点共享同一个内核**（orgUsageByGroupReport）——
// 组织 id 由 `auth.OrgScope` 给出（强制本组织，不从请求读；非 owner 已被中间件 404），
// 因此本层只做「零值防御 + 复用」，**不复制第二套读面逻辑**。
func (s *Service) GetMyOrgUsageByGroupReport(ctx context.Context, orgID int64, days *int, groupID *int64) (*domain.OrgUsageGroupReport, error) {
	if orgID <= 0 {
		return nil, ErrNotFound
	}
	return s.orgUsageByGroupReport(ctx, orgID, days, groupID)
}

// orgUsageByGroupReport 组织×分组用量的**唯一**实现（admin / owner 两端点共用）——
// **有界读面（F2）**：
//
//   - groupID == nil（未提供）：按组聚合窗口汇总（≤100 行；窗口汇总用 SQL 窗口函数在
//     LIMIT **之前**精确求和，不是截断后各行相加），不返回「天 × 组」全交叉；
//   - groupID > 0：返回该组的逐日序列（≤ 窗口覆盖的 UTC 日数）+ 一行窗口汇总；
//   - groupID 显式为 0/负数 ⇒ **400**（openapi `minimum: 1`；内部 0 只是「未指定」哨兵）。
//
// 截断是**显式**的（D4）：`TotalGroups` = 窗口内分组总数（LIMIT 前），
// `Truncated = TotalGroups > len(Groups)`；响应绝不静默少算。
//
// 数据源 `usage_org_group_hourly`（按天分区；小时桶读时合成 UTC 日，K16-③）。
func (s *Service) orgUsageByGroupReport(ctx context.Context, orgID int64, days *int, groupID *int64) (*domain.OrgUsageGroupReport, error) {
	effectiveGroup := int64(0) // 0 = 默认按组聚合模式（响应里的「未指定」哨兵）
	if groupID != nil {
		if *groupID < 1 {
			return nil, fmt.Errorf("%w: report group_id must be >= 1", ErrInvalidInput)
		}
		effectiveGroup = *groupID
	}
	from, to, effective, err := s.orgReportWindow(days)
	if err != nil {
		return nil, err
	}
	dayRows, groups, window, err := s.store.OrgUsageByGroup(ctx, orgID, from, to, effectiveGroup)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	out := &domain.OrgUsageGroupReport{
		Days: effective, From: from, To: to, GroupID: effectiveGroup,
		Daily: dayRows, Groups: groups,
		// 窗口汇总**只**用仓储给的精确总量（默认模式 = LIMIT 前全部组之和；
		// group_id 模式 = 该组日行之和）——「截断后各行相加当总额」是静默少算，禁止。
		OrgUsageMeasures: window.OrgUsageMeasures,
		TotalGroups:      window.TotalGroups,
	}
	out.Truncated = out.TotalGroups > int64(len(out.Groups))
	return out, nil
}

// orgUsageReport 组织用量共用实现：窗口校验（K17）→ 桶读（K15）→ 汇总（同一份日行）。
func (s *Service) orgUsageReport(ctx context.Context, orgID int64, days *int, model string, withGroups bool) (*domain.OrgUsageReport, error) {
	from, to, effective, err := s.orgReportWindow(days)
	if err != nil {
		return nil, err
	}
	daily, models, err := s.store.OrgUsageByDayAndModel(ctx, orgID, from, to, model)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	out := &domain.OrgUsageReport{
		Days: effective, From: from, To: to, Model: model,
		Daily: daily, Models: models,
	}
	out.OrgUsageMeasures, err = domain.SummarizeOrgUsage(daily)
	if err != nil {
		return nil, err
	}
	if withGroups {
		// 默认（groupID=0）按组聚合 ⇒ ≤100 行窗口汇总；**不**返回天×组全交叉（F2）。
		// 分组列表可能被 LIMIT 截断 ⇒ 回执带总数与 truncated 位（显式，不静默）；
		// 顶层总量仍来自 daily（精确），不依赖分组列表。
		_, groups, window, err := s.store.OrgUsageByGroup(ctx, orgID, from, to, 0)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		out.Groups = groups
		out.GroupsTotal = window.TotalGroups
		out.GroupsTruncated = window.TotalGroups > int64(len(groups))
	}
	return out, nil
}

// orgReportWindow 报表窗口的**唯一**校验入口（K17：天数上限 = 运行时保留期配置）：
//
//   - days == nil（端点上未提供）⇒ 缺省 orgReportDefaultDays，且缺省值同样钳到上限内
//     （缺省请求不该 400；保留期被配成比 30 小时缺省跟着缩小）；
//   - days != nil 且 <= 0 ⇒ **400**（与 openapi 的 `minimum: 1` 一致；旧实现对
//     `?days=0/-5` 静默取缺省窗口，契约与实现分叉——F6-3 裁决）；
//   - 保留期 > 0 ⇒ days > 保留期立刻 400（回带 max_days），**不静默裁剪**：
//     被裁掉的窗口会让报表数字变小而被误读成业务下降；
//   - 保留期 <= 0（不裁桶）⇒ 只有溢出安全上界。
//
// 上限只来自 `s.retention.Stats`（= `usage.stats_retention_days`，与 retention
// worker 的 DROP cutoff 同一份注入值）——本文件不定义第二份天数常量。
func (s *Service) orgReportWindow(days *int) (from, to time.Time, effective int, err error) {
	maxDays := s.retention.Stats
	if days == nil {
		effective = orgReportDefaultDays
		if maxDays > 0 && effective > maxDays {
			effective = maxDays
		}
	} else {
		effective = *days
		if effective <= 0 {
			return time.Time{}, time.Time{}, 0, fmt.Errorf("%w: report days must be >= 1", ErrInvalidInput)
		}
	}
	if maxDays > 0 {
		if effective > maxDays {
			return time.Time{}, time.Time{}, 0, &StatsDaysError{Days: effective, MaxDays: maxDays}
		}
	} else if effective > orgReportDaysOverflowCap {
		return time.Time{}, time.Time{}, 0, fmt.Errorf(
			"%w: report days %d exceeds the overflow safety cap %d", ErrInvalidInput, effective, orgReportDaysOverflowCap)
	}
	to = s.statsClock().UTC()
	from = to.AddDate(0, 0, -effective)
	return from, to, effective, nil
}

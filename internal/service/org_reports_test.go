// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织报表的服务层用例（spec 2026-12-12-org-shared-balance §7.3 / §9.2 / §12-P5）：
//
//   - **K17 配置门**：报表 `days` 上限 = **运行时** `usage.stats_retention_days`
//     （domain.Retention.Stats）——把保留期配成 7 与 400 各一次，断言缺省窗口、
//     显式窗口与 capabilities 的 `max_days` 全部跟随；超出 ⇒ 400 且错误类型携带
//     `max_days`（错误体字段由 httpface 用例另钉）。**不写死任何天数**。
//   - **K15 桶读面**：用量来自 entity_type='org'/'key' 与 usage_org_group_hourly
//     的聚合桶（替身用同一形态的桶事实），服务层只做窗口校验 + 折算 + 汇总。
//   - 对账：事实 → 恒等式；钱包行缺失 ⇒ 404；owner 面不做组织存在性二次查询。
//   - **K18**：无数据时返回空数组（不是错误、不是「自上线起」占位）——前端按空数据渲染。
//
// 与 repository 的分工：桶读面的 SQL/分区裁剪/基数上界/幂等在真库
// （internal/repository 的 pg 用例）；本文件只钉服务层校验与窗口语义。

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// reportTestService 组织报表的服务替身：组织 1 存在；保留期按参数注入。
// retentionStats 是 `usage.stats_retention_days` 的同源值（domain.Retention.Stats）。
func reportTestService(t *testing.T, retentionStats int) (*Service, *fakeStore) {
	t.Helper()
	f := newFakeStore()
	f.ensure()
	f.orgs[1] = &domain.Organization{ID: 1, Name: "report-org", Status: domain.OrgStatusActive}
	return &Service{store: f, retention: domain.Retention{Stats: retentionStats}}, f
}

// seedOrgBucket 种一条组织桶事实（entity_type='org'；小时桶，读时折日）。
func seedOrgBucket(f *fakeStore, orgID int64, at time.Time, model string, m domain.OrgUsageMeasures) {
	f.entityStats = append(f.entityStats, &domain.EntityStatBucket{
		BucketTime: at, EntityType: "org", EntityID: orgID, Model: model,
		RequestCount: m.Requests, ErrorCount: m.Errors,
		InputTokens: m.InputTokens, OutputTokens: m.OutputTokens,
		TotalTokens: m.TotalTokens, Cost: m.Cost,
	})
}

// TestOrgUsageReportWindowFollowsRuntimeRetention 是 K17 的**配置门**：把运行时
// 保留期配成 7 与 400，断言 `days` 上限跟随（证明没有写死 30/180），并断言超限
// 错误携带 max_days（前端据此收敛选择器）。
func TestOrgUsageReportWindowFollowsRuntimeRetention(t *testing.T) {
	ctx := context.Background()
	for _, maxDays := range []int{7, 400} {
		s, _ := reportTestService(t, maxDays)

		// 上限本身：等于上限 ⇒ 200；上限 + 1 ⇒ 400 且回带 max_days。
		rep, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(maxDays))
		require.NoErrorf(t, err, "days == max_days(%d) 必须 200", maxDays)
		require.Equal(t, maxDays, rep.Days)
		require.Equal(t, rep.From.AddDate(0, 0, maxDays), rep.To, "窗口 = [to-days, to)")

		_, err = s.GetMyOrgUsageReport(ctx, 1, intPtr(maxDays+1))
		require.ErrorIs(t, err, ErrInvalidInput,
			"超运行时上限必须 400：静默裁剪成「看起来少用量」会把业务下降藏起来")
		var daysErr *StatsDaysError
		require.True(t, errors.As(err, &daysErr), "拒绝必须是 StatsDaysError（httpface 据此写 max_days）")
		require.Equal(t, maxDays, daysErr.MaxDays, "错误体回带的 max_days 必须 = 运行时配置")
		require.Equal(t, maxDays+1, daysErr.Days)
		require.Contains(t, err.Error(), "max_days")

		// 缺省窗口：days == nil（端点未提供）⇒ 缺省值 ≤ 上限（缺省请求不该 400）。
		rep, err = s.GetMyOrgUsageReport(ctx, 1, nil)
		require.NoError(t, err)
		require.LessOrEqual(t, rep.Days, maxDays)
		if maxDays < orgReportDefaultDays {
			require.Equal(t, maxDays, rep.Days, "上限比缺省小时缺省值跟着缩小")
		} else {
			require.Equal(t, orgReportDefaultDays, rep.Days)
		}

		// F6-3：显式 days <= 0 ⇒ **400**（契约 `minimum: 1` 与实现一致；旧实现对
		// `?days=0/-5` 静默取缺省窗口，契约与实现分叉）。0 与负数同判。
		for _, invalid := range []int{0, -1, -5} {
			_, err = s.GetMyOrgUsageReport(ctx, 1, intPtr(invalid))
			require.ErrorIsf(t, err, ErrInvalidInput,
				"days=%d 必须 400（openapi minimum: 1；不得静默取缺省窗口）", invalid)
		}

		// K17：capabilities 的 max_days 与同一份运行时配置同源（不是第二份常量）。
		caps := s.StatsCapabilities()
		require.Equal(t, maxDays, caps.MaxDays, "capabilities.max_days 必须跟随运行时配置")
		require.True(t, caps.Dims.OrgModel && caps.Dims.OrgGroup && caps.Dims.KeyUsage,
			"P5 的组织维度可用性随版本同批交付")
	}
}

// TestOrgUsageReportRetentionDisabled 保留期关闭（<= 0 = 不裁桶）时没有天数口径：
// 只留溢出安全上界（不是保留期上限），capabilities.max_days = 0 表示无上限。
func TestOrgUsageReportRetentionDisabled(t *testing.T) {
	ctx := context.Background()
	s, _ := reportTestService(t, 0)

	rep, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(365))
	require.NoError(t, err, "保留期关闭 ⇒ 桶不按天数裁，长窗口合法")
	require.Equal(t, 365, rep.Days)

	_, err = s.GetMyOrgUsageReport(ctx, 1, intPtr(orgReportDaysOverflowCap+1))
	require.ErrorIs(t, err, ErrInvalidInput, "超过溢出安全上限 ⇒ 400（不是 500）")

	require.Zero(t, s.StatsCapabilities().MaxDays, "保留期关闭 ⇒ max_days=0（无上限），前端按无上限渲染")
}

// TestOrgUsageReportSumsBuckets 日折算 + 汇总口径：同一 UTC 日的两个小时桶折成
// 一行；按模型分组恒回带；汇总 = 日行之和（一条读面、一份事实）。
func TestOrgUsageReportSumsBuckets(t *testing.T) {
	ctx := context.Background()
	s, f := reportTestService(t, 30)
	day := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	seedOrgBucket(f, 1, day, "gpt-5", domain.OrgUsageMeasures{Requests: 2, InputTokens: 100, OutputTokens: 50, TotalTokens: 150, Cost: 7})
	seedOrgBucket(f, 1, day.Add(time.Hour), "gpt-5", domain.OrgUsageMeasures{Requests: 1, Errors: 1, InputTokens: 60, OutputTokens: 10, TotalTokens: 70, Cost: 4})
	seedOrgBucket(f, 1, day.AddDate(0, 0, 1), "claude-x", domain.OrgUsageMeasures{Requests: 3, InputTokens: 200, OutputTokens: 60, TotalTokens: 260, Cost: 11})
	// 噪声：别的组织 / 别的实体类型都不得进本组织报表。
	seedOrgBucket(f, 2, day, "gpt-5", domain.OrgUsageMeasures{Requests: 99, Cost: 999})
	f.entityStats = append(f.entityStats, &domain.EntityStatBucket{
		BucketTime: day, EntityType: "user", EntityID: 1, Model: "gpt-5", RequestCount: 77, Cost: 777,
	})

	rep, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(7))
	require.NoError(t, err)
	require.Equal(t, int64(6), rep.Requests)
	require.Equal(t, int64(1), rep.Errors)
	require.Equal(t, int64(360), rep.InputTokens)
	require.Equal(t, int64(120), rep.OutputTokens)
	require.Equal(t, int64(480), rep.TotalTokens)
	require.Equal(t, int64(22), rep.Cost)
	require.Len(t, rep.Daily, 2, "两个 UTC 日各一行（同日小时桶已折算；别组织/别实体不进）")
	require.Equal(t, int64(3), rep.Daily[0].Requests, "12-10 的两个小时桶折成 3")
	require.Len(t, rep.Models, 2, "按模型分组恒回带")
	require.Equal(t, "claude-x", rep.Models[0].Model, "模型名升序")
	require.Equal(t, int64(11), rep.Models[0].Cost)

	// model 过滤：只统计该模型，models 只剩一项（按模型分组仍回带）。
	rep, err = s.GetOrgUsageReport(ctx, 1, intPtr(7), "gpt-5")
	require.NoError(t, err)
	require.Equal(t, int64(3), rep.Requests)
	require.Len(t, rep.Models, 1)
	require.Equal(t, "gpt-5", rep.Models[0].Model)
}

func TestOrgUsageReportWindowOverflow(t *testing.T) {
	ctx := t.Context()
	s, f := reportTestService(t, 30)
	s.statsNow = func() time.Time { return statsTestFrom.AddDate(0, 0, 2) }
	// 不同日且不同模型，只有 service 的全窗口汇总会越界。
	seedOrgBucket(f, 1, statsTestFrom, "a", domain.OrgUsageMeasures{Cost: math.MaxInt64})
	seedOrgBucket(f, 1, statsTestFrom.AddDate(0, 0, 1), "b", domain.OrgUsageMeasures{Cost: 1})
	rep, err := s.GetOrgUsageReport(ctx, 1, intPtr(2), "a")
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), rep.Cost)

	t.Run("admin", func(t *testing.T) {
		rep, err := s.GetOrgUsageReport(ctx, 1, intPtr(2), "")
		require.Error(t, err)
		require.NotContains(t, err.Error(), "9223372036854775807")
		require.Nil(t, rep)
	})
	t.Run("owner", func(t *testing.T) {
		rep, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(2))
		require.Error(t, err)
		require.Nil(t, rep)
	})
}

// TestOrgUsageReportEmpty 无数据 ⇒ 空数组（K18：不回填但也不提示；空数据按空数据
// 渲染，不是错误）。
func TestOrgUsageReportEmpty(t *testing.T) {
	ctx := context.Background()
	s, _ := reportTestService(t, 30)
	rep, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(30))
	require.NoError(t, err)
	require.Empty(t, rep.Daily)
	require.Empty(t, rep.Models)
	require.Empty(t, rep.Groups)
	require.Zero(t, rep.Requests)
}

// TestOrgUsageReportGroups owner 面同时回带「按分组」维度（同一窗口、日桶直读）。
func TestOrgUsageReportGroups(t *testing.T) {
	ctx := context.Background()
	s, f := reportTestService(t, 30)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	f.orgGroupHourly = []*domain.OrgGroupHourlyBucket{
		{OrgID: 1, BucketTime: day, GroupID: 2, RequestCount: 4, TotalTokens: 40, Cost: 12},
		{OrgID: 1, BucketTime: day, GroupID: 3, RequestCount: 1, TotalTokens: 10, Cost: 3},
		{OrgID: 1, BucketTime: day.AddDate(0, 0, 1), GroupID: 2, RequestCount: 2, TotalTokens: 20, Cost: 6},
		{OrgID: 2, BucketTime: day, GroupID: 2, RequestCount: 9, Cost: 99}, // 别组织
	}
	rep, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(7))
	require.NoError(t, err)
	require.Len(t, rep.Groups, 2, "按分组汇总（别组织不进）")
	require.Equal(t, int64(2), rep.Groups[0].GroupID)
	require.Equal(t, int64(6), rep.Groups[0].Requests, "同组两日折窗口")
	require.Equal(t, int64(18), rep.Groups[0].Cost)

	// 管理面 by-group 报表（**有界读面 F2**）：默认模式 = 按组窗口汇总（daily 恒空）；
	// group_id 模式 = 该组按日序列 + 该组一行汇总。
	g, err := s.GetOrgUsageByGroupReport(ctx, 1, intPtr(7), nil)
	require.NoError(t, err)
	require.Empty(t, g.Daily, "默认模式不得返回天×组全交叉")
	require.Len(t, g.Groups, 2, "默认模式按组聚合（≤100 行）")
	require.Equal(t, int64(7), g.Requests, "窗口汇总 = 两组请求之和（4+1+2）")
	require.Equal(t, int64(21), g.Cost)

	// group_id 模式：只回该组逐日序列（同一组跨两天 = 2 行）+ 该组一行汇总。
	g, err = s.GetOrgUsageByGroupReport(ctx, 1, intPtr(7), int64Ptr(2))
	require.NoError(t, err)
	require.Equal(t, int64(2), g.GroupID)
	require.Len(t, g.Daily, 2, "组 2：两天各一行")
	require.Len(t, g.Groups, 1, "group_id 模式只回该组一行汇总")
	require.Equal(t, int64(6), g.Requests, "组 2 窗口汇总 = 4 + 2")
	require.Equal(t, int64(18), g.Cost)
	for _, row := range g.Daily {
		require.Equal(t, int64(2), row.GroupID, "group_id 模式不得混入其它分组")
	}
}

// TestOrgReconciliationService 对账的服务层语义：事实 → 恒等式；钱包行缺失 ⇒ 404。
func TestOrgReconciliationService(t *testing.T) {
	ctx := context.Background()
	s, f := reportTestService(t, 30)

	_, err := s.GetMyOrgReconciliation(ctx, 1)
	require.ErrorIs(t, err, ErrNotFound, "钱包事实缺失（数据损坏）⇒ 404，不返回零值帧")

	f.orgWalletFacts = map[int64]*domain.OrgWalletFacts{
		1: {Credits: 150, Debits: 15, WriteOffs: 20, Balance: 5, Receivables: 0, SettledCostTotal: 150},
	}
	rec, err := s.GetMyOrgReconciliation(ctx, 1)
	require.NoError(t, err)
	require.True(t, rec.OK)
	require.Equal(t, int64(150), rec.Expected)
	require.Zero(t, rec.Delta)
	require.Equal(t, int64(150), rec.SettledCostTotal)

	// 管理面：组织不存在 ⇒ 404（先 organizationLive 再读事实）。
	_, err = s.GetOrgReconciliation(ctx, 2)
	require.ErrorIs(t, err, ErrNotFound)

	// owner 面：orgID 非法 ⇒ 404（不查库）。
	_, err = s.GetMyOrgReconciliation(ctx, 0)
	require.ErrorIs(t, err, ErrNotFound)
}

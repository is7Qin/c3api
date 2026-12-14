// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// 回填工具的**纯计算面**用例（不连库）：窗口区间、保留期钳制、小时对齐。
//
// 真库行为（分区预建 / advisory lock / watermark 不变 / 幂等）在
// backfill_pg_test.go；这里钉的是「即使 DB 全绿也可能算错」的那部分：`-days` 被
// 保留期压住、`to` 取整点（不写部分小时桶）、窗口数 = 天数 × 24。

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/config"
)

// planConfig 构造只含保留期的最小配置（其余字段与本工具无关）。
func planConfig(logRetention, statsRetention int) *config.Config {
	return &config.Config{
		Usage: config.UsageConfig{
			LogRetentionDays:   logRetention,
			StatsRetentionDays: statsRetention,
		},
	}
}

// TestBuildPlanClampsToRetention `-days` 钳制到 min(两个保留期)，且 0（= 不删除）
// 不参与钳制。
func TestBuildPlanClampsToRetention(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 42, 17, 0, time.UTC)

	cases := []struct {
		name           string
		days           int
		logRetention   int
		statsRetention int
		wantDays       int
	}{
		{"请求小于两个保留期 ⇒ 原样", 7, 30, 180, 7},
		{"被 usage_logs 保留期压住", 90, 30, 180, 30},
		{"被 stats 保留期压住", 400, 365, 180, 180},
		{"两保留期都小 ⇒ 取更小", 90, 10, 20, 10},
		{"log 保留期 0（不删除）不参与钳制", 90, 0, 180, 90},
		{"stats 保留期 0（不删除）不参与钳制", 90, 30, 0, 30},
		{"两保留期都 0 ⇒ 不钳制", 30, 0, 0, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := buildPlan(planConfig(tc.logRetention, tc.statsRetention), tc.days, now)
			require.NoError(t, err)
			require.Equal(t, tc.wantDays, plan.Days, "实际回填天数必须是被钳制后的值")
			require.Equal(t, tc.wantDays*24, plan.Windows(), "窗口数 = 天数 × 24（每小时一个）")
		})
	}
}

// TestBuildPlanHourAligned `to` 取**当前整点**（不写部分小时桶），`from` 同样是
// 整点，且 `Start` 保留原始时钟（watermark 初始化基准 = Start − lag）。
func TestBuildPlanHourAligned(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 42, 17, 123456789, time.UTC)
	plan, err := buildPlan(planConfig(30, 180), 3, now)
	require.NoError(t, err)

	require.Equal(t, time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC), plan.To,
		"to 必须是当前整点（14:42 的那一小时还没写完，不许回填出部分桶）")
	require.Equal(t, time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC), plan.From,
		"from = to − days（小时对齐）")
	require.Equal(t, now, plan.Start, "Start 保留原始时钟（watermark 初始化用 Start − lag）")
	require.Equal(t, 72, plan.Windows())
}

// TestBuildPlanRejectsNonPositiveDays `-days <= 0` 是参数错误（不是"回填 0 天"）。
func TestBuildPlanRejectsNonPositiveDays(t *testing.T) {
	for _, days := range []int{0, -1} {
		_, err := buildPlan(planConfig(30, 180), days, time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
		require.Error(t, err, "days=%d 必须报错", days)
	}
}

// TestBackfillWatermarkLagMatchesWorker 零水位初始化的滞后必须与 stats-agg worker
// 同量级：两者差一个数量级会让「worker 首轮初始化」和「回填初始化」写出不同的
// 起点，而水位只该有**一个**语义。
//
// 这里只钉一个区间（不许是 0、不许超过 worker 的追赶上限 1h），不复制 worker 的
// 常量值——那份常量在 internal/usage 里是未导出的，且不在本单允许改动的路径里。
func TestBackfillWatermarkLagMatchesWorker(t *testing.T) {
	require.Positive(t, backfillWatermarkLag, "滞后必须 > 0：now 本身会让在途行永久落在水位之下")
	require.LessOrEqual(t, backfillWatermarkLag, time.Hour,
		"滞后不得超过 worker 的单周期追赶上限（1h）——否则初始化那一刻起就要追上一小时")
}

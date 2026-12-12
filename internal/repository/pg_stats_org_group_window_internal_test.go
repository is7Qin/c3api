// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// pg_stats_org_group_window_internal_test.go P5 复验（rev3-perf）G3 addendum 的门禁：
//
// # 缺陷形态
//
// by-group 默认读面 `ORDER BY group_id LIMIT 100`（`domain.OrgMaxGroups`（=100））。授予是
// **替换语义** ⇒ 180 天窗口内历史 group_id 可以累积 >100。若服务层把「截断后返回的
// 100 行各自相加」当窗口总额，总额会**静默偏小**（用户看到的「分组用量合计」对不上
// 「组织总量」），且响应没有 truncated 标记 —— 与 K17「不静默裁剪」是同一类风险。
//
// # 正确形态（本用例钉住）
//
// 一次查询、一趟扫描：6 个测量列用窗口函数 `SUM(SUM(x)) OVER ()` 在 LIMIT **之前**
// 求和，`count(*) OVER ()` 求分组总数 ⇒ `OrgUsageByGroup` 的第三个返回值是**精确**
// 窗口总量 + `TotalGroups`，与 `len(groups)` 无关。
//
// 变异（把 SQL 的窗口函数列删掉/在服务层改用截断行求和）⇒ 本用例的 cost/requests
// 断言与服务层的 truncated 断言都会红（报告 §G3 有真红输出）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOrgUsageByGroupWindowTotalExactBeyondLimit 造 **120 个不同分组**的真实桶行
// （跨 30 天窗口，模拟「授予替换 ⇒ 历史 group_id 累积超过结构性上限 100」）：
//
//   - `groups` 只返前 100（按 group_id 升序 LIMIT），
//   - `window.TotalGroups` = 120（LIMIT 之前的分组数），
//   - `window` 的 requests/cost = **120 组之和**（不是前 100 组之和）。
func TestOrgUsageByGroupWindowTotalExactBeyondLimit(t *testing.T) {
	ctx := context.Background()
	repos, pool := p5StatsDB(t)

	const totalGroups = 120
	orgID, groupIDs := p5OrgAndGroups(t, repos, "p5-window-exact", totalGroups)
	require.Len(t, groupIDs, totalGroups)

	// 窗口 = 30 个 UTC 日（与 P5 报表缺省窗口同量级）：每天分量给 4 个分组，保证
	// 120 个分组都落在窗口内、且桶行跨多天（分区裁剪路径也覆盖）。
	dayA := p5SeedDay
	require.NoError(t, repos.EnsureUsageOrgGroupPartitions(ctx, dayA, dayA.AddDate(0, 0, 30)))

	// 每个分组一行：requests=1、cost=group 序号（1..120）⇒ 120 组之和 = 7260。
	_, err := pool.Exec(ctx, `INSERT INTO usage_org_group_hourly
		(org_id, bucket_time, group_id, request_count, error_count,
		 input_tokens, output_tokens, total_tokens, cost)
		SELECT $1::bigint,
		       $2::timestamptz + (g % 30 || ' days')::interval + interval '12 hours',
		       ($3::bigint[])[g], 1, 0, 0, 0, 0, g
		FROM generate_series(1, $4::int) AS g`,
		orgID, dayA, groupIDs, totalGroups)
	require.NoError(t, err)

	from, to := dayA, dayA.AddDate(0, 0, 30)
	daily, groups, window, err := repos.Stats.OrgUsageByGroup(ctx, orgID, from, to, 0)
	require.NoError(t, err)
	require.Empty(t, daily, "默认模式 daily 恒空（F2：不返回天×组全交叉）")
	require.Len(t, groups, 100, "LIMIT 100（防御性上界；历史分组累积 >100 时按 group_id 升序截断）")
	require.Equal(t, int64(totalGroups), window.TotalGroups,
		"TotalGroups = LIMIT **之前**的分组总数（120）；用 len(groups) 当总数会静默少算")
	require.Equal(t, int64(totalGroups), window.Requests,
		"窗口汇总 requests = 120 组之和（不是截断后 100 组之和）")
	require.Equal(t, int64(totalGroups*(totalGroups+1)/2), window.Cost,
		"窗口汇总 cost = Σ(cost=1..120) = 7260（截断后求和会得 Σ(1..100) = 5050）")

	// 截断后的行确实只是前 100 个（行为确定性：按 group_id 升序）。
	var truncatedSum int64
	for _, g := range groups {
		truncatedSum += g.Cost
	}
	require.Equal(t, int64(100*101/2), truncatedSum, "groups 每行是单组窗口汇总（cost = 该组序号）")

	// group_id 模式：窗口总量 = 该组日行之和，TotalGroups = 1。
	oneGroup := groupIDs[totalGroups-1]
	oneDaily, oneGroups, oneWindow, err := repos.Stats.OrgUsageByGroup(ctx, orgID, from, to, oneGroup)
	require.NoError(t, err)
	require.Len(t, oneDaily, 1, "该组窗口内只落 1 个 UTC 日桶")
	require.Len(t, oneGroups, 1)
	require.Equal(t, int64(1), oneWindow.TotalGroups, "group_id 模式的分组数 = 1")
	require.Equal(t, int64(totalGroups), oneWindow.Cost, "group_id 模式窗口总量 = 该组（序号 120）cost")
}

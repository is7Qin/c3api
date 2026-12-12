// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package server

// P5 整支设计评审（2026-12-12）的**合并前裁决项 G1**：spec §9.2 owner 行声明
// `GET /api/user/org/usage/by-group`，但交付面只有 admin 版 ⇒ owner 拿不到「分组×按天」
// 序列，而 spec / §12-P5 把它当通用能力。本用例钉住修复后的两件事：
//
//  1. **端点真的可达且同能力**：owner 走真实 `server.NewServer` 路由拿到 200 + 完整
//     契约键集（默认按组聚合模式与 `?group_id=` 逐日模式都覆盖）；
//  2. **与 admin 端点同数据对拍**：两端是**同一个 service 内核**（组织 id 一个来自
//     OrgScope、一个来自 path），同一份真库桶行必须回出**逐字段相等**的
//     groups/daily/汇总。`from`/`to` 各自是请求时刻（窗口边界随请求变化），不参与对拍。
//
// 为什么在 server 包：handler/org 的 router_test 直调 `orgapi.Router(...)` 绕过挂载层；
// 本用例的装配是生产形态（真 server 路由 + 真生成包 + 真实鉴权中间件 + 真库）。
// 为什么需要 admin 版在同一 fixture 里：对拍必须两侧都走**真实路由**（不是直调 service），
// 否则测不到「owner 端点的组织 id 真的来自 OrgScope」这一半语义。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// adminByGroupURL 管理面 by-group 路径（相对 admin BaseURL 的 spec 相对路径，
// served = /api/admin + 本路径）。
func adminByGroupURL(orgID int64, query string) string {
	return fmt.Sprintf("/api/admin/organizations/%d/usage/by-group%s", orgID, query)
}

// withoutWindowBounds 去掉响应里的窗口边界（`from`/`to` = 各自请求时刻，两端天然不同），
// 其余字段逐字段对拍。
func withoutWindowBounds(t *testing.T, rec *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	body := jsonObject(t, rec)
	delete(body, "from")
	delete(body, "to")
	return body
}

// seedByGroupBuckets 造两个真实分组 + 各一小时的桶行（窗口 days=30 必含）。
//
// 直接写 `usage_org_group_hourly`（读面的事实来源）：本用例的主语是**读面契约**，
// 写侧（stats-agg 三桶同事务）已有独立门禁（TestOrgGroupHourlyAggregateIdempotent 等）。
// 桶时间取「当前整点 − 1h」⇒ UTC 日 = 今天，落在 [now−30d, now) 窗口内。
func seedByGroupBuckets(t *testing.T, f *orgRouteFixture) (groupA, groupB int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	require.NoError(t, f.repos.EnsureUsageOrgGroupPartitions(ctx, day, day.AddDate(0, 0, 1)))
	groupA = createRouteGroup(t, f, "parity-a")
	groupB = createRouteGroup(t, f, "parity-b")
	bucket := now.Truncate(time.Hour).Add(-time.Hour)
	_, err := f.pool.Exec(ctx, `INSERT INTO usage_org_group_hourly
		(org_id, bucket_time, group_id, request_count, error_count,
		 input_tokens, output_tokens, total_tokens, cost)
		VALUES ($1, $2::timestamptz, $3, 3, 1, 100, 20, 120, 7),
		       ($1, $2::timestamptz, $4, 5, 0, 200, 40, 240, 11)`,
		f.orgID, bucket, groupA, groupB)
	require.NoError(t, err, "写 by-group 桶行（两个真实分组，窗口内）")
	return groupA, groupB
}

// createRouteGroup 建一个真实分组（usage_org_group_hourly.group_id 的外键目标）。
func createRouteGroup(t *testing.T, f *orgRouteFixture, name string) int64 {
	t.Helper()
	g, err := f.repos.Groups.CreateGroup(context.Background(), &domain.Group{
		Name:            name,
		Visibility:      domain.GroupVisibilityPrivate,
		PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	return g.ID
}

// TestOrgUsageByGroupOwnerAdminParity G1 验收：owner 端点存在、可达、与 admin 同数据。
func TestOrgUsageByGroupOwnerAdminParity(t *testing.T) {
	f := newOrgRouteFixture(t)
	groupA, groupB := seedByGroupBuckets(t, f)

	// —— 默认模式（按组聚合）：owner 200 且与 admin 逐字段相等 ——
	ownerRec := f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=30", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, ownerRec.Code, "owner by-group: %s", ownerRec.Body.String())
	adminRec := f.do(t, http.MethodGet, adminByGroupURL(f.orgID, "?days=30"), f.adminTok, nil)
	require.Equal(t, http.StatusOK, adminRec.Code, "admin by-group: %s", adminRec.Body.String())

	ownerBody := withoutWindowBounds(t, ownerRec)
	adminBody := withoutWindowBounds(t, adminRec)
	require.Equal(t, adminBody, ownerBody,
		"owner 与 admin 的 by-group 是同一 service 内核：除 from/to（各自请求时刻）外必须逐字段相等")

	var ownerReport struct {
		Days     int64 `json:"days"`
		GroupID  int64 `json:"group_id"`
		Requests int64 `json:"requests"`
		Cost     int64 `json:"cost"`
		Daily    []struct {
			GroupID int64 `json:"group_id"`
		} `json:"daily"`
		Groups []struct {
			GroupID  int64 `json:"group_id"`
			Requests int64 `json:"requests"`
			Cost     int64 `json:"cost"`
		} `json:"groups"`
	}
	require.NoError(t, json.Unmarshal(ownerRec.Body.Bytes(), &ownerReport))
	require.Equal(t, int64(30), ownerReport.Days)
	require.Zero(t, ownerReport.GroupID, "默认模式 group_id = 0（未请求按天序列）")
	require.Empty(t, ownerReport.Daily, "F2：默认模式不返回天×组全交叉")
	require.Len(t, ownerReport.Groups, 2, "两个真实分组各一行窗口汇总")
	byGroup := map[int64][2]int64{}
	for _, g := range ownerReport.Groups {
		byGroup[g.GroupID] = [2]int64{g.Requests, g.Cost}
	}
	require.Equal(t, [2]int64{3, 7}, byGroup[groupA], "组 A 窗口汇总 = 桶行原值")
	require.Equal(t, [2]int64{5, 11}, byGroup[groupB], "组 B 窗口汇总 = 桶行原值")
	require.Equal(t, int64(8), ownerReport.Requests, "窗口汇总 = 3+5")
	require.Equal(t, int64(18), ownerReport.Cost, "窗口汇总 = 7+11")

	// —— group_id 模式（该组逐日序列）：两端同样逐字段相等 ——
	ownerDaily := f.do(t, http.MethodGet,
		fmt.Sprintf("/api/user/org/usage/by-group?days=30&group_id=%d", groupA), f.ownerTok, nil)
	require.Equal(t, http.StatusOK, ownerDaily.Code, "owner by-group?group_id: %s", ownerDaily.Body.String())
	adminDaily := f.do(t, http.MethodGet,
		adminByGroupURL(f.orgID, fmt.Sprintf("?days=30&group_id=%d", groupA)), f.adminTok, nil)
	require.Equal(t, http.StatusOK, adminDaily.Code, "admin by-group?group_id: %s", adminDaily.Body.String())
	require.Equal(t, withoutWindowBounds(t, adminDaily), withoutWindowBounds(t, ownerDaily),
		"group_id 模式：owner 与 admin 的日序列也必须逐字段相等")

	var ownerOne struct {
		GroupID int64 `json:"group_id"`
		Cost    int64 `json:"cost"`
		Daily   []struct {
			GroupID int64 `json:"group_id"`
			Cost    int64 `json:"cost"`
		} `json:"daily"`
		Groups []struct {
			GroupID int64 `json:"group_id"`
		} `json:"groups"`
	}
	require.NoError(t, json.Unmarshal(ownerDaily.Body.Bytes(), &ownerOne))
	require.Equal(t, groupA, ownerOne.GroupID, "group_id 原样回显")
	require.Len(t, ownerOne.Daily, 1, "该组窗口内 1 个 UTC 日各一行（小时桶读时合成日）")
	require.Equal(t, groupA, ownerOne.Daily[0].GroupID, "日序列只含该组")
	require.Equal(t, int64(7), ownerOne.Daily[0].Cost)
	require.Equal(t, int64(7), ownerOne.Cost, "group_id 模式的窗口汇总 = 该组（不是全部组之和）")

	// —— 鉴权边界（真实 server 路由）：非 owner 404 / 未登录 401 ——
	memberRec := f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=30", f.memberTok, nil)
	require.Equal(t, http.StatusNotFound, memberRec.Code, "同组织 member 必须 404（整组 OrgScope）")
	requireJSONErrorEnvelope(t, memberRec, "越域 404 必须来自 org 中间件（JSON 信封）")
	anonRec := f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=30", "", nil)
	require.Equal(t, http.StatusUnauthorized, anonRec.Code, "未登录必须 401（RequireIdentity 先于 RequireOrgOwner）")

	// —— K17：owner 版同样按运行时保留期拒绝超限（400 + max_days） ——
	overRec := f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=31", f.ownerTok, nil)
	require.Equal(t, http.StatusBadRequest, overRec.Code, "days 超运行时上限 ⇒ 400：%s", overRec.Body.String())
	var errBody map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(overRec.Body.Bytes(), &errBody))
	var maxDays int
	require.NoError(t, json.Unmarshal(errBody["max_days"], &maxDays), "K17：400 必须回带 max_days")
	require.Equal(t, 30, maxDays, "max_days = 运行时 stats_retention_days（fixture 注入 30）")
}

// TestOrgUsageByGroupTruncationIsExplicit P5 复验（rev3-perf）G3 addendum 的端到端门：
// **120 个不同分组**（模拟「授予替换语义 ⇒ 窗口内历史 group_id 累积超过结构性上限
// 100」）⇒
//
//   - `groups` 返 100 条（LIMIT 有界，F2 不变）；
//   - `truncated=true` 且 `total_groups=120`（显式截断，禁止静默）；
//   - 窗口总额 = **120 组之和**（不是截断后 100 组之和）——变异：服务层改用截断行
//     求和，则 cost 断言（120 vs 100）立刻红；
//   - owner 与 admin 两端同数据对拍（同一 service 内核）。
//
// 组织用量端点（`/usage`）的分组列表同样显式：`groups_total` / `groups_truncated`。
func TestOrgUsageByGroupTruncationIsExplicit(t *testing.T) {
	f := newOrgRouteFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	// 窗口 [now-30d, now) 覆盖的日分区（reportFakeStore 之外的**真库**路径）。
	require.NoError(t, f.repos.EnsureUsageOrgGroupPartitions(ctx, day.AddDate(0, 0, -30), day.AddDate(0, 0, 1)))

	const totalGroups = 120
	ids := make([]int64, 0, totalGroups)
	for i := 0; i < totalGroups; i++ {
		ids = append(ids, createRouteGroup(t, f, fmt.Sprintf("trunc-g%d", i)))
	}
	bucket := now.Truncate(time.Hour).Add(-time.Hour)
	_, err := f.pool.Exec(ctx, `INSERT INTO usage_org_group_hourly
		(org_id, bucket_time, group_id, request_count, error_count,
		 input_tokens, output_tokens, total_tokens, cost)
		SELECT $1, $2::timestamptz, g, 1, 0, 0, 0, 0, 1
		FROM unnest($3::bigint[]) AS g`, f.orgID, bucket, ids)
	require.NoError(t, err, "120 个真实分组的窗口内桶行（每个 1 请求 / 成本 1）")

	type groupRow struct {
		GroupID  int64 `json:"group_id"`
		Requests int64 `json:"requests"`
		Cost     int64 `json:"cost"`
	}
	type byGroupReport struct {
		Requests    int64      `json:"requests"`
		Cost        int64      `json:"cost"`
		Groups      []groupRow `json:"groups"`
		TotalGroups int64      `json:"total_groups"`
		Truncated   bool       `json:"truncated"`
	}

	ownerRec := f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=30", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, ownerRec.Code, "owner by-group: %s", ownerRec.Body.String())
	var ownerReport byGroupReport
	require.NoError(t, json.Unmarshal(ownerRec.Body.Bytes(), &ownerReport))
	require.Len(t, ownerReport.Groups, 100, "F2：默认读面仍然有界（LIMIT 100）")
	require.Equal(t, int64(totalGroups), ownerReport.TotalGroups, "total_groups = LIMIT 之前的 120")
	require.True(t, ownerReport.Truncated, "120 > 100 ⇒ truncated=true（显式截断，禁止静默）")
	require.Equal(t, int64(totalGroups), ownerReport.Requests, "窗口 requests = 120 组之和")
	require.Equal(t, int64(totalGroups), ownerReport.Cost,
		"窗口 cost = 120 组之和（用截断后 100 组求和当总额 ⇒ 100 != 120，本断言必红）")
	var listedCost int64
	for _, g := range ownerReport.Groups {
		listedCost += g.Cost
	}
	require.Equal(t, int64(100), listedCost, "列表只含 100 组（各行 cost=1）——这是被截断的列表，不是总额")

	// admin 端点同数据对拍（同一 service 内核；include from/to 之外的字段）。
	adminRec := f.do(t, http.MethodGet, adminByGroupURL(f.orgID, "?days=30"), f.adminTok, nil)
	require.Equal(t, http.StatusOK, adminRec.Code, "admin by-group: %s", adminRec.Body.String())
	require.Equal(t, withoutWindowBounds(t, adminRec), withoutWindowBounds(t, ownerRec),
		"120 组截断场景下 owner 与 admin 的 by-group 仍必须逐字段相等")

	var adminReport byGroupReport
	require.NoError(t, json.Unmarshal(adminRec.Body.Bytes(), &adminReport))
	require.Equal(t, ownerReport.TotalGroups, adminReport.TotalGroups)
	require.Equal(t, ownerReport.Truncated, adminReport.Truncated)

	// group_id 模式不受 LIMIT 影响：单组序列，total_groups=1、truncated=false。
	oneRec := f.do(t, http.MethodGet,
		fmt.Sprintf("/api/user/org/usage/by-group?days=30&group_id=%d", ids[totalGroups-1]), f.ownerTok, nil)
	require.Equal(t, http.StatusOK, oneRec.Code, "owner by-group?group_id: %s", oneRec.Body.String())
	var oneReport byGroupReport
	require.NoError(t, json.Unmarshal(oneRec.Body.Bytes(), &oneReport))
	require.Equal(t, int64(1), oneReport.TotalGroups, "group_id 模式的分组数 = 1")
	require.False(t, oneReport.Truncated, "单组模式不可能截断")
	require.Equal(t, int64(1), oneReport.Cost, "该组窗口 cost = 1")

	// 组织用量端点（owner /usage）的分组列表同样**显式**：groups_total / groups_truncated。
	usageRec := f.do(t, http.MethodGet, "/api/user/org/usage?days=30", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, usageRec.Code, "owner usage: %s", usageRec.Body.String())
	var usageReport struct {
		Groups          []groupRow `json:"groups"`
		GroupsTotal     int64      `json:"groups_total"`
		GroupsTruncated bool       `json:"groups_truncated"`
	}
	require.NoError(t, json.Unmarshal(usageRec.Body.Bytes(), &usageReport))
	require.Len(t, usageReport.Groups, 100, "owner usage 的分组列表同样有界")
	require.Equal(t, int64(totalGroups), usageReport.GroupsTotal)
	require.True(t, usageReport.GroupsTruncated, "截断必须显式（禁止静默少列）")
}

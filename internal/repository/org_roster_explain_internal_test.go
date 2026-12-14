// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// roster 的**规模门**（P5 规模硬化 S1，P4 遗留缺陷的回归锚）：
// `ListOrgRoster` 的计划里**不得出现 usage_logs**。
//
// 为什么需要一条独立的计划门：P4 的 roster 查询带一个
// `LEFT JOIN (SELECT user_id, COUNT(*), SUM(cost) FROM usage_logs WHERE payer_kind='org'
// GROUP BY user_id)`，每次翻页聚合 30 天全部 org 请求（1k 成员 × 100 请求/天 ≈
// 300 万行/30d，30 个分区顺序扫描）。删掉它之后**行为**上只少了两个字段——任何
// 「字段值正确」的用例都不会红；只有计划门能钉住「这张 300 万行级分区表不在
// roster 的访问集合里」。
//
// 基座用 openAttemptChainDB（CloneEmpty + 版本化迁移 + 分区）：roster 需要
// org_members/users（迁移建表），而 ent 迁移基座（g0InternalDB）没有 org 表。
// 数据规模：seed 1200 行 usage（org + 个人各半）——若有人把子查询加回来，计划里一定
// 出现 usage_logs 分区；本门是「出现即红」，不依赖具体代价。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestOrgRosterPlanTouchesNoUsageLogs roster 的正式计划必须只访问
// org_members + users，**不得**出现 usage_logs（P5 S1）。
func TestOrgRosterPlanTouchesNoUsageLogs(t *testing.T) {
	ctx := context.Background()
	repos, pool := openAttemptChainDB(t)

	// 组织 + 两个 active 成员。
	owner, err := repos.CreateUser(ctx, &domain.User{
		Email: "roster-plan-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	member, err := repos.CreateUser(ctx, &domain.User{
		Email: "roster-plan-member@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, "roster-plan-org", owner.ID)
	require.NoError(t, err)
	_, err = repos.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, member.ID})
	require.NoError(t, err)

	// 1200 行 usage（600 org 付款 + 600 个人付款，落在当日分区）：若 roster 重新聚合
	// usage_logs，计划里必然出现该表的分区访问节点。
	now := time.Now().UTC()
	batch := make([]*domain.UsageLog, 0, 1200)
	for i := 0; i < 600; i++ {
		kind, payer := domain.PayerKindOrg, org.ID
		orgRow := &domain.UsageLog{
			RequestID:   "roster-plan-org-" + itoa(i),
			UserID:      member.ID,
			Model:       "gpt-4o",
			Format:      domain.FormatOpenAIChat,
			ErrorType:   domain.ErrNone,
			Cost:        100,
			PayerKind:   &kind,
			PayerID:     &payer,
			TotalTokens: 8,
			CreatedAt:   now.Add(-time.Duration(i) * time.Second),
		}
		personal := &domain.UsageLog{
			RequestID:   "roster-plan-personal-" + itoa(i),
			UserID:      member.ID,
			Model:       "gpt-4o",
			Format:      domain.FormatOpenAIChat,
			ErrorType:   domain.ErrNone,
			Cost:        50,
			TotalTokens: 8,
			CreatedAt:   now.Add(-time.Duration(i) * time.Second),
		}
		batch = append(batch, orgRow, personal)
	}
	require.NoError(t, repos.Usages.InsertBatch(ctx, batch))
	_, err = pool.Exec(ctx, `ANALYZE usage_logs`)
	require.NoError(t, err)

	// EXPLAIN 与生产执行同形（args = orgID, limit, offset, q 模式；org-admin-completeness
	// S3 起 roster 多一个 email 子串参数 —— nil = 不过滤，即最常见的翻页形态）。
	// 计划门的判据不因 shape 变化而放宽：两种形态（带 q / 不带 q）都不得出现 usage_logs。
	var planJSON string
	require.NoError(t, pool.QueryRow(ctx,
		`EXPLAIN (FORMAT JSON) `+orgRosterSQL, org.ID, 100, 0, nil).Scan(&planJSON))
	var plan []struct {
		Plan *reportPlanNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(planJSON), &plan))
	require.Len(t, plan, 1)

	var relations []string
	walkReportPlan(plan[0].Plan, func(n *reportPlanNode) {
		if n.RelationName != "" {
			relations = append(relations, n.RelationName)
		}
	})
	for _, rel := range relations {
		require.False(t, strings.HasPrefix(rel, "usage_logs"),
			"roster 计划**不得**触碰 usage_logs（P5 S1：用量走 30d 报表；计划里出现 %q ⇒ "+
				"P4 的全员用量聚合被加回来了）。计划：%s", rel, planJSON)
	}
	joined := strings.Join(relations, ",")
	require.Contains(t, joined, "org_members", "roster 必须读 org_members（计划：%s）", planJSON)
	require.Contains(t, joined, "users", "roster 必须 JOIN users 取 email（计划：%s）", planJSON)

	// 带 q 的形态：email 子串过滤只能落在 users 上（不得为它引入第二张明细表）。
	var filteredJSON string
	require.NoError(t, pool.QueryRow(ctx,
		`EXPLAIN (FORMAT JSON) `+orgRosterSQL, org.ID, 100, 0, orgSearchPattern("member@example")).Scan(&filteredJSON))
	var filtered []struct {
		Plan *reportPlanNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(filteredJSON), &filtered))
	require.Len(t, filtered, 1)
	var filteredRels []string
	walkReportPlan(filtered[0].Plan, func(n *reportPlanNode) {
		if n.RelationName != "" {
			filteredRels = append(filteredRels, n.RelationName)
		}
	})
	for _, rel := range filteredRels {
		require.False(t, strings.HasPrefix(rel, "usage_logs"),
			"带 q 的 roster 计划同样**不得**触碰 usage_logs（计划里出现 %q）。计划：%s", rel, filteredJSON)
	}
	require.Contains(t, strings.Join(filteredRels, ","), "users",
		"带 q 的 roster 必须读 users（email 过滤的唯一来源）：%s", filteredJSON)
}

// itoa 测试侧整数转字符串（避免为一行 import strconv）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

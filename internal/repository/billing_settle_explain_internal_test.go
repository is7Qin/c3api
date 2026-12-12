// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 结算车道取批的 EXPLAIN 门（spec 2026-12-12-org-shared-balance §4.6 测试项 5 / K13）：
// 两条用户车道的 batch 谓词加上 `payer_kind IS NULL` 正面白名单之后，取批计划**仍**
// 走 `usagelog_unbilled_id` 部分索引（(id) WHERE NOT billed），不得退化成对该分区的
// Seq Scan / 无序遍历——否则每窗口取批变成全扫描，模板父表 + 31 分区下是确定性回归。
//
// 判据是**差分**而非绝对值（本仓绝对 ns/代价门禁的教训，spec §11）：同一夹具下分别
// EXPLAIN「含白名单」与「BASE 语义镜像（删掉白名单）」两条语句，断言两者对 usage_logs
// 的访问签名**完全一致**，且真实语句（加白名单后）在有数据的当日分区上必须命中部分
// 索引的子分区索引。删白名单的行为侧白名单证据在 pg_usage_payer_test.go（两条车道
// 都不取 org 行），本门证明代价没退化。
//
// 内部包测试（package repository）：断言需要拿包内 SQL 常量本身（settleBalanceSQL /
// settleFefoSQL）。内部包不能 blank-import pgtest/pgrepo（import cycle：pgrepo →
// repository），基座复用同包 pg_billing_probe_internal_test.go 的 g0InternalDB。
//
// 数据规模：计划形态断言在空库/小表上是 flake（planner 选 Seq Scan 更便宜）。
// 夹具 = 2 万条已结算噪声（让 NOT billed 部分谓词真有选择性）+ 5000 条未结算行，
// 全部落在 seed 当日分区；其余分区为空。ANALYZE 后计划锁定（pg_cursor_test 同款纪律）。

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// settlePlanNode EXPLAIN JSON 计划节点（只取本门断言的字段）。
type settlePlanNode struct {
	NodeType     string            `json:"Node Type"`
	RelationName string            `json:"Relation Name"`
	IndexName    string            `json:"Index Name"`
	Filter       string            `json:"Filter"`
	IndexCond    string            `json:"Index Cond"`
	Plans        []*settlePlanNode `json:"Plans"`
}

func walkSettlePlan(n *settlePlanNode, visit func(*settlePlanNode)) {
	if n == nil {
		return
	}
	visit(n)
	for _, c := range n.Plans {
		walkSettlePlan(c, visit)
	}
}

// settlePlanIndexParent 把 EXPLAIN 报出的子分区索引名解析回父索引名（分区索引经
// pg_inherits 挂在父索引下；非分区索引回落到自身）。catalog 事实，非硬编码名字。
func settlePlanIndexParent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, indexName string) string {
	t.Helper()
	var parent string
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(pi.indexrelid::regclass::text, ci.indexrelid::regclass::text)
		FROM pg_index ci
		LEFT JOIN pg_inherits inh ON inh.inhrelid = ci.indexrelid
		LEFT JOIN pg_index pi ON pi.indexrelid = inh.inhparent
		WHERE ci.indexrelid = $1::regclass`, indexName).Scan(&parent))
	return parent
}

// explainSettleSQL 跑一次 `EXPLAIN (FORMAT JSON) <sql>`（参数 = [limit, k, bucket]，
// 与生产执行同形），返回：
//   - access：usage_logs 相关访问签名（node|relation|parent-index），排序后可直接比对；
//   - seqScan relations：计划里对 usage_logs 分区做 Seq Scan 的关系名；
//   - payerFilter：计划谓词里是否含 payer_kind（白名单是否真的进了正式计划）；
//   - planJSON：原文（断言失败时贴给人看）。
func explainSettleSQL(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sqlText string) (access []string, seqScan []string, payerFilter bool, planJSON string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+sqlText, 1000, 1, 0).Scan(&planJSON))
	var plan []struct {
		Plan *settlePlanNode `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(planJSON), &plan))
	require.Len(t, plan, 1)

	walkSettlePlan(plan[0].Plan, func(n *settlePlanNode) {
		if strings.Contains(n.Filter, "payer_kind") || strings.Contains(n.IndexCond, "payer_kind") {
			payerFilter = true
		}
		if !strings.HasPrefix(n.RelationName, "usage_logs") {
			return
		}
		key := "relation=" + n.RelationName
		if n.NodeType == "Seq Scan" {
			seqScan = append(seqScan, n.RelationName)
		}
		if n.IndexName != "" {
			key += "|parent-index=" + settlePlanIndexParent(t, ctx, pool, n.IndexName)
		}
		access = append(access, n.NodeType+"|"+key)
	})
	sort.Strings(access)
	sort.Strings(seqScan)
	return access, seqScan, payerFilter, planJSON
}

// TestSettleLaneBatchPlanUsesUnbilledPartialIndex 两条用户车道的 batch 取批访问路径
// 加白名单前后一致，且在有数区走 usagelog_unbilled_id 部分索引。
func TestSettleLaneBatchPlanUsesUnbilledPartialIndex(t *testing.T) {
	repos, pool := g0InternalDB(t)
	ctx := context.Background()
	seedAt := g0ProbeSeedTime

	// 已结算噪声 2 万行（部分谓词 NOT billed 的选择性来源）：billed=true 使其退出
	// 部分索引，落在 seed 当日分区内。
	_, err := pool.Exec(ctx, `INSERT INTO usage_logs
		(request_id, format, created_at, cost, billed)
		SELECT 'settle-plan-billed-' || g, 'openai-chat', $1::timestamptz - (g * interval '100 milliseconds'), 100, TRUE
		FROM generate_series(1, 20000) AS g`, seedAt)
	require.NoError(t, err)

	// 未结算行 5000（cost>0 → 进结算车道取批）；走生产写入面 InsertBatch（分块避开
	// PG 参数上限）。
	seedTime := seedAt.Add(-time.Minute)
	for start := 0; start < 5000; start += 500 {
		batch := make([]*domain.UsageLog, 0, 500)
		for i := start; i < start+500; i++ {
			batch = append(batch, &domain.UsageLog{
				RequestID: fmt.Sprintf("settle-plan-unbilled-%05d", i),
				Model:     "gpt-4o", Format: domain.FormatOpenAIChat,
				ErrorType: domain.ErrNone, Cost: 100,
				CreatedAt: seedTime.Add(-time.Duration(i) * time.Millisecond),
			})
		}
		require.NoError(t, repos.Usages.InsertBatch(ctx, batch))
	}
	_, err = pool.Exec(ctx, `ANALYZE usage_logs`)
	require.NoError(t, err)

	// 有数据的分区名（其余分区为空——空分区走 Seq Scan 是合法且零代价的计划，
	// 不能拿它当「退化」证据）。
	dataPartition := "usage_logs_" + seedAt.Format("20060102")

	for _, lane := range []struct{ name, sql string }{
		{"balance", settleBalanceSQL},
		{"fefo", settleFefoSQL},
	} {
		// BASE 语义镜像：只删掉白名单那一行（其余逐字不变），用来差分计划。
		beforeSQL := strings.Replace(lane.sql, "\n\t\tAND payer_kind IS NULL", "", 1)
		require.NotEqual(t, lane.sql, beforeSQL,
			"%s 车道的 batch 谓词必须真的含 payer_kind IS NULL 白名单（变异：删白名单 → 本断言先红）", lane.name)

		beforeAccess, beforeSeq, _, beforePlan := explainSettleSQL(t, ctx, pool, beforeSQL)
		afterAccess, afterSeq, payerFilter, afterPlan := explainSettleSQL(t, ctx, pool, lane.sql)

		// ① 加白名单不得改变对 usage_logs 的访问路径（差分门）。
		require.Equal(t, beforeAccess, afterAccess,
			"%s 车道：加 payer_kind IS NULL 后取批访问路径不得变化\nBASE 计划：%s\nHEAD 计划：%s",
			lane.name, beforePlan, afterPlan)

		// ② 有数分区必须走部分索引（不是 Seq Scan / 不是别的索引）。
		require.NotContains(t, afterSeq, dataPartition,
			"%s 车道取批不得对有 2.5 万行的当日分区做 Seq Scan（计划：%s）", lane.name, afterPlan)
		indexHits := 0
		for _, sig := range afterAccess {
			if strings.Contains(sig, "parent-index=usagelog_unbilled_id") {
				indexHits++
			}
		}
		require.Positive(t, indexHits,
			"%s 车道取批必须命中 usagelog_unbilled_id 部分索引（计划：%s）", lane.name, afterPlan)

		// ③ 白名单真的进了正式计划谓词（不是被优化掉的死条件）。
		require.True(t, payerFilter,
			"%s 车道的正式计划必须含 payer_kind 白名单谓词（计划：%s）", lane.name, afterPlan)
		require.Equal(t, beforeSeq, afterSeq,
			"%s 车道：加白名单不得新增 Seq Scan（BASE %v / HEAD %v）", lane.name, beforeSeq, afterSeq)
	}
}

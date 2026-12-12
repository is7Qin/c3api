// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// org 车道语句的**形状门**（spec 2026-12-12-org-shared-balance §7.2、§11）：
//   - wallet_pre 必须 `FOR UPDATE`：计划树里必须有 LockRows 节点（去掉锁 ⇒ 红）。
//     这是假阳 settle_arrears 的唯一确定性门——终态钱包三值在加锁/不加锁两个变体
//     上完全相同（真库实测），行为断言无法区分；
//   - org 车道取批必须走 `usagelog_org_unbilled_id` 部分索引（关 seqscan 后计划
//     必须点名该索引；索引缺失/谓词漂移 ⇒ 计划退化 ⇒ 红）。
//
// 为什么用 EXPLAIN 而不是再次跑一遍结算：这两条都是**语句形状**不变量，行为测试
// 对它们的失败模式（EPQ 假阳、索引退化）没有鉴别力（前者不可观测、后者只是慢）。

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

func newSettleShapeConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), pgtest.Clone(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// explain 取一条语句的文本计划（参数按位置绑定；EXPLAIN 只计划不执行）。
func explain(t *testing.T, conn *pgx.Conn, sql string, args ...any) string {
	t.Helper()
	rows, err := conn.Query(context.Background(), "EXPLAIN (COSTS OFF) "+sql, args...)
	require.NoError(t, err)
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		b.WriteString(line)
		b.WriteString("\n")
	}
	require.NoError(t, rows.Err())
	return b.String()
}

// TestOrgSettleStatementLocksWalletRow wallet_pre 的 FOR UPDATE 必须在计划里体现为
// LockRows（spec §7.2 实测结论②：不加锁并发 credit 会造**假阳欠款流水**）。
func TestOrgSettleStatementLocksWalletRow(t *testing.T) {
	conn := newSettleShapeConn(t)
	plan := explain(t, conn, settleOrgSQL, 100, 1, 0)
	require.Contains(t, plan, "LockRows",
		"org 结算语句的 wallet_pre 必须 FOR UPDATE（计划里缺 LockRows = 读侧预取与 covered 不同源 ⇒ 并发 credit 下假阳 settle_arrears）：\n%s", plan)
	require.Contains(t, plan, "org_wallets", "wallet_pre 必须真的读 org_wallets")
	// covered 的 FROM 必须 JOIN wallet_pre（漏 JOIN = 42P01；计划里应有对 wallet_pre 的
	// 二次引用——这里只断言语句文本含该 JOIN：计划树对 CTE 的内联/物化会随统计变化）。
	require.Contains(t, settleOrgSQL, "FROM wallet_totals t JOIN wallet_pre p ON p.org_id = t.oid",
		"covered 的 FROM 必须 JOIN wallet_pre（漏 JOIN 会让 p 未定义 ⇒ 42P01，org 车道每次结算必败）")
}

// TestOrgLaneUsesPartialIndex org 车道取批必须走 usagelog_org_unbilled_id 部分索引。
// 关 seqscan 是把「有资格用索引」变成「必须用索引」的标准手法（数据量小时规划器
// 会偏好 seq scan，但那条计划在亿行库上不可接受）。
func TestOrgLaneUsesPartialIndex(t *testing.T) {
	conn := newSettleShapeConn(t)
	ctx := context.Background()
	_, err := conn.Exec(ctx, `SET enable_seqscan = off`)
	require.NoError(t, err)
	defer func() { _, _ = conn.Exec(ctx, `SET enable_seqscan = on`) }()

	// 分区父表的部分索引在计划里显示为**子分区索引**（名字由 PG 生成），所以先取
	// 父索引的全部子索引名，再断言计划用到了其中之一。
	rows, err := conn.Query(ctx, `
		SELECT c.relname
		  FROM pg_inherits i
		  JOIN pg_class p ON p.oid = i.inhparent
		  JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE p.relname = 'usagelog_org_unbilled_id'`)
	require.NoError(t, err)
	var children []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		children = append(children, name)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.NotEmpty(t, children, "父索引 usagelog_org_unbilled_id 必须有子分区索引（迁移 / 自举都要建）")

	batchSQL := `SELECT id, payer_id AS oid, user_id AS uid, cost FROM usage_logs
		WHERE NOT billed AND ` + billableSQL + ` AND cost > 0 AND payer_kind = 'org'
			AND payer_id % $1 = $2 ORDER BY id LIMIT $3`
	plan := explain(t, conn, batchSQL, 1, 0, 100)
	hit := false
	for _, name := range children {
		if strings.Contains(plan, name) {
			hit = true
			break
		}
	}
	require.True(t, hit,
		"org 车道取批必须命中 usagelog_org_unbilled_id 的子分区索引 %v（索引缺失/谓词漂移 ⇒ 亿行库全表扫）：\n%s",
		children, plan)
}

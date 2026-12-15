// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// 孤儿授信回收（spec temp-grant-reclaim W2 / W4 / W1 的错误面）：
//   - TestPGReclaimExpiredTempBalances：真 PG 行为——过期正额 → amount=0（COUNT(*)
//     不变、其余列原样）；未过期/永久/过期负额/零额**逐列原样**；返回行数 = 被置
//     零行数；第二次调用返回 0；batchLimit=2 分批可清完。
//   - TestPGReclaimErrorsDoNotLeakSQL：`batchLimit <= 0` 直接报错（不静默默认）；
//     错误只含 `reclaim expired temp balances:` 包装，**不含 SQL 文本/表名/参数**
//     （/ops 的 last_error 与日志直接消费它）。
//   - TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists：切片 D 的**前瞻门**
//     （W4）。必须用**已跑内嵌迁移的库**（`pgtest.CloneEmpty` + `migrate.Up`；
//     `CloneEmpty` 未迁移的空库 `to_regclass` 恒 NULL 会让门永不生效）：表不存在
//     ⇒ skip 并写明理由；存在 ⇒ 按**最终 SQL 值**断言 `NOT EXISTS` +
//     `subscription_cycles` + `settled_at IS NULL`。
//
// 为什么在内部测试包（`package repository`）而不是 `repository_test`：前瞻门要读
// 未导出的 `reclaimExpiredTempBalancesSQL` 的**值**（spec W4 要求按值断言，D 把排除
// 拆 const 拼接也不误红）。内部包不能 blank-import pgrepo（import cycle），因此这里
// 不用 `pgtest.Clone`（需要数据层钩子）——照 `wallet_plan_verify_test.go` 的
// `openWalletPlanDB`：`pgtest.CloneEmpty` + `migrate.Up` + `NewWithoutMigrate`。

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// newReclaimMigratedDB 空库 + 版本化迁移（与生产 `-migrate up` 同一路径：含 0001
// 的 temp_balances 形状与 0022 的 tempbalance_active_grant 部分索引）。
func newReclaimMigratedDB(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.CloneEmpty(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() }) // LIFO：先关 *sql.DB 再关池
	res, err := migrate.Up(ctx, db, migrate.UpOptions{AllowContract: true})
	require.NoError(t, err)
	require.NotZero(t, res.To, "空库必须真的应用了迁移（否则 temp_balances / 0022 索引都不存在）")
	repos, err := NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)
	return repos, pool
}

// tempBalanceRow temp_balances 的一整行（6 列全取——「逐列原样」判据的载体：
// 没有 updated_at 列，置 0 只允许改 amount，其余列必须逐字节不变）。
type tempBalanceRow struct {
	id        int64
	userID    int64
	amount    int64
	expiresAt sql.NullTime
	note      sql.NullString
	createdAt time.Time
}

// snapshotTempBalances 读全表（按 id 升序）：before/after 对比的唯一快照口径。
func snapshotTempBalances(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []tempBalanceRow {
	t.Helper()
	rows, err := pool.Query(ctx,
		`SELECT id, user_id, amount, expires_at, note, created_at FROM temp_balances ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var out []tempBalanceRow
	for rows.Next() {
		var r tempBalanceRow
		require.NoError(t, rows.Scan(&r.id, &r.userID, &r.amount, &r.expiresAt, &r.note, &r.createdAt))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

// insertTempBalance 造一行 temp_balances（expiresAt == nil → 永久；note 作类别标记）。
func insertTempBalance(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, amount int64, expiresAt *time.Time, note string) {
	t.Helper()
	_, err := pool.Exec(ctx,
		`INSERT INTO temp_balances (user_id, amount, expires_at, created_at, note) VALUES ($1, $2, $3, now(), $4)`,
		userID, amount, expiresAt, note)
	require.NoError(t, err, "temp_balances 夹具（amount=%d note=%s）", amount, note)
}

// countTempBalances 条件计数（谓词由调用方给常量字符串，不拼参数）。
func countTempBalances(t *testing.T, ctx context.Context, pool *pgxpool.Pool, where string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM temp_balances WHERE `+where, args...).Scan(&n))
	return n
}

// TestPGReclaimExpiredTempBalances W2：回收语句的 PG 行为。
func TestPGReclaimExpiredTempBalances(t *testing.T) {
	ctx := context.Background()
	repos, pool := newReclaimMigratedDB(t)

	_, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, password_hash, created_at, updated_at) VALUES (1, 'reclaim@example.com', 'reclaim-hash', now(), now())`)
	require.NoError(t, err)

	now := time.Now()
	hourAgo := now.Add(-time.Hour)
	twoHoursAgo := now.Add(-2 * time.Hour)
	halfHourAgo := now.Add(-30 * time.Minute)
	hourAhead := now.Add(time.Hour)

	// 夹具（9 行）：3 行过期正额（目标）+ 6 行非目标（未过期正额/永久/过期负额/
	// 过期零额/未过期零额/未过期负额）——非目标必须**逐列原样**。
	insertTempBalance(t, ctx, pool, 1, 500, &hourAgo, "expired-positive")
	insertTempBalance(t, ctx, pool, 1, 700, &twoHoursAgo, "expired-positive")
	insertTempBalance(t, ctx, pool, 1, 1, &halfHourAgo, "expired-positive")
	insertTempBalance(t, ctx, pool, 1, 1000, &hourAhead, "in-use-positive")
	insertTempBalance(t, ctx, pool, 1, 900, nil, "permanent-positive")
	insertTempBalance(t, ctx, pool, 1, -200, &hourAgo, "expired-negative")
	insertTempBalance(t, ctx, pool, 1, 0, &hourAgo, "expired-zero")
	insertTempBalance(t, ctx, pool, 1, 0, &hourAhead, "in-use-zero")
	insertTempBalance(t, ctx, pool, 1, -50, &hourAhead, "in-use-negative")

	before := snapshotTempBalances(t, ctx, pool)
	require.Len(t, before, 9, "夹具行数")
	countBefore := len(before)

	n, err := repos.ReclaimExpiredTempBalances(ctx, 5000)
	require.NoError(t, err)
	require.EqualValues(t, 3, n, "返回行数 = 被置零的过期正额行数（3 行）")

	after := snapshotTempBalances(t, ctx, pool)
	require.Len(t, after, countBefore, "回收只置 0、不删行：COUNT(*) 不变")
	for i, b := range before {
		a := after[i]
		require.Equal(t, b.id, a.id, "行集不变（按 id 升序对齐）")
		require.Equal(t, b.userID, a.userID)
		require.Equal(t, b.expiresAt, a.expiresAt, "expires_at 原样（不提前/延后到期）")
		require.Equal(t, b.note, a.note)
		require.True(t, b.createdAt.Equal(a.createdAt), "created_at 原样")
		if b.note.String == "expired-positive" {
			require.Zero(t, a.amount, "过期正额行必须被置 0（id=%d）", b.id)
			continue
		}
		require.Equal(t, b.amount, a.amount, "非目标行 amount 必须原样（note=%s id=%d）", b.note.String, b.id)
	}

	// 目标集合收敛：过期正额行剩 0；非目标逐类计数原样。
	require.Zero(t, countTempBalances(t, ctx, pool, `amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`),
		"回收后不得再有「过期正额」行")
	require.EqualValues(t, 1, countTempBalances(t, ctx, pool, `amount > 0 AND expires_at > now()`), "未过期正额原样")
	require.EqualValues(t, 1, countTempBalances(t, ctx, pool, `amount > 0 AND expires_at IS NULL`), "永久正额原样")
	require.EqualValues(t, 2, countTempBalances(t, ctx, pool, `amount < 0`), "负额行原样（不倒扣）")
	require.EqualValues(t, 5, countTempBalances(t, ctx, pool, `amount = 0`), "2 行原零额原样 + 3 行被置 0")

	// 幂等：已置 0 的行不再命中 amount > 0，第二次调用返回 0。
	n2, err := repos.ReclaimExpiredTempBalances(ctx, 5000)
	require.NoError(t, err)
	require.Zero(t, n2, "重跑必须返回 0（幂等收敛）")

	// batchLimit=2：首次只动 ≤2 行、循环可清完（每批返回 = 实际置零行数）。
	for i := range 5 {
		insertTempBalance(t, ctx, pool, 1, 300+int64(i), &hourAgo, "batch")
	}
	require.EqualValues(t, 5, countTempBalances(t, ctx, pool,
		`amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`), "分批夹具：5 行过期正额")
	for _, want := range []int64{2, 2, 1, 0} {
		got, callErr := repos.ReclaimExpiredTempBalances(ctx, 2)
		require.NoError(t, callErr)
		require.EqualValues(t, want, got, "batchLimit=2 时每批返回 = 实际置零行数（≤2）")
		require.LessOrEqual(t, got, int64(2), "单批不得越过 batchLimit")
	}
	require.Zero(t, countTempBalances(t, ctx, pool,
		`amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`), "分批循环后过期正额清零")
}

// TestPGReclaimErrorsDoNotLeakSQL：batchLimit <= 0 直接报错（不静默默认）；错误只含
// 固定包装前缀，不含 SQL 文本 / 表名 / 参数（/ops 的 last_error 与日志直接消费它）。
func TestPGReclaimErrorsDoNotLeakSQL(t *testing.T) {
	ctx := context.Background()
	repos, _ := newReclaimMigratedDB(t)
	const prefix = "reclaim expired temp balances: "

	for _, limit := range []int{0, -1} {
		n, err := repos.ReclaimExpiredTempBalances(ctx, limit)
		require.Error(t, err, "batchLimit=%d 必须报错（不静默默认）", limit)
		require.Zero(t, n)
		require.True(t, strings.HasPrefix(err.Error(), prefix), "错误必须带统一包装前缀：%v", err)
		require.NotContains(t, err.Error(), "UPDATE", "错误不得含 SQL 文本")
		require.NotContains(t, err.Error(), "temp_balances", "错误不得含表名")
		require.NotContains(t, err.Error(), "SELECT", "错误不得含 SQL 文本")
	}

	// 驱动面错误（ctx 已取消）：同样只包前缀，不透出 SQL/参数。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	n, err := repos.ReclaimExpiredTempBalances(canceled, 5000)
	require.Error(t, err, "已取消的 ctx 必须返回错误")
	require.Zero(t, n)
	require.True(t, strings.HasPrefix(err.Error(), prefix), "驱动错误也必须带统一包装前缀：%v", err)
	require.NotContains(t, err.Error(), "UPDATE", "错误不得含 SQL 文本")
	require.NotContains(t, err.Error(), "temp_balances", "错误不得含表名")
	require.NotContains(t, err.Error(), "LIMIT", "错误不得含 SQL 文本/参数")
}

// TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists W4：切片 D 的**前瞻门**。
//
// `subscription_cycles` 在切片 D 的 `0023_subscription_core` 才建（设计 §6.1/§7.3）。
// 表不存在时本门 skip（记理由）：D 之前没有 cycle 行，`NOT EXISTS(未收口周期)` 恒真，
// 回收所有过期正额行 = 正确行为。**表一出现（D 落地），本门自动生效**：最终 SQL 值
// 必须同时含 `NOT EXISTS` / `subscription_cycles` / `settled_at IS NULL`——否则收口
// 要读剩余额做 `unused_amount` 报表快照时会被回收器抢跑零化（设计 §7.4 / F5）。
//
// 必须用**已跑内嵌迁移**的库（`CloneEmpty` + `migrate.Up`）：未迁移空库 `to_regclass`
// 恒 NULL，门会永不生效（假绿）。
func TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists(t *testing.T) {
	ctx := context.Background()
	_, pool := newReclaimMigratedDB(t)

	var reg sql.NullString
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('public.subscription_cycles')::text`).Scan(&reg),
		"to_regclass 探测（已迁移库）")
	if !reg.Valid || reg.String == "" {
		t.Skip("subscription_cycles 表尚不存在（切片 D 的 0023_subscription_core 未落地）：" +
			"NOT EXISTS(未收口周期) 排除恒真 ⇒ 回收所有过期正额行 = 正确行为；" +
			"切片 D 引入该表后本门自动生效，并要求 reclaimExpiredTempBalancesSQL 的最终值同时含 " +
			"NOT EXISTS / subscription_cycles / settled_at IS NULL")
	}

	sqlText := reclaimExpiredTempBalancesSQL
	require.Contains(t, sqlText, "NOT EXISTS",
		"subscription_cycles 已存在：回收语句必须排除「未收口周期认领」的授信行（设计 §7.4 / F5：收口要写 unused_amount 快照）")
	require.Contains(t, sqlText, "subscription_cycles",
		"排除必须引用 subscription_cycles（按 grant_temp_balance_id 关联）")
	require.Contains(t, sqlText, "settled_at IS NULL",
		"排除的未收口判据是 c.settled_at IS NULL（收口 = 打一个 settled_at）")
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// wallet-spendable W8：0022（tempbalance_active_grant 部分索引）的真实 PG 证据。
//   - up 到 head 后索引存在，形状 = `(user_id) INCLUDE (expires_at, amount) WHERE (amount > 0)`
//     且**非唯一**（同一用户允许持多笔授信）；
//   - 0001 声明的 temp_balances → users 外键原样在（0022 纯加对象，不动既有约束/索引）；
//   - down 只回滚 22：catalog **逐字节**回到 at0021、本索引消失、外键仍在；
//   - EXPLAIN 只做装载查询的性能观测（t.Logf，非断言——空表实测内层聚合走
//     Bitmap Index Scan on tempbalance_active_grant，行数本身不构成判据）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// walletLoadSQL 是 LoadWallets 的内层聚合（与 internal/repository/user_repo.go 的
// 冻结形状同源；0022 的索引为它服务）：过期判定在查询侧 expires_at 谓词里（now() 不是
// immutable，进不了索引谓词）。
const walletLoadSQL = `SELECT user_id, SUM(amount) FROM public.temp_balances
 WHERE amount > 0 AND (expires_at IS NULL OR expires_at > now()) GROUP BY user_id`

func TestWalletActiveGrantIndexUpDownPG(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	_, err := Up(ctx, db, UpOptions{Target: 21, AllowContract: true})
	require.NoError(t, err)
	at0021, err := Inspect(ctx, db)
	require.NoError(t, err)

	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	head, _ := Head()
	require.Equal(t, int64(22), head, "head 必须已前进到 22（0022 是本切片的唯一迁移）")

	// —— up 后形状：部分索引 + INCLUDE + 非唯一 ——
	var indexDef string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'tempbalance_active_grant'`).
		Scan(&indexDef))
	require.NotContains(t, indexDef, "UNIQUE", "必须是普通部分索引（唯一索引会拒绝同一用户多笔授信）")
	require.Contains(t, indexDef, "ON public.temp_balances USING btree (user_id) INCLUDE (expires_at, amount)",
		"索引列与 INCLUDE 覆盖列必须逐字（装载 SQL 的 user_id / expires_at / amount 三列免回表）")
	require.Contains(t, indexDef, "WHERE (amount > 0)",
		"部分谓词只含 amount > 0（now() 非 immutable，过期过滤在查询侧）")
	require.NotContains(t, indexDef, "expires_at >",
		"过期过滤不得进索引谓词（now() 不可索引；进了装载 SQL 就永远用不上这个索引）")

	var isUnique bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT i.indisunique FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE c.relname = 'tempbalance_active_grant'`).Scan(&isUnique))
	require.False(t, isUnique, "tempbalance_active_grant 必须非唯一")

	// —— 纯 expand：0001 的 temp_balances → users 外键与旧索引原样保留 ——
	var confdeltype string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&confdeltype), "temp_balances → users 外键必须仍在（0022 不动约束）")
	require.Equal(t, "a", confdeltype, "ON DELETE NO ACTION 原样保留（0022 不改外键行为）")
	require.True(t, relationExists(t, db, "tempbalance_user_id_expires_at"),
		"0001 的 (user_id, expires_at) 索引不得被 0022 删掉（纯 expand，不拆既有对象）")

	// —— EXPLAIN 观测（非断言）：空表实测内层聚合走 Bitmap Index Scan on
	// tempbalance_active_grant + Bitmap Heap Scan（过期过滤在查询侧 Filter）；只为把计划行
	// 打进日志 ——
	rows, err := db.QueryContext(ctx, "EXPLAIN "+walletLoadSQL)
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan = append(plan, line)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	t.Logf("EXPLAIN 钱包装载 SQL（空表）：%v", plan)

	// —— down 只回滚 22：索引消失、catalog 逐字节回到 at0021（外键/旧索引仍在） ——
	rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(22), rolled.Rolled[0].Version, "回滚的是 0022")
	require.False(t, relationExists(t, db, "tempbalance_active_grant"),
		"0022 的 down 必须删掉 tempbalance_active_grant")
	afterDown, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0021.Static, afterDown.Static,
		"0022 的 down 必须把 catalog 逐字节复原到 at0021（只删一条索引，不碰别的对象）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&confdeltype), "down 之后 temp_balances → users 外键仍必须在")
	require.Equal(t, "a", confdeltype)

	// —— 回滚后还能再升（expand 可重放）：索引回来、形状与 atHead 相同 ——
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)
	again, err := Inspect(ctx, db)
	require.NoError(t, err)
	var againDef string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'tempbalance_active_grant'`).
		Scan(&againDef))
	require.Equal(t, indexDef, againDef, "down → up 之后索引定义逐字相同（CREATE INDEX IF NOT EXISTS 幂等可重放）")
	want, err := Snapshot("0022")
	require.NoError(t, err)
	require.Equal(t, want.Static, again.Static,
		"回滚后重放到 head 的 catalog 必须与 0022 快照逐字节相等")
}

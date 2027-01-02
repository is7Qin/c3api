// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// subscription-contract 0024 的真实 PG 证据（spec §8 的 C24-1…C24-5/C24-7）。
//
//	up 段：head=24，外键动作真的变成 CASCADE（confdeltype='c'）、`orders` 上两条部分唯一
//	       与一条部分索引存在且谓词逐字；contract 闸门在**任何写入之前**拒绝裸 up。
//	行为：删用户级联清 `temp_balances`；一人一未决订阅单、一订阅一槽一段一未决单
//	       真的 23505（约束名有证据）；paid/closed 不占名额。
//	down 段：三条索引消失、外键动作回到 NO ACTION、catalog **逐字节**回到 at0023；
//	       up 之后还能重放（contract 可重复执行）。
//
// 为什么这些必须在真库上跑：`catalog.ExpandOnly` 与快照比对只能证明「形状文本变了」，
// 证明不了**谓词真的拦住重复行**、也证明不了**外键动作真的级联**——两者都是 PG 的
// 运行期语义。

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// seedSubscriptionContractFixture 建「1 个用户 + 1 个套餐 + 1 张活跃订阅」的最小夹具，
// 返回 userID/planID/subID。id 一律由 identity 发（显式写 id 不推进序列会撞主键）。
func seedSubscriptionContractFixture(t *testing.T, db *sql.DB, email string) (userID, planID, subID int64) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO public.users (email, password_hash, created_at, updated_at)
		 VALUES ($1, 'sub-contract-hash', now(), now()) RETURNING id`, email).Scan(&userID))
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO public.subscription_plans (name, period_kind, period_count, price, allowance)
VALUES ($1, 'days', 30, 0, 0) RETURNING id`, "plan-"+email).Scan(&planID))
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO public.subscriptions (user_id, plan_id, period_kind, period_count, price, allowance,
                                  status, source, started_at, period_start, period_end, anchor_day)
VALUES ($1, $2, 'days', 30, 0, 0, 'active', 'purchase', now(), now(),
        now() + interval '30 days', 1) RETURNING id`, userID, planID).Scan(&subID))
	return userID, planID, subID
}

// seedSubscriptionContractOrder 插一张订阅单（槽位可指定；status 由调用方给）。
func seedSubscriptionContractOrder(t *testing.T, db *sql.DB, no string, userID, subID int64,
	cycle, segment int, status string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, db.QueryRowContext(context.Background(), `
INSERT INTO public.orders (out_trade_no, user_id, provider, account_key, status, credit_milli,
                           pay_minor, currency, rate_micro, pay_type, created_at, expires_at,
                           kind, subscription_id, cycle_index, segment)
VALUES ($1, $2, 'alipay', 'k', $3, 0, 0, 'USD', 1000000, 'alipay', now(),
        now() + interval '30 minutes', 'subscription', $4, $5, $6) RETURNING id`,
		no, userID, status, subID, cycle, segment).Scan(&id))
	return id
}

// TestPGMigration0024ContractUpDown 是 0024 的 up/down 主证据（C24-1 / C24-5 / C24-7）。
func TestPGMigration0024ContractUpDown(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 先停在 23：0024 的 down 锚（运行期捕获，事后无法从快照重建）。
	_, err := Up(ctx, db, UpOptions{Target: 23, AllowContract: true})
	require.NoError(t, err)
	at0023, err := Inspect(ctx, db)
	require.NoError(t, err)
	var deltypeBefore string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&deltypeBefore))
	require.Equal(t, "a", deltypeBefore, "前提：0023 时外键仍是 NO ACTION（D9 的 CASCADE 属 0024）")

	// —— C24-7 反面：裸 up（不带 -allow-contract）必须被拒，且拒绝发生在任何写入之前 ——
	_, err = Up(ctx, db, UpOptions{})
	require.Error(t, err, "0024 是 contract：裸 up 必须被拒（helm 迁移 Job 正是这条路径）")
	require.Contains(t, err.Error(), "0024_subscription_contract",
		"拒绝信息必须点名被挡的 contract 版本")
	require.Contains(t, err.Error(), "-allow-contract", "拒绝信息必须给出唯一逃生口")
	ledger, err := Status(ctx, db)
	require.NoError(t, err)
	require.Len(t, ledger.Applied, migrationCountThrough(t, 23),
		"拒绝必须发生在写入之前：账本仍停在 23")
	require.Len(t, ledger.Pending, 6)
	require.Equal(t, int64(24), ledger.Pending[0].Version)
	require.Equal(t, int64(25), ledger.Pending[1].Version)
	require.Equal(t, int64(26), ledger.Pending[2].Version)
	require.Equal(t, int64(27), ledger.Pending[3].Version)
	require.Equal(t, int64(28), ledger.Pending[4].Version)
	require.Equal(t, int64(29), ledger.Pending[5].Version)

	// —— C24-7 正面：显式允许后单步应用 ——
	res, err := Up(ctx, db, UpOptions{Target: 24, AllowContract: true})
	require.NoError(t, err)
	require.Equal(t, int64(24), res.To)
	require.Len(t, res.Applied, 1, "从 0023 到 0024 只应用一条迁移")
	require.Equal(t, int64(24), res.Applied[0].Version)
	require.Equal(t, PhaseContract, res.Applied[0].Phase)

	// —— C24-1：外键动作 = CASCADE，且**行为**真的级联 ——
	var deltype string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&deltype))
	require.Equal(t, "c", deltype, "0024 必须把 temp_balances → users 改成 ON DELETE CASCADE（D9）")

	userID, _, subID := seedSubscriptionContractFixture(t, db, "sub-contract-cascade@example.com")
	// 授信行 + 订阅行都挂在同一个用户上：删用户必须同时清掉两者。
	_, err = db.ExecContext(ctx, `
INSERT INTO public.temp_balances (amount, note, created_at, user_id)
VALUES (1000, 'contract-cascade', now(), $1)`, userID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM public.users WHERE id = $1`, userID)
	require.NoError(t, err, "删用户必须成功（NO ACTION 外键会在这里 23503）")
	var balances, subs int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM public.temp_balances WHERE user_id = $1`, userID).Scan(&balances))
	require.Zero(t, balances, "删用户必须级联清掉 temp_balances（0024 的行为判据）")
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT count(*) FROM public.subscriptions WHERE id = $1`, subID).Scan(&subs))
	require.Zero(t, subs, "删用户必须级联清掉 subscriptions（0023 已是 CASCADE）")

	// —— down：只回滚 24 ⇒ 三条索引消失、外键回到 NO ACTION、catalog 逐字节回到 at0023 ——
	rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(24), rolled.Rolled[0].Version, "回滚的是 0024")
	require.Contains(t, rolled.SQL[0], "-- ROLLBACK DROPS:",
		"down 文件头必须带 ROLLBACK DROPS marker（CLI 靠它说明代价）")
	for _, index := range []string{
		"orders_one_pending_subscription_per_user",
		"orders_one_pending_segment",
		"orders_subscription_slot",
	} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			index).Scan(&exists), "0024 down 后索引 %s 不得还在", index)
		require.False(t, exists, "0024 的 down 必须删掉 %s", index)
	}
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&deltype))
	require.Equal(t, "a", deltype, "down 必须把 ON DELETE 改回 NO ACTION（0001 的形状）")
	afterDown, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0023.Static, afterDown.Static,
		"0024 的 down 必须把 catalog 逐字节复原到 at0023（DROP 三条索引 + 同名外键换回 NO ACTION）")

	// —— 回滚后还能再升（contract 可重复执行）——
	_, err = Up(ctx, db, UpOptions{Target: 24, AllowContract: true})
	require.NoError(t, err)
	again, err := Inspect(ctx, db)
	require.NoError(t, err)
	// 一次断言只问一件事：重升之后的 catalog 必须**逐字节**等于 0024 快照（down 里
	// 三条 DROP INDEX + 同名外键换回 NO ACTION，重升必须把它们全部还回来，attnum 不漂移）。
	// 不再复用上面「down 后 == at0023」那条（同一对变量比较两次不提供新信息）。
	want, err := Snapshot("0024")
	require.NoError(t, err)
	require.Equal(t, want.Static, again.Static,
		"down → up 之后必须逐字节回到 0024 快照（本迁移只建索引/换外键动作 ⇒ attnum 不漂移）")
}

// TestPGMigration0024OrderUniqueness 是两条部分唯一的**行为**证据（C24-2 / C24-3）：
// DB 必须自己拦住重复的未决订阅单，而不是只靠 service 的「锁订阅行 + 事务内查重」。
func TestPGMigration0024OrderUniqueness(t *testing.T) {
	ctx := context.Background()

	t.Run("一人一未决订阅单（跨订阅也拦）", func(t *testing.T) {
		db := newEmptyDB(t)
		_, err := Up(ctx, db, UpOptions{AllowContract: true})
		require.NoError(t, err)

		userID, planID, sub1 := seedSubscriptionContractFixture(t, db, "sub-contract-user@example.com")
		// 第二条订阅必须是**终态**（subscriptions_one_active_user 只允许一行活跃）——
		// 本用例要证明的正是「两个不同订阅各自的 pending 单也被 user 级唯一拦住」。
		var sub2 int64
		require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO public.subscriptions (user_id, plan_id, period_kind, period_count, price, allowance,
                                  status, source, started_at, period_start, period_end, anchor_day,
                                  canceled_at)
VALUES ($1, $2, 'days', 30, 0, 0, 'canceled', 'purchase', now(), now(),
        now() + interval '30 days', 1, now()) RETURNING id`, userID, planID).Scan(&sub2))

		seedSubscriptionContractOrder(t, db, "contract-user-1", userID, sub1, 0, 0, "pending")
		// 不同订阅 + 不同槽 ⇒ 只有 user 级唯一可能被违反。
		_, err = db.ExecContext(ctx, `
INSERT INTO public.orders (out_trade_no, user_id, provider, account_key, status, credit_milli,
                           pay_minor, currency, rate_micro, pay_type, created_at, expires_at,
                           kind, subscription_id, cycle_index, segment)
VALUES ('contract-user-2', $1, 'alipay', 'k', 'pending', 0, 0, 'USD', 1000000, 'alipay', now(),
        now() + interval '30 minutes', 'subscription', $2, 5, 0)`, userID, sub2)
		requirePGConstraint(t, err, "23505", "orders_one_pending_subscription_per_user",
			"同一用户的第二张未决订阅单必须被 orders_one_pending_subscription_per_user 拒绝")

		// paid / closed **不占名额**：谓词只覆盖 status='pending'。
		_, err = db.ExecContext(ctx,
			`UPDATE public.orders SET status = 'paid' WHERE out_trade_no = 'contract-user-1'`)
		require.NoError(t, err)
		seedSubscriptionContractOrder(t, db, "contract-user-2", userID, sub2, 5, 0, "pending")
		_, err = db.ExecContext(ctx, `
UPDATE public.orders SET status = 'closed' WHERE out_trade_no = 'contract-user-2'`)
		require.NoError(t, err)
		seedSubscriptionContractOrder(t, db, "contract-user-3", userID, sub2, 6, 0, "pending")

		var pending int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM public.orders
			  WHERE user_id = $1 AND kind = 'subscription' AND status = 'pending'`, userID).
			Scan(&pending))
		require.Equal(t, 1, pending, "paid/closed 行不进部分唯一谓词 ⇒ 只剩最新那张 pending")
		var total int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM public.orders WHERE user_id = $1`, userID).Scan(&total))
		require.Equal(t, 3, total, "历史行必须原样保留（唯一索引不删数据）")
	})

	t.Run("一订阅一槽一段一未决单（跨用户也拦）", func(t *testing.T) {
		db := newEmptyDB(t)
		_, err := Up(ctx, db, UpOptions{AllowContract: true})
		require.NoError(t, err)

		userA, _, sub := seedSubscriptionContractFixture(t, db, "sub-contract-slot-a@example.com")
		// 第二个用户：它的单挂在 A 的订阅上（历史脏数据的形态）⇒ 唯一性只看槽位，不看人。
		var userB int64
		require.NoError(t, db.QueryRowContext(ctx,
			`INSERT INTO public.users (email, password_hash, created_at, updated_at)
			 VALUES ('sub-contract-slot-b@example.com', 'hash', now(), now()) RETURNING id`).
			Scan(&userB))

		seedSubscriptionContractOrder(t, db, "contract-slot-a1", userA, sub, 1, 0, "pending")
		// B 自己**没有**别的 pending 单 ⇒ 只有槽级唯一可能被违反。
		_, err = db.ExecContext(ctx, `
INSERT INTO public.orders (out_trade_no, user_id, provider, account_key, status, credit_milli,
                           pay_minor, currency, rate_micro, pay_type, created_at, expires_at,
                           kind, subscription_id, cycle_index, segment)
VALUES ('contract-slot-b1', $1, 'alipay', 'k', 'pending', 0, 0, 'USD', 1000000, 'alipay', now(),
        now() + interval '30 minutes', 'subscription', $2, 1, 0)`, userB, sub)
		requirePGConstraint(t, err, "23505", "orders_one_pending_segment",
			"同槽同段的第二张未决单必须被 orders_one_pending_segment 拒绝（跨用户也拦）")

		// paid 行不占名额：同槽付款之后再落一张 pending 是合法的（sweep 的重试付款）。
		_, err = db.ExecContext(ctx,
			`UPDATE public.orders SET status = 'paid' WHERE out_trade_no = 'contract-slot-a1'`)
		require.NoError(t, err)
		var pendingAtSlot int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM public.orders
			  WHERE subscription_id = $1 AND cycle_index = 1 AND segment = 0 AND status = 'pending'`,
			sub).Scan(&pendingAtSlot))
		require.Zero(t, pendingAtSlot, "paid 之后同槽不再有未决单（唯一索引只覆盖 pending）")
		seedSubscriptionContractOrder(t, db, "contract-slot-a2", userA, sub, 1, 0, "pending")

		// 不同槽位 / 不同段**允许**（sweep 的首期单/续费单与升级段都在同一订阅上）。
		// 每步先关掉上一张 pending：user 级唯一只允许一张未决单，这里要单独验槽位维度。
		_, err = db.ExecContext(ctx,
			`UPDATE public.orders SET status = 'closed' WHERE status = 'pending'`)
		require.NoError(t, err)
		seedSubscriptionContractOrder(t, db, "contract-slot-a3", userA, sub, 2, 0, "pending")
		_, err = db.ExecContext(ctx,
			`UPDATE public.orders SET status = 'closed' WHERE status = 'pending'`)
		require.NoError(t, err)
		seedSubscriptionContractOrder(t, db, "contract-slot-a4", userA, sub, 1, 1, "pending")
	})
}

// TestPGMigration0024PartialIndex 钉住第 ③ 条**部分**索引（C24-4）：它必须带
// `subscription_id IS NOT NULL` 谓词（充值单不入索引），且真的能被同槽查询选中。
//
// 计划断言用 `enable_seqscan=off` + `EXPLAIN`：小表上 planner 会优先顺序扫描，
// 本用例要证明的是「这个索引可用」（谓词/列序与查询匹配），不是「它一定被选中」——
// 后者是容量问题（附录 C-2），不在迁移契约里。
func TestPGMigration0024PartialIndex(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	var indexdef string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'orders_subscription_slot'`).
		Scan(&indexdef))
	require.Contains(t, indexdef, "CREATE INDEX", "第 ③ 条是普通索引（非唯一）")
	require.NotContains(t, indexdef, "CREATE UNIQUE INDEX")
	require.Contains(t, indexdef,
		"WHERE (subscription_id IS NOT NULL)",
		"必须是部分索引：充值单（subscription_id IS NULL）不入索引")
	require.Contains(t, indexdef, "subscription_id, cycle_index, segment, status",
		"列序必须与 sweep 的同槽查询谓词一致（前三个等值 + status 补选择性）")

	// 两条部分唯一的谓词也逐字钉住（`pg_indexes` 渲染的是真实存储谓词）。
	for _, want := range []struct{ index, predicate string }{
		{"orders_one_pending_subscription_per_user",
			"WHERE ((kind = 'subscription'::text) AND ((status)::text = 'pending'::text))"},
		{"orders_one_pending_segment",
			"WHERE ((subscription_id IS NOT NULL) AND ((status)::text = 'pending'::text))"},
	} {
		var def string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1`,
			want.index).Scan(&def))
		require.Contains(t, def, "CREATE UNIQUE INDEX", "%s 必须是唯一索引", want.index)
		require.Contains(t, def, want.predicate, "%s 的部分谓词不对", want.index)
	}

	// 计划可用性：同槽同段的 paid 查询（sweep 的 `ListPaidOrdersForSlot`）。
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`)
	require.NoError(t, err)
	rows, err := tx.QueryContext(ctx, `
EXPLAIN SELECT id FROM public.orders
 WHERE subscription_id = 1000 AND cycle_index = 3 AND segment = 0
   AND kind = 'subscription' AND status = 'paid'`)
	require.NoError(t, err)
	defer rows.Close()
	var plan string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan += line + "\n"
	}
	require.NoError(t, rows.Err())
	require.Contains(t, plan, "orders_subscription_slot",
		"同槽查询必须能走第 ③ 条部分索引（列序/谓词与查询匹配）；实际计划：\n%s", plan)
}

// TestPGMigration0024DuplicatePendingOrders 是「历史重复数据」这条失败面的完整证据
// （spec §5 第 1 条：运维先清理；否则 up 报 23505 + DETAIL、事务回滚、库保持 0023）：
//
//	① 0023 上可以存在重复的未决单（用户级 + 槽级各一份）；
//	② 直接 up ⇒ 23505，错误里带**约束名**（可操作：运维知道该清哪一类），
//	   账本仍停在 23、三条索引一个都没建（整条迁移事务回滚）；
//	③ 跑 up 文件头的前置清理 SQL（关旧单、**不删行**）⇒ 再 up 成功，历史行全在。
func TestPGMigration0024DuplicatePendingOrders(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 23, AllowContract: true})
	require.NoError(t, err)

	// 用户级重复：A 有两张不同订阅的未决单（0023 上合法）。
	userA, _, subA1 := seedSubscriptionContractFixture(t, db, "sub-contract-dup-a@example.com")
	var planA, subA2 int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT plan_id FROM public.subscriptions WHERE id = $1`, subA1).Scan(&planA))
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO public.subscriptions (user_id, plan_id, period_kind, period_count, price, allowance,
                                  status, source, started_at, period_start, period_end, anchor_day,
                                  canceled_at)
VALUES ($1, $2, 'days', 30, 0, 0, 'canceled', 'purchase', now(), now(),
        now() + interval '30 days', 1, now()) RETURNING id`, userA, planA).Scan(&subA2))
	require.NoError(t, err)
	seedSubscriptionContractOrder(t, db, "contract-dup-a1", userA, subA1, 0, 0, "pending")
	seedSubscriptionContractOrder(t, db, "contract-dup-a2", userA, subA2, 5, 0, "pending")

	// 槽级重复：B/C 各挂一张同槽同段的未决单（同一订阅）。
	_, _, subB := seedSubscriptionContractFixture(t, db, "sub-contract-dup-b@example.com")
	var userC int64
	require.NoError(t, db.QueryRowContext(ctx,
		`INSERT INTO public.users (email, password_hash, created_at, updated_at)
		 VALUES ('sub-contract-dup-c@example.com', 'hash', now(), now()) RETURNING id`).Scan(&userC))
	var userB int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT user_id FROM public.subscriptions WHERE id = $1`, subB).Scan(&userB))
	seedSubscriptionContractOrder(t, db, "contract-dup-b1", userB, subB, 1, 0, "pending")
	seedSubscriptionContractOrder(t, db, "contract-dup-c1", userC, subB, 1, 0, "pending")

	// ② 直接 up ⇒ 用户级唯一先撞（索引创建顺序 = up 顺序）。
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.Error(t, err, "重复的未决订阅单必须让 0024 失败")
	require.Contains(t, err.Error(), "orders_one_pending_subscription_per_user",
		"失败信息必须点名约束（运维据此判断该清哪一类重复）：%v", err)
	// `runner.pgDetailHint` 把 PG 的 DETAIL 并进文案：`-migrate up` 的输出里必须能读到
	// 「哪个键重复」，否则运维只知道"建不出索引"（psql 里本来就有，CLI 里不能没有）。
	require.Contains(t, err.Error(), "DETAIL: Key (user_id)=",
		"失败信息必须带 DETAIL（可操作：指出重复的键）：%v", err)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "错误链必须保留 *pgconn.PgError（DETAIL/约束名的程序化入口）")
	require.Equal(t, "23505", pgErr.Code)

	ledger, err := Status(ctx, db)
	require.NoError(t, err)
	require.Len(t, ledger.Applied, migrationCountThrough(t, 23), "失败的 up 必须整体回滚：账本仍停在 23")
	require.Len(t, ledger.Pending, 6)
	require.Equal(t, int64(24), ledger.Pending[0].Version)
	require.Equal(t, int64(25), ledger.Pending[1].Version)
	require.Equal(t, int64(26), ledger.Pending[2].Version)
	require.Equal(t, int64(27), ledger.Pending[3].Version)
	require.Equal(t, int64(28), ledger.Pending[4].Version)
	require.Equal(t, int64(29), ledger.Pending[5].Version)
	for _, index := range []string{
		"orders_one_pending_subscription_per_user",
		"orders_one_pending_segment",
		"orders_subscription_slot",
	} {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1)`,
			index).Scan(&exists))
		require.False(t, exists, "整条迁移回滚 ⇒ 索引 %s 不得留下", index)
	}
	var deltype string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&deltype))
	require.Equal(t, "a", deltype, "整条迁移回滚 ⇒ 外键动作也不得改")

	// ③ 前置清理 SQL (a)：一人多张未决订阅单 ⇒ 关旧单（保留最新一张，不删行）。
	cleanupUsers := `UPDATE public.orders o SET status = 'closed'
 WHERE o.kind = 'subscription' AND o.status = 'pending'
   AND EXISTS (SELECT 1 FROM public.orders n
                WHERE n.kind = 'subscription' AND n.status = 'pending'
                  AND n.user_id = o.user_id AND n.id > o.id)`
	_, err = db.ExecContext(ctx, cleanupUsers)
	require.NoError(t, err)
	// 用户级过了之后轮到槽级：同一订阅同一槽仍有 B/C 两张 pending。
	_, err = Up(ctx, db, UpOptions{AllowContract: true})
	require.Error(t, err, "槽级重复仍必须让 0024 失败")
	require.Contains(t, err.Error(), "orders_one_pending_segment",
		"第二类重复必须点名槽级约束：%v", err)
	require.Contains(t, err.Error(), "DETAIL: Key (subscription_id, cycle_index, segment)=",
		"槽级重复的 DETAIL 必须指出三元组")

	// 前置清理 SQL (b)：同槽多张未决单 ⇒ 关旧单。
	cleanupSlots := `UPDATE public.orders o SET status = 'closed'
 WHERE o.kind = 'subscription' AND o.status = 'pending'
   AND o.subscription_id IS NOT NULL
   AND EXISTS (SELECT 1 FROM public.orders n
                WHERE n.kind = 'subscription' AND n.status = 'pending'
                  AND n.subscription_id = o.subscription_id
                  AND n.cycle_index IS NOT DISTINCT FROM o.cycle_index
                  AND n.segment IS NOT DISTINCT FROM o.segment
                  AND n.id > o.id)`
	_, err = db.ExecContext(ctx, cleanupSlots)
	require.NoError(t, err)
	res, err := Up(ctx, db, UpOptions{Target: 24, AllowContract: true})
	require.NoError(t, err, "清理之后 up 必须成功（历史行全在，只关单）")
	require.Equal(t, int64(24), res.To)

	// 清理**不删行**：四张历史单都还在（订单是财务事实），且各自只被关掉「较旧」的那张
	// （清理 SQL 的语义是「保留最新一张」——早 vs 晚由运维裁决，这里钉住它确实只关旧行）。
	for _, want := range []struct {
		no     string
		status string
	}{
		{"contract-dup-a1", "closed"},  // 用户级重复里较旧的那张
		{"contract-dup-a2", "pending"}, // 保留的最新一张
		{"contract-dup-b1", "closed"},  // 槽级重复里较旧的那张
		{"contract-dup-c1", "pending"}, // 保留的最新一张
	} {
		var status string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT status FROM public.orders WHERE out_trade_no = $1`, want.no).Scan(&status),
			"清理 SQL 不得删掉 %s", want.no)
		require.Equal(t, want.status, status, "%s 的清理结局", want.no)
	}
}

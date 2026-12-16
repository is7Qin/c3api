// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

// subscription-schema D1 的 W2：0023（订阅制地基）的真实 PG 证据。
//
//	up 段：head=23，四张表 + orders 四列落地，且**外键动作逐条对得上**
//	       （新表 CASCADE / orders.subscription_id SET NULL / 两个快照列**无** FK）；
//	       `temp_balances → users` 仍是 NO ACTION、orders 上**没有**新增 UNIQUE 索引
//	       （唯一性属 0024 的 contract 面）；
//	down 段：只回滚 23 ⇒ catalog **逐字节**回到 at0022、四表与 orders 四列消失。
//
// 为什么外键动作要单独钉：`catalog.ExpandOnly` 只把「既有表上的新 UNIQUE/EXCLUDE」
// 判成收紧，**看不见 FK 动作**——把 `subscriptions.user_id` 从 CASCADE 写成 NO ACTION
// 在两个方向上都是「新增对象」，指纹检查全绿，而 D9 的删用户路径会 23503。
// 同理 `subscription_cycles.group_id` / `grant_temp_balance_id` 一旦被加上 FK，历史
// 条款/审计行就会跟着组/授信的生死漂移（0023 up 文件头的不变量 ②）。
//
// 本用例只管**迁移形状**：raw SQL 读写（D2）由后续切片的 PG 用例证明。

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionCoreUpDownPG(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)

	// 先停在 22：0023 的 down 锚（运行期捕获，事后无法从快照重建 attnum 残影）。
	_, err := Up(ctx, db, UpOptions{Target: 22, AllowContract: true})
	require.NoError(t, err)
	at0022, err := Inspect(ctx, db)
	require.NoError(t, err)
	ordersUniqueBefore := countOrdersUniqueIndexes(t, db)
	require.Equal(t, 2, ordersUniqueBefore,
		"前提：0001 在 orders 上已有两条唯一索引（out_trade_no / redemption_code_id）")

	// 只升到 23（0024 是 contract：默认 `UpOptions` 会拒，且本用例的形状断言是 0023 的）。
	res, err := Up(ctx, db, UpOptions{Target: 23})
	require.NoError(t, err)
	require.Equal(t, int64(23), res.To, "0023 必须把库推到 23")
	require.Len(t, res.Applied, 1, "0023 是 0022 之后单独的一条 expand")
	require.Equal(t, int64(23), res.Applied[0].Version)

	// —— up 后形状：四张表 + orders 四列 ——
	for _, table := range []string{
		"subscription_plans", "subscriptions", "subscription_cycles", "subscription_events",
	} {
		require.True(t, relationExists(t, db, table), "0023 必须建 %s", table)
	}
	for _, col := range []string{"kind", "subscription_id", "cycle_index", "segment"} {
		require.True(t, relationColumnExists(t, db, "orders", col), "0023 必须给 orders 加 %s", col)
	}
	// kind 的默认值就是存量充值单的语义（0001〜0022 建立的旧行默认落 'topup'）。
	var kindDefault string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT column_default FROM information_schema.columns
		  WHERE table_schema = 'public' AND table_name = 'orders' AND column_name = 'kind'`).
		Scan(&kindDefault))
	require.Equal(t, "'topup'::text", kindDefault, "orders.kind 的默认值必须是 'topup'（存量行语义不变）")

	// —— FK 动作（confdeltype：a=NO ACTION, r=RESTRICT, c=CASCADE, n=SET NULL, d=SET DEFAULT）——
	for _, want := range []struct {
		constraint string
		deltype    string
		why        string
	}{
		{"subscriptions_user_fk", "c",
			"删用户必须级联清订阅（A25/D9）"},
		{"subscriptions_plan_fk", "a",
			"套餐只软删不硬删 ⇒ NO ACTION（文件头不变量 ①）"},
		{"subscriptions_group_fk", "n",
			"组硬删只断开关联，订阅本身仍在"},
		{"subscription_cycles_subscription_fk", "c",
			"删订阅必须级联清周期行"},
		{"subscription_cycles_plan_fk", "a",
			"套餐只软删不硬删 ⇒ NO ACTION（文件头不变量 ①）"},
		{"subscription_events_subscription_fk", "c",
			"删订阅必须级联清审计行"},
		{"subscription_plans_group_fk", "n",
			"组硬删只断开关联，套餐本身仍在"},
		{"orders_subscription_fk", "n",
			"删订阅时订单**保留**、只断开关联（订单是财务事实）"},
	} {
		var got string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT confdeltype::text FROM pg_constraint WHERE conname = $1`, want.constraint).
			Scan(&got), "0023 必须建外键 %s", want.constraint)
		require.Equal(t, want.deltype, got, "%s 的 ON DELETE 动作不对：%s", want.constraint, want.why)
	}

	// —— 两个「快照列」**不得**有外键（不变量 ②）——
	for _, col := range []struct{ table, column string }{
		{"subscription_cycles", "group_id"},
		{"subscription_cycles", "grant_temp_balance_id"},
	} {
		var fks int
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT count(*) FROM pg_constraint
			  WHERE contype = 'f' AND conrelid = ('public.' || $1)::regclass
			    AND conkey = ARRAY[(SELECT attnum FROM pg_attribute
			                          WHERE attrelid = ('public.' || $1)::regclass
			                            AND attname = $2)]::smallint[]`,
			col.table, col.column).Scan(&fks),
			"%s.%s 是条款/审计快照：不得建外键", col.table, col.column)
		require.Zero(t, fks, "%s.%s 不得有外键（快照列，硬删不得改写历史行）", col.table, col.column)
	}

	// —— 纯 expand：0001 的 temp_balances → users 外键与 orders 的唯一性都原样 ——
	var tempDeltype string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&tempDeltype))
	require.Equal(t, "a", tempDeltype,
		"temp_balances → users 必须仍是 NO ACTION（D9 的 CASCADE 属 0024 的 contract）")

	require.Equal(t, ordersUniqueBefore, countOrdersUniqueIndexes(t, db),
		"0023 不得在既有表 orders 上新增任何 UNIQUE 索引（那是 0024 的 contract 面：既有表上的新 UNIQUE 是 ExpandOnly 判定的 tightening）")

	// —— 部分唯一 / 索引语义 ——
	for _, want := range []struct {
		index     string
		unique    bool
		predicate string
	}{
		{"subscriptions_one_active_user", true, "(status = ANY"},
		{"subscription_cycles_slot_key", true, ""},
		{"subscription_cycles_order_id", true, "(order_id IS NOT NULL)"},
		{"subscriptions_status_period_end", false, ""},
		{"subscriptions_status_started_at", false, ""},
		{"subscription_cycles_plan_period_end", false, ""},
		{"subscription_cycles_grant_temp_balance_id", false, ""},
		{"subscription_events_subscription_created", false, ""},
		{"subscription_events_created_at", false, ""},
		{"orders_kind_status_created_at", false, ""},
	} {
		var indexdef string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1`,
			want.index).Scan(&indexdef), "0023 必须建索引 %s", want.index)
		if want.unique {
			require.Contains(t, indexdef, "CREATE UNIQUE INDEX", "%s 必须是唯一索引", want.index)
		} else {
			require.Contains(t, indexdef, "CREATE INDEX", "%s 必须是普通索引", want.index)
		}
		if want.predicate != "" {
			require.Contains(t, indexdef, want.predicate, "%s 的部分谓词不对", want.index)
		}
	}
	// 一人一活跃的谓词必须恰好是三个活跃态（pending 也算：排期未开始的订阅占名额）。
	var oneActivePredicate string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'subscriptions_one_active_user'`).
		Scan(&oneActivePredicate))
	require.Contains(t, oneActivePredicate, "'pending'")
	require.Contains(t, oneActivePredicate, "'active'")
	require.Contains(t, oneActivePredicate, "'grace'")
	require.NotContains(t, oneActivePredicate, "'expired'", "终态行不得占「一人一活跃」名额")
	require.NotContains(t, oneActivePredicate, "'canceled'", "终态行不得占「一人一活跃」名额")

	// —— nullable CHECK 真的在 DB 侧拒负值（0024 部分唯一的键，必须现在兜住）——
	execScript(t, db, `
INSERT INTO public.orders (out_trade_no, user_id, provider, account_key, status, credit_milli,
                           pay_minor, currency, rate_micro, pay_type, created_at, expires_at)
VALUES ('sub-core-neg', 0, 'p', 'k', 'pending', 0, 0, 'USD', 1000000, 'alipay', now(), now());
`)
	_, err = db.ExecContext(ctx,
		`UPDATE public.orders SET cycle_index = -1 WHERE out_trade_no = 'sub-core-neg'`)
	require.Error(t, err, "orders.cycle_index 的 nullable CHECK 必须拒负值")
	require.Contains(t, err.Error(), "orders_cycle_index_check")
	_, err = db.ExecContext(ctx,
		`UPDATE public.orders SET segment = -1 WHERE out_trade_no = 'sub-core-neg'`)
	require.Error(t, err, "orders.segment 的 nullable CHECK 必须拒负值")
	require.Contains(t, err.Error(), "orders_segment_check")
	// NULL 必须合法（既有充值单没有订阅槽位语义）。
	_, err = db.ExecContext(ctx,
		`UPDATE public.orders SET cycle_index = NULL, segment = NULL WHERE out_trade_no = 'sub-core-neg'`)
	require.NoError(t, err, "cycle_index/segment 必须可空")
	_, err = db.ExecContext(ctx,
		`UPDATE public.orders SET kind = 'refund' WHERE out_trade_no = 'sub-core-neg'`)
	require.Error(t, err, "orders.kind 的值域 CHECK 必须拒第三种取值")
	require.Contains(t, err.Error(), "orders_kind_check")

	// —— down：只回滚 23 ⇒ catalog 逐字节回到 at0022 ——
	rolled, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolled.Rolled, 1, "down 是单步的")
	require.Equal(t, int64(23), rolled.Rolled[0].Version, "回滚的是 0023")
	require.Contains(t, rolled.SQL[0], "-- ROLLBACK DROPS:",
		"down 文件头必须带 ROLLBACK DROPS marker（CLI 靠它说明代价）")
	for _, table := range []string{
		"subscription_plans", "subscriptions", "subscription_cycles", "subscription_events",
	} {
		require.False(t, relationExists(t, db, table), "0023 的 down 必须删掉 %s", table)
	}
	for _, col := range []string{"kind", "subscription_id", "cycle_index", "segment"} {
		require.False(t, relationColumnExists(t, db, "orders", col),
			"0023 的 down 必须删掉 orders.%s", col)
	}
	afterDown, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at0022.Static, afterDown.Static,
		"0023 的 down 必须把 catalog 逐字节复原到 at0022（DROP TABLE + DROP COLUMN + DROP INDEX）")
	// 既有对象一个都没动：temp_balances 的外键与 orders 的唯一性仍在。
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT confdeltype::text FROM pg_constraint WHERE conname = 'temp_balances_users_temp_balances'`).
		Scan(&tempDeltype))
	require.Equal(t, "a", tempDeltype, "down 不得改动 0001 的外键动作")

	// —— 回滚后还能再升（纯 expand 可重放）：形状与 head 相同 ——
	//
	// 只能做**归一化**比较：down 删掉了 orders 的 4 列，up 重加后它们拿到新 attnum
	// （22–25 → 26–29），`orders_kind_status_created_at` 的 indkey 随之漂移；catalog 指纹
	// 刻意含 attnum/indkey（`catalog.go` 的 Static），所以这里剥掉列位置字段按行集合比。
	_, err = Up(ctx, db, UpOptions{Target: 23})
	require.NoError(t, err)
	again, err := Inspect(ctx, db)
	require.NoError(t, err)
	want, err := Snapshot("0023")
	require.NoError(t, err)
	requireSameShapeIgnoringAttnum(t, want, again,
		"回滚后重放到 head 的 catalog 必须（忽略列位置）与 0023 快照相等")
	// 重放之后四张表与 orders 四列必须回来（形状比对之外的行为锚）。
	for _, table := range []string{
		"subscription_plans", "subscriptions", "subscription_cycles", "subscription_events",
	} {
		require.True(t, relationExists(t, db, table), "重放后 %s 必须回来", table)
	}
	for _, col := range []string{"kind", "subscription_id", "cycle_index", "segment"} {
		require.True(t, relationColumnExists(t, db, "orders", col), "重放后 orders.%s 必须回来", col)
	}
}

// TestSubscriptionCoreConstraintsRejectInvalidRows 是 0023 三条**结构闸门**的负向证据
// （正向形状由 TestSubscriptionCoreUpDownPG 证明）：必须由 DB 自己拦下行，而不是只靠 D2
// 的 Go 侧校验。断言方式与上面 orders 的 nullable CHECK 同型，但取 **SQLSTATE + 约束名**
// （只看错误文案会随 PG 版本/本地化漂移）：
//
//	subscriptions_one_active_user      同一 user 的第二个活跃订阅 ⇒ 23505
//	subscription_cycles_settled_check  只写 settled_at 不写 close_reason ⇒ 23514
//	subscription_events_action_shape   action='Bad-Action' ⇒ 23514
func TestSubscriptionCoreConstraintsRejectInvalidRows(t *testing.T) {
	ctx := context.Background()
	db := newEmptyDB(t)
	// 空库 → head（24）：`AllowContract` 放行 0001…0013 与 0024 三条 contract 条目
	// （本用例只验 0023 建的表上的约束；0024 只收紧 orders 与 temp_balances 的外键，
	// 不影响下面的夹具）。
	_, err := Up(ctx, db, UpOptions{AllowContract: true})
	require.NoError(t, err)

	// 夹具：1 user + 1 套餐 + 该 user 的 1 条活跃订阅。id 一律由 identity 发（显式写 id
	// 不推进序列，后面「不带 id」的插入就会撞主键，而不是撞目标约束）。
	execScript(t, db, `
INSERT INTO public.users (email, password_hash, created_at, updated_at)
VALUES ('sub-core-constraints@example.com', 'sub-core-hash', now(), now());
`)
	var userID, planID, subID int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT id FROM public.users WHERE email = 'sub-core-constraints@example.com'`).Scan(&userID))
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO public.subscription_plans (name, period_kind, period_count, price, allowance)
VALUES ('sub-core-constraints-plan', 'days', 30, 0, 0) RETURNING id`).Scan(&planID))
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO public.subscriptions (user_id, plan_id, period_kind, period_count, price, allowance,
                                  status, source, started_at, period_start, period_end, anchor_day)
VALUES ($1, $2, 'days', 30, 0, 0, 'active', 'purchase', now(), now(),
        now() + interval '30 days', 1) RETURNING id`, userID, planID).Scan(&subID))

	// ① 一人一活跃（**含排期未开始**的 pending）：第二个活跃行必须撞部分唯一索引。
	_, err = db.ExecContext(ctx, `
INSERT INTO public.subscriptions (user_id, plan_id, period_kind, period_count, price, allowance,
                                  status, source, started_at, period_start, period_end, anchor_day)
VALUES ($1, $2, 'days', 30, 0, 0, 'pending', 'admin', now(), now(),
        now() + interval '30 days', 1)`, userID, planID)
	requirePGConstraint(t, err, "23505", "subscriptions_one_active_user",
		"同一 user 的第二个活跃订阅必须被 subscriptions_one_active_user 拒绝")

	// ② 收口的唯一记法：settled_at 与 close_reason 必须同生同灭。
	_, err = db.ExecContext(ctx, `
INSERT INTO public.subscription_cycles (subscription_id, cycle_index, plan_id, period_kind,
                                        period_count, price, allowance, period_start,
                                        period_end, settled_at)
VALUES ($1, 0, $2, 'days', 30, 0, 0, now(), now() + interval '30 days', now())`, subID, planID)
	requirePGConstraint(t, err, "23514", "subscription_cycles_settled_check",
		"只写 settled_at 不写 close_reason 必须被 subscription_cycles_settled_check 拒绝")

	// ③ action 是**形状** CHECK（`^[a-z_]{1,24}$`；词表由 D2 的 Go 常量收敛）：
	// 大写 / 连字符必须被拒。
	_, err = db.ExecContext(ctx, `
INSERT INTO public.subscription_events (subscription_id, action, actor_kind)
VALUES ($1, 'Bad-Action', 'user')`, subID)
	requirePGConstraint(t, err, "23514", "subscription_events_action_shape",
		"action 必须过 subscription_events_action_shape（^[a-z_]{1,24}$）")
}

// requirePGConstraint 断言 err 链里有 *pgconn.PgError，且 SQLSTATE 与**约束名**都对得上
// （约束名是「哪条闸门真的拦下了」的证据；只看错误文案会随 PG 版本/本地化漂移）。
func requirePGConstraint(t *testing.T, err error, wantCode, wantConstraint, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "%s: 必须是 PG 错误（%s）", msg, wantCode)
	require.Equal(t, wantCode, pgErr.Code, "%s: SQLSTATE", msg)
	require.Equal(t, wantConstraint, pgErr.ConstraintName, "%s: 约束名", msg)
}

// countOrdersUniqueIndexes 数 orders 上的**非主键**唯一索引（0001 有两条；
// 0023 之后必须仍是两条——0024 的两个部分唯一才是新增）。
func countOrdersUniqueIndexes(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pg_index i
		  WHERE i.indrelid = 'public.orders'::regclass AND i.indisunique AND NOT i.indisprimary`).
		Scan(&n))
	return n
}

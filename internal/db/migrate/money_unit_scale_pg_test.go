// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate_test

import (
	"context"
	"database/sql"
	"testing"

	// 注册 database/sql 的 pgx 驱动（PG 用例统一走 database/sql + pgtest）。
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	// init 副作用：把数据层接进 pgtest（模板库 = 版本化迁移跑到 head + 日分区种子），
	// 本用例需要真的分区才能写 usage_logs/usage_stats/usage_entity_stats。
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// 0016（money_unit_scale）的**数据**证据：spec money-unit-scale §4 S2 的验收 A5/A6。
//
// 这条用例与 head 快照/形状用例互补：0016 不改 schema（catalog 逐字节不变由
// runner_pg_test 钉住），它的全部内容都在**数据**里，所以只有一条真的把旧单位数据种进
// 15 形状的库、升到 16、再逐列断言 ×10000 的用例能证明它做对了：
//
//   - A5（up）：spec §3.2 表里的每一列都 ×10000；**不该动的**一列都不许动
//     （`mult_bp`/`share_bp`/`rate_micro`/`pay_minor`/`concurrency` 类型的兑换码值、
//     以及 `redemption_uses` 里关联到非金额类型兑换码的行）；
//   - A6（down）：同表同列 /10000，整数截断（1e-9 级尾数丢弃）是声明过的损失；
//   - 跨表一致性：`usage_logs` 与 `supplier_reconciliation` 必须同单位——否则供应商
//     一致性校验会把「单位不一致」报成「差额」；
//   - `settings` 的两个金额默认值按整数串 ×10000，非法值**一个字节都不动**。
//
// 数值选择刻意不全是 0/1：0 值行（`WHERE col <> 0` 跳过的）与 NULL 行
// （`WHERE col IS NOT NULL` 跳过的）都要出现在种子里，否则「跳过条件写错」这类
// 错误无法被发现。
func TestMoneyUnitScaleScalesEveryAmountColumnPG(t *testing.T) {
	ctx := context.Background()
	// 模板库是 head 形状（含日分区：usage_logs/usage_stats/usage_entity_stats 是分区父表，
	// 空库跑迁移不会建分区，那样种不进用量行）；回滚一条就得到 15 形状的数据态。
	dsn := pgtest.Clone(t)
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.PingContext(ctx))

	head, _ := migrate.Head()
	for {
		var current int64
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT coalesce(max(version), 0) FROM public.schema_migrations`).Scan(&current))
		require.Equal(t, head, current, "模板库必须先到 head，否则下面的分段假设不成立")
		break
	}
	// 模板库是 head 形状（29）：先把 0029（人工订单凭证）、0028（账号重新接入）、0027（收银台截止时间）、0026（流式观测）、0025（账号出口）、0024（契约步）、
	// 0023（订阅四表 + orders 四列，不改金额列）、0022（钱包部分索引，不改金额列）、
	// 0021…0017（组织面五条 expand）与 0016 依次回滚掉，得到 15 形状的数据态（它们只删
	// 自己建的表/列/索引，与本用例无关）。
	for _, want := range []int64{29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16} {
		rolled, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
		require.NoErrorf(t, err, "%04d 的 down 与本用例无关，必须先成功", want)
		require.Len(t, rolled.Rolled, 1)
		require.Equal(t, want, rolled.Rolled[0].Version, "按版本倒序回滚")
	}
	seedLegacyUnitRows(t, db)

	// —— A5：应用 0016 ——
	res, err := migrate.Up(ctx, db, migrate.UpOptions{Target: 16})
	require.NoError(t, err)
	require.Equal(t, int64(16), res.To)
	require.Len(t, res.Applied, 1, "从 15 升到 16 只应用 0016")
	require.Equal(t, int64(16), res.Applied[0].Version)

	requireScaled := func(t *testing.T, label, query string, want int64) {
		t.Helper()
		var got int64
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&got), label)
		require.Equal(t, want, got, "%s 必须 ×10000（新单位 1e-9 USD）", label)
	}
	requireNull := func(t *testing.T, label, query string) {
		t.Helper()
		var got sql.NullInt64
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&got), label)
		require.False(t, got.Valid, "%s 必须保持 NULL（未发布 ≠ 0 价）", label)
	}
	requireSame := func(t *testing.T, label, query string, want int64) {
		t.Helper()
		var got int64
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&got), label)
		require.Equal(t, want, got, "%s 与金额单位无关，必须原样", label)
	}

	// users：余额与预警阈值（0 值行被 `<> 0` 跳过，仍然是 0）
	requireScaled(t, "users.balance", `SELECT balance FROM public.users WHERE email = 'scale-a@example.com'`, 10_000)
	requireScaled(t, "users.balance_warning_threshold",
		`SELECT balance_warning_threshold FROM public.users WHERE email = 'scale-a@example.com'`, 5_000_000)
	requireScaled(t, "users.balance(0)", `SELECT balance FROM public.users WHERE email = 'scale-zero@example.com'`, 0)

	// keys：额度上限与已用
	requireScaled(t, "keys.quota", `SELECT quota FROM public.keys WHERE name = 'scale-key'`, 1_000_000)
	requireScaled(t, "keys.quota_used", `SELECT quota_used FROM public.keys WHERE name = 'scale-key'`, 30_000)

	// temp_balances / balance_logs：有符号（临时余额的负扣减行也要缩）
	requireScaled(t, "temp_balances.amount(+)", `SELECT amount FROM public.temp_balances WHERE amount > 0`, 70_000)
	requireScaled(t, "temp_balances.amount(-)", `SELECT amount FROM public.temp_balances WHERE amount < 0`, -30_000)
	requireScaled(t, "balance_logs.amount", `SELECT amount FROM public.balance_logs ORDER BY id LIMIT 1`, -30_000)
	requireScaled(t, "balance_logs.balance_after", `SELECT balance_after FROM public.balance_logs ORDER BY id LIMIT 1`, 80_000)

	// price_entries：单位/1M 与 单位/单元两种口径，NULL 列保持 NULL
	requireScaled(t, "price_entries.input_per_m", `SELECT input_per_m FROM public.price_entries WHERE model = 'scale-model'`, 6_000_000)
	requireScaled(t, "price_entries.cache_read_per_m(0)", `SELECT cache_read_per_m FROM public.price_entries WHERE model = 'scale-model'`, 0)
	requireScaled(t, "price_entries.cache_write_1h_per_m",
		`SELECT cache_write_1h_per_m FROM public.price_entries WHERE model = 'scale-model'`, 1_230_000)
	requireNull(t, "price_entries.output_per_m", `SELECT output_per_m FROM public.price_entries WHERE model = 'scale-model'`)
	requireScaled(t, "price_entries.price_per_call(call 模式)",
		`SELECT price_per_call FROM public.price_entries WHERE model = 'scale-call'`, 770_000)
	requireScaled(t, "price_entries.price_per_image(image 模式)",
		`SELECT price_per_image FROM public.price_entries WHERE model = 'scale-image'`, 4_560_000)

	// price_variants：set_* 覆盖列 ×10000，mult_bp 不动
	requireScaled(t, "price_variants.set_input_per_m",
		`SELECT set_input_per_m FROM public.price_variants WHERE model = 'scale-model' AND seq = 1`, 6_000_000)
	requireScaled(t, "price_variants.set_price_per_image",
		`SELECT set_price_per_image FROM public.price_variants WHERE model = 'scale-model' AND seq = 1`, 4_560_000)
	requireNull(t, "price_variants.set_price_per_call",
		`SELECT set_price_per_call FROM public.price_variants WHERE model = 'scale-model' AND seq = 1`)
	requireSame(t, "price_variants.mult_bp", `SELECT mult_bp FROM public.price_variants WHERE model = 'scale-model' AND seq = 1`, 400)

	// group_price_override_rules：8 个 set_* 中的两条代表 + mult_bp 不动
	requireScaled(t, "group_price_override_rules.set_output_per_m",
		`SELECT set_output_per_m FROM public.group_price_override_rules WHERE seq = 1`, 12_000_000)
	requireScaled(t, "group_price_override_rules.set_price_per_call",
		`SELECT set_price_per_call FROM public.group_price_override_rules WHERE seq = 1`, 990_000)
	requireNull(t, "group_price_override_rules.set_img_in_tok_per_m",
		`SELECT set_img_in_tok_per_m FROM public.group_price_override_rules WHERE seq = 1`)
	requireSame(t, "group_price_override_rules.mult_bp",
		`SELECT mult_bp FROM public.group_price_override_rules WHERE seq = 1`, 1_234)

	// supplier_*：账户资金、结算、冻结、对账
	requireScaled(t, "supplier_balances.available", `SELECT available FROM public.supplier_balances WHERE supplier_user_id = 7`, 1_000_000)
	requireScaled(t, "supplier_balances.lifetime_credited",
		`SELECT lifetime_credited FROM public.supplier_balances WHERE supplier_user_id = 7`, 2_000_000)
	requireScaled(t, "supplier_balances.lifetime_paid",
		`SELECT lifetime_paid FROM public.supplier_balances WHERE supplier_user_id = 7`, 400_000)
	requireSame(t, "supplier_balances.share_bp", `SELECT share_bp FROM public.supplier_balances WHERE supplier_user_id = 7`, 2_500)
	requireScaled(t, "supplier_settlements.amount_millis",
		`SELECT amount_millis FROM public.supplier_settlements ORDER BY id LIMIT 1`, 100_000_000)
	requireScaled(t, "supplier_frozen_chunks.amount",
		`SELECT amount FROM public.supplier_frozen_chunks ORDER BY id LIMIT 1`, 200_000_000)
	requireScaled(t, "supplier_reconciliation.gross_cost",
		`SELECT gross_cost FROM public.supplier_reconciliation WHERE source_day = DATE '2026-08-01'`, 1_300_000)
	requireScaled(t, "supplier_reconciliation.earned",
		`SELECT earned FROM public.supplier_reconciliation WHERE source_day = DATE '2026-08-01'`, 900_000)

	// usage_logs：NOT NULL 三列 ×10000、价快照 6 列（含 0015 的 1h 列）×10000、NULL 保持
	requireScaled(t, "usage_logs.cost", `SELECT cost FROM public.usage_logs WHERE request_id = 'req-scale'`, 1_300_000)
	requireScaled(t, "usage_logs.raw_cost", `SELECT raw_cost FROM public.usage_logs WHERE request_id = 'req-scale'`, 1_100_000)
	requireScaled(t, "usage_logs.supplier_earn_millis",
		`SELECT supplier_earn_millis FROM public.usage_logs WHERE request_id = 'req-scale'`, 900_000)
	requireScaled(t, "usage_logs.price_input_millis",
		`SELECT price_input_millis FROM public.usage_logs WHERE request_id = 'req-scale'`, 6_000_000)
	requireScaled(t, "usage_logs.price_cache_read_millis(0)",
		`SELECT price_cache_read_millis FROM public.usage_logs WHERE request_id = 'req-scale'`, 0)
	requireScaled(t, "usage_logs.price_cache_creation_1h_millis",
		`SELECT price_cache_creation_1h_millis FROM public.usage_logs WHERE request_id = 'req-scale'`, 500_000)
	requireNull(t, "usage_logs.price_output_millis",
		`SELECT price_output_millis FROM public.usage_logs WHERE request_id = 'req-scale'`)
	requireNull(t, "usage_logs.price_per_call_millis",
		`SELECT price_per_call_millis FROM public.usage_logs WHERE request_id = 'req-scale'`)

	// usage_stats / usage_entity_stats：分区父表 UPDATE 覆盖到今天的分区
	requireScaled(t, "usage_stats.cost", `SELECT cost FROM public.usage_stats WHERE model = 'scale-model'`, 2_100_000)
	requireScaled(t, "usage_stats.raw_cost", `SELECT raw_cost FROM public.usage_stats WHERE model = 'scale-model'`, 1_900_000)
	requireScaled(t, "usage_entity_stats.cost",
		`SELECT cost FROM public.usage_entity_stats WHERE entity_type = 'user' AND model = 'scale-model'`, 2_200_000)
	requireScaled(t, "usage_entity_stats.raw_cost",
		`SELECT raw_cost FROM public.usage_entity_stats WHERE entity_type = 'user' AND model = 'scale-model'`, 2_000_000)

	// orders：只有 credit_milli 是金额单位；pay_minor 是货币分、rate_micro 是汇率
	requireScaled(t, "orders.credit_milli", `SELECT credit_milli FROM public.orders WHERE out_trade_no = 'scale-order'`, 10_000_000)
	requireSame(t, "orders.pay_minor", `SELECT pay_minor FROM public.orders WHERE out_trade_no = 'scale-order'`, 720)
	requireSame(t, "orders.rate_micro", `SELECT rate_micro FROM public.orders WHERE out_trade_no = 'scale-order'`, 7_200_000)

	// redemption_codes / redemption_uses：只有 balance / temp_balance 是金额
	requireScaled(t, "redemption_codes.value(balance)",
		`SELECT value FROM public.redemption_codes WHERE code = 'scale-balance'`, 5_000_000)
	requireScaled(t, "redemption_codes.value(temp_balance)",
		`SELECT value FROM public.redemption_codes WHERE code = 'scale-temp'`, 3_000_000)
	requireSame(t, "redemption_codes.value(concurrency)",
		`SELECT value FROM public.redemption_codes WHERE code = 'scale-concurrency'`, 3)
	requireScaled(t, "redemption_uses.value(balance 码)",
		`SELECT value FROM public.redemption_uses WHERE user_id = 42 AND code_id = (SELECT id FROM public.redemption_codes WHERE code = 'scale-balance')`, 700_000)
	requireSame(t, "redemption_uses.value(concurrency 码)",
		`SELECT value FROM public.redemption_uses WHERE user_id = 43 AND code_id = (SELECT id FROM public.redemption_codes WHERE code = 'scale-concurrency')`, 3)

	// settings：整数串 ×10000；非法值原样保留（迁移里那条 NOTICE 由 CLI 侧打印）
	require.Equal(t, "5000000000", settingValue(t, db, "default_user_balance"))
	require.Equal(t, "999999999999999999990000", settingValue(t, db, "default_user_temp_balance"),
		"超界数字串也必须缩放（numeric 中转，不落 int64）")
	require.Equal(t, "not-a-number", settingValue(t, db, "scale-other"))
	// settings 里与金额无关的键（不在迁移范围）也必须原样。
	require.Equal(t, "30", settingValue(t, db, "default_user_temp_balance_ttl_days"))

	// 跨表一致性：供应商对账的 gross_cost 与 usage_logs 的 cost 同日聚合必须同单位
	// （spec §3.2 的「与 usage_logs 同步，否则一致性校验全报」）。
	var logCost, reconCost int64
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT cost FROM public.usage_logs WHERE request_id = 'req-scale'`).Scan(&logCost))
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT gross_cost FROM public.supplier_reconciliation WHERE source_day = DATE '2026-08-01'`).Scan(&reconCost))
	require.Equal(t, logCost, reconCost, "usage_logs.cost 与 supplier_reconciliation.gross_cost 必须同单位同值")

	// —— A6：down 回到 15，逐列 /10000 ——
	rolledDown, err := migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Len(t, rolledDown.Rolled, 1)
	require.Equal(t, int64(16), rolledDown.Rolled[0].Version)

	require.Equal(t, int64(1), scanInt(t, db, `SELECT balance FROM public.users WHERE email = 'scale-a@example.com'`),
		"down 必须把 users.balance 缩回旧单位")
	require.Equal(t, int64(500), scanInt(t, db, `SELECT balance_warning_threshold FROM public.users WHERE email = 'scale-a@example.com'`))
	require.Equal(t, int64(100), scanInt(t, db, `SELECT quota FROM public.keys WHERE name = 'scale-key'`))
	require.Equal(t, int64(600), scanInt(t, db, `SELECT input_per_m FROM public.price_entries WHERE model = 'scale-model'`))
	require.Equal(t, int64(123), scanInt(t, db, `SELECT cache_write_1h_per_m FROM public.price_entries WHERE model = 'scale-model'`))
	require.Equal(t, int64(130), scanInt(t, db, `SELECT cost FROM public.usage_logs WHERE request_id = 'req-scale'`))
	require.Equal(t, int64(50), scanInt(t, db, `SELECT price_cache_creation_1h_millis FROM public.usage_logs WHERE request_id = 'req-scale'`))
	require.Equal(t, int64(1000), scanInt(t, db, `SELECT credit_milli FROM public.orders WHERE out_trade_no = 'scale-order'`))
	require.Equal(t, int64(500), scanInt(t, db, `SELECT value FROM public.redemption_codes WHERE code = 'scale-balance'`))
	require.Equal(t, int64(70), scanInt(t, db, `SELECT value FROM public.redemption_uses WHERE user_id = 42`))
	require.Equal(t, int64(3), scanInt(t, db, `SELECT value FROM public.redemption_codes WHERE code = 'scale-concurrency'`),
		"非金额类型的兑换码值在 down 里也不许动")
	require.Equal(t, "500000", settingValue(t, db, "default_user_balance"))
	require.Equal(t, "99999999999999999999", settingValue(t, db, "default_user_temp_balance"),
		"down 也不许 ::bigint：超界脏值必须除回原值而不是 22003 回滚整条 down")
	require.Equal(t, "not-a-number", settingValue(t, db, "scale-other"), "非法值 up/down 都不许动")

	// 声明过的损失（down 文件头 ROLLBACK DROPS 里写着）：新单位下的尾数在 /10000 时被
	// 整数截断。两行对照：10000 的倍数无损、1..9999 归 0（**不是**四舍五入到 1）。
	_, err = migrate.Up(ctx, db, migrate.UpOptions{Target: 16})
	require.NoError(t, err, "再升回 16，让新插入的行带新单位语义")
	require.NoError(t, execArgs(ctx, db,
		`INSERT INTO public.users (email, password_hash, balance, created_at, updated_at)
		 VALUES ('scale-exact@example.com', 'x', 50000, now(), now())`))
	require.NoError(t, execArgs(ctx, db,
		`INSERT INTO public.users (email, password_hash, balance, created_at, updated_at)
		 VALUES ('scale-truncate@example.com', 'x', 7, now(), now())`))

	_, err = migrate.Down(ctx, db, migrate.DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, int64(5), scanInt(t, db,
		`SELECT balance FROM public.users WHERE email = 'scale-exact@example.com'`),
		"50000/10000 = 5：整数倍的行无损")
	require.Equal(t, int64(0), scanInt(t, db,
		`SELECT balance FROM public.users WHERE email = 'scale-truncate@example.com'`),
		"7/10000 = 0：1e-9 级尾数被整数截断丢掉（声明过的损失，不补偿）")
}

// settingValue 读一个 settings 值（不存在则 fail）。
func settingValue(t *testing.T, db *sql.DB, key string) string {
	t.Helper()
	var v string
	require.NoError(t, db.QueryRow(`SELECT value FROM public.settings WHERE key = $1`, key).Scan(&v))
	return v
}

// scanInt 是单列 bigint 读取（断言用；失败即 Fatal）。
func scanInt(t *testing.T, db *sql.DB, query string) int64 {
	t.Helper()
	var got int64
	require.NoError(t, db.QueryRow(query).Scan(&got))
	return got
}

// execArgs 是带参数 Exec 的薄封装（种子行里的字面量全部走参数，避免拼串）。
func execArgs(ctx context.Context, db *sql.DB, query string, args ...any) error {
	_, err := db.ExecContext(ctx, query, args...)
	return err
}

// seedLegacyUnitRows 把 spec §3.2 表里每一类金额列都种进 15 形状的库（旧单位口径）。
//
// 种子刻意覆盖三种行：需要缩放的非零值、`<> 0` 会跳过的 0 值、`IS NOT NULL` 会跳过的
// NULL——跳过条件写错时，前两类都会让断言红。
func seedLegacyUnitRows(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err, "seed: %s", query)
	}

	// groups / users / keys（price overrides 与 key 的外键前置）
	exec(`INSERT INTO public.groups (name, protocol_convert, created_at, updated_at)
	      VALUES ('scale-group', '{}'::jsonb, now(), now())`)
	exec(`INSERT INTO public.users (email, password_hash, balance, balance_warning_threshold, created_at, updated_at)
	      VALUES ('scale-a@example.com', 'x', 1, 500, now(), now())`)
	exec(`INSERT INTO public.users (email, password_hash, balance, created_at, updated_at)
	      VALUES ('scale-zero@example.com', 'x', 0, now(), now())`)
	exec(`INSERT INTO public.keys (name, key_raw, group_id, user_id, quota, quota_used, created_at, updated_at)
	      VALUES ('scale-key', 'sk-scale', (SELECT id FROM public.groups WHERE name = 'scale-group'),
	              (SELECT id FROM public.users WHERE email = 'scale-a@example.com'), 100, 3, now(), now())`)

	// temp_balances / balance_logs（正负各一条）
	exec(`INSERT INTO public.temp_balances (user_id, amount, created_at)
	      VALUES ((SELECT id FROM public.users WHERE email = 'scale-a@example.com'), 7, now())`)
	exec(`INSERT INTO public.temp_balances (user_id, amount, created_at)
	      VALUES ((SELECT id FROM public.users WHERE email = 'scale-a@example.com'), -3, now())`)
	exec(`INSERT INTO public.balance_logs (user_id, amount, balance_after, source, created_at)
	      VALUES ((SELECT id FROM public.users WHERE email = 'scale-a@example.com'), -3, 8, 'scale', now())`)

	// price_entries：token / call / image 三种模式各一行（覆盖 per-1M 与 per-unit 两种口径）
	exec(`INSERT INTO public.price_entries (model, mode, input_per_m, output_per_m, cache_read_per_m,
	                                        cache_write_per_m, cache_write_1h_per_m, created_at, updated_at)
	      VALUES ('scale-model', 'token', 600, NULL, 0, NULL, 123, now(), now())`)
	exec(`INSERT INTO public.price_entries (model, mode, price_per_call, created_at, updated_at)
	      VALUES ('scale-call', 'call', 77, now(), now())`)
	exec(`INSERT INTO public.price_entries (model, mode, price_per_image, img_in_tok_per_m, created_at, updated_at)
	      VALUES ('scale-image', 'image', 456, NULL, now(), now())`)

	// price_variants：mult_bp 不动、set_* 缩放、NULL 保持
	exec(`INSERT INTO public.price_variants (model, seq, mult_bp, set_input_per_m, set_price_per_call,
	                                         set_price_per_image, created_at, updated_at)
	      VALUES ('scale-model', 1, 400, 600, NULL, 456, now(), now())`)

	// group_price_overrides + rules（FK 到 groups）
	exec(`INSERT INTO public.group_price_overrides (group_id, model, created_at, updated_at)
	      VALUES ((SELECT id FROM public.groups WHERE name = 'scale-group'), 'scale-model', now(), now())`)
	exec(`INSERT INTO public.group_price_override_rules (override_id, seq, mult_bp, set_output_per_m,
	                                                      set_price_per_call, set_img_in_tok_per_m,
	                                                      created_at, updated_at)
	      VALUES ((SELECT id FROM public.group_price_overrides LIMIT 1), 1, 1234, 1200, 99, NULL, now(), now())`)

	// supplier_*：账户资金、结算、冻结、对账
	exec(`INSERT INTO public.supplier_balances (supplier_user_id, available, lifetime_credited, lifetime_paid,
	                                            share_bp, created_at, updated_at)
	      VALUES (7, 100, 200, 40, 2500, now(), now())`)
	exec(`INSERT INTO public.supplier_settlements (supplier_user_id, kind, amount_millis, period_start, period_end,
	                                               request_key, requested_at, requested_operator)
	      VALUES (7, 'payout', 10000, now() - interval '1 day', now(), 'scale-settle', now(), 1)`)
	exec(`INSERT INTO public.supplier_frozen_chunks (supplier_user_id, available_at, amount)
	      VALUES (7, now() + interval '1 day', 20000)`)
	exec(`INSERT INTO public.supplier_reconciliation (supplier_user_id, source_day, gross_cost, earned, row_count)
	      VALUES (7, DATE '2026-08-01', 130, 90, 1)`)

	// usage_logs（今日分区：分区父表 UPDATE 必须在既有分区上生效）
	exec(`INSERT INTO public.usage_logs (request_id, format, model, user_id, key_id, group_id,
	                                     price_input_millis, price_output_millis, price_cache_read_millis,
	                                     price_cache_creation_millis, price_cache_creation_1h_millis,
	                                     price_per_call_millis, cost, raw_cost, supplier_earn_millis, created_at)
	      VALUES ('req-scale', 'openai-chat', 'scale-model',
	              (SELECT id FROM public.users WHERE email = 'scale-a@example.com'),
	              (SELECT id FROM public.keys WHERE name = 'scale-key'),
	              (SELECT id FROM public.groups WHERE name = 'scale-group'),
	              600, NULL, 0, NULL, 50, NULL, 130, 110, 90, now())`)
	exec(`INSERT INTO public.usage_stats (bucket_time, group_id, model, cost, raw_cost, updated_at)
	      VALUES (date_trunc('hour', now()), (SELECT id FROM public.groups WHERE name = 'scale-group'),
	              'scale-model', 210, 190, now())`)
	exec(`INSERT INTO public.usage_entity_stats (bucket_time, entity_type, entity_id, model, cost, raw_cost, updated_at)
	      VALUES (date_trunc('hour', now()), 'user',
	              (SELECT id FROM public.users WHERE email = 'scale-a@example.com'), 'scale-model', 220, 200, now())`)

	// orders：credit_milli 是金额单位；pay_minor / rate_micro 不是
	exec(`INSERT INTO public.orders (out_trade_no, user_id, provider, account_key, credit_milli, pay_minor,
	                                 currency, rate_micro, pay_type, status, fail_count, created_at, expires_at)
	      VALUES ('scale-order', (SELECT id FROM public.users WHERE email = 'scale-a@example.com'),
	              'epay', 'scale-account', 1000, 720, 'CNY', 7200000, 'alipay', 'pending', 0, now(), now() + interval '1 day')`)

	// redemption_codes / redemption_uses：金额类型缩放，concurrency 不缩放
	exec(`INSERT INTO public.redemption_codes (code, type, value, created_at, updated_at)
	      VALUES ('scale-balance', 'balance', 500, now(), now())`)
	exec(`INSERT INTO public.redemption_codes (code, type, value, created_at, updated_at)
	      VALUES ('scale-temp', 'temp_balance', 300, now(), now())`)
	exec(`INSERT INTO public.redemption_codes (code, type, value, created_at, updated_at)
	      VALUES ('scale-concurrency', 'concurrency', 3, now(), now())`)
	exec(`INSERT INTO public.redemption_uses (user_id, value, code_id, created_at)
	      VALUES (42, 70, (SELECT id FROM public.redemption_codes WHERE code = 'scale-balance'), now())`)
	exec(`INSERT INTO public.redemption_uses (user_id, value, code_id, created_at)
	      VALUES (43, 3, (SELECT id FROM public.redemption_codes WHERE code = 'scale-concurrency'), now())`)

	// settings：两个金额默认值（整数串）+ 一个非法值 + 一个与金额无关的键。
	// `default_user_temp_balance` 刻意播**超出 int64 的合法数字串**：中途 `::bigint`
	// 会 22003 让整条迁移回滚（up 与 down 都曾有此风险），必须靠 numeric 中转通过。
	exec(`INSERT INTO public.settings (key, type, value, updated_at) VALUES
	        ('default_user_balance', 'number', '500000', now()),
	        ('default_user_temp_balance', 'number', '99999999999999999999', now()),
	        ('scale-other', 'number', 'not-a-number', now()),
	        ('default_user_temp_balance_ttl_days', 'number', '30', now())`)
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOrderAdminActionsMigrationPG(t *testing.T) {
	ctx := t.Context()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 28, AllowContract: true})
	require.NoError(t, err)
	at28, err := Inspect(ctx, db)
	require.NoError(t, err)
	execScript(t, db, `INSERT INTO public.orders
		(out_trade_no, user_id, provider, account_key, credit_milli, pay_minor, currency,
		 rate_micro, pay_type, created_at, expires_at, trade_no, fail_count, fail_reason, raw_notify)
		VALUES ('legacy', 1, 'epay_v2', 'old', 1000000000, 100, 'USD', 1000000, 'alipay',
		        '2026-08-01', '2026-08-02', 'old-trade', 2, 'closed', 'old-notify')`)
	text := func(query string) string {
		t.Helper()
		var s string
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&s))
		return s
	}
	const orders = `SELECT jsonb_agg(o ORDER BY id)::text FROM public.orders o`
	legacy := text(orders)
	up, err := Up(ctx, db, UpOptions{})
	require.NoError(t, err)
	require.Equal(t, int64(29), up.To)
	require.Equal(t, legacy, text(orders), "不得改写原单任一字段")
	require.Zero(t, openCount(t, db, "order_admin_actions"), "不回填历史凭证")
	require.Equal(t, "order_id,action,actor_id,from_status,reason,receipt_ref,balance_log_id,override_used,created_at",
		text(`SELECT string_agg(column_name, ',' ORDER BY ordinal_position) FROM information_schema.columns
		      WHERE table_schema='public' AND table_name='order_admin_actions'`), "不复制订单或订阅元数据")

	_, err = Down(ctx, db, DownOptions{})
	require.ErrorIs(t, err, ErrDestructiveDenied)
	require.ErrorContains(t, err, "empty order_admin_actions table")
	down, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, int64(28), down.Head)
	require.Equal(t, versionRange(1, 28), appliedVersions(t, db))
	after, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at28.Static, after.Static)
	require.Equal(t, legacy, text(orders))
	verdict, err := Verify(ctx, db)
	require.NoError(t, err)
	require.Equal(t, ModeReadonly, Decide(verdict).Mode, "0028 还没有人工凭证表")

	_, err = Up(ctx, db, UpOptions{})
	require.NoError(t, err)
	execScript(t, db, `INSERT INTO public.orders
		(out_trade_no, user_id, provider, account_key, credit_milli, pay_minor, currency,
		 rate_micro, pay_type, created_at, expires_at)
		SELECT 'order-' || n, n, 'manual', '', 1000000000, 100, 'USD', 1000000, 'manual',
		       '2026-08-01', '2026-08-01' FROM generate_series(2, 6) n;
		INSERT INTO public.balance_logs (user_id, amount, balance_after, source, created_at)
		VALUES (4, 1000000000, 1000000000, 'admin_adjust', '2026-08-01');`)
	const insert = `INSERT INTO public.order_admin_actions
		(order_id, action, actor_id, from_status, reason, receipt_ref, balance_log_id, override_used) VALUES `
	// 操作人仅存 ID 快照，不要求 users 里仍有该行。先关后收可共存。
	execScript(t, db, insert+`(1, 'close', 9, 'pending', '已核对', NULL, NULL, true)`)
	execScript(t, db, insert+`
		(1, 'force_pay', 9, 'closed', '到账', 'BANK:TX-1', NULL, NULL),
		(2, 'force_pay', 9, 'pending', '款', 'A:1', NULL, NULL),
		(3, 'manual_credit', 9, NULL, repeat('款', 256), repeat('B', 16) || ':' || repeat('X', 80), NULL, NULL),
		(4, 'manual_link', 9, NULL, '关联 调账', 'B_A-1:9A./-_', 1, NULL),
		(5, 'close', 9, 'pending', '查单未付', NULL, NULL, false)`)
	require.Equal(t, 6, openCount(t, db, "order_admin_actions"))

	// 6 号单尚无任何动作；各组合应被 CHECK 拦截，不能因 NULL 变成 UNKNOWN 而放行。
	for _, values := range []string{
		`'other', NULL, 'A:2', NULL, NULL`,
		`'close', NULL, NULL, NULL, true`,
		`'close', 'closed', NULL, NULL, true`,
		`'close', 'pending', NULL, NULL, NULL`,
		`'close', 'pending', 'A:2', NULL, true`,
		`'close', 'pending', NULL, 1, true`,
		`'force_pay', NULL, 'A:2', NULL, NULL`,
		`'force_pay', 'paid', 'A:2', NULL, NULL`,
		`'force_pay', 'pending', NULL, NULL, NULL`,
		`'force_pay', 'pending', 'A:2', 1, NULL`,
		`'force_pay', 'closed', 'A:2', NULL, false`,
		`'manual_credit', 'pending', 'A:2', NULL, NULL`,
		`'manual_credit', NULL, NULL, NULL, NULL`,
		`'manual_credit', NULL, 'A:2', 1, NULL`,
		`'manual_credit', NULL, 'A:2', NULL, false`,
		`'manual_link', 'pending', 'A:2', 1, NULL`,
		`'manual_link', NULL, NULL, 1, NULL`,
		`'manual_link', NULL, 'A:2', NULL, NULL`,
		`'manual_link', NULL, 'A:2', 0, NULL`,
		`'manual_link', NULL, 'A:2', 1, false`,
	} {
		_, err := db.ExecContext(ctx, `INSERT INTO public.order_admin_actions
			(order_id, actor_id, reason, action, from_status, receipt_ref, balance_log_id, override_used)
			VALUES (6, 9, '核实', `+values+`)`)
		requirePGConstraint(t, err, "23514", "order_admin_actions_shape", values)
	}
	for _, tc := range []struct{ values, code, constraint string }{
		{`(6, 'manual_credit', NULL, NULL, 'ok', 'A:2', NULL, NULL)`, "23502", ""},
		{`(6, 'manual_credit', 0, NULL, 'ok', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_actor_id_check"},
		{`(6, 'manual_credit', -1, NULL, 'ok', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_actor_id_check"},
		{`(6, 'manual_credit', 9, NULL, NULL, 'A:2', NULL, NULL)`, "23502", ""},
		{`(6, 'manual_credit', 9, NULL, '', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(6, 'manual_credit', 9, NULL, '  ', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(6, 'manual_credit', 9, NULL, U&'ok\3000', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(6, 'manual_credit', 9, NULL, U&'\00A0ok', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(6, 'manual_credit', 9, NULL, U&'a\0085b', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(6, 'manual_credit', 9, NULL, E'a\nb', 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(6, 'manual_credit', 9, NULL, repeat('款', 257), 'A:2', NULL, NULL)`, "23514", "order_admin_actions_reason_check"},
		{`(1, 'close', 8, 'pending', 'ok', NULL, NULL, false)`, "23505", "order_admin_actions_pkey"},
		{`(1, 'manual_credit', 9, NULL, 'ok', 'A:2', NULL, NULL)`, "23505", "order_admin_actions_one_payment"},
		{`(6, 'manual_credit', 8, NULL, 'ok', 'BANK:TX-1', NULL, NULL)`, "23505", "order_admin_actions_receipt_ref_key"},
		{`(6, 'manual_link', 8, NULL, 'ok', 'A:2', 1, NULL)`, "23505", "order_admin_actions_balance_log_id_key"},
		{`(6, 'manual_link', 9, NULL, 'ok', 'A:2', 99, NULL)`, "23503", "order_admin_actions_balance_log_id_fkey"},
		{`(99, 'manual_credit', 9, NULL, 'ok', 'A:2', NULL, NULL)`, "23503", "order_admin_actions_order_id_fkey"},
	} {
		_, err := db.ExecContext(ctx, insert+tc.values)
		requirePGConstraint(t, err, tc.code, tc.constraint, tc.values)
	}
	for _, ref := range []string{
		"", "BANK", "A:", ":A", "bank:TX", "A:ä", " A:2", "A:2 ", "-A:1", "A:-1", "A:B:C",
		strings.Repeat("A", 17) + ":1", "A:" + strings.Repeat("1", 81),
	} {
		_, err := db.ExecContext(ctx, insert+`(6, 'manual_credit', 9, NULL, 'ok', $1, NULL, NULL)`, ref)
		requirePGConstraint(t, err, "23514", "order_admin_actions_receipt_ref_check", ref)
	}
	// PG 18：删除被 RESTRICT 拒绝是 23001，区别于上面插入时外键缺失的 23503。
	_, err = db.ExecContext(ctx, `DELETE FROM public.orders WHERE id=1`)
	requirePGConstraint(t, err, "23001", "order_admin_actions_order_id_fkey", "不得删除原单")
	_, err = db.ExecContext(ctx, `DELETE FROM public.balance_logs WHERE id=1`)
	requirePGConstraint(t, err, "23001", "order_admin_actions_balance_log_id_fkey", "不得删除已关联流水")

	const actions = `SELECT jsonb_agg(a ORDER BY order_id, action)::text FROM public.order_admin_actions a`
	before := text(actions)
	// 即使已知表非空，也要先拿 ACCESS EXCLUSIVE；若先读后锁，这里会直接报非空。
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `LOCK TABLE public.order_admin_actions IN ACCESS SHARE MODE`)
	require.NoError(t, err)
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = Down(deadline, db, DownOptions{AllowDestructive: true})
	require.ErrorContains(t, err, "lock not acquired within lock_timeout=3s")
	require.NoError(t, tx.Rollback())
	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.ErrorContains(t, err, "cannot roll back 0029: order_admin_actions")
	require.Equal(t, versionRange(1, 29), appliedVersions(t, db))
	require.Equal(t, before, text(actions), "拒退保留全部人工操作与去重凭证")
}

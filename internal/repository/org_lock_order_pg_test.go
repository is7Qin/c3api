// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// org_lock_order_pg_test.go 组织域**全局锁序**（K7′）的真库回归门。
//
// 权威序（spec K7′，P3 真库裁决冻结）：
//
//	org_wallets → organizations(FOR KEY SHARE) → org_members → users
//
// 本文件两层证据：
//  1. **确定性交错**（TestPGOrgNoDeadlockSettleReplace / -ResetReplace）：用「预锁 +
//     pg_stat_activity 等待检测」把两个真实事务停在唯一会成环的中间点——不靠调度运气。
//     这两个场景在修复前是确定性 40P01（org 结算语句把 organizations 排到 org_members
//     之后；budget reset 无 organizations 锚），修复后必须通过。
//  2. **真函数自然并发**（TestPGOrgConcurrentPairsSafe）：credit × settle、settle ×
//     settle、reset × settle、credit × replace、transfer 预测序 × settle 各若干轮，
//     断言不出现 40P01。
//
// 压测口径（7 组合 × 250 轮，报告证据）由 TestPGOrgLockStressPairs 承担，
// 只有 TEST_ORG_LOCK_STRESS=1 时才跑（CI 不跑：它是分钟级证据生成器，不是门）。
//
// 纪律（K7′ 与 owner 结构性消除）：这些用例**不重试**——40P01 就是失败。生产侧
// withOrgWriteRetry 只是兜底，不是正确性凭据。

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// isDeadlockErr 判定 40P01（死锁）。
func isDeadlockErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// waitBackendLockWait 等**另一个后端**进入行锁等待（pg_stat_activity
// wait_event_type='Lock'）：把不确定性换成可观测的屏障——只有真的阻塞在对面持有的
// 行锁上才返回，5s 内观察不到即判夹具/锁序锚失效（不是 flake）。
//
// monitor 是独立连接（不能是被测事务本身）；查询按 current_database() 过滤到本
// 测试私有 clone 库，排除自己的 pid。轮询间隔 2ms 只是观测节拍，不用于掩盖竞态。
func waitBackendLockWait(t *testing.T, monitor *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var pid int
		err := monitor.QueryRow(ctx,
			`SELECT pid FROM pg_stat_activity
			  WHERE datname = current_database()
			    AND pid <> pg_backend_pid()
			    AND wait_event_type = 'Lock'
			  LIMIT 1`).Scan(&pid)
		if err == nil {
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			require.NoError(t, err, "监控会话查询 pg_stat_activity 失败")
		}
		if time.Now().After(deadline) {
			t.Fatalf("5s 内没有观察到后台会话进入 Lock 等待——被测事务没有被预期的行锁挡住（锁序锚缺失/夹具失效）")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// beginBlocker 开一个「预锁会话」：BEGIN + fn（按生产语句逐个重放对面事务的前缀），
// 返回提交句柄；调用方负责 commit/rollback。
func beginBlocker(t *testing.T, conn *pgx.Conn, stmts ...blockerStmt) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	for _, s := range stmts {
		_, err = tx.Exec(ctx, s.sql, s.args...)
		require.NoError(t, err, "预锁会话语句失败：%s", s.sql)
	}
	return tx
}

// blockerStmt 预锁会话的一条语句（= 生产事务里逐字的一条 SQL）。
type blockerStmt struct {
	sql  string
	args []any
}

// execInTx 在给定事务里执行一条语句（带 lock_timeout：观察窗口内的阻塞以 55P03 显式
// 失败，而不是把测试挂死）。
func execInTx(t *testing.T, tx pgx.Tx, what, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	_, err := tx.Exec(ctx, sql, args...)
	require.NoError(t, err, "%s：拿到对面已持有的行锁必须成功（死锁/阻塞 = 锁序回归）", what)
}

// ---------------------------------------------------------------------------
// 1. 确定性交错：settle × ReplaceOrgMembers（D1）
// ---------------------------------------------------------------------------

// TestPGOrgNoDeadlockSettleReplace D1 的确定性交错门。
//
// 修复前（HEAD e81a7435）org 结算语句的实际执行序是
//
//	usage_logs(marked) → org_members(budgeted) → org_wallets(wallet_pre) → organizations(arrears FK)
//
// organizations 的锁来自 `INSERT org_balance_logs` 的**外键 AFTER ROW 触发器**（语句
// 末尾）。P1 替换写是 `organizations FOR UPDATE → org_members` ⇒ 两事务在
// (org_members, organizations) 上反向互等 = 确定性 40P01。
//
// 交错构造（真会话 + 真 SettleOrgBatch，语句级重放对面）：
//
//	A: BEGIN; SELECT id FROM organizations WHERE id=… FOR UPDATE;
//	B: SettleOrgBatch（真函数）—— 修复前：持 org_members/org_wallets 后阻塞在 arrears 的
//	   organizations FK；修复后：持 org_wallets 后阻塞在 org_lock_anchor 的 KEY SHARE；
//	等 B 进入 Lock 等待后
//	A: UPDATE org_members …（P1 替换写的第 ② 步）—— 修复前 B 已持该行 ⇒ 互等 40P01；
//	   修复后 B 只持钱包行 ⇒ A 立即成功；
//	A: COMMIT；B 完成。
func TestPGOrgNoDeadlockSettleReplace(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()
	// 关键 1：钱包**不足以全额覆盖**（50 vs 150）⇒ shortfall>0 ⇒ arrears_log 会插入
	// （否则 pre-fix 根本不取 organizations 的 FK 锁，测不到环）。
	_, _ = f.credit(t, 50, nil)
	// 关键 2：成员**有额度上限**（spend_limit_millis>0）⇒ budgeted 真的会 UPDATE 并锁
	// org_members 行（守卫 `spend_limit_millis > 0` 命中 0 行时**不取行锁**，
	// 那样 pre-fix 也不会成环——这正是排除依赖后本门曾经假绿的形态）。
	limit := int64(1000)
	f.policyTx(t, func(tx repository.TxStore) error {
		_, err := tx.UpdateOrgMemberFunds(ctx, &domain.OrgMemberFundPatch{
			OrgID: f.org.ID, UserID: f.member.ID, SpendLimitMillis: &limit,
		})
		return err
	})
	_ = f.seedOrgRows(t, 1, 150)

	blockerConn := pgSharedConn(t)
	monitor := pgSharedConn(t)
	tx := beginBlocker(t, blockerConn, blockerStmt{
		sql:  `SELECT id FROM public.organizations WHERE id = $1 FOR UPDATE`,
		args: []any{f.org.ID},
	})
	defer func() { _ = tx.Rollback(ctx) }()

	settleErr := make(chan error, 1)
	go func() { _, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0); settleErr <- err }()
	waitBackendLockWait(t, monitor)

	execInTx(t, tx, "A 更新 org_members（P1 替换写第 ② 步）",
		`UPDATE public.org_members SET role = 'member', updated_at = now()
		  WHERE org_id = $1 AND user_id = $2`, f.org.ID, f.member.ID)
	require.NoError(t, tx.Commit(ctx), "预锁会话提交必须成功")
	require.NoError(t, <-settleErr, "settle 在 org_lock_anchor 修复后不得死锁/失败")

	// 结算语义零改动：A′ 部分覆盖。
	w := f.wallet(t)
	require.Zero(t, w.Balance)
	require.Equal(t, int64(100), w.Receivables)
	require.Equal(t, int64(150), w.SettledCostTotal)
	n, billed := f.billedOrgSum(t)
	require.Equal(t, 1, n, "org 行必须被标记 billed")
	require.Equal(t, int64(150), billed)
}

// ---------------------------------------------------------------------------
// 2. 确定性交错：ResetOrgMemberBudget × ReplaceOrgMembers（D2）
// ---------------------------------------------------------------------------

// TestPGOrgNoDeadlockResetReplace D2 的确定性交错门。
//
// 修复前 budget reset 是单语句 CTE，实际序
//
//	org_members(FOR UPDATE) → org_balance_logs INSERT → organizations(FK KEY SHARE，末尾)
//
// 与 P1 替换写（organizations → org_members）反向 ⇒ 确定性 40P01（真函数自然并发
// 125/500）。修复 = 事务**首语句** LockOrganization（service.orgFundPolicyTx），本用例
// 用生产形态重放该事务，交错构造与上一条同构。
func TestPGOrgNoDeadlockResetReplace(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()
	_, err := f.conn.Exec(ctx,
		`UPDATE org_members SET spend_used_millis = 40 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID)
	require.NoError(t, err)

	blockerConn := pgSharedConn(t)
	monitor := pgSharedConn(t)
	tx := beginBlocker(t, blockerConn, blockerStmt{
		sql:  `SELECT id FROM public.organizations WHERE id = $1 FOR UPDATE`,
		args: []any{f.org.ID},
	})
	defer func() { _ = tx.Rollback(ctx) }()

	// 生产成员类事务形态（service.orgFundPolicyTx）：首语句 LockOrganization → 原语。
	resetErr := make(chan error, 1)
	go func() {
		resetErr <- f.repos.WithTx(ctx, func(tx repository.TxStore) error {
			if err := tx.LockOrganization(ctx, f.org.ID); err != nil {
				return err
			}
			_, err := tx.ResetOrgMemberBudget(ctx, f.org.ID, f.member.ID, f.owner.ID)
			return err
		})
	}()
	waitBackendLockWait(t, monitor)

	execInTx(t, tx, "A 更新 org_members（P1 替换写第 ② 步）",
		`UPDATE public.org_members SET role = 'member', updated_at = now()
		  WHERE org_id = $1 AND user_id = $2`, f.org.ID, f.member.ID)
	require.NoError(t, tx.Commit(ctx), "预锁会话提交必须成功")
	require.NoError(t, <-resetErr, "reset 在 organizations 首锁修复后不得死锁/失败")

	var used int64
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT spend_used_millis FROM org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID).Scan(&used))
	require.Zero(t, used, "reset 语义不变：清零已用额")
	var logs int
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT COUNT(*) FROM org_balance_logs WHERE org_id = $1 AND kind = $2`,
		f.org.ID, domain.OrgBalanceKindBudgetReset).Scan(&logs))
	require.Equal(t, 1, logs, "reset 语义不变：恰一行 budget_reset 审计")
}

// ---------------------------------------------------------------------------
// 3. 真函数自然并发（生产事务序，不重试）
// ---------------------------------------------------------------------------

// replaceMembers 真 ReplaceOrgMembers（首语句 lockOrganization 由 repo 保证）。
func (f pgOrgFunds) replaceMembers(t *testing.T) error {
	t.Helper()
	_, err := f.repos.ReplaceOrgMembers(context.Background(), f.org.ID, f.owner.ID,
		[]int64{f.owner.ID, f.member.ID})
	return err
}

// resetBudget 生产成员类事务形态（orgFundPolicyTx）：首语句 LockOrganization → 原语。
func (f pgOrgFunds) resetBudget(t *testing.T) error {
	t.Helper()
	ctx := context.Background()
	return f.repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockOrganization(ctx, f.org.ID); err != nil {
			return err
		}
		_, err := tx.ResetOrgMemberBudget(ctx, f.org.ID, f.member.ID, f.owner.ID)
		return err
	})
}

// transferPredicted P4 转账**预测序**（K7′ §9.1：`org_wallets → organizations
// (FOR KEY SHARE) → org_members → users`）的语句级重放——P4 尚未实现，但锁序是
// 结构性契约，必须先在真库上钉住它与 org 结算车道不成环。
func (f pgOrgFunds) transferPredicted(t *testing.T) error {
	t.Helper()
	ctx := context.Background()
	conn := pgSharedConn(t)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stmts := []struct {
		sql  string
		args []any
	}{
		// T1 钱包锚（FOR UPDATE）。
		{`SELECT org_id FROM public.org_wallets WHERE org_id = $1 FOR UPDATE`, []any{f.org.ID}},
		// T2 organizations 排序锚（KEY SHARE；不得用 FOR UPDATE / lockOrganization）。
		{`SELECT id FROM public.organizations WHERE id = $1 FOR KEY SHARE`, []any{f.org.ID}},
		// T3 K9 事务内二次 owner 校验（M）。
		{`SELECT role FROM public.org_members
		   WHERE org_id = $1 AND user_id = $2 FOR UPDATE`, []any{f.org.ID, f.owner.ID}},
		// T4 users 最后（条件 UPDATE = NO KEY UPDATE；本重放只取锁不改值）。
		{`UPDATE public.users SET balance = balance WHERE id = $1`, []any{f.member.ID}},
		// T5 钱包已在 T1 持锁。
		{`UPDATE public.org_wallets SET balance = balance, updated_at = now()
		   WHERE org_id = $1`, []any{f.org.ID}},
		// T6 流水（FK organizations KEY SHARE 已在 T2 持）。
		{`INSERT INTO public.org_balance_logs
		    (org_id, kind, amount, balance_after, receivables_after)
		  SELECT $1, $2, 1, balance, receivables FROM public.org_wallets WHERE org_id = $1`,
			[]any{f.org.ID, domain.OrgBalanceKindTransferOut}},
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s.sql, s.args...); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// TestPGOrgConcurrentPairsSafe 真函数自然并发：两路同时起跑（channel 屏障，无 sleep），
// 断言不出现 40P01。每对 8 轮，每轮独立夹具（同一 clone 库内邮箱/组织名逐轮唯一）。
//
// 覆盖 K7′ 矩阵里的生产路径对：credit × settle（S×C）、settle × settle（同类并发，
// 生产由 billing advisory lock 串行，这里故意去掉串行验证语句自身无环）、
// reset × settle（R×S）、credit × replace（C×P）、transfer 预测序 × settle（T×S）。
func TestPGOrgConcurrentPairsSafe(t *testing.T) {
	const rounds = 8
	type pair struct {
		name string
		// a/b 返回 error；nil = 本路成功。
		a, b func(f pgOrgFunds, t *testing.T) error
	}
	pairs := []pair{
		{"settle_x_replace", func(f pgOrgFunds, t *testing.T) error {
			_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
			return err
		}, func(f pgOrgFunds, t *testing.T) error {
			return f.replaceMembers(t)
		}},
		{"reset_x_replace", func(f pgOrgFunds, t *testing.T) error {
			return f.resetBudget(t)
		}, func(f pgOrgFunds, t *testing.T) error {
			return f.replaceMembers(t)
		}},
		{"credit_x_settle", func(f pgOrgFunds, t *testing.T) error {
			return f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
				_, _, err := tx.CreditOrgWallet(context.Background(), f.org.ID, 150,
					domain.OrgBalanceKindAdminCredit, nil, nil, nil)
				return err
			})
		}, func(f pgOrgFunds, t *testing.T) error {
			_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
			return err
		}},
		{"settle_x_settle", func(f pgOrgFunds, t *testing.T) error {
			_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
			return err
		}, func(f pgOrgFunds, t *testing.T) error {
			_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
			return err
		}},
		{"reset_x_settle", func(f pgOrgFunds, t *testing.T) error {
			return f.resetBudget(t)
		}, func(f pgOrgFunds, t *testing.T) error {
			_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
			return err
		}},
		{"credit_x_replace", func(f pgOrgFunds, t *testing.T) error {
			return f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
				_, _, err := tx.CreditOrgWallet(context.Background(), f.org.ID, 150,
					domain.OrgBalanceKindAdminCredit, nil, nil, nil)
				return err
			})
		}, func(f pgOrgFunds, t *testing.T) error {
			return f.replaceMembers(t)
		}},
		{"transfer_x_settle", func(f pgOrgFunds, t *testing.T) error {
			return f.transferPredicted(t)
		}, func(f pgOrgFunds, t *testing.T) error {
			_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
			return err
		}},
	}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			for round := 0; round < rounds; round++ {
				f := newPGOrgFundsRound(t, round)
				_ = f.seedOrgRows(t, 1, 120)

				start := make(chan struct{})
				var (
					wg     sync.WaitGroup
					errs   [2]error
					finish = make(chan struct{})
				)
				run := func(idx int, fn func(pgOrgFunds, *testing.T) error) {
					defer wg.Done()
					<-start
					errs[idx] = fn(f, t)
				}
				wg.Add(2)
				go run(0, p.a)
				go run(1, p.b)
				close(start)
				go func() { wg.Wait(); close(finish) }()
				<-finish

				for i, err := range errs {
					require.False(t, isDeadlockErr(err),
						"round %d / %s / 第 %d 路：出现 40P01（K7′ 锁序回归，结构性环不允许靠重试掩盖）：%v",
						round, p.name, i, err)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. 7 组合 × 250 轮真函数压测（报告证据生成器；CI 不跑）
// ---------------------------------------------------------------------------

// TestPGOrgLockStressPairs 按 K7′ 裁决报告的压测口径复跑 7 个组合：每轮两路真函数
// 同时起跑，共 250 轮 = 每组合 500 次调用。**只统计 40P01**（其余错误单列：settle ×
// settle 的 errConcurrentMark 是下周期重放的正常信号，不是死锁）。
//
// 启用方式（分钟级，故默认 skip）：
//
//	$env:TEST_ORG_LOCK_STRESS='1'
//	go test ./internal/repository/ -run TestPGOrgLockStressPairs -count=1 -v -timeout 60m
func TestPGOrgLockStressPairs(t *testing.T) {
	if os.Getenv("TEST_ORG_LOCK_STRESS") != "1" {
		t.Skip("压测证据生成器：设 TEST_ORG_LOCK_STRESS=1 才跑（7 组合 × 500 次真函数调用，分钟级）")
	}
	const rounds = 250
	type combo struct {
		name string
		a, b func(f pgOrgFunds, t *testing.T) error
	}
	credit := func(f pgOrgFunds, t *testing.T) error {
		return f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
			_, _, err := tx.CreditOrgWallet(context.Background(), f.org.ID, 150,
				domain.OrgBalanceKindAdminCredit, nil, nil, nil)
			return err
		})
	}
	settle := func(f pgOrgFunds, t *testing.T) error {
		_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
		return err
	}
	combos := []combo{
		{"credit_x_settle", credit, settle},
		{"reset_x_settle", func(f pgOrgFunds, t *testing.T) error { return f.resetBudget(t) }, settle},
		{"replace_x_settle", func(f pgOrgFunds, t *testing.T) error { return f.replaceMembers(t) }, settle},
		{"reset_x_replace", func(f pgOrgFunds, t *testing.T) error { return f.resetBudget(t) },
			func(f pgOrgFunds, t *testing.T) error { return f.replaceMembers(t) }},
		{"credit_x_replace", credit, func(f pgOrgFunds, t *testing.T) error { return f.replaceMembers(t) }},
		{"credit_x_reset", credit, func(f pgOrgFunds, t *testing.T) error { return f.resetBudget(t) }},
		{"settle_x_settle", settle, settle},
	}
	for ci, c := range combos {
		// 每组合一个夹具：状态随轮次累积，但不影响锁序统计（本轮只为 40P01）。
		// round 下标错开邮箱/组织名（同一 clone 库内必须唯一）。
		f := newPGOrgFundsRound(t, ci)
		var deadlocks, others int
		var otherSamples []string
		for round := 0; round < rounds; round++ {
			_ = f.seedOrgRows(t, 1, 1) // 每轮一行待结算，保证 settle 有事可做
			start := make(chan struct{})
			var (
				wg   sync.WaitGroup
				errs [2]error
			)
			wg.Add(2)
			for i, fn := range []func(pgOrgFunds, *testing.T) error{c.a, c.b} {
				go func(i int, fn func(pgOrgFunds, *testing.T) error) {
					defer wg.Done()
					<-start
					errs[i] = fn(f, t)
				}(i, fn)
			}
			close(start)
			wg.Wait()
			for _, err := range errs {
				if err == nil {
					continue
				}
				if isDeadlockErr(err) {
					deadlocks++
					continue
				}
				others++
				if len(otherSamples) < 3 {
					otherSamples = append(otherSamples, err.Error())
				}
			}
		}
		t.Logf("  %-16s total=%d deadlock40P01=%d conflict=0 other=%d",
			c.name, rounds*2, deadlocks, others)
		if others > 0 {
			t.Logf("  %-16s other 样例：%v", c.name, otherSamples)
		}
		require.Zero(t, deadlocks, "%s：%d/%d 出现 40P01（K7′ 锁序回归）", c.name, deadlocks, rounds*2)
	}
}

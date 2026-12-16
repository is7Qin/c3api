// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 组织资金面（0018 / K7 / K8 / §7）的真库门禁：
//   - 钱包行恒存在（建组织同事务插入）；
//   - A′ 部分覆盖 + 应收：走 LEAST/GREATEST 全额/部分/全欠三态 + settle_arrears 流水
//     的唯一性（amount=shortfall、covered=delta-shortfall、last_usage_id=批内 MAX(id)）；
//   - 幽灵（钱包行缺失 = 数据损坏）只标记 + 计数，绝不回落成员个人；
//   - request_key 幂等（credit/debit 重放不二次记账）；
//   - **守恒与对账**：Σ(org 行 cost) == Δbalance + Δreceivables；
//     settled_cost_total == I − O − W + R + WO（DROP-safe 主判据）；
//   - 成员额度两态：limit=0 清 used、budget reset 写审计行、超额累加在 org 车道内。

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

type pgOrgFunds struct {
	repos  *repository.Repository
	conn   *pgx.Conn
	org    *domain.Organization
	owner  *domain.User
	member *domain.User
}

func newPGOrgFunds(t *testing.T) pgOrgFunds { return newPGOrgFundsRound(t, -1) }

// newPGOrgFundsRound 同 newPGOrgFunds，但允许同一测试内造多轮独立夹具
// （pgtest.Clone 对同一测试是同一个库 ⇒ email/身份必须逐轮唯一）。
func newPGOrgFundsRound(t *testing.T, round int) pgOrgFunds {
	t.Helper()
	suffix := ""
	if round >= 0 {
		suffix = fmt.Sprintf("-%d", round)
	}
	f := pgOrgFunds{repos: newPGReposShared(t), conn: pgSharedConn(t)}
	ctx := context.Background()
	require.NoError(t, f.repos.EnsureUsageLogPartitioned(ctx, cursorSeedTime))
	var err error
	f.owner, err = f.repos.CreateUser(ctx, &domain.User{
		Email: "funds-owner" + suffix + "@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	f.member, err = f.repos.CreateUser(ctx, &domain.User{
		Email: "funds-member" + suffix + "@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	f.org, err = f.repos.CreateOrganization(ctx, "funds-org"+suffix, f.owner.ID)
	require.NoError(t, err)
	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, f.member.ID})
	require.NoError(t, err)
	return f
}

// tx 在调用方事务内执行 fn（生产**钱包类**事务形态：不预锁组织行——首锁是原语里
// 的 org_wallets 行，见 service.orgFundWalletTx）。
func (f pgOrgFunds) tx(t *testing.T, fn func(tx repository.TxStore) error) {
	t.Helper()
	require.NoError(t, f.repos.WithTx(context.Background(), fn))
}

// policyTx 在调用方事务内执行**成员类**原语（budget reset / 成员额度）：生产形态是
// service.orgFundPolicyTx —— **首语句** LockOrganization（organizations 锚），
// 原语随后锁 org_members。
func (f pgOrgFunds) policyTx(t *testing.T, fn func(tx repository.TxStore) error) {
	t.Helper()
	require.NoError(t, f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
		if err := tx.LockOrganization(context.Background(), f.org.ID); err != nil {
			return err
		}
		return fn(tx)
	}))
}

func (f pgOrgFunds) credit(t *testing.T, amount int64, requestKey *string) (*domain.OrgWallet, bool) {
	t.Helper()
	var (
		w   *domain.OrgWallet
		dup bool
	)
	f.tx(t, func(tx repository.TxStore) error {
		var err error
		w, dup, err = tx.CreditOrgWallet(context.Background(), f.org.ID, amount,
			domain.OrgBalanceKindAdminCredit, requestKey, nil, nil)
		return err
	})
	return w, dup
}

func (f pgOrgFunds) debit(t *testing.T, amount int64, requestKey *string) (*domain.OrgWallet, bool, error) {
	t.Helper()
	var (
		w   *domain.OrgWallet
		dup bool
		err error
	)
	txErr := f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
		w, dup, err = tx.DebitOrgWallet(context.Background(), f.org.ID, amount,
			domain.OrgBalanceKindAdminDebit, requestKey, nil, nil)
		return err
	})
	return w, dup, txErr
}

func (f pgOrgFunds) writeOff(t *testing.T, amount int64) (*domain.OrgWallet, error) {
	t.Helper()
	var (
		w   *domain.OrgWallet
		err error
	)
	txErr := f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
		w, _, err = tx.WriteOffOrgWallet(context.Background(), f.org.ID, amount, nil, nil, nil)
		return err
	})
	return w, txErr
}

// seedOrgRows 落 n 行组织付款账单（用户 = member；payer_kind='org'）。
func (f pgOrgFunds) seedOrgRows(t *testing.T, n int, cost int64) []int64 {
	t.Helper()
	batch := make([]*domain.UsageLog, n)
	for i := range batch {
		l := cursorLog(f.member.ID, cost)
		kind, payerID := "org", f.org.ID
		l.PayerKind, l.PayerID = &kind, &payerID
		batch[i] = l
	}
	require.NoError(t, f.repos.Usages.InsertBatch(context.Background(), batch))
	ids := make([]int64, 0, n)
	rows, err := f.conn.Query(context.Background(),
		`SELECT id FROM usage_logs WHERE payer_kind = 'org' AND payer_id = $1 ORDER BY id`, f.org.ID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func (f pgOrgFunds) wallet(t *testing.T) *domain.OrgWallet {
	t.Helper()
	w, err := f.repos.GetOrgWallet(context.Background(), f.org.ID)
	require.NoError(t, err)
	return w
}

type orgLogAgg struct {
	I, O, W, R  int64
	WO          int64
	Arrears     int64
	ArrearsRows int
	AllRows     int
}

// ledgerAgg 台账聚合（对账等式各面）。I/O/WO 只认词表常量，不写字面量。
func (f pgOrgFunds) ledgerAgg(t *testing.T) orgLogAgg {
	t.Helper()
	ctx := context.Background()
	var agg orgLogAgg
	sum := func(kinds []string) int64 {
		rows, err := f.conn.Query(ctx,
			`SELECT COALESCE(SUM(amount),0) FROM org_balance_logs WHERE org_id = $1 AND kind = ANY($2::text[])`,
			f.org.ID, kinds)
		require.NoError(t, err)
		defer rows.Close()
		var v int64
		if rows.Next() {
			require.NoError(t, rows.Scan(&v))
		}
		require.NoError(t, rows.Err())
		return v
	}
	agg.I = sum(domain.OrgFundsInflowKinds)
	agg.O = sum(domain.OrgFundsOutflowKinds)
	agg.WO = sum([]string{domain.OrgBalanceKindWriteOff})
	agg.Arrears = sum([]string{domain.OrgBalanceKindSettleArrears})
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT COUNT(*) FILTER (WHERE kind = 'settle_arrears'), COUNT(*)
		   FROM org_balance_logs WHERE org_id = $1`, f.org.ID).Scan(&agg.ArrearsRows, &agg.AllRows))
	w := f.wallet(t)
	agg.W, agg.R = w.Balance, w.Receivables
	return agg
}

// billingStats 全表已计费行数 + Σcost（守恒判据的 org 面）。
func (f pgOrgFunds) billedOrgSum(t *testing.T) (int, int64) {
	t.Helper()
	var (
		n   int
		sum int64
	)
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT COUNT(*), COALESCE(SUM(cost),0) FROM usage_logs
		  WHERE payer_kind = 'org' AND payer_id = $1 AND billed`, f.org.ID).Scan(&n, &sum))
	return n, sum
}

// TestPGOrgWalletExistsWithOrganization 钱包行恒存在：建组织同一条数据修改 CTE
// 插入钱包行（消灭「建了组织但没钱包」这一整类）。
func TestPGOrgWalletExistsWithOrganization(t *testing.T) {
	f := newPGOrgFunds(t)
	w := f.wallet(t)
	require.Equal(t, f.org.ID, w.OrgID)
	require.Zero(t, w.Balance)
	require.Zero(t, w.Receivables)
	require.Zero(t, w.SettledCostTotal)
}

// TestPGOrgSettlePartialCoverage A′ 部分覆盖：100 余额 / 150 账单 ⇒
// balance=0、receivables=50、settled_cost_total=150、流水恰 1 行
// settle_arrears(amount=50, covered=100, last_usage_id=MAX(id))；行 billed。
func TestPGOrgSettlePartialCoverage(t *testing.T) {
	f := newPGOrgFunds(t)
	_, _ = f.credit(t, 100, nil)
	ids := f.seedOrgRows(t, 1, 150)

	res, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.BatchRows)
	require.Equal(t, int64(1), res.Marked)
	require.Zero(t, res.Quarantined)
	require.Equal(t, int64(1), res.ArrearsLogged, "shortfall>0 ⇒ 恰一行 settle_arrears")
	require.Len(t, res.Wallets, 1)
	require.Equal(t, int64(0), res.Wallets[0].Balance)

	w := f.wallet(t)
	require.Zero(t, w.Balance)
	require.Equal(t, int64(50), w.Receivables, "差额进应收（A′：covered=LEAST(balance,delta)）")
	require.Equal(t, int64(150), w.SettledCostTotal, "封账累加器 + delta")

	var (
		kind    string
		amount  int64
		covered int64
		lastID  int64
	)
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT kind, amount, COALESCE(covered,0), COALESCE(last_usage_id,0)
		   FROM org_balance_logs WHERE org_id = $1 AND kind = $2`,
		f.org.ID, domain.OrgBalanceKindSettleArrears).Scan(&kind, &amount, &covered, &lastID))
	require.Equal(t, domain.OrgBalanceKindSettleArrears, kind)
	require.Equal(t, int64(50), amount, "settle_arrears.amount = shortfall（进了应收的钱）")
	require.Equal(t, int64(100), covered, "covered = delta - shortfall（真正扣到的钱）")
	require.Equal(t, ids[0], lastID, "last_usage_id = 批内 MAX(id)（按 id 区间重放归属）")

	n, sum := f.billedOrgSum(t)
	require.Equal(t, 1, n, "org 行必须被标记 billed")
	require.Equal(t, int64(150), sum, "Σorg 行 cost 保持原值（账本不被改写）")
}

// TestPGOrgSettleFullyPaid 付得清：200 余额 / 150 账单 ⇒ 50/0，**无**流水行。
func TestPGOrgSettleFullyPaid(t *testing.T) {
	f := newPGOrgFunds(t)
	_, _ = f.credit(t, 200, nil)
	_ = f.seedOrgRows(t, 1, 150)

	res, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	require.Zero(t, res.ArrearsLogged, "全额覆盖不得写欠款流水")

	w := f.wallet(t)
	require.Equal(t, int64(50), w.Balance)
	require.Zero(t, w.Receivables)
	require.Equal(t, int64(150), w.SettledCostTotal)
	var n int
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM org_balance_logs WHERE org_id = $1 AND kind = $2`,
		f.org.ID, domain.OrgBalanceKindSettleArrears).Scan(&n))
	require.Zero(t, n, "结算路径零欠款流水（只有 shortfall>0 才写一行）")
}

// TestPGOrgSettleFullArrears 全欠：0 余额 / 150 账单 ⇒ 0/150 + 欠款流水分文不差。
func TestPGOrgSettleFullArrears(t *testing.T) {
	f := newPGOrgFunds(t)
	_ = f.seedOrgRows(t, 1, 150)
	res, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.ArrearsLogged)
	w := f.wallet(t)
	require.Zero(t, w.Balance)
	require.Equal(t, int64(150), w.Receivables)
	require.Equal(t, int64(150), w.SettledCostTotal)
}

// TestPGOrgSettleGhostWallet 幽灵（钱包行缺失 = 数据损坏）：标记 + 计数 + 绝不
// 回落成员个人余额（把组织欠款静默转嫁给个人是资金事故）。
func TestPGOrgSettleGhostWallet(t *testing.T) {
	f := newPGOrgFunds(t)
	_ = f.seedOrgRows(t, 1, 150)
	// 制造幽灵：直接删钱包行（生产不可能出现，只有数据损坏）。
	_, err := f.conn.Exec(context.Background(),
		`DELETE FROM org_wallets WHERE org_id = $1`, f.org.ID)
	require.NoError(t, err)

	res, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.Quarantined, "钱包行缺失 ⇒ 幽灵计数")
	require.Empty(t, res.Wallets, "幽灵组织的钱包行不存在 ⇒ 没有可刷新的余额对（绝不伪造）")
	n, _ := f.billedOrgSum(t)
	require.Equal(t, 1, n, "幽灵行仍必须标记 billed（不卡游标）")
	// 成员个人余额零变动。
	u, err := f.repos.GetUser(context.Background(), f.member.ID)
	require.NoError(t, err)
	require.Zero(t, u.Balance, "绝不回落成员个人余额")
}

// TestPGOrgWalletIdempotentReplay request_key 幂等（org 作用域）：同 key 重放
// 返回（钱包, duplicated=true）且**不二次记账**。
func TestPGOrgWalletIdempotentReplay(t *testing.T) {
	f := newPGOrgFunds(t)
	key := "credit-key-1"
	w1, created1 := f.credit(t, 100, &key)
	require.True(t, created1, "首次写入 created=true")
	require.Equal(t, int64(100), w1.Balance)
	w2, created2 := f.credit(t, 100, &key)
	require.False(t, created2, "同 request_key ⇒ 幂等重放（created=false，未再次记账）")
	require.Equal(t, int64(100), w2.Balance, "重放不得二次入账")
	w := f.wallet(t)
	require.Equal(t, int64(100), w.Balance)
	var logs int
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM org_balance_logs WHERE org_id = $1 AND request_key = $2`,
		f.org.ID, key).Scan(&logs))
	require.Equal(t, 1, logs, "同 key 恰一行流水")

	// 不同 key 正常二次入账。
	key2 := "credit-key-2"
	w3, _ := f.credit(t, 50, &key2)
	require.Equal(t, int64(150), w3.Balance)
}

func TestPGOrgTransferReplayFacts(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := t.Context()
	f.setPersonalBalance(t, f.owner.ID, 1000)
	in := domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 300, RequestKey: "in"}
	out := domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID, TargetUserID: f.member.ID,
		Direction: domain.OrgTransferDirectionOut, AmountMillis: 120, RequestKey: "out"}
	_, err := f.transfer(t, &in)
	require.NoError(t, err)
	_, err = f.transfer(t, &out)
	require.NoError(t, err)

	// 隐式本人和显式本人是同一交易；回执为原交易 + 当前快照。
	in.TargetUserID = f.owner.ID
	got, err := f.transfer(t, &in)
	require.NoError(t, err)
	require.True(t, got.Duplicated)
	require.Equal(t, in.Direction, got.Direction)
	require.Equal(t, in.AmountMillis, got.AmountMillis)
	require.Equal(t, f.owner.ID, got.TargetUserID)
	require.Equal(t, f.memberFunds(t, f.owner.ID), got.TargetFunds)
	require.EqualValues(t, 180, got.Wallet.Balance)

	check := func(name string, req domain.OrgTransferRequest, want error) {
		t.Run(name, func(t *testing.T) {
			_, err := f.transfer(t, &req)
			require.ErrorIs(t, err, want)
		})
	}
	changed := out
	changed.RequestKey = in.RequestKey
	check("in 300 then out 120", changed, repository.ErrConflict)
	changed = in
	changed.Direction = domain.OrgTransferDirectionOut
	check("direction", changed, repository.ErrConflict)
	changed = out
	changed.AmountMillis++
	check("amount", changed, repository.ErrConflict)
	changed = out
	changed.TargetUserID = 0
	check("target", changed, repository.ErrConflict)

	_, err = f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.member.ID, []int64{f.owner.ID, f.member.ID})
	require.NoError(t, err)
	check("former owner", out, repository.ErrNotFound)
	changed = out
	changed.ActorID = f.member.ID
	check("new owner same target", changed, repository.ErrConflict)
	_, err = f.conn.Exec(ctx, `UPDATE org_members SET status = 'removed' WHERE org_id = $1 AND user_id = $2`, f.org.ID, f.member.ID)
	require.NoError(t, err)
	check("inactive owner", changed, repository.ErrNotFound)

	require.EqualValues(t, 180, f.wallet(t).Balance)
	require.EqualValues(t, 700, f.userBalance(t, f.owner.ID))
	require.EqualValues(t, 120, f.userBalance(t, f.member.ID))
	require.EqualValues(t, 2, f.orgAuditCount(t, ""))
	require.EqualValues(t, 2, f.ledgerAgg(t).AllRows)
	for _, id := range []int64{f.owner.ID, f.member.ID} {
		n, _ := f.transferUserLogAgg(t, id)
		require.EqualValues(t, 1, n)
	}
}

func TestPGOrgTransferReplayRequiresMatchingAudit(t *testing.T) {
	f := newPGOrgFunds(t)
	req := domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 50, RequestKey: "audit"}
	f.setPersonalBalance(t, f.owner.ID, 100)
	_, err := f.transfer(t, &req)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, key string
		action    domain.OrgAuditAction
		actor     int64
		target    *int64
	}{
		{"wrong actor", req.RequestKey, domain.OrgAuditActionTransferIn, f.member.ID, &f.owner.ID},
		{"wrong action", req.RequestKey, domain.OrgAuditActionTransferOut, f.owner.ID, &f.owner.ID},
		{"no target", req.RequestKey, domain.OrgAuditActionTransferIn, f.owner.ID, nil},
		{"missing audit", "different-key", domain.OrgAuditActionTransferIn, f.owner.ID, &f.owner.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.conn.Exec(t.Context(), `UPDATE org_audit_log SET request_key=$1, action=$2, actor_id=$3, target_user_id=$4 WHERE org_id=$5`,
				tc.key, tc.action, tc.actor, tc.target, f.org.ID)
			require.NoError(t, err)
			_, err = f.transfer(t, &req)
			require.ErrorIs(t, err, repository.ErrConflict)
		})
	}
	require.EqualValues(t, 50, f.wallet(t).Balance)
	require.EqualValues(t, 50, f.userBalance(t, f.owner.ID))
	require.EqualValues(t, 1, f.ledgerAgg(t).AllRows)
}

func TestPGOrgWalletReplaySharedKey(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := t.Context()
	key := "admin"
	credit := func(key string, amount int64, actor *int64) error {
		return f.repos.WithTx(ctx, func(tx repository.TxStore) error {
			_, _, err := tx.CreditOrgWallet(ctx, f.org.ID, amount, domain.OrgBalanceKindAdminCredit, &key, actor, nil)
			return err
		})
	}
	require.NoError(t, credit(key, 50, &f.owner.ID))
	require.NoError(t, credit(key, 50, &f.owner.ID))
	t.Run("actor", func(t *testing.T) { require.ErrorIs(t, credit(key, 50, &f.member.ID), repository.ErrConflict) })
	t.Run("no actor", func(t *testing.T) { require.ErrorIs(t, credit(key, 50, nil), repository.ErrConflict) })
	t.Run("amount", func(t *testing.T) { require.ErrorIs(t, credit(key, 49, &f.owner.ID), repository.ErrConflict) })
	req := domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 50, RequestKey: key}
	f.setPersonalBalance(t, f.owner.ID, 50)
	t.Run("admin to transfer", func(t *testing.T) {
		_, err := f.transfer(t, &req)
		require.ErrorIs(t, err, repository.ErrConflict)
	})
	req.RequestKey = "transfer"
	_, err := f.transfer(t, &req)
	require.NoError(t, err)
	t.Run("transfer to admin", func(t *testing.T) {
		require.ErrorIs(t, credit(req.RequestKey, 50, &f.owner.ID), repository.ErrConflict)
	})
	key = "debit"
	_, created, err := f.debit(t, 50, &key)
	require.NoError(t, err)
	require.True(t, created)
	t.Run("debit to credit", func(t *testing.T) { require.ErrorIs(t, credit(key, 50, nil), repository.ErrConflict) })
	t.Run("nil actor to actor", func(t *testing.T) {
		err := f.repos.WithTx(ctx, func(tx repository.TxStore) error {
			_, _, err := tx.DebitOrgWallet(ctx, f.org.ID, 50, domain.OrgBalanceKindAdminDebit, &key, &f.owner.ID, nil)
			return err
		})
		require.ErrorIs(t, err, repository.ErrConflict)
	})
	require.EqualValues(t, 50, f.wallet(t).Balance)
	require.EqualValues(t, 3, f.ledgerAgg(t).AllRows)
}

func TestPGOrgWalletWriteOffReplay(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := t.Context()
	f.seedOrgRows(t, 1, 150)
	_, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	key := "write-off"
	write := func(amount int64, actor *int64) (bool, error) {
		var created bool
		err := f.repos.WithTx(ctx, func(tx repository.TxStore) error {
			var err error
			_, created, err = tx.WriteOffOrgWallet(ctx, f.org.ID, amount, &key, actor, nil)
			return err
		})
		return created, err
	}
	created, err := write(50, nil)
	require.NoError(t, err)
	require.True(t, created)
	created, err = write(50, nil)
	require.NoError(t, err)
	require.False(t, created)
	_, err = write(50, &f.owner.ID)
	require.ErrorIs(t, err, repository.ErrConflict)
	_, err = write(51, nil)
	require.ErrorIs(t, err, repository.ErrConflict)
	require.EqualValues(t, 100, f.wallet(t).Receivables)
	require.EqualValues(t, 1, f.countOrgLedgerKind(t, domain.OrgBalanceKindWriteOff))
}

// TestPGOrgWalletCreditCoversReceivables 充值时**先抵应收**再入余额。
func TestPGOrgWalletCreditCoversReceivables(t *testing.T) {
	f := newPGOrgFunds(t)
	_, _ = f.credit(t, 100, nil)
	_ = f.seedOrgRows(t, 1, 150)
	_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(50), f.wallet(t).Receivables)

	w, _ := f.credit(t, 80, nil)
	require.Zero(t, w.Receivables, "先抵应收 50")
	require.Equal(t, int64(30), w.Balance, "余量入余额")
}

// TestPGOrgWalletDebitInsufficient 扣款余额不足 ⇒ ErrConflict（service 映射 409）。
func TestPGOrgWalletDebitInsufficient(t *testing.T) {
	f := newPGOrgFunds(t)
	_, _ = f.credit(t, 50, nil)
	w, _, txErr := f.debit(t, 80, nil)
	require.ErrorIs(t, txErr, repository.ErrConflict, "balance < amount ⇒ 409 语义")
	require.Nil(t, w)
	require.Equal(t, int64(50), f.wallet(t).Balance, "失败不得改动钱包")
}

// TestPGOrgMemberBudgetLimitZeroClearsUsed K8：写 limit=0（改为不限）必须**同时**
// 清零 spend_used_millis（key_repo 先例的两条理由）。
func TestPGOrgMemberBudgetLimitZeroClearsUsed(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()
	limit1, limit0 := int64(1000), int64(0)
	f.policyTx(t, func(tx repository.TxStore) error {
		_, err := tx.UpdateOrgMemberFunds(ctx, &domain.OrgMemberFundPatch{
			OrgID: f.org.ID, UserID: f.member.ID, SpendLimitMillis: &limit1,
		})
		return err
	})
	// 制造已用额：org 车道结算会累加（见下一条用例），这里直接写库模拟已消耗。
	_, err := f.conn.Exec(ctx, `UPDATE org_members SET spend_used_millis = 400 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID)
	require.NoError(t, err)

	var m *domain.OrgFundMember
	f.policyTx(t, func(tx repository.TxStore) error {
		var err error
		m, err = tx.UpdateOrgMemberFunds(ctx, &domain.OrgMemberFundPatch{
			OrgID: f.org.ID, UserID: f.member.ID, SpendLimitMillis: &limit0,
		})
		return err
	})
	require.Equal(t, int64(0), m.SpendLimitMillis, "0 = 不限")
	require.Zero(t, m.SpendUsedMillis, "写 0 时必须同时清 used（不得把历史消费带进下一次设额）")
}

// TestPGOrgSettleAccumulatesMemberBudget 额度累加只在 org 车道 CTE 内，且守卫
// `spend_limit_millis > 0`：无限制成员天然 no-op，有上限成员累加 delta。
func TestPGOrgSettleAccumulatesMemberBudget(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()
	_, _ = f.credit(t, 500, nil)
	_ = f.seedOrgRows(t, 1, 150)

	// 无限制（默认 0）：结算后 used 仍为 0（守卫 no-op）。
	_, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	var used int64
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT spend_used_millis FROM org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID).Scan(&used))
	require.Zero(t, used, "spend_limit_millis=0（不限）⇒ 不累加")

	// 设上限后结算：used += delta。
	limit := int64(1000)
	f.policyTx(t, func(tx repository.TxStore) error {
		_, e := tx.UpdateOrgMemberFunds(ctx, &domain.OrgMemberFundPatch{
			OrgID: f.org.ID, UserID: f.member.ID, SpendLimitMillis: &limit,
		})
		return e
	})
	_ = f.seedOrgRows(t, 1, 120)
	res, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), res.BudgetedMembers)
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT spend_used_millis FROM org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID).Scan(&used))
	require.Equal(t, int64(120), used, "有上限成员在结算同一语句里累加 delta")
}

// TestPGOrgBudgetResetAudit 额度重置：清零 used + 写 budget_reset 审计行
// （P3 没有 org_audit_log；本阶段审计落 org_balance_logs，brief §五允许的选择）。
func TestPGOrgBudgetResetAudit(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()
	_, err := f.conn.Exec(ctx, `UPDATE org_members SET spend_used_millis = 40 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID)
	require.NoError(t, err)
	var prev int64
	f.policyTx(t, func(tx repository.TxStore) error {
		var e error
		prev, e = tx.ResetOrgMemberBudget(ctx, f.org.ID, f.member.ID, f.owner.ID)
		return e
	})
	require.Equal(t, int64(40), prev, "返回重置前已用额")
	var used int64
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT spend_used_millis FROM org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID).Scan(&used))
	require.Zero(t, used)
	var (
		kind   string
		amount int64
	)
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT kind, amount FROM org_balance_logs WHERE org_id = $1 AND kind = $2`,
		f.org.ID, domain.OrgBalanceKindBudgetReset).Scan(&kind, &amount))
	require.Equal(t, int64(40), amount, "审计行记被清掉的累计已用额")
}

// TestPGOrgFundsConservationAndReconciliation 守恒 + 对账（P3 硬门）：
//   - 守恒：Σ(org 行 cost) == Δbalance + Δreceivables；
//   - 对账（DROP-safe）：settled_cost_total == I − O − W + R + WO，
//     kind 词表与 service 白名单共用 domain 常量（见 ledgerAgg）。
func TestPGOrgFundsConservationAndReconciliation(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()

	_, _ = f.credit(t, 300, nil) // I = 300
	_ = f.seedOrgRows(t, 2, 200) // Σorg cost = 400
	before := f.wallet(t)

	res, err := f.repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(2), res.BatchRows)

	afterSettle := f.wallet(t)
	// 守恒：Σcost == -Δbalance + Δreceivables（应收是「钱的一部分」，不是损失；
	// Δ 以**结算前**的钱包状态为基准）。
	_, billed := f.billedOrgSum(t)
	require.Equal(t, int64(400), billed)
	require.Equal(t, billed,
		(before.Balance-afterSettle.Balance)+(afterSettle.Receivables-before.Receivables),
		"Σ(org 行 cost) 必须等于 -Δbalance + Δreceivables")
	require.Zero(t, afterSettle.Balance)
	require.Equal(t, int64(100), afterSettle.Receivables)

	// 核销：WO = 30 ⇒ R 降 30，余额不变。
	_, err = f.writeOff(t, 30)
	require.NoError(t, err)

	agg := f.ledgerAgg(t)
	require.Equal(t, int64(300), agg.I)
	require.Equal(t, int64(0), agg.O)
	require.Equal(t, int64(30), agg.WO)
	require.Equal(t, int64(70), agg.R)
	require.Zero(t, agg.W)
	w := f.wallet(t)
	require.Equal(t, w.SettledCostTotal, agg.I-agg.O-agg.W+agg.R+agg.WO,
		"对账恒等式 settled_cost_total == I − O − W + R + WO（DROP 分区后仍成立）")

	// 出金面：扣款 O 参与等式（先充值让余额足够）。
	_, _ = f.credit(t, 100, nil) // I +100 = 400；先抵应收 70 ⇒ 余额 30
	_, _, txErr := f.debit(t, 30, nil)
	require.NoError(t, txErr) // O = 30
	agg = f.ledgerAgg(t)
	require.Equal(t, int64(400), agg.I)
	require.Equal(t, int64(30), agg.O)
	// 净入金 = 钱包面 + 已结算成本：I − O + WO == W + R + K。
	require.Equal(t, agg.I-agg.O+agg.WO, agg.W+agg.R+w.SettledCostTotal,
		"入金-出金-钱包面（含核销）依然闭合")
	require.Equal(t, w.SettledCostTotal, int64(400), "扣款/核销不得改动封账累加器")
	require.Equal(t, w.SettledCostTotal, agg.I-agg.O-agg.W+agg.R+agg.WO,
		"对账恒等式在出金与核销之后仍成立")
}

// TestPGOrgFundsConcurrentSettleIdentity 并发 credit × 结算的**结构不变量**：
// 无论两事务提交序如何，对账恒等式必须闭合、Σcost 必须被钱包面解释，且**绝不出现
// 双重记账**（每行 cost 只被扣一次 = settled_cost_total 恰等于 Σbilled cost）。
//
// 锁序纪律：本用例的两路都按**生产事务序**（K7′，真库裁决）——
//   - credit 走 orgFundWalletTx：首锁 org_wallets 行（**不** LockOrganization，
//     组织行只由流水的 FK KEY SHARE 在语句末尾取得）；
//   - settle 走 SettleOrgBatch：wallet_pre → org_lock_anchor(organizations KEY SHARE) → members。
//
// 旧版用例给 credit 加了 `LockOrganization` 首句（旧 spec 冻结序），那本身与 org 结算
// 语句成 ABBA（40P01）——测试自己造死锁。锁序回归门在
// `TestPGOrgNoDeadlockSettleReplace` / `TestPGOrgNoDeadlockResetReplace`（确定性交错）。
//
// 注：假阳 settle_arrears（并发 credit 下 shortfall 与 receivables 不同源）在**终态
// 钱包三值上不可观测**（两个变体钱包完全相同，spec PASS 凭据已实测）——它的确定性
// 门在 `TestOrgSettleStatementLocksWalletRow`（计划树的 LockRows 节点）。本用例守的是
// 并发下的记账守恒，不假装能区分那一格。
func TestPGOrgFundsConcurrentSettleIdentity(t *testing.T) {
	const rounds = 15
	for round := 0; round < rounds; round++ {
		f := newPGOrgFundsRound(t, round)
		ctx := context.Background()
		_ = f.seedOrgRows(t, 2, 100)

		start := make(chan struct{})
		var creditErr, settleErr error
		done := make(chan struct{}, 2)
		go func() {
			defer func() { done <- struct{}{} }()
			<-start
			// 生产序：钱包先行，不预锁 organizations（orgFundWalletTx 的形态）。
			creditErr = f.repos.WithTx(ctx, func(tx repository.TxStore) error {
				_, _, e := tx.CreditOrgWallet(ctx, f.org.ID, 150,
					domain.OrgBalanceKindAdminCredit, nil, nil, nil)
				return e
			})
			require.NoError(t, creditErr)
		}()
		go func() {
			defer func() { done <- struct{}{} }()
			<-start
			_, settleErr = f.repos.SettleOrgBatch(ctx, 100, 1, 0)
		}()
		close(start)
		<-done
		<-done
		require.NoError(t, creditErr)
		require.NoError(t, settleErr)

		agg := f.ledgerAgg(t)
		_, billed := f.billedOrgSum(t)
		require.Equal(t, int64(200), billed, "round %d：两行都必须 billed", round)
		require.Equal(t, billed, agg.I-agg.O-agg.W+agg.R+agg.WO,
			"round %d：settled_cost_total == I − O − W + R + WO（并发下仍闭合）", round)
	}
}

// TestPGOrgFundsMathClamp 边界：delta 与 balance 相等时 covered 恰为 delta、
// shortfall 0（LEAST/GREATEST 的等号边界；换成 `<=`/`-1` 之类会把这行错记为部分覆盖）。
func TestPGOrgFundsMathClamp(t *testing.T) {
	f := newPGOrgFunds(t)
	_, _ = f.credit(t, 100, nil)
	_ = f.seedOrgRows(t, 1, 100)
	res, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	require.Zero(t, res.ArrearsLogged, "delta == balance 必须全额覆盖（不写欠款行）")
	w := f.wallet(t)
	require.Zero(t, w.Balance)
	require.Zero(t, w.Receivables)
}

// TestPGOrgWalletMutationUpdatedAt AX7（整支评审 N1 真库实测的失真回归门）：
// admin wallet mutation 的响应 `updated_at` 必须是**本次写入后**的 DB 值。
//
// 修前实测：credit 返回更新前时间（仓储把旧 `w.UpdatedAt` 回填）、debit/write_off 返回
// 零值 `0001-01-01T00:00:00Z`（`writeOrgWallet` 用 exec 不 RETURNING、调用方也不赋值）。
// 根因是**写入路径不取回 DB 侧 now()**，与时区截断无关；契约字段
// （OrganizationWallet.updated_at required date-time）不能拿一个不存在的时刻。
func TestPGOrgWalletMutationUpdatedAt(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)

	// 判据：响应值非零且与写入后的 DB 行**同一时刻**（Equal 用 Instant 比较，不做
	// 时区/struct 逐字段比较——driver 扫描 tz 表达不该让门抖动）。
	assertEchoesDB := func(label string, resp *domain.OrgWallet) {
		t.Helper()
		require.NotNil(t, resp)
		require.False(t, resp.UpdatedAt.IsZero(), "%s 响应的 updated_at 不得为零值", label)
		db, err := f.repos.GetOrgWallet(ctx, f.org.ID)
		require.NoError(t, err)
		require.True(t, db.UpdatedAt.Equal(resp.UpdatedAt),
			"%s 响应的 updated_at 必须是写入后的 DB 值（resp=%s db=%s）",
			label, resp.UpdatedAt.Format(time.RFC3339Nano), db.UpdatedAt.Format(time.RFC3339Nano))
	}

	creditW, _ := f.credit(t, 100, nil)
	assertEchoesDB("credit", creditW)

	debitW, _, err := f.debit(t, 40, nil)
	require.NoError(t, err)
	assertEchoesDB("debit", debitW)

	// write_off 的入口条件是 receivables >= amount：直插应收（结算欠款之外的第二条
	// 造应收路径），核销后同样必须回显写入后的 updated_at。
	_, err = f.conn.Exec(ctx,
		`UPDATE public.org_wallets SET receivables = receivables + 50 WHERE org_id = $1`, f.org.ID)
	require.NoError(t, err)
	writeOffW, err := f.writeOff(t, 30)
	require.NoError(t, err)
	assertEchoesDB("write_off", writeOffW)
}

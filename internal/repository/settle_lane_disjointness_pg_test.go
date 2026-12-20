// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 车道互斥矩阵（spec 2026-12-12-org-shared-balance §13-P3「车道互斥矩阵」）：
// 四条车道（balance / fefo / org / 零价扫）对同一份数据集的取批集合互斥且并集 =
// 全部可计费行；每条车道只动自己那类行的资金面。
//
// 为什么单独一条：`payer_kind IS NULL`（用户两车道）与 `payer_kind='org'`（org 车道）
// 是**正面白名单**——写成补集（IS DISTINCT FROM）会让第三 kind 静默落进用户车道，
// 而三条车道全跑完后的终态（谁被扣了多少钱）是唯一能把「错扣到个人」变成红的判据。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func TestPGSettleLaneDisjointness(t *testing.T) {
	ctx := context.Background()
	repos := newPGReposShared(t)
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, cursorSeedTime))

	u1, err := repos.CreateUser(ctx, &domain.User{Email: "lane-u1@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive})
	require.NoError(t, err)
	u2, err := repos.CreateUser(ctx, &domain.User{Email: "lane-u2@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive})
	require.NoError(t, err)
	owner, err := repos.CreateUser(ctx, &domain.User{Email: "lane-owner@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive})
	require.NoError(t, err)
	org, err := repos.CreateOrganization(ctx, "lane-org", owner.ID)
	require.NoError(t, err)

	require.NoError(t, repos.UpdateUserBalance(ctx, u1.ID, 1000))
	require.NoError(t, repos.UpdateUserBalance(ctx, u2.ID, 1000))
	require.NoError(t, repos.CreateTempBalance(ctx, u2.ID, 500, nil, nil))
	// org 钱包充值 100：**生产钱包事务形态**——不预锁 organizations，首锁是原语内的
	// org_wallets 行（K7′：反序即 credit × settle 的 ABBA，见 service.orgFundWalletTx）。
	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		_, _, e := tx.CreditOrgWallet(ctx, org.ID, 100, domain.OrgBalanceKindAdminCredit, nil, nil, nil)
		return e
	}))

	// 四类行：个人余额 / temp-active / org / 零价。
	seed := func(userID int64, cost int64, payerOrg bool) {
		l := cursorLog(userID, cost)
		if payerOrg {
			kind, pid := "org", org.ID
			l.PayerKind, l.PayerID = &kind, &pid
		}
		require.NoError(t, repos.Usages.InsertBatch(ctx, []*domain.UsageLog{l}))
	}
	seed(u1.ID, 100, false) // balance 车道
	seed(u2.ID, 100, false) // fefo 车道（temp-active）
	seed(u1.ID, 100, true)  // org 车道
	seed(u1.ID, 0, false)   // 零价扫
	seed(u1.ID, 0, true)    // 零价扫（org 付款的免费行）

	// 三结算车道 + 零价扫（镜像 billing.drainLoop 的顺序；k=1 单桶）。
	_, err = repos.SettleBalanceBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	_, err = repos.SettleFefoBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	orgRes, err := repos.SettleOrgBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), orgRes.BatchRows, "org 车道只取 payer_kind='org' 且 cost>0 的行")

	rows, err := repos.FetchUnbilledBatch(ctx, 1000)
	require.NoError(t, err)
	var zeroIDs []int64
	for _, r := range rows {
		if r.Cost <= 0 {
			zeroIDs = append(zeroIDs, r.ID)
		}
	}
	require.Len(t, zeroIDs, 2, "两行零价（个人与 org 付款各一）由零价扫吃")
	require.NoError(t, repos.MarkBilledBulk(ctx, zeroIDs))

	// 终态：每条车道只动自己的资金面。
	u1After, err := repos.GetUser(ctx, u1.ID)
	require.NoError(t, err)
	u2After, err := repos.GetUser(ctx, u2.ID)
	require.NoError(t, err)
	require.Equal(t, int64(900), u1After.Balance, "balance 车道扣个人行 100")
	require.Equal(t, int64(1000), u2After.Balance, "temp-active 用户走 FEFO：余额不动")
	w, err := repos.GetOrgWallet(ctx, org.ID)
	require.NoError(t, err)
	require.Zero(t, w.Balance, "org 车道扣组织钱包 100")
	// FEFO 只吃 temp_balances：回读 temp 行。
	temp, err := repos.ListUserTempBalances(ctx, u2.ID, 0, 0)
	require.NoError(t, err)
	require.Len(t, temp.Rows, 1)
	require.Equal(t, int64(400), temp.Rows[0].Amount, "FEFO 吃 temp 额度 100（不碰余额）")

	// 并集 = 全部可计费行：游标清空。
	rest, err := repos.FetchUnbilledBatch(ctx, 1000)
	require.NoError(t, err)
	require.Empty(t, rest, "四车道跑完后游标必须清空（取批集合互斥且并集 = 全部可计费行）")
}

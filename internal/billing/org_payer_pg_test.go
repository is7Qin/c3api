// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// org_payer_pg_test.go spec §13-P3「同号 id 双主体 **PG** 用例」（fix-round2 AX6-2）。
//
// 单元版（org_drain_wiring_test.go）用 fake loader 构造同号 7/7；本用例把同一判别
// 搬到**真实装载 SQL**上：用户与组织真的同号（organization.id = user.id），
// LoadWallets → 个人钱包快照（余额 + 未过期授信）、LoadOrgWallets → 组织钱包快照，两个命名空间在真实
// 数据形状下也必须隔离。判据：结算后的定向刷新 `SetOrg(orgID, balance)` 只动
// 钱包条目，`BalanceOf(userID)` 逐单位不变（A3 硬门）。

import (
	"context"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	// 数据层测试钩子（pgtest 的 build-time 注册；见 pgrepo/AGENTS.md）。
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// TestSetOrgDoesNotPolluteSameIDUserBalancePG 同号 id 双主体：真实装载器装出的两个
// 快照里，org 定向刷新不得写进个人余额（PG 版 A3 硬门）。
func TestSetOrgDoesNotPolluteSameIDUserBalancePG(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(ctx, entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)

	// ① 用户 id = N（正常注册路径）；组织用**显式 id = N** 直插（两个主体同号），
	//    组织钱包行同 id —— 真实库上「org id 与某 user id 相同」的唯一构造方式。
	user, err := repos.CreateUser(ctx, &domain.User{
		Email: "same-id@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO public.organizations (id, name, created_by) OVERRIDING SYSTEM VALUE
		 VALUES ($1, 'same-id-org', $1)`, user.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO public.org_wallets (org_id, balance, receivables, settled_cost_total)
		 VALUES ($1, 999, 0, 0)`, user.ID)
	require.NoError(t, err)
	require.NoError(t, repos.UpdateUserBalance(ctx, user.ID, 123))

	// ② 真装载器（LoadWallets / LoadOrgWallets 都是生产 SQL）装两域。
	bal := NewBalances(repos, nil)
	require.NoError(t, bal.Reload(ctx))
	require.NoError(t, bal.ReloadOrgFunds(ctx))
	require.True(t, bal.HasOrgFunds())
	before, ok := bal.BalanceOf(user.ID)
	require.True(t, ok, "个人余额快照必须含该用户")
	require.Equal(t, int64(123), before)

	// ③ 结算后的定向刷新：只动 wallets[orgID]，不动 snap[userID]。
	bal.SetOrg(user.ID, 456)
	after, ok := bal.BalanceOf(user.ID)
	require.True(t, ok)
	require.Equal(t, int64(123), after,
		"同号 org id 的 SetOrg 绝不能污染个人余额快照（org/user 是两个命名空间）")
	view := bal.fund.Load()
	require.NotNil(t, view)
	wallet := view.wallets[user.ID]
	require.NotNil(t, wallet, "org 钱包条目必须在资金域快照里")
	require.Equal(t, int64(456), wallet.Load(), "org 钱包条目必须被定向刷新")
}

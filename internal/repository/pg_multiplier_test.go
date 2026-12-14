// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TestPGGroupMultiplierDefault 组倍率默认 10000：Create 缺省（service
// 归一 10000 恒写入）→ ×1；LoadGroupMultipliers 全量读出。
func TestPGGroupMultiplierDefault(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "def-mult", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	require.Equal(t, 10000, g.PriceMultiplier, "Create 缺省 ×1")

	got, err := repos.Groups.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, 10000, got.PriceMultiplier, "roundtrip：读回默认倍率")

	mults, err := repos.Groups.LoadGroupMultipliers(ctx)
	require.NoError(t, err)
	require.Equal(t, 10000, mults[g.ID], "快照含该组默认倍率")
}

// TestPGGroupMultiplierSetUpdate 组倍率显式设置 + 更新：Create 设
// 15000 → 读回；Update 显式 0 = 免费组 → 读回 0；再改 20000 → 读回。
func TestPGGroupMultiplierSetUpdate(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "mult-g", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 15000,
	})
	require.NoError(t, err)
	require.Equal(t, 15000, g.PriceMultiplier, "Create 显式设倍率")

	got, err := repos.Groups.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, 15000, got.PriceMultiplier, "roundtrip：显式倍率读回")

	// Update 恒写入：显式 0 = 免费组
	g.PriceMultiplier = 0
	updated, err := repos.Groups.UpdateGroup(ctx, g)
	require.NoError(t, err)
	require.Equal(t, 0, updated.PriceMultiplier, "Update 显式 0 = 免费组")

	g.PriceMultiplier = 20000
	updated, err = repos.Groups.UpdateGroup(ctx, g)
	require.NoError(t, err)
	require.Equal(t, 20000, updated.PriceMultiplier, "Update 改倍率")
}

// TestPGAssignmentMultiplierRoundtrip 用户-组专属倍率 roundtrip（
// 按组挂载）：设置/读回/清除（nil）/再设置；同用户不同组倍率互不干扰。
func TestPGAssignmentMultiplierRoundtrip(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g1, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "am-g1", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	g2, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "am-g2", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	u := seedPGUser(t, repos, "am@example.com")
	require.NoError(t, repos.GrantGroup(ctx, g1.ID, u.ID))
	require.NoError(t, repos.GrantGroup(ctx, g2.ID, u.ID))

	// 初始：未设置（nil）
	as, err := repos.ListAssignmentsByGroup(ctx, g1.ID)
	require.NoError(t, err)
	require.Len(t, as, 1)
	require.Nil(t, as[0].PriceMultiplier, "Create 未设置 → nil")

	// 设置专属倍率 15000
	require.NoError(t, repos.SetAssignmentMultiplier(ctx, g1.ID, u.ID, new(15000)))
	as, err = repos.ListAssignmentsByGroup(ctx, g1.ID)
	require.NoError(t, err)
	require.NotNil(t, as[0].PriceMultiplier)
	require.Equal(t, 15000, *as[0].PriceMultiplier, "设置读回")

	// 同用户另一组独立（未设置）
	as2, err := repos.ListAssignmentsByGroup(ctx, g2.ID)
	require.NoError(t, err)
	require.Nil(t, as2[0].PriceMultiplier, "同用户不同组倍率独立（按组）")

	// 清除为未设置（nil）
	require.NoError(t, repos.SetAssignmentMultiplier(ctx, g1.ID, u.ID, nil))
	as, err = repos.ListAssignmentsByGroup(ctx, g1.ID)
	require.NoError(t, err)
	require.Nil(t, as[0].PriceMultiplier, "nil 清除为未设置")

	// 设置 0 = 免费
	require.NoError(t, repos.SetAssignmentMultiplier(ctx, g1.ID, u.ID, new(0)))
	as, err = repos.ListAssignmentsByGroup(ctx, g1.ID)
	require.NoError(t, err)
	require.Equal(t, 0, *as[0].PriceMultiplier, "0 = 免费是已设置值")

	// 授予行缺失 → ErrNotFound
	require.ErrorIs(t, repos.SetAssignmentMultiplier(ctx, g1.ID, 999999, new(10000)), repository.ErrNotFound)
}

// TestPGLoadAssignmentMultipliers LoadAssignmentMultipliers：仅 price_multiplier
// 非 NULL 行进入 map（存在 = 已设置；缺失 = 未设置 → 用组倍率）；撤销后行消失。
func TestPGLoadAssignmentMultipliers(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()
	g1, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "lam-g1", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	g2, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "lam-g2", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	u1 := seedPGUser(t, repos, "lam1@example.com")
	u2 := seedPGUser(t, repos, "lam2@example.com")
	require.NoError(t, repos.GrantGroup(ctx, g1.ID, u1.ID))
	require.NoError(t, repos.GrantGroup(ctx, g1.ID, u2.ID))
	require.NoError(t, repos.GrantGroup(ctx, g2.ID, u1.ID))
	// u1 在 g1 设 0（免费，合法值必须入 map）；u1 在 g2 设 20000；u2 未设置
	require.NoError(t, repos.SetAssignmentMultiplier(ctx, g1.ID, u1.ID, new(0)))
	require.NoError(t, repos.SetAssignmentMultiplier(ctx, g2.ID, u1.ID, new(20000)))

	mults, err := repos.Groups.LoadAssignmentMultipliers(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, mults[billing.AssignmentKey{UserID: u1.ID, GroupID: g1.ID}], "倍率 0（免费）是已设置值，必须入 map")
	require.Equal(t, 20000, mults[billing.AssignmentKey{UserID: u1.ID, GroupID: g2.ID}])
	_, has := mults[billing.AssignmentKey{UserID: u2.ID, GroupID: g1.ID}]
	require.False(t, has, "未设置专属倍率的授予不入 map（缺失 = 用组倍率）")

	// 撤销 u1 于 g1 → 行删除 → map 消失
	require.NoError(t, repos.RevokeGroup(ctx, g1.ID, u1.ID))
	mults, err = repos.Groups.LoadAssignmentMultipliers(ctx)
	require.NoError(t, err)
	_, has = mults[billing.AssignmentKey{UserID: u1.ID, GroupID: g1.ID}]
	require.False(t, has, "撤销后专属倍率行随授予删除")
	require.Equal(t, 20000, mults[billing.AssignmentKey{UserID: u1.ID, GroupID: g2.ID}], "其他组不受影响")
}

// TestPGLoadWallets LoadWallets 的真库判据（spec wallet-spendable W3/W12）：**一条
// SQL** 同时装出钱包两分量（users.balance + temp_balances 未过期正额合计）。用户
// 倍率按组挂载，由 LoadAssignmentMultipliers 单独加载（不在此查询）。
//
// 判据（错一格都是资金语义错误）：
//   - **无授信用户仍在快照里且 credit=0**：LEFT JOIN 不得把它滤掉——内连接会让它
//     「条目缺失」⇒ 预检 402（把没授信的人当成不存在）；
//   - 未过期正额与 `expires_at IS NULL`（永久）都计入 credit；
//   - 已过期（`expires_at <= now()`）与负额（扣减记录）**都不计**；
//   - 结果覆盖 users 全表（条目缺失 = fail-closed 402）；
//   - balance 分量照旧（透支负值原样带出；credit 不抵 balance）。
func TestPGLoadWallets(t *testing.T) {
	repos := newPGReposShared(t)
	ctx := context.Background()

	// 对照位：无授信用户（credit 恒 0）。
	noCredit := seedPGUser(t, repos, "wallet-nocredit@example.com")
	require.NoError(t, repos.UpdateUserBalance(ctx, noCredit.ID, 50000))

	// 只有过期行的用户：credit 也是 0，但条目必须在（证明不是「有 temp 行才出行」）。
	expiredOnly := seedPGUser(t, repos, "wallet-expiredonly@example.com")

	// 有授信用户：透支余额（负）+ 两笔计入 + 已过期 + 负额（扣减记录）。
	withCredit := seedPGUser(t, repos, "wallet-credit@example.com")
	require.NoError(t, repos.UpdateUserBalance(ctx, withCredit.ID, 50000))
	require.NoError(t, repos.UpdateUserBalance(ctx, withCredit.ID, -60000), "透支到 -10000：balance 可为负")

	// 时间用 ±1h 余量（DB 侧 now() 比较；无 time.Sleep、不赌墙钟竞争）。
	future := time.Now().Add(time.Hour).Truncate(time.Second)
	expired := time.Now().Add(-time.Hour).Truncate(time.Second)
	seedTempBalance(t, repos, withCredit.ID, 30000, &future)  // 未过期正额 → 计
	seedTempBalance(t, repos, withCredit.ID, 70000, nil)      // 永久（expires_at IS NULL）→ 计
	seedTempBalance(t, repos, withCredit.ID, 90000, &expired) // 已过期 → 不计
	seedTempBalance(t, repos, withCredit.ID, -5000, &future)  // 负额（扣减记录）→ 不计
	seedTempBalance(t, repos, expiredOnly.ID, 80000, &expired)

	wallets, err := repos.LoadWallets(ctx)
	require.NoError(t, err)

	got, ok := wallets[noCredit.ID]
	require.True(t, ok, "无授信用户必须仍在快照里（LEFT JOIN；内连接会把它变成条目缺失 ⇒ 402）")
	require.Equal(t, int64(50000), got.Balance)
	require.Zero(t, got.Credit, "无授信用户 credit 必须为 0")

	got, ok = wallets[expiredOnly.ID]
	require.True(t, ok, "只有过期授信的用户也必须出行")
	require.Zero(t, got.Credit, "过期行不得计入 credit（谓词 expires_at > now()）")

	got, ok = wallets[withCredit.ID]
	require.True(t, ok)
	require.Equal(t, int64(-10000), got.Balance, "balance 可为负（透支），不得被 credit 抵掉")
	require.Equal(t, int64(100000), got.Credit,
		"credit = 30000 + 70000（已过期 90000 与负额 -5000 都不计）")
	require.GreaterOrEqual(t, got.Credit, int64(0), "credit ≥ 0 恒成立（谓词 amount > 0 + COALESCE 0）")

	// 覆盖 users 全表：任何一条用户缺失都会让预检 402，所以数量也要一致。
	ids, err := repos.Client.User.Query().IDs(ctx)
	require.NoError(t, err)
	require.Len(t, wallets, len(ids), "LoadWallets 的结果必须覆盖 users 全表")

	// W12：到期边界单独成子用例（`expires_at <= now()` 的行不计）——授信到期**不**在
	// 请求期判定（快照 10s 滞后是已接受的诚实口径），所以这条边界只能钉在装载 SQL 上。
	t.Run("expired_credit_is_not_counted", func(t *testing.T) {
		u := seedPGUser(t, repos, "wallet-expiry@example.com")
		justExpired := time.Now().Add(-time.Second).Truncate(time.Millisecond)
		active := time.Now().Add(time.Hour).Truncate(time.Second)
		seedTempBalance(t, repos, u.ID, 111, &justExpired)
		seedTempBalance(t, repos, u.ID, 222, &active)

		got, err := repos.LoadWallets(ctx)
		require.NoError(t, err)
		w, ok := got[u.ID]
		require.True(t, ok, "边界用户必须在快照里")
		require.Equal(t, int64(222), w.Credit, "只有未过期正额计入 credit（刚过期 1s 的行不计）")
		require.Equal(t, int64(0), w.Balance)
	})
}

//go:fix inline
func intPtr(v int) *int { return new(v) }

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// 钱包快照两分量（spec wallet-spendable W1/W2/W12）：余额 + 未过期授信 = 可花。
//   - 请求期唯一判据是 `SpendableOf`（balance + credit；缺失 → (0,false)）；
//   - `Set` 只回写 users.balance ⇒ 绝不覆盖 credit（否则一次扣费回写就把有授信
//     用户打成 402）；
//   - `Reload` 一次 `LoadWallets` 取回两分量（SQL 条数仍是 3），失败保留旧快照，
//     **不**半装载成 credit=0；
//   - 请求期不做过期判定：授信在两次 Reload 之间过期时快照最多再算 10s（口径见
//     `SpendableOf` 注释与 internal/billing/AGENTS.md）。

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// countingWalletLoader 计数 fake（W2）：在 fakeBalLoader 之上数三类装载各被调几次
// ——`Reload` 的 SQL 条数纪律（3 条：LoadWallets + 两个倍率装载）必须被钉住，
// 「多查一条」是 10s 刷新路径上的放大（balances.go:121-124 的查询放大禁令）。
type countingWalletLoader struct {
	fakeBalLoader
	wallets        atomic.Int64
	groupMult      atomic.Int64
	assignmentMult atomic.Int64
}

func (l *countingWalletLoader) LoadWallets(ctx context.Context) (map[int64]Wallet, error) {
	l.wallets.Add(1)
	return l.fakeBalLoader.LoadWallets(ctx)
}

func (l *countingWalletLoader) LoadGroupMultipliers(ctx context.Context) (map[int64]int, error) {
	l.groupMult.Add(1)
	return l.fakeBalLoader.LoadGroupMultipliers(ctx)
}

func (l *countingWalletLoader) LoadAssignmentMultipliers(ctx context.Context) (map[AssignmentKey]int, error) {
	l.assignmentMult.Add(1)
	return l.fakeBalLoader.LoadAssignmentMultipliers(ctx)
}

// total 三类装载的总次数（= Reload 一次发出的 SQL 条数）。
func (l *countingWalletLoader) total() int64 {
	return l.wallets.Load() + l.groupMult.Load() + l.assignmentMult.Load()
}

// TestWalletSpendableSemantics W1：可花 = 余额 + 授信，且两分量各有独立写面。
//   - `BalanceOf` 语义逐字不变（只读 balance 分量）；
//   - `SpendableOf` 命中返回 balance+credit（含 0 与负值），缺失返回 (0,false)；
//   - `Set` 只写 balance ⇒ credit 不被一次结算回写抹掉；
//   - `SetOrg` 写的是组织命名空间 ⇒ 不污染个人 BalanceOf / SpendableOf，且组织侧条目
//     确实被原地刷新（资金域视图先装载——否则 `SetOrg` 早返回，上面两条断言是空断言）；
//   - credit ≥ 0 恒成立（负行被 SQL 谓词 `amount > 0` 过滤）⇒ spendable ≥ balance。
func TestWalletSpendableSemantics(t *testing.T) {
	const (
		healthy    = int64(1) // 余额 100  + 授信 50  ⇒ 可花 150
		creditOnly = int64(2) // 余额 0    + 授信 300 ⇒ 可花 300（只发授信的用户）
		negative   = int64(3) // 余额 -100 + 授信 50  ⇒ 可花 -50（负值交叉，仍 ≤ 0）
		plain      = int64(4) // 余额 200  + 无授信  ⇒ 可花 200（与今天逐字等价）
		missing    = int64(99)
	)
	b := NewBalances(fakeBalLoader{
		m:      map[int64]int64{healthy: 100, creditOnly: 0, negative: -100, plain: 200},
		credit: map[int64]int64{healthy: 50, creditOnly: 300, negative: 50},
		// 组织钱包夹具：org id 刻意取与 personal uid 同号（healthy=1），验证
		// SetOrg 命中组织命名空间而不动个人条目（两命名空间同号互不污染）。
		ow: map[int64]int64{healthy: 5},
	}, nil)
	require.NoError(t, b.Reload(context.Background()))
	// 资金域视图必须先装载：SetOrg 在 `b.fund.Load()==nil` 时直接 return（空断言
	// 的成因）。ReloadOrgFunds 成功路径不写日志（b.log 传 nil 安全）。
	require.NoError(t, b.ReloadOrgFunds(context.Background()))

	// BalanceOf：语义不变（只读余额分量，含 0 与负值）。
	for _, c := range []struct {
		uid         int64
		wantBal     int64
		wantSpend   int64
		wantBalOK   bool
		wantSpendOK bool
	}{
		{healthy, 100, 150, true, true},
		{creditOnly, 0, 300, true, true},
		{negative, -100, -50, true, true},
		{plain, 200, 200, true, true},
		{missing, 0, 0, false, false},
	} {
		bal, balOK := b.BalanceOf(c.uid)
		require.Equal(t, c.wantBalOK, balOK, "uid=%d BalanceOf ok", c.uid)
		require.Equal(t, c.wantBal, bal, "uid=%d BalanceOf 只读 balance 分量", c.uid)

		spend, spendOK := b.SpendableOf(c.uid)
		require.Equal(t, c.wantSpendOK, spendOK, "uid=%d SpendableOf ok", c.uid)
		require.Equal(t, c.wantSpend, spend, "uid=%d SpendableOf = balance + credit", c.uid)

		if spendOK {
			require.GreaterOrEqual(t, spend-bal, int64(0), "uid=%d credit ≥ 0 不变量（spendable ≥ balance）", c.uid)
		}
	}

	// 负值交叉：可花 -50 仍「命中但非正」⇒ 预检判拒（proxy 侧矩阵用例钉住判定）。
	spend, ok := b.SpendableOf(negative)
	require.True(t, ok, "负值条目仍是命中条目（不是缺失）")
	require.LessOrEqual(t, spend, int64(0), "透支余额 + 授信仍不抵 ⇒ 可花 ≤ 0，预检判拒")

	// Set 只写 balance：credit 必须原样保留（一条结算回写不许把有授信用户打成 402）。
	b.Set(healthy, 777)
	bal, ok := b.BalanceOf(healthy)
	require.True(t, ok)
	require.Equal(t, int64(777), bal, "Set 写入新的 balance 分量")
	spend, ok = b.SpendableOf(healthy)
	require.True(t, ok)
	require.Equal(t, int64(827), spend, "Set 只写 balance，credit=50 保留")

	// 只发授信的用户：一次余额回写（可能是 0）不改变可花里的授信分量。
	b.Set(creditOnly, 10)
	spend, ok = b.SpendableOf(creditOnly)
	require.True(t, ok)
	require.Equal(t, int64(310), spend, "Set 在余额 0→10 后 credit=300 仍在")

	// SetOrg 是组织命名空间：不污染个人 BalanceOf / SpendableOf。
	b.SetOrg(healthy, 999)
	bal, ok = b.BalanceOf(healthy)
	require.True(t, ok)
	require.Equal(t, int64(777), bal, "SetOrg 不得写成个人 balance")
	spend, ok = b.SpendableOf(healthy)
	require.True(t, ok)
	require.Equal(t, int64(827), spend, "SetOrg 不得污染个人可花")
	// 非空断言：组织侧条目真的被原地 Store 成了 999（资金域视图 nil 时 SetOrg 早返回，
	// 上面两条断言会恒真——这就是原用例的空断言形态）。
	fund := b.fund.Load()
	require.NotNil(t, fund, "资金域视图必须已装载（否则 SetOrg 早返回，个人不变是空断言）")
	orgEntry := fund.wallets[healthy]
	require.NotNil(t, orgEntry, "组织钱包条目必须在资金域视图里（夹具 ow 已装载）")
	require.Equal(t, int64(999), orgEntry.Load(), "SetOrg 必须原地 Store 组织钱包余额")

	// 缺失条目：Set 忽略（既有语义），SpendableOf 恒 (0,false)。
	b.Set(missing, 1)
	spend, ok = b.SpendableOf(missing)
	require.False(t, ok, "缺失条目不得被 Set 造出来")
	require.Zero(t, spend)
}

// TestWalletReloadSingleLoadAndFailSafe W2 + W12：一次 LoadWallets 带回两分量、
// Reload 的 SQL 条数仍 3、装载失败保留旧快照（credit 不得当 0）、授信到期只在
// 下一次 Reload 生效（请求期没有过期判定）。
func TestWalletReloadSingleLoadAndFailSafe(t *testing.T) {
	const uid = int64(5)
	loader := &countingWalletLoader{fakeBalLoader: fakeBalLoader{
		m:      map[int64]int64{uid: 100},
		credit: map[int64]int64{uid: 900},
		gm:     map[int64]int{1: 10000},
		am:     map[AssignmentKey]int{},
	}}
	b := NewBalances(loader, nil)
	require.NoError(t, b.Reload(context.Background()))

	// 一次 LoadWallets 带回两分量；Reload 的 SQL 条数 = 3（1 钱包 + 1 组倍率 + 1
	// 专属倍率），政策域 / 资金域仍不装（另一条门禁 TestPolicyOnlyLoadedByReloadMultipliers）。
	require.Equal(t, int64(1), loader.wallets.Load(), "一次 Reload = 一次 LoadWallets（两分量同一条 SQL）")
	require.Equal(t, int64(1), loader.groupMult.Load())
	require.Equal(t, int64(1), loader.assignmentMult.Load())
	require.Equal(t, int64(3), loader.total(), "Reload 的 SQL 条数仍是 3，不得多查")
	got, ok := b.SpendableOf(uid)
	require.True(t, ok)
	require.Equal(t, int64(1000), got, "同一次装载同时拿到 balance=100 与 credit=900")

	// 失败分支①：LoadWallets 报错（例：内层 temp_balances 聚合失败）⇒ 保留旧快照，
	// **不得**把 credit 半装载成 0（那会让有授信用户在下一个窗口前全部 402）。
	b.loader = &countingWalletLoader{fakeBalLoader: fakeBalLoader{
		m: map[int64]int64{uid: 100}, credit: map[int64]int64{uid: 0}, failAt: 1,
	}}
	require.Error(t, b.Reload(context.Background()))
	got, ok = b.SpendableOf(uid)
	require.True(t, ok)
	require.Equal(t, int64(1000), got, "LoadWallets 失败保留旧快照（旧 credit=900 仍在，不得当 0）")
	bal, ok := b.BalanceOf(uid)
	require.True(t, ok)
	require.Equal(t, int64(100), bal, "余额分量同样保留旧值")

	// 失败分支②：倍率装载报错 ⇒ 整体不替换（两分量一起保留，快照内自洽）。
	b.loader = &countingWalletLoader{fakeBalLoader: fakeBalLoader{
		m: map[int64]int64{uid: 1}, credit: map[int64]int64{uid: 0}, failAt: 2,
	}}
	require.Error(t, b.Reload(context.Background()))
	got, ok = b.SpendableOf(uid)
	require.True(t, ok)
	require.Equal(t, int64(1000), got, "倍率失败时钱包两分量一并保留旧值")

	// 授信到期只在下一次 Reload 生效：请求期没有 expires_at 判定，快照不做逐行过期。
	// （到期滞后 ≤ BalanceRefreshInterval=10s 是设计已接受的诚实口径；结算侧用结算
	// 时的 now() 走 FEFO 谓词。）
	b.loader = &countingWalletLoader{fakeBalLoader: fakeBalLoader{
		m: map[int64]int64{uid: 100}, credit: map[int64]int64{uid: 0},
	}}
	require.NoError(t, b.Reload(context.Background()))
	got, ok = b.SpendableOf(uid)
	require.True(t, ok)
	require.Equal(t, int64(100), got, "下一次 Reload 后 credit 归 0（可花降为余额）")

	// 初始失败（空快照）→ 全部缺失（安全侧 402，与今天同义）。
	b2 := NewBalances(&countingWalletLoader{fakeBalLoader: fakeBalLoader{failAt: 1}}, nil)
	require.Error(t, b2.Reload(context.Background()))
	got, ok = b2.SpendableOf(uid)
	require.False(t, ok, "空快照 ⇒ 缺失（预检 fail-closed 402）")
	require.Zero(t, got)
}

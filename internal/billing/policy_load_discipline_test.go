// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// 组织政策域的**装载纪律**门禁（X3，spec §10）：
//   - 政策 map 只在 ReloadMultipliers 里装载；Reload（10s 余额刷新 / KindUsers
//     去抖）**不得**多查 org SQL（否则每 10 条/s 的 KindUsers 放大成 2 条额外查询）；
//   - 两个写者（flusher 的 Reload 与 invalidate 的 ReloadMultipliers）并发时
//     不得丢更新（writeMu）。

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// countingBalLoader 记录 org 政策域两条查询的调用次数（X3 的查询计数判据）。
type countingBalLoader struct {
	fakeBalLoader
	orgPolicyCalls atomic.Int64 // LoadOrgPolicy 调用数
	orgGrantCalls  atomic.Int64 // LoadOrgGroupMultipliers 调用数
}

func (l *countingBalLoader) LoadOrgPolicy(ctx context.Context) (map[int64][]domain.OrgMembership, error) {
	l.orgPolicyCalls.Add(1)
	return l.fakeBalLoader.LoadOrgPolicy(ctx)
}

func (l *countingBalLoader) LoadOrgGroupMultipliers(ctx context.Context) ([]domain.OrgGroupGrant, error) {
	l.orgGrantCalls.Add(1)
	return l.fakeBalLoader.LoadOrgGroupMultipliers(ctx)
}

// TestPolicyOnlyLoadedByReloadMultipliers Reload（余额刷新/用户变更路径）不得
// 触发 org 查询；政策只在 ReloadMultipliers 里装（计数 = 2）。
func TestPolicyOnlyLoadedByReloadMultipliers(t *testing.T) {
	const userID, groupID = int64(1), int64(1)
	loader := &countingBalLoader{fakeBalLoader: fakeBalLoader{
		m:   map[int64]int64{userID: 100},
		gm:  map[int64]int{groupID: 15000},
		om:  map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: true}}},
		oam: []domain.OrgGroupGrant{{OrgID: 7, GroupID: groupID, Mult: 5000}},
	}}
	b := NewBalances(loader, nil)

	require.NoError(t, b.Reload(context.Background()))
	require.Zero(t, loader.orgPolicyCalls.Load(), "Reload 期间成员装载数必须为 0（spec §10）")
	require.Zero(t, loader.orgGrantCalls.Load(), "Reload 期间授予装载数必须为 0（spec §10）")
	require.Equal(t, 15000, b.EffectiveMultiplier(userID, groupID),
		"Reload 不装政策 ⇒ 组织授予尚未生效（组默认）——证明上面计数不是空转")

	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.Equal(t, int64(1), loader.orgPolicyCalls.Load(), "ReloadMultipliers 期间成员装载数 = 1")
	require.Equal(t, int64(1), loader.orgGrantCalls.Load(), "ReloadMultipliers 期间授予装载数 = 1")
	require.Equal(t, 5000, b.EffectiveMultiplier(userID, groupID), "政策装载后组织授予生效")

	// 再跑一次 Reload：政策视图原样保留，且不新增 org 查询。
	before := loader.orgPolicyCalls.Load() + loader.orgGrantCalls.Load()
	require.NoError(t, b.Reload(context.Background()))
	require.Equal(t, before, loader.orgPolicyCalls.Load()+loader.orgGrantCalls.Load(),
		"Reload 不得新增 org 查询")
	require.Equal(t, 5000, b.EffectiveMultiplier(userID, groupID), "Reload 复用当前政策视图")
}

// policyRaceLoader 政策值可变（按轮次递进）的 loader：LoadOrgGroupMultipliers
// 读出**当前**政策值。用它跑 Reload × ReloadMultipliers 并发，若写侧无锁，
// Reload 会把「读到的旧政策视图」盖在 ReloadMultipliers 刚发布的新政策上。
type policyRaceLoader struct {
	policy   atomic.Int64
	balances map[int64]Wallet
}

func (l *policyRaceLoader) LoadWallets(context.Context) (map[int64]Wallet, error) {
	return l.balances, nil
}

func (l *policyRaceLoader) LoadGroupMultipliers(context.Context) (map[int64]int, error) {
	return map[int64]int{1: 10000}, nil
}

func (l *policyRaceLoader) LoadAssignmentMultipliers(context.Context) (map[AssignmentKey]int, error) {
	return nil, nil
}

func (l *policyRaceLoader) LoadOrgPolicy(context.Context) (map[int64][]domain.OrgMembership, error) {
	return map[int64][]domain.OrgMembership{1: {{OrgID: 7, OrgActive: true}}}, nil
}

func (l *policyRaceLoader) LoadOrgGroupMultipliers(context.Context) ([]domain.OrgGroupGrant, error) {
	return []domain.OrgGroupGrant{{OrgID: 7, GroupID: 1, Mult: int(l.policy.Load())}}, nil
}

// 资金域（P3）：本门禁只关心政策域装载纪律，资金域恒空（不参与计数断言）。
func (l *policyRaceLoader) LoadOrgFunds(context.Context) ([]domain.OrgFundMember, error) {
	return nil, nil
}

func (l *policyRaceLoader) LoadOrgWallets(context.Context) (map[int64]int64, error) {
	return nil, nil
}

// TestConcurrentReloadAndReloadMultipliersKeepPolicy 并发写者不丢更新：每轮先
// 把政策推进到新值，再并发跑 Reload 与 ReloadMultipliers；两者都返回后政策必须
// 已是本轮新值。余额表刻意做大以拉宽 Reload 的临界区（写侧无锁时极易复现丢更新）。
func TestConcurrentReloadAndReloadMultipliersKeepPolicy(t *testing.T) {
	const rounds = 100
	balances := make(map[int64]Wallet, 5000)
	for i := 0; i < 5000; i++ {
		balances[int64(i)] = Wallet{Balance: int64(i)}
	}
	loader := &policyRaceLoader{balances: balances}
	loader.policy.Store(1000)
	b := NewBalances(loader, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))

	for i := 1; i <= rounds; i++ {
		want := int64(1000 + i)
		loader.policy.Store(want)
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); errs <- b.Reload(context.Background()) }()
		go func() { defer wg.Done(); errs <- b.ReloadMultipliers(context.Background()) }()
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		require.Equal(t, int(want), b.EffectiveMultiplier(1, 1),
			"第 %d 轮：政策被并发的 Reload 覆盖（丢更新窗）", i)
	}
}

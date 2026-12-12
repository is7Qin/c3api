// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// org_drain_wiring_test.go drain 收尾**接线**门（K7/A3，P3 对抗复验缺测 §十-2）。
//
// 事实：`Balances.SetOrg` 原语已有单测（TestSetOrgDoesNotPolluteUserBalance），但
// 「org 结算成功后 `applyOrgSettlement` 把 summary 接到 SetOrg」这条**接线**在交付
// 测试里一次都没被驱动（fake 的 SettleOrgBatch 恒返回空 summary ⇒ 收尾循环从不执行）。
// 于是把 `f.bal.SetOrg(...)` 改成 `f.bal.Set(...)`（同号 id 双主体的资金事故形态）
// 在 `./internal/billing/` 全包仍然全绿（M8h1 变异实测）。
//
// 本用例注入**非空** `OrgSettlementSummary.Wallets` 驱动收尾接线，断言两件事同时成立：
//  1. org 钱包预检余额被**定向刷新**（充值/结算后立即读到新值——10s 装载间隙的
//     新鲜度就是靠它，丢了会让刚结算完的组织继续被预检放行到超支）；
//  2. 同号 user 的个人余额快照**不被改写**（org id 与 user id 是两个命名空间；
//     A3 硬门在真实 drain 路径上的复现）。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestDrainOrgSettlementRefreshesWalletNotUser drain 收尾接线：summary.Wallets →
// SetOrg（定向刷新 org 钱包），绝不污染同号 user 余额。
func TestDrainOrgSettlementRefreshesWalletNotUser(t *testing.T) {
	const (
		sameID = int64(7)  // org id 与 user id 同号（双主体语义的判别点）
		userID = int64(42) // 组织成员
	)
	store := newFakeLedgerStore()
	// org 车道返回一个被扣减后的钱包余额对（模拟真结算语句 covered RETURNING）。
	store.orgSummary = domain.OrgSettlementSummary{
		BatchRows: 2, Marked: 2,
		Wallets: []domain.OrgWalletBalance{{OrgID: sameID, Balance: 456}},
	}
	// 同号双主体：user 7 余额 123、org 7 钱包 999（结算前）。
	bal := NewBalances(fakeBalLoader{
		m:   map[int64]int64{sameID: 123},
		ow:  map[int64]int64{sameID: 999},
		ofm: []domain.OrgFundMember{{OrgID: sameID, UserID: userID, UseOrgBalance: true}},
		om:  map[int64][]domain.OrgMembership{userID: {{OrgID: sameID, OrgActive: true}}},
	}, nil)
	ctx := context.Background()
	require.NoError(t, bal.Reload(ctx))
	require.NoError(t, bal.ReloadMultipliers(ctx))
	require.NoError(t, bal.ReloadOrgFunds(ctx))
	require.True(t, bal.HasOrgFunds(), "有组织记录 ⇒ org phase 开")

	f := NewFlusher(FlushConfig{
		FlushInterval:          time.Hour,
		BalanceRefreshInterval: time.Hour,
	}, store, bal, nil, nil)

	var failedB, failedF, failedO [settleParallelism]bool
	drained := f.consumeBatchFiltered(ctx, &failedB, &failedF, &failedO)
	require.Equal(t, int64(settleParallelism*2), drained,
		"fake 的用户两车道无行；drained 全部来自 org 车道（每桶注入 Marked=2）")
	require.Equal(t, settleParallelism, store.orgCalls, "org 车道每桶调用一次")

	// ① org 钱包快照被定向刷新：预检（ResolvePayer 读 wallets）立即看到 456。
	view := bal.fund.Load()
	require.NotNil(t, view)
	wallet := view.wallets[sameID]
	require.NotNil(t, wallet, "org 钱包条目必须在资金域快照里")
	require.Equal(t, int64(456), wallet.Load(),
		"applyOrgSettlement 必须把 summary.Wallets 接到 SetOrg（定向刷新 org 钱包预检余额）")

	// ② 同号 user 的余额快照**不被改写**。
	userBal, ok := bal.BalanceOf(sameID)
	require.True(t, ok)
	require.Equal(t, int64(123), userBal,
		"收尾刷新绝不能走 Balances.Set：org id 与 user id 同号时会把组织余额写进个人余额快照")

	// ③ 端到端可见性：组织成员按刷新后的钱包预检仍可用（456 > 0）。
	payerID, payerOK := bal.ResolvePayer(userID)
	require.Equal(t, sameID, payerID)
	require.True(t, payerOK, "刷新后的余额必须让组织付款预检继续可用")
}

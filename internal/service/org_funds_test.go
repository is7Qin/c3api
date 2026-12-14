// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织资金面的服务层用例（spec 2026-12-12-org-shared-balance §3 K7/K8、§9.2 P3）：
// 金额/幂等键校验（400）、越域 404、余额不足 409、额度两态（limit=0 清 used）、
// 额度重置语义。事务形态（首句锁组织 + 资金原语）由 fakestore_org_funds_test.go 的
// fakeTx 记录、真库锁序由 repository 的 PG 门禁覆盖。

import (
	"context"
	"math"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// orgFundsTestService 组织资金面的 Service 替身：组织 1（owner=user1）已存在，
// 钱包 100、应收 50，成员 user1 有上限 1000/已用 400。
func orgFundsTestService(t *testing.T) *Service {
	t.Helper()
	f := newFakeStore()
	f.users[1] = &domain.User{ID: 1, Email: "funds-owner@example.com"}
	f.users[2] = &domain.User{ID: 2, Email: "funds-member@example.com"}
	f.ensure()
	f.orgs[1] = &domain.Organization{ID: 1, Name: "acme", Status: domain.OrgStatusActive}
	f.orgMembers[1] = []*domain.OrgMember{
		{OrgID: 1, UserID: 1, Role: domain.OrgRoleOwner, Status: domain.OrgMembershipStatusActive},
		{OrgID: 1, UserID: 2, Role: domain.OrgRoleMember, Status: domain.OrgMembershipStatusActive},
	}
	f.seedOrgWallet(1, 100, 50)
	f.seedOrgFundMember(1, 2, true, false, 1000, 400)
	f.orgLedger = map[int64][]*domain.OrgBalanceLog{}
	f.orgLedger[1] = []*domain.OrgBalanceLog{
		{ID: 1, OrgID: 1, Kind: domain.OrgBalanceKindAdminCredit, Amount: 100,
			BalanceAfter: 100, ReceivablesAfter: 0},
	}
	return &Service{store: f, inv: &invRecorder{}, log: nil}
}

// TestOrgWalletReads 钱包/台账读面（404 语义 + limit 钳制）。
func TestOrgWalletReads(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	w, err := s.GetOrgWallet(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(100), w.Balance)
	require.Equal(t, int64(50), w.Receivables)

	_, err = s.GetOrgWallet(ctx, 999)
	require.ErrorIs(t, err, ErrNotFound, "组织缺失 ⇒ 404")
	_, err = s.GetOrgWallet(ctx, 0)
	require.ErrorIs(t, err, ErrInvalidInput)

	rows, err := s.ListOrgLedger(ctx, 1, 0, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	_, err = s.ListOrgLedger(ctx, 999, 10, 0)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestOrgWalletWriteValidation 资金写面的输入校验（全部在事务之前拒绝 = 400）。
func TestOrgWalletWriteValidation(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)

	for _, amount := range []int64{0, -1, orgFundsAmountMax + 1} {
		_, _, err := s.CreditOrgWallet(ctx, 1, amount, nil, nil, 0)
		require.ErrorIsf(t, err, ErrInvalidInput, "credit amount=%d 必须 400", amount)
		_, _, err = s.DebitOrgWallet(ctx, 1, amount, nil, nil, 0)
		require.ErrorIsf(t, err, ErrInvalidInput, "debit amount=%d 必须 400", amount)
		_, _, err = s.WriteOffOrgWallet(ctx, 1, amount, nil, nil, 0)
		require.ErrorIsf(t, err, ErrInvalidInput, "write-off amount=%d 必须 400", amount)
	}
	overKey := strings.Repeat("a", orgFundsRequestKeyMax+1)
	_, _, err := s.CreditOrgWallet(ctx, 1, 10, &overKey, nil, 0)
	require.ErrorIs(t, err, ErrInvalidInput, "幂等键超长 ⇒ 400")
	// 组织不存在 ⇒ 404（校验顺序：存在性在前）。
	_, _, err = s.CreditOrgWallet(ctx, 999, 10, nil, nil, 0)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestOrgFundsAmountMaxKeepsTenMillionUSDSemantics 钉住「单笔上限随单位变更恢复
// $10,000,000 语义」（owner 2026-12-12 裁定）：
//
// 远端 money-unit-scale 把最小单位从 1e-5 USD 抬到 1e-9 USD ⇒ 同一 USD 金额的数字
// 大 1e4 倍，旧口径的 `1e12 毫分 = $1e7` 必须换成 `1e16 单位`。保持 1e12 不变会把
// 单笔上限悄悄压成 $1000——$5,000/$50,000 级的合法组织充值/转账会被 400 挡住，
// 那是**功能退化**，不是 fail-closed 安全。
//
// 判据走**真实服务路径**（不复制判据表达式）：
//   - `$10,000 = 1e13 单位` 必须被接受（$1000 上限会误拒这种常态充值）；
//   - `$10,000,001 > $10M` 必须在「钱」与「成员额度上限」两处都被 400 拒绝；
//   - 上限自身远离 int64 边界（它防的是溢出，不能变成溢出源）。
func TestOrgFundsAmountMaxKeepsTenMillionUSDSemantics(t *testing.T) {
	ctx := context.Background()
	require.Equal(t, int64(10_000_000), orgFundsAmountMax/domain.MoneyUnitsPerUSD,
		"单笔上限必须等于 $10,000,000（1e16 单位 ÷ MoneyUnitsPerUSD=1e9）")
	require.Less(t, orgFundsAmountMax+orgFundsAmountMax, int64(math.MaxInt64),
		"上限自身必须远离 int64 边界（1e16+1e16 ≪ MaxInt64）")

	// $10,000（1e13 单位）：旧口径下合法，新单位下必须仍然合法。
	s := orgFundsTestService(t)
	tenThousandUSD := int64(10_000) * domain.MoneyUnitsPerUSD
	_, _, err := s.CreditOrgWallet(ctx, 1, tenThousandUSD, nil, nil, 0)
	require.NoError(t, err, "$10,000 = 1e13 单位必须通过（$1000 上限会误拒）")

	// $10,000,001（1.0000001e16 单位）> $10M：钱包写面与成员额度上限都必须 400。
	tenMillionAndOne := int64(10_000_001) * domain.MoneyUnitsPerUSD
	require.Greater(t, tenMillionAndOne, orgFundsAmountMax, "前提：$10,000,001 越过上限")
	for _, amount := range []int64{tenMillionAndOne, orgFundsAmountMax + 1} {
		s := orgFundsTestService(t)
		_, _, err := s.CreditOrgWallet(ctx, 1, amount, nil, nil, 0)
		require.ErrorIsf(t, err, ErrInvalidInput, "credit amount=%d（> $10M）必须 400", amount)
	}
	s = orgFundsTestService(t)
	limit := tenMillionAndOne
	_, err = s.UpdateOrgMemberFunds(ctx, 1, 2, domain.OrgMemberFundPatch{SpendLimitMillis: &limit})
	require.ErrorIs(t, err, ErrInvalidInput, "成员额度上限与钱共用同一个 $10M 判据 ⇒ 超界 400")
}

// TestOrgWalletCreditAndReplay 充值 + request_key 幂等 + 先抵应收（fake 语义与真库同形）。
func TestOrgWalletCreditAndReplay(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	key := "k1"
	w, dup, err := s.CreditOrgWallet(ctx, 1, 80, &key, nil, 1)
	require.NoError(t, err)
	require.False(t, dup)
	require.Zero(t, w.Receivables, "先抵应收 50")
	require.Equal(t, int64(130), w.Balance, "余额 + 余量 30")

	w2, dup2, err := s.CreditOrgWallet(ctx, 1, 80, &key, nil, 1)
	require.NoError(t, err)
	require.True(t, dup2, "同 request_key 幂等重放")
	require.Equal(t, w.Balance, w2.Balance)
}

// TestOrgWalletDebitAndWriteOffConflicts 余额不足 / 核销超应收 ⇒ 409（ErrConflict）。
func TestOrgWalletDebitAndWriteOffConflicts(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	_, _, err := s.DebitOrgWallet(ctx, 1, 101, nil, nil, 0)
	require.ErrorIs(t, err, ErrConflict, "balance < amount ⇒ 409")
	_, _, err = s.WriteOffOrgWallet(ctx, 1, 51, nil, nil, 0)
	require.ErrorIs(t, err, ErrConflict, "write-off > receivables ⇒ 409")

	w, _, err := s.DebitOrgWallet(ctx, 1, 100, nil, nil, 0)
	require.NoError(t, err)
	require.Zero(t, w.Balance)
	w, _, err = s.WriteOffOrgWallet(ctx, 1, 50, nil, nil, 0)
	require.NoError(t, err)
	require.Zero(t, w.Receivables)
}

// TestOrgMemberFundsTwoStates 成员额度两态：limit=0 清 used；非法 limit 400；成员缺失 404。
func TestOrgMemberFundsTwoStates(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	limit := int64(0)
	m, err := s.UpdateOrgMemberFunds(ctx, 1, 2, domain.OrgMemberFundPatch{SpendLimitMillis: &limit})
	require.NoError(t, err)
	require.Zero(t, m.SpendLimitMillis)
	require.Zero(t, m.SpendUsedMillis, "写 0（不限）必须同时清已用")

	neg := int64(-1)
	_, err = s.UpdateOrgMemberFunds(ctx, 1, 2, domain.OrgMemberFundPatch{SpendLimitMillis: &neg})
	require.ErrorIs(t, err, ErrInvalidInput, "负额度 ⇒ 400")

	_, err = s.UpdateOrgMemberFunds(ctx, 1, 999, domain.OrgMemberFundPatch{UseOrgBalance: boolPtr(true)})
	require.ErrorIs(t, err, ErrNotFound, "成员不存在 ⇒ 404")

	// 开关三态：只改一个字段时其它字段不动。
	use := true
	m, err = s.UpdateOrgMemberFunds(ctx, 1, 2, domain.OrgMemberFundPatch{UseOrgBalance: &use})
	require.NoError(t, err)
	require.True(t, m.UseOrgBalance)
	require.False(t, m.FallbackPersonal, "未提供的字段保持不变")
}

// TestOrgMemberBudgetReset 额度重置：返回被清掉的已用额（fake 同时写审计行）。
func TestOrgMemberBudgetReset(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	prev, err := s.ResetOrgMemberBudget(ctx, 1, 2, 1)
	require.NoError(t, err)
	require.Equal(t, int64(400), prev)
	_, err = s.ResetOrgMemberBudget(ctx, 1, 999, 1)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.ResetOrgMemberBudget(ctx, 999, 2, 1)
	require.ErrorIs(t, err, ErrNotFound)
}

// countingOrgFundReloader 计数版资金域重载钩子（AX5 接线断言：请求次数）。
type countingOrgFundReloader struct{ n atomic.Int32 }

func (c *countingOrgFundReloader) RequestOrgFundReload() { c.n.Add(1) }

// TestOrgWalletWriteKicksFundReload AX5：钱包写**提交成功后**恰 kick 一次资金域
// 异步重载（把「充值后 ≤10s 仍 402」收敛到一次装载）；校验失败（事务之前）与
// 幂等重放（未改库）都不 kick。
func TestOrgWalletWriteKicksFundReload(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	hook := &countingOrgFundReloader{}
	s.orgFundReload = hook

	_, dup, err := s.CreditOrgWallet(ctx, 1, 10, nil, nil, 0)
	require.NoError(t, err)
	require.False(t, dup)
	require.Equal(t, int32(1), hook.n.Load(), "credit 提交成功后必须 kick 一次资金域重载")

	// 400 面（事务之前拒绝）：绝不 kick。
	_, _, err = s.DebitOrgWallet(ctx, 1, 0, nil, nil, 0)
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Equal(t, int32(1), hook.n.Load(), "校验失败不得触发重载")

	_, dup, err = s.DebitOrgWallet(ctx, 1, 5, nil, nil, 0)
	require.NoError(t, err)
	require.False(t, dup)
	require.Equal(t, int32(2), hook.n.Load(), "debit 提交成功后必须 kick")

	// 幂等重放：request_key 命中已有流水（repo 返回 created=false）⇒ 未改库 ⇒ 不 kick。
	key := "ax5-replay-key"
	_, dup, err = s.CreditOrgWallet(ctx, 1, 10, &key, nil, 0)
	require.NoError(t, err)
	require.False(t, dup)
	require.Equal(t, int32(3), hook.n.Load())

	_, dup, err = s.CreditOrgWallet(ctx, 1, 10, &key, nil, 0)
	require.NoError(t, err)
	require.True(t, dup)
	require.Equal(t, int32(3), hook.n.Load(), "幂等重放未改库，不得重复 kick")
}

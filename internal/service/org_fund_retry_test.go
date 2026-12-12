// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_fund_retry_test.go 组织资金写面的 **pgretry** 用例（brief §六-1：55P03/40P01
// 各一；P3 对抗复验缺测 §十-7）。
//
// 定位（K7′ §6 第 6 条）：结构性防环的正确性凭据是「按全序 + 真库确定性交错门」，
// pgretry 只是**兜底**——但它必须真的有界、必须只对 40P01/55P03 触发、必须把耗尽
// 映射成 409。这套语义在 service 层（withOrgWriteRetry + mapOrgWriteErr），所以
// 注入面放在 fake store 的 WithTx 上（PG 无法确定性地注入死锁；先例：支付订单
// 的 orderErrs 2×40P01+1 成功编排）。
//
// 同时钉住两种事务形态的语句序（K7′ 落地形态，见 org_fund_lock_order_test.go 的
// 源码形状门）：
//   - 钱包类（credit/debit/write_off）：**不**锁组织行（首锁是钱包行）；
//   - 成员类（reset/成员额度）：**首语句** LockOrganization。

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// pgErr 构造带 SQLSTATE 的 PG 错误（包装一层以同时验证 errors.As 全链匹配）。
func pgErr(code string) error { return fmt.Errorf("org fund tx: %w", &pgconn.PgError{Code: code}) }

// TestOrgFundWriteRetriesRetryableTxErr 资金写面对 40P01/55P03 的有界重试与耗尽映射。
func TestOrgFundWriteRetriesRetryableTxErr(t *testing.T) {
	ctx := context.Background()
	s := orgFundsTestService(t)
	f := s.store.(*fakeStore)

	// ① 40P01 + 55P03 各一次 → 第 3 次成功（orgWriteRetryAttempts=3）。
	//    钱包形态：credit 只动 org_wallets，**不得**出现 LockOrganization。
	f.orgFundTxErrs = newErrQueue(pgErr("40P01"), pgErr("55P03"))
	f.orgFundTxOps = nil
	w, dup, err := s.CreditOrgWallet(ctx, 1, 10, nil, nil, 0)
	require.NoError(t, err, "40P01/55P03 是事务级可重试冲突（有界重试后必须成功）")
	require.False(t, dup)
	require.Equal(t, int64(100), w.Balance, "credit 先抵应收 50：余量 0 入余额")
	require.Equal(t, int64(40), w.Receivables, "10 全用来抵应收")
	require.Equal(t, []string{"credit_wallet"}, f.orgFundTxOps,
		"钱包类事务的语句序只有钱包原语（不锁 organizations —— 否则 credit × settle 成环）")

	// ② 三次全 40P01 ⇒ 重试耗尽 ⇒ mapOrgWriteErr ⇒ ErrConflict（handler 映射 409）。
	f.orgFundTxErrs = newErrQueue(pgErr("40P01"), pgErr("40P01"), pgErr("40P01"))
	f.orgFundTxOps = nil
	_, _, err = s.CreditOrgWallet(ctx, 1, 10, nil, nil, 0)
	require.ErrorIs(t, err, ErrConflict, "重试耗尽必须映射 409（不是 500、不吞错）")
	require.Empty(t, f.orgFundTxOps, "三次都在事务体之前失败 ⇒ 一次资金原语都没执行（不会部分生效）")

	// ③ 非可重试错误不重试：一次即返回（且不吞成 409）。
	f.orgFundTxErrs = newErrQueue(fmt.Errorf("db connection reset"))
	f.orgFundTxOps = nil
	_, _, err = s.CreditOrgWallet(ctx, 1, 10, nil, nil, 0)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrConflict, "非 40P01/55P03 不得映射成 409（不误重试、不误报冲突）")
	require.Empty(t, f.orgFundTxOps)

	// ④ 成员类（policy 形态）：首语句 LockOrganization，然后才是原语。
	f.orgFundTxErrs = newErrQueue(pgErr("40P01"))
	f.orgFundTxOps = nil
	prev, err := s.ResetOrgMemberBudget(ctx, 1, 2, 1)
	require.NoError(t, err, "单次 40P01 后重试成功")
	require.Equal(t, int64(400), prev, "reset 语义不变：返回重置前已用额")
	require.Equal(t, []string{"lock_organization", "reset_member_budget"}, f.orgFundTxOps,
		"budget reset 的事务首语句必须是 LockOrganization（organizations 锚），否则 reset × replace 死锁")

	f.orgFundTxErrs = newErrQueue(pgErr("55P03"))
	f.orgFundTxOps = nil
	limit := int64(1000)
	_, err = s.UpdateOrgMemberFunds(ctx, 1, 2, domain.OrgMemberFundPatch{SpendLimitMillis: &limit})
	require.NoError(t, err)
	require.Equal(t, []string{"lock_organization", "update_member_funds"}, f.orgFundTxOps,
		"成员额度 PATCH 同样走 organizations 锚（任何动 org_members 的事务）")

	// ⑤ 非成员类（余额不足 409）走错误映射，不被重试吞掉。
	f.orgFundTxErrs = nil
	_, _, err = s.DebitOrgWallet(ctx, 1, 1_000_000, nil, nil, 0)
	require.ErrorIs(t, err, ErrConflict)
}

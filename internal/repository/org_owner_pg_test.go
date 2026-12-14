// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 组织 **owner 面**（P4）的真库门禁：转账双分录/幂等/余额约束、roster 的
// O(成员) 分页与「不聚合 usage_logs」（P5 S1/S2）、成员软删与授权快照装载、以及
// **K7′ 锁序**的自然并发（transfer × settle / transfer × credit / in × out /
// transfer × 软删，0×40P01）。
//
// 事务形态与生产一致：转账走「钱包类」形态（WithTx 后**不**预锁 organizations，首锁
// 在原语里 = org_wallets）；成员/邀请类走 policyTx（首语句 LockOrganization）。
// 这些用例**不重试**——40P01 就是失败（生产 withOrgWriteRetry 只是兜底）。

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// transferTx 复刻生产 service.orgFundTransferTx：WithTx 内直接调原语（不预锁组织行）。
func (f pgOrgFunds) transferTx(t *testing.T, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	t.Helper()
	var (
		res *domain.OrgTransferResult
		err error
	)
	txErr := f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
		res, err = tx.TransferOrgFunds(context.Background(), req)
		return err
	})
	if txErr != nil {
		return nil, txErr
	}
	return res, err
}

func (f pgOrgFunds) transfer(t *testing.T, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	t.Helper()
	return f.transferTx(t, req)
}

// setPersonalBalance 直接写个人余额（转账 in 的付款来源）。
func (f pgOrgFunds) setPersonalBalance(t *testing.T, userID, balance int64) {
	t.Helper()
	require.NoError(t, f.repos.UpdateUserBalance(context.Background(), userID, balance))
}

// userBalance 读个人余额（直连）。
func (f pgOrgFunds) userBalance(t *testing.T, userID int64) int64 {
	t.Helper()
	var v int64
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT balance FROM users WHERE id = $1`, userID).Scan(&v))
	return v
}

// memberFunds 读 org_members 的额度/用量事实（转账回执的白名单，F6）。
func (f pgOrgFunds) memberFunds(t *testing.T, userID int64) domain.OrgFundMember {
	t.Helper()
	var m domain.OrgFundMember
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT org_id, user_id, use_org_balance, fallback_personal,
		        spend_limit_millis, spend_used_millis
		 FROM org_members WHERE org_id = $1 AND user_id = $2`, f.org.ID, userID).
		Scan(&m.OrgID, &m.UserID, &m.UseOrgBalance, &m.FallbackPersonal,
			&m.SpendLimitMillis, &m.SpendUsedMillis))
	return m
}

// orgAuditCount 组织审计行数（按 action 过滤；"" = 全部）。
func (f pgOrgFunds) orgAuditCount(t *testing.T, action string) int64 {
	t.Helper()
	var n int64
	if action == "" {
		require.NoError(t, f.conn.QueryRow(context.Background(),
			`SELECT count(*) FROM org_audit_log WHERE org_id = $1`, f.org.ID).Scan(&n))
		return n
	}
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = $2`, f.org.ID, action).Scan(&n))
	return n
}

// transferUserLogAgg 用户侧双分录聚合（条数 + 有符号金额和）。
func (f pgOrgFunds) transferUserLogAgg(t *testing.T, userID int64) (int64, int64) {
	t.Helper()
	var n, sum int64
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT count(*), COALESCE(SUM(amount), 0) FROM balance_logs
		  WHERE user_id = $1 AND source = 'org_transfer'`, userID).Scan(&n, &sum))
	return n, sum
}

// countOrgLedgerKind 组织流水里某 kind 的条数。
func (f pgOrgFunds) countOrgLedgerKind(t *testing.T, kind string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, f.conn.QueryRow(context.Background(),
		`SELECT count(*) FROM org_balance_logs WHERE org_id = $1 AND kind = $2`, f.org.ID, kind).Scan(&n))
	return n
}

// TestPGOrgTransferInOutDoubleEntry 转账语义：in 先抵应收/out 不动应收、双分录、审计、
// request_key 幂等（重放不双记）、余额不足 409（ErrConflict）、request_key 必填。
func TestPGOrgTransferInOutDoubleEntry(t *testing.T) {
	f := newPGOrgFunds(t)
	f.setPersonalBalance(t, f.owner.ID, 1000)

	// —— in：个人余额 → 组织 ——
	in := &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionIn,
		AmountMillis: 300, RequestKey: "in-1",
	}
	res, err := f.transfer(t, in)
	require.NoError(t, err)
	require.False(t, res.Duplicated)
	require.Equal(t, f.owner.ID, res.TargetFunds.UserID, "in 的目标 = 调用者本人")
	require.Equal(t, f.memberFunds(t, f.owner.ID), res.TargetFunds,
		"回执 target 只含目标成员的额度/用量事实（F6：无个人余额字段）")
	require.Equal(t, int64(700), f.userBalance(t, f.owner.ID), "in 扣调用者个人余额")
	require.Equal(t, int64(300), res.Wallet.Balance, "in 入组织余额")
	require.Equal(t, int64(0), res.Wallet.Receivables)
	require.Equal(t, int64(1), f.countOrgLedgerKind(t, domain.OrgBalanceKindTransferIn))
	require.Equal(t, int64(1), f.orgAuditCount(t, string(domain.OrgAuditActionTransferIn)))
	n, sum := f.transferUserLogAgg(t, f.owner.ID)
	require.Equal(t, int64(1), n, "用户侧双分录恰一行")
	require.Equal(t, int64(-300), sum, "in 的用户侧分录为负（有符号毫分）")

	// —— 幂等重放：不双记、返回当前快照 ——
	again, err := f.transfer(t, in)
	require.NoError(t, err)
	require.True(t, again.Duplicated, "request_key 重放必须返回 duplicated=true")
	require.Equal(t, int64(300), again.Wallet.Balance)
	require.Equal(t, f.owner.ID, again.TargetFunds.UserID, "重放同样只回目标成员的额度/用量事实")
	require.Equal(t, int64(700), f.userBalance(t, f.owner.ID))
	require.Equal(t, int64(1), f.countOrgLedgerKind(t, domain.OrgBalanceKindTransferIn), "重放不得双记 org 流水")
	require.Equal(t, int64(1), f.orgAuditCount(t, string(domain.OrgAuditActionTransferIn)), "重放不得双写审计")
	n, sum = f.transferUserLogAgg(t, f.owner.ID)
	require.Equal(t, int64(1), n, "重放不得双记用户流水")
	require.Equal(t, int64(-300), sum)

	// —— out：组织余额 → 成员（1:1，平台不增值）——
	out := &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionOut,
		AmountMillis: 120, RequestKey: "out-1", TargetUserID: f.member.ID,
	}
	res, err = f.transfer(t, out)
	require.NoError(t, err)
	require.False(t, res.Duplicated)
	require.Equal(t, int64(180), res.Wallet.Balance, "out 扣组织余额")
	require.Equal(t, f.member.ID, res.TargetFunds.UserID, "out 的目标 = 收款成员")
	require.Equal(t, f.memberFunds(t, f.member.ID), res.TargetFunds,
		"out 回执 target = 收款成员的额度/用量事实（F6：不含其个人余额）")
	require.Equal(t, int64(120), f.userBalance(t, f.member.ID), "out 入目标成员个人余额")
	require.Equal(t, int64(1), f.countOrgLedgerKind(t, domain.OrgBalanceKindTransferOut))
	require.Equal(t, int64(1), f.orgAuditCount(t, string(domain.OrgAuditActionTransferOut)))
	n, sum = f.transferUserLogAgg(t, f.member.ID)
	require.Equal(t, int64(1), n)
	require.Equal(t, int64(120), sum, "out 的用户侧分录为正")

	// —— out 余额不足 ⇒ ErrConflict（409），钱包不动 ——
	_, err = f.transfer(t, &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionOut,
		AmountMillis: 10_000, RequestKey: "out-too-much", TargetUserID: f.member.ID,
	})
	require.ErrorIs(t, err, repository.ErrConflict)
	require.Equal(t, int64(180), f.wallet(t).Balance, "失败的 out 不得动钱包")
	require.Equal(t, int64(0), f.countOrgLedgerKind(t, domain.OrgBalanceKindTransferOut)-1)

	// —— in 余额不足 ⇒ ErrConflict，钱包不动 ——
	_, err = f.transfer(t, &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionIn,
		AmountMillis: 10_000, RequestKey: "in-too-much",
	})
	require.ErrorIs(t, err, repository.ErrConflict)
	require.Equal(t, int64(180), f.wallet(t).Balance)
	require.Equal(t, int64(700), f.userBalance(t, f.owner.ID), "失败的 in 不得扣个人余额")

	// —— request_key 必填（空 → ErrInvalidInput）——
	_, err = f.transfer(t, &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionIn,
		AmountMillis: 1, RequestKey: "",
	})
	require.ErrorIs(t, err, repository.ErrInvalidInput)

	// —— in 不得指定第三方付款（纵深防御；service 也拦）——
	_, err = f.transfer(t, &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionIn,
		AmountMillis: 1, RequestKey: "in-other", TargetUserID: f.member.ID,
	})
	require.ErrorIs(t, err, repository.ErrInvalidInput)

	// 守恒：in 300 + out 120 ⇒ 钱包余额 180；org 流水面（I - O）== 180。
	require.Equal(t, int64(300), f.wallet(t).Balance+f.wallet(t).Receivables+120)
}

// TestPGOrgTransferInCoversReceivables first-in-then-receivables：先抵应收再入余额
// （与 credit 同一算式；receivables>0 时 in 不再增加可用余额）。
func TestPGOrgTransferInCoversReceivables(t *testing.T) {
	f := newPGOrgFunds(t)
	f.setPersonalBalance(t, f.owner.ID, 1000)
	// 造应收：钱包余额 0 时结算 100 ⇒ receivables=100。
	f.seedOrgRows(t, 1, 100)
	_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
	require.NoError(t, err)
	w := f.wallet(t)
	require.Equal(t, int64(100), w.Receivables, "前提：应收 100")
	require.Equal(t, int64(0), w.Balance)

	// in 60：全部抵应收（余额仍 0，应收 40）。
	res, err := f.transfer(t, &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionIn,
		AmountMillis: 60, RequestKey: "in-arrears",
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), res.Wallet.Balance, "in 先抵应收：余额不变")
	require.Equal(t, int64(40), res.Wallet.Receivables)
}

// TestPGOrgRosterPaginationAndNoUsageAggregation roster 是 P5 规模硬化后的
// **O(成员) 分页读面**（S1/S2）：
//   - 行内只有额度计数器（用量字段已从契约与结构删除 —— 编译期事实）；
//   - limit/offset 稳定分页，owner 排前；total = active 成员数（只数不扫行）；
//   - 造了 org 付款行与个人付款行也**不改变** roster 的任何字段（不再有 usage_logs
//     子查询）。「计划里不得出现 usage_logs」的机械门在 internal package 的
//     TestOrgRosterPlanTouchesNoUsageLogs（EXPLAIN 事实）。
func TestPGOrgRosterPaginationAndNoUsageAggregation(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)
	// 2 行组织付款（payer org）+ 1 行个人付款（payer NULL，50 毫分）——若 roster 仍在
	// 聚合 usage_logs，这些行会让计划/结果出现 usage 足迹；本用例只断言额度计数器。
	f.seedOrgRows(t, 2, 40)
	personal := cursorLog(f.member.ID, 50)
	require.NoError(t, f.repos.Usages.InsertBatch(ctx, []*domain.UsageLog{personal}))

	// 直连写额度计数器（结算车道累加由 P3 门禁覆盖；这里只验 roster 的列搬运）。
	_, err := f.conn.Exec(ctx,
		`UPDATE public.org_members SET spend_limit_millis = 1000, spend_used_millis = 250 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.member.ID)
	require.NoError(t, err)

	roster, total, err := f.repos.ListOrgRoster(ctx, f.org.ID, "", 100, 0)
	require.NoError(t, err)
	require.Len(t, roster, 2, "只列 active 成员（owner + member）")
	require.Equal(t, int64(2), total)
	require.Equal(t, domain.OrgRoleOwner, roster[0].Role, "owner 排前")

	var memberRow *domain.OrgRosterMember
	for _, m := range roster {
		if m.UserID == f.member.ID {
			memberRow = m
		}
	}
	require.NotNil(t, memberRow)
	require.Equal(t, int64(1000), memberRow.SpendLimitMillis)
	require.Equal(t, int64(250), memberRow.SpendUsedMillis, "额度计数器来自 org_members 列（与 usage_logs 无关）")

	// 分页：limit=1/offset=1 取到第二行；total 恒为 2。
	page2, total, err := f.repos.ListOrgRoster(ctx, f.org.ID, "", 1, 1)
	require.NoError(t, err)
	require.Len(t, page2, 1)
	require.Equal(t, int64(2), total)
	require.Equal(t, f.member.ID, page2[0].UserID, "offset=1 越过 owner")

	// —— q：email 子串过滤（org-admin-completeness S3 / A7）——
	// 大小写不敏感（ILIKE）：搜 MEMBER 也能命中 funds-member@example.com。
	byEmail, total, err := f.repos.ListOrgRoster(ctx, f.org.ID, "MEMBER@EXAMPLE", 100, 0)
	require.NoError(t, err)
	require.Len(t, byEmail, 1)
	require.Equal(t, f.member.ID, byEmail[0].UserID)
	require.Equal(t, int64(1), total, "total 是**过滤后**计数（不是全量 2）")

	// `_` 必须被转义成字面量：`funds-own_r` 里的 `_` 若当通配符会命中
	// funds-owner@example.com（假命中 = 搜索词静默失效）。转义后应 0 行。
	escaped, total, err := f.repos.ListOrgRoster(ctx, f.org.ID, "funds-own_r", 100, 0)
	require.NoError(t, err)
	require.Empty(t, escaped, "`_` 必须按字面匹配（未转义会命中 funds-owner）")
	require.Zero(t, total, "过滤后为 0 时 total 也必须为 0")

	// 过滤 + 分页同源：q 命中 2 行时 limit=1 只回 1 行，total 仍为过滤后的 2。
	all, total, err := f.repos.ListOrgRoster(ctx, f.org.ID, "example.com", 1, 0)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, int64(2), total, "q 命中全部成员时 total = 2（与分页无关）")

	// 成员软删后不再计入 roster 与 total。
	require.NoError(t, f.repos.WithTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.RemoveOrgMember(ctx, f.org.ID, f.member.ID, f.owner.ID)
		return err
	}))
	roster, total, err = f.repos.ListOrgRoster(ctx, f.org.ID, "", 100, 0)
	require.NoError(t, err)
	require.Len(t, roster, 1)
	require.Equal(t, int64(1), total)
	require.Equal(t, f.owner.ID, roster[0].UserID)
}

// TestPGOrgAuditList 组织审计读面（GET /api/user/org/audit，org-admin-completeness
// S3 / A8）：**本组织**、`id DESC`、limit/offset 分页，字段 = 既有列。
//
// 越域的组织行必须不可见（org_id 谓词），排序必须是 id 降序（审计面「最新在前」是
// 语义，不是展示偏好：翻页与「首屏看最近动作」都依赖它）。
func TestPGOrgAuditList(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)

	other, err := f.repos.CreateOrganization(ctx, "audit-other-org", f.owner.ID)
	require.NoError(t, err)

	target := f.member.ID
	prev := int64(42)
	key := "audit-transfer-key"
	entries := []*domain.OrgAuditEntry{
		{OrgID: f.org.ID, ActorID: f.owner.ID, Action: domain.OrgAuditActionOrgPatch},
		{OrgID: f.org.ID, ActorID: f.owner.ID, Action: domain.OrgAuditActionMemberFunds, TargetUserID: &target},
		{OrgID: f.org.ID, ActorID: f.owner.ID, Action: domain.OrgAuditActionBudgetReset,
			TargetUserID: &target, PrevAmount: &prev},
		{OrgID: f.org.ID, ActorID: f.owner.ID, Action: domain.OrgAuditActionTransferIn,
			TargetUserID: &target, RequestKey: &key},
		// 别的组织的审计行：不得出现在本组织的读面里。
		{OrgID: other.ID, ActorID: f.owner.ID, Action: domain.OrgAuditActionOrgPatch},
	}
	for _, e := range entries {
		require.NoError(t, f.repos.InsertOrgAudit(ctx, e))
	}

	got, err := f.repos.ListOrgAudit(ctx, f.org.ID, 100, 0)
	require.NoError(t, err)
	require.Len(t, got, 4, "只回本组织的 4 行（第 5 行属于别的组织）")
	wantActions := []domain.OrgAuditAction{
		domain.OrgAuditActionTransferIn, domain.OrgAuditActionBudgetReset,
		domain.OrgAuditActionMemberFunds, domain.OrgAuditActionOrgPatch,
	}
	for i, want := range wantActions {
		require.Equal(t, want, got[i].Action, "id 降序：第 %d 行应是 %s（最新在前）", i, want)
		require.Equal(t, f.org.ID, got[i].OrgID)
	}
	require.Greater(t, got[0].ID, got[1].ID)
	// 既有列原样搬运（转账行的 request_key、额度重置行的 prev_amount）。
	require.NotNil(t, got[0].RequestKey)
	require.Equal(t, key, *got[0].RequestKey)
	require.NotNil(t, got[1].PrevAmount)
	require.Equal(t, prev, *got[1].PrevAmount)

	// 分页：limit=1/offset=1 ⇒ 第二新的一行；越过末页 ⇒ 空切片（不是错误）。
	page, err := f.repos.ListOrgAudit(ctx, f.org.ID, 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, domain.OrgAuditActionBudgetReset, page[0].Action)

	tail, err := f.repos.ListOrgAudit(ctx, f.org.ID, 10, 99)
	require.NoError(t, err)
	require.Empty(t, tail, "越过末页 ⇒ 空结果（不是错误）")
}

// TestPGOrgMemberRemovalAndMembershipSnapshot 成员软删：行保留 status=removed + 审计；
// 授权快照装载只含 active 成员；removed 成员不可再收款（out 404）；重新激活可再收款。
func TestPGOrgMemberRemovalAndMembershipSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)
	f.credit(t, 500, nil)

	var removed *domain.OrgMember
	f.policyTx(t, func(tx repository.TxStore) error {
		if err := tx.LockOrgOwner(ctx, f.org.ID, f.owner.ID); err != nil {
			return err
		}
		var err error
		removed, err = tx.RemoveOrgMember(ctx, f.org.ID, f.member.ID, f.owner.ID)
		return err
	})
	require.Equal(t, domain.OrgMembershipStatusRemoved, removed.Status)
	require.Equal(t, int64(1), f.orgAuditCount(t, string(domain.OrgAuditActionMemberRemove)))

	facts, err := f.repos.LoadOrgMemberships(ctx)
	require.NoError(t, err)
	require.Len(t, facts, 1, "授权快照只含 active 成员")
	require.Equal(t, f.owner.ID, facts[0].UserID)
	require.Equal(t, domain.OrgRoleOwner, facts[0].Role)

	// removed 成员不可收款 ⇒ 404（ErrNotFound）。
	_, err = f.transfer(t, &domain.OrgTransferRequest{
		OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionOut,
		AmountMillis: 10, RequestKey: "out-removed", TargetUserID: f.member.ID,
	})
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Equal(t, int64(500), f.wallet(t).Balance, "失败转账不得动钱包")

	// 邀请接受路径的成员落库：removed 行原地再激活（role=member），快照重新含两人。
	f.policyTx(t, func(tx repository.TxStore) error {
		_, err := tx.AcceptOrgInviteMembership(ctx, f.org.ID, 999, f.member.ID)
		return err
	})
	facts, err = f.repos.LoadOrgMemberships(ctx)
	require.NoError(t, err)
	require.Len(t, facts, 2)
	var memberFact *domain.OrgMembershipFact
	for i := range facts {
		if facts[i].UserID == f.member.ID {
			memberFact = &facts[i]
		}
	}
	require.NotNil(t, memberFact)
	require.Equal(t, domain.OrgRoleMember, memberFact.Role, "邀请恒为 member（邀请表不存 role）")

	// 非 owner 的 owner 复核必须 404（K9 事务内二次校验）。
	err = f.repos.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.LockOrganization(ctx, f.org.ID); err != nil {
			return err
		}
		return tx.LockOrgOwner(ctx, f.org.ID, f.member.ID)
	})
	require.ErrorIs(t, err, repository.ErrNotFound, "成员不是 owner ⇒ 写命令 404")
}

// TestPGOrgTransferConcurrencyNoDeadlock K7′ 自然并发（不重试）：in × out /
// transfer × settle / transfer × credit / transfer × 软删 各若干轮，任何 40P01 都是
// 锁序回归。生产 withOrgWriteRetry 只是兜底，正确性凭这组全序。
func TestPGOrgTransferConcurrencyNoDeadlock(t *testing.T) {
	if testing.Short() {
		t.Skip("skip under -short")
	}
	const rounds = 20
	type pair struct {
		name  string
		left  func(f pgOrgFunds, t *testing.T) error
		right func(f pgOrgFunds, t *testing.T) error
	}
	pairs := []pair{
		{
			name: "in_x_out",
			left: func(f pgOrgFunds, t *testing.T) error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionIn, AmountMillis: 25, RequestKey: "race-in"})
				return err
			},
			right: func(f pgOrgFunds, t *testing.T) error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionOut, AmountMillis: 25, RequestKey: "race-out",
					TargetUserID: f.member.ID})
				return err
			},
		},
		{
			name: "transfer_x_settle",
			left: func(f pgOrgFunds, t *testing.T) error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionIn, AmountMillis: 30, RequestKey: "race-settle-in"})
				return err
			},
			right: func(f pgOrgFunds, t *testing.T) error {
				_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
				return err
			},
		},
		{
			name: "transfer_x_credit",
			left: func(f pgOrgFunds, t *testing.T) error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionOut, AmountMillis: 10, RequestKey: "race-credit-out",
					TargetUserID: f.member.ID})
				return err
			},
			right: func(f pgOrgFunds, t *testing.T) error {
				return f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
					_, _, err := tx.CreditOrgWallet(context.Background(), f.org.ID, 50,
						domain.OrgBalanceKindAdminCredit, nil, nil, nil)
					return err
				})
			},
		},
		{
			name: "transfer_x_softdelete",
			left: func(f pgOrgFunds, t *testing.T) error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionOut, AmountMillis: 10, RequestKey: "race-del-out",
					TargetUserID: f.member.ID})
				if errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrConflict) {
					return nil // 软删先提交 ⇒ 目标已不是 active 成员（合法业务结果）
				}
				return err
			},
			right: func(f pgOrgFunds, t *testing.T) error {
				return f.repos.WithTx(context.Background(), func(tx repository.TxStore) error {
					if err := tx.LockOrganization(context.Background(), f.org.ID); err != nil {
						return err
					}
					if err := tx.LockOrgOwner(context.Background(), f.org.ID, f.owner.ID); err != nil {
						return err
					}
					_, err := tx.RemoveOrgMember(context.Background(), f.org.ID, f.member.ID, f.owner.ID)
					if errors.Is(err, repository.ErrNotFound) {
						return nil
					}
					return err
				})
			},
		},
	}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			for round := 0; round < rounds; round++ {
				f := newPGOrgFundsRound(t, round)
				f.credit(t, 400, nil)
				f.setPersonalBalance(t, f.owner.ID, 400)
				f.seedOrgRows(t, 1, 60)

				start := make(chan struct{})
				errs := make(chan error, 2)
				var wg sync.WaitGroup
				for _, op := range []func(f pgOrgFunds, t *testing.T) error{p.left, p.right} {
					op := op
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						errs <- op(f, t)
					}()
				}
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					require.NoErrorf(t, err, "第 %d 轮 %s：不得死锁/失败（40P01 = K7′ 锁序回归）", round, p.name)
				}
			}
		})
	}
}

// TestPGOrgTransferLockStress 真函数压测（报告证据生成器；TEST_ORG_TRANSFER_STRESS=1
// 才跑，CI 不跑——分钟级证据，不是门）。口径：4 组合 × 125 轮 × 2 操作 = 1000 次事务
// （brief 要求的 ×500 真函数压测的超集）。
func TestPGOrgTransferLockStress(t *testing.T) {
	if os.Getenv("TEST_ORG_TRANSFER_STRESS") != "1" {
		t.Skip("set TEST_ORG_TRANSFER_STRESS=1 to run the org transfer lock stress")
	}
	const rounds = 250
	f := newPGOrgFunds(t)
	f.credit(t, 1_000_000, nil)
	f.setPersonalBalance(t, f.owner.ID, 1_000_000)
	f.seedOrgRows(t, 1, 60)
	for round := 0; round < rounds; round++ {
		start := make(chan struct{})
		errs := make(chan error, 3)
		var wg sync.WaitGroup
		ops := []func() error{
			func() error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionIn, AmountMillis: 3,
					RequestKey: "stress-in-" + itoa(round)})
				return err
			},
			func() error {
				_, err := f.transferTx(t, &domain.OrgTransferRequest{OrgID: f.org.ID, ActorID: f.owner.ID,
					Direction: domain.OrgTransferDirectionOut, AmountMillis: 2,
					RequestKey: "stress-out-" + itoa(round), TargetUserID: f.member.ID})
				return err
			},
			func() error {
				_, err := f.repos.SettleOrgBatch(context.Background(), 100, 1, 0)
				return err
			},
		}
		for _, op := range ops {
			op := op
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- op()
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoErrorf(t, err, "stress 第 %d 轮：不得出现 40P01/55P03", round)
		}
	}
}

// TestPGOrgListPageNonPositiveLimitUsesDefault 管理面组织列表的 `limit <= 0` 兜底
// （P6 F3）：repository 层必须取缺省 50（openapi 缺省），**不得**因为 service 传了
// 非正值就退化成「不带 LIMIT 的无界 SQL」——`ListOrganizations`（旧无参门面）正是
// 走 `limit=0` 进来的。total 不受 limit 影响（仍是满足条件的总数）。
func TestPGOrgListPageNonPositiveLimitUsesDefault(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()

	// 夹具已有 1 个组织；再造 50 个 ⇒ 恰 51 个（超过缺省页大小 50）。
	for i := 0; i < 50; i++ {
		_, err := f.repos.CreateOrganization(ctx, "list-default-"+itoa(i), f.owner.ID)
		require.NoError(t, err)
	}
	var all int64
	require.NoError(t, f.conn.QueryRow(ctx, `SELECT COUNT(*) FROM organizations`).Scan(&all))
	require.Equal(t, int64(51), all, "夹具前提：库内组织恰 51 个（1 个夹具组织 + 50 个新建）")

	for _, limit := range []int{0, -1} {
		page, total, err := f.repos.ListOrganizationsPage(ctx, "", nil, limit, 0)
		require.NoError(t, err)
		require.Len(t, page, 50, "limit=%d 必须落到缺省 50（无界返回全部 51 行即为回归）", limit)
		require.Equal(t, int64(51), total, "total 不受 limit 影响（满足条件的总数）")
		require.Less(t, page[0].ID, page[len(page)-1].ID, "缺省页仍按 id 升序")
	}
}

// TestPGOrgLeaveOrgMemberPrimitive S2 原语层的独立证据（service 用例证明的是
// 「入口 → 形态 → 结果」，本用例证明**原语本身**的判据）：
//   - 普通成员 ⇒ 软删 + `member_leave` 审计（不写 `member_remove`）；
//   - 重复 / 非成员 ⇒ ErrNotFound；
//   - **owner ⇒ ErrConflict，且不需要 `LockOrgOwner` 就能判出来**——这正是与
//     `RemoveOrgMember` 的关键差异：自退的 actor 是目标行本人，没有 owner 可比。
func TestPGOrgLeaveOrgMemberPrimitive(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)

	// 生产形态复刻：成员类事务 = 首语句 LockOrganization（service.orgFundPolicyTx）。
	leaveTx := func(t *testing.T, userID int64) (*domain.OrgMember, error) {
		t.Helper()
		var out *domain.OrgMember
		err := f.repos.WithTx(ctx, func(tx repository.TxStore) error {
			if err := tx.LockOrganization(ctx, f.org.ID); err != nil {
				return err
			}
			var err error
			out, err = tx.LeaveOrgMember(ctx, f.org.ID, userID)
			return err
		})
		return out, err
	}

	// ① 普通成员自退。
	left, err := leaveTx(t, f.member.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrgMembershipStatusRemoved, left.Status)
	require.Equal(t, f.member.ID, left.UserID)
	require.Equal(t, int64(1), f.orgAuditCount(t, string(domain.OrgAuditActionMemberLeave)))
	require.Zero(t, f.orgAuditCount(t, string(domain.OrgAuditActionMemberRemove)),
		"自退不得写 member_remove（否则审计分不清「被移除」与「自己走的」）")

	// ② 重复自退 ⇒ ErrNotFound（无 active 行）。
	_, err = leaveTx(t, f.member.ID)
	require.ErrorIs(t, err, repository.ErrNotFound)

	// ③ owner 自退 ⇒ ErrConflict（U1），行保持 active。
	_, err = leaveTx(t, f.owner.ID)
	require.ErrorIs(t, err, repository.ErrConflict, "owner 不能退出组织")
	require.Equal(t, int64(1), f.orgAuditCount(t, string(domain.OrgAuditActionMemberLeave)),
		"409 不得写审计")

	// ④ 非成员 ⇒ ErrNotFound。
	outsider, err := f.repos.CreateUser(ctx, &domain.User{
		Email: "leave-outsider@example.com", PasswordHash: "x",
		Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	_, err = leaveTx(t, outsider.ID)
	require.ErrorIs(t, err, repository.ErrNotFound)
}

// TestPGOrgLedgerOffsetPaging S3.1（org-member-selfservice）：台账/转账流水的
// `limit + offset` **真分页**。
//
// 判据（A5）：
//   - 第 2 页与第 1 页**不重叠**、并集按 id 降序连续（排序键是唯一列 `id` ⇒ 跨页不重复、
//     不漏行）；
//   - 越过末页 ⇒ 空结果（不是错误）；**本页不满 limit ⇒ 末页**（契约不带 total 的唯一
//     末页信号）；
//   - `offset` 负数与 `limit <= 0` 的兜底在仓储侧也不炸（PG 不认负 OFFSET）；
//   - transfers 是 ledger 的 kind 子集，同一 offset 语义（同一条 SQL 形态）。
func TestPGOrgLedgerOffsetPaging(t *testing.T) {
	ctx := context.Background()
	f := newPGOrgFunds(t)

	// 造 5 条 admin_credit 流水（id 递增 ⇒ 降序页 = 最新在前）。
	for i := 0; i < 5; i++ {
		f.credit(t, 10, nil)
	}
	// 再造 3 条转账流水（transfer_in 从个人余额转出，先给 owner 充上个人余额）。
	f.setPersonalBalance(t, f.owner.ID, 1000)
	for i := 0; i < 3; i++ {
		_, err := f.transfer(t, &domain.OrgTransferRequest{
			OrgID: f.org.ID, ActorID: f.owner.ID, Direction: domain.OrgTransferDirectionIn,
			AmountMillis: 5, RequestKey: "page-in-" + itoa(i),
		})
		require.NoError(t, err)
	}

	first, err := f.repos.ListOrgBalanceLogs(ctx, f.org.ID, 2, 0)
	require.NoError(t, err)
	require.Len(t, first, 2, "第 1 页满页")
	second, err := f.repos.ListOrgBalanceLogs(ctx, f.org.ID, 2, 2)
	require.NoError(t, err)
	require.Len(t, second, 2, "第 2 页满页")
	require.NotEqual(t, first[0].ID, second[0].ID, "第 2 页不得与第 1 页重叠")
	require.NotEqual(t, first[1].ID, second[0].ID)
	require.Greater(t, first[1].ID, second[0].ID, "id 降序跨页连续（无重复/漏行）")

	// 末页信号：全量 8 行，limit=2 的第 4 页恰好满页、第 5 页空。
	last, err := f.repos.ListOrgBalanceLogs(ctx, f.org.ID, 2, 6)
	require.NoError(t, err)
	require.Len(t, last, 2, "第 4 页（offset=6）恰满")
	beyond, err := f.repos.ListOrgBalanceLogs(ctx, f.org.ID, 2, 8)
	require.NoError(t, err)
	require.Empty(t, beyond, "越过末页 ⇒ 空结果（不是错误）")

	// 兜底：limit<=0 落到 100、offset<0 归零（PG 对负 OFFSET 直接报错）。
	def, err := f.repos.ListOrgBalanceLogs(ctx, f.org.ID, 0, -5)
	require.NoError(t, err)
	require.Len(t, def, 8, "limit<=0 ⇒ 缺省 100，offset<0 ⇒ 0")

	// transfers：kind 子集（transfer_in/out）同一 offset 语义。
	tFirst, err := f.repos.ListOrgTransferLogs(ctx, f.org.ID, 2, 0)
	require.NoError(t, err)
	require.Len(t, tFirst, 2)
	tSecond, err := f.repos.ListOrgTransferLogs(ctx, f.org.ID, 2, 2)
	require.NoError(t, err)
	require.Len(t, tSecond, 1, "转账共 3 行 ⇒ 第 2 页只剩 1 行（**本页不满 limit = 末页**）")
	require.Greater(t, tFirst[1].ID, tSecond[0].ID, "id 降序跨页连续")
	tBeyond, err := f.repos.ListOrgTransferLogs(ctx, f.org.ID, 2, 3)
	require.NoError(t, err)
	require.Empty(t, tBeyond)
}

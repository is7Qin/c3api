// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// fakestore_org_funds_test.go 组织**资金轴**（P3）在 service 面的 store 替身：
// 钱包读/台账读（OrgFundsStore）+ 事务内六个资金原语（repository.TxStore）。
//
// 替身只实现「服务面真的会用到」的语义：金额正负、余额/应收不足 → ErrConflict、
// request_key 幂等（命中不二次记账）、spend_limit_millis=0 清 used。锁序与重试的
// 结构性证据在 repository 的 PG 门禁（锁 organizations 行是第一句），替身只记录
// 调用顺序（供 service 用例断言「事务第一句是锁组织」）。

import (
	"context"
	"fmt"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// --- clone helpers（WithTx 暂存用；定义在同一测试包内供 fakestore_test.go 调用） ---

func cloneOrgWalletMap(m map[int64]*domain.OrgWallet) map[int64]*domain.OrgWallet {
	out := make(map[int64]*domain.OrgWallet, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func cloneOrgLedgerMap(m map[int64][]*domain.OrgBalanceLog) map[int64][]*domain.OrgBalanceLog {
	out := make(map[int64][]*domain.OrgBalanceLog, len(m))
	for k, rows := range m {
		cp := make([]*domain.OrgBalanceLog, 0, len(rows))
		for _, r := range rows {
			c := *r
			cp = append(cp, &c)
		}
		out[k] = cp
	}
	return out
}

func cloneOrgFundMemberMap(m map[int64]map[int64]*domain.OrgFundMember) map[int64]map[int64]*domain.OrgFundMember {
	out := make(map[int64]map[int64]*domain.OrgFundMember, len(m))
	for orgID, members := range m {
		cp := make(map[int64]*domain.OrgFundMember, len(members))
		for uid, f := range members {
			c := *f
			cp[uid] = &c
		}
		out[orgID] = cp
	}
	return out
}

// seedOrgWallet 种子钱包行（service 用例用）。
func (o *fakeStoreOrgs) seedOrgWallet(orgID, balance, receivables int64) {
	if o.orgWallets == nil {
		o.orgWallets = make(map[int64]*domain.OrgWallet)
	}
	o.orgWallets[orgID] = &domain.OrgWallet{OrgID: orgID, Balance: balance, Receivables: receivables}
}

// seedOrgFundMember 种子成员资金事实。
func (o *fakeStoreOrgs) seedOrgFundMember(orgID, userID int64, useBal, fallback bool, limit, used int64) {
	if o.orgFundMembers == nil {
		o.orgFundMembers = make(map[int64]map[int64]*domain.OrgFundMember)
	}
	if o.orgFundMembers[orgID] == nil {
		o.orgFundMembers[orgID] = make(map[int64]*domain.OrgFundMember)
	}
	o.orgFundMembers[orgID][userID] = &domain.OrgFundMember{
		OrgID: orgID, UserID: userID, UseOrgBalance: useBal, FallbackPersonal: fallback,
		SpendLimitMillis: limit, SpendUsedMillis: used,
	}
}

// --- fakeStore（OrgFundsStore 读面；方法挂在 *fakeStoreOrgs 上，经嵌入提升） ---

func (o *fakeStoreOrgs) GetOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	w, ok := o.orgWallets[orgID]
	if !ok {
		return nil, repository.ErrNotFound
	}
	c := *w
	return &c, nil
}

func (o *fakeStoreOrgs) ListOrgBalanceLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	rows := o.orgLedger[orgID]
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	out := make([]*domain.OrgBalanceLog, 0, len(rows))
	for _, r := range rows {
		c := *r
		out = append(out, &c)
	}
	return out, nil
}

// --- fakeTx（资金原语；WithTx 暂存） ---

// recordOp 记录事务内语句先后序（锁序形态/pgretry 用例观测面；WithTx 提交/回滚后回写）。
func (f *fakeTx) recordOp(op string) { f.orgFundTxOps = append(f.orgFundTxOps, op) }

func (f *fakeTx) LockOrganization(ctx context.Context, orgID int64) error {
	f.recordOp("lock_organization")
	f.orgLockOrder = append(f.orgLockOrder, orgID)
	if _, ok := f.orgWallets[orgID]; ok {
		return nil
	}
	if _, ok := f.orgFundMembers[orgID]; ok {
		return nil
	}
	return fmt.Errorf("%w: organization id=%d", repository.ErrNotFound, orgID)
}

func (f *fakeTx) walletOf(orgID int64) *domain.OrgWallet {
	if f.orgWallets == nil {
		f.orgWallets = make(map[int64]*domain.OrgWallet)
	}
	w, ok := f.orgWallets[orgID]
	if !ok {
		w = &domain.OrgWallet{OrgID: orgID}
		f.orgWallets[orgID] = w
	}
	return w
}

func (f *fakeTx) replayOrgRequest(orgID int64, requestKey *string) bool {
	if requestKey == nil {
		return false
	}
	for _, row := range f.orgLedger[orgID] {
		if row.RequestKey != nil && *row.RequestKey == *requestKey {
			return true
		}
	}
	return false
}

func (f *fakeTx) appendOrgLog(orgID int64, kind string, amount int64, w *domain.OrgWallet) *domain.OrgBalanceLog {
	row := &domain.OrgBalanceLog{OrgID: orgID, Kind: kind, Amount: amount,
		BalanceAfter: w.Balance, ReceivablesAfter: w.Receivables}
	if f.orgLedger == nil {
		f.orgLedger = make(map[int64][]*domain.OrgBalanceLog)
	}
	f.orgLedger[orgID] = append([]*domain.OrgBalanceLog{row}, f.orgLedger[orgID]...)
	return row
}

func (f *fakeTx) CreditOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	f.recordOp("credit_wallet")
	if amount <= 0 {
		return nil, false, fmt.Errorf("%w: credit amount must be positive", repository.ErrInvalidInput)
	}
	if f.replayOrgRequest(orgID, requestKey) {
		w := f.walletOf(orgID)
		c := *w
		return &c, false, nil
	}
	w := f.walletOf(orgID)
	toR := min(w.Receivables, amount)
	w.Receivables -= toR
	w.Balance += amount - toR
	row := f.appendOrgLog(orgID, kind, amount, w)
	row.RequestKey = requestKey
	row.ActorID = actorID
	row.Memo = memo
	c := *w
	return &c, true, nil
}

func (f *fakeTx) DebitOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	f.recordOp("debit_wallet")
	if amount <= 0 {
		return nil, false, fmt.Errorf("%w: debit amount must be positive", repository.ErrInvalidInput)
	}
	if f.replayOrgRequest(orgID, requestKey) {
		w := f.walletOf(orgID)
		c := *w
		return &c, false, nil
	}
	w := f.walletOf(orgID)
	if w.Balance < amount {
		return nil, false, fmt.Errorf("%w: organization balance insufficient", repository.ErrConflict)
	}
	w.Balance -= amount
	row := f.appendOrgLog(orgID, kind, amount, w)
	row.RequestKey = requestKey
	row.ActorID = actorID
	row.Memo = memo
	c := *w
	return &c, true, nil
}

func (f *fakeTx) WriteOffOrgWallet(ctx context.Context, orgID, amount int64, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	f.recordOp("write_off_wallet")
	if amount <= 0 {
		return nil, false, fmt.Errorf("%w: write-off amount must be positive", repository.ErrInvalidInput)
	}
	if f.replayOrgRequest(orgID, requestKey) {
		w := f.walletOf(orgID)
		c := *w
		return &c, false, nil
	}
	w := f.walletOf(orgID)
	if w.Receivables < amount {
		return nil, false, fmt.Errorf("%w: write-off exceeds organization receivables", repository.ErrConflict)
	}
	w.Receivables -= amount
	row := f.appendOrgLog(orgID, domain.OrgBalanceKindWriteOff, amount, w)
	row.RequestKey = requestKey
	row.ActorID = actorID
	row.Memo = memo
	c := *w
	return &c, true, nil
}

func (f *fakeTx) UpdateOrgMemberFunds(ctx context.Context, p *domain.OrgMemberFundPatch) (*domain.OrgFundMember, error) {
	f.recordOp("update_member_funds")
	m, ok := f.orgFundMembers[p.OrgID][p.UserID]
	if !ok {
		return nil, fmt.Errorf("%w: org member org=%d user=%d", repository.ErrNotFound, p.OrgID, p.UserID)
	}
	if p.UseOrgBalance != nil {
		m.UseOrgBalance = *p.UseOrgBalance
	}
	if p.FallbackPersonal != nil {
		m.FallbackPersonal = *p.FallbackPersonal
	}
	if p.SpendLimitMillis != nil {
		m.SpendLimitMillis = *p.SpendLimitMillis
		if *p.SpendLimitMillis == 0 {
			m.SpendUsedMillis = 0
		}
	}
	c := *m
	return &c, nil
}

func (f *fakeTx) ResetOrgMemberBudget(ctx context.Context, orgID, userID, actorID int64) (int64, error) {
	f.recordOp("reset_member_budget")
	m, ok := f.orgFundMembers[orgID][userID]
	if !ok {
		return 0, fmt.Errorf("%w: org member org=%d user=%d", repository.ErrNotFound, orgID, userID)
	}
	prev := m.SpendUsedMillis
	m.SpendUsedMillis = 0
	w := f.walletOf(orgID)
	_ = f.appendOrgLog(orgID, domain.OrgBalanceKindBudgetReset, prev, w)
	return prev, nil
}

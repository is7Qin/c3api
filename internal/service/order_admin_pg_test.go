// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// 每例独立计数；只替换限流存储，口令验证、订单与所有账务写均走真实实现。
type orderTestBudget struct{ checks atomic.Int64 }

func (b *orderTestBudget) AllowOrderConfirmation(context.Context, int64) (bool, error) {
	b.checks.Add(1)
	return true, nil
}

type orderPG struct {
	svc    *Service
	repo   *repository.Repository
	conn   *pgx.Conn
	actor  domain.FundsActor
	uid    int64
	inv    invRecorder
	pub    pubRecorder
	budget orderTestBudget
}

func (e *orderPG) admin(t *testing.T, email string) domain.FundsActor {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(orderTestPassword), bcrypt.MinCost)
	require.NoError(t, err)
	u, err := e.repo.CreateUser(t.Context(), &domain.User{Email: email, PasswordHash: string(hash),
		Role: domain.RolePlatformAdmin, Status: domain.UserStatusActive})
	require.NoError(t, err)
	return domain.FundsActor{UserID: u.ID, TokenVersion: u.TokenVersion}
}

func newOrderPG(t *testing.T) *orderPG {
	t.Helper()
	e := &orderPG{repo: pgSubRepos(t), conn: pgSweepConn(t)}
	e.uid = pgSubUserRow(t, e.repo, "customer@example.test", 0).ID
	e.actor = e.admin(t, "operator@example.test")
	reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{
		subTestProvider{name: "subpay"}, &hostedProvider{subTestProvider: subTestProvider{name: "hosted"}},
	})
	require.NoError(t, err)
	_, err = e.repo.SetSetting(t.Context(), domain.SettingPaymentEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	e.svc = New(Deps{Store: e.repo, PaymentRegistry: reg, Invalidate: &e.inv, Publisher: &e.pub,
		EmailCodeStore: testEmailCodes, OrderConfirmations: &e.budget})
	return e
}

func (e *orderPG) disablePayment(t *testing.T) {
	t.Helper()
	_, err := e.repo.SetSetting(t.Context(), domain.SettingPaymentEnabled, domain.SettingTypeSwitch, "false")
	require.NoError(t, err)
	require.NoError(t, e.svc.ReloadSettings(t.Context()))
	require.False(t, e.svc.PaymentEnabled())
}

func (e *orderPG) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	tag, err := e.conn.Exec(t.Context(), query, args...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

type orderBooks struct {
	balance                                                          int64
	orders, paid, actions, codes, uses, logs, cycles, events, grants int
}

// 从独立连接读已提交事实。整库按测试隔离，孤儿码、临时订单、旁人流水也不能漏掉。
func (e *orderPG) books(t *testing.T) orderBooks {
	t.Helper()
	var b orderBooks
	require.NoError(t, e.conn.QueryRow(t.Context(), `SELECT
		COALESCE((SELECT balance FROM users WHERE id=$1),0),
		(SELECT count(*) FROM orders), (SELECT count(*) FROM orders WHERE status='paid'),
		(SELECT count(*) FROM order_admin_actions), (SELECT count(*) FROM redemption_codes),
		(SELECT count(*) FROM redemption_uses), (SELECT count(*) FROM balance_logs),
		(SELECT count(*) FROM subscription_cycles), (SELECT count(*) FROM subscription_events),
		(SELECT count(*) FROM temp_balances)`, e.uid).Scan(&b.balance, &b.orders, &b.paid,
		&b.actions, &b.codes, &b.uses, &b.logs, &b.cycles, &b.events, &b.grants))
	return b
}

func (e *orderPG) published(t *testing.T, n int) {
	t.Helper()
	require.Equal(t, n, e.inv.countKind("users"))
	require.Equal(t, n, e.inv.countKind("keys"))
	require.Equal(t, n, e.pub.total())
	if n > 0 {
		require.True(t, e.pub.last().Users && e.pub.last().Keys)
	}
}

func (e *orderPG) topup(t *testing.T, no string) *domain.Order {
	t.Helper()
	o, err := e.repo.CreateOrder(t.Context(), &domain.Order{OutTradeNo: no, UserID: e.uid,
		Provider: "subpay", AccountKey: "subpay_main", PayType: "alipay", Status: domain.OrderStatusPending,
		CreditMilli: 10_050_000_003, PayMinor: 7236, Currency: "CNY", RateMicro: 7_200_000,
		ExpiresAt: time.Now().UTC().Add(time.Hour), RawNotify: new(`{"original":"evidence"}`),
		FailCount: 2, FailReason: new("internal"), LastNotifyAt: new(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))})
	require.NoError(t, err)
	return o
}

func (e *orderPG) detail(t *testing.T, id int64) *AdminOrderView {
	t.Helper()
	v, err := e.svc.GetAdminOrder(t.Context(), id)
	require.NoError(t, err)
	return v
}

type closeQuery struct {
	orderQueryProvider
	called      int
	beforeReply func()
}

func (p *closeQuery) Query(ctx context.Context, cfg domain.AccountConfig, no string) (domain.NotifyEvent, error) {
	p.called++
	if p.beforeReply != nil {
		p.beforeReply()
	}
	return p.orderQueryProvider.Query(ctx, cfg, no)
}

func (e *orderPG) closeTarget(t *testing.T) (*domain.Order, *closeQuery) {
	t.Helper()
	o := e.topup(t, "unpaid")
	p := &closeQuery{orderQueryProvider: orderQueryProvider{subTestProvider{name: o.Provider}, domain.NotifyEvent{Status: domain.NotifyStatusOther}}}
	reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{p})
	require.NoError(t, err)
	e.svc.paymentRegistry = reg
	_, err = e.repo.CreatePaymentAccount(t.Context(), &domain.PaymentAccount{Key: o.AccountKey, Provider: o.Provider, MerchantRef: "merchant-sub", DisplayName: "test", Config: []byte(`{}`), Enabled: true})
	require.NoError(t, err)
	return o, p
}

// Hold back the committed row (ordinary UPDATE or verified transaction) until a
// second operator has finished collecting against the newly closed order.
type afterCloseCommit struct {
	Store
	after func()
}

func (s *afterCloseCommit) CloseOrder(ctx context.Context, id int64, reason *string) (*domain.Order, error) {
	o, err := s.Store.CloseOrder(ctx, id, reason)
	if err == nil && o != nil {
		s.after()
	}
	return o, err
}

func (s *afterCloseCommit) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	err := s.Store.WithTx(ctx, fn)
	if err == nil {
		s.after()
	}
	return err
}

func TestOrderCloseAuditFailurePG(t *testing.T) {
	e := newOrderPG(t)
	ctx := t.Context()
	o, query := e.closeTarget(t)
	query.event = domain.NotifyEvent{Status: domain.NotifyStatusPaid, PaidMinor: o.PayMinor + 1, TradeNo: "wrong-amount"}
	log, path := newWarnFileLogger(t)
	e.svc.log = log
	_, err := e.conn.Exec(ctx, `CREATE FUNCTION fail_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'order-sql-marker'; END $$;
		CREATE TRIGGER fail_audit BEFORE UPDATE OF fail_count ON orders FOR EACH ROW EXECUTE FUNCTION fail_audit()`)
	require.NoError(t, err)
	_, err = e.svc.CloseOrder(ctx, o.ID, e.actor, &OrderConfirmation{Password: orderTestPassword, Reason: "checked"})
	require.ErrorIs(t, err, ErrUpstream)
	require.Equal(t, "amount", OrderFailReason(err))
	require.NoError(t, log.Sync())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(raw), "mark notify failure"))
	require.False(t, strings.Contains(string(raw), "order-sql-marker"))
	v := e.detail(t, o.ID)
	require.Empty(t, v.Detail.Actions)
	require.Equal(t, domain.OrderStatusPending, v.Detail.Order.Status)
}

func TestOrderCloseAdmissionPG(t *testing.T) {
	e := newOrderPG(t)
	o, query := e.closeTarget(t)
	before := e.books(t)
	for _, tc := range []struct {
		actor  domain.FundsActor
		reason string
		want   error
	}{
		{domain.FundsActor{}, "checked", ErrForbidden},
		{e.actor, " ", ErrInvalidInput},
		{e.actor, "un\x00safe", ErrInvalidInput},
		{e.actor, strings.Repeat("界", 257), ErrInvalidInput},
	} {
		res, err := e.svc.CloseOrder(t.Context(), o.ID, tc.actor, &OrderConfirmation{Password: orderTestPassword, Reason: tc.reason})
		require.ErrorIs(t, err, tc.want)
		require.Nil(t, res)
	}
	require.Zero(t, query.called)
	require.Zero(t, e.budget.checks.Load())
	require.Equal(t, before, e.books(t))
	require.Equal(t, domain.OrderStatusPending, e.detail(t, o.ID).Detail.Order.Status)
}

func TestOrderCloseReplyRacePG(t *testing.T) {
	for _, mode := range []string{"ordinary", "verified", "rotated", "deadlock", "lock timeout", "lost claim"} {
		t.Run(mode, func(t *testing.T) {
			e := newOrderPG(t)
			ctx := t.Context()
			o, query := e.closeTarget(t)
			force := &OrderConfirmation{Password: orderTestPassword, Reason: " checked "}
			before := e.books(t)
			switch mode {
			case "ordinary", "verified":
				other := e.admin(t, "other@example.test")
				if mode == "ordinary" {
					force = nil
				}
				e.svc.store = &afterCloseCommit{Store: e.repo, after: func() {
					e.svc.store = e.repo
					v := e.detail(t, o.ID)
					require.Equal(t, domain.OrderStatusClosed, v.Detail.Order.Status)
					require.True(t, v.CanForcePay)
					if force != nil {
						require.Equal(t, int64(1), e.budget.checks.Load())
						require.Len(t, v.Detail.Actions, 1)
						a := v.Detail.Actions[0]
						require.Equal(t, domain.OrderActionClose, a.Action)
						require.Equal(t, e.actor.UserID, a.ActorID)
						require.Equal(t, "checked", a.Reason)
						require.Equal(t, new(false), a.OverrideUsed)
					} else {
						require.Zero(t, e.budget.checks.Load())
						require.Empty(t, v.Detail.Actions)
					}
					e.published(t, 0)
					_, err := e.svc.ForcePayOrder(ctx, other, o.ID, forceInput(&v.Detail.Order))
					require.NoError(t, err)
				}}
				res, err := e.svc.CloseOrder(ctx, o.ID, e.actor, force)
				require.NoError(t, err)
				require.Equal(t, domain.OrderStatusClosed, res.Status)
				require.Equal(t, res.Status, res.Order.Status)
				require.Nil(t, res.Order.PaidAt)
				require.False(t, res.Credited)
				v := e.detail(t, o.ID)
				require.Equal(t, domain.OrderStatusPaid, v.Detail.Order.Status)
				require.NotEmpty(t, v.Detail.Actions)
				require.Equal(t, other.UserID, v.Detail.Actions[len(v.Detail.Actions)-1].ActorID)
				require.Equal(t, o.CreditMilli, e.books(t).balance)
				e.published(t, 1)
			case "rotated":
				query.beforeReply = func() { require.NoError(t, e.repo.UpdateUserPassword(ctx, e.actor.UserID, "rotated")) }
				res, err := e.svc.CloseOrder(ctx, o.ID, e.actor, force)
				require.ErrorIs(t, err, ErrForbidden)
				require.Nil(t, res)
			default:
				fault := &orderFaultStore{Store: e.repo, fault: "claim error", err: &pgconn.PgError{Code: "40P01"}}
				if mode == "lock timeout" {
					fault.err = &pgconn.PgError{Code: "55P03"}
				}
				if mode == "lost claim" {
					fault.fault = mode
				}
				e.svc.store = fault
				res, err := e.svc.CloseOrder(ctx, o.ID, e.actor, force)
				require.Error(t, err)
				require.Nil(t, res)
				if mode == "lost claim" {
					require.ErrorIs(t, err, ErrConflict)
					require.Equal(t, 1, fault.attempts)
				} else {
					require.Equal(t, 3, fault.attempts)
				}
			}
			require.Equal(t, 1, query.called)
			if mode != "ordinary" && mode != "verified" {
				require.Equal(t, int64(1), e.budget.checks.Load())
				require.Equal(t, domain.OrderStatusPending, e.detail(t, o.ID).Detail.Order.Status)
				require.Equal(t, before, e.books(t))
				e.published(t, 0)
			}
		})
	}
}

func TestOrderAdminTopupPG(t *testing.T) {
	ctx := t.Context()
	e := newOrderPG(t)
	before := e.books(t)
	r, err := e.svc.CreateManualOrder(ctx, e.actor, creditInput(e.uid))
	require.NoError(t, err)
	require.False(t, r.Replayed)
	require.Positive(t, r.ID)
	require.Regexp(t, `^P[0-9]{14}[A-Z0-9]{10}$`, r.OrderNo)
	require.Equal(t, "balance_credited", r.Effect)
	const units = int64(1005) * domain.MoneyUnitsPerCent
	after := e.books(t)
	require.Equal(t, units, after.balance-before.balance)
	require.Equal(t, orderBooks{balance: units, orders: 1, paid: 1, actions: 1, codes: 1, uses: 1, logs: 1}, after)
	v := e.detail(t, r.ID)
	require.False(t, v.CanForcePay)
	o := v.Detail.Order
	require.Equal(t, domain.Order{ID: r.ID, OutTradeNo: r.OrderNo, UserID: e.uid, Kind: domain.OrderKindTopup,
		Status: domain.OrderStatusPaid, PayType: "manual", Provider: "manual", RateMicro: 1_000_000, Currency: "USD",
		PayMinor: 1005, CreditMilli: units, RedemptionCodeID: o.RedemptionCodeID,
		CreatedAt: o.CreatedAt, ExpiresAt: o.CreatedAt, PaidAt: o.PaidAt}, o)
	require.NotNil(t, o.PaidAt)
	require.NotNil(t, o.RedemptionCodeID)
	require.Len(t, v.Detail.Actions, 1)
	require.Equal(t, domain.OrderAdminAction{OrderID: r.ID, Action: "manual_credit", ActorID: e.actor.UserID,
		ReceiptRef: new("BANK:TX-123"), Reason: "线下核账", CreatedAt: v.Detail.Actions[0].CreatedAt}, v.Detail.Actions[0])
	code, err := e.repo.GetCode(ctx, *o.RedemptionCodeID)
	require.NoError(t, err)
	require.Equal(t, 1, code.UsedCount)
	require.Equal(t, 1, code.MaxUses)
	require.Equal(t, units, code.Value)
	require.Equal(t, new("order "+r.OrderNo), code.Remark)
	var n int
	require.NoError(t, e.conn.QueryRow(ctx, `SELECT count(*) FROM redemption_uses WHERE user_id=$1 AND code_id=$2 AND value=$3`, e.uid, code.ID, units).Scan(&n))
	require.Equal(t, 1, n)
	logs, _, err := e.repo.ListUserBalanceLogs(ctx, e.uid, repository.ListQuery{})
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, domain.BalanceSourceRedemption, logs[0].Source)
	require.Equal(t, units, logs[0].Amount)
	require.Equal(t, units, logs[0].BalanceAfter)
	require.Equal(t, new(code.Code+" (order "+r.OrderNo+")"), logs[0].Note)
	e.published(t, 1)
}

func (e *orderPG) adjustment(t *testing.T, uid, amount int64, source domain.BalanceLogSource) *int64 {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, e.repo.CreateBalanceLog(ctx, &domain.BalanceLog{UserID: uid, Amount: amount, Source: source,
		OperatorID: e.actor.UserID, BalanceAfter: amount}))
	rows, _, err := e.repo.ListUserBalanceLogs(ctx, uid, repository.ListQuery{})
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	return &rows[0].ID
}

func TestOrderAdminLinkPG(t *testing.T) {
	ctx := t.Context()
	e := newOrderPG(t)
	const units = int64(1005) * domain.MoneyUnitsPerCent
	require.NoError(t, e.repo.UpdateUserBalance(ctx, e.uid, units))
	good := e.adjustment(t, e.uid, units, domain.BalanceSourceAdminAdjust)
	other := e.adjustment(t, e.uid, units, domain.BalanceSourceAdminAdjust)
	wrong := []*int64{
		e.adjustment(t, e.actor.UserID, units, domain.BalanceSourceAdminAdjust),
		e.adjustment(t, e.uid, -units, domain.BalanceSourceAdminAdjust),
		e.adjustment(t, e.uid, units, domain.BalanceSourceRedemption),
		e.adjustment(t, e.uid, units+1, domain.BalanceSourceAdminAdjust), new(int64(99999)),
	}
	in := creditInput(e.uid)
	in.Mode = "link_adjustment"
	before := e.books(t)
	for _, in.BalanceLogID = range wrong {
		_, err := e.svc.CreateManualOrder(ctx, e.actor, in)
		require.Equal(t, ErrConflict, err)
	}
	require.Equal(t, before, e.books(t))
	in.BalanceLogID = good
	r, err := e.svc.CreateManualOrder(ctx, e.actor, in)
	require.NoError(t, err)
	require.Equal(t, "existing_credit_linked", r.Effect)
	v := e.detail(t, r.ID)
	require.Nil(t, v.Detail.Order.RedemptionCodeID)
	require.Nil(t, v.Detail.Order.ResolvedAt)
	require.Len(t, v.Detail.Actions, 1)
	require.Equal(t, good, v.Detail.Actions[0].BalanceLogID)
	require.NotNil(t, v.Detail.Actions[0].BalanceLogCreatedAt)
	require.Equal(t, "manual_link", v.Detail.Actions[0].Action)
	again, err := e.svc.CreateManualOrder(ctx, e.actor, in)
	require.NoError(t, err)
	r.Replayed = true
	require.Equal(t, r, again)
	in.BalanceLogID = other
	_, err = e.svc.CreateManualOrder(ctx, e.actor, in)
	require.Equal(t, ErrConflict, err)
	in.BalanceLogID, in.ReceiptRef = good, "BANK:ALTERNATE"
	_, err = e.svc.CreateManualOrder(ctx, e.actor, in)
	require.Equal(t, ErrConflict, err)
	before.orders, before.paid, before.actions = 1, 1, 1
	require.Equal(t, before, e.books(t), "link must neither credit nor leave a losing provisional order")
	e.published(t, 0)
}

func TestOrderAdminReplayPG(t *testing.T) {
	ctx := t.Context()
	e := newOrderPG(t)
	in := creditInput(e.uid)
	in.AmountUSD = "010.5"
	first, err := e.svc.CreateManualOrder(ctx, e.actor, in)
	require.NoError(t, err)
	before := e.books(t)
	e.disablePayment(t)
	e.exec(t, `UPDATE users SET status='disabled' WHERE id=$1`, e.uid)
	in.AmountUSD, in.ReceiptRef, in.Confirmation.Reason = "10.50", " BANK:TX-123 ", "线下核账"
	again, err := e.svc.CreateManualOrder(ctx, e.actor, in)
	require.NoError(t, err)
	first.Replayed = true
	require.Equal(t, first, again)
	require.EqualValues(t, 2, e.budget.checks.Load())
	other := e.admin(t, "other@example.test")
	for _, change := range []func(*domain.FundsActor, *ManualOrderInput){
		func(a *domain.FundsActor, _ *ManualOrderInput) { *a = other },
		func(_ *domain.FundsActor, i *ManualOrderInput) { i.UserID = e.actor.UserID },
		func(_ *domain.FundsActor, i *ManualOrderInput) { i.AmountUSD = "10.51" },
		func(_ *domain.FundsActor, i *ManualOrderInput) { i.Confirmation.Reason = "查账" },
		func(_ *domain.FundsActor, i *ManualOrderInput) {
			i.Mode, i.BalanceLogID = "link_adjustment", new(int64(1))
		},
	} {
		a, changed := e.actor, in
		change(&a, &changed)
		got, err := e.svc.CreateManualOrder(ctx, a, changed)
		require.Equal(t, ErrConflict, err)
		require.Zero(t, got)
	}
	bad := in
	bad.Confirmation.Password = "wrong"
	_, err = e.svc.CreateManualOrder(ctx, e.actor, bad)
	require.Equal(t, ErrForbidden, err)
	in.ReceiptRef = "bank:new"
	_, err = e.svc.CreateManualOrder(ctx, e.actor, in)
	require.Equal(t, ErrUnavailable, err)
	require.Equal(t, before, e.books(t))
	e.published(t, 1)
}

func TestOrderAdminForcePG(t *testing.T) {
	for _, status := range []domain.OrderStatus{domain.OrderStatusPending, domain.OrderStatusClosed} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			e := newOrderPG(t)
			o, other := e.topup(t, "original"), e.topup(t, "other")
			e.exec(t, `UPDATE orders SET status=$2, expires_at=now()-interval '1 day' WHERE id=$1`, o.ID, status)
			if status == domain.OrderStatusClosed { // 当前商户已停用、报价也与原单不同。
				account, err := e.repo.CreatePaymentAccount(ctx, &domain.PaymentAccount{Key: o.AccountKey,
					Provider: o.Provider, MerchantRef: "merchant-sub", DisplayName: "test", Config: []byte(`{}`)})
				require.NoError(t, err)
				_, err = e.repo.UpsertPaymentChannel(ctx, account.ID, &domain.PaymentChannel{
					PayType: o.PayType, Currency: o.Currency, RateMicro: 8_500_000, MaxUSD: 100})
				require.NoError(t, err)
			}
			e.disablePayment(t) // 旧单无需当前商户、支付开关或报价。
			v := e.detail(t, o.ID)
			require.True(t, v.CanForcePay)
			orig := v.Detail.Order
			in := forceInput(&orig)
			bad := in
			bad.OrderNo = other.OutTradeNo
			_, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, bad)
			require.Equal(t, ErrConflict, err)
			_, err = e.svc.ForcePayOrder(ctx, e.actor, 99999, in)
			require.Equal(t, ErrNotFound, err)
			_, err = e.svc.GetAdminOrder(ctx, 99999)
			require.Equal(t, ErrNotFound, err)
			r, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, in)
			require.NoError(t, err)
			require.Equal(t, OrderReceipt{ID: o.ID, OrderNo: o.OutTradeNo, Effect: "balance_credited"}, r)
			paid := e.detail(t, o.ID)
			require.False(t, paid.CanForcePay)
			require.Len(t, paid.Detail.Actions, 1)
			a := paid.Detail.Actions[0]
			require.Equal(t, domain.OrderAdminAction{OrderID: o.ID, ActorID: e.actor.UserID, Action: "force_pay", FromStatus: &status,
				ReceiptRef: new("BANK:TX-123"), Reason: "线下核账", CreatedAt: a.CreatedAt}, a)
			got := paid.Detail.Order
			require.NotNil(t, got.PaidAt)
			require.NotNil(t, got.ResolvedAt)
			require.NotNil(t, got.RedemptionCodeID)
			orig.Status, orig.PaidAt, orig.ResolvedAt, orig.RedemptionCodeID = domain.OrderStatusPaid, got.PaidAt, got.ResolvedAt, got.RedemptionCodeID
			require.Equal(t, orig, got, "snapshot, channel evidence and failure history must be unchanged")
			in.ReceiptRef = " BANK:TX-123 "
			again, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, in)
			require.NoError(t, err)
			r.Replayed = true
			require.Equal(t, r, again)
			for _, change := range []func(*ForcePayInput){
				func(i *ForcePayInput) {
					i.ExpectedStatus = domain.OrderStatusClosed
					if status == domain.OrderStatusClosed {
						i.ExpectedStatus = domain.OrderStatusPending
					}
				},
				func(i *ForcePayInput) { i.OrderNo = other.OutTradeNo },
				func(i *ForcePayInput) { i.ReceiptRef = "bank:new" },
				func(i *ForcePayInput) { i.Confirmation.Reason = "other" },
			} {
				changed := in
				change(&changed)
				out, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, changed)
				require.Equal(t, ErrConflict, err)
				require.Zero(t, out)
			}
			_, err = e.svc.ForcePayOrder(ctx, e.actor, other.ID, forceInput(other))
			require.Equal(t, ErrConflict, err)
			_, err = e.svc.CreateManualOrder(ctx, e.actor, creditInput(e.uid))
			require.Equal(t, ErrConflict, err)
			require.Equal(t, orderBooks{balance: o.CreditMilli, orders: 2, paid: 1, actions: 1, codes: 1, uses: 1, logs: 1}, e.books(t))
			e.published(t, 1)
		})
	}
}

func TestOrderAdminSourcePG(t *testing.T) {
	e := newOrderPG(t)
	ctx := t.Context()
	for _, tc := range []struct{ name, fields string }{
		{"unknown", `provider='unknown'`}, {"manual", `provider='manual'`}, {"balance", `provider='balance'`},
		{"no account", `account_key=''`}, {"resolved", `resolved_at=now()`}, {"paid at", `paid_at=now()`},
		{"code", `redemption_code_id=91`}, {"unbound", `provider='hosted'`}, {"blank trade", `provider='hosted', trade_no=''`},
	} {
		o := e.topup(t, tc.name)
		e.exec(t, `UPDATE orders SET `+tc.fields+` WHERE id=$1`, o.ID)
		before := e.books(t)
		require.False(t, e.detail(t, o.ID).CanForcePay, tc.name)
		_, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, forceInput(o))
		require.Equal(t, ErrConflict, err, tc.name)
		require.Equal(t, before, e.books(t))
		if tc.name == "unbound" {
			ok, err := e.repo.CloseUnboundOrder(ctx, o.ID)
			require.NoError(t, err)
			require.True(t, ok)
			o.Status = domain.OrderStatusClosed
			require.False(t, e.detail(t, o.ID).CanForcePay)
			_, err = e.svc.ForcePayOrder(ctx, e.actor, o.ID, forceInput(o))
			require.Equal(t, ErrConflict, err)
		}
	}
	e.published(t, 0)
	o := e.topup(t, "bound")
	e.exec(t, `UPDATE orders SET provider='hosted' WHERE id=$1`, o.ID)
	ok, err := e.repo.BindOrderCheckout(ctx, o.ID, domain.Checkout{TradeNo: "T-sub", ExpiresAt: o.ExpiresAt.Add(-time.Minute)})
	require.NoError(t, err)
	require.True(t, ok)
	bound := e.detail(t, o.ID)
	require.True(t, bound.CanForcePay)
	_, err = e.svc.ForcePayOrder(ctx, e.actor, o.ID, forceInput(o))
	require.NoError(t, err)
	paid := e.detail(t, o.ID).Detail.Order
	require.Equal(t, bound.Detail.Order.TradeNo, paid.TradeNo)
	require.Equal(t, bound.Detail.Order.CheckoutExpiresAt, paid.CheckoutExpiresAt)
	in := subPaidInput(&paid)
	already, err := e.svc.CompleteOrder(ctx, in)
	require.NoError(t, err)
	require.True(t, already)
	for _, tc := range []struct {
		change func(*CompleteInput)
		want   error
	}{
		{func(i *CompleteInput) { i.AccountKey = "other" }, domain.ErrAccountMismatch},
		{func(i *CompleteInput) { i.Provider = "other" }, ErrProviderMismatch},
		{func(i *CompleteInput) { i.TradeNo = "bad" }, ErrTradeNoMismatch},
		{func(i *CompleteInput) { i.MoneyMinor++ }, ErrAmountMismatch},
		{func(i *CompleteInput) { i.PaidCurrency = "USD" }, ErrAmountMismatch},
	} {
		wrong := in
		tc.change(&wrong)
		_, err := e.svc.CompleteOrder(ctx, wrong)
		require.ErrorIs(t, err, tc.want)
	}
	require.Equal(t, 1, e.books(t).codes)
	e.published(t, 1)
}

func (e *orderPG) purchase(t *testing.T) (*domain.Subscription, *domain.Order) {
	t.Helper()
	plan := pgSubPlanRow(t, e.repo, "purchase", domain.PeriodKindDays, 30, 10_050_000_003, 20_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	sub := pgSubSeed(t, e.repo, &domain.Subscription{UserID: e.uid, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount, Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -15), PeriodStart: now.AddDate(0, 0, -15),
		PeriodEnd: now.AddDate(0, 0, 15), AnchorDay: now.Day()})
	o := pgSubSeedOrder(t, e.repo, sub.ID, e.uid, 0, 0, plan.Price)
	e.exec(t, `UPDATE orders SET expires_at=now()-interval '1 day' WHERE id=$1`, o.ID)
	return sub, o
}

func TestOrderAdminFirstCycleRejectedPG(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		static       bool
	}{
		{"no cycle index", `UPDATE orders SET cycle_index=NULL WHERE id=$1`, false},
		{"no segment", `UPDATE orders SET segment=NULL WHERE id=$1`, false},
		{"nonzero segment", `UPDATE orders SET segment=1 WHERE id=$1`, false},
		{"renewal", `UPDATE orders SET cycle_index=1 WHERE id=$1`, false},
		{"internal renewal", `UPDATE orders SET provider='balance', cycle_index=1, account_key='' WHERE id=$1`, false},
		{"closed", `UPDATE orders SET status='closed' WHERE id=$1`, false},
		{"orphan", `UPDATE orders SET subscription_id=NULL WHERE id=$1`, false},
		{"wrong user", `UPDATE orders SET user_id=(SELECT id FROM users WHERE role='platform_admin') WHERE id=$1`, true},
		{"not purchase", `UPDATE subscriptions SET source='admin' WHERE id=$1`, true},
		{"canceled timestamp", `UPDATE subscriptions SET canceled_at=now() WHERE id=$1`, true},
		{"future nonpending", `UPDATE subscriptions SET status='active', started_at=now()+interval '1 day' WHERE id=$1`, true},
		{"expired", `UPDATE subscriptions SET status='expired' WHERE id=$1`, true},
		{"elapsed", `UPDATE subscriptions SET period_end=now()-interval '1 day' WHERE id=$1`, true},
		{"rounds to zero", `UPDATE subscriptions SET allowance=1 WHERE id=$1`, true},
		{"already paid", "", true}, {"already issued", "", true}, {"other cycle", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			e := newOrderPG(t)
			sub, o := e.purchase(t)
			switch tc.name {
			case "already paid":
				require.NoError(t, e.repo.MarkOrderPaidNoCode(ctx, o.ID, "paid", nil))
				o = pgSubSeedOrder(t, e.repo, sub.ID, e.uid, 0, 0, o.CreditMilli)
			case "already issued", "other cycle":
				c := &domain.SubscriptionCycle{SubscriptionID: sub.ID, PlanID: sub.PlanID, PeriodKind: sub.PeriodKind,
					PeriodCount: sub.PeriodCount, PeriodStart: sub.PeriodStart, PeriodEnd: sub.PeriodEnd, ProrationBP: 10000}
				if tc.name == "other cycle" {
					c.CycleIndex = 1
				}
				pgSubSeedCycle(t, e.repo, c, 0)
			default:
				id := o.ID
				if strings.HasPrefix(tc.change, "UPDATE subscriptions") {
					id = sub.ID
				}
				e.exec(t, tc.change, id)
			}
			before := e.books(t)
			view := e.detail(t, o.ID)
			require.Equal(t, tc.static, view.CanForcePay)
			beforeSub, err := e.repo.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			_, err = e.svc.ForcePayOrder(ctx, e.actor, o.ID, forceInput(&view.Detail.Order))
			require.Equal(t, ErrConflict, err)
			require.Equal(t, before, e.books(t))
			require.Equal(t, view, e.detail(t, o.ID))
			afterSub, err := e.repo.GetSubscription(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, beforeSub, afterSub)
			e.published(t, 0)
		})
	}
}

func TestOrderAdminFirstCyclePG(t *testing.T) {
	for _, tc := range []struct {
		name               string
		allowance, granted int64
	}{{"latest terms", 9000, 4500}, {"entitlement only", 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			e := newOrderPG(t)
			sub, o := e.purchase(t)
			e.exec(t, `UPDATE subscriptions SET allowance=$2, price=123, concurrency_floor=17 WHERE id=$1`, sub.ID, tc.allowance)
			require.True(t, e.detail(t, o.ID).CanForcePay)
			in := forceInput(o)
			r, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, in)
			require.NoError(t, err)
			require.Equal(t, OrderReceipt{ID: o.ID, OrderNo: o.OutTradeNo, Effect: "subscription_issued"}, r)
			again, err := e.svc.ForcePayOrder(ctx, e.actor, o.ID, in)
			require.NoError(t, err)
			r.Replayed = true
			require.Equal(t, r, again)
			v := e.detail(t, r.ID)
			require.False(t, v.CanForcePay)
			require.Nil(t, v.Detail.Order.RedemptionCodeID)
			require.NotNil(t, v.Detail.Order.ResolvedAt)
			require.Equal(t, &sub.ID, v.Detail.Order.SubscriptionID)
			require.Equal(t, e.actor.UserID, v.Detail.Actions[0].ActorID)
			c, err := e.repo.GetCycle(ctx, sub.ID, 0, 0)
			require.NoError(t, err)
			require.NotNil(t, c)
			require.Equal(t, &o.ID, c.OrderID)
			require.Equal(t, o.CreditMilli, c.ChargedAmount)
			require.EqualValues(t, 123, c.Price)
			require.EqualValues(t, 17, c.ConcurrencyFloor)
			require.Equal(t, tc.allowance, c.Allowance)
			require.Equal(t, 5000, c.ProrationBP)
			require.Equal(t, tc.granted, c.GrantedAmount)
			want := orderBooks{orders: 1, paid: 1, actions: 1, cycles: 1}
			if tc.granted == 0 {
				require.Nil(t, c.GrantTempBalanceID)
			} else {
				want.grants = 1
				require.NotNil(t, c.GrantTempBalanceID)
				var amount int64
				require.NoError(t, e.conn.QueryRow(ctx, `SELECT amount FROM temp_balances WHERE id=$1 AND user_id=$2`, *c.GrantTempBalanceID, e.uid).Scan(&amount))
				require.Equal(t, tc.granted, amount)
			}
			require.Equal(t, want, e.books(t))
			paidAt := v.Detail.Order.PaidAt
			require.NotNil(t, paidAt)
			facts, err := e.repo.SubscriptionReportFacts(ctx, paidAt.Add(-time.Hour), paidAt.Add(time.Hour))
			require.NoError(t, err)
			require.Len(t, facts.CashFlow, 1)
			require.Equal(t, o.CreditMilli, facts.CashFlow[0].Amount)
			e.published(t, 1)
		})
	}
}

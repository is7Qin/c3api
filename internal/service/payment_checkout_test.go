// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// 同一个测试协议名，只有实现 CheckoutCreator 的替身才应触发托管流程。
type hostedProvider struct {
	subTestProvider
	create   func(context.Context, domain.PayRequest) (domain.Checkout, error)
	probe    domain.PayRequest
	probeErr error
}

func (p *hostedProvider) CreateCheckout(ctx context.Context, cfg domain.AccountConfig, in domain.PayRequest) (domain.Checkout, error) {
	if cfg.Provider() != p.Name() {
		return domain.Checkout{}, domain.ErrConfigProviderMismatch
	}
	return p.create(ctx, in)
}

func (p *hostedProvider) ValidateCheckout(_ domain.AccountConfig, in domain.PayRequest) error {
	p.probe = in
	return p.probeErr
}

func (*hostedProvider) BuildPayURL(_ domain.AccountConfig, in domain.PayRequest) (string, error) {
	if in.TradeNo == "" || in.TradeNo == "reject-url" {
		return "", errors.New("private cashier URL")
	}
	return "https://pay.example.com/" + in.TradeNo, nil
}

// 真实写入生效后才丢回执，服务不能把这张单当作未绑定单关掉。
type lostCheckoutAck struct{ Store }

func (s lostCheckoutAck) BindOrderCheckout(ctx context.Context, id int64, c domain.Checkout) (bool, error) {
	if ok, err := s.Store.BindOrderCheckout(ctx, id, c); err != nil || !ok {
		return ok, err
	}
	return false, errors.New("private database error")
}

func TestHostedCheckout(t *testing.T) {
	ctx := context.Background()
	in := CreateOrderInput{PayType: "alipay", AmountUSD: "1"}
	for _, kind := range []string{domain.OrderKindTopup, domain.OrderKindSubscription} {
		t.Run(kind, func(t *testing.T) {
			p := &hostedProvider{subTestProvider: subTestProvider{name: "subpay"}}
			svc, fs := newSubServiceWith(t, p)
			user := seedUser(t, fs, "hosted@example.com", 0, 0)
			creates := 0
			var initial domain.PayRequest
			var local, cutoff time.Time
			p.create = func(ctx context.Context, req domain.PayRequest) (domain.Checkout, error) {
				creates++
				initial = req
				orders, _, err := fs.ListOrders(ctx, inputmodel.OrderQuery{OutTradeNo: req.OutTradeNo})
				require.NoError(t, err)
				require.Len(t, orders, 1)
				o := orders[0]
				require.Nil(t, o.TradeNo)
				link, err := svc.OrderPayURL(ctx, o)
				require.NoError(t, err)
				require.Empty(t, link)
				local, cutoff = o.ExpiresAt, o.ExpiresAt.Add(-20*time.Minute)
				return domain.Checkout{TradeNo: "T-sub", ExpiresAt: cutoff}, nil
			}
			var order *domain.Order
			var link string
			prefix := "Balance_topup_"
			if kind == domain.OrderKindSubscription {
				prefix = "Subscription_"
				plan := fs.seedPlan(domain.SubscriptionPlan{Name: "hosted", PeriodKind: domain.PeriodKindDays,
					PeriodCount: 30, Price: domain.MoneyUnitsPerUSD, Allowance: domain.MoneyUnitsPerUSD, Enabled: true})
				res, err := svc.CheckoutSubscription(ctx, user.ID, SubscriptionCheckoutInput{PlanID: plan.ID, PayType: in.PayType})
				require.NoError(t, err)
				order, link = res.Order, res.PayURL
			} else {
				res, err := svc.CreateOrder(ctx, user.ID, in)
				require.NoError(t, err)
				order, link = res.Order, res.PayURL
			}
			require.Equal(t, "https://pay.example.com/T-sub", link)
			require.Equal(t, domain.PayRequest{
				OutTradeNo: order.OutTradeNo, Subject: prefix + order.OutTradeNo, PayType: in.PayType,
				Currency: "CNY", Money: "7.20", NotifyURL: "https://api.example.com/api/payment/subpay_main/notify",
				ReturnURL: "https://api.example.com/api/payment/subpay_main/return",
			}, initial)
			stored, err := fs.GetOrderByID(ctx, order.ID)
			require.NoError(t, err)
			for _, o := range []*domain.Order{order, stored} {
				require.NotNil(t, o.TradeNo)
				require.Equal(t, "T-sub", *o.TradeNo)
				require.Equal(t, &cutoff, o.CheckoutExpiresAt)
				require.Equal(t, local, o.ExpiresAt)
			}
			stored.Kind = "" // ent 重读丢失 Kind，也不能依赖新的回调基址。
			_, err = fs.SetSetting(ctx, domain.SettingNotifyBaseURL, domain.SettingTypeString, "")
			require.NoError(t, err)
			require.NoError(t, svc.ReloadSettings(ctx))
			require.Empty(t, svc.notifyBaseURL())
			for range 2 {
				reopened, err := svc.OrderPayURL(ctx, stored)
				require.NoError(t, err)
				require.Equal(t, link, reopened)
			}
			probe, err := svc.ProbePaymentAccount(ctx, order.AccountKey)
			require.NoError(t, err)
			require.True(t, probe.OK)
			require.True(t, domain.ValidOutTradeNo(p.probe.OutTradeNo))
			require.Equal(t, "1.00", p.probe.Money)
			p.probeErr = errors.New("private probe input")
			probe, err = svc.ProbePaymentAccount(ctx, order.AccountKey)
			require.NoError(t, err)
			require.False(t, probe.OK)
			require.NotNil(t, probe.Error)
			require.NotContains(t, *probe.Error, "private")
			require.Equal(t, 1, creates)
		})
	}

	for _, failure := range []string{"create", "reject-url", "lost-ack"} {
		t.Run(failure, func(t *testing.T) {
			p := &hostedProvider{subTestProvider: subTestProvider{name: "subpay"}}
			svc, fs := newSubServiceWith(t, p)
			if failure == "lost-ack" {
				svc.store = lostCheckoutAck{svc.store}
			}
			creates := 0
			p.create = func(context.Context, domain.PayRequest) (domain.Checkout, error) {
				creates++
				if failure == "create" {
					return domain.Checkout{}, errors.New("private provider response")
				}
				return domain.Checkout{TradeNo: failure, ExpiresAt: time.Now().Add(time.Minute)}, nil
			}
			res, err := svc.CreateOrder(ctx, 7, in)
			require.Nil(t, res)
			require.ErrorIs(t, err, ErrUnavailable)
			require.EqualError(t, err, "service: unavailable: checkout failed")
			require.Equal(t, 1, creates)
			orders, _, err := fs.ListOrders(ctx, inputmodel.OrderQuery{UserID: 7})
			require.NoError(t, err)
			require.Len(t, orders, 1)
			if failure == "lost-ack" {
				require.Equal(t, domain.OrderStatusPending, orders[0].Status)
				link, err := svc.OrderPayURL(ctx, orders[0])
				require.NoError(t, err)
				require.Equal(t, "https://pay.example.com/lost-ack", link)
			} else {
				require.Equal(t, domain.OrderStatusClosed, orders[0].Status)
				require.Nil(t, orders[0].TradeNo)
			}
		})
	}
}

func TestHostedCompletion(t *testing.T) {
	ctx := context.Background()
	p := &hostedProvider{subTestProvider: subTestProvider{name: "subpay"}}
	svc, fs := newSubServiceWith(t, p)
	u := seedUser(t, fs, "paid@example.com", 0, 0)
	past := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	trade := "T-sub"
	order := domain.Order{
		OutTradeNo: "P20260801000000AAAAAAAAAA", Provider: p.Name(), AccountKey: "subpay_main", UserID: u.ID,
		Status: domain.OrderStatusPending, Currency: "CNY", PayMinor: 720, CreditMilli: domain.MoneyUnitsPerUSD,
		CreatedAt: past.Add(-time.Hour), ExpiresAt: past, TradeNo: &trade, CheckoutExpiresAt: &past,
	}
	o, err := fs.CreateOrder(ctx, &order)
	require.NoError(t, err)
	paid := subPaidInput(o)
	paid.PaidCurrency = "" // 未带币种时取订单快照。
	for _, state := range []string{"pending", "paid"} {
		t.Run(state, func(t *testing.T) {
			for _, tc := range []struct {
				reason string
				change func(*CompleteInput)
			}{
				{"account", func(in *CompleteInput) { in.AccountKey = "other"; in.TradeNo = "other" }},
				{"provider", func(in *CompleteInput) { in.Provider = "other"; in.TradeNo = "other" }},
				{"trade_no", func(in *CompleteInput) { in.TradeNo = "other" }},
				{"amount", func(in *CompleteInput) { in.MoneyMinor++ }},
				{"amount", func(in *CompleteInput) { in.PaidCurrency = "USD" }},
			} {
				bad := paid
				tc.change(&bad)
				already, err := svc.CompleteOrder(ctx, bad)
				require.Equal(t, tc.reason, OrderFailReason(err))
				require.False(t, already)
			}
		})
		already, err := svc.CompleteOrder(ctx, paid)
		require.NoError(t, err)
		require.Equal(t, state == "paid", already)
	}
	order.OutTradeNo, order.TradeNo, order.CheckoutExpiresAt = "P20260801000000BBBBBBBBBB", nil, nil
	unbound, err := fs.CreateOrder(ctx, &order)
	require.NoError(t, err)
	_, err = svc.CompleteOrder(ctx, subPaidInput(unbound))
	require.ErrorIs(t, err, ErrCheckoutUnbound)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Empty(t, OrderFailReason(err))
	closed, err := fs.CloseOrder(ctx, unbound.ID, nil)
	require.NoError(t, err)
	require.NotNil(t, closed)
	require.Equal(t, domain.OrderStatusClosed, closed.Status)
	_, err = svc.CompleteOrder(ctx, subPaidInput(unbound))
	require.ErrorIs(t, err, ErrOrderClosed)
	got, err := fs.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.EqualValues(t, domain.MoneyUnitsPerUSD, got.Balance)
	require.Len(t, fs.balanceLogs, 1)

	// 本地签名协议的 paid 重放仍只需匹配账户和协议。
	localSvc, localFS := newSubService(t)
	localUser := seedUser(t, localFS, "local@example.com", 0, 0)
	local, err := localSvc.CreateOrder(ctx, localUser.ID, CreateOrderInput{PayType: "alipay", AmountUSD: "1"})
	require.NoError(t, err)
	in := subPaidInput(local.Order)
	_, err = localSvc.CompleteOrder(ctx, in)
	require.NoError(t, err)
	in.TradeNo, in.MoneyMinor = "other", 1
	already, err := localSvc.CompleteOrder(ctx, in)
	require.NoError(t, err)
	require.True(t, already)
}

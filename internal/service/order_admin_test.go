// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

const orderTestPassword = " synthetic-order "

func creditInput(uid int64) ManualOrderInput {
	return ManualOrderInput{Mode: "credit", UserID: uid, AmountUSD: "10.05", ReceiptRef: "bank:tx-123",
		Confirmation: OrderConfirmation{Password: orderTestPassword, Reason: " 线下核账 "}}
}

func forceInput(o *domain.Order) ForcePayInput {
	return ForcePayInput{OrderNo: o.OutTradeNo, ExpectedStatus: o.Status, ReceiptRef: "bank:tx-123",
		Confirmation: OrderConfirmation{Password: orderTestPassword, Reason: " 线下核账 "}}
}

func TestOrderAdminUnknownKind(t *testing.T) {
	s, fs, inv := newPaymentSvc()
	reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{subTestProvider{name: domain.ProviderEpayV2}})
	require.NoError(t, err)
	s.paymentRegistry = reg
	u := seedUser(t, fs, "unknown@example.test", 0, 0)
	o := seedPendingOrder(t, fs, u.ID)
	fs.orders[o.ID].Kind = "unknown"
	_, err = s.CompleteOrder(t.Context(), paidInput(o.OutTradeNo))
	require.ErrorIs(t, err, domain.ErrInternal)
	require.Empty(t, fs.codes)
	require.Zero(t, inv.total())
	view, err := s.GetAdminOrder(t.Context(), o.ID)
	require.NoError(t, err)
	require.False(t, view.CanForcePay)
}

func TestOrderAdminRejected(t *testing.T) {
	spy := &orderAuthSpy{fakeStore: newFakeStore(), blocked: true}
	s := New(Deps{Store: spy, EmailCodeStore: testEmailCodes, OrderConfirmations: spy})
	ctx, actor := t.Context(), domain.FundsActor{UserID: 17}
	bad := func(in ManualOrderInput) {
		t.Helper()
		got, err := s.CreateManualOrder(ctx, actor, in)
		require.Equal(t, ErrInvalidInput, err)
		require.Zero(t, got)
	}
	for _, ref := range []string{"", "a", ":1", "a:", "a:1:2", "a:-1", "a:1 2", "a:1=", "a:ı", "ſ:x", "-a:x", strings.Repeat("a", 17) + ":x", "a:" + strings.Repeat("1", 81)} {
		in := creditInput(2)
		in.ReceiptRef = ref
		bad(in)
	}
	for _, reason := range []string{"  ", "a\tb", "a\x00b", "a\u0085b", "a\xff", strings.Repeat("界", 257)} {
		in := creditInput(2)
		in.Confirmation.Reason = reason
		bad(in)
	}
	for _, amount := range []string{"", "0", "-1", "10.001", "1e3", "10000000", "not-a-price"} {
		in := creditInput(2)
		in.AmountUSD = amount
		bad(in)
	}
	for _, tc := range []struct {
		mode string
		uid  int64
		log  *int64
	}{
		{"credit", 0, nil}, {"credit", -1, nil}, {"unknown", 2, nil}, {"credit", 2, new(int64(5))},
		{"link_adjustment", 2, nil}, {"link_adjustment", 2, new(int64(0))}, {"link_adjustment", 2, new(int64(-5))},
	} {
		in := creditInput(tc.uid)
		in.Mode, in.BalanceLogID = tc.mode, tc.log
		bad(in)
	}
	force := forceInput(&domain.Order{OutTradeNo: "P123", Status: domain.OrderStatusPending})
	for _, tc := range []struct {
		id          int64
		no          string
		status      domain.OrderStatus
		ref, reason string
	}{
		{0, "P123", "pending", "a:1", "x"}, {1, " ", "pending", "a:1", "x"}, {1, "P123", "paid", "a:1", "x"},
		{1, "P123", "pending", "bad", "x"}, {1, "P123", "closed", "a:1", "x\ny"},
	} {
		in := force
		in.OrderNo, in.ExpectedStatus, in.ReceiptRef, in.Confirmation.Reason = tc.no, tc.status, tc.ref, tc.reason
		_, err := s.ForcePayOrder(ctx, actor, tc.id, in)
		require.Equal(t, ErrInvalidInput, err)
	}
	_, err := s.GetAdminOrder(ctx, -1)
	require.Equal(t, ErrInvalidInput, err)
	require.Empty(t, spy.limited, "bad shape must not consume password budget")
	valid := creditInput(2)
	valid.ReceiptRef = " 1_" + strings.Repeat("b", 14) + ":a._/-" + strings.Repeat("2", 75) + " "
	valid.Confirmation.Reason = " " + strings.Repeat("界", 256) + " "
	_, err = s.CreateManualOrder(ctx, actor, valid)
	require.Equal(t, ErrTooManyRequests, err)
	_, err = s.ForcePayOrder(ctx, actor, 1, force)
	require.Equal(t, ErrTooManyRequests, err)
	require.Equal(t, []int64{17, 17}, spy.limited)
	require.Empty(t, spy.read)
}

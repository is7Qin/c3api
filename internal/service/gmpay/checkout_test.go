// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gmpay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestCreateCheckout(t *testing.T) {
	const callback = "https://gateway.example.com/api/payment/merchant"
	in := domain.PayRequest{
		PayType: "gmpay", Currency: "CNY", OutTradeNo: orderNo, Subject: "Subscription_" + orderNo, Money: "7.20",
		NotifyURL: callback + "/notify", ReturnURL: callback + "/return",
	}
	const canonical = "amount=7.20&callback_version=2&currency=CNY&name=Subscription_" + orderNo + "&notify_url=" + callback + "/notify&order_id=" + orderNo + "&pid=1000&redirect_url=" + callback + "/return?order=" + orderNo
	want := url.Values{
		"pid": {"1000"}, "order_id": {orderNo}, "currency": {"CNY"}, "amount": {"7.20"}, "name": {"Subscription_" + orderNo},
		"notify_url": {callback + "/notify"}, "redirect_url": {callback + "/return?order=" + orderNo},
		"callback_version": {"2"}, "signature": {fixtureMAC("test-secret", canonical)},
	}
	type reply struct {
		code int
		body string
	}
	replies := make(chan reply, 1)
	var calls atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/payments/gmpay/v1/order/create-transaction" ||
			r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil || r.PostForm.Encode() != want.Encode() {
			t.Error("unexpected checkout method, endpoint, fields or signature")
		}
		select {
		case resp := <-replies:
			if resp.code == http.StatusTemporaryRedirect {
				w.Header().Set("Location", "/unexpected")
			}
			w.WriteHeader(resp.code)
			_, _ = w.Write([]byte(resp.body))
		default:
			t.Error("unexpected remote request")
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	hc := srv.Client()
	hc.Timeout = 45 * time.Second
	p := New(hc)
	cfg := testConfig(t, p, srv.URL+"/")
	require.NoError(t, p.ValidateCheckout(cfg, in))
	for _, mutate := range []func(*domain.PayRequest){
		func(r *domain.PayRequest) { r.PayType = "other" }, func(r *domain.PayRequest) { r.Currency = "" },
		func(r *domain.PayRequest) { r.OutTradeNo = "../private-value" }, func(r *domain.PayRequest) { r.Subject = "bad&name" },
		func(r *domain.PayRequest) { r.NotifyURL = "" }, func(r *domain.PayRequest) { r.ReturnURL = "" },
		func(r *domain.PayRequest) { r.Money = "0.01" }, func(r *domain.PayRequest) { r.Money = "1.2" },
		func(r *domain.PayRequest) { r.Money = "1.000" }, func(r *domain.PayRequest) { r.Money = "private-value" },
		func(r *domain.PayRequest) { r.TradeNo = "already-bound" },
	} {
		bad := in
		mutate(&bad)
		err := p.ValidateCheckout(cfg, bad)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-value")
		_, err = p.CreateCheckout(t.Context(), cfg, bad)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-value")
	}
	for _, id := range []string{"", "..", "../x", "x?a=1", "x#frag", "x%2fy", strings.Repeat("a", 65)} {
		link, err := p.BuildPayURL(cfg, domain.PayRequest{TradeNo: id})
		require.Error(t, err)
		require.Empty(t, link)
	}
	require.Zero(t, calls.Load())

	link := srv.URL + "/pay/checkout-counter/parent_-01"
	good := `{"status_code":200,"message":"success","data":{"order_id":"` + orderNo + `","trade_id":"parent_-01","amount":7.2,"currency":"CNY","status":4,"actual_amount":1e-8,"expiration_time":4102444800,"payment_url":"` + link + `"}}`
	atLimit := good + strings.Repeat(" ", (64<<10)-len(good))
	for i, body := range []string{atLimit, strings.Replace(good, `"status":4`, `"status":1`, 1)} {
		replies <- reply{200, body}
		checkout, err := p.CreateCheckout(t.Context(), cfg, in)
		require.NoError(t, err)
		require.Equal(t, "parent_-01", checkout.TradeNo)
		require.Equal(t, int64(4102444800), checkout.ExpiresAt.Unix())
		for range 2 {
			got, err := p.BuildPayURL(cfg, domain.PayRequest{TradeNo: checkout.TradeNo})
			require.NoError(t, err)
			require.Equal(t, link, got)
		}
		require.Equal(t, int64(i+1), calls.Load())
	}

	bad := func(code int, body string) {
		t.Helper()
		before := calls.Load()
		replies <- reply{code, body}
		checkout, err := p.CreateCheckout(t.Context(), cfg, in)
		require.Error(t, err)
		require.Zero(t, checkout)
		require.Equal(t, before+1, calls.Load())
		for _, private := range []string{srv.URL, "private-value", "test-secret", "old-secret", want.Get("signature"), "parent_-01", "7.200"} {
			require.NotContains(t, err.Error(), private)
		}
	}
	bad(201, good)
	bad(307, good)
	bad(500, "private-value")
	bad(200, `{"status_code":200,"data":null}`)
	bad(200, good+`{}`)
	bad(200, atLimit+" ")
	for _, change := range [][2]string{
		{`"status_code":200`, `"status_code":500`}, {`"status_code":200`, `"status_code":500,"status_code":200`},
		{orderNo, "other"}, {"CNY", "USD"}, {"7.2", "7.21"}, {"7.2", "7.200"}, {"7.2", "72e-1"}, {"7.2", `"7.2"`},
		{`"status":4`, `"status":2`}, {`"status":4`, `"status":3`}, {`"status":4`, `"status":5`}, {`"status":4`, `"status":6`},
		{"4102444800", "1"}, {"4102444800", "null"}, {"parent_-01", "../bad"}, {"parent_-01", ""},
		{link, link + "?private-value"}, {link, srv.URL + "/pay/checkout-counter/other"}, {link, "https://other.example.com/pay/checkout-counter/parent_-01"},
	} {
		bad(200, strings.ReplaceAll(good, change[0], change[1]))
	}
	require.Nil(t, hc.CheckRedirect)
	require.Equal(t, 45*time.Second, hc.Timeout)

	expired, stop := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer stop()
	never := New(&http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		t.Error("expired request reached the transport")
		return nil, errors.New("private-value")
	})})
	_, err := never.CreateCheckout(expired, cfg, in)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// A transport may still deliver a buffered reply after caller cancellation.
	abandoned, abandon := context.WithCancel(t.Context())
	defer abandon()
	buffered := New(&http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		abandon()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(good))}, nil
	})})
	checkout, err := buffered.CreateCheckout(abandoned, cfg, in)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, checkout)

	// Inspect the outbound context at the transport boundary; a server sees a different context.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, cancelRequest := range []bool{false, true} {
		var seen bool
		provider := New(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			seen = true
			deadline, ok := r.Context().Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
			if cancelRequest {
				cancel()
				require.ErrorIs(t, r.Context().Err(), context.Canceled)
			}
			return nil, errors.New("private-value")
		})})
		_, err := provider.CreateCheckout(ctx, cfg, in)
		require.True(t, seen)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-value")
		require.NotContains(t, err.Error(), srv.URL)
		if cancelRequest {
			require.ErrorIs(t, err, context.Canceled)
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (fn transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	paymentapi "github.com/is7qin/c3api/internal/handler/payment"
	paymentadminapi "github.com/is7qin/c3api/internal/handler/paymentadmin"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/paymentregistry"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/server"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	gmAccount   = "/api/admin/payment/accounts/chain"
	gmNotify    = "/api/payment/chain/notify"
	gmReturn    = "/api/payment/chain/return?order="
	gmTopup     = "/api/user/orders"
	gmSubscribe = "/api/user/subscriptions/checkout"
	gmKey       = "fixture-current"
	gmNext      = "fixture-next"
)

// Only the merchant is a stand-in. Each isolated database gets exactly one checkout.
type gmPaymentPG struct {
	repos             *repository.Repository
	pool              *pgxpool.Pool
	svc               *service.Service
	do                func(method, path, body string) *httptest.ResponseRecorder
	doAs              func(method, path, body, token string) *httptest.ResponseRecorder
	admin, user       *domain.User
	adminJWT, userJWT string
	iss               *auth.Issuer
	auth              orderHTTPSnapshot
	budget            orderHTTPBudget
	origin, planBody  string
	cutoff            time.Time
	creates           atomic.Int32
	started           chan string
	release           chan struct{}
}

func gmMAC(key, canonical string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// Callback v2 has no fiat currency by default; amount is fiat, not actual_amount.
func gmProof(t *testing.T, key, no string, change map[string]any) string {
	t.Helper()
	fields := map[string]any{"pid": "1000", "order_id": no, "trade_id": "trade_" + no, "status": 2, "amount": 36,
		"token": "USDT", "network": "tron", "actual_amount": 5.123456, "address": "not-for-audit", "extension": "signed"}
	maps.Copy(fields, change)
	var pairs []string
	for name, value := range fields {
		pairs = append(pairs, fmt.Sprint(name, "=", value))
	}
	slices.Sort(pairs)
	fields["signature"] = gmMAC(key, strings.Join(pairs, "&"))
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	return string(body)
}

func newGMPayPG(t *testing.T, subscription bool) *gmPaymentPG {
	t.Helper()
	ctx := t.Context()
	repos, pool := probePGBase(t)
	g := &gmPaymentPG{repos: repos, pool: pool, started: make(chan string, 1), release: make(chan struct{}),
		cutoff: time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)}
	prefix := "Balance_topup_"
	if subscription {
		prefix = "Subscription_"
	}
	merchant := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.creates.Add(1) != 1 || r.Method != http.MethodPost || r.URL.RequestURI() != "/payments/gmpay/v1/order/create-transaction" || r.ParseForm() != nil {
			t.Error("unexpected merchant request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f := r.PostForm
		no := f.Get("order_id")
		const base = "https://api.example.com"
		canonical := "amount=36.00&callback_version=2&currency=CNY&name=" + prefix + no + "&notify_url=" + base + gmNotify + "&order_id=" + no + "&pid=1000&redirect_url=" + base + gmReturn + no
		if len(f) != 9 || f.Get("name") != prefix+no || f.Get("notify_url") != base+gmNotify || f.Get("redirect_url") != base+gmReturn+no || f.Get("signature") != gmMAC(gmKey, canonical) {
			t.Error("checkout does not match the signed order snapshot")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		g.started <- no
		select {
		case <-g.release:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		fmt.Fprintf(w, `{"status_code":200,"data":{"order_id":%q,"trade_id":"trade_%s","amount":36,"currency":"CNY","status":4,"expiration_time":%d,"payment_url":"https://%s/pay/checkout-counter/trade_%s"}}`, no, no, g.cutoff.Unix(), r.Host, no)
	}))
	t.Cleanup(merchant.Close)
	g.origin = merchant.URL
	reg, err := paymentregistry.Registry(merchant.Client())
	require.NoError(t, err)
	for key, value := range map[string]string{
		domain.SettingPaymentEnabled: "true", domain.SettingSubscriptionEnabled: "true",
		domain.SettingNotifyBaseURL: "https://api.example.com", domain.SettingOrderTTLMinutes: "30",
	} {
		_, err := repos.SetSetting(ctx, key, domain.DefaultSetting(key).Type, value)
		require.NoError(t, err)
	}
	snap := settingssnap.New(repos, nil)
	require.NoError(t, snap.Load(ctx))
	g.svc = service.New(service.Deps{Store: repos, SettingsSnapshot: snap, PaymentRegistry: reg, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes, OrderConfirmations: &g.budget})
	if subscription {
		plan, err := g.svc.CreateSubscriptionPlan(ctx, subServicePlanInput("basic", 5, 5, true))
		require.NoError(t, err)
		g.planBody = fmt.Sprintf(`{"plan_id":%d,"pay_type":"gmpay"}`, plan.ID)
	}
	g.iss = auth.NewIssuer("test-secret")
	g.auth.users = make(map[int64]domain.UserSnapshot)
	g.admin, g.adminJWT = g.login(t, "admin@example.test", domain.RolePlatformAdmin, orderOperatorPassword)
	g.user, g.userJWT = g.login(t, "user@example.test", domain.RoleUser, orderCustomerPassword)
	g.auth.metas = map[string]domain.ManagementKeyMeta{orderOperatorKey: {UserID: g.admin.ID, Status: domain.ManagementKeyStatusActive}}
	srv := server.NewServer(server.Options{
		JWTIssuer: g.iss, Auth: g.auth, AdminHandler: New(g.svc).Router(),
		PaymentAdminHandler: paymentadminapi.New(g.svc, nil).Router(), PaymentHandler: paymentapi.Router(g.svc, nil),
		UserHandler: userapi.Router(g.svc, g.iss, g.auth, nil, nil, userapi.Features{}),
	}).Handler()
	g.doAs = func(method, path, body, token string) *httptest.ResponseRecorder {
		return (&paymentHarness{}).do(srv, method, path, body, token)
	}
	g.do = func(method, path, body string) *httptest.ResponseRecorder {
		var token string
		if strings.HasPrefix(path, "/api/user/") {
			token = g.userJWT
		} else if strings.HasPrefix(path, "/api/admin/") {
			token = g.adminJWT
		}
		return g.doAs(method, path, body, token)
	}
	created := g.do("POST", "/api/admin/payment/accounts", fmt.Sprintf(`{"key":"chain","provider":"gmpay","config":{"base_url":"%s/","pid":"1000","secret_key":%q}}`, g.origin, gmKey))
	require.Equal(t, http.StatusCreated, created.Code)
	var account paymentadminapi.PaymentAccount
	decodeInto(t, created, &account)
	require.Equal(t, g.origin+"#1000", account.MerchantRef)
	require.Equal(t, int64(1), account.ConfigRevision)
	require.True(t, account.Config["secret_key"] == "***")
	require.NotContains(t, account.Config, "previous_secret_key")
	require.Equal(t, 200, g.do("PUT", gmAccount+"/channels/gmpay", `{"enabled":true,"currency":"CNY","rate_micro":7200000,"min_usd":1,"max_usd":100}`).Code)
	probe := g.do("POST", gmAccount+"/test", "")
	require.Equal(t, 200, probe.Code)
	var check paymentadminapi.PaymentAccountTestResponse
	decodeInto(t, probe, &check)
	require.True(t, check.Ok)
	require.Zero(t, g.creates.Load(), "the admin test must stay offline")
	return g
}

func (g *gmPaymentPG) order(t *testing.T) *domain.Order {
	t.Helper()
	rows, _, err := g.repos.ListOrders(t.Context(), repository.OrderQuery{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}

func (g *gmPaymentPG) wallet(t *testing.T, id int64, deadline time.Time, link string) {
	t.Helper()
	list := g.do("GET", gmTopup, "")
	detail := g.do("GET", fmt.Sprintf("%s/%d", gmTopup, id), "")
	require.Equal(t, 200, list.Code)
	require.Equal(t, 200, detail.Code)
	var orders userapi.UserOrderListResponse
	var order userapi.UserOrder
	decodeInto(t, list, &orders)
	decodeInto(t, detail, &order)
	require.Len(t, orders.Rows, 1)
	for _, row := range []userapi.UserOrder{orders.Rows[0], order} {
		require.Equal(t, id, row.Id)
		require.True(t, deadline.Equal(row.ExpiresAt))
		if link == "" {
			require.Nil(t, row.PayUrl)
		} else {
			require.True(t, row.PayUrl != nil && *row.PayUrl == link, "wallet must reconstruct the original cashier link")
		}
	}
	if link == "" {
		require.Contains(t, list.Body.String(), `"pay_url":null`)
		require.Contains(t, detail.Body.String(), `"pay_url":null`)
	}
}

func (g *gmPaymentPG) notify(t *testing.T, proof string, code int, ack string) {
	t.Helper()
	rec := g.do("POST", gmNotify, proof)
	require.Equal(t, code, rec.Code)
	require.Equal(t, ack, rec.Body.String())
}

// Stop at the real merchant boundary: the local transaction must have committed,
// but no payment link or credit may escape until the order is bound.
func (g *gmPaymentPG) checkout(t *testing.T) (*domain.Order, int64) {
	t.Helper()
	path, body := gmTopup, `{"amount_usd":"5.00","pay_type":"gmpay"}`
	if g.planBody != "" {
		path, body = gmSubscribe, g.planBody
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- g.do("POST", path, body) }()
	var no string
	select {
	case no = <-g.started:
	case rec := <-done:
		t.Fatalf("checkout ended before merchant call: HTTP %d", rec.Code)
	case <-time.After(10 * time.Second):
		t.Fatal("merchant never received checkout")
	}
	o := g.order(t)
	require.Equal(t, no, o.OutTradeNo)
	require.Equal(t, domain.OrderStatusPending, o.Status)
	require.Nil(t, o.TradeNo)
	require.Nil(t, o.CheckoutExpiresAt)
	g.wallet(t, o.ID, o.ExpiresAt, "")
	for _, status := range []int{2, 5, 6} {
		g.notify(t, gmProof(t, gmKey, no, map[string]any{"status": status}), 503, "fail")
	}
	pending := g.order(t)
	require.Equal(t, domain.OrderStatusPending, pending.Status)
	require.Nil(t, pending.LastNotifyAt)
	require.Nil(t, pending.FailReason)
	require.Nil(t, pending.TradeNo)
	require.Zero(t, pending.FailCount)
	close(g.release)
	rec := <-done
	require.Equal(t, 200, rec.Code)
	var created userapi.PostUserSubscriptionCheckoutResponse
	decodeInto(t, rec, &created)
	require.Equal(t, no, created.OrderNo)
	require.Equal(t, "chain", created.Account)
	require.Equal(t, "36.00", created.PayAmount)
	require.Equal(t, g.planBody != "", created.SubscriptionId > 0)
	require.True(t, g.cutoff.Equal(created.ExpiresAt))
	link := g.origin + "/pay/checkout-counter/trade_" + no
	require.True(t, created.PayUrl == link)
	bound := g.order(t)
	require.NotNil(t, bound.TradeNo)
	require.Equal(t, "trade_"+no, *bound.TradeNo)
	require.NotNil(t, bound.CheckoutExpiresAt)
	require.True(t, g.cutoff.Equal(*bound.CheckoutExpiresAt))
	require.True(t, o.ExpiresAt.Equal(bound.ExpiresAt) && o.ExpiresAt.After(g.cutoff))
	admin := g.do("GET", fmt.Sprintf("/api/admin/orders/%d", o.ID), "")
	require.Equal(t, 200, admin.Code)
	var detail OrderDetail
	decodeInto(t, admin, &detail)
	require.True(t, o.ExpiresAt.Equal(detail.ExpiresAt))
	g.wallet(t, o.ID, g.cutoff, link)
	redirect := g.do("GET", gmReturn+no, "")
	require.Equal(t, 302, redirect.Code)
	require.Equal(t, "/user/wallet?order="+no, redirect.Header().Get("Location"))
	require.Equal(t, domain.OrderStatusPending, g.order(t).Status)
	createsPerOrder := int(g.creates.Load())
	require.Equal(t, 1, createsPerOrder)
	return bound, created.SubscriptionId
}

func (g *gmPaymentPG) fulfilledOnce(t *testing.T, subID int64) {
	t.Helper()
	ctx := t.Context()
	o := g.order(t)
	require.Equal(t, domain.OrderStatusPaid, o.Status)
	user, err := g.repos.GetUser(ctx, o.UserID)
	require.NoError(t, err)
	uses, _, err := g.repos.ListUsesByUser(ctx, o.UserID, repository.ListQuery{})
	require.NoError(t, err)
	fulfillments := len(uses)
	if subID == 0 {
		require.Equal(t, 5*domain.MoneyUnitsPerUSD, user.Balance)
		require.NotNil(t, o.RedemptionCodeID)
	} else {
		require.Zero(t, user.Balance)
		require.Empty(t, uses)
		sub, err := g.repos.GetSubscription(ctx, subID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusActive, sub.Status)
		cycles, err := g.repos.ListCycles(ctx, subID)
		require.NoError(t, err)
		fulfillments = len(cycles)
	}
	require.Equal(t, 1, fulfillments)
	require.NotNil(t, o.RawNotify)
	var audit map[string]string
	require.NoError(t, json.Unmarshal([]byte(*o.RawNotify), &audit))
	require.Equal(t, map[string]string{
		"amount": "36", "pid": "1000", "order_id": o.OutTradeNo, "trade_id": "trade_" + o.OutTradeNo,
		"status": "2", "network": "tron", "token": "USDT",
	}, audit)
	require.NotNil(t, o.CheckoutExpiresAt)
	g.wallet(t, o.ID, *o.CheckoutExpiresAt, "")
	require.Equal(t, int32(1), g.creates.Load())
}

func TestGMPayCheckoutPG(t *testing.T) {
	for _, kind := range []string{"topup", "subscription"} {
		t.Run(kind, func(t *testing.T) {
			g := newGMPayPG(t, kind == "subscription")
			o, subID := g.checkout(t)
			no := o.OutTradeNo
			proof := gmProof(t, gmKey, no, nil)
			require.Equal(t, "fail", g.do("GET", gmNotify, "").Body.String())
			require.Equal(t, "fail", g.do("POST", gmNotify+"?pid=1000", proof).Body.String())
			g.notify(t, strings.Replace(proof, "signed", "altered", 1), 200, "fail")
			g.notify(t, gmProof(t, gmKey, no, map[string]any{"pid": "2000"}), 200, "fail")
			g.notify(t, proof+strings.Repeat(" ", 16<<10), 200, "fail")
			before := g.order(t)
			require.Nil(t, before.LastNotifyAt)
			require.Nil(t, before.FailReason)
			require.Zero(t, before.FailCount)
			// Wrong binding takes precedence over a signed non-paid status.
			g.notify(t, gmProof(t, gmKey, no, map[string]any{"trade_id": "other", "status": 6}), 200, "fail")
			mismatches := []map[string]any{{"trade_id": "other"}, {"amount": 37}, {"currency": "USD"}}
			for _, bad := range mismatches {
				g.notify(t, gmProof(t, gmKey, no, bad), 200, "fail")
			}
			g.notify(t, gmProof(t, gmKey, no, map[string]any{"status": 5}), 200, "fail")
			failed := g.order(t)
			require.Equal(t, domain.OrderStatusPending, failed.Status)
			require.Equal(t, o.TradeNo, failed.TradeNo)
			require.Nil(t, failed.RedemptionCodeID)
			require.Equal(t, 5, failed.FailCount)
			require.NotNil(t, failed.FailReason)
			require.Equal(t, "trade_no", *failed.FailReason) // first failure sticks

			update := func(rev int, origin, pid, current, previous string) *httptest.ResponseRecorder {
				return g.do("PUT", gmAccount, fmt.Sprintf(`{"expected_config_revision":%d,"config":{"base_url":%q,"pid":%q,"secret_key":%q,"previous_secret_key":%q}}`, rev, origin, pid, current, previous))
			}
			require.Equal(t, 400, update(1, "https://other.example.com", "1000", "***", "").Code)
			require.Equal(t, 400, update(1, g.origin, "1001", "***", "").Code)
			require.Equal(t, 200, update(1, g.origin, "1000", gmNext, gmKey).Code)
			require.Equal(t, 409, update(1, g.origin, "1000", "***", "").Code)
			require.Equal(t, 200, update(2, g.origin, "1000", "***", "***").Code)
			var accounts []paymentadminapi.PaymentAccount
			decodeInto(t, g.do("GET", "/api/admin/payment/accounts", ""), &accounts)
			require.Len(t, accounts, 1)
			require.Equal(t, int64(3), accounts[0].ConfigRevision)
			require.True(t, accounts[0].Config["secret_key"] == "***" && accounts[0].Config["previous_secret_key"] == "***")
			const methods = "/api/user/payment/methods"
			var available []userapi.PaymentMethod
			decodeInto(t, g.do("GET", methods, ""), &available)
			require.Len(t, available, 1)
			require.Equal(t, "gmpay", available[0].PayType)
			require.Equal(t, 200, g.do("DELETE", gmAccount, "").Code)
			disabled := g.do("GET", methods, "")
			require.Equal(t, 200, disabled.Code)
			require.JSONEq(t, `[]`, disabled.Body.String())
			// Retries with the old key may race on the same pending order during rotation.
			duplicate := make(chan *httptest.ResponseRecorder, 1)
			go func() { duplicate <- g.do("POST", gmNotify, proof) }()
			for _, rec := range []*httptest.ResponseRecorder{g.do("POST", gmNotify, proof), <-duplicate} {
				require.Equal(t, 200, rec.Code)
				require.Equal(t, "success", rec.Body.String())
			}
			g.notify(t, gmProof(t, gmNext, no, nil), 200, "success")
			for _, bad := range mismatches {
				g.notify(t, gmProof(t, gmNext, no, bad), 200, "fail")
			}
			require.Equal(t, 200, update(3, g.origin, "1000", "***", "").Code)
			var cleared []paymentadminapi.PaymentAccount
			decodeInto(t, g.do("GET", "/api/admin/payment/accounts", ""), &cleared)
			require.Len(t, cleared, 1)
			require.True(t, cleared[0].Config["secret_key"] == "***")
			previous, present := cleared[0].Config["previous_secret_key"]
			require.True(t, !present || previous == "", "a cleared key must not appear configured")
			g.notify(t, proof, 200, "fail")
			g.notify(t, gmProof(t, gmNext, no, nil), 200, "success")
			require.Equal(t, failed.FailCount, g.order(t).FailCount, "paid replays must not change the audit")
			g.fulfilledOnce(t, subID)
		})
	}
	t.Run("force close", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o, _ := g.checkout(t)
		path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
		require.Equal(t, 409, g.do("POST", path+"/sync", "").Code)
		require.Equal(t, 409, g.do("POST", path+"/close", "").Code)
		checkOrderReply(t, g.do("POST", path+"/close", verifiedClose), 200)
		logPath := filepath.Join(t.TempDir(), "closed.log")
		log, err := logx.New("error", logPath)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, log.Close()) })
		callbacks := paymentapi.Router(g.svc, log)
		for _, status := range []int{5, 6, 2} {
			proof := gmProof(t, gmKey, o.OutTradeNo, map[string]any{"status": status})
			rec := (&paymentHarness{}).do(callbacks, "POST", gmNotify, proof, "")
			require.Equal(t, 200, rec.Code)
			require.Equal(t, "fail", rec.Body.String())
			require.NoError(t, log.Sync())
			raw, err := os.ReadFile(logPath)
			require.NoError(t, err)
			require.Equal(t, status == 2, strings.Contains(string(raw), "paid notify for closed order"), "status %d", status)
		}
		closed := g.order(t)
		require.Equal(t, domain.OrderStatusClosed, closed.Status)
		require.Nil(t, closed.RedemptionCodeID)
		require.Equal(t, 3, closed.FailCount)
		require.NotNil(t, closed.FailReason)
		require.Equal(t, "forced", *closed.FailReason) // callbacks preserve the first cause
		require.Equal(t, int32(1), g.creates.Load())
	})
}

func TestGMPayConfirmationWindowPG(t *testing.T) {
	for _, phase := range []string{"confirming", "expired"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			g := newGMPayPG(t, true)
			o, subID := g.checkout(t)
			var cutoff time.Time
			err := g.pool.QueryRow(ctx, `UPDATE orders SET checkout_expires_at=now()-interval '10 minutes' WHERE id=$1 RETURNING checkout_expires_at`, o.ID).Scan(&cutoff)
			require.NoError(t, err)
			g.wallet(t, o.ID, cutoff, "")
			abandoned, err := g.repos.ListSweepAbandonedUserIDs(ctx, time.Now(), 10)
			require.NoError(t, err)
			require.Empty(t, abandoned)
			require.Equal(t, 409, g.do("POST", gmSubscribe, g.planBody).Code)
			require.Equal(t, domain.OrderStatusPending, g.order(t).Status)
			proof := gmProof(t, gmKey, o.OutTradeNo, nil)
			if phase == "confirming" {
				for range 2 {
					g.notify(t, proof, 200, "success")
				}
				g.fulfilledOnce(t, subID)
				return
			}
			_, err = g.pool.Exec(ctx, `UPDATE orders SET expires_at=now()-interval '1 minute' WHERE id=$1`, o.ID)
			require.NoError(t, err)
			sweep, err := service.NewSubscriptionSweepWorker(g.svc, g.repos, nil).SweepOnce(ctx, time.Now())
			require.NoError(t, err)
			require.Zero(t, sweep.Failures)
			require.Equal(t, int64(1), sweep.Abandoned)
			g.notify(t, gmProof(t, gmKey, o.OutTradeNo, map[string]any{"status": 5}), 200, "fail")
			g.notify(t, proof, 200, "fail")
			closed := g.order(t)
			require.Equal(t, domain.OrderStatusClosed, closed.Status)
			require.Equal(t, 2, closed.FailCount)
			require.NotNil(t, closed.FailReason)
			require.Equal(t, "closed", *closed.FailReason)
			sub, err := g.repos.GetSubscription(ctx, subID)
			require.NoError(t, err)
			require.Equal(t, domain.SubscriptionStatusCanceled, sub.Status)
			cycles, err := g.repos.ListCycles(ctx, subID)
			require.NoError(t, err)
			require.Empty(t, cycles)
			require.Equal(t, int32(1), g.creates.Load())
		})
	}
}

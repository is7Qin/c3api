// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	orderOperatorPassword = " synthetic-order "
	orderCustomerPassword = "synthetic-customer"
	orderOperatorKey      = "mk-fixture-order"
	manualPath            = "/api/admin/orders/manual"
	verifiedClose         = `{"force":true,"reason":" checked ","password":"` + orderOperatorPassword + `"}`
)

type orderHTTPSnapshot struct {
	fakeMgmt
	users map[int64]domain.UserSnapshot
}

func (s orderHTTPSnapshot) UserSnapshot(uid int64) (domain.UserSnapshot, bool) {
	u, ok := s.users[uid]
	return u, ok
}

// Only the counter is substituted. Both auth routes and the password check are real.
type orderHTTPBudget struct {
	used map[int64]int
	err  error
}

func (b *orderHTTPBudget) AllowOrderConfirmation(_ context.Context, id int64) (bool, error) {
	if b.used == nil {
		return true, b.err
	}
	b.used[id]++
	return b.used[id] <= 5, b.err
}

func orderPasswordHash(t *testing.T, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	return string(hash)
}

func (g *gmPaymentPG) login(t *testing.T, email string, role domain.Role, password string) (*domain.User, string) {
	t.Helper()
	ctx := t.Context()
	u, err := g.repos.CreateUser(ctx, &domain.User{Email: email, Role: role, Status: domain.UserStatusActive, PasswordHash: orderPasswordHash(t, password)})
	require.NoError(t, err)
	require.NoError(t, g.repos.UpdateUserPassword(ctx, u.ID, u.PasswordHash))
	u, err = g.repos.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.Positive(t, u.TokenVersion)
	g.auth.users[u.ID] = domain.UserSnapshot{Role: role, Status: u.Status, TokenVersion: u.TokenVersion}
	token, err := g.iss.Issue(u.ID, u.Email, string(role), u.TokenVersion)
	require.NoError(t, err)
	return u, token
}

func (g *gmPaymentPG) pending(t *testing.T) *domain.Order {
	t.Helper()
	o, err := g.repos.CreateOrder(t.Context(), &domain.Order{UserID: g.user.ID, OutTradeNo: testOrderNo,
		Provider: domain.ProviderEpayV2, AccountKey: "archived", PayType: "alipay", Status: domain.OrderStatusPending,
		CreditMilli: 9_007_199_254_740_993, PayMinor: 720, RateMicro: 7_200_000, Currency: "CNY",
		ExpiresAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	return o
}

func manualCreditBody(uid int64) string {
	return fmt.Sprintf(`{"mode":"credit","user_id":%d,"amount_usd":"1.05","receipt_ref":"cash:1","reason":" checked ","password":%q}`, uid, orderOperatorPassword)
}

func forcePayBody(o *domain.Order) string {
	return fmt.Sprintf(`{"order_no":%q,"expected_status":%q,"receipt_ref":"bank:2","reason":" checked ","password":%q}`, o.OutTradeNo, o.Status, orderOperatorPassword)
}

func checkOrderReply(t *testing.T, rec *httptest.ResponseRecorder, code int) {
	t.Helper()
	require.Equal(t, code, rec.Code)
	for _, key := range []string{strings.TrimSpace(orderOperatorPassword), orderCustomerPassword, "password", "order-sql-marker", "json:", "unknown field"} {
		require.False(t, strings.Contains(rec.Body.String(), key), "sensitive order response")
	}
}

// Wait for a real row-lock dependency inside this test's private database.
func (g *gmPaymentPG) waitBlocked(t *testing.T, want int, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	for {
		select {
		case rec := <-done:
			t.Fatalf("command finished before lock: HTTP %d", rec.Code)
		default:
		}
		var n int
		require.NoError(t, g.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&n))
		if n == want {
			return
		}
	}
}

func TestOrderCommandBoundary(t *testing.T) {
	p := newPaymentHarness(t)
	for path, body := range map[string]string{manualPath: manualCreditBody(p.userID), "/api/admin/orders/1/close": verifiedClose, "/api/admin/orders/1/force-pay": forcePayBody(&domain.Order{OutTradeNo: testOrderNo, Status: domain.OrderStatusPending})} {
		checkOrderReply(t, p.do(p.admin, "POST", path, body, ""), 403)
		r := httptest.NewRequest("POST", path+"?unexpected=1", strings.NewReader(body))
		r = r.WithContext(domain.WithFundsActor(r.Context(), domain.FundsActor{UserID: 1}))
		original := r.Body
		rec := httptest.NewRecorder()
		p.admin.ServeHTTP(rec, r)
		checkOrderReply(t, rec, 400)
		var b [1]byte
		n, err := original.Read(b[:])
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}
}

func TestOrderCommandPath(t *testing.T) {
	p := newPaymentHarness(t)
	for _, action := range []string{"close", "force-pay"} {
		checkOrderReply(t, p.do(p.admin, "POST", "/api/admin/orders/order-sql-marker/"+action, verifiedClose, ""), 400)
	}
}

// In OpenAPI 3.0 nullable widens the type, not the independent enum constraint.
func TestOrderAdminActionFromStatusContract(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	require.NoError(t, err)
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string
				Properties map[string]map[string]any
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	action := doc.Components.Schemas["OrderAdminAction"]
	require.Contains(t, action.Required, "from_status")
	from := action.Properties["from_status"]
	require.Equal(t, "string", from["type"])
	require.Equal(t, true, from["nullable"])
	require.ElementsMatch(t, []any{"pending", "closed", nil}, from["enum"])
}

func TestOrderAdminHTTPPG(t *testing.T) {
	t.Run("revoked before commit", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		ctx := t.Context()
		lock, err := g.pool.Begin(ctx)
		require.NoError(t, err)
		defer lock.Rollback(ctx)
		_, err = lock.Exec(ctx, `UPDATE users SET role='user' WHERE id=$1`, g.admin.ID)
		require.NoError(t, err)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- g.do("POST", fmt.Sprintf("/api/admin/orders/%d/close", o.ID), verifiedClose) }()
		g.waitBlocked(t, 1, done)
		require.NoError(t, lock.Commit(ctx))
		select {
		case rec := <-done:
			checkOrderReply(t, rec, 403)
		case <-time.After(10 * time.Second):
			t.Fatal("close stalled")
		}
		v, err := g.repos.GetAdminOrder(ctx, o.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPending, v.Order.Status)
		require.Empty(t, v.Actions)
	})
	t.Run("strict body and id", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
		g.budget.used = make(map[int64]int)
		for endpoint, body := range map[string]string{manualPath: manualCreditBody(g.user.ID), path + "/force-pay": forcePayBody(o), path + "/close": verifiedClose} {
			for _, bad := range []string{
				`null`, body + `{}`, `[]`, body + strings.Repeat(" ", 4097-len(body)),
				strings.Replace(body, "checked", "bad\xff", 1),
				strings.Replace(body, "{", `{"actor_id":1,`, 1),
				strings.Replace(body, "{", `{"reason":"other",`, 1),
				strings.Replace(body, "{", `{"unknown":"order-sql-marker",`, 1),
				strings.Replace(body, `" checked "`, `null`, 1),
				strings.Replace(body, `" checked "`, `123`, 1),
				strings.Replace(body, orderOperatorPassword, strings.Repeat("界", 25), 1),
				strings.Replace(body, orderOperatorPassword, "", 1),
				strings.Replace(body, `"password"`, `"PASSWORD"`, 1),
			} {
				checkOrderReply(t, g.do("POST", endpoint, bad), 400)
			}
			checkOrderReply(t, g.do("POST", endpoint+"?unexpected=true", body), 400)
		}
		for _, bad := range []string{`{"force":null}`, `{"force":"true"}`, `{"force":true,"reason":"confirmed"}`, `{"force":true,"password":"x"}`, `{"reason":""}`, `{"password":null}`, `{"force":false,"password":"x"}`, `{"force":false,"reason":"x"}`, `{"force":false,"force":true}`} {
			checkOrderReply(t, g.do("POST", path+"/close", bad), 400)
		}
		for _, bad := range []string{`null`, `"1"`, `0`, `1`, `false`, `{}`} {
			checkOrderReply(t, g.do("POST", manualPath, strings.Replace(manualCreditBody(g.user.ID), "{", `{"balance_log_id":`+bad+`,`, 1)), 400)
		}
		for _, id := range []string{"0", "-1", "order-sql-marker"} {
			checkOrderReply(t, g.do("POST", "/api/admin/orders/"+id+"/close", verifiedClose), 400)
			checkOrderReply(t, g.do("POST", "/api/admin/orders/"+id+"/force-pay", forcePayBody(o)), 400)
		}
		require.Empty(t, g.budget.used)
		for _, ordinary := range []string{"", `{}`, `{"force":false}`} {
			checkOrderReply(t, g.do("POST", path+"/close", ordinary), 409)
		}
		require.Empty(t, g.budget.used)
		require.Equal(t, domain.OrderStatusPending, g.order(t).Status)
		checkOrderReply(t, g.do("POST", path+"/close", verifiedClose+strings.Repeat(" ", 4096-len(verifiedClose))), 200)
	})
	t.Run("missing and conflicting targets", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		for endpoint, body := range map[string]string{
			manualPath:                          manualCreditBody(99999),
			"/api/admin/orders/99999/force-pay": forcePayBody(o),
			"/api/admin/orders/99999/close":     verifiedClose,
		} {
			wrong := strings.Replace(body, orderOperatorPassword, orderCustomerPassword, 1)
			checkOrderReply(t, g.do("POST", endpoint, wrong), 403)
			checkOrderReply(t, g.do("POST", endpoint, body), 404)
		}
		link := strings.Replace(manualCreditBody(g.user.ID), `"credit"`, `"link_adjustment","balance_log_id":99999`, 1)
		checkOrderReply(t, g.do("POST", manualPath, link), 409)
		_, err := g.pool.Exec(t.Context(), `UPDATE users SET status='disabled' WHERE id=$1`, o.UserID)
		require.NoError(t, err)
		checkOrderReply(t, g.do("POST", manualPath, manualCreditBody(o.UserID)), 409)
		checkOrderReply(t, g.do("POST", fmt.Sprintf("/api/admin/orders/%d/force-pay", o.ID), forcePayBody(o)), 409)
		require.Equal(t, domain.OrderStatusPending, g.order(t).Status)
	})
	t.Run("link only", func(t *testing.T) {
		g := newGMPayPG(t, false)
		ctx := t.Context()
		const amount = 105 * domain.MoneyUnitsPerCent
		require.NoError(t, g.repos.UpdateUserBalance(ctx, g.user.ID, amount))
		require.NoError(t, g.repos.CreateBalanceLog(ctx, &domain.BalanceLog{UserID: g.user.ID, Amount: amount, BalanceAfter: amount, Source: domain.BalanceSourceAdminAdjust, OperatorID: g.admin.ID}))
		var id int64
		var created time.Time
		require.NoError(t, g.pool.QueryRow(ctx, `SELECT id, created_at FROM balance_logs WHERE user_id=$1`, g.user.ID).Scan(&id, &created))
		body := strings.Replace(manualCreditBody(g.user.ID), `"credit"`, fmt.Sprintf(`"link_adjustment","balance_log_id":%d`, id), 1)
		rec := g.do("POST", manualPath, body)
		checkOrderReply(t, rec, 200)
		o := g.order(t)
		require.JSONEq(t, fmt.Sprintf(`{"id":%d,"order_no":%q,"effect":"existing_credit_linked","replayed":false}`, o.ID, o.OutTradeNo), rec.Body.String())
		var detail struct {
			Exact   string `json:"exact_amount_usd"`
			Actions []struct {
				LogID      int64           `json:"balance_log_id"`
				Time       time.Time       `json:"balance_log_created_at"`
				Action     string          `json:"action"`
				FromStatus json.RawMessage `json:"from_status"`
			} `json:"admin_actions"`
		}
		decodeInto(t, g.do("GET", fmt.Sprintf("/api/admin/orders/%d", o.ID), ""), &detail)
		require.Equal(t, "1.05", detail.Exact)
		require.Len(t, detail.Actions, 1)
		require.Equal(t, "manual_link", detail.Actions[0].Action)
		require.Equal(t, "null", string(detail.Actions[0].FromStatus))
		require.Equal(t, id, detail.Actions[0].LogID)
		require.True(t, created.Equal(detail.Actions[0].Time))
		g.wallet(t, o.ID, o.ExpiresAt, "")
		u, err := g.repos.GetUser(ctx, g.user.ID)
		require.NoError(t, err)
		require.Equal(t, amount, u.Balance)
	})
	t.Run("subscription first cycle", func(t *testing.T) {
		g := newGMPayPG(t, true)
		o, subID := g.checkout(t)
		path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
		var detail OrderDetail
		decodeInto(t, g.do("GET", path, ""), &detail)
		require.Equal(t, new(OrderDetailKind("subscription")), detail.Kind)
		require.Equal(t, new(true), detail.CanForcePay)
		rec := g.do("POST", path+"/force-pay", forcePayBody(o))
		checkOrderReply(t, rec, 200)
		var receipt OrderReceipt
		decodeInto(t, rec, &receipt)
		require.Equal(t, OrderReceipt{Id: o.ID, OrderNo: o.OutTradeNo, Effect: "subscription_issued"}, receipt)
		cycles, err := g.repos.ListCycles(t.Context(), subID)
		require.NoError(t, err)
		require.Len(t, cycles, 1)
		user, err := g.repos.GetUser(t.Context(), o.UserID)
		require.NoError(t, err)
		require.Zero(t, user.Balance)
	})
	t.Run("storage error is opaque", func(t *testing.T) {
		g := newGMPayPG(t, false)
		_, err := g.pool.Exec(t.Context(), `CREATE FUNCTION fail_receipt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'order-sql-marker'; END $$; CREATE TRIGGER fail_receipt BEFORE INSERT ON order_admin_actions FOR EACH ROW EXECUTE FUNCTION fail_receipt()`)
		require.NoError(t, err)
		rec := g.do("POST", manualPath, manualCreditBody(g.user.ID))
		checkOrderReply(t, rec, 500)
		var reply map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
		require.Equal(t, map[string]string{"error": "internal error"}, reply)
	})
	t.Run("no unverified override", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		rec := g.do("POST", fmt.Sprintf("/api/admin/orders/%d/close", o.ID), `{"force":true}`)
		require.Equal(t, 400, rec.Code)
		require.Equal(t, domain.OrderStatusPending, g.order(t).Status)
	})
	for _, identity := range []string{"jwt", "management key"} {
		t.Run(identity, func(t *testing.T) {
			g := newGMPayPG(t, false)
			o := g.pending(t)
			path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
			token := g.adminJWT
			if identity == "management key" {
				token = orderOperatorKey
			}
			for _, tc := range []struct{ name, path, body string }{
				{"manual", manualPath, manualCreditBody(g.user.ID)},
				{"close", path + "/close", verifiedClose},
				{"force pay", path + "/force-pay", strings.Replace(forcePayBody(o), "pending", "closed", 1)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					wrong := strings.Replace(tc.body, orderOperatorPassword, orderCustomerPassword, 1)
					t.Run("customer password denied", func(t *testing.T) { checkOrderReply(t, g.doAs("POST", tc.path, wrong, token), 403) })
					rec := g.doAs("POST", tc.path, tc.body, token)
					checkOrderReply(t, rec, 200)
					if tc.name == "close" {
						var reply OrderCloseResponse
						decodeInto(t, rec, &reply)
						require.Equal(t, OrderStatus("closed"), reply.Status)
						require.Equal(t, reply.Status, reply.Order.Status)
						require.Equal(t, new("forced"), reply.Order.FailReason)
						return
					}
					var receipt map[string]any
					decodeInto(t, rec, &receipt)
					require.Len(t, receipt, 4)
					require.NotEmpty(t, receipt["order_no"])
					require.NotEmpty(t, receipt["id"])
					require.Equal(t, "balance_credited", receipt["effect"])
					require.Equal(t, false, receipt["replayed"])
					if tc.name == "manual" {
						var detail struct {
							Actions []map[string]any `json:"admin_actions"`
						}
						decodeInto(t, g.doAs("GET", fmt.Sprintf("/api/admin/orders/%v", receipt["id"]), "", token), &detail)
						require.Len(t, detail.Actions, 1)
						require.Equal(t, "manual_credit", detail.Actions[0]["action"])
						require.Contains(t, detail.Actions[0], "from_status")
						require.Nil(t, detail.Actions[0]["from_status"])
					}
					replay := g.doAs("POST", tc.path, tc.body, token)
					checkOrderReply(t, replay, 200)
					var second map[string]any
					decodeInto(t, replay, &second)
					receipt["replayed"] = true
					require.Equal(t, receipt, second)
				})
			}
			var detail map[string]any
			decodeInto(t, g.do("GET", path, ""), &detail)
			require.Equal(t, "paid", detail["status"])
			require.Equal(t, false, detail["can_force_pay"])
			require.Len(t, detail["admin_actions"], 2)
			for i, raw := range detail["admin_actions"].([]any) {
				a := raw.(map[string]any)
				require.Len(t, a, 9)
				require.Equal(t, float64(g.admin.ID), a["actor_id"])
				require.Equal(t, "checked", a["reason"])
				require.NotEmpty(t, a["created_at"])
				require.Equal(t, []string{"close", "force_pay"}[i], a["action"])
				require.Equal(t, []string{"pending", "closed"}[i], a["from_status"])
				require.Equal(t, []any{true, nil}[i], a["override_used"])
				require.Equal(t, []any{nil, "BANK:2"}[i], a["receipt_ref"])
			}
		})
	}
	t.Run("detail only and user scope", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
		var detail map[string]any
		decodeInto(t, g.do("GET", path, ""), &detail)
		require.Equal(t, "9007199.254740993", detail["exact_amount_usd"])
		require.Equal(t, "9007199.25", detail["amount_usd"])
		require.Equal(t, "topup", detail["kind"])
		require.Equal(t, true, detail["can_force_pay"])
		require.Equal(t, []any{}, detail["admin_actions"])
		checkOrderReply(t, g.do("POST", path+"/force-pay", forcePayBody(o)), 200)
		userPath := fmt.Sprintf("%s/%d", gmTopup, o.ID)
		require.Equal(t, 404, g.doAs("GET", userPath, "", g.adminJWT).Code)
		for _, endpoint := range []string{userPath, gmTopup} {
			rec := g.do("GET", endpoint, "")
			checkOrderReply(t, rec, 200)
			for _, key := range []string{"admin_actions", "actor_id", "receipt_ref", "balance_log_id", "reason", "raw_notify", "exact_amount_usd", "can_force_pay", "BANK:2", "checked"} {
				require.False(t, strings.Contains(rec.Body.String(), key))
			}
		}
	})
	t.Run("auth and outage", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
		stale, err := g.iss.Issue(g.admin.ID, g.admin.Email, string(g.admin.Role), g.admin.TokenVersion-1)
		require.NoError(t, err)
		_, supplier := g.login(t, "supplier@example.test", domain.RoleSupplier, orderCustomerPassword)
		for _, token := range []string{"", g.userJWT, supplier, stale} {
			for endpoint, body := range map[string]string{manualPath: manualCreditBody(g.user.ID), path + "/force-pay": forcePayBody(o), path + "/close": verifiedClose} {
				checkOrderReply(t, g.doAs("POST", endpoint, body, token), 401)
			}
		}
		g.budget.err = errors.New("order-sql-marker")
		checkOrderReply(t, g.do("POST", path+"/close", verifiedClose), 503)
		g.budget.err = nil
		require.NoError(t, g.repos.UpdateUserPassword(t.Context(), g.admin.ID, g.admin.PasswordHash))
		for _, token := range []string{g.adminJWT, orderOperatorKey} {
			checkOrderReply(t, g.doAs("POST", path+"/close", verifiedClose, token), 403)
		}
		require.Equal(t, 200, g.do("GET", path, "").Code)
		require.Equal(t, domain.OrderStatusPending, g.order(t).Status)
	})
	t.Run("one budget per operator", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o := g.pending(t)
		path := fmt.Sprintf("/api/admin/orders/%d", o.ID)
		g.budget.used = make(map[int64]int)
		_, other := g.login(t, "other@example.test", domain.RolePlatformAdmin, orderOperatorPassword)
		body := manualCreditBody(g.user.ID)
		checkOrderReply(t, g.do("POST", manualPath, body), 200)
		checkOrderReply(t, g.doAs("POST", manualPath, body, orderOperatorKey), 200)
		checkOrderReply(t, g.do("POST", path+"/close", strings.Replace(verifiedClose, orderOperatorPassword, orderCustomerPassword, 1)), 403)
		checkOrderReply(t, g.doAs("POST", path+"/force-pay", strings.Replace(forcePayBody(o), orderOperatorPassword, orderCustomerPassword, 1), orderOperatorKey), 403)
		checkOrderReply(t, g.do("POST", manualPath, body), 200)
		checkOrderReply(t, g.doAs("POST", path+"/close", verifiedClose, orderOperatorKey), 429)
		checkOrderReply(t, g.doAs("POST", path+"/close", verifiedClose, other), 200)
	})
	t.Run("callback versus force pay", func(t *testing.T) {
		g := newGMPayPG(t, false)
		o, _ := g.checkout(t)
		proof := gmProof(t, gmKey, o.OutTradeNo, nil)
		ctx := t.Context()
		lock, err := g.pool.Begin(ctx)
		require.NoError(t, err)
		defer lock.Rollback(ctx)
		_, err = lock.Exec(ctx, `SELECT id FROM orders WHERE id=$1 FOR UPDATE`, o.ID)
		require.NoError(t, err)
		done := make(chan *httptest.ResponseRecorder, 1)
		forced := make(chan *httptest.ResponseRecorder, 1)
		go func() { forced <- g.do("POST", fmt.Sprintf("/api/admin/orders/%d/force-pay", o.ID), forcePayBody(o)) }()
		g.waitBlocked(t, 1, forced)
		go func() { done <- g.do("POST", gmNotify, proof) }()
		g.waitBlocked(t, 2, done)
		require.NoError(t, lock.Commit(ctx))
		select {
		case rec := <-forced:
			checkOrderReply(t, rec, 200)
		case <-time.After(10 * time.Second):
			t.Fatal("force pay stalled")
		}
		select {
		case cb := <-done:
			require.Equal(t, 200, cb.Code)
			require.Equal(t, "success", cb.Body.String())
		case <-time.After(10 * time.Second):
			t.Fatal("callback stalled")
		}
		v, err := g.repos.GetAdminOrder(t.Context(), o.ID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, v.Order.Status)
		require.Len(t, v.Actions, 1)
		require.Equal(t, "force_pay", v.Actions[0].Action)
		var balance int64
		var logs, codes, uses int
		require.NoError(t, g.pool.QueryRow(t.Context(), `SELECT balance, (SELECT count(*) FROM balance_logs), (SELECT count(*) FROM redemption_codes), (SELECT count(*) FROM redemption_uses) FROM users WHERE id=$1`, o.UserID).Scan(&balance, &logs, &codes, &uses))
		require.Equal(t, o.CreditMilli, balance)
		require.Equal(t, []int{1, 1, 1}, []int{logs, codes, uses})
	})
}

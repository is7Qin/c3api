// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/supplier"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/egress"
	"github.com/stretchr/testify/require"
)

func TestReentryTrafficPG(t *testing.T) {
	for _, mode := range []string{"HTTP", "SSE", "WS"} {
		t.Run(mode, func(t *testing.T) { reentryTraffic(t, mode) })
	}
}

func reentryTraffic(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	repos, pool := newOpsPGRepos(t)
	now := time.Now().UTC()
	require.NoError(t, repos.EnsureUsageLogPartitions(ctx, now, now.Add(24*time.Hour)))
	const initial = int64(1_000_000)
	user := func(name string, role domain.Role) int64 {
		u, err := repos.CreateUser(ctx, &domain.User{Email: name + "@example.invalid", PasswordHash: "fixture", Role: role, Status: domain.UserStatusActive, MaxConcurrency: 8, Balance: initial})
		require.NoError(t, err)
		return u.ID
	}
	owner := user("owner", domain.RoleSupplier)
	oldPayer, newPayer := user("old", domain.RoleUser), user("new", domain.RoleUser)
	group, err := repos.CreateGroup(ctx, &domain.Group{Name: "traffic", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	for key, id := range map[string]int64{"ck-old": oldPayer, "ck-new": newPayer} {
		_, err = repos.CreateKey(ctx, &domain.Key{UserID: id, GroupID: group.ID, Name: key, KeyRaw: key, Status: domain.KeyStatusActive, MaxConcurrency: 8})
		require.NoError(t, err)
	}
	for _, model := range []string{"gpt-4o", "ordinary"} {
		_, err = repos.UpsertPriceEntryManual(ctx, &repository.PriceEntryManual{Model: model, Mode: domain.PriceModeToken, InputPerM: new(int64(1_000_000)), OutputPerM: new(int64(2_000_000))})
		require.NoError(t, err)
	}
	// The ordinary static route must still serve while the binding is full.
	var ordinary atomic.Int32
	static := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ordinary.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_regular","object":"response","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`)
	}))
	t.Cleanup(static.Close)
	plain, err := repos.CreateTemplate(ctx, &domain.Template{Name: "plain", BaseURL: static.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"ordinary"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	regular, err := repos.CreateAccount(ctx, &domain.Account{Name: "regular", TemplateID: plain.ID, UpstreamKey: "fixture", Enabled: true, MaxConcurrency: 1})
	require.NoError(t, err)
	require.NoError(t, repos.SetAccountGroups(ctx, regular.ID, []int64{group.ID}))
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "oauth", CredentialType: credential.TypeCodexOAuth, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"}, ModelMapping: domain.ModelMapping{}, CodexResponsesTransport: domain.CodexResponsesTransportHTTP})
	require.NoError(t, err)
	// Receiving a real create proves authorization, the client loan and the
	// capacity claim all predate deletion. Block before even the first byte.
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var writes, upgrades atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c *websocket.Conn
		if r.Method == http.MethodGet {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			c = ws
			defer c.CloseNow()
			if _, _, err = c.Read(ctx); err != nil {
				return
			}
			upgrades.Add(1)
		} else if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		n := writes.Add(1)
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
		}
		created := fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_%d","object":"response","model":"gpt-4o","status":"in_progress"}}`, n)
		done := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","object":"response","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, n)
		if c != nil {
			for _, msg := range []string{created, done} {
				if c.Write(ctx, websocket.MessageText, []byte(msg)) != nil {
					return
				}
			}
			for {
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
				writes.Add(1)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", created, done)
	}))
	t.Cleanup(up.Close)
	tr := up.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != static.Listener.Addr().String() {
			addr = up.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	t.Cleanup(tr.CloseIdleConnections)
	hc := &http.Client{Transport: tr}
	egressPool := egress.NewPool(hc)
	table := sdkbridge.NewClientTable()
	engine := rule.New(rule.Config{}, repos.Rules, nil, nil, nil)
	s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egressPool, ClientResources: table, RetireThread: table.RetireThread}, repos.Groups, engine, nil, nil, nil, nil)
	snap := supplier.NewSupplierSnapshot(time.Minute)
	s.SetSupplierAdmission(snap)
	finance := func(share int) *repository.SupplierRepo {
		r := repos.SupplierRepo(repository.SupplierRepoConfig{ShareBpDefault: share, GranularitySeconds: 60, BillingEnabled: true})
		require.True(t, supplier.NewViewLoader(supplier.ViewConfig{}, r, snap, nil).LoadOnce(ctx))
		return r
	}
	auth := proxy.NewAuth(repos.Keys, repos.Users, nil, nil, true)
	svc := service.New(service.Deps{Store: repos, Scheduler: s, Invalidate: service.NopInvalidator{}, Auth: auth, EmailCodeStore: testEmailCodes})
	_, _, err = svc.SetGroupAssignments(ctx, group.ID, []int64{oldPayer, newPayer}, map[int64]*int{oldPayer: new(10000), newPayer: new(20000)})
	require.NoError(t, err)
	add := func(bp int) (int64, int64) {
		return reentryImport(t, svc, pool, tpl.ID, group.ID, "traffic", domain.CodexImportConfig{SupplierUserID: &owner, UpstreamCostMultiplierBp: &bp})
	}
	oldA, oldB := add(10000)
	finance(7500)
	require.NoError(t, auth.Reload(ctx))
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	bal := billing.NewBalances(repos, nil)
	require.NoError(t, bal.Reload(ctx))
	require.NoError(t, bal.ReloadMultipliersStrict(ctx))
	require.Equal(t, 10000, bal.EffectiveMultiplier(oldPayer, group.ID))
	require.Equal(t, 20000, bal.EffectiveMultiplier(newPayer, group.ID))
	flush := billing.NewFlusher(billing.FlushConfig{LogRetentionDays: 7}, repos, bal, nil, nil)
	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, repos.Usages, nil)
	errs := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 100, ExemptQueueSize: 100, BatchSize: 10, FlushInterval: time.Hour}, repos.ErrLogs, nil)
	require.NoError(t, s.Start(ctx, &scheduler.CompilerSources{}))
	t.Cleanup(func() { require.NoError(t, s.Close(context.Background())) })
	ref := scheduler.RouteRefFor(group.ID, string(domain.FormatOpenAIResponses), "gpt-4o")
	reentryCompile(t, s, ref)
	codex := sdkbridge.NewCodex(nil, egressPool, table, sdkbridge.RotationDeps{})
	px := proxy.New(proxy.Config{MaxBodySize: 1 << 20, FailoverAttempts: 1, UsageCapture: true, BillingCapture: true, UpstreamTimeout: 10 * time.Second, UpstreamStreamTimeout: 10 * time.Second}, s, rec, aiclient.NewFactory(hc, aiclient.Config{UpstreamTimeout: 10 * time.Second, UpstreamStreamTimeout: 10 * time.Second}), auth, nil, &proxy.BillingHooks{Resolver: svc, Balances: bal, Flusher: flush, TierPolicy: svc.ServiceTierPolicy}, errs, proxy.Deps{Codex: codex})
	gateway := httptest.NewServer(proxy.AIRouter(px))
	t.Cleanup(gateway.Close)
	t.Cleanup(resume)
	url := gateway.URL + "/v1/responses"
	post := func(key, model string, stream bool) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"hi","stream":%t}`, model, stream)))
		if err != nil {
			return -1
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := gateway.Client().Do(req)
		if err != nil {
			return -2
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return -3
		}
		if resp.StatusCode == 200 && (!strings.Contains(string(body), "resp_") || (stream && !strings.Contains(string(body), "response.completed"))) {
			return -4
		}
		return resp.StatusCode
	}
	start := func(key string) func() {
		if mode != "WS" {
			ch := make(chan int, 1)
			go func() { ch <- post(key, "gpt-4o", mode == "SSE") }()
			return func() { require.Equal(t, 200, <-ch) }
		}
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http"), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = ws.CloseNow() })
		require.NoError(t, ws.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
		return func() {
			for _, event := range []string{"response.created", "response.completed"} {
				_, msg, err := ws.Read(ctx)
				require.NoError(t, err)
				require.True(t, strings.Contains(string(msg), event), "missing %s", event)
			}
			if key == "ck-old" {
				require.Equal(t, 429, post("ck-new", "gpt-4o", false))
				require.EqualValues(t, 1, writes.Load())
			}
			require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
		}
	}
	finishOld := start("ck-old")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("old request did not reach loopback")
	}
	require.Equal(t, []int64{oldA}, table.Accounts(), "old dispatch owns a real SDK entry")
	require.NoError(t, svc.DeleteAccount(ctx, oldA))
	newA, newB := add(20000)
	supp := finance(5000)
	r := reentryCompile(t, s, ref)
	require.Equal(t, []int64{newA}, r.Explore.IDs)
	busy := post("ck-new", "gpt-4o", false)
	require.Equal(t, 200, post("ck-new", "ordinary", false))
	require.EqualValues(t, 1, ordinary.Load())
	t.Logf("A=%d->%d held=%d extra writes=%d", oldA, newA, busy, writes.Load()-1)
	require.Equal(t, 429, busy)
	require.EqualValues(t, 1, writes.Load())
	resume()
	finishOld()
	waitFlush(t, func() bool { return px.Inflight() == 0 })
	beforeNew := table.Accounts()
	finishNew := start("ck-new")
	finishNew()
	waitFlush(t, func() bool { return px.Inflight() == 0 })
	require.EqualValues(t, 2, writes.Load())
	if mode == "WS" {
		require.EqualValues(t, 2, upgrades.Load())
	} else {
		require.Zero(t, upgrades.Load())
	}
	require.NoError(t, rec.Close(ctx))
	require.NoError(t, errs.Close(ctx))
	require.NoError(t, flush.Close(ctx))
	credit := supplier.NewCredit(supplier.CreditConfig{BatchLimit: 500}, supp, supp, nil)
	require.NoError(t, credit.Close(ctx))
	// The user multiplier and supplier share are independent. Old: 20×1,
	// 75%; new: 20×2, 50%. The ordinary control costs its payer another 40.
	rows, err := pool.Query(ctx, `SELECT account_id,user_id,cost,raw_cost,supplier_user_id,supplier_earn_millis,billed,supplier_credited,payer_kind IS NULL AND payer_id IS NULL FROM usage_logs WHERE model='gpt-4o' ORDER BY created_at,id`)
	require.NoError(t, err)
	defer rows.Close()
	var ids, payers, costs, earned []int64
	for rows.Next() {
		var id, payer, cost, raw, uid, earn int64
		var billed, credited, personal bool
		require.NoError(t, rows.Scan(&id, &payer, &cost, &raw, &uid, &earn, &billed, &credited, &personal))
		require.True(t, billed && credited && personal)
		require.Equal(t, owner, uid)
		require.EqualValues(t, 20, raw)
		ids = append(ids, id)
		payers = append(payers, payer)
		costs = append(costs, cost)
		earned = append(earned, earn)
	}
	require.NoError(t, rows.Err())
	t.Logf("settled accounts=%v charged=%v earned=%v", ids, costs, earned)
	require.Equal(t, []int64{oldA, newA}, ids)
	require.Equal(t, []int64{oldPayer, newPayer}, payers)
	require.Equal(t, []int64{20, 40}, costs)
	require.Equal(t, []int64{15, 20}, earned)
	for uid, charged := range map[int64]int64{oldPayer: 20, newPayer: 80} {
		u, err := repos.GetUser(ctx, uid)
		require.NoError(t, err)
		require.Equal(t, initial-charged, u.Balance)
	}
	balance, err := supp.GetSupplierBalance(ctx, owner)
	require.NoError(t, err)
	require.EqualValues(t, 35, balance.Available)
	require.Equal(t, balance.Available, balance.LifetimeCredited)
	require.Equal(t, []int64{newA}, table.Accounts(), "only the new account is listed after its dispatch")
	require.Empty(t, beforeNew, "no SDK account is listed after the old lease drains and before the new dispatch")
	require.NotEqual(t, oldA, newA)
	require.Equal(t, oldB, newB)
}

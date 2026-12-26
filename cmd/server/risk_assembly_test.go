// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/discovery"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/invalidate"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

func TestRiskAssembly(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	// Exercise the production composition and routes with billing disabled and the supplier surface mounted.
	// Start only the risk worker; the other workers (including network clients) remain idle.
	cfg := &config.Config{}
	cfg.DB.DSN, cfg.Auth.JWTSecret, cfg.Proxy.MaxInflight = dsn, "risk-test-only", 1
	cfg.Supplier.Enabled, cfg.Supplier.ThawGranularity = true, time.Hour
	in := &infraFace{cfg: cfg, repos: repos, rdb: rdb, src: "a", pub: notify.NewPublisher(pool, "a", nil),
		disco: discovery.New(rdb, "a", nil), settingsSnap: settingssnap.New(repos, nil)}
	hl := newHealthFace(healthDeps{cfg: cfg, rdb: rdb, repos: repos, startupCtx: ctx, src: in.src, pub: in.pub, disco: in.disco})
	nf := newNotifyFace(nil, notifyDeps{rdb: rdb, repos: repos, settingsSnap: in.settingsSnap})
	bl := newBillingFace(billingDeps{cfg: cfg, rdb: rdb, repos: repos, src: in.src, pub: in.pub, settingsSnap: in.settingsSnap,
		sched: hl.sched, ruleEngine: hl.ruleEngine, runtimeHealth: hl.runtimeHealth, latchStore: hl.latchStore,
		cooldown: nf.cooldown, mailW: nf.mailW, supplierSnap: supplierSnapshotSlot{p: &in.supplierSnap}})
	t.Cleanup(func() { require.NoError(t, bl.bps.Close()) })
	cx := newCodexFace(codexDeps{cfg: cfg, rdb: rdb, repos: repos, src: in.src, pub: in.pub, disco: in.disco,
		sched: hl.sched, rec: hl.rec, errlogW: hl.errlogW, attemptlogW: hl.attemptlogW, latchStore: hl.latchStore,
		quotaQueue: hl.quotaQueue, runtimeHealth: hl.runtimeHealth, auth: bl.auth, clients: bl.clients, svc: bl.svc,
		bps: bl.bps, rotation: bl.inv.Rotation, risk: bl.risk})
	app := buildRuntime(ctx, in, hl, nf, bl, cx)
	var a *risk.Engine
	for _, entry := range app.plan {
		if entry.name == "risk" {
			require.Nil(t, a)
			a = entry.w.(*risk.Engine)
		}
	}
	require.NotNil(t, a)
	require.Same(t, bl.risk, a)
	start := func(e *risk.Engine) *risk.Engine {
		require.NoError(t, e.Start(ctx))
		t.Cleanup(func() { require.NoError(t, e.Close(context.Background())) })
		return e
	}
	start(a)
	b := start(risk.New(repos, rdb, nil))
	iss := auth.NewIssuer(cfg.Auth.JWTSecret)
	issue := func(id int64, role domain.Role) string {
		bl.auth.UpsertUser(id, domain.UserSnapshot{Status: domain.UserStatusActive, Role: role})
		token, err := iss.Issue(id, "fixture@example.com", string(role), 0)
		require.NoError(t, err)
		return token
	}
	admin, supplier, user := issue(1, domain.RolePlatformAdmin), issue(2, domain.RoleSupplier), issue(3, domain.RoleUser)
	srv := app.httpSrv.Handler
	do := func(token, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, "%s %s", method, path)
		if status >= 400 {
			require.NotContains(t, w.Body.String(), "synthetic-private")
		}
		return w
	}
	const policy = "admin/risk/policy"
	const search = "admin/risk/sessions/search"
	const saved = `{"mode":"enforce","ttl_hours":1,"capacity":2}`
	for _, req := range []struct{ method, path, body string }{
		{"GET", "risk/policy", ""}, {"PUT", "risk/policy", saved}, {"POST", "risk/sessions/search", `{}`},
		{"DELETE", "risk/sessions/" + strings.Repeat("A", 43), ""},
	} {
		for _, token := range []string{"", user, supplier} {
			do(token, req.method, "admin/"+req.path, req.body, 401)
		}
		do(user, req.method, "user/"+req.path, req.body, 404)
		do(supplier, req.method, "user/supplier/"+req.path, req.body, 404)
	}
	require.JSONEq(t, `{"mode":"off","ttl_hours":24,"capacity":100000}`, do(admin, "GET", policy, "", 200).Body.String())
	// Capture the exact wire signal before dispatch; a startup reload cannot mask a missing wake.
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	_, err = conn.Exec(ctx, "LISTEN "+notify.Channel)
	require.NoError(t, err)
	for _, body := range []string{`{}`, `{"mode":"observe","ttl_hours":24}`, `{"mode":"other","ttl_hours":1,"capacity":2}`,
		`{"mode":"off","ttl_hours":1.5,"capacity":1}`, `{"mode":"observe","ttl_hours":169,"capacity":2}`,
		`{"mode":"off","ttl_hours":0,"capacity":2}`, `{"mode":"off","ttl_hours":24,"capacity":0}`,
		`{"mode":"off","ttl_hours":24,"capacity":100001}`} {
		do(admin, "PUT", policy, body, 400)
	}
	row, err := repos.GetSetting(ctx, "risk.cyber_policy")
	require.NoError(t, err)
	require.Nil(t, row)
	require.JSONEq(t, saved, do(admin, "PUT", policy, saved, 200).Body.String())
	require.True(t, a.Enforcing())
	require.False(t, bl.inv.Stats().(invalidate.DebouncerStats).Dirty)
	deadline, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	n, err := conn.WaitForNotification(deadline)
	require.NoError(t, err)
	require.JSONEq(t, `{"v":1,"risk":true,"src":"a"}`, n.Payload)
	ch, err := notify.Unmarshal([]byte(n.Payload))
	require.NoError(t, err)
	inv, settings := invalidate.New(invalidate.Config{}), &recSettings2{}
	d := &dispatcher{inv: inv, svc: settings, riskWake: b.Wake}
	d.Apply(ctx, ch)
	waitFlush(t, b.Enforcing)
	require.False(t, inv.Stats().(invalidate.DebouncerStats).Dirty)
	require.Zero(t, settings.calls())
	require.Zero(t, settings.pricingCalls())
	require.NotContains(t, do(admin, "GET", "admin/settings", "", 200).Body.String(), "risk.cyber_policy")
	do(admin, "PUT", "admin/settings", `{"key":"risk.cyber_policy","value":"{}"}`, 400)
	p, err := start(risk.New(repos, rdb, nil)).Policy(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.RiskPolicy{Mode: "enforce", TTLHours: 1, Capacity: 2}, p)

	// A stale writer must determine transitions using the persisted row, not its local mode.
	stored := func() string {
		r, err := repos.GetSetting(ctx, "risk.cyber_policy")
		require.NoError(t, err)
		require.NotNil(t, r)
		return r.Value
	}
	original := stored()
	stale, err := repos.GetSetting(ctx, "risk.cyber_policy")
	require.NoError(t, err)
	p.TTLHours++
	require.NoError(t, b.SavePolicy(ctx, p))
	p.TTLHours--
	require.NoError(t, a.SavePolicy(ctx, p))
	require.JSONEq(t, original, stored(), "TTL-only edits preserve activation")
	p.Mode = "off"
	require.NoError(t, b.SavePolicy(ctx, p))
	p.Mode = "enforce"
	require.NoError(t, a.SavePolicy(ctx, p))
	current := stored()
	require.NotEqual(t, original, current, "same public values after re-enable need a new activation")
	for _, old := range []*domain.Setting{nil, stale} {
		written, err := repos.WriteRiskPolicyCAS(ctx, "risk.cyber_policy", old, original)
		require.NoError(t, err)
		require.False(t, written, "concurrent insert or update cannot roll back activation")
	}
	require.Equal(t, current, stored())
	require.JSONEq(t, saved, do(admin, "GET", policy, "", 200).Body.String())

	for _, body := range []string{`{"limit":0}`, `{"limit":101}`, `{"cursor":"bad"}`, `{"user_id":0}`, `{"key_id":-1}`,
		`{"session_id":""}`, `{"session_id":"` + strings.Repeat("界", 86) + `"}`, `{"mode":"unknown"}`, `{"mode":""}`,
		`{"source":"unsupported"}`, `{"type":"other"}`, `{"min_count":0}`, `{"min_count":3,"max_count":1}`,
		`{"min_remaining_seconds":-1}`, `{"min_remaining_seconds":1,"max_remaining_seconds":0}`,
		`{"first_from":"2026-08-02T00:00:00Z","first_to":"2026-08-01T00:00:00Z"}`} {
		do(admin, "POST", search, body, 400)
	}
	do(admin, "DELETE", "admin/risk/sessions/invalid", "", 400)
	before, err := a.Search(ctx, domain.RiskFilter{})
	require.NoError(t, err)
	at := before.Now.Truncate(time.Microsecond)
	event := risk.Event{UserID: 10, KeyID: 20, GroupID: 30, AccountID: 40, Model: "test-model", Source: "session-id", Session: "synthetic-private", At: at}
	a.Observe(event)
	event.Session = "future"
	event.At = event.At.Add(30 * time.Minute)
	a.Observe(event)
	a.Wake()
	waitFlush(t, func() bool { page, err := a.Search(ctx, domain.RiskFilter{}); return err == nil && page.Total == 2 })
	searchPage := func(body string) handler.RiskPage {
		t.Helper()
		w := do(admin, "POST", search, body, 200)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var page handler.RiskPage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.NotNil(t, page.Rows)
		require.Contains(t, w.Body.String(), `"next_cursor":`)
		return page
	}
	page := searchPage(`{"limit":1}`)
	require.Len(t, page.Rows, 1)
	require.Equal(t, "future", page.Rows[0].SessionId)
	require.NotNil(t, page.NextCursor)
	require.Regexp(t, `^[A-Za-z0-9_-]{43}$`, *page.NextCursor)
	require.False(t, page.Now.Before(before.Now))
	do(admin, "DELETE", "admin/risk/sessions/"+page.Rows[0].Id, "", 409)
	page = searchPage(`{"cursor":"` + *page.NextCursor + `"}`)
	require.Len(t, page.Rows, 1)
	require.Nil(t, page.NextCursor)
	id := page.Rows[0].Id
	require.Regexp(t, `^[A-Za-z0-9_-]{43}$`, id)
	require.Equal(t, handler.RiskSession{Id: id, UserId: 10, KeyId: 20, GroupId: 30, AccountId: 40,
		Model: "test-model", SessionId: "synthetic-private", Source: "session-id", Type: "cyber_policy", Mode: "enforce",
		Count: 1, FirstAt: at, LastAt: at, ExpiresAt: at.Add(time.Hour)}, page.Rows[0])
	// Each additional condition must narrow the exact session match, never the occupancy total.
	past, future := at.Add(-time.Second).Format(time.RFC3339), at.Add(2*time.Hour).Format(time.RFC3339)
	for _, condition := range []string{`"user_id":11`, `"key_id":21`, `"group_id":31`, `"account_id":41`,
		`"source":"thread-id"`, `"model":"other"`, `"mode":"observe"`, `"min_count":2`,
		`"first_to":"` + past + `"`, `"last_from":"` + future + `"`,
		`"expires_to":"` + past + `"`, `"min_remaining_seconds":0,"max_remaining_seconds":0`} {
		filtered := searchPage(`{"session_id":"synthetic-private",` + condition + `}`)
		require.Empty(t, filtered.Rows, condition)
		require.Equal(t, 2, filtered.Total)
		require.Equal(t, 2, filtered.Capacity)
		require.True(t, filtered.Warning)
	}
	ops := do(admin, "GET", "admin/ops/workers", "", 200).Body.String()
	require.NotContains(t, ops, "synthetic-private")
	for _, key := range []string{"risk", "risk_queue_dropped", "risk_capacity_dropped", "risk_stale_dropped", "risk_write_lost", "risk_sync_errors", "risk_policy_errors"} {
		require.Contains(t, ops, `"`+key+`"`)
	}
	require.Empty(t, do(admin, "DELETE", "admin/risk/sessions/"+id, "", 204).Body.String())
	released := searchPage(`{"session_id":"synthetic-private"}`)
	require.Empty(t, released.Rows)
	require.Equal(t, 1, released.Total)
	// A missed change is recovered by the independent reconnect wake, including first LISTEN.
	off := domain.RiskPolicy{Mode: "off", TTLHours: 24, Capacity: 10}
	require.NoError(t, b.SavePolicy(ctx, off))
	app.disp.bootLoaded.Store(true)
	require.NoError(t, app.disp.FullRefresh(ctx))
	waitFlush(t, func() bool { p, err := a.Policy(ctx); return err == nil && p == off })
	mr.SetError("synthetic-private backend detail")
	w := do(admin, "POST", search, `{"session_id":"synthetic-private"}`, 503)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"error":"risk control unavailable"}`, w.Body.String())
	do(admin, "DELETE", "admin/risk/sessions/"+id, "", 503)
	// Failed persistence must not acknowledge, broadcast or synthesize a disabled policy.
	_, err = pool.Exec(ctx, `ALTER TABLE settings RENAME TO unavailable_settings`)
	require.NoError(t, err)
	do(admin, "PUT", policy, saved, 503)
	do(admin, "GET", policy, "", 503)
	require.NoError(t, in.pub.Publish(ctx, notify.Change{V: 1, Users: true}))
	deadline, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	n, err = conn.WaitForNotification(deadline)
	require.NoError(t, err)
	require.JSONEq(t, `{"v":1,"users":true,"src":"a"}`, n.Payload)
}

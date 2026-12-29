// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/discovery"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/inflight"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/pkg/egress"
)

func TestInflightWiring(t *testing.T) {
	ctx := t.Context()
	repos, pool := newOpsPGRepos(t)
	mr := miniredis.RunT(t)
	cfg := &config.Config{}
	cfg.Auth.JWTSecret, cfg.Proxy.MaxInflight, cfg.Scheduler.SyncInterval = "inflight-test", 32, time.Hour
	u, err := repos.CreateUser(ctx, &domain.User{Email: "admin@example.com", PasswordHash: "h", Role: domain.RolePlatformAdmin, Status: domain.UserStatusActive})
	require.NoError(t, err)
	token, err := auth.NewIssuer(cfg.Auth.JWTSecret).Issue(u.ID, u.Email, string(u.Role), u.TokenVersion)
	require.NoError(t, err)
	group, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "g", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "t", BaseURL: "https://upstream.example", CredentialType: credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	acc, err := repos.CreateAccount(ctx, &domain.Account{Name: "a", TemplateID: tpl.ID, Enabled: true, UpstreamKey: "fixture", MaxConcurrency: 43})
	require.NoError(t, err)
	require.NoError(t, repos.SetAccountGroups(ctx, acc.ID, []int64{group.ID}))

	// 每个进程独立组装；只启动本测试需要的循环，不调上游。
	type peer struct {
		http     http.Handler
		auth     *proxy.Auth
		sched    *scheduler.Scheduler
		observer *inflight.Observer
	}
	start := func(src string) peer {
		t.Helper()
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
		t.Cleanup(func() { _ = rdb.Close() })
		e := egress.NewPool(nil)
		in := &infraFace{cfg: cfg, repos: repos, rdb: rdb, src: src, pub: notify.NewPublisher(pool, src, nil),
			disco: discovery.New(rdb, src, nil), settingsSnap: settingssnap.New(repos, nil), egress: e,
			codexClients: sdkbridge.NewClientTable(), bpsClients: sdkbridge.NewBPSClientTable(e)}
		hl := newHealthFace(healthDeps{cfg: cfg, rdb: rdb, repos: repos, startupCtx: ctx, src: src, pub: in.pub, disco: in.disco,
			egress: e, codexClients: in.codexClients, bpsClients: in.bpsClients})
		nf := newNotifyFace(nil, notifyDeps{rdb: rdb, repos: repos, settingsSnap: in.settingsSnap})
		bl := newBillingFace(billingDeps{cfg: cfg, rdb: rdb, repos: repos, src: src, pub: in.pub, settingsSnap: in.settingsSnap,
			sched: hl.sched, ruleEngine: hl.ruleEngine, runtimeHealth: hl.runtimeHealth, latchStore: hl.latchStore,
			cooldown: nf.cooldown, mailW: nf.mailW, supplierSnap: supplierSnapshotSlot{p: &in.supplierSnap}, egress: e, bpsClients: in.bpsClients})
		t.Cleanup(func() { require.NoError(t, bl.bps.Close()) })
		cx := newCodexFace(codexDeps{cfg: cfg, rdb: rdb, repos: repos, src: src, pub: in.pub, disco: in.disco,
			sched: hl.sched, rec: hl.rec, errlogW: hl.errlogW, attemptlogW: hl.attemptlogW, latchStore: hl.latchStore,
			quotaQueue: hl.quotaQueue, runtimeHealth: hl.runtimeHealth, auth: bl.auth, clients: bl.clients, svc: bl.svc,
			bps: bl.bps, rotation: bl.inv.Rotation, risk: bl.risk, egress: e, codexClients: in.codexClients})
		app := buildRuntime(ctx, in, hl, nf, bl, cx)
		p := peer{http: app.httpSrv.Handler, auth: bl.auth, sched: hl.sched}
		require.NoError(t, bl.auth.Reload(ctx))
		require.NoError(t, hl.sched.InvalidateAllSyncCtx(ctx))
		for _, entry := range app.plan {
			switch entry.name {
			case "schedW", "disco":
				require.NoError(t, entry.w.Start(ctx))
				t.Cleanup(func() { require.NoError(t, entry.w.Close(context.Background())) })
			case "inflight":
				require.Nil(t, p.observer)
				p.observer = entry.w.(*inflight.Observer)
			}
		}
		require.NotNil(t, p.observer, "缺少集群观测 worker")
		waitFlush(t, func() bool { return hl.sched.View().DecisionView() != nil })
		return p
	}
	get := func(p peer, path string, dst any) {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/admin/"+path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		p.http.ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), dst))
	}
	acquire := func(p peer, uid int64, n int) {
		t.Helper()
		meta := domain.KeyMeta{KeyID: uid, UserID: uid, UserMaxConc: 32}
		p.auth.Upsert(fmt.Sprint(uid), meta)
		for range n {
			level, ok := p.auth.Acquire(meta)
			require.True(t, ok)
			t.Cleanup(func() { p.auth.Release(meta, level) })
		}
	}
	reserve := func(p peer, n int) {
		t.Helper()
		for range n {
			sel, err := p.sched.Select(group.ID, domain.FormatOpenAIChat, "m")
			require.NoError(t, err)
			t.Cleanup(sel.Handle.Release)
		}
	}
	a, b, idle := start("a"), start("b"), start("idle")
	// 上报前已可准入。两地第二名相同，合并后应是全局第一。
	acquire(a, u.ID, 4)
	acquire(b, u.ID, 4)
	acquire(a, u.ID+1, 5)
	acquire(b, u.ID+2, 5)
	reserve(a, 4)
	reserve(b, 3)
	publish := func(p peer, src string) {
		t.Helper()
		require.NoError(t, p.observer.Start(ctx))
		defer func() { require.NoError(t, p.observer.Close(ctx)) }() // 冻结首轮。
		waitFlush(t, func() bool { return mr.Exists("c3api:inflight:v1:" + src) })
	}
	publish(a, "a")
	publish(b, "b")
	publish(idle, "idle")

	// 采样后本地数再变，也不覆盖已发布的计数。
	acquire(a, u.ID, 1)
	reserve(a, 1)
	var top handler.UsersTopResponse
	get(a, "users-top?top=1", &top)
	require.Equal(t, []handler.UsersTopEntry{{UserId: u.ID, Email: u.Email, Concurrency: 8}}, top.Users)
	require.EqualValues(t, 10, top.OtherConcurrency)
	var overview handler.OverviewResponse
	get(a, "overview", &overview)
	require.EqualValues(t, 7, overview.Accounts.Concurrency)
	require.Equal(t, 43, overview.Accounts.MaxConcurrency)
	var list handler.AccountListResponse
	get(a, "accounts", &list)
	require.Equal(t, "complete", string(list.InflightStatus))
	require.Len(t, list.Rows, 1)
	require.Equal(t, new(int64(7)), list.Rows[0].Concurrency)
	// 先经注册的 worker 读，再过期 Redis 样本；只有同一个 Observer 的读面仍有这一代。
	snap := idle.observer.Read(ctx)
	require.Equal(t, domain.InflightComplete, snap.Status())
	require.EqualValues(t, 7, snap.AccountTotal())
	mr.FastForward(6 * time.Second)
	var idleTop handler.UsersTopResponse
	get(idle, "users-top?top=1", &idleTop)
	require.Equal(t, top, idleTop)
	// b 没有热缓存。失去所有报告不展示本地数，也不妨碍准入和选号。
	get(b, "users-top", &top)
	require.Equal(t, "unavailable", string(top.InflightStatus))
	require.Empty(t, top.Users)
	acquire(b, u.ID, 1)
	reserve(b, 1)
}

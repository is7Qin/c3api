// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/inflight"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/egress"
	"github.com/is7qin/c3api/pkg/redisx"
)

func TestReentryInflight(t *testing.T) {
	ctx := t.Context()
	addr := os.Getenv("TEST_REENTRY_REDIS_ADDR")
	if addr == "" {
		t.Skip("set TEST_REENTRY_REDIS_ADDR to a dedicated empty Redis 8")
	}
	host, port, err := net.SplitHostPort(addr)
	require.True(t, err == nil && net.ParseIP(host).IsLoopback())
	p, err := strconv.ParseUint(port, 10, 16)
	require.True(t, err == nil && p != 0)
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.True(t, err == nil, "open isolated Redis")
	t.Cleanup(func() { require.NoError(t, redisx.Close(c)) })
	info, err := c.Info(ctx, "server", "clients", "keyspace").Result()
	require.True(t, err == nil && strings.Contains(info, "\nredis_version:8.") && strings.Contains(info, "\nconnected_clients:1\r\n"))
	_, dbs, ok := strings.Cut(info, "# Keyspace\r\n")
	require.True(t, ok && strings.TrimSpace(dbs) == "", "exclusive empty Redis required")

	repos, pool := newOpsPGRepos(t)
	start := func() *scheduler.Scheduler {
		s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egress.NewPool(nil)}, repos.Groups, rule.New(rule.Config{}, repos.Rules, nil, nil, nil), nil, nil, nil, nil)
		require.NoError(t, s.Start(ctx, &scheduler.CompilerSources{}))
		t.Cleanup(func() { require.NoError(t, s.Close(context.Background())) })
		require.NoError(t, s.InvalidateAllSyncCtx(ctx))
		waitFlush(t, func() bool { return s.View().DecisionView() != nil })
		return s
	}
	svc := service.New(service.Deps{Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
	group := func(name string) int64 {
		g, err := repos.CreateGroup(ctx, &domain.Group{Name: name, Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
		require.NoError(t, err)
		return g.ID
	}
	first, second := group("first"), group("second")
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "held", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	var exits []int64
	for i := range 2 {
		id, err := repos.CreateProxy(ctx, repository.ProxyCreate{ProxyFields: repository.ProxyFields{
			Name: "line-" + strconv.Itoa(i), Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 3101 + i, Enabled: true}})
		require.NoError(t, err)
		exits = append(exits, id)
	}
	add := func() (int64, int64) {
		return reentryImport(t, svc, pool, tpl.ID, first, "held", domain.CodexImportConfig{ProxyIDs: &exits})
	}
	a1, b := add()
	require.NoError(t, repos.SetAccountGroups(ctx, a1, []int64{first, second}))
	old := start()
	sel, err := old.Select(first, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, a1, sel.AccountID)
	require.NoError(t, svc.DeleteAccount(ctx, a1))
	reader := start() // only an empty root; the replacement is not even staged here
	a2, next := add()
	require.NotEqual(t, a1, a2)
	require.Equal(t, b, next)
	readSvc := service.New(service.Deps{Store: repos, Scheduler: reader, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
	ids := []string{rand.Text(), rand.Text()}
	members := func(context.Context, *redis.Client, time.Time) ([]string, error) { return ids, nil }
	watch := &deletionWatch{}
	c.AddHook(watch)
	_, server, found := strings.Cut(info, "\nrun_id:")
	runID, _, _ := strings.Cut(server, "\r\n")
	require.True(t, found && runID != "")
	owned := make(map[string]bool)
	defer func() {
		now, err := c.Info(ctx, "server").Result()
		require.True(t, err == nil && strings.Contains(now, "\nrun_id:"+runID+"\r\n"))
		for key := range owned {
			require.NoError(t, c.Del(ctx, key).Err())
		}
	}()
	// Reuse the same two source keys. Wait for each SET reply, not for key
	// existence: after a handoff a previous report may still be valid.
	check := func(name string, want int64) {
		t.Run(name, func(t *testing.T) {
			var o *inflight.Observer
			for i, s := range []*scheduler.Scheduler{old, reader} {
				key := "c3api:inflight:v2:" + ids[i]
				written := make(chan struct{})
				watch.after = func(context.Context) { close(written) }
				before := watch.calls
				o = inflight.New(c, ids[i], func(emit func(int64, int64)) bool { emit(17, 3); return true }, s.RangeInFlightAccounts, members, nil)
				require.NoError(t, o.Start(ctx))
				select {
				case <-written:
				case <-time.After(3 * time.Second):
					t.Error("report did not arrive")
				}
				require.NoError(t, o.Close(ctx))
				require.Equal(t, before+1, watch.calls)
				require.EqualValues(t, 1, c.Exists(ctx, key).Val())
				owned[key] = true
			}
			snap := o.Read(ctx)
			require.Equal(t, domain.InflightComplete, snap.Status())
			require.Equal(t, want, snap.AccountTotal())
			n, ok := snap.BindingCount(b)
			require.True(t, ok)
			require.Equal(t, want, n)
			for _, id := range []int64{a1, a2} {
				plain, ok := snap.AccountCount(id)
				require.True(t, ok)
				require.Zero(t, plain)
			}
			router := handler.New(readSvc, handler.OpsOptions{Inflight: o.Read}).Router()
			get := func(path string, dst any) {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/"+path, nil))
				require.Equal(t, http.StatusOK, rec.Code)
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), dst))
			}
			var overview handler.OverviewResponse
			get("overview", &overview)
			require.Equal(t, want, overview.Accounts.Concurrency)
			var top handler.UsersTopResponse
			get("users-top", &top)
			require.Len(t, top.Users, 1)
			require.EqualValues(t, 6, top.Users[0].Concurrency)
			var page handler.AccountListResponse
			get("accounts", &page)
			require.Equal(t, "complete", string(page.InflightStatus))
			require.Len(t, page.Rows, 1)
			require.Equal(t, &a2, page.Rows[0].ID)
			require.NotNil(t, page.Rows[0].Concurrency)
			require.Equal(t, want, *page.Rows[0].Concurrency)
		})
	}
	require.Empty(t, reader.Runtimes())
	check("reader_gap", 1)
	reentryCompile(t, reader, scheduler.RouteRefFor(first, string(domain.FormatOpenAIResponses), "m"))
	rt, ok := reader.Runtime(a2)
	require.True(t, ok)
	require.Zero(t, rt.Concurrency)
	check("separate_roots", 1)
	local, err := reader.Select(first, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer local.Handle.Release()
	require.Equal(t, a2, local.AccountID)
	check("both_held_above_configured_limit", 2)
	local.Handle.Release()
	require.NoError(t, repos.SetAccountGroups(ctx, a2, nil))
	for _, s := range []*scheduler.Scheduler{old, reader} {
		require.NoError(t, s.InvalidateAllSyncCtx(ctx))
		waitFlush(t, func() bool { return len(s.Runtimes()) == 0 })
	}
	check("unassigned_and_draining", 1)
	sel.Handle.Release()
	check("released", 0)
}

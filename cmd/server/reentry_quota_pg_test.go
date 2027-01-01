// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/discovery"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/pkg/redisx"
)

func deletionRedis8(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REENTRY_REDIS_ADDR")
	if addr == "" {
		t.Skip("set TEST_REENTRY_REDIS_ADDR to a dedicated empty Redis 8")
	}
	host, port, err := net.SplitHostPort(addr)
	require.True(t, err == nil && net.ParseIP(host).IsLoopback(), "explicit loopback required")
	p, err := strconv.ParseUint(port, 10, 16)
	require.True(t, err == nil && p != 0, "explicit port required")
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.True(t, err == nil, "open isolated Redis")
	t.Cleanup(func() { require.NoError(t, redisx.Close(c)) })
	empty := func(ctx context.Context) {
		info, err := c.Info(ctx, "server", "clients", "keyspace").Result()
		require.True(t, err == nil && strings.Contains(info, "\nredis_version:8."), "Redis 8 required")
		require.True(t, strings.Contains(info, "\nconnected_clients:1\r\n"), "exclusive client required")
		_, dbs, ok := strings.Cut(info, "# Keyspace\r\n")
		require.True(t, ok && strings.TrimSpace(dbs) == "", "empty server required")
	}
	empty(t.Context())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, c.Del(ctx, "c3api:health:epoch").Err())
		empty(ctx)
	})
	return c
}

// The fixture has a single connection user and runs no background workers.
// Run an independent edit or cancel the caller exactly after Redis replied.
type deletionWatch struct {
	calls    int
	after    func(context.Context)
	failNext bool
}

func (*deletionWatch) DialHook(next redis.DialHook) redis.DialHook { return next }
func (w *deletionWatch) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		w.calls++
		return next(ctx, cmds)
	}
}
func (w *deletionWatch) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		w.calls++
		if w.failNext {
			w.failNext = false
			return context.DeadlineExceeded
		}
		err := next(ctx, cmd)
		if err == nil && w.after != nil {
			after := w.after
			w.after = nil
			after(ctx)
		}
		return err
	}
}

// Build the real service; no listeners, provider calls or periodic workers.
func deletionService(t *testing.T, c *redis.Client) (*service.Service, *repository.Repository, *pgxpool.Pool, *healthFace) {
	t.Helper()
	ctx := t.Context()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	r, err := repository.NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.DB.DSN, cfg.Auth.JWTSecret, cfg.Proxy.MaxInflight = dsn, "test-only", 1
	pub, snap := notify.NewPublisher(pool, "delete", nil), settingssnap.New(r, nil)
	h := newHealthFace(healthDeps{cfg: cfg, rdb: c, repos: r, startupCtx: ctx, src: "delete", pub: pub, disco: discovery.New(c, "delete", nil)})
	n := newNotifyFace(nil, notifyDeps{rdb: c, repos: r, settingsSnap: snap})
	b := newBillingFace(billingDeps{cfg: cfg, rdb: c, repos: r, src: "delete", pub: pub, settingsSnap: snap,
		sched: h.sched, ruleEngine: h.ruleEngine, runtimeHealth: h.runtimeHealth, latchStore: h.latchStore, cooldown: n.cooldown, mailW: n.mailW})
	t.Cleanup(func() { require.NoError(t, b.bps.Close()) })
	require.NoError(t, h.runtimeHealth.Sync(ctx))
	return b.svc, r, pool, h
}

func addDeletionPAT(t *testing.T, svc *service.Service, r *repository.Repository, tpl int64, gid *int64, subject string, enabled *bool, created bool) *domain.Account {
	t.Helper()
	ctx := t.Context()
	item := domain.CodexPATImportItem{CodexEmail: "test@example.invalid", CodexAccountID: subject, CodexPATKey: "fixture"}
	result, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{item}, &tpl, gid, domain.CodexImportConfig{Enabled: enabled})
	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.Equal(t, 1, result.Imported+result.Updated)
	require.Equal(t, created, result.Imported == 1)
	binding, err := r.FindAccountExtByCodexKey(ctx, item.CodexEmail, subject, credential.TypeCodexPAT)
	require.NoError(t, err)
	a, err := r.GetAccount(ctx, binding.AccountID)
	require.NoError(t, err)
	return a
}

func TestReentryAutoEnablePG(t *testing.T) {
	ctx := t.Context()
	c := deletionRedis8(t)
	writer := scheduler.NewRuntimeHealth(c, "writer", nil, nil)
	require.NoError(t, writer.Sync(ctx))
	svc, r, pool, reader := deletionService(t, c)
	tpl, err := r.CreateTemplate(ctx, &domain.Template{Name: "pat", CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	w := &deletionWatch{}
	c.AddHook(w)
	for _, tc := range []struct {
		name, source string
		prior, proof bool
	}{
		{"rule", "rule", true, true}, {"clean", "", true, true},
		{"disabled", "", false, false}, {"disabled_rule", "rule", false, false},
		{"sdk", "sdk", true, false}, {"ineligible", "ineligible", true, false},
		{"empty", "null", true, false}, {"unknown", "future", true, false},
	} {
		for _, cfg := range []struct {
			name    string
			enabled *bool
			create  bool
		}{{"default", nil, true}, {"true", new(true), true}, {"false", new(false), false}} {
			t.Run(tc.name+"/"+cfg.name, func(t *testing.T) {
				add := func(created bool) *domain.Account {
					t.Helper()
					before := w.calls
					a := addDeletionPAT(t, svc, r, tpl.ID, nil, t.Name(), cfg.enabled, created)
					require.Equal(t, before, w.calls, "re-import must not read old health")
					return a
				}
				old := add(true)
				require.Equal(t, cfg.create, old.Enabled)
				_, err := pool.Exec(ctx, `UPDATE accounts SET enabled=$1,failed_at=CASE WHEN $2::text<>'' THEN $3::timestamptz END,
					failure_source=NULLIF(NULLIF($2,''),'null') WHERE id=$4`, tc.prior, tc.source, time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC), old.ID)
				require.NoError(t, err)
				live := add(false)
				require.Equal(t, old.ID, live.ID)
				require.Equal(t, tc.prior, live.Enabled)
				require.Equal(t, tc.source != "", live.FailedAt != nil)
				for generation := range 3 {
					if generation == 1 {
						require.NoError(t, svc.DeleteAccountsBatch(ctx, []int64{old.ID}))
					} else {
						require.NoError(t, svc.DeleteAccount(ctx, old.ID))
					}
					fresh := add(true)
					require.NotEqual(t, old.ID, fresh.ID)
					require.Nil(t, fresh.FailedAt)
					require.Nil(t, fresh.FailureSource)
					require.Equal(t, tc.proof && cfg.create, fresh.Enabled, "generation %d", generation+1)
					require.Equal(t, tc.proof && (generation == 0 || cfg.create), r.Client.Account.GetX(ctx, old.ID).QuotaUnblockedAtDelete)
					require.False(t, r.Client.Account.GetX(ctx, fresh.ID).QuotaUnblockedAtDelete)
					old = fresh
				}
			})
		}
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, c.Del(ctx, "c3api:health:generation", "c3api:health:quota").Err())
	})
	// The reporting replica actually retires its quota on a full reload. Whether it saw
	// an empty root before re-import must not influence the fresh account.
	for _, mode := range []string{"peer_exhausted", "expired", "unrelated_K", "local_pending", "late_after_read", "local_late_after_read"} {
		for _, gap := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/gap=%t", mode, gap), func(t *testing.T) {
				defer func() { w.after = nil; w.failNext = false }()
				group, err := r.CreateGroup(ctx, &domain.Group{Name: t.Name(), Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
				require.NoError(t, err)
				add := func() *domain.Account { return addDeletionPAT(t, svc, r, tpl.ID, &group.ID, t.Name(), new(true), true) }
				old := add()
				h := writer
				if mode == "local_pending" || mode == "local_late_after_read" {
					h = reader.runtimeHealth
				}
				s := scheduler.New(scheduler.Config{}, r.Groups, rule.New(rule.Config{}, r.Rules, nil, nil, nil), h, nil, nil, nil)
				ref := scheduler.RouteRefFor(group.ID, string(domain.FormatOpenAIResponses), "m")
				reload := func() {
					t.Helper()
					require.NoError(t, s.InvalidateAllSyncCtx(ctx))
					s.PublishDecisionForTest(ref, nil)
					s.RetryPendingQuota(ctx)
				}
				report := func(id int64) {
					t.Helper()
					s.PublishDecisionForTest(ref, &scheduler.RouteDecision{Primary: []scheduler.CompiledCandidate{{AccountID: id}}})
					sel, err := s.Select(group.ID, domain.FormatOpenAIResponses, "m")
					require.NoError(t, err)
					defer sel.Handle.Release()
					require.Equal(t, id, sel.AccountID)
					s.ReportQuota(ctx, sel, scheduler.QuotaSource(sel), group.ID, "exhausted", time.Time{})
					_, exists := h.AccountHealth(id)
					require.True(t, exists)
				}
				reload()
				rows, err := r.ReadAccountTerminations(ctx, []int64{old.ID})
				require.NoError(t, err)
				key := rows[0].QuotaKey
				field := scheduler.HealthKey{AccountID: key.AccountID, Quality: "*", Identity: key.Fingerprint, IdentityRevision: key.IdentityRevision}.String()
				const quota = "c3api:health:quota"
				calls := 1
				late := mode == "late_after_read" || mode == "local_late_after_read"
				if late {
					// Same verdict after the atomic read, before PG commit, on either replica.
					w.after = func(context.Context) { report(old.ID) }
					calls++
				} else {
					w.failNext = mode == "local_pending"
					report(old.ID)
					require.False(t, w.failNext)
					exists, err := c.HExists(ctx, quota, field).Result()
					require.NoError(t, err)
					require.Equal(t, mode != "local_pending", exists)
					switch mode {
					case "expired":
						raw, err := c.HGet(ctx, quota, field).Result()
						require.NoError(t, err)
						parts := strings.Split(raw, ":")
						parts[6], parts[12] = "1", "1" // estimate and next review; still no completion
						require.NoError(t, c.HSet(ctx, quota, field, strings.Join(parts, ":")).Err())
					case "unrelated_K":
						_, err := pool.Exec(ctx, `UPDATE accounts SET identity_revision=identity_revision+1 WHERE id=$1`, old.ID)
						require.NoError(t, err)
					}
				}
				before := w.calls
				require.NoError(t, svc.DeleteAccount(ctx, old.ID))
				require.Equal(t, calls, w.calls-before)
				if late {
					exists, err := c.HExists(ctx, quota, field).Result()
					require.NoError(t, err)
					require.True(t, exists, "late exhaustion committed, not merely pending")
				}
				if gap {
					reload()
				}
				_, blocked := h.AccountHealth(old.ID)
				require.Equal(t, !gap, blocked)
				before = w.calls
				fresh := add()
				require.Equal(t, before, w.calls)
				want := mode == "unrelated_K" || late
				require.Equal(t, want, fresh.Enabled)
				require.Equal(t, want, r.Client.Account.GetX(ctx, old.ID).QuotaUnblockedAtDelete)
				require.Nil(t, fresh.FailedAt)
				require.Nil(t, fresh.LastUsedAt)
				require.NotEqual(t, old.ID, fresh.ID)
				reload()
				_, blocked = h.AccountHealth(old.ID)
				require.False(t, blocked)
				if !fresh.Enabled {
					_, err = svc.PatchAccount(ctx, fresh.ID, repository.AccountPatch{Enabled: new(true)}, nil)
					require.NoError(t, err)
					reload()
				}
				report(fresh.ID)
			})
		}
	}
}

func TestReentryEvidenceRacePG(t *testing.T) {
	c := deletionRedis8(t)
	svc, r, pool, _ := deletionService(t, c)
	ctx := t.Context()
	group, err := r.CreateGroup(ctx, &domain.Group{Name: "race", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	tpl, err := r.CreateTemplate(ctx, &domain.Template{Name: "pat", CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	w := &deletionWatch{}
	c.AddHook(w)
	for _, mode := range []string{"config_conflict", "caller_cancel", "timeout", "success_100", "pg_failure"} {
		t.Run(mode, func(t *testing.T) {
			n := 2
			if mode == "success_100" {
				n = 100
			}
			ids := make([]int64, n)
			for i := range ids {
				ids[i] = addDeletionPAT(t, svc, r, tpl.ID, &group.ID, fmt.Sprintf("%s-%d", mode, i), nil, true).ID
			}
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			defer func() { w.after = nil }()
			w.after = func(read context.Context) {
				d, ok := read.Deadline()
				require.True(t, ok && time.Until(d) <= time.Second)
				switch mode {
				case "config_conflict":
					_, err := pool.Exec(ctx, `UPDATE accounts SET enabled=false WHERE id=$1`, ids[1])
					require.NoError(t, err)
				case "pg_failure":
					_, err := pool.Exec(ctx, `ALTER TABLE accounts ADD CONSTRAINT reject_proof CHECK (NOT quota_unblocked_at_delete) NOT VALID`)
					require.NoError(t, err)
				case "caller_cancel":
					cancel()
				case "timeout":
					<-read.Done() // hold the successful reply past the single child budget
					require.ErrorIs(t, read.Err(), context.DeadlineExceeded)
				}
			}
			before := w.calls
			err := svc.DeleteAccountsBatch(request, ids)
			require.Equal(t, 1, w.calls-before)
			require.Nil(t, w.after)
			switch mode {
			case "config_conflict":
				resp := httptest.NewRecorder()
				httpface.WriteServiceErr(resp, err)
				require.Equal(t, 409, resp.Code)
			case "pg_failure":
				require.Error(t, err)
				resp := httptest.NewRecorder()
				httpface.WriteServiceErr(resp, err)
				require.Equal(t, 500, resp.Code)
				require.NotContains(t, resp.Body.String(), "reject_proof")
			case "caller_cancel":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.NoError(t, err)
			}
			var deleted, approved, grouped int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(deleted_at),count(*) FILTER(WHERE quota_unblocked_at_delete),count(g.group_id)
				FROM accounts a LEFT JOIN account_groups g ON g.account_id=a.id WHERE a.id=ANY($1)`, ids).Scan(&deleted, &approved, &grouped))
			if mode == "success_100" || mode == "timeout" {
				require.Equal(t, n, deleted)
				require.Zero(t, grouped)
			} else {
				require.Zero(t, deleted)
				require.Equal(t, n, grouped)
			}
			if mode == "success_100" {
				require.Equal(t, n, approved)
			} else {
				require.Zero(t, approved)
			}
		})
	}
}

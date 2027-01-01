// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/invalidate"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
)

// Only the worker carries the probe marker. The negative control masks just
// the witness, not the real PG counts, locks, snapshot, or compiled selection.
type setProbe struct {
	*repository.GroupRepo
	*reentrySyncProbe
	mask bool
	full atomic.Int32
}

func (p *setProbe) CompileStalenessSnapshot(ctx context.Context) (domain.CompileStaleness, error) {
	_, _ = p.reentrySyncProbe.CompileStalenessSnapshot(ctx)
	if ctx.Err() != nil {
		return domain.CompileStaleness{}, ctx.Err()
	}
	v, err := p.GroupRepo.CompileStalenessSnapshot(ctx)
	if p.mask {
		v.AccountSetRevision = 0
	}
	return v, err
}

func (p *setProbe) LoadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	p.full.Add(1)
	return p.GroupRepo.LoadGroupsAccountsFull(ctx)
}

// Run the independent write after sampling, either just before the read
// transaction or after its first SELECT has fixed the repeatable-read snapshot.
type setReadDriver struct {
	dialect.Driver
	before, during func()
	loads          atomic.Int32 // read-only repository: one transaction per group or full load
}

func (d *setReadDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	d.loads.Add(1)
	if f := d.before; f != nil {
		d.before = nil
		f()
	}
	tx, err := d.Driver.Tx(ctx)
	if err == nil && d.during != nil {
		tx, d.during = &setReadTx{tx, d.during}, nil
	}
	return tx, err
}

type setReadTx struct {
	dialect.Tx
	write func()
}

func (tx *setReadTx) Query(ctx context.Context, q string, args, v any) error {
	err := tx.Tx.Query(ctx, q, args, v)
	if f := tx.write; err == nil && f != nil {
		tx.write = nil
		f()
	}
	return err
}

type setEvents []notify.Change

func (e *setEvents) Publish(_ context.Context, ch notify.Change) error {
	*e = append(*e, ch)
	return nil
}

func TestReentryLostNotifyPG(t *testing.T) {
	for _, clock := range []bool{false, true} {
		for _, group := range []bool{false, true} {
			t.Run(fmt.Sprintf("timeChanged=%t/group20=%t", clock, group), func(t *testing.T) {
				checkSetRefresh(t, "pending", clock, group)
			})
		}
	}
	for _, mode := range []string{"masked", "delete only", "delete event", "transfer event", "restart", "before snapshot", "during snapshot", "during group"} {
		t.Run(mode, func(t *testing.T) { checkSetRefresh(t, mode, false, mode == "masked") })
	}
}

func checkSetRefresh(t *testing.T, mode string, clock, group bool) {
	r, pool := newOpsPGRepos(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	driver := &setReadDriver{Driver: entsql.OpenDB(dialect.Postgres, db)}
	reader, err := repository.NewWithoutMigrate(ctx, driver, pool)
	require.NoError(t, err)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, q, args...)
		require.NoError(t, err)
	}
	for _, id := range []int64{10, 20} {
		g, err := r.CreateGroup(ctx, &domain.Group{Name: fmt.Sprint(id), Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
		require.NoError(t, err)
		exec(`UPDATE groups SET id=$2 WHERE id=$1`, g.ID, id)
	}
	tpl, err := r.CreateTemplate(ctx, &domain.Template{Name: "pat", CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	var events setEvents
	svc := service.New(service.Deps{Store: r, Invalidate: service.NopInvalidator{}, Publisher: &events, EmailCodeStore: testEmailCodes})
	add := func(subject string, gid int64) int64 {
		t.Helper()
		const email = "test@example.invalid"
		result, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{{CodexEmail: email, CodexAccountID: subject, CodexPATKey: "fixture"}}, &tpl.ID, &gid, domain.CodexImportConfig{})
		require.NoError(t, err)
		require.Equal(t, 1, result.Imported)
		b, err := r.FindAccountExtByCodexKey(ctx, email, subject, credential.TypeCodexPAT)
		require.NoError(t, err)
		return b.AccountID
	}
	a1, anchor := add("target", 10), add("anchor", 20)
	fixed := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	exec(`UPDATE accounts SET lifecycle_revision=20, updated_at=$2 WHERE id=$1`, anchor, fixed)
	exec(`UPDATE accounts SET updated_at=$2 WHERE id=$1`, a1, fixed.Add(-time.Hour))
	before, err := r.Groups.CompileStalenessSnapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(20), before.MaxLifecycleRevision)
	require.Equal(t, fixed.UnixNano(), before.AccountsUpdatedAtNano)

	wait := func(c <-chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-ctx.Done():
			t.Fatal("scheduler barrier timed out")
		}
	}
	var fires atomic.Int32
	var hold atomic.Bool
	entered, resume := make(chan struct{}), make(chan struct{})
	var p *setProbe
	var s *scheduler.Scheduler
	start := func() func() {
		t.Helper()
		worker, stop := context.WithCancel(ctx)
		p = &setProbe{GroupRepo: reader.Groups, mask: mode == "masked", reentrySyncProbe: &reentrySyncProbe{make(chan struct{}), make(chan struct{})}}
		s = scheduler.New(scheduler.Config{SyncInterval: time.Millisecond, StalenessProbe: p}, p, rule.New(rule.Config{}, r.Rules, nil, nil, nil), nil, nil, nil, nil)
		require.NoError(t, s.InvalidateAllSync())
		require.NoError(t, s.Start(context.WithValue(worker, p.reentrySyncProbe, true), &scheduler.CompilerSources{Prices: func() map[string]domain.ResolvedPrices {
			fires.Add(1)
			if hold.Swap(false) {
				close(entered)
				select {
				case <-resume:
				case <-worker.Done():
				}
			}
			return nil
		}}))
		wait(p.entered)
		s.RequestCompile()
		waitFlush(t, func() bool { return s.View().DecisionView() != nil })
		return func() {
			stop()
			require.NoError(t, s.Close(ctx))
		}
	}
	stop := start()
	defer func() { stop() }()
	reserve := func(want int64) {
		t.Helper()
		ref := scheduler.RouteRefFor(10, string(domain.FormatOpenAIResponses), "m")
		var route []int64
		for _, row := range s.CurrentRoutingPlan().Routes {
			if row.Ref.GroupID == ref.GroupID && row.Ref.Model == ref.Model && row.Ref.Format == ref.Format && row.Ref.OperationTag == ref.OperationTag {
				route = append(route, row.Explore.IDs...)
			}
		}
		plan, err := s.NewAttemptPlan(scheduler.AttemptPlanIdentity{RequestID: "set"}, ref, scheduler.Execution{MaxAttempts: 1}, scheduler.Eligibility{})
		if want == 0 {
			require.Empty(t, route)
			if err == nil {
				_, _, err = s.ReserveFirst(&plan, &scheduler.FirstReservation{})
			}
			require.Error(t, err)
			return
		}
		require.NoError(t, err)
		sel, attempt, err := s.ReserveFirst(&plan, &scheduler.FirstReservation{})
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.Equal(t, []int64{want}, route)
		require.Equal(t, want, attempt.AccountID)
		require.Equal(t, want, sel.AccountID)
		t.Logf("generation=%d route=%v reserved=%d", s.View().Generation(), route, sel.AccountID)
	}
	reserve(a1)
	deliver := func() {
		t.Helper()
		require.Len(t, events, 1)
		require.True(t, events[0].Templates)
		inv := invalidate.New(invalidate.Config{Window: time.Millisecond, Sched: s, Clients: &recClients2{}})
		require.NoError(t, inv.Start(ctx))
		gen := s.View().Generation()
		(&dispatcher{inv: inv}).Apply(ctx, events[0])
		waitFlush(t, func() bool { return s.View().Generation() > gen })
	}
	var a3 int64
	write := func() {
		t.Helper()
		events = nil
		require.NoError(t, svc.DeleteAccount(ctx, a1))
		if mode == "delete only" {
			return
		}
		if mode == "delete event" {
			deliver()
			reserve(0)
		}
		events = nil
		a3 = add("target", 10)
		require.NotEqual(t, a1, a3)
		require.False(t, r.Client.Account.GetX(ctx, a3).Enabled, "no quota evidence at deletion")
		if mode == "transfer event" {
			defer deliver()
		}
		// Explicit enable has its own notification; drop it in all cases.
		separate := service.New(service.Deps{Store: r, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
		_, err := separate.PatchAccount(ctx, a3, repository.AccountPatch{Enabled: new(true)}, nil)
		require.NoError(t, err)
		stamp := fixed.Add(-time.Hour)
		if clock {
			stamp = fixed.Add(time.Hour)
		}
		exec(`UPDATE accounts SET updated_at=$2 WHERE id=$1`, a3, stamp)
	}
	gen := s.View().Generation()
	switch mode {
	case "pending", "masked":
		hold.Store(true)
		require.NoError(t, s.InvalidateAllSync())
		wait(entered) // A1 full pending; no gap was observed
		write()
		if group {
			loads, full := driver.loads.Load(), p.full.Load()
			s.InvalidateGroup(20)
			require.Equal(t, loads+1, driver.loads.Load())
			if mode == "masked" {
				require.Equal(t, full, p.full.Load()) // only the unrelated group loaded
			} else {
				require.Equal(t, full+1, p.full.Load()) // one full load instead of group 20
			}
		}
		close(resume)
		waitFlush(t, func() bool { return s.View().Generation() > gen })
	case "before snapshot", "during snapshot", "during group":
		if mode == "before snapshot" {
			driver.before = write
		} else {
			driver.during = write
		}
		if mode == "during group" {
			s.InvalidateGroup(20)
		} else {
			require.NoError(t, s.InvalidateAllSync())
		}
		waitFlush(t, func() bool { return s.View().Generation() > gen })
		if mode == "before snapshot" {
			reserve(a3)
		} else {
			reserve(a1)
		}
	case "restart":
		stop()
		write()
		stop = start()
		reserve(a3)
	default:
		write()
	}
	after, err := r.Groups.CompileStalenessSnapshot(ctx)
	require.NoError(t, err)
	expected := before
	expected.AccountSetRevision++
	if mode == "delete only" {
		expected.Accounts--
		expected.Memberships--
	} else {
		expected.AccountSetRevision++
	}
	if clock {
		expected.AccountsUpdatedAtNano = fixed.Add(time.Hour).UnixNano()
	}
	require.Equal(t, expected, after)
	t.Logf("revision=%d->%d A=%d->%d", before.AccountSetRevision, after.AccountSetRevision, a1, a3)
	tick := func() {
		t.Helper()
		select {
		case p.resume <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("sync worker did not resume")
		}
		wait(p.entered)
	}
	loads := p.full.Load()
	gen = s.View().Generation()
	tick()
	if mode == "masked" || mode == "transfer event" || mode == "restart" || mode == "pending" && group {
		require.Equal(t, loads, p.full.Load())
	} else {
		require.Equal(t, loads+1, p.full.Load())
		waitFlush(t, func() bool { return s.View().Generation() > gen })
	}
	gen, loads, compile := s.View().Generation(), driver.loads.Load(), fires.Load()
	tick()
	require.Equal(t, loads, driver.loads.Load())
	require.Equal(t, compile, fires.Load())
	require.Equal(t, gen, s.View().Generation())
	if mode == "masked" {
		reserve(a1) // Nine equal hints alone miss the replacement.
	} else {
		reserve(a3)
	}
}

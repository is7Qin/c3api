// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

func takeReentry(t *testing.T, s *Scheduler, group int64, grant *admission.Signal) *Selection {
	t.Helper()
	first := FirstReservation{Grant: grant}
	sel, _, err := s.ReserveFirst(reentryPlan(t, s, group), &first)
	require.NoError(t, err)
	t.Cleanup(sel.Handle.Release)
	require.Nil(t, first.Grant)
	return sel
}

func watchReentry(t *testing.T, s *Scheduler, group int64) *admission.Ticket {
	t.Helper()
	w := admissionTicket(t)
	for pass := range 2 {
		if pass == 1 {
			w.Recheck()
		}
		_, _, err := s.ReserveFirst(reentryPlan(t, s, group), &FirstReservation{Watch: w})
		require.ErrorIs(t, err, RejectBusy)
		require.True(t, w.Armed())
	}
	return w
}

// Record the actual wire targets even if Exec fails before Redis sees them.
type reentryPipeline struct {
	onAccConcPipeline
	before func([]redis.Cmder) error
}

func (p reentryPipeline) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if cmds[0].Name() == "client" { // connection metadata, not a worker tick
			return next(ctx, cmds)
		}
		if err := p.before(cmds); err != nil {
			return err
		}
		return next(ctx, cmds)
	}
}

func TestReentryConcSync(t *testing.T) {
	t.Run("DrainThenZero", func(t *testing.T) {
		_, c := newConcTestRedis(t)
		a := reentryAccount(41, 4)
		a.Ext.BindingID = 8
		m := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}})
		s := newSched(t, m)
		w := NewConcSyncWorker(s, c, "old", nil)
		held := takeReentry(t, s, 20, nil)
		var keys []string
		var sent []int64
		c.AddHook(reentryPipeline{before: func(cmds []redis.Cmder) error {
			require.Len(t, cmds, 3, "one resource despite two groups")
			args := cmds[0].Args()
			keys = append(keys, args[1].(string))
			value, _, ok := parseConcValue(args[3].(string))
			require.True(t, ok)
			sent = append(sent, value)
			if len(sent) == 3 {
				return context.Canceled
			}
			return nil
		}})
		w.tick(t.Context())
		m.byGroup[20] = nil
		publishReentry(t, s)
		publishReentry(t, s)
		require.Empty(t, s.View().ByID())
		w.tick(t.Context())
		beforeFailedZero := s.concView.Load()
		held.Handle.Release()
		w.tick(t.Context())
		afterFailedZero, failures := s.concView.Load(), w.errs.Load()
		w.tick(t.Context())
		w.tick(t.Context()) // a successful zero needs no replay
		require.Equal(t, []int64{1, 1, 0, 0}, sent, "pipeline keys: %v", keys)
		require.EqualValues(t, 1, failures)
		require.Same(t, beforeFailedZero, afterFailedZero)
		require.Zero(t, w.errs.Load())
		for _, bindingKey := range keys {
			require.Equal(t, "c3api:conc:b:8", bindingKey)
		}
	})

	t.Run("DrainingHasNoReceiver", func(t *testing.T) {
		_, c := newConcTestRedis(t)
		m := newMemLoader(map[int64][]*domain.Account{10: {reentryAccount(41, 4)}})
		s := newSched(t, m)
		s.SetInstancesProvider(fixedN(2))
		w := NewConcSyncWorker(s, c, "self", nil)
		first := takeReentry(t, s, 10, nil)
		takeReentry(t, s, 10, nil)
		const bindingKey = "c3api:conc:b:1099511627784"
		require.NoError(t, c.HSet(t.Context(), bindingKey, "remote", "1 "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
		w.tick(t.Context())
		bound := watchReentry(t, s, 10)
		signal := &reuseByID(s, 41).capacity.availability.Signal
		publishReentry(t, s)
		require.NoError(t, c.HDel(t.Context(), bindingKey, "remote").Err())
		var other *admission.Ticket
		c.AddHook(onAccConcPipeline(func() {
			if other != nil {
				return
			}
			// An unrelated, same-numbered account gains room after collection.
			// Neither it nor the detached FIFO may receive this publication.
			template := tpl(22, domain.FormatOpenAIResponses, []string{"m"})
			m.byGroup[20] = []*domain.Account{acc(reentryBinding, template, 1)}
			publishReentry(t, s)
			takeReentry(t, s, 20, nil)
			other = watchReentry(t, s, 20)
			m.byGroup[20] = []*domain.Account{acc(reentryBinding, template, 2)}
			publishReentry(t, s)
		}))
		w.tick(t.Context())
		require.Zero(t, w.errs.Load())
		require.NotNil(t, other)
		require.Zero(t, other.Close())
		require.False(t, bound.Won(signal))
		first.Handle.Release() // a real return still lets the old waiter replan
		grant := bound.Close().Signal
		require.Same(t, signal, grant)
		_, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(domain.FormatOpenAIResponses), "m"), Execution{}, Eligibility{})
		require.Error(t, err)
		grant.Notify()
		require.False(t, signal.Pending())
	})

	for _, phase := range []string{"DuringZero", "AfterZero"} {
		t.Run(phase, func(t *testing.T) {
			const bindingKey, ordinaryKey = "c3api:conc:b:1099511627784", "c3api:conc:a:1099511627784"
			mr, c := newConcTestRedis(t)
			ordinary := acc(reentryBinding, tpl(22, domain.FormatOpenAIResponses, []string{"m"}), 4)
			s := newSched(t, newMemLoader(map[int64][]*domain.Account{10: {reentryAccount(41, 4)}, 20: {ordinary}}))
			s.SetInstancesProvider(fixedN(2))
			w := NewConcSyncWorker(s, c, "self", nil)
			held := takeReentry(t, s, 10, nil)
			for range 3 {
				takeReentry(t, s, 20, nil)
			}
			require.NoError(t, c.HSet(t.Context(), bindingKey, "remote", "1 "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
			w.tick(t.Context())
			other := watchReentry(t, s, 20)
			publishReentry(t, s)
			held.Handle.Release()
			if phase == "AfterZero" {
				w.tick(t.Context()) // still remote 1; next tick will omit this resource
			}
			require.NoError(t, c.HDel(t.Context(), bindingKey, "remote").Err())
			var one, two *admission.Ticket
			c.AddHook(onAccConcPipeline(func() {
				if one != nil {
					return
				}
				// Collected without a receiver. A new receiver fills its share
				// on the last report, then changes again before the reply.
				publishReentry(t, s, reentryAccount(7, 4))
				takeReentry(t, s, 10, nil)
				takeReentry(t, s, 10, nil)
				one, two = watchReentry(t, s, 10), watchReentry(t, s, 10)
				publishReentry(t, s, reentryAccount(3, 4))
			}))
			before := mr.CommandCount()
			w.tick(t.Context())
			require.NotNil(t, one)
			if phase == "AfterZero" {
				require.Equal(t, 3, mr.CommandCount()-before, "only the ordinary account is still reporting")
			} else {
				require.Equal(t, 6, mr.CommandCount()-before, "one final zero and one positive")
			}
			for key, want := range map[string]string{bindingKey: `^0 \d+$`, ordinaryKey: `^3 \d+$`} {
				raw, err := c.HGet(t.Context(), key, "self").Result()
				require.NoError(t, err)
				require.Regexp(t, want, raw)
			}
			require.Zero(t, other.Close())
			signal := &reuseByID(s, 3).capacity.availability.Signal
			grant := one.Close().Signal
			require.Same(t, signal, grant)
			require.EqualValues(t, 3, takeReentry(t, s, 10, grant).AccountID)
			if phase == "AfterZero" {
				grant = two.Close().Signal
				require.Same(t, signal, grant, "missing row restores the fourth slot")
				takeReentry(t, s, 10, grant)
			} else {
				require.Zero(t, two.Close(), "fresh zero still enforces strict borrowing")
			}
			_, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
			require.ErrorIs(t, err, RejectBusy)
			require.False(t, signal.Pending())
		})
	}

	for _, tc := range []struct {
		name          string
		middle, final int
	}{
		{"TightenDuringResample", 9, 7},
		{"RelaxDuringResample", 7, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newConcTestRedis(t)
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 8)})
			n := new(sampledN)
			n.v.Store(2)
			s.SetInstancesProvider(n)
			var held [7]*Selection
			for i := range held {
				held[i] = takeReentry(t, s, 10, nil)
			}
			w := NewConcSyncWorker(s, c, "self", nil)
			w.tick(t.Context()) // remote 0, seven slots; no waiters yet
			one, two := watchReentry(t, s, 10), watchReentry(t, s, 10)
			held[0].Handle.Release()
			grant := one.Close().Signal
			require.NotNil(t, grant)
			takeReentry(t, s, 10, nil) // an independent attempt took the opening
			reads := 0
			n.afterRead = func() {
				reads++
				if reads == 2 { // Full scan, then Missed's unlocked read.
					n.afterRead = nil
					w.tick(t.Context()) // another handoff forces exactly one resample
					publishReentry(t, s, reentryAccount(7, tc.middle))
					n.afterRead = func() {
						n.afterRead = nil
						publishReentry(t, s, reentryAccount(3, tc.final))
					}
				}
			}
			first := FirstReservation{Grant: grant}
			_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
			require.ErrorIs(t, err, RejectBusy)
			require.Nil(t, first.Grant)
			require.Nil(t, n.afterRead)
			require.Same(t, grant, &reuseByID(s, 3).capacity.availability.Signal)
			if tc.final == 7 {
				held[1].Handle.Release() // 6 in use: 7th cannot borrow even with remote 0
				require.False(t, two.Won(grant), "stale limit or missing binding report")
				_, _, err = s.ReserveAttempt(reentryPlan(t, s, 10))
				require.ErrorIs(t, err, RejectBusy)
				held[2].Handle.Release()
			}
			nextGrant := two.Close().Signal
			require.Same(t, grant, nextGrant)
			require.EqualValues(t, 3, takeReentry(t, s, 10, nextGrant).AccountID)
			require.False(t, grant.Pending())
		})
	}

	for _, mode := range []string{"OneInstance", "Expired", "BeforeReconcile"} {
		t.Run(mode, func(t *testing.T) {
			_, c := newConcTestRedis(t)
			s := newTestScheduler(t, []*domain.Account{reentryAccount(41, 4)})
			n := new(varN)
			n.v.Store(2)
			s.SetInstancesProvider(n)
			held := takeReentry(t, s, 10, nil)
			takeReentry(t, s, 10, nil)
			takeReentry(t, s, 10, nil)
			w := NewConcSyncWorker(s, c, "self", nil)
			w.tick(t.Context())
			one, two := watchReentry(t, s, 10), watchReentry(t, s, 10)
			held.Handle.Release()
			grant := one.Close().Signal
			require.NotNil(t, grant)
			publishReentry(t, s, reentryAccount(7, 4))
			prev := s.concView.Load()
			view := *prev
			view.accounts = cloneSnapMap(prev.accounts)
			for key, row := range view.accounts {
				row.total++ // fresh report would refuse the third slot
				if mode == "Expired" {
					row.at = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
				}
				view.accounts[key] = row
			}
			s.concView.Store(&view)
			if mode == "OneInstance" {
				n.v.Store(1)
			}
			if mode == "BeforeReconcile" {
				first := FirstReservation{Grant: grant}
				_, _, err := s.ReserveFirst(reentryPlan(t, s, 10), &first)
				require.ErrorIs(t, err, RejectBusy)
				require.Nil(t, first.Grant)
				w.reconcileAccounts(prev, &view)
				require.Zero(t, two.Close(), "old retry may not override the new report")
			} else {
				w.reconcileAccounts(prev, &view)
				second := two.Close().Signal
				require.Same(t, grant, second)
				require.EqualValues(t, 7, takeReentry(t, s, 10, grant).AccountID)
				require.EqualValues(t, 7, takeReentry(t, s, 10, second).AccountID)
				_, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
				require.ErrorIs(t, err, RejectBusy)
			}
			require.False(t, grant.Pending())
		})
	}
}

func TestReentryConcRedis8(t *testing.T) {
	addr := os.Getenv("TEST_REENTRY_REDIS_ADDR")
	if addr == "" {
		t.Skip("set TEST_REENTRY_REDIS_ADDR to a dedicated empty Redis 8")
	}
	host, port, err := net.SplitHostPort(addr)
	require.True(t, err == nil && net.ParseIP(host).IsLoopback(), "explicit loopback address required")
	p, err := strconv.ParseUint(port, 10, 16)
	require.True(t, err == nil && p != 0, "explicit port required")
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, redisx.Close(c)) })
	ctx := t.Context()
	info, err := c.Info(ctx, "server", "clients", "keyspace").Result()
	require.NoError(t, err)
	require.True(t, strings.Contains(info, "\nredis_version:8."), "Redis 8 required")
	require.True(t, strings.Contains(info, "\nconnected_clients:1\r\n"), "exclusive client required")
	_, dbs, ok := strings.Cut(info, "# Keyspace\r\n")
	require.True(t, ok && strings.TrimSpace(dbs) == "", "empty server required")
	type report struct{ key, field string }
	written := make(map[report]bool)
	calls := 0
	c.AddHook(reentryPipeline{before: func(cmds []redis.Cmder) error {
		calls++
		for _, cmd := range cmds {
			if cmd.Name() == "hset" {
				written[report{cmd.Args()[1].(string), cmd.Args()[2].(string)}] = true
			}
		}
		return nil
	}})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for r := range written {
			if err := c.HDel(ctx, r.key, r.field).Err(); err != nil {
				t.Errorf("remove test report: %v", err)
			}
		}
	})

	old, next := reentryAccount(41, 4), reentryAccount(7, 4)
	old.Ext.BindingID, next.Ext.BindingID = 8, 8
	ordinary := acc(8, tpl(22, domain.FormatOpenAIResponses, []string{"m"}), 4)
	a := newTestScheduler(t, []*domain.Account{old})
	b := newSched(t, newMemLoader(map[int64][]*domain.Account{10: {next}, 20: {ordinary}}))
	a.SetInstancesProvider(fixedN(2))
	b.SetInstancesProvider(fixedN(2))
	wa, wb := NewConcSyncWorker(a, c, "old", nil), NewConcSyncWorker(b, c, "new", nil)
	tick := func(w *AccConcSyncWorker) {
		t.Helper()
		before := calls
		w.tick(ctx)
		require.Zero(t, w.errs.Load())
		require.Equal(t, 1, calls-before)
	}
	first, last := takeReentry(t, a, 10, nil), takeReentry(t, a, 10, nil)
	for range 2 {
		takeReentry(t, b, 10, nil)
		takeReentry(t, b, 20, nil)
	}
	tick(wa)
	tick(wb)
	tick(wa)
	for _, s := range []*Scheduler{a, b} {
		_, _, err := s.ReserveAttempt(reentryPlan(t, s, 10))
		require.ErrorIs(t, err, RejectBusy, "two local plus two remote; reports: %v", written)
	}
	const bindingKey, ordinaryKey = "c3api:conc:b:8", "c3api:conc:a:8"
	require.Equal(t, map[report]bool{
		{bindingKey, "old"}: true, {bindingKey, "new"}: true, {ordinaryKey, "new"}: true,
	}, written)
	fields, err := c.HGetAll(ctx, bindingKey).Result()
	require.NoError(t, err)
	require.Len(t, fields, 2)
	for _, field := range []string{"old", "new"} {
		require.Regexp(t, `^2 \d{13}$`, fields[field])
	}
	fields, err = c.HGetAll(ctx, ordinaryKey).Result()
	require.NoError(t, err)
	require.Len(t, fields, 1)
	require.Regexp(t, `^2 \d{13}$`, fields["new"])
	require.EqualValues(t, 8, takeReentry(t, b, 20, nil).AccountID)
	other := watchReentry(t, b, 20)
	one, two := watchReentry(t, b, 10), watchReentry(t, b, 10)
	signal := &reuseByID(b, 7).capacity.availability.Signal
	publishReentry(t, a)
	first.Handle.Release()
	tick(wa)
	tick(wb)
	raw, err := c.HGet(ctx, bindingKey, "old").Result()
	require.NoError(t, err)
	require.Regexp(t, `^1 \d{13}$`, raw)
	_, _, err = b.ReserveAttempt(reentryPlan(t, b, 10))
	require.ErrorIs(t, err, RejectBusy, "remote 1 + next local 3 == 4")
	require.False(t, one.Won(signal))
	last.Handle.Release()
	before := a.concView.Load()
	failed, cancel := context.WithCancel(ctx)
	cancel()
	wa.tick(failed)
	require.EqualValues(t, 1, wa.errs.Load())
	require.Same(t, before, a.concView.Load())
	tick(wb)
	require.False(t, one.Won(signal))

	// The retry has collected its zero. Reenter, take three seats against
	// remote 2, then change the receiving account again before publication.
	var waiting *admission.Ticket
	c.AddHook(onAccConcPipeline(func() {
		if waiting != nil {
			return
		}
		middle, current := reentryAccount(42, 6), reentryAccount(43, 7)
		middle.Ext.BindingID, current.Ext.BindingID = 8, 8
		publishReentry(t, a, middle)
		for range 3 {
			takeReentry(t, a, 10, nil)
		}
		waiting = watchReentry(t, a, 10) // remote 2 + next 4 == 6
		publishReentry(t, a, current)
	}))
	tick(wa)
	require.NotNil(t, waiting)
	opened := waiting.Close().Signal
	require.Same(t, &reuseByID(a, 43).capacity.availability.Signal, opened)
	require.EqualValues(t, 43, takeReentry(t, a, 10, opened).AccountID)
	tick(wb)
	raw, err = c.HGet(ctx, bindingKey, "old").Result()
	require.NoError(t, err)
	require.Regexp(t, `^0 \d{13}$`, raw)
	grant := one.Close().Signal
	require.Same(t, signal, grant)
	tick(wb)
	require.Zero(t, two.Close(), "one opening, one outstanding offer")
	require.Zero(t, other.Close(), "an unrelated namespace cannot spend it")
	require.EqualValues(t, 7, takeReentry(t, b, 10, grant).AccountID)
	require.False(t, signal.Pending())
	tick(wa) // a later tick replaces the collected zero with the real occupancy
	raw, err = c.HGet(ctx, bindingKey, "old").Result()
	require.NoError(t, err)
	require.Regexp(t, `^4 \d{13}$`, raw)
}

func BenchmarkReentryConcSync(b *testing.B) {
	rows := make([]*domain.Account, 5000)
	for i := range rows {
		a := reentryAccount(1<<41+int64(i+1), 6) // same wire length as B, disjoint IDs
		a.Ext.BindingID += int64(i)
		rows[i] = a
	}
	s := New(testCfg(), newMemLoader(map[int64][]*domain.Account{10: rows}), newTestRuleEngine(b), nil, nil, nil, nil)
	require.NoError(b, s.reload(b.Context()))
	wireSources(s, nil, nil)
	s.compileOnce()
	s.SetInstancesProvider(fixedN(2))
	require.Len(b, s.View().static.bindings, len(rows))
	for _, a := range s.View().static.bindings {
		a.capacity.concurrency.Store(3) // share exhausted; every selection must borrow
	}
	mr, c := newConcTestRedis(b)
	calls := 0
	c.AddHook(reentryPipeline{before: func([]redis.Cmder) error { calls++; return nil }})
	w := NewConcSyncWorker(s, c, "local", nil)
	b.Run("Tick5000", func(b *testing.B) {
		w.tick(b.Context())
		require.Zero(b, w.errs.Load())
		before := calls
		b.ReportAllocs()
		for b.Loop() {
			w.tick(b.Context())
			if w.errs.Load() != 0 {
				b.Fatal("worker failed")
			}
		}
		require.Equal(b, b.N, calls-before)
		require.Len(b, s.concView.Load().accounts, len(rows))
		b.ReportMetric(float64(calls-before)/float64(b.N), "pipelines/op")
		b.ReportMetric(float64(len(rows)), "resources/op")
	})
	b.Run("Borrow5000", func(b *testing.B) {
		w.tick(b.Context())
		require.Zero(b, w.errs.Load())
		view := s.concView.Load()
		for _, a := range s.View().static.bindings {
			row := view.accounts[a.capacity.key]
			if row.total != 3 || row.selfLast != 3 {
				b.Fatal("borrow scan requires a live report for each binding")
			}
		}
		before := mr.CommandCount()
		b.ReportAllocs()
		for b.Loop() {
			sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			if err != nil {
				b.Fatal(err)
			}
			sel.Handle.Release()
		}
		require.Equal(b, before, mr.CommandCount())
		for _, row := range s.concView.Load().accounts {
			if time.Since(row.at) >= concViewStale {
				b.Fatal("borrow report expired; benchmark with a shorter benchtime")
			}
		}
	})
}

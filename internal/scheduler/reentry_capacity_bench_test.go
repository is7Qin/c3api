// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func BenchmarkReentryCapacity(b *testing.B) {
	const format = domain.FormatOpenAIResponses
	rows := make([]*domain.Account, 5000)
	for i := range rows {
		a := reentryAccount(int64(i+1), 1)
		a.Ext.BindingID += int64(i)
		rows[i] = a
	}
	s := New(testCfg(), newMemLoader(map[int64][]*domain.Account{10: rows}), newTestRuleEngine(b), nil, nil, nil, nil)
	require.NoError(b, s.reload(b.Context()))
	wireSources(s, nil, nil)
	s.compileOnce()
	require.Len(b, s.View().static.bindings, len(rows))
	b.Run("Select5000", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			sel, err := s.Select(10, format, "m")
			if err != nil {
				b.Fatal(err)
			}
			sel.Handle.Release()
		}
	})
	b.Run("Full5000", func(b *testing.B) {
		for _, resource := range s.View().static.bindings {
			resource.capacity.concurrency.Store(1)
		}
		route := RouteRefFor(10, string(format), "m")
		b.ReportAllocs()
		for b.Loop() {
			plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, route, Execution{}, Eligibility{})
			if err != nil {
				b.Fatal(err)
			}
			var scan FirstReservation
			if _, _, err := s.ReserveFirst(&plan, &scan); err != RejectBusy || !scan.Busy {
				b.Fatalf("expected a full scan, got %v", err)
			}
		}
	})
	b.Run("RapidReentry", func(b *testing.B) {
		// Whole handoff cost: hold an old lease, transfer the row to a fresh
		// ID, stage and compile, try the busy successor, release the original.
		group := []*domain.Account{reentryAccount(41, 1)}
		loader := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: group})}
		s := New(testCfg(), loader, newTestRuleEngine(b), nil, nil, nil, nil)
		require.NoError(b, s.reload(b.Context()))
		wireSources(s, nil, nil)
		s.compileOnce()
		original := s.View().static.byID[41].permit
		b.ReportAllocs()
		for b.Loop() {
			old, err := s.Select(10, format, "m")
			if err != nil {
				b.Fatal(err)
			}
			next := *group[0]
			next.ID++
			next.Ext = new(*next.Ext)
			next.Ext.AccountID = next.ID
			group[0] = &next
			if err := s.InvalidateAllSync(); err != nil {
				b.Fatal(err)
			}
			s.compileOnce()
			if _, err := s.Select(10, format, "m"); err != RejectBusy {
				b.Fatalf("expected busy successor, got %v", err)
			}
			old.Handle.Release()
		}
		require.True(b, original.closed.Load(), "first permit still open with %d current accounts", len(s.accounts.dispatch))
		require.Len(b, s.accounts.dispatch, 1)
		require.True(b, s.accounts.dispatch[group[0].ID].permit.open())
	})
}

func BenchmarkReentryGroups(b *testing.B) {
	s, l := codexBatchStageFixture(b, 10, true)
	before := s.View().static
	require.Len(b, before.bindings, 510)
	ids := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	b.ReportAllocs()
	for b.Loop() {
		l.reset()
		s.InvalidateGroups(ids)
	}
	require.Zero(b, l.fullCount())
	require.Equal(b, ids, l.groupCallsCopy())
	after := s.publisher.pending
	require.Len(b, after.bindings, 510)
	for id, a := range before.bindings {
		require.Same(b, a.capacity, after.bindings[id].capacity)
	}
	reused, created, resized := poolLedger(before.identityPools, after.identityPools)
	require.Equal(b, 510, reused)
	require.Zero(b, created)
	require.Zero(b, resized)
	b.ReportMetric(float64(reused), "reused_pools/op")
}

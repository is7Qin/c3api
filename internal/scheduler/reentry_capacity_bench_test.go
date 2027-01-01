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
	benchmarkReentryGroups(b, false)
}

// Same batch as BenchmarkReentryGroups, but separate per-group projections.
// Measure scheduler comparisons, not PG or the cost of creating the copies.
func BenchmarkReentryGroupsDistinct(b *testing.B) {
	benchmarkReentryGroups(b, true)
}

func benchmarkReentryGroups(b *testing.B, distinct bool) {
	s, l := codexBatchStageFixture(b, 10, true)
	before := s.View().static
	require.Len(b, before.bindings, 510)
	ids := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if distinct {
		for _, id := range ids {
			rows := make([]*domain.Account, len(l.byGroup[id]))
			require.Len(b, rows, 60)
			for i, a := range l.byGroup[id] {
				copy := new(*a)
				copy.Ext = new(*a.Ext)
				copy.Ext.CodexIdentity = new(*a.Ext.CodexIdentity)
				copy.Template = new(*a.Template)
				copy.Template.Models = append([]string(nil), a.Template.Models...)
				copy.Template.SupportedFormats = append([]domain.RequestFormat(nil), a.Template.SupportedFormats...)
				rows[i] = copy
				if i < 10 {
					first := l.byGroup[1][i]
					require.NotSame(b, first, copy)
					require.NotSame(b, first.Ext, copy.Ext)
					require.NotSame(b, first.Template, copy.Template)
					require.Equal(b, first, copy)
				}
			}
			l.byGroup[id] = rows
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		l.reset()
		s.InvalidateGroups(ids)
	}
	require.Zero(b, l.fullCount())
	require.Equal(b, ids, l.groupCallsCopy())
	after := s.publisher.pending
	require.NotNil(b, after)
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

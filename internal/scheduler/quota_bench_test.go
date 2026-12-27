// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

func BenchmarkQuotaHealthSelect(b *testing.B) {
	for _, name := range []string{"ready", "same_shard_other", "recovered"} {
		b.Run(name, func(b *testing.B) {
			mr := miniredis.RunT(b)
			c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
			require.NoError(b, err)
			b.Cleanup(func() { _ = redisx.Close(c) })
			h := NewRuntimeHealth(c, "quota-fixture", nil, nil)
			now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
			h.now = func() time.Time { return now }
			mr.SetTime(now)
			require.NoError(b, h.Sync(b.Context()))
			target, peer := siwcAcc(1, 1), siwcAcc(257, 1)
			peer.Template.Models = []string{"peer"}
			peer.Ext.CodexAccountID = new("ca-peer")
			loader := newMemLoader(map[int64][]*domain.Account{10: {target, peer}})
			s := New(testCfg(), loader, newTestRuleEngine(b), h, nil, nil, nil)
			require.NoError(b, s.InvalidateAllSync())
			wireSources(s, nil, nil)
			s.compileOnce()
			const format = domain.FormatOpenAIResponses
			if name != "ready" {
				a := target
				if name == "same_shard_other" {
					a = peer
				}
				model := a.Template.Models[0]
				sel, err := s.Select(10, format, model)
				require.NoError(b, err)
				require.Equal(b, a.ID, sel.AccountID)
				before := mr.CommandCount()
				s.ReportQuota(b.Context(), sel, QuotaSource(sel), 10, "usage_limit_reached", time.Time{})
				sel.Handle.Release()
				require.Greater(b, mr.CommandCount(), before)
				require.NoError(b, h.Sync(b.Context()))
				view := h.View()
				require.Len(b, view, 1)
				key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
				require.Equal(b, now.Add(10*time.Minute).UnixMilli(), view[key].ExpiresAt)
				_, err = s.Select(10, format, model)
				require.Error(b, err, "selected the suspended account")
				if name == "recovered" {
					// Complete a real review so ready selections see the retained fence.
					now = now.Add(10 * time.Minute)
					mr.SetTime(now)
					clock := s.timeNow
					s.timeNow = h.now
					plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(format), model), Execution{ApplyModelMapping: true}, Eligibility{})
					require.NoError(b, err)
					pick, attempt, err := s.ReserveFirst(&plan, &FirstReservation{Entered: now})
					require.NoError(b, err)
					check, ok := s.ClaimQuota(b.Context(), pick, attempt.QualityClassID, time.Minute)
					require.True(b, ok)
					check.Finish(b.Context(), true)
					pick.Handle.Release()
					s.timeNow = clock
					require.NoError(b, h.Sync(b.Context()))
					require.Empty(b, h.View())
				}
			}
			before := mr.CommandCount()
			b.ReportAllocs()
			for b.Loop() {
				sel, err := s.Select(10, format, "m")
				if err != nil || sel.AccountID != 1 {
					b.Fatalf("target selection failed: %v", err)
				}
				sel.Handle.Release()
			}
			require.Equal(b, before, mr.CommandCount())
		})
	}
}

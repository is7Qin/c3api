// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

var nextRoundCases = []struct {
	name        string
	bps, health bool
}{
	{"Codex", false, true}, {"CodexNoHealth", false, false},
	{"BPS", true, true}, {"BPSNoHealth", true, false},
}

func nextRoundLease(t testing.TB, bps, health bool) (*Scheduler, *Selection, *universeLoader) {
	t.Helper()
	a := reentryAccount(41, 2)
	if bps {
		a = bpsAcc(41, 2)
		a.Ext.BindingID = reentryBinding
	}
	a.Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
	u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}})}
	var h *RuntimeHealth
	if health {
		mr := miniredis.RunT(t)
		c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
		require.NoError(t, err)
		t.Cleanup(func() { _ = redisx.Close(c) })
		h = NewRuntimeHealth(c, "round", nil, nil)
		now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
		mr.SetTime(now)
		h.now = func() time.Time { return now }
		require.NoError(t, h.Sync(t.Context()))
		before := mr.CommandCount()
		t.Cleanup(func() { require.Equal(t, before, mr.CommandCount(), "local admission must not touch Redis") })
	}
	s := New(testCfg(), u, newTestRuleEngine(t), h, nil, nil, nil)
	require.NoError(t, s.InvalidateAllSync())
	wireSources(s, nil, nil)
	s.compileOnce()
	sel, err := s.Select(10, domain.FormatOpenAIResponsesWS, "m")
	require.NoError(t, err)
	t.Cleanup(sel.Handle.Release)
	return s, sel, u
}

func TestReentryAdmitNextRound(t *testing.T) {
	for _, tc := range nextRoundCases {
		t.Run(tc.name, func(t *testing.T) {
			s, sel, u := nextRoundLease(t, tc.bps, tc.health)
			check := func(in *Selection, want bool) {
				t.Helper()
				var got *QuotaOrigin
				var ok bool
				require.Zero(t, testing.AllocsPerRun(500, func() { got, ok = s.AdmitNextRound(in) }))
				require.Equal(t, want, ok)
				require.Equal(t, want && tc.health && !tc.bps, got != nil)
			}
			copyOf := *sel
			check(&copyOf, true)
			for _, handle := range []api.SelectionHandle{nil, (&Selection{}).HandleOrDetached(), (*selection)(nil), &selection{}} {
				bad := *sel
				bad.Handle = handle
				check(&bad, false)
			}
			check(nil, false)
			foreign := *sel
			foreign.AccountID++
			check(&foreign, false)
			foreign = *sel
			foreign.CredentialType = ""
			check(&foreign, false)
			other, err := s.Select(10, domain.FormatOpenAIResponsesWS, "m")
			require.NoError(t, err)
			other.Handle.Release()
			check(other, false)
			if tc.bps {
				// A changed BPS transport member is not a Codex identity change.
				u.byGroup[10][0].IdentityRevision++
				require.NoError(t, s.InvalidateAllSync())
				s.compileOnce()
				check(sel, true)
			}
			u.byGroup[10] = nil
			require.NoError(t, s.InvalidateAllSync())
			check(sel, false)
			s.compileOnce()
			check(&copyOf, false)
		})
	}
}

func BenchmarkReentryAdmitNextRound(b *testing.B) {
	for _, tc := range nextRoundCases {
		for _, mode := range []string{"allow", "deny"} {
			b.Run(tc.name+"/"+mode, func(b *testing.B) {
				s, sel, u := nextRoundLease(b, tc.bps, tc.health)
				allowed := mode == "allow"
				if !allowed {
					u.byGroup[10] = nil
					require.NoError(b, s.InvalidateAllSync())
				}
				b.ReportAllocs()
				for b.Loop() {
					origin, ok := s.AdmitNextRound(sel)
					if ok != allowed || (origin != nil) != (allowed && tc.health && !tc.bps) {
						b.Fatal("wrong dispatch authority")
					}
				}
			})
		}
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestReentrySIWCReview(t *testing.T) {
	for _, health := range []string{"unwired", "healthy"} {
		for _, change := range []string{"delete", "K", "I", "during resolve", "after grant", "rotation"} {
			t.Run(health+"/"+change, func(t *testing.T) {
				old := threeEgresses(siwcAcc(1, 3))
				old.Ext.BindingID = reentryBinding
				loader := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {old}})}
				cfg := testCfg()
				cfg.Egress = newFakeEgressPool()
				var h *RuntimeHealth
				if health == "healthy" {
					h, _, _, _ = quotaReplicas(t)
				}
				s := New(cfg, loader, nil, h, nil, nil, nil)
				wireSources(s, nil, nil)
				require.NoError(t, s.reload(t.Context()))
				s.compileOnce()
				pick := func() *Selection {
					return reserveEgress(t, s, domain.FormatOpenAIResponses, "m", Execution{HasAffinity: true, AffinityHash: 1})
				}
				sel := pick()
				ticket, ok := SIWCReviewFor(sel)
				sel.Handle.Release()
				require.True(t, ok)
				require.EqualValues(t, 8, ticket.Egress.ProxyID)
				before := s.View()
				next := threeEgresses(siwcAcc(1, 3))
				next.Ext.BindingID = old.Ext.BindingID
				switch change {
				case "K":
					next.IdentityRevision++
				case "I":
					next.Ext.CodexAccountID = new("different")
				case "rotation":
					next.Ext.CodexOAuthToken = new("rotated")
				default:
					next.ID, next.Ext.AccountID = 2, 2
				}
				stage := func() {
					loader.set(10, []*domain.Account{next})
					require.NoError(t, s.reload(t.Context()))
					require.Same(t, before, s.View())
					require.False(t, sel.Egress.Detached(), "same physical line must not mask an old grant")
				}
				if change == "during resolve" {
					s.SetSupplierAdmission(reentryPause(stage)) // after the published candidate lookup
					require.Nil(t, s.SIWCReviewEgress(ticket))
					s.SetSupplierAdmission(nil)
				} else {
					granted := s.SIWCReviewEgress(ticket)
					require.Same(t, sel.Egress, granted)
					stage()
					if change == "rotation" {
						require.Same(t, granted, s.SIWCReviewEgress(ticket))
					} else if change != "after grant" {
						require.Nil(t, s.SIWCReviewEgress(ticket))
					}
				}
				s.compileOnce()
				if change != "rotation" {
					require.False(t, ticket.MatchesAccount(next))
					require.Nil(t, s.SIWCReviewEgress(ticket), "a late result cannot be attributed to the successor")
				}
				fresh := pick()
				defer fresh.Handle.Release()
				require.Equal(t, next.ID, fresh.AccountID)
				require.Same(t, sel.Egress, fresh.Egress)
				current, ok := SIWCReviewFor(fresh)
				require.True(t, ok)
				require.Same(t, fresh.Egress, s.SIWCReviewEgress(current))
			})
		}
	}
}

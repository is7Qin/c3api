// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// Static-only fixtures deliberately have no managed transport table.
func buildSnapshots(m map[int64][]*domain.Account, old map[int64]*accountSnapshot, pool EgressPool, digests *templateDigestCache) (map[int64]*groupSnapshot, map[int64]*accountSnapshot, error) {
	return new(accountRuntime).buildSnapshots(m, old, pool, digests)
}

func managedBPSLease(t testing.TB, format domain.RequestFormat) (*Scheduler, *Selection, *universeLoader) {
	t.Helper()
	a := threeEgresses(bpsAcc(1, 4))
	a.Template.SupportedFormats = []domain.RequestFormat{format}
	a.IdentityRevision, a.FailureEpoch, a.BPSAuthEpoch = 9, 6, 4
	a.Ext.BindingID = reentryBinding
	a.Ext.CodexAccountID, a.Ext.CodexOAuthToken, a.Ext.CodexOAuthRefreshToken = new("test"), new("test-at"), new("test-rt")
	a.Ext.CodexOAuthExpiresAt = new(time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC))
	l := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}})}
	cfg := testCfg()
	cfg.Egress, cfg.ClientResources = newFakeEgressPool(), newRecordingResources()
	s := New(cfg, l, newTestRuleEngine(t), nil, nil, nil, nil)
	require.NoError(t, s.InvalidateAllSync())
	wireSources(s, nil, nil)
	s.compileOnce()
	sel, err := s.Select(10, format, "m")
	require.NoError(t, err)
	t.Cleanup(sel.Handle.Release)
	return s, sel, l
}

func TestReentryBPSLoan(t *testing.T) {
	require.Nil(t, BPSLoanFor(nil))
	require.Nil(t, BPSLoanFor(&Selection{}))
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		t.Run(string(format), func(t *testing.T) {
			s, sel, l := managedBPSLease(t, format)
			cred := sel.Handle.Credential()
			cred.OAuthExpiresAt = new(*cred.OAuthExpiresAt)
			copyOf := *sel
			copyOf.Egress = s.cfg.Egress.Direct()
			loan := BPSLoanFor(&copyOf)
			require.Same(t, loan, sel.Handle)
			m, gen, ok := loan.BPSReservation()
			require.True(t, ok)
			require.Equal(t, uint64(1), gen)
			require.False(t, loan.MatchesBPS(cred, copyOf.Egress))
			require.False(t, loan.MatchesBPS(cred, nil))
			for _, change := range []func(*domain.AccountCredential){
				func(c *domain.AccountCredential) { c.AccountID++ },
				func(c *domain.AccountCredential) { c.IdentityRevision++ },
				func(c *domain.AccountCredential) { c.FailureEpoch++ },
				func(c *domain.AccountCredential) { c.BPSAuthEpoch++ },
				func(c *domain.AccountCredential) { c.CredentialType = "" },
				func(c *domain.AccountCredential) { c.OAuthExpiresAt = nil },
				func(c *domain.AccountCredential) { c.OAuthExpiresAt = new(c.OAuthExpiresAt.Add(time.Second)) },
				func(c *domain.AccountCredential) { c.BPSProfile = append(c.BPSProfile, ' ') },
			} {
				bad := cred
				change(&bad)
				require.False(t, loan.MatchesBPS(bad, sel.Egress))
			}
			for _, draining := range []bool{false, true} {
				if draining {
					l.set(10, nil)
					require.NoError(t, s.InvalidateAllSync())
				}
				require.Equal(t, draining, m.Closed())
				require.Zero(t, testing.AllocsPerRun(1000, func() {
					view := BPSLoanFor(&copyOf)
					member, frozen, live := view.BPSReservation()
					if !live || member != m || frozen != gen || !view.MatchesBPS(cred, sel.Egress) {
						t.Fatal("projection lost the original lease")
					}
				}))
			}
			copyOf.Handle.Release()
			_, _, ok = BPSLoanFor(sel).BPSReservation()
			require.False(t, ok)
			require.False(t, loan.MatchesBPS(cred, sel.Egress))
			require.Zero(t, m.(*bpsMember).refs.Load())
		})
	}
}

func TestReentryBPSRetireOvertake(t *testing.T) {
	s, l, table := publicationFixture(t)
	old := s.accounts.universe[1].member
	l.set(10, []*domain.Account{threeEgresses(bpsAcc(1, 4))})
	pending := stagePublication(t, s) // stalled before install, no dropped account ID
	gen := pending.config.gen
	require.True(t, old.Closed())
	s.backstopTick(t.Context())
	require.Equal(t, gen+1, s.accounts.applied, "quiet batch must carry outstanding retirement")
	require.Equal(t, []domain.BPSMember{old}, table.batch(1).RetireMembers)
	require.Empty(t, s.accounts.draining)
	table.status = domain.ResourceSuperseded
	pending.run()
	s.compileOnce()
	requirePublishedBPS(t, s, 1, gen)
	s.backstopTick(t.Context())
	require.Equal(t, gen+1, s.accounts.gen, "acknowledged diff must not be reissued")
}

func TestReentryBPSRetireRetry(t *testing.T) {
	s, l, table := publicationFixture(t)
	old := s.accounts.universe[1].member
	l.set(10, nil)
	drop := stagePublication(t, s)
	require.Equal(t, []domain.BPSMember{old}, drop.config.batch.RetireMembers, "zero holds: immediately eligible")
	l.set(10, []*domain.Account{bpsAcc(1, 4)})
	readd := stagePublication(t, s)
	readded := s.accounts.universe[1].member
	require.NotSame(t, old, readded)
	require.Equal(t, []domain.BPSMember{old}, readd.config.batch.RetireMembers)
	table.status = domain.ResourceFailed
	readd.run()
	table.status = domain.ResourceInstalled
	drop.run() // late success cannot discharge the new batch
	require.Len(t, s.accounts.draining, 1)
	s.backstopTick(t.Context())
	require.Equal(t, []domain.BPSMember{old}, table.batch(table.count()-1).RetireMembers)
	require.Same(t, readded, s.accounts.universe[1].member)
	require.Empty(t, s.accounts.draining)
}

func BenchmarkReentryBPSLoan(b *testing.B) {
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		s, sel, l := managedBPSLease(b, format)
		cred := sel.Handle.Credential()
		b.Run(string(format)+"/SelectRelease", func(b *testing.B) {
			for b.Loop() {
				lease, err := s.Select(10, format, "m")
				if err != nil {
					b.Fatal(err)
				}
				lease.Handle.Release()
			}
		})
		b.Run(string(format)+"/Project", func(b *testing.B) {
			for b.Loop() {
				if BPSLoanFor(sel) == nil {
					b.Fatal("no loan")
				}
			}
		})
		for _, stage := range []string{"Match", "Draining"} {
			if stage == "Draining" {
				l.set(10, nil)
				require.NoError(b, s.InvalidateAllSync())
			}
			b.Run(string(format)+"/"+stage, func(b *testing.B) {
				for b.Loop() {
					loan := BPSLoanFor(sel)
					if _, _, live := loan.BPSReservation(); !live || !loan.MatchesBPS(cred, sel.Egress) {
						b.Fatal("lost loan")
					}
				}
			})
		}
	}
}

func TestReentryBPSRetire(t *testing.T) {
	s, l, table := publicationFixture(t)
	a := threeEgresses(bpsAcc(1, 4))
	l.set(10, []*domain.Account{a})
	l.set(30, []*domain.Account{a})
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
	member := func() *bpsMember {
		t.Helper()
		d, ok := retainedDirective(table.batch(table.count()-1), 1)
		require.True(t, ok)
		require.NotNil(t, d.Member)
		return d.Member.(*bpsMember)
	}
	old := member()
	require.Same(t, s.View().static.byID[1].member, old)
	one, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer one.Handle.Release()
	two, err := s.Select(30, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer two.Handle.Release()
	require.EqualValues(t, 2, old.refs.Load())
	l.set(10, nil)
	s.InvalidateGroup(10)
	require.Same(t, old, member())
	l.set(30, nil)
	l.setUngrouped([]*domain.Account{a})
	require.NoError(t, s.InvalidateAllSync())
	require.Same(t, old, member())
	s.compileOnce()
	l.setUngrouped(nil)
	require.NoError(t, s.InvalidateAllSync())
	require.True(t, old.Closed())
	s.compileOnce()
	one.Handle.Release()
	one.Handle.Release()
	require.EqualValues(t, 1, old.refs.Load())
	before := table.count()
	s.backstopTick(t.Context())
	require.Equal(t, before, table.count(), "no work while occupied")
	require.Equal(t, 3, s.cfg.Egress.Size(), "keep all original exits until the last lease returns")
	two.Handle.Release()
	require.Zero(t, old.refs.Load())
	require.Equal(t, 3, s.cfg.Egress.Size(), "Release must not detach")
	s.backstopTick(t.Context())
	require.Equal(t, before+1, table.count())
	require.Equal(t, []domain.BPSMember{old}, table.batch(before).RetireMembers)
	require.Zero(t, s.cfg.Egress.Size())
	require.Empty(t, s.accounts.draining)
	s.backstopTick(t.Context())
	require.Equal(t, before+1, table.count(), "quiet after acknowledgement")
	l.set(10, []*domain.Account{a})
	require.NoError(t, s.InvalidateAllSync())
	require.NotSame(t, old, member())
}

func TestReentryBPSReserveHandoff(t *testing.T) {
	for _, when := range []string{"before_capacity", "after_cas"} {
		t.Run(when, func(t *testing.T) {
			s, l, _ := publicationFixture(t)
			before := s.View()
			leaf := before.static.byID[1]
			change := func() {
				s.reserveHook = nil
				l.set(10, []*domain.Account{threeEgresses(bpsAcc(1, 4))})
				s.InvalidateGroup(10)
			}
			if when == "before_capacity" {
				change()
				s.reserveHook = func() { t.Fatal("closed transport entered capacity competition") }
			} else {
				s.reserveHook = change
			}
			sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			if sel != nil {
				sel.Handle.Release()
			}
			require.Error(t, err, "new lease obtained on a displaced transport before compile")
			require.Same(t, before, s.View())
			require.True(t, leaf.permit.open(), "egress changes alone cannot revoke WS dispatch")
			require.Zero(t, leaf.capacity.concurrency.Load())
			require.Zero(t, leaf.member.refs.Load())
			require.Nil(t, leaf.runtime.lastUsed())
		})
	}
}

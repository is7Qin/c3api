// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/loadport"
)

// The other connection's exhaustion write has published pending, but has not
// reached Redis. Removing that barrier must not reopen the old routing pair.
func TestReentryDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retire bool
	}{
		{"deleted", true}, {"higher K", true}, {"higher K outside groups", true}, {"same K different I", true},
		{"unchanged", false}, {"ungrouped", false}, {"partial", false}, {"damaged", false},
		{"lower K", false}, {"invalid fingerprint", false}, {"recovered E", false}, {"rotation", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, writer, a, _, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
			other, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer other.Handle.Release()
			pick := other.Handle.(*selection)
			require.EqualValues(t, 2, pick.lease.acc.capacity.concurrency.Load())
			key := pick.quotaKey()
			published := s.View()
			u := &quotaUniverse{universeLoader: &universeLoader{memLoader: s.loader.(*memLoader)}}
			s.loader = u
			paused := false
			s.health.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
				return func(ctx context.Context, cmd redis.Cmder) error {
					if cmd.Name() != "eval" || cmd.Args()[1] != healthQuotaLua || paused {
						return next(ctx, cmd)
					}
					paused = true
					_, ok := s.AdmitNextRound(other)
					require.False(t, ok)
					_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
					require.ErrorIs(t, err, RejectHealth)
					_, candidate := s.quotaCandidate(key, pick.failureEpoch(), pick.TemplateID)
					require.Same(t, pick.lease.frozen, candidate)

					switch tc.name {
					case "higher K":
						a.IdentityRevision++
					case "same K different I":
						a.Ext = codexExt("other-installation")
					case "lower K":
						a.IdentityRevision--
					case "invalid fingerprint":
						a.IdentityRevision++
						a.BaseURL = new("://invalid")
					case "recovered E":
						a.FailureEpoch++
					case "rotation":
						ext := *a.Ext
						ext.CodexOAuthRefreshToken = new("rotated")
						a.Ext = &ext
					case "deleted", "partial", "damaged", "ungrouped", "higher K outside groups":
						u.byGroup = map[int64][]*domain.Account{10: {}, 20: {}}
						switch tc.name {
						case "partial":
							s.loader = u.memLoader
						case "damaged":
							u.damaged = []loadport.ExtCredentialMismatch{{AccountID: a.ID}}
						case "higher K outside groups":
							a.IdentityRevision++
							fallthrough
						case "ungrouped":
							u.ungrouped = []*domain.Account{a}
						}
					}
					if tc.retire {
						stageWhileQuotaHeld(t, s, pick, key)
					} else {
						require.NoError(t, s.reload(t.Context()))
					}
					require.Same(t, published, s.View())
					row, _ := s.health.view.Load().lookup(key)
					require.Equal(t, tc.retire, row.pending == nil)
					_, origin := s.health.reservationHealth(key, pick.failureEpoch(), time.Time{})
					require.Equal(t, tc.retire, origin != nil)
					// Resume the earlier quotaCandidate decision at the real final
					// gate, then exercise two whole calls in the same window.
					resumed, allowed := pick.dispatchOrigin(origin)
					require.False(t, allowed)
					require.Nil(t, resumed)
					reserved, err := s.Select(10, domain.FormatOpenAIResponses, "m")
					if reserved != nil {
						reserved.Handle.Release()
					}
					require.Error(t, err, "pending retired before the old pair was replaced")
					require.Nil(t, reserved)
					_, ok = s.AdmitNextRound(other)
					require.False(t, ok)
					require.NoError(t, next(ctx, cmd))
					return nil
				}
			}))
			s.ReportQuota(t.Context(), writer, QuotaSource(writer), 20, "usage_limit_reached", time.Time{})
			require.True(t, paused)
		})
	}
}

// Pin the last writer of the pending row. Revocation must already be visible
// while that row is still intact; checking only after reload misses the order.
func stageWhileQuotaHeld(t *testing.T, s *Scheduler, pick *selection, key HealthKey) {
	t.Helper()
	ctx, done := t.Context(), make(chan error, 1)
	s.health.publishMu.Lock()
	go func() { done <- s.reload(ctx) }()
	defer func() {
		s.health.publishMu.Unlock()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("reload failed to finish after quota retirement was released")
		}
	}()
	require.Eventually(t, func() bool { return !pick.dispatchOpen() }, 3*time.Second, time.Millisecond)
	row, _ := s.health.view.Load().lookup(key)
	require.NotNil(t, row.pending)
}

func TestReentryDispatchOrigin(t *testing.T) {
	for _, phase := range []string{"deleted", "released", "group K", "group I", "ungrouped K", "ungrouped I", "rotation", "ordinary OPEN", "ordinary 429", "recovery", "partial", "rejected batch"} {
		t.Run(phase, func(t *testing.T) {
			s, sel, a, _, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
			ctx := t.Context()
			pick := sel.Handle.(*selection)
			key := pick.quotaKey()
			u := &quotaUniverse{universeLoader: &universeLoader{memLoader: s.loader.(*memLoader)}}
			s.loader = u
			published := s.View()
			_, candidate := s.quotaCandidate(key, pick.failureEpoch(), pick.TemplateID)
			require.Same(t, pick.lease.frozen, candidate)
			_, origin := s.health.reservationHealth(key, pick.failureEpoch(), time.Time{})
			require.NotNil(t, origin)
			_, before := pick.dispatchOrigin(origin)
			require.True(t, before)
			allow := false
			switch phase {
			case "released":
				sel.Handle.Release()
			case "group K", "group I", "rotation":
				if phase == "group K" {
					a.IdentityRevision++
				} else if phase == "group I" {
					a.Ext = codexExt("replacement")
				} else {
					ext := *a.Ext
					ext.CodexOAuthRefreshToken = new("rotated")
					a.Ext = &ext
					allow = true
				}
				s.InvalidateGroup(10)
			case "ordinary OPEN", "ordinary 429", "recovery":
				state := StateOPEN
				if phase == "ordinary 429" {
					state = StateRetryAfter
				}
				_, err := s.health.Throttle(ctx, key, state, time.Minute)
				require.NoError(t, err)
				if phase == "recovery" {
					_, err = s.health.ClearAccount(ctx, a.ID)
					require.NoError(t, err)
					a.FailureEpoch++
					require.NoError(t, s.reload(ctx))
				}
				allow = true
			default:
				u.byGroup = map[int64][]*domain.Account{10: {}, 20: {}}
				switch phase {
				case "ungrouped K", "ungrouped I":
					if phase == "ungrouped K" {
						a.IdentityRevision++
					} else {
						a.Ext = codexExt("replacement")
					}
					u.ungrouped = []*domain.Account{a}
				case "partial":
					s.loader, allow = u.memLoader, true
				case "rejected batch":
					bad := reentryAccount(50, 1)
					bad.ProxyID = new(int64(1))
					u.ungrouped, allow = []*domain.Account{bad}, true
				}
				err := s.reload(ctx)
				if phase == "rejected batch" {
					require.ErrorIs(t, err, ErrEgressNotWired)
				} else {
					require.NoError(t, err)
				}
			}
			require.Same(t, published, s.View())
			// Resume after the origin read without reloading either input.
			resumed, ok := pick.dispatchOrigin(origin)
			require.Equal(t, allow, ok)
			require.Equal(t, allow, resumed != nil)
			next, ok := s.AdmitNextRound(sel)
			require.Equal(t, allow, ok)
			require.Equal(t, allow, next != nil)
			if phase == "recovery" {
				require.NotSame(t, origin, next)
			}
			if phase == "group K" || phase == "group I" || phase == "rotation" {
				s.compileOnce()
				fresh, err := s.Select(20, domain.FormatOpenAIResponses, "m")
				require.NoError(t, err)
				defer fresh.Handle.Release()
				_, ok = s.AdmitNextRound(fresh)
				require.True(t, ok)
				_, ok = s.AdmitNextRound(sel)
				require.Equal(t, allow, ok)
			}
		})
	}
}

func TestReentryDispatchEvidence(t *testing.T) {
	for _, phase := range []string{"older K", "missing K", "bad row", "bad row then older K", "replaced I", "ungrouped", "partial"} {
		t.Run(phase, func(t *testing.T) {
			s, old, a, _, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
			ctx := t.Context()
			u := &quotaUniverse{universeLoader: &universeLoader{memLoader: s.loader.(*memLoader)}}
			s.loader = u
			before := s.View()
			original := *a
			switch phase {
			case "bad row", "bad row then older K":
				u.damaged = []loadport.ExtCredentialMismatch{{AccountID: a.ID}}
				u.byGroup = map[int64][]*domain.Account{10: {}, 20: {}}
			case "ungrouped", "partial":
				require.True(t, s.TryLatch(a.ID, old.CandidateFingerprint, a.IdentityRevision))
				u.byGroup = map[int64][]*domain.Account{10: {}, 20: {}}
				if phase == "ungrouped" {
					u.ungrouped = []*domain.Account{a}
				} else {
					s.loader = u.memLoader
				}
			default:
				require.True(t, s.TryLatch(a.ID, old.CandidateFingerprint, a.IdentityRevision))
				a.Ext = codexExt("replacement")
				if phase == "older K" {
					a.IdentityRevision--
				} else if phase == "missing K" {
					a.IdentityRevision = 0
				}
			}
			require.NoError(t, s.reload(ctx))
			require.Same(t, before, s.View())
			_, ok := s.AdmitNextRound(old)
			require.False(t, ok, "untrusted identity must not release a latched account")
			_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.Error(t, err)
			s.compileOnce()
			if phase == "ungrouped" || phase == "partial" {
				require.True(t, s.IsLatched(a.ID))
				// Actual deletion is still detectable without a prior routing leaf.
				s.loader, u.ungrouped = u, nil
				require.NoError(t, s.reload(ctx))
				require.False(t, s.IsLatched(a.ID))
				require.False(t, old.Handle.(*selection).dispatchOpen())
				return
			}
			if phase == "bad row then older K" {
				u.damaged = nil
				a.IdentityRevision--
				u.byGroup[10] = []*domain.Account{a}
				require.NoError(t, s.reload(ctx))
				s.compileOnce()
			}
			if phase == "older K" || phase == "missing K" || phase == "bad row then older K" {
				_, err = s.Select(10, domain.FormatOpenAIResponses, "m")
				require.Error(t, err, "cannot issue a lease on weaker evidence")
				return
			}
			// A later good row can receive new business but must not restore
			// the lease from before the isolation or identity switch.
			u.damaged = nil
			u.byGroup[10] = []*domain.Account{&original}
			u.byGroup[20] = []*domain.Account{&original}
			require.NoError(t, s.reload(ctx))
			s.compileOnce()
			fresh, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer fresh.Handle.Release()
			_, ok = s.AdmitNextRound(fresh)
			require.True(t, ok)
			_, ok = s.AdmitNextRound(old)
			require.False(t, ok)
		})
	}
}

func TestReentryDispatchInvalidAdvance(t *testing.T) {
	s, old, a, _, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
	ctx := t.Context()
	key := old.Handle.(*selection).quotaKey()
	_, err := s.health.Throttle(ctx, key, StateOPEN, time.Hour)
	require.NoError(t, err)
	_, err = s.Select(10, domain.FormatOpenAIResponses, "m")
	require.ErrorIs(t, err, RejectHealth)
	s.loader = &universeLoader{memLoader: s.loader.(*memLoader)}
	a.IdentityRevision++
	a.BaseURL = new("://invalid")
	require.NoError(t, s.reload(ctx))
	_, err = s.Select(10, domain.FormatOpenAIResponses, "m")
	require.ErrorIs(t, err, RejectHealth, "a missing fingerprint cannot retire the old OPEN")
	_, allowed := s.AdmitNextRound(old)
	require.True(t, allowed, "the existing connection ignores ordinary OPEN")
}

func TestReentryDispatchWeakStatus(t *testing.T) {
	for _, load := range []string{"full", "group"} {
		t.Run(load, func(t *testing.T) {
			s, old, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			published := s.View()
			s.FailAccount(a.ID)
			_, allowed := s.AdmitNextRound(old)
			require.False(t, allowed)
			a.IdentityRevision--
			if load == "group" {
				s.InvalidateGroup(10)
			} else {
				s.loader = &universeLoader{memLoader: s.loader.(*memLoader)}
				require.NoError(t, s.reload(t.Context()))
			}
			require.Same(t, published, s.View())
			_, allowed = s.AdmitNextRound(old)
			require.False(t, allowed, "a weaker row is not a recovery of the old account")
			s.compileOnce()
			_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.Error(t, err)
			a.IdentityRevision++
			a.FailureEpoch++
			s.InvalidateGroup(10)
			s.compileOnce()
			fresh, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			fresh.Handle.Release()
		})
	}
}

func TestReentryDispatchLease(t *testing.T) {
	for _, ch := range []string{"codex", "bps"} {
		t.Run(ch, func(t *testing.T) {
			a := reentryAccount(41, 4)
			if ch == "bps" {
				a = bpsAcc(41, 4)
				a.Ext.BindingID = reentryBinding
			}
			u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}})}
			cfg := testCfg()
			cfg.Egress = newFakeEgressPool()
			s := newSchedWithCfg(t, cfg, u) // no runtime health
			ctx := t.Context()
			lease := func() *Selection {
				sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
				require.NoError(t, err)
				t.Cleanup(sel.Handle.Release)
				return sel
			}
			old := lease()
			check := func(sel *Selection, want bool) {
				t.Helper()
				origin, ok := s.AdmitNextRound(sel)
				require.Nil(t, origin)
				require.Equal(t, want, ok)
			}
			check(old, true)
			u.byGroup[20] = nil
			s.InvalidateGroup(20) // only remove a membership edge
			s.compileOnce()
			stripped := lease()
			a.MaxConcurrency++
			if ch == "bps" {
				a.IdentityRevision++
				a.FailureEpoch++
				a.BPSAuthEpoch++
				a.Proxy = egressTestProxy()
				a.ProxyID = new(a.Proxy.ID)
			}
			s.InvalidateGroup(10)
			s.compileOnce()
			replaced := lease()
			u.byGroup[10], u.ungrouped = nil, []*domain.Account{a}
			a.ProxyID, a.Proxy = new(int64(1)), nil // skipped egress is not a deletion
			require.NoError(t, s.reload(ctx))
			s.compileOnce()
			check(old, true)
			a.ProxyID = nil
			u.byGroup[10], u.ungrouped = []*domain.Account{a}, nil
			s.InvalidateGroup(10)
			s.compileOnce()
			rejoined := lease()
			leases := []*Selection{old, stripped, replaced, rejoined}
			for _, sel := range leases {
				check(sel, true)
			}
			published := s.View()
			u.byGroup[10], u.ungrouped = nil, []*domain.Account{a}
			require.NoError(t, s.reload(ctx)) // pending has already lost the last edge
			check(old, true)
			u.ungrouped = nil
			require.NoError(t, s.reload(ctx))
			for _, sel := range leases {
				check(sel, false)
			}
			s.compiler = &failCompiler{err: context.DeadlineExceeded}
			s.compileOnce()
			require.True(t, s.publisher.retryCompile)
			next := *a
			ext := *a.Ext
			next.ID, ext.AccountID, next.Ext = 42, 42, &ext
			u.byGroup[10] = []*domain.Account{&next}
			s.InvalidateGroup(10)
			require.Same(t, published, s.View())
			check(old, false)
			_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.ErrorIs(t, err, RejectStale)
			s.compiler = NewRoutingCompiler()
			s.compileOnce()
			fresh := lease()
			require.EqualValues(t, 42, fresh.AccountID)
			check(fresh, true)
			for _, sel := range leases {
				check(sel, false)
				sel.Handle.Release()
			}
			fresh.Handle.Release()
			check(fresh, false)
			require.Zero(t, reuseByID(s, 42).capacity.concurrency.Load())
		})
	}
}

// Record the reads after losing the last edge, not the setup full loads.
type dispatchReads struct {
	*universeLoader
	groups []int64
	full   []time.Time
}

func (r *dispatchReads) LoadGroupAccounts(ctx context.Context, gid int64) ([]*domain.Account, error) {
	r.groups = append(r.groups, gid)
	return r.universeLoader.LoadGroupAccounts(ctx, gid)
}

func (r *dispatchReads) LoadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	deadline, _ := ctx.Deadline()
	r.full = append(r.full, deadline)
	return r.universeLoader.LoadGroupsAccountsFull(ctx)
}

func TestReentryDispatchBindingHandoff(t *testing.T) {
	for _, phase := range []string{"pending", "published BPS", "full failed", "full conflict", "parse failed"} {
		t.Run(phase, func(t *testing.T) {
			a := reentryAccount(41, 2)
			if phase == "published BPS" {
				a = bpsAcc(41, 2)
				a.Ext.BindingID = reentryBinding
			}
			u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}, 20: nil})}
			probe := &fakeStalenessSource{snap: domain.CompileStaleness{AccountSetRevision: 11}}
			cfg := testCfg()
			cfg.StalenessProbe = probe
			s := newSchedWithCfg(t, cfg, u) // no health: only the original dispatch permission can stop a successor
			old, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer old.Handle.Release()
			u.byGroup[10], u.ungrouped = nil, []*domain.Account{a}
			require.NoError(t, s.reload(t.Context()))
			if phase == "published BPS" {
				s.compileOnce()
				require.Empty(t, s.View().ByID())
			}
			_, allowed := s.AdmitNextRound(old)
			require.True(t, allowed)
			published, pending, gen := s.View(), s.publisher.pending, s.accounts.gen
			reads := &dispatchReads{universeLoader: u}
			s.loader = reads
			read := s.stalenessProbe
			var deadline time.Time
			s.stalenessProbe = func(ctx context.Context) (compileProbeCounts, error) {
				sample, err := read(ctx)
				require.True(t, deadline.IsZero(), "must not resample after the group read")
				deadline, _ = ctx.Deadline()
				// Commit between the sample and the group-20 snapshot, without
				// an intervening full scan that confirms deletion of A.
				next, ext := *a, *a.Ext
				next.ID, ext.AccountID, next.Ext, next.MaxConcurrency = 42, 42, &ext, 1
				probe.snap.AccountSetRevision++
				u.byGroup[20], u.ungrouped = []*domain.Account{&next}, nil
				switch phase {
				case "full failed":
					u.loadErr = context.DeadlineExceeded
				case "full conflict":
					u.ungrouped = []*domain.Account{a}
				case "parse failed":
					bad := reentryAccount(43, 1)
					bad.Ext.BindingID, bad.ProxyID = 17, new(int64(1))
					u.ungrouped = []*domain.Account{bad}
				}
				return sample, err
			}
			s.InvalidateGroup(20)
			s.stalenessProbe = read
			require.Equal(t, []int64{20}, reads.groups)
			require.False(t, deadline.IsZero())
			rejected := phase != "pending" && phase != "published BPS"
			if rejected {
				require.Same(t, pending, s.publisher.pending)
				require.Equal(t, gen, s.accounts.gen)
				require.Equal(t, phase != "parse failed", s.reloadRequired)
				_, allowed = s.AdmitNextRound(old)
				require.True(t, allowed, "rejected full input must not revoke the original lease")
				require.Equal(t, []time.Time{deadline}, reads.full)
				u.loadErr, u.ungrouped = nil, nil
				s.InvalidateGroup(20) // retry now sees the new revision
				require.Len(t, reads.full, 2)
				require.True(t, s.publisher.pending.covers(12))
			}
			require.Same(t, published, s.View())
			require.False(t, s.reloadRequired)
			if phase != "published BPS" {
				spare, err := s.Select(10, domain.FormatOpenAIResponses, "m")
				if spare != nil {
					spare.Handle.Release()
				}
				require.ErrorIs(t, err, RejectStale, "the old route still has one free slot")
			}
			_, allowed = s.AdmitNextRound(old)
			require.False(t, allowed, "the new owner was accepted but its routes are not yet published")
			if !rejected {
				require.Equal(t, []time.Time{deadline}, reads.full)
				require.True(t, s.publisher.pending.covers(11), "only the pre-read sample is proven")
			}
			s.compileOnce()
			_, allowed = s.AdmitNextRound(old)
			require.False(t, allowed)
			_, err = s.Select(20, domain.FormatOpenAIResponses, "m")
			require.ErrorIs(t, err, RejectBusy, "revocation must not return the old round's capacity")
			old.Handle.Release()
			fresh, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer fresh.Handle.Release()
			require.EqualValues(t, 42, fresh.AccountID)
			_, allowed = s.AdmitNextRound(fresh)
			require.True(t, allowed)
		})
	}
}

func TestReentryDispatchBindingEvidence(t *testing.T) {
	for _, phase := range []string{"same owner", "changed binding", "partial"} {
		t.Run(phase, func(t *testing.T) {
			a := reentryAccount(41, 2)
			u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}})}
			s := newSchedWithCfg(t, testCfg(), u)
			old, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer old.Handle.Release()
			u.byGroup[10], u.ungrouped = nil, []*domain.Account{a}
			if phase == "partial" {
				s.loader = u.memLoader // the absence alone proves nothing
			}
			require.NoError(t, s.reload(t.Context()))
			s.compileOnce()
			_, allowed := s.AdmitNextRound(old)
			require.True(t, allowed)
			if phase == "partial" {
				local := newT1Loader(map[int64][]*domain.Account{20: {reentryAccount(42, 1)}})
				s.loader = local
				s.InvalidateGroup(20)
				_, allowed = s.AdmitNextRound(old)
				require.False(t, allowed, "a positive transfer is not mere absence")
				require.Equal(t, 1, local.fullCount())
				return
			}
			reads := &dispatchReads{universeLoader: u}
			s.loader = reads
			ordinary := acc(reentryBinding, tpl(22, domain.FormatOpenAIResponses, []string{"m"}), 1)
			ordinary.Ext = reentryAccount(reentryBinding, 1).Ext // ignored on a static template
			u.byGroup[30] = []*domain.Account{ordinary}
			s.InvalidateGroup(30)
			require.Empty(t, reads.full)
			_, allowed = s.AdmitNextRound(old)
			require.True(t, allowed)
			rejoin := reentryAccount(41, 2)
			if phase == "changed binding" {
				rejoin.Ext.BindingID = 17
				u.loadErr = context.DeadlineExceeded
			}
			u.byGroup[20], u.ungrouped = []*domain.Account{rejoin}, nil
			s.InvalidateGroup(20)
			require.Equal(t, []int64{30, 20}, reads.groups)
			_, allowed = s.AdmitNextRound(old)
			require.True(t, allowed)
			if phase == "changed binding" {
				require.True(t, s.reloadRequired)
				require.Len(t, reads.full, 1)
				require.NotContains(t, s.publisher.pending.byID, int64(41))
				return
			}
			require.Empty(t, reads.full)
			s.compileOnce()
			again, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer again.Handle.Release()
			require.Same(t, old.Handle.(*selection).lease.acc.permit, again.Handle.(*selection).lease.acc.permit)
		})
	}
}

func TestReentryDispatchBindingReplacement(t *testing.T) {
	a := reentryAccount(41, 1)
	u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}})}
	s := newSchedWithCfg(t, testCfg(), u)
	plan := reentryPlan(t, s, 10)
	old, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer old.Handle.Release()

	// A stays routable with exactly the same I/K, but the authoritative
	// snapshot replaces its binding. Its previous plan can use the new leaf.
	rebound := reentryAccount(41, 1)
	rebound.Ext.BindingID = 17
	u.byGroup[10] = []*domain.Account{rebound}
	require.NoError(t, s.reload(t.Context()))
	s.compileOnce()
	current, _, err := s.ReserveAttempt(plan)
	require.NoError(t, err)
	defer current.Handle.Release()
	require.Same(t, old.Handle.(*selection).lease.acc.runtime, current.Handle.(*selection).lease.acc.runtime)
	require.EqualValues(t, 17, PreviousTarget(plan).ID)

	u.byGroup[20] = []*domain.Account{reentryAccount(42, 1)}
	s.InvalidateGroup(20) // now B is explicitly owned by A', while A is still live
	_, allowed := s.AdmitNextRound(old)
	require.False(t, allowed, "the old lease must not follow A onto its new binding")
	_, allowed = s.AdmitNextRound(current)
	require.True(t, allowed)
	s.compileOnce()
	_, err = s.Select(20, domain.FormatOpenAIResponses, "m")
	require.ErrorIs(t, err, RejectBusy)
	old.Handle.Release()
	fresh, err := s.Select(20, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	fresh.Handle.Release()
	require.EqualValues(t, 1, concCur(s, 41))
}

func TestReentryDispatchBindingWeakInput(t *testing.T) {
	for _, phase := range []string{"unbound", "lower K", "unresolved template", "both ungrouped"} {
		t.Run(phase, func(t *testing.T) {
			a := reentryAccount(41, 2)
			a.IdentityRevision = 2
			u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}})}
			s := newSchedWithCfg(t, testCfg(), u)
			old, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer old.Handle.Release()
			weak := reentryAccount(41, 2) // older K cannot replace the trusted owner
			switch phase {
			case "unbound":
				weak.Ext = nil
			case "lower K":
				weak.Ext.BindingID = 17
			case "unresolved template", "both ungrouped":
				weak.Template = nil
			}
			u.byGroup[10], u.ungrouped = nil, []*domain.Account{weak}
			require.NoError(t, s.reload(t.Context()))
			_, allowed := s.AdmitNextRound(old)
			require.True(t, allowed, "weak data alone cannot replace the binding")
			reads := &dispatchReads{universeLoader: u}
			s.loader = reads
			u.byGroup[20] = []*domain.Account{reentryAccount(42, 1)}
			if phase == "both ungrouped" {
				u.ungrouped = append(u.ungrouped, u.byGroup[20][0])
				u.byGroup[20] = nil
				require.NoError(t, s.reload(t.Context()))
			} else {
				if phase != "unresolved template" {
					u.ungrouped = nil
				}
				s.InvalidateGroup(20)
			}
			_, allowed = s.AdmitNextRound(old)
			require.False(t, allowed, "the next accepted owner is proof despite the earlier weak observation")
			require.Len(t, reads.full, 1)
		})
	}
}

func TestReentryDispatchReservation(t *testing.T) {
	for _, phase := range []string{"before CAS", "before busy", "after CAS"} {
		t.Run(phase, func(t *testing.T) {
			u := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{
				10: {reentryAccount(41, 1)}, 20: {codexAcc(52, domain.FormatOpenAIResponses, "m", 1, "sibling")},
			})}
			s := newSchedWithCfg(t, testCfg(), u)
			published := s.View()
			leaf := reuseByID(s, 41)
			if phase == "before busy" {
				old, err := s.Select(10, domain.FormatOpenAIResponses, "m")
				require.NoError(t, err)
				defer old.Handle.Release()
			}
			used, held := leaf.runtime.lastUsedNano.Load(), leaf.capacity.concurrency.Load()
			plan := reentryPlan(t, s, 10)
			first := FirstReservation{Watch: admissionTicket(t)}
			staged := false
			remove := func() {
				u.byGroup[10] = nil
				require.NoError(t, s.reload(t.Context()))
				require.Same(t, published, s.View())
				staged = true
			}
			if phase == "after CAS" {
				s.reserveHook = remove
			} else {
				s.SetSupplierAdmission(reentryPause(remove))
				s.reserveHook = func() { t.Fatal("entered capacity competition after revocation") }
			}
			sel, _, err := s.ReserveFirst(plan, &first)
			require.True(t, staged)
			require.ErrorIs(t, err, RejectStale)
			require.Nil(t, sel)
			require.False(t, first.Busy || first.Watch.Armed())
			_, consumed := plan.CurrentAttempt()
			require.False(t, consumed)
			require.Zero(t, plan.ordinal)
			require.Equal(t, used, leaf.runtime.lastUsedNano.Load())
			require.Equal(t, held, leaf.capacity.concurrency.Load())
			if held == 0 {
				requirePoolIdle(t, published.static.identityPools.Pools[41])
			}
			s.reserveHook = nil
			s.SetSupplierAdmission(nil)
			sibling, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			sibling.Handle.Release()
		})
	}
}

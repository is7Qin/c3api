// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/loadport"
	"github.com/is7qin/c3api/internal/rule"
)

func quotaScheduler(t *testing.T, typ credential.Type, then domain.RuleThen) (*Scheduler, *Selection, *domain.Account, *time.Time, func(time.Duration)) {
	t.Helper()
	h, _, now, advance := quotaReplicas(t)
	a := codexAcc(7, domain.FormatOpenAIResponses, "m", 4, "test-installation")
	a.Template.CredentialType = typ
	if typ == credential.TypeCodexPAT {
		a.Ext.CodexPATKey = new("test-pat")
	}
	a.Template.ModelMapping = domain.ModelMapping{"m": {MappedModel: "mapped", Mode: domain.ModelMappingModeExplicit}}
	a.IdentityRevision, a.FailureEpoch = 3, 8
	m := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}})
	store := &fakeRuleStore{rules: map[int64]domain.Rule{1: {Enabled: true, When: domain.RuleWhen{Kind: new("429"),
		AccountID: new(int64(7)), TemplateID: new(int64(7)), GroupID: new(int64(20)), Model: new("mapped"), HTTPStatus: new(429),
		ErrorMessageContains: new("Rate limit exceeded. Please try again later.")}, Then: then}}}
	re := rule.New(rule.Config{EventQueueSize: 1}, store, nil, nil, nil)
	require.NoError(t, re.Reload(t.Context()))
	cfg := testCfg()
	cfg.QuotaQueue = NewQuotaQueue(1)
	s := New(cfg, m, re, h, nil, nil, nil)
	s.timeNow = h.now
	require.NoError(t, s.reload(t.Context()))
	wireSources(s, nil, nil)
	s.compileOnce()
	sel, err := s.Select(20, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	t.Cleanup(sel.Handle.Release)
	require.Equal(t, "mapped", sel.Model)
	return s, sel, a, now, advance
}

func halfOpenPlan(t *testing.T, s *Scheduler) AttemptPlan {
	t.Helper()
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{RequestID: "review", UserID: 1}, RouteRefFor(20, string(domain.FormatOpenAIResponses), "m"), Execution{ApplyModelMapping: true, MaxAttempts: 2}, Eligibility{})
	require.NoError(t, err)
	return plan
}

func TestQuotaHalfOpenEligibility(t *testing.T) {
	s, sel, a, now, advance := quotaScheduler(t, credential.TypeCodexPAT, domain.RuleThen{})
	ctx := t.Context()
	prev := halfOpenPlan(t, s)
	prior, _, err := s.ReserveAttempt(&prev)
	require.NoError(t, err)
	prior.Handle.Release()
	s.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
	sel.Handle.Release()
	advance(10 * time.Minute)
	_, _, err = s.ReservePrevious(&prev)
	require.Error(t, err)
	plan := halfOpenPlan(t, s)
	_, _, err = s.ReserveAttempt(&plan)
	require.Error(t, err)
	for _, first := range []FirstReservation{{}, {Entered: now.Add(-time.Millisecond)}, {Entered: *now, Pin: &AdmissionPin{AccountID: a.ID, IdentityRevision: 3, Fingerprint: sel.CandidateFingerprint}}} {
		p := halfOpenPlan(t, s)
		_, _, err = s.ReserveFirst(&p, &first)
		require.Error(t, err)
		require.False(t, first.Busy)
		_, ok := p.CurrentAttempt()
		require.False(t, ok)
	}
	plan = halfOpenPlan(t, s)
	pick, attempt, err := s.ReserveFirst(&plan, &FirstReservation{Entered: *now})
	require.NoError(t, err)
	defer pick.Handle.Release()
	require.True(t, QuotaSource(pick).Due())
	require.Nil(t, QuotaCheckFor(pick))
	require.Equal(t, uint8(1), attempt.Ordinal)
	_, err = s.health.Throttle(ctx, HealthKey{a.ID, attempt.QualityClassID, pick.CandidateFingerprint, 3}, StateOPEN, time.Hour)
	require.NoError(t, err)
	_, ok := s.ClaimQuota(ctx, pick, attempt.QualityClassID, time.Minute)
	require.False(t, ok)
	plan = halfOpenPlan(t, s)
	_, _, err = s.ReserveFirst(&plan, &FirstReservation{Entered: *now})
	require.Error(t, err)
}

// A due reservation is still provisional. Count the actual Lua transitions:
// a lost post-CAS check must finish once, while an authorized round keeps its
// own result even if the next dispatch has already been denied.
func TestReentryQuotaClaim(t *testing.T) {
	for _, tc := range []struct {
		phase  string
		ops    []string
		writes int
	}{
		{"before claim", nil, 0},
		{"during first review", nil, 0},
		{"after CAS", []string{"claim", "uncertain"}, 0},
		{"during final review", []string{"claim", "uncertain"}, 0},
		{"released during first review", nil, 0},
		{"released during final review", []string{"claim", "uncertain"}, 0},
		{"completed", []string{"claim", "completed"}, 1},
		{"exhausted during retirement", []string{"claim"}, 1},
		{"exhausted during group refresh", []string{"claim", "exhausted"}, 1},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			s, first, a, now, advance := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx := t.Context()
			s.ReportQuota(ctx, first, QuotaSource(first), 20, "usage_limit_reached", time.Time{})
			first.Handle.Release()
			advance(10 * time.Minute)
			plan := halfOpenPlan(t, s)
			pick, at, err := s.ReserveFirst(&plan, &FirstReservation{Entered: *now})
			require.NoError(t, err)
			defer pick.Handle.Release()
			require.True(t, QuotaSource(pick).Due())
			leaf := pick.Handle.(*selection).lease.acc
			require.EqualValues(t, 1, leaf.capacity.concurrency.Load())
			published := s.View()
			remove := func() {
				s.loader = &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {}, 20: {}})}
				require.NoError(t, s.reload(ctx))
				require.Same(t, published, s.View())
			}
			if tc.phase == "before claim" {
				remove()
			}
			reviews := 0
			s.SetSupplierAdmission(reentryPause(func() {
				reviews++
				if reviews == 1 && tc.phase == "during first review" || reviews == 2 && tc.phase == "during final review" {
					remove()
				}
				if reviews == 1 && tc.phase == "released during first review" || reviews == 2 && tc.phase == "released during final review" {
					pick.Handle.Release()
				}
			}))
			var ops []string
			s.health.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
				return func(c context.Context, cmd redis.Cmder) error {
					if cmd.Name() != "eval" || cmd.Args()[1] != healthQuotaLua {
						return next(c, cmd)
					}
					op := cmd.Args()[4+len(healthKeys)].(string)
					ops = append(ops, op)
					require.NoError(t, next(c, cmd))
					if op == "claim" && tc.phase == "after CAS" {
						remove()
					}
					return nil
				}
			}))
			check, won := s.ClaimQuota(ctx, pick, at.QualityClassID, time.Minute)
			businessWrites := 0
			if won {
				businessWrites++
				require.Same(t, check, QuotaCheckFor(pick))
				if tc.phase == "exhausted during group refresh" {
					a.IdentityRevision++
					s.InvalidateGroup(10)
					require.Same(t, published, s.View())
				} else {
					remove()
				}
				_, allowed := s.AdmitNextRound(pick)
				require.False(t, allowed)
				if strings.HasPrefix(tc.phase, "exhausted") {
					s.ReportQuota(ctx, pick, QuotaSource(pick), 20, "usage_limit_reached", time.Time{})
				}
				check.Finish(ctx, true)
				check.Finish(ctx, false)
			} else {
				require.Nil(t, check)
				require.Nil(t, QuotaCheckFor(pick))
			}
			pick.Handle.Release()
			require.Zero(t, leaf.capacity.concurrency.Load())
			require.Equal(t, tc.writes, businessWrites)
			require.Equal(t, tc.ops, ops)
			key := pick.Handle.(*selection).quotaKey()
			if tc.phase == "exhausted during retirement" {
				// The exact retirement CAS already owns this key's single FIFO
				// slot. The late result must join it, not bypass it or disappear.
				row, _ := s.health.view.Load().lookup(key)
				require.NotNil(t, row.pending)
				require.Same(t, check.source.Origin, row.pending.Origin)
				require.Equal(t, []HealthKey{key}, s.quota.retry)
				return
			}
			raw, err := s.health.client.HGet(ctx, healthQuotaHash, key.String()).Result()
			require.NoError(t, err)
			row, err := parseQuotaRecord(raw)
			require.NoError(t, err)
			require.Zero(t, row.LeaseUntil)
			switch tc.phase {
			case "completed":
				require.Positive(t, row.Cleared)
			case "exhausted during group refresh":
				require.EqualValues(t, 2, row.Stage)
			default:
				require.Equal(t, len(tc.ops) != 0, row.Lease != 0)
			}
		})
	}
}

func TestQuotaLostHolder(t *testing.T) {
	s, sel, a, now, advance := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
	h, ctx := s.health, t.Context()
	key := HealthKey{a.ID, "*", sel.CandidateFingerprint, 3}
	s.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
	sel.Handle.Release()
	advance(10 * time.Minute)
	claim := func() (*Selection, *QuotaCheck) {
		p := halfOpenPlan(t, s)
		pick, at, err := s.ReserveFirst(&p, &FirstReservation{Entered: *now})
		require.NoError(t, err)
		t.Cleanup(pick.Handle.Release)
		before := time.Now()
		check, ok := s.ClaimQuota(ctx, pick, at.QualityClassID, 5*time.Second)
		require.True(t, ok)
		require.Same(t, check, QuotaCheckFor(pick))
		require.False(t, QuotaSource(pick).Due())
		require.False(t, check.Deadline().After(time.Now().Add(5*time.Second)))
		require.True(t, check.Deadline().After(before.Add(4*time.Second)))
		return pick, check
	}
	first, check := claim()
	s.ReportQuota(ctx, first, QuotaSource(first), 20, "usage_limit_reached", time.Time{})
	check.Finish(ctx, true)
	require.Equal(t, now.Add(5*time.Hour).UnixMilli(), h.View()[key].ExpiresAt)
	first.Handle.Release()
	advance(5 * time.Hour)
	lost, late := claim()
	r, ok := h.view.Load().lookup(key)
	require.True(t, ok)
	require.EqualValues(t, 2, r.quota.Stage)
	require.Equal(t, r.quota.LeaseUntil+(5*time.Hour).Milliseconds(), r.quota.NextCheckAt)
	advance(time.UnixMilli(r.quota.LeaseUntil).Sub(*now))
	late.Finish(ctx, true)
	require.NoError(t, h.Sync(ctx))
	require.Equal(t, r.quota.NextCheckAt, h.View()[key].ExpiresAt)
	lost.Handle.Release()
	advance(5 * time.Hour)
	prior, winner := claim()
	winner.Finish(ctx, true)
	s.ReportQuota(ctx, prior, QuotaSource(prior), 20, "usage_limit_reached", time.Time{})
	s.ReportQuota(ctx, lost, QuotaSource(lost), 20, "usage_limit_reached", time.Time{})
	require.NoError(t, h.Sync(ctx))
	require.Empty(t, h.View())
	require.Empty(t, s.cfg.QuotaQueue.ch)
}

func TestQuotaReportReloadKeepsNewIdentity(t *testing.T) {
	s, sel, a, _, _ := quotaScheduler(t, credential.TypeCodexPAT, domain.RuleThen{})
	ctx := t.Context()
	old := HealthKey{a.ID, "route", sel.CandidateFingerprint, a.IdentityRevision}
	_, err := s.health.Throttle(ctx, old, StateOPEN, time.Minute)
	require.NoError(t, err)
	a.IdentityRevision++
	// A faster peer has already suspended the replacement before this scheduler reloads.
	peer := NewRuntimeHealth(s.health.client, "peer", nil, nil)
	peer.now = s.health.now
	require.NoError(t, peer.Sync(ctx))
	other := New(testCfg(), s.loader, s.rule, peer, nil, nil, nil)
	require.NoError(t, other.reload(ctx))
	wireSources(other, nil, nil)
	other.compileOnce()
	fresh, err := other.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer fresh.Handle.Release()
	other.ReportQuota(ctx, fresh, QuotaSource(fresh), 10, "usage_limit_reached", time.Time{})
	key := HealthKey{a.ID, "route", fresh.CandidateFingerprint, a.IdentityRevision}
	_, err = peer.Throttle(ctx, key, StateOPEN, time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.health.Sync(ctx))
	require.NoError(t, s.reload(ctx))
	for _, h := range []*RuntimeHealth{s.health, peer} {
		require.NoError(t, h.Sync(ctx))
		require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "other", key.Identity, key.IdentityRevision))
		require.Equal(t, StateOPEN, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
		require.NotContains(t, h.View(), old)
	}
}

type quotaUniverse struct {
	*universeLoader
	damaged []loadport.ExtCredentialMismatch
}

func (l *quotaUniverse) LastAccountExtMismatches() []loadport.ExtCredentialMismatch { return l.damaged }

func TestQuotaReportRetirement(t *testing.T) {
	for _, reason := range []string{"partial", "damaged", "ungrouped", "deleted", "replaced", "newer record"} {
		t.Run(reason, func(t *testing.T) {
			s, sel, a, now, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
			ctx, h := t.Context(), s.health
			key := HealthKey{7, "*", sel.CandidateFingerprint, 3}
			s.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
			require.True(t, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
			m := s.loader.(*memLoader)
			m.byGroup = map[int64][]*domain.Account{10: {}, 20: {}}
			universe := &quotaUniverse{universeLoader: &universeLoader{memLoader: m}}
			s.loader = universe
			switch reason {
			case "partial":
				s.loader = m
			case "damaged":
				universe.damaged = []loadport.ExtCredentialMismatch{{AccountID: 7}}
			case "ungrouped":
				universe.ungrouped = []*domain.Account{a}
			case "replaced":
				a.IdentityRevision++
				universe.ungrouped = []*domain.Account{a}
			}
			require.NoError(t, s.reload(ctx))
			s.compileOnce()
			if reason == "newer record" {
				quotaApply(t, h, quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Origin: QuotaSource(sel), Op: quotaExhausted, NotBefore: now.Add(time.Hour)}, true)
			}
			s.RetryPendingQuota(ctx)
			keep := reason != "deleted" && reason != "replaced"
			require.Equal(t, keep, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
			_, present := h.View()[key]
			require.Equal(t, keep, present)
		})
	}
}

func TestQuotaRecoveredEpoch(t *testing.T) {
	for _, scenario := range []string{"post clear", "failed clear", "pending", "late peer", "ordinary open", "failed not recovered", "newer refusal"} {
		t.Run(scenario, func(t *testing.T) {
			s, initial, a, now, advance := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx, h := t.Context(), s.health
			key := HealthKey{a.ID, "*", initial.CandidateFingerprint, a.IdentityRevision}
			initial.Handle.Release()
			// RecoverAccountCAS advances E without changing I/K. Until the group
			// reload publishes, an old lease can observe the new clear marker.
			if scenario == "failed clear" {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				_, err := h.ClearAccount(canceled, a.ID)
				require.Error(t, err)
			} else {
				_, err := h.ClearAccount(ctx, a.ID)
				require.NoError(t, err)
			}
			old, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer old.Handle.Release()
			oldSource := QuotaSource(old)
			if scenario == "pending" {
				var lost atomic.Bool
				h.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
					return func(ctx context.Context, cmd redis.Cmder) error {
						if cmd.Name() == "eval" && cmd.Args()[1] == healthQuotaLua && !lost.Swap(true) {
							return errors.New("offline")
						}
						return next(ctx, cmd)
					}
				}))
			}
			peer := NewRuntimeHealth(h.client, "peer", nil, nil)
			peer.now = h.now
			require.NoError(t, peer.Sync(ctx))
			stale := quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Op: quotaExhausted, Origin: peer.view.Load().origin}
			if scenario != "late peer" {
				s.ReportQuota(ctx, old, oldSource, 20, "usage_limit_reached", time.Time{})
				require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
			}
			if scenario == "failed not recovered" {
				a.FailedAt = now // FailAccountCAS also advances E, but this is not a recovery.
			}
			a.FailureEpoch++
			s.InvalidateTargets([]int64{10, 20}, nil)
			s.compileOnce()
			if scenario == "late peer" {
				require.NoError(t, h.Sync(ctx))
				s.RetryPendingQuota(ctx)
				quotaApply(t, peer, stale, true) // stale replica writes after reconciliation
			}
			if scenario == "newer refusal" {
				_, err := peer.ClearAccount(ctx, a.ID)
				require.NoError(t, err)
				fresh := quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Op: quotaExhausted, Origin: peer.view.Load().origin}
				quotaApply(t, peer, fresh, true)
			}
			var open int64
			if scenario == "ordinary open" {
				open, err = h.Throttle(ctx, key, StateOPEN, time.Hour)
				require.NoError(t, err)
			}
			advance(10 * time.Minute)
			require.NoError(t, h.Sync(ctx))
			s.RetryPendingQuota(ctx)
			require.NoError(t, h.Sync(ctx))
			if scenario == "failed not recovered" || scenario == "newer refusal" {
				require.Contains(t, h.View(), key)
				require.True(t, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
				return
			}
			if open != 0 {
				require.Equal(t, StateOPEN, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
				_, err = h.MarkReady(ctx, key, open, 0)
				require.NoError(t, err)
			}
			plan := halfOpenPlan(t, s)
			pick, _, err := s.ReserveFirst(&plan, &FirstReservation{Entered: *now})
			require.NoError(t, err, "old E cannot strand recovered account after due time")
			defer pick.Handle.Release()
			require.False(t, QuotaSource(pick).Due())
			require.Equal(t, a.FailureEpoch, pick.Handle.Credential().FailureEpoch)
			s.ReportQuota(ctx, pick, QuotaSource(pick), 20, "usage_limit_reached", time.Time{})
			row, ok := h.view.Load().lookup(key)
			require.True(t, ok)
			require.Nil(t, row.pending)
			require.Equal(t, a.FailureEpoch, row.quota.FailureEpoch)
			require.EqualValues(t, 1, row.quota.Stage)
			quotaApply(t, peer, stale, false)
		})
	}
}

func TestQuotaRecoveredDuringReport(t *testing.T) {
	for _, phase := range []string{"after clear", "failed clear", "redis outage", "fresh first", "late receipt", "late error"} {
		t.Run(phase, func(t *testing.T) {
			s, initial, a, now, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{Throttle: &domain.ThrottleAction{
				Mode: domain.ThrottleModeOpen, Scope: domain.ThrottleScopeAccount, DurationMs: new(time.Hour.Milliseconds()),
			}})
			ctx, h := t.Context(), s.health
			initial.Handle.Release()
			if phase == "failed clear" {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				_, err := h.ClearAccount(canceled, a.ID)
				require.Error(t, err)
			} else {
				_, err := h.ClearAccount(ctx, a.ID)
				require.NoError(t, err)
			}
			old, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer old.Handle.Release()
			key := HealthKey{a.ID, "*", old.CandidateFingerprint, a.IdentityRevision}
			bound := now.Add(20 * time.Minute)
			var fresh *Selection
			inFlight := phase == "late receipt" || phase == "late error"
			publishRecovery := func() {
				a.FailureEpoch++
				if inFlight {
					// A complete scan can retire the old pending report while its write is in flight.
					s.loader = &universeLoader{memLoader: s.loader.(*memLoader)}
					require.NoError(t, s.reload(ctx))
				} else {
					s.InvalidateTargets([]int64{10, 20}, nil)
				}
				s.compileOnce()
				fresh, err = s.Select(10, domain.FormatOpenAIResponses, "m")
				require.NoError(t, err)
				t.Cleanup(fresh.Handle.Release)
				require.Equal(t, a.FailureEpoch, fresh.Handle.Credential().FailureEpoch)
				if phase == "fresh first" {
					require.NotSame(t, QuotaSource(old), QuotaSource(fresh))
				} else {
					require.Same(t, QuotaSource(old), QuotaSource(fresh), "a reload need not change the dispatch origin")
				}
			}
			reportFresh := func() {
				s.ReportQuota(ctx, fresh, QuotaSource(fresh), 10, "usage_limit_reached", bound)
				_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
				require.Error(t, err, "the new refusal must block locally before the sweep")
			}
			if phase == "fresh first" {
				require.NoError(t, h.Sync(ctx))
				publishRecovery()
				// The newer report is still pending locally when the old one arrives.
				afterHealthEval(h.client, func(cmd *redis.Cmd) { cmd.SetVal(nil) })
				reportFresh()
				// Publish a lagging group read so the old report passes the candidate
				// check. Its stronger bound must not displace the higher pending E.
				a.FailureEpoch--
				s.InvalidateTargets([]int64{10, 20}, nil)
				s.compileOnce()
				_, current := s.quotaCandidate(key, old.Handle.Credential().FailureEpoch, old.TemplateID)
				require.NotNil(t, current)
			} else if inFlight {
				var held atomic.Bool
				h.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
					return func(c context.Context, cmd redis.Cmder) error {
						if cmd.Name() != "eval" || cmd.Args()[1] != healthQuotaLua || held.Swap(true) {
							return next(c, cmd)
						}
						if phase == "late receipt" {
							require.NoError(t, next(c, cmd))
						}
						publishRecovery()
						reportFresh()
						if phase == "late receipt" {
							return nil
						}
						// A peer confirmed E+1. Losing E's reply is not our confirmation of E+1.
						quotaApply(t, h, quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Origin: QuotaSource(fresh), Op: quotaExhausted, NotBefore: bound}, true)
						require.NoError(t, h.Sync(ctx))
						return errors.New("old write failed")
					}
				}))
			} else {
				if phase == "redis outage" {
					require.NoError(t, h.client.Close())
					require.Error(t, h.Sync(ctx))
				}
				// Hold the old report at its local coverage check while recovery publishes E+1.
				clock := h.now
				h.now = func() time.Time {
					h.now = clock
					publishRecovery()
					return clock()
				}
			}
			s.ReportQuota(ctx, old, QuotaSource(old), 20, "usage_limit_reached", now.Add(2*time.Hour))
			require.NotNil(t, fresh)
			if phase == "fresh first" {
				row, _ := h.view.Load().lookup(key)
				require.NotNil(t, row.pending)
				require.Equal(t, fresh.Handle.Credential().FailureEpoch, row.pending.FailureEpoch)
				a.FailureEpoch++
				s.InvalidateTargets([]int64{10, 20}, nil)
				s.compileOnce()
			} else if !inFlight {
				// No newer refusal or successful sweep should be necessary to
				// discard the stale report, even if Redis stays offline.
				next, err := s.Select(20, domain.FormatOpenAIResponses, "m")
				require.NoError(t, err, "a stale report blocked E+1 before the next sweep")
				next.Handle.Release()
				if phase == "redis outage" {
					require.Empty(t, s.quota.retry)
					return
				}
				reportFresh()
			}
			s.ReportQuota(ctx, old, QuotaSource(old), 20, "usage_limit_reached", now.Add(3*time.Hour))
			for range 3 {
				require.NoError(t, h.Sync(ctx))
				s.RetryPendingQuota(ctx)
				_, err := s.Select(20, domain.FormatOpenAIResponses, "m")
				require.Error(t, err, "a sweep must not reopen the recovered account")
			}
			peer := NewRuntimeHealth(h.client, "peer", nil, nil)
			peer.now = h.now
			require.NoError(t, peer.Sync(ctx))
			row, ok := peer.view.Load().lookup(key)
			require.True(t, ok)
			require.NotNil(t, row.quota)
			require.Equal(t, a.FailureEpoch, row.quota.FailureEpoch)
			require.EqualValues(t, 1, row.quota.Stage)
			require.Equal(t, bound.UnixMilli(), row.quota.NextCheckAt)
			require.Equal(t, StateRetryAfter, peer.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
			if phase == "late error" {
				require.Empty(t, s.cfg.QuotaQueue.ch, "a stale callback must not request a window for the peer's round")
			} else {
				require.Len(t, s.cfg.QuotaQueue.ch, 1)
				require.Equal(t, a.FailureEpoch, (<-s.cfg.QuotaQueue.ch).FailureEpoch)
			}
		})
	}
}

func TestQuotaRecoveryPublication(t *testing.T) {
	for _, mode := range []string{"group", "full", "pending before scan", "fresh writer", "persisted", "isolated", "open", "failed", "older", "different K", "different I", "absent"} {
		t.Run(mode, func(t *testing.T) {
			s, initial, a, now, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx, h := t.Context(), s.health
			initial.Handle.Release()
			m := s.loader.(*memLoader)
			s.stalenessProbe = func(context.Context) (compileProbeCounts, error) { return m.probeCounts(), nil }
			// Establish a sampled, paired root before taking the old lease.
			require.NoError(t, s.reload(ctx))
			s.compileOnce()
			_, err := h.ClearAccount(ctx, a.ID)
			require.NoError(t, err)
			old, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer old.Handle.Release()
			key := HealthKey{a.ID, "*", old.CandidateFingerprint, a.IdentityRevision}
			stage := func() {
				a.FailureEpoch++
				switch mode {
				case "full", "pending before scan":
					s.loader = &universeLoader{memLoader: m}
					require.NoError(t, s.reload(ctx))
					return
				case "failed":
					a.FailedAt = now
				case "older":
					a.FailureEpoch = 7
				case "different K":
					a.IdentityRevision++
				case "different I":
					a.Ext = codexExt("different")
				case "absent":
					m.byGroup = map[int64][]*domain.Account{10: {}, 20: {}}
				}
				reads := &countingLoader{inner: m}
				s.loader = reads
				s.InvalidateTargets([]int64{10, 20}, nil)
				require.Equal(t, 2, reads.loadsN(), "read both groups, not one full scan")
			}
			// Loading failed_at disables the shared runtime even before the compile.
			stageAfterWrite := mode == "pending before scan" || mode == "failed"
			if !stageAfterWrite {
				stage()
			}
			// The E8 callback (including a coalesced bound) finishes before
			// publication. Neither Redis nor a later reload can unblock E9.
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var held atomic.Bool
			h.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
				return func(c context.Context, cmd redis.Cmder) error {
					if cmd.Name() == "eval" && cmd.Args()[1] == healthQuotaLua && !held.Swap(true) {
						close(entered)
						select {
						case <-resume:
							return errors.New("offline")
						case <-c.Done():
							return c.Err()
						}
					}
					return next(c, cmd)
				}
			}))
			go func() {
				defer close(done)
				s.ReportQuota(ctx, old, QuotaSource(old), 20, "usage_limit_reached", time.Time{})
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("old write not started")
			}
			s.ReportQuota(ctx, old, QuotaSource(old), 20, "usage_limit_reached", now.Add(time.Hour))
			close(resume)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("old write did not finish")
			}
			if stageAfterWrite {
				stage()
			}
			require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision), "unpublished root cannot clear E8")
			switch mode {
			case "persisted", "isolated":
				quotaApply(t, h, quotaChange{Key: key, FailureEpoch: 8, Op: quotaExhausted, Origin: QuotaSource(old)}, true)
				require.NoError(t, h.Sync(ctx))
				if mode == "isolated" {
					require.NoError(t, h.client.HDel(ctx, healthQuotaHash, key.String()).Err())
					require.NoError(t, h.Sync(ctx))
				}
			case "open":
				_, err := h.Throttle(ctx, key, StateOPEN, time.Hour)
				require.NoError(t, err)
			}
			if mode != "fresh writer" {
				require.NoError(t, h.client.Close())
				require.Error(t, h.Sync(ctx))
			}
			s.compileOnce()
			switch mode {
			case "failed", "older", "different K", "different I", "absent":
				require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
				return
			case "persisted", "isolated", "open":
				row, ok := h.view.Load().lookup(key)
				require.True(t, ok)
				require.Nil(t, row.pending)
				if mode == "open" {
					require.Equal(t, StateOPEN, row.State)
				} else {
					require.NotNil(t, row.quota)
					require.Equal(t, mode == "isolated", row.isolated)
				}
				return
			}
			fresh, err := s.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer fresh.Handle.Release()
			require.EqualValues(t, 9, fresh.Handle.Credential().FailureEpoch)
			require.Same(t, QuotaSource(old), QuotaSource(fresh))
			if mode == "fresh writer" {
				s.ReportQuota(ctx, fresh, QuotaSource(fresh), 20, "usage_limit_reached", time.Time{})
				require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
				peer := NewRuntimeHealth(h.client, "peer", nil, nil)
				peer.now = h.now
				require.NoError(t, peer.Sync(ctx))
				row, _ := peer.view.Load().lookup(key)
				require.NotNil(t, row.quota, "a finished E8 writer must not defer a fresh E9 write to a sweep")
				require.EqualValues(t, 9, row.quota.FailureEpoch)
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), row.quota.NextCheckAt)
			}
			if mode == "full" {
				require.True(t, s.publishedViewWhole())
				gen := s.accounts.gen
				s.backstopTick(ctx)
				require.Equal(t, gen, s.accounts.gen)
			}
		})
	}
}

func TestQuotaRecoveredDuringWriteOutage(t *testing.T) {
	s, initial, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
	ctx, h := t.Context(), s.health
	initial.Handle.Release()
	_, err := h.ClearAccount(ctx, a.ID)
	require.NoError(t, err)
	old, err := s.Select(20, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer old.Handle.Release()
	h.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(c context.Context, cmd redis.Cmder) error {
			if cmd.Name() == "eval" && cmd.Args()[1] == healthQuotaLua {
				// A stronger report coalesces in E. Recovery wins while the original
				// write is in flight; there will be no successful sweep.
				s.ReportQuota(ctx, old, QuotaSource(old), 20, "usage_limit_reached", h.now().Add(time.Hour))
				a.FailureEpoch++
				s.InvalidateTargets([]int64{10, 20}, nil)
				s.compileOnce()
				require.NoError(t, h.client.Close())
			}
			return next(c, cmd)
		}
	}))
	s.ReportQuota(ctx, old, QuotaSource(old), 20, "usage_limit_reached", time.Time{})
	require.Error(t, h.Sync(ctx))
	next, err := s.Select(20, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer next.Handle.Release()
	require.Equal(t, old.Handle.Credential().FailureEpoch+1, next.Handle.Credential().FailureEpoch)
	require.Empty(t, s.quota.retry)
}

func TestQuotaColdStartRetirement(t *testing.T) {
	for _, mode := range []string{"deleted", "replaced", "damaged", "partial", "ungrouped", "unexplained loss"} {
		t.Run(mode, func(t *testing.T) {
			s, sel, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx := t.Context()
			s.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
			key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
			m := newMemLoader(map[int64][]*domain.Account{10: {acc(42, tpl(42, domain.FormatOpenAIChat, []string{"m"}), 1)}})
			u := &quotaUniverse{universeLoader: &universeLoader{memLoader: m}}
			var loader Loader = u
			switch mode {
			case "replaced":
				a.IdentityRevision++
				u.ungrouped = []*domain.Account{a}
			case "ungrouped":
				u.ungrouped = []*domain.Account{a}
			case "damaged":
				u.damaged = []loadport.ExtCredentialMismatch{{AccountID: a.ID}}
			case "partial":
				loader = m
			case "unexplained loss":
				m.byGroup[20] = []*domain.Account{a}
			}
			h := NewRuntimeHealth(s.health.client, "startup", nil, nil)
			h.now = s.health.now
			cold := New(testCfg(), loader, s.rule, h, nil, nil, nil)
			cold.stalenessProbe = func(context.Context) (compileProbeCounts, error) { return m.probeCounts(), nil }
			// Snapshot registry, then health worker and a quiet backstop tick.
			require.NoError(t, cold.InvalidateAllSyncCtx(ctx))
			wireSources(cold, nil, nil)
			cold.compileOnce()
			require.True(t, cold.publishedViewWhole())
			gen := cold.accounts.gen
			require.NoError(t, h.Sync(ctx))
			if mode == "unexplained loss" {
				require.NoError(t, h.client.HDel(ctx, healthQuotaHash, key.String()).Err())
			}
			cold.backstopTick(ctx)
			require.Equal(t, gen, cold.accounts.gen, "quiet startup must not rescan accounts")
			require.NoError(t, h.Sync(ctx))
			cold.RetryPendingQuota(ctx)
			_, present := h.AccountHealth(a.ID)
			keep := mode != "deleted" && mode != "replaced"
			require.Equal(t, keep, present)
			require.Equal(t, keep && mode != "unexplained loss", h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
		})
	}
}

func TestQuotaLateRetiredIdentity(t *testing.T) {
	for _, mode := range []string{"newer K", "newer K with open", "missing", "damaged", "older K", "same K different identity",
		"ungrouped", "ungrouped after group refresh", "ungrouped older K", "ungrouped no template", "ungrouped damaged",
		"ungrouped mismatch", "ungrouped repaired", "ungrouped superseded", "ungrouped to grouped"} {
		t.Run(mode, func(t *testing.T) {
			old, sel, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx := t.Context()
			key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
			current := *a
			current.IdentityRevision++
			m := newMemLoader(map[int64][]*domain.Account{20: {&current}})
			u := &quotaUniverse{universeLoader: &universeLoader{memLoader: m}}
			if strings.HasPrefix(mode, "ungrouped") {
				m.byGroup[20] = nil
				u.ungrouped = []*domain.Account{&current}
			}
			switch mode {
			case "missing":
				m.byGroup[20] = nil
			case "ungrouped no template":
				current.Template = nil
			case "ungrouped mismatch":
				u.damaged = []loadport.ExtCredentialMismatch{{AccountID: a.ID}}
			case "damaged", "ungrouped damaged", "ungrouped repaired":
				current.BaseURL = new("://invalid")
			case "older K", "ungrouped older K":
				current.IdentityRevision = a.IdentityRevision - 1
			case "same K different identity":
				current.IdentityRevision, current.Ext = a.IdentityRevision, codexExt("replacement")
			}
			h := NewRuntimeHealth(old.health.client, "fresh", nil, nil)
			h.now = old.health.now
			s := New(testCfg(), u, old.rule, h, nil, nil, nil)
			s.stalenessProbe = func(context.Context) (compileProbeCounts, error) { return m.probeCounts(), nil }
			require.NoError(t, s.InvalidateAllSyncCtx(ctx))
			wireSources(s, nil, nil)
			s.compileOnce()
			switch mode {
			case "ungrouped repaired", "ungrouped superseded":
				current.BaseURL = nil
				if mode == "ungrouped superseded" {
					current.IdentityRevision = a.IdentityRevision
				}
				require.NoError(t, s.reload(ctx))
				s.compileOnce()
			case "ungrouped after group refresh", "ungrouped to grouped":
				if mode == "ungrouped to grouped" {
					m.byGroup[20] = []*domain.Account{a}
				}
				s.InvalidateTargets([]int64{20}, nil)
				s.compileOnce()
			}
			gen := s.accounts.gen
			// The old replica's first rejection arrives only after the complete startup scan.
			old.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
			require.True(t, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
			if mode == "newer K with open" {
				_, err := old.health.Throttle(ctx, key, StateOPEN, time.Hour)
				require.NoError(t, err)
			}
			for range 2 {
				if mode != "ungrouped to grouped" { // a partial publish would force the backstop to reload
					s.backstopTick(ctx)
				}
				require.NoError(t, h.Sync(ctx))
				s.RetryPendingQuota(ctx)
			}
			require.Equal(t, gen, s.accounts.gen, "the quiet backstop must not rescan the account universe")
			keep := true
			switch mode {
			case "newer K", "newer K with open", "ungrouped", "ungrouped after group refresh", "ungrouped repaired":
				keep = false
			}
			require.Equal(t, keep, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
			state, shown := s.AccountHealth(a.ID)
			require.Equal(t, keep || mode == "newer K with open", shown)
			if mode == "newer K with open" {
				require.Equal(t, "open", state.State)
			}
		})
	}
}

func TestQuotaLateRecoveredEpoch(t *testing.T) {
	for _, mode := range []string{"grouped", "ungrouped", "open", "group refresh", "group override", "full replacement", "failed", "current", "newer", "different I", "damaged", "mismatch"} {
		t.Run(mode, func(t *testing.T) {
			old, initial, a, now, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx := t.Context()
			initial.Handle.Release()
			_, err := old.health.ClearAccount(ctx, a.ID)
			require.NoError(t, err)
			sel, err := old.Select(20, domain.FormatOpenAIResponses, "m")
			require.NoError(t, err)
			defer sel.Handle.Release()
			key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
			current := *a
			current.FailureEpoch++
			m := newMemLoader(map[int64][]*domain.Account{20: {}})
			u := &quotaUniverse{universeLoader: &universeLoader{memLoader: m, ungrouped: []*domain.Account{&current}}}
			switch mode {
			case "grouped":
				m.byGroup[20] = []*domain.Account{&current}
			case "failed":
				current.FailedAt = now
			case "current":
				current.FailureEpoch = a.FailureEpoch
			case "newer":
				current.FailureEpoch = a.FailureEpoch - 1
			case "different I":
				current.Ext = codexExt("different")
			case "damaged":
				current.BaseURL = new("://invalid")
			case "mismatch":
				u.damaged = []loadport.ExtCredentialMismatch{{AccountID: a.ID}}
			}
			h := NewRuntimeHealth(old.health.client, "fresh", nil, nil)
			h.now = old.health.now
			s := New(testCfg(), u, old.rule, h, nil, nil, nil)
			s.stalenessProbe = func(context.Context) (compileProbeCounts, error) { return m.probeCounts(), nil }
			require.NoError(t, s.InvalidateAllSyncCtx(ctx))
			wireSources(s, nil, nil)
			s.compileOnce()
			switch mode {
			case "group refresh", "group override":
				if mode == "group override" {
					m.byGroup[20] = []*domain.Account{a}
				}
				s.InvalidateTargets([]int64{20}, nil)
				s.compileOnce()
			case "full replacement":
				u.setUngrouped(nil)
				require.NoError(t, s.reload(ctx))
				s.compileOnce()
			}
			// A peer saw the clear but still held E8. Its first write comes
			// after our complete scan, with no further account changes.
			if mode == "ungrouped" {
				require.True(t, s.publishedViewWhole())
			}
			gen := s.accounts.gen
			old.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
			require.True(t, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
			if mode == "open" {
				_, err = old.health.Throttle(ctx, key, StateOPEN, time.Hour)
				require.NoError(t, err)
			}
			for range 2 {
				if s.publishedViewWhole() {
					s.backstopTick(ctx)
				}
				require.NoError(t, h.Sync(ctx))
				s.RetryPendingQuota(ctx)
			}
			require.Equal(t, gen, s.accounts.gen)
			keep := mode != "grouped" && mode != "ungrouped" && mode != "group refresh" && mode != "open"
			require.Equal(t, keep, h.client.HExists(ctx, healthQuotaHash, key.String()).Val())
			state, shown := s.AccountHealth(a.ID)
			require.Equal(t, keep || mode == "open", shown)
			if mode == "open" {
				require.Equal(t, "open", state.State)
			}
		})
	}
}

func TestQuotaPeerRetirement(t *testing.T) {
	for _, when := range []string{"before sync", "after sync"} {
		t.Run(when, func(t *testing.T) {
			s, sel, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			ctx, h := t.Context(), s.health
			s.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
			peer := NewRuntimeHealth(h.client, "peer", nil, nil)
			peer.now = h.now
			require.NoError(t, peer.Sync(ctx))
			s.loader = &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{})}
			other := New(testCfg(), s.loader, s.rule, peer, nil, nil, nil)
			for _, replica := range []*Scheduler{s, other} {
				require.NoError(t, replica.reload(ctx))
				wireSources(replica, nil, nil)
				replica.compileOnce()
			}
			s.RetryPendingQuota(ctx)
			_, present := h.AccountHealth(a.ID)
			require.False(t, present)
			if when == "after sync" {
				require.NoError(t, peer.Sync(ctx))
			}
			other.RetryPendingQuota(ctx)
			require.NoError(t, peer.Sync(ctx))
			_, present = peer.AccountHealth(a.ID)
			require.False(t, present, "peer deletion with local authoritative proof must not remain isolated")
		})
	}
}

func TestQuotaPendingLostWatermark(t *testing.T) {
	s, sel, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
	h, ctx := s.health, t.Context()
	key := HealthKey{a.ID, "*", sel.CandidateFingerprint, 3}
	old := quotaApply(t, h, quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Origin: h.view.Load().origin, Op: quotaExhausted}, true)
	require.NoError(t, h.publishQuota(ctx, old))
	a.FailureEpoch++
	_, err := h.ClearAccount(ctx, a.ID)
	require.NoError(t, err)
	require.NoError(t, s.reload(ctx))
	s.compileOnce()
	// The durable @ marker is lost while the old physical field still awaits a sweep.
	require.EqualValues(t, 1, h.client.HDel(ctx, healthQuotaHash, "@7").Val())
	fresh, err := s.Select(20, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer fresh.Handle.Release()
	s.ReportQuota(ctx, fresh, QuotaSource(fresh), 20, "usage_limit_reached", time.Time{})
	require.NoError(t, h.Sync(ctx))
	s.RetryPendingQuota(ctx)
	require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "route", key.Identity, 3))
	_, err = h.ClearAccount(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, StateReady, h.EffectiveState(a.ID, "route", key.Identity, 3))
}

func TestQuotaReport(t *testing.T) {
	for _, tc := range []struct {
		name string
		then domain.RuleThen
		wait time.Duration
	}{
		{"empty", domain.RuleThen{}, 10 * time.Minute},
		{"fail only", domain.RuleThen{FailAccount: true}, 10 * time.Minute},
		{"matching group and mapped model", domain.RuleThen{Throttle: &domain.ThrottleAction{Mode: domain.ThrottleModeOpen, Scope: domain.ThrottleScopeAccount, DurationMs: new(int64(720000))}}, 12 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sel, _, now, _ := quotaScheduler(t, credential.TypeSIWC, tc.then)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			s.rule.Enqueue(rule.Event{Kind: rule.KindOK}) // full ordinary queue
			origin := QuotaSource(sel)
			require.NotNil(t, origin)
			next, ok := s.AdmitNextRound(sel)
			require.True(t, ok)
			require.Same(t, origin, next)
			s.ReportQuota(ctx, sel, origin, 20, "usage_limit_reached", time.Time{})
			require.Zero(t, s.RuleEventsSubmitted())
			require.Zero(t, s.rule.AdmissionDropped())
			require.Zero(t, s.rule.PersistQueued())
			require.False(t, s.IsLatched(sel.AccountID))
			require.Empty(t, s.cfg.QuotaQueue.ch)
			key := HealthKey{7, "*", sel.CandidateFingerprint, 3}
			require.Equal(t, now.Add(tc.wait).UnixMilli(), s.health.View()[key].ExpiresAt)
			_, ok = s.AdmitNextRound(sel)
			require.False(t, ok)
			_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.Error(t, err)
			_, err = s.health.ClearAccount(t.Context(), 7)
			require.NoError(t, err)
			s.ReportQuota(t.Context(), sel, origin, 20, "usage_limit_reached", time.Time{})
			require.Empty(t, s.health.View(), "a delayed pre-recover rejection cannot suspend again")
			next, ok = s.AdmitNextRound(sel)
			require.True(t, ok)
			s.ReportQuota(t.Context(), sel, next, 20, "usage_limit_reached", time.Time{})
			require.Equal(t, StateRetryAfter, s.health.View()[key].State)
		})
	}
}

func TestQuotaReportQueueFull(t *testing.T) {
	s, sel, _, now, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
	s.cfg.QuotaQueue.Enqueue(QuotaTask{AccountID: 99})
	s.ReportQuota(t.Context(), sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
	s.ReportQuota(t.Context(), sel, QuotaSource(sel), 20, "usage_limit_reached", now.Add(time.Hour))
	enqueued, dropped, _ := s.cfg.QuotaQueue.Stats()
	require.EqualValues(t, 1, enqueued)
	require.EqualValues(t, 1, dropped, "only a newly confirmed round asks for a window")
	key := HealthKey{7, "*", sel.CandidateFingerprint, 3}
	require.Equal(t, now.Add(time.Hour).UnixMilli(), s.health.View()[key].ExpiresAt)
}

func TestQuotaReportLateAcrossRestart(t *testing.T) {
	s, sel, _, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
	_, err := s.health.ClearAccount(t.Context(), 7)
	require.NoError(t, err)
	s.health.runIDHook = func(context.Context) (string, error) { return "restart", nil }
	require.NoError(t, s.health.Sync(t.Context()))
	s.ReportQuota(t.Context(), sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
	require.Empty(t, s.health.View(), "the restored durable clear is still authoritative")
}

func TestQuotaPendingTokenReplacement(t *testing.T) {
	for _, when := range []string{"before completion", "after completion"} {
		t.Run(when, func(t *testing.T) {
			s, sel, a, now, advance := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			h, ctx := s.health, t.Context()
			key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
			old := QuotaSource(sel)
			// A counter rewind rotates the token. The new counter is below the old dispatch fence.
			require.NoError(t, h.client.Set(ctx, healthGenKey, 0, 0).Err())
			require.NoError(t, h.Sync(ctx))
			peer := NewRuntimeHealth(h.client, "peer", nil, nil)
			peer.now = h.now
			require.NoError(t, peer.Sync(ctx))
			state, fresh := peer.reservationHealth(key, a.FailureEpoch, *now)
			require.Equal(t, StateReady, state)
			require.NotEqual(t, old.seen.token, fresh.seen.token)
			if when == "before completion" {
				s.ReportQuota(ctx, sel, old, 20, "usage_limit_reached", time.Time{})
				require.NoError(t, h.Sync(ctx))
				s.RetryPendingQuota(ctx)
				require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision), "rewind alone cannot clear pending")
			}

			change := quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Origin: fresh, Op: quotaExhausted}
			quotaApply(t, peer, change, true)
			advance(10 * time.Minute)
			require.NoError(t, peer.Sync(ctx))
			state, due := peer.reservationHealth(key, a.FailureEpoch, *now)
			require.Equal(t, StateProbing, state)
			change.Origin, change.Op, change.Quality, change.Lease = due, quotaClaim, "route", time.Minute
			owner := quotaApply(t, peer, change, true)
			change.Origin, change.Op = owner.leaseOrigin(), quotaCompleted
			quotaApply(t, peer, change, true)
			require.NoError(t, h.Sync(ctx))
			if when == "after completion" {
				require.Equal(t, StateReady, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
				s.ReportQuota(ctx, sel, old, 20, "usage_limit_reached", time.Time{})
				require.Equal(t, StateReady, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision), "do not reinstall pending")
			}
			require.NoError(t, h.Sync(ctx))
			s.RetryPendingQuota(ctx)
			require.Equal(t, StateReady, h.EffectiveState(a.ID, "route", key.Identity, key.IdentityRevision))
			require.Empty(t, s.cfg.QuotaQueue.ch)
		})
	}
}

func TestQuotaReportStale(t *testing.T) {
	for _, action := range []string{"latch", "disabled", "K", "E", "template", "identity"} {
		t.Run(action, func(t *testing.T) {
			s, sel, a, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
			switch action {
			case "latch":
				require.True(t, s.TryLatch(a.ID, sel.CandidateFingerprint, a.IdentityRevision))
			case "disabled":
				s.FailAccount(a.ID)
			default:
				switch action {
				case "K":
					a.IdentityRevision++
				case "E":
					a.FailureEpoch++
				case "template":
					tpl := *a.Template
					tpl.ID++
					a.Template, a.TemplateID = &tpl, tpl.ID
				case "identity":
					a.Ext = codexExt("replacement")
				}
				require.NoError(t, s.reload(t.Context()))
				s.compileOnce()
			}
			require.EqualValues(t, 3, sel.Handle.Credential().IdentityRevision)
			require.EqualValues(t, 8, sel.Handle.Credential().FailureEpoch)
			_, ok := s.AdmitNextRound(sel)
			require.False(t, ok)
			s.ReportQuota(t.Context(), sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
			require.Empty(t, s.health.View())
		})
	}
}

func TestQuotaPendingBounded(t *testing.T) {
	s, _, _, _, _ := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
	m := s.loader.(*memLoader)
	for i := range healthCleanupBound + 1 {
		id := int64(1000 + i)
		m.byGroup[id] = []*domain.Account{codexAcc(id, domain.FormatOpenAIResponses, "m", 1, "installation")}
	}
	ctx := t.Context()
	require.NoError(t, s.reload(ctx))
	s.compileOnce()
	var calls []string
	var budget time.Time
	s.health.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			if cmd.Name() != "eval" || cmd.Args()[1] != healthQuotaLua {
				return next(ctx, cmd)
			}
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), time.Second)
			if !budget.IsZero() {
				require.Equal(t, budget, deadline)
			}
			calls = append(calls, cmd.Args()[3+len(healthKeys)].(string))
			return errors.New("unavailable")
		}
	}))
	for i := range healthCleanupBound + 1 {
		id := int64(1000 + i)
		sel, err := s.Select(id, domain.FormatOpenAIResponses, "m")
		require.NoError(t, err)
		s.ReportQuota(ctx, sel, QuotaSource(sel), id, "usage_limit_reached", time.Time{})
		sel.Handle.Release()
	}
	require.Len(t, calls, healthCleanupBound+1)
	first, last := calls[0], calls[healthCleanupBound]
	calls = nil
	canceled, stop := context.WithCancel(ctx)
	stop()
	s.RetryPendingQuota(canceled) // put the unvisited prefix back before the tail
	require.Empty(t, calls)
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	budget, _ = limited.Deadline()
	s.RetryPendingQuota(limited)
	require.Len(t, calls, healthCleanupBound)
	require.Equal(t, first, calls[0])
	calls = nil
	s.RetryPendingQuota(limited)
	require.Len(t, calls, healthCleanupBound)
	require.Equal(t, last, calls[0], "failed writers go behind previously unvisited accounts")
}

func TestQuotaPending(t *testing.T) {
	for _, failure := range []string{"before write", "lost receipt", "recover", "stronger bound"} {
		t.Run(failure, func(t *testing.T) {
			s, sel, a, now, advance := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
			h, ctx := s.health, t.Context()
			key := HealthKey{7, "*", sel.CandidateFingerprint, 3}
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var writes atomic.Int32
			h.client.AddHook(healthRedisHook(func(next redis.ProcessHook) redis.ProcessHook {
				return func(ctx context.Context, cmd redis.Cmder) error {
					if cmd.Name() != "eval" || cmd.Args()[1] != healthQuotaLua || writes.Add(1) != 1 {
						return next(ctx, cmd)
					}
					if failure == "lost receipt" {
						if err := next(ctx, cmd); err != nil {
							return err
						}
					}
					close(entered)
					select {
					case <-resume:
					case <-ctx.Done():
						return ctx.Err()
					}
					return errors.New("simulated lost write or receipt")
				}
			}))
			origin := QuotaSource(sel)
			firstUntil := now.Add(10 * time.Minute)
			go func() {
				defer close(done)
				s.ReportQuota(ctx, sel, origin, 20, "usage_limit_reached", time.Time{})
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("no quota write")
			}
			require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "q", key.Identity, 3))
			_, ok := s.AdmitNextRound(sel)
			require.False(t, ok)
			_, err := s.Select(10, domain.FormatOpenAIResponses, "m")
			require.Error(t, err)
			if failure == "stronger bound" {
				firstUntil = now.Add(2 * time.Hour)
				s.ReportQuota(ctx, sel, origin, 20, "usage_limit_reached", firstUntil)
			}
			require.EqualValues(t, 1, writes.Load())
			close(resume)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("quota write did not return")
			}
			require.Empty(t, s.cfg.QuotaQueue.ch, "pending is not a confirmed window request")
			require.Equal(t, StateRetryAfter, h.EffectiveState(a.ID, "q", key.Identity, 3))
			advance(time.Minute)
			if failure == "before write" {
				// Local blocking starts immediately, but only the first successful
				// Redis TIME anchors shared protection. A lost reply must not slide it.
				firstUntil = now.Add(10 * time.Minute)
			}
			if failure == "recover" {
				_, err := h.ClearAccount(ctx, a.ID)
				require.NoError(t, err)
			}
			require.NoError(t, h.Sync(ctx))
			s.RetryPendingQuota(ctx)
			if failure == "recover" {
				require.Empty(t, h.View())
				require.EqualValues(t, 1, writes.Load())
				require.Empty(t, s.cfg.QuotaQueue.ch)
				return
			}
			require.Equal(t, firstUntil.UnixMilli(), h.View()[key].ExpiresAt)
			raw, err := h.client.HGet(ctx, healthQuotaHash, key.String()).Result()
			require.NoError(t, err)
			r, err := parseQuotaRecord(raw)
			require.NoError(t, err)
			require.Equal(t, firstUntil.UnixMilli(), r.NextCheckAt)
			require.EqualValues(t, 1, r.Stage)
			if failure == "lost receipt" {
				require.EqualValues(t, 1, writes.Load(), "sync confirms the original write without replay")
			}
			require.Len(t, s.cfg.QuotaQueue.ch, 1)
			task := <-s.cfg.QuotaQueue.ch
			gen, err := h.CompleteQuotaWindow(ctx, task, now.Add(3*time.Hour))
			require.NoError(t, err)
			require.Positive(t, gen, "only the confirmed round's origin can apply a window")
			require.Equal(t, now.Add(3*time.Hour).UnixMilli(), h.View()[key].ExpiresAt)
		})
	}
}

func TestQuotaPendingExistingRound(t *testing.T) {
	for _, bound := range []time.Duration{0, time.Hour} {
		t.Run(bound.String(), func(t *testing.T) {
			s, sel, a, now, _ := quotaScheduler(t, credential.TypeCodexOAuth, domain.RuleThen{})
			h, ctx := s.health, t.Context()
			key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
			// A peer won the round, but this replica has not synced its write yet.
			quotaApply(t, h, quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Origin: QuotaSource(sel), Op: quotaExhausted}, true)
			s.ReportQuota(ctx, sel, QuotaSource(sel), 20, "usage_limit_reached", now.Add(bound))
			require.NoError(t, h.Sync(ctx))
			s.RetryPendingQuota(ctx)
			require.Equal(t, now.Add(max(bound, 10*time.Minute)).UnixMilli(), h.View()[key].ExpiresAt)
			require.Empty(t, s.cfg.QuotaQueue.ch, "rejected duplicates and acknowledged bound-only updates are not new rounds")
		})
	}
}

func TestQuotaPendingLostReceiptReview(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeCodexPAT, credential.TypeSIWC} {
		t.Run(string(typ), func(t *testing.T) {
			s, sel, a, now, advance := quotaScheduler(t, typ, domain.RuleThen{})
			h, ctx := s.health, t.Context()
			key := HealthKey{a.ID, "*", sel.CandidateFingerprint, a.IdentityRevision}
			change := quotaChange{Key: key, FailureEpoch: a.FailureEpoch, Origin: QuotaSource(sel), Op: quotaExhausted}
			quotaApply(t, h, change, true)
			advance(10 * time.Minute)
			require.NoError(t, h.Sync(ctx))
			_, due := h.reservationHealth(key, a.FailureEpoch, *now)
			change.Origin, change.Op, change.Quality, change.Lease = due, quotaClaim, "route", time.Minute
			owner := quotaApply(t, h, change, true)
			require.NoError(t, h.publishQuota(ctx, owner))
			// Lose only the result of the winning lease's exhaustion write.
			afterHealthEval(h.client, func(cmd *redis.Cmd) { cmd.SetVal(nil) })
			s.ReportQuota(ctx, sel, owner.leaseOrigin(), 20, "usage_limit_reached", time.Time{})
			require.Empty(t, s.cfg.QuotaQueue.ch)
			for range 2 {
				require.NoError(t, h.Sync(ctx))
				s.RetryPendingQuota(ctx)
			}
			require.Equal(t, now.Add(5*time.Hour).UnixMilli(), h.View()[key].ExpiresAt)
			enqueued, dropped, _ := s.cfg.QuotaQueue.Stats()
			require.Zero(t, dropped)
			if typ == credential.TypeSIWC {
				require.Zero(t, enqueued)
				return
			}
			require.EqualValues(t, 1, enqueued)
			task := <-s.cfg.QuotaQueue.ch
			gen, err := h.CompleteQuotaWindow(ctx, task, now.Add(time.Hour))
			require.NoError(t, err)
			require.Positive(t, gen)
			require.Equal(t, now.Add(time.Hour).UnixMilli(), h.View()[key].ExpiresAt)
		})
	}
}

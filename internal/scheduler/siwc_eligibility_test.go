// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

func TestSIWCReviewTicket(t *testing.T) {
	for _, sel := range []*Selection{nil, {}, {Handle: (*selection)(nil)}, {Handle: &selection{}}} {
		_, ok := SIWCReviewFor(sel)
		require.False(t, ok)
	}
	a := threeEgresses(siwcAcc(1, 3))
	a.TemplateID, a.Template.ID, a.IdentityRevision, a.FailureEpoch = 11, 11, 3, 8
	mapped := strings.Repeat("m", domain.ProbeMaxModelLen)
	a.Template.ModelMapping = domain.ModelMapping{"m": {MappedModel: mapped, Mode: domain.ModelMappingModeExplicit}}
	s := proxySched(t, newFakeEgressPool(), a)
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(domain.FormatOpenAIResponses), "m"),
		Execution{ApplyModelMapping: true, HasAffinity: true, AffinityHash: 1}, Eligibility{})
	require.NoError(t, err)
	sel, _, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	defer sel.Handle.Release()
	_, ok := SIWCReviewFor(sel)
	require.False(t, ok, "provisional multi-egress lease is not direct")
	require.NoError(t, FinalizeEgress(&plan, sel, EgressHint{}))
	dispatchedPin := DispatchedEgress(&plan)
	require.EqualValues(t, 8, dispatchedPin.ProxyID)

	// A reload during the read must not lend its fences to this dispatch.
	a.IdentityRevision, a.FailureEpoch = 4, 9
	require.NoError(t, s.reload(t.Context()))
	s.compileOnce()
	ticket, ok := SIWCReviewFor(sel)
	require.True(t, ok)
	require.Equal(t, dispatchedPin, ticket.Egress)
	require.Equal(t, mapped, ticket.Model)
	require.NotSame(t, unsafe.StringData(sel.Model), unsafe.StringData(ticket.Model))
	require.EqualValues(t, 1, ticket.AccountID)
	require.EqualValues(t, 11, ticket.TemplateID)
	require.EqualValues(t, 3, ticket.IdentityRevision)
	require.EqualValues(t, 8, ticket.FailureEpoch)
	require.Equal(t, sel.CandidateFingerprint, ticket.Fingerprint)
	require.Nil(t, s.SIWCReviewEgress(ticket))
	sel.Handle.Release()
	_, ok = SIWCReviewFor(sel)
	require.False(t, ok)
}

func TestSIWCReviewTicketRejectsInvalidDispatch(t *testing.T) {
	for _, a := range []*domain.Account{oauthAcc(1, 1), acc(1, tpl(1, domain.FormatOpenAIResponses, []string{"m"}), 1)} {
		s := newTestScheduler(t, []*domain.Account{a})
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
		require.NoError(t, err)
		_, ok := SIWCReviewFor(sel)
		sel.Handle.Release()
		require.False(t, ok)
		// Matching the fingerprint alone cannot establish the upstream face.
		wrong := domain.SIWCReviewTicket{AccountID: a.ID, TemplateID: a.TemplateID, IdentityRevision: a.IdentityRevision,
			FailureEpoch: a.FailureEpoch, Fingerprint: sel.CandidateFingerprint, Model: sel.Model}
		require.Nil(t, s.SIWCReviewEgress(wrong))
		require.False(t, wrong.MatchesAccount(a))
	}
	s := proxySched(t, newFakeEgressPool(), siwcAcc(1, 1))
	sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer sel.Handle.Release()
	for _, model := range []string{"", "  ", "\xff", strings.Repeat("x", domain.ProbeMaxModelLen+1)} {
		sel.Model = model
		_, ok := SIWCReviewFor(sel)
		require.False(t, ok)
	}
	sel.Model = "m"
	sel.ProxyID = new(int64(7))
	_, ok := SIWCReviewFor(sel)
	require.False(t, ok, "proxy ID with a direct client")
	sel.ProxyID = nil
	for _, client := range []*egressapi.Client{nil, {}, newFakeEgressPool().For(egressTestProxy().EgressSpec())} {
		sel.Egress = client
		_, ok := SIWCReviewFor(sel)
		require.False(t, ok, "cannot prove direct dispatch")
	}
}

func TestSIWCReviewEgress(t *testing.T) {
	for _, mode := range []string{"direct", "single", "multi", "alias"} {
		t.Run(mode, func(t *testing.T) {
			a := siwcAcc(1, 3)
			switch mode {
			case "single":
				a.Proxy = egressTestProxy()
				a.ProxyID = new(a.Proxy.ID)
			case "multi", "alias":
				threeEgresses(a)
				if mode == "alias" {
					*a.AdditionalProxies[0] = *a.Proxy
					a.AdditionalProxies[0].ID = 8
				}
			}
			sched := proxySched(t, newFakeEgressPool(), a)
			plan, err := sched.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(domain.FormatOpenAIResponses), "m"),
				Execution{HasAffinity: true, AffinityHash: 1}, Eligibility{})
			require.NoError(t, err)
			sel, _, err := sched.ReserveAttempt(&plan)
			require.NoError(t, err)
			defer sel.Handle.Release()
			if mode == "alias" {
				require.True(t, PinReservedEgress(&plan, domain.EgressPin{ProxyID: 8, Key: a.Proxy.EgressSpec().Key()}))
			}
			require.NoError(t, FinalizeEgress(&plan, sel, EgressHint{}))
			chosen := sel.Egress
			ticket, ok := SIWCReviewFor(sel)
			require.True(t, ok)
			require.Equal(t, DispatchedEgress(&plan), ticket.Egress)
			sel.Handle.Release()
			require.Same(t, chosen, sched.SIWCReviewEgress(ticket))
			require.True(t, ticket.MatchesAccount(a))
			requirePoolIdle(t, sched.View().static.identityPools.Lookup(a.ID))
			require.Zero(t, plan.reserved.lease.acc.capacity.concurrency.Load())

			stale := ticket
			stale.Egress.Key[0] ^= 1
			require.Nil(t, sched.SIWCReviewEgress(stale))
			require.False(t, stale.MatchesAccount(a))
			stale = ticket
			stale.Egress.ProxyID = 99
			require.Nil(t, sched.SIWCReviewEgress(stale))
			require.False(t, stale.MatchesAccount(a))
			if mode != "direct" {
				stale.Egress = domain.EgressPin{}
				require.Nil(t, sched.SIWCReviewEgress(stale), "no auxiliary direct fallback")
				require.False(t, stale.MatchesAccount(a))
			}
			switch mode {
			case "multi":
				synctest.Test(t, func(t *testing.T) {
					require.True(t, NoteProxyFailure(&plan, &egressapi.ProxyFailure{Key: ticket.Egress.Key}, time.Now()))
					require.Nil(t, sched.SIWCReviewEgress(ticket), "another usable member cannot stand in")
				})
			case "alias":
				require.EqualValues(t, 8, ticket.Egress.ProxyID)
				next := threeEgresses(siwcAcc(1, 3))
				*next.AdditionalProxies[0] = *a.AdditionalProxies[0]
				next.AdditionalProxies[0].Enabled = false
				sched.loader.(*memLoader).set(10, []*domain.Account{next})
				require.NoError(t, sched.reload(t.Context()))
				sched.compileOnce()
				require.Nil(t, sched.SIWCReviewEgress(ticket), "same spec on ID 7 does not keep ID 8 alive")
				require.False(t, ticket.MatchesAccount(next))
			default:
				chosen.MarkDetached()
				require.Nil(t, sched.SIWCReviewEgress(ticket))
			}
		})
	}
}

func TestSIWCReviewEgressCurrentAccount(t *testing.T) {
	makeAccount := func() *domain.Account { return threeEgresses(siwcAcc(1, 3)) }
	a := makeAccount()
	s := proxySched(t, newFakeEgressPool(), a)
	sel := reserveEgress(t, s, domain.FormatOpenAIResponses, "m", Execution{HasAffinity: true, AffinityHash: 1})
	ticket, ok := SIWCReviewFor(sel)
	sel.Handle.Release()
	require.True(t, ok)
	require.EqualValues(t, 8, ticket.Egress.ProxyID)
	require.False(t, ticket.MatchesAccount(nil))
	require.Nil(t, new(Scheduler).SIWCReviewEgress(ticket))

	for _, tc := range []struct {
		name   string
		change func(*domain.Account)
	}{
		{"disabled", func(b *domain.Account) { b.Enabled = false }},
		{"failed", func(b *domain.Account) { b.FailedAt = new(time.Time) }},
		{"K", func(b *domain.Account) { b.IdentityRevision++ }},
		{"E", func(b *domain.Account) { b.FailureEpoch++ }},
		{"identity", func(b *domain.Account) { b.Ext.CodexAccountID = new("other") }},
		{"template", func(b *domain.Account) { b.TemplateID++; b.Template.ID++ }},
		{"different face", func(b *domain.Account) { b.Template.CredentialType = credential.TypeCodexOAuth }},
		{"member missing", func(b *domain.Account) { b.AdditionalProxies[0] = nil }},
		{"member disabled", func(b *domain.Account) { b.AdditionalProxies[0].Enabled = false }},
		{"member removed", func(b *domain.Account) {
			b.AdditionalProxyIDs, b.AdditionalProxies = b.AdditionalProxyIDs[1:], b.AdditionalProxies[1:]
		}},
		{"same ID new spec", func(b *domain.Account) { b.AdditionalProxies[0].Port++ }},
		{"wrong position", func(b *domain.Account) {
			b.AdditionalProxies[0], b.AdditionalProxies[1] = b.AdditionalProxies[1], b.AdditionalProxies[0]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := makeAccount()
			tc.change(b)
			require.False(t, ticket.MatchesAccount(b))
			next := proxySched(t, newFakeEgressPool(), b)
			require.Nil(t, next.SIWCReviewEgress(ticket))
		})
	}
	for _, change := range []func(*domain.Account){
		func(b *domain.Account) { b.DeletedAt = new(time.Time) },
		func(b *domain.Account) { b.Template = nil },
		func(b *domain.Account) { b.Template.DeletedAt = new(time.Time) },
		func(b *domain.Account) { b.Template.ID++ },
		func(b *domain.Account) { b.Ext = nil },
		func(b *domain.Account) { b.Ext.CredentialType = credential.TypeCodexOAuth },
		func(b *domain.Account) { b.Ext.AccountID++ },
	} {
		b := makeAccount()
		change(b)
		require.False(t, ticket.MatchesAccount(b))
	}
	rotated := makeAccount()
	rotated.Ext.CodexOAuthToken = new("rotated")
	rotated.Proxy = nil // first unavailable; ID 8 is still the dispatched line
	require.True(t, ticket.MatchesAccount(rotated))
	s.SetSupplierAdmission(&fakeSupplierAdmission{reject: map[int64]bool{a.ID: true}})
	require.Nil(t, s.SIWCReviewEgress(ticket))
	s.SetSupplierAdmission(nil)
	require.Same(t, sel.Egress, s.SIWCReviewEgress(ticket))
	require.True(t, s.TryLatch(a.ID, ticket.Fingerprint, ticket.IdentityRevision))
	require.Nil(t, s.SIWCReviewEgress(ticket))
	next := proxySched(t, newFakeEgressPool(), makeAccount())
	next.FailAccount(a.ID)
	require.Nil(t, next.SIWCReviewEgress(ticket))
}

func TestSIWCReviewQuota(t *testing.T) {
	s, sel, a, now, advance := quotaScheduler(t, credential.TypeSIWC, domain.RuleThen{})
	ticket, ok := SIWCReviewFor(sel)
	require.True(t, ok)
	key := HealthKey{a.ID, "*", ticket.Fingerprint, a.IdentityRevision}
	h := s.health
	_, err := h.Throttle(t.Context(), key, StateOPEN, time.Minute)
	require.NoError(t, err)
	require.Same(t, sel.Egress, s.SIWCReviewEgress(ticket), "ordinary 5xx cooldown is not quota")
	base := h.view.Load()
	for _, row := range []healthRow{
		{State: StateReady, pending: &pendingQuota{}},
		{State: StateReady, isolated: true, quota: &quotaRecord{FailureEpoch: a.FailureEpoch}, origin: base.origin},
	} {
		e := base.edit(healthStamp{healthEpoch: base.epoch})
		e.put(key, row)
		h.view.Store(&e.healthView)
		require.Nil(t, s.SIWCReviewEgress(ticket))
	}
	h.view.Store(base)
	s.ReportQuota(t.Context(), sel, QuotaSource(sel), 20, "usage_limit_reached", time.Time{})
	sel.Handle.Release()
	require.Nil(t, s.SIWCReviewEgress(ticket))
	advance(10 * time.Minute)
	require.NoError(t, h.Sync(t.Context()))
	require.Nil(t, s.SIWCReviewEgress(ticket), "a due quota review is still a barrier")
	plan := halfOpenPlan(t, s)
	pick, attempt, err := s.ReserveFirst(&plan, &FirstReservation{Entered: *now})
	require.NoError(t, err)
	defer pick.Handle.Release()
	_, ok = SIWCReviewFor(pick)
	require.False(t, ok)
	check, ok := s.ClaimQuota(t.Context(), pick, attempt.QualityClassID, time.Minute)
	require.True(t, ok)
	_, ok = SIWCReviewFor(pick)
	require.False(t, ok)
	require.Nil(t, s.SIWCReviewEgress(ticket))
	check.Finish(t.Context(), true)
	require.Same(t, pick.Egress, s.SIWCReviewEgress(ticket))
}

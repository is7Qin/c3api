// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
)

func TestAttemptPlan_maxAttemptsBoundExhaustsDistinctly(t *testing.T) {
	p, err := newSelectSession(AttemptPlanIdentity{}, &RouteDecision{
		Primary: ccPrimary(1, 2, 3, 4, 5),
	}, Execution{MaxAttempts: 2}, Eligibility{})
	require.NoError(t, err)
	a1, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	require.Equal(t, uint8(1), a1.Ordinal)
	a2, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	require.Equal(t, uint8(2), a2.Ordinal)
	_, err = p.Reserve(func(int64) bool { return true })
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)
	require.NotErrorIs(t, err, api.ErrNoAvailable)
}

func TestAttemptPlan_maxAttemptsNormalization(t *testing.T) {
	full := mustNewAttemptPlan(t, AttemptPlanIdentity{}, &RouteDecision{
		Primary: ccPrimary(1, 2, 3, 4, 5, 6, 7, 8, 9, 10),
	})
	n := 0
	for {
		_, err := full.Reserve(func(int64) bool { return true })
		if err != nil {
			require.ErrorIs(t, err, api.ErrAttemptsExhausted)
			break
		}
		n++
		require.LessOrEqual(t, n, MaxAttemptPlanAccounts)
	}
	require.Equal(t, MaxAttemptPlanAccounts, n)

	clamped, err := newSelectSession(AttemptPlanIdentity{}, &RouteDecision{
		Primary: ccPrimary(1, 2, 3, 4, 5, 6, 7, 8, 9),
	}, Execution{MaxAttempts: 200}, Eligibility{})
	require.NoError(t, err)
	c := 0
	for {
		_, err := clamped.Reserve(func(int64) bool { return true })
		if err != nil {
			break
		}
		c++
	}
	require.Equal(t, MaxAttemptPlanAccounts, c)
}

func TestAttemptPlan_abandonedReservationRefundsBudget(t *testing.T) {
	p, err := newSelectSession(AttemptPlanIdentity{RequestID: "req"}, &RouteDecision{
		Primary: ccPrimary(1, 2),
	}, Execution{MaxAttempts: 1}, Eligibility{})
	require.NoError(t, err)
	p.AbandonLastAttempt()
	a1, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	require.Equal(t, int64(1), a1.AccountID)
	require.Equal(t, uint8(1), a1.Ordinal)
	require.Equal(t, "req:1", a1.AttemptID)
	p.AbandonLastAttempt()
	a2, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	require.Equal(t, int64(2), a2.AccountID, "scan advances past the abandoned candidate")
	require.Equal(t, uint8(1), a2.Ordinal, "the refunded slot is reused, not a second attempt")
	require.Equal(t, "req:1", a2.AttemptID)
	_, err = p.Reserve(func(int64) bool { return true })
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "the bound dispatch still consumes the single slot")
}

func TestAttemptPlan_previousLinkageSurvivesReserveAndAbandon(t *testing.T) {
	p := mustNewAttemptPlan(t, AttemptPlanIdentity{RequestID: "req"}, &RouteDecision{
		Primary: ccPrimary(1, 2, 3),
	})
	first, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	second, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	require.Equal(t, first.AttemptID, *second.PreviousAttemptID)
	require.Equal(t, first.AccountID, *second.PreviousAccountID)

	p.AbandonLastAttempt()
	third, err := p.Reserve(func(int64) bool { return true })
	require.NoError(t, err)
	require.Equal(t, first.AttemptID, *second.PreviousAttemptID)
	require.Equal(t, first.AttemptID, *third.PreviousAttemptID)
	require.Equal(t, first.AccountID, *third.PreviousAccountID)
}

func TestAttemptPlan_rejectsDoNotConsumeAttemptBudget(t *testing.T) {
	primary := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	p, err := newSelectSession(AttemptPlanIdentity{}, &RouteDecision{Primary: ccPrimary(primary...)}, Execution{MaxAttempts: 2}, Eligibility{})
	require.NoError(t, err)
	a, err := p.Reserve(func(id int64) bool { return id == 11 })
	require.NoError(t, err)
	require.Equal(t, int64(11), a.AccountID)
	require.Equal(t, uint8(1), a.Ordinal)
	a2, err := p.Reserve(func(id int64) bool { return id == 12 })
	require.NoError(t, err)
	require.Equal(t, uint8(2), a2.Ordinal)
	_, err = p.Reserve(func(int64) bool { return true })
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)
}

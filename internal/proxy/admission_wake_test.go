// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

func holdFourForWake(t *testing.T, f *admissionFixture, layer string) (*admission.Signal, func()) {
	t.Helper()
	m := activeKey(1, 1, 10)
	if layer != "account" {
		limit := &m.UserMaxConc
		if layer == "key" {
			limit = &m.KeyMaxConc
		}
		*limit = 4
		f.auth.Upsert("ck-1", m)
		for range 4 {
			holdAdmissionGate(t, f.Proxy, "ck-1")
		}
		snap := f.auth.gate.store.Load()
		counter := snap.users[1]
		if layer == "key" {
			counter = snap.keys[1]
		}
		return &counter.availability, func() { *limit = 5; f.auth.Upsert("ck-1", m) }
	}
	// A watched reservation returns the actual shared runtime signal.
	const format = domain.FormatOpenAIChat
	m.UserMaxConc = 8
	f.auth.Upsert("ck-1", m)
	setLimit := func(n int) { f.accounts[0].MaxConcurrency = n; f.reload(t) }
	setLimit(4)
	plan, err := f.newPlan(api.AttemptPlanIdentity{RequestID: "holder"}, scheduler.RouteRefFor(10, string(format), "gpt-4o"), scheduler.Execution{}, scheduler.Eligibility{})
	require.NoError(t, err)
	first := scheduler.FirstReservation{Watch: f.waiting.Begin(1, 1, 8, 0, 0)}
	sel, _, err := f.sched.ReserveFirst(&plan, &first)
	require.NoError(t, err)
	t.Cleanup(sel.Handle.Release)
	first.Watch.Close()
	for range 3 {
		f.hold(t, format)
	}
	return first.Reserved, func() { setLimit(5) }
}

// Deliver a hint for seat 5 but let the winner see a live limit of 4. Losing
// the retry must not depend on successfully linking or keeping a new watch.
func TestAdmissionConcLostRetry(t *testing.T) {
	for _, layer := range []string{"user", "key", "account"} {
		for _, exit := range []string{"cancel", "queue_full"} {
			t.Run(layer+"/"+exit, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { testLostRetry(t, layer, exit) })
			})
		}
	}
}

func testLostRetry(t *testing.T, layer, exit string) {
	f := newAdmissionRoute(t, domain.FormatOpenAIChat)
	defer f.StopAdmission()
	f.waiting = admission.New(2)
	signal, open := holdFourForWake(t, f, layer)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, b := httptest.NewRecorder(), httptest.NewRecorder()
	go f.HandleChat(a, chatReq("ck-1").WithContext(ctx))
	synctest.Wait()
	go f.HandleChat(b, chatReq("ck-1"))
	synctest.Wait()
	n, _ := f.waiting.Depth()
	require.Equal(t, 2, n)
	view := admission.Capacity{Limit: 5, Instances: 1}
	if layer == "user" {
		view.UserLimit = func(int64) (int, bool) { return 5, true }
	}
	var filler *admission.Ticket
	f.auth.gate.SetInstancesProvider(gateOnN(func() {
		f.auth.gate.SetInstancesProvider(nil)
		// A's ticket is refunded, but the retry still owns the hint.
		signal.Reconcile(4, view)
		if exit == "queue_full" {
			filler = f.waiting.Begin(2, 2, 1, 1, 0)
		}
	}))
	signal.Reconcile(4, view)
	synctest.Wait()
	if exit == "queue_full" {
		require.NotNil(t, filler)
		filler.Close()
		require.Equal(t, 429, a.Code)
		require.EqualValues(t, 1, f.admission.full.Load())
	} else {
		require.EqualValues(t, 3, f.admission.user.Load()+f.admission.key.Load()+f.admission.account.Load())
		cancel()
		synctest.Wait()
		require.EqualValues(t, 1, f.admission.cancelled.Load())
	}
	open()
	signal.Reconcile(4, view)
	synctest.Wait()
	require.EqualValues(t, 1, f.admission.admitted.Load(), "B must wake without a local release")
	require.Equal(t, 200, b.Code, b.Body.String())
	require.Len(t, f.calls, 1)
	require.Zero(t, f.admission.timeout.Load())
	require.False(t, signal.Pending(), "a matched retry must settle exactly once")
}

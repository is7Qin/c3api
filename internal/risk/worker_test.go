// SPDX-License-Identifier: AGPL-3.0-or-later

package risk

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestRiskWorkerBoundaries(t *testing.T) {
	ctx, clock := t.Context(), base
	mr := miniredis.RunT(t)
	a, b := pair(t, testRedis(t, mr.Addr()), &clock, 5)
	for _, session := range []string{"", strings.Repeat("x", 257), "sk-credential", "mk-secret", "\x00"} {
		a.Observe(event(session))
	}
	bad := event("valid")
	bad.Source = "cookie"
	a.Observe(bad)
	bad.KeyID, bad.Source = 0, "session-id"
	a.Observe(bad)
	require.Empty(t, a.queue)
	big := strings.Repeat("x", 1<<20)
	ev := event(big[:32])
	ev.Model = big[:64]
	a.Observe(ev)
	got := <-a.queue
	require.NotSame(t, unsafe.StringData(big), unsafe.StringData(got.Session))
	require.NotSame(t, unsafe.StringData(big), unsafe.StringData(got.Model))
	require.Equal(t, ev.Model, got.Model)
	for range 4097 {
		a.Observe(event("burst"))
	}
	require.Len(t, a.queue, 4096)
	require.Equal(t, int64(1), a.Stats().(stats).QueueDropped)
	require.NoError(t, a.Close(ctx))
	require.NoError(t, a.Close(ctx))
	a.Observe(event("closed"))
	require.Empty(t, a.queue)
	require.False(t, a.CanObserve())
	require.Error(t, a.Start(ctx))
	require.Equal(t, 4096, search(t, b, domain.RiskFilter{}).Rows[0].Count)
	clock = clock.Add(time.Second)
	b.tick(ctx)
	b.Observe(event("uncertain"))
	mr.SetError("sensitive backend error")
	b.tick(ctx)
	_, err := b.Search(ctx, domain.RiskFilter{})
	require.ErrorIs(t, err, domain.ErrRiskUnavailable)
	require.NotContains(t, err.Error(), "sensitive")
	require.Equal(t, int64(1), b.Stats().(stats).WriteLost)
	require.Positive(t, b.Stats().(stats).SyncErrors)
	require.True(t, b.Match(1, "burst", clock, clock))
	require.False(t, b.Match(1, "uncertain", clock, clock))
	mr.SetError("")
	b.tick(ctx)
	require.Equal(t, 1, search(t, b, domain.RiskFilter{}).Total)
	b.Observe(event("too-late"))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, b.Close(canceled), context.Canceled)
	require.Empty(t, b.queue)
	require.Equal(t, int64(2), b.Stats().(stats).WriteLost)
}

func TestRiskWorkerCloseTimeout(t *testing.T) {
	ctx := t.Context()
	started, resume := make(chan struct{}), make(chan struct{})
	s := &settings{}
	e := New(s, testRedis(t, miniredis.RunT(t).Addr()), nil)
	require.NoError(t, e.SavePolicy(ctx, domain.RiskPolicy{Mode: "observe", TTLHours: 1, Capacity: 1}))
	first := true
	s.read = func() {
		if first {
			first = false
			return
		}
		close(started)
		<-resume
	}
	require.NoError(t, e.Start(ctx))
	e.Wake()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not enter reload")
	}
	e.Observe(event("queued-during-reload"))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err := e.Close(canceled)
	close(resume)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-e.done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
	require.Empty(t, e.queue)
	require.Equal(t, int64(1), e.Stats().(stats).WriteLost)
	require.ErrorIs(t, e.Close(ctx), context.Canceled)
	require.Equal(t, int64(1), e.Stats().(stats).WriteLost)
}

func TestRiskWorkerWake(t *testing.T) {
	ctx := t.Context()
	s := &settings{}
	require.NoError(t, New(s, nil, nil).SavePolicy(ctx, domain.RiskPolicy{Mode: "enforce", TTLHours: 24, Capacity: 50}))
	s.err = errors.New("offline")
	mr := miniredis.RunT(t)
	e := New(s, testRedis(t, mr.Addr()), nil)
	e.now = func() time.Time { return base }
	require.NoError(t, e.Start(ctx))
	t.Cleanup(func() { require.NoError(t, e.Close(context.Background())) })
	require.Error(t, e.Start(ctx))
	require.False(t, e.Enforcing())
	_, err := e.Policy(ctx)
	require.ErrorIs(t, err, domain.ErrRiskUnavailable)
	_, err = e.Search(ctx, domain.RiskFilter{})
	require.ErrorIs(t, err, domain.ErrRiskUnavailable)
	s.mu.Lock()
	s.err = nil
	s.mu.Unlock()
	e.Wake()
	require.Eventually(t, e.Enforcing, 5*time.Second, time.Millisecond)
	e.Observe(event("started"))
	e.Wake()
	now := base.Add(time.Second)
	require.Eventually(t, func() bool { return e.Match(1, "started", now, now) }, 5*time.Second, time.Millisecond)
	e.Observe(event("drained"))
	require.NoError(t, e.Close(ctx))
	require.Equal(t, 2, search(t, e, domain.RiskFilter{}).Total)
}

func BenchmarkRisk(b *testing.B) {
	e := New(&settings{}, nil, nil)
	e.now = func() time.Time { return base }
	m := mark{base.UnixMicro(), base.Add(time.Hour).UnixMicro()}
	build := func() *view {
		ed := new(viewEdit)
		ed.policy = domain.RiskPolicy{Mode: "enforce", TTLHours: 1, Capacity: 100000}
		for i := range 100000 {
			ed.set(digest(int64(i+1), "session"), m)
		}
		return &ed.view
	}
	b.Run("Compact100K", func(b *testing.B) {
		e.view.Store(nil) // exclude the previous repeat's 100k execution view
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		e.view.Store(build())
		runtime.GC()
		runtime.ReadMemStats(&after)
		for b.Loop() {
			e.view.Store(build())
		}
		b.ReportMetric(float64(after.HeapAlloc)-float64(before.HeapAlloc), "retained-B")
	})
	if e.view.Load().policy.Mode == "" {
		e.view.Store(build())
	}
	now := base.Add(time.Minute)
	for _, tc := range []struct {
		name string
		id   int64
	}{{"Hit", 12345}, {"Miss", 100001}} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				e.Match(tc.id, "session", now, now)
			}
		})
	}
	for _, n := range []int{1, 16, 256} {
		b.Run(fmt.Sprintf("Update%d", n), func(b *testing.B) {
			ids := make([]sessionID, n)
			for i := range ids {
				ids[i] = digest(int64(i+1), "session")
			}
			for b.Loop() {
				ed := viewEdit{view: *e.view.Load()}
				m.until++
				for _, id := range ids {
					ed.set(id, m)
				}
				e.view.Store(&ed.view)
			}
		})
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package risk

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

var base = time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)

type settings struct {
	mu   sync.Mutex
	row  *domain.Setting
	err  error
	read func()
}

func (s *settings) GetSetting(_ context.Context, key string) (*domain.Setting, error) {
	s.mu.Lock()
	row, err, read := s.row, s.err, s.read
	s.mu.Unlock()
	if read != nil {
		read()
	}
	if row != nil && key != row.Key {
		return nil, nil
	}
	return row, err
}

func (s *settings) WriteRiskPolicyCAS(_ context.Context, key string, old *domain.Setting, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || s.row != old {
		return false, s.err
	}
	s.row = &domain.Setting{Key: key, Type: domain.SettingTypeString, Value: value}
	return true, nil
}

func TestRiskPolicy(t *testing.T) {
	ctx, store := t.Context(), &settings{}
	e := New(store, nil, nil)
	require.Nil(t, domain.DefaultSetting("risk.cyber_policy"))
	require.False(t, e.CanObserve())
	e.reload(ctx)
	got, err := e.Policy(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.RiskPolicy{Mode: "off", TTLHours: 24, Capacity: 100000}, got)
	for _, p := range []domain.RiskPolicy{
		{Mode: "Enforce", TTLHours: 24, Capacity: 1}, {Mode: "on", TTLHours: 24, Capacity: 1},
		{Mode: "observe", TTLHours: 0, Capacity: 1}, {Mode: "off", TTLHours: 169, Capacity: 1},
		{Mode: "enforce", TTLHours: 24, Capacity: 0}, {Mode: "off", TTLHours: 24, Capacity: 100001},
	} {
		require.ErrorIs(t, e.SavePolicy(ctx, p), domain.ErrRiskInvalid)
	}
	require.Nil(t, store.row)
	policy := domain.RiskPolicy{Mode: "enforce", TTLHours: 168, Capacity: 1}
	require.NoError(t, e.SavePolicy(ctx, policy))
	require.Equal(t, "risk.cyber_policy", store.row.Key)
	require.Equal(t, domain.SettingTypeString, store.row.Type)
	require.Contains(t, store.row.Value, `"generation":`)
	peer := New(store, nil, nil)
	peer.reload(ctx)
	got, err = peer.Policy(ctx)
	require.NoError(t, err)
	require.Equal(t, policy, got)
	require.True(t, peer.CanObserve())
	for _, raw := range []string{``, `null`, `{"mode":"enforce"}`, `{"mode":"enforce","ttl_hours":1.5,"capacity":1}`,
		`{"mode":"enforce","ttl_hours":2,"capacity":1}`, `{"mode":"enforce","ttl_hours":2,"capacity":1,"generation":"bad"}`,
		strings.Replace(store.row.Value, `"capacity":1`, `"capacity":1,"unknown":2`, 1),
		`{"mode":"enforce","ttl_hours":2,"capacity":1,"bad":1}`, `{"mode":"off","mode":"enforce","ttl_hours":2,"capacity":1}`,
		`{"mode":"enforce","ttl_hours":2,"capacity":100001}`, `{"mode":"yes","ttl_hours":2,"capacity":1}`} {
		store.row.Value = raw
		peer.reload(ctx)
		_, err = peer.Policy(ctx)
		require.ErrorIs(t, err, domain.ErrRiskUnavailable)
		require.False(t, peer.CanObserve())
	}
	store.err = errors.New("private settings error")
	require.ErrorIs(t, e.SavePolicy(ctx, policy), domain.ErrRiskUnavailable)
	e.reload(ctx)
	_, err = e.Policy(ctx)
	require.ErrorIs(t, err, domain.ErrRiskUnavailable)
	require.NotContains(t, err.Error(), "private")
	require.False(t, e.CanObserve())
}

func TestRiskPolicyMissedTransition(t *testing.T) {
	ctx, clock := t.Context(), base
	a, b := pair(t, testRedis(t, miniredis.RunT(t).Addr()), &clock, 2)
	a.Observe(event("active"))
	a.tick(ctx)
	b.tick(ctx)
	started := base.Add(time.Minute)
	clock = base.Add(2 * time.Minute)
	p := domain.RiskPolicy{Mode: "enforce", TTLHours: 2, Capacity: 2}
	require.NoError(t, a.SavePolicy(ctx, p))
	b.reload(ctx)
	require.True(t, b.Match(1, "active", started, clock), "TTL-only edit must not move activation")
	p.Mode = "off"
	require.NoError(t, a.SavePolicy(ctx, p))
	p.Mode = "enforce"
	require.NoError(t, a.SavePolicy(ctx, p))
	clock = clock.Add(time.Minute)
	b.reload(ctx) // missed the intermediate off, and all public fields are identical
	b.tick(ctx)
	require.False(t, b.Match(1, "active", started, clock))
	require.False(t, b.Match(1, "active", clock, clock))
	later := clock.Add(time.Second)
	require.True(t, b.Match(1, "active", later, later))
}

func TestRiskPolicyDelayedRead(t *testing.T) {
	ctx, store := t.Context(), &settings{}
	e := New(store, nil, nil)
	started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	store.read = func() { close(started); <-resume }
	go func() { defer close(done); e.reload(ctx) }()
	<-started
	store.read = nil
	p := domain.RiskPolicy{Mode: "observe", TTLHours: 1, Capacity: 100000}
	err := e.SavePolicy(ctx, p)
	close(resume)
	<-done
	require.NoError(t, err)
	got, err := e.Policy(ctx)
	require.NoError(t, err)
	require.Equal(t, p, got)
}

func TestRiskView(t *testing.T) {
	ctx := t.Context()
	e := New(&settings{}, nil, nil)
	clock := base
	e.now = func() time.Time { return clock }
	p := domain.RiskPolicy{Mode: "observe", TTLHours: 1, Capacity: 2}
	require.NoError(t, e.SavePolicy(ctx, p))
	first, before, after, now := base.Add(time.Minute), base.Add(2*time.Minute), base.Add(4*time.Minute), base.Add(5*time.Minute)
	id := digest(1, "chat")
	m := mark{first.UnixMicro(), base.Add(time.Hour).UnixMicro()}
	old := e.view.Load()
	edit := viewEdit{view: *old}
	edit.set(id, m)
	e.view.Store(&edit.view)
	require.Empty(t, old.shards[id[0]])
	require.False(t, e.Match(1, "chat", after, now))
	clock = base.Add(3 * time.Minute)
	p.Mode = "enforce"
	require.NoError(t, e.SavePolicy(ctx, p))
	require.False(t, e.Match(1, "chat", before, now))
	require.False(t, e.Match(1, "chat", clock, now))
	require.True(t, e.Match(1, "chat", after, now))
	require.False(t, e.Match(2, "chat", after, now))
	require.False(t, e.Match(1, " chat", after, now))
	require.False(t, e.Match(1, "chat", after, base.Add(time.Hour)))
	require.False(t, e.Match(1, "chat", time.Time{}, now))
	require.False(t, e.Match(1, "chat", now.Add(time.Second), now))
	clock = now
	p.TTLHours++
	require.NoError(t, e.SavePolicy(ctx, p))
	require.True(t, e.Match(1, "chat", after, now))
	old = e.view.Load()
	e.reload(ctx)
	require.Same(t, old, e.view.Load())
	long := strings.Repeat("界", 85)
	lookup := func() {
		if !e.Match(1, "chat", after, now) || e.Match(2, "chat", after, now) || e.Match(1, long, after, now) {
			t.Fatal("unstable lookup")
		}
	}
	require.Zero(t, testing.AllocsPerRun(1000, lookup))
	p.Mode = "off"
	require.NoError(t, e.SavePolicy(ctx, p))
	require.False(t, e.Match(1, "chat", after, now))
	p.Mode = "enforce"
	require.NoError(t, e.SavePolicy(ctx, p))
	require.False(t, e.Match(1, "chat", after, now))
	require.True(t, e.Match(1, "chat", now.Add(time.Second), now.Add(time.Minute)))
	fresh := viewEdit{view: *e.view.Load()}
	fresh.set(id, mark{now.Add(time.Minute).UnixMicro(), m.until})
	e.view.Store(&fresh.view)
	require.False(t, e.Match(1, "chat", now.Add(time.Minute), now.Add(2*time.Minute)))
	require.Equal(t, m, old.shards[id[0]][id])
}

func TestRiskExecutionView(t *testing.T) {
	e := New(&settings{}, nil, nil)
	e.now = func() time.Time { return base }
	policy := domain.RiskPolicy{Mode: "enforce", TTLHours: 1, Capacity: 10}
	require.NoError(t, e.SavePolicy(t.Context(), policy))
	start, now := base.Add(time.Minute), base.Add(2*time.Minute)
	id := Verify(1, "chat")
	require.False(t, (Lookup{}).Match(1, id))
	for _, empty := range []*Engine{nil, {}, e} {
		_, ok := empty.Lookup(start, now)
		require.False(t, ok)
	}
	a := digest(1, "chat")
	b := a // a second occupant of the same shard
	b[1]++
	other := a
	other[0]++
	m := mark{base.UnixMicro(), base.Add(time.Hour).UnixMicro()}
	edit := viewEdit{view: *e.view.Load()}
	edit.set(a, m)
	edit.set(a, m)
	edit.set(b, m)
	edit.set(other, mark{})
	e.view.Store(&edit.view)
	q, ok := e.Lookup(start, now)
	require.True(t, ok)
	require.True(t, q.Match(1, id))
	require.False(t, q.Match(2, id))
	require.False(t, q.Match(1, Identity{}))
	require.Zero(t, Verify(1, "ck-example"))
	require.Zero(t, Verify(0, "chat"))
	expired, _ := e.Lookup(start, base.Add(time.Hour))
	require.False(t, expired.Match(1, id), "expiry without purge")
	for _, mode := range []string{"observe", "off"} {
		policy.Mode = mode
		require.NoError(t, e.SavePolicy(t.Context(), policy))
		_, ok = e.Lookup(start, now)
		require.False(t, ok)
	}
	policy.Mode = "enforce"
	e.now = func() time.Time { return now }
	require.NoError(t, e.SavePolicy(t.Context(), policy))
	_, ok = e.Lookup(start, now)
	require.False(t, ok, "reactivation after start")
	later := now.Add(time.Minute)
	remove := viewEdit{view: *e.view.Load()}
	remove.set(b, mark{})
	remove.set(b, mark{})
	e.view.Store(&remove.view)
	require.True(t, e.Match(1, "chat", later, later), "one of two occupants left")
	last := viewEdit{view: *e.view.Load()}
	last.set(a, mark{})
	e.view.Store(&last.view)
	_, ok = e.Lookup(later, later)
	require.False(t, ok, "deleting the last mark disables lookup")
	require.True(t, q.Match(1, id), "a decision must use its immutable view, not reload it")
}

func TestRiskSessionSafety(t *testing.T) {
	for _, s := range []string{"", "\t", " 　 ", "a\n", "a\x00", "a\u0085", "\xff", strings.Repeat("a", 257),
		"ck-example", " mk-example ", "sk-test", "rk-key", "Bearer test", "Basic token", "eyJtest.token.signature", "AIzaTest", "rt-token"} {
		require.False(t, validSession(s))
	}
	for _, s := range []string{" a ", "会话", strings.Repeat("á", 128)} {
		require.True(t, validSession(s))
	}
}

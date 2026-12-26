// SPDX-License-Identifier: AGPL-3.0-or-later

package risk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func testRedis(t *testing.T, addr string) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c
}

func pair(t *testing.T, c *redis.Client, clock *time.Time, cap int) (*Engine, *Engine) {
	t.Helper()
	s := &settings{}
	a, b := New(s, c, nil), New(s, c, nil)
	a.now = func() time.Time { return *clock }
	b.now = a.now
	require.NoError(t, a.SavePolicy(t.Context(), domain.RiskPolicy{Mode: "enforce", TTLHours: 1, Capacity: cap}))
	b.reload(t.Context())
	return a, b
}

func event(session string) Event {
	return Event{KeyID: 1, UserID: 2, GroupID: 3, AccountID: 4, Model: "example-model", Source: "session-id", Session: session}
}

func search(t *testing.T, e *Engine, f domain.RiskFilter) domain.RiskPage {
	t.Helper()
	page, err := e.Search(t.Context(), f)
	require.NoError(t, err)
	return page
}

func TestRiskRedisLifecycle(t *testing.T) {
	mr := miniredis.RunT(t)
	testLifecycle(t, testRedis(t, mr.Addr()))
}

func testLifecycle(t *testing.T, c *redis.Client) {
	ctx, clock := t.Context(), base
	a, b := pair(t, c, &clock, 1)
	for i := range 100 {
		ev := event("client-session")
		ev.At = base.Add(time.Duration(100-i) * time.Millisecond)
		if i == 0 {
			ev.UserID, ev.GroupID, ev.AccountID, ev.Model, ev.Source = 21, 31, 1<<60+1, "last", "thread-id"
		}
		a.Observe(ev)
	}
	clock = clock.Add(time.Second)
	require.False(t, a.Match(1, "client-session", clock, clock))
	a.tick(ctx)
	b.tick(ctx)
	for _, e := range []*Engine{a, b} {
		require.True(t, e.Match(1, "client-session", clock, clock))
		require.False(t, e.Match(1, "client-session", base.Add(time.Millisecond), clock))
	}
	page := search(t, b, domain.RiskFilter{})
	require.True(t, page.Warning)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Rows, 1)
	row := page.Rows[0]
	count := row.Count
	require.Equal(t, 100, count)
	require.Equal(t, base.Add(time.Millisecond), row.FirstAt)
	require.Equal(t, base.Add(100*time.Millisecond), row.LastAt)
	require.Equal(t, row.LastAt.Add(time.Hour), row.ExpiresAt)
	require.Equal(t, int64(21), row.UserID)
	require.Equal(t, int64(31), row.GroupID)
	require.Equal(t, int64(1<<60+1), row.AccountID)
	require.Equal(t, "last", row.Model)
	require.Equal(t, "thread-id", row.Source)
	require.NotContains(t, row.ID, row.Session)
	old := a.view.Load()
	a.tick(ctx)
	require.Same(t, old, a.view.Load())
	clock = base.Add(20 * time.Minute)
	b.Observe(event("other"))
	b.Observe(event("client-session"))
	b.tick(ctx)
	require.Equal(t, int64(1), b.Stats().(stats).CapacityDropped)
	updated := search(t, a, domain.RiskFilter{}).Rows[0]
	require.Equal(t, 101, updated.Count)
	require.Equal(t, row.FirstAt, updated.FirstAt)
	require.Equal(t, clock.Add(time.Hour), updated.ExpiresAt)
	require.Equal(t, row.ID, updated.ID)
	// One queued event arrives after release; a later trigger in the same
	// batch must still start a new interval with the old count fenced out.
	a.Observe(event("client-session"))
	clock = clock.Add(time.Second)
	require.NoError(t, b.Release(ctx, row.ID))
	require.NoError(t, b.Release(ctx, row.ID))
	require.False(t, b.Match(1, "client-session", clock, clock))
	require.NoError(t, a.sync(ctx)) // no flush: old and fresh triggers stay in the same batch
	clock = clock.Add(time.Second)
	a.Observe(event("client-session"))
	a.tick(ctx)
	b.tick(ctx)
	fresh := search(t, a, domain.RiskFilter{}).Rows[0]
	require.Equal(t, 1, fresh.Count)
	require.Equal(t, clock, fresh.FirstAt)
	require.False(t, a.Match(1, "client-session", clock, clock))
	clock = clock.Add(time.Second)
	peer := New(a.store, c, nil)
	peer.now = a.now
	peer.reload(ctx)
	peer.tick(ctx)
	clock = clock.Add(time.Second)
	require.True(t, peer.Match(1, "client-session", clock, clock))
	b.Observe(event("client-session"))
	clock = clock.Add(time.Second)
	require.NoError(t, a.Release(ctx, row.ID))
	b.tick(ctx)
	require.Empty(t, search(t, a, domain.RiskFilter{}).Rows)
	require.False(t, b.Match(1, "client-session", clock, clock))
	clock = clock.Add(time.Second)
	b.Observe(event("client-session"))
	b.tick(ctx)
	require.NoError(t, b.SavePolicy(ctx, domain.RiskPolicy{Mode: "off", TTLHours: 2, Capacity: 2}))
	b.Observe(event("ignored"))
	b.tick(ctx)
	off := search(t, b, domain.RiskFilter{}).Rows
	require.Len(t, off, 1)
	require.Equal(t, "off", off[0].Mode)
	require.Equal(t, clock.Add(time.Hour), off[0].ExpiresAt)
	clock = clock.Add(time.Hour)
	require.Empty(t, search(t, b, domain.RiskFilter{}).Rows)
	b.tick(ctx)
	require.Zero(t, c.HLen(ctx, detailsKey).Val())
	require.Zero(t, c.ZCard(ctx, indexKey).Val())
	require.Nil(t, b.view.Load().shards[digest(1, "client-session")[0]], "empty shards must release map storage")
}

func TestRiskRenewalAcrossExpiry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		peer  bool
		at    time.Time
		count int
		first time.Time
	}{
		{"before", false, base.Add(time.Hour - 200*time.Millisecond), 2, base},
		{"peer-purged", true, base.Add(time.Hour - 200*time.Millisecond), 2, base},
		{"exact-expiry", true, base.Add(time.Hour), 1, base.Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, clock := t.Context(), base
			a, b := pair(t, testRedis(t, miniredis.RunT(t).Addr()), &clock, 1)
			a.Observe(event("renew"))
			a.tick(ctx)
			clock = tc.at
			ev := event("renew")
			ev.Model = "latest"
			a.Observe(ev)
			clock = base.Add(time.Hour + 100*time.Millisecond)
			if tc.peer {
				b.tick(ctx)
				require.Empty(t, search(t, b, domain.RiskFilter{}).Rows)
			}
			a.tick(ctx)
			b.tick(ctx)
			rows := search(t, b, domain.RiskFilter{}).Rows
			require.Len(t, rows, 1)
			require.Equal(t, tc.count, rows[0].Count)
			require.Equal(t, tc.first, rows[0].FirstAt)
			require.Equal(t, tc.at, rows[0].LastAt)
			require.Equal(t, tc.at.Add(time.Hour), rows[0].ExpiresAt)
			require.Equal(t, "latest", rows[0].Model)
			require.True(t, b.Match(1, "renew", clock, clock))
		})
	}
}

func TestRiskRenewalFlushOrder(t *testing.T) {
	for _, order := range []string{"renewal-first", "expiry-first"} {
		t.Run(order, func(t *testing.T) {
			ctx, clock := t.Context(), base
			a, b := pair(t, testRedis(t, miniredis.RunT(t).Addr()), &clock, 1)
			a.Observe(event("overlap"))
			a.tick(ctx)
			expiry := base.Add(time.Hour)
			started := expiry.Add(-300 * time.Millisecond)
			clock = expiry.Add(-200 * time.Millisecond)
			a.Observe(event("overlap"))
			clock = expiry
			ev := event("overlap")
			ev.Model = "at-expiry"
			b.Observe(ev)
			first, second := a, b
			if order == "expiry-first" {
				first, second = b, a
			}
			clock = expiry.Add(50 * time.Millisecond)
			first.tick(ctx)
			clock = expiry.Add(100 * time.Millisecond)
			second.tick(ctx)
			first.tick(ctx)
			rows := search(t, b, domain.RiskFilter{}).Rows
			require.Len(t, rows, 1)
			require.Equal(t, 3, rows[0].Count)
			require.Equal(t, base, rows[0].FirstAt)
			require.Equal(t, expiry, rows[0].LastAt)
			require.Equal(t, expiry.Add(time.Hour), rows[0].ExpiresAt)
			require.Equal(t, "at-expiry", rows[0].Model)
			require.True(t, a.Match(1, "overlap", started, clock))
			require.True(t, b.Match(1, "overlap", started, clock))
			a.Observe(event("overlap"))
			a.tick(ctx)
			require.Equal(t, 4, search(t, b, domain.RiskFilter{}).Rows[0].Count)
		})
	}
}

func TestRiskReleaseSkewQueued(t *testing.T) {
	for _, tc := range []string{"delayed", "mixed", "local", "trimmed", "new-epoch"} {
		t.Run(tc, func(t *testing.T) {
			ctx, clock := t.Context(), base
			mr := miniredis.RunT(t)
			c := testRedis(t, mr.Addr())
			a, b := pair(t, c, &clock, 4)
			a.Observe(event("skew"))
			a.tick(ctx)
			id := search(t, b, domain.RiskFilter{}).Rows[0].ID
			clock = base.Add(time.Minute)
			old := event("skew")
			old.At = clock.Add(40 * time.Millisecond) // fast producer, queued before release
			old.Model = "stale"
			a.Observe(old)
			if tc == "new-epoch" {
				mr.FlushAll() // the first release reuses revision 1 in a different epoch
			}
			if tc == "local" {
				b = a
			}
			require.NoError(t, b.Release(ctx, id))
			if tc == "trimmed" {
				// Age the actual release out of the bounded tombstone set.
				more := make([]redis.Z, 8192)
				for i := range more {
					more[i] = redis.Z{Score: float64(i + 3), Member: fmt.Sprint(i)}
				}
				require.NoError(t, c.ZAdd(ctx, deletedKey, more...).Err())
				require.NoError(t, c.HSet(ctx, metaKey, "rev", len(more)+2).Err())
				require.NoError(t, b.sync(ctx))
				require.Equal(t, int64(8192), c.ZCard(ctx, deletedKey).Val())
			}
			clock = clock.Add(10 * time.Millisecond)
			if tc == "mixed" {
				a.Observe(event("skew"))      // even after release, unsynchronized work is uncertain
				a.Observe(event("different")) // no matching release
				require.NoError(t, a.sync(ctx))
			}
			if tc == "mixed" || tc == "local" {
				fresh := event("skew")
				fresh.Model, fresh.AccountID, fresh.Source = "fresh", 5, "thread-id"
				a.Observe(fresh)
			}
			a.tick(ctx)
			rows := search(t, a, domain.RiskFilter{Session: "skew"}).Rows
			if tc == "mixed" || tc == "local" {
				require.Len(t, rows, 1)
				r := rows[0]
				require.Equal(t, 1, r.Count)
				require.Equal(t, "fresh", r.Model)
				require.Equal(t, int64(5), r.AccountID)
				require.Equal(t, "thread-id", r.Source)
				require.Equal(t, clock, r.FirstAt)
				require.Equal(t, clock, r.LastAt)
				require.Equal(t, clock.Add(time.Hour), r.ExpiresAt)
			} else {
				require.Empty(t, rows)
				a.Observe(event("skew")) // confirmed sync; a new trigger is allowed
				a.tick(ctx)
				require.Equal(t, 1, search(t, a, domain.RiskFilter{}).Rows[0].Count)
			}
			if tc == "mixed" {
				require.Len(t, search(t, a, domain.RiskFilter{Session: "different"}).Rows, 1)
				require.Equal(t, int64(2), a.Stats().(stats).StaleDropped)
			} else {
				require.Equal(t, int64(1), a.Stats().(stats).StaleDropped)
			}
		})
	}
}

func TestRiskReleaseClockConflict(t *testing.T) {
	ctx, clock := t.Context(), base
	a, b := pair(t, testRedis(t, miniredis.RunT(t).Addr()), &clock, 1)
	adminClock := base.Add(500 * time.Millisecond)
	b.now = func() time.Time { return adminClock }
	clock = base.Add(time.Second)
	a.Observe(event("skew"))
	a.tick(ctx)
	id := search(t, b, domain.RiskFilter{}).Rows[0].ID
	require.ErrorIs(t, b.Release(ctx, id), domain.ErrRiskConflict, "a stale release must not falsely acknowledge a live mark")
	require.Equal(t, 1, search(t, a, domain.RiskFilter{}).Total)
	adminClock = clock.Add(time.Second)
	require.NoError(t, b.Release(ctx, id))
	require.Empty(t, search(t, a, domain.RiskFilter{}).Rows)
	require.NoError(t, a.sync(ctx))
	clock = adminClock.Add(time.Second)
	a.Observe(event("skew"))
	a.tick(ctx)
	require.ErrorIs(t, b.Release(ctx, id), domain.ErrRiskConflict)
	require.Equal(t, clock, search(t, a, domain.RiskFilter{}).Rows[0].FirstAt)
}

func TestRiskSearch(t *testing.T) {
	ctx, clock := t.Context(), base
	mr := miniredis.RunT(t)
	c := testRedis(t, mr.Addr())
	a, b := pair(t, c, &clock, 400)
	for i := range 300 {
		a.Observe(event(fmt.Sprintf("session-%03d", i)))
	}
	a.tick(ctx)
	clock = clock.Add(time.Second)
	b.tick(ctx)
	f := domain.RiskFilter{Limit: 17}
	ids := make(map[string]bool)
	var last domain.RiskRecord
	for {
		page := search(t, b, f)
		require.Equal(t, 300, page.Total)
		require.False(t, page.Warning)
		require.LessOrEqual(t, len(page.Rows), 17)
		for _, r := range page.Rows {
			require.False(t, ids[r.ID])
			ids[r.ID] = true
			last = r
			require.True(t, b.Match(1, r.Session, clock, clock))
		}
		if page.NextCursor == "" {
			break
		}
		require.NotContains(t, page.NextCursor, "session-")
		require.NotEqual(t, f.Cursor, page.NextCursor)
		f.Cursor = page.NextCursor
	}
	require.Len(t, ids, 300)
	for _, k := range mr.Keys() {
		require.NotContains(t, k, "session-")
	}
	minSec, maxSec := int64(3598), int64(3600)
	f = domain.RiskFilter{UserID: 2, KeyID: 1, GroupID: 3, AccountID: 4, Session: last.Session, Model: "example", Source: "session-id", Type: "cyber_policy", Mode: "enforce",
		FirstFrom: base, FirstTo: base, LastFrom: base, LastTo: base, ExpiresFrom: base.Add(time.Hour), ExpiresTo: base.Add(time.Hour), MinCount: 1, MaxCount: 1, MinRemainingSeconds: &minSec, MaxRemainingSeconds: &maxSec}
	page := search(t, a, f)
	require.Empty(t, page.Rows)
	require.NotEmpty(t, page.NextCursor)
	f.Cursor = page.NextCursor
	page = search(t, a, f)
	require.Equal(t, []domain.RiskRecord{last}, page.Rows)
	require.Empty(t, page.NextCursor)
	for _, change := range []func(*domain.RiskFilter){
		func(f *domain.RiskFilter) { f.UserID++ }, func(f *domain.RiskFilter) { f.KeyID++ }, func(f *domain.RiskFilter) { f.GroupID++ }, func(f *domain.RiskFilter) { f.AccountID++ },
		func(f *domain.RiskFilter) { f.Session += "x" }, func(f *domain.RiskFilter) { f.Model = "unrelated" }, func(f *domain.RiskFilter) { f.Source = "thread-id" }, func(f *domain.RiskFilter) { f.Mode = "off" },
		func(f *domain.RiskFilter) { f.MinCount, f.MaxCount = 2, 0 }, func(f *domain.RiskFilter) { f.FirstFrom, f.FirstTo = clock, clock }, func(f *domain.RiskFilter) { f.LastFrom, f.LastTo = clock, clock }, func(f *domain.RiskFilter) { f.ExpiresTo, f.ExpiresFrom = clock, clock },
		func(f *domain.RiskFilter) { f.MinRemainingSeconds = &maxSec }, func(f *domain.RiskFilter) { f.MaxRemainingSeconds = &minSec },
	} {
		changed := f
		change(&changed)
		page = search(t, a, changed)
		require.Equal(t, 300, page.Total)
		require.Empty(t, page.Rows)
	}
	for _, bad := range []domain.RiskFilter{{Limit: -1}, {Limit: 101}, {Cursor: "bad"}, {Type: "invalid"}, {Mode: "disabled"}, {Source: "cookie"}, {KeyID: -1}, {MinCount: 2, MaxCount: 1}, {FirstFrom: clock, FirstTo: base}, {MinRemainingSeconds: &maxSec, MaxRemainingSeconds: &minSec}} {
		_, err := a.Search(ctx, bad)
		require.ErrorIs(t, err, domain.ErrRiskInvalid)
	}
	require.ErrorIs(t, a.Release(ctx, "not-an-id"), domain.ErrRiskInvalid)
	require.NoError(t, a.SavePolicy(ctx, domain.RiskPolicy{Mode: "observe", Capacity: 1, TTLHours: 2}))
	a.Observe(event("over-cap"))
	a.Observe(event(last.Session))
	a.tick(ctx)
	page = search(t, a, domain.RiskFilter{})
	require.Equal(t, 300, page.Total)
	require.Len(t, page.Rows, 20)
	require.True(t, page.Warning)
	require.Equal(t, clock.Add(2*time.Hour), page.Rows[0].ExpiresAt)
	require.Equal(t, "observe", page.Rows[0].Mode)
	require.Equal(t, 2, page.Rows[0].Count)
	// Force a missing delete revision: the peer must rebuild rather than
	// trusting its old root. No key scan or journal replay is needed.
	require.NoError(t, a.Release(ctx, last.ID))
	require.NoError(t, c.ZRem(ctx, changesKey, last.ID).Err())
	require.NoError(t, c.HSet(ctx, metaKey, "floor", 302).Err())
	b.tick(ctx)
	require.False(t, b.Match(1, last.Session, clock, clock))
	require.True(t, b.Match(1, page.Rows[1].Session, clock, clock))
	mr.FlushAll()
	a.Observe(event("restarted"))
	a.tick(ctx)
	b.tick(ctx)
	require.False(t, b.Match(1, page.Rows[1].Session, clock, clock))
	require.True(t, b.Match(1, "restarted", clock.Add(time.Second), clock.Add(time.Second)))
	mr.FlushAll()
	b.tick(ctx)
	_, ready := b.Lookup(clock, clock)
	require.False(t, ready, "an empty epoch reset must discard every occupied shard")
}

// Only run against a dedicated disposable instance. Never flush a database,
// overwrite a pre-existing namespace, or consult a production Redis address.
func realRedis(t *testing.T) *redis.Client {
	addr := os.Getenv("TEST_RISK_REDIS_ADDR")
	if addr == "" {
		t.Skip("set TEST_RISK_REDIS_ADDR to an isolated, disposable Redis 8")
	}
	c := testRedis(t, addr)
	keys := []string{indexKey, detailsKey, changesKey, deletedKey, metaKey}
	n, err := c.Exists(t.Context(), keys...).Result()
	require.NoError(t, err)
	require.Zero(t, n, "refusing to modify an occupied namespace")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, c.Del(ctx, keys...).Err())
	})
	return c
}

func TestRiskRealRedis(t *testing.T) { testLifecycle(t, realRedis(t)) }

func TestRiskRealRedis100K(t *testing.T) {
	c := realRedis(t)
	ctx, clock := t.Context(), base
	a, b := pair(t, c, &clock, 100000)
	memory := func() int64 {
		info, err := c.Info(ctx, "memory").Result()
		require.NoError(t, err)
		_, s, ok := strings.Cut(info, "used_memory:")
		require.True(t, ok)
		raw, _, _ := strings.Cut(s, "\r\n")
		v, err := strconv.ParseInt(raw, 10, 64)
		require.NoError(t, err)
		return v
	}
	start := memory()
	for i := range 100000 {
		a.Observe(event(fmt.Sprintf("019b224b-93cd-7800-b243-%012d", i)))
		if (i+1)%4000 == 0 {
			a.tick(ctx)
		}
	}
	require.Equal(t, 100000, search(t, a, domain.RiskFilter{}).Total)
	t.Logf("Redis 100k sessions: used_memory delta %d bytes", memory()-start)
	clock = clock.Add(time.Minute)
	for range 30 {
		b.tick(ctx)
	}
	for i := range 100000 {
		if !b.Match(1, fmt.Sprintf("019b224b-93cd-7800-b243-%012d", i), clock, clock) {
			t.Fatalf("cold recovery missing row %d", i)
		}
	}
}

// Delay a read after Redis has executed it, and simulate an ambiguous write.
type replyHook struct{ after func(redis.Cmder) error }

func (*replyHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*replyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *replyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := next(ctx, cmd); err != nil {
			return err
		}
		return h.after(cmd)
	}
}

func TestRiskExecutionViewActivationDuringSync(t *testing.T) {
	ctx, clock := t.Context(), base
	c := testRedis(t, miniredis.RunT(t).Addr())
	a, b := pair(t, c, &clock, 2)
	a.Observe(event("active"))
	a.tick(ctx)
	clock = clock.Add(time.Minute)
	// Re-enable between the peer's read and publication, after the old
	// activation and mark. Its imported marks must use the new activation.
	c.AddHook(&replyHook{after: func(cmd redis.Cmder) error {
		if cmd.Name() == "evalsha" && cmd.Args()[1] == syncScript.Hash() {
			for _, mode := range []string{"off", "enforce"} {
				require.NoError(t, b.SavePolicy(ctx, domain.RiskPolicy{Mode: mode, TTLHours: 1, Capacity: 2}))
			}
		}
		return nil
	}})
	require.NoError(t, b.sync(ctx))
	later := clock.Add(time.Second)
	require.False(t, b.Match(1, "active", clock, later))
	require.True(t, b.Match(1, "active", later, later))
}

func TestRiskDelayedRedisResponse(t *testing.T) {
	ctx, clock := t.Context(), base
	mr := miniredis.RunT(t)
	c := testRedis(t, mr.Addr())
	a, b := pair(t, c, &clock, 2)
	a.Observe(event("delayed"))
	a.tick(ctx)
	id := search(t, a, domain.RiskFilter{}).Rows[0].ID
	clock = clock.Add(time.Minute)
	start, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h := &replyHook{after: func(cmd redis.Cmder) error {
		if cmd.Name() == "evalsha" && cmd.Args()[1] == syncScript.Hash() {
			close(start)
			<-resume
		}
		return nil
	}}
	c.AddHook(h)
	go func() { defer close(done); b.tick(ctx) }()
	select {
	case <-start:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not read")
	}
	err := b.Release(ctx, id)
	close(resume)
	<-done
	require.NoError(t, err)
	require.False(t, b.Match(1, "delayed", clock, clock))
	_, ready := b.Lookup(clock, clock)
	require.False(t, ready, "a fenced-out sync cannot restore occupancy")
	var writes int
	h.after = func(cmd redis.Cmder) error {
		if cmd.Name() == "eval" && cmd.NoRetry() {
			writes++
			return errors.New("private write error")
		}
		return nil
	}
	b.Observe(event("ambiguous"))
	b.tick(ctx)
	h.after = func(redis.Cmder) error { return nil }
	b.tick(ctx)
	require.Equal(t, 1, writes)
	require.Equal(t, int64(1), b.Stats().(stats).WriteLost)
	require.Equal(t, 1, search(t, b, domain.RiskFilter{}).Rows[0].Count)
}

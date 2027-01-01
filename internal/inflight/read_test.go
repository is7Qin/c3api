// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inflight

import (
	"context"
	"errors"
	"math"
	"os"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func testReader(rdb *redis.Client, ids ...string) *Observer {
	return New(rdb, "a", testSource(), ordinary(testSource()), func(context.Context, *redis.Client, time.Time) ([]string, error) {
		return ids, nil
	}, nil)
}

func userCounts(s domain.InflightSnapshot) map[int64]int64 {
	out := make(map[int64]int64)
	s.RangeUsers(func(id, n int64) bool { out[id] = n; return true })
	return out
}

func TestObserverRead(t *testing.T) {
	mr, rdb := testRedis(t)
	ctx := t.Context()
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	ids := []string{"a"}
	a := New(rdb, "a", testSource([2]int64{7, 2}), ordinary(testSource([2]int64{7, 3})), func(_ context.Context, client *redis.Client, at time.Time) ([]string, error) {
		require.Same(t, rdb, client)
		require.Equal(t, now, at)
		return ids, nil
	}, nil)
	a.now = func() time.Time { return now }
	a.publish(ctx)
	first := a.Read(ctx)
	require.Equal(t, domain.InflightComplete, first.Status())
	require.Equal(t, map[int64]int64{7: 2}, userCounts(first))
	require.Equal(t, int64(3), first.AccountTotal(), "本机只计一次")

	mr.FastForward(2 * time.Second)
	now = now.Add(2 * time.Second)
	ids = []string{"a", "b", "c", "a"}
	b := New(rdb, "b", testSource([2]int64{7, 5}, [2]int64{8, 1}), ordinary(testSource([2]int64{7, 9}, [2]int64{9, 4})), nil, nil)
	b.publish(ctx)
	idle := New(rdb, "c", testSource(), ordinary(testSource()), a.members, nil)
	idle.now = a.now
	idle.publish(ctx)
	for _, reader := range []*Observer{a, idle} {
		s := reader.Read(ctx)
		require.Equal(t, domain.InflightComplete, s.Status())
		require.Equal(t, map[int64]int64{7: 7, 8: 1}, userCounts(s))
		require.Equal(t, int64(16), s.AccountTotal())
		n, ok := s.AccountCount(7)
		require.True(t, ok)
		require.Equal(t, int64(12), n)
	}

	mr.FastForward(2 * time.Second)
	now = now.Add(2 * time.Second)
	for _, src := range []string{"a", "b"} {
		New(rdb, src, testSource(), ordinary(testSource()), nil, nil).publish(ctx)
	}
	zero := a.Read(ctx)
	require.Equal(t, domain.InflightComplete, zero.Status())
	require.Empty(t, userCounts(zero))
	require.Zero(t, zero.AccountTotal())
	n, ok := zero.AccountCount(7)
	require.True(t, ok)
	require.Zero(t, n)
	require.Equal(t, map[int64]int64{7: 2}, userCounts(first), "换代不改在用快照")
	require.Equal(t, int64(3), first.AccountTotal())
}

func TestObserverCoverage(t *testing.T) {
	mr, rdb := testRedis(t)
	ctx := t.Context()
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	ids := []string{"b"}
	var memberErr error
	node := func(src string, n int64) *Observer {
		source := testSource([2]int64{7, n})
		return New(rdb, src, source, ordinary(source), func(context.Context, *redis.Client, time.Time) ([]string, error) {
			return ids, memberErr
		}, nil)
	}
	a, b := node("a", 2), node("b", 3)
	a.now = func() time.Time { return now }
	readAndAdvance := func(status domain.InflightStatus, count int64) {
		t.Helper()
		s := a.Read(ctx)
		require.Equal(t, status, s.Status())
		require.Equal(t, count, s.AccountTotal())
		require.Equal(t, count, userCounts(s)[7])
		n, ok := s.AccountCount(7)
		require.Equal(t, count, n)
		require.Equal(t, count > 0, ok)
		now = now.Add(2 * time.Second)
		mr.FastForward(2 * time.Second)
	}
	b.publish(ctx)
	readAndAdvance(domain.InflightPartial, 3) // 只有远端心跳，不能推断完整。
	ids = []string{"a", "b"}
	readAndAdvance(domain.InflightPartial, 3) // 有自己心跳，缺自己报告。
	a.publish(ctx)
	mr.SetError("ERR write")
	b.publish(ctx)
	mr.SetError("")
	ids = []string{"a", "b", "legacy"}
	readAndAdvance(domain.InflightPartial, 5) // 混跑；b 旧报告尚未过期。
	ids = []string{"a", "b"}
	readAndAdvance(domain.InflightPartial, 2) // 6s 后 b 报告先于心跳过期。
	ids = []string{"a"}
	readAndAdvance(domain.InflightComplete, 2)
	a.publish(ctx)
	b.publish(ctx) // 旧启动 ID 的键还在，但不是当前成员。
	ids = []string{"a", "b-new"}
	restarted := node("b-new", 4)
	restarted.publish(ctx)
	readAndAdvance(domain.InflightComplete, 6)
	require.NoError(t, mr.Set(reportKey("b-new"), "\x07\x09\x00\x01\x07\x01")) // 坏尾连用户段一起丢。
	readAndAdvance(domain.InflightPartial, 2)
	ids = []string{"b-new"}
	readAndAdvance(domain.InflightUnavailable, 0)
	ids = nil
	readAndAdvance(domain.InflightUnavailable, 0)
	ids = []string{"a", "b-new"}
	a.publish(ctx)
	restarted.publish(ctx)
	memberErr = errors.New("members failed")
	readAndAdvance(domain.InflightUnavailable, 0)
	memberErr = nil
	mr.SetError("ERR read")
	readAndAdvance(domain.InflightUnavailable, 0)
	mr.SetError("")
	readAndAdvance(domain.InflightComplete, 6)
}

func TestObserverReadOverflow(t *testing.T) {
	_, rdb := testRedis(t)
	ctx := t.Context()
	high := testSource([2]int64{1, math.MaxInt64})
	New(rdb, "a", high, ordinary(high), nil, nil).publish(ctx)
	s := testReader(rdb, "a").Read(ctx)
	require.Equal(t, domain.InflightComplete, s.Status())
	require.Equal(t, int64(math.MaxInt64), s.AccountTotal())
	for _, id := range []int64{1, 2} { // 同一 ID 和不同 ID 的域合计都不得溢出。
		one := testSource([2]int64{id, 1})
		for _, pair := range [][2]Source{{one, testSource()}, {testSource(), one}} {
			New(rdb, "b", pair[0], ordinary(pair[1]), nil, nil).publish(ctx)
			s := testReader(rdb, "a", "b").Read(ctx)
			require.Equal(t, domain.InflightUnavailable, s.Status())
			require.Zero(t, s.AccountTotal())
			require.Empty(t, userCounts(s))
		}
	}
}

// 每个命中的实例贡献 1 个在途账号；命令仍经 go-redis MGET 及其结果解包。
func replyReports(cmd redis.Cmder) {
	values := make([]any, len(cmd.Args())-1)
	for i := range values {
		values[i] = "\x00\x01\x07\x01\x00"
	}
	cmd.(*redis.SliceCmd).SetVal(values)
}

func TestObserverSharedRead(t *testing.T) {
	_, rdb := testRedis(t)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	now := start
	rounds := 0
	var batches []int
	o := New(rdb, "a", nil, nil, func(context.Context, *redis.Client, time.Time) ([]string, error) {
		rounds++
		now = now.Add(500 * time.Millisecond) // 读取时间不能推迟下一轮的起点。
		return []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}, nil
	}, nil)
	o.now = func() time.Time { return now }
	rdb.AddHook(publishHook(func(_ context.Context, cmd redis.Cmder) error {
		require.Equal(t, "mget", cmd.Name())
		batches = append(batches, len(cmd.Args())-1)
		if rounds == 2 && len(batches) == 2 {
			return errors.New("second batch failed")
		}
		if rounds == 3 && len(batches) == 3 {
			cmd.(*redis.SliceCmd).SetVal([]any{nil})
		} else {
			replyReports(cmd)
		}
		return nil
	}))
	for i, want := range []struct {
		status  domain.InflightStatus
		total   int64
		batches []int
	}{
		{domain.InflightComplete, 9, []int{4, 4, 1}},
		{domain.InflightUnavailable, 0, []int{4, 4}},
		{domain.InflightPartial, 8, []int{4, 4, 1}},
		{domain.InflightComplete, 9, []int{4, 4, 1}},
	} {
		batches = nil
		now = start.Add(time.Duration(i) * 2 * time.Second)
		s := o.Read(t.Context())
		require.Equal(t, uint64(i+1), s.Generation())
		require.Equal(t, want.status, s.Status())
		require.Equal(t, want.total, s.AccountTotal())
		until := start.Add(time.Duration(i+1) * 2 * time.Second)
		now = until.Add(-time.Nanosecond)
		require.True(t, s.FreshAt(now))
		require.False(t, s.FreshAt(until), "随结果携带采集起点 + 2s 的开区间截止时间，不能从读完起算")
		for range 3 {
			require.Equal(t, s, o.Read(t.Context()))
		}
		require.Equal(t, i+1, rounds)
		require.Equal(t, want.batches, batches)
	}
}

func readAsync(o *Observer, ctx context.Context) <-chan domain.InflightSnapshot {
	out := make(chan domain.InflightSnapshot, 1)
	go func() { out <- o.Read(ctx) }()
	return out
}

// 把父期限与取消信号分开，模拟 socket 先返回超时、父定时器稍后才关闭 Done。
type delayedDeadline struct {
	context.Context
	deadline time.Time
}

func (c delayedDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

func TestObserverReadCancellation(t *testing.T) {
	t.Run("socket timeout before parent cancellation", func(t *testing.T) {
		_, rdb := testRedis(t)
		synctest.Test(t, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			ctx := delayedDeadline{parent, time.Now().Add(400 * time.Millisecond)}
			o := testReader(rdb, "a")
			calls := 0
			rdb.AddHook(publishHook(func(read context.Context, cmd redis.Cmder) error {
				calls++
				if calls == 1 {
					deadline, ok := read.Deadline()
					require.True(t, ok)
					require.Equal(t, ctx.deadline, deadline)
					<-time.After(time.Until(deadline))
					require.NoError(t, read.Err())
					require.NoError(t, ctx.Err())
					return os.ErrDeadlineExceeded
				}
				replyReports(cmd)
				return nil
			}))
			got := o.Read(ctx)
			cancel()
			require.Zero(t, got, "尚未传播的调用方超时也不能占用代号")
			s := o.Read(t.Context())
			require.Equal(t, 2, calls)
			require.Equal(t, domain.InflightComplete, s.Status())
			require.Equal(t, uint64(1), s.Generation())
		})
	})

	t.Run("expired while collecting", func(t *testing.T) {
		_, rdb := testRedis(t)
		o := testReader(rdb, "a")
		now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		o.now = func() time.Time { return now }
		late := true
		rdb.AddHook(publishHook(func(_ context.Context, cmd redis.Cmder) error {
			if late {
				now = now.Add(2 * time.Second)
			}
			replyReports(cmd)
			return nil
		}))
		require.Zero(t, o.Read(t.Context()))
		late = false
		require.Equal(t, uint64(1), o.Read(t.Context()).Generation())
	})

	t.Run("cancel waiter and owner", func(t *testing.T) {
		_, rdb := testRedis(t)
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			release := make(chan struct{})
			var mu sync.Mutex
			var calls, active, peak int
			o := testReader(rdb, "a")
			rdb.AddHook(publishHook(func(ctx context.Context, cmd redis.Cmder) error {
				mu.Lock()
				calls++
				active++
				peak = max(peak, active)
				mu.Unlock()
				defer func() { mu.Lock(); active--; mu.Unlock() }()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					replyReports(cmd)
					return nil
				}
			}))
			ownerCtx, cancelOwner := context.WithCancel(t.Context())
			owner := readAsync(o, ownerCtx)
			synctest.Wait()
			waitCtx, cancelWait := context.WithCancel(t.Context())
			waiter := readAsync(o, waitCtx)
			var others [8]<-chan domain.InflightSnapshot
			for i := range others {
				others[i] = readAsync(o, t.Context())
			}
			synctest.Wait()
			cancelWait()
			queued := <-waiter
			cancelOwner()
			aborted := <-owner
			synctest.Wait()
			close(release)
			for _, ch := range others {
				s := <-ch
				require.Equal(t, domain.InflightComplete, s.Status())
				require.Equal(t, uint64(1), s.Generation())
			}
			require.Equal(t, 1, peak)
			require.Equal(t, 2, calls, "取消的发起者退出后，只允许一次接替")
			require.Zero(t, time.Since(start))
			require.Zero(t, queued)
			require.Zero(t, aborted)
			require.Zero(t, o.Read(waitCtx), "已取消的请求不取共享结果")
		})
	})

	t.Run("one budget including queue and batches", func(t *testing.T) {
		_, rdb := testRedis(t)
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			o := testReader(rdb, "a", "b", "c", "d", "e")
			var deadlines []time.Duration
			rdb.AddHook(publishHook(func(ctx context.Context, cmd redis.Cmder) error {
				deadline, _ := ctx.Deadline()
				deadlines = append(deadlines, deadline.Sub(start))
				switch len(deadlines) {
				case 1, 3:
					<-ctx.Done() // 即便随后返回成功值，也不能采信。
				case 2:
					<-time.After(200 * time.Millisecond)
				}
				replyReports(cmd)
				return nil
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			owner := readAsync(o, ctx)
			synctest.Wait()
			failed := o.Read(t.Context())
			require.Zero(t, <-owner, "调用方期限不安装故障代")
			require.Equal(t, time.Second, time.Since(start))
			require.Equal(t, []time.Duration{400 * time.Millisecond, time.Second, time.Second}, deadlines)
			require.Equal(t, domain.InflightUnavailable, failed.Status())
			require.Equal(t, uint64(1), failed.Generation())
			<-time.After(time.Second)
			require.Equal(t, failed, o.Read(t.Context()), "2s 从接替采集开始，不含排队")
			<-time.After(400 * time.Millisecond)
			recovered := o.Read(t.Context())
			require.Equal(t, domain.InflightComplete, recovered.Status())
			require.Equal(t, uint64(2), recovered.Generation())
		})
	})
}

func BenchmarkInFlightAggregate(b *testing.B) {
	// 四份同 ID 集合；固定 wire 响应隔离聚合本身，不计 Redis 网络与服务端成本。
	for _, active := range []int{50, 50_000} {
		source := func(emit func(id, n int64)) bool {
			for i := 50_000 / active; i <= 50_000; i += 50_000 / active {
				emit(int64(i), 1)
			}
			return true
		}
		raw, ok := encode(source, ordinary(source))
		require.True(b, ok)
		wire := string(raw)
		values := []any{wire, wire, wire, wire}
		rdb := redis.NewClient(&redis.Options{})
		b.Cleanup(func() { _ = rdb.Close() })
		rdb.AddHook(publishHook(func(_ context.Context, cmd redis.Cmder) error {
			cmd.(*redis.SliceCmd).SetVal(values)
			return nil
		}))
		o := testReader(rdb, "a", "b", "c", "d")
		now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		o.now = func() time.Time { return now }
		b.Run("cold/"+strconv.Itoa(active), func(b *testing.B) {
			var got domain.InflightSnapshot
			for b.Loop() {
				now = now.Add(2 * time.Second)
				got = o.Read(b.Context())
			}
			require.Equal(b, domain.InflightComplete, got.Status())
			require.Equal(b, int64(4*active), got.AccountTotal())
		})
		b.Run("hit/"+strconv.Itoa(active), func(b *testing.B) {
			warm := o.Read(b.Context())
			var got domain.InflightSnapshot
			for b.Loop() {
				got = o.Read(b.Context())
			}
			require.Equal(b, warm.Generation(), got.Generation())
		})
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inflight

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/pkg/redisx"
)

func testRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(rdb) })
	return mr, rdb
}

func TestObserverPublish(t *testing.T) {
	mr, rdb := testRedis(t)
	const key = "c3api:inflight:v2:node-a"
	n, ready := int64(2), true
	users := func(emit func(id, n int64)) bool {
		if n > 0 {
			emit(7, n)
		}
		return true
	}
	accounts := func(emit, _ func(id, n int64)) bool {
		if n > 0 {
			emit(9, n+1)
		}
		return ready
	}
	o := New(rdb, "node-a", users, accounts, nil, nil)
	require.Equal(t, "inflight", o.Name())
	base := mr.CommandCount()
	o.publish(t.Context())
	require.Equal(t, 1, mr.CommandCount()-base)
	require.Equal(t, 6*time.Second, mr.TTL(key))
	original, err := mr.Get(key)
	require.NoError(t, err)
	require.Equal(t, "\x07\x02\x00\x01\x09\x03\x00", original)

	mr.FastForward(2 * time.Second)
	n, ready = 4, false
	o.publish(t.Context())
	require.Equal(t, 1, mr.CommandCount()-base, "未就绪时不写部分报告")
	require.Equal(t, 4*time.Second, mr.TTL(key))
	mr.FastForward(2 * time.Second)
	ready = true
	mr.SetError("ERR private redis detail")
	o.publish(t.Context())
	mr.SetError("")
	require.Equal(t, 2*time.Second, mr.TTL(key))
	got, err := mr.Get(key)
	require.NoError(t, err)
	require.Equal(t, original, got)

	n = 0
	o.publish(t.Context())
	got, err = mr.Get(key)
	require.NoError(t, err)
	require.Equal(t, "\x00\x00", got, "恢复时只写新采样，归零替换旧值")
	require.Equal(t, 6*time.Second, mr.TTL(key))
	mr.FastForward(6 * time.Second)
	require.False(t, mr.Exists(key))
}

// 只拦截 Redis 命令，让真实 worker 的节拍、操作预算和取消共享虚拟时钟。
type publishHook redis.ProcessHook

func (publishHook) DialHook(next redis.DialHook) redis.DialHook       { return next }
func (h publishHook) ProcessHook(redis.ProcessHook) redis.ProcessHook { return redis.ProcessHook(h) }
func (publishHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestObserverPublishLoop(t *testing.T) {
	_, rdb := testRedis(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var calls, budgets []time.Duration
		rdb.AddHook(publishHook(func(ctx context.Context, _ redis.Cmder) error {
			deadline, _ := ctx.Deadline()
			calls = append(calls, time.Since(start))
			budgets = append(budgets, time.Until(deadline))
			<-ctx.Done()
			return ctx.Err()
		}))
		o := New(rdb, "node-a", testSource(), ordinary(testSource()), nil, nil)
		signal, stop := context.WithCancel(t.Context())
		require.NoError(t, o.Start(signal))
		require.Error(t, o.Start(signal), "不能启动第二个发布循环")
		require.Zero(t, time.Since(start), "首轮不阻塞启动")
		synctest.Wait() // 首报已进入 SET。收到信号后，HTTP 排空长于报告 TTL。
		stop()
		<-time.After(8 * time.Second)
		synctest.Wait() // 第五轮已进入 SET；Close 等待循环退出后再读记录。
		require.NoError(t, o.Close(t.Context()))
		require.Equal(t, 8*time.Second, time.Since(start), "关闭即取消在途写")
		require.NoError(t, o.Close(t.Context()))
		<-time.After(2 * time.Second)
		require.Equal(t, []time.Duration{0, 2 * time.Second, 4 * time.Second, 6 * time.Second, 8 * time.Second}, calls)
		for _, budget := range budgets {
			require.Equal(t, time.Second, budget)
		}
	})
}

func TestObserverPublishClose(t *testing.T) {
	mr, rdb := testRedis(t)
	base := mr.CommandCount()
	idle := New(rdb, "idle", testSource(), ordinary(testSource()), nil, nil)
	require.NoError(t, idle.Close(t.Context()))
	require.Error(t, idle.Start(t.Context()))

	synctest.Test(t, func(t *testing.T) {
		// 本机采样尚未返回，Close 仍须尊重停机预算；迟到的报告不可再写。
		release := make(chan struct{})
		source := func(func(int64, int64)) bool { <-release; return true }
		o := New(rdb, "busy", source, ordinary(testSource()), nil, nil)
		require.NoError(t, o.Start(t.Context()))
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, o.Close(ctx), context.DeadlineExceeded)
		close(release)
		require.NoError(t, o.Close(t.Context()))
	})
	synctest.Test(t, func(t *testing.T) {
		// StartAll 后续 worker 失败时，回滚用的启动 ctx 没有停机期限。
		source := func(func(int64, int64)) bool { <-time.After(2 * time.Second); return true }
		o := New(rdb, "rollback", source, ordinary(testSource()), nil, nil)
		require.NoError(t, o.Start(t.Context()))
		synctest.Wait()
		start := time.Now()
		require.ErrorIs(t, o.Close(t.Context()), context.DeadlineExceeded)
		require.Equal(t, time.Second, time.Since(start))
		<-o.done
	})
	require.Equal(t, base, mr.CommandCount())
}

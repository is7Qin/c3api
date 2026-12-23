// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package supplier

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type viewStoreFunc func(context.Context) (map[int64]int64, map[int64]int, error)

func (f viewStoreFunc) LoadSupplierView(ctx context.Context) (map[int64]int64, map[int64]int, error) {
	return f(ctx)
}

func TestSupplierViewReloadCancellation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var queries atomic.Int32
	snap := NewSupplierSnapshot(time.Minute)
	snap.Store(map[int64]int64{1: 7}, nil, time.Now())
	old := snap.Load()
	loader := NewViewLoader(ViewConfig{}, viewStoreFunc(func(ctx context.Context) (map[int64]int64, map[int64]int, error) {
		if queries.Add(1) == 1 {
			close(started)
			<-release // 取消后仍返回成功，模拟迟到的数据库结果。
		}
		return map[int64]int64{1: 8}, nil, nil
	}), snap, nil)
	first, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	loaded := make(chan bool, 1)
	go func() { loaded <- loader.LoadOnce(first) }()
	<-started
	queued, cancelQueued := context.WithCancel(t.Context())
	defer cancelQueued()
	done := make(chan bool, 1)
	go func() { done <- loader.Reload(queued) }()
	// 计数覆盖等待串行权的时间。先取消排队者，不能等首轮返回才出队。
	t.Run("cancel queued load", func(t *testing.T) {
		require.Eventually(t, func() bool { return loader.Stats().(ViewLoadStats).Attempts == 2 }, 2*time.Second, time.Millisecond)
		cancelQueued()
		select {
		case ok := <-done:
			require.False(t, ok)
		case <-time.After(2 * time.Second):
			t.Fatal("queued reload blocked behind the first query")
		}
		require.Equal(t, int32(1), queries.Load())
	})
	cancelFirst()
	close(release)
	require.False(t, <-loaded, "late success must not be published")
	require.False(t, loader.LoadOnce(first), "already cancelled")
	require.Equal(t, int32(1), queries.Load())
	require.Same(t, old, snap.Load())
	require.Equal(t, ViewLoadStats{Attempts: 3}, loader.Stats())
	require.True(t, loader.Reload(t.Context()))
	require.Equal(t, ViewLoadStats{Attempts: 4, Success: 1}, loader.Stats())
}

func TestSupplierViewLoadBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		deadlines := make(chan time.Duration, 2)
		loader := NewViewLoader(ViewConfig{Interval: time.Minute}, viewStoreFunc(func(ctx context.Context) (map[int64]int64, map[int64]int, error) {
			deadline, _ := ctx.Deadline()
			deadlines <- time.Until(deadline)
			return nil, nil, nil
		}), NewSupplierSnapshot(time.Minute), nil)
		require.True(t, loader.Reload(ctx))
		require.Equal(t, 3*time.Second, <-deadlines)
		go loader.loop(ctx)
		require.Positive(t, <-deadlines, "periodic read needs its own deadline")
	})
}

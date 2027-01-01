// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestRoutingViewSingleRoot(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl, 2)}})
	s := newSched(t, m)
	v1 := s.View()
	require.NotNil(t, v1, "view must exist after reload")
	gen1 := v1.Generation()
	byID1 := v1.ByID()
	groups1 := v1.Groups()
	require.NotNil(t, byID1)
	require.NotNil(t, groups1)

	m.mu.Lock()
	m.byGroup[10] = append(m.byGroup[10], acc(2, tpl, 2))
	m.mu.Unlock()
	s.InvalidateGroup(10)
	// Atomic publication: the old complete pair stays visible while pending.
	v2 := s.View()
	require.NotNil(t, v2)
	require.Same(t, v1, v2, "staging must not touch the published pair")

	s.compileOnce()
	v3 := s.View()
	require.NotNil(t, v3)
	require.Greater(t, v3.Generation(), gen1, "paired publish bumps generation")
	require.Same(t, byID1[1], v3.ByID()[1], "identity-stable pointer for existing account")
}

func TestLeaseExactReleaseIdempotent(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	s := newTestScheduler(t, []*domain.Account{
		{ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "k1", Enabled: true, MaxConcurrency: 4},
	})
	sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	ri, _ := s.Runtime(1)
	require.Equal(t, int64(1), ri.Concurrency)

	copied := *sel
	sel.Handle.Release()
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency, "first release decrements")

	copied.Handle.Release()
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency, "second release via public copy is a no-op")
	require.GreaterOrEqual(t, ri.Concurrency, int64(0), "never negative")

	sel.Handle.Release()
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency, "third release still no-op")
}

func TestLeaseAbsentRelease(t *testing.T) {
	var missing *selection
	require.NotPanics(t, missing.Release)
	require.NotPanics(t, (&selection{}).Release)
}

func TestLeaseSameIDReaddExactObject(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl, 4)}})
	s := newSched(t, m)

	sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	require.Equal(t, int64(1), sel.AccountID)
	oldLeaseAcc := sel.Handle.(*selection).leaseAccountForTest()

	m.mu.Lock()
	m.byGroup[10] = []*domain.Account{}
	m.mu.Unlock()
	s.InvalidateGroup(10)

	// Atomic publication: the old pair stays visible while the removal pends.
	_, ok := s.Runtime(1)
	require.True(t, ok, "removal only staged, old pair retained")
	s.compileOnce() // paired publish applies the removal
	_, ok = s.Runtime(1)
	require.False(t, ok, "account removed from view")

	m.mu.Lock()
	m.byGroup[10] = []*domain.Account{acc(1, tpl, 4)}
	m.mu.Unlock()
	s.InvalidateGroup(10)
	s.compileOnce() // paired publish applies the re-add
	ri, ok := s.Runtime(1)
	require.True(t, ok)
	require.Equal(t, int64(0), ri.Concurrency, "readded account starts 0")

	require.Equal(t, int64(1), oldLeaseAcc.capacity.concurrency.Load())
	sel.Handle.Release()
	require.Equal(t, int64(0), oldLeaseAcc.capacity.concurrency.Load(), "release must return the old account's slot")
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency, "old lease release must not affect readded object")

	v := s.View()
	newAcc := v.ByID()[1]
	require.NotSame(t, oldLeaseAcc, newAcc, "readded account must be new object")

	sel2, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(1), ri.Concurrency)
	sel2.Handle.Release()
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency)
}

func TestLeaseDeletedInFlight(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl, 4)}})
	s := newSched(t, m)

	sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)

	m.mu.Lock()
	m.byGroup[10] = []*domain.Account{}
	m.mu.Unlock()
	s.InvalidateGroup(10)
	s.compileOnce() // paired publish applies the removal

	require.NotPanics(t, func() { sel.Handle.Release() })
	v := s.View()
	_, ok := v.ByID()[1]
	require.False(t, ok)

	require.NotPanics(t, func() { sel.Handle.Release() })
}

func TestLeaseReloadRaceBarrier(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl, 1000)}})
	s := newSched(t, m)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			_ = s.reload(context.Background())
		}
	})
	for range 500 {
		sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
		if err != nil {
			continue
		}
		sel.Handle.Release()
		ri, _ := s.Runtime(1)
		require.GreaterOrEqual(t, ri.Concurrency, int64(0))
	}
	wg.Wait()
	ri, _ := s.Runtime(1)
	require.GreaterOrEqual(t, ri.Concurrency, int64(0))
	require.LessOrEqual(t, ri.Concurrency, int64(1000))
}

func TestRoutingViewAccSyncRuntimeGroupModelsSameRoot(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl, 4)}, 20: {acc(2, tpl, 4)}})
	s := newSched(t, m)
	v := s.View()
	require.NotNil(t, v)

	_, ok := s.GroupModels(10)
	require.True(t, ok)

	ri, ok := s.Runtime(1)
	require.True(t, ok, "Runtime must read same root view")
	_ = ri

	v2 := s.View()
	require.Equal(t, v.Generation(), v2.Generation(), "same root for concurrent reads")
}

func TestLeasePanicEarlyPath(t *testing.T) {
	tpl := tplWith(domain.FormatOpenAIChat, []string{"m"})
	s := newTestScheduler(t, []*domain.Account{
		{ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "k1", Enabled: true, MaxConcurrency: 4},
	})
	sel, err := s.Select(10, domain.FormatOpenAIChat, "m")
	require.NoError(t, err)

	func() {
		defer func() {
			_ = recover()
			sel.Handle.Release()
		}()
		panic("simulated panic")
	}()

	ri, _ := s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency)
	sel.Handle.Release()
	ri, _ = s.Runtime(1)
	require.Equal(t, int64(0), ri.Concurrency)
}

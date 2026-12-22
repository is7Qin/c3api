// SPDX-License-Identifier: AGPL-3.0-or-later
package identitypool

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestChatCacheTrySlot(t *testing.T) {
	pool := newTestPool(4, Policy{})
	held := pool.TryClaimSlot(6)
	require.Equal(t, 2, slotIndex(pool, held))
	defer held.Release()
	require.Nil(t, pool.TryClaimSlot(6))
	require.Zero(t, pool.cursor.Load())

	require.True(t, held.Busy())
	require.Nil(t, (*Pool)(nil).TryClaimSlot(6))
	require.Nil(t, new(Pool).TryClaimSlot(6))
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		s := pool.TryClaimSlot(0)
		if s != pool.Slot(0) {
			t.Fatal("idle slot was not claimed")
		}
		s.Release()
		if pool.TryClaimSlot(6) != nil {
			t.Fatal("claimed a busy slot")
		}
	}))
}

func TestChatCacheSlotFill(t *testing.T) {
	for _, k := range []int{64, 1024} {
		for _, first := range []int{1, k - 1} {
			t.Run(fmt.Sprintf("K%d/slot%d", k, first), func(t *testing.T) {
				pool := newTestPool(k, Policy{})
				for range 2 {
					s := benchPrefixClaim(pool, uint64(first))
					require.Same(t, pool.Slot(first), s)
					require.True(t, s.Busy())
					s.Release()
				}
				require.Zero(t, pool.cursor.Load())

				held := make([]*Session, k)
				checks := k // one preferred-slot probe per request
				for i := range k {
					s := benchPrefixClaim(pool, uint64(first))
					idx := slotIndex(pool, s)
					require.GreaterOrEqual(t, idx, 0)
					require.Nil(t, held[idx], "double lease of slot %d", idx)
					require.True(t, s.Busy())
					cursor := pool.cursor.Load()
					require.Equal(t, uint64(i), cursor, "rotate once per miss")
					if i == 0 {
						require.Equal(t, first, idx)
					} else {
						// Every slot skipped between this start and the winner must still be held.
						for j := int(cursor) % k; j != idx; j = (j + 1) % k {
							require.NotNil(t, held[j])
							require.True(t, held[j].Busy())
							checks++
						}
						checks++ // rotating winner
					}
					held[idx] = s
				}
				require.LessOrEqual(t, checks, 3*k-2)
				t.Logf("checks=%d bound=%d claims=%d rotations=%d", checks, 3*k-2, k, pool.cursor.Load())
				for _, s := range held {
					require.True(t, s.Busy())
					s.Release()
				}
			})
		}
	}
}

func TestChatCacheSlotCAS(t *testing.T) {
	pool := newTestPool(4, Policy{})
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	pool.hooks = &hooks{reserve: func() {
		arrived <- struct{}{}
		<-release
	}}
	results := make(chan *Session, 2)
	deadline := time.After(5 * time.Second)
	for range 2 {
		go func() { results <- benchPrefixClaim(pool, 3) }()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-deadline:
			close(release)
			t.Fatal("both claimants must observe the preferred slot idle before CAS")
		}
	}
	bothAtPreferred := !pool.Slot(3).Busy() && pool.cursor.Load() == 0
	close(release)
	require.True(t, bothAtPreferred, "neither contender may have claimed or rotated before the barrier")
	var slots []int
	for range 2 {
		select {
		case s := <-results:
			require.NotNil(t, s)
			defer s.Release()
			require.True(t, s.Busy())
			slots = append(slots, slotIndex(pool, s))
		case <-deadline:
			t.Fatal("claim did not complete after releasing barrier")
		}
	}
	require.ElementsMatch(t, []int{3, 1}, slots)
	require.Equal(t, uint64(1), pool.cursor.Load())
}

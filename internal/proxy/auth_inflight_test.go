// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestRangeInFlightUsers(t *testing.T) {
	keys := &mutKeyLoader{}
	org := &fakeOrgMembershipLoader{err: context.Canceled}
	a := NewAuthWithMembership(keys, noopUserLoader{}, nil, org, nil, true)
	sample := func(want ...[2]int64) bool {
		t.Helper()
		var got [][2]int64
		ok := a.RangeInFlightUsers(func(id, n int64) { got = append(got, [2]int64{id, n}) })
		require.Equal(t, want, got)
		return ok
	}
	require.False(t, sample())
	a.SetInstancesProvider(fakeInstances(2))
	require.False(t, sample())
	require.ErrorIs(t, a.Reload(t.Context()), context.Canceled)
	require.False(t, sample())
	org.err = nil
	require.NoError(t, a.Reload(t.Context()))
	require.True(t, sample())

	first, second := activeKey(1, 42, 10), activeKey(2, 42, 20)
	keys.keys = map[string]domain.KeyMeta{"k1": first, "k2": second, "idle": activeKey(3, 43, 10)}
	require.NoError(t, a.Reload(t.Context()))
	l1, ok := a.Acquire(first)
	require.True(t, ok)
	l2, ok := a.Acquire(second)
	require.True(t, ok)
	require.True(t, sample([2]int64{42, 2}))
	require.NoError(t, a.Reload(t.Context()))
	require.True(t, sample([2]int64{42, 2}))
	org.err = context.Canceled
	require.ErrorIs(t, a.Reload(t.Context()), context.Canceled)
	require.True(t, sample([2]int64{42, 2}))
	a.Release(first, l1)
	a.Release(second, l2)
	require.True(t, sample())
}

func BenchmarkInFlightUsers(b *testing.B) {
	const size = 50_000
	keys := make(map[string]domain.KeyMeta, size)
	for i := 1; i <= size; i++ {
		keys[strconv.Itoa(i)] = activeKey(int64(i), int64(i), 10)
	}
	a := NewAuth(noopKeyLoader{keys: keys}, noopUserLoader{}, nil, nil, true)
	require.NoError(b, a.Reload(b.Context()))
	for _, active := range []int{50, size} {
		b.Run(strconv.Itoa(active), func(b *testing.B) {
			for id, c := range a.gate.store.Load().users {
				c.Store(0)
				if id%int64(size/active) == 0 {
					c.Store(1)
				}
			}
			var total int64
			for b.Loop() {
				a.RangeInFlightUsers(func(_, n int64) { total += n })
			}
			require.Equal(b, int64(b.N*active), total)
		})
	}
}

// Auth.InFlightUsers 保留本机全量（含 0）只读契约，跨 reload 继承在途数。
func TestAuthInFlightUsersAcquireRelease(t *testing.T) {
	loader := &mutKeyLoader{keys: map[string]domain.KeyMeta{
		"k1": activeKeyWithMax(1, 1, 10), // user 1, user 上限 10
		"k2": activeKeyWithMax(2, 2, 10), // user 2
		"k3": activeKeyWithMax(3, 3, 10), // user 3
	}}
	a := NewAuth(loader, noopUserLoader{}, nil, nil, true)
	require.NoError(t, a.Reload(context.Background()))

	m1 := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 10, KeyMaxConc: 10,
		KeyStatus: domain.KeyStatusActive, UserStatus: domain.UserStatusActive}

	// 初始无在途：全部 0（访问器保留 0 值条目）。
	got := a.InFlightUsers()
	require.Len(t, got, 3, "快照 3 用户全在 map（含 0 在途）")
	require.Equal(t, int64(0), got[1])

	// user 1 并发 acquire 2 次（key 上限 10 不阻）
	_, ok1 := a.Acquire(m1)
	require.True(t, ok1)
	_, ok2 := a.Acquire(m1)
	require.True(t, ok2)
	got = a.InFlightUsers()
	require.Equal(t, int64(2), got[1], "acquire×2 后在途=2")
	require.Equal(t, int64(0), got[2], "未 acquire 用户 0")
	require.Equal(t, int64(0), got[3])

	// release 1 次 → 在途回落
	a.Release(m1, 1)
	got = a.InFlightUsers()
	require.Equal(t, int64(1), got[1], "release×1 后在途=1")

	// 全部 release → 0（非删除条目——快照在途继承，users map 恒含快照用户）
	a.Release(m1, 1)
	got = a.InFlightUsers()
	require.Equal(t, int64(0), got[1], "全部 release 后在途=0")

	// 跨 reload 在途继承（acquire 后再 Reload，新快照继承旧值）
	_, ok3 := a.Acquire(m1)
	require.True(t, ok3)
	require.NoError(t, a.Reload(context.Background()))
	got = a.InFlightUsers()
	require.Equal(t, int64(1), got[1], "reload 后新快照继承在途=1")
}

// activeKeyWithMax 带并发上限的启用态 KeyMeta（UserMaxConc > 0——限流 + 计数；
// activeKey 的 0 = 不限并发但仍计数——计数与限流解耦，排行数据源，spec
// 2026-08-15）。
func activeKeyWithMax(keyID, userID int64, maxConc int) domain.KeyMeta {
	m := activeKey(keyID, userID, 0)
	m.UserMaxConc = maxConc
	return m
}

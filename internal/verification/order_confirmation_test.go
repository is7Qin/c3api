// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package verification

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/pkg/redisx"
)

func TestOrderConfirmationWindow(t *testing.T) {
	ctx := context.Background()
	first, mr := newTestStore(t)
	client, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(client) })
	second := New(client)
	stores := []*Store{first, second}
	const key = "c3api:order-confirm:17"
	for i := 1; i <= 6; i++ {
		if i == 2 {
			mr.FastForward(30 * time.Second)
		}
		allowed, err := stores[(i-1)%2].AllowOrderConfirmation(ctx, 17)
		require.NoError(t, err)
		require.Equal(t, i <= 5, allowed)
	}
	count, err := mr.Get(key)
	require.NoError(t, err)
	require.Equal(t, "6", count)
	allowed, err := second.AllowOrderConfirmation(ctx, 18)
	require.NoError(t, err)
	require.True(t, allowed)

	mr.FastForward(29 * time.Second)
	allowed, err = first.AllowOrderConfirmation(ctx, 17)
	require.NoError(t, err)
	require.False(t, allowed)
	require.Equal(t, time.Second, mr.TTL(key))
	mr.FastForward(time.Second)
	allowed, err = second.AllowOrderConfirmation(ctx, 17)
	require.NoError(t, err)
	require.True(t, allowed)
	require.Equal(t, time.Minute, mr.TTL(key))

	require.NoError(t, redisx.Close(client))
	allowed, err = second.AllowOrderConfirmation(ctx, 17)
	require.Error(t, err)
	require.False(t, allowed)
}

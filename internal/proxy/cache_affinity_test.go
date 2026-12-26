// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

func TestAffinityIdentity_prefersExplicitKeys(t *testing.T) {
	tests := []struct {
		name   string
		values [][]byte
		want   string
		has    bool
	}{
		{name: "prompt cache key", values: [][]byte{[]byte(`"prompt"`), []byte(`"conversation"`), []byte(`"session"`)}, want: "prompt", has: true},
		{name: "conversation fallback", values: [][]byte{nil, []byte(`"conversation"`), []byte(`"session"`)}, want: "conversation", has: true},
		{name: "session fallback", values: [][]byte{nil, nil, []byte(`"session"`)}, want: "session", has: true},
		{name: "null and missing", values: [][]byte{nil, []byte("null"), nil}, has: false},
		{name: "non-string ignored", values: [][]byte{[]byte("42"), []byte("true"), []byte(`[]`)}, has: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rm reqMeta
			rm.setEntryIdentity(nil, tc.values, domain.FormatOpenAIChat)
			require.Equal(t, tc.has, rm.HasAffinity)
			if tc.has {
				require.Equal(t, scheduler.CacheAffinityHash(tc.want), rm.AffinityHash)
			}
		})
	}
}

func TestAffinityIdentity_emptyExplicitKeyUsesNoAffinity(t *testing.T) {
	var rm reqMeta
	rm.setEntryIdentity(nil, [][]byte{[]byte(`""`), []byte(`""`), []byte(`""`)}, domain.FormatOpenAIChat)
	require.Zero(t, rm.AffinityHash)
	require.False(t, rm.HasAffinity)
}

func TestAffinityIdentityFromFrame_readsOnlyTopLevelExplicitKeys(t *testing.T) {
	frame := []byte(`{"input":{"session_id":"nested"},"conversation_id":"conversation"}`)
	var rm reqMeta
	setWSIdentity(&rm, nil, frame)
	require.Equal(t, "conversation_id", frameAffinityKeys[rm.bodyKey])
	require.True(t, rm.HasAffinity)
	require.Equal(t, scheduler.CacheAffinityHash("conversation"), rm.AffinityHash)
	require.Equal(t, `"conversation"`, string(rm.convBody))
}

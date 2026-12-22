// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

func TestTransportMediaFidelity(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeAPIKey, credential.TypeCustom, credential.TypeResponsesSpecial, credential.TypeCodexOAuth, credential.TypeCodexPAT, credential.TypeSIWC, credential.TypeBPS, "", "unknown"} {
		supply := TransportFor(typ, nil)
		for n := range 256 { // include unrecognized feature bits: narrowing must not turn them into plain text
			m := credential.Media(n)
			demand := MediaTransport(m)
			require.Zero(t, demand&(TransportDynamicAction|TransportConvertedResponses))
			require.Equal(t, credential.SupportsMedia(typ, m), supply.Supports(demand), "first reservation and WS followup differ: %q, %d", typ, m)
		}
	}
	require.False(t, MediaTransport(credential.MediaEnvelope).Supports(MediaTransport(credential.MediaVideo)))
}

func TestTransportScope(t *testing.T) {
	for _, tc := range []struct {
		scope               TemplateScope
		safe, unsafe, other bool
	}{
		{TemplateScope{}, true, true, true},
		{TemplateScope{ID: 7, Mode: TemplateExclude}, false, false, true},
		{TemplateScope{ID: 7, Mode: TemplateNative}, true, false, true},
		{TemplateScope{ID: 7, Mode: TemplateOnly}, true, false, false},
		{TemplateScope{Mode: TemplateOnly}, false, false, false},
		{TemplateScope{ID: 7, Mode: 99}, false, false, false},
	} {
		require.Equal(t, tc.safe, tc.scope.Allows(7, true))
		require.Equal(t, tc.unsafe, tc.scope.Allows(7, false))
		require.Equal(t, tc.other, tc.scope.Allows(8, false))
		require.Equal(t, tc.other, tc.scope.Allows(8, true))
	}
	require.False(t, TemplateScope{Mode: TemplateOnly}.Allows(0, true))
}

func TestTransportRequiresEveryCapability(t *testing.T) {
	fixed := NewTemplateUpstream(map[string]string{"gemini": "models/{model}:generateContent"}, nil)
	both := TransportDynamicAction | TransportConvertedResponses
	require.True(t, Transport(0).Supports(0))
	require.True(t, TransportFor(credential.TypeCustom, nil).Supports(both))
	require.True(t, TransportFor(credential.TypeAPIKey, fixed).Supports(both), "only custom paths override the default")
	caps := TransportFor(credential.TypeCustom, fixed)
	require.True(t, caps.Supports(TransportConvertedResponses))
	require.False(t, caps.Supports(both))
	require.False(t, TransportFor(credential.TypeBPS, nil).Supports(TransportConvertedResponses))
	require.False(t, TransportFor("", nil).Supports(TransportConvertedResponses))
}

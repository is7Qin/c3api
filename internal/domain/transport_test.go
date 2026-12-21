// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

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

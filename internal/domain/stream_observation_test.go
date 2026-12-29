// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamObservationSignals(t *testing.T) {
	require.Equal(t, StreamSignals(127), StreamSignalsKnown)
	for _, mask := range []StreamSignals{0, 1 << 14} {
		require.Equal(t, []string{}, mask.Names())
		require.Equal(t, []string{}, mask.PublicNames())
	}
	mask := StreamSignals(127 | 1<<14)
	require.Equal(t, []string{"request_canceled", "request_deadline", "downstream_io_error", "write_budget_claimed", "sdk_read_canceled", "source_read_canceled", "gateway_budget_expired"}, mask.Names())
	require.Equal(t, []string{"request_canceled", "request_deadline", "downstream_io_error", "write_interrupted", "read_canceled", "time_budget_expired"}, mask.PublicNames())
	for i, bit := range []StreamSignals{StreamRequestCanceled, StreamRequestDeadline, StreamDownstreamIOError, StreamWriteBudgetClaimed, StreamSDKReadCanceled, StreamSourceReadCanceled, StreamGatewayBudgetExpired} {
		require.Equal(t, StreamSignals(1<<i), bit)
		require.Equal(t, []string{mask.Names()[i]}, bit.Names())
	}
	for _, bit := range []StreamSignals{16, 32, 48} {
		require.Equal(t, []string{"read_canceled"}, bit.PublicNames())
	}
}

func TestStreamObservationTerminal(t *testing.T) {
	for _, value := range []*bool{nil, new(true), new(false)} {
		require.Equal(t, value, StreamTerminalFrom(value).Bool())
	}
	require.Nil(t, StreamObservation{}.SourceTerminal.Bool())
	row, err := json.Marshal(UsageLog{Stream: &StreamObservation{Signals: 127}})
	require.NoError(t, err)
	require.NotContains(t, string(row), `"Stream":`)
	t.Logf("UsageLog=%d, StreamObservation=%d", reflect.TypeFor[UsageLog]().Size(), reflect.TypeFor[StreamObservation]().Size())
	require.LessOrEqual(t, reflect.TypeFor[UsageLog]().Size(), uintptr(448))
}

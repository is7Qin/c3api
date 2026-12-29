// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package user

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestStreamObservationIndependentOfRule(t *testing.T) {
	for _, message := range []string{"", "please retry"} {
		h := newTestUserAPI(t, domain.Rule{Name: "transport", Enabled: true, Priority: 1,
			When: domain.RuleWhen{Kind: new("5xx"), ErrorMessageContains: new("private-marker")},
			Then: domain.RuleThen{CustomMessage: &message}})
		row := errRow(domain.ErrAbort, 499, "private-marker request_canceled")
		row.Stream = &domain.StreamObservation{Signals: 1<<12 | domain.StreamSourceReadCanceled | domain.StreamSDKReadCanceled}
		dto := h.toAPIErrLog(row)
		require.Equal(t, &message, dto.ErrorMessage)
		b, err := json.Marshal(dto)
		require.NoError(t, err)
		require.NotContains(t, string(b), "private-marker")
		var wire map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b, &wire))
		require.JSONEq(t, `{"signals":["read_canceled"],"business_bytes":null,"source_terminal_seen":null}`, string(wire["stream"]))
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSupplierPercentRoundTrip(t *testing.T) {
	for bp := 0; bp <= 10000; bp++ {
		raw, err := json.Marshal(BPToPercent(bp))
		require.NoError(t, err)
		got, err := PercentToBPChecked(raw)
		require.NoError(t, err, "bp=%d, json=%s", bp, raw)
		require.Equal(t, bp, got, "json=%s", raw)
	}
}

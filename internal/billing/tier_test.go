// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNormalizeTier service_tier 归一化纯函数：ultrafast 是独立档（不 alias
// priority/fast），大小写不敏感、去空格；空/auto/default/scale/未知 → TierAuto。
func TestNormalizeTier(t *testing.T) {
	cases := []struct {
		raw  string
		want Tier
	}{
		{"ultrafast", TierUltrafast},
		{" ULTRAFAST ", TierUltrafast},
		{"priority", TierPriority},
		{"fast", TierFast},
		{"flex", TierFlex},
		{"auto", TierAuto},
		{"scale", TierAuto},
		{"", TierAuto},
		{"bogus", TierAuto},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			require.Equal(t, c.want, NormalizeTier(c.raw))
		})
	}
	require.Equal(t, "ultrafast", TierUltrafast.String(), "String 回写落库值")
	require.Equal(t, "auto", TierAuto.String())
}

// SPDX-License-Identifier: AGPL-3.0-or-later
package quality

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFoldInfersRetryOnlyForAdjacentSameAccount(t *testing.T) {
	for _, tc := range []struct {
		ordinal        uint8
		previous       int64
		explicit, want string
	}{
		{1, 0, "", "initial"},
		{2, 10, "", "retry"},
		{3, 11, "", "failover"},
		{2, 0, "", "failover"},
		{2, 10, "failover", "failover"},
		{2, 11, "retry", "retry"},
	} {
		fact, err := makeFact(foldSeed{accountID: 10, prevAccount: tc.previous, hasPrev: tc.previous != 0,
			ordinal: tc.ordinal, transition: tc.explicit, lane: "primary", outcome: "429"}, 0)
		require.NoError(t, err)
		got, ok := foldTransitionString(fact.transition)
		require.True(t, ok)
		require.Equal(t, tc.want, got, "%+v", tc)
	}
}

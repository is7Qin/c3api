// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package api

import (
	"testing"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestSnapshotRowXID(t *testing.T) {
	require.Zero(t, SnapshotRowXID(nil))
	require.Zero(t, SnapshotRowXID(&Selection{}))
	require.Zero(t, SnapshotRowXID(&Selection{Ext: &domain.AccountExt{}}))
	require.Equal(t, int64(704), SnapshotRowXID(&Selection{Ext: &domain.AccountExt{SnapshotRowXID: 704}}))
}

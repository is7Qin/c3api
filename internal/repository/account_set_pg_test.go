// SPDX-License-Identifier: AGPL-3.0-or-later
package repository_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReentrySetSamplePG(t *testing.T) {
	r, pool := newPGReposShared(t), pgSharedPool(t)
	ctx := t.Context()
	before, err := r.Groups.CompileStalenessSnapshot(ctx)
	require.NoError(t, err)
	pgExec(t, pool, `UPDATE account_set_watermark SET revision = 7 WHERE id = 1`)
	after, err := r.Groups.CompileStalenessSnapshot(ctx)
	require.NoError(t, err)
	require.Zero(t, before.AccountSetRevision)
	require.Equal(t, int64(7), after.AccountSetRevision)
	after.AccountSetRevision = 0
	require.Equal(t, before, after, "the nine change hints have not moved")

	// Simulate a damaged watermark in this private clone.
	pgExec(t, pool, `ALTER TABLE account_set_watermark DROP CONSTRAINT account_set_watermark_revision_check`)
	pgExec(t, pool, `UPDATE account_set_watermark SET revision = -1 WHERE id = 1`)
	t.Run("invalid", func(t *testing.T) {
		_, err := r.Groups.CompileStalenessSnapshot(ctx)
		require.Error(t, err)
	})
	pgExec(t, pool, `DELETE FROM account_set_watermark WHERE id = 1`)
	_, missingWatermarkErr := r.Groups.CompileStalenessSnapshot(ctx)
	require.Error(t, missingWatermarkErr)
}

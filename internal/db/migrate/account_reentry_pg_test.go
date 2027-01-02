// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/db/migrate/catalog"
)

func TestAccountReentryMigrationPG(t *testing.T) {
	const liveIndex = `SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'accounts'
		AND indexdef = 'CREATE INDEX accounts_live_id ON public.accounts USING btree (id) WHERE (deleted_at IS NULL)'`
	checkSchema := func(t *testing.T, db *sql.DB) {
		t.Helper()
		require.Equal(t, 1, openCount(t, db, "account_set_watermark"))
		requireInt(t, db, `SELECT revision FROM public.account_set_watermark WHERE id = 1`, 0, "集合水位从零开始")
		requireInt(t, db, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = 'public' AND is_nullable = 'NO' AND (
			    (table_name = 'accounts' AND column_name = 'quota_unblocked_at_delete' AND data_type = 'boolean' AND column_default = 'false')
			 OR (table_name = 'account_set_watermark' AND column_name = 'id' AND data_type = 'smallint' AND column_default IS NULL)
			 OR (table_name = 'account_set_watermark' AND column_name = 'revision' AND data_type = 'bigint' AND column_default IS NULL))`, 3, "额度证明与集合水位列")
		requireInt(t, db, `SELECT count(*) FROM pg_constraint WHERE convalidated AND (
			    (conrelid = 'public.accounts'::regclass AND pg_get_constraintdef(oid) = 'CHECK (((NOT quota_unblocked_at_delete) OR (deleted_at IS NOT NULL)))')
			 OR (conrelid = 'public.account_set_watermark'::regclass AND pg_get_constraintdef(oid) IN
			    ('PRIMARY KEY (id)', 'CHECK ((id = 1))', 'CHECK ((revision >= 0))')))`, 4, "证明与唯一水位约束")
		requireInt(t, db, liveIndex, 1, "仅活号 id 的非唯一索引")
	}

	t.Run("fresh", func(t *testing.T) {
		db := newEmptyDB(t)
		up, err := Up(t.Context(), db, UpOptions{Target: 28, AllowContract: true})
		require.NoError(t, err)
		require.Equal(t, int64(28), up.To)
		checkSchema(t, db)

		// 即使形状完全匹配，也不能用 adopt 绕过停机门。
		execScript(t, db, `DROP TABLE public.`+catalog.ControlTable)
		_, err = Adopt(t.Context(), db, AdoptOptions{Snapshot: "0028"})
		require.ErrorContains(t, err, "requires zero instances")
		require.False(t, relationExists(t, db, catalog.ControlTable))
	})

	ctx := t.Context()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 27, AllowContract: true})
	require.NoError(t, err)
	at27, err := Inspect(ctx, db)
	require.NoError(t, err)
	execScript(t, db, `
INSERT INTO public.templates (name, base_url, credential_type, supported_formats, models, format_models, model_mapping, updated_at, created_at)
VALUES ('reentry', '', 'codex-oauth', '["openai-responses"]', '[]', '{}', '{}', '2026-08-01', '2026-08-01');
INSERT INTO public.accounts (name, upstream_key, updated_at, created_at, template_id, deleted_at)
VALUES ('live', '', '2026-08-01', '2026-08-01', 1, NULL),
       ('deleted', '', '2026-08-01', '2026-08-01', 1, '2026-08-02');`)
	require.Equal(t, int64(29), RequiredVersion)
	up, err := Up(ctx, db, UpOptions{Target: 28})
	require.NoError(t, err)
	require.Len(t, up.Applied, 1)
	require.Equal(t, PhaseExpand, up.Applied[0].Phase)
	at28, err := Inspect(ctx, db)
	require.NoError(t, err)
	checkSchema(t, db)
	requireInt(t, db, `SELECT count(*) FROM public.accounts WHERE NOT quota_unblocked_at_delete AND (
		(id = 1 AND name = 'live' AND enabled AND deleted_at IS NULL)
	 OR (id = 2 AND name = 'deleted' AND deleted_at = '2026-08-02'))`, 2, "在用账号和旧墓碑原样保留，不补额度证明")

	for _, tc := range []struct{ sql, code, constraint string }{
		{`UPDATE public.accounts SET quota_unblocked_at_delete = true WHERE id = 1`, "23514", "accounts_quota_unblocked_at_delete_check"},
		{`INSERT INTO public.account_set_watermark VALUES (1, 0)`, "23505", "account_set_watermark_pkey"},
		{`INSERT INTO public.account_set_watermark VALUES (2, 0)`, "23514", "account_set_watermark_id_check"},
		{`UPDATE public.account_set_watermark SET revision = -1`, "23514", "account_set_watermark_revision_check"},
	} {
		_, err := db.ExecContext(ctx, tc.sql)
		requirePGConstraint(t, err, tc.code, tc.constraint, tc.sql)
	}

	// 三道独立闸门：拒绝时不能丢失事实、改变形状或删账本。
	refused := func(reason string, proofs int64) {
		t.Helper()
		_, err := Down(ctx, db, DownOptions{AllowDestructive: true})
		require.ErrorContains(t, err, reason)
		require.Equal(t, versionRange(1, 28), appliedVersions(t, db))
		after, err := Inspect(ctx, db)
		require.NoError(t, err)
		require.Equal(t, at28.Static, after.Static)
		requireInt(t, db, liveIndex, 1, "拒退后活号索引仍在")
		require.Equal(t, 2, openCount(t, db, "accounts"))
		requireInt(t, db, `SELECT count(*) FROM public.accounts WHERE quota_unblocked_at_delete`, proofs, "拒退不改变额度证明")
	}
	execScript(t, db, `UPDATE public.accounts SET quota_unblocked_at_delete = true WHERE id = 2`)
	refused("quota_unblocked_at_delete", 1)
	requireInt(t, db, `SELECT revision FROM public.account_set_watermark WHERE id = 1`, 0, "零水位仍在")
	execScript(t, db, `UPDATE public.accounts SET quota_unblocked_at_delete = false WHERE id = 2;
		UPDATE public.account_set_watermark SET revision = 1`)
	refused("account_set_watermark", 0)
	requireInt(t, db, `SELECT revision FROM public.account_set_watermark WHERE id = 1`, 1, "非零水位仍在")
	execScript(t, db, `DELETE FROM public.account_set_watermark`)
	refused("account_set_watermark", 0)
	require.Zero(t, openCount(t, db, "account_set_watermark"), "不得擅自补回缺失水位")

	execScript(t, db, `INSERT INTO public.account_set_watermark VALUES (1, 0)`)
	down, err := Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, int64(27), down.Head)
	require.Equal(t, versionRange(1, 27), appliedVersions(t, db))
	afterDown, err := Inspect(ctx, db)
	require.NoError(t, err)
	require.Equal(t, at27.Static, afterDown.Static)
}

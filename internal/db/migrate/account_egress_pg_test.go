// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountEgressMigrationPG(t *testing.T) {
	ctx := t.Context()
	db := newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 24, AllowContract: true})
	require.NoError(t, err)
	execScript(t, db, `
INSERT INTO public.templates (name, base_url, credential_type, supported_formats, models, format_models, model_mapping, updated_at, created_at)
VALUES ('egress', '', 'bps', '["openai-responses"]', '[]', '{}', '{}', '2026-08-01', '2026-08-01');
INSERT INTO public.accounts (name, upstream_key, updated_at, created_at, template_id, proxy_id, identity_revision)
VALUES ('bound', '', '2026-08-01', '2026-08-01', 1, 9, 7),
       ('direct', '', '2026-08-01', '2026-08-01', 1, NULL, 3);`)

	up, err := Up(ctx, db, UpOptions{Target: 25})
	require.NoError(t, err)
	require.Len(t, up.Applied, 1)
	require.Equal(t, PhaseExpand, up.Applied[0].Phase)
	requireInt(t, db, `SELECT count(*) FROM public.accounts WHERE additional_proxy_ids = '[]' AND bps_auth_epoch IS NULL
		AND ((name = 'bound' AND proxy_id = 9 AND identity_revision = 7)
		  OR (name = 'direct' AND proxy_id IS NULL AND identity_revision = 3))`, 2, "升级保留旧绑定和 K，无须回填")

	for _, tc := range []struct{ name, tail string }{
		{"direct", `[2]`},
		{"bound", `{}`},
		{"bound", `null`},
		{"bound", `[1,2,3,4,5,6,7,8,10,11,12,13,14,15,16,17]`},
	} {
		_, err = db.ExecContext(ctx, `UPDATE public.accounts SET additional_proxy_ids = $1::jsonb WHERE name = $2`, tc.tail, tc.name)
		requirePGConstraint(t, err, "23514", "accounts_additional_proxy_ids_check", tc.tail)
	}
	for _, epoch := range []int64{-1, 0, 8} {
		_, err = db.ExecContext(ctx, `UPDATE public.accounts SET bps_auth_epoch = $1 WHERE name = 'bound'`, epoch)
		requirePGConstraint(t, err, "23514", "accounts_bps_auth_epoch_check", "epoch 必须在 [1, K]")
	}

	// 两道独立的回退闸门：任一拒绝都必须同时保留数据与账本。
	execScript(t, db, `UPDATE public.accounts SET additional_proxy_ids = '[3,1,2,4,5,6,7,8,10,11,12,13,14,15,16]' WHERE name = 'bound'`)
	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.ErrorContains(t, err, "additional_proxy_ids")
	require.Equal(t, versionRange(1, 25), appliedVersions(t, db))
	requireInt(t, db, `SELECT count(*) FROM public.accounts WHERE additional_proxy_ids = '[3,1,2,4,5,6,7,8,10,11,12,13,14,15,16]'`, 1, "尾项顺序不得变化")

	execScript(t, db, `UPDATE public.accounts SET additional_proxy_ids = '[]', bps_auth_epoch = 1 WHERE name = 'bound'`)
	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.ErrorContains(t, err, "bps_auth_epoch")
	require.Equal(t, versionRange(1, 25), appliedVersions(t, db))
	requireInt(t, db, `SELECT bps_auth_epoch FROM public.accounts WHERE name = 'bound'`, 1, "独立凭据代际不得丢失")

	execScript(t, db, `UPDATE public.accounts SET bps_auth_epoch = identity_revision WHERE name = 'bound'`)
	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	require.Equal(t, versionRange(1, 24), appliedVersions(t, db))
	requireInt(t, db, `SELECT count(*) FROM public.accounts WHERE proxy_id = 9 AND identity_revision = 7`, 1, "无损回退保留单出口和 K")
}

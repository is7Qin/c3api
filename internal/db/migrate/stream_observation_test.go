// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/repository"
)

func Test0026UpDownSQLPinned(t *testing.T) {
	up := sqlStatements(t, migrationBody(t, 26, true))
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.err_logs ADD COLUMN stream_signals smallint NULL;",
		"ALTER TABLE public.err_logs ADD COLUMN stream_business_bytes bigint NULL;",
		"ALTER TABLE public.err_logs ADD COLUMN stream_source_terminal_seen boolean NULL;",
	}, up)
	down := migrationBody(t, 26, false)
	requireRollbackMarker(t, down, "err_logs", "stream_signals", "stream_business_bytes", "stream_source_terminal_seen")
	require.Equal(t, []string{
		"SET search_path = public;",
		"ALTER TABLE public.err_logs DROP COLUMN IF EXISTS stream_source_terminal_seen;",
		"ALTER TABLE public.err_logs DROP COLUMN IF EXISTS stream_business_bytes;",
		"ALTER TABLE public.err_logs DROP COLUMN IF EXISTS stream_signals;",
	}, sqlStatements(t, down))
	alters := repository.ErrLogStreamAlters()
	require.Len(t, alters, len(up)-1)
	for i, ddl := range alters {
		require.Contains(t, ddl, "ADD COLUMN IF NOT EXISTS ")
		require.Equal(t, strings.Replace(up[i+1], "public.", "", 1), strings.Replace(ddl, " IF NOT EXISTS", "", 1)+";")
	}
}

func TestStreamObservationMigration(t *testing.T) {
	ctx, db := t.Context(), newEmptyDB(t)
	_, err := Up(ctx, db, UpOptions{Target: 25, AllowContract: true})
	require.NoError(t, err)
	execScript(t, db, `
CREATE TABLE public.err_logs_20260810 PARTITION OF public.err_logs FOR VALUES FROM ('2026-08-10 00:00Z') TO ('2026-08-11 00:00Z');
INSERT INTO public.err_logs (request_id, format, error_type, status_code, created_at)
VALUES ('before', 'openai-chat', 'abort', 499, '2026-08-10 12:00Z');`)
	old, err := Verify(ctx, db)
	require.NoError(t, err)
	// 单个历史分区被占用：沿用迁移锁预算，整步失败后可以重试。
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `LOCK TABLE public.err_logs_20260810 IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = Up(deadline, db, UpOptions{Target: 26})
	require.ErrorContains(t, err, "lock not acquired within lock_timeout=3s")
	require.NoError(t, tx.Rollback())
	require.Equal(t, versionRange(1, 25), appliedVersions(t, db))

	up, err := Up(ctx, db, UpOptions{Target: 26})
	require.NoError(t, err)
	require.Len(t, up.Applied, 1)
	require.Equal(t, PhaseExpand, up.Applied[0].Phase)
	require.Equal(t, ModeReadonly, Decide(old).Mode)
	execScript(t, db, `
CREATE TABLE public.err_logs_20260811 PARTITION OF public.err_logs FOR VALUES FROM ('2026-08-11 00:00Z') TO ('2026-08-12 00:00Z');
INSERT INTO public.err_logs (request_id, format, error_type, status_code, created_at)
VALUES ('old-writer', 'openai-chat', 'abort', 499, '2026-08-11 12:00Z');
INSERT INTO public.err_logs (request_id, format, created_at, stream_signals, stream_business_bytes, stream_source_terminal_seen)
VALUES ('zero', 'openai-chat', '2026-08-10 12:00Z', 0, 0, false),
       ('observed', 'openai-chat', '2026-08-11 12:00Z', 17, 4294967297, true);`)
	requireInt(t, db, `SELECT count(*) FROM public.err_logs WHERE status_code = 499 AND error_type = 'abort'
		AND stream_signals IS NULL AND stream_business_bytes IS NULL AND stream_source_terminal_seen IS NULL`, 2, "历史和旧写者不补证据")
	requireInt(t, db, `SELECT count(*) FROM public.err_logs WHERE stream_signals = 0 AND stream_business_bytes = 0
		AND NOT stream_source_terminal_seen`, 1, "已有分区保留零和假")
	requireInt(t, db, `SELECT count(*) FROM public.err_logs WHERE stream_signals = 17 AND stream_business_bytes = 4294967297
		AND stream_source_terminal_seen`, 1, "新分区继承三列")
	_, err = Down(ctx, db, DownOptions{AllowDestructive: true})
	require.NoError(t, err)
	requireInt(t, db, `SELECT count(*) FROM public.err_logs`, 4, "down 只丢诊断，不丢历史行")
}

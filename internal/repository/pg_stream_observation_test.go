// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestPGStreamObservation(t *testing.T) {
	ctx := t.Context()
	repos, pool := g0InternalDB(t)
	require.NoError(t, repos.EnsureErrLogPartitioned(ctx, g0ProbeSeedTime)) // 重复自举
	logs := []*domain.UsageLog{
		{RequestID: "legacy"},
		{RequestID: "zero", Stream: &domain.StreamObservation{BytesKnown: true, SourceTerminal: domain.StreamTerminalUnseen}},
		{RequestID: "no-output", Stream: &domain.StreamObservation{Signals: domain.StreamRequestCanceled}},
		{RequestID: "observed", Stream: &domain.StreamObservation{Signals: 1<<10 | domain.StreamSDKReadCanceled,
			BytesKnown: true, BusinessBytes: 1<<32 + 1, SourceTerminal: domain.StreamTerminalSeen}},
	}
	for _, l := range logs {
		l.Format, l.CreatedAt, l.ErrorType = domain.FormatOpenAIChat, g0ProbeSeedTime, domain.ErrAbort
	}
	require.NoError(t, repos.InsertErrLogBatch(ctx, logs))
	rows, err := repos.QueryErrLogs(ctx, ErrLogQuery{Limit: 4})
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, &domain.StreamObservation{Signals: 16, BytesKnown: true, BusinessBytes: 4294967297, SourceTerminal: domain.StreamTerminalSeen}, rows[0].Stream)
	require.Equal(t, &domain.StreamObservation{Signals: 1}, rows[1].Stream)
	require.Equal(t, &domain.StreamObservation{BytesKnown: true, SourceTerminal: domain.StreamTerminalUnseen}, rows[2].Stream)
	require.Nil(t, rows[3].Stream)
	require.Equal(t, domain.StreamSignals(1040), logs[3].Stream.Signals, "不要修改共享输入")
	var matches int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM err_logs WHERE
		(request_id='observed' AND stream_signals=16) OR
		(request_id='zero' AND stream_signals=0 AND stream_business_bytes=0 AND NOT stream_source_terminal_seen) OR
		(request_id='no-output' AND stream_signals=1 AND stream_business_bytes IS NULL AND stream_source_terminal_seen IS NULL) OR
		(request_id='legacy' AND stream_signals IS NULL AND stream_business_bytes IS NULL AND stream_source_terminal_seen IS NULL)`).Scan(&matches))
	require.Equal(t, 4, matches)
	_, err = pool.Exec(ctx, `
		UPDATE err_logs SET stream_business_bytes=99, stream_source_terminal_seen=true WHERE request_id='legacy';
		UPDATE err_logs SET stream_signals=1024 WHERE request_id='zero';`)
	require.NoError(t, err)
	rows, err = repos.QueryErrLogs(ctx, ErrLogQuery{Limit: 4})
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, &domain.StreamObservation{BytesKnown: true, SourceTerminal: domain.StreamTerminalUnseen}, rows[2].Stream, "未来位不得变成已知信号或丢失观测")
	require.Nil(t, rows[3].Stream, "没有采集标记，不能从其他字段补造诊断")
}

func TestPGStreamObservationFilterBeforeLimit(t *testing.T) {
	ctx := t.Context()
	repos, _ := g0InternalDB(t)
	from := g0ProbeSeedTime
	to := from.Add(24 * time.Hour)
	require.NoError(t, repos.EnsureErrLogPartitions(ctx, from, to))
	logs := []*domain.UsageLog{
		{RequestID: "first", CreatedAt: from},
		{RequestID: "before", CreatedAt: from.Add(-time.Second)},
		{RequestID: "after", CreatedAt: to.Add(time.Second)},
		{RequestID: "last", CreatedAt: to},
		{RequestID: "other-user", CreatedAt: to, UserID: 2},
		{RequestID: "abort", CreatedAt: to, ErrorType: domain.ErrAbort},
		{RequestID: "abort", CreatedAt: to, ErrorType: domain.ErrAbort},
	}
	for _, l := range logs {
		l.Format = domain.FormatOpenAIChat
		if l.UserID == 0 {
			l.UserID = 1
		}
		if l.ErrorType == "" {
			l.ErrorType = domain.Err5xx
		}
	}
	require.NoError(t, repos.InsertErrLogBatch(ctx, logs))
	q := ErrLogQuery{UserID: 1, From: &from, To: &to, Limit: 1, ExcludeAborts: true}
	rows, err := repos.QueryErrLogs(ctx, q)
	require.NoError(t, err)
	require.Len(t, rows, 2, "limit+1 必须在过滤后才探测")
	require.Equal(t, "last", rows[0].RequestID)
	require.Equal(t, "first", rows[1].RequestID)
	q.Cursor, q.ErrorType = rows[0].ID, "429"
	rows, err = repos.QueryErrLogs(ctx, q)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestPGStreamObservationLargeBatchAtomic(t *testing.T) {
	ctx := t.Context()
	repos, pool := g0InternalDB(t)
	// 所有可选列都设置：不分段会超过 PG 单语句 65535 参数的限制。
	row := &domain.UsageLog{RequestID: "large", Format: domain.FormatOpenAIChat, CreatedAt: g0ProbeSeedTime,
		GroupID: 1, UserID: 2, KeyID: 3, AccountID: 4, TemplateID: 5, ClientIP: "127.0.0.1", BillingTier: "flex",
		ErrorType: domain.ErrAbort, ErrorMessage: new("error"), CommitState: new("response_started"), AttemptOrdinal: new(int16(1)),
		Stream: &domain.StreamObservation{Signals: domain.StreamDownstreamIOError, BytesKnown: true, SourceTerminal: domain.StreamTerminalUnseen}}
	logs := make([]*domain.UsageLog, 4001)
	for i := range logs {
		logs[i] = row
	}
	require.NoError(t, repos.InsertErrLogBatch(ctx, logs))
	bad := *row
	bad.CreatedAt = g0ProbeSeedTime.Add(-365 * 24 * time.Hour) // 末段写到不存在的分区
	logs[len(logs)-1] = &bad
	var pgErr *pgconn.PgError
	require.ErrorAs(t, repos.InsertErrLogBatch(ctx, logs), &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	var total, observed int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE stream_signals=4) FROM err_logs`).Scan(&total, &observed))
	require.Equal(t, 4001, total, "失败的整批都必须回滚，不能只回滚末段")
	require.Equal(t, total, observed, "不能丢掉后段的观测")
}

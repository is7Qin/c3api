// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// err_logs 错误明细审计（分表设计：独立于 usage_logs 的瘦表——拒绝/
// 异常路径的 status_code/error_message 等审计字段由本表承载）。写入来源：
// usage.ErrLogWorker（有界队列 + 背压采样丢弃；recordRejected 本地拒绝 + 401
// 鉴权失败 + record/finish 错误行半异常双轨）。生产分区表 DDL 由版本迁移管理。

import (
	"context"
	"slices"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/errlog"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// ErrLogQuery err_logs 查询过滤面（/errlogs API 同构 /usages：分页 + error_type/
// status_code/时间范围/model/group 等——完整错误面，status_code/error_type 全值）。
//
// R1-c：canonical 在 internal/inputmodel；为何必须是别名（而非新定义）见 inputmodel_identity.go。
type ErrLogQuery = inputmodel.ErrLogQuery

type ErrLogRepo struct{ client *ent.Client }

const errLogBatchRows = 3000 // 21 列（含自增 id）× 3000 < PG 的 65535 参数上限。

// InsertBatch 普通批保持单语句；超大批同事务分段，避免失败重投时重复写入前段。
func (r *ErrLogRepo) InsertBatch(ctx context.Context, logs []*domain.UsageLog) error {
	if len(logs) == 0 {
		return nil
	}
	if len(logs) <= errLogBatchRows {
		return insertErrLogChunk(ctx, r.client.ErrLog, logs)
	}
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nolint:errcheck // Commit 成功后事务已关闭。
	for chunk := range slices.Chunk(logs, errLogBatchRows) {
		if err := insertErrLogChunk(ctx, tx.ErrLog, chunk); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insertErrLogChunk(ctx context.Context, client *ent.ErrLogClient, logs []*domain.UsageLog) error {
	builders := make([]*ent.ErrLogCreate, 0, len(logs))
	for _, l := range logs {
		builders = append(builders, buildErrLogCreate(client, l))
	}
	return client.CreateBulk(builders...).Exec(ctx)
}

// buildErrLogCreate 构建单条 err_logs 插入构建器（域内 UsageLog 瞬态审计字段
// 投影：request_id/归属四元组/model/format/status_code/error_type/error_message/
// latency_ms/billing_tier/created_at——无 token/价格列）。归属 0 = NULL 落库
// （SQL 不写该列）；ErrorMessage nil = NULL；BillingTier 空 = NULL。
func buildErrLogCreate(client *ent.ErrLogClient, l *domain.UsageLog) *ent.ErrLogCreate {
	c := client.Create().
		SetRequestID(l.RequestID).
		SetModel(l.Model).
		SetFormat(errlog.Format(l.Format)).
		SetStatusCode(l.StatusCode).
		SetErrorType(string(l.ErrorType)).
		// commit_state（spec-stream-failure-truth §5.4）：错误明细侧同样携带
		// 交付事实——nil = 未知（历史行/未接事实路径）。
		SetNillableCommitState(l.CommitState).
		// attempt_ordinal（spec 2026-11-18 retry-observability §4）：S3 去重锚。
		// nil ⇒ 该列不写（NULL = 无 attempt 语义：本地拒绝/record/handled=true
		// 终态）。列由 0003 的 ALTER 加（本表是分区表，ent 迁移不建它）。
		SetNillableAttemptOrdinal(l.AttemptOrdinal).
		SetLatencyMs(l.LatencyMS).
		SetCreatedAt(l.CreatedAt)
	if s := l.Stream; s != nil {
		c.SetStreamSignals(int16(s.Signals & domain.StreamSignalsKnown)).
			SetNillableStreamSourceTerminalSeen(s.SourceTerminal.Bool())
		if s.BytesKnown {
			c.SetStreamBusinessBytes(s.BusinessBytes)
		}
	}
	// client_ip（S-E 2026-08-17）：非空才 Set（ent 只落被 Set 的列——拒绝行
	// 恒带；空 = NULL 不写该列）。
	if l.ClientIP != "" {
		c = c.SetClientIP(l.ClientIP)
	}
	if l.GroupID > 0 {
		c = c.SetGroupID(l.GroupID)
	}
	if l.AccountID > 0 {
		c = c.SetAccountID(l.AccountID)
	}
	if l.TemplateID > 0 {
		c = c.SetTemplateID(l.TemplateID)
	}
	if l.UserID > 0 {
		c = c.SetUserID(l.UserID)
	}
	if l.KeyID > 0 {
		c = c.SetKeyID(l.KeyID)
	}
	if l.ErrorMessage != nil {
		c = c.SetErrorMessage(*l.ErrorMessage)
	}
	if l.BillingTier != "" {
		c = c.SetBillingTier(l.BillingTier)
	}
	return c
}

// QueryErrLogs err_logs keyset 游标分页查询（与 QueryUsages 同构：id 主键
// 游标 + from/to 必填 + LIMIT limit+1 探测下一页；去 Count——Total 已从契约移除）。
func (r *ErrLogRepo) QueryErrLogs(ctx context.Context, q ErrLogQuery) ([]*domain.UsageLog, error) {
	pred := r.client.ErrLog.Query()
	if q.GroupID > 0 {
		pred = pred.Where(errlog.GroupIDEQ(q.GroupID))
	}
	if q.AccountID > 0 {
		pred = pred.Where(errlog.AccountIDEQ(q.AccountID))
	}
	if q.UserID > 0 {
		pred = pred.Where(errlog.UserIDEQ(q.UserID))
	}
	if q.KeyID > 0 {
		pred = pred.Where(errlog.KeyIDEQ(q.KeyID))
	}
	if q.Model != "" {
		pred = pred.Where(errlog.ModelEQ(q.Model))
	}
	if q.Format != "" {
		pred = pred.Where(errlog.FormatEQ(errlog.Format(q.Format)))
	}
	if q.StatusCode > 0 {
		pred = pred.Where(errlog.StatusCodeEQ(q.StatusCode))
	}
	if q.ErrorType != "" {
		pred = pred.Where(errlog.ErrorTypeEQ(q.ErrorType))
	}
	if q.ExcludeAborts {
		pred = pred.Where(errlog.ErrorTypeNEQ(string(domain.ErrAbort)))
	}
	if q.From != nil {
		pred = pred.Where(errlog.CreatedAtGTE(*q.From))
	}
	if q.To != nil {
		pred = pred.Where(errlog.CreatedAtLTE(*q.To))
	}
	if q.Cursor > 0 {
		pred = pred.Where(errlog.IDLT(q.Cursor))
	}
	limit := logQueryLimit(q.Limit)
	rows, err := pred.Order(ent.Desc(errlog.FieldID)).Limit(limit + 1).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.UsageLog, 0, len(rows))
	for _, row := range rows {
		l := &domain.UsageLog{
			ID: row.ID, RequestID: row.RequestID,
			Model: row.Model, Format: domain.RequestFormat(row.Format),
			StatusCode: row.StatusCode, ErrorType: domain.ErrorType(row.ErrorType),
			ErrorMessage: row.ErrorMessage,
			CommitState:  row.CommitState,
			LatencyMS:    row.LatencyMs,
			CreatedAt:    row.CreatedAt,
		}
		if row.StreamSignals != nil {
			l.Stream = &domain.StreamObservation{
				Signals:        domain.StreamSignals(*row.StreamSignals) & domain.StreamSignalsKnown,
				BytesKnown:     row.StreamBusinessBytes != nil,
				BusinessBytes:  logValueOrZero(row.StreamBusinessBytes),
				SourceTerminal: domain.StreamTerminalFrom(row.StreamSourceTerminalSeen),
			}
		}
		l.ClientIP = logValueOrZero(row.ClientIP)
		l.GroupID = logValueOrZero(row.GroupID)
		l.AccountID = logValueOrZero(row.AccountID)
		l.TemplateID = logValueOrZero(row.TemplateID)
		l.UserID = logValueOrZero(row.UserID)
		l.KeyID = logValueOrZero(row.KeyID)
		l.BillingTier = logValueOrZero(row.BillingTier)
		out = append(out, l)
	}
	return out, nil
}

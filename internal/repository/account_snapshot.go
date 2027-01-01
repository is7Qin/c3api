// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/template"
)

// snapshotParents 只在快照事务内扫描。复用字段地址，不保留 ent 实体列表；
// 每行从零值开始，JSON 也不得复用上行的数组。
func (r *GroupRepo) snapshotParents(ctx context.Context, groupID *int64) ([]*domain.Account, error) {
	b := entsql.Dialect(r.driver.Dialect())
	t := b.Table(account.Table)
	s := b.Select(t.Columns(account.Columns...)...).From(t)
	account.DeletedAtIsNil()(s)
	if groupID != nil {
		account.HasGroupsWith(group.IDEQ(*groupID))(s)
	}
	query, args := s.Query()
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	var a ent.Account
	var tail []byte
	// 每个结果集复用五个 Scanner 目标，避免 pgx 逐行反射检查 time.Time 的方法集。
	var lastUsedAt, failedAt, updatedAt, deletedAt, createdAt sql.NullTime
	// 位置与 account.Columns 同步，TestReentryScanOwnershipPG 冻结列序、类型和可空性。
	dest := []any{
		&a.ID, &a.Name, &a.TemplateID, &a.BaseURL, &a.UpstreamKey, &a.MaxConcurrency,
		&a.LastError, &lastUsedAt, &failedAt, &a.FailureSource, &a.FailureEpoch, &a.Enabled,
		&a.LifecycleRevision, &a.IdentityRevision, &a.UpstreamCostMultiplierBp, &a.CacheDomain,
		&a.SupplierUserID, &a.ProxyID, &updatedAt, &deletedAt, &createdAt,
		&tail, &a.BpsAuthEpoch, &a.QuotaUnblockedAtDelete,
	}
	out := []*domain.Account{}
	for rows.Next() {
		a = ent.Account{}
		tail = nil
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if !updatedAt.Valid || !createdAt.Valid {
			return nil, errors.New("missing required account timestamp")
		}
		a.UpdatedAt, a.CreatedAt = updatedAt.Time, createdAt.Time
		// 下次 Scan 会覆盖暂存，可空时间只交付本行的独立副本。
		if lastUsedAt.Valid {
			a.LastUsedAt = new(lastUsedAt.Time)
		}
		if failedAt.Valid {
			a.FailedAt = new(failedAt.Time)
		}
		if deletedAt.Valid {
			a.DeletedAt = new(deletedAt.Time)
		}
		if len(tail) > 0 {
			if err := json.Unmarshal(tail, &a.AdditionalProxyIds); err != nil {
				return nil, fmt.Errorf("unmarshal field additional_proxy_ids: %w", err)
			}
		}
		out = append(out, toDomainAccount(&a))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// 与 AccountQuery.loadTemplate 一样，按父行首次出现顺序去重，不滤软删模板。
func (r *GroupRepo) snapshotTemplates(ctx context.Context, accs []*domain.Account) (map[int64]*ent.Template, error) {
	if len(accs) == 0 {
		return nil, nil
	}
	byID := make(map[int64]*ent.Template)
	var ids []int64
	for _, a := range accs {
		if _, seen := byID[a.TemplateID]; !seen {
			byID[a.TemplateID] = nil
			ids = append(ids, a.TemplateID)
		}
	}
	templates, err := r.client.Template.Query().Where(template.IDIn(ids...)).WithExt().All(ctx)
	if err != nil {
		return nil, err
	}
	for _, tpl := range templates {
		if _, ok := byID[tpl.ID]; !ok {
			return nil, fmt.Errorf(`unexpected foreign-key "template_id" returned %v`, tpl.ID)
		}
		byID[tpl.ID] = tpl
	}
	return byID, nil
}

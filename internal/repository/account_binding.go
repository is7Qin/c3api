// SPDX-License-Identifier: AGPL-3.0-or-later

package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
)

// BindingVersion and AccountBinding are command preconditions, not credentials.
type BindingVersion struct {
	BindingID, AccountID, SupplierUserID, LifecycleRevision int64
}

type AccountBinding struct {
	BindingVersion
	CredentialType                          credential.Type
	Name                                    string
	DeletedAt                               *time.Time
	Enabled, Failed, QuotaUnblockedAtDelete bool
	FailureSource                           string
}

// Observe the binding and its parent in one scoped statement, including tombstones.
func (r *AccountExtRepo) FindAccountExtByCodexKey(ctx context.Context, email, accountID string, typ credential.Type) (*AccountBinding, error) {
	group := typ.IdentityGroup()
	types := make([]string, len(group))
	for i, t := range group {
		types[i] = string(t)
	}
	query := `SELECT e.id, a.id, COALESCE(a.supplier_user_id,0), a.lifecycle_revision,
		e.credential_type, a.name, a.deleted_at, a.enabled, a.failed_at IS NOT NULL,
		COALESCE(a.failure_source,''), a.quota_unblocked_at_delete
		FROM account_exts e JOIN accounts a ON a.id=e.account_id
		WHERE e.codex_email=$1 AND e.codex_account_id=$2 AND e.credential_type=ANY($3::text[])`
	args := []any{email, accountID, types}
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		query += ` AND a.supplier_user_id = $4`
		args = append(args, scope.OwnerUID)
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	var b AccountBinding
	if err := rows.Scan(&b.BindingID, &b.AccountID, &b.SupplierUserID, &b.LifecycleRevision,
		&b.CredentialType, &b.Name, &b.DeletedAt, &b.Enabled, &b.Failed,
		&b.FailureSource, &b.QuotaUnblockedAtDelete); err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, ErrConflict
	}
	return &b, rows.Err()
}

// Owner locks precede account locks even when the owner came from the binding
// rather than the request. Only a rejected ownership check is a lost precondition.
func (r *Repository) lockBindingOwner(ctx context.Context, uid int64) error {
	err := lockCreationOwner(ctx, r.driver, uid)
	if errors.Is(err, ErrInvalidInput) {
		return ErrStaleRevision
	}
	return err
}

// Disabling a user can change enabled without moving C.
func (r *Repository) lockBindingAccount(ctx context.Context, v BindingVersion, deleted *AccountBinding) (int64, error) {
	q := r.Client.Account.Query().Where(account.ID(v.AccountID), account.LifecycleRevision(v.LifecycleRevision)).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...)
	if v.SupplierUserID == 0 {
		q.Where(account.SupplierUserIDIsNil())
	} else {
		q.Where(account.SupplierUserIDEQ(v.SupplierUserID))
	}
	if deleted == nil {
		q.Where(account.DeletedAtIsNil())
	} else {
		q.Where(account.DeletedAtNotNil())
	}
	row, err := q.Where(func(s *entsql.Selector) { s.ForUpdate() }).Select(
		account.FieldTemplateID, account.FieldDeletedAt, account.FieldEnabled,
		account.FieldFailedAt, account.FieldFailureSource, account.FieldQuotaUnblockedAtDelete,
	).Only(ctx)
	if ent.IsNotFound(err) {
		return 0, ErrStaleRevision
	}
	if err != nil {
		return 0, err
	}
	if row.TemplateID <= 0 {
		return 0, ErrStaleRevision
	}
	if deleted != nil && (!sameTimePtr(deleted.DeletedAt, row.DeletedAt) || row.Enabled != deleted.Enabled ||
		(row.FailedAt != nil) != deleted.Failed || derefString(row.FailureSource) != deleted.FailureSource ||
		row.QuotaUnblockedAtDelete != deleted.QuotaUnblockedAtDelete) {
		return 0, ErrStaleRevision
	}
	return row.TemplateID, nil
}

// Source can be retired, but its credential face must still match. A target
// is required only for creation; even a same-face type change invalidates it.
func (r *Repository) lockBindingTemplates(ctx context.Context, source, target int64, typ credential.Type) (*domain.Template, error) {
	ids := []int64{}
	if source != 0 {
		ids = append(ids, source)
	}
	if target != 0 {
		ids = append(ids, target)
	}
	if err := lockTemplateWrites(ctx, r.driver, ids); err != nil {
		return nil, err
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, `SELECT id,credential_type,deleted_at IS NULL FROM templates WHERE id=ANY($1::bigint[]) ORDER BY id FOR SHARE`, []any{ids}, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	var tpl *domain.Template
	foundSource := source == 0
	for rows.Next() {
		var t domain.Template
		var live bool
		if err := rows.Scan(&t.ID, &t.CredentialType, &live); err != nil {
			return nil, err
		}
		if t.ID == source {
			foundSource = t.CredentialType.ValidAccountExt() && assertExtCredentialType(t.CredentialType, typ) == nil
		}
		if t.ID == target && live && t.CredentialType == typ {
			tpl = &t
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !foundSource || (target != 0 && tpl == nil) {
		return nil, ErrStaleRevision
	}
	return tpl, nil
}

func (r *Repository) lockBindingGroup(ctx context.Context, id int64) error {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, `SELECT id FROM groups WHERE id=$1 AND deleted_at IS NULL FOR SHARE`, []any{id}, rows); err != nil {
		return err
	}
	found := rows.Next()
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found {
		return ErrStaleRevision
	}
	return nil
}

// CreateBoundAccount never accepts a target account ID. The new parent and
// its binding, membership and retirement of the old parent commit together.
func (r *Repository) CreateBoundAccount(ctx context.Context, initial *domain.Account, material *domain.AccountExt, groupID *int64, previous *AccountBinding) (*domain.Account, error) {
	if _, ok := r.driver.(*txDriver); !ok || initial == nil || initial.ID != 0 || initial.TemplateID <= 0 ||
		!validBindingMaterial(material) || material.AccountID != 0 {
		return nil, ErrInvalidInput
	}
	// Bound creation supplies configuration, never history or a second credential.
	if initial.UpstreamKey != "" || initial.FailureSource != nil || initial.LifecycleRevision != 0 ||
		initial.IdentityRevision != 0 || initial.FailureEpoch != 0 {
		return nil, ErrInvalidInput
	}
	if previous != nil && (previous.DeletedAt == nil || previous.SupplierUserID != initial.SupplierUserID || previous.CredentialType != material.CredentialType) {
		return nil, ErrStaleRevision
	}
	if err := r.lockBindingOwner(ctx, initial.SupplierUserID); err != nil {
		return nil, err
	}
	var source int64
	if previous != nil {
		id, err := r.lockBindingAccount(ctx, previous.BindingVersion, previous)
		if err != nil {
			return nil, err
		}
		source = id
	}
	tpl, err := r.lockBindingTemplates(ctx, source, initial.TemplateID, material.CredentialType)
	if err != nil {
		return nil, err
	}
	created, err := r.Accounts.createAccountLocked(ctx, initial, tpl)
	if err != nil {
		var rejected lockedProxyRejection
		if errors.As(err, &rejected) {
			return nil, ErrStaleRevision
		}
		return nil, err
	}
	next := *material
	next.AccountID = created.ID
	if previous == nil {
		identity, err := mergeIdentityForWrite(nil, &next)
		if err != nil {
			return nil, err
		}
		if err := newAccountExtCreate(r.Client, &next, identity).Exec(ctx); err != nil {
			return nil, err
		}
	} else if _, err := writeBindingMaterial(ctx, r.Client, &next, previous.BindingVersion); err != nil {
		return nil, err
	}
	if groupID != nil {
		gid := *groupID
		if err := r.lockBindingGroup(ctx, gid); err != nil {
			return nil, err
		}
		// This transaction created the parent. Insert its first edge without rewriting it.
		var result sql.Result
		if err := r.driver.Exec(ctx, `INSERT INTO account_groups (account_id,group_id) VALUES ($1,$2)`, []any{created.ID, gid}, &result); err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return nil, errors.New("initial account membership write failed")
		}
	}
	if previous != nil {
		if err := r.retireAccountLinks(ctx, []int64{previous.AccountID}, nil, &previous.BindingVersion); err != nil {
			return nil, err
		}
	}
	return created, nil
}

// AdminReimportAccountExtCAS requires the same live account seen at lookup.
func (r *Repository) AdminReimportAccountExtCAS(ctx context.Context, material *domain.AccountExt, expected BindingVersion) error {
	if _, ok := r.driver.(*txDriver); !ok || !validBindingMaterial(material) || material.AccountID != expected.AccountID {
		return ErrInvalidInput
	}
	if err := r.lockBindingOwner(ctx, expected.SupplierUserID); err != nil {
		return err
	}
	source, err := r.lockBindingAccount(ctx, expected, nil)
	if err != nil {
		return err
	}
	if _, err := r.lockBindingTemplates(ctx, source, 0, material.CredentialType); err != nil {
		return err
	}
	changed, err := writeBindingMaterial(ctx, r.Client, material, expected)
	if err != nil {
		return err
	}
	n, err := bumpAccountGeneration(ctx, r.Client.Account.Update().Where(account.DeletedAtIsNil()), expected.AccountID, expected.LifecycleRevision, changed)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrStaleRevision
	}
	return nil
}

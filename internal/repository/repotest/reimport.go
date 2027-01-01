// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package repotest shares in-memory store fixtures between service and handler tests.
package repotest

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

// The fixture cannot import its parent package. Its callers only convert the
// version and wire the projected fields to the repository command type.
type BindingVersion struct {
	BindingID, AccountID, SupplierUserID, LifecycleRevision int64
}

type Binding struct {
	BindingVersion
	CredentialType  credential.Type
	Name            string
	DeletedAt       *time.Time
	Enabled, Failed bool
	FailureSource   string
}

func FindBinding(ctx context.Context, accs map[int64]*domain.Account, exts map[int64]*domain.AccountExt, email, subject string, typ credential.Type) (Binding, error) {
	for id, e := range exts {
		a := accs[id]
		if a == nil || !domain.AccountScopeFrom(ctx).MatchesOwner(a.SupplierUserID) || !slices.Contains(typ.IdentityGroup(), e.CredentialType) || e.CodexEmail == nil || *e.CodexEmail != email || e.CodexAccountID == nil || *e.CodexAccountID != subject {
			continue
		}
		b := Binding{BindingVersion: BindingVersion{e.BindingID, id, a.SupplierUserID, a.LifecycleRevision},
			CredentialType: e.CredentialType, Name: a.Name, Enabled: a.Enabled, Failed: a.FailedAt != nil}
		if b.BindingID == 0 {
			b.BindingID = id
		}
		if a.DeletedAt != nil {
			b.DeletedAt = new(*a.DeletedAt)
		}
		if a.FailureSource != nil {
			b.FailureSource = *a.FailureSource
		}
		return b, nil
	}
	return Binding{}, storeerr.ErrNotFound
}

// ReimportAccountExtCAS updates the transaction's private copies only.
func ReimportAccountExtCAS(ctx context.Context, accs map[int64]*domain.Account, exts map[int64]*domain.AccountExt, e *domain.AccountExt, v BindingVersion) error {
	if e.AccountID != v.AccountID {
		return storeerr.ErrStaleRevision
	}
	b, err := FindBinding(ctx, accs, exts, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
	if err != nil || b.BindingVersion != v || b.CredentialType != e.CredentialType || b.DeletedAt != nil {
		return storeerr.ErrStaleRevision
	}
	acc, old := accs[e.AccountID], exts[e.AccountID]
	next := *old
	if e.CredentialType.UsesOAuthColumns() {
		next.CodexOAuthToken, next.CodexOAuthRefreshToken = e.CodexOAuthToken, e.CodexOAuthRefreshToken
		if a, b := old.CodexOAuthExpiresAt, e.CodexOAuthExpiresAt; a == nil || b == nil || a.UnixMicro() != b.UnixMicro() {
			next.CodexOAuthExpiresAt = b
		}
		if e.CredentialType == credential.TypeBPS && e.BPSProfile != nil && !domain.IdentityJSONEqual(old.BPSProfile, e.BPSProfile) {
			next.BPSProfile = e.BPSProfile
		}
		if e.CredentialType == credential.TypeSIWC && e.SIWCProfile != nil && !domain.IdentityJSONEqual(old.SIWCProfile, e.SIWCProfile) {
			next.SIWCProfile = e.SIWCProfile
		}
	} else {
		next.CodexPATKey = e.CodexPATKey
	}
	if !reflect.DeepEqual(old, &next) {
		acc.IdentityRevision++
	}
	// 判 K 后再模拟 pgx 落库精度，避免旧夹具同一微秒内的纳秒尾数导致误换代。
	if at := next.CodexOAuthExpiresAt; at != nil && e.CredentialType.UsesOAuthColumns() {
		next.CodexOAuthExpiresAt = new(at.Truncate(time.Microsecond))
	}
	exts[e.AccountID] = &next
	acc.LifecycleRevision++
	return nil
}

// BindingTx borrows only the current transaction's private maps and write methods.
type BindingTx struct {
	Accounts                map[int64]*domain.Account
	Exts                    map[int64]*domain.AccountExt
	Membership              map[int64][]int64
	Groups                  map[int64]*domain.Group
	CreateAccount           func(context.Context, *domain.Account) (*domain.Account, error)
	SetAccountGroups        func(context.Context, int64, []int64) error
	InvalidInput, UpsertErr error
}

// Project both observations through the same adapter. The unique key, unlike
// the caller's scoped lookup, covers all owners.
func CreateBoundAccount[B any](ctx context.Context, tx BindingTx, a *domain.Account, material *domain.AccountExt, gid *int64, previous *B, project func(Binding) *B) (*domain.Account, error) {
	e := *material
	if a.ID != 0 || e.AccountID != 0 || !domain.AccountScopeFrom(ctx).MatchesOwner(a.SupplierUserID) {
		return nil, tx.InvalidInput
	}
	current, err := FindBinding(context.Background(), tx.Accounts, tx.Exts, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
	if previous == nil {
		if err == nil {
			return nil, storeerr.ErrConflict
		}
	} else {
		if err != nil || !reflect.DeepEqual(project(current), previous) || current.DeletedAt == nil || a.SupplierUserID != current.SupplierUserID || e.CredentialType != current.CredentialType {
			return nil, storeerr.ErrStaleRevision
		}
		id := current.AccountID
		e.CodexIdentity = tx.Exts[id].CodexIdentity
		e.BindingID = current.BindingID
		old := tx.Accounts[id]
		old.LifecycleRevision++
		old.IdentityRevision++
		old.BPSAuthEpoch = 0
		old.ProxyID, old.AdditionalProxyIDs = nil, nil
		delete(tx.Membership, id)
		delete(tx.Exts, id)
	}
	fresh := *a
	fresh.LifecycleRevision, fresh.IdentityRevision, fresh.FailureEpoch = 1, 1, 1
	created, err := tx.CreateAccount(ctx, &fresh)
	if err != nil {
		return nil, err
	}
	if tx.UpsertErr != nil {
		return nil, tx.UpsertErr
	}
	e.AccountID = created.ID
	if e.BindingID == 0 {
		e.BindingID = created.ID
	}
	tx.Exts[e.AccountID] = &e
	if gid != nil {
		if g := tx.Groups[*gid]; g == nil || g.DeletedAt != nil {
			return nil, storeerr.ErrStaleRevision
		}
		if err := tx.SetAccountGroups(ctx, created.ID, []int64{*gid}); err != nil {
			return nil, err
		}
	}
	return created, nil
}

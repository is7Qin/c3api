// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package repotest shares in-memory store fixtures between service and handler tests.
package repotest

import (
	"context"
	"reflect"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

// ReimportAccountExtCAS mirrors the reimport write under the caller's store lock.
func ReimportAccountExtCAS(ctx context.Context, accs map[int64]*domain.Account, exts map[int64]*domain.AccountExt, e *domain.AccountExt, expectedRevision int64, deletedAt *time.Time) error {
	acc, old := accs[e.AccountID], exts[e.AccountID]
	if acc == nil || old == nil || !domain.AccountScopeFrom(ctx).MatchesOwner(acc.SupplierUserID) ||
		acc.LifecycleRevision != expectedRevision || !reflect.DeepEqual(acc.DeletedAt, deletedAt) ||
		old.CredentialType != e.CredentialType || !reflect.DeepEqual(old.CodexEmail, e.CodexEmail) || !reflect.DeepEqual(old.CodexAccountID, e.CodexAccountID) {
		return storeerr.ErrStaleRevision
	}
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
	acc.DeletedAt = nil
	acc.LifecycleRevision++
	return nil
}

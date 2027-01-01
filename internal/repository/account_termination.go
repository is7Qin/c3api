// SPDX-License-Identifier: AGPL-3.0-or-later

package repository

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
)

// AccountTermination is a scoped observation, not a transferable authorization.
// Keep the prerequisites even when we cannot produce a quota key. No credentials
// leave the reader. Only local variables handle PAT digests and SIWC decoding.
type AccountTermination struct {
	BindingVersion
	TemplateID      int64
	CredentialType  credential.Type
	Enabled, Failed bool
	FailureSource   string
	QuotaKey        domain.DeletionQuotaKey

	scope                                              domain.AccountScope
	identityRevision, failureEpoch                     int64
	templateType                                       credential.Type
	baseURL, templateURL, email, subject, installation string
	stripImageTools                                    bool
}

// ReadAccountTerminations takes one statement snapshot, including legacy rows
// with missing extensions or retired templates. Keep exactly the same projection
// for the fresh read after acquiring all the locks.
func (r *Repository) ReadAccountTerminations(ctx context.Context, ids []int64) ([]AccountTermination, error) {
	if len(ids) == 0 || len(ids) > 100 || len(sortedUniqueIDs(ids)) != len(ids) {
		return nil, ErrInvalidInput
	}
	// Limit material, not rows: even ineligible accounts need their scoped
	// observations rechecked. Only a PAT template hashes the PAT itself; an
	// OAuth template with a same-face PAT binding only needs its presence.
	var siwcTemplates []string
	for _, typ := range credential.KnownTypes() {
		if typ.SameUpstreamFace(credential.TypeSIWC) {
			siwcTemplates = append(siwcTemplates, string(typ))
		}
	}
	query := `SELECT a.id, COALESCE(a.supplier_user_id,0), a.lifecycle_revision, a.identity_revision, a.failure_epoch,
		a.enabled, f.failed, COALESCE(a.failure_source,''), a.template_id, COALESCE(a.base_url,''),
		COALESCE(t.credential_type,''), COALESCE(t.base_url,''), COALESCE(te.strip_image_tools,false),
		COALESCE(e.id,0), COALESCE(e.credential_type,''), COALESCE(e.codex_email,''), COALESCE(e.codex_account_id,''),
		f.installation, f.oauth, COALESCE(e.codex_pat_key,'')<>'',
		CASE WHEN m.needed AND e.credential_type=$3 AND t.credential_type=ANY($5::text[]) AND f.oauth
			AND jsonb_typeof(e.codex_identity->'siwc')='object' AND e.codex_identity->'siwc'<>'{}'::jsonb
			THEN e.codex_identity->'siwc' END,
		CASE WHEN m.needed AND e.credential_type=$2 AND t.credential_type=$2 THEN NULLIF(e.codex_pat_key,'') END
		FROM accounts a LEFT JOIN templates t ON t.id=a.template_id
		LEFT JOIN template_exts te ON te.template_id=t.id LEFT JOIN account_exts e ON e.account_id=a.id
		CROSS JOIN LATERAL (SELECT a.failed_at IS NOT NULL AS failed,
			CASE WHEN jsonb_typeof(e.codex_identity->'installation_id')='string' THEN e.codex_identity->>'installation_id' ELSE '' END AS installation,
			COALESCE(e.codex_oauth_token,'')<>'' AND COALESCE(e.codex_oauth_refresh_token,'')<>'' AS oauth) f
		CROSS JOIN LATERAL (SELECT a.enabled AND (NOT f.failed OR a.failure_source=$4)
			AND e.id>0 AND a.identity_revision>0 AND a.failure_epoch>0
			AND e.codex_email<>'' AND e.codex_account_id<>'' AND f.installation<>'' AS needed) m
		WHERE a.deleted_at IS NULL AND a.id=ANY($1::bigint[])`
	args := []any{ids, string(credential.TypeCodexPAT), string(credential.TypeSIWC), domain.FailureSourceRule, siwcTemplates}
	scope := domain.AccountScopeFrom(ctx)
	if scope.Set {
		query += ` AND a.supplier_user_id = $6`
		args = append(args, scope.OwnerUID)
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query+` ORDER BY a.id`, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AccountTermination, 0, len(ids))
	for rows.Next() {
		a := AccountTermination{scope: scope}
		var oauth, hasPAT bool
		var siwc []byte
		var pat *string
		if err := rows.Scan(&a.AccountID, &a.SupplierUserID, &a.LifecycleRevision, &a.identityRevision, &a.failureEpoch,
			&a.Enabled, &a.Failed, &a.FailureSource, &a.TemplateID, &a.baseURL,
			&a.templateType, &a.templateURL, &a.stripImageTools, &a.BindingID, &a.CredentialType,
			&a.email, &a.subject, &a.installation, &oauth, &hasPAT, &siwc, &pat); err != nil {
			return nil, err
		}
		a.QuotaKey = a.deletionQuotaKey(pat, hasPAT, oauth, siwc)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) != len(ids) {
		found := make([]int64, len(out))
		for i := range out {
			found[i] = out[i].AccountID
		}
		return nil, diffMissing(found, ids)
	}
	return out, nil
}

func (a AccountTermination) deletionQuotaKey(pat *string, hasPAT, oauth bool, siwc []byte) domain.DeletionQuotaKey {
	if a.BindingID <= 0 || a.identityRevision <= 0 || a.failureEpoch <= 0 ||
		!domain.CanAutoEnable(a.Enabled, a.Failed, a.FailureSource) ||
		credential.ChannelOf(a.CredentialType) != credential.ChannelCodex || !a.templateType.SameUpstreamFace(a.CredentialType) ||
		a.email == "" || a.subject == "" || a.installation == "" ||
		(a.CredentialType.UsesOAuthColumns() && !oauth) || (a.CredentialType == credential.TypeCodexPAT && !hasPAT) {
		return domain.DeletionQuotaKey{}
	}
	ext := &domain.AccountExt{CredentialType: a.CredentialType, CodexEmail: &a.email, CodexAccountID: &a.subject,
		CodexPATKey: pat, CodexIdentity: &domain.CodexIdentity{InstallationID: a.installation}, SIWCProfile: siwc}
	if a.CredentialType == credential.TypeSIWC {
		// A decodable profile alone is not evidence: login writes the same
		// subject and email into both the profile and the binding.
		login := domain.CredentialFromExt(ext).SIWC
		if login == nil || login.Subject != a.subject || login.Email != a.email {
			return domain.DeletionQuotaKey{}
		}
	}
	fp, err := domain.AccountCandidateFingerprint(&domain.Account{
		ID: a.AccountID, TemplateID: a.TemplateID, BaseURL: &a.baseURL, Ext: ext,
		Template: &domain.Template{ID: a.TemplateID, BaseURL: a.templateURL, CredentialType: a.templateType, StripImageTools: a.stripImageTools},
	})
	if err != nil {
		return domain.DeletionQuotaKey{}
	}
	return domain.DeletionQuotaKey{AccountID: a.AccountID, IdentityRevision: a.identityRevision, FailureEpoch: a.failureEpoch, Fingerprint: domain.CandidateFPHex(fp)}
}

// TerminateAccounts never refreshes the caller's observations on conflict.
// Parent locks also serialize membership-only changes and inserts of missing
// extensions. A later statement observes changes committed while we waited.
func (r *Repository) TerminateAccounts(ctx context.Context, rows []AccountTermination, unblocked map[domain.DeletionQuotaKey]bool) error {
	if _, ok := r.driver.(*txDriver); !ok || len(rows) == 0 || len(rows) > 100 {
		return ErrInvalidInput
	}
	ids := make([]int64, len(rows))
	for i, a := range rows {
		if i > 0 && a.AccountID <= ids[i-1] {
			return ErrInvalidInput
		}
		ids[i] = a.AccountID
	}
	parents, err := r.Client.Account.Query().Where(account.IDIn(ids...), account.DeletedAtIsNil()).
		Where(accountOwnerPred(domain.AccountScopeFrom(ctx))...).Where(func(s *entsql.Selector) { s.ForUpdate() }).
		Order(ent.Asc(account.FieldID)).Select(account.FieldID, account.FieldTemplateID).All(ctx)
	if err != nil {
		return err
	}
	if len(parents) != len(ids) {
		return ErrStaleRevision
	}
	templates := make([]int64, len(parents))
	for i, parent := range parents {
		templates[i] = parent.TemplateID
	}
	if err := lockTemplateWrites(ctx, r.driver, templates); err != nil {
		return err
	}
	// Template ext writes lock their parent FOR UPDATE. A retired template is
	// not a reason to block deletion; its fingerprint inputs still matter.
	var result sql.Result
	if err := r.driver.Exec(ctx, `SELECT id FROM templates WHERE id=ANY($1::bigint[]) ORDER BY id FOR SHARE`, []any{templates}, &result); err != nil {
		return err
	}
	if err := r.driver.Exec(ctx, `SELECT id FROM account_exts WHERE account_id=ANY($1::bigint[]) ORDER BY id FOR UPDATE`, []any{ids}, &result); err != nil {
		return err
	}
	locked, err := r.ReadAccountTerminations(ctx, ids)
	if errors.Is(err, ErrNotFound) {
		return ErrStaleRevision
	}
	if err != nil {
		return err
	}
	if !slices.Equal(rows, locked) {
		return ErrStaleRevision
	}
	approved := make([]int64, 0, len(locked))
	for _, a := range locked {
		if a.QuotaKey.Fingerprint != "" && unblocked[a.QuotaKey] {
			approved = append(approved, a.AccountID)
		}
	}
	return r.retireAccountLinks(ctx, ids, approved, nil)
}

// Both paths hold the exact parent set. A transfer always revokes the old
// credentials, once even if legacy egress is also released. Deletion changes
// K only for a real detach, retaining the BPS authorization epoch in that case.
func (r *Repository) retireAccountLinks(ctx context.Context, ids, approved []int64, transfer *BindingVersion) error {
	query := `WITH retired AS (UPDATE accounts SET updated_at=now(), lifecycle_revision=lifecycle_revision+1,
		proxy_id=NULL, additional_proxy_ids='[]', `
	args := []any{ids}
	if transfer != nil {
		query += `identity_revision=identity_revision+1, bps_auth_epoch=NULL
			WHERE id=ANY($1::bigint[]) AND deleted_at IS NOT NULL AND lifecycle_revision=$2`
		args = append(args, transfer.LifecycleRevision)
	} else {
		query += `deleted_at=now(), quota_unblocked_at_delete=id=ANY($2::bigint[]),
			identity_revision=identity_revision+CASE WHEN proxy_id IS NOT NULL OR additional_proxy_ids<>'[]' THEN 1 ELSE 0 END,
			bps_auth_epoch=CASE WHEN proxy_id IS NULL AND additional_proxy_ids='[]' THEN bps_auth_epoch
				WHEN template_id IN (SELECT id FROM templates WHERE credential_type=$3) THEN COALESCE(bps_auth_epoch,identity_revision) END
			WHERE id=ANY($1::bigint[]) AND deleted_at IS NULL`
		args = append(args, approved, string(credential.TypeBPS))
	}
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		if transfer != nil {
			query += ` AND supplier_user_id = $3`
		} else {
			query += ` AND supplier_user_id = $4`
		}
		args = append(args, scope.OwnerUID)
	}
	query += ` RETURNING id), detached AS (DELETE FROM account_groups g USING retired r WHERE g.account_id=r.id)
		SELECT count(*) FROM retired`
	var count int
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return err
	}
	defer rows.Close()
	if err := entsql.ScanOne(rows, &count); err != nil {
		return err
	}
	if count != len(ids) {
		return ErrStaleRevision
	}
	return advanceAccountSet(ctx, r.driver)
}

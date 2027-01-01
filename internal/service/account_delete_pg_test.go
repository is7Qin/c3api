// SPDX-License-Identifier: AGPL-3.0-or-later

package service

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"

	"entgo.io/ent/dialect"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// Commit an independent edit after the scoped read, before opening the real
// write transaction. C alone cannot catch e.g. a supplier disable or strip bit.
type afterDeleteRead struct {
	Store
	write func()
}

func (s afterDeleteRead) ReadAccountTerminations(ctx context.Context, ids []int64) ([]repository.AccountTermination, error) {
	rows, err := s.Store.ReadAccountTerminations(ctx, ids)
	if err == nil {
		s.write()
	}
	return rows, err
}

func TestReentryDeleteRaceFencePG(t *testing.T) {
	for _, edit := range []string{"K", "E", "owner", "enabled", "failure", "strip", "type", "url", "binding", "email", "subject", "installation", "pat"} {
		t.Run(edit, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, r := codexImportOnPool(t, pool)
			owner := seedSupplierUserSvc(t, r, "owner@example.invalid").ID
			_, tpl, gid := seedCodexImportTemplates(t, r)
			own := supplierScopeCtx(owner)
			x := domain.CodexPATImportItem{CodexEmail: "x@example.invalid", CodexAccountID: "x", CodexPATKey: "initial"}
			y := x
			y.CodexAccountID = "y"
			res, err := seed.ImportCodexPATAccounts(own, []domain.CodexPATImportItem{x, y}, &tpl, &gid, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 2, res.Imported)
			var first, last int64
			require.NoError(t, pool.QueryRow(ctx, `SELECT min(id),max(id) FROM accounts`).Scan(&first, &last))
			store := afterDeleteRead{r, func() {
				// Isolate one input at a time, without an incidental C increment.
				sql := map[string]string{
					"K":            `UPDATE accounts SET identity_revision=identity_revision+1 WHERE id=$1`,
					"E":            `UPDATE accounts SET failure_epoch=failure_epoch+1 WHERE id=$1`,
					"owner":        `UPDATE accounts SET supplier_user_id=NULL WHERE id=$1`,
					"enabled":      `UPDATE accounts SET enabled=false WHERE id=$1`,
					"failure":      `UPDATE accounts SET failed_at='2026-08-18T12:00:00Z',failure_source='rule' WHERE id=$1`,
					"strip":        `INSERT INTO template_exts(template_id,credential_type,strip_image_tools) SELECT template_id,'codex-pat',true FROM accounts WHERE id=$1`,
					"type":         `UPDATE templates SET credential_type='codex-oauth' WHERE id=(SELECT template_id FROM accounts WHERE id=$1)`,
					"url":          `UPDATE templates SET base_url='https://changed.invalid/path' WHERE id=(SELECT template_id FROM accounts WHERE id=$1)`,
					"binding":      `UPDATE account_exts SET id=id+50 WHERE account_id=$1`,
					"email":        `UPDATE account_exts SET codex_email='changed@example.invalid' WHERE account_id=$1`,
					"subject":      `UPDATE account_exts SET codex_account_id='changed' WHERE account_id=$1`,
					"installation": `UPDATE account_exts SET codex_identity='{"installation_id":"changed"}' WHERE account_id=$1`,
					"pat":          `UPDATE account_exts SET codex_pat_key='changed' WHERE account_id=$1`,
				}[edit]
				tag, err := pool.Exec(ctx, sql, last)
				require.NoError(t, err)
				require.Equal(t, int64(1), tag.RowsAffected())
			}}
			pub, inv := &notifyRecorder{}, &invRecorder{}
			svc := New(Deps{Store: store, Invalidate: inv, Publisher: pub, EmailCodeStore: testEmailCodes})
			err = svc.DeleteAccountsBatch(own, []int64{last, first})
			require.ErrorIs(t, err, ErrConflict)
			require.Empty(t, pub.changes)
			require.Zero(t, inv.total())
			require.Zero(t, readWatermark(t, pool))
			var intact int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM accounts a JOIN account_groups ag ON ag.account_id=a.id WHERE a.deleted_at IS NULL AND NOT a.quota_unblocked_at_delete`).Scan(&intact))
			require.Equal(t, 2, intact)
		})
	}
}

type deletionProof struct {
	calls    int
	keys     []domain.DeletionQuotaKey
	approved map[domain.DeletionQuotaKey]bool
}

func (p *deletionProof) UnblockedAtDeletion(_ context.Context, keys []domain.DeletionQuotaKey) map[domain.DeletionQuotaKey]bool {
	p.calls++
	p.keys = keys
	return p.approved
}

func TestReentryAutoEnableLoginsPG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	seed, r := codexImportOnPool(t, pool)
	static := seedTemplate(t, seed, "static").ID
	oauth := reentryTemplate(t, r, credential.TypeCodexOAuth, "oauth")
	bps := reentryTemplate(t, r, credential.TypeBPS, "bps")
	siwc := reentryTemplate(t, r, credential.TypeSIWC, "siwc")
	proof := &deletionProof{}
	dev, platform := &fakeBPSLoginProvider{}, &fakeSIWCProvider{}
	svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, CodexLogin: dev, BPSLogin: dev, SIWCLogin: platform, DeletionQuota: proof})
	login := func(tpl int64, subject string) int64 {
		t.Helper()
		const email = "login@example.invalid"
		if tpl == siwc {
			cred := siwcCred(email, subject, "client")
			platform.status, platform.cred = domain.SIWCLoginAuthorized, &cred
			out, err := svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "s", Verifier: "v"}, "http://127.0.0.1/", tpl, nil, nil)
			require.NoError(t, err)
			require.True(t, out.Imported)
			return out.AccountID
		}
		provider := domain.DeviceLoginCodex
		if tpl == bps {
			provider = domain.DeviceLoginBPS
		}
		dev.status = domain.CodexLoginAuthorized
		dev.tokens = &domain.CodexLoginTokens{Email: email, AccountID: subject, AccessToken: "fixture", RefreshToken: "fixture"}
		out, err := svc.CompleteDeviceLogin(ctx, provider, "id", "code", tpl, nil, nil)
		require.NoError(t, err)
		require.True(t, out.Imported)
		return out.AccountID
	}
	providers := func() int {
		return dev.pollHits + dev.startHits + dev.profileHits + platform.completeHits + platform.startHits + platform.authorizeHits
	}
	for _, kind := range []string{"static", "bps", "disabled"} {
		t.Run(kind, func(t *testing.T) {
			ids := make([]int64, 100)
			for i := range ids {
				name := fmt.Sprintf("%s%d", kind, i)
				switch kind {
				case "static":
					ids[i] = seedAccount(t, seed, static, name).ID
				case "bps":
					ids[i] = login(bps, name)
				case "disabled":
					ids[i] = login(oauth, name)
				}
			}
			if kind == "disabled" {
				_, err := pool.Exec(ctx, `UPDATE accounts SET enabled=false WHERE id=ANY($1)`, ids)
				require.NoError(t, err)
			}
			before := providers()
			require.NoError(t, svc.DeleteAccountsBatch(ctx, ids))
			require.Equal(t, before, providers())
			require.Zero(t, proof.calls)
			var n int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM accounts WHERE id=ANY($1) AND deleted_at IS NOT NULL AND NOT quota_unblocked_at_delete`, ids).Scan(&n))
			require.Equal(t, 100, n)
			if kind == "bps" {
				require.True(t, r.Client.Account.GetX(ctx, login(bps, "bps0")).Enabled)
			}
		})
	}
	t.Run("mixed_exact_keys", func(t *testing.T) {
		ids := []int64{login(siwc, "allow"), login(oauth, "missing"), login(bps, "skip"), seedAccount(t, seed, static, "other").ID}
		rows, err := r.ReadAccountTerminations(ctx, ids)
		require.NoError(t, err)
		allow, missing := rows[0].QuotaKey, rows[1].QuotaKey
		require.Equal(t, ids[0], allow.AccountID)
		require.Equal(t, ids[1], missing.AccountID)
		stale := missing
		stale.FailureEpoch++
		proof.approved = map[domain.DeletionQuotaKey]bool{allow: true, stale: true}
		before := providers()
		require.NoError(t, svc.DeleteAccountsBatch(ctx, ids))
		require.Equal(t, before, providers())
		require.Equal(t, 1, proof.calls)
		require.True(t, len(proof.keys) == 2 && proof.keys[0] == allow && proof.keys[1] == missing)
		require.True(t, r.Client.Account.GetX(ctx, login(siwc, "allow")).Enabled)
		require.False(t, r.Client.Account.GetX(ctx, login(oauth, "missing")).Enabled)
		require.Equal(t, 1, proof.calls)
	})
	for _, mode := range []string{"unwired", "no_reply", "legacy_tombstone"} {
		t.Run(mode, func(t *testing.T) {
			id := login(oauth, mode)
			switch mode {
			case "unwired":
				require.NoError(t, seed.DeleteAccount(ctx, id))
			case "no_reply":
				proof.approved = nil
				before := proof.calls
				require.NoError(t, svc.DeleteAccount(ctx, id))
				require.Equal(t, before+1, proof.calls)
			case "legacy_tombstone":
				_, err := pool.Exec(ctx, `UPDATE accounts SET deleted_at=$1 WHERE id=$2`, getFixedTime(), id)
				require.NoError(t, err)
			}
			for range 2 {
				fresh := r.Client.Account.GetX(ctx, login(oauth, mode))
				require.False(t, fresh.Enabled)
				require.Nil(t, fresh.FailedAt)
				require.NoError(t, svc.DeleteAccount(ctx, fresh.ID))
			}
		})
	}
}

func TestReentryTerminateSIWCPG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	_, r := codexImportOnPool(t, pool)
	tpl := reentryTemplate(t, r, credential.TypeSIWC, "siwc")
	cred := siwcCred("siwc@example.invalid", "subject", "client")
	dev := &fakeSIWCProvider{status: domain.SIWCLoginAuthorized, cred: &cred}
	svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, SIWCLogin: dev})
	login := func() int64 {
		t.Helper()
		out, err := svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "state", Verifier: "fixture"}, "http://127.0.0.1/", tpl, nil, nil)
		require.NoError(t, err)
		require.True(t, out.Imported)
		return out.AccountID
	}
	id := login()
	seen, err := r.ReadAccountTerminations(ctx, []int64{id})
	require.NoError(t, err)
	require.Len(t, seen, 1)
	key := seen[0].QuotaKey
	require.Equal(t, id, key.AccountID)
	require.NotEmpty(t, key.Fingerprint)
	require.NoError(t, r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		return tx.TerminateAccounts(ctx, seen, map[domain.DeletionQuotaKey]bool{key: true})
	}))
	fresh := login()
	require.NotEqual(t, id, fresh)
	require.True(t, r.Client.Account.GetX(ctx, id).QuotaUnblockedAtDelete)
	a := r.Client.Account.GetX(ctx, fresh)
	require.True(t, a.Enabled)
	require.False(t, a.QuotaUnblockedAtDelete)
	_, err = pool.Exec(ctx, `UPDATE account_exts SET codex_identity=codex_identity-'siwc' WHERE account_id=$1`, fresh)
	require.NoError(t, err)
	seen, err = r.ReadAccountTerminations(ctx, []int64{fresh})
	require.NoError(t, err)
	require.Empty(t, seen[0].QuotaKey.Fingerprint)
	require.NoError(t, svc.DeleteAccount(ctx, fresh))
	require.False(t, r.Client.Account.GetX(ctx, fresh).QuotaUnblockedAtDelete)

	// A nonempty object can still fail the credential projection. If it breaks
	// after the read, an earlier positive proof must not survive the locked read.
	cred.Subject = "malformed"
	broken := login()
	seen, err = r.ReadAccountTerminations(ctx, []int64{broken})
	require.NoError(t, err)
	require.NotEmpty(t, seen[0].QuotaKey.Fingerprint)
	_, err = pool.Exec(ctx, `UPDATE account_exts SET codex_identity=jsonb_set(codex_identity,'{siwc,client_id}','123'::jsonb) WHERE account_id=$1`, broken)
	require.NoError(t, err)
	projected, err := r.GetOwnedAccountCredential(ctx, broken)
	require.NoError(t, err)
	require.True(t, projected.SIWC == nil)
	invalid, err := r.ReadAccountTerminations(ctx, []int64{broken})
	require.NoError(t, err)
	require.True(t, invalid[0].QuotaKey == (domain.DeletionQuotaKey{}))
	err = r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		return tx.TerminateAccounts(ctx, seen, map[domain.DeletionQuotaKey]bool{seen[0].QuotaKey: true})
	})
	require.ErrorIs(t, err, repository.ErrStaleRevision)
	require.NoError(t, svc.DeleteAccount(ctx, broken))
	require.False(t, r.Client.Account.GetX(ctx, broken).QuotaUnblockedAtDelete)
}

// A decodable login profile need not belong to this binding. Replacing just
// that subtree does not change the candidate fingerprint or any revision.
func TestReentryTerminateSIWCBoundIdentityPG(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		valid         bool
	}{
		{"unknown only", `'{"future":true}'::jsonb`, false},
		{"missing subject", `(codex_identity->'siwc')-'subject'`, false},
		{"missing email", `(codex_identity->'siwc')-'email'`, false},
		{"wrong subject", `(codex_identity->'siwc') || '{"subject":"other"}'::jsonb`, false},
		{"wrong email", `(codex_identity->'siwc') || '{"email":"other@example.invalid"}'::jsonb`, false},
		{"extra field", `(codex_identity->'siwc') || '{"future":true}'::jsonb`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, r := codexImportOnPool(t, pool)
			peer := seedAccount(t, seed, seedTemplate(t, seed, "static").ID, "peer")
			g, err := r.CreateGroup(ctx, &domain.Group{Name: "members", Visibility: domain.GroupVisibilityPublic})
			require.NoError(t, err)
			require.NoError(t, r.SetAccountGroups(ctx, peer.ID, []int64{g.ID}))
			tpl := reentryTemplate(t, r, credential.TypeSIWC, "siwc")
			cred := siwcCred("siwc@example.invalid", "subject", "client")
			dev := &fakeSIWCProvider{status: domain.SIWCLoginAuthorized, cred: &cred}
			svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, SIWCLogin: dev})
			out, err := svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "state", Verifier: "fixture"}, "http://127.0.0.1/", tpl, &g.ID, nil)
			require.NoError(t, err)
			require.True(t, out.Imported)
			ids := []int64{peer.ID, out.AccountID}
			before := readWatermark(t, pool)
			seen, err := r.ReadAccountTerminations(ctx, ids)
			require.NoError(t, err)
			require.Len(t, seen, 2)
			key := seen[1].QuotaKey
			require.Equal(t, out.AccountID, key.AccountID)
			require.NotEmpty(t, key.Fingerprint)
			terminate := func(rows []repository.AccountTermination) error {
				return r.WithAccountTx(ctx, func(tx repository.TxStore) error {
					return tx.TerminateAccounts(ctx, rows, map[domain.DeletionQuotaKey]bool{key: true})
				})
			}

			tag, err := pool.Exec(ctx, `UPDATE account_exts SET codex_identity=jsonb_set(codex_identity,'{siwc}',`+tc.profile+`) WHERE account_id=$1`, out.AccountID)
			require.NoError(t, err)
			require.Equal(t, int64(1), tag.RowsAffected())
			projected, err := r.GetOwnedAccountCredential(ctx, out.AccountID)
			require.NoError(t, err)
			require.True(t, projected.SIWC != nil)
			fresh, err := r.ReadAccountTerminations(ctx, ids)
			require.NoError(t, err)
			require.Len(t, fresh, 2)
			err = terminate(seen)
			if tc.valid {
				require.NoError(t, err)
				require.True(t, fresh[1].QuotaKey == key)
			} else {
				require.ErrorIs(t, err, repository.ErrStaleRevision, "fresh key present=%t, proof persisted=%t",
					fresh[1].QuotaKey.Fingerprint != "", r.Client.Account.GetX(ctx, out.AccountID).QuotaUnblockedAtDelete)
				w := httptest.NewRecorder()
				httpface.WriteServiceErr(w, mapRepoErr(err))
				require.Equal(t, 409, w.Code)
				require.Equal(t, before, readWatermark(t, pool))
				for i, id := range ids {
					a := r.Client.Account.GetX(ctx, id)
					require.Nil(t, a.DeletedAt)
					require.False(t, a.QuotaUnblockedAtDelete)
					require.Equal(t, seen[i].LifecycleRevision, a.LifecycleRevision)
					require.Equal(t, []int64{g.ID}, a.QueryGroups().IDsX(ctx))
				}
				require.True(t, fresh[1].QuotaKey == (domain.DeletionQuotaKey{}))
				require.NoError(t, terminate(fresh))
			}
			require.Equal(t, before+1, readWatermark(t, pool))
			for _, id := range ids {
				a := r.Client.Account.GetX(ctx, id)
				require.NotNil(t, a.DeletedAt)
				require.Equal(t, tc.valid && id == out.AccountID, a.QuotaUnblockedAtDelete)
				require.Empty(t, a.QueryGroups().IDsX(ctx))
			}
		})
	}
}

func TestReentryDeleteRacePG(t *testing.T) {
	for _, receipt := range []string{"single", "batch", "lost", "rejected"} {
		t.Run(receipt, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, r := codexImportOnPool(t, pool)
			tpl := seedTemplate(t, seed, "static")
			g, err := r.CreateGroup(ctx, &domain.Group{Name: "old", Visibility: domain.GroupVisibilityPublic})
			require.NoError(t, err)
			ids := []int64{seedAccount(t, seed, tpl.ID, "one").ID}
			if receipt != "single" {
				ids = append(ids, seedAccount(t, seed, tpl.ID, "two").ID)
			}
			for _, id := range ids {
				require.NoError(t, r.SetAccountGroups(ctx, id, []int64{g.ID}))
			}
			if receipt == "rejected" {
				_, err = pool.Exec(ctx, `CREATE TABLE reject_commit (id bigint REFERENCES groups(id) DEFERRABLE INITIALLY DEFERRED)`)
				require.NoError(t, err)
			}
			store, driver := receiptRepos(t, pool, func(tx dialect.Tx) error {
				if receipt == "rejected" {
					if err := tx.Exec(ctx, `INSERT INTO reject_commit VALUES (-1)`, []any{}, nil); err != nil {
						return err
					}
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				if receipt == "lost" {
					return io.ErrUnexpectedEOF
				}
				return nil
			})
			inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
			svc := New(Deps{Store: store, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
			before := readWatermark(t, pool)
			if receipt == "single" {
				err = svc.DeleteAccount(ctx, ids[0])
			} else {
				err = svc.DeleteAccountsBatch(ctx, ids)
			}
			if receipt == "lost" || receipt == "rejected" {
				require.Error(t, err)
				w := httptest.NewRecorder()
				httpface.WriteServiceErr(w, err)
				require.Equal(t, 500, w.Code)
				require.NotContains(t, w.Body.String(), "reject_commit")
				require.NotContains(t, w.Body.String(), io.ErrUnexpectedEOF.Error())
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, driver.commits)
			var members int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM account_groups WHERE group_id=$1`, g.ID).Scan(&members))
			if receipt == "rejected" {
				require.Equal(t, len(ids), members)
				require.Equal(t, before, readWatermark(t, pool))
				require.Zero(t, reload.calls)
				require.Zero(t, inv.total())
				require.Empty(t, pub.changes)
				for _, id := range ids {
					require.Nil(t, r.Client.Account.GetX(ctx, id).DeletedAt)
				}
				return
			}
			require.Equal(t, []notify.Change{{Templates: true, SupplierView: true}}, pub.changes)
			require.Equal(t, 1, inv.total())
			require.Equal(t, 1, inv.countKind("templates"))
			require.Equal(t, 1, reload.calls)
			require.Equal(t, before+1, readWatermark(t, pool))
			require.Zero(t, members)
			for _, id := range ids {
				require.NotNil(t, r.Client.Account.GetX(ctx, id).DeletedAt)
			}
		})
	}

	t.Run("mixed scope and missing", func(t *testing.T) {
		ctx := t.Context()
		pool := pgtest.OpenPool(t, pgtest.Clone(t))
		seed, r := codexImportOnPool(t, pool)
		tpl := seedTemplate(t, seed, "static")
		u := seedSupplierUserSvc(t, r, "owner@example.invalid")
		own := supplierScopeCtx(u.ID)
		makeOwned := func(name string) int64 {
			a, err := seed.CreateAccount(ctx, repository.AccountPatch{Name: &name, TemplateID: &tpl.ID, UpstreamKey: new("fixture"), SupplierUserID: &u.ID})
			require.NoError(t, err)
			return a.ID
		}
		live, gone := makeOwned("live"), makeOwned("retired")
		foreign := seedAccount(t, seed, tpl.ID, "platform").ID
		require.NoError(t, seed.DeleteAccount(own, gone))
		before := readWatermark(t, pool)
		deleted := r.Client.Account.GetX(ctx, gone).DeletedAt
		pub, inv, reload := &notifyRecorder{}, &invRecorder{}, &fakeSupplierViewReloader{}
		svc := New(Deps{Store: r, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
		for _, bad := range [][]int64{nil, {live, live}, make([]int64, 101)} {
			require.ErrorIs(t, svc.DeleteAccountsBatch(own, bad), ErrInvalidInput)
		}
		for _, ids := range [][]int64{{live, foreign}, {live, 9999}, {live, gone}, {foreign, gone}} {
			require.ErrorIs(t, svc.DeleteAccountsBatch(own, ids), ErrNotFound)
		}
		require.ErrorIs(t, svc.DeleteAccount(own, gone), ErrNotFound)
		require.Equal(t, deleted, r.Client.Account.GetX(ctx, gone).DeletedAt)
		require.Nil(t, r.Client.Account.GetX(ctx, live).DeletedAt)
		require.Nil(t, r.Client.Account.GetX(ctx, foreign).DeletedAt)
		groups, err := svc.GetAccountGroups(own, gone)
		require.NoError(t, err)
		require.Equal(t, []int64{}, groups)
		_, err = svc.GetAccountGroups(supplierScopeCtx(u.ID+1), gone)
		require.ErrorIs(t, err, ErrNotFound)
		require.Empty(t, pub.changes)
		require.Zero(t, inv.total())
		require.Zero(t, reload.calls)
		require.Equal(t, before, readWatermark(t, pool))
	})
}

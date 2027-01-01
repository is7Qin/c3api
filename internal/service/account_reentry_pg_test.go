// SPDX-License-Identifier: AGPL-3.0-or-later

package service

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

func reentryTemplate(t *testing.T, r *repository.Repository, typ credential.Type, name string) int64 {
	t.Helper()
	tpl, err := r.CreateTemplate(t.Context(), &domain.Template{Name: name, CredentialType: typ, ModelMapping: domain.ModelMapping{}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}})
	require.NoError(t, err)
	return tpl.ID
}

func readWatermark(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var revision int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT revision FROM account_set_watermark WHERE id=1`).Scan(&revision))
	return revision
}

func TestReentryBindingPG(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeCodexOAuth, credential.TypeCodexPAT, credential.TypeSIWC, credential.TypeBPS} {
		for _, supplier := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/supplier=%t", typ, supplier), func(t *testing.T) {
				pool := pgtest.OpenPool(t, pgtest.Clone(t))
				seed, r := codexImportOnPool(t, pool)
				ctx := t.Context()
				var owner int64
				proxy := func(name string) int64 {
					in := validProxyInput()
					in.Name, in.Host = name, name+".example.com"
					id, err := seed.CreateProxy(ctx, in)
					require.NoError(t, err)
					return id
				}
				if supplier {
					owner = seedSupplierUserSvc(t, r, "owner@example.com").ID
					ctx = supplierScopeCtx(owner)
					proxy = func(name string) int64 { return seedPrivateProxy(t, seed, owner, name) }
				}
				left, right := proxy("left"), proxy("right")
				first, second := reentryTemplate(t, r, typ, "first"), reentryTemplate(t, r, typ, "second")
				g, err := r.CreateGroup(ctx, &domain.Group{Name: "first", Visibility: domain.GroupVisibilityPublic})
				require.NoError(t, err)
				h, err := r.CreateGroup(ctx, &domain.Group{Name: "second", Visibility: domain.GroupVisibilityPublic})
				require.NoError(t, err)
				const mail, subject = "account@example.com", "subject"
				dev, siwc := &fakeBPSLoginProvider{}, &fakeSIWCProvider{}
				pub := &notifyRecorder{}
				svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, Publisher: pub, EmailCodeStore: testEmailCodes, CodexLogin: dev, BPSLogin: dev, SIWCLogin: siwc})
				add := func(tpl int64, group *int64, value string, cfg domain.CodexImportConfig, maxConc *int, imported bool) (int64, int64) {
					t.Helper()
					var id int64
					var created bool
					switch typ {
					case credential.TypeCodexPAT:
						res, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{{CodexEmail: mail, CodexAccountID: subject, CodexPATKey: value, MaxConcurrency: maxConc}}, &tpl, group, cfg)
						require.NoError(t, err)
						require.Empty(t, res.Failed)
						require.Equal(t, 1, res.Imported+res.Updated)
						created = res.Imported == 1
					case credential.TypeSIWC:
						cred := siwcCred(mail, subject, value)
						siwc.status, siwc.cred = domain.SIWCLoginAuthorized, &cred
						out, err := svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "s", Verifier: "v"}, "http://127.0.0.1/", tpl, group, &cfg)
						require.NoError(t, err)
						require.Equal(t, mail, out.AccountName)
						id, created = out.AccountID, out.Imported
					default:
						provider := domain.DeviceLoginCodex
						if typ == credential.TypeBPS {
							provider = domain.DeviceLoginBPS
						}
						dev.status = domain.CodexLoginAuthorized
						dev.tokens = &domain.CodexLoginTokens{Email: mail, AccountID: subject, AccessToken: value, RefreshToken: value}
						out, err := svc.CompleteDeviceLogin(ctx, provider, "id", "code", tpl, group, &cfg)
						require.NoError(t, err)
						require.Equal(t, mail, out.AccountName)
						id, created = out.AccountID, out.Imported
					}
					require.Equal(t, imported, created)
					var a, b int64
					require.NoError(t, pool.QueryRow(ctx, `SELECT account_id,id FROM account_exts WHERE codex_email=$1 AND codex_account_id=$2`, mail, subject).Scan(&a, &b))
					if typ != credential.TypeCodexPAT {
						require.Equal(t, a, id)
					}
					return a, b
				}
				a, b := add(first, &g.ID, "initial", domain.CodexImportConfig{ProxyID: &left}, new(9), true)
				require.Equal(t, []notify.Change{{Groups: []int64{g.ID}, SupplierView: supplier}}, pub.changes)
				require.Positive(t, b)
				_, err = pool.Exec(ctx, `UPDATE account_exts SET codex_identity = codex_identity || '{"extra":{"kept":true}}'::jsonb WHERE id=$1`, b)
				require.NoError(t, err)
				initial, err := r.GetOwnedAccountExt(ctx, a)
				require.NoError(t, err)
				if typ != credential.TypeBPS {
					require.NotEmpty(t, initial.CodexIdentity.InstallationID)
				}
				for generation, value := range []string{"initial", "changed"} {
					// Preserve diagnostic history, not runtime membership or the old BPS authorization.
					_, err = pool.Exec(ctx, `UPDATE accounts SET last_used_at=$1,failed_at=$1,failure_source='rule',last_error='history',failure_epoch=4,identity_revision=7,bps_auth_epoch=5 WHERE id=$2`, getFixedTime(), a)
					require.NoError(t, err)
					if generation == 0 {
						require.NoError(t, svc.DeleteAccount(ctx, a))
						require.NoError(t, r.DeleteTemplate(ctx, first))
					} else {
						require.NoError(t, svc.DeleteAccountsBatch(ctx, []int64{a}))
					}
					before, err := r.GetAccount(ctx, a)
					require.NoError(t, err)
					mark := readWatermark(t, pool)
					cfg := domain.CodexImportConfig{ProxyIDs: &[]int64{right, left}, CacheDomain: new("this.example"), UpstreamCostMultiplierBp: new(0)}
					group, limit := &h.ID, new(11)
					if generation == 1 {
						cfg, group, limit = domain.CodexImportConfig{}, nil, nil
					}
					pub.changes = nil
					freshID, nextB := add(second, group, value, cfg, limit, true)
					require.Equal(t, []notify.Change{{Templates: true, SupplierView: supplier}}, pub.changes)
					require.NotEqual(t, a, freshID)
					require.Equal(t, b, nextB)
					require.Equal(t, mark+1, readWatermark(t, pool))
					old, err := r.GetAccount(ctx, a)
					require.NoError(t, err)
					require.NotNil(t, old.DeletedAt)
					require.Equal(t, before.DeletedAt, old.DeletedAt)
					require.Equal(t, before.LifecycleRevision+1, old.LifecycleRevision)
					require.Equal(t, before.IdentityRevision+1, old.IdentityRevision)
					require.Equal(t, int64(4), old.FailureEpoch)
					require.Equal(t, owner, old.SupplierUserID)
					require.Equal(t, before.FailedAt, old.FailedAt)
					require.Equal(t, before.LastUsedAt, old.LastUsedAt)
					require.Equal(t, "history", *old.LastError)
					_, err = r.GetOwnedAccountExt(ctx, a)
					require.ErrorIs(t, err, repository.ErrNotFound)
					var detached, kept bool
					require.NoError(t, pool.QueryRow(ctx, `SELECT proxy_id IS NULL AND additional_proxy_ids='[]'::jsonb AND NOT EXISTS(SELECT FROM account_groups WHERE account_id=$1) FROM accounts WHERE id=$1`, a).Scan(&detached))
					require.True(t, detached)
					require.NoError(t, pool.QueryRow(ctx, `SELECT codex_identity @> '{"extra":{"kept":true}}'::jsonb FROM account_exts WHERE id=$1`, b).Scan(&kept))
					require.True(t, kept)
					fresh, err := r.GetAccount(ctx, freshID)
					require.NoError(t, err)
					require.Equal(t, owner, fresh.SupplierUserID)
					require.Equal(t, second, fresh.TemplateID)
					require.Equal(t, mail, fresh.Name)
					require.Nil(t, fresh.FailedAt)
					require.Nil(t, fresh.FailureSource)
					require.Nil(t, fresh.LastError)
					require.Nil(t, fresh.LastUsedAt)
					require.Equal(t, []int64{1, 1, 1, 0}, []int64{fresh.LifecycleRevision, fresh.IdentityRevision, fresh.FailureEpoch, fresh.BPSAuthEpoch})
					require.Equal(t, typ == credential.TypeBPS, fresh.Enabled)
					ids, err := r.GetAccountGroups(ctx, freshID)
					require.NoError(t, err)
					if generation == 0 {
						require.Equal(t, []int64{right, left}, fresh.ProxyIDs())
						require.Equal(t, []int64{h.ID}, ids)
					} else {
						require.Empty(t, fresh.ProxyIDs())
						require.Empty(t, ids)
					}
					if generation == 0 && typ == credential.TypeCodexPAT {
						require.Equal(t, 11, fresh.MaxConcurrency)
						require.Equal(t, "this.example", *fresh.CacheDomain)
						require.Zero(t, *fresh.UpstreamCostMultiplierBp)
					} else {
						require.Equal(t, 25, fresh.MaxConcurrency)
						require.Nil(t, fresh.CacheDomain)
						require.Equal(t, 10000, *fresh.UpstreamCostMultiplierBp)
					}
					ext, err := r.GetOwnedAccountExt(ctx, freshID)
					require.NoError(t, err)
					require.True(t, initial.CodexIdentity == nil && ext.CodexIdentity == nil || initial.CodexIdentity != nil && ext.CodexIdentity != nil && initial.CodexIdentity.InstallationID == ext.CodexIdentity.InstallationID)
					switch typ {
					case credential.TypeCodexPAT:
						require.True(t, *ext.CodexPATKey == value && ext.CodexOAuthToken == nil)
					case credential.TypeSIWC:
						require.True(t, domain.CredentialFromExt(ext).SIWC.ClientID == value && *ext.CodexOAuthRefreshToken == "rt-"+value)
					default:
						require.True(t, *ext.CodexOAuthToken == value && *ext.CodexOAuthRefreshToken == value)
					}
					live, _ := add(second, nil, value, domain.CodexImportConfig{Enabled: new(true)}, new(2), false)
					require.Equal(t, freshID, live)
					same, err := r.GetAccount(ctx, live)
					require.NoError(t, err)
					require.Equal(t, int64(2), same.LifecycleRevision)
					require.Equal(t, int64(1), same.IdentityRevision)
					require.Equal(t, fresh.Enabled, same.Enabled)
					require.Equal(t, mark+1, readWatermark(t, pool))
					_, total, err := r.ListAccounts(ctx, repository.ListQuery{})
					require.NoError(t, err)
					require.Equal(t, int64(1), total)
					a = freshID
				}
			})
		}
	}
}

func TestReentryInitialStatePG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	svc, r := codexImportOnPool(t, pool)
	tpl, _, gid := seedCodexImportTemplates(t, r)
	for _, tc := range []struct {
		name           string
		enabled, proof bool
		source         string
		want           bool
	}{
		{"clean", true, true, "", true}, {"rule", true, true, "rule", true}, {"unknown quota", true, false, "", false},
		{"rule without proof", true, false, "rule", false}, {"disabled", false, true, "", false}, {"disabled rule", false, true, "rule", false},
		{"sdk", true, true, "sdk", false}, {"ineligible", true, true, "ineligible", false}, {"empty source", true, true, "null", false}, {"future", true, true, "future", false},
	} {
		for _, enable := range []*bool{nil, new(true), new(false)} {
			t.Run(tc.name, func(t *testing.T) {
				row := domain.CodexOAuthImportItem{CodexEmail: "state@example.com", CodexAccountID: t.Name(), CodexOAuthToken: "x", CodexOAuthRefreshToken: "y"}
				rows := []domain.CodexOAuthImportItem{row}
				first, err := svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, &gid, domain.CodexImportConfig{})
				require.NoError(t, err)
				require.Equal(t, 1, first.Imported)
				before, err := r.FindAccountExtByCodexKey(ctx, row.CodexEmail, row.CodexAccountID, credential.TypeCodexOAuth)
				require.NoError(t, err)
				_, err = pool.Exec(ctx, `UPDATE accounts SET enabled=$1,deleted_at=$2,quota_unblocked_at_delete=$3,failed_at=CASE WHEN $4::text='' THEN NULL ELSE $2::timestamptz END,failure_source=NULLIF(NULLIF($4,''),'null'),last_error='irrelevant' WHERE id=$5`, tc.enabled, getFixedTime(), tc.proof, tc.source, before.AccountID)
				require.NoError(t, err)
				res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{row, row}, &tpl, nil, domain.CodexImportConfig{Enabled: enable})
				require.NoError(t, err)
				require.Empty(t, res.Failed)
				after, err := r.FindAccountExtByCodexKey(ctx, row.CodexEmail, row.CodexAccountID, credential.TypeCodexOAuth)
				require.NoError(t, err)
				a, err := r.GetAccount(ctx, after.AccountID)
				require.NoError(t, err)
				require.Equal(t, tc.want && (enable == nil || *enable), a.Enabled)
				require.Nil(t, a.LastError)
				require.Nil(t, a.FailedAt)
				require.Nil(t, a.FailureSource)
				require.NotEqual(t, before.AccountID, after.AccountID)
				require.Equal(t, 1, res.Imported)
				require.Equal(t, 1, res.Updated)
			})
		}
	}
}

// A missing creation group rejects the two inserts, not the intervening
// live update. Neither failed row may leave a new parent or move a binding.
func TestReentryBindingMixedGroupPG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	seed, r := codexImportOnPool(t, pool)
	_, tpl, gid := seedCodexImportTemplates(t, r)
	item := func(key, value string) domain.CodexPATImportItem {
		return domain.CodexPATImportItem{CodexEmail: "rows@example.com", CodexAccountID: key, CodexPATKey: value}
	}
	res, err := seed.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{item("old", "before"), item("live", "before")}, &tpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 2, res.Imported)
	old, err := r.FindAccountExtByCodexKey(ctx, "rows@example.com", "old", credential.TypeCodexPAT)
	require.NoError(t, err)
	require.NoError(t, r.DeleteAccount(ctx, old.AccountID))
	mark := readWatermark(t, pool)
	pub := &notifyRecorder{}
	svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, Publisher: pub, EmailCodeStore: testEmailCodes})
	rows := []domain.CodexPATImportItem{item("old", "after"), item("live", "after"), item("new", "after")}
	res, err = svc.ImportCodexPATAccounts(ctx, rows, &tpl, new(int64(999999)), domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Zero(t, res.Imported)
	require.Equal(t, 1, res.Updated)
	require.Len(t, res.Failed, 2)
	require.Equal(t, []int{0, 2}, []int{res.Failed[0].Index, res.Failed[1].Index})
	require.Equal(t, []notify.Change{{Groups: []int64{gid}}}, pub.changes)
	require.Equal(t, mark, readWatermark(t, pool))
	var intact bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM accounts)=2 AND
		EXISTS(SELECT FROM account_exts WHERE id=$1 AND account_id=$2 AND codex_pat_key='before') AND
		EXISTS(SELECT FROM account_exts WHERE codex_account_id='live' AND codex_pat_key='after')`, old.BindingID, old.AccountID).Scan(&intact))
	require.True(t, intact)
}

func TestReentryGrantLostPG(t *testing.T) {
	for _, typ := range []credential.Type{credential.TypeCodexOAuth, credential.TypeBPS, credential.TypeSIWC} {
		for _, supplier := range []bool{false, true} {
			for _, target := range []string{"template", "group", "type", "proxy", "storage", "missing edge"} {
				t.Run(fmt.Sprintf("%s/supplier=%t/%s", typ, supplier, target), func(t *testing.T) {
					pool := pgtest.OpenPool(t, pgtest.Clone(t))
					seed, r := codexImportOnPool(t, pool)
					ctx := t.Context()
					tpl := reentryTemplate(t, r, typ, "login")
					g, err := r.CreateGroup(ctx, &domain.Group{Name: "g", Visibility: domain.GroupVisibilityPublic})
					require.NoError(t, err)
					var cfg domain.CodexImportConfig
					if supplier {
						uid := seedSupplierUserSvc(t, r, "user@example.com").ID
						ctx = supplierScopeCtx(uid)
						cfg.ProxyID = new(seedPrivateProxy(t, seed, uid, "private"))
					} else {
						cfg.ProxyID = new(seedBindingProxy(t, seed, "shared"))
					}
					calls := 0
					p := &ownerChangeLogin{disable: func() {
						calls++
						switch target {
						case "template":
							err = r.DeleteTemplate(ctx, tpl)
						case "group":
							err = r.DeleteGroup(ctx, g.ID)
						case "proxy":
							err = r.DeleteProxy(ctx, *cfg.ProxyID)
						case "type":
							_, err = pool.Exec(ctx, `UPDATE templates SET credential_type='codex-pat' WHERE id=$1`, tpl)
						case "storage":
							_, err = pool.Exec(ctx, `ALTER TABLE groups RENAME TO unavailable_groups`)
						case "missing edge":
							_, err = pool.Exec(ctx, `CREATE FUNCTION skip_edge() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
								CREATE TRIGGER skip_edge BEFORE INSERT ON account_groups FOR EACH ROW EXECUTE FUNCTION skip_edge()`)
						}
						require.NoError(t, err)
					}}
					pub, reload := &notifyRecorder{}, &fakeSupplierViewReloader{}
					svc := New(Deps{Store: r, Invalidate: NopInvalidator{}, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes, CodexLogin: p, BPSLogin: p, SIWCLogin: p})
					if typ == credential.TypeSIWC {
						_, err = svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "s", Verifier: "v"}, "http://127.0.0.1/", tpl, &g.ID, &cfg)
					} else {
						provider := domain.DeviceLoginCodex
						if typ == credential.TypeBPS {
							provider = domain.DeviceLoginBPS
						}
						_, err = svc.CompleteDeviceLogin(ctx, provider, "id", "code", tpl, &g.ID, &cfg)
					}
					require.Equal(t, 1, calls)
					require.Error(t, err)
					w := httptest.NewRecorder()
					httpface.WriteServiceErr(w, err)
					if target == "storage" || target == "missing edge" {
						require.Equal(t, 500, w.Code)
						require.JSONEq(t, `{"error":"internal error"}`, w.Body.String())
						require.NotContains(t, w.Body.String(), "groups")
					} else {
						require.Equal(t, 409, w.Code)
						require.Contains(t, w.Body.String(), "登录成功但账号写入失败——请在账号列表确认或重新登录")
					}
					require.Empty(t, pub.changes)
					require.Zero(t, reload.calls)
					var n int
					require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM accounts)+(SELECT count(*) FROM account_exts)`).Scan(&n))
					require.Zero(t, n)
				})
			}
		}
	}
}

func TestReentryGrantLostProxyAliasPG(t *testing.T) {
	for _, transfer := range []bool{false, true} {
		t.Run(fmt.Sprintf("transfer=%t", transfer), func(t *testing.T) {
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, r := codexImportOnPool(t, pool)
			uid := seedSupplierUserSvc(t, r, "owner@example.com").ID
			ctx := supplierScopeCtx(uid)
			tpl, _, gid := seedCodexImportTemplates(t, r)
			head := seedPrivateProxy(t, seed, uid, "first")
			tail := seedPrivateProxy(t, seed, uid, "last")
			first, err := r.GetProxy(ctx, head)
			require.NoError(t, err)
			last, err := r.GetProxy(ctx, tail)
			require.NoError(t, err)
			require.NotEqual(t, first.Name, last.Name)
			require.NotEqual(t, first.EgressSpec().Key(), last.EgressSpec().Key())
			if transfer {
				item := domain.CodexOAuthImportItem{CodexEmail: "login@example.com", CodexAccountID: "account", CodexOAuthToken: "before", CodexOAuthRefreshToken: "initial"}
				res, err := seed.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{item}, &tpl, nil, domain.CodexImportConfig{})
				require.NoError(t, err)
				require.Equal(t, 1, res.Imported)
				old, err := r.FindAccountExtByCodexKey(ctx, item.CodexEmail, item.CodexAccountID, credential.TypeCodexOAuth)
				require.NoError(t, err)
				require.NoError(t, r.DeleteAccount(ctx, old.AccountID))
				deleted, err := r.FindAccountExtByCodexKey(ctx, item.CodexEmail, item.CodexAccountID, credential.TypeCodexOAuth)
				require.NoError(t, err)
				require.NotNil(t, deleted.DeletedAt)
				require.Equal(t, old.BindingID, deleted.BindingID)
				require.Equal(t, old.AccountID, deleted.AccountID)
			}
			// Compare physical row versions without reading or logging any credential columns.
			state := func() [2]string {
				t.Helper()
				var rows [2]string
				require.NoError(t, pool.QueryRow(ctx, `SELECT
					COALESCE((SELECT string_agg(id || ':' || xmin::text, ',' ORDER BY id) FROM accounts), ''),
					COALESCE((SELECT string_agg(id || ':' || xmin::text, ',' ORDER BY id) FROM account_exts), '')`).Scan(&rows[0], &rows[1]))
				return rows
			}
			before, mark := state(), readWatermark(t, pool)
			calls := 0
			p := &ownerChangeLogin{disable: func() {
				calls++
				// The edit publishes through a different service from the login under test.
				in := validProxyInput()
				in.Name, in.Host = last.Name, first.Host
				require.NoError(t, seed.UpdateProxy(ctx, tail, in))
				changed, err := r.GetProxy(ctx, tail)
				require.NoError(t, err)
				require.Equal(t, last.Name, changed.Name)
				require.Equal(t, first.EgressSpec().Key(), changed.EgressSpec().Key())
			}}
			inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
			svc := New(Deps{Store: r, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes, CodexLogin: p})
			cfg := &domain.CodexImportConfig{ProxyIDs: &[]int64{head, tail}}
			login := func(grant string) *httptest.ResponseRecorder {
				t.Helper()
				out, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, grant, "code", tpl, &gid, cfg)
				require.Error(t, err)
				require.Nil(t, out)
				w := httptest.NewRecorder()
				httpface.WriteServiceErr(w, err)
				return w
			}
			w := login("initial")
			require.Equal(t, 1, calls)
			require.Equal(t, 400, login("independent").Code, "already duplicate at preflight")
			require.Equal(t, 1, calls)
			require.Equal(t, before, state())
			require.Equal(t, mark, readWatermark(t, pool))
			require.Zero(t, inv.total())
			require.Empty(t, pub.changes)
			require.Zero(t, reload.calls)
			require.Equal(t, 409, w.Code)
			require.JSONEq(t, `{"error":"service: conflict: 登录成功但账号写入失败——请在账号列表确认或重新登录"}`, w.Body.String())
		})
	}
}

// Intercept the driver's real Commit, not the service or transaction callback.
type receiptDriver struct {
	dialect.Driver
	commits int
	first   func(dialect.Tx) error
}

func (d *receiptDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &receiptTx{Tx: tx, d: d}, nil
}

type receiptTx struct {
	dialect.Tx
	d *receiptDriver
}

func (tx *receiptTx) Commit() error {
	tx.d.commits++
	if tx.d.commits == 1 {
		return tx.d.first(tx.Tx)
	}
	return tx.Tx.Commit()
}
func receiptRepos(t *testing.T, pool *pgxpool.Pool, first func(dialect.Tx) error) (*repository.Repository, *receiptDriver) {
	t.Helper()
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	d := &receiptDriver{Driver: entsql.OpenDB(dialect.Postgres, db), first: first}
	r, err := repository.NewWithoutMigrate(t.Context(), d, pool)
	require.NoError(t, err)
	return r, d
}

func TestReentryCommitReceiptCancellationPG(t *testing.T) {
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	_, r := codexImportOnPool(t, pool)
	tpl, _, gid := seedCodexImportTemplates(t, r)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store, d := receiptRepos(t, pool, func(tx dialect.Tx) error {
		err := tx.Commit()
		cancel()
		return err
	})
	pub := &notifyRecorder{}
	svc := New(Deps{Store: store, Invalidate: NopInvalidator{}, Publisher: pub, EmailCodeStore: testEmailCodes})
	x := domain.CodexOAuthImportItem{CodexEmail: "confirmed@example.com", CodexAccountID: "x", CodexOAuthToken: "first", CodexOAuthRefreshToken: "same"}
	y := x
	y.CodexAccountID = "y"
	out, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{x, y}, &tpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, d.commits)
	require.Equal(t, 1, out.Imported)
	require.Len(t, out.Failed, 1)
	require.Equal(t, 1, out.Failed[0].Index)
	require.Equal(t, []notify.Change{{Groups: []int64{gid}}}, pub.changes)

	// A cancellation while the callback still owns the transaction is not an
	// uncertain receipt: no COMMIT should reach the driver in the first place.
	before, stop := context.WithCancel(t.Context())
	defer stop()
	err = store.WithAccountTx(before, func(repository.TxStore) error { stop(); return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, d.commits)
}

func TestReentryCommitReceiptPG(t *testing.T) {
	for _, kind := range []string{"create", "update", "transfer", "all failed", "cancel", "login", "rejected"} {
		t.Run(kind, func(t *testing.T) {
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, r := codexImportOnPool(t, pool)
			tpl, _, gid := seedCodexImportTemplates(t, r)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			x := domain.CodexOAuthImportItem{CodexEmail: "x@example.com", CodexAccountID: "x", CodexOAuthToken: "first", CodexOAuthRefreshToken: "same"}
			if kind == "update" || kind == "transfer" {
				res, err := seed.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{x}, &tpl, &gid, domain.CodexImportConfig{})
				require.NoError(t, err)
				require.Equal(t, 1, res.Imported)
				if kind == "transfer" {
					b, err := r.FindAccountExtByCodexKey(ctx, x.CodexEmail, x.CodexAccountID, credential.TypeCodexOAuth)
					require.NoError(t, err)
					require.NoError(t, seed.DeleteAccount(ctx, b.AccountID))
				}
			}
			mark := readWatermark(t, pool)
			committed := false
			store, d := receiptRepos(t, pool, func(tx dialect.Tx) error {
				if kind == "rejected" {
					// PostgreSQL rejects the transaction only on COMMIT (deferred foreign key).
					if err := tx.Exec(ctx, `INSERT INTO reject_commit VALUES (42)`, []any{}, nil); err != nil {
						return err
					}
					return tx.Commit()
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				committed = true
				if kind == "cancel" {
					cancel()
				}
				return fmt.Errorf("receipt-detail: %w", io.ErrUnexpectedEOF)
			})
			inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
			p := &fakeCodexLoginProvider{status: domain.CodexLoginAuthorized, tokens: &domain.CodexLoginTokens{Email: x.CodexEmail, AccountID: x.CodexAccountID, AccessToken: "first", RefreshToken: "same"}}
			svc := New(Deps{Store: store, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes, CodexLogin: p})
			if kind == "login" {
				out, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "id", "code", tpl, nil, nil)
				require.Error(t, err)
				require.Nil(t, out)
				require.Equal(t, 1, p.pollHits)
				w := httptest.NewRecorder()
				httpface.WriteServiceErr(w, err)
				require.Equal(t, 500, w.Code)
				require.NotContains(t, w.Body.String(), "receipt-detail")
			} else {
				x2, y := x, x
				x2.CodexOAuthToken = "second"
				y.CodexAccountID = "y"
				rows := []domain.CodexOAuthImportItem{x, x2, y, {}}
				if kind == "all failed" || kind == "rejected" {
					rows = rows[:2]
				}
				if kind == "rejected" {
					_, err := pool.Exec(ctx, `CREATE TABLE reject_commit (id bigint REFERENCES groups(id) DEFERRABLE INITIALLY DEFERRED)`)
					require.NoError(t, err)
				}
				res, err := svc.ImportCodexOAuthAccounts(ctx, rows, &tpl, &gid, domain.CodexImportConfig{})
				require.NoError(t, err)
				fail := map[int]string{}
				for _, f := range res.Failed {
					fail[f.Index] = f.Error
				}
				if kind == "rejected" {
					require.Equal(t, 2, d.commits)
					require.Len(t, fail, 1)
					require.NotContains(t, fail[0], "reject_commit")
					require.Equal(t, 1, res.Imported)
					require.Equal(t, []notify.Change{{Groups: []int64{gid}}}, pub.changes)
					require.Zero(t, reload.calls)
					return
				}
				require.True(t, committed)
				require.Equal(t, "提交结果未确认，请刷新列表核实", fail[0])
				require.Equal(t, fail[0], fail[1])
				require.Zero(t, res.Updated)
				if len(rows) > 2 {
					require.Contains(t, fail[3], "codex_email")
				}
				if kind == "cancel" || kind == "all failed" {
					require.Zero(t, res.Imported)
					require.Equal(t, 1, d.commits)
					require.Len(t, fail, len(rows))
				} else {
					require.Equal(t, 1, res.Imported)
					require.Equal(t, 2, d.commits)
					require.Len(t, fail, 3)
				}
			}
			require.True(t, committed)
			var n int
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM account_exts WHERE codex_account_id='x' AND codex_oauth_token='first'`).Scan(&n))
			require.Equal(t, 1, n)
			if kind == "transfer" {
				mark++
			}
			require.Equal(t, mark, readWatermark(t, pool))
			require.Equal(t, 1, inv.total())
			require.Equal(t, 1, reload.calls)
			require.Len(t, pub.changes, 1)
			require.True(t, pub.changes[0].Templates && pub.changes[0].SupplierView)
		})
	}
}

func TestReentryBindingConflictsPG(t *testing.T) {
	for _, mutation := range []string{"key", "type", "binding", "owner", "timestamp", "quota", "status", "role", "disabled then active", "live disabled", "source", "source zero", "group", "watermark", "overflow", "create", "extension", "membership"} {
		t.Run(mutation, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.OpenPool(t, pgtest.Clone(t))
			seed, r := codexImportOnPool(t, pool)
			tpl, _, gid := seedCodexImportTemplates(t, r)
			owner := seedSupplierUserSvc(t, r, "owner@example.com")
			item := domain.CodexOAuthImportItem{CodexEmail: "item@example.com", CodexAccountID: "item", CodexOAuthToken: "one", CodexOAuthRefreshToken: "same"}
			res, err := seed.ImportCodexOAuthAccounts(supplierScopeCtx(owner.ID), []domain.CodexOAuthImportItem{item}, &tpl, &gid, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 1, res.Imported)
			b, err := r.FindAccountExtByCodexKey(ctx, item.CodexEmail, item.CodexAccountID, credential.TypeCodexOAuth)
			require.NoError(t, err)
			if mutation != "live disabled" {
				require.NoError(t, r.DeleteAccount(ctx, b.AccountID))
			}
			target := reentryTemplate(t, r, credential.TypeCodexOAuth, "new")
			exec := func(query string) { _, err := pool.Exec(ctx, query); require.NoError(t, err) }
			var before *domain.Account
			store := &reimportStore{Repository: r, afterRead: func(_ *repository.AccountBinding) {
				switch mutation {
				case "key":
					exec(`UPDATE account_exts SET codex_account_id='different'`)
				case "type":
					exec(`UPDATE account_exts SET credential_type='codex-pat'`)
				case "binding":
					exec(`UPDATE account_exts SET id=id+100`)
				case "owner":
					exec(`UPDATE accounts SET supplier_user_id=NULL`)
				case "timestamp":
					exec(`UPDATE accounts SET deleted_at=deleted_at+interval '1 microsecond'`)
				case "quota":
					exec(`UPDATE accounts SET quota_unblocked_at_delete=true`)
				case "status", "live disabled", "disabled then active":
					_, err := r.UpdateUser(ctx, &repository.UserPatch{ID: owner.ID, Status: new(domain.UserStatusDisabled)})
					require.NoError(t, err)
					if mutation == "disabled then active" {
						_, err = r.UpdateUser(ctx, &repository.UserPatch{ID: owner.ID, Status: new(domain.UserStatusActive)})
						require.NoError(t, err)
					}
				case "role":
					exec(`UPDATE users SET role='user'`)
				case "source":
					exec(fmt.Sprintf(`UPDATE templates SET credential_type='api_key' WHERE id=%d`, tpl))
				case "source zero":
					// A malformed source must not masquerade as a first creation (no source).
					exec(`UPDATE templates SET id=0, credential_type='api_key' WHERE credential_type='codex-pat'`)
					exec(`UPDATE accounts SET template_id=0`)
				case "group":
					require.NoError(t, r.DeleteGroup(ctx, gid))
				case "watermark":
					exec(`DELETE FROM account_set_watermark`)
				case "overflow":
					exec(`UPDATE account_set_watermark SET revision=9223372036854775807`)
				case "create":
					exec(`ALTER TABLE accounts ADD CONSTRAINT reject_new CHECK (deleted_at IS NOT NULL) NOT VALID`)
				case "extension":
					exec(`ALTER TABLE account_exts ADD CONSTRAINT reject_ext CHECK (false) NOT VALID`)
				case "membership":
					exec(`ALTER TABLE account_groups ADD CONSTRAINT reject_group CHECK (false) NOT VALID`)
				}
				before, err = r.GetAccount(ctx, b.AccountID)
				require.NoError(t, err)
			}}
			inv, pub, reload := &invRecorder{}, &notifyRecorder{}, &fakeSupplierViewReloader{}
			svc := New(Deps{Store: store, Invalidate: inv, Publisher: pub, SupplierViewReload: reload, EmailCodeStore: testEmailCodes})
			item.CodexOAuthToken = "next"
			res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{item}, &target, &gid, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 1, store.reads)
			require.Len(t, res.Failed, 1)
			require.NotContains(t, res.Failed[0].Error, "reject_")
			if mutation == "membership" || mutation == "watermark" || mutation == "overflow" {
				require.Equal(t, "账号写入失败", res.Failed[0].Error)
				var rolledBack bool
				require.NoError(t, pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM account_groups) AND
					EXISTS(SELECT FROM account_exts WHERE id=$1 AND account_id=$2)`, b.BindingID, b.AccountID).Scan(&rolledBack))
				require.True(t, rolledBack)
			}
			require.Zero(t, res.Updated+res.Imported)
			after, err := r.GetAccount(ctx, b.AccountID)
			require.NoError(t, err)
			require.Equal(t, before, after)
			var intact bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM accounts)=1 AND (SELECT count(*) FROM account_exts WHERE account_id=$1 AND codex_oauth_token='one')=1`, b.AccountID).Scan(&intact))
			require.True(t, intact)
			require.Zero(t, inv.total())
			require.Empty(t, pub.changes)
			require.Zero(t, reload.calls)
			if mutation == "disabled then active" {
				res, err = seed.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{item}, &target, nil, domain.CodexImportConfig{})
				require.NoError(t, err)
				require.Equal(t, 1, res.Imported)
				fresh, err := r.FindAccountExtByCodexKey(ctx, item.CodexEmail, item.CodexAccountID, credential.TypeCodexOAuth)
				require.NoError(t, err)
				a, err := r.GetAccount(ctx, fresh.AccountID)
				require.NoError(t, err)
				require.False(t, a.Enabled)
			}
		})
	}
}

func TestReentryGrantLostAfterBindingLocksPG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	seed, r := codexImportOnPool(t, pool)
	tpl, _, gid := seedCodexImportTemplates(t, r)
	x := domain.CodexOAuthImportItem{CodexEmail: "login@example.com", CodexAccountID: "account", CodexOAuthToken: "before", CodexOAuthRefreshToken: "same"}
	_, err := seed.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{x}, &tpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	b, err := r.FindAccountExtByCodexKey(ctx, x.CodexEmail, x.CodexAccountID, credential.TypeCodexOAuth)
	require.NoError(t, err)
	require.NoError(t, r.DeleteAccount(ctx, b.AccountID))
	mark := readWatermark(t, pool)
	store, driver := receiptRepos(t, pool, func(tx dialect.Tx) error {
		// FK key-share does not conflict with a change to deleted_at. NO KEY UPDATE does.
		for _, query := range []string{`SELECT id FROM templates FOR NO KEY UPDATE NOWAIT`, `SELECT id FROM groups FOR NO KEY UPDATE NOWAIT`, `SELECT id FROM account_set_watermark FOR NO KEY UPDATE NOWAIT`} {
			_, err := pool.Exec(ctx, query)
			var failure interface{ SQLState() string }
			require.ErrorAs(t, err, &failure, query)
			require.Equal(t, "55P03", failure.SQLState(), query)
		}
		require.Equal(t, mark, readWatermark(t, pool))
		return tx.Commit()
	})
	calls := 0
	p := &ownerChangeLogin{disable: func() { calls++ }}
	writer := New(Deps{Store: store, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, CodexLogin: p})
	out, err := writer.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "id", "code", tpl, &gid, nil)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, 1, driver.commits)
	require.True(t, out.Imported)
	require.Equal(t, mark+1, readWatermark(t, pool))
	require.NoError(t, r.DeleteGroup(ctx, gid))
	require.NoError(t, r.DeleteTemplate(ctx, tpl))
}

func TestReentryBindingConflictsTwoWritersPG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	svc, r := codexImportOnPool(t, pool)
	tpl, _, gid := seedCodexImportTemplates(t, r)
	x := domain.CodexOAuthImportItem{CodexEmail: "two@example.com", CodexAccountID: "subject", CodexOAuthToken: "before", CodexOAuthRefreshToken: "fixture"}
	res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{x}, &tpl, &gid, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Imported)
	b, err := r.FindAccountExtByCodexKey(ctx, x.CodexEmail, x.CodexAccountID, credential.TypeCodexOAuth)
	require.NoError(t, err)
	require.NoError(t, r.DeleteAccount(ctx, b.AccountID))
	before := readWatermark(t, pool)
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	type result struct {
		res           *domain.ImportResult
		err           error
		reads, events int
		value         string
	}
	done := make(chan result, 2)
	// The watchdog bounds the writers, not database cloning and fixture setup.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, value := range []string{"left", "right"} {
		go func() {
			store := &reimportStore{Repository: r, afterRead: func(_ *repository.AccountBinding) {
				arrived <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}}
			pub := &notifyRecorder{}
			writer := New(Deps{Store: store, Invalidate: NopInvalidator{}, Publisher: pub, EmailCodeStore: testEmailCodes})
			row := x
			row.CodexOAuthToken = value
			out, err := writer.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{row}, &tpl, &gid, domain.CodexImportConfig{})
			done <- result{out, err, store.reads, len(pub.changes), value}
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("writers missed lookup barrier")
		}
	}
	close(release)
	var winner string
	for range 2 {
		select {
		case got := <-done:
			require.NoError(t, got.err)
			require.Equal(t, 1, got.reads)
			if len(got.res.Failed) == 0 {
				require.Empty(t, winner)
				winner = got.value
				require.Equal(t, 1, got.events)
				require.Equal(t, 1, got.res.Imported)
			} else {
				require.Zero(t, got.events)
				require.Zero(t, got.res.Imported+got.res.Updated)
			}
		case <-ctx.Done():
			t.Fatal("writer blocked")
		}
	}
	require.NotEmpty(t, winner)
	require.Equal(t, before+1, readWatermark(t, pool))
	var won bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT account_id<>$1 AND codex_oauth_token=$2 AND (SELECT count(*) FROM accounts)=2 FROM account_exts`, b.AccountID, winner).Scan(&won))
	require.True(t, won)
}

func TestReentryOldRotationPG(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprint(first), func(t *testing.T) {
			ctx := t.Context()
			svc, r := newCodexImportPG(t)
			tpl, _, _ := seedCodexImportTemplates(t, r)
			x := domain.CodexOAuthImportItem{CodexEmail: "item@example.com", CodexAccountID: "item", CodexOAuthToken: "one", CodexOAuthRefreshToken: "same"}
			res, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{x}, &tpl, nil, domain.CodexImportConfig{})
			require.NoError(t, err)
			require.Equal(t, 1, res.Imported)
			b, err := r.FindAccountExtByCodexKey(ctx, x.CodexEmail, x.CodexAccountID, credential.TypeCodexOAuth)
			require.NoError(t, err)
			require.NoError(t, r.DeleteAccount(ctx, b.AccountID))
			rotate := func() error {
				return r.AccountExts.WriteOAuthRotationCAS(ctx, domain.RotationWrite{AccountID: b.AccountID, ExpectedIdentityRevision: 1, ExpectedAccessToken: "one", AccessToken: "other", RefreshToken: "other"})
			}
			if first {
				require.NoError(t, rotate())
			}
			res, err = svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{x}, &tpl, nil, domain.CodexImportConfig{})
			require.NoError(t, err)
			if !first {
				require.ErrorIs(t, rotate(), repository.ErrStaleIdentityRevision)
			}
			require.Equal(t, 1, res.Imported)
			fresh, err := r.FindAccountExtByCodexKey(ctx, x.CodexEmail, x.CodexAccountID, credential.TypeCodexOAuth)
			require.NoError(t, err)
			require.NotEqual(t, b.AccountID, fresh.AccountID)
			e, err := r.GetOwnedAccountExt(ctx, fresh.AccountID)
			require.NoError(t, err)
			require.True(t, *e.CodexOAuthToken == "one" && *e.CodexOAuthRefreshToken == "same")
		})
	}
}

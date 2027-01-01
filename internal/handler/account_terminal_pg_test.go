// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

func TestReentryHistoricalHTTP(t *testing.T) {
	for _, face := range []string{"admin", "owner", "foreign"} {
		t.Run(face, func(t *testing.T) {
			ctx := t.Context()
			r, pool := probePGBase(t)
			owner := probePGUser(t, r, "owner@example.com")
			other := probePGUser(t, r, "other@example.com")
			tpl, err := r.Templates.CreateTemplate(ctx, &domain.Template{Name: "pat", CredentialType: credential.TypeCodexPAT,
				SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m1"}, ModelMapping: domain.ModelMapping{}})
			require.NoError(t, err)
			g, err := r.Groups.CreateGroup(ctx, &domain.Group{Name: "old group", Visibility: domain.GroupVisibilityPublic})
			require.NoError(t, err)
			_, err = pool.Exec(ctx, `INSERT INTO proxies(id,name,owner_uid,scheme,host,port,enabled,created_at,updated_at) VALUES
				(91,'hidden-first',$1,'http','127.0.0.1',9091,true,now(),now()),
				(92,'hidden-tail',$1,'http','127.0.0.1',9092,true,now(),now())`, owner.ID)
			require.NoError(t, err)
			at := time.Date(2026, 8, 21, 14, 30, 0, 0, time.UTC)
			seed := func(name string, deleted, failed, bound bool) int64 {
				t.Helper()
				a := probePGAccount(t, r, tpl.ID, owner.ID, name)
				require.NoError(t, r.SetAccountGroups(ctx, a.ID, []int64{g.ID}))
				if bound {
					_, err := r.UpsertAccountExt(ctx, &domain.AccountExt{AccountID: a.ID, CredentialType: credential.TypeCodexPAT,
						CodexIdentity: &domain.CodexIdentity{InstallationID: "synthetic-installation"}, CodexPATKey: new("synthetic-pat")})
					require.NoError(t, err)
				}
				if failed {
					require.NoError(t, r.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, domain.FailureSourceSDK, at, "history"))
				}
				update := r.Client.Account.UpdateOneID(a.ID).SetProxyID(91).SetAdditionalProxyIds([]int64{92})
				if deleted {
					update.SetDeletedAt(at)
				}
				require.NoError(t, update.Exec(ctx))
				return a.ID
			}
			old := seed("old", true, false, true)
			frozen := seed("frozen", true, true, true)
			empty := seed("empty", true, false, false)
			moved := seed("moved", true, false, true)
			live := seed("live", false, false, false)
			// 与从来没有 ext 的历史行分开，原绑定现在确实挂在另一个存活 ID 上。
			tag, err := pool.Exec(ctx, `UPDATE account_exts SET account_id=$2 WHERE account_id=$1`, moved, live)
			require.NoError(t, err)
			require.Equal(t, int64(1), tag.RowsAffected())
			deletedIDs := []int64{old, frozen, empty, moved}
			require.NoError(t, r.EnsureUsageLogPartitions(ctx, at, at.Add(time.Hour)))
			require.NoError(t, r.Usages.InsertBatch(ctx, []*domain.UsageLog{{RequestID: "old", AccountID: old, Model: "m1",
				Format: domain.FormatOpenAIResponses, ErrorType: domain.ErrNone, TotalTokens: 17, CreatedAt: at}}))
			_, err = pool.Exec(ctx, `INSERT INTO account_conditions (account_id,type,status,observed_at,last_transition_at,observed_generation)
				VALUES ($1,'probe.availability','false',$2,$2,1)`, old, at)
			require.NoError(t, err)
			probe := &probeStub{result: domain.ProbeResult{StatusCode: 200}}
			usage := &hUsageSnap{calls: make(map[int64]int)}
			resolver := &fakeAccountIDResolver{id: "synthetic-id"}
			svc := probePGService(t, r, probe)
			api := New(svc, OpsOptions{UsageSnap: usage, AccountIDResolver: resolver})
			api.now = func() time.Time { return at }
			admin, supplier := api.Router(), proxyWireSupplier(api)
			uid := owner.ID
			if face == "foreign" {
				uid = other.ID
			}
			prefix, router := "/api/admin", admin
			var authorization string
			if face != "admin" {
				prefix, router = SupplierSurfaceBaseURL, supplier.supplier
				tok, err := supplier.iss.Issue(uid, "fixture@example.com", string(domain.RoleSupplier), 0)
				require.NoError(t, err)
				authorization = "Bearer " + tok
			}
			do := func(method, path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, prefix+path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if method == "PATCH" {
					req.Header.Set("If-Match", `"99"`)
				}
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}
			path := "/accounts/" + itoa(old)
			livePath := "/accounts/" + itoa(live)
			const test = `{"model":"m1","format":"openai-responses"}`
			const put = `{"credential_type":"codex-pat","codex_pat_key":"fixture-replacement"}`
			const patch = `{"enabled":false}`
			const recoverBody = `{"expected_revision":99}`
			const usagePath = "/accounts/usage?window=2h&account_ids="
			t.Run("live list only", func(t *testing.T) {
				rec := do("GET", "/accounts", "")
				require.Equal(t, 200, rec.Code)
				var list AccountListResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
				if face == "foreign" {
					require.Zero(t, list.Total)
					require.Empty(t, list.Rows)
					return
				}
				require.Equal(t, int64(1), list.Total)
				require.Len(t, list.Rows, 1)
				require.Equal(t, &live, list.Rows[0].ID)
			})
			t.Run("detail and groups", func(t *testing.T) {
				for _, id := range deletedIDs {
					p := "/accounts/" + itoa(id)
					detail := do("GET", p, "")
					groups := do("GET", p+"/groups", "")
					if face == "foreign" {
						require.Equal(t, 404, detail.Code)
						require.Equal(t, 404, groups.Code)
						continue
					}
					require.Equal(t, 200, detail.Code)
					var got Account
					require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &got))
					require.Equal(t, &id, got.ID)
					require.NotNil(t, got.DeletedAt)
					require.Equal(t, id == frozen, got.FailedAt != nil)
					require.True(t, got.UpstreamKey == nil)
					requireProxyEcho(t, detail.Body.Bytes(), `{"proxy_ids":[],"proxy_names":[],"proxy_id":null,"proxy_name":null}`)
					require.False(t, strings.Contains(detail.Body.String(), "synthetic-"))
					require.Equal(t, 200, groups.Code)
					groupBody := groups.Body.String()
					require.JSONEq(t, `{"group_ids":[]}`, groupBody)
				}
			})
			t.Run("history without upstream", func(t *testing.T) {
				if face == "admin" {
					rec := do("GET", path+"/conditions", "")
					require.Equal(t, 200, rec.Code)
					var conditions AccountConditionsResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &conditions))
					require.Len(t, conditions.Items, 1)
				} else {
					conditions, err := r.ListAccountConditions(supplierCtx(uid), old)
					require.NoError(t, err)
					require.Equal(t, face == "owner", len(conditions) == 1)
				}
				rec := do("GET", usagePath+itoa(old)+","+itoa(frozen)+","+itoa(empty)+","+itoa(moved), "")
				if face == "foreign" {
					require.Equal(t, 404, rec.Code)
					return
				}
				require.Equal(t, 200, rec.Code)
				var got AccountsUsageResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				require.Len(t, got.Items, len(deletedIDs))
				require.Equal(t, old, got.Items[0].AccountId)
				require.Equal(t, int64(17), got.Items[0].Gateway.TotalTokens)
				for _, item := range got.Items {
					require.Nil(t, item.Upstream)
					require.Nil(t, item.UpstreamError)
				}
			})
			t.Run("probes and ext", func(t *testing.T) {
				for _, id := range deletedIDs {
					p := "/accounts/" + itoa(id)
					require.Equal(t, 404, do("POST", p+"/test", test).Code)
					require.Equal(t, 404, do("GET", p+"/ext", "").Code)
				}
			})
			t.Run("writes", func(t *testing.T) {
				require.Equal(t, 404, do("PATCH", path, patch).Code)
				require.Equal(t, 404, do("POST", path+"/recover", recoverBody).Code)
				require.Equal(t, 404, do("POST", path+"/recover", `{"expected_revision":1}`).Code)
				require.Equal(t, 404, do("POST", "/accounts/batch-update", `{"ids":[`+itoa(live)+`,`+itoa(old)+`],"fields":{"group_ids":[]}}`).Code)
				if face == "admin" {
					require.Equal(t, 404, do("POST", "/accounts/batch-update", `{"ids":[`+itoa(old)+`],"fields":{"supplier_user_id":`+itoa(other.ID)+`}}`).Code)
				}
			})
			t.Run("put", func(t *testing.T) {
				if face == "foreign" {
					require.Equal(t, 404, do("PUT", livePath+"/ext", put).Code)
				}
				for _, id := range deletedIDs {
					rec := do("PUT", "/accounts/"+itoa(id)+"/ext", put)
					deletedPutStatus := rec.Code
					require.Equal(t, 404, deletedPutStatus)
					require.False(t, strings.Contains(rec.Body.String(), "fixture-replacement"))
				}
			})
			t.Run("zero upstream calls", func(t *testing.T) {
				upstreamCalls := len(usage.calls) + probe.rawCalls + probe.calls + resolver.callCount()
				require.Zero(t, upstreamCalls)
			})
			if face == "foreign" {
				return
			}
			t.Run("live controls", func(t *testing.T) {
				staleLivePatchStatus := do("PATCH", livePath, patch).Code
				require.Equal(t, 412, staleLivePatchStatus)
				staleLiveRecoveryStatus := do("POST", livePath+"/recover", recoverBody).Code
				require.Equal(t, 409, staleLiveRecoveryStatus)
				liveMultiProxyDeleteStatus := do("DELETE", "/proxies/92", "").Code
				require.Equal(t, 409, liveMultiProxyDeleteStatus)
				detail := do("GET", livePath, "")
				require.Equal(t, 200, detail.Code)
				var current Account
				require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &current))
				require.True(t, current.UpstreamKey != nil && *current.UpstreamKey != "")
				require.Equal(t, 200, do("GET", livePath+"/ext", "").Code)
				require.Equal(t, 200, do("GET", usagePath+itoa(live), "").Code)
				require.Equal(t, 1, usage.calls[live])
				require.Equal(t, 200, do("POST", livePath+"/test", test).Code)
				require.Equal(t, 1, probe.rawCalls)
				before := resolver.callCount()
				require.Equal(t, 200, do("PUT", livePath+"/ext", put).Code)
				require.Equal(t, 1, resolver.callCount()-before)
				explicit := `{"credential_type":"codex-pat","codex_pat_key":"fixture-replacement","codex_account_id":"explicit"}`
				require.Equal(t, 200, do("PUT", livePath+"/ext", explicit).Code)
				require.Equal(t, 1, resolver.callCount()-before, "explicit id must not trigger another lookup")
			})
		})
	}
}

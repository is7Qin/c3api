// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/logx"
)

func TestReentryContractHTTP(t *testing.T) {
	t.Run("OpenAPI", func(t *testing.T) {
		raw, err := os.ReadFile("../../openapi/openapi.yaml")
		require.NoError(t, err)
		var doc struct {
			Paths map[string]struct {
				Post struct {
					Responses map[string]struct{ Description string }
				}
			}
			Components struct {
				Schemas map[string]struct {
					Properties map[string]struct{ Description string }
				}
			}
		}
		require.NoError(t, yaml.Unmarshal(raw, &doc))
		for _, prefix := range []string{"", SupplierSurfaceBaseURL} {
			for _, kind := range []string{"oauth", "pat"} {
				path := prefix + "/accounts/batch-import-codex-" + kind
				desc := doc.Paths[path].Post.Responses["200"].Description
				require.NotContains(t, desc, "清 deleted_at", path)
				require.Contains(t, desc, "新 ID", path)
			}
		}
		for _, name := range []string{"ImportResult", "CodexDeviceLoginResult", "SIWCLoginResult"} {
			props := doc.Components.Schemas[name].Properties
			require.Contains(t, props["imported"].Description, "新 ID", name)
		}
		updated := doc.Components.Schemas["ImportResult"].Properties["updated"].Description
		require.Contains(t, updated, "存活")
		require.NotContains(t, updated, "复活")
	})

	for _, face := range []string{"admin", "supplier"} {
		t.Run(face, func(t *testing.T) {
			ctx := t.Context()
			r, pool := probePGBase(t)
			owner := probePGUser(t, r, "owner@example.com").ID
			other := probePGUser(t, r, "other@example.com").ID
			logPath := filepath.Join(t.TempDir(), "login.log")
			log, err := logx.New("debug", logPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, log.Close()) })
			dev := &handlerCodexLoginProvider{status: domain.CodexLoginAuthorized}
			siwc := &handlerSIWCProvider{status: domain.SIWCLoginAuthorized}
			api := New(service.New(service.Deps{Store: r, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes,
				Log: log, CodexLogin: dev, BPSLogin: dev, SIWCLogin: siwc}), OpsOptions{Log: log})
			sup := proxyWireSupplier(api)
			call := func(method, path, body string, want int) string {
				t.Helper()
				var rec *httptest.ResponseRecorder
				if face == "supplier" {
					rec = sup.call(t, owner, method, "/accounts"+path, body)
				} else {
					rec = doImport(t, api, method, "/api/admin/accounts"+path, body)
				}
				require.Equal(t, want, rec.Code, "%s %s", method, path)
				require.False(t, strings.Contains(rec.Body.String(), "private-"), "sensitive response")
				return rec.Body.String()
			}
			// Start with a supplier-owned row even on the admin surface. An omitted or
			// null owner must not transfer that row to the platform on re-entry.
			initialOwner, nullOwner := `,"supplier_user_id":`+itoa(owner), `,"supplier_user_id":null`
			if face == "supplier" {
				initialOwner, nullOwner = "", ""
			}
			template := func(typ credential.Type) string {
				t.Helper()
				tpl, err := r.Templates.CreateTemplate(ctx, &domain.Template{Name: string(typ), CredentialType: typ,
					SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m1"}, ModelMapping: domain.ModelMapping{}})
				require.NoError(t, err)
				return `{"template_id":` + itoa(tpl.ID)
			}
			checkOwner := func(id int64) *domain.Account {
				t.Helper()
				a, err := r.GetAccount(ctx, id)
				require.NoError(t, err)
				require.Equal(t, owner, a.SupplierUserID)
				require.Nil(t, a.DeletedAt)
				return a
			}
			oauth, pat := template(credential.TypeCodexOAuth), template(credential.TypeCodexPAT)
			for _, tc := range []struct {
				kind, tpl, fields string
				typ               credential.Type
			}{
				{"oauth", oauth, `"codex_oauth_token":"private-at","codex_oauth_refresh_token":"private-rt"`, credential.TypeCodexOAuth},
				{"pat", pat, `"codex_pat_key":"private-pat"`, credential.TypeCodexPAT},
			} {
				path := "/batch-import-codex-" + tc.kind
				email := tc.kind + "@example.com"
				item := `{"codex_email":"` + email + `","codex_account_id":"space",` + tc.fields + `}`
				post := func(opts, items string, status int) string {
					t.Helper()
					return call("POST", path, tc.tpl+opts+`,"items":[`+items+`]}`, status)
				}
				if face == "supplier" {
					post(`,"supplier_user_id":null`, item, 400)
					post(`,"supplier_user_id":`+itoa(owner), item, 400)
				}
				require.JSONEq(t, `{"imported":1,"updated":0,"failed":[]}`, post(initialOwner, item, 200))
				before, err := r.FindAccountExtByCodexKey(ctx, email, "space", tc.typ)
				require.NoError(t, err)
				checkOwner(before.AccountID)
				call("DELETE", "/"+itoa(before.AccountID), "", 200)
				var bad ImportResult
				require.NoError(t, json.Unmarshal([]byte(post(`,"group_id":999999`, item+`,{}`, 200)), &bad))
				require.Zero(t, bad.Imported+bad.Updated)
				require.Len(t, bad.Failed, 2)
				require.ElementsMatch(t, []int{0, 1}, []int{bad.Failed[0].Index, bad.Failed[1].Index})
				first := strings.TrimSuffix(item, "}") + `,"max_concurrency":7}`
				require.JSONEq(t, `{"imported":1,"updated":1,"failed":[{"index":1,"error":"codex_email 必填且须为合法邮箱"}]}`,
					post(nullOwner, first+`,{},`+item, 200))
				after, err := r.FindAccountExtByCodexKey(ctx, email, "space", tc.typ)
				require.NoError(t, err)
				require.NotEqual(t, before.AccountID, after.AccountID)
				a := checkOwner(after.AccountID)
				require.Equal(t, 7, a.MaxConcurrency)
				require.False(t, a.Enabled, "no quota clearance at deletion")
				require.JSONEq(t, `{"imported":0,"updated":1,"failed":[]}`, post(`,"group_id":999999`, item, 200))
				checkOwner(after.AccountID)
			}

			const device = `,"device_auth_id":"private-auth","user_code":"private-code"`
			const callback = `,"pending":{"state":"private-state","verifier":"private-verifier"},"callback_url":"http://127.0.0.1/private-callback?code=private-code"`
			for _, tc := range []struct {
				typ        credential.Type
				path, body string
			}{
				{credential.TypeCodexOAuth, "/codex-device-login/complete", oauth + device},
				{credential.TypeBPS, "/codex-device-login/complete", template(credential.TypeBPS) + device + `,"provider":"bps"`},
				{credential.TypeSIWC, "/codex-siwc-login/complete", template(credential.TypeSIWC) + callback},
			} {
				email := string(tc.typ) + "-login@example.com"
				dev.tokens = &domain.CodexLoginTokens{Email: email, AccountID: "space", AccessToken: "private-at", RefreshToken: "private-rt"}
				siwc.cred = &domain.SIWCCredential{Email: email, Subject: "space", ClientID: "private-client", DeviceID: "private-device", AccessToken: "private-at", RefreshToken: "private-rt"}
				hits := dev.pollHits + siwc.completeHits
				if face == "supplier" {
					call("POST", tc.path, tc.body+`,"supplier_user_id":null}`, 400)
					call("POST", tc.path, tc.body+`,"supplier_user_id":`+itoa(owner)+`}`, 400)
				}
				call("POST", tc.path, tc.body+`,"group_id":999999}`, 404)
				require.Equal(t, hits, dev.pollHits+siwc.completeHits)
				login := func(opts string, imported bool) int64 {
					t.Helper()
					body := call("POST", tc.path, tc.body+opts+`}`, 200)
					binding, err := r.FindAccountExtByCodexKey(ctx, email, "space", tc.typ)
					require.NoError(t, err)
					require.Equal(t, tc.typ, binding.CredentialType)
					id := binding.AccountID
					want, err := json.Marshal(map[string]any{
						"status": "authorized", "account_id": id, "account_name": email,
						"email": email, "codex_account_id": "space", "imported": imported,
					})
					require.NoError(t, err)
					require.JSONEq(t, string(want), body)
					checkOwner(id)
					return id
				}
				old := login(initialOwner, true)
				call("DELETE", "/"+itoa(old), "", 200)
				var conflict string
				if face == "supplier" {
					rec := sup.call(t, other, "POST", "/accounts"+tc.path, tc.body+`}`)
					require.Equal(t, 409, rec.Code)
					conflict = rec.Body.String()
				} else {
					conflict = call("POST", tc.path, tc.body+`,"supplier_user_id":`+itoa(other)+`}`, 409)
				}
				require.JSONEq(t, `{"error":"service: conflict: 登录成功但账号写入失败——请在账号列表确认或重新登录"}`, conflict)
				fresh := login("", true)
				require.NotEqual(t, old, fresh)
				require.Equal(t, fresh, login(nullOwner, false))
				require.Equal(t, hits+4, dev.pollHits+siwc.completeHits)
			}
			// A real storage failure after authorization must not be classified as a conflict.
			_, err = pool.Exec(ctx, `ALTER TABLE account_exts ADD CONSTRAINT "private-storage" CHECK (false) NOT VALID`)
			require.NoError(t, err)
			dev.tokens.Email = "storage@example.com"
			const complete = "/codex-device-login/complete"
			require.JSONEq(t, `{"error":"internal error"}`, call("POST", complete, oauth+device+`}`, 500))
			dev.pollErr = errors.New("private-upstream")
			require.JSONEq(t, `{"error":"service: upstream unavailable: 设备码轮询失败（上游不可用）"}`, call("POST", complete, oauth+device+`}`, 502))
			require.NoError(t, log.Sync())
			logs, err := os.ReadFile(logPath)
			require.NoError(t, err)
			require.NotEmpty(t, logs)
			for _, marker := range []string{"private-", "schema_version", "account_exts", "SQLSTATE", "@example.com"} {
				require.False(t, strings.Contains(string(logs), marker), "sensitive log")
			}
		})
	}
}

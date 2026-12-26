// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/rulepersist"
	"github.com/is7qin/c3api/internal/service"
)

// 组合根接通真实规则、落库回调和角色路由，不让 handler 依赖执行面引擎。
func TestAccountFailureAudienceRulePG(t *testing.T) {
	ctx := t.Context()
	repos, _ := newOpsPGRepos(t)
	owner, err := repos.CreateUser(ctx, &domain.User{Email: "supplier@example.com", PasswordHash: "x",
		Role: domain.RoleSupplier, Status: domain.UserStatusActive, MaxConcurrency: 4})
	require.NoError(t, err)
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "chat", BaseURL: "https://upstream.example",
		CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat},
		Models: []string{"m1"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	pid, err := repos.CreateProxy(ctx, repository.ProxyCreate{ProxyFields: repository.ProxyFields{
		Name: "platform", Scheme: domain.ProxySchemeHTTP, Host: "proxy.example", Port: 3128, Enabled: true}})
	require.NoError(t, err)
	a, err := repos.CreateAccount(ctx, &domain.Account{Name: "owned", SupplierUserID: owner.ID, TemplateID: tpl.ID,
		ProxyID: &pid, UpstreamKey: "fixture", MaxConcurrency: 4, Enabled: true})
	require.NoError(t, err)
	a, err = repos.GetAccountWithTemplate(ctx, a.ID)
	require.NoError(t, err)
	fp, err := identityfence.CandidateFingerprint(a)
	require.NoError(t, err)

	r := domain.Rule{Name: "network", Enabled: true, Priority: 1,
		When: domain.RuleWhen{Kind: new("network")}, Then: domain.RuleThen{FailAccount: true}}
	require.NoError(t, rule.ValidateWhen(r.When))
	require.NoError(t, rule.ValidateThen(r.Then))
	_, err = repos.Rules.CreateRule(ctx, r)
	require.NoError(t, err)
	engine := rule.New(rule.Config{}, repos.Rules, nil, nil, rulepersist.NewRulePersistFunc(repos, nil, nil, nil))
	require.NoError(t, engine.Reload(ctx))
	reason := fmt.Sprintf("transport stopped (proxy_id=%d http://proxy.example:3128)", pid)
	event := rule.Event{Kind: rule.KindNetwork, AccountID: a.ID, TemplateID: tpl.ID, CandidateFingerprint: fp,
		ExpectedIdentityRevision: a.IdentityRevision, ExpectedFailureEpoch: a.FailureEpoch, ErrorMessage: reason}
	then, punish := engine.Classify(event)
	require.True(t, punish && then.FailAccount)
	engine.Enqueue(event)
	engine.Flush(ctx)
	require.EqualValues(t, 1, engine.MatchedActions())
	require.Zero(t, engine.PersistFailures())

	snapshots := proxy.NewAuth(repos.Keys, repos.Users, nil, nil, false)
	require.NoError(t, snapshots.Reload(ctx))
	api := handler.New(service.New(service.Deps{Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes}))
	iss := auth.NewIssuer("test-secret")
	token, err := iss.Issue(owner.ID, owner.Email, string(owner.Role), owner.TokenVersion)
	require.NoError(t, err)
	detail := fmt.Sprintf("/accounts/%d", a.ID)
	surface := handler.NewSupplierSurface(api, iss, snapshots)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/accounts", ""},
		{http.MethodGet, detail, ""},
		{http.MethodPatch, detail, `{"name":"renamed"}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			call := func(h http.Handler, base string) handler.Account {
				t.Helper()
				req := httptest.NewRequest(tc.method, base+tc.path, strings.NewReader(tc.body))
				if base == handler.SupplierSurfaceBaseURL {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				if tc.path == "/accounts" {
					var list struct{ Rows []handler.Account }
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
					require.Len(t, list.Rows, 1)
					return list.Rows[0]
				}
				var view handler.Account
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &view))
				return view
			}
			supplier := call(surface, handler.SupplierSurfaceBaseURL)
			require.Nil(t, supplier.ProxyId)
			require.Nil(t, supplier.ProxyName)
			require.Nil(t, supplier.LastError)
			require.Equal(t, new(domain.FailureSourceRule), supplier.FailureSource)
			require.NotNil(t, supplier.FailedAt)
			admin := call(api.Router(), "/api/admin")
			require.Equal(t, &pid, admin.ProxyId)
			require.Equal(t, new(reason), admin.LastError)
			require.Equal(t, admin.FailedAt, supplier.FailedAt)
		})
	}
}

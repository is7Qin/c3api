// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// —— SIWC 登录 HTTP 面（生成路由 → handler 解码/组装 → service 编排）——
//
// 协议面注入 fake（真实 authorize URL / 回调校验 / 换码由 sdkbridge 的
// codex_siwc_login_test.go 与 SDK 自身覆盖）。这里钉住线缆契约：路由可达、pending
// 七字段双向搬运、三终态投影、错误→状态码，以及**凭据不外泄**（verifier/回调 code
// 不进错误文案）。

type handlerSIWCProvider struct {
	pending domain.SIWCPending

	status       domain.SIWCLoginStatus
	cred         *domain.SIWCCredential
	next         *domain.SIWCPending
	completeErr  error
	startHits    int
	completeHits int
	lastPending  domain.SIWCPending
	lastCallback string
}

func (f *handlerSIWCProvider) Start(context.Context) (*domain.SIWCPending, error) {
	f.startHits++
	p := f.pending
	return &p, nil
}

func (f *handlerSIWCProvider) AuthorizeURL(p domain.SIWCPending) string {
	return "https://auth.example/authorize?state=" + p.State + "&client_id=" + p.ClientID
}

func (f *handlerSIWCProvider) Complete(_ context.Context, p domain.SIWCPending, callbackURL string) (domain.SIWCLoginStatus, *domain.SIWCCredential, *domain.SIWCPending, error) {
	f.completeHits++
	f.lastPending, f.lastCallback = p, callbackURL
	if f.completeErr != nil {
		return "", nil, nil, f.completeErr
	}
	return f.status, f.cred, f.next, nil
}

// newSIWCLoginRouter 管理面路由 + fake 协议面（模板/分组预置）。
func newSIWCLoginRouter(t *testing.T) (*fakeStore, *handlerSIWCProvider, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "siwc", CredentialType: credential.TypeSIWC}
	store.tpls[2] = &domain.Template{ID: 2, Name: "codex-oauth", CredentialType: credential.TypeCodexOAuth}
	store.groups[7] = &domain.Group{ID: 7, Name: "g", Visibility: domain.GroupVisibilityPublic}
	provider := &handlerSIWCProvider{pending: domain.SIWCPending{
		State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1", DeviceID: "device-1",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", AgentName: "c3api",
	}}
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: store, SIWCLogin: provider,
	})
	h := New(svc)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer admin-tok" {
				httpface.WriteErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Mount("/", h.Router())
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	return store, provider, do
}

// siwcCompleteBody 生成完成请求体（pending 七字段逐字回传——浏览器是唯一的
// pending 持有者）。
func siwcCompleteBody(tplID int64, p domain.SIWCPending) string {
	return fmt.Sprintf(`{
		"template_id": %d,
		"callback_url": "http://127.0.0.1:1455/auth/callback?code=one-time-code&state=%s",
		"pending": {
			"state": %q, "nonce": %q, "verifier": %q, "device_id": %q,
			"redirect_uri": %q, "client_id": %q, "agent_name": %q
		}
	}`, tplID, p.State, p.State, p.Nonce, p.Verifier, p.DeviceID, p.RedirectURI, p.ClientID, p.AgentName)
}

// TestPostAccountsCodexSiwcLogin 发起：返回 authorize URL + pending（含 verifier），
// 不落库；缺 template_id / 未知字段 / 非 SIWC 模板都是 400。
func TestPostAccountsCodexSiwcLogin(t *testing.T) {
	const path = "/api/admin/accounts/codex-siwc-login"
	store, provider, do := newSIWCLoginRouter(t)

	rec := do(http.MethodPost, path, `{"template_id":1,"group_id":7}`)
	require.Equal(t, http.StatusOK, rec.Code, "start: %s", rec.Body.String())
	var out SIWCLoginResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Empty(t, out.Status, "发起响应没有 status（状态是完成面的返回值）")
	require.NotNil(t, out.Pending)
	require.Equal(t, "state-1", out.Pending.State)
	require.Equal(t, "nonce-1", out.Pending.Nonce)
	require.Equal(t, "verifier-1", out.Pending.Verifier, "PKCE verifier 必须交给浏览器（无服务端会话）")
	require.Equal(t, "device-1", out.Pending.DeviceId)
	require.Equal(t, "http://127.0.0.1:1455/auth/callback", out.Pending.RedirectUri)
	require.Equal(t, "c3api", out.Pending.AgentName)
	require.NotNil(t, out.AuthorizeUrl)
	require.Equal(t, "https://auth.example/authorize?state=state-1&client_id=", *out.AuthorizeUrl)
	require.Nil(t, out.AccountId)
	require.Empty(t, store.accs, "发起不落库")
	require.Equal(t, 1, provider.startHits)

	rec = do(http.MethodPost, path, `{}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "缺 template_id: %s", rec.Body.String())
	require.Equal(t, 1, provider.startHits, "校验失败不得生成授权态")

	rec = do(http.MethodPost, path, `{"template_id":1,"nope":true}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "未知字段必须被严格解码拒绝: %s", rec.Body.String())

	rec = do(http.MethodPost, path, `{"template_id":2}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "非 SIWC 模板: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "模板类型不匹配")
}

// TestPostAccountsCodexSiwcLoginComplete 完成：authorized 当场落库并回账号定位；
// denied / reauth_required 都是 200 结果；伪造 state 400；上游缺 scope 502。
func TestPostAccountsCodexSiwcLoginComplete(t *testing.T) {
	const path = "/api/admin/accounts/codex-siwc-login/complete"
	store, provider, do := newSIWCLoginRouter(t)
	p := provider.pending

	provider.status = domain.SIWCLoginDenied
	rec := do(http.MethodPost, path, siwcCompleteBody(1, p))
	require.Equal(t, http.StatusOK, rec.Code, "denied: %s", rec.Body.String())
	var denied SIWCLoginResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &denied))
	require.NotNil(t, denied.Status)
	require.Equal(t, SIWCLoginResultStatus(domain.SIWCLoginDenied), *denied.Status)
	require.Nil(t, denied.AccountId)
	require.Nil(t, denied.Pending)
	require.Empty(t, store.accs, "拒绝授权不落库")
	require.Equal(t, p.Verifier, provider.lastPending.Verifier, "pending 逐字段搬运")
	require.Contains(t, provider.lastCallback, "code=one-time-code")

	// 再授权轮次：200 + 新的 pending/authorize_url，且没有账号字段。
	issued := domain.SIWCPending{State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1",
		DeviceID: "device-1", RedirectURI: "http://127.0.0.1:1455/auth/callback", ClientID: "oaiapp_issued", AgentName: "c3api"}
	provider.status, provider.next = domain.SIWCLoginReauthRequired, &issued
	rec = do(http.MethodPost, path, siwcCompleteBody(1, p))
	require.Equal(t, http.StatusOK, rec.Code, "reauth: %s", rec.Body.String())
	var reauth SIWCLoginResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reauth))
	require.Equal(t, SIWCLoginResultStatus(domain.SIWCLoginReauthRequired), *reauth.Status)
	require.NotNil(t, reauth.Pending)
	require.Equal(t, "oaiapp_issued", reauth.Pending.ClientId, "第二轮用回调签发的 client_id")
	require.Equal(t, "https://auth.example/authorize?state=state-1&client_id=oaiapp_issued", *reauth.AuthorizeUrl)
	require.Nil(t, reauth.AccountId)

	// authorized：落库 + 账号定位（imported 与 codex_account_id 都是线缆契约）。
	provider.next = nil
	provider.status = domain.SIWCLoginAuthorized
	provider.cred = &domain.SIWCCredential{
		ClientID: "oaiapp_issued", DeviceID: "device-1", Scope: "openid chatgpt.tokens.use.direct",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", IDToken: "id-token-1",
		AccessToken: "at-1", RefreshToken: "rt-1",
		Subject: "sub-1", Email: "siwc@example.com",
	}
	rec = do(http.MethodPost, path, siwcCompleteBody(1, p))
	require.Equal(t, http.StatusOK, rec.Code, "authorized: %s", rec.Body.String())
	var done SIWCLoginResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &done))
	require.Equal(t, SIWCLoginResultStatus(domain.SIWCLoginAuthorized), *done.Status)
	require.NotNil(t, done.AccountId)
	require.NotNil(t, done.Imported)
	require.True(t, *done.Imported)
	require.Equal(t, "siwc@example.com", *done.AccountName)
	require.Equal(t, "siwc@example.com", *done.Email)
	require.Equal(t, "sub-1", *done.CodexAccountId, "codex_account_id = id_token sub")
	require.Nil(t, done.Pending)

	ext, err := store.FindAccountExtByCodexKey(context.Background(), "siwc@example.com", "sub-1", credential.TypeSIWC)
	require.NoError(t, err)
	require.Equal(t, credential.TypeSIWC, ext.CredentialType)
	require.Equal(t, "rt-1", *ext.CodexOAuthRefreshToken)

	// 伪造 state：400（不是 502），且不落库。
	provider.completeErr = fmt.Errorf("%w: state 与 pending 不匹配", domain.ErrSIWCCallbackInvalid)
	rec = do(http.MethodPost, path, siwcCompleteBody(1, p))
	require.Equal(t, http.StatusBadRequest, rec.Code, "伪造 state: %s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "one-time-code", "回调 URL 原文绝不回显")

	// 缺 scope：502 + 可操作提示（计划用量未开启）。
	provider.completeErr = fmt.Errorf("%w: 缺 chatgpt.tokens.use.direct", domain.ErrSIWCScopeMissing)
	rec = do(http.MethodPost, path, siwcCompleteBody(1, p))
	require.Equal(t, http.StatusBadGateway, rec.Code, "缺 scope: %s", rec.Body.String())

	// 上游失败：502，且 request_id / body 只进日志。
	provider.completeErr = &domain.SIWCError{Op: "exchange", StatusCode: 429, RequestID: "req-leak"}
	rec = do(http.MethodPost, path, siwcCompleteBody(1, p))
	require.Equal(t, http.StatusBadGateway, rec.Code, "上游失败: %s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "req-leak", "request_id 不进响应文案")

	// 畸形 JSON / 缺 pending：400。
	rec = do(http.MethodPost, path, `{"template_id":1}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "缺 pending: %s", rec.Body.String())
	rec = do(http.MethodPost, path, `{"template_id":`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "畸形 JSON: %s", rec.Body.String())
}

// TestPostAccountsCodexSiwcLoginUnavailable 未装配协议面 ⇒ 503（两个端点一致），
// 不 500、不静默成功。
func TestPostAccountsCodexSiwcLoginUnavailable(t *testing.T) {
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "siwc", CredentialType: credential.TypeSIWC}
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: store,
	})
	h := New(svc)
	r := chi.NewRouter()
	r.Mount("/", h.Router())

	for _, tc := range []struct{ path, body string }{
		{"/api/admin/accounts/codex-siwc-login", `{"template_id":1}`},
		{"/api/admin/accounts/codex-siwc-login/complete", siwcCompleteBody(1, domain.SIWCPending{State: "s", Verifier: "v"})},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s: %s", tc.path, rec.Body.String())
	}
}

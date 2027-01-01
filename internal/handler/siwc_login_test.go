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

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/repository"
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

// TestSIWCLoginStart 发起：返回 authorize URL + pending（含 verifier），
// 不落库；缺 template_id / 未知字段 / 非 SIWC 模板都是 400。
func TestSIWCLoginStart(t *testing.T) {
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

// TestSIWCLoginComplete 完成：authorized 当场落库并回账号定位；
// denied / reauth_required 都是 200 结果；伪造 state 400；上游缺 scope 502。
func TestSIWCLoginComplete(t *testing.T) {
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

	binding, err := store.FindAccountExtByCodexKey(context.Background(), "siwc@example.com", "sub-1", credential.TypeSIWC)
	require.NoError(t, err)
	ext, err := store.GetAccountExt(context.Background(), binding.AccountID)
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

// TestSIWCLoginUnavailable 未装配协议面 ⇒ 503（两个端点一致），
// 不 500、不静默成功。
func TestSIWCLoginUnavailable(t *testing.T) {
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

// siwcSupplierHarness 供应商面同构端点的夹具：**同一份** fake 协议面 + fakeStore
// （见 newSIWCLoginRouter），只是外层换成真实链路 NewSupplierSurface
// （RequireIdentity → RequireRole → SupplierScopeInject → 生成路由 → 类型化直调
// 管理面 handler）。JWT 由 iss 真签，作用域由中间件注入——落库归属因此不是本用例
// 能「摆」出来的，只能被验证。
type siwcSupplierHarness struct {
	store    *fakeStore
	provider *handlerSIWCProvider
	supplier http.Handler
	iss      *auth.Issuer
}

func newSIWCSupplierHarness(t *testing.T) *siwcSupplierHarness {
	t.Helper()
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "siwc", CredentialType: credential.TypeSIWC}
	store.groups[7] = &domain.Group{ID: 7, Name: "g", Visibility: domain.GroupVisibilityPublic}
	provider := &handlerSIWCProvider{pending: domain.SIWCPending{
		State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1", DeviceID: "device-1",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", AgentName: "c3api",
	}}
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: store, SIWCLogin: provider,
	})
	iss := auth.NewIssuer("s")
	users := fakeUsers{sn: domain.UserSnapshot{Status: domain.UserStatusActive, Role: domain.RoleSupplier}}
	return &siwcSupplierHarness{
		store: store, provider: provider, iss: iss,
		supplier: NewSupplierSurface(New(svc), iss, fakeSnapshot{fakeUsers: users, fakeMgmt: fakeMgmt{}}),
	}
}

// call 以某个供应商的身份打一次供应商面（路径不含 SupplierSurfaceBaseURL）。
func (h *siwcSupplierHarness) call(t *testing.T, uid int64, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	tok, err := h.iss.Issue(uid, "s@example.com", string(domain.RoleSupplier), 0)
	require.NoError(t, err)
	req := httptest.NewRequest(method, SupplierSurfaceBaseURL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.supplier.ServeHTTP(rec, req)
	return rec
}

// TestSIWCLoginSupplierScope 供应商面同构端点（P7 评审 F3）：两段式登录走完整链路，
// 落库归属**恒为 JWT 本人**；无 JWT → 401，越域读 ext / 绑别人的私池代理 → 404
// （不泄露「别人有这条账号/代理」，且越域在换码之前拒绝、不消费授权码）。
//
// 为什么这条必须在供应商面而不是管理面：两条路由是**同一批** AdminAPI 实现的类型化
// 直调，唯一差别是 ctx 作用域。管理面用例（TestSIWCLoginComplete）已经是无作用域
// （= 平台自有），所以「归属恒为 JWT 本人」这句话只有走供应商面中间件才可证伪——
// 若哪天 wrapper 漏了 SupplierScopeInject，账号会静默建成平台自有。
func TestSIWCLoginSupplierScope(t *testing.T) {
	h := newSIWCSupplierHarness(t)
	p := h.provider.pending

	// ① 发起：authorize_url + pending（七字段里 verifier 是浏览器持有的那半份）。
	rec := h.call(t, supplierUIDM4c, http.MethodPost, "/accounts/codex-siwc-login",
		`{"template_id":1,"group_id":7}`)
	require.Equal(t, http.StatusOK, rec.Code, "start: %s", rec.Body.String())
	var started SIWCLoginResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &started))
	require.NotNil(t, started.AuthorizeUrl)
	require.NotNil(t, started.Pending)
	require.Equal(t, p.Verifier, started.Pending.Verifier)
	require.Empty(t, h.store.accs, "发起不落库")

	// ② 完成：authorized 当场落库并回账号定位。
	h.provider.status = domain.SIWCLoginAuthorized
	h.provider.cred = &domain.SIWCCredential{
		ClientID: "oaiapp_issued", DeviceID: "device-1", Scope: "openid chatgpt.tokens.use.direct",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", IDToken: "id-token-1",
		AccessToken: "at-1", RefreshToken: "rt-1",
		Subject: "sub-1", Email: "siwc@example.com",
	}
	rec = h.call(t, supplierUIDM4c, http.MethodPost, "/accounts/codex-siwc-login/complete",
		siwcCompleteBody(1, p))
	require.Equal(t, http.StatusOK, rec.Code, "complete: %s", rec.Body.String())
	var done SIWCLoginResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &done))
	require.Equal(t, SIWCLoginResultStatus(domain.SIWCLoginAuthorized), *done.Status)
	require.NotNil(t, done.AccountId)

	// ③ 归属**只由作用域决定**：落库行 owner = JWT 本人（body 无法指定）。
	require.Len(t, h.store.accs, 1)
	stored := h.store.accs[*done.AccountId]
	require.NotNil(t, stored)
	require.Equal(t, supplierUIDM4c, stored.SupplierUserID, "落库 owner 必须是 JWT 本人")
	require.Equal(t, int64(1), stored.TemplateID)
	ext, err := h.store.FindAccountExtByCodexKey(context.Background(), "siwc@example.com", "sub-1", credential.TypeSIWC)
	require.NoError(t, err)
	require.Equal(t, credential.TypeSIWC, ext.CredentialType)

	// ④ 越域读：另一个供应商读这一行的 ext ⇒ 404（不是 403——不泄露存在性；
	// 读面谓词在仓储，替身按同一谓词实现）。
	rec = h.call(t, otherUIDM4c, http.MethodGet, fmt.Sprintf("/accounts/%d/ext", *done.AccountId), "")
	require.Equal(t, http.StatusNotFound, rec.Code, "越域读: %s", rec.Body.String())

	// ⑤ 越域绑：把别人的私池代理写进登录请求 ⇒ 404，且**在换码之前**拒绝
	// （授权码一次性，不产生授权态、不烧用户刚批准的授权）。
	otherProxyID, err := h.store.CreateProxy(supplierCtx(otherUIDM4c), repository.ProxyCreate{
		ProxyFields: repository.ProxyFields{
			Name: "other-px", Scheme: domain.ProxySchemeSOCKS5, Host: "px.example.com", Port: 1080, Enabled: true,
		},
	})
	require.NoError(t, err)
	rec = h.call(t, supplierUIDM4c, http.MethodPost, "/accounts/codex-siwc-login/complete",
		fmt.Sprintf(`{"template_id":1,"proxy_id":%d,"callback_url":"http://127.0.0.1:1455/auth/callback?code=one-time-code&state=%s","pending":{"state":%q,"nonce":%q,"verifier":%q,"device_id":%q,"redirect_uri":%q,"client_id":%q,"agent_name":%q}}`,
			otherProxyID, p.State, p.State, p.Nonce, p.Verifier, p.DeviceID, p.RedirectURI, p.ClientID, p.AgentName))
	require.Equal(t, http.StatusNotFound, rec.Code, "越域绑: %s", rec.Body.String())
	require.Equal(t, 1, h.provider.completeHits, "越域必须在换码之前拒绝（不消费授权码）")

	// ⑥ 无 JWT：401，且不产生授权态（鉴权在 handler 之前）。
	req := httptest.NewRequest(http.MethodPost, SupplierSurfaceBaseURL+"/accounts/codex-siwc-login",
		strings.NewReader(`{"template_id":1}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.supplier.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "无 JWT: %s", rec.Body.String())
	require.Equal(t, 1, h.provider.startHits, "未鉴权请求不得生成授权态")
}

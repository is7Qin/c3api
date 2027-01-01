// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// —— SIWC 登录编排（spec §8 A12）：校验顺序 / 状态透传 / 幂等落库 ——

// fakeSIWCProvider 脚本化 SIWC 协议面：Start 返回固定 pending；Complete 按配置
// 返回状态或错误。它刻意**不**校验回调形状——那是 SDK 的唯一职责，service 只
// 消费它给出的三态与错误分类。
type fakeSIWCProvider struct {
	startErr  error
	pending   domain.SIWCPending
	startHits int

	status        domain.SIWCLoginStatus
	cred          *domain.SIWCCredential
	next          *domain.SIWCPending
	completeErr   error
	completeHits  int
	lastPending   domain.SIWCPending
	lastCallback  string
	authorizeHits int
}

func (f *fakeSIWCProvider) Start(context.Context) (*domain.SIWCPending, error) {
	f.startHits++
	if f.startErr != nil {
		return nil, f.startErr
	}
	p := f.pending
	return &p, nil
}

func (f *fakeSIWCProvider) AuthorizeURL(p domain.SIWCPending) string {
	f.authorizeHits++
	return "https://auth.example/authorize?state=" + p.State + "&client_id=" + p.ClientID
}

func (f *fakeSIWCProvider) Complete(_ context.Context, p domain.SIWCPending, callbackURL string) (domain.SIWCLoginStatus, *domain.SIWCCredential, *domain.SIWCPending, error) {
	f.completeHits++
	f.lastPending, f.lastCallback = p, callbackURL
	if f.completeErr != nil {
		return "", nil, nil, f.completeErr
	}
	return f.status, f.cred, f.next, nil
}

// siwcLoginFixture 组装 siwc/codex-oauth 模板 + 组 + fake 协议面。
func siwcLoginFixture(t *testing.T) (*Service, *fakeStore, *fakeSIWCProvider) {
	t.Helper()
	store := newFakeStore()
	store.tpls[11] = &domain.Template{ID: 11, Name: "siwc", CredentialType: credential.TypeSIWC}
	store.tpls[12] = &domain.Template{ID: 12, Name: "codex", CredentialType: credential.TypeCodexOAuth}
	store.groups[7] = &domain.Group{ID: 7, Name: "g", Visibility: domain.GroupVisibilityPublic}
	provider := &fakeSIWCProvider{pending: domain.SIWCPending{
		State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1", DeviceID: "device-1",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", ClientID: "", AgentName: "c3api",
	}}
	svc := New(Deps{Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, SIWCLogin: provider})
	return svc, store, provider
}

// siwcCred 造一份登录材料（expires 在未来：让 probe/数据面口径一致）。
func siwcCred(email, subject, clientID string) domain.SIWCCredential {
	return domain.SIWCCredential{
		ClientID: clientID, DeviceID: "device-1",
		Scope:       "openid chatgpt.tokens.use.direct",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", IDToken: "id-token-1",
		AccessToken: "at-" + clientID, RefreshToken: "rt-" + clientID,
		ExpiresAt:         time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
		EarliestRefreshAt: time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC),
		Subject:           subject, Email: email,
	}
}

func TestPGMultiProxySIWCLogin(t *testing.T) {
	_, repos := newCodexImportPG(t)
	ctx := t.Context()
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{Name: "siwc", CredentialType: credential.TypeSIWC, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	_, _, provider := siwcLoginFixture(t)
	svc := New(Deps{Store: repos, Invalidate: NopInvalidator{}, SIWCLogin: provider, EmailCodeStore: testEmailCodes})
	owner := seedSupplierUserSvc(t, repos, "login@example.com")
	a := seedPrivateProxy(t, svc, owner.ID, "a")
	b := seedPrivateProxy(t, svc, owner.ID, "b")
	p := seedBindingProxy(t, svc, "platform")
	ctx = supplierScopeCtx(owner.ID)
	cb := "http://127.0.0.1:1455/auth/callback?code=c&state=state-1"
	cfg := &domain.CodexImportConfig{ProxyIDs: &[]int64{a, p}}
	_, err = svc.StartSIWCLogin(ctx, tpl.ID, nil, cfg)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = svc.CompleteSIWCLogin(ctx, provider.pending, cb, tpl.ID, nil, cfg)
	require.ErrorIs(t, err, ErrNotFound)
	require.Zero(t, provider.startHits)
	require.Zero(t, provider.completeHits)
	cred := siwcCred("user@example.com", "sub-1", "first")
	provider.status, provider.cred = domain.SIWCLoginAuthorized, &cred
	cfg.ProxyIDs = &[]int64{b, a}
	first, err := svc.CompleteSIWCLogin(ctx, provider.pending, cb, tpl.ID, nil, cfg)
	require.NoError(t, err)
	require.True(t, first.Imported)
	cred = siwcCred("user@example.com", "sub-1", "second")
	cfg.ProxyIDs = &[]int64{}
	second, err := svc.CompleteSIWCLogin(ctx, provider.pending, cb, tpl.ID, nil, cfg)
	require.NoError(t, err)
	require.False(t, second.Imported)
	got, err := repos.GetAccount(ctx, first.AccountID)
	require.NoError(t, err)
	require.Equal(t, []int64{b, a}, got.ProxyIDs())
	require.Equal(t, int64(2), got.IdentityRevision)
}

// TestSIWCLoginStartValidatesBeforeUpstream 发起阶段的校验顺序是契约：非法模板/
// 分组/代理都在**生成授权态之前**失败（不给用户一个必然落库失败的授权 URL）。
func TestSIWCLoginStartValidatesBeforeUpstream(t *testing.T) {
	svc, _, provider := siwcLoginFixture(t)
	ctx := context.Background()

	_, err := svc.StartSIWCLogin(ctx, 0, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "template_id 必填")

	_, err = svc.StartSIWCLogin(ctx, 404, nil, nil)
	require.ErrorIs(t, err, ErrNotFound, "模板不存在 → 404")

	_, err = svc.StartSIWCLogin(ctx, 12, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "codex-oauth 模板不能承载 SIWC 账号")

	bad := int64(999)
	_, err = svc.StartSIWCLogin(ctx, 11, &bad, nil)
	require.ErrorIs(t, err, ErrNotFound, "分组不存在 → 404")

	neg := int64(-1)
	_, err = svc.StartSIWCLogin(ctx, 11, nil, &domain.CodexImportConfig{ProxyID: &neg})
	require.ErrorIs(t, err, ErrInvalidInput, "proxy_id < 0 → 400")

	gone := int64(999)
	_, err = svc.StartSIWCLogin(ctx, 11, nil, &domain.CodexImportConfig{ProxyID: &gone})
	require.ErrorIs(t, err, ErrNotFound, "代理不可见/不存在 → 404")

	require.Zero(t, provider.startHits, "校验失败不得生成授权态")
	require.Zero(t, provider.authorizeHits)
}

// TestSIWCLoginStartReturnsAuthorizeURLAndPending 发起结果 = 授权 URL + 完整 pending
// （服务端不存任何会话状态）。
func TestSIWCLoginStartReturnsAuthorizeURLAndPending(t *testing.T) {
	svc, store, provider := siwcLoginFixture(t)
	group := int64(7)

	res, err := svc.StartSIWCLogin(context.Background(), 11, &group, nil)
	require.NoError(t, err)
	require.Equal(t, 1, provider.startHits)
	require.Equal(t, "https://auth.example/authorize?state=state-1&client_id=", res.AuthorizeURL)
	require.Equal(t, "state-1", res.Pending.State)
	require.Equal(t, "verifier-1", res.Pending.Verifier, "PKCE verifier 必须交给浏览器（无服务端会话）")
	require.Equal(t, "device-1", res.Pending.DeviceID)
	require.Empty(t, res.Pending.ClientID, "第一轮 client_id 为空")
	require.Empty(t, store.accs, "发起阶段不落任何本地状态")
	require.Empty(t, store.accExts)
}

// TestSIWCLoginStartRejectsIncompletePending 生成器不变量：state/verifier 为空等于
// 装配缺陷，不把半成品交给浏览器。
func TestSIWCLoginStartRejectsIncompletePending(t *testing.T) {
	svc, _, provider := siwcLoginFixture(t)
	provider.pending.Verifier = ""

	_, err := svc.StartSIWCLogin(context.Background(), 11, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
	require.Zero(t, provider.authorizeHits, "半成品 pending 不得生成授权 URL")
}

// TestSIWCLoginCompleteRequiresFields pending 与 callback_url 是客户端回传的
// （无服务端会话）：缺字段是 400，不是 502。
func TestSIWCLoginCompleteRequiresFields(t *testing.T) {
	svc, _, provider := siwcLoginFixture(t)
	ctx := context.Background()
	p := domain.SIWCPending{State: "state-1", Verifier: "verifier-1"}

	_, err := svc.CompleteSIWCLogin(ctx, domain.SIWCPending{Verifier: "v"}, "http://127.0.0.1:1455/auth/callback", 11, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "缺 state")

	_, err = svc.CompleteSIWCLogin(ctx, domain.SIWCPending{State: "s"}, "http://127.0.0.1:1455/auth/callback", 11, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "缺 verifier")

	_, err = svc.CompleteSIWCLogin(ctx, p, "", 11, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "缺 callback_url")

	_, err = svc.CompleteSIWCLogin(ctx, p, "http://127.0.0.1:1455/auth/callback", 12, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "模板类型错配（且不消费授权码）")

	require.Zero(t, provider.completeHits, "必填/模板校验失败不得换码")
}

// TestSIWCLoginCompleteValidatesScopeBeforeExchange 分组/代理判据同样在换码之前
// （授权码只能消费一次）。
func TestSIWCLoginCompleteValidatesScopeBeforeExchange(t *testing.T) {
	svc, _, provider := siwcLoginFixture(t)
	ctx, p := context.Background(), domain.SIWCPending{State: "s", Verifier: "v"}
	cb := "http://127.0.0.1:1455/auth/callback?code=c&state=s"

	bad := int64(999)
	_, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, &bad, nil)
	require.ErrorIs(t, err, ErrNotFound)
	neg := int64(-1)
	_, err = svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, &domain.CodexImportConfig{ProxyID: &neg})
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Zero(t, provider.completeHits, "范围校验失败不得换码")
}

func TestCodexCreationOwnerEligibilityBeforeLogin(t *testing.T) {
	ctx := t.Context()
	_, store, provider := siwcLoginFixture(t)
	dev := &fakeCodexLoginProvider{}
	svc := New(Deps{Store: store, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, SIWCLogin: provider, CodexLogin: dev})
	store.users[7] = &domain.User{ID: 7, Role: domain.RoleSupplier, Status: domain.UserStatusDisabled}
	store.users[8] = &domain.User{ID: 8, Role: domain.RoleUser, Status: domain.UserStatusActive}
	for _, uid := range []int64{7, 8, 9} { // disabled, wrong role, missing
		cfg := &domain.CodexImportConfig{SupplierUserID: &uid}
		_, err := svc.StartSIWCLogin(ctx, 11, nil, cfg)
		require.ErrorIs(t, err, ErrInvalidInput)
		_, err = svc.CompleteSIWCLogin(ctx, provider.pending, "http://127.0.0.1:1455/auth/callback", 11, nil, cfg)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Zero(t, provider.startHits+provider.completeHits)
		_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 12, nil, cfg)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Zero(t, dev.pollHits)
	}
}

func TestSIWCLoginCreationOwnerRecheckedAtCompletion(t *testing.T) {
	svc, store, provider := siwcLoginFixture(t)
	ctx := t.Context()
	store.users[7] = &domain.User{ID: 7, Role: domain.RoleSupplier, Status: domain.UserStatusActive}
	store.users[8] = &domain.User{ID: 8, Role: domain.RolePlatformAdmin, Status: domain.UserStatusActive}
	first := &domain.CodexImportConfig{SupplierUserID: new(int64(7))}
	last := &domain.CodexImportConfig{SupplierUserID: new(int64(8))}
	start, err := svc.StartSIWCLogin(ctx, 11, nil, first)
	require.NoError(t, err)
	provider.status = domain.SIWCLoginAuthorized
	provider.cred = new(siwcCred("owner@example.com", "subject", "client"))
	const callback = "http://127.0.0.1:1455/auth/callback?code=c&state=state-1"
	res, err := svc.CompleteSIWCLogin(ctx, start.Pending, callback, 11, nil, last)
	require.NoError(t, err)
	require.Equal(t, int64(8), store.accs[res.AccountID].SupplierUserID)
	provider.cred = new(siwcCred("owner@example.com", "subject", "changed"))
	_, err = svc.CompleteSIWCLogin(ctx, start.Pending, callback, 11, nil, first)
	require.ErrorIs(t, err, ErrConflict)
	require.Equal(t, "rt-client", *store.accExts[res.AccountID].CodexOAuthRefreshToken)
}

func TestReentryLoginPreflightSIWCReauth(t *testing.T) {
	deleted := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for _, actor := range preflightScopes(t, 17) {
		for _, tc := range []struct {
			name       string
			invalidate func(*fakeStore)
		}{
			{"deleted template", func(s *fakeStore) { s.tpls[11].DeletedAt = &deleted }},
			{"missing template", func(s *fakeStore) { delete(s.tpls, 11) }},
			{"deleted group", func(s *fakeStore) { s.groups[7].DeletedAt = &deleted }},
			{"missing group", func(s *fakeStore) { delete(s.groups, 7) }},
		} {
			t.Run(actor.name+"/"+tc.name, func(t *testing.T) {
				svc, store, provider := siwcLoginFixture(t)
				next := provider.pending
				next.ClientID = "second"
				provider.status, provider.next = domain.SIWCLoginReauthRequired, &next
				gid := int64(7)
				first, err := svc.CompleteSIWCLogin(actor.ctx, provider.pending, "first", 11, &gid, nil)
				require.NoError(t, err)
				require.Equal(t, domain.SIWCLoginReauthRequired, first.Status)
				require.NotNil(t, first.Pending)
				require.Equal(t, 1, provider.completeHits)

				// 浏览器带回第二轮 pending，期间目标已失效，不得再换码。
				tc.invalidate(store)
				_, err = svc.CompleteSIWCLogin(actor.ctx, *first.Pending, "second", 11, &gid, nil)
				require.Equal(t, 1, provider.completeHits)
				require.ErrorIs(t, err, ErrNotFound)
				require.Empty(t, store.accs)
				require.Empty(t, store.accExts)
			})
		}
	}
}

func TestSIWCLoginProviderFailurePrivacy(t *testing.T) {
	ctx := t.Context()
	_, store, provider := siwcLoginFixture(t)
	logger, path := newWarnFileLogger(t)
	svc := New(Deps{Store: store, Log: logger, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes, SIWCLogin: provider})
	const marker = "provider-error-marker"
	provider.startErr = fmt.Errorf("%s", marker)
	_, err := svc.StartSIWCLogin(ctx, 11, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
	require.NotContains(t, err.Error(), marker)
	for _, failure := range []error{provider.startErr, fmt.Errorf("%w: %s", domain.ErrSIWCCallbackInvalid, marker)} {
		provider.completeErr = failure
		_, err = svc.CompleteSIWCLogin(ctx, provider.pending, "http://127.0.0.1/", 11, nil, nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), marker)
	}
	require.NoError(t, logger.Sync())
	logged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, 3, strings.Count(string(logged), "siwc login:"))
	require.False(t, strings.Contains(string(logged), marker), "provider errors cannot enter logs")
}

// TestSIWCLoginCompleteStatusMapping 三种终态与四类错误的映射（spec §5.3）。
func TestSIWCLoginCompleteStatusMapping(t *testing.T) {
	ctx := context.Background()
	p := domain.SIWCPending{State: "s", Verifier: "v"}
	cb := "http://127.0.0.1:1455/auth/callback?code=c&state=s"

	t.Run("forged state is 400 not 502", func(t *testing.T) {
		svc, store, provider := siwcLoginFixture(t)
		provider.completeErr = fmt.Errorf("%w: state 与 pending 不匹配", domain.ErrSIWCCallbackInvalid)
		_, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, nil)
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Empty(t, store.accExts, "形状/state 失败不落库")
	})

	t.Run("scope missing is 502 with hint", func(t *testing.T) {
		svc, store, provider := siwcLoginFixture(t)
		provider.completeErr = fmt.Errorf("%w: 换码响应缺 scope", domain.ErrSIWCScopeMissing)
		_, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, nil)
		require.ErrorIs(t, err, ErrUpstream)
		require.Contains(t, err.Error(), "直连范围", "要给可操作提示（计划用量未开启）")
		require.Empty(t, store.accExts)
	})

	t.Run("upstream error is 502 without body", func(t *testing.T) {
		svc, store, provider := siwcLoginFixture(t)
		provider.completeErr = &domain.SIWCError{Op: "exchange", StatusCode: 429, RequestID: "req-1"}
		_, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, nil)
		require.ErrorIs(t, err, ErrUpstream)
		require.NotContains(t, err.Error(), "req-1", "请求 id 只进日志，不进响应文案")
		require.Empty(t, store.accExts)
	})

	t.Run("denied is a 200 result", func(t *testing.T) {
		svc, store, provider := siwcLoginFixture(t)
		provider.status = domain.SIWCLoginDenied
		res, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, nil)
		require.NoError(t, err)
		require.Equal(t, domain.SIWCLoginDenied, res.Status)
		require.Zero(t, res.AccountID)
		require.Nil(t, res.Pending)
		require.Empty(t, store.accExts, "拒绝授权不落库")
	})

	t.Run("reauth required returns next round and writes nothing", func(t *testing.T) {
		svc, store, provider := siwcLoginFixture(t)
		next := domain.SIWCPending{State: "s", Nonce: "n", Verifier: "v", DeviceID: "d",
			RedirectURI: "http://127.0.0.1:1455/auth/callback", ClientID: "oaiapp_issued", AgentName: "c3api"}
		provider.status, provider.next = domain.SIWCLoginReauthRequired, &next

		res, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, nil)
		require.NoError(t, err)
		require.Equal(t, domain.SIWCLoginReauthRequired, res.Status)
		require.NotNil(t, res.Pending)
		require.Equal(t, "oaiapp_issued", res.Pending.ClientID, "第二轮用回调签发的 client_id")
		require.Equal(t, "https://auth.example/authorize?state=s&client_id=oaiapp_issued", res.AuthorizeURL)
		require.Zero(t, res.AccountID)
		require.Empty(t, store.accExts, "再授权轮次没有凭据可落库")
	})

	t.Run("reauth required without pending is an upstream failure", func(t *testing.T) {
		svc, _, provider := siwcLoginFixture(t)
		provider.status = domain.SIWCLoginReauthRequired
		_, err := svc.CompleteSIWCLogin(ctx, p, cb, 11, nil, nil)
		require.ErrorIs(t, err, ErrUpstream, "reauth_required 却没有 pending = 装配缺陷，不得当成终态")
	})
}

// TestSIWCLoginCompleteAuthorizedImports 首次登录 = 新建账号（imported=true），
// oauth 三列 + `codex_identity.siwc` 子树一起落库，pat 列仍为空。
func TestSIWCLoginCompleteAuthorizedImports(t *testing.T) {
	svc, store, provider := siwcLoginFixture(t)
	cred := siwcCred("user@example.com", "sub-1", "oaiapp_first")
	provider.status, provider.cred = domain.SIWCLoginAuthorized, &cred
	group := int64(7)

	res, err := svc.CompleteSIWCLogin(context.Background(), provider.pending,
		"http://127.0.0.1:1455/auth/callback?code=c&state=state-1", 11, &group, nil)
	require.NoError(t, err)
	require.Equal(t, domain.SIWCLoginAuthorized, res.Status)
	require.True(t, res.Imported)
	require.Positive(t, res.AccountID)
	require.Equal(t, "user@example.com", res.AccountName)
	require.Equal(t, "user@example.com", res.Email)
	require.Equal(t, "sub-1", res.CodexAccountID, "codex_account_id = id_token sub")

	require.Len(t, store.accs, 1)
	acc := store.accs[res.AccountID]
	require.Equal(t, int64(11), acc.TemplateID)
	require.Equal(t, []int64{7}, store.accGroups[res.AccountID])

	ext := store.accExts[res.AccountID]
	require.Equal(t, credential.TypeSIWC, ext.CredentialType)
	require.NotNil(t, ext.CodexOAuthToken)
	require.Equal(t, "at-oaiapp_first", *ext.CodexOAuthToken)
	require.NotNil(t, ext.CodexOAuthRefreshToken)
	require.Equal(t, "rt-oaiapp_first", *ext.CodexOAuthRefreshToken)
	require.NotNil(t, ext.CodexOAuthExpiresAt)
	require.Nil(t, ext.CodexPATKey, "SIWC 行不得写 codex_pat_key")
	require.NotNil(t, ext.CodexIdentity)
	require.NotEmpty(t, ext.CodexIdentity.InstallationID, "安装位按域不变量照常生成")

	// 子树键集合是契约：at/rt/expires_at **不**进子树（它们的真值是 oauth 三列）。
	var sub map[string]any
	require.NoError(t, json.Unmarshal(ext.SIWCProfile, &sub))
	require.Equal(t, "oaiapp_first", sub["client_id"])
	require.Equal(t, "device-1", sub["device_id"])
	require.Equal(t, "http://127.0.0.1:1455/auth/callback", sub["redirect_uri"])
	require.Equal(t, "sub-1", sub["subject"])
	require.Equal(t, "user@example.com", sub["email"])
	require.Equal(t, "id-token-1", sub["id_token"])
	require.Equal(t, "2026-12-13T23:00:00Z", sub["earliest_refresh_at"])
	require.NotContains(t, sub, "access_token")
	require.NotContains(t, sub, "refresh_token")
	require.NotContains(t, sub, "expires_at")

	// 读回口径：CredentialFromExt 必须能把子树解成 SIWC 材料（A11b 的正向面）。
	back := domain.CredentialFromExt(ext)
	require.NotNil(t, back.SIWC)
	require.Equal(t, "oaiapp_first", back.SIWC.ClientID)
	require.Equal(t, "at-oaiapp_first", back.OAuthToken)
}

// TestSIWCLoginCompleteAuthorizedUpdatesExisting 二次登录 = updated（imported=false）：
// 走 fenced CAS 一次替换 oauth 三列 + 子树（旧 client_id 不留在子树上）。
func TestSIWCLoginCompleteAuthorizedUpdatesExisting(t *testing.T) {
	svc, store, provider := siwcLoginFixture(t)
	first := siwcCred("user@example.com", "sub-1", "oaiapp_first")
	provider.status, provider.cred = domain.SIWCLoginAuthorized, &first
	p := provider.pending
	cb := "http://127.0.0.1:1455/auth/callback?code=c&state=state-1"

	res, err := svc.CompleteSIWCLogin(context.Background(), p, cb, 11, nil, nil)
	require.NoError(t, err)
	require.True(t, res.Imported)
	accountID := res.AccountID

	// 第二轮授权签发了新的 client_id 与新 RT（同一账号、同一幂等键）。
	second := siwcCred("user@example.com", "sub-1", "oaiapp_second")
	provider.cred = &second
	res2, err := svc.CompleteSIWCLogin(context.Background(), p, cb, 11, nil, nil)
	require.NoError(t, err)
	require.False(t, res2.Imported, "同键二次登录是 updated，不是 409 也不是新建")
	require.Equal(t, accountID, res2.AccountID)
	require.Len(t, store.accs, 1, "不得新建第二行")

	ext := store.accExts[accountID]
	require.Equal(t, "rt-oaiapp_second", *ext.CodexOAuthRefreshToken, "新 RT 落库")
	require.Nil(t, ext.CodexPATKey)
	var sub map[string]any
	require.NoError(t, json.Unmarshal(ext.SIWCProfile, &sub))
	require.Equal(t, "oaiapp_second", sub["client_id"],
		"client_id 必须与新 RT 同源替换（旧 client_id + 新 RT 刷新会 invalid_grant）")
	require.Equal(t, int64(2), store.accs[accountID].LifecycleRevision,
		"创建初值为 1；重登走一次 fenced CAS ⇒ C 恰 +1（并发写会被这条谓词挡住）")
}

// TestSIWCLoginCompleteCrossTypeConflict 同键跨类型（同身份组内的 codex-oauth 行）
// 是行级冲突 → 409 面，不是静默覆盖。
func TestSIWCLoginCompleteCrossTypeConflict(t *testing.T) {
	svc, store, provider := siwcLoginFixture(t)
	store.accs[5] = &domain.Account{ID: 5, Name: "old", TemplateID: 12, LifecycleRevision: 1}
	email, accountID := "user@example.com", "sub-1"
	store.accExts[5] = &domain.AccountExt{AccountID: 5, CredentialType: credential.TypeCodexOAuth,
		CodexEmail: &email, CodexAccountID: &accountID}
	cred := siwcCred(email, accountID, "oaiapp_first")
	provider.status, provider.cred = domain.SIWCLoginAuthorized, &cred

	_, err := svc.CompleteSIWCLogin(context.Background(), provider.pending,
		"http://127.0.0.1:1455/auth/callback?code=c&state=state-1", 11, nil, nil)
	require.ErrorIs(t, err, ErrConflict, "同键跨类型 = 409 面（不跨类型 updated）")
	require.Len(t, store.accExts, 1, "冲突路径不得写任何 ext 行")
}

// TestSIWCLoginCompleteIncompleteCredential 换码成功但缺 email/subject ⇒ 幂等键不
// 成立 ⇒ 502 且不落库（半份凭据比没有更糟）。
func TestSIWCLoginCompleteIncompleteCredential(t *testing.T) {
	svc, store, provider := siwcLoginFixture(t)

	noEmail := siwcCred("", "sub-1", "oaiapp_first")
	provider.status, provider.cred = domain.SIWCLoginAuthorized, &noEmail
	_, err := svc.CompleteSIWCLogin(context.Background(), provider.pending,
		"http://127.0.0.1:1455/auth/callback?code=c&state=state-1", 11, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
	require.Empty(t, store.accExts)

	noSubject := siwcCred("user@example.com", "", "oaiapp_first")
	provider.cred = &noSubject
	_, err = svc.CompleteSIWCLogin(context.Background(), provider.pending,
		"http://127.0.0.1:1455/auth/callback?code=c&state=state-1", 11, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
	require.Empty(t, store.accExts)
}

// TestSIWCWiring A19：未装配 ⇒ 两个端点都 503（fail-closed）；Features 打出
// `siwc_login`；typed-nil 由 Deps.Validate 拦下。
func TestSIWCWiring(t *testing.T) {
	store := newFakeStore()
	store.tpls[11] = &domain.Template{ID: 11, Name: "siwc", CredentialType: credential.TypeSIWC}
	svc := New(Deps{Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes})

	_, err := svc.StartSIWCLogin(context.Background(), 11, nil, nil)
	require.ErrorIs(t, err, ErrUnavailable, "未装配 SIWC 协议面 ⇒ 发起 503")
	_, err = svc.CompleteSIWCLogin(context.Background(), domain.SIWCPending{State: "s", Verifier: "v"},
		"http://127.0.0.1:1455/auth/callback", 11, nil, nil)
	require.ErrorIs(t, err, ErrUnavailable, "未装配 SIWC 协议面 ⇒ 完成 503（不得静默成功）")

	// 装配面可观测：启动那行必须说实话（否则「开了什么」只能读代码）。
	on := Deps{Store: store, EmailCodeStore: testEmailCodes, SIWCLogin: &fakeSIWCProvider{}}
	require.Contains(t, on.Features(), "siwc_login")
	require.NotContains(t, Deps{Store: store, EmailCodeStore: testEmailCodes}.Features(), "siwc_login")

	// typed-nil 是装配缺陷（接口里装了 nil 具体值），启动即炸而不是运行期 503。
	var nilProvider *fakeSIWCProvider
	err = Deps{Store: store, EmailCodeStore: testEmailCodes, SIWCLogin: nilProvider}.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "SIWCLogin")
}

// TestAccountExtSIWCValidation A12c：SIWC 的列组校验与 oauth 分支同形——禁 pat 列、
// 要 at 列（安装位非空是全局域不变量）。
func TestAccountExtSIWCValidation(t *testing.T) {
	base := func() *domain.AccountExt {
		at := "at"
		return &domain.AccountExt{
			AccountID: 1, CredentialType: credential.TypeSIWC,
			CodexIdentity:   &domain.CodexIdentity{InstallationID: "11111111-1111-4111-8111-111111111111"},
			CodexOAuthToken: &at,
		}
	}

	require.NoError(t, validateAccountExt(base()), "oauth 列组 + 安装位 = 合法")

	withPAT := base()
	pat := "codex-pat"
	withPAT.CodexPATKey = &pat
	require.ErrorIs(t, validateAccountExt(withPAT), ErrInvalidInput, "siwc 行不得携带 codex_pat_key")

	noAT := base()
	noAT.CodexOAuthToken = nil
	require.ErrorIs(t, validateAccountExt(noAT), ErrInvalidInput, "siwc 行必须携带 codex_oauth_token")

	noIdentity := base()
	noIdentity.CodexIdentity = nil
	require.ErrorIs(t, validateAccountExt(noIdentity), ErrInvalidInput,
		"安装位是 codex 通道的域不变量（SIWC 照常生成，只是不发送）")
}

// TestSIWCLoginCreateAccountRejectsGenericCreate 登录专属类型（BPS/SIWC）不能在通用
// 创建面建账号——判据读 credential 的能力位（LoginOnly），不是类型字面量分支。
func TestSIWCLoginCreateAccountRejectsGenericCreate(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newProxyTestService()

	siwcTpl, err := svc.CreateTemplate(ctx, &domain.Template{
		Name: "siwc", CredentialType: credential.TypeSIWC, SupportedFormats: bpsShapedFormats(),
	})
	require.NoError(t, err)
	codexTpl, err := svc.CreateTemplate(ctx, &domain.Template{
		Name: "codex", CredentialType: credential.TypeCodexOAuth, SupportedFormats: bpsShapedFormats(),
	})
	require.NoError(t, err)

	name := "siwc-acc"
	_, err = svc.CreateAccount(ctx, repository.AccountPatch{Name: &name, TemplateID: &siwcTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "siwc 账号只能由 SIWC 登录创建")
	require.Contains(t, err.Error(), "siwc login", "文案要指出该走 SIWC 登录（不是笼统的 BPS 提示）")
	require.NotContains(t, err.Error(), "device login", "SIWC 的续期动作不是设备码，文案不得指向它")

	// 同一围栏对 BPS 的文案必须是**原文**（spec F18 逐字）：按类型分流的唯一目的就是
	// 不让 SIWC 的需求改写既有提示。
	bpsTpl, err := svc.CreateTemplate(ctx, &domain.Template{
		Name: "bps", CredentialType: credential.TypeBPS, SupportedFormats: bpsShapedFormats(),
	})
	require.NoError(t, err)
	bpsName := "bps-acc"
	_, err = svc.CreateAccount(ctx, repository.AccountPatch{Name: &bpsName, TemplateID: &bpsTpl.ID})
	require.ErrorIs(t, err, ErrInvalidInput, "BPS 同样是登录专属类型")
	require.Contains(t, err.Error(), "use device login to create a BPS account", "BPS 文案逐字不变")

	_, total, err := svc.ListAccounts(ctx, repository.ListQuery{})
	require.NoError(t, err)
	require.Zero(t, total, "围栏必须在落库之前，失败不得留下账号")

	// 对照组（独立断言）：非登录专属类型仍可用通用创建面。
	_, err = svc.CreateAccount(ctx, repository.AccountPatch{Name: &name, TemplateID: &codexTpl.ID})
	require.NoError(t, err, "codex-oauth 不是登录专属类型")
}

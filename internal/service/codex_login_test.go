// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/repository"
)

// —— codex 设备码登录编排（无状态：发起 → 前端点完成 → 单次轮询 + 落库） ——

// fakeCodexLoginProvider 脚本化协议面：Start 返回固定设备码；Poll 按配置返回。
type fakeCodexLoginProvider struct {
	startErr  error
	startHits int
	code      domain.CodexDeviceCode

	status   domain.CodexLoginStatus
	tokens   *domain.CodexLoginTokens
	pollErr  error
	pollHits int
	lastAuth string
	lastUser string
}

func (f *fakeCodexLoginProvider) StartDeviceFlow(context.Context) (*domain.CodexDeviceCode, error) {
	f.startHits++
	if f.startErr != nil {
		return nil, f.startErr
	}
	code := f.code
	return &code, nil
}

func (f *fakeCodexLoginProvider) PollDeviceFlow(_ context.Context, authID, userCode string) (domain.CodexLoginStatus, *domain.CodexLoginTokens, error) {
	f.pollHits++
	f.lastAuth, f.lastUser = authID, userCode
	if f.pollErr != nil {
		return "", nil, f.pollErr
	}
	return f.status, f.tokens, nil
}

type fakeBPSLoginProvider struct {
	fakeCodexLoginProvider
	profileErr  error
	profileHits int
}

func (f *fakeBPSLoginProvider) GenerateProfile() ([]byte, error) {
	f.profileHits++
	if f.profileErr != nil {
		return nil, f.profileErr
	}
	return []byte(`{"schema_version":1}`), nil
}

// codexLoginFixture 组装模板/组/服务 + fake 协议面。
func codexLoginFixture(t *testing.T) (*Service, *fakeStore, *fakeCodexLoginProvider) {
	t.Helper()
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	store.tpls[2] = &domain.Template{ID: 2, Name: "pat", CredentialType: credential.TypeCodexPAT}
	store.groups[7] = &domain.Group{ID: 7, Name: "g", Visibility: domain.GroupVisibilityPublic}
	provider := &fakeCodexLoginProvider{
		code: domain.CodexDeviceCode{
			AuthID: "auth-1", UserCode: "ABCD-EFGHI", VerificationURL: "https://auth.example/device",
			Interval: 7 * time.Second, ExpiresIn: 15 * time.Minute,
		},
	}
	svc := New(Deps{Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, CodexLogin: provider})
	return svc, store, provider
}

func TestBPSLoginGeneratesProfileOnlyAfterAuthorization(t *testing.T) {
	store := newFakeStore()
	store.tpls[3] = &domain.Template{ID: 3, Name: "bps", CredentialType: credential.TypeBPS}
	provider := &fakeBPSLoginProvider{
		fakeCodexLoginProvider: fakeCodexLoginProvider{
			status: domain.CodexLoginPending,
			code:   domain.CodexDeviceCode{AuthID: "auth-1", UserCode: "code"},
		},
	}
	svc := New(Deps{Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, BPSLogin: provider})

	res, err := svc.CompleteDeviceLogin(context.Background(), domain.DeviceLoginBPS, "auth-1", "code", 3, nil, nil)
	require.NoError(t, err)
	require.Equal(t, domain.CodexLoginPending, res.Status)
	require.Equal(t, 0, provider.profileHits, "pending authorization must not create a profile")

	provider.status = domain.CodexLoginAuthorized
	provider.tokens = &domain.CodexLoginTokens{Email: "user@example.com", AccountID: "acct", AccessToken: "at", RefreshToken: "rt"}
	provider.profileErr = errors.New("profile generation failed")
	_, err = svc.CompleteDeviceLogin(context.Background(), domain.DeviceLoginBPS, "auth-1", "code", 3, nil, nil)
	require.Error(t, err)
	require.Equal(t, 1, provider.profileHits, "authorized BPS login must generate profile through provider SDK")
}

// TestStartCodexOAuthDeviceLogin 发起：透出展示面与完成凭据，不轮询、不落库。
func TestStartCodexOAuthDeviceLogin(t *testing.T) {
	svc, store, provider := codexLoginFixture(t)

	ch, err := svc.StartDeviceLogin(context.Background(), domain.DeviceLoginCodex)
	require.NoError(t, err)
	require.Equal(t, "auth-1", ch.DeviceAuthID, "完成端点需要回传的凭据")
	require.Equal(t, "ABCD-EFGHI", ch.UserCode)
	require.Equal(t, "https://auth.example/device", ch.VerificationURL)
	require.Equal(t, 7, ch.IntervalSeconds)
	require.Equal(t, 900, ch.ExpiresInSeconds)
	require.Equal(t, 0, provider.pollHits, "发起阶段不应轮询")
	require.Empty(t, store.accs, "发起阶段不落任何本地状态")
	require.Empty(t, store.accExts)

	// interval 缺失（服务端不下发）→ 展示缺省 5s。
	provider.code.Interval = 0
	provider.code.ExpiresIn = 0
	ch, err = svc.StartDeviceLogin(context.Background(), domain.DeviceLoginCodex)
	require.NoError(t, err)
	require.Equal(t, 5, ch.IntervalSeconds)
	require.Equal(t, 0, ch.ExpiresInSeconds, "未下发即 0（前端不编造有效期）")

	// 上游失败 → ErrUpstream；未装配 → ErrUnavailable。
	provider.startErr = errors.New("boom")
	_, err = svc.StartDeviceLogin(context.Background(), domain.DeviceLoginCodex)
	require.ErrorIs(t, err, ErrUpstream)

	bare := New(Deps{Store: newFakeStore(), EmailCodeStore: testEmailCodes})
	_, err = bare.StartDeviceLogin(context.Background(), domain.DeviceLoginCodex)
	require.ErrorIs(t, err, ErrUnavailable)
}

// TestCompleteCodexOAuthDeviceLoginPending pending 不是终态：不落库，可重复调用。
func TestCompleteCodexOAuthDeviceLoginPending(t *testing.T) {
	svc, store, provider := codexLoginFixture(t)
	provider.status = domain.CodexLoginPending

	res, err := svc.CompleteDeviceLogin(context.Background(), domain.DeviceLoginCodex, "auth-1", "ABCD-EFGHI", 1, nil, nil)
	require.NoError(t, err)
	require.Equal(t, domain.CodexLoginPending, res.Status)
	require.Equal(t, "auth-1", provider.lastAuth, "回传凭据直接用于轮询")
	require.Equal(t, "ABCD-EFGHI", provider.lastUser)
	require.Empty(t, store.accs)
}

// 只统计选中的目标读取，不替换存储的缺失/软删语义。
type loginTargetReads struct {
	Store
	templates, groups int
}

func (s *loginTargetReads) GetTemplate(ctx context.Context, id int64) (*domain.Template, error) {
	s.templates++
	return s.Store.GetTemplate(ctx, id)
}

func (s *loginTargetReads) GetGroup(ctx context.Context, id int64) (*domain.Group, error) {
	s.groups++
	return s.Store.GetGroup(ctx, id)
}

type preflightScope struct {
	name string
	ctx  context.Context
}

func preflightScopes(t *testing.T, uid int64) []preflightScope {
	return []preflightScope{{"admin", t.Context()}, {"supplier", supplierScopeCtx(uid)}}
}

func TestReentryLoginPreflight(t *testing.T) {
	deleted := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for _, actor := range preflightScopes(t, 17) {
		t.Run(actor.name+"/required fields before missing template", func(t *testing.T) {
			reads := &loginTargetReads{Store: newFakeStore()}
			dev, siwc := &fakeBPSLoginProvider{}, &fakeSIWCProvider{}
			svc := New(Deps{Store: reads, EmailCodeStore: testEmailCodes, CodexLogin: dev, BPSLogin: dev, SIWCLogin: siwc})
			for _, provider := range []domain.DeviceLoginProvider{domain.DeviceLoginCodex, domain.DeviceLoginBPS} {
				_, err := svc.CompleteDeviceLogin(actor.ctx, provider, "grant", "", 99, nil, nil)
				require.ErrorIs(t, err, ErrInvalidInput)
			}
			_, err := svc.CompleteSIWCLogin(actor.ctx, domain.SIWCPending{State: "state"}, "callback", 99, nil, nil)
			require.ErrorIs(t, err, ErrInvalidInput)
			require.Zero(t, reads.templates+dev.pollHits+siwc.completeHits)
		})

		for _, flow := range []struct {
			name   string
			typ    credential.Type
			device domain.DeviceLoginProvider
		}{
			{"codex", credential.TypeCodexOAuth, domain.DeviceLoginCodex},
			{"bps", credential.TypeBPS, domain.DeviceLoginBPS},
			{"siwc-start", credential.TypeSIWC, ""},
			{"siwc-complete", credential.TypeSIWC, ""},
		} {
			t.Run(actor.name+"/"+flow.name, func(t *testing.T) {
				seed, store, initial := siwcLoginFixture(t)
				store.tpls[1] = &domain.Template{ID: 1, CredentialType: flow.typ}
				store.tpls[2] = &domain.Template{ID: 2, CredentialType: credential.TypeCodexPAT}
				store.tpls[3] = &domain.Template{ID: 3, CredentialType: flow.typ, DeletedAt: &deleted}
				store.tpls[4] = &domain.Template{ID: 4, CredentialType: credential.TypeCodexPAT, DeletedAt: &deleted}
				store.groups[8] = &domain.Group{ID: 8, DeletedAt: &deleted}
				// 管理员未指定 owner，供应商不是私池主人：都不能绑定。
				private := seedPrivateProxy(t, seed, 42, "private")
				for _, tc := range []struct {
					name              string
					tpl, group        int64
					proxy             *int64
					want              error
					templates, groups int
				}{
					{"no template ID", 0, 7, nil, ErrInvalidInput, 0, 0},
					{"missing template", 99, 7, nil, ErrNotFound, 1, 0},
					{"deleted template", 3, 7, nil, ErrNotFound, 1, 0},
					{"deletion before type", 4, 7, nil, ErrNotFound, 1, 0},
					{"live wrong type before group", 2, 8, nil, ErrInvalidInput, 1, 0},
					{"missing group", 1, 99, nil, ErrNotFound, 1, 1},
					{"deleted group", 1, 8, nil, ErrNotFound, 1, 1},
					{"group before proxy", 1, 8, new(int64(-1)), ErrNotFound, 1, 1},
					{"private proxy", 1, 7, &private, ErrNotFound, 1, 1},
					{"live targets", 1, 7, nil, nil, 1, 1},
				} {
					t.Run(tc.name, func(t *testing.T) {
						reads := &loginTargetReads{Store: store}
						dev := &fakeBPSLoginProvider{}
						dev.status = domain.CodexLoginPending
						siwc := &fakeSIWCProvider{pending: initial.pending, status: domain.SIWCLoginDenied}
						svc := New(Deps{Store: reads, EmailCodeStore: testEmailCodes, CodexLogin: dev, BPSLogin: dev, SIWCLogin: siwc})
						cfg := &domain.CodexImportConfig{ProxyID: tc.proxy}
						var err error
						switch flow.name {
						case "siwc-start":
							_, err = svc.StartSIWCLogin(actor.ctx, tc.tpl, &tc.group, cfg)
						case "siwc-complete":
							_, err = svc.CompleteSIWCLogin(actor.ctx, siwc.pending, "callback", tc.tpl, &tc.group, cfg)
						default:
							_, err = svc.CompleteDeviceLogin(actor.ctx, flow.device, "grant", "code", tc.tpl, &tc.group, cfg)
						}
						calls := dev.startHits + dev.pollHits + siwc.startHits + siwc.completeHits
						if tc.want != nil {
							require.Zero(t, calls, "invalid targets must not reach the login provider")
							require.Zero(t, siwc.authorizeHits)
							require.ErrorIs(t, err, tc.want)
						} else {
							require.NoError(t, err)
							require.Equal(t, 1, calls)
						}
						require.Equal(t, tc.templates, reads.templates)
						require.Equal(t, tc.groups, reads.groups)
						require.Zero(t, dev.profileHits)
						require.Empty(t, store.accs)
						require.Empty(t, store.accExts)
					})
				}
			})
		}
	}
}

// TestCompleteCodexOAuthDeviceLoginValidationBeforePoll 模板/分组校验必须**先于**
// 上游轮询：上游授权码一次性，先换码再拒绝会烧掉用户刚授权的凭据。
func TestCompleteCodexOAuthDeviceLoginValidationBeforePoll(t *testing.T) {
	ctx := context.Background()
	svc, store, provider := codexLoginFixture(t)
	provider.status = domain.CodexLoginAuthorized
	provider.tokens = &domain.CodexLoginTokens{RefreshToken: "rt", AccountID: "a", Email: "e@example.com"}

	_, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 2, nil, nil) // codex-pat 模板
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Equal(t, 0, provider.pollHits, "类型错配不得消费上游授权码")

	missing := int64(99)
	_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, &missing, nil)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, 0, provider.pollHits, "分组不存在不得消费上游授权码")
	require.Empty(t, store.accs)

	// 出口代理：与 group 同序（**轮询之前**）。不可绑 → 404 且码未消费——否则用户
	// 拿着合法的设备码被一个写错的 proxy_id 烧掉，只能重新登录。
	missingProxy := int64(4242)
	_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, &domain.CodexImportConfig{ProxyID: &missingProxy})
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, 0, provider.pollHits, "代理不可绑不得消费上游授权码")
	require.Empty(t, store.accs)

	_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "", "code", 1, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "", 1, nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput)

	bare := New(Deps{Store: newFakeStore(), EmailCodeStore: testEmailCodes})
	_, err = bare.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.ErrorIs(t, err, ErrUnavailable)
}

// TestCompleteCodexOAuthDeviceLoginTerminalStates 过期/拒绝 → 状态枚举；上游故障
// → ErrUpstream（授权码可能仍有效，前端可重试）。
func TestCompleteCodexOAuthDeviceLoginTerminalStates(t *testing.T) {
	ctx := context.Background()
	svc, store, provider := codexLoginFixture(t)

	for _, want := range []domain.CodexLoginStatus{domain.CodexLoginExpired, domain.CodexLoginDenied} {
		provider.status = want
		res, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
		require.NoError(t, err)
		require.Equal(t, want, res.Status)
		require.Empty(t, store.accs)
	}

	provider.pollErr = errors.New("network down")
	_, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
}

// TestCompleteCodexOAuthDeviceLoginImports 授权完成 → 复用导入核心（新建 imported /
// 同键 updated），并返回账号定位。
func TestCompleteCodexOAuthDeviceLoginImports(t *testing.T) {
	ctx := context.Background()
	svc, store, provider := codexLoginFixture(t)
	gid := int64(7)
	expires := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	provider.status = domain.CodexLoginAuthorized
	provider.tokens = &domain.CodexLoginTokens{
		AccessToken: "at-1", RefreshToken: "rt-1", AccountID: "acc-1", Email: "a@example.com", ExpiresAt: &expires,
	}

	proxyID, err := svc.CreateProxy(ctx, validProxyInput())
	require.NoError(t, err)

	res, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, &gid, &domain.CodexImportConfig{ProxyID: &proxyID})
	require.NoError(t, err)
	require.Equal(t, domain.CodexLoginAuthorized, res.Status)
	require.True(t, res.Imported)
	require.NotZero(t, res.AccountID)
	require.Equal(t, "a@example.com", res.AccountName, "新建账号名 = codex_email")
	require.Equal(t, "a@example.com", res.Email)
	require.Equal(t, "acc-1", res.CodexAccountID)

	binding, err := store.FindAccountExtByCodexKey(ctx, "a@example.com", "acc-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err := store.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeCodexOAuth, ext.CredentialType)
	require.Equal(t, "at-1", *ext.CodexOAuthToken)
	require.Equal(t, "rt-1", *ext.CodexOAuthRefreshToken)
	require.NotNil(t, ext.CodexOAuthExpiresAt)
	require.True(t, ext.CodexOAuthExpiresAt.Equal(expires))
	require.NotNil(t, ext.CodexIdentity)
	require.NotEmpty(t, ext.CodexIdentity.InstallationID)

	acc, err := store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	gids, err := store.GetAccountGroups(ctx, acc.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{gid}, gids, "归组沿用完成参数")
	require.Equal(t, 25, acc.MaxConcurrency, "导入面并发缺省 25")
	require.True(t, acc.Enabled, "缺省启用")
	require.Equal(t, int64(0), acc.SupplierUserID, "管理面建号归平台")
	require.NotNil(t, acc.ProxyID, "登录参数里的代理落到新建行")
	require.Equal(t, proxyID, *acc.ProxyID)

	// 同键再次完成（凭据更新路径）：updated、账号行 id 不变、身份沿用。
	provider.tokens = &domain.CodexLoginTokens{
		AccessToken: "at-2", RefreshToken: "rt-2", AccountID: "acc-1", Email: "a@example.com", ExpiresAt: &expires,
	}
	res2, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, &gid, nil)
	require.NoError(t, err)
	require.False(t, res2.Imported, "同键 → 凭据更新")
	require.Equal(t, res.AccountID, res2.AccountID)

	binding, err = store.FindAccountExtByCodexKey(ctx, "a@example.com", "acc-1", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext, err = store.GetAccountExt(ctx, binding.AccountID)
	require.NoError(t, err)
	require.Equal(t, "at-2", *ext.CodexOAuthToken)
	acc, err = store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.NotNil(t, acc.ProxyID, "凭据更新不得动代理绑定")
	require.Equal(t, proxyID, *acc.ProxyID, "凭据更新不得动代理绑定")
}

// TestCompleteCodexOAuthDeviceLoginSupplierScope 供应商面完成：账号归属 = JWT 本人
// （作用域经 ctx 注入；无服务端会话，因此不存在跨用户越权面）。
func TestCompleteCodexOAuthDeviceLoginSupplierScope(t *testing.T) {
	svc, store, provider := codexLoginFixture(t)
	provider.status = domain.CodexLoginAuthorized
	provider.tokens = &domain.CodexLoginTokens{AccessToken: "at", RefreshToken: "rt", AccountID: "acc", Email: "s@example.com"}

	ctx := domain.WithAccountScope(context.Background(), domain.SupplierAccountScope(42))
	res, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.NoError(t, err)
	require.Equal(t, domain.CodexLoginAuthorized, res.Status)

	ext, err := store.FindAccountExtByCodexKey(ctx, "s@example.com", "acc", credential.TypeCodexOAuth)
	require.NoError(t, err)
	acc, err := store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, int64(42), acc.SupplierUserID, "供应商面落库归属恒本人")
}

// TestCompleteCodexOAuthDeviceLoginRejectsIncompleteTokens 设备码登录必须走与批量
// 导入**同一个**行校验：缺 token/refresh/account id 时既不新建账号，也**不得**
// 把既有账号的有效 refresh token 覆盖为空（凭据破坏）。
func TestCompleteCodexOAuthDeviceLoginRejectsIncompleteTokens(t *testing.T) {
	ctx := context.Background()
	svc, store, provider := codexLoginFixture(t)
	tplID := int64(1)

	// 先用批量导入路径预置一个可用账号（RT=rt-good）。
	_, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{{
		CodexEmail: "a@example.com", CodexAccountID: "acc-1",
		CodexOAuthToken: "at-good", CodexOAuthRefreshToken: "rt-good",
	}}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)

	provider.status = domain.CodexLoginAuthorized
	cases := map[string]*domain.CodexLoginTokens{
		"missing refresh": {AccessToken: "at-new", AccountID: "acc-1", Email: "a@example.com"},
		"missing access":  {RefreshToken: "rt-new", AccountID: "acc-1", Email: "a@example.com"},
		"missing account id": {
			AccessToken: "at-new", RefreshToken: "rt-new", Email: "a@example.com",
		},
		"invalid email": {AccessToken: "at-new", RefreshToken: "rt-new", AccountID: "acc-1", Email: "not-an-email"},
		"nil bundle":    nil,
	}
	for name, tokens := range cases {
		provider.tokens = tokens
		_, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
		require.ErrorIs(t, err, ErrUpstream, name)

		binding, err := store.FindAccountExtByCodexKey(ctx, "a@example.com", "acc-1", credential.TypeCodexOAuth)
		require.NoError(t, err)
		ext, err := store.GetAccountExt(ctx, binding.AccountID)
		require.NoError(t, err, name)
		require.Equal(t, "at-good", *ext.CodexOAuthToken, name+": 既有凭据不得被覆盖")
		require.Equal(t, "rt-good", *ext.CodexOAuthRefreshToken, name+": 有效 RT 不得被空值覆盖")
	}
	require.Len(t, store.accs, 1, "校验失败不得新建账号")
}

// TestCompleteCodexOAuthDeviceLoginSupplierReload 供应商面完成登录后必须触发财务
// 视图换代（§4.6.3 发布屏障与写核心同源）；管理面不触发。
func TestCompleteCodexOAuthDeviceLoginSupplierReload(t *testing.T) {
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	provider := &fakeCodexLoginProvider{status: domain.CodexLoginAuthorized}
	reload := &fakeSupplierViewReloader{}
	svc := New(Deps{Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, CodexLogin: provider, SupplierViewReload: reload})

	provider.tokens = &domain.CodexLoginTokens{AccessToken: "at", RefreshToken: "rt", AccountID: "acc-1", Email: "a@example.com"}
	_, err := svc.CompleteDeviceLogin(context.Background(), domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.NoError(t, err)
	require.Zero(t, reload.calls, "管理面不触发供应商视图换代")

	supplierCtx := domain.WithAccountScope(context.Background(), domain.SupplierAccountScope(42))
	provider.tokens = &domain.CodexLoginTokens{AccessToken: "at2", RefreshToken: "rt2", AccountID: "acc-2", Email: "s@example.com"}
	_, err = svc.CompleteDeviceLogin(supplierCtx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, reload.calls, "供应商面完成登录须触发财务视图换代")
}

// TestCompleteCodexOAuthDeviceLoginMissingClaims 缺邮箱/账号标识 → 登录成功但无法
// 建号：loud 失败，不落半成品账号。
func TestCompleteCodexOAuthDeviceLoginMissingClaims(t *testing.T) {
	svc, store, provider := codexLoginFixture(t)
	provider.status = domain.CodexLoginAuthorized
	provider.tokens = &domain.CodexLoginTokens{AccessToken: "at", RefreshToken: "rt", AccountID: "acc-1"}

	_, err := svc.CompleteDeviceLogin(context.Background(), domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
	require.Empty(t, store.accs, "缺 claims 不得落账号")
	require.Empty(t, store.accExts)

	provider.tokens = nil
	_, err = svc.CompleteDeviceLogin(context.Background(), domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.ErrorIs(t, err, ErrUpstream)
}

// errTxStore 写事务故障注入（Store 其余方法沿用 fakeStore）。
type errTxStore struct {
	*fakeStore
	calls int
	err   error
}

func (s *errTxStore) WithAccountTx(ctx context.Context, _ func(repository.TxStore) error) error {
	s.calls++
	return s.err
}

// TestCompleteCodexOAuthDeviceLoginRowErrorClassification 行级落库失败要区分
// **冲突**（跨类型同键——可操作，409）与**存储故障**（500，不披露存储细节）：上游
// 授权码已被消费，两者都要求重新登录，但状态码不能折叠成一个。
// （软删同键不在此列：它是"重新接管"，落库成功并重建账号——见下一个用例。）
func TestCompleteCodexOAuthDeviceLoginRowErrorClassification(t *testing.T) {
	ctx := context.Background()
	provider := &fakeCodexLoginProvider{status: domain.CodexLoginAuthorized,
		tokens: &domain.CodexLoginTokens{AccessToken: "at", RefreshToken: "rt", AccountID: "acc-c", Email: "c@example.com"}}

	// 冲突面：同键已存在**不同类型**的账号（codex-pat）⇒ oauth 登录行级 failed。
	conflictStore := newFakeStore()
	conflictStore.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	conflictStore.tpls[2] = &domain.Template{ID: 2, Name: "pat", CredentialType: credential.TypeCodexPAT}
	conflictSvc := New(Deps{Store: conflictStore, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, CodexLogin: provider})
	patTpl := int64(2)
	_, err := conflictSvc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{
		{CodexEmail: "c@example.com", CodexAccountID: "acc-c", CodexPATKey: "pat-1"},
	}, &patTpl, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	_, err = conflictSvc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.ErrorIs(t, err, ErrConflict, "跨类型同键是可操作冲突：%v", err)
	require.NotContains(t, err.Error(), "db down")

	// 存储故障 → 非冲突（500 语义；原文不进入日志或响应）。
	broken := newFakeStore()
	broken.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	for _, failure := range []error{errors.New("db down"), repository.ErrNotFound, repository.ErrInvalidInput} {
		brokenStore := &errTxStore{fakeStore: broken, err: failure}
		brokenSvc := New(Deps{Store: brokenStore, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, CodexLogin: provider})
		_, err = brokenSvc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrConflict, "only a confirmed loss of a write precondition is a conflict")
		require.Equal(t, 1, brokenStore.calls)
		require.NotContains(t, err.Error(), failure.Error())
		w := httptest.NewRecorder()
		httpface.WriteServiceErr(w, err)
		require.Equal(t, 500, w.Code)
		require.JSONEq(t, `{"error":"internal error"}`, w.Body.String())
	}
}

// TestCompleteCodexOAuthDeviceLoginRestoresSoftDeletedAccount 软删同键再登录 =
// 重新接管：落库成功（不是 409）并重建账号、换上新凭据。设备码登录与批量导入
// 共用落库核心，故软删语义只有一份（两条入口分叉才是缺陷）。
func TestCompleteCodexOAuthDeviceLoginRestoresSoftDeletedAccount(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	provider := &fakeCodexLoginProvider{status: domain.CodexLoginAuthorized,
		tokens: &domain.CodexLoginTokens{AccessToken: "at-1", RefreshToken: "rt-1", AccountID: "acc-r", Email: "r@example.com"}}
	svc := New(Deps{Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, CodexLogin: provider})

	res, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.NoError(t, err)
	require.True(t, res.Imported)
	ext, err := store.FindAccountExtByCodexKey(ctx, "r@example.com", "acc-r", credential.TypeCodexOAuth)
	require.NoError(t, err)
	now := getFixedTime()
	store.mu.Lock()
	store.accs[ext.AccountID].DeletedAt = &now
	store.mu.Unlock()

	provider.tokens = &domain.CodexLoginTokens{AccessToken: "at-2", RefreshToken: "rt-2", AccountID: "acc-r", Email: "r@example.com"}
	res, err = svc.CompleteDeviceLogin(ctx, domain.DeviceLoginCodex, "auth-1", "code", 1, nil, nil)
	require.NoError(t, err, "软删同键是重新接管，不是冲突")
	require.True(t, res.Imported)
	require.NotEqual(t, ext.AccountID, res.AccountID)

	acc, err := store.GetAccount(ctx, ext.AccountID)
	require.NoError(t, err)
	require.Equal(t, &now, acc.DeletedAt)
	bindingExt2, err := store.FindAccountExtByCodexKey(ctx, "r@example.com", "acc-r", credential.TypeCodexOAuth)
	require.NoError(t, err)
	ext2, err := store.GetAccountExt(ctx, bindingExt2.AccountID)
	require.NoError(t, err)
	require.Equal(t, "at-2", *ext2.CodexOAuthToken, "凭据已换新")
}

// TestBPSLoginCoexistsWithCodexAccountForSameUpstreamIdentity 同一个 ChatGPT
// 账号已经作为 codex-oauth 存在时，BPS 登录必须新建独立的 BPS 账号，而不是以
// 「凭据类型不匹配」失败。BPS 与 Codex 是两个独立 provider（不同 endpoint、
// 配额、device profile），同一上游身份在两边各一行是合法状态；Codex 内部
// oauth/pat 仍互斥（见 ext_codex_import_test.go 的跨类型用例）。
func TestBPSLoginCoexistsWithCodexAccountForSameUpstreamIdentity(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.tpls[1] = &domain.Template{ID: 1, Name: "codex", CredentialType: credential.TypeCodexOAuth}
	store.tpls[3] = &domain.Template{ID: 3, Name: "bps", CredentialType: credential.TypeBPS}
	svc := New(Deps{
		Store: store, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes,
		BPSLogin: &fakeBPSLoginProvider{fakeCodexLoginProvider: fakeCodexLoginProvider{
			status: domain.CodexLoginAuthorized,
			tokens: &domain.CodexLoginTokens{
				Email: "same@example.com", AccountID: "acct-shared",
				AccessToken: "at-bps", RefreshToken: "rt-bps",
			},
			code: domain.CodexDeviceCode{AuthID: "auth-1", UserCode: "code"},
		}},
	})

	tplID := int64(1)
	codex, err := svc.ImportCodexOAuthAccounts(ctx, []domain.CodexOAuthImportItem{{
		CodexEmail: "same@example.com", CodexAccountID: "acct-shared",
		CodexOAuthToken: "at-codex", CodexOAuthRefreshToken: "rt-codex",
	}}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, codex.Imported)

	res, err := svc.CompleteDeviceLogin(ctx, domain.DeviceLoginBPS, "auth-1", "code", 3, nil, nil)
	require.NoError(t, err, "同一上游身份不得阻塞 BPS 登录")
	require.Equal(t, domain.CodexLoginAuthorized, res.Status)
	require.True(t, res.Imported, "BPS 必须新建独立账号行")

	bindingCodexExt, err := store.FindAccountExtByCodexKey(ctx, "same@example.com", "acct-shared", credential.TypeCodexOAuth)
	require.NoError(t, err)
	codexExt, err := store.GetAccountExt(ctx, bindingCodexExt.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeCodexOAuth, codexExt.CredentialType)
	require.Equal(t, "at-codex", *codexExt.CodexOAuthToken, "Codex 行凭据零触碰")

	bindingBpsExt, err := store.FindAccountExtByCodexKey(ctx, "same@example.com", "acct-shared", credential.TypeBPS)
	require.NoError(t, err)
	bpsExt, err := store.GetAccountExt(ctx, bindingBpsExt.AccountID)
	require.NoError(t, err)
	require.Equal(t, credential.TypeBPS, bpsExt.CredentialType)
	require.Equal(t, "at-bps", *bpsExt.CodexOAuthToken)
	require.NotEqual(t, codexExt.AccountID, bpsExt.AccountID, "两个 provider 各自独立账号行")
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/settingssnap"
)

// 人机验证（CAPTCHA）用户面测试：AC-2（逐字 body）/AC-3（五面全覆盖）/
// AC-3b（既有 429 不受影响）/AC-9（公开挑战）/AC-10（forgot-password 特例）。
//
// 落点说明：spec 的清单写的是 `internal/handler/user/captcha_test.go`，但 AC 要求
// **复用根包 fakestore**（`internal/handler/fakestore_test.go` 是 package handler 的
// 测试私有类型，跨包不可见），而 `internal/handler/user` 的包名是 user。两者不可
// 兼得 ⇒ 用例放在根包（与 user_endpoints_test.go/email_roundtrip_test.go 同处，
// 库里所有 /api/user 面的 handler 级用例都在这里），文件为
// `internal/handler/user_captcha_test.go`。被测实现仍在 `user/captcha.go`。

const (
	captchaTestProviderName = "stub"
	captchaTestSiteKey      = "site-key-public"
	captchaTestSecret       = "secret-key-private"
	captchaValidTokenPrefix = "ok:"
)

// stubCaptchaProvider 假 provider：**回显 action**（token = "ok:<purpose>" ⇒ 返回
// purpose）——这样"有效 token 放行"与"action 不符"都能造，不需要跳过任何校验
// （X6：生产与测试共用同一条 Verify 路径，假服务只改响应内容）。
type stubCaptchaProvider struct {
	name  string
	mu    sync.Mutex
	calls int
	err   error
}

func (p *stubCaptchaProvider) Name() string { return p.name }

func (p *stubCaptchaProvider) TokenValidity() time.Duration { return 5 * time.Minute }

func (p *stubCaptchaProvider) Verify(_ context.Context, _ string, token domain.CaptchaToken) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return "", p.err
	}
	s := string(token)
	if !strings.HasPrefix(s, captchaValidTokenPrefix) {
		return "", nil // 未识别的 token ⇒ action 空 ⇒ 上层判不符（400）
	}
	s = strings.TrimPrefix(s, captchaValidTokenPrefix)
	// "ok:<action>#<nonce>"：nonce 只用来让同一 purpose 的两个 token 不同
	//（一次性消费会让完全相同的 token 第二次 400）。
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	return s, nil
}

func (p *stubCaptchaProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// stubCaptchaTokens 一次性消费假实现（同一 sha 第二次 false）。
type stubCaptchaTokens struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newStubCaptchaTokens() *stubCaptchaTokens {
	return &stubCaptchaTokens{seen: make(map[string]bool)}
}

func (s *stubCaptchaTokens) ConsumeCaptchaToken(_ context.Context, tokenSHA256 string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[tokenSHA256] {
		return false, nil
	}
	s.seen[tokenSHA256] = true
	return true, nil
}

// captchaPages 只开指定面。
func captchaPages(ps ...domain.CaptchaPurpose) domain.CaptchaPageSwitches {
	var s domain.CaptchaPageSwitches
	for _, p := range ps {
		switch p {
		case domain.CaptchaPurposeRegister:
			s.Register = true
		case domain.CaptchaPurposeRegisterCode:
			s.RegisterCode = true
		case domain.CaptchaPurposeLogin:
			s.Login = true
		case domain.CaptchaPurposeForgotPassword:
			s.ForgotPassword = true
		case domain.CaptchaPurposeResetPassword:
			s.ResetPassword = true
		}
	}
	return s
}

func captchaSettingValue(t *testing.T, sitekey, secret string, pages domain.CaptchaPageSwitches) string {
	t.Helper()
	raw, err := domain.MarshalCaptchaConfig(&domain.CaptchaConfig{
		Provider: captchaTestProviderName, SiteKey: sitekey, SecretKey: secret, Pages: pages,
	})
	require.NoError(t, err)
	return raw
}

// newCaptchaTestUserRouter 真实 svc + fake store + 真实 Issuer + 假 provider/假
// token store 的 /api/user 路由（与 newTestUserRouterWithFeatures 同序装配，
// 只是多注入 captcha 两个依赖）。
func newCaptchaTestUserRouter(t *testing.T) (do func(method, path, body, token string) *httptest.ResponseRecorder, store *fakeStore, svc *service.Service) {
	t.Helper()
	do, store, svc, _ = newCaptchaTestUserRouterWithProvider(t)
	return do, store, svc
}

// newCaptchaTestUserRouterWithProvider 同上，额外返回假 provider（"是否出站"的
// 唯一可观测面：AC-1 要求全关时调用计数为 0）。
func newCaptchaTestUserRouterWithProvider(t *testing.T) (do func(method, path, body, token string) *httptest.ResponseRecorder, store *fakeStore, svc *service.Service, prov *stubCaptchaProvider) {
	t.Helper()
	store = newFakeStore()
	snap := settingssnap.New(store, nil)
	mw := service.NewMailWorker(service.MailDeps{Settings: snap, Templates: store})
	prov = &stubCaptchaProvider{name: captchaTestProviderName}
	svc = service.New(service.Deps{
		Store:            store,
		Scheduler:        fakeSched{},
		Invalidate:       service.NopInvalidator{},
		EmailCodeStore:   store,
		CaptchaTokens:    newStubCaptchaTokens(),
		CaptchaProviders: []domain.CaptchaProvider{prov},
		MailEnqueue:      mw,
		SettingsSnapshot: snap,
	})
	require.NoError(t, mw.Start(t.Context()))
	t.Cleanup(func() { _ = mw.Close(context.Background()) })
	iss := auth.NewIssuer("test-secret")
	router := userapi.Router(svc, iss, fakeUserStatus{store: store}, nil, nil, userapi.Features{})
	do = func(method, path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	return do, store, svc, prov
}

// enableCaptcha 经写面（UpdateSetting）开启指定面——顺带证明写面校验放行合法配置。
func enableCaptcha(t *testing.T, svc *service.Service, ps ...domain.CaptchaPurpose) {
	t.Helper()
	_, err := svc.UpdateSetting(t.Context(), domain.CaptchaSetting,
		captchaSettingValue(t, captchaTestSiteKey, captchaTestSecret, captchaPages(ps...)))
	require.NoError(t, err)
}

// setHandlerMailSettings 打开"邮箱验证码"链（signup_enabled + register_verification
// + 完整 SMTP 字段）。register-code 的 captcha 闸门在 validEmail 之后，
// 而 validEmail 之前有 register_verification 前置——不开这条链就永远走不到闸门。
// 同时这套值让 UpdateSetting 的 mail 跨字段校验通过（verif=on 要求 enabled+host+from）。
// 直接落 fake store 再重载：与既有 email_roundtrip_test.go 同一手法。**不发信**：
// 用例命中的是限频分支，不触达 SMTP。
func setHandlerMailSettings(t *testing.T, store *fakeStore, svc *service.Service) {
	t.Helper()
	store.settings["signup_enabled"] = &domain.Setting{Key: "signup_enabled", Type: domain.SettingTypeSwitch, Value: "true"}
	store.settings["mail.enabled"] = &domain.Setting{Key: "mail.enabled", Type: domain.SettingTypeSwitch, Value: "true"}
	store.settings["mail.register_verification"] = &domain.Setting{Key: "mail.register_verification", Type: domain.SettingTypeSwitch, Value: "true"}
	store.settings["mail.smtp_host"] = &domain.Setting{Key: "mail.smtp_host", Type: domain.SettingTypeString, Value: "127.0.0.1"}
	store.settings["mail.smtp_port"] = &domain.Setting{Key: "mail.smtp_port", Type: domain.SettingTypeNumber, Value: "2525"}
	store.settings["mail.from_address"] = &domain.Setting{Key: "mail.from_address", Type: domain.SettingTypeString, Value: "from@example.com"}
	store.settings["mail.tls"] = &domain.Setting{Key: "mail.tls", Type: domain.SettingTypeString, Value: "none"}
	require.NoError(t, svc.ReloadSettings(t.Context()))
}

// --- AC-9：公开挑战 ---

// TestGetUserAuthCaptcha 未登录可达；只回公开量；不可用时 provider 空。
func TestGetUserAuthCaptcha(t *testing.T) {
	do, store, svc := newCaptchaTestUserRouter(t)

	// 1) 全关：仍 200（K1：浏览器要能问"这一面要不要验证"），但不可用。
	rec := do(http.MethodGet, "/api/user/auth/captcha", "", "")
	require.Equal(t, http.StatusOK, rec.Code, "未登录必须可达：%s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "secret", "响应不得含 secret 字段")
	var ch userapi.CaptchaChallenge
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ch))
	require.False(t, ch.Available)
	require.Equal(t, "", ch.Provider)
	require.Equal(t, "", ch.Sitekey)

	// 2) 开启 login：available + provider + sitekey（secret 绝不出现在 body 里）。
	enableCaptcha(t, svc, domain.CaptchaPurposeLogin)
	rec = do(http.MethodGet, "/api/user/auth/captcha", "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), captchaTestSecret, "sitekey 是公开量、secret 不是")
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ch))
	require.True(t, ch.Available)
	require.Equal(t, captchaTestProviderName, ch.Provider)
	require.Equal(t, captchaTestSiteKey, ch.Sitekey)
	require.True(t, ch.Pages.Login)
	require.False(t, ch.Pages.ForgotPassword)

	// 3) 面开着但凭据空（sitekey == secret_key == ""，AC-9 的逐字判据）：available=false
	//    且 provider 空。写面会拦这种保存，这里直接落库 + 重载模拟历史行/DB 直改。
	_, err := store.SetSetting(t.Context(), domain.CaptchaSetting, domain.SettingTypeString,
		captchaSettingValue(t, "", "", captchaPages(domain.CaptchaPurposeLogin)))
	require.NoError(t, err)
	require.NoError(t, svc.ReloadSettings(t.Context()))
	rec = do(http.MethodGet, "/api/user/auth/captcha", "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ch))
	require.False(t, ch.Available, "凭据不全 ⇒ 不可用")
	require.Equal(t, "", ch.Provider)
	require.Equal(t, "", ch.Sitekey)
	require.True(t, ch.Pages.Login, "pages 如实反映配置（前端据此渲染 misconfigured）")
}

// TestPublicPaths 公开面（含 captcha 挑战）不带 Authorization 也不 401；受保护面照旧。
func TestPublicPaths(t *testing.T) {
	do, _, svc := newCaptchaTestUserRouter(t)

	rec := do(http.MethodGet, "/api/user/auth/captcha", "", "")
	require.Equal(t, http.StatusOK, rec.Code, "captcha 挑战必须是 publicPath：%s", rec.Body.String())

	rec = do(http.MethodPost, "/api/user/auth/register", `{"email":"public@example.com","password":"pass1234"}`, "")
	require.Equal(t, http.StatusOK, rec.Code, "register 仍是公开面：%s", rec.Body.String())

	// 受保护面：没有 JWT ⇒ 401（证明上面的 200 真的来自 publicPaths 而不是"全放行"）。
	rec = do(http.MethodGet, "/api/user/auth/me", "", "")
	require.Equal(t, http.StatusUnauthorized, rec.Code, "受保护面不得因 captcha 端点而放宽")

	// 开启 captcha 后公开面依旧可达（公开量不需要人机验证）。
	enableCaptcha(t, svc, domain.CaptchaPurposeLogin)
	rec = do(http.MethodGet, "/api/user/auth/captcha", "", "")
	require.Equal(t, http.StatusOK, rec.Code)
}

// --- AC-2 / AC-3 / AC-3b：五个面各自的闸门 ---

// TestGetUserAuthCaptchaGate 五个接线点的 handler 级覆盖：逐面开启 ⇒ 只有该面被拦；
// login 的 400 body 逐字断言；只开 login 时 register-code 的既有 429 不变。
func TestGetUserAuthCaptchaGate(t *testing.T) {
	do, store, svc := newCaptchaTestUserRouter(t)

	// 先在 captcha 关闭态注册一个用户（后面 login 用）。
	rec := do(http.MethodPost, "/api/user/auth/register", `{"email":"u@example.com","password":"pass1234"}`, "")
	require.Equal(t, http.StatusOK, rec.Code, "captcha 关闭时注册照旧：%s", rec.Body.String())

	t.Run("login without token is 400 with exact body", func(t *testing.T) {
		enableCaptcha(t, svc, domain.CaptchaPurposeLogin)
		rec := do(http.MethodPost, "/api/user/auth/login", `{"email":"u@example.com","password":"pass1234"}`, "")
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Equal(t, "{\"error\":\"service: captcha verification failed\"}\n", rec.Body.String(),
			"AC-2：必须用 serviceerr 的文案，不是 domain 的")
	})

	t.Run("login with valid token is 200", func(t *testing.T) {
		enableCaptcha(t, svc, domain.CaptchaPurposeLogin)
		rec := do(http.MethodPost, "/api/user/auth/login",
			`{"email":"u@example.com","password":"pass1234","captcha_token":"ok:login"}`, "")
		require.Equal(t, http.StatusOK, rec.Code, "有效 token 放行：%s", rec.Body.String())
	})

	t.Run("per page isolation", func(t *testing.T) {
		// 每个面单独开启：只有它的端点报 captcha 400，其余端点维持既有行为
		// （既有行为本身的错误文案里不含 captcha，故用"是否出现 captcha 文案"判定）。
		//
		// 先把邮箱验证码链打开（register-code 在 validEmail 之后还有
		// `mail.register_verification` 前置；不开就根本走不到 captcha 闸门）。这组
		// settings 也让 UpdateSetting 的 mail 跨字段校验通过。
		setHandlerMailSettings(t, store, svc)
		type endpoint struct {
			name string
			path string
			body string
		}
		endpoints := []endpoint{
			{"register", "/api/user/auth/register", `{"email":"iso-reg@example.com","password":"pass1234"}`},
			{"register_code", "/api/user/auth/register-code", `{"email":"iso-rc@example.com"}`},
			{"login", "/api/user/auth/login", `{"email":"u@example.com","password":"pass1234"}`},
			{"forgot_password", "/api/user/auth/forgot-password", `{"email":"iso-fp@example.com"}`},
			{"reset_password", "/api/user/auth/reset-password", `{"email":"iso-rp@example.com","code":"123456","new_password":"newpass123"}`},
		}
		purposes := map[string]domain.CaptchaPurpose{
			"register":        domain.CaptchaPurposeRegister,
			"register_code":   domain.CaptchaPurposeRegisterCode,
			"login":           domain.CaptchaPurposeLogin,
			"forgot_password": domain.CaptchaPurposeForgotPassword,
			"reset_password":  domain.CaptchaPurposeResetPassword,
		}
		for _, on := range endpoints {
			enableCaptcha(t, svc, purposes[on.name])
			for _, ep := range endpoints {
				rec := do(http.MethodPost, ep.path, ep.body, "")
				gotCaptcha := strings.Contains(rec.Body.String(), "captcha verification failed")
				if ep.name == on.name {
					require.True(t, gotCaptcha, "开启 %s 后该面必须被拦（got %d: %s）", on.name, rec.Code, rec.Body.String())
					require.Equal(t, http.StatusBadRequest, rec.Code)
				} else {
					require.False(t, gotCaptcha, "只开 %s 时 %s 不得被 captcha 拦（%s）", on.name, ep.name, rec.Body.String())
				}
			}
		}
	})

	t.Run("register-code 429 unchanged when only login is gated", func(t *testing.T) {
		// 既有顺序不动：signup_enabled → register_verification → validEmail → captcha
		// → 查重 → 限频。预置一条"刚刚发过"的验证码行 ⇒ 直接命中 429（不需要 SMTP）。
		setHandlerMailSettings(t, store, svc)
		_, err := store.UpsertEmailCode(t.Context(), "rl@example.com", string(domain.EmailCodeRegister), "sha", time.Now().Add(10*time.Minute))
		require.NoError(t, err)
		enableCaptcha(t, svc, domain.CaptchaPurposeLogin)

		rec := do(http.MethodPost, "/api/user/auth/register-code", `{"email":"rl@example.com"}`, "")
		require.Equal(t, http.StatusTooManyRequests, rec.Code,
			"只开 login 时 register-code 的既有 429 必须仍是 429：%s", rec.Body.String())
	})
}

// --- AC-1：面全关时五个端点行为与基线零差异，且不出站 ---

// TestGetUserAuthCaptchaDisabledEndpointsUnchanged AC-1：captcha 全关时，五端点在
// 六种既有场景下的 (状态码, body) 与 `6bcef736` 逐项一致，且**假 siteverify 调用
// 计数 == 0**（R4："不新增错误、不新增延迟、不新增依赖"）。
//
// 六种场景的期望值来自 baseline 的既有断言（email_roundtrip_test.go /
// user_endpoints_test.go / 本次基线探针），不是"跑一遍记下结果"：
// 未开 signup=403 / 已注册=409、200 / 空 email 的 login=**401**（新增参数校验就会
// 变 400）/ 空密码=400 / code 错=400 code invalid / mail 未配=500。
func TestGetUserAuthCaptchaDisabledEndpointsUnchanged(t *testing.T) {
	type scenario struct {
		name    string
		prepare func(t *testing.T, store *fakeStore, svc *service.Service)
		method  string
		path    string
		body    string
		status  int
		bodyHas string
	}
	offSignup := func(t *testing.T, store *fakeStore, svc *service.Service) {
		store.settings["signup_enabled"] = &domain.Setting{Key: "signup_enabled", Type: domain.SettingTypeSwitch, Value: "false"}
		require.NoError(t, svc.ReloadSettings(t.Context()))
	}
	verifOnMailOff := func(t *testing.T, store *fakeStore, svc *service.Service) {
		// 只能直写：写面会拦"verif 开但 mail 未配"的组合（既有 fail-fast）。
		store.settings["mail.register_verification"] = &domain.Setting{Key: "mail.register_verification", Type: domain.SettingTypeSwitch, Value: "true"}
		require.NoError(t, svc.ReloadSettings(t.Context()))
	}
	cases := []scenario{
		{name: "signup disabled register", prepare: offSignup, method: http.MethodPost,
			path: "/api/user/auth/register", body: `{"email":"a@example.com","password":"pass1234"}`,
			status: http.StatusForbidden, bodyHas: "signup disabled"},
		{name: "signup disabled register-code", prepare: offSignup, method: http.MethodPost,
			path: "/api/user/auth/register-code", body: `{"email":"a@example.com"}`,
			status: http.StatusForbidden, bodyHas: "signup disabled"},
		{name: "already registered", path: "/api/user/auth/register", method: http.MethodPost,
			body: `{"email":"a@example.com","password":"pass1234"}`, status: http.StatusConflict,
			bodyHas: "email already registered",
			prepare: func(t *testing.T, store *fakeStore, svc *service.Service) {
				_, err := store.CreateUser(t.Context(), &domain.User{Email: "a@example.com", PasswordHash: "h", Role: domain.RoleUser, Status: domain.UserStatusActive})
				require.NoError(t, err)
			}},
		{name: "empty email login stays 401", method: http.MethodPost,
			path: "/api/user/auth/login", body: `{"email":"","password":"x"}`,
			status: http.StatusUnauthorized, bodyHas: "invalid email or password"},
		{name: "empty password register", method: http.MethodPost,
			path: "/api/user/auth/register", body: `{"email":"b@example.com","password":""}`,
			status: http.StatusBadRequest, bodyHas: "invalid input"},
		{name: "wrong reset code", method: http.MethodPost,
			path:   "/api/user/auth/reset-password",
			body:   `{"email":"c@example.com","code":"000000","new_password":"newpass123"}`,
			status: http.StatusBadRequest, bodyHas: "code invalid"},
		{name: "mail not configured register-code", prepare: verifOnMailOff, method: http.MethodPost,
			path: "/api/user/auth/register-code", body: `{"email":"d@example.com"}`,
			status: http.StatusInternalServerError, bodyHas: "mail not configured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			do, store, svc, prov := newCaptchaTestUserRouterWithProvider(t)
			if tc.prepare != nil {
				tc.prepare(t, store, svc)
			}
			rec := do(tc.method, tc.path, tc.body, "")
			require.Equal(t, tc.status, rec.Code, "captcha 全关时必须与基线一致：%s", rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.bodyHas)
			require.Zero(t, prov.callCount(), "captcha 全关时假 siteverify 调用计数必须为 0")
		})
	}
}

// --- AC-10：forgot-password 的唯一特例 ---

// TestForgotPasswordCaptcha 关闭时恒 200；开启时 captcha 判定不被反枚举吞掉；
// 邮箱存在与否的 200 响应体**字节相同**。
func TestForgotPasswordCaptcha(t *testing.T) {
	do, store, svc := newCaptchaTestUserRouter(t)

	// 关闭态：恒 200（含不存在的邮箱）。
	rec := do(http.MethodPost, "/api/user/auth/forgot-password", `{"email":"nobody@example.com"}`, "")
	require.Equal(t, http.StatusOK, rec.Code, "关闭态恒 200：%s", rec.Body.String())
	require.Equal(t, "{\"sent\":true}\n", rec.Body.String())

	enableCaptcha(t, svc, domain.CaptchaPurposeForgotPassword)

	// 开启态 + 无 token ⇒ 400（**不被反枚举吞成 200**）。
	rec = do(http.MethodPost, "/api/user/auth/forgot-password", `{"email":"nobody@example.com"}`, "")
	require.Equal(t, http.StatusBadRequest, rec.Code, "captcha 判定不得被吞：%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "captcha verification failed")

	// 开启态 + 有效 token：存在与不存在的邮箱，响应体逐字节相同（反枚举）。
	_, err := store.CreateUser(t.Context(), &domain.User{
		Email: "exists@example.com", PasswordHash: "h", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)

	recExists := do(http.MethodPost, "/api/user/auth/forgot-password",
		`{"email":"exists@example.com","captcha_token":"ok:forgot_password#1"}`, "")
	recMissing := do(http.MethodPost, "/api/user/auth/forgot-password",
		`{"email":"missing@example.com","captcha_token":"ok:forgot_password#2"}`, "")
	require.Equal(t, http.StatusOK, recExists.Code, "有效 token + 已存在邮箱：%s", recExists.Body.String())
	require.Equal(t, http.StatusOK, recMissing.Code, "有效 token + 不存在邮箱：%s", recMissing.Body.String())
	require.Equal(t, recExists.Body.String(), recMissing.Body.String(), "反枚举：两种邮箱的响应体必须字节相同")
}

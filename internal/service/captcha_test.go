// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	captchaTestProvider = "fakecaptcha"
	captchaTestSiteKey  = "site-key-public"
	captchaTestSecret   = "secret-key-private"
	captchaTestToken    = domain.CaptchaToken("token-abc-123")
)

// --- 测试替身 ---

// fakeCaptchaProvider 可控 provider：action/err 由用例设定，记录调用次数与每次
// 收到的 (secret, token)——"传输失败不消耗 token"与"关闭态不触达 provider"都靠
// 调用计数判定。
type fakeCaptchaProvider struct {
	mu       sync.Mutex
	name     string
	validity time.Duration
	action   string
	err      error
	calls    int
	secrets  []string
	tokens   []string
}

func (p *fakeCaptchaProvider) Name() string { return p.name }

func (p *fakeCaptchaProvider) TokenValidity() time.Duration { return p.validity }

func (p *fakeCaptchaProvider) Verify(_ context.Context, secret string, token domain.CaptchaToken) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.secrets = append(p.secrets, secret)
	p.tokens = append(p.tokens, string(token))
	return p.action, p.err
}

func (p *fakeCaptchaProvider) set(action string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.action, p.err = action, err
}

func (p *fakeCaptchaProvider) stats() (calls int, secrets, tokens []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, append([]string(nil), p.secrets...), append([]string(nil), p.tokens...)
}

// fakeCaptchaTokens 一次性消费替身（真实并发语义由 verification 包用 miniredis 的
// SET NX 覆盖；这里只需要"第二次 false"与可注入故障）。
type fakeCaptchaTokens struct {
	mu       sync.Mutex
	consumed map[string]bool
	calls    int
	ttls     []time.Duration
	err      error
}

func newFakeCaptchaTokens() *fakeCaptchaTokens {
	return &fakeCaptchaTokens{consumed: make(map[string]bool)}
}

func (f *fakeCaptchaTokens) ConsumeCaptchaToken(_ context.Context, tokenSHA256 string, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.ttls = append(f.ttls, ttl)
	if f.err != nil {
		return false, f.err
	}
	if f.consumed[tokenSHA256] {
		return false, nil
	}
	f.consumed[tokenSHA256] = true
	return true, nil
}

func (f *fakeCaptchaTokens) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// failingSettingsLoader 让 settings 快照**从未成功加载**（AC-14 的注入面）。
type failingSettingsLoader struct{}

func (failingSettingsLoader) GetAllSettings(context.Context) ([]*domain.Setting, error) {
	return nil, errors.New("settings unavailable")
}

// --- 夹具 ---

type captchaHarness struct {
	svc    *Service
	store  *fakeStore
	prov   *fakeCaptchaProvider
	tokens *fakeCaptchaTokens
}

// pageSwitches 只开指定面（其余全关）；参数为空 = 全关。
func pageSwitches(ps ...domain.CaptchaPurpose) domain.CaptchaPageSwitches {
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

// captchaJSON 造 captcha 设置值（写面/读面共同的 wire 形状）。
func captchaJSON(t *testing.T, provider, sitekey, secret string, pages domain.CaptchaPageSwitches) string {
	t.Helper()
	raw, err := domain.MarshalCaptchaConfig(&domain.CaptchaConfig{
		Provider: provider, SiteKey: sitekey, SecretKey: secret, Pages: pages,
	})
	require.NoError(t, err)
	return raw
}

// newCaptchaHarness 构造真实 Service（**必须经 New**：字面量构造会撞 ensureSnap
// 的 nil 分支，AC-12 的分配断言就测到另一条路上去了）。settings 值先落 fake store，
// 由 New 内部的首载灌进快照。
func newCaptchaHarness(t *testing.T, raw string, log *logx.Logger) *captchaHarness {
	t.Helper()
	store := newFakeStore()
	if raw != "" {
		store.settings[domain.CaptchaSetting] = &domain.Setting{
			Key: domain.CaptchaSetting, Type: domain.SettingTypeString, Value: raw,
		}
	}
	prov := &fakeCaptchaProvider{name: captchaTestProvider, validity: 5 * time.Minute, action: string(domain.CaptchaPurposeLogin)}
	tokens := newFakeCaptchaTokens()
	svc := New(Deps{
		Store:            store,
		Invalidate:       NopInvalidator{},
		EmailCodeStore:   store,
		CaptchaTokens:    tokens,
		CaptchaProviders: []domain.CaptchaProvider{prov},
		Log:              log,
	})
	return &captchaHarness{svc: svc, store: store, prov: prov, tokens: tokens}
}

// enabledLoginHarness 只开 login 面的完整配置夹具。
func enabledLoginHarness(t *testing.T, log *logx.Logger) *captchaHarness {
	t.Helper()
	return newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret,
		pageSwitches(domain.CaptchaPurposeLogin)), log)
}

// captchaLog 文件日志夹具：AC-11（日志不含 token/secret）与 AC-4b（action mismatch
// 留痕）都要读原始日志。
func captchaLog(t *testing.T) (*logx.Logger, func() string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "captcha.log")
	logger, err := logx.New("info", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, logger.Close()) })
	return logger, func() string {
		require.NoError(t, logger.Sync())
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(raw)
	}
}

// --- AC-12：关闭态零分配 ---

// TestRequireCaptchaDisabledZeroAlloc 面关闭时每请求 = 1 次 atomic.Pointer.Load +
// 1 次 bool 判断后返回：**零分配、零锁、零 goroutine**（R4 的性能承诺）。
func TestRequireCaptchaDisabledZeroAlloc(t *testing.T) {
	h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret,
		pageSwitches()), nil) // 全关
	ctx := context.Background()

	allocs := testing.AllocsPerRun(100, func() {
		if err := h.svc.requireCaptcha(ctx, domain.CaptchaPurposeLogin, captchaTestToken); err != nil {
			t.Fatalf("关闭态必须放行：%v", err)
		}
	})
	require.Equal(t, 0.0, allocs, "关闭态每请求零分配（AC-12）")
	calls, _, _ := h.prov.stats()
	require.Zero(t, calls, "关闭态不得触达 provider")
	require.Zero(t, h.tokens.callCount(), "关闭态不得触达 token store")
}

// --- AC-14：快照从未成功加载 ⇒ 503 ---

// TestRequireCaptchaNilConfigFailClosed 快照加载失败 ⇒ Captcha() 为 nil ⇒ 503
// （删掉那行 nil 守卫会 panic，而其余 AC 全绿）。
func TestRequireCaptchaNilConfigFailClosed(t *testing.T) {
	store := newFakeStore()
	prov := &fakeCaptchaProvider{name: captchaTestProvider, validity: 5 * time.Minute, action: string(domain.CaptchaPurposeLogin)}
	tokens := newFakeCaptchaTokens()
	svc := New(Deps{
		Store:            store,
		Invalidate:       NopInvalidator{},
		EmailCodeStore:   store,
		CaptchaTokens:    tokens,
		CaptchaProviders: []domain.CaptchaProvider{prov},
		SettingsSnapshot: settingssnap.New(failingSettingsLoader{}, nil),
	})
	require.Nil(t, svc.ensureSnap().Captcha(), "前置：快照从未成功解析")

	err := svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
	require.ErrorIs(t, err, ErrCaptchaUnavailable)
	require.ErrorIs(t, err, serviceerr.ErrCaptchaUnavailable)

	// 公开挑战在同一状态下也必须"不可用"而不是 panic。
	challenge := svc.CaptchaChallenge()
	require.False(t, challenge.Available)
	require.Equal(t, "", challenge.Provider)
}

// --- AC-1/AC-3：五个面各自独立 ---

// TestRequireCaptchaPerPageIsolation 逐面开启：只有该面被拦，其余四面照旧放行
// （AC-3 的 service 侧半边；handler 侧的表在 internal/handler 的 handler 测试里）。
func TestRequireCaptchaPerPageIsolation(t *testing.T) {
	purposes := []domain.CaptchaPurpose{
		domain.CaptchaPurposeRegister, domain.CaptchaPurposeRegisterCode,
		domain.CaptchaPurposeLogin, domain.CaptchaPurposeForgotPassword,
		domain.CaptchaPurposeResetPassword,
	}
	for _, on := range purposes {
		h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret,
			pageSwitches(on)), nil)
		// provider 回显与 on 不符的 action，使"被拦"不可能来自 action 巧合。
		h.prov.set("some-other-action", nil)
		for _, p := range purposes {
			err := h.svc.requireCaptcha(context.Background(), p, captchaTestToken)
			if p == on {
				require.ErrorIs(t, err, ErrCaptchaRejected, "开启面 %q 必须被拦", p)
			} else {
				require.NoError(t, err, "未开启面 %q 不得受影响", p)
			}
		}
	}
}

// TestRequireCaptchaTokenShape 空 token 与超长 token 直接 400，**不发任何出站请求**
// （R-4：2048 上限；先判形状再花出站预算）。
func TestRequireCaptchaTokenShape(t *testing.T) {
	h := enabledLoginHarness(t, nil)
	long := domain.CaptchaToken(strings.Repeat("x", domain.CaptchaMaxTokenLen+1))
	for _, token := range []domain.CaptchaToken{"", long} {
		err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, token)
		require.ErrorIs(t, err, ErrCaptchaRejected)
	}
	calls, _, _ := h.prov.stats()
	require.Zero(t, calls, "形状不合法不得触达 provider")
	require.Zero(t, h.tokens.callCount(), "形状不合法不得触达 token store")
}

// --- AC-2/AC-6：哨兵映射与 fail-closed 的 body 同一性 ---

// TestRequireCaptchaRejectedMapsToUserSide provider 判 token 无效 ⇒ 400 哨兵
// （domain 的哨兵永不出现在 HTTP 响应里）。
func TestRequireCaptchaRejectedMapsToUserSide(t *testing.T) {
	h := enabledLoginHarness(t, nil)
	h.prov.set("", domain.ErrCaptchaTokenRejected)

	err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
	require.ErrorIs(t, err, ErrCaptchaRejected)
	require.NotErrorIs(t, err, domain.ErrCaptchaTokenRejected, "domain 哨兵不得透出到 service 边界")
	require.Equal(t, "service: captcha verification failed", err.Error(), "AC-2 逐字文案")
	require.Zero(t, h.tokens.callCount(), "provider 拒绝后不得消费 token")
}

// TestRequireCaptchaUnavailablePaths AC-6：所有"我方不可判定"的路径都归
// ErrCaptchaUnavailable，且**错误文案逐字相同**（⇒ HTTP body 字节相同）。
func TestRequireCaptchaUnavailablePaths(t *testing.T) {
	t.Run("provider transport error", func(t *testing.T) {
		h := enabledLoginHarness(t, nil)
		h.prov.set("", errors.New("siteverify status 500"))
		err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
		require.ErrorIs(t, err, ErrCaptchaUnavailable)
		require.Equal(t, "service: captcha unavailable", err.Error())
	})

	t.Run("token store error", func(t *testing.T) {
		h := enabledLoginHarness(t, nil)
		h.tokens.err = errors.New("redis down")
		err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
		require.ErrorIs(t, err, ErrCaptchaUnavailable)
		require.Equal(t, "service: captcha unavailable", err.Error())
	})

	t.Run("provider not registered", func(t *testing.T) {
		h := newCaptchaHarness(t, captchaJSON(t, "unknown-provider", captchaTestSiteKey, captchaTestSecret,
			pageSwitches(domain.CaptchaPurposeLogin)), nil)
		err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
		require.ErrorIs(t, err, ErrCaptchaUnavailable)
		require.Equal(t, "service: captcha unavailable", err.Error())
	})

	// 半配置（面开着但凭据缺）= 不可用。写面会拦这种保存，但 DB 直改/旧行仍可能
	// 出现——读面必须 fail-closed 而不是放行。
	for _, tc := range []struct{ name, sitekey, secret string }{
		{"missing sitekey", "", captchaTestSecret},
		{"missing secret", captchaTestSiteKey, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, tc.sitekey, tc.secret,
				pageSwitches(domain.CaptchaPurposeLogin)), nil)
			err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
			require.ErrorIs(t, err, ErrCaptchaUnavailable)
			require.Equal(t, "service: captcha unavailable", err.Error())
			calls, _, _ := h.prov.stats()
			require.Zero(t, calls, "半配置不得出站")
		})
	}
}

// --- AC-4b：action 不符 = 400 且必须留痕 ---

// TestCaptchaActionMismatch purpose=register 收到 action=login ⇒ 400 + 日志含
// "action mismatch"（日志断言同时证明它不是静默 400）。
func TestCaptchaActionMismatch(t *testing.T) {
	logger, readLog := captchaLog(t)
	h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret,
		pageSwitches(domain.CaptchaPurposeRegister)), logger)
	h.prov.set(string(domain.CaptchaPurposeLogin), nil) // 回显错误 action

	err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeRegister, captchaTestToken)
	require.ErrorIs(t, err, ErrCaptchaRejected)
	require.Zero(t, h.tokens.callCount(), "action 不符时不得消费 token（否则用户重试必然 400）")

	logged := readLog()
	require.Contains(t, logged, "captcha action mismatch")
	require.Contains(t, logged, `"purpose":"register"`)
	require.Contains(t, logged, `"action":"login"`)
	// AC-11：日志里既没有 token 也没有 secret。
	require.NotContains(t, logged, string(captchaTestToken))
	require.NotContains(t, logged, captchaTestSecret)
}

// --- AC-5：重放 ---

// TestRequireCaptchaReplay 同一 token 连续两次（假服务两次 success）⇒ 第二次 400。
func TestRequireCaptchaReplay(t *testing.T) {
	h := enabledLoginHarness(t, nil)

	require.NoError(t, h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken))
	err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
	require.ErrorIs(t, err, ErrCaptchaRejected, "重放必须 400")
	calls, _, _ := h.prov.stats()
	require.Equal(t, 2, calls, "重放仍在 provider 侧成功（最终一致），防线是 Redis 一次性消费")

	// TTL 取 provider 的 TokenValidity（K4 的边界）。
	h.tokens.mu.Lock()
	ttls := append([]time.Duration(nil), h.tokens.ttls...)
	h.tokens.mu.Unlock()
	require.Equal(t, []time.Duration{5 * time.Minute, 5 * time.Minute}, ttls)
}

// --- AC-7：传输失败不消耗 token ---

// TestRequireCaptchaTransportFailureDoesNotConsumeToken 首调 provider 500 ⇒ 503；
// 恢复后**同 token** 第二次放行。
func TestRequireCaptchaTransportFailureDoesNotConsumeToken(t *testing.T) {
	h := enabledLoginHarness(t, nil)
	h.prov.set("", errors.New("siteverify status 500"))

	first := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
	require.ErrorIs(t, first, ErrCaptchaUnavailable)
	require.Zero(t, h.tokens.callCount(), "传输失败不得消耗 token")

	h.prov.set(string(domain.CaptchaPurposeLogin), nil)
	second := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
	require.NoError(t, second, "provider 恢复后同 token 必须可用（没被消耗）")
}

// --- AC-11：日志隐私（运输失败路径也含 secret 展开） ---

// TestRequireCaptchaLogPrivacy 传输失败路径打 Warn：字段只有 purpose/provider/err，
// 绝不含 token 或 secret。
func TestRequireCaptchaLogPrivacy(t *testing.T) {
	logger, readLog := captchaLog(t)
	h := enabledLoginHarness(t, logger)
	h.prov.set("", errors.New("dial tcp: connection refused"))

	err := h.svc.requireCaptcha(context.Background(), domain.CaptchaPurposeLogin, captchaTestToken)
	require.ErrorIs(t, err, ErrCaptchaUnavailable)

	// provider 确实收到了 secret（否则下面的"日志不含 secret"是空断言）。
	_, secrets, tokens := h.prov.stats()
	require.Equal(t, []string{captchaTestSecret}, secrets)
	require.Equal(t, []string{string(captchaTestToken)}, tokens)

	logged := readLog()
	require.Contains(t, logged, "captcha verify failed")
	require.NotContains(t, logged, captchaTestSecret, "日志不得含 secret")
	require.NotContains(t, logged, string(captchaTestToken), "日志不得含 token")
}

// --- 哨兵别名链 ---

// TestCaptchaSentinelAlias 哨兵必须是**别名链**（同一 error 值），不是各包独立
// errors.New：否则 httpface 的 errors.Is 全断 ⇒ 客户端拿 500 而不是 400/503。
func TestCaptchaSentinelAlias(t *testing.T) {
	require.Same(t, serviceerr.ErrCaptchaRejected, ErrCaptchaRejected,
		"service.ErrCaptchaRejected 必须是 serviceerr.ErrCaptchaRejected 的别名")
	require.Same(t, serviceerr.ErrCaptchaUnavailable, ErrCaptchaUnavailable)
	require.NotSame(t, error(serviceerr.ErrCaptchaRejected), error(domain.ErrCaptchaTokenRejected),
		"provider 哨兵与 HTTP 哨兵必须是两个值（前者永不进响应）")

	// 别名链的**可判定性**：包一层仍然命中（%w 包装是既有惯例）。
	wrapped := errors.Join(ErrCaptchaRejected)
	require.ErrorIs(t, wrapped, serviceerr.ErrCaptchaRejected)
	require.ErrorIs(t, wrapped, ErrCaptchaRejected)
	require.Equal(t, "service: captcha verification failed", serviceerr.ErrCaptchaRejected.Error())
	require.Equal(t, "service: captcha unavailable", serviceerr.ErrCaptchaUnavailable.Error())
	require.Equal(t, "captcha token rejected", domain.ErrCaptchaTokenRejected.Error())
}

// --- AC-8：保存期校验 ---

// TestUpdateSettingCaptcha 写面校验：任一面开启时 provider 必须已注册、sitekey /
// secret_key 非空（400 且 body 带字段名）；全关态放行；JSON 残破 400；落库值为
// canonical 字节。
func TestUpdateSettingCaptcha(t *testing.T) {
	h := enabledLoginHarness(t, nil)
	ctx := context.Background()

	// 1) 开启面但 provider 不存在 ⇒ 400 且带 "provider"。
	_, err := h.svc.UpdateSetting(ctx, domain.CaptchaSetting,
		captchaJSON(t, "nope", captchaTestSiteKey, captchaTestSecret, pageSwitches(domain.CaptchaPurposeLogin)))
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "provider")

	// 2) sitekey 空 ⇒ 400 且带字段名。
	_, err = h.svc.UpdateSetting(ctx, domain.CaptchaSetting,
		captchaJSON(t, captchaTestProvider, "", captchaTestSecret, pageSwitches(domain.CaptchaPurposeLogin)))
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "sitekey")

	// 3) secret_key 空 ⇒ 400 且带字段名。
	_, err = h.svc.UpdateSetting(ctx, domain.CaptchaSetting,
		captchaJSON(t, captchaTestProvider, captchaTestSiteKey, "", pageSwitches(domain.CaptchaPurposeLogin)))
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "secret_key")

	// 3b) sitekey 与 secret_key 同值 ⇒ 400（sitekey 会下发到匿名端点，等于公开
	//     secret，且公开不可撤回）。
	_, err = h.svc.UpdateSetting(ctx, domain.CaptchaSetting,
		captchaJSON(t, captchaTestProvider, captchaTestSecret, captchaTestSecret, pageSwitches(domain.CaptchaPurposeLogin)))
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "must differ from secret_key")

	// 4) JSON 残破 ⇒ 400。
	_, err = h.svc.UpdateSetting(ctx, domain.CaptchaSetting, `{"provider":`)
	require.ErrorIs(t, err, ErrInvalidInput)

	// 5) 全关态允许空凭据（一个字节都不会花出去）。
	allOff := captchaJSON(t, captchaTestProvider, "", "", pageSwitches())
	stored, err := h.svc.UpdateSetting(ctx, domain.CaptchaSetting, allOff)
	require.NoError(t, err)
	require.Equal(t, allOff, stored.Value, "落库值必须是 canonical 字节（与回显一致）")

	// 6) 合法开启配置：落库值 = Marshal(Parse(input))，且连续两次保存字节一致。
	enabled := captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret,
		pageSwitches(domain.CaptchaPurposeLogin))
	stored, err = h.svc.UpdateSetting(ctx, domain.CaptchaSetting, enabled)
	require.NoError(t, err)
	require.Equal(t, enabled, stored.Value)
	stored2, err := h.svc.UpdateSetting(ctx, domain.CaptchaSetting, stored.Value)
	require.NoError(t, err)
	require.Equal(t, stored.Value, stored2.Value, "保存两次不得漂移（幂等）")

	// 7) **AC-13**：UpdateSetting 之后不手工重载，同一次 Service 的下一次闸门判定
	//    立即按新配置走（写两次才生效 = 快照从旧 map 解析的 bug）。
	require.ErrorIs(t,
		h.svc.requireCaptcha(ctx, domain.CaptchaPurposeLogin, ""),
		ErrCaptchaRejected, "开启后立即生效：无 token ⇒ 400")
}

// TestUpdateSettingCaptchaDisableTakesEffectImmediately AC-13 的反向：改成全关
// 后下一次判定立即放行（不需要任何手工 Reload）。
func TestUpdateSettingCaptchaDisableTakesEffectImmediately(t *testing.T) {
	h := enabledLoginHarness(t, nil)
	ctx := context.Background()
	require.ErrorIs(t, h.svc.requireCaptcha(ctx, domain.CaptchaPurposeLogin, ""), ErrCaptchaRejected)

	_, err := h.svc.UpdateSetting(ctx, domain.CaptchaSetting,
		captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret, pageSwitches()))
	require.NoError(t, err)
	require.NoError(t, h.svc.requireCaptcha(ctx, domain.CaptchaPurposeLogin, ""),
		"关闭后立即放行（R5 本地即时生效）")
}

// --- AC-9（service 侧）：公开挑战投影 ---

// TestRequireCaptchaChallengeProjection 可用判据 = AnyPage && provider 已注册 &&
// 凭据非空；不可用时 provider/sitekey 一律空；secret 永不出现在投影里（结构体
// 里根本没有该字段）。
func TestRequireCaptchaChallengeProjection(t *testing.T) {
	t.Run("available", func(t *testing.T) {
		h := enabledLoginHarness(t, nil)
		got := h.svc.CaptchaChallenge()
		require.True(t, got.Available)
		require.Equal(t, captchaTestProvider, got.Provider)
		require.Equal(t, captchaTestSiteKey, got.SiteKey)
		require.True(t, got.Pages.Login)
		require.False(t, got.Pages.Register)
	})

	t.Run("all pages off", func(t *testing.T) {
		h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret, pageSwitches()), nil)
		got := h.svc.CaptchaChallenge()
		require.False(t, got.Available)
		require.Equal(t, "", got.Provider)
		require.Equal(t, "", got.SiteKey)
	})

	t.Run("empty credentials", func(t *testing.T) {
		// sitekey == secret_key == ""（AC-9 的逐字判据）：不可用且 provider 空。
		h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, "", "", pageSwitches(domain.CaptchaPurposeLogin)), nil)
		got := h.svc.CaptchaChallenge()
		require.False(t, got.Available)
		require.Equal(t, "", got.Provider)
		require.Equal(t, "", got.SiteKey)
		require.True(t, got.Pages.Login, "pages 如实反映配置（前端据此显示 misconfigured）")
	})

	t.Run("sitekey equals secret", func(t *testing.T) {
		// secret 被误粘进 sitekey：下发 sitekey 就等于公开 secret（不可逆）⇒ 判不可用，
		// 且**绝不**把那个值放进响应。
		h := newCaptchaHarness(t, captchaJSON(t, captchaTestProvider, captchaTestSecret, captchaTestSecret,
			pageSwitches(domain.CaptchaPurposeLogin)), nil)
		got := h.svc.CaptchaChallenge()
		require.False(t, got.Available)
		require.Equal(t, "", got.SiteKey, "等于 secret 的值绝不能下发到匿名端点")
		require.Equal(t, "", got.Provider)
		require.True(t, got.Pages.Login, "pages 仍如实反映配置")
	})

	t.Run("provider not registered", func(t *testing.T) {
		h := newCaptchaHarness(t, captchaJSON(t, "nope", captchaTestSiteKey, captchaTestSecret, pageSwitches(domain.CaptchaPurposeLogin)), nil)
		got := h.svc.CaptchaChallenge()
		require.False(t, got.Available)
		require.Equal(t, "", got.Provider)
	})
}

// TestRequireCaptchaNilTokenStoreFailsClosed 装配缺失（Deps.CaptchaTokens 为 nil）时
// 必须在**出站之前**短路成 503：否则 nil 接口会在热路径上 panic，或先白烧一次 siteverify。
// 这条分支在生产不可达（由 cmd/server 的装配门禁钉住），但它是 fail-closed 的一环。
func TestRequireCaptchaNilTokenStoreFailsClosed(t *testing.T) {
	store := newFakeStore()
	store.settings[domain.CaptchaSetting] = &domain.Setting{
		Key: domain.CaptchaSetting, Type: domain.SettingTypeString,
		Value: captchaJSON(t, captchaTestProvider, captchaTestSiteKey, captchaTestSecret,
			pageSwitches(domain.CaptchaPurposeLogin)),
	}
	prov := &fakeCaptchaProvider{name: captchaTestProvider, validity: 5 * time.Minute,
		action: string(domain.CaptchaPurposeLogin)}
	svc := New(Deps{
		Store:            store,
		Invalidate:       NopInvalidator{},
		EmailCodeStore:   store,
		CaptchaProviders: []domain.CaptchaProvider{prov}, // CaptchaTokens 故意缺席
	})
	require.ErrorIs(t,
		svc.requireCaptcha(t.Context(), domain.CaptchaPurposeLogin, captchaTestToken),
		ErrCaptchaUnavailable)
	calls, _, _ := prov.stats()
	require.Zero(t, calls, "装配缺失必须在出站之前短路，不得先烧一次 siteverify")
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package settingssnap

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// captchaJSON 造一条 captcha 设置值（pages 只开 login）。
const captchaJSON = `{"provider":"turnstile","sitekey":"sk-site","secret_key":"sk-secret","pages":{"register":false,"register_code":false,"login":true,"forgot_password":false,"reset_password":false}}`

// TestCaptchaReloadParsesFromNewMap AC-13 的**根因**：Reload 必须从新 map `m`
// 解析，不能用 s.Value(key)——它读的是上一代 ptr，写在 s.ptr.Store(&m) 之前会让
// "保存要两次才生效"（这条只有本用例能抓到）。
func TestCaptchaReloadParsesFromNewMap(t *testing.T) {
	// 首载时缺 captcha 行：captchaValue("") ⇒ 全关配置，不是 nil（"未配置"与
	// "未加载"必须可区分：nil 只留给解析失败/从未 Reload）。
	s := newLoadedSnapshot(t, []*domain.Setting{setting("a", "1")})
	cfg := s.Captcha()
	require.NotNil(t, cfg, "缺 captcha 行 ⇒ 全关态配置（不是 nil）")
	require.False(t, cfg.AnyPage())

	// 同一次 Reload 内换成开启态：**一次** Reload 之后下一次读就必须是新值。
	s.store = fakeLoader{rows: []*domain.Setting{
		setting("a", "1"),
		setting(domain.CaptchaSetting, captchaJSON),
	}}
	require.NoError(t, s.Reload(context.Background()))
	cfg = s.Captcha()
	require.NotNil(t, cfg)
	require.Equal(t, "turnstile", cfg.Provider)
	require.Equal(t, "sk-site", cfg.SiteKey)
	require.Equal(t, "sk-secret", cfg.SecretKey)
	require.True(t, cfg.PageEnabled(domain.CaptchaPurposeLogin), "一次 Reload 即生效（写两次才生效是本用例的靶）")
	require.False(t, cfg.PageEnabled(domain.CaptchaPurposeRegister))
	require.True(t, cfg.AnyPage())

	// 再 Reload 回全关：同样一次生效。
	s.store = fakeLoader{rows: []*domain.Setting{setting(domain.CaptchaSetting, `{"provider":"turnstile","pages":{}}`)}}
	require.NoError(t, s.Reload(context.Background()))
	require.NotNil(t, s.Captcha())
	require.False(t, s.Captcha().AnyPage(), "关闭态同样一次 Reload 生效")
}

// TestCaptchaInvalidFailsClosed 读面失败 ⇒ **清成 nil**（上层 503），刻意**不**保留上次
// 的好值：上次好值是全关、而 DB 行现在写着 login:true 时，保留旧值就是静默零防护
// （fail-open），比 503 危险得多。写面有强校验，残破只可能来自手改 DB。
func TestCaptchaInvalidFailsClosed(t *testing.T) {
	s := newLoadedSnapshot(t, []*domain.Setting{setting(domain.CaptchaSetting, captchaJSON)})
	require.True(t, s.Captcha().PageEnabled(domain.CaptchaPurposeLogin))

	s.store = fakeLoader{rows: []*domain.Setting{setting(domain.CaptchaSetting, `{"provider":`)}}
	require.NoError(t, s.Reload(context.Background()), "残破 JSON 不是 Reload 的失败（设置快照本身仍可用）")
	require.Nil(t, s.Captcha(), "解析失败必须清成 nil ⇒ 上层 fail-closed 503，而不是沿用旧配置")

	// 首次就失败 ⇒ 同样是 nil。
	first := New(fakeLoader{rows: []*domain.Setting{setting(domain.CaptchaSetting, `not json`)}}, nil)
	require.NoError(t, first.Load(context.Background()))
	require.Nil(t, first.Captcha(), "首次解析失败 ⇒ nil（fail-closed）")
}

// TestCaptchaNilReceiverAndUnloaded nil 接收者与"从未 Load"都返回 nil（fail-closed）。
func TestCaptchaNilReceiverAndUnloaded(t *testing.T) {
	var s *Snapshot
	require.Nil(t, s.Captcha())

	unloaded := New(fakeLoader{rows: []*domain.Setting{setting(domain.CaptchaSetting, captchaJSON)}}, nil)
	require.Nil(t, unloaded.Captcha(), "未 Load ⇒ nil（快照只有 Reload 一个写入点）")

	// store 故障 ⇒ Reload 失败且不 store（保持上一代语义：这里是从未成功的 nil）。
	failing := New(fakeLoader{err: context.DeadlineExceeded}, nil)
	require.Error(t, failing.Load(context.Background()))
	require.Nil(t, failing.Captcha())
}

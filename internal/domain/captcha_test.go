// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseCaptchaConfig 空串 ⇒ 全关态（不是错误）；合法 JSON ⇒ 逐字段；
// 残破 JSON ⇒ 错误（读面靠它"保留上次好值"）。
func TestParseCaptchaConfig(t *testing.T) {
	for _, raw := range []string{"", "   ", "\n\t"} {
		cfg, err := ParseCaptchaConfig(raw)
		require.NoError(t, err, "空串/全空白必须解析成全关态，不是错误")
		require.NotNil(t, cfg)
		require.False(t, cfg.AnyPage())
		require.Equal(t, "", cfg.Provider)
		require.Equal(t, "", cfg.SiteKey)
		require.Equal(t, "", cfg.SecretKey)
	}

	cfg, err := ParseCaptchaConfig(`{"provider":"turnstile","sitekey":"sk-site","secret_key":"sk-secret","pages":{"register":true,"register_code":false,"login":true,"forgot_password":false,"reset_password":true}}`)
	require.NoError(t, err)
	require.Equal(t, "turnstile", cfg.Provider)
	require.Equal(t, "sk-site", cfg.SiteKey)
	require.Equal(t, "sk-secret", cfg.SecretKey)
	require.Equal(t, CaptchaPageSwitches{
		Register: true, RegisterCode: false, Login: true, ForgotPassword: false, ResetPassword: true,
	}, cfg.Pages)
	require.True(t, cfg.AnyPage())

	_, err = ParseCaptchaConfig(`{"provider":`)
	require.Error(t, err, "残破 JSON 必须报错（读面据此保留上次好值）")

	// 注册表默认值必须可解析且"全关"——非空是刻意的：让"未加载"与"未配置"可区分。
	def := DefaultSetting(CaptchaSetting)
	require.NotNil(t, def)
	require.Equal(t, SettingTypeString, def.Type)
	require.NotEmpty(t, def.Value)
	defCfg, err := ParseCaptchaConfig(def.Value)
	require.NoError(t, err)
	require.False(t, defCfg.AnyPage(), "默认值必须是全关")
	require.Equal(t, "turnstile", defCfg.Provider, "默认 provider 先做 Turnstile")
}

// TestMarshalCaptchaConfig 确定性：同一配置两次序列化逐字节相同；解析↔序列化
// 往返稳定（写库值 = 快照值 = 再保存的归一化值，不需要第二套归一化）；
// 注册表默认值本身就是 canonical 字节（避免"默认值"与"编辑后"两种形状）。
func TestMarshalCaptchaConfig(t *testing.T) {
	cfg := &CaptchaConfig{
		Provider:  "turnstile",
		SiteKey:   "sk-site",
		SecretKey: "sk-secret",
		Pages:     CaptchaPageSwitches{Register: true, Login: true},
	}
	first, err := MarshalCaptchaConfig(cfg)
	require.NoError(t, err)
	second, err := MarshalCaptchaConfig(cfg)
	require.NoError(t, err)
	require.Equal(t, first, second, "结构体字段序 ⇒ 确定性，不依赖 map 迭代序")
	require.Equal(t,
		`{"provider":"turnstile","sitekey":"sk-site","secret_key":"sk-secret","pages":{"register":true,"register_code":false,"login":true,"forgot_password":false,"reset_password":false}}`,
		first)

	back, err := ParseCaptchaConfig(first)
	require.NoError(t, err)
	again, err := MarshalCaptchaConfig(back)
	require.NoError(t, err)
	require.Equal(t, first, again, "解析→序列化必须字节稳定（否则保存两次会漂移）")

	def := DefaultSetting(CaptchaSetting)
	defCfg, err := ParseCaptchaConfig(def.Value)
	require.NoError(t, err)
	canonical, err := MarshalCaptchaConfig(defCfg)
	require.NoError(t, err)
	require.Equal(t, def.Value, canonical, "注册表默认值必须是 canonical 字节")
}

// TestPageEnabledCaptchaCaption 五个面与五个开关位一一对应（唯一入口）；
// 未知 purpose / nil 接收者一律 false（fail-closed）。
func TestPageEnabledCaptchaCaption(t *testing.T) {
	purposes := []CaptchaPurpose{
		CaptchaPurposeRegister, CaptchaPurposeRegisterCode, CaptchaPurposeLogin,
		CaptchaPurposeForgotPassword, CaptchaPurposeResetPassword,
	}
	for _, on := range purposes {
		cfg := &CaptchaConfig{Pages: CaptchaPageSwitches{
			Register:       on == CaptchaPurposeRegister,
			RegisterCode:   on == CaptchaPurposeRegisterCode,
			Login:          on == CaptchaPurposeLogin,
			ForgotPassword: on == CaptchaPurposeForgotPassword,
			ResetPassword:  on == CaptchaPurposeResetPassword,
		}}
		for _, p := range purposes {
			require.Equal(t, p == on, cfg.PageEnabled(p), "purpose=%q 只认自己的开关位", p)
		}
		require.True(t, cfg.AnyPage())
	}

	var nilCfg *CaptchaConfig
	for _, p := range purposes {
		require.False(t, nilCfg.PageEnabled(p), "nil 配置按全关处理")
	}
	require.False(t, nilCfg.AnyPage())
	require.False(t, (&CaptchaConfig{}).PageEnabled(CaptchaPurpose("bogus")), "未知 purpose 一律 false")
}

// TestCaptchaConfigWireNames 线缆字段名是前后端共同契约（前端硬编码这两个字段
// + 五个 page 名）：钉住 json tag，改名字必须是破坏性变更。
func TestCaptchaConfigWireNames(t *testing.T) {
	raw := `{"provider":"turnstile","sitekey":"k","secret_key":"s","pages":{"register":true,"register_code":true,"login":true,"forgot_password":true,"reset_password":true}}`
	cfg, err := ParseCaptchaConfig(raw)
	require.NoError(t, err)
	require.True(t, cfg.PageEnabled(CaptchaPurposeRegister))
	require.True(t, cfg.PageEnabled(CaptchaPurposeRegisterCode))
	require.True(t, cfg.PageEnabled(CaptchaPurposeLogin))
	require.True(t, cfg.PageEnabled(CaptchaPurposeForgotPassword))
	require.True(t, cfg.PageEnabled(CaptchaPurposeResetPassword))
	require.Equal(t, CaptchaPurpose("register_code"), CaptchaPurposeRegisterCode, "purpose 值即 widget action 值")
	require.Equal(t, CaptchaPurpose("forgot_password"), CaptchaPurposeForgotPassword)
	require.Equal(t, CaptchaPurpose("reset_password"), CaptchaPurposeResetPassword)
	require.Equal(t, 2048, CaptchaMaxTokenLen, "R-4：token 上限 2048")
}

// TestCaptchaConfigCredentialsUsable 凭据可用判据：两者非空且**取值不同**。
// 同值只可能是 secret 被误粘进 sitekey —— 而 sitekey 会下发到匿名端点，
// 下发即公开 secret 且不可撤回，故必须判不可用（AC-9）。
func TestCaptchaConfigCredentialsUsable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    *CaptchaConfig
		usable bool
	}{
		{"nil config", nil, false},
		{"both empty", &CaptchaConfig{}, false},
		{"sitekey only", &CaptchaConfig{SiteKey: "0x4AAAA"}, false},
		{"secret only", &CaptchaConfig{SecretKey: "0xsecret"}, false},
		{"same value", &CaptchaConfig{SiteKey: "0xsame", SecretKey: "0xsame"}, false},
		{"distinct", &CaptchaConfig{SiteKey: "0x4AAAA", SecretKey: "0xsecret"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.usable, tc.cfg.CredentialsUsable())
		})
	}
}

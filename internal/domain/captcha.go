// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CaptchaSetting 人机验证配置的 settings 键（spec captcha-provider §2.1）：值是一条
// **扁平** JSON——同时只有一个 active provider（K4 只要求"可换"，不要求"并存"），
// 默认值 = 全关 JSON（非空，让"未加载"与"未配置"可区分）。
//
// 解析只在 settingssnap.Reload 发生一次（读路径无每请求 JSON 解析）；写面校验在
// service.UpdateSetting 的 captcha 分支。
const CaptchaSetting = "captcha"

// CaptchaMaxTokenLen token 长度上限（Turnstile token 的实际量级约 2 KiB）：
// 超限即视为无效 token（直接 400，不发任何出站请求）。
const CaptchaMaxTokenLen = 2048

// ErrCaptchaTokenRejected **只**由 provider 返回，表示"Cloudflare 判定该 token
// 无效/过期/重复"（用户侧原因）。注意它与 serviceerr.ErrCaptchaRejected 是两个
// 不同的哨兵：本哨兵永不出现在 HTTP 响应里（文案只可能有诊断价值），HTTP 层用的是
// serviceerr 那个（文案 "service: captcha verification failed"）。
var ErrCaptchaTokenRejected = errors.New("captcha token rejected")

// CaptchaPurpose 受保护面的名字——它同时是 Turnstile widget 的 action 值，
// 故取值即线缆值（前端按同一组字符串渲染 widget 与选择组件）。
type CaptchaPurpose string

const (
	CaptchaPurposeRegister       CaptchaPurpose = "register"
	CaptchaPurposeRegisterCode   CaptchaPurpose = "register_code"
	CaptchaPurposeLogin          CaptchaPurpose = "login"
	CaptchaPurposeForgotPassword CaptchaPurpose = "forgot_password"
	CaptchaPurposeResetPassword  CaptchaPurpose = "reset_password"
)

// CaptchaToken 具名 token：与邮箱验证码 code 同为 string 但不可互换。
type CaptchaToken string

// CaptchaProvider 人机验证 provider 的**全部**接口面（3 方法，每个都不可省）：
// Name 是选路键；TokenValidity 让一次性消费的 TTL 归属 provider（换 provider 不改
// service）；Verify 是"服务端是唯一权威"（R3）的落点。
//
// 接口里**刻意没有**：ConfigSchema（表单只有 2 个字段）、Widget / ScriptURL
// （公开量由 service 从 CaptchaConfig 组装；脚本地址属于前端 provider 组件）。
type CaptchaProvider interface {
	Name() string
	// TokenValidity 本 provider 签发的 token 有效期 —— Redis 一次性消费的 TTL 取它。
	TokenValidity() time.Duration
	// Verify 校验一次，返回 provider 签发的 action（响应无该字段 ⇒ 空串）。
	//
	//	err == nil              ⇒ 校验通过
	//	ErrCaptchaTokenRejected ⇒ provider 判定该 token 无效（用户侧）
	//	其他 error              ⇒ 传输/协议/**我方配置或请求格式**故障
	//
	// **action 与 purpose 的比对不在这里**：purpose 的生命周期属于编排层，
	// provider 只回答"这次校验成了、它绑的是哪个 action"（provider 从不替你校验
	// action，校验必须由调用方做）。
	Verify(ctx context.Context, secret string, token CaptchaToken) (action string, err error)
}

// CaptchaPageSwitches 五个面各自独立的开关（R1）。json tag 即线缆字段名。
type CaptchaPageSwitches struct {
	Register       bool `json:"register"`
	RegisterCode   bool `json:"register_code"`
	Login          bool `json:"login"`
	ForgotPassword bool `json:"forgot_password"`
	ResetPassword  bool `json:"reset_password"`
}

// CaptchaConfig settings captcha 键的值类型（扁平：无嵌套 providers）。
// 字段序即 Marshal 的字节序 ⇒ 字节稳定性免费获得，不需要 Normalize。
type CaptchaConfig struct {
	Provider  string              `json:"provider"`
	SiteKey   string              `json:"sitekey"`
	SecretKey string              `json:"secret_key"`
	Pages     CaptchaPageSwitches `json:"pages"`
}

// AnyPage 是否有任一面开启（"配置是否启用"的唯一判据）。
func (c *CaptchaConfig) AnyPage() bool {
	if c == nil {
		return false
	}
	p := c.Pages
	return p.Register || p.RegisterCode || p.Login || p.ForgotPassword || p.ResetPassword
}

// PageEnabled 某一面是否开启 —— purpose → 开关位的**唯一入口**
// （nil 接收者安全：未加载的快照按全关处理）。
func (c *CaptchaConfig) PageEnabled(p CaptchaPurpose) bool {
	if c == nil {
		return false
	}
	switch p {
	case CaptchaPurposeRegister:
		return c.Pages.Register
	case CaptchaPurposeRegisterCode:
		return c.Pages.RegisterCode
	case CaptchaPurposeLogin:
		return c.Pages.Login
	case CaptchaPurposeForgotPassword:
		return c.Pages.ForgotPassword
	case CaptchaPurposeResetPassword:
		return c.Pages.ResetPassword
	}
	return false
}

// CredentialsUsable 凭据能否对外服务：两者非空且**取值不同**。
//
// 为什么要求不同值：SiteKey 会下发到**匿名**端点（GET /api/user/auth/captcha），
// SecretKey 永远不会。两者相同只可能是把 secret 误粘进了 sitekey——此时下发
// sitekey 就等于公开 secret，而公开不可撤回。这类误配必须当场判为不可用，而不是
// 指望运维从哨兵值里发现。
func (c *CaptchaConfig) CredentialsUsable() bool {
	if c == nil || c.SiteKey == "" || c.SecretKey == "" {
		return false
	}
	return c.SiteKey != c.SecretKey
}

// ParseCaptchaConfig 解析 settings 值（读面宽松：只做 json.Unmarshal）。
// 空串/全空白 ⇒ 全关态（不是错误——DB 无行、未配置都走这里）。
func ParseCaptchaConfig(raw string) (*CaptchaConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return &CaptchaConfig{}, nil
	}
	var c CaptchaConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("captcha config: %w", err)
	}
	return &c, nil
}

// MarshalCaptchaConfig 序列化（json.Marshal，无缩进）：结构体字段序 ⇒ 确定性，
// 写库值与快照值是同一串字节（不需要第二套归一化）。
func MarshalCaptchaConfig(c *CaptchaConfig) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("captcha config: %w", err)
	}
	return string(b), nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/is7qin/c3api/internal/domain"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
	"github.com/is7qin/c3api/pkg/logx"
)

// requireCaptcha 人机验证闸门（spec captcha-provider §2.4）：五个受保护入口各一行。
//
// 成本序（关闭态 = 1 次 atomic.Pointer.Load + 1 次 bool 判断后返回：零分配、零锁、
// 零 goroutine；配置在 settingssnap.Reload 期已解析，读路径**无每请求 JSON 解析**）。
//
// 三个哨兵的归属（别名链见 service.go / config 包注释）：
//   - 用户侧 token 问题 ⇒ serviceerr.ErrCaptchaRejected（400，**不记日志**：攻击者
//     可控、无诊断价值）；
//   - 我方不可判定（配置缺失/provider 未注册/上游故障/store 故障）⇒
//     serviceerr.ErrCaptchaUnavailable（503 + Warn，body 恒同一串字节）；
//   - provider 只返回 domain.ErrCaptchaTokenRejected，它**永不**出现在 HTTP 响应里。
func (s *Service) requireCaptcha(ctx context.Context, p domain.CaptchaPurpose, token domain.CaptchaToken) error {
	cfg := s.ensureSnap().Captcha()
	if cfg == nil {
		// fail-closed：快照从未成功解析过 captcha（首次 Load 失败）⇒ 不可判定。
		// 删掉这一行会 nil panic，而其余 AC 全绿。
		return serviceerr.ErrCaptchaUnavailable
	}
	if !cfg.PageEnabled(p) {
		return nil // 关闭态：到此为止（R4：零差异）
	}

	prov, ok := s.captchaProviders[cfg.Provider]
	if !ok || !cfg.CredentialsUsable() {
		return serviceerr.ErrCaptchaUnavailable
	}
	if s.captchaTokens == nil {
		// 装配缺失（生产恒非 nil，由 cmd/server 装配门禁钉住）：按不可用处理，
		// 不让 nil 接口在热路径上 panic。
		return serviceerr.ErrCaptchaUnavailable
	}
	if token == "" || len(token) > domain.CaptchaMaxTokenLen {
		return serviceerr.ErrCaptchaRejected
	}

	action, err := prov.Verify(ctx, cfg.SecretKey, token)
	switch {
	case errors.Is(err, domain.ErrCaptchaTokenRejected):
		return serviceerr.ErrCaptchaRejected // 用户侧，不记日志
	case err != nil:
		s.log.Warn("captcha verify failed", logx.String("purpose", string(p)),
			logx.String("provider", cfg.Provider), logx.Error(err))
		return serviceerr.ErrCaptchaUnavailable
	}
	if action != string(p) {
		// provider 返回 action 但从不替你校验它（R-9）。不一致 = 我方 widget 与端点
		// 传了不同的 purpose ⇒ 400 且**必须留痕**（频率天然有界：要先解出一个有效
		// 挑战才会到这里）。字段只有 purpose/action，绝不含 token/secret。
		s.log.Warn("captcha action mismatch", logx.String("purpose", string(p)), logx.String("action", action))
		return serviceerr.ErrCaptchaRejected
	}

	// 一次性消费（K5）：Turnstile 自身的重放检测最终一致，这道 Redis SET NX 是
	// 重放的确定性防线。**传输失败不消耗 token**（上面已 return），故同 token 在
	// provider 恢复后仍可用。
	first, err := s.captchaTokens.ConsumeCaptchaToken(ctx, captchaTokenSHA256(token), prov.TokenValidity())
	if err != nil {
		s.log.Warn("captcha token store failed", logx.Error(err))
		return serviceerr.ErrCaptchaUnavailable
	}
	if !first {
		return serviceerr.ErrCaptchaRejected // 重放
	}
	return nil
}

// captchaTokenSHA256 原地哈希：sha256 只为不把**可用凭据**原样放进 Redis key。
func captchaTokenSHA256(token domain.CaptchaToken) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CaptchaChallenge 公开挑战描述投影（K1：浏览器要知道"这一面要不要验证" +
// sitekey + 用哪个 provider）。**没有 script_url**：脚本地址属于前端 provider
// 组件自己的常量，不是服务端契约。
type CaptchaChallenge struct {
	Available bool
	Provider  string
	SiteKey   string
	Pages     domain.CaptchaPageSwitches
}

// CaptchaChallenge 组装公开挑战（未登录可达）：可用判据 = AnyPage() && provider
// 已注册 && 凭据非空（AC-9）。**不可用时 provider/sitekey 一律空串**——不泄露
// 半配置状态；secret 永不出现在本结构里。
func (s *Service) CaptchaChallenge() CaptchaChallenge {
	cfg := s.ensureSnap().Captcha()
	if cfg == nil {
		return CaptchaChallenge{}
	}
	out := CaptchaChallenge{Pages: cfg.Pages}
	if !cfg.AnyPage() {
		return out
	}
	if _, ok := s.captchaProviders[cfg.Provider]; !ok || !cfg.CredentialsUsable() {
		return out
	}
	out.Available = true
	out.Provider = cfg.Provider
	out.SiteKey = cfg.SiteKey
	return out
}

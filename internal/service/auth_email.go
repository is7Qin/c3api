// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
package service

import (
	"context"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/pkg/logx"
)

// SendRegisterCode 注册验证码发送（public endpoint）：captcha 面开启时先过闸门
// （位置：validEmail 之后、GetUserByEmail 之前——既有顺序一律不动，R4）。
func (s *Service) SendRegisterCode(ctx context.Context, email string, captcha domain.CaptchaToken) error {
	if s.settingValue("signup_enabled") != "true" {
		return ErrSignupDisabled
	}
	if s.settingValue("mail.register_verification") != "true" {
		return fmt.Errorf("%w: %s", ErrInvalidInput, EmailVerificationRequired)
	}
	if !validEmail(email) {
		return ErrInvalidInput
	}
	if err := s.requireCaptcha(ctx, domain.CaptchaPurposeRegisterCode, captcha); err != nil {
		return err
	}
	// 查重：已注册 → 静默抑制发送仍视为成功（不泄露存在性恶化，本就 409 泄露，此处不恶化）
	existing, err := s.store.GetUserByEmail(ctx, email)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil // suppress send, still 200 at handler
	}
	// 限频：updated_at <60s → 429
	if code, err := s.emailCodes.GetEmailCode(ctx, email, string(domain.EmailCodeRegister)); err == nil && code != nil {
		if time.Since(code.UpdatedAt) < domain.EmailCodeRateLimit {
			return ErrTooManyRequests
		}
	} else if err != nil {
		return err
	}
	plain, sha, err := generateCode()
	if err != nil {
		return err
	}
	expires := time.Now().Add(domain.EmailCodeTTL)
	if _, err := s.emailCodes.UpsertEmailCode(ctx, email, string(domain.EmailCodeRegister), sha, expires); err != nil {
		return err
	}
	if _, _, _, _, _, _, ok := s.mailConfig(); !ok {
		return ErrMailNotConfigured
	}
	if s.mailEnqueue == nil {
		return ErrMailNotConfigured
	}
	if err := s.mailEnqueue.Enqueue(MailSendTask{
		To:      email,
		Purpose: domain.EmailTemplateRegisterCode,
		Code:    plain,
		TTLMin:  int(domain.EmailCodeTTL / time.Minute),
	}); err != nil {
		s.log.Error("register code enqueue failed", logx.String("email", email), logx.Error(err))
		return err
	}
	return nil
}

// SendForgotPasswordCode 忘记密码发码：恒 200 空转，实际发送仅当 enabled && 账号
// 存在 && 未限频。**captcha 判定是唯一例外**：它返回 400/503，由 handler 特判
// 透传（反枚举只吞"发信失败"，不吞"人机验证没通过"）。
func (s *Service) SendForgotPasswordCode(ctx context.Context, email string, captcha domain.CaptchaToken) error {
	// 反枚举：无论何种情况调用方都返回 200，内部静默
	if !validEmail(email) {
		return nil
	}
	if err := s.requireCaptcha(ctx, domain.CaptchaPurposeForgotPassword, captcha); err != nil {
		return err
	}
	if !s.mailEnabled() {
		return nil
	}
	existing, err := s.store.GetUserByEmail(ctx, email)
	if err != nil || existing == nil {
		return nil
	}
	// 限频
	if code, err := s.emailCodes.GetEmailCode(ctx, email, string(domain.EmailCodeReset)); err == nil && code != nil {
		if time.Since(code.UpdatedAt) < domain.EmailCodeRateLimit {
			return nil // suppress but still 200 at handler
		}
	} else if err != nil {
		return nil // ignore error, still 200
	}
	plain, sha, err := generateCode()
	if err != nil {
		s.log.Error("generate reset code failed", logx.Error(err))
		return nil
	}
	expires := time.Now().Add(domain.EmailCodeTTL)
	if _, err := s.emailCodes.UpsertEmailCode(ctx, email, string(domain.EmailCodeReset), sha, expires); err != nil {
		return nil
	}
	if _, _, _, _, _, _, ok := s.mailConfig(); !ok {
		return nil
	}
	if s.mailEnqueue != nil {
		_ = s.mailEnqueue.Enqueue(MailSendTask{
			To:      email,
			Purpose: domain.EmailTemplateResetCode,
			Code:    plain,
			TTLMin:  int(domain.EmailCodeTTL / time.Minute),
		})
	}
	return nil
}

// verifyAndConsume 校验并消费验证码（原子：校验失败递增 attempts，成功删除）。
func (s *Service) verifyAndConsume(ctx context.Context, email, purpose, plain string) error {
	row, err := s.emailCodes.GetEmailCode(ctx, email, purpose)
	if err != nil {
		return err
	}
	if row == nil {
		return fmt.Errorf("%w: code invalid", ErrInvalidInput)
	}
	if time.Now().After(row.ExpiresAt) {
		_ = s.emailCodes.DeleteEmailCode(ctx, email, purpose)
		return fmt.Errorf("%w: code expired", ErrInvalidInput)
	}
	if row.Attempts >= domain.EmailCodeMaxAttempts {
		return fmt.Errorf("%w: too many attempts", ErrInvalidInput)
	}
	if row.CodeSHA256 != hashCode(plain) {
		newAttempts, err := s.emailCodes.IncrementEmailCodeAttempts(ctx, email, purpose)
		if err != nil {
			return err
		}
		if newAttempts >= domain.EmailCodeMaxAttempts {
			return fmt.Errorf("%w: too many attempts", ErrInvalidInput)
		}
		return fmt.Errorf("%w: code mismatch", ErrInvalidInput)
	}
	// 成功消费
	_ = s.emailCodes.DeleteEmailCode(ctx, email, purpose)
	return nil
}

// RegisterUserWithCode 带验证码校验的注册入口（handler 侧根据 verif 开关分发）：
// captcha 闸门位置 = validEmail + 密码长度之后、verifOn 之前。
func (s *Service) RegisterUserWithCode(ctx context.Context, email, password, code string, captcha domain.CaptchaToken) (*domain.User, error) {
	// 评审补充（2026-08-26 Oracle）：email 先行校验再入验证码存储键材料；无效邮箱
	// 终态不变（同一 ErrInvalidInput 哨兵），仅报错文案更早收敛。
	if !validEmail(email) {
		return nil, ErrInvalidInput
	}
	if password == "" || auth.ValidatePasswordLen(password) != nil {
		return nil, ErrInvalidInput
	}
	if err := s.requireCaptcha(ctx, domain.CaptchaPurposeRegister, captcha); err != nil {
		return nil, err
	}
	verifOn := s.settingValue("mail.register_verification") == "true"
	if verifOn {
		if code == "" {
			return nil, fmt.Errorf("%w: %s", ErrInvalidInput, EmailVerificationRequired)
		}
		if err := s.verifyAndConsume(ctx, email, string(domain.EmailCodeRegister), code); err != nil {
			return nil, err
		}
	}
	// 走既有管线（复用 RegisterUser 逻辑，但已通过校验，直接复用其后续步骤；为避免重复校验，内联调用）
	// 为保持 bootstrap/默认值/bonus/token 契约，委托给 RegisterUser 的后半段：直接调用 RegisterUser 会重复验 signup/book？
	// 简化：直接调用 RegisterUser（其内部不再做验证码校验，verif 已处理）
	return s.RegisterUser(ctx, email, password)
}

// ResetPassword 验证码校验后更新密码。**重置即撤销**（spec 2026-08-25-jwt-
// password-revocation）：repo 单语句原子递增 token_version，成功后 inv+publish
// 配对刷新全部实例快照 → 该用户既有 JWT 全部 401，需重新登录。
// captcha 闸门位置：email/密码校验之后、verifyAndConsume 之前。
func (s *Service) ResetPassword(ctx context.Context, email, code, newPassword string, captcha domain.CaptchaToken) error {
	if !validEmail(email) {
		return ErrInvalidInput
	}
	if newPassword == "" || auth.ValidatePasswordLen(newPassword) != nil {
		return ErrInvalidInput
	}
	if err := s.requireCaptcha(ctx, domain.CaptchaPurposeResetPassword, captcha); err != nil {
		return err
	}
	if err := s.verifyAndConsume(ctx, email, string(domain.EmailCodeReset), code); err != nil {
		return err
	}
	u, err := s.store.GetUserByEmail(ctx, email)
	if err != nil {
		return err
	}
	if u == nil {
		return ErrNotFound
	}
	hash, err := auth.HashPassword(newPassword)
	if err != nil {
		return err
	}
	if err := s.store.UpdateUserPassword(ctx, u.ID, hash); err != nil {
		return err
	}
	// 密码写成功 → token_version 已原子递增：本地去抖重载 + NOTIFY 跨实例刷
	// 快照（inv+publish 配对惯例同 ChangePassword；spec §3 撤销触发双路径）。
	s.inv.Users()
	s.publish(ctx, notify.Change{Users: true})
	return nil
}

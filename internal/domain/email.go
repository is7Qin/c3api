// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
package domain

import "time"

// EmailTemplatePurpose 邮件模板用途。
type EmailTemplatePurpose string

const (
	EmailTemplateRegisterCode   EmailTemplatePurpose = "register_code"
	EmailTemplateResetCode      EmailTemplatePurpose = "reset_code"
	EmailTemplateBalanceWarning EmailTemplatePurpose = "balance_warning"
	// EmailTemplateInvite 组织邀请（P4）：占位符 {{token}}/{{org_name}}/
	// {{expires_days}}/{{app_name}}。邀请邮件失败**不阻断**请求（校验/落库已完成，
	// 由 resend 重发）——邮件只是投递面，不是邀请有效性的前置。
	EmailTemplateInvite EmailTemplatePurpose = "invite"
	// EmailTemplateSubscriptionRenewalFailed 续费失败/宽限提醒（E3）：占位符
	// {{app_name}}/{{plan_name}}/{{period_end}}/{{grace_days}}/{{amount}}。
	//
	// 触发面只有一处：自动续费 sweep 在「余额不足 **且新建了 pending 单**」那一轮
	// 入队（复用同一张 pending 单的后续 tick 不再发）。邮件失败**不回滚**续费、
	// 不补发——它是投递面，不是续费的前置（见 `Service` 的 sweep 节）。
	EmailTemplateSubscriptionRenewalFailed EmailTemplatePurpose = "subscription_renewal_failed"
)

func (p EmailTemplatePurpose) Valid() bool {
	switch p {
	case EmailTemplateRegisterCode, EmailTemplateResetCode, EmailTemplateBalanceWarning,
		EmailTemplateInvite, EmailTemplateSubscriptionRenewalFailed:
		return true
	}
	return false
}

// EmailTemplate 邮件模板（DB 行；缺行时走 DefaultEmailTemplate 回退）。
type EmailTemplate struct {
	Purpose   EmailTemplatePurpose
	Subject   string
	BodyText  string
	UpdatedAt time.Time
}

// EmailCodePurpose 验证码用途。
type EmailCodePurpose string

const (
	EmailCodeRegister EmailCodePurpose = "register"
	EmailCodeReset    EmailCodePurpose = "reset"
)

func (p EmailCodePurpose) Valid() bool {
	switch p {
	case EmailCodeRegister, EmailCodeReset:
		return true
	}
	return false
}

func (p EmailCodePurpose) TemplatePurpose() EmailTemplatePurpose {
	switch p {
	case EmailCodeRegister:
		return EmailTemplateRegisterCode
	case EmailCodeReset:
		return EmailTemplateResetCode
	default:
		return EmailTemplateRegisterCode
	}
}

// EmailCode 验证码行（email+purpose 唯一）。
type EmailCode struct {
	ID         int64
	Email      string
	Purpose    EmailCodePurpose
	CodeSHA256 string
	ExpiresAt  time.Time
	Attempts   int
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// 邮件验证码常量（spec R-3）。
const (
	EmailCodeTTL         = 10 * time.Minute
	EmailCodeMaxAttempts = 5
	EmailCodeRateLimit   = 60 * time.Second
	EmailCodeDigits      = 6
)

// AppName 模板变量 app_name 常量。
const AppName = "c3api"

// DefaultEmailTemplate 编译内置英文默认模板（占位符 {{code}}/{{ttl_minutes}}/{{app_name}}；
// balance_warning 额外支持 {{balance}}/{{threshold}}（USD 金额）；
// 开源项目默认英文，管理台可按语言自定义覆盖）。
func DefaultEmailTemplate(purpose EmailTemplatePurpose) EmailTemplate {
	switch purpose {
	case EmailTemplateRegisterCode:
		return EmailTemplate{
			Purpose:  EmailTemplateRegisterCode,
			Subject:  "{{app_name}} verification code",
			BodyText: "Your verification code is {{code}}. It expires in {{ttl_minutes}} minutes. If you did not request this, please ignore this email.",
		}
	case EmailTemplateResetCode:
		return EmailTemplate{
			Purpose:  EmailTemplateResetCode,
			Subject:  "{{app_name}} password reset code",
			BodyText: "Your password reset code is {{code}}. It expires in {{ttl_minutes}} minutes. If you did not request this, please ignore this email.",
		}
	case EmailTemplateBalanceWarning:
		return EmailTemplate{
			Purpose:  EmailTemplateBalanceWarning,
			Subject:  "{{app_name}} balance warning",
			BodyText: "Your balance ({{balance}}) has fallen to or below your warning threshold ({{threshold}}). Please top up to avoid service interruption.",
		}
	case EmailTemplateInvite:
		return EmailTemplate{
			Purpose:  EmailTemplateInvite,
			Subject:  "{{app_name}} organization invitation",
			BodyText: "You have been invited to join the organization \"{{org_name}}\" on {{app_name}}. Submit this invitation token in your console to accept it: {{token}} (it expires in {{expires_days}} days). If you were not expecting this invitation, please ignore this email.",
		}
	case EmailTemplateSubscriptionRenewalFailed:
		return EmailTemplate{
			Purpose: EmailTemplateSubscriptionRenewalFailed,
			Subject: "Your subscription renewal failed",
			BodyText: "Your {{plan_name}} subscription on {{app_name}} could not be renewed: the balance was not enough to cover {{amount}}. " +
				"The billing period ended on {{period_end}}. Grace period: {{grace_days}} day(s). " +
				"If you're still in the grace period, top up promptly so we can retry the renewal. " +
				"If your subscription has expired, resubscribe to resume service. If you were not expecting this email, please ignore it.",
		}
	default:
		return EmailTemplate{
			Purpose:  purpose,
			Subject:  "{{app_name}} verification code",
			BodyText: "Your verification code is {{code}}. It expires in {{ttl_minutes}} minutes.",
		}
	}
}

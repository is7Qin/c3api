// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TemplateLoader 邮件模板加载面（Service.store 与 MailWorker 同源：repos/fake
// 均满足；Service.RenderTemplate 与 MailWorker 共用 RenderMailTemplate 纯函数）。
type TemplateLoader interface {
	GetEmailTemplate(ctx context.Context, purpose string) (*domain.EmailTemplate, error)
}

// RenderMailTemplate 纯渲染：缺行走编译内置默认；替换 {{code}}/{{ttl_minutes}}/{{app_name}}
// 以及 balance_warning 专用的 {{balance}}/{{threshold}}（仅 balance_warning 目的生效，
// 避免 register/reset 自定义模板中的字面量 {{balance}}/{{threshold}} 被意外清空）；
// invite 目的额外替换 {{token}}/{{org_name}}/{{expires_days}}（同理由：只有邀请邮件
// 认识这些占位符，别的目的里的同名字面量不被清空）；
// subscription_renewal_failed 目的额外替换 {{plan_name}}/{{period_end}}/{{grace_days}}/
// {{amount}}（同上：purpose-scoped，别的目的里的同名字面量保持原样）。
func RenderMailTemplate(row *domain.EmailTemplate, purpose domain.EmailTemplatePurpose, vars map[string]string) (string, string) {
	var tmpl domain.EmailTemplate
	if row != nil {
		tmpl = *row
	} else {
		tmpl = domain.DefaultEmailTemplate(purpose)
	}
	var repl *strings.Replacer
	switch purpose {
	case domain.EmailTemplateBalanceWarning:
		repl = strings.NewReplacer(
			"{{code}}", vars["code"],
			"{{ttl_minutes}}", vars["ttl_minutes"],
			"{{app_name}}", vars["app_name"],
			"{{balance}}", vars["balance"],
			"{{threshold}}", vars["threshold"],
		)
	case domain.EmailTemplateInvite:
		repl = strings.NewReplacer(
			"{{app_name}}", vars["app_name"],
			"{{token}}", vars["token"],
			"{{org_name}}", vars["org_name"],
			"{{expires_days}}", vars["expires_days"],
		)
	case domain.EmailTemplateSubscriptionRenewalFailed:
		repl = strings.NewReplacer(
			"{{app_name}}", vars["app_name"],
			"{{plan_name}}", vars["plan_name"],
			"{{period_end}}", vars["period_end"],
			"{{grace_days}}", vars["grace_days"],
			"{{amount}}", vars["amount"],
		)
	default:
		repl = strings.NewReplacer(
			"{{code}}", vars["code"],
			"{{ttl_minutes}}", vars["ttl_minutes"],
			"{{app_name}}", vars["app_name"],
		)
	}
	return repl.Replace(tmpl.Subject), repl.Replace(tmpl.BodyText)
}

// RenderTemplate 渲染模板：缺行走编译内置默认；替换 {{code}}/{{ttl_minutes}}/{{app_name}}
// 以及 balance_warning 专用的 {{balance}}/{{threshold}}（仅 balance_warning 目的生效，
// 避免 register/reset 自定义模板中的字面量 {{balance}}/{{threshold}} 被意外清空）。
func (s *Service) RenderTemplate(ctx context.Context, purpose domain.EmailTemplatePurpose, vars map[string]string) (string, string, error) {
	row, err := s.store.GetEmailTemplate(ctx, string(purpose))
	if err != nil {
		return "", "", err
	}
	subj, body := RenderMailTemplate(row, purpose, vars)
	return subj, body, nil
}

// ListMailTemplates 管理面列表（DB 行与默认合成，缺行用默认回填）。
func (s *Service) ListMailTemplates(ctx context.Context) ([]*domain.EmailTemplate, error) {
	rows, err := s.store.ListEmailTemplates(ctx)
	if err != nil {
		return nil, err
	}
	byPurpose := make(map[string]*domain.EmailTemplate, len(rows))
	for _, r := range rows {
		byPurpose[string(r.Purpose)] = r
	}
	out := make([]*domain.EmailTemplate, 0, 5)
	for _, p := range []domain.EmailTemplatePurpose{
		domain.EmailTemplateRegisterCode, domain.EmailTemplateResetCode,
		domain.EmailTemplateBalanceWarning, domain.EmailTemplateInvite,
		domain.EmailTemplateSubscriptionRenewalFailed,
	} {
		if v, ok := byPurpose[string(p)]; ok {
			out = append(out, v)
		} else {
			d := domain.DefaultEmailTemplate(p)
			// 合成默认项的 UpdatedAt 留零值（无 DB 行）。
			out = append(out, &d)
		}
	}
	return out, nil
}

// UpdateMailTemplate 管理面更新；空 bodyText 删除行=还原默认。
func (s *Service) UpdateMailTemplate(ctx context.Context, purpose, subject, bodyText string) (*domain.EmailTemplate, error) {
	p := domain.EmailTemplatePurpose(purpose)
	if !p.Valid() {
		return nil, ErrInvalidInput
	}
	if bodyText == "" {
		// 还原默认：删行，返回默认
		if err := s.store.DeleteEmailTemplate(ctx, purpose); err != nil {
			if !errors.Is(err, repository.ErrNotFound) {
				return nil, err
			}
		}
		d := domain.DefaultEmailTemplate(p)
		return &d, nil
	}
	if subject == "" {
		return nil, ErrInvalidInput
	}
	return s.store.UpsertEmailTemplate(ctx, purpose, subject, bodyText)
}

func (s *Service) mailEnabled() bool {
	return s.settings.Value("mail.enabled") == "true"
}

func (s *Service) mailConfig() (host string, port int, username, password, fromAddr, tlsPolicy string, ok bool) {
	return s.settings.MailConfig()
}

// generateCode 生成 6 位数字验证码及其 sha256 hex。
func generateCode() (plain string, shaHex string, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "", "", err
	}
	num := n.Int64() + 100000
	plain = strconv.FormatInt(num, 10)
	h := sha256.Sum256([]byte(plain))
	shaHex = hex.EncodeToString(h[:])
	return plain, shaHex, nil
}

func hashCode(plain string) string {
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestRenderTemplateMatrix(t *testing.T) {
	fs := newFakeStore()
	svc := newMailService(t, fs)
	ctx := context.Background()

	t.Run("default template fallback and all vars substituted", func(t *testing.T) {
		// no DB rows → fallback to DefaultEmailTemplate
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateRegisterCode, map[string]string{
			"code": "123456", "ttl_minutes": "10", "app_name": "c3api",
		})
		require.NoError(t, err)
		require.Contains(t, subj, "c3api")
		require.Contains(t, body, "123456")
		require.Contains(t, body, "10")
		require.NotContains(t, body, "{{code}}", "placeholder must be replaced")
		require.NotContains(t, body, "{{ttl_minutes}}")
		require.NotContains(t, body, "{{app_name}}")
	})

	t.Run("unknown placeholder left intact", func(t *testing.T) {
		// seed custom template with unknown placeholder
		_, err := fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateRegisterCode), "subj {{unknown}} {{app_name}}", "body {{code}} and {{unknown}} end")
		require.NoError(t, err)
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateRegisterCode, map[string]string{
			"code": "999", "ttl_minutes": "10", "app_name": "c3api",
		})
		require.NoError(t, err)
		require.Contains(t, subj, "{{unknown}}", "unknown placeholder must stay")
		require.Contains(t, subj, "c3api")
		require.Contains(t, body, "999")
		require.Contains(t, body, "{{unknown}}")
	})

	t.Run("missing var key → empty substitution safety", func(t *testing.T) {
		_, err := fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateResetCode), "subj {{code}}", "code={{code}} ttl={{ttl_minutes}} app={{app_name}}")
		require.NoError(t, err)
		// omit ttl_minutes and app_name → should become empty, not panic
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateResetCode, map[string]string{
			"code": "111",
		})
		require.NoError(t, err)
		require.Contains(t, subj, "111")
		require.Contains(t, body, "code=111")
		require.Contains(t, body, "ttl=") // empty
		require.Contains(t, body, "app=")
		require.NotContains(t, body, "{{ttl_minutes}}")
	})

	t.Run("reset_code default vars", func(t *testing.T) {
		// delete custom rows to hit default
		_ = fs.DeleteEmailTemplate(ctx, string(domain.EmailTemplateRegisterCode))
		_ = fs.DeleteEmailTemplate(ctx, string(domain.EmailTemplateResetCode))
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateResetCode, map[string]string{
			"code": "000001", "ttl_minutes": "10", "app_name": domain.AppName,
		})
		require.NoError(t, err)
		require.Contains(t, subj, domain.AppName)
		require.Contains(t, body, "000001")
	})

	t.Run("custom template overrides default", func(t *testing.T) {
		_, err := fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateRegisterCode), "custom {{app_name}}", "custom body {{code}}")
		require.NoError(t, err)
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateRegisterCode, map[string]string{
			"code": "777", "ttl_minutes": "10", "app_name": "myapp",
		})
		require.NoError(t, err)
		require.Equal(t, "custom myapp", subj)
		require.Equal(t, "custom body 777", body)
	})
}

func TestMailConfigAndTLSMapping(t *testing.T) {
	fs := newFakeStore()
	svc := newMailService(t, fs)

	t.Run("not configured when disabled or missing fields", func(t *testing.T) {
		setMailSettings(t, fs, svc, map[string]string{
			"mail.enabled": "false", "mail.smtp_host": "h", "mail.from_address": "f@a.com", "mail.smtp_port": "587", "mail.tls": "none",
		})
		_, _, _, _, _, _, ok := svc.mailConfig()
		require.False(t, ok)
		// SendRegisterCode pre-check should fail with ErrMailNotConfigured
		setMailSettings(t, fs, svc, map[string]string{
			"signup_enabled": "true", "mail.register_verification": "true",
			"mail.enabled": "false", "mail.smtp_host": "h", "mail.from_address": "f@a.com", "mail.smtp_port": "587", "mail.tls": "none",
		})
		mw := newTestMailWorker(svc)
		require.NoError(t, mw.Start(context.Background()))
		t.Cleanup(func() { _ = mw.Close(context.Background()) })
		svc.mailEnqueue = mw
		require.ErrorIs(t, svc.SendRegisterCode(context.Background(), "a@b.com", ""), ErrMailNotConfigured)

		setMailSettings(t, fs, svc, map[string]string{
			"mail.enabled": "true", "mail.smtp_host": "", "mail.from_address": "f@a.com", "mail.smtp_port": "587", "mail.tls": "none",
		})
		_, _, _, _, _, _, ok = svc.mailConfig()
		require.False(t, ok, "empty host → not ok")
		setMailSettings(t, fs, svc, map[string]string{
			"mail.enabled": "true", "mail.smtp_host": "h", "mail.from_address": "", "mail.smtp_port": "587", "mail.tls": "none",
		})
		_, _, _, _, _, _, ok = svc.mailConfig()
		require.False(t, ok, "empty from → not ok")
	})

	t.Run("tls policy propagated", func(t *testing.T) {
		for _, pol := range []string{"starttls", "implicit", "none", ""} {
			setMailSettings(t, fs, svc, map[string]string{
				"mail.enabled": "true", "mail.smtp_host": "127.0.0.1", "mail.smtp_port": "2525", "mail.from_address": "f@a.com", "mail.tls": pol,
			})
			_, _, _, _, _, gotPol, ok := svc.mailConfig()
			require.True(t, ok)
			// empty maps to default starttls branch in sendMail, but config returns "" → send will treat as starttls
			if pol == "" {
				require.Equal(t, "", gotPol)
			} else {
				require.Equal(t, pol, gotPol)
			}
		}
	})

	t.Run("port validation", func(t *testing.T) {
		setMailSettings(t, fs, svc, map[string]string{
			"mail.enabled": "true", "mail.smtp_host": "h", "mail.from_address": "f@a.com", "mail.smtp_port": "0", "mail.tls": "none",
		})
		_, _, _, _, _, _, ok := svc.mailConfig()
		require.False(t, ok, "port 0 invalid")
		setMailSettings(t, fs, svc, map[string]string{
			"mail.enabled": "true", "mail.smtp_host": "h", "mail.from_address": "f@a.com", "mail.smtp_port": "99999", "mail.tls": "none",
		})
		_, _, _, _, _, _, ok = svc.mailConfig()
		require.False(t, ok, "port >65535 invalid")
	})
}

func TestMailSendNonePolicyDelivers(t *testing.T) {
	fs := newFakeStore()
	svc, mw := newMailServiceWithWorker(t, fs)
	stub := startTestSTUB(t)
	_, port := stubAddr(stub)
	setMailSettings(t, fs, svc, map[string]string{
		"mail.enabled": "true", "mail.smtp_host": "127.0.0.1", "mail.smtp_port": port, "mail.from_address": "from@example.com", "mail.tls": "none",
	})
	_, err := fs.UpsertEmailTemplate(context.Background(), string(domain.EmailTemplateRegisterCode), "subj {{app_name}}", "code={{code}} ttl={{ttl_minutes}}")
	require.NoError(t, err)
	require.NoError(t, mw.Enqueue(MailSendTask{To: "to@example.com", Purpose: domain.EmailTemplateRegisterCode, Code: "424242", TTLMin: 10}))
	select {
	case msg := <-stub.msgs:
		require.Contains(t, msg, "424242")
		require.Contains(t, msg, "from@example.com")
		require.Contains(t, msg, "to@example.com")
	case <-time.After(2 * time.Second):
		require.Fail(t, "smtp stub did not receive message")
	}
}

// ---------- E3-1：续费失败/宽限提醒模板（purpose-scoped 渲染 + 默认回退 + 列表） ----------

// TestRenewalFailedTemplatePurpose 新 purpose 的 domain 面：`Valid()` 认它、默认模板
// 非空且五个占位符齐全（缺一个就等于用户收到一封带 `{{period_end}}` 字面量的信）。
func TestRenewalFailedTemplatePurpose(t *testing.T) {
	p := domain.EmailTemplateSubscriptionRenewalFailed
	require.Equal(t, "subscription_renewal_failed", string(p),
		"purpose 字面量是管理面/openapi 的契约值")
	require.True(t, p.Valid())
	require.True(t, domain.EmailTemplateRegisterCode.Valid())
	require.True(t, domain.EmailTemplateResetCode.Valid())
	require.True(t, domain.EmailTemplateBalanceWarning.Valid())
	require.True(t, domain.EmailTemplateInvite.Valid())
	require.False(t, domain.EmailTemplatePurpose("subscription_renewal").Valid(), "近似值不是合法 purpose")

	def := domain.DefaultEmailTemplate(p)
	require.Equal(t, p, def.Purpose)
	require.Equal(t, "Your subscription renewal failed", def.Subject)
	require.NotEmpty(t, def.BodyText)
	for _, ph := range []string{"{{app_name}}", "{{plan_name}}", "{{period_end}}", "{{grace_days}}", "{{amount}}"} {
		require.Contains(t, def.BodyText, ph, "默认正文必须含 %s", ph)
	}
}

// TestRenderMailTemplateRenewalFailed 五变量渲染 + purpose-scoped（别的 purpose 的
// 同名字面量不被替换）。
func TestRenderMailTemplateRenewalFailed(t *testing.T) {
	fs := newFakeStore()
	svc := newMailService(t, fs)
	ctx := context.Background()
	vars := map[string]string{
		"app_name":   domain.AppName,
		"plan_name":  "Pro 30d",
		"period_end": "2027-01-15T10:00:00+08:00",
		"grace_days": "3",
		"amount":     "12.00",
	}

	t.Run("缺行 ⇒ 内置默认，五变量全部替换", func(t *testing.T) {
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateSubscriptionRenewalFailed, vars)
		require.NoError(t, err)
		require.Equal(t, "Your subscription renewal failed", subj)
		for _, v := range []string{domain.AppName, "Pro 30d", "2027-01-15T10:00:00+08:00", "3", "12.00"} {
			require.Contains(t, body, v)
		}
		for _, ph := range []string{"{{app_name}}", "{{plan_name}}", "{{period_end}}", "{{grace_days}}", "{{amount}}"} {
			require.NotContains(t, body, ph, "%s 必须被替换", ph)
		}
	})

	t.Run("自定义行覆盖默认", func(t *testing.T) {
		_, err := fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateSubscriptionRenewalFailed),
			"{{app_name}} renewal failed", "plan={{plan_name}} end={{period_end}} grace={{grace_days}} amount={{amount}}")
		require.NoError(t, err)
		subj, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateSubscriptionRenewalFailed, vars)
		require.NoError(t, err)
		require.Equal(t, "c3api renewal failed", subj)
		require.Equal(t, "plan=Pro 30d end=2027-01-15T10:00:00+08:00 grace=3 amount=12.00", body)
	})

	t.Run("purpose-scoped：别的 purpose 的 {{amount}}/{{plan_name}} 保持字面量", func(t *testing.T) {
		_, err := fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateRegisterCode),
			"{{app_name}} code", "{{code}} amount={{amount}} plan={{plan_name}} end={{period_end}}")
		require.NoError(t, err)
		_, body, err := svc.RenderTemplate(ctx, domain.EmailTemplateRegisterCode,
			map[string]string{"code": "123456", "ttl_minutes": "10", "app_name": domain.AppName,
				"amount": "12.00", "plan_name": "Pro 30d", "period_end": "2027-01-15T10:00:00+08:00"})
		require.NoError(t, err)
		require.Contains(t, body, "123456")
		require.Contains(t, body, "amount={{amount}}", "register_code 不认识 amount（不得清空）")
		require.Contains(t, body, "plan={{plan_name}}")
		require.Contains(t, body, "end={{period_end}}")

		// 反向：续费模板里的 {{code}}/{{ttl_minutes}} 不被替换。
		_, err = fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateSubscriptionRenewalFailed),
			"{{app_name}}", "amount={{amount}} code={{code}} ttl={{ttl_minutes}}")
		require.NoError(t, err)
		_, body, err = svc.RenderTemplate(ctx, domain.EmailTemplateSubscriptionRenewalFailed,
			map[string]string{"code": "999", "ttl_minutes": "10", "app_name": domain.AppName, "amount": "1.00"})
		require.NoError(t, err)
		require.Contains(t, body, "amount=1.00")
		require.Contains(t, body, "code={{code}}", "续费提醒不认识验证码变量")
		require.Contains(t, body, "ttl={{ttl_minutes}}")
	})

	t.Run("缺变量键 ⇒ 空替换不 panic", func(t *testing.T) {
		subject, body := RenderMailTemplate(nil, domain.EmailTemplateSubscriptionRenewalFailed, map[string]string{})
		require.NotEmpty(t, subject)
		require.NotContains(t, body, "{{plan_name}}")
		require.NotContains(t, body, "{{app_name}}", "缺 app_name 时替换成空串")
	})
}

// TestListMailTemplatesIncludesRenewalFailed 管理面列表的 purpose 切片（4 → 5）：
// 缺行合成内置默认（`UpdatedAt` 零值），有行用 DB 行。
func TestListMailTemplatesIncludesRenewalFailed(t *testing.T) {
	fs := newFakeStore()
	svc := newMailService(t, fs)
	ctx := context.Background()

	rows, err := svc.ListMailTemplates(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 5, "列表恒为 5 个 purpose（缺行用默认回填）")
	got := make([]string, 0, len(rows))
	for _, r := range rows {
		got = append(got, string(r.Purpose))
	}
	require.Equal(t, []string{
		string(domain.EmailTemplateRegisterCode), string(domain.EmailTemplateResetCode),
		string(domain.EmailTemplateBalanceWarning), string(domain.EmailTemplateInvite),
		string(domain.EmailTemplateSubscriptionRenewalFailed),
	}, got, "顺序是管理面卡片的顺序（新 purpose 追加在最后）")
	require.Equal(t, "Your subscription renewal failed", rows[4].Subject)
	require.True(t, rows[4].UpdatedAt.IsZero(), "合成默认项的 UpdatedAt 留零值")

	// 有 DB 行 ⇒ 用行内容（不再回退默认）。
	_, err = fs.UpsertEmailTemplate(ctx, string(domain.EmailTemplateSubscriptionRenewalFailed), "custom", "body")
	require.NoError(t, err)
	rows, err = svc.ListMailTemplates(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 5)
	require.Equal(t, "custom", rows[4].Subject)
}

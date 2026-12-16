// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.
package service

// 切片 E3（续费失败/宽限提醒）的 **worker 面**：`MailSendTask` 的四个新字段如何变成
// 模板变量（E3-2）。判据有三条：
//
//  1. 只在 **purpose 匹配**时填 vars——别的 purpose 的任务即使塞了 AmountMillis 也不
//     能替换 `{{amount}}`（否则 register_code 的自定义模板会被静默清空）；
//  2. `{{amount}}` 走 `httpface.FormatUSDFromMilli` 的**整数定点**路径
//     （1e-9 USD → USD 两位小数，绝不经 float）；
//  3. `{{period_end}}` 是 sweep 侧**已格式化**的字符串，worker 原样透传（时区判据在
//     `subLocation()`，见 subscription_sweep_test.go 的格式用例）。

import (
	"context"
	"io"
	"mime/quotedprintable"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// renewalMailBody 取 SMTP 桩收到的原始报文的**正文并解 quoted-printable**：
// go-mail 对含 `=` 或长行的正文用 QP 编码（`=3D` = `=`、软换行 `=\r\n`），
// 断言必须落在解码后的正文上，否则 `amount=1.00` 会以 `amount=3D1.00` 出现。
func renewalMailBody(t *testing.T, raw string) string {
	t.Helper()
	idx := strings.Index(raw, "\r\n\r\n")
	require.GreaterOrEqual(t, idx, 0, "raw mail must contain the header/body separator")
	body := strings.TrimSuffix(raw[idx+4:], "\r\n.\r\n")
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	require.NoError(t, err)
	return string(decoded)
}

// TestMailWorkerDeliverRenewalFailedVars 续费提醒的变量映射（真 SMTP 桩收信）：
// 五个占位符全部由任务字段决定，金额是定点串、周期上界原样透传。
func TestMailWorkerDeliverRenewalFailedVars(t *testing.T) {
	fs := newFakeStore()
	svc, mw := newMailServiceWithWorker(t, fs)
	stub := startTestSTUB(t)
	_, port := stubAddr(stub)
	setMailSettings(t, fs, svc, map[string]string{
		"mail.enabled": "true", "mail.smtp_host": "127.0.0.1", "mail.smtp_port": port,
		"mail.from_address": "from@example.com", "mail.tls": "none",
	})
	// 自定义模板：五个占位符各出现一次，便于逐项断言。
	_, err := fs.UpsertEmailTemplate(context.Background(), string(domain.EmailTemplateSubscriptionRenewalFailed),
		"{{app_name}} renewal failed: {{plan_name}}",
		"plan={{plan_name}} end={{period_end}} grace={{grace_days}} amount={{amount}} app={{app_name}}")
	require.NoError(t, err)

	require.NoError(t, mw.Enqueue(MailSendTask{
		To:      "subscriber@example.com",
		Purpose: domain.EmailTemplateSubscriptionRenewalFailed,
		// 1.5e9 单位 = $1.50。
		PlanName:     "Pro 30d",
		PeriodEnd:    "2027-01-15T10:00:00+08:00",
		GraceDays:    3,
		AmountMillis: 1_500_000_000,
	}))
	select {
	case raw := <-stub.msgs:
		body := renewalMailBody(t, raw)
		require.Contains(t, raw, "Subject: c3api renewal failed: Pro 30d")
		require.Contains(t, body, "plan=Pro 30d")
		require.Contains(t, body, "end=2027-01-15T10:00:00+08:00", "period_end 由 sweep 侧预格式化，worker 原样透传")
		require.Contains(t, body, "grace=3")
		require.Contains(t, body, "amount=1.50")
		require.Contains(t, body, "app=c3api")
		require.NotContains(t, body, "{{")
	case <-time.After(2 * time.Second):
		require.Fail(t, "smtp stub did not receive renewal reminder")
	}

	// 金额判据是**整数定点**（`FormatUSDFromMilli`：÷1e7 折分再格式化）：0.999999999 USD
	// 截到 0.99。若走 float（`UnitsToUSD` + `FormatFloat 'f' 2`）会四舍成 "1.00"——这条
	// 用例就是两条路径的分水岭。
	require.NoError(t, mw.Enqueue(MailSendTask{
		To: "subscriber@example.com", Purpose: domain.EmailTemplateSubscriptionRenewalFailed,
		PlanName: "Pro 30d", PeriodEnd: "2027-01-15T10:00:00+08:00", GraceDays: 3,
		AmountMillis: 999_999_999,
	}))
	select {
	case raw := <-stub.msgs:
		require.Contains(t, renewalMailBody(t, raw), "amount=0.99", "整数定点路径（不四舍、不过 float）")
	case <-time.After(2 * time.Second):
		require.Fail(t, "smtp stub did not receive renewal reminder")
	}
}

// TestMailWorkerDeliverRenewalVarsPurposeScoped 只有该 purpose 填 vars：别的 purpose
// 的任务即使带着金额/套餐字段，模板里的同名字面量也保持原样（反之亦然）。
func TestMailWorkerDeliverRenewalVarsPurposeScoped(t *testing.T) {
	fs := newFakeStore()
	svc, mw := newMailServiceWithWorker(t, fs)
	stub := startTestSTUB(t)
	_, port := stubAddr(stub)
	setMailSettings(t, fs, svc, map[string]string{
		"mail.enabled": "true", "mail.smtp_host": "127.0.0.1", "mail.smtp_port": port,
		"mail.from_address": "from@example.com", "mail.tls": "none",
	})
	_, err := fs.UpsertEmailTemplate(context.Background(), string(domain.EmailTemplateRegisterCode),
		"{{app_name}} code",
		"code={{code}} amount={{amount}} plan={{plan_name}} end={{period_end}} grace={{grace_days}}")
	require.NoError(t, err)

	// register_code 任务**带着** E3 字段：它们不得被填进 vars（purpose-scoped）。
	require.NoError(t, mw.Enqueue(MailSendTask{
		To: "auth@example.com", Purpose: domain.EmailTemplateRegisterCode, Code: "424242", TTLMin: 10,
		PlanName: "Pro 30d", PeriodEnd: "2027-01-15T10:00:00+08:00", GraceDays: 7, AmountMillis: 2_000_000_000,
	}))
	select {
	case raw := <-stub.msgs:
		body := renewalMailBody(t, raw)
		require.Contains(t, body, "code=424242")
		require.Contains(t, body, "amount={{amount}}", "register_code 不认识 {{amount}}（不得清空）")
		require.Contains(t, body, "plan={{plan_name}}")
		require.Contains(t, body, "end={{period_end}}")
		require.Contains(t, body, "grace={{grace_days}}")
		require.NotContains(t, body, "2.00")
	case <-time.After(2 * time.Second):
		require.Fail(t, "smtp stub did not receive register code")
	}

	// 反向：续费任务里的 {{code}}/{{ttl_minutes}} 保持字面量（验证码变量不属于它）。
	_, err = fs.UpsertEmailTemplate(context.Background(), string(domain.EmailTemplateSubscriptionRenewalFailed),
		"{{app_name}}", "code={{code}} ttl={{ttl_minutes}} amount={{amount}}")
	require.NoError(t, err)
	require.NoError(t, mw.Enqueue(MailSendTask{
		To: "subscriber@example.com", Purpose: domain.EmailTemplateSubscriptionRenewalFailed,
		PlanName: "Pro 30d", PeriodEnd: "2027-01-15T10:00:00+08:00", GraceDays: 3, AmountMillis: 1_000_000_000,
	}))
	select {
	case raw := <-stub.msgs:
		body := renewalMailBody(t, raw)
		require.Contains(t, body, "amount=1.00")
		require.Contains(t, body, "code={{code}}")
		require.Contains(t, body, "ttl={{ttl_minutes}}")
	case <-time.After(2 * time.Second):
		require.Fail(t, "smtp stub did not receive renewal reminder")
	}
}

// TestMailWorkerRenewalTemplateMissingRowFallsBackToDefault 缺行（管理面从未编辑）时
// deliver 走内置默认模板：邮件正文不得出现未替换的占位符。
func TestMailWorkerRenewalTemplateMissingRowFallsBackToDefault(t *testing.T) {
	fs := newFakeStore()
	svc, mw := newMailServiceWithWorker(t, fs)
	stub := startTestSTUB(t)
	_, port := stubAddr(stub)
	setMailSettings(t, fs, svc, map[string]string{
		"mail.enabled": "true", "mail.smtp_host": "127.0.0.1", "mail.smtp_port": port,
		"mail.from_address": "from@example.com", "mail.tls": "none",
	})
	require.NoError(t, mw.Enqueue(MailSendTask{
		To: "subscriber@example.com", Purpose: domain.EmailTemplateSubscriptionRenewalFailed,
		PlanName: "Pro 30d", PeriodEnd: "2027-01-15T10:00:00+08:00", GraceDays: 3, AmountMillis: 1_000_000_000,
	}))
	select {
	case raw := <-stub.msgs:
		body := renewalMailBody(t, raw)
		require.Contains(t, raw, "Subject: Your subscription renewal failed")
		require.Contains(t, body, "Pro 30d")
		require.Contains(t, body, "2027-01-15T10:00:00+08:00")
		require.Contains(t, body, "1.00")
		require.NotContains(t, body, "{{")
	case <-time.After(2 * time.Second):
		require.Fail(t, "smtp stub did not receive renewal reminder")
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package turnstile

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// 编译期锚：Provider 必须持续满足 domain.CaptchaProvider 三方法面。
var _ domain.CaptchaProvider = (*Provider)(nil)

const (
	testSecret = "0x4AAAAAAA-secret"
	testToken  = domain.CaptchaToken("0x4AAAAAAA-token")
)

// fakeSiteverify 起假 siteverify：handler 决定状态码与响应体，records 回调拿到
// 解析后的表单（断言"发了什么/没发什么"）。**不碰真实网络**。
func fakeSiteverify(t *testing.T, status int, body string, form func(map[string][]string)) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 生产与测试共用同一个 Verify：这里只断言 wire 形状。
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		values, err := parseForm(string(raw))
		require.NoError(t, err)
		if form != nil {
			form(values)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return &Provider{hc: srv.Client(), endpoint: srv.URL}
}

// parseForm 用标准库解析表单（不在手写 split 上赌 wire 形状）。
func parseForm(raw string) (map[string][]string, error) {
	return url.ParseQuery(raw)
}

// TestVerifySuccessReturnsAction AC-4a：假服务回显 action=login ⇒ ("login", nil)。
// 落点必须在**本包**内——否则测的是假货。
func TestVerifySuccessReturnsAction(t *testing.T) {
	var got map[string][]string
	p := fakeSiteverify(t, http.StatusOK, `{"success":true,"action":"login","challenge_ts":"2026-08-01T00:00:00Z","hostname":"example.com"}`, func(f map[string][]string) {
		got = f
	})

	action, err := p.Verify(context.Background(), testSecret, testToken)
	require.NoError(t, err)
	require.Equal(t, "login", action)

	// 表单恰两字段：secret + response。remoteip（X2）与 idempotency_key（X7）
	// **永不出现在 siteverify 表单**。
	require.Len(t, got, 2, "只允许 secret/response 两个字段：%v", got)
	require.Equal(t, []string{testSecret}, got["secret"])
	require.Equal(t, []string{string(testToken)}, got["response"])
	require.NotContains(t, got, "remoteip")
	require.NotContains(t, got, "idempotency_key")
}

// TestVerifySuccessWithoutAction 响应无 action ⇒ (""，nil)：Cloudflare 只在部分
// 场景回显 action，编排层的比对会把空串判成不符。
func TestVerifySuccessWithoutAction(t *testing.T) {
	p := fakeSiteverify(t, http.StatusOK, `{"success":true}`, nil)
	action, err := p.Verify(context.Background(), testSecret, testToken)
	require.NoError(t, err)
	require.Equal(t, "", action)
}

// TestVerifyRejectedCodes 三个"token 本身不行"的码 ⇒ domain.ErrCaptchaTokenRejected。
func TestVerifyRejectedCodes(t *testing.T) {
	for _, code := range []string{"invalid-input-response", "timeout-or-duplicate", "missing-input-response"} {
		p := fakeSiteverify(t, http.StatusOK, `{"success":false,"error-codes":["`+code+`"]}`, nil)
		action, err := p.Verify(context.Background(), testSecret, testToken)
		require.Empty(t, action)
		require.ErrorIs(t, err, domain.ErrCaptchaTokenRejected, "code=%s 必须归用户侧", code)
	}
}

// TestVerifyTransportCodes 我方不可信的码一律**不是**用户侧错误（上层 503 + Warn）：
// 尤其 bad-request 必须归这里（原文 "Check request format and parameters" 是我方
// 表单格式问题；归 400 会让一次字段改名变成全量静默 400）。
func TestVerifyTransportCodes(t *testing.T) {
	for _, body := range []string{
		`{"success":false,"error-codes":["invalid-input-secret"]}`,
		`{"success":false,"error-codes":["missing-input-secret"]}`,
		`{"success":false,"error-codes":["internal-error"]}`,
		`{"success":false,"error-codes":["bad-request"]}`,
		`{"success":false,"error-codes":["some-future-code"]}`,
		`{"success":false,"error-codes":[]}`,
		`{"success":false}`,
	} {
		p := fakeSiteverify(t, http.StatusOK, body, nil)
		_, err := p.Verify(context.Background(), testSecret, testToken)
		require.Error(t, err, "body=%s", body)
		require.NotErrorIs(t, err, domain.ErrCaptchaTokenRejected, "body=%s 必须归传输/协议故障", body)
	}
}

// TestVerifyTransportFailures 非 2xx / 超长体 / 非 JSON / 连接失败 ⇒ 一律 transport
// 错误，且**错误串不含 secret 与 token**（AC-11 的 provider 面）。
func TestVerifyTransportFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"500", http.StatusInternalServerError, `{"success":true,"action":"login"}`},
		{"403", http.StatusForbidden, `{"success":true,"action":"login"}`},
		{"not json", http.StatusOK, `<html>nope</html>`},
		{"oversized", http.StatusOK, `{"success":true,"padding":"` + strings.Repeat("x", maxBody) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeSiteverify(t, tc.status, tc.body, nil)
			action, err := p.Verify(context.Background(), testSecret, testToken)
			require.Error(t, err)
			require.Empty(t, action)
			require.NotErrorIs(t, err, domain.ErrCaptchaTokenRejected, "我方故障不得归用户侧（否则 503 变 400）")
			require.NotContains(t, err.Error(), testSecret, "错误串不得回显 secret")
			require.NotContains(t, err.Error(), string(testToken), "错误串不得回显 token")
		})
	}

	// 连接失败（端点在但服务已关）：同样是 transport 错误。
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	p := &Provider{hc: srv.Client(), endpoint: srv.URL}
	srv.Close()
	_, err := p.Verify(context.Background(), testSecret, testToken)
	require.Error(t, err)
	require.NotErrorIs(t, err, domain.ErrCaptchaTokenRejected)
}

// TestVerifyRespectsCanceledContext 调用方 ctx 已取消 ⇒ 立即返回错误（"客户端 RST
// ⇒ 出站即刻关闭"的实现面；不 sleep，不测 5s 墙钟）。
func TestVerifyRespectsCanceledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	hc := srv.Client()
	srv.Close()
	p := &Provider{hc: hc, endpoint: srv.URL}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Verify(ctx, testSecret, testToken)
	require.Error(t, err)
	require.NotErrorIs(t, err, domain.ErrCaptchaTokenRejected)
}

// TestProviderIdentity Name/TokenValidity 是 K4 的选路键与 TTL 归属：值即契约。
func TestProviderIdentity(t *testing.T) {
	p := New(&http.Client{})
	require.Equal(t, "turnstile", p.Name())
	require.Equal(t, 5*time.Minute, p.TokenValidity(), "R-4：token 有效期 300s")
	require.Equal(t, officialURL, p.endpoint, "生产端点恒官方地址")
}

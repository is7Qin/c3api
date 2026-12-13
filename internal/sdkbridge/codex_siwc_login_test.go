// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// —— SIWC 登录适配器：类型翻译 + 错误映射（协议行为归 SDK 的测试） ——
//
// 换码本身要打平台令牌端点（`https://auth.openai.com/...`），本包**不**做网络测试：
// 授权成功路径在 service 层用 fake provider 覆盖，这里钉住的是适配层的三件事——
// 双向类型翻译不丢字段、授权 URL 的参数集合、以及「形状失败 → 400 面 / 上游失败 →
// 502 面」的分类映射（含 Body 不出适配器）。

func TestCodexSIWCLoginStartAndAuthorizeURL(t *testing.T) {
	l := NewCodexSIWCLogin()

	p, err := l.Start(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, p.State)
	require.NotEmpty(t, p.Nonce)
	require.NotEmpty(t, p.Verifier, "PKCE 校验值必须随 pending 交给调用方")
	require.NotEmpty(t, p.DeviceID, "DeviceID 是 siwc.device_id 的来源")
	require.Equal(t, "http://127.0.0.1:1455/auth/callback", p.RedirectURI,
		"平台不监听该端口：回调地址是让用户从地址栏复制回来用的")
	require.Empty(t, p.ClientID, "第一轮 client_id 为空（SDK 用 dynamic_agent_client）")
	require.Equal(t, "c3api", p.AgentName, "agent_name_hint 由构造期固定")

	raw := l.AuthorizeURL(*p)
	u, err := url.Parse(raw)
	require.NoError(t, err)
	require.Equal(t, "https://auth.openai.com/api/accounts/authorize", u.Scheme+"://"+u.Host+u.Path)

	q := u.Query()
	require.Equal(t, "dynamic_agent_client", q.Get("client_id"))
	require.Equal(t, "c3api", q.Get("agent_name_hint"), "第一轮带 agent_name_hint")
	require.Equal(t, "code", q.Get("response_type"))
	require.Equal(t, p.RedirectURI, q.Get("redirect_uri"))
	require.Equal(t, "https://api.openai.com/v1", q.Get("resource"))
	require.Contains(t, q.Get("scope"), "chatgpt.tokens.use.direct", "直连范围是登录后可用推理的前提")
	require.Equal(t, p.State, q.Get("state"))
	require.Equal(t, p.Nonce, q.Get("nonce"))
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.NotEmpty(t, q.Get("code_challenge"))
	require.Equal(t, "urn:uuid:"+strings.ToLower(p.DeviceID), q.Get("ext_agent_host_id"))

	// 第二轮：pending.ClientID 已是回调签发的 oaiapp_…，此时不得再带 agent_name_hint。
	next := *p
	next.ClientID = "oaiapp_second_round"
	q2, err := url.Parse(l.AuthorizeURL(next))
	require.NoError(t, err)
	require.Equal(t, "oaiapp_second_round", q2.Query().Get("client_id"))
	require.Empty(t, q2.Query().Get("agent_name_hint"), "第二轮不再声明 agent name")
	require.Equal(t, p.State, q2.Query().Get("state"), "第二轮沿用同一 state/nonce/verifier")
}

// TestCodexSIWCLoginCompleteCallbackShape 回调形状/state 失败必须映射成
// `domain.ErrSIWCCallbackInvalid`（service → 400），且此刻**没有**消费上游 code。
// denied 与 reauth 一样是正常结果，不是错误。
func TestCodexSIWCLoginCompleteCallbackShape(t *testing.T) {
	l := NewCodexSIWCLogin()
	p, err := l.Start(context.Background())
	require.NoError(t, err)

	base := "http://127.0.0.1:1455/auth/callback?code=upstream-code&state=" + url.QueryEscape(p.State)

	t.Run("forged state", func(t *testing.T) {
		status, cred, next, err := l.Complete(context.Background(), *p, strings.Replace(base, p.State, "forged-state", 1))
		require.ErrorIs(t, err, domain.ErrSIWCCallbackInvalid, "伪造 state 是客户端错误（400），不是上游故障")
		require.Empty(t, status)
		require.Nil(t, cred)
		require.Nil(t, next)
	})

	t.Run("non loopback host", func(t *testing.T) {
		_, _, _, err := l.Complete(context.Background(), *p,
			strings.Replace(base, "127.0.0.1", "attacker.example", 1))
		require.ErrorIs(t, err, domain.ErrSIWCCallbackInvalid)
	})

	t.Run("wrong path", func(t *testing.T) {
		_, _, _, err := l.Complete(context.Background(), *p,
			strings.Replace(base, "/auth/callback", "/callback", 1))
		require.ErrorIs(t, err, domain.ErrSIWCCallbackInvalid)
	})

	t.Run("relative url", func(t *testing.T) {
		_, _, _, err := l.Complete(context.Background(), *p, "/auth/callback?code=c&state="+p.State)
		require.ErrorIs(t, err, domain.ErrSIWCCallbackInvalid)
	})

	t.Run("denied is a normal result", func(t *testing.T) {
		status, cred, next, err := l.Complete(context.Background(), *p,
			"http://localhost:1455/auth/callback?error=access_denied&state="+url.QueryEscape(p.State))
		require.NoError(t, err)
		require.Equal(t, domain.SIWCLoginDenied, status)
		require.Nil(t, cred, "拒绝授权不产出任何凭据")
		require.Nil(t, next)
	})
}

// TestMapSIWCLoginError 钉住唯一错误映射表：形状失败走 400 面、scope 缺走独立哨兵、
// 上游失败只搬 Op/StatusCode/RequestID（**Body 不得越过适配层**）。
func TestMapSIWCLoginError(t *testing.T) {
	require.NoError(t, mapSIWCLoginError(nil))

	shape := fmt.Errorf("%w: 回调 URL host 必须是回环地址", codexsdk.ErrSIWCCallbackState)
	require.ErrorIs(t, mapSIWCLoginError(shape), domain.ErrSIWCCallbackInvalid)

	scope := fmt.Errorf("%w: 换码响应缺 scope", codexsdk.ErrSIWCScopeMissing)
	require.ErrorIs(t, mapSIWCLoginError(scope), domain.ErrSIWCScopeMissing)

	upstream := &codexsdk.SIWCError{Op: "exchange", StatusCode: 429,
		Body: []byte(`{"error":"rate_limited","detail":"at-LEAKED-TOKEN-FRAGMENT"}`), RequestID: "req-1"}
	mapped := mapSIWCLoginError(upstream)
	var siwcErr *domain.SIWCError
	require.ErrorAs(t, mapped, &siwcErr)
	require.Equal(t, "exchange", siwcErr.Op)
	require.Equal(t, 429, siwcErr.StatusCode)
	require.Equal(t, "req-1", siwcErr.RequestID)
	require.NotContains(t, mapped.Error(), "LEAKED", "上游响应体不得越过适配层")
	require.NotContains(t, mapped.Error(), "rate_limited", "上游响应体不得越过适配层")

	other := errors.New("network down")
	require.ErrorIs(t, mapSIWCLoginError(other), other)
}

// TestSIWCCredentialFromSDKKeepsEveryField 逐字段翻译：新增字段时这里必须先红
// （结构体转换会让新字段静默丢失）。
func TestSIWCCredentialFromSDKKeepsEveryField(t *testing.T) {
	want := codexsdk.SIWCCredential{
		ClientID: "oaiapp_x", DeviceID: "device-x", Scope: "openid chatgpt.tokens.use.direct",
		RedirectURI: "http://127.0.0.1:1455/auth/callback", IDToken: "id-tok",
		AccessToken: "at", RefreshToken: "rt",
		ExpiresAt:         time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
		EarliestRefreshAt: time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC),
		Subject:           "sub-1", Email: "user@example.com",
	}
	got := siwcCredentialFromSDK(want)
	require.Equal(t, domain.SIWCCredential{
		ClientID: want.ClientID, DeviceID: want.DeviceID, Scope: want.Scope,
		RedirectURI: want.RedirectURI, IDToken: want.IDToken,
		AccessToken: want.AccessToken, RefreshToken: want.RefreshToken,
		ExpiresAt: want.ExpiresAt, EarliestRefreshAt: want.EarliestRefreshAt,
		Subject: want.Subject, Email: want.Email,
	}, got)
}

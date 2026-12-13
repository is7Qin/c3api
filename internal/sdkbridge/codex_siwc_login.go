// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"fmt"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// —— SIWC（Sign in with ChatGPT）登录协议面 ——
//
// 协议实现全部在 codex-sdk（`SIWCLogin`：authorize URL / 回调校验 / 换码 / 再授权），
// 本文件是**唯一**把 codexsdk 的登录类型翻译成 domain 类型的适配点（codexsdk import
// 仅限本包，同 codex.go / codex_login.go）。边界纪律与设备码登录逐条同形：
//
//   - state 走返回值（authorized / reauth_required / denied），**错误只留给真实失败**；
//   - 回调形状校验是服务的**唯一实现**（SDK），适配器不复制第二份判据——它只做
//     `ErrSIWCCallbackState` → `domain.ErrSIWCCallbackInvalid` 的映射；
//   - `*codexsdk.SIWCError` 的 **Body 不越过本层**：domain 载体只留 Op / StatusCode /
//     RequestID（上游响应体可能含令牌片段/自由文本，spec §6 凭据边界）。

// siwcAgentName 是授权页的 agent_name_hint（SDK 默认值也是 "c3api"，这里显式传，
// 让"网关以谁的名义登录"只有一个可读的常量）。
const siwcAgentName = "c3api"

// CodexSIWCLogin SIWC 登录适配器（无状态；并发安全——SDK client 无可变状态）。
type CodexSIWCLogin struct {
	client *codexsdk.SIWCLogin
}

// NewCodexSIWCLogin 构造 SIWC 登录适配器（**生产唯一入口**）。
//
// 不暴露 SDK 选项：issuer / 超时 / HTTP client 全用 SDK 默认（本切片零配置键，
// spec §2 非目标）。测试经同包 newCodexSIWCLogin 注入自定义 client。
func NewCodexSIWCLogin() *CodexSIWCLogin {
	return &CodexSIWCLogin{client: codexsdk.NewSIWCLogin(codexsdk.WithSIWCAgentName(siwcAgentName))}
}

// newCodexSIWCLogin 注入已构造的 SDK client（**测试专用**；同包内可见）。
func newCodexSIWCLogin(client *codexsdk.SIWCLogin) *CodexSIWCLogin {
	return &CodexSIWCLogin{client: client}
}

// Start 生成一次待授权会话（state / nonce / PKCE verifier / device_id，**无网络**）。
//
// 生成的 pending 原样交给浏览器持有——网关不落任何中转状态，因此这里也没有会话
// 清理逻辑（无服务端会话 = 无 TTL 语义）。
func (l *CodexSIWCLogin) Start(ctx context.Context) (*domain.SIWCPending, error) {
	p, err := l.client.Start(ctx)
	if err != nil {
		return nil, err
	}
	out := siwcPendingFromSDK(p)
	return &out, nil
}

// AuthorizeURL 构造授权页 URL（**唯一**真值来源在 SDK；本方法只做类型翻译）。
// 第二轮（pending.ClientID 已是回调签发的 oaiapp_…）走同一入口。
func (l *CodexSIWCLogin) AuthorizeURL(p domain.SIWCPending) string {
	return l.client.AuthorizeURL(siwcPendingToSDK(p))
}

// Complete 校验回调 URL 并换码（**先校验形状，再消费上游 code**——顺序在 SDK 内，
// 形状/state 失败一律 `domain.ErrSIWCCallbackInvalid`，此时上游 code 未被消费）。
//
// 返回：
//   - authorized：cred 非 nil（落库材料）；
//   - reauth_required：next 非 nil（ClientID 已换成回调签发的 oaiapp_…，可直接再
//     次调 AuthorizeURL）；换码 400 invalid_grant 是文档认可的常态，不是错误；
//   - denied：用户在授权页拒绝，不是错误；
//   - 其余失败：`domain.ErrSIWCCallbackInvalid`（400 面）/ `domain.ErrSIWCScopeMissing`
//     （502 面 + 提示）/ `*domain.SIWCError`（502 面 + status/request_id）。
func (l *CodexSIWCLogin) Complete(ctx context.Context, p domain.SIWCPending, callbackURL string) (domain.SIWCLoginStatus, *domain.SIWCCredential, *domain.SIWCPending, error) {
	res, err := l.client.Complete(ctx, siwcPendingToSDK(p), callbackURL)
	if err != nil {
		return "", nil, nil, mapSIWCLoginError(err)
	}
	switch res.Status {
	case codexsdk.SIWCStatusAuthorized:
		if res.Cred == nil {
			return "", nil, nil, errors.New("sdkbridge: SIWC authorized 结果缺少凭据")
		}
		cred := siwcCredentialFromSDK(*res.Cred)
		return domain.SIWCLoginAuthorized, &cred, nil, nil
	case codexsdk.SIWCStatusReauthRequired:
		if res.Pending == nil {
			return "", nil, nil, errors.New("sdkbridge: SIWC reauth_required 结果缺少 pending")
		}
		next := siwcPendingFromSDK(*res.Pending)
		return domain.SIWCLoginReauthRequired, nil, &next, nil
	case codexsdk.SIWCStatusDenied:
		return domain.SIWCLoginDenied, nil, nil, nil
	default:
		// 未知状态 = SDK 契约扩展了枚举而网关没跟上：显式失败，绝不猜成某个终态。
		return "", nil, nil, fmt.Errorf("sdkbridge: 未知 SIWC 登录状态 %q", res.Status)
	}
}

// mapSIWCLoginError 把 SDK 的错误分类翻译成 domain 契约（**唯一**映射点）。
//
// `ErrSIWCCallbackState` 的 cause 文本只含形状原因（"回调 host 必须是回环地址" /
// "回调 state 与 pending 不匹配"），不含 state / code / verifier 值，因此可以随
// 错误链进日志；**Body 不进**：`*codexsdk.SIWCError` 只搬三个标量。
func mapSIWCLoginError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, codexsdk.ErrSIWCCallbackState):
		return fmt.Errorf("%w: %w", domain.ErrSIWCCallbackInvalid, err)
	case errors.Is(err, codexsdk.ErrSIWCScopeMissing):
		return fmt.Errorf("%w: %w", domain.ErrSIWCScopeMissing, err)
	}
	var se *codexsdk.SIWCError
	if errors.As(err, &se) {
		return &domain.SIWCError{Op: se.Op, StatusCode: se.StatusCode, RequestID: se.RequestID}
	}
	return err
}

// siwcPendingToSDK / siwcPendingFromSDK 是登录状态类型的**双向**翻译（字段同名同义）。
func siwcPendingToSDK(p domain.SIWCPending) codexsdk.SIWCPending {
	return codexsdk.SIWCPending{
		State:       p.State,
		Nonce:       p.Nonce,
		Verifier:    p.Verifier,
		DeviceID:    p.DeviceID,
		RedirectURI: p.RedirectURI,
		ClientID:    p.ClientID,
		AgentName:   p.AgentName,
	}
}

func siwcPendingFromSDK(p codexsdk.SIWCPending) domain.SIWCPending {
	return domain.SIWCPending{
		State:       p.State,
		Nonce:       p.Nonce,
		Verifier:    p.Verifier,
		DeviceID:    p.DeviceID,
		RedirectURI: p.RedirectURI,
		ClientID:    p.ClientID,
		AgentName:   p.AgentName,
	}
}

// siwcCredentialFromSDK 把落库材料翻译成 domain 类型（逐字段显式，不用结构体转换：
// 两侧字段集合由各自契约决定，隐式转换会在任一侧加字段时静默丢掉新字段）。
func siwcCredentialFromSDK(c codexsdk.SIWCCredential) domain.SIWCCredential {
	return domain.SIWCCredential{
		ClientID:          c.ClientID,
		DeviceID:          c.DeviceID,
		Scope:             c.Scope,
		RedirectURI:       c.RedirectURI,
		IDToken:           c.IDToken,
		AccessToken:       c.AccessToken,
		RefreshToken:      c.RefreshToken,
		ExpiresAt:         c.ExpiresAt,
		EarliestRefreshAt: c.EarliestRefreshAt,
		Subject:           c.Subject,
		Email:             c.Email,
	}
}

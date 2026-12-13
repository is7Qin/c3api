// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
	"github.com/is7qin/c3api/pkg/logx"
)

// —— SIWC（Sign in with ChatGPT）登录编排 ——
//
// 与设备码登录（codex_login.go）同族但**流程不同**：没有 device code、没有轮询、
// 也**没有服务端会话**——`Start` 只生成一次待授权状态（state/nonce/PKCE verifier/
// device_id），由浏览器持有；`Complete` 由浏览器把回调 URL 与 pending 一起送回。
// 因此本文件没有 Redis 会话、没有 TTL、没有清理 goroutine：无状态是设计，不是遗漏。
//
// 三层职责：本层只做「校验顺序 → 调适配器 → 落库 → 分类错误」；协议实现（授权页
// URL、回调形状/state 校验、换码、两轮再授权）全在 codex-sdk，经
// internal/sdkbridge.CodexSIWCLogin 翻译成 domain 类型——本包不 import codexsdk。

// SIWCProvider 是 SIWC 登录协议面（internal/sdkbridge.CodexSIWCLogin 实现）。
//
// 语义要点（都落在适配器/SDK 侧，本层只消费）：
//   - Start 无网络，产出的 pending 原样交给浏览器；
//   - Complete 先校验回调形状/state、再消费 code（伪造 state ⇒ 不换码）；
//   - authorized/reauth_required/denied 是**返回状态**，不是错误；错误只留给真实
//     失败（形状非法 / scope 缺失 / 上游失败）。
type SIWCProvider interface {
	Start(ctx context.Context) (*domain.SIWCPending, error)
	AuthorizeURL(p domain.SIWCPending) string
	Complete(ctx context.Context, p domain.SIWCPending, callbackURL string) (domain.SIWCLoginStatus, *domain.SIWCCredential, *domain.SIWCPending, error)
}

// SIWCLoginAuthorization 一次「发起登录」的结果（handler 直接投影成 wire 值）。
// Pending 是值类型：调用方拿到的就是完整快照，不与 Service 共享可变状态。
type SIWCLoginAuthorization struct {
	AuthorizeURL string
	Pending      domain.SIWCPending
}

// SIWCLoginCompletion 一次「完成登录」的结果。status 决定其余字段是否有意义：
//   - authorized：AccountID/AccountName/Email/CodexAccountID/Imported 有值（已落库）；
//   - reauth_required：AuthorizeURL + Pending 有值（走第二轮授权，**不落库**）；
//   - denied：其余字段全空（用户在授权页拒绝）。
type SIWCLoginCompletion struct {
	Status         domain.SIWCLoginStatus
	AuthorizeURL   string
	Pending        *domain.SIWCPending
	AccountID      int64
	AccountName    string
	Email          string
	CodexAccountID string
	Imported       bool
}

// siwcProvider 取已装配的 SIWC 协议面；未装配 ⇒ 503（A19 的 not-wired 契约：
// 与其它登录面同款 fail-closed，不 panic、不静默降级）。
func (s *Service) siwcProvider() (SIWCProvider, error) {
	if s.siwcLogin == nil {
		return nil, fmt.Errorf("%w: SIWC 登录未装配", serviceerr.ErrUnavailable)
	}
	return s.siwcLogin, nil
}

// StartSIWCLogin 发起一轮 SIWC 登录：模板/分组/代理先校验，再生成待授权状态。
//
// 校验顺序与 CompleteDeviceLogin 一致（非法模板/分组/代理 ⇒ 在**任何**上游交互
// 之前失败），因此拿到的 authorize URL 一定对应一个可落库的配置。
func (s *Service) StartSIWCLogin(ctx context.Context, tplID int64, groupID, proxyID *int64) (*SIWCLoginAuthorization, error) {
	p, err := s.siwcProvider()
	if err != nil {
		return nil, err
	}
	if err := s.checkCodexImportTemplate(ctx, &tplID, credential.TypeSIWC); err != nil {
		return nil, err
	}
	if err := s.checkSIWCLoginScope(ctx, groupID, proxyID); err != nil {
		return nil, err
	}
	pending, err := p.Start(ctx)
	if err != nil {
		s.log.Warn("siwc login: start failed", logx.Error(err))
		return nil, fmt.Errorf("%w: 授权会话生成失败", serviceerr.ErrUpstream)
	}
	// 生成器（SDK）不变量：state 与 PKCE verifier 必非空。缺任一项 ⇒ 装配缺陷，
	// 不把半成品交给浏览器（否则用户在授权页走完一轮才发现无法换码）。
	if pending == nil || pending.State == "" || pending.Verifier == "" {
		s.log.Warn("siwc login: start returned incomplete pending")
		return nil, fmt.Errorf("%w: 授权会话生成失败", serviceerr.ErrUpstream)
	}
	s.log.Info("siwc login: start", logx.Int64("template_id", tplID))
	return &SIWCLoginAuthorization{AuthorizeURL: p.AuthorizeURL(*pending), Pending: *pending}, nil
}

// CompleteSIWCLogin 完成一轮 SIWC 登录：校验必填 → 模板/分组/代理 → 一次换码 →
// 落库（或返回再授权/拒绝）。**同一 code 只尝试一次**：上游拒绝后不允许重试。
//
// 顺序是契约：模板/分组/代理都在换码**之前**校验——回调 URL 里的授权码只能消费
// 一次，非法代理若拖到落库才报，就把用户的码烧了。
func (s *Service) CompleteSIWCLogin(ctx context.Context, pending domain.SIWCPending, callbackURL string, tplID int64, groupID, proxyID *int64) (*SIWCLoginCompletion, error) {
	p, err := s.siwcProvider()
	if err != nil {
		return nil, err
	}
	// pending 由客户端回传（无服务端会话）：缺 state/verifier 是**请求缺字段**
	// （400），不能让 SDK 当成普通失败报成 502。
	if pending.State == "" || pending.Verifier == "" || callbackURL == "" {
		return nil, fmt.Errorf("%w: pending.state / pending.verifier / callback_url 必填", ErrInvalidInput)
	}
	if err := s.checkCodexImportTemplate(ctx, &tplID, credential.TypeSIWC); err != nil {
		return nil, err
	}
	if err := s.checkSIWCLoginScope(ctx, groupID, proxyID); err != nil {
		return nil, err
	}
	status, cred, next, err := p.Complete(ctx, pending, callbackURL)
	if err != nil {
		return nil, s.siwcCompleteErr(err)
	}
	switch status {
	case domain.SIWCLoginDenied:
		// 用户在授权页拒绝：正常结果，不落库、不记错误（客户端的操作，不是故障）。
		return &SIWCLoginCompletion{Status: status}, nil
	case domain.SIWCLoginReauthRequired:
		if next == nil {
			return nil, fmt.Errorf("%w: 再授权会话缺失，请重新登录", serviceerr.ErrUpstream)
		}
		// 第二轮沿用同一 state/nonce/verifier，只把 client_id 换成回调签发的
		// oaiapp_…；本层不写库（还没有凭据）。
		s.log.Info("siwc login: reauth required", logx.Int64("template_id", tplID))
		return &SIWCLoginCompletion{Status: status, AuthorizeURL: p.AuthorizeURL(*next), Pending: next}, nil
	case domain.SIWCLoginAuthorized:
		// 落到下面的落库路径。
	default:
		return nil, fmt.Errorf("service: 未知 SIWC 登录状态 %q", status)
	}
	if cred == nil {
		return nil, fmt.Errorf("%w: 登录响应缺少凭据，请重新登录", serviceerr.ErrUpstream)
	}
	row, err := siwcImportRow(*cred)
	if err != nil {
		s.log.Warn("siwc login: credential bundle rejected", logx.Error(err))
		// 校验文案是导入面词汇（siwc_*）：对外给可操作提示，细节只进日志。
		return nil, fmt.Errorf("%w: 登录响应凭据不完整，请重新登录", serviceerr.ErrUpstream)
	}
	// 落库复用设备码登录/批量导入的**同一**核心（新建/更新/软删复活/同键冲突
	// 四态同一实现）；配置面只带代理（SIWC 登录面没有其它配置入参）。
	outcomes := s.importCodexAccounts(ctx, []codexImportRow{row}, tplID, groupID, credential.TypeSIWC,
		domain.CodexImportConfig{ProxyID: proxyID})
	if len(outcomes) != 1 {
		return nil, fmt.Errorf("service: SIWC 登录落库结果缺失")
	}
	out := outcomes[0]
	if out.Err != nil {
		s.log.Warn("siwc login: import failed", logx.String("email", cred.Email), logx.Error(out.Err))
		// 冲突（同键已存在/跨类型同键）可操作；存储故障是服务器故障。上游授权码
		// 已消费，两者都要求重新登录，但状态码不能混（409 vs 5xx）。
		if errors.Is(out.Err, ErrConflict) {
			return nil, fmt.Errorf("%w: 登录成功但账号写入失败——请在账号列表确认或重新登录", ErrConflict)
		}
		return nil, out.Err
	}
	s.log.Info("siwc login: imported",
		logx.Int64("account_id", out.AccountID), logx.Int64("template_id", tplID),
		logx.Bool("imported", out.Imported))
	return &SIWCLoginCompletion{
		Status: status, AccountID: out.AccountID, AccountName: out.AccountName,
		Email: cred.Email, CodexAccountID: cred.Subject, Imported: out.Imported,
	}, nil
}

// checkSIWCLoginScope 分组存在性 + 出口代理值域/可绑（在**任何**上游交互之前）。
//
// 三个判据都复用既有唯一实现，不新写第二份：`checkGroupsExist`（组不存在 ⇒ 404）、
// `validateCodexImportConfig`（`proxy_id < 0` ⇒ 400；0/缺省 = 直连）、
// `resolveBindableProxy`（越界 ⇒ 404，绑定谓词与创建/导入同源）。
func (s *Service) checkSIWCLoginScope(ctx context.Context, groupID, proxyID *int64) error {
	if groupID != nil {
		if err := s.checkGroupsExist(ctx, []int64{*groupID}); err != nil {
			return err
		}
	}
	cfg := domain.CodexImportConfig{ProxyID: proxyID}
	if err := validateCodexImportConfig(cfg); err != nil {
		return err
	}
	return s.resolveBindableProxy(ctx, cfg.ProxyID, scopeSupplierUID(ctx))
}

// siwcImportRow 把登录材料组装成共享导入行（校验唯一入口在 newSIWCOAuthRow）。
//
// subject/email 来自 id_token claims：缺任一项幂等键就不成立（`(codex_email,
// codex_account_id)`），因此拒绝落库而不是写一行无法再命中的账号。
func siwcImportRow(cred domain.SIWCCredential) (codexImportRow, error) {
	profile, err := siwcProfileJSON(cred)
	if err != nil {
		return codexImportRow{}, err
	}
	var expires *time.Time
	if !cred.ExpiresAt.IsZero() {
		t := cred.ExpiresAt
		expires = &t
	}
	return newSIWCOAuthRow(0, cred.Email, cred.Subject, cred.AccessToken, cred.RefreshToken, expires, profile)
}

// siwcSubtree 是 `codex_identity.siwc` 的 wire 形态。键名与 domain.SIWCCredential
// 的 JSON 标签一致，因此读回时由 `domain.CredentialFromExt` 一处反序列化。
//
// **刻意不含** access_token / refresh_token / expires_at：它们的运行时真值是
// oauth 三列（§4.2 持久化面），子树只是登录当次材料；两处都当真值会让重登与
// SDK 自轮转对不上（旧 client_id 配新 RT ⇒ invalid_grant 判死）。
type siwcSubtree struct {
	ClientID          string `json:"client_id"`
	DeviceID          string `json:"device_id"`
	Scope             string `json:"scope"`
	RedirectURI       string `json:"redirect_uri"`
	IDToken           string `json:"id_token"`
	Subject           string `json:"subject"`
	Email             string `json:"email"`
	EarliestRefreshAt string `json:"earliest_refresh_at,omitempty"`
}

// siwcProfileJSON 组装 siwc 子树。earliest_refresh_at 缺失（零值）时省略——
// 「未知」不能写成 1970 年，否则 SDK 侧会把它当成一个已过去的可刷新时刻。
func siwcProfileJSON(cred domain.SIWCCredential) ([]byte, error) {
	sub := siwcSubtree{
		ClientID:    cred.ClientID,
		DeviceID:    cred.DeviceID,
		Scope:       cred.Scope,
		RedirectURI: cred.RedirectURI,
		IDToken:     cred.IDToken,
		Subject:     cred.Subject,
		Email:       cred.Email,
	}
	if !cred.EarliestRefreshAt.IsZero() {
		sub.EarliestRefreshAt = cred.EarliestRefreshAt.UTC().Format(time.RFC3339)
	}
	return json.Marshal(sub)
}

// siwcCompleteErr 把失败分类映射成 HTTP 面契约（spec §5.3）。
//
// 日志只写分类字段：**callback URL / code / verifier / 上游 Body 一律不进日志**。
// `*domain.SIWCError` 只有 Op/StatusCode/RequestID 三个标量可记（Body 已在适配层
// 丢弃）——这是 A12③ 的可观测边界。
func (s *Service) siwcCompleteErr(err error) error {
	var siwcErr *domain.SIWCError
	switch {
	case errors.Is(err, domain.ErrSIWCCallbackInvalid):
		// 形状/state 失败：客户端可修（复制正确的地址、别改 state），映射 400。
		// cause 文本只含形状原因（不含 state/code/verifier 值），可进日志。
		s.log.Warn("siwc login: callback rejected", logx.Error(err))
		return fmt.Errorf("%w: 回调 URL 非法或 state 不匹配", ErrInvalidInput)
	case errors.Is(err, domain.ErrSIWCScopeMissing):
		// 常态化的账号侧配置问题：给出可操作提示（计划用量未开启），仍是上游面 502。
		s.log.Warn("siwc login: exchange failed: scope missing")
		return fmt.Errorf("%w: 授权未包含直连范围（chatgpt.tokens.use.direct）——请确认 ChatGPT 计划已开启用量", serviceerr.ErrUpstream)
	case errors.As(err, &siwcErr):
		s.log.Warn("siwc login: exchange rejected",
			logx.String("op", siwcErr.Op), logx.Int("status", siwcErr.StatusCode),
			logx.String("request_id", siwcErr.RequestID))
		return fmt.Errorf("%w: 换码失败（上游不可用）", serviceerr.ErrUpstream)
	default:
		s.log.Warn("siwc login: exchange failed", logx.Error(err))
		return fmt.Errorf("%w: 换码失败（上游不可用）", serviceerr.ErrUpstream)
	}
}

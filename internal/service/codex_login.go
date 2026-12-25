// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
	"github.com/is7qin/c3api/pkg/logx"
)

// CodexLoginProvider implements one device-code request and one authorization
// check per call. An authorized check also exchanges the grant for tokens.
type CodexLoginProvider interface {
	StartDeviceFlow(ctx context.Context) (*domain.CodexDeviceCode, error)
	PollDeviceFlow(ctx context.Context, authID, userCode string) (domain.CodexLoginStatus, *domain.CodexLoginTokens, error)
}

type BPSLoginProvider interface {
	CodexLoginProvider
	GenerateProfile() ([]byte, error)
}

func (s *Service) loginProvider(provider domain.DeviceLoginProvider) (CodexLoginProvider, credential.Type, error) {
	if provider == "" {
		provider = domain.DeviceLoginCodex
	}
	switch provider {
	case domain.DeviceLoginCodex:
		if s.codexLogin == nil {
			return nil, "", fmt.Errorf("%w: codex 设备码登录未装配", serviceerr.ErrUnavailable)
		}
		return s.codexLogin, credential.TypeCodexOAuth, nil
	case domain.DeviceLoginBPS:
		if s.bpsLogin == nil {
			return nil, "", fmt.Errorf("%w: BPS 设备码登录未装配", serviceerr.ErrUnavailable)
		}
		return s.bpsLogin, credential.TypeBPS, nil
	default:
		return nil, "", fmt.Errorf("%w: unknown login provider %q", ErrInvalidInput, provider)
	}
}

// StartDeviceLogin is the shared ChatGPT/BPS entry point. It only requests a
// device code and never starts a background poll.
func (s *Service) StartDeviceLogin(ctx context.Context, provider domain.DeviceLoginProvider) (*domain.CodexLoginChallenge, error) {
	p, _, err := s.loginProvider(provider)
	if err != nil {
		return nil, err
	}
	code, err := p.StartDeviceFlow(ctx)
	if err != nil {
		s.log.Warn("device login: start flow failed", logx.Error(err))
		// 上游细节只进日志：认证端点错误体可能含内部追踪串，不透给客户端。
		return nil, fmt.Errorf("%w: 设备码申请失败（上游不可用）", serviceerr.ErrUpstream)
	}
	interval := int(code.Interval.Seconds())
	if interval <= 0 {
		interval = 5
	}
	return &domain.CodexLoginChallenge{
		DeviceAuthID: code.AuthID, UserCode: code.UserCode,
		VerificationURL: code.VerificationURL,
		IntervalSeconds: interval, ExpiresInSeconds: int(code.ExpiresIn.Seconds()),
	}, nil
}

// 登录只接收代理和归属，不把它们塞进设备凭据或 SIWC pending。
// 模板校验后、授权前确认分组和绑定；落库使用本次校验的同一份配置。
func (s *Service) prepareLogin(ctx context.Context, groupID *int64, binding *domain.CodexImportConfig) (domain.CodexImportConfig, error) {
	var cfg domain.CodexImportConfig
	if groupID != nil {
		if err := s.checkGroupsExist(ctx, []int64{*groupID}); err != nil {
			return cfg, err
		}
	}
	if binding != nil {
		cfg.ProxyID, cfg.ProxyIDs = binding.ProxyID, binding.ProxyIDs
		cfg.SupplierUserID = binding.SupplierUserID
	}
	resolved, err := s.prepareCodexImport(ctx, cfg)
	if err != nil || cfg.SupplierUserID == nil {
		return resolved, err
	}
	// 显式目标在发起/换码前预检，避免烧掉一次性授权；新建事务仍锁行复核。
	u, err := s.GetUser(ctx, *resolved.SupplierUserID)
	if errors.Is(err, ErrNotFound) {
		return resolved, ErrInvalidInput
	}
	if err != nil {
		return resolved, err
	}
	if !domain.CanOwnSupplierAccount(u.Role, u.Status) {
		return resolved, ErrInvalidInput
	}
	return resolved, nil
}

// CompleteDeviceLogin validates the local template/group/owner/proxy before performing
// exactly one upstream poll. For an authorized BPS login, the provider SDK
// generates the DeviceProfile server-side before persistence. Pending is
// returned to the browser for a manual retry; no service-side timer, Redis
// session, or automatic request exists.
//
// 分组与绑定都必须在 PollDeviceFlow 之前校验，上游授权码只能消费一次。
func (s *Service) CompleteDeviceLogin(ctx context.Context, provider domain.DeviceLoginProvider, authID, userCode string, tplID int64, groupID *int64, binding *domain.CodexImportConfig) (*domain.CodexLoginResult, error) {
	p, credType, err := s.loginProvider(provider)
	if err != nil {
		return nil, err
	}
	if authID == "" || userCode == "" {
		return nil, fmt.Errorf("%w: device_auth_id 与 user_code 必填", ErrInvalidInput)
	}
	if err := s.checkCodexImportTemplate(ctx, &tplID, credType); err != nil {
		return nil, err
	}
	cfg, err := s.prepareLogin(ctx, groupID, binding)
	if err != nil {
		return nil, err
	}
	status, tokens, err := p.PollDeviceFlow(ctx, authID, userCode)
	if err != nil {
		s.log.Warn("device login: poll failed", logx.Error(err))
		return nil, fmt.Errorf("%w: 设备码轮询失败（上游不可用）", serviceerr.ErrUpstream)
	}
	switch status {
	case domain.CodexLoginPending, domain.CodexLoginExpired, domain.CodexLoginDenied:
		return &domain.CodexLoginResult{Status: status}, nil
	case domain.CodexLoginAuthorized:
	default:
		return nil, fmt.Errorf("service: 未知设备码登录状态 %q", status)
	}
	var profile []byte
	if credType == credential.TypeBPS {
		profile, err = s.bpsLogin.GenerateProfile()
		if err != nil {
			return nil, fmt.Errorf("%w: BPS profile 生成失败", serviceerr.ErrUpstream)
		}
	}
	return s.importOAuthLogin(ctx, tokens, tplID, groupID, credType, profile, cfg)
}

// Only after authorization: a rejected write (including an owner no longer
// eligible under lock) cannot be fixed by resubmitting the same grant. Keep
// preflight and callback errors at 400 and storage failures at 5xx.
func loginImportError(err error) error {
	if errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalidInput) {
		return fmt.Errorf("%w: 登录成功但账号写入失败——请在账号列表确认或重新登录", ErrConflict)
	}
	return err
}

func (s *Service) importOAuthLogin(ctx context.Context, tokens *domain.CodexLoginTokens, tplID int64, groupID *int64, credType credential.Type, profile []byte, cfg domain.CodexImportConfig) (*domain.CodexLoginResult, error) {
	if tokens == nil {
		return nil, fmt.Errorf("%w: 登录响应缺少凭据，请重新登录", serviceerr.ErrUpstream)
	}
	var row codexImportRow
	var err error
	if credType == credential.TypeBPS {
		row, err = newBPSOAuthRow(0, tokens.Email, tokens.AccountID, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, profile)
	} else {
		row, err = newCodexOAuthRow(0, tokens.Email, tokens.AccountID, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt)
	}
	if err != nil {
		s.log.Warn("device login: token bundle rejected", logx.Error(err))
		// 校验文案是导入面词汇（codex_oauth_*）：对外给可操作提示，细节只进日志。
		return nil, fmt.Errorf("%w: 登录响应凭据不完整，请重新登录", serviceerr.ErrUpstream)
	}
	// 代理已在上面（轮询前）校验过；这里只把同一份配置交给共享落库核心，
	// 「仅新建行生效」的语义由 importCodexRow 承担（已存在账号只更新凭据列）。
	outcomes := s.importCodexAccounts(ctx, []codexImportRow{row}, tplID, groupID, credType, cfg)
	if len(outcomes) != 1 {
		return nil, fmt.Errorf("service: 设备码登录落库结果缺失")
	}
	out := outcomes[0]
	if out.Err != nil {
		s.log.Warn("device login: import failed", logx.String("email", tokens.Email), logx.Error(out.Err))
		return nil, loginImportError(out.Err)
	}
	return &domain.CodexLoginResult{
		Status: domain.CodexLoginAuthorized, AccountID: out.AccountID,
		AccountName: out.AccountName, Email: tokens.Email,
		CodexAccountID: tokens.AccountID, Imported: out.Imported,
	}, nil
}

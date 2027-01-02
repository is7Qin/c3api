// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

// OrderConfirmationLimiter 按操作者限流，不接收订单或口令。
type OrderConfirmationLimiter interface {
	AllowOrderConfirmation(context.Context, int64) (bool, error)
}

// verifyOrderOperator 在查单、持锁前只校验本次请求；写事务仍须复核操作者身份和版本。
func (s *Service) verifyOrderOperator(ctx context.Context, actor domain.FundsActor, password string) error {
	if actor.UserID <= 0 {
		return ErrForbidden
	}
	if password == "" || auth.ValidatePasswordLen(password) != nil {
		return ErrInvalidInput
	}
	if s.orderConfirmations == nil || isTypedNil(s.orderConfirmations) {
		return ErrUnavailable
	}
	allowed, err := s.orderConfirmations.AllowOrderConfirmation(ctx, actor.UserID)
	if err != nil {
		return ErrUnavailable
	}
	if !allowed {
		return ErrTooManyRequests
	}
	u, err := s.store.GetUser(ctx, actor.UserID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if u == nil || u.Status != domain.UserStatusActive || u.Role != domain.RolePlatformAdmin ||
		u.TokenVersion != actor.TokenVersion || !auth.VerifyPassword(u.PasswordHash, password) {
		return ErrForbidden
	}
	return nil
}

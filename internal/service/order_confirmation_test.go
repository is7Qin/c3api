// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
)

type orderAuthSpy struct {
	*fakeStore
	actor         domain.FundsActor
	limited, read []int64
	orderReads    int
	blocked       bool
	limitErr      error
	userErr       error
}

func (p *orderAuthSpy) AllowOrderConfirmation(_ context.Context, uid int64) (bool, error) {
	p.limited = append(p.limited, uid)
	return !p.blocked, p.limitErr
}

func (p *orderAuthSpy) GetUser(ctx context.Context, uid int64) (*domain.User, error) {
	p.read = append(p.read, uid)
	if p.userErr != nil {
		return nil, p.userErr
	}
	return p.fakeStore.GetUser(ctx, uid)
}

func (p *orderAuthSpy) GetOrderByID(ctx context.Context, id int64) (*domain.Order, error) {
	p.orderReads++
	return p.fakeStore.GetOrderByID(ctx, id)
}

func TestVerifyOrderOperator(t *testing.T) {
	ctx := context.Background()
	password := " " + strings.Repeat("测", 23) + "x "
	require.Equal(t, 72, len(password))
	hash, err := auth.HashPassword(password)
	require.NoError(t, err)
	const targetPassword = "synthetic-target"
	targetHash, err := auth.HashPassword(targetPassword)
	require.NoError(t, err)
	actor := domain.FundsActor{UserID: 17, TokenVersion: 3}
	admin := domain.User{ID: 17, Role: domain.RolePlatformAdmin, Status: domain.UserStatusActive, TokenVersion: 3, PasswordHash: hash}
	target := domain.User{ID: 18, Role: domain.RoleUser, Status: domain.UserStatusActive, PasswordHash: targetHash}
	dbErr := errors.New("user store unavailable")

	t.Run("missing limiter", func(t *testing.T) {
		p := &orderAuthSpy{fakeStore: newFakeStore()}
		for _, limiter := range []OrderConfirmationLimiter{nil, (*orderAuthSpy)(nil)} {
			s := New(Deps{Store: p, EmailCodeStore: testEmailCodes, OrderConfirmations: limiter})
			require.Equal(t, ErrUnavailable, s.verifyOrderOperator(ctx, actor, password))
		}
		require.Empty(t, p.read)
		require.Zero(t, p.orderReads)
	})

	once := []int64{17} // 限流、读库均只认操作者，不能查受益人。
	for _, tc := range []struct {
		name, password string
		change         func(*orderAuthSpy)
		want           error
		limits, reads  []int64
	}{
		{"operator with spaces and 72 bytes", password, nil, nil, once, once},
		{"target password", targetPassword, nil, ErrForbidden, once, once},
		{"wrong password", "x", nil, ErrForbidden, once, once},
		{"trimmed password", strings.TrimSpace(password), nil, ErrForbidden, once, once},
		{"empty", "", nil, ErrInvalidInput, nil, nil},
		{"73 bytes", password + "x", nil, ErrInvalidInput, nil, nil},
		{"anonymous", password, func(p *orderAuthSpy) { p.actor = domain.FundsActor{} }, ErrForbidden, nil, nil},
		{"missing operator", password, func(p *orderAuthSpy) { delete(p.users, 17) }, ErrForbidden, once, once},
		{"missing hash", password, func(p *orderAuthSpy) { p.users[17].PasswordHash = "" }, ErrForbidden, once, once},
		{"disabled", password, func(p *orderAuthSpy) { p.users[17].Status = domain.UserStatusDisabled }, ErrForbidden, once, once},
		{"supplier", password, func(p *orderAuthSpy) { p.users[17].Role = domain.RoleSupplier }, ErrForbidden, once, once},
		{"user", password, func(p *orderAuthSpy) { p.users[17].Role = domain.RoleUser }, ErrForbidden, once, once},
		{"stale version", password, func(p *orderAuthSpy) { p.actor.TokenVersion-- }, ErrForbidden, once, once},
		{"limited", password, func(p *orderAuthSpy) { p.blocked = true }, ErrTooManyRequests, once, nil},
		{"limiter error", password, func(p *orderAuthSpy) { p.limitErr = errors.New("redis down") }, ErrUnavailable, once, nil},
		{"user store error", password, func(p *orderAuthSpy) { p.userErr = dbErr }, dbErr, once, once},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &orderAuthSpy{fakeStore: newFakeStore(), actor: actor}
			u := admin
			p.users[17], p.users[18] = &u, &target
			if tc.change != nil {
				tc.change(p)
			}
			s := New(Deps{Store: p, EmailCodeStore: testEmailCodes, OrderConfirmations: p})
			require.Equal(t, tc.want, s.verifyOrderOperator(ctx, p.actor, tc.password))
			require.Equal(t, tc.limits, p.limited)
			require.Equal(t, tc.reads, p.read)
			require.Zero(t, p.orderReads)
		})
	}
}

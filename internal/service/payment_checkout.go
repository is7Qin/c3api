// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

var errCheckoutFailed = fmt.Errorf("%w: checkout failed", ErrUnavailable)

// createOrderPayURL 只接收刚提交的订单和选路时的配置。托管建单只做一次，
// 且先在本地构造链接、再绑定：任何失败都不能把未绑定的收银台交给用户。
func (s *Service) createOrderPayURL(ctx context.Context, o *domain.Order, cfg domain.AccountConfig) (string, error) {
	p, ok := s.paymentRegistry.Get(o.Provider)
	creator, hosted := p.(domain.CheckoutCreator)
	fail := func(stage string, err error) (string, error) {
		s.abandonCheckout(ctx, o)
		if !hosted && err != nil {
			return "", fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		// 传输错误可能含请求地址、签名或响应内容，只记录阶段和本地单号。
		s.log.Warn("payment: checkout failed", logx.String("stage", stage), logx.String("out_trade_no", o.OutTradeNo))
		return "", errCheckoutFailed
	}
	if !ok || cfg == nil || cfg.Provider() != p.Name() {
		return fail("config", domain.ErrConfigProviderMismatch)
	}
	in, err := s.payRequest(o)
	if err != nil {
		return fail("request", err)
	}
	var checkout domain.Checkout
	if hosted {
		checkout, err = creator.CreateCheckout(ctx, cfg, in)
		if err != nil {
			return fail("create", err)
		}
		in.TradeNo = checkout.TradeNo
	}
	link, err := p.BuildPayURL(cfg, in)
	if err != nil || link == "" {
		return fail("url", err)
	}
	if hosted {
		// 绑定语句在行锁下判定两道期限与订阅确认窗口，0 行或回执不明都不能发链接。
		bound, err := s.store.BindOrderCheckout(ctx, o.ID, checkout)
		if err != nil || !bound {
			return fail("bind", err)
		}
		o.TradeNo, o.CheckoutExpiresAt = &checkout.TradeNo, &checkout.ExpiresAt
	}
	return link, nil
}

// abandonCheckout 外部调用不重试；只对本地补偿沿用两次有界尝试。订单先于
// 订阅加锁，与履约同序。绑定已提交但回执丢失时，条件关单必须是空操作。
func (s *Service) abandonCheckout(ctx context.Context, o *domain.Order) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
retry:
	for attempt := range 2 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				break retry
			case <-time.After(20 * time.Millisecond):
			}
		}
		canceled := false
		err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
			closed, err := tx.CloseUnboundOrder(ctx, o.ID)
			if err != nil || !closed || o.SubscriptionID == nil {
				return err
			}
			sub, err := tx.GetSubscriptionForUpdate(ctx, *o.SubscriptionID)
			if err != nil {
				return err
			}
			if sub.UserID != o.UserID || sub.Source != domain.SubscriptionSourcePurchase ||
				sub.Status != domain.SubscriptionStatusPending || sub.CanceledAt != nil {
				return nil
			}
			if err := tx.SetCanceledAt(ctx, sub.ID, s.subscriptionNow()); err != nil {
				return err
			}
			canceled = true
			return s.insertEventTx(ctx, tx, sub.ID, -1, domain.SubscriptionEventCheckoutPayURLFailed,
				domain.SubscriptionActorUser, sub.UserID, map[string]any{"out_trade_no": o.OutTradeNo})
		})
		if err == nil {
			if canceled {
				s.publishWithBudget(ctx, notify.Change{Users: true}, time.Second)
			}
			return
		}
	}
	s.log.Error("payment: close order after pay url failure",
		logx.String("out_trade_no", o.OutTradeNo), logx.Bool("pay_url_close_failed", true))
}

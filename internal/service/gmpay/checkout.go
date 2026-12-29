// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gmpay

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

var errCheckout = errors.New("gmpay: checkout failed")

func (*Provider) BuildPayURL(cfg domain.AccountConfig, in domain.PayRequest) (string, error) {
	c, err := configOf(cfg)
	if err != nil {
		return "", err
	}
	return c.cashier(in.TradeNo)
}

func (c *config) cashier(tradeID string) (string, error) {
	if !identifier.MatchString(tradeID) {
		return "", errCheckout
	}
	return c.base + "/pay/checkout-counter/" + tradeID, nil
}

func (*Provider) ValidateCheckout(cfg domain.AccountConfig, in domain.PayRequest) error {
	c, err := configOf(cfg)
	if err != nil {
		return err
	}
	_, _, err = c.checkoutForm(in)
	return err
}

func (c *config) checkoutForm(in domain.PayRequest) (url.Values, int64, error) {
	minor, err := domain.ParsePayMinor(in.Money)
	_, cents, _ := strings.Cut(in.Money, ".")
	if err != nil || minor <= 1 || len(cents) != 2 || in.PayType != string(domain.ProviderGMPay) ||
		!domain.PaymentCurrencySupported(in.Currency) || !domain.ValidOutTradeNo(in.OutTradeNo) || in.TradeNo != "" ||
		!identifier.MatchString(in.Subject) || !validCallback(in.NotifyURL) || !validCallback(in.ReturnURL) {
		return nil, 0, errCheckout
	}
	form := url.Values{
		"pid": {c.pid}, "order_id": {in.OutTradeNo}, "currency": {in.Currency}, "amount": {in.Money},
		"name": {in.Subject}, "notify_url": {in.NotifyURL}, "redirect_url": {in.ReturnURL + "?order=" + in.OutTradeNo},
		"callback_version": {"2"},
	}
	form.Set("signature", sign(form, c.secret))
	return form, minor, nil
}

func validCallback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" &&
		u.User == nil && !strings.ContainsAny(raw, "?#") && !ambiguous(raw)
}

func (p *Provider) CreateCheckout(ctx context.Context, cfg domain.AccountConfig, in domain.PayRequest) (domain.Checkout, error) {
	c, err := configOf(cfg)
	if err != nil {
		return domain.Checkout{}, err
	}
	form, minor, err := c.checkoutForm(in)
	if err != nil {
		return domain.Checkout{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return domain.Checkout{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/payments/gmpay/v1/order/create-transaction", strings.NewReader(form.Encode()))
	if err != nil {
		return domain.Checkout{}, errCheckout
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return domain.Checkout{}, ctx.Err()
		}
		return domain.Checkout{}, errCheckout
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return domain.Checkout{}, errCheckout
	}
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return domain.Checkout{}, ctxErr
	}
	if err != nil || len(body) > limit {
		return domain.Checkout{}, errCheckout
	}
	return c.parseCheckout(body, in, minor)
}

func (c *config) parseCheckout(body []byte, in domain.PayRequest, minor int64) (domain.Checkout, error) {
	var reply struct {
		Code int `json:"status_code"`
		Data struct {
			OrderID  string         `json:"order_id"`
			TradeID  string         `json:"trade_id"`
			Amount   jsontext.Value `json:"amount"`
			Currency string         `json:"currency"`
			Status   int            `json:"status"`
			Expiry   int64          `json:"expiration_time"`
			URL      string         `json:"payment_url"`
		} `json:"data"`
	}
	if !domain.ShallowJSON(body, 2) || json.Unmarshal(body, &reply) != nil || reply.Code != 200 {
		return domain.Checkout{}, errCheckout
	}
	d := reply.Data
	amount, err := domain.ParsePayMinor(string(d.Amount))
	if err != nil || amount != minor || d.OrderID != in.OutTradeNo || d.Currency != in.Currency || d.Status != 4 && d.Status != 1 {
		return domain.Checkout{}, errCheckout
	}
	expires := time.Unix(d.Expiry, 0).UTC()
	link, err := c.cashier(d.TradeID)
	if err != nil || d.URL != link || !expires.After(time.Now()) {
		return domain.Checkout{}, errCheckout
	}
	return domain.Checkout{TradeNo: d.TradeID, ExpiresAt: expires}, nil
}

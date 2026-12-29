// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package gmpay implements native hosted checkout and signed JSON notifications.
package gmpay

import (
	"encoding/json/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
)

var (
	_ domain.PaymentProvider    = (*Provider)(nil)
	_ domain.CheckoutCreator    = (*Provider)(nil)
	_ domain.JSONNotifyVerifier = (*Provider)(nil)

	identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Provider struct{ client http.Client }

func New(hc *http.Client) *Provider {
	p := &Provider{}
	if hc != nil {
		p.client.Transport, p.client.Timeout = hc.Transport, hc.Timeout
	}
	p.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return p
}

func (*Provider) Name() domain.ProviderName { return domain.ProviderGMPay }
func (*Provider) Capabilities() []string    { return []string{string(domain.ProviderGMPay)} }

func (*Provider) ConfigSchema() domain.ConfigSchema {
	return domain.ConfigSchema{Fields: []domain.ConfigField{
		{Name: "base_url", Kind: domain.ConfigFieldURL, Required: true, Label: "Base URL", Example: "https://pay.example.com"},
		{Name: "pid", Kind: domain.ConfigFieldText, Required: true, Label: "Merchant PID", Example: "1000"},
		{Name: "secret_key", Kind: domain.ConfigFieldPassword, Required: true, Secret: true, Label: "Secret key"},
		{Name: "previous_secret_key", Kind: domain.ConfigFieldPassword, Secret: true, Label: "Previous secret key"},
	}}
}

type config struct {
	domain.AccountConfigSeal
	base, pid, secret, previous string
}

func (*config) Provider() domain.ProviderName { return domain.ProviderGMPay }
func (c *config) MerchantRef() string         { return c.base + "#" + c.pid }

func (*Provider) ParseConfig(raw []byte) (domain.AccountConfig, error) {
	var fields map[string]*string
	if !domain.ShallowJSON(raw, 1) || json.Unmarshal(raw, &fields) != nil {
		return nil, domain.ErrConfigMissing
	}
	c := &config{}
	for name, v := range fields {
		if v == nil {
			return nil, domain.ErrConfigMissing
		}
		switch name {
		case "base_url":
			c.base = origin(*v)
		case "pid":
			c.pid = *v
		case "secret_key":
			c.secret = *v
		case "previous_secret_key":
			c.previous = *v
		default:
			return nil, domain.ErrConfigMissing
		}
	}
	if c.base == "" || !identifier.MatchString(c.pid) || !validKey(c.secret) || c.previous != "" && !validKey(c.previous) {
		return nil, domain.ErrConfigMissing
	}
	return c, nil
}

func validKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	return trimmed != "" && trimmed != "***"
}

// The browser and API must have the same root. Reject extra components rather than silently dropping them.
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.ContainsAny(raw, "?#") ||
		u.Path != "" && u.Path != "/" || u.RawPath != "" || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	base, err := domain.CanonicalOrigin(raw)
	if err != nil {
		return ""
	}
	if port := u.Port(); port != "" {
		base = strings.TrimSuffix(base, port) + strings.TrimLeft(port, "0")
	}
	return strings.TrimSuffix(base, ":443")
}

func configOf(cfg domain.AccountConfig) (*config, error) {
	c, ok := cfg.(*config)
	if cfg == nil || ok && c == nil {
		return nil, domain.ErrConfigMissing
	}
	if !ok || c.Provider() != domain.ProviderGMPay {
		return nil, domain.ErrConfigProviderMismatch
	}
	return c, nil
}

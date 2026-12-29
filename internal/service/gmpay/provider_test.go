// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gmpay

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

const configJSON = `{"base_url":"https://pay.example.com","pid":"1000","secret_key":"test-secret","previous_secret_key":"old-secret"}`

func testConfig(t *testing.T, p *Provider, origin string) domain.AccountConfig {
	t.Helper()
	cfg, err := p.ParseConfig([]byte(strings.Replace(configJSON, "https://pay.example.com", origin, 1)))
	require.NoError(t, err)
	return cfg
}

type otherConfig struct{ domain.AccountConfigSeal }

func (otherConfig) Provider() domain.ProviderName { return domain.ProviderEpayV2 }
func (otherConfig) MerchantRef() string           { return "1000" }

func TestConfig(t *testing.T) {
	p := New(nil)
	require.Equal(t, domain.ProviderGMPay, p.Name())
	require.Equal(t, []string{"gmpay"}, p.Capabilities())
	_, query := any(p).(domain.OrderQuerier)
	_, get := any(p).(domain.QueryNotifyVerifier)
	require.False(t, query || get)
	schema := p.ConfigSchema()
	require.Equal(t, []string{"secret_key", "previous_secret_key"}, schema.SecretNames())
	require.Len(t, schema.Fields, 4)
	for i, name := range []string{"base_url", "pid", "secret_key", "previous_secret_key"} {
		field := schema.Fields[i]
		require.Equal(t, name, field.Name)
		require.Equal(t, []domain.ConfigFieldKind{"url", "text", "password", "password"}[i], field.Kind)
		require.NotEmpty(t, field.Label)
		require.Equal(t, i < 3, field.Required)
	}
	require.Equal(t, "https://pay.example.com", schema.Fields[0].Example)
	require.Equal(t, "1000", schema.Fields[1].Example)

	for origin, ref := range map[string]string{
		"HTTPS://PAY.Example.COM:443/":   "https://pay.example.com#1000",
		"https://pay.example.com:0443/":  "https://pay.example.com#1000",
		"https://other.example.com:1443": "https://other.example.com:1443#1000",
		"https://[::1]:443":              "https://[::1]#1000",
	} {
		cfg := testConfig(t, p, origin)
		require.Equal(t, p.Name(), cfg.Provider())
		require.Equal(t, ref, cfg.MerchantRef())
	}
	for _, raw := range []string{
		strings.Replace(configJSON, `,"previous_secret_key":"old-secret"`, "", 1),
		strings.Replace(configJSON, "old-secret", "", 1),
		strings.Replace(configJSON, "test-secret", "new-secret", 1),
	} {
		cfg, err := p.ParseConfig([]byte(raw))
		require.NoError(t, err)
		require.Equal(t, "https://pay.example.com#1000", cfg.MerchantRef())
	}
	cfg, err := p.ParseConfig([]byte(strings.Replace(configJSON, "1000", "Acme_1-2", 1)))
	require.NoError(t, err)
	require.Equal(t, "https://pay.example.com#Acme_1-2", cfg.MerchantRef())

	reject := func(raw string) {
		t.Helper()
		cfg, err := p.ParseConfig([]byte(raw))
		require.ErrorIs(t, err, domain.ErrConfigMissing)
		require.Nil(t, cfg)
		for _, private := range []string{"test-secret", "old-secret", "pay.example.com", "private-value"} {
			require.NotContains(t, err.Error(), private)
		}
	}
	for _, raw := range []string{"", "null", "[]", "{}", configJSON + "{}", `{"pid":"1000",` + configJSON[1:], `{"private-value":1,` + configJSON[1:]} {
		reject(raw)
	}
	for _, bad := range [][2]string{
		{`"pid"`, `"PID"`}, {`"1000"`, `1000`}, {`"old-secret"`, `null`}, {`"old-secret"`, `{}`},
		{"1000", ""}, {"1000", "id:42"}, {"1000", "x y"}, {"1000", strings.Repeat("x", 65)},
		{"test-secret", " "}, {"test-secret", "***"}, {"old-secret", "***"}, {"old-secret", "  "},
	} {
		reject(strings.Replace(configJSON, bad[0], bad[1], 1))
	}
	for _, origin := range []string{
		"", " ", "http://pay.example.com", "pay.example.com", "https://", "https://:8443", "https://host:",
		"https://host:0", "https://host:65536", "https://host:private-value", "https://private-value@host",
		"https://[pay.example.com]", "https://host:443:443",
		"https://host/prefix", "https://host//", "https://host/%2f", "https://host?q", "https://host?", "https://host#", "https://host#x",
	} {
		reject(strings.Replace(configJSON, "https://pay.example.com", origin, 1))
	}
	for _, tc := range []struct {
		cfg  domain.AccountConfig
		want error
	}{{nil, domain.ErrConfigMissing}, {otherConfig{}, domain.ErrConfigProviderMismatch}} {
		in := domain.PayRequest{}
		_, err := p.BuildPayURL(tc.cfg, in)
		require.ErrorIs(t, err, tc.want)
		require.ErrorIs(t, p.ValidateCheckout(tc.cfg, in), tc.want)
		_, err = p.CreateCheckout(t.Context(), tc.cfg, in)
		require.ErrorIs(t, err, tc.want)
		ev, err := p.VerifyNotifyJSON(tc.cfg, nil)
		require.ErrorIs(t, err, tc.want)
		require.Zero(t, ev)
	}
}

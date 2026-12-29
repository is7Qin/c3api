// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gmpay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"slices"
	"strings"
)

// GMPay sorts complete, unescaped pairs, not encoded form keys. Both callers supply unique fields.
func sign(fields url.Values, secret string) string {
	pairs := make([]string, 0, len(fields))
	for key := range fields {
		if v := fields.Get(key); key != "signature" && v != "" {
			pairs = append(pairs, key+"="+v)
		}
	}
	slices.Sort(pairs)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.Join(pairs, "&")))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *config) verified(fields url.Values) bool {
	got := []byte(fields.Get("signature"))
	current := hmac.Equal(got, []byte(sign(fields, c.secret)))
	previous := c.previous != "" && hmac.Equal(got, []byte(sign(fields, c.previous)))
	return current || previous
}

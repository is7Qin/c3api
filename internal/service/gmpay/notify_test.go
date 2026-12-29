// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gmpay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// The fixtures supply literal upstream wire strings, independent of the provider's sorting/normalization.
func fixtureMAC(key, canonical string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestSignatureVectors(t *testing.T) {
	// epusdt 6a568b7, util/sign.TestGetHMACSHA256FixedVector.
	params := url.Values{"signature": {"ignored"}, "pid": {"1000"}, "empty": {""}, "nil": nil, "name": {"VIP"}, "amount": {"100"}}
	require.Equal(t, "ced9141fab53a83d1178f903e7c22d8a2a7033520f31e319934e92455a008b6c", sign(params, "test-secret"))
	// Upstream sorts complete pairs; a key prefix alone does not determine their order.
	params = url.Values{"a": {"x+y"}, "a-b": {"/"}}
	require.Equal(t, fixtureMAC("test-secret", "a-b=/&a=x+y"), sign(params, "test-secret"))
}

const orderNo = "P20260801000000ABCDEFGHIJ"

func TestVerifyNotifyJSON(t *testing.T) {
	p := New(nil)
	cfg := testConfig(t, p, "https://pay.example.com")
	const fields = `"pid":"1000","order_id":"` + orderNo + `","trade_id":"parent_-01","amount":7.20,"status":2`
	const pairs = `amount=7.2&order_id=` + orderNo + `&pid=1000&status=2&trade_id=parent_-01`
	proof := func(body, canonical, key string) []byte {
		return []byte(`{` + body + `,"signature":"` + fixtureMAC(key, canonical) + `"}`)
	}
	verify := func(body, canonical string) domain.NotifyEvent {
		t.Helper()
		ev, err := p.VerifyNotifyJSON(cfg, proof(body, canonical, "test-secret"))
		require.NoError(t, err)
		return ev
	}
	reject := func(body []byte) {
		t.Helper()
		ev, err := p.VerifyNotifyJSON(cfg, body)
		require.Error(t, err)
		require.Zero(t, ev, "unverified or incomplete proof must not be audited")
		for _, value := range []string{"test-secret", "private-value", orderNo, "parent_-01", fixtureMAC("test-secret", pairs)} {
			require.NotContains(t, err.Error(), value)
		}
	}

	// Parent order fiat and settled asset refer to different amounts. Extra fields are authenticated, not audited.
	const full = fields + `,"actual_amount":1e-8,"token":"USDT","network":"ethereum","receive_address":"private-address","block_transaction_id":"private-hash","extra":"private-value","empty":"","nil":null`
	const fullPairs = `actual_amount=0.00000001&amount=7.2&block_transaction_id=private-hash&extra=private-value&network=ethereum&order_id=` + orderNo + `&pid=1000&receive_address=private-address&status=2&token=USDT&trade_id=parent_-01`
	ev := verify(full, fullPairs)
	require.Equal(t, int64(720), ev.PaidMinor)
	require.Equal(t, orderNo, ev.OutTradeNo)
	require.Equal(t, "parent_-01", ev.TradeNo)
	require.Empty(t, ev.PaidCurrency)
	require.Equal(t, domain.NotifyStatusPaid, ev.Status)
	require.Equal(t, map[string]string{
		"pid": "1000", "order_id": orderNo, "trade_id": "parent_-01", "amount": "7.20", "status": "2", "network": "ethereum", "token": "USDT",
	}, ev.Raw)
	for _, original := range []string{"ethereum", "private-value", "private-hash", "private-address", "USDT", "1e-8"} {
		reject(proof(strings.Replace(full, original, "0", 1), fullPairs, "test-secret"))
	}
	ev = verify(fields+`,"currency":"USD"`, strings.Replace(pairs, "&order_id", "&currency=USD&order_id", 1))
	require.Equal(t, "USD", ev.PaidCurrency)
	require.Equal(t, "USD", ev.Raw["currency"])
	reject(proof(fields+`,"currency":"USD"`, pairs, "test-secret"))

	// The MAC follows upstream float64 precision; the payment and audit must not lose the cent.
	ev = verify(strings.Replace(fields, "7.20", "9007199254740992.01", 1), strings.Replace(pairs, "7.2", "9007199254740992", 1))
	require.Equal(t, int64(900719925474099201), ev.PaidMinor)
	require.Equal(t, "9007199254740992.01", ev.Raw["amount"])

	old := proof(fields, pairs, "old-secret")
	ev, err := p.VerifyNotifyJSON(cfg, old)
	require.NoError(t, err)
	require.Equal(t, domain.NotifyStatusPaid, ev.Status)
	rotated, err := p.ParseConfig([]byte(strings.Replace(configJSON, "old-secret", "", 1)))
	require.NoError(t, err)
	ev, err = p.VerifyNotifyJSON(rotated, old)
	require.Error(t, err)
	require.Zero(t, ev)
	reject(proof(fields, pairs, "wrong-key"))
	reject(proof(fields, pairs, ""))
	reject([]byte(`{` + fields + `}`))
	reject([]byte(`{` + fields + `,"signature":"` + strings.ToUpper(fixtureMAC("test-secret", pairs)) + `"}`))

	for status := 1; status <= 6; status++ {
		n := strconv.Itoa(status)
		ev := verify(strings.Replace(fields, `"status":2`, `"status":`+n, 1), strings.Replace(pairs, "status=2", "status="+n, 1))
		want := domain.NotifyStatusOther
		if status == 2 {
			want = domain.NotifyStatusPaid
		}
		require.Equal(t, want, ev.Status)
	}
	for _, bad := range [][2]string{{"1000", "1001"}, {orderNo, "not-order"}, {"parent_-01", "../x"}, {"parent_-01", strings.Repeat("t", 65)}} {
		reject(proof(strings.Replace(fields, bad[0], bad[1], 1), strings.Replace(pairs, bad[0], bad[1], 1), "test-secret"))
	}
	for _, bad := range [][2]string{{`"1000"`, "1000"}, {`"status":2`, `"status":"2"`}, {`"status":2`, `"status":2.0`}, {`"status":2`, `"status":2e0`}} {
		reject(proof(strings.Replace(fields, bad[0], bad[1], 1), pairs, "test-secret"))
	}
	for _, missing := range [][2]string{
		{`"pid":"1000",`, "pid=1000&"}, {`"order_id":"` + orderNo + `",`, "order_id=" + orderNo + "&"},
		{`"trade_id":"parent_-01",`, "&trade_id=parent_-01"}, {`"amount":7.20,`, "amount=7.2&"}, {`,"status":2`, "status=2&"},
	} {
		reject(proof(strings.Replace(fields, missing[0], "", 1), strings.Replace(pairs, missing[1], "", 1), "test-secret"))
	}
	for _, amount := range [][2]string{{"7.200", "7.2"}, {"1e0", "1"}, {"-7.2", "-7.2"}, {"100000000000000000", "100000000000000000"}} {
		body := strings.Replace(fields, "7.20", amount[0], 1)
		canonical := strings.Replace(pairs, "7.2", amount[1], 1)
		ev, err := p.VerifyNotifyJSON(cfg, proof(body, canonical, "test-secret"))
		require.Error(t, err)
		require.NotContains(t, err.Error(), amount[0])
		require.Equal(t, orderNo, ev.OutTradeNo)
		var reason interface{ FailReason() string }
		require.ErrorAs(t, err, &reason)
		require.Equal(t, domain.OrderFailReasonAmount, reason.FailReason())
		reject(proof(body, canonical, "wrong-key"))
		reject(proof(strings.Replace(body, "1000", "1001", 1), strings.Replace(canonical, "pid=1000", "pid=1001", 1), "test-secret"))
	}
	_, err = p.VerifyNotifyJSON(cfg, proof(strings.Replace(fields, "7.20", `"7.2"`, 1), pairs, "test-secret"))
	require.Error(t, err)

	for _, extra := range []string{`"status":2`, `"pid":"1000"`, `"x":{}`, `"x":[]`, `"x":true`, `"x":1e999`, `"":null`} {
		reject(proof(fields+","+extra, pairs, "test-secret"))
	}
	for _, extra := range [][2]string{
		{`"x":"a&y=b"`, "x=a&y=b"}, {`"x=y":"z"`, "x=y=z"}, {`"x&y":"z"`, "x&y=z"},
		{`"x":"ab\ncd"`, "x=ab\ncd"}, {`"x\t":"ok"`, "x\t=ok"}, {`"x":"\u007f"`, "x=\x7f"},
	} {
		reject(proof(fields+","+extra[0], pairs+"&"+extra[1], "test-secret"))
	}
	reject(append(proof(fields, pairs, "test-secret"), []byte(` {}`)...))
	reject([]byte(`{"pid":"private-value"`))
	many := fields
	for i := 0; i < 26; i++ {
		many += fmt.Sprintf(`,"empty%d":null`, i)
	}
	verify(many, pairs) // exactly 32, including the signature
	reject(proof(many+`,"overflow":""`, pairs, "test-secret"))
}

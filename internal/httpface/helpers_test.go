// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

type decodePayload struct {
	X string `json:"x"`
}

// probeJSONBody 构造 `{"x":"<n 字节>"}`（总长 = n+8）。
func probeJSONBody(n int) string {
	return `{"x":"` + strings.Repeat("a", n) + `"}`
}

// TestDecodeLimitBoundaries 证明探测 8 MiB 与普通端点 1 MiB 的分界，且
// Decode/DecodeLimit 共享同一严格语义。
func TestDecodeLimitBoundaries(t *testing.T) {
	// 恰好 1 MiB 的 JSON 在 Decode 下通过。
	exact1MiB := probeJSONBody(1<<20 - 8)
	req := httptest.NewRequest("POST", "/", strings.NewReader(exact1MiB))
	var out decodePayload
	require.NoError(t, Decode(req, &out))
	require.Len(t, out.X, 1<<20-8)

	// 1 MiB + 1 字节：Decode 拒绝，DecodeLimit(8 MiB) 接受。
	over1MiB := probeJSONBody(1<<20 - 7)
	req = httptest.NewRequest("POST", "/", strings.NewReader(over1MiB))
	require.Error(t, Decode(req, &out), "普通端点必须保持 1 MiB 上限")
	req = httptest.NewRequest("POST", "/", strings.NewReader(over1MiB))
	require.NoError(t, DecodeLimit(req, &out, domain.ProbeMaxRequestBytes))

	// 恰好 8 MiB 接受；8 MiB + 1 拒绝。
	exact8MiB := probeJSONBody(8<<20 - 8)
	req = httptest.NewRequest("POST", "/", strings.NewReader(exact8MiB))
	require.NoError(t, DecodeLimit(req, &out, domain.ProbeMaxRequestBytes))
	require.Len(t, out.X, 8<<20-8)

	over8MiB := probeJSONBody(8<<20 - 7)
	req = httptest.NewRequest("POST", "/", strings.NewReader(over8MiB))
	require.Error(t, DecodeLimit(req, &out, domain.ProbeMaxRequestBytes))

	// 2 MiB 体：Decode 拒绝、DecodeLimit 接受（同一端点的两种上限）。
	twoMiB := probeJSONBody(2<<20 - 8)
	req = httptest.NewRequest("POST", "/", strings.NewReader(twoMiB))
	require.Error(t, Decode(req, &out))
	req = httptest.NewRequest("POST", "/", strings.NewReader(twoMiB))
	require.NoError(t, DecodeLimit(req, &out, domain.ProbeMaxRequestBytes))
}

// TestDecodeLimitStrictness 未知字段与 trailing data 在两种上限下都必须拒绝
// （DecodeLimit 与 Decode 同一实现，仅上限可配）。
func TestDecodeLimitStrictness(t *testing.T) {
	var out decodePayload
	unknownBody := `{"x":"a","y":1}`
	for _, limit := range []int64{1 << 20, domain.ProbeMaxRequestBytes} {
		req := httptest.NewRequest("POST", "/", strings.NewReader(unknownBody))
		err := DecodeLimit(req, &out, limit)
		require.Error(t, err)
		require.Contains(t, err.Error(), "unknown field")

		// `null` 第二次 Decode 成功 → trailing-data 检查必须显式拒绝。
		req = httptest.NewRequest("POST", "/", strings.NewReader(`{"x":"a"} null`))
		err = DecodeLimit(req, &out, limit)
		require.Error(t, err)
		require.Contains(t, err.Error(), "trailing")

		// 任意尾随 JSON 值同样拒绝。
		req = httptest.NewRequest("POST", "/", strings.NewReader(`{"x":"a"} {"x":"b"}`))
		require.Error(t, DecodeLimit(req, &out, limit))
		req = httptest.NewRequest("POST", "/", strings.NewReader(`{"x":"a"} []`))
		require.Error(t, DecodeLimit(req, &out, limit))
	}
}

// TestFormatUSDFromMilli 钉住支付单金额的格式化除数（spec money-unit-scale A11）。
//
// 事故面：单位从 1e-5 USD 抬到 1e-9 后 1 分 = `domain.MoneyUnitsPerCent`（1e7）单位，
// 而这条 helper 曾按旧单位写死 `/1000` ⇒ 每个订单的 `amount_usd` 变成真值 ×10000
// （$1 的订单显示 "10000.00"）。这里同时钉住「分」这条口径与 `pay_minor` 的一致性。
func TestFormatUSDFromMilli(t *testing.T) {
	cases := []struct {
		name  string
		units int64
		want  string
	}{
		{"1 USD（1e9 单位）", domain.MoneyUnitsPerUSD, "1.00"},
		{"10 USD（1e10 单位）", 10 * domain.MoneyUnitsPerUSD, "10.00"},
		{"1 分（1e7 单位）", domain.MoneyUnitsPerCent, "0.01"},
		{"0", 0, "0.00"},
		{"负值（退款/冲正）", -domain.MoneyUnitsPerUSD, "-1.00"},
		{"两位以上分（$12.34）", 1234 * domain.MoneyUnitsPerCent, "12.34"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, FormatUSDFromMilli(c.units))
		})
	}

	// 与支付侧报价同源：pay_minor（货币分）× MoneyUnitsPerCent 必须与 credit_milli
	// 在同一口径下格式化出同一个 USD 串——两者错位就是「收款金额 ≠ 入账金额」。
	for _, usdCents := range []int64{0, 1, 100, 1234, 100000} {
		creditUnits := usdCents * domain.MoneyUnitsPerCent
		require.Equal(t, FormatMinor(usdCents), FormatUSDFromMilli(creditUnits),
			"pay_minor=%d 与 credit_milli=%d 的 USD 串必须一致", usdCents, creditUnits)
	}
	// 旧实现的判别点：1 USD 若仍按 /1000 算，得到的是 FormatMinor(1e6) = "10000.00"
	// （真值 ×10000）。这里把「旧除数」这一侧**算出来**再比，别写死一个谁都不产出的
	// 字面量——曾经写死 "1000000.00"，新旧实现都过 ⇒ 那条断言是死门禁。
	legacyByOldDivisor := FormatMinor(domain.MoneyUnitsPerUSD / 1000)
	require.Equal(t, "10000.00", legacyByOldDivisor, "sanity：旧除数确实会算出 10000 倍的值")
	require.NotEqual(t, legacyByOldDivisor, FormatUSDFromMilli(domain.MoneyUnitsPerUSD),
		"除数必须按新单位（1 分 = 1e7 单位），不是旧的 /1000")
}

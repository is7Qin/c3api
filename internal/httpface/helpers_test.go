// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestFormatOrderUSDExact(t *testing.T) {
	require.Equal(t, "0.00", FormatOrderUSDExact(0))
	require.Equal(t, "1.50", FormatOrderUSDExact(150*domain.MoneyUnitsPerCent))
	require.Equal(t, "1.000000001", FormatOrderUSDExact(domain.MoneyUnitsPerUSD+1))
	require.Equal(t, "0.00125", FormatOrderUSDExact(1_250_000))
	require.Equal(t, "9007199.254740993", FormatOrderUSDExact(9_007_199_254_740_993))
	require.Equal(t, "-0.000000001", FormatOrderUSDExact(-1))
	require.Equal(t, "-9223372036.854775808", FormatOrderUSDExact(-1<<63))
}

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

// TestHasNonNullJSONKey 「required 标量必须有真值」的键判据：出现且值不是显式 null。
// 与 HasJSONKey「出现即算（含 null）」的差别**只**在显式 null 上——两者混用会把
// `{"enabled":null}` 放进写面（`json.Unmarshal(null, &bool)` 静默置零）。
func TestHasNonNullJSONKey(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"有真值 true", `{"enabled":true}`, true},
		{"有真值 false（显式零值合法）", `{"enabled":false}`, true},
		// 本判据只看「原始键在且不是 null」，类型对不对是 Decode 的职责
		// （`{"enabled":0}` 会在这里通过、在 Decode 处 400）。
		{"有真值 0", `{"enabled":0}`, true},
		{"显式 null ⇒ 不算给值", `{"enabled":null}`, false},
		{"显式 null 带空白", `{"enabled": null }`, false},
		{"键缺席", `{}`, false},
		{"整体 null（顶层不是对象）", `null`, false},
		{"同名键只出现在嵌套层", `{"plan":{"enabled":null}}`, false},
		{"重复键后者胜（末值为真）", `{"enabled":null,"enabled":true}`, true},
		{"重复键后者胜（末值为 null）", `{"enabled":true,"enabled":null}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := HasNonNullJSONKey([]byte(c.body), "enabled")
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}

	// 顶层数组/标量/坏 JSON ⇒ 解析错误（调用方据此回 400 invalid json，
	// 不是"键不出现"的 400 xxx is required——两条都是 400，但文案与原因不同）。
	for _, body := range []string{`[{"enabled":true}]`, `"enabled"`, `123`, `{"enabled":`} {
		_, err := HasNonNullJSONKey([]byte(body), "enabled")
		require.Error(t, err, body)
	}

	// 与 HasJSONKey 的差别就是这一格：显式 null 在那边算「出现」，在这边不算。
	has, err := HasJSONKey([]byte(`{"enabled":null}`), "enabled")
	require.NoError(t, err)
	require.True(t, has, "HasJSONKey 判的是原始键存在性（含显式 null），语义未变")
	nonNull, err := HasNonNullJSONKey([]byte(`{"enabled":null}`), "enabled")
	require.NoError(t, err)
	require.False(t, nonNull)
}

// TestDecodeRequiredScalar 「required 标量」的完整解码路径（键在场/非 null + 严格
// 结构校验）：键缺席、显式 `null`、整体 `null` 一律 400 `<key> is required`；
// 显式 `false`/`0` 合法；类型不对/未知字段/尾随数据仍走 400 `invalid json`。
func TestDecodeRequiredScalar(t *testing.T) {
	type payload struct {
		Enabled bool `json:"enabled"`
	}
	cases := []struct {
		name     string
		body     string
		wantOK   bool
		wantCode int
		wantBody string
	}{
		{"显式 true", `{"enabled":true}`, true, 0, ""},
		{"显式 false（零值合法）", `{"enabled":false}`, true, 0, ""},
		{"键缺席", `{}`, false, http.StatusBadRequest, "enabled is required"},
		{"显式 null 与缺席同罪", `{"enabled":null}`, false, http.StatusBadRequest, "enabled is required"},
		{"整体 null", `null`, false, http.StatusBadRequest, "enabled is required"},
		{"类型不对", `{"enabled":0}`, false, http.StatusBadRequest, "invalid json"},
		{"未知字段", `{"enabled":true,"x":1}`, false, http.StatusBadRequest, "invalid json"},
		{"尾随数据", `{"enabled":true}{}`, false, http.StatusBadRequest, "invalid json"},
		{"非对象", `[{"enabled":true}]`, false, http.StatusBadRequest, "invalid json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			got, ok := DecodeRequiredScalar[payload](rec, req, "enabled")
			require.Equal(t, c.wantOK, ok)
			if c.wantOK {
				require.Equal(t, strings.Contains(c.body, "true"), got.Enabled)
				return
			}
			require.Equal(t, c.wantCode, rec.Code)
			require.Contains(t, rec.Body.String(), c.wantBody)
		})
	}
}

// TestDecodeRequiredKeys 两级 required 判据：`nonNull` 键必须「在场且不是显式 null」
// （= `DecodeRequiredScalar` 的语义），`nullable` 键必须「在场」但显式 null 合法
// （契约里 required + `nullable: true` 的字段，如 `PatchSubscriptionRequest.group_id`
// ——"不授予组"只能用 null 表达，键缺席才是"没给"）。两级共用同一条 400 文案。
func TestDecodeRequiredKeys(t *testing.T) {
	type payload struct {
		Kind    string `json:"kind"`
		GroupID *int64 `json:"group_id"`
	}
	cases := []struct {
		name       string
		body       string
		wantOK     bool
		wantGroup  bool // group_id 解出来后是 nil（只有 wantOK 时才看）
		wantBody   string
		wantStatus int
	}{
		{"两级都在场", `{"kind":"days","group_id":3}`, true, false, "", 0},
		{"可空键显式 null 合法", `{"kind":"days","group_id":null}`, true, true, "", 0},
		{"nonNull 键缺席", `{"group_id":null}`, false, false, "kind is required", http.StatusBadRequest},
		{"nonNull 键显式 null 与缺席同罪", `{"kind":null,"group_id":1}`, false, false, "kind is required", http.StatusBadRequest},
		{"可空键缺席", `{"kind":"days"}`, false, false, "group_id is required", http.StatusBadRequest},
		{"整体 null", `null`, false, false, "kind is required", http.StatusBadRequest},
		{"类型不对", `{"kind":1,"group_id":null}`, false, false, "invalid json", http.StatusBadRequest},
		{"未知字段", `{"kind":"days","group_id":null,"x":1}`, false, false, "invalid json", http.StatusBadRequest},
		{"尾随数据", `{"kind":"days","group_id":null}{}`, false, false, "invalid json", http.StatusBadRequest},
		{"非对象", `[{"kind":"days"}]`, false, false, "invalid json", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			got, ok := DecodeRequiredKeys[payload](rec, req, []string{"kind"}, []string{"group_id"})
			require.Equal(t, c.wantOK, ok)
			if c.wantOK {
				require.Equal(t, strings.Contains(c.body, ":3"), got.GroupID != nil)
				require.Equal(t, c.wantGroup, got.GroupID == nil)
				return
			}
			require.Equal(t, c.wantStatus, rec.Code)
			require.Contains(t, rec.Body.String(), c.wantBody)
		})
	}

	// `DecodeRequiredScalar` 是 `nullable=nil` 的包装：同一个 body 换成它，可空键缺席
	// 也放行（差别只在那一个 loop——实现只有一份）。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"kind":"days"}`))
	got, ok := DecodeRequiredScalar[payload](rec, req, "kind")
	require.True(t, ok, rec.Body.String())
	require.Equal(t, "days", got.Kind)

	// nonNull 先于 nullable 求值 ⇒ 多个键同时缺失时文案稳定落在 nonNull 的第一个。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	_, ok = DecodeRequiredKeys[payload](rec, req, []string{"kind"}, []string{"group_id"})
	require.False(t, ok)
	require.Contains(t, rec.Body.String(), "kind is required")
}

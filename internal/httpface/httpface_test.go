// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
)

// TestWriteJSON 契约：Content-Type application/json + encoder 编码含尾换行
// （与 handler/server 历史 writeJSON 副本逐字节一致——各包既有用例零回归的前提）。
func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]any{"ok": true})
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, "{\"ok\":true}\n", rec.Body.String(), "encoder 编码必须含尾换行")
}

// TestWriteErr JSON 信封 {"error": msg} + encoder 编码（含尾换行）。
func TestWriteErr(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteErr(rec, http.StatusForbidden, "forbidden")
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, "{\"error\":\"forbidden\"}\n", rec.Body.String())
}

// TestWriteServiceErr 映射表全分支（含 default internal error）+ %w 包装链
// 命中 + Content-Type/尾换行契约。
func TestWriteServiceErr(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{"not found", serviceerr.ErrNotFound, http.StatusNotFound, "{\"error\":\"service: not found\"}\n"},
		{"not found wrapped", fmt.Errorf("id=5 missing: %w", serviceerr.ErrNotFound), http.StatusNotFound, "{\"error\":\"id=5 missing: service: not found\"}\n"},
		{"invalid input", serviceerr.ErrInvalidInput, http.StatusBadRequest, "{\"error\":\"service: invalid input\"}\n"},
		{"conflict", serviceerr.ErrConflict, http.StatusConflict, "{\"error\":\"service: conflict\"}\n"},
		{"invalid credentials", serviceerr.ErrInvalidCredentials, http.StatusUnauthorized, "{\"error\":\"service: invalid email or password\"}\n"},
		{"signup disabled", serviceerr.ErrSignupDisabled, http.StatusForbidden, "{\"error\":\"service: signup disabled\"}\n"},
		{"default internal error", errors.New("boom"), http.StatusInternalServerError, "{\"error\":\"internal error\"}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteServiceErr(rec, tc.err)
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			require.Equal(t, tc.body, rec.Body.String(), "响应体必须逐字节精确")
		})
	}
}

// TestWriteServiceErrWindowFields 400 机读字段（spec §4.4(c)/(d)）：四类拒绝各自的
// 字段集合，逐字节精确。载体用合成构造——**不走墙钟**（coverage 拒绝的 cutoff
// 与生效窗口由固定字面量给出）。
//
// `window_invalid` 一例是 J2b 的判据：参数本身非法时**没有**存储/上限/保留期/
// 生效窗口可言，故这些字段必须**省略**，不得序列化 `"storage":"cube"`
// （StatsStorage 零值）或 `limit_seconds:0` 这类伪造事实。
func TestWriteServiceErrWindowFields(t *testing.T) {
	// 分组原始行的成本上限（8d）与其十进制文本——两处都用常量推导，
	// 使本包不含任何上限秒值字面量。
	groupedRawCapSec := int64(domain.MaxGroupedRawSpan / time.Second)
	capSecText := strconv.FormatInt(groupedRawCapSec, 10)

	effFrom := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	effTo := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		err  error
		body string
	}{
		{
			"window_invalid 只报 reason",
			&serviceerr.StatsWindowError{
				Kind: domain.KindTrend, Reject: domain.StatsRejectWindowInvalid,
				EffectiveFrom: effFrom, EffectiveTo: effTo},
			"{\"error\":\"service: stats window invalid: from/to must be set and from \\u003c to, or window must be a duration string\",\"reason\":\"window_invalid\"}\n",
		},
		{
			// 上限秒数取自矩阵常量（本包不出现裸的上限秒值字面量——A16'② 的
			// 零命中审计覆盖 internal/handler 全部文件；绝对值金标准在 internal/domain）。
			"window_too_long 携带 storage/limit_seconds/effective_*",
			&serviceerr.StatsWindowError{
				Kind: domain.KindTrend, Reject: domain.StatsRejectWindowTooLong,
				Storage: domain.StatsStorageRaw, LimitSeconds: groupedRawCapSec,
				EffectiveFrom: effFrom, EffectiveTo: effTo},
			"{\"error\":\"service: stats window too long: trend raw supports windows up to 192h0m0s\"," +
				"\"reason\":\"window_too_long\",\"storage\":\"raw\",\"limit_seconds\":" + capSecText + "," +
				"\"effective_from\":\"2026-08-01T00:00:00Z\",\"effective_to\":\"2026-08-09T00:00:00Z\"}\n",
		},
		{
			"raw_horizon 携带 retention_days 而非 limit_seconds",
			&serviceerr.StatsWindowError{
				Kind: domain.KindUsageList, Reject: domain.StatsRejectRawHorizon,
				Storage: domain.StatsStorageRaw, Cutoff: effFrom, RetentionDays: 2,
				EffectiveFrom: effFrom, EffectiveTo: effTo},
			"{\"error\":\"service: stats raw window starts before retained partitions" +
				" (cutoff 2026-08-01T00:00:00Z, retention 2d)\",\"reason\":\"raw_horizon\",\"storage\":\"raw\"," +
				"\"effective_from\":\"2026-08-01T00:00:00Z\",\"effective_to\":\"2026-08-09T00:00:00Z\"," +
				"\"retention_days\":2}\n",
		},
		{
			"cube_horizon storage=cube",
			&serviceerr.StatsWindowError{
				Kind: domain.KindTop, Reject: domain.StatsRejectCubeHorizon,
				Storage: domain.StatsStorageCube, Cutoff: effFrom, RetentionDays: 30,
				EffectiveFrom: effFrom, EffectiveTo: effTo},
			"{\"error\":\"service: stats cube window starts before retained partitions" +
				" (cutoff 2026-08-01T00:00:00Z, retention 30d)\",\"reason\":\"cube_horizon\",\"storage\":\"cube\"," +
				"\"effective_from\":\"2026-08-01T00:00:00Z\",\"effective_to\":\"2026-08-09T00:00:00Z\"," +
				"\"retention_days\":30}\n",
		},
		{
			"包装链上的载体仍被 errors.As 取到（禁字符串嗅探）",
			fmt.Errorf("query failed: %w", &serviceerr.StatsWindowError{
				Kind: domain.KindTrend, Reject: domain.StatsRejectWindowInvalid}),
			"{\"error\":\"query failed: service: stats window invalid: from/to must be set and from " +
				"\\u003c to, or window must be a duration string\",\"reason\":\"window_invalid\"}\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteServiceErr(rec, tc.err)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, tc.body, rec.Body.String(), "响应体必须逐字节精确")
		})
	}
}

// TestNormalToMultBPChecked 钉住「倍率能否用 1bp 表示」的唯一判据（spec
// money-unit-scale §S3.3）：允许 0（免费）与 ≥0.0001，拒绝 0 < v < 0.0001。
//
// 为什么这条必须存在：无 error 通道的换算（已删除的 `NormalToMultBP`）把 `0.00004` 舍成 0，
// 而 0 的语义是"整组免费"。
// 用户实测正是这么踩到的——填 0.00004 期望"几乎免费"，得到"完全免费"，没有任何错误。
// 七个写面全部改走 Checked 之后，这条用例是"判据只有一份"的锚。
func TestNormalToMultBPChecked(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want int
	}{
		{0, 0},          // 0 = 免费（合法）
		{0.0001, 1},     // 1bp = 最小非零倍率
		{0.0004, 4},     // 4bp
		{0.04, 400},     // 用户实测档位（旧前端显示成 ×0.0）
		{0.01, 100},     //
		{1, 10000},      // ×1
		{1.5, 15000},    //
		{2.5, 25000},    // 采购成本倍率常见值
		{10, 100000},    // 上限
		{0.12345, 1235}, // 四舍五入到最近 bp（0.12345*10000 = 1234.5）
	} {
		got, err := NormalToMultBPChecked(tc.in)
		require.NoError(t, err, "v=%v 必须可用 bp 表示", tc.in)
		require.Equal(t, tc.want, got, "v=%v", tc.in)
	}

	// 0 < v < 0.0001：无法用 bp 表示 ⇒ 必须报错，绝不静默舍成 0。
	for _, v := range []float64{0.00004, 0.00009, 1e-9, 4.9e-5} {
		got, err := NormalToMultBPChecked(v)
		require.ErrorIs(t, err, ErrMultiplierUnrepresentable, "v=%v 必须被拒", v)
		require.Zero(t, got, "被拒时不得返回一个可用的 0（那就是静默免费）")
	}

	// 非数值（NaN/Inf）同样拒绝：它们乘出来是 NaN，落库前必须挡住。
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err := NormalToMultBPChecked(v)
		require.ErrorIs(t, err, ErrMultiplierUnrepresentable, "v=%v", v)
	}

	// 合法域内的取值是**显式期望值**（不再借已删除的 `NormalToMultBP` 当 oracle）：
	// 判据只有一份，四舍五入到最近 bp 是既有存储口径，不因本次改动收紧。
	for _, c := range []struct {
		normal float64
		bp     int
	}{
		{0, 0}, {0.0001, 1}, {0.04, 400}, {1, 10000}, {1.5, 15000},
		{2.5, 25000}, {10, 100000}, {0.12345, 1235},
	} {
		got, err := NormalToMultBPChecked(c.normal)
		require.NoError(t, err)
		require.Equal(t, c.bp, got, "v=%v 必须四舍五入到最近 bp", c.normal)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// siwcGuardRateLimitLeading 与 `siwcGuardLeading` 同形（前导帧之后再报错 ⇒ 守卫
// 接手），只把失败码换成普通限流码 `rate_limit_error`：它同样命中配额族码表
// （429、seed-429 档），但**不在耗尽族** ⇒ 不带 10m 下限。
const siwcGuardRateLimitLeading = `event: response.created` + "\n" + `data: ` + t6RespCreated + "\n\n" +
	`event: error` + "\n" + `data: {"type":"error","error":{"code":"rate_limit_error","message":"rate limit"}}` + "\n\n"

// TestSIWCFirstFrameGuardCooldownFloor（V9b / 整支评审 F1）：首帧守卫路径的码被 SDK
// 折算成状态后，耗尽族的冷却下限不得丢。
//
// 守卫命中时错误链上是 `*HTTPError{StatusCode, Raw, Code}`（经信封包装），**没有**
// `*sserelay.PayloadError`——只读载荷的 `quotaCooldownFloorOf` 曾因此返回 nil，同一
// 账号同一个 `usage_limit_reached` 在未提交出口落回 30s、在已提交面却是 10m。现在
// `quotaCooldownFloorOf` 经 `sdkbridge.HTTPErrorCode` 回读 `HTTPError.Code`，仍走唯一
// 判据 `quotaCooldownFloor`。
//
// 两个子用例钉住「下限生效」与「下限收窄」两端：耗尽族 ⇒ ≥10m 档；普通限流码 ⇒
// 仍 30s 档（不被误升级）。codex-oauth/codex-pat 同形（守卫关、载荷路径）由
// `TestSIWCFirstFrameGuardWiring`（main 的 pre-delivery hold 下：前导帧暂存 ⇒ 未提交
// 429 ⇒ 换号，恰两次上游尝试）与 `TestStreamFailureExhaustionFace`（载荷耗尽码 10m）
// 钉住，这里不重复造第二套断言。
func TestSIWCFirstFrameGuardCooldownFloor(t *testing.T) {
	t.Run("守卫命中耗尽码 usage_limit_reached ⇒ 10m 下限", func(t *testing.T) {
		until := siwcGuardCooldownUntil(t, siwcGuardLeading)
		require.GreaterOrEqualf(t, until, 10*time.Minute-5*time.Second,
			"耗尽族下限必须生效（实际 %s）", until)
		require.Lessf(t, until, 15*time.Minute,
			"下限是 10m 常量而不是被别的档位放大（实际 %s）", until)
	})

	t.Run("守卫命中普通限流码 rate_limit_error ⇒ 仍 30s 档", func(t *testing.T) {
		until := siwcGuardCooldownUntil(t, siwcGuardRateLimitLeading)
		require.Positive(t, until, "普通限流码仍按 seed-429 的 30s 兜底冷却")
		require.Lessf(t, until, 2*time.Minute,
			"非耗尽族不套 10m 下限（实际 %s）", until)
	})
}

// siwcGuardCooldownUntil 跑一次「siwc 单账号 + 守卫脚本」请求，返回健康面读回的
// 相对冷却剩余时长（`ExpiresAt - now`）。
func siwcGuardCooldownUntil(t *testing.T, script string) time.Duration {
	t.Helper()
	testHealthSink.reset()
	hr := newHealthReadback(t)
	up, uc := newCodexRawSSESequenceUpstream(t, script)
	testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
	t.Cleanup(func() { testEgressRoundTripper = nil })

	logs := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeSIWC,
		map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at-siwc", "rt-siwc")},
		up.URL, nil, nil, logs)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	resp := postResponses(t, srv, siwcGuardPayload)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
		"前导帧之后的配额失败声明被守卫拉回未提交出口 ⇒ 真实 429；body=%q", string(body))
	require.Equal(t, 1, uc.callsN(), "单账号守卫命中 ⇒ 恰一次上游尝试")

	p.sched.FlushRules()
	states := hr.statesFor(t, 10)
	require.Len(t, states, 1, "账号 10 必须有一条 health 记录")
	for key, st := range states {
		require.Equal(t, scheduler.StateRetryAfter, st, "命中 seed-429 ⇒ RetryAfter 档")
		require.NotEmpty(t, key.Quality)
	}
	var until time.Duration
	for key, e := range hr.h.View() {
		if key.AccountID != 10 {
			continue
		}
		if d := time.UnixMilli(e.ExpiresAt).Sub(time.Now()); d > until {
			until = d
		}
	}
	t.Logf("health readback until≈%s", until.Round(time.Second))
	return until
}

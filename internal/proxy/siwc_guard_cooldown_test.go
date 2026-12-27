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
// （429、seed-429 档），但不属于明确耗尽。
const siwcGuardRateLimitLeading = `event: response.created` + "\n" + `data: ` + t6RespCreated + "\n\n" +
	`event: error` + "\n" + `data: {"type":"error","error":{"code":"rate_limit_error","message":"rate limit"}}` + "\n\n"

// 守卫折算的两种 429：真实耗尽直接暂停 10m，普通限流仍走 seed-429。
func TestSIWCFirstFrameGuardQuota(t *testing.T) {
	t.Run("守卫命中耗尽码 usage_limit_reached ⇒ 首档 10m", func(t *testing.T) {
		until := siwcGuardCooldownUntil(t, siwcGuardLeading)
		require.GreaterOrEqualf(t, until, 10*time.Minute-5*time.Second,
			"耗尽暂停必须生效（实际 %s）", until)
		require.Lessf(t, until, 15*time.Minute,
			"首档是 10m（实际 %s）", until)
	})

	t.Run("守卫命中普通限流码 rate_limit_error ⇒ 仍 30s 档", func(t *testing.T) {
		until := siwcGuardCooldownUntil(t, siwcGuardRateLimitLeading)
		require.Positive(t, until, "普通限流码仍按 seed-429 的 30s 兜底冷却")
		require.Lessf(t, until, 2*time.Minute,
			"普通限流不触发暂停（实际 %s）", until)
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
	if script == siwcGuardLeading {
		require.Zero(t, p.sched.RuleEventsSubmitted())
		require.Empty(t, resp.Header.Values("Retry-After"))
	} else {
		require.EqualValues(t, 1, p.sched.RuleEventsSubmitted())
		require.Equal(t, "1", resp.Header.Get("Retry-After"))
	}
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

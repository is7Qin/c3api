// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// TestOverloadNetworkNoCooldown 代理层冷却断言（spec overload-network-pass A1b）：
// 未提交（首帧即错误帧）的 in-band overload 载荷归 network，新增种
// seed-network-overload（p17）命中后不惩罚——无 throttle 投递、无 health 记录；
// 对照：同形态的非 overload 文案仍落 seed-network，5s open 冷却照旧。
//
// 判别力（变异钉住）：删掉 p17 种子后 overload 子用例会因 seed-network（p25）
// 投递一次 5s throttle 且写入 StateOPEN 而变红（下面的 Empty 断言同时失败）。
// 夹具沿用 inband_error_payload_truth_test.go：空 fake store ⇒ 真种子表；
// newHealthReadback 同时接 testRuleSink（dualHealthSink：testHealthSink + 真实
// RuntimeHealth）。禁 t.Parallel/sleep/墙钟：MarkResult 异步投递经 FlushRules 排空。
func TestOverloadNetworkNoCooldown(t *testing.T) {
	t.Run("未提交 in-band overload ⇒ 无 throttle、无 health 记录", func(t *testing.T) {
		testHealthSink.reset()
		hr := newHealthReadback(t)
		up, u := newInbandSSEUpstream(t, "/v1/chat/completions", "Authorization", "Bearer sk-upstream", chatErrFrame)
		store := &captureLogStore{}
		p := newInbandChatProxy(t, up.URL, 0, store) // 单账号：不触发换号

		rec := postChatStream(t, p)

		require.Equal(t, http.StatusBadGateway, rec.Code, "未提交失败仍 502；body=%q", rec.Body.String())
		require.Equal(t, "Upstream request failed", gjsonString(rec.Body.Bytes(), "error.message"),
			"客户端面不变：seed-network-overload 归一文案与 seed-network 逐字段相同")
		require.Equal(t, 1, u.attempts(), "单账号恰一次上游尝试")

		p.sched.FlushRules() // MarkResult 异步投递 → 排空
		require.Empty(t, testHealthSink.throttlesFor(1),
			"network+overload 命中 p17：不得投递 throttle（删掉 p17 会被 seed-network 罚 5s）")
		require.Empty(t, hr.statesFor(t, 1), "network+overload 不冷却：不得写 health 记录")

		rows := drainLogs(t, p, store)
		require.Len(t, rows, 1, "未提交失败只落 err_logs 1 行；rows=%+v", rows)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
		require.Equal(t, domain.ErrNetwork, rows[0].ErrorType, "归因不变：零状态未提交失败仍 network")
		require.NotNil(t, rows[0].ErrorMessage)
		require.Contains(t, *rows[0].ErrorMessage, inbandOverloadMsg, "err_logs 必须含上游原文")
	})

	t.Run("对照：未提交非 overload in-band 失败 ⇒ 仍 1 次 5s throttle", func(t *testing.T) {
		testHealthSink.reset()
		hr := newHealthReadback(t)
		up, u := newInbandSSEUpstream(t, "/v1/chat/completions", "Authorization", "Bearer sk-upstream", chatServerErrFrame)
		store := &captureLogStore{}
		p := newInbandChatProxy(t, up.URL, 0, store)

		rec := postChatStream(t, p)

		require.Equal(t, http.StatusBadGateway, rec.Code, "未提交失败仍 502；body=%q", rec.Body.String())
		require.Equal(t, "Upstream request failed", gjsonString(rec.Body.Bytes(), "error.message"), "仍走 seed-network 归一文案")
		require.Equal(t, 1, u.attempts(), "单账号恰一次上游尝试")

		p.sched.FlushRules()
		ths := testHealthSink.throttlesFor(1)
		require.Len(t, ths, 1, "非 overload network 失败仍恰一次 throttle 投递；ths=%+v", ths)
		require.Equal(t, domain.ThrottleScopeAccount, ths[0].Scope)
		require.Equal(t, domain.ThrottleModeOpen, ths[0].Mode)
		require.NotNil(t, ths[0].DurationMs)
		require.Equal(t, int64(5000), *ths[0].DurationMs, "seed-network open 5s 不变")

		states := hr.statesFor(t, 1)
		require.Len(t, states, 1, "非 overload 失败账号必须有一条 health 记录")
		for _, st := range states {
			require.Equal(t, scheduler.StateOPEN, st, "seed-network 5s open ⇒ StateOPEN")
		}

		rows := drainLogs(t, p, store)
		require.Len(t, rows, 1, "rows=%+v", rows)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows), "rows=%+v", rows)
		require.Equal(t, domain.ErrNetwork, rows[0].ErrorType, "非 overload 未提交失败仍归 network")
		require.NotNil(t, rows[0].ErrorMessage)
		require.Contains(t, *rows[0].ErrorMessage, inbandServerErrMsg, "err_logs 必须含上游原文")
	})
}

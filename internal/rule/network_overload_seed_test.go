// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package rule

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNetworkOverloadSeedMatchesNetworkOverload 是 network 侧过载免罚的正反门禁：
// 零状态未提交的 in-band 过载载荷归 network（zeroStatusFailureClass），原先落
// seed-network 罚 5s；新增 seed-network-overload（p17）按 kind=network + 文案含
// overload 命中——不惩罚、不冷却，但保留 502/"Upstream request failed" 归一文案
// （与 seed-network 逐字段相同 ⇒ 客户端面不变）。
func TestNetworkOverloadSeedMatchesNetworkOverload(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil) // 空表 → Reload 落种子

	overload := Event{
		AccountID: 7, Kind: KindNetwork,
		ErrorMessage: "Our servers are currently overloaded. Please try again later.",
		OccurredAt:   at(0),
	}
	then, punish := e.Classify(overload)
	require.False(t, punish, "network+overload 命中 seed-network-overload：不得惩罚")
	require.Nil(t, then.Throttle, "无 throttle 动作")
	require.False(t, then.FailAccount, "无 fail_account 动作")
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode, "耗尽面仍 502")
	require.NotNil(t, then.CustomMessage)
	require.Equal(t, "Upstream request failed", *then.CustomMessage, "归一文案不变")

	e.HandleEvent(context.Background(), overload)
	require.Zero(t, sink.countThrottle(), "network+overload 不得节流账号")

	// 反向门禁：非 overload 的 network 仍落 seed-network（open 5s + 502/归一）。
	plain := Event{AccountID: 7, Kind: KindNetwork, ErrorMessage: "upstream connection reset", OccurredAt: at(1)}
	then, punish = e.Classify(plain)
	require.True(t, punish, "非 overload network 仍惩罚")
	require.NotNil(t, then.Throttle)
	require.Equal(t, int64(5000), *then.Throttle.DurationMs, "seed-network 仍 5s")
	require.Equal(t, 502, *then.ResponseCode)
	require.Equal(t, "Upstream request failed", *then.CustomMessage)

	e.HandleEvent(context.Background(), plain)
	require.Equal(t, 1, sink.countThrottle())
	require.Equal(t, int64(5000), *sink.lastThrottle().DurationMs, "非 overload 仍罚 5 秒")

	// 对照：已提交 5xx+overload 仍落 seed-5xx-503-overload（p16，Then{} 全透）——
	// p17 只匹配 kind=network，不改变 5xx 侧既有 pass 行为。
	committed := Event{
		AccountID: 7, Kind: Kind5xx,
		ErrorMessage: "Our servers are currently overloaded. Please try again later.",
		OccurredAt:   at(2),
	}
	then, punish = e.Classify(committed)
	require.False(t, punish, "5xx+overload 仍是 pass（不惩罚）")
	require.Nil(t, then.Throttle)
	require.Nil(t, then.ResponseCode, "5xx+overload 仍码透传")
	require.Nil(t, then.CustomMessage, "5xx+overload 仍文透传")
}

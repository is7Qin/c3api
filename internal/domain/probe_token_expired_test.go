// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

// TestProbeTokenExpiredProjection 钉住「本地过期列已过期」这条结论的**唯一投影点**
// `ProbeTokenExpiredError`（P7 评审 F1：这条投影此前只有调用点、没有用例）。
//
// 断言的是**分支形状**而不是文案本身：只有 siwc 走自己那句（续期动作是重新登录），
// 其余一律落 codex 文案（重跑设备码）——包括表外类型/空串。保守方向很重要：
// 未知类型拿到 codex 文案描述的是「该凭据已过期」，不会误导成「去 SIWC 登录页」。
// 两句文案等长（47 字节）是 ProbeRuleReasonMaxLen「最长一条」口径的前提，因此也
// 在这里钉住——任一文案变长都会让规则原因的截断口径静默变化。
func TestProbeTokenExpiredProjection(t *testing.T) {
	require.Equal(t, ProbeErrorSIWCTokenExpired, ProbeTokenExpiredError(credential.TypeSIWC))
	require.Equal(t, ProbeErrorCodexTokenExpired, ProbeTokenExpiredError(credential.TypeCodexOAuth))
	require.Equal(t, ProbeErrorCodexTokenExpired, ProbeTokenExpiredError(credential.TypeCodexPAT))
	require.Equal(t, ProbeErrorCodexTokenExpired, ProbeTokenExpiredError(credential.Type("")),
		"表外落 codex 文案（保守方向：只说「凭据过期」，不指名 SIWC 登录页）")
	require.NotEqual(t, ProbeErrorCodexTokenExpired, ProbeErrorSIWCTokenExpired)
	require.Len(t, ProbeErrorSIWCTokenExpired, 47, "spec §5.3 文案等长 47 字节")
	require.Len(t, ProbeErrorCodexTokenExpired, 47)
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"net/http"
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
)

// upstreamInputCodes 本切片唯一承认的码集（spec-inband-input-error-kind §11）：
// 上游 codex-api 的「输入内容类」6 码，全部映射 400。
//
// 这张表只用于**断言**，不是生产码表——生产码表只有一份，在 SDK 的
// `upstreamInputStatusCodes`（`UpstreamStatusForCode`）。用例专门写了第二处字面量，
// 是为了让「转发结果」与 SDK 的「真值」逐码对照：若哪天有人在网关侧另写一份码集
// （或只转发一部分），这里与 SDK 的差异会立刻变红。
var upstreamInputCodes = []string{
	"context_length_exceeded",
	"invalid_prompt",
	"content_policy_violation",
	"cyber_policy",
	"bio_policy",
	"misalignment_policy_violation",
}

// TestUpstreamCodeStatus 唯一转发入口的取值面：输入内容类 6 码 ⇒ 400；账号/用量/
// 容量类码与未知码 ⇒ ok=false（调用方必须退回 BASE 口径）。
func TestUpstreamCodeStatus(t *testing.T) {
	t.Run("输入内容类 6 码 ⇒ 400", func(t *testing.T) {
		for _, code := range upstreamInputCodes {
			status, ok := UpstreamCodeStatus(code)
			require.True(t, ok, "码 %q 必须命中码表", code)
			require.Equal(t, http.StatusBadRequest, status, "码 %q ⇒ 400", code)
		}
	})

	t.Run("大小写不敏感", func(t *testing.T) {
		status, ok := UpstreamCodeStatus("Context_Length_Exceeded")
		require.True(t, ok, "SDK 侧小写归一")
		require.Equal(t, http.StatusBadRequest, status)
	})

	t.Run("账号/用量/容量类码不在表内", func(t *testing.T) {
		// 这些码换号有意义（spec §2 非目标）⇒ 必须留在 5xx/429 现状。
		for _, code := range []string{
			"usage_limit_reached", "insufficient_quota", "server_is_overloaded",
			"overloaded", "RateLimitExceeded", "model_not_found", "access_program_not_enabled",
		} {
			status, ok := UpstreamCodeStatus(code)
			require.False(t, ok, "码 %q 不得进表（账号/用量类）", code)
			require.Zero(t, status, "未命中时不得返回任意状态：%q", code)
		}
	})

	t.Run("空码/未知码 ⇒ (0,false)", func(t *testing.T) {
		for _, code := range []string{"", "no_such_code", "request_too_large"} {
			status, ok := UpstreamCodeStatus(code)
			require.False(t, ok, "码 %q 不在表内", code)
			require.Zero(t, status)
		}
	})
}

// TestUpstreamCodeStatusDelegatesToSDK 钉住「唯一转发、零码集副本」：本包返回的
// (状态, 命中) 必须与 SDK 的 `UpstreamStatusForCode` **逐码相同**。
//
// 若网关侧将来复制一份码集（或按用途裁剪转发），这条对照会红——码表的唯一来源是
// SDK，网关只消费结论（与 fatal.go 的判据归属同一条尺子）。
func TestUpstreamCodeStatusDelegatesToSDK(t *testing.T) {
	codes := append([]string{}, upstreamInputCodes...)
	// 反向样本：账号/用量类 + 未知 + 空码，两侧都必须给出"未命中"。
	codes = append(codes,
		"usage_limit_reached", "insufficient_quota", "server_is_overloaded",
		"model_not_found", "no_such_code", "", "Context_Length_Exceeded",
	)
	for _, code := range codes {
		wantStatus, wantOK := codexsdk.UpstreamStatusForCode(code)
		gotStatus, gotOK := UpstreamCodeStatus(code)
		require.Equal(t, wantOK, gotOK, "码 %q 的命中与否必须与 SDK 一致", code)
		require.Equal(t, wantStatus, gotStatus, "码 %q 的状态必须与 SDK 一致", code)
	}
}

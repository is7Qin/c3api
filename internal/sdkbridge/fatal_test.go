// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
)

// 三条判据的接线本身（不是判据内容——码集归 SDK，判错判对由 SDK 自己的用例负责）。
// 这里钉的是网关最容易写错的三件事：包了一层的错误要能穿透、nil 不得当真、
// 别把"网络/取消"误当成"上游空闲超时"。
func TestFatalPredicates(t *testing.T) {
	// ClassifyFatal：判死帧 vs 内容帧。
	require.Error(t, ClassifyFatal([]byte(`{"type":"error","error":{"code":"token_invalidated"}}`)))
	require.NoError(t, ClassifyFatal([]byte(`{"type":"response.created","response":{"id":"r"}}`)))
	require.NoError(t, ClassifyFatal(nil))

	// IsInvalidBody：必须穿透 EnvelopeError 包装（SDK 在出网前拒绝 ⇒ not_sent）。
	wrapped := NewEnvelopeError(400, `{"error":{"message":"bad"}}`, codexsdk.ErrInvalidRequestBody)
	require.True(t, IsInvalidBody(wrapped), "包装后的本地拒绝必须仍被识别")
	require.True(t, IsInvalidBody(fmt.Errorf("dial: %w", codexsdk.ErrInvalidRequestBody)))
	require.False(t, IsInvalidBody(nil))
	require.False(t, IsInvalidBody(context.Canceled), "取消不是本地拒绝")

	// IsWSIdleTimeout：上游读空闲 ≠ 网关预算到期 ≠ 客户端取消。
	require.True(t, IsWSIdleTimeout(fmt.Errorf("recv: %w", codexsdk.ErrWSIdleTimeout)))
	require.False(t, IsWSIdleTimeout(nil))
	require.False(t, IsWSIdleTimeout(context.DeadlineExceeded))

	// IsWSMessageTooLarge：请求级 400（发送前拦截 / 首 text 前 1009），
	// 不是账号死亡或读空闲；穿透 SDK 错误链。
	require.True(t, IsWSMessageTooLarge(fmt.Errorf("recv: %w", codexsdk.ErrWSMessageTooLarge)))
	require.True(t, IsWSMessageTooLarge(codexsdk.ErrWSMessageTooLarge))
	require.False(t, IsWSMessageTooLarge(nil))
	require.False(t, IsWSMessageTooLarge(codexsdk.ErrInvalidRequestBody))
	require.False(t, IsWSMessageTooLarge(context.Canceled))
}

// TestWSCloseBeforeTerminalPredicate 终态前关闭事实的取码口（spec ws-close-truth
// §4 A7）：判据穿透 errors.As 取出 code/reason；nil 与无关错误一律 ok=false。
//
// 为什么必须能穿透：SDK 的 *WSClosedBeforeTerminal 会被适配层/传输层包一层
// （EnvelopeError、DialError、fmt.Errorf），而关闭码只是**事实**——判据松了会把
// 普通断流当成「终态前关闭」，紧了会丢掉关闭码。
//
// 三元组 `(code, reason, ok)` 是**唯一**判据：布尔谓词 `IsWSClosedBeforeTerminal`
// 已删除（生产引用为 0，留着只会让同一个事实有两种写法）。
func TestWSCloseBeforeTerminalPredicate(t *testing.T) {
	closed := &codexsdk.WSClosedBeforeTerminal{Code: 1011, Reason: "upstream overloaded"}

	code, reason, ok := WSCloseBeforeTerminal(closed)
	require.True(t, ok)
	require.Equal(t, 1011, code, "Code 字段名不可改（SDK 与网关共用该类型）")
	require.Equal(t, "upstream overloaded", reason)

	// 穿透包装：fmt.Errorf / EnvelopeError 两层。
	wrapped := NewEnvelopeError(500, `{"error":{"message":"boom"}}`, fmt.Errorf("read: %w", closed))
	code, reason, ok = WSCloseBeforeTerminal(wrapped)
	require.True(t, ok, "必须穿透 EnvelopeError + fmt 包装（errors.As）")
	require.Equal(t, 1011, code)
	require.Equal(t, "upstream overloaded", reason)

	// 无 close frame 的 abrupt 关闭也是同一类型，只是 code == 0。
	code, reason, ok = WSCloseBeforeTerminal(&codexsdk.WSClosedBeforeTerminal{})
	require.True(t, ok)
	require.Zero(t, code, "Code 0 = 没观测到 close frame（事实，不是缺失值）")
	require.Empty(t, reason)

	// nil / 无关错误：ok=false（不得把普通断流当成「终态前关闭」）。
	_, _, ok = WSCloseBeforeTerminal(nil)
	require.False(t, ok)
	_, _, ok = WSCloseBeforeTerminal(context.Canceled)
	require.False(t, ok)
	_, _, ok = WSCloseBeforeTerminal(codexsdk.ErrWSIdleTimeout)
	require.False(t, ok)

	// 契约锁：*WSClosedBeforeTerminal **不** Unwrap 到 io.EOF（SDK 有意为之）。
	// 判「干净结束但没到终态」只能靠本谓词——写成 errors.Is(err, io.EOF) 会漏判。
	require.False(t, errors.Is(closed, io.EOF),
		"SDK 的终态前关闭不包 io.EOF：判据必须是本谓词，不是 errors.Is(err, io.EOF)")
}

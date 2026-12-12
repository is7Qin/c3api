// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	codexsdk "github.com/is7Qin/codex-sdk"
)

// 上游「输入内容类」错误码 → HTTP 等价状态的**唯一转发入口**
// （spec-inband-input-error-kind §4/§5.2）。
//
// 归属理由与 fatal.go 同一把尺子：哪些码属于「这个请求本身有问题」（换任何账号都会
// 同样失败 ⇒ 不换号、不冷却）是 SDK 与上游协议之间的事实，不是网关的策略。码表在
// `codex-sdk/upstream_error.go`（该包是上游错误唯一分类点），本包只转发、**不持有
// 任何码集副本**——网关侧（`internal/proxy`）也只经这里查表，不 import SDK
// （`boundary_gate_test.go` 的边界门：非测试文件里唯一允许 import SDK 的包是本包）。
//
// 返回 `(0, false)` 表示"这个码不在表里"（含空码）：调用方必须退回 BASE 行为
// （未提交出口 `statusOf`、已提交归因 5xx + 状态 0），**不得**把 0 当成状态码写出去。
func UpstreamCodeStatus(code string) (int, bool) {
	return codexsdk.UpstreamStatusForCode(code)
}

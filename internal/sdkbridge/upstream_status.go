// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	codexsdk "github.com/is7Qin/codex-sdk"
)

// 上游错误码（输入族 + 配额族）→ HTTP 等价状态的**唯一转发入口**
// （spec-inband-input-error-kind §4/§5.2、spec-siwc-quota-error-semantics D1/D2）。
//
// 归属理由与 fatal.go 同一把尺子：哪些码属于「这个请求本身有问题」（换任何账号都会
// 同样失败 ⇒ 不换号、不冷却）与哪些码属于「这个账号当下被限流/配额耗尽」（可恢复、
// 换号有意义 ⇒ 429）是 SDK 与上游协议之间的事实，不是网关的策略。两族码表都在
// `codex-sdk/upstream_error.go`（该包是上游错误唯一分类点），分表是为了让「4xx 还是
// 429」一眼可读：输入内容族 ⇒ 400，配额/限流族 ⇒ 429。本包只转发、**不持有任何码集
// 副本**——网关侧（`internal/proxy`）也只经这里查表，不 import SDK
// （`boundary_gate_test.go` 的边界门：非测试文件里唯一允许 import SDK 的包是本包）。
//
// **冷却时长不在本表的语义里**（本表只回答"码 → 等价状态"）：码表只吃 `error.code`，
// 永远产生不了 `ResetAt`；宿主的实际口径是 429 ⇒ `seed-429`（throttle retry_after +
// use_reset，无 `ResetAt` ⇒ 兜底 **30s**）vs 5xx ⇒ `seed-5xx`（open **10m**），
// 细节见 `internal/proxy/stream_failure.go` 的配额族段。
//
// 返回 `(0, false)` 表示"这个码不在任何表里"（含空码）：调用方必须退回 BASE 行为
// （未提交出口 `statusOf`、已提交归因 5xx + 状态 0），**不得**把 0 当成状态码写出去。
func UpstreamCodeStatus(code string) (int, bool) {
	return codexsdk.UpstreamStatusForCode(code)
}

// QuotaCodes 返回配额/限流族的**键集副本**（SDK `QuotaStatusCodes` 的转发）。
//
// 为什么必须转发而不是让调用方读 SDK：跨仓一致性门禁（domain 容量族 vs SDK 配额族
// 的双向差集）要能全量遍历该族，而网关的 SDK import 面只剩本包。门禁因此只 import
// `internal/sdkbridge`（`internal/domain/usage_face_gate_test.go`），`sdkbridge` 的
// 测试白名单不用放宽。
//
// 返回副本：调用方改返回值不影响 SDK 的包级表，也不影响本层的下一次调用（这里不再
// 拷贝一次——SDK 已经返回新切片，再拷一份只是无意义的分配）。
func QuotaCodes() []string {
	return codexsdk.QuotaStatusCodes()
}

// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"errors"
	"io"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
)

// RetryAdvice carries only the SDK's frozen submission and delay facts.
// No observation is the zero value. Only Unsent proves the turn was not sent.
type RetryAdvice struct {
	Unsent, Forbidden, InvalidHint bool
	NotBefore                      time.Time
}

func ResponsesRetryAdvice(err error) RetryAdvice {
	a := codexsdk.ResponsesRetryAdvice(err)
	return RetryAdvice{Unsent: a.Replay == codexsdk.ReplayUnsent, Forbidden: a.Replay == codexsdk.ReplayForbidden,
		InvalidHint: a.InvalidHint, NotBefore: a.NotBefore}
}

// ResponsesReadAdvice cannot grant replay. Only the SDK's WS view (including
// its lazy HTTP fallback) isolates foreign read errors from the current hint.
// Raw HTTP bodies may return a wrapped error from an entirely different call.
func ResponsesReadAdvice(body io.ReadCloser, err error) RetryAdvice {
	a := ResponsesRetryAdvice(err)
	if _, managed := codexsdk.ResponsesWSBody(body); !managed || a.Unsent {
		return RetryAdvice{Forbidden: a.Unsent || a.Forbidden}
	}
	return a
}

// ResponsesPayloadVeto is for SSE errors decoded outside the SDK.
func ResponsesPayloadVeto(code, typ string) bool {
	return codexsdk.IsResponsesTurnLimit(code, typ)
}

// Retain the original error chain (including outer SDK vetoes) while keeping
// the same envelope text as the matched HTTP or dial error.
type envelopeCause struct {
	error
	cause error
}

func (e envelopeCause) Unwrap() error { return e.cause }

func sdkCause(matched, original error) error {
	if matched == original {
		return original
	}
	return envelopeCause{matched, original}
}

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
// **冷却时长不在本表的语义里**（本表只回答"码 → 等价状态"）：码表只吃
// `error.code` / `error.type`，永远产生不了 `ResetAt`；宿主的实际口径是
// 429 ⇒ `seed-429`（throttle retry_after + use_reset，相对冷却 = max(规则档位,
// **耗尽族 10m 下限**)，`ResetAt` 仍为 nil ⇒ 异步额度补拉照旧生效）vs
// 5xx ⇒ `seed-5xx`（open **10m**），细节见 `internal/proxy/stream_failure.go` 的
// `quotaCooldownFloor` 与 `internal/scheduler/sink.go` 的下限分支。
//
// 返回 `(0, false)` 表示"这个码不在任何表里"（含空码）：调用方必须退回 BASE 行为
// （未提交出口 `statusOf`、已提交归因 5xx + 状态 0），**不得**把 0 当成状态码写出去。
func UpstreamCodeStatus(code string) (int, bool) {
	return codexsdk.UpstreamStatusForCode(code)
}

// UpstreamStatusFrom 是「上游错误载荷 → HTTP 等价状态」的**唯一归因入口**：
// `code` 查两张既有表（输入族 400 / 配额族 429），`typ` **只查耗尽族**。
//
// 为什么要看 `typ`：`usage_limit_reached` 这类聊天计划额度码由上游放在
// `error.type` 里（`error.code` 为空），只看 `code` 就会把它当未知码 ⇒ 未提交出口
// 落 502、已提交面归 5xx。两处消费（未提交出口的状态折算与已提交流的序 1 归类）
// 都走本函数，所以同一个上游事实不会在两面给出不同结论。
//
// 为什么 `typ` **只查耗尽族**、不是整个配额族：① `PayloadError.Type` 不可靠
// （`{"type":"error","code":"invalid_request_error"}` 会退化成字面量 `"error"`，
// 真类别在 `code` 里）⇒ 不能按 `Type` **分档**；② 只有耗尽族有「码落在 `error.type`
// 且 `error.code` 为空」的实证，普通限流族没有；③ 扩大回退会改写既有能力边界：
// `internal/proxy/stream_failure_contract_test.go` 钉住「`data:` 内的 `status` 不
// 参与归因 ⇒ 5xx」，其夹具的 `error.type` 正是普通限流族的 `rate_limit_error`，
// 把整个配额族纳入回退会让它翻成 429。这不与「按 `error.type` 分档不可行」冲突：
// 本函数只做**查一张已知表**，未命中即回落到状态驱动，不构成分档。
//
// 命中耗尽族后的状态取码表里该码**自己的**等价状态（不在这里写 429 字面量——那是
// 第二份「码 → 状态」映射）；码表若给出 `ok=false`（耗尽族与配额族不再相交）就退回
// 未命中，绝不猜。
func UpstreamStatusFrom(code, typ string) (int, bool) {
	if status, ok := codexsdk.UpstreamStatusForCode(code); ok {
		return status, true
	}
	if typ != "" && codexsdk.IsQuotaExhaustion(typ) {
		return codexsdk.UpstreamStatusForCode(typ)
	}
	return 0, false
}

// QuotaExhaustionCodes 返回**耗尽族**的键集副本（SDK `QuotaExhaustionCodes` 的转发，
// 字典序）。耗尽族 ⊂ 配额族：普通限流码不在其中。
//
// 唯一用途是让「哪些码算耗尽」只有一份事实源：数据面归因（`UpstreamStatusFrom` 的
// `typ` 回退）与冷却下限（`internal/proxy` 的 `quotaCooldownFloor`）都经这里，宿主
// 不自建码集。测试用它钉族划分，生产用它判断下限是否需要加。
func QuotaExhaustionCodes() []string {
	return codexsdk.QuotaExhaustionCodes()
}

// IsQuotaExhaustion 报告该码是否属于耗尽族（大小写不敏感；空串恒 false）。
//
// 这是冷却下限的**唯一判据**（`internal/proxy` 不持有任何码集）。
func IsQuotaExhaustion(code string) bool {
	return codexsdk.IsQuotaExhaustion(code)
}

// 用类型标记 WS 读错的来源；单指针值保留原错误链、状态和 RawJSON。
type wsReadError struct{ *codexsdk.HTTPError }
type wsFrameError struct{ wsReadError }
type wsFallbackError struct{ wsReadError }

func (e wsReadError) Unwrap() error   { return e.HTTPError }
func (e wsReadError) StatusCode() int { return e.HTTPError.StatusCode }

// MarkWSReadError 只接收 WS 臂 Body.Read 的错误。带 status 的错误帧和首 text 前
// 1009 回退后的 HTTP 拒绝都是裸 *HTTPError，来源只查本次交换，不查线程粘性。
func MarkWSReadError(body io.ReadCloser, err error) error {
	he, ok := err.(*codexsdk.HTTPError)
	if !ok {
		return err
	}
	fallback, managed := codexsdk.ResponsesWSBody(body)
	if !managed {
		return err
	}
	if fallback {
		return wsFallbackError{wsReadError{he}}
	}
	return wsFrameError{wsReadError{he}}
}

// ResponsesErrorSource 区分事件（WS 错误帧或 HTTP 首帧守卫）与惰性 HTTP 回退。
// 其他读错（含判死）不能凭 RawJSON 推断来源。
func ResponsesErrorSource(err error) (event, fallback bool) {
	if _, ok := errors.AsType[wsFallbackError](err); ok {
		return false, true
	}
	_, ws := errors.AsType[wsFrameError](err)
	return ws || HTTPErrorCode(err) != "", false
}

// HTTPErrorCode 取 SDK `*HTTPError` 携带的上游错误码（**首帧守卫路径**的码回读口）。
//
// 为什么需要它：首帧守卫命中时 SDK 已经把失败声明的码**折算成等价状态**并返回
// `*HTTPError{StatusCode, Raw, Code}`——错误链里没有 `*sserelay.PayloadError`。只读
// 载荷的取码点于是把「码已经被折算掉了」误读成「这次失败没有码」，丢掉耗尽族的
// 冷却下限（同一账号同一个 `usage_limit_reached`：声明在内容帧前 30s、内容帧后
// 10m）。`Code` 只在守卫路径非空（`firstFrameErrorCode` 的结果）；其余构造点
// （HTTP 非 2xx、WS 升级失败、错误事件帧、合成失败终态）恒空 ⇒ 调用方拿到空串按
// 「无码」处理，退回 BASE 的规则档位冷却。
//
// 这是网关回读该码的**唯一转发点**（`internal/proxy` 不 import SDK，见
// `boundary_gate_test.go`）。SDK 错误可能被信封（`*EnvelopeError`）包装，
// `errors.AsType` 沿 Unwrap 链取到 `*HTTPError`。
func HTTPErrorCode(err error) string {
	he, ok := errors.AsType[*codexsdk.HTTPError](err)
	if !ok {
		return ""
	}
	return he.Code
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

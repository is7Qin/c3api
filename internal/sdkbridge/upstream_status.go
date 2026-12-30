// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// RetryAdvice carries this attempt's replay and delay facts. The host can only
// veto replay. Only the SDK's Unsent proves the turn was not sent.
type RetryAdvice struct {
	Unsent, Forbidden, InvalidHint bool
	NotBefore                      time.Time
}

func ResponsesRetryAdvice(err error) RetryAdvice {
	a := codexsdk.ResponsesRetryAdvice(err)
	return RetryAdvice{Unsent: a.Replay == codexsdk.ReplayUnsent, Forbidden: a.Replay == codexsdk.ReplayForbidden,
		InvalidHint: a.InvalidHint, NotBefore: a.NotBefore}
}

type WSBackpressure = codexsdk.WSBackpressure

// ResponsesWSBackpressure accepts only the current translateError result.
func ResponsesWSBackpressure(err error) WSBackpressure {
	e, _ := err.(backpressureError)
	return e.pressure
}

// IsWSBackpressure identifies the transport error, not its provenance.
// Only a current call or the actual response body can prove local pressure.
func IsWSBackpressure(err error) bool { return errors.Is(err, codexsdk.ErrWSBackpressure) }

func ResponsesWSBodyBackpressure(body io.ReadCloser) WSBackpressure {
	return codexsdk.ResponsesWSBodyBackpressure(body)
}

func readFatalShape(err error) (direct, isolated bool) {
	switch err.(type) {
	case *codexsdk.AccountDisabledError, *codexsdk.AuthPermanentlyRevokedError, *codexsdk.RefreshOAuthError, *codexsdk.CallbackDeliveryError:
		return true, false
	case *fallbackReadError:
		return false, true
	}
	return false, false
}

// IsWSReadRejection accepts only a consumed direct SDK rejection, including
// a refused lazy POST. External POST body errors have already been isolated
// by the SDK (HTTPError) or fallbackResponseBody (fatal). Never unwrap here.
func IsWSReadRejection(body io.ReadCloser, err error) bool {
	_, managed := codexsdk.ResponsesWSBody(body)
	if !managed || err == nil {
		return false
	}
	_, httpErr := err.(*codexsdk.HTTPError)
	direct, _ := readFatalShape(err)
	return httpErr || direct
}

// IsAttemptAccountFatal is the retry classifier. A match on an external
// reader only disqualifies replay; it cannot authorize a provider callback.
func IsAttemptAccountFatal(err error) bool {
	return IsFatal(err) || IsBPSAccountFatal(err)
}

type fallbackReadError struct{ error }

func (e *fallbackReadError) Unwrap() error { return e.error }

// ResponsesExternalRead is for an unmasked read after IsWSReadRejection.
// Only a fallback POST body adds an isolation layer. Ordinary HTTP may
// return a previous fallback's marker verbatim; leave its status hidden.
func ResponsesExternalRead(resp *http.Response, err error) (error, bool) {
	fallback, managed := codexsdk.ResponsesWSBody(resp.Body)
	lazyPOST := managed && fallback && codexsdk.ResponsesBusinessStream(resp)
	if e, ok := err.(*fallbackReadError); ok {
		_, immediate := resp.Body.(fallbackResponseBody)
		if immediate || lazyPOST {
			err = e.error
		}
	}
	return err, !managed || lazyPOST
}

// ResponsesReadAdvice cannot grant replay. Only the SDK's WS view (including
// its lazy HTTP fallback) isolates foreign read errors from the current hint.
// Raw HTTP bodies may return a wrapped error from an entirely different call.
func ResponsesReadAdvice(body io.ReadCloser, err error, hostReadFailure bool) RetryAdvice {
	a := ResponsesRetryAdvice(err)
	fallback, managed := codexsdk.ResponsesWSBody(body)
	if !managed || a.Unsent {
		return RetryAdvice{Forbidden: a.Unsent || a.Forbidden}
	}
	if hostReadFailure && !fallback {
		a.Forbidden = true
	}
	return a
}

type ResponsesRejection = codexsdk.ResponsesRejection
type InputCorrection = codexsdk.InputCorrection

// ManagedWSBody checks the actual transport after reading, excluding HTTP fallback.
func ManagedWSBody(body io.ReadCloser) bool {
	fallback, managed := codexsdk.ResponsesWSBody(body)
	return managed && !fallback
}

// ManagedWSReadCancellation is for a consumed Read error, before Close. Only
// the managed WS arm may add the SDK's single replay-veto wrapper.
func ManagedWSReadCancellation(body io.ReadCloser, readErr error) bool {
	return ManagedWSBody(body) && (readErr == context.Canceled || errors.Unwrap(readErr) == context.Canceled)
}

// ResponsesStreamRejection checks the actual source after reading a complete
// REST event. The caller vetoes correction on downstream commitment for all
// transports and on earlier data for HTTP (including fallback). The SDK tracks
// prior messages for managed WS.
func ResponsesStreamRejection(resp *http.Response, event, data []byte) ResponsesRejection {
	return codexsdk.ResponsesStreamRejection(resp, event, data)
}

// ResponsesInputRejection keeps native WS classification code-only.
func ResponsesInputRejection(event, data []byte) (code string, status int) {
	return codexsdk.ResponsesInputRejection(event, data)
}

// QuotaRejection retains only SDK facts. Unsafe requires a safe failure,
// not quota suspension; only a nonempty QuotaReason establishes exhaustion.
type QuotaRejection codexsdk.QuotaRejection

// ResponsesRejectionOf is for SDK call errors, not arbitrary Body.Read errors.
func ResponsesRejectionOf(err error) QuotaRejection {
	return QuotaRejection(codexsdk.ResponsesRejectionOf(err))
}

// ResponsesReadRejection trusts only SDK-managed reads (including lazy fallback).
func ResponsesReadRejection(body io.ReadCloser, err error) QuotaRejection {
	if _, managed := codexsdk.ResponsesWSBody(body); !managed {
		return QuotaRejection{}
	}
	return ResponsesRejectionOf(err)
}

// RedactBody is a disclosure veto only. RawJSON can expose a previous SDK
// response through an external read/transport error, even when the current
// call has no rejection facts. Never promote the inner result to a report.
func (r QuotaRejection) RedactBody(err error) bool {
	if r.Unsafe || r.QuotaReason != "" {
		return true
	}
	if he, ok := errors.AsType[*codexsdk.HTTPError](err); ok {
		prior := codexsdk.ResponsesRejectionOf(he)
		return prior.Unsafe || prior.QuotaReason != ""
	}
	return false
}

// InspectResponsesFailure is only for an already identified failure event.
func InspectResponsesFailure(raw []byte) QuotaRejection {
	return QuotaRejection(codexsdk.InspectResponsesFailure(raw))
}

// An unverified POST (including a redirect or lazy fallback) cannot suspend
// the account, but its declaration must not leak through a mapper either.
func ResponsesStreamQuota(resp *http.Response, raw []byte) QuotaRejection {
	r := InspectResponsesFailure(raw)
	if r.QuotaReason != "" && !codexsdk.ResponsesBusinessStream(resp) {
		return QuotaRejection{Unsafe: true}
	}
	return r
}

func QuotaReason(code, typ string) string { return codexsdk.QuotaReason(code, typ) }

// Only a due reservation needs profile-specific validation. Use the selected
// face, not Prepare: a dry run must not touch credentials or a conversation.
func IsNewGeneration(payload []byte, face credential.Face, transport domain.CodexResponsesTransport, format domain.RequestFormat) bool {
	return codexsdk.IsNewGeneration(payload, face == credential.FaceSIWCPlatform, codexTransport(transport), format == domain.FormatOpenAIResponsesWS)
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

// UpstreamStatusFrom 是「上游错误载荷 → HTTP 等价状态」的唯一归因入口。
// 先用 code 查 SDK 码表（输入族 400 / 配额族 429），未命中才用 typ 查耗尽族。
// 仅查 code 时传空 typ。两者均未命中返回 (0, false)，调用方不得把 0 写作状态码。
// 网关不复制 SDK 码表；冷却时长和 ResetAt 不由本函数决定。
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

// ResponsesCallRejection accepts the direct bridge envelope (nil resp) or a
// managed read. The SDK isolates borrowed errors on lazy HTTP fallback; raw
// HTTP bodies have no such boundary and can return real prior envelopes.
func ResponsesCallRejection(resp *http.Response, err error) ResponsesRejection {
	if resp != nil {
		if _, managed := codexsdk.ResponsesWSBody(resp.Body); managed {
			return codexsdk.ResponsesCallRejection(err)
		}
	} else if e, ok := err.(*EnvelopeError); ok && e != nil {
		return codexsdk.ResponsesCallRejection(e.Err)
	}
	return ResponsesRejection{}
}

// ResponsesReadPayload 只借用本次读体直接标记的 SDK 原文；nil 表示无证据。
// 不沿错误链回溯：普通读错可能包装另一次交换的拒绝。
func ResponsesReadPayload(err error) (raw []byte, fallback bool) {
	switch e := err.(type) {
	case wsFrameError:
		return e.Raw, false
	case wsFallbackError:
		return e.Raw, true
	}
	return nil, false
}

// ResponsesCallEvent 只在 Responses 调用失败时借用本次事件。不能沿调用方或
// sdkCause 的包装链寻找历史错误；普通 HTTP 非 2xx 和升级拒绝没有事件标记。
func ResponsesCallEvent(err error) (raw []byte, guardCode string, selectedObject bool) {
	env, ok := err.(*EnvelopeError)
	if !ok || env == nil {
		return nil, "", false
	}
	he, ok := env.Err.(*codexsdk.HTTPError)
	if !ok {
		return nil, "", false
	}
	raw, selectedObject = he.ResponsesEventPayload()
	if raw == nil {
		return nil, "", false
	}
	return raw, he.Code, selectedObject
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

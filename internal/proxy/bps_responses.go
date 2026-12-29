// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// A BPS selection must not fall through to the generic static-key or Codex
// caller when the adapter is missing or its selection cannot be prepared.
var errBPSResponsesNotIntegrated = &formatError{
	status: http.StatusServiceUnavailable,
	msg:    "BPS responses unavailable (adapter not wired)",
}

// bpsAttemptError carries failure classification without exposing the upstream
// error envelope or internal transport diagnostics to the client or logs.
type bpsAttemptError struct {
	cause   error
	noRetry bool
}

// RawJSON 透出上游错误体：pipeline 的规则匹配（when.error_message_contains）与
// err_logs 的 error_message 都从这里取，和 codex/静态 key 路径同形。客户端文案
// 仍由 Error()/规则默认给固定句，不直接回显这段正文。
func (e *bpsAttemptError) RawJSON() string {
	var raw interface{ RawJSON() string }
	if errors.As(e.cause, &raw) {
		return raw.RawJSON()
	}
	return ""
}

func (e *bpsAttemptError) Error() string { return "BPS upstream rejected request" }
func (e *bpsAttemptError) Unwrap() error { return e.cause }

var errBPSDispatched = &bpsAttemptError{noRetry: true}

// The gateway budget can wrap this failure. Searching the chain may only veto replay.
func bpsRetryVeto(err error) bool {
	e, ok := errors.AsType[*bpsAttemptError](err)
	return ok && e.noRetry
}

// Responses 聚合和已开流的读取都可能在 WS 写出后只返回 deadline。
// 仅否决重放，不推断上游是否收到；开流失败不算读体。
func withBPSReadVeto(err error, wsRead bool) error {
	advice, deadline := bpsReadDeadlineAdvice(err, wsRead)
	if !deadline {
		return err
	}
	return withRetryAdvice(err, advice)
}

func bpsReadDeadlineAdvice(err error, wsRead bool) (sdkbridge.RetryAdvice, bool) {
	if !wsRead || !errors.Is(err, context.DeadlineExceeded) {
		return sdkbridge.RetryAdvice{}, false
	}
	return bpsDeadlineAdvice(sdkbridge.ClassifyBPSFailure(err)), true
}

func bpsDeadlineAdvice(failure sdkbridge.BPSFailure) sdkbridge.RetryAdvice {
	return sdkbridge.RetryAdvice{Forbidden: failure.Kind == sdkbridge.BPSFailureUnknown && failure.Status == 0}
}

func bpsErrorResponse(err error) (int, *bpsAttemptError) {
	failure := sdkbridge.ClassifyBPSFailure(err)
	status := failure.Status
	if status < 400 || status > 599 {
		status = 0
	}
	if failure.Kind == sdkbridge.BPSFailureQuota && status == 0 {
		status = http.StatusTooManyRequests
	}
	noRetry := failure.Dispatched || failure.Kind == sdkbridge.BPSFailureQuota ||
		failure.Kind == sdkbridge.BPSFailureAmbiguous || failure.Kind == sdkbridge.BPSFailureIdleTimeout ||
		failure.Kind == sdkbridge.BPSFailureIncomplete
	return status, &bpsAttemptError{cause: err, noRetry: noRetry}
}

func isBPSLocalReject(err error) bool {
	return sdkbridge.ClassifyBPSFailure(err).Kind == sdkbridge.BPSFailureLocalReject
}

// bpsSkipsContinuation reports whether the selected account must skip
// continuation resolution: BPS has no server-side continuation, so the id is
// left in the request for the SDK to drop. c3api deliberately does no body
// work here (no scan/copy/marshal) — stripping is the SDK's job.
//
// 判据是 Selection 上的**构造期政策位**（预留装配点按凭据通道算一次），本函数只做
// 字段读：数据面不再为这个结论查能力表/通道表（spec §9：政策构造期定型）。
func bpsSkipsContinuation(sel *api.Selection) bool {
	return sel != nil && sel.SkipContinuation
}

// bpsInvalidBody builds the client-facing 400 for a pre-dial rejection. The SDK
// knows which field is wrong, so the message names it instead of the opaque
// "invalid request body" that gave operators nothing to act on.
func bpsInvalidBody(err error) *formatError {
	return &formatError{status: http.StatusBadRequest, msg: sdkbridge.BPSLocalRejectMessage(err)}
}

func writeBPSInvalidBodyFrame(ctx context.Context, client *websocket.Conn, err error) error {
	return writeCodexInvalidBodyFrameMessage(ctx, client, sdkbridge.BPSLocalRejectMessage(err))
}

func (p *Proxy) bpsHTTPError(ctx context.Context, w http.ResponseWriter, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, err error, delivery responseDelivery) (int, []byte, bool, error) {
	if isBPSLocalReject(err) {
		p.finishBPSLocalReject(ctx, reqID, groupID, start, sel, reqModel, domain.FormatOpenAIResponses)
		if delivery.isCommitted() {
			// 已提交 wire（§5.4 / §13 B1）：不 WriteHeader、不写 JSON，只写一组
			// Responses 错误帧；文案与未提交面同源（BPSLocalRejectMessage）。
			writeCommittedStreamError(w, domain.FormatOpenAIResponses, sdkbridge.BPSLocalRejectMessage(err))
			return 0, nil, true, nil
		}
		writeErr(w, bpsInvalidBody(err))
		return 0, nil, true, nil
	}
	code, safe := bpsErrorResponse(err)
	// 与 codex 路径一致：把上游错误体交给 pipeline，规则可以按 error.message 匹配，
	// err_logs 也能落真实原因；没有规则命中时仍是网关的固定 502 文案。
	return code, upstreamBody(err), false, markGatewayBudget(ctx, safe)
}

func (p *Proxy) finishBPSLocalReject(ctx context.Context, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, format domain.RequestFormat) {
	p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), format, http.StatusBadRequest, domain.Err4xx, usageTuple{}, start)), CommitNotSent))
}

func (p *Proxy) rejectBPSHTTP(ctx context.Context, w http.ResponseWriter, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, format domain.RequestFormat, delivery responseDelivery) {
	if sel == nil {
		if delivery.isCommitted() {
			writeCommittedStreamError(w, domain.FormatOpenAIResponses, errBPSResponsesNotIntegrated.msg)
			return
		}
		writeErr(w, errBPSResponsesNotIntegrated)
		return
	}
	sel.HandleOrDetached().Release()
	p.recordRejected(ctx, reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), format, errBPSResponsesNotIntegrated.status, domain.ErrBilling, 0, usageTuple{}, start, errBPSResponsesNotIntegrated.msg)
	if delivery.isCommitted() {
		// 已提交 wire（§5.4 / §13 B1）：记录面与释放顺序不变，错误面改一组
		// Responses 错误帧（不 WriteHeader、不写 JSON）。
		writeCommittedStreamError(w, domain.FormatOpenAIResponses, errBPSResponsesNotIntegrated.msg)
		return
	}
	writeErr(w, errBPSResponsesNotIntegrated)
}

// rejectBPSWS is the corresponding post-upgrade seam. WebSocket requests carry
// the local error in a standard Responses error frame rather than an HTTP 503.
func (p *Proxy) rejectBPSWS(ctx context.Context, client *websocket.Conn, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string) {
	if sel != nil {
		p.recordRejected(ctx, reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponsesWS, errBPSResponsesNotIntegrated.status, domain.ErrBilling, 0, usageTuple{}, start, errBPSResponsesNotIntegrated.msg)
		sel.HandleOrDetached().Release()
	}
	wsWriteError(client, errBPSResponsesNotIntegrated.msg, pendingWSRead(ctx) != nil)
}

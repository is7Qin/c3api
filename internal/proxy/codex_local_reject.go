// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// SDK 本地拒绝（spec §5.4）：SDK 的 invalid-request-body 判据表示请求体不能整形成
// Codex responses 请求（不是 JSON 对象 / 缺字符串 model / service_tier 含控制字节
// 等），SDK 在出网前拒绝。它是**客户端错误**：账号没坏、上游没收到任何字节，
// 换号也必然同结果。HTTP 两个 core、WS 拨号和首帧拒绝记录 400 / Err4xx；WS
// 后续帧拒绝只计数、回错误帧，会话继续。均不 Classify、不 MarkResult、不投递健康
// 事件、不故障转移。识别只在错误分支做（errors.Is），热路径零开销。
package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// codexInvalidBodyMsg 本地拒绝的通用日志与客户端兜底文案（不带 SDK 原文）。
const codexInvalidBodyMsg = "invalid request body"

// codexInvalidBodyJSON HTTP 本地拒绝体（OpenAI 错误形态；直连与转换车道同一份——
// 网关本地错误不按客户端协议改写，与 writeErr 的约定一致）。
var codexInvalidBodyJSON = []byte(`{"error":{"message":"invalid request body","type":"invalid_request_error"}}` + "\n")

// codexInvalidBodyFrame WS 本地拒绝错误帧（拨号、首帧、后续帧三处同一帧）。
var codexInvalidBodyFrame = []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"invalid request body"}}`)

// convLocalRejects 本地拒绝累计（进程级；四个落点共用），经 sdkbridge 的
// codex-conversation worker 以 conv_local_rejects 暴露。
//
// 计数归本包（拒绝发生在转发面），导出面给 worker：把读口当构造参数注入，而不是
// 让 worker 反向 import proxy——后者会成环。
var convLocalRejects atomic.Int64

// ConvLocalRejects 本地拒绝累计的只读快照（/ops/workers 的 conv_local_rejects）。
func ConvLocalRejects() int64 { return convLocalRejects.Load() }

// isCodexInvalidBody 判定 SDK 本地拒绝（穿透 sdkbridge.EnvelopeError 与
// SDK dial 错误的 Unwrap 链）；识别入口只有
// sdkbridge.IsInvalidBody 一处——本包不再直连 SDK 的错误码。
func isCodexInvalidBody(err error) bool {
	return sdkbridge.IsInvalidBody(err)
}

// finishCodexInvalidBody 本地拒绝收尾记录（四个落点共用）：计数 + 400/Err4xx
// 记录。不 Classify、不 MarkResult、不 emitCodexOutcome（dispatch 观测由循环的
// abandon 收口）。SDK 在出网前拒绝，“未发送”是确定事实 ⇒ commit_state =
// not_sent（不是 NULL/未知）。
func (p *Proxy) finishCodexInvalidBody(ctx context.Context, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, format domain.RequestFormat, err error) {
	convLocalRejects.Add(1)
	l := withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), format, http.StatusBadRequest, domain.Err4xx, usageTuple{}, start)), CommitNotSent)
	em := emOr(sdkbridge.CodexLocalRejectDiagnostic(err), codexInvalidBodyMsg)
	l.ErrorMessage = &em
	p.finish(ctx, start, sel, l)
}

// 只有桥层识别的专属错误才带 code；nil 复用既有预编码信封。
func codexRejectDetail(err error) map[string]string {
	code, msg := sdkbridge.CodexLocalReject(err)
	if code == "" {
		return nil
	}
	return map[string]string{"type": "invalid_request_error", "code": code, "message": msg}
}

// writeCodexInvalidBody 写 HTTP 本地拒绝体（头未提交时调用）。
func writeCodexInvalidBody(w http.ResponseWriter, err error) {
	if detail := codexRejectDetail(err); detail != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": detail})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(codexInvalidBodyJSON)
}

// writeCodexInvalidBodyFrame 向客户端写本地拒绝错误帧（不关闭连接：后续帧落点
// 会话继续；拨号与首帧落点由调用方随后关闭）。
func writeCodexInvalidBodyFrame(ctx context.Context, client *websocket.Conn, detail map[string]string) error {
	return writeWSLocalErrorFrame(ctx, client, http.StatusBadRequest, detail)
}

func writeCodexInvalidBodyFrameMessage(ctx context.Context, client *websocket.Conn, msg string) error {
	return writeWSLocalError(ctx, client, http.StatusBadRequest, msg)
}

func writeWSLocalError(ctx context.Context, client *websocket.Conn, status int, msg string) error {
	kind := "invalid_request_error"
	if status >= 500 || status == http.StatusTooManyRequests {
		kind = "gateway_error"
	}
	return writeWSLocalErrorFrame(ctx, client, status, map[string]string{"type": kind, "message": msg})
}

func writeWSLocalErrorFrame(ctx context.Context, client *websocket.Conn, status int, detail map[string]string) error {
	frame := codexInvalidBodyFrame
	if detail != nil {
		if b, err := json.Marshal(map[string]any{"type": "error", "status": status, "error": detail}); err == nil {
			frame = b
		}
	}
	wctx, cancel := context.WithTimeout(ctx, responsesWSCloseTimeout)
	defer cancel()
	return client.Write(wctx, websocket.MessageText, frame)
}

// rejectCodexWSInvalidBody 拨号/首帧落点的本地拒绝：写错误帧并按 relay 前错误策略关闭客户端，
// 记录 400。
func (p *Proxy) rejectCodexWSInvalidBody(r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, reqModel string, client *websocket.Conn, err error) {
	p.finishCodexInvalidBody(r.Context(), reqID, groupID, start, sel, reqModel, sel.Format, err)
	_ = writeCodexInvalidBodyFrame(context.Background(), client, codexRejectDetail(err))
	wsCloseAfterError(client, pendingWSRead(r.Context()) != nil)
}

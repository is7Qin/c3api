// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"errors"

	codexsdk "github.com/is7Qin/codex-sdk"
)

// 帧与错误的**判据出处**集中在这里。
//
// 归属理由：哪些码算账号死亡、哪些错误算"请求体不能整形"、哪一个是"上游读空闲
// 超时"——这三条都是 SDK 与上游协议之间的事实，不是网关的策略。网关只消费结论，
// 不维护码集副本，也不按状态码反推（4xx ≠ 凭据死，只有 SDK 说了才算）。

// ClassifyFatal 判定一帧上游数据是否在声明**账号级终止**（鉴权码失效 / 账号停用）。
//
// 调用方负责零分配预筛（本进程的成本决定，不是判据）：没有 `"error"` 字节的帧不
// 必进来。返回 nil 表示这一帧只是普通业务流。
func ClassifyFatal(frame []byte) error { return codexsdk.ClassifyFatalUpstream(frame) }

// IsInvalidBody 判定错误是否为 SDK 本地拒绝（请求体不能整形为上游可接受的形状）。
// 穿透 EnvelopeError 与 DialError 的 Unwrap 链——SDK 在**出网前**就拒绝，
// 所以这是"未发送"的确定事实，不是网络失败。
func IsInvalidBody(err error) bool {
	return err != nil && errors.Is(err, codexsdk.ErrInvalidRequestBody)
}

// CodexLocalReject 只给有专属恢复语义的本地拒绝返回固定码与文案；其余沿用通用信封。
func CodexLocalReject(err error) (code, message string) {
	switch {
	case errors.Is(err, codexsdk.ErrPlatformPreviousResponseNotFound):
		return "previous_response_not_found", "Previous response was not found."
	case errors.Is(err, codexsdk.ErrPlatformUnsupportedRequest):
		return "unsupported_request", "Unsupported request content or tool choice."
	}
	return "", ""
}

// CodexLocalRejectDiagnostic 仅为管理错误日志区分 SDK 本地拒绝原因，不回显错误原文。
// 通用拒绝或未知错误返回空串，由调用方沿用原日志文案。
func CodexLocalRejectDiagnostic(err error) string {
	switch {
	case errors.Is(err, codexsdk.ErrPlatformPreviousResponseNotFound):
		return "invalid request body: previous_response_not_found"
	case errors.Is(err, codexsdk.ErrPlatformChoiceConflict):
		return "invalid request body: siwc_choice_conflict"
	case errors.Is(err, codexsdk.ErrPlatformSearchHistory):
		return "invalid request body: siwc_search_history"
	}
	return ""
}

// IsWSIdleTimeout 判定错误是否为 SDK WS 通道的读空闲超时（一次取帧等待里没有任何
// 可交付帧；Ping/Pong 不续命）。归上游侧超时，不是网关自身预算到期。
func IsWSIdleTimeout(err error) bool { return errors.Is(err, codexsdk.ErrWSIdleTimeout) }

// WSCloseBeforeTerminal 取出 SDK 的「终态前关闭」事实：WS 关闭码与关闭 reason。
//
// 这是**事实**不是策略（spec ws-close-truth §3 D3）：关闭码只进可读文案，reason
// 只进进程日志（它是上游可控文本，进规则事件的 message 会被
// `error_message_contains` 之类条件当成策略输入）。码→归因/冷却的映射**不在
// 适配层**做——要按码加重惩罚请在控制台加规则。
//
// ok=false 表示错误链里没有该事实（含 nil）。errors.As 穿透 EnvelopeError /
// DialError 等包装——与 IsWSIdleTimeout 同形；SDK 的 *WSClosedBeforeTerminal
// **不** Unwrap 到 io.EOF，所以判「干净结束但没到终态」只能靠它，不能再
// `errors.Is(err, io.EOF)`。
func WSCloseBeforeTerminal(err error) (code int, reason string, ok bool) {
	code, reason, ok, _ = WSCloseBeforeTerminalSource(err)
	return
}

// WSCloseBeforeTerminalSource preserves attribution through arbitrary wrappers.
// Only an immediate cause can be the SDK replay veto's own close; the caller
// must also verify that veto and the actual managed body after reading.
func WSCloseBeforeTerminalSource(err error) (code int, reason string, ok, immediate bool) {
	closed, _ := errors.AsType[*codexsdk.WSClosedBeforeTerminal](err)
	if closed == nil {
		return 0, "", false, false
	}
	return closed.Code, closed.Reason, true, errors.Unwrap(err) == closed
}

// IsWSMessageTooLarge 判定错误是否为 SDK 的"请求帧超过上游宣告上限"
// （发送前拦截，或首 text 前 close 1009）。上游没有给 HTTP 状态，但语义是
// **请求级确定性 400**：请求过大，换号/重试必然同结果，不能按 network/5xx
// 冷却账号。穿透 SDK 错误链（errors.Is）。
func IsWSMessageTooLarge(err error) bool {
	return err != nil && errors.Is(err, codexsdk.ErrWSMessageTooLarge)
}

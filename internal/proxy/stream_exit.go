// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// streamExitKind 是 relay 读循环退出后的统一出口判定（§3.7，全 SSE 路径共用
// 单一判定；各 caller 不复制分支）。判定前调用方须已 StopTimer/汇合在途心跳以
// 冻结提交态（Relay 返回时已做）。
type streamExitKind int

const (
	// streamExitClientCancel 客户端取消：不补写。
	streamExitClientCancel streamExitKind = iota
	// streamExitWriteFailed 真实下行写失败（或写 deadline 已失效）：不补写。
	streamExitWriteFailed
	// streamExitUncommitted 未提交读取失败：交 pipeline（handled=false，可
	// failover/写 JSON）；Output 缓冲残余业务字节直接丢弃。
	streamExitUncommitted
	// streamExitCommitted 已提交且写侧可用：客户端协议 SSE error。
	streamExitCommitted
)

// classifyStreamExit 冻结提交态后的单一出口判定（§3.7）。取消/写失败/写 deadline
// 失效 → 不补写；未提交 → 交 pipeline（先把 caller 已采 usage/TTFT 写入 owner
// 观测 carryStreamUsage，使交 pipeline 的失败结束观测携带部分用量）；已提交且
// 写侧可用 → 客户端协议 SSE error。
//
// 区分「心跳/下行写失败自取消」（out.SelfCanceled → 写失败出口，不误记客户端
// 取消的健康惩罚）与「客户端先取消」（ctx 取消 → 客户端取消出口）。
//
// ctx 仅用于 (a) 识别客户端断开（ctx.Err()==Canceled）与 (b) 未提交分支读取
// owner dispatch 观测（carryStreamUsage）。五路传内部派生 ctx（生产路径为请求
// ctx 的子 ctx，二者取消同源且携带 dispatch 值）；codex images 合成路径传
// r.Context()——其 genErr 未必携带 context.Canceled、且生产路径内部超时 ctx
// 的取消同样源自 r.Context()，故仅取「取消信号」而放弃 carry（该路径未提交时
// 张数本为 0，无回归）。ctx 来源差异对判定无害。
func classifyStreamExit(ctx context.Context, out *sserelay.Output, err error, usage AttemptUsage, ttft *int64) streamExitKind {
	switch {
	case out.SelfCanceled():
		// 写失败触发 Output 取消上游 ctx：真实写失败出口（不补写）。
		return streamExitWriteFailed
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		return streamExitClientCancel
	case out.WriteFailed():
		return streamExitWriteFailed
	case !out.Committed():
		carryStreamUsage(ctx, usage, ttft)
		return streamExitUncommitted
	case ctx.Err() != nil:
		// 已提交但写 deadline 已失效（取消/总超时后 relay 设立即过期写 deadline，
		// 不承诺 SSE error 必达）：按失败收口、不补写。
		return streamExitWriteFailed
	default:
		return streamExitCommitted
	}
}

// carryStreamUsage 将 caller 已采 usage/TTFT 写到 owner dispatch 观测（若存在），
// 供 observeDispatchFailure 合并进 handled=false 观测；无 owner 观测（直接调用
// caller、不排空 loop）时 no-op。
func carryStreamUsage(ctx context.Context, usage AttemptUsage, ttft *int64) {
	if d := dispatchFromContext(ctx); d != nil {
		d.usage = usage
		d.ttft = ttft
	}
}

// terminalCloseOut 报告「尾随错误是否可以按成功收口」：客户端已拿到终态，且错误
// 不是取消类、也不是真实下行写失败（spec-responses-terminal-truth §3.3）。
//
// 取消**必须**排除：classifyStreamExit 的 streamExitClientCancel 负责 abort 记账
// （ResultClientCancel）与槽位释放口径；把取消吞成 success 会让一次「客户端已
// 收到终态后断开」的尝试漏记客户端侧结束。"已见终态"只说明交付完成，不说明本次
// 尝试以成功结束。四条车道（responses 透传 / codex 直连 / 转换 / codex converted）
// 共用本谓词，避免各写一套漏项（R2 评审 must-fix）。
func terminalCloseOut(ctx context.Context, err error, terminalSeen, writeFailed bool) bool {
	return err != nil && terminalSeen && !writeFailed &&
		!errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled)
}

// code 仅用于已知输入拒绝；限流是独立类别，不借用输入错误码。
type clientStreamError struct {
	message, code string
	rateLimit     bool
}

// 只有 SSE 的 event: error 带顶层 type；字段顺序与原 JSON 字节一致。
type responsesInputEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
	Type string `json:"type,omitempty"`
}

func (e clientStreamError) inputEnvelope() (v responsesInputEnvelope) {
	v.Error.Code, v.Error.Message, v.Error.Type = e.code, e.message, "invalid_request_error"
	return v
}

// responseErrorSource 先选定码和所属对象，其他字段按需在同层读取，不复制整帧。
type responseErrorSource struct {
	raw           []byte
	code, message string
}

func (s responseErrorSource) field(name string) string {
	return gjson.GetBytes(s.raw, name).Str
}

// 只借用首个同名对象。逐字段查完整路径可能跨重复的 error 键拼接诊断。
func responseErrorObject(raw []byte, key string) []byte {
	var field [1][]byte
	scanUniqueTopLevelKeys(raw, []string{key}, field[:])
	return field[0]
}

func selectResponseError(raw []byte, guardCode string, event bool) responseErrorSource {
	if !gjson.ValidBytes(raw) {
		return responseErrorSource{code: guardCode}
	}
	s := responseErrorSource{code: guardCode}
	if guardCode != "" {
		// 守卫已选定码，即使是 response.failed 也不能改选另一层的码。
		for _, key := range [...]string{"error", "detail", "response"} {
			s.raw = responseErrorObject(raw, key)
			if key == "response" {
				s.raw = responseErrorObject(s.raw, "error")
			}
			if s.field("code") == guardCode || (key != "detail" && s.field("type") == guardCode) {
				return s
			}
		}
		return responseErrorSource{code: guardCode}
	}
	if event {
		switch gjson.GetBytes(raw, "type").Str {
		case "response.failed":
			raw = responseErrorObject(raw, "response")
		case "error":
			return selectResponseEnvelope(raw, true)
		}
	}
	return selectResponseEnvelope(raw, false)
}

// 已确认的 error 事件才允许顶层字符串码接管；两层都无码仍选内层。
func selectResponseEnvelope(raw []byte, allowFlat bool) responseErrorSource {
	s := responseErrorSource{raw: responseErrorObject(raw, "error")}
	inner := gjson.GetBytes(s.raw, "code")
	s.code = inner.Str
	if allowFlat && (inner.Type == gjson.Null || inner.Type == gjson.String && inner.Str == "") {
		if outer := gjson.GetBytes(raw, "code").Str; outer != "" {
			s.raw, s.code = raw, outer
		}
	}
	return s
}

// 只有已归因的输入族 400 才取文案；保留未截断的同层原值供限频后的脱敏。
func (s *responseErrorSource) inputError(status int, key string) clientStreamError {
	if status != http.StatusBadRequest || s.code == "" {
		return clientStreamError{}
	}
	if mapped, ok := sdkbridge.UpstreamStatusFrom(s.code, ""); !ok || mapped != http.StatusBadRequest {
		return clientStreamError{}
	}
	if s.raw != nil {
		s.message = s.field("message")
	}
	message := s.message
	if strings.TrimSpace(message) == "" {
		message = ""
	}
	return clientStreamError{message: responsePublicField(message, key), code: strings.ToLower(s.code)}
}

// Only the public string fields of a real rejection are eligible. Rule and
// diagnostic matching deliberately keep upstreamErrMsg's broader semantics.
func responsePublicText(body []byte, key string) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	msg := gjson.GetBytes(body, "error.message").Str
	if msg == "" {
		msg = gjson.GetBytes(body, "message").Str
	}
	return responsePublicField(msg, key)
}

// Native and converted Responses errors select their own string fields.
// Redact each selected value before truncation can leave a partial echo.
func responsePublicField(text, key string) string {
	return domain.TruncateErrMsg(redactPatchKey(text, key))
}

// The relay's encoding/json decoder accepts folded names and later duplicates.
// Our public selectors use exact decoded names and first matches. Require both
// views to identify the same fields, even when two objects carry the same code.
func uniquePayloadFields(obj gjson.Result, names ...string) bool {
	var seen uint8
	unique := true
	obj.ForEach(func(k, _ gjson.Result) bool {
		for i, name := range names {
			if strings.EqualFold(k.Str, name) {
				bit := uint8(1) << i
				unique = k.Str == name && seen&bit == 0
				seen |= bit
				break
			}
		}
		return unique
	})
	return unique
}

// Relay falls back per field for classification and diagnostics. Only the
// callback can still pair the selected code with a message from its own layer.
func responsePayloadPublic(ev sserelay.Event, pe *sserelay.PayloadError, key string) clientStreamError {
	source := responseErrorSource{code: pe.Code}
	if pe.Message != "" { // the relay never extracts text above its scan limit
		root := gjson.ParseBytes(ev.Data)
		if uniquePayloadFields(root, "error", "code", "message") && uniquePayloadFields(root.Get("error"), "code", "message") {
			if pe.Code == "" {
				return clientStreamError{message: responsePublicField(pe.Message, key)}
			}
			if s := selectResponseEnvelope(ev.Data, true); s.code == pe.Code {
				source = s
			}
		}
	}
	if e := source.inputError(upstreamStatusOf(pe), key); e.code != "" {
		return e
	}
	return clientStreamError{message: responsePublicField(source.field("message"), key)}
}

// SDK 事件只能复用本跳已确认的投影，不能从历史 HTTPError.Code 或读标记猜来源。
// 普通 HTTP 400 仅在已提交时读取标准信封。PE 的公开投影来自原帧，不从错误链恢复。
func responsesInputError(cause error, body []byte, status int, committed bool, key string) clientStreamError {
	if status != http.StatusBadRequest || sdkbridge.IsFatal(cause) {
		return clientStreamError{}
	}
	if rejection, ok := errors.AsType[*codexInputRejection](cause); ok {
		return rejection.clientStreamError
	}
	if event, ok := errors.AsType[*responsesEventFailure](cause); ok {
		return event.input
	}
	if !committed {
		return clientStreamError{}
	}
	if len(body) == 0 {
		raw, fallback := sdkbridge.ResponsesReadPayload(cause)
		if !fallback {
			return clientStreamError{}
		}
		body = raw
	}
	source := selectResponseError(body, "", false)
	return source.inputError(status, key)
}

const msgUpstreamRequestFailed = "Upstream request failed"

func (f *responseExitFacts) writeResponsesStreamError(out *sserelay.Output, status int, key string, terminalSeen bool) {
	var e clientStreamError
	switch {
	case f.capacity:
		e.message = msgUpstreamRequestFailed
	case f.public != nil:
		e = *f.public
		if e.code == "" && e.message == "" {
			e.message = "upstream connection error"
		}
	default:
		e = responsesInputError(f.err, nil, status, true, key)
		if e.code == "" {
			e.message = streamErrorText(f.err, domain.FormatOpenAIResponses, key)
		}
	}
	f.writeLocalResponsesFrame(out, e, terminalSeen)
}

func (f *responseExitFacts) writeLocalResponsesFrame(out *sserelay.Output, e clientStreamError, terminalSeen bool) {
	// Independent calls retain the writer but have no final dispatch sink.
	if !f.hasOwner && (f.capacity || f.state.Delivery == sserelay.DeliveryPrelude) {
		_ = out.WriteBoundedError(buildErrorFrame(domain.FormatOpenAIResponses, e, !terminalSeen), managedWSWriteTimeout, time.Time{})
		return
	}
	e.writeFrame(out, domain.FormatOpenAIResponses, terminalSeen)
}

func (e clientStreamError) writeFrame(out *sserelay.Output, format domain.RequestFormat, terminalSeen bool) {
	_ = out.WriteError(buildErrorFrame(format, e, !terminalSeen))
}

// writeClientStreamError 写客户端协议 SSE error 帧（已提交且写侧可用时）；
// WriteFailed 由 Output.WriteError 内部短路（不补写）。format 为客户端协议
// （Chat/Responses/Images = OpenAI 形态；Anthropic = type:error 信封）。
//
// clientTerminalSeen 表示**客户端已经收到过终态事件**（Responses 车道才有意义：
// 直连以 RelayResult.Through 为准，转换车道由 mapper.Done 判定）。已见终态
// 时不再追加 response.failed 第二条终态——一条流两个终态会让客户端与记账自相
// 矛盾（spec-responses-terminal-truth §3.3/§3.4）。
func writeClientStreamError(out *sserelay.Output, format domain.RequestFormat, err error, clientTerminalSeen bool) {
	// gemini 客户端**不在这里**：它的错误帧必须经 `geminiFrameWriter` 编码
	// （JSON 数组模式还要在本步闭合 `]`，编码状态在转换车道的 gw 实例里）⇒
	// 唯一写出点是 `geminiWriteStreamError`，由 caller_converted 调用点分派。
	clientStreamError{message: streamErrorText(err, format, "")}.writeFrame(out, format, clientTerminalSeen)
}

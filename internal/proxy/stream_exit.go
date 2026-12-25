// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"strings"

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
		d.carriedUsage = usage
		d.carriedTTFT = ttft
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

// clientStreamError 只用于客户端写出。code 为空时沿用各协议既有错误形状。
type clientStreamError struct{ message, code string }

func (e clientStreamError) inputEnvelope() map[string]any {
	return map[string]any{"error": map[string]string{
		"type": "invalid_request_error", "code": e.code, "message": e.message,
	}}
}

// responseErrorSource 先选定码和所属对象，其他字段按需在同层读取，不复制整帧。
type responseErrorSource struct {
	raw          []byte
	prefix, code string
}

func (s responseErrorSource) field(name string) string {
	return gjson.GetBytes(s.raw, s.prefix+name).Str
}

func selectResponseError(raw []byte, guardCode string, event bool) responseErrorSource {
	if !gjson.ValidBytes(raw) {
		return responseErrorSource{code: guardCode}
	}
	s := responseErrorSource{raw: raw, prefix: "error.", code: guardCode}
	if guardCode != "" {
		// 守卫已选定码，即使是 response.failed 也不能改选另一层的码。
		for _, prefix := range [...]string{"error.", "detail.", "response.error."} {
			s.prefix = prefix
			if s.field("code") == guardCode || (prefix != "detail." && s.field("type") == guardCode) {
				return s
			}
		}
		return responseErrorSource{code: guardCode}
	}
	if event {
		switch gjson.GetBytes(raw, "type").Str {
		case "response.failed":
			s.prefix = "response.error."
		case "error":
			// 只有缺失、null、空串才回退顶层；未知码或非字符串不可被覆盖。
			inner := gjson.GetBytes(raw, "error.code")
			if inner.Type != gjson.Null && (inner.Type != gjson.String || inner.Str != "") {
				s.code = inner.Str
				return s
			}
			s.prefix = ""
		}
	}
	s.code = s.field("code")
	return s
}

// responsesInputError 只投影已归因的直连 Responses 输入拒绝，不改规则/日志所用的 body。
// 客户端保留原有的包装链语义，观测则只接受直接读错。
func responsesInputError(cause error, body []byte, status int, committed bool) clientStreamError {
	if status != http.StatusBadRequest {
		return clientStreamError{}
	}
	var code, message string
	if pe, ok := errors.AsType[*sserelay.PayloadError](cause); ok {
		code, message = pe.Code, pe.Message
	} else {
		guardCode := sdkbridge.HTTPErrorCode(cause)
		event, fallback := guardCode != "", false
		if !event {
			event, fallback = sdkbridge.ResponsesErrorSource(cause)
		}
		if !event && !committed {
			return clientStreamError{} // 普通 HTTP 400 未提交时原样透传。
		}
		if len(body) == 0 && (event || fallback) {
			body, _ = sdkbridge.ResponsesReadPayload(cause)
			if body == nil {
				body = upstreamBody(cause)
			}
		}
		source := selectResponseError(body, guardCode, event)
		code, message = source.code, source.field("message")
	}
	if mapped, ok := sdkbridge.UpstreamStatusFrom(code, ""); !ok || mapped != http.StatusBadRequest {
		return clientStreamError{}
	}
	if strings.TrimSpace(message) == "" {
		message = ""
	}
	return clientStreamError{message: domain.TruncateErrMsg(message), code: strings.ToLower(code)}
}

func writeResponsesStreamError(out *sserelay.Output, err error, status int, terminalSeen bool) {
	e := responsesInputError(err, nil, status, true)
	if e.code == "" {
		e.message = streamErrMessage(err)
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
// 透传车道观察 classifyResponsesFrame 返回的 Terminal，转换车道由 mapper.Done 判定）。已见终态
// 时不再追加 response.failed 第二条终态——一条流两个终态会让客户端与记账自相
// 矛盾（spec-responses-terminal-truth §3.3/§3.4）。
func writeClientStreamError(out *sserelay.Output, format domain.RequestFormat, err error, clientTerminalSeen bool) {
	// gemini 客户端**不在这里**：它的错误帧必须经 `geminiFrameWriter` 编码
	// （JSON 数组模式还要在本步闭合 `]`，编码状态在转换车道的 gw 实例里）⇒
	// 唯一写出点是 `geminiWriteStreamError`，由 caller_converted 调用点分派。
	clientStreamError{message: streamErrMessage(err)}.writeFrame(out, format, clientTerminalSeen)
}

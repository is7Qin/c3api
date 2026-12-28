// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 已提交 wire 的交付事实（spec sse-predelivery-failover）。
//
// 「能不能换号」的判据从「HTTP 是否已提交」收敛为「是否已向客户端交付语义
// 输出」：Responses 流式的非语义前导帧在首个语义帧前由 sserelay 暂存
// （Config.HoldPrelude），失败时整段丢弃 ⇒ 零语义交付的失败即使已被网关心跳
// 提交，也交回 failover 骨架换号（§5.2 分支 3）。代价是骨架/sink 的终态错误面
// 必须区分「已提交」——已提交只能写 SSE 错误帧（§5.4）。

import (
	"context"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// streamDelivery 一次客户端请求的**跨尝试**交付事实（spec §4）。**只**由
// handleFormatWith 在 `format == openai-responses && stream` 时分配（其余格式/
// WS 恒 nil，保持既有零分配）；两处 Responses 流式车道（codex HTTP 直连 /
// 原生透传）在零业务帧交接时经 preDeliveryFailure 把它置位。
//
// committed 单调只升（一次请求内不复位）：换号后的尝试共享同一份事实——wire
// 一旦提交就再也不可能「未提交」，第二次换号若再失败也必须写 SSE 错误帧。
type streamDelivery struct {
	// committed 是否已有**非业务**字节（网关心跳）真正下行过 = HTTP wire 已提交。
	// 零业务帧的失败据此选择「写 SSE 错误组」还是「写 HTTP 状态/JSON」。
	committed bool
}

// isCommitted 已提交判据（nil 安全，spec §13 B1）：`committed` 字段的唯一读点。
// 骨架与 sink 经 attemptState.deliveredCommitted 读，车道本地拒绝面（BPS/codex）
// 经传入的 *streamDelivery 读——两边同源，处处不得再展开 `d != nil && d.committed`。
func (d *streamDelivery) isCommitted() bool {
	return d != nil && d.committed
}

// deliveredCommitted 已提交 wire 的交付事实（nil = 非 Responses 流式请求）。
// 唯一判据入口：骨架（applyPassthroughHeader 跳过）与 httpSink（错误面）都读
// 它，不得各自展开 `st.delivery != nil && st.delivery.committed`。
func (st attemptState) deliveredCommitted() bool {
	return st.delivery.isCommitted()
}

// preDeliveryFailure 车道的「零业务帧交接」错误包装（spec §5.2 分支 3）：wire
// 已提交（心跳）却一个业务帧都没交付时，车道**不写任何客户端字节**，把失败原样
// 交回 failover 骨架换号。
//
// 生命周期只在一次 dispatch 内：failoverLoopWithPlan 在 upstream.call 之后
// **唯一一处**解包（unwrapPreDelivery），此后分类/落库/日志只看 Unwrap 后的原
// 错误——包装器不得进 classifyFailoverAttempt / attempt_logs / 规则引擎。
// Error() 委托原错误：chatAttempt 的连接级 Warn 文案因此逐字不变。
type preDeliveryFailure struct {
	err error // 原始失败（*sserelay.PayloadError / *streamTruncated / …）
}

func (e preDeliveryFailure) Error() string { return e.err.Error() }

func (e preDeliveryFailure) Unwrap() error { return e.err }

// A later Responses attempt can use the same wire, even across providers.
// Only a joined watcher can attest a deadline; ctx expiry alone cannot.
func releaseStreamOutput(ctx context.Context, out *sserelay.Output) {
	if !out.ReleaseAndReportDeadline() {
		return
	}
	if d := dispatchFromContext(ctx); d != nil {
		if d.handoff == nil {
			d.handoff = &dispatchHandoff{}
		}
		d.handoff.writeExpired = true
	}
}

// Only the current writer can attest the heartbeat. A reader can return an
// old preDeliveryFailure verbatim, including the advice hidden inside it.
func carryPreDelivery(ctx context.Context, committed bool, pressure wsPressure, usage AttemptUsage, ttft *int64) {
	carryStreamUsage(ctx, usage, ttft)
	pressure.carry(ctx, committed)
}

func unwrapPreDelivery(callErr error, st attemptState, committed bool) error {
	cf, ok := callErr.(preDeliveryFailure)
	if !committed || !ok {
		return callErr
	}
	if st.delivery != nil {
		st.delivery.committed = true
	}
	return cf.err
}

// writeCommittedStreamError 处理普通文案。已知输入拒绝允许空文案，直接传结构化值。
func writeCommittedStreamError(w http.ResponseWriter, format domain.RequestFormat, msg string) {
	msg = emOr(msg, "upstream rejected request")
	clientStreamError{message: domain.TruncateErrMsg(msg)}.writeCommitted(w, format)
}

// writeCommitted 已提交 wire 的唯一 sink 错误面：车道已归还 Output，故直接写一组
// 客户端协议错误帧并 flush，不写 HTTP 状态或原始上游 JSON。
func (e clientStreamError) writeCommitted(w http.ResponseWriter, format domain.RequestFormat) {
	_, _ = w.Write(buildErrorFrame(format, e, true))
	_ = sserelay.FlushWriter(w)
}

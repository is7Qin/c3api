// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// chatCaller 是 openai-chat 格式的 UpstreamCaller 实现（从 tryChat 迁移，
// 行为逐行等价）：流式走 SDK 原始请求 + sserelay，非流式走网关自己的 rawJSON
// （去 SDK，见 forward.go）；记录职责全在本实现
// （finish/buildLog/recordStreamAbort/MarkResult）。
type chatCaller struct{ p *Proxy }

func (c *chatCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	p := c.p

	reqModel, validated := directRequestModel(ctx, body)
	if stream {
		ctx, cancel := p.streamBudgetCtx(ctx)
		defer cancel()
		// 直连入口已确认 stream:true，只需应用本跳模型映射。独立调用和
		// 非规范模型仍从报文判断，并在需要时注入 stream:true。
		var streamBody []byte
		var err error
		if validated {
			streamBody, err = setKnownModel(body, reqModel, sel.Model)
		} else {
			streamBody, err = setStreamAndModel(body, true, sel.Model)
		}
		if err != nil {
			return 0, nil, false, err
		}
		// request_patch：既有变换之后、出网之前最后一步；
		// {api_key} 用当次 attempt 的原始 cred 展开（failover 每轮重算）。
		streamBody = p.bodyPatch(sel, patchKeyChat, streamBody)
		resp, err := p.clients.ChatCompletionRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyChat, defaultPathChat), cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyChat, cred))
		if err != nil {
			return statusOf(err), upstreamBody(err), false, err
		}
		if resp.StatusCode != http.StatusOK {
			rb := readUpstreamBody(resp)
			resp.Body.Close()
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), rb, false, nil
		}
		// SSE 响应头与旧 sseWriter 一致（relay 只转发字节，不代设头）
		writeSSEHeaders(w)
		out := sserelay.NewOutput(w, p.cfg.StreamKeepaliveInterval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		defer out.Release()
		// Capture a single mutable sample, not one escaping variable per fact.
		var sample struct {
			it, ot, cr, cc int64
			ttft           *int64 // first event, before writing; nil if none
			terminal       domain.StreamTerminal
		}
		sample.terminal = domain.StreamTerminalUnseen
		result := sserelay.RelayWithResult(ctx, w, resp.Body, sserelay.Config{
			Output: out,
			// 流内错误载荷 = 本流失败（spec-inband-error-truth §3-3）。
			FailOnErrorPayload: true,
			Mapper:             newResponseModelSSEMapper(sel.ClientResponseModel(reqModel)),
			OnEvent: func(ev sserelay.Event) {
				if sample.ttft == nil {
					ms := time.Since(start).Milliseconds()
					sample.ttft = &ms
				}
				if isSourceSSEDone(ev) && endsWithBlankLine(ev.Raw) {
					sample.terminal = domain.StreamTerminalSeen
				}
				// "usage": null 的帧（存在但为 null）不得清零元组：chatStreamUsage
				// 内建 usage 存在性判定（值首字节 {/[；缺失与显式 null 均
				// ok=false → 不更新——与原 gjson Type==JSON 前置检查等价）。
				// bytes.Contains 零分配预筛 "usage"，误命中仍由 chatStreamUsage 精确判定。
				if (len(ev.Event) == 0 || string(ev.Event) == "message") && bytes.Contains(ev.Data, []byte(`"usage"`)) {
					if t, ok := chatStreamUsage(ev.Data); ok {
						sample.it, sample.ot, sample.cr, sample.cc = t.it, t.ot, t.cr, t.cc
					}
				}
			},
		})
		source := sampleStreamSource(result, sample.terminal, nil)
		resp.Body.Close()
		it, ot, cr, cc, ttft := sample.it, sample.ot, sample.cr, sample.cc, sample.ttft
		if err := result.Err; err != nil {
			err = redactStreamPayload(err, upstreamKeyOf(sel))
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交写 SSE error。
			// 客户端断开/上游中断均经 typed outcome 统一收敛，保证 exactly-one 观测。
			base := mergeDispatchBase(ctx, chatDispatchedBase(sel, reqID, reqModel, start))
			exit := classifyStreamExit(ctx, out, err, AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc}, ttft)
			if exit == streamExitUncommitted {
				source.handoff(r.Context(), ctx, out)
				// 未提交读取失败 → pipeline（handled=false，可 failover/写 JSON）；缓冲残余丢弃。
				// 网关预算到期（零帧）给错误打标记：pipeline 归类成 timeout（§3.1）。
				return upstreamStatusOf(err), nil, false, markGatewayBudget(ctx, err)
			}
			// 已提交 / 写失败：唯一归因只在这里算一次（§3 序 0a–0c + 1–5）。
			f := streamFailureOf(ctx, exit, err, upstreamKeyOf(sel))
			// 交付事实快照（必须在补写 SSE error 帧之前）：补写失败会把
			// WriteFailed 由 false 翻成 true，晚读会让同一次故障的取值漂移。
			state := out.State()
			framesSent, writeFailed := state.Delivery == sserelay.DeliveryBusiness, state.WriteFailed
			observation := source.freeze(r.Context(), ctx, state)
			if exit != streamExitClientCancel && state.Delivery != sserelay.DeliveryNone {
				writeClientStreamError(out, domain.FormatOpenAIChat, err, false)
			}
			// 中止/失败都保留已采集的 usage/TTFT（成功请求丢日志防线）。
			outcome := chatOutcomeForAbort(base, framesSent, usageTuple{it: it, ot: ot, cr: cr, cc: cc}, ttft, exit == streamExitClientCancel)
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取快照（sserelay.Output
			// 在补写前的真实事实，不是出口构造的常量），clientCancel 由出口归因派生。
			commit := commitStateFor(framesSent, writeFailed, clientEnded(exit, f))
			_ = p.reportChatOutcome(ctx, outcome, sel, reqID, groupID, reqModel, start, f, commit, observation)
			return f.handled(err)
		}
		// 流式成功：携带 TTFT 与已聚合的 usage 经 typed outcome 统一记录，保证 exactly-one 观测与记录归一。
		base := mergeDispatchBase(ctx, chatDispatchedBase(sel, reqID, reqModel, start))
		outcome := chatOutcomeForSuccess(base, ttft, usageTuple{it: it, ot: ot, cr: cr, cc: cc})
		_ = p.reportChatOutcome(ctx, outcome, sel, reqID, groupID, reqModel, start, streamFailure{}, outcome.Commit, nil)
		return 200, nil, true, nil
	}

	if err := validateNonStreamBody(body, validated); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid request body: " + err.Error()}})
		sel.HandleOrDetached().Release()
		return 400, nil, true, nil
	}
	upBody, setErr := setKnownModel(body, reqModel, sel.Model)
	if setErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid request body: " + setErr.Error()}})
		sel.HandleOrDetached().Release()
		return 400, nil, true, nil
	}
	upBody = p.bodyPatch(sel, patchKeyChat, upBody)
	data, code, errBody, err := p.rawJSON(ctx, sel, targetPath(sel, pathKeyChat, defaultPathChat), "Authorization", "Bearer "+cred, upBody, r.Header, headerDecorator(sel, patchKeyChat, cred))
	if err != nil {
		return statusOf(err), nil, false, err
	}
	if code != 0 {
		return code, errBody, false, nil
	}
	if m := sel.ClientResponseModel(reqModel); m != "" {
		data = rewriteResponseModelJSON(data, m)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	it, ot, cr, cc := chatUsageFromResponse(data) // 缺失/null → 全 0
	// 非流式成功经 typed outcome 统一收敛，保证 exactly-one 观测与记录归一。
	base := mergeDispatchBase(ctx, chatDispatchedBase(sel, reqID, reqModel, start))
	outcome := chatOutcomeForSuccess(base, nil, usageTuple{it: it, ot: ot, cr: cr, cc: cc})
	_ = p.reportChatOutcome(ctx, outcome, sel, reqID, groupID, reqModel, start, streamFailure{}, outcome.Commit, nil)
	return 200, nil, true, nil
}

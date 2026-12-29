// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

type anthropicCaller struct{ p *Proxy }

// anthropicCaller 负责 Messages 的原始 SSE 中继，message_delta 可补齐 message_start 未报的输入。

func (c *anthropicCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	p := c.p
	reqModel, validated := directRequestModel(ctx, body)
	if stream {
		ctx, cancel := p.streamBudgetCtx(ctx)
		defer cancel()
		// 模型映射：等价 SDK 路径对 params.Model 的覆盖，客户端已带 stream:true 无需注入，命中则零分配复用原切片
		streamBody, err := setKnownModel(body, reqModel, sel.Model)
		if err != nil {
			return 0, nil, false, err
		}
		// request_patch：既有变换（setModel）之后、出网之前最后一步。
		streamBody = p.bodyPatch(sel, patchKeyAnthropic, streamBody)
		resp, err := p.clients.AnthMessageRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyAnthropic, defaultPathAnthropic), cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyAnthropic, cred))
		if err != nil {
			return statusOf(err), upstreamBody(err), false, err
		}
		if resp.StatusCode != http.StatusOK {
			rb := readUpstreamBody(resp)
			resp.Body.Close()
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), rb, false, nil
		}
		writeSSEHeaders(w)
		out := sserelay.NewOutput(w, p.cfg.StreamKeepaliveInterval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		defer out.Release()
		var it, ot, cr, cc, cc1h int64
		// 缓存写 TTL 跨帧状态（spec 2026-12-01-cache-ttl-billing R1.2）：明细只在
		// message_start，delta 只有扁平 total → 帧内只合并，出口 finalize 一次。
		var sample struct {
			cache    anthropicCacheState
			tools    domain.ToolCallCounts // 按键 presence 覆盖，非累加
			ttft     *int64                // 首个 SSE 事件，写出前采样
			terminal domain.StreamTerminal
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
				// 缺 event 名按 data.type 推断；输出只取 message_delta。
				switch string(ev.EventName()) {
				case "message_stop":
					if endsWithBlankLine(ev.Raw) {
						sample.terminal = domain.StreamTerminalSeen
					}
				case "message_start":
					// 单遍扫描：明细键（5m/1h）在此帧进入 cache 状态；it/cr 取单帧值。
					if f, ok := scanAnthropicUsageFrame(ev.Data, true); ok {
						it, cr = f.it, f.cr
						f.mergeCacheState(&sample.cache)
						f.mergeToolUse(&sample.tools) // message.usage.server_tool_use 两键 presence
					}
				case "message_delta":
					// 先置 0：delta 帧缺 usage 时 ot 必须归零（不继承 start 值）。
					ot = 0
					// 单遍扫描：宿主工具 + 扁平 cache total（真实 delta 只有扁平 total）；
					// 只合并进状态、**禁止**在帧内 finalize/兜底（R1.2）。
					if f, ok := scanAnthropicUsageFrame(ev.Data, false); ok {
						it, cr = f.completeInput(it, cr)
						ot = f.ot
						f.mergeCacheState(&sample.cache)
						f.mergeToolUse(&sample.tools)
					}
				}
			},
		})
		source := sampleStreamSource(result, sample.terminal, nil)
		err = result.Err
		resp.Body.Close()
		// 车道出口唯一一次归一（R1.2/R1.8）：失败/中止与流式成功出口共用同一状态。
		cc, cc1h = sample.cache.finalize()
		tools, ttft := sample.tools, sample.ttft
		// 观测器恰好一次归属：后续分支仅走 Cancel / 失败 / 成功之一
		base := mergeDispatchBase(ctx, anthropicBaseOutcome(reqID, groupID, sel, reqModel, start, ttft, it, ot, cr, cc, cc1h))
		if err != nil {
			err = redactStreamPayload(err, upstreamKeyOf(sel))
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交写 SSE error。
			exit := classifyStreamExit(ctx, out, err, AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}, ttft)
			if exit == streamExitUncommitted {
				source.handoff(r.Context(), ctx, out)
				// 未提交读取失败 → pipeline（handled=false，可 failover/写 JSON）
				// 网关预算到期（零帧）给错误打标记：pipeline 归类成 timeout（§3.1）。
				return upstreamStatusOf(err), nil, false, markGatewayBudget(ctx, err)
			}
			// 已提交 / 写失败：唯一归因（§3 序 0a–0c + 1–5）。
			f := streamFailureOf(ctx, exit, err, upstreamKeyOf(sel))
			// 交付事实快照（必须在补写 SSE error 帧之前）：补写失败会把 WriteFailed
			// 由 false 翻成 true，晚读会让同一次故障的取值漂移。
			state := out.State()
			framesSent, writeFailed := state.Delivery == sserelay.DeliveryBusiness, state.WriteFailed
			observation := source.freeze(r.Context(), ctx, state)
			if exit != streamExitClientCancel && state.Delivery != sserelay.DeliveryNone {
				writeClientStreamError(out, domain.FormatAnthropic, err, false)
			}
			// 中止/失败都保留断前已收到的用量（防丢日志）。
			oc := base
			oc.HTTPStatus = 0
			oc.Terminal = true
			// 类型层占位编码（Validate：failed+status 0+terminal 的 sent_ambiguous 要求
			// BusinessFrameSent=true）。真实交付事实由出口的 sserelay.Output 另算，
			// 持久化列只读 Output 事实，不读本字段。
			oc.BusinessFrameSent = true
			oc.Commit = CommitSentAmbiguous
			if exit == streamExitClientCancel {
				oc.Result = ResultClientCancel
				oc.Commit = CommitResponseStarted
			} else {
				oc.Result = ResultFailed
				if f.ET != domain.ErrAbort {
					p.log.Warn("upstream stream aborted", logx.String("request_id", reqID))
				}
			}
			p.observeDispatchOutcome(ctx, oc, timeoutHealth(f, framesSent))
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatAnthropic, logStatusForFailure(f), f.ET, usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: cc1h, calls: 0, tools: tools}, start))
			l.TTFTMS = ttft
			l.ErrorMessage = f.message()
			l.Stream = observation
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
			// clientCancel 由出口归因派生（0a/0c）。
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
			return f.handled(err)
		}
		base.Usage.OutputTokens = ot
		base.Usage.InputTokens = it
		base.Timing.LatencyMS = time.Since(start).Milliseconds()
		oc := base
		oc.Result = ResultSuccess
		oc.HTTPStatus = 200
		oc.Commit = CommitResponseStarted
		oc.Terminal = true
		oc.BusinessFrameSent = true
		oc.Usage = AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
		health := &AttemptHealthEvent{Kind: rule.KindOK}
		p.observeDispatchOutcome(ctx, oc, health)
		l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatAnthropic, 200, domain.ErrNone, usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: cc1h, calls: 0, tools: tools}, start))
		l.TTFTMS = ttft
		p.finish(ctx, start, sel, withCommit(l, CommitResponseStarted))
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
	upBody = p.bodyPatch(sel, patchKeyAnthropic, upBody)
	data, code, errBody, err := p.rawJSON(ctx, sel, targetPath(sel, pathKeyAnthropic, defaultPathAnthropic), "x-api-key", cred, upBody, r.Header, headerDecorator(sel, patchKeyAnthropic, cred))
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
	// 非流式：与流式同源的单遍扫描（usageTuple 携带 it/ot/cr/cc/cc1h + tools；
	// total 由 buildLog 合成，spec 2026-12-07-stats-cache-accounting §2）。
	au := anthropicUsageFromResponse(data)
	it, ot, cr, cc, cc1h := au.it, au.ot, au.cr, au.cc, au.cc1h
	tools := au.tools
	base := mergeDispatchBase(ctx, anthropicBaseOutcome(reqID, groupID, sel, reqModel, start, nil, it, ot, cr, cc, cc1h))
	out := base
	out.Result = ResultSuccess
	out.HTTPStatus = 200
	out.Commit = CommitResponseStarted
	out.Terminal = true
	out.BusinessFrameSent = true
	out.Usage = AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h}
	health := &AttemptHealthEvent{Kind: rule.KindOK}
	p.observeDispatchOutcome(ctx, out, health)
	p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatAnthropic, 200, domain.ErrNone, usageTuple{it: it, ot: ot, cr: cr, cc: cc, cc1h: cc1h, calls: 0, tools: tools}, start)), CommitResponseStarted))
	return 200, nil, true, nil
}

func anthropicBaseOutcome(reqID string, groupID int64, sel *api.Selection, reqModel string, start time.Time, ttft *int64, it, ot, cr, cc, cc1h int64) AttemptOutcome {
	routeID, _ := domain.RouteClassID(groupID, domain.FormatAnthropic, reqModel, domain.OpAnthropicMessages)
	qualityID, _ := domain.QualityClassID(domain.CallerAnthropic, domain.FormatAnthropic, sel.Model, domain.OpAnthropicMessages)
	fp := sel.CandidateFingerprint
	if fp == "" {
		fp = hex.EncodeToString(routeID[:8])
	}
	return buildOutcome(CallerAnthropic, OperationTag(domain.OpAnthropicMessages), outcomeParams{
		reqID:          AttemptID(reqID),
		routeClassID:   RouteClassID(hex.EncodeToString(routeID[:])),
		qualityClassID: QualityClassID(hex.EncodeToString(qualityID[:])),
		fingerprint:    CandidateFingerprint(fp),
		templateID:     sel.TemplateID,
		accountID:      sel.AccountID,
		requestedModel: reqModel,
		mappedModel:    sel.Model,
		timing:         AttemptTiming{LatencyMS: max(time.Since(start).Milliseconds(), 0), TTFTMS: ttft},
		usage:          AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CacheCreation1hTokens: cc1h},
	})
}

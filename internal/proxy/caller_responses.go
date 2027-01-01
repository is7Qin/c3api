// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

type responsesCaller struct{ p *Proxy }

// responsesCaller 负责 Responses 原始字节转发、response.completed 用量提取和图像调用计数。

// Call 实现 UpstreamCaller（共享单例、无 per-request 状态）：委托内部实现，
// 独立调用不借用派发资源，交付视图为零值。
func (c *responsesCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	return c.callWithDelivery(ctx, w, r, reqID, groupID, start, sel, cred, body, stream, responseDelivery{})
}

// CallWithDelivery 只借用本跳视图，共享单例上不存请求状态。
func (c *responsesCaller) CallWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery responseDelivery) (int, []byte, bool, error) {
	return c.callWithDelivery(ctx, w, r, reqID, groupID, start, sel, cred, body, stream, delivery)
}

func (c *responsesCaller) callWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery responseDelivery) (int, []byte, bool, error) {
	p := c.p
	// 按凭证类型分流：codex 凭证走适配层；BPS 也必须有独立适配层，
	// 绝不能落入下方的静态 key 原始透传路径。
	if credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex {
		return p.callCodexResponses(ctx, w, r, reqID, groupID, start, sel, body, stream, delivery)
	}
	var prepared *sdkbridge.BPSPrepared
	if credential.ChannelOf(sel.CredentialType) == credential.ChannelBPS {
		if p.bps == nil {
			reqModel, _ := directRequestModel(ctx, body)
			p.rejectBPSHTTP(ctx, w, reqID, groupID, start, sel, reqModel, domain.FormatOpenAIResponses, delivery)
			return 0, nil, true, nil
		}
		var err error
		prepared, err = p.bps.Prepare(ctx, sdkbridge.BPSRequestSource{
			Credential: sel.HandleOrDetached().Credential(), Format: sel.Format, Egress: sel.Egress,
			Loan: scheduler.BPSLoanFor(sel), Transport: sel.CodexResponsesTransport, ReuseKey: bpsHTTPReuseKey(ctx, sel.CodexResponsesTransport),
		})
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, false, ctx.Err()
			}
			reqModel, _ := directRequestModel(ctx, body)
			p.rejectBPSHTTP(ctx, w, reqID, groupID, start, sel, reqModel, domain.FormatOpenAIResponses, delivery)
			return 0, nil, true, nil
		}
		defer prepared.Close()
	}
	// 图像工具剥离：受模板开关门控，内部先对 "image" 子串预筛，无命中零解析直接透传，命中才最小解析改写
	if prepared == nil && sel.StripImageTools {
		body = stripImageTools(body)
	}
	reqModel, validated := directRequestModel(ctx, body)
	if stream {
		ctx, cancel := p.streamBudgetCtx(ctx)
		var local dispatchWrite
		write := delivery.beginWrite(&local, cancel)
		if delivery.scope == nil {
			defer local.releaseLocal(ctx)
		}
		// 模型映射：等价 SDK 路径对 params.Model 的覆盖，客户端已带 stream:true 无需注入，命中则零分配复用原切片
		streamBody, err := setKnownModel(body, reqModel, sel.Model)
		if err != nil {
			return 0, nil, false, err
		}
		var resp *http.Response
		if prepared != nil {
			resp, err = prepared.StreamBody(ctx, streamBody)
			if err != nil {
				return p.bpsHTTPError(ctx, w, reqID, groupID, start, sel, reqModel, err, delivery)
			}
		} else {
			// request_patch：既有变换（setModel）之后、出网之前最后一步。
			streamBody = p.bodyPatch(sel, patchKeyResponses, streamBody)
			resp, err = p.clients.ResponseRaw(ctx, sel.TemplateID, sel.BaseURL, targetPath(sel, pathKeyResponses, defaultPathResponses), cred, streamBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKeyResponses, cred))
			if err != nil {
				return statusOf(err), upstreamBody(err), false, err
			}
		}
		upstream := streamBodyOwner{resp.Body}
		defer upstream.close()
		if resp.StatusCode != http.StatusOK {
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), readUpstreamBody(resp), false, nil
		}
		writeSSEHeaders(w)
		out := sserelay.NewOutput(w, p.cfg.StreamKeepaliveInterval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		write.out = out
		// The callback escapes as a unit. Keep its mutable sample together,
		// including the first terminal nomination (not a delivery receipt).
		var sample struct {
			it, ot, cr, cc                        int64
			ttft                                  *int64
			counts                                respStreamCounts
			opening                               responsesOpening
			contEnqueued, terminalSeen, generated bool
			sourceTerminal                        domain.StreamTerminal
		}
		sample.sourceTerminal = domain.StreamTerminalUnseen
		sample.counts.imgOn = respImageDetectOn(sel)
		mapper := newResponseModelSSEMapper(sel.ClientResponseModel(reqModel))
		result := sserelay.RelayWithResult(ctx, w, resp.Body, sserelay.Config{
			Output: out,
			ProcessFrame: func(ev sserelay.Event, state sserelay.FrameState) ([]byte, sserelay.FrameAction, error) {
				if pe := sserelay.AsPayloadError(ev); pe != nil {
					if sample.sourceTerminal != domain.StreamTerminalSeen {
						sample.sourceTerminal = domain.StreamTerminalUnknown // intercepted before classification
					}
					return nil, sserelay.Drop, &responseFrameFailure{pe, responsePayloadPublic(ev, pe, upstreamKeyOf(sel))}
				}
				frame, drop := ev.Raw, false
				if mapper != nil {
					frame, drop = mapper(ev)
				}
				// 帧分类唯一一次（spec §4.10）：计数/终态/usage 三消费者共享同一
				// 事实，不再逐消费者各扫一遍 type 键。
				info := classifyResponsesFrame(ev)
				if info.Terminal {
					sample.sourceTerminal = domain.StreamTerminalSeen
					sample.generated = sample.generated || info.usageTerminal()
				}
				// 宿主工具/图片计数先于一切（行为与 usage 嗅探无关）。
				sample.counts.onFrame(info.Kind, ev.Data)
				// 统一写出前采样 seam：TTFT/usage/图像计数 + 续接入队同点。
				if sample.ttft == nil && !info.Protocol {
					ms := time.Since(start).Milliseconds()
					sample.ttft = &ms
				}
				// 协议用量：**终态**帧携带 usage（`completed` 或 `incomplete`——
				// info.usageTerminal()，spec backlog-behavior-fixes S2）。
				// Completed / Incomplete 口径 = data.type 或 event 名；空行门**不**
				// 作用于 token（#35 截断末帧 token 照计，故两者都在分类器的空行门
				// 之前计算）。复用 info 的判定 ⇒ 不再重新分类一次裸字节。
				if info.usageTerminal() {
					if t, ok := responsesCompletedUsage(ev.Data); ok {
						sample.it, sample.ot, sample.cr, sample.cc = t.it, t.ot, t.cr, t.cc
					}
				}
				// 续接入队（W1）：Codex 凭据在函数入口已分流，此处只有 API key
				// 账号；Codex 不绑定续接。
				if prepared == nil && !sample.contEnqueued && p.contBindWired() {
					if id := contFrameID(ev.Data); id != "" {
						p.contEnqueue(ctx, contProtocolREST, id, groupID)
						sample.contEnqueued = true
					}
				}
				action := sample.opening.action(ev, info, state, frame, drop, info.Terminal && !sample.terminalSeen, sample.terminalSeen)
				if action == sserelay.WriteThrough {
					sample.terminalSeen = true
				}
				return frame, action, nil
			},
		})
		facts := directResponseExit(out, result, delivery.scope)
		framesSent := facts.state.Delivery == sserelay.DeliveryBusiness
		var bpsVeto, bpsWSRead, borrowedFatal bool
		if facts.err != nil && !facts.state.WriteFailed && !facts.capacity {
			var failure *bpsAttemptError
			if prepared != nil && !framesSent {
				// A real read deadline still vetoes WS replay when the same
				// chain contains an obsolete handoff that must be discarded.
				bpsWSRead = prepared.Transport() == sdkbridge.BPSTransportWS
				_, failure = bpsErrorResponse(facts.err)
				deadline, _ := bpsReadDeadlineAdvice(facts.err, bpsWSRead)
				bpsVeto = failure.noRetry || deadline.Forbidden
			}
			if result.ReadErr != nil && !result.ReadMasked {
				facts.err, borrowedFatal = delivery.externalReadCause(facts)
			}
			facts.err = redactStreamPayload(facts.err, upstreamKeyOf(sel))
			if failure != nil && failure.noRetry {
				failure.cause = facts.err
				facts.err = failure
			}
			facts.status = upstreamStatusOf(facts.err)
		}
		closeLog := facts.normalizeResponseRead()
		source := sampleStreamSource(result, sample.sourceTerminal, nil)
		denied := sample.generated && facts.err != nil && facts.stopBeforeClose(ctx, r.Context(), time.Time{}, true)
		if facts.through || denied {
			out.Finish() // no eligible error tail; join before Close, retain the receipt
		}
		upstream.close()
		route := facts.finishRead(ctx, r.Context())
		err = facts.err
		var observation *domain.StreamObservation
		if err != nil {
			observation = source.freeze(r.Context(), ctx, facts.state)
			closeLog.debug(p.log)
		}
		ttft := sample.ttft
		it, ot, cr, cc := sample.it, sample.ot, sample.cr, sample.cc
		img, tools := sample.counts.imageCount(), sample.counts.toolCounts()
		if route != routeLocal {
			delivery.scope.carryStreamObservation(observation)
			ret := facts.receipt(route)
			if borrowedFatal {
				ret.evidence = recoveryEvidence{veto: true}
			} else if !ret.evidence.veto {
				ret.evidence.veto = bpsVeto || bpsWSRead && facts.gatewayExpired && !facts.recognized
			}
			delivery.handoff(ret, facts.recognized, wsPressure{}, AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CallCount: img}, ttft)
			if route == routeHeartbeat {
				return 0, nil, false, err
			}
			// Preserve the original type for classification. Only the HTTP
			// body copy substitutes a reflected key in the payload type.
			bodyErr := err
			if pe, ok := err.(*sserelay.PayloadError); ok {
				if typ := redactPatchKey(pe.Type, upstreamKeyOf(sel)); typ != pe.Type {
					safe := *pe
					safe.Type = typ
					bodyErr = &safe
				}
			}
			return facts.status, upstreamBody(bodyErr), false, err
		}
		base := responsesBaseOutcome(reqID, groupID, sel, reqModel, start, ttft, it, ot, cr, cc, img)
		if err != nil {
			u := usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: img, tools: tools}
			if denied {
				return p.finishDeliveryStop(ctx, w, r.Context(), groupID, start, sel, domain.FormatOpenAIResponses, base, u, facts, delivery.isCommitted(), observation)
			}
			exit := facts.localExit()
			f := streamFailureOf(ctx, exit, err, upstreamKeyOf(sel))
			writeFailed := facts.state.WriteFailed
			if exit == streamExitCommitted && !facts.gatewayExpired {
				facts.writeResponsesStreamError(out, f.Status, upstreamKeyOf(sel), facts.through)
			}
			if !facts.through {
				out.Finish()
			}
			// 中止/失败都保留已收集用量（成功请求丢日志防线）。
			oc := mergeDispatchBase(ctx, base)
			oc.HTTPStatus = 0
			oc.Terminal = true
			oc.BusinessFrameSent = true
			oc.localPressure = facts.capacity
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
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponses, logStatusForFailure(f), f.ET, u, start))
			l.TTFTMS = ttft
			l.Stream = observation
			l.ErrorMessage = f.message()
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
			// clientCancel 由出口归因派生（0a/0c）。
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
			return f.handled(err)
		}
		oc := mergeDispatchBase(ctx, base)
		oc.Result = ResultSuccess
		oc.HTTPStatus = 200
		oc.Commit = CommitResponseStarted
		oc.Terminal = true
		oc.BusinessFrameSent = true
		health := &AttemptHealthEvent{Kind: rule.KindOK}
		p.observeDispatchOutcome(ctx, oc, health)
		l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponses, 200, domain.ErrNone, usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: img, tools: tools}, start))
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
	var data []byte
	if prepared != nil {
		callCtx, cancel := context.WithTimeoutCause(ctx, p.cfg.UpstreamTimeout, errGatewayUpstreamTimeout)
		defer cancel()
		result, err := prepared.Responses(callCtx, upBody)
		if err != nil {
			code, rb, handled, callErr := p.bpsHTTPError(callCtx, w, reqID, groupID, start, sel, reqModel, err, delivery)
			return code, rb, handled, withBPSReadVeto(callErr, prepared.Transport() == sdkbridge.BPSTransportWS)
		}
		data = result.Raw
	} else {
		var code int
		var errBody []byte
		var err error
		upBody = p.bodyPatch(sel, patchKeyResponses, upBody)
		data, code, errBody, err = p.rawJSON(ctx, sel, targetPath(sel, pathKeyResponses, defaultPathResponses), "Authorization", "Bearer "+cred, upBody, r.Header, headerDecorator(sel, patchKeyResponses, cred))
		if err != nil {
			return statusOf(err), nil, false, err
		}
		if code != 0 {
			return code, errBody, false, nil
		}
	}
	if m := sel.ClientResponseModel(reqModel); m != "" {
		data = rewriteResponseModelJSON(data, m)
	}
	it, ot, cr, cc := responsesUsageFromResponse(data)
	// 宿主工具/图片计数（非流式：output 顶层直定位，同一 imgOn 门）。
	oc := respOutputCountsBody(data, respImageDetectOn(sel))
	img, tools := oc.Img, oc.toolCounts()
	base := mergeDispatchBase(ctx, responsesBaseOutcome(reqID, groupID, sel, string(reqModel), start, nil, it, ot, cr, cc, img))
	// ACK-before-visible：响应 id 在 Redis 绑定确认前不得写出（store 未装配
	// 零开销）。W2：Codex 凭据在函数入口已分流，Codex 不绑定续接。绑定失败/冲突 → fail-closed：响应弃置，客户端只见归一错误。
	if prepared == nil && p.cont != nil {
		if id := gjson.GetBytes(data, "id").String(); id != "" {
			if ferr := p.contBind(ctx, contProtocolREST, id, groupID); ferr != nil {
				out := base
				out.Result = ResultFailed
				out.HTTPStatus = AttemptStatus(ferr.status)
				out.Commit = CommitUpstreamResponded
				// 续接绑定 fail-closed **不换号**：绑定权威只在这一账号的上游
				// 响应里，换号拿不到该 id（ferr.status 即便是 502/503 也不能
				// 借用「可重试 5xx」语义）。
				out.Terminal = true
				p.observeDispatchOutcome(ctx, out, nil)
				writeErr(w, ferr)
				p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, string(reqModel), sel.LogMappedModel(string(reqModel)), domain.FormatOpenAIResponses, ferr.status, domain.ErrAbort, usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: img, tools: tools}, start)), out.Commit))
				return ferr.status, nil, true, nil
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	out := base
	out.Result = ResultSuccess
	out.HTTPStatus = 200
	out.Commit = CommitResponseStarted
	out.Terminal = true
	out.BusinessFrameSent = true
	health := &AttemptHealthEvent{Kind: rule.KindOK}
	p.observeDispatchOutcome(ctx, out, health)
	p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, string(reqModel), sel.LogMappedModel(string(reqModel)), domain.FormatOpenAIResponses, 200, domain.ErrNone, usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: img, tools: tools}, start)), CommitResponseStarted))
	return 200, nil, true, nil
}

func responsesBaseOutcome(reqID string, groupID int64, sel *api.Selection, reqModel string, start time.Time, ttft *int64, it, ot, cr, cc, img int64) AttemptOutcome {
	routeID, _ := domain.RouteClassID(groupID, domain.FormatOpenAIResponses, reqModel, domain.OpResponses)
	qualityID, _ := domain.QualityClassID(domain.CallerResponses, domain.FormatOpenAIResponses, sel.Model, domain.OpResponses)
	fp := sel.CandidateFingerprint
	if fp == "" {
		fp = hex.EncodeToString(routeID[:8])
	}
	return buildOutcome(CallerResponses, OperationTag(domain.OpResponses), outcomeParams{
		reqID:          AttemptID(reqID),
		routeClassID:   RouteClassID(hex.EncodeToString(routeID[:])),
		qualityClassID: QualityClassID(hex.EncodeToString(qualityID[:])),
		fingerprint:    CandidateFingerprint(fp),
		templateID:     sel.TemplateID,
		accountID:      sel.AccountID,
		requestedModel: reqModel,
		mappedModel:    sel.Model,
		timing:         AttemptTiming{LatencyMS: max(time.Since(start).Milliseconds(), 0), TTFTMS: ttft},
		usage:          AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CallCount: img},
	})
}

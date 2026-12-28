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
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

type responsesCaller struct{ p *Proxy }

// responsesCaller 负责 Responses 原始字节转发、response.completed 用量提取和图像调用计数。

// Call 实现 UpstreamCaller（共享单例、无 per-request 状态）：委托内部实现，
// 交付事实为 nil（直调面不具备前置交接事实）。
func (c *responsesCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	return c.callWithDelivery(ctx, w, r, reqID, groupID, start, sel, cred, body, stream, nil)
}

// CallWithDelivery 实现窄可选接口 deliveryAwareCaller（spec §13 B1）：只由
// chatAttempt.call 在 st.delivery != nil 时调用；delivery 经参数流入（共享
// 单例上不存字段）。
func (c *responsesCaller) CallWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery *streamDelivery) (int, []byte, bool, error) {
	return c.callWithDelivery(ctx, w, r, reqID, groupID, start, sel, cred, body, stream, delivery)
}

func (c *responsesCaller) callWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery *streamDelivery) (int, []byte, bool, error) {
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
			Transport: sel.CodexResponsesTransport, ReuseKey: bpsHTTPReuseKey(ctx, sel.CodexResponsesTransport),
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
		defer cancel()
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
		if resp.StatusCode != http.StatusOK {
			rb := readUpstreamBody(resp)
			resp.Body.Close()
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), rb, false, nil
		}
		writeSSEHeaders(w)
		out := sserelay.NewOutput(w, p.cfg.StreamKeepaliveInterval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		defer releaseStreamOutput(ctx, out)
		var it, ot, cr, cc int64
		// 宿主工具/图片计数（spec 2026-11-29 §4.3）：帧入口 counts.onFrame 只用
		// **已分类**的帧种类（classifyResponsesFrame 一帧一次解析），BPS 与 rawJSON
		// 共用同一闭包；HTTP 车道**不重置**——done 累加、completed 定位成功才整体
		// 取代（R2.2/R5.2）。
		counts := respStreamCounts{imgOn: respImageDetectOn(sel)}
		// TTFT 取协议元数据、计时报告以外的首个 SSE 事件（包括 response.created）。
		var ttft *int64
		// 异步续接（§3.1：统一写出前 seam）：首个有效响应 id 帧在写出前快照入队
		// 一次。未装配（store/worker nil）不加逻辑，保持零行为变化。
		var contEnqueued bool
		// 终态观察（F1）：本车道是**透传**，终态帧由上游产生、网关只观察不伪造。
		// 客户端判据只认 completed/failed/incomplete 三事件；分类器同时确认帧已
		// 完整收齐（ev.Raw 帧尾空行）——EOF 残帧即便 type 已完整也不算终态
		// （见 classifyResponsesFrame 的空行门）。
		var terminalSeen bool
		// sawContent 本流是否向客户端交付过**真实内容**（spec ws-close-truth §3 D1）：
		// 门前由源 kind 派生的独立事实；截断归因只读它（已交付 ⇒ 连接级不罚账号，
		// 零内容 ⇒ 上游责任 5xx）。车道不解释 kind 语义。
		var sawContent bool
		mapper := newResponseModelSSEMapper(sel.ClientResponseModel(reqModel))
		// 前置帧暂存（spec sse-predelivery-failover §4/§5.1）：判据直接读 OnEvent
		// 已维护的两个事实（不二次解析帧）——首个语义内容/终态帧之前的非语义帧
		// （created/in_progress/metadata/注释）不写客户端，失败时整段丢弃。
		holdPrelude := func(sserelay.Event) bool { return !sawContent && !terminalSeen }
		err = sserelay.Relay(ctx, w, resp.Body, sserelay.Config{
			Output: out,
			// 流内错误载荷 = 本流失败（spec-inband-error-truth §3-3）。
			FailOnErrorPayload: true,
			Mapper:             mapper,
			HoldPrelude:        holdPrelude,
			OnEvent: func(ev sserelay.Event) {
				// 帧分类唯一一次（spec §4.10）：计数/终态/usage 三消费者共享同一
				// 事实，不再逐消费者各扫一遍 type 键。
				info := classifyResponsesFrame(ev)
				// 宿主工具/图片计数先于一切（行为与 usage 嗅探无关）。
				counts.onFrame(info.Kind, ev.Data)
				if !terminalSeen && info.Terminal {
					terminalSeen = true
				}
				// 交付事实（§3 D1）：只累积事实，不解释 kind 语义。
				if info.Content {
					sawContent = true
				}
				// 统一写出前采样 seam：TTFT/usage/图像计数 + 续接入队同点。
				if ttft == nil && !info.Protocol {
					ms := time.Since(start).Milliseconds()
					ttft = &ms
				}
				// 协议用量：**终态**帧携带 usage（`completed` 或 `incomplete`——
				// info.usageTerminal()，spec backlog-behavior-fixes S2）。
				// Completed / Incomplete 口径 = data.type 或 event 名；空行门**不**
				// 作用于 token（#35 截断末帧 token 照计，故两者都在分类器的空行门
				// 之前计算）。复用 info 的判定 ⇒ 不再重新分类一次裸字节。
				if info.usageTerminal() {
					if t, ok := responsesCompletedUsage(ev.Data); ok {
						it, ot, cr, cc = t.it, t.ot, t.cr, t.cc
					}
				}
				// 续接入队（W1）：Codex 凭据在函数入口已分流，此处只有 API key
				// 账号；Codex 不绑定续接。
				if prepared == nil && !contEnqueued && p.contBindWired() {
					if id := contFrameID(ev.Data); id != "" {
						p.contEnqueue(ctx, contProtocolREST, id, groupID)
						contEnqueued = true
					}
				}
			},
		})
		resp.Body.Close()
		// 计数快照（单帧累计已完成）：img = 图片张数（AttemptUsage 口径不变，
		// R6.2），tools = 宿主工具拆分（只进 UsageLog，不进 AttemptUsage）。
		img := counts.imageCount()
		tools := counts.toolCounts()
		// 上游在终态之后尾块读错/多垃圾（§3.3）：客户端已经拿到终态 ⇒ 不翻失败、
		// 不追加第二条终态，按成功收口（err 清空走下方成功出口；写失败是客户端侧
		// 事实，仍走失败出口）。
		if terminalCloseOut(ctx, err, terminalSeen, out.WriteFailed()) {
			err = nil
		}
		// 干净 EOF 但整条流没有终态事件（F1）：客户端判据会把半截流当成「流提前
		// 结束」，真原因（429/500/读错）也随之丢失 ⇒ 本流按失败收口，出口补一条
		// response.failed 终态（D2）。SDK 的「终态前关闭」事实同样收成这一条类型化
		// 截断（关闭码只进文案；reason 只落进程日志，spec ws-close-truth §3 D2/D3）。
		if !terminalSeen {
			if t := p.truncationOf(err, sawContent); t != nil {
				err = t
			}
		}
		// 观测器恰好一次归属：后续分支仅走 Cancel / 失败 / 成功之一
		base := mergeDispatchBase(ctx, responsesBaseOutcome(reqID, groupID, sel, reqModel, start, ttft, it, ot, cr, cc, img))
		if err != nil {
			err = redactStreamPayload(err, upstreamKeyOf(sel))
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交写 SSE error。
			exit := classifyStreamExit(ctx, out, err, AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CallCount: img}, ttft)
			// BPS HTTP→WS 也会在读体期才报告禁止重放。保留这条事实给两个交接出口，
			// 不把 relay 的普通载荷/截断错误改写为 SDK 拒绝。
			var bpsWSRead bool
			if prepared != nil && !out.BusinessFrameSent() {
				bpsWSRead = prepared.Transport() == sdkbridge.BPSTransportWS
				if _, failure := bpsErrorResponse(err); failure.noRetry {
					err = failure
				}
			}
			if exit == streamExitUncommitted {
				// PayloadError.RawJSON 是网关重建的拒绝体。Message 已脱敏；Type 只在
				// 写出副本中替换，归因和冷却仍读原 Type、Code。空体诊断由 pipeline 取 cause。
				bodyErr := err
				if pe, ok := err.(*sserelay.PayloadError); ok {
					if typ := redactPatchKey(pe.Type, upstreamKeyOf(sel)); typ != pe.Type {
						safe := *pe
						safe.Type = typ
						bodyErr = &safe
					}
				}
				return upstreamStatusOf(err), upstreamBody(bodyErr), false, withBPSReadVeto(markGatewayBudget(ctx, err), bpsWSRead)
			}
			// 零业务帧交接（spec sse-predelivery-failover §5.2 分支 3）：hold 已把
			// 前导帧全部丢弃、客户端零语义交付（可能只有网关心跳）⇒ 交回 failover
			// 骨架换号，车道**不写任何客户端字节**。已知码（upstreamStatusOf != 0）
			// 与已交付形态维持既有终态。
			if !sawContent && !terminalSeen && !out.BusinessFrameSent() &&
				exit == streamExitCommitted && upstreamStatusOf(err) == 0 {
				carryPreDelivery(ctx, out.Committed(), wsPressure{}, AttemptUsage{InputTokens: it, OutputTokens: ot, CacheReadTokens: cr, CacheCreationTokens: cc, CallCount: img}, ttft)
				return 0, nil, false, preDeliveryFailure{err: withBPSReadVeto(markGatewayBudget(ctx, err), bpsWSRead)}
			}
			// 已提交 / 写失败：唯一归因（§3 序 0a–0c + 1–5），出口只提供事实。
			f := streamFailureOf(ctx, exit, err, upstreamKeyOf(sel))
			// 交付事实快照（必须在补写 SSE error 帧之前）：补写失败会把 WriteFailed
			// 由 false 翻成 true，晚读会让同一次故障的取值漂移。
			framesSent, writeFailed := out.BusinessFrameSent(), out.WriteFailed()
			if exit != streamExitClientCancel && out.Committed() {
				writeResponsesStreamError(out, err, f.Status, terminalSeen)
			}
			// 中止/失败都保留已收集用量（成功请求丢日志防线）。
			oc := base
			oc.HTTPStatus = 0
			oc.Terminal = true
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
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIResponses, logStatusForFailure(f), f.ET, usageTuple{it: it, ot: ot, cr: cr, cc: cc, calls: img, tools: tools}, start))
			l.TTFTMS = ttft
			l.ErrorMessage = f.message()
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
			// clientCancel 由出口归因派生（0a/0c）。
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
			return f.handled(err)
		}
		oc := base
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
